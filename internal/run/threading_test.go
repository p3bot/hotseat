// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

func reOf(m client.Message) int64 {
	if m.Re == nil {
		return 0
	}
	return *m.Re
}

func withSeqRe(m client.Message, re int64) client.Message {
	m.Re = &re
	return m
}

// sendRe stores a message in the chat name with re, as a member would.
func (h *harness) sendRe(name, from, kind, body string, to []string, re int64) client.Message {
	h.t.Helper()
	res := h.do("send", client.SendRequest{
		Chat: name, From: from, To: to, Body: body, TxID: "re-" + from + "-" + seqText(txSeq.Add(1)), Kind: kind, Re: &re,
	})
	if res.Outcome != bus.OutcomeOK || res.Message == nil {
		h.t.Fatalf("send %s: %s", kind, res.Reason)
	}
	return *res.Message
}

// reCommand is the send command text a prompt gives for kind with re.
func reCommand(kind string, re int64) string {
	return "--kind " + kind + " --re " + seqText(re) + ","
}

func TestFindingBelongsOnlyToTheOpenSetItsReNames(t *testing.T) {
	l := ledgerOf(tx(
		with(msg("a", kindTurn, "first", "b"), parallel),               // 1
		withSeqRe(msg("b", kindFinding, "names its turn", abc...), 1),  // 2
		withSeqRe(msg("b", kindFinding, "names a finding", abc...), 2), // 3
		msg("b", kindFinding, "no re in the window", abc...),           // 4
		withSeqRe(msg("c", kindFinding, "not a recipient", abc...), 1), // 5
	), records{})
	if got := seqs(l.findingsOf(1)); slices.Compare(got, []int64{2}) != 0 {
		t.Fatalf("set findings %v", got)
	}
	// A set has closed once it has a set record.
	closed := ledgerOf(tx(
		with(msg("a", kindTurn, "first", "b"), parallel),                    // 1
		msg("b", kindSay, "clean", "a"),                                     // 2
		with(msg("a", kindTurn, "second", "b"), parallel),                   // 3
		withSeqRe(msg("b", kindFinding, "names the closed set", abc...), 1), // 4
		withSeqRe(msg("b", kindFinding, "names the open set", abc...), 3),   // 5
		msg("b", kindFinding, "no re", abc...),                              // 6
	), records{sets: []client.Set{setRec(1, 2)}})
	if closed.valid(4) || closed.valid(6) || slices.Compare(seqs(closed.findingsOf(3)), []int64{5}) != 0 {
		t.Fatalf("closed set took a finding: %v %v", closed.valid(4), seqs(closed.findingsOf(3)))
	}
}

func TestFixedNamingAnotherMessageIsNotCreditedToTheSettle(t *testing.T) {
	transcript := []client.Message{
		with(msg("a", kindTurn, "review", "b"), parallel),  // 1
		msg("b", kindFinding, "foo", abc...),               // 2
		withSeqRe(msg("b", kindFixed, "wrong", abc...), 1), // 3
	}
	recs := records{
		sets:      []client.Set{setRec(1, 2, 2)},
		groupings: []client.Grouping{groupingRec(1, 2)},
		settles:   []client.Settle{settleRec(2, 2, kindFinding, 2)},
	}
	if l := ledgerOf(tx(slices.Clone(transcript)...), recs); !l.needsFix(2) {
		t.Fatal("a fixed naming another message was credited")
	}
	right := append(slices.Clone(transcript), withSeqRe(msg("b", kindFixed, "right", abc...), 2))
	if l := ledgerOf(tx(right...), recs); l.needsFix(2) {
		t.Fatal("a fixed naming the finding was not credited")
	}
}

