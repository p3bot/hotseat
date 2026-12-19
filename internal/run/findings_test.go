// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
	"github.com/p3bot/hotseat/internal/transcript"
)

// Text that tells one launch kind from another in a member prompt.
const (
	promptBoot       = "Join with hotseat chat join"
	promptTurn       = "mode: "
	promptFollow     = "The set has finished"
	promptDiscussion = "This is a discussion launch"
	promptStall      = "This is a stall launch"
	promptFix        = "This is a fix launch"
	promptReport     = "This is a report launch"
	promptAggregate  = "This is an aggregate launch"
)

// reviewBody is the body of the turn review posts. It opens with a heading, as a seat's turn does.
const reviewBody = "## Phase 1: review\nlook"

var (
	parallel = client.Attribute{Key: attrMode, Value: modeParallel}
	serial   = client.Attribute{Key: attrMode, Value: modeSerial}
	// oneGroup is a scripted aggregate that makes every finding one issue.
	oneGroup = []client.Attribute{{Key: attrGroup, Value: "$line:listed"}}
	// ownGroups is a scripted aggregate that makes each finding its own issue.
	ownGroups = []client.Attribute{{Key: attrGroup, Value: "$each:listed"}}
)

// script appends launch steps for name. Every scripted member joins on each launch.
func (h *harness) script(name string, steps ...stepFile) {
	if h.plan.Launch == nil {
		h.plan.Launch = map[string]runFile{}
	}
	r := h.plan.Launch[name]
	r.Join = true
	r.Steps = append(r.Steps, steps...)
	h.plan.Launch[name] = r
}

func on(prompt string, msgs ...messageFile) stepFile {
	return stepFile{On: prompt, Send: msgs}
}

// requiresRe are the kinds run rejects without the re their prompt gives.
var requiresRe = append([]string{kindFinding, kindPass, kindExtend, kindDeadlock, kindAggregate, kindFixed}, stanceKinds...)

// says is a scripted message of kind to names. A kind in requiresRe carries the first --re its prompt gives.
func says(kind string, to ...string) messageFile {
	m := messageFile{Kind: kind, To: to, Body: kind}
	if slices.Contains(requiresRe, kind) {
		m.Re = "$re"
	}
	return m
}

// withRe is m sent with re, which the fake fills as messageFile.Re describes.
func withRe(m messageFile, re string) messageFile {
	m.Re = re
	return m
}

// team is a fresh chat with roster names, each on a fake module, and seat.
func (h *harness) team(seat string, names ...string) runArgs {
	cfg := h.base()
	cfg.Agents = agentsOf(names...)
	cfg.Seat = seat
	cfg.Ticket = ""
	return cfg
}

// play runs cfg to its end and returns the result and the only chat's name.
func (h *harness) play(cfg runArgs) (runResult, string) {
	h.t.Helper()
	cctx, cancel := ctx()
	defer cancel()
	res := h.awaitRun(h.goRun(cctx, cfg), 25*time.Second)
	return res, h.only().Name
}

// review scripts the seat's boot to post one parallel review turn to names.
func (h *harness) review(seat string, names ...string) {
	h.script(seat, stepFile{On: promptBoot, Send: []messageFile{{Kind: kindTurn, To: names, Body: reviewBody, Attributes: []client.Attribute{parallel}}}})
}

func first(msgs []client.Message, from, kind string) client.Message {
	for _, m := range msgs {
		if m.From == from && m.Kind == kind {
			return m
		}
	}
	return client.Message{}
}

func ofKind(msgs []client.Message, kind string) []client.Message {
	var out []client.Message
	for _, m := range msgs {
		if m.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

// launchesWith are the launches of name whose prompt holds text, in call order.
func (h *harness) launchesWith(name, text string) []call {
	var out []call
	for _, c := range launches(h.calls(), name) {
		if strings.Contains(c.Stdin, text) {
			out = append(out, c)
		}
	}
	return out
}

// callIndex is the position of the first launch of name whose prompt holds text, or -1.
func (h *harness) callIndex(name, text string) int {
	for i, c := range h.calls() {
		if c.Kind == "launch" && strings.Contains(c.Stdin, "You are "+name+" ") && strings.Contains(c.Stdin, text) {
			return i
		}
	}
	return -1
}

// launchFor is the opening line of a launch prompt about finding f, such as a promptDiscussion launch.
func launchFor(launch string, f client.Message) string {
	return launch + " for " + transcript.Mention(f) + ".\n"
}

// aggregateList is the list of a set's findings an aggregate prompt gives.
func aggregateList(findings ...client.Message) string {
	out := "The set's findings:\n"
	for _, f := range findings {
		out += "- " + transcript.Mention(f) + "\n"
	}
	return out
}

// threadRead is the thread read command a protocol prompt gives in chat name for roots.
func threadRead(name string, roots ...client.Message) string {
	cmd := "hotseat chat read " + name
	for _, r := range roots {
		cmd += " --thread " + seqOf(r)
	}
	return cmd + " --limit 200\n"
}

func seqOf(m client.Message) string {
	return strconv.FormatInt(m.Seq, 10)
}

var abcRoster = []string{"alpha", "bravo", "charlie"}

// recordsOf is every decision record of the chat name.
func (h *harness) recordsOf(name string) records {
	h.t.Helper()
	res := h.do("records", client.RecordsRequest{Chat: name})
	if res.Outcome != bus.OutcomeOK {
		h.t.Fatalf("records: %s", res.Reason)
	}
	var r records
	r.add(res)
	return r
}

// record stores w, a record of the chat name, as an earlier run process would have.
func (h *harness) record(name string, w client.RecordWrite) {
	h.t.Helper()
	h.conduct(name, func(holder string) {
		if res := h.do("record", client.RecordRequest{Holder: holder, Record: w}); res.Outcome != bus.OutcomeOK {
			h.t.Fatalf("record %T: %s", w, res.Reason)
		}
	})
}

// settledBy is the announcement text for a settle of finding on a proposal of kind by proposer.
func settledBy(finding client.Message, kind, proposer string) string {
	outcome := "fix follows"
	if kind == kindDismiss {
		outcome = "dismissed"
	}
	return `Settled "` + finding.Body + `" (finding ` + seqOf(finding) + ") as proposed by " + proposer + " (" + kind + "): " + outcome + "."
}

// wantAnnounced fails unless msgs hold exactly one settled per settle record, from run to owner,
// with re the agreed proposal, a transaction id fixed by the finding, and no marker message.
func wantAnnounced(t *testing.T, msgs []client.Message, recs records) {
	t.Helper()
	for _, kind := range []string{"discuss", "issues", "halted"} {
		if n := len(ofKind(msgs, kind)); n != 0 {
			t.Fatalf("%d %s markers", n, kind)
		}
	}
	settled := ofKind(msgs, kindSettled)
	if len(settled) != len(recs.settles) {
		t.Fatalf("settled %d, settle records %d", len(settled), len(recs.settles))
	}
	for _, s := range recs.settles {
		i := slices.IndexFunc(settled, func(m client.Message) bool { return m.TxID == "settled/"+seqText(s.Finding) })
		if i < 0 {
			t.Fatalf("no announcement of finding %d in %+v", s.Finding, settled)
		}
		m := settled[i]
		if m.From != fromRun || slices.Compare(m.To, []string{fromOwner}) != 0 || reOf(m) != s.Proposal || m.Seq <= s.After {
			t.Fatalf("announcement %+v of settle %+v", m, s)
		}
	}
}

func TestSetWithNoFindingsWritesOnlyItsSetRecordThenTheFollowUp(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "bravo", "charlie")
	h.script("bravo", on(promptTurn, says(kindSay, "alpha")))
	h.script("charlie", on(promptTurn, says(kindSay, "alpha")))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	turn := first(msgs, "alpha", kindTurn)
	done := first(msgs, "alpha", kindDone)
	recs := h.recordsOf(name)
	if len(recs.sets) != 1 || recs.sets[0].Turn != turn.Seq || len(recs.sets[0].Findings) != 0 || recs.sets[0].After >= done.Seq ||
		len(recs.groupings)+len(recs.settles)+len(recs.fixes)+len(recs.halts) != 0 {
		t.Fatalf("records %+v turn %d done %d", recs, turn.Seq, done.Seq)
	}
	wantAnnounced(t, msgs, recs)
	follow := h.launchesWith("alpha", promptFollow)
	if len(follow) != 1 || !strings.Contains(follow[0].Stdin, "fixed: 0\n") {
		t.Fatalf("follow-ups %+v", follow)
	}
	wantErrors(t, msgs)
}

func TestTwoFindingsAreDiscussedInOrderAndFixedBeforeTheFollowUp(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "alpha", "bravo", "charlie")
	h.script("alpha",
		on(promptTurn, says(kindSay, "alpha")),
		on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: ownGroups, Re: "$re"}),
		on(promptDiscussion, says(kindAgree, abcRoster...)),
		on(promptDiscussion, says(kindAgree, abcRoster...)),
		stepFile{On: promptFollow, Send: []messageFile{{Kind: kindDone, To: []string{"owner"}, Body: "outcome: hold\nstub"}}},
	)
	h.script("bravo",
		on(promptTurn, says(kindFinding, abcRoster...), says(kindFinding, abcRoster...), says(kindSay, "alpha")),
		on(promptFix, says(kindFixed, abcRoster...)),
		on(promptFix, says(kindFixed, abcRoster...)),
	)
	h.script("charlie",
		on(promptTurn, says(kindSay, "alpha")),
		on(promptDiscussion, says(kindAgree, abcRoster...)),
		on(promptDiscussion, says(kindAgree, abcRoster...)),
	)
	res, name := h.play(h.team("alpha", abcRoster...))
	// A hold done with every finding resolved still exits zero.
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	recs := h.recordsOf(name)
	found := ofKind(msgs, kindFinding)
	settled := ofKind(msgs, kindSettled)
	fixed := ofKind(msgs, kindFixed)
	if len(found) != 2 || len(settled) != 2 || len(fixed) != 2 {
		t.Fatalf("findings %d settled %d fixed %d", len(found), len(settled), len(fixed))
	}
	f1, f2 := found[0], found[1]
	turn := first(msgs, "alpha", kindTurn)
	wantRecs := records{
		sets:      []client.Set{{Turn: turn.Seq, Findings: []int64{f1.Seq, f2.Seq}, After: recs.sets[0].After}},
		groupings: []client.Grouping{{Turn: turn.Seq, Drops: []client.Drop{}, After: recs.groupings[0].After}},
		settles: []client.Settle{
			{Finding: f1.Seq, Proposal: f1.Seq, ProposalKind: kindFinding, After: settled[0].Seq - 1},
			{Finding: f2.Seq, Proposal: f2.Seq, ProposalKind: kindFinding, After: settled[1].Seq - 1},
		},
		fixes: []client.Fix{
			{Finding: f1.Seq, SettledAfter: settled[0].Seq - 1, Fixed: fixed[0].Seq},
			{Finding: f2.Seq, SettledAfter: settled[1].Seq - 1, Fixed: fixed[1].Seq},
		},
		stops: []client.Stop{{Done: first(msgs, "alpha", kindDone).Seq}},
	}
	if fmt.Sprint(recs) != fmt.Sprint(wantRecs) || recs.sets[0].After < f2.Seq || recs.groupings[0].After < recs.sets[0].After {
		t.Fatalf("records %+v\nwant %+v", recs, wantRecs)
	}
	wantAnnounced(t, msgs, recs)
	if settled[0].Body != settledBy(f1, kindFinding, "bravo") || settled[1].Body != settledBy(f2, kindFinding, "bravo") ||
		!slices.IsSorted([]int64{settled[0].Seq, fixed[0].Seq, settled[1].Seq, fixed[1].Seq}) {
		t.Fatalf("order: %+v", msgs)
	}
	// Each discussion runs to its end before the next opens.
	f2First := h.callIndex("charlie", launchFor(promptDiscussion, f2))
	if f2First < h.callIndex("bravo", promptFix) || f2First < h.callIndex("alpha", launchFor(promptDiscussion, f1)) {
		t.Fatalf("second discussion overlapped the first: %+v", h.calls())
	}
	// Each prompt reads only its own finding's thread, so the first discussion's stances are not in the second's read.
	if c := h.launchesWith("charlie", promptDiscussion); len(c) != 2 ||
		!strings.Contains(c[0].Stdin, threadRead(name, f1)) || !strings.Contains(c[1].Stdin, threadRead(name, f2)) {
		t.Fatalf("charlie discussion prompts %+v", c)
	}
	follow := h.launchesWith("alpha", promptFollow)
	if len(follow) != 1 || !strings.Contains(follow[0].Stdin, "fixed: 2\n") || h.callIndex("alpha", promptFollow) < h.callIndex("charlie", launchFor(promptDiscussion, f2)) {
		t.Fatalf("follow-up %+v", follow)
	}
	for _, part := range []string{
		eventLine("finding", "seq", f1.Seq, "from", "bravo"),
		"event=stance kind=agree from=charlie seq=",
		eventLine("settled", "seq", f1.Seq),
		eventLine("fixed", "seq", f1.Seq, "from", "bravo"),
		eventLine("settled", "seq", f2.Seq),
	} {
		if !strings.Contains(res.stderr, part) {
			t.Fatalf("stderr has no %q\n%s", part, res.stderr)
		}
	}
	wantErrors(t, msgs)
}

