// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

//go:build postgres

package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"
	"latere.ai/x/pkg/pgxmigrate"

	"latere.ai/x/topos/internal/store"
	objstoretest "latere.ai/x/topos/internal/store/storetest"
	"latere.ai/x/topos/session"
	"latere.ai/x/topos/session/storetest"
)

// admin is the DSN of a server the tests create databases on: the
// DATABASE_URL a CI job provides, or a container this process starts.
var admin string

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "postgres tier:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		admin = v
		return m.Run(), nil
	}
	engine, err := containerEngine()
	if err != nil {
		return 0, err
	}
	out, err := exec.Command(engine, "run", "-d", "--rm", "-p", "127.0.0.1::5432", "-e", "POSTGRES_PASSWORD=topos", "-e", "POSTGRES_DB=topos", "postgres:17-alpine").Output()
	if err != nil {
		return 0, fmt.Errorf("start postgres: %w", err)
	}
	id := strings.TrimSpace(string(out))
	defer func() {
		if err := exec.Command(engine, "rm", "-f", id).Run(); err != nil {
			fmt.Fprintln(os.Stderr, "postgres tier: remove the container:", err)
		}
	}()
	port, err := exec.Command(engine, "port", id, "5432").Output()
	if err != nil {
		return 0, fmt.Errorf("find the port: %w", err)
	}
	_, p, err := net.SplitHostPort(strings.TrimSpace(strings.Split(string(port), "\n")[0]))
	if err != nil {
		return 0, fmt.Errorf("read the port %q: %w", port, err)
	}
	admin = "postgres://postgres:topos@127.0.0.1:" + p + "/topos?sslmode=disable"
	if err := ready(admin); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

func containerEngine() (string, error) {
	for _, e := range []string{"podman", "docker"} {
		if p, err := exec.LookPath(e); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no DATABASE_URL and no podman or docker on PATH")
}

func ready(dsn string) error {
	deadline := time.Now().Add(60 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		conn, err := pgx.Connect(ctx, dsn)
		if err == nil {
			err = conn.Ping(ctx)
			cerr := conn.Close(ctx)
			cancel()
			if err == nil && cerr == nil {
				return nil
			}
		} else {
			cancel()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgres did not come up: %w", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

var databases atomic.Int64

// fresh creates an empty database and opens a store on it.
func fresh(t *testing.T, o Options) *Store {
	t.Helper()
	st, err := Open(t.Context(), database(t), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

// database creates an empty database and returns its DSN.
func database(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("t%d_%d", os.Getpid(), databases.Add(1))
	conn, err := pgx.Connect(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The admin URL names whatever database the server was started with,
	// so the new one replaces the path and keeps the rest of the URL.
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("cannot derive a database DSN from the admin URL: %v", err)
	}
	u.Path = "/" + name
	u.RawPath = ""
	return u.String()
}

func TestPostgresStoreConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) session.Store { return fresh(t, Options{Poll: 200 * time.Millisecond}) })
}

func TestPostgresObjectStoreConformance(t *testing.T) {
	objstoretest.Run(t, func(t *testing.T, now func() time.Time) store.Store { return fresh(t, Options{Now: now}) })
}

// replicas returns two stores on one fresh database, as two toposd
// replicas would hold.
func replicas(t *testing.T, o Options) [2]*Store {
	t.Helper()
	a := fresh(t, o)
	b, err := Open(t.Context(), a.listen.ConnString(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return [2]*Store{a, b}
}

// race runs fn n times at once, alternating the replicas, and returns
// each call's error.
func race(n int, rs [2]*Store, fn func(i int, st *Store) error) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = fn(i, rs[i%2])
		})
	}
	close(start)
	wg.Wait()
	return errs
}

func TestBeginReservesAKeyOnceAcrossReplicas(t *testing.T) {
	clock := objstoretest.NewClock()
	rs := replicas(t, Options{Now: clock.Now})
	for _, round := range []string{"a new key", "an expired key"} {
		var reserved atomic.Int64
		errs := race(16, rs, func(i int, st *Store) error {
			r := store.Idempotency{Subject: "alice", Key: "k", Route: "POST /v1/sessions", BodyHash: fmt.Sprint(i), ExpiresAt: clock.Now().Add(time.Hour)}
			got, fresh, err := st.Begin(t.Context(), r)
			if err != nil {
				return err
			}
			if fresh {
				reserved.Add(1)
			} else if got.Done || got.Route != r.Route {
				return fmt.Errorf("held %+v", got)
			}
			return nil
		})
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("%s: %v", round, err)
		}
		if n := reserved.Load(); n != 1 {
			t.Fatalf("%s was reserved %d times", round, n)
		}
		clock.Advance(2 * time.Hour)
	}
}

