// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"slices"
	"testing"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/session"
)

// slowTool is a tool whose call runs until its context ends or, much
// later, by itself.
type slowTool struct {
	*fakeTool
	started chan struct{}
	moved   bool
}

const slowCall = 20 * time.Second

func (s *slowTool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	close(s.started)
	select {
	case <-ctx.Done():
		return tools.Result{}, ctx.Err()
	case <-c.MoveNow:
		s.moved = true
		return tools.Text(tools.OutcomeOK, "moved to the background"), nil
	case <-time.After(slowCall):
		return tools.Text(tools.OutcomeOK, "built"), nil
	}
}

// approved is a session whose model asked for a bash call, toolu_w, that a
// person then allowed: the next turn starts by running it.
func approved(t *testing.T, mut func(*Config)) (*env, *slowTool) {
	t.Helper()
	slow := &slowTool{fakeTool: &fakeTool{name: tools.NameBash, props: tools.Properties{Effect: tools.EffectWrite}}, started: make(chan struct{})}
	e := setup(t, func(c *Config) {
		c.Machine = fakeMachine{kind: machine.KindHost}
		c.Tools = tools.NewRegistry()
		if err := c.Tools.AddBuiltin(slow); err != nil {
			t.Fatal(err)
		}
		mut(c)
	})
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, call("toolu_w", tools.NameBash, `{"command":"make"}`)), reply(ir.StopEndTurn, text("On 9000.")))
	e.send(ctx, "Build it.")
	if out := e.turn(ctx); out.StopReason != session.StopToolConfirmation {
		t.Fatalf("the call was not held: %+v", out)
	}
	conf, err := session.NewEvent(session.TypeUserToolConfirmation, session.UserToolConfirmation{Sender: e.s.Initiator, ToolUseID: "toolu_w", Decision: session.DecisionAllow}, t0)
	if err != nil {
		t.Fatal(err)
	}
	e.appendEvents(ctx, conf)
	e.running(ctx)
	return e, slow
}

func answers(t *testing.T, e *env) []string {
	t.Helper()
	var out []string
	for _, ev := range e.events(t.Context(), session.TypeToolResult) {
		var r session.ToolResult
		if err := ev.Decode(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r.ToolUseID+" "+r.Outcome)
	}
	return out
}

// TestAStopEndsAnApprovedCall: a call a person allowed runs at the start of
// the next turn, and a stop ends it as it ends any running call.
func TestAStopEndsAnApprovedCall(t *testing.T) {
	intr := make(chan struct{})
	e, slow := approved(t, func(c *Config) { c.Interrupt = func() <-chan struct{} { return intr } })
	go func() { <-slow.started; close(intr) }()
	began := time.Now()
	out := e.turn(t.Context())
	if out.StopReason != session.StopInterrupted || time.Since(began) > slowCall/2 {
		t.Fatalf("outcome %+v after %s", out, time.Since(began))
	}
	if got := answers(t, e); !slices.Equal(got, []string{"toolu_w " + tools.OutcomeCanceled}) {
		t.Fatalf("results %v", got)
	}
}

// TestSendNowMovesAnApprovedCall: a message sent to be read now asks a
// call a person allowed to move, and the turn goes on to read it.
func TestSendNowMovesAnApprovedCall(t *testing.T) {
	now := make(chan session.Event, 4)
	e, slow := approved(t, sendNow(now))
	go func() { <-slow.started; now <- e.says(e.s.Initiator, "Use port 9000.", true) }()
	out := e.turn(t.Context())
	if out.StopReason != session.StopEndTurn || !slow.moved {
		t.Fatalf("outcome %+v, moved %v", out, slow.moved)
	}
	b := e.bodies()
	if !before(b[len(b)-1], "moved to the background", "Use port 9000.") {
		t.Fatalf("the request after the move: %s", b[len(b)-1])
	}
}

// TestAStopRunsNoLaterCallOfTheStep: the calls of a step that had not
// started when a stop arrived are answered as canceled and do not run.
func TestAStopRunsNoLaterCallOfTheStep(t *testing.T) {
	intr := make(chan struct{})
	e := setup(t, func(c *Config) {
		c.Interrupt = func() <-chan struct{} { return intr }
		c.Policy = Policy{Mode: ModeConfirm, AlwaysAllow: []string{"bash(*)"}}
	})
	e.write.run = func(c tools.Call) (tools.Result, error) {
		if c.ID != "toolu_1" {
			return tools.Text(tools.OutcomeOK, "done"), nil
		}
		close(intr)
		time.Sleep(100 * time.Millisecond)
		return tools.Text(tools.OutcomeOK, "done"), nil
	}
	e.stub.Script(model,
		reply(ir.StopToolUse, call("toolu_1", "bash", `{"command":"make"}`), call("toolu_2", "bash", `{"command":"make install"}`), call("toolu_3", "echo", `{"text":"x"}`)),
		reply(ir.StopEndTurn, text("never")))
	e.send(t.Context(), "Go.")
	if out := e.turn(t.Context()); out.StopReason != session.StopInterrupted {
		t.Fatalf("outcome %+v", out)
	}
	if ran := slices.Concat(e.write.ran(), e.echo.ran()); !slices.Equal(ran, []string{"toolu_1"}) {
		t.Fatalf("calls that ran: %v", ran)
	}
	want := []string{"toolu_1 " + tools.OutcomeOK, "toolu_2 " + tools.OutcomeCanceled, "toolu_3 " + tools.OutcomeCanceled}
	if got := answers(t, e); !slices.Equal(got, want) {
		t.Fatalf("results %v, want %v", got, want)
	}
}

// TestAStopEndsASummary: a stop ends the request for a summary at once. The
// request is recorded as canceled and nothing of the conversation is
// replaced.
func TestAStopEndsASummary(t *testing.T) {
	intr := make(chan struct{})
	e := setup(t, func(c *Config) {
		c.Entry.InputWindow = 8000
		c.Interrupt = func() <-chan struct{} { return intr }
	})
	ctx := t.Context()
	e.history(ctx, 8000, 8000, 8000, 8000, 40)
	summary := reply(ir.StopEndTurn, text("Ada asked for the list."))
	summary.Expect = func(*ir.Request) error {
		close(intr)
		time.Sleep(200 * time.Millisecond)
		return nil
	}
	e.stub.Script(model, summary, reply(ir.StopEndTurn, text("never")))
	if out := e.turn(ctx); out.StopReason != session.StopInterrupted {
		t.Fatalf("outcome %+v", out)
	}
	if cs := e.compactions(ctx); len(cs) != 0 {
		t.Fatalf("compactions %+v", cs)
	}
	if errs := e.events(ctx, session.TypeSessionError); len(errs) != 0 {
		t.Fatalf("a stop was recorded as an error: %s", errs[0].Payload)
	}
	var mr session.ModelRequest
	if mrs := e.events(ctx, session.TypeModelRequest); len(mrs) != 1 {
		t.Fatalf("%d requests recorded", len(mrs))
	} else if err := mrs[0].Decode(&mr); err != nil || mr.Outcome != "canceled" {
		t.Fatalf("model.request %+v, %v", mr, err)
	}
}
