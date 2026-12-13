// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"bytes"
	"context"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/hotseat/assets"
	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
	"github.com/p3bot/hotseat/internal/store"
)

var pageClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func TestLinesOfKeepsOrderRepeatsAndSpacesAndSkipsBlanks(t *testing.T) {
	if got := linesOf(""); got == nil || len(got) != 0 {
		t.Fatalf("%#v", got)
	}
	got := linesOf("carol\r\n\nbob\ncarol\n  bob")
	want := []string{"carol", "bob", "carol", "  bob"}
	if len(got) != len(want) {
		t.Fatalf("%#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%#v", got)
		}
	}
}

func TestOldConversationsPathIsNotFound(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "alpha")
	for _, path := range []string{"/conversations", "/conversations/alpha"} {
		if status, body, _ := getPage(t, page.URL+path); status != http.StatusNotFound {
			t.Fatalf("%s = %d %s", path, status, body)
		}
	}
	if status, body, _ := getPage(t, page.URL+"/chats/alpha"); status != http.StatusOK {
		t.Fatalf("chat = %d %s", status, body)
	}
}

func TestListShowsOpenAndClosed(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	status, body, hdr := getPage(t, page.URL+"/chats")
	if status != http.StatusOK || !strings.Contains(body, `id="open-empty">No open chats.<`) || !strings.Contains(body, `id="closed-empty">No closed chats.<`) || !strings.Contains(body, "<title>Hotseat - Chats</title>") {
		t.Fatalf("empty %d %s", status, body)
	}
	_, home, _ := getPage(t, page.URL+"/")
	if !strings.Contains(home, `id="empty">No messages.<`) {
		t.Fatalf("messages\n%s", home)
	}
	assertNoCookie(t, hdr)

	createChat(t, addr, "", "alpha")
	createChat(t, addr, "", "beta")
	closed := busCall(t, addr, "", "close", client.CloseRequest{Chat: "beta"})
	if closed.Outcome != bus.OutcomeOK {
		t.Fatalf("close %+v", closed)
	}
	_, body, hdr = getPage(t, page.URL+"/chats")
	assertNoCookie(t, hdr)
	openAt := strings.Index(body, `id="open-chats"`)
	alpha := strings.Index(body, ">alpha<")
	closedAt := strings.Index(body, `id="closed-chats"`)
	beta := strings.Index(body, ">beta<")
	if openAt < 0 || alpha < openAt || closedAt < alpha || beta < closedAt {
		t.Fatalf("open %d alpha %d closed %d beta %d\n%s", openAt, alpha, closedAt, beta, body)
	}
	_, body, _ = getPage(t, page.URL+"/chats/beta")
	if !strings.Contains(body, `id="chat-status"`) || !strings.Contains(body, `data-status="closed">closed<`) || !strings.Contains(body, "<title>Hotseat - beta</title>") {
		t.Fatalf("beta\n%s", body)
	}
	if strings.Contains(logs.String(), "cursor=") {
		t.Fatalf("log stored a cursor: %s", logs.String())
	}
}

func TestStoredSendMovesChatFirst(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "alpha")
	createChat(t, addr, "", "beta")
	sendMsg(t, addr, "", "beta", "alice", nil, "old", "b")

	form := url.Values{}
	form.Set("chat", "alpha")
	form.Set("from", "alice")
	form.Set("kind", "say")
	form.Set("body", "new")
	form.Set("txid", "a")
	body, _, _ := postStored(t, messagesURL(page.URL, "alpha"), form)
	if !strings.Contains(body, ">new<") {
		t.Fatalf("stored\n%s", body)
	}
	alpha := strings.Index(body, `data-name="alpha"`)
	beta := strings.Index(body, `data-name="beta"`)
	if alpha < 0 || beta < 0 || alpha > beta {
		t.Fatalf("index alpha %d beta %d\n%s", alpha, beta, body)
	}
}

func TestNoOpenChatsKeepsBothSections(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "alpha")
	closed := busCall(t, addr, "", "close", client.CloseRequest{Chat: "alpha"})
	if closed.Outcome != bus.OutcomeOK {
		t.Fatalf("close %+v", closed)
	}
	_, body, _ := getPage(t, page.URL+"/chats")
	closedAt := strings.Index(body, `id="closed-chats"`)
	if !strings.Contains(body, `id="open-empty">No open chats.<`) || closedAt < 0 || strings.Index(body, ">alpha<") < closedAt {
		t.Fatalf("closed\n%s", body)
	}
}

func TestOpenListFollowsNewestMessage(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	created := busCall(t, addr, "", "create", client.CreateRequest{
		Name: "alpha", Task: "tasks:review", Ticket: "foo-x234", Seat: "bravo", Directory: "/tmp/work",
		Roster: []client.RosterEntry{{Name: "bravo"}},
	})
	if created.Outcome != bus.OutcomeOK {
		t.Fatalf("create %+v", created)
	}
	createChat(t, addr, "", "beta")
	sendMsg(t, addr, "", "alpha", "alice", []string{}, "one", "a")
	sendMsg(t, addr, "", "beta", "alice", []string{}, "two", "b")

	_, body, _ := getPage(t, page.URL+"/chats")
	beta := strings.Index(body, ">beta<")
	alpha := strings.Index(body, ">alpha<")
	if beta < 0 || alpha < beta {
		t.Fatalf("list beta %d alpha %d\n%s", beta, alpha, body)
	}
	if !strings.Contains(body, "<dt>Task</dt><dd>tasks:review</dd>") || !strings.Contains(body, "<dt>Ticket</dt><dd>foo-x234</dd>") || !strings.Contains(body, "<dt>Seat</dt><dd>bravo</dd>") {
		t.Fatalf("list binding\n%s", body)
	}
	betaName := strings.Index(body, `data-name="beta"`)
	alphaName := strings.Index(body, `data-name="alpha"`)
	if betaName < 0 || alphaName < betaName {
		t.Fatalf("index beta %d alpha %d\n%s", betaName, alphaName, body)
	}
	_, chat, _ := getPage(t, page.URL+"/chats/alpha")
	if !strings.Contains(chat, `id="task">tasks:review<`) || !strings.Contains(chat, `id="ticket">foo-x234<`) || !strings.Contains(chat, `id="seat">bravo<`) || !strings.Contains(chat, `id="directory">/tmp/work<`) || !strings.Contains(chat, `id="send-pen"`) {
		t.Fatalf("header\n%s", chat)
	}
}