func TestPutVersionHasOneWinnerAcrossReplicas(t *testing.T) {
	rs := replicas(t, Options{})
	r := objstoretest.Apply(t, rs[0], "alice", "reviewer", "one")
	v, err := rs[0].Version(t.Context(), r.Agent.Status.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := rs[1].AgentByName(t.Context(), "alice", "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	for _, round := range []struct {
		name string
		put  func(i int, st *Store) error
	}{
		{"a second version", func(i int, st *Store) error {
			next := v
			next.Version, next.Digest = 2, fmt.Sprintf("sha256:%d", i)
			return st.PutVersion(t.Context(), a, next)
		}},
		{"a new agent of one name for one owner", func(i int, st *Store) error {
			fresh := store.Agent{ID: session.NewID(session.PrefixAgent), Name: "builder", Owner: "bob"}
			first := v
			first.AgentID = fresh.ID
			return st.PutVersion(t.Context(), fresh, first)
		}},
	} {
		won := 0
		for _, err := range race(8, rs, round.put) {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, store.ErrConflict):
				t.Fatalf("%s: %v", round.name, err)
			}
		}
		if won != 1 {
			t.Fatalf("%s was stored %d times", round.name, won)
		}
	}
	if got, err := rs[1].AgentByName(t.Context(), "alice", "reviewer"); err != nil || got.Latest != 2 {
		t.Fatalf("the agent after the race %+v, %v", got, err)
	}
}

