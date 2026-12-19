// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

// ErrUnresolved is returned when the stopping done left a finding unsettled or a settled change unfixed.
// The unsettled and unfixed lines and the outcome are already on stdout.
var ErrUnresolved = errors.New("findings are unresolved")

// window is what one member stored between its launch start and its exit.
type window struct {
	started bool
	msgs    []client.Message
}

func (w window) of(kinds ...string) []client.Message {
	var out []client.Message
	for _, m := range w.msgs {
		for _, k := range kinds {
			if m.Kind == k {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// fixed is the first fixed in the window whose re names finding. Any other fixed is not counted.
func (w window) fixed(finding int64) (client.Message, bool) {
	for _, m := range w.of(kindFixed) {
		if concerns(m, finding) {
			return m, true
		}
	}
	return client.Message{}, false
}

// launchWindow launches name and returns the messages it stored during the launch.
// The start is read inside the member's slot, so a message stored before the process started is outside the window.
func (e *engine) launchWindow(name string, kind launchKind, seq int64, prompt string) (window, error) {
	var from int64
	started, err := e.launchUnless(name, kind, seq, prompt, func() (bool, error) {
		h, err := e.head()
		from = h
		return false, err
	})
	if err != nil || !started {
		return window{}, err
	}
	if err := e.halting(); err != nil {
		return window{started: true}, err
	}
	msgs, err := e.readFrom(from)
	if err != nil {
		return window{}, e.busErr(err)
	}
	w := window{started: true}
	for _, m := range msgs {
		if m.From == name {
			w.msgs = append(w.msgs, m)
		}
	}
	return w, nil
}

// halting is the run's stop: the halt error, errDone once a stopping done was seen, or nil.
func (e *engine) halting() error {
	if err := e.stopped(); err != nil {
		return err
	}
	if e.shutting() {
		return errDone
	}
	return nil
}

// quiet reports whether the run starts no further launch: halted, closing, or winding down.
func (e *engine) quiet() bool {
	return e.halting() != nil || e.windingDown()
}

// ledgerOn reads the protocol kinds stored since the last build and the member rows, and builds the ledger from them.
func (e *engine) ledgerOn(ctx context.Context) (ledger, error) {
	e.mu.Lock()
	var cursor int64
	if n := len(e.protocol); n > 0 {
		cursor = e.protocol[n-1].Seq
	}
	e.mu.Unlock()
	fresh, err := e.readOn(ctx, cursor, ledgerKinds)
	if err != nil {
		return ledger{}, err
	}
	e.mu.Lock()
	for _, m := range fresh {
		// Another build may have appended the same messages while this read ran.
		if n := len(e.protocol); n == 0 || m.Seq > e.protocol[n-1].Seq {
			e.protocol = append(e.protocol, m)
		}
	}
	msgs := slices.Clip(e.protocol)
	recs := e.recs.clip()
	e.mu.Unlock()
	rows, err := e.memberRows(ctx)
	if err != nil {
		return ledger{}, err
	}
	return buildLedger(rosterNames(e.roster), e.seat, rows, msgs, recs), nil
}

// loadRecords reads every decision record of the chat. It runs once, before anything reads a ledger.
func (e *engine) loadRecords() error {
	res, err := e.call(e.root, "records", client.RecordsRequest{Chat: e.name})
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.recs.add(res)
	e.mu.Unlock()
	return nil
}

// writeRecord stores one decision record and keeps every record the result returns. A stored copy is success.
// A refusal stops the run as a refused send does.
func (e *engine) writeRecord(w client.RecordWrite) (client.Result, error) {
	res, err := e.call(e.root, "record", client.RecordRequest{Holder: e.holder, Record: w})
	if err != nil {
		return res, err
	}
	e.mu.Lock()
	e.recs.add(res)
	e.mu.Unlock()
	return res, nil
}

// announce sends the settle to owner with re the agreed proposal. Its transaction id is fixed by the finding,
// so a continuation that announces again stores no second copy. The body comes only from the settle record, the
// stored finding, and the stored proposal, so a live run and a continuation of one build
// send the same bytes.
func (e *engine) announce(l ledger, s client.Settle) error {
	finding, ok := l.bySeq[s.Finding]
	if !ok {
		return fmt.Errorf("announce finding %d: it is not in the transcript", s.Finding)
	}
	proposer := l.sender(s.Proposal)
	if proposer == "" {
		return fmt.Errorf("announce finding %d: proposal %d is not in the transcript", s.Finding, s.Proposal)
	}
	_, _, err := e.send(post{
		kind: kindSettled,
		from: fromRun,
		to:   []string{fromOwner},
		body: announcement(s, finding.Body, proposer),
		re:   s.Proposal,
		tx:   "settled/" + seqText(s.Finding),
	})
	return err
}

// announcement is the settled body, built only from the settle record, the finding's body, and the proposal's sender.
// Nothing parses it.
func announcement(s client.Settle, finding, proposer string) string {
	outcome := "fix follows"
	if !changes(s) {
		outcome = "dismissed"
	}
	subject := findingSubject(client.Message{Seq: s.Finding, Body: finding})
	return fmt.Sprintf("Settled %s as proposed by %s (%s): %s.", subject, proposer, s.ProposalKind, outcome)
}

// maxTitle bounds a title in characters, because a body may be one line as long as the bus allows.
const maxTitle = 120

// titleOf is the first line of a body that has text, without its heading marks and cut to maxTitle.
// It is empty when no line has text.
func titleOf(body string) string {
	for line := range strings.Lines(body) {
		title := headingText(strings.TrimSpace(line))
		if title == "" {
			continue
		}
		if r := []rune(title); len(r) > maxTitle {
			return strings.TrimSpace(string(r[:maxTitle])) + "…"
		}
		return title
	}
	return ""
}

// headingText is line without its Markdown heading marks: one to six # before a space, a tab, or the end of the line.
// Any other leading # is text.
func headingText(line string) string {
	rest := strings.TrimLeft(line, "#")
	if len(line)-len(rest) > 6 || rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return line
	}
	return strings.TrimSpace(rest)
}

// announceSettles sends the announcement of every settle record again, before a continuation resumes any work
// or closes on a stored stopping done. A copy stored with other content already holds the transaction id, so that
// refusal is not a stop: another build may word the announcement differently, and nothing reads it as state.
func (e *engine) announceSettles() error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	for _, s := range l.recs.settles {
		if err := e.announce(l, s); err != nil && !refusedFor(err, bus.ReasonKeyConflict) {
			return err
		}
	}
	return nil
}

// endLeftover records the head once a leftover's exit is recorded. Its messages up to that seq are history.
// The caller still holds the member's slot, so no launch of this process stores a message from it before the read.
// A stopping run leaves the end open, because nothing is judged after the stop.
func (e *engine) endLeftover(name string) {
	if e.child.Err() != nil {
		return
	}
	h, err := e.head()
	if err != nil {
		_ = e.noteHalt(err)
		return
	}
	e.mu.Lock()
	e.leftoverEnds[name] = h
	e.mu.Unlock()
}

// awaitLeftovers blocks until every process left from an earlier run has exited and been recorded.
func (e *engine) awaitLeftovers() error {
	select {
	case <-e.leftovers:
		return nil
	case <-e.child.Done():
		if err := e.halting(); err != nil {
			return err
		}
		return errStopped
	}
}

// history reports whether an earlier process judged m or a leftover process sent it.
func (e *engine) history(m client.Message) bool {
	if !e.continuing {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if m.Seq <= e.historyHead {
		return true
	}
	end, ok := e.leftoverEnds[m.From]
	return ok && m.Seq <= end
}

func (e *engine) judge(msgs ...client.Message) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range msgs {
		e.judged[m.Seq] = true
	}
}

func (e *engine) wasJudged(seq int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.judged[seq]
}

func (e *engine) holdHandoffs(on bool) {
	e.mu.Lock()
	e.holding = on
	e.mu.Unlock()
}

// judgeFinding reports a finding that opened no discussion. The derived transaction id stores that report once.
func (e *engine) judgeFinding(f client.Message) error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	if l.valid(f.Seq) {
		return nil
	}
	return e.factErr(f.From, classBadFinding, f.Seq, factTx(classBadFinding, f.From, seqText(f.Seq)))
}

// judgeStray reports a stance, pass, extend, or deadlock that no live launch window ruled on.
// Stored history is never judged again.
func (e *engine) judgeStray(m client.Message) error {
	if e.wasJudged(m.Seq) || e.history(m) {
		return nil
	}
	class := classBadStance
	switch m.Kind {
	case kindAggregate:
		class = classBadAggregate
	case kindPass:
		class = classBadPass
	case kindExtend:
		class = classBadExtend
	case kindDeadlock:
		class = classBadDeadlock
	}
	e.judge(m)
	return e.protocolErr(m.From, class, m.Seq)
}

// strayKinds are the protocol kinds judged against a live launch window.
var strayKinds = append([]string{kindAggregate, kindPass, kindExtend, kindDeadlock}, stanceKinds...)

// judgeBacklog reports each finding and stray protocol message stored since the last check.
// The transcript loop sees them only after the job, and a job often ends on a stopping done.
func (e *engine) judgeBacklog() error {
	e.mu.Lock()
	from := e.backlog
	e.mu.Unlock()
	msgs, err := e.readOn(e.child, from, append([]string{kindFinding}, strayKinds...))
	if err != nil {
		return e.busErr(err)
	}
	for _, m := range msgs {
		if m.Kind == kindFinding {
			err = e.judgeFinding(m)
		} else {
			err = e.judgeStray(m)
		}
		if err != nil {
			return err
		}
	}
	if len(msgs) > 0 {
		e.mu.Lock()
		e.backlog = max(e.backlog, msgs[len(msgs)-1].Seq)
		e.mu.Unlock()
	}
	return nil
}

// finishSet writes the set record for a set whose recipients have all exited or timed out, settles its findings, and runs the follow-up.
func (e *engine) finishSet(turn client.Message, seen int64) error {
	if e.windingDown() {
		return nil
	}
	if err := e.stopForNewDone(seen); err != nil {
		return err
	}
	if err := e.judgeReplies(turn); err != nil {
		return err
	}
	e.holdHandoffs(true)
	err := e.closeSet(turn)
	if err == nil {
		err = e.judgeBacklog()
	}
	if err == nil {
		err = e.settleFindings(turn, false)
	}
	e.holdHandoffs(false)
	if err != nil {
		return err
	}
	if err := e.halting(); err != nil || e.windingDown() {
		return err
	}
	return e.followUp(turn, seen)
}

// closeSet writes the set record: the turn and the set's valid findings. A set with one finding also gets its grouping.
func (e *engine) closeSet(turn client.Message) error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	var findings []int64
	for _, f := range l.findingsOf(turn.Seq) {
		findings = append(findings, f.Seq)
	}
	_, err = e.writeRecord(client.SetRecord{Chat: e.name, Turn: turn.Seq, Findings: findings})
	return err
}