func TestMessagesShowsTheNewestAcrossChats(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "alpha")
	createChat(t, addr, "", "beta")
	createChat(t, addr, "", "gamma")
	createChat(t, addr, "", "quiet")
	sendMsg(t, addr, "", "gamma", "alice", nil, "gamma-note", "g")
	sendMsg(t, addr, "", "alpha", "alice", nil, "old-alpha", "a1")
	sendMsg(t, addr, "", "beta", "alice", nil, "beta-only", "b")
	sendMsg(t, addr, "", "alpha", "alice", nil, "new-alpha", "a2")
	shut := busCall(t, addr, "", "close", client.CloseRequest{Chat: "gamma"})
	if shut.Outcome != bus.OutcomeOK {
		t.Fatalf("close %+v", shut)
	}

	_, body, _ := getPage(t, page.URL+"/")
	newest := strings.Index(body, ">new-alpha<")
	beta := strings.Index(body, ">beta-only<")
	old := strings.Index(body, ">old-alpha<")
	gamma := strings.Index(body, ">gamma-note<")
	if newest < 0 || beta < newest || old < beta || gamma < old || strings.Contains(body, ">quiet<") {
		t.Fatalf("messages newest %d beta %d old %d gamma %d\n%s", newest, beta, old, gamma, body)
	}
	if !strings.Contains(body, `href="/chats/alpha"`) || !strings.Contains(body, "<title>Hotseat</title>") || !strings.Contains(body, `id="nav-messages" aria-current="page">Messages`) || !strings.Contains(body, "<h1>Messages</h1>") {
		t.Fatalf("links\n%s", body)
	}
}

func TestMessagesLoadsTheNextOlderGroupByBeforePosition(t *testing.T) {
	prev := groupLimit
	groupLimit = 2
	t.Cleanup(func() { groupLimit = prev })

	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "alpha")
	createChat(t, addr, "", "beta")
	sendMsg(t, addr, "", "alpha", "alice", nil, "one", "k1")
	sendMsg(t, addr, "", "beta", "alice", nil, "two", "k2")
	sendMsg(t, addr, "", "alpha", "alice", nil, "three", "k3")

	_, first, _ := getPage(t, page.URL+"/")
	three := strings.Index(first, ">three<")
	two := strings.Index(first, ">two<")
	if three < 0 || two < three || strings.Contains(first, ">one<") {
		t.Fatalf("newest group three %d two %d\n%s", three, two, first)
	}
	if !strings.Contains(first, `data-seq="2" data-position="3" data-chat="alpha"`) || !strings.Contains(first, `data-seq="1" data-position="2" data-chat="beta"`) {
		t.Fatalf("items\n%s", first)
	}
	href := attr(t, first, `id="more" data-next="`)
	if href != "/?before_position=2" {
		t.Fatalf("href %s", href)
	}
	if !strings.Contains(first, `id="group-error"`) {
		t.Fatalf("no place for a failed load\n%s", first)
	}
	_, next, _ := getPage(t, page.URL+href)
	if strings.Contains(next, ">three<") || strings.Contains(next, ">two<") || !strings.Contains(next, `data-seq="1" data-position="1" data-chat="alpha"`) || !strings.Contains(next, ">one<") {
		t.Fatalf("older group\n%s", next)
	}
	if strings.Contains(next, `id="more"`) {
		t.Fatalf("oldest group offered another\n%s", next)
	}
	_, past, _ := getPage(t, page.URL+"/?before_position=1")
	if !strings.Contains(past, `id="empty">No messages.<`) || strings.Contains(past, `id="more"`) {
		t.Fatalf("below the oldest\n%s", past)
	}
	for _, bad := range []string{"abc", "0", "-3"} {
		_, body, _ := getPage(t, page.URL+"/?before_position="+bad)
		if !strings.Contains(body, `id="notice">`+bus.ReasonBeforePositionRange+`<`) || strings.Contains(body, `id="messages"`) || strings.Contains(body, `id="empty"`) {
			t.Fatalf("before %s\n%s", bad, body)
		}
	}
}

func TestDotNamesHaveNoPageLink(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", ".")
	createChat(t, addr, "", "..")
	sendMsg(t, addr, "", ".", "alice", nil, "dot-body", "d")
	sendMsg(t, addr, "", "..", "alice", nil, "dotdot-body", "dd")

	_, list, _ := getPage(t, page.URL+"/chats")
	if !strings.Contains(list, `class="name">.</span>`) || !strings.Contains(list, `class="name">..</span>`) {
		t.Fatalf("list\n%s", list)
	}
	if strings.Contains(list, `href="/chats/."`) || strings.Contains(list, `href="/chats/.."`) {
		t.Fatalf("linked a dot name\n%s", list)
	}
	_, recent, _ := getPage(t, page.URL+"/")
	if !strings.Contains(recent, ">dot-body<") || !strings.Contains(recent, ">dotdot-body<") {
		t.Fatalf("recent\n%s", recent)
	}
	if strings.Contains(recent, `href="/chats/."`) || strings.Contains(recent, `href="/chats/.."`) {
		t.Fatalf("recent linked a dot name\n%s", recent)
	}
}

func TestListSplitsOpenAndClosedInBusOrder(t *testing.T) {
	cs := []client.Chat{
		{Name: "newest", Status: "open"},
		{Name: "older", Status: "closed"},
		{Name: "alpha", Status: "open"},
		{Name: "zed", Status: "closed"},
	}
	var p page
	applyList(&p, &cs)
	names := func(rows []chatRow) string {
		var out []string
		for _, r := range rows {
			out = append(out, r.Name)
		}
		return strings.Join(out, ",")
	}
	var index []string
	for _, e := range p.Index {
		index = append(index, e.Name)
	}
	if got := strings.Join(index, ","); got != "newest,older,alpha,zed" {
		t.Fatalf("index %v", got)
	}
	if got := names(p.Open); got != "newest,alpha" {
		t.Fatalf("open %v", got)
	}
	if got := names(p.Closed); got != "older,zed" {
		t.Fatalf("closed %v", got)
	}
}

