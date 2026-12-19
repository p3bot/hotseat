// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"html/template"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/p3bot/hotseat/assets"
	"github.com/p3bot/hotseat/internal/client"
)

const (
	kindMessages = "messages"
	kindList     = "list"
	kindChat     = "chat"
	kindThread   = "thread"
)

type page struct {
	Kind        string
	Notice      string
	Open        []chatRow
	Closed      []chatRow
	Index       []indexEntry
	ListOutcome string
	ListReason  string
	Name        string
	Status      string
	StatusKnown bool
	Task        string
	Ticket      string
	Seat        string
	Directory   string
	SendAction  string
	History     bool
	NewestHref  string
	Group       *messageGroup
	Thread      *threadView
	From        string
	ToText      string
	MessageKind string
	AttrText    string
	Body        string
	TxID        string
	Send        *sendView
	SendOpen    bool
	HTTPStatus  int
}

// chatRow is one entry in the Open or Closed section.
type chatRow struct {
	Name   string
	Href   string
	Task   string
	Ticket string
	Seat   string
}

// messageItem is one rendered message with the chat it belongs to.
// Href is the chat link. It is empty for a name that has none.
// Target is the message re names, nil when there is no re or the page could not read it.
type messageItem struct {
	Chat    string
	Href    string
	Message client.Message
	Target  *client.Message
}

// Anchor is the element id of this message.
func (m messageItem) Anchor() string {
	return messageAnchor(m.Chat, m.Message.Seq)
}

// ReHref links the thread of the message re names. It is empty when there is no re or no chat link.
func (m messageItem) ReHref() string {
	if m.Message.Re == nil {
		return ""
	}
	return m.threadHref(*m.Message.Re)
}

// ReLabel is the foot's words for re: the target's sender, kind, and title, or its seq when the target is unread.
func (m messageItem) ReLabel() string {
	switch {
	case m.Message.Re == nil:
		return ""
	case m.Target == nil:
		return "re " + strconv.FormatInt(*m.Message.Re, 10)
	default:
		return "re " + messageWords(*m.Target)
	}
}

// threadHref links the thread of the message seq of this chat. It is empty when the chat has no link.
func (m messageItem) threadHref(seq int64) string {
	if m.Href == "" {
		return ""
	}
	return threadPath(m.Chat, seq)
}

// The kinds and the key the page reads. An aggregate's group lists findings, and a finding's thread shows those groups.
const (
	messageKindAggregate = "aggregate"
	messageKindFinding   = "finding"
	attrGroup            = "group"
)

// attributeView splits a message's attributes for its header, each in the
// order sent. Every attribute is in exactly one of Chips and Issues.
type attributeView struct {
	Chips  []client.Attribute
	Issues []issue
}

// issue is one group of an aggregate: the kept finding and the duplicates it drops.
type issue struct {
	Kept    seqLink
	Dropped []seqLink
}

// seqLink is a seq of the message's chat. Href is empty when the seq has no link.
type seqLink struct {
	Seq  int64
	Href string
}

// Attributes is the message's attributes as its header shows them.
// A group of an aggregate that is not a list of seqs stays a chip.
func (m messageItem) Attributes() attributeView {
	var v attributeView
	for _, a := range m.Message.Attributes {
		if m.Message.Kind == messageKindAggregate && a.Key == attrGroup {
			if seqs, ok := client.ParseSeqs(a.Value); ok {
				links := make([]seqLink, len(seqs))
				for i, seq := range seqs {
					links[i] = seqLink{Seq: seq, Href: m.threadHref(seq)}
				}
				v.Issues = append(v.Issues, issue{Kept: links[0], Dropped: links[1:]})
				continue
			}
		}
		v.Chips = append(v.Chips, a)
	}
	return v
}

// messageAnchor names a message by chat and seq. The seq follows the last '-', so no two pairs collide.
func messageAnchor(chat string, seq int64) string {
	return "msg-" + chat + "-" + strconv.FormatInt(seq, 10)
}

type indexEntry struct {
	Name   string
	Status string
	Task   string
	Ticket string
	Href   string
}

type messageGroup struct {
	Outcome  string
	Reason   string
	Messages []messageItem
	Full     bool
	NextPage string
}

type sendView struct {
	Outcome string
	Reason  string
}

// TabTitle is the browser tab label. Messages is the product name.
// The chat list and a transcript add a suffix so two tabs stay distinct.
func (p page) TabTitle() string {
	switch {
	case p.Name != "":
		return "Hotseat - " + p.Name
	case p.Kind == kindList:
		return "Hotseat - Chats"
	default:
		return "Hotseat"
	}
}

func (s Server) render(w http.ResponseWriter, p page) {
	setPageHeaders(w)
	code := http.StatusOK
	if p.HTTPStatus != 0 {
		code = p.HTTPStatus
	}
	w.WriteHeader(code)
	if err := pageTmpl.Execute(w, p); err != nil {
		s.logger().Error("write page", "err", err)
	}
}

func setPageHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The body holds the transcript and, after a failed send, the posted id.
	w.Header().Set("Cache-Control", "no-store")
	// Inline script fills an empty txid on Send. default-src none would block it.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// same-origin keeps a cross-site request from carrying the cursor in Referer.
	// no-referrer would send Origin: null for this page's own POST.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Frame-Options", "DENY")
}

// handleIcon serves the project icon. It calls no bus.
func (s Server) handleIcon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "max-age=3600")
	// The icon opened on its own is a document; its only need is its own style element.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.WriteString(w, assets.Icon()); err != nil {
		s.logger().Error("write icon", "err", err)
	}
}

var pageTmpl = template.Must(template.New("page").Funcs(template.FuncMap{
	"viewTime":    viewTime,
	"renderBody":  renderBody,
	"streamRetry": func() int { return streamRetry },
}).Parse(pageSource))

// viewTime renders a bus timestamp for reading.
// The zone is the machine running the page. An unparsed value is shown unchanged.
func viewTime(raw string) string {
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return raw
	}
	return parsed.In(time.Local).Format("2006-01-02 15:04:05.000")
}

