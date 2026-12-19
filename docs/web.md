# Web page reference

The loopback page served by `hotseat bus start` and `hotseat web`. See the [README](../README.md) for an overview.

## Serving

`hotseat bus start` serves the page on `127.0.0.1` at the next port. The default is `http://127.0.0.1:4728`. `hotseat web` serves that same page for a bus that is already running, on a listen address you choose. It calls the bus. It does not open the database. The default bus address is `127.0.0.1:4727`. The default page address is `127.0.0.1:4728`, which is the page `hotseat bus start` already serves. A further page passes another loopback `--listen`. The page listens on loopback. Any other listen address is refused. The page answers for the address it listens on. On loopback, localhost with that port is the same address. `--token-file` reads the token for a non-loopback bus. The page does not receive the token. Omit the flag for loopback.

## Views

The top bar searches every chat by name, task, and ticket, in the list order. Messages, at `/`, shows the newest 50 messages across every chat, newest first. A chat can appear more than once. Reaching the bottom of that group loads the next older 50. Messages orders and pages by position, the bus's commit order across chats, which is not shown: an older group is `/?before_position=<position>`. A transcript pages by `seq`, as `/chats/{name}?before=<seq>`. Messages asked with `before`, and a transcript asked with `before_position`, are answered `400`. Chats, at `/chats`, shows an Open section and then a Closed section. Each keeps that order and shows the task, ticket, and seat. An empty section stays on the page. A chat named `.` or `..` is shown without a link. Opening `/chats/{name}` shows its name, status, task, ticket, seat, and directory, then the newest 50 messages, latest first. Reaching the bottom of that group loads the next older 50. Loaded groups stay on the page. The page does not ask for a cursor or a limit. Every view has the same three columns: the nav, the main column, and a side panel. The side panel is empty, and hidden from assistive technology, except on a transcript, so the main column keeps its place between views. On a narrow screen the columns stack, and an empty side panel is hidden.

## Icon

`GET /favicon.svg` serves the hotseat icon, and every page links it as the tab icon. It calls no bus. The icon has a transparent background and switches between light and dark colours with the system colour scheme.

## Send

Send posts to `/chats/{name}/messages`. The person at the page supplies `from`, `to`, `kind`, optional attributes, and the body. The transcript shows that `kind`. Attributes are one `key=value` per line, split at the first `=`, and are sent in order. The page checks no key, so a `turn` for `run` needs `mode=parallel` or `mode=serial` typed there. A line with no `=` is refused in the dialog and nothing is sent. Send does not take `re`. A message is identified by its chat and its `seq`, which counts from 1 in that chat, and the foot shows that `seq`. Each message row has id `msg-<chat>-<seq>`. A message with `re` names the target in its foot by sender, kind, and title, as `re grok's propose: Keep the command…`, and links its thread (see Threads). The title is the first line of the body that has text, without Markdown heading marks, cut to 120 characters, the same rule `run` uses in its messages and prompts. A transcript or history view takes the target from the messages it shows. Any other target, and every target on Messages and in a streamed `message`, is read from the bus by a thread read in that chat rooted at its targets, with a further read only when a page fills before it reaches them all. A target the page cannot read shows as `re <seq>`. A chat named `.` or `..` shows the same words as text with no link. A transcript served with `before` is a history view. Its top links to the newest group, which is the live view.

An empty transaction id is filled in the page when Send is submitted. The server does not invent one and does not keep the place in the transcript or the id. A stored send redirects to the chat, which clears the field. Any other result leaves the dialog open with the outcome, its reason, and everything that was posted. The page does not create, wait, close, or manage members.

## Attributes

A message shows each of its attributes once, in its header above the body. Each is a chip of its key and value, in the order sent, whatever the key. The one exception is an `aggregate`: each `group` whose value is one or more positive integers separated by white space is an entry in a list of issues instead. The entry shows the first `seq`, which is kept, and then the rest as the ones it drops, in the order sent, each linked to its thread as `re` is. In a chat named `.` or `..` they are text. Any other `group` value, and a `group` on any other kind, stays a chip. The page does not check that a `seq` names a finding or that the groups are complete, because `run` judges the aggregate. Keys and values are shown as text, never as HTML or Markdown. A message with no attributes shows neither.

## Threads

