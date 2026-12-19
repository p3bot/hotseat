// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
)

// threadHTML is the thread page for root in chat job, under a turn at seq 1, holding root and replies.
func threadHTML(t *testing.T, root int64, replies ...int64) string {
	t.Helper()
	view := &threadView{
		Chat:      "job",
		Ancestors: []threadLink{{Text: "run's turn: Phase 1", Href: threadPath("job", 1)}},
		Words:     "alice's say: body",
		Messages:  []messageItem{fixtureItem("job", root)},
	}
	for _, seq := range replies {
		view.Messages = append(view.Messages, replyItem("job", seq, root))
	}
	return renderPage(t, page{Kind: kindThread, Name: "job", Thread: view})
}

// dialogPage is a transcript whose newest message, seq 9, replies to seq 3.
func dialogPage(t *testing.T) *pageDOM {
	t.Helper()
	p := transcriptFixture("job", "", 8)
	p.Group.Messages = append([]messageItem{replyItem("job", 9, 3)}, p.Group.Messages...)
	return loadPage(t, renderPage(t, p), "/chats/job", "")
}

const (
	reLinkJS     = `document.querySelector("#transcript a.re")`
	threadBodyJS = `document.getElementById("thread-body")`
	dialogOpenJS = `document.getElementById("thread-dialog").open`
)

// dialogState is the dialog's open flag, how many times a modal was shown, and the seqs it holds.
func dialogState(d *pageDOM) string {
	return d.str(dialogOpenJS + ` + "|" + __shownCount + "|" + ` + threadBodyJS + `.querySelectorAll("li.message").map(function (li) { return li.getAttribute("data-seq"); }).join(",")`)
}

func TestReLinkOpensItsThreadInOneDialogAndAStepReplacesIt(t *testing.T) {
	d := dialogPage(t)
	d.serve(true, threadHTML(t, 3, 9))
	d.run("var __opener = " + reLinkJS + "; __click(__opener)")
	if got := d.str(`__fetches.join(" ")`); got != "/chats/job/threads/3 streams=1" {
		t.Fatalf("fetches %q", got)
	}
	if got := dialogState(d); got != "true|1|3,9" {
		t.Fatalf("dialog %q", got)
	}
	if got := d.str(threadBodyJS + `.querySelectorAll("li.message").filter(function (li) { return li.hasAttribute("id"); }).length`); got != "0" {
		t.Fatalf("%s thread messages keep the transcript's ids", got)
	}
	if got := d.str(threadBodyJS + `.querySelector(".thread-chat").textContent`); got != "In job" {
		t.Fatalf("dialog names chat %q", got)
	}
	if got := d.str(threadBodyJS + `.querySelector(".crumbs [aria-current]").textContent`); got != "alice's say: body" {
		t.Fatalf("breadcrumb %q", got)
	}
	if got := d.str(`document.getElementById("transcript").children.length`); got != "2" {
		t.Fatalf("the transcript changed: %s items", got)
	}

	d.serve(true, threadHTML(t, 1, 2, 4))
	d.run(`__click(` + threadBodyJS + `.querySelector(".crumbs a.thread-link"))`)
	if got := dialogState(d); got != "true|1|1,2,4" {
		t.Fatalf("step %q", got)
	}
	d.serve(true, threadHTML(t, 2, 5))
	d.run(`__click(` + threadBodyJS + `.querySelector("li[data-seq=\"4\"] a.re"))`)
	if got := dialogState(d); got != "true|1|2,5" {
		t.Fatalf("re step %q", got)
	}

	d.run(`__escape(document.getElementById("thread-dialog"))`)
	if got := d.str(dialogOpenJS + ` + "|" + (document.activeElement === __opener)`); got != "false|true" {
		t.Fatalf("escape left %q", got)
	}
}

