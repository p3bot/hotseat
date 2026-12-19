// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/client"
	"github.com/p3bot/hotseat/internal/transcript"
)

// promptFixture is a two-member chat at a deadlock: alpha's turn 1, bravo's finding 2, alpha's duplicate 3 that the
// seat dropped, bravo's propose 4 on finding 2, and bravo's ask 5 during that discussion.
func promptFixture() (*engine, *discussion, ledger) {
	e := &engine{name: "job", seat: "alpha", roster: []agent{{name: "alpha"}, {name: "bravo"}}}
	re := func(m client.Message, seq int64) client.Message {
		m.Re = &seq
		return m
	}
	msgs := tx(
		msg("alpha", kindTurn, "## Phase 1: review\n\nLook at the flags.", "alpha", "bravo"),
		re(msg("bravo", kindFinding, "The flag is unused\n\nNothing reads it.", "alpha", "bravo"), 1),
		re(msg("alpha", kindFinding, "### The flag --x is unused", "alpha", "bravo"), 1),
		re(msg("bravo", kindPropose, "Remove the flag", "alpha", "bravo"), 2),
		re(msg("bravo", kindAsk, "Which flag stays?", "owner"), 2),
	)
	recs := records{
		sets:      []client.Set{{Turn: 1, Findings: []int64{2, 3}, After: 3}},
		groupings: []client.Grouping{{Turn: 1, Drops: []client.Drop{{Finding: 3, Kept: 2}}, After: 3}},
		halts:     []client.Halt{{Finding: 2, After: 6}},
	}
	l := newLedger(msgs, recs, []string{"alpha", "bravo"}, map[string]string{"alpha": "alpha"}, []string{"alpha"})
	d := newDiscussion([]string{"alpha", "bravo"}, 4, 2, "bravo")
	d.proposal, d.kind = 4, kindPropose
	return e, d, l
}

