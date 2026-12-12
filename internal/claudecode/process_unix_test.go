//go:build unix

package claudecode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestRunTurnCancellationKillsChildProcessGroup(t *testing.T) {
	t.Parallel()

	for _, startup := range []struct {
		name    string
		delayed bool
	}{
		{name: "immediate"},
		{name: "delayed readiness", delayed: true},
	} {
		t.Run(startup.name, func(t *testing.T) {
			t.Parallel()

			pidPath := filepath.Join(t.TempDir(), "child.pid")
			var readyReader, readyWriter *os.File
			if startup.delayed {
				var err error
				readyReader, readyWriter, err = os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := errors.Join(readyReader.Close(), readyWriter.Close()); err != nil && !errors.Is(err, os.ErrClosed) {
						t.Error(err)
					}
				})
			}
			backend := newTestBackend(t, Options{
				CommandFactory: func(ctx context.Context) *exec.Cmd {
					script := "sleep 3600 & printf '%s\n' \"$!\" > " + shellQuote(pidPath) + "; wait"
					if startup.delayed {
						script = "dd bs=1 count=1 <&3 >/dev/null 2>&1; " + script
					}
					cmd := exec.CommandContext(ctx, "sh", "-c", script)
					if startup.delayed {
						cmd.ExtraFiles = []*os.File{readyReader}
					}
					return cmd
				},
			})

			ctx, cancel := context.WithCancel(t.Context())
			workspace := t.TempDir()
			errCh := make(chan error, 1)
			done := make(chan struct{})
			started := make(chan struct{})
			t.Cleanup(func() {
				if readyWriter != nil {
					_ = readyWriter.Close()
				}
				cancel()
				cleanupCtx := testenv.WaitContext(t, context.Background())
				select {
				case <-done:
				case <-cleanupCtx.Done():
					t.Error("RunTurn cleanup did not finish")
				}
			})
			go func() {
				defer close(done)
				_, err := backend.RunTurn(ctx, runner.AgentTurnRequest{
					Workspace: workspace,
					Prompt:    "cancel",
					Model:     "fable",
				}, func(update runner.AgentUpdate) error {
					if update.Type == runner.AgentUpdateProcessStarted {
						close(started)
					}
					return nil
				})
				errCh <- err
			}()

			waitCtx := testenv.WaitContext(t, t.Context())
			if startup.delayed {
				select {
				case <-started:
				case err := <-errCh:
					t.Fatalf("RunTurn exited before startup: %v", err)
				case <-waitCtx.Done():
					t.Fatal("RunTurn did not report process startup")
				}
				if _, err := readyWriter.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
			}
			pid := waitForPIDFile(t, pidPath, errCh)
			if !startup.delayed {
				select {
				case <-started:
				case err := <-errCh:
					t.Fatalf("RunTurn exited before startup: %v", err)
				case <-waitCtx.Done():
					t.Fatal("RunTurn did not report process startup")
				}
			}
			if !processAlive(pid) {
				t.Fatalf("child process %d exited before lifecycle action", pid)
			}
			cancel()

			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("RunTurn() error = %v, want context canceled", err)
				}
			case <-waitCtx.Done():
				t.Fatal("RunTurn() did not return after context cancellation")
			}
			waitForProcessExit(t, pid)
		})
	}
}

