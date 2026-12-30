// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"strings"

	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/memory"
	"latere.ai/x/topos/models"
	"latere.ai/x/topos/prompts"
)

// Names of the built-in tools, in the order of spec 008's table.
const (
	NameRead     = "read"
	NameWrite    = "write"
	NameEdit     = "edit"
	NameBash     = "bash"
	NameGrep     = "grep"
	NameGlob     = "glob"
	NameWebFetch = "web_fetch"
	NameTodo     = "todo"
)

// Builtins returns the built-in set of spec 008, in the order of its
// table: read, write, edit, bash, grep, glob, web_fetch, todo.
func Builtins() []Tool {
	return []Tool{
		readTool(), writeTool(), editTool(), bashTool(),
		grepTool(), globTool(), webFetchTool(), todoTool(),
	}
}

// builtin is one built-in tool: its definition, its properties, and the
// function that runs a call of it.
type builtin struct {
	def   Definition
	props Properties
	run   func(ctx context.Context, b *builtin, c Call) (Result, error)
}

func (b *builtin) Definition() Definition { return b.def }

func (b *builtin) Properties() Properties { return b.props }

func (b *builtin) Run(ctx context.Context, c Call) (Result, error) { return b.run(ctx, b, c) }

// pathTool is a built-in whose input names the one path it acts on as
// path (Pather): read, write, edit, glob and grep.
type pathTool struct{ *builtin }

// Paths answers the call's path as its input writes it, "" for one that
// names none, which acts in the working directory; an input that does not
// decode names none.
func (t pathTool) Paths(input jsontext.Value) []string {
	var in struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(input, &in, models.FromProvider) != nil {
		return []string{""}
	}
	return []string{in.Path}
}

func newBuiltin(name, description, schema string, props Properties, run func(context.Context, *builtin, Call) (Result, error)) *builtin {
	return &builtin{
		def:   Definition{Name: name, Description: description, InputSchema: jsontext.Value(schema)},
		props: props,
		run:   run,
	}
}

// decode reads a call's input into v. The registry validated it against
// the schema, so a failure here is an input that bypassed validation,
// answered as invalid input all the same.
func (b *builtin) decode(c Call, v any) *Result {
	in := c.Input
	if len(strings.TrimSpace(string(in))) == 0 {
		in = jsontext.Value("{}")
	}
	err := json.Unmarshal(in, v, models.FromProvider)
	if err != nil {
		problem := "/: not valid input"
		if se, ok := errors.AsType[*json.SemanticError](err); ok && se.GoType != nil && in.IsValid(models.FromProvider) {
			at := string(se.JSONPointer)
			if at == "" {
				at = "/"
			}
			got := kindName(se.JSONKind)
			if want := jsonKind(se.GoType); se.JSONKind == '0' && (want == "integer" || want == "number") {
				if num, ok := numberAt(in, se.ByteOffset); ok {
					got += " " + num
				}
			}
			problem = fmt.Sprintf("%s: expected %s, got %s", at, jsonKind(se.GoType), got)
		}
		res := Text(OutcomeInvalidInput, invalidInput(b.def.Name, problem))
		return &res
	}
	return nil
}

// numberAt is the number that starts at offset in input, as it was written.
func numberAt(input []byte, offset int64) (string, bool) {
	if offset < 0 || offset >= int64(len(input)) {
		return "", false
	}
	v, err := jsontext.NewDecoder(bytes.NewReader(input[offset:])).ReadValue()
	if err != nil {
		return "", false
	}
	return string(v), true
}

// kindName names the JSON type of a value by its first byte.
func kindName(k jsontext.Kind) string {
	switch k {
	case '"':
		return "string"
	case '0':
		return "number"
	case 't', 'f':
		return "boolean"
	case '[':
		return "array"
	case '{':
		return "object"
	case 'n':
		return "null"
	}
	return "value"
}

// jsonKind names a Go type by the JSON type that decodes into it.
func jsonKind(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.String:
		return "string"
	}
	return "object"
}

// result caps text at the tool's output limit and returns the result,
// with the spill file when the text went past it.
func (b *builtin) result(ctx context.Context, c Call, outcome, text string, meta *Meta) (Result, error) {
	capped, spill, err := Cap(ctx, c.Machine, c.ID, text, b.props.OutputLimit)
	if err != nil {
		return Result{}, err
	}
	res := Text(outcome, capped)
	res.Meta, res.Spill = meta, spill
	return res, nil
}

