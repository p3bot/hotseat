// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
	"github.com/p3bot/hotseat/internal/store"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hotseat-run-fake")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeBin = filepath.Join(dir, "fake")
	cmd := exec.Command("go", "build", "-o", fakeBin, "github.com/p3bot/hotseat/internal/run/fake")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build fake: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type call struct {
	Time  string   `json:"time"`
	Kind  string   `json:"kind"`
	Argv  []string `json:"argv"`
	Dir   string   `json:"dir"`
	Stdin string   `json:"stdin"`
	// Env is a launch's environment.
	Env environ `json:"env"`
}

type harness struct {
	t    *testing.T
	addr string
	// token is the bus token, or empty for a bus that requires none.
	token string
	dir   string
	plan  planFile
	// pace is the timing of runs from this harness.
	pace pace
	// engines maps a chat to the holder of an engine a test built by hand, which holds its lease.
	engines map[string]string
}

type planFile struct {
	ID       string          `json:"id"`
	IDExit   int             `json:"idExit"`
	IDStderr string          `json:"idStderr"`
	Body     string          `json:"body"`
	BodyExit int             `json:"bodyExit"`
	DenyPerm map[string]bool `json:"denyPerm,omitempty"`
	// MinMembers is the min_members output, newline included. Empty is a task that omits it.
	MinMembers string              `json:"minMembers,omitempty"`
	Locator    map[string]textFile `json:"locator,omitempty"`
	Launch     map[string]runFile  `json:"launch,omitempty"`
	Scopes     string              `json:"scopes"`
	TkExit     int                 `json:"tkExit"`
	TkStderr   string              `json:"tkStderr"`
	IDNotice   string              `json:"idNotice,omitempty"`
	TkNotice   string              `json:"tkNotice,omitempty"`
}

type textFile struct {
	Out    string `json:"out"`
	Stderr string `json:"stderr,omitempty"`
	Exit   int    `json:"exit"`
}

type runFile struct {
	Exit   int        `json:"exit"`
	ExitOn string     `json:"exitOn,omitempty"`
	Sleep  string     `json:"sleep"`
	JSON   string     `json:"json"`
	Stderr string     `json:"stderr,omitempty"`
	Join   bool       `json:"join"`
	Steps  []stepFile `json:"steps,omitempty"`
}

// stepFile is one scripted launch. The first unused step whose On text is in the prompt runs.
type stepFile struct {
	On    string        `json:"on"`
	Send  []messageFile `json:"send,omitempty"`
	Sleep string        `json:"sleep,omitempty"`
	Exit  int           `json:"exit,omitempty"`
}

type messageFile struct {
	Kind string   `json:"kind"`
	To   []string `json:"to"`
	Body string   `json:"body"`
	// Re is empty for none, "$re" for the --re value the prompt gives, "$line:key" for that prompt line, or a seq.
	Re string `json:"re,omitempty"`
	// Attributes fill "$line:key" as Re does, and "$each:key" sends one attribute for each field of that prompt line.
	Attributes []client.Attribute `json:"attributes,omitempty"`
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessClock(t, nil)
}

func newHarnessClock(t *testing.T, clock func() time.Time) *harness {
	t.Helper()
	return newHarnessWith(t, clock, "")
}

// newHarnessWith is a harness whose bus runs on clock and, when token is set, requires that token.
func newHarnessWith(t *testing.T, clock func() time.Time, token string) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- bus.Serve(ctx, ln, st, bus.Options{
			Logger: slog.New(slog.DiscardHandler),
			Clock:  clock,
			Token:  token,
		})
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-errCh
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	h := &harness{
		t:     t,
		addr:  ln.Addr().String(),
		token: token,
		dir:   dir,
		pace:  testPace(),
		plan: planFile{
			ID:     "tasks:hotseat/review/ticket",
			Body:   "Review the ticket.\n",
			Scopes: "foo\t/tmp/tickets\t" + filepath.Join(dir, "code") + "\ttk-driven\n",
		},
	}
	if err := os.Mkdir(filepath.Join(dir, "code"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOTSEAT_FAKE_DIR", dir)
	return h
}

// testPace renews often, so a test that moves the bus clock sees a renewal soon after.
func testPace() pace {
	p := defaultPace()
	p.renew = 50 * time.Millisecond
	return p
}

// seedHolder is the conductor an earlier run process was when it wrote what a test seeds.
const seedHolder = "seed-conductor"

// conduct holds the chat name's lease as seedHolder while writes run, as an earlier run process did,
// and releases it, so the run under test acquires at once. On a chat a hand-built
// engine holds, the writes run as that engine.
func (h *harness) conduct(name string, writes func(holder string)) {
	h.t.Helper()
	if holder, ok := h.engines[name]; ok {
		writes(holder)
		return
	}
	if res := h.leaseAs(name, bus.LeaseAcquire, seedHolder); res.Outcome != bus.OutcomeOK {
		h.t.Fatalf("lease acquire %s: %s", name, res.Reason)
	}
	writes(seedHolder)
	h.leaseAs(name, bus.LeaseRelease, seedHolder)
}

// engineLease acquires the chat name's lease for an engine a test builds by hand, and returns the holder to give it.
// The lease is released at cleanup.
func (h *harness) engineLease(name string) string {
	h.t.Helper()
	const holder = "test-engine"
	if res := h.leaseAs(name, bus.LeaseAcquire, holder); res.Outcome != bus.OutcomeOK {
		h.t.Fatalf("lease acquire %s: %s", name, res.Reason)
	}
	if h.engines == nil {
		h.engines = make(map[string]string)
	}
	h.engines[name] = holder
	h.t.Cleanup(func() {
		delete(h.engines, name)
		h.leaseAs(name, bus.LeaseRelease, holder)
	})
	return holder
}

func (h *harness) leaseAs(name, op, holder string) client.Result {
	h.t.Helper()
	res := h.do("lease", client.LeaseRequest{Chat: name, Lease: op, Holder: holder})
	if op != bus.LeaseAcquire && res.Outcome != bus.OutcomeOK {
		h.t.Fatalf("lease %s %s: %s", op, name, res.Reason)
	}
	return res
}

// setMember writes name's status, and its pid with the start token read now when pid is set, as an earlier run process did.
func (h *harness) setMember(chat, name, status string, pid *int64) client.Result {
	h.t.Helper()
	start := ""
	if pid != nil {
		start, _ = startToken(int(*pid))
	}
	return h.setMemberProc(chat, name, status, pid, start)
}

// setMemberProc writes name's status, pid, and start token as given.
func (h *harness) setMemberProc(chat, name, status string, pid *int64, start string) client.Result {
	h.t.Helper()
	var res client.Result
	h.conduct(chat, func(holder string) {
		res = h.do("member", client.MemberRequest{Chat: chat, Name: name, Status: &status, PID: pid, Start: start, Holder: holder})
	})
	return res
}

// setSession stores name's session id, as an earlier run process did.
func (h *harness) setSession(chat, name, session string) {
	h.t.Helper()
	h.conduct(chat, func(holder string) {
		if res := h.do("session", client.SessionRequest{Chat: chat, Name: &name, Session: &session, Holder: holder}); res.Outcome != bus.OutcomeOK {
			h.t.Fatalf("session %s: %s", name, res.Reason)
		}
	})
}

func (h *harness) save() {
	h.t.Helper()
	raw, err := json.Marshal(h.plan)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "plan.json"), raw, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// runArgs is one test run: Continue on Chat when it is set, else New with Setup.
type runArgs struct {
	Config
	Setup
	Chat string
}

func (h *harness) base() runArgs {
	return runArgs{
		Config: Config{
			Address:    h.addr,
			Dir:        h.dir,
			StartBin:   fakeBin,
			TkBin:      fakeBin,
			Timeout:    5 * time.Second,
			TimeoutSet: true,
			Verbose:    true,
			Clock:      fixedClock,
		},
		Setup: Setup{
			Task:       "review/ticket",
			Agents:     agentsOf("alpha", "bravo"),
			Seat:       "alpha",
			Ticket:     "foo-x234",
			Permission: DefaultPermission,
		},
	}
}

// continuing is base continuing chat name from what it stores.
func (h *harness) continuing(name string) runArgs {
	return runArgs{Config: h.base().Config, Chat: name}
}

// testModels is the module and model each test roster name launches with, so a stored roster and a passed one agree.
var testModels = map[string][2]string{
	"alpha":   {"hotseat/grok", "g1"},
	"bravo":   {"hotseat/claude", "c1"},
	"charlie": {"hotseat/grok", "g2"},
}

func testEntry(name string) client.RosterEntry {
	m, ok := testModels[name]
	if !ok {
		m = [2]string{"hotseat/grok", "m"}
	}
	return client.RosterEntry{Name: name, Module: m[0], Model: m[1]}
}

// agentsOf is the --agents value for names.
func agentsOf(names ...string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = testEntry(n).String()
	}
	return strings.Join(parts, " ")
}

// seeded is the stored roster run new would write for names.
func seeded(names ...string) []client.RosterEntry {
	out := make([]client.RosterEntry, len(names))
	for i, n := range names {
		out[i] = testEntry(n)
	}
	return out
}

// fixedClock stops time for run, so every result block ends elapsed: 0s.
func fixedClock() time.Time {
	return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
}

func (h *harness) run(ctx context.Context, cfg runArgs) (*recorder, string, error) {
	h.t.Helper()
	h.save()
	out := &recorder{}
	var stderr bytes.Buffer
	err := cfg.execute(ctx, h.pace, out, &stderr)
	return out, stderr.String(), err
}

// execute runs a as New or Continue would, with pace p.
func (a runArgs) execute(ctx context.Context, p pace, report Reporter, stderr io.Writer) error {
	act := func(e *engine) error { return e.createChat(a.Setup) }
	if a.Chat != "" {
		act = func(e *engine) error { return e.continueChat(a.Chat) }
	}
	return executePaced(ctx, a.Config, p, report, stderr, act)
}

// recorder is a Reporter that keeps what a run reported. A test may read it while the run goes.
type recorder struct {
	mu     sync.Mutex
	unheld bool
	header *Header
	result *Result
}

func (r *recorder) Unheld() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unheld = true
}

func (r *recorder) Header(h Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.header = &h
}

func (r *recorder) Result(res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result = &res
}

// silent reports a run that reported nothing, as one that stopped before its chat was bound.
func (r *recorder) silent() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.unheld && r.header == nil && r.result == nil
}

// onlyUnheld reports a run that reported Unheld and nothing else.
func (r *recorder) onlyUnheld() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unheld && r.header == nil && r.result == nil
}

// held reports whether the header was reported.
func (r *recorder) held() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.header != nil
}

// outcome is the reported outcome: the result's, error for Unheld, or empty for neither.
func (r *recorder) outcome() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.result != nil:
		return r.result.Outcome
	case r.unheld:
		return outcomeError
	}
	return ""
}