func TestRunTurnDetectsExitedParentWithInheritedStdout(t *testing.T) {
	t.Parallel()

	for _, startup := range []struct {
		name    string
		delayed bool
	}{
		{name: "immediate"},
		{name: "delayed readiness", delayed: true},
	} {
		t.Run(startup.name, func(t *testing.T) {
			t.Parallel()

			pidPath := filepath.Join(t.TempDir(), "child.pid")
			releaseReader, releaseWriter, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := errors.Join(releaseReader.Close(), releaseWriter.Close()); err != nil && !errors.Is(err, os.ErrClosed) {
					t.Error(err)
				}
			})
			var readyReader, readyWriter *os.File
			if startup.delayed {
				readyReader, readyWriter, err = os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := errors.Join(readyReader.Close(), readyWriter.Close()); err != nil && !errors.Is(err, os.ErrClosed) {
						t.Error(err)
					}
				})
			}
			coverageDir := t.TempDir()
			backend := newTestBackend(t, Options{
				CommandFactory: func(ctx context.Context) *exec.Cmd {
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestClaudeCodeDeadParentHelper", "--")
					cmd.ExtraFiles = []*os.File{releaseReader}
					waitReady := "0"
					if startup.delayed {
						cmd.ExtraFiles = append(cmd.ExtraFiles, readyReader)
						waitReady = "1"
					}
					cmd.Env = append(os.Environ(),
						"GOCOVERDIR="+coverageDir,
						"CLAUDECODE_WAIT_READY="+waitReady,
						"CLAUDECODE_DEAD_PARENT_HELPER=1",
						"CLAUDECODE_CHILD_PID_PATH="+pidPath,
					)
					return cmd
				},
			})

			ctx, cancel := context.WithCancel(t.Context())
			workspace := t.TempDir()
			errCh := make(chan error, 1)
			done := make(chan struct{})
			started := make(chan struct{})
			t.Cleanup(func() {
				if readyWriter != nil {
					_ = readyWriter.Close()
				}
				_ = releaseWriter.Close()
				cancel()
				cleanupCtx := testenv.WaitContext(t, context.Background())
				select {
				case <-done:
				case <-cleanupCtx.Done():
					t.Error("RunTurn cleanup did not finish")
				}
			})
			go func() {
				defer close(done)
				_, err := backend.RunTurn(ctx, runner.AgentTurnRequest{
					Workspace: workspace,
					Prompt:    "detect dead parent",
					Model:     "fable",
				}, func(update runner.AgentUpdate) error {
					if update.Type == runner.AgentUpdateProcessStarted {
						close(started)
					}
					return nil
				})
				errCh <- err
			}()

			waitCtx := testenv.WaitContext(t, t.Context())
			if startup.delayed {
				select {
				case <-started:
				case err := <-errCh:
					t.Fatalf("RunTurn exited before startup: %v", err)
				case <-waitCtx.Done():
					t.Fatal("RunTurn did not report process startup")
				}
				if _, err := readyWriter.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
			}
			pid := waitForPIDFile(t, pidPath, errCh)
			if !startup.delayed {
				select {
				case <-started:
				case err := <-errCh:
					t.Fatalf("RunTurn exited before startup: %v", err)
				case <-waitCtx.Done():
					t.Fatal("RunTurn did not report process startup")
				}
			}
			if !processAlive(pid) {
				t.Fatalf("child process %d exited before lifecycle action", pid)
			}
			if _, err := releaseWriter.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-errCh:
				if !errors.Is(err, ErrMissingResult) {
					t.Fatalf("RunTurn() error = %v, want ErrMissingResult", err)
				}
				if !strings.Contains(err.Error(), "process exited: exit status 9") {
					t.Fatalf("RunTurn() error = %q, want provider exit status", err)
				}
			case <-waitCtx.Done():
				t.Fatal("RunTurn() did not detect the exited provider parent")
			}
			waitForProcessExit(t, pid)
		})
	}
}

func TestClaudeCodeDeadParentHelper(t *testing.T) {
	if os.Getenv("CLAUDECODE_DEAD_PARENT_HELPER") != "1" {
		return
	}

	if os.Getenv("CLAUDECODE_WAIT_READY") == "1" {
		ready := os.NewFile(4, "ready-parent")
		if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
			os.Exit(4)
		}
	}
	cmd := exec.CommandContext(t.Context(), "sleep", "3600")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(2)
	}
	if err := os.WriteFile(os.Getenv("CLAUDECODE_CHILD_PID_PATH"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		if err := cmd.Process.Kill(); err == nil {
			_ = cmd.Wait()
		}
		os.Exit(3)
	}
	fmt.Fprintln(os.Stdout, `{"type":"system","subtype":"init","session_id":"session-dead-parent","model":"fable"}`)
	release := os.NewFile(3, "release-parent")
	if _, err := io.ReadFull(release, make([]byte, 1)); err != nil {
		if err := cmd.Process.Kill(); err == nil {
			_ = cmd.Wait()
		}
		os.Exit(5)
	}
	os.Exit(9)
}

