// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"latere.ai/x/pkg/statemachine"

	v1 "latere.ai/x/topos/manifest/v1"
)

// TriggerSaver writes a TriggerBook's objects where they persist. The
// book calls it before it changes its own state, so a write that fails
// leaves the book as it was. A nil saver keeps the book in the process.
type TriggerSaver interface {
	SaveTrigger(t Trigger) error
	// RemoveTrigger removes the trigger with its firings and keys.
	RemoveTrigger(id string) error
	SaveFiring(f Firing) error
	// SaveKey maps a trigger's key to its session; an empty session
	// removes the mapping.
	SaveKey(triggerID, key, sessionID string) error
	// SaveHold holds owner's triggers from since; nil releases them.
	SaveHold(owner string, since *time.Time) error
	// SaveRun writes a run (spec 088), replacing the run of its firing
	// and its scope.
	SaveRun(r Run) error
	// RemoveRuns removes the runs keys name.
	RemoveRuns(keys []RunKey) error
}

// KeySession is one stored mapping of a trigger's key to its session.
type KeySession struct {
	TriggerID string
	Key       string
	SessionID string
}

// TriggerBook is Triggers kept in the process: the memory store's, and
// the directory store's index of its files, which it writes through a
// TriggerSaver. Leases live in the process alone, since the book serves
// one process.
type TriggerBook struct {
	mu       sync.Mutex
	now      func() time.Time
	save     TriggerSaver
	triggers map[string]Trigger
	names    map[ownedName]string
	// firings holds each trigger's firings by dedupe string.
	firings map[string]map[string]Firing
	keys    map[string]map[string]string
	leases  map[string]triggerLease
	// holds maps each held owner to since when.
	holds map[string]time.Time
	// runs holds every run by its firing's id and then its scope (spec
	// 095); a run outlives its trigger (spec 088).
	runs map[string]map[string]Run
}

type triggerLease struct {
	holder string
	until  time.Time
}

// NewTriggerBook returns an empty book on the clock now, writing through
// save when it is not nil.
func NewTriggerBook(now func() time.Time, save TriggerSaver) *TriggerBook {
	if now == nil {
		now = time.Now
	}
	return &TriggerBook{now: now, save: save, triggers: map[string]Trigger{}, names: map[ownedName]string{},
		firings: map[string]map[string]Firing{}, keys: map[string]map[string]string{}, leases: map[string]triggerLease{}, holds: map[string]time.Time{}, runs: map[string]map[string]Run{}}
}

// Load fills the book with stored objects, without writing them again.
// A second trigger of one owner's name, and a firing or a key of no
// trigger, are refused.
func (b *TriggerBook) Load(ts []Trigger, fs []Firing, ks []KeySession) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range ts {
		key := ownedName{t.Owner, t.Name}
		if other := b.names[key]; other != "" {
			return fmt.Errorf("triggers %s and %s of one owner are both named %q", other, t.ID, t.Name)
		}
		b.triggers[t.ID], b.names[key] = t, t.ID
	}
	for _, f := range fs {
		if _, ok := b.triggers[f.TriggerID]; !ok {
			return fmt.Errorf("firing %s names trigger %s, which is not stored", f.ID, f.TriggerID)
		}
		b.firingsOf(f.TriggerID)[f.Dedupe] = f
	}
	for _, k := range ks {
		if _, ok := b.triggers[k.TriggerID]; !ok {
			return fmt.Errorf("a key names trigger %s, which is not stored", k.TriggerID)
		}
		b.keysOf(k.TriggerID)[k.Key] = k.SessionID
	}
	return nil
}

// LoadHolds fills the book with stored holds, without writing them again.
func (b *TriggerBook) LoadHolds(holds map[string]time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for owner, since := range holds {
		b.holds[owner] = since.UTC()
	}
}

func (b *TriggerBook) Hold(_ context.Context, owner string) (*time.Time, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	since, ok := b.holds[owner]
	if !ok {
		return nil, nil
	}
	return &since, nil
}

func (b *TriggerBook) SetHold(_ context.Context, owner string, since *time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if since == nil {
		if _, ok := b.holds[owner]; !ok {
			return nil
		}
		if b.save != nil {
			if err := b.save.SaveHold(owner, nil); err != nil {
				return err
			}
		}
		delete(b.holds, owner)
		return nil
	}
	if _, ok := b.holds[owner]; ok {
		return nil
	}
	at := since.UTC()
	if b.save != nil {
		if err := b.save.SaveHold(owner, &at); err != nil {
			return err
		}
	}
	b.holds[owner] = at
	return nil
}

func (b *TriggerBook) HeldOwners(context.Context) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.holds))
	for owner := range b.holds {
		out = append(out, owner)
	}
	slices.Sort(out)
	return out, nil
}

