//go:build windows

// Package disk reads the free space of a filesystem.
package disk

import "golang.org/x/sys/windows"

// Free returns the bytes available to this user on the volume that
// holds dir.
func Free(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, nil, nil); err != nil {
		return 0, err
	}
	return int64(free), nil
}
