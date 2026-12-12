package lintguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMutantRunnersClassifyBuildVsEnvironmentErrors executes the real mutant
// failure classifier from internal/assurance/mutants/kill_classify.go and
// verifies both mutant runner scripts compile cleanly without blindly reporting
// environment failures (disk full, timeout, link error) as "killed build".
func TestMutantRunnersClassifyBuildVsEnvironmentErrors(t *testing.T) {
	root := repoRoot(t)

	// Compile-check both //go:build ignore mutant runners so refactors cannot silently break them.
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{
			name: "assurance",
			files: []string{
				filepath.Join(root, "internal/assurance/mutants/kill.go"),
				filepath.Join(root, "internal/assurance/mutants/kill_ownership.go"),
				filepath.Join(root, "internal/assurance/mutants/kill_classify.go"),
			},
		},
		{
			name: "ownership",
			files: []string{
				filepath.Join(root, "internal/ownership/mutants/kill.go"),
			},
		},
	} {
		outBin := filepath.Join(t.TempDir(), tc.name+".bin")
		args := append([]string{"build", "-o", outBin}, tc.files...)
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mutant runner %s failed to build: %v\n%s", tc.name, err, string(out))
		}
		if tc.name == "assurance" {
			pre := exec.Command(outBin, "-preflight")
			pre.Dir = root
			if out, err := pre.CombinedOutput(); err != nil {
				t.Fatalf("assurance mutant runner preflight failed: %v\n%s", err, string(out))
			}
		}
	}

	// Execute the real classification helper against compile-error vs environment-error logs.
	tmp := t.TempDir()
	classifySrc := mustReadFile(t, filepath.Join(root, "internal/assurance/mutants/kill_classify.go"))
	classifySrc = strings.Replace(classifySrc, "//go:build ignore\n", "", 1)
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module mutantcheck\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "classify.go"), []byte(classifySrc), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := `package main

import "strings"

func failedTests(log string) string {
	for _, line := range strings.Split(log, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "--- FAIL: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "--- FAIL: "))
		}
	}
	return ""
}
`
	if err := os.WriteFile(filepath.Join(tmp, "stub.go"), []byte(stub), 0o644); err != nil {
		t.Fatal(err)
	}
	testSrc := `package main

import "testing"

func TestClassify(t *testing.T) {
	cases := []struct {
		name       string
		log        string
		file       string
		wantStatus string
		wantDetail string
	}{
		{
			name:       "real test failure",
			log:        "--- FAIL: TestVerify (0.01s)\nFAIL\tbinlog_server/internal/assurance\t0.02s\n",
			file:       "internal/assurance/verify.go",
			wantStatus: "killed",
			wantDetail: "TestVerify (0.01s)",
		},
		{
			name:       "real compile error in mutated file",
			log:        "# binlog_server/internal/assurance\ninternal/assurance/verify.go:42:11: undefined: badSym\nFAIL\tbinlog_server/internal/assurance [build failed]\n",
			file:       "internal/assurance/verify.go",
			wantStatus: "killed",
			wantDetail: "build",
		},
		{
			name:       "disk full is error not killed build",
			log:        "go: write /tmp/go-build123: no space left on device\nFAIL\tbinlog_server/internal/assurance [build failed]\n",
			file:       "internal/assurance/verify.go",
			wantStatus: "error",
		},
		{
			name:       "timeout without failing test is error",
			log:        "panic: test timed out after 300s\nFAIL\tbinlog_server/internal/assurance\t300.001s\n",
			file:       "internal/assurance/verify.go",
			wantStatus: "error",
		},
		{
			name:       "compile error in unrelated file is error",
			log:        "# binlog_server/internal/assurance\ninternal/assurance/other.go:10:2: syntax error\nFAIL\tbinlog_server/internal/assurance [build failed]\n",
			file:       "internal/assurance/verify.go",
			wantStatus: "error",
		},
	}
	for _, tc := range cases {
		st, detail := classifyMutantFailure(tc.log, tc.file)
		if st != tc.wantStatus {
			t.Errorf("%s: status=%q detail=%q, want %q", tc.name, st, detail, tc.wantStatus)
		}
		if tc.wantDetail != "" && detail != tc.wantDetail {
			t.Errorf("%s: detail=%q, want %q", tc.name, detail, tc.wantDetail)
		}
	}
}
`
	if err := os.WriteFile(filepath.Join(tmp, "classify_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-v", ".")
	cmd.Dir = tmp
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mutant classifier tests failed: %v\n%s", err, string(out))
	}
}