func TestReadShowsNewestThenOlderGroup(t *testing.T) {
	prev := groupLimit
	groupLimit = 2
	t.Cleanup(func() { groupLimit = prev })

	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	sendMsg(t, addr, "", "job", "alice", []string{"bob"}, "one", "k1")
	sendMsg(t, addr, "", "job", "alice", []string{"carol"}, "two", "k2")
	sendMsg(t, addr, "", "job", "alice", []string{}, "three", "k3")

	firstURL := page.URL + "/chats/job"
	_, first, hdr := getPage(t, firstURL)
	_, second, _ := getPage(t, firstURL)
	if first != second {
		t.Fatalf("repeat differed\n%s\n%s", first, second)
	}
	assertNoCookie(t, hdr)
	if strings.Contains(first, `id="read-outcome"`) {
		t.Fatalf("outcome shown\n%s", first)
	}
	if strings.Contains(first, `name="cursor"`) || strings.Contains(first, `name="limit"`) {
		t.Fatalf("cursor form\n%s", first)
	}
	three := strings.Index(first, ">three<")
	two := strings.Index(first, ">two<")
	one := strings.Index(first, ">one<")
	if three < 0 || two < three || one >= 0 {
		t.Fatalf("page three %d two %d one %d\n%s", three, two, one, first)
	}
	href := attr(t, first, `id="more" data-next="`)
	if !strings.Contains(href, "before=2") || strings.Contains(href, "limit=") {
		t.Fatalf("href %s", href)
	}
	_, next, _ := getPage(t, page.URL+href)
	if strings.Contains(next, ">three<") || strings.Contains(next, ">two<") || !strings.Contains(next, ">one<") || !strings.Contains(next, `data-seq="1" data-chat="job"`) {
		t.Fatalf("older group\n%s", next)
	}
	if strings.Contains(next, `id="more"`) {
		t.Fatalf("oldest group offered another\n%s", next)
	}
	_, again, _ := getPage(t, firstURL)
	if again != first {
		t.Fatal("group changed on the server")
	}

	for _, before := range []string{"abc", "0", "-3"} {
		_, bad, _ := getPage(t, page.URL+"/chats/job?before="+before)
		if !strings.Contains(bad, `id="notice">`+noticeBeforeRange+`<`) || strings.Contains(bad, `id="transcript"`) {
			t.Fatalf("before %s\n%s", before, bad)
		}
	}
	if strings.Contains(logs.String(), "cursor=") || strings.Contains(logs.String(), "k1") || strings.Contains(logs.String(), "txid") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestSendUsesSuppliedKeyAndClosedStaysReadable(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "carol\n\nbob")
	form.Set("kind", "say")
	form.Set("body", "<b>&")
	form.Set("txid", "idem-9f3a")

	stored, hdr, pageHdr := postStored(t, messagesURL(page.URL, "job"), form)
	assertNoCookie(t, hdr)
	assertNoCookie(t, pageHdr)
	if strings.Contains(stored, `id="send-outcome"`) {
		t.Fatalf("stored\n%s", stored)
	}
	if !strings.Contains(stored, "&lt;b&gt;&amp;") || strings.Contains(stored, "<b>&") {
		t.Fatalf("escape\n%s", stored)
	}
	carol := strings.Index(stored, `class="addressee">carol<`)
	bob := strings.Index(stored, `class="addressee">bob<`)
	if carol < 0 || bob < carol {
		t.Fatalf("to order\n%s", stored)
	}
	if !strings.Contains(stored, `class="from">alice<`) || !strings.Contains(stored, `From:`) || !strings.Contains(stored, `data-kind="say">say<`) || strings.Contains(stored, `class="txid"`) {
		t.Fatalf("identity\n%s", stored)
	}
	if !strings.Contains(stored, `id="kind" name="kind"`) || strings.Contains(stored, "member join") || strings.Contains(stored, "/members") {
		t.Fatalf("form\n%s", stored)
	}
	if strings.Contains(stored, `value="idem-9f3a"`) || !strings.Contains(stored, `id="txid" name="txid" value=""`) {
		t.Fatalf("ok send kept the field\n%s", stored)
	}
	if strings.Contains(stored, `id="send-dialog" data-send-open`) || strings.Contains(stored, `id="send-dialog" open`) || !strings.Contains(stored, `id="send-pen"`) {
		t.Fatalf("stored send\n%s", stored)
	}
	if !strings.Contains(stored, "crypto.getRandomValues") || !strings.Contains(pageHdr.Get("Content-Security-Policy"), "script-src 'unsafe-inline'") {
		t.Fatalf("script or policy\n%s\n%s", pageHdr.Get("Content-Security-Policy"), stored)
	}

	again, _, _ := postStored(t, messagesURL(page.URL, "job"), form)
	if strings.Count(again, "&lt;b&gt;&amp;") != 2 || strings.Contains(again, `id="send-outcome"`) {
		t.Fatalf("again\n%s", again)
	}
	if !strings.Contains(again, `class="from">alice<`) {
		t.Fatalf("original message\n%s", again)
	}

	changed := url.Values{}
	changed.Set("chat", "job")
	changed.Set("from", "alice")
	changed.Set("to", "carol\n\nbob")
	changed.Set("kind", "say")
	changed.Set("body", "other")
	changed.Set("txid", "idem-9f3a")
	_, conflict, _ := postPage(t, messagesURL(page.URL, "job"), changed)
	if !strings.Contains(conflict, `id="send-outcome">refused<`) || !strings.Contains(conflict, bus.ReasonKeyConflict) {
		t.Fatalf("conflict\n%s", conflict)
	}
	if strings.Contains(conflict, `id="send-dialog" open`) || !strings.Contains(conflict, `id="send-dialog" data-send-open`) {
		t.Fatalf("refused send closed the form\n%s", conflict)
	}
	if !strings.Contains(conflict, `id="txid" name="txid" value="idem-9f3a"`) {
		t.Fatalf("refused send dropped the id\n%s", conflict)
	}

	emptyKey := url.Values{}
	emptyKey.Set("chat", "job")
	emptyKey.Set("from", "alice")
	emptyKey.Set("to", "bob")
	emptyKey.Set("kind", "say")
	emptyKey.Set("body", "nope")
	emptyKey.Set("txid", "")
	_, missing, _ := postPage(t, messagesURL(page.URL, "job"), emptyKey)
	if !strings.Contains(missing, bus.ReasonKeyRequired) {
		t.Fatalf("empty key\n%s", missing)
	}

	_, transcript, _ := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	if strings.Count(transcript, "&lt;b&gt;&amp;") != 2 || strings.Contains(transcript, ">other<") || strings.Contains(transcript, ">nope<") || !strings.Contains(transcript, `class="from">alice<`) || !strings.Contains(transcript, `data-kind="say">say<`) {
		t.Fatalf("transcript\n%s", transcript)
	}

	shut := busCall(t, addr, "", "close", client.CloseRequest{Chat: "job"})
	if shut.Outcome != bus.OutcomeOK {
		t.Fatalf("close %+v", shut)
	}
	fresh := url.Values{}
	fresh.Set("chat", "job")
	fresh.Set("from", "alice")
	fresh.Set("to", "bob")
	fresh.Set("kind", "say")
	fresh.Set("body", "later")
	fresh.Set("txid", "idem-new")
	stored, _, _ = postStored(t, messagesURL(page.URL, "job"), fresh)
	if strings.Contains(stored, `id="send-outcome"`) || !strings.Contains(stored, ">later<") {
		t.Fatalf("closed send\n%s", stored)
	}
	if !strings.Contains(stored, `id="send-form"`) || !strings.Contains(stored, `data-status="closed">closed<`) {
		t.Fatalf("not readable\n%s", stored)
	}
	_, still, _ := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	if strings.Count(still, "&lt;b&gt;&amp;") != 2 || !strings.Contains(still, ">later<") {
		t.Fatalf("changed\n%s", still)
	}
	if strings.Contains(still, `id="read-outcome"`) || !strings.Contains(still, `data-status="closed">closed<`) {
		t.Fatalf("read closed\n%s", still)
	}
	replay, _, _ := postStored(t, messagesURL(page.URL, "job"), form)
	if strings.Count(replay, "&lt;b&gt;&amp;") != 2 || !strings.Contains(replay, ">later<") {
		t.Fatalf("replay\n%s", replay)
	}
	_, final, _ := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	if strings.Count(final, "&lt;b&gt;&amp;") != 2 {
		t.Fatalf("replay wrote\n%s", final)
	}
	if strings.Contains(logs.String(), "idem-9f3a") || strings.Contains(logs.String(), "idem-new") || strings.Contains(logs.String(), "cursor=") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestFailedSendKeepsThePostedID(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	page, logs := newPage(t, addr, "")
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("kind", "say")
	form.Set("body", "hello")
	form.Set("txid", "keep-me")
	_, body, _ := postPage(t, messagesURL(page.URL, "job"), form)
	if !strings.Contains(body, client.OutcomeConnectionFailure) || !strings.Contains(body, `id="txid" name="txid" value="keep-me"`) {
		t.Fatalf("page\n%s", body)
	}
	if strings.Contains(logs.String(), "keep-me") || strings.Contains(logs.String(), "txid=") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestOpenChatShowsNewestFirst(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	sendMsg(t, addr, "", "job", "alice", []string{"bob"}, "one", "k1")
	sendMsg(t, addr, "", "job", "alice", []string{"carol"}, "two", "k2")

	_, blank, _ := getPage(t, page.URL+"/chats/job")
	if strings.Contains(blank, `name="cursor"`) || strings.Contains(blank, `name="limit"`) {
		t.Fatalf("cursor form\n%s", blank)
	}
	two := strings.Index(blank, ">two<")
	one := strings.Index(blank, ">one<")
	if two < 0 || one < two {
		t.Fatalf("order two %d one %d\n%s", two, one, blank)
	}

	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "bob")
	form.Set("kind", "say")
	form.Set("body", "via-page")
	form.Set("txid", "page-key")
	sent, _, _ := postStored(t, messagesURL(page.URL, "job"), form)
	if strings.Contains(sent, `name="cursor"`) || strings.Contains(sent, "page-key=") || !strings.Contains(sent, `action="/chats/job/messages"`) {
		t.Fatalf("send\n%s", sent)
	}
	transcript := sent[strings.Index(sent, `id="transcript"`):]
	via := strings.Index(transcript, ">via-page<")
	if via < 0 || strings.Index(transcript, ">two<") < via {
		t.Fatalf("transcript\n%s", sent)
	}
	if strings.Contains(logs.String(), "page-key") || strings.Contains(logs.String(), "cursor=") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestSendRejectsForeignOrigin(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "bob")
	form.Set("kind", "say")
	form.Set("body", "pwned-cross-site")
	form.Set("txid", "idem-foreign")
	foreign := []http.Header{
		{"Origin": {"https://evil.example"}, "Sec-Fetch-Site": {"cross-site"}},
		{"Origin": {"null"}},
		{"Origin": {"http://127.0.0.1:9"}, "Sec-Fetch-Site": {"same-site"}},
		{"Origin": {page.URL}, "Sec-Fetch-Site": {"cross-site"}},
	}
	for _, h := range foreign {
		status, body, _ := postHeaders(t, messagesURL(page.URL, "job"), form, h)
		if status != http.StatusForbidden || !strings.Contains(body, `id="notice">this send did not come from this page<`) {
			t.Fatalf("headers %v → %d %s", h, status, body)
		}
		if strings.Contains(body, "pwned-cross-site") || strings.Contains(body, "idem-foreign") || strings.Contains(body, `id="send-form"`) {
			t.Fatalf("echoed the foreign post\n%s", body)
		}
	}
	got := busCall(t, addr, "", "read", client.ReadRequest{Chat: "job", Cursor: 0, Limit: 10})
	if got.Outcome != bus.OutcomeOK || got.Messages == nil || len(*got.Messages) != 0 {
		t.Fatalf("transcript %+v", got.Messages)
	}

	own := http.Header{"Origin": {page.URL}, "Sec-Fetch-Site": {"same-origin"}}
	status, _, hdr := postHeaders(t, messagesURL(page.URL, "job"), form, own)
	if hdr.Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("referrer policy %q", hdr.Get("Referrer-Policy"))
	}
	if status != http.StatusSeeOther {
		t.Fatalf("same origin %d", status)
	}
	_, body, _ := getPage(t, resolveLocation(t, messagesURL(page.URL, "job"), hdr.Get("Location")))
	if !strings.Contains(body, ">pwned-cross-site<") || strings.Contains(body, `id="send-outcome"`) {
		t.Fatalf("same origin %s", body)
	}
	if strings.Contains(logs.String(), "idem-foreign") {
		t.Fatalf("log %s", logs.String())
	}
	if !strings.Contains(logs.String(), "cross-site request") {
		t.Fatalf("missing refusal log %s", logs.String())
	}
}

