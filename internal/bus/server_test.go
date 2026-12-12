// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/store"
)

var httpClient = &http.Client{Transport: &http.Transport{Proxy: nil}}

func startServer(t *testing.T, opt Options) (base, dir string, st *store.Store, stop func()) {
	t.Helper()
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	dir = t.TempDir()
	var err error
	st, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	base, stop = serveStore(t, st, opt)
	return base, dir, st, stop
}

// serveStore serves st on a fresh loopback port until stop or the end of the test.
func serveStore(t *testing.T, st *store.Store, opt Options) (base string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- Serve(ctx, ln, st, opt) }()
	waitReady(t, ln.Addr().String(), errCh)
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Errorf("serve: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("server did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return "http://" + ln.Addr().String(), stop
}

func waitReady(t *testing.T, addr string, errCh <-chan error) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case err := <-errCh:
			t.Fatalf("serve: %v", err)
		default:
		}
		conn, err := net.DialTimeout("tcp", addr, 20*time.Millisecond)
		if err == nil {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial %s: %v", addr, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func post(ctx context.Context, base, path string, body any) (wire, int, []byte, error) {
	var payload []byte
	switch b := body.(type) {
	case []byte:
		payload = b
	default:
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return wire{}, 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		return wire{}, 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return wire{}, 0, nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	cerr := resp.Body.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		return wire{}, resp.StatusCode, raw, err
	}
	var out wire
	if len(raw) > 0 {
		if uerr := json.Unmarshal(raw, &out); uerr != nil {
			return wire{}, resp.StatusCode, raw, uerr
		}
	}
	return out, resp.StatusCode, raw, nil
}

func mustPost(t *testing.T, base, path string, body any) wire {
	t.Helper()
	res, _ := mustRaw(t, base, path, body)
	return res
}

func mustRaw(t *testing.T, base, path string, body any) (wire, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, status, raw, err := post(ctx, base, path, body)
	if err != nil {
		t.Fatalf("%s: %v body=%s", path, err, raw)
	}
	if status != http.StatusOK {
		t.Fatalf("%s status %d body %s", path, status, raw)
	}
	return res, raw
}

func create(t *testing.T, base, name string) wire {
	t.Helper()
	res := mustPost(t, base, PathCreate, map[string]any{"name": name})
	if res.Outcome != OutcomeOK {
		t.Fatalf("create %s: %+v", name, res)
	}
	return res
}

func send(t *testing.T, base, chat, from string, to []string, body, key string) wire {
	t.Helper()
	if to == nil {
		to = []string{}
	}
	res := mustPost(t, base, PathSend, map[string]any{
		"chat": chat,
		"from": from,
		"to":   to,
		"body": body,
		"txid": key,
		"kind": "say",
	})
	return res
}

func TestCreateFreshAndTaken(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	res := create(t, base, "job")
	if res.Outcome != OutcomeOK || res.AlreadyExisted == nil || *res.AlreadyExisted || res.Chat == nil || res.Chat.Status != "open" || res.Chat.Name != "job" {
		t.Fatalf("chat = %+v existed %v", res.Chat, res.AlreadyExisted)
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if read.Outcome != OutcomeOK || read.Messages == nil || len(*read.Messages) != 0 {
		t.Fatalf("empty transcript = %+v", read)
	}
	taken := mustPost(t, base, PathCreate, map[string]any{"name": "job"})
	if taken.Outcome != OutcomeOK || taken.AlreadyExisted == nil || !*taken.AlreadyExisted || taken.Chat == nil || taken.Chat.Status != "open" {
		t.Fatalf("duplicate = %+v", taken)
	}
	bad := mustPost(t, base, PathCreate, map[string]any{"name": "has space"})
	if bad.Outcome != OutcomeRefused || bad.Reason != ReasonBadName {
		t.Fatalf("bad name = %+v", bad)
	}
	longName := strings.Repeat("a", MaxNameLen)
	if res := create(t, base, longName); res.Outcome != OutcomeOK {
		t.Fatalf("64-char name = %+v", res)
	}
	tooLong := mustPost(t, base, PathCreate, map[string]any{"name": longName + "b"})
	if tooLong.Outcome != OutcomeRefused {
		t.Fatalf("65-char name = %+v", tooLong)
	}
	list := mustPost(t, base, PathList, map[string]any{})
	if list.Chats == nil || len(*list.Chats) != 2 {
		t.Fatalf("list = %+v", list.Chats)
	}
	if (*list.Chats)[0].Name != longName || (*list.Chats)[1].Name != "job" {
		t.Fatalf("list order = %+v", *list.Chats)
	}
}

func TestMessagesReturnsTheNewestLimit(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "beta")
	create(t, base, "alpha")
	send(t, base, "beta", "alice", nil, "b1", "b1")
	send(t, base, "alpha", "alice", nil, "a1", "a1")
	send(t, base, "alpha", "alice", nil, "a2", "a2")

	missing := mustPost(t, base, PathMessages, map[string]any{})
	if missing.Outcome != OutcomeRefused || missing.Reason != ReasonLimitRequired {
		t.Fatalf("missing limit %+v", missing)
	}
	zero := mustPost(t, base, PathMessages, map[string]any{"limit": 0})
	if zero.Outcome != OutcomeRefused || zero.Reason != ReasonLimitRange {
		t.Fatalf("zero %+v", zero)
	}
	one := mustPost(t, base, PathMessages, map[string]any{"limit": 1})
	if one.Messages == nil || len(*one.Messages) != 1 || (*one.Messages)[0].Body != "a2" || (*one.Messages)[0].Chat != "alpha" {
		t.Fatalf("one %+v", one.Messages)
	}
	all := mustPost(t, base, PathMessages, map[string]any{"limit": 10})
	if all.Messages == nil || len(*all.Messages) != 3 {
		t.Fatalf("count %+v", all.Messages)
	}
	got := *all.Messages
	if got[0].Body != "a2" || got[1].Body != "a1" || got[2].Body != "b1" || got[2].Chat != "beta" {
		t.Fatalf("order %+v", got)
	}
	_, raw := mustRaw(t, base, PathRead, map[string]any{"chat": "alpha", "cursor": 0, "limit": 1})
	if bytes.Contains(raw, []byte(`"chat"`)) {
		t.Fatalf("read carries a chat %s", raw)
	}
}