// resumeSet continues a set an earlier process finished: its open discussion restarts, a missing fix runs again,
// and the follow-up runs unless the target already posted after the discussions ended.
func (e *engine) resumeSet(turn client.Message, seen int64) error {
	e.holdHandoffs(true)
	err := e.settleFindings(turn, true)
	e.holdHandoffs(false)
	if err != nil {
		return err
	}
	if err := e.halting(); err != nil || e.windingDown() {
		return err
	}
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	if l.followedUp(turn) {
		return nil
	}
	return e.followUp(turn, seen)
}

// judgeReplies reports each live recipient of the set that sent no answer to the turn.
// A recipient that timed out already has its failure sent. The derived transaction id stores each report once.
func (e *engine) judgeReplies(turn client.Message) error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	for _, name := range l.unanswered(turn) {
		if e.localStatus(name) == statusTimedOut {
			continue
		}
		if err := e.factErr(name, classNoReply, turn.Seq, factTx(classNoReply, name, seqText(turn.Seq))); err != nil {
			return err
		}
	}
	return nil
}

// aggregateSet launches the acting seat to drop duplicate findings, then writes the set's grouping record.
// A seat that leaves no single valid aggregate makes each finding its own issue, so duplicates cost discussions and nothing is lost.
func (e *engine) aggregateSet(turn client.Message, findings []client.Message) error {
	seqs := make([]int64, len(findings))
	for i, f := range findings {
		seqs[i] = f.Seq
	}
	seat, err := e.actingOrStop()
	if err != nil {
		return err
	}
	w, err := e.launchWindow(seat, launchAggregate, turn.Seq, e.aggregatePrompt(seat, turn, findings))
	if err != nil {
		return err
	}
	if !w.started && e.quiet() {
		return e.halting()
	}
	groups := singles(seqs)
	aggs := w.of(kindAggregate)
	e.judge(aggs...)
	failed := e.localStatus(seat) == statusTimedOut
	switch {
	case len(aggs) == 1:
		if g, ok := aggregate(aggs[0], seqs); ok && concerns(aggs[0], turn.Seq) {
			groups = g
		} else if err := e.protocolErr(seat, classBadAggregate, aggs[0].Seq); err != nil {
			return err
		}
	case len(aggs) > 1:
		for _, m := range aggs {
			if err := e.protocolErr(seat, classBadAggregate, m.Seq); err != nil {
				return err
			}
		}
	case w.started && !failed:
		if err := e.protocolErr(seat, classNoAggregate, turn.Seq); err != nil {
			return err
		}
	}
	if err := e.judgeBacklog(); err != nil {
		return err
	}
	if e.quiet() {
		return e.halting()
	}
	if _, err := e.writeRecord(client.GroupingRecord{Chat: e.name, Turn: turn.Seq, Drops: drops(groups)}); err != nil {
		return err
	}
	for _, g := range groups {
		e.events.Info("issue", "seq", g[0], "dropped", seqList(g[1:]))
	}
	return nil
}

