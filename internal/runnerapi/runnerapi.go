// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package runnerapi is the runner protocol of spec 016 on toposd's
// internal listener: the routes a runner process claims sessions, keeps
// their leases and writes their logs through, and the wire types both
// ends share. toposd never dials a runner; every connection is the
// runner's.
package runnerapi

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"latere.ai/x/pkg/bearer"
	"latere.ai/x/pkg/httpjson"

	"latere.ai/x/topos/harness"
	"latere.ai/x/topos/memory"
	"latere.ai/x/topos/runner"
	"latere.ai/x/topos/session"
)

// Root is the path the routes answer under.
const Root = "/internal/v1"

// Bounds of spec 016.
const (
	DefaultTTL   = 60 * time.Second
	MaxClaimWait = 20 * time.Second
	maxBody      = 8 << 20
	// maxBlob bounds the body of a blob a runner stores, which is sent
	// whole: the largest is a file an answer links (spec 064).
	maxBlob = max(maxBody, harness.MaxKeptFileBytes)
)

// The error codes of the runner protocol.
const (
	CodeLeaseLost          = "lease_lost"
	CodeRunnerUnauthorized = "runner_unauthorized"
	CodeSequenceConflict   = "sequence_conflict"
	CodeNotFound           = "not_found"
	CodeInvalidRequest     = "invalid_request"
	CodeInternal           = "internal"
	// CodeNotMinted is an installation that mints nothing for the
	// audience asked; the runner uses its own credential (spec 018).
	CodeNotMinted = "not_minted"
	// CodeCredentialRefused is a credential the minter could not have:
	// details.code names the setup code the runner closes the turn with.
	CodeCredentialRefused = "credential_refused"
	// CodeNoFailover is a failover question the server could not answer
	// with a model (spec 051): the authorizer denied it or could not be
	// asked, or the model it named is not one the installation runs. The
	// message says which; the runner ends the turn where it is.
	CodeNoFailover = "no_failover"
	// CodeNoTitle is a title question the server did not allow (spec
	// 083): the authorizer denied it or could not be asked, or the server
	// asks none. The message says which; the session keeps its title.
	CodeNoTitle = "no_title"
	// CodeTriggerRefused is a trigger question of the trigger tool the
	// server answered no (spec 086): details.code names the authorizer's
	// reason or the API's error code, and the message is the detail.
	CodeTriggerRefused = "trigger_refused"
	// CodeConversationsRefused is a list of a folder of conversations the
	// authorizer refused (spec 094): details.code names the API's code,
	// details.reason the authorizer's reason, and the message is the
	// sentence the model reads.
	CodeConversationsRefused = "conversations_refused"
)

// ClaimRequest asks for sessions to run.
type ClaimRequest struct {
	Runner   string `json:"runner"`
	Capacity int    `json:"capacity"`
	// Wait is how long the claim may wait for work, a Go duration, at
	// most MaxClaimWait.
	Wait string `json:"wait,omitempty"`
}

