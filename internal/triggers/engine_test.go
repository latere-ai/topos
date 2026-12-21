// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package triggers

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/internal/store"
	"latere.ai/x/topos/internal/store/storetest"
	"latere.ai/x/topos/manifest/trigger"
	v1 "latere.ai/x/topos/manifest/v1"
	"latere.ai/x/topos/session"
)

// errBusy is a transient error of the fake actor, as an unavailable
// authorizer is.
var errBusy = errors.New("the authorizer did not answer")

// fakeActor starts and continues sessions in a session store, as the
// server's actor does without the authorizer, and fails as told.
type fakeActor struct {
	mu        sync.Mutex
	sessions  session.Store
	now       func() time.Time
	startErr  error
	sendErr   error
	starts    int
	sends     int
	startWait chan struct{}
	spent     []store.Firing
	// spends are the spends the firings' messages carried, in order.
	spends []*session.MessageSpend
	// reaches are the reaches the starts carried, in order, and refuse
	// fails the start of each scope it names with its error (spec 095).
	reaches []*StartReach
	refuse  map[string]error
	// due answers Runs and runsErr fails it; asks are what it was asked.
	due     []DueRun
	runsErr error
	asks    []RunsAsk
}

func (a *fakeActor) Start(ctx context.Context, st Start) (session.Session, error) {
	a.mu.Lock()
	err, wait := a.startErr, a.startWait
	if st.Reach != nil && a.refuse[st.Reach.Scope] != nil {
		err = a.refuse[st.Reach.Scope]
	}
	a.starts++
	a.spends = append(a.spends, st.Spend)
	a.reaches = append(a.reaches, st.Reach)
	a.mu.Unlock()
	if wait != nil {
		<-wait
	}
	if err != nil {
		return session.Session{}, err
	}
	s := session.New(session.AgentRef{ID: "agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C", Version: 1}, session.Sender{Subject: st.Trigger.Owner, Kind: session.SenderPerson}, session.RunnerHosted, session.Machine{Kind: session.MachineHost}, a.now())
	s.TriggerID, s.Title = st.Trigger.ID, st.Title
	if err := a.sessions.Create(ctx, s, nil); err != nil {
		return session.Session{}, err
	}
	return s, a.say(ctx, s.ID, st.Trigger, st.FiringID, st.Message)
}

// say appends a firing's message, a wake's carrying its wake as the
// server's does.
func (a *fakeActor) say(ctx context.Context, id string, t store.Trigger, firing, text string) error {
	msg := session.UserMessage{Sender: session.Sender{Subject: session.TriggerSubjectPrefix + t.ID, Kind: session.SenderTrigger},
		Content: []lux.Block{{Type: ir.BlockText, Text: text}}, FiringID: firing}
	doc, err := store.DecodeTrigger(t.Doc)
	if err != nil {
		return err
	}
	if o := doc.Status.Origin; o != nil && o.Kind == v1.OriginWake {
		msg.Wake = &session.MessageWake{TriggerID: t.ID, SetAt: t.CreatedAt, DueAt: a.now(), Count: 1}
	}
	ev, err := session.NewEvent(session.TypeUserMessage, msg, a.now())
	if err != nil {
		return err
	}
	s, err := a.sessions.Get(ctx, id)
	if err != nil {
		return err
	}
	if s.Status == session.StatusEnded {
		return ErrEnded
	}
	batch := []session.Event{ev}
	session.Stamp(id, s.LastSeq, batch)
	_, err = a.sessions.Append(ctx, id, s.LastSeq, batch)
	return err
}

func (a *fakeActor) Send(ctx context.Context, sd Send) error {
	a.mu.Lock()
	err := a.sendErr
	a.sends++
	a.spends = append(a.spends, sd.Spend)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	return a.say(ctx, sd.SessionID, sd.Trigger, sd.FiringID, sd.Message)
}

func (a *fakeActor) Runs(_ context.Context, ask RunsAsk) ([]DueRun, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asks = append(a.asks, ask)
	return a.due, a.runsErr
}

func (a *fakeActor) Spent(_ context.Context, t store.Trigger, _ v1.TriggerSpec, f store.Firing) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.spent = append(a.spent, f)
	return nil
}

func (a *fakeActor) Refusal(err error) (string, *time.Time, bool) {
	if errors.Is(err, errBusy) {
		return "authorizer_unavailable", nil, true
	}
	if r, ok := errors.AsType[*resetting](err); ok {
		return "share_spent", &r.at, false
	}
	return "forbidden", nil, false
}

// resetting is a refusal for a limit that resets at at, as a deny whose
// limits name resets_at is.
type resetting struct{ at time.Time }

func (r *resetting) Error() string { return "refused until " + r.at.Format(time.RFC3339) }

type rig struct {
	t        *testing.T
	clock    *storetest.Clock
	objects  *store.Memory
	sessions session.Store
	actor    *fakeActor
	engine   *Engine
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clock := storetest.NewClock()
	r := &rig{t: t, clock: clock, objects: store.NewMemory(clock.Now), sessions: session.NewMemoryStore()}
	r.actor = &fakeActor{sessions: r.sessions, now: clock.Now}
	r.engine = r.newEngine()
	return r
}

func (r *rig) newEngine() *Engine {
	r.t.Helper()
	e, err := New(Options{Store: r.objects, Sessions: r.sessions, Actor: r.actor, Now: r.clock.Now})
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

// put stores a trigger of the spec, as JSON, with its next fire time.
func (r *rig) put(name, spec string) store.Trigger {
	r.t.Helper()
	id := session.NewID(session.PrefixTrigger)
	doc := fmt.Sprintf(`{"apiVersion":"topos.latere.ai/v1","kind":"Trigger","metadata":{"name":%q},"spec":%s,"status":{"id":%q,"version":1,"digest":"sha256:1"}}`, name, spec, id)
	t := store.Trigger{ID: id, Name: name, Owner: "alice", AgentID: "agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C", Version: 1, Digest: "sha256:1", Doc: []byte(doc), CreatedAt: r.clock.Now()}
	sp, err := Spec(t)
	if err != nil {
		r.t.Fatal(err)
	}
	if t.NextFireAt, err = NextFire(sp, r.clock.Now()); err != nil {
		r.t.Fatal(err)
	}
	if err := r.objects.PutTrigger(r.t.Context(), t); err != nil {
		r.t.Fatal(err)
	}
	return t
}

func (r *rig) env(id, resource string) *trigger.Envelope {
	return &trigger.Envelope{ID: id, Product: "github", Verb: "issue.opened", Resource: resource, Time: r.clock.Now(), Payload: jsontext.Value(`{"n":1}`)}
}

func (r *rig) fire(t store.Trigger, env *trigger.Envelope, outcome string) store.Firing {
	r.t.Helper()
	f, err := r.engine.Fire(r.t.Context(), t, env, nil)
	if err != nil || f.Outcome != outcome {
		r.t.Fatalf("fire: %+v, %v; want %s", f, err, outcome)
	}
	return f
}

const eventContinue = `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","on":{"product":"github","verbs":["*"]},"session":{"message":"{{event.resource}} {{event.payload.n}}","policy":"continue","endOnIdle":false},"skipIfActive":true,"maxAge":"1h","suspend":false}`

func TestNewRefusesAnIncompleteEngine(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("an engine with nothing")
	}
}

