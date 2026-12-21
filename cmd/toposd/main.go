// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Command toposd is the Topos server: it keeps agent definitions and the
// sessions people have with them, and runs sessions on its runners. This
// file is the entry point and holds wiring only: the subcommands, the
// configuration, the listeners, and the run group. The behavior lives in
// the packages under internal/ and in the exported packages at the module
// root.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"latere.ai/x/cella/client"

	"latere.ai/x/pkg/authkit/jwt"
	"latere.ai/x/pkg/health"
	"latere.ai/x/pkg/otel"

	"latere.ai/x/topos/harness"
	"latere.ai/x/topos/internal/auth"
	"latere.ai/x/topos/internal/blob"
	"latere.ai/x/topos/internal/config"
	"latere.ai/x/topos/internal/credentials"
	"latere.ai/x/topos/internal/decisions"
	"latere.ai/x/topos/internal/filestore"
	"latere.ai/x/topos/internal/hosted"
	idp "latere.ai/x/topos/internal/identity"
	"latere.ai/x/topos/internal/publish"
	"latere.ai/x/topos/internal/runnerapi"
	"latere.ai/x/topos/internal/runnerrole"
	"latere.ai/x/topos/internal/server"
	"latere.ai/x/topos/internal/store"
	storedir "latere.ai/x/topos/internal/store/dir"
	"latere.ai/x/topos/internal/store/postgres"
	"latere.ai/x/topos/internal/token"
	"latere.ai/x/topos/internal/version"
	"latere.ai/x/topos/machine"
	v1 "latere.ai/x/topos/manifest/v1"
	"latere.ai/x/topos/memory"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/models/dialect"
	"latere.ai/x/topos/runner"
	"latere.ai/x/topos/session"
	sessiondir "latere.ai/x/topos/session/dir"
)

// Shutdown timing of spec 002: readiness answers 503 at once, the drain
// delay lets a load balancer notice, then the servers close with the
// grace period.
var (
	drainDelay  = 3 * time.Second
	gracePeriod = 60 * time.Second
)