func TestEveryPromptGivesTheExactReAndACorrectReChangesNothing(t *testing.T) {
	h := newHarness(t)
	r := func(kind string, to ...string) messageFile { return withRe(says(kind, to...), "$re") }
	h.review("alpha", "alpha", "bravo", "charlie")
	h.script("alpha",
		on(promptTurn, r(kindSay, "alpha")),
		on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: ownGroups, Re: "$re"}),
		on(promptDiscussion, r(kindAgree, abcRoster...)),
		on(promptDiscussion, r(kindAgree, abcRoster...)),
		on(promptFollow, says(kindDone, "owner")),
	)
	h.script("bravo",
		on(promptTurn, r(kindFinding, abcRoster...), r(kindFinding, abcRoster...), r(kindSay, "charlie")),
		on(promptFix, r(kindFixed, abcRoster...)),
		on(promptFix, r(kindFixed, abcRoster...)),
	)
	h.script("charlie",
		on(promptTurn, r(kindSay, "alpha")),
		on(promptDiscussion, r(kindAgree, abcRoster...)),
		on(promptDiscussion, r(kindAgree, abcRoster...)),
	)
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	wantErrors(t, msgs)
	turn := first(msgs, "alpha", kindTurn)
	found, settled, fixed := ofKind(msgs, kindFinding), ofKind(msgs, kindSettled), ofKind(msgs, kindFixed)
	if len(found) != 2 || len(settled) != 2 || len(fixed) != 2 {
		t.Fatalf("findings %d settled %d fixed %d", len(found), len(settled), len(fixed))
	}
	f1, f2 := found[0], found[1]
	for _, c := range append(h.launchesWith("bravo", promptTurn), h.launchesWith("charlie", promptTurn)...) {
		if !strings.Contains(c.Stdin, reCommand(kindSay, turn.Seq)) || !strings.Contains(c.Stdin, reCommand(kindFinding, turn.Seq)) {
			t.Fatalf("turn prompt %q", c.Stdin)
		}
	}
	if a := h.launchesWith("alpha", promptAggregate); len(a) != 1 || !strings.Contains(a[0].Stdin, "--kind "+kindAggregate+" --re "+seqOf(turn)+" --attr \"group=") {
		t.Fatalf("aggregate prompts %+v", a)
	}
	if c := h.launchesWith("charlie", promptDiscussion); len(c) != 2 ||
		!strings.Contains(c[0].Stdin, reCommand("<stance>", f1.Seq)) || !strings.Contains(c[0].Stdin, reCommand(kindPass, f1.Seq)) ||
		!strings.Contains(c[1].Stdin, reCommand("<stance>", f2.Seq)) {
		t.Fatalf("discussion prompts %+v", c)
	}
	if c := h.launchesWith("bravo", promptFix); len(c) != 2 ||
		!strings.Contains(c[0].Stdin, reCommand(kindFixed, f1.Seq)) || !strings.Contains(c[1].Stdin, reCommand(kindFixed, f2.Seq)) {
		t.Fatalf("fix prompts %+v", c)
	}
	// Every member message carries the re its prompt gave, and bravo's say answers the turn although it names only charlie.
	for _, m := range msgs {
		var want int64
		switch m.Kind {
		case kindSay, kindFinding, kindAggregate:
			want = turn.Seq
		case kindAgree:
			want = f2.Seq
			if m.Seq < settled[0].Seq {
				want = f1.Seq
			}
		case kindFixed:
			want = f2.Seq
			if m.Seq < settled[1].Seq {
				want = f1.Seq
			}
		default:
			continue
		}
		if reOf(m) != want {
			t.Fatalf("%s %d has re %d, want %d", m.Kind, m.Seq, reOf(m), want)
		}
	}
	if f := h.launchesWith("alpha", promptFollow); len(f) != 1 || !strings.Contains(f[0].Stdin, "no reply: none\n") {
		t.Fatalf("follow-up %+v", f)
	}
}

