// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package transcript names messages for readers: run's own messages and
// prompts, and the loopback page. A name is words for reading. A message is
// identified by its chat and seq, never by its title, because titles are not unique.
package transcript

import (
	"fmt"
	"strings"

	"github.com/p3bot/hotseat/internal/client"
)

// MaxTitle bounds a title in characters, because a body may be one line as long as the bus allows.
const MaxTitle = 120

// Title is the first line of body that has text, trimmed, without its Markdown heading marks,
// and cut to MaxTitle characters with "…" when longer. It is empty when no line has text.
// Heading marks are one to six # before a space, a tab, or the end of the line. Any other leading # is text.
func Title(body string) string {
	for line := range strings.Lines(body) {
		title := headingText(strings.TrimSpace(line))
		if title == "" {
			continue
		}
		if r := []rune(title); len(r) > MaxTitle {
			return strings.TrimSpace(string(r[:MaxTitle])) + "…"
		}
		return title
	}
	return ""
}

func headingText(line string) string {
	rest := strings.TrimLeft(line, "#")
	if len(line)-len(rest) > 6 || rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return line
	}
	return strings.TrimSpace(rest)
}

// Mention names m in prose as its sender, its kind, and its quoted Title, then its seq in brackets:
// bravo's finding "The flag is unused" (seq 9). A body with no text leaves the title out.
func Mention(m client.Message) string {
	if title := Title(m.Body); title != "" {
		return fmt.Sprintf("%s's %s \"%s\" (seq %d)", m.From, m.Kind, title, m.Seq)
	}
	return fmt.Sprintf("%s's %s (seq %d)", m.From, m.Kind, m.Seq)
}
