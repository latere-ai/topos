// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"encoding/json/jsontext"
	"reflect"
	"slices"
	"testing"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/session"
)

func props(e tools.Effect) tools.Properties { return tools.Properties{Effect: e} }

func TestScoreFollowsTheRuleFeatures(t *testing.T) {
	egress := []string{"api.example.com"}
	for _, c := range []struct {
		name, input, kind string
		effect            tools.Effect
		want              float64
	}{
		{"read", `{}`, machine.KindHost, tools.EffectRead, 0},
		{"todo", `{}`, machine.KindHost, tools.EffectNone, 0},
		{"memory_sync", `{}`, machine.KindHost, tools.EffectWrite, 0.1},
		{"write", `{}`, machine.KindCella, tools.EffectWrite, 0.1},
		{"bash", `{"command":"go test ./..."}`, machine.KindCella, tools.EffectWrite, 0.1},
		{"write", `{}`, machine.KindHost, tools.EffectWrite, 0.3},
		{"bash", `{"command":"go test ./..."}`, machine.KindHost, tools.EffectWrite, 0.5},
		{"bash", `{"command":"git push origin main"}`, machine.KindHost, tools.EffectWrite, 0.7},
		{"bash", `{"command":"make && rm -rf build"}`, machine.KindHost, tools.EffectWrite, 0.7},
		{"bash", `{"command":"curl https://x"}`, machine.KindHost, tools.EffectWrite, 0.7},
		{"web_fetch", `{"url":"https://api.example.com/v1"}`, machine.KindHost, tools.EffectExternal, 0.4},
		{"web_fetch", `{"url":"http://API.example.com:8080/"}`, machine.KindHost, tools.EffectExternal, 0.4},
		{"web_fetch", `{"url":"https://elsewhere.example.org"}`, machine.KindHost, tools.EffectExternal, 0.6},
		{"web_fetch", `nope`, machine.KindHost, tools.EffectExternal, 0.6},
		{"custom", `{}`, machine.KindHost, "", 0.6},
	} {
		r := Score(c.name, props(c.effect), jsontext.Value(c.input), c.kind, egress)
		if r.Score != c.want || r.Source != RiskSource || len(r.Features) == 0 {
			t.Fatalf("Score(%s %s on %s) = %+v, want %v", c.name, c.input, c.kind, r, c.want)
		}
	}
}