func TestFindingWithoutItsTurnAsReIsReportedOnceAndOpensNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		re    string
		opens bool
	}{
		{"re names the turn", "$re", true},
		{"no re inside the window", "", false},
		{"re names another message", "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.review("alpha", "bravo")
			h.script("bravo",
				on(promptTurn, withRe(says(kindFinding, "alpha", "bravo"), tc.re), says(kindSay, "alpha")),
				on(promptFix, says(kindFixed, "alpha", "bravo")),
			)
			h.script("alpha", on(promptDiscussion, says(kindAgree, "alpha", "bravo")), on(promptFollow, says(kindDone, "owner")))
			res, name := h.play(h.team("alpha", "alpha", "bravo"))
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			f := first(msgs, "bravo", kindFinding)
			if opened := len(ofKind(msgs, kindSettled)) == 1; opened != tc.opens {
				t.Fatalf("opened %v\n%s", opened, res.out)
			}
			if tc.opens {
				wantErrors(t, msgs)
				return
			}
			wantErrors(t, msgs, fact("bravo", classBadFinding, f.Seq))
			if group := eventLine("error", "class", "bad finding", "member", "bravo", "seq", seqOf(f)); strings.Count(res.stderr, group) != 1 {
				t.Fatalf("no single %q\n%s", group, res.out)
			}
		})
	}
}

func TestFindingWhoseReNamesAClosedSetsTurnIsBad(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "bravo")
	h.script("bravo",
		on(promptTurn, says(kindSay, "alpha")),
		// The first turn is seq 2, after the instructions.
		on("second", withRe(says(kindFinding, "alpha", "bravo"), "2"), withRe(says(kindSay, "alpha"), "$re")),
	)
	h.script("alpha",
		stepFile{On: promptFollow, Send: []messageFile{{Kind: kindTurn, To: []string{"bravo"}, Body: "second", Attributes: []client.Attribute{serial}}}},
		on(promptFollow, says(kindDone, "owner")),
	)
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	turns, f := ofKind(msgs, kindTurn), first(msgs, "bravo", kindFinding)
	if len(turns) != 2 || turns[0].Seq != 2 || reOf(f) != 2 || f.Seq < turns[1].Seq {
		t.Fatalf("transcript %+v", msgs)
	}
	wantErrors(t, msgs, fact("bravo", classBadFinding, f.Seq))
	if len(ofKind(msgs, kindSettled)) != 0 || len(h.launchesWith("alpha", promptDiscussion)) != 0 {
		t.Fatalf("a closed set's finding opened a discussion\n%s", res.out)
	}
}

func TestSayAnswersTheTurnItsReNamesWhateverItsTo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		say      messageFile
		answered bool
	}{
		{"re names the turn and to omits the sender", withRe(says(kindSay, "charlie"), "$re"), true},
		{"re names another message", withRe(says(kindSay, "alpha"), "1"), false},
		{"no re and to names the sender", says(kindSay, "alpha"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.review("alpha", "bravo", "charlie")
			h.script("bravo", on(promptTurn, tc.say))
			h.script("charlie", on(promptTurn, says(kindSay, "alpha")))
			h.script("alpha", on(promptFollow, says(kindDone, "owner")))
			res, name := h.play(h.team("alpha", abcRoster...))
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			turn := first(msgs, "alpha", kindTurn)
			noReply := "no reply: none\n"
			if tc.answered {
				wantErrors(t, msgs)
			} else {
				wantErrors(t, msgs, fact("bravo", classNoReply, turn.Seq))
				noReply = "no reply: bravo\n"
			}
			if f := h.launchesWith("alpha", promptFollow); len(f) != 1 || !strings.Contains(f[0].Stdin, noReply) {
				t.Fatalf("follow-up %+v", f)
			}
		})
	}
}

func TestContinueLaunchesARecipientWhoseStoredSayNamesAnotherMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		to     string
		atTurn bool
		launch bool
	}{
		{"re names the turn", "charlie", true, false},
		{"re names the instructions", "alpha", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn := h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
			re := int64(1)
			if tc.atTurn {
				re = turn.Seq
			}
			h.sendRe("kept", "bravo", kindSay, "clean", []string{tc.to}, re)
			h.script("bravo", on(promptTurn, says(kindSay, "alpha")))
			h.script("alpha", on(promptFollow, says(kindDone, "owner")))
			res := h.playKept()
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			if got := len(h.launchesWith("bravo", promptTurn)) == 1; got != tc.launch {
				t.Fatalf("launched %v: %+v", got, h.calls())
			}
			wantErrors(t, h.messages("kept"))
		})
	}
}

