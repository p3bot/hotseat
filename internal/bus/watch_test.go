// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/store"
)

// blockSignal returns OnBlock options and the channel each park sends on.
func blockSignal() (Options, chan struct{}) {
	blocked := make(chan struct{}, 16)
	return Options{OnBlock: func(string, string) { blocked <- struct{}{} }}, blocked
}

func awaitBlock(t *testing.T, blocked <-chan struct{}) {
	t.Helper()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not block")
	}
}

// noBlock fails when the watch parks again, which means it was woken.
func noBlock(t *testing.T, blocked <-chan struct{}) {
	t.Helper()
	select {
	case <-blocked:
		t.Fatal("watch was woken")
	case <-time.After(100 * time.Millisecond):
	}
}

func watchAsync(t *testing.T, base string, body map[string]any) <-chan wire {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	out := make(chan wire, 1)
	go func() {
		res, _, _, err := post(ctx, base, PathWatch, body)
		if err != nil {
			res.Outcome = err.Error()
		}
		out <- res
	}()
	return out
}

func receive(t *testing.T, ch <-chan wire) wire {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not return")
		return wire{}
	}
}

func currentRev(t *testing.T, base string) uint64 {
	t.Helper()
	res := mustPost(t, base, PathWatch, map[string]any{})
	if res.Outcome != OutcomeOK || res.Rev == nil {
		t.Fatalf("rev watch = %+v", res)
	}
	return *res.Rev
}

func TestWatchWithoutRevReturnsAtOnceWithTheCounter(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	res, raw := mustRaw(t, base, PathWatch, map[string]any{"deadline": "5s"})
	if res.Outcome != OutcomeOK || res.Rev == nil {
		t.Fatalf("empty bus = %s", raw)
	}
	if res.More == nil || *res.More || messageLen(res) != 0 {
		t.Fatalf("rev-only watch returned messages: %s", raw)
	}
	start := *res.Rev
	create(t, base, "job")
	if got := currentRev(t, base); got != start+1 {
		t.Fatalf("rev after create = %d, want %d", got, start+1)
	}
}

func TestWatchWakesOnSendToAnyChat(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, _ := startServer(t, opt)
	create(t, base, "alpha")
	create(t, base, "beta")
	send(t, base, "beta", "alice", nil, "first", "1")
	rev := currentRev(t, base)

	got := watchAsync(t, base, map[string]any{"position": 1, "limit": 10, "rev": rev})
	awaitBlock(t, blocked)
	send(t, base, "beta", "alice", nil, "second", "2")
	res := receive(t, got)
	if res.Outcome != OutcomeOK || messageLen(res) != 1 {
		t.Fatalf("watch = %+v", res)
	}
	msg := (*res.Messages)[0]
	if msg.Seq != 2 || msg.Position != 2 || msg.Chat != "beta" || msg.Body != "second" {
		t.Fatalf("message = %+v", msg)
	}
	if res.Rev == nil || *res.Rev != rev {
		t.Fatalf("same-chat send changed rev: %v", res.Rev)
	}
}

func TestWatchWakesOnCreateThatInsertedAndCloseThatChangedStatus(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, _ := startServer(t, opt)
	create(t, base, "job")
	rev := currentRev(t, base)

	got := watchAsync(t, base, map[string]any{"rev": rev})
	awaitBlock(t, blocked)
	create(t, base, "job")
	noBlock(t, blocked)
	create(t, base, "other")
	res := receive(t, got)
	if res.Outcome != OutcomeOK || res.Rev == nil || *res.Rev != rev+1 {
		t.Fatalf("create watch = %+v", res)
	}

	rev = *res.Rev
	got = watchAsync(t, base, map[string]any{"rev": rev})
	awaitBlock(t, blocked)
	mustPost(t, base, PathClose, map[string]any{"chat": "job"})
	res = receive(t, got)
	if res.Outcome != OutcomeOK || res.Rev == nil || *res.Rev != rev+1 {
		t.Fatalf("close watch = %+v", res)
	}
}

