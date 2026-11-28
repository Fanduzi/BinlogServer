//go:build darwin

// Package binlog provides module-level functionality for binlog.
// input: Darwin file stat metadata
// output: file change time and device/inode identity
// pos: Darwin file stamps for segment caches and the sealed resume index
// note: if this file changes, update this header and module README.md.
package binlog

import (
	"os"
	"syscall"
)

func changeTime(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctimespec.Sec*1e9 + st.Ctimespec.Nsec
	}
	return 0
}

func resumeFileID(info os.FileInfo) (dev, ino uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), st.Ino
	}
	return 0, 0
}