// A browser drops one newline after a textarea tag, so each textarea starts with one to keep a posted leading newline.
const pageSource = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.TabTitle}}</title>
<link rel="icon" type="image/svg+xml" href="/favicon.svg">
<style>
:root {
  color-scheme: light;
  --bg: #f6f4ef;
  --fg: #1c1917;
  --muted: #57534e;
  --line: #d6d3d1;
  --card: #fffdf8;
  --ticket: #fff;
  --accent: #1d4ed8;
  --ok: #166534;
  --issues: #9f1239;
  --banner: #fff1f2;
  --arrived: color-mix(in srgb, var(--accent) 16%, #fff);
}
body { margin: 0; height: 100vh; overflow: hidden; font-family: ui-sans-serif, system-ui, sans-serif; line-height: 1.5; background: var(--bg); color: var(--fg); display: grid; grid-template-columns: 13rem minmax(0, 1fr) 20rem; grid-template-rows: auto minmax(0, 1fr); grid-template-areas: "bar bar bar" "nav main side"; }
a { color: var(--accent); text-decoration: none; }
a:hover { text-decoration: underline; }
.topbar { grid-area: bar; display: flex; align-items: center; gap: 1rem; padding: 0.55rem 1rem; border-bottom: 1px solid var(--line); background: var(--ticket); }
.brand { color: var(--fg); text-decoration: none; font-weight: 650; }
.brand:hover { text-decoration: none; }
.search { margin-left: auto; position: relative; width: min(24rem, 46vw); }
.sr { position: absolute; width: 1px; height: 1px; padding: 0; margin: -1px; overflow: hidden; clip: rect(0, 0, 0, 0); border: 0; }
label.sr { display: inline; margin: 0; }
input, textarea, button, #search { font: inherit; color: var(--fg); background: var(--ticket); }
input, textarea, #search { width: 100%; box-sizing: border-box; padding: 0.3rem 0.5rem; border: 1px solid var(--line); border-radius: 4px; background: var(--bg); }
#search-results { position: absolute; z-index: 2; top: calc(100% + 0.25rem); left: 0; right: 0; margin: 0; padding: 0.25rem 0; list-style: none; background: var(--ticket); border: 1px solid var(--line); border-radius: 4px; max-height: 18rem; overflow: auto; }
#search-results[hidden] { display: none; }
#search-results li { display: flex; justify-content: space-between; gap: 0.75rem; align-items: baseline; padding: 0 0.7rem; }
#search-results a { padding: 0.3rem 0; }
.status { font-size: 0.75rem; font-weight: 650; color: var(--muted); }
.status[data-status="open"] { color: var(--ok); }
.status[data-status="closed"] { color: var(--muted); }
nav { grid-area: nav; min-height: 0; overflow: auto; padding: 0.75rem; border-right: 1px solid var(--line); background: var(--ticket); }
nav a { display: block; margin: 0 0 0.4rem; padding: 0.5rem 0.7rem; border: 1px solid color-mix(in srgb, var(--accent) 30%, var(--line)); border-radius: 6px; background: color-mix(in srgb, var(--accent) 8%, #fff); color: var(--accent); font-weight: 650; text-decoration: none; }
nav a:hover { background: color-mix(in srgb, var(--accent) 16%, #fff); border-color: color-mix(in srgb, var(--accent) 50%, var(--line)); text-decoration: none; }
nav a[aria-current="page"] { background: var(--accent); border-color: var(--accent); color: #fff; }
nav a[aria-current="page"]:hover { background: color-mix(in srgb, var(--accent) 88%, #000); border-color: color-mix(in srgb, var(--accent) 88%, #000); }
main { grid-area: main; min-width: 0; min-height: 0; overflow: auto; padding: 1.25rem 1.5rem 1.5rem; }
body.chat-view main { display: flex; flex-direction: column; overflow: hidden; }
body.chat-view #transcript-section { flex: 1 1 auto; min-height: 0; overflow: auto; margin-right: -1.5rem; margin-bottom: -1.5rem; padding: 0 1.25rem 1.5rem 0; }
.chat-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem; flex: none; }
.chat-head h1 { margin: 0 0 2rem; }
body > aside { grid-area: side; min-width: 0; min-height: 0; overflow: auto; padding: 1.25rem 1rem 2rem; border-left: 1px solid var(--line); background: var(--ticket); }
.binding { display: grid; gap: 0.9rem; margin: 0; }
.binding div { display: grid; gap: 0.15rem; min-width: 0; }
.binding dt { color: var(--fg); font-weight: 650; font-size: 1.05rem; }
.binding dd { margin: 0; min-width: 0; overflow-wrap: anywhere; }
#chat-meta .status { font-size: 1rem; }
#send-pen { border: 1px solid var(--accent); background: var(--accent); color: #fff; border-radius: 4px; padding: 0.4rem; line-height: 0; }
#send-pen:hover { background: color-mix(in srgb, var(--accent) 88%, #000); border-color: color-mix(in srgb, var(--accent) 88%, #000); }
#send-pen svg { width: 1.15rem; height: 1.15rem; display: block; }
label { display: grid; gap: 0.25rem; margin: 0.75rem 0; }
button { padding: 0.3rem 0.7rem; border: 1px solid var(--line); border-radius: 4px; background: var(--bg); cursor: pointer; }
button:hover { border-color: var(--accent); }
#send-button { background: var(--accent); border-color: var(--accent); color: #fff; }
#send-button:hover { background: color-mix(in srgb, var(--accent) 88%, #000); border-color: color-mix(in srgb, var(--accent) 88%, #000); }
.dialog-actions { display: flex; justify-content: flex-end; gap: 0.5rem; }
dialog { border: 1px solid var(--line); border-radius: 8px; background: var(--bg); color: var(--fg); padding: 1rem 1.15rem 1.15rem; width: min(34rem, calc(100vw - 2rem)); }
dialog input, dialog textarea, dialog button { background: var(--ticket); }
dialog::backdrop { background: rgb(28 25 23 / 0.45); }
#transcript { list-style: none; margin: 0; padding: 0; }
#transcript .where, .thread .where { display: none; }
#thread-dialog { width: min(52rem, calc(100vw - 2rem)); max-height: calc(100vh - 2rem); }
#thread-dialog[open] { display: flex; flex-direction: column; overflow: hidden; }
#thread-body { flex: 1 1 auto; min-height: 0; overflow: auto; }
.thread-dialog-head { flex: none; display: flex; justify-content: space-between; align-items: center; gap: 1rem; margin: 0 0 0.75rem; }
.thread-dialog-head h2 { margin: 0; font-size: 1.15rem; }
#thread-close { padding: 0.3rem; line-height: 0; }
#thread-close svg { width: 1rem; height: 1rem; display: block; }
.thread-chat { margin: 0 0 1.25rem; color: var(--muted); }
.crumbs ol { list-style: none; display: flex; flex-wrap: wrap; gap: 0.2rem 0.5rem; margin: 0 0 1rem; padding: 0; font-size: 0.875rem; color: var(--muted); }
.crumbs li { min-width: 0; overflow-wrap: anywhere; }
.crumbs li + li::before { content: "\203A"; margin-right: 0.5rem; }
.crumbs [aria-current] { color: var(--fg); font-weight: 650; }
.groupings { margin: 0 0 1rem; padding-left: 1.1rem; font-size: 0.875rem; overflow-wrap: anywhere; }
.thread-messages { list-style: none; margin: 0; padding: 0; }
.thread-error { color: var(--issues); background: var(--banner); padding: 0.35rem 0.55rem; border-radius: 4px; }
.message { background: var(--ticket); border: 1px solid var(--line); border-radius: 6px; padding: 0.3rem 0.75rem; margin: 0 0 1.2rem; box-shadow: 0 1px 2px rgb(28 25 23 / 0.08), 0 4px 12px rgb(28 25 23 / 0.12); }
#more { height: 1px; }
#group-error, #list-error, #send-reason { color: var(--issues); }
#group-error:empty { display: none; }
#notice, #list-error, #send-reason { background: var(--banner); padding: 0.35rem 0.55rem; border-radius: 4px; }
.meta-end { display: flex; align-items: center; gap: 0.75rem; margin-left: auto; flex: none; }
.msg-actions { display: flex; align-items: center; gap: 0.35rem; flex: none; }
.msg-actions .markdown,
.msg-actions .copy { width: 1.7rem; height: 1.7rem; padding: 0; display: grid; place-items: center; line-height: 0; border-radius: 4px; flex: none; }
.msg-actions .markdown svg { width: 1.2rem; height: 0.61rem; display: block; }
.msg-actions .copy svg { width: 1rem; height: 1rem; display: block; }
.msg-actions .markdown[aria-pressed="true"] { background: var(--accent); border-color: var(--accent); color: #fff; }
.msg-actions .markdown[aria-pressed="true"]:hover { background: color-mix(in srgb, var(--accent) 88%, #000); border-color: color-mix(in srgb, var(--accent) 88%, #000); }
.msg-actions .copy .icon-check { display: none; }
.msg-actions .copy.copied .icon-copy { display: none; }
.msg-actions .copy.copied .icon-check { display: block; }
.body { margin: 1rem 0 0; overflow-wrap: anywhere; }
.rendered { overflow-x: auto; font-size: 1.125rem; }
.rendered > :first-child { margin-top: 0; }
.rendered > :last-child { margin-bottom: 0; }
.rendered p, .rendered ul, .rendered ol, .rendered pre, .rendered blockquote, .rendered h1, .rendered h2, .rendered h3, .rendered h4, .rendered h5, .rendered h6 { margin: 0.55rem 0; }
.rendered h1, .rendered h2, .rendered h3, .rendered h4, .rendered h5, .rendered h6 { font-size: 1.1em; line-height: 1.4; }
.rendered ul, .rendered ol { padding-left: 1.3rem; }
.rendered blockquote { margin-left: 0; padding-left: 0.75rem; border-left: 3px solid var(--line); }
.rendered pre, .rendered code { font-family: ui-monospace, monospace; }
.rendered pre { white-space: pre-wrap; overflow-wrap: anywhere; background: var(--bg); padding: 0.55rem 0.7rem; border-radius: 4px; }
.rendered :not(pre) > code { background: var(--bg); padding: 0.05rem 0.3rem; border-radius: 3px; }
.table-scroll { overflow-x: auto; max-width: 100%; }
.rendered table { border-collapse: collapse; }
.rendered th, .rendered td { border: 1px solid var(--line); padding: 0.15rem 0.45rem; vertical-align: top; text-align: left; }
pre.body.source { white-space: pre-wrap; overflow-wrap: anywhere; margin: 1rem 0 0; font-family: ui-monospace, monospace; }
.hint, .meta { font-size: 0.875rem; color: var(--muted); }
.meta { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: flex-start; gap: 0.25rem 1rem; margin: 0; }
.meta .who { flex: 1 1 auto; min-width: 0; overflow-wrap: anywhere; }
.meta .from { display: inline-block; min-width: 12ch; max-width: 100%; margin-right: 0.75rem; color: var(--fg); overflow-wrap: anywhere; vertical-align: baseline; }
.meta .to { overflow-wrap: anywhere; color: var(--fg); }
.meta .when { white-space: nowrap; font-variant-numeric: tabular-nums; }
.attrs, .issues ul { list-style: none; display: flex; flex-wrap: wrap; margin: 0; padding: 0; }
.attrs { gap: 0.3rem 0.4rem; margin-top: 0.35rem; font-size: 0.75rem; line-height: 1.4; }
.attr { min-width: 0; padding: 0.05rem 0.45rem; border: 1px solid var(--line); border-radius: 4px; background: var(--bg); overflow-wrap: anywhere; }
.attr-key { color: var(--muted); }
.attr-value { font-weight: 650; white-space: pre-wrap; }
.issues { display: flex; align-items: baseline; gap: 1rem; margin-top: 0.35rem; font-size: 0.875rem; line-height: 1.4; font-variant-numeric: tabular-nums; }
.issues ul { gap: 0.15rem 1rem; min-width: 0; }
.issues li { min-width: 0; overflow-wrap: anywhere; }
.issues-label, .issues .dropped { color: var(--muted); }
.foot { display: flex; justify-content: space-between; align-items: center; gap: 1rem; margin: 1rem 0 0.15rem; font-size: 0.875rem; color: var(--muted); }
.foot .seq-n { color: var(--fg); font-variant-numeric: tabular-nums; }
.foot-start { display: flex; align-items: baseline; gap: 0.6rem; }
.foot .re { font-variant-numeric: tabular-nums; }
#newest { margin: 0 0 0.75rem; }
.kind { display: inline-block; padding: 0.05rem 0.55rem; border: 1px solid var(--line); border-radius: 999px; background: var(--bg); color: var(--muted); font-size: 0.75rem; font-weight: 650; line-height: 1.4; text-transform: capitalize; }
.kind[data-kind="error"] { color: var(--issues); background: var(--banner); border-color: color-mix(in srgb, var(--issues) 35%, var(--line)); }
.kind[data-kind="instruction"], .kind[data-kind="instructions"] { color: var(--accent); background: color-mix(in srgb, var(--accent) 8%, #fff); border-color: color-mix(in srgb, var(--accent) 35%, var(--line)); }
.where { margin: 0 0 0.35rem; font-weight: 650; }
#messages { list-style: none; margin: 0; padding: 0; }
.chat-group { margin: 0 0 2rem; }
.chat-group h2 { display: flex; align-items: center; gap: 0.5rem; margin: 0 0 0.75rem; font-size: 1.15rem; }
.chat-group .count { padding: 0.05rem 0.55rem; border: 1px solid var(--line); border-radius: 999px; background: var(--ticket); color: var(--muted); font-size: 0.75rem; font-weight: 650; line-height: 1.4; font-variant-numeric: tabular-nums; }
#open-section .count { color: var(--ok); border-color: color-mix(in srgb, var(--ok) 35%, var(--line)); }
.chat-list { list-style: none; margin: 0; padding: 0; display: grid; gap: 0.6rem; }
.chat { position: relative; padding: 0.6rem 0.85rem; border: 1px solid var(--line); border-radius: 6px; background: var(--ticket); box-shadow: 0 1px 2px rgb(28 25 23 / 0.08), 0 4px 12px rgb(28 25 23 / 0.12); }
.chat:has(a):hover { border-color: color-mix(in srgb, var(--accent) 50%, var(--line)); }
.chat-name { margin: 0; font-weight: 650; overflow-wrap: anywhere; }
.chat-name a::after { content: ""; position: absolute; inset: 0; border-radius: 6px; }
.chat-name a:hover { text-decoration: none; }
.chat-binding { position: relative; z-index: 1; display: flex; flex-wrap: wrap; gap: 0.15rem 1.25rem; margin: 0.25rem 0 0; font-size: 0.875rem; color: var(--muted); }
.chat-binding div { display: flex; gap: 0.35rem; min-width: 0; }
.chat-binding dd { margin: 0; color: var(--fg); overflow-wrap: anywhere; }
#closed-section .chat { background: transparent; box-shadow: none; }
#closed-section .chat-name a { color: color-mix(in srgb, var(--accent) 70%, var(--muted)); }
.chat-empty { margin: 0; color: var(--muted); }
.arrived { animation: arrived 2.4s ease-out; }
@keyframes arrived { from { background-color: var(--arrived); } }
@keyframes arrived-still { from, to { background-color: var(--arrived); } }
@media (prefers-reduced-motion: reduce) {
  .arrived { animation-name: arrived-still; animation-timing-function: linear; }
}
@media (max-width: 960px) {
  body { height: auto; min-height: 100vh; overflow: visible; grid-template-columns: 1fr; grid-template-rows: auto; grid-template-areas: "bar" "nav" "side" "main"; }
  main, body.chat-view main, body.chat-view #transcript-section { display: block; overflow: visible; }
  body.chat-view #transcript-section { margin: 0; padding: 0; }
  nav { border-right: 0; border-bottom: 1px solid var(--line); }
  body > aside { border-left: 0; border-bottom: 1px solid var(--line); }
  body > aside:empty { display: none; }
  .search { width: min(16rem, 50vw); }
}
</style>
</head>
<body{{if eq .Kind "chat"}} class="chat-view"{{end}}>
<header class="topbar">
<a class="brand" href="/">Hotseat</a>
<div class="search">
<label class="sr" for="search">Search</label>
<input id="search" type="search" placeholder="Search chats" autocomplete="off">
<ul id="search-results" hidden></ul>
</div>
</header>
<nav>
<a href="/" id="nav-messages"{{if eq .Kind "messages"}} aria-current="page"{{end}}>Messages</a>
<a href="/chats" id="nav-chats"{{if eq .Kind "list"}} aria-current="page"{{end}}>Chats</a>
</nav>
<main id="main">
{{if .Notice}}<p id="notice">{{.Notice}}</p>{{end}}
{{if eq .Kind "messages"}}
<h1>Messages</h1>
{{if .ListOutcome}}<p id="list-error">{{.ListOutcome}}{{if .ListReason}} {{.ListReason}}{{end}}</p>
{{else if .Group}}{{if ne .Group.Outcome "ok"}}<p id="read-outcome">{{.Group.Outcome}}</p>{{if .Group.Reason}}<p id="read-reason">{{.Group.Reason}}</p>{{end}}
{{else}}{{if eq (len .Group.Messages) 0}}<p id="empty">No messages.</p>
{{else}}<ol id="messages">
{{range .Group.Messages}}{{template "messageItem" .}}{{end}}</ol>
{{end}}{{template "olderMarker" .Group}}{{end}}{{end}}
<p id="group-error"></p>
{{else if eq .Kind "list"}}
<h1>Chats</h1>
{{if .ListOutcome}}<p id="list-error">{{.ListOutcome}}{{if .ListReason}} {{.ListReason}}{{end}}</p>
{{else if not .Notice}}{{template "chatSections" .}}{{end}}
{{else if eq .Kind "chat"}}
<header class="chat-head">
<h1>{{.Name}}</h1>
<button type="button" id="send-pen" aria-label="Send" title="Send">
<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 20h9"/><path d="M16.5 3.5a2.1 2.1 0 0 1 3 3L8 18l-4 1 1-4Z"/></svg>
</button>
</header>
<section id="transcript-section"{{if .History}} data-history{{end}}>
{{if .History}}<p id="newest"><a href="{{.NewestHref}}">Newest messages</a></p>
{{end}}{{if .Group}}{{if ne .Group.Outcome "ok"}}<p id="read-outcome">{{.Group.Outcome}}</p>
{{if .Group.Reason}}<p id="read-reason">{{.Group.Reason}}</p>{{end}}
{{end}}{{if and .Group (eq .Group.Outcome "ok")}}{{if eq (len .Group.Messages) 0}}<p id="transcript-empty">No messages.</p>
{{else}}<ol id="transcript">
{{range .Group.Messages}}{{template "messageItem" .}}{{end}}</ol>
{{end}}{{template "olderMarker" .Group}}{{end}}{{end}}
<p id="group-error"></p>
</section>
<form id="send-form" method="post" action="{{.SendAction}}">
<dialog id="send-dialog"{{if .SendOpen}} data-send-open{{end}}>
<h2>Send</h2>
{{if .Send}}<section id="send-result">
<p id="send-outcome">{{.Send.Outcome}}</p>
{{if .Send.Reason}}<p id="send-reason">{{.Send.Reason}}</p>{{end}}
</section>{{end}}
<label for="from">From <input id="from" name="from" value="{{.From}}" autocomplete="off"></label>
<label for="to">To <textarea id="to" name="to" rows="3">
{{.ToText}}</textarea></label>
<p class="hint">One name per line. Empty sends no addressee. Order is kept.</p>
<label for="kind">Kind <input id="kind" name="kind" value="{{.MessageKind}}" autocomplete="off"></label>
<label for="attributes">Attributes <textarea id="attributes" name="attributes" rows="2">
{{.AttrText}}</textarea></label>
<p class="hint">Optional. One key=value per line. Order is kept.</p>
<label for="body">Body <textarea id="body" name="body" rows="6">
{{.Body}}</textarea></label>
<label for="txid">Transaction id <input id="txid" name="txid" value="{{.TxID}}" autocomplete="off"></label>
<div class="dialog-actions">
<button type="button" id="send-cancel">Cancel</button>
<button type="submit" id="send-button">Send</button>
</div>
<p class="hint">An empty id is filled here when you send. The server does not invent one. A stored send clears this field.</p>
</dialog>
</form>
{{else if eq .Kind "thread"}}
<h1>Thread</h1>
{{template "thread" .Thread}}
{{end}}
<dialog id="thread-dialog" aria-labelledby="thread-dialog-title">
<div class="thread-dialog-head"><h2 id="thread-dialog-title">Thread</h2><button type="button" id="thread-close" aria-label="Close thread" title="Close thread"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M18 6 6 18M6 6l12 12"/></svg></button></div>
<div id="thread-body"></div>
</dialog>
</main>
{{if eq .Kind "chat"}}{{template "chatMeta" .}}{{else}}<aside id="side" aria-hidden="true"></aside>{{end}}
{{template "chatIndex" .}}
<script>
(function () {
  var mainEl = document.getElementById("main");
  var box = document.getElementById("search");
  var results = document.getElementById("search-results");
  function trim(s) { return s.replace(/^\s+/, "").replace(/\s+$/, ""); }
  function indexItems() {
    var index = document.getElementById("chat-index");
    var items = [];
    if (!index) return items;
    var rows = index.children;
    for (var n = 0; n < rows.length; n++) {
      items.push({
        name: rows[n].getAttribute("data-name") || "",
        status: rows[n].getAttribute("data-status") || "",
        task: rows[n].getAttribute("data-task") || "",
        ticket: rows[n].getAttribute("data-ticket") || "",
        href: rows[n].getAttribute("data-href") || ""
      });
    }
    return items;
  }
  function hit(item, q) {
    return item.name.toLowerCase().indexOf(q) >= 0 || item.task.toLowerCase().indexOf(q) >= 0 || item.ticket.toLowerCase().indexOf(q) >= 0;
  }
  function renderSearch() {
    var q = trim(box.value).toLowerCase();
    while (results.firstChild) results.removeChild(results.firstChild);
    if (q === "") { results.hidden = true; return; }
    var items = indexItems();
    var shown = 0;
    for (var i = 0; i < items.length; i++) {
      if (!hit(items[i], q)) continue;
      var li = document.createElement("li");
      var link = document.createElement(items[i].href ? "a" : "span");
      if (items[i].href) link.href = items[i].href;
      link.textContent = items[i].name;
      var st = document.createElement("span");
      st.className = "status";
      st.setAttribute("data-status", items[i].status);
      st.textContent = items[i].status;
      li.appendChild(link);
      li.appendChild(st);
      results.appendChild(li);
      shown++;
    }
    if (shown === 0) {
      var empty = document.createElement("li");
      empty.id = "search-empty";
      empty.textContent = "No matches.";
      results.appendChild(empty);
    }
    results.hidden = false;
  }
  if (box && results) {
    box.addEventListener("input", renderSearch);
    box.addEventListener("keydown", function (event) {
      if (event.key !== "Enter") return;
      var link = results.querySelector("a");
      if (!link) return;
      event.preventDefault();
      window.location = link.href;
    });
  }
  var form = document.getElementById("send-form");
  var send = document.getElementById("send-button");
  if (form && send) {
    form.addEventListener("submit", function (event) {
      if (event.submitter !== send) return;
      var field = document.getElementById("txid");
      if (!field || field.value !== "") return;
      var bytes = new Uint8Array(5);
      crypto.getRandomValues(bytes);
      var hex = "";
      for (var i = 0; i < bytes.length; i++) {
        var h = bytes[i].toString(16);
        if (h.length < 2) h = "0" + h;
        hex += h;
      }
      field.value = hex;
    });
  }
  var pen = document.getElementById("send-pen");
  var dialog = document.getElementById("send-dialog");
  function openSend() {
    if (!dialog || typeof dialog.showModal !== "function" || dialog.open) return;
    dialog.showModal();
  }
  if (dialog && dialog.hasAttribute("data-send-open")) openSend();
  if (pen) pen.addEventListener("click", openSend);
  var cancel = document.getElementById("send-cancel");
  if (cancel && dialog && typeof dialog.close === "function") {
    cancel.addEventListener("click", function () { dialog.close(); });
  }
  if (mainEl) mainEl.addEventListener("click", onMessageClick);
  function hasClass(node, name) {
    return node && node.classList && node.classList.contains(name);
  }
  function ancestor(node, name) {
    while (node && node !== mainEl) {
      if (hasClass(node, name)) return node;
      node = node.parentNode;
    }
    return null;
  }
  function part(msg, tag, name) {
    if (!msg || !msg.getElementsByTagName) return null;
    var nodes = msg.getElementsByTagName(tag);
    for (var i = 0; i < nodes.length; i++) if (hasClass(nodes[i], name)) return nodes[i];
    return null;
  }
  function setHidden(el, on) {
    if (!el) return;
    el.hidden = on;
    if (on) el.setAttribute("hidden", "");
    else el.removeAttribute("hidden");
  }
  function toggleMarkdown(btn) {
    var msg = ancestor(btn, "message");
    var on = btn.getAttribute("aria-pressed") === "true";
    btn.setAttribute("aria-pressed", on ? "false" : "true");
    setHidden(part(msg, "div", "rendered"), !on);
    setHidden(part(msg, "pre", "source"), on);
  }
  function copyMarkdown(btn) {
    var pre = part(ancestor(btn, "message"), "pre", "source");
    var text = pre ? pre.textContent : "";
    function copyName(text) {
      btn.setAttribute("aria-label", text);
      btn.setAttribute("title", text);
    }
    var fail = function () {
      btn.classList.remove("copied");
      copyName("Copy failed");
    };
    var clip = typeof navigator === "undefined" ? null : navigator.clipboard;
    if (!clip || !clip.writeText) { fail(); return; }
    var pending;
    try { pending = clip.writeText(text); } catch (err) { fail(); return; }
    if (!pending || !pending.then) { fail(); return; }
    pending.then(function () {
      btn.classList.add("copied");
      copyName("Copied");
      if (btn._copyTimer) clearTimeout(btn._copyTimer);
      btn._copyTimer = setTimeout(function () {
        btn.classList.remove("copied");
        copyName("Copy markdown");
      }, 1500);
    }, fail);
  }
  function onMessageClick(event) {
    var link = ancestor(event.target, "thread-link");
    if (link && plainClick(event) && threadDialog) {
      event.preventDefault();
      showThread(link.getAttribute("href"), link);
      return;
    }
    var copy = ancestor(event.target, "copy");
    if (copy) { copyMarkdown(copy); return; }
    var markdown = ancestor(event.target, "markdown");
    if (markdown) toggleMarkdown(markdown);
  }

  // A modified click keeps the browser's own handling, such as a new tab.
  function plainClick(event) {
    return !event.button && !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey;
  }
  var threadDialog = document.getElementById("thread-dialog");
  var threadBody = document.getElementById("thread-body");
  var threadClose = document.getElementById("thread-close");
  var threadFailed = "the thread did not load";
  var threadOpener = null;
  // Each load has a number, so a slow answer cannot replace the thread a later step asked for.
  var threadLoad = 0;
  if (threadDialog && typeof threadDialog.showModal !== "function") threadDialog = null;
  function threadLine(className, text) {
    while (threadBody.firstChild) threadBody.removeChild(threadBody.firstChild);
    var line = document.createElement("p");
    line.className = className;
    line.textContent = text;
    threadBody.appendChild(line);
  }
  function fillThread(section) {
    while (threadBody.firstChild) threadBody.removeChild(threadBody.firstChild);
    var parts = section.children;
    for (var i = 0; i < parts.length; i++) threadBody.appendChild(document.importNode(parts[i], true));
    // The transcript under the dialog holds the same messages, and an id names one element.
    var items = threadBody.querySelectorAll("li.message");
    for (var j = 0; j < items.length; j++) items[j].removeAttribute("id");
    threadBody.scrollTop = 0;
  }
  // The dialog is a snapshot: one fetch per step, and the stream does not touch it.
  function showThread(url, link) {
    var n = ++threadLoad;
    if (!threadDialog.open) {
      threadOpener = link;
      threadDialog.showModal();
    }
    threadLine("hint", "Loading thread.");
    function current() { return n === threadLoad && threadDialog.open; }
    fetch(url).then(function (res) {
      return res.text().then(function (text) { return { ok: res.ok, text: text }; });
    }).then(function (got) {
      if (!current()) return;
      var section = got.ok ? parseHTML(got.text).getElementById("thread") : null;
      if (section) { fillThread(section); return; }
      threadLine("thread-error", got.ok ? threadFailed : trim(got.text) || threadFailed);
    }).catch(function () {
      if (current()) threadLine("thread-error", threadFailed);
    });
  }
  if (threadDialog) {
    if (threadClose) threadClose.addEventListener("click", function () { threadDialog.close(); });
    // Escape closes a modal dialog natively, and every close returns focus here.
    threadDialog.addEventListener("close", function () {
      threadLoad++;
      var opener = threadOpener;
      threadOpener = null;
      if (opener && typeof opener.focus === "function") opener.focus();
    });
  }

  var view = pageView(location.pathname);
  if (!view) return;
  // The server marks a transcript served with before. Its stream follows the list and the side panel only.
  var historySection = view.history ? document.getElementById(view.region) : null;
  var historyView = !!(historySection && historySection.hasAttribute("data-history"));
  function pageView(path) {
    if (path === "/") return { list: "messages", empty: "empty", region: "main", url: "/", stream: "/events?", after: "position", order: "data-position", loadNotice: true };
    if (path === "/chats") return { sections: true, stream: "/events?view=list", loadNotice: true };
    var m = /^\/chats\/([^\/]+)(\/messages)?$/.exec(path);
    if (!m) return null;
    var name;
    try { name = decodeURIComponent(m[1]); } catch (err) { return null; }
    return {
      meta: true,
      list: "transcript",
      empty: "transcript-empty",
      region: "transcript-section",
      url: "/chats/" + m[1],
      stream: "/events?chat=" + encodeURIComponent(name) + "&",
      after: "after",
      order: "data-seq",
      history: "/events?chat=" + encodeURIComponent(name) + "&view=history",
      // After a failed Send the notice explains the send, which a reload does not undo.
      loadNotice: !m[2]
    };
  }
  var olderFailed = "older messages did not load";
  var newestFailed = "messages did not load";
  function parseHTML(html) {
    return new DOMParser().parseFromString(html, "text/html");
  }
  function fetchPage(url) {
    return fetch(url).then(function (res) {
      return res.text().then(function (html) { return { ok: res.ok, doc: parseHTML(html) }; });
    });
  }
  function clearLoadNotice() {
    var notice = document.getElementById("notice");
    if (view.loadNotice && notice) notice.parentNode.removeChild(notice);
  }
  function showGroupError(text) {
    var el = document.getElementById("group-error");
    if (el) el.textContent = text;
  }
  function groupOk(doc) {
    var outcome = doc.getElementById("read-outcome");
    if (outcome && outcome.textContent !== "ok") return false;
    return !!(doc.getElementById(view.list) || doc.getElementById(view.empty));
  }
  function groupFailure(doc, fallback) {
    var notice = doc.getElementById("notice");
    if (notice && notice.textContent) return notice.textContent;
    var outcome = doc.getElementById("read-outcome");
    if (outcome && outcome.textContent && outcome.textContent !== "ok") {
      var reason = doc.getElementById("read-reason");
      if (reason && reason.textContent) return outcome.textContent + " " + reason.textContent;
      return outcome.textContent;
    }
    return fallback;
  }

  var older = null;
  var observed = null;
  // The marker whose group is loading, so a load for a replaced marker cannot block the new one.
  var loading = null;
  function observeMore() {
    var more = document.getElementById("more");
    if (!more || !more.getAttribute("data-next") || more === observed) return;
    if (!older) {
      older = new IntersectionObserver(function (entries) {
        for (var i = 0; i < entries.length; i++) if (entries[i].isIntersecting) loadOlder();
      });
    }
    if (observed) older.unobserve(observed);
    observed = more;
    older.observe(more);
  }
  function inView(el) {
    var r = el.getBoundingClientRect();
    return r.top < window.innerHeight && r.bottom > 0;
  }
  function appendOlder(list, more, doc) {
    var nextList = doc.getElementById(view.list);
    if (nextList) {
      var items = nextList.querySelectorAll("li.message");
      for (var i = 0; i < items.length; i++) list.appendChild(document.importNode(items[i], true));
    }
    var nextMore = doc.getElementById("more");
    if (nextMore && nextMore.getAttribute("data-next")) more.setAttribute("data-next", nextMore.getAttribute("data-next"));
    else more.removeAttribute("data-next");
  }
  function loadOlder() {
    var more = document.getElementById("more");
    var list = document.getElementById(view.list);
    var url = more && more.getAttribute("data-next");
    if (!url || !list || loading === more) return;
    loading = more;
    // A reset reload may have replaced the region, and this result belongs to the old one.
    function current() {
      if (loading === more) loading = null;
      return document.getElementById("more") === more;
    }
    fetchPage(url).then(function (got) {
      if (!current()) return;
      if (!got.ok || !groupOk(got.doc)) { showGroupError(groupFailure(got.doc, olderFailed)); return; }
      showGroupError("");
      appendOlder(list, more, got.doc);
      if (more.getAttribute("data-next") && inView(more)) loadOlder();
    }).catch(function () {
      if (current()) showGroupError(olderFailed);
    });
  }
  if (view.list) observeMore();

  var anchoring = CSS.supports("overflow-anchor", "auto");
  function scrollerOf(el) {
    for (var node = el.parentNode; node && node.nodeType === 1; node = node.parentNode) {
      var y = getComputedStyle(node).overflowY;
      if (y === "auto" || y === "scroll" || y === "overlay") return node;
    }
    return document.scrollingElement || document.documentElement;
  }
  function markArrived(el) {
    el.classList.add("arrived");
    el.addEventListener("animationend", function done(event) {
      if (event.target !== el) return;
      el.classList.remove("arrived");
      el.removeEventListener("animationend", done);
    });
  }
  // The number the stream resumes after: a position on Messages, a seq on a transcript.
  function markOf(el) {
    var n = Number(el.getAttribute(view.order));
    return n > 0 ? n : 0;
  }
  function pageMark() {
    var list = document.getElementById(view.list);
    var top = 0;
    if (!list) return top;
    var items = list.children;
    for (var i = 0; i < items.length; i++) if (markOf(items[i]) > top) top = markOf(items[i]);
    return top;
  }
  function listed(list, item) {
    var chat = item.getAttribute("data-chat"), seq = item.getAttribute("data-seq");
    var items = list.children;
    for (var i = 0; i < items.length; i++) {
      if (items[i].getAttribute("data-chat") === chat && items[i].getAttribute("data-seq") === seq) return true;
    }
    return false;
  }
  function insertMessage(list, empty, item) {
    var scroller = scrollerOf(list || empty);
    var top = scroller.scrollTop;
    var height = scroller.scrollHeight;
    if (!list) {
      list = document.createElement("ol");
      list.id = view.list;
      empty.parentNode.replaceChild(list, empty);
    }
    list.insertBefore(item, list.firstChild);
    markArrived(item);
    if (!anchoring && top > 0) scroller.scrollTop = top + scroller.scrollHeight - height;
  }

  var source = null;
  var mark = view.list ? pageMark() : 0;
  var reloading = false;
  var reloadDue = false;
  function openStream() {
    if (source || reloading || document.visibilityState === "hidden") return;
    if (historyView) source = new EventSource(view.history);
    else source = new EventSource(view.list ? view.stream + view.after + "=" + mark : view.stream);
    source.addEventListener("chats", applyChats);
    if (view.meta) source.addEventListener("meta", applyMeta);
    if (view.list && !historyView) {
      source.addEventListener("message", applyMessage);
      source.addEventListener("reset", reset);
    }
  }
  function closeStream() {
    if (!source) return;
    source.close();
    source = null;
  }
  // A group that failed at load has neither its list nor its placeholder.
  function groupMissing() {
    return !document.getElementById(view.list) && !document.getElementById(view.empty);
  }
  function applyMessage(event) {
    var item = parseHTML(event.data).querySelector("li.message");
    if (!item) return;
    var n = markOf(item);
    if (n > mark) mark = n;
    if (groupMissing()) { reset(); return; }
    var list = document.getElementById(view.list);
    var empty = document.getElementById(view.empty);
    if (list && listed(list, item)) return;
    insertMessage(list, empty, document.importNode(item, true));
  }
  function replaceFrom(doc, id) {
    var old = document.getElementById(id);
    var fresh = doc.getElementById(id);
    if (!old || !fresh) return null;
    fresh = document.importNode(fresh, true);
    old.parentNode.replaceChild(fresh, old);
    return fresh;
  }
  function rowNames(section) {
    var names = [];
    var rows = section ? section.querySelectorAll("li.chat") : [];
    for (var i = 0; i < rows.length; i++) {
      var label = rows[i].querySelector(".chat-name");
      names.push(label ? label.textContent : "");
    }
    return names;
  }
  function applySection(doc, id) {
    var before = rowNames(document.getElementById(id));
    var section = replaceFrom(doc, id);
    if (!section) return;
    var rows = section.querySelectorAll("li.chat");
    var names = rowNames(section);
    for (var i = 0; i < rows.length; i++) {
      if (passedOthers(before, names, i)) markArrived(rows[i]);
    }
  }
  // A row arrived when it is new or now sits above a row that was above it,
  // so a row that only rose because others left is not marked.
  function passedOthers(before, names, i) {
    var was = before.indexOf(names[i]);
    if (was < 0) return true;
    for (var j = i + 1; j < names.length; j++) {
      var other = before.indexOf(names[j]);
      if (other >= 0 && other < was) return true;
    }
    return false;
  }
  function applySections(doc) {
    var ids = ["open-section", "closed-section"];
    if (document.getElementById(ids[0])) {
      for (var i = 0; i < ids.length; i++) applySection(doc, ids[i]);
      return;
    }
    // A list that failed at load has no sections, only its failure text.
    var failure = document.getElementById("list-error");
    var at = failure && failure.parentNode === mainEl ? failure : null;
    for (var j = 0; j < ids.length; j++) {
      var fresh = doc.getElementById(ids[j]);
      if (fresh) mainEl.insertBefore(document.importNode(fresh, true), at);
    }
    if (at) mainEl.removeChild(at);
    clearLoadNotice();
  }
  function applyChats(event) {
    var doc = parseHTML(event.data);
    replaceFrom(doc, "chat-index");
    if (view.sections && mainEl) applySections(doc);
    if (box && results && trim(box.value) !== "") renderSearch();
    // The event follows a watch and a list that worked, so a quiet view can recover too.
    if (view.list && !historyView && groupMissing()) reset();
  }
  function applyMeta(event) {
    replaceFrom(parseHTML(event.data), "chat-meta");
  }
  var regionIds = {};
  var regionList = [view.list, view.empty, "group-error", "more", "list-error", "read-outcome", "read-reason"];
  for (var r = 0; r < regionList.length; r++) regionIds[regionList[r]] = true;
  function region(container) {
    var out = [];
    var nodes = container ? container.children : [];
    for (var i = 0; i < nodes.length; i++) if (regionIds[nodes[i].id]) out.push(nodes[i]);
    return out;
  }
  function replaceRegion(doc) {
    var container = document.getElementById(view.region);
    var old = region(container);
    var fresh = region(doc.getElementById(view.region));
    var at = old.length ? old[0] : null;
    for (var i = 0; i < fresh.length; i++) container.insertBefore(document.importNode(fresh[i], true), at);
    for (var j = 0; j < old.length; j++) container.removeChild(old[j]);
  }
  // A failed reload backs off from the stream's own reconnect delay, as the browser would.
  var retryFirst = {{streamRetry}};
  var retryMax = 30000;
  var retryDelay = 0;
  var retryTimer = null;
  function cancelRetry() {
    if (retryTimer === null) return;
    clearTimeout(retryTimer);
    retryTimer = null;
  }
  function scheduleRetry() {
    cancelRetry();
    if (document.visibilityState === "hidden") return;
    retryDelay = retryDelay ? Math.min(retryDelay * 2, retryMax) : retryFirst;
    retryTimer = setTimeout(function () { retryTimer = null; reload(); }, retryDelay);
  }
  function reloadFailed(text) {
    reloading = false;
    reloadDue = true;
    showGroupError(text);
    scheduleRetry();
  }
  // The stream stays closed until the replace, so a live insert cannot be lost under it.
  function reload() {
    if (reloading) return;
    cancelRetry();
    reloading = true;
    reloadDue = false;
    // The view URL has no older-group bound, so an older group cannot reload itself and reset again.
    fetchPage(view.url).then(function (got) {
      if (!got.ok || !groupOk(got.doc)) { reloadFailed(groupFailure(got.doc, newestFailed)); return; }
      replaceRegion(got.doc);
      clearLoadNotice();
      reloading = false;
      retryDelay = 0;
      mark = pageMark();
      if (/[?&]before(_position)?=/.test(location.search)) history.replaceState(history.state, "", view.url);
      observeMore();
      openStream();
    }).catch(function () {
      reloadFailed(newestFailed);
    });
  }
  // Closing first keeps the browser from reconnecting with the stale Last-Event-ID.
  function reset() {
    closeStream();
    reload();
  }
  document.addEventListener("visibilitychange", function () {
    if (document.visibilityState === "hidden") { closeStream(); cancelRetry(); }
    else if (reloadDue) reload();
    else openStream();
  });
  openStream();
})();
</script>
</body>
</html>
{{define "chatSections"}}<section class="chat-group" id="open-section">
<h2>Open <span class="count">{{len .Open}}</span></h2>
{{if .Open}}<ul class="chat-list" id="open-chats">{{template "chatRows" .Open}}</ul>{{else}}<p class="chat-empty" id="open-empty">No open chats.</p>{{end}}
</section>
<section class="chat-group" id="closed-section">
<h2>Closed <span class="count">{{len .Closed}}</span></h2>
{{if .Closed}}<ul class="chat-list" id="closed-chats">{{template "chatRows" .Closed}}</ul>{{else}}<p class="chat-empty" id="closed-empty">No closed chats.</p>{{end}}
</section>{{end}}{{define "chatIndex"}}<ul id="chat-index" hidden>
{{range .Index}}<li data-name="{{.Name}}" data-status="{{.Status}}" data-task="{{.Task}}" data-ticket="{{.Ticket}}" data-href="{{.Href}}"></li>
{{end}}</ul>{{end}}{{define "chatMeta"}}<aside id="chat-meta">
<dl class="binding">
{{if .StatusKnown}}<div><dt>Status</dt><dd id="chat-status"><span class="status" data-status="{{.Status}}">{{.Status}}</span></dd></div>
{{else if .ListOutcome}}<div><dt>Status</dt><dd id="chat-status"><p id="list-error">{{.ListOutcome}}{{if .ListReason}} {{.ListReason}}{{end}}</p></dd></div>
{{else}}<div><dt>Status</dt><dd id="chat-status">Not listed.</dd></div>{{end}}
{{if .Task}}<div><dt>Task</dt><dd id="task">{{.Task}}</dd></div>{{end}}
{{if .Ticket}}<div><dt>Ticket</dt><dd id="ticket">{{.Ticket}}</dd></div>{{end}}
{{if .Seat}}<div><dt>Seat</dt><dd id="seat">{{.Seat}}</dd></div>{{end}}
{{if .Directory}}<div><dt>Directory</dt><dd id="directory">{{.Directory}}</dd></div>{{end}}
</dl>
</aside>{{end}}{{define "chatRows"}}{{range .}}<li class="chat"><p class="chat-name">{{if .Href}}<a href="{{.Href}}">{{.Name}}</a>{{else}}<span class="name">{{.Name}}</span>{{end}}</p>{{if or .Task .Ticket .Seat}}<dl class="chat-binding">{{if .Task}}<div><dt>Task</dt><dd>{{.Task}}</dd></div>{{end}}{{if .Ticket}}<div><dt>Ticket</dt><dd>{{.Ticket}}</dd></div>{{end}}{{if .Seat}}<div><dt>Seat</dt><dd>{{.Seat}}</dd></div>{{end}}</dl>{{end}}</li>
{{end}}{{end}}
{{define "messageItem"}}<li class="message" id="{{.Anchor}}" data-seq="{{.Message.Seq}}"{{with .Message.Position}} data-position="{{.}}"{{end}} data-chat="{{.Chat}}"><p class="where">{{if .Href}}<a href="{{.Href}}">{{.Chat}}</a>{{else}}{{.Chat}}{{end}}</p>
{{template "messageMeta" .Message}}{{template "messageAttributes" .Attributes}}
{{template "messageBody" .Message}}
{{template "messageFoot" .}}
</li>{{end}}
{{define "olderMarker"}}{{if .Full}}<div id="more" data-next="{{.NextPage}}"></div>
{{end}}{{end}}
{{define "messageMeta"}}<p class="meta"><span class="who">From: <span class="from">{{.From}}</span>{{if .To}} To: <span class="to">{{range $i, $name := .To}}{{if $i}}, {{end}}<span class="addressee">{{$name}}</span>{{end}}</span>{{end}}</span><span class="meta-end"><time class="when" datetime="{{.Time}}">{{viewTime .Time}}</time><span class="msg-actions"><button type="button" class="markdown" aria-pressed="false" aria-label="Markdown" title="Markdown"><svg viewBox="25 22 165 84" aria-hidden="true"><path fill="currentColor" d="M30 98V30h20l20 25 20-25h20v68H90V59L70 84 50 59v39zm125 0-30-33h20V30h20v35h20z"/></svg></button><button type="button" class="copy" aria-label="Copy markdown" title="Copy markdown"><svg class="icon-copy" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="9" y="9" width="13" height="13" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg><svg class="icon-check" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M20 6 9 17l-5-5"/></svg></button></span></span></p>{{end}}
{{define "messageAttributes"}}{{if .Chips}}
<ul class="attrs" aria-label="Attributes">{{range .Chips}}<li class="attr"><span class="attr-key">{{.Key}}</span> <span class="attr-value">{{.Value}}</span></li>{{end}}</ul>{{end}}{{if .Issues}}
<div class="issues"><span class="issues-label">Issues</span> <ul>{{range .Issues}}<li>{{template "seqLink" .Kept}}{{if .Dropped}} <span class="dropped">drops{{range .Dropped}} {{template "seqLink" .}}{{end}}</span>{{end}}</li>{{end}}</ul></div>{{end}}{{end}}
{{define "seqLink"}}{{if .Href}}<a class="thread-link" href="{{.Href}}">{{.Seq}}</a>{{else}}{{.Seq}}{{end}}{{end}}
{{define "threadLink"}}{{if .Href}}<a class="thread-link" href="{{.Href}}">{{.Text}}</a>{{else}}{{.Text}}{{end}}{{end}}
{{define "thread"}}<section id="thread" class="thread">
<p class="thread-chat">In {{with .ChatHref}}<a href="{{.}}">{{$.Chat}}</a>{{else}}{{.Chat}}{{end}}</p>
<nav class="crumbs" aria-label="Thread path"><ol>{{range .Ancestors}}<li>{{template "threadLink" .}}</li>{{end}}<li aria-current="page">{{.Words}}</li></ol></nav>
{{if .Groupings}}<ul class="groupings" aria-label="Aggregates">{{range .Groupings}}<li>{{template "threadLink" .By}} {{if .Kept}}{{if .Others}}drops {{range $i, $o := .Others}}{{if $i}}, {{end}}{{template "threadLink" $o}}{{end}}{{else}}keeps this alone{{end}}{{else}}drops this for {{range .Others}}{{template "threadLink" .}}{{end}}{{end}}</li>{{end}}</ul>
{{end}}<ol class="thread-messages">
{{range .Messages}}{{template "messageItem" .}}{{end}}</ol>
{{if .More}}<p class="hint thread-more">This thread has more messages than one read returns. The first ones are shown.</p>
{{end}}</section>{{end}}
{{define "messageBody"}}<div class="body rendered">{{renderBody .Body}}</div><pre class="body source" hidden>{{.Body}}</pre>{{end}}
{{define "messageFoot"}}<p class="foot"><span class="foot-start"><span class="seq-n">{{.Message.Seq}}</span>{{with .ReHref}}<a class="re thread-link" href="{{.}}">{{$.ReLabel}}</a>{{else}}{{with .ReLabel}}<span class="re">{{.}}</span>{{end}}{{end}}</span><span class="kind" data-kind="{{.Message.Kind}}">{{.Message.Kind}}</span></p>{{end}}
`