func TestWatchIgnoresIdempotentSendAndRepeatedClose(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, _ := startServer(t, opt)
	create(t, base, "job")
	send(t, base, "job", "alice", nil, "one", "1")
	mustPost(t, base, PathClose, map[string]any{"chat": "job"})
	rev := currentRev(t, base)

	got := watchAsync(t, base, map[string]any{"position": 1, "limit": 10, "rev": rev, "deadline": "1s"})
	awaitBlock(t, blocked)
	if again := send(t, base, "job", "alice", nil, "one", "1"); again.AlreadyStored == nil || !*again.AlreadyStored {
		t.Fatalf("retry = %+v", again)
	}
	noBlock(t, blocked)
	mustPost(t, base, PathClose, map[string]any{"chat": "job"})
	noBlock(t, blocked)
	if res := receive(t, got); res.Outcome != OutcomeTimeout {
		t.Fatalf("watch = %+v", res)
	}
}

func TestFilteredWatchStaysBlockedAcrossAnotherChat(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, _ := startServer(t, opt)
	create(t, base, "alpha")
	create(t, base, "beta")
	send(t, base, "alpha", "alice", nil, "a1", "1")
	send(t, base, "beta", "alice", nil, "b1", "2")
	rev := currentRev(t, base)

	got := watchAsync(t, base, map[string]any{"chat": "alpha", "cursor": 1, "limit": 10, "rev": rev})
	awaitBlock(t, blocked)
	send(t, base, "beta", "alice", nil, "b2", "3")
	// Woken by the store-wide set, found nothing in alpha, and parked again.
	awaitBlock(t, blocked)
	send(t, base, "alpha", "alice", nil, "a2", "4")
	res := receive(t, got)
	if res.Outcome != OutcomeOK || messageLen(res) != 1 {
		t.Fatalf("watch = %+v", res)
	}
	if msg := (*res.Messages)[0]; msg.Chat != "alpha" || msg.Body != "a2" {
		t.Fatalf("message = %+v", msg)
	}
	if res.Rev == nil || *res.Rev != rev+1 {
		t.Fatalf("rev = %v", res.Rev)
	}
}

func TestWatchWithoutCursorWakesOnlyOnRevChange(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, _ := startServer(t, opt)
	create(t, base, "job")
	send(t, base, "job", "alice", nil, "one", "1")
	rev := currentRev(t, base)

	got := watchAsync(t, base, map[string]any{"rev": rev})
	awaitBlock(t, blocked)
	send(t, base, "job", "alice", nil, "two", "2")
	awaitBlock(t, blocked)
	create(t, base, "other")
	res := receive(t, got)
	if res.Outcome != OutcomeOK || messageLen(res) != 0 || res.Rev == nil || *res.Rev != rev+1 {
		t.Fatalf("watch = %+v", res)
	}
}

func TestRevBumpsOnlyWhenTheNewestChatChangesAndRestartLeavesHeldRev(t *testing.T) {
	base, dir, st, stop := startServer(t, Options{})
	start := currentRev(t, base)
	steps := []struct {
		do   func()
		want uint64
	}{
		{func() { create(t, base, "alpha") }, 1},
		{func() { send(t, base, "alpha", "alice", nil, "a1", "1") }, 2},
		{func() { send(t, base, "alpha", "alice", nil, "a2", "2") }, 2},
		{func() { create(t, base, "beta") }, 3},
		{func() { send(t, base, "beta", "alice", nil, "b1", "3") }, 4},
		{func() { send(t, base, "beta", "alice", nil, "b2", "4") }, 4},
		{func() { send(t, base, "alpha", "alice", nil, "a3", "5") }, 5},
	}
	for i, step := range steps {
		step.do()
		if got := currentRev(t, base) - start; got != step.want {
			t.Fatalf("step %d rev moved by %d, want %d", i, got, step.want)
		}
	}
	held := start + 5

	stop()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	base, _ = serveStore(t, st2, Options{Logger: slog.New(slog.DiscardHandler)})
	// A rev held from the old process must not block on the new one.
	again := mustPost(t, base, PathWatch, map[string]any{"rev": held, "deadline": "0s"})
	if again.Outcome != OutcomeOK || again.Rev == nil || *again.Rev == held {
		t.Fatalf("held rev after restart = %+v", again)
	}
	restarted := *again.Rev
	send(t, base, "alpha", "alice", nil, "a4", "6")
	if got := currentRev(t, base); got != restarted {
		t.Fatalf("send to the stored newest chat moved rev from %d to %d", restarted, got)
	}
	send(t, base, "beta", "alice", nil, "b3", "7")
	if got := currentRev(t, base); got != restarted+1 {
		t.Fatalf("send to another chat rev = %d, want %d", got, restarted+1)
	}
}

