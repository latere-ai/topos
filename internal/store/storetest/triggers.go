// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"latere.ai/x/topos/internal/store"
	v1 "latere.ai/x/topos/manifest/v1"
	"latere.ai/x/topos/session"
)

// NewTrigger is a trigger of owner's under name at version 1, with a
// document that reads back as a Trigger.
func NewTrigger(owner, name string, created time.Time) store.Trigger {
	id := session.NewID(session.PrefixTrigger)
	doc := fmt.Sprintf(`{"apiVersion":"topos.latere.ai/v1","kind":"Trigger","metadata":{"name":%q},"spec":{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","schedule":"@hourly","timeZone":"UTC","session":{"message":"Go.","endOnIdle":true},"skipIfActive":true,"maxAge":"1h","suspend":false},"status":{"id":%q,"version":1,"digest":"sha256:1"}}`, name, id)
	return store.Trigger{ID: id, Name: name, Owner: owner, Claims: map[string]any{"context": "c1"}, AgentID: "agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C",
		Version: 1, Digest: "sha256:1", Doc: []byte(doc), CreatedAt: created, UpdatedAt: created}
}

// NewFiring is a firing of the trigger id, deduplicated by dedupe.
func NewFiring(id, dedupe, origin string, at time.Time) store.Firing {
	return store.Firing{ID: session.NewID(session.PrefixFiring), TriggerID: id, Dedupe: dedupe, Origin: origin, Replica: "r1", Time: at, ReceivedAt: at}
}

