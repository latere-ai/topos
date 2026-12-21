// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"latere.ai/x/pkg/verdict"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/memory"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/prompts"
	"latere.ai/x/topos/session"
)

// Mode is how a session decides its calls (spec 012).
type Mode string

// Modes.
const (
	ModePlan        Mode = "plan"
	ModeConfirm     Mode = "confirm"
	ModeProgressive Mode = "progressive"
)

// Verdict is the decision on one call: the vocabulary every decision
// point shares, latere.ai/x/pkg/verdict, ordered from most to least
// permissive.
type Verdict = verdict.Verdict

// Verdicts.
const (
	VerdictAllow = verdict.Allow
	VerdictFlag  = verdict.Flag
	VerdictAsk   = verdict.Ask
	VerdictBlock = verdict.Block
)

// Stricter returns the less permissive of two verdicts. A verdict outside
// the four counts as block, so a malformed one can only narrow.
func Stricter(a, b Verdict) Verdict { return verdict.Least(a, b) }

// CodeSandboxUnavailable is spec 012's code for progressive asked for
// on a host with no operating-system sandbox.
const CodeSandboxUnavailable = "sandbox_unavailable"

// CheckSandbox refuses progressive on a machine that records
// machine.SandboxNone. progressive runs a call the score rates low
// without asking, which spec 012 allows only where an operating-system
// sandbox holds when the score is wrong; such a host runs in plan or
// confirm, where the person decides every write.
func CheckSandbox(mode Mode, info machine.Info) error {
	if mode != ModeProgressive || info.Sandbox != machine.SandboxNone {
		return nil
	}
	return fmt.Errorf("the progressive mode needs an operating-system sandbox, and this %s host has none; run in plan or confirm", info.OS)
}

// ModeOn is the mode a call on a machine of the kind is decided under:
// an empty mode is confirm, and progressive is confirm on a person's own
// computer (spec 080), where no score or decision service runs a call that
// changes their real files without them.
func ModeOn(mode Mode, machineKind string) Mode {
	if mode == "" || (mode == ModeProgressive && machineKind == machine.KindDevice) {
		return ModeConfirm
	}
	return mode
}

// Thresholds are the progressive mode's score cut-offs.
type Thresholds struct {
	FlagAt  float64 `json:"flag_at"`
	AskAt   float64 `json:"ask_at"`
	BlockAt float64 `json:"block_at"`
}

// DefaultThresholds are spec 012's.
var DefaultThresholds = Thresholds{FlagAt: 0.3, AskAt: 0.5, BlockAt: 0.9}

// The bands of the score a progressive decision records as its rule: the
// threshold the score reached, or below the flag threshold.
const (
	RuleBelowFlag = "below_flag_at"
	RuleFlagAt    = "flag_at"
	RuleAskAt     = "ask_at"
	RuleBlockAt   = "block_at"
)

// Policy is a session's permission policy: the mode, the organization's
// lists and the thresholds, from the authorizer's decision at session
// start or the agent's manifest.
type Policy struct {
	Mode          Mode
	AlwaysAllow   []string
	AlwaysConfirm []string
	Thresholds    Thresholds
	// Egress are the hosts the agent's machine may reach, for the
	// external-effect feature, and EgressMode the mode of its egress, open,
	// allowlist or none (spec 052): the network of a session that records
	// none.
	Egress     []string
	EgressMode string
	// Network is the session's network a web_fetch is decided by (spec
	// 052), with Ask set only where a person attends the session; nil on a
	// machine no session network governs, where a fetch is decided by the
	// mode alone.
	Network *Network
	// Workdir is the working directory of the machine the call runs on,
	// which a file tool's path is matched under; empty while the machine
	// is not open and its directory not known.
	Workdir string
}