// endedBy reports an error stop of class.
func (r *recorder) endedBy(class string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result != nil && r.result.StopClass == class && r.result.Outcome == outcomeError
}

// stop is the reported stop result, or nil.
func (r *recorder) stop() *StopResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.result == nil {
		return nil
	}
	return r.result.Stop
}

// stopIs reports a stop result naming done with exactly unsettled and unfixed.
func (r *recorder) stopIs(done int64, unsettled, unfixed []int64) bool {
	s := r.stop()
	return s != nil && s.Done == done && slices.Equal(s.Unsettled, unsettled) && slices.Equal(s.Unfixed, unfixed)
}

func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("unheld %v header %+v result %+v stop %+v", r.unheld, r.header, r.result, stopOf(r.result))
}

func stopOf(res *Result) *StopResult {
	if res == nil {
		return nil
	}
	return res.Stop
}

func (h *harness) calls() []call {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "calls.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		h.t.Fatal(err)
	}
	var out []call
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		var c call
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			continue
		}
		out = append(out, c)
	}
	return out
}

func (h *harness) do(op string, body any) client.Result {
	h.t.Helper()
	res, err := client.Do(context.Background(), h.addr, op, h.token, body)
	if err != nil {
		h.t.Fatal(err)
	}
	return res
}

var txSeq atomic.Int64

func (h *harness) send(name, from, kind, body string, to []string, attrs ...client.Attribute) client.Message {
	h.t.Helper()
	res := h.do("send", client.SendRequest{
		Chat:       name,
		From:       from,
		To:         to,
		Body:       body,
		TxID:       fmt.Sprintf("t%d", txSeq.Add(1)),
		Kind:       kind,
		Attributes: attrs,
	})
	if res.Outcome != bus.OutcomeOK || res.Message == nil {
		h.t.Fatalf("send %s: %s", kind, res.Reason)
	}
	return *res.Message
}

func (h *harness) messages(name string) []client.Message {
	h.t.Helper()
	all := []client.Message{}
	var cursor int64
	for {
		res := h.do("read", client.ReadRequest{Chat: name, Cursor: cursor, Limit: bus.MaxReadLimit})
		if res.Outcome != bus.OutcomeOK || res.Messages == nil || res.More == nil {
			h.t.Fatalf("read %s", res.Reason)
		}
		all = append(all, *res.Messages...)
		if !*res.More {
			return all
		}
		cursor = all[len(all)-1].Seq
	}
}

func (h *harness) chat(name string) (client.Chat, bool) {
	h.t.Helper()
	res := h.do("list", struct{}{})
	if res.Outcome != bus.OutcomeOK || res.Chats == nil {
		h.t.Fatalf("list %s", res.Reason)
	}
	for _, c := range *res.Chats {
		if c.Name == name {
			return c, true
		}
	}
	return client.Chat{}, false
}

func (h *harness) only() client.Chat {
	h.t.Helper()
	res := h.do("list", struct{}{})
	if res.Outcome != bus.OutcomeOK || res.Chats == nil || len(*res.Chats) != 1 {
		h.t.Fatalf("chats %+v %s", res.Chats, res.Reason)
	}
	return (*res.Chats)[0]
}

func (h *harness) member(chat, name string) client.Member {
	h.t.Helper()
	res := h.do("member", client.MemberRequest{Chat: chat, Name: name})
	if res.Outcome != bus.OutcomeOK || res.Member == nil {
		h.t.Fatalf("member %s %s", name, res.Reason)
	}
	return *res.Member
}

func (h *harness) hold(name string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Join(h.dir, "hold"), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "hold", name), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) release(name string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.dir, "hold", name)); err != nil {
		h.t.Fatal(err)
	}
}

// awaitJoined waits until name has a joined time and returns its row.
// A seat that fails before its backup joins finds no backup and halts the run.
func (h *harness) awaitJoined(chat, name string) client.Member {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do("member", client.MemberRequest{Chat: chat, Name: name})
		if res.Member != nil && res.Member.Joined != "" {
			return *res.Member
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("%s did not join", name)
	return client.Member{}
}

// awaitRelaunchEnd waits until the member in boot has been launched again and that launch has ended, and returns the row.
// The pid moves only at the relaunch's running write, so a later status is that launch's and not the boot's.
func (h *harness) awaitRelaunchEnd(name string, boot client.Member) client.Member {
	h.t.Helper()
	if boot.PID == nil {
		h.t.Fatalf("%s has no boot pid", boot.Name)
	}
	var row client.Member
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		row = h.member(name, boot.Name)
		if row.PID != nil && *row.PID != *boot.PID && row.Status != statusRunning {
			return row
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("%s relaunch did not end: %s", boot.Name, row.Status)
	return row
}

// lockedBuffer is safe for a test to read while New or Continue writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func launches(calls []call, name string) []call {
	var out []call
	for _, c := range calls {
		if c.Kind == "launch" && strings.Contains(c.Stdin, "You are "+name+" ") {
			out = append(out, c)
		}
	}
	return out
}

func ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 20*time.Second)
}

