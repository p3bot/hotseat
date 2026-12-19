// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Command fake stands in for start and tk during run tests.
// The first argument scope selects tk. Anything else is start.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type plan struct {
	ID       string `json:"id"`
	IDExit   int    `json:"idExit"`
	IDStderr string `json:"idStderr"`
	// IDNotice is written to stderr by a successful id lookup.
	IDNotice string          `json:"idNotice"`
	Body     string          `json:"body"`
	BodyExit int             `json:"bodyExit"`
	DenyPerm map[string]bool `json:"denyPerm"`
	// MinMembers is printed verbatim for the min_members field. Empty prints nothing, as a task that omits it.
	MinMembers string          `json:"minMembers"`
	Locator    map[string]text `json:"locator"`
	Launch     map[string]run  `json:"launch"`
	Scopes     string          `json:"scopes"`
	TkExit     int             `json:"tkExit"`
	TkStderr   string          `json:"tkStderr"`
	// TkNotice is written to stderr by a successful scope list.
	TkNotice string `json:"tkNotice"`
}

type text struct {
	Out    string `json:"out"`
	Stderr string `json:"stderr"`
	Exit   int    `json:"exit"`
}

type run struct {
	Exit   int    `json:"exit"`
	ExitOn string `json:"exitOn"`
	Sleep  string `json:"sleep"`
	JSON   string `json:"json"`
	Stderr string `json:"stderr"`
	Join   bool   `json:"join"`
	// Steps script launches. A launch takes the first unused step whose On text is in its prompt.
	Steps []step `json:"steps"`
}

// step is one scripted launch: the messages it sends, then a pause and an exit code.
type step struct {
	On    string    `json:"on"`
	Send  []message `json:"send"`
	Sleep string    `json:"sleep"`
	Exit  int       `json:"exit"`
}

type message struct {
	Kind string   `json:"kind"`
	To   []string `json:"to"`
	Body string   `json:"body"`
	// Re is empty for none, "$re" for the --re value the prompt gives, "$line:key" for that prompt line, or a seq.
	Re string `json:"re"`
	// Attributes values fill "$line:key" as Re does, and "$each:key" sends one attribute for each field of that prompt
	// line. The key listed is the seqs of the prompt's list lines instead of a line.
	Attributes []attribute `json:"attributes"`
}

type attribute struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type line struct {
	Time  string   `json:"time"`
	Kind  string   `json:"kind"`
	Argv  []string `json:"argv"`
	Dir   string   `json:"dir"`
	Stdin string   `json:"stdin"`
	// Env is the process environment of a launch.
	Env []string `json:"env,omitempty"`
}

func main() {
	dir := os.Getenv("HOTSEAT_FAKE_DIR")
	raw, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var p plan
	if err := json.Unmarshal(raw, &p); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "scope" {
		tk(dir, p, args)
		return
	}
	start(dir, p, args)
}

func tk(dir string, p plan, args []string) {
	wd, _ := os.Getwd()
	record(dir, line{Time: time.Now().UTC().Format(time.RFC3339Nano), Kind: "tk", Argv: args, Dir: wd})
	if p.TkExit != 0 {
		fmt.Fprint(os.Stderr, p.TkStderr)
		os.Exit(p.TkExit)
	}
	fmt.Fprint(os.Stderr, p.TkNotice)
	fmt.Fprint(os.Stdout, p.Scopes)
}