func (b *TriggerBook) firingsOf(id string) map[string]Firing {
	m := b.firings[id]
	if m == nil {
		m = map[string]Firing{}
		b.firings[id] = m
	}
	return m
}

func (b *TriggerBook) keysOf(id string) map[string]string {
	m := b.keys[id]
	if m == nil {
		m = map[string]string{}
		b.keys[id] = m
	}
	return m
}

func (b *TriggerBook) saveTrigger(t Trigger) error {
	if b.save == nil {
		return nil
	}
	return b.save.SaveTrigger(t)
}

func (b *TriggerBook) saveFiring(f Firing) error {
	if b.save == nil {
		return nil
	}
	return b.save.SaveFiring(f)
}

func (b *TriggerBook) trigger(id string) (Trigger, error) {
	t, ok := b.triggers[id]
	if !ok {
		return Trigger{}, fmt.Errorf("%w: trigger %s", ErrNotFound, id)
	}
	return t, nil
}

func (b *TriggerBook) Trigger(_ context.Context, id string) (Trigger, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trigger(id)
}

func (b *TriggerBook) TriggerByName(_ context.Context, owner, name string) (Trigger, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.triggers[b.names[ownedName{owner, name}]]
	if !ok {
		return Trigger{}, fmt.Errorf("%w: trigger %s", ErrNotFound, name)
	}
	return t, nil
}

func (b *TriggerBook) ListTriggers(_ context.Context, o TriggerList) ([]Trigger, string, error) {
	after, err := Uncursor(o.Cursor)
	if err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	var all []Trigger
	for _, t := range b.triggers {
		if t.ID > after && (len(o.Owners) == 0 || slices.Contains(o.Owners, t.Owner)) {
			all = append(all, t)
		}
	}
	b.mu.Unlock()
	slices.SortFunc(all, func(a, c Trigger) int { return cmp.Compare(a.ID, c.ID) })
	return page(all, o.Limit, func(t Trigger) string { return t.ID })
}

func (b *TriggerBook) PutTrigger(_ context.Context, t Trigger) error {
	if err := CheckTrigger(t); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	stored, held := b.triggers[t.ID]
	key := ownedName{t.Owner, t.Name}
	switch {
	case t.Version == 1 && !held:
		if b.names[key] != "" {
			return fmt.Errorf("%w: trigger %s exists", ErrConflict, t.Name)
		}
		t.NextFireAt, t.LastFiredAt, t.LastSessionID, t.Counts, t.Spend = utcPtr(t.NextFireAt), nil, "", v1.TriggerCounts{}, nil
		if err := b.saveTrigger(t); err != nil {
			return err
		}
		b.triggers[t.ID], b.names[key] = t, t.ID
		return nil
	case !held || (t.Version != stored.Version && t.Version != stored.Version+1):
		return fmt.Errorf("%w: trigger %s version %d does not follow the stored version", ErrConflict, t.ID, t.Version)
	case b.names[key] != "" && b.names[key] != t.ID:
		return fmt.Errorf("%w: trigger %s exists", ErrConflict, t.Name)
	}
	t.NextFireAt = utcPtr(t.NextFireAt)
	t.CreatedAt, t.LastFiredAt, t.LastSessionID, t.Counts, t.Spend = stored.CreatedAt, stored.LastFiredAt, stored.LastSessionID, stored.Counts, stored.Spend
	if err := b.saveTrigger(t); err != nil {
		return err
	}
	delete(b.names, ownedName{stored.Owner, stored.Name})
	b.triggers[t.ID], b.names[key] = t, t.ID
	return nil
}

func (b *TriggerBook) DeleteTrigger(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(id)
	if err != nil {
		return err
	}
	if b.save != nil {
		if err := b.save.RemoveTrigger(id); err != nil {
			return err
		}
	}
	delete(b.triggers, id)
	delete(b.names, ownedName{t.Owner, t.Name})
	delete(b.firings, id)
	delete(b.keys, id)
	delete(b.leases, id)
	return nil
}

func (b *TriggerBook) DueTriggers(_ context.Context, at time.Time) ([]Trigger, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Trigger
	for _, t := range b.triggers {
		if !t.Suspended && t.NextFireAt != nil && !t.NextFireAt.After(at) {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, c Trigger) int { return a.NextFireAt.Compare(*c.NextFireAt) })
	return out, nil
}

func (b *TriggerBook) SetSpend(_ context.Context, id string, spend v1.TriggerSpend) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(id)
	if err != nil {
		return err
	}
	t.Spend = &spend
	if err := b.saveTrigger(t); err != nil {
		return err
	}
	b.triggers[id] = t
	return nil
}

func (b *TriggerBook) SetNextFire(_ context.Context, id string, version int, at *time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(id)
	if err != nil || t.Version != version {
		return err
	}
	t.NextFireAt = utcPtr(at)
	if err := b.saveTrigger(t); err != nil {
		return err
	}
	b.triggers[id] = t
	return nil
}