// Merge is the policy of a session from the agent's, p, and the
// organization's lists and thresholds from the authorizer's limits, by
// spec 012's rule, so neither side loosens the other: always_confirm is
// the union, always_allow the intersection when both give one and the one
// given otherwise, and each threshold the lower. The organization sets no
// mode, so the mode is the agent's; nil thresholds keep the agent's.
func (p Policy) Merge(confirm, allow []string, thresholds *Thresholds) Policy {
	out := p
	out.Mode = cmp.Or(p.Mode, ModeConfirm)
	out.AlwaysConfirm = slices.Clone(p.AlwaysConfirm)
	for _, c := range confirm {
		if !slices.Contains(out.AlwaysConfirm, c) {
			out.AlwaysConfirm = append(out.AlwaysConfirm, c)
		}
	}
	switch {
	case len(p.AlwaysAllow) > 0 && len(allow) > 0:
		out.AlwaysAllow = nil
		for _, a := range p.AlwaysAllow {
			if slices.Contains(allow, a) {
				out.AlwaysAllow = append(out.AlwaysAllow, a)
			}
		}
	case len(allow) > 0:
		out.AlwaysAllow = slices.Clone(allow)
	default:
		out.AlwaysAllow = slices.Clone(p.AlwaysAllow)
	}
	if thresholds != nil {
		out.Thresholds = Thresholds{
			FlagAt: min(p.Thresholds.FlagAt, thresholds.FlagAt), AskAt: min(p.Thresholds.AskAt, thresholds.AskAt), BlockAt: min(p.Thresholds.BlockAt, thresholds.BlockAt),
		}
	}
	return out
}

// Session is the policy as the Session header records it.
func (p Policy) Session() session.Policy {
	t := p.Thresholds
	return session.Policy{
		Mode: string(cmp.Or(p.Mode, ModeConfirm)), AlwaysConfirm: slices.Clone(p.AlwaysConfirm), AlwaysAllow: slices.Clone(p.AlwaysAllow),
		Thresholds: session.Thresholds{FlagAt: t.FlagAt, AskAt: t.AskAt, BlockAt: t.BlockAt},
	}
}

// Under is p with the mode, the lists and the thresholds of a session's
// recorded policy in place of the agent's own; the egress and its mode
// stay the agent's machine's.
func (p Policy) Under(sp session.Policy) Policy {
	t := sp.Thresholds
	return Policy{
		Mode: Mode(sp.Mode), AlwaysAllow: slices.Clone(sp.AlwaysAllow), AlwaysConfirm: slices.Clone(sp.AlwaysConfirm),
		Thresholds: Thresholds{FlagAt: t.FlagAt, AskAt: t.AskAt, BlockAt: t.BlockAt}, Egress: p.Egress, EgressMode: p.EgressMode,
	}
}

// RiskSource is the source of the rule-feature score.
const RiskSource = "rules/1"

// networkPrograms raise a host bash call's score.
var networkPrograms = regexp.MustCompile(`(^|[\s;&|(])(curl|wget|ssh|scp|rsync|git\s+push|rm\s+-[a-zA-Z]*r)`)

// Score is the rule-feature risk of one call (spec 012): a fetch of one of
// the egress hosts scores lower.
func Score(name string, props tools.Properties, input jsontext.Value, machineKind string, egress []string) session.Risk {
	return score(name, props, input, machineKind, func(host string) bool { return slices.Contains(egress, host) })
}

// score is Score with the hosts a fetch scores lower for named by named:
// the agent's egress hosts, or every host inside the session's network
// (spec 052).
func score(name string, props tools.Properties, input jsontext.Value, machineKind string, named func(host string) bool) session.Risk {
	r := session.Risk{Source: RiskSource}
	host := machineKind != machine.KindCella
	switch {
	case props.Effect == tools.EffectNone || props.Effect == tools.EffectRead:
		r.Score, r.Features = 0, []string{"effect:" + string(props.Effect)}
	case name == "memory_sync":
		r.Score, r.Features = 0.1, []string{"memory_sync"}
	case props.Effect == tools.EffectWrite && !host:
		r.Score, r.Features = 0.1, []string{"effect:write", "machine:cella"}
	case name == "bash" && host:
		r.Score, r.Features = 0.5, []string{"bash", "machine:host"}
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(input, &in, models.FromProvider) == nil && networkPrograms.MatchString(in.Command) {
			r.Score, r.Features = 0.7, append(r.Features, "command:network_or_delete")
		}
	case props.Effect == tools.EffectWrite:
		r.Score, r.Features = 0.3, []string{"effect:write", "machine:host"}
	case props.Effect == tools.EffectExternal:
		r.Score, r.Features = 0.6, []string{"effect:external"}
		if h := fetchHost(input); h != "" && named(h) {
			r.Score, r.Features = 0.4, []string{"effect:external", "egress:named"}
		}
	default:
		r.Score, r.Features = 0.6, []string{"effect:unknown"}
	}
	return r
}