func TestSendShowsParseFormError(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")

	postRaw := func(body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, messagesURL(page.URL, "job"), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := pageClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(got)
	}

	status, got := postRaw("chat=job&txid=idem-bad-escape&body=%")
	const escape = `invalid URL escape "%"`
	if status != http.StatusOK || !strings.Contains(got, `id="notice">`+html.EscapeString(escape)+`<`) {
		t.Fatalf("escape %d %s", status, got)
	}
	if strings.Contains(got, "idem-bad-escape") || strings.Contains(got, `id="send-form"`) || strings.Contains(got, "the form could not be read") {
		t.Fatalf("echoed the bad form\n%s", got)
	}

	const marker = "idem-too-large"
	var big strings.Builder
	big.Grow(len(marker) + (10 << 20) + 1)
	big.WriteString(marker)
	big.WriteString(strings.Repeat("a", (10<<20)+1))
	status, got = postRaw(big.String())
	const tooLarge = "http: POST too large"
	if status != http.StatusOK || !strings.Contains(got, `id="notice">`+tooLarge+`<`) {
		snippet := got
		if len(snippet) > 500 {
			snippet = snippet[:500]
		}
		t.Fatalf("size %d %s", status, snippet)
	}
	if strings.Contains(got, marker) || strings.Contains(got, `id="send-form"`) {
		t.Fatal("echoed the large form")
	}

	text := logs.String()
	if !strings.Contains(text, "invalid URL escape") || !strings.Contains(text, tooLarge) {
		t.Fatalf("log %s", text)
	}
	if strings.Contains(text, "idem-bad-escape") || strings.Contains(text, marker) || strings.Contains(text, "cursor=") {
		t.Fatalf("log stored the form %s", text)
	}

	read := busCall(t, addr, "", "read", client.ReadRequest{Chat: "job", Cursor: 0, Limit: 10})
	if read.Outcome != bus.OutcomeOK || read.Messages == nil || len(*read.Messages) != 0 {
		t.Fatalf("transcript %+v", read.Messages)
	}
}

