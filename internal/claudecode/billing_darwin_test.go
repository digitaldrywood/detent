//go:build darwin

package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestClaudeKeychainServiceAndTokenParsing(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	customDir := filepath.Join(t.TempDir(), "claude-design")
	customHash := sha256.Sum256([]byte(customDir))
	wantCustomService := "Claude Code-credentials-" + hex.EncodeToString(customHash[:])[:8]

	for _, test := range []struct {
		name      string
		configDir string
		want      string
	}{
		{name: "empty uses default service", configDir: "", want: "Claude Code-credentials"},
		{name: "default home dir uses default service", configDir: filepath.Join(home, ".claude"), want: "Claude Code-credentials"},
		{name: "custom config dir hashes service name", configDir: customDir, want: wantCustomService},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := claudeKeychainService(test.configDir); got != test.want {
				t.Fatalf("claudeKeychainService(%q) = %q, want %q", test.configDir, got, test.want)
			}
		})
	}

	t.Run("reads oauth token from keychain output for custom config dir", func(t *testing.T) {
		t.Parallel()
		credsPath := filepath.Join(t.TempDir(), "keychain.json")
		if err := os.WriteFile(credsPath, []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-keychain-secret"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		var gotService string
		got := readClaudeKeychainTokenWith(t.Context(), customDir, func(ctx context.Context, service string) *exec.Cmd {
			gotService = service
			return catCommand(credsPath, "", 0)(ctx)
		})
		if gotService != wantCustomService {
			t.Fatalf("keychain service = %q, want %q", gotService, wantCustomService)
		}
		if got != "sk-ant-oat01-keychain-secret" {
			t.Fatalf("token = %q, want sk-ant-oat01-keychain-secret", got)
		}
	})

	t.Run("failed keychain lookup degrades to empty token", func(t *testing.T) {
		t.Parallel()
		credsPath := filepath.Join(t.TempDir(), "keychain.json")
		if err := os.WriteFile(credsPath, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got := readClaudeKeychainTokenWith(t.Context(), customDir, func(ctx context.Context, _ string) *exec.Cmd {
			return catCommand(credsPath, "item not found", 44)(ctx)
		})
		if got != "" {
			t.Fatalf("token = %q, want empty", got)
		}
	})
}
