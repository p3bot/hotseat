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

func attributeItem(chat, kind string, attrs ...client.Attribute) messageItem {
	item := fixtureItem(chat, 9)
	item.Message.Kind = kind
	item.Message.Attributes = attrs
	return item
}

func itemHTML(t *testing.T, item messageItem) string {
	t.Helper()
	frag, err := renderBlock("messageItem", item)
	if err != nil {
		t.Fatal(err)
	}
	return frag
}

func chip(key, value string) string {
	return `<li class="attr"><span class="attr-key">` + key + `</span> <span class="attr-value">` + value + `</span></li>`
}

func chips(items ...string) string {
	return `<ul class="attrs" aria-label="Attributes">` + strings.Join(items, "") + "</ul>"
}

func TestAttributesShowOnceInTheHeaderAndOnlyAnAggregatesSeqGroupsAreIssues(t *testing.T) {
	group := func(value string) client.Attribute { return client.Attribute{Key: "group", Value: value} }
	seq := func(n string, before string) string {
		return `<a href="/chats/beta?before=` + before + `#msg-beta-` + n + `">` + n + `</a>`
	}
	issues := func(items ...string) string {
		return `<div class="issues"><span class="issues-label">Issues</span> <ul><li>` + strings.Join(items, "</li><li>") + "</li></ul></div>"
	}
	for _, tc := range []struct {
		name string
		item messageItem
		want string
	}{
		{"turn mode", attributeItem("beta", "turn", client.Attribute{Key: "mode", Value: "parallel"}), chips(chip("mode", "parallel"))},
		{"error class and member", attributeItem("beta", "error",
			client.Attribute{Key: "class", Value: "no reply"}, client.Attribute{Key: "member", Value: "alpha"}),
			chips(chip("class", "no reply"), chip("member", "alpha"))},
		{"unknown and repeated keys in the order sent", attributeItem("beta", "say",
			client.Attribute{Key: "z", Value: "1"}, client.Attribute{Key: "a", Value: "2"}, client.Attribute{Key: "z", Value: "1"}),
			chips(chip("z", "1"), chip("a", "2"), chip("z", "1"))},
		{"value is text", attributeItem("beta", "say", client.Attribute{Key: "note", Value: "<b>x</b> **y**"}),
			chips(chip("note", "&lt;b&gt;x&lt;/b&gt; **y**"))},
		{"aggregate groups in the order sent", attributeItem("beta", "aggregate", group("6 8 3"), group("5")),
			issues(seq("6", "7")+` <span class="dropped">drops `+seq("8", "9")+" "+seq("3", "4")+"</span>", seq("5", "6"))},
		{"malformed group beside a listed one", attributeItem("beta", "aggregate", group("6 3"), group("6 and 3")),
			chips(chip("group", "6 and 3")) + "\n" + issues(seq("6", "7")+` <span class="dropped">drops `+seq("3", "4")+"</span>")},
		{"groups that are not positive integers", attributeItem("beta", "aggregate", group("0"), group("-1 2"), group("6,3")),
			chips(chip("group", "0"), chip("group", "-1 2"), chip("group", "6,3"))},
		{"other key on an aggregate", attributeItem("beta", "aggregate", client.Attribute{Key: "note", Value: "6 3"}), chips(chip("note", "6 3"))},
		{"group on another kind", attributeItem("beta", "say", group("6 3")), chips(chip("group", "6 3"))},
		{"largest seq has no link", attributeItem("beta", "aggregate", group("9223372036854775807 3")),
			issues(`9223372036854775807 <span class="dropped">drops ` + seq("3", "4") + "</span>")},
		{"aggregate in a chat without a link", attributeItem("..", "aggregate", group("6 3")),
			issues(`6 <span class="dropped">drops 3</span>`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "</span></p>\n" + tc.want + "\n" + `<div class="body rendered">`
			if html := itemHTML(t, tc.item); !strings.Contains(html, want) {
				t.Fatalf("no %s in\n%s", want, html)
			}
		})
	}
}

func TestMessageWithNoAttributesHasNoAttributeMarkup(t *testing.T) {
	for _, kind := range []string{"say", "aggregate"} {
		html := itemHTML(t, attributeItem("beta", kind))
		if !strings.Contains(html, "</span></p>\n"+`<div class="body rendered">`) {
			t.Fatalf("%s: markup between the header and the body\n%s", kind, html)
		}
	}
}

func TestStoredAttributesShowOnEveryViewAndTheStream(t *testing.T) {
	addr := newBus(t, "", false)
	page, _ := newPage(t, addr, "")
	createChat(t, addr, "", "job")
	postStored(t, messagesURL(page.URL, "job"), attributeForm("mode=parallel"))
	want := chips(chip("mode", "parallel"))
	for _, path := range []string{"/", "/chats/job", "/chats/job?before=2"} {
		if _, body, _ := getPage(t, page.URL+path); strings.Count(body, want) != 1 {
			t.Errorf("%s does not show the chip once\n%s", path, body)
		}
	}
	for _, query := range []string{"position=0", "chat=job&after=0"} {
		ev := openEvents(t, page.URL+"/events?"+query, nil).next(t)
		if ev.Name != eventMessage || strings.Count(ev.Data, want) != 1 {
			t.Errorf("%s sent %+v", query, ev)
		}
	}
}