// pending names the spec that builds each role not built yet. A role
// listed here exits 1 with one line naming its spec, so a manifest that
// runs it fails loudly instead of idling.
var pending = map[string]string{
	"check": "028",
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run dispatches the subcommand and returns the process exit code, so
// tests drive it without a subprocess: 0 on a clean stop, 1 on a start-up
// or runtime failure, 2 on a usage error.
func run(ctx context.Context, args []string, getenv config.Getenv, stdout, stderr io.Writer) int {
	name, rest := subcommand(args)
	switch name {
	case "", "serve":
		return serve(ctx, rest, getenv, stdout, stderr)
	case "token":
		return signToken(rest, getenv, stdout, stderr)
	case "runner":
		return runnerRole(ctx, rest, getenv, stdout, stderr)
	}
	if spec, ok := pending[name]; ok {
		_, _ = fmt.Fprintf(stderr, "toposd: %s is not built yet; spec %s builds it\n", name, spec)
		return 1
	}
	_, _ = fmt.Fprintf(stderr, "toposd: unknown subcommand %q; one of serve (the default), runner, check, token\n", name)
	return 2
}

// subcommand is spec 002's rule: the first argument that does not start
// with a dash names the subcommand, and the arguments around it are the
// subcommand's own.
func subcommand(args []string) (string, []string) {
	for i, a := range args {
		if !strings.HasPrefix(a, "-") {
			rest := make([]string, 0, len(args)-1)
			rest = append(rest, args[:i]...)
			return a, append(rest, args[i+1:]...)
		}
	}
	return "", args
}

// serve is the server: the two listeners and the probes of spec 002, the
// API of spec 015 on the public listener, and its store. The in-process
// runners of spec 016 mount here.
func serve(ctx context.Context, args []string, getenv config.Getenv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("toposd serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print the build identity and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version.String("toposd"))
		return 0
	}

	cfg, err := config.Load(config.RoleServe, getenv)
	if err != nil {
		return fail(stderr, err)
	}
	log, flush := telemetry(ctx, stderr)
	defer flush()
	id, err := newIdentity(ctx, cfg)
	if err != nil {
		return fail(stderr, err)
	}
	st, err := openStores(ctx, cfg, log)
	if err != nil {
		return fail(stderr, err)
	}
	defer func() {
		if err := st.close(); err != nil {
			_, _ = fmt.Fprintf(stderr, "toposd: close the store: %v\n", err)
		}
	}()
	queue := runner.NewQueue(st.sessions, 0)
	// The doors are read once, for the runners and for the API's check of
	// a session's model at its create and at a switch, which routes a
	// model as its runner does whether or not this server runs sessions.
	doors, err := discoverDoors(ctx, cfg)
	if err != nil {
		return fail(stderr, err)
	}
	runnable, err := hosted.Runnable(hosted.Options{ModelsURL: cfg.ModelsURL, ModelsKey: cfg.ModelsKey, Doors: doors.Under(cfg.ModelsURL)})
	if err != nil {
		return fail(stderr, err)
	}
	so := server.Options{
		Sessions: st.sessions, Objects: st.objects, Verifier: id.verifier, Guard: id.guard,
		PublicURL: cfg.PublicURL, BasePath: cfg.BasePath, Log: log, Notify: queue.Notify, HostSessions: cfg.HostSessions,
		Cella: cfg.CellaURL != "", Runnable: runnable, MessageText: cfg.AuthorizerMessageText,
		ConnectionsURL: cfg.ConnectionsURL, ConnectionsAudience: cfg.ConnectionsAudience,
	}
	minter, identities, err := newMinter(cfg, st)
	if err != nil {
		return fail(stderr, err)
	}
	if identities != nil {
		so.Identities = identities
	}
	if cfg.HostSessions {
		so.Deleted = func(id string) error { return hosted.RemoveHostSession(cfg.DataDir, id) }
	}
	so.Workspaces = workspaces(cfg, minter)
	so.Files = files(cfg, minter, identities)
	api, err := server.New(so)
	if err != nil {
		return fail(stderr, err)
	}
	// The runners stop with the process, and on every other way out of
	// serve too; each drive then leaves its session to the next runner.
	runCtx, stopRunners := context.WithCancel(ctx)
	var local func(string, session.Lease) runner.Credentials
	if minter != nil {
		local = minter.Local
	}
	dec, err := decider(cfg, identities, log)
	if err != nil {
		stopRunners()
		return fail(stderr, err)
	}
	runners, err := startRunners(runCtx, cfg, getenv, doors, st.sessions, queue, runner.KindServe, local, api.Failover, api.SessionTriggers, api.SessionConversations, &titling{ask: api.Title, latest: api.LatestTitle, agents: api.TitleAgents}, dec, log)
	if err != nil {
		stopRunners()
		return fail(stderr, err)
	}
	// The loops below are waited for too, so a firing or a delete in
	// progress is finished before the store closes.
	var loops sync.WaitGroup
	defer func() {
		stopRunners()
		<-runners
		loops.Wait()
	}()
	// The reaper of spec 014 ends expired sessions and deletes the ones
	// past their retention, and the minute loop of spec 022 fires the
	// schedules due and sends the held firings, until the process stops.
	loops.Go(func() { every(runCtx, server.ReapInterval, "reap sessions", api.Reap, log) })
	loops.Go(func() { every(runCtx, server.TickInterval, "fire triggers", api.Tick, log) })
	// The identities a crash left archived and undisabled are caught up
	// at start as well as on every reaper pass (spec 018).
	go func() {
		if err := api.Reconcile(runCtx); err != nil {
			log.ErrorContext(runCtx, "reconcile the agents' identities", "err", err)
		}
	}()

	draining := make(chan struct{})
	probes := health.Handler(health.Options{
		Ready:     health.Checks(health.Check{Name: "draining", Run: notDraining(draining)}, health.Check{Name: "store", Run: st.ping}),
		Timeout:   2 * time.Second,
		Version:   version.Version,
		Commit:    version.Commit,
		BuildTime: version.Date,
	})

	public := http.NewServeMux()
	for _, p := range []string{"/livez", "/readyz", "/version"} {
		public.Handle("GET "+p, probes)
	}
	if cfg.BasePath != "" {
		// The build identity is also public below the base path, the one
		// prefix the ingress forwards, so a release check reads it from
		// outside. It takes no token and is the body /version serves.
		public.Handle("GET "+cfg.BasePath+"/version", versionAt(probes))
	}
	public.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, version.String("toposd"))
	})
	// The API answers under its base path, and not_found for every path
	// the patterns above and below do not name.
	public.Handle("/", api.Handler())
	if id.signer != nil {
		jwks := id.signer.JWKS()
		// The key set sits under the public URL, whose path is the base
		// path, beside the API's routes (spec 030).
		public.HandleFunc("GET "+cfg.BasePath+token.JWKSPath, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=300")
			_, _ = w.Write(jwks)
		})
	}

	var lc net.ListenConfig
	publicLn, err := lc.Listen(ctx, "tcp", cfg.PublicAddr)
	if err != nil {
		return fail(stderr, fmt.Errorf("TOPOS_PUBLIC_ADDR: %w", err))
	}
	internalLn, err := lc.Listen(ctx, "tcp", cfg.InternalAddr)
	if err != nil {
		_ = publicLn.Close()
		return fail(stderr, fmt.Errorf("TOPOS_INTERNAL_ADDR: %w", err))
	}
	_, _ = fmt.Fprintf(stdout, "toposd: %s listening public=%s internal=%s store=%s\n",
		version.Version, publicLn.Addr(), internalLn.Addr(), st.name)

	internal := http.NewServeMux()
	internal.Handle("/", probes)
	if len(cfg.RunnerTokens) > 0 {
		ro := runnerapi.Options{Store: st.sessions, Queue: queue, Tokens: cfg.RunnerTokens, Failover: api.Failover, Title: api.Title, Triggers: api.SessionTriggers, Conversations: api.SessionConversations, Log: log}
		if minter != nil {
			ro.Credentials = minter.Credential
		}
		routes, err := runnerapi.New(ro)
		if err != nil {
			return fail(stderr, err)
		}
		internal.Handle(runnerapi.Root+"/", routes.Handler())
		go routes.Reap(runCtx, reapInterval)
	}
	servers := []*http.Server{
		{Handler: traced(public, cfg.BasePath), ReadHeaderTimeout: 10 * time.Second},
		{Handler: traced(internal, ""), ReadHeaderTimeout: 10 * time.Second},
	}
	errc := make(chan error, len(servers))
	for i, ln := range []net.Listener{publicLn, internalLn} {
		go func(s *http.Server, ln net.Listener) {
			if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(servers[i], ln)
	}

	select {
	case <-ctx.Done():
	case err := <-errc:
		return fail(stderr, err)
	}
	// The stop signal has fired, so the shutdown runs on a context that
	// keeps the request's values and outlives its cancellation.
	close(draining)
	stopping := context.WithoutCancel(ctx)
	sleepCtx(stopping, drainDelay)
	shutdownCtx, cancel := context.WithTimeout(stopping, gracePeriod)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdownCtx)
	}
	return 0
}

