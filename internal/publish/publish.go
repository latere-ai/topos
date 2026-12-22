// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package publish is the publish tool of spec 043: it publishes a folder
// of a hosted session's sandbox as the session's own app at the
// installation's app host, waits for the preview the host builds of it,
// and releases it to the app's address, in the same call when it is asked
// to release (spec 059). The call that creates the app names it and asks
// for its address (spec 067). A call with access changes who can open an
// app once a person approved it: alone it publishes nothing, and beside a
// folder or a release it publishes or releases first. The runner
// reaches the app host with the session's own short token, which never
// enters the sandbox; the folder is pushed by the sandbox's own git, which
// reaches the installation's git host with the session's git credential
// (spec 019).
package publish

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"latere.ai/x/pkg/llmdialect/ir"
	"latere.ai/x/pkg/llmdialect/lux"
	"latere.ai/x/pkg/otel"

	"latere.ai/x/topos/harness/tools"
	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/prompts"
	"latere.ai/x/topos/runner"
	"latere.ai/x/topos/session"
)

// Name is the tool's name.
const Name = session.ToolPublish

// The limits of spec 043. Wait is stated in the tool's description, which
// a test holds to it.
const (
	// Wait is the longest a call waits for a preview or a release.
	Wait = 10 * time.Minute
	// PollEvery is how often the app host is read while a call waits.
	PollEvery = 3 * time.Second
	// LogTail is how many lines of a failed build's log the model reads.
	LogTail = 40
	// gitTimeout bounds the commit and the push in the sandbox.
	gitTimeout = 5 * time.Minute
	// requestTimeout bounds one request to the app host.
	requestTimeout = 30 * time.Second
	// maxAnswer bounds what is read of one answer of the app host.
	maxAnswer = 4 << 20
	// maxUnanswered is how many reads in a row a wait makes of a host that
	// does not answer them before it gives up: half a minute at PollEvery,
	// longer than a host takes to restart.
	maxUnanswered = 10
)

// MaxName is the most characters of the name a call gives the app it
// creates (spec 067). The app host's contract states no bound for a name,
// so the tool keeps its own: room for a few words in any script, and short
// of the sentence a model may write in a name's place.
const MaxName = 80

// MaxAddress is the most characters of the address a call asks for the app
// it creates (spec 067): the longest slug an app host takes (spec 043).
const MaxAddress = 40

// addressForm is the form of such an address: words of lowercase Latin
// letters and digits joined by single hyphens, with no hyphen at either
// end. With MaxAddress it is the rule an app host holds a slug to, so the
// host refuses an address the tool sends only for what the host alone
// knows.
var addressForm = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// addressRefused are the codes an app host refuses a create with for the
// slug the create names (spec 067): a slug that is no address there, one
// another app has, one the host reserves, one it holds for the owner of
// an app that had it, and one whose repository name the owner already
// has.
var addressRefused = []string{"invalid_slug", "slug_taken", "slug_reserved", "slug_held", "repository_name_taken"}

// DefaultAudience is TOPOS_APPS_AUDIENCE's default.
const DefaultAudience = "apps"

// schema is the tool's input.
var schema = jsontext.Value(`{
  "type": "object",
  "properties": {
    "path": {"type": "string", "description": "The folder to publish; a relative path resolves against the working directory. Default: the checkout of the app that app names, else the folder last published to this session's own app, else the working directory."},
    "name": {"type": "string", "description": "A short name for a new site, two to four words, in the language of the site, as a person would call it: Class of 2009, Tide Tables. Used once, by the call that creates this session's own app: it becomes the app's name. Leave it out once the app exists: it renames nothing. Without one, a new app takes the session's title."},
    "address": {"type": "string", "description": "A short address for a new site, two to four words in lowercase Latin letters and digits joined by single hyphens, made from what the site is: class-of-2009, tide-tables. In plain Latin letters even when the site is in another script. Used once, by the call that creates this session's own app, beside name: the app is created at this address when it is free, and the result names the address the app has, which may be another. Leave it out once the app exists: it moves no app. Without one, the app's address is made from its name."},
    "app": {"type": "string", "description": "The slug of the app to publish to, release or change the access of: one the session was given, or one this session created. Default: the app whose checkout path is in, else this session's own app; a release that names neither app nor path, and a call with access and neither path nor release that names no app, takes the app this session has a preview of, else the one app it has published."},
    "release": {"type": "boolean", "description": "True to publish the folder, wait for its build, and release it to the app's own address, in one call."},
    "access": {"type": "string", "enum": ["link", "private"], "description": "Changes who can open the app: link lets anyone who has the app's address open it without signing in, private only the person and the people they share it with. With path or release, the call publishes first and then changes who can open the app it published to; with neither, it changes that and nothing else. The call waits for the person's approval."}
  },
  "additionalProperties": false
}`)

// Options configure the tool of every session of an installation.
type Options struct {
	// URL is TOPOS_APPS_URL, the app host's root.
	URL string
	// Audience is TOPOS_APPS_AUDIENCE; empty is DefaultAudience.
	Audience string
	// GitURL is TOPOS_ORIGO_URL, the git host the sandbox's git sends
	// the session's credential to; an app's repository must be on it.
	GitURL string
	// HTTP reaches the app host; nil is the instrumented client.
	HTTP *http.Client
	// Wait and PollEvery replace the limits of the same names when set,
	// for a test.
	Wait, PollEvery time.Duration
}

// Configured reports whether the installation has an app host to publish
// to.
func (o Options) Configured() bool { return o.URL != "" && o.GitURL != "" }

// Tool is the publish tool of one session's drive.
type Tool struct {
	o      Options
	s      session.Session
	tokens *runner.TokenSource
}

// New is the tool of session s, reaching the app host with the drive's
// tokens; nil tokens answers every call that the installation mints no
// credential for its app host.
func New(o Options, s session.Session, tokens *runner.TokenSource) *Tool {
	o.Audience = cmp.Or(o.Audience, DefaultAudience)
	o.Wait = cmp.Or(o.Wait, Wait)
	o.PollEvery = cmp.Or(o.PollEvery, PollEvery)
	if o.HTTP == nil {
		o.HTTP = otel.HTTPClient()
	}
	o.URL = strings.TrimRight(o.URL, "/")
	return &Tool{o: o, s: s, tokens: tokens}
}

// Definition is what the model sees.
func (t *Tool) Definition() tools.Definition {
	return tools.Definition{Name: Name, Description: prompts.Text(prompts.ToolPublish), InputSchema: schema}
}

// Properties: one call at a time, and an effect outside the machine, so
// a call asks in confirm and progressive alike (spec 012).
func (t *Tool) Properties() tools.Properties {
	return tools.Properties{Effect: tools.EffectExternal}
}

// confirmAccess is why a call with access waits for a person, as its
// agent.tool_use records it, and confirmPublishAccess why one that also
// publishes or releases does.
const (
	confirmAccess        = "changes who can open the app, which a person approves every time"
	confirmPublishAccess = "publishes and changes who can open the app, which a person approves every time"
)

// Confirm holds every call with access for a person (spec 043): who can
// open an app changes only once a person approved that call, whatever the
// agent's lists, an earlier answer or the mode would run without asking. A
// call that names access beside a folder or a release is held once, and
// that one approval publishes and changes who can open the app.
func (t *Tool) Confirm(c tools.Call) string {
	in, err := decode(c.Input)
	switch {
	case err != nil || in.Access == "":
		return ""
	case in.publishes():
		return confirmPublishAccess
	}
	return confirmAccess
}

// Reach is what a publish call reaches (spec 101): the app host, always;
// public when the call sets access link, or releases an app anyone with
// its address opens, and not when the app is private and stays so;
// irreversible for access link and recoverable for a release, a preview
// or access private; a first contact when the call creates the thread's
// own app; and its target the app, by its id where the session knows
// one, primary for a release or a change of who can open it and own for
// a preview. Nothing in it names the app or the folder.
func (t *Tool) Reach(c tools.Call) tools.Reach {
	in, err := decode(c.Input)
	if err != nil {
		return tools.Reach{}
	}
	target := &tools.ReachTarget{Kind: "app", Class: session.TargetOwn}
	if in.Release || in.accessAlone() {
		target.Class = session.TargetPrimary
	}
	out := tools.Reach{Undo: session.UndoRecoverable, Crosses: session.Crosses{Remote: new(true)}, Target: target}
	// The app the call reaches, where the input and the thread's state
	// name it: a slug the call names or the one app it may use, an app
	// attached to the session, chosen by the folder when it runs, or the
	// thread's own, which a first call creates.
	var known *session.PublishMeta
	slug, refused := t.pick(c.State, in)
	switch {
	case refused != nil:
	case slug != "":
		known, out.Contact = c.State.Apps[slug], session.ContactRepeat
		if r, _, ok := t.attachment(c.State, slug); ok && r.App.ID != "" {
			target.ID = r.App.ID
		}
	case slices.ContainsFunc(session.Repositories(t.s), func(r session.Resource) bool { return r.App != nil }):
		out.Contact = session.ContactRepeat
	case c.State.App != nil:
		known, out.Contact = c.State.App, session.ContactRepeat
	default:
		out.Contact = session.ContactFirst
	}
	if known != nil && target.ID == "" {
		target.ID = known.AppID
	}
	var visibility string
	if known != nil {
		visibility = known.Visibility
	}
	switch {
	case in.Access == session.PublishAccessLink:
		out.Undo, out.Crosses.Public = session.UndoIrreversible, new(true)
	case in.Access == session.PublishAccessPrivate:
		out.Crosses.Public = new(false)
	case visibility == session.VisibilityPrivate:
		out.Crosses.Public = new(false)
	case in.Release && (visibility == session.VisibilityUnlisted || visibility == session.VisibilityPublic):
		out.Crosses.Public = new(true)
	}
	return out
}

