// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

func TestSendAttrIsStoredInOrderAndPrintedAfterRe(t *testing.T) {
	addr, stop := startBus(t)
	defer stop()
	ctx := context.Background()
	create(t, ctx, addr, "job")
	sendChat(t, ctx, addr, "job", "bob", []string{"alice"}, "question", "q")
	send := func(txid string, extra ...string) (client.Result, string) {
		args := []string{"chat", "send", "job", "--address", addr,
			"--from", "alice", "--kind", "say", "--to", "bob", "--body", "b", "--txid", txid, "--re", "1"}
		return runClient(t, ctx, append(args, extra...)...)
	}
	flags := []string{"--attr", "mode=parallel", "--attr", "x=1", "--attr", "x=a=b,c"}
	const lines = "re: 1\nattr: mode=parallel\nattr: x=1\nattr: x=a=b,c\nto: bob\n"

	if res, raw := send("1", flags...); res.Outcome != bus.OutcomeOK || !strings.Contains(raw, lines) {
		t.Fatalf("send\n%s", raw)
	}
	if res, raw := send("1", flags...); res.AlreadyStored == nil || !*res.AlreadyStored {
		t.Fatalf("replay\n%s", raw)
	}
	if res, raw := send("1", "--attr", "x=1", "--attr", "mode=parallel"); res.Outcome != bus.OutcomeRefused || res.Reason != bus.ReasonKeyConflict {
		t.Fatalf("conflict\n%s", raw)
	}
	for name, args := range map[string][]string{
		"read": {"chat", "read", "job", "--address", addr},
		"wait": {"chat", "wait", "job", "--address", addr, "--cursor", "1", "--to", "bob"},
	} {
		res, raw := runClient(t, ctx, args...)
		if !strings.Contains(raw, lines) || strings.Count(raw, "\nattr: ") != 3 {
			t.Fatalf("%s\n%s", name, raw)
		}
		last := (*res.Messages)[len(*res.Messages)-1]
		want := []client.Attribute{{Key: "mode", Value: "parallel"}, {Key: "x", Value: "1"}, {Key: "x", Value: "a=b,c"}}
		if !slices.Equal(last.Attributes, want) {
			t.Fatalf("%s %+v", name, last.Attributes)
		}
	}
}

func TestAttendPrintsAttrLines(t *testing.T) {
	isolateAttend(t)
	addr, stop := startBus(t)
	t.Cleanup(stop)
	ctx := context.Background()
	createRoster(t, ctx, addr, "job", "alpha")
	res, err := client.Do(ctx, addr, "send", "", client.SendRequest{
		Chat: "job", From: "alpha", To: []string{"owner"}, Body: "finished", TxID: "d", Kind: "done",
		Attributes: []client.Attribute{{Key: "outcome", Value: "hold"}},
	})
	if err != nil || res.Outcome != bus.OutcomeOK {
		t.Fatalf("send %v %+v", err, res)
	}
	proc := startAttend(t, "chat", "attend", "job", "--address", addr)
	out := proc.wait(t)
	if proc.err != nil || !strings.Contains(out, "kind: done\nattr: outcome=hold\nto: owner\n") {
		t.Fatalf("exit %v\n%s", proc.err, out)
	}
}

func TestAttrWithoutEqualsIsAUsageError(t *testing.T) {
	addr, stop := startBus(t)
	defer stop()
	ctx := context.Background()
	create(t, ctx, addr, "job")
	stdout, stderr, err := runCommand(t, "chat", "send", "job", "--address", addr, "--from", "alice", "--kind", "say",
		"--body", "b", "--attr", "k=v", "--attr", "secret")
	if err == nil || stdout != "" || stderr != "" || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "--attr takes key=value") {
		t.Fatalf("stdout=%q stderr=%q err=%v", stdout, stderr, err)
	}
	if n := len(readAll(t, ctx, addr, "job", 0)); n != 0 {
		t.Fatalf("stored %d", n)
	}
}
