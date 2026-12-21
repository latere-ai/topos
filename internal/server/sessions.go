// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"latere.ai/x/pkg/authz"
	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/authorizer"
	"latere.ai/x/topos/harness"
	"latere.ai/x/topos/internal/auth"
	"latere.ai/x/topos/internal/identity"
	"latere.ai/x/topos/internal/store"
	"latere.ai/x/topos/internal/triggers"
	"latere.ai/x/topos/manifest"
	v1 "latere.ai/x/topos/manifest/v1"
	"latere.ai/x/topos/runner"
	"latere.ai/x/topos/session"
)

// sessionResource is an existing session as the authorizer reads it,
// with the fields of the action beside the ones every action carries.
func sessionResource(s session.Session, fields map[string]any) authz.Resource {
	all := map[string]any{"agent": s.Agent.ID, "owner": s.Initiator.Subject, "runner": s.Runner}
	maps.Copy(all, fields)
	return authz.NewResource(authorizer.KindSession, s.ID, all)
}

// session reads the route's session and asks action about it; a denied
// read answers as a missing session.
func (c *call) session(action string, fields map[string]any) (session.Session, error) {
	return c.s.sessionAs(c.r.Context(), c.asker(), c.r.PathValue("id"), action, fields)
}

// sessionAs reads a session and asks q's caller action about it.
func (s *Server) sessionAs(ctx context.Context, q asker, id, action string, fields map[string]any) (session.Session, error) {
	sess, err := s.o.Sessions.Get(ctx, id)
	if err != nil {
		return session.Session{}, err
	}
	if _, err := q.ask(ctx, action, sessionResource(sess, fields)); err != nil {
		return session.Session{}, err
	}
	return sess, nil
}

// asker asks the authorizer as one caller: a route's, held to the
// actions its row names, or a trigger's owner, whose firing asks
// session.create and session.send (spec 022). r is the request the
// question carries the id, address and agent of, nil for a firing.
type asker struct {
	caller auth.Caller
	r      *http.Request
	ask    func(ctx context.Context, action string, res authz.Resource) (authz.Decision, error)
	limits func(ctx context.Context, action string, res authz.Resource) (authorizer.Limits, error)
}

// asker is the route's caller as an asker.
func (c *call) asker() asker {
	return asker{caller: c.caller, r: c.r, ask: c.ask, limits: c.askLimits}
}

// replySession answers a session with its stream's URL.
func (c *call) replySession(status int, s session.Session) error {
	c.about = s.ID
	c.w.Header().Set("Link", "<"+c.url("/sessions/"+s.ID+"/stream", nil)+`>; rel="stream"`)
	return c.reply(status, s)
}