func TestStallPromptGivesTheFindingAndAnExtendNamingItRefreshes(t *testing.T) {
	h := newHarness(t)
	cfg := stalled(h, abcRoster...)
	h.script("alpha", on(promptStall, withRe(says(kindExtend, "charlie"), "$re")), on(promptFollow, says(kindDone, "owner")))
	h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...)))
	h.script("bravo", on(promptFix, says(kindFixed, abcRoster...)))
	res, name := h.play(cfg)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	f := first(msgs, "bravo", kindFinding)
	if s := h.launchesWith("alpha", promptStall); len(s) != 1 || !strings.Contains(s[0].Stdin, reCommand("<extend or deadlock>", f.Seq)) {
		t.Fatalf("stall prompts %+v", s)
	}
	if reOf(first(msgs, "alpha", kindExtend)) != f.Seq || !strings.Contains(res.stderr, eventLine("extend", "seq", f.Seq, "to", "charlie")) {
		t.Fatalf("out\n%s", res.out)
	}
	wantErrors(t, msgs)
}

func TestExtendWithAWrongOrMissingReRefreshesNobodyAndTheDiscussionContinues(t *testing.T) {
	for _, re := range []string{"1", ""} {
		t.Run("re "+re, func(t *testing.T) {
			h := newHarness(t)
			cfg := stalled(h, abcRoster...)
			h.script("alpha",
				on(promptStall, withRe(says(kindExtend, "charlie"), re)),
				on(promptStall, withRe(says(kindExtend, "charlie"), "$re")),
				on(promptFollow, says(kindDone, "owner")),
			)
			h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...)))
			h.script("bravo", on(promptFix, says(kindFixed, abcRoster...)))
			res, name := h.play(cfg)
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			ext := ofKind(msgs, kindExtend)
			if len(ext) != 2 || len(h.launchesWith("alpha", promptStall)) != 2 || strings.Count(res.stderr, " event=extend ") != 1 {
				t.Fatalf("extends %+v\n%s", ext, res.out)
			}
			wantErrors(t, msgs, fact("alpha", classBadExtend, ext[0].Seq))
			if !strings.Contains(res.stderr, eventLine("error", "class", "bad extend", "member", "alpha", "seq", seqOf(ext[0]))) {
				t.Fatalf("out\n%s", res.out)
			}
		})
	}
}

func TestDeadlockWithAWrongOrMissingReIsBadThenNoDecisionAndWritesNoHalt(t *testing.T) {
	for _, re := range []string{"1", ""} {
		t.Run("re "+re, func(t *testing.T) {
			h := newHarness(t)
			cfg := stalled(h, abcRoster...)
			h.script("alpha", on(promptStall, withRe(says(kindDeadlock, "alpha", "bravo", "charlie", "owner"), re)))
			res, name := h.play(cfg)
			msgs := h.messages(name)
			f := first(msgs, "bravo", kindFinding)
			if res.err == nil || res.err.Error() != classNoDecision || !res.out.endedBy(stopProtocol) || !strings.Contains(res.stderr, eventLine("error", "class", classNoDecision, "member", "alpha", "seq", f.Seq)) {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			wantErrors(t, msgs, fact("alpha", classBadDeadlock, first(msgs, "alpha", kindDeadlock).Seq), fact("alpha", classNoDecision, f.Seq),
				protocolStopOn(t, msgs, fact("alpha", classNoDecision, f.Seq)))
			if c, _ := h.chat(name); c.Status != "open" || len(h.recordsOf(name).halts) != 0 || len(h.launchesWith("alpha", promptReport)) != 0 {
				t.Fatalf("status %s msgs %+v", c.Status, msgs)
			}
		})
	}
}

func TestFixedWithAWrongOrMissingReDoesNotCountAndTheFixIsHandedOff(t *testing.T) {
	for _, seatRe := range []string{"$re", "1", ""} {
		t.Run("seat re "+seatRe, func(t *testing.T) {
			h := newHarness(t)
			bravoFinds(h, abcRoster...)
			h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...)))
			h.script("bravo", on(promptFix, withRe(says(kindFixed, abcRoster...), "1")))
			h.script("alpha",
				on(promptDiscussion, says(kindAgree, abcRoster...)),
				on(promptFix, withRe(says(kindFixed, abcRoster...), seatRe)),
				on(promptFollow, says(kindDone, "owner")),
			)
			res, name := h.play(h.team("alpha", abcRoster...))
			msgs := h.messages(name)
			f := first(msgs, "bravo", kindFinding)
			if seatRe == "$re" {
				if res.err != nil || !strings.Contains(res.stderr, eventLine("fixed", "seq", f.Seq, "from", "alpha")) || res.out.outcome() != "done" {
					t.Fatalf("%v\n%s", res.err, res.out)
				}
				wantErrors(t, msgs)
				return
			}
			if res.err == nil || res.err.Error() != classNoFix {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			// Neither wrong fixed is named by an error. Only the handoff's miss is.
			wantErrors(t, msgs, fact("alpha", classNoFix, f.Seq), protocolStopOn(t, msgs, fact("alpha", classNoFix, f.Seq)))
		})
	}
}