type input struct {
	Path    string `json:"path"`
	App     string `json:"app"`
	Release bool   `json:"release"`
	// Name is the name the call gives the thread's own app when it creates
	// it, and Address the address it asks for it (spec 067). A call that
	// creates none ignores both: one that publishes to an app that exists,
	// and one with access alone.
	Name    string `json:"name"`
	Address string `json:"address"`
	// Access is session.PublishAccessLink or PublishAccessPrivate, empty
	// for a call that changes nothing of who can open the app.
	Access string `json:"access"`
}

// publishes reports whether the call publishes or releases: it names a
// folder or asks for a release. A call with access that does neither
// changes who can open an app and nothing else.
func (in input) publishes() bool { return in.Path != "" || in.Release }

// accessAlone reports whether the call changes who can open an app and
// nothing else.
func (in input) accessAlone() bool { return in.Access != "" && !in.publishes() }

// visibility is who can open the app a as a publish's text says it: none
// for a call that changes who can open the app once it published, whose
// text says who can open it after the change.
func (in input) visibility(a hostApp) string {
	if in.Access != "" {
		return ""
	}
	return a.Visibility
}

// target is the app a call publishes to or releases (spec 059): an
// attached app, with its repository and the absolute path of its
// checkout, or the thread's own, with the thread's last result for it.
type target struct {
	// slug is the app's slug, "" for the thread's own app when the call
	// names none, which ensureApp finds or creates. An attached app's is
	// the slug the session was given it by, which names its checkout.
	slug string
	// id is an attached app's id at the app host: the one the session was
	// given it with, else the one the thread's last result for it names,
	// "" while neither names one (spec 071). The thread's own app's is in
	// last.
	id string
	// repo is an attached app's repository, nil for an own app, and dir
	// its checkout's absolute path and rel that path under the working
	// directory.
	repo     *session.Resource
	dir, rel string
	// last is the thread's last result for an own app.
	last *session.PublishMeta
}

func (g target) attached() bool { return g.repo != nil }

// meta is a result's meta for the app a, as the host answered it, marked
// attached for an attached app, so the thread's state never folds an
// attached app as its own.
func (g target) meta(a hostApp) *session.PublishMeta {
	return &session.PublishMeta{App: a.Slug, AppID: a.ID, Name: a.Name, URL: a.URL, Visibility: a.Visibility, Attached: g.attached()}
}

// noCredential is why a drive with no token source cannot publish.
const noCredential = "this server mints no credential for its app host"

// foreignJSON reads JSON this package does not produce: the model's input
// to the tool and the lines of a build log. Duplicate members, bytes that
// are not UTF-8 and member names in any letter case are read, not refused.
var foreignJSON = json.JoinOptions(
	jsontext.AllowDuplicateNames(true),
	jsontext.AllowInvalidUTF8(true),
	json.MatchCaseInsensitiveNames(true),
)

// decode reads a call's input; an empty input is {}.
func decode(raw jsontext.Value) (input, error) {
	var in input
	if len(bytes.TrimSpace(raw)) == 0 {
		return in, nil
	}
	err := json.Unmarshal(raw, &in, foreignJSON)
	return in, err
}

// Check refuses, before the call is decided, a call Run would refuse on
// its input alone, so no person approves it (spec 059): a drive with no
// token source, an app the session may not publish to, a release that
// names no app while it could mean several, a folder outside the named
// attached app's checkout, and a call with access alone that has no app
// to change. A call with access beside a folder or a release is checked
// as the publish it starts with, which may create the app it then
// changes. It reaches neither the machine nor the app host. A folder
// whose place in the checkout depends on a working directory the machine
// has not reported yet, an absolute path or one that climbs out with
// "..", is left to Run.
func (t *Tool) Check(c tools.Call) *tools.Result {
	in, err := decode(c.Input)
	if err != nil {
		return nil
	}
	if t.tokens == nil {
		r := unavailable(noCredential)
		return &r
	}
	if in.accessAlone() {
		_, refused := t.accessApp(c.State, in)
		return refused
	}
	slug, refused := t.pick(c.State, in)
	if refused != nil || slug == "" || in.Path == "" {
		return refused
	}
	var w string
	if c.Machine != nil {
		w = c.Machine.Info().Workdir
	}
	if w == "" {
		if path.IsAbs(in.Path) || climbs(in.Path) {
			return nil
		}
		// A relative path that stays under the working directory is in
		// the checkout or not whatever that directory is.
		w = "/"
	}
	g, ok := t.attachedApp(c.State, w, slug)
	if !ok {
		return nil
	}
	return outside(g, w, in.Path)
}

// climbs reports whether the relative path p leaves the directory it is
// resolved against.
func climbs(p string) bool {
	p = path.Clean(p)
	return p == ".." || strings.HasPrefix(p, "../")
}

// Run publishes the folder the call names, or with release publishes it
// and releases what it built, and with access then changes who can open
// the app it published to; with access alone it changes that and nothing
// else. The app is resolved before any request, and a call that names an
// app the session may not publish to is refused then, as Check refuses it
// before the call is decided. A failure of the app host, the git host or
// the machine is the call's error result, which the model reads; a Go
// error is a lost lease or a released machine, which stop the turn.
func (t *Tool) Run(ctx context.Context, c tools.Call) (tools.Result, error) {
	in, err := decode(c.Input)
	if err != nil {
		// The registry checked the input against the schema, so a failure
		// here is the harness's.
		return tools.Result{}, fmt.Errorf("publish: read the input: %w", err)
	}
	if t.tokens == nil {
		return unavailable(noCredential), nil
	}
	var want string
	if in.Access != "" {
		if want, err = wanted(in.Access); err != nil {
			return tools.Result{}, err
		}
	}
	if in.accessAlone() {
		slug, refused := t.accessApp(c.State, in)
		if refused != nil {
			return *refused, nil
		}
		if stop, err := t.credential(ctx); stop != nil || err != nil {
			return answered(stop), err
		}
		return t.access(ctx, c.State, slug, want)
	}
	g, refused, err := t.which(ctx, c, in)
	switch {
	case err != nil:
		return failure(cmp.Or(in.App, in.Path, "."), err, nil)
	case refused != nil:
		return *refused, nil
	}
	if stop, err := t.credential(ctx); stop != nil || err != nil {
		return answered(stop), err
	}
	var res tools.Result
	if in.Release {
		res, err = t.release(ctx, c, g, in)
	} else {
		res, err = t.preview(ctx, c, g, in)
	}
	// A publish that failed changes nothing of who can open the app.
	if err != nil || want == "" || res.Outcome != tools.OutcomeOK {
		return res, err
	}
	return t.accessAfter(ctx, res, want)
}

// wanted is the visibility a call's access asks the app host for:
// unlisted for link and private for private, never public.
func wanted(access string) (string, error) {
	switch access {
	case session.PublishAccessLink:
		return session.VisibilityUnlisted, nil
	case session.PublishAccessPrivate:
		return session.VisibilityPrivate, nil
	}
	// The registry checked the input against the schema, so a value
	// outside it is the harness's failure, and is never read as link.
	return "", fmt.Errorf("publish: access %q is neither %s nor %s", access, session.PublishAccessLink, session.PublishAccessPrivate)
}

// answered is the result stop points to, and none for nil.
func answered(stop *tools.Result) tools.Result {
	if stop == nil {
		return tools.Result{}
	}
	return *stop
}

// credential mints the session's token for the app host before a call's
// first request, and answers the call's result when there is none to be
// had: stop is nil when the call goes on. A lost lease is the error that
// stops the turn.
func (t *Tool) credential(ctx context.Context) (stop *tools.Result, err error) {
	if _, err := t.bearer(ctx); err != nil {
		var res tools.Result
		switch {
		case errors.Is(err, runner.ErrNotMinted):
			res = unavailable(noCredential)
		case errors.Is(err, runner.ErrLeaseLost):
			return nil, err
		default:
			res = unavailable("the session's credential for the app host could not be had: " + err.Error())
		}
		return &res, nil
	}
	return nil, nil
}

