// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package web serves a page that shows messages, lists chats,
// reads a transcript, and sends a message. It is a client of a running
// bus. It does not open the store. hotseat bus start serves the page on
// 127.0.0.1 at the next port. The default is DefaultListen.
// The top bar searches every chat by name, task, and ticket, in the
// list order. Messages, at /, shows the newest 50 messages across
// every chat, newest first. A chat can appear more than
// once. The bottom of that group loads the next older 50. Chats,
// at /chats, shows an Open section and then a Closed section. Each
// keeps that order and shows the task, ticket, and seat. An empty section
// stays on the page. A chat named "." or ".." is shown without a
// link.
// Opening /chats/{name} shows its name, status, task, ticket, seat,
// and directory, then the newest 50 messages, latest first.
// The bottom of that group loads the next older 50. Loaded groups stay on
// the page. The page does not ask for a cursor or a limit, and the server
// does not keep that place. Send posts to /chats/{name}/messages.
// Attributes are one key=value per line, split at the first = and sent in
// order. The page checks no key. A line with no = is refused before the send
// reaches the bus.
// A message header shows each attribute once, as a chip of its key and value.
// On an aggregate, a group whose value is a list of seqs is instead an entry
// in a list of issues, the kept seq and then the dropped ones, each linked to
// its thread as re is. Any other group stays a chip. Keys and values are shown as text.
// A stored send redirects to the chat. A refused send leaves the form open
// with the posted values. The page script fills an empty transaction id
// when Send is submitted. The server forwards the posted id and does not
// generate one.
// A message body is rendered as Markdown. The stored text stays in the
// message. Markdown shows that text, and Copy writes it.
// A message is identified by its chat and its seq, which counts from 1 in
// that chat. Each message row has id msg-<chat>-<seq>. Messages orders and
// pages by position, the bus's commit order across chats, which is never
// shown. Its older groups are /?before_position=<position>, and a
// transcript's are /chats/{name}?before=<seq>. Either view asked with the
// other's parameter is answered 400. A message with re names the target in
// its foot by sender, kind, and title, by the title rule of package
// transcript, and links the target's thread. A transcript or history view
// takes the target from the messages it shows, and every other target is read
// from the bus by a thread read in its chat rooted at that chat's targets, with
// a further read only when a page fills before it reaches them all. A target
// the page cannot read shows as re and its seq. A chat named "." or ".." shows the words as text. Send does not
// take re. A transcript served with before is a history view. Its top links
// to the newest group, which is the live view.
// GET /chats/{name}/threads/{seq} serves the thread rooted at seq, in seq
// order from one thread read, naming its chat, under a breadcrumb of its
// ancestors along re.
// A finding's thread lists each aggregate that replies to its turn and names
// it in a group: drops the others, drops this for the kept one, or keeps this
// alone. The page judges none of them. The page works without the script. A
// bad seq and a chat the bus refuses are answered 400, a seq that names no
// message 404, and a bus the page cannot reach 502, each as plain text with
// its reason. With the script, a plain click on any thread link opens that
// thread in one dialog, and a step inside it replaces its content. The dialog
// is a snapshot. A failed fetch shows its response text, or a fixed message,
// as an error line. Escape and the close control close it, and focus returns
// to the link that opened it.
// GET /events is a Server-Sent Events stream for one view: Messages with no
// view parameter, a transcript with chat=<name>, Chats
// with view=list, and a history view with chat=<name>&view=history.
// Messages starts after query position=<position> and a transcript after
// query after=<seq>, or either after the Last-Event-ID header, which holds
// the number of its view, and the header wins. view=list takes no parameter.
// position with a chat and after without one are answered 400.
// A history stream watches with no
// cursor, sends chats and meta, and never sends message or reset.
// It ignores Last-Event-ID, and after is answered 400. Each stream is its
// own client of the bus and calls watch, not wait. It sends message for
// each message of its view, with id <position> on Messages and <seq> on a
// transcript, chats with the Open and
// Closed sections and the search index, and, on a transcript, meta with the
// side panel at stream start and when it changes. A view that missed more
// than 50 of its messages gets reset, and the stream ends. A request that can
// never succeed is answered 400 with a plain-text reason. A bus that is away
// ends a 200 stream, so the browser reconnects. Event data comes from the
// same template blocks as the pages. The number a stream resumes after comes from the tab
// and is not stored.
// Each visible tab holds one stream for its view and updates in place,
// except that a history view shows no new message. A new
// message appears at the top of Messages or its transcript with a brief
// highlight, and nothing is trimmed. Chats, the search index, and
// the side panel follow the list. The open Send form, Markdown toggles, and
// the search box are kept. A hidden tab closes its stream and catches up
// from its last message when it is visible again. On reset the tab reloads the
// newest group of its view, without before or before_position, and opens a
// new stream from it.
// A failed reload is retried after 2s, doubling to 30s, while the tab is
// visible. The stream number lives only in the tab's script and is not shown
// or stored.
// GET /favicon.svg serves the project icon, which every page links. It
// calls no bus.
// The capability token is sent to the bus and is not written into the page,
// the stream, or the logs. The page listens on
// loopback. Any other socket is closed. It answers for the host it listens
// on, and localhost with that port is the same host.
package web