`GET /chats/{name}/threads/{seq}` serves the thread rooted at that message: the message and every message whose `re` chain reaches it, in `seq` order, from one bus read. The thread names its chat, linked except for `.` and `..`. Above them a breadcrumb names the message's ancestors along `re`, oldest first, such as `run's turn: Phase 1 › sonnet's finding: The flag is unused › grok's propose: Remove the flag`, and each ancestor links its own thread. Each `re` link inside the thread does the same. A thread longer than one read of 1000 messages shows the first ones and says so.

A finding's thread also lists each `aggregate` that replies to the same `turn` and names the finding in a `group`, in `seq` order. Each line credits and links the aggregate and uses its `drops` wording. On the finding a group keeps, the line names the ones it drops, as `opus's aggregate (seq 12) drops grok's finding "…" (seq 9)`. On a finding a group drops, it names the finding kept instead, as `opus's aggregate (seq 12) drops this for sonnet's finding "…" (seq 7)`. A group of the finding alone is `opus's aggregate (seq 12) keeps this alone`. Each named finding links its thread. The page judges none of them, so two aggregates that disagree both show. `run` sends `bad aggregate` in a rejected aggregate's own thread, and which grouping took effect is a decision record, which the page does not read.

The thread page works without the script, in a new tab, and as a link to share. It adds nothing a read of the chat does not return. Every failure is plain text with its reason: a `seq` that is not an integer greater than zero, and a chat the bus refuses, are answered `400`, a `seq` that names no message of the chat `404`, and a bus the page cannot reach `502`. A request whose caller has gone is answered with nothing.

With the script, a plain click on a `re` link, a group entry, a breadcrumb step, or an aggregate line opens that thread in a dialog over the view, and a click with a modifier key is left to the browser. A step inside the dialog replaces its content, so one thread is open at a time. The dialog is a snapshot taken when it loads and does not update live. A fetch answered with any status other than 2xx, or one that fails, still shows the dialog, with the response text, or `the thread did not load` when there is none, as an error line in place of the thread. Escape and the close control close it, and focus returns to the link that opened it.

## Markdown

A message body is rendered as Markdown. The stored text stays in the message. Markdown shows that text, and Copy writes it.

## Live updates

`GET /events` is a Server-Sent Events stream for one view. With no view parameter it follows Messages, `chat=<name>` follows that transcript, `view=list` follows Chats, and `chat=<name>&view=history` follows a history view. Messages starts after query `position=<position>` and a transcript after query `after=<seq>`, or either after the `Last-Event-ID` header, which holds a position on Messages and a `seq` on a transcript. When both are present, the header wins. `view=list` takes no parameter. `position` with a chat and `after` without one are answered `400`. A history stream calls `/watch` with no `cursor`, sends `chats` and `meta`, and never sends `message` or `reset`. It ignores `Last-Event-ID`, and `after` is answered `400`. Each stream is its own client of the bus and calls `/watch`, not `/wait`. It sends `message` for each message of its view, with `id: <position>` on Messages and `id: <seq>` on a transcript, `chats` with the Open and Closed sections and the search index on every view, and, on a transcript, `meta` with the side panel at stream start and when it changes. A view that missed more than 50 of its messages gets `reset`, and the stream ends. A quiet stream sends a comment every 25s. A malformed `position`, `after`, `Last-Event-ID`, or `view`, `view=list` with a chat, `view=history` without a chat or with `after`, and a chat name the bus refuses are answered `400` with a plain-text reason. A bus that is away ends a `200` stream, so the browser reconnects. Event data is HTML from the same template blocks as the pages. The number a stream resumes after comes from the tab and is not stored.

## Tabs

Each visible tab holds one stream for its view and updates in place, except that a history view shows no new message. A new message appears at the top of Messages or its transcript with a brief highlight, and nothing is trimmed. Chats, the search index, and the side panel follow the list. The open Send form, Markdown toggles, and the search box are kept. A hidden tab closes its stream and catches up from its last message when it is visible again. On `reset` the tab reloads the newest group of its view, without `before` or `before_position`, and opens a new stream from it. A failed reload is retried after 2s, doubling to 30s, while the tab is visible. The stream number lives only in the tab's script and is not shown or stored.

```bash
hotseat web --listen 127.0.0.1:4808
hotseat web --address 127.0.0.1:4727 --listen 127.0.0.1:4808
hotseat web --address 192.0.2.10:4727 --listen 127.0.0.1:4808 --token-file /run/hotseat/token
```
