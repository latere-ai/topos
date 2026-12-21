// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"slices"
	"strings"

	"latere.ai/x/pkg/llmdialect/ir"
)

// FinalText is the text of a thread's latest agent.message, thread empty
// for the session's own. A response that stopped at the output limit goes
// on in the next message, which names it in continuation_of, so the parts
// are joined to the answer the model wrote.
func FinalText(evs []Event, thread string) string {
	text, want := "", ""
	for _, e := range slices.Backward(evs) {
		if e.Type != TypeAgentMessage || e.Subagent != thread || (want != "" && e.ID != want) {
			continue
		}
		if e.Redacted() {
			if want != "" {
				return text
			}
			continue
		}
		var p AgentMessage
		if e.Decode(&p) != nil {
			return text
		}
		var parts []string
		for _, b := range p.Message.Blocks {
			if b.Type == ir.BlockText && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, "\n") + text
		if want = p.ContinuationOf; want == "" {
			return text
		}
	}
	return text
}
