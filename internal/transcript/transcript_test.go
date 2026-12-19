// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package transcript

import (
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/client"
)

func TestTitleIsTheFirstLineWithTextWithoutHeadingMarksCutToMaxTitle(t *testing.T) {
	long := strings.Repeat("é", MaxTitle+5)
	for _, tc := range []struct {
		name, body, want string
	}{
		{"plain", "Keep the flag\nbecause", "Keep the flag"},
		{"leading blank lines", "\n  \n\tKeep it  \nmore", "Keep it"},
		{"heading", "## Keep it\n", "Keep it"},
		{"six marks", "###### Six", "Six"},
		{"seven marks are text", "####### Seven", "####### Seven"},
		{"mark before a tab", "#\tTabbed", "Tabbed"},
		{"mark without a space is text", "#hashtag", "#hashtag"},
		{"bare marks are no text", "##\nNext line", "Next line"},
		{"no text", " \n\t\n", ""},
		{"empty", "", ""},
		{"cut at MaxTitle characters", long, strings.Repeat("é", MaxTitle) + "…"},
		{"exactly MaxTitle", strings.Repeat("a", MaxTitle), strings.Repeat("a", MaxTitle)},
		{"cut drops trailing space", strings.Repeat("a", MaxTitle-1) + "  tail", strings.Repeat("a", MaxTitle-1) + "…"},
	} {
		if got := Title(tc.body); got != tc.want {
			t.Errorf("%s: Title(%q) = %q, want %q", tc.name, tc.body, got, tc.want)
		}
	}
}

func TestMentionNamesSenderKindTitleThenSeqInBrackets(t *testing.T) {
	titled := client.Message{Seq: 9, From: "bravo", Kind: "finding", Body: "# The flag is unused\n\ndetail"}
	if got := Mention(titled); got != `bravo's finding "The flag is unused" (seq 9)` {
		t.Errorf("Mention %q", got)
	}
	empty := client.Message{Seq: 4, From: "alpha", Kind: "turn", Body: "\n \n"}
	if got := Mention(empty); got != "alpha's turn (seq 4)" {
		t.Errorf("Mention without text %q", got)
	}
}
