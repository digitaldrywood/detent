//go:build !windows

package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestReapWorkerProcessesAtStartup(t *testing.T) {
	const childEnv = "DETENT_TEST_WORKER_SCRATCH_CHILD"
	if os.Getenv(childEnv) == "1" {
		if data, err := os.ReadFile(os.Getenv("DETENT_TEST_EXPORT")); err != nil || string(data) != "interrupted export" {
			t.Fatalf("consumer could not open export after producer exit: %q %v", data, err)
		}
		if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Parallel()

	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("scratch reservation survives owner loss/stale=%t", stale), func(t *testing.T) {
			root := t.TempDir()
			scratch, err := workspace.PrepareWorkerScratch(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			liveScratch, err := workspace.PrepareWorkerScratch(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := workspace.CleanupWorkerScratch(t.Context(), root, liveScratch); err != nil {
					t.Error(err)
				}
			})
			cacheRoot := t.TempDir()
			cache, err := toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(root, "cache-owner"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			interrupted := restartCacheExport(t, cacheRoot, scratch, "interrupted export", now)
			live := restartCacheExport(t, cacheRoot, liveScratch, "live export", now.Add(4*time.Hour))
			backend := &memorySessions{}
			sessionID, err := backend.StartSession(t.Context(), store.SessionStart{IssueID: "host-gate", StartedAt: time.Now().UTC(), AgentRole: store.WorkerProcessRoleHostValidation})
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.UpdateSessionWorkerProcess(t.Context(), sessionID, store.WorkerProcessRegistration{CleanupRoot: root, CleanupPath: scratch}); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReapWorkerProcessesAtStartup$")
			cmd.Env = []string{childEnv + "=1", "DETENT_TEST_EXPORT=" + interrupted, "GOCOVERDIR=" + t.TempDir()}
			cmd.Dir = scratch
			procgroup.SetTempDir(cmd, scratch)
			procgroup.Configure(t.Context(), cmd)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stdin.Close() })
			stdout, readyWriter, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			cmd.Stdout, cmd.Stderr = readyWriter, os.Stderr
			startErr := cmd.Start()
			closeErr := readyWriter.Close()
			if startErr != nil {
				t.Fatal(errors.Join(startErr, closeErr))
			}
			wait := make(chan struct{})
			var waitErr error
			go func() {
				waitErr = cmd.Wait()
				close(wait)
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-wait
			})
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
				t.Fatalf("child startup: %q %v", line, err)
			}
			if stale {
				if err := backend.UpdateSessionWorkerProcess(t.Context(), sessionID, store.WorkerProcessRegistration{
					WorkerProcessIdentity: store.WorkerProcessIdentity{PID: os.Getpid(), GroupID: os.Getpid(), StartedAt: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)},
					CleanupRoot:           root, CleanupPath: scratch,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := reapWorkerProcesses(workspace.WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) {
				identity, err := procgroup.Inspect(cmd)
				if errors.Is(err, procgroup.ErrProcessNotRunning) {
					return nil, nil
				}
				if err != nil {
					return nil, err
				}
				alive, err := procgroup.Alive(identity)
				if !alive {
					return nil, err
				}
				return []int{identity.PID}, err
			}), backend, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "startup", time.Second, time.Now, nil); err != nil {
				t.Fatal(err)
			}
			select {
			case <-wait:
				if waitErr == nil || cmd.ProcessState.ExitCode() != -1 {
					t.Fatalf("scratch child exited without a signal: %v", waitErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("scratch child survived startup recovery")
			}
			active, err := backend.ListActiveWorkerProcesses(t.Context())
			if err != nil || len(active) != 0 {
				t.Fatalf("reservation not released after child termination: %+v %v", active, err)
			}
			wantEvicted := int64(len("interrupted export"))
			if stale && runtime.GOOS != "darwin" {
				wantEvicted = 0
			}
			report, err := cache.Maintain(t.Context(), toolcache.Policy{MaxBytes: 1}.WithReclaimBytes(wantEvicted), now)
			if err != nil || report.SizeEvictedBytes != wantEvicted {
				t.Fatalf("cache trim after startup cleanup: %#v, %v", report, err)
			}
			if _, err := os.Stat(interrupted); (stale && err != nil) || (!stale && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("interrupted export lifetime: %v", err)
			}
			if data, err := os.ReadFile(live); err != nil || string(data) != "live export" {
				t.Fatalf("startup cleanup disturbed a separate consumer: %q %v", data, err)
			}
			_, statErr := os.Stat(scratch)
			if stale {
				if statErr != nil {
					t.Fatalf("stale identity artifacts removed: %v", statErr)
				}
				if err := workspace.CleanupWorkerScratch(t.Context(), root, scratch); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("scratch cleanup: %v", statErr)
			}
		})
	}

	startedAt := time.Date(2026, 7, 12, 16, 0, 0, 0, time.UTC)
	reapedAt := startedAt.Add(time.Minute)
	processStore := &shutdownWorkerProcessStore{processes: []store.WorkerProcess{
		{
			SessionID:  1214,
			Identifier: "digitaldrywood/detent#1214",
			WorkerProcessIdentity: store.WorkerProcessIdentity{
				PID:       4242,
				GroupID:   4242,
				StartedAt: startedAt,
			},
		},
		{
			SessionID:  1215,
			Identifier: "digitaldrywood/detent#1215",
			WorkerProcessIdentity: store.WorkerProcessIdentity{
				PID:       4343,
				GroupID:   4343,
				StartedAt: startedAt,
			},
		},
	}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	err := reapWorkerProcesses(
		context.Background(),
		processStore,
		logger,
		"startup",
		time.Millisecond,
		func() time.Time { return reapedAt },
		func(_ context.Context, identity procgroup.Identity, _ time.Duration) (procgroup.TerminationOutcome, error) {
			if identity.PID == 4242 {
				return procgroup.TerminationOutcomeTerminated, nil
			}
			return procgroup.TerminationOutcomeAlreadyExited, nil
		},
	)
	if err != nil {
		t.Fatalf("reapWorkerProcesses() error = %v", err)
	}
	if len(processStore.reaped) != 2 {
		t.Fatalf("reaped processes = %#v", processStore.reaped)
	}
	if processStore.reaped[0].reap.Outcome != store.WorkerProcessOutcomeTerminated || processStore.reaped[1].reap.Outcome != store.WorkerProcessOutcomeAlreadyExited {
		t.Fatalf("reap outcomes = %#v", processStore.reaped)
	}
	for _, reaped := range processStore.reaped {
		if !reaped.reap.ReapedAt.Equal(reapedAt) {
			t.Fatalf("reaped at = %s, want %s", reaped.reap.ReapedAt, reapedAt)
		}
		if reaped.reap.Reason != "startup" {
			t.Fatalf("reap reason = %q, want startup", reaped.reap.Reason)
		}
	}
	for _, want := range []string{
		"reason=startup",
		"decision=terminated",
		"decision=already_exited",
		"issue_identifier=digitaldrywood/detent#1214",
		"issue_identifier=digitaldrywood/detent#1215",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("logs missing %q:\n%s", want, logs.String())
		}
	}
}

func restartCacheExport(t *testing.T, root, scratch, contents string, now time.Time) string {
	t.Helper()
	body := []byte(contents)
	output := sha256.Sum256(body)
	var input, result bytes.Buffer
	encoder := json.NewEncoder(&input)
	if err := encoder.Encode(map[string]any{
		"ID": 1, "Command": "put", "ActionID": output[:], "OutputID": output[:], "BodySize": len(body),
	}); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(body); err != nil {
		t.Fatal(err)
	}
	if err := toolcache.RunProgram(root, scratch, &input, &result); err != nil {
		t.Fatal(err)
	}
	var response struct{ DiskPath string }
	decoder := json.NewDecoder(&result)
	for range 2 {
		if err := decoder.Decode(&response); err != nil {
			t.Fatal(err)
		}
	}
	cacheFile := filepath.Join(root, fmt.Sprintf("%02x", output[0]), fmt.Sprintf("%x-d", output))
	at := now.Add(-4 * time.Hour)
	if err := os.Chtimes(cacheFile, at, at); err != nil {
		t.Fatal(err)
	}
	return response.DiskPath
}