func TestWatchReportsMorePastTheLimit(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "alpha")
	create(t, base, "beta")
	send(t, base, "alpha", "alice", nil, "a1", "1")
	send(t, base, "beta", "alice", nil, "b1", "2")
	send(t, base, "alpha", "alice", nil, "a2", "3")

	first := mustPost(t, base, PathWatch, map[string]any{"position": 0, "limit": 2})
	if first.Outcome != OutcomeOK || messageLen(first) != 2 || first.More == nil || !*first.More {
		t.Fatalf("first = %+v", first)
	}
	if (*first.Messages)[0].Position != 1 || (*first.Messages)[1].Position != 2 {
		t.Fatalf("not oldest first: %+v", *first.Messages)
	}
	rest := mustPost(t, base, PathWatch, map[string]any{"position": 2, "limit": 2})
	if messageLen(rest) != 1 || rest.More == nil || *rest.More {
		t.Fatalf("rest = %+v", rest)
	}
	ghost := mustPost(t, base, PathWatch, map[string]any{"chat": "ghost", "cursor": 0, "limit": 2})
	if ghost.Outcome != OutcomeOK || messageLen(ghost) != 0 {
		t.Fatalf("missing chat = %+v", ghost)
	}
}

func TestWatchDeadlineTimesOutAndBusStopEndsWatch(t *testing.T) {
	opt, blocked := blockSignal()
	base, _, _, stop := startServer(t, opt)
	create(t, base, "job")
	rev := currentRev(t, base)

	timed, raw := mustRaw(t, base, PathWatch, map[string]any{"position": 0, "limit": 5, "rev": rev, "deadline": "100ms"})
	if timed.Outcome != OutcomeTimeout || timed.Messages != nil || timed.Rev != nil {
		t.Fatalf("timeout body = %s", raw)
	}
	awaitBlock(t, blocked)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type reply struct {
		raw []byte
		err error
	}
	got := make(chan reply, 1)
	go func() {
		_, _, raw, err := post(ctx, base, PathWatch, map[string]any{"rev": rev})
		got <- reply{raw, err}
	}()
	awaitBlock(t, blocked)
	go stop()
	select {
	case r := <-got:
		if r.err == nil || len(r.raw) != 0 {
			t.Fatalf("watch at stop answered %q err=%v, want a dropped connection", r.raw, r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not return at stop")
	}
}

func TestWatchRefusesBrokenRules(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	cases := []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"chat": "job", "cursor": -1, "limit": 1}, ReasonCursorRange},
		{map[string]any{"chat": "job", "cursor": 0}, ReasonLimitRequired},
		{map[string]any{"position": 0}, ReasonLimitRequired},
		{map[string]any{"position": 0, "limit": 0}, ReasonLimitRange},
		{map[string]any{"limit": -2}, ReasonLimitRange},
		{map[string]any{"chat": "bad name"}, ReasonBadChat},
		{map[string]any{"chat": ""}, ReasonChatRequired},
		{map[string]any{"deadline": "-1s"}, ReasonDeadline},
	}
	for _, c := range cases {
		res := mustPost(t, base, PathWatch, c.body)
		if res.Outcome != OutcomeRefused || res.Reason != c.want {
			t.Fatalf("%v = %+v, want %s", c.body, res, c.want)
		}
	}
}

