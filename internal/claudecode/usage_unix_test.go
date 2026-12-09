//go:build unix

package claudecode

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadCapacityCredentialsFIFO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, ".credentials.json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	backend, err := NewAgentBackend(Options{
		CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
			return exec.CommandContext(ctx, "sh", "-c", "printf '%s' '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"user@example.com\"}'")
		},
		ConfigDir: dir,
		ReadKeychain: func(context.Context, string) ([]byte, error) {
			return nil, errors.New("keychain unavailable")
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.ReadCapacity(t.Context()); err == nil {
		t.Fatal("ReadCapacity() on FIFO credentials file succeeded, want error")
	}
}
