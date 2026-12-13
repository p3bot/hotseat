// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// environ is a recorded process environment. Every print verb shows only its HOTSEAT_ entries and a count of the rest,
// because the rest is the developer's shell and may hold credentials.
type environ []string

func (e environ) Format(s fmt.State, _ rune) {
	shown := filter(e, func(kv string) bool { return strings.HasPrefix(kv, "HOTSEAT_") })
	_, _ = fmt.Fprintf(s, "%q and %d hidden", shown, len(e)-len(shown))
}

func TestPrintedLaunchRecordHidesVariablesThatAreNotHotseats(t *testing.T) {
	c := call{Kind: "launch", Env: environ{"API_KEY=hush", envAddress + "=127.0.0.1:1", "PATH=/bin"}}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		for _, v := range []any{c, []call{c}, &c, c.Env} {
			got := fmt.Sprintf(verb, v)
			if strings.Contains(got, "hush") || strings.Contains(got, "/bin") || !strings.Contains(got, envAddress) || !strings.Contains(got, "2 hidden") {
				t.Errorf("%s of %T prints %s", verb, v, got)
			}
		}
	}
}

func TestMemberEnvReplacesInheritedBusVariablesAndRemovesATokenFileRunDoesNotHave(t *testing.T) {
	inherited := []string{"PATH=/bin", envAddress + "=old:1", envTokenFile + "=/old/token", envAddress + "_OTHER=kept"}
	bare := []string{"PATH=/bin"}
	for _, tc := range []struct {
		name      string
		base      []string
		tokenFile string
		want      []string
	}{
		{"inherited, token file", inherited, "/new/token",
			[]string{"PATH=/bin", envAddress + "_OTHER=kept", envAddress + "=new:2", envTokenFile + "=/new/token"}},
		{"inherited, no token file", inherited, "",
			[]string{"PATH=/bin", envAddress + "_OTHER=kept", envAddress + "=new:2"}},
		{"not inherited, token file", bare, "/new/token",
			[]string{"PATH=/bin", envAddress + "=new:2", envTokenFile + "=/new/token"}},
		{"not inherited, no token file", bare, "",
			[]string{"PATH=/bin", envAddress + "=new:2"}},
	} {
		if got := memberEnv(tc.base, "new:2", tc.tokenFile); !slices.Equal(got, tc.want) {
			t.Errorf("%s\ngot:  %q\nwant: %q", tc.name, got, tc.want)
		}
	}
}
