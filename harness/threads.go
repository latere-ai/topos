// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/prompts"
	"latere.ai/x/topos/session"
)

// Subagent is an agent a thread may spawn (spec 013). A nil or zero
// field is the parent's.
type Subagent struct {
	Name         string
	Instructions string
	Model        models.Model
	Connection   *models.Connection
	Entry        *models.Entry
	// Effort is the reasoning effort of the subagent's requests; empty
	// holds the parent's.
	Effort string
	// Tools are the subagent's declared tools; nil holds the parent's.
	Tools     []string
	Mode      Mode
	Subagents map[string]Subagent
	// Ignored are the fields the agent declares that its thread does not
	// use, recorded on subagent.started so the log shows the thread did not
	// act as that agent.
	Ignored []string
}

// Limits of spec 013.
const (
	DefaultMaxDepth      = 2
	MaxDepthLimit        = 4
	DefaultMaxConcurrent = 8
)

// Names of the thread tools: agent starts a subagent and send_message
// continues one (spec 013).
const (
	ToolAgent       = "agent"
	ToolSendMessage = "send_message"
	ToolAdvisor     = "advisor"
)

// The names the agent and send_message tools had before, which a call a
// model makes, a call the log recorded and a permission pattern may still
// name. ToolName reads each as the tool's name now, and a call's input is
// read in the tool's inputs now: spawn's agent is subagent, and message's
// thread and content are to and message.
const (
	ToolSpawn   = "spawn"
	ToolMessage = "message"
)

// renamedInputs are the inputs of each name a thread tool had before,
// keyed by the input's name now.
var renamedInputs = map[string]map[string]string{
	ToolSpawn:   {"agent": "subagent"},
	ToolMessage: {"thread": "to", "content": "message"},
}

// ToolName is the name a thread tool has now for name, one of the names
// it had before, and name itself for every other name.
func ToolName(name string) string {
	switch name {
	case ToolSpawn:
		return ToolAgent
	case ToolMessage:
		return ToolSendMessage
	}
	return name
}

