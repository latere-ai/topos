// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"latere.ai/x/topos/harness"
	"latere.ai/x/topos/manifest"
	"latere.ai/x/topos/manifest/trigger"
	v1 "latere.ai/x/topos/manifest/v1"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/session"
)

//go:generate go test -run TestOpenAPIIsGenerated -update .

// OpenAPI renders the API's OpenAPI document from the route and error
// tables, with server as its one server URL. api/openapi.yaml is this
// document for the server "/v1", and a test holds the two equal.
func OpenAPI(server string) ([]byte, error) {
	statuses := map[int][]string{}
	for code, row := range codes {
		statuses[row.status] = append(statuses[row.status], code)
	}
	var errorCodes []string
	for code := range codes {
		errorCodes = append(errorCodes, code)
	}
	slices.Sort(errorCodes)

	// head is the document's first members, which the route that serves
	// the document shows as its example.
	head := yaml.MapSlice{
		{Key: "openapi", Value: "3.1.0"},
		{Key: "info", Value: yaml.MapSlice{
			{Key: "title", Value: "Topos API"},
			{Key: "version", Value: "v1"},
			{Key: "description", Value: "Agents, their versions, the sessions people have with them, and the triggers that start and continue sessions on a schedule or on delivered events. Every route is verified and asked of the installation's authorizer; every error is one envelope with a code of the table under components.schemas.Error."},
		}},
		{Key: "servers", Value: []yaml.MapSlice{{{Key: "url", Value: server}}}},
	}
	first, err := asYAML(head)
	if err != nil {
		return nil, err
	}
	questionInput, err := questionInputSchema()
	if err != nil {
		return nil, err
	}
	shown, err := examples()
	if err != nil {
		return nil, err
	}
	shown["getOpenAPI"] = example{response: string(first)}

	sc := newSchemas(schemaRoots()...)
	sc.events()

	paths := yaml.MapSlice{}
	byPath := map[string]yaml.MapSlice{}
	var order []string
	for _, rt := range table() {
		if _, ok := byPath[rt.path]; !ok {
			order = append(order, rt.path)
		}
		op, err := operation(rt, shown[rt.op], sc)
		if err != nil {
			return nil, fmt.Errorf("server: the example of %s: %w", rt.op, err)
		}
		byPath[rt.path] = append(byPath[rt.path], yaml.MapItem{Key: strings.ToLower(rt.method), Value: op})
	}
	for _, p := range order {
		paths = append(paths, yaml.MapItem{Key: p, Value: byPath[p]})
	}
	if sc.err != nil {
		return nil, sc.err
	}
	written := yaml.MapSlice{
		{Key: "Delta", Value: deltaSchema},
		{Key: "QuestionInput", Value: questionInput},
		{Key: "UserAnswer", Value: userAnswer},
		{Key: "QuestionResultMeta", Value: questionResultMeta},
		{Key: "WebSearchResultMeta", Value: webSearchResultMeta},
		{Key: "ReadResultMeta", Value: readResultMeta},
		{Key: "TodoResultMeta", Value: todoResultMeta},
		{Key: "Error", Value: errorSchema(errorCodes)},
	}
	components, err := mergeComponents(written, sc.components())
	if err != nil {
		return nil, err
	}
	doc := slices.Concat(head, yaml.MapSlice{
		{Key: "security", Value: []yaml.MapSlice{{{Key: "bearer", Value: []string{}}}}},
		{Key: "paths", Value: paths},
		{Key: "components", Value: yaml.MapSlice{
			{Key: "securitySchemes", Value: yaml.MapSlice{
				{Key: "bearer", Value: yaml.MapSlice{{Key: "type", Value: "http"}, {Key: "scheme", Value: "bearer"}, {Key: "bearerFormat", Value: "JWT"}}},
			}},
			{Key: "schemas", Value: components},
			{Key: "responses", Value: errorResponses(statuses)},
		}},
	})
	return asYAML(doc)
}

// asYAML writes a part of the document as YAML, a string of several
// lines as a block. The encoder indents a block's empty lines, which
// read the same written empty, so the document ends no line in a space.
func asYAML(v any) ([]byte, error) {
	b, err := yaml.MarshalWithOptions(v, yaml.Indent(2), yaml.IndentSequence(true), yaml.UseLiteralStyleIfMultiline(true))
	if err != nil {
		return nil, err
	}
	return indentOnly.ReplaceAll(b, nil), nil
}

var indentOnly = regexp.MustCompile(`(?m)^ +$`)

// spoken writes a duration in the document's prose as a reader says it,
// "24 hours" where its String writes 24h0m0s, in the largest unit that
// holds it whole; one no whole second holds keeps its String.
func spoken(d time.Duration) string {
	for _, u := range []struct {
		size time.Duration
		name string
	}{{time.Hour, "hour"}, {time.Minute, "minute"}, {time.Second, "second"}} {
		if d <= 0 || d%u.size != 0 {
			continue
		}
		n := int64(d / u.size)
		if n == 1 {
			return "1 " + u.name
		}
		return strconv.FormatInt(n, 10) + " " + u.name + "s"
	}
	return d.String()
}

// inDays says a span of whole days as days, as the read of the runs'
// bounds are thought of (spec 088).
func inDays(d time.Duration) string {
	return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + " days"
}

// errorSchema is the Error schema: the envelope of every error, its code
// one of codes.
func errorSchema(codes []string) yaml.MapSlice {
	return yaml.MapSlice{
		{Key: "type", Value: "object"},
		{Key: "required", Value: []string{"error"}},
		{Key: "properties", Value: yaml.MapSlice{{Key: "error", Value: yaml.MapSlice{
			{Key: "type", Value: "object"},
			{Key: "required", Value: []string{"code", "message"}},
			{Key: "properties", Value: yaml.MapSlice{
				{Key: "code", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: codes}}},
				{Key: "message", Value: yaml.MapSlice{{Key: "type", Value: "string"}}},
				{Key: "details", Value: errorDetails},
			}},
		}}}},
	}
}

// schemaRoots are the types the document's bodies reach.
func schemaRoots() []reflect.Type {
	roots := []reflect.Type{typeOf[session.Event]()}
	for _, sh := range shapes {
		roots = append(roots, sh.request, sh.response)
	}
	for _, t := range payloadTypes {
		roots = append(roots, t)
	}
	for _, t := range sentPayloads {
		roots = append(roots, t)
	}
	return roots
}

// mergeComponents joins the schemas written by hand and those derived
// from types, sorted by name; a name in both is an error.
func mergeComponents(written, derived yaml.MapSlice) (yaml.MapSlice, error) {
	byName := map[string]any{}
	for _, part := range []yaml.MapSlice{written, derived} {
		for _, m := range part {
			n, ok := m.Key.(string)
			if !ok {
				return nil, fmt.Errorf("server: a schema is named %v, not a string", m.Key)
			}
			if _, dup := byName[n]; dup {
				return nil, fmt.Errorf("server: two schemas are named %s", n)
			}
			byName[n] = m.Value
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make(yaml.MapSlice, 0, len(names))
	for _, n := range names {
		out = append(out, yaml.MapItem{Key: n, Value: byName[n]})
	}
	return out, nil
}

var pathParam = regexp.MustCompile(`\{([a-z_]+)\}`)

// OwnerRule is the sentence the document states an agent's owner by
// (spec 036), the one a client reads to know the core keeps an
// organization's agents.
const OwnerRule = "An agent belongs to the organization the caller's token names, or to the caller as a person when it names none."

// OrgRule is the sentence the document states a session's organization
// by (spec 100): the one a client reads to know which organization a
// decision service holds a call's records under.
const OrgRule = "A session of an agent an organization owns answers org, the organization's id as session.create names it in agent_owner, fixed at the create; a session of a person's agent has none. " +
	"Each agent.tool_use whose decision was sent to the installation's decision service records decision_org, the organization of the key it was sent under: the session's org when the installation keys calls by the agent's organization (TOPOS_DECISIONS_ORG=agent), and the initiator's subject otherwise; an event without it was keyed by the initiator's subject."

// paramDescriptions say how the API reads a path parameter where a
// client needs to know it: a name is unique within its owner, so an
// agent's name reads among the agents of the caller's context and a
// trigger's among the caller's own, and an id reads its object whoever
// owns it.
var paramDescriptions = map[string]string{
	"name": "The name, unique within its owner. " + OwnerRule + " An agent's name is read among that owner's agents, a trigger's among the caller's own triggers. An apply acts on the object of the name and creates it when there is none; an object of the name another owner holds is neither read nor changed.",
	"ref":  "An id, which names its object whoever owns it, subject to the authorizer, or a name, read among the agents of the caller's context or the caller's own triggers. A name only another owner holds answers not_found, as one nobody holds does.",
}

// agentParam, runnerParam and archivedParam scope the sessions a list
// pages through, a search looks in and a summary counts; status is the
// list's and the search's alone.
var (
	agentParam = yaml.MapSlice{{Key: "name", Value: "agent"}, {Key: "in", Value: "query"}, {Key: "description", Value: "An agent's id, or a name among the agents of the caller's context."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}
	statusParam = yaml.MapSlice{{Key: "name", Value: "status"}, {Key: "in", Value: "query"},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{string(session.StatusIdle), string(session.StatusRunning), string(session.StatusEnded)}}}}}
	runnerParam = yaml.MapSlice{{Key: "name", Value: "runner"}, {Key: "in", Value: "query"},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{session.RunnerHosted, session.RunnerExternal}}}}}
	archivedParam = yaml.MapSlice{{Key: "name", Value: "archived"}, {Key: "in", Value: "query"}, {Key: "description", Value: "false or absent leaves archived sessions out, true lists only them, any lists both."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{"false", "true", "any"}}}}}
)

