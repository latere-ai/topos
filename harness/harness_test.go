// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/models/dialect"
	"latere.ai/x/topos/session"
	"latere.ai/x/topos/test/stubs/luxstub"
)

var t0 = time.Date(2026, 9, 27, 10, 0, 0, 0, time.UTC)

// storeLog is a Log over a session.Store, as the runner provides one.
type storeLog struct {
	st   session.Store
	id   string
	mu   sync.Mutex
	last uint64
}

func (l *storeLog) Append(ctx context.Context, batch []session.Event) ([]session.Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	foreign, err := l.st.Events(ctx, l.id, l.last+1, 0)
	if err != nil {
		return nil, err
	}
	if n := len(foreign); n > 0 {
		l.last = foreign[n-1].Seq
	}
	session.Stamp(l.id, l.last, batch)
	last, err := l.st.Append(ctx, l.id, l.last, batch)
	if err != nil {
		return nil, err
	}
	l.last = last
	return foreign, nil
}

func (l *storeLog) PutBlob(ctx context.Context, r io.Reader) (session.Digest, error) {
	return l.st.PutBlob(ctx, l.id, r)
}

func (l *storeLog) Blob(ctx context.Context, d session.Digest) (io.ReadCloser, error) {
	return l.st.Blob(ctx, l.id, d)
}

// fakeTool is a tool whose behavior a test sets.
type fakeTool struct {
	name  string
	props tools.Properties
	run   func(c tools.Call) (tools.Result, error)
	// schema replaces the default input schema, whose properties are
	// all optional.
	schema string
	mu     sync.Mutex
	calls  []string
}

func (f *fakeTool) Definition() tools.Definition {
	schema := cmp.Or(f.schema, `{"type":"object","properties":{"text":{"type":"string"},"command":{"type":"string"}},"additionalProperties":false}`)
	return tools.Definition{Name: f.name, Description: "a test tool", InputSchema: jsontext.Value(schema)}
}
func (f *fakeTool) Properties() tools.Properties { return f.props }
func (f *fakeTool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, c.ID)
	f.mu.Unlock()
	if f.run != nil {
		return f.run(c)
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(c.Input, &in); err != nil {
		return tools.Result{}, err
	}
	return tools.Text(tools.OutcomeOK, "echo "+in.Text), nil
}

func (f *fakeTool) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeMachine is enough of a machine for the loop; the tools here do not
// touch it.
type fakeMachine struct {
	machine.Machine
	kind    string
	sandbox string
}

func (m fakeMachine) Info() machine.Info {
	return machine.Info{Kind: m.kind, Workdir: "/work", Sandbox: m.sandbox}
}

type env struct {
	t     *testing.T
	stub  *luxstub.Server
	store session.Store
	s     session.Session
	log   *storeLog
	h     *Harness
	cfg   Config
	echo  *fakeTool
	write *fakeTool
	hist  int
}

const model = "builder-model"

func price(s string) *models.Price {
	p, err := models.ParsePrice(s)
	if err != nil {
		panic(err)
	}
	return &p
}

func setup(t *testing.T, mut func(*Config)) *env {
	t.Helper()
	return setupSession(t, mut, nil)
}

// setupSession is setup with the session's header changed by header
// before the session is created.
func setupSession(t *testing.T, mut func(*Config), header func(*session.Session)) *env {
	t.Helper()
	e := &env{t: t, stub: luxstub.New(t), store: session.NewMemoryStore()}
	e.echo = &fakeTool{name: "echo", props: tools.Properties{Parallel: true, Effect: tools.EffectRead}}
	e.write = &fakeTool{name: "bash", props: tools.Properties{Effect: tools.EffectWrite}}
	reg := tools.NewRegistry()
	for _, ft := range []*fakeTool{e.echo, e.write} {
		if err := reg.AddBuiltin(ft); err != nil {
			t.Fatal(err)
		}
	}
	e.cfg = Config{
		Model:      &dialect.Model{},
		Connection: models.Connection{BaseURL: e.stub.URL() + "/anthropic", Model: model, Family: models.FamilyAnthropic},
		Entry:      models.Entry{Name: model, InputWindow: 200_000, MaxOutputTokens: 64_000, Pricing: &models.Pricing{Input: price("1"), Output: price("5")}},
		Machine:    fakeMachine{kind: machine.KindCella},
		Tools:      reg,
		Policy:     Policy{Mode: ModeConfirm},
		Clock:      func() time.Time { return t0 },
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}
	if mut != nil {
		mut(&e.cfg)
	}
	h, err := New(e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.h = h
	e.s = session.New(session.AgentRef{ID: session.NewID(session.PrefixAgent), Name: "builder", Version: 1},
		session.Sender{Subject: "usr_ada", Name: "Ada", Kind: session.SenderPerson}, session.RunnerHosted,
		session.Machine{Kind: machine.KindCella}, t0)
	if header != nil {
		header(&e.s)
	}
	if err := e.store.Create(t.Context(), e.s, nil); err != nil {
		t.Fatal(err)
	}
	e.log = &storeLog{st: e.store, id: e.s.ID}
	return e
}

// send appends a user message and a running status, as a client and the
// runner do before a turn.
func (e *env) send(ctx context.Context, text string) {
	e.t.Helper()
	msg, err := session.NewEvent(session.TypeUserMessage, session.UserMessage{Sender: e.s.Initiator, Content: []lux.Block{{Type: ir.BlockText, Text: text}}}, t0)
	if err != nil {
		e.t.Fatal(err)
	}
	e.appendEvents(ctx, msg)
	e.running(ctx)
}

func (e *env) running(ctx context.Context) {
	e.t.Helper()
	run, err := session.NewEvent(session.TypeSessionStatus, session.SessionStatus{Status: session.StatusRunning, Runner: &session.RunnerRef{ID: "run_1", Kind: session.RunnerHosted}}, t0)
	if err != nil {
		e.t.Fatal(err)
	}
	e.appendEvents(ctx, run)
}

func (e *env) appendEvents(ctx context.Context, evs ...session.Event) {
	e.t.Helper()
	if _, err := e.log.Append(ctx, evs); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) turn(ctx context.Context) Outcome {
	e.t.Helper()
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *env) events(ctx context.Context, typ session.Type) []session.Event {
	e.t.Helper()
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []session.Event
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func text(s string) ir.Block { return ir.Block{Type: ir.BlockText, Text: s} }

func call(id, name, args string) ir.Block {
	return ir.Block{Type: ir.BlockToolUse, ToolUse: &ir.ToolUse{ID: id, Name: name, Args: jsontext.Value(args)}}
}

func reply(stop ir.StopReason, blocks ...ir.Block) luxstub.Reply {
	return luxstub.Reply{Response: ir.Response{Model: model, Blocks: blocks, StopReason: stop, Usage: ir.Usage{InputTokens: 100, OutputTokens: 10}}}
}

func TestATurnRunsToolsAndEnds(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, text("Checking."), call("toolu_a", "echo", `{"text":"a"}`), call("toolu_b", "echo", `{"text":"b"}`)),
		luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("Done.")}, StopReason: ir.StopEndTurn}, Expect: func(r *ir.Request) error {
			last := r.Messages[len(r.Messages)-1]
			if len(last.Blocks) != 2 || last.Blocks[0].ToolResult == nil || last.Blocks[0].ToolResult.ToolUseID != "toolu_a" {
				return fmt.Errorf("the results did not come back in tool_use order: %+v", last)
			}
			return nil
		}},
	)
	e.send(ctx, "Echo two things.")
	out := e.turn(ctx)
	if out.Status != session.StatusIdle || out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if got := e.echo.ran(); len(got) != 2 {
		t.Fatalf("echo ran %v", got)
	}
	reqs := e.events(ctx, session.TypeModelRequest)
	if len(reqs) != 2 {
		t.Fatalf("%d model requests", len(reqs))
	}
	var mr session.ModelRequest
	if err := reqs[0].Decode(&mr); err != nil {
		t.Fatal(err)
	}
	if mr.Outcome != "ok" || mr.PromptVersion != "harness/3" || mr.RequestSHA256 == "" || mr.ResponseBlob == "" || mr.CostUSDMicro == nil || *mr.CostUSDMicro != 150 || mr.CostSource != models.CostCatalog {
		t.Fatalf("model.request %+v", mr)
	}
	if rc, err := e.store.Blob(ctx, e.s.ID, mr.ResponseBlob); err != nil {
		t.Fatalf("the raw response blob: %v", err)
	} else if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	h, err := e.store.Get(ctx, e.s.ID)
	if err != nil || h.Status != session.StatusIdle || h.Turn != 1 {
		t.Fatalf("header %+v, %v", h, err)
	}
	first := e.stub.Requests()[0].Request
	if first.MaxTokens == nil || *first.MaxTokens != OutputCap || mr.MaxTokens != OutputCap {
		t.Fatalf("max_tokens %v, recorded %d, want the output cap %d", first.MaxTokens, mr.MaxTokens, OutputCap)
	}
	// The system prompt ends with the date its turn opened on, after the
	// cache breakpoint on the block before it (spec 011).
	if n := len(first.System); n < 2 || !strings.Contains(first.System[0].Text, "You are an agent") || !first.System[n-2].CacheHint ||
		first.System[n-1].Text != dated(t0) || first.System[n-1].CacheHint {
		t.Fatalf("system prompt %+v", first.System)
	}
}

