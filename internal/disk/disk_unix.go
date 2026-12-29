//go:build !windows

// Package disk reads the free space of a filesystem.
package disk

import "golang.org/x/sys/unix"

// Free returns the bytes available to this user on the filesystem
// that holds dir.
func Free(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