// triggerParam keeps the sessions a trigger started (spec 072), in the
// list and the summary; a search does not take it.
var triggerParam = yaml.MapSlice{{Key: "name", Value: "trigger"}, {Key: "in", Value: "query"},
	{Key: "description", Value: "A trigger's id: the sessions that trigger started."},
	{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}

// rolloutParam keeps a rollout's runs (spec 077), in the list, the
// search and the summary, which leave them out when it is absent.
var rolloutParam = yaml.MapSlice{{Key: "name", Value: "rollout"}, {Key: "in", Value: "query"},
	{Key: "description", Value: "A rollout's id: that rollout's runs; any: every session. Absent, the runs of every rollout are left out."},
	{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}

// rootParam, parentParam and groupParam read a session's fork tree
// from the list (spec 056); a search and a summary take none of them.
var (
	rootParam = yaml.MapSlice{{Key: "name", Value: "root"}, {Key: "in", Value: "query"},
		{Key: "description", Value: "A session's id: that session and every session whose root it is, the sessions of its fork tree when it is the tree's root."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}
	parentParam = yaml.MapSlice{{Key: "name", Value: "parent"}, {Key: "in", Value: "query"},
		{Key: "description", Value: "A session's id: the sessions forked from that session, at any sequence."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}
	groupParam = yaml.MapSlice{{Key: "name", Value: "group"}, {Key: "in", Value: "query"},
		{Key: "description", Value: "tree lists one session per fork tree, the newest of the tree's sessions the other filters keep, each carrying tree {root, sessions}."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{string(session.GroupTree)}}}}}
)

// ownerParam keeps one owner's agents or triggers (spec 074).
var ownerParam = yaml.MapSlice{{Key: "name", Value: "owner"}, {Key: "in", Value: "query"},
	{Key: "description", Value: "A rendered subject, as an object's owner is stored: the owner whose objects the list holds, in place of the caller's context for agents. " +
		"The list's question names it as owner. The list is empty when the authorizer's allow names owners and leaves this one out; absent or empty, the list is as without it."},
	{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}}

// queryParams are the query parameters of the routes that read any.
var queryParams = map[string][]yaml.MapSlice{
	"listAgents":   {ownerParam},
	"listTriggers": {ownerParam},
	"listTriggerRuns": {ownerParam,
		{{Key: "name", Value: "since"}, {Key: "in", Value: "query"},
			{Key: "description", Value: "An RFC 3339 time: the earliest run answered, from now less " + inDays(trigger.RunsKept) + " to now; now less " + inDays(trigger.RunsSinceDefault) + " when absent."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "format", Value: "date-time"}}}},
		{{Key: "name", Value: "until"}, {Key: "in", Value: "query"},
			{Key: "description", Value: "An RFC 3339 time: the latest fire time answered, from now to now plus " + inDays(trigger.RunsAhead) + "; now plus " + inDays(trigger.SpendWindow) + " when absent."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "format", Value: "date-time"}}}},
	},
	"listSessions": {agentParam, statusParam, runnerParam, archivedParam, rootParam, parentParam, groupParam, triggerParam, rolloutParam},
	"listEvents": {{{Key: "name", Value: "from_seq"}, {Key: "in", Value: "query"}, {Key: "description", Value: "The sequence the first page starts at; 1 when absent. A cursor, when given, takes its place."},
		{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}}}}},
	"searchSessions": {
		{{Key: "name", Value: "q"}, {Key: "in", Value: "query"}, {Key: "required", Value: true},
			{Key: "description", Value: "The words to search for. Each is found as the start of a word, whatever its case; characters of Han, Hiragana and Katakana typed in a row are found as those characters in a row."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "minLength", Value: 1}, {Key: "maxLength", Value: session.MaxSearchQuery}}}},
		{{Key: "name", Value: "limit"}, {Key: "in", Value: "query"}, {Key: "description", Value: fmt.Sprintf("How many sessions a page holds at most; %d when absent.", session.MaxSearchResults)},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}, {Key: "maximum", Value: session.MaxSearchResults}}}},
		{{Key: "name", Value: "cursor"}, {Key: "in", Value: "query"}, {Key: "description", Value: "The next_cursor of the page before."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}},
		agentParam, statusParam, runnerParam, archivedParam, rolloutParam,
	},
	"getSessionSummary": {agentParam, runnerParam, archivedParam, triggerParam, rolloutParam},
	"getSessionActivity": {
		{{Key: "name", Value: "day"}, {Key: "in", Value: "query"}, {Key: "required", Value: true},
			{Key: "description", Value: "The day counted, a date in UTC from 00:00 to 24:00, from " + FirstActivityDay.Format(activityDayLayout) + " up to today; today answers what the log holds so far."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "format", Value: "date"}}}},
		{{Key: "name", Value: "sender"}, {Key: "in", Value: "query"},
			{Key: "description", Value: "A rendered subject: the one sender whose counts the page holds. The question names it as sender."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}},
		{{Key: "name", Value: "limit"}, {Key: "in", Value: "query"}, {Key: "description", Value: fmt.Sprintf("How many senders a page holds at most; %d when absent.", session.DefaultListLimit)},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}, {Key: "maximum", Value: MaxLimit}}}},
		{{Key: "name", Value: "cursor"}, {Key: "in", Value: "query"}, {Key: "description", Value: "The next_cursor of the page before."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}},
	},
	"getFile": {
		{{Key: "name", Value: "path"}, {Key: "in", Value: "query"}, {Key: "required", Value: true},
			{Key: "description", Value: "The file: an absolute path inside the session's working directory, as a write or edit tool.result's meta.path names it, or a path relative to the working directory."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "minLength", Value: 1}}}},
	},
	"streamEvents": {
		{{Key: "name", Value: "from_seq"}, {Key: "in", Value: "query"}, {Key: "description", Value: "The sequence the replay starts at; 1 when absent. A Last-Event-ID header starts it after the sequence the header names instead."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}}}},
		{{Key: "name", Value: "deltas"}, {Key: "in", Value: "query"}, {Key: "description", Value: "1 also carries the session's live deltas, each an event: delta frame with no id; 0 or absent carries the log's events alone."},
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{"0", "1"}}}}},
	},
}

// eventStreams are the routes that answer Server-Sent Events.
var eventStreams = map[string]string{
	"streamEvents": "Frames of `id: <seq>`, `event: <type>` and `data: <the event's JSON>`, a `: keepalive` comment line between them, and with deltas=1 frames of `event: delta` and `data: <a Delta>` with no id.",
}

// streamOver is what a 204 of an event stream's route says.
var streamOver = map[string]string{
	"streamEvents": "The session ended and the client has its last event: there is nothing to stream, and no reason to connect again.",
}

// The media types of the bodies the document describes.
const (
	mediaJSON   = "application/json"
	mediaYAML   = "application/yaml"
	mediaStream = "text/event-stream"
	mediaBytes  = "application/octet-stream"
)

