// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package machine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// maxLinks is how many symbolic links one path may lead through.
const maxLinks = 40

// WriteTarget is the path in r that a write to rel changes: rel with
// every symbolic link in it followed, so a write that renames a new file
// into place changes the file a link names and keeps the link. A part
// that does not exist yet is kept as it is written. A link that is
// absolute or leads out of r is refused with ErrOutside, as os.Root
// refuses to open one.
func WriteTarget(r *os.Root, rel string) (string, error) {
	done, links := ".", 0
	rest := strings.Split(path.Clean(rel), "/")
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		if part == "." {
			continue
		}
		if part == ".." {
			if done == "." {
				return "", fmt.Errorf("%w: %s", ErrOutside, rel)
			}
			done = path.Dir(done)
			continue
		}
		next := path.Join(done, part)
		fi, err := r.Lstat(next)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			done = next
			continue
		}
		if links++; links > maxLinks {
			return "", fmt.Errorf("machine: %s leads through more than %d symbolic links", rel, maxLinks)
		}
		link, err := r.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(link) {
			return "", fmt.Errorf("%w: %s", ErrOutside, rel)
		}
		rest = append(strings.Split(filepath.ToSlash(link), "/"), rest...)
	}
	return done, nil
}
