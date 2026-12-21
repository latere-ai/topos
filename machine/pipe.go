// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package machine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// DrainGrace is how long a pipe is still waited on, in all, once the
// shell that wrote to it has exited.
const DrainGrace = 500 * time.Millisecond

// Pipe is the read end of a pipe a command's shell writes to: its output,
// or the final directory it reports. A process the shell started keeps
// the write end open, and one that left the command's process group, as a
// daemon does, outlives the group's end. So once the shell has exited, a
// read takes what the pipe holds and what still comes within DrainGrace,
// and then ends, whoever holds the write end. File is read by one
// goroutine at a time.
type Pipe struct {
	File *os.File

	// mu holds the deadline of a read against the one Exited sets.
	mu     sync.Mutex
	exited bool
	closed bool
	// waited is the time the reads after the shell's exit took. Time a
	// slow reader spends between them is not counted, so it loses nothing
	// the shell wrote.
	waited time.Duration
}

// Exited ends the wait for more than DrainGrace: the command's shell has
// exited. On a platform whose pipes take no deadline the pipe is read to
// its end, and a pipe read to its end and closed has nothing to end.
func (p *Pipe) Exited() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	// A read that waits on the pipe returns and starts over under the
	// grace.
	err := p.File.SetReadDeadline(time.Now())
	if errors.Is(err, os.ErrNoDeadline) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("machine: end the wait for the command's output: %w", err)
	}
	p.exited = true
	return nil
}

// Read reads the pipe, to its end or to the end of the grace.
func (p *Pipe) Read(b []byte) (int, error) {
	for {
		began, after, err := p.begin()
		if err != nil {
			return 0, err
		}
		n, err := p.File.Read(b)
		if !after {
			if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) && p.hasExited() {
				continue
			}
			return n, err
		}
		// Every read counts for a moment at least, so a process that never
		// stops writing ends the pipe too.
		p.waited += max(time.Since(began), time.Millisecond)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = io.EOF
		}
		return n, err
	}
}

// begin starts a read: when, and whether the shell has exited, with the
// deadline of what is left of the grace then, and io.EOF once none is.
func (p *Pipe) begin() (began time.Time, after bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	began = time.Now()
	if !p.exited {
		return began, false, nil
	}
	if p.waited >= DrainGrace {
		return began, true, io.EOF
	}
	if err := p.File.SetReadDeadline(began.Add(DrainGrace - p.waited)); err != nil {
		return began, true, fmt.Errorf("machine: bound the wait for the command's output: %w", err)
	}
	return began, true, nil
}

func (p *Pipe) hasExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

// Close closes the read end.
func (p *Pipe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return p.File.Close()
}
