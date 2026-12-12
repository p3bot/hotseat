// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/store"
)

type attrs = []map[string]any

func attr(key, value string) map[string]any { return map[string]any{"key": key, "value": value} }

func sendWith(t *testing.T, base, key string, attributes any) wire {
	t.Helper()
	body := map[string]any{"chat": "job", "from": "alice", "to": []string{"bob"}, "body": "b", "txid": key, "kind": "say"}
	if attributes != nil {
		body["attributes"] = attributes
	}
	return mustPost(t, base, PathSend, body)
}

// wantAttributesRefused sends each case to one bus and checks that none is stored.
func wantAttributesRefused(t *testing.T, reason string, cases ...any) {
	t.Helper()
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	for _, attributes := range cases {
		res := sendWith(t, base, "k", attributes)
		if res.Outcome != OutcomeRefused || res.Reason != reason {
			t.Fatalf("%v: outcome=%s reason=%s", attributes, res.Outcome, res.Reason)
		}
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 0 {
		t.Fatalf("stored %d", messageLen(read))
	}
}

func TestAttributeKeyOutsideTheGrammarIsRefused(t *testing.T) {
	var cases []any
	for _, key := range []string{"", "Mode", "1mode", "-mode", "mo_de", "mo de", "mode=", "é", strings.Repeat("k", maxAttributeKey+1)} {
		cases = append(cases, attrs{attr(key, "v")})
	}
	wantAttributesRefused(t, ReasonAttributeKey, cases...)
}

func TestEmptyAttributeValueIsRefused(t *testing.T) {
	wantAttributesRefused(t, ReasonAttributeValueEmpty, attrs{attr("k", "")})
}

func TestAttributeValueOver256BytesIsRefused(t *testing.T) {
	// 129 two-byte runes: the limit counts bytes.
	wantAttributesRefused(t, ReasonAttributeValueSize,
		attrs{attr("k", strings.Repeat("v", maxAttributeValue+1))},
		attrs{attr("k", strings.Repeat("é", 129))})
}

func TestControlCharacterInAttributeValueIsRefused(t *testing.T) {
	var cases []any
	for _, value := range []string{"a\nb", "a\rb", "\t", "\x00", "\x7f", "\u0085"} {
		cases = append(cases, attrs{attr("k", value)})
	}
	wantAttributesRefused(t, ReasonAttributeControl, cases...)
}

func TestMoreThan256AttributesAreRefused(t *testing.T) {
	list := make(attrs, maxAttributes+1)
	for i := range list {
		list[i] = attr("k", "v")
	}
	wantAttributesRefused(t, ReasonAttributeCount, list)
}

func TestAttributesThatAreNotKeyValueStringObjectsAreRefused(t *testing.T) {
	wantAttributesRefused(t, ReasonAttributesShape,
		json.RawMessage(`null`),
		"k=v",
		map[string]any{"key": "k", "value": "v"},
		[]any{nil},
		[]any{"k=v"},
		attrs{{"key": "k"}},
		attrs{{"value": "v"}},
		attrs{{"key": "k", "value": nil}},
		attrs{{"key": "k", "value": 1}},
		attrs{{"key": "k", "value": "v", "more": "x"}},
		attrs{{"Key": "k", "value": "v"}},
	)
}

// Over HTTP the request is refused as a whole first, so only Service.Send reaches this rule.
func TestNonUTF8AttributeValueIsRefused(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if _, _, err := st.Create(ctx, "job", store.Binding{}); err != nil {
		t.Fatal(err)
	}
	svc, err := newService(ctx, st, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.stop()
	res, err := svc.Send(ctx, SendInput{
		Chat: "job", From: "alice", Body: "b", TxID: "1", Kind: "say",
		Attributes: []store.Attribute{{Key: "k", Value: "\xff"}},
	})
	if err != nil || res.Outcome != OutcomeRefused || res.Reason != ReasonAttributeValueUTF8 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	_, msgs, err := st.Transcript(ctx, "job", 0)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("stored %d err=%v", len(msgs), err)
	}
}

func TestEveryMessageReadReturnsAttributes(t *testing.T) {
	var log bytes.Buffer
	base, _, _, stop := startServer(t, Options{Logger: slog.New(slog.NewTextHandler(&log, nil))})
	create(t, base, "job")
	sent := []wireAttribute{{"mode", "secret-content"}, {"k-2", strings.Repeat("v", maxAttributeValue)}, {"mode", "é ="}}
	first := sendWith(t, base, "1", sent)
	if first.Message == nil || !slices.Equal(first.Message.Attributes, sent) {
		t.Fatalf("send %+v", first)
	}
	if res := sendWith(t, base, "1", sent); res.AlreadyStored == nil || !*res.AlreadyStored {
		t.Fatalf("replay %+v", res)
	}
	if res := sendWith(t, base, "1", sent[:1]); res.Reason != ReasonKeyConflict {
		t.Fatalf("other attributes %+v", res)
	}
	sendWith(t, base, "2", nil)
	if res := sendWith(t, base, "2", attrs{}); res.AlreadyStored == nil || !*res.AlreadyStored {
		t.Fatalf("[] against omitted %+v", res)
	}
	for path, body := range map[string]map[string]any{
		PathRead:     {"chat": "job", "cursor": 0, "limit": 10},
		PathWait:     {"chat": "job", "cursor": 0, "name": "bob"},
		PathWatch:    {"chat": "job", "cursor": 0, "limit": 10},
		PathMessages: {"limit": 10},
	} {
		res, raw := mustRaw(t, base, path, body)
		if res.Messages == nil || len(*res.Messages) == 0 {
			t.Fatalf("%s: %s", path, raw)
		}
		for _, m := range *res.Messages {
			if m.TxID == "1" && !slices.Equal(m.Attributes, sent) {
				t.Fatalf("%s: %s", path, raw)
			}
			if m.TxID == "2" && !bytes.Contains(raw, []byte(`"attributes":[]`)) {
				t.Fatalf("%s: %s", path, raw)
			}
		}
	}
	stop()
	if strings.Contains(log.String(), "secret-content") {
		t.Fatalf("attribute value in log:\n%s", log.String())
	}
}

func TestLargestBodyAndAttributeListFitTheRequestLimit(t *testing.T) {
	const maxBody = 32
	base, _, _, _ := startServer(t, Options{MaxBody: maxBody})
	create(t, base, "job")
	// Every byte of text as \u00XX is the longest JSON form of it.
	escaped := func(c byte, n int) string {
		return strings.Repeat(`\u00`+string("0123456789abcdef"[c>>4])+string("0123456789abcdef"[c&15]), n)
	}
	one := `{"key":"` + escaped('k', maxAttributeKey) + `","value":"` + escaped('v', maxAttributeValue) + `"}`
	raw := `{"chat":"job","from":"alice","to":[],"body":"` + escaped(1, maxBody) + `","txid":"1","kind":"say","attributes":[` +
		strings.Repeat(one+",", maxAttributes-1) + one + `]}`
	res := mustPost(t, base, PathSend, []byte(raw))
	if res.Outcome != OutcomeOK || res.Message == nil || len(res.Message.Attributes) != maxAttributes {
		t.Fatalf("outcome=%s reason=%s", res.Outcome, res.Reason)
	}
}