func TestRunCreatesNamedChatAndSendsInstructions(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{"alpha": {Join: true}, "bravo": {Join: true}}
	cfg := h.base()
	cfg.Prompts = "tasks:hotseat/review/extra"
	cfg.Instructions = "focus on the migration"
	cfg.Seat = ""
	cfg.Agents = "bravo=hotseat/claude:c1 alpha=hotseat/grok:g1"
	cctx, cancel := ctx()
	defer cancel()
	done := make(chan error, 1)
	var out *recorder
	go func() {
		var err error
		out, _, err = h.run(cctx, cfg)
		done <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	var chat client.Chat
	for time.Now().Before(deadline) {
		if c, ok := h.chat("foo-x234-review-ticket"); ok {
			chat = c
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if chat.Name == "" {
		t.Fatal(out, h.calls())
	}
	h.send(chat.Name, "alpha", "done", "finished", nil)
	if err := <-done; err != nil {
		t.Fatal(err, out)
	}
	if chat.Task != "tasks:hotseat/review/ticket" || chat.Ticket != "foo-x234" || chat.Seat != "alpha" {
		t.Fatalf("binding %+v", chat)
	}
	if chat.Directory != filepath.Join(h.dir, "code") {
		t.Fatalf("directory %s", chat.Directory)
	}
	msgs := h.messages(chat.Name)
	var instructions []client.Message
	for _, m := range msgs {
		if m.Kind == kindInstructions {
			instructions = append(instructions, m)
		}
	}
	if len(instructions) != 1 || instructions[0].From != "owner" || instructions[0].TxID != "instructions" {
		t.Fatalf("instructions %+v", instructions)
	}
	if !sameStrings(instructions[0].To, []string{"bravo", "alpha"}) {
		t.Fatalf("to %v", instructions[0].To)
	}
	if !strings.Contains(instructions[0].Body, "Review the ticket.\n\nseat: alpha\nticket: foo-x234\nprompts:\n- tasks:hotseat/review/extra\ncustom:\nfocus on the migration\n") {
		t.Fatalf("body %q", instructions[0].Body)
	}
	for _, c := range launches(h.calls(), "alpha") {
		if c.Dir != chat.Directory {
			t.Fatalf("cwd %s", c.Dir)
		}
	}
	if h := out.header; h == nil || h.Chat != "foo-x234-review-ticket" || out.outcome() != "done" {
		t.Fatalf("out %s", out)
	}
}

func TestSecondRunMintsOneCodeAndDoesNotSendIntoTheFirst(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cctx, cancel := ctx()
	defer cancel()
	go func() {
		_, _, _ = h.run(cctx, cfg)
	}()
	deadline := time.Now().Add(8 * time.Second)
	// The chat exists before its instructions do, and a cancel between the two leaves none.
	for time.Now().Before(deadline) {
		if _, ok := h.chat("foo-x234-review-ticket"); ok && len(h.messages("foo-x234-review-ticket")) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send("foo-x234-review-ticket", "alpha", "done", "finished", nil)
	cancel()
	time.Sleep(50 * time.Millisecond)
	h2 := newHarness(t)
	h2.plan = h.plan
	cfg2 := h2.base()
	cfg2.Address = h.addr
	c2, cancel2 := ctx()
	defer cancel2()
	go func() {
		_, _, _ = h2.run(c2, cfg2)
	}()
	var second client.Chat
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do("list", struct{}{})
		if res.Chats != nil {
			for _, c := range *res.Chats {
				if strings.HasPrefix(c.Name, "foo-x234-review-ticket-") && c.Name != "foo-x234-review-ticket" {
					second = c
				}
			}
		}
		if second.Name != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if second.Name == "" {
		t.Fatal("no coded chat")
	}
	code := strings.TrimPrefix(second.Name, "foo-x234-review-ticket-")
	if len(code) != 4 || strings.Contains(code, "-") || !strings.ContainsRune(LetterAlphabet, rune(code[0])) {
		t.Fatalf("code %q", code)
	}
	h.send(second.Name, "alpha", "done", "finished", nil)
	cancel2()
	n := 0
	for _, m := range h.messages("foo-x234-review-ticket") {
		if m.Kind == kindInstructions {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("first instructions %d", n)
	}
}

func TestOversizeBodyUppercaseAndMissingModuleCreateNothing(t *testing.T) {
	h := newHarness(t)
	h.plan.Body = strings.Repeat("a", bus.DefaultMaxBody)
	cfg := h.base()
	_, stderr, err := h.run(context.Background(), cfg)
	if err == nil {
		t.Fatal("oversize created")
	}
	if _, ok := h.chat("foo-x234-review-ticket"); ok {
		t.Fatal("chat exists")
	}
	_ = stderr

	h.plan.Body = "Review\n"
	cfg.Agents = "Alpha=hotseat/grok:g1"
	_, _, err = h.run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "lowercase") {
		t.Fatal(err)
	}
	if h.onlyExists() {
		t.Fatal("uppercase created a chat")
	}

	h.plan.IDExit = 1
	h.plan.IDStderr = "matches:\n  tasks:review/ticket\n  tasks:review/other\n"
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1"
	_, stderr, err = h.run(context.Background(), cfg)
	if err == nil || strings.Count(err.Error(), "tasks:review/other") != 1 || strings.Contains(stderr, "tasks:review/other") {
		t.Fatalf("err %v stderr %s", err, stderr)
	}
	if h.onlyExists() {
		t.Fatal("missing module created a chat")
	}

	h.plan.IDExit = 0
	h.plan.ID = "tasks:" + strings.Repeat("b", 65)
	_, _, err = h.run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "64") {
		t.Fatal(err)
	}
	if h.onlyExists() {
		t.Fatal("long name created a chat")
	}
}

func (h *harness) onlyExists() bool {
	res := h.do("list", struct{}{})
	return res.Chats != nil && len(*res.Chats) > 0
}

func TestContinueRebuildsMissingInstructionsFromTheStoredSetup(t *testing.T) {
	h := newHarness(t)
	work := t.TempDir()
	created := h.do("create", client.CreateRequest{
		Name: "review-ticket-foo-x234", Task: "tasks:hotseat/review/ticket", Ticket: "foo-x234",
		Seat: "alpha", Directory: filepath.Join(h.dir, "code"), Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if created.Outcome != bus.OutcomeOK {
		t.Fatal(created.Reason)
	}
	cfg := h.continuing("review-ticket-foo-x234")
	cfg.Dir = work
	cctx, cancel := ctx()
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		done <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		msgs := h.messages("review-ticket-foo-x234")
		if len(msgs) > 0 && msgs[0].Kind == kindInstructions && strings.Contains(msgs[0].Body, "seat: alpha\nticket: foo-x234\n") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send("review-ticket-foo-x234", "alpha", "done", "finished", nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, c := range h.calls() {
		if c.Kind == "tk" {
			t.Fatal("continue looked up the code-root")
		}
		if c.Kind == "launch" && c.Dir != filepath.Join(h.dir, "code") {
			t.Fatalf("launch dir %s", c.Dir)
		}
	}
	if n := countKind(h.messages("review-ticket-foo-x234"), kindInstructions); n != 1 {
		t.Fatalf("instructions %d", n)
	}
}

func TestContinueOfAMissingChatIsRefusedAndCreatesNothing(t *testing.T) {
	h := newHarness(t)
	out, _, err := h.run(context.Background(), h.continuing("missing"))
	if err == nil || !strings.Contains(err.Error(), "chat missing does not exist") || !out.silent() {
		t.Fatalf("err %v out %q", err, out)
	}
	if h.onlyExists() || h.launchCount() != 0 {
		t.Fatal("created or launched")
	}
}

func TestContinueRefusesAnIncompleteSetupBeforeTheLeaseAndWritesNothing(t *testing.T) {
	full := client.CreateRequest{
		Task: "tasks:hotseat/review/ticket", Seat: "alpha", Directory: "/",
		Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	}
	for _, tc := range []struct {
		name    string
		edit    func(*client.CreateRequest)
		missing string
	}{
		{"chat create", func(r *client.CreateRequest) { *r = client.CreateRequest{} }, "no task; no seat; no roster; no permission"},
		{"no task", func(r *client.CreateRequest) { r.Task = "" }, "no task"},
		{"names only", func(r *client.CreateRequest) {
			r.Roster = []client.RosterEntry{{Name: "alpha"}, {Name: "bravo", Module: "hotseat/claude", Model: "c1"}}
		}, "no module and model for alpha"},
		{"no module", func(r *client.CreateRequest) { r.Roster[1].Module = "" }, "no module for bravo"},
		{"no model", func(r *client.CreateRequest) { r.Roster[1].Model = "" }, "no model for bravo"},
		{"no permission", func(r *client.CreateRequest) { r.Permission = "" }, "no permission"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			req := full
			req.Roster = seeded("alpha", "bravo")
			tc.edit(&req)
			req.Name = "job"
			if res := h.do("create", req); res.Outcome != bus.OutcomeOK {
				t.Fatal(res.Reason)
			}
			// Another conductor holds the lease, so a continuation that tried to acquire would wait and report unheld.
			h.leaseAs("job", bus.LeaseAcquire, seedHolder)
			defer h.leaseAs("job", bus.LeaseRelease, seedHolder)
			began := time.Now()
			out, stderr, err := h.run(context.Background(), h.continuing("job"))
			if err == nil || !strings.Contains(err.Error(), "chat job has an incomplete setup: "+tc.missing) || !out.silent() || stderr != "" {
				t.Fatalf("err %v out %q stderr %q", err, out, stderr)
			}
			if time.Since(began) > 2*time.Second || len(h.messages("job")) != 0 || h.launchCount() != 0 {
				t.Fatalf("waited %s, messages %+v, calls %+v", time.Since(began), h.messages("job"), h.calls())
			}
		})
	}
}

func TestFirstLaunchHasNoResumeAndLaterLaunchReusesIt(t *testing.T) {
	h := newHarness(t)
	h.plan.Locator = map[string]textFile{
		"hotseat/grok":   {Out: "sessionId\n"},
		"hotseat/claude": {Out: "session_id\n"},
	}
	h.plan.Launch = map[string]runFile{
		"bravo": {JSON: `{"session_id":"sess-bravo"}`},
	}
	cfg := h.base()
	cfg.Ticket = ""
	cctx, cancel := ctx()
	defer cancel()
	go func() {
		_, _, _ = h.run(cctx, cfg)
	}()
	deadline := time.Now().Add(8 * time.Second)
	var name string
	for time.Now().Before(deadline) {
		res := h.do("list", struct{}{})
		if res.Chats != nil && len(*res.Chats) == 1 {
			mem := h.do("member", client.MemberRequest{Chat: (*res.Chats)[0].Name, Name: "bravo"})
			if mem.Member != nil && mem.Member.Status == statusExited {
				name = (*res.Chats)[0].Name
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if name == "" {
		t.Fatal(h.calls())
	}
	chat, _ := h.chat(name)
	if chat.Directory != h.dir {
		t.Fatalf("directory %s", chat.Directory)
	}
	h.send(name, "alpha", "turn", "look", []string{"bravo"}, parallel)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "done", "finished", nil)
	cancel()
	bravo := launches(h.calls(), "bravo")
	if len(bravo) < 2 {
		t.Fatalf("launches %+v", bravo)
	}
	if strings.Contains(strings.Join(bravo[0].Argv, " "), "--resume=") {
		t.Fatalf("first argv %v", bravo[0].Argv)
	}
	joined := strings.Join(bravo[1].Argv, " ")
	if !strings.Contains(joined, "--resume=sess-bravo") || !strings.Contains(joined, "--agent") || !strings.Contains(joined, "hotseat/claude") || !strings.Contains(joined, "--model") || !strings.Contains(joined, "c1") || !strings.Contains(joined, "--role") || !strings.Contains(joined, "hotseat/member") || !strings.Contains(joined, "--permission") || !strings.Contains(joined, "auto") {
		t.Fatalf("argv %v", bravo[1].Argv)
	}
	if strings.Contains(bravo[1].Stdin, "sess-bravo") {
		t.Fatalf("prompt has session %s", bravo[1].Stdin)
	}
}

func TestMissingSessionIDTimesOutOneMember(t *testing.T) {
	missingSessionTimesOutOneMember(t, func(h *harness) {
		h.plan.Locator = map[string]textFile{
			"hotseat/grok": {Out: "sessionId\n\n"},
		}
	})
}

func TestMissingStartIsNotReportedAsAMissingPermission(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.StartBin = filepath.Join(h.dir, "missing-start")
	out, _, err := h.run(context.Background(), cfg)
	if err == nil || strings.Contains(err.Error(), "does not define permission") || !strings.Contains(err.Error(), "missing-start") {
		t.Fatal(err)
	}
	if !out.silent() {
		t.Fatalf("out %s", out)
	}
	if h.onlyExists() {
		t.Fatal("created")
	}
}

func TestPermissionRefusalCreatesNothing(t *testing.T) {
	h := newHarness(t)
	h.plan.DenyPerm = map[string]bool{"hotseat/grok": true}
	out, _, err := h.run(context.Background(), h.base())
	if err == nil || !strings.Contains(err.Error(), "hotseat/grok does not define permission auto") {
		t.Fatal(err)
	}
	if !out.silent() {
		t.Fatalf("out %s", out)
	}
	res := h.do("list", struct{}{})
	if res.Outcome != bus.OutcomeOK || (res.Chats != nil && len(*res.Chats) != 0) {
		t.Fatalf("list %+v %s", res.Chats, res.Reason)
	}
	if len(launches(h.calls(), "alpha")) != 0 || len(launches(h.calls(), "bravo")) != 0 {
		t.Fatalf("calls %+v", h.calls())
	}
}

func TestEmptyLocatorStdoutTimesOutOneMember(t *testing.T) {
	missingSessionTimesOutOneMember(t, func(h *harness) {
		h.plan.Locator = map[string]textFile{"hotseat/grok": {}}
	})
}

func TestLocatorCommandFailureTimesOutOneMember(t *testing.T) {
	missingSessionTimesOutOneMember(t, func(h *harness) {
		h.plan.Locator = map[string]textFile{"hotseat/grok": {Exit: 1}}
	})
}

func TestLocatorFailureTextIsShownOnce(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{
		"alpha": {JSON: `{"sessionId":"UNIQUEFRAGMENT"}`},
		"bravo": {Join: true},
	}
	h.plan.Locator = map[string]textFile{
		"hotseat/grok": {Stderr: "no such field\n", Exit: 1},
	}
	cfg := h.base()
	cfg.Ticket = ""
	h.hold("alpha")
	cctx, cancel := ctx()
	defer cancel()
	outCh := make(chan *recorder, 1)
	stderrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		outCh <- out
		stderrCh <- stderr
		errCh <- err
	}()
	name := h.waitName()
	boot := h.awaitJoined(name, "bravo")
	h.release("alpha")
	h.awaitRelaunchEnd(name, boot)
	if h.member(name, "alpha").Status != statusTimedOut {
		t.Fatalf("alpha %s", h.member(name, "alpha").Status)
	}
	h.send(name, "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	stderr := <-stderrCh
	if strings.Count(stderr, "no such field") != 1 || strings.Contains(out.String(), "no such field") {
		t.Fatalf("out %s\nstderr %s", out, stderr)
	}
	var errBody string
	for _, m := range h.messages(name) {
		if m.Kind == kindError {
			errBody += m.Body + "\n"
		}
	}
	if !strings.Contains(errBody, classMissingSession) || strings.Contains(errBody, "no such field") {
		t.Fatalf("error %q", errBody)
	}
}

func TestLaunchJSONWithoutAStringIDTimesOutOneMember(t *testing.T) {
	missingSessionTimesOutOneMember(t, func(h *harness) {
		h.plan.Launch["alpha"] = runFile{JSON: `{"sessionId":1,"note":"UNIQUEFRAGMENT"}`}
	})
}

func missingSessionTimesOutOneMember(t *testing.T, setup func(*harness)) {
	t.Helper()
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{
		"alpha": {JSON: `{"sessionId":"UNIQUEFRAGMENT"}`},
		"bravo": {Join: true},
	}
	setup(h)
	cfg := h.base()
	cfg.Ticket = ""
	h.hold("alpha")
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	name := h.waitName()
	boot := h.awaitJoined(name, "bravo")
	h.release("alpha")
	bravo := h.awaitRelaunchEnd(name, boot)
	if alpha := h.member(name, "alpha"); alpha.Status != statusTimedOut || bravo.Status != statusExited {
		t.Fatalf("alpha %s bravo %s", alpha.Status, bravo.Status)
	}
	var errBody string
	for _, m := range h.messages(name) {
		if m.Kind == kindError {
			errBody += m.Body + "\n"
		}
	}
	if !strings.Contains(errBody, "alpha") || !strings.Contains(errBody, classMissingSession) || strings.Contains(errBody, "UNIQUEFRAGMENT") {
		t.Fatalf("error %q", errBody)
	}
	h.send(name, "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
}

func TestMemberStderrIsShownAndSessionTextIsNot(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{
		"alpha": {Exit: 1, Sleep: "1s", JSON: `{"sessionId":"UNIQUEFRAGMENT"}`, Stderr: "model failed\n"},
		"bravo": {Join: true},
	}
	cfg := h.base()
	cfg.Ticket = ""
	h.hold("alpha")
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	outCh := make(chan *recorder, 1)
	stderrCh := make(chan string, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		outCh <- out
		stderrCh <- stderr
		errCh <- err
	}()
	name := h.waitName()
	boot := h.awaitJoined(name, "bravo")
	h.release("alpha")
	bravo := h.awaitRelaunchEnd(name, boot)
	if alpha := h.member(name, "alpha"); alpha.Status != statusTimedOut || bravo.Status != statusExited {
		t.Fatalf("alpha %s bravo %s", alpha.Status, bravo.Status)
	}
	var errBody string
	for _, m := range h.messages(name) {
		if m.Kind == kindError {
			errBody += m.Body + "\n"
		}
	}
	if !strings.Contains(errBody, "alpha") || !strings.Contains(errBody, classProcessExit) || strings.Contains(errBody, "model failed") || strings.Contains(errBody, "UNIQUEFRAGMENT") {
		t.Fatalf("error %q", errBody)
	}
	h.send(name, "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	stderr := <-stderrCh
	if !strings.Contains(stderr, "model failed") {
		t.Fatalf("stderr %q", stderr)
	}
	if strings.Contains(out.String(), "model failed") || strings.Contains(out.String(), "UNIQUEFRAGMENT") || strings.Contains(stderr, "UNIQUEFRAGMENT") {
		t.Fatalf("out %s\nstderr %s", out, stderr)
	}
}

func TestParallelSerialBadTurnAndAct(t *testing.T) {
	h := newHarness(t)
	h.hold("bravo")
	h.hold("charlie")
	h.plan.Launch = map[string]runFile{}
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	cctx, cancel := ctx()
	defer cancel()
	outCh := make(chan *recorder, 1)
	stderrCh := make(chan string, 1)
	go func() {
		out, stderr, _ := h.run(cctx, cfg)
		outCh <- out
		stderrCh <- stderr
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 1 && len(launches(h.calls(), "charlie")) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.release("bravo")
	h.release("charlie")
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.member(name, "bravo").Status == statusExited && h.member(name, "charlie").Status == statusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.hold("bravo")
	h.hold("charlie")
	h.send(name, "alpha", "turn", "review", []string{"charlie", "bravo"}, parallel)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 2 && len(launches(h.calls(), "charlie")) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(launches(h.calls(), "bravo")) < 2 || len(launches(h.calls(), "charlie")) < 2 {
		t.Fatalf("parallel launches not overlapping: %+v", h.calls())
	}
	h.release("bravo")
	h.release("charlie")
	h.hold("bravo")
	h.send(name, "alpha", "turn", "review", []string{"bravo", "charlie"}, serial)
	time.Sleep(200 * time.Millisecond)
	if len(launches(h.calls(), "charlie")) != 2 {
		t.Fatalf("serial started charlie early: %d", len(launches(h.calls(), "charlie")))
	}
	h.release("bravo")
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "charlie")) >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "turn", "nope", nil)
	h.send(name, "alpha", "act", "go", []string{"bravo"})
	h.send(name, "alpha", "turn", "rest", []string{"nobody", "bravo"}, parallel)
	deadline = time.Now().Add(8 * time.Second)
	var bad, act int
	for time.Now().Before(deadline) {
		bad, act = 0, 0
		for _, m := range h.messages(name) {
			if m.Kind == kindError && strings.Contains(m.Body, classBadTurn) {
				bad++
			}
			if m.Kind == "act" {
				act++
			}
		}
		if bad >= 2 && act == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "done", "finished", nil)
	out := <-outCh
	cancel()
	if bad < 2 || act != 1 {
		t.Fatalf("bad %d act %d", bad, act)
	}
	stderr := <-stderrCh
	if !strings.Contains(stderr, " event=turn ") || !strings.Contains(stderr, "mode=parallel to=\"charlie bravo\"") || out.outcome() != "done" {
		t.Fatalf("out %s\nstderr %s", out, stderr)
	}
	alpha := launches(h.calls(), "alpha")
	if len(alpha) < 2 {
		t.Fatalf("alpha launches %d", len(alpha))
	}
}

func TestFollowUpWaitsForBootstrapAndLimitSkipsIt(t *testing.T) {
	h := newHarness(t)
	h.hold("alpha")
	cfg := h.base()
	cfg.Ticket = ""
	cfg.Timeout = 300 * time.Millisecond
	cctx, cancel := ctx()
	defer cancel()
	go func() {
		_, _, _ = h.run(cctx, cfg)
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do("member", client.MemberRequest{Chat: name, Name: "bravo"})
		if res.Member != nil && res.Member.Status == statusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "turn", "review", []string{"bravo"}, serial)
	time.Sleep(150 * time.Millisecond)
	if len(launches(h.calls(), "alpha")) != 1 {
		t.Fatalf("follow-up overlapped bootstrap: %+v", launches(h.calls(), "alpha"))
	}
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if countBody(h.messages(name), classProcessLimit) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(launches(h.calls(), "alpha")) != 1 {
		t.Fatalf("follow-up launched %d", len(launches(h.calls(), "alpha")))
	}
	if countBody(h.messages(name), classProcessLimit) == 0 || countBody(h.messages(name), "alpha") == 0 {
		t.Fatalf("msgs %+v", h.messages(name))
	}
	cancel()
}

func TestBackupReadFailureStopsInsteadOfSkipping(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	e := &engine{
		root:   context.Background(),
		addr:   addr,
		name:   "kept",
		seat:   "alpha",
		roster: []agent{{name: "bravo"}, {name: "charlie"}},
	}
	name, err := e.backup()
	if err == nil || name != "" {
		t.Fatalf("name %q err %v", name, err)
	}
}

func TestTimeoutIsStoredWhenActingSeatReadFails(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	launched := statusLaunched
	wrote := h.setMember("kept", "bravo", launched, nil)
	if wrote.Outcome != bus.OutcomeOK {
		t.Fatal(wrote.Reason)
	}
	addr := h.proxy(func(w http.ResponseWriter, path string, body []byte) bool {
		if strings.HasSuffix(path, "/members") {
			http.Error(w, "read failed", http.StatusBadGateway)
			return true
		}
		return false
	})
	e := &engine{
		root:     context.Background(),
		addr:     addr,
		holder:   h.engineLease("kept"),
		name:     "kept",
		seat:     "alpha",
		roster:   []agent{{name: "alpha"}, {name: "bravo"}},
		status:   map[string]string{"alpha": statusTimedOut},
		reporter: discardReporter{},
		events:   newEventLog(nil),
		clock:    time.Now,
	}
	err := e.markTimeout("bravo", classProcessLimit)
	if err == nil {
		t.Fatal("read error was dropped")
	}
	if _, ok := e.takeHandoff(); ok {
		t.Fatal("handed off")
	}
	if h.member("kept", "bravo").Status != statusTimedOut {
		t.Fatalf("bravo %s", h.member("kept", "bravo").Status)
	}
	if countBody(h.messages("kept"), classProcessLimit) != 1 {
		t.Fatalf("msgs %+v", h.messages("kept"))
	}
}

// proxy forwards bus calls to the harness bus. intercept sees each call first and reports whether it answered it.
func (h *harness) proxy(intercept func(w http.ResponseWriter, path string, body []byte) bool) string {
	h.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if intercept(w, r.URL.Path, body) {
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://"+h.addr+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})}
	h.t.Cleanup(func() {
		_ = srv.Close()
	})
	go func() {
		_ = srv.Serve(ln)
	}()
	return ln.Addr().String()
}

func TestBackupSkipsAMissingRowAndUsesTheNextJoinedName(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo", "charlie"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	e := &engine{
		root:   context.Background(),
		addr:   h.addr,
		name:   "kept",
		seat:   "alpha",
		roster: []agent{{name: "alpha"}, {name: "bravo"}, {name: "charlie"}},
	}
	name, err := e.backup()
	if err != nil || name != "" {
		t.Fatalf("before join name %q err %v", name, err)
	}
	launched := statusLaunched
	wrote := h.setMember("kept", "charlie", launched, nil)
	if wrote.Outcome != bus.OutcomeOK {
		t.Fatal(wrote.Reason)
	}
	joined := h.do("join", client.JoinRequest{Chat: "kept", Name: "charlie"})
	if joined.Outcome != bus.OutcomeOK {
		t.Fatal(joined.Reason)
	}
	name, err = e.backup()
	if err != nil || name != "charlie" {
		t.Fatalf("name %q err %v", name, err)
	}
}

func TestNoBackupLeavesTheChatOpen(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{"alpha": {Exit: 1}}
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1"
	cfg.Ticket = ""
	out, _, err := h.run(context.Background(), cfg)
	if err == nil || out.outcome() != "error" {
		t.Fatalf("err %v out %s", err, out)
	}
	chat := h.only()
	if chat.Status == "closed" {
		t.Fatal("closed")
	}
	if countBody(h.messages(chat.Name), classNoBackup) == 0 {
		t.Fatalf("msgs %+v", h.messages(chat.Name))
	}
}

func TestDoneFromTrailerAfterTimeoutAndNotFromAnotherName(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{
		"alpha":   {Exit: 1, Sleep: "1s"},
		"bravo":   {Join: true},
		"charlie": {},
	}
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	h.hold("alpha")
	cctx, cancel := ctx()
	defer cancel()
	outCh := make(chan *recorder, 1)
	errCh := make(chan error, 1)
	go func() {
		out, _, err := h.run(cctx, cfg)
		outCh <- out
		errCh <- err
	}()
	name := h.waitName()
	h.awaitJoined(name, "bravo")
	h.release("alpha")
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do("member", client.MemberRequest{Chat: name, Name: "alpha"})
		if res.Outcome == bus.OutcomeOK && res.Member != nil && res.Member.Status == statusTimedOut {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "charlie", "done", "not me", nil)
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-errCh:
		t.Fatal("stopped on charlie", err)
	default:
	}
	h.send(name, "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	chat, _ := h.chat(name)
	if chat.Status != "closed" || out.outcome() != "done" {
		t.Fatalf("status %s out %s", chat.Status, out)
	}
	cancel()
}

func TestDoneFromTheBackupCloses(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	timed := statusTimedOut
	exited := statusExited
	h.setMember("kept", "alpha", launched, nil)
	h.setMember("kept", "alpha", timed, nil)
	h.setMember("kept", "bravo", launched, nil)
	h.do("join", client.JoinRequest{Chat: "kept", Name: "bravo"})
	h.setMember("kept", "bravo", exited, nil)
	h.send("kept", "bravo", "done", "yes", nil)
	cfg := h.continuing("kept")
	out, _, err := h.run(context.Background(), cfg)
	if err != nil || out.outcome() != "done" {
		t.Fatalf("err %v out %s", err, out)
	}
	chat, _ := h.chat("kept")
	if chat.Status != "closed" {
		t.Fatalf("status %s", chat.Status)
	}
	if len(launches(h.calls(), "bravo")) != 0 {
		t.Fatal("launched after done")
	}
}

func TestHandoffIsOnlyTheTimeoutFactAndFollowUpStillRuns(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{
		"alpha":   {Exit: 1, Sleep: "1s"},
		"bravo":   {Join: true, Exit: 1, ExitOn: "acting seat"},
		"charlie": {Join: true},
	}
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	h.hold("alpha")
	cctx, cancel := ctx()
	defer cancel()
	go func() {
		_, _, _ = h.run(cctx, cfg)
	}()
	name := h.waitName()
	h.awaitJoined(name, "bravo")
	h.awaitJoined(name, "charlie")
	h.release("alpha")
	deadline := time.Now().Add(8 * time.Second)
	var handoff call
	for time.Now().Before(deadline) {
		for _, c := range launches(h.calls(), "charlie") {
			if strings.Contains(c.Stdin, "acting seat") {
				handoff = c
			}
		}
		if handoff.Time != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if handoff.Time == "" || strings.Contains(handoff.Stdin, "The set has finished.") || !strings.Contains(handoff.Stdin, "bravo is timed-out.") {
		t.Fatalf("handoff %q", handoff.Stdin)
	}
	var first call
	for _, c := range launches(h.calls(), "bravo") {
		if strings.Contains(c.Stdin, "alpha is timed-out.") {
			first = c
		}
	}
	if first.Time == "" || strings.Contains(first.Stdin, "The set has finished.") {
		t.Fatalf("first handoff %q", first.Stdin)
	}
	h.send(name, "alpha", "turn", "review", []string{"charlie"}, serial)
	deadline = time.Now().Add(8 * time.Second)
	var follow call
	for time.Now().Before(deadline) {
		for _, c := range launches(h.calls(), "charlie") {
			if strings.Contains(c.Stdin, "The set has finished.") {
				follow = c
			}
		}
		if follow.Time != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if follow.Time == "" {
		t.Fatal("follow-up was dropped", h.calls())
	}
	h.send(name, "alpha", "done", "yes", nil)
	cancel()
}

func TestFirstRunSkipsATurnWhoseProofIsAlreadyInTheBatch(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.Ticket = ""
	cctx, cancel := ctx()
	defer cancel()
	go func() {
		_, _, _ = h.run(cctx, cfg)
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.memberStatus(name, "bravo") == statusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.hold("bravo")
	h.send(name, "alpha", "turn", "one", []string{"bravo"}, serial)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "turn", "two", []string{"bravo"}, serial)
	h.send(name, "alpha", "turn", "three", []string{"bravo"}, serial)
	h.release("bravo")
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(launches(h.calls(), "bravo")); n != 3 {
		t.Fatalf("bravo launches %d, want 3 (bootstrap, turn one, turn three)", n)
	}
	h.send(name, "alpha", "done", "yes", nil)
	cancel()
}

func TestResumeClosesBeforeLaunchWhenDoneIsAlreadyStored(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo", "charlie"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo", "charlie"})
	h.send("kept", "alpha", "turn", "review", []string{"bravo", "charlie"}, serial)
	h.send("kept", "alpha", "done", "finished", nil)
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	cfg.Chat = "kept"
	out, stderr, err := h.run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err, out, stderr)
	}
	if len(launches(h.calls(), "bravo")) != 0 || len(launches(h.calls(), "charlie")) != 0 || len(launches(h.calls(), "alpha")) != 0 {
		t.Fatalf("launched after done %+v", h.calls())
	}
	chat, ok := h.chat("kept")
	if !ok || chat.Status != "closed" {
		t.Fatalf("status %+v", chat)
	}
	if out.outcome() != "done" {
		t.Fatalf("out %s", out)
	}
}

func TestDoneDuringTurnStopsTheNextLaunch(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.memberStatus(name, "bravo") == statusExited && h.memberStatus(name, "charlie") == statusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.hold("bravo")
	h.send(name, "alpha", "turn", "review", []string{"bravo", "charlie"}, serial)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "done", "finished", nil)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("done left the run waiting on bravo")
	}
	h.release("bravo")
	if len(launches(h.calls(), "charlie")) != 1 {
		t.Fatalf("charlie launches %d", len(launches(h.calls(), "charlie")))
	}
	for _, c := range h.calls() {
		if strings.Contains(c.Stdin, "The set has finished.") {
			t.Fatal("follow-up launched after done")
		}
	}
	chat, _ := h.chat(name)
	if chat.Status != "closed" {
		t.Fatalf("status %s", chat.Status)
	}
	cancel()
}

func TestHaltMarksAKilledMemberTimedOutWithoutHandoff(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{"charlie": {Sleep: "2s"}}
	cfg := h.base()
	cfg.Ticket = ""
	cfg.Timeout = time.Hour
	cfg.TimeoutSet = true
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cctx, cancel := ctx()
	defer cancel()
	outCh := make(chan *recorder, 1)
	stderrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		outCh <- out
		stderrCh <- stderr
		errCh <- err
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.memberStatus(name, "bravo") == statusExited && h.memberStatus(name, "charlie") == statusExited {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.memberStatus(name, "bravo") != statusExited || h.memberStatus(name, "charlie") != statusExited {
		t.Fatalf("bootstrap bravo %s charlie %s", h.memberStatus(name, "bravo"), h.memberStatus(name, "charlie"))
	}
	h.hold("bravo")
	h.send(name, "alpha", "turn", "review", []string{"bravo", "charlie"}, parallel)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.memberStatus(name, "bravo") == statusRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.memberStatus(name, "bravo") != statusRunning {
		t.Fatalf("bravo %s", h.memberStatus(name, "bravo"))
	}
	h.send(name, "alpha", "done", "finished", nil)
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if h.memberStatus(name, "bravo") == statusTimedOut {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h.memberStatus(name, "bravo") != statusTimedOut {
		t.Fatalf("bravo %s", h.memberStatus(name, "bravo"))
	}
	if countBody(h.messages(name), classProcessExit) != 0 || countBody(h.messages(name), classProcessLimit) != 0 {
		t.Fatalf("msgs %+v", h.messages(name))
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	out, stderr := <-outCh, <-stderrCh
	if !strings.Contains(stderr, " event=exit member=bravo ") || out.outcome() != "done" {
		t.Fatalf("out %s\nstderr %s", out, stderr)
	}
	for _, c := range h.calls() {
		if strings.Contains(c.Stdin, "acting seat") {
			t.Fatalf("handoff %q", c.Stdin)
		}
	}
	chat, _ := h.chat(name)
	if chat.Status != "closed" {
		t.Fatalf("status %s", chat.Status)
	}
	cancel()
}

func TestResumeDoesNotReportARejectedTurnAgain(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	h.send("kept", "alpha", "turn", "nope", nil)
	cfg := h.continuing("kept")
	runUntil := func(want int) {
		t.Helper()
		cctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, _, err := h.run(cctx, cfg)
			errCh <- err
		}()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if countBody(h.messages("kept"), classBadTurn) >= want {
				break
			}
			select {
			case err := <-errCh:
				t.Fatalf("run ended: %v msgs %+v", err, h.messages("kept"))
			default:
			}
			time.Sleep(20 * time.Millisecond)
		}
		if n := countBody(h.messages("kept"), classBadTurn); n != want {
			t.Fatalf("bad turn errors %d want %d msgs %+v", n, want, h.messages("kept"))
		}
		cancel()
		if err := <-errCh; err == nil {
			t.Fatal("cancel produced no error")
		}
	}
	runUntil(1)
	h.send("kept", "alpha", "turn", "still nope", nil)
	runUntil(2)
	if n := len(launches(h.calls(), "bravo")); n != 0 {
		t.Fatalf("launched bravo %d", n)
	}
}

func TestTurnCapStopsOnTheNextTurn(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.Ticket = ""
	cfg.MaxTurns = 1
	cfg.MaxTurnsSet = true
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	name := h.waitName()
	// The turn cap refuses later launches, so the turns wait for bravo's first launch.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && len(launches(h.calls(), "bravo")) < 1 {
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "turn", "nope", nil)
	h.send(name, "alpha", "turn", "again", nil)
	err := <-errCh
	if err == nil || !strings.Contains(err.Error(), classTurnCap) {
		t.Fatal(err)
	}
	msgs := h.messages(name)
	if countBody(msgs, classBadTurn) != 1 || countBody(msgs, classTurnCap) != 1 {
		t.Fatalf("msgs %+v", msgs)
	}
	var capped client.Message
	for _, m := range ofKind(msgs, kindError) {
		if m.Body == classTurnCap {
			capped = m
		}
	}
	h.wantStopError(name, stopProtocol, capped.Seq)
	chat, _ := h.chat(name)
	if chat.Status == "closed" {
		t.Fatal("closed")
	}
	if len(launches(h.calls(), "bravo")) != 1 {
		t.Fatalf("launches %d", len(launches(h.calls(), "bravo")))
	}
	cancel()
}

func TestDefaultCapSkipsThe501stTurn(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.Ticket = ""
	cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	name := h.waitName()
	for i := 0; i < DefaultMaxTurns+1; i++ {
		h.send(name, "alpha", "turn", "nope", nil)
	}
	err := <-errCh
	if err == nil {
		t.Fatal("cap did not stop")
	}
	msgs := h.messages(name)
	if countBody(msgs, classBadTurn) != DefaultMaxTurns || countBody(msgs, classTurnCap) != 1 {
		t.Fatalf("bad %d cap %d", countBody(msgs, classBadTurn), countBody(msgs, classTurnCap))
	}
	chat, _ := h.chat(name)
	if chat.Status == "closed" {
		t.Fatal("closed")
	}
}

func TestZeroTimeoutKeepsTheCapAndDropsTheProcessLimit(t *testing.T) {
	h := newHarness(t)
	h.plan.Launch = map[string]runFile{"alpha": {Sleep: "300ms"}}
	cfg := h.base()
	cfg.Ticket = ""
	cfg.Timeout = 0
	cfg.MaxTurns = 1
	cfg.MaxTurnsSet = true
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	name := h.waitName()
	deadline := time.Now().Add(8 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		res := h.do("member", client.MemberRequest{Chat: name, Name: "alpha"})
		if res.Member != nil {
			status = res.Member.Status
			if status == statusExited {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != statusExited {
		t.Fatalf("status %s", h.member(name, "alpha").Status)
	}
	h.send(name, "alpha", "turn", "nope", nil)
	h.send(name, "alpha", "turn", "again", nil)
	if err := <-errCh; err == nil {
		t.Fatal("cap did not stop")
	}
	if countBody(h.messages(name), classProcessLimit) != 0 || countBody(h.messages(name), classTurnCap) != 1 {
		t.Fatalf("msgs %+v", h.messages(name))
	}
}

func TestRestartDeadPidTimesOutBeforeLaunchAndLivePidIsWaited(t *testing.T) {
	h := newHarness(t)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	pid := int64(os.Getpid())
	// A pid from a process that has exited. Getpid is alive, so spawn and wait.
	child := exec.Command("sleep", "0")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	deadPID := int64(child.Process.Pid)
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	_ = pid
	dir := filepath.Join(h.dir, "code")
	res := h.do("create", client.CreateRequest{
		Name: "review-ticket-foo-x234", Task: "tasks:hotseat/review/ticket", Ticket: "foo-x234",
		Seat: "alpha", Directory: dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("review-ticket-foo-x234", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	h.setMember("review-ticket-foo-x234", "alpha", launched, &deadPID)
	joined := h.do("join", client.JoinRequest{Chat: "review-ticket-foo-x234", Name: "alpha"})
	if joined.Outcome != bus.OutcomeOK {
		t.Fatal(joined.Reason)
	}
	h.send("review-ticket-foo-x234", "alpha", "done", "yes", nil)
	cfg := h.continuing("review-ticket-foo-x234")
	out, _, err := h.run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err, out)
	}
	if h.member("review-ticket-foo-x234", "alpha").Status != statusTimedOut {
		t.Fatalf("status %s", h.member("review-ticket-foo-x234", "alpha").Status)
	}
	if countBody(h.messages("review-ticket-foo-x234"), classProcessExit) == 0 {
		t.Fatal("no error")
	}
	if len(launches(h.calls(), "alpha")) != 0 {
		t.Fatal("launched after a dead pid")
	}
	chat, _ := h.chat("review-ticket-foo-x234")
	if chat.Status != "closed" {
		t.Fatalf("status %s", chat.Status)
	}
}

func TestSameLaunchIsAnExactStartTokenMatch(t *testing.T) {
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	})
	id := launchedProc(pid)
	if id.start == "" {
		t.Skip("this platform has no start token")
	}
	if !sameLaunch(id) {
		t.Fatal("the process did not match its own token")
	}
	for _, other := range []procID{{pid: pid}, {pid: pid, start: id.start + "0"}, {pid: pid, start: "other/" + id.start}} {
		if sameLaunch(other) {
			t.Fatalf("matched %+v", other)
		}
	}
	if !alive(pid) {
		t.Fatal("match check signalled the process")
	}
}

func TestResumeDoesNotAdoptOrSignalALiveProcessWhoseStartTokenDiffers(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	token, ok := startToken(pid)
	if !ok {
		t.Skip("this platform has no start token")
	}
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha"})
	h.setMemberProc("kept", "alpha", statusLaunched, &live, token+"1")
	h.send("kept", "alpha", "done", "yes", nil)
	cfg := h.continuing("kept")
	cfg.Timeout = 200 * time.Millisecond
	cfg.TimeoutSet = true
	out, stderr, err := h.run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err, out, stderr)
	}
	if !alive(pid) {
		t.Fatal("signalled a process whose start token differs")
	}
	if h.member("kept", "alpha").Status != statusTimedOut {
		t.Fatalf("status %s", h.member("kept", "alpha").Status)
	}
	if countBody(h.messages("kept"), classProcessExit) == 0 {
		t.Fatalf("msgs %+v", h.messages("kept"))
	}
	if strings.Contains(out.String()+stderr, fmt.Sprint(pid)) || strings.Contains(out.String()+stderr, token) {
		t.Fatalf("pid or token leaked\n%s\n%s", out, stderr)
	}
	chat, _ := h.chat("kept")
	if chat.Status != "closed" {
		t.Fatalf("status %s", chat.Status)
	}
}

func TestForeignProcessLimitStopsTheProcess(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	h.setMember("kept", "alpha", launched, &live)
	h.setMember("kept", "bravo", launched, nil)
	if joined := h.do("join", client.JoinRequest{Chat: "kept", Name: "bravo"}); joined.Outcome != bus.OutcomeOK {
		t.Fatal(joined.Reason)
	}
	exited := statusExited
	h.setMember("kept", "bravo", exited, nil)
	cfg := h.continuing("kept")
	cfg.Timeout = 200 * time.Millisecond
	cfg.TimeoutSet = true
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	outCh := make(chan string, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		outCh <- out.String() + stderr
		errCh <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) && countBody(h.messages("kept"), classProcessLimit) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatal("process still running after the limit")
	}
	h.send("kept", "alpha", "done", "yes", nil)
	var out string
	select {
	case err := <-errCh:
		out = <-outCh
		if err != nil {
			t.Fatal(err, out)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("done left the run waiting")
	}
	if h.member("kept", "alpha").Status != statusTimedOut {
		t.Fatalf("status %s", h.member("kept", "alpha").Status)
	}
	if countBody(h.messages("kept"), classProcessLimit) == 0 {
		t.Fatalf("msgs %+v", h.messages("kept"))
	}
	if strings.Contains(out, fmt.Sprint(pid)) {
		t.Fatalf("pid leaked\n%s", out)
	}
	if len(launches(h.calls(), "alpha")) != 0 {
		t.Fatal("launched a second process")
	}
}

func TestDoneDuringLivePidWaitStopsBeforeTheLimit(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha"})
	launched := statusLaunched
	h.setMember("kept", "alpha", launched, &live)
	cfg := h.continuing("kept")
	cfg.Timeout = 0
	h.pace.grace = 300 * time.Millisecond
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	outCh := make(chan *recorder, 1)
	go func() {
		out, _, err := h.run(cctx, cfg)
		outCh <- out
		errCh <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if !alive(pid) {
		t.Fatal("process ended before done")
	}
	h.send("kept", "alpha", "done", "yes", nil)
	select {
	case err := <-errCh:
		out := <-outCh
		if err != nil {
			t.Fatal(err, out)
		}
		if alive(pid) {
			t.Fatal("left the process running")
		}
		if countBody(h.messages("kept"), classProcessLimit) != 0 {
			t.Fatalf("msgs %+v", h.messages("kept"))
		}
		if out.outcome() != "done" {
			t.Fatalf("out %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("done left the run waiting on the live pid")
	}
}

func TestLivePidBlocksTheNextLaunch(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "1")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "bravo",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: bravo\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	exited := statusExited
	h.setMember("kept", "alpha", launched, &live)
	n := "alpha"
	s := "sess-alpha"
	h.setSession("kept", n, s)
	h.setMember("kept", "bravo", launched, nil)
	if joined := h.do("join", client.JoinRequest{Chat: "kept", Name: "bravo"}); joined.Outcome != bus.OutcomeOK {
		t.Fatal(joined.Reason)
	}
	h.setMember("kept", "bravo", exited, nil)
	nb := "bravo"
	sb := "sess-bravo"
	h.setSession("kept", nb, sb)
	cfg := h.continuing("kept")
	cfg.Seat = "bravo"
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	h.send("kept", "bravo", "turn", "review", []string{"alpha"}, serial)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			break
		}
		if len(launches(h.calls(), "alpha")) != 0 {
			t.Fatal("launched alpha while its process was still running")
		}
		select {
		case err := <-errCh:
			t.Fatalf("run ended: %v", err)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "alpha")) >= 1 {
			break
		}
		select {
		case err := <-errCh:
			t.Fatalf("run ended: %v calls %+v", err, h.calls())
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(launches(h.calls(), "alpha")) != 1 {
		t.Fatalf("alpha launches %d", len(launches(h.calls(), "alpha")))
	}
	h.send("kept", "bravo", "done", "yes", nil)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("done left the run waiting")
	}
}

func TestZombieIsNotAlive(t *testing.T) {
	child := exec.Command("sleep", "0")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_, _ = child.Process.Wait()
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if zombie(pid) {
			if alive(pid) {
				t.Fatal("zombie looked alive")
			}
			return
		}
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("reaped before the zombie check: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("process did not become a zombie")
}

func TestStoredDoneStopsALivePidWithoutASession(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	h.setMember("kept", "alpha", launched, &live)
	exited := statusExited
	deadChild := exec.Command("sleep", "0")
	if err := deadChild.Start(); err != nil {
		t.Fatal(err)
	}
	deadPID := int64(deadChild.Process.Pid)
	_ = deadChild.Wait()
	h.setMember("kept", "bravo", launched, &deadPID)
	h.setMember("kept", "bravo", exited, nil)
	h.send("kept", "alpha", "done", "yes", nil)
	cfg := h.continuing("kept")
	cfg.Timeout = 0
	h.pace.grace = 300 * time.Millisecond
	start := time.Now()
	out, stderr, err := h.run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err, out, stderr)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("waited for the live pid: %s", time.Since(start))
	}
	if alive(pid) {
		t.Fatal("left the process running")
	}
	if h.member("kept", "alpha").Status != statusTimedOut {
		t.Fatalf("alpha %s", h.member("kept", "alpha").Status)
	}
	if h.member("kept", "bravo").Status != statusExited {
		t.Fatalf("bravo %s", h.member("kept", "bravo").Status)
	}
	if countBody(h.messages("kept"), classProcessLimit) != 0 || countBody(h.messages("kept"), classProcessExit) != 0 || len(launches(h.calls(), "alpha")) != 0 {
		t.Fatalf("msgs %+v calls %+v", h.messages("kept"), h.calls())
	}
	if out.outcome() != "done" || strings.Contains(out.String()+stderr, fmt.Sprint(pid)) {
		t.Fatalf("out %s\n%s", out, stderr)
	}
}

func TestStoredDoneStopsALivePidWithASession(t *testing.T) {
	h := newHarness(t)
	child := exec.Command("sleep", "30")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = child.Process.Wait()
	})
	live := int64(pid)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	h.setMember("kept", "alpha", launched, &live)
	n := "alpha"
	s := "sess-alpha"
	h.setSession("kept", n, s)
	exited := statusExited
	deadChild := exec.Command("sleep", "0")
	if err := deadChild.Start(); err != nil {
		t.Fatal(err)
	}
	deadPID := int64(deadChild.Process.Pid)
	_ = deadChild.Wait()
	h.setMember("kept", "bravo", launched, &deadPID)
	h.setMember("kept", "bravo", exited, nil)
	h.send("kept", "alpha", "done", "yes", nil)
	cfg := h.continuing("kept")
	cfg.Timeout = time.Hour
	cfg.TimeoutSet = true
	h.pace.grace = 300 * time.Millisecond
	start := time.Now()
	out, stderr, err := h.run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err, out, stderr)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("waited for the live pid: %s", time.Since(start))
	}
	if alive(pid) {
		t.Fatal("left the process running")
	}
	if h.member("kept", "alpha").Status != statusExited {
		t.Fatalf("alpha %s", h.member("kept", "alpha").Status)
	}
	if countBody(h.messages("kept"), classProcessExit) != 0 || countBody(h.messages("kept"), classProcessLimit) != 0 || len(launches(h.calls(), "alpha")) != 0 {
		t.Fatalf("msgs %+v calls %+v", h.messages("kept"), h.calls())
	}
	if strings.Contains(out.String()+stderr, "sess-alpha") || strings.Contains(out.String()+stderr, fmt.Sprint(pid)) {
		t.Fatalf("secret leaked\n%s\n%s", out, stderr)
	}
}