func TestPageRejectsADifferentHost(t *testing.T) {
	addr := newBus(t, "", false)
	page, logs := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "bob")
	form.Set("kind", "say")
	form.Set("body", "pwned-rebind")
	form.Set("txid", "idem-rebind")

	post := func(host, origin, site string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, messagesURL(page.URL, "job"), strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		resp, err := pageClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}

	status, body := post("evil.example:4728", "http://evil.example:4728", "same-origin")
	if status != http.StatusForbidden || !strings.Contains(body, `id="notice">this page does not serve that host<`) {
		t.Fatalf("rebind %d %s", status, body)
	}
	if strings.Contains(body, "pwned-rebind") || strings.Contains(body, "idem-rebind") || strings.Contains(body, ">job<") {
		t.Fatalf("echoed the rebound post\n%s", body)
	}
	status, body = post("evil.example:4728", "", "")
	if status != http.StatusForbidden || strings.Contains(body, "pwned-rebind") {
		t.Fatalf("curl host %d %s", status, body)
	}

	greq, err := http.NewRequest(http.MethodGet, page.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	greq.Host = "evil.example:4728"
	gresp, err := pageClient.Do(greq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gresp.Body.Close() }()
	gbody, err := io.ReadAll(gresp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if gresp.StatusCode != http.StatusForbidden || strings.Contains(string(gbody), ">job<") {
		t.Fatalf("list %d %s", gresp.StatusCode, gbody)
	}

	got := busCall(t, addr, "", "read", client.ReadRequest{Chat: "job", Cursor: 0, Limit: 10})
	if got.Outcome != bus.OutcomeOK || got.Messages == nil || len(*got.Messages) != 0 {
		t.Fatalf("transcript %+v", got.Messages)
	}
	text := logs.String()
	if strings.Contains(text, "evil.example") || strings.Contains(text, "pwned-rebind") || strings.Contains(text, "idem-rebind") {
		t.Fatalf("log %s", text)
	}
	if strings.Contains(text, "op=list") || strings.Contains(text, "op=send") || !strings.Contains(text, "wrong host") {
		t.Fatalf("log %s", text)
	}

	u, err := url.Parse(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	status, body = post("localhost:"+u.Port(), "http://localhost:"+u.Port(), "same-origin")
	if status != http.StatusSeeOther || strings.Contains(body, ">pwned-rebind<") {
		t.Fatalf("localhost %d %s", status, body)
	}
	status, body = post("localhost:9", "http://localhost:9", "same-origin")
	if status != http.StatusForbidden || strings.Contains(body, `id="stored"`) {
		t.Fatalf("localhost port %d %s", status, body)
	}
}

func TestWrongHost(t *testing.T) {
	cases := []struct {
		name   string
		listen string
		host   string
		want   bool
	}{
		{name: "bound", listen: "127.0.0.1:4728", host: "127.0.0.1:4728", want: false},
		{name: "localhost alias", listen: "127.0.0.1:4728", host: "localhost:4728", want: false},
		{name: "localhost case", listen: "127.0.0.1:4728", host: "LocalHost:4728", want: false},
		{name: "localhost other port", listen: "127.0.0.1:4728", host: "localhost:9", want: true},
		{name: "rebind name", listen: "127.0.0.1:4728", host: "evil.example:4728", want: true},
		{name: "ipv6 alias", listen: "[::1]:4728", host: "localhost:4728", want: false},
		{name: "ipv6 omits port", listen: "[::1]:80", host: "[::1]", want: false},
		{name: "ipv6 states port", listen: "[::1]:80", host: "[::1]:80", want: false},
		{name: "ipv6 omitted port is 80", listen: "[::1]:4728", host: "[::1]", want: true},
		{name: "ipv6 other spelling", listen: "[::1]:80", host: "[0:0:0:0:0:0:0:1]", want: true},
		{name: "remote no alias", listen: "192.0.2.10:4728", host: "localhost:4728", want: true},
		{name: "remote itself", listen: "192.0.2.10:4728", host: "192.0.2.10:4728", want: false},
		{name: "unspecified", listen: "0.0.0.0:4728", host: "127.0.0.1:4728", want: true},
		{name: "empty listen", listen: "", host: "127.0.0.1:4728", want: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tt.host+"/", nil)
			req.Host = tt.host
			if got := (Server{ListenHost: tt.listen}).wrongHost(req); got != tt.want {
				t.Fatalf("wrongHost = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestForeignSend(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		site   string
		host   string
		want   bool
	}{
		{name: "no headers", host: "127.0.0.1:4728", want: false},
		{name: "cross-site", origin: "https://evil.example", site: "cross-site", host: "127.0.0.1:4728", want: true},
		{name: "null origin", origin: "null", host: "127.0.0.1:4728", want: true},
		{name: "other port", origin: "http://127.0.0.1:9", site: "same-site", host: "127.0.0.1:4728", want: true},
		{name: "same origin", origin: "http://127.0.0.1:4728", site: "same-origin", host: "127.0.0.1:4728", want: false},
		{name: "default port", origin: "http://127.0.0.1", host: "127.0.0.1", want: false},
		{name: "ipv6 default port", origin: "http://[::1]", host: "[::1]", want: false},
		{name: "ipv6 origin omits port", origin: "http://[::1]", host: "[::1]:80", want: false},
		{name: "cross-site wins", origin: "http://127.0.0.1:4728", site: "cross-site", host: "127.0.0.1:4728", want: true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://"+tt.host+"/send", nil)
			req.Host = tt.host
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.site != "" {
				req.Header.Set("Sec-Fetch-Site", tt.site)
			}
			if got := foreignSend(req); got != tt.want {
				t.Fatalf("foreign = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUnfilteredReadHasNoRoster(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	sendMsg(t, addr, "", "job", "alice", []string{"bob"}, "for-bob", "a")
	sendMsg(t, addr, "", "job", "alice", []string{}, "for-none", "b")
	sendMsg(t, addr, "", "job", "carol", []string{"alice"}, "for-carol", "c")
	_, body, _ := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	bob := strings.Index(body, ">for-bob<")
	none := strings.Index(body, ">for-none<")
	carol := strings.Index(body, ">for-carol<")
	if carol < 0 || none < carol || bob < none {
		t.Fatalf("order carol %d none %d bob %d\n%s", carol, none, bob, body)
	}
	if strings.Contains(body, `name="name"`) {
		t.Fatal("name filter")
	}
	lower := strings.ToLower(body)
	for _, word := range []string{"member", "presence", "roster", ">create<", ">wait<", ">close<", "/create", "/wait", "/close"} {
		if strings.Contains(lower, word) {
			t.Fatalf("found %s\n%s", word, body)
		}
	}
	for _, path := range []string{"/create", "/wait", "/close"} {
		status, _, _ := getPage(t, page.URL+path)
		if status == http.StatusOK {
			t.Fatalf("%s served", path)
		}
	}
}

func TestLoopbackWorksWithoutToken(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	_, body, _ := getPage(t, page.URL+"/chats")
	if !strings.Contains(body, `id="open-chats"`) || !strings.Contains(body, ">job<") {
		t.Fatalf("list\n%s", body)
	}
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "bob")
	form.Set("kind", "say")
	form.Set("body", "hello")
	form.Set("txid", "k")
	stored, _, _ := postStored(t, messagesURL(page.URL, "job"), form)
	if !strings.Contains(stored, ">hello<") {
		t.Fatalf("send\n%s", stored)
	}
	_, read, _ := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	if !strings.Contains(read, ">hello<") || !strings.Contains(read, `class="from">alice<`) {
		t.Fatalf("read\n%s", read)
	}

	const token = "hstk-loopback-ignored"
	page2, logs := newPage(t, addr, token)
	_, body, hdr := getPage(t, page2.URL+"/chats")
	if !strings.Contains(body, ">job<") {
		t.Fatalf("with token\n%s", body)
	}
	assertOmits(t, "page", body, token)
	assertOmits(t, "headers", headerText(hdr), token)
	assertOmits(t, "logs", logs.String(), token)
}

func TestTokenStaysOffThePage(t *testing.T) {
	const token = "hstk-7f3c9a1e4b26"
	const wrong = "hstk-ffffffffffffffff"
	addr := newBus(t, token, true)

	bare, bareLogs := newPage(t, addr, "")
	_, body, hdr := getPage(t, bare.URL+"/")
	if !strings.Contains(body, bus.ReasonTokenRequired) {
		t.Fatalf("bare\n%s", body)
	}
	assertNoCookie(t, hdr)
	assertOmits(t, "bare page", body, token, wrong)
	assertOmits(t, "bare headers", headerText(hdr), token, wrong)
	assertOmits(t, "bare logs", bareLogs.String(), token, wrong)

	bad, badLogs := newPage(t, addr, wrong)
	_, refused, _ := getPage(t, bad.URL+"/")
	if !strings.Contains(refused, bus.ReasonTokenRejected) {
		t.Fatalf("wrong\n%s", refused)
	}
	assertOmits(t, "wrong page", refused, token, wrong)
	assertOmits(t, "wrong logs", badLogs.String(), token, wrong)

	page, logs := newPage(t, addr, token)
	createChat(t, addr, token, "job")
	_, body, hdr = getPage(t, page.URL+"/chats")
	if !strings.Contains(body, `id="open-chats"`) || !strings.Contains(body, ">job<") {
		t.Fatalf("list\n%s", body)
	}
	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "bob")
	form.Set("kind", "say")
	form.Set("body", "hello")
	form.Set("txid", "idem-token")
	stored, shdr, _ := postStored(t, messagesURL(page.URL, "job"), form)
	if !strings.Contains(stored, ">hello<") || !strings.Contains(stored, `class="from">alice<`) {
		t.Fatalf("send\n%s", stored)
	}
	_, read, rhdr := getPage(t, page.URL+"/chats/job?cursor=0&limit=10")
	if !strings.Contains(read, ">hello<") || !strings.Contains(read, `class="from">alice<`) || strings.Contains(read, `class="txid"`) {
		t.Fatalf("read\n%s", read)
	}
	for _, part := range []struct{ name, text string }{
		{"list", body},
		{"send", stored},
		{"read", read},
		{"list headers", headerText(hdr)},
		{"send headers", headerText(shdr)},
		{"read headers", headerText(rhdr)},
		{"logs", logs.String()},
	} {
		assertOmits(t, part.name, part.text, token, wrong)
	}
	if strings.Contains(logs.String(), "idem-token") || strings.Contains(logs.String(), "cursor=") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestProtocolIsListReadSend(t *testing.T) {
	const token = "hstk-protocol-token"
	var mu sync.Mutex
	var seen []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		seen = append(seen, r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(body))
		mu.Unlock()
		var payload string
		switch r.URL.Path {
		case bus.PathList:
			payload = `{"outcome":"ok","chats":[{"name":"job","status":"open"}]}`
		case bus.PathMessages:
			payload = `{"outcome":"ok","messages":[]}`
		case bus.PathRead:
			payload = `{"outcome":"ok","messages":[{"seq":4,"time":"t","from":"alice","to":["bob"],"body":"hello","txid":"k"}]}`
		case bus.PathSend:
			payload = `{"outcome":"ok","already_stored":false,"message":{"seq":5,"time":"t","from":"alice","to":["carol","bob"],"body":"hello","txid":"k1"}}`
		default:
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		if _, err := io.WriteString(w, payload); err != nil {
			return
		}
	}))
	t.Cleanup(fake.Close)

	var logs bytes.Buffer
	page := startPage(t, Server{
		BusAddress: fake.Listener.Addr().String(),
		Token:      token,
		Log:        slog.New(slog.NewTextHandler(&logs, nil)),
	})
	auth := "Bearer " + token
	take := func() []string {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), seen...)
		seen = nil
		return out
	}

	_, body, _ := getPage(t, page.URL+"/")
	got := take()
	list := bus.PathList + " " + auth + " {}"
	messages := bus.PathMessages + " " + auth + ` {"limit":` + strconv.FormatInt(groupLimit, 10) + `}`
	if len(got) != 2 || got[0] != list || got[1] != messages {
		t.Fatalf("messages %#v", got)
	}
	assertOmits(t, "list page", body, token)

	_, body, _ = getPage(t, page.URL+"/chats/job?before=4")
	got = take()
	readBody := bus.PathRead + " " + auth + ` {"chat":"job","cursor":0,"limit":` + strconv.FormatInt(groupLimit, 10) + `}`
	if len(got) != 2 || got[0] != bus.PathList+" "+auth+" {}" || got[1] != readBody {
		t.Fatalf("read %#v", got)
	}
	if strings.Contains(got[1], `"name"`) {
		t.Fatalf("name filter %s", got[1])
	}
	assertOmits(t, "read page", body, token)

	_, _, _ = getPage(t, page.URL+"/?before_position=4")
	got = take()
	older := bus.PathMessages + " " + auth + ` {"limit":` + strconv.FormatInt(groupLimit, 10) + `,"before_position":4}`
	if len(got) != 2 || got[0] != list || got[1] != older {
		t.Fatalf("older messages %#v", got)
	}
	_, _, _ = getPage(t, page.URL+"/?before_position=0")
	if got = take(); len(got) != 1 || got[0] != list {
		t.Fatalf("bad messages before called %#v", got)
	}

	_, _, _ = getPage(t, page.URL+"/chats/job?before=abc")
	got = take()
	if len(got) != 1 || !strings.HasPrefix(got[0], bus.PathList+" ") {
		t.Fatalf("bad before called %#v", got)
	}
	_, _, _ = getPage(t, page.URL+"/nope")
	if got = take(); len(got) != 0 {
		t.Fatalf("unknown path called %#v", got)
	}

	form := url.Values{}
	form.Set("chat", "job")
	form.Set("from", "alice")
	form.Set("to", "carol\nbob")
	form.Set("kind", "say")
	form.Set("body", "hello")
	form.Set("txid", "k1")
	_, body, _ = postPage(t, messagesURL(page.URL, "job"), form)
	got = take()
	wantPub := bus.PathSend + " " + auth + ` {"chat":"job","from":"alice","to":["carol","bob"],"body":"hello","txid":"k1","kind":"say"}`
	if len(got) != 2 || got[0] != list || got[1] != wantPub {
		t.Fatalf("send %#v", got)
	}
	assertOmits(t, "send page", body, token)
	if strings.Contains(logs.String(), token) || strings.Contains(logs.String(), "k1") || strings.Contains(logs.String(), "cursor=") {
		t.Fatalf("logs %s", logs.String())
	}
}

func TestServeRefusesNonLoopback(t *testing.T) {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("addr %T", ln.Addr())
	}
	dial := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port))
	err = Serve(context.Background(), ln, "127.0.0.1:1", "hstk-page-secret", slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "page listen address must be loopback") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), "hstk-page-secret") {
		t.Fatalf("err includes the token: %v", err)
	}
	conn, dialErr := net.DialTimeout("tcp", dial, 100*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatal("still listening")
	}
}