func TestMessagesBeforePositionReturnsTheNewestBelowIt(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "beta")
	create(t, base, "alpha")
	send(t, base, "beta", "alice", nil, "b1", "b1")
	send(t, base, "alpha", "alice", nil, "a1", "a1")
	send(t, base, "alpha", "alice", nil, "a2", "a2")
	send(t, base, "beta", "alice", nil, "b2", "b2")

	all := mustPost(t, base, PathMessages, map[string]any{"limit": 10})
	if all.Messages == nil || len(*all.Messages) != 4 {
		t.Fatalf("all %+v", all.Messages)
	}
	third := (*all.Messages)[1].Position
	page := mustPost(t, base, PathMessages, map[string]any{"limit": 2, "before_position": third})
	if page.Outcome != OutcomeOK || page.Messages == nil || len(*page.Messages) != 2 {
		t.Fatalf("page %+v", page)
	}
	got := *page.Messages
	if got[0].Body != "a1" || got[0].Chat != "alpha" || got[1].Body != "b1" || got[1].Chat != "beta" {
		t.Fatalf("order %+v", got)
	}
	oldest := mustPost(t, base, PathMessages, map[string]any{"limit": 2, "before_position": got[1].Position})
	if oldest.Outcome != OutcomeOK || oldest.Messages == nil || len(*oldest.Messages) != 0 {
		t.Fatalf("below the oldest %+v", oldest)
	}
}

func TestMessagesRefusesBeforePositionBelowOne(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", nil, "one", "k1")
	for _, before := range []int64{0, -1} {
		res := mustPost(t, base, PathMessages, map[string]any{"limit": 1, "before_position": before})
		if res.Outcome != OutcomeRefused || res.Reason != ReasonBeforePositionRange || res.Messages != nil {
			t.Fatalf("before %d = %+v", before, res)
		}
	}
}

func TestListOrdersByNewestSeqNotClock(t *testing.T) {
	n := 10
	base, _, _, _ := startServer(t, Options{Clock: func() time.Time {
		n--
		return time.Date(2020, 1, 2, 0, 0, n, 0, time.UTC)
	}})
	for _, name := range []string{"alpha", "beta", "quiet"} {
		create(t, base, name)
	}
	for _, chat := range []string{"alpha", "beta"} {
		if res := send(t, base, chat, "alice", nil, chat, chat); res.Outcome != OutcomeOK {
			t.Fatalf("send %s %+v", chat, res)
		}
	}
	list := mustPost(t, base, PathList, map[string]any{})
	if list.Chats == nil {
		t.Fatalf("list %+v", list)
	}
	var names []string
	for _, c := range *list.Chats {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, ","); got != "beta,alpha,quiet" {
		t.Fatalf("order %s", got)
	}
}