func TestRestartSkipsAFinishedTurnAndResumesAfterSay(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	exited := statusExited
	for _, name := range []string{"alpha", "bravo"} {
		h.setMember("kept", name, launched, nil)
		h.do("join", client.JoinRequest{Chat: "kept", Name: name})
		h.setMember("kept", name, exited, nil)
		n := name
		s := "sess-" + name
		h.setSession("kept", n, s)
	}
	h.send("kept", "alpha", "turn", "first", []string{"bravo"}, parallel)
	h.send("kept", "bravo", "say", "reviewed", []string{"alpha"})
	h.send("kept", "alpha", "say", "note", []string{"bravo"})
	cfg := h.continuing("kept")
	cfg.MaxTurns = 1
	cfg.MaxTurnsSet = true
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "alpha")) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(launches(h.calls(), "bravo")) != 0 {
		t.Fatal("relaunched a recipient that had exited")
	}
	if len(launches(h.calls(), "alpha")) != 1 {
		t.Fatalf("follow-ups %d", len(launches(h.calls(), "alpha")))
	}
	h.send("kept", "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	cancel()
}

func TestResumeLaunchesAnExitedRecipientWhoHasNotSpoken(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	exited := statusExited
	for _, name := range []string{"alpha", "bravo"} {
		h.setMember("kept", name, launched, nil)
		h.do("join", client.JoinRequest{Chat: "kept", Name: name})
		h.setMember("kept", name, exited, nil)
		n := name
		s := "sess-" + name
		h.setSession("kept", n, s)
	}
	h.send("kept", "alpha", "turn", "first", []string{"bravo"}, parallel)
	h.send("kept", "alpha", "say", "note", []string{"bravo"})
	cfg := h.continuing("kept")
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, _, err := h.run(cctx, cfg)
		errCh <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	var turn call
	for time.Now().Before(deadline) {
		for _, c := range launches(h.calls(), "bravo") {
			if strings.Contains(c.Stdin, "first") {
				turn = c
			}
		}
		if turn.Time != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if turn.Time == "" || !strings.Contains(strings.Join(turn.Argv, " "), "--resume=sess-bravo") {
		t.Fatalf("turn %+v", turn)
	}
	h.send("kept", "alpha", "done", "yes", nil)
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	cancel()
}

func TestContinueLaunchesTheOpenTurnWithTheStoredModuleModelAndPermission(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: "yolo",
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	exited := statusExited
	for _, name := range []string{"alpha", "bravo"} {
		h.setMember("kept", name, launched, nil)
		h.do("join", client.JoinRequest{Chat: "kept", Name: name})
		h.setMember("kept", name, exited, nil)
		n := name
		s := "sess-" + name
		h.setSession("kept", n, s)
	}
	h.send("kept", "alpha", "turn", "first", []string{"bravo"}, parallel)
	cctx, cancel := ctx()
	defer cancel()
	ch := h.goRun(cctx, h.continueKept())
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && len(launches(h.calls(), "bravo")) == 0 {
		h.stillRunning(ch)
		time.Sleep(20 * time.Millisecond)
	}
	bravo := launches(h.calls(), "bravo")
	if len(bravo) != 1 {
		t.Fatalf("bravo launches %+v", h.calls())
	}
	argv := strings.Join(bravo[0].Argv, " ")
	for _, part := range []string{"--agent hotseat/claude", "--model c1", "--permission yolo", "--resume=sess-bravo"} {
		if !strings.Contains(argv, part) {
			t.Fatalf("argv %s lacks %s", argv, part)
		}
	}
	h.send("kept", "alpha", "done", "yes", nil)
	if res := h.awaitRun(ch, 10*time.Second); res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.stderr)
	}
}

