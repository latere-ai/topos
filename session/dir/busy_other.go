// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package dir

// movesOpen is whether a directory moves while a file in it is open.
const movesOpen = true

// whenFree calls do. Here a file is replaced and read at any time.
func whenFree[T any](do func() (T, error)) (T, error) { return do() }