func TestSendDurableRetryAndConflict(t *testing.T) {
	fixed := time.Date(2026, 10, 3, 7, 0, 0, 123, time.UTC)
	base, _, _, _ := startServer(t, Options{Clock: func() time.Time { return fixed }})
	create(t, base, "job")
	create(t, base, "other")
	first := send(t, base, "job", "alice", []string{"bob", "carol"}, "hello", "k")
	if first.Outcome != OutcomeOK || first.Message == nil || first.Message.Seq != 1 || first.Chat == nil || first.Chat.Status != "open" {
		t.Fatalf("first = %+v", first)
	}
	if first.AlreadyStored == nil || *first.AlreadyStored {
		t.Fatalf("already_stored = %v", first.AlreadyStored)
	}
	if first.Message.Time != fixed.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("time = %s", first.Message.Time)
	}
	if first.Message.Body != "hello" || len(first.Message.To) != 2 || first.Message.To[0] != "bob" {
		t.Fatalf("message = %+v", first.Message)
	}
	other := send(t, base, "other", "alice", []string{"bob"}, "x", "k")
	if other.Message == nil || other.Message.Seq != 1 {
		t.Fatalf("other chat seq = %+v", other.Message)
	}
	retry := send(t, base, "job", "alice", []string{"bob", "carol"}, "hello", "k")
	if retry.Outcome != OutcomeOK || retry.AlreadyStored == nil || !*retry.AlreadyStored || retry.Message.Seq != 1 {
		t.Fatalf("retry = %+v", retry)
	}
	if retry.Message.Time != first.Message.Time {
		t.Fatalf("retry time changed to %s", retry.Message.Time)
	}
	reordered := send(t, base, "job", "alice", []string{"carol", "bob"}, "hello", "k")
	if reordered.Outcome != OutcomeRefused || reordered.Reason != ReasonKeyConflict {
		t.Fatalf("reordered to = %+v", reordered)
	}
	changed := send(t, base, "job", "alice", []string{"bob", "carol"}, "different", "k")
	if changed.Outcome != OutcomeRefused || changed.Reason != ReasonKeyConflict {
		t.Fatalf("different body = %+v", changed)
	}
	sender := send(t, base, "job", "erin", []string{"bob", "carol"}, "hello", "k")
	if sender.Outcome != OutcomeOK || sender.AlreadyStored == nil || *sender.AlreadyStored || sender.Message == nil || sender.Message.Seq != 2 || sender.Message.From != "erin" || sender.Message.TxID != "k" {
		t.Fatalf("different from = %+v", sender)
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if read.Messages == nil || len(*read.Messages) != 2 || (*read.Messages)[0].From != "alice" || (*read.Messages)[1].From != "erin" {
		t.Fatalf("transcript = %+v", read.Messages)
	}
	empty := send(t, base, "job", "alice", []string{}, "", "empty")
	if empty.Outcome != OutcomeOK || empty.Message == nil || empty.Message.Body != "" || empty.Message.Seq != 3 {
		t.Fatalf("empty body = %+v", empty)
	}
	tag := send(t, base, "job", "alice", []string{"bob"}, "<tag>&", "tag")
	if tag.Message == nil || tag.Message.Body != "<tag>&" {
		t.Fatalf("body round trip = %+v", tag.Message)
	}
}

func TestSendRejectsBrokenRules(t *testing.T) {
	base, _, _, _ := startServer(t, Options{MaxBody: 4})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"bob"}, "ok", "seed")

	badUTF := append([]byte(`{"chat":"job","from":"alice","to":[],"body":"`), 0xff)
	badUTF = append(badUTF, []byte(`","txid":"bad"}`)...)
	badFrom := append([]byte(`{"chat":"job","from":"al`), 0xff)
	badFrom = append(badFrom, []byte(`ice","to":[],"body":"ok","txid":"k"}`)...)
	cases := []struct {
		name   string
		body   any
		reason string
	}{
		{"non utf8", badUTF, ReasonRequestUTF8},
		{"non utf8 outside body", badFrom, ReasonRequestUTF8},
		{"oversize", map[string]any{"chat": "job", "from": "alice", "to": []string{}, "body": "hello", "txid": "big", "kind": "say"}, ReasonBodySize},
		{"missing key", map[string]any{"chat": "job", "from": "alice", "to": []string{}, "body": "x", "kind": "say"}, ReasonKeyRequired},
		{"empty key", map[string]any{"chat": "job", "from": "alice", "to": []string{}, "body": "x", "txid": "", "kind": "say"}, ReasonKeyRequired},
		{"from all", map[string]any{"chat": "job", "from": "all", "to": []string{"bob"}, "body": "x", "txid": "a", "kind": "say"}, ReasonFromAll},
		{"all mixed", map[string]any{"chat": "job", "from": "alice", "to": []string{"all", "bob"}, "body": "x", "txid": "b", "kind": "say"}, ReasonToAllMixed},
		{"missing to", map[string]any{"chat": "job", "from": "alice", "body": "x", "txid": "c", "kind": "say"}, ReasonToRequired},
		{"string all", map[string]any{"chat": "job", "from": "alice", "to": "all", "body": "x", "txid": "d", "kind": "say"}, ReasonToShape},
		{"missing chat", map[string]any{"from": "alice", "to": []string{}, "body": "x", "txid": "e", "kind": "say"}, ReasonChatRequired},
		{"bad chat", map[string]any{"chat": "bad name", "from": "alice", "to": []string{}, "body": "x", "txid": "f", "kind": "say"}, ReasonBadChat},
		{"bad from", map[string]any{"chat": "job", "from": "bad from", "to": []string{}, "body": "x", "txid": "g", "kind": "say"}, ReasonFromBad},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			res := mustPost(t, base, PathSend, tt.body)
			if res.Outcome != OutcomeRefused || res.Reason != tt.reason {
				t.Fatalf("got outcome=%s reason=%s", res.Outcome, res.Reason)
			}
		})
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if read.Messages == nil || len(*read.Messages) != 1 {
		t.Fatalf("transcript changed: %+v", read.Messages)
	}
	if closeRes := mustPost(t, base, PathClose, map[string]any{"chat": "job"}); closeRes.Outcome != OutcomeOK {
		t.Fatal(closeRes)
	}
	again := mustPost(t, base, PathCreate, map[string]any{"name": "job"})
	if again.Outcome != OutcomeOK || again.AlreadyExisted == nil || !*again.AlreadyExisted || again.Chat == nil || again.Chat.Status != "closed" {
		t.Fatalf("closed name reused: %+v", again)
	}
	fresh := send(t, base, "job", "alice", []string{"bob"}, "nope", "after")
	if fresh.Outcome != OutcomeOK || fresh.Chat == nil || fresh.Chat.Status != "closed" || fresh.Message == nil || fresh.Message.Body != "nope" {
		t.Fatalf("send after close = %+v", fresh)
	}
}