func TestSoleLiveMemberSettlesItsFindingWithoutADiscussionLaunch(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "alpha", "bravo")
	h.script("alpha",
		on(promptTurn, says(kindFinding, "alpha", "bravo"), says(kindSay, "alpha")),
		on(promptFix, says(kindFixed, "alpha", "bravo")),
		on(promptFollow, says(kindDone, "owner")),
	)
	h.script("bravo", stepFile{On: promptTurn, Exit: 1})
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if n := len(h.launchesWith("alpha", promptDiscussion)) + len(h.launchesWith("bravo", promptDiscussion)); n != 0 {
		t.Fatalf("discussion launches %d", n)
	}
	msgs := h.messages(name)
	f := first(msgs, "alpha", kindFinding)
	if first(msgs, fromRun, kindSettled).Body != settledBy(f, kindFinding, "alpha") || len(ofKind(msgs, kindFixed)) != 1 {
		t.Fatalf("msgs %+v", msgs)
	}
	wantAnnounced(t, msgs, h.recordsOf(name))
}

// disputed scripts the worked example: a2 proposes bar over a1's foo, a1 objects until both budgets run out, and a3 agrees.
func disputed(h *harness) {
	all := []string{"a1", "a2", "a3"}
	h.review("a3", all...)
	h.script("a1", on(promptTurn, says(kindFinding, all...), says(kindSay, "a3")))
	for i := 0; i < 4; i++ {
		h.script("a1", on(promptDiscussion, says(kindObject, all...)))
	}
	h.script("a2",
		on(promptTurn, says(kindSay, "a3")),
		on(promptDiscussion, says(kindPropose, all...), says(kindPass, "a1")),
	)
	h.script("a3",
		on(promptTurn, says(kindSay, "a3")),
		on(promptDiscussion, says(kindAgree, all...)),
	)
}

