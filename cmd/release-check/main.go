// Package main is the release-prep gate: release-check [-published=auto|gh|off] vX.Y.Z [git-ref].
package main

import (
	"os"

	"binlog_server/internal/releaseprep"
)

func main() { os.Exit(releaseprep.Main(os.Args[1:], ".", os.Stdout, os.Stderr)) }