// TestAnAgentWithASessionIsNotDeleted: the delete itself reads the
// sessions, so one created after the caller looked keeps the agent and its
// versions, and the agent goes once the session is gone.
func TestAnAgentWithASessionIsNotDeleted(t *testing.T) {
	st := fresh(t, Options{})
	ctx := t.Context()
	id := objstoretest.Apply(t, st, "alice", "reviewer", "one").Agent.Status.ID
	sess := storetest.NewSession()
	sess.Agent.ID = id
	if err := st.Create(ctx, sess, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAgent(ctx, id); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("the delete of an agent with a session: %v", err)
	}
	if a, err := st.Agent(ctx, id); err != nil || a.Latest != 1 {
		t.Fatalf("the agent after a refused delete: %+v, %v", a, err)
	}
	if _, err := st.Version(ctx, id, 1); err != nil {
		t.Fatalf("its version: %v", err)
	}
	if err := st.Delete(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAgent(ctx, id); err != nil {
		t.Fatalf("the delete once the session is gone: %v", err)
	}
}

func TestObjectCallsOnAClosedStoreReturnTheirErrors(t *testing.T) {
	st := fresh(t, Options{})
	r := objstoretest.Apply(t, st, "alice", "reviewer", "one")
	v, err := st.Version(t.Context(), r.Agent.Status.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.Agent(t.Context(), r.Agent.Status.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	next := v
	next.Version = 2
	fresh := store.Agent{ID: session.NewID(session.PrefixAgent), Name: "builder", Owner: "bob"}
	first := v
	first.AgentID = fresh.ID
	rec := store.Idempotency{Subject: "alice", Key: "k"}
	for name, call := range map[string]func() error{
		"Agent":       func() error { _, err := st.Agent(t.Context(), a.ID); return err },
		"AgentByName": func() error { _, err := st.AgentByName(t.Context(), "alice", "reviewer"); return err },
		"ListAgents":  func() error { _, _, err := st.ListAgents(t.Context(), store.AgentList{}); return err },
		"Version":     func() error { _, err := st.Version(t.Context(), a.ID, 1); return err },
		"Versions":    func() error { _, _, err := st.Versions(t.Context(), a.ID, 0, ""); return err },
		"PutVersion":  func() error { return st.PutVersion(t.Context(), a, next) },
		"create":      func() error { return st.PutVersion(t.Context(), fresh, first) },
		"Archive":     func() error { return st.Archive(t.Context(), a.ID, time.Now()) },
		"Begin":       func() error { _, _, err := st.Begin(t.Context(), rec); return err },
		"Finish":      func() error { return st.Finish(t.Context(), rec, rec.ExpiresAt) },
		"Abandon":     func() error { return st.Abandon(t.Context(), rec) },
	} {
		if err := call(); err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
			t.Errorf("%s on a closed store: %v", name, err)
		}
	}
}

func message(t *testing.T, text string) session.Event {
	t.Helper()
	e, err := session.NewEvent(session.TypeUserMessage, session.UserMessage{Sender: session.Sender{Subject: "u", Kind: session.SenderPerson}, Content: []lux.Block{{Type: ir.BlockText, Text: text}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestWatchSeesAnotherStoresAppends(t *testing.T) {
	a := fresh(t, Options{Poll: time.Hour})
	b, err := Open(t.Context(), a.listen.ConnString(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	s := storetest.NewSession()
	if err := a.Create(t.Context(), s, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ch, err := a.Watch(ctx, s.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	evs := []session.Event{message(t, "through LISTEN")}
	session.Stamp(s.ID, 0, evs)
	if _, err := b.Append(ctx, s.ID, 0, evs); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ch:
		if e.ID != evs[0].ID {
			t.Fatalf("watched %s", e.ID)
		}
	case <-ctx.Done():
		t.Fatal("no notification reached the watcher; the poll is an hour away")
	}
}

func TestAnExpiredLeaseIsTakenOverAndTheOldHolderLosesIt(t *testing.T) {
	st := fresh(t, Options{LeaseTTL: 400 * time.Millisecond})
	s := storetest.NewSession()
	if err := st.Create(t.Context(), s, nil); err != nil {
		t.Fatal(err)
	}
	first, err := st.Acquire(t.Context(), s.ID, session.Holder{Runner: "run_a"})
	if err != nil {
		t.Fatal(err)
	}
	// Stop the first holder's renewals without releasing, as a runner that
	// died would.
	l := first.(*lease)
	close(l.stop)
	l.stop = make(chan struct{})
	time.Sleep(600 * time.Millisecond)
	second, err := st.Acquire(t.Context(), s.ID, session.Holder{Runner: "run_b"})
	if err != nil {
		t.Fatalf("taking over an expired lease: %v", err)
	}
	if err := first.Renew(t.Context()); !errors.Is(err, session.ErrLocked) {
		t.Fatalf("the old holder renewed: %v", err)
	}
	select {
	case <-first.Lost():
	default:
		t.Fatal("the old holder's Lost is open")
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	var le *session.LockedError
	if err := st.Delete(t.Context(), s.ID); !errors.As(err, &le) || le.Holder.Runner != "run_b" {
		t.Fatalf("delete under the new holder: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
}

// TestALeaseSaysWhetherThisProcessHeldEveryLeaseBefore is session.Lineage
// on Postgres: each lease of a session is one generation more than the one
// before, and its Since is the generation from which this store took every
// lease of the session; a lease another store, another process, took
// between starts the run again.
func TestALeaseSaysWhetherThisProcessHeldEveryLeaseBefore(t *testing.T) {
	dsn := database(t)
	here, err := Open(t.Context(), dsn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(here.Close)
	other, err := Open(t.Context(), dsn, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	s := storetest.NewSession()
	if err := here.Create(t.Context(), s, nil); err != nil {
		t.Fatal(err)
	}
	take := func(st *Store) session.Lineage {
		t.Helper()
		l, err := st.Acquire(t.Context(), s.ID, session.Holder{Runner: "run"})
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Release(); err != nil {
			t.Fatal(err)
		}
		lin, ok := l.(session.Lineage)
		if !ok {
			t.Fatal("a Postgres lease does not count the session's leases")
		}
		return lin
	}
	first := take(here)
	second := take(here)
	if second.Generation() != first.Generation()+1 || second.Since() != first.Generation() {
		t.Fatalf("two leases in a row: %d since %d, then %d since %d", first.Generation(), first.Since(), second.Generation(), second.Since())
	}
	take(other)
	after := take(here)
	if after.Since() != after.Generation() {
		t.Fatalf("a lease after another process held one reads since %d at %d", after.Since(), after.Generation())
	}
}

func TestACorruptBlobIsRefused(t *testing.T) {
	st := fresh(t, Options{})
	s := storetest.NewSession()
	if err := st.Create(t.Context(), s, nil); err != nil {
		t.Fatal(err)
	}
	d, err := st.PutBlob(t.Context(), s.ID, strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(t.Context(), `UPDATE blobs SET body = 'tampered' WHERE digest = $1`, string(d)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Blob(t.Context(), s.ID, d); !errors.Is(err, session.ErrCorrupt) {
		t.Fatalf("a tampered blob: %v", err)
	}
}

func TestMigrationDSN(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:p@h/db":                                  "pgx5://u:p@h/db",
		"postgresql://u:p@h/db":                                "pgx5://u:p@h/db",
		"postgres://u:p@h/db?pool_max_conns=4":                 "pgx5://u:p@h/db",
		"postgres://u:p@h/db?sslmode=disable&pool_min_conns=1": "pgx5://u:p@h/db?sslmode=disable",
	} {
		got, err := pgxmigrate.DriverURL(in)
		if err != nil || got != want {
			t.Fatalf("DriverURL(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := pgxmigrate.DriverURL("mysql://u:secret@h/db"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a non-postgres scheme: %v", err)
	}
}

// TestAFencedAppendAfterATakeoverIsRefused: once another holder takes an
// expired lease, an append through the old lease is refused and writes
// nothing, the new holder's goes through, and an append outside any
// lease, as the API makes one, still does.
func TestAFencedAppendAfterATakeoverIsRefused(t *testing.T) {
	st := fresh(t, Options{LeaseTTL: 400 * time.Millisecond})
	s := storetest.NewSession()
	if err := st.Create(t.Context(), s, nil); err != nil {
		t.Fatal(err)
	}
	first, err := st.Acquire(t.Context(), s.ID, session.Holder{Runner: "run_a"})
	if err != nil {
		t.Fatal(err)
	}
	old := first.(*lease)
	evs := []session.Event{message(t, "while the lease is held")}
	session.Stamp(s.ID, 0, evs)
	if _, err := old.Append(t.Context(), 0, evs); err != nil {
		t.Fatalf("an append under a live lease: %v", err)
	}
	close(old.stop)
	old.stop = make(chan struct{})
	time.Sleep(600 * time.Millisecond)
	second, err := st.Acquire(t.Context(), s.ID, session.Holder{Runner: "run_b"})
	if err != nil {
		t.Fatal(err)
	}
	stale := []session.Event{message(t, "from the runner that lost it")}
	session.Stamp(s.ID, 1, stale)
	if _, err := old.Append(t.Context(), 1, stale); !errors.Is(err, session.ErrLeaseLost) {
		t.Fatalf("an append through the lost lease: %v", err)
	}
	if got, err := st.Get(t.Context(), s.ID); err != nil || got.LastSeq != 1 {
		t.Fatalf("the refused append wrote: %+v, %v", got, err)
	}
	current := []session.Event{message(t, "from the new holder")}
	session.Stamp(s.ID, 1, current)
	if _, err := second.(session.Fence).Append(t.Context(), 1, current); err != nil {
		t.Fatalf("the new holder's append: %v", err)
	}
	api := []session.Event{message(t, "from a person")}
	session.Stamp(s.ID, 2, api)
	if _, err := st.Append(t.Context(), s.ID, 2, api); err != nil {
		t.Fatalf("an append outside any lease: %v", err)
	}
	if err := errors.Join(first.Release(), second.Release()); err != nil {
		t.Fatal(err)
	}
}

// sessions creates n empty sessions on st and returns their ids.
func sessions(t *testing.T, st *Store, n int) []string {
	t.Helper()
	var ids []string
	for range n {
		s := storetest.NewSession()
		if err := st.Create(t.Context(), s, nil); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
	}
	return ids
}

// say appends one message to session id after its last event.
func say(t *testing.T, st *Store, id, text string) session.Event {
	t.Helper()
	s, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	evs := []session.Event{message(t, text)}
	session.Stamp(id, s.LastSeq, evs)
	if _, err := st.Append(t.Context(), id, s.LastSeq, evs); err != nil {
		t.Fatal(err)
	}
	return evs[0]
}

// receive reads the next event of ch, failing when none comes before
// ctx ends.
func receive(t *testing.T, ctx context.Context, ch <-chan session.Event, what string) session.Event {
	t.Helper()
	select {
	case e, open := <-ch:
		if !open {
			t.Fatalf("%s: the watch closed", what)
		}
		return e
	case <-ctx.Done():
		t.Fatalf("%s: no event; the poll is an hour away", what)
	}
	return session.Event{}
}

// eventually polls cond until it holds, failing after ten seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// connects reports how many listener connections of st reached LISTEN,
// and the backend of the current one.
func connects(st *Store) (int, uint32) {
	st.listener.mu.Lock()
	defer st.listener.mu.Unlock()
	return st.listener.connects, st.listener.pid
}

// wakes sums the signals sent to the watchers of session id.
func wakes(st *Store, id string) int {
	st.listener.mu.Lock()
	defer st.listener.mu.Unlock()
	n := 0
	for w := range st.listener.watchers[id] {
		n += w.wakes
	}
	return n
}

// backends counts the client backends on st's database, and those of
// them whose last statement was the LISTEN, from a connection on the
// admin database, which the count leaves out.
func backends(t *testing.T, st *Store) (all, listening int) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	}()
	err = conn.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE query LIKE 'LISTEN %')
		FROM pg_stat_activity WHERE datname = $1 AND backend_type = 'client backend'`, st.listen.Database).Scan(&all, &listening)
	if err != nil {
		t.Fatal(err)
	}
	return all, listening
}

// TestManyWatchesShareOneListener: fifty watches at once on one store
// hold one LISTEN connection beside the pool, and each still sees an
// append to its session through it.
func TestManyWatchesShareOneListener(t *testing.T) {
	st := fresh(t, Options{Poll: time.Hour})
	ids := sessions(t, st, 5)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	chans := make([]<-chan session.Event, 50)
	errs := make([]error, len(chans))
	var wg sync.WaitGroup
	for i := range chans {
		wg.Go(func() { chans[i], errs[i] = st.Watch(ctx, ids[i%len(ids)], 1) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the listener connection", func() bool { _, l := backends(t, st); return l > 0 })
	all, listening := backends(t, st)
	pool := int(st.pool.Config().MaxConns)
	t.Logf("%d watches: %d backends, %d of them listening, the pool at most %d", len(chans), all, listening, pool)
	if listening != 1 || all > pool+1 {
		t.Fatalf("%d watches hold %d backends, %d listening; want 1 listening and at most %d", len(chans), all, listening, pool+1)
	}
	want := map[string]string{}
	for _, id := range ids {
		want[id] = say(t, st, id, "to every watcher").ID
	}
	for i, ch := range chans {
		if e := receive(t, ctx, ch, fmt.Sprint("watcher ", i)); e.ID != want[ids[i%len(ids)]] {
			t.Fatalf("watcher %d of %s saw %s", i, ids[i%len(ids)], e.ID)
		}
	}
}

// TestANotificationWakesOnlyItsSessionsWatchers: appends to one session
// wake its watcher and leave the watcher of another asleep.
func TestANotificationWakesOnlyItsSessionsWatchers(t *testing.T) {
	st := fresh(t, Options{Poll: time.Hour})
	ids := sessions(t, st, 2)
	a, b := ids[0], ids[1]
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	chA, err := st.Watch(ctx, a, 1)
	if err != nil {
		t.Fatal(err)
	}
	chB, err := st.Watch(ctx, b, 1)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the listener connection", func() bool { n, _ := connects(st); return n == 1 })
	before := wakes(st, b)
	for i := range 3 {
		want := say(t, st, a, fmt.Sprint("to a ", i))
		if e := receive(t, ctx, chA, "a"); e.ID != want.ID {
			t.Fatalf("a saw %s, want %s", e.ID, want.ID)
		}
	}
	// A wake is counted under the lock the routing of its notification
	// holds, so a's event in hand means b's count is final for it.
	if got := wakes(st, b); got != before {
		t.Fatalf("appends to a woke b's watcher %d times", got-before)
	}
	select {
	case e := <-chB:
		t.Fatalf("b's watcher saw %s", e.ID)
	default:
	}
	want := say(t, st, b, "to b")
	if e := receive(t, ctx, chB, "b"); e.ID != want.ID {
		t.Fatalf("b saw %s, want %s", e.ID, want.ID)
	}
	if got := wakes(st, b); got != before+1 {
		t.Fatalf("one append to b woke its watcher %d times", got-before)
	}
}

// TestADroppedListenerReconnectsAndMissesNothing: with the listener's
// backend terminated, appends made before it listens again announce
// nothing, and every watcher still sees them once it is back, and sees
// the appends after it, with the poll an hour away.
func TestADroppedListenerReconnectsAndMissesNothing(t *testing.T) {
	st := fresh(t, Options{Poll: time.Hour})
	dropped := make(chan struct{}, 1)
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	st.listener.mu.Lock()
	st.listener.dropped = func() {
		select {
		case dropped <- struct{}{}:
		default:
		}
		<-release
	}
	st.listener.mu.Unlock()
	ids := sessions(t, st, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	type watch struct {
		id string
		ch <-chan session.Event
	}
	var watches []watch
	for i := range 6 {
		id := ids[i%len(ids)]
		ch, err := st.Watch(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		watches = append(watches, watch{id, ch})
	}
	var pid uint32
	eventually(t, "the listener connection", func() bool { n, p := connects(st); pid = p; return n == 1 && p != 0 })

	conn, err := pgx.Connect(t.Context(), admin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	}()
	var terminated bool
	if err := conn.QueryRow(t.Context(), `SELECT pg_terminate_backend($1)`, int64(pid)).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate the listener's backend %d: %v, %v", pid, terminated, err)
	}
	select {
	case <-dropped:
	case <-ctx.Done():
		t.Fatal("the listener did not notice its connection was terminated")
	}
	during := map[string]string{}
	for _, id := range ids {
		during[id] = say(t, st, id, "while the listener is down").ID
	}
	resume()
	eventually(t, "the listener reconnecting", func() bool { n, p := connects(st); return n == 2 && p != 0 && p != pid })
	for i, w := range watches {
		if e := receive(t, ctx, w.ch, fmt.Sprint("watcher ", i, " during the drop")); e.ID != during[w.id] {
			t.Fatalf("watcher %d saw %s, want %s", i, e.ID, during[w.id])
		}
	}
	after := map[string]string{}
	for _, id := range ids {
		after[id] = say(t, st, id, "after the listener is back").ID
	}
	for i, w := range watches {
		if e := receive(t, ctx, w.ch, fmt.Sprint("watcher ", i, " after the drop")); e.ID != after[w.id] {
			t.Fatalf("watcher %d saw %s, want %s", i, e.ID, after[w.id])
		}
	}
}

// TestAClosedStoreClosesItsWatches: closing the store ends its listener
// and every open watch.
func TestAClosedStoreClosesItsWatches(t *testing.T) {
	st := fresh(t, Options{Poll: time.Hour})
	ids := sessions(t, st, 1)
	ch, err := st.Watch(t.Context(), ids[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the listener connection", func() bool { n, _ := connects(st); return n == 1 })
	st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case e, open := <-ch:
		if open {
			t.Fatalf("a watch of a closed store saw %s", e.ID)
		}
	case <-ctx.Done():
		t.Fatal("a watch of a closed store stayed open")
	}
	eventually(t, "the listener's backend leaving", func() bool { _, l := backends(t, st); return l == 0 })
}
