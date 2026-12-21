// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package machine

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestGrepPassesOverNamedPipes: a named pipe nothing writes to, under its
// own name, behind a symbolic link or as a .gitignore, does not hold a
// search, and a link to a regular file is still read.
func TestGrepPassesOverNamedPipes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	pipes := []string{filepath.Join(dir, "pipe"), filepath.Join(dir, "sub", ".gitignore")}
	for _, p := range pipes {
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"to-pipe": "pipe", "to-text": "a.txt"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	type answer struct {
		res SearchResult
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := SearchFS(t.Context(), DenyList{}.FS(r.FS(), dir), "/w", ".", SearchRequest{Kind: SearchGrep, Pattern: "needle"})
		got <- answer{res, err}
	}()
	select {
	case a := <-got:
		if want := []string{"/w/a.txt", "/w/to-text"}; a.err != nil || !slices.Equal(a.res.Lines, want) {
			t.Fatalf("%v, %v, want %v", a.res.Lines, a.err, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the search waits for a writer of a named pipe")
	}
}