// createBody is the body of POST /sessions.
type createBody struct {
	Agent     string            `json:"agent"`
	Runner    string            `json:"runner,omitempty"`
	ID        string            `json:"id,omitempty"`
	Message   string            `json:"message,omitempty"`
	Title     string            `json:"title,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Budget    *createBudget     `json:"budget,omitzero"`
	Limits    *createLimits     `json:"limits,omitzero"`
	Capture   *session.Capture  `json:"capture,omitzero"`
	EndOnIdle bool              `json:"end_on_idle,omitzero"`
	// Attended declares that a person answers the session's questions,
	// through a client that shows them (spec 039).
	Attended  bool           `json:"attended,omitzero"`
	Machine   jsontext.Value `json:"machine,omitzero"`
	Resources jsontext.Value `json:"resources,omitzero"`
	// Rollout is the id of the rollout the session is one run of, the
	// caller's key for its run (spec 077).
	Rollout string `json:"rollout,omitempty"`
	// Model is the model and the reasoning level the session runs from
	// its first request in place of its agent's, run as named (spec 077,
	// R3).
	Model *modelChange `json:"model,omitzero"`
}

// repositories reads a create's resources and checks them.
func repositories(raw jsontext.Value) ([]session.Resource, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var rs []session.Resource
	if err := json.Unmarshal(raw, &rs, json.RejectUnknownMembers(true)); err != nil {
		return nil, refuse(CodeInvalidRequest, "resources is a list of {type, url, ref}: %v", err)
	}
	return rs, checkRepositories(rs)
}

// checkRepositories checks a create's resources: repositories alone, at
// most session.MaxRepositories, each an https URL with no credential in
// it and a ref git reads as a name (spec 019). A memory store is its
// agent's (spec 020).
func checkRepositories(rs []session.Resource) error {
	if len(rs) > session.MaxRepositories {
		return refuse(CodeInvalidRequest, "%d resources, at most %d repositories", len(rs), session.MaxRepositories)
	}
	for i, r := range rs {
		switch {
		case r.Type != session.ResourceRepository:
			return refuse(CodeInvalidRequest, "resources[%d] is of type %q; a session names repositories, and its memory stores are its agent's", i, r.Type)
		case r.MemoryStoreID != "" || r.Access != "":
			return refuse(CodeInvalidRequest, "resources[%d]: a repository has a url and a ref alone", i)
		case r.App != nil || r.Attached:
			return refuse(CodeInvalidRequest, "resources[%d]: a request names a repository's url and ref; the app a repository publishes is attached by the authorizer", i)
		}
		if err := session.CheckRepository(r, "https"); err != nil {
			return refuse(CodeInvalidRequest, "resources[%d]: %v", i, err)
		}
	}
	return nil
}

// askedModel is the model a create that names one starts on: its name
// and level, each the agent's where the create leaves it out, run as
// named (spec 077, R3). An allow that names another model, or another
// level, is model_not_allowed rather than a substitution, so a run that
// a comparison reads ran the model it says. An allow that names the same
// model keeps its route and its message_text.
func askedModel(cfg manifest.AgentConfig, m *modelChange, limits authorizer.Limits) (session.ModelRef, error) {
	asked := m.asked(cfg)
	if limits.Model != "" && limits.Model != asked.Name {
		return asked, refuse(CodeModelNotAllowed, "the authorizer runs %s in place of %s, and a create that names its model runs it as named", limits.Model, asked.Name)
	}
	if r := limits.Reasoning; r != nil && *r != "" && *r != asked.Effort {
		return asked, refuse(CodeModelNotAllowed, "the authorizer runs %s at reasoning %s in place of %q, and a create that names its level runs it as named", asked.Name, *r, asked.Effort)
	}
	if limits.Model != "" {
		asked.Route, asked.MessageText = limits.Route, limits.MessageText
	}
	return asked, nil
}

// asked is the model a create that names m asks to start on: m's name
// and level, each the agent's where m leaves it out, and the agent's own
// model at its own level for a nil m.
func (m *modelChange) asked(cfg manifest.AgentConfig) session.ModelRef {
	asked := session.ModelRef{Name: cfg.Model.Name, Effort: cfg.Effort}
	if m == nil {
		return asked
	}
	if n := m.Name; n != nil {
		asked.Name = *n
	}
	if l := m.level(); l != nil {
		asked.Effort = cmp.Or(*l, cfg.Effort)
	}
	return asked
}

// createMachine is a create's machine (spec 080): a device, the Cella
// environment a person's own computer serves and the folder on it the
// session works in.
type createMachine struct {
	Kind        string `json:"kind"`
	Environment string `json:"environment"`
	Workdir     string `json:"workdir"`
}

// requestedMachine reads a create's machine: nil for none, which runs on
// the agent's, and a device otherwise. Any other kind is refused, since
// a session's machine of any other kind is its agent's.
func requestedMachine(raw jsontext.Value) (*session.Machine, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m createMachine
	if err := json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)); err != nil {
		return nil, refuse(CodeInvalidRequest, "machine is {kind, environment, workdir}: %v", err)
	}
	if m.Kind != session.MachineDevice {
		return nil, refuse(CodeInvalidRequest, "machine.kind is %q: a session's machine is its agent's, and a request names a machine of kind device alone", m.Kind)
	}
	if err := session.CheckDevice(m.Environment, m.Workdir); err != nil {
		return nil, refuse(CodeInvalidRequest, "machine: %v", err)
	}
	return &session.Machine{Kind: session.MachineDevice, Environment: m.Environment, Workdir: m.Workdir}, nil
}

type createBudget struct {
	MaxCostUSDMicro *int64 `json:"max_cost_usd_micro,omitzero"`
}

type createLimits struct {
	TurnTimeout string `json:"turn_timeout,omitempty"`
	MaxAge      string `json:"max_age,omitempty"`
}

// createSession is POST /sessions: a session of an agent's version,
// capped by the agent, the request and the authorizer's limits.
func (c *call) createSession() error {
	var b createBody
	if err := c.decode(&b); err != nil {
		return err
	}
	switch {
	case b.Agent == "":
		return refuse(CodeInvalidRequest, "agent is required")
	case b.Runner != "" && b.Runner != session.RunnerHosted:
		return refuse(CodeInvalidRequest, "runner %q: this server runs hosted sessions; an external runner's sessions are not built", b.Runner)
	case b.ID != "":
		return refuse(CodeInvalidRequest, "id is an external session's, and this server runs hosted sessions")
	}
	if err := session.CheckMetadata(b.Metadata); err != nil {
		return refuse(CodeInvalidRequest, "%v", err)
	}
	if b.Rollout != "" {
		if err := session.CheckRollout(b.Rollout); err != nil {
			return refuse(CodeInvalidRequest, "%v", err)
		}
	}
	if b.Model != nil {
		if err := b.Model.check(); err != nil {
			return err
		}
	}
	resources, err := repositories(b.Resources)
	if err != nil {
		return err
	}
	machine, err := requestedMachine(b.Machine)
	if err != nil {
		return err
	}
	in := creation{agent: b.Agent, title: b.Title, message: b.Message, metadata: b.Metadata, endOnIdle: b.EndOnIdle, attended: b.Attended, resources: resources,
		machine: machine, capture: b.Capture, sender: personSender(c.caller),
		rollout: b.Rollout, model: b.Model}
	if b.Budget != nil {
		in.budget = b.Budget.MaxCostUSDMicro
	}
	if b.Limits != nil {
		in.limits = *b.Limits
	}
	s, err := c.s.create(c.r.Context(), c.asker(), in)
	if err != nil {
		return err
	}
	return c.replySession(http.StatusCreated, s)
}

// creation is what a session's create takes: from the create route's
// body, or from a trigger's firing, whose first message is the
// trigger's.
type creation struct {
	agent     string
	title     string
	message   string
	metadata  map[string]string
	endOnIdle bool
	// attended is the creator's declaration that a person answers the
	// session's questions; a trigger's firing makes one when its
	// session.attended says so (spec 086).
	attended bool
	// notify is the first message's notify, session.NotifyJudged for a
	// firing of a judged trigger (spec 086).
	notify string
	// spend is the week of the trigger the firing counts toward, which the
	// first message carries (spec 087); nil for none.
	spend *session.MessageSpend
	// resources are checked repositories; none takes the agent's.
	resources []session.Resource
	// machine is the device the create names (spec 080), nil for the
	// agent's machine. A fork of a device session takes its parent's.
	machine *session.Machine
	// firesOn is what the trigger that starts the session fires on,
	// session.TriggerSchedule or session.TriggerEvents, empty for any
	// other create.
	firesOn string
	// budget is the requested spend ceiling, nil for none.
	budget  *int64
	limits  createLimits
	capture *session.Capture
	// sender is who the first message is from: the initiator, or a
	// trigger.
	sender session.Sender
	// triggerID and firingID name the trigger and the firing that start
	// the session, empty for any other.
	triggerID, firingID string
	// firedBy is the key whose token fired the trigger, auth.FiredBy of
	// the fire request, nil for none. Only the trigger engine sets it; no
	// request body is read into a creation's fields.
	firedBy map[string]any
	// reach is the reach of the trigger that starts the session (spec
	// 095), nil for none. Only the trigger engine sets it.
	reach *triggers.StartReach
	// fork is the session and the log a fork continues, nil for any
	// other create (spec 017).
	fork *forkOrigin
	// rollout is the rollout the session is one run of, empty for none
	// (spec 077).
	rollout string
	// model is the model and level the create names in place of the
	// agent's, nil for the agent's own (spec 077, R3).
	model *modelChange
	// startOn is the model and level a trigger's session starts on in
	// place of the agent's, nil for the agent's own (spec 089). Unlike
	// model, it is answered as the agent's own model is: the allow may
	// name another model to run in its place, and another level.
	startOn *modelChange
}

// forkOrigin is what a fork starts from: the session forked, the fork
// point, its log up to that point, which the new session copies, the
// model it stood on there, nil for its agent's, the fork's title, the
// message it is sent in the same call, nil for none, and whether it
// starts a fork tree of its own (spec 056).
type forkOrigin struct {
	parent  session.Session
	seq     uint64
	events  []session.Event
	model   *session.ModelRef
	title   string
	message *forkMessage
	newTree bool
	// work is the copy of its working directory the parent's whole log
	// records, which the fork starts from (spec 073).
	work session.WorkCopy
}

// root is the root of the fork tree a fork of f joins, whose id is id:
// its own for a fork that starts a tree, its parent's tree's otherwise.
func (f *forkOrigin) root(id string) string {
	if f.newTree {
		return id
	}
	return f.parent.TreeRoot()
}

// create creates a session of in's agent with q's caller as its
// initiator: the one code the create route, a trigger's firing and a
// fork start a session by, asked of the authorizer as session.create, or
// as session.fork for a fork, which runs the parent's agent version and
// copies its log to the fork point.
func (s *Server) create(ctx context.Context, q asker, in creation) (session.Session, error) {
	// A fork carries the repositories its parent's request or agent
	// named; what its parent's allow attached it reaches only when its
	// own allow attaches it again (spec 058).
	if in.fork != nil {
		p := in.fork.parent
		in.agent = p.Agent.ID + "@" + strconv.Itoa(p.Agent.Version)
		in.resources, in.title, in.metadata, in.capture = session.Requested(p.Resources), in.fork.title, p.Metadata, &p.Capture
		// A fork of a device session works on the same computer and folder,
		// which its question carries, so the authorizer decides whether
		// the person forking may use them (spec 080).
		if p.Machine.Kind == session.MachineDevice {
			in.machine = &session.Machine{Kind: p.Machine.Kind, Environment: p.Machine.Environment, Workdir: p.Machine.Workdir}
		}
	}
	name, n, pinned := strings.Cut(in.agent, "@")
	a, err := store.FindAgent(ctx, s.o.Objects, contextOf(q.caller).subject, name)
	if err != nil {
		return session.Session{}, err
	}
	version := a.Latest
	if pinned {
		if version, err = strconv.Atoi(n); err != nil || strconv.Itoa(version) != n {
			return session.Session{}, refuse(CodeInvalidRequest, "agent %q names no version", in.agent)
		}
	}
	v, err := s.o.Objects.Version(ctx, a.ID, version)
	if err != nil {
		return session.Session{}, err
	}
	r, err := manifest.ReadBundle(v.Bundle)
	if err != nil {
		return session.Session{}, err
	}
	cfg, err := r.AgentConfig(nil)
	if err != nil {
		return session.Session{}, err
	}
	// A session that names no repositories works in its agent version's,
	// which the manifest checked as the API checks a create's (spec 019).
	resources := in.resources
	if len(resources) == 0 {
		for _, repo := range r.Agent.Spec.Repositories {
			resources = append(resources, session.Resource{Type: session.ResourceRepository, URL: repo.URL, Ref: repo.Ref})
		}
	}
	m, err := s.sessionMachine(a.Name, cfg.Machine, in.machine)
	if err != nil {
		return session.Session{}, err
	}
	// start is the model the session starts on when it is not its
	// agent's. A fork starts on the one the session it forks stood on at
	// the fork point, which may be one an authorizer named (spec 038); a
	// header that names the agent's own model at its own level names
	// nothing a new session does not run already.
	var start *session.ModelRef
	if f := in.fork; f != nil && f.model != nil && standing(session.Session{Model: f.model}, cfg) != standing(session.Session{}, cfg) {
		start = new(*f.model)
	}
	// The session's id is minted before the question, so the authorizer
	// records the session every later token names, with the agent's
	// identity those tokens carry as their subject (spec 018). The
	// question names the model the session would start on, the agent's
	// name for its model at a create, which the allow may answer with the
	// model to run in its place (spec 038).
	id := session.NewID(session.PrefixSession)
	// org is the organization the session acts in, the agent_owner the
	// question names when it is an organization (spec 100).
	org, _ := ownerOf(a).organization()
	fields := map[string]any{
		"agent": a.ID, "agent_version": version, "agent_owner": ownerOf(a).field(),
		"runner": session.RunnerHosted, "machine": m.Kind, "initiator": q.caller.Subject,
		"permissions": permissionsField(r.Agent.Spec.Permissions, agentModels(r)), "session_id": id,
		"repositories": repositoriesField(resources), "model": cfg.Model.Name,
	}
	// A device names the computer and the folder, so the authorizer
	// decides whether the person the session acts for may use them (spec
	// 080).
	if m.Kind == session.MachineDevice {
		fields["environment"], fields["workdir"] = m.Environment, m.Workdir
	}
	if start != nil {
		fields["model"] = start.Name
		if start.Via != "" {
			fields["model_via"] = start.Via
		}
		if start.Route != "" {
			fields["model_route"] = start.Route
		}
	}
	// A create that names its model is asked with that model and its
	// level, under both names a change of model carries them by, so the
	// authorizer decides the model the session runs from its first
	// request (spec 077, R3), and so is a trigger's session that starts on
	// a model its trigger names (spec 089); a rollout's run names its
	// rollout.
	if m := cmp.Or(in.model, in.startOn); m != nil {
		if n := m.Name; n != nil {
			fields["model"] = *n
		}
		if l := m.level(); l != nil {
			fields["reasoning"], fields["effort"] = *l, *l
		}
	}
	if in.rollout != "" {
		fields["rollout"] = in.rollout
	}
	// A create that carries its first message, a trigger's, tells the
	// shape of it, as a send of a message does (spec 061).
	if in.message != "" && in.fork == nil {
		maps.Copy(fields, messageShape([]lux.Block{{Type: ir.BlockText, Text: in.message}}, 0, false))
	}
	// The metadata the session will hold, a fork's copied from the
	// session it forks, so an authorizer decides by a label it files
	// sessions under (spec 057).
	if len(in.metadata) > 0 {
		fields["metadata"] = metadataField(in.metadata)
	}
	// A trigger's session names the trigger and the firing that start it
	// (spec 022), and fired_by, the key whose token fired it when one did
	// (spec 078), which the authorizer holds the session to.
	if in.triggerID != "" {
		fields["trigger_id"], fields["firing_id"], fields["attended"] = in.triggerID, in.firingID, in.attended
		if in.firedBy != nil {
			fields["fired_by"] = in.firedBy
		}
		if in.reach != nil {
			fields["reach"] = startReachField(*in.reach)
		}
	}
	// A fork is asked about the session it forks, with that session's
	// owner and the fork point beside the new session's fields, and the
	// root of the tree the new session joins, its own id when it starts
	// a conversation of its own (spec 056).
	action, resourceID := authorizer.ActionSessionCreate, ""
	if f := in.fork; f != nil {
		action, resourceID = authorizer.ActionSessionFork, f.parent.ID
		fields["owner"], fields["parent"], fields["seq"], fields["root"] = f.parent.Initiator.Subject, f.parent.ID, f.seq, f.root(id)
	}
	if s.o.Identities != nil {
		st, err := s.agentStatus(ctx, a)
		if err != nil {
			return session.Session{}, err
		}
		if st.Identity == "" {
			return session.Session{}, refuse(CodeAgentIdentityMissing, "agent %s was applied before this server had an identity provider", a.Name)
		}
		fields["agent_identity"] = st.Identity
		// An agent a person applied in an organization's context before
		// an organization could own one is the person's, while its
		// identity was created for the organization, which its sessions
		// name as they always did.
		if st.Owner != nil && st.Owner.Type == identity.OwnerOrganization {
			fields["agent_owner"] = map[string]any{"type": st.Owner.Type, "id": st.Owner.ID}
			org = st.Owner.ID
		}
	}
	limits, err := q.limits(ctx, action, authz.NewResource(authorizer.KindSession, resourceID, fields))
	if err != nil {
		// The deny's reason may be about the agent. The caller applied
		// an agent of its own and hears why; another subject's agent,
		// named by id, the caller hears about only when it may read it.
		if a.Owner == q.caller.Subject {
			return session.Session{}, err
		}
		return session.Session{}, s.o.Guard.Disclose(ctx, err, auth.Envelope(q.caller, authorizer.ActionAgentRead, agentResource(a), q.r))
	}
	// A session the authorizer routed starts on the model its allow names
	// and keeps the name asked beside it, the agent's or the one its
	// trigger names (spec 089), which a client reads as the choice that
	// was asked, and at the reasoning level its allow names,
	// "" being the agent's own (spec 049). A fork is not routed: it
	// continues its parent's model at its parent's level, and its first
	// send is asked as any send is.
	if in.fork == nil && in.model != nil {
		asked, err := askedModel(cfg, in.model, limits)
		if err != nil {
			return session.Session{}, err
		}
		if asked != (session.ModelRef{Name: cfg.Model.Name, Effort: cfg.Effort}) {
			start = &asked
		}
	} else if in.fork == nil {
		// A trigger's model is routed as the agent's own is, unlike a
		// create's, which runs as named.
		own := session.ModelRef{Name: cfg.Model.Name, Effort: cfg.Effort}
		asked := in.startOn.asked(cfg)
		routed := asked
		if limits.Model != "" && limits.Model != asked.Name {
			routed.Name, routed.Via = limits.Model, asked.Name
		}
		if limits.Model != "" {
			routed.Route, routed.MessageText = limits.Route, limits.MessageText
		}
		if r := limits.Reasoning; r != nil {
			routed.Effort = cmp.Or(*r, cfg.Effort)
		}
		if routed != own {
			start = &routed
		}
	}
	// The model the session starts on is checked by the rule a switch of
	// its model is checked by (spec 007). The check follows the question,
	// since the agent's name may be one only the authorizer resolves.
	started, overlay := cfg.Model, cfg.Overlay
	if start != nil {
		started, overlay = cfg.SessionModel(start.Name)
	}
	if err := s.runnable(ctx, started, overlay); err != nil {
		return session.Session{}, err
	}
	if a.ArchivedAt != nil {
		return session.Session{}, refuse(CodeConflict, "the agent %s is archived", a.Name)
	}
	ref, blobs, err := runner.AgentRef(r)
	if err != nil {
		return session.Session{}, err
	}
	now := s.o.Now()
	sess := session.New(ref, personSender(q.caller), session.RunnerHosted, m, now)
	sess.ID = id
	sess.Org = org
	sess.Title, sess.Metadata, sess.EndOnIdle, sess.Resources, sess.TriggerID = in.title, in.metadata, in.endOnIdle, resources, in.triggerID
	sess.TriggerFiresOn = in.firesOn
	sess.Attended = in.attended
	sess.Rollout = in.rollout
	// The header holds the model the session starts on from its create;
	// a fork's copied model changes name it again as the log is copied.
	sess.Model = start
	// The session records its approval policy merged from the agent's and
	// the organization's limits, so every runner applies the same one.
	var thresholds *harness.Thresholds
	if t := limits.Thresholds; t != nil {
		thresholds = &harness.Thresholds{FlagAt: t.FlagAt, AskAt: t.AskAt, BlockAt: t.BlockAt}
	}
	policy := cfg.Policy.Merge(limits.AlwaysConfirm, limits.AlwaysAllow, thresholds).Session()
	sess.Policy = &policy
	if in.capture != nil {
		sess.Capture = *in.capture
	}
	sess.Budget.MaxCostUSDMicro = lowestCost(in.budget, cfg.MaxCostUSDMicro, limits.BudgetUSDMicro)
	turn, err := lowest("limits.turn_timeout", in.limits.TurnTimeout, cfg.TurnTimeout, limits.TurnTimeout)
	if err != nil {
		return session.Session{}, err
	}
	age, err := lowest("limits.max_age", in.limits.MaxAge, cfg.MaxAge, limits.MaxAge)
	if err != nil {
		return session.Session{}, err
	}
	sess.Limits = session.Limits{TurnTimeout: turn.String(), MaxAge: age.String()}
	if limits.Retention > 0 {
		sess.Limits.Retention = limits.Retention.String()
	}
	sess.ExpiresAt = sess.CreatedAt.Add(age)
	sess.Scope = limits.Scope
	// The session's network is the one its allow names, or its agent's
	// mode with ask false (spec 052); a fork is asked as a create is, and
	// the hosts a person allowed in its parent are not carried. The
	// initiator's instructions are read at the create alone (spec 053).
	sess.Network = createdNetwork(limits.Network, cfg.Machine)
	// The organization's boundary and the limits of the session's
	// refusals are its allow's, a fork's its own allow's (spec 101).
	sess.Boundary, sess.Denials = limits.Boundary, limits.Denials
	// A rollout's run reaches none of its initiator's accounts or context
	// (spec 077, "A run is isolated"): whatever its allow names, it takes
	// no standing instructions, no attached context or repository and no
	// connection, so its agent knows its definition and its task alone.
	// Its network, its folder and the repositories its request names are
	// its allow's and its request's, as any session's.
	if in.rollout != "" {
		if limits.Instructions != "" || len(limits.Context) > 0 || len(limits.Repositories) > 0 || len(limits.Connections) > 0 || len(limits.Memory) > 0 {
			s.o.Log.InfoContext(ctx, "a rollout's run takes none of the instructions, context, repositories, connections or memory its allow names",
				"session", id, "rollout", in.rollout, "instructions", limits.Instructions != "", "context", len(limits.Context),
				"repositories", len(limits.Repositories), "connections", len(limits.Connections), "memory", len(limits.Memory))
		}
		limits.Instructions, limits.Context, limits.Repositories, limits.Connections, limits.Memory = "", nil, nil, nil, nil
	}
	sess.Instructions = limits.Instructions
	// The allow's repositories follow the request's and the agent's, and
	// its context follows the initiator's instructions, each fixed for
	// the session's life (spec 058). An allow that would give the session
	// more repositories than it holds is one the server cannot apply.
	if sess.Resources, err = session.Attach(resources, limits.Repositories); err != nil {
		return session.Session{}, &apiError{code: auth.CodeAuthorizerUnavailable, detail: "limits.repositories: " + err.Error(), err: err}
	}
	sess.Context = limits.Context
	// The allow's connections are the session's, a fork's its own allow's
	// and never its parent's (spec 069).
	if sess.Connections, err = s.connections(limits.Connections); err != nil {
		return session.Session{}, err
	}
	// The folder of the files store the allow names keeps the session's
	// attachments and kept files, fixed for its life (spec 068).
	if sess.Folder, err = s.folderOf(limits.Folder); err != nil {
		return session.Session{}, err
	}
	// The memory folders the allow names are the session's file tools'
	// at /memory/<name>/, fixed for its life; a fork's are its own
	// allow's and never its parent's (spec 093).
	if sess.Memory, err = s.memoryOf(limits.Memory); err != nil {
		return session.Session{}, err
	}
	if f := in.fork; f != nil {
		sess.Root = f.root(sess.ID)
		return s.writeFork(ctx, q, sess, cfg, blobs, f)
	}
	if err := s.o.Sessions.Create(ctx, sess, blobs); err != nil {
		return session.Session{}, err
	}
	if in.message == "" {
		return sess, nil
	}
	msg := session.UserMessage{Sender: in.sender, Content: []lux.Block{{Type: ir.BlockText, Text: in.message}}, FiringID: in.firingID, Notify: in.notify, Spend: in.spend}
	ev, err := session.NewEvent(session.TypeUserMessage, msg, now)
	if err != nil {
		return session.Session{}, err
	}
	if _, err := s.append(ctx, sess.ID, ev); err != nil {
		return session.Session{}, err
	}
	if sess, err = s.o.Sessions.Get(ctx, sess.ID); err != nil {
		return session.Session{}, err
	}
	s.o.Notify()
	return sess, nil
}

// sessionMachine is the machine a hosted session of the agent named
// agent runs on (spec 015), from the agent's spec.machine m. An agent
// whose machine asks for nothing beyond the default runs on a Cella
// sandbox of Cella's default image on a server that runs no session on
// its own host, since the manifest's host default is for a local run;
// any other agent runs on the machine it names. A server without Cella
// creates such a session too: its sandbox opens at the first call of a
// tool that acts on it (spec 048), which answers machine_unavailable
// there, so a session that only talks runs. A host machine needs
// TOPOS_HOST_SESSIONS=on, since it opens before the first turn, and its
// roots and read paths name paths of the host itself, which a session on
// a server never reaches. A device the create names, asked, is the
// session's machine whatever the agent's is, and needs Cella, through
// which the computer is reached (spec 080).
func (s *Server) sessionMachine(agent string, m v1.Machine, asked *session.Machine) (session.Machine, error) {
	if asked != nil {
		if !s.o.Cella {
			return session.Machine{}, refuse(CodeMachineUnavailable, "a device machine is reached through Cella, and this server has none: TOPOS_CELLA_URL is unset")
		}
		return *asked, nil
	}
	if manifest.DefaultMachine(m) && !s.o.HostSessions {
		return session.Machine{Kind: session.MachineCella, Image: manifest.DefaultImage}, nil
	}
	switch {
	case m.Kind == session.MachineHost && !s.o.HostSessions:
		return session.Machine{}, refuse(CodeMachineUnavailable, "agent %s runs on machine kind host, and this server runs sessions on its own host only with TOPOS_HOST_SESSIONS=on; an agent that names no machine runs on Cella", agent)
	case m.Kind == session.MachineHost && (len(m.Roots) > 0 || len(m.ReadPaths) > 0):
		return session.Machine{}, refuse(CodeMachineUnavailable, "agent %s names machine.roots or machine.readPaths, paths of the server's own host, which a session on it never reaches", agent)
	case m.Kind != session.MachineCella && m.Kind != session.MachineHost:
		return session.Machine{}, refuse(CodeMachineUnavailable, "agent %s runs on machine kind %q; a hosted session runs on cella or the host", agent, m.Kind)
	}
	return session.Machine{Kind: m.Kind, Environment: m.Environment, Image: m.Image}, nil
}

// repositoriesField is the session's repositories as the authorizer reads
// them, each {type, url, ref}: an authorizer that holds the git host's
// registry grants the session read, and write where the initiator may
// write, on exactly these, so a session reaches the repositories it names
// and no other without the agent listing them in its permissions.
func repositoriesField(rs []session.Resource) []any {
	out := make([]any, 0, len(rs))
	for _, r := range rs {
		m := map[string]any{"type": r.Type, "url": r.URL}
		if r.Ref != "" {
			m["ref"] = r.Ref
		}
		out = append(out, m)
	}
	return out
}

// metadataField is a session's metadata as the authorizer reads it, an
// object of strings.
func metadataField(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// permissionsField is the pinned agent version's permissions as the
// session.create resource carries them, so the authorizer compares them
// with what the initiator may do (the initiator cap, spec 006). An agent
// with none carries an empty list, never an absent field.
func permissionsField(ps []v1.Permission, models []string) []any {
	out := make([]any, 0, len(ps)+len(models))
	for _, p := range ps {
		out = append(out, map[string]any{"action": p.Action, "resource": p.Resource})
	}
	// An agent cannot run without the models it names, so using exactly
	// those is part of its definition and no author has to spell it out.
	for _, m := range models {
		out = append(out, map[string]any{"action": modelUse, "resource": m})
	}
	return out
}

// modelUse is the action at the model gateway an agent's own models need.
const modelUse = "lux:model.use"

// agentModels are the models an agent's sessions call: its own, its
// advisor's, and its subagents', inline and pinned, each once, in order.
func agentModels(r manifest.Resolved) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	var walk func(s v1.AgentSpec, depth int)
	walk = func(s v1.AgentSpec, depth int) {
		add(s.Model.Name)
		if s.Advisor != nil {
			add(s.Advisor.Model.Name)
		}
		// The resolver pins subagents no deeper than a thread may spawn.
		if depth >= harness.MaxDepthLimit {
			return
		}
		for _, sub := range s.Subagents {
			if sub.Spec != nil {
				walk(*sub.Spec, depth+1)
			} else if p := r.Pinned[sub.Agent]; p != nil {
				walk(p.Spec, depth+1)
			}
		}
	}
	if r.Agent != nil {
		walk(r.Agent.Spec, 0)
	}
	return out
}

// lowestCost is the lowest of the budgets that are set, nil when none
// is.
func lowestCost(costs ...*int64) *int64 {
	var out *int64
	for _, c := range costs {
		if c != nil && (out == nil || *c < *out) {
			v := *c
			out = &v
		}
	}
	return out
}

// lowest is the lowest of the request's duration and the two ceilings
// that are set; the agent's is always set.
func lowest(field, requested string, agent, authorizer time.Duration) (time.Duration, error) {
	out := agent
	if authorizer > 0 && authorizer < out {
		out = authorizer
	}
	if requested != "" {
		d, err := time.ParseDuration(requested)
		if err != nil || d <= 0 {
			return 0, refuse(CodeInvalidRequest, "%s is %q, not a positive duration", field, requested)
		}
		out = min(out, d)
	}
	return out, nil
}

// listSessions is GET /sessions, filtered by agent, status, runner and
// whether a session is archived, leaving archived ones out unless asked,
// by fork tree and parent, grouped by tree when asked (spec 056), by a
// metadata entry (spec 057) and by the trigger that started a session
// (spec 072), and narrowed to the owners the authorizer's allow names.
func (c *call) listSessions() error {
	limit, cursor, err := c.pageParams()
	if err != nil {
		return err
	}
	tree, err := treeFilters(c.r.URL.Query())
	if err != nil {
		return err
	}
	entry, err := metadataFilter(c.r.URL.Query())
	if err != nil {
		return err
	}
	trigger, err := triggerFilter(c.r.URL.Query())
	if err != nil {
		return err
	}
	o, none, err := c.sessionScope(c.r.URL.Query().Get("status"))
	if err != nil {
		return err
	}
	o.Root, o.Parent, o.Group, o.Metadata, o.Trigger = tree.Root, tree.Parent, tree.Group, entry, trigger
	if none {
		return c.replyPage([]session.Session{}, "")
	}
	o.Limit, o.Cursor = limit, cursor
	all, next, err := c.s.o.Sessions.List(c.r.Context(), o)
	if err != nil {
		return err
	}
	if all == nil {
		all = []session.Session{}
	}
	return c.replyPage(all, next)
}

// getSessionSummary is GET /sessions/summary: how many sessions
// GET /sessions would list for the caller under the same filters, by
// status, and how many agents they belong to (spec 015). It is scoped by
// the list's own scope, so a count reveals nothing the list would not.
func (c *call) getSessionSummary() error {
	entry, err := metadataFilter(c.r.URL.Query())
	if err != nil {
		return err
	}
	trigger, err := triggerFilter(c.r.URL.Query())
	if err != nil {
		return err
	}
	o, none, err := c.sessionScope("")
	if err != nil {
		return err
	}
	o.Metadata, o.Trigger = entry, trigger
	if none {
		return c.reply(http.StatusOK, session.Summary{})
	}
	sum, err := summarize(c.r.Context(), c.s.o.Sessions, o)
	if err != nil {
		return err
	}
	return c.reply(http.StatusOK, sum)
}

// summarizePage is the page a summary reads a store without counts in.
const summarizePage = MaxLimit

// summarize counts the sessions o keeps: the store's own count where it
// has one, and otherwise its list, read a page at a time.
func summarize(ctx context.Context, st session.Store, o session.ListOptions) (session.Summary, error) {
	if s, ok := st.(session.Summarizer); ok {
		return s.Summarize(ctx, o)
	}
	o.Status, o.Limit, o.Cursor = session.NoStatus(), summarizePage, ""
	var sum session.Summary
	agents := map[string]struct{}{}
	for {
		page, next, err := st.List(ctx, o)
		if err != nil {
			return session.Summary{}, err
		}
		for _, s := range page {
			sum.Count(s)
			agents[s.Agent.ID] = struct{}{}
		}
		if next == "" {
			break
		}
		o.Cursor = next
	}
	sum.Agents = len(agents)
	return sum, nil
}

// sessionScope is the caller's view of the sessions, read from the
// request's filters and narrowed by the authorizer's session.list
// decision: what GET /sessions pages through and GET /sessions/summary
// counts. status is the list's status filter, empty for a summary. none
// reports an agent name the caller holds no agent of, whose list is
// empty.
func (c *call) sessionScope(status string) (session.ListOptions, bool, error) {
	q := c.r.URL.Query()
	o := session.ListOptions{Runner: q.Get("runner")}
	switch a := q.Get("archived"); a {
	case "", "false":
		o.Archived = session.ArchivedExclude
	case "true":
		o.Archived = session.ArchivedOnly
	case "any":
		o.Archived = session.ArchivedAny
	default:
		return o, false, refuse(CodeInvalidRequest, "archived is %q, not true, false or any", a)
	}
	// A rollout's runs are left out unless the request names the rollout
	// or any, so a person's lists hold their own conversations (spec 077).
	switch r := q.Get("rollout"); r {
	case "":
		o.Rollout = session.RolloutNone
	case session.RolloutAny:
		o.Rollout = session.RolloutAny
	default:
		if err := session.CheckRollout(r); err != nil {
			return o, false, refuse(CodeInvalidRequest, "rollout is %q, not any or a rollout's id: %v", r, err)
		}
		o.Rollout = r
	}
	st, ok := session.ParseStatus(status)
	if !ok {
		return o, false, refuse(CodeInvalidRequest, "status is %q, not idle, running or ended", status)
	}
	o.Status = st
	if o.Runner != "" && o.Runner != session.RunnerHosted && o.Runner != session.RunnerExternal {
		return o, false, refuse(CodeInvalidRequest, "runner is %q, not hosted or external", o.Runner)
	}
	// The scope holds the sessions of the agents the context owns, which
	// the question names, and the authorizer's owners narrow it by
	// initiator within them (spec 036).
	here := c.here()
	d, err := c.ask(c.r.Context(), authorizer.ActionSessionList, authz.NewResource(authorizer.KindSession, "",
		map[string]any{"status": string(o.Status), "runner": o.Runner, "agent_owner": here.field()}))
	if err != nil {
		return o, false, err
	}
	if namesLabels(d.Filter) {
		return o, true, nil
	}
	if d.Filter != nil {
		o.Owners = d.Filter.Owners
	}
	if o.Agents, err = c.s.agentsOf(c.r.Context(), here); err != nil {
		return o, false, err
	}
	if ref := q.Get("agent"); ref != "" {
		a, err := store.FindAgent(c.r.Context(), c.s.o.Objects, here.subject, ref)
		if errors.Is(err, store.ErrNotFound) {
			return o, true, nil
		}
		if err != nil {
			return o, false, err
		}
		o.AgentID = a.ID
	}
	return o, len(o.Agents) == 0 || (o.AgentID != "" && !slices.Contains(o.Agents, o.AgentID)), nil
}

// MetadataRule is the create route's sentence on a session's metadata
// (spec 057).
var MetadataRule = fmt.Sprintf("The body's metadata is an object of at most %d strings, each key %s, each value at most %d bytes without a control character; any other is invalid_request. "+
	"The session holds it as given, a fork holds the metadata of the session it forks, and the authorizer's session.create and session.fork carry it as metadata, absent when there is none.",
	session.MaxMetadata, session.MetadataKeyRule, session.MaxMetadataValue)

// AttachRule is the create route's sentence on what the authorizer's
// allow attaches (spec 058), and the app's id it may name (spec 071).
var AttachRule = fmt.Sprintf("The authorizer's allow of session.create or session.fork may attach repositories, each {url, ref, app}, app {id, slug, name, url} the app at the installation's app host it is the source of, "+
	"which follow the request's resources marked attached, one whose url the request names left out, at most %d repositories together; "+
	"and context, titled text {title, text} of at most %d bytes together, which the model reads after the initiator's instructions for the session's whole life. "+
	"An app's id is optional, at most %d letters, digits, hyphens and underscores, and the session finds the app by it after the app's owner renames it. "+
	"An app's repository is delivered into the directory of its slug under the working directory, on the session's branch at the commit the app serves. "+
	"A fork carries the repositories its parent's request named, and what its own allow attaches; a request that names a repository's app or marks one attached is invalid_request.",
	session.MaxRepositories, session.MaxContext, session.MaxAppID)

// MetadataFilterRule is the list route's sentence on its filter by a
// metadata entry (spec 057).
var MetadataFilterRule = "metadata.<key>=<value>, one such parameter per request, keeps the sessions whose metadata holds key with exactly value, beside every other filter and within the owners the authorizer's decision names; " +
	"under group=tree a tree stands for itself when one of its sessions holds the entry. A second such parameter, a key that breaks the key rule of a create's metadata, and an empty value are invalid_request naming the parameter."

// metadataPrefix begins the name of the query parameter that filters a
// list by one metadata entry, metadata.<key>=<value> (spec 057).
const metadataPrefix = "metadata."

// metadataFilter reads the list's filter by one metadata entry, nil when
// the query names none. A second filter, a key outside the key rule and
// an empty value are refused, each naming the parameter.
func metadataFilter(q url.Values) (*session.MetadataEntry, error) {
	var out *session.MetadataEntry
	for _, name := range slices.Sorted(maps.Keys(q)) {
		key, ok := strings.CutPrefix(name, metadataPrefix)
		if !ok {
			continue
		}
		values := q[name]
		switch {
		case out != nil || len(values) > 1:
			return nil, refuse(CodeInvalidRequest, "%s: a list filters by one metadata entry at most", name)
		case !session.ValidMetadataKey(key):
			return nil, refuse(CodeInvalidRequest, "%s: the key is not %s", name, session.MetadataKeyRule)
		case values[0] == "":
			return nil, refuse(CodeInvalidRequest, "%s: the value is empty", name)
		}
		out = &session.MetadataEntry{Key: key, Value: values[0]}
	}
	return out, nil
}

// TriggerFilterRule is the list route's sentence on its filter by the
// trigger that started a session (spec 072), which the summary takes as
// well.
var TriggerFilterRule = "trigger=<id>, a trigger's id, keeps the sessions that trigger started, those whose trigger_id it is, beside every other filter and the cursor, within the agents of the caller's context and the owners the authorizer's decision names; " +
	"under group=tree a tree stands for itself when one of its sessions the trigger started, and a fork, which no trigger starts, is not kept by it. " +
	"The id of no trigger, and of another context's trigger, keeps none of the caller's sessions. A value that is not a trigger's id is invalid_request."

// triggerFilter reads the list's filter by the trigger that started a
// session, "" when the query names none. A value that is not a trigger's
// id is refused as a malformed filter is; a trigger's id is not looked
// up, so one of no trigger, or of a trigger the caller may not read,
// lists nothing rather than telling the two apart.
func triggerFilter(q url.Values) (string, error) {
	v := q.Get("trigger")
	if v == "" {
		return "", nil
	}
	if session.CheckID(session.PrefixTrigger, v) != nil {
		return "", refuse(CodeInvalidRequest, "trigger is %q, not a trigger's id", v)
	}
	return v, nil
}

// getSession is GET /sessions/{id}.
func (c *call) getSession() error {
	s, err := c.session(authorizer.ActionSessionRead, nil)
	if err != nil {
		return err
	}
	return c.replySession(http.StatusOK, s)
}

// endBody is the body of POST /sessions/{id}/end.
type endBody struct {
	Reason session.StopReason `json:"reason"`
}

// endSession is POST /sessions/{id}/end: an idle session ends completed
// or canceled. A running one is interrupted first, by its sender.
//
// The authorizer may act on an allowed session.end before it answers,
// as a decider that revokes the session's credentials does, so the
// route asks it only of a session it would end: it reads the session,
// which a caller who may not see it hears as not_found, refuses a
// running or ended one, and only then asks session.end. The append
// checks the session again on the read it follows, since a runner may
// have claimed it meanwhile, and a running session it ended would go on
// running under the runner that drives it.
func (c *call) endSession() error {
	var b endBody
	if err := c.decode(&b); err != nil {
		return err
	}
	if b.Reason != session.StopCompleted && b.Reason != session.StopCanceled {
		return refuse(CodeInvalidRequest, "reason is %q, not completed or canceled", b.Reason)
	}
	ctx := c.r.Context()
	s, err := c.session(authorizer.ActionSessionRead, nil)
	if err != nil {
		return err
	}
	if err := endable(s); err != nil {
		return err
	}
	if _, err := c.ask(ctx, authorizer.ActionSessionEnd, sessionResource(s, nil)); err != nil {
		return err
	}
	ev, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusEnded, StopReason: b.Reason}, c.s.o.Now())
	if err != nil {
		return err
	}
	// A pending wake ends with its session (spec 086): the log says so
	// before the end, on the read the append follows, and its trigger is
	// deleted after.
	var wake string
	guard := func(cur session.Session) error {
		if err := endable(cur); err != nil {
			return err
		}
		wake = ""
		if cur.Wake != nil {
			wake = cur.Wake.TriggerID
		}
		return nil
	}
	batch := func() ([]session.Event, error) {
		if wake == "" {
			return []session.Event{ev}, nil
		}
		cleared, err := c.s.clearedEvent(wake, session.WakeEnded, nil)
		return []session.Event{cleared, ev}, err
	}
	if err := c.s.appendBuilt(ctx, s.ID, guard, batch); err != nil {
		return err
	}
	if wake != "" {
		c.s.dropWake(ctx, s.ID, wake)
	}
	if s, err = c.s.o.Sessions.Get(ctx, s.ID); err != nil {
		return err
	}
	return c.replySession(http.StatusOK, s)
}

// endable refuses an end of a session that has ended, or that is
// running and is interrupted first.
func endable(s session.Session) error {
	if session.StatusTable.Terminal(s.Status) {
		return refuse(CodeConflict, "the session ended %s", s.StopReason)
	}
	if s.Status == session.StatusRunning {
		return refuse(CodeConflict, "the session is running; interrupt it first")
	}
	return nil
}

// DefaultLeaseWait is how long a delete of an idle session waits for the
// runner that holds its lease: a title a runner asks for after a turn
// holds it for harness.TitleTimeout and the append of its record (spec
// 083).
const DefaultLeaseWait = harness.TitleTimeout + harness.TitleRecordTimeout

// leasePoll is how often a delete that waits for a lease tries again.
const leasePoll = 250 * time.Millisecond

// deleteSession is DELETE /sessions/{id}: the session, its log and its
// blobs (spec 040).
//
// The authorizer may act on an allowed session.delete before it answers,
// as on session.end, so the route asks it only of a session it would
// delete: it reads the session, which a caller who may not see it hears
// as not_found, refuses a running one, and only then asks
// session.delete. The store's lease check still holds after the
// question: an idle session whose lease a runner holds, as one does while
// it names the session after a turn (spec 083), is tried again every
// leasePoll for LeaseWait, and a delete that still finds it held, or
// finds it running, is a conflict, and the session stays for a retry.
func (c *call) deleteSession() error {
	ctx := c.r.Context()
	s, err := c.session(authorizer.ActionSessionRead, nil)
	if err != nil {
		return err
	}
	if s.Status == session.StatusRunning {
		return refuse(CodeConflict, "the session is running; interrupt it first")
	}
	if _, err := c.ask(ctx, authorizer.ActionSessionDelete, sessionResource(s, nil)); err != nil {
		return err
	}
	if err := c.s.deleteFree(ctx, s.ID); err != nil {
		return err
	}
	// The session's pending wake goes with it (spec 086); no log remains
	// to record it in.
	if s.Wake != nil {
		c.s.dropWake(ctx, s.ID, s.Wake.TriggerID)
	}
	c.s.deleted(ctx, s.ID)
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleted removes what the deleted session id leaves behind: the answers
// kept for idempotency keys that tell of it, which can hold its messages,
// and its files on this host. The session is gone whatever its leftovers
// do, so a failed removal is logged for the operator and the delete still
// succeeds; an answer left is removed when it expires.
func (s *Server) deleted(ctx context.Context, id string) {
	if err := s.o.Objects.DropIdempotency(ctx, id); err != nil {
		s.o.Log.ErrorContext(ctx, "remove the answers kept of a deleted session", "session", id, "err", err)
	}
	if s.o.Deleted == nil {
		return
	}
	if err := s.o.Deleted(id); err != nil {
		s.o.Log.ErrorContext(ctx, "remove a deleted session's files", "session", id, "err", err)
	}
}

// deleteFree deletes the session id once no runner holds its lease,
// waiting for one that holds it on the idle session for LeaseWait; the
// store's refusal stands for a session that is running, or held past it.
func (s *Server) deleteFree(ctx context.Context, id string) error {
	wait := cmp.Or(s.o.LeaseWait, DefaultLeaseWait)
	deadline := time.Now().Add(wait)
	for {
		err := s.o.Sessions.Delete(ctx, id)
		if !errors.Is(err, session.ErrLocked) {
			return err
		}
		cur, gerr := s.o.Sessions.Get(ctx, id)
		if gerr != nil {
			return gerr
		}
		left := time.Until(deadline)
		if cur.Status != session.StatusIdle || left <= 0 {
			return err
		}
		t := time.NewTimer(min(leasePoll, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return errors.Join(err, ctx.Err())
		case <-t.C:
		}
	}
}

// appendRetries bounds how often an append follows a session that moved
// on under it.
const appendRetries = 8

// errEnded is what an append to an ended session wraps, so a trigger's
// firing tells it from any other conflict.
var errEnded = errors.New("the session ended")

// append appends one event after the session's last, following the log
// when another writer appended first.
func (s *Server) append(ctx context.Context, id string, ev session.Event) (session.Event, error) {
	batch := []session.Event{ev}
	if err := s.appendBatch(ctx, id, batch); err != nil {
		return session.Event{}, err
	}
	return batch[0], nil
}

// appendBatch appends batch after the session's last event as one
// append, so its events land together or not at all, and stamps it in
// place. It follows the log when another writer appended first.
func (s *Server) appendBatch(ctx context.Context, id string, batch []session.Event) error {
	return s.appendWhen(ctx, id, batch, unended)
}

// appendWhen is appendBatch for a batch that guard allows on the session
// it follows: the append names the sequence of the read guard checked, so
// a session that moved on in between is read and checked again.
func (s *Server) appendWhen(ctx context.Context, id string, batch []session.Event, guard func(session.Session) error) error {
	return s.appendBuilt(ctx, id, guard, func() ([]session.Event, error) { return batch, nil })
}

// appendBuilt is appendWhen with the batch built after each read the
// guard passes, so a batch that depends on the session, such as the end
// of a session with a pending wake, is built from the read it follows; an
// empty batch appends nothing.
func (s *Server) appendBuilt(ctx context.Context, id string, guard func(session.Session) error, build func() ([]session.Event, error)) error {
	var err error
	for range appendRetries {
		var sess session.Session
		if sess, err = s.o.Sessions.Get(ctx, id); err != nil {
			return err
		}
		if err := guard(sess); err != nil {
			return err
		}
		batch, berr := build()
		if berr != nil || len(batch) == 0 {
			return berr
		}
		session.Stamp(id, sess.LastSeq, batch)
		if _, err = s.o.Sessions.Append(ctx, id, sess.LastSeq, batch); err == nil {
			return nil
		}
		if !errors.Is(err, session.ErrSequenceConflict) {
			return err
		}
	}
	return err
}

// unended refuses an append to an ended session, which takes no more
// events.
func unended(sess session.Session) error {
	if sess.Status != session.StatusEnded {
		return nil
	}
	e := refuse(CodeConflict, "the session ended %s", sess.StopReason)
	e.err = errEnded
	return e
}

// requestWindow is how many of a log's last events sendAs reads first to
// find the session's last model request, which between turns is among
// the last few; it doubles the window until it finds one or the log
// begins.
const requestWindow = 64

// tail is what a send reads of the end of a session's log: when its last
// model request ended, the time its event was appended, on whichever
// thread it ran, made false for a session that has made none; and whether
// its last turn called a tool, on any thread (spec 061).
type tail struct {
	at    time.Time
	made  bool
	tools bool
}

// tailOf reads the end of sess's log backward, a window at a time, until
// it has found the last model request and decided whether the last turn,
// the header's, called a tool: at an agent.tool_use of that turn, or at an
// event of an earlier turn. A turn that called no tool is a few events.
func (s *Server) tailOf(ctx context.Context, sess session.Session) (tail, error) {
	var out tail
	scan := tailScan{turn: sess.Turn, toolsKnown: sess.Turn == 0}
	for end, window := sess.LastSeq, uint64(requestWindow); end > 0 && !scan.done(); window *= 2 {
		from := uint64(1)
		if end > window {
			from = end - window + 1
		}
		evs, err := s.o.Sessions.Events(ctx, sess.ID, from, int(end-from+1))
		if err != nil {
			return tail{}, err
		}
		for _, e := range slices.Backward(evs) {
			if scan.read(e); scan.done() {
				break
			}
		}
		end = from - 1
	}
	out.at, out.made, out.tools = scan.at, scan.made, scan.tools
	return out, nil
}

// tailOfCopy is tailOf over the events a fork copied, whose last turn is
// the one with the highest number among them.
func tailOfCopy(evs []session.Event) tail {
	scan := tailScan{}
	for _, e := range evs {
		scan.turn = max(scan.turn, e.Turn)
	}
	scan.toolsKnown = scan.turn == 0
	for _, e := range slices.Backward(evs) {
		if scan.read(e); scan.done() {
			break
		}
	}
	return tail{at: scan.at, made: scan.made, tools: scan.tools}
}

// tailScan is one backward read of a log's end: the last model request
// of a thread, and whether turn, the last, called a tool. A title's
// request is the harness's own, on a model the session's turns may not
// run, and warms no cache of theirs, so it is not the last (spec 083).
type tailScan struct {
	turn       int
	at         time.Time
	made       bool
	tools      bool
	toolsKnown bool
}

// read takes the next event, going backward.
func (t *tailScan) read(e session.Event) {
	if !t.made && e.Type == session.TypeModelRequest && session.Purpose(e) != session.PurposeTitle {
		t.at, t.made = e.Time, true
	}
	if t.toolsKnown {
		return
	}
	switch {
	case e.Turn == t.turn && e.Type == session.TypeAgentToolUse:
		t.tools, t.toolsKnown = true, true
	case e.Turn != 0 && e.Turn < t.turn:
		t.toolsKnown = true
	}
}

// done reports whether the read has what it looks for.
func (t *tailScan) done() bool { return t.made && t.toolsKnown }

// shape is a person's message as a question tells it (spec 061): the
// characters of its text, its files and images, and the web addresses in
// its text; and its content, whose words a question carries only as its
// opening, on a session that asks for it under the operator's ceiling
// (spec 063).
type shape struct {
	chars, attachments, links int
	content                   []lux.Block
}

// links finds a web address: http:// or https://, in any case, and at
// least one character that is not white space.
var links = regexp.MustCompile(`(?i)https?://\S`)

// shapeOf is the shape of a message of content, attaching files files.
func shapeOf(content []lux.Block, files int) shape {
	out := shape{attachments: files, content: content}
	for _, b := range content {
		switch b.Type {
		case ir.BlockText:
			out.chars += utf8.RuneCountInString(b.Text)
			out.links += len(links.FindAllStringIndex(b.Text, -1))
		case ir.BlockImage:
			out.attachments++
		}
	}
	return out
}

// fields are the shape as a question's fields, with whether the session's
// last turn called a tool.
func (sh shape) fields(toolsLastTurn bool) map[string]any {
	return map[string]any{"message_chars": sh.chars, "attachments": sh.attachments, "links": sh.links, "tools_last_turn": toolsLastTurn}
}

// messageShape is the fields of a message of content attaching files
// files, after a last turn that called a tool or not.
func messageShape(content []lux.Block, files int, toolsLastTurn bool) map[string]any {
	return shapeOf(content, files).fields(toolsLastTurn)
}

// The bounds of a message's opening (spec 063), in Unicode code points: a
// text of at most MaxMessageText is sent whole, and a longer one as its
// first MessageTextHead and its last MessageTextTail around openingGap.
// Its end is kept because a request often follows what it is about, such
// as a pasted log and then the question about it.
const (
	MaxMessageText  = 2000
	MessageTextHead = 1500
	MessageTextTail = 500
)

// openingGap is the line that stands in an opening for the text left out.
const openingGap = "\n…\n"

// MessageTextRule is the send route's sentence on a message's opening and
// its word to the authorizer (spec 063).
var MessageTextRule = fmt.Sprintf("An allow that names a model may also name message_text true, its ask for the opening of each later message: "+
	"the session keeps it on its model beside route as message_text by the same rules, an allow that names a model without it clears it, and a change of it alone appends session.model_changed by the service. "+
	"Where the installation sets TOPOS_AUTHORIZER_MESSAGE_TEXT, session.send of a person's user.message on a session whose model holds it carries message_text, "+
	"the text of the message's text blocks joined by a blank line, whole up to %d code points and otherwise its first %d, then a line holding …, then its last %d, absent when the message has no text; "+
	"the opening is built for the question and kept nowhere. "+
	"A user.message's payload may also carry askable, true when the client puts an authorizer's ask on the message to the person, so the authorizer may refuse the message to ask, "+
	"and answers, the ask, as a refusal of an earlier copy of the message named it, that the message is sent in answer to, a string of at most %d bytes with no space around it; "+
	"session.send carries each under its name, askable only when true, and no event keeps either. A value of another type, or an answers that is empty, longer or has space around it, is invalid_request.",
	MaxMessageText, MessageTextHead, MessageTextTail, MaxAnswers)

// opening is the opening of a message of content as a question carries
// it: the text of its text blocks joined by a blank line, bounded as
// MaxMessageText says; "" when it has no text. An empty block holds no
// text, so it adds no blank line. Images and files are not read.
func opening(content []lux.Block) string {
	var texts []string
	for _, b := range content {
		if b.Type == ir.BlockText && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	text := strings.Join(texts, "\n\n")
	if utf8.RuneCountInString(text) <= MaxMessageText {
		return text
	}
	head := 0
	for range MessageTextHead {
		_, size := utf8.DecodeRuneInString(text[head:])
		head += size
	}
	tail := len(text)
	for range MessageTextTail {
		_, size := utf8.DecodeLastRuneInString(text[:tail])
		tail -= size
	}
	return text[:head] + openingGap + text[tail:]
}

// sendAs reads a session and asks q's caller session.send about it: the
// one question the send route and a trigger's firing send by (spec 022).
// Beside fields the question carries the model the session stands on,
// the name it was asked by and the route chosen on the way, and the whole
// seconds since its last model request ended, absent before its first,
// which is what an authorizer that keeps a session on one model while a
// provider's cache is warm decides from (spec 038); and for a message, sh
// not nil, its shape and whether the session's last turn called a tool
// (spec 061), and its opening as askSend says (spec 063). change is the
// switch the allow made, nil when the model, its route, the ask for the
// opening and the reasoning level it names are the ones the session
// stands on: the model it names, checked by the rule a person's switch is
// checked by, with the name asked, at the level it names, "" being the
// agent's own, or the level the session had when it names none (spec
// 049). A level alone moves the level and keeps the model.
func (s *Server) sendAs(ctx context.Context, q asker, id string, fields map[string]any, sh *shape) (session.Session, sendChanges, error) {
	sess, err := s.o.Sessions.Get(ctx, id)
	if err != nil {
		return session.Session{}, sendChanges{}, err
	}
	cfg, err := s.agentConfig(ctx, sess)
	if err != nil {
		return session.Session{}, sendChanges{}, err
	}
	t, err := s.tailOf(ctx, sess)
	if err != nil {
		return session.Session{}, sendChanges{}, err
	}
	out, err := s.askSend(ctx, q, sess, cfg, fields, t, sh)
	if err != nil {
		return session.Session{}, sendChanges{}, err
	}
	return sess, out, nil
}

// askSend asks q's caller session.send about sess, an agent's session of
// configuration cfg, the end of whose log is t, and answers the changes
// the allow made, as sendAs describes. A question about a person's
// message, sh not nil, carries its shape, and its opening as message_text
// when the session's model asks for it and the operator's ceiling allows
// it (spec 063); the opening is built for the question and dropped with
// it. A fork that is sent its message in the same call asks it of the
// fork's header before the fork is written (spec 056).
func (s *Server) askSend(ctx context.Context, q asker, sess session.Session, cfg manifest.AgentConfig, fields map[string]any, t tail, sh *shape) (sendChanges, error) {
	old := standing(sess, cfg)
	all := maps.Clone(fields)
	all["model"] = old.Name
	if old.Via != "" {
		all["model_via"] = old.Via
	}
	if old.Route != "" {
		all["model_route"] = old.Route
	}
	if t.made {
		all["idle_seconds"] = max(int(s.o.Now().Sub(t.at)/time.Second), 0)
	}
	if sh != nil {
		maps.Copy(all, sh.fields(t.tools))
		if s.o.MessageText && old.MessageText {
			if text := opening(sh.content); text != "" {
				all["message_text"] = text
			}
		}
	}
	limits, err := q.limits(ctx, authorizer.ActionSessionSend, sessionResource(sess, all))
	if err != nil {
		return sendChanges{}, err
	}
	// A send's allow may name the session's network, which replaces its
	// base network before the next turn (spec 052); its instructions are
	// not read, since they sit in the prompt's cached prefix (spec 053).
	out := sendChanges{network: sentNetwork(sess, limits.Network)}
	// Its boundary replaces the session's, recorded with the network's
	// change, since the session keeps it as it keeps its network (spec
	// 101); one that names none keeps it.
	out.network = sentBoundary(sess, limits.Boundary, out.network)
	// Its connections replace the session's, none when it names none, so
	// a service connected or disconnected since reaches the next turn
	// (spec 069). A rollout's run takes none, whatever the allow names
	// (spec 077, "A run is isolated").
	conns, err := s.connections(limits.Connections)
	if err != nil {
		return sendChanges{}, err
	}
	if sess.Isolated() {
		conns = nil
	}
	if !session.SameConnections(sess.Connections, conns) {
		out.connections = &session.ConnectionsChanged{Connections: append([]session.Connection{}, conns...)}
	}
	next := old
	if limits.Model != "" && limits.Model != old.Name {
		m, overlay := cfg.SessionModel(limits.Model)
		if err := s.runnable(ctx, m, overlay); err != nil {
			return sendChanges{}, err
		}
		next.Name, next.Via = limits.Model, cmp.Or(old.Via, old.Name)
		if next.Via == next.Name {
			next.Via = ""
		}
	}
	// The route moves with any allow that names a model, the one the
	// session stands on included, so a route that moves alone is a change
	// of its own (spec 061); the ask for each message's opening moves with
	// it, so the log says when a session's words began and stopped
	// reaching the authorizer (spec 063).
	if limits.Model != "" {
		next.Route, next.MessageText = limits.Route, limits.MessageText
	}
	if r := limits.Reasoning; r != nil {
		next.Effort = cmp.Or(*r, cfg.Effort)
	}
	if next == old {
		return out, nil
	}
	by := session.Sender{Subject: session.AuthorizerSubject, Kind: session.SenderService}
	out.model = &session.ModelChanged{By: by, Old: old, New: next}
	return out, nil
}

// sendChanges are the changes an allow of a send made: the model, nil
// when it names the one the session stands on, the network, nil when it
// names none or the one the session runs, and the connections, nil when
// they are the session's.
type sendChanges struct {
	model       *session.ModelChanged
	network     *session.NetworkChanged
	connections *session.ConnectionsChanged
}

// events are the changes as the events a send appends before what it
// sent, each at time at: the model's change, the network's, then the
// connections'.
func (c sendChanges) events(at time.Time) ([]session.Event, error) {
	var out []session.Event
	if c.model != nil {
		changed, err := session.NewEvent(session.TypeModelChanged, *c.model, at)
		if err != nil {
			return nil, err
		}
		out = append(out, changed)
	}
	if c.network != nil {
		changed, err := session.NewEvent(session.TypeNetworkChanged, *c.network, at)
		if err != nil {
			return nil, err
		}
		out = append(out, changed)
	}
	if c.connections != nil {
		changed, err := session.NewEvent(session.TypeConnectionsChanged, *c.connections, at)
		if err != nil {
			return nil, err
		}
		out = append(out, changed)
	}
	return out, nil
}

// appendSent appends a sent event, after the model and network changes
// its allow made, as one batch: the turn the event starts runs on the new
// model and network, and a send that is refused changes nothing. check,
// when set, is held to the log the batch follows: the batch is appended
// after the sequence the check read, and when another writer appended
// first the log is read and checked again rather than followed, so an
// event that answers a call is never appended after something else
// answered it.
func (s *Server) appendSent(ctx context.Context, id string, changes sendChanges, ev session.Event, check func([]session.Event) error) (session.Event, error) {
	batch, err := changes.events(ev.Time)
	if err != nil {
		return session.Event{}, err
	}
	batch = append(batch, ev)
	if check == nil {
		err = s.appendBatch(ctx, id, batch)
	} else {
		err = s.appendChecked(ctx, id, batch, check)
	}
	if err != nil {
		return session.Event{}, err
	}
	return batch[len(batch)-1], nil
}

// appendChecked appends batch after the session's last event when check
// passes on the log up to it, as one conditional append: a sequence
// conflict reads the log and checks it again.
func (s *Server) appendChecked(ctx context.Context, id string, batch []session.Event, check func([]session.Event) error) error {
	var err error
	for range appendRetries {
		var sess session.Session
		if sess, err = s.o.Sessions.Get(ctx, id); err != nil {
			return err
		}
		if err := unended(sess); err != nil {
			return err
		}
		var evs []session.Event
		if evs, err = s.o.Sessions.Events(ctx, id, 1, 0); err != nil {
			return err
		}
		// The check reads the log the append follows: the events through
		// the header's last sequence, whatever was appended since.
		evs = slices.DeleteFunc(evs, func(e session.Event) bool { return e.Seq > sess.LastSeq })
		if err := check(evs); err != nil {
			return err
		}
		session.Stamp(id, sess.LastSeq, batch)
		if _, err = s.o.Sessions.Append(ctx, id, sess.LastSeq, batch); err == nil {
			return nil
		}
		if !errors.Is(err, session.ErrSequenceConflict) {
			return err
		}
	}
	return err
}

// personSender is the sender of what a caller writes: the verified
// subject, and the OAuth client of the verified token (spec 085). Every
// sender the API records for a caller is built here, so no body names
// either.
func personSender(c auth.Caller) session.Sender {
	return session.Sender{Subject: c.Subject, Kind: session.SenderPerson, Client: auth.ClientOf(c)}
}
