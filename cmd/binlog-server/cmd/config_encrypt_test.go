package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"binlog_server/internal/config"
)

const testAES256Key = "01234567890123456789012345678901"

func TestConfigEncrypt_FlagValueAndFlagKeyRoundTrip(t *testing.T) {
	t.Setenv(encryptionKeyEnvVar, "")

	var startCalls int
	restoreRun := setTestRunRootApp(func(string, string) error {
		startCalls++
		return nil
	})
	defer restoreRun()

	const secret = "s3cr3t-bearer-token!"
	cmd := NewRootCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"config", "encrypt", "--encryption-key", testAES256Key, "--value", secret})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if startCalls != 0 {
		t.Fatalf("expected app startup to be skipped, got %d calls", startCalls)
	}

	got := strings.TrimSpace(stdout.String())
	if !strings.HasPrefix(got, config.EncryptionPrefix) {
		t.Fatalf("output %q missing prefix %q", got, config.EncryptionPrefix)
	}
	if strings.Contains(got, secret) || strings.Contains(got, testAES256Key) {
		t.Fatalf("output leaked secret or key: %q", got)
	}

	d, err := config.NewDecryptor(testAES256Key)
	if err != nil {
		t.Fatalf("NewDecryptor: %v", err)
	}
	plain, err := d.Decrypt(got)
	if err != nil {
		t.Fatalf("Decrypt(%q): %v", got, err)
	}
	if plain != secret {
		t.Fatalf("decrypted = %q, want %q", plain, secret)
	}
}

func TestConfigEncrypt_StdinAndEnvKeyLoadsInConfig(t *testing.T) {
	t.Setenv(encryptionKeyEnvVar, testAES256Key)

	cases := []struct {
		name  string
		stdin string
		want  string
		args  []string
	}{
		{name: "lf trimmed", stdin: "my-secret-token\n", want: "my-secret-token", args: []string{"config", "encrypt"}},
		{name: "crlf trimmed", stdin: "my-secret-token\r\n", want: "my-secret-token", args: []string{"config", "encrypt"}},
		{name: "no trailing newline", stdin: "my-secret-token", want: "my-secret-token", args: []string{"config", "encrypt"}},
		{name: "explicit stdin flag", stdin: "explicit-stdin-secret\n", want: "explicit-stdin-secret", args: []string{"config", "encrypt", "--stdin"}},
		{name: "preserves surrounding spaces", stdin: "  padded secret  \n", want: "  padded secret  ", args: []string{"config", "encrypt"}},
	}

	d, err := config.NewDecryptor(testAES256Key)
	if err != nil {
		t.Fatalf("NewDecryptor: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewRootCommand()
			var stdout, stderr bytes.Buffer
			cmd.SetIn(strings.NewReader(tc.stdin))
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(tc.args)

			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			enc := strings.TrimSpace(stdout.String())
			if !strings.HasPrefix(enc, config.EncryptionPrefix) {
				t.Fatalf("output %q missing prefix %q", enc, config.EncryptionPrefix)
			}
			plain, err := d.Decrypt(enc)
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}
			if plain != tc.want {
				t.Fatalf("decrypted = %q, want %q", plain, tc.want)
			}

			// Verify end-to-end compatibility with LoadConfigWithEncryption.
			if tc.name == "lf trimmed" {
				cfgPath := filepath.Join(t.TempDir(), "config.yaml")
				body := "api:\n  auth:\n    enabled: true\n    mode: bearer\n    bearer_token: \"" + enc + "\"\n"
				if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.LoadConfigWithEncryption(cfgPath, testAES256Key)
				if err != nil {
					t.Fatalf("LoadConfigWithEncryption: %v", err)
				}
				if cfg.API.Auth.BearerToken != tc.want {
					t.Fatalf("loaded bearer_token = %q, want %q", cfg.API.Auth.BearerToken, tc.want)
				}
			}
		})
	}
}