// TestTwoEnginesStartOneSessionPerKey: two engines over one store,
// firing events of one key at once, start one session and send it the
// rest, since a trigger's firings act one at a time under its lease.
func TestTwoEnginesStartOneSessionPerKey(t *testing.T) {
	r := newRig(t)
	tr := r.put("triage", eventContinue)
	engines := []*Engine{r.engine, r.newEngine()}
	var wg sync.WaitGroup
	outcomes := make(chan string, 16)
	for i := range 16 {
		wg.Go(func() {
			f, err := engines[i%2].Fire(t.Context(), tr, r.env(fmt.Sprint(i), "o/r#1"), nil)
			if err != nil {
				t.Error(err)
			}
			outcomes <- f.Outcome
		})
	}
	wg.Wait()
	close(outcomes)
	n := map[string]int{}
	for o := range outcomes {
		n[o]++
	}
	if n[store.OutcomeStarted] != 1 || n[store.OutcomeContinued] != 15 {
		t.Fatalf("outcomes %v", n)
	}
	all, _, err := r.sessions.List(t.Context(), session.ListOptions{})
	if err != nil || len(all) != 1 {
		t.Fatalf("%d sessions, %v", len(all), err)
	}
}

// TestAStartThatFailsRunsAgain: a transient error of the actor fails the
// firing, which runs again when it is fired again; a refusal is recorded
// with its reason, and a send the actor refuses is refused.
func TestAStartThatFailsRunsAgain(t *testing.T) {
	r := newRig(t)
	tr := r.put("triage", eventContinue)
	r.actor.startErr = errBusy
	failed := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeFailed)
	if failed.Reason != "authorizer_unavailable" {
		t.Fatalf("the failed firing: %+v", failed)
	}
	r.actor.startErr = errors.New("denied")
	refused := r.fire(tr, r.env("2", "o/r#2"), store.OutcomeRefused)
	if refused.Reason != "forbidden" {
		t.Fatalf("the refused firing: %+v", refused)
	}
	r.actor.startErr = nil
	if again := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted); again.ID != failed.ID {
		t.Fatalf("the rerun is %s, not %s", again.ID, failed.ID)
	}
	r.actor.sendErr = errors.New("denied")
	r.fire(tr, r.env("3", "o/r#1"), store.OutcomeRefused)
}

// TestASessionThatEndsUnderASendStartsTheNext: a send to a session that
// ended between the look and the send starts the key's next session.
func TestASessionThatEndsUnderASendStartsTheNext(t *testing.T) {
	r := newRig(t)
	tr := r.put("triage", eventContinue)
	first := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted)
	r.actor.sendErr = ErrEnded
	next := r.fire(tr, r.env("2", "o/r#1"), store.OutcomeStarted)
	if next.SessionID == first.SessionID {
		t.Fatal("the ended session took the message")
	}
	// A deleted session is a key with no open session too.
	r.actor.sendErr = nil
	if err := r.sessions.Delete(t.Context(), next.SessionID); err != nil {
		t.Fatal(err)
	}
	third := r.fire(tr, r.env("3", "o/r#1"), store.OutcomeStarted)
	if third.SessionID == next.SessionID {
		t.Fatal("a deleted session took the message")
	}
	if open, err := r.objects.OpenFirings(t.Context(), tr.ID); err != nil || len(open) != 1 || open[0].SessionID != third.SessionID {
		t.Fatalf("open firings %+v, %v", open, err)
	}
}

// TestAnActiveSessionIsReadFromItsLog: a session idle with a message
// after its last status is active however long its log, and one whose
// last status follows its input is not.
func TestAnActiveSessionIsReadFromItsLog(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	s := session.New(session.AgentRef{ID: "agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C", Version: 1}, session.Sender{Subject: "alice", Kind: session.SenderPerson}, session.RunnerHosted, session.Machine{Kind: session.MachineHost}, r.clock.Now())
	if err := r.sessions.Create(ctx, s, nil); err != nil {
		t.Fatal(err)
	}
	add := func(evs ...session.Event) {
		t.Helper()
		got, err := r.sessions.Get(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		session.Stamp(s.ID, got.LastSeq, evs)
		if _, err := r.sessions.Append(ctx, s.ID, got.LastSeq, evs); err != nil {
			t.Fatal(err)
		}
	}
	ev := func(typ session.Type, p any) session.Event {
		e, err := session.NewEvent(typ, p, r.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	check := func(want bool) {
		t.Helper()
		got, err := r.sessions.Get(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if busy, err := active(ctx, r.sessions, got); err != nil || busy != want {
			t.Fatalf("active %v, %v; want %v", busy, err, want)
		}
	}
	check(false)
	add(ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusRunning}))
	check(true)
	var long []session.Event
	for range 100 {
		long = append(long, ev(session.TypeAgentMessage, map[string]any{"message": map[string]any{"role": "assistant"}}))
	}
	add(long...)
	add(ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusIdle, StopReason: session.StopEndTurn}))
	check(false)
	add(ev(session.TypeUserMessage, session.UserMessage{Sender: session.Sender{Subject: "alice", Kind: session.SenderPerson}, Content: []lux.Block{{Type: ir.BlockText, Text: "more"}}}))
	add(long...)
	check(true)
	add(ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusIdle, StopReason: session.StopToolResult}))
	check(true)
	// A session waiting for the person's computer is active, so a firing
	// that skips while one is does not start another on it (spec 080).
	add(ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusRunning}),
		ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusIdle, StopReason: session.StopMachineWaiting, Detail: session.MachineOffline}))
	check(true)
	add(ev(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusEnded, StopReason: session.StopCompleted}))
	check(false)
}

