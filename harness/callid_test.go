// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"latere.ai/x/pkg/llmdialect/ir"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/session"
	"latere.ai/x/topos/test/stubs/luxstub"
)

// TestEachCallHasAnIDOfItsOwn: calls of a provider that numbers the calls
// of each response from zero, in later responses and twice in one, each
// run and each show the model their own result.
func TestEachCallHasAnIDOfItsOwn(t *testing.T) {
	e := setup(t, nil)
	ctx := t.Context()
	last := reply(ir.StopEndTurn, text("ok"))
	last.Expect = func(r *ir.Request) error {
		var ids, results []string
		for _, m := range r.Messages {
			for _, b := range m.Blocks {
				switch {
				case b.ToolUse != nil:
					ids = append(ids, b.ToolUse.ID)
				case b.ToolResult != nil:
					i := slices.Index(ids, b.ToolResult.ToolUseID)
					if i < 0 || len(b.ToolResult.Blocks) == 0 {
						return fmt.Errorf("a result of no call: %+v", b.ToolResult)
					}
					results = append(results, fmt.Sprint(i, " ", b.ToolResult.Blocks[0].Text))
				}
			}
		}
		if len(ids) != 4 || ids[0] != "call_0" {
			return fmt.Errorf("the calls' ids are %q", ids)
		}
		slices.Sort(results)
		if want := []string{"0 echo first", "1 echo second", "2 echo third", "3 echo fourth"}; !slices.Equal(results, want) {
			return fmt.Errorf("the results are %q, want %q", results, want)
		}
		if slices.Sort(ids); len(slices.Compact(ids)) != 4 {
			return errors.New("two calls share an id")
		}
		return nil
	}
	e.stub.Script(model,
		reply(ir.StopToolUse, call("call_0", "echo", `{"text":"first"}`)),
		reply(ir.StopToolUse, call("call_0", "echo", `{"text":"second"}`)),
		reply(ir.StopToolUse, call("call_0", "echo", `{"text":"third"}`), call("call_0", "echo", `{"text":"fourth"}`)),
		last,
	)
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if ran := e.echo.ran(); len(ran) != 4 {
		t.Fatalf("ran %v", ran)
	}
}

// TestABrokenCallOfARepeatedIDNamesItsArguments: a call whose arguments
// are not JSON is answered with the text the model wrote also when its id
// was taken and it got a new one.
func TestABrokenCallOfARepeatedIDNamesItsArguments(t *testing.T) {
	e, _ := chatSetup(t)
	ctx := t.Context()
	step := func(args string) luxstub.Reply {
		return luxstub.Reply{Raw: chatChunk(t, chatCall{index: 0, id: "call_0", name: "echo", args: args}) + chatEnd(t, "tool_calls")}
	}
	e.stub.Script(model, step(`{"text":"first"}`), step(`{"text":"second"`),
		luxstub.Reply{Raw: chatFrame(t, map[string]any{"role": "assistant", "content": "Done."}, nil) + chatEnd(t, "stop")})
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	res := e.parentResults(t)
	if len(res) != 2 || res[1].ToolUseID == "call_0" || res[1].Outcome != tools.OutcomeInvalidInput || !strings.Contains(res[1].Content[0].Text, `{"text":"second"`) {
		t.Fatalf("results %+v", res)
	}
}