func TestLongTxIDAccepted(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	key := strings.Repeat("k", 1025)
	res := send(t, base, "job", "alice", []string{"bob"}, "hi", key)
	if res.Outcome != OutcomeOK || res.Message == nil || res.Message.TxID != key || res.Message.Seq != 1 {
		t.Fatalf("long key = outcome %s", res.Outcome)
	}
}

func TestDefaultMaxBody(t *testing.T) {
	if DefaultMaxBody != 512*1024 {
		t.Fatalf("default = %d", DefaultMaxBody)
	}
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	exact := send(t, base, "job", "alice", []string{}, strings.Repeat("a", DefaultMaxBody), "full")
	if exact.Outcome != OutcomeOK || exact.Message == nil || len(exact.Message.Body) != DefaultMaxBody {
		t.Fatalf("exact max = outcome %s", exact.Outcome)
	}
	over := send(t, base, "job", "alice", []string{}, strings.Repeat("b", DefaultMaxBody+1), "over")
	if over.Outcome != OutcomeRefused || over.Reason != ReasonBodySize {
		t.Fatalf("over max = %+v", over)
	}
}

func TestEscapedBodyWithinMax(t *testing.T) {
	const maxBody = 80_000
	base, _, _, _ := startServer(t, Options{MaxBody: maxBody})
	create(t, base, "job")

	quotes := strings.Repeat("\"", 75_000)
	quoted := send(t, base, "job", "alice", []string{}, quotes, "quotes")
	if quoted.Outcome != OutcomeOK || quoted.Message == nil || quoted.Message.Body != quotes {
		t.Fatalf("quotes = outcome %s reason %s", quoted.Outcome, quoted.Reason)
	}

	// \x01 is encoded as \u0001, six bytes per body byte.
	controls := strings.Repeat("\x01", 40_000)
	controlled := send(t, base, "job", "alice", []string{}, controls, "controls")
	if controlled.Outcome != OutcomeOK || controlled.Message == nil || controlled.Message.Body != controls {
		t.Fatalf("controls = outcome %s reason %s", controlled.Outcome, controlled.Reason)
	}

	over := send(t, base, "job", "alice", []string{}, strings.Repeat("a", maxBody+1), "over")
	if over.Outcome != OutcomeRefused || over.Reason != ReasonBodySize {
		t.Fatalf("over max = outcome %s reason %s", over.Outcome, over.Reason)
	}
}

func TestReadFilterLimitAndNoMutation(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{}, "note", "1")
	send(t, base, "job", "alice", []string{"carol"}, "side", "2")
	send(t, base, "job", "alice", []string{"bob"}, "ping", "3")
	send(t, base, "job", "bob", []string{"bob"}, "self", "4")
	send(t, base, "job", "alice", []string{"all"}, "broadcast", "5")

	all := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 2})
	if all.Messages == nil || len(*all.Messages) != 2 || (*all.Messages)[0].Seq != 1 || (*all.Messages)[1].Seq != 2 {
		t.Fatalf("limited = %+v", all.Messages)
	}
	rest := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 2, "limit": 10})
	if rest.Messages == nil || len(*rest.Messages) != 3 || (*rest.Messages)[0].Seq != 3 {
		t.Fatalf("rest = %+v", rest.Messages)
	}
	named := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10, "name": "bob"})
	if named.Messages == nil || len(*named.Messages) != 2 || (*named.Messages)[0].Seq != 3 || (*named.Messages)[1].Seq != 5 {
		t.Fatalf("named read = %+v", named.Messages)
	}
	nullName := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10, "name": nil})
	if nullName.Messages == nil || len(*nullName.Messages) != 5 || (*nullName.Messages)[0].Seq != 1 {
		t.Fatalf("null name = %+v", nullName.Messages)
	}
	again := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10, "name": "bob"})
	if len(*again.Messages) != 2 {
		t.Fatalf("second read changed: %+v", again.Messages)
	}
	next := send(t, base, "job", "alice", []string{"bob"}, "next", "6")
	if next.Message == nil || next.Message.Seq != 6 {
		t.Fatalf("seq after read = %+v", next.Message)
	}
	missing := mustPost(t, base, PathRead, map[string]any{"chat": "nope", "cursor": 0, "limit": 1})
	if missing.Outcome != OutcomeRefused || missing.Reason != ReasonNotFound {
		t.Fatalf("missing = %+v", missing)
	}
}

