// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package checkpoint takes and restores the per-turn checkpoints of spec
// 034: a git commit of the working directory's tree, written through a
// temporary index so the person's index, HEAD and branches are never
// touched. A checkpointer given a repository to keep its checkpoints at
// pushes each one there when the repository is private, and fetches one
// back by its id (spec 035). Every
// git command runs on the session's machine.
package checkpoint

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"strconv"
	"strings"
	"time"

	"latere.ai/x/topos/machine"
	"latere.ai/x/topos/session"
)

// maxFileBytes is the size past which a file is left out of a checkpoint
// and named in its Topos-Excluded trailer: 100 MiB.
var maxFileBytes = 100 << 20

// excluded are the credential patterns of spec 009, as pathspecs no
// checkpoint takes.
var excluded = []string{
	":(exclude,glob)**/.env", ":(exclude,glob)**/.env.*",
	":(exclude,glob)**/*.pem", ":(exclude,glob)**/*.key", ":(exclude,glob)**/*.p12", ":(exclude,glob)**/*.pfx",
	":(exclude,glob)**/id_rsa*", ":(exclude,glob)**/id_ecdsa*", ":(exclude,glob)**/id_ed25519*",
}

// identity is the author and committer of every checkpoint: the runner's
// bookkeeping, never a person's or the agent's commit.
var identity = map[string]string{
	"GIT_AUTHOR_NAME": "Topos", "GIT_AUTHOR_EMAIL": "checkpoint@topos.invalid",
	"GIT_COMMITTER_NAME": "Topos", "GIT_COMMITTER_EMAIL": "checkpoint@topos.invalid",
}

// ErrNoGit is a machine without git, which keeps no checkpoints.
var ErrNoGit = errors.New("checkpoint: git is not available on the machine")

// ErrNoRepository is a working directory that is not a checkout, with no
// session repository to keep its checkpoints in.
var ErrNoRepository = errors.New("checkpoint: the working directory is not a checkout and no session repository is set")

// ErrNotKept is a checkpoint the repository that keeps a session's
// checkpoints did not give (spec 035).
var ErrNotKept = errors.New("checkpoint: the repository does not give the checkpoint")

// transferTimeout bounds one push or fetch of a checkpoint, as the
// delivery of a repository is bounded: a turn's end waits for the push.
const transferTimeout = 15 * time.Minute

// eventOff is the push option that keeps a push out of Origo's push
// events (Origo spec 008), so a checkpoint fires no trigger subscribed to
// the repository's pushes.
const eventOff = "origo.event=off"

// probeTimeout bounds the read that tells a private repository from one
// a reader with no credential reads; the turn's end waits for it.
const probeTimeout = time.Minute

// askedForCredential is git's account, in the C locale, of a git host
// that answered 401 to a request git had no credential to repeat it
// with: the repository is not read without one.
const askedForCredential = "could not read Username"

// KeptRef is the one ref at the repository that keeps a session's
// checkpoints past its machine: the session's latest checkpoint, from
// which every earlier turn's is reachable along the chain (spec 035).
func KeptRef(sessionID string) string {
	return "refs/topos/checkpoints/" + sessionID + "/latest"
}

// The error codes of spec 034.
const (
	CodeRewindNotIdle = "rewind_not_idle"
	CodeMissing       = "checkpoint_missing"
)

// Checkpointer takes the checkpoints of one working directory.
type Checkpointer struct {
	Machine   machine.Machine
	SessionID string
	AgentID   string
	// Subagent is the thread whose worktree this is; empty is the session's
	// own working directory.
	Subagent string
	// SessionRepo is the bare repository that holds the objects when the
	// working directory is not a checkout.
	SessionRepo string
	// Remote is the URL of the repository that keeps the session's
	// checkpoints past the machine (spec 035): Take pushes each checkpoint
	// of the session's own working directory there under KeptRef while
	// the repository is known private, and Fetch takes a commit from
	// there. Empty keeps them on the machine.
	Remote string
}

