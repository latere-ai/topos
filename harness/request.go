// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/prompts"
	"latere.ai/x/topos/session"
)

// maxInstructionBytes bounds one instruction file as the harness renders
// it; the machine applies the same bound when it records the file.
const maxInstructionBytes = 64 << 10

// BlobReader reads a session blob.
type BlobReader interface {
	Blob(ctx context.Context, d session.Digest) (io.ReadCloser, error)
}

// systemBlocks renders a request's system prompt but for its date (spec
// 010, parts 2 to 8): the harness prompt, the agent's instructions, the
// blocks the session's header gives (headerBlocks), then the system
// parts in order, the fold's and the route after them. Every block is in
// the prefix a provider caches, and the header's blocks are of what no
// event changes, so their bytes are the same on every request. The date
// follows them as the request's last system block (dateBlock), after the
// cache breakpoint.
func systemBlocks(ctx context.Context, harnessPrompt, agentInstructions string, header []string, parts []session.Part, blobs BlobReader) ([]lux.Block, error) {
	blocks := []lux.Block{{Type: ir.BlockText, Text: harnessPrompt}}
	if s := strings.TrimSpace(agentInstructions); s != "" {
		blocks = append(blocks, lux.Block{Type: ir.BlockText, Text: s})
	}
	for _, text := range header {
		blocks = append(blocks, lux.Block{Type: ir.BlockText, Text: text})
	}
	for _, p := range parts {
		text, err := renderPart(ctx, p, blobs)
		if err != nil {
			return nil, err
		}
		if text != "" {
			blocks = append(blocks, lux.Block{Type: ir.BlockText, Text: text})
		}
	}
	return blocks, nil
}

// renderPart is the text of spec 011 for one system part.
func renderPart(ctx context.Context, p session.Part, blobs BlobReader) (string, error) {
	switch p.Kind {
	case session.PartContext:
		return p.Context, nil
	case session.PartInstructions:
		in := p.Instructions
		rc, err := blobs.Blob(ctx, in.Blob)
		if err != nil {
			return "", fmt.Errorf("harness: read the instructions of %s: %w", in.Path, err)
		}
		b, rerr := io.ReadAll(io.LimitReader(rc, maxInstructionBytes+1))
		if err := rc.Close(); err != nil && rerr == nil {
			rerr = err
		}
		if rerr != nil {
			return "", fmt.Errorf("harness: read the instructions of %s: %w", in.Path, rerr)
		}
		body := string(b)
		if len(b) > maxInstructionBytes {
			body = string(b[:maxInstructionBytes]) + "\n" + prompts.Text(prompts.InstructionCut)
		}
		return prompts.Render(prompts.ContextInstructions, prompts.Data{"Path": in.Path, "Body": strings.TrimRight(body, "\n")}), nil
	case session.PartSkills:
		return prompts.Render(prompts.ContextSkills, prompts.Data{"Skills": p.Skills}), nil
	case session.PartMemory:
		m := p.Memory
		return prompts.Render(prompts.ContextMemory, prompts.Data{
			"Name": m.Name, "ReadOnly": m.Access == "read_only", "Path": m.Path, "Description": m.Description,
		}), nil
	}
	return "", nil
}