// resolve is the tool a call of name runs, and its input in that tool's
// inputs: a thread tool called by the name it had before runs as the tool,
// with each input under its name now, when this thread holds the tool and
// no tool of the old name, which would be a client's. Every other call,
// and an input that is not a JSON object, is returned as it is.
func (t *turn) resolve(name string, input []byte) (string, []byte) {
	now := ToolName(name)
	if now == name {
		return name, input
	}
	if _, held := t.reg.Get(name); held {
		return name, input
	}
	if _, held := t.reg.Get(now); !held {
		return name, input
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(input, &fields, models.FromProvider) != nil || fields == nil {
		return now, input
	}
	for before, after := range renamedInputs[name] {
		v, ok := fields[before]
		if _, taken := fields[after]; !ok || taken {
			continue
		}
		delete(fields, before)
		fields[after] = v
	}
	out, err := json.Marshal(fields, models.ToProvider)
	if err != nil {
		return now, input
	}
	return now, out
}

// threadCall reports whether a recorded call is of a thread tool: by its
// name now, or by the name it had before, which a call recorded before
// the rename holds, unless this thread holds a tool of that name, a
// client's.
func (t *turn) threadCall(name string) bool {
	if now := ToolName(name); now != name {
		if _, held := t.reg.Get(name); held {
			return false
		}
		name = now
	}
	return name == ToolAgent || name == ToolSendMessage || name == ToolAdvisor
}

// advisorAgent is the agent name of an advisor thread.
const advisorAgent = "advisor"

// The error codes of spec 013, the text of a call's error result.
const (
	CodeUnknownSubagent      = "unknown_subagent"
	CodeDepthExceeded        = "depth_exceeded"
	CodeTooManySubagents     = "too_many_subagents"
	CodeSubagentNotFound     = "subagent_not_found"
	CodeIsolationUnavailable = "isolation_unavailable"
)

// errPause is a thread's turn that stopped waiting for a person: the
// call that drove it keeps no result, and the whole session goes idle
// with the thread's stop reason.
type errPause struct{ reason session.StopReason }

func (e *errPause) Error() string { return "harness: a thread waits: " + string(e.reason) }

func (h *Harness) maxDepth() int {
	d := h.c.MaxDepth
	if d <= 0 {
		d = DefaultMaxDepth
	}
	return min(d, MaxDepthLimit)
}

func (h *Harness) maxConcurrent() int {
	if h.c.MaxConcurrent <= 0 {
		return DefaultMaxConcurrent
	}
	return h.c.MaxConcurrent
}

// modeRank orders modes strictest first.
func modeRank(m Mode) int {
	switch m {
	case ModePlan:
		return 0
	case ModeProgressive:
		return 2
	}
	return 1
}

// stricterCeiling is the stricter of two ceilings, where an empty one
// bounds nothing.
func stricterCeiling(a, b Mode) Mode {
	if a == "" {
		return b
	}
	return stricterMode(a, b)
}

// mode is the approval mode the turn decides its next calls under (spec
// 041): the new mode of the latest session.policy_changed the turn has
// read, held to the thread's ceiling, and the mode the turn started with
// when the log holds none. A host with no operating-system sandbox
// decides progressive as confirm (spec 012), and so does a person's own
// computer (spec 080), whichever way the mode came: no score or decision
// service runs a call that changes their real files without them. Each
// agent.tool_use records the mode it was decided under.
func (t *turn) mode() Mode {
	mode := t.h.c.Policy.Mode
	if m, ok := session.Mode(t.s, t.events()); ok {
		mode = stricterCeiling(Mode(m), t.h.c.ceiling)
	}
	if mode == "" {
		mode = ModeConfirm
	}
	if t.h.c.Machine == nil {
		return mode
	}
	info := t.h.c.Machine.Info()
	if mode == ModeProgressive && info.Sandbox == machine.SandboxNone {
		return ModeConfirm
	}
	return ModeOn(mode, info.Kind)
}

// stricterMode is the stricter of two modes; an empty mode is confirm.
func stricterMode(a, b Mode) Mode {
	if a == "" {
		a = ModeConfirm
	}
	if b == "" {
		return a
	}
	if modeRank(b) < modeRank(a) {
		return b
	}
	return a
}

// registry builds a thread's registry: the root registry's tools that
// the thread holds, agent and send_message when the thread has subagents
// and is below the depth limit, the advisor when the agent has one, the
// question tool for the session's own thread when the agent names it,
// request_connection for the session's own thread when the session has a
// service the person may be asked to connect, and history when the agent
// names it, for the session's own thread and a spawned thread that holds
// it. A thread the agent tool started holds neither the question tool nor
// request_connection: it ends its turn saying what it needs decided or
// connected, and its parent, which holds the conversation with the
// person, asks (specs 039 and 069).
func (t *turn) registry(names []string) (*tools.Registry, error) {
	r := t.root.Subset(names)
	var extra []tools.Tool
	if len(t.h.c.Subagents) > 0 && t.depth < t.h.maxDepth() {
		// An agent stored before the names were reserved may hold a client
		// tool of either name, which is that client's.
		for _, tool := range []tools.Tool{agentTool{t}, sendMessageTool{t}} {
			if _, held := r.Get(tool.Definition().Name); !held {
				extra = append(extra, tool)
			}
		}
	}
	if t.h.c.Advisor != nil {
		extra = append(extra, advisorTool{t})
	}
	if t.h.c.Question && t.thread == "" {
		extra = append(extra, questionTool{t})
	}
	if t.h.c.Notify && t.thread == "" {
		extra = append(extra, notifyTool{t})
	}
	// request_connection is offered while the session has a service the
	// person may be asked to connect (spec 069). An agent stored before
	// the name was reserved may hold a client tool of the name, which is
	// that client's.
	if _, held := r.Get(ToolRequestConnection); !held && t.thread == "" && len(requestable(t.s, reachesHTTP(t.s, t.h.c.Machine))) > 0 {
		extra = append(extra, requestConnectionTool{t})
	}
	// history reads this thread's own log (spec 084). A spawned thread
	// holds it when the names it was started with do, which the spawn
	// narrowed as it narrows a built-in's. An agent stored before the name
	// was reserved may hold a client tool of the name, which is that
	// client's.
	if _, held := r.Get(tools.NameHistory); !held && t.h.c.History && (t.thread == "" || slices.Contains(names, tools.NameHistory)) {
		extra = append(extra, tools.History(t.history))
	}
	for _, tool := range extra {
		if err := r.AddBuiltin(tool); err != nil {
			return nil, err
		}
	}
	return r, nil
}

type advisorTool struct{ t *turn }

func (a advisorTool) Definition() tools.Definition {
	return tools.Definition{
		Name:        ToolAdvisor,
		Description: prompts.Text(prompts.ToolAdvisor),
		InputSchema: jsontext.Value(`{"type":"object","properties":{"question":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (a advisorTool) Properties() tools.Properties {
	return tools.Properties{Effect: tools.EffectNone}
}

func (a advisorTool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	var in struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal(c.Input, &in, models.FromProvider); err != nil {
		return tools.Result{}, err
	}
	return a.t.advise(ctx, c.ID, in.Question)
}

// advise sends the caller's transcript and question to its advisor
// thread, starting the thread on the first call, and returns the answer.
func (t *turn) advise(ctx context.Context, callID, question string) (tools.Result, error) {
	tr, err := t.fold(ctx, t.events(), false)
	if err != nil {
		return tools.Result{}, err
	}
	body := prompts.Render(prompts.AdvisorRequest, prompts.Data{"Transcript": renderTranscript(tr), "Question": strings.TrimSpace(question)})
	sub := t.advisorConfig()
	id, found := t.advisorThread()
	var e session.Event
	if found {
		e, err = t.event(session.TypeSubagentMessage, session.SubagentMessage{From: t.thread, To: id, FromName: t.h.c.Name, ToolUseID: callID, Content: []lux.Block{{Type: ir.BlockText, Text: body}}})
		if err != nil {
			return tools.Result{}, err
		}
		e.Subagent = id
	} else {
		e, err = t.event(session.TypeSubagentStarted, session.SubagentStarted{
			Agent: session.AgentRef{Name: advisorAgent}, Parent: t.thread, ToolUseID: callID, Task: body,
			Isolation: "shared", Depth: t.depth + 1, Model: sub.Connection.Model, Tools: []string{},
		})
		if err != nil {
			return tools.Result{}, err
		}
		e.Subagent, id = e.ID, e.ID
	}
	if err := t.commit(ctx, e); err != nil {
		return tools.Result{}, err
	}
	child, err := t.child(id, t.depth+1, sub, nil)
	if err != nil {
		return tools.Result{}, err
	}
	return child.answer(ctx)
}

// advisorConfig is the advisor thread's configuration: the advisor's
// model and instructions, no tools, no subagents, no advisor of its own.
func (t *turn) advisorConfig() Config {
	a := *t.h.c.Advisor
	a.Name = advisorAgent
	if strings.TrimSpace(a.Instructions) == "" {
		a.Instructions = prompts.Text(prompts.AdvisorInstructions)
	}
	a.Subagents = nil
	cfg := t.childConfig(a)
	cfg.Advisor = nil
	return cfg
}

// advisorThread finds this thread's advisor thread.
func (t *turn) advisorThread() (string, bool) {
	for _, e := range t.events() {
		if e.Type != session.TypeSubagentStarted || e.Redacted() {
			continue
		}
		var p session.SubagentStarted
		if e.Decode(&p) == nil && p.Parent == t.thread && p.Agent.Name == advisorAgent {
			return e.ID, true
		}
	}
	return "", false
}

// answer runs an advisor's turn and returns its answer as the call's
// result.
func (t *turn) answer(ctx context.Context) (tools.Result, error) {
	out, err := t.run(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	if out.StopReason != session.StopEndTurn {
		stopped := prompts.Render(prompts.AdvisorStopped, prompts.Data{"Reason": string(out.StopReason), "Detail": out.Detail})
		return tools.Text(tools.OutcomeError, stopped), nil
	}
	return tools.Text(tools.OutcomeOK, session.FinalText(t.events(), t.thread)), nil
}

// renderTranscript is a transcript as text for an advisor: who said
// what, the calls made and what they returned, each result cut to a
// few kilobytes.
func renderTranscript(tr session.Transcript) string {
	const maxResult = 4 << 10
	var entries []prompts.Data
	for _, m := range tr.Messages {
		for _, blk := range m.Blocks {
			switch blk.Type {
			case ir.BlockText:
				entries = append(entries, prompts.Data{"Kind": "text", "Agent": m.Role == ir.RoleAssistant, "Text": blk.Text})
			case ir.BlockToolUse:
				if blk.ToolUse != nil {
					entries = append(entries, prompts.Data{"Kind": "call", "Name": blk.ToolUse.Name, "Args": string(blk.ToolUse.Args)})
				}
			case ir.BlockToolResult:
				if blk.ToolResult == nil {
					continue
				}
				var out []string
				for _, in := range blk.ToolResult.Blocks {
					out = append(out, in.Text)
				}
				text := strings.Join(out, "\n")
				cut := len(text) > maxResult
				if cut {
					text = text[:maxResult]
				}
				entries = append(entries, prompts.Data{"Kind": "result", "Text": text, "Cut": cut})
			}
		}
	}
	return prompts.Render(prompts.AdvisorTranscript, prompts.Data{"Entries": entries})
}

// agentTool starts a thread of one of the agent's subagents and returns
// its answer.
type agentTool struct{ t *turn }

func (s agentTool) Definition() tools.Definition {
	names := make([]string, 0, len(s.t.h.c.Subagents))
	for n := range s.t.h.c.Subagents {
		names = append(names, n)
	}
	slices.Sort(names)
	enum, err := json.Marshal(names, models.ToProvider)
	if err != nil {
		enum = []byte("[]")
	}
	return tools.Definition{
		Name:        ToolAgent,
		Description: prompts.Text(prompts.ToolAgent),
		InputSchema: jsontext.Value(`{"type":"object","properties":{"subagent":{"type":"string","enum":` + string(enum) + `},"task":{"type":"string","minLength":1},"isolation":{"type":"string","enum":["shared","worktree"]},"tools":{"type":"array","items":{"type":"string"}},"budget":{"type":"number","minimum":0}},"required":["subagent","task"],"additionalProperties":false}`),
	}
}

func (s agentTool) Properties() tools.Properties {
	return tools.Properties{Parallel: true, Effect: tools.EffectNone}
}

func (s agentTool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	var in struct {
		Subagent  string   `json:"subagent"`
		Task      string   `json:"task"`
		Isolation string   `json:"isolation"`
		Tools     []string `json:"tools"`
	}
	if err := json.Unmarshal(c.Input, &in, models.FromProvider); err != nil {
		return tools.Result{}, err
	}
	return s.t.spawn(ctx, c.ID, in.Subagent, in.Task, in.Isolation, in.Tools)
}

// sendMessageTool sends a thread this thread started more work and
// returns its answer.
type sendMessageTool struct{ t *turn }

func (m sendMessageTool) Definition() tools.Definition {
	return tools.Definition{
		Name:        ToolSendMessage,
		Description: prompts.Text(prompts.ToolSendMessage),
		InputSchema: jsontext.Value(`{"type":"object","properties":{"to":{"type":"string","minLength":1},"message":{"type":"string","minLength":1},"end":{"type":"boolean"}},"required":["to","message"],"additionalProperties":false}`),
	}
}

func (m sendMessageTool) Properties() tools.Properties {
	return tools.Properties{Parallel: true, Effect: tools.EffectNone}
}

func (m sendMessageTool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	var in struct {
		To      string `json:"to"`
		Message string `json:"message"`
		End     bool   `json:"end"`
	}
	if err := json.Unmarshal(c.Input, &in, models.FromProvider); err != nil {
		return tools.Result{}, err
	}
	return m.t.message(ctx, c.ID, in.To, in.Message, in.End)
}

func errorResult(code, text string) tools.Result {
	return tools.Text(tools.OutcomeError, code+": "+text)
}

// spawn starts a thread and runs its first turn.
func (t *turn) spawn(ctx context.Context, callID, agent, task, isolation string, narrow []string) (tools.Result, error) {
	sub, ok := t.h.c.Subagents[agent]
	if !ok {
		return errorResult(CodeUnknownSubagent, prompts.Render(prompts.SubagentUnknown, prompts.Data{"Agent": agent})), nil
	}
	if t.depth+1 > t.h.maxDepth() {
		return errorResult(CodeDepthExceeded, prompts.Render(prompts.SubagentDepthExceeded, prompts.Data{"Depth": t.depth})), nil
	}
	var wt machine.Worktrees
	if isolation == "worktree" {
		var ok bool
		if wt, ok = t.h.c.Machine.(machine.Worktrees); !ok {
			return errorResult(CodeIsolationUnavailable, prompts.Text(prompts.SubagentNoWorktrees)), nil
		}
	}
	// The place is taken before the worktree is made: a call refused for it
	// leaves no worktree and no branch that nothing names.
	if !t.sh.claim(t.h.maxConcurrent()) {
		return errorResult(CodeTooManySubagents, prompts.Render(prompts.SubagentTooMany, prompts.Data{"Max": t.h.maxConcurrent()})), nil
	}
	defer t.sh.release()
	names := t.handedTools(sub, narrow)
	cfg := t.childConfig(sub)
	id := session.NewID(session.PrefixEvent)
	started := session.SubagentStarted{
		Agent: session.AgentRef{Name: agent}, Parent: t.thread, ToolUseID: callID, Task: task,
		Isolation: "shared", Depth: t.depth + 1, Model: cfg.Connection.Model, Tools: names,
		Ignored: sub.Ignored,
	}
	var note string
	if wt != nil {
		branch := fmt.Sprintf("agents/%s/%s.%s", agent, t.s.ID, id)
		m, err := wt.Worktree(ctx, id, branch)
		if err != nil {
			return errorResult(CodeIsolationUnavailable, err.Error()), nil
		}
		cfg.Machine = m
		started.Isolation, started.Branch, started.Workdir = "worktree", branch, m.Info().Workdir
		if dirty(ctx, t.h.c.Machine) {
			note = prompts.Text(prompts.SubagentUncommitted)
		}
	}
	e, err := t.event(session.TypeSubagentStarted, started)
	if err != nil {
		return tools.Result{}, err
	}
	e.ID, e.Subagent = id, id
	if err := t.commit(ctx, e); err != nil {
		return tools.Result{}, err
	}
	child, err := t.child(e.ID, t.depth+1, cfg, names)
	if err != nil {
		return tools.Result{}, err
	}
	child.driven = e.Seq
	res, err := child.drive(ctx)
	if err != nil {
		return res, err
	}
	return t.drove(ctx, cfg.Machine, e.ID, started, res, note, false)
}

// drove follows a run of a thread this thread drove, whichever call or
// resume drove it: an isolated thread's changes are committed and res says
// where, with note after it, and a thread whose call said end is ended.
func (t *turn) drove(ctx context.Context, m machine.Machine, thread string, started session.SubagentStarted, res tools.Result, note string, end bool) (tools.Result, error) {
	if started.Isolation == "worktree" {
		var err error
		if res, err = t.commitWorktree(ctx, m, thread, started, res, note); err != nil {
			return res, err
		}
	}
	if !end || t.ended(thread) {
		return res, nil
	}
	ended, err := t.event(session.TypeSubagentEnded, session.SubagentEnded{Reason: "completed", FinalText: session.FinalText(t.events(), thread)})
	if err != nil {
		return tools.Result{}, err
	}
	ended.Subagent = thread
	return res, t.commit(ctx, ended)
}

// handedTools are the tools a subagent this thread starts holds: the
// ones this thread holds that the subagent declares and the call's tools
// narrow to.
func (t *turn) handedTools(sub Subagent, narrow []string) []string {
	var names []string
	for _, n := range t.reg.Names() {
		// The question, request_connection, publish, trigger, wake and
		// notify tools are the session's own thread's: the thread that holds
		// the conversation with the person asks, a session has one app, and
		// standing work, the session's wake and its notices are the
		// conversation's (specs 039, 069, 043 and 086).
		if n == ToolAgent || n == ToolSendMessage || n == ToolQuestion || n == ToolRequestConnection || n == session.ToolPublish || n == session.ToolTrigger || n == session.ToolWake || n == session.ToolNotify {
			continue
		}
		if sub.Tools != nil && !slices.Contains(sub.Tools, n) {
			continue
		}
		if narrow != nil && !slices.Contains(narrow, n) {
			continue
		}
		names = append(names, n)
	}
	return names
}

// threadMachine is the machine a thread runs on: its worktree's for an
// isolated thread, reopened by name, otherwise the session's.
func (t *turn) threadMachine(ctx context.Context, started session.SubagentStarted, id string) (machine.Machine, error) {
	if started.Isolation != "worktree" {
		return t.h.c.Machine, nil
	}
	wt, ok := t.h.c.Machine.(machine.Worktrees)
	if !ok {
		return nil, fmt.Errorf("%s: this machine keeps no worktrees", CodeIsolationUnavailable)
	}
	return wt.Worktree(ctx, id, started.Branch)
}

// dirty reports uncommitted changes in a machine's working directory.
func dirty(ctx context.Context, m machine.Machine) bool {
	res, err := m.Exec(ctx, machine.ExecRequest{Command: "git status --porcelain", Timeout: time.Minute})
	return err == nil && res.ExitCode == 0 && len(strings.TrimSpace(string(res.Output))) > 0
}

// commitWorktree commits an isolated thread's changes to its branch at
// the end of its turn and names the branch and commit in the result.
func (t *turn) commitWorktree(ctx context.Context, m machine.Machine, thread string, started session.SubagentStarted, res tools.Result, note string) (tools.Result, error) {
	env := map[string]string{
		"GIT_AUTHOR_NAME": started.Agent.Name, "GIT_AUTHOR_EMAIL": started.Agent.Name + "@agents.topos.invalid",
		"GIT_COMMITTER_NAME": started.Agent.Name, "GIT_COMMITTER_EMAIL": started.Agent.Name + "@agents.topos.invalid",
	}
	msg := fmt.Sprintf("topos subagent %s turn %d\n\nTopos-Session: %s\nTopos-Agent: %s", thread, t.num, t.s.ID, started.Agent.Name)
	script := "git add -A && (git diff --cached --quiet || git commit -q -m " + shellQuote(msg) + ") && git rev-parse --short HEAD"
	out, err := m.Exec(ctx, machine.ExecRequest{Command: script, Env: env, Timeout: 2 * time.Minute})
	if err != nil {
		return tools.Result{}, err
	}
	if out.ExitCode != 0 {
		failed := prompts.Render(prompts.SubagentCommitFailed, prompts.Data{"Branch": started.Branch, "Output": strings.TrimSpace(string(out.Output))})
		return tools.Text(tools.OutcomeError, failed), nil
	}
	lines := []string{prompts.Render(prompts.SubagentBranch, prompts.Data{"Branch": started.Branch, "Commit": strings.TrimSpace(string(out.Output))})}
	if note != "" {
		lines = append(lines, note)
	}
	for _, l := range lines {
		res.Content = append(res.Content, lux.Block{Type: ir.BlockText, Text: l})
	}
	return res, nil
}

// shellQuote renders an argument for the machine's shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// message sends a thread this thread spawned more work and runs its turn.
func (t *turn) message(ctx context.Context, callID, thread, content string, end bool) (tools.Result, error) {
	started, ok := t.spawned(thread)
	if !ok {
		return errorResult(CodeSubagentNotFound, prompts.Render(prompts.SubagentNotStarted, prompts.Data{"Thread": thread})), nil
	}
	// Another message of the step may be driving the thread, and may end
	// it, so the thread is read once this one has its place.
	leave, err := t.sh.hold(ctx, thread)
	if err != nil {
		return tools.Result{}, err
	}
	defer leave()
	if t.ended(thread) {
		return errorResult(CodeSubagentNotFound, prompts.Render(prompts.SubagentEnded, prompts.Data{"Thread": thread})), nil
	}
	sub, ok := t.h.c.Subagents[started.Agent.Name]
	if !ok {
		return errorResult(CodeUnknownSubagent, prompts.Render(prompts.SubagentGone, prompts.Data{"Thread": thread, "Agent": started.Agent.Name})), nil
	}
	e, err := t.event(session.TypeSubagentMessage, session.SubagentMessage{
		From: t.thread, To: thread, FromName: t.h.c.Name, ToolUseID: callID,
		Content: []lux.Block{{Type: ir.BlockText, Text: content}},
	})
	if err != nil {
		return tools.Result{}, err
	}
	e.Subagent = thread
	if !t.sh.claim(t.h.maxConcurrent()) {
		return errorResult(CodeTooManySubagents, prompts.Render(prompts.SubagentTooMany, prompts.Data{"Max": t.h.maxConcurrent()})), nil
	}
	defer t.sh.release()
	if err := t.commit(ctx, e); err != nil {
		return tools.Result{}, err
	}
	cfg := t.childConfig(sub)
	if cfg.Machine, err = t.threadMachine(ctx, started, thread); err != nil {
		return errorResult(CodeIsolationUnavailable, err.Error()), nil
	}
	child, err := t.child(thread, started.Depth, cfg, started.Tools)
	if err != nil {
		return tools.Result{}, err
	}
	child.driven = e.Seq
	res, err := child.drive(ctx)
	if err != nil {
		return res, err
	}
	return t.drove(ctx, cfg.Machine, thread, started, res, "", end)
}

// childConfig is a subagent's configuration under this thread: its own
// model and instructions, the stricter mode, and its own subagents. A
// subagent that names no model, connection or figures runs this thread's
// at each of its turns: the model this thread stands on then, a routed
// name's model or the one a failover moved the turn to included, at its
// effort (spec 091). A change of family between two of its turns is a
// translation, as a session's change of model is (spec 007).
func (t *turn) childConfig(sub Subagent) Config {
	cfg := t.h.c
	cfg.Name = sub.Name
	cfg.Instructions = sub.Instructions
	if sub.Model != nil {
		cfg.Model = sub.Model
	}
	if sub.Connection != nil {
		cfg.Connection = *sub.Connection
	}
	if sub.Entry != nil {
		cfg.Entry = *sub.Entry
	}
	if sub.Effort != "" {
		cfg.Effort = sub.Effort
	}
	cfg.Policy.Mode = stricterMode(t.mode(), sub.Mode)
	cfg.ceiling = stricterCeiling(t.h.c.ceiling, sub.Mode)
	cfg.Subagents = sub.Subagents
	// The advisor belongs to the agent whose configuration names it, and
	// only the session's own thread asks a person.
	cfg.Advisor = nil
	cfg.Question, cfg.Notify = false, false
	cfg.Checkpoint = nil
	cfg.Prompt.Subagents = len(sub.Subagents) > 0
	return cfg
}

// child builds the turn of a thread over the same log, machine and
// deadline.
func (t *turn) child(id string, depth int, cfg Config, names []string) (*turn, error) {
	h, err := New(cfg)
	if err != nil {
		return nil, err
	}
	var last uint64
	if evs := t.events(); len(evs) > 0 {
		last = evs[len(evs)-1].Seq
	}
	ct := &turn{h: h, s: t.s, sh: t.sh, l: t.l, root: t.root, num: t.num, start: t.start, deadline: t.deadline, startSeq: last, seen: last, thread: id, depth: depth}
	if ct.reg, err = ct.registry(names); err != nil {
		return nil, err
	}
	return ct, nil
}

// drive runs a thread's turn and returns the result of the call that
// drove it: the thread's final text when it went idle at end of turn, a
// pause when it waits for a person, an error naming any other stop.
func (t *turn) drive(ctx context.Context) (tools.Result, error) {
	out, err := t.run(ctx)
	if err != nil {
		return tools.Result{}, err
	}
	switch out.StopReason {
	case session.StopEndTurn:
		text := session.FinalText(t.events(), t.thread)
		return t.warnRefused(tools.Text(tools.OutcomeOK, idle(text, t.thread))), nil
	case session.StopToolConfirmation, session.StopToolResult:
		return tools.Result{}, &errPause{reason: out.StopReason}
	}
	stopped := prompts.Render(prompts.SubagentStopped, prompts.Data{"Thread": t.thread, "Reason": string(out.StopReason), "Detail": out.Detail})
	// A run's thread that met an unavailable machine stops the run's turn
	// too, since the thread and the run share the one machine.
	if out.StopReason == session.StopFailed {
		return tools.Text(tools.OutcomeError, stopped), &runUnopened{code: out.Detail, err: errors.New(stopped)}
	}
	return t.warnRefused(tools.Text(tools.OutcomeError, stopped)), nil
}

// idle is the result of a call whose thread went idle: the thread's final
// text, then the line that says it takes more work.
func idle(text, thread string) string {
	return strings.TrimSpace(text + "\n\n" + prompts.Render(prompts.SubagentIdle, prompts.Data{"Thread": thread}))
}

// spawned finds a thread this thread spawned.
func (t *turn) spawned(id string) (session.SubagentStarted, bool) {
	for _, e := range t.events() {
		if e.Type != session.TypeSubagentStarted || e.ID != id || e.Redacted() {
			continue
		}
		var p session.SubagentStarted
		if e.Decode(&p) == nil && p.Parent == t.thread {
			return p, true
		}
	}
	return session.SubagentStarted{}, false
}

func (t *turn) ended(id string) bool {
	return slices.ContainsFunc(t.events(), func(e session.Event) bool {
		return e.Type == session.TypeSubagentEnded && e.Subagent == id
	})
}

// resumeThread settles an open spawn or message call on resume: the
// thread it drove continues its turn, or, when that turn had already
// ended, its final text becomes the call's result without running it
// again. Either way what follows a run follows (drove). A call that
// started no thread is closed as unknown_effect.
func (t *turn) resumeThread(ctx context.Context, c pendingCall) (tools.Result, error) {
	var thread string
	var driven uint64
	for _, e := range t.events() {
		switch {
		case e.Type == session.TypeSubagentStarted && !e.Redacted():
			var p session.SubagentStarted
			if e.Decode(&p) == nil && p.ToolUseID == c.use.ToolUseID {
				thread, driven = e.ID, e.Seq
			}
		case e.Type == session.TypeSubagentMessage && !e.Redacted():
			var p session.SubagentMessage
			if e.Decode(&p) == nil && p.ToolUseID == c.use.ToolUseID {
				thread, driven = e.Subagent, e.Seq
			}
		}
	}
	if thread == "" {
		return unknownEffect(), nil
	}
	started, ok := t.spawned(thread)
	var in struct {
		End bool `json:"end"`
	}
	if ToolName(c.use.Name) == ToolSendMessage {
		if err := json.Unmarshal(c.use.Input, &in, models.FromProvider); err != nil {
			return tools.Result{}, fmt.Errorf("harness: decode a call that drove a subagent: %w", err)
		}
	}
	if done, text := settled(t.events(), thread, driven); done {
		res := warnRefused(t.events(), thread, driven, tools.Text(tools.OutcomeOK, idle(text, thread)))
		if !ok {
			return res, nil
		}
		m, err := t.threadMachine(ctx, started, thread)
		if err != nil {
			return errorResult(CodeIsolationUnavailable, err.Error()), nil
		}
		return t.drove(ctx, m, thread, started, res, "", in.End)
	}
	if !ok {
		return unknownEffect(), nil
	}
	if started.Agent.Name == advisorAgent && t.h.c.Advisor != nil {
		child, err := t.child(thread, started.Depth, t.advisorConfig(), nil)
		if err != nil {
			return tools.Result{}, err
		}
		return child.answer(ctx)
	}
	sub, ok := t.h.c.Subagents[started.Agent.Name]
	if !ok {
		return errorResult(CodeUnknownSubagent, prompts.Render(prompts.SubagentGone, prompts.Data{"Thread": thread, "Agent": started.Agent.Name})), nil
	}
	if !t.sh.claim(t.h.maxConcurrent()) {
		return errorResult(CodeTooManySubagents, prompts.Render(prompts.SubagentTooMany, prompts.Data{"Max": t.h.maxConcurrent()})), nil
	}
	defer t.sh.release()
	cfg := t.childConfig(sub)
	var err error
	if cfg.Machine, err = t.threadMachine(ctx, started, thread); err != nil {
		return errorResult(CodeIsolationUnavailable, err.Error()), nil
	}
	child, err := t.child(thread, started.Depth, cfg, started.Tools)
	if err != nil {
		return tools.Result{}, err
	}
	child.driven = driven
	res, err := child.drive(ctx)
	if err != nil {
		return res, err
	}
	return t.drove(ctx, cfg.Machine, thread, started, res, "", in.End)
}

// settled reports whether a thread's turn after the event that drove it
// already ended with an answer and nothing open.
func settled(evs []session.Event, thread string, driven uint64) (bool, string) {
	if len(openCalls(evs, thread)) > 0 {
		return false, ""
	}
	for _, e := range slices.Backward(evs) {
		if e.Seq <= driven {
			return false, ""
		}
		if e.Type != session.TypeAgentMessage || e.Subagent != thread {
			continue
		}
		var p session.AgentMessage
		if e.Decode(&p) != nil || p.Truncated {
			return false, ""
		}
		for _, b := range p.Message.Blocks {
			if b.Type == ir.BlockToolUse {
				return false, ""
			}
		}
		return true, session.FinalText(evs, thread)
	}
	return false, ""
}

// hold waits until no other call drives the thread and takes it for the
// caller, which gives it back with the function returned: a thread holds
// one conversation, so two messages of one step run one after the other.
// It gives up when ctx ends.
func (s *shared) hold(ctx context.Context, thread string) (func(), error) {
	s.mu.Lock()
	if s.driving == nil {
		s.driving = map[string]chan struct{}{}
	}
	place, ok := s.driving[thread]
	if !ok {
		place = make(chan struct{}, 1)
		s.driving[thread] = place
	}
	s.mu.Unlock()
	select {
	case place <- struct{}{}:
		return func() { <-place }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// claim takes a place among the session's running threads.
func (s *shared) claim(limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running >= limit {
		return false
	}
	s.running++
	return true
}

func (s *shared) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
}
