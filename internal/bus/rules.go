// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/p3bot/hotseat/internal/store"
)

func validName(s string) bool {
	if len(s) < 1 || len(s) > MaxNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '-':
		default:
			return false
		}
	}
	return true
}

func requireChat(name string) error {
	if name == "" {
		return rule(ReasonChatRequired)
	}
	if !validName(name) {
		return rule(ReasonBadChat)
	}
	return nil
}

func requireParticipant(name string) error {
	if !validName(name) {
		return rule(ReasonBadName)
	}
	return nil
}

func parseTo(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, rule(ReasonToRequired)
	}
	var names []string
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&names); err != nil {
		return nil, rule(ReasonToShape)
	}
	if dec.More() {
		return nil, rule(ReasonToShape)
	}
	if err := validateTo(names); err != nil {
		return nil, err
	}
	return names, nil
}

func validateTo(names []string) error {
	if len(names) == 1 && names[0] == valueAll {
		return nil
	}
	for _, n := range names {
		if n == valueAll {
			return rule(ReasonToAllMixed)
		}
		if !validName(n) {
			return rule(ReasonToBadName)
		}
	}
	return nil
}

// waitLimit is the caller's deadline.
// set is false when the field was omitted or empty.
// abs is an RFC3339 end time in at. Otherwise rel is a duration from arrival.
type waitLimit struct {
	set bool
	abs bool
	at  time.Time
	rel time.Duration
}

// remaining is how long this call may still block, measured on the bus clock.
// An absolute end time already past is zero.
func (w waitLimit) remaining(now time.Time) time.Duration {
	if w.abs {
		d := w.at.Sub(now)
		if d < 0 {
			return 0
		}
		return d
	}
	return w.rel
}

func parseDeadline(raw json.RawMessage) (waitLimit, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return waitLimit{}, nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return waitLimit{}, rule(ReasonDeadline)
	}
	if text == "" {
		return waitLimit{}, nil
	}
	d, err := time.ParseDuration(text)
	if err == nil {
		if d < 0 {
			return waitLimit{}, rule(ReasonDeadline)
		}
		return waitLimit{set: true, rel: d}, nil
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return waitLimit{}, rule(ReasonDeadline)
	}
	return waitLimit{set: true, abs: true, at: at}, nil
}

// decideWait reports the wait result. pending is true when the caller must block.
// msgs are the messages with seq greater than the cursor, oldest first.
// Chat status is not an end. A wait ends on the first message f keeps.
// A named wait returns every message through the match. An unnamed wait returns only the match.
func decideWait(msgs []store.Message, f filter) (Result, bool) {
	for i, m := range msgs {
		if !f.keeps(m) {
			continue
		}
		span := []store.Message{m}
		if f.hasName {
			span = msgs[:i+1]
		}
		return Result{Outcome: OutcomeOK, Messages: span, MatchSeq: m.Seq}, false
	}
	return Result{}, true
}

// filter is the name and kinds filter that read and wait share.
type filter struct {
	name     string
	hasName  bool
	kinds    []string
	hasKinds bool
}

func (f filter) validate() error {
	if f.hasName {
		if err := requireParticipant(f.name); err != nil {
			return err
		}
	}
	return validateKinds(f.kinds, f.hasKinds)
}

// keeps reports whether m is addressed to the name when one is set and is of a listed kind when kinds are set.
func (f filter) keeps(m store.Message) bool {
	if f.hasName && !addressed(m, f.name) {
		return false
	}
	return !f.hasKinds || slices.Contains(f.kinds, m.Kind)
}

// readQuery is one read's filters. With hasThreads, only each root in threads and
// every message whose re chain reaches a root is a candidate for the page.
type readQuery struct {
	filter
	cursor     int64
	limit      int
	threads    []int64
	hasThreads bool
}

// readPage collects one read result. It skips a message at or below the cursor and one the filter
// does not keep, and a thread read first skips a message outside the threads.
// Skipped messages do not count toward limit.
type readPage struct {
	q       readQuery
	members map[int64]bool
	msgs    []store.Message
	more    bool
}

func newReadPage(q readQuery) *readPage {
	p := &readPage{q: q, msgs: make([]store.Message, 0)}
	if q.hasThreads {
		p.members = make(map[int64]bool, len(q.threads))
		for _, r := range q.threads {
			p.members[r] = true
		}
	}
	return p
}

