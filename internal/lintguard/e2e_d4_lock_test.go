package lintguard

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestE2ED4QuickProfileCoverageLocked guarantees that mysql84 (and mysql57
// restore verification) cannot be silently dropped from the quick E2E profile
// run by every PR in CI.
func TestE2ED4QuickProfileCoverageLocked(t *testing.T) {
	root := repoRoot(t)

	runSuite := mustReadFile(t, filepath.Join(root, "scripts/e2e/run-suite.sh"))
	quickRe := regexp.MustCompile(`(?s)quick\)\s*\n\s*echo "([^"]+)"`)
	match := quickRe.FindStringSubmatch(runSuite)
	if len(match) < 2 {
		t.Fatal("scripts/e2e/run-suite.sh: could not locate quick profile scenario list")
	}
	quickScenarios := strings.Fields(match[1])
	hasScenario := func(want string) bool {
		for _, s := range quickScenarios {
			if s == want {
				return true
			}
		}
		return false
	}
	for _, required := range []string{"smoke", "smoke-version-restore"} {
		if !hasScenario(required) {
			t.Fatalf("scripts/e2e/run-suite.sh quick profile missing required D4 scenario %q (got %v)", required, quickScenarios)
		}
	}

	upScript := mustReadFile(t, filepath.Join(root, "scripts/e2e/up.sh"))
	for _, svc := range []string{"mysql57", "mysql84"} {
		if !strings.Contains(upScript, svc) {
			t.Fatalf("scripts/e2e/up.sh missing required D4 service %q", svc)
		}
	}

	smokeScript := mustReadFile(t, filepath.Join(root, "scripts/e2e/smoke.sh"))
	for _, needle := range []string{"e2e-mysql57", "e2e-mysql84", "E2E_MYSQL57_PORT", "E2E_MYSQL84_PORT"} {
		if !strings.Contains(smokeScript, needle) {
			t.Fatalf("scripts/e2e/smoke.sh missing required D4 capture check %q", needle)
		}
	}

	restoreScript := mustReadFile(t, filepath.Join(root, "scripts/e2e/smoke-version-restore.sh"))
	for _, needle := range []string{"restore_one mysql57", "restore_one mysql84"} {
		if !strings.Contains(restoreScript, needle) {
			t.Fatalf("scripts/e2e/smoke-version-restore.sh missing required D4 restore check %q", needle)
		}
	}

	e2eWorkflow := mustReadFile(t, filepath.Join(root, ".github/workflows/e2e.yml"))
	if !strings.Contains(e2eWorkflow, "E2E_PROFILE: ${{ github.event.inputs.e2e_profile || 'quick' }}") {
		t.Fatal(".github/workflows/e2e.yml must keep E2E_PROFILE defaulting to 'quick'")
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}