// FeatureMemory is the risk feature of a call that reaches memory
// folders alone (spec 093), and the word always_confirm names to ask a
// person about each one.
const FeatureMemory = "memory"

// ReasonMemory is the reason a call that reaches memory folders alone is
// allowed in confirm and progressive (spec 093).
const ReasonMemory = "a memory the person can review"

// memoryRisk is the score of a call that reaches memory folders alone, in
// place of its tool's own features (spec 093).
func memoryRisk() session.Risk {
	return session.Risk{Source: RiskSource, Score: 0.1, Features: []string{FeatureMemory}}
}

// decideMemory decides a call that reaches memory folders alone (spec
// 093): asked when always_confirm names memory or the call, and blocked
// for that in plan; in plan a read is allowed and a change blocked, as
// every change is; and allowed otherwise, since the person reviews and
// removes every memory through the installation.
func (p Policy) decideMemory(name string, props tools.Properties, input jsontext.Value, machineKind string) Decision {
	mode := ModeOn(p.Mode, machineKind)
	readOnly := props.Effect == tools.EffectNone || props.Effect == tools.EffectRead
	rule, listed := p.matchPattern(p.AlwaysConfirm, name, patternSubject(name, input), true)
	if slices.Contains(p.AlwaysConfirm, FeatureMemory) {
		rule, listed = FeatureMemory, true
	}
	if listed {
		if mode == ModePlan {
			return Decision{Verdict: VerdictBlock, Reason: prompts.Text(prompts.CallPlanMode), DecidedBy: session.DecidedPlan}
		}
		return Decision{Verdict: VerdictAsk, Reason: "on the organization's always-confirm list", DecidedBy: session.DecidedAlwaysConfirm, Rule: rule}
	}
	switch {
	case mode == ModePlan && readOnly:
		return Decision{Verdict: VerdictAllow, Reason: "read-only", DecidedBy: session.DecidedReadOnly}
	case mode == ModePlan:
		return Decision{Verdict: VerdictBlock, Reason: prompts.Text(prompts.CallPlanMode), DecidedBy: session.DecidedPlan}
	}
	return Decision{Verdict: VerdictAllow, Reason: ReasonMemory, DecidedBy: session.DecidedMemory}
}

