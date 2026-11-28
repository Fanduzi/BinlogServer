//go:build !linux && !darwin

// Package binlog provides module-level functionality for binlog.
// input: file stat metadata on platforms without a supported identity/change stamp
// output: zero change time and identity, disabling the sealed resume index
// pos: portable fallback for segment stamps
// note: if this file changes, update this header and module README.md.
package binlog

import "os"

func changeTime(os.FileInfo) int64 { return 0 }

func resumeFileID(os.FileInfo) (dev, ino uint64) { return 0, 0 }
