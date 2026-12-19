// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"slices"
	"testing"
)

// seedThreads stores a run-shaped forest in job:
//
//	1 say      owner -> all
//	2 turn     run -> alice, bob
//	3 finding  alice   re 2
//	4 finding  bob     re 2
//	5 object   bob     re 3
//	6 propose  alice   re 3
//	7 say      carol   re 1
//	8 agree    bob     re 6
//	9 settled  run     re 6
//	10 fixed   alice   re 3
//	11 propose alice   re 4
//	12 aggregate alice re 2
func seedThreads(t *testing.T, base string) {
	t.Helper()
	create(t, base, "job")
	msgs := []struct {
		from, kind string
		to         []string
		re         int64
	}{
		{"owner", "say", []string{"all"}, 0},
		{"run", "turn", []string{"alice", "bob"}, 0},
		{"alice", "finding", []string{"all"}, 2},
		{"bob", "finding", []string{"all"}, 2},
		{"bob", "object", []string{"all"}, 3},
		{"alice", "propose", []string{"all"}, 3},
		{"carol", "say", []string{"all"}, 1},
		{"bob", "agree", []string{"all"}, 6},
		{"run", "settled", []string{"all"}, 6},
		{"alice", "fixed", []string{"all"}, 3},
		{"alice", "propose", []string{"all"}, 4},
		{"alice", "aggregate", []string{"all"}, 2},
	}
	for i, m := range msgs {
		body := map[string]any{
			"chat": "job", "from": m.from, "to": m.to, "kind": m.kind,
			"body": m.kind, "txid": string(rune('a' + i)),
		}
		if m.re != 0 {
			body["re"] = m.re
		}
		res := mustPost(t, base, PathSend, body)
		if res.Outcome != OutcomeOK || res.Message == nil || res.Message.Seq != int64(i+1) {
			t.Fatalf("seed %d: %+v", i+1, res)
		}
	}
}

func TestThreadReadReturnsEachRootAndEveryMessageWhoseReChainReachesIt(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	seedThreads(t, base)
	cases := []struct {
		name string
		body map[string]any
		seqs []int64
		more bool
	}{
		{"grandchild under a proposal", map[string]any{"cursor": 0, "limit": 100, "threads": []int64{3}}, []int64{3, 5, 6, 8, 9, 10}, false},
		{"several roots are one seq-ordered union", map[string]any{"cursor": 0, "limit": 100, "threads": []int64{4, 3}}, []int64{3, 4, 5, 6, 8, 9, 10, 11}, false},
		{"a repeated root adds nothing", map[string]any{"cursor": 0, "limit": 100, "threads": []int64{3, 3}}, []int64{3, 5, 6, 8, 9, 10}, false},
		{"a root inside another thread", map[string]any{"cursor": 0, "limit": 100, "threads": []int64{6, 2}}, []int64{2, 3, 4, 5, 6, 8, 9, 10, 11, 12}, false},
		{"a leaf root is only itself", map[string]any{"cursor": 0, "limit": 100, "threads": []int64{9}}, []int64{9}, false},
		{"cursor past the root returns later replies", map[string]any{"cursor": 6, "limit": 100, "threads": []int64{3}}, []int64{8, 9, 10}, false},
		{"cursor between root and reply keeps membership", map[string]any{"cursor": 4, "limit": 100, "threads": []int64{3}}, []int64{5, 6, 8, 9, 10}, false},
		{"named read hides the reader's proposal and keeps the settled beneath it", map[string]any{"cursor": 0, "limit": 100, "name": "alice", "threads": []int64{3}}, []int64{5, 8, 9}, false},
		{"kinds hide the middle generation and keep the grandchild", map[string]any{"cursor": 0, "limit": 100, "kinds": []string{"finding", "settled"}, "threads": []int64{3}}, []int64{3, 9}, false},
		{"full page with a member after", map[string]any{"cursor": 0, "limit": 5, "threads": []int64{3}}, []int64{3, 5, 6, 8, 9}, true},
		{"full page with only non-members after", map[string]any{"cursor": 0, "limit": 6, "threads": []int64{3}}, []int64{3, 5, 6, 8, 9, 10}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.body["chat"] = "job"
			res, raw := mustRaw(t, base, PathRead, tc.body)
			if res.Outcome != OutcomeOK || res.Messages == nil || res.More == nil {
				t.Fatalf("read = %s", raw)
			}
			var seqs []int64
			for _, m := range *res.Messages {
				seqs = append(seqs, m.Seq)
			}
			if !slices.Equal(seqs, tc.seqs) || *res.More != tc.more {
				t.Fatalf("seqs %v more %v, want %v more %v", seqs, *res.More, tc.seqs, tc.more)
			}
		})
	}
}

func TestThreadsThatAreNotAnArrayOfIntegersAreRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	seedThreads(t, base)
	for _, threads := range []string{"null", "3", `"3"`, "{}", `["3"]`, "[1.5]", "[1e3]", "[null]", "[true]", "[[3]]"} {
		body := []byte(`{"chat":"job","cursor":0,"limit":10,"threads":` + threads + `}`)
		res := mustPost(t, base, PathRead, body)
		if res.Outcome != OutcomeRefused || res.Reason != ReasonThreadsShape {
			t.Fatalf("threads %s: %+v", threads, res)
		}
	}
}

func TestEmptyThreadsArrayIsRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	seedThreads(t, base)
	res := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10, "threads": []int64{}})
	if res.Outcome != OutcomeRefused || res.Reason != ReasonThreadsEmpty {
		t.Fatalf("%+v", res)
	}
}

func TestThreadRootThatIsNotGreaterThanZeroIsRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	seedThreads(t, base)
	for _, threads := range [][]int64{{0}, {-2}, {3, 0}} {
		res := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10, "threads": threads})
		if res.Outcome != OutcomeRefused || res.Reason != ReasonThreadsRange {
			t.Fatalf("threads %v: %+v", threads, res)
		}
	}
}

func TestThreadRootThatIsNotAMessageOfTheChatIsRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	seedThreads(t, base)
	create(t, base, "other")
	for i := range 14 {
		send(t, base, "other", "alice", nil, "x", string(rune('a'+i)))
	}
	cases := []struct {
		name string
		body map[string]any
	}{
		{"seq that does not exist", map[string]any{"cursor": 0, "limit": 10, "threads": []int64{99}}},
		{"seq only another chat has", map[string]any{"cursor": 0, "limit": 10, "threads": []int64{13}}},
		{"missing root beyond a full page of an existing thread", map[string]any{"cursor": 0, "limit": 1, "threads": []int64{3, 13}}},
		{"missing root with the cursor past every message", map[string]any{"cursor": 50, "limit": 1, "threads": []int64{13, 2}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.body["chat"] = "job"
			res := mustPost(t, base, PathRead, tc.body)
			if res.Outcome != OutcomeRefused || res.Reason != ReasonThreadsRoot || res.Messages != nil {
				t.Fatalf("%+v", res)
			}
		})
	}
	missing := mustPost(t, base, PathRead, map[string]any{"chat": "nope", "cursor": 0, "limit": 10, "threads": []int64{1}})
	if missing.Outcome != OutcomeRefused || missing.Reason != ReasonNotFound {
		t.Fatalf("missing chat %+v", missing)
	}
}
