// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package machine

import (
	"bytes"
	"errors"
	"io"
	"os"
	"runtime"
	"testing"
	"time"
)

// pipe is a Pipe and the write end a process holds, closed when the test
// ends.
func pipe(t *testing.T) (*Pipe, *os.File) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a pipe takes no deadline here")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &Pipe{File: r}
	t.Cleanup(func() {
		if err := errors.Join(p.Close(), w.Close()); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	return p, w
}

// TestAPipeHeldOpenEndsAfterTheShell: once the shell has exited, a pipe
// another process holds open gives all the shell wrote, to a reader slower
// than the grace too, and then ends.
func TestAPipeHeldOpenEndsAfterTheShell(t *testing.T) {
	p, w := pipe(t)
	wrote := bytes.Repeat([]byte("line\n"), 2000)
	if _, err := w.Write(wrote); err != nil {
		t.Fatal(err)
	}
	if err := p.Exited(); err != nil {
		t.Fatal(err)
	}
	var got []byte
	buf := make([]byte, 6000)
	n, err := io.ReadFull(p, buf)
	got = append(got, buf[:n]...)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(DrainGrace + 50*time.Millisecond)
	start := time.Now()
	rest, err := io.ReadAll(p)
	if err != nil {
		t.Fatal(err)
	}
	if got = append(got, rest...); !bytes.Equal(got, wrote) {
		t.Fatalf("%d bytes of %d", len(got), len(wrote))
	}
	if took := time.Since(start); took > 20*DrainGrace {
		t.Fatalf("the pipe ended after %s", took)
	}
	if n, err := p.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("a read past the end: %d, %v", n, err)
	}
}

// TestTheShellsExitWakesAWaitingRead: a read that waits as the shell exits
// takes what comes within the grace, and a process that never stops
// writing ends the pipe too.
func TestTheShellsExitWakesAWaitingRead(t *testing.T) {
	p, w := pipe(t)
	read := make(chan string, 1)
	go func() {
		b := make([]byte, 16)
		n, err := p.Read(b)
		if err != nil {
			read <- err.Error()
			return
		}
		read <- string(b[:n])
	}()
	time.Sleep(20 * time.Millisecond)
	if err := p.Exited(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := w.Write([]byte("late")); err != nil {
		t.Fatal(err)
	}
	if got := <-read; got != "late" {
		t.Fatalf("the waiting read got %q", got)
	}
	go func() {
		for {
			if _, err := w.Write([]byte("more\n")); err != nil {
				return
			}
		}
	}()
	if _, err := io.Copy(io.Discard, p); err != nil {
		t.Fatal(err)
	}
}

// TestAPipeReadToItsEnd: a pipe nobody holds ends as any pipe does, and
// the shell's exit after its reader closed it is no error; a pipe that
// cannot be read says so.
func TestAPipeReadToItsEnd(t *testing.T) {
	p, w := pipe(t)
	if _, err := w.Write([]byte("all")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(p); err != nil || string(b) != "all" {
		t.Fatalf("%q, %v", b, err)
	}
	if err := p.Exited(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Exited(); err != nil {
		t.Fatalf("the shell's exit after the close: %v", err)
	}
	if _, err := p.Read(make([]byte, 1)); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("a read of a closed pipe: %v", err)
	}
}
