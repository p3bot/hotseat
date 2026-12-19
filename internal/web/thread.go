// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
	"github.com/p3bot/hotseat/internal/transcript"
)

const (
	reasonThreadSeq = "seq must be an integer greater than zero"
	reasonNoRoot    = "the thread read did not return its root"
)

// threadLimit is the most messages one thread read returns, the bus's own cap.
var threadLimit int64 = bus.MaxReadLimit

// threadView is the thread rooted at one message: the path to it along re, what each
// aggregate said about it, and the message with its replies in seq order.
type threadView struct {
	Chat      string
	Ancestors []threadLink
	Words     string
	Groupings []groupingLine
	Messages  []messageItem
	More      bool
}

// ChatHref is the link to the thread's chat. It is empty for a name that has none.
func (v threadView) ChatHref() string {
	return chatHref(v.Chat)
}

// threadLink is words naming a message and the link to its thread. Href is empty when the chat has no link.
type threadLink struct {
	Text string
	Href string
}

// groupingLine is one group of one aggregate that names the finding: kept first with
// Others dropped, kept alone, or dropped for Others[0], the finding kept instead.
type groupingLine struct {
	By     threadLink
	Kept   bool
	Others []threadLink
}

// threadPath is the thread page of the message seq of chat name.
func threadPath(name string, seq int64) string {
	return chatPath(name) + "/threads/" + strconv.FormatInt(seq, 10)
}

// messageWords names m in the page's words: its sender, its kind, and its title when it has one.
func messageWords(m client.Message) string {
	words := m.From + "'s " + m.Kind
	if title := transcript.Title(m.Body); title != "" {
		words += ": " + title
	}
	return words
}

// msgKey names a message across chats.
type msgKey struct {
	chat string
	seq  int64
}

// attachTargets sets the Target of each item whose re is in known, and returns the re seqs it did not find, by chat.
func attachTargets(items []messageItem, known map[msgKey]client.Message) map[string][]int64 {
	missing := map[string][]int64{}
	for i := range items {
		re := items[i].Message.Re
		if re == nil {
			continue
		}
		if m, ok := known[msgKey{items[i].Chat, *re}]; ok {
			items[i].Target = &m
			continue
		}
		missing[items[i].Chat] = append(missing[items[i].Chat], *re)
	}
	return missing
}

// resolveTargets sets the Target of each item with re. A target among items is taken from there,
// and the rest are read once per chat. A target that cannot be read stays unset, so its foot shows the seq.
func (s Server) resolveTargets(ctx context.Context, items []messageItem) {
	known := make(map[msgKey]client.Message, len(items))
	for _, it := range items {
		known[msgKey{it.Chat, it.Message.Seq}] = it.Message
	}
	missing := attachTargets(items, known)
	if len(missing) == 0 {
		return
	}
	for _, chat := range slices.Sorted(maps.Keys(missing)) {
		got, res, err := s.readAt(ctx, chat, missing[chat])
		if err != nil {
			if ctx.Err() == nil {
				s.logger().Warn("resolve re", "chat", chat, "err", err)
			}
			return
		}
		if res.Outcome != bus.OutcomeOK {
			s.logger().Info("resolve re", "chat", chat, "outcome", res.Outcome, "reason", res.Reason)
		}
		for seq, m := range got {
			known[msgKey{chat, seq}] = m
		}
	}
	attachTargets(items, known)
}