func TestRunNewStoppedPartWayContinuesFromTheStoredRosterAndPermission(t *testing.T) {
	h := newHarness(t)
	cfg := h.base()
	cfg.Ticket = ""
	cfg.Permission = "yolo"
	cctx, cancel := ctx()
	first := h.goRun(cctx, cfg)
	name := h.waitName()
	for _, m := range []string{"alpha", "bravo"} {
		h.awaitStatus(name, m, statusExited)
	}
	cancel()
	if res := h.awaitRun(first, 10*time.Second); res.err == nil {
		t.Fatal("a cancelled run returned no error")
	}
	stored, _ := h.chat(name)
	if !slices.Equal(stored.Roster, seeded("alpha", "bravo")) || stored.Permission != "yolo" {
		t.Fatalf("stored %+v", stored)
	}
	h.send(name, "alpha", kindTurn, "later", []string{"bravo"}, parallel)
	before := len(launches(h.calls(), "bravo"))
	ch := h.goRun(t.Context(), h.continuing(name))
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && len(launches(h.calls(), "bravo")) == before {
		h.stillRunning(ch)
		time.Sleep(20 * time.Millisecond)
	}
	bravo := launches(h.calls(), "bravo")
	if len(bravo) != before+1 {
		t.Fatalf("bravo launches %+v", bravo)
	}
	argv := strings.Join(bravo[before].Argv, " ")
	for _, part := range []string{"--agent hotseat/claude", "--model c1", "--permission yolo"} {
		if !strings.Contains(argv, part) {
			t.Fatalf("argv %s lacks %s", argv, part)
		}
	}
	h.send(name, "alpha", kindDone, "yes", []string{"owner"})
	if res := h.awaitRun(ch, 10*time.Second); res.err != nil {
		t.Fatalf("%v\n%s", res.err, res.stderr)
	}
}

