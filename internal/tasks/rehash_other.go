//go:build !linux

package tasks

import "os"

func setIdleIOPriority() {}

func dropPageCache(*os.File) {}