func TestDisputedFindingStallsOnceAndSettlesOnTheAmendedProposal(t *testing.T) {
	h := newHarness(t)
	disputed(h)
	all := []string{"a1", "a2", "a3"}
	for i := 0; i < 4; i++ {
		h.script("a2", on(promptDiscussion, says(kindStand, all...)))
	}
	h.script("a1", on(promptDiscussion, says(kindAgree, all...)), on(promptFix, says(kindFixed, all...)))
	h.script("a3",
		on(promptStall, says(kindExtend, "a1", "a2")),
		on(promptFollow, says(kindDone, "owner")),
	)
	res, name := h.play(h.team("a3", all...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	f := first(msgs, "a1", kindFinding)
	bar := first(msgs, "a2", kindPropose)
	if s := ofKind(msgs, kindSettled); len(s) != 1 || s[0].Body != settledBy(f, kindPropose, "a2") || reOf(s[0]) != bar.Seq {
		t.Fatalf("settled %+v", s)
	}
	wantAnnounced(t, msgs, h.recordsOf(name))
	if fx := ofKind(msgs, kindFixed); len(fx) != 1 || fx[0].From != "a1" {
		t.Fatalf("fixed %+v", fx)
	}
	if strings.Count(res.stderr, " event=stall ") != 1 || len(h.launchesWith("a3", promptStall)) != 1 {
		t.Fatalf("stalls\n%s", res.stderr)
	}
	if !strings.Contains(res.stderr, eventLine("pass", "to", "a1", "from", "a2")) || !strings.Contains(res.stderr, eventLine("extend", "seq", f.Seq, "to", "a1 a2")) {
		t.Fatalf("stderr\n%s", res.stderr)
	}
	var stances []string
	for _, line := range strings.Split(res.stderr, "\n") {
		if _, rest, ok := strings.Cut(line, " event=stance kind="); ok {
			kind, _, _ := strings.Cut(rest, " ")
			stances = append(stances, kind)
		}
	}
	want := []string{"propose", "object", "agree", "stand", "object", "stand", "object", "stand", "object", "stand", "agree"}
	if slices.Compare(stances, want) != 0 {
		t.Fatalf("stances %v", stances)
	}
	if n := len(h.launchesWith("a1", promptDiscussion)); n != 5 {
		t.Fatalf("a1 discussion launches %d", n)
	}
	wantErrors(t, msgs)
}

func TestDeadlockHaltsReportsAndExitsUnresolved(t *testing.T) {
	h := newHarness(t)
	disputed(h)
	all := []string{"a1", "a2", "a3"}
	h.script("a3",
		on(promptStall, says(kindDeadlock, "a1", "a2", "a3", "owner")),
		stepFile{On: promptReport, Send: []messageFile{{Kind: kindDone, To: []string{"owner"}, Body: "outcome: hold\nreport"}}},
	)
	cfg := h.team("a3", all...)
	cfg.MaxSays, cfg.MaxSaysSet = 1, true
	res, name := h.play(cfg)
	if !errors.Is(res.err, ErrUnresolved) {
		t.Fatalf("err %v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	f := first(msgs, "a1", kindFinding)
	recs := h.recordsOf(name)
	if len(recs.halts) != 1 || recs.halts[0].Finding != f.Seq || recs.halts[0].After >= first(msgs, "a3", kindDone).Seq {
		t.Fatalf("halts %+v", recs.halts)
	}
	wantAnnounced(t, msgs, recs)
	if !res.out.stopIs(first(msgs, "a3", kindDone).Seq, []int64{f.Seq}, nil) || res.out.outcome() != outcomeDeadlock || res.out.endedBy("") || !strings.Contains(res.stderr, eventLine("deadlock", "seq", f.Seq, "from", "a3")) {
		t.Fatalf("out\n%s\nstderr\n%s", res.out, res.stderr)
	}
	// An unresolved stop is not an error stop.
	h.wantNoStopError(name)
	report := h.launchesWith("a3", promptReport)
	if len(report) != 1 || !strings.Contains(report[0].Stdin, "A deadlock on "+transcript.Mention(f)+" stopped the run.\n") || !strings.Contains(report[0].Stdin, "disagree: a1\n") {
		t.Fatalf("report %+v", report)
	}
	if len(h.launchesWith("a1", promptFix)) != 0 || len(h.launchesWith("a3", promptFollow)) != 0 {
		t.Fatal("a deadlock launched a fix or a follow-up")
	}
	// A deadlock is reported by the done and the exit status, not by an unsettled error.
	wantErrors(t, msgs)
	if c, _ := h.chat(name); c.Status != "closed" {
		t.Fatalf("status %s", c.Status)
	}
}

// earlyDone has the seat post done in place of its discussion stance on bravo's finding.
func earlyDone(h *harness) {
	h.review("alpha", "bravo")
	h.script("bravo", on(promptTurn, says(kindFinding, "alpha", "bravo"), says(kindSay, "alpha")))
	h.script("alpha", on(promptDiscussion, says(kindDone, "owner")))
}

func TestEarlyDoneWithAnOpenFindingExitsUnsettledAndAReplayMatches(t *testing.T) {
	h := newHarness(t)
	earlyDone(h)
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	if !errors.Is(res.err, ErrUnresolved) {
		t.Fatalf("err %v\n%s", res.err, res.out)
	}
	f := first(h.messages(name), "bravo", kindFinding)
	done := first(h.messages(name), "alpha", kindDone)
	unresolved := func(out *recorder) bool {
		return out.stopIs(done.Seq, []int64{f.Seq}, nil) && out.outcome() == outcomeUnsettled
	}
	if !unresolved(res.out) || strings.Count(res.stderr, eventLine("error", "class", classUnsettled, "seq", done.Seq)) != 1 {
		t.Fatalf("out\n%s\nstderr\n%s", res.out, res.stderr)
	}
	unsettled := fact("", classUnsettled, first(h.messages(name), "alpha", kindDone).Seq)
	wantErrors(t, h.messages(name), unsettled)
	for range 2 {
		out, stderr, err := h.runBounded(h.continuing(name))
		if !errors.Is(err, ErrUnresolved) || !unresolved(out) || strings.Contains(stderr, "event=error") {
			t.Fatalf("replay %v\n%s\n%s", err, out, stderr)
		}
		wantErrors(t, h.messages(name), unsettled)
	}
}

func TestSettledChangeWithNoFixedAtTheStopIsUnfixed(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "bravo")
	h.script("bravo", on(promptTurn, says(kindFinding, "alpha", "bravo"), says(kindSay, "alpha")), on(promptFix))
	h.script("alpha", on(promptDiscussion, says(kindAgree, "alpha", "bravo")), on(promptFix, says(kindDone, "owner")))
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	f := first(h.messages(name), "bravo", kindFinding)
	done := first(h.messages(name), "alpha", kindDone)
	if !errors.Is(res.err, ErrUnresolved) || !res.out.stopIs(done.Seq, nil, []int64{f.Seq}) || res.out.outcome() != outcomeUnsettled {
		t.Fatalf("err %v\n%s", res.err, res.out)
	}
	if !strings.Contains(res.stderr, eventLine("error", "class", classUnsettled, "seq", done.Seq)) {
		t.Fatalf("stderr\n%s", res.stderr)
	}
}

func TestFixedStoredAfterTheStoppingDoneDoesNotCount(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "alpha", "bravo")
	h.script("alpha",
		on(promptTurn, says(kindFinding, "alpha", "bravo"), says(kindSay, "alpha")),
		on(promptFix, says(kindDone, "owner"), says(kindFixed, "alpha", "bravo")),
	)
	h.script("bravo", on(promptTurn, says(kindSay, "alpha")), on(promptDiscussion, says(kindAgree, "alpha", "bravo")))
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	msgs := h.messages(name)
	f := first(msgs, "alpha", kindFinding)
	if first(msgs, "alpha", kindFixed).Seq < first(msgs, "alpha", kindDone).Seq {
		t.Fatalf("fixed before done: %+v", msgs)
	}
	done := first(msgs, "alpha", kindDone)
	if !errors.Is(res.err, ErrUnresolved) || !res.out.stopIs(done.Seq, nil, []int64{f.Seq}) {
		t.Fatalf("err %v\n%s", res.err, res.out)
	}
	cfg := h.continuing(name)
	out, _, err := h.runBounded(cfg)
	if !errors.Is(err, ErrUnresolved) || !out.stopIs(done.Seq, nil, []int64{f.Seq}) {
		t.Fatalf("replay %v\n%s", err, out)
	}
	wantErrors(t, h.messages(name), fact("", classUnsettled, first(msgs, "alpha", kindDone).Seq))
}

// bravoFinds scripts bravo's review of the seat alpha's turn to every name as one finding.
func bravoFinds(h *harness, names ...string) {
	h.review("alpha", names[1:]...)
	h.script("bravo", on(promptTurn, says(kindFinding, names...), says(kindSay, "alpha")))
	for _, n := range names[2:] {
		h.script(n, on(promptTurn, says(kindSay, "alpha")))
	}
}

// settles scripts the rest of a discussion: each name agrees, bravo fixes, and alpha ends the run.
func settles(h *harness, names []string, agree ...string) {
	for _, n := range agree {
		h.script(n, on(promptDiscussion, says(kindAgree, names...)))
	}
	h.script("bravo", on(promptFix, says(kindFixed, names...)))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
}

func TestStanceWindowViolationsReportAndLeaveTheProposal(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *harness)
		// The error states class about from, and names from's first message of kind when kind is set.
		class string
		from  string
		kind  string
	}{
		{
			name: "zero stances",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classNoStance, from: "charlie",
		},
		{
			name: "two stances",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, says(kindObject, abcRoster...), says(kindAgree, abcRoster...)))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classExtraStance, from: "charlie",
		},
		{
			name: "stance from a member who is not the speaker",
			setup: func(h *harness) {
				h.plan.Launch["charlie"] = runFile{Join: true, Steps: []stepFile{
					on(promptTurn, says(kindAgree, abcRoster...), says(kindSay, "alpha")),
				}}
				settles(h, abcRoster, "charlie", "alpha")
			},
			class: classBadStance, from: "charlie", kind: kindAgree,
		},
		{
			name: "proposer agree",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, says(kindObject, abcRoster...)))
				h.script("bravo", on(promptDiscussion, says(kindAgree, abcRoster...)), on(promptDiscussion, says(kindStand, abcRoster...)))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classBadStance, from: "bravo", kind: kindAgree,
		},
		{
			name: "stance with a wrong re",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, withRe(says(kindAgree, abcRoster...), "1")))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classBadStance, from: "charlie", kind: kindAgree,
		},
		{
			name: "stance with no re",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, withRe(says(kindAgree, abcRoster...), "")))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classBadStance, from: "charlie", kind: kindAgree,
		},
		{
			name: "two stances, one with no re",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...), withRe(says(kindObject, abcRoster...), "")))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classExtraStance, from: "charlie",
		},
		{
			name: "two stances, one with a wrong re",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, withRe(says(kindAgree, abcRoster...), "$re"), withRe(says(kindObject, abcRoster...), "1")))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classExtraStance, from: "charlie",
		},
		{
			name: "stand from a member who is not the proposer",
			setup: func(h *harness) {
				h.script("charlie", on(promptDiscussion, says(kindStand, abcRoster...)))
				settles(h, abcRoster, "alpha", "charlie")
			},
			class: classBadStance, from: "charlie", kind: kindStand,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			bravoFinds(h, abcRoster...)
			tc.setup(h)
			res, name := h.play(h.team("alpha", abcRoster...))
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			// An error no message caused names the finding under discussion, the root of its launch's thread.
			cause := first(msgs, "bravo", kindFinding)
			if tc.kind != "" {
				cause = first(msgs, tc.from, tc.kind)
			}
			want, group := fact(tc.from, tc.class, cause.Seq), eventLine("error", "class", tc.class, "member", tc.from, "seq", cause.Seq)
			wantErrors(t, msgs, want)
			if !strings.Contains(res.stderr, group) {
				t.Fatalf("no event %q\n%s", group, res.stderr)
			}
			f := first(msgs, "bravo", kindFinding)
			if s := ofKind(msgs, kindSettled); len(s) != 1 || s[0].Body != settledBy(f, kindFinding, "bravo") || reOf(s[0]) != f.Seq {
				t.Fatalf("settled %+v", s)
			}
		})
	}
}

var abcd = []string{"alpha", "bravo", "charlie", "delta"}

func TestPassTakesEffectOnlyFromOneStanceToOneEligibleMember(t *testing.T) {
	pass := func(to ...string) messageFile { return says(kindPass, to...) }
	agree := says(kindAgree, abcd...)
	cases := []struct {
		name string
		// launch is charlie's first discussion launch.
		launch []messageFile
		bad    int
		// next is who speaks after charlie: alpha when the pass took effect, delta by the roster order.
		next string
	}{
		{name: "to an eligible member", launch: []messageFile{agree, pass("alpha")}, next: "alpha"},
		{name: "with no stance", launch: []messageFile{pass("alpha")}, bad: 1, next: "delta"},
		{name: "naming two members", launch: []messageFile{agree, pass("alpha", "delta")}, bad: 1, next: "delta"},
		{name: "to the passer", launch: []messageFile{agree, pass("charlie")}, bad: 1, next: "delta"},
		{name: "outside the roster", launch: []messageFile{agree, pass("zed")}, bad: 1, next: "delta"},
		{name: "to the proposer with no objection", launch: []messageFile{agree, pass("bravo")}, bad: 1, next: "delta"},
		{name: "twice", launch: []messageFile{agree, pass("alpha"), pass("alpha")}, bad: 2, next: "delta"},
		{name: "with a wrong re", launch: []messageFile{agree, withRe(pass("alpha"), "1")}, bad: 1, next: "delta"},
		{name: "with no re", launch: []messageFile{agree, withRe(pass("alpha"), "")}, bad: 1, next: "delta"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			bravoFinds(h, abcd...)
			h.script("charlie", stepFile{On: promptDiscussion, Send: tc.launch})
			settles(h, abcd, "charlie", "alpha", "delta")
			res, name := h.play(h.team("alpha", abcd...))
			if res.err != nil {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			var want []errorFact
			for _, p := range ofKind(msgs, kindPass) {
				if len(want) < tc.bad {
					want = append(want, fact("charlie", classBadPass, p.Seq))
				}
			}
			if tc.next == "delta" && tc.launch[0].Kind == kindPass {
				want = append([]errorFact{fact("charlie", classNoStance, first(msgs, "bravo", kindFinding).Seq)}, want...)
			}
			wantErrors(t, msgs, want...)
			a, d := h.callIndex("alpha", promptDiscussion), h.callIndex("delta", promptDiscussion)
			if (tc.next == "alpha") != (a < d) {
				t.Fatalf("alpha at %d delta at %d, want %s next", a, d, tc.next)
			}
			if got := strings.Contains(res.stderr, eventLine("pass", "to", "alpha", "from", "charlie")); got != (tc.bad == 0) {
				t.Fatalf("pass event %v\n%s", got, res.stderr)
			}
		})
	}
}

func TestPassOutsideADiscussionLaunchIsReported(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	settles(h, abcRoster, "charlie", "alpha")
	h.plan.Launch["bravo"] = runFile{Join: true, Steps: []stepFile{
		on(promptTurn, says(kindFinding, abcRoster...), says(kindSay, "alpha")),
		on(promptFix, says(kindFixed, abcRoster...), says(kindPass, "charlie")),
	}}
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	wantErrors(t, msgs, fact("bravo", classBadPass, first(msgs, "bravo", kindPass).Seq))
}