// answerMedia are the routes whose answer is not JSON: a stream's
// frames, a blob's bytes and the document itself.
var answerMedia = map[string]string{"streamEvents": mediaStream, "getBlob": mediaBytes, "getFile": mediaBytes, "getOpenAPI": mediaYAML}

// emptyBodies are the routes that read a body only to refuse one that
// holds a member: a caller sends none, so the document describes none.
var emptyBodies = map[string]bool{"archiveSession": true, "unarchiveSession": true}

// The answers of a route that creates its object or finds it there.
const (
	answerCreated = "Created: the apply created the object."
	answerExisted = "OK: the object existed, and the apply changed it or left it as it was."
)

// deltaSchema is the data of a stream's event: delta frame (spec 015).
var deltaSchema = yaml.MapSlice{
	{Key: "type", Value: "object"},
	{Key: "description", Value: "One live frame of a session's response as it arrives, the data of an event: delta frame. A frame of text is {subagent, turn, step, block, kind, text}: text is the next run of the content block's text, thinking or tool input, " +
		"to append to what the step's earlier deltas carried for that block. A reset is {subagent, turn, step, reset}: the step's request is sent again, so what its deltas carried is discarded. " +
		"Deltas are best effort: never appended, never replayed, and dropped rather than slowing the turn; the step's agent.message is the record, so a client that misses deltas loses nothing, and a delta of a step whose agent.message the client holds is stale."},
	{Key: "required", Value: []string{"turn", "step"}},
	{Key: "properties", Value: yaml.MapSlice{
		{Key: "subagent", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "description", Value: "The id of the subagent whose response it is; absent for the session's own conversation, as on events."}}},
		{Key: "turn", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}}},
		{Key: "step", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 1}}},
		{Key: "block", Value: yaml.MapSlice{{Key: "type", Value: "integer"}, {Key: "minimum", Value: 0}, {Key: "description", Value: "The index of the response's content block the text belongs to."}}},
		{Key: "kind", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "enum", Value: []string{string(session.DeltaText), string(session.DeltaThinking), string(session.DeltaToolInput)}},
			{Key: "description", Value: "What the text is part of: a text block, a thinking block, or a tool call's arguments as the model writes them."}}},
		{Key: "text", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "description", Value: fmt.Sprintf("At most %d bytes; a longer run arrives as several deltas.", session.MaxDeltaText)}}},
		{Key: "reset", Value: yaml.MapSlice{{Key: "type", Value: "boolean"}, {Key: "const", Value: true}, {Key: "description", Value: "Present only on a reset."}}},
	}},
}

// errorDetails is the schema of an error's details: the developer
// detail, and the fields a code carries beside it. A not_found carries
// none, so a denied read answers as an absent object does.
var errorDetails = yaml.MapSlice{
	{Key: "type", Value: "object"},
	{Key: "description", Value: "What a developer reads about the refusal; message is the sentence a person reads. A not_found carries no details."},
	{Key: "properties", Value: yaml.MapSlice{
		{Key: "detail", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "description", Value: "What was refused and why, for a log or a verbose view."}}},
		{Key: "problems", Value: yaml.MapSlice{
			{Key: "type", Value: "array"},
			{Key: "description", Value: "A refused manifest's problems, each at its document (from 1) and field path."},
			{Key: "items", Value: yaml.MapSlice{
				{Key: "type", Value: "object"},
				{Key: "properties", Value: yaml.MapSlice{
					{Key: "document", Value: yaml.MapSlice{{Key: "type", Value: "integer"}}},
					{Key: "path", Value: yaml.MapSlice{{Key: "type", Value: "string"}}},
					{Key: "detail", Value: yaml.MapSlice{{Key: "type", Value: "string"}}},
				}},
			}},
		}},
		{Key: "reason", Value: yaml.MapSlice{
			{Key: "type", Value: "string"},
			{Key: "description", Value: "On forbidden, the installation's authorizer's reason for its deny, a stable snake_case token such as not_owner or agents_not_enabled, which a client may branch on. " +
				"The authorizer owns the vocabulary. It is absent when the authorizer gave none or gave text of another shape, and on a session create of another subject's agent the caller may not read."},
		}},
		{Key: "limits", Value: yaml.MapSlice{
			{Key: "type", Value: "object"},
			{Key: "description", Value: "On forbidden, the limits object the authorizer's deny carried, as it carried it, beside the reason and only with it: " +
				"a deny for a bound that resets names when it does as resets_at, an RFC 3339 time, so a client says when the refused request can be sent again. The authorizer owns its members."},
		}},
	}},
}

// maxSummaryWords bounds a route's summary. A reference lists an
// operation by its summary, in a column a sentence does not fit.
const maxSummaryWords = 4