func TestNoStepCap(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	const steps = 200
	for i := range steps {
		e.stub.Script(model, reply(ir.StopToolUse, call(fmt.Sprintf("toolu_%d", i), "echo", `{"text":"x"}`)))
	}
	e.stub.Script(model, reply(ir.StopEndTurn, text("All done.")))
	e.send(ctx, "Loop.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if n := len(e.echo.ran()); n != steps {
		t.Fatalf("%d calls ran, want %d", n, steps)
	}
}

// asked is the max_tokens of each request the stub received, in order.
func (e *env) asked() []int64 {
	var out []int64
	for _, r := range e.stub.Requests() {
		var n int64
		if r.Request.MaxTokens != nil {
			n = *r.Request.MaxTokens
		}
		out = append(out, n)
	}
	return out
}

// modelRequests are the payloads of the log's model.request events.
func (e *env) modelRequests(ctx context.Context) []session.ModelRequest {
	e.t.Helper()
	var out []session.ModelRequest
	for _, ev := range e.events(ctx, session.TypeModelRequest) {
		var mr session.ModelRequest
		if err := ev.Decode(&mr); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, mr)
	}
	return out
}

// TestATruncatedCallNeverRuns: a response that stops mid call at the
// output cap is sent again at the model's output limit, and one that
// stops there too is continued: neither's call runs, and the
// continuation carries no tool_use of either.
func TestATruncatedCallNeverRuns(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopMaxTokens, text("Wri"), call("toolu_capped", "echo", `{"text":"x"}`)),
		reply(ir.StopMaxTokens, text("Writing"), call("toolu_cut", "echo", `{"text":"x"}`)),
		luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("Continued and done.")}, StopReason: ir.StopEndTurn}, Expect: func(r *ir.Request) error {
			last := r.Messages[len(r.Messages)-1]
			if !strings.Contains(last.Blocks[len(last.Blocks)-1].Text, "cut off at the output limit") {
				return errors.New("no continuation prompt")
			}
			for _, m := range r.Messages {
				for _, b := range m.Blocks {
					if b.Type == ir.BlockToolUse {
						return errors.New("the truncated tool_use was replayed")
					}
				}
			}
			return nil
		}},
	)
	e.send(ctx, "Write it.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if n := len(e.echo.ran()); n != 0 {
		t.Fatalf("a truncated call ran %d times", n)
	}
	msgs := e.events(ctx, session.TypeAgentMessage)
	var second session.AgentMessage
	if len(msgs) != 2 || msgs[1].Decode(&second) != nil || second.ContinuationOf != msgs[0].ID {
		t.Fatalf("%d messages, continuation_of %q, want %s", len(msgs), second.ContinuationOf, msgs[0].ID)
	}
	// The continuation asks the output limit the truncated response
	// reached, not the cap again.
	if got, want := e.asked(), []int64{OutputCap, e.cfg.Entry.MaxOutputTokens, e.cfg.Entry.MaxOutputTokens}; !slices.Equal(got, want) {
		t.Fatalf("max_tokens %v, want %v", got, want)
	}
}

// TestAResponseAtTheCapIsSentAgainAtTheLimit: a response that stops at
// the output cap is recorded as escalated, with no agent.message, and
// its request is sent again unchanged but for max_tokens, the model's
// output limit; the answer is the step's one message, not a
// continuation, both requests are spent, and the next step asks the cap
// again.
func TestAResponseAtTheCapIsSentAgainAtTheLimit(t *testing.T) {
	rec := &recorder{}
	e := setup(t, func(c *Config) { c.Observer = rec })
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopMaxTokens, text("The first half")),
		reply(ir.StopToolUse, text("The whole answer."), call("toolu_1", "echo", `{"text":"a"}`)),
		reply(ir.StopEndTurn, text("Done.")),
	)
	e.send(ctx, "Answer at length.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	limit := e.cfg.Entry.MaxOutputTokens
	if got, want := e.asked(), []int64{OutputCap, limit, OutputCap}; !slices.Equal(got, want) {
		t.Fatalf("max_tokens %v, want %v", got, want)
	}
	reqs := e.stub.Requests()
	if !reflect.DeepEqual(reqs[0].Request.Messages, reqs[1].Request.Messages) {
		t.Fatalf("the request sent again differs from the capped one:\n%+v\n%+v", reqs[0].Request.Messages, reqs[1].Request.Messages)
	}
	mrs := e.modelRequests(ctx)
	if len(mrs) != 3 || mrs[0].Outcome != "escalated" || mrs[0].MaxTokens != OutputCap || mrs[0].StopReason != ir.StopMaxTokens ||
		mrs[1].Outcome != "ok" || mrs[1].MaxTokens != limit {
		t.Fatalf("model.requests %+v", mrs)
	}
	evs := e.events(ctx, session.TypeModelRequest)
	if evs[0].Step != evs[1].Step {
		t.Fatalf("the request sent again is step %d, the capped one step %d", evs[1].Step, evs[0].Step)
	}
	msgs := e.events(ctx, session.TypeAgentMessage)
	var first session.AgentMessage
	if len(msgs) != 2 || msgs[0].Decode(&first) != nil || first.Request != evs[1].ID || first.Truncated || first.ContinuationOf != "" {
		t.Fatalf("%d messages, the first %+v", len(msgs), first)
	}
	if n := len(e.echo.ran()); n != 1 {
		t.Fatalf("the answer's call ran %d times", n)
	}
	if rec.resets != 1 {
		t.Fatalf("resets %d, want one for the capped response", rec.resets)
	}
	if got := session.Spent(e.all()); got != 3*150 {
		t.Fatalf("spent %d, want every request's cost", got)
	}
}