// take adds m when it matches and the page has room, and reports whether to keep scanning.
// The scan goes past a full page only to find one further match, which sets more and is not kept.
// Thread membership is decided before the cursor, name, and kinds filters,
// so a hidden message still carries membership to its replies.
func (p *readPage) take(m store.Message) bool {
	if p.members != nil {
		if !p.members[m.Seq] && (m.Re == nil || !p.members[*m.Re]) {
			return true
		}
		p.members[m.Seq] = true
	}
	if m.Seq <= p.q.cursor {
		return true
	}
	if !p.q.keeps(m) {
		return true
	}
	if len(p.msgs) == p.q.limit {
		p.more = true
		return false
	}
	p.msgs = append(p.msgs, m)
	return true
}

func selectRead(msgs []store.Message, q readQuery) ([]store.Message, bool) {
	p := newReadPage(q)
	for _, m := range msgs {
		if !p.take(m) {
			break
		}
	}
	return p.msgs, p.more
}

// addressed reports whether a named waiter or a named read includes m.
// The sender is excluded. Empty to is not a match. all matches every other name.
func addressed(m store.Message, name string) bool {
	if m.From == name {
		return false
	}
	if len(m.To) == 1 && m.To[0] == valueAll {
		return true
	}
	return slices.Contains(m.To, name)
}

func validateSend(in SendInput, maxBody int) error {
	if err := requireChat(in.Chat); err != nil {
		return err
	}
	if in.From == "" {
		return rule(ReasonFromRequired)
	}
	if in.From == valueAll {
		return rule(ReasonFromAll)
	}
	if !validName(in.From) {
		return rule(ReasonFromBad)
	}
	if err := validateTo(in.To); err != nil {
		return err
	}
	if in.BodyMissing {
		return rule(ReasonBodyRequired)
	}
	if !utf8.ValidString(in.Body) {
		return rule(ReasonBodyUTF8)
	}
	if len(in.Body) > maxBody {
		return rule(ReasonBodySize)
	}
	if in.TxID == "" {
		return rule(ReasonKeyRequired)
	}
	if !utf8.ValidString(in.TxID) {
		return rule(ReasonKeyUTF8)
	}
	if in.Kind == "" {
		return rule(ReasonKindRequired)
	}
	if !validName(in.Kind) {
		return rule(ReasonKindBad)
	}
	if in.Re != nil && *in.Re < 1 {
		return rule(ReasonReRange)
	}
	if err := validateAttributes(in.Attributes); err != nil {
		return err
	}
	if in.Holder != nil && !validName(*in.Holder) {
		return rule(ReasonHolderBad)
	}
	return nil
}

// parseAttributes reads an ordered array of {key, value} objects. An absent field is no attributes.
// null, a non-array, and an element that is not exactly a string key and a string value are refused.
func parseAttributes(raw json.RawMessage) ([]store.Attribute, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []store.Attribute{}, nil
	}
	// A map rather than a struct: struct decoding would accept "Key" for "key".
	var in []map[string]*string
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if bytes.Equal(trimmed, []byte("null")) || dec.Decode(&in) != nil || dec.More() {
		return nil, rule(ReasonAttributesShape)
	}
	out := make([]store.Attribute, len(in))
	for i, a := range in {
		key, value := a["key"], a["value"]
		if len(a) != 2 || key == nil || value == nil {
			return nil, rule(ReasonAttributesShape)
		}
		out[i] = store.Attribute{Key: *key, Value: *value}
	}
	return out, nil
}

// validateAttributes checks syntax only. The bus knows no key's meaning.
func validateAttributes(attrs []store.Attribute) error {
	if len(attrs) > maxAttributes {
		return rule(ReasonAttributeCount)
	}
	for _, a := range attrs {
		switch {
		case !validAttributeKey(a.Key):
			return rule(ReasonAttributeKey)
		case a.Value == "":
			return rule(ReasonAttributeValueEmpty)
		case !utf8.ValidString(a.Value):
			return rule(ReasonAttributeValueUTF8)
		case len(a.Value) > maxAttributeValue:
			return rule(ReasonAttributeValueSize)
		case strings.ContainsFunc(a.Value, unicode.IsControl):
			return rule(ReasonAttributeControl)
		}
	}
	return nil
}

func validAttributeKey(s string) bool {
	if len(s) < 1 || len(s) > maxAttributeKey {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '-'):
		default:
			return false
		}
	}
	return true
}