// opDescriptions say what each route does, and what its body and its
// answer hold where a client needs to know: an apply's manifest names
// the agent twice, by the identifier and by the name a person reads, and
// only the spec versions. A route's summary names the action in a few
// words, the label a reference lists the operation by, so every
// sentence about it is here.
var opDescriptions = map[string]string{
	"listAgents":        "List the agents of the caller's context, or of the owner the owner parameter names.",
	"getAgent":          "Get an agent's latest version by id, or by name among the agents of the caller's context. " + AnsweredSpec,
	"listAgentVersions": "List an agent's versions.",
	"getAgentVersion":   "Get one version of an agent. " + AnsweredSpec,
	"archiveAgent":      "Archive an agent; running sessions keep their version.",
	"deleteAgent": "Delete an agent and every version, for good; applying its name again creates a new agent. An agent that still has a session, of any status, is conflict: delete its sessions first. " +
		"The agent's identity at the installation's identity provider is archived first, and disabled once the agent is deleted; one the provider no longer holds is taken as gone. " +
		"A trigger that names the agent stays, and its firings are refused.",
	"createSession": "Create a session of an agent, named by id or by name among the agents of the caller's context. " + AttendedRule + " " + MetadataRule + " " + AttachRule + " " + FolderRule + " " + MemoryRule + " " +
		"The session runs its agent's model at its agent's reasoning level, and its model is absent from the answer. Where the installation's authorizer names another model or another reasoning level for it, the session starts on that one: " +
		"its model is {name, via, reasoning, route}, name the model that runs, via the agent's own name for it when the model is another, which a client that offers the choice shows, reasoning the level it runs at, route the routed name the authorizer chose on the way, when it names one, and message_text true when its allow asks for the opening of each later message. " +
		"A create that carries its first message, a trigger's, asks session.create with the message's shape as a send of a message carries it, and never its opening, since the session has no allow yet. " +
		"The model that runs is checked after the authorizer is asked: one no source gives an input window and an output limit is model_unknown, and a gateway that does not answer model_unavailable. " +
		NetworkRule + " " + ConnectionsRule + " " + DeviceRule + " " + RunRule,
	"listSessions": "List the sessions of the agents of the caller's context, filtered by agent, status, runner and archived, newest first by id. " +
		"A fork names the session it was forked from as parent {session_id, seq} and the session at the top of its fork tree as root; a session no fork made has neither, and its tree is keyed by its own id. " +
		"root, parent and group narrow what the other filters and the authorizer's owners keep, so a tree's sessions the caller may not list are in no answer and no count. " +
		"root lists a tree, parent a session's forks, and group=tree one session per tree: the newest of the tree's sessions the list keeps, the one with the greatest id, " +
		"carrying tree {root, sessions}, root the tree's key and sessions how many of the tree's sessions the list keeps. A grouped list orders and pages by the id of each tree's newest session, " +
		"so a fork moves its tree to the head of the list. A group other than tree is invalid_request. " + MetadataFilterRule + " " + TriggerFilterRule + " " + RolloutFilterRule,
	"searchSessions": fmt.Sprintf("Search the sessions GET /sessions would list for the caller by what was said in them: the text of each message a person sent and each answer the agent wrote in the session's own conversation, "+
		"and a person's answers to the agent's questions; never a tool's output, a subagent's conversation, a file, or a redacted event. A message matches when it holds every word of q. "+
		"Markdown's marks and a link's address are not searched, and a message is searched in its first %d bytes. "+
		"The answer is a page of {session, matches}, at most limit sessions, newest first by id as the list orders them, with next_cursor while more follow. "+
		"matches are the session's newest %d matching events, newest first, each {seq, event_id, type, time, excerpt}: seq is the event's place in the log, a client's way to show it in the conversation, "+
		"and excerpt at most %d characters around the first match, as fragments of text with match true on each part q matched and … where the message is cut. "+
		"The route asks session.list with the list's fields and searches the sessions the list would, then asks session.read of each session it found, as a read of its log does: "+
		"a session the caller may not read is left out, so a page may hold fewer sessions than limit while next_cursor remains. "+
		"A fork holds its parent's events, so a session and the session it was forked from can both match. A q that is empty, holds no word, or is longer than %d characters is invalid_request.",
		session.MaxSearchText, session.MaxSearchMatches, session.SearchExcerpt, session.MaxSearchQuery),
	"getSession":    "Get a session. A session that keeps its files in a folder of the installation's files store answers folder {owner, path} from the first file stored there. " + OrgRule + " " + ContextRule + " " + CostRule,
	"resumeSession": "Resume a session idle on its budget once the cap is raised, or one idle on machine_waiting once its computer is back or its owner allowed the session: that resume adds no message, keeps the session's budget, and takes no max_cost_usd_micro, which is invalid_request.",
	"deleteSession": "Delete a session, its log and its blobs, for good. The route asks session.read, so a caller who may not read the session hears not_found, and refuses a running session as conflict before it asks session.delete: " +
		"interrupt it and delete it once it is idle. An idle session whose runner still holds it, as one does while it names the session after a turn, is waited for, at most " + spoken(DefaultLeaseWait) + ", and deleted once the runner lets go; " +
		"one held past that, or that a runner claims for a turn while the authorizer decides, is conflict, and a deny is forbidden. " +
		"A fork keeps its own copy of the log. The session's sandbox, its secrets and a checkpoint kept at the git host are the installation's to remove.",
	"listEvents": "List a session's events from a sequence. " + KeptRule + " " + MachineRule + " " + WorkRule + " " + DeviceWaitRule + " " + TitleRule + " " + ContextRule + " " + WatchedRule + " " + CostRule + " " + OrgRule,
	"getBlob": fmt.Sprintf("Get a blob of a session: a message's file, an image an answer showed, a file an answer linked, the agent's bundle. "+
		"A blob whose leading bytes are PNG, JPEG, GIF or WebP is answered as that image type with Content-Disposition inline. "+
		"Any other blob, an SVG and an HTML page included, is answered with Content-Disposition attachment and the Content-Type of the file it is: "+
		"the media_type its record gave it when it was kept, the first live user.message attachment or files.kept entry that names the digest, "+
		"and for a blob no event records, such as the agent's bundle, the type its leading bytes give. Content-Length states the blob's length. "+
		"Every answer carries X-Content-Type-Options nosniff, Content-Security-Policy %q, so no label makes a blob a page of the API's origin, Cache-Control %q, since a blob's bytes never change under its digest and the answer depends on who may read the session, and the digest as ETag. "+
		"HEAD answers the same headers without the bytes, so a client learns a file's type and length before it reads it. "+
		"A file a session keeps in its folder of the files store is read by its digest from there, with the server's own credential, so a session that ended stays readable, and is answered as it streams; "+
		"a file the folder no longer holds is not_found, a read the files service fails files_unavailable, and a file whose every record was redacted not_found, and the file is deleted from the folder.",
		filePolicy, blobCache),
	"getFile": fmt.Sprintf("Get one file of the session's working directory as it is now, such as a file the agent wrote, by its path. "+
		"The answer is the file's bytes as a download: Content-Type from its extension or its first bytes, Content-Length, Content-Disposition attachment with its name, "+
		"X-Content-Type-Options nosniff, Content-Security-Policy %q and Cache-Control no-store. HEAD answers the same headers without the bytes. "+
		"The file is read from the session's machine while it runs, and the read never starts or creates one: a machine that is stopped, never opened, or gone is file_unavailable, "+
		"and the file can be read again once the session runs its machine. A file past %d bytes is file_too_large. "+
		"A path outside the working directory, a directory, or a path the credential deny-list names is invalid_request, and a file that does not exist not_found.", filePolicy, MaxFileBytes),
	"redactEvent": "Replace one event's content with a tombstone. The tombstone of a tool.result or a user.tool_result keeps its tool_use_id, so the call still reads as answered. " +
		"A user.answer is redactable, and redacting it redacts the tool.result the runner rendered from it in the same call; a runner that has not read it yet tells the agent the answer was removed. " +
		"The agent.tool_use of a question whose call has no tool.result yet is conflict: dismiss the question with user.interrupt first. " +
		"A files.kept is redactable, and its tombstone names no file; redacting an agent.message redacts the files.kept that names it in the same append, one event.redacted each, and a kept file no other event names, an image or a linked file of any type, is deleted. " +
		"For a session that keeps its files in a folder of the files store, a file the redaction leaves no live event naming, a message's or an answer's, is deleted from the folder for good with the session's own credential once the redaction is written; " +
		"a delete the files service refuses is logged and leaves the file in the folder, and the redaction stands.",
	"listTriggers":  "List the triggers of the owners the authorizer's allow names, or of the owner the owner parameter names.",
	"getTrigger":    "Get a trigger by id, or by name among the caller's own triggers, with its firing record and status.spend, its week as the server last counted it.",
	"deleteTrigger": "Delete a trigger with its firings; the sessions it started keep running. A session's wake deleted here is recorded in that session as session.wake_cleared with reason canceled and the sender.",
	"listFirings":   "List a trigger's firings, newest first.",
	"listTriggerRuns": fmt.Sprintf("List the triggers the list would, each with its runs since since, the mean cost of its latest runs, and the times it fires up to until, so a client can forecast what they will cost. "+
		"A run is a firing that started or continued a turn, with what the turn cost as a look is counted, or one skipped_budget, skipped_nothing_new or refused stopped, with no cost; ended says the turn closed and its cost is final. "+
		"A firing of a trigger whose reach splits by scope is a run per scope it started or the authorizer refused, each naming its scope and costing what its own session's turn cost. "+
		"A wake's runs are the wake runs of its session, each once its own trigger; any other trigger's are its own and the wake runs of the sessions it started, which count toward its allowance. "+
		"runs holds at most %d, the newest, more_runs saying older ones were left out. per_run_usd_micro is the mean cost of the latest %d of its own runs that ran and ended, from every run kept, which is %s. "+
		"fires_on is schedule, event, at for a one-shot, or times for a list of times. "+
		"fires are the times it fires after now and before until, as the minute loop fires them: a schedule's in its zone, a one-shot's time, or for a one-shot past its time that waits, the next pass for its allowance or the moment the limit that refused it resets; "+
		"a list's times still to come, after the next try of one of them that waits, as a one-shot's; none for an event trigger or a suspended one. "+
		"The hold is not applied. At most %d, the soonest, more_fires saying later ones were left out. "+
		"target names the one session a wake or a trigger naming session.target continues, and the trigger that started it, absent for a session a person started. "+
		"The read records each firing since since that is a run and has none, and completes a run whose turn had not ended from its session's log. trigger.list is asked as the list asks it.",
		trigger.MaxRunsListed, trigger.PaceLooks, inDays(trigger.RunsKept), trigger.MaxRunFires),
	"getTriggerHold": "The caller's hold over every trigger they own, in the context their token names: {held, since}, since when it is held. " +
		"trigger.hold is asked with the owner, the caller.",
	"setTriggerHold": "Hold every trigger the caller owns, {\"held\": true}, or release them, {\"held\": false}, and answer as getTriggerHold does; a second hold keeps the first since. " +
		"While held, the minute loop fires none of their triggers and records nothing, the fire route answers conflict for each, and a one-shot whose time passes keeps it. " +
		"On release a schedule starts from then and fires nothing it missed, and a one-shot fires within the minute, or is skipped_late past its maxAge, a wake's message saying when it was due. " +
		"A session's trigger and wake calls go on as without the hold, and their results say every trigger is held. trigger.hold is asked with the owner, the caller, and held.",
	"getOpenAPI": "This document.",
	"endSession": `End an idle session completed or canceled. The body is {"reason": "completed"} or {"reason": "canceled"}. ` +
		"The route asks session.read, so a caller who may not read the session hears not_found, and refuses a running or ended session as conflict before it asks session.end; " +
		"a session a runner claims while the authorizer decides is conflict too, and a deny is forbidden.",
	"applyAgent": fmt.Sprintf("Apply an Agent manifest to the agent of the name in the caller's context; a changed spec creates a version. "+
		"The body is one Agent manifest of topos.latere.ai/v1. metadata.name is the agent's identifier, a DNS label equal to the path's name. "+
		"metadata.displayName, optional, is the name a person reads: text on one line of at most %d characters, without control characters, line breaks or bidirectional controls; "+
		"an agent without one is shown by its name. A changed spec creates the next version. A change to the metadata alone (the display name, labels, annotations) creates none: "+
		"it replaces the latest version's metadata, and every later read returns it. "+
		`A model's reasoning level is spec.model.reasoning; the manifest may still name it "effort", its name before reasoning, which is read through every v0.x release and dropped in v1.0, and a model that names both with different levels is invalid_manifest. `+
		"Either name resolves to the same digest, so an agent applied again under the other name keeps its version. "+
		"spec.model is required, but an inline subagent's spec may leave it out: that subagent runs, at each of its turns, the model, connection and reasoning level the agent that started it stands on then, "+
		"the model the session's routed name resolved to included; a model given without a name is invalid_manifest. "+
		"An agent with subagents holds the tools agent and send_message, so neither is a client tool's name in it.", manifest.MaxDisplayName),
	"sendEvent": fmt.Sprintf("The body is one user event, {\"type\", \"payload\"}: user.message, user.interrupt, user.withdraw, user.tool_confirmation, user.tool_result or user.answer. "+
		"A user.message's payload holds content, text blocks {\"type\":\"text\",\"text\"} and inline images {\"type\":\"image\",\"image\":{\"media_type\",\"data\"}} (PNG, JPEG, GIF or WebP, base64, at most %d of at most %d bytes each), "+
		"and attachments, files {\"name\",\"media_type\",\"data\"} (base64, at most %d of at most %d bytes each, the name one path segment of at most %d bytes). "+
		"The server stores each file as a blob of the session and records it as {name, media_type, size, blob, path, source, inline}, path attachments/<event id>/<name>, in a directory of the message's own, and no two files of one message share a name; "+
		"a session with a folder of the files store writes each file there at that path instead, with the session's own token, and its record names it by ref, the same path, beside blob, its digest; "+
		"a file the files service refuses for its size is attachment_too_large and any other failure files_unavailable, and the message is then not appended; "+
		"the runner writes it at that path in the working directory when the session's machine opens, or before the next step when it is open, and the model reads the paths in the message. "+
		"An image reaches a model whose figures say it takes images, and is a note that it cannot see it otherwise. An image or a file past its limit is attachment_too_large; the body is at most %d bytes. "+
		SourceRule+" "+InlineRule+" "+
		"The authorizer's allow of a message, a confirmation or a result may name another model or another reasoning level than the session runs, an empty level being the agent's own: "+
		"session.model_changed {by, old, new}, each {name, via, reasoning, route}, is then appended straight before the event, its by the service {subject: %s, kind: service} and not the sender, "+
		"the session's model is the new one with the name it was asked by as via, and the turn the event starts runs on it at the new level. A turn already running keeps its model and its level, "+
		"unless the model cannot serve: on a session whose model has a via, a model the gateway answers upstream_error, provider_unavailable or upstream_timeout is not retried, and the authorizer is asked session.update as the session's initiator, "+
		"with session_id, model the via, current_model, current_model_via and current_model_route the model that failed, its via and its route, failed_model the model that failed, and failed_detail the gateway's developer detail of the failure when it sent one, at most %d bytes; "+
		"the turn then continues on the model the allow names, after session.model_changed {by, old, new, reason, detail} by the service with reason model_busy (%q), at most %d times a turn. "+
		"A model an allow names that cannot be connected counts as one of those moves: the next question names it as failed_model, beside the model the session stands on as current_model, with why it could not be connected as failed_detail. "+
		"A turn that cannot move retries such a model once, a second later, and a turn that still fails ends with session.error model_busy (%q). "+
		"A request the gateway answers upstream_rejected at a 4xx, the provider's refusal of the request and not the gateway's own, asks the same question with failed_reason %q and failed_detail the gateway's code and its developer detail, "+
		"and moves the turn as one of those moves when the allow names another model; an allow that names none, a deny, and a turn that cannot move end the turn at once with session.error model_error and the gateway's sentence. "+
		"The gateway's own refusals, such as invalid_request, model_not_allowed, rate_limited and budget_exhausted, ask nothing. "+
		"A response that calls no tool and writes a call of a tool its request offered into its text, outside code, as an element named after the tool or a call wrapper such as tool_call that names it, is not kept: "+
		"its model.request has outcome %s and no agent.message follows it, and the request is sent once more with a reminder after its fold, which that request's model.request names as reminder {prompt, tool}. "+
		"When that response does the same on a session whose model has a via, the same question is asked with failed_reason %q and failed_detail naming the tool, once a turn and as one of those moves, "+
		"and the turn continues on the model the allow names after session.model_changed by the service with reason %s (%q); otherwise that response is the answer as written. "+
		"A call made again with the same tool and the same input, compared as JSON, after it was answered with an error, and answered with the same error again, is a repeat: its tool.result carries the error and then a note that the call already got that answer in the turn. "+
		"A success of the call clears its count, and the session and each subagent count their own calls. After %d repeats of one call, once every call of the step is answered, the turn ends with session.error repeated_call (%q): "+
		"the session goes idle with stop_reason error, and a subagent stops with an error result of the call that drove it. "+
		"A model the installation does not run refuses the send as model_unknown or model_unavailable. "+
		"session.send carries model, model_via and model_route, the model the session stands on, the name it was asked by and the route chosen on the way, each while it has one, and idle_seconds, the whole seconds since its last model request ended. "+
		"For a user.message it also carries the message's shape, never its words: message_chars, the characters of its text blocks; attachments, its files and images; links, the http:// and https:// addresses in its text; "+
		"and tools_last_turn, whether the session's last turn called a tool, its own or a subagent's. An allow that names a model may name route, the routed name the authorizer chose on the way to it: "+
		"the session keeps it on its model beside via, an allow that names a model without one clears it, a route that moves while the model stays appends session.model_changed by the service, and a turn moved off a model that cannot serve keeps its route. "+
		MessageTextRule+" "+
		"A denied send is forbidden with the authorizer's reason and its limits in the error's details, so a deny for a bound that resets says when as details.limits.resets_at. "+
		"A user.tool_confirmation, a user.tool_result and a user.answer each answer one call that waits for exactly that answer, and are appended only after the log they were checked against: "+
		"of two sent at once one is appended and the other is conflict, and one that names a call nothing waits on, or one something else answered, is conflict. "+
		"A person's user.message denies every call that waits for a confirmation, with the message's text as the person's note, and closes an open question in place of an answer. "+
		"A user.message appended while the session's turn runs waits: a person's is read by the turn's next request, after the results of the calls then running, led by a line that says it was sent while the agent worked; "+
		"a trigger's, a wake's or any other sender's is read by the first request of a later turn, and a trigger's or a wake's starts one once the turn ends, unless the session then waits for a person, whose answer starts the turn that reads it. "+
		"messages.read {event_ids}, which the runner appends before a request, names the waiting messages that request is the first to read, and a client reads each waiting message's state from the log: waiting, read once a messages.read names it, or withdrawn. "+
		"send_now true on a person's user.message sent while a turn runs asks that it be read at once: a request in flight is canceled; the running commands are moved to the background, and the calls still running %s later are canceled. "+
		"A turn cut for it ends idle, stop_reason interrupted with detail send_now, and the next turn reads the message, led by a line that says the person stopped the work to send it; a step whose calls all returned in time is not cut, and its next request reads the message. "+
		"user.withdraw {event_id} takes back a waiting message its sender sent before any messages.read names it, so no request reads it and its files are written to no machine; "+
		"it is asked of the authorizer as session.interrupt, and is conflict for a message that is no waiting message of this session or that was read or withdrawn already, and forbidden for another sender's. "+
		SendNetworkRule+ConnectionsRule+" "+AnswerRules,
		MaxImages, MaxImageBytes, MaxAttachments, MaxAttachmentBytes, MaxAttachmentName, MaxEventBody, session.AuthorizerSubject, models.MaxDetail, session.MessageModelBusyChange, harness.MaxModelSwitches, harness.MessageModelBusy, harness.FailedRejected,
		session.OutcomeToolAsText, harness.FailedToolAsText, session.ReasonToolAsText, session.MessageToolAsTextChange, harness.MaxRepeatedCalls, harness.MessageRepeatedCall, spoken(harness.SendNowGrace)),
	"applyTrigger": fmt.Sprintf("Apply a Trigger manifest to the caller's own trigger of the name; the caller becomes its owner. "+
		"The body is one Trigger manifest of topos.latere.ai/v1. It fires on spec.schedule, a five-field cron expression or @hourly, @daily, @weekly read in spec.timeZone, "+
		"or on the events spec.on selects: product exactly, verbs and resources each exact or a prefix ending in *, and match rules {path, in} on the payload. "+
		"spec.session.message, title and key, and a repository's url and ref, are templates of {{event.*}}, {{trigger.id}}, {{trigger.name}}, {{firing.id}} and {{firing.time}}; "+
		"each value is cut at %d bytes and a message past %d bytes refuses its firing. spec.session.policy new starts a session per firing, skipped while the key's session is active under skipIfActive; "+
		"continue sends each firing to the key's open session, held while it waits for a person. At most spec.maxActive sessions, %d by default and %d at most, are active at once. "+
		"The caller becomes the trigger's owner, the initiator of every session it starts, and a firing is asked of the authorizer as the owner in the context the caller's token names. "+
		"trigger.create and trigger.update carry the trigger's name, its agent and the filter applied as on, and, when spec.session.machine names a person's own computer, {kind: %s, environment, workdir}, "+
		"machine %s with environment and workdir beside them, as session.create carries them. "+
		"spec.at, an RFC 3339 time with an offset in place of schedule and on, fires the trigger once, and its firing spends it: the server deletes it with the firing that started, continued, skipped or refused, "+
		"and keeps it while that firing is held or runs again after it failed; trigger.create and trigger.update carry at. "+
		"spec.times, a list of 1 to %d RFC 3339 times with an offset in place of schedule, on and at, none the same instant as another, fires the trigger once at each, as at fires: "+
		"each time is a firing of its own, late past maxAge or once the next listed time has come, and one refused for a limit that resets waits for it no later than the next listed time; "+
		"the firing of the latest time spends the trigger as at's does, and an earlier time's firing keeps it. A time already past may stay in the list and never fires, so a list read back applies again as it is, "+
		"but a list with no time after now is invalid_manifest. status.nextFireAt is the next listed time to fire, or when one that waits is tried again. A manual fire runs once now and spends no listed time. "+
		"trigger.create and trigger.update carry times, each in RFC 3339 in UTC, in the list's order. spec.timeZone beside at or times is the zone a client shows them in. "+
		"spec.session.target, under policy continue and beside no key, names the open session of spec.agent "+
		"every firing sends its message to, which the caller may send to; a firing whose target has ended or is gone is skipped_ended. "+
		"A session's wake is such a trigger, applied by the session's wake tool as the session's initiator with status.origin {kind: %s}: at least %s and at most %s ahead and inside its session's life, and skipped_late past %s; "+
		"its firing's user.message carries wake {trigger_id, set_at, due_at, count}, count from 1. "+
		"status.paused {why, by, sessionId, toolUseId, at} says who suspended the trigger and when, with the agent's why and its call for a pause a session's call made; it is kept while the trigger stays suspended and cleared when it resumes. "+
		"spec.session.attended makes each session a firing starts attended, so its questions wait for the owner; session.create is asked with attended. "+
		"spec.session.notify is always, the default, or judged: a firing of a judged trigger sends its message with notify judged, and the turn it begins records outcome quiet on its closing status unless the agent calls its notify tool or waits for the person; "+
		"judged is refused for an agent whose latest version does not name notify. trigger.create and trigger.update carry notify. "+
		`spec.session.model, {"name": "<model>", "reasoning": "<level>"} with either member or both, the shape a session's change of its model takes, is the model each session a firing starts begins on in place of its agent's, and its reasoning level, one of %s; a member left out is the agent's. `+
		"session.create is asked with its name as model, and its level under both reasoning and effort when it names one, as a create that names its model is, and the session runs as it would on its agent's own model: "+
		"on the model the allow names in its place, with the trigger's name as via, at the level the allow names when it names one. "+
		"A firing that continues an open session sends its message and leaves the model that session runs, and a trigger under session.target ignores spec.session.model. "+
		"A model that names neither member, a name with space around it, or another level is invalid_manifest. "+SpendRule+" "+ReachRule,
		trigger.MaxValueBytes, trigger.MaxMessageBytes, trigger.DefaultMaxActive, trigger.MaxActiveCeiling, session.MachineDevice, session.MachineDevice, trigger.MaxTimes,
		v1.OriginWake, spoken(trigger.MinWakeDelay), spoken(trigger.MaxWakeAhead), spoken(trigger.WakeMaxAge), strings.Join(v1.Efforts, ", ")),
	"fireTrigger": fmt.Sprintf("An event trigger takes one envelope {id, product, verb, resource, actor, subject, time, payload}: id is the producer's id of the delivery, at most %d characters, unique per product, "+
		"product lowercase, time RFC 3339, payload an object. A schedule trigger takes an empty body and fires now; send an Idempotency-Key to fire it once. "+
		"The answer is the firing {id, trigger_id, origin, event, key, outcome, reason, session_id, received_at}, where outcome is started, continued, held, filtered, skipped_active, skipped_busy, skipped_late, skipped_ended, skipped_budget, skipped_nothing_new, refused or failed. "+
		"A redelivery of an event answers its first firing and starts nothing; a failed firing answers 503 and a redelivery runs it again. An event outside spec.on is filtered, counted and stored nowhere. "+
		"A suspended trigger answers conflict. The firing's trigger.runs, session.create and session.send are asked as the trigger's owner.", trigger.MaxEventID),
	"streamEvents": fmt.Sprintf("Server-Sent Events: every event of the log from from_seq, or after the sequence a Last-Event-ID header names, then each new one as it is appended, from any replica, "+
		"each a frame of id: <seq>, event: <type> and data: <the event's JSON>. A comment line is sent every %d seconds, and the stream closes after the event that ends the session. "+
		"A stream asked for after the last event of a session that ended is answered 204 with no body, which stops a browser's EventSource from connecting again. "+
		"With deltas=1 the stream also carries the session's live output while a response arrives, best effort: frames of event: delta whose data is a Delta, with no id, "+
		"so a reconnect with the browser's last event id resumes the log where it was. A delta is never appended and never replayed. A subject holds at most %d streams open at once on one replica; the next is rate_limited.",
		int(DefaultHeartbeat.Seconds()), StreamsPerSubject) + " " + KeptRule + " " + MachineRule + " " + WorkRule + " " + DeviceWaitRule + " " + ContextRule + " " + WatchedRule + " " + CostRule,
	"forkSession": "Start a new session from a session's log at a turn boundary, or just before a person's message to send an edited message in its place, an ended or expired session included. " +
		"The body is {\"at_seq\": N, \"before_seq\": N, \"title\": \"...\", \"message\": {...}, \"tree\": \"new\", \"attended\": true}, every member optional, or empty. attended is the fork's own declaration that a person answers its questions, as at a create, absent false; " +
		"a fork made while a question is open copies the open call, and the fork's first message closes it in place of an answer. at_seq is the sequence of a turn boundary, a session.status of the session's own conversation that is idle, whatever its stop reason, " +
		"or that is ended completed straight after its running, the end of the turn that ended a session created with end_on_idle; absent, the last boundary, which for a session ended while idle is that idle. " +
		"Another sequence, or a session that never finished a turn, as one ended failed, canceled or expired while its only turn ran, is invalid_fork_point. " +
		"before_seq names a user.message of the session's own conversation from a person that opened a turn, the last session.status of the session's own conversation before it being idle, or none before it, as for the opening message; " +
		"the fork copies events 1 to before_seq - 1, whatever lies between the turn's end and the message included, such as a change of model, and seq 0, nothing, before the opening message. " +
		"A message sent while a turn ran, a trigger's, a service's or a redacted one, and any other event, is invalid_fork_point; before_seq beside at_seq is invalid_request. " +
		"message is a user.message's payload as the send route takes it, {content, attachments, askable, answers}, under the same limits and refusals, sent to the fork in the same call; " +
		"a file of it is {name, data} as on a send, or {name, blob}, a digest a file a message of the forked session attached names, kept with that message's media type and size without its bytes being sent again; " +
		"a file with none or more than one of data, blob and source, a blob beside a media_type, and a blob no message of the forked session attaches are invalid_request. " +
		"A file may also be {name, source} as on a send, read at the fork's own folder with the fork request's bearer once the fork's send is allowed; a read the files API refuses leaves no fork, and a file kept by its blob keeps its record's source and inline mark. " +
		"A fork of a session that keeps files in a folder of the files store copies, on the server and with the fork's own token, each folder of the parent's that its copied events and its message name into the fork's own folder, which its allow names, before its log is written, " +
		"and writes its message's new files there; a copied record keeps its ref, which then names the file in the fork's folder. A fork whose allow names no folder of such a session, and one whose copy fails, is files_unavailable, and no fork is left. " +
		fmt.Sprintf("A body without a message is at most %d bytes, one with a message at most %d. ", MaxBody, MaxEventBody) +
		"tree new starts a fork tree of the new session's own, a new conversation from the fork point: its root is its own id, its parent stays the session forked, and a list by the forked session's root leaves it out; absent, the fork joins the forked session's tree; any other tree is invalid_request. " +
		"The answer is the new Session, 201: a new id, parent {session_id, seq}, root, the session at the top of its fork tree, the forked session's root or, where it has none, its id, or its own id with tree new, the same agent version, repositories and capture, " +
		"title, the body's, none for \"\", or absent the forked session's title marked as its continuation (\"Notes\" gives \"Notes (continued)\", which gives \"Notes (continued 2)\"; no title gives none), " +
		"status idle with the stop reason at the fork point, end_turn at an end, a lifetime and a budget of its own from now, the caller as initiator, " +
		"and the model the forked session ran at the fork point, its via and route included, which is the model the fork is checked by. " +
		"Its log starts as a copy of events 1 to seq, ids included, a fork point that is an end copied as idle end_turn, with every blob they name, " +
		"so its first turn has the forked session's history; its spend starts at what the copied model requests cost, which budget.carried_cost_usd_micro holds apart, and its budget holds its own spend alone, spent_cost_usd_micro less carried_cost_usd_micro. " +
		"With a message the log continues with the message, after any change of model or network the allow of its send made, last_seq is the message's, and the fork runs its turn on it. " +
		"Its requests carry the tree's root as their prompt cache key, so a provider that keys its cache routes the fork's prefix, which is the forked session's, to that session's cache. " +
		"The fork point's checkpoint is restored into its working directory when its first machine opens and the runner can reach it, " +
		"recorded as session.machine reason restored; a fork before the opening message has none and starts fresh. The route asks session.read, so a caller who may not read the session hears not_found, then session.fork with the fields of a create for the new session, owner, parent and seq of the forked one, and root, the root of the tree the new session joins, its own id with tree new, " +
		"and, with a message, session.send of the new session as a send asks it, with model, model_via and model_route the model the fork starts on, idle_seconds the whole seconds since the last model request it copied, absent when it copied none, and the message's shape, tools_last_turn read from the turn it copied last, " +
		"its opening as message_text when the model the fork starts on holds message_text and the installation sets TOPOS_AUTHORIZER_MESSAGE_TEXT, and its askable and answers as a send carries them. " +
		"Both are asked before anything is written, and a deny of either is forbidden with nothing written; a send refused after session.fork was allowed is reported to the installation's sink as session.fork of the new id with the refusal's code as outcome, " +
		"so an authorizer that recorded the fork at its allow closes the record. A session of an archived agent is conflict. " + ForkKeptFiles,
	"getSessionSummary": `The answer is {"sessions": {"running", "waiting_for_approval", "idle", "ended"}, "agents"}, counts of the sessions GET /sessions would list for the caller under the same agent, runner, archived, trigger and metadata.<key> filters, archived sessions left out unless archived asks for them; it counts sessions, and takes none of the list's root, parent and group. ` +
		"The four counts are disjoint: running and ended are the sessions of that status, waiting_for_approval the idle sessions whose stop_reason is tool_confirmation, where a call or an approval waits for a person, and idle every other idle session, " +
		"those idle on question, where a question waits for a person's answer, among them; " +
		"agents is the number of distinct agents among the sessions counted. The route asks session.list with the list's fields and applies the owners its decision narrows to, as the list does; an agent name the caller holds no agent of answers every count zero.",
	"getSessionActivity": `Each item is {"sender", "messages": [{"client", "count"}], "sessions": [{"client", "count"}], "answers"}: one sender's counts for the day, senders in subject order, and a sender with none of the three left out. It holds counts only, never a word of what was said. ` +
		"messages counts the user.message events of the day in a session's own conversation sent by a person and no trigger and not redacted, by the OAuth client of the token that sent each, as the sender's client records it, empty for a token that named none. " +
		"sessions counts the sessions created that day whose initiator is a person, that no trigger started and that are no run of a rollout, by the initiator's client; a fork is a session its caller created. " +
		"answers counts the turns of the day in a session's own conversation that ended normally, a session.status idle at end_turn or ended as completed written by a turn, each counted for the sender of the last user.message before it when that message was a person's and no trigger's. " +
		"The messages and answers of a rollout's runs are left out. The route asks session.activity once, about the collection, with day and, when the request names one, sender; a deny is forbidden. The owner policy allows an admin, and a caller who names themselves as sender.",
	"archiveSession": "The body is empty. An idle or ended session gets archived_at and leaves the lists unless they ask for archived sessions; it stays readable, streamable and forkable by id, nothing is appended to its log, and an idle one still takes a message, whose turn runs while it stays archived. " +
		"A running session is conflict: archiving never stops a turn, so interrupt it or wait for it to finish. Archiving an archived session keeps its archived_at. The route asks session.read, then, of a session that is not running, session.update with session_id and archived true; a deny is forbidden.",
	"unarchiveSession": "The body is empty. The session's archived_at is cleared and it returns to the lists; a session that is not archived is answered as it is. The route asks session.read, then session.update with session_id and archived false; a deny is forbidden.",
	"updateSession": fmt.Sprintf(`The body is {"model": {"name": "<model>", "reasoning": "<level>"}, "policy": {"mode": "<mode>"}, "title": "<title>", "metadata": {"<key>": "<value>"}}: the model the session's next turn runs and its reasoning level, either member or both, the approval mode its next steps decide calls under, one of %s, the session's title, and its metadata. `+
		"The body names model, policy, title, metadata or more than one; any other member is refused. "+
		"A member left out keeps what the session runs. reasoning is one of %s, or empty to return to the agent's own; it holds across a change of the model, and a model that does not reason ignores it. "+
		`The level may still be named "effort", its name before reasoning, which is read through every v0.x release and dropped in v1.0; a body that names both with different levels is invalid_request. `+
		"The agent's own model's name is the agent's spec.model as it names it, and any other name is that model through the installation's model connection. "+
		"The authorizer is asked session.update with session_id, model when the body names one, and the level the next turn runs at when the body names one, under both effort and reasoning, "+
		"beside current_model, current_model_via and current_model_route, the model the session stands on, its via and its route, each while it has one, and a deny is forbidden. "+
		"Its allow may name the model to run in place of the one the body names: the session then runs that model, and its model's via is the name the body asked, which a client that offers the choice shows; via is absent when the session runs the name asked. "+
		"Its allow may also name the level the change runs at, empty for the agent's own, in place of the one the body names, and beside a model the route it chose on the way and message_text, its ask for the opening of each later message, which the session keeps; a model without them clears them. "+
		"The model that runs is checked after the authorizer is asked: one no source gives an input window and an output limit is model_unknown, and a gateway that does not answer model_unavailable. "+
		"An allowed change appends session.model_changed {by, old, new}, each {name, via, reasoning, route}, and answers the Session, whose model is the new one; a change to the model and the level the session runs appends nothing. "+
		"A turn already running keeps its model and its level: the change takes effect at the next turn. "+
		"A change of the mode asks the same session.update with approval_mode, current_approval_mode, the mode the session runs, and agent_approval_mode, the mode its agent names and the session started in. "+
		"It appends session.policy_changed {by, old, new}, each {mode}, in the same batch as a change of the model, and the Session's policy.mode is the new one; its lists and thresholds do not change. "+
		"The mode holds from the next step, in the turn that runs: a call decided before keeps its verdict, and a call waiting for a confirmation keeps waiting for the person's answer whichever way the mode moved. "+
		"A subagent runs no looser than its agent's mode or the mode of any agent that started it, and a host with no operating-system sandbox and a person's own computer decide progressive as confirm, which each call's agent.tool_use records as its mode. "+
		"A title is trimmed of surrounding white space, and one that is then empty, longer than %d characters, or holds a control character or a line or paragraph separator is invalid_request. "+
		"A change of the title asks the same session.update with title, the trimmed title, and appends session.title_changed {by, old, new}, the title the session had, empty when it had none, and the one it has, after the other changes of the same body; the Session's title is the new one and its updated_at does not move. "+
		"A change to the title the session has appends nothing, and once a person changed the title the harness names the session no more. "+
		`metadata is a merge: a string sets its key, null deletes it, and a key the body does not name is kept; {} is invalid_request, and the metadata after the merge is held to the rules of a create's. `+
		"A change of the metadata asks the same session.update with metadata, the change as sent, null included, and current_metadata, the value each key it names holds now, a key the session does not hold left out. "+
		"It appends no event: the store writes the metadata, the Session's metadata is the merged one, and a change to what the session holds writes nothing. "+
		"A body that names metadata alone is taken on an idle, a running and an ended session alike; beside model, policy or title it follows their rule, so on an ended session it is conflict and changes nothing. "+
		"An allowed change that changes the metadata is reported to the installation's sink as session.update with the keys it changed and none of their values.", strings.Join(modes, ", "), strings.Join(v1.Efforts, ", "), session.MaxTitleLength),
}