func waitForPIDFile(t *testing.T, path string, errCh <-chan error) int {
	t.Helper()

	waitCtx := testenv.WaitContext(t, t.Context())
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	var lastRaw string
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			lastRaw = string(raw)
			pid, parseErr := strconv.Atoi(strings.TrimSpace(lastRaw))
			if parseErr == nil && pid > 0 {
				t.Cleanup(func() {
					if !processAlive(pid) {
						return
					}
					if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
						t.Errorf("clean up child process %d: %v", pid, err)
						return
					}
					waitForProcessExit(t, pid)
				})
				return pid
			}
			if parseErr != nil {
				lastErr = parseErr
			} else {
				lastErr = errors.New("pid is not positive")
			}
		} else {
			lastErr = err
		}

		select {
		case err := <-errCh:
			t.Fatalf("RunTurn exited before writing pid file: %v", err)
		case <-waitCtx.Done():
			if lastRaw != "" {
				t.Fatalf("timed out waiting for parseable pid file, last value %q: %v", lastRaw, lastErr)
			}
			t.Fatalf("timed out waiting for pid file: %v", lastErr)
		case <-ticker.C:
		}
	}
}

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()

	testenv.WaitUntil(t, context.Background(), func() error {
		if processAlive(pid) {
			return fmt.Errorf("process %d is still alive", pid)
		}
		return nil
	})
}

func TestWaitAndCleanupPreservesFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		exitCode   int
		cleanupErr error
	}{
		{name: "successful exit and cleanup"},
		{name: "successful exit with cleanup failure", cleanupErr: syscall.EPERM},
		{name: "failed exit", exitCode: 9},
		{name: "failed exit and cleanup", exitCode: 9, cleanupErr: syscall.EPERM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), "sh", "-c", "exit "+strconv.Itoa(tt.exitCode))
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			cleanupCalls := 0
			waitErr := waitAndCleanupWith(cmd, cmd.Process.Pid, func(groupID int) error {
				cleanupCalls++
				if groupID != cmd.Process.Pid {
					t.Errorf("cleanup group = %d, want %d", groupID, cmd.Process.Pid)
				}
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tt.exitCode {
					t.Errorf("process state at cleanup = %v, want exit status %d", cmd.ProcessState, tt.exitCode)
				}
				return tt.cleanupErr
			})
			if cleanupCalls != 1 {
				t.Fatalf("cleanup calls = %d, want 1", cleanupCalls)
			}
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) != (tt.exitCode != 0) {
				t.Errorf("wait error = %v, want exit error = %t", waitErr, tt.exitCode != 0)
			}
			if tt.cleanupErr != nil {
				if !errors.Is(waitErr, tt.cleanupErr) {
					t.Errorf("wait error = %v, want cleanup error %v", waitErr, tt.cleanupErr)
				}
				want := fmt.Sprintf("clean up claude process group %d after exit status %d", cmd.Process.Pid, tt.exitCode)
				if waitErr == nil || !strings.Contains(waitErr.Error(), want) {
					t.Errorf("wait error = %v, want diagnostic %q", waitErr, want)
				}
			}
			state := turnState{sawResult: true, resultSubtype: "success"}
			err := finalTurnError(t.Context(), state, waitErr, "")
			wantFailure := tt.exitCode != 0 || tt.cleanupErr != nil
			if errors.Is(err, ErrTurnFailed) != wantFailure {
				t.Errorf("finalTurnError() = %v, want turn failure = %t", err, wantFailure)
			}
			if !wantFailure && err != nil {
				t.Errorf("finalTurnError() = %v, want nil", err)
			}
		})
	}
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