func validateBinding(b store.Binding) error {
	seen := make(map[string]struct{}, len(b.Roster))
	for _, r := range b.Roster {
		if !validName(r.Name) {
			return rule(ReasonRosterBadName)
		}
		if _, ok := seen[r.Name]; ok {
			return rule(ReasonRosterDuplicate)
		}
		seen[r.Name] = struct{}{}
	}
	for _, p := range b.Prompts {
		if p == "" {
			return rule(ReasonPromptEmpty)
		}
	}
	if len(b.Roster) == 0 {
		if b.Seat != "" {
			return rule(ReasonSeatNeedsRoster)
		}
		return nil
	}
	if _, ok := seen[b.Seat]; !ok {
		return rule(ReasonSeatNotInRoster)
	}
	return nil
}

func validateKinds(kinds []string, has bool) error {
	if !has {
		return nil
	}
	if len(kinds) == 0 {
		return rule(ReasonKindsEmpty)
	}
	for _, k := range kinds {
		if !validName(k) {
			return rule(ReasonKindsBadName)
		}
	}
	return nil
}

// parseKinds reports the kinds filter. An absent field is not a filter.
// null, a non-array, an empty array, and a name outside the grammar are refused.
func parseKinds(raw json.RawMessage) (kinds []string, has bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true, rule(ReasonKindsShape)
	}
	names, err := decodeStringList(trimmed, ReasonKindsShape)
	if err != nil {
		return nil, true, err
	}
	if err := validateKinds(names, true); err != nil {
		return nil, true, err
	}
	return names, true, nil
}

func validateThreads(threads []int64, has bool) error {
	if !has {
		return nil
	}
	if len(threads) == 0 {
		return rule(ReasonThreadsEmpty)
	}
	for _, r := range threads {
		if r <= 0 {
			return rule(ReasonThreadsRange)
		}
	}
	return nil
}

// parseThreads reports the thread roots. An absent field is not a filter.
// null, a non-array, and an element that is not an integer are refused with ReasonThreadsShape.
// A repeated root is accepted, since the read returns the union.
func parseThreads(raw json.RawMessage) (threads []int64, has bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	items, err := rawList(trimmed, ReasonThreadsShape, ReasonThreadsShape)
	if err != nil {
		return nil, true, err
	}
	roots := make([]int64, 0, len(items))
	for _, item := range items {
		n, err := parseInteger(item)
		if err != nil {
			return nil, true, rule(ReasonThreadsShape)
		}
		roots = append(roots, n)
	}
	if err := validateThreads(roots, true); err != nil {
		return nil, true, err
	}
	return roots, true, nil
}

// parseRoster reads an ordered array of {name, module, model} objects. name is a string and module and model are
// optional strings the bus does not parse. Any other key, element, or shape is refused.
func parseRoster(raw json.RawMessage) ([]store.RosterEntry, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []store.RosterEntry{}, nil
	}
	var in []struct {
		Name   *string `json:"name"`
		Module string  `json:"module"`
		Model  string  `json:"model"`
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if bytes.Equal(trimmed, []byte("null")) || dec.Decode(&in) != nil || dec.More() {
		return nil, rule(ReasonRosterShape)
	}
	out := make([]store.RosterEntry, len(in))
	for i, r := range in {
		if r.Name == nil {
			return nil, rule(ReasonRosterShape)
		}
		out[i] = store.RosterEntry{Name: *r.Name, Module: r.Module, Model: r.Model}
	}
	return out, nil
}

func parsePrompts(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []string{}, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, rule(ReasonPromptsShape)
	}
	return decodeStringList(trimmed, ReasonPromptsShape)
}

func decodeStringList(raw []byte, shape string) ([]string, error) {
	var names []string
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&names); err != nil || dec.More() {
		return nil, rule(shape)
	}
	if names == nil {
		names = []string{}
	}
	return names, nil
}

// maxStartLen bounds a start token. Linux tokens are a boot id and a tick count.
const maxStartLen = 128

// validStart reports whether s is a start token the bus stores: printable ASCII with no spaces.
// The bus does not interpret it.
func validStart(s string) bool {
	if len(s) < 1 || len(s) > maxStartLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// parsePositive reports an optional integer field such as pid or re. Absent and null are unset.
// Any other value that is not an integer greater than zero is refused with reason,
// so a float or a string names the field instead of the whole request.
func parsePositive(raw json.RawMessage, reason string) (n int64, has bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false, nil
	}
	i, err := parseInteger(trimmed)
	if err != nil || i <= 0 {
		return 0, true, rule(reason)
	}
	return i, true, nil
}

// parseInteger reads one JSON integer. A string, a fraction, null, or any other value is an error.
func parseInteger(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' { // json.Number accepts a JSON string.
		return 0, errNotInteger
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil || dec.More() || num == "" {
		return 0, errNotInteger
	}
	return num.Int64()
}

var errNotInteger = errors.New("not a JSON integer")