// pick is the app a call names, or the one a release that names neither
// an app nor a folder takes, before any request (spec 059); "" leaves the
// app to the folder. A release with neither takes the app whose preview
// stands, else the app the thread published to, when there is one; it
// is refused app_required when there are several, and when there are
// none in a session attached apps, where the thread's own app would be
// a guess. A call with access alone takes its app as such a release
// does, and one with access beside a folder or a release as the publish
// it starts with. An app the session was not attached and the thread did
// not create is refused app_not_attached. Each refusal's meta names no
// app, so the thread's state folds none. An app the thread's results name
// by several slugs, as one its owner renamed, is one app, named by its
// handle.
func (t *Tool) pick(st tools.State, in input) (string, *tools.Result) {
	if in.App != "" {
		if t.may(st, in.App) {
			return in.App, nil
		}
		return "", refusal(session.PublishAppNotAttached, prompts.Render(prompts.PublishNotAttached, prompts.Data{"App": in.App, "Apps": strings.Join(t.publishable(st), ", ")}))
	}
	if !in.accessAlone() && (!in.Release || in.Path != "") {
		return "", nil
	}
	// mine are the handles of the apps of m the session may still publish
	// to: each attached app, and each the thread created.
	mine := func(m map[string]*session.PublishMeta) []string {
		var out []string
		for slug, r := range m {
			if _, _, ok := t.attachment(st, slug); ok || !r.Attached {
				out = append(out, t.handle(st, slug))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	slugs := mine(st.Standing)
	if len(slugs) == 0 {
		slugs = mine(st.Apps)
	}
	switch {
	case len(slugs) == 1:
		return slugs[0], nil
	case len(slugs) == 0:
		if slugs = t.publishable(st); len(slugs) == 0 {
			return "", nil
		}
	}
	if in.accessAlone() {
		return "", refusal(session.PublishAppRequired, prompts.Render(prompts.PublishAccessApp, prompts.Data{"Access": in.Access, "Apps": strings.Join(slugs, ", ")}))
	}
	return "", refusal(session.PublishAppRequired, prompts.Render(prompts.PublishAppRequired, prompts.Data{"Apps": strings.Join(slugs, ", ")}))
}

// accessApp is the app a call with access alone changes, before any
// request (spec 043): the app pick chooses, as for a release that names
// no folder. The call is refused app_required when the thread has
// published no app and the session was attached none, since there is
// nothing to open: a call with access alone creates no app. Each
// refusal's meta names no app.
func (t *Tool) accessApp(st tools.State, in input) (string, *tools.Result) {
	slug, refused := t.pick(st, in)
	if refused != nil {
		return "", refused
	}
	if slug == "" {
		return "", refusal(session.PublishAppRequired, prompts.Render(prompts.PublishAccessApp, prompts.Data{"Access": in.Access, "Apps": ""}))
	}
	return slug, nil
}

// access changes who can open the app slug, and nothing else of it, to
// want, the visibility wanted answers for the call's access (spec 043).
// The result names the app with the visibility the host answers, the
// folder the thread last published to it, and no status; the host's
// refusal, and an answer that names another visibility than the one
// asked, is the call's error result, with the host's code and the reason
// its refusal names.
func (t *Tool) access(ctx context.Context, st tools.State, slug, want string) (tools.Result, error) {
	g := target{slug: slug}
	if r, _, ok := t.attachment(st, slug); ok {
		g.repo = &r
	}
	// The folder the thread last published to the app goes on every
	// result, so the thread's state, which folds this one as the app's
	// last, still knows what a release that names no path publishes. The
	// app is found by its id: an attached app's as the session was given
	// it, else the one that result names, when either names one.
	var folder, id string
	if last := st.Apps[slug]; last != nil {
		folder, id = last.Folder, last.AppID
	}
	if g.attached() {
		id = cmp.Or(g.repo.App.ID, id)
	}
	a, err := t.find(ctx, id, slug)
	if err != nil {
		return accessRefused(slug, err, &session.PublishMeta{App: slug, AppID: id, Attached: g.attached(), Folder: folder})
	}
	a, err = t.change(ctx, a, want)
	meta := g.meta(a)
	meta.Folder = folder
	if err != nil {
		return accessRefused(a.Slug, err, meta)
	}
	return text(tools.OutcomeOK, prompts.Render(prompts.PublishAccessChanged, prompts.Data{"App": a.Slug, "URL": a.URL, "Visibility": a.Visibility}), meta), nil
}

// change asks the app host to make the app a, as the call read it, want:
// unlisted or private, never public. An app that is as asked already is
// left as it is, and for unlisted so is a public one, which anyone with
// its address opens already and which keeps what being public gives it
// at its host. It answers the app with who can open it as far as the
// call knows: want once the host made it so, and with an error the
// visibility the app still has, or the other one the host's answer to the
// change named.
func (t *Tool) change(ctx context.Context, a hostApp, want string) (hostApp, error) {
	if a.Visibility == want || (want == session.VisibilityUnlisted && a.Visibility == session.VisibilityPublic) {
		return a, nil
	}
	var changed hostApp
	if err := t.do(ctx, http.MethodPatch, a.path(), map[string]string{"visibility": want}, &changed); err != nil {
		return a, err
	}
	// The host's answer is what the result says, so one that names
	// another visibility than the one asked is a change that failed,
	// never read as the one asked.
	switch changed.Visibility {
	case want:
		a.Visibility = want
		return a, nil
	case "":
		return a, errors.New("the app host answered the change without saying who can open the app now")
	}
	a.Visibility = changed.Visibility
	return a, fmt.Errorf("the app host was asked to make the app %s and answered that it is %s", want, changed.Visibility)
}

// accessAfter changes who can open the app a publish or a release that
// succeeded answered res for, to want (spec 043): the app its meta names,
// found by its id and then its slug. The result keeps the publish's meta,
// the app as the publish answered it, its folder, commit, status and
// release, with who can open the app after the change, and its text says
// what was published and who can open it now. A change that fails leaves
// the publish as it is: the result is an error that says the publish is
// done and why who can open the app was not changed, so the model neither
// publishes again nor tries another way.
func (t *Tool) accessAfter(ctx context.Context, res tools.Result, want string) (tools.Result, error) {
	if res.Meta == nil || res.Meta.Publish == nil || res.Meta.Publish.App == "" || len(res.Content) == 0 {
		// Every publish and release that succeeds names its app and says
		// what it did, so one that does not is the tool's own failure.
		return tools.Result{}, errors.New("publish: a publish answered no app to change who can open")
	}
	meta, done := res.Meta.Publish, res.Content[0].Text
	a, err := t.find(ctx, meta.AppID, meta.App)
	if err == nil {
		a, err = t.change(ctx, a, want)
		meta.Visibility = a.Visibility
	}
	if err != nil {
		if harnessError(err) {
			return tools.Result{}, err
		}
		reason := refusedBy(err, meta)
		return text(tools.OutcomeError, done+"\n"+prompts.Render(prompts.PublishAccessNotChanged, prompts.Data{
			"App": meta.App, "Role": reason == session.PublishRoleInsufficient, "Error": err.Error(), "Reason": reason, "Visibility": meta.Visibility,
		}), meta), nil
	}
	return text(tools.OutcomeOK, done+"\n"+prompts.Render(prompts.PublishAccessChanged, prompts.Data{"App": meta.App, "URL": meta.URL, "Visibility": a.Visibility}), meta), nil
}

// accessRefused is the error result of a call with access that changed
// nothing because of err, or err itself when it stops the turn. The text
// says why in words the model passes on: that only an organization's
// owners and admins change who can open its app, when the host's refusal
// names that reason, and otherwise what the host or the tool said. When
// the host refused in its envelope, the meta carries its code, the reason
// its refusal names, and its sentence.
func accessRefused(slug string, err error, meta *session.PublishMeta) (tools.Result, error) {
	if harnessError(err) {
		return tools.Result{}, err
	}
	reason := refusedBy(err, meta)
	return text(tools.OutcomeError, prompts.Render(prompts.PublishAccessRefused, prompts.Data{
		"App": slug, "Role": reason == session.PublishRoleInsufficient, "Error": err.Error(), "Reason": reason,
	}), meta), nil
}

// refusedBy records on meta the app host's refusal err is, when the host
// refused in its envelope: its code, the reason its refusal names and its
// sentence. It answers that reason, "" when there is none.
func refusedBy(err error, meta *session.PublishMeta) string {
	he, ok := errors.AsType[*hostError](err)
	if !ok || he.Code == "" {
		return ""
	}
	meta.Error = &session.PublishError{Code: he.Code, Reason: he.Reason, Message: he.Message}
	return he.Reason
}

// may reports whether the session may publish to slug: an app it was
// attached, or one the thread created, by any slug the thread's results
// name it by.
func (t *Tool) may(st tools.State, slug string) bool {
	if _, _, ok := t.attachment(st, slug); ok {
		return true
	}
	m := st.Apps[slug]
	return m != nil && !m.Attached
}

// attachment is the repository resource of the attached app slug finds,
// and the directory it is delivered into: the resource whose app has
// slug, or the one whose app the thread's last result for slug names by
// its id, since its owner may have renamed the app after the session was
// given it by its old slug (spec 071). That id is the one the session was
// given the app with, or, for an attachment that names none, the one the
// thread's last result for the given slug names once a result read the
// app. ok is false when slug finds no attached app.
func (t *Tool) attachment(st tools.State, slug string) (session.Resource, string, bool) {
	if r, dir, ok := session.App(t.s, slug); ok {
		return r, dir, true
	}
	m := st.Apps[slug]
	if m == nil || !m.Attached || m.AppID == "" {
		return session.Resource{}, "", false
	}
	for _, r := range session.Repositories(t.s) {
		if r.App == nil {
			continue
		}
		given := st.Apps[r.App.Slug]
		if r.App.ID == m.AppID || (r.App.ID == "" && given != nil && given.Attached && given.AppID == m.AppID) {
			return session.App(t.s, r.App.Slug)
		}
	}
	return session.Resource{}, "", false
}

// handle is the slug a text names the app slug finds by: an attached
// app's slug as the session was given it, which names its checkout, and
// for an app the thread created the slug its host last answered, which
// the thread's last result for it names.
func (t *Tool) handle(st tools.State, slug string) string {
	if r, _, ok := t.attachment(st, slug); ok {
		return r.App.Slug
	}
	if m := st.Apps[slug]; m != nil && m.App != "" {
		return m.App
	}
	return slug
}

// which resolves the app a call publishes to or releases, before any
// request (spec 059): the app pick chooses, else the attached app whose
// checkout holds the folder, else the thread's own. A call pick refuses,
// and one that names an attached app with a folder outside its checkout,
// is refused, each with a result whose meta names no app.
//
// The machine's working directory is read only where a checkout's path
// is, opening a machine that has not opened, so a call refused for its
// app opens none.
func (t *Tool) which(ctx context.Context, c tools.Call, in input) (target, *tools.Result, error) {
	workdir := func() (string, error) {
		if w := c.Machine.Info().Workdir; w != "" {
			return w, nil
		}
		if err := machine.Open(ctx, c.Machine); err != nil {
			return "", err
		}
		return c.Machine.Info().Workdir, nil
	}
	slug, refused := t.pick(c.State, in)
	if refused != nil {
		return target{}, refused, nil
	}
	if slug != "" {
		if _, _, ok := t.attachment(c.State, slug); !ok {
			return target{slug: slug, last: c.State.Apps[slug]}, nil, nil
		}
		w, err := workdir()
		if err != nil {
			return target{}, nil, err
		}
		g, _ := t.attachedApp(c.State, w, slug)
		if in.Path != "" {
			if r := outside(g, w, in.Path); r != nil {
				return target{}, r, nil
			}
		}
		return g, nil, nil
	}
	if !slices.ContainsFunc(session.Repositories(t.s), func(r session.Resource) bool { return r.App != nil }) {
		return target{last: c.State.App}, nil, nil
	}
	w, err := workdir()
	if err != nil {
		return target{}, nil, err
	}
	folder := abs(w, cmp.Or(in.Path, "."))
	for _, r := range session.Repositories(t.s) {
		if r.App == nil {
			continue
		}
		if g, ok := t.attachedApp(c.State, w, r.App.Slug); ok && inside(folder, g.dir) {
			return g, nil, nil
		}
	}
	return target{last: c.State.App}, nil, nil
}

// outside is the refusal of the folder p, under the working directory
// w, when it is outside the checkout of the attached app g, and nil when
// it is inside it.
func outside(g target, w, p string) *tools.Result {
	if inside(abs(w, p), g.dir) {
		return nil
	}
	return refusal(session.PublishNotInCheckout, prompts.Render(prompts.PublishNotInCheckout, prompts.Data{"Path": p, "Dir": g.rel, "App": g.slug}))
}

// attachedApp is the attached app slug finds, with its checkout under
// workdir and its id, and whether slug finds one. The id is the one the
// session was given the app with, which names the app the session was
// started on whatever its slug is now; for an attachment that names none,
// it is the one the thread's last result for the app names.
func (t *Tool) attachedApp(st tools.State, workdir, slug string) (target, bool) {
	r, dir, ok := t.attachment(st, slug)
	if !ok {
		return target{}, false
	}
	g := target{slug: r.App.Slug, id: r.App.ID, repo: &r, dir: path.Join(workdir, dir), rel: dir}
	if last := st.Apps[r.App.Slug]; g.id == "" && last != nil && last.Attached {
		g.id = last.AppID
	}
	return g, true
}

// publishable are the handles of the apps the session may publish to:
// the attached ones and those the thread created, each once, sorted.
func (t *Tool) publishable(st tools.State) []string {
	var out []string
	for _, r := range session.Repositories(t.s) {
		if r.App != nil {
			out = append(out, r.App.Slug)
		}
	}
	for slug, m := range st.Apps {
		if !m.Attached {
			out = append(out, cmp.Or(m.App, slug))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// refusal is a call's error result refused with code before any
// request: its meta names no app, so the thread's state folds none.
func refusal(code, s string) *tools.Result {
	r := text(tools.OutcomeError, s, &session.PublishMeta{Error: &session.PublishError{Code: code}})
	return &r
}

// abs is p resolved against workdir and cleaned.
func abs(workdir, p string) string {
	if !path.IsAbs(p) {
		p = path.Join(workdir, p)
	}
	return path.Clean(p)
}

// inside reports whether the folder p is dir or a folder under it.
func inside(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// harnessError reports the errors that stop the turn instead of being
// the call's result.
func harnessError(err error) bool {
	return errors.Is(err, runner.ErrLeaseLost) || errors.Is(err, machine.ErrReleased)
}

func unavailable(reason string) tools.Result {
	return text(tools.OutcomeError, prompts.Render(prompts.PublishUnavailable, prompts.Data{"Reason": reason}), nil)
}

func text(outcome, s string, meta *session.PublishMeta) tools.Result {
	res := tools.Result{Outcome: outcome, Content: []lux.Block{{Type: ir.BlockText, Text: s}}}
	if meta != nil {
		res.Meta = &tools.Meta{Publish: meta}
	}
	return res
}

// failure is the call's error result for err while publishing shown, or
// err itself when it stops the turn.
func failure(shown string, err error, meta *session.PublishMeta) (tools.Result, error) {
	if harnessError(err) {
		return tools.Result{}, err
	}
	return text(tools.OutcomeError, prompts.Render(prompts.PublishError, prompts.Data{"Path": shown, "Error": err.Error()}), meta), nil
}

// built is what publishing a folder left: the app, the result's meta,
// the folder as the text names it, and the preview deploy of the pushed
// commit, found once the host lists it and done once it is ready, failed
// or canceled.
type built struct {
	app         hostApp
	meta        *session.PublishMeta
	shown       string
	deploy      hostDeploy
	found, done bool
}

// folder is the folder of the machine a call publishes to g, as the
// text names it and as an absolute path: the folder p names; with none,
// an attached app's checkout, or the folder the thread last published to
// its own app, recorded in that result's meta, else the working
// directory.
func folder(w string, g target, p string) (shown, dir string) {
	switch {
	case p == "" && g.attached():
		return g.rel, g.dir
	case p == "" && g.last != nil && g.last.Folder != "":
		p = g.last.Folder
	}
	shown = cmp.Or(p, ".")
	return shown, abs(w, shown)
}

// relative is dir as a result records it: under the working directory
// w, relative to it, else absolute.
func relative(w, dir string) string {
	switch {
	case dir == w:
		return "."
	case strings.HasPrefix(dir, w+"/"):
		return dir[len(w)+1:]
	}
	return dir
}

// build publishes the folder in names of the machine to g and waits for
// its preview: the thread's own app's folder through the session's git
// directory (spec 043), or an attached app's checkout, committed and
// pushed on the session's branch (spec 059). The name and the address in
// gives the thread's own app are read only when the call creates it (spec
// 067). A failure before the wait ends is the call's result, returned as
// stop.
func (t *Tool) build(ctx context.Context, c tools.Call, g target, in input) (b built, stop *tools.Result, err error) {
	w := c.Machine.Info().Workdir
	shown, dir := folder(w, g, in.Path)
	b.shown = shown
	fail := func(err error, meta *session.PublishMeta) (built, *tools.Result, error) {
		res, err := failure(shown, err, meta)
		if err != nil {
			return b, nil, err
		}
		return b, &res, nil
	}
	if fi, err := c.Machine.Stat(ctx, dir); err != nil || !fi.IsDir {
		if harnessError(err) {
			return b, nil, err
		}
		res := text(tools.OutcomeError, prompts.Render(prompts.PublishNotFolder, prompts.Data{"Path": shown}), nil)
		return b, &res, nil
	}
	var push func(empty bool) (pushed, error)
	if g.attached() {
		if b.app, err = t.find(ctx, g.id, g.slug); err != nil {
			return fail(err, &session.PublishMeta{App: g.slug, AppID: g.id, Attached: true, Folder: g.rel})
		}
		b.meta = g.meta(b.app)
		b.meta.Folder = g.rel
		if err := errors.Join(t.onGitHost(b.app.Repository.PushURL), t.onGitHost(g.repo.URL)); err != nil {
			return fail(err, b.meta)
		}
		push = func(empty bool) (pushed, error) { return t.pushCheckout(ctx, c.Machine, g, empty) }
	} else {
		if b.app, err = t.ensureApp(ctx, g.last, in); err != nil {
			return fail(err, nil)
		}
		b.meta = g.meta(b.app)
		b.meta.Folder = relative(w, dir)
		if err := t.onGitHost(b.app.Repository.PushURL); err != nil {
			return fail(err, b.meta)
		}
		push = func(empty bool) (pushed, error) { return t.push(ctx, c.Machine, b.app, dir, empty) }
	}
	pushed, err := push(false)
	if err != nil {
		return fail(err, b.meta)
	}
	b.deploy, b.found, b.done, err = t.waitDeploy(ctx, b.app, pushed.commit)
	if err == nil && !pushed.changed && b.done && (b.deploy.Status == session.PublishFailed || b.deploy.Status == session.PublishCanceled) {
		// Nothing changed since a build that failed or was replaced: an
		// empty commit builds the same files again.
		if pushed, err = push(true); err != nil {
			return fail(err, b.meta)
		}
		b.deploy, b.found, b.done, err = t.waitDeploy(ctx, b.app, pushed.commit)
	}
	b.meta.Commit = pushed.commit
	if err != nil {
		return fail(err, b.meta)
	}
	if b.found {
		b.meta.Deploy, b.meta.Preview = b.deploy.ID, b.deploy.PreviewURL
	}
	return b, nil, nil
}

// failedBuild records on b's meta the build that failed or was canceled,
// and answers the text's data: the folder, the host's code and sentence,
// and the end of a failed build's log.
func (t *Tool) failedBuild(ctx context.Context, b built) prompts.Data {
	b.meta.Status = b.deploy.Status
	e := cmp.Or(b.deploy.Error, &session.PublishError{Code: b.deploy.Status})
	b.meta.Error = e
	log := ""
	if b.deploy.Status == session.PublishFailed {
		log = t.logTail(ctx, b.app, b.deploy.ID)
	}
	return prompts.Data{"Path": b.shown, "Code": e.Code, "Message": e.Message, "Log": log}
}

// preview publishes the folder in names of the machine to g and answers
// how its preview stands.
func (t *Tool) preview(ctx context.Context, c tools.Call, g target, in input) (tools.Result, error) {
	b, stop, err := t.build(ctx, c, g, in)
	switch {
	case err != nil:
		return tools.Result{}, err
	case stop != nil:
		return *stop, nil
	}
	switch {
	case !b.done:
		b.meta.Status = session.PublishBuilding
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishBuilding, prompts.Data{"Path": b.shown, "Wait": t.o.Wait.String(), "Preview": b.meta.Preview}), b.meta), nil
	case b.deploy.Status == session.PublishReady:
		b.meta.Status = session.PublishReady
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishReady, prompts.Data{"Path": b.shown, "Preview": b.meta.Preview, "URL": b.app.URL, "Visibility": in.visibility(b.app)}), b.meta), nil
	}
	return text(tools.OutcomeError, prompts.Render(prompts.PublishFailed, t.failedBuild(ctx, b)), b.meta), nil
}

// release puts the folder in names of the machine live at g's address in
// one call (spec 059): it publishes the folder as preview does, waits for
// the build, and releases the commit it built. A build that failed or was
// canceled, and one the host has not started by the end of the wait,
// release nothing, and the result says so; a build still running when
// the wait ends is tagged, and the host releases it once it is ready.
//
// A release of the thread's own app that names no folder, while the
// thread's last result for the app records none, was published by a
// release before results recorded their folder: it releases the app's
// standing preview as it is, as spec 043 did.
func (t *Tool) release(ctx context.Context, c tools.Call, g target, in input) (tools.Result, error) {
	if !g.attached() && in.Path == "" && g.last != nil && g.last.Folder == "" {
		ready := c.State.Standing[cmp.Or(g.slug, g.last.App)]
		if ready == nil {
			return text(tools.OutcomeError, prompts.Text(prompts.PublishNoPreview), nil), nil
		}
		return t.releaseCommit(ctx, c, g, in, ready)
	}
	b, stop, err := t.build(ctx, c, g, in)
	switch {
	case err != nil:
		return tools.Result{}, err
	case stop != nil:
		return *stop, nil
	case !b.found:
		b.meta.Status = session.PublishBuilding
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishReleaseNotStarted, prompts.Data{"Path": b.shown, "Wait": t.o.Wait.String()}), b.meta), nil
	case b.done && b.deploy.Status != session.PublishReady:
		return text(tools.OutcomeError, prompts.Render(prompts.PublishReleaseBuildFailed, t.failedBuild(ctx, b)), b.meta), nil
	}
	return t.releaseCommit(ctx, c, g, in, b.meta)
}

// releaseCommit puts ready, a preview's commit, at the app's address
// with the next version tag, and waits for the release: the host
// releases a preview still building once it is ready. Before it tags,
// it requires the commit the app serves to be an ancestor of the one it
// releases, and refuses behind_live otherwise (spec 059).
func (t *Tool) releaseCommit(ctx context.Context, c tools.Call, g target, in input, ready *session.PublishMeta) (tools.Result, error) {
	a, err := t.find(ctx, ready.AppID, ready.App)
	if err != nil {
		if isNotFound(err) {
			err = fmt.Errorf("the app %s no longer exists at the app host; publish the folder again", ready.App)
		}
		var named *session.PublishMeta
		if g.attached() {
			named = &session.PublishMeta{App: g.slug, AppID: ready.AppID, Attached: true, Folder: ready.Folder}
		}
		return failure(ready.App, err, named)
	}
	meta := g.meta(a)
	meta.Commit, meta.Preview, meta.Folder = ready.Commit, ready.Preview, ready.Folder
	if err := t.onGitHost(a.Repository.PushURL); err != nil {
		return failure(a.Slug, err, meta)
	}
	repoURL := a.Repository.PushURL
	if g.attached() {
		if err := t.onGitHost(g.repo.URL); err != nil {
			return failure(a.Slug, err, meta)
		}
		repoURL = g.repo.URL
	}
	var list struct {
		Releases []hostRelease `json:"releases"`
	}
	if err := t.do(ctx, http.MethodGet, a.path()+"/releases", nil, &list); err != nil {
		return failure(a.Slug, err, meta)
	}
	tag := ""
	for _, r := range list.Releases {
		if r.CommitSHA == ready.Commit && (r.Status == session.PublishReleased || r.Status == session.PublishPending) {
			tag = r.Tag
			break
		}
	}
	if tag == "" {
		if live := a.live(); live != "" && live != ready.Commit {
			holds, err := t.holds(ctx, c.Machine, g, a.Slug, repoURL, live, ready.Commit)
			if err != nil {
				return failure(a.Slug, err, meta)
			}
			if !holds {
				meta.Status, meta.Error = session.PublishRefused, &session.PublishError{Code: session.PublishBehindLive}
				return text(tools.OutcomeError, prompts.Render(prompts.PublishBehindLive, prompts.Data{
					"App": a.Slug, "Live": live[:min(len(live), 7)], "Attached": g.attached(), "Dir": g.rel, "URL": repoURL,
				}), meta), nil
			}
		}
		tag = nextTag(list.Releases)
		if err := t.pushTag(ctx, c.Machine, g, a.Slug, repoURL, ready.Commit, tag); err != nil {
			return failure(a.Slug, err, meta)
		}
	}
	meta.Release = tag
	r, done, err := t.waitRelease(ctx, a, tag)
	if err != nil {
		return failure(a.Slug, err, meta)
	}
	if r.Deploy != nil {
		meta.Deploy = r.Deploy.ID
	}
	switch {
	case !done:
		meta.Status = session.PublishPending
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishPending, prompts.Data{"Tag": tag, "Wait": t.o.Wait.String()}), meta), nil
	case r.Release.Status == "superseded" && deref(r.Release.Reason) == "overtaken":
		// The host released it after a newer one, so it never served.
		meta.Status = session.PublishReleased
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishOvertaken, prompts.Data{"Tag": tag, "URL": a.URL}), meta), nil
	case r.Release.Status == session.PublishReleased || r.Release.Status == "superseded":
		meta.Status = session.PublishReleased
		return text(tools.OutcomeOK, prompts.Render(prompts.PublishReleased, prompts.Data{"Tag": tag, "URL": a.URL, "Visibility": in.visibility(a)}), meta), nil
	case r.Release.Status == session.PublishRefused:
		meta.Status = session.PublishRefused
		reason := cmp.Or(deref(r.Release.Reason), "no reason given")
		meta.Error = &session.PublishError{Code: reason}
		return text(tools.OutcomeError, prompts.Render(prompts.PublishRefused, prompts.Data{"Tag": tag, "Reason": reason}), meta), nil
	}
	meta.Status = session.PublishFailed
	e := &session.PublishError{Code: session.PublishFailed}
	if r.Deploy != nil && r.Deploy.Error != nil {
		e = r.Deploy.Error
	}
	meta.Error = e
	return text(tools.OutcomeError, prompts.Render(prompts.PublishReleaseFailed, prompts.Data{"Tag": tag, "Code": e.Code, "Message": e.Message}), meta), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// reasonToken is the form of the reason an app host's refusal names in