// settleFindings runs the set's discussions one at a time in seq order, after its grouping.
// A set with findings waits until every leftover has exited and reads the transcript again, so a fixed a leftover sent counts.
func (e *engine) settleFindings(turn client.Message, resumed bool) error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	if len(l.findingsOf(turn.Seq)) == 0 {
		return nil
	}
	if err := e.awaitLeftovers(); err != nil {
		return err
	}
	if l, err = e.ledgerOn(e.child); err != nil {
		return e.busErr(err)
	}
	if l.needsAggregate(turn.Seq) {
		if err := e.aggregateSet(turn, l.findingsOf(turn.Seq)); err != nil {
			return err
		}
		if l, err = e.ledgerOn(e.child); err != nil {
			return e.busErr(err)
		}
	}
	if !l.isGrouped(turn.Seq) {
		return e.halting()
	}
	restart := resumed
	for _, f := range l.findingsOf(turn.Seq) {
		if e.quiet() {
			return e.halting()
		}
		if s, ok := l.settledOf(f.Seq); ok {
			if err := e.fixSettled(l, f, s); err != nil {
				return err
			}
			continue
		}
		if err := e.discuss(f, restart); err != nil {
			return err
		}
		restart = false
	}
	return nil
}

// fixSettled finishes a settled change with no fix record. A creditable fixed becomes the fix record, so a change
// already applied is not launched again. Only a change with none gets its fix launch again.
func (e *engine) fixSettled(l ledger, f client.Message, s client.Settle) error {
	if !changes(s) || l.hasFixRecord(f.Seq) {
		return nil
	}
	if fixed, ok := l.creditable(f.Seq); ok {
		_, err := e.writeRecord(client.FixRecord{Chat: e.name, Finding: f.Seq, Fixed: fixed})
		return err
	}
	return e.fix(l, f.Seq, f.From, s.Proposal)
}

func (e *engine) syncDead(d *discussion) {
	for _, name := range d.roster {
		if e.localStatus(name) == statusTimedOut {
			d.markDead(name)
		}
	}
}