// triggers: a trigger is stored, read by id and by its owner's name,
// versioned by apply, and listed; its names are per owner; it is
// deleted with its firings and keys; and the lookup reads it.
func triggers(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "nightly", clock.Now())
	next := clock.Now().Add(time.Hour)
	tr.NextFireAt = &next
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	for _, read := range []func() (store.Trigger, error){
		func() (store.Trigger, error) { return st.Trigger(ctx, tr.ID) },
		func() (store.Trigger, error) { return st.TriggerByName(ctx, "alice", "nightly") },
	} {
		got, err := read()
		if err != nil || got.ID != tr.ID || got.Owner != "alice" || fmt.Sprint(got.Claims) != "map[context:c1]" || got.AgentID != tr.AgentID || got.Version != 1 ||
			string(got.Doc) != string(tr.Doc) || got.NextFireAt == nil || !got.NextFireAt.Equal(next) || !got.CreatedAt.Equal(tr.CreatedAt) {
			t.Fatalf("the stored trigger = %+v, %v", got, err)
		}
	}
	if _, err := st.TriggerByName(ctx, "bob", "nightly"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("alice's name read as bob's: %v", err)
	}
	if _, err := st.Trigger(ctx, session.NewID(session.PrefixTrigger)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown id: %v", err)
	}
	dup := NewTrigger("alice", "nightly", clock.Now())
	if err := st.PutTrigger(ctx, dup); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second trigger of alice's name: %v", err)
	}
	bobs := NewTrigger("bob", "nightly", clock.Now())
	if err := st.PutTrigger(ctx, bobs); err != nil {
		t.Fatalf("bob's trigger of alice's name: %v", err)
	}
	if err := st.PutTrigger(ctx, store.Trigger{ID: "trg_x"}); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("a malformed trigger: %v", err)
	}

	// A firing is recorded, and the next apply keeps it.
	fr := NewFiring(tr.ID, "d1", store.OriginEvent, clock.Now())
	if _, fresh, err := st.ClaimFiring(ctx, fr); err != nil || !fresh {
		t.Fatalf("claim: %v, %v", fresh, err)
	}
	fr.Outcome, fr.SessionID = store.OutcomeStarted, "ses_1"
	if err := st.RecordFiring(ctx, fr, ""); err != nil {
		t.Fatal(err)
	}
	v2 := tr
	v2.Version, v2.Digest, v2.Suspended, v2.NextFireAt, v2.Claims = 2, "sha256:2", true, nil, map[string]any{"context": ""}
	if err := st.PutTrigger(ctx, v2); err != nil {
		t.Fatal(err)
	}
	got, err := st.Trigger(ctx, tr.ID)
	if err != nil || got.Version != 2 || !got.Suspended || got.NextFireAt != nil || fmt.Sprint(got.Claims) != "map[context:]" || got.Counts.Started != 1 || got.LastSessionID != "ses_1" || got.LastFiredAt == nil || !got.CreatedAt.Equal(tr.CreatedAt) {
		t.Fatalf("after the second apply: %+v, %v", got, err)
	}
	same := v2
	same.Doc = []byte(strings.Replace(string(tr.Doc), `"metadata":{"name":"nightly"}`, `"metadata":{"name":"nightly","displayName":"Nightly"}`, 1))
	if err := st.PutTrigger(ctx, same); err != nil {
		t.Fatalf("a change to the metadata alone: %v", err)
	}
	for _, v := range []int{1, 4} {
		skip := v2
		skip.Version = v
		if err := st.PutTrigger(ctx, skip); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("version %d after 2: %v", v, err)
		}
	}
	if err := st.SetTriggerSession(ctx, tr.ID, "k", "ses_1"); err != nil {
		t.Fatal(err)
	}

	l := store.LookupIn(st, "alice", "alice")
	if doc, err := l.Trigger(ctx, "nightly"); err != nil || doc.Status.ID != tr.ID || doc.Metadata.DisplayName != "Nightly" {
		t.Fatalf("the lookup of alice's trigger: %+v, %v", doc, err)
	}
	if _, err := store.LookupIn(st, "carol", "carol").Trigger(ctx, "nightly"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("carol's lookup of another owner's name: %v", err)
	}

	var ids []string
	cursor := ""
	for {
		page, next, err := st.ListTriggers(ctx, store.TriggerList{Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range page {
			ids = append(ids, x.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if want := []string{tr.ID, bobs.ID}; !slices.Equal(ids, want) {
		t.Fatalf("the triggers paged as %v, want %v", ids, want)
	}
	if mine, _, err := st.ListTriggers(ctx, store.TriggerList{Owners: []string{"bob"}}); err != nil || len(mine) != 1 || mine[0].ID != bobs.ID {
		t.Fatalf("bob's triggers: %+v, %v", mine, err)
	}
	if _, _, err := st.ListTriggers(ctx, store.TriggerList{Cursor: "!!"}); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("a forged cursor: %v", err)
	}

	if err := st.DeleteTrigger(ctx, tr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Trigger(ctx, tr.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a deleted trigger: %v", err)
	}
	if _, _, err := st.Firings(ctx, tr.ID, 0, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a deleted trigger's firings: %v", err)
	}
	if _, err := st.TriggerSession(ctx, tr.ID, "k"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a deleted trigger's key: %v", err)
	}
	if err := st.DeleteTrigger(ctx, tr.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a second delete: %v", err)
	}
	again := NewTrigger("alice", "nightly", clock.Now())
	if err := st.PutTrigger(ctx, again); err != nil {
		t.Fatalf("the name after a delete: %v", err)
	}
}

// triggerSchedules: a due trigger is listed until its next fire time
// moves past the instant, a suspended one never is, and an event
// trigger has no fire time.
func triggerSchedules(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	now := clock.Now()
	due, later, paused, event := NewTrigger("alice", "due", now), NewTrigger("alice", "later", now), NewTrigger("alice", "paused", now), NewTrigger("alice", "event", now)
	at, after := now.Add(-time.Minute), now.Add(time.Hour)
	due.NextFireAt, later.NextFireAt, paused.NextFireAt, paused.Suspended = &at, &after, &at, true
	for _, x := range []store.Trigger{due, later, paused, event} {
		if err := st.PutTrigger(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.DueTriggers(ctx, now)
	if err != nil || len(list) != 1 || list[0].ID != due.ID {
		t.Fatalf("due at now: %+v, %v", list, err)
	}
	if list, err := st.DueTriggers(ctx, after); err != nil || len(list) != 2 || list[0].ID != due.ID || list[1].ID != later.ID {
		t.Fatalf("due in an hour, soonest first: %+v, %v", list, err)
	}
	if err := st.SetNextFire(ctx, due.ID, due.Version, &after); err != nil {
		t.Fatal(err)
	}
	if list, err := st.DueTriggers(ctx, now); err != nil || len(list) != 0 {
		t.Fatalf("due after the move: %+v, %v", list, err)
	}
	// The fire time of a version an apply replaced moves nothing.
	if err := st.SetNextFire(ctx, due.ID, due.Version+1, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, due.ID); err != nil || got.NextFireAt == nil || !got.NextFireAt.Equal(after) {
		t.Fatalf("a move of another version's fire time: %+v, %v", got, err)
	}
	if err := st.SetNextFire(ctx, due.ID, due.Version, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, due.ID); err != nil || got.NextFireAt != nil {
		t.Fatalf("a cleared fire time: %+v, %v", got, err)
	}
	if err := st.SetNextFire(ctx, session.NewID(session.PrefixTrigger), 1, &at); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the fire time of no trigger: %v", err)
	}
}

// triggerLeases: one holder at a time holds a trigger's lease, it renews
// its own, another takes it once it expires or is released, and a
// release by another holder keeps it.
func triggerLeases(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "t", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	until := clock.Now().Add(time.Minute)
	take := func(holder string, want bool) {
		t.Helper()
		if ok, err := st.LeaseTrigger(ctx, tr.ID, holder, until); err != nil || ok != want {
			t.Fatalf("%s takes the lease: %v, %v; want %v", holder, ok, err, want)
		}
	}
	take("a", true)
	take("a", true)
	take("b", false)
	if err := st.ReleaseTrigger(ctx, tr.ID, "b"); err != nil {
		t.Fatal(err)
	}
	take("b", false)
	clock.Advance(2 * time.Minute)
	until = clock.Now().Add(time.Minute)
	take("b", true)
	take("a", false)
	if err := st.ReleaseTrigger(ctx, tr.ID, "b"); err != nil {
		t.Fatal(err)
	}
	take("a", true)
	if _, err := st.LeaseTrigger(ctx, session.NewID(session.PrefixTrigger), "a", until); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the lease of no trigger: %v", err)
	}

	// Replicas racing one free lease take it once.
	other := NewTrigger("alice", "raced", clock.Now())
	if err := st.PutTrigger(ctx, other); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 8 {
		wg.Go(func() {
			ok, err := st.LeaseTrigger(ctx, other.ID, fmt.Sprintf("h%d", i), until)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				won++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d holders took one lease", won)
	}
}

// triggerFirings: a firing is claimed once per dedupe string, a failed
// or unrecorded one is taken again under its id, a record moves its
// outcome only from the one named and moves the counts with it, a
// filtered event is counted, and firings list newest first.
func triggerFirings(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "t", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	first := NewFiring(tr.ID, "github:1", store.OriginEvent, clock.Now())
	first.Envelope = []byte(`{"id":"1","product":"github"}`)
	got, fresh, err := st.ClaimFiring(ctx, first)
	if err != nil || !fresh || got.ID != first.ID || got.Outcome != "" || got.Unrecorded {
		t.Fatalf("a first claim: %+v, %v, %v", got, fresh, err)
	}
	// Unrecorded, a claim under the lease takes it again, and says so.
	retry := NewFiring(tr.ID, "github:1", store.OriginEvent, clock.Now())
	retry.Envelope = first.Envelope
	if got, fresh, err := st.ClaimFiring(ctx, retry); err != nil || !fresh || got.ID != first.ID || !got.Unrecorded {
		t.Fatalf("a claim of an unrecorded firing: %+v, %v, %v", got, fresh, err)
	}
	first.Outcome, first.Key, first.SessionID, first.Open = store.OutcomeStarted, "o/r#1", "ses_1", true
	if err := st.RecordFiring(ctx, first, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordFiring(ctx, first, ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second record from no outcome: %v", err)
	}
	got, fresh, err = st.ClaimFiring(ctx, retry)
	if err != nil || fresh || got.ID != first.ID || got.Outcome != store.OutcomeStarted || got.Key != "o/r#1" || got.SessionID != "ses_1" || string(got.Envelope) != string(first.Envelope) || got.Origin != store.OriginEvent || !got.Open {
		t.Fatalf("a redelivery answers the first firing: %+v, %v, %v", got, fresh, err)
	}

	failed := NewFiring(tr.ID, "github:2", store.OriginEvent, clock.Now())
	if _, _, err := st.ClaimFiring(ctx, failed); err != nil {
		t.Fatal(err)
	}
	failed.Outcome, failed.Reason = store.OutcomeFailed, "authorizer_unavailable"
	if err := st.RecordFiring(ctx, failed, ""); err != nil {
		t.Fatal(err)
	}
	if tt, err := st.Trigger(ctx, tr.ID); err != nil || tt.Counts.Failed != 1 || tt.Counts.Started != 1 {
		t.Fatalf("counts after a failure: %+v, %v", tt.Counts, err)
	}
	again, fresh, err := st.ClaimFiring(ctx, NewFiring(tr.ID, "github:2", store.OriginEvent, clock.Now()))
	if err != nil || !fresh || again.ID != failed.ID || again.Outcome != "" || again.Reason != "" || again.Unrecorded {
		t.Fatalf("a failed firing is taken again: %+v, %v, %v", again, fresh, err)
	}
	again.Outcome, again.SessionID = store.OutcomeContinued, "ses_1"
	if err := st.RecordFiring(ctx, again, ""); err != nil {
		t.Fatal(err)
	}
	held := NewFiring(tr.ID, "github:3", store.OriginEvent, clock.Now())
	if _, _, err := st.ClaimFiring(ctx, held); err != nil {
		t.Fatal(err)
	}
	held.Outcome = store.OutcomeHeld
	if err := st.RecordFiring(ctx, held, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.CountFiltered(ctx, tr.ID); err != nil {
		t.Fatal(err)
	}
	tt, err := st.Trigger(ctx, tr.ID)
	want := v1.TriggerCounts{Started: 1, Continued: 1, Held: 1, Filtered: 1}
	if err != nil || tt.Counts != want || tt.LastSessionID != "ses_1" || tt.LastFiredAt == nil {
		t.Fatalf("counts %+v, want %+v; %v", tt.Counts, want, err)
	}
	held.Outcome, held.SessionID = store.OutcomeContinued, "ses_1"
	if err := st.RecordFiring(ctx, held, store.OutcomeHeld); err != nil {
		t.Fatal(err)
	}
	if tt, err := st.Trigger(ctx, tr.ID); err != nil || tt.Counts.Held != 0 || tt.Counts.Continued != 2 {
		t.Fatalf("a held firing sent moves its count: %+v, %v", tt.Counts, err)
	}
	if err := st.RecordFiring(ctx, NewFiring(tr.ID, "none", store.OriginEvent, clock.Now()), ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a record of an unclaimed firing: %v", err)
	}
	if _, _, err := st.ClaimFiring(ctx, store.Firing{ID: "frg_x"}); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("a malformed firing: %v", err)
	}
	if _, _, err := st.ClaimFiring(ctx, NewFiring(session.NewID(session.PrefixTrigger), "d", store.OriginEvent, clock.Now())); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a firing of no trigger: %v", err)
	}

	var ids []string
	cursor := ""
	for {
		page, next, err := st.Firings(ctx, tr.ID, 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range page {
			ids = append(ids, x.ID)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if want := []string{held.ID, failed.ID, first.ID}; !slices.Equal(ids, want) {
		t.Fatalf("the firings paged as %v, want newest first %v", ids, want)
	}
}

// triggerSpend: the firing that spends a one-shot trigger deletes it,
// its firings and its keys, only from the outcome it names (spec 086).
func triggerSpend(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "once", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	fr := NewFiring(tr.ID, "schedule:1", store.OriginSchedule, clock.Now())
	if _, _, err := st.ClaimFiring(ctx, fr); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTriggerSession(ctx, tr.ID, "", "ses_1"); err != nil {
		t.Fatal(err)
	}
	fr.Outcome, fr.SessionID = store.OutcomeStarted, "ses_1"
	if err := st.SpendFiring(ctx, fr, store.OutcomeHeld); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a spend from another outcome: %v", err)
	}
	if err := st.SpendFiring(ctx, NewFiring(tr.ID, "none", store.OriginSchedule, clock.Now()), ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a spend of an unclaimed firing: %v", err)
	}
	if err := st.SpendFiring(ctx, fr, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Trigger(ctx, tr.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the spent trigger: %v", err)
	}
	if _, err := st.TriggerByName(ctx, "alice", "once"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the spent trigger's name: %v", err)
	}
	if err := st.SpendFiring(ctx, fr, ""); !errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second spend: %v", err)
	}
	// The name is free again: a wake set anew applies it.
	if err := st.PutTrigger(ctx, NewTrigger("alice", "once", clock.Now())); err != nil {
		t.Fatalf("the name of a spent trigger: %v", err)
	}
}

// triggerAllowance: a firing skipped at its trigger's allowance is taken
// again by the next claim of it under its first id, its count taken back;
// and a trigger's spend reads back, is kept through a later apply and
// replaced by the next (spec 087).
func triggerAllowance(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "watch", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Spend != nil {
		t.Fatalf("a trigger never counted: %+v, %v", got.Spend, err)
	}
	fr := NewFiring(tr.ID, "schedule:once", store.OriginSchedule, clock.Now())
	if _, _, err := st.ClaimFiring(ctx, fr); err != nil {
		t.Fatal(err)
	}
	fr.Outcome = store.OutcomeSkippedBudget
	if err := st.RecordFiring(ctx, fr, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Counts.SkippedBudget != 1 {
		t.Fatalf("counts after a skip: %+v, %v", got.Counts, err)
	}
	again, fresh, err := st.ClaimFiring(ctx, NewFiring(tr.ID, "schedule:once", store.OriginSchedule, clock.Now()))
	if err != nil || !fresh || again.ID != fr.ID || again.Outcome != "" {
		t.Fatalf("a skipped firing is taken again: %+v, %v, %v", again, fresh, err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Counts.SkippedBudget != 0 {
		t.Fatalf("the skip's count was not taken back: %+v, %v", got.Counts, err)
	}
	again.Outcome, again.SessionID = store.OutcomeStarted, "ses_1"
	if err := st.RecordFiring(ctx, again, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Counts != (v1.TriggerCounts{Started: 1}) {
		t.Fatalf("counts once it ran: %+v, %v", got.Counts, err)
	}

	perLook, perWeek := int64(400000), int64(5000000)
	spend := v1.TriggerSpend{WindowDays: 7, SpentUSDMicro: 1200000, PerWeekUSDMicro: &perWeek, PerLookUSDMicro: &perLook, ExpectedLooks: 4, ProjectedUSDMicro: new(int64(2800000))}
	if err := st.SetSpend(ctx, tr.ID, spend); err != nil {
		t.Fatal(err)
	}
	got, err := st.Trigger(ctx, tr.ID)
	if err != nil || got.Spend == nil || got.Spend.SpentUSDMicro != 1200000 || *got.Spend.PerWeekUSDMicro != perWeek || *got.Spend.ProjectedUSDMicro != 2800000 || got.Spend.ExpectedLooks != 4 {
		t.Fatalf("the spend read back as %+v, %v", got.Spend, err)
	}
	tr.Version, tr.UpdatedAt = 2, clock.Now()
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Spend == nil || got.Spend.SpentUSDMicro != 1200000 {
		t.Fatalf("a later apply dropped the spend: %+v, %v", got.Spend, err)
	}
	if err := st.SetSpend(ctx, tr.ID, v1.TriggerSpend{WindowDays: 7}); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Spend == nil || got.Spend.SpentUSDMicro != 0 || got.Spend.PerWeekUSDMicro != nil {
		t.Fatalf("the next spend did not replace it: %+v, %v", got.Spend, err)
	}
	if err := st.SetSpend(ctx, session.NewID(session.PrefixTrigger), spend); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the spend of no trigger: %v", err)
	}
}

// triggerHolds: an owner's hold reads back with its since, a second set
// keeps the first since, the held owners are listed, and a release, and
// a release of none, holds nothing (spec 086).
func triggerHolds(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	if since, err := st.Hold(ctx, "alice"); err != nil || since != nil {
		t.Fatalf("an owner never held: %v, %v", since, err)
	}
	first := clock.Now().UTC()
	if err := st.SetHold(ctx, "alice", &first); err != nil {
		t.Fatal(err)
	}
	later := first.Add(time.Hour)
	if err := st.SetHold(ctx, "alice", &later); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHold(ctx, "bob", &later); err != nil {
		t.Fatal(err)
	}
	if since, err := st.Hold(ctx, "alice"); err != nil || since == nil || !since.Equal(first) {
		t.Fatalf("alice's hold: %v, %v", since, err)
	}
	if held, err := st.HeldOwners(ctx); err != nil || !slices.Equal(held, []string{"alice", "bob"}) {
		t.Fatalf("the held owners: %v, %v", held, err)
	}
	if err := st.SetHold(ctx, "alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetHold(ctx, "carol", nil); err != nil {
		t.Fatal(err)
	}
	if since, err := st.Hold(ctx, "alice"); err != nil || since != nil {
		t.Fatalf("alice's released hold: %v, %v", since, err)
	}
	if held, err := st.HeldOwners(ctx); err != nil || !slices.Equal(held, []string{"bob"}) {
		t.Fatalf("the held owners after a release: %v, %v", held, err)
	}
}

// triggerFiredBy: a firing keeps the key that fired it, read back by the
// claim, the held list and the firings list, and a firing no key fired
// reads back with none. A failed or unrecorded firing taken again keeps
// the key it was first recorded with, whatever the new claim names, and
// takes the new claim's only when it has none (spec 078).
func triggerFiredBy(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "t", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	key := `{"authorization_details":[{"actions":["topos:trigger.fire"],"type":"latere-authz"}],"token_use":"pat"}`
	other := `{"token_use":"sak"}`
	claim := func(dedupe, firedBy string, want string) store.Firing {
		t.Helper()
		fr := NewFiring(tr.ID, dedupe, store.OriginEvent, clock.Now())
		if firedBy != "" {
			fr.FiredBy = []byte(firedBy)
		}
		got, fresh, err := st.ClaimFiring(ctx, fr)
		if err != nil || !fresh || string(got.FiredBy) != want {
			t.Fatalf("a claim of %s naming %q: %q, %v, %v; want %q", dedupe, firedBy, got.FiredBy, fresh, err, want)
		}
		return got
	}
	record := func(fr store.Firing, outcome string) {
		t.Helper()
		fr.Outcome = outcome
		if err := st.RecordFiring(ctx, fr, ""); err != nil {
			t.Fatal(err)
		}
	}

	held := claim("github:1", key, key)
	record(held, store.OutcomeHeld)
	if list, err := st.HeldFirings(ctx); err != nil || len(list) != 1 || string(list[0].FiredBy) != key {
		t.Fatalf("a held firing's key: %+v, %v", list, err)
	}
	// A failed firing taken again keeps its key, under another key's
	// claim and, unrecorded, under one that names none.
	record(claim("github:2", key, key), store.OutcomeFailed)
	claim("github:2", other, key)
	claim("github:2", "", key)
	// A failed firing no key fired takes the key of the claim that takes
	// it again.
	record(claim("github:3", "", ""), store.OutcomeFailed)
	record(claim("github:3", other, other), store.OutcomeStarted)
	record(claim("github:4", "", ""), store.OutcomeStarted)

	page, _, err := st.Firings(ctx, tr.ID, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"github:1": key, "github:2": key, "github:3": other, "github:4": ""}
	if len(page) != len(want) {
		t.Fatalf("%d firings, want %d", len(page), len(want))
	}
	for _, x := range page {
		if string(x.FiredBy) != want[x.Dedupe] {
			t.Errorf("the firing %s reads back the key %q, want %q", x.Dedupe, x.FiredBy, want[x.Dedupe])
		}
	}
}

// triggerHeldAndOpen: held firings list oldest first across triggers;
// open firings are a trigger's started ones until their session is
// closed, which also clears the key that names it.
func triggerHeldAndOpen(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	a, b := NewTrigger("alice", "a", clock.Now()), NewTrigger("alice", "b", clock.Now())
	for _, x := range []store.Trigger{a, b} {
		if err := st.PutTrigger(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	record := func(tr store.Trigger, dedupe, outcome, sess string) store.Firing {
		t.Helper()
		fr := NewFiring(tr.ID, dedupe, store.OriginEvent, clock.Now())
		if _, _, err := st.ClaimFiring(ctx, fr); err != nil {
			t.Fatal(err)
		}
		fr.Outcome, fr.SessionID, fr.Open = outcome, sess, outcome == store.OutcomeStarted
		if err := st.RecordFiring(ctx, fr, ""); err != nil {
			t.Fatal(err)
		}
		return fr
	}
	h1 := record(a, "1", store.OutcomeHeld, "")
	s1 := record(a, "2", store.OutcomeStarted, "ses_1")
	h2 := record(b, "1", store.OutcomeHeld, "")
	h3 := record(a, "3", store.OutcomeHeld, "")
	s2 := record(a, "4", store.OutcomeStarted, "ses_2")
	record(a, "5", store.OutcomeContinued, "ses_1")
	held, err := st.HeldFirings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range held {
		ids = append(ids, x.ID)
	}
	if want := []string{h1.ID, h2.ID, h3.ID}; !slices.Equal(ids, want) {
		t.Fatalf("held firings %v, want oldest first %v", ids, want)
	}
	open, err := st.OpenFirings(ctx, a.ID)
	if err != nil || len(open) != 2 || open[0].ID != s1.ID || open[1].ID != s2.ID {
		t.Fatalf("open firings: %+v, %v", open, err)
	}
	if err := st.SetTriggerSession(ctx, a.ID, "k1", "ses_1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTriggerSession(ctx, a.ID, "k2", "ses_2"); err != nil {
		t.Fatal(err)
	}
	if s, err := st.TriggerSession(ctx, a.ID, "k1"); err != nil || s != "ses_1" {
		t.Fatalf("key k1: %q, %v", s, err)
	}
	if err := st.SetTriggerSession(ctx, a.ID, "k1", "ses_3"); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseSession(ctx, a.ID, "ses_1"); err != nil {
		t.Fatal(err)
	}
	if open, err := st.OpenFirings(ctx, a.ID); err != nil || len(open) != 1 || open[0].ID != s2.ID {
		t.Fatalf("open after ses_1 closed: %+v, %v", open, err)
	}
	if s, err := st.TriggerSession(ctx, a.ID, "k1"); err != nil || s != "ses_3" {
		t.Fatalf("a key mapped to another session is kept: %q, %v", s, err)
	}
	if err := st.CloseSession(ctx, a.ID, "ses_2"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TriggerSession(ctx, a.ID, "k2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the key of a closed session: %v", err)
	}
	if _, err := st.TriggerSession(ctx, b.ID, "k1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another trigger's key: %v", err)
	}
	for _, call := range []func() error{
		func() error { _, err := st.OpenFirings(ctx, session.NewID(session.PrefixTrigger)); return err },
		func() error { return st.CloseSession(ctx, session.NewID(session.PrefixTrigger), "ses_1") },
		func() error { return st.SetTriggerSession(ctx, session.NewID(session.PrefixTrigger), "k", "ses_1") },
		func() error { return st.CountFiltered(ctx, session.NewID(session.PrefixTrigger)) },
	} {
		if err := call(); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a call on no trigger: %v", err)
		}
	}
}

// triggerRuns: a run is stored and written again whole with a new
// outcome; its cost is written until it ends and kept once it has; an
// owner's runs list from a time, oldest first, those of one time by
// firing id, and no other owner's; a run outlives its trigger; and a
// prune deletes the runs before a time (spec 088).
func triggerRuns(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "watch", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	at := clock.Now()
	first := store.Run{FiringID: session.NewID(session.PrefixFiring), Owner: "alice", TriggerID: tr.ID, At: at, Outcome: store.OutcomeSkippedBudget, Ended: true}
	if err := st.PutRun(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRun(ctx, store.Run{FiringID: "frg_no", Owner: "alice", TriggerID: tr.ID, At: at, Outcome: store.OutcomeStarted}); !errors.Is(err, session.ErrInvalid) {
		t.Fatalf("a run of no firing id: %v", err)
	}
	// Taken again, the one-shot's firing continued its session.
	first.Outcome, first.SessionID, first.Ended, first.Wake, first.SessionTriggerID = store.OutcomeContinued, "ses_1", false, true, "trg_started"
	if err := st.PutRun(ctx, first); err != nil {
		t.Fatal(err)
	}
	later := store.Run{FiringID: session.NewID(session.PrefixFiring), Owner: "alice", TriggerID: tr.ID, At: at.Add(time.Hour), Outcome: store.OutcomeRefused, Reason: "share_spent", Ended: true}
	same := store.Run{FiringID: session.NewID(session.PrefixFiring), Owner: "alice", TriggerID: tr.ID, At: at, Outcome: store.OutcomeStarted, SessionID: "ses_2"}
	bobs := store.Run{FiringID: session.NewID(session.PrefixFiring), Owner: "bob", TriggerID: tr.ID, At: at, Outcome: store.OutcomeStarted}
	for _, r := range []store.Run{later, same, bobs} {
		if err := st.PutRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetRunCosts(ctx, []store.RunCost{{FiringID: first.FiringID, CostUSDMicro: 30}, {FiringID: same.FiringID, CostUSDMicro: 70, Ended: true},
		{FiringID: session.NewID(session.PrefixFiring), CostUSDMicro: 5}}); err != nil {
		t.Fatal(err)
	}
	// An ended run's cost is final; one still running takes the next.
	if err := st.SetRunCosts(ctx, []store.RunCost{{FiringID: first.FiringID, CostUSDMicro: 45, Ended: true}, {FiringID: same.FiringID, CostUSDMicro: 99}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunCosts(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.Runs(ctx, "alice", at)
	if err != nil {
		t.Fatal(err)
	}
	first.CostUSDMicro, first.Ended = 45, true
	same.CostUSDMicro, same.Ended = 70, true
	want := []store.Run{first, same}
	if same.FiringID < first.FiringID {
		want = []store.Run{same, first}
	}
	want = append(want, later)
	if len(got) != len(want) {
		t.Fatalf("alice's runs = %+v, want %+v", got, want)
	}
	for i := range want {
		if g := got[i]; g != want[i] {
			t.Fatalf("run %d = %+v, want %+v", i, g, want[i])
		}
	}
	if got, err := st.Runs(ctx, "alice", at.Add(time.Minute)); err != nil || len(got) != 1 || got[0].FiringID != later.FiringID {
		t.Fatalf("alice's runs from a minute on = %+v, %v", got, err)
	}
	if err := st.DeleteTrigger(ctx, tr.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Runs(ctx, "alice", at); err != nil || len(got) != 3 {
		t.Fatalf("the runs of a deleted trigger = %+v, %v", got, err)
	}
	if err := st.PruneRuns(ctx, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Runs(ctx, "alice", time.Time{}); err != nil || len(got) != 1 || got[0].FiringID != later.FiringID {
		t.Fatalf("alice's runs after the prune = %+v, %v", got, err)
	}
	if got, err := st.Runs(ctx, "bob", time.Time{}); err != nil || len(got) != 0 {
		t.Fatalf("bob's runs after the prune = %+v, %v", got, err)
	}
}

// triggerScopedRuns: the runs of one firing of a trigger whose reach
// splits by scope are kept apart by their scopes, beside the firing's run
// of no scope; a cost is written to the run of its session, or to every
// run of its firing when it names none; the runs list by time, firing and
// scope; a prune deletes them all; and a scope outside its pattern is
// refused (spec 095).
func triggerScopedRuns(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	at := clock.Now()
	firing := session.NewID(session.PrefixFiring)
	you := store.Run{FiringID: firing, Scope: "you", Owner: "alice", TriggerID: "trg_1", SessionID: "ses_you", At: at, Outcome: store.OutcomeStarted}
	project := store.Run{FiringID: firing, Scope: "projects/prj_01JA4R", Owner: "alice", TriggerID: "trg_1", SessionID: "ses_project", At: at,
		Outcome: store.OutcomeStarted}
	refused := store.Run{FiringID: firing, Scope: "projects/prj_02", Owner: "alice", TriggerID: "trg_1", At: at, Outcome: store.OutcomeRefused,
		Reason: "share_spent", Ended: true}
	nothing := store.Run{FiringID: session.NewID(session.PrefixFiring), Owner: "alice", TriggerID: "trg_1", At: at.Add(time.Hour),
		Outcome: store.OutcomeSkippedNothingNew, Ended: true}
	for _, r := range []store.Run{project, you, refused, nothing} {
		if err := st.PutRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"a b", "/you", strings.Repeat("s", 129), "you\n"} {
		bad := you
		bad.Scope = scope
		if err := st.PutRun(ctx, bad); !errors.Is(err, session.ErrInvalid) {
			t.Fatalf("a run of scope %q: %v", scope, err)
		}
	}
	// Written again whole, a scope's run replaces its own row alone.
	project.Reason = "kept"
	if err := st.PutRun(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunCosts(ctx, []store.RunCost{{FiringID: firing, SessionID: "ses_you", CostUSDMicro: 30, Ended: true},
		{FiringID: firing, SessionID: "ses_project", CostUSDMicro: 70}, {FiringID: firing, SessionID: "ses_none", CostUSDMicro: 5}}); err != nil {
		t.Fatal(err)
	}
	// A cost of no session is written to each run of its firing that has
	// not ended.
	if err := st.SetRunCosts(ctx, []store.RunCost{{FiringID: firing, CostUSDMicro: 90, Ended: true}}); err != nil {
		t.Fatal(err)
	}
	you.CostUSDMicro, you.Ended = 30, true
	project.CostUSDMicro, project.Ended = 90, true
	got, err := st.Runs(ctx, "alice", at)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Run{project, refused, you, nothing}
	if len(got) != len(want) {
		t.Fatalf("alice's runs = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("run %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if err := st.PruneRuns(ctx, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Runs(ctx, "alice", time.Time{}); err != nil || len(got) != 1 || got[0] != nothing {
		t.Fatalf("alice's runs after the prune = %+v, %v", got, err)
	}
	// A scope's session is named by its key alone, no firing's row naming
	// it: closing it clears the key.
	tr := NewTrigger("alice", "tidy", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTriggerSession(ctx, tr.ID, "projects/p1", "ses_scope"); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseSession(ctx, tr.ID, "ses_scope"); err != nil {
		t.Fatalf("close a session no firing names: %v", err)
	}
	if _, err := st.TriggerSession(ctx, tr.ID, "projects/p1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the key of a closed scope's session: %v", err)
	}
}

// triggerRefusedRetake: a refused firing is taken again by a claim that
// asks, as a waiting one-shot's claim does, under its first id with its
// count taken back, and not by one that does not (spec 087); and the
// claim's asks are not kept with the firing.
func triggerRefusedRetake(t *testing.T, f Factory) {
	clock := NewClock()
	st := f(t, clock.Now)
	ctx := t.Context()
	tr := NewTrigger("alice", "once", clock.Now())
	if err := st.PutTrigger(ctx, tr); err != nil {
		t.Fatal(err)
	}
	fr := NewFiring(tr.ID, "schedule:once", store.OriginSchedule, clock.Now())
	if _, _, err := st.ClaimFiring(ctx, fr); err != nil {
		t.Fatal(err)
	}
	fr.Outcome, fr.Reason = store.OutcomeRefused, "share_spent"
	if err := st.RecordFiring(ctx, fr, ""); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := st.ClaimFiring(ctx, NewFiring(tr.ID, "schedule:once", store.OriginSchedule, clock.Now())); err != nil || fresh {
		t.Fatalf("a refused firing taken by a claim that does not ask: %v, %v", fresh, err)
	}
	ask := NewFiring(tr.ID, "schedule:once", store.OriginSchedule, clock.Now())
	ask.RetakeRefused = true
	again, fresh, err := st.ClaimFiring(ctx, ask)
	if err != nil || !fresh || again.ID != fr.ID || again.Outcome != "" {
		t.Fatalf("a refused firing a claim asks for: %+v, %v, %v", again, fresh, err)
	}
	if got, err := st.Trigger(ctx, tr.ID); err != nil || got.Counts.Refused != 0 {
		t.Fatalf("the refusal's count was not taken back: %+v, %v", got.Counts, err)
	}
	if fs, _, err := st.Firings(ctx, tr.ID, 0, ""); err != nil || len(fs) != 1 || fs[0].RetakeRefused || fs[0].Until != nil {
		t.Fatalf("the firing kept: %+v, %v", fs, err)
	}
}
