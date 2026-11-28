//go:build !unix

package app

// DataDirLockName is the lock file a standalone process holds in data_dir.
const DataDirLockName = ".tasks.lock"

func lockDataDir(string) (func(), error) { return func() {}, nil }