// bootstrap is otel.Bootstrap, a variable so a test reaches the paths an
// export that fails to start or to flush takes.
var bootstrap = otel.Bootstrap

// telemetry starts the export of traces, metrics and logs (spec 023)
// and returns the process's logger, which writes text to stderr and,
// with OTEL_EXPORTER_OTLP_ENDPOINT set, to the exporter as well; without
// the endpoint nothing is exported. flush sends what is buffered and
// stops the export, on a context that outlives the stop signal.
func telemetry(ctx context.Context, stderr io.Writer) (*slog.Logger, func()) {
	log, shutdown, err := bootstrap(ctx, otel.Config{
		ServiceName: "toposd",
		Version:     version.Version,
		Stdout:      slog.NewTextHandler(stderr, nil),
	})
	if err != nil {
		// The logger writes to stderr either way; the error is the
		// export's alone.
		log.WarnContext(ctx, "telemetry: the log export is not set up", "err", err)
	}
	return log, func() {
		if err := shutdown(context.WithoutCancel(ctx)); err != nil {
			log.WarnContext(ctx, "telemetry: the export did not flush", "err", err)
		}
	}
}

// versionAt serves the answer of the probes' /version at the path it is
// mounted on, so the build identity below the base path is the very body
// the root serves.
func versionAt(probes http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rooted := r.Clone(r.Context())
		rooted.URL.Path, rooted.URL.RawPath = "/version", ""
		probes.ServeHTTP(w, rooted)
	})
}

// probePaths are the probes of spec 002, which a load balancer and the
// kubelet ask every few seconds; they would outnumber every other span.
var probePaths = map[string]bool{"/livez": true, "/readyz": true, "/version": true}

// traced records a span and the request metrics for every request h
// serves but the probes, named by the route its mux matched.
func traced(h http.Handler, base string) http.Handler {
	return otel.Handler(h, "toposd", otel.WithSkip(func(r *http.Request) bool {
		return probePaths[r.URL.Path] || (base != "" && r.URL.Path == base+"/version")
	}))
}

// every runs pass every interval until ctx ends, logging what it could
// not do under what.
func every(ctx context.Context, interval time.Duration, what string, pass func(context.Context) error, log *slog.Logger) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := pass(ctx); err != nil {
				log.ErrorContext(ctx, what, "err", err)
			}
		}
	}
}