func TestTimedOutFinderHandsTheFixToTheSeatAndASecondMissStops(t *testing.T) {
	for _, seatFixes := range []bool{true, false} {
		t.Run(fmt.Sprintf("seat fixes %v", seatFixes), func(t *testing.T) {
			h := newHarness(t)
			h.review("alpha", "bravo", "charlie")
			h.script("bravo", stepFile{On: promptTurn, Send: []messageFile{says(kindFinding, abcRoster...), says(kindSay, "alpha")}, Exit: 1})
			h.script("charlie", on(promptTurn, says(kindSay, "alpha")), on(promptDiscussion, says(kindAgree, abcRoster...)))
			h.script("alpha", on(promptDiscussion, says(kindAgree, abcRoster...)))
			if seatFixes {
				h.script("alpha", on(promptFix, says(kindFixed, abcRoster...)), on(promptFollow, says(kindDone, "owner")))
			} else {
				h.script("alpha", on(promptFix))
			}
			res, name := h.play(h.team("alpha", abcRoster...))
			msgs := h.messages(name)
			f := first(msgs, "bravo", kindFinding)
			if seatFixes {
				if res.err != nil || !strings.Contains(res.stderr, eventLine("fixed", "seq", f.Seq, "from", "alpha")) {
					t.Fatalf("%v\n%s", res.err, res.stderr)
				}
				return
			}
			if res.err == nil || res.err.Error() != classNoFix || res.out.outcome() != "error" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			if !strings.Contains(res.stderr, eventLine("error", "class", "no fix", "member", "alpha", "seq", f.Seq)) || !slices.Contains(facts(msgs), fact("alpha", classNoFix, f.Seq)) {
				t.Fatalf("no fix not reported\n%s", res.out)
			}
			if c, _ := h.chat(name); c.Status != "open" {
				t.Fatalf("status %s", c.Status)
			}
		})
	}
}

// stalled scripts a finding by bravo that stalls with charlie out of budget after one objection, under --max-says 1.
func stalled(h *harness, names ...string) runArgs {
	bravoFinds(h, names...)
	h.script("charlie", on(promptDiscussion, says(kindObject, names...)))
	h.script("alpha", on(promptDiscussion, says(kindAgree, names...)))
	h.script("bravo", on(promptDiscussion, says(kindStand, names...)))
	cfg := h.team("alpha", names...)
	cfg.MaxSays, cfg.MaxSaysSet = 1, true
	return cfg
}

func TestExtendRefreshesLiveNamesAndReportsTheRest(t *testing.T) {
	h := newHarness(t)
	cfg := stalled(h, abcd...)
	h.plan.Launch["delta"] = runFile{Join: true, Steps: []stepFile{{On: promptTurn, Exit: 1}}}
	h.script("alpha",
		on(promptStall, says(kindExtend)),
		on(promptStall, says(kindExtend, "charlie", "delta", "zed")),
	)
	h.script("charlie", on(promptDiscussion, says(kindAgree, abcd...)))
	h.script("bravo", on(promptFix, says(kindFixed, abcd...)))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res, name := h.play(cfg)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	ext := ofKind(msgs, kindExtend)
	f := first(msgs, "bravo", kindFinding)
	if len(ext) != 2 || len(h.launchesWith("alpha", promptStall)) != 2 {
		t.Fatalf("extends %+v", ext)
	}
	wantErrors(t, msgs,
		fact("delta", classProcessExit, 0),
		fact("alpha", classBadExtend, ext[0].Seq),
		fact("delta", classBadExtend, ext[1].Seq),
		fact("zed", classBadExtend, ext[1].Seq),
	)
	if !strings.Contains(res.stderr, eventLine("error", "class", classProcessExit, "member", "delta")) {
		t.Fatalf("no timeout event\n%s", res.stderr)
	}
	if !strings.Contains(res.stderr, eventLine("extend", "seq", f.Seq, "to", "charlie")) || strings.Count(res.stderr, " event=extend ") != 1 {
		t.Fatalf("stderr\n%s", res.stderr)
	}
	if !strings.Contains(res.stderr, eventLine("error", "class", "bad extend", "member", "zed", "seq", seqOf(ext[1]))) {
		t.Fatalf("out\n%s", res.out)
	}
}

func TestDeadlockOutsideAStallLaunchIsReportedAndHaltsNothing(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...), says(kindDeadlock, "alpha", "bravo", "charlie", "owner")))
	h.script("alpha", on(promptDiscussion, says(kindAgree, abcRoster...), says(kindDeadlock, "alpha", "bravo", "charlie", "owner")))
	h.script("bravo", on(promptFix, says(kindFixed, abcRoster...)))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	dl := ofKind(msgs, kindDeadlock)
	wantErrors(t, msgs, fact("charlie", classBadDeadlock, dl[0].Seq), fact("alpha", classBadDeadlock, dl[1].Seq))
	if len(h.recordsOf(name).halts) != 0 || !strings.Contains(res.stderr, eventLine("error", "class", "bad deadlock", "member", "charlie", "seq", seqOf(dl[0]))) {
		t.Fatalf("out\n%s", res.out)
	}
}

func TestSeatThatTimesOutInItsStallLaunchHandsTheStallToTheBackup(t *testing.T) {
	h := newHarness(t)
	cfg := stalled(h, abcRoster...)
	h.script("alpha", stepFile{On: promptStall, Exit: 1})
	h.script("bravo",
		on(promptStall, says(kindExtend, "charlie")),
		on(promptFix, says(kindFixed, abcRoster...)),
		on("alpha is timed-out. You are the acting seat."),
		on(promptFollow, says(kindDone, "owner")),
	)
	h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...)))
	res, name := h.play(cfg)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if len(h.launchesWith("alpha", promptStall)) != 1 || len(h.launchesWith("bravo", promptStall)) != 1 {
		t.Fatalf("stall launches %+v", h.calls())
	}
	msgs := h.messages(name)
	wantErrors(t, msgs, fact("alpha", classProcessExit, 0))
	if len(ofKind(msgs, kindSettled)) != 1 || len(h.recordsOf(name).halts) != 0 {
		t.Fatalf("msgs %+v", msgs)
	}
}

func TestStallLaunchWithNoSingleDecisionStopsWithTheChatOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		msgs []messageFile
	}{
		{"neither", nil},
		{"both", []messageFile{says(kindExtend, "charlie"), says(kindDeadlock, "alpha", "bravo", "charlie", "owner")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			cfg := stalled(h, abcRoster...)
			h.script("alpha", stepFile{On: promptStall, Send: tc.msgs})
			res, name := h.play(cfg)
			if res.err == nil || res.err.Error() != classNoDecision || !res.out.endedBy(stopProtocol) {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			f := first(msgs, "bravo", kindFinding)
			if !strings.Contains(res.stderr, eventLine("error", "class", classNoDecision, "member", "alpha", "seq", f.Seq)) {
				t.Fatalf("stderr\n%s", res.stderr)
			}
			wantErrors(t, msgs, fact("alpha", classNoDecision, f.Seq), protocolStopOn(t, msgs, fact("alpha", classNoDecision, f.Seq)))
			if c, _ := h.chat(name); c.Status != "open" || len(h.recordsOf(name).halts) != 0 {
				t.Fatalf("status %s", c.Status)
			}
		})
	}
}

func TestStallAndReportPromptsListEveryAskOfTheDiscussion(t *testing.T) {
	h := newHarness(t)
	cfg := stalled(h, abcRoster...)
	h.script("alpha",
		on(promptStall, says(kindAsk, "owner"), says(kindExtend, "zulu")),
		on(promptStall, says(kindDeadlock, "alpha", "bravo", "charlie", "owner")),
		stepFile{On: promptReport, Send: []messageFile{{Kind: kindDone, To: []string{"owner"}, Body: "outcome: hold\nreport"}}},
	)
	res, name := h.play(cfg)
	if !errors.Is(res.err, ErrUnresolved) {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	f, a := first(msgs, "bravo", kindFinding), first(msgs, "alpha", kindAsk)
	ask := "- " + transcript.Mention(a) + "\n"
	// The stall and report reads take each ask as a root, because an ask's re may lie outside the thread.
	stalls := h.launchesWith("alpha", promptStall)
	if len(stalls) != 2 || strings.Contains(stalls[0].Stdin, "ask") || !strings.Contains(stalls[1].Stdin, ask) ||
		!strings.Contains(stalls[0].Stdin, threadRead(name, f)) || !strings.Contains(stalls[1].Stdin, threadRead(name, f, a)) {
		t.Fatalf("stall prompts %+v", stalls)
	}
	if report := h.launchesWith("alpha", promptReport)[0].Stdin; !strings.Contains(report, ask) || !strings.Contains(report, threadRead(name, f, a)) {
		t.Fatalf("report prompt %s", report)
	}
}

func TestReportLaunchWithNoDoneStopsWithTheChatOpen(t *testing.T) {
	h := newHarness(t)
	cfg := stalled(h, abcRoster...)
	h.script("alpha", on(promptStall, says(kindDeadlock, "alpha", "bravo", "charlie", "owner")), on(promptReport))
	res, name := h.play(cfg)
	msgs := h.messages(name)
	f := first(msgs, "bravo", kindFinding)
	if res.err == nil || res.err.Error() != classNoReport || !strings.Contains(res.stderr, eventLine("error", "class", "no report", "member", "alpha", "seq", f.Seq)) {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if c, _ := h.chat(name); c.Status != "open" {
		t.Fatalf("status %s", c.Status)
	}
	wantErrors(t, msgs, fact("alpha", classNoReport, f.Seq), protocolStopOn(t, msgs, fact("alpha", classNoReport, f.Seq)))
}

func TestFindingOutsideARunningSetIsReportedAndOpensNothing(t *testing.T) {
	h := newHarness(t)
	h.script("alpha",
		on(promptBoot, says(kindFinding, abcRoster...), messageFile{Kind: kindTurn, To: []string{"bravo"}, Body: reviewBody, Attributes: []client.Attribute{parallel}}),
		on(promptFollow, says(kindDone, "owner")),
	)
	h.script("bravo", on(promptTurn, says(kindSay, "alpha")))
	// The instructions, alpha's finding, and alpha's turn are seqs 1 to 3, so charlie's finding names the turn.
	h.script("charlie", on(promptBoot, withRe(says(kindFinding, abcRoster...), "3")))
	// charlie sends after alpha's turn exists and before bravo ends the set, so its finding lies in a set it is not a recipient of.
	h.hold("charlie")
	h.hold("bravo")
	cctx, cancel := ctx()
	defer cancel()
	ch := h.goRun(cctx, h.team("alpha", abcRoster...))
	name := h.waitName()
	h.awaitBody(name, reviewBody)
	h.release("charlie")
	deadline := time.Now().Add(8 * time.Second)
	for first(h.messages(name), "charlie", kindFinding).Seq == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	h.release("bravo")
	res := h.awaitRun(ch, 20*time.Second)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	none, outsider := first(msgs, "alpha", kindFinding), first(msgs, "charlie", kindFinding)
	if turn := first(msgs, "alpha", kindTurn); outsider.Seq < turn.Seq || reOf(outsider) != turn.Seq {
		t.Fatalf("charlie's finding came before the turn: %+v", msgs)
	}
	wantErrors(t, msgs, fact("alpha", classBadFinding, none.Seq), fact("charlie", classBadFinding, outsider.Seq))
	if len(ofKind(msgs, kindSettled)) != 0 || strings.Contains(res.stderr, " event=finding ") {
		t.Fatalf("a bad finding opened a discussion\n%s", res.stderr)
	}
	for _, f := range []client.Message{none, outsider} {
		if group := eventLine("error", "class", classBadFinding, "member", f.From, "seq", f.Seq); !strings.Contains(res.stderr, group) {
			t.Fatalf("no %q\n%s", group, res.stderr)
		}
	}
}

// keptMembers creates kept with roster and seat alpha, each member joined and exited with a session.
func (h *harness) keptMembers(roster ...string) {
	h.t.Helper()
	h.keptChat(roster...)
	launched, exited := statusLaunched, statusExited
	for _, name := range roster {
		h.setMember("kept", name, launched, nil)
		h.do("join", client.JoinRequest{Chat: "kept", Name: name})
		h.setMember("kept", name, exited, nil)
		n, s := name, "sess-"+name
		h.setSession("kept", n, s)
	}
}

// reviewed stores alpha's review turn to bravo and charlie, bravo's finding, and both answers.
func (h *harness) reviewed() (turn, finding client.Message) {
	turn = h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "charlie"}, parallel)
	finding = h.sendRe("kept", "bravo", kindFinding, "foo", abcRoster, turn.Seq)
	h.send("kept", "bravo", kindSay, "found one", []string{"alpha"})
	h.send("kept", "charlie", kindSay, "clean", []string{"alpha"})
	return turn, finding
}

