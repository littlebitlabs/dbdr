//go:build !windows

package resume

import (
	"os"

	"golang.org/x/sys/unix"
)

// lockFile takes the lock of f, or fails at once if another process has
// it. The system gives it back when the process ends, however it ends.
func lockFile(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