func TestWaitStoredSpan(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{}, "note", "1")
	send(t, base, "job", "alice", []string{"carol"}, "side", "2")
	send(t, base, "job", "alice", []string{"bob"}, "ping", "3")

	named := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob", "deadline": "1s"})
	if named.Outcome != OutcomeOK || named.MatchSeq == nil || *named.MatchSeq != 3 || named.Messages == nil || len(*named.Messages) != 3 {
		t.Fatalf("named = outcome %s match %v len %d", named.Outcome, named.MatchSeq, messageLen(named))
	}
	unnamed := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "deadline": "0s"})
	if unnamed.Outcome != OutcomeOK || unnamed.MatchSeq == nil || *unnamed.MatchSeq != 1 || len(*unnamed.Messages) != 1 {
		t.Fatalf("unnamed = %+v", unnamed.Messages)
	}
	// A zero deadline does not hide a stored match.
	instant := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 2, "name": "bob", "deadline": "0s"})
	if instant.Outcome != OutcomeOK || instant.MatchSeq == nil || *instant.MatchSeq != 3 {
		t.Fatalf("zero deadline stored match = %s", instant.Outcome)
	}
}

func TestAbsoluteDeadlineKeepsTimeAlreadySpent(t *testing.T) {
	now := time.Date(2026, 10, 6, 8, 0, 0, 0, time.UTC)
	base, _, _, _ := startServer(t, Options{Clock: func() time.Time { return now }})
	create(t, base, "job")
	past := "2026-10-06T17:59:00+10:00"
	missed := mustPost(t, base, PathWait, map[string]any{
		"chat": "job", "cursor": 0, "name": "bob", "deadline": past,
	})
	if missed.Outcome != OutcomeTimeout || missed.Messages != nil {
		t.Fatalf("past deadline = %s", missed.Outcome)
	}
	send(t, base, "job", "alice", []string{"bob"}, "ping", "1")
	stored := mustPost(t, base, PathWait, map[string]any{
		"chat": "job", "cursor": 0, "name": "bob", "deadline": past,
	})
	if stored.Outcome != OutcomeOK || stored.MatchSeq == nil || *stored.MatchSeq != 1 {
		t.Fatalf("stored match under a past deadline = %s", stored.Outcome)
	}
	end := now.Add(80 * time.Millisecond).Format(time.RFC3339Nano)
	started := time.Now()
	retry := mustPost(t, base, PathWait, map[string]any{
		"chat": "job", "cursor": 1, "name": "bob", "deadline": end,
	})
	elapsed := time.Since(started)
	if retry.Outcome != OutcomeTimeout {
		t.Fatalf("same end time = %s", retry.Outcome)
	}
	if elapsed < 40*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("same end time waited %s", elapsed)
	}
}

func TestWaitSpanContents(t *testing.T) {
	blocked := make(chan struct{}, 2)
	base, _, _, _ := startServer(t, Options{OnBlock: func(string, string) { blocked <- struct{}{} }})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"carol"}, "side", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	zeroCh := make(chan wire, 1)
	oneCh := make(chan wire, 1)
	go func() {
		res, _, _, err := post(ctx, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob"})
		if err != nil {
			res.Outcome = err.Error()
		}
		zeroCh <- res
	}()
	go func() {
		res, _, _, err := post(ctx, base, PathWait, map[string]any{"chat": "job", "cursor": 1, "name": "bob"})
		if err != nil {
			res.Outcome = err.Error()
		}
		oneCh <- res
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-blocked:
		case <-time.After(2 * time.Second):
			t.Fatal("did not block")
		}
	}
	send(t, base, "job", "alice", []string{"bob"}, "ping", "2")
	zero := <-zeroCh
	one := <-oneCh
	if zero.Outcome != OutcomeOK || messageLen(zero) != 2 || zero.MatchSeq == nil || *zero.MatchSeq != 2 {
		t.Fatalf("cursor 0 span = outcome %s len %d", zero.Outcome, messageLen(zero))
	}
	if (*zero.Messages)[0].Body != "side" || (*zero.Messages)[1].Body != "ping" {
		t.Fatalf("span bodies = %+v", *zero.Messages)
	}
	if one.Outcome != OutcomeOK || messageLen(one) != 1 || (*one.Messages)[0].Seq != 2 {
		t.Fatalf("cursor 1 = %+v", one.Messages)
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 2 {
		t.Fatalf("waits consumed messages: %d", messageLen(read))
	}
}

func TestWaitTimeoutAndNoDeadline(t *testing.T) {
	blocked := make(chan struct{}, 1)
	base, _, _, _ := startServer(t, Options{OnBlock: func(string, string) { blocked <- struct{}{} }})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{}, "note", "1")

	timed, raw := mustRaw(t, base, PathWait, map[string]any{
		"chat": "job", "cursor": 0, "name": "bob", "deadline": "150ms",
	})
	if timed.Outcome != OutcomeTimeout || bytes.Contains(raw, []byte(`"messages"`)) {
		t.Fatalf("timeout body = %s", raw)
	}
	still := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(still) != 1 {
		t.Fatalf("timeout wrote or hid messages: %d", messageLen(still))
	}

	select {
	case <-blocked:
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan wire, 1)
	go func() {
		res, _, _, err := post(ctx, base, PathWait, map[string]any{"chat": "job", "cursor": 1, "name": "bob"})
		if err != nil {
			res.Outcome = err.Error()
		}
		got <- res
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("no-deadline wait did not block")
	}
	select {
	case res := <-got:
		t.Fatalf("returned before send: %s", res.Outcome)
	case <-time.After(150 * time.Millisecond):
	}
	send(t, base, "job", "alice", []string{"bob"}, "go", "2")
	select {
	case res := <-got:
		if res.Outcome != OutcomeOK || res.MatchSeq == nil || *res.MatchSeq != 2 {
			t.Fatalf("woke with %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stayed blocked after send")
	}
}

