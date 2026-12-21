// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"testing"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"
)

// TestFinalTextJoinsAContinuedAnswer: the final text is the thread's
// latest message, with the parts before it that it continues, and with
// nothing of another thread or of an earlier answer.
func TestFinalTextJoinsAContinuedAnswer(t *testing.T) {
	l := &qlog{t: t}
	say := func(thread, id, continues string, texts ...string) {
		m := AgentMessage{Message: lux.Message{Role: ir.RoleAssistant}, ContinuationOf: continues}
		for _, s := range texts {
			m.Message.Blocks = append(m.Message.Blocks, lux.Block{Type: ir.BlockText, Text: s})
		}
		l.add(TypeAgentMessage, m)
		e := &l.evs[len(l.evs)-1]
		e.ID, e.Subagent = id, thread
	}
	if got := FinalText(nil, ""); got != "" {
		t.Fatalf("an empty log: %q", got)
	}
	say("", "evt_a", "", "Earlier.")
	say("", "evt_b", "", "Findings 1 to ")
	say("thr_1", "evt_x", "", "The reviewer's.")
	say("", "evt_c", "evt_b", "40, and 41", "")
	say("thr_1", "evt_y", "", "The reviewer's last.")
	say("", "evt_d", "evt_c", " to 45.", "Done.")
	if got := FinalText(l.evs, ""); got != "Findings 1 to 40, and 41 to 45.\nDone." {
		t.Errorf("a continued answer: %q", got)
	}
	if got := FinalText(l.evs, "thr_1"); got != "The reviewer's last." {
		t.Errorf("a thread's answer: %q", got)
	}
	// A part the log no longer shows ends the answer where it is known.
	if got := FinalText(l.evs[2:], ""); got != "40, and 41 to 45.\nDone." {
		t.Errorf("an answer without its first part: %q", got)
	}
}