// fail answers a machine error on p. An error the harness acts on
// returns as a Go error; every other error is a result the model can
// act on, and a files store's refusal of a memory call carries its name
// in the meta as refusal (spec 093).
func (b *builtin) fail(ctx context.Context, c Call, p string, err error) (Result, error) {
	if harnessError(err) {
		return Result{}, err
	}
	var meta *Meta
	if r, ok := errors.AsType[*memory.Refusal](err); ok {
		meta = &Meta{Refusal: r.Name()}
	}
	return b.result(ctx, c, OutcomeError, pathError(p, err), meta)
}

// harnessError reports whether a machine error is the harness's to act
// on rather than the model's: a released machine, a failure of the
// harness, and a core's refusal for spend, which stops the turn with
// budget (spec 007).
func harnessError(err error) bool {
	if errors.Is(err, machine.ErrReleased) {
		return true
	}
	_, spent := models.SpendRefused(err)
	return spent
}

// pathError is the model's sentence for a machine error on p, a memory
// machine's own errors among them (spec 093).
func pathError(p string, err error) string {
	if text, ok := memoryError(p, err); ok {
		return text
	}
	switch {
	case errors.Is(err, machine.ErrOutside):
		return prompts.Render(prompts.FileOutside, prompts.Data{"Path": p})
	case errors.Is(err, machine.ErrDenied):
		return prompts.Render(prompts.FileDenied, prompts.Data{"Path": p})
	case errors.Is(err, fs.ErrNotExist):
		return prompts.Render(prompts.FileNotFound, prompts.Data{"Path": p})
	case errors.Is(err, fs.ErrPermission):
		return prompts.Render(prompts.FilePermission, prompts.Data{"Path": p})
	}
	return prompts.Render(prompts.FileError, prompts.Data{"Path": p, "Error": err.Error()})
}

// memoryError is the model's sentence for an error of a memory machine
// on p (spec 093), false for any other error: a write refused for a
// change since the read is the current-content rule's changed text.
func memoryError(p string, err error) (string, bool) {
	if errors.Is(err, memory.ErrChanged) {
		return changedText(p), true
	}
	if r, ok := errors.AsType[*memory.ReadOnly](err); ok {
		return prompts.Render(prompts.MemoryReadOnly, prompts.Data{"Path": p, "Folder": r.Folder}), true
	}
	if r, ok := errors.AsType[*memory.Refusal](err); ok {
		return prompts.Render(prompts.MemoryRefused, prompts.Data{"Path": p, "Message": strings.TrimSpace(r.Message), "Detail": strings.TrimSpace(r.Detail)}), true
	}
	if u, ok := errors.AsType[*memory.Unreachable](err); ok {
		return prompts.Render(prompts.MemoryUnreachable, prompts.Data{"Detail": strings.TrimSuffix(u.Detail, ".")}), true
	}
	if t, ok := errors.AsType[*memory.TooLarge](err); ok {
		return prompts.Render(prompts.MemoryTooLarge, prompts.Data{"Path": p, "Size": t.Size, "Max": memory.MaxFileBytes}), true
	}
	return "", false
}

// memoryFailure reports whether err is an error of a memory machine,
// which a search says as the file tools say it.
func memoryFailure(err error) bool {
	_, ok := memoryError("", err)
	return ok
}

// resolve makes p a clean absolute machine path: a relative path resolves
// against the machine's working directory, an absolute one is kept. On a
// Windows machine one file has several spellings, C:\a, C:/a and the /c/a
// that a shell there prints, and all of them become C:/a.
func resolve(m machine.Machine, p string) string {
	workdir := m.Info().Workdir
	if onDrive(workdir) {
		workdir, p = strings.ReplaceAll(workdir, `\`, "/"), strings.ReplaceAll(p, `\`, "/")
		if len(p) >= 2 && p[0] == '/' && isLetter(p[1]) && (len(p) == 2 || p[2] == '/') {
			p = p[1:2] + ":/" + p[2:]
		}
		if onDrive(p) {
			return strings.ToUpper(p[:1]) + ":" + path.Clean(p[2:])
		}
	}
	if !path.IsAbs(p) {
		p = path.Join(workdir, p)
	}
	return path.Clean(p)
}

// onDrive reports whether p is an absolute path of Windows, C:\ or C:/.
func onDrive(p string) bool {
	return len(p) >= 3 && isLetter(p[0]) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isLetter(c byte) bool { return 'a' <= c|0x20 && c|0x20 <= 'z' }

// digest is the hex SHA-256 of b, the hash the current-content rule
// compares.
func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// changedText is the refusal of the current-content rule.
func changedText(p string) string {
	return prompts.Render(prompts.FileChanged, prompts.Data{"Path": p})
}
