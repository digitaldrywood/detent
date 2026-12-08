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

func TestAgentBackendAccountInfoStalledAuthSource(t *testing.T) {
	t.Parallel()

	t.Run("fifo without writer fails without blocking or running CLI", func(t *testing.T) {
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
			t.Fatal("AccountInfo() on FIFO without writer succeeded, want error")
		}
		if ranCmd {
			t.Fatal("AccountInfo() on FIFO invoked CLI")
		}
	})

	t.Run("fifo with stalled writer fails without blocking or running CLI", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "auth.json")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		rwFD, err := syscall.Open(fifoPath, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		rwFile := os.NewFile(uintptr(rwFD), fifoPath)
		t.Cleanup(func() { _ = rwFile.Close() })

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
			t.Fatal("AccountInfo() on FIFO with stalled writer succeeded, want error")
		}
		if ranCmd {
			t.Fatal("AccountInfo() on FIFO with stalled writer invoked CLI")
		}
	})

	t.Run("canceled context returns context.Canceled before reading auth file", func(t *testing.T) {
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
			t.Fatal("AccountInfo(canceled) invoked CLI")
		}
	})
}