func TestBusDownIsAnOutcome(t *testing.T) {
	page, _ := newPage(t, "127.0.0.1:1", "")
	status, body, _ := getPage(t, page.URL+"/")
	if status != http.StatusOK || !strings.Contains(body, client.OutcomeConnectionFailure) || strings.Contains(body, `id="empty"`) {
		t.Fatalf("%d %s", status, body)
	}
	status, body, _ = getPage(t, page.URL+"/chats")
	if status != http.StatusOK || !strings.Contains(body, client.OutcomeConnectionFailure) || strings.Contains(body, `id="open-section"`) || strings.Contains(body, `id="closed-section"`) {
		t.Fatalf("list %d %s", status, body)
	}
}

func TestIconIsServedWithoutABus(t *testing.T) {
	page := startPage(t, Server{BusAddress: "127.0.0.1:1", Log: slog.New(slog.DiscardHandler)})
	code, body, hdr := getPage(t, page.URL+routeIcon)
	if code != http.StatusOK || body != assets.Icon() {
		t.Fatalf("%d\n%s", code, body)
	}
	if hdr.Get("Content-Type") != "image/svg+xml" || hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers %v", hdr)
	}
	if !strings.Contains(hdr.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("policy %q", hdr.Get("Content-Security-Policy"))
	}
}

