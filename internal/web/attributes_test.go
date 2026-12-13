// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package web

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/p3bot/hotseat/internal/bus"
	"github.com/p3bot/hotseat/internal/client"
)

func attributeForm(attributes string) url.Values {
	return url.Values{
		"from": {"alice"}, "to": {"bob"}, "kind": {"turn"}, "body": {"## Phase 1"}, "txid": {"k1"},
		"attributes": {attributes},
	}
}

func transcriptOf(t *testing.T, addr, chat string) []client.Message {
	t.Helper()
	res := busCall(t, addr, "", "read", client.ReadRequest{Chat: chat, Cursor: 0, Limit: 10})
	if res.Outcome != bus.OutcomeOK || res.Messages == nil {
		t.Fatalf("read %+v", res)
	}
	return *res.Messages
}

func TestSendStoresAttributeLinesInOrderSplitAtTheFirstEquals(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []client.Attribute
	}{
		{"none", "", nil},
		{"order, repeats, and blank lines", "mode=parallel\r\n\r\ngroup=4 5\r\ngroup=a=b", []client.Attribute{
			{Key: "mode", Value: "parallel"}, {Key: "group", Value: "4 5"}, {Key: "group", Value: "a=b"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := newBus(t, "", false)
			page, _ := newPage(t, addr, "")
			createChat(t, addr, "", "job")
			postStored(t, messagesURL(page.URL, "job"), attributeForm(tc.text))
			msgs := transcriptOf(t, addr, "job")
			if len(msgs) != 1 || !slices.Equal(msgs[0].Attributes, tc.want) {
				t.Fatalf("stored %+v, want %+v", msgs, tc.want)
			}
		})
	}
}

func TestRefusedAttributeSendsNothingAndKeepsTheFormInTheDialog(t *testing.T) {
	for _, tc := range []struct{ name, text, reason string }{
		{"line with no equals", "mode=serial\nhush", reasonAttributeLine},
		{"key the bus refuses", "Hush=serial", bus.ReasonAttributeKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := newBus(t, "", false)
			page, logs := newPage(t, addr, "")
			createChat(t, addr, "", "job")
			form := attributeForm(tc.text)
			form.Set("body", "\n## Phase 1")
			_, body, _ := postPage(t, messagesURL(page.URL, "job"), form)
			_, dialog, ok := strings.Cut(body, `<dialog id="send-dialog" data-send-open>`)
			if !ok {
				t.Fatalf("dialog is not open\n%s", body)
			}
			dialog, _, _ = strings.Cut(dialog, "</dialog>")
			for _, want := range []string{
				`id="send-outcome">refused<`, `id="send-reason">` + tc.reason + `<`,
				"name=\"attributes\" rows=\"2\">\n" + tc.text + "</textarea>",
				"name=\"body\" rows=\"6\">\n\n## Phase 1</textarea>",
				`value="alice"`, "name=\"to\" rows=\"3\">\nbob</textarea>", `value="turn"`, `value="k1"`,
			} {
				if !strings.Contains(dialog, want) {
					t.Errorf("no %q in\n%s", want, dialog)
				}
			}
			if msgs := transcriptOf(t, addr, "job"); len(msgs) != 0 {
				t.Fatalf("stored %+v", msgs)
			}
			if strings.Contains(strings.ToLower(logs.String()), "hush") {
				t.Fatalf("log %s", logs.String())
			}
		})
	}
}
