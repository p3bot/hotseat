// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/hotseat/internal/client"
)

// fact is the error run sends about member, class, and re. An empty member and a zero re are none.
func fact(member, class string, re int64) errorFact {
	return errorFact{class: class, member: member, re: re}
}

// factMessage is f as run stores it under tx, at seq.
func factMessage(seq int64, f errorFact, tx string) client.Message {
	m := client.Message{Seq: seq, From: fromRun, To: []string{fromOwner}, Kind: kindError, Body: f.sentence(), TxID: tx, Attributes: f.attributes()}
	if f.re > 0 {
		m.Re = &f.re
	}
	return m
}

// facts are what the stored errors state, in order. An error that is not laid out as run sends one is shown whole as its class.
func facts(msgs []client.Message) []errorFact {
	var out []errorFact
	for _, m := range ofKind(msgs, kindError) {
		f, ok := factOf(m)
		if !ok {
			f = errorFact{class: fmt.Sprintf("not an error from run: %+v", m)}
		}
		out = append(out, f)
	}
	return out
}

func wantErrors(t *testing.T, msgs []client.Message, want ...errorFact) {
	t.Helper()
	if got := facts(msgs); !slices.Equal(got, want) {
		t.Fatalf("errors %+v, want %+v", got, want)
	}
}

// protocolStopOn is the stop error for a halt on the one stored error that states f: its re names that error.
func protocolStopOn(t *testing.T, msgs []client.Message, f errorFact) errorFact {
	t.Helper()
	for _, m := range ofKind(msgs, kindError) {
		if got, ok := factOf(m); ok && got == f {
			return fact("", stopProtocol, m.Seq)
		}
	}
	t.Fatalf("no error %+v in %+v", f, msgs)
	return errorFact{}
}

// ofClass are the messages with a class attribute of class, whoever sent them.
func ofClass(msgs []client.Message, class string) []client.Message {
	return filter(msgs, func(m client.Message) bool { return slices.Contains(attrValues(m, attrClass), class) })
}

func countClass(msgs []client.Message, class string) int {
	return len(ofClass(msgs, class))
}

// awaitClass waits until the chat name holds an error of class.
func (h *harness) awaitClass(name, class string) {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if countClass(h.messages(name), class) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("no %q error in %+v", class, h.messages(name))
}