// keptRejectedTurn stores a turn run rejects, then a valid turn to bravo that bravo answers.
func (h *harness) keptRejectedTurn(stored bool) client.Message {
	h.t.Helper()
	h.keptMembers(abcRoster...)
	bad := h.send("kept", "alpha", kindTurn, "nope", nil)
	if stored {
		h.storedErr("", classBadTurn, bad.Seq, "bad turn/"+seqOf(bad))
	}
	h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
	h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	return bad
}

func TestContinueReportsAStoredRejectedTurnOnceAndDoesNotCountIt(t *testing.T) {
	for _, stored := range []bool{true, false} {
		t.Run("stored "+map[bool]string{true: "error", false: "no error"}[stored], func(t *testing.T) {
			h := newHarness(t)
			bad := h.keptRejectedTurn(stored)
			cfg := h.continueKept()
			cfg.MaxTurns, cfg.MaxTurnsSet = 1, true
			out, _, err := h.runBounded(cfg)
			if err != nil || out.outcome() != "done" {
				t.Fatalf("%v\n%s", err, out)
			}
			msgs := h.messages("kept")
			wantErrors(t, msgs, fact("", classBadTurn, bad.Seq))
			if len(h.launchesWith("alpha", promptFollow)) != 1 {
				t.Fatalf("the valid turn was not acted on: %+v", h.calls())
			}
		})
	}
}