// readAt reads the messages of chat at seqs, which must be messages of that chat.
// Each read is a thread read rooted at every seq not yet read, starting at the lowest,
// so replies a page also returns never hold back a later seq. It returns what it read
// and, when a read was not ok, that result.
func (s Server) readAt(ctx context.Context, chat string, seqs []int64) (map[int64]client.Message, client.Result, error) {
	want := slices.Compact(slices.Sorted(slices.Values(seqs)))
	got := make(map[int64]client.Message, len(want))
	for len(want) > 0 {
		start := time.Now()
		res, err := client.Do(ctx, s.BusAddress, "read", s.Token, client.ReadRequest{
			Chat:    chat,
			Cursor:  want[0] - 1,
			Limit:   groupLimit,
			Threads: want,
		})
		if err != nil {
			return got, client.Result{}, err
		}
		s.logCall("read", chat, res, start)
		if res.Outcome != bus.OutcomeOK {
			return got, res, nil
		}
		if res.Messages != nil {
			for _, m := range *res.Messages {
				if _, ok := slices.BinarySearch(want, m.Seq); ok {
					got[m.Seq] = m
				}
			}
		}
		// The lowest root is the first message past the cursor, so a page without it would read the same page again.
		if _, ok := got[want[0]]; !ok {
			return got, client.Result{Outcome: bus.OutcomeUnavailable, Reason: reasonNoRoot}, nil
		}
		want = slices.DeleteFunc(want, func(seq int64) bool {
			_, ok := got[seq]
			return ok
		})
	}
	return got, client.Result{Outcome: bus.OutcomeOK}, nil
}

// handleThread serves the thread rooted at one message as a page. Every failure is plain text with its reason.
func (s Server) handleThread(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := r.PathValue("name")
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq <= 0 {
		s.logger().Info("call", "op", "thread", "outcome", bus.OutcomeRefused, "reason", reasonThreadSeq)
		plainError(w, http.StatusBadRequest, reasonThreadSeq)
		return
	}
	view, res, err := s.thread(ctx, name, seq)
	if err != nil {
		if ctx.Err() == nil {
			s.logger().Error("thread", "chat", name, "err", err)
			plainError(w, http.StatusInternalServerError, "the page could not call the bus")
		}
		return
	}
	if res.Outcome != bus.OutcomeOK {
		if ctx.Err() != nil {
			return
		}
		reason := cmp.Or(res.Reason, res.Outcome)
		s.logger().Info("call", "op", "thread", "chat", name, "outcome", res.Outcome, "reason", reason)
		plainError(w, threadStatus(res), reason)
		return
	}
	p := page{Kind: kindThread, Name: name, Thread: view}
	if err := s.fillStatus(ctx, &p); err != nil {
		if ctx.Err() != nil {
			return
		}
		p.Notice = err.Error()
	}
	s.render(w, p)
}