// storedErr stores an error from run in kept, as an earlier process would have, under tx.
func (h *harness) storedErr(member, class string, re int64, tx string) client.Message {
	h.t.Helper()
	return h.storedErrWorded(fact(member, class, re), tx, fact(member, class, re).sentence())
}

// storedErrWorded is storedErr with body in place of this build's sentence.
func (h *harness) storedErrWorded(f errorFact, tx, body string) client.Message {
	h.t.Helper()
	re := f.re
	res := h.do("send", client.SendRequest{
		Chat: "kept", From: fromRun, To: []string{fromOwner}, Body: body, TxID: tx, Kind: kindError, Re: &re,
		Attributes: f.attributes(),
	})
	if res.Outcome != bus.OutcomeOK || res.Message == nil {
		h.t.Fatalf("send error: %s", res.Reason)
	}
	return *res.Message
}

// closed writes the set record of turn with its findings, as an earlier process would have.
func (h *harness) closed(turn client.Message, findings ...client.Message) {
	h.t.Helper()
	h.record("kept", client.SetRecord{Chat: "kept", Turn: turn.Seq, Findings: seqs(findings)})
}

// settledOn writes the settle record of f on f itself, as an earlier process would have before announcing it.
func (h *harness) settledOn(f client.Message) {
	h.t.Helper()
	h.record("kept", client.SettleRecord{Chat: "kept", Finding: f.Seq, Proposal: f.Seq, ProposalKind: kindFinding})
}

// finishes scripts the discussion of bravo's finding to its fix and alpha's done.
func finishes(h *harness) {
	settles(h, abcRoster, "charlie", "alpha")
}

func (h *harness) playKept() runResult {
	h.t.Helper()
	cctx, cancel := ctx()
	defer cancel()
	return h.awaitRun(h.goRun(cctx, h.continueKept()), 25*time.Second)
}

func TestContinueBeforeTheSetRecordFinishesTheSetBeforeTheSeatsLaterTurn(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, _ := h.reviewed()
	h.send("kept", "alpha", kindTurn, "later", []string{"charlie"}, serial)
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	recs := h.recordsOf("kept")
	if len(recs.sets) != 1 || recs.sets[0].Turn != turn.Seq || len(recs.fixes) != 1 {
		t.Fatalf("records %+v", recs)
	}
	wantAnnounced(t, msgs, recs)
	if len(ofKind(msgs, kindSettled)) != 1 || len(ofKind(msgs, kindFixed)) != 1 || len(h.launchesWith("alpha", promptFollow)) != 1 {
		t.Fatalf("msgs %+v", msgs)
	}
	if len(h.launchesWith("charlie", "later")) != 0 || len(h.launchesWith("bravo", promptTurn)) != 0 {
		t.Fatalf("calls %+v", h.calls())
	}
}

func TestContinueWithoutRecordsOrFindingsSkipsAnAnsweredTurn(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
	h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
	next := h.send("kept", "alpha", kindTurn, "next", []string{"bravo"}, serial)
	h.script("bravo", on("next", says(kindSay, "alpha")))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res := h.playKept()
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if sets := h.recordsOf("kept").sets; len(sets) != 1 || sets[0].Turn != next.Seq {
		t.Fatalf("sets %+v", sets)
	}
	if n := len(h.launchesWith("alpha", promptFollow)); n != 1 {
		t.Fatalf("follow-ups %d", n)
	}
}

func TestContinueMidDiscussionRestartsTheOpenFindingAndItsFollowUp(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.sendRe("kept", "charlie", kindAgree, "yes", abcRoster, f.Seq)
	// A turn posted in a stall launch is stored before the discussions end, so it is not the follow-up.
	h.send("kept", "alpha", kindTurn, "later", []string{"charlie"}, serial)
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	// The agree stored before the restart is discounted by run's restarted, which every launch of the discussion names.
	if disc := h.launchesWith("charlie", promptDiscussion); len(disc) != 1 || len(h.launchesWith("alpha", promptDiscussion)) != 1 {
		t.Fatalf("charlie discussion %+v", disc)
	}
	h.wantRestarted(first(h.messages("kept"), fromRun, kindRestarted))
	if len(h.recordsOf("kept").sets) != 1 || len(h.launchesWith("alpha", promptFollow)) != 1 {
		t.Fatalf("calls %+v", h.calls())
	}
	wantAnnounced(t, h.messages("kept"), h.recordsOf("kept"))
	wantErrors(t, h.messages("kept"))
}

func TestContinueAfterASettleRecordAnnouncesItOnceAndRunsTheFixAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored func(client.Message) string
	}{
		{"not announced", nil},
		{"announced", func(f client.Message) string { return settledBy(f, kindFinding, "bravo") }},
		{"announced in another build's words", func(f client.Message) string { return "Settled finding " + seqOf(f) + ", worded differently." }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			continueAfterSettle(t, tc.stored)
		})
	}
}

// continueAfterSettle continues a run whose settle record is stored. A non-nil stored gives the body already announced.
func continueAfterSettle(t *testing.T, stored func(client.Message) string) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.settledOn(f)
	want := settledBy(f, kindFinding, "bravo")
	if stored != nil {
		want = stored(f)
		re := f.Seq
		res := h.do("send", client.SendRequest{
			Chat: "kept", From: fromRun, To: []string{fromOwner}, Body: want,
			TxID: "settled/" + seqOf(f), Kind: kindSettled, Re: &re,
		})
		if res.Outcome != bus.OutcomeOK {
			t.Fatal(res.Reason)
		}
	}
	finishes(h)
	res := h.playKept()
	if res.err != nil || !strings.Contains(res.stderr, eventLine("fixed", "seq", f.Seq, "from", "bravo")) || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if n := len(h.launchesWith("charlie", promptDiscussion)) + len(h.launchesWith("alpha", promptDiscussion)); n != 0 {
		t.Fatalf("discussion launches %d", n)
	}
	msgs := h.messages("kept")
	recs := h.recordsOf("kept")
	wantAnnounced(t, msgs, recs)
	settled := first(msgs, fromRun, kindSettled)
	if settled.Body != want || settled.Seq > first(msgs, "bravo", kindFixed).Seq {
		t.Fatalf("announcement %+v is not before the fix", settled)
	}
	if len(recs.fixes) != 1 || recs.fixes[0].Fixed != first(msgs, "bravo", kindFixed).Seq {
		t.Fatalf("fixes %+v", recs.fixes)
	}
	// A further continuation finds the announcement stored and sends no second copy.
	out, _, err := h.runBounded(h.continueKept())
	if err != nil || out.outcome() != "done" || len(ofKind(h.messages("kept"), kindSettled)) != 1 {
		t.Fatalf("replay %v\n%s", err, out)
	}
}

func TestSettleAndHaltNameOnlyAKeptFindingOfAGroupedSet(t *testing.T) {
	for _, halt := range []bool{false, true} {
		t.Run(fmt.Sprintf("halt %v", halt), func(t *testing.T) {
			h := newHarness(t)
			h.review("alpha", "bravo", "charlie")
			h.script("bravo", on(promptTurn, says(kindFinding, abcRoster...), says(kindFinding, abcRoster...), says(kindSay, "alpha")))
			h.script("charlie", on(promptTurn, says(kindSay, "alpha")))
			h.script("alpha", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "$re"}))
			cfg := h.team("alpha", abcRoster...)
			if halt {
				h.script("charlie", on(promptDiscussion, says(kindObject, abcRoster...)))
				h.script("alpha", on(promptDiscussion, says(kindAgree, abcRoster...)))
				h.script("bravo", on(promptDiscussion, says(kindStand, abcRoster...)))
				h.script("alpha",
					on(promptStall, says(kindDeadlock, "alpha", "bravo", "charlie", "owner")),
					on(promptReport, messageFile{Kind: kindDone, To: []string{"owner"}, Body: "outcome: hold\nreport"}),
				)
				cfg.MaxSays, cfg.MaxSaysSet = 1, true
			} else {
				settles(h, abcRoster, "charlie", "alpha")
			}
			res, name := h.play(cfg)
			if halt != errors.Is(res.err, ErrUnresolved) || (!halt && res.err != nil) {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			found := ofKind(msgs, kindFinding)
			kept, dup := found[0], found[1]
			recs := h.recordsOf(name)
			if len(recs.groupings) != 1 || !slices.Equal(recs.groupings[0].Drops, []client.Drop{{Finding: dup.Seq, Kept: kept.Seq}}) {
				t.Fatalf("groupings %+v", recs.groupings)
			}
			var named []int64
			for _, s := range recs.settles {
				named = append(named, s.Finding)
			}
			for _, h := range recs.halts {
				named = append(named, h.Finding)
			}
			if slices.Compare(named, []int64{kept.Seq}) != 0 {
				t.Fatalf("settles %+v halts %+v name more than the kept finding %d", recs.settles, recs.halts, kept.Seq)
			}
			if len(h.launchesWith("charlie", launchFor(promptDiscussion, dup))) != 0 {
				t.Fatal("a dropped finding was discussed")
			}
			wantAnnounced(t, msgs, recs)
		})
	}
}