// stores are the session store and the object store serve runs on, one
// Postgres or one data directory (spec 014).
type stores struct {
	sessions session.Store
	objects  store.Store
	name     string
	ping     func(context.Context) error
	close    func() error
}

// openStores opens Postgres when TOPOS_DB_URL names it, and the data
// directory otherwise, which one serving toposd holds alone.
func openStores(ctx context.Context, cfg config.Config, log *slog.Logger) (stores, error) {
	blobs, err := blob.Open(cfg.BlobURL, cfg.BlobAccessKey, cfg.BlobSecretKey, &http.Client{Transport: otel.Transport(nil)})
	if err != nil {
		return stores{}, fmt.Errorf("TOPOS_BLOB_URL: %w", err)
	}
	if cfg.DBURL != "" {
		pg, err := postgres.Open(ctx, cfg.DBURL, postgres.Options{PoolDSN: cfg.DBPoolURL, Log: log, Blobs: blobs})
		if err != nil {
			return stores{}, fmt.Errorf("TOPOS_DB_URL: %w", err)
		}
		return stores{sessions: pg, objects: pg, name: "postgres", ping: pg.Ping, close: func() error { pg.Close(); return nil }}, nil
	}
	release, err := storedir.LockServe(cfg.DataDir)
	if err != nil {
		return stores{}, fmt.Errorf("TOPOS_DATA_DIR %s: %w", cfg.DataDir, err)
	}
	sessions, err := sessiondir.OpenWith(ctx, cfg.DataDir, sessiondir.Options{Blobs: blobs})
	if err != nil {
		return stores{}, errors.Join(err, release())
	}
	objects, err := storedir.Open(cfg.DataDir, nil)
	if err != nil {
		return stores{}, errors.Join(err, release())
	}
	ping := func(context.Context) error {
		_, err := os.Stat(cfg.DataDir)
		return err
	}
	return stores{sessions: sessions, objects: objects, name: "dir:" + cfg.DataDir, ping: ping, close: release}, nil
}

// newMinter builds the minter of the sessions' own credentials and the
// identity provider it asks (spec 018); both are nil on a server that
// has neither an identity provider nor session keys.
func newMinter(cfg config.Config, st stores) (*credentials.Minter, *idp.Client, error) {
	if cfg.IdentityURL == "" && cfg.SessionKeysURL == "" {
		return nil, nil, nil
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: otel.Transport(nil)}
	o := credentials.Options{Sessions: st.sessions, Agents: st.objects, ConnectionsAudience: cfg.ConnectionsAudience}
	var ic *idp.Client
	if cfg.IdentityURL != "" {
		var err error
		if ic, err = idp.New(idp.Options{URL: cfg.IdentityURL, ClientID: cfg.IdentityClientID, SecretFile: cfg.IdentitySecretFile, HTTP: client}); err != nil {
			return nil, nil, fmt.Errorf("TOPOS_IDENTITY_URL: %w", err)
		}
		o.Tokens = ic
	}
	if cfg.SessionKeysURL != "" {
		o.Keys = &credentials.KeyRoutes{URL: cfg.SessionKeysURL, Token: cfg.SessionKeysToken, HTTP: client}
	}
	m, err := credentials.New(o)
	if err != nil {
		return nil, nil, err
	}
	return m, ic, nil
}

// workspaces reads the working directories of hosted sessions for the
// API's files route (spec 044): a sandbox with the session's own Cella
// token when the installation mints one, as a drive presents it, and
// with TOPOS_CELLA_TOKEN_FILE's bearer otherwise; a host session's
// directory when TOPOS_HOST_SESSIONS is on.
func workspaces(cfg config.Config, minter *credentials.Minter) func(context.Context, session.Session) (machine.FileReader, error) {
	o := hosted.WorkspaceOptions{CellaURL: cfg.CellaURL, CellaInsecure: cfg.CellaInsecure}
	if cfg.CellaTokenFile != "" {
		o.CellaToken = client.TokenFile(cfg.CellaTokenFile)
	}
	if minter != nil {
		// A read holds no lease; the tag names the API among the holders
		// of a session's credentials.
		o.Mint = func(ctx context.Context, id, audience, workload string) (runner.Credential, error) {
			return minter.Credential(ctx, id, "api", audience, workload)
		}
	}
	if cfg.HostSessions {
		o.DataDir = cfg.DataDir
	}
	return hosted.Workspaces(o)
}