// headerBlocks are the system blocks s's header gives a request of its
// own thread, own, or of a subagent's: the initiator's standing
// instructions in their wrapper (spec 053) and the context an allow
// attached, a block per part (spec 058), on the session's own thread,
// since they speak to its agent and a subagent works from its task; and
// on every thread the attachments block, which names the checkout of
// each app an allow attached and each memory folder (spec 093), and the
// connections block (spec 069),
// since every thread works in the same machine. The connections block
// names the services the person may be asked to connect on the session's
// own thread alone, which holds the conversation with the person, and
// the http connections only when the machine is given them, http.
func headerBlocks(s session.Session, own, http bool, mcp map[string]MCPListing) []string {
	// A rollout's run is told nothing of its initiator: its create holds
	// none of their instructions, context or connections, and a header
	// written before that rule renders none either (spec 077, "A run is
	// isolated").
	if s.Isolated() {
		s.Instructions, s.Context, s.Connections, s.Memory = "", nil, nil, nil
	}
	var out []string
	if own && s.Instructions != "" {
		out = append(out, prompts.Render(prompts.ContextInitiator, prompts.Data{"Text": s.Instructions}))
	}
	if own {
		for i, p := range s.Context {
			out = append(out, prompts.Render(prompts.ContextAttached, prompts.Data{"First": i == 0, "Title": p.Title, "Text": strings.TrimRight(p.Text, "\n")}))
		}
	}
	// A session with memory folders names them after its apps in version
	// 2 of the block; a session with none renders version 1, so its bytes
	// are the ones it had.
	switch apps := attachedApps(s); {
	case len(s.Memory) > 0:
		out = append(out, prompts.Render(prompts.ContextAttachmentsMemory, prompts.Data{"Branch": session.Branch(s), "Apps": apps, "Memory": memoryLines(s.Memory)}))
	case len(apps) > 0:
		out = append(out, prompts.Render(prompts.ContextAttachments, prompts.Data{"Branch": session.Branch(s), "Apps": apps}))
	}
	if block := connectionsBlock(s, own, http, mcp); block != "" {
		out = append(out, block)
	}
	return out
}

// memoryLine is one memory folder as the attachments block names it.
type memoryLine struct {
	Name     string
	ReadOnly bool
}

// memoryLines are a session's memory folders as the attachments block
// names them, in the allow's order.
func memoryLines(fs []session.MemoryFolder) []memoryLine {
	out := make([]memoryLine, len(fs))
	for i, f := range fs {
		out[i] = memoryLine{Name: f.Name, ReadOnly: !f.Writable()}
	}
	return out
}

// appLine is one app as the attachments block names it.
type appLine struct{ Dir, Name, URL, Slug string }

// attachedApps are the apps s's repositories are the source of, each
// with the directory its checkout is delivered into, in the session's
// order.
func attachedApps(s session.Session) []appLine {
	repos := session.Repositories(s)
	dirs := session.RepositoryDirs(repos)
	var out []appLine
	for i, r := range repos {
		if a := r.App; a != nil {
			out = append(out, appLine{Dir: dirs[i], Name: a.Name, URL: a.URL, Slug: a.Slug})
		}
	}
	return out
}

// repositoryLine is one repository as the repositories block names it.
type repositoryLine struct{ URL, Ref, Branch, Dir string }

// withRepositories are a request's system parts with the session's
// repositories named in the context block's place while the session has
// no machine recorded (spec 011): a machine opened on demand clones them
// only when a tool first acts on it, and the model knows them from the
// first request. Once a session.machine is recorded its context block
// stands there, and a session without repositories has no such block. A
// repository that names an app is named by the attachments block instead
// (spec 058), so no repository is named twice.
func withRepositories(parts []session.Part, s session.Session) []session.Part {
	repos := session.Repositories(s)
	if len(repos) == 0 || slices.ContainsFunc(parts, func(p session.Part) bool { return p.Kind == session.PartContext }) {
		return parts
	}
	dirs := session.RepositoryDirs(repos)
	var lines []repositoryLine
	for i, r := range repos {
		if r.App == nil {
			lines = append(lines, repositoryLine{URL: r.URL, Ref: r.Ref, Branch: session.Branch(s), Dir: dirs[i]})
		}
	}
	if len(lines) == 0 {
		return parts
	}
	block := session.Part{Kind: session.PartContext, Context: prompts.Render(prompts.ContextRepositories, prompts.Data{"Repositories": lines})}
	return append([]session.Part{block}, parts...)
}

// withRoute are a request's system parts with the routed name the
// session runs by after them, when it runs by one (spec 043), so an
// agent can say when another of the installation's routes would serve
// the person better. It changes only with the session's model, which
// already changes the request's prefix.
func withRoute(parts []session.Part, s session.Session) []session.Part {
	if s.Model == nil || s.Model.Via == "" {
		return parts
	}
	route := session.Part{Kind: session.PartContext, Context: prompts.Render(prompts.ContextRoute, prompts.Data{"Route": s.Model.Via})}
	return append(slices.Clip(parts), route)
}