func TestErrorCarriesItsClassAndMemberAsAttributesAndASentenceForTheReader(t *testing.T) {
	cases := []struct {
		fact errorFact
		want string
	}{
		{fact("bravo", "process exit", 0), "bravo's process ended without a usable result."},
		{fact("bravo", "process limit", 0), "bravo's process reached the process limit."},
		{fact("bravo", "missing session id", 0), "bravo's process ended with no session id that run can read."},
		{fact("", "bad turn", 2), "Turn 2 has no valid mode."},
		{fact("zulu", "bad turn", 2), "Turn 2 names zulu, who is not in the roster."},
		{fact("", "turn cap", 0), "The run reached its turn cap."},
		{fact("", "no backup", 0), "No backup member is available to take over."},
		{fact("", "below minimum", 0), "Fewer members are live than the task requires."},
		{fact("", "launch cap", 0), "The run reached its launch cap."},
		{fact("bravo", "no reply", 2), "bravo sent no reply to turn 2."},
		{fact("bravo", "bad done", 5), "Done 5 from bravo does not stop the run, because bravo is not the acting seat."},
		{fact("bravo", "bad finding", 5), "Finding 5 from bravo opened no discussion."},
		{fact("bravo", "no aggregate", 0), "bravo sent no aggregate."},
		{fact("bravo", "bad aggregate", 5), "Aggregate 5 from bravo was rejected."},
		{fact("bravo", "no stance", 0), "bravo sent no stance."},
		{fact("bravo", "extra stance", 0), "bravo sent more than one stance."},
		{fact("bravo", "bad stance", 5), "Stance 5 from bravo was rejected."},
		{fact("bravo", "bad pass", 5), "Pass 5 from bravo was rejected."},
		{fact("bravo", "bad extend", 5), "Extend 5 was rejected for bravo."},
		{fact("bravo", "bad deadlock", 5), "Deadlock 5 from bravo was rejected."},
		{fact("bravo", "no decision", 0), "bravo sent no usable decision on the stalled finding."},
		{fact("bravo", "no fix", 0), "bravo sent no fixed for the agreed change."},
		{fact("bravo", "no report", 0), "bravo sent no done after the deadlock."},
		{fact("", "unsettled", 5), "Done 5 stopped the run with findings unresolved."},
		{fact("", "stopped by protocol", 5), "The run stopped on error 5."},
		{fact("", "stopped by refusal", 0), "The run stopped because the bus refused a call."},
		{fact("", "stopped by command", 0), "The run stopped because a start or tk call failed."},
		{fact("", "stopped by bus", 0), "The run stopped because the bus was unavailable."},
		{fact("", "stopped by lease", 0), "The run stopped because it lost the chat lease."},
		{fact("", "stopped by signal", 0), "The run stopped on a signal."},
		{fact("", "stopped by run", 0), "The run stopped on a failure of its own."},
	}
	covered := make(map[string]bool)
	for _, tc := range cases {
		covered[tc.fact.class] = true
		t.Run(strings.TrimSpace(tc.fact.class+" "+tc.fact.member), func(t *testing.T) {
			if got := tc.fact.sentence(); got != tc.want {
				t.Errorf("sentence %q, want %q", got, tc.want)
			}
			want := []client.Attribute{{Key: "class", Value: tc.fact.class}}
			if tc.fact.member != "" {
				want = append(want, client.Attribute{Key: "member", Value: tc.fact.member})
			}
			if got := tc.fact.attributes(); !slices.Equal(got, want) {
				t.Errorf("attributes %+v, want %+v", got, want)
			}
		})
	}
	for name, class := range declaredClasses(t) {
		if !covered[class] {
			t.Errorf("%s (%q) has no case here, so its sentence is unchecked", name, class)
		}
	}
}

// declaredClasses maps each class* and stop* string constant of this package's source to its value.
func declaredClasses(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`^(class|stop)[A-Z]`)
	out := make(map[string]string)
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, spec := range group.Specs {
				consts := spec.(*ast.ValueSpec)
				for i, name := range consts.Names {
					if !named.MatchString(name.Name) {
						continue
					}
					if i >= len(consts.Values) {
						t.Fatalf("%s has no value of its own", name.Name)
					}
					lit, ok := consts.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("%s is not a string literal", name.Name)
					}
					if out[name.Name], err = strconv.Unquote(lit.Value); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no class constants found")
	}
	return out
}

func TestErrorFactIsReadFromItsAttributesAndNeverItsBody(t *testing.T) {
	want := fact("bravo", classNoReply, 2)
	reworded := factMessage(5, want, "x")
	reworded.Body = "other words"
	if got, ok := factOf(reworded); !ok || got != want {
		t.Fatalf("reworded error reads as %+v %v, want %+v", got, ok, want)
	}
	for name, change := range map[string]func(*client.Message){
		"no attributes": func(m *client.Message) { m.Attributes, m.Body = nil, "bravo\nno reply" },
		"two classes": func(m *client.Message) {
			m.Attributes = append(m.Attributes, client.Attribute{Key: attrClass, Value: classBadTurn})
		},
		"two members": func(m *client.Message) {
			m.Attributes = append(m.Attributes, client.Attribute{Key: attrMember, Value: "alpha"})
		},
		"another sender":      func(m *client.Message) { m.From = "alpha" },
		"another recipient":   func(m *client.Message) { m.To = []string{fromOwner, "alpha"} },
		"a kind not an error": func(m *client.Message) { m.Kind = kindSay },
	} {
		t.Run(name, func(t *testing.T) {
			m := factMessage(5, want, "x")
			change(&m)
			if got, ok := factOf(m); ok {
				t.Fatalf("%+v reads as %+v", m, got)
			}
		})
	}
}