func TestConfigEncrypt_OSPipeInput(t *testing.T) {
	t.Setenv(encryptionKeyEnvVar, testAES256Key)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	if _, err := w.WriteString("pipe-secret\n"); err != nil {
		t.Fatalf("write pipe: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}

	cmd := NewRootCommand()
	var stdout bytes.Buffer
	cmd.SetIn(r)
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"config", "encrypt"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	d, err := config.NewDecryptor(testAES256Key)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.Decrypt(strings.TrimSpace(stdout.String()))
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if plain != "pipe-secret" {
		t.Fatalf("decrypted = %q, want %q", plain, "pipe-secret")
	}
}

func TestConfigEncrypt_FlagKeyOverridesEnvKey(t *testing.T) {
	const envKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const flagKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	t.Setenv(encryptionKeyEnvVar, envKey)

	cmd := NewRootCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"config", "encrypt", "--encryption-key", flagKey, "--value", "override-me"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	enc := strings.TrimSpace(stdout.String())

	dFlag, err := config.NewDecryptor(flagKey)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := dFlag.Decrypt(enc)
	if err != nil {
		t.Fatalf("decrypt with flag key failed: %v", err)
	}
	if plain != "override-me" {
		t.Fatalf("decrypted = %q, want %q", plain, "override-me")
	}

	dEnv, err := config.NewDecryptor(envKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dEnv.Decrypt(enc); err == nil {
		t.Fatal("expected env key to fail decrypting value encrypted with --encryption-key")
	}
}

func TestConfigEncrypt_Errors(t *testing.T) {
	t.Run("missing key", func(t *testing.T) {
		t.Setenv(encryptionKeyEnvVar, "")
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"config", "encrypt", "--value", "secret"})

		err := cmd.Execute()
		if !errors.Is(err, config.ErrEncryptionKeyRequired) {
			t.Fatalf("err = %v, want ErrEncryptionKeyRequired", err)
		}
		if !strings.Contains(err.Error(), "--encryption-key") || !strings.Contains(err.Error(), encryptionKeyEnvVar) {
			t.Fatalf("error %q should mention flag and env var", err.Error())
		}
		if strings.Contains(out.String(), "Usage:") {
			t.Fatalf("unexpected usage output: %q", out.String())
		}
	})

	t.Run("invalid key length does not leak key", func(t *testing.T) {
		const shortKey = "too-short-secret-key"
		t.Setenv(encryptionKeyEnvVar, "")
		cmd := NewRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"config", "encrypt", "--encryption-key", shortKey, "--value", "secret"})

		err := cmd.Execute()
		if !errors.Is(err, config.ErrInvalidEncryptionKey) {
			t.Fatalf("err = %v, want ErrInvalidEncryptionKey", err)
		}
		if strings.Contains(err.Error(), shortKey) || strings.Contains(out.String(), shortKey) {
			t.Fatalf("invalid key leaked in error/output")
		}
	})

	t.Run("empty --value rejected", func(t *testing.T) {
		t.Setenv(encryptionKeyEnvVar, testAES256Key)
		cmd := NewRootCommand()
		cmd.SetArgs([]string{"config", "encrypt", "--value", ""})

		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot be empty") {
			t.Fatalf("err = %v, want empty value error", err)
		}
	})

	t.Run("empty stdin rejected", func(t *testing.T) {
		t.Setenv(encryptionKeyEnvVar, testAES256Key)
		for _, raw := range []string{"", "\n", "\r\n"} {
			cmd := NewRootCommand()
			cmd.SetIn(strings.NewReader(raw))
			cmd.SetArgs([]string{"config", "encrypt"})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot be empty") {
				t.Fatalf("stdin %q: err = %v, want empty value error", raw, err)
			}
		}
	})

	t.Run("both --value and --stdin rejected", func(t *testing.T) {
		t.Setenv(encryptionKeyEnvVar, testAES256Key)
		cmd := NewRootCommand()
		cmd.SetIn(strings.NewReader("from-stdin\n"))
		cmd.SetArgs([]string{"config", "encrypt", "--value", "from-flag", "--stdin"})

		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot specify both") {
			t.Fatalf("err = %v, want mutual exclusion error", err)
		}
	})

	t.Run("unexpected positional args rejected", func(t *testing.T) {
		t.Setenv(encryptionKeyEnvVar, testAES256Key)
		cmd := NewRootCommand()
		cmd.SetArgs([]string{"config", "encrypt", "extra-arg"})

		if err := cmd.Execute(); err == nil {
			t.Fatal("expected error for positional argument")
		}
	})
}

func TestConfigEncrypt_UsesFreshNoncePerInvocation(t *testing.T) {
	t.Setenv(encryptionKeyEnvVar, testAES256Key)

	encryptOnce := func() string {
		cmd := NewRootCommand()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{"config", "encrypt", "--value", "same-secret"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
		return strings.TrimSpace(stdout.String())
	}

	first := encryptOnce()
	second := encryptOnce()
	if first == second {
		t.Fatalf("expected distinct ciphertexts with random nonces, got identical %q", first)
	}

	d, err := config.NewDecryptor(testAES256Key)
	if err != nil {
		t.Fatal(err)
	}
	for _, enc := range []string{first, second} {
		plain, err := d.Decrypt(enc)
		if err != nil || plain != "same-secret" {
			t.Fatalf("Decrypt(%q) = (%q, %v), want (same-secret, nil)", enc, plain, err)
		}
	}
}
