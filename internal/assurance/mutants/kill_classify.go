//go:build ignore

package main

import (
	"path/filepath"
	"strings"
)

// classifyMutantFailure separates real test kills and compile errors in the
// mutated source file from environmental failures (disk full, link failure,
// missing toolchain, timeout before any test runs). Only genuine compile errors
// citing the mutated file count as "killed" by "build".
func classifyMutantFailure(log, mutatedFile string) (status, detail string) {
	if name := failedTests(log); name != "" {
		return "killed", name
	}
	if isMutantCompileError(log, mutatedFile) {
		return "killed", "build"
	}
	return "error", summarizeMutantError(log)
}

func isMutantCompileError(log, mutatedFile string) bool {
	if !strings.Contains(log, "[build failed]") {
		return false
	}
	base := filepath.Base(mutatedFile)
	if base == "" {
		return false
	}
	needle := base + ":"
	for _, line := range strings.Split(log, "\n") {
		idx := strings.Index(line, needle)
		if idx < 0 {
			continue
		}
		if idx > 0 && line[idx-1] != '/' && line[idx-1] != '\\' && line[idx-1] != ' ' && line[idx-1] != '\t' {
			continue
		}
		rest := line[idx+len(needle):]
		digits := 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			digits++
		}
		if digits > 0 && digits < len(rest) && rest[digits] == ':' {
			return true
		}
	}
	return false
}

func summarizeMutantError(log string) string {
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "?") || strings.HasPrefix(line, "ok\t") {
			continue
		}
		if len(line) > 120 {
			return line[:120]
		}
		return line
	}
	return "non-zero exit without test or compile failure"
}