func TestDecideAppliesTheModeAndTheLists(t *testing.T) {
	low := session.Risk{Score: 0.1}
	mid := session.Risk{Score: 0.4}
	high := session.Risk{Score: 0.6}
	top := session.Risk{Score: 0.95}
	write := props(tools.EffectWrite)
	read := props(tools.EffectRead)
	cmd := jsontext.Value(`{"command":"make deploy"}`)
	path := jsontext.Value(`{"path":"docs/a/b.md"}`)
	for _, c := range []struct {
		name   string
		policy Policy
		tool   string
		props  tools.Properties
		input  jsontext.Value
		risk   session.Risk
		kind   string
		rem    []string
		want   Verdict
	}{
		{"plan read", Policy{Mode: ModePlan}, "read", read, path, low, machine.KindHost, nil, VerdictAllow},
		{"plan write", Policy{Mode: ModePlan}, "write", write, path, low, machine.KindHost, nil, VerdictBlock},
		{"plan confirm list", Policy{Mode: ModePlan, AlwaysConfirm: []string{"read"}}, "read", read, path, low, machine.KindHost, nil, VerdictBlock},
		{"confirm read", Policy{}, "read", read, path, low, machine.KindHost, nil, VerdictAllow},
		{"confirm write", Policy{Mode: ModeConfirm}, "write", write, path, low, machine.KindHost, nil, VerdictAsk},
		{"confirm allow list", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"write(docs/**)"}}, "write", write, path, low, machine.KindHost, nil, VerdictAllow},
		{"confirm allow list miss", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"write(src/*)"}}, "write", write, path, low, machine.KindHost, nil, VerdictAsk},
		{"single star stays in a segment", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"write(docs/*)"}}, "write", write, path, low, machine.KindHost, nil, VerdictAsk},
		{"confirm remembered", Policy{Mode: ModeConfirm}, "bash", write, cmd, low, machine.KindHost, []string{"bash(make *)"}, VerdictAllow},
		{"confirm cella write", Policy{Mode: ModeConfirm}, "bash", write, cmd, low, machine.KindCella, nil, VerdictAllow},
		{"always confirm wins", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"bash"}, AlwaysConfirm: []string{"bash(make deploy*)"}}, "bash", write, cmd, low, machine.KindCella, nil, VerdictAsk},
		{"progressive allow", Policy{Mode: ModeProgressive}, "bash", write, cmd, low, machine.KindHost, nil, VerdictAllow},
		{"progressive flag", Policy{Mode: ModeProgressive}, "bash", write, cmd, mid, machine.KindHost, nil, VerdictFlag},
		{"progressive ask", Policy{Mode: ModeProgressive}, "bash", write, cmd, high, machine.KindHost, nil, VerdictAsk},
		{"progressive block", Policy{Mode: ModeProgressive}, "bash", write, cmd, top, machine.KindHost, nil, VerdictBlock},
		{"progressive thresholds", Policy{Mode: ModeProgressive, Thresholds: Thresholds{FlagAt: 0.05, AskAt: 0.08, BlockAt: 0.09}}, "bash", write, cmd, low, machine.KindHost, nil, VerdictBlock},
		{"progressive confirm list", Policy{Mode: ModeProgressive, AlwaysConfirm: []string{"bash"}}, "bash", write, cmd, low, machine.KindHost, nil, VerdictAsk},
		{"web domain", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"web_fetch(domain:*.example.com)"}}, "web_fetch", props(tools.EffectExternal), jsontext.Value(`{"url":"https://docs.example.com/x"}`), high, machine.KindHost, nil, VerdictAllow},
		{"bad input", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"bash(make*)"}}, "bash", write, jsontext.Value(`[`), low, machine.KindHost, nil, VerdictAsk},
		{"other tool", Policy{Mode: ModeConfirm, AlwaysAllow: []string{"edit"}}, "write", write, path, low, machine.KindHost, nil, VerdictAsk},
	} {
		d := c.policy.Decide(c.tool, c.props, c.input, c.risk, c.kind, c.rem)
		if d.Verdict != c.want || d.Reason == "" {
			t.Fatalf("%s: %+v, want %s", c.name, d, c.want)
		}
	}
}

func TestStricterOrdersVerdicts(t *testing.T) {
	order := []Verdict{VerdictAllow, VerdictFlag, VerdictAsk, VerdictBlock}
	for i, a := range order {
		for j, b := range order {
			want := order[max(i, j)]
			if got := Stricter(a, b); got != want {
				t.Fatalf("Stricter(%s, %s) = %s", a, b, got)
			}
		}
	}
	// A verdict outside the four counts as block whichever side it is on:
	// ranked by its index in a list, it was the most permissive, so an
	// unknown verdict composed with allow allowed.
	for _, unknown := range []Verdict{"", "deny", "ALLOW"} {
		if got := Stricter(unknown, VerdictAllow); got != VerdictBlock {
			t.Fatalf("Stricter(%q, allow) = %s, want block", unknown, got)
		}
		if got := Stricter(VerdictAllow, unknown); got != VerdictBlock {
			t.Fatalf("Stricter(allow, %q) = %s, want block", unknown, got)
		}
	}
}

// decided is a call's decision by the policy's own Decide and, for the
// calls the rules settle, by the Settle a decision service's decider asks.
func decided(t *testing.T, p Policy, tool, input, kind string, remembered ...string) Verdict {
	t.Helper()
	in, write := jsontext.Value(input), props(tools.EffectWrite)
	risk := Score(tool, write, in, kind, nil)
	d := p.Decide(tool, write, in, risk, kind, remembered)
	s, ok := p.Settle(Call{Policy: p, Name: tool, Props: write, Input: in, MachineKind: kind, Remembered: remembered}, risk)
	if ok && s.Verdict != d.Verdict {
		t.Errorf("%s %s: Settle says %s, Decide %s", tool, input, s.Verdict, d.Verdict)
	}
	return d.Verdict
}