func (b *TriggerBook) LeaseTrigger(_ context.Context, id, holder string, until time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.trigger(id); err != nil {
		return false, err
	}
	if l, ok := b.leases[id]; ok && l.holder != holder && b.now().Before(l.until) {
		return false, nil
	}
	b.leases[id] = triggerLease{holder: holder, until: until}
	return true, nil
}

func (b *TriggerBook) ReleaseTrigger(_ context.Context, id, holder string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l, ok := b.leases[id]; ok && l.holder == holder {
		delete(b.leases, id)
	}
	return nil
}

func (b *TriggerBook) ClaimFiring(_ context.Context, f Firing) (Firing, bool, error) {
	if err := CheckFiring(f); err != nil {
		return Firing{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(f.TriggerID)
	if err != nil {
		return Firing{}, false, err
	}
	held, ok := b.firingsOf(f.TriggerID)[f.Dedupe]
	unrecorded := ok && held.Outcome == ""
	switch {
	case !ok:
		f.Outcome, f.Reason, f.SessionID, f.Open = "", "", "", false
	case Retaken(held, f):
		// The firing runs again under its first id, and with the key
		// it was first recorded with when it has one; the failure or
		// the skip it counted is taken back.
		f.ID, f.Outcome, f.Reason, f.SessionID, f.Open = held.ID, "", "", "", false
		if len(held.FiredBy) > 0 {
			f.FiredBy = held.FiredBy
		}
		if held.Outcome != "" {
			Count(&t.Counts, held.Outcome, -1)
			if err := b.saveTrigger(t); err != nil {
				return Firing{}, false, err
			}
		}
	default:
		return held, false, nil
	}
	// The claim's own asks are no part of the firing kept.
	f.Until, f.RetakeRefused, f.Unrecorded = nil, false, false
	if err := b.saveFiring(f); err != nil {
		return Firing{}, false, err
	}
	b.triggers[t.ID] = t
	b.firingsOf(f.TriggerID)[f.Dedupe] = f
	f.Unrecorded = unrecorded
	return f, true, nil
}

func (b *TriggerBook) RecordFiring(_ context.Context, f Firing, from string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(f.TriggerID)
	if err != nil {
		return err
	}
	held, ok := b.firingsOf(f.TriggerID)[f.Dedupe]
	if !ok || held.ID != f.ID || held.Outcome != from {
		return fmt.Errorf("%w: firing %s is not %q: %w", ErrConflict, f.ID, from, statemachine.ErrIllegalTransition)
	}
	if err := CheckOutcomeStep(from, f.Outcome); err != nil {
		return fmt.Errorf("%w: firing %s: %w", ErrConflict, f.ID, err)
	}
	held.Outcome, held.Reason, held.Key, held.SessionID, held.Open = f.Outcome, f.Reason, f.Key, f.SessionID, f.Open
	Record(&t, held, from, b.now())
	if err := b.saveFiring(held); err != nil {
		return err
	}
	if err := b.saveTrigger(t); err != nil {
		return err
	}
	b.firingsOf(f.TriggerID)[f.Dedupe] = held
	b.triggers[t.ID] = t
	return nil
}

func (b *TriggerBook) SpendFiring(_ context.Context, f Firing, from string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(f.TriggerID)
	if err != nil {
		return err
	}
	held, ok := b.firingsOf(f.TriggerID)[f.Dedupe]
	if !ok || held.ID != f.ID || held.Outcome != from {
		return fmt.Errorf("%w: firing %s is not %q", ErrConflict, f.ID, from)
	}
	if b.save != nil {
		if err := b.save.RemoveTrigger(t.ID); err != nil {
			return err
		}
	}
	delete(b.triggers, t.ID)
	delete(b.names, ownedName{t.Owner, t.Name})
	delete(b.firings, t.ID)
	delete(b.keys, t.ID)
	delete(b.leases, t.ID)
	return nil
}

func (b *TriggerBook) CountFiltered(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, err := b.trigger(id)
	if err != nil {
		return err
	}
	Count(&t.Counts, OutcomeFiltered, 1)
	if err := b.saveTrigger(t); err != nil {
		return err
	}
	b.triggers[id] = t
	return nil
}

// sortedFirings is a trigger's firings that keep, oldest first.
func (b *TriggerBook) sortedFirings(id string, keep func(Firing) bool) []Firing {
	var out []Firing
	for _, f := range b.firings[id] {
		if keep(f) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, c Firing) int { return cmp.Compare(a.ID, c.ID) })
	return out
}

func (b *TriggerBook) Firings(_ context.Context, id string, limit int, cursor string) ([]Firing, string, error) {
	before, err := Uncursor(cursor)
	if err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	if _, err := b.trigger(id); err != nil {
		b.mu.Unlock()
		return nil, "", err
	}
	all := b.sortedFirings(id, func(f Firing) bool { return before == "" || f.ID < before })
	b.mu.Unlock()
	slices.Reverse(all)
	return page(all, limit, func(f Firing) string { return f.ID })
}

func (b *TriggerBook) HeldFirings(context.Context) ([]Firing, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Firing
	for id := range b.firings {
		out = append(out, b.sortedFirings(id, func(f Firing) bool { return f.Outcome == OutcomeHeld })...)
	}
	slices.SortFunc(out, func(a, c Firing) int { return cmp.Compare(a.ID, c.ID) })
	return out, nil
}

func (b *TriggerBook) OpenFirings(_ context.Context, id string) ([]Firing, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.trigger(id); err != nil {
		return nil, err
	}
	return b.sortedFirings(id, func(f Firing) bool { return f.Open }), nil
}

func (b *TriggerBook) CloseSession(_ context.Context, id, sessionID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.trigger(id); err != nil {
		return err
	}
	for dedupe, f := range b.firings[id] {
		if f.SessionID != sessionID || !f.Open {
			continue
		}
		f.Open = false
		if err := b.saveFiring(f); err != nil {
			return err
		}
		b.firings[id][dedupe] = f
	}
	for key, s := range b.keys[id] {
		if s != sessionID {
			continue
		}
		if b.save != nil {
			if err := b.save.SaveKey(id, key, ""); err != nil {
				return err
			}
		}
		delete(b.keys[id], key)
	}
	return nil
}

func (b *TriggerBook) TriggerSession(_ context.Context, id, key string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.keys[id][key]
	if !ok {
		return "", fmt.Errorf("%w: trigger %s names no session by its key", ErrNotFound, id)
	}
	return s, nil
}

func (b *TriggerBook) SetTriggerSession(_ context.Context, id, key, sessionID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, err := b.trigger(id); err != nil {
		return err
	}
	if b.save != nil {
		if err := b.save.SaveKey(id, key, sessionID); err != nil {
			return err
		}
	}
	b.keysOf(id)[key] = sessionID
	return nil
}

// utcPtr is at in UTC, nil for nil.
func utcPtr(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	u := at.UTC()
	return &u
}

// LoadRuns fills the book with stored runs, without writing them again.
func (b *TriggerBook) LoadRuns(rs []Run) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range rs {
		r.At = r.At.UTC()
		b.putRun(r)
	}
}