// its details: a lower-case word of letters, digits and underscores.
var reasonToken = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// versionTag is a release tag this tool counts: v and a number.
var versionTag = regexp.MustCompile(`^v([0-9]{1,9})$`)

// nextTag is one past the highest v<n> among the releases, v1 for none.
func nextTag(releases []hostRelease) string {
	n := 0
	for _, r := range releases {
		if m := versionTag.FindStringSubmatch(r.Tag); m != nil {
			if v, err := strconv.Atoi(m[1]); err == nil && v > n {
				n = v
			}
		}
	}
	return "v" + strconv.Itoa(n+1)
}

// The app host's objects, as much of them as the tool reads.
type (
	hostApp struct {
		// ID is the app's id, which a rename leaves as it is, "" where the
		// host names none; Slug is the app's slug as it is now.
		ID   string `json:"id"`
		Slug string `json:"slug"`
		Name string `json:"name"`
		URL  string `json:"url"`
		// Visibility is who may open the app, as the host names it.
		Visibility string `json:"visibility"`
		Repository struct {
			PushURL string `json:"push_url"`
		} `json:"repository"`
		// CurrentDeploy is the deploy at the app's address and
		// LatestPreview its newest ready preview, each nil when it has
		// none or the host does not name it (spec 058).
		CurrentDeploy *hostServed `json:"current_deploy"`
		LatestPreview *hostServed `json:"latest_preview"`
		// by is what found the app in its route, its id or its slug, ""
		// for an app the call created, which its slug finds.
		by string
	}
	// hostServed is a deploy as the app resource names it, with the
	// commit it serves.
	hostServed struct {
		ID        string `json:"id"`
		CommitSHA string `json:"commit_sha"`
	}
	hostDeploy struct {
		ID         string                `json:"id"`
		Status     string                `json:"status"`
		Preview    bool                  `json:"preview"`
		CommitSHA  string                `json:"commit_sha"`
		PreviewURL string                `json:"preview_url"`
		Error      *session.PublishError `json:"error"`
	}
	hostRelease struct {
		Tag       string  `json:"tag"`
		CommitSHA string  `json:"commit_sha"`
		Status    string  `json:"status"`
		Reason    *string `json:"reason"`
	}
	hostReleaseDetail struct {
		Release hostRelease `json:"release"`
		Deploy  *hostDeploy `json:"deploy"`
	}
)

