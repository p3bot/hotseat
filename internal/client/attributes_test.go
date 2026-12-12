// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
)

func TestInvalidUTF8AttributeDoesNotPost(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	for _, tc := range []struct {
		attr   Attribute
		reason string
	}{
		{Attribute{Key: "\xff", Value: "v"}, bus.ReasonAttributeKey},
		{Attribute{Key: "k", Value: "\xff"}, bus.ReasonAttributeValueUTF8},
	} {
		res, err := Do(context.Background(), srv.Listener.Addr().String(), "send", "", SendRequest{
			Chat: "job", From: "alice", Body: "b", TxID: "1", Kind: "say",
			Attributes: []Attribute{{Key: "ok", Value: "v"}, tc.attr},
		})
		if err != nil || res.Outcome != bus.OutcomeRefused || res.Reason != tc.reason {
			t.Fatalf("%q: res=%+v err=%v", tc.attr, res, err)
		}
	}
	if calls != 0 {
		t.Fatalf("calls = %d", calls)
	}
}
