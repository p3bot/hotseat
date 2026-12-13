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
	"time"
	"unicode/utf8"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

func TestTurnWithoutExactlyOneValidModeIsBadTurn(t *testing.T) {
	h := newHarness(t)
	h.hold("alpha")
	h.script("alpha")
	h.script("bravo")
	cctx, cancel := ctx()
	defer cancel()
	ch := h.goRun(cctx, h.team("alpha", "alpha", "bravo"))
	name := h.waitName()
	var want []string
	for _, attrs := range [][]client.Attribute{
		nil,
		{parallel, parallel},
		{parallel, serial},
		{{Key: attrMode, Value: "Parallel"}},
		{{Key: "phase", Value: modeParallel}},
	} {
		// The old first line names a mode, and it is only text now.
		bad := h.send(name, "alpha", kindTurn, "mode: parallel\nreview", []string{"bravo"}, attrs...)
		want = append(want, errLine("", classBadTurn, bad.Seq))
		// A turn followed by another in the same read may be skipped as superseded, so each is rejected before the next.
		deadline := time.Now().Add(8 * time.Second)
		for countKind(h.messages(name), kindError) < len(want) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	}
	h.release("alpha")
	h.send(name, "alpha", kindDone, "outcome: hold", []string{"owner"})
	res := h.awaitRun(ch, 10*time.Second)
	if res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.out)
	}
	got := errorBodies(h.messages(name))
	if !slices.Equal(got, want) {
		t.Fatalf("errors %q, want %q", got, want)
	}
	if n := len(h.launchesWith("bravo", promptTurn)); n != 0 {
		t.Fatalf("%d launches for rejected turns", n)
	}
}

func TestTurnPromptStatesTheModeAndTheWholeBody(t *testing.T) {
	e := &engine{name: "job"}
	body := "## Phase 1: review\n\nLook at the diff."
	for _, mode := range []string{modeParallel, modeSerial} {
		got := e.turnPrompt("bravo", client.Message{Seq: 3, From: "alpha", Body: body}, mode)
		if !strings.Contains(got, "\nmode: "+mode+"\n"+body+"\n") {
			t.Errorf("turn prompt %q", got)
		}
	}
}

func TestAggregatePromptSaysTheAttributesDecideAndTheReportIsForTheReader(t *testing.T) {
	e := &engine{name: "job", roster: []agent{{name: "alpha"}, {name: "bravo"}}}
	got := e.aggregatePrompt("alpha", client.Message{Seq: 3}, []int64{6, 7})
	for _, want := range []string{
		"one heading per issue that names the issue in words and lists its seqs",
		"for each duplicate one sentence saying why it is the same issue",
		"The group attributes decide what run drops. The report is for the reader",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
}

func TestSettledNamesTheFindingTheProposalAndTheOutcome(t *testing.T) {
	long := strings.Repeat("é", bus.DefaultMaxBody/2)
	for _, tc := range []struct {
		name, finding, kind, want string
	}{
		{"fix follows", "### Names drift\n\n- Category: gap", kindFinding, `Settled "Names drift" (finding 4) as proposed by bravo (finding): fix follows.`},
		{"dismissed", "### Names drift\r\nmore", kindDismiss, `Settled "Names drift" (finding 4) as proposed by bravo (dismiss): dismissed.`},
		{"first line with text", "\n###\nplain words", kindPropose, `Settled "plain words" (finding 4) as proposed by bravo (propose): fix follows.`},
		{"leading # that is not a heading", "#123 is broken", kindFinding, `Settled "#123 is broken" (finding 4) as proposed by bravo (finding): fix follows.`},
		{"seven # are not a heading", "####### deep", kindFinding, `Settled "####### deep" (finding 4) as proposed by bravo (finding): fix follows.`},
		{"no title", " \n#\n", kindFinding, "Settled finding 4 as proposed by bravo (finding): fix follows."},
		{"long title is cut", long, kindFinding, `Settled "` + strings.Repeat("é", maxTitle) + `…" (finding 4) as proposed by bravo (finding): fix follows.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := announcement(settleRec(4, 5, tc.kind, 6), tc.finding, "bravo")
			if got != tc.want || !utf8.ValidString(got) {
				t.Fatalf("settled %q, want %q", got, tc.want)
			}
		})
	}
}