// files opens a session's folder of the files store for the API (spec
// 068), nil when TOPOS_FILES_AUDIENCE is unset: written with the session's
// own token for that audience, as the API's holder, and read with the
// host client's own token for it, so a session that ended stays readable.
// A message's sources are read with the session's own token too (spec
// 079). Configuration requires the identity provider beside the audience.
func files(cfg config.Config, minter *credentials.Minter, identities *idp.Client) *server.Files {
	if cfg.FilesAudience == "" || minter == nil || identities == nil {
		return nil
	}
	open := func(token filestore.Token) func(context.Context, session.Session) (harness.Files, error) {
		return func(_ context.Context, s session.Session) (harness.Files, error) {
			if s.Folder == nil {
				return nil, fmt.Errorf("session %s names no folder", s.ID)
			}
			return filestore.New(*s.Folder, token, otel.HTTPClient())
		}
	}
	return &server.Files{
		Write: func(ctx context.Context, s session.Session) (harness.Files, error) {
			return open(func(ctx context.Context) (string, error) {
				c, err := minter.Credential(ctx, s.ID, "api", cfg.FilesAudience, runner.WorkloadSession)
				return c.Value, err
			})(ctx, s)
		},
		Read: open(func(ctx context.Context) (string, error) {
			t, err := identities.ServiceToken(ctx, cfg.FilesAudience)
			return t.Value, err
		}),
		// A message's sources are read with the session's token of the
		// source workload for the files audience, which only this server
		// holds, the authorizer deciding each read as the person who
		// started the session, and never with the sender's (spec 079). A
		// fork's is asked before the fork is stored, so it is minted from
		// the session as the send holds it.
		Token: func(ctx context.Context, s session.Session) (string, error) {
			c, err := minter.SourceToken(ctx, s, cfg.FilesAudience)
			return c.Value, err
		},
		Source: func(ctx context.Context, root, token string, src session.AttachmentSource, max int64) (*filestore.Source, error) {
			return filestore.ReadSource(ctx, otel.HTTPClient(), root, token, src, max)
		},
		// A source past a short text waits on disk while its send is
		// checked, under the data directory, the one a read-only root
		// leaves writable (spec 081).
		Spool: filepath.Join(cfg.DataDir, "spool"),
	}
}

// reapInterval is how often serve frees the claims of remote runners
// that stopped renewing them.
var reapInterval = 5 * time.Second

// titlePassDelay and titlePassInterval are the pause before the pass
// that names the sessions an agent ran before and the pause after each
// session it asked about (spec 083).
var (
	titlePassDelay    = runner.TitlePassDelay
	titlePassInterval = runner.TitlePassInterval
)

// titling is what serve's own runners name sessions with (spec 083): the
// server's question session.title, its reading of an agent's latest
// spec.title, and the agents whose latest version sets it, whose
// sessions the pass at start names.
type titling struct {
	ask    func(ctx context.Context, id, asked string) (session.ModelRef, error)
	latest func(ctx context.Context, agentID string) (*v1.Title, error)
	agents func(ctx context.Context) ([]string, error)
}

// titlePass names the sessions the agents that set spec.title ran before,
// once, titlePassDelay after the runners start, and logs how it ended.
func titlePass(ctx context.Context, r *runner.Runner, t *titling, log *slog.Logger) {
	if sleepCtx(ctx, titlePassDelay); ctx.Err() != nil {
		return
	}
	agents, err := t.agents(ctx)
	switch {
	case ctx.Err() != nil:
		return
	case err != nil:
		log.ErrorContext(ctx, "title pass: the agents could not be listed", "err", err)
		return
	}
	// A pass the process's stop ends logs how far it came, and no error.
	c, err := r.TitlePass(ctx, agents, titlePassInterval)
	switch {
	case ctx.Err() != nil:
		log.InfoContext(ctx, "title pass: stopped with the process", "agents", len(agents), "named", c.Named, "kept", c.Kept, "skipped", c.Skipped, "failed", c.Failed)
		return
	case err != nil:
		log.ErrorContext(ctx, "title pass: stopped", "named", c.Named, "kept", c.Kept, "skipped", c.Skipped, "failed", c.Failed, "err", err)
		return
	}
	log.InfoContext(ctx, "title pass", "agents", len(agents), "named", c.Named, "kept", c.Kept, "skipped", c.Skipped, "failed", c.Failed)
}

