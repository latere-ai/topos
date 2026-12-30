// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package dir

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// movesOpen is whether a directory moves while a file in it is open.
const movesOpen = false

// patience is how long whenFree waits. A reader has a file open for a
// moment, a virus scanner that looks at a new one for some seconds.
const patience = 5 * time.Second

// whenFree calls do until no other open file is in its way. Windows
// replaces no file that somebody reads, reads none that is being replaced,
// and moves no directory in which a file is open; each is refused as a
// sharing violation or as "Access is denied".
func whenFree[T any](do func() (T, error)) (T, error) {
	pause := time.Millisecond
	for began := time.Now(); ; pause = min(2*pause, 50*time.Millisecond) {
		v, err := do()
		busy := errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
		if !busy || time.Since(began) > patience {
			return v, err
		}
		time.Sleep(pause)
	}
}
