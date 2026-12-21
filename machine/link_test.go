// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package machine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestWriteTarget: a path leads to the file its symbolic links name, a
// part that does not exist yet stays as it is, and a link that is
// absolute, leads out of the root or names itself is refused.
func TestWriteTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]string{
		"file": "a/b/f.txt", "dir": "a/b", "a/up": "../a/b/f.txt", "a/b/top": "../../file", "chain": "dir/../up",
		"out": "../elsewhere", "abs": filepath.Join(dir, "a"), "loop": "loop",
	} {
		if err := os.Symlink(filepath.FromSlash(link), filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for in, want := range map[string]string{
		"plain.txt": "plain.txt", "new/x.txt": "new/x.txt", "file": "a/b/f.txt", "dir/x.txt": "a/b/x.txt",
		"a/up": "a/b/f.txt", "a/b/top": "a/b/f.txt", "chain": "a/b/f.txt", "out": "", "out/x": "", "abs": "", "abs/x": "",
	} {
		got, err := WriteTarget(r, in)
		if got != want || (want == "") != errors.Is(err, ErrOutside) {
			t.Errorf("WriteTarget(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	if got, err := WriteTarget(r, "loop"); err == nil {
		t.Errorf("a link to itself leads to %q", got)
	}
}
