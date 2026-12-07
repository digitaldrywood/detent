//go:build unix

package piagent

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
)

func TestAgentBackendAccountInfoRejectsStalledFIFOAuthSource(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	if err := syscall.Mkfifo(authPath, 0o600); err != nil {
		t.Fatalf("Mkfifo() err = %v", err)
	}

	ranCmd := false
	backend, err := NewAgentBackend(Options{
		BackendID: "pi",
		AuthDir:   dir,
		CommandFactory: func(ctx context.Context, _ []string) *exec.Cmd {
			ranCmd = true
			return exec.CommandContext(ctx, "sh", "-c", "printf 'pi 1.0.0\n'")
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	info, err := backend.AccountInfo(ctx, runner.AgentProcessRequest{})
	if err == nil {
		t.Fatalf("AccountInfo() err = nil, want non-regular auth source error (info=%+v)", info)
	}
	if ranCmd {
		t.Fatal("AccountInfo() invoked CLI despite non-regular auth source")
	}

	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if _, err := backend.AccountInfo(canceledCtx, runner.AgentProcessRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AccountInfo(canceled) err = %v, want context.Canceled", err)
	}
}
