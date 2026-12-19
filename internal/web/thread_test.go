// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

// post stores one message and returns its seq.
func post(t *testing.T, addr, chat, from, kind, body string, re int64, attrs ...client.Attribute) int64 {
	t.Helper()
	req := client.SendRequest{
		Chat: chat, From: from, To: []string{}, Body: body, Kind: kind, Attributes: attrs,
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{chat, from, kind, body, strconv.FormatInt(re, 10)}, "\x00")))
	req.TxID = hex.EncodeToString(sum[:8])
	if re > 0 {
		req.Re = &re
	}
	res := busCall(t, addr, "", "send", req)
	if res.Outcome != bus.OutcomeOK || res.Message == nil {
		t.Fatalf("send %s: %+v", kind, res)
	}
	return res.Message.Seq
}

func groupAttr(value string) client.Attribute {
	return client.Attribute{Key: attrGroup, Value: value}
}

// reLink is the foot of a reply whose target resolved, as text reads once the page is unescaped.
func reLink(chat string, seq int64, words string) string {
	return `<a class="re thread-link" href="` + threadPath(chat, seq) + `">re ` + words + `</a>`
}

// getText is getPage with the body unescaped, so a test states page text as a reader sees it.
func getText(t *testing.T, rawURL string) (int, string, http.Header) {
	t.Helper()
	status, body, hdr := getPage(t, rawURL)
	return status, html.UnescapeString(body), hdr
}

func TestReNamesItsTargetOnEveryViewAndTheStream(t *testing.T) {
	addr := newBus(t, "", false)
	proxy := newBusProxy(t, addr)
	page, _ := newPage(t, proxy.addr(), "")
	createChat(t, addr, "", "a")
	createChat(t, addr, "", "b")
	finding := post(t, addr, "a", "grok", "finding", "# Keep the command\n\ndetail", 0)
	other := post(t, addr, "b", "opus", "finding", "Other chat", 0)
	for i := range groupLimit + 5 {
		sendSeq(t, addr, "", "a", "filler"+strconv.FormatInt(i, 10))
	}
	propose := post(t, addr, "a", "sonnet", "propose", "Remove the flag", finding)
	agree := post(t, addr, "a", "grok", "agree", "yes", propose)
	post(t, addr, "b", "codex", "agree", "fine", other)
	toFinding := reLink("a", finding, "grok's finding: Keep the command")
	toPropose := reLink("a", propose, "sonnet's propose: Remove the flag")
	toOther := reLink("b", other, "opus's finding: Other chat")

	before := proxy.count(bus.PathRead)
	_, body, _ := getText(t, page.URL+"/")
	for _, want := range []string{toFinding, toPropose, toOther} {
		if !strings.Contains(body, want) {
			t.Fatalf("messages lacks %s\n%s", want, body)
		}
	}
	if got := proxy.count(bus.PathRead) - before; got != 2 {
		t.Fatalf("messages resolved with %d reads, want one per chat with a missing target", got)
	}

	for _, path := range []string{"/chats/a", "/chats/a?before=" + strconv.FormatInt(agree+1, 10)} {
		before = proxy.count(bus.PathRead)
		_, body, _ = getText(t, page.URL+path)
		if !strings.Contains(body, toFinding) || !strings.Contains(body, toPropose) {
			t.Fatalf("%s lacks a resolved re\n%s", path, body)
		}
		// The window scan takes two reads of 50 over the chat's 58 messages, then one read resolves the target outside it.
		if got := proxy.count(bus.PathRead) - before; got != 3 {
			t.Fatalf("%s took %d reads, want the scan's 2 and one to resolve", path, got)
		}
	}

	s := openEvents(t, page.URL+"/events?chat=a&after="+strconv.FormatInt(agree, 10), nil)
	defer s.close()
	expectChats(t, s.nextExcept(t, eventMeta))
	settled := post(t, addr, "a", "run", "settled", "Settled.", propose)
	ev := s.nextExcept(t, eventMeta)
	expectMessage(t, ev, settled, "a")
	if !strings.Contains(html.UnescapeString(ev.Data), toPropose) {
		t.Fatalf("streamed message lacks %s\n%s", toPropose, ev.Data)
	}
}