func TestEveryPageLinksTheIconAndPolicyAllowsIt(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	for _, path := range []string{"/", routeChats, chatPath("job")} {
		_, body, hdr := getPage(t, page.URL+path)
		if !strings.Contains(body, `<link rel="icon" type="image/svg+xml" href="/favicon.svg">`) {
			t.Fatalf("%s: no icon link", path)
		}
		if !strings.Contains(hdr.Get("Content-Security-Policy"), "img-src 'self'") {
			t.Fatalf("%s: policy %q", path, hdr.Get("Content-Security-Policy"))
		}
	}
}

func TestHandlerWritesNoStore(t *testing.T) {
	wd := t.TempDir()
	t.Chdir(wd)
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	getPage(t, page.URL+"/")
	entries, err := os.ReadDir(wd)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

func newBus(t *testing.T, token string, remote bool) string {
	t.Helper()
	network := "tcp"
	bind := "127.0.0.1:0"
	if remote {
		network = "tcp4"
		bind = "0.0.0.0:0"
	}
	ln, err := net.Listen(network, bind)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- bus.Serve(ctx, ln, st, bus.Options{
			Token:  token,
			Logger: slog.New(slog.DiscardHandler),
		})
	}()
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("addr %T", ln.Addr())
	}
	dial := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port))
	waitHealthy(t, dial, errCh)
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("bus: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("bus did not stop")
		}
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return dial
}

