// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

func replyItem(chat string, seq, re int64) messageItem {
	item := fixtureItem(chat, seq)
	item.Message.Re = &re
	return item
}

func historyFixture(name, next string, seqs ...int64) page {
	p := transcriptFixture(name, next, seqs...)
	p.History = true
	p.NewestHref = chatPath(name)
	return p
}

func TestMessageFootNamesTheReTargetAndLinksItsThread(t *testing.T) {
	target := func(body string) *client.Message {
		return &client.Message{Seq: 3, From: "grok", Kind: "propose", Body: body}
	}
	resolved := func(chat, body string) messageItem {
		item := replyItem(chat, 9, 3)
		item.Target = target(body)
		return item
	}
	const seqN = `<span class="seq-n">9</span>`
	cases := []struct {
		name string
		item messageItem
		want string
	}{
		{"resolved", resolved("beta", "# Keep the command\nand more"),
			seqN + `<a class="re thread-link" href="/chats/beta/threads/3">re grok&#39;s propose: Keep the command</a></span><span class="kind"`},
		{"target without text", resolved("beta", "\n "),
			seqN + `<a class="re thread-link" href="/chats/beta/threads/3">re grok&#39;s propose</a></span>`},
		{"title stays text", resolved("beta", "<b>x</b> **y**"),
			seqN + `<a class="re thread-link" href="/chats/beta/threads/3">re grok&#39;s propose: &lt;b&gt;x&lt;/b&gt; **y**</a></span>`},
		{"unresolved falls back to the seq", replyItem("beta", 9, 3),
			seqN + `<a class="re thread-link" href="/chats/beta/threads/3">re 3</a></span><span class="kind"`},
		{"chat without a link keeps the words as text", resolved("..", "Keep the command"),
			seqN + `<span class="re">re grok&#39;s propose: Keep the command</span></span>`},
		{"no reply", fixtureItem("beta", 9), seqN + `</span><span class="kind"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages := map[string]string{
				"messages": renderPage(t, page{Kind: kindMessages, Group: &messageGroup{Outcome: "ok", Messages: []messageItem{tc.item}}}),
			}
			frag, err := renderBlock("messageItem", tc.item)
			if err != nil {
				t.Fatal(err)
			}
			pages["event"] = frag
			if tc.item.Chat == "beta" {
				transcript := chatPage("beta")
				transcript.Group = &messageGroup{Outcome: "ok", Messages: []messageItem{tc.item}}
				pages["transcript"] = renderPage(t, transcript)
			}
			for where, html := range pages {
				if !strings.Contains(html, tc.want) {
					t.Fatalf("%s foot lacks %s\n%s", where, tc.want, html)
				}
				if strings.Contains(tc.want, `class="re`) != strings.Contains(html, `class="re`) {
					t.Fatalf("%s re shown wrongly\n%s", where, html)
				}
				if strings.Contains(html, "?before=") {
					t.Fatalf("%s links a history group\n%s", where, html)
				}
			}
		})
	}
}

func TestTranscriptServedWithBeforeIsAHistoryViewLinkingTheNewestGroup(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "a")
	first := sendSeq(t, addr, "", "a", "first")
	for i := range groupLimit + 5 {
		sendSeq(t, addr, "", "a", "later"+strconv.FormatInt(i, 10))
	}

	for _, path := range []string{"/", "/chats/a"} {
		status, body, _ := doPage(t, mustGet(t, page.URL+path))
		if status != http.StatusOK || strings.Contains(body, " data-history>") || strings.Contains(body, `id="newest"`) {
			t.Fatalf("%s is a history view or failed: %d\n%s", path, status, body)
		}
	}

	status, body, _ := doPage(t, mustGet(t, page.URL+"/chats/a?before="+strconv.FormatInt(first+1, 10)))
	if status != http.StatusOK {
		t.Fatalf("history %d\n%s", status, body)
	}
	if !strings.Contains(body, `<section id="transcript-section" data-history>`) || !strings.Contains(body, `<p id="newest"><a href="/chats/a">Newest messages</a></p>`) {
		t.Fatalf("history markers\n%s", body)
	}
	at := strings.Index(body, `<ol id="transcript">`)
	if at < 0 {
		t.Fatalf("history has no transcript list\n%s", body)
	}
	list := body[at:]
	top := `<li class="message" id="msg-a-` + strconv.FormatInt(first, 10) + `"`
	if !strings.HasPrefix(strings.TrimPrefix(list, "<ol id=\"transcript\">\n"), top) {
		t.Fatalf("the message below before is not the top of the group\n%s", list)
	}
}

func TestHistoryStreamSendsNoMessageOrResetAndFollowsClose(t *testing.T) {
	addr := newBus(t, "", false)
	proxy := newBusProxy(t, addr)
	page, _ := newPage(t, proxy.addr(), "")
	createChat(t, addr, "", "a")
	createChat(t, addr, "", "b")
	for i := range groupLimit + 5 {
		sendSeq(t, addr, "", "a", "a"+strconv.FormatInt(i, 10))
	}

	s := openEvents(t, page.URL+"/events?chat=a&view=history", nil)
	expectChats(t, s.next(t))
	expectMeta(t, s.next(t), "open")
	proxy.waitCount(t, bus.PathWatch, 2)
	sendSeq(t, addr, "", "b", "b1")
	sendSeq(t, addr, "", "a", "a-live")
	if res := busCall(t, addr, "", "close", client.CloseRequest{Chat: "a"}); res.Outcome != bus.OutcomeOK {
		t.Fatalf("close %+v", res)
	}
	for {
		ev := s.nextExcept(t, eventChats)
		if ev.Name == eventMeta && strings.Contains(ev.Data, `data-status="closed"`) {
			break
		}
		if ev.Name != eventMeta {
			t.Fatalf("history sent %+v", ev)
		}
	}
	s.close()
	for _, name := range []string{"event: " + eventMessage, "event: " + eventReset, "id: "} {
		if strings.Contains(s.raw(), name) {
			t.Fatalf("history stream has %q\n%s", name, s.raw())
		}
	}
}

func TestHistoryStreamRefusesAfterAndIgnoresLastEventID(t *testing.T) {
	addr := newBus(t, "", false)
	proxy := newBusProxy(t, addr)
	page, _ := newPage(t, proxy.addr(), "")
	createChat(t, addr, "", "a")
	for _, query := range []string{
		"view=history&chat=a&after=0",
		"view=history&chat=a&after=x",
		"view=history",
		"view=history&chat=",
	} {
		status, body, hdr := doPage(t, mustGet(t, page.URL+"/events?"+query))
		if status != http.StatusBadRequest || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain") || strings.TrimSpace(body) == "" {
			t.Fatalf("%q: %d %q %q", query, status, hdr.Get("Content-Type"), body)
		}
	}
	if n := proxy.count(""); n != 0 {
		t.Fatalf("bus calls %d", n)
	}

	status, body, hdr := doPage(t, mustGet(t, page.URL+"/events?view=history&chat="+url.QueryEscape("bad name")))
	if status != http.StatusBadRequest || hdr.Get("Content-Type") == "text/event-stream" || strings.TrimSpace(body) != bus.ReasonBadChat {
		t.Fatalf("bus-refused name: %d %q %q", status, hdr.Get("Content-Type"), body)
	}

	req := mustGet(t, page.URL+"/events?view=history&chat=a")
	req.Header.Set("Last-Event-ID", "not a seq")
	s := openRequest(t, req)
	expectChats(t, s.next(t))
	expectMeta(t, s.next(t), "open")
}

func TestHistoryWatchWaitsOnRevAlone(t *testing.T) {
	st := stream{view: viewHistory, name: "a"}
	for _, hasRev := range []bool{false, true} {
		st.hasRev = hasRev
		req := st.watchRequest()
		if req.Cursor != nil || req.Limit != nil || req.Chat != "a" {
			t.Fatalf("hasRev %v: %+v", hasRev, req)
		}
		if hasRev != (req.Rev != nil) {
			t.Fatalf("hasRev %v: rev %v", hasRev, req.Rev)
		}
	}
}

func TestHistoryViewOpensTheHistoryStreamAndDoesNotReload(t *testing.T) {
	d := loadPage(t, renderPage(t, historyFixture("job", "/chats/job?before=38", 40, 39, 38)), "/chats/job?before=41", "")
	if got := d.str("__streamURLs()"); got != "/events?chat=job&view=history" {
		t.Fatalf("streams %q", got)
	}
	if got := d.str(`Object.keys(__openStreams()[0].listeners).sort().join(",")`); got != "chats,meta" {
		t.Fatalf("listeners %q", got)
	}
	d.emit("chats", chatsEvent(t, "job", []client.Chat{{Name: "job", Status: "open"}}))
	d.emit("meta", metaEvent(t, "job", []client.Chat{{Name: "job", Status: "closed"}}))
	if got := d.str(`__fetches.length + " " + __seqs("transcript") + " " + location.search`); got != "0 40,39,38 ?before=41" {
		t.Fatalf("history reloaded: %q", got)
	}
	if got := d.str(`__text_of("chat-status")`); got != "closed" {
		t.Fatalf("meta %q", got)
	}

	d.serve(true, renderPage(t, historyFixture("job", "", 37)))
	d.run("__intersect()")
	if got := d.str(`__seqs("transcript")`); got != "40,39,38,37" {
		t.Fatalf("older group %q", got)
	}

	d.run(`__setVisibility("hidden")`)
	d.run(`__setVisibility("visible")`)
	if got := d.str("__streamURLs()"); got != "/events?chat=job&view=history" {
		t.Fatalf("visible again %q", got)
	}
}

func TestHistoryViewWithAFailedGroupDoesNotReload(t *testing.T) {
	p := historyFixture("job", "")
	p.Group = &messageGroup{Outcome: "unavailable", Reason: "down"}
	d := loadPage(t, renderPage(t, p), "/chats/job?before=41", "")
	d.emit("chats", chatsEvent(t, "job", []client.Chat{{Name: "job", Status: "open"}}))
	if got := d.str(`__fetches.length + " " + __streamURLs()`); got != "0 /events?chat=job&view=history" {
		t.Fatalf("history reloaded: %q", got)
	}
}
