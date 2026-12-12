// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func sendAttrs(st *Store, txid string, attrs []Attribute) (Message, bool, error) {
	m, _, already, err := st.Send(context.Background(), Send{
		Chat: "job", From: "alice", To: []string{"bob"},
		Body: "b", TxID: txid, Kind: "say", Attributes: attrs, Time: "t",
	})
	return m, already, err
}

func TestEveryReadReturnsAttributesInTheOrderSent(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	if _, _, err := st.Create(ctx, "job", Binding{}); err != nil {
		t.Fatal(err)
	}
	sent := []Attribute{{"z", "1"}, {"a", "x=y"}, {"z", "2"}}
	stored, _, err := sendAttrs(st, "1", sent)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sendAttrs(st, "2", nil); err != nil {
		t.Fatal(err)
	}
	_, transcript, err := st.Transcript(ctx, "job", 0)
	if err != nil {
		t.Fatal(err)
	}
	newest, err := st.Newest(ctx, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(newest)
	after, _, err := st.After(ctx, "job", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	positioned, _, err := st.AfterPosition(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored.Attributes, sent) {
		t.Fatalf("send returned %v", stored.Attributes)
	}
	for _, read := range [][]Message{transcript, newest, after, positioned} {
		if len(read) != 2 || !slices.Equal(read[0].Attributes, sent) {
			t.Fatalf("read %+v", read)
		}
		if read[1].Attributes == nil || len(read[1].Attributes) != 0 {
			t.Fatalf("no attributes read as %#v", read[1].Attributes)
		}
	}
}

func TestSendAttributesAreAttemptContentInOrder(t *testing.T) {
	st := openStore(t)
	if _, _, err := st.Create(context.Background(), "job", Binding{}); err != nil {
		t.Fatal(err)
	}
	sent := []Attribute{{"a", "1"}, {"b", "2"}}
	if _, _, err := sendAttrs(st, "with", sent); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sendAttrs(st, "none", nil); err != nil {
		t.Fatal(err)
	}
	for txid, same := range map[string][]Attribute{"with": sent, "none": {}} {
		if _, already, err := sendAttrs(st, txid, same); err != nil || !already {
			t.Fatalf("%s replay: already=%v err=%v", txid, already, err)
		}
	}
	for _, tc := range []struct {
		name  string
		txid  string
		attrs []Attribute
	}{
		{"other order", "with", []Attribute{{"b", "2"}, {"a", "1"}}},
		{"other value", "with", []Attribute{{"a", "1"}, {"b", "3"}}},
		{"one fewer", "with", []Attribute{{"a", "1"}}},
		{"absent against present", "with", nil},
		{"present against absent", "none", sent},
	} {
		if _, _, err := sendAttrs(st, tc.txid, tc.attrs); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
	}
}

func TestOpenRejectsVersion1WithoutAttributesColumn(t *testing.T) {
	without := strings.Replace(replyMessagesHead, "\n  attributes TEXT NOT NULL DEFAULT '[]',", "", 1)
	if without == replyMessagesHead {
		t.Fatal("test table still has attributes")
	}
	dir := writeVersion1(t, without+`, UNIQUE (chat, seq), UNIQUE (chat, seq, kind)) STRICT`)
	path := filepath.Join(dir, FileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); !errors.Is(err, ErrSchema) {
		t.Fatalf("open = %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("database file changed")
	}
}