// TestAModelBelowTheCapAsksItsOwnLimit: a model whose output limit is
// under the cap asks its limit, and a response that stops there is
// continued at once, never sent again.
func TestAModelBelowTheCapAsksItsOwnLimit(t *testing.T) {
	const limit = OutputCap / 2
	e := setup(t, func(c *Config) { c.Entry.MaxOutputTokens = limit })
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopMaxTokens, text("Half")), reply(ir.StopEndTurn, text("And the rest.")))
	e.send(ctx, "Answer at length.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if got := e.asked(); !slices.Equal(got, []int64{limit, limit}) {
		t.Fatalf("max_tokens %v, want the model's %d", got, limit)
	}
	mrs := e.modelRequests(ctx)
	if len(mrs) != 2 || mrs[0].Outcome != "ok" || mrs[0].MaxTokens != limit {
		t.Fatalf("model.requests %+v", mrs)
	}
	msgs := e.events(ctx, session.TypeAgentMessage)
	var second session.AgentMessage
	if len(msgs) != 2 || msgs[1].Decode(&second) != nil || second.ContinuationOf != msgs[0].ID {
		t.Fatalf("%d messages, continuation_of %q", len(msgs), second.ContinuationOf)
	}
}

// TestThreeTruncationsEndWithOutputLimit: after the capped response is
// sent again, a turn continues MaxContinuations responses that stop at
// the output limit and ends at the next.
func TestThreeTruncationsEndWithOutputLimit(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	for range MaxContinuations + 2 {
		e.stub.Script(model, reply(ir.StopMaxTokens, text("more")))
	}
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopOutputLimit {
		t.Fatalf("outcome %+v", out)
	}
	errs := e.events(ctx, session.TypeSessionError)
	var se session.SessionError
	if len(errs) != 1 || errs[0].Decode(&se) != nil || se.Code != CodeOutputTruncated || !strings.Contains(se.Message, fmt.Sprint(MaxContinuations+1)) {
		t.Fatalf("session.error %+v", errs)
	}
	if n := len(e.events(ctx, session.TypeAgentMessage)); n != MaxContinuations+1 {
		t.Fatalf("%d messages, want one per response at the output limit", n)
	}
	if n := len(e.stub.Requests()); n != MaxContinuations+2 {
		t.Fatalf("%d requests", n)
	}
}

// TestTheSessionsPolicyDecides: a session that records its merged
// policy is decided by it, not by the agent's own: a read-only call the
// agent's confirm mode allows asks once the session's always_confirm
// names it.
func TestTheSessionsPolicyDecides(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"a"}`)))
	e.send(ctx, "Go.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.Policy = &session.Policy{Mode: string(ModeConfirm), AlwaysConfirm: []string{"echo"}, Thresholds: session.Thresholds{FlagAt: 0.3, AskAt: 0.5, BlockAt: 0.9}}
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.StopReason != session.StopToolConfirmation {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	var use session.AgentToolUse
	if err := e.events(ctx, session.TypeAgentToolUse)[0].Decode(&use); err != nil || use.Verdict != string(VerdictAsk) {
		t.Fatalf("the call's verdict %+v, %v", use, err)
	}
}

// TestRetriedStreamStoresFinalAttempt: a stream cut before its terminal
// frame is retried, and the agent.message holds the final attempt's
// response alone, with none of the cut attempt's partial output.
func TestRetriedStreamStoresFinalAttempt(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	r := reply(ir.StopEndTurn, text("a draft the cut stream carried"))
	r.Fail = &luxstub.Failure{Cut: true, Times: 1}
	r.Respond = func(_ *ir.Request, resp *ir.Response) { resp.Blocks = []ir.Block{text("the final answer")} }
	e.stub.Script(model, r)
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	msgs := e.events(ctx, session.TypeAgentMessage)
	if len(msgs) != 1 {
		t.Fatalf("%d agent messages", len(msgs))
	}
	var m session.AgentMessage
	if err := msgs[0].Decode(&m); err != nil {
		t.Fatal(err)
	}
	if len(m.Message.Blocks) != 1 || m.Message.Blocks[0].Text != "the final answer" {
		t.Fatalf("the stored message %+v", m.Message.Blocks)
	}
	var mr session.ModelRequest
	if err := e.events(ctx, session.TypeModelRequest)[0].Decode(&mr); err != nil || mr.Attempts != 2 {
		t.Fatalf("attempts %d, %v", mr.Attempts, err)
	}
}

func TestTransientErrorsAreRetried(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	r := reply(ir.StopEndTurn, text("ok"))
	r.Fail = &luxstub.Failure{Status: 529, Times: 2}
	e.stub.Script(model, r)
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	var mr session.ModelRequest
	if err := e.events(ctx, session.TypeModelRequest)[0].Decode(&mr); err != nil || mr.Attempts != 3 {
		t.Fatalf("attempts %d, %v", mr.Attempts, err)
	}
}

func TestAFailureKeepsEarlierEvents(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	fail := reply(ir.StopEndTurn, text("never"))
	fail.Fail = &luxstub.Failure{Status: 400, Times: 99, Body: `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`}
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"kept"}`)), fail)
	e.send(ctx, "Go.")
	out := e.turn(ctx)
	if out.StopReason != session.StopError || out.Detail != CodeModelError {
		t.Fatalf("outcome %+v", out)
	}
	if n := len(e.events(ctx, session.TypeToolResult)); n != 1 {
		t.Fatalf("%d earlier results kept", n)
	}
	reqs := e.events(ctx, session.TypeModelRequest)
	var mr session.ModelRequest
	if err := reqs[len(reqs)-1].Decode(&mr); err != nil || mr.Outcome != "error" || mr.Attempts != 1 || mr.MaxTokens != OutputCap {
		t.Fatalf("the failed request %+v, %v", mr, err)
	}
	var se session.SessionError
	if err := e.events(ctx, session.TypeSessionError)[0].Decode(&se); err != nil || se.Code != CodeModelError || se.Retryable {
		t.Fatalf("session.error %+v", se)
	}
}

func TestThinkingIsReplayedWithItsSignature(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, ir.Block{Type: ir.BlockThinking, Text: "plan", Signature: "sig-1"}, call("toolu_1", "echo", `{"text":"x"}`)),
		luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("done")}, StopReason: ir.StopEndTurn}, Expect: func(r *ir.Request) error {
			for _, m := range r.Messages {
				for _, b := range m.Blocks {
					if b.Type == ir.BlockThinking && b.Signature == "sig-1" && b.Text == "plan" {
						return nil
					}
				}
			}
			return errors.New("the thinking block was not replayed with its signature")
		}},
	)
	e.send(ctx, "Think.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
}

