// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package run drives one chat on a bus that is already listening.
// It shells out to start and tk. It does not start the bus and it does not
// open the database.
//
// New creates a chat and stores its setup with it: the task, the roster as
// name, module, and model, the seat, the ticket, the prompts, the
// instructions, the permission, and the launch directory. Continue drives an
// existing chat from that stored setup alone, and refuses a missing chat or an
// incomplete setup before it takes the lease. Each member process gets
// HOTSEAT_ADDRESS and, when set, an absolute HOTSEAT_TOKEN_FILE in its
// environment, so its chat commands reach the bus run calls without a flag in
// the prompt. The token itself is never in an environment or a prompt.
//
// A finding a member sends during a turn set opens a discussion. run
// schedules the speakers, settles a finding only when every live member but
// the proposer agrees, launches the finder to apply a settled change, and
// reports the stop result from the messages and records before the stopping
// done. The stopping done is the seat's, or the backup's while the seat is
// timed-out. Any other done stored before the stop is stored once as a bad
// done error and never stops the run afterwards.
//
// run keeps its decisions as decision records in the store: a set when a set
// closes, a grouping of its duplicates, a settle, a fix, a halt, and a stop
// naming the stopping done, written before the close. Records are facts
// keyed by message seq and hold no phase, mode, or cursor. run reads them once
// at start and keeps each one a write returns, and a continuation resumes from
// them and the transcript. run sends no message that it reads back as state.
// Its messages for readers are settled, to owner, because no participant
// states a settle, and restarted, to the roster in the finding's thread, when
// a continuation restarts a discussion whose thread holds an earlier stance.
//
// run holds the chat's conductor lease from before it acts on the
// chat until it exits. It mints a random holder at start, renews the
// lease in the background, and sends the holder on every record, member
// status, and session write and every send. A refused renewal, or a write
// refused for want of the lease, stops the run without killing a member: it
// waits for the members it launched, stops watching the members it adopted,
// writes nothing more, and leaves every member for the next holder to adopt.
// A continuation of a chat another conductor holds waits once for
// that lease to run out.
//
// A run that held its lease and stops on an error sends one error to
// owner whose class attribute is its stop class, stopped by protocol, refusal,
// command, bus, lease, signal, or run, before it waits for any member or
// releases the lease. Each cause is typed where it enters run, and the first one is the
// stop. Every error after a signal is its fallout, so that stop is the signal.
//
// A member row stores the pid and the host's start token for that process,
// read right after the launch. A continuation adopts a live process only when
// its token equals the stored one, so a reused pid is never adopted and no
// host time is compared with a bus time.
//
// Only the holder enforces the process limit. A run that lost its lease or
// died enforces none, and a continuation gives each process it adopts the
// full limit, counted from adoption.
//
// Every prompt names the exact --re for the kind it asks for. A finding,
// stance, pass, extend, deadlock, aggregate, or fixed whose re is missing or
// is not the message run expects is rejected under its kind's class, so what
// run counts is what the thread holds. Each protocol launch gives one unnamed
// read of its whole thread, and its prompt names messages by sender and title
// with the seq in brackets. A protocol error carries its class and the member
// it names as attributes. Its re is the message that caused it, or, when none
// did and it is about one launch, that launch's thread root. An error about
// the run as a whole names no message. Its body is a sentence for a reader,
// and nothing reads it. An error a continuation can meet again takes a
// transaction id derived from its fact, so it is stored once. A stored copy
// with the same class, member, and re is that error whatever its body says, so
// a build that words the sentence differently continues the chat.
//
// run writes no stdout text. New and Continue report values to a Reporter their
// caller supplies: the header once the chat and lease are held, and the
// result at exit, which carries the same StopResult ReadStatus returns. The
// caller owns the text format. stderr carries member output, and with Verbose
// one event line per launch, exit, adoption, turn, and stored error.
//
// ReadStatus is the read-only side for hotseat chat status. It builds the same
// ledger from bus reads with the same builder run uses, and reports the stop
// result of a recorded done by the same rule, so the two cannot disagree.
package run