// Claimed is one session a claim handed out.
type Claimed struct {
	SessionID  string    `json:"session_id"`
	Generation int64     `json:"generation"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// LeaseRequest names the lease a renew or a release is about.
type LeaseRequest struct {
	Generation int64 `json:"generation"`
}

// Renewed is a renewed lease.
type Renewed struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// AppendRequest is one batch a runner appends under its lease.
type AppendRequest struct {
	Generation int64           `json:"generation"`
	AfterSeq   uint64          `json:"after_seq"`
	Events     []session.Event `json:"events"`
}

// TokenRequest asks for one credential of the session under the lease:
// a token for the audience, or the session's Lux key for the audience
// lux, for the runner's own calls or the session's sandbox.
type TokenRequest struct {
	Generation int64  `json:"generation"`
	Audience   string `json:"audience"`
	Workload   string `json:"workload"`
}

// Token is one credential and when it expires. It is held in memory and
// never appended.
type Token struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// FailoverRequest asks, under the lease, which model the session's turn
// continues on when Failed could not serve now, or its provider rejected
// the request (spec 051), or it wrote a tool call as text (spec 062):
// Failed is the model the turn runs with the routed name it was picked
// for, or one an earlier answer of the turn named that could not be
// connected, and Standing, set only when it is another model than Failed,
// the model the turn runs; Reason is harness.FailedRejected for a request
// the provider rejected, harness.FailedToolAsText for a model that wrote
// a tool call as text, absent otherwise; Detail is the developer detail
// of the failure. A request with no Standing stands on Failed, so a
// server before Standing reads every request but one that passes a model
// over. A server before a Reason refuses a request that carries it as
// invalid_request, and the turn ends as it would with no move: with the
// model's error for a rejected request, with its answer for a call
// written as text.
type FailoverRequest struct {
	Generation int64             `json:"generation"`
	Standing   *session.ModelRef `json:"standing,omitzero"`
	Failed     session.ModelRef  `json:"failed"`
	Reason     string            `json:"reason,omitempty"`
	Detail     string            `json:"detail,omitempty"`
}

// FailoverAnswer is the model the turn continues on: the failed one when
// nothing moves.
type FailoverAnswer struct {
	Model session.ModelRef `json:"model"`
}

// TitleRequest asks, under the lease, whether the session may be named
// now (spec 083): Asked is the name its title request asks for.
type TitleRequest struct {
	Generation int64  `json:"generation"`
	Asked      string `json:"asked"`
}

// TitleAnswer is the model the allow names for the title request, with
// the route it names beside it, empty when it names none.
type TitleAnswer struct {
	Model session.ModelRef `json:"model"`
}

// TriggersRequest is a question of a session's trigger or wake tool under
// the lease (spec 086): a list names nothing, a check and an apply a
// proposal, a wake's set the wake, and its cancel the call's id.
type TriggersRequest struct {
	Generation int64            `json:"generation"`
	Proposal   *runner.Proposal `json:"proposal,omitzero"`
	Wake       *runner.Wake     `json:"wake,omitzero"`
	ToolUseID  string           `json:"tool_use_id,omitempty"`
}

// TriggersAnswer answers a list with the session initiator's triggers of
// its agent, an apply and a wake's set with the trigger applied, and a
// wake's cancel with the id of the trigger it deleted, empty for none; a
// check answers nothing.
type TriggersAnswer struct {
	Triggers []runner.ListedTrigger `json:"triggers,omitempty"`
	Trigger  *runner.ListedTrigger  `json:"trigger,omitzero"`
	Canceled string                 `json:"canceled,omitempty"`
}

// ConversationsRequest is a read of a session's folder of conversations
// under the lease (spec 094): a list names the folder, a read the folder
// and the file.
type ConversationsRequest struct {
	Generation int64  `json:"generation"`
	Folder     string `json:"folder"`
	File       string `json:"file,omitempty"`
}

// ConversationsAnswer answers a list with the folder's files and whether
// its scope held more, and a read with the file and its text.
type ConversationsAnswer struct {
	Files []memory.ConversationFile `json:"files,omitempty"`
	More  bool                      `json:"more,omitzero"`
	File  *memory.ConversationFile  `json:"file,omitzero"`
	Text  string                    `json:"text,omitempty"`
}

// The reads of a folder of conversations, the last segment of their
// route.
const (
	ConversationsList = "list"
	ConversationsRead = "read"
)

// Appended is the log's last sequence after an append.
type Appended struct {
	LastSeq uint64 `json:"last_seq"`
}

// DeltasRequest carries live deltas of the sessions a runner holds
// (spec 016), in the order the runner published them. Deltas are best
// effort: the server publishes each one whose generation is its
// session's live claim and drops the rest, and answers 204 either way.
type DeltasRequest struct {
	Deltas []RunnerDelta `json:"deltas"`
}

// RunnerDelta is one live delta of a session, under the claim of its
// generation.
type RunnerDelta struct {
	SessionID  string        `json:"session_id"`
	Generation int64         `json:"generation"`
	Delta      session.Delta `json:"delta"`
}

// Options configure the server side.
type Options struct {
	Store session.Store
	// Queue hands out the sessions with work; the same queue serve's own
	// runners claim from.
	Queue runner.Claimer
	// Tokens are TOPOS_RUNNER_TOKEN's bearers; every one is accepted.
	Tokens []string
	// TTL is how long a claim holds without a renew; DefaultTTL when
	// zero.
	TTL time.Duration
	// Credentials answers the session's credential for audience and
	// workload to the lease named lease (spec 018), which the route has
	// checked the runner holds; nil mints nothing.
	Credentials func(ctx context.Context, id, lease, audience, workload string) (runner.Credential, error)
	// Failover answers which model the session id's turn continues on
	// when failed could not serve now, or its provider rejected the
	// request (spec 051), standing the model the turn runs, reason and
	// detail as harness.Config.Failover says, to a lease the route has
	// checked the runner holds: toposd's question to its authorizer. Nil
	// names none, so nothing moves.
	Failover func(ctx context.Context, id string, standing, failed session.ModelRef, reason, detail string) (session.ModelRef, error)
	// Title answers whether the session id may be named now, asked the
	// name its title request asks for (spec 083), to a lease the route has
	// checked the runner holds: toposd's question session.title. Nil
	// allows none.
	Title func(ctx context.Context, id, asked string) (session.ModelRef, error)
	// Triggers is the session id's reach to the triggers the server keeps
	// (spec 086), to a lease the route has checked the runner holds:
	// toposd's own. Nil answers every question of the trigger tool
	// trigger_refused.
	Triggers func(id string) runner.Triggers
	// Conversations is the session id's reach to its folders of
	// conversations (spec 094), to a lease the route has checked the
	// runner holds: toposd's own. Nil answers every read of such a folder
	// as a folder that is not there.
	Conversations func(id string) memory.Conversations
	Now           func() time.Time
	Log           *slog.Logger
}

// Server holds the claims of remote runners. A claim holds the store's
// lease on the session for as long as its runner renews it: the store's
// own lease may renew itself, so the claim's expiry here is what a
// runner that went away loses.
type Server struct {
	o      Options
	mu     sync.Mutex
	claims map[string]*claim
	gen    int64
}

type claim struct {
	runner  string
	gen     int64
	lease   session.Lease
	expires time.Time
}

// New builds the server side.
func New(o Options) (*Server, error) {
	switch {
	case o.Store == nil || o.Queue == nil:
		return nil, errors.New("runnerapi: a store and a queue are required")
	case len(o.Tokens) == 0:
		return nil, errors.New("runnerapi: no runner token")
	}
	if o.TTL <= 0 {
		o.TTL = DefaultTTL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Server{o: o, claims: map[string]*claim{}}, nil
}

// Handler serves the routes under Root.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	bounded := func(pattern string, limit int64, h func(w http.ResponseWriter, r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			tok, ok := bearer.FromRequest(r)
			if !ok || !s.accepts(tok) {
				write(w, CodeRunnerUnauthorized, http.StatusUnauthorized, "no bearer, or one TOPOS_RUNNER_TOKEN does not name")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if err := h(w, r); err != nil && !errors.Is(err, errHungUp) {
				s.fail(w, r, err)
			}
		})
	}
	route := func(pattern string, h func(w http.ResponseWriter, r *http.Request) error) {
		bounded(pattern, maxBody, h)
	}
	route("POST "+Root+"/claims", s.claim)
	route("POST "+Root+"/leases/{session}/renew", s.renew)
	route("POST "+Root+"/leases/{session}/release", s.release)
	route("POST "+Root+"/leases/{session}/tokens", s.tokens)
	route("POST "+Root+"/leases/{session}/failover", s.failover)
	route("POST "+Root+"/leases/{session}/title", s.title)
	route("POST "+Root+"/leases/{session}/triggers/{action}", s.triggers)
	route("POST "+Root+"/leases/{session}/conversations/{action}", s.conversations)
	route("POST "+Root+"/sessions/{session}/events", s.append)
	route("GET "+Root+"/sessions/{session}", s.get)
	route("GET "+Root+"/sessions/{session}/events", s.events)
	route("GET "+Root+"/sessions/{session}/stream", s.stream)
	route("POST "+Root+"/deltas", s.deltas)
	bounded("PUT "+Root+"/sessions/{session}/blobs/{digest}", maxBlob, s.putBlob)
	route("GET "+Root+"/sessions/{session}/blobs/{digest}", s.blob)
	return mux
}

func (s *Server) accepts(tok string) bool {
	for _, t := range s.o.Tokens {
		if bearer.Equal(tok, t) {
			return true
		}
	}
	return false
}

// Reap releases, every interval until ctx ends, the claims whose runner
// stopped renewing them, so their sessions are claimable again. It
// releases every claim when ctx ends.
func (s *Server) Reap(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.releaseAll(func(*claim) bool { return true })
			return
		case <-t.C:
			now := s.o.Now()
			s.releaseAll(func(c *claim) bool { return now.After(c.expires) })
		}
	}
}

func (s *Server) releaseAll(expired func(*claim) bool) {
	s.mu.Lock()
	var gone []*claim
	for id, c := range s.claims {
		if expired(c) {
			gone = append(gone, c)
			delete(s.claims, id)
		}
	}
	s.mu.Unlock()
	for _, c := range gone {
		if err := c.lease.Release(); err != nil {
			s.o.Log.Error("release an expired claim", "err", err)
		}
	}
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request) error {
	var req ClaimRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Runner == "" || req.Capacity < 1 {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a claim names its runner and a capacity of at least one"}
	}
	var wait time.Duration
	if req.Wait != "" {
		d, err := time.ParseDuration(req.Wait)
		if err != nil || d < 0 {
			return &wireError{CodeInvalidRequest, http.StatusBadRequest, "wait is not a duration"}
		}
		wait = min(d, MaxClaimWait)
	}
	got, err := s.o.Queue.Claim(r.Context(), session.Holder{Runner: req.Runner, AcquiredAt: s.o.Now()}, req.Capacity, wait)
	if err != nil {
		return err
	}
	// A runner that hung up while the queue took its sessions reads no
	// answer, so nothing would renew or release their leases and the
	// sessions would wait for the reaper to find the claims expired. The
	// leases go back now instead.
	if r.Context().Err() != nil {
		s.giveBack(got)
		return errHungUp
	}
	out := make([]Claimed, 0, len(got))
	s.mu.Lock()
	for _, c := range got {
		s.gen++
		cl := &claim{runner: req.Runner, gen: s.gen, lease: c.Lease, expires: s.o.Now().Add(s.o.TTL)}
		s.claims[c.ID] = cl
		out = append(out, Claimed{SessionID: c.ID, Generation: cl.gen, ExpiresAt: cl.expires.UTC()})
	}
	s.mu.Unlock()
	return reply(w, http.StatusOK, out)
}

// giveBack releases the leases of claims no runner received.
func (s *Server) giveBack(claims []runner.Claim) {
	for _, c := range claims {
		if err := c.Lease.Release(); err != nil {
			s.o.Log.Error("release a claim its runner hung up on", "session", c.ID, "err", err)
		}
	}
}

// held is the live claim of a session at gen, or lease_lost.
func (s *Server) held(id string, gen int64) (*claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.claims[id]
	if !ok || c.gen != gen || s.o.Now().After(c.expires) {
		return nil, &wireError{CodeLeaseLost, http.StatusConflict, "the generation is not the session's current one"}
	}
	return c, nil
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request) error {
	var req LeaseRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	c, err := s.held(r.PathValue("session"), req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(r.PathValue("session"), c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	// Only a lease the store refuses has ended. After any other failure the
	// store may still hold it, and renew it by itself, so the claim stays:
	// the runner renews again, and a claim it no longer renews expires and
	// is released.
	if err := c.lease.Renew(r.Context()); errors.Is(err, session.ErrLocked) {
		s.drop(r.PathValue("session"), c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	} else if err != nil {
		return err
	}
	s.mu.Lock()
	c.expires = s.o.Now().Add(s.o.TTL)
	exp := c.expires
	s.mu.Unlock()
	return reply(w, http.StatusOK, Renewed{ExpiresAt: exp.UTC()})
}

// drop forgets a claim whose lease ended.
func (s *Server) drop(id string, c *claim) {
	s.mu.Lock()
	if s.claims[id] == c {
		delete(s.claims, id)
	}
	s.mu.Unlock()
}

func (s *Server) release(w http.ResponseWriter, r *http.Request) error {
	var req LeaseRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	s.drop(id, c)
	if err := c.lease.Release(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// tokens answers one of the session's credentials to the runner that
// holds its lease at the current generation, and to no other: a stale
// generation, an expired claim or a store lease that ended is lease_lost
// before anything is minted.
func (s *Server) tokens(w http.ResponseWriter, r *http.Request) error {
	var req TokenRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Audience == "" || (req.Workload != runner.WorkloadSession && req.Workload != runner.WorkloadSandbox) {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a token request names an audience and a workload of session or sandbox"}
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(id, c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	if s.o.Credentials == nil {
		return &wireError{CodeNotMinted, http.StatusNotFound, "this installation mints no credential for " + req.Audience}
	}
	cred, err := s.o.Credentials(r.Context(), id, "claim:"+strconv.FormatInt(c.gen, 10), req.Audience, req.Workload)
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, Token{Token: cred.Value, ExpiresAt: cred.ExpiresAt.UTC()})
}

// failover answers a runner's failover question under its lease (spec
// 051) with the model the turn continues on, the one it stands on when the
// server names none.
func (s *Server) failover(w http.ResponseWriter, r *http.Request) error {
	var req FailoverRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Failed.Name == "" {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a failover request names the failed model"}
	}
	if req.Reason != "" && req.Reason != harness.FailedRejected && req.Reason != harness.FailedToolAsText {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, fmt.Sprintf("a failover request's reason is %q, %q or absent", harness.FailedRejected, harness.FailedToolAsText)}
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(id, c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	standing := req.Failed
	if req.Standing != nil {
		standing = *req.Standing
	}
	if s.o.Failover == nil {
		return reply(w, http.StatusOK, FailoverAnswer{Model: standing})
	}
	next, err := s.o.Failover(r.Context(), id, standing, req.Failed, req.Reason, req.Detail)
	if err != nil {
		return &wireError{CodeNoFailover, http.StatusBadGateway, err.Error()}
	}
	return reply(w, http.StatusOK, FailoverAnswer{Model: next})
}

// title answers a runner's title question under its lease (spec 083)
// with the model the allow names, or why the session is not named.
func (s *Server) title(w http.ResponseWriter, r *http.Request) error {
	var req TitleRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Asked == "" {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a title request names the model it asks for"}
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(id, c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	if s.o.Title == nil {
		return &wireError{CodeNoTitle, http.StatusForbidden, "this server asks no title question"}
	}
	m, err := s.o.Title(r.Context(), id, req.Asked)
	if err != nil {
		return &wireError{CodeNoTitle, http.StatusForbidden, err.Error()}
	}
	return reply(w, http.StatusOK, TitleAnswer{Model: m})
}

// The actions of the trigger and wake tools' route: the paths' last
// segment.
const (
	TriggersList  = "list"
	TriggersCheck = "check"
	TriggersApply = "apply"
	TriggersWake  = "wake"
	TriggersUnset = "unwake"
)

// triggers answers a question of a session's trigger or wake tool under
// its lease (spec 086): a list, the check of a proposal before it is
// held, its apply, and a wake's set and cancel.
func (s *Server) triggers(w http.ResponseWriter, r *http.Request) error {
	var req TriggersRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	action := r.PathValue("action")
	proposal := action == TriggersCheck || action == TriggersApply
	switch {
	case !proposal && action != TriggersList && action != TriggersWake && action != TriggersUnset:
		return &wireError{CodeNotFound, http.StatusNotFound, fmt.Sprintf("the trigger and wake tools ask %s, %s, %s, %s or %s, not %q", TriggersList, TriggersCheck, TriggersApply, TriggersWake, TriggersUnset, action)}
	case proposal != (req.Proposal != nil), (action == TriggersWake) != (req.Wake != nil), (action == TriggersUnset) != (req.ToolUseID != ""):
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a check and an apply name a proposal, a wake its wake, an unwake its call, and a list none of them"}
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(id, c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	if s.o.Triggers == nil {
		return refusedTrigger(&runner.TriggerRefusal{Code: CodeTriggerRefused, Message: "this server keeps no triggers for a session's calls"})
	}
	t := s.o.Triggers(id)
	var a TriggersAnswer
	switch action {
	case TriggersList:
		a.Triggers, err = t.ListTriggers(r.Context())
	case TriggersCheck:
		err = t.CheckProposal(r.Context(), *req.Proposal)
	case TriggersWake:
		var set runner.ListedTrigger
		if set, err = t.SetWake(r.Context(), *req.Wake); err == nil {
			a.Trigger = &set
		}
	case TriggersUnset:
		a.Canceled, err = t.CancelWake(r.Context(), req.ToolUseID)
	default:
		var applied runner.ListedTrigger
		if applied, err = t.ApplyProposal(r.Context(), *req.Proposal); err == nil {
			a.Trigger = &applied
		}
	}
	if err != nil {
		return refusedTrigger(err)
	}
	return reply(w, http.StatusOK, a)
}

// conversations answers a read of a session's folder of conversations
// under its lease (spec 094): a list of the folder, or a read of one of
// its files.
func (s *Server) conversations(w http.ResponseWriter, r *http.Request) error {
	var req ConversationsRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	action := r.PathValue("action")
	switch {
	case action != ConversationsList && action != ConversationsRead:
		return &wireError{CodeNotFound, http.StatusNotFound, fmt.Sprintf("a folder of conversations is read by %s or %s, not %q", ConversationsList, ConversationsRead, action)}
	case req.Folder == "", (action == ConversationsRead) != (req.File != ""):
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "a list names its folder, and a read its folder and its file"}
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	select {
	case <-c.lease.Lost():
		s.drop(id, c)
		return &wireError{CodeLeaseLost, http.StatusConflict, "the store's lease on the session ended"}
	default:
	}
	if s.o.Conversations == nil {
		return &wireError{CodeNotFound, http.StatusNotFound, "this server keeps no folders of conversations"}
	}
	reach := s.o.Conversations(id)
	var a ConversationsAnswer
	if action == ConversationsList {
		if a.Files, a.More, err = reach.ListConversations(r.Context(), req.Folder); err != nil {
			return err
		}
		return reply(w, http.StatusOK, a)
	}
	file, text, err := reach.ReadConversation(r.Context(), req.Folder, req.File)
	if err != nil {
		return err
	}
	a.File, a.Text = &file, string(text)
	return reply(w, http.StatusOK, a)
}

// refusedTrigger is a refusal as the wire carries it, and any other error
// as it is.
func refusedTrigger(err error) error {
	if re, ok := errors.AsType[*runner.TriggerRefusal](err); ok {
		return &refusal{re}
	}
	return err
}

// refusal is a *runner.TriggerRefusal on its way to the wire.
type refusal struct{ *runner.TriggerRefusal }

func (s *Server) append(w http.ResponseWriter, r *http.Request) error {
	var req AppendRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	id := r.PathValue("session")
	c, err := s.held(id, req.Generation)
	if err != nil {
		return err
	}
	appendTo := s.o.Store.Append
	if f, ok := c.lease.(session.Fence); ok {
		appendTo = func(ctx context.Context, _ string, after uint64, evs []session.Event) (uint64, error) {
			return f.Append(ctx, after, evs)
		}
	}
	last, err := appendTo(r.Context(), id, req.AfterSeq, req.Events)
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, Appended{LastSeq: last})
}

// deltas publishes a runner's live deltas to the streams that follow
// their sessions, through the store when it carries them. A delta of a
// claim that is not its session's live one is dropped, as a lost lease
// stops the runner's appends; a delta a runner could not have sent is
// invalid_request.
func (s *Server) deltas(w http.ResponseWriter, r *http.Request) error {
	var req DeltasRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	for i, d := range req.Deltas {
		if !d.Delta.Valid() {
			return &wireError{CodeInvalidRequest, http.StatusBadRequest, fmt.Sprintf("delta %d is neither a reset nor text of a known kind of at most %d bytes", i, session.MaxDeltaText)}
		}
	}
	pub, ok := s.o.Store.(session.DeltaPublisher)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	dropped := 0
	for _, d := range req.Deltas {
		if _, err := s.held(d.SessionID, d.Generation); err != nil {
			dropped++
			continue
		}
		pub.PublishDelta(d.SessionID, d.Delta)
	}
	if dropped > 0 {
		s.o.Log.DebugContext(r.Context(), "dropped live deltas of a claim that is not the session's live one", "deltas", dropped)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) error {
	sess, err := s.o.Store.Get(r.Context(), r.PathValue("session"))
	if err != nil {
		return err
	}
	return reply(w, http.StatusOK, sess)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) error {
	from, limit, err := seqQuery(r)
	if err != nil {
		return err
	}
	evs, err := s.o.Store.Events(r.Context(), r.PathValue("session"), from, limit)
	if err != nil {
		return err
	}
	if evs == nil {
		evs = []session.Event{}
	}
	return reply(w, http.StatusOK, evs)
}

func seqQuery(r *http.Request) (uint64, int, error) {
	from, limit := uint64(1), 0
	if v := r.URL.Query().Get("from_seq"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n < 1 {
			return 0, 0, &wireError{CodeInvalidRequest, http.StatusBadRequest, "from_seq is not a sequence number"}
		}
		from = n
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, 0, &wireError{CodeInvalidRequest, http.StatusBadRequest, "limit is not a count"}
		}
		limit = n
	}
	return from, limit, nil
}

// stream is the session's events from from_seq, then each new one, one
// JSON event per line, until the runner hangs up.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) error {
	from, _, err := seqQuery(r)
	if err != nil {
		return err
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return errors.New("runnerapi: the response writer cannot flush")
	}
	evs, err := s.o.Store.Watch(r.Context(), r.PathValue("session"), from)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for ev := range evs {
		b, err := session.Marshal(ev)
		if err != nil {
			return err
		}
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			return fmt.Errorf("%w: %w", errHungUp, werr)
		}
		flusher.Flush()
	}
	return nil
}

// errHungUp is a stream or a claim whose runner went away: there is
// nobody left to answer, so no error response is written.
var errHungUp = errors.New("runnerapi: the runner hung up")

// putBlob stores a blob the runner names by its digest, which the
// bytes must hash to.
func (s *Server) putBlob(w http.ResponseWriter, r *http.Request) error {
	want := session.Digest(r.PathValue("digest"))
	if !want.Valid() {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "the path names no sha256 digest"}
	}
	d, err := s.o.Store.PutBlob(r.Context(), r.PathValue("session"), r.Body)
	if err != nil {
		return err
	}
	if d != want {
		return fmt.Errorf("%w: the bytes hash to %s, the path names %s", session.ErrBlobMismatch, d, want)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) blob(w http.ResponseWriter, r *http.Request) error {
	rc, err := s.o.Store.Blob(r.Context(), r.PathValue("session"), session.Digest(r.PathValue("digest")))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, err = io.Copy(w, rc)
	return errors.Join(err, rc.Close())
}

// wireError is a refusal with its code and status.
type wireError struct {
	code   string
	status int
	msg    string
}

func (e *wireError) Error() string { return e.code + ": " + e.msg }

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var we *wireError
	if re, ok := errors.AsType[*refusal](err); ok {
		httpjson.WriteError(w, http.StatusForbidden, httpjson.Error{Code: CodeTriggerRefused, Message: re.Message, Details: map[string]any{"code": re.Code}})
		return
	}
	if mr, ok := errors.AsType[*memory.Refusal](err); ok {
		httpjson.WriteError(w, http.StatusForbidden, httpjson.Error{Code: CodeConversationsRefused, Message: mr.Message, Details: map[string]any{"code": mr.Code, "reason": mr.Reason}})
		return
	}
	if se, ok := errors.AsType[*runner.SetupError](err); ok {
		detail := ""
		if se.Err != nil {
			detail = se.Err.Error()
		}
		httpjson.WriteError(w, http.StatusBadGateway, httpjson.Error{Code: CodeCredentialRefused, Message: "the session's credential could not be had", Details: map[string]any{"code": se.Code, "detail": detail}})
		return
	}
	switch {
	case errors.As(err, &we):
	case errors.Is(err, runner.ErrNotMinted):
		we = &wireError{CodeNotMinted, http.StatusNotFound, err.Error()}
	case errors.Is(err, session.ErrLeaseLost):
		we = &wireError{CodeLeaseLost, http.StatusConflict, err.Error()}
	case errors.Is(err, session.ErrSequenceConflict):
		we = &wireError{CodeSequenceConflict, http.StatusConflict, err.Error()}
	case errors.Is(err, session.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		we = &wireError{CodeNotFound, http.StatusNotFound, err.Error()}
	case errors.Is(err, session.ErrInvalid), errors.Is(err, session.ErrBlobMismatch):
		we = &wireError{CodeInvalidRequest, http.StatusBadRequest, err.Error()}
	default:
		if mbe, ok := errors.AsType[*http.MaxBytesError](err); ok {
			we = &wireError{CodeInvalidRequest, http.StatusRequestEntityTooLarge, fmt.Sprintf("the body is past %d bytes", mbe.Limit)}
			break
		}
		s.o.Log.ErrorContext(r.Context(), "runner route", "path", r.URL.Path, "err", err)
		we = &wireError{CodeInternal, http.StatusInternalServerError, "the server failed to answer"}
	}
	write(w, we.code, we.status, we.msg)
}

func write(w http.ResponseWriter, code string, status int, msg string) {
	httpjson.WriteError(w, status, httpjson.Error{Code: code, Message: msg})
}

// requestRead reads a runner's request: unknown members are refused, and
// the events it carries hold model and process output, so duplicate members
// and bytes that are not UTF-8 are read as the log stores them.
var requestRead = json.JoinOptions(
	json.RejectUnknownMembers(true),
	jsontext.AllowDuplicateNames(true),
	jsontext.AllowInvalidUTF8(true),
)

func decode(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v, requestRead); err != nil {
		return &wireError{CodeInvalidRequest, http.StatusBadRequest, "the body does not decode: " + err.Error()}
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) error {
	b, err := session.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err = w.Write(append(b, '\n'))
	return err
}