// discuss runs one finding until it settles and is fixed, or the run stops. A resumed discussion restarts, and run
// notes the restart in its thread before its first launch when the thread holds an earlier stance.
func (e *engine) discuss(f client.Message, resumed bool) error {
	d := newDiscussion(rosterNames(e.roster), e.maxSays, f.Seq, f.From)
	e.events.Info("finding", "seq", f.Seq, "from", f.From)
	pass := ""
	for {
		if e.quiet() {
			return e.halting()
		}
		e.syncDead(d)
		if d.settled() {
			return e.settle(d)
		}
		speaker := ""
		if pass != "" && d.eligible(pass) {
			speaker = pass
		}
		pass = ""
		if speaker == "" {
			if next, ok := d.next(); ok {
				speaker = next
			}
		}
		if resumed {
			resumed = false
			restarted, err := e.noteRestart(f)
			if err != nil {
				return err
			}
			d.restarted = restarted
		}
		if speaker == "" {
			more, err := e.stall(d)
			if err != nil || !more {
				return err
			}
			continue
		}
		l, err := e.ledgerOn(e.child)
		if err != nil {
			return e.busErr(err)
		}
		w, err := e.launchWindow(speaker, launchDiscussion, d.finding, e.discussionPrompt(speaker, d, l))
		if err != nil {
			return err
		}
		if !w.started {
			if e.localStatus(speaker) == statusTimedOut {
				continue
			}
			return e.halting()
		}
		d.spend(speaker)
		pass, err = e.judgeTurn(d, speaker, w)
		if err != nil {
			return err
		}
		if err := e.judgeBacklog(); err != nil {
			return err
		}
	}
}

// historyBoundary is the last seq a continuation treats as history: the later of the head when it started and each
// leftover's recorded end. It is complete only once every leftover has exited.
func (e *engine) historyBoundary() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	boundary := e.historyHead
	for _, end := range e.leftoverEnds {
		if end != math.MaxInt64 {
			boundary = max(boundary, end)
		}
	}
	return boundary
}

// noteRestart sends run's restarted into the thread of finding f when that thread holds a stance at or before the
// history boundary, and returns its seq. It returns zero when no stance is discounted. The caller has waited for every
// leftover. The transaction id is fixed by the finding and the boundary, so a retry stores one copy and a later
// continuation sends its own. A stored copy that states the same finding is kept, whatever its body says.
func (e *engine) noteRestart(f client.Message) (int64, error) {
	boundary := e.historyBoundary()
	stances, err := e.readThreads(e.child, []int64{f.Seq}, stanceKinds)
	if err != nil {
		return 0, e.busErr(err)
	}
	if !slices.ContainsFunc(stances, func(m client.Message) bool { return m.Seq <= boundary }) {
		return 0, nil
	}
	tx := "restarted/" + seqText(f.Seq) + "/" + seqText(boundary)
	seq, fresh, err := e.send(post{kind: kindRestarted, from: fromRun, to: rosterNames(e.roster), body: restartNotice(f), re: f.Seq, tx: tx})
	if refusedFor(err, bus.ReasonKeyConflict) {
		stored, ok, rerr := e.storedRestart(f.Seq, tx)
		if rerr != nil {
			return 0, rerr
		}
		if ok {
			return stored, nil
		}
	}
	if err != nil {
		return 0, err
	}
	if fresh {
		e.events.Info("restarted", "seq", f.Seq)
	}
	return seq, nil
}

// storedRestart returns the seq of the restarted stored under tx when run sent it about finding.
func (e *engine) storedRestart(finding int64, tx string) (int64, bool, error) {
	msgs, err := e.readOn(e.root, 0, []string{kindRestarted})
	if err != nil {
		return 0, false, err
	}
	for _, m := range msgs {
		if m.TxID == tx && m.From == fromRun && concerns(m, finding) {
			return m.Seq, true, nil
		}
	}
	return 0, false, nil
}

// restartNotice is the restarted body, built only from the finding. Nothing parses it.
func restartNotice(f client.Message) string {
	return fmt.Sprintf("Discussion of %s restarted when the run was continued. Stances before this message do not count.", findingSubject(f))
}

// findingSubject names a finding by its title and seq, or by its seq alone when its body has no text.
func findingSubject(f client.Message) string {
	if title := titleOf(f.Body); title != "" {
		return fmt.Sprintf("\"%s\" (finding %d)", title, f.Seq)
	}
	return fmt.Sprintf("finding %d", f.Seq)
}