func TestCloseRetryAndTails(t *testing.T) {
	blocked := make(chan struct{}, 1)
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	first := send(t, base, "job", "alice", []string{"bob"}, "ping", "k")
	side := send(t, base, "job", "alice", []string{"carol"}, "side", "side")
	if first.Message == nil || side.Message == nil {
		t.Fatal("send failed")
	}

	// Match accepted before close, observed after close.
	closed := mustPost(t, base, PathClose, map[string]any{"chat": "job"})
	if closed.Outcome != OutcomeOK || closed.Chat == nil || closed.Chat.Status != "closed" {
		t.Fatalf("close = %+v", closed)
	}
	again := mustPost(t, base, PathClose, map[string]any{"chat": "job"})
	if again.Outcome != OutcomeOK {
		t.Fatalf("second close = %+v", again)
	}
	matched := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob"})
	if matched.Outcome != OutcomeOK || matched.MatchSeq == nil || *matched.MatchSeq != 1 || messageLen(matched) != 1 {
		t.Fatalf("match before close = %s len %d", matched.Outcome, messageLen(matched))
	}
	tail := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 1, "name": "bob", "deadline": "0s"})
	if tail.Outcome != OutcomeTimeout || tail.Messages != nil {
		t.Fatalf("named wait with no match = outcome %s messages nil=%v", tail.Outcome, tail.Messages == nil)
	}
	unnamed := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 2, "deadline": "0s"})
	if unnamed.Outcome != OutcomeTimeout || unnamed.Messages != nil {
		t.Fatalf("unnamed caught up = %s messages nil=%v", unnamed.Outcome, unnamed.Messages == nil)
	}
	next := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 1})
	if next.Outcome != OutcomeOK || messageLen(next) != 1 {
		t.Fatalf("unnamed with a remaining message = %s", next.Outcome)
	}
	fresh := send(t, base, "job", "alice", []string{"bob"}, "more", "new")
	if fresh.Outcome != OutcomeOK || fresh.Chat == nil || fresh.Chat.Status != "closed" || fresh.Message == nil || fresh.Message.Seq != 3 {
		t.Fatalf("new key = %+v", fresh)
	}
	retry := send(t, base, "job", "alice", []string{"bob"}, "ping", "k")
	if retry.Outcome != OutcomeOK || retry.AlreadyStored == nil || !*retry.AlreadyStored || retry.Message.Seq != 1 || retry.Chat == nil || retry.Chat.Status != "closed" {
		t.Fatalf("retry after close = %+v", retry)
	}
	different := send(t, base, "job", "alice", []string{"bob"}, "other", "k")
	if different.Outcome != OutcomeRefused || different.Reason != ReasonKeyConflict {
		t.Fatalf("conflict after close = %+v", different)
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 3 || (*read.Messages)[2].Body != "more" {
		t.Fatalf("transcript len = %d", messageLen(read))
	}
	list := mustPost(t, base, PathList, map[string]any{})
	if list.Chats == nil || (*list.Chats)[0].Status != "closed" {
		t.Fatalf("list = %+v", list.Chats)
	}

	// Close does not finish a blocked wait. A later matching send does.
	base2, _, _, _ := startServer(t, Options{OnBlock: func(string, string) { blocked <- struct{}{} }})
	create(t, base2, "job")
	send(t, base2, "job", "alice", []string{"carol"}, "only", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan wire, 1)
	go func() {
		res, _, _, err := post(ctx, base2, PathWait, map[string]any{
			"chat": "job", "cursor": 0, "name": "bob", "deadline": "5s",
		})
		if err != nil {
			res.Outcome = err.Error()
		}
		got <- res
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("did not block")
	}
	if res := mustPost(t, base2, PathClose, map[string]any{"chat": "job"}); res.Outcome != OutcomeOK {
		t.Fatal(res)
	}
	select {
	case res := <-got:
		t.Fatalf("close woke the waiter: %s", res.Outcome)
	case <-time.After(150 * time.Millisecond):
	}
	send(t, base2, "job", "alice", []string{"bob"}, "go", "2")
	select {
	case res := <-got:
		if res.Outcome != OutcomeOK || res.MatchSeq == nil || *res.MatchSeq != 2 || messageLen(res) != 2 {
			t.Fatalf("woke with %s match %v len %d", res.Outcome, res.MatchSeq, messageLen(res))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stayed blocked after send")
	}
}

func TestRestartPreservesStore(t *testing.T) {
	base, dir, st, stop := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"bob"}, "hello", "k")
	if res := mustPost(t, base, PathClose, map[string]any{"chat": "job"}); res.Outcome != OutcomeOK {
		t.Fatal(res)
	}
	stop()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	base, _ = serveStore(t, st2, Options{Logger: slog.New(slog.DiscardHandler)})
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 1 || (*read.Messages)[0].Body != "hello" {
		t.Fatalf("restart read = %+v", read.Messages)
	}
	list := mustPost(t, base, PathList, map[string]any{})
	if list.Chats == nil || (*list.Chats)[0].Status != "closed" {
		t.Fatalf("restart status = %+v", list.Chats)
	}
	// Nothing is still blocked in the new process. The cursor is caught up, so the deadline ends the wait.
	timed := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 1, "name": "bob", "deadline": "100ms"})
	if timed.Outcome != OutcomeTimeout {
		t.Fatalf("caught-up wait = %s", timed.Outcome)
	}
}

