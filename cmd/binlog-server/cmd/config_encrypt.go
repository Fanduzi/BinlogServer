package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"binlog_server/internal/config"

	"github.com/spf13/cobra"
)

const (
	encryptionKeyEnvVar        = "BINLOG_SERVER_ENCRYPTION_KEY"
	maxConfigEncryptInputBytes = 1 << 20 // 1 MiB safety cap for stdin reads
)

func newConfigCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "config",
		Short: "Manage configuration values",
		Args:  cobra.NoArgs,
	}
	group.AddCommand(newConfigEncryptCommand())
	return group
}

func newConfigEncryptCommand() *cobra.Command {
	var encryptionKey string
	var value string
	var fromStdin bool

	encrypt := &cobra.Command{
		Use:           "encrypt",
		Short:         "Encrypt a configuration value with AES-256-GCM (enc:aes256:...)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			key := encryptionKey
			if key == "" {
				key = os.Getenv(encryptionKeyEnvVar)
			}
			decryptor, err := config.NewDecryptor(key)
			if err != nil {
				if errors.Is(err, config.ErrEncryptionKeyRequired) {
					return fmt.Errorf("encryption key is required (pass --encryption-key or set %s): %w", encryptionKeyEnvVar, err)
				}
				return err
			}

			plaintext, err := readEncryptPlaintext(cmd, value, cmd.Flags().Changed("value"), fromStdin)
			if err != nil {
				return err
			}

			encrypted, err := decryptor.Encrypt(plaintext)
			if err != nil {
				return fmt.Errorf("encrypt value: %w", err)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), encrypted)
			return err
		},
	}

	encrypt.Flags().StringVar(&encryptionKey, "encryption-key", "", "AES-256 key (32 bytes; defaults to "+encryptionKeyEnvVar+")")
	encrypt.Flags().StringVar(&value, "value", "", "Plaintext value to encrypt (omit to read from stdin)")
	encrypt.Flags().BoolVar(&fromStdin, "stdin", false, "Read plaintext value from stdin (avoids shell history)")
	return encrypt
}

func readEncryptPlaintext(cmd *cobra.Command, value string, valueSet, fromStdin bool) (string, error) {
	if valueSet && fromStdin {
		return "", errors.New("cannot specify both --value and --stdin")
	}
	if valueSet {
		if value == "" {
			return "", errors.New("plaintext value cannot be empty")
		}
		return value, nil
	}

	in := cmd.InOrStdin()
	if !fromStdin && isTerminalReader(in) {
		return "", errors.New("plaintext value is required: pass --value or pipe via stdin (or pass --stdin)")
	}

	raw, err := io.ReadAll(io.LimitReader(in, maxConfigEncryptInputBytes+1))
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	if len(raw) > maxConfigEncryptInputBytes {
		return "", fmt.Errorf("stdin value exceeds %d bytes", maxConfigEncryptInputBytes)
	}
	plain := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if plain == "" {
		return "", errors.New("plaintext value cannot be empty")
	}
	return plain, nil
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