// Ref is the ref of a turn's checkpoint.
func (c *Checkpointer) Ref(turn int) string {
	if c.Subagent != "" {
		return fmt.Sprintf("refs/topos/checkpoints/%s/threads/%s/%d", c.SessionID, c.Subagent, turn)
	}
	return fmt.Sprintf("refs/topos/checkpoints/%s/%d", c.SessionID, turn)
}

// git runs a git command in the working directory with env added and
// returns its trimmed output.
func (c *Checkpointer) git(ctx context.Context, env map[string]string, args string) (string, error) {
	out, err := c.output(ctx, env, args)
	return strings.TrimSpace(out), err
}

// output is git with its output as git wrote it.
func (c *Checkpointer) output(ctx context.Context, env map[string]string, args string) (string, error) {
	res, err := c.Machine.Exec(ctx, machine.ExecRequest{Command: "git " + args, Env: env, Timeout: 2 * time.Minute})
	if err != nil {
		return "", fmt.Errorf("checkpoint: git %s: %w", firstWord(args), err)
	}
	if res.ExitCode == 127 {
		return "", ErrNoGit
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("checkpoint: git %s exited %d: %s", firstWord(args), res.ExitCode, strings.TrimSpace(string(res.Output)))
	}
	return string(res.Output), nil
}

func firstWord(s string) string {
	w, _, _ := strings.Cut(s, " ")
	return w
}

// repo returns the environment that points git at the objects: nothing
// in a checkout, the session repository otherwise, created on first use.
func (c *Checkpointer) repo(ctx context.Context) (map[string]string, error) {
	env := maps.Clone(identity)
	if _, err := c.git(ctx, nil, "rev-parse --is-inside-work-tree"); err == nil {
		return env, nil
	} else if errors.Is(err, ErrNoGit) {
		return nil, err
	}
	if c.SessionRepo == "" {
		return nil, ErrNoRepository
	}
	if _, err := c.git(ctx, nil, "init --quiet --bare "+machine.ShellQuote(c.SessionRepo)); err != nil {
		return nil, err
	}
	env["GIT_DIR"] = c.SessionRepo
	env["GIT_WORK_TREE"] = c.Machine.Info().Workdir
	return env, nil
}

// index returns a fresh temporary index file in the spill directory.
func (c *Checkpointer) index() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("checkpoint: temporary index name: %w", err)
	}
	return path.Join(c.Machine.SpillDir(), "checkpoint-"+hex.EncodeToString(b[:])+".index"), nil
}

// Take commits the working directory's tree as the checkpoint of turn,
// chained to previous (empty for the first), and points the turn's ref
// at it. A turn that changed nothing reuses the previous tree. With a
// Remote known private, the session's own checkpoint is then pushed
// there, and names the Remote when the push took; a repository not known
// private, and a push that did not take, keep the checkpoint on the
// machine alone, which is no error of the checkpoint.
func (c *Checkpointer) Take(ctx context.Context, turn int, previous string) (session.CheckpointRef, error) {
	ref := c.Ref(turn)
	commit, _, err := c.commit(ctx, ref, fmt.Sprintf("topos checkpoint %s turn %d", c.SessionID, turn), previous, false)
	if err != nil {
		return session.CheckpointRef{}, err
	}
	cp := session.CheckpointRef{Ref: ref, Commit: commit}
	if c.Remote != "" && c.Subagent == "" && c.keep(ctx, commit) {
		cp.Remote = c.Remote
	}
	return cp, nil
}

