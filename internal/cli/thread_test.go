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

// seedRunThreads stores two findings under one turn, each with its own discussion:
//
//	1 turn     run -> alpha, bravo
//	2 finding  alpha   re 1
//	3 finding  bravo   re 1
//	4 propose  alpha   re 2
//	5 object   alpha   re 3
//	6 agree    bravo   re 4
//	7 settled  run -> owner   re 4
//	8 fixed    alpha   re 2
//	9 propose  bravo   re 3
func seedRunThreads(t *testing.T, ctx context.Context, addr string) {
	t.Helper()
	create(t, ctx, addr, "job")
	msgs := []struct {
		from, kind string
		to         []string
		re         int64
	}{
		{"run", "turn", []string{"alpha", "bravo"}, 0},
		{"alpha", "finding", []string{"all"}, 1},
		{"bravo", "finding", []string{"all"}, 1},
		{"alpha", "propose", []string{"all"}, 2},
		{"alpha", "object", []string{"all"}, 3},
		{"bravo", "agree", []string{"all"}, 4},
		{"run", "settled", []string{"owner"}, 4},
		{"alpha", "fixed", []string{"all"}, 2},
		{"bravo", "propose", []string{"all"}, 3},
	}
	for i, m := range msgs {
		req := client.SendRequest{Chat: "job", From: m.from, To: m.to, Kind: m.kind, Body: m.kind, TxID: itoa(int64(i + 1))}
		if m.re != 0 {
			re := m.re
			req.Re = &re
		}
		res, err := client.Do(ctx, addr, "send", "", req)
		if err != nil || res.Outcome != bus.OutcomeOK || res.Message == nil || res.Message.Seq != int64(i+1) {
			t.Fatalf("seed %d: %v %+v", i+1, err, res)
		}
	}
}

func TestReadThreadReturnsTheRootAndEveryMessageWhoseReChainReachesIt(t *testing.T) {
	bin := buildBinary(t)
	addr, stop := startBus(t)
	defer stop()
	seedRunThreads(t, context.Background(), addr)
	cases := []struct {
		name string
		args []string
		seqs []int64
	}{
		{"finding with its stances, fixed, and the settled under its proposal", []string{"--thread", "2"}, []int64{2, 4, 6, 7, 8}},
		{"two roots are one union in seq order", []string{"--thread", "3", "--thread", "2"}, []int64{2, 3, 4, 5, 6, 7, 8, 9}},
		{"cursor past the root returns later replies", []string{"--thread", "2", "--cursor", "5"}, []int64{6, 7, 8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runBinCmd(t, bin, append([]string{"chat", "read", "job", "--address", addr}, tc.args...)...)
			if got.code != ExitOK {
				t.Fatalf("code %d\n%s%s", got.code, got.stdout, got.stderr)
			}
			res := parseStdout(t, []byte(got.stdout))
			if res.Messages == nil || res.More == nil || *res.More {
				t.Fatalf("read\n%s", got.stdout)
			}
			var seqs []int64
			for _, m := range *res.Messages {
				seqs = append(seqs, m.Seq)
			}
			if !slices.Equal(seqs, tc.seqs) {
				t.Fatalf("seqs %v, want %v", seqs, tc.seqs)
			}
		})
	}
}

func TestReadThreadRefusalsExitTwoWithTheReason(t *testing.T) {
	bin := buildBinary(t)
	addr, stop := startBus(t)
	defer stop()
	seedRunThreads(t, context.Background(), addr)
	cases := []struct {
		thread string
		reason string
	}{
		{"0", bus.ReasonThreadsRange},
		{"-4", bus.ReasonThreadsRange},
		{"10", bus.ReasonThreadsRoot},
	}
	for _, tc := range cases {
		got := runBinCmd(t, bin, "chat", "read", "job", "--address", addr, "--thread", "2", "--thread", tc.thread)
		if got.code != ExitRefused || !strings.Contains(got.stdout, "outcome: refused\nreason: "+tc.reason+"\n") {
			t.Fatalf("thread %s: code %d\n%s%s", tc.thread, got.code, got.stdout, got.stderr)
		}
	}
}

func TestReadThreadThatIsNotAnIntegerIsAUsageError(t *testing.T) {
	bin := buildBinary(t)
	for _, v := range []string{"x", "1.5", "2,3", ""} {
		got := runBinCmd(t, bin, "chat", "read", "job", "--thread", v)
		if got.code != ExitFailure || got.stdout != "" || !strings.Contains(got.stderr, "--thread") {
			t.Fatalf("thread %q: code %d stdout %q stderr %q", v, got.code, got.stdout, got.stderr)
		}
	}
}