// hostError is a refusal of the app host in its envelope. Reason is the
// token its details name for why, "" when they name none.
type hostError struct {
	Status  int
	Code    string
	Reason  string
	Message string
}

func (e *hostError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("the app host answered %d", e.Status)
	}
	if e.Message == "" {
		return fmt.Sprintf("the app host refused with %s", e.Code)
	}
	return fmt.Sprintf("the app host refused with %s: %s", e.Code, strings.TrimSuffix(e.Message, "."))
}

// errUnreached marks a request the app host did not answer in full.
var errUnreached = errors.New("the app host could not be reached")

// unanswered reports a request the app host could not serve, which the
// same request may find served a moment later: it was not reached, or it
// answered with a fault of its own.
func unanswered(err error) bool {
	he, ok := errors.AsType[*hostError](err)
	return ok && he.Status >= http.StatusInternalServerError || errors.Is(err, errUnreached)
}

func isNotFound(err error) bool {
	he, ok := errors.AsType[*hostError](err)
	return ok && he.Status == http.StatusNotFound
}

// bearer is the session's token for the app host.
func (t *Tool) bearer(ctx context.Context) (string, error) {
	c, err := t.tokens.Token(ctx, t.o.Audience, runner.WorkloadSession)
	return c.Value, err
}

// do sends one request to the app host as the session and decodes the
// answer into out, or answers the host's refusal.
func (t *Tool) do(ctx context.Context, method, p string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body, jsontext.AllowInvalidUTF8(true))
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.o.URL+p, rd)
	if err != nil {
		return err
	}
	token, err := t.bearer(ctx)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.o.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreached, err)
	}
	b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if cerr := resp.Body.Close(); rerr == nil {
		rerr = cerr
	}
	if rerr != nil {
		return fmt.Errorf("%w: read its answer: %w", errUnreached, rerr)
	}
	if resp.StatusCode >= 300 {
		he := &hostError{Status: resp.StatusCode}
		var env struct {
			Error struct {
				Code    string         `json:"code"`
				Message string         `json:"message"`
				Details jsontext.Value `json:"details"`
			} `json:"error"`
		}
		if json.Unmarshal(b, &env) == nil {
			he.Code, he.Message = env.Error.Code, env.Error.Message
			// A reason is a token; details of another shape, and a reason
			// that is anything else, are left out, since the reason goes
			// into a result's meta and the model's text.
			var details struct {
				Reason string `json:"reason"`
			}
			if json.Unmarshal(env.Error.Details, &details) == nil && reasonToken.MatchString(details.Reason) {
				he.Reason = details.Reason
			}
		}
		return he
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("the app host's answer is not what the tool reads: %w", err)
	}
	return nil
}