func TestTheBudgetStopsTheTurn(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	limit := int64(200)
	e.s.Budget.MaxCostUSDMicro = &limit
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("never")))
	e.send(ctx, "Spend.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.Budget.MaxCostUSDMicro = &limit
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.StopReason != session.StopBudget {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	if n := len(e.stub.Requests()); n != 1 {
		t.Fatalf("%d requests; the second should be refused before it is sent", n)
	}
}

func TestConfirmationsAndDenials(t *testing.T) {
	e := setup(t, func(c *Config) { c.Machine = fakeMachine{kind: machine.KindHost} })
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, call("toolu_w", "bash", `{"command":"make"}`), call("toolu_r", "echo", `{"text":"r"}`)),
		reply(ir.StopToolUse, call("toolu_w2", "bash", `{"command":"make install"}`)),
		reply(ir.StopEndTurn, text("done")),
	)
	e.send(ctx, "Build.")
	if out := e.turn(ctx); out.StopReason != session.StopToolConfirmation {
		t.Fatalf("outcome %+v", out)
	}
	if got := e.echo.ran(); len(got) != 1 || len(e.write.ran()) != 0 {
		t.Fatalf("before the confirmation: echo %v, shell %v", got, e.write.ran())
	}
	conf, err := session.NewEvent(session.TypeUserToolConfirmation, session.UserToolConfirmation{Sender: e.s.Initiator, ToolUseID: "toolu_w", Decision: session.DecisionAllow, Remember: "bash(make*)"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, conf)
	e.running(ctx)
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("after the confirmation %+v", out)
	}
	if got := e.write.ran(); len(got) != 2 {
		t.Fatalf("shell ran %v; the remembered pattern should allow the second call", got)
	}
	var use session.AgentToolUse
	if err := e.events(ctx, session.TypeAgentToolUse)[0].Decode(&use); err != nil || use.Verdict != "ask" || use.Risk == nil || use.Risk.Source != RiskSource {
		t.Fatalf("agent.tool_use %+v", use)
	}

	d := setup(t, func(c *Config) { c.Machine = fakeMachine{kind: machine.KindHost} })
	d.stub.Script(model, reply(ir.StopToolUse, call("toolu_x", "bash", `{"command":"rm -rf /"}`)), reply(ir.StopEndTurn, text("ok")))
	d.send(ctx, "Clean.")
	if out := d.turn(ctx); out.StopReason != session.StopToolConfirmation {
		t.Fatalf("outcome %+v", out)
	}
	deny, err := session.NewEvent(session.TypeUserToolConfirmation, session.UserToolConfirmation{Sender: d.s.Initiator, ToolUseID: "toolu_x", Decision: session.DecisionDeny, Note: "not that"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	d.appendEvents(ctx, deny)
	d.running(ctx)
	if out := d.turn(ctx); out.StopReason != session.StopEndTurn || len(d.write.ran()) != 0 {
		t.Fatalf("after a denial %+v, ran %v", out, d.write.ran())
	}
	var res session.ToolResult
	if err := d.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeDenied || !strings.Contains(res.Content[0].Text, "not that") {
		t.Fatalf("denied result %+v", res)
	}
}

func TestAnUnansweredAskKeepsWaiting(t *testing.T) {
	e := setup(t, func(c *Config) { c.Machine = fakeMachine{kind: machine.KindHost} })
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_w", "bash", `{"command":"make"}`)))
	e.send(ctx, "Build.")
	if out := e.turn(ctx); out.StopReason != session.StopToolConfirmation {
		t.Fatalf("outcome %+v", out)
	}
	e.running(ctx)
	if out := e.turn(ctx); out.StopReason != session.StopToolConfirmation || len(e.stub.Requests()) != 1 {
		t.Fatalf("a claim with no answer: %+v, %d requests", out, len(e.stub.Requests()))
	}
}

func TestPlanModeBlocksWrites(t *testing.T) {
	e := setup(t, func(c *Config) { c.Policy.Mode = ModePlan })
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_w", "bash", `{"command":"make"}`)), reply(ir.StopEndTurn, text("ok")))
	e.send(ctx, "Build.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn || len(e.write.ran()) != 0 {
		t.Fatalf("plan mode %+v, ran %v", out, e.write.ran())
	}
	var res session.ToolResult
	if err := e.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeBlocked {
		t.Fatalf("blocked result %+v", res)
	}
}

func TestInvalidCallsAreAnsweredWithoutRunning(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, call("toolu_u", "nope", `{}`), call("toolu_i", "echo", `{"text":5}`)),
		reply(ir.StopEndTurn, text("ok")),
	)
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	results := e.events(ctx, session.TypeToolResult)
	var a, b session.ToolResult
	if err := errors.Join(results[0].Decode(&a), results[1].Decode(&b)); err != nil {
		t.Fatal(err)
	}
	if a.Outcome != tools.OutcomeUnknownTool || b.Outcome != tools.OutcomeInvalidInput || !strings.Contains(b.Content[0].Text, "/text") {
		t.Fatalf("results %+v %+v", a, b)
	}
	if n := len(e.events(ctx, session.TypeAgentToolUse)); n != 0 {
		t.Fatalf("%d agent.tool_use for invalid calls", n)
	}
}

func TestAnInterruptStopsAtTheNextStep(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.echo.run = func(c tools.Call) (tools.Result, error) {
		in, err := session.NewEvent(session.TypeUserInterrupt, session.UserInterrupt{Sender: e.s.Initiator}, t0)
		if err != nil {
			return tools.Result{}, err
		}
		evs, err := e.store.Events(context.Background(), e.s.ID, 1, 0)
		if err != nil {
			return tools.Result{}, err
		}
		in.SessionID = e.s.ID
		in.Seq = evs[len(evs)-1].Seq + 1
		if _, err := e.store.Append(context.Background(), e.s.ID, in.Seq-1, []session.Event{in}); err != nil {
			return tools.Result{}, err
		}
		return tools.Text(tools.OutcomeOK, "done"), nil
	}
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("never")))
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopInterrupted {
		t.Fatalf("outcome %+v", out)
	}
	if n := len(e.stub.Requests()); n != 1 {
		t.Fatalf("%d requests after an interrupt", n)
	}
}

func TestResumeClosesACallWithNoResult(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	use, err := session.NewEvent(session.TypeAgentToolUse, session.AgentToolUse{ToolUseID: "toolu_lost", Name: "bash", Input: jsontext.Value(`{}`), Verdict: "allow"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := session.NewEvent(session.TypeAgentMessage, session.AgentMessage{Message: lux.Message{Role: ir.RoleAssistant, Blocks: []lux.Block{{Type: ir.BlockToolUse, ToolUse: &lux.ToolUse{ID: "toolu_lost", Name: "bash", Args: jsontext.Value(`{}`)}}}}, StopReason: ir.StopToolUse}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.send(ctx, "Go.")
	e.appendEvents(ctx, msg, use)
	e.running(ctx)
	e.stub.Script(model, luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("inspected")}, StopReason: ir.StopEndTurn}, Expect: func(r *ir.Request) error {
		last := r.Messages[len(r.Messages)-1]
		if last.Blocks[0].ToolResult == nil || !last.Blocks[0].ToolResult.IsError {
			return errors.New("the lost call was not closed as an error result")
		}
		return nil
	}})
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn || len(e.write.ran()) != 0 {
		t.Fatalf("outcome %+v, reran %v", out, e.write.ran())
	}
	var res session.ToolResult
	if err := e.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeUnknownEffect {
		t.Fatalf("result %+v", res)
	}
}

// TestAStepAndItsRefusedCallsAreOneBatch: the answer of a call the step
// refused is in the batch that appends the step, so a log that ends right
// after it holds an answer or a record of each of its calls.
func TestAStepAndItsRefusedCallsAreOneBatch(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, call("toolu_bad", "nosuchtool", `{}`), call("toolu_ok", "echo", `{"text":"a"}`)),
		reply(ir.StopEndTurn, text("ok")),
	)
	e.send(ctx, "Go.")
	var steps [][]session.Type
	log := hookedLog{e.log, func(batch []session.Event) {
		var types []session.Type
		for _, ev := range batch {
			types = append(types, ev.Type)
		}
		if slices.Contains(types, session.TypeAgentMessage) {
			steps = append(steps, types)
		}
	}}
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.RunTurn(ctx, s, evs, log); err != nil {
		t.Fatal(err)
	}
	want := []session.Type{session.TypeModelRequest, session.TypeAgentMessage, session.TypeAgentToolUse, session.TypeToolResult}
	if len(steps) != 2 || !slices.Equal(steps[0], want) {
		t.Fatalf("the steps' batches are %v, the first want %v", steps, want)
	}
}