func TestThreadBodyScrollsUnderAFixedHeadAndAStepStartsAtItsTop(t *testing.T) {
	d := dialogPage(t)
	html := renderPage(t, transcriptFixture("job", "", 8))
	for _, rule := range []string{
		"#thread-dialog[open] { display: flex; flex-direction: column; overflow: hidden; }",
		"#thread-body { flex: 1 1 auto; min-height: 0; overflow: auto; }",
	} {
		if !strings.Contains(html, rule) {
			t.Fatalf("page lacks %s", rule)
		}
	}
	if strings.Contains(html, "#thread-dialog { display") {
		t.Fatal("a display rule on the closed dialog would override the hidden default")
	}
	d.serve(true, threadHTML(t, 3, 9))
	d.run(`__click(` + reLinkJS + `)`)
	d.run(threadBodyJS + `.scrollTop = 500`)
	d.serve(true, threadHTML(t, 1, 3))
	d.run(`__click(` + threadBodyJS + `.querySelector(".crumbs a.thread-link"))`)
	if got := d.str(threadBodyJS + `.scrollTop`); got != "0" {
		t.Fatalf("step left the thread scrolled to %s", got)
	}
}

func TestThreadDialogShowsAFailedFetchAsAnErrorLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*pageDOM)
		want  string
	}{
		{"refused with a reason", func(d *pageDOM) { d.serve(false, bus.ReasonThreadsRoot+"\n") }, bus.ReasonThreadsRoot},
		{"failed with no text", func(d *pageDOM) { d.serve(false, "") }, "the thread did not load"},
		{"ok without a thread", func(d *pageDOM) { d.serve(true, "<p>nothing</p>") }, "the thread did not load"},
		{"network failure", func(d *pageDOM) { d.serveNetworkFailure() }, "the thread did not load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dialogPage(t)
			tc.serve(d)
			d.run("var __opener = " + reLinkJS + "; __click(__opener)")
			if got := d.str(dialogOpenJS + ` + "|" + ` + threadBodyJS + `.querySelector(".thread-error").textContent`); got != "true|"+tc.want {
				t.Fatalf("dialog %q", got)
			}
			d.run(`__click(document.getElementById("thread-close"))`)
			if got := d.str(dialogOpenJS + ` + "|" + (document.activeElement === __opener)`); got != "false|true" {
				t.Fatalf("close left %q", got)
			}
		})
	}
}

func TestSlowThreadAnswerDoesNotReplaceALaterStep(t *testing.T) {
	d := dialogPage(t)
	d.run(`__pages.push({ hold: true }); __click(` + reLinkJS + `)`)
	d.serve(true, threadHTML(t, 1, 2))
	d.run(`__click(document.querySelector("#transcript a.re"))`)
	if got := dialogState(d); got != "true|1|1,2" {
		t.Fatalf("later step %q", got)
	}
	d.set("__arg", threadHTML(t, 3, 9))
	d.run(`__release({ ok: true, html: __arg })`)
	if got := dialogState(d); got != "true|1|1,2" {
		t.Fatalf("slow answer replaced the step: %q", got)
	}
}

func TestModifiedClickOnAThreadLinkIsLeftToTheBrowser(t *testing.T) {
	d := dialogPage(t)
	d.run(`var __ev = { type: "click", bubbles: true, ctrlKey: true }; ` + reLinkJS + `.dispatchEvent(__ev)`)
	if got := d.str(`__fetches.length + "|" + ` + dialogOpenJS + ` + "|" + !!__ev.defaultPrevented`); got != "0|false|false" {
		t.Fatalf("modified click %q", got)
	}
}

func TestThreadPageStepsOpenTheDialogWithoutAStream(t *testing.T) {
	d := loadPage(t, threadHTML(t, 3, 9), "/chats/job/threads/3", "")
	if got := d.str(`__sources.length`); got != "0" {
		t.Fatalf("thread page opened %s streams", got)
	}
	d.serve(true, threadHTML(t, 1, 3))
	d.run(`__click(document.querySelector("#thread .crumbs a.thread-link"))`)
	if got := dialogState(d); got != "true|1|1,3" {
		t.Fatalf("dialog %q", got)
	}
}