// TestAStoredTriggerThatNoLongerReadsIsAnError: a trigger whose stored
// document, schedule, zone or template no longer reads fails its
// firing as an error and fires nothing.
func TestAStoredTriggerThatNoLongerReadsIsAnError(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	bad := store.Trigger{ID: session.NewID(session.PrefixTrigger), Name: "bad", Owner: "alice", Version: 1, Digest: "d", Doc: []byte("{")}
	if _, err := r.engine.Fire(ctx, bad, nil, nil); err == nil {
		t.Fatal("a trigger whose document does not read fired")
	}
	tpl := r.put("tpl", strings.Replace(eventContinue, "{{event.resource}}", "{{nope", 1))
	if _, err := r.engine.Fire(ctx, tpl, r.env("1", "o/r#1"), nil); err == nil {
		t.Fatal("a template that does not parse rendered")
	}
	if _, err := r.engine.Fire(ctx, tpl, nil, nil); err == nil {
		t.Fatal("an event trigger fired with no event")
	}
	sched := r.put("sched", `{"agent":"a","schedule":"@hourly","timeZone":"UTC","session":{"message":"x","endOnIdle":true},"skipIfActive":true,"maxAge":"1h","suspend":false}`)
	if _, err := r.engine.Fire(ctx, sched, r.env("1", "o/r#1"), nil); err == nil {
		t.Fatal("a schedule trigger took an event")
	}
	// A zone the build no longer knows leaves the schedule due.
	sched.Doc = []byte(strings.Replace(string(sched.Doc), `"timeZone":"UTC"`, `"timeZone":"Mars/Olympus"`, 1))
	if err := r.objects.PutTrigger(ctx, sched); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Hour)
	if err := r.engine.Tick(ctx); err == nil || !strings.Contains(err.Error(), "Mars/Olympus") {
		t.Fatalf("a tick of an unknown zone: %v", err)
	}
	if _, err := NextFire(v1.TriggerSpec{Schedule: "nope"}, r.clock.Now()); err == nil {
		t.Fatal("a schedule that does not parse")
	}
	if next, err := NextFire(v1.TriggerSpec{Schedule: "0 0 30 2 *", TimeZone: "UTC"}, r.clock.Now()); err != nil || next != nil {
		t.Fatalf("a schedule that never fires: %v, %v", next, err)
	}
	late := r.put("late", strings.Replace(eventContinue, `"maxAge":"1h"`, `"maxAge":"x"`, 1))
	if _, err := r.engine.Fire(ctx, late, r.env("1", "o/r#1"), nil); err == nil {
		t.Fatal("a maxAge that does not parse")
	}
}

