// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestScanThreadsStartsAtTheSmallestRoot(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	if _, _, err := st.Create(ctx, "job", Binding{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "3", "4"} {
		sendRe(t, st, "job", id, nil)
	}
	var seen []int64
	if _, err := st.ScanThreads(ctx, "job", []int64{4, 2}, func(m Message) bool {
		seen = append(seen, m.Seq)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []int64{2, 3, 4}) {
		t.Fatalf("scanned %v", seen)
	}
}

func TestScanThreadsRefusesARootThatIsNotAMessageOfTheChatBeforeAnyMessage(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	for _, name := range []string{"job", "other"} {
		if _, _, err := st.Create(ctx, name, Binding{}); err != nil {
			t.Fatal(err)
		}
	}
	sendRe(t, st, "job", "1", nil)
	sendRe(t, st, "job", "2", nil)
	for _, id := range []string{"a", "b", "c"} {
		sendRe(t, st, "other", id, nil)
	}
	cases := []struct {
		name  string
		roots []int64
	}{
		{"seq only another chat has", []int64{3}},
		{"after an existing root", []int64{1, 99}},
		{"before an existing root", []int64{99, 1}},
		{"zero", []int64{0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			_, err := st.ScanThreads(ctx, "job", tc.roots, func(Message) bool {
				called = true
				return false
			})
			if !errors.Is(err, ErrThreadRoot) || called {
				t.Fatalf("err = %v called = %v", err, called)
			}
		})
	}
	if _, err := st.ScanThreads(ctx, "missing", []int64{1}, func(Message) bool { return true }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing chat err = %v", err)
	}
}