func start(dir string, p plan, args []string) {
	wd, _ := os.Getwd()
	stdin, _ := io.ReadAll(os.Stdin)
	kind := "launch"
	switch {
	case has(args, "--id"):
		kind = "id"
	case has(args, "--field"):
		kind = "field"
	case has(args, "get"):
		kind = "get"
	}
	l := line{
		Time:  time.Now().UTC().Format(time.RFC3339Nano),
		Kind:  kind,
		Argv:  args,
		Dir:   wd,
		Stdin: string(stdin),
	}
	if kind == "launch" {
		l.Env = os.Environ()
	}
	record(dir, l)
	switch kind {
	case "id":
		if p.IDExit != 0 {
			fmt.Fprint(os.Stderr, p.IDStderr)
			os.Exit(p.IDExit)
		}
		fmt.Fprint(os.Stderr, p.IDNotice)
		fmt.Fprintln(os.Stdout, p.ID)
	case "get":
		if p.BodyExit != 0 {
			os.Exit(p.BodyExit)
		}
		fmt.Fprint(os.Stdout, p.Body)
	case "field":
		module := positional(args)
		field := flagValue(args, "--field")
		if strings.HasPrefix(field, "permission.") {
			if p.DenyPerm[module] {
				fmt.Fprintf(os.Stderr, "%s has no field %s\n", module, field)
				os.Exit(1)
			}
			fmt.Fprintln(os.Stdout, "defined")
			return
		}
		if field == "min_members" {
			fmt.Fprint(os.Stdout, p.MinMembers)
			return
		}
		spec := p.Locator[module]
		if spec.Out == "" && spec.Exit == 0 && !locatorSet(p, module) {
			spec.Out = "sessionId\n"
		}
		if spec.Exit != 0 {
			if spec.Stderr != "" {
				fmt.Fprint(os.Stderr, spec.Stderr)
			}
			os.Exit(spec.Exit)
		}
		fmt.Fprint(os.Stdout, spec.Out)
	default:
		launch(dir, p, string(stdin))
	}
}

func locatorSet(p plan, module string) bool {
	_, ok := p.Locator[module]
	return ok
}

func launch(dir string, p plan, stdin string) {
	name := memberName(stdin)
	spec := p.Launch[name]
	if spec.Join {
		postJoin(stdin, name)
	}
	hold := filepath.Join(dir, "hold", name)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(hold); err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if spec.Sleep != "" {
		d, err := time.ParseDuration(spec.Sleep)
		if err == nil {
			time.Sleep(d)
		}
	}
	code := spec.Exit
	if spec.ExitOn != "" && !strings.Contains(stdin, spec.ExitOn) {
		code = 0
	}
	if st, ok := takeStep(dir, name, spec.Steps, stdin); ok {
		chat := between(stdin, "in chat ", ".\n")
		for i, m := range st.Send {
			m.Body = fromPrompt(m.Body, stdin)
			m.Re = reFromPrompt(m.Re, stdin)
			m.Attributes = attrsFromPrompt(m.Attributes, stdin)
			send(chat, name, fmt.Sprintf("%s-%d-%d", name, os.Getpid(), i), m)
		}
		if d, err := time.ParseDuration(st.Sleep); err == nil {
			time.Sleep(d)
		}
		code = st.Exit
	}
	out := spec.JSON
	if out == "" {
		out = `{"sessionId":"sess-` + name + `"}`
	}
	fmt.Fprint(os.Stdout, out)
	if spec.Stderr != "" {
		fmt.Fprint(os.Stderr, spec.Stderr)
	}
	record(dir, line{Time: time.Now().UTC().Format(time.RFC3339Nano), Kind: "launch-exit", Argv: []string{name}})
	os.Exit(code)
}

// fromPrompt fills text that names a prompt line. "$line:key" is that line's value, and "$line:listed" is the
// bracketed seq of each list line, separated by spaces.
func fromPrompt(body, stdin string) string {
	key, ok := strings.CutPrefix(body, "$line:")
	if !ok {
		return body
	}
	if key == "listed" {
		return strings.Join(listed(stdin), " ")
	}
	return between(stdin, "\n"+key+": ", "\n")
}

// listed is the seq in brackets at the end of each list line of a prompt, in order.
func listed(stdin string) []string {
	var out []string
	for l := range strings.Lines(stdin) {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "- ") || !strings.HasSuffix(l, ")") {
			continue
		}
		i := strings.LastIndex(l, "(seq ")
		if i < 0 {
			continue
		}
		out = append(out, strings.TrimSuffix(l[i+len("(seq "):], ")"))
	}
	return out
}

// attrsFromPrompt fills each value that names a prompt line. "$each:key" becomes one attribute for each field of that line.
func attrsFromPrompt(attrs []attribute, stdin string) []attribute {
	var out []attribute
	for _, a := range attrs {
		if key, ok := strings.CutPrefix(a.Value, "$each:"); ok {
			for _, v := range strings.Fields(fromPrompt("$line:"+key, stdin)) {
				out = append(out, attribute{Key: a.Key, Value: v})
			}
			continue
		}
		out = append(out, attribute{Key: a.Key, Value: fromPrompt(a.Value, stdin)})
	}
	return out
}