func TestDropWaitLeavesStore(t *testing.T) {
	blocked := make(chan struct{}, 1)
	base, _, _, _ := startServer(t, Options{OnBlock: func(string, string) { blocked <- struct{}{} }})
	create(t, base, "job")
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, _, err := post(ctx, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob"})
		errCh <- err
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("did not block")
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("dropped wait returned a response")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dropped wait did not return")
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 0 {
		t.Fatalf("drop changed the store: %d", messageLen(read))
	}
	send(t, base, "job", "alice", []string{"bob"}, "later", "k")
	got := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob", "deadline": "1s"})
	if got.Outcome != OutcomeOK || messageLen(got) != 1 {
		t.Fatalf("later wait = %s len %d", got.Outcome, messageLen(got))
	}
}

func TestUnavailableWritesNothing(t *testing.T) {
	base, dir, st, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"bob"}, "hello", "k")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	res := mustPost(t, base, PathSend, map[string]any{
		"chat": "job", "from": "alice", "to": []string{"bob"}, "body": "next", "txid": "n", "kind": "say",
	})
	if res.Outcome != OutcomeUnavailable || res.Reason != ReasonUnavailable || res.Message != nil {
		t.Fatalf("unavailable = %+v", res)
	}
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	_, msgs, err := st2.Transcript(context.Background(), "job", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Body != "hello" {
		t.Fatalf("transcript after unavailable = %+v", msgs)
	}
}

func TestAllWakesOthersNotSender(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"all"}, "hey", "k")
	bob := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bob", "deadline": "1s"})
	if bob.Outcome != OutcomeOK || messageLen(bob) != 1 {
		t.Fatalf("bob = %s", bob.Outcome)
	}
	alice := mustPost(t, base, PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "alice", "deadline": "100ms"})
	if alice.Outcome != OutcomeTimeout {
		t.Fatalf("sender woken: %s", alice.Outcome)
	}
}

func TestReadLimitAboveOneThousandIsRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"bob"}, "one", "1")
	over := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": MaxReadLimit + 1})
	if over.Outcome != OutcomeRefused || over.Reason != ReasonLimitCap || over.Messages != nil {
		t.Fatalf("limit 1001 = %+v", over)
	}
	huge := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": int64(1) << 62})
	if huge.Outcome != OutcomeRefused || huge.Reason != ReasonLimitCap {
		t.Fatalf("huge limit = %+v", huge)
	}
	capped := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": MaxReadLimit})
	if capped.Outcome != OutcomeOK || capped.Messages == nil || len(*capped.Messages) != 1 {
		t.Fatalf("limit 1000 = %+v", capped)
	}
	if !strings.Contains(ReasonLimitCap, strconv.Itoa(MaxReadLimit)) {
		t.Fatalf("reason %q does not state %d", ReasonLimitCap, MaxReadLimit)
	}
}

func TestReadMoreIsTrueOnlyWhenAFurtherMatchFollowsAFullPage(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	send(t, base, "job", "alice", []string{"bob"}, "one", "1")
	send(t, base, "job", "alice", []string{"bob"}, "two", "2")
	send(t, base, "job", "alice", []string{"carol"}, "side", "3")
	send(t, base, "job", "alice", []string{"bob"}, "three", "4")
	send(t, base, "job", "alice", []string{"carol"}, "tail", "5")
	mustPost(t, base, PathSend, map[string]any{"chat": "job", "from": "alice", "to": []string{"carol"}, "body": "end", "txid": "6", "kind": "done"})
	cases := []struct {
		name string
		body map[string]any
		seqs []int64
		more bool
	}{
		{"full page with a match after", map[string]any{"cursor": 0, "limit": 2}, []int64{1, 2}, true},
		{"short page at the end", map[string]any{"cursor": 3, "limit": 10}, []int64{4, 5, 6}, false},
		{"exactly full page at the end", map[string]any{"cursor": 3, "limit": 3}, []int64{4, 5, 6}, false},
		{"named full page with a match after", map[string]any{"cursor": 0, "limit": 2, "name": "bob"}, []int64{1, 2}, true},
		{"named full page with only other messages after", map[string]any{"cursor": 0, "limit": 3, "name": "bob"}, []int64{1, 2, 4}, false},
		{"kinds full page with only other kinds after", map[string]any{"cursor": 3, "limit": 2, "kinds": []string{"say"}}, []int64{4, 5}, false},
		{"kinds full page with a match after", map[string]any{"cursor": 0, "limit": 4, "kinds": []string{"say"}}, []int64{1, 2, 3, 4}, true},
		{"kinds page with no match", map[string]any{"cursor": 0, "limit": 1, "kinds": []string{"ask"}}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.body["chat"] = "job"
			res, raw := mustRaw(t, base, PathRead, tc.body)
			if res.Outcome != OutcomeOK || res.Messages == nil || res.More == nil {
				t.Fatalf("read = %s", raw)
			}
			var seqs []int64
			for _, m := range *res.Messages {
				seqs = append(seqs, m.Seq)
			}
			if !slices.Equal(seqs, tc.seqs) || *res.More != tc.more {
				t.Fatalf("seqs %v more %v, want %v more %v", seqs, *res.More, tc.seqs, tc.more)
			}
		})
	}
}