func newPage(t *testing.T, busAddr, token string) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	logs := &bytes.Buffer{}
	srv := startPage(t, Server{
		BusAddress: busAddr,
		Token:      token,
		Log:        slog.New(slog.NewTextHandler(logs, nil)),
	})
	return srv, logs
}

// startPage binds a loopback page and records that address as the only host it serves.
func startPage(t *testing.T, s Server) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.NewServeMux())
	s.ListenHost = srv.Listener.Addr().String()
	srv.Config.Handler = s.Handler()
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// waitHealthy waits until the bus answers pass. The socket accepts before
// Serve has opened the service, so a dial alone does not show it is serving.
func waitHealthy(t *testing.T, addr string, errCh <-chan error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("bus stopped: %v", err)
		default:
		}
		resp, err := pageClient.Get("http://" + addr + bus.PathHealth)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("bus on %s did not pass health", addr)
}

func waitListen(t *testing.T, addr string, errCh <-chan error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		if errCh != nil {
			select {
			case err := <-errCh:
				t.Fatalf("stopped: %v", err)
			default:
			}
		}
		conn, err := net.DialTimeout("tcp", addr, 20*time.Millisecond)
		if err == nil {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		last = err
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("did not listen on %s: %v", addr, last)
}

func resolveLocation(t *testing.T, base, loc string) string {
	t.Helper()
	b, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	r, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	return b.ResolveReference(r).String()
}

func messagesURL(base, name string) string {
	return base + "/chats/" + url.PathEscape(name) + "/messages"
}

// postStored requires the stored-send redirect and returns that chat page.
// The first header is the redirect. The second header is the chat page.
func postStored(t *testing.T, rawURL string, form url.Values) (string, http.Header, http.Header) {
	t.Helper()
	status, body, hdr := postPage(t, rawURL, form)
	if status != http.StatusSeeOther {
		t.Fatalf("send %d\n%s", status, body)
	}
	loc := resolveLocation(t, rawURL, hdr.Get("Location"))
	if !strings.Contains(loc, "/chats/") || strings.HasSuffix(loc, "/messages") {
		t.Fatalf("location %q", loc)
	}
	got, page, pageHdr := getPage(t, loc)
	if got != http.StatusOK {
		t.Fatalf("redirect %d %s", got, page)
	}
	return page, hdr, pageHdr
}

func getPage(t *testing.T, rawURL string) (int, string, http.Header) {
	t.Helper()
	resp, err := pageClient.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), resp.Header.Clone()
}

func postPage(t *testing.T, rawURL string, form url.Values) (int, string, http.Header) {
	t.Helper()
	return postHeaders(t, rawURL, form, nil)
}

func postHeaders(t *testing.T, rawURL string, form url.Values, header http.Header) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, vals := range header {
		req.Header[k] = append([]string(nil), vals...)
	}
	resp, err := pageClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body), resp.Header.Clone()
}

func busCall(t *testing.T, addr, token, op string, body any) client.Result {
	t.Helper()
	res, err := client.Do(context.Background(), addr, op, token, body)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func createChat(t *testing.T, addr, token, name string) {
	t.Helper()
	res := busCall(t, addr, token, "create", client.CreateRequest{Name: name})
	if res.Outcome != bus.OutcomeOK {
		t.Fatalf("create %s: %+v", name, res)
	}
}

func sendMsg(t *testing.T, addr, token, chat, from string, to []string, body, key string) {
	t.Helper()
	res := busCall(t, addr, token, "send", client.SendRequest{
		Chat: chat,
		From: from,
		To:   to,
		Body: body,
		TxID: key,
		Kind: "say",
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatalf("send %s: %+v", key, res)
	}
}

func attr(t *testing.T, body, marker string) string {
	t.Helper()
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("missing %s", marker)
	}
	rest := body[i+len(marker):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		t.Fatalf("unclosed %s", marker)
	}
	return html.UnescapeString(rest[:end])
}

func assertNoCookie(t *testing.T, h http.Header) {
	t.Helper()
	if len(h.Values("Set-Cookie")) != 0 {
		t.Fatalf("cookie %v", h.Values("Set-Cookie"))
	}
}

func assertOmits(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("%s contains %q", label, secret)
		}
	}
}

func headerText(h http.Header) string {
	var b strings.Builder
	for k, vals := range h {
		for _, v := range vals {
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