// judgeTurn rules on one discussion launch and returns the member its accepted pass names.
// A speaker that ended timed-out already has its failure sent, so its stance count is not a protocol error
// and its pass is ignored. A single stance it stored is still judged.
func (e *engine) judgeTurn(d *discussion, speaker string, w window) (string, error) {
	stances := w.of(stanceKinds...)
	passes := w.of(kindPass)
	e.judge(stances...)
	e.judge(passes...)
	failed := e.localStatus(speaker) == statusTimedOut
	switch len(stances) {
	case 0:
		if failed {
			break
		}
		if err := e.protocolErr(speaker, classNoStance, d.finding); err != nil {
			return "", err
		}
	case 1:
		s := stances[0]
		if !concerns(s, d.finding) || !d.stance(speaker, s.Kind, s.Seq) {
			if err := e.protocolErr(speaker, classBadStance, s.Seq); err != nil {
				return "", err
			}
			break
		}
		e.events.Info("stance", "kind", s.Kind, "from", speaker, "seq", s.Seq)
	default:
		if failed {
			break
		}
		if err := e.protocolErr(speaker, classExtraStance, d.finding); err != nil {
			return "", err
		}
	}
	if len(passes) == 0 || failed {
		return "", nil
	}
	if len(passes) > 1 || len(stances) != 1 || len(passes[0].To) != 1 || !concerns(passes[0], d.finding) || !d.passable(speaker, passes[0].To[0]) {
		for _, p := range passes {
			if err := e.protocolErr(speaker, classBadPass, p.Seq); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	to := passes[0].To[0]
	switch e.takeTurn() {
	case turnWindingDown:
		return "", nil
	case turnCapped:
		return "", e.haltRun(classTurnCap)
	}
	e.events.Info("pass", "to", to, "from", speaker)
	return to, nil
}

// settle writes the settle record and announces it before any fix launch, then has the finder apply a settled change.
func (e *engine) settle(d *discussion) error {
	res, err := e.writeRecord(client.SettleRecord{Chat: e.name, Finding: d.finding, Proposal: d.proposal, ProposalKind: d.kind})
	if err != nil {
		return err
	}
	if res.Settle == nil {
		return errors.New("record: the settle result holds no settle")
	}
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	if err := e.announce(l, *res.Settle); err != nil {
		return err
	}
	e.events.Info("settled", "seq", d.finding)
	if !d.change() {
		return nil
	}
	return e.fix(l, d.finding, d.finder, d.proposal)
}

// actingSeat is the seat until it is timed-out, then the backup. Empty means nobody is eligible.
func (e *engine) actingSeat() (string, error) {
	return e.followTarget(e.seat)
}

// actingOrStop returns the acting seat, or stops the run with no backup.
func (e *engine) actingOrStop() (string, error) {
	seat, err := e.actingSeat()
	if err != nil || seat != "" {
		return seat, err
	}
	return "", e.haltRun(classNoBackup)
}

// fix launches the finder to apply the agreed proposal and writes the fix record for the first counted fixed.
// A launch with no fixed for the finding hands the fix to the acting seat once.
func (e *engine) fix(l ledger, finding int64, finder string, proposal int64) error {
	w, err := e.launchWindow(finder, launchFix, finding, e.fixPrompt(finder, l, finding, proposal))
	if err == nil {
		err = e.judgeBacklog()
	}
	if err != nil {
		return err
	}
	if m, ok := w.fixed(finding); ok {
		return e.fixed(finding, m, finder)
	}
	if e.quiet() {
		return e.halting()
	}
	seat, err := e.actingOrStop()
	if err != nil {
		return err
	}
	w, err = e.launchWindow(seat, launchFix, finding, e.fixPrompt(seat, l, finding, proposal))
	if err == nil {
		err = e.judgeBacklog()
	}
	if err != nil {
		return err
	}
	if m, ok := w.fixed(finding); ok {
		return e.fixed(finding, m, seat)
	}
	if e.quiet() {
		return e.halting()
	}
	return e.haltProtocol(seat, classNoFix, finding)
}

// fixed writes the fix record for a counted fixed and its event.
func (e *engine) fixed(finding int64, m client.Message, from string) error {
	if _, err := e.writeRecord(client.FixRecord{Chat: e.name, Finding: finding, Fixed: m.Seq}); err != nil {
		return err
	}
	e.events.Info("fixed", "seq", finding, "from", from)
	return nil
}

// stall launches the acting seat to extend or deadlock. It reports whether the discussion continues.
// A seat that ends timed-out with no single decision hands the stall to the backup.
func (e *engine) stall(d *discussion) (bool, error) {
	e.events.Info("stall", "seq", d.finding)
	for {
		seat, err := e.actingOrStop()
		if err != nil {
			return false, err
		}
		l, err := e.ledgerOn(e.child)
		if err != nil {
			return false, e.busErr(err)
		}
		w, err := e.launchWindow(seat, launchStall, d.finding, e.stallPrompt(seat, d, l))
		if err != nil {
			return false, err
		}
		if !w.started {
			if e.quiet() {
				return false, e.halting()
			}
			// The seat timed out before its process started, so the backup decides.
			continue
		}
		failed := e.localStatus(seat) == statusTimedOut
		extends := w.of(kindExtend)
		deadlocks := w.of(kindDeadlock)
		e.judge(extends...)
		e.judge(deadlocks...)
		if err := e.judgeBacklog(); err != nil {
			return false, err
		}
		decided := len(extends)+len(deadlocks) == 1
		if decided && len(deadlocks) == 1 && !concerns(deadlocks[0], d.finding) {
			if err := e.protocolErr(seat, classBadDeadlock, deadlocks[0].Seq); err != nil {
				return false, err
			}
			decided = false
		}
		if !decided {
			// A seat that timed out already has its failure sent, so the backup decides.
			if failed {
				if e.quiet() {
					return false, e.halting()
				}
				continue
			}
			return false, e.haltProtocol(seat, classNoDecision, d.finding)
		}
		if len(deadlocks) == 1 {
			e.events.Info("deadlock", "seq", d.finding, "from", seat)
			if _, err := e.writeRecord(client.HaltRecord{Chat: e.name, Finding: d.finding}); err != nil {
				return false, err
			}
			return false, e.report(d)
		}
		return e.extend(d, seat, extends[0])
	}
}

// extend refreshes the budget of each live roster name in the extend's to. Each other name is reported.
// An extend whose re names another message refreshes nobody and is reported like one addressed to nobody.
// Every extend counts toward the turn cap, including one that refreshes nobody.
func (e *engine) extend(d *discussion, seat string, ext client.Message) (bool, error) {
	var refreshed []string
	addressed := len(ext.To) > 0 && concerns(ext, d.finding)
	if addressed {
		e.syncDead(d)
		var rejected []string
		refreshed, rejected = d.extend(ext.To)
		for _, name := range rejected {
			if err := e.protocolErr(name, classBadExtend, ext.Seq); err != nil {
				return false, err
			}
		}
	} else if err := e.protocolErr(seat, classBadExtend, ext.Seq); err != nil {
		return false, err
	}
	switch e.takeTurn() {
	case turnWindingDown:
		return false, nil
	case turnCapped:
		return false, e.haltRun(classTurnCap)
	}
	if len(refreshed) == 0 {
		return true, nil
	}
	e.events.Info("extend", "seq", d.finding, "to", strings.Join(refreshed, " "))
	return true, nil
}

// report launches the acting seat to post the outcome: hold done after a deadlock. d is nil when a continuation reports again.
func (e *engine) report(d *discussion) error {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return e.busErr(err)
	}
	for {
		seat, err := e.actingOrStop()
		if err != nil {
			return err
		}
		finding, _ := l.halted()
		w, err := e.launchWindow(seat, launchReport, finding, e.reportPrompt(seat, d, l))
		if err != nil {
			return err
		}
		if !w.started {
			if e.quiet() {
				return e.halting()
			}
			continue
		}
		done, stop, err := e.firstStop(w.of(kindDone))
		if err != nil {
			return err
		}
		if stop {
			return e.finishDone(done)
		}
		if e.quiet() {
			return e.halting()
		}
		return e.haltProtocol(seat, classNoReport, finding)
	}
}

// reportAgain answers a halt record with no stopping done: the report launch runs again and nothing else.
func (e *engine) reportAgain() (bool, error) {
	l, err := e.ledgerOn(e.child)
	if err != nil {
		return false, e.busErr(err)
	}
	if _, ok := l.halted(); !ok {
		return false, nil
	}
	if err := e.awaitLeftovers(); err != nil {
		return true, err
	}
	return true, e.report(nil)
}

// reportStop reads the stop result from the messages and records before the done the stop record names, and keeps it
// for the result. An unsettled stop with no halt sends one unsettled error about that done, under a derived
// transaction id. Any outcome but done is ErrUnresolved.
func (e *engine) reportStop() error {
	r, err := e.readStop(e.root)
	if err != nil {
		return err
	}
	if r == nil {
		return errors.New("closed with no stop record")
	}
	e.stopRes = r
	if r.Outcome == outcomeUnsettled {
		if err := e.factErr("", classUnsettled, r.Done, factTx(classUnsettled, seqText(r.Done))); err != nil {
			return err
		}
	}
	if r.Outcome != outcomeDone {
		return ErrUnresolved
	}
	return nil
}

// readStop is the stop result at the done the stop record names, or nil when the run holds no stop record.
func (e *engine) readStop(ctx context.Context) (*StopResult, error) {
	e.mu.Lock()
	_, ok := e.recs.stopped()
	e.mu.Unlock()
	if !ok {
		return nil, nil
	}
	l, err := e.ledgerOn(ctx)
	if err != nil {
		return nil, err
	}
	stop, _ := l.recs.stopped()
	return l.stopResultOf(stop.Done), nil
}

// recordedStop is the stop result for the run's result: the one reportStop kept, or else one read now for a run that
// stopped after its stop record was stored, such as on a lost lease. The read is bounded on its own clock so a signal
// does not prevent it, and a failed read is reported on stderr and leaves the stop result out.
func (e *engine) recordedStop() *StopResult {
	if e.stopRes != nil {
		return e.stopRes
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.root), releaseLimit)
	defer cancel()
	r, err := e.readStop(ctx)
	if err != nil {
		_ = e.show(fmt.Errorf("stop result: %w", err))
		return nil
	}
	return r
}

