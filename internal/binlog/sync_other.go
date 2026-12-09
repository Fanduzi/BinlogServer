//go:build !linux

package binlog

// syncData flushes file data via f.Sync() on platforms without Linux fdatasync(2).
func syncData(f syncFile) error {
	return f.Sync()
}