// putRun keeps r in the book, under its firing and its scope.
func (b *TriggerBook) putRun(r Run) {
	if b.runs[r.FiringID] == nil {
		b.runs[r.FiringID] = map[string]Run{}
	}
	b.runs[r.FiringID][r.Scope] = r
}

func (b *TriggerBook) PutRun(_ context.Context, r Run) error {
	if err := CheckRun(r); err != nil {
		return err
	}
	r.At = r.At.UTC()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.save != nil {
		if err := b.save.SaveRun(r); err != nil {
			return err
		}
	}
	b.putRun(r)
	return nil
}

func (b *TriggerBook) SetRunCosts(_ context.Context, costs []RunCost) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range costs {
		for _, r := range b.runs[c.FiringID] {
			if !c.Matches(r) {
				continue
			}
			next := r.Costed(c)
			if next == r {
				continue
			}
			if b.save != nil {
				if err := b.save.SaveRun(next); err != nil {
					return err
				}
			}
			b.putRun(next)
		}
	}
	return nil
}

func (b *TriggerBook) Runs(_ context.Context, owner string, since time.Time) ([]Run, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Run
	for _, scopes := range b.runs {
		for _, r := range scopes {
			if r.Owner == owner && !r.At.Before(since) {
				out = append(out, r)
			}
		}
	}
	slices.SortFunc(out, compareRuns)
	return out, nil
}

func (b *TriggerBook) PruneRuns(_ context.Context, before time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []RunKey
	for _, scopes := range b.runs {
		for _, r := range scopes {
			if r.At.Before(before) {
				keys = append(keys, r.Key())
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	slices.SortFunc(keys, func(a, b RunKey) int {
		return cmp.Or(cmp.Compare(a.FiringID, b.FiringID), cmp.Compare(a.Scope, b.Scope))
	})
	if b.save != nil {
		if err := b.save.RemoveRuns(keys); err != nil {
			return err
		}
	}
	for _, k := range keys {
		delete(b.runs[k.FiringID], k.Scope)
		if len(b.runs[k.FiringID]) == 0 {
			delete(b.runs, k.FiringID)
		}
	}
	return nil
}

// compareRuns orders runs by time, those of one time by firing id and
// then by scope, as Runs lists them.
func compareRuns(a, b Run) int {
	return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.FiringID, b.FiringID), cmp.Compare(a.Scope, b.Scope))
}