func TestReInAChatWithoutALinkKeepsTheWordsAsText(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "..")
	target := post(t, addr, "..", "grok", "finding", "Dots", 0)
	post(t, addr, "..", "opus", "agree", "yes", target)
	_, body, _ := getText(t, page.URL+"/")
	if !strings.Contains(body, `<span class="re">re grok's finding: Dots</span>`) || strings.Contains(body, "/threads/") {
		t.Fatalf("dot chat re\n%s", body)
	}
	frag, err := renderBlock("thread", &threadView{Chat: ".."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(frag, `<p class="thread-chat">In ..</p>`) {
		t.Fatalf("dot chat thread links its chat\n%s", frag)
	}
}

// runChat stores a chat shaped as run writes one: a turn, two findings an aggregate groups,
// a discussion of the kept one, a second aggregate that disagrees, and messages outside the thread.
type runChat struct {
	turn, kept, dup, groups, propose, agree, settled, fixed, failed, other, alone int64
}

func newRunChat(t *testing.T, addr string) runChat {
	t.Helper()
	createChat(t, addr, "", "job")
	var c runChat
	c.turn = post(t, addr, "job", "run", "turn", "# Phase 1\n\nReview.", 0, client.Attribute{Key: "mode", Value: "parallel"})
	c.kept = post(t, addr, "job", "sonnet", "finding", "# The flag is unused", c.turn)
	c.dup = post(t, addr, "job", "grok", "finding", "The flag --x is unused", c.turn)
	c.groups = post(t, addr, "job", "opus", "aggregate", "Grouped.", c.turn, groupAttr(strconv.FormatInt(c.kept, 10)+" "+strconv.FormatInt(c.dup, 10)))
	c.propose = post(t, addr, "job", "grok", "propose", "Remove the flag", c.kept)
	c.agree = post(t, addr, "job", "sonnet", "agree", "Agreed.", c.kept)
	c.settled = post(t, addr, "job", "run", "settled", "Settled.", c.propose)
	c.fixed = post(t, addr, "job", "sonnet", "fixed", "Removed.", c.kept)
	c.failed = post(t, addr, "job", "run", "error", "bravo sent no stance.", c.kept, client.Attribute{Key: "class", Value: "no stance"})
	c.other = post(t, addr, "job", "alice", "say", "Unrelated.", 0)
	c.alone = post(t, addr, "job", "codex", "aggregate", "Regrouped.", c.turn, groupAttr(strconv.FormatInt(c.dup, 10)))
	return c
}

// messageSeqs is the data-seq of each message in the thread section, in page order.
func messageSeqs(t *testing.T, body string) []int64 {
	t.Helper()
	at := strings.Index(body, `<ol class="thread-messages">`)
	if at < 0 {
		t.Fatalf("no thread messages\n%s", body)
	}
	var out []int64
	rest := body[at:]
	for {
		i := strings.Index(rest, ` data-seq="`)
		if i < 0 {
			return out
		}
		rest = rest[i+len(` data-seq="`):]
		n, err := strconv.ParseInt(rest[:strings.IndexByte(rest, '"')], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
}

func threadLinkHTML(seq int64, text string) string {
	return `<a class="thread-link" href="` + threadPath("job", seq) + `">` + text + `</a>`
}

func TestThreadPageShowsTheThreadInSeqOrderUnderItsBreadcrumb(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	c := newRunChat(t, addr)

	status, body, hdr := getText(t, page.URL+threadPath("job", c.kept))
	if status != http.StatusOK || !strings.HasPrefix(hdr.Get("Content-Type"), "text/html") {
		t.Fatalf("thread %d %v\n%s", status, hdr, body)
	}
	want := []int64{c.kept, c.propose, c.agree, c.settled, c.fixed, c.failed}
	if got := messageSeqs(t, body); !equalSeqs(got, want) {
		t.Fatalf("thread messages %v, want %v", got, want)
	}
	crumbs := `<nav class="crumbs" aria-label="Thread path"><ol><li>` + threadLinkHTML(c.turn, "run's turn: Phase 1") +
		`</li><li aria-current="page">sonnet's finding: The flag is unused</li></ol></nav>`
	if !strings.Contains(body, `<section id="thread" class="thread">`+"\n"+`<p class="thread-chat">In <a href="/chats/job">job</a></p>`) {
		t.Fatalf("thread does not name its chat\n%s", body)
	}
	if !strings.Contains(body, crumbs) {
		t.Fatalf("breadcrumb lacks %s\n%s", crumbs, body)
	}
	for _, foot := range []string{
		reLink("job", c.kept, "sonnet's finding: The flag is unused"),
		reLink("job", c.propose, "grok's propose: Remove the flag"),
	} {
		if !strings.Contains(body, foot) {
			t.Fatalf("thread foot lacks %s\n%s", foot, body)
		}
	}

	status, body, _ = getText(t, page.URL+threadPath("job", c.settled))
	if status != http.StatusOK {
		t.Fatalf("settled thread %d\n%s", status, body)
	}
	path := `<li>` + threadLinkHTML(c.turn, "run's turn: Phase 1") + `</li><li>` + threadLinkHTML(c.kept, "sonnet's finding: The flag is unused") +
		`</li><li>` + threadLinkHTML(c.propose, "grok's propose: Remove the flag") + `</li><li aria-current="page">run's settled: Settled.</li>`
	if !strings.Contains(body, path) {
		t.Fatalf("breadcrumb lacks %s\n%s", path, body)
	}
	if strings.Contains(body, `class="groupings"`) {
		t.Fatalf("a settled message lists groupings\n%s", body)
	}
}

func equalSeqs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFindingThreadCreditsEachAggregateThatGroupsIt(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	c := newRunChat(t, addr)
	by := func(name string, seq int64) string {
		return threadLinkHTML(seq, name+"'s aggregate (seq "+strconv.FormatInt(seq, 10)+")")
	}
	keptMention := threadLinkHTML(c.kept, `sonnet's finding "The flag is unused" (seq `+strconv.FormatInt(c.kept, 10)+`)`)
	dupMention := threadLinkHTML(c.dup, `grok's finding "The flag --x is unused" (seq `+strconv.FormatInt(c.dup, 10)+`)`)

	for _, tc := range []struct {
		name  string
		seq   int64
		lines []string
	}{
		{"kept names the dropped", c.kept, []string{by("opus", c.groups) + " drops " + dupMention}},
		{"dropped names the kept, and a disagreeing aggregate shows too", c.dup, []string{
			by("opus", c.groups) + " drops this for " + keptMention,
			by("codex", c.alone) + " keeps this alone",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, body, _ := getText(t, page.URL+threadPath("job", tc.seq))
			want := `<ul class="groupings" aria-label="Aggregates"><li>` + strings.Join(tc.lines, "</li><li>") + `</li></ul>`
			if !strings.Contains(body, want) {
				t.Fatalf("groupings lack %s\n%s", want, body)
			}
		})
	}
}

func TestThreadFailuresArePlainTextWithTheirStatus(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	sendSeq(t, addr, "", "job", "one")
	down, _ := newPage(t, "127.0.0.1:1", "")

	for _, tc := range []struct {
		name   string
		url    string
		status int
		reason string
	}{
		{"seq that is not a number", page.URL + "/chats/job/threads/abc", http.StatusBadRequest, reasonThreadSeq},
		{"seq zero", page.URL + "/chats/job/threads/0", http.StatusBadRequest, reasonThreadSeq},
		{"negative seq", page.URL + "/chats/job/threads/-2", http.StatusBadRequest, reasonThreadSeq},
		{"chat the bus refuses", page.URL + "/chats/nope/threads/1", http.StatusBadRequest, ""},
		{"missing message", page.URL + "/chats/job/threads/99", http.StatusNotFound, bus.ReasonThreadsRoot},
		{"bus the page cannot reach", down.URL + "/chats/job/threads/1", http.StatusBadGateway, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body, hdr := getPage(t, tc.url)
			if status != tc.status || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain") || hdr.Get("Cache-Control") != "no-store" {
				t.Fatalf("%d %v\n%s", status, hdr, body)
			}
			if strings.TrimSpace(body) == "" || strings.Contains(body, "<") {
				t.Fatalf("body is not a plain reason: %q", body)
			}
			if tc.reason != "" && strings.TrimSpace(body) != tc.reason {
				t.Fatalf("reason %q, want %q", body, tc.reason)
			}
		})
	}
}

func TestThreadPageCarriesNoTokenAndAPlainPageWorksWithoutTheScript(t *testing.T) {
	const token = "hstk-thread-token"
	addr := newBus(t, token, false)
	page, logs := newPage(t, addr, token)
	createChat(t, addr, token, "job")
	root := sendSeq(t, addr, token, "job", "root")
	reply := busCall(t, addr, token, "send", client.SendRequest{Chat: "job", From: "bob", To: []string{}, Body: "reply", TxID: "r", Kind: "say", Re: &root})
	if reply.Outcome != bus.OutcomeOK {
		t.Fatalf("reply %+v", reply)
	}
	_, body, hdr := getPage(t, page.URL+threadPath("job", root))
	if !strings.Contains(body, `<section id="thread" class="thread">`) || !strings.Contains(body, ">reply<") {
		t.Fatalf("thread\n%s", body)
	}
	assertOmits(t, "thread page", body, token)
	assertOmits(t, "thread headers", headerText(hdr), token)
	assertOmits(t, "logs", logs.String(), token)
	if strings.Contains(body, `data-position=`) {
		t.Fatalf("thread shows a position\n%s", body)
	}
}

func TestReadAtReachesEachTargetPastAThreadLongerThanAPage(t *testing.T) {
	addr := newBus(t, "", false)
	proxy := newBusProxy(t, addr)
	createChat(t, addr, "", "a")
	first := post(t, addr, "a", "grok", "finding", "First", 0)
	for i := range groupLimit + 10 {
		post(t, addr, "a", "opus", "agree", "reply "+strconv.FormatInt(i, 10), first)
	}
	second := post(t, addr, "a", "sonnet", "finding", "Second", 0)

	before := proxy.count(bus.PathRead)
	got, res, err := Server{BusAddress: proxy.addr()}.readAt(context.Background(), "a", []int64{second, first, first})
	if err != nil || res.Outcome != bus.OutcomeOK {
		t.Fatalf("readAt %+v %v", res, err)
	}
	if len(got) != 2 || got[first].Body != "First" || got[second].Body != "Second" {
		t.Fatalf("readAt got %+v", got)
	}
	if n := proxy.count(bus.PathRead) - before; n != 2 {
		t.Fatalf("readAt took %d reads, want one per page that starts at an unread target", n)
	}
}

func TestThreadLongerThanOneReadShowsTheFirstMessagesAndSaysSo(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	setThreadLimit(t, 3)
	createChat(t, addr, "", "job")
	root := post(t, addr, "job", "grok", "finding", "Root", 0)
	var replies []int64
	for i := range 4 {
		replies = append(replies, post(t, addr, "job", "opus", "agree", "reply "+strconv.Itoa(i), root))
	}
	_, body, _ := getText(t, page.URL+threadPath("job", root))
	if got := messageSeqs(t, body); !equalSeqs(got, []int64{root, replies[0], replies[1]}) {
		t.Fatalf("thread messages %v", got)
	}
	if !strings.Contains(body, `class="hint thread-more"`) {
		t.Fatalf("a cut thread does not say so\n%s", body)
	}
}

func TestFindingThreadPagesThroughAggregatesPastOneRead(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	c := newRunChat(t, addr)
	setThreadLimit(t, 1)
	_, body, _ := getText(t, page.URL+threadPath("job", c.dup))
	for _, by := range []string{"opus's aggregate (seq " + strconv.FormatInt(c.groups, 10) + ")", "codex's aggregate (seq " + strconv.FormatInt(c.alone, 10) + ")"} {
		if !strings.Contains(body, by) {
			t.Fatalf("groupings lack %s\n%s", by, body)
		}
	}
}

func TestThreadRequestWhoseCallerHasGoneWritesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	const host = "127.0.0.1:4999"
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+threadPath("job", 3), nil)
	rec := httptest.NewRecorder()
	Server{BusAddress: "127.0.0.1:1", ListenHost: host}.Handler().ServeHTTP(rec, req)
	if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Fatalf("wrote %v %q", rec.Header(), rec.Body.String())
	}
}

func setThreadLimit(t *testing.T, n int64) {
	t.Helper()
	old := threadLimit
	threadLimit = n
	t.Cleanup(func() { threadLimit = old })
}
