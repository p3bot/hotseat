// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

// restartedLine is the discussion prompt line that names run's restarted message r.
func restartedLine(r client.Message) string {
	return "Only stances after run's restarted message (seq " + seqOf(r) + ") count.\n"
}

// restartTx is the transaction id of run's restarted for finding f at boundary.
func restartTx(f client.Message, boundary int64) string {
	return "restarted/" + seqOf(f) + "/" + seqText(boundary)
}

// lastSeq is the newest seq stored in kept.
func (h *harness) lastSeq() int64 {
	h.t.Helper()
	msgs := h.messages("kept")
	return msgs[len(msgs)-1].Seq
}

// storedRestarted stores a restarted from run about f under tx with body, as an earlier continuation would have.
func (h *harness) storedRestarted(f client.Message, tx, body string) client.Message {
	h.t.Helper()
	re := f.Seq
	res := h.do("send", client.SendRequest{
		Chat: "kept", From: fromRun, To: abcRoster, Body: body, TxID: tx, Kind: kindRestarted, Re: &re,
	})
	if res.Outcome != bus.OutcomeOK || res.Message == nil {
		h.t.Fatalf("send restarted: %s", res.Reason)
	}
	return *res.Message
}

// wantRestarted checks that kept holds exactly want as its restarted messages, and that every discussion launch names
// the last of them, or none when want is empty.
func (h *harness) wantRestarted(want ...client.Message) {
	h.t.Helper()
	got := ofKind(h.messages("kept"), kindRestarted)
	if len(got) != len(want) {
		h.t.Fatalf("restarted %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Seq != want[i].Seq || got[i].TxID != want[i].TxID {
			h.t.Fatalf("restarted %+v, want %+v", got, want)
		}
	}
	for _, name := range abcRoster {
		for _, c := range h.launchesWith(name, promptDiscussion) {
			if len(want) == 0 && strings.Contains(c.Stdin, "restarted") || len(want) > 0 && !strings.Contains(c.Stdin, restartedLine(want[len(want)-1])) {
				h.t.Fatalf("%s discussion prompt %s", name, c.Stdin)
			}
		}
	}
}

func TestContinueSendsRestartedIntoTheThreadBeforeTheFirstRestartedLaunch(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	old := h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, f.Seq)
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	r := ofKind(msgs, kindRestarted)
	if len(r) != 1 || r[0].From != fromRun || reOf(r[0]) != f.Seq || !slices.Equal(r[0].To, abcRoster) || r[0].TxID != restartTx(f, old.Seq) ||
		r[0].Body != `Discussion of "foo" (finding `+seqOf(f)+`) restarted when the run was continued. Stances before this message do not count.` {
		t.Fatalf("restarted %+v", r)
	}
	h.wantRestarted(r[0])
	// The old agree precedes the notice, and every stance the restarted discussion counts follows it.
	if agrees := ofKind(msgs, kindAgree); len(agrees) != 3 || agrees[0].Seq > r[0].Seq || agrees[1].Seq < r[0].Seq {
		t.Fatalf("agrees %+v restarted %+v", agrees, r[0])
	}
	if !strings.Contains(res.stderr, eventLine("restarted", "seq", f.Seq)) {
		t.Fatalf("stderr\n%s", res.stderr)
	}
	wantErrors(t, msgs)
}

func TestContinueSendsNoRestartedWhenTheThreadHoldsNoEarlierStance(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(h *harness, turn, f client.Message)
	}{
		{"nothing", func(*harness, client.Message, client.Message) {}},
		{"a stance outside the thread", func(h *harness, turn, _ client.Message) {
			h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, turn.Seq)
		}},
		// run never reads a restarted, so one from another sender changes nothing.
		{"a restarted from a member", func(h *harness, _, f client.Message) {
			h.sendRe("kept", "alpha", kindRestarted, "forged", abcRoster, f.Seq)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn, f := h.reviewed()
			h.closed(turn, f)
			tc.seed(h, turn, f)
			finishes(h)
			res := h.playKept()
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			for _, m := range ofKind(h.messages("kept"), kindRestarted) {
				if m.From == fromRun {
					t.Fatalf("run sent %+v", m)
				}
			}
			for _, name := range abcRoster {
				for _, c := range h.launchesWith(name, promptDiscussion) {
					if strings.Contains(c.Stdin, "restarted") {
						t.Fatalf("%s discussion prompt %s", name, c.Stdin)
					}
				}
			}
		})
	}
}