func TestWatchRefusesACursorWithoutAChat(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	res := mustPost(t, base, PathWatch, map[string]any{"cursor": 0, "limit": 1})
	if res.Outcome != OutcomeRefused || res.Reason != ReasonCursorNeedsChat || res.Messages != nil {
		t.Fatalf("%+v", res)
	}
}

func TestWatchRefusesAPositionWithAChat(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	res := mustPost(t, base, PathWatch, map[string]any{"chat": "job", "position": 0, "limit": 1})
	if res.Outcome != OutcomeRefused || res.Reason != ReasonPositionWithChat || res.Messages != nil {
		t.Fatalf("%+v", res)
	}
}

func TestPositionAppearsOnlyOnTheCrossChatReads(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	has := func(path string, body map[string]any) bool {
		t.Helper()
		res, raw := mustRaw(t, base, path, body)
		if res.Outcome != OutcomeOK {
			t.Fatalf("%s = %s", path, raw)
		}
		return strings.Contains(string(raw), `"position"`)
	}
	if has(PathSend, sendBody("job", "alice", "1", nil)) {
		t.Fatal("send carries a position")
	}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{PathSend, sendBody("job", "alice", "1", nil)},
		{PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10}},
		{PathWait, map[string]any{"chat": "job", "cursor": 0}},
		{PathWatch, map[string]any{"chat": "job", "cursor": 0, "limit": 10}},
	} {
		if has(c.path, c.body) {
			t.Fatalf("%s %v carries a position", c.path, c.body)
		}
	}
	if !has(PathWatch, map[string]any{"position": 0, "limit": 10}) {
		t.Fatal("a watch without a chat has no position")
	}
	if !has(PathMessages, map[string]any{"limit": 10}) {
		t.Fatal("messages has no position")
	}
}

func TestWatchRefusesANegativePosition(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	res := mustPost(t, base, PathWatch, map[string]any{"position": -1, "limit": 1})
	if res.Outcome != OutcomeRefused || res.Reason != ReasonPositionRange || res.Messages != nil {
		t.Fatalf("%+v", res)
	}
}

// Seq order and commit order differ here: b's only message is the newest and has the lowest seq.
func TestCrossChatReadsAndTheRestartRevRuleFollowPositionNotSeq(t *testing.T) {
	base, dir, st, stop := startServer(t, Options{})
	create(t, base, "a")
	create(t, base, "b")
	for _, key := range []string{"a1", "a2", "a3"} {
		send(t, base, "a", "alice", nil, key, key)
	}
	send(t, base, "b", "alice", nil, "b1", "b1")

	bodies := func(path string, body map[string]any) string {
		t.Helper()
		res := mustPost(t, base, path, body)
		if res.Outcome != OutcomeOK || res.Messages == nil {
			t.Fatalf("%s %v = %+v", path, body, res)
		}
		var out []string
		for _, m := range *res.Messages {
			out = append(out, m.Body)
		}
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		path string
		body map[string]any
		want string
	}{
		{PathMessages, map[string]any{"limit": 10}, "b1,a3,a2,a1"},
		{PathMessages, map[string]any{"limit": 2, "before_position": 4}, "a3,a2"},
		{PathWatch, map[string]any{"position": 0, "limit": 10}, "a1,a2,a3,b1"},
		{PathWatch, map[string]any{"position": 2, "limit": 10}, "a3,b1"},
	} {
		if got := bodies(c.path, c.body); got != c.want {
			t.Fatalf("%s %v = %s, want %s", c.path, c.body, got, c.want)
		}
	}

	stop()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	base, _ = serveStore(t, reopened, Options{Logger: slog.New(slog.DiscardHandler)})
	rev := currentRev(t, base)
	send(t, base, "b", "alice", nil, "b2", "b2")
	if got := currentRev(t, base); got != rev {
		t.Fatalf("send to the newest chat moved rev from %d to %d", rev, got)
	}
}