// decider is the installation's decision service, TOPOS_DECISIONS_URL
// (specs 037 and 099), or nil, which decides by the rules alone. It keys
// each call by the organization TOPOS_DECISIONS_ORG names (spec 100). A
// server with an identity provider asks it with its own token for
// TOPOS_DECISIONS_AUDIENCE, renewed before it expires; any other process
// sends the fixed bearer TOPOS_DECISIONS_TOKEN. A failure the decider
// recovered from, a call that waited for a person or a record not sent,
// is logged.
func decider(cfg config.Config, identities *idp.Client, log *slog.Logger) (harness.Decider, error) {
	if cfg.DecisionsURL == "" {
		return nil, nil
	}
	mode, err := decisions.ParseMode(cmp.Or(cfg.DecisionsMode, string(decisions.ModeDecide)))
	if err != nil {
		return nil, fmt.Errorf("TOPOS_DECISIONS_MODE: %w", err)
	}
	org, err := decisions.ParseOrgSource(cmp.Or(cfg.DecisionsOrg, string(decisions.OrgInitiator)))
	if err != nil {
		return nil, fmt.Errorf("TOPOS_DECISIONS_ORG: %w", err)
	}
	loosen, err := decisions.ParseLoosen(cmp.Or(cfg.DecisionsLoosen, string(decisions.LoosenCovered)))
	if err != nil {
		return nil, fmt.Errorf("TOPOS_DECISIONS_LOOSEN: %w", err)
	}
	o := decisions.Options{URL: cfg.DecisionsURL, Client: otel.HTTPClient(), Mode: mode, Org: org, Loosen: loosen, Report: func(err error) {
		log.Warn("decision service", "err", err)
	}}
	if identities != nil && cfg.DecisionsAudience != "" {
		o.Tokens = func(ctx context.Context) (string, error) {
			t, err := identities.ServiceToken(ctx, cfg.DecisionsAudience)
			return t.Value, err
		}
	} else {
		o.Token = cfg.DecisionsToken
	}
	d, err := decisions.New(o)
	if err != nil {
		return nil, fmt.Errorf("TOPOS_DECISIONS_URL: %w", err)
	}
	return d, nil
}

// startRunners starts the runners that drive hosted sessions,
// TOPOS_RUNNER_CAPACITY of them at once, claiming from queue and running
// over st, and returns a channel closed once they have stopped with ctx.
// A capacity of zero runs none. With TOPOS_HOST_SESSIONS=on the host
// sandbox is checked first, and a sandbox that does not run or does not
// confine stops the start. failover is the server's question of which
// model a turn continues on when its model cannot serve (spec 051), nil
// in a runner process, whose leases ask it over the internal listener;
// triggers is the server's reach to its triggers for a session's trigger
// tool (spec 086), nil in a runner process for the same reason;
// conversations is its reach to a session's folders of conversations
// (spec 094), nil in a runner process as well; titles is
// how serve's runners name sessions, nil in a runner process,
// and where it is set the runners also name, once, the sessions an agent
// ran before (spec 083).
func startRunners(ctx context.Context, cfg config.Config, getenv config.Getenv, doors models.Doors, st session.Store, queue runner.Claimer, kind string, creds func(string, session.Lease) runner.Credentials, failover func(context.Context, string, session.ModelRef, session.ModelRef, string, string) (session.ModelRef, error), triggers func(string) runner.Triggers, conversations func(string) memory.Conversations, titles *titling, decider harness.Decider, log *slog.Logger) (<-chan struct{}, error) {
	done := make(chan struct{})
	if cfg.RunnerCapacity == 0 {
		close(done)
		return done, nil
	}
	// The runners reach each door under TOPOS_MODELS_URL itself, which
	// may be an address inside the installation's network, and a sandbox
	// reaches Lux at the root Lux published its doors under, since a
	// sandbox leaves only through Cella's egress gateway, toward public
	// hosts.
	cella := hosted.Cella(hosted.CellaOptions{})
	if cfg.CellaURL != "" {
		helpers, err := hosted.ReadHelpers(cfg.MachineHelpers)
		if err != nil {
			return nil, fmt.Errorf("TOPOS_MACHINE_HELPERS: %w", err)
		}
		co := hosted.CellaOptions{URL: cfg.CellaURL, Insecure: cfg.CellaInsecure, Helpers: helpers, Dir: cfg.MachineDir, ModelsURL: cmp.Or(doors.Root(), cfg.ModelsURL), OrigoURL: cfg.OrigoURL, Labels: cfg.CellaLabels, Log: log,
			ConnectionsURL: cfg.ConnectionsURL, ConnectionsAudience: cfg.ConnectionsAudience}
		if cfg.CellaTokenFile != "" {
			co.Token = client.TokenFile(cfg.CellaTokenFile)
		}
		if cfg.OrigoTokenFile != "" {
			co.OrigoToken = client.TokenFile(cfg.OrigoTokenFile)
		}
		cella = hosted.Cella(co)
	}
	var onHost hosted.Machines
	if cfg.HostSessions {
		var err error
		if onHost, err = hostSessions(ctx, cfg, getenv); err != nil {
			return nil, fmt.Errorf("TOPOS_HOST_SESSIONS: %w", err)
		}
	}
	machines := hosted.ByKind(cella, onHost)
	// The app host a session publishes to (spec 043), reached by the
	// runner with the session's own token.
	apps := publish.Options{URL: cfg.AppsURL, Audience: cfg.AppsAudience, GitURL: cfg.OrigoURL}
	h, err := hosted.Harness(hosted.Options{Store: st, ModelsURL: cfg.ModelsURL, ModelsKey: cfg.ModelsKey, Doors: doors.Under(cfg.ModelsURL), Machines: machines, SearchURL: cfg.SearchURL, SearchKey: cfg.SearchKey, Publish: apps, FilesAudience: cfg.FilesAudience, ParsingURL: cfg.ParsingURL, Decider: decider, Log: log,
		Denials: session.DenialLimits{Consecutive: cfg.DenialsConsecutive, Total: cfg.DenialsTotal}, GitHost: cfg.OrigoURL})
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	// A session that works in a repository on the git host keeps its
	// checkpoints there, so a fork restores its files after the sandbox
	// is gone (spec 035).
	ro := runner.Options{Store: st, Harness: h, ID: fmt.Sprintf("%s-%s-%d", kind, host, os.Getpid()), Kind: kind, Credentials: creds, Failover: failover, Triggers: triggers, Conversations: conversations, CheckpointHost: cfg.OrigoURL, Log: log}
	if titles != nil {
		ro.Title, ro.LatestTitle = titles.ask, titles.latest
	}
	// An app's checkout starts at the commit the app host serves it at
	// (spec 058).
	if apps.Configured() {
		ro.Apps = publish.Served(apps)
	}
	r, err := runner.New(ro)
	if err != nil {
		return nil, err
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		report := runnerReport(ctx, log)
		if err := r.Serve(ctx, queue, cfg.RunnerCapacity, report); err != nil {
			report("", err)
		}
	})
	if titles != nil && titles.agents != nil {
		wg.Go(func() { titlePass(ctx, r, titles, log) })
	}
	go func() {
		defer close(done)
		wg.Wait()
	}()
	return done, nil
}

