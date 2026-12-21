// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"time"

	"latere.ai/x/topos/session"
)

// ReapInterval is how often serve runs Reap (spec 014).
const ReapInterval = 10 * time.Minute

// Reap is spec 014's reaper. Every idle session past its expires_at is
// ended expired, every ended session past its retention is deleted, every
// idempotency record that expired is removed, and so are the blob bodies
// a store keeps outside whose session is gone: retention runs from the
// session's last event, its end. A session with no retention is kept
// until someone deletes it. A running session is
// left for a later pass, since its runner holds it and its turn ends
// first, and so is one another writer holds or appends to meanwhile.
// Reap tries every session and returns the errors it met.
func (s *Server) Reap(ctx context.Context) error {
	now := s.o.Now()
	var errs []error
	errs = append(errs, s.eachSession(ctx, session.StatusIdle, func(sess session.Session) error {
		if sess.ExpiresAt.IsZero() || now.Before(sess.ExpiresAt) {
			return nil
		}
		ev, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusEnded, StopReason: session.StopExpired}, now)
		if err != nil {
			return err
		}
		batch := []session.Event{ev}
		// A pending wake ends with its session (spec 086).
		if sess.Wake != nil {
			cleared, err := s.clearedEvent(sess.Wake.TriggerID, session.WakeEnded, nil)
			if err != nil {
				return err
			}
			batch = []session.Event{cleared, ev}
		}
		session.Stamp(sess.ID, sess.LastSeq, batch)
		if _, err = s.o.Sessions.Append(ctx, sess.ID, sess.LastSeq, batch); err != nil {
			return skipHeld(err)
		}
		if sess.Wake != nil {
			s.dropWake(ctx, sess.ID, sess.Wake.TriggerID)
		}
		return nil
	}))
	errs = append(errs, s.eachSession(ctx, session.StatusEnded, func(sess session.Session) error {
		if sess.Limits.Retention == "" {
			return nil
		}
		keep, err := time.ParseDuration(sess.Limits.Retention)
		if err != nil {
			return err
		}
		if now.Before(sess.UpdatedAt.Add(keep)) {
			return nil
		}
		if err := s.o.Sessions.Delete(ctx, sess.ID); err != nil {
			return skipHeld(err)
		}
		s.dropAnswers(ctx, sess.ID)
		return nil
	}))
	errs = append(errs, s.o.Objects.PruneIdempotency(ctx, now))
	// A store that keeps blob bodies outside sweeps the ones a crash left
	// after their session's delete.
	if sw, ok := s.o.Sessions.(interface {
		SweepBlobs(context.Context, time.Time) error
	}); ok {
		errs = append(errs, sw.SweepBlobs(ctx, now))
	}
	// The identities of archived agents whose last session ended since
	// the last pass are disabled (spec 018).
	errs = append(errs, s.Reconcile(ctx))
	return errors.Join(errs...)
}

// eachSession calls fn with every session of one status, page by page.
func (s *Server) eachSession(ctx context.Context, status session.Status, fn func(session.Session) error) error {
	var errs []error
	cursor := ""
	for {
		page, next, err := s.o.Sessions.List(ctx, session.ListOptions{Status: status, Cursor: cursor})
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, sess := range page {
			errs = append(errs, fn(sess))
		}
		if next == "" {
			return errors.Join(errs...)
		}
		cursor = next
	}
}

// skipHeld is no error for a session another writer holds or appended to
// meanwhile, which the next pass takes up again.
func skipHeld(err error) error {
	if errors.Is(err, session.ErrLocked) || errors.Is(err, session.ErrSequenceConflict) || errors.Is(err, session.ErrNotFound) {
		return nil
	}
	return err
}