func TestContinueKeepsAStoredFactErrorWhateverItsWordsAndStoresNoSecondCopy(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup stores the transcript, and returns the fact an earlier process reported and the transaction id it took.
		setup   func(h *harness) (errorFact, string)
		outcome string
	}{
		{"no reply", func(h *harness) (errorFact, string) {
			turn := h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "charlie"}, parallel)
			h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
			h.script("charlie", on(promptTurn))
			return fact("charlie", classNoReply, turn.Seq), "no reply/charlie/" + seqOf(turn)
		}, outcomeDone},
		{"bad turn with no mode", func(h *harness) (errorFact, string) {
			bad := h.send("kept", "alpha", kindTurn, "nope", nil)
			h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
			h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
			return fact("", classBadTurn, bad.Seq), "bad turn/" + seqOf(bad)
		}, outcomeDone},
		{"bad turn naming a name outside the roster", func(h *harness) (errorFact, string) {
			turn := h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "zulu"}, parallel)
			h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
			return fact("zulu", classBadTurn, turn.Seq), "bad turn/zulu/" + seqOf(turn)
		}, outcomeDone},
		{"bad finding", func(h *harness) (errorFact, string) {
			review := h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
			bad := h.sendRe("kept", "charlie", kindFinding, "not mine", abcRoster, review.Seq)
			h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
			return fact("charlie", classBadFinding, bad.Seq), "bad finding/charlie/" + seqOf(bad)
		}, outcomeDone},
		{"unsettled", func(h *harness) (errorFact, string) {
			turn, f := h.reviewed()
			h.closed(turn, f)
			done := h.send("kept", "alpha", kindDone, "early", []string{"owner"})
			return fact("", classUnsettled, done.Seq), "unsettled/" + seqOf(done)
		}, outcomeUnsettled},
	} {
		for _, words := range []string{"this build's words", "another build's words"} {
			t.Run(tc.name+" in "+words, func(t *testing.T) {
				h := newHarness(t)
				h.keptMembers(abcRoster...)
				want, tx := tc.setup(h)
				body := want.sentence()
				if words == "another build's words" {
					body = "Worded differently."
				}
				stored := h.storedErrWorded(want, tx, body)
				h.script("alpha", on(promptFollow, says(kindDone, "owner")))
				res := h.playKept()
				if res.out.outcome() != tc.outcome || (tc.outcome == outcomeDone) != (res.err == nil) {
					t.Fatalf("%v\n%s", res.err, res.out)
				}
				errs := ofKind(h.messages("kept"), kindError)
				if len(errs) != 1 || !reflect.DeepEqual(errs[0], stored) {
					t.Fatalf("errors %+v, want only %+v", errs, stored)
				}
				if strings.Contains(res.stderr, " event=error ") {
					t.Fatalf("a second error event\n%s", res.stderr)
				}
			})
		}
	}
}

func TestRefusedDerivedErrorStopsTheRun(t *testing.T) {
	// Another caller took the derived id first with other content.
	for name, change := range map[string]func(*client.SendRequest){
		"kind":      func(r *client.SendRequest) { r.Kind = kindSay },
		"to":        func(r *client.SendRequest) { r.To = []string{fromOwner, "alpha"} },
		"class":     func(r *client.SendRequest) { r.Attributes = fact("charlie", classNoReply, 0).attributes() },
		"member":    func(r *client.SendRequest) { r.Attributes = fact("bravo", classBadFinding, 0).attributes() },
		"no member": func(r *client.SendRequest) { r.Attributes = fact("", classBadFinding, 0).attributes() },
		"re":        func(r *client.SendRequest) { *r.Re-- },
		"no re":     func(r *client.SendRequest) { r.Re = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			review := h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
			bad := h.sendRe("kept", "charlie", kindFinding, "not mine", abcRoster, review.Seq)
			h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
			f, re := fact("charlie", classBadFinding, bad.Seq), bad.Seq
			req := client.SendRequest{
				Chat: "kept", From: fromRun, To: []string{fromOwner}, Body: f.sentence(), Kind: kindError,
				TxID: "bad finding/charlie/" + seqOf(bad), Re: &re, Attributes: f.attributes(),
			}
			change(&req)
			if sent := h.do("send", req); sent.Outcome != bus.OutcomeOK {
				t.Fatal(sent.Reason)
			}
			before := len(h.messages("kept"))
			h.script("alpha", on(promptFollow, says(kindDone, "owner")))
			res := h.playKept()
			if !refusedFor(res.err, bus.ReasonKeyConflict) || !strings.Contains(res.err.Error(), "send error") || res.out.outcome() != "error" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			wantErrors(t, h.messages("kept")[before:], fact("", stopRefusal, 0))
			if c, _ := h.chat("kept"); c.Status != "open" {
				t.Fatalf("status %s", c.Status)
			}
		})
	}
}

func TestFailedReadOfAStoredFactErrorIsTheStopNotTheKeyConflict(t *testing.T) {
	h := newHarness(t)
	e, stderr := h.closingEngine()
	early := h.send("kept", "bravo", kindDone, "too soon", nil)
	f, tx := fact("bravo", classBadDone, early.Seq), factTx(classBadDone, seqOf(early))
	h.storedErrWorded(f, tx, "Worded differently.")
	e.addr = h.answerAll(bus.PathRead, http.StatusOK, `{"outcome":"unavailable","reason":"store is unavailable"}`)
	err := e.factErr(f.member, f.class, f.re, tx)
	if class, _ := stopCause(err); class != stopBus {
		t.Fatalf("stop class %q of %v, want %q", class, err, stopBus)
	}
	if strings.Contains(stderr.String(), " event=error ") {
		t.Fatalf("an error event\n%s", stderr.String())
	}
}

