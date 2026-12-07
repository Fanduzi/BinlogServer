package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecryptor_EncryptDecryptRoundTrip(t *testing.T) {
	d, err := NewDecryptor("01234567890123456789012345678901")
	if err != nil {
		t.Fatalf("NewDecryptor: %v", err)
	}
	encrypted, err := d.Encrypt("secret-password")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(encrypted, EncryptionPrefix) {
		t.Fatalf("expected %s prefix, got %q", EncryptionPrefix, encrypted)
	}
	plain, err := d.Decrypt(encrypted)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if plain != "secret-password" {
		t.Fatalf("expected plaintext password, got %q", plain)
	}
	passthrough, err := d.DecryptIfEncrypted("plain")
	if err != nil {
		t.Fatalf("DecryptIfEncrypted plaintext: %v", err)
	}
	if passthrough != "plain" {
		t.Fatalf("expected plaintext passthrough, got %q", passthrough)
	}
}

func TestLoadConfig_EncryptedValuesFailLoudWithoutOrWithWrongKey(t *testing.T) {
	t.Setenv("BINLOG_SERVER_ENCRYPTION_KEY", "")
	goodKey := "01234567890123456789012345678901"
	wrongKey := "abcdefghijklmnopqrstuvwxyz012345"
	d, err := NewDecryptor(goodKey)
	if err != nil {
		t.Fatal(err)
	}
	encToken, err := d.Encrypt("top-secret-token")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	body := "api:\n  auth:\n    enabled: true\n    mode: bearer\n    bearer_token: " + encToken + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadConfigWithEncryption(cfgPath, ""); !errors.Is(err, ErrEncryptionKeyRequired) {
		t.Fatalf("missing encryption key: err = %v, want ErrEncryptionKeyRequired", err)
	}
	if _, err := LoadConfigWithEncryption(cfgPath, wrongKey); err == nil {
		t.Fatal("wrong encryption key succeeded silently; want decrypt error")
	}

	t.Setenv("BINLOG_SERVER_ENCRYPTION_KEY", goodKey)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig via BINLOG_SERVER_ENCRYPTION_KEY failed: %v", err)
	}
	if cfg.API.Auth.BearerToken != "top-secret-token" {
		t.Fatalf("decrypted token = %q, want top-secret-token", cfg.API.Auth.BearerToken)
	}
}