// operation is one route as the document describes it, with shown as
// the example of its bodies. x-topos-actions names the questions the
// route asks the authorizer.
func operation(rt route, shown example, sc *schemas) (yaml.MapSlice, error) {
	op := yaml.MapSlice{{Key: "operationId", Value: rt.op}, {Key: "summary", Value: rt.summary}, {Key: "description", Value: opDescriptions[rt.op]}}
	if len(rt.actions) > 0 {
		op = append(op, yaml.MapItem{Key: "x-topos-actions", Value: rt.actions})
	} else {
		op = append(op, yaml.MapItem{Key: "security", Value: []yaml.MapSlice{}})
	}
	var params []yaml.MapSlice
	for _, m := range pathParam.FindAllStringSubmatch(rt.path, -1) {
		param := yaml.MapSlice{{Key: "name", Value: m[1]}, {Key: "in", Value: "path"}, {Key: "required", Value: true}}
		if d, ok := paramDescriptions[m[1]]; ok {
			param = append(param, yaml.MapItem{Key: "description", Value: d})
		}
		params = append(params, append(param, yaml.MapItem{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}}}))
	}
	params = append(params, queryParams[rt.op]...)
	if shapes[rt.op].list && !ownPaging(rt.op) {
		params = append(params, pageParams...)
	}
	params = append(params, headerParams[rt.op]...)
	if rt.method == http.MethodPost {
		params = append(params, idempotencyParam)
	}
	if len(params) > 0 {
		op = append(op, yaml.MapItem{Key: "parameters", Value: params})
	}
	// A route that reads a body takes one, which the document shows by
	// its example, but for the routes whose body is empty.
	if rt.body > 0 && !emptyBodies[rt.op] {
		v, err := jsonExample(shown.request)
		if err != nil {
			return nil, err
		}
		schema := sc.requestSchema(rt.op)
		media := yaml.MapSlice{{Key: mediaJSON, Value: yaml.MapSlice{{Key: "schema", Value: schema}, {Key: "example", Value: v}}}}
		if shown.manifest != "" {
			media = append(media, yaml.MapItem{Key: mediaYAML, Value: yaml.MapSlice{{Key: "schema", Value: schema}, {Key: "example", Value: shown.manifest}}})
		}
		op = append(op, yaml.MapItem{Key: "requestBody", Value: yaml.MapSlice{{Key: "content", Value: media}}})
	}
	ok := yaml.MapSlice{{Key: "description", Value: http.StatusText(rt.status)}}
	if rt.creates {
		ok = yaml.MapSlice{{Key: "description", Value: answerExisted}}
	}
	if rt.status != http.StatusNoContent {
		content, err := answered(rt.op, shown.response, sc)
		if err != nil {
			return nil, err
		}
		ok = append(ok, yaml.MapItem{Key: "content", Value: content})
	}
	responses := yaml.MapSlice{{Key: strconv.Itoa(rt.status), Value: ok}}
	if rt.creates {
		content, err := answered(rt.op, shown.created, sc)
		if err != nil {
			return nil, err
		}
		responses = append(responses, yaml.MapItem{Key: strconv.Itoa(http.StatusCreated), Value: yaml.MapSlice{{Key: "description", Value: answerCreated}, {Key: "content", Value: content}}})
	}
	if none := streamOver[rt.op]; none != "" {
		responses = append(responses, yaml.MapItem{Key: strconv.Itoa(http.StatusNoContent), Value: yaml.MapSlice{{Key: "description", Value: none}}})
	}
	responses = append(responses, yaml.MapItem{Key: "default", Value: yaml.MapSlice{{Key: "$ref", Value: "#/components/responses/Error"}}})
	return append(op, yaml.MapItem{Key: "responses", Value: responses}), nil
}