func TestUnsettledErrorNamesTheStoppingDoneAndAReplayStoresNoSecondCopy(t *testing.T) {
	h := newHarness(t)
	earlyDone(h)
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	if !errors.Is(res.err, ErrUnresolved) {
		t.Fatalf("err %v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	done := first(msgs, "alpha", kindDone)
	errs := ofKind(msgs, kindError)
	wantErrors(t, msgs, fact("", classUnsettled, done.Seq))
	if len(errs) != 1 || errs[0].TxID != "unsettled/"+seqOf(done) {
		t.Fatalf("errors %+v", errs)
	}
	cfg := h.continuing(name)
	_, stderr, err := h.runBounded(cfg)
	if !errors.Is(err, ErrUnresolved) || strings.Contains(stderr, " event=error ") {
		t.Fatalf("replay %v\n%s", err, stderr)
	}
	wantErrors(t, h.messages(name), fact("", classUnsettled, done.Seq))
}

func TestContinueSkipsAFinishedSetWhoseOnlyFindingIsRejected(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "charlie"}, parallel)
	bad := h.sendRe("kept", "bravo", kindFinding, "names the instructions", abcRoster, 1)
	h.send("kept", "bravo", kindSay, "found one", []string{"alpha"})
	h.send("kept", "charlie", kindSay, "clean", []string{"alpha"})
	next := h.send("kept", "alpha", kindTurn, "next", []string{"bravo"}, serial)
	h.script("bravo", on("next", says(kindSay, "alpha")))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	if sets := h.recordsOf("kept").sets; len(sets) != 1 || sets[0].Turn != next.Seq {
		t.Fatalf("sets %+v", sets)
	}
	if n := len(h.launchesWith("alpha", promptFollow)); n != 1 {
		t.Fatalf("follow-ups %d", n)
	}
	wantErrors(t, msgs, fact("bravo", classBadFinding, bad.Seq))
}

func TestRunNumbersItsChatFromOneBesideOtherChats(t *testing.T) {
	h := newHarness(t)
	if res := h.do("create", client.CreateRequest{Name: "earlier"}); res.Outcome != bus.OutcomeOK {
		t.Fatalf("create: %s", res.Reason)
	}
	for range 3 {
		h.send("earlier", "alpha", kindSay, "before the run", []string{})
	}
	h.review("alpha", "bravo")
	h.script("bravo", on(promptTurn, withRe(says(kindFinding, "alpha", "bravo"), "1"), says(kindSay, "alpha")))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	cctx, cancel := ctx()
	defer cancel()
	res := h.awaitRun(h.goRun(cctx, h.team("alpha", "alpha", "bravo")), 25*time.Second)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	var name string
	for _, c := range *h.do("list", struct{}{}).Chats {
		if c.Name != "earlier" {
			name = c.Name
		}
	}
	msgs := h.messages(name)
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("message %d has seq %d", i, m.Seq)
		}
	}
	turn := first(msgs, "alpha", kindTurn)
	c := h.launchesWith("bravo", promptTurn)
	if len(c) != 1 || !strings.Contains(c[0].Stdin, reCommand(kindFinding, turn.Seq)) {
		t.Fatalf("turn %d prompt %+v", turn.Seq, c)
	}
	// The finding named seq 1, the instructions, so the error names that finding by its seq in this chat.
	finding := first(msgs, "bravo", kindFinding)
	if e := ofKind(msgs, kindError); msgs[0].Kind != kindInstructions || len(e) != 1 || reOf(e[0]) != finding.Seq {
		t.Fatalf("first %+v errors %+v", msgs[0], e)
	}
}