func TestFixIsWrittenOnlyForASettleThatIsNotADismiss(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	h.script("charlie", on(promptDiscussion, says(kindDismiss, abcRoster...)))
	h.script("alpha", on(promptDiscussion, says(kindAgree, abcRoster...)), on(promptFollow, says(kindDone, "owner")))
	h.script("bravo", on(promptDiscussion, says(kindAgree, abcRoster...)))
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	f, dismiss := first(msgs, "bravo", kindFinding), first(msgs, "charlie", kindDismiss)
	recs := h.recordsOf(name)
	if len(recs.settles) != 1 || recs.settles[0].Proposal != dismiss.Seq || recs.settles[0].ProposalKind != kindDismiss || len(recs.fixes) != 0 {
		t.Fatalf("records %+v", recs)
	}
	if s := first(msgs, fromRun, kindSettled); s.Body != settledBy(f, kindDismiss, "charlie") || reOf(s) != dismiss.Seq {
		t.Fatalf("settled %+v", s)
	}
	if len(h.launchesWith("bravo", promptFix))+len(h.launchesWith("alpha", promptFix)) != 0 {
		t.Fatal("a dismiss launched a fix")
	}
	if f := h.launchesWith("alpha", promptFollow); len(f) != 1 || !strings.Contains(f[0].Stdin, "fixed: 0\n") {
		t.Fatalf("follow-up %+v", f)
	}
	wantAnnounced(t, msgs, recs)
	wantErrors(t, msgs)
}

func TestContinueAfterANoReplyErrorBeforeTheSetRecordStoresNoSecondError(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn := h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "charlie"}, parallel)
	h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
	h.storedErr("charlie", classNoReply, turn.Seq, factTx(classNoReply, "charlie", seqOf(turn)))
	h.script("charlie", on(promptTurn))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	wantErrors(t, msgs, fact("charlie", classNoReply, turn.Seq))
	if sets := h.recordsOf("kept").sets; len(sets) != 1 || sets[0].Turn != turn.Seq || sets[0].After < first(msgs, fromRun, kindError).Seq {
		t.Fatalf("sets %+v", sets)
	}
}

// leftover records name as launched with a live process that the test ends.
func (h *harness) leftover(name string) func() {
	h.t.Helper()
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		h.t.Fatal(err)
	}
	pid := child.Process.Pid
	stop := func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	}
	h.t.Cleanup(stop)
	running, p := statusRunning, int64(pid)
	h.setMember("kept", name, running, &p)
	return stop
}

func TestContinueWaitsForALeftoverFixAndCreditsItsFixedWithReInsteadOfLaunching(t *testing.T) {
	for _, name := range []string{"bravo", "alpha"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn, f := h.reviewed()
			h.closed(turn, f)
			h.settledOn(f)
			stop := h.leftover(name)
			finishes(h)
			cctx, cancel := ctx()
			defer cancel()
			ch := h.goRun(cctx, h.continueKept())
			time.Sleep(300 * time.Millisecond)
			h.stillRunning(ch)
			if n := h.launchCount(); n != 0 {
				t.Fatalf("launched %d while the leftover ran", n)
			}
			h.send("kept", name, kindAgree, "late", abcRoster)
			fixed := h.sendRe("kept", name, kindFixed, "applied", abcRoster, f.Seq)
			stop()
			res := h.awaitRun(ch, 20*time.Second)
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			if n := len(h.launchesWith("bravo", promptFix)) + len(h.launchesWith("alpha", promptFix)); n != 0 {
				t.Fatalf("fix launches %d", n)
			}
			if fixes := h.recordsOf("kept").fixes; len(fixes) != 1 || fixes[0].Fixed != fixed.Seq {
				t.Fatalf("fixes %+v", fixes)
			}
			wantErrors(t, h.messages("kept"))
		})
	}
}

func TestContinueLaunchesTheFixAgainWhenNoStoredFixedIsCreditable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		from   string
		withRe bool
	}{
		{"leftover finder omits re", "bravo", false},
		{"another member names the finding", "charlie", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn, f := h.reviewed()
			h.closed(turn, f)
			h.settledOn(f)
			stray := h.strayFixed(tc.from, f, tc.withRe)
			finishes(h)
			res := h.playKept()
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			if n := len(h.launchesWith("bravo", promptFix)); n != 1 {
				t.Fatalf("fix launches %d", n)
			}
			if fixes := h.recordsOf("kept").fixes; len(fixes) != 1 || fixes[0].Fixed == stray.Seq {
				t.Fatalf("fixes %+v stray %d", fixes, stray.Seq)
			}
		})
	}
}

// strayFixed stores a fixed from name that no fix launch asked for, with re naming f when withRe is set.
func (h *harness) strayFixed(name string, f client.Message, withRe bool) client.Message {
	h.t.Helper()
	if withRe {
		return h.sendRe("kept", name, kindFixed, "applied", abcRoster, f.Seq)
	}
	return h.send("kept", name, kindFixed, "applied", abcRoster)
}

func TestContinueOnAStoredDoneAnnouncesASettleACrashLeftUnannounced(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.settledOn(f)
	h.send("kept", "alpha", kindDone, "stop", []string{"owner"})
	if _, _, err := h.runBounded(h.continueKept()); !errors.Is(err, ErrUnresolved) {
		t.Fatal(err)
	}
	msgs := h.messages("kept")
	wantAnnounced(t, msgs, h.recordsOf("kept"))
	if s := first(msgs, fromRun, kindSettled); s.Body != settledBy(f, kindFinding, "bravo") {
		t.Fatalf("settled %+v", s)
	}
	if h.launchCount() != 0 {
		t.Fatalf("calls %+v", h.calls())
	}
}

func TestStrayFixedLeavesTheSettledChangeUnfixedAtTheStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		from   string
		withRe bool
	}{
		{"finder with no re", "bravo", false},
		{"another member names the finding", "charlie", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.keptMembers(abcRoster...)
			turn, f := h.reviewed()
			h.closed(turn, f)
			h.settledOn(f)
			h.strayFixed(tc.from, f, tc.withRe)
			done := h.send("kept", "alpha", kindDone, "early", []string{"owner"})
			out, stderr, err := h.runBounded(h.continueKept())
			if !errors.Is(err, ErrUnresolved) || !out.stopIs(done.Seq, nil, []int64{f.Seq}) || out.outcome() != outcomeUnsettled {
				t.Fatalf("%v\n%s", err, out)
			}
			if !strings.Contains(stderr, eventLine("error", "class", classUnsettled, "seq", done.Seq)) {
				t.Fatalf("stderr\n%s", stderr)
			}
			if fixes := h.recordsOf("kept").fixes; len(fixes) != 0 {
				t.Fatalf("fixes %+v", fixes)
			}
		})
	}
}