// TestALeaseWaitEndsWithItsContext: a firing that waits on a lease
// another replica holds gives up when its context ends.
func TestALeaseWaitEndsWithItsContext(t *testing.T) {
	r := newRig(t)
	tr := r.put("triage", eventContinue)
	if ok, err := r.objects.LeaseTrigger(t.Context(), tr.ID, "another", r.clock.Now().Add(time.Hour)); err != nil || !ok {
		t.Fatalf("lease: %v, %v", ok, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := r.engine.locked(ctx, tr.ID, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the wait: %v", err)
	}
	if err := r.engine.locked(t.Context(), session.NewID(session.PrefixTrigger), func() error { return nil }); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the lease of no trigger: %v", err)
	}
}

// TestTheSweepSendsHeldFiringsInOrder: held firings of three keys, whose
// sessions wait on a budget, a confirmation and a question, are sent by
// one pass once each key's session runs on, each key in the order its
// firings arrived.
func TestTheSweepSendsHeldFiringsInOrder(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	tr := r.put("triage", eventContinue)
	wait := func(id string, reason session.StopReason) {
		t.Helper()
		s, err := r.sessions.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusIdle, StopReason: reason}, r.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		batch := []session.Event{ev}
		session.Stamp(id, s.LastSeq, batch)
		if _, err := r.sessions.Append(ctx, id, s.LastSeq, batch); err != nil {
			t.Fatal(err)
		}
	}
	a := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted)
	b := r.fire(tr, r.env("2", "o/r#2"), store.OutcomeStarted)
	c := r.fire(tr, r.env("3", "o/r#3"), store.OutcomeStarted)
	wait(a.SessionID, session.StopBudget)
	wait(b.SessionID, session.StopToolConfirmation)
	wait(c.SessionID, session.StopQuestion)
	var held []string
	for i, res := range []string{"o/r#1", "o/r#2", "o/r#1", "o/r#3"} {
		held = append(held, r.fire(tr, r.env(fmt.Sprint(10+i), res), store.OutcomeHeld).ID)
	}
	wait(a.SessionID, session.StopEndTurn)
	wait(b.SessionID, session.StopEndTurn)
	wait(c.SessionID, session.StopEndTurn)
	if err := r.engine.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	list, _, err := r.objects.Firings(ctx, tr.ID, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range list {
		if f.Outcome == store.OutcomeHeld {
			t.Fatalf("still held: %+v", f)
		}
	}
	evs, err := r.sessions.Events(ctx, a.SessionID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, e := range evs {
		var m session.UserMessage
		if e.Type == session.TypeUserMessage && e.Decode(&m) == nil {
			order = append(order, m.FiringID)
		}
	}
	if len(order) != 3 || order[1] != held[0] || order[2] != held[2] {
		t.Fatalf("the first key's messages %v, want the held %s then %s", order, held[0], held[2])
	}
}

const eventNew = `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","on":{"product":"github","verbs":["issue.*"],"resources":["o/*"]},` +
	`"session":{"message":"{{event.resource}}","title":"{{event.verb}} {{trigger.name}}","resources":[{"type":"repository","url":"https://git.example/{{event.resource}}.git","ref":"{{event.payload.n}}"}],"endOnIdle":true},` +
	`"skipIfActive":true,"maxActive":2,"maxAge":"1h","suspend":false}`

// TestTheNewPolicyInTheEngine: a new firing starts a session titled and
// placed in the repository its templates render, skips a key whose
// session is active, stops at maxActive, and filters an event outside
// on; a suspended trigger fires nothing.
func TestTheNewPolicyInTheEngine(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	tr := r.put("triage", eventNew)
	var started []Start
	starts := &recordingActor{fakeActor: r.actor, started: &started}
	r.engine.o.Actor = starts
	first := r.fire(tr, r.env("1", "o/a"), store.OutcomeStarted)
	if len(started) != 1 || started[0].Title != "issue.opened triage" || len(started[0].Resources) != 1 ||
		started[0].Resources[0].URL != "https://git.example/o/a.git" || started[0].Resources[0].Ref != "1" || started[0].FiringID != first.ID {
		t.Fatalf("the start: %+v", started)
	}
	r.fire(tr, r.env("2", "o/a"), store.OutcomeSkippedActive)
	r.fire(tr, r.env("3", "o/b"), store.OutcomeStarted)
	r.fire(tr, r.env("4", "o/c"), store.OutcomeSkippedBusy)
	other := r.env("5", "x/y")
	if f := r.fire(tr, other, store.OutcomeFiltered); f.ID != "" || len(f.Envelope) == 0 {
		t.Fatalf("a filtered event: %+v", f)
	}
	got, err := r.objects.Trigger(ctx, tr.ID)
	if err != nil || got.Counts.Filtered != 1 || got.Counts.Started != 2 || got.Counts.SkippedActive != 1 || got.Counts.SkippedBusy != 1 {
		t.Fatalf("counts %+v, %v", got.Counts, err)
	}
	paused := r.put("paused", strings.Replace(eventNew, `"suspend":false`, `"suspend":true`, 1))
	if _, err := r.engine.Fire(ctx, paused, r.env("1", "o/a"), nil); !errors.Is(err, ErrSuspended) {
		t.Fatalf("a suspended trigger: %v", err)
	}
	store := r.put("store", strings.Replace(eventNew, `{"type":"repository","url":"https://git.example/{{event.resource}}.git","ref":"{{event.payload.n}}"}`, `{"type":"memoryStore","memoryStore":"mem_01J9Z3Q4W8KX6T0M2V5N7R1B3C","access":"readOnly"}`, 1))
	if _, err := r.engine.Fire(ctx, store, r.env("1", "o/a"), nil); err == nil {
		t.Fatal("a memory store rendered")
	}
}

// recordingActor keeps every start it is asked for.
type recordingActor struct {
	*fakeActor
	started *[]Start
}

func (a *recordingActor) Start(ctx context.Context, st Start) (session.Session, error) {
	*a.started = append(*a.started, st)
	return a.fakeActor.Start(ctx, st)
}

// TestTheMinuteLoopInTheEngine: a due schedule fires each scheduled time
// once, the late ones skipped, and moves its next fire time; a pass of
// another engine in the same minute fires nothing more, and a schedule
// with nothing left to fire keeps none.
func TestTheMinuteLoopInTheEngine(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	tr := r.put("hourly", `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","schedule":"@hourly","timeZone":"UTC","session":{"message":"{{firing.time}}","endOnIdle":true},"skipIfActive":false,"maxAge":"1h","suspend":false}`)
	r.clock.Advance(2*time.Hour + time.Minute)
	for _, e := range []*Engine{r.engine, r.newEngine()} {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	list, _, err := r.objects.Firings(ctx, tr.ID, 0, "")
	if err != nil || len(list) != 2 || list[0].Outcome != store.OutcomeStarted || list[1].Outcome != store.OutcomeSkippedLate || list[1].Dedupe != ScheduleDedupe(time.Date(2026, 9, 27, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("firings %+v, %v", list, err)
	}
	got, err := r.objects.Trigger(ctx, tr.ID)
	if err != nil || got.NextFireAt == nil || !got.NextFireAt.Equal(time.Date(2026, 9, 27, 15, 0, 0, 0, time.UTC)) {
		t.Fatalf("next fire %+v, %v", got.NextFireAt, err)
	}
	// A trigger suspended since the store listed it fires nothing.
	got.Suspended = true
	if err := r.objects.PutTrigger(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := r.engine.schedule(ctx, tr.ID, r.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if list, _, err := r.objects.Firings(ctx, tr.ID, 0, ""); err != nil || len(list) != 2 {
		t.Fatalf("a suspended schedule fired: %d, %v", len(list), err)
	}
	if err := r.engine.schedule(ctx, session.NewID(session.PrefixTrigger), r.clock.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the schedule of no trigger: %v", err)
	}
}

var errDisk = errors.New("the disk is gone")

// faultyTriggers fails the one method fail names.
type faultyTriggers struct {
	*store.Memory
	fail string
}

func (f *faultyTriggers) err(name string) error {
	if f.fail == name {
		return errDisk
	}
	return nil
}

func (f *faultyTriggers) Trigger(ctx context.Context, id string) (store.Trigger, error) {
	if err := f.err("Trigger"); err != nil {
		return store.Trigger{}, err
	}
	return f.Memory.Trigger(ctx, id)
}

func (f *faultyTriggers) DueTriggers(ctx context.Context, at time.Time) ([]store.Trigger, error) {
	if err := f.err("DueTriggers"); err != nil {
		return nil, err
	}
	return f.Memory.DueTriggers(ctx, at)
}

func (f *faultyTriggers) SetNextFire(ctx context.Context, id string, version int, at *time.Time) error {
	if err := f.err("SetNextFire"); err != nil {
		return err
	}
	return f.Memory.SetNextFire(ctx, id, version, at)
}

func (f *faultyTriggers) LeaseTrigger(ctx context.Context, id, holder string, until time.Time) (bool, error) {
	if err := f.err("LeaseTrigger"); err != nil {
		return false, err
	}
	return f.Memory.LeaseTrigger(ctx, id, holder, until)
}

func (f *faultyTriggers) ReleaseTrigger(ctx context.Context, id, holder string) error {
	if err := f.err("ReleaseTrigger"); err != nil {
		return err
	}
	return f.Memory.ReleaseTrigger(ctx, id, holder)
}

func (f *faultyTriggers) ClaimFiring(ctx context.Context, fr store.Firing) (store.Firing, bool, error) {
	if err := f.err("ClaimFiring"); err != nil {
		return store.Firing{}, false, err
	}
	return f.Memory.ClaimFiring(ctx, fr)
}

func (f *faultyTriggers) RecordFiring(ctx context.Context, fr store.Firing, from string) error {
	if err := f.err("RecordFiring"); err != nil {
		return err
	}
	return f.Memory.RecordFiring(ctx, fr, from)
}

func (f *faultyTriggers) SpendFiring(ctx context.Context, fr store.Firing, from string) error {
	if err := f.err("RecordFiring"); err != nil {
		return err
	}
	return f.Memory.SpendFiring(ctx, fr, from)
}

func (f *faultyTriggers) CountFiltered(ctx context.Context, id string) error {
	if err := f.err("CountFiltered"); err != nil {
		return err
	}
	return f.Memory.CountFiltered(ctx, id)
}

func (f *faultyTriggers) HeldFirings(ctx context.Context) ([]store.Firing, error) {
	if err := f.err("HeldFirings"); err != nil {
		return nil, err
	}
	return f.Memory.HeldFirings(ctx)
}

func (f *faultyTriggers) OpenFirings(ctx context.Context, id string) ([]store.Firing, error) {
	if err := f.err("OpenFirings"); err != nil {
		return nil, err
	}
	return f.Memory.OpenFirings(ctx, id)
}

func (f *faultyTriggers) CloseSession(ctx context.Context, id, sessionID string) error {
	if err := f.err("CloseSession"); err != nil {
		return err
	}
	return f.Memory.CloseSession(ctx, id, sessionID)
}

func (f *faultyTriggers) TriggerSession(ctx context.Context, id, key string) (string, error) {
	if err := f.err("TriggerSession"); err != nil {
		return "", err
	}
	return f.Memory.TriggerSession(ctx, id, key)
}

func (f *faultyTriggers) SetTriggerSession(ctx context.Context, id, key, sessionID string) error {
	if err := f.err("SetTriggerSession"); err != nil {
		return err
	}
	return f.Memory.SetTriggerSession(ctx, id, key, sessionID)
}

// faultySessions fails the one method fail names, once armed.
type faultySessions struct {
	session.Store
	fail  string
	armed bool
}

func (f *faultySessions) Get(ctx context.Context, id string) (session.Session, error) {
	if f.armed && f.fail == "Get" {
		return session.Session{}, errDisk
	}
	return f.Store.Get(ctx, id)
}

func (f *faultySessions) Events(ctx context.Context, id string, from uint64, limit int) ([]session.Event, error) {
	if f.armed && f.fail == "Events" {
		return nil, errDisk
	}
	return f.Store.Events(ctx, id, from, limit)
}

// TestAStoreThatFailsFailsTheFiring: every store call a firing, a pass
// of the minute loop or the sweep makes returns its error, and the
// engine returns it rather than going on.
func TestAStoreThatFailsFailsTheFiring(t *testing.T) {
	for _, name := range []string{"Trigger", "DueTriggers", "SetNextFire", "LeaseTrigger", "ClaimFiring", "RecordFiring", "CountFiltered",
		"HeldFirings", "OpenFirings", "CloseSession", "TriggerSession", "SetTriggerSession", "Get", "Events", "ReleaseTrigger"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ctx := t.Context()
			objects := &faultyTriggers{Memory: r.objects}
			sessions := &faultySessions{Store: r.sessions, fail: name}
			e, err := New(Options{Store: objects, Sessions: sessions, Actor: r.actor, Now: r.clock.Now})
			if err != nil {
				t.Fatal(err)
			}
			cont := r.put("continue", eventContinue)
			fresh := r.put("fresh", eventNew)
			sched := r.put("hourly", `{"agent":"a","schedule":"@hourly","timeZone":"UTC","session":{"message":"x","endOnIdle":true},"skipIfActive":false,"maxAge":"1h","suspend":false}`)
			// A session of each trigger to find, one waiting for a person
			// with a firing held behind it, and one gone.
			first, err := e.Fire(ctx, cont, r.env("1", "o/r#1"), nil)
			if err != nil {
				t.Fatal(err)
			}
			waitOn := func(id string) {
				s, err := r.sessions.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				ev, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusIdle, StopReason: session.StopBudget}, r.clock.Now())
				if err != nil {
					t.Fatal(err)
				}
				batch := []session.Event{ev}
				session.Stamp(id, s.LastSeq, batch)
				if _, err := r.sessions.Append(ctx, id, s.LastSeq, batch); err != nil {
					t.Fatal(err)
				}
			}
			waitOn(first.SessionID)
			if _, err := e.Fire(ctx, cont, r.env("2", "o/r#1"), nil); err != nil {
				t.Fatal(err)
			}
			gone, err := e.Fire(ctx, fresh, r.env("1", "o/a"), nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.sessions.Delete(ctx, gone.SessionID); err != nil {
				t.Fatal(err)
			}
			objects.fail, sessions.armed = name, true
			r.clock.Advance(time.Hour)
			var errs []error
			for _, call := range []func() error{
				func() error { _, err := e.Fire(ctx, cont, r.env("3", "o/r#1"), nil); return err },
				func() error { _, err := e.Fire(ctx, fresh, r.env("2", "o/a"), nil); return err },
				func() error { _, err := e.Fire(ctx, fresh, r.env("3", "x/y"), nil); return err },
				func() error { _, err := e.Fire(ctx, sched, nil, nil); return err },
				func() error { return e.Tick(ctx) },
			} {
				errs = append(errs, call())
			}
			if name == "ReleaseTrigger" {
				// A lease that cannot be released is logged, and expires.
				if err := errors.Join(errs...); err != nil {
					t.Fatalf("a failed release failed a firing: %v", err)
				}
				return
			}
			if !errors.Is(errors.Join(errs...), errDisk) {
				t.Fatalf("no call returned the store's error: %v", errs)
			}
		})
	}
}

// told is how many messages the logs of every session hold of each firing.
func (r *rig) told() map[string]int {
	r.t.Helper()
	ss, _, err := r.sessions.List(r.t.Context(), session.ListOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	n := map[string]int{}
	for _, s := range ss {
		evs, err := r.sessions.Events(r.t.Context(), s.ID, 1, 0)
		if err != nil {
			r.t.Fatal(err)
		}
		for _, e := range evs {
			var m session.UserMessage
			if e.Type == session.TypeUserMessage && e.Decode(&m) == nil {
				n[m.FiringID]++
			}
		}
	}
	return n
}

// TestAFiringActsOnceThoughItsRecordFailed: a firing that sent its message
// or started its session, and whose record then failed, is recorded as it
// acted when it is taken again, and sends and starts nothing more: a wake's
// and an event's message, a session started under either policy, late or
// ended by then, a held message, and every scope of a firing that splits.
func TestAFiringActsOnceThoughItsRecordFailed(t *testing.T) {
	schedule := func(policy string) string {
		return `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","schedule":"@daily","session":{"message":"Look.","policy":"` + policy + `"},"skipIfActive":false,"maxAge":"1h","suspend":false}`
	}
	due := func(r *rig, tr store.Trigger) { r.clock.Advance(tr.NextFireAt.Sub(r.clock.Now())) }
	for name, c := range map[string]struct {
		// set stores the trigger and brings it to its firing, and act fires it.
		set func(r *rig) store.Trigger
		act func(r *rig, tr store.Trigger) error
		// between happens before the firing is taken again.
		between func(r *rig)
		want    []string
		told    int
	}{
		"a wake": {
			set: func(r *rig) store.Trigger {
				w := r.putWake(r.open().ID, r.clock.Now().Add(time.Minute), "1h")
				due(r, w)
				return w
			},
			told: 1,
		},
		"a start under new": {
			set:  func(r *rig) store.Trigger { tr := r.put("daily", schedule("new")); due(r, tr); return tr },
			want: []string{store.OutcomeStarted}, told: 1,
		},
		"a start under continue, late and ended by then": {
			set: func(r *rig) store.Trigger { tr := r.put("daily", schedule("continue")); due(r, tr); return tr },
			between: func(r *rig) {
				ss, _, err := r.sessions.List(r.t.Context(), session.ListOptions{})
				if err != nil || len(ss) != 1 {
					r.t.Fatalf("the started session: %d, %v", len(ss), err)
				}
				r.status(ss[0].ID, session.StatusEnded, session.StopCompleted)
				r.clock.Advance(2 * time.Hour)
			},
			want: []string{store.OutcomeStarted}, told: 1,
		},
		"an event's message": {
			set: func(r *rig) store.Trigger {
				tr := r.put("triage", eventContinue)
				r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted)
				return tr
			},
			act: func(r *rig, tr store.Trigger) error {
				_, err := r.engine.Fire(r.t.Context(), tr, r.env("2", "o/r#1"), nil)
				return err
			},
			want: []string{store.OutcomeStarted, store.OutcomeContinued}, told: 2,
		},
		"a held message": {
			set: func(r *rig) store.Trigger {
				tr := r.put("triage", eventContinue)
				a := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted)
				r.status(a.SessionID, session.StatusIdle, session.StopToolConfirmation)
				r.fire(tr, r.env("2", "o/r#1"), store.OutcomeHeld)
				r.status(a.SessionID, session.StatusIdle, session.StopEndTurn)
				return tr
			},
			want: []string{store.OutcomeStarted, store.OutcomeContinued}, told: 2,
		},
		"every scope of a split": {
			set: func(r *rig) store.Trigger {
				tr := r.put("tidy", strings.Replace(splitting(""), `"skipIfActive":true`, `"skipIfActive":false`, 1))
				r.actor.due = []DueRun{{Scope: "you"}, {Scope: "projects/prj_01JA4R"}}
				due(r, tr)
				return tr
			},
			want: []string{store.OutcomeStarted}, told: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			tr := c.set(r)
			faulty := &faultyTriggers{Memory: r.objects, fail: "RecordFiring"}
			r.engine.o.Store = faulty
			act := func() error { return r.engine.Tick(t.Context()) }
			if c.act != nil {
				act = func() error { return c.act(r, tr) }
			}
			if err := act(); !errors.Is(err, errDisk) {
				t.Fatalf("the firing whose record fails: %v", err)
			}
			faulty.fail = ""
			r.clock.Advance(time.Minute)
			if c.between != nil {
				c.between(r)
			}
			calls := r.actor.starts + r.actor.sends
			if err := act(); err != nil {
				t.Fatal(err)
			}
			if n := r.actor.starts + r.actor.sends; n != calls {
				t.Errorf("the firing taken again acted %d more times", n-calls)
			}
			told := r.told()
			if len(told) != c.told {
				t.Errorf("the logs hold messages of %d firings, want %d", len(told), c.told)
			}
			for id, n := range told {
				if want := max(len(r.actor.due), 1); n != want {
					t.Errorf("the logs hold %d messages of firing %s, want %d", n, id, want)
				}
			}
			if c.want == nil {
				if _, ok := r.stored(tr.ID); ok || len(r.actor.spent) != 1 || r.actor.spent[0].Outcome != store.OutcomeContinued {
					t.Errorf("the wake: stored %v, spent %+v", ok, r.actor.spent)
				}
				return
			}
			var got []string
			for _, f := range r.firings(tr.ID) {
				got = append(got, f.Outcome)
				if f.SessionID == "" {
					t.Errorf("the firing %s names no session", f.ID)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("the firings are %v, want %v", got, c.want)
			}
		})
	}
}

// stoppingActor ends the pass it acts in, as a stop signal does.
type stoppingActor struct {
	*fakeActor
	stop context.CancelFunc
}

func (a *stoppingActor) Send(ctx context.Context, sd Send) error {
	a.stop()
	return errors.Join(ctx.Err(), a.fakeActor.Send(ctx, sd))
}

// stoppableTriggers refuses to record on a context that ended, as a
// database does.
type stoppableTriggers struct{ store.Triggers }

func (s stoppableTriggers) SpendFiring(ctx context.Context, f store.Firing, from string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.Triggers.SpendFiring(ctx, f, from)
}

// TestAStopFinishesTheFiringAtHand: a pass that is stopped while a firing
// acts finishes and records that firing, and starts no other.
func TestAStopFinishesTheFiringAtHand(t *testing.T) {
	r := newRig(t)
	for range 2 {
		r.putWake(r.open().ID, r.clock.Now().Add(time.Minute), "1h")
	}
	r.clock.Advance(time.Minute)
	ctx, stop := context.WithCancel(t.Context())
	r.engine.o.Store, r.engine.o.Actor = stoppableTriggers{r.objects}, &stoppingActor{r.actor, stop}
	if err := r.engine.Tick(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a stopped pass: %v", err)
	}
	if len(r.actor.spent) != 1 || r.actor.spent[0].Outcome != store.OutcomeContinued || r.actor.sends != 1 {
		t.Fatalf("the stopped pass sent %d messages and spent %+v, want one", r.actor.sends, r.actor.spent)
	}
	r.engine.o.Actor = r.actor
	r.tick()
	if told := r.told(); len(told) != 2 || r.actor.sends != 2 {
		t.Fatalf("after the next pass: %d sends, %v", r.actor.sends, told)
	}
}

// applyingActor applies a new version of the trigger while its firing
// starts, as its owner may at any moment.
type applyingActor struct {
	*fakeActor
	apply func()
}

func (a *applyingActor) Start(ctx context.Context, st Start) (session.Session, error) {
	a.apply()
	return a.fakeActor.Start(ctx, st)
}

// TestAnApplyDuringAFiringKeepsItsFireTime: a schedule applied while the
// trigger fires fires next at its own next time, not at the next time of
// the schedule that was firing.
func TestAnApplyDuringAFiringKeepsItsFireTime(t *testing.T) {
	r := newRig(t)
	spec := func(cron string) string {
		return `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","schedule":"` + cron + `","session":{"message":"Look.","policy":"new"},"skipIfActive":false,"maxAge":"1h","suspend":false}`
	}
	tr := r.put("daily", spec("0 9 * * *"))
	r.clock.Advance(tr.NextFireAt.Sub(r.clock.Now()))
	want := r.clock.Now().Add(5 * time.Minute)
	r.engine.o.Actor = &applyingActor{r.actor, func() {
		applied := tr
		applied.Version, applied.Digest, applied.NextFireAt = 2, "sha256:2", &want
		applied.Doc = []byte(strings.NewReplacer("0 9 * * *", "*/5 * * * *", `"version":1`, `"version":2`, "sha256:1", "sha256:2").Replace(string(tr.Doc)))
		if err := r.objects.PutTrigger(t.Context(), applied); err != nil {
			t.Fatal(err)
		}
	}}
	r.tick()
	if got, ok := r.stored(tr.ID); !ok || got.Version != 2 || got.NextFireAt == nil || !got.NextFireAt.Equal(want) {
		t.Fatalf("the trigger applied while it fired fires next at %v, want %v", got.NextFireAt, want)
	}
}

// oneShot is a one-shot trigger's spec at at, continuing target when it
// names one, with maxAge.
func oneShot(at time.Time, target, maxAge string) string {
	session := `{"message":"Look again.","policy":"new"}`
	if target != "" {
		session = fmt.Sprintf(`{"message":"Look again.","policy":"continue","target":%q}`, target)
	}
	return fmt.Sprintf(`{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","at":%q,"session":%s,"skipIfActive":false,"maxAge":%q,"suspend":false}`,
		at.UTC().Format(time.RFC3339), session, maxAge)
}

// open is a session of alice's, idle and open, for a target.
func (r *rig) open() session.Session {
	r.t.Helper()
	s := session.New(session.AgentRef{ID: "agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C", Version: 1}, session.Sender{Subject: "alice", Kind: session.SenderPerson}, session.RunnerHosted, session.Machine{Kind: session.MachineHost}, r.clock.Now())
	if err := r.sessions.Create(r.t.Context(), s, nil); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// status appends a status to session id, as its runner does.
func (r *rig) status(id string, st session.Status, reason session.StopReason) {
	r.t.Helper()
	s, err := r.sessions.Get(r.t.Context(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	ev, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: st, StopReason: reason}, r.clock.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	batch := []session.Event{ev}
	session.Stamp(id, s.LastSeq, batch)
	if _, err := r.sessions.Append(r.t.Context(), id, s.LastSeq, batch); err != nil {
		r.t.Fatal(err)
	}
}

// TestASpentTriggerIsDeleted is Topos spec 086's one-shot criterion at
// the engine: an at trigger fires once at its time, starting or
// continuing a session, and is deleted with its firing; one that fires
// past its maxAge is skipped_late and deleted too, and the actor is told
// of each; a failed firing keeps it to run again at the next pass; a held
// one keeps it until its message is sent, then deletes it.
func TestASpentTriggerIsDeleted(t *testing.T) {
	r := newRig(t)
	at := r.clock.Now().Add(time.Hour)
	tr := r.put("once", oneShot(at, "", "1h"))
	if tr.NextFireAt == nil || !tr.NextFireAt.Equal(at) {
		t.Fatalf("a one-shot's next fire time is %v", tr.NextFireAt)
	}
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.actor.starts != 0 {
		t.Fatal("a one-shot fired before its time")
	}
	r.clock.Advance(time.Hour)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.objects.Trigger(t.Context(), tr.ID); !errors.Is(err, store.ErrNotFound) || r.actor.starts != 1 {
		t.Fatalf("the spent one-shot: %v, %d starts", err, r.actor.starts)
	}
	if len(r.actor.spent) != 1 || r.actor.spent[0].Outcome != store.OutcomeStarted {
		t.Fatalf("the actor was told %+v", r.actor.spent)
	}
	if err := r.engine.Tick(t.Context()); err != nil || r.actor.starts != 1 {
		t.Fatalf("a pass after the spend: %v, %d starts", err, r.actor.starts)
	}

	// A one-shot the server was down past: skipped_late, and spent.
	late := r.put("late", oneShot(r.clock.Now().Add(time.Minute), "", "1h"))
	r.clock.Advance(2 * time.Hour)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.objects.Trigger(t.Context(), late.ID); !errors.Is(err, store.ErrNotFound) || r.actor.spent[1].Outcome != store.OutcomeSkippedLate {
		t.Fatalf("the late one-shot: %v, told %+v", err, r.actor.spent)
	}

	// A failed firing keeps the trigger, at its time, and the next pass
	// runs it again.
	fail := r.put("fail", oneShot(r.clock.Now().Add(time.Minute), "", "1h"))
	r.clock.Advance(time.Minute)
	r.actor.startErr = errBusy
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept, err := r.objects.Trigger(t.Context(), fail.ID)
	if err != nil || kept.NextFireAt == nil || kept.Counts.Failed != 1 {
		t.Fatalf("the failed one-shot: %+v, %v", kept, err)
	}
	r.actor.startErr = nil
	r.clock.Advance(time.Minute)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.objects.Trigger(t.Context(), fail.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the one-shot that ran again: %v", err)
	}

	// A one-shot whose target waits for a person is held, kept, and spent
	// once its message is sent.
	s := r.open()
	r.status(s.ID, session.StatusIdle, session.StopToolConfirmation)
	held := r.put("held", oneShot(r.clock.Now().Add(time.Minute), s.ID, "1h"))
	r.clock.Advance(time.Minute)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	kept, err = r.objects.Trigger(t.Context(), held.ID)
	if err != nil || kept.NextFireAt != nil || kept.Counts.Held != 1 {
		t.Fatalf("the held one-shot: %+v, %v", kept, err)
	}
	r.status(s.ID, session.StatusIdle, session.StopEndTurn)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.objects.Trigger(t.Context(), held.ID); !errors.Is(err, store.ErrNotFound) || r.actor.sends != 1 {
		t.Fatalf("the held one-shot once sent: %v, %d sends", err, r.actor.sends)
	}
}

// TestAHeldMessageThatFailsIsSentLater: a held firing whose message fails
// to be sent for a passing reason stays held, the firings behind it too,
// and the next pass sends them in order, a one-shot's spending it. One that
// goes on failing for the trigger's maxAge is skipped_late, however long it
// had waited for the person before.
func TestAHeldMessageThatFailsIsSentLater(t *testing.T) {
	r := newRig(t)
	tr := r.put("triage", eventContinue)
	a := r.fire(tr, r.env("1", "o/r#1"), store.OutcomeStarted)
	s := r.open()
	for _, id := range []string{a.SessionID, s.ID} {
		r.status(id, session.StatusIdle, session.StopToolConfirmation)
	}
	r.fire(tr, r.env("2", "o/r#1"), store.OutcomeHeld)
	wake := r.putWake(s.ID, r.clock.Now().Add(time.Minute), "1h")
	r.clock.Advance(time.Minute)
	r.tick()
	// The person answers past the triggers' maxAge.
	r.clock.Advance(3 * time.Hour)
	for _, id := range []string{a.SessionID, s.ID} {
		r.status(id, session.StatusIdle, session.StopEndTurn)
	}
	r.actor.sendErr = errBusy
	r.tick()
	r.fire(tr, r.env("3", "o/r#1"), store.OutcomeHeld)
	if kept, ok := r.stored(wake.ID); !ok || kept.Counts.Held != 1 || kept.Counts.Failed != 0 {
		t.Fatalf("the wake whose message failed: %+v, stored %v", kept.Counts, ok)
	}
	r.actor.sendErr = nil
	r.clock.Advance(time.Minute)
	r.tick()
	if _, ok := r.stored(wake.ID); ok {
		t.Fatal("the wake's message was not sent at the next pass")
	}
	var got []string
	for _, f := range r.firings(tr.ID) {
		got = append(got, f.Outcome)
	}
	if want := []string{store.OutcomeStarted, store.OutcomeContinued, store.OutcomeContinued}; !slices.Equal(got, want) {
		t.Fatalf("the event trigger's firings %v, want %v", got, want)
	}

	r.status(s.ID, session.StatusIdle, session.StopToolConfirmation)
	wake = r.putWake(s.ID, r.clock.Now().Add(time.Minute), "1h")
	r.clock.Advance(time.Minute)
	r.tick()
	r.clock.Advance(3 * time.Hour)
	r.status(s.ID, session.StatusIdle, session.StopEndTurn)
	r.actor.sendErr = errBusy
	r.tick()
	r.clock.Advance(time.Hour)
	r.tick()
	if _, ok := r.stored(wake.ID); !ok {
		t.Fatal("a wake was given up before its message had failed for its maxAge")
	}
	r.clock.Advance(time.Minute)
	r.tick()
	if _, ok := r.stored(wake.ID); ok {
		t.Fatal("a wake whose message failed past its maxAge is still tried")
	}
	if last := r.actor.spent[len(r.actor.spent)-1]; last.Outcome != store.OutcomeSkippedLate || last.Reason != "" {
		t.Fatalf("the wake given up: %+v", last)
	}
	r.tick()
	if n := len(r.engine.failing); n != 0 {
		t.Fatalf("the engine keeps %d failing firings, and none is held", n)
	}
}

// TestATargetIsContinuedOrSkippedEnded: a trigger under session.target
// sends each firing's message to that session, never to the session its
// key names or a new one, and a firing whose target has ended or is gone
// is skipped_ended and starts nothing.
func TestATargetIsContinuedOrSkippedEnded(t *testing.T) {
	r := newRig(t)
	s := r.open()
	r.status(s.ID, session.StatusIdle, session.StopEndTurn)
	tr := r.put("look", oneShot(r.clock.Now().Add(time.Minute), s.ID, "1h"))
	r.clock.Advance(time.Minute)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.actor.sends != 1 || r.actor.starts != 0 || r.actor.spent[0].Outcome != store.OutcomeContinued || r.actor.spent[0].SessionID != s.ID {
		t.Fatalf("the target's firing: %d sends, %d starts, %+v", r.actor.sends, r.actor.starts, r.actor.spent)
	}
	if _, err := r.objects.Trigger(t.Context(), tr.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the continued one-shot: %v", err)
	}
	r.status(s.ID, session.StatusEnded, session.StopCompleted)
	ended := r.put("ended", oneShot(r.clock.Now().Add(time.Minute), s.ID, "1h"))
	gone := r.put("gone", oneShot(r.clock.Now().Add(time.Minute), "ses_01JZZZZZZZZZZZZZZZZZZZZZZZ", "1h"))
	r.clock.Advance(time.Minute)
	if err := r.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, f := range r.actor.spent[1:] {
		if f.Outcome != store.OutcomeSkippedEnded || f.SessionID != "" {
			t.Errorf("a firing of an ended or gone target is %+v", f)
		}
	}
	if len(r.actor.spent) != 3 || r.actor.starts != 0 || r.actor.sends != 1 {
		t.Fatalf("the ended and gone targets: %+v, %d starts, %d sends", r.actor.spent, r.actor.starts, r.actor.sends)
	}
	for _, id := range []string{ended.ID, gone.ID} {
		if _, err := r.objects.Trigger(t.Context(), id); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s was kept: %v", id, err)
		}
	}
	// A schedule under a target sends to an ended one nothing, every time,
	// and is kept.
	sched := r.put("daily", `{"agent":"agent_01J9Z3Q4W8KX6T0M2V5N7R1B3C","timeZone":"UTC","schedule":"@hourly","session":{"message":"x","policy":"continue","target":"`+s.ID+`"},"skipIfActive":true,"maxAge":"1h","suspend":false}`)
	r.fire(sched, nil, store.OutcomeSkippedEnded)
	if c, err := r.objects.Trigger(t.Context(), sched.ID); err != nil || c.Counts.SkippedEnded != 1 {
		t.Fatalf("the schedule's count: %+v, %v", c.Counts, err)
	}
}
