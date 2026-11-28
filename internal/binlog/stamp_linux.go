//go:build linux

// Package binlog provides module-level functionality for binlog.
// input: Linux file stat metadata
// output: file change time and device/inode identity
// pos: Linux file stamps for segment caches and the sealed resume index
// note: if this file changes, update this header and module README.md.
package binlog

import (
	"os"
	"syscall"
)

func changeTime(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ctim.Sec*1e9 + st.Ctim.Nsec
	}
	return 0
}

func resumeFileID(info os.FileInfo) (dev, ino uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), st.Ino
	}
	return 0, 0
}
