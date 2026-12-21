// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"sync/atomic"
	"testing"

	"latere.ai/x/pkg/llmdialect/ir"

	"latere.ai/x/topos/harness"
	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/session"
	"latere.ai/x/topos/session/dir"
)

// overtakenStore is the fixture's store that, once armed, lets another
// writer append in the moment before the append it is asked for.
type overtakenStore struct {
	*dir.Store
	armed atomic.Bool
	write func(context.Context)
}

func (o *overtakenStore) Append(ctx context.Context, id string, after uint64, evs []session.Event) (uint64, error) {
	if o.armed.CompareAndSwap(true, false) {
		o.write(ctx)
	}
	return o.Store.Append(ctx, id, after, evs)
}

// arming is the echo tool that arms the store as it answers, so another
// writer's event lands in the moment before its result is appended.
type arming struct {
	echo
	st  *overtakenStore
	ran *atomic.Int32
}

func (a arming) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	a.ran.Add(1)
	a.st.armed.Store(true)
	return a.echo.Run(ctx, c)
}

// TestAMessageThatOvertakesAResultStopsNoTurn: a person's message that
// lands between the runner's read of the log and its append of a call's
// result comes before the result in the log, the call runs once, and the
// turn goes on to its end with the message read.
func TestAMessageThatOvertakesAResultStopsNoTurn(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	st := &overtakenStore{Store: f.store, write: func(ctx context.Context) { f.message(ctx, "By the way, use tabs.") }}
	var ran atomic.Int32
	o := f.r.o
	o.Store = st
	inner := o.Harness
	o.Harness = func(ctx context.Context, s session.Session) (harness.Config, error) {
		c, err := inner(ctx, s)
		if err != nil {
			return c, err
		}
		c.Tools = tools.NewRegistry()
		return c, c.Tools.AddBuiltin(arming{st: st, ran: &ran})
	}
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	f.stub.Script(model,
		reply(ir.Block{Type: ir.BlockToolUse, ToolUse: &ir.ToolUse{ID: "toolu_1", Name: "echo", Args: jsontext.Value(`{}`)}}),
		reply(ir.Block{Type: ir.BlockText, Text: "Done, with tabs."}),
	)
	f.message(ctx, "Echo.")
	out, err := r.Drive(ctx, f.s.ID)
	if err != nil || out.StopReason != session.StopEndTurn {
		t.Fatalf("the turn stopped %q: %v", out.StopReason, err)
	}
	if ran.Load() != 1 || f.count(ctx, session.TypeToolResult) != 1 {
		t.Fatalf("the call ran %d times and has %d results", ran.Load(), f.count(ctx, session.TypeToolResult))
	}
	evs, err := f.store.Events(ctx, f.s.ID, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if session.PendingWaiting(evs) {
		t.Fatal("the message is still waiting after the turn")
	}
}

// TestAClaimThatAnEndOvertookAppendsNothing: a claim refused for an end
// that landed between its read and its append is decided again over that
// end, and an append the log keeps refusing is given up.
func TestAClaimThatAnEndOvertookAppendsNothing(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.message(ctx, "hello")
	s, err := f.store.Get(ctx, f.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := &overtakenStore{Store: f.store, write: func(ctx context.Context) {
		f.send(ctx, session.TypeSessionStatus, session.SessionStatus{Status: session.StatusEnded, StopReason: session.StopCanceled})
	}}
	st.armed.Store(true)
	if err := f.r.running(ctx, NewLog(st, s.ID, s.LastSeq)); !errors.Is(err, ErrEnded) {
		t.Fatalf("a claim an end overtook: %v, want ErrEnded", err)
	}
	stuck := &racingStore{Store: f.store, f: f, raced: true, refuses: appendTries}
	e, err := session.NewEvent(session.TypeSessionError, session.SessionError{Code: "x", Message: "x"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewLog(stuck, s.ID, 0).Append(ctx, []session.Event{e}); !errors.Is(err, session.ErrSequenceConflict) {
		t.Fatalf("a log that keeps moving: %v", err)
	}
}
