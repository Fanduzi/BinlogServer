//go:build !linux && !darwin

package binlog

import "os"

func changeTime(os.FileInfo) int64 { return 0 }

func resumeFileID(os.FileInfo) (dev, ino uint64) { return 0, 0 }
