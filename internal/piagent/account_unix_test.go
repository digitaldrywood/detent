//go:build unix

package piagent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/digitaldrywood/detent/internal/runner"
)

func TestAgentBackendAccountInfoStalledAuthAndCancellation(t *testing.T) {
	t.Parallel()

	t.Run("fifo auth file without writer fails promptly without blocking", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "auth.json")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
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
		_, err = backend.AccountInfo(t.Context(), runner.AgentProcessRequest{})
		if err == nil {
			t.Fatal("AccountInfo(fifo without writer) = nil, want error")
		}
		if ranCmd {
			t.Fatal("CommandFactory invoked for FIFO auth path")
		}
	})

	t.Run("fifo auth file with stalled writer fails promptly without blocking", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "auth.json")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		writerFD, err := syscall.Open(fifoPath, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		writer := os.NewFile(uintptr(writerFD), fifoPath)
		t.Cleanup(func() {
			_ = writer.Close()
		})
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
		_, err = backend.AccountInfo(t.Context(), runner.AgentProcessRequest{})
		if err == nil {
			t.Fatal("AccountInfo(fifo with stalled writer) = nil, want error")
		}
		if ranCmd {
			t.Fatal("CommandFactory invoked for stalled FIFO auth path")
		}
	})

	t.Run("canceled context stops before reading auth file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"anthropic":{"type":"oauth","access":"tok"}}`), 0o600); err != nil {
			t.Fatal(err)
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
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = backend.AccountInfo(ctx, runner.AgentProcessRequest{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("AccountInfo(canceled) err = %v, want context.Canceled", err)
		}
		if ranCmd {
			t.Fatal("CommandFactory invoked after context cancellation")
		}
	})
}