// answered is the content of a success answer of op whose body is
// body: JSON with its example as a value, and for the answers of
// another media type a string, its example the text as it is on the
// wire, or a blob's bytes, which have no example.
func answered(op, body string, sc *schemas) (yaml.MapSlice, error) {
	switch media := answerMedia[op]; media {
	case "":
		v, err := jsonExample(body)
		if err != nil {
			return nil, err
		}
		return yaml.MapSlice{{Key: mediaJSON, Value: yaml.MapSlice{{Key: "schema", Value: sc.responseSchema(op)}, {Key: "example", Value: v}}}}, nil
	case mediaBytes:
		return yaml.MapSlice{{Key: media, Value: yaml.MapSlice{{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "format", Value: "binary"}}}}}}, nil
	case mediaStream:
		return yaml.MapSlice{{Key: media, Value: yaml.MapSlice{
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "description", Value: eventStreams[op]}}},
			{Key: "example", Value: body},
		}}}, nil
	default:
		return yaml.MapSlice{{Key: media, Value: yaml.MapSlice{
			{Key: "schema", Value: yaml.MapSlice{{Key: "type", Value: "string"}, {Key: "description", Value: "The document. The example is its first lines."}}},
			{Key: "example", Value: body},
		}}}, nil
	}
}

// jsonExample reads a JSON body as the value the document shows, its
// members in the order the body has them.
func jsonExample(body string) (any, error) {
	if body == "" {
		return nil, errors.New("no example")
	}
	var v any
	if err := yaml.UnmarshalWithOptions([]byte(body), &v, yaml.UseOrderedMap()); err != nil {
		return nil, err
	}
	return v, nil
}