// dateOf is the date a request built from the events of evs through the
// sequence through states as the current one (spec 011), as time.DateOnly
// in UTC: the day of the event that opened the request's turn, the last
// session.status running among them. The turn's runner appends that
// status before the turn and nothing appends one while it runs, so every
// request of a turn states the same day, and a replay that folds the log
// through the request's fold point reads the same event. A log that holds
// no running status is dated by its last event, and one that holds no
// event by nothing, "".
func dateOf(evs []session.Event, through uint64) string {
	var opened, last *session.Event
	for i := range evs {
		e := &evs[i]
		if e.Seq > through {
			continue
		}
		if last == nil || e.Seq > last.Seq {
			last = e
		}
		var p session.SessionStatus
		if e.Type == session.TypeSessionStatus && e.Decode(&p) == nil && p.Status == session.StatusRunning && (opened == nil || e.Seq > opened.Seq) {
			opened = e
		}
	}
	switch {
	case opened != nil:
		return opened.Time.UTC().Format(time.DateOnly)
	case last != nil:
		return last.Time.UTC().Format(time.DateOnly)
	}
	return ""
}

// attachedDateLine opens the line of a context block that names the day
// its machine attached. The first version of the context prompt wrote
// it, and a session.machine recorded with that version carries it for as
// long as the machine stands.
const attachedDateLine = "Date: "

// attachedDate is the day the context block among parts names as the day
// its machine attached, "" for a block that names none.
func attachedDate(parts []session.Part) string {
	for _, p := range parts {
		if p.Kind != session.PartContext {
			continue
		}
		for line := range strings.SplitSeq(p.Context, "\n") {
			if day, ok := strings.CutPrefix(line, attachedDateLine); ok {
				return day
			}
		}
	}
	return ""
}

// dateBlock is the text of a request's date part (spec 011), "" for a
// request with no date: today's date, and, where a recorded context
// block among parts names another day as its machine's, a line that says
// what that day is, so the model reads one date as the current one.
func dateBlock(date string, parts []session.Part) string {
	if date == "" {
		return ""
	}
	attached := attachedDate(parts)
	if attached == date {
		attached = ""
	}
	return prompts.Render(prompts.ContextDate, prompts.Data{"Date": date, "Attached": attached})
}

// withoutImages are the messages with every image a message carries
// replaced by a note that the model cannot see it, for a model whose
// figures say it takes no images (spec 015): the model reads that an
// image was there rather than the request failing. An image a tool
// result carries is the tool's and is left as it is.
func withoutImages(msgs []lux.Message) []lux.Message {
	out := make([]lux.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if !slices.ContainsFunc(m.Blocks, func(b lux.Block) bool { return b.Type == ir.BlockImage }) {
			continue
		}
		blocks := make([]lux.Block, len(m.Blocks))
		for j, b := range m.Blocks {
			if b.Type == ir.BlockImage {
				b = lux.Block{Type: ir.BlockText, Text: prompts.Text(prompts.TranscriptImageUnseen), CacheHint: b.CacheHint}
			}
			blocks[j] = b
		}
		out[i].Blocks = blocks
	}
	return out
}

// withShownImages are the messages with every image of a tool's result as
// a request may carry it (tools.ShownImage), so a result in the log whose
// image no provider takes does not fail each request after it.
func withShownImages(msgs []lux.Message) []lux.Message {
	out := make([]lux.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		copied := false
		for j, b := range m.Blocks {
			if b.ToolResult == nil || !slices.ContainsFunc(b.ToolResult.Blocks, func(in lux.Block) bool { return in.Type == ir.BlockImage }) {
				continue
			}
			if !copied {
				out[i].Blocks, copied = slices.Clone(m.Blocks), true
			}
			res := *b.ToolResult
			res.Blocks = make([]lux.Block, len(b.ToolResult.Blocks))
			for k, in := range b.ToolResult.Blocks {
				res.Blocks[k] = tools.ShownImage(in)
			}
			out[i].Blocks[j].ToolResult = &res
		}
	}
	return out
}