// keep pushes commit to Remote as the session's KeptRef, forced, since
// the session's log and not the ref records which commit each turn kept,
// and reports whether the repository took it. Only a repository known
// private gets it: whoever reads the repository reads its checkpoint
// refs, uncommitted files included. The push carries eventOff, and goes
// again without it to a repository that takes no push options.
func (c *Checkpointer) keep(ctx context.Context, commit string) bool {
	env, err := c.repo(ctx)
	if err != nil || Visibility(ctx, c.Machine, c.Remote, env) != session.VisibilityPrivate {
		return false
	}
	target := machine.ShellQuote(c.Remote) + " " + machine.ShellQuote("+"+commit+":"+KeptRef(c.SessionID))
	res, err := c.transfer(ctx, env, "push --quiet --no-verify -o "+eventOff+" "+target)
	if err == nil && res.ExitCode != 0 && strings.Contains(string(res.Output), "push options") {
		res, err = c.transfer(ctx, env, "push --quiet --no-verify "+target)
	}
	return err == nil && res.ExitCode == 0 && !res.TimedOut
}

// Visibility is what the git host answers a read of the repository at url
// with no credential, every one git could send taken away, the git host's
// header, a credential helper and an askpass program alike (specs 035 and
// 101): session.VisibilityPrivate when it asks for one,
// session.VisibilityPublic when it answers, and "" for any other answer
// (a refusal for another reason, a limit, an error, none), and for a
// repository that is not reached over http or https, whose visibility no
// git host reports. env is what the read's environment holds besides.
func Visibility(ctx context.Context, m machine.Machine, url string, env map[string]string) string {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return ""
	}
	read := map[string]string{}
	maps.Copy(read, env)
	maps.Copy(read, map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "", "SSH_ASKPASS": "", "LC_ALL": "C"})
	strip := "-c " + machine.ShellQuote("http."+url+".extraHeader=") + " -c http.extraHeader= -c credential.helper= -c core.askPass="
	res, err := m.Exec(ctx, machine.ExecRequest{Command: "git " + strip + " ls-remote --quiet " + machine.ShellQuote(url) + " HEAD", Env: read, Timeout: probeTimeout})
	switch {
	case err != nil || res.TimedOut:
		return ""
	case res.ExitCode == 0:
		return session.VisibilityPublic
	case strings.Contains(string(res.Output), askedForCredential):
		return session.VisibilityPrivate
	}
	return ""
}

// transfer runs a git command that reaches the Remote, with env, the
// repository's from repo: under transferTimeout, and with git's prompt
// for a credential off, so a machine with none for the repository fails
// at once.
func (c *Checkpointer) transfer(ctx context.Context, env map[string]string, args string) (machine.ExecResult, error) {
	env = maps.Clone(env)
	env["GIT_TERMINAL_PROMPT"] = "0"
	return c.Machine.Exec(ctx, machine.ExecRequest{Command: "git " + args, Env: env, Timeout: transferTimeout})
}

// Fetch brings commit, a checkpoint the session sessionID kept at Remote,
// into this working directory's repository: by its id, or, from a
// repository that serves no object by its id, through the session's
// KeptRef, from which the commit is had when it is reachable. A commit
// neither fetch gives is ErrNotKept, with git's account of each.
func (c *Checkpointer) Fetch(ctx context.Context, commit, sessionID string) error {
	if c.Remote == "" {
		return fmt.Errorf("%w: no repository keeps the checkpoints", ErrNotKept)
	}
	env, err := c.repo(ctx)
	if err != nil {
		return err
	}
	var why []string
	for _, want := range []string{commit, KeptRef(sessionID)} {
		res, err := c.transfer(ctx, env, "fetch --quiet --no-tags "+machine.ShellQuote(c.Remote)+" "+machine.ShellQuote(want))
		switch {
		case err != nil:
			return fmt.Errorf("checkpoint: git fetch: %w", err)
		case res.TimedOut:
			why = append(why, "fetch "+want+": timed out after "+transferTimeout.String())
			continue
		case res.ExitCode != 0:
			why = append(why, "fetch "+want+": "+firstLine(string(res.Output)))
			continue
		}
		if have, err := c.exists(ctx, env, commit); err != nil || have {
			return err
		}
		why = append(why, want+" does not reach it")
	}
	return fmt.Errorf("%w: %s from %s: %s", ErrNotKept, commit, c.Remote, strings.Join(why, "; "))
}