// TestResumeAnswersARefusedCallThatLostItsAnswer: a log that ends between
// a step and the answers of the calls the step refused is continued. A
// call nothing records is answered as one that never ran, one the rules
// blocked as blocked, neither runs, and the next request holds a result
// for every call.
func TestResumeAnswersARefusedCallThatLostItsAnswer(t *testing.T) {
	e := setup(t, nil)
	reading := &fakeTool{name: "reading", props: tools.Properties{Effect: tools.EffectRead, Repeatable: true}}
	if err := e.cfg.Tools.AddBuiltin(reading); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	var blocks []lux.Block
	for id, name := range map[string]string{"toolu_bad": "nosuchtool", "toolu_blocked": "reading", "toolu_ok": "echo"} {
		blocks = append(blocks, lux.Block{Type: ir.BlockToolUse, ToolUse: &lux.ToolUse{ID: id, Name: name, Args: jsontext.Value(`{}`)}})
	}
	step := []session.Event{}
	for _, ev := range []struct {
		typ     session.Type
		payload any
	}{
		{session.TypeAgentMessage, session.AgentMessage{Message: lux.Message{Role: ir.RoleAssistant, Blocks: blocks}, StopReason: ir.StopToolUse}},
		{session.TypeAgentToolUse, session.AgentToolUse{ToolUseID: "toolu_blocked", Name: "reading", Input: jsontext.Value(`{}`), Verdict: string(VerdictBlock), Reason: "not here", Repeatable: true}},
		{session.TypeAgentToolUse, session.AgentToolUse{ToolUseID: "toolu_ok", Name: "echo", Input: jsontext.Value(`{}`), Verdict: string(VerdictAllow)}},
		{session.TypeToolResult, session.ToolResult{ToolUseID: "toolu_ok", Outcome: tools.OutcomeOK, Content: []lux.Block{{Type: ir.BlockText, Text: "echo"}}}},
	} {
		got, err := session.NewEvent(ev.typ, ev.payload, t0)
		if err != nil {
			t.Fatal(err)
		}
		step = append(step, got)
	}
	e.send(ctx, "Go.")
	e.appendEvents(ctx, step...)
	e.send(ctx, "Are you there?")
	e.stub.Script(model, luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("Yes.")}, StopReason: ir.StopEndTurn}, Expect: func(r *ir.Request) error {
		answered := map[string]bool{}
		for _, m := range r.Messages {
			for _, b := range m.Blocks {
				if b.ToolResult != nil {
					answered[b.ToolResult.ToolUseID] = true
				}
			}
		}
		if len(answered) != 3 {
			return fmt.Errorf("the request answers %v of three calls", answered)
		}
		return nil
	}})
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn || len(reading.ran()) != 0 {
		t.Fatalf("outcome %+v, ran %v", out, reading.ran())
	}
	outcomes := map[string]string{}
	for _, ev := range e.events(ctx, session.TypeToolResult) {
		var res session.ToolResult
		if err := ev.Decode(&res); err != nil {
			t.Fatal(err)
		}
		outcomes[res.ToolUseID] = res.Outcome
	}
	if outcomes["toolu_bad"] != tools.OutcomeCanceled || outcomes["toolu_blocked"] != tools.OutcomeBlocked || len(outcomes) != 3 {
		t.Fatalf("outcomes %v", outcomes)
	}
}

func TestClientToolsWaitForTheirResult(t *testing.T) {
	e := setup(t, nil)
	client := &fakeTool{name: "pick_color", props: tools.Properties{Client: true, Effect: tools.EffectNone}}
	if err := e.cfg.Tools.Add(client); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_c", "pick_color", `{}`)), reply(ir.StopEndTurn, text("blue it is")))
	e.send(ctx, "Pick.")
	if out := e.turn(ctx); out.StopReason != session.StopToolResult || len(client.ran()) != 0 {
		t.Fatalf("outcome %+v, ran %v", out, client.ran())
	}
	e.running(ctx)
	if out := e.turn(ctx); out.StopReason != session.StopToolResult {
		t.Fatalf("a claim before the client answered: %+v", out)
	}
	ans, err := session.NewEvent(session.TypeUserToolResult, session.UserToolResult{Sender: e.s.Initiator, ToolUseID: "toolu_c", Content: []lux.Block{{Type: ir.BlockText, Text: "blue"}}}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, ans)
	e.running(ctx)
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("after the client answered %+v", out)
	}
}

func TestNewRefusesAnIncompleteConfig(t *testing.T) {
	good := setup(t, nil).cfg
	for name, mut := range map[string]func(*Config){
		"no model":      func(c *Config) { c.Model = nil },
		"no machine":    func(c *Config) { c.Machine = nil },
		"no tools":      func(c *Config) { c.Tools = nil },
		"bad conn":      func(c *Config) { c.Connection.BaseURL = "" },
		"unknown model": func(c *Config) { c.Entry.MaxOutputTokens = 0 },
		"bad prompt":    func(c *Config) { c.PromptVersion = 99 },
	} {
		c := good
		mut(&c)
		if _, err := New(c); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	var coded *models.Coded
	c := good
	c.Entry.InputWindow = 0
	if _, err := New(c); !errors.As(err, &coded) || coded.Code != models.CodeUnknown {
		t.Fatalf("an unknown model: %v", err)
	}
}

type recorder struct {
	mu     sync.Mutex
	deltas int
	resets int
}

func (r *recorder) OnDelta(Delta) { r.mu.Lock(); r.deltas++; r.mu.Unlock() }
func (r *recorder) OnReset(string, int, int) {
	r.mu.Lock()
	r.resets++
	r.mu.Unlock()
}

func TestObserverSeesDeltasAndResets(t *testing.T) {
	rec := &recorder{}
	e := setup(t, func(c *Config) { c.Observer = rec })
	ctx := t.Context()
	r := reply(ir.StopEndTurn, text("hello"))
	r.Fail = &luxstub.Failure{Status: 503}
	e.stub.Script(model, r)
	e.send(ctx, "Hi.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if rec.deltas == 0 || rec.resets != 1 {
		t.Fatalf("deltas %d, resets %d", rec.deltas, rec.resets)
	}
}

func TestEndOnIdleAndRefusal(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopRefusal, text("I can't help with that.")))
	e.send(ctx, "Do the thing.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.EndOnIdle = true
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.Status != session.StatusEnded || out.StopReason != session.StopCompleted || out.Detail != "refusal" {
		t.Fatalf("outcome %+v, %v", out, err)
	}
}

func TestTheTurnDeadline(t *testing.T) {
	now := t0
	e := setup(t, func(c *Config) {
		c.TurnTimeout = time.Minute
		c.Clock = func() time.Time { return now }
	})
	ctx := t.Context()
	e.echo.run = func(tools.Call) (tools.Result, error) {
		now = now.Add(2 * time.Minute)
		return tools.Text(tools.OutcomeOK, "slow"), nil
	}
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("never")))
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopTurnLimit {
		t.Fatalf("outcome %+v", out)
	}

	w := setup(t, func(c *Config) { c.TurnTimeout = time.Second })
	r := reply(ir.StopEndTurn, text("never"))
	r.Fail = &luxstub.Failure{Status: 503, RetryAfter: "30", Times: 5}
	w.stub.Script(model, r)
	w.send(ctx, "Go.")
	if out := w.turn(ctx); out.StopReason != session.StopError {
		t.Fatalf("a retry that would pass the deadline: %+v", out)
	}
	if n := len(w.stub.Requests()); n != 1 {
		t.Fatalf("%d attempts; the wait would pass the deadline", n)
	}
}