// luxTools are the registry's definitions on the Lux wire.
func luxTools(defs []tools.Definition) []lux.Tool {
	out := make([]lux.Tool, len(defs))
	for i, d := range defs {
		schema := d.InputSchema
		if len(schema) == 0 {
			schema = jsontext.Value(`{"type":"object"}`)
		}
		out[i] = lux.Tool{Name: d.Name, Description: d.Description, InputSchema: schema}
	}
	return out
}

// toolsHash is the sha256 of the tool definitions as sent.
func toolsHash(defs []lux.Tool) (string, error) {
	b, err := session.MarshalDigested(defs)
	if err != nil {
		return "", fmt.Errorf("harness: encode the tool definitions: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// placeBreakpoints marks the cache breakpoints of spec 010 that the IR
// can carry: the last block of system, the system prompt before its
// date, and the last block of the final user message and of the user
// message before the latest assistant message. The prefix a provider
// caches runs tools, then system, then messages, so the system
// breakpoint covers the tool definitions too.
func placeBreakpoints(system []lux.Block, messages []lux.Message) {
	if n := len(system); n > 0 {
		system[n-1].CacheHint = true
	}
	marked := 0
	for i := len(messages) - 1; i >= 0 && marked < 2; i-- {
		m := &messages[i]
		if m.Role != ir.RoleUser || len(m.Blocks) == 0 {
			continue
		}
		m.Blocks[len(m.Blocks)-1].CacheHint = true
		marked++
	}
}

// requestParts are what one step's request is built from.
type requestParts struct {
	Model string
	// System is the system prompt before its date: the blocks whose bytes
	// a day's turn does not change, the last of which takes the system
	// cache breakpoint.
	System []lux.Block
	// Date is the text of the date part, the system prompt's last block,
	// "" for none. It follows the breakpoint and takes none, so a new day
	// changes no byte of the tool definitions and the blocks before it,
	// which stay a cached prefix.
	Date      string
	Messages  []lux.Message
	Tools     []lux.Tool
	MaxTokens int64
	Effort    string
	// ReasoningReplay asks for the model's reasoning in a form the next
	// request carries back, which a reasoning model served over OpenAI
	// Responses needs to keep its reasoning across turns.
	ReasoningReplay bool
	CacheKey        string
}

// buildRequest turns the parts into the IR through the Lux codec: the Lux
// dialect is the IR on the wire, so the log's Lux JSON and the request
// agree by construction.
func buildRequest(p requestParts) (ir.Request, error) {
	msgs := make([]lux.Message, len(p.Messages))
	for i, m := range p.Messages {
		msgs[i] = lux.Message{Role: m.Role, Blocks: append([]lux.Block(nil), m.Blocks...)}
	}
	system := append([]lux.Block(nil), p.System...)
	placeBreakpoints(system, msgs)
	if p.Date != "" {
		system = append(system, lux.Block{Type: ir.BlockText, Text: p.Date})
	}
	limit := p.MaxTokens
	req := lux.Request{Model: p.Model, System: system, Messages: msgs, Tools: p.Tools, MaxTokens: &limit, Stream: true, CacheKey: p.CacheKey, ReasoningReplay: p.ReasoningReplay}
	if p.Effort != "" {
		req.Reasoning = &lux.Reasoning{Level: ir.Effort(p.Effort)}
	}
	return irOf(req)
}

// irOf is a Lux request as the IR, through the Lux codec.
func irOf(req lux.Request) (ir.Request, error) {
	b, err := json.Marshal(req, models.ToProvider)
	if err != nil {
		return ir.Request{}, fmt.Errorf("harness: encode the request: %w", err)
	}
	r, err := (&lux.Frontend{}).DecodeRequest(b)
	if err != nil {
		return ir.Request{}, fmt.Errorf("harness: decode the request: %w", err)
	}
	return *r, nil
}

// harnessPrompt renders the harness prompt of a version.
func harnessPrompt(version int, o prompts.HarnessOptions) (string, error) {
	if version == 0 {
		version = prompts.HarnessCurrent
	}
	return prompts.Harness(version, o)
}
