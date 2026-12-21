// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"latere.ai/x/pkg/llmdialect/ir"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/machine/host"
	"latere.ai/x/topos/session"
	"latere.ai/x/topos/test/stubs/luxstub"
)

// writer writes the file its input names through the call's machine.
type writer struct{}

func (writer) Definition() tools.Definition {
	return tools.Definition{Name: "put", Description: "write a file", InputSchema: jsontext.Value(`{"type":"object","properties":{"path":{"type":"string"},"text":{"type":"string"}}}`)}
}
func (writer) Properties() tools.Properties { return tools.Properties{Effect: tools.EffectWrite} }
func (writer) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	var in struct {
		Path string `json:"path"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(c.Input, &in); err != nil {
		return tools.Result{}, err
	}
	if err := c.Machine.WriteFile(ctx, in.Path, strings.NewReader(in.Text), 0o644); err != nil {
		return tools.Result{}, err
	}
	return tools.Text(tools.OutcomeOK, "wrote "+in.Path), nil
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=p", "GIT_AUTHOR_EMAIL=p@example.com", "GIT_COMMITTER_NAME=p", "GIT_COMMITTER_EMAIL=p@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// worktreeHost is a host machine that keeps worktrees, whose working
// directory work under base is a checkout with one uncommitted file.
func worktreeHost(t *testing.T) (h *host.Host, base, work string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work = filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "main.go")
	gitIn(t, work, "commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(work, "wip.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err = host.Open(host.Options{Workdir: work, SpillDir: filepath.Join(base, "spill"), WorktreeDir: filepath.Join(base, "worktrees"), Environ: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + base}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Release(context.Background(), true); err != nil {
			t.Error(err)
		}
	})
	return h, base, work
}

func TestAnIsolatedThreadWorksOnItsOwnBranch(t *testing.T) {
	h, base, work := worktreeHost(t)
	e := setup(t, func(c *Config) {
		withReviewer(func(s *Subagent) { s.Tools = []string{"put"} })(c)
		c.Machine = h
		c.Policy.Mode = ModeProgressive
	})
	if err := e.cfg.Tools.AddBuiltin(writer{}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	e.stub.Script(model,
		reply(ir.StopToolUse, spawnCall("toolu_s", `{"subagent":"reviewer","task":"Add notes.txt.","isolation":"worktree"}`)),
		luxstub.Reply{Response: ir.Response{Model: model}, Respond: func(_ *ir.Request, r *ir.Response) {
			id, _ := e.thread(e.all())
			r.Blocks = []ir.Block{call("toolu_m", ToolSendMessage, `{"to":"`+id+`","message":"Add more.txt too."}`)}
			r.StopReason = ir.StopToolUse
		}},
		reply(ir.StopEndTurn, text("I will merge both.")),
	)
	e.stub.Script(reviewerModel,
		reply(ir.StopToolUse, call("toolu_p", "put", `{"path":"notes.txt","text":"from the thread\n"}`)),
		reply(ir.StopEndTurn, text("Added notes.txt.")),
		reply(ir.StopToolUse, call("toolu_p2", "put", `{"path":"more.txt","text":"second turn\n"}`)),
		reply(ir.StopEndTurn, text("Added more.txt.")),
	)
	e.send(ctx, "Get notes written.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	id, started := e.thread(e.all())
	if started.Isolation != "worktree" || !strings.HasPrefix(started.Branch, "agents/reviewer/"+e.s.ID+".") || started.Workdir != filepath.Join(base, "worktrees", id) {
		t.Fatalf("subagent.started %+v", started)
	}
	if _, err := os.Stat(filepath.Join(work, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("the thread wrote into the parent's working directory: %v", err)
	}
	files := gitIn(t, work, "ls-tree", "-r", "--name-only", started.Branch)
	if !strings.Contains(files, "notes.txt") || !strings.Contains(files, "more.txt") || strings.Contains(files, "wip.go") {
		t.Fatalf("the branch holds %q", files)
	}
	if n := gitIn(t, work, "rev-list", "--count", "main.."+started.Branch); n != "2" {
		t.Fatalf("%s commits on the branch, want one per turn", n)
	}
	if gitIn(t, work, "rev-parse", "--abbrev-ref", "HEAD") != "main" {
		t.Fatal("the parent's checkout moved")
	}
	res := e.parentResults(t)
	if len(res) != 2 {
		t.Fatalf("results %+v", res)
	}
	var all []string
	for _, b := range res[0].Content {
		all = append(all, b.Text)
	}
	joined := strings.Join(all, "\n")
	if !strings.Contains(joined, "Its work is on branch "+started.Branch) || !strings.Contains(joined, "uncommitted changes are not in its worktree") {
		t.Fatalf("the spawn result %q", joined)
	}
	if !strings.Contains(res[1].Content[len(res[1].Content)-1].Text, started.Branch) {
		t.Fatalf("the message result %+v", res[1].Content)
	}
}

func TestWorktreeIsolationNeedsAMachineThatKeepsThem(t *testing.T) {
	e := setup(t, withReviewer(nil))
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, spawnCall("toolu_s", `{"subagent":"reviewer","task":"t","isolation":"worktree"}`)), reply(ir.StopEndTurn, text("ok")))
	e.send(ctx, "Go.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if res := e.parentResults(t); len(res) != 1 || !strings.HasPrefix(res[0].Content[0].Text, CodeIsolationUnavailable) {
		t.Fatalf("results %+v", res)
	}
	if _, ok := any(fakeMachine{}).(machine.Worktrees); ok {
		t.Fatal("the fake machine keeps worktrees")
	}
}

// goneLog appends every batch and answers an error for the ones the test's
// gone reports, as a runner whose process ends right after an append sees
// no more of it.
type goneLog struct {
	*storeLog
	gone func(batch []session.Event) bool
}

func (l goneLog) Append(ctx context.Context, batch []session.Event) ([]session.Event, error) {
	foreign, err := l.storeLog.Append(ctx, batch)
	if err == nil && l.gone(batch) {
		return nil, errors.New("the process is gone")
	}
	return foreign, err
}

// TestASettledWorktreeIsCommittedOnResume: the changes of an isolated
// thread whose run ended just before its runner did are committed by the
// next runner, and the caller is told the branch, with no run of the
// thread again.
func TestASettledWorktreeIsCommittedOnResume(t *testing.T) {
	h, _, work := worktreeHost(t)
	e := setup(t, func(c *Config) {
		withReviewer(func(s *Subagent) { s.Tools = []string{"put"} })(c)
		c.Machine = h
		c.Policy.Mode = ModeProgressive
	})
	if err := e.cfg.Tools.AddBuiltin(writer{}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, spawnCall("toolu_s", `{"subagent":"reviewer","task":"Add notes.txt.","isolation":"worktree"}`)), reply(ir.StopEndTurn, text("I will merge it.")))
	e.stub.Script(reviewerModel, reply(ir.StopToolUse, call("toolu_p", "put", `{"path":"notes.txt","text":"from the thread\n"}`)), reply(ir.StopEndTurn, text("Added notes.txt.")))
	e.send(ctx, "Get notes written.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.h.RunTurn(ctx, s, e.all(), goneLog{e.log, func(batch []session.Event) bool {
		return session.FinalText(batch, batch[0].Subagent) == "Added notes.txt."
	}})
	if err == nil {
		t.Fatal("the lost runner's turn ended")
	}
	_, started := e.thread(e.all())
	if files := gitIn(t, work, "ls-tree", "-r", "--name-only", started.Branch); strings.Contains(files, "notes.txt") {
		t.Fatalf("the lost runner committed %q", files)
	}
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if files := gitIn(t, work, "ls-tree", "-r", "--name-only", started.Branch); !strings.Contains(files, "notes.txt") {
		t.Fatalf("the branch holds %q", files)
	}
	res := e.parentResults(t)
	if len(res) != 1 || !strings.HasPrefix(res[0].Content[0].Text, "Added notes.txt.") || !strings.Contains(res[0].Content[len(res[0].Content)-1].Text, started.Branch) {
		t.Fatalf("results %+v", res)
	}
}

// TestASettledAnswerOutlivesItsWorktree: when the worktree of a thread
// whose run had ended cannot be opened again, the caller still gets the
// thread's answer, and is told that the worktree is not there.
func TestASettledAnswerOutlivesItsWorktree(t *testing.T) {
	var made atomic.Int32
	m := oneTree{fakeMachine{kind: machine.KindHost}, &made}
	e := setup(t, func(c *Config) {
		withReviewer(nil)(c)
		c.Machine = m
	})
	ctx := t.Context()
	e.stub.Script(model, reply(ir.StopToolUse, spawnCall("toolu_s", `{"subagent":"reviewer","task":"Look.","isolation":"worktree"}`)), reply(ir.StopEndTurn, text("ok")))
	e.stub.Script(reviewerModel, reply(ir.StopEndTurn, text("Line 3 leaks a file.")))
	e.send(ctx, "Review.")
	s, err := e.store.Get(ctx, e.s.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.h.RunTurn(ctx, s, e.all(), goneLog{e.log, func(batch []session.Event) bool {
		return session.FinalText(batch, batch[0].Subagent) == "Line 3 leaks a file."
	}})
	if err == nil {
		t.Fatal("the lost runner's turn ended")
	}
	// The next runner's machine keeps no worktrees.
	e.cfg.Machine = m.fakeMachine
	if e.h, err = New(e.cfg); err != nil {
		t.Fatal(err)
	}
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	res := e.parentResults(t)
	if len(res) != 1 || res[0].Outcome != tools.OutcomeOK || !strings.HasPrefix(res[0].Content[0].Text, "Line 3 leaks a file.") || !strings.Contains(res[0].Content[len(res[0].Content)-1].Text, CodeIsolationUnavailable) {
		t.Fatalf("results %+v", res)
	}
}

// oneTree is a machine that counts the worktrees made on it.
type oneTree struct {
	fakeMachine
	made *atomic.Int32
}

func (m oneTree) Worktree(context.Context, string, string) (machine.Machine, error) {
	m.made.Add(1)
	return m, nil
}

func (oneTree) Exec(context.Context, machine.ExecRequest) (machine.ExecResult, error) {
	return machine.ExecResult{}, nil
}

// TestARefusedSubagentMakesNoWorktree: a call refused because as many
// subagents run as may makes no worktree and no branch.
func TestARefusedSubagentMakesNoWorktree(t *testing.T) {
	var made atomic.Int32
	e := setup(t, func(c *Config) {
		withReviewer(nil)(c)
		c.MaxConcurrent = 1
		c.Machine = oneTree{fakeMachine{kind: machine.KindHost}, &made}
	})
	ctx := t.Context()
	isolated := `{"subagent":"reviewer","task":"A","isolation":"worktree"}`
	e.stub.Script(model, reply(ir.StopToolUse, spawnCall("toolu_a", isolated), spawnCall("toolu_b", isolated)), reply(ir.StopEndTurn, text("done")))
	first := reply(ir.StopEndTurn, text("one"))
	first.Expect = func(*ir.Request) error {
		// The other call is refused while this one runs.
		for range 100 {
			if len(e.parentResults(t)) > 0 {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		return errors.New("the other call was not refused")
	}
	e.stub.Script(reviewerModel, first)
	e.send(ctx, "Two reviews.")
	if out := e.turn(ctx); out.StopReason != session.StopEndTurn {
		t.Fatalf("outcome %+v", out)
	}
	if n := made.Load(); n != 1 {
		t.Fatalf("%d worktrees made for one subagent that ran", n)
	}
}
