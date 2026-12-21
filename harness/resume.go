// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"strings"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/session"
)

// pendingCall is an agent.tool_use of the thread with no result yet.
type pendingCall struct {
	use          session.AgentToolUse
	seq          uint64
	confirmation *session.UserToolConfirmation
	// runsAfter counts the session.status running events after the
	// confirmation: the current claim appends one, so a second means an
	// earlier runner may have started the call.
	runsAfter int
	// message is the person's message that denied a call waiting for a
	// confirmation (spec 012): the first one appended after the call's
	// agent.tool_use while no confirmation had answered it.
	message *session.UserMessage
	// asked is the time of the call's agent.tool_use, and confirmed of
	// its confirmation, zero without one: how long the call waited (spec
	// 101).
	asked, confirmed time.Time
}

// openCalls returns the thread's calls without a tool.result or a
// user.tool_result, in the order they were decided, each with what a
// person answered it by: a confirmation, or a message that denied it.
func openCalls(log []session.Event, thread string) []pendingCall {
	// A result answers its call whether or not it was redacted since: a
	// redaction removes what the result held, not that the call returned.
	answered := map[string]bool{}
	for _, e := range log {
		if id := e.Answers(); id != "" && e.Subagent == thread {
			answered[id] = true
		}
	}
	var open []pendingCall
	index := map[string]int{}
	for _, e := range log {
		if e.Redacted() {
			continue
		}
		switch {
		case e.Type == session.TypeAgentToolUse && e.Subagent == thread:
			var p session.AgentToolUse
			if e.Decode(&p) != nil || answered[p.ToolUseID] {
				continue
			}
			index[p.ToolUseID] = len(open)
			open = append(open, pendingCall{use: p, seq: e.Seq, asked: e.Time})
		case e.Type == session.TypeUserToolConfirmation:
			var p session.UserToolConfirmation
			if e.Decode(&p) != nil {
				continue
			}
			// A message that denied the call stands: a confirmation
			// appended after it answers nothing.
			if i, ok := index[p.ToolUseID]; ok && open[i].message == nil {
				open[i].confirmation = &p
				open[i].runsAfter = 0
				open[i].confirmed = e.Time
			}
		case e.Type == session.TypeUserMessage:
			// A person's message is in the session's own thread and denies
			// the waiting calls of every thread, so it is read whatever
			// thread the calls are of.
			var p session.UserMessage
			if e.Decode(&p) != nil || p.Sender.Kind != session.SenderPerson {
				continue
			}
			for i := range open {
				if open[i].use.Verdict == string(VerdictAsk) && open[i].confirmation == nil && open[i].message == nil {
					open[i].message = &p
				}
			}
		case e.Type == session.TypeSessionStatus:
			var p session.SessionStatus
			if e.Decode(&p) != nil || p.Status != session.StatusRunning {
				continue
			}
			for i := range open {
				if open[i].confirmation != nil {
					open[i].runsAfter++
				}
			}
		}
	}
	return open
}

// unrecorded are the calls of the thread's messages that no
// agent.tool_use records and no result answers: calls refused before they
// were decided, in a step whose log ends before their answers. A message
// cut off at the output limit is passed over, since the fold leaves its
// calls out.
func unrecorded(log []session.Event, thread string) []lux.ToolUse {
	known := map[string]bool{}
	var messages []session.AgentMessage
	for _, e := range log {
		if e.Subagent != thread {
			continue
		}
		if id := e.Answers(); id != "" {
			known[id] = true
		}
		if e.Redacted() {
			continue
		}
		switch e.Type {
		case session.TypeAgentToolUse:
			var p session.AgentToolUse
			if e.Decode(&p) == nil {
				known[p.ToolUseID] = true
			}
		case session.TypeAgentMessage:
			var p session.AgentMessage
			if e.Decode(&p) == nil && !p.Truncated {
				messages = append(messages, p)
			}
		}
	}
	var out []lux.ToolUse
	for _, m := range messages {
		for _, b := range m.Message.Blocks {
			if b.Type == ir.BlockToolUse && b.ToolUse != nil && !known[b.ToolUse.ID] {
				known[b.ToolUse.ID] = true
				out = append(out, *b.ToolUse)
			}
		}
	}
	return out
}

// note is the text of a message that denied a call, which the call's
// result gives the model as the person's note.
func note(m session.UserMessage) string {
	var parts []string
	for _, b := range m.Content {
		if b.Type == ir.BlockText && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
	}
	return strings.Join(parts, "\n")
}

// waits are the kinds of answer a step still waits for once every call
// that could be settled is.
type waits struct{ confirmation, question, result bool }

// paused records the wait a paused call left: a thread's, or a
// question's.
func (w *waits) paused(err error) {
	switch pauseReason(err) {
	case session.StopToolConfirmation:
		w.confirmation = true
	case session.StopQuestion:
		w.question = true
	case session.StopToolResult:
		w.result = true
	}
}

// reason is the stop reason the session goes idle with, and false when
// nothing waits. Several kinds may wait at once and the reason names one
// of them, a confirmation before a question before a client's result; a
// client finds what is open from the log.
func (w waits) reason() (session.StopReason, bool) {
	switch {
	case w.confirmation:
		return session.StopToolConfirmation, true
	case w.question:
		return session.StopQuestion, true
	case w.result:
		return session.StopToolResult, true
	}
	return "", false
}

// rememberedPatterns are the allow patterns people added with remember
// on their confirmations, in the order they answered.
func rememberedPatterns(log []session.Event) []string {
	var out []string
	for _, e := range log {
		if e.Type != session.TypeUserToolConfirmation || e.Redacted() {
			continue
		}
		var p session.UserToolConfirmation
		if e.Decode(&p) == nil && p.Decision == session.DecisionAllow && p.Remember != "" {
			out = append(out, p.Remember)
		}
	}
	return out
}

// forwardAnswer tells a learning decider a person's confirmation as the
// answer to the call toolUseID (spec 037): the confirmation of an asked
// call, or of a network approval that call's connection raised, with how
// the person answered and how long it waited from the event that asked,
// at asked, to the confirmation's own, at answered, in the log's time
// (spec 101). It is best effort: the call or the approval is settled as
// it would be without a decision service, whatever the decider says.
func (t *turn) forwardAnswer(ctx context.Context, toolUseID string, c session.UserToolConfirmation, asked, answered time.Time) {
	l, ok := t.h.decider().(Learner)
	if !ok {
		return
	}
	_ = l.Answered(ctx, t.s, toolUseID, answerOf(c, answered.Sub(asked).Milliseconds()))
}