// Served is the runner's reader of the commits an app is served at
// (spec 058): the app host's answer for the app, read with the drive's
// token for the app host, its current deploy's commit as Live and its
// newest ready preview's as Preview, each "" when the host names none.
// The app is found as the tool finds an attached app (spec 071): by the id
// the session was given it with, when it names one, so an app renamed
// before the session starts is read, and by its slug otherwise or once
// the read by id answers 404.
func Served(o Options) func(ctx context.Context, tokens *runner.TokenSource, app session.ResourceApp) (runner.AppCommits, error) {
	return func(ctx context.Context, tokens *runner.TokenSource, app session.ResourceApp) (runner.AppCommits, error) {
		if tokens == nil {
			return runner.AppCommits{}, errors.New("this server mints no credential for its app host")
		}
		a, err := New(o, session.Session{}, tokens).find(ctx, app.ID, app.Slug)
		if err != nil {
			return runner.AppCommits{}, err
		}
		var c runner.AppCommits
		if d := a.CurrentDeploy; d != nil {
			c.Live = d.CommitSHA
		}
		if d := a.LatestPreview; d != nil {
			c.Preview = d.CommitSHA
		}
		return c, nil
	}
}

// live is the commit the app's address serves, "" when nothing is live
// or the host names no commit.
func (a hostApp) live() string {
	if a.CurrentDeploy == nil {
		return ""
	}
	return a.CurrentDeploy.CommitSHA
}

// app reads one app by the value in its route, its slug or, at a host
// that reads one there, its id.
func (t *Tool) app(ctx context.Context, slugOrID string) (hostApp, error) {
	var a hostApp
	err := t.do(ctx, http.MethodGet, "/apps/"+url.PathEscape(slugOrID), nil, &a)
	return a, err
}

// path is the app's route at the host, named by what found it, so every
// later request of the call reaches the same app whatever its slug
// becomes meanwhile.
func (a hostApp) path() string {
	return "/apps/" + url.PathEscape(cmp.Or(a.by, a.Slug))
}

// find reads the app a result or an attachment names (spec 071): by its
// id when one is known, which finds it whatever its owner renamed it to,
// and by its slug when none is or when the read by id answers 404. A
// host answers 404 for an app that is gone and, before it reads an id in
// a slug's place, for every id, so the slug is read once then, and an app
// the read by its slug misses too is gone. Any other failure of the read
// by id is the error.
func (t *Tool) find(ctx context.Context, id, slug string) (hostApp, error) {
	if id != "" {
		a, err := t.app(ctx, id)
		if err == nil {
			a.by = id
			return a, nil
		}
		if !isNotFound(err) || slug == "" {
			return hostApp{}, err
		}
	}
	a, err := t.app(ctx, slug)
	if err != nil {
		return hostApp{}, err
	}
	a.by = slug
	return a, nil
}