func TestContinueOfANamesOnlyRosterWritesNoRecordAndAnnouncesNothing(t *testing.T) {
	h := newHarness(t)
	h.keptChatAs([]client.RosterEntry{{Name: "alpha"}, {Name: "bravo"}, {Name: "charlie"}}, DefaultPermission)
	turn, f := h.reviewed()
	h.closed(turn, f)
	h.settledOn(f)
	before, msgs := h.recordsOf("kept"), len(h.messages("kept"))
	res := h.awaitRun(h.goRun(t.Context(), h.continueKept()), 8*time.Second)
	if res.err == nil || !strings.Contains(res.err.Error(), "no module and model for alpha, bravo, charlie") || !res.out.silent() {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if after := h.recordsOf("kept"); fmt.Sprint(after) != fmt.Sprint(before) || len(h.messages("kept")) != msgs || h.launchCount() != 0 {
		t.Fatalf("records %+v, want %+v; calls %+v", after, before, h.calls())
	}
}

func TestContinueJudgesAStrayFromATurnLaunchedWhileALeftoverRuns(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	h.send("kept", "alpha", kindTurn, "check", []string{"charlie"}, serial)
	stop := h.leftover("alpha")
	h.script("charlie", on(promptTurn, says(kindAgree, abcRoster...), says(kindSay, "alpha")))
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	cctx, cancel := ctx()
	defer cancel()
	ch := h.goRun(cctx, h.continueKept())
	deadline := time.Now().Add(8 * time.Second)
	for first(h.messages("kept"), "charlie", kindSay).Seq == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	h.stillRunning(ch)
	stop()
	res := h.awaitRun(ch, 20*time.Second)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	wantErrors(t, msgs, fact("charlie", classBadStance, first(msgs, "charlie", kindAgree).Seq))
}

func TestContinueAfterAHaltRecordReportsAgainAndNothingElse(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	ask := h.send("kept", "charlie", kindAsk, "which one?", []string{"owner"})
	h.record("kept", client.HaltRecord{Chat: "kept", Finding: f.Seq})
	h.script("alpha", stepFile{On: promptReport, Send: []messageFile{{Kind: kindDone, To: []string{"owner"}, Body: "outcome: hold\nreport"}}})
	res := h.playKept()
	if s := res.out.stop(); !errors.Is(res.err, ErrUnresolved) || s == nil || !slices.Equal(s.Unsettled, []int64{f.Seq}) || len(s.Unfixed) != 0 || res.out.outcome() != outcomeDeadlock {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if h.launchCount() != 1 || len(h.launchesWith("alpha", promptReport)) != 1 {
		t.Fatalf("calls %+v", h.calls())
	}
	report := h.launchesWith("alpha", promptReport)[0].Stdin
	if !strings.Contains(report, "The discussion before the run was continued is in the thread.") || !strings.Contains(report, "- "+transcript.Mention(ask)+"\n") ||
		!strings.Contains(report, threadRead("kept", f, ask)) {
		t.Fatalf("report prompt\n%s", report)
	}
}

func TestRejectedMemberDeadlockBeforeARestartDoesNotEndTheRun(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn, f := h.reviewed()
	h.closed(turn, f)
	dl := h.sendRe("kept", "charlie", kindDeadlock, "stop", []string{"alpha", "bravo", "charlie", "owner"}, f.Seq)
	h.storedErr("charlie", classBadDeadlock, dl.Seq, "random")
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	if len(h.recordsOf("kept").halts) != 0 || len(ofKind(msgs, kindSettled)) != 1 {
		t.Fatalf("msgs %+v", msgs)
	}
	wantErrors(t, msgs, fact("charlie", classBadDeadlock, dl.Seq))
}

func TestContinueReportsABadFindingNoEarlierRunReported(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	review := h.send("kept", "alpha", kindTurn, "review", []string{"bravo"}, parallel)
	bad := h.sendRe("kept", "charlie", kindFinding, "not mine", abcRoster, review.Seq)
	h.send("kept", "bravo", kindSay, "clean", []string{"alpha"})
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	res := h.playKept()
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	wantErrors(t, h.messages("kept"), fact("charlie", classBadFinding, bad.Seq))
	if n := strings.Count(res.stderr, eventLine("error", "class", classBadFinding, "member", "charlie", "seq", bad.Seq)); n != 1 {
		t.Fatalf("error events %d\n%s", n, res.stderr)
	}
}

func TestContinueOfANamesOnlyRosterLeavesAStoredDoneUnjudged(t *testing.T) {
	h := newHarness(t)
	h.keptChatAs([]client.RosterEntry{{Name: "alpha"}, {Name: "bravo"}, {Name: "charlie"}}, DefaultPermission)
	h.reviewed()
	h.send("kept", "alpha", kindDone, "early", []string{"owner"})
	msgs := len(h.messages("kept"))
	out, _, err := h.runBounded(h.continueKept())
	if err == nil || errors.Is(err, ErrUnresolved) || !out.silent() {
		t.Fatalf("%v\n%s", err, out)
	}
	if recs := h.recordsOf("kept"); len(recs.sets)+len(recs.stops) != 0 || len(h.messages("kept")) != msgs || h.launchCount() != 0 {
		t.Fatalf("records %+v calls %+v", recs, h.calls())
	}
	if chat, _ := h.chat("kept"); chat.Status == "closed" {
		t.Fatal("closed")
	}
}

func TestSeatTimeoutDuringDiscussionsHoldsTheHandoffAndTheBackupDecidesTheStall(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	h.script("charlie", on(promptDiscussion, says(kindObject, abcRoster...)), on(promptDiscussion, says(kindAgree, abcRoster...)))
	h.script("alpha", stepFile{On: promptDiscussion, Exit: 1})
	h.script("bravo",
		on(promptDiscussion, says(kindStand, abcRoster...)),
		on(promptStall, says(kindExtend, "charlie")),
		on(promptFix, says(kindFixed, abcRoster...)),
		on("alpha is timed-out. You are the acting seat."),
		on(promptFollow, says(kindDone, "owner")),
	)
	cfg := h.team("alpha", abcRoster...)
	cfg.MaxSays, cfg.MaxSaysSet = 1, true
	res, name := h.play(cfg)
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if len(h.launchesWith("bravo", promptStall)) != 1 || len(h.launchesWith("alpha", promptStall)) != 0 {
		t.Fatalf("stall launches %+v", h.calls())
	}
	handoff := h.callIndex("bravo", "alpha is timed-out. You are the acting seat.")
	if handoff < 0 || handoff < h.callIndex("bravo", promptFix) {
		t.Fatalf("handoff at %d fix at %d", handoff, h.callIndex("bravo", promptFix))
	}
	if len(ofKind(h.messages(name), kindSettled)) != 1 {
		t.Fatalf("msgs %+v", h.messages(name))
	}
}

func TestLaunchCapStopsADiscussionWithTheChatOpen(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	cfg := h.team("alpha", abcRoster...)
	// Three boots and two review launches use the cap, so the first discussion launch would pass it.
	cfg.MaxLaunches, cfg.MaxLaunchesSet = 5, true
	res, name := h.play(cfg)
	if res.err == nil || res.err.Error() != classLaunchCap || res.out.outcome() != "error" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	if len(h.recordsOf(name).sets) != 1 || len(ofKind(msgs, kindSettled)) != 0 || h.launchCount() != 5 {
		t.Fatalf("launches %d msgs %+v", h.launchCount(), msgs)
	}
	wantErrors(t, msgs, fact("", classLaunchCap, 0), protocolStopOn(t, msgs, fact("", classLaunchCap, 0)))
	if c, _ := h.chat(name); c.Status != "open" {
		t.Fatalf("status %s", c.Status)
	}
}

func TestMemberLostBelowTheMinimumStopsADiscussion(t *testing.T) {
	h := newHarness(t)
	h.plan.MinMembers = "2\n"
	bravoFinds(h, "alpha", "bravo")
	h.script("alpha", stepFile{On: promptDiscussion, Exit: 1})
	res, name := h.play(h.team("alpha", "alpha", "bravo"))
	if res.err == nil || res.err.Error() != classBelowMinimum || res.out.outcome() != "error" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	if len(ofKind(msgs, kindSettled)) != 0 || len(h.launchesWith("bravo", promptFix))+len(h.launchesWith("bravo", promptStall)) != 0 {
		t.Fatalf("calls %+v", h.calls())
	}
	wantErrors(t, msgs, fact("alpha", classProcessExit, 0), fact("", classBelowMinimum, 0), protocolStopOn(t, msgs, fact("", classBelowMinimum, 0)))
	if c, _ := h.chat(name); c.Status != "open" {
		t.Fatalf("status %s", c.Status)
	}
}

func TestFailedDiscussionLaunchKeepsItsStanceAndReportsOnlyTheExit(t *testing.T) {
	h := newHarness(t)
	bravoFinds(h, abcRoster...)
	h.script("charlie", stepFile{On: promptDiscussion, Send: []messageFile{says(kindAgree, abcRoster...), says(kindPass, "alpha")}, Exit: 1})
	settles(h, abcRoster, "alpha")
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	if !strings.Contains(res.stderr, "event=stance kind=agree from=charlie seq=") || strings.Contains(res.stderr, "event=pass to=alpha") {
		t.Fatalf("out %s", res.out)
	}
	msgs := h.messages(name)
	if len(ofKind(msgs, kindSettled)) != 1 {
		t.Fatalf("msgs %+v", msgs)
	}
	wantErrors(t, msgs, fact("charlie", classProcessExit, 0))
}

func TestFailedDiscussionLaunchReportsOnlyAnInvalidStance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		msgs   []messageFile
		stance string
	}{
		{"extra stances", []messageFile{says(kindAgree, abcRoster...), says(kindObject, abcRoster...)}, ""},
		{"invalid stance", []messageFile{says(kindStand, abcRoster...)}, kindStand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			bravoFinds(h, abcRoster...)
			h.script("charlie", stepFile{On: promptDiscussion, Send: tc.msgs, Exit: 1})
			settles(h, abcRoster, "alpha")
			res, name := h.play(h.team("alpha", abcRoster...))
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			want := []errorFact{fact("charlie", classProcessExit, 0)}
			if tc.stance != "" {
				want = append(want, fact("charlie", classBadStance, first(msgs, "charlie", tc.stance).Seq))
			}
			wantErrors(t, msgs, want...)
		})
	}
}

func TestHaltWhileAFindingIsJudgedReturnsTheHaltError(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{Name: "kept", Seat: "alpha", Roster: seeded("alpha", "bravo"), Permission: DefaultPermission})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	child, cancel := context.WithCancel(context.Background())
	e := &engine{
		root:     context.Background(),
		child:    child,
		cancel:   cancel,
		addr:     h.addr,
		name:     "kept",
		seat:     "alpha",
		roster:   []agent{{name: "alpha", module: "hotseat/grok", model: "g1"}, {name: "bravo", module: "hotseat/grok", model: "g1"}},
		status:   map[string]string{},
		reporter: discardReporter{},
		events:   newEventLog(nil),
		clock:    time.Now,
	}
	halt := errors.New(classLaunchCap)
	_ = e.noteHalt(halt)
	err := e.judgeFinding(client.Message{Seq: 1, From: "bravo", Kind: kindFinding})
	if !errors.Is(err, halt) {
		t.Fatalf("err %v, want %v", err, halt)
	}
}

func TestLedgerBuildReadsOnlyNewMessagesAndTheMemberRowsOnce(t *testing.T) {
	h := newHarness(t)
	h.keptChat(abcRoster...)
	launched := statusLaunched
	h.setMember("kept", "bravo", launched, nil)
	h.do("join", client.JoinRequest{Chat: "kept", Name: "bravo"})
	h.setMember("kept", "alpha", launched, nil)
	if res := h.setMember("kept", "alpha", statusTimedOut, nil); res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "alpha", kindTurn, "first", []string{"bravo"}, serial)
	h.send("kept", "owner", kindTurn, "second", []string{"bravo"}, serial)
	h.send("kept", "charlie", kindTurn, "third", []string{"bravo"}, serial)
	var mu sync.Mutex
	var cursors []int64
	members := 0
	addr := h.proxy(func(_ http.ResponseWriter, path string, body []byte) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(path, "/members"):
			members++
		case strings.HasSuffix(path, "/read"):
			var req client.ReadRequest
			if err := json.Unmarshal(body, &req); err != nil {
				t.Error(err)
			}
			cursors = append(cursors, req.Cursor)
		}
		return false
	})
	e := &engine{
		root:   context.Background(),
		addr:   addr,
		name:   "kept",
		seat:   "alpha",
		roster: []agent{{name: "alpha"}, {name: "bravo"}, {name: "charlie"}},
	}
	build := func() (ledger, []int64, int) {
		t.Helper()
		mu.Lock()
		cursors, members = nil, 0
		mu.Unlock()
		l, err := e.ledgerOn(e.root)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return l, cursors, members
	}
	l, reads, calls := build()
	if slices.Compare(reads, []int64{0}) != 0 || calls != 1 || l.targets["alpha"] != "bravo" || l.targets["owner"] != "bravo" || l.targets["charlie"] != "charlie" {
		t.Fatalf("reads %v member calls %d targets %v", reads, calls, l.targets)
	}
	last := l.msgs[len(l.msgs)-1].Seq
	later := h.send("kept", "charlie", kindTurn, "fourth", []string{"bravo"}, serial)
	l, reads, calls = build()
	if slices.Compare(reads, []int64{last}) != 0 || calls != 1 || len(l.msgs) != 4 || l.msgs[3].Seq != later.Seq {
		t.Fatalf("reads %v member calls %d msgs %+v", reads, calls, l.msgs)
	}
}