func TestContinueSendsRestartedWhenTheOnlyEarlierStanceCameFromALeftoverAfterItStarted(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	stop := h.leftover("charlie")
	finishes(h)
	cctx, cancel := ctx()
	defer cancel()
	ch := h.goRun(cctx, h.continueKept())
	time.Sleep(300 * time.Millisecond)
	h.stillRunning(ch)
	late := h.sendRe("kept", "charlie", kindAgree, "late", abcRoster, f.Seq)
	stop()
	res := h.awaitRun(ch, 20*time.Second)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	r := ofKind(h.messages("kept"), kindRestarted)
	// The boundary is the leftover's recorded end, which lies at or after its late stance.
	if len(r) != 1 || r[0].Seq < late.Seq || !strings.HasPrefix(r[0].TxID, "restarted/"+seqOf(f)+"/") {
		t.Fatalf("restarted %+v", r)
	}
	if end, err := strconv.ParseInt(strings.TrimPrefix(r[0].TxID, "restarted/"+seqOf(f)+"/"), 10, 64); err != nil || end < late.Seq {
		t.Fatalf("boundary %d (%v) is before the leftover's stance %d", end, err, late.Seq)
	}
	h.wantRestarted(r[0])
}

func TestContinueKeepsAStoredRestartedUnderItsIdWhateverItsWords(t *testing.T) {
	for _, tc := range []struct {
		name string
		body func(f client.Message) string
	}{
		{"same words", func(f client.Message) string { return restartNotice(f) }},
		{"other words", func(client.Message) string { return "An older build restarted this discussion." }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn, f := h.reviewed()
			h.closed(turn, f)
			h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, f.Seq)
			// An earlier continuation stored its notice and stopped, so this one starts at that notice.
			stored := h.storedRestarted(f, restartTx(f, h.lastSeq()+1), tc.body(f))
			finishes(h)
			res := h.playKept()
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			h.wantRestarted(stored)
			wantErrors(t, h.messages("kept"))
		})
	}
}

func TestContinueStopsOnAStoredRestartedThatNamesAnotherMessage(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, f.Seq)
	// A caller sending as run took the notice's id with another re, so the stored copy states another fact.
	forged := h.storedRestarted(turn, restartTx(f, h.lastSeq()+1), restartNotice(f))
	finishes(h)
	res := h.playKept()
	if res.err == nil || !res.out.endedBy(stopRefusal) {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if r := ofKind(h.messages("kept"), kindRestarted); len(r) != 1 || r[0].Seq != forged.Seq {
		t.Fatalf("restarted %+v", r)
	}
	if n := len(h.launchesWith("charlie", promptDiscussion)) + len(h.launchesWith("alpha", promptDiscussion)); n != 0 {
		t.Fatalf("discussion launches %d", n)
	}
}

func TestLaterContinuationSendsItsOwnRestarted(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, f.Seq)
	earlier := h.storedRestarted(f, restartTx(f, h.lastSeq()), restartNotice(f))
	again := h.sendRe("kept", "charlie", kindAgree, "again", abcRoster, f.Seq)
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	r := ofKind(h.messages("kept"), kindRestarted)
	if len(r) != 2 || r[0].Seq != earlier.Seq || r[1].TxID != restartTx(f, again.Seq) {
		t.Fatalf("restarted %+v", r)
	}
	h.wantRestarted(earlier, r[1])
}

func TestRunSendsNoRestartedOutsideAContinuation(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	settles(h, abcRoster, "charlie", "alpha")
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if r := ofKind(h.messages(name), kindRestarted); len(r) != 0 {
		t.Fatalf("restarted %+v", r)
	}
}
