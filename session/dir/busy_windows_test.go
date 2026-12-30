// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package dir

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A header is replaced as soon as its reader is done, and read as soon as
// it is replaced.
func TestReplacesAFileThatIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	if err := writeFileAtomic(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	time.AfterFunc(100*time.Millisecond, func() { closed <- f.Close() })
	if err := writeFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if b, err := readFile(path); err != nil || string(b) != "new" {
		t.Fatalf("read %q, %v", b, err)
	}
}