func seqText(seq int64) string {
	return strconv.FormatInt(seq, 10)
}

func seqList(seqs []int64) string {
	parts := make([]string, len(seqs))
	for i, s := range seqs {
		parts[i] = seqText(s)
	}
	return strings.Join(parts, " ")
}

func nameList(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, " ")
}

// mention names m in prose: its sender, its kind, and its title, then its seq in brackets.
func mention(m client.Message) string {
	if title := titleOf(m.Body); title != "" {
		return fmt.Sprintf("%s's %s \"%s\" (seq %d)", m.From, m.Kind, title, m.Seq)
	}
	return fmt.Sprintf("%s's %s (seq %d)", m.From, m.Kind, m.Seq)
}

// titled names m by its title then its seq in brackets, or by its kind when its body has no text.
func titled(m client.Message) string {
	if title := titleOf(m.Body); title != "" {
		return fmt.Sprintf("\"%s\" (seq %d)", title, m.Seq)
	}
	return fmt.Sprintf("%s (seq %d)", m.Kind, m.Seq)
}

// mention names the message at seq as mention does, or by its seq alone when the ledger does not hold it.
func (l ledger) mention(seq int64) string {
	if m, ok := l.bySeq[seq]; ok {
		return mention(m)
	}
	return fmt.Sprintf("message (seq %d)", seq)
}

// titled names the message at seq as titled does, or by its seq alone when the ledger does not hold it.
func (l ledger) titled(seq int64) string {
	if m, ok := l.bySeq[seq]; ok {
		return titled(m)
	}
	return fmt.Sprintf("message (seq %d)", seq)
}

// listNote writes label and one line for each item, or label and none.
func listNote(b *strings.Builder, label string, items []string) {
	if len(items) == 0 {
		fmt.Fprintf(b, "%s: none.\n", label)
		return
	}
	fmt.Fprintf(b, "%s:\n", label)
	for _, item := range items {
		fmt.Fprintf(b, "- %s\n", item)
	}
}