func TestRestartLaunchesAnOlderRecipientBeforeALaterTurn(t *testing.T) {
	h := newHarness(t)
	res := h.do("create", client.CreateRequest{
		Name: "kept", Task: "tasks:hotseat/review/ticket", Seat: "alpha",
		Directory: h.dir, Roster: seeded("alpha", "bravo"), Permission: DefaultPermission,
	})
	if res.Outcome != bus.OutcomeOK {
		t.Fatal(res.Reason)
	}
	h.send("kept", "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo"})
	launched := statusLaunched
	exited := statusExited
	h.setMember("kept", "alpha", launched, nil)
	h.setMember("kept", "alpha", exited, nil)
	n := "alpha"
	s := "sess-alpha"
	h.setSession("kept", n, s)
	h.send("kept", "alpha", "turn", "old", []string{"bravo"}, serial)
	h.send("kept", "alpha", "turn", "new", []string{"alpha"}, serial)
	cfg := h.continuing("kept")
	cctx, cancel := ctx()
	defer cancel()
	errCh := make(chan error, 1)
	outCh := make(chan string, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		outCh <- out.String() + stderr
		errCh <- err
	}()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 1 {
			break
		}
		select {
		case err := <-errCh:
			t.Fatalf("run ended: %v %s calls %+v", err, <-outCh, h.calls())
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	calls := h.calls()
	bravoAt, alphaAt := -1, -1
	for i, c := range calls {
		if c.Kind != "launch" {
			continue
		}
		if strings.Contains(c.Stdin, "You are bravo ") && bravoAt < 0 {
			bravoAt = i
		}
		if strings.Contains(c.Stdin, "You are alpha ") && alphaAt < 0 {
			alphaAt = i
		}
	}
	if bravoAt < 0 || (alphaAt >= 0 && alphaAt < bravoAt) {
		t.Fatalf("order bravo %d alpha %d", bravoAt, alphaAt)
	}
	h.send("kept", "alpha", "done", "yes", nil)
	cancel()
}