func TestUnknownOperation(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	res := mustPost(t, base, "/nope", map[string]any{})
	if res.Outcome != OutcomeRefused || res.Reason != ReasonUnknownOp {
		t.Fatalf("unknown = %+v", res)
	}
}

func TestOldSendAndJoinRoutesAreUnknownOperations(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	mustPost(t, base, PathCreate, map[string]any{"name": "job", "seat": "alpha", "roster": rosterNames("alpha")})
	conduct(t, base, "job")
	if res := mustPost(t, base, PathMember, map[string]any{"chat": "job", "name": "alpha", "status": "launched", "holder": testHolder}); res.Outcome != OutcomeOK {
		t.Fatalf("launch %+v", res)
	}
	for _, path := range []string{"/publish", "/register"} {
		res := mustPost(t, base, path, map[string]any{"conversation": "job", "chat": "job", "from": "alice", "name": "alpha", "to": []string{}, "body": "x", "txid": "1", "kind": "say"})
		if res.Outcome != OutcomeRefused || res.Reason != ReasonUnknownOp {
			t.Fatalf("%s = %+v", path, res)
		}
	}
	if res := send(t, base, "job", "alice", nil, "x", "1"); res.Outcome != OutcomeOK || res.Message == nil {
		t.Fatalf("send %+v", res)
	}
	if res := mustPost(t, base, PathJoin, map[string]any{"chat": "job", "name": "alpha"}); res.Outcome != OutcomeOK || res.Member == nil || res.Member.Status != store.MemberJoined {
		t.Fatalf("join %+v", res)
	}
}

func TestRefusedEdges(t *testing.T) {
	base, _, _, _ := startServer(t, Options{})
	create(t, base, "job")
	cases := []struct {
		name   string
		path   string
		body   any
		reason string
	}{
		{"negative read cursor", PathRead, map[string]any{"chat": "job", "cursor": -1, "limit": 1}, ReasonCursorRange},
		{"negative wait cursor", PathWait, map[string]any{"chat": "job", "cursor": -1}, ReasonCursorRange},
		{"negative deadline", PathWait, map[string]any{"chat": "job", "cursor": 0, "deadline": "-1s"}, ReasonDeadline},
		{"bad deadline", PathWait, map[string]any{"chat": "job", "cursor": 0, "deadline": "tomorrow"}, ReasonDeadline},
		{"bad wait name", PathWait, map[string]any{"chat": "job", "cursor": 0, "name": "bad name"}, ReasonBadName},
		{"bad read name", PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 1, "name": "bad name"}, ReasonBadName},
		{"empty wait name", PathWait, map[string]any{"chat": "job", "cursor": 0, "name": ""}, ReasonBadName},
		{"empty read name", PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 1, "name": ""}, ReasonBadName},
		{"bad wait chat", PathWait, map[string]any{"chat": "bad name", "cursor": 0}, ReasonBadChat},
		{"bad read chat", PathRead, map[string]any{"chat": "bad name", "cursor": 0, "limit": 1}, ReasonBadChat},
		{"bad close chat", PathClose, map[string]any{"chat": "bad name"}, ReasonBadChat},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			res := mustPost(t, base, tt.path, tt.body)
			if res.Outcome != OutcomeRefused || res.Reason != tt.reason {
				t.Fatalf("outcome=%s reason=%s", res.Outcome, res.Reason)
			}
		})
	}
}

func TestOversizedRequestIsRefused(t *testing.T) {
	base, _, _, _ := startServer(t, Options{MaxBody: 32})
	create(t, base, "job")
	raw := append([]byte(`{"chat":"job","from":"alice","to":[],"body":"ok","txid":"k","pad":"`), bytes.Repeat([]byte("x"), int(requestLimit(32)))...)
	raw = append(raw, '"', '}')
	res := mustPost(t, base, PathSend, raw)
	if res.Outcome != OutcomeRefused || res.Reason != ReasonRequestSize {
		t.Fatalf("outcome=%s reason=%s", res.Outcome, res.Reason)
	}
	read := mustPost(t, base, PathRead, map[string]any{"chat": "job", "cursor": 0, "limit": 10})
	if messageLen(read) != 0 {
		t.Fatalf("transcript len = %d", messageLen(read))
	}
}

func messageLen(res wire) int {
	if res.Messages == nil {
		return 0
	}
	return len(*res.Messages)
}
