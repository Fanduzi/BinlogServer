//go:build linux

package binlog

import (
	"os"
	"syscall"
)

// syncData flushes file data blocks (and size metadata when extended) via
// fdatasync(2) on Linux, avoiding unnecessary inode mtime/atime journal writes
// on every group-commit batch. Non-*os.File test doubles fall back to Sync().
func syncData(f syncFile) error {
	if osFile, ok := f.(*os.File); ok {
		return syscall.Fdatasync(int(osFile.Fd()))
	}
	return f.Sync()
}