// ensureApp is the session's app: the one the thread last published to,
// found by its id and then its slug, or a new one when there is none or
// the host knows it by neither. A new app takes the name in gives it,
// and the session's title when in gives none, and is asked for at the
// address in gives (spec 067). An app that exists keeps its name and its
// address: changing them is its person's, at the host.
func (t *Tool) ensureApp(ctx context.Context, last *session.PublishMeta, in input) (hostApp, error) {
	if last != nil {
		a, err := t.find(ctx, last.AppID, last.App)
		if err == nil || !isNotFound(err) {
			return a, err
		}
	}
	// The create names no visibility: who may open a new app is the
	// host's default, which the person changes there. The call's own name
	// comes before the session's title, which says what the conversation
	// was about and not what the site is.
	body := map[string]string{}
	if name := cmp.Or(appName(in.Name), strings.TrimSpace(t.s.Title)); name != "" {
		body["name"] = name
	}
	slug := appAddress(in.Address)
	if slug != "" {
		body["slug"] = slug
	}
	var a hostApp
	err := t.do(ctx, http.MethodPost, "/apps", body, &a)
	if he, ok := errors.AsType[*hostError](err); ok && slug != "" && slices.Contains(addressRefused, he.Code) {
		// The host cannot give the app the address asked for. The create is
		// sent once more with no address, so the host makes one: an address
		// another app has never fails a publish, and the result names the
		// address the app got.
		delete(body, "slug")
		err = t.do(ctx, http.MethodPost, "/apps", body, &a)
	}
	if err != nil {
		return hostApp{}, err
	}
	if a.Slug == "" || a.Repository.PushURL == "" {
		return hostApp{}, errors.New("the app host created an app without a slug or a push URL")
	}
	return a, nil
}

// appName is the name a call gives the app it creates: s on one line,
// its runs of whitespace each one space and none around it, cut to
// MaxName characters and never inside one. It is "" for a call that gives
// no name.
func appName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= MaxName {
		return s
	}
	return strings.TrimRight(string([]rune(s)[:MaxName]), " ")
}

// appAddress is the address a call asks for the app it creates, as the
// create names it: s when it is at most MaxAddress characters in
// addressForm, and "" otherwise. An address that does not fit is dropped,
// neither refused nor repaired: the host then makes the app's address, as
// for a call that asks for none.
func appAddress(s string) string {
	if len(s) > MaxAddress || !addressForm.MatchString(s) {
		return ""
	}
	return s
}

// onGitHost refuses a push URL on another host than the git host's,
// since the sandbox's git sends the session's credential there alone.
func (t *Tool) onGitHost(pushURL string) error {
	want, err := url.Parse(t.o.GitURL)
	if err != nil {
		return fmt.Errorf("the git host %q: %w", t.o.GitURL, err)
	}
	got, err := url.Parse(pushURL)
	if err != nil || got.Scheme != want.Scheme || !strings.EqualFold(got.Host, want.Host) {
		return fmt.Errorf("the app's repository %q is not on the git host %s", pushURL, want.Host)
	}
	return nil
}

// gitDir is the session's git directory for the app, in the sandbox's
// own home, outside the workspace.
func gitDir(slug string) string { return `"$HOME/.topos/publish/"` + machine.ShellQuote(slug+".git") }

// pushed is what a push left: the commit at the session's branch, and
// whether the call made it.
type pushed struct {
	commit  string
	changed bool
}

// push commits the folder dir as the session's work on the app's
// repository and pushes it to the session's branch. The git directory
// builds on the branch as the git host holds it, so a lost directory or
// a push from another drive never forks it. empty commits even when
// nothing changed.
func (t *Tool) push(ctx context.Context, m machine.Machine, a hostApp, dir string, empty bool) (pushed, error) {
	agent := t.s.Agent.ID + "@" + strconv.Itoa(t.s.Agent.Version)
	msg := "Publish " + path.Base(dir) + "\n\n" + runner.TrailerSession + ": " + t.s.ID + "\n" + runner.TrailerAgent + ": " + agent + "\n"
	force := "0"
	if empty {
		force = "1"
	}
	var b strings.Builder
	w := func(line string) { b.WriteString(line + "\n") }
	w("set -e")
	w("url=" + machine.ShellQuote(a.Repository.PushURL))
	w("branch=" + machine.ShellQuote(session.Branch(t.s)))
	w("export GIT_DIR=" + gitDir(a.Slug) + " GIT_WORK_TREE=" + machine.ShellQuote(dir))
	w(`if [ ! -f "$GIT_DIR/HEAD" ]; then`)
	w(`  mkdir -p "$GIT_DIR"`)
	w(`  git init --quiet`)
	w(`  mkdir -p "$GIT_DIR/info"`)
	w(`  printf 'node_modules/\nlost+found/\n' >"$GIT_DIR/info/exclude"`)
	w(`fi`)
	// The branch as the git host holds it is the base: a directory that
	// lost its history, or one behind the host, starts from it.
	w(`if git fetch --quiet "$url" "+refs/heads/$branch:refs/remotes/published" 2>/dev/null; then`)
	w(`  if ! git rev-parse --verify --quiet HEAD >/dev/null || ! git merge-base --is-ancestor refs/remotes/published HEAD; then`)
	w(`    git reset --quiet --soft refs/remotes/published`)
	w(`  fi`)
	w(`fi`)
	w(`git add --all`)
	w(`changed=1`)
	w(`if git rev-parse --verify --quiet HEAD >/dev/null && git diff --cached --quiet HEAD; then changed=0; fi`)
	w(`if [ "$changed" = 1 ] || [ ` + force + ` = 1 ]; then`)
	w(`  git -c user.name=` + machine.ShellQuote(t.s.AgentName()) + ` -c user.email=` + machine.ShellQuote(t.s.AgentName()+"@agents.topos.invalid") + ` commit --quiet --allow-empty -m ` + machine.ShellQuote(msg))
	w(`  changed=1`)
	w(`fi`)
	w(`git push --quiet "$url" "HEAD:refs/heads/$branch"`)
	w(`printf '%s %s\n' "$changed" "$(git rev-parse HEAD)"`)
	out, err := run(ctx, m, b.String())
	if err != nil {
		return pushed{}, fmt.Errorf("the push of the folder failed: %w", err)
	}
	fields := strings.Fields(lastLine(out))
	if len(fields) != 2 || len(fields[1]) < 7 {
		return pushed{}, fmt.Errorf("the push of the folder answered %q", strings.TrimSpace(out))
	}
	return pushed{commit: fields[1], changed: fields[0] == "1"}, nil
}

// pushCheckout commits the checkout of the attached app g on the
// session's branch and pushes the branch to the repository the session
// was attached, never to a remote the checkout names, which a command in
// the machine may have changed (spec 059). node_modules/ and lost+found/
// are excluded beside the repository's own .gitignore. empty commits
// even when nothing changed.
func (t *Tool) pushCheckout(ctx context.Context, m machine.Machine, g target, empty bool) (pushed, error) {
	agent := t.s.Agent.ID + "@" + strconv.Itoa(t.s.Agent.Version)
	msg := "Publish " + g.slug + "\n\n" + runner.TrailerSession + ": " + t.s.ID + "\n" + runner.TrailerAgent + ": " + agent + "\n"
	force := "0"
	if empty {
		force = "1"
	}
	var b strings.Builder
	w := func(line string) { b.WriteString(line + "\n") }
	w("set -e")
	w("cd " + machine.ShellQuote(g.dir))
	w("url=" + machine.ShellQuote(g.repo.URL))
	w("branch=" + machine.ShellQuote(session.Branch(t.s)))
	w(`exclude=$(git rev-parse --git-path info/exclude)`)
	w(`mkdir -p "$(dirname "$exclude")"`)
	w(`for p in node_modules/ lost+found/; do grep -qxF "$p" "$exclude" 2>/dev/null || printf '%s\n' "$p" >>"$exclude"; done`)
	w(`git add --all`)
	w(`changed=1`)
	w(`if git rev-parse --verify --quiet HEAD >/dev/null && git diff --cached --quiet HEAD; then changed=0; fi`)
	w(`if [ "$changed" = 1 ] || [ ` + force + ` = 1 ]; then`)
	w(`  git -c user.name=` + machine.ShellQuote(t.s.AgentName()) + ` -c user.email=` + machine.ShellQuote(t.s.AgentName()+"@agents.topos.invalid") + ` commit --quiet --allow-empty -m ` + machine.ShellQuote(msg))
	w(`  changed=1`)
	w(`fi`)
	w(`git push --quiet "$url" "HEAD:refs/heads/$branch"`)
	w(`printf '%s %s\n' "$changed" "$(git rev-parse HEAD)"`)
	out, err := run(ctx, m, b.String())
	if err != nil {
		return pushed{}, fmt.Errorf("the push of %s failed: %w", g.rel, err)
	}
	fields := strings.Fields(lastLine(out))
	if len(fields) != 2 || len(fields[1]) < 7 {
		return pushed{}, fmt.Errorf("the push of %s answered %q", g.rel, strings.TrimSpace(out))
	}
	return pushed{commit: fields[1], changed: fields[0] == "1"}, nil
}