// TestACommandOfSeveralLines: a confirm pattern matches a command whatever
// lines are around what it names, and an allow or a remembered pattern
// matches no command with a second line, so neither list loosens.
func TestACommandOfSeveralLines(t *testing.T) {
	ask := Policy{Mode: ModeConfirm, AlwaysConfirm: []string{"bash(*git push*)"}}
	for _, cmd := range []string{`git push origin main`, `git push origin main\n`, `cd repo\ngit push origin main`, `git push\necho done`} {
		if v := decided(t, ask, "bash", `{"command":"`+cmd+`"}`, machine.KindCella); v != VerdictAsk {
			t.Errorf("%q on always_confirm: %s", cmd, v)
		}
	}
	allow := Policy{Mode: ModeConfirm, AlwaysAllow: []string{"bash(go test*)"}}
	for cmd, want := range map[string]Verdict{`go test ./...`: VerdictAllow, `go test ./...\nmake deploy`: VerdictAsk} {
		if v := decided(t, allow, "bash", `{"command":"`+cmd+`"}`, machine.KindHost); v != want {
			t.Errorf("%q on always_allow: %s, want %s", cmd, v, want)
		}
		if v := decided(t, Policy{}, "bash", `{"command":"`+cmd+`"}`, machine.KindHost, "bash(go test*)"); v != want {
			t.Errorf("%q remembered: %s, want %s", cmd, v, want)
		}
	}
}

// TestAPathPatternMatchesTheFile: a pattern matches the file a call names,
// however the call writes its path, and an absolute pattern the file's
// absolute path.
func TestAPathPatternMatchesTheFile(t *testing.T) {
	list := func(allow bool, workdir, pattern string) Policy {
		p := Policy{Mode: ModeConfirm, Workdir: workdir}
		if allow {
			p.AlwaysAllow = []string{pattern}
		} else {
			p.AlwaysConfirm = []string{pattern}
		}
		return p
	}
	const work = "/workspace"
	for _, c := range []struct {
		pattern, path string
		matches       bool
	}{
		{"write(src/**)", "src/a.go", true},
		{"write(src/**)", "./src/../src/a.go", true},
		{"write(src/**)", "/workspace/src/a.go", true},
		{"write(src/**)", "src/../.github/workflows/x.yml", false},
		{"write(src/**)", "/workspace/src/../.github/x.yml", false},
		{"write(src/**)", "/elsewhere/src/a.go", false},
		{"write(*.md)", "/workspace/README.md", true},
		{"write(*.md)", "docs/a.md", false},
		{"write(**)", "/elsewhere/a.go", true},
		{"write(/workspace/src/**)", "src/a.go", true},
		{"write(/workspace/src/**)", "/workspace/./src/a.go", true},
		{"write(/workspace/src/**)", "../workspace/src/a.go", true},
		{"write(/workspace/src/**)", "deploy/a.go", false},
		{"write(/etc/**)", "../etc/hosts", true},
	} {
		in := `{"path":"` + c.path + `"}`
		want := map[bool]Verdict{true: VerdictAllow, false: VerdictAsk}[c.matches]
		if v := decided(t, list(true, work, c.pattern), "write", in, machine.KindHost); v != want {
			t.Errorf("%s on always_allow, %s: %s, want %s", c.pattern, c.path, v, want)
		}
		want = map[bool]Verdict{true: VerdictAsk, false: VerdictAllow}[c.matches]
		if v := decided(t, list(false, work, c.pattern), "write", in, machine.KindCella); v != want {
			t.Errorf("%s on always_confirm, %s: %s, want %s", c.pattern, c.path, v, want)
		}
	}
	// A machine opened on demand has no directory yet: a confirm pattern
	// asks for an absolute path that may be the one it names, and an allow
	// pattern allows none.
	for path, want := range map[string]Verdict{"/workspace/deploy/prod.yaml": VerdictAsk, "deploy/prod.yaml": VerdictAsk, "/workspace/src/a.go": VerdictAllow} {
		if v := decided(t, list(false, "", "write(deploy/**)"), "write", `{"path":"`+path+`"}`, machine.KindCella); v != want {
			t.Errorf("%s before the machine opens: %s, want %s", path, v, want)
		}
	}
	if v := decided(t, list(true, "", "write(deploy/**)"), "write", `{"path":"/workspace/deploy/prod.yaml"}`, machine.KindHost); v != VerdictAsk {
		t.Errorf("an allow pattern before the machine opens: %s", v)
	}
	// The path another tool names is not a file of the machine.
	if v := decided(t, list(true, work, "mcp__wiki__save(/docs/*)"), "mcp__wiki__save", `{"path":"/docs/a"}`, machine.KindHost); v != VerdictAllow {
		t.Errorf("a pattern for another tool's path: %s", v)
	}
}

