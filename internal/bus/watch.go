// Copyright (c) 2026 Grant Carthew
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package bus

import (
	"context"
	"math"
	"time"

	"github.com/p3bot/hotseat/internal/store"
)

// watchQuery is one watch after the JSON object has been decoded.
// Each has field is false when the caller omitted that field.
type watchQuery struct {
	chat    string
	hasChat bool
	// cursor is a seq of chat. position is a position across every chat.
	cursor      int64
	hasCursor   bool
	position    int64
	hasPosition bool
	limit       int64
	hasLimit    bool
	rev         uint64
	hasRev      bool
	deadline    waitLimit
}

func (q watchQuery) hasBound() bool { return q.hasCursor || q.hasPosition }

func (q watchQuery) validate() error {
	if q.hasChat {
		if err := requireChat(q.chat); err != nil {
			return err
		}
	}
	if q.hasCursor && !q.hasChat {
		return rule(ReasonCursorNeedsChat)
	}
	if q.hasPosition && q.hasChat {
		return rule(ReasonPositionWithChat)
	}
	if q.hasCursor && q.cursor < 0 {
		return rule(ReasonCursorRange)
	}
	if q.hasPosition && q.position < 0 {
		return rule(ReasonPositionRange)
	}
	if q.hasBound() && !q.hasLimit {
		return rule(ReasonLimitRequired)
	}
	if q.hasLimit && (q.limit < 1 || q.limit > math.MaxInt) {
		return rule(ReasonLimitRange)
	}
	return nil
}

// Watch returns messages after the cursor of one chat, or after the position
// across every chat, and the current rev.
// It returns at once when a matching message exists, when rev is omitted, or
// when rev differs from the current counter. Otherwise it blocks until one of
// those holds, the deadline passes, ctx ends, or the bus stops. The waiter is added
// before the store is read, under the same lock as every commit.
func (s *Service) Watch(ctx context.Context, q watchQuery) (Result, error) {
	if err := q.validate(); err != nil {
		return asRefused(err)
	}
	var timerC <-chan time.Time
	if q.deadline.set {
		timer := time.NewTimer(q.deadline.remaining(s.clock()))
		timerC = timer.C
		defer timer.Stop()
	}

	w := &waiter{wake: make(chan struct{}, 1)}
	s.mu.Lock()
	held := true
	defer func() {
		if !held {
			s.mu.Lock()
		}
		s.removeWatch(w)
		s.mu.Unlock()
	}()
	s.addWatch(w)

	for {
		res, pending, err := s.evalWatch(ctx, q)
		if err != nil || !pending {
			return res, err
		}
		s.mu.Unlock()
		held = false
		s.log.Debug("watch blocking", "chat", q.chat)
		if s.onBlock != nil {
			s.onBlock(q.chat, "")
		}
		action := actWake
		select {
		case <-ctx.Done():
			action = actDrop
		case <-s.done:
			action = actDrop
		case <-w.wake:
		case <-timerC:
			action = actTimer
		}
		s.mu.Lock()
		held = true
		switch action {
		case actDrop:
			return Result{}, ErrDropped
		case actTimer:
			res, pending, err = s.evalWatch(ctx, q)
			if err != nil || !pending {
				return res, err
			}
			return Result{Outcome: OutcomeTimeout}, nil
		}
	}
}

// evalWatch reads the watch result. The caller holds s.mu.
func (s *Service) evalWatch(ctx context.Context, q watchQuery) (Result, bool, error) {
	res := Result{Outcome: OutcomeOK, Messages: []store.Message{}, Rev: s.rev}
	if q.hasBound() {
		var msgs []store.Message
		var more bool
		var err error
		if q.hasCursor {
			msgs, more, err = s.store.After(ctx, q.chat, q.cursor, int(q.limit))
		} else {
			msgs, more, err = s.store.AfterPosition(ctx, q.position, int(q.limit))
		}
		if err != nil {
			fres, ferr := s.fail(err, "watch")
			return fres, false, ferr
		}
		res.Messages, res.More = msgs, more
	}
	pending := len(res.Messages) == 0 && q.hasRev && q.rev == s.rev
	return res, pending, nil
}