// gitPlace is the lines that put a script's git in g's repository: an
// attached app's checkout, or the session's git directory of its own
// app slug, made bare when it is not there.
func gitPlace(g target, slug string) []string {
	if g.attached() {
		return []string{"cd " + machine.ShellQuote(g.dir)}
	}
	return []string{"export GIT_DIR=" + gitDir(slug), `if [ ! -f "$GIT_DIR/HEAD" ]; then mkdir -p "$GIT_DIR" && git init --quiet --bare; fi`}
}

// pushTag pushes tag on commit to the app's repository at url, from g's
// repository, which fetches the session's branch first when it no longer
// holds the commit.
func (t *Tool) pushTag(ctx context.Context, m machine.Machine, g target, slug, url, commit, tag string) error {
	var b strings.Builder
	w := func(line string) { b.WriteString(line + "\n") }
	w("set -e")
	for _, l := range gitPlace(g, slug) {
		w(l)
	}
	w("url=" + machine.ShellQuote(url))
	w("branch=" + machine.ShellQuote(session.Branch(t.s)))
	w("commit=" + machine.ShellQuote(commit))
	w(`if ! git cat-file -e "$commit^{commit}" 2>/dev/null; then git fetch --quiet "$url" "+refs/heads/$branch:refs/remotes/published"; fi`)
	w(`git push --quiet "$url" "$commit:refs/tags/"` + machine.ShellQuote(tag))
	if _, err := run(ctx, m, b.String()); err != nil {
		return fmt.Errorf("the push of the tag %s failed: %w", tag, err)
	}
	return nil
}

// ancestryMark begins the line the ancestry script answers with.
const ancestryMark = "ancestry "

// holds reports whether commit holds live, the commit the app serves:
// in g's repository it fetches the commit when it is gone, the
// repository's tags and the live commit when no tag brought it, and asks
// git whether live is an ancestor of commit (spec 059). A fetch that
// fails, or an answer of git other than yes or no, is an error with
// git's output.
func (t *Tool) holds(ctx context.Context, m machine.Machine, g target, slug, url, live, commit string) (bool, error) {
	var b strings.Builder
	w := func(line string) { b.WriteString(line + "\n") }
	w("set -e")
	for _, l := range gitPlace(g, slug) {
		w(l)
	}
	w("url=" + machine.ShellQuote(url))
	w("branch=" + machine.ShellQuote(session.Branch(t.s)))
	w("live=" + machine.ShellQuote(live))
	w("commit=" + machine.ShellQuote(commit))
	w(`git cat-file -e "$commit^{commit}" 2>/dev/null || git fetch --quiet "$url" "+refs/heads/$branch:refs/remotes/published"`)
	// The tags by refspec, so a repository whose HEAD names no branch, as
	// an app's that only sessions pushed to, still answers.
	w(`git fetch --quiet "$url" "+refs/tags/*:refs/tags/*"`)
	w(`git cat-file -e "$live^{commit}" 2>/dev/null || git fetch --quiet "$url" "$live"`)
	w("set +e")
	w(`git merge-base --is-ancestor "$live" "$commit"`)
	w(`printf '` + ancestryMark + `%s\n' "$?"`)
	out, err := run(ctx, m, b.String())
	if err != nil {
		return false, fmt.Errorf("the check of the live release %s failed: %w", live, err)
	}
	switch strings.TrimSpace(lastLine(out)) {
	case ancestryMark + "0":
		return true, nil
	case ancestryMark + "1":
		return false, nil
	}
	return false, fmt.Errorf("the check of the live release %s answered: %s", live, strings.TrimSpace(tail(out, 20)))
}

// run runs a script in the machine and answers its output, or why it
// failed with the output's end.
func run(ctx context.Context, m machine.Machine, script string) (string, error) {
	res, err := m.Exec(ctx, machine.ExecRequest{Command: script, Timeout: gitTimeout})
	switch {
	case err != nil:
		return "", err
	case res.TimedOut:
		return "", fmt.Errorf("it passed its timeout of %s", gitTimeout)
	case res.ExitCode != 0:
		return "", fmt.Errorf("exit %d: %s", res.ExitCode, strings.TrimSpace(tail(string(res.Output), 20)))
	}
	return string(res.Output), nil
}

// waitDeploy reads the deploys of the app a until the preview deploy of
// commit is done or the wait passes. found reports a deploy of the
// commit, and done that it is ready, failed or canceled.
func (t *Tool) waitDeploy(ctx context.Context, a hostApp, commit string) (d hostDeploy, found, done bool, err error) {
	done, err = t.poll(ctx, func() (bool, error) {
		var list struct {
			Deploys []hostDeploy `json:"deploys"`
		}
		if err := t.do(ctx, http.MethodGet, a.path()+"/deploys", nil, &list); err != nil {
			return false, err
		}
		for _, x := range list.Deploys {
			if x.Preview && x.CommitSHA == commit {
				d, found = x, true
				break
			}
		}
		switch {
		case !found:
			return false, nil
		case d.Status == session.PublishReady || d.Status == "live":
			d.Status = session.PublishReady
			return true, nil
		}
		return d.Status == session.PublishFailed || d.Status == session.PublishCanceled, nil
	})
	return d, found, done, err
}

// waitRelease reads the release of tag of the app a until it is
// released, refused or failed, or the wait passes. A tag the host has not
// seen yet is not found, and read again.
func (t *Tool) waitRelease(ctx context.Context, a hostApp, tag string) (r hostReleaseDetail, done bool, err error) {
	done, err = t.poll(ctx, func() (bool, error) {
		if err := t.do(ctx, http.MethodGet, a.path()+"/releases/"+url.PathEscape(tag), nil, &r); err != nil {
			if isNotFound(err) {
				return false, nil
			}
			return false, err
		}
		return r.Release.Status != "" && r.Release.Status != session.PublishPending, nil
	})
	return r, done, err
}

// poll calls read every PollEvery until it is done, it fails or the wait
// passes, and reports whether it was done. The host works on while it
// restarts or while something before it does not reach it, so a read it did
// not answer is made again: only maxUnanswered of them in a row, or a wait
// with no answer at all, are the read's error.
func (t *Tool) poll(ctx context.Context, read func() (done bool, err error)) (bool, error) {
	deadline := time.Now().Add(t.o.Wait)
	answered, failed := false, 0
	for {
		done, err := read()
		switch {
		case err == nil && done:
			return true, nil
		case err == nil:
			answered, failed = true, 0
		case !unanswered(err):
			return false, err
		default:
			if failed++; failed == maxUnanswered {
				return false, err
			}
		}
		if !sleep(ctx, deadline, t.o.PollEvery) {
			if cerr := ctx.Err(); cerr != nil || answered {
				return false, cerr
			}
			return false, err
		}
	}
}

// sleep waits every, and reports false once the deadline has passed
// or ctx ended; an error of ctx is the caller's to read.
func sleep(ctx context.Context, deadline time.Time, every time.Duration) bool {
	if !time.Now().Add(every).Before(deadline) {
		return false
	}
	timer := time.NewTimer(every)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// logTail is the last LogTail lines of the build log of the deploy id of
// the app a, or a line saying why it could not be read.
func (t *Tool) logTail(ctx context.Context, a hostApp, id string) string {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.o.URL+a.path()+"/deploys/"+url.PathEscape(id)+"/logs", nil)
	if err != nil {
		return "[the build log could not be read: " + err.Error() + "]"
	}
	token, err := t.bearer(ctx)
	if err != nil {
		return "[the build log could not be read: " + err.Error() + "]"
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := t.o.HTTP.Do(req)
	if err != nil {
		return "[the build log could not be read: " + err.Error() + "]"
	}
	b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if cerr := resp.Body.Close(); rerr == nil {
		rerr = cerr
	}
	switch {
	case rerr != nil:
		return "[the build log could not be read: " + rerr.Error() + "]"
	case resp.StatusCode != http.StatusOK:
		return fmt.Sprintf("[the build log could not be read: the app host answered %d]", resp.StatusCode)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var l struct {
			Line string `json:"line"`
		}
		if json.Unmarshal(sc.Bytes(), &l, foreignJSON) != nil {
			continue
		}
		lines = append(lines, strings.TrimRight(l.Line, "\n"))
		if len(lines) > LogTail {
			lines = lines[1:]
		}
	}
	if err := sc.Err(); err != nil {
		return "[the build log could not be read: " + err.Error() + "]"
	}
	return strings.Join(lines, "\n")
}

// lastLine is the last line of s that holds anything.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

// tail is the last n lines of s.
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