func TestGlobRegexpQuotesItsText(t *testing.T) {
	if !globRegexp("git status (short)?", false, false).MatchString("git status (short)x") {
		t.Fatal("a literal pattern with regexp characters")
	}
	if globRegexp("a.b", false, false).MatchString("axb") {
		t.Fatal("a dot matched any character")
	}
}

// TestProgressiveNeedsASandbox: progressive is refused on a host that
// records no operating-system sandbox, and plan and confirm run there;
// a machine with a sandbox driver, or one that names none, runs every
// mode.
func TestProgressiveNeedsASandbox(t *testing.T) {
	none := machine.Info{Kind: machine.KindHost, OS: "windows", Sandbox: machine.SandboxNone}
	if err := CheckSandbox(ModeProgressive, none); err == nil {
		t.Fatal("progressive ran on a host without a sandbox")
	}
	for _, mode := range []Mode{ModePlan, ModeConfirm, ""} {
		if err := CheckSandbox(mode, none); err != nil {
			t.Errorf("%q on a host without a sandbox: %v", mode, err)
		}
	}
	for _, sandbox := range []string{"host", ""} {
		if err := CheckSandbox(ModeProgressive, machine.Info{Kind: machine.KindHost, Sandbox: sandbox}); err != nil {
			t.Errorf("progressive with sandbox %q: %v", sandbox, err)
		}
	}
}

// TestPolicyMergeNeverLoosens is spec 012's merge of the agent's
// approvals with the organization's limits: always_confirm is the union,
// always_allow the intersection when both give one and the one given
// otherwise, each threshold the lower, the mode the agent's, and the
// merged policy survives the Session header whole.
func TestPolicyMergeNeverLoosens(t *testing.T) {
	agent := Policy{
		Mode: ModeProgressive, AlwaysConfirm: []string{"bash(rm*)"}, AlwaysAllow: []string{"bash(go test*)", "bash(ls*)"},
		Thresholds: DefaultThresholds, Egress: []string{"proxy.golang.org"},
	}
	org := &Thresholds{FlagAt: 0.2, AskAt: 0.6, BlockAt: 0.95}
	got := agent.Merge([]string{"bash(git push*)", "bash(rm*)"}, []string{"bash(go test*)", "read"}, org)
	want := Policy{
		Mode: ModeProgressive, AlwaysConfirm: []string{"bash(rm*)", "bash(git push*)"}, AlwaysAllow: []string{"bash(go test*)"},
		Thresholds: Thresholds{FlagAt: 0.2, AskAt: 0.5, BlockAt: 0.9}, Egress: []string{"proxy.golang.org"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merged\n%+v\nwant\n%+v", got, want)
	}
	if got := agent.Merge(nil, []string{"read"}, nil); len(got.AlwaysAllow) != 0 {
		t.Fatalf("two lists with nothing in common allow %v", got.AlwaysAllow)
	}
	bare := Policy{Thresholds: DefaultThresholds}
	if got := bare.Merge(nil, []string{"read"}, nil); got.Mode != ModeConfirm || !slices.Equal(got.AlwaysAllow, []string{"read"}) || got.Thresholds != DefaultThresholds {
		t.Fatalf("only the organization's list: %+v", got)
	}
	if got := agent.Merge(nil, nil, nil); !slices.Equal(got.AlwaysAllow, agent.AlwaysAllow) || !slices.Equal(got.AlwaysConfirm, agent.AlwaysConfirm) {
		t.Fatalf("no limits: %+v", got)
	}
	if back := agent.Under(want.Session()); !reflect.DeepEqual(back, want) {
		t.Fatalf("through the header\n%+v\nwant\n%+v", back, want)
	}
}