func TestAToolFailureIsAResult(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.echo.run = func(tools.Call) (tools.Result, error) { return tools.Result{}, errors.New("disk full") }
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("noted")))
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	var res session.ToolResult
	if err := e.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeError || !res.IsError || !strings.Contains(res.Content[0].Text, "disk full") {
		t.Fatalf("result %+v", res)
	}
}

func TestMetaIsRecordedAndFoldedIntoState(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	var seen []tools.State
	e.echo.run = func(c tools.Call) (tools.Result, error) {
		seen = append(seen, c.State)
		r := tools.Text(tools.OutcomeOK, "ok")
		r.Meta = &tools.Meta{Path: "/work/a.txt", SHA256: "abc"}
		return r, nil
	}
	e.stub.Script(model,
		reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)),
		reply(ir.StopToolUse, call("toolu_2", "echo", `{"text":"y"}`)),
		reply(ir.StopEndTurn, text("done")),
	)
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if len(seen) != 2 || seen[1].Hashes["/work/a.txt"] != "abc" {
		t.Fatalf("state %+v", seen)
	}
}

func TestAnUnpricedModelUnderABudgetIsRefused(t *testing.T) {
	e := setup(t, func(c *Config) { c.Entry.Pricing = nil })
	ctx := t.Context()
	e.send(ctx, "Go.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	limit := int64(1000)
	s.Budget.MaxCostUSDMicro = &limit
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.StopReason != session.StopError || out.Detail != models.CodeUnpriced || len(e.stub.Requests()) != 0 {
		t.Fatalf("outcome %+v, %v, %d requests", out, err, len(e.stub.Requests()))
	}
}

func TestSleepAndStopText(t *testing.T) {
	if err := sleep(t.Context(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled sleep: %v", err)
	}
	if !strings.Contains((&errStop{Outcome{StopReason: session.StopBudget}}).Error(), "budget") {
		t.Fatal("errStop text")
	}
}

type failingLog struct{ *storeLog }

func (failingLog) Append(context.Context, []session.Event) ([]session.Event, error) {
	return nil, session.ErrLocked
}

func TestALostLeaseStopsTheTurn(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopEndTurn, text("hi")))
	e.send(ctx, "Go.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.RunTurn(ctx, s, evs, failingLog{e.log}); !errors.Is(err, session.ErrLocked) {
		t.Fatalf("a failing append: %v", err)
	}
}