// threadStatus is the HTTP status for a thread read that was not ok.
func threadStatus(res client.Result) int {
	switch {
	case res.Outcome == bus.OutcomeRefused && res.Reason == bus.ReasonThreadsRoot:
		return http.StatusNotFound
	case res.Outcome == bus.OutcomeRefused:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

// thread reads the thread rooted at seq, its ancestors along re, and, for a finding, the aggregates that group it.
// It returns the first bus result that was not ok.
func (s Server) thread(ctx context.Context, name string, seq int64) (*threadView, client.Result, error) {
	start := time.Now()
	res, err := client.Do(ctx, s.BusAddress, "read", s.Token, client.ReadRequest{
		Chat:    name,
		Limit:   threadLimit,
		Threads: []int64{seq},
	})
	if err != nil {
		return nil, client.Result{}, err
	}
	s.logCall("read", name, res, start)
	if res.Outcome != bus.OutcomeOK {
		return nil, res, nil
	}
	if res.Messages == nil || len(*res.Messages) == 0 || (*res.Messages)[0].Seq != seq {
		return nil, client.Result{Outcome: bus.OutcomeUnavailable, Reason: reasonNoRoot}, nil
	}
	msgs := *res.Messages
	root := msgs[0]
	known := make(map[msgKey]client.Message, len(msgs))
	for _, m := range msgs {
		known[msgKey{name, m.Seq}] = m
	}

	var path []client.Message
	for cur := root; cur.Re != nil; {
		got, res, err := s.readAt(ctx, name, []int64{*cur.Re})
		if err != nil || res.Outcome != bus.OutcomeOK {
			return nil, res, err
		}
		cur = got[*cur.Re]
		known[msgKey{name, cur.Seq}] = cur
		path = append(path, cur)
	}
	slices.Reverse(path)

	view := &threadView{Chat: name, Words: messageWords(root), More: res.More != nil && *res.More}
	href := chatHref(name)
	link := func(seq int64) string {
		if href == "" {
			return ""
		}
		return threadPath(name, seq)
	}
	for _, m := range path {
		view.Ancestors = append(view.Ancestors, threadLink{Text: messageWords(m), Href: link(m.Seq)})
	}
	groupings, res, err := s.groupings(ctx, name, root, link)
	if err != nil || res.Outcome != bus.OutcomeOK {
		return nil, res, err
	}
	view.Groupings = groupings
	for _, m := range msgs {
		view.Messages = append(view.Messages, newMessageItem(name, m))
	}
	attachTargets(view.Messages, known)
	return view, client.Result{Outcome: bus.OutcomeOK}, nil
}

// groupings lists, in seq order, each group of each aggregate that replies to the finding's turn and names the finding.
// The page judges none of them: it shows what each aggregate said.
func (s Server) groupings(ctx context.Context, name string, finding client.Message, link func(int64) string) ([]groupingLine, client.Result, error) {
	ok := client.Result{Outcome: bus.OutcomeOK}
	if finding.Kind != messageKindFinding || finding.Re == nil {
		return nil, ok, nil
	}
	turn := *finding.Re
	aggregates, res, err := s.replies(ctx, name, turn, finding.Seq, messageKindAggregate)
	if err != nil || res.Outcome != bus.OutcomeOK {
		return nil, res, err
	}
	type entry struct {
		by     client.Message
		kept   bool
		others []int64
	}
	var entries []entry
	var named []int64
	for _, a := range aggregates {
		for _, attr := range a.Attributes {
			if attr.Key != attrGroup {
				continue
			}
			seqs, valid := client.ParseSeqs(attr.Value)
			if !valid || !slices.Contains(seqs, finding.Seq) {
				continue
			}
			e := entry{by: a, kept: seqs[0] == finding.Seq}
			if e.kept {
				e.others = seqs[1:]
			} else {
				e.others = seqs[:1]
			}
			entries = append(entries, e)
			for _, seq := range e.others {
				// A seq below the aggregate's names a stored message, because seqs count up from 1 with no gaps.
				if seq < a.Seq {
					named = append(named, seq)
				}
			}
		}
	}
	if len(entries) == 0 {
		return nil, ok, nil
	}
	got, res, err := s.readAt(ctx, name, named)
	if err != nil || res.Outcome != bus.OutcomeOK {
		return nil, res, err
	}
	lines := make([]groupingLine, 0, len(entries))
	for _, e := range entries {
		line := groupingLine{
			By:   threadLink{Text: fmt.Sprintf("%s's %s (seq %d)", e.by.From, e.by.Kind, e.by.Seq), Href: link(e.by.Seq)},
			Kept: e.kept,
		}
		for _, seq := range e.others {
			text := fmt.Sprintf("message (seq %d)", seq)
			if m, found := got[seq]; found {
				text = transcript.Mention(m)
			}
			line.Others = append(line.Others, threadLink{Text: text, Href: link(seq)})
		}
		lines = append(lines, line)
	}
	return lines, ok, nil
}

// replies reads, in seq order, every message of kind after the seq after whose re is root.
func (s Server) replies(ctx context.Context, name string, root, after int64, kind string) ([]client.Message, client.Result, error) {
	var out []client.Message
	for {
		start := time.Now()
		res, err := client.Do(ctx, s.BusAddress, "read", s.Token, client.ReadRequest{
			Chat:    name,
			Cursor:  after,
			Limit:   threadLimit,
			Kinds:   &[]string{kind},
			Threads: []int64{root},
		})
		if err != nil {
			return nil, client.Result{}, err
		}
		s.logCall("read", name, res, start)
		if res.Outcome != bus.OutcomeOK {
			return nil, res, nil
		}
		if res.Messages == nil || len(*res.Messages) == 0 {
			return out, res, nil
		}
		for _, m := range *res.Messages {
			if m.Re != nil && *m.Re == root {
				out = append(out, m)
			}
		}
		if res.More == nil || !*res.More {
			return out, res, nil
		}
		after = (*res.Messages)[len(*res.Messages)-1].Seq
	}
}