// discoverDoors reads the family doors TOPOS_MODELS_URL names when it
// is a Lux root, whose discovery document names each family's door; a
// URL that does not answer stops the start, as an issuer that does not
// answer does. The root the doors are published under is the host every
// sandbox's Lux key is scoped to, so a connection service on that host
// stops the start too: every sandbox's create would be refused (spec 069).
func discoverDoors(ctx context.Context, cfg config.Config) (models.Doors, error) {
	doors, err := dialect.Discover(ctx, &http.Client{Timeout: 10 * time.Second, Transport: otel.Transport(nil)}, cfg.ModelsURL)
	if err != nil {
		return nil, fmt.Errorf("TOPOS_MODELS_URL: %w", err)
	}
	if err := cfg.CheckModelsRoot(doors.Root()); err != nil {
		return nil, err
	}
	return doors, nil
}

// runnerRole is the runner role (spec 016): it claims hosted sessions
// from a toposd's internal listener and runs them, and serves only the
// probes. Every connection is its own; toposd never dials it.
func runnerRole(ctx context.Context, args []string, getenv config.Getenv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("toposd runner", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.Load(config.RoleRunner, getenv)
	if err != nil {
		return fail(stderr, err)
	}
	log, flush := telemetry(ctx, stderr)
	defer flush()
	client, err := runnerrole.New(cfg.InternalURL, cfg.RunnerTokens[0], &http.Client{Transport: otel.Transport(nil)})
	if err != nil {
		return fail(stderr, err)
	}
	client.SetLog(log)
	draining := make(chan struct{})
	probes := health.Handler(health.Options{
		Ready:   health.Checks(health.Check{Name: "draining", Run: notDraining(draining)}),
		Timeout: 2 * time.Second, Version: version.Version, Commit: version.Commit, BuildTime: version.Date,
	})
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.InternalAddr)
	if err != nil {
		return fail(stderr, fmt.Errorf("TOPOS_INTERNAL_ADDR: %w", err))
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	// A claim's lease reaches its session's credentials over the token
	// route itself, so the runner role builds none.
	doors, err := discoverDoors(ctx, cfg)
	if err != nil {
		return fail(stderr, errors.Join(err, ln.Close()))
	}
	dec, err := decider(cfg, nil, log)
	if err != nil {
		return fail(stderr, errors.Join(err, ln.Close()))
	}
	runners, err := startRunners(runCtx, cfg, getenv, doors, client, client, runner.KindRunner, nil, nil, nil, nil, nil, dec, log)
	if err != nil {
		return fail(stderr, errors.Join(err, ln.Close()))
	}
	srv := &http.Server{Handler: probes, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	_, _ = fmt.Fprintf(stdout, "toposd: %s runner claiming from %s internal=%s\n", version.Version, cfg.InternalURL, ln.Addr())
	code := 0
	select {
	case <-ctx.Done():
	case err := <-errc:
		code = fail(stderr, err)
	}
	close(draining)
	stop()
	<-runners
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gracePeriod)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && code == 0 {
		code = fail(stderr, err)
	}
	return code
}

// identity is what the API asks through (spec 006): the verifier, the
// guard over the installation's authorizer or the owner policy, and the
// local issuer when TOPOS_LOCAL_ISSUER_KEY is set.
type identity struct {
	verifier *auth.Verifier
	guard    auth.Guard
	signer   *token.Signer
}

// newIdentity builds the identity of a serving toposd. Every listed
// issuer's key set is read here, so an issuer that does not answer stops
// the start.
func newIdentity(ctx context.Context, cfg config.Config) (identity, error) {
	var id identity
	client := &http.Client{Timeout: 10 * time.Second, Transport: otel.Transport(nil)}
	o := auth.Options{Issuers: cfg.OIDCIssuers, Audiences: cfg.OIDCAudiences, HTTP: client}
	if cfg.LocalIssuerKey != "" {
		s, err := token.New(cfg.PublicURL, cfg.LocalIssuerKey, nil)
		if err != nil {
			return identity{}, err
		}
		id.signer = s
		o.LocalIssuer, o.LocalKeys = s.Issuer(), []jwt.LocalKey{s.LocalKey()}
	}
	v, err := auth.NewVerifier(ctx, o)
	if err != nil {
		return identity{}, err
	}
	a, err := auth.NewAuthorizer(auth.AuthorizerOptions{URL: cfg.AuthorizerURL, Token: cfg.AuthorizerToken, Admins: cfg.AdminSubjects, HTTP: client})
	if err != nil {
		return identity{}, fmt.Errorf("TOPOS_AUTHORIZER_URL: %w", err)
	}
	id.verifier, id.guard = v, auth.Guard{Authorizer: a}
	return id, nil
}

// signToken is the token role: it signs one token with the local
// issuer's key and prints it, and opens no store.
func signToken(args []string, getenv config.Getenv, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("toposd token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	subject := fs.String("subject", "admin", "the sub claim")
	ttl := fs.Duration("ttl", time.Hour, "the lifetime, at most 24h")
	audience := fs.String("audience", "", "the aud claim; the first of TOPOS_OIDC_AUDIENCE when empty")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "toposd: token takes no argument, got %q\n", fs.Args())
		return 2
	}
	cfg, err := config.Load(config.RoleToken, getenv)
	if err != nil {
		return fail(stderr, err)
	}
	s, err := token.New(cfg.PublicURL, cfg.LocalIssuerKey, nil)
	if err != nil {
		return fail(stderr, err)
	}
	aud := *audience
	if aud == "" {
		aud = cfg.OIDCAudiences[0]
	}
	raw, err := s.Sign(*subject, aud, *ttl)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "toposd: token: %v\n", err)
		return 2
	}
	_, _ = fmt.Fprintln(stdout, raw)
	return 0
}

// fail writes the one line an operator reads on a start-up or runtime
// failure and returns exit code 1.
func fail(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "toposd: %v\n", err)
	return 1
}

// notDraining fails readiness once shutdown has begun, so a load balancer
// stops routing before the servers close.
func notDraining(draining <-chan struct{}) func(context.Context) error {
	return func(context.Context) error {
		select {
		case <-draining:
			return errors.New("shutting down")
		default:
			return nil
		}
	}
}

// sleepCtx waits d or until ctx ends, whichever is first.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// runnerReport is how the runner's failures reach the log: one error line
// per failure, naming the session it was serving, "" for the runner's own.
func runnerReport(ctx context.Context, log *slog.Logger) func(string, error) {
	return func(id string, err error) { log.ErrorContext(ctx, "runner", "session", id, "err", err) }
}