// threadRead writes the one read a protocol prompt gives: the whole thread of each root, unnamed and unfiltered, so
// the member sees its own messages and every reply whatever its session still holds.
func (e *engine) threadRead(b *strings.Builder, what string, roots []int64) {
	fmt.Fprintf(b, "Read %s with: hotseat chat read %s", what, e.name)
	for _, root := range roots {
		fmt.Fprintf(b, " --thread %d", root)
	}
	b.WriteString(" --limit 200\n")
}

// sendCommand writes the send command a prompt gives for what, with the re run judges it by, then each extra flag.
func (e *engine) sendCommand(b *strings.Builder, what, name, kind string, re int64, flags ...string) {
	fmt.Fprintf(b, "Send %s with: hotseat chat send %s --from %s --kind %s --re %d", what, e.name, name, kind, re)
	for _, f := range flags {
		b.WriteString(" " + f)
	}
	b.WriteString(", then --to and the body.\n")
}

// openSend writes a send command for a turn or a done. Those kinds take no re, and sendCommand always adds one.
func (e *engine) openSend(b *strings.Builder, what, name, kind, rest string) {
	fmt.Fprintf(b, "Send %s with: hotseat chat send %s --from %s --kind %s%s\n", what, e.name, name, kind, rest)
}

// turnSend writes the send command for a turn. The seat chooses the mode, because a turn has no default one.
func (e *engine) turnSend(b *strings.Builder, name string) {
	e.openSend(b, "the turn", name, kindTurn, " --attr "+attrMode+"=<"+modeParallel+" or "+modeSerial+">, then --to and the body.")
}

// discussionRoots are the roots of the thread read about finding: the finding and each duplicate dropped into it.
func discussionRoots(l ledger, finding int64) []int64 {
	return append([]int64{finding}, l.duplicatesOf(finding)...)
}

func (e *engine) discussionPrompt(name string, d *discussion, l ledger) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s in chat %s.\n", name, e.name)
	fmt.Fprintf(&b, "This is a discussion launch for %s.\n", l.mention(d.finding))
	proposalNote(&b, d, l)
	duplicatesNote(&b, l, d.finding)
	e.threadRead(&b, "the discussion", discussionRoots(l, d.finding))
	restartNote(&b, d)
	if d.dead[d.proposer] {
		fmt.Fprintf(&b, "The proposer %s is timed-out. propose or dismiss is how you change the proposal.\n", d.proposer)
	}
	if name == d.proposer {
		b.WriteString("You are the proposer. Send exactly one stance: stand to keep the proposal and answer the objection, propose to amend it, or dismiss to withdraw it.\n")
	} else {
		b.WriteString("Send exactly one stance: agree, object, propose, or dismiss.\n")
	}
	fmt.Fprintf(&b, "Address the stance to every roster name: %s.\n", strings.Join(d.roster, " "))
	b.WriteString("When you need one member's answer next, also send one pass addressed to that one member. Do not use turn for this.\n")
	e.sendCommand(&b, "the stance", name, "<stance>", d.finding)
	e.sendCommand(&b, "a pass", name, kindPass, d.finding)
	return b.String()
}

// proposalNote names the discussion's current proposal as run tracks it, so no member rebuilds it from the thread.
func proposalNote(b *strings.Builder, d *discussion, l ledger) {
	if d.proposal == d.finding {
		fmt.Fprintf(b, "The current proposal is the finding itself, from %s (seq %d).\n", d.proposer, d.proposal)
		return
	}
	fmt.Fprintf(b, "The current proposal is %s.\n", l.mention(d.proposal))
}

// duplicatesNote names the findings the seat dropped as finding's issue. They are read for what they add and get no discussion of their own.
func duplicatesNote(b *strings.Builder, l ledger, finding int64) {
	dups := l.duplicatesOf(finding)
	if len(dups) == 0 {
		return
	}
	b.WriteString("The acting seat dropped these findings as the same issue. A proposal covers every location they name:\n")
	for _, seq := range dups {
		fmt.Fprintf(b, "- %s\n", l.mention(seq))
	}
}

// restartNote names run's restarted message when one discounts the thread's earlier stances.
func restartNote(b *strings.Builder, d *discussion) {
	if d.restarted == 0 {
		return
	}
	fmt.Fprintf(b, "This discussion restarted when the run was continued. Only stances after run's restarted message (seq %d) count.\n", d.restarted)
}

func (e *engine) aggregatePrompt(name string, turn client.Message, findings []client.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s in chat %s.\n", name, e.name)
	fmt.Fprintf(&b, "This is an aggregate launch for the set opened by %s. You are the acting seat. Discussion has not started.\n", mention(turn))
	items := make([]string, len(findings))
	for i, f := range findings {
		items[i] = mention(f)
	}
	listNote(&b, "The set's findings", items)
	e.threadRead(&b, "the set", []int64{turn.Seq})
	b.WriteString("Read every finding. Two findings are duplicates when they describe the same issue, even when one names more locations than the other.\n")
	fmt.Fprintf(&b, "Send exactly one aggregate addressed to every roster name: %s.\n", strings.Join(rosterNames(e.roster), " "))
	b.WriteString("Give one group attribute per issue: the seq of the finding to keep, then the seq of each duplicate it drops, separated by spaces. Keep the most complete finding.\n")
	b.WriteString("Every finding listed above is in exactly one group. A finding with no duplicate is a group of its own. Repeat --attr once for each group.\n")
	b.WriteString("The body is a short Markdown report of the same groups: one heading per issue that names the issue in words and lists its seqs, and for each duplicate one sentence saying why it is the same issue.\n")
	b.WriteString("The group attributes decide what run drops. The report is for the reader, and run does not read it.\n")
	b.WriteString("Do not rewrite a finding, take a stance, pass, or edit the document. Each kept finding is discussed in seq order.\n")
	e.sendCommand(&b, "the aggregate", name, kindAggregate, turn.Seq, `--attr "`+attrGroup+`=<kept seq> <duplicate seq>..."`)
	return b.String()
}