// firstLine is the first non-empty line of git's output, or a note that
// it said nothing.
func firstLine(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "git said nothing"
}

// Save checkpoints the working directory before a rewind replaces it,
// under refs/topos/checkpoints/<session>/saved/<n>. When the tree is the
// previous checkpoint's, it records nothing and reports false: the state
// is already kept.
func (c *Checkpointer) Save(ctx context.Context, n int, previous string) (session.CheckpointRef, bool, error) {
	ref := fmt.Sprintf("refs/topos/checkpoints/%s/saved/%d", c.SessionID, n)
	commit, made, err := c.commit(ctx, ref, fmt.Sprintf("topos checkpoint %s before rewind %d", c.SessionID, n), previous, true)
	if err != nil || !made {
		return session.CheckpointRef{}, false, err
	}
	return session.CheckpointRef{Ref: ref, Commit: commit}, true, nil
}

// commit writes the working directory's tree through a temporary index
// and commits it under ref. With skipSame, a tree equal to previous's is
// not committed.
func (c *Checkpointer) commit(ctx context.Context, ref, subject, previous string, skipSame bool) (_ string, _ bool, err error) {
	env, err := c.repo(ctx)
	if err != nil {
		return "", false, err
	}
	idx, err := c.index()
	if err != nil {
		return "", false, err
	}
	env["GIT_INDEX_FILE"] = idx
	defer func() {
		if rerr := c.Machine.Remove(context.WithoutCancel(ctx), idx); rerr != nil && err == nil && !errors.Is(rerr, fs.ErrNotExist) {
			err = rerr
		}
	}()
	big, err := c.large(ctx)
	if err != nil {
		return "", false, err
	}
	specs := append([]string{"."}, excluded...)
	for _, b := range big {
		specs = append(specs, ":(exclude,literal)"+b)
	}
	quoted := make([]string, len(specs))
	for i, s := range specs {
		quoted[i] = machine.ShellQuote(s)
	}
	if _, err := c.git(ctx, env, "add -A -- "+strings.Join(quoted, " ")); err != nil {
		return "", false, err
	}
	tree, err := c.git(ctx, env, "write-tree")
	if err != nil {
		return "", false, err
	}
	if skipSame && previous != "" {
		if prev, err := c.git(ctx, env, "rev-parse "+previous+"^{tree}"); err == nil && prev == tree {
			return previous, false, nil
		}
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s\n\nTopos-Session: %s\nTopos-Agent: %s", subject, c.SessionID, c.AgentID)
	for _, b := range big {
		msg.WriteString("\nTopos-Excluded: " + b)
	}
	args := "commit-tree " + tree + " -m " + machine.ShellQuote(msg.String())
	if previous != "" {
		args += " -p " + previous
	}
	commit, err := c.git(ctx, env, args)
	if err != nil {
		return "", false, err
	}
	if _, err := c.git(ctx, env, "update-ref "+ref+" "+commit); err != nil {
		return "", false, err
	}
	return commit, true, nil
}

// large lists the files git would take that pass maxFileBytes.
func (c *Checkpointer) large(ctx context.Context) ([]string, error) {
	res, err := c.Machine.Exec(ctx, machine.ExecRequest{
		Command: "find . -type f -size +" + strconv.Itoa(maxFileBytes/1024) + "k -not -path './.git/*' 2>/dev/null",
		Timeout: time.Minute,
	})
	if err != nil {
		return nil, fmt.Errorf("checkpoint: find large files: %w", err)
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(res.Output)), "\n") {
		if line = strings.TrimPrefix(line, "./"); line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// Has reports whether the checkpoints of this working directory hold
// commit. A machine without git, or a directory with no repository to
// hold checkpoints, holds none and answers that error.
func (c *Checkpointer) Has(ctx context.Context, commit string) (bool, error) {
	env, err := c.repo(ctx)
	if err != nil {
		return false, err
	}
	return c.exists(ctx, env, commit)
}

// exists reports whether the repository env points at holds commit.
func (c *Checkpointer) exists(ctx context.Context, env map[string]string, commit string) (bool, error) {
	res, err := c.Machine.Exec(ctx, machine.ExecRequest{Command: "git cat-file -e " + machine.ShellQuote(commit+"^{commit}"), Env: env, Timeout: time.Minute})
	if err != nil {
		return false, fmt.Errorf("checkpoint: git cat-file: %w", err)
	}
	return res.ExitCode == 0, nil
}

// Adopt records commit, a checkpoint another session took, as this
// working directory's checkpoint of turn, as a fork does with the turn it
// forks at (spec 017). The commit is taken from this directory's own
// repository, or else fetched from the bare repository from, the other
// session's, by its ref there. It reports false, recording nothing, when
// neither holds the commit.
func (c *Checkpointer) Adopt(ctx context.Context, turn int, commit, from, ref string) (session.CheckpointRef, bool, error) {
	env, err := c.repo(ctx)
	if err != nil {
		return session.CheckpointRef{}, false, err
	}
	have, err := c.exists(ctx, env, commit)
	if err != nil {
		return session.CheckpointRef{}, false, err
	}
	if !have && from != "" {
		if there, err := c.exists(ctx, map[string]string{"GIT_DIR": from}, commit); err != nil || !there {
			return session.CheckpointRef{}, false, err
		}
		if _, err := c.git(ctx, env, "fetch --no-tags --quiet "+machine.ShellQuote(from)+" "+machine.ShellQuote(ref)); err != nil {
			return session.CheckpointRef{}, false, err
		}
		// The ref may have moved past the commit since; then the commit
		// is not had.
		if have, err = c.exists(ctx, env, commit); err != nil {
			return session.CheckpointRef{}, false, err
		}
	}
	if !have {
		return session.CheckpointRef{}, false, nil
	}
	own := c.Ref(turn)
	if _, err := c.git(ctx, env, "update-ref "+own+" "+commit); err != nil {
		return session.CheckpointRef{}, false, err
	}
	return session.CheckpointRef{Ref: own, Commit: commit}, true, nil
}

// Restore makes the working directory hold the files of commit: files
// the commit lacks that the saved state had are removed, the commit's
// files are written, and ignored and deny-listed files are untouched
// because neither tree holds them.
func (c *Checkpointer) Restore(ctx context.Context, commit, saved string) (err error) {
	env, err := c.repo(ctx)
	if err != nil {
		return err
	}
	if _, err := c.git(ctx, env, "cat-file -e "+commit+"^{commit}"); err != nil {
		return fmt.Errorf("%s: %w", CodeMissing, err)
	}
	if saved != "" {
		// The names are relative to the working directory, which may be
		// below the repository's top, and end in a NUL, without which git
		// quotes a name that is not ASCII.
		gone, err := c.output(ctx, env, "diff -z --relative --name-only --no-renames --diff-filter=D "+saved+" "+commit)
		if err != nil {
			return err
		}
		for p := range strings.SplitSeq(gone, "\x00") {
			if p == "" {
				continue
			}
			if err := c.Machine.Remove(ctx, path.Join(c.Machine.Info().Workdir, p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("checkpoint: remove %s: %w", p, err)
			}
		}
	}
	idx, err := c.index()
	if err != nil {
		return err
	}
	env["GIT_INDEX_FILE"] = idx
	defer func() {
		if rerr := c.Machine.Remove(context.WithoutCancel(ctx), idx); rerr != nil && err == nil && !errors.Is(rerr, fs.ErrNotExist) {
			err = rerr
		}
	}()
	if _, err := c.git(ctx, env, "read-tree "+commit); err != nil {
		return err
	}
	_, err = c.git(ctx, env, "checkout-index -a -f")
	return err
}
