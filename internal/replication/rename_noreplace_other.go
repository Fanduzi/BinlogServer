//go:build !linux

package replication

func renameNoReplaceOS(string, string) error { return errNoReplaceUnsupported }