func (e *engine) stallPrompt(name string, d *discussion, l ledger) string {
	asks := l.asksOf(d.finding)
	agreed, not := d.split()
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s in chat %s.\n", name, e.name)
	fmt.Fprintf(&b, "This is a stall launch for %s. The speaker order found nobody and the finding has not settled. You are the acting seat and you decide.\n", l.mention(d.finding))
	proposalNote(&b, d, l)
	fmt.Fprintf(&b, "agreed: %s\nnot agreed: %s\nobjecting: %s\nout of budget: %s\ntimed-out: %s\n",
		nameList(agreed), nameList(not), nameList(d.objectors()), nameList(d.outOfBudget()), nameList(e.timedOut()))
	duplicatesNote(&b, l, d.finding)
	if len(asks) > 0 {
		listNote(&b, "Asks sent during this discussion", mentions(l, asks))
	}
	e.threadRead(&b, "the discussion", append(discussionRoots(l, d.finding), asks...))
	restartNote(&b, d)
	b.WriteString("Send exactly one of these, not both:\n")
	b.WriteString("- extend with to naming each member whose budget is refreshed. The discussion continues from the same proposal and agreements.\n")
	fmt.Fprintf(&b, "- deadlock addressed to every roster name and owner: %s owner. The run stops.\n", strings.Join(d.roster, " "))
	e.sendCommand(&b, "the extend or deadlock", name, "<extend or deadlock>", d.finding)
	return b.String()
}

func mentions(l ledger, seqs []int64) []string {
	out := make([]string, len(seqs))
	for i, seq := range seqs {
		out[i] = l.mention(seq)
	}
	return out
}

func titles(l ledger, seqs []int64) []string {
	out := make([]string, len(seqs))
	for i, seq := range seqs {
		out[i] = l.titled(seq)
	}
	return out
}

func (e *engine) fixPrompt(name string, l ledger, finding, proposal int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s in chat %s.\n", name, e.name)
	fmt.Fprintf(&b, "This is a fix launch for %s.\n", l.mention(finding))
	if proposal == finding {
		fmt.Fprintf(&b, "The roster agreed the finding itself, from %s (seq %d).", l.sender(finding), finding)
	} else {
		fmt.Fprintf(&b, "The roster agreed %s.", l.mention(proposal))
	}
	b.WriteString(" run's settled message in the thread has the same proposal as its re.\n")
	e.threadRead(&b, "the discussion", discussionRoots(l, finding))
	b.WriteString("Apply the agreed proposal. You decide how to apply it. The decision to fix is made.\n")
	fmt.Fprintf(&b, "Then send fixed addressed to every roster name: %s. The body says what changed. Do not pass.\n", strings.Join(rosterNames(e.roster), " "))
	e.sendCommand(&b, "the fixed", name, kindFixed, finding)
	return b.String()
}

// reportPrompt carries the deadlock and the state of every finding. d is nil when a continuation reports again.
func (e *engine) reportPrompt(name string, d *discussion, l ledger) string {
	finding, _ := l.halted()
	asks := l.asksOf(finding)
	var settled, fixed, undiscussed []int64
	for _, f := range l.findings() {
		s, ok := l.settledOf(f.Seq)
		switch {
		case ok && changes(s) && !l.needsFix(f.Seq):
			fixed = append(fixed, f.Seq)
			settled = append(settled, f.Seq)
		case ok:
			settled = append(settled, f.Seq)
		case f.Seq != finding:
			undiscussed = append(undiscussed, f.Seq)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s in chat %s.\n", name, e.name)
	fmt.Fprintf(&b, "This is a report launch. A deadlock on %s stopped the run.\n", l.mention(finding))
	if d != nil {
		_, not := d.split()
		proposalNote(&b, d, l)
		fmt.Fprintf(&b, "disagree: %s\n", nameList(not))
	} else {
		b.WriteString("The discussion before the run was continued is in the thread.\n")
	}
	listNote(&b, "Settled findings", titles(l, settled))
	listNote(&b, "Fixed findings", titles(l, fixed))
	listNote(&b, "Undiscussed findings", titles(l, undiscussed))
	listNote(&b, "Dropped duplicates", titles(l, l.droppedAll()))
	fmt.Fprintf(&b, "timed-out: %s\n", nameList(e.timedOut()))
	if len(asks) > 0 {
		listNote(&b, "Asks sent during the deadlocked discussion", mentions(l, asks))
	}
	e.threadRead(&b, "the deadlocked discussion", append([]int64{finding}, asks...))
	b.WriteString("Send done addressed to owner. The body starts with outcome: hold and then a report that lists the deadlocked finding, who disagrees, the settled and fixed findings, each undiscussed finding, each dropped duplicate, the timed-out members, and each ask. Name each message by its title with its seq in brackets.\n")
	e.openSend(&b, "the done", name, kindDone, " --to owner, then the body.")
	return b.String()
}

func (e *engine) timedOut() []string {
	var out []string
	for _, a := range e.roster {
		if e.localStatus(a.name) == statusTimedOut {
			out = append(out, a.name)
		}
	}
	return out
}