func TestResumeRunsARepeatableCallAgain(t *testing.T) {
	e := setup(t, nil)
	sync := &fakeTool{name: "memory_sync", props: tools.Properties{Repeatable: true, Effect: tools.EffectWrite}}
	if err := e.cfg.Tools.AddBuiltin(sync); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	msg, err := session.NewEvent(session.TypeAgentMessage, session.AgentMessage{Message: lux.Message{Role: ir.RoleAssistant, Blocks: []lux.Block{{Type: ir.BlockToolUse, ToolUse: &lux.ToolUse{ID: "toolu_s", Name: "memory_sync", Args: jsontext.Value(`{}`)}}}}, StopReason: ir.StopToolUse}, t0)
	if err != nil {
		t.Fatal(err)
	}
	use, err := session.NewEvent(session.TypeAgentToolUse, session.AgentToolUse{ToolUseID: "toolu_s", Name: "memory_sync", Input: jsontext.Value(`{"text":"x"}`), Verdict: "allow", Repeatable: true}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.send(ctx, "Sync.")
	e.appendEvents(ctx, msg, use)
	e.running(ctx)
	e.stub.Script(model, reply(ir.StopEndTurn, text("synced")))
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn || len(sync.ran()) != 1 {
		t.Fatalf("outcome %+v, ran %v", out, sync.ran())
	}
}

func TestACancelDuringACallIsCanceled(t *testing.T) {
	e := setup(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.echo.run = func(tools.Call) (tools.Result, error) {
		cancel()
		return tools.Result{Content: []lux.Block{{Type: ir.BlockText, Text: "partial"}}}, nil
	}
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("never")))
	e.send(t.Context(), "Go.")
	s, err := e.store.Get(t.Context(), e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := e.store.Events(t.Context(), e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.StopReason != session.StopInterrupted {
		t.Fatalf("a canceled turn: %+v, %v", out, err)
	}
	var res session.ToolResult
	if err := e.events(t.Context(), session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeOK || res.Content[0].Text != "partial" {
		t.Fatalf("a call that finished before the cancel keeps its result: %+v, %v", res, err)
	}
	h, err := e.store.Get(t.Context(), e.s.ID)
	if err != nil || h.Status != session.StatusIdle {
		t.Fatalf("the header after a cancel: %+v, %v", h, err)
	}
}

func TestAConfirmedCallAnEarlierRunnerMayHaveStarted(t *testing.T) {
	e := setup(t, func(c *Config) { c.Machine = fakeMachine{kind: machine.KindHost} })
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_w", "bash", `{"command":"make"}`), call("toolu_gone", "bash", `{"command":"make"}`)))
	e.send(ctx, "Build.")
	if out := e.turn(ctx); out.StopReason != session.StopToolConfirmation {
		t.Fatalf("outcome %+v", out)
	}
	for _, id := range []string{"toolu_w", "toolu_gone"} {
		c, err := session.NewEvent(session.TypeUserToolConfirmation, session.UserToolConfirmation{Sender: e.s.Initiator, ToolUseID: id, Decision: session.DecisionAllow}, t0)
		if err != nil {
			t.Fatal(err)
		}
		e.appendEvents(ctx, c)
	}
	e.running(ctx)
	e.running(ctx)
	e.stub.Script(model, reply(ir.StopEndTurn, text("inspected")))
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn || len(e.write.ran()) != 0 {
		t.Fatalf("outcome %+v, ran %v", out, e.write.ran())
	}
	for _, ev := range e.events(ctx, session.TypeToolResult) {
		var res session.ToolResult
		if err := ev.Decode(&res); err != nil || res.Outcome != tools.OutcomeUnknownEffect {
			t.Fatalf("result %+v, %v", res, err)
		}
	}
}

func TestAConfirmedCallForAToolThatIsGone(t *testing.T) {
	e := setup(t, func(c *Config) { c.Machine = fakeMachine{kind: machine.KindHost} })
	ctx := t.Context()
	use, err := session.NewEvent(session.TypeAgentToolUse, session.AgentToolUse{ToolUseID: "toolu_old", Name: "retired", Input: jsontext.Value(`{}`), Verdict: "ask"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := session.NewEvent(session.TypeAgentMessage, session.AgentMessage{Message: lux.Message{Role: ir.RoleAssistant, Blocks: []lux.Block{{Type: ir.BlockToolUse, ToolUse: &lux.ToolUse{ID: "toolu_old", Name: "retired", Args: jsontext.Value(`{}`)}}}}, StopReason: ir.StopToolUse}, t0)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := session.NewEvent(session.TypeUserToolConfirmation, session.UserToolConfirmation{Sender: e.s.Initiator, ToolUseID: "toolu_old", Decision: session.DecisionAllow}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.send(ctx, "Go.")
	e.appendEvents(ctx, msg, use, conf)
	e.running(ctx)
	e.stub.Script(model, reply(ir.StopEndTurn, text("ok")))
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	var res session.ToolResult
	if err := e.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeUnknownTool {
		t.Fatalf("result %+v", res)
	}
}

// TestModelCredentialNeverLogged: the connection's credential reaches
// the gateway in a header, and no event and no blob of the session holds
// it, with every request's bytes captured.
func TestModelCredentialNeverLogged(t *testing.T) {
	const canary = "sk-canary-credential-6f1d2a9c"
	e := setup(t, func(c *Config) { c.Connection.Credential = canary })
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"a"}`)), reply(ir.StopEndTurn, text("done")))
	e.send(ctx, "Go.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.Capture.Requests = true
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.RunTurn(ctx, s, evs, e.log); err != nil {
		t.Fatal(err)
	}
	reqs := e.stub.Requests()
	if len(reqs) != 2 || reqs[0].Header.Get("X-Api-Key") != canary {
		t.Fatalf("the gateway saw %d requests, the first with key %q", len(reqs), reqs[0].Header.Get("X-Api-Key"))
	}
	all, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	blobs := 0
	for _, ev := range all {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), canary) {
			t.Errorf("event %d (%s) holds the credential", ev.Seq, ev.Type)
		}
		if ev.Type != session.TypeModelRequest {
			continue
		}
		var mr session.ModelRequest
		if err := ev.Decode(&mr); err != nil {
			t.Fatal(err)
		}
		for _, d := range []session.Digest{mr.RequestBlob, mr.ResponseBlob} {
			if d == "" {
				t.Fatalf("model.request %d names no request or response blob", ev.Seq)
			}
			rc, err := e.store.Blob(ctx, e.s.ID, d)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(rc)
			if cerr := rc.Close(); err != nil || cerr != nil {
				t.Fatal(errors.Join(err, cerr))
			}
			if strings.Contains(string(body), canary) {
				t.Errorf("blob %s holds the credential", d)
			}
			blobs++
		}
	}
	if blobs != 4 {
		t.Fatalf("%d blobs read, want the request and response of both steps", blobs)
	}
}

func TestCaptureKeepsTheRequestBytes(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopEndTurn, text("hi")))
	e.send(ctx, "Go.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.Capture.Requests = true
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.h.RunTurn(ctx, s, evs, e.log); err != nil {
		t.Fatal(err)
	}
	var mr session.ModelRequest
	if err := e.events(ctx, session.TypeModelRequest)[0].Decode(&mr); err != nil || mr.RequestBlob == "" {
		t.Fatalf("model.request %+v, %v", mr, err)
	}
	rc, err := e.store.Blob(ctx, e.s.ID, mr.RequestBlob)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	if cerr := rc.Close(); err != nil || cerr != nil {
		t.Fatal(errors.Join(err, cerr))
	}
	if session.DigestOf(b) != mr.RequestBlob || string(e.stub.Requests()[0].Body) != string(b) {
		t.Fatal("the captured request is not the bytes sent")
	}
}

func TestATurnRefusesALogItCannotFold(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.send(ctx, "Go.")
	future, err := session.NewEvent("future.kind", map[string]int{"n": 1}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, future)
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := e.h.RunTurn(ctx, s, evs, e.log); err != nil || out.StopReason != session.StopError || out.Detail != "schema_too_new" {
		t.Fatalf("an unknown event type: %+v, %v", out, err)
	}
	if h, err := e.store.Get(ctx, e.s.ID); err != nil || h.Status != session.StatusIdle || len(e.events(ctx, session.TypeSessionError)) != 1 {
		t.Fatalf("the header after a refused fold: %+v, %v", h, err)
	}

	r := setup(t, nil)
	r.send(ctx, "my token is abc")
	first, err := r.store.Events(ctx, r.s.ID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.Redact(ctx, r.s.ID, first[0].ID, r.s.Initiator, "leaked"); err != nil {
		t.Fatal(err)
	}
	s, err = r.store.Get(ctx, r.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	evs, err = r.store.Events(ctx, r.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	r.log.last = s.LastSeq
	noSecret := func(req *ir.Request) error {
		b, err := json.Marshal(req, models.ToProvider)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "token is abc") {
			return errors.New("the redacted value reached the model")
		}
		return nil
	}
	r.stub.Script(model,
		luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("Ada shared a credential, since removed.")}, StopReason: ir.StopEndTurn}, Expect: noSecret},
		luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("Carrying on.")}, StopReason: ir.StopEndTurn}, Expect: func(req *ir.Request) error {
			if err := noSecret(req); err != nil {
				return err
			}
			if !strings.Contains(req.Messages[0].Blocks[0].Text, "Summary of the conversation so far:") {
				return errors.New("the request does not open with the summary")
			}
			return nil
		}},
	)
	if out, err := r.h.RunTurn(ctx, s, evs, r.log); err != nil || out.StopReason != session.StopEndTurn {
		t.Fatalf("a turn over a redaction: %+v, %v", out, err)
	}
	cs := r.events(ctx, session.TypeContextCompacted)
	var c session.ContextCompacted
	if len(cs) != 1 || cs[0].Decode(&c) != nil || c.Cause != session.CauseRedaction || c.FromSeq > first[0].Seq || c.ToSeq < first[0].Seq {
		t.Fatalf("compaction %+v", c)
	}
}

func TestAHarnessFailureClosesTheTurn(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	e.send(ctx, "Go.")
	missing := session.DigestOf([]byte("never stored"))
	m, err := session.NewEvent(session.TypeSessionMachine, session.SessionMachine{Reason: "attached", Instructions: []session.Instructions{{Path: "/work/AGENTS.md", Blob: missing}}}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, m)
	out := e.turn(ctx)
	if out.StopReason != session.StopError || out.Detail != CodeInternal {
		t.Fatalf("outcome %+v", out)
	}
	var se session.SessionError
	if err := e.events(ctx, session.TypeSessionError)[0].Decode(&se); err != nil || se.Code != CodeInternal || !strings.Contains(se.Message, "instructions") {
		t.Fatalf("session.error %+v, %v", se, err)
	}
	if h, err := e.store.Get(ctx, e.s.ID); err != nil || h.Status != session.StatusIdle || h.StopReason != session.StopError {
		t.Fatalf("header %+v, %v", h, err)
	}
}

func TestAnInterruptCancelsAnInFlightRequest(t *testing.T) {
	intr := make(chan struct{})
	e := setup(t, func(c *Config) { c.Interrupt = func() <-chan struct{} { return intr } })
	ctx := t.Context()
	e.stub.Script(model, luxstub.Reply{Response: ir.Response{Model: model, Blocks: []ir.Block{text("too late")}, StopReason: ir.StopEndTurn}, Expect: func(*ir.Request) error {
		close(intr)
		time.Sleep(200 * time.Millisecond)
		return nil
	}})
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopInterrupted {
		t.Fatalf("outcome %+v", out)
	}
	var mr session.ModelRequest
	if err := e.events(ctx, session.TypeModelRequest)[0].Decode(&mr); err != nil || mr.Outcome != "canceled" {
		t.Fatalf("model.request %+v, %v", mr, err)
	}
	if n := len(e.events(ctx, session.TypeAgentMessage)); n != 0 {
		t.Fatalf("%d agent messages from a canceled request", n)
	}
	e.running(ctx)
	if out := e.turn(ctx); out.StopReason != session.StopInterrupted {
		t.Fatalf("a turn that starts with its channel closed %+v", out)
	}
}

func TestAnInterruptCancelsRunningCalls(t *testing.T) {
	intr := make(chan struct{})
	e := setup(t, func(c *Config) { c.Interrupt = func() <-chan struct{} { return intr } })
	e.echo.run = func(c tools.Call) (tools.Result, error) {
		close(intr)
		time.Sleep(100 * time.Millisecond)
		return tools.Result{}, nil
	}
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("never")))
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopInterrupted {
		t.Fatalf("outcome %+v", out)
	}
	var res session.ToolResult
	if err := e.events(ctx, session.TypeToolResult)[0].Decode(&res); err != nil || res.Outcome != tools.OutcomeCanceled {
		t.Fatalf("result %+v, %v", res, err)
	}
}

// TestAResponsesModelIsAskedToReplayItsReasoning: over OpenAI Responses
// the request asks for the encrypted reasoning the next turn carries
// back; over Anthropic Messages, whose thinking carries its signature,
// it does not.
func TestAResponsesModelIsAskedToReplayItsReasoning(t *testing.T) {
	for d, want := range map[ir.Dialect]bool{ir.DialectOpenAIResponses: true, ir.DialectAnthropicMessages: false} {
		e := setup(t, func(c *Config) {
			c.Connection.Dialect = d
			if d == ir.DialectOpenAIResponses {
				c.Connection.BaseURL = strings.TrimSuffix(c.Connection.BaseURL, "/anthropic") + "/openai"
				c.Connection.Family = models.FamilyOpenAI
			}
		})
		e.stub.Script(model, reply(ir.StopEndTurn, text("ok")))
		e.send(t.Context(), "Plan it.")
		if out := e.turn(t.Context()); out.StopReason != session.StopEndTurn {
			t.Fatalf("%s: %+v", d, out)
		}
		reqs := e.stub.Requests()
		if len(reqs) != 1 || reqs[0].Dialect != d {
			t.Fatalf("%s: %d requests", d, len(reqs))
		}
		if got := strings.Contains(string(reqs[0].Body), "reasoning.encrypted_content"); got != want {
			t.Errorf("%s: the body asks for the encrypted reasoning: %v, want %v: %s", d, got, want, reqs[0].Body)
		}
	}
}

// TestASpentBudgetAtTheGatewayStopsTheTurnWithBudget: the gateway's
// refusal for spend, an HTTP 429 like a rate limit, is asked once and
// stops the turn with budget, where a rate limit is retried.
func TestASpentBudgetAtTheGatewayStopsTheTurnWithBudget(t *testing.T) {
	for _, typ := range []string{"budget_exhausted", "spend_exceeded"} {
		e := setup(t, nil)
		e.stub.Script(model, luxstub.Reply{Response: ir.Response{Model: model}, Fail: &luxstub.Failure{Status: 429, Times: 9,
			Body: `{"type":"error","error":{"type":"` + typ + `","message":"The budget has nothing left for the window."}}`}})
		e.send(t.Context(), "Go.")
		out := e.turn(t.Context())
		if out.StopReason != session.StopBudget || out.Detail != typ {
			t.Fatalf("%s: %+v", typ, out)
		}
		var mr session.ModelRequest
		if err := e.events(t.Context(), session.TypeModelRequest)[0].Decode(&mr); err != nil || mr.Attempts != 1 {
			t.Fatalf("%s: the refusal was asked %d times, %v", typ, mr.Attempts, err)
		}
		var se session.SessionError
		if err := e.events(t.Context(), session.TypeSessionError)[0].Decode(&se); err != nil || se.Code != typ || se.Retryable {
			t.Fatalf("%s: session.error %+v, %v", typ, se, err)
		}
	}
}

// TestAResumedSessionContinuesTheTurn: after a budget stop, a
// session.resumed with a raised cap is the input the next claim acts
// on, and the turn continues from where it stopped with no message.
func TestAResumedSessionContinuesTheTurn(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	limit := int64(200)
	e.s.Budget.MaxCostUSDMicro = &limit
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_1", "echo", `{"text":"x"}`)), reply(ir.StopEndTurn, text("done")))
	e.send(ctx, "Spend.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.Budget.MaxCostUSDMicro = &limit
	evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := e.h.RunTurn(ctx, s, evs, e.log); err != nil || out.StopReason != session.StopBudget {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	raised := int64(1_000_000)
	resumed, err := session.NewEvent(session.TypeSessionResumed, session.SessionResumed{By: e.s.Initiator, Reason: "budget_raised", MaxCostUSDMicro: &raised}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, resumed)
	if evs, err = e.store.Events(ctx, e.s.ID, 1, 0); err != nil || !session.HasPendingInput(evs) {
		t.Fatalf("no pending input after session.resumed: %v", err)
	}
	e.running(ctx)
	if s, err = e.store.Get(ctx, e.s.ID); err != nil {
		t.Fatal(err)
	}
	if s.Budget.MaxCostUSDMicro == nil || *s.Budget.MaxCostUSDMicro != raised {
		t.Fatalf("the header's budget %v, want the raised cap", s.Budget.MaxCostUSDMicro)
	}
	if evs, err = e.store.Events(ctx, e.s.ID, 1, 0); err != nil {
		t.Fatal(err)
	}
	out, err := e.h.RunTurn(ctx, s, evs, e.log)
	if err != nil || out.StopReason != session.StopEndTurn {
		t.Fatalf("the resumed turn: %+v, %v", out, err)
	}
	if n := len(e.stub.Requests()); n != 2 {
		t.Fatalf("%d requests, want the one refused before the stop to be sent after the resume", n)
	}
}

// TestAForkDoesNotStartBashInItsParentsDirectory: bash's directory in a
// fork's copied log was reported on its parent's machine, so a fork's
// call starts in its own working directory, while a session's own
// directory, one it reported itself, is kept.
func TestAForkDoesNotStartBashInItsParentsDirectory(t *testing.T) {
	var dirs []string
	e := setup(t, nil)
	e.write.run = func(c tools.Call) (tools.Result, error) {
		dirs = append(dirs, c.State.Dir)
		return tools.Text(tools.OutcomeOK, "ran"), nil
	}
	ctx := t.Context()
	meta, err := json.Marshal(tools.Meta{Dir: "/parent/sub"})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := session.NewEvent(session.TypeToolResult, session.ToolResult{ToolUseID: "toolu_p", Outcome: tools.OutcomeOK, Meta: meta}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, moved)
	copied := e.events(ctx, session.TypeToolResult)[0].Seq
	run := func(id string, fork bool) {
		e.send(ctx, "Run it.")
		e.stub.Script(model, reply(ir.StopToolUse, call(id, "bash", `{"command":"pwd"}`)), reply(ir.StopEndTurn, text("Ran.")))
		s, err := e.store.Get(ctx, e.s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if fork {
			s.Parent = &session.Parent{SessionID: "ses_parent", Seq: copied}
		}
		evs, err := e.store.Events(ctx, e.s.ID, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.h.RunTurn(ctx, s, evs, e.log); err != nil {
			t.Fatal(err)
		}
	}
	run("toolu_fork", true)
	run("toolu_own", false)
	if len(dirs) != 2 || dirs[0] != "" || dirs[1] != "/parent/sub" {
		t.Fatalf("bash started in %q; want the fork's own working directory, then the session's own directory", dirs)
	}
}