// reFromPrompt fills a re that names a prompt value. "$re" is the first --re value the prompt gives.
func reFromPrompt(re, stdin string) string {
	if re == "$re" {
		line := between(stdin, "--re ", "\n")
		if i := strings.IndexAny(line, ", "); i >= 0 {
			line = line[:i]
		}
		return line
	}
	return fromPrompt(re, stdin)
}

// takeStep marks and returns the first unused step for this prompt. One member's launches never overlap.
func takeStep(dir, name string, steps []step, stdin string) (step, bool) {
	used := filepath.Join(dir, "steps")
	if err := os.MkdirAll(used, 0o700); err != nil {
		return step{}, false
	}
	for i, st := range steps {
		if !strings.Contains(stdin, st.On) {
			continue
		}
		mark := filepath.Join(used, fmt.Sprintf("%s.%d", name, i))
		f, err := os.OpenFile(mark, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			continue
		}
		if err := f.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		return st, true
	}
	return step{}, false
}

// post calls the bus HOTSEAT_ADDRESS names, with the token HOTSEAT_TOKEN_FILE holds when it is set, as a chat command does.
func post(path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, "http://"+os.Getenv("HOTSEAT_ADDRESS")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if file := os.Getenv("HOTSEAT_TOKEN_FILE"); file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
	}
	return http.DefaultClient.Do(req)
}

func send(chat, from, txid string, m message) {
	to := m.To
	if to == nil {
		to = []string{}
	}
	req := map[string]any{
		"chat": chat, "from": from, "to": to, "body": m.Body, "txid": txid, "kind": m.Kind,
	}
	if len(m.Attributes) > 0 {
		req["attributes"] = m.Attributes
	}
	if m.Re != "" {
		re, err := strconv.ParseInt(m.Re, 10, 64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "re %q: %v\n", m.Re, err)
			os.Exit(1)
		}
		req["re"] = re
	}
	body, err := json.Marshal(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	resp, err := post("/send", body)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	raw, err := io.ReadAll(resp.Body)
	if cerr := resp.Body.Close(); cerr != nil {
		fmt.Fprintln(os.Stderr, cerr)
	}
	if err != nil || !bytes.Contains(raw, []byte(`"outcome":"ok"`)) {
		fmt.Fprintf(os.Stderr, "send %s: %v %s\n", m.Kind, err, raw)
		os.Exit(1)
	}
}

func postJoin(stdin, name string) {
	chat := between(stdin, "in chat ", ".")
	if chat == "" || name == "" {
		return
	}
	body := []byte(`{"chat":"` + chat + `","name":"` + name + `"}`)
	for i := 0; i < 50; i++ {
		resp, err := post("/join", body)
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		// A refusal is HTTP 200. Retry until the launched row exists.
		if resp.StatusCode == http.StatusOK && bytes.Contains(raw, []byte(`"outcome":"ok"`)) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func record(dir string, item line) {
	f, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			fmt.Fprintln(os.Stderr, cerr)
		}
	}()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return
	}
	defer func() {
		if uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); uerr != nil {
			fmt.Fprintln(os.Stderr, uerr)
		}
	}()
	raw, err := json.Marshal(item)
	if err != nil {
		return
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

func has(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, flag+"=") {
			return strings.TrimPrefix(a, flag+"=")
		}
	}
	return ""
}

func positional(args []string) string {
	skip := false
	for _, a := range args {
		if skip {
			skip = false
			continue
		}
		switch {
		case a == "--field" || a == "--agent" || a == "--model" || a == "--role" || a == "--context" || a == "--permission" || a == "--output":
			skip = true
		case strings.HasPrefix(a, "-"):
		default:
			if a != "get" {
				return a
			}
		}
	}
	return ""
}

func memberName(stdin string) string {
	const mark = "You are "
	i := strings.Index(stdin, mark)
	if i < 0 {
		return ""
	}
	rest := stdin[i+len(mark):]
	name, _, _ := strings.Cut(rest, " ")
	return name
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	rest := s[i+len(start):]
	out, _, _ := strings.Cut(rest, end)
	return out
}