func TestReportAndStderrOmitSessionPidAndToken(t *testing.T) {
	h := newHarness(t)
	tokenPath := filepath.Join(h.dir, "token")
	if err := os.WriteFile(tokenPath, []byte("TOKENVALUE99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := h.base()
	cfg.Ticket = ""
	cfg.TokenFile = tokenPath
	cfg.TokenFileSet = true
	cctx, cancel := ctx()
	defer cancel()
	outCh := make(chan *recorder, 1)
	stderrCh := make(chan string, 1)
	go func() {
		out, stderr, _ := h.run(cctx, cfg)
		outCh <- out
		stderrCh <- stderr
	}()
	name := h.waitName()
	h.send(name, "alpha", "turn", "review", []string{"bravo"}, parallel)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if len(launches(h.calls(), "bravo")) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.send(name, "alpha", "done", "yes", nil)
	out := <-outCh
	stderr := <-stderrCh
	if strings.Contains(out.String(), "sess-bravo") || strings.Contains(out.String(), "TOKENVALUE99") || strings.Contains(out.String(), "pid:") {
		t.Fatalf("out %s", out)
	}
	if strings.Contains(stderr, "sess-bravo") || strings.Contains(stderr, "TOKENVALUE99") {
		t.Fatalf("stderr %s", stderr)
	}
	for _, c := range h.calls() {
		if strings.Contains(c.Stdin, "sess-bravo") || strings.Contains(c.Stdin, "TOKENVALUE99") {
			t.Fatalf("prompt %s", c.Stdin)
		}
		if strings.Contains(c.Stdin, "Bus address:") || strings.Contains(c.Stdin, "Token file:") || strings.Contains(c.Stdin, tokenPath) {
			t.Fatalf("prompt names the bus %s", c.Stdin)
		}
	}
	if !strings.Contains(stderr, " event=exit member=bravo code=0 ") || h.memberStatus(name, "bravo") != statusExited {
		t.Fatalf("stderr %s", stderr)
	}
	cancel()
}

func TestMembersReachANonDefaultTokenBusThroughTheirEnvironment(t *testing.T) {
	const token = "TOKENVALUE99"
	h := newHarnessWith(t, nil, token)
	if h.addr == bus.DefaultListen {
		t.Fatal("the harness bus is on the default address")
	}
	if err := os.Mkdir(filepath.Join(h.dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "keys", "token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// run's own environment names another bus, which a member must not inherit.
	t.Setenv(envAddress, "127.0.0.1:1")
	t.Setenv(envTokenFile, "/nonexistent")
	h.review("alpha", "bravo")
	h.script("alpha", on(promptFollow, says(kindDone, "owner")))
	h.script("bravo", on(promptTurn, withRe(says(kindSay, "alpha"), "$re")))
	cfg := h.base()
	cfg.TokenFile = filepath.Join("keys", "token")
	cfg.TokenFileSet = true
	res := h.awaitRun(h.goRun(t.Context(), cfg), 25*time.Second)
	if res.err != nil {
		t.Fatalf("%v\n%s\n%s", res.err, res.out, res.stderr)
	}
	name := h.only().Name
	msgs := h.messages(name)
	if first(msgs, "alpha", kindTurn).Seq == 0 || first(msgs, "bravo", kindSay).Seq == 0 || first(msgs, "alpha", kindDone).Seq == 0 {
		t.Fatalf("member sends did not reach the bus: %+v", msgs)
	}
	abs := filepath.Join(h.dir, "keys", "token")
	n := 0
	for _, c := range h.calls() {
		if c.Kind != "launch" {
			continue
		}
		n++
		if c.Dir == h.dir {
			t.Fatalf("member launched in run's own directory %s", c.Dir)
		}
		if !slices.Contains(c.Env, envAddress+"="+h.addr) || !slices.Contains(c.Env, envTokenFile+"="+abs) {
			t.Fatalf("env lacks the bus: %v", c.Env)
		}
		for _, kv := range c.Env {
			if strings.Contains(kv, token) {
				key, _, _ := strings.Cut(kv, "=")
				t.Fatalf("env variable %s holds the token", key)
			}
			if (strings.HasPrefix(kv, envAddress+"=") && kv != envAddress+"="+h.addr) || (strings.HasPrefix(kv, envTokenFile+"=") && kv != envTokenFile+"="+abs) {
				t.Fatalf("env keeps an inherited bus variable: %s", kv)
			}
		}
		for _, part := range []string{token, h.addr, "--address", "--token-file", "Bus address", "Token file", "keys"} {
			if strings.Contains(c.Stdin, part) {
				t.Fatalf("prompt holds %q:\n%s", part, c.Stdin)
			}
		}
	}
	if n < 3 {
		t.Fatalf("launches %d: %+v", n, h.calls())
	}
}

func (h *harness) memberStatus(chat, name string) string {
	h.t.Helper()
	res := h.do("member", client.MemberRequest{Chat: chat, Name: name})
	if res.Member == nil {
		return ""
	}
	return res.Member.Status
}

func (h *harness) waitName() string {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do("list", struct{}{})
		if res.Chats != nil && len(*res.Chats) == 1 {
			return (*res.Chats)[0].Name
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatal("no chat", h.calls())
	return ""
}

func countKind(msgs []client.Message, kind string) int {
	n := 0
	for _, m := range msgs {
		if m.Kind == kind {
			n++
		}
	}
	return n
}

func countBody(msgs []client.Message, part string) int {
	n := 0
	for _, m := range msgs {
		if strings.Contains(m.Body, part) {
			n++
		}
	}
	return n
}

type overlapWriter struct {
	mu     sync.Mutex
	inside int
	max    int
	buf    bytes.Buffer
}

func (w *overlapWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.inside++
	if w.inside > w.max {
		w.max = w.inside
	}
	w.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.inside--
	return w.buf.Write(p)
}

func TestStderrWritesDoNotOverlap(t *testing.T) {
	dest := &overlapWriter{}
	w := &lockedWriter{w: dest}
	const alpha = "alpha-failed\n"
	const bravo = "bravo-failed\n"
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if _, err := io.WriteString(w, alpha); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		if _, err := io.WriteString(w, bravo); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	wg.Wait()
	if dest.max != 1 {
		t.Fatalf("overlap %d", dest.max)
	}
	got := dest.buf.String()
	if got != alpha+bravo && got != bravo+alpha {
		t.Fatalf("text %q", got)
	}
}

type note struct {
	from, kind string
	to         []string
}

// turnLaunches runs one turn from alpha to bravo with notes stored before and after it, and returns bravo's turn launches and out.
// Live, bravo's boot holds its slot while the later notes are stored.
func turnLaunches(t *testing.T, live bool, mode string, before, after []note) (int, string) {
	t.Helper()
	h := newHarness(t)
	cfg := h.base()
	cfg.Agents = "alpha=hotseat/grok:g1 bravo=hotseat/claude:c1 charlie=hotseat/grok:g2"
	cfg.Ticket = ""
	// A finding note opens a discussion, which settles and is fixed.
	h.script("alpha", on(promptDiscussion, says(kindAgree, "alpha", "bravo", "charlie")))
	h.script("charlie", on(promptDiscussion, says(kindAgree, "alpha", "bravo", "charlie")))
	h.script("bravo", on(promptFix, says(kindFixed, "alpha", "bravo", "charlie")))
	name := "kept"
	if live {
		h.hold("bravo")
	} else {
		res := h.do("create", client.CreateRequest{
			Name: name, Task: "tasks:hotseat/review/ticket", Seat: "alpha",
			Directory: h.dir, Roster: seeded("alpha", "bravo", "charlie"), Permission: DefaultPermission,
		})
		if res.Outcome != bus.OutcomeOK {
			t.Fatal(res.Reason)
		}
		h.send(name, "owner", kindInstructions, "Review\n\nseat: alpha\n", []string{"alpha", "bravo", "charlie"})
		launched := statusLaunched
		exited := statusExited
		for _, m := range []string{"alpha", "bravo", "charlie"} {
			h.setMember(name, m, launched, nil)
			h.setMember(name, m, exited, nil)
			n := m
			s := "sess-" + m
			h.setSession(name, n, s)
		}
		cfg.Chat = name
	}
	store := func(notes []note) {
		for _, n := range notes {
			h.send(name, n.from, n.kind, "text", n.to)
		}
	}
	if !live {
		store(before)
		h.send(name, "alpha", kindTurn, "review", []string{"bravo"}, client.Attribute{Key: attrMode, Value: mode})
		store(after)
	}
	cctx, cancel := ctx()
	defer cancel()
	type result struct {
		out string
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		out, stderr, err := h.run(cctx, cfg)
		resCh <- result{out.String() + stderr, err}
	}()
	if live {
		name = h.waitName()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) && len(launches(h.calls(), "bravo")) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
		if len(launches(h.calls(), "bravo")) == 0 {
			t.Fatal("bravo boot did not start")
		}
		store(before)
		h.send(name, "alpha", kindTurn, "review", []string{"bravo"}, client.Attribute{Key: attrMode, Value: mode})
		store(after)
		h.release("bravo")
	}
	followed := func() bool {
		for _, c := range launches(h.calls(), "alpha") {
			if strings.Contains(c.Stdin, "The set has finished") {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !followed() {
		select {
		case r := <-resCh:
			t.Fatalf("run ended: %v %s", r.err, r.out)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !followed() {
		t.Fatalf("alpha got no follow-up: %+v", h.calls())
	}
	h.send(name, "alpha", kindDone, "yes", nil)
	r := <-resCh
	if r.err != nil {
		t.Fatalf("%v %s", r.err, r.out)
	}
	all := launches(h.calls(), "bravo")
	turns, fixes := 0, 0
	for _, c := range all {
		if strings.Contains(c.Stdin, "mode: "+mode) {
			turns++
		}
		if strings.Contains(c.Stdin, promptFix) {
			fixes++
		}
	}
	boots := 0
	if live {
		boots = 1
	}
	if len(all) != boots+turns+fixes {
		t.Fatalf("bravo launches %d, want %d boot, %d turn, and %d fix", len(all), boots, turns, fixes)
	}
	return turns, r.out
}

func TestMemberIsLaunchedForATurnOnlyUntilItAnswersTheSender(t *testing.T) {
	cases := []struct {
		name          string
		before, after []note
		launched      bool
	}{
		{name: "say to sender", after: []note{{"bravo", kindSay, []string{"alpha"}}}},
		{name: "finding to sender", after: []note{{"bravo", kindFinding, []string{"charlie", "alpha"}}}},
		{name: "ask to owner", after: []note{{"bravo", "ask", []string{"owner"}}}, launched: true},
		{name: "say to another member", after: []note{{"bravo", kindSay, []string{"charlie"}}}, launched: true},
		{name: "say to all", after: []note{{"bravo", kindSay, []string{"all"}}}, launched: true},
		{name: "say to sender before the turn", before: []note{{"bravo", kindSay, []string{"alpha"}}}, launched: true},
		{name: "say to sender from another member", after: []note{{"charlie", kindSay, []string{"alpha"}}}, launched: true},
	}
	for _, live := range []bool{true, false} {
		for _, mode := range []string{modeSerial, modeParallel} {
			for _, tc := range cases {
				label := "chat"
				if live {
					label = "live"
				}
				t.Run(label+"/"+mode+"/"+tc.name, func(t *testing.T) {
					turns, out := turnLaunches(t, live, mode, tc.before, tc.after)
					want := 0
					if tc.launched {
						want = 1
					}
					if turns != want {
						t.Fatalf("bravo turn launches %d, want %d\n%s", turns, want, out)
					}
					if tc.launched {
						return
					}
					// A skipped member adds no launch or exit event to its boot's. A finding adds bravo's fix launch.
					runs := 0
					if live {
						runs = 1
					}
					if strings.Contains(tc.name, "finding") {
						runs++
					}
					if got := strings.Count(out, " event=launch member=bravo "); got != runs {
						t.Fatalf("bravo launch events %d, want %d\n%s", got, runs, out)
					}
					if got := strings.Count(out, " event=exit member=bravo "); got != runs {
						t.Fatalf("bravo exit events %d, want %d\n%s", got, runs, out)
					}
				})
			}
		}
	}
}

func TestFailedAnswerReadReturnsAnErrorAndDoesNotLaunch(t *testing.T) {
	h := newHarness(t)
	h.save()
	e := &engine{
		root:     context.Background(),
		child:    context.Background(),
		addr:     h.addr,
		name:     "missing",
		seat:     "alpha",
		roster:   []agent{{name: "alpha", module: "hotseat/grok", model: "g1"}, {name: "bravo", module: "hotseat/claude", model: "c1"}},
		startBin: fakeBin,
		slots:    map[string]*slot{},
		status:   map[string]string{},
		sessions: map[string]string{},
	}
	turn := client.Message{Seq: 3, From: "alpha", To: []string{"bravo"}, Kind: kindTurn}
	err := e.launchForTurn("bravo", turn, "You are bravo in chat missing.\n")
	if want := "read: " + bus.ReasonNotFound; err == nil || err.Error() != want {
		t.Fatalf("err %v, want %s", err, want)
	}
	if got := launches(h.calls(), "bravo"); len(got) != 0 {
		t.Fatalf("launched %+v", got)
	}
}

// eventLine is an event line as newEventLog writes it, from the event on: what follows its time.
func eventLine(event string, args ...any) string {
	var b bytes.Buffer
	newEventLog(&b).Info(event, args...)
	_, rest, _ := strings.Cut(b.String(), " ")
	return rest
}
