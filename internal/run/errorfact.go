// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package run

import (
	"fmt"
	"slices"

	"github.com/p3bot/hotseat/internal/client"
)

// errorFact is what an error from run to owner states: its class, the member it names or none, and the seq of the
// message it concerns or zero. Two errors with equal facts are the same error, whatever their bodies say.
type errorFact struct {
	class  string
	member string
	re     int64
}

// attributes carry the class, then the member when the fact names one.
func (f errorFact) attributes() []client.Attribute {
	attrs := []client.Attribute{{Key: attrClass, Value: f.class}}
	if f.member != "" {
		attrs = append(attrs, client.Attribute{Key: attrMember, Value: f.member})
	}
	return attrs
}

// factOf is the fact m states. It is false unless m is an error from run to owner alone with exactly one class and at
// most one member. The sender is caller-supplied, so this is a reading of the transcript, not proof of a run.
func factOf(m client.Message) (errorFact, bool) {
	class, member := attrValues(m, attrClass), attrValues(m, attrMember)
	if m.Kind != kindError || m.From != fromRun || !slices.Equal(m.To, []string{fromOwner}) || len(class) != 1 || len(member) > 1 {
		return errorFact{}, false
	}
	f := errorFact{class: class[0]}
	if len(member) == 1 {
		f.member = member[0]
	}
	if m.Re != nil {
		f.re = *m.Re
	}
	return f, true
}

// sentence is the error's body, for a reader. It depends on the fact alone, so one build replays the same bytes.
// Nothing parses it.
func (f errorFact) sentence() string {
	switch f.class {
	case classProcessExit:
		return fmt.Sprintf("%s's process ended without a usable result.", f.member)
	case classProcessLimit:
		return fmt.Sprintf("%s's process reached the process limit.", f.member)
	case classMissingSession:
		return fmt.Sprintf("%s's process ended with no session id that run can read.", f.member)
	case classBadTurn:
		if f.member == "" {
			return fmt.Sprintf("Turn %d has no valid mode.", f.re)
		}
		return fmt.Sprintf("Turn %d names %s, who is not in the roster.", f.re, f.member)
	case classTurnCap:
		return "The run reached its turn cap."
	case classNoBackup:
		return "No backup member is available to take over."
	case classBelowMinimum:
		return "Fewer members are live than the task requires."
	case classLaunchCap:
		return "The run reached its launch cap."
	case classNoReply:
		return fmt.Sprintf("%s sent no reply to turn %d.", f.member, f.re)
	case classBadDone:
		return fmt.Sprintf("Done %d from %s does not stop the run, because %s is not the acting seat.", f.re, f.member, f.member)
	case classBadFinding:
		return fmt.Sprintf("Finding %d from %s opened no discussion.", f.re, f.member)
	case classNoAggregate:
		return fmt.Sprintf("%s sent no aggregate.", f.member)
	case classBadAggregate:
		return fmt.Sprintf("Aggregate %d from %s was rejected.", f.re, f.member)
	case classNoStance:
		return fmt.Sprintf("%s sent no stance.", f.member)
	case classExtraStance:
		return fmt.Sprintf("%s sent more than one stance.", f.member)
	case classBadStance:
		return fmt.Sprintf("Stance %d from %s was rejected.", f.re, f.member)
	case classBadPass:
		return fmt.Sprintf("Pass %d from %s was rejected.", f.re, f.member)
	case classBadExtend:
		// The member is the extend's sender or a name it could not refresh, and the fact does not say which.
		return fmt.Sprintf("Extend %d was rejected for %s.", f.re, f.member)
	case classBadDeadlock:
		return fmt.Sprintf("Deadlock %d from %s was rejected.", f.re, f.member)
	case classNoDecision:
		return fmt.Sprintf("%s sent no usable decision on the stalled finding.", f.member)
	case classNoFix:
		return fmt.Sprintf("%s sent no fixed for the agreed change.", f.member)
	case classNoReport:
		return fmt.Sprintf("%s sent no done after the deadlock.", f.member)
	case classUnsettled:
		return fmt.Sprintf("Done %d stopped the run with findings unresolved.", f.re)
	case stopProtocol:
		return fmt.Sprintf("The run stopped on error %d.", f.re)
	case stopRefusal:
		return "The run stopped because the bus refused a call."
	case stopCommand:
		return "The run stopped because a start or tk call failed."
	case stopBus:
		return "The run stopped because the bus was unavailable."
	case stopLease:
		return "The run stopped because it lost the chat lease."
	case stopSignal:
		return "The run stopped on a signal."
	case stopRun:
		return "The run stopped on a failure of its own."
	}
	return fmt.Sprintf("The run reported %s.", f.class)
}