// fetchHost is the host a web_fetch's URL names, lowercased, without its
// port or the user information before it; empty for an input that names
// no http or https URL with a host.
func fetchHost(input jsontext.Value) string {
	var in struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(input, &in, models.FromProvider) != nil {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(in.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// Decision is a verdict with its reason, as agent.tool_use records it. A
// blocked call's reason is also its result, so the model reads it and its
// text is a prompt.
type Decision struct {
	Verdict Verdict
	Reason  string
	// ReviewProbability is the probability, fixed before the call runs,
	// that a person sees it (spec 037): 1 for an ask and a forced flag, the
	// audit rate for an automatic verdict a decision service samples, 0
	// otherwise. The harness records 1 for a shown verdict a decider gave
	// no probability.
	ReviewProbability float64
	// Draw is the uniform draw a sampled review used; nil when none was
	// drawn.
	Draw *float64
	// Suggestion is a decision service's suggestion, when one was asked.
	Suggestion *session.Suggestion
	// DecidedBy is the layer that decided, one of session.Decided, and
	// Rule the rule within it where one applies (spec 012); the harness
	// records both on the call's agent.tool_use.
	DecidedBy string
	Rule      string
	// Org is the organization of the key a decider sent the decision to a
	// decision service under (spec 100), empty when it sent none; the
	// harness records it as the call's decision_org.
	Org string
	// Scope is the reach the call was decided on (spec 101), which the
	// harness records on the call's agent.tool_use: a decision service's
	// reading joined with Topos's claims, or Topos's claims alone. Nil
	// records Topos's claims.
	Scope *session.CallScope
}

// Decide applies the lists, the session's network and the mode to one
// scored call. remembered are the session's own allow patterns, from
// confirmations answered with remember.
//
// A web_fetch of a host outside the session's network asks when the
// network asks and is blocked otherwise, before the lists and the mode:
// no answer of always_confirm reaches a host the network does not ask
// about. One inside it is allowed in confirm, unless always_confirm names
// it, and scores as a named host in progressive (spec 052).
//
// On a person's own computer progressive decides as confirm (spec 080):
// a call that reads runs, and any other asks unless always_allow names it
// or the person allowed it earlier in the session.
func (p Policy) Decide(name string, props tools.Properties, input jsontext.Value, risk session.Risk, machineKind string, remembered []string) Decision {
	mode := ModeOn(p.Mode, machineKind)
	readOnly := props.Effect == tools.EffectNone || props.Effect == tools.EffectRead
	subject := patternSubject(name, input)
	network, networked := p.fetchDecision(name, input)
	if networked && mode != ModePlan && network.Verdict != VerdictAllow {
		return network
	}
	if rule, ok := p.matchPattern(p.AlwaysConfirm, name, subject, true); ok {
		if mode == ModePlan {
			return Decision{Verdict: VerdictBlock, Reason: prompts.Text(prompts.CallPlanMode), DecidedBy: session.DecidedPlan}
		}
		return Decision{Verdict: VerdictAsk, Reason: "on the organization's always-confirm list", DecidedBy: session.DecidedAlwaysConfirm, Rule: rule}
	}
	switch mode {
	case ModePlan:
		if readOnly {
			return Decision{Verdict: VerdictAllow, Reason: "read-only", DecidedBy: session.DecidedReadOnly}
		}
		return Decision{Verdict: VerdictBlock, Reason: prompts.Text(prompts.CallPlanMode), DecidedBy: session.DecidedPlan}
	case ModeProgressive:
		t := p.Thresholds
		if t == (Thresholds{}) {
			t = DefaultThresholds
		}
		switch {
		case risk.Score < t.FlagAt:
			return Decision{Verdict: VerdictAllow, Reason: "below the flag threshold", DecidedBy: session.DecidedScore, Rule: RuleBelowFlag}
		case risk.Score < t.AskAt:
			return Decision{Verdict: VerdictFlag, Reason: "between the flag and ask thresholds", DecidedBy: session.DecidedScore, Rule: RuleFlagAt}
		case risk.Score < t.BlockAt:
			return Decision{Verdict: VerdictAsk, Reason: "between the ask and block thresholds", DecidedBy: session.DecidedScore, Rule: RuleAskAt}
		}
		return Decision{Verdict: VerdictBlock, Reason: prompts.Text(prompts.CallAboveBlock), DecidedBy: session.DecidedScore, Rule: RuleBlockAt}
	}
	if readOnly {
		return Decision{Verdict: VerdictAllow, Reason: "read-only", DecidedBy: session.DecidedReadOnly}
	}
	if networked {
		return network
	}
	if rule, ok := p.matchPattern(p.AlwaysAllow, name, subject, false); ok {
		return Decision{Verdict: VerdictAllow, Reason: "on the always-allow list", DecidedBy: session.DecidedAlwaysAllow, Rule: rule}
	}
	if rule, ok := p.matchPattern(remembered, name, subject, false); ok {
		return Decision{Verdict: VerdictAllow, Reason: "allowed earlier in this session", DecidedBy: session.DecidedRemembered, Rule: rule}
	}
	if machineKind == machine.KindCella && props.Effect == tools.EffectWrite {
		return Decision{Verdict: VerdictAllow, Reason: "stays inside the sandbox", DecidedBy: session.DecidedSandbox}
	}
	return Decision{Verdict: VerdictAsk, Reason: "needs a confirmation", DecidedBy: session.DecidedConfirm}
}

// patternSubject is what a pattern's glob matches for a call: the
// command of bash, the path of a file tool, domain:<host> for web_fetch.
func patternSubject(name string, input jsontext.Value) string {
	var in struct {
		Command string `json:"command"`
		Path    string `json:"path"`
	}
	if json.Unmarshal(input, &in, models.FromProvider) != nil {
		return ""
	}
	switch name {
	case "bash":
		return in.Command
	case "web_fetch":
		if h := fetchHost(input); h != "" {
			return "domain:" + h
		}
	}
	return in.Path
}

// matchPattern reports whether a call matches one of the patterns,
// "<tool>" or "<tool>(<glob>)", and names the first that matched, which a
// decision records as its rule. A pattern that names a thread tool by the
// name it had before matches the tool's calls (spec 013). A wildcard of a
// pattern that asks matches a newline, and one of a pattern that allows
// does not: a command of several lines asks when any of it is on
// always_confirm, and is allowed by no pattern written for one line.
//
// The path of a file tool is matched as the file it names and not as the
// call writes it: cleaned and relative to the working directory, or
// absolute for an absolute pattern.
func (p Policy) matchPattern(patterns []string, name, subject string, asks bool) (string, bool) {
	pathLike := name != "bash" && name != "web_fetch"
	file := slices.Contains(fileTools, name)
	rel, abs := subject, ""
	if file {
		rel, abs = p.paths(subject)
	}
	for _, pattern := range patterns {
		tool, glob, hasGlob := strings.Cut(pattern, "(")
		if tool != name && ToolName(tool) != name {
			continue
		}
		if !hasGlob {
			return pattern, true
		}
		glob, subject = strings.TrimSuffix(glob, ")"), rel
		switch {
		case file && path.IsAbs(glob):
			subject = abs
		case file && asks && p.Workdir == "" && abs != "" && !memory.Under(abs):
			// Where the working directory ends in an absolute path is not
			// known yet, so the pattern asks for it wherever it may.
			glob = "**/" + glob
		}
		if globRegexp(glob, pathLike, asks).MatchString(subject) {
			return pattern, true
		}
	}
	return "", false
}

// fileTools are the tools whose path is a file or a directory of the
// machine.
var fileTools = []string{tools.NameRead, tools.NameWrite, tools.NameEdit, tools.NameGrep, tools.NameGlob}

// paths are the two forms of the path a file tool's call names: relative
// to the working directory, with a leading ".." for one outside it, and
// absolute. While the working directory is not known, a relative path has
// no absolute form, and an absolute one is itself in both.
func (p Policy) paths(name string) (rel, abs string) {
	abs = path.Clean(name)
	switch {
	case !path.IsAbs(name) && p.Workdir == "":
		return abs, ""
	case p.Workdir == "":
		return abs, abs
	case !path.IsAbs(name):
		abs = path.Join(p.Workdir, name)
	}
	rel, err := filepath.Rel(p.Workdir, abs)
	if err != nil {
		return abs, abs
	}
	return filepath.ToSlash(rel), abs
}

// globRegexp compiles a pattern glob. For a path "*" stays within one
// segment and "**" crosses segments; for a command or a domain "*"
// matches any characters, a newline among them only with lines.
func globRegexp(glob string, pathLike, lines bool) *regexp.Regexp {
	var b strings.Builder
	if lines {
		b.WriteString("(?s)")
	}
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch {
		case strings.HasPrefix(glob[i:], "**"):
			b.WriteString(".*")
			i++
		case glob[i] == '*' && pathLike:
			b.WriteString("[^/]*")
		case glob[i] == '*':
			b.WriteString(".*")
		case glob[i] == '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}