// Members execute these lines as written and the fake agent never runs them, so each whole line is pinned here.
func TestMemberPromptsGiveTheExactChatCommandLines(t *testing.T) {
	e, d, l := promptFixture()
	turnMsg := l.bySeq[1]

	read := func(what, threads string) string {
		return "Read " + what + " with: hotseat chat read job " + threads + " --limit 200"
	}
	send := func(what, from, kind, re string) string {
		return "Send " + what + " with: hotseat chat send job --from " + from + " --kind " + kind + " --re " + re + ", then --to and the body."
	}
	turn := func(from string) string {
		return "Send the turn with: hotseat chat send job --from " + from + " --kind turn --attr mode=<parallel or serial>, then --to and the body."
	}
	done := func(from string) string {
		return "Send the done with: hotseat chat send job --from " + from + " --kind done --to owner, then the body."
	}

	// The seat has work after joining, so its only exit instruction comes after the turn.
	ordered := "Join with hotseat chat join job alpha.\nSend the first turn without waiting for anyone else to join.\n" + turn("alpha") + "\nThen exit.\n"
	if got := e.bootPrompt(agent{name: "alpha"}); !strings.HasSuffix(got, ordered) {
		t.Errorf("boot seat order\ngot:\n%s\nwant suffix:\n%s", got, ordered)
	}

	for _, tc := range []struct {
		launch string
		prompt string
		want   []string
	}{
		{"boot", e.bootPrompt(agent{name: "bravo"}), []string{
			"Join with hotseat chat join job bravo and exit.",
		}},
		{"boot seat", e.bootPrompt(agent{name: "alpha"}), []string{
			"Join with hotseat chat join job alpha.",
			turn("alpha"),
		}},
		{"turn", e.turnPrompt("bravo", client.Message{Seq: 3, From: "alpha"}, modeParallel), []string{
			send("the say", "bravo", "say", "3"),
			send("each finding", "bravo", "finding", "3"),
		}},
		{"discussion", e.discussionPrompt("alpha", d, l), []string{
			read("the discussion", "--thread 2 --thread 3"),
			send("the stance", "alpha", "<stance>", "2"),
			send("a pass", "alpha", "pass", "2"),
		}},
		{"aggregate", e.aggregatePrompt("alpha", turnMsg, l.findingsOf(1)), []string{
			read("the set", "--thread 1"),
			"Send the aggregate with: hotseat chat send job --from alpha --kind aggregate --re 1 --attr \"group=<kept seq> <duplicate seq>...\", then --to and the body.",
		}},
		// A stall reads each ask as a root of its own, because an ask's re may lie outside the thread.
		{"stall", e.stallPrompt("alpha", d, l), []string{
			read("the discussion", "--thread 2 --thread 3 --thread 5"),
			send("the extend or deadlock", "alpha", "<extend or deadlock>", "2"),
		}},
		{"fix", e.fixPrompt("bravo", l, 2, 4), []string{
			read("the discussion", "--thread 2 --thread 3"),
			send("the fixed", "bravo", "fixed", "2"),
		}},
		{"follow", e.followPrompt("alpha", l, 1, nil), []string{
			turn("alpha"),
			done("alpha"),
		}},
		{"handoff", e.handoffPrompt("alpha", "bravo"), []string{
			turn("bravo"),
			done("bravo"),
		}},
		{"report", e.reportPrompt("alpha", nil, l), []string{
			read("the deadlocked discussion", "--thread 2 --thread 5"),
			done("alpha"),
		}},
	} {
		var got []string
		for line := range strings.SplitSeq(tc.prompt, "\n") {
			if strings.Contains(line, "hotseat ") {
				got = append(got, line)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s command lines\ngot:\n%s\nwant:\n%s", tc.launch, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

func TestProtocolPromptsNameMessagesBySenderAndTitleWithTheSeqInBrackets(t *testing.T) {
	e, d, l := promptFixture()
	finding := `bravo's finding "The flag is unused" (seq 2)`
	dup := `alpha's finding "The flag --x is unused" (seq 3)`
	proposal := `The current proposal is bravo's propose "Remove the flag" (seq 4).`
	ask := `- bravo's ask "Which flag stays?" (seq 5)`
	for _, tc := range []struct {
		launch string
		prompt string
		want   []string
	}{
		{"discussion", e.discussionPrompt("alpha", d, l), []string{"This is a discussion launch for " + finding + ".", proposal, "- " + dup}},
		{"stall", e.stallPrompt("alpha", d, l), []string{"This is a stall launch for " + finding + ".", proposal, "- " + dup, ask}},
		{"fix", e.fixPrompt("bravo", l, 2, 4), []string{"This is a fix launch for " + finding + ".", `The roster agreed bravo's propose "Remove the flag" (seq 4). run's settled message in the thread has the same proposal as its re.`}},
		{"aggregate", e.aggregatePrompt("alpha", l.bySeq[1], []client.Message{l.bySeq[2], l.bySeq[3]}), []string{`the set opened by alpha's turn "Phase 1: review" (seq 1).`, "- " + finding, "- " + dup}},
		{"report", e.reportPrompt("alpha", nil, l), []string{"A deadlock on " + finding + " stopped the run.", "Settled findings: none.", "Undiscussed findings: none.", "Dropped duplicates:\n- \"The flag --x is unused\" (seq 3)\n", ask}},
		{"follow", e.followPrompt("alpha", l, 1, nil), []string{"Dropped duplicates:\n- \"The flag --x is unused\" (seq 3)\n"}},
	} {
		for _, want := range tc.want {
			if !strings.Contains(tc.prompt, want) {
				t.Errorf("%s prompt has no %q:\n%s", tc.launch, want, tc.prompt)
			}
		}
		for line := range strings.Lines(tc.prompt) {
			if strings.HasPrefix(line, "cursor:") || strings.HasPrefix(line, "start:") || strings.Contains(line, "--kind ") && strings.Contains(line, "chat read") {
				t.Errorf("%s prompt keeps a cursor read: %q", tc.launch, line)
			}
			if key, value, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && !strings.Contains(key, " with") && bareSeqs(value) && key != "fixed" {
				t.Errorf("%s prompt has a bare-seq line %q", tc.launch, line)
			}
			if strings.Contains(line, "at seq ") {
				t.Errorf("%s prompt names a message by seq alone: %q", tc.launch, line)
			}
		}
	}
}

// bareSeqs reports whether value is one or more seqs and nothing else.
func bareSeqs(value string) bool {
	_, ok := client.ParseSeqs(value)
	return ok
}

func TestPromptNamesAMessageWithNoTextByItsKind(t *testing.T) {
	m := client.Message{Seq: 9, From: "bravo", Kind: kindFinding, Body: "\n  \n"}
	if got := transcript.Mention(m); got != "bravo's finding (seq 9)" {
		t.Errorf("mention %q", got)
	}
	if got := titled(m); got != "finding (seq 9)" {
		t.Errorf("titled %q", got)
	}
}

func TestDiscussionAndStallPromptsNameRunsRestartedMessageOnlyWhenOneWasSent(t *testing.T) {
	e, d, l := promptFixture()
	const line = "Only stances after run's restarted message (seq 9) count."
	prompts := func() map[string]string {
		return map[string]string{"discussion": e.discussionPrompt("alpha", d, l), "stall": e.stallPrompt("alpha", d, l)}
	}
	for launch, got := range prompts() {
		if strings.Contains(got, "restarted") {
			t.Errorf("no restarted sent, %s prompt %q", launch, got)
		}
	}
	d.restarted = 9
	for launch, got := range prompts() {
		if !strings.Contains(got, line) {
			t.Errorf("restarted sent, %s prompt %q", launch, got)
		}
	}
}