// errorResponses is the one error response every route may answer, with
// the codes each status carries.
func errorResponses(statuses map[int][]string) yaml.MapSlice {
	var ss []int
	for s := range statuses {
		ss = append(ss, s)
	}
	slices.Sort(ss)
	var lines []string
	for _, s := range ss {
		cs := statuses[s]
		slices.Sort(cs)
		lines = append(lines, strconv.Itoa(s)+": "+strings.Join(cs, ", "))
	}
	return yaml.MapSlice{{Key: "Error", Value: yaml.MapSlice{
		{Key: "description", Value: "An error of the table. By status: " + strings.Join(lines, "; ") + "."},
		{Key: "content", Value: yaml.MapSlice{{Key: "application/json", Value: yaml.MapSlice{
			{Key: "schema", Value: yaml.MapSlice{{Key: "$ref", Value: "#/components/schemas/Error"}}},
		}}}},
	}}}
}

// openAPI is GET /openapi.yaml, with this installation's API root as
// its server, so every path of the document joined to it is the address
// a client outside reaches.
func (c *call) openAPI() error {
	b, err := OpenAPI(c.s.rootURL)
	if err != nil {
		return err
	}
	c.w.Header().Set("Content-Type", "application/yaml")
	c.w.WriteHeader(http.StatusOK)
	_, err = c.w.Write(b)
	return err
}
