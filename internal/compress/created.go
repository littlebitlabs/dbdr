package compress

import (
	"errors"
	"fmt"
	"os"

	"github.com/littlebitlabs/dbdr/internal/store"
)

// Created records the files a dump creates, so that a dump which fails
// part-way can remove all of them. A partial artifact is worse than none:
// a zip with a valid central directory, or a .dbdata file that ends
// cleanly, looks complete, and `dbdr restore` would load it without
// complaint (bug 0001). The zero value is ready to use.
type Created struct {
	paths []string
}

// Add records path as created by this dump.
func (c *Created) Add(path string) { c.paths = append(c.paths, path) }

// Paths returns the recorded paths, in the order they were added.
func (c *Created) Paths() []string { return c.paths }

// RemoveAll deletes every recorded path. A path that no longer exists is
// not an error. Callers must close their writers first (Windows will not
// delete an open file).
func (c *Created) RemoveAll() error {
	var errs []error
	for _, p := range c.paths {
		if err := store.Remove(p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CreatePrivate creates path, or truncates it if it exists, readable and
// writable by its owner only (0600), whatever the umask. A dump holds
// every row of a database without the database's own access controls, so
// it must not be readable by other local users (bug 0008).
//
// O_TRUNC keeps an existing file's old mode, so the mode is also set
// explicitly: a file that was once world-readable doesn't stay that way.
// If it can't be set, nothing is written into a file that couldn't be
// protected. (On Windows the mode only controls the read-only bit, so
// this has no effect there.)
func CreatePrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("restrict permissions on %s: %w", path, err)
	}
	return f, nil
}