func TestAcceptedPassAndExtendCountTowardTheTurnCap(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		h := newHarness(t)
		bravoFinds(h, abcRoster...)
		h.script("charlie", on(promptDiscussion, says(kindAgree, abcRoster...), says(kindPass, "alpha")))
		cfg := h.team("alpha", abcRoster...)
		cfg.MaxTurns, cfg.MaxTurnsSet = 1, true
		res, name := h.play(cfg)
		if res.err == nil || res.err.Error() != classTurnCap || strings.Contains(res.stderr, " event=pass ") {
			t.Fatalf("%v\n%s", res.err, res.out)
		}
		msgs := h.messages(name)
		wantErrors(t, msgs, fact("", classTurnCap, 0), protocolStopOn(t, msgs, fact("", classTurnCap, 0)))
	})
	t.Run("extend", func(t *testing.T) {
		h := newHarness(t)
		cfg := stalled(h, abcRoster...)
		h.script("alpha", on(promptStall, says(kindExtend, "charlie")))
		cfg.MaxTurns, cfg.MaxTurnsSet = 1, true
		res, name := h.play(cfg)
		if res.err == nil || res.err.Error() != classTurnCap || strings.Contains(res.stderr, " event=extend ") {
			t.Fatalf("%v\n%s", res.err, res.out)
		}
		msgs := h.messages(name)
		wantErrors(t, msgs, fact("", classTurnCap, 0), protocolStopOn(t, msgs, fact("", classTurnCap, 0)))
	})
	t.Run("extend that refreshes nobody", func(t *testing.T) {
		h := newHarness(t)
		cfg := stalled(h, abcRoster...)
		h.script("alpha", on(promptStall, says(kindExtend, "zulu")), on(promptStall, says(kindExtend, "charlie")))
		cfg.MaxTurns, cfg.MaxTurnsSet = 1, true
		res, name := h.play(cfg)
		if res.err == nil || res.err.Error() != classTurnCap || len(h.launchesWith("alpha", promptStall)) != 1 {
			t.Fatalf("%v\n%s", res.err, res.out)
		}
		msgs := h.messages(name)
		wantErrors(t, msgs, fact("zulu", classBadExtend, first(msgs, "alpha", kindExtend).Seq), fact("", classTurnCap, 0), protocolStopOn(t, msgs, fact("", classTurnCap, 0)))
	})
}

func TestSeatAggregateDropsADuplicateFindingBeforeDiscussion(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "alpha", "bravo", "charlie")
	h.script("alpha",
		on(promptTurn, says(kindSay, "alpha")),
		on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "$re"}),
		on(promptDiscussion, says(kindAgree, abcRoster...)),
		on(promptFollow, says(kindDone, "owner")),
	)
	// The parallel launches race, so either finding can be first and either finder can own the kept issue.
	for _, name := range []string{"bravo", "charlie"} {
		h.script(name,
			on(promptTurn, says(kindFinding, abcRoster...), says(kindSay, "alpha")),
			on(promptDiscussion, says(kindAgree, abcRoster...)),
			on(promptFix, says(kindFixed, abcRoster...)),
		)
	}
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	turn := first(msgs, "alpha", kindTurn)
	found := ofKind(msgs, kindFinding)
	if len(found) != 2 {
		t.Fatalf("findings %+v", found)
	}
	kept, dup := found[0], found[1]
	recs := h.recordsOf(name)
	if len(recs.groupings) != 1 || recs.groupings[0].Turn != turn.Seq ||
		!slices.Equal(recs.groupings[0].Drops, []client.Drop{{Finding: dup.Seq, Kept: kept.Seq}}) ||
		recs.groupings[0].After < first(msgs, "alpha", kindAggregate).Seq || recs.groupings[0].After < recs.sets[0].After {
		t.Fatalf("groupings %+v sets %+v", recs.groupings, recs.sets)
	}
	settled := ofKind(msgs, kindSettled)
	if len(settled) != 1 || settled[0].Body != settledBy(kept, kindFinding, kept.From) || len(ofKind(msgs, kindFixed)) != 1 {
		t.Fatalf("settled %+v", settled)
	}
	if len(recs.settles) != 1 || recs.settles[0].Finding != kept.Seq || len(recs.fixes) != 1 || recs.fixes[0].Finding != kept.Seq {
		t.Fatalf("a dropped finding was settled or fixed: %+v", recs)
	}
	wantAnnounced(t, msgs, recs)
	if a := h.launchesWith("alpha", promptAggregate); len(a) != 1 || !strings.Contains(a[0].Stdin, aggregateList(kept, dup)) || !strings.Contains(a[0].Stdin, threadRead(name, turn)) {
		t.Fatalf("aggregate launches %+v", a)
	}
	// A dropped duplicate is named in its kept finding's discussion and read as a root of its thread.
	for _, c := range h.launchesWith("alpha", promptDiscussion) {
		if !strings.Contains(c.Stdin, "as the same issue. A proposal covers every location they name:\n- "+transcript.Mention(dup)+"\n") || !strings.Contains(c.Stdin, threadRead(name, kept, dup)) {
			t.Fatalf("discussion prompt %q", c.Stdin)
		}
	}
	if f := h.launchesWith("alpha", promptFollow); len(f) != 1 || !strings.Contains(f[0].Stdin, "no reply: none\nDropped duplicates:\n- "+titled(dup)+"\n") {
		t.Fatalf("follow-up %+v", f)
	}
	if !strings.Contains(res.stderr, eventLine("issue", "seq", kept.Seq, "dropped", seqOf(dup))) {
		t.Fatalf("out has no issue group\n%s", res.out)
	}
	wantErrors(t, msgs)
}

func TestGroupingDropsComeOnlyFromAnAcceptedAggregate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		step  stepFile
		class string
		atSeq bool
	}{
		{"no aggregate", on(promptAggregate), classNoAggregate, false},
		{"bad aggregate", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: []client.Attribute{{Key: attrGroup, Value: "999"}}, Re: "$re"}), classBadAggregate, true},
		{"aggregate without group", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "4 5", Re: "$re"}), classBadAggregate, true},
		{"aggregate with no re", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup}), classBadAggregate, true},
		{"aggregate with a wrong re", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "1"}), classBadAggregate, true},
		{"two aggregates", on(promptAggregate,
			messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "$re"},
			messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "$re"},
		), classBadAggregate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.review("alpha", "alpha", "bravo", "charlie")
			h.script("alpha",
				on(promptTurn, says(kindSay, "alpha")),
				tc.step,
				on(promptDiscussion, says(kindAgree, abcRoster...)),
				on(promptDiscussion, says(kindAgree, abcRoster...)),
				on(promptFollow, says(kindDone, "owner")),
			)
			h.script("bravo",
				on(promptTurn, says(kindFinding, abcRoster...), says(kindFinding, abcRoster...), says(kindSay, "alpha")),
				on(promptFix, says(kindFixed, abcRoster...)),
				on(promptFix, says(kindFixed, abcRoster...)),
			)
			h.script("charlie",
				on(promptTurn, says(kindSay, "alpha")),
				on(promptDiscussion, says(kindAgree, abcRoster...)),
				on(promptDiscussion, says(kindAgree, abcRoster...)),
			)
			res, name := h.play(h.team("alpha", abcRoster...))
			if res.err != nil || res.out.outcome() != "done" {
				t.Fatalf("%v\n%s", res.err, res.out)
			}
			msgs := h.messages(name)
			turn := first(msgs, "alpha", kindTurn)
			found := ofKind(msgs, kindFinding)
			if len(found) != 2 {
				t.Fatalf("findings %+v", found)
			}
			// A failed aggregate writes a grouping with no drops, and every finding is its own issue.
			if g := h.recordsOf(name).groupings; len(g) != 1 || g[0].Turn != turn.Seq || len(g[0].Drops) != 0 {
				t.Fatalf("groupings %+v", g)
			}
			if settled := ofKind(msgs, kindSettled); len(settled) != 2 {
				t.Fatalf("settled %+v", settled)
			}
			// Each aggregate the seat stored is reported on its own seq. A missing aggregate is reported once on the set's turn.
			want := []errorFact{fact("alpha", tc.class, turn.Seq)}
			if tc.atSeq {
				want = nil
				for _, a := range ofKind(msgs, kindAggregate) {
					want = append(want, fact("alpha", tc.class, a.Seq))
				}
			}
			wantErrors(t, msgs, want...)
		})
	}
}

func TestContinueAfterASetRecordWithoutAGroupingAggregatesAgain(t *testing.T) {
	h := newHarness(t)
	h.keptMembers(abcRoster...)
	turn := h.send("kept", "alpha", kindTurn, "review", []string{"bravo", "charlie"}, parallel)
	kept := h.sendRe("kept", "bravo", kindFinding, "foo", abcRoster, turn.Seq)
	dup := h.sendRe("kept", "charlie", kindFinding, "foo again", abcRoster, turn.Seq)
	h.send("kept", "bravo", kindSay, "found one", []string{"alpha"})
	h.send("kept", "charlie", kindSay, "found one", []string{"alpha"})
	h.closed(turn, kept, dup)
	h.script("alpha", on(promptAggregate, messageFile{Kind: kindAggregate, To: abcRoster, Body: "report", Attributes: oneGroup, Re: "$re"}))
	finishes(h)
	res := h.playKept()
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages("kept")
	if a := h.launchesWith("alpha", promptAggregate); len(a) != 1 || !strings.Contains(a[0].Stdin, aggregateList(kept, dup)) {
		t.Fatalf("aggregate launches %+v", a)
	}
	if g := h.recordsOf("kept").groupings; len(g) != 1 || !slices.Equal(g[0].Drops, []client.Drop{{Finding: dup.Seq, Kept: kept.Seq}}) {
		t.Fatalf("groupings %+v", g)
	}
	if d := h.callIndex("charlie", promptDiscussion); d < 0 || h.callIndex("alpha", promptAggregate) > d {
		t.Fatalf("aggregate after the first discussion launch %+v", h.calls())
	}
	if settled := ofKind(msgs, kindSettled); len(settled) != 1 || settled[0].Body != settledBy(kept, kindFinding, "bravo") {
		t.Fatalf("settled %+v", settled)
	}
	wantErrors(t, msgs)
}

func TestRecipientThatSendsNothingIsReportedAndNamedInTheFollowUp(t *testing.T) {
	h := newHarness(t)
	h.review("alpha", "alpha", "bravo", "charlie")
	h.script("alpha",
		on(promptTurn, says(kindSay, "alpha")),
		on(promptFollow, says(kindDone, "owner")),
	)
	h.script("bravo", on(promptTurn, says(kindSay, "alpha")))
	h.script("charlie", on(promptTurn))
	res, name := h.play(h.team("alpha", abcRoster...))
	if res.err != nil || res.out.outcome() != "done" {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	msgs := h.messages(name)
	turn := first(msgs, "alpha", kindTurn)
	wantErrors(t, msgs, fact("charlie", classNoReply, turn.Seq))
	if e := first(msgs, fromRun, kindError); e.Seq > h.recordsOf(name).sets[0].After {
		t.Fatalf("no reply %d after the set record", e.Seq)
	}
	if f := h.launchesWith("alpha", promptFollow); len(f) != 1 || !strings.Contains(f[0].Stdin, "no reply: charlie\n") {
		t.Fatalf("follow-up %+v", f)
	}
	if !strings.Contains(res.stderr, eventLine("error", "class", "no reply", "member", "charlie", "seq", seqOf(turn))) {
		t.Fatalf("out\n%s", res.out)
	}
}
