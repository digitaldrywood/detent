package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type afterRunDiagnosticRecord struct {
	operation string
	at        time.Time
	err       error
	pending   bool
}

type afterRunDiagnosticExecution struct {
	testExecution
	mu      sync.Mutex
	records []afterRunDiagnosticRecord
}

func (e *afterRunDiagnosticExecution) ProviderCompleted(time.Time) {}

func (e *afterRunDiagnosticExecution) HostOperation(operation string, at time.Time, err error, pending bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, afterRunDiagnosticRecord{
		operation: operation,
		at:        at,
		err:       err,
		pending:   pending,
	})
}

func (e *afterRunDiagnosticExecution) snapshot() []afterRunDiagnosticRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]afterRunDiagnosticRecord(nil), e.records...)
}

type reportingAfterRunWorkspace struct {
	fakeWorkspaceBackend
	reportErr error
	called    bool
}

func (w *reportingAfterRunWorkspace) AfterRunReport(ctx context.Context, info workspace.Info, issue workspace.Issue) error {
	w.called = true
	w.AfterRun(ctx, info, issue)
	return w.reportErr
}

func TestFinishExecutionReportsAfterRunHookDiagnosticsNonBlocking(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name          string
		reportErr     error
		wantRecord    bool
		wantOperation string
		wantErrSubstr string
		wantErrIs     error
		forbidSubstr  string
	}{
		{
			name:       "success emits no diagnostic",
			reportErr:  nil,
			wantRecord: false,
		},
		{
			name: "project after_run failure emits sanitized diagnostic",
			reportErr: &workspace.HookError{
				Hook:     "after_run",
				Command:  "cleanup --token=secret-value",
				Dir:      "/private/worktree/path",
				ExitCode: 17,
				Output:   "secret-value customer-body",
				Err:      errors.New("exit status 17: secret-value"),
			},
			wantRecord:    true,
			wantOperation: "workspace.after_run",
			wantErrSubstr: "after_run (exit status 17)",
			wantErrIs:     workspace.ErrHookFailed,
			forbidSubstr:  "secret-value",
		},
		{
			name: "host after_run failure emits host diagnostic",
			reportErr: &workspace.HookError{
				Hook:     "host_after_run",
				Command:  "/usr/local/bin/host-cleanup.sh",
				ExitCode: 3,
				Output:   "docker prune failed",
				Err:      errors.New("exit status 3"),
			},
			wantRecord:    true,
			wantOperation: "workspace.host_after_run",
			wantErrSubstr: "host_after_run (exit status 3)",
			wantErrIs:     workspace.ErrHookFailed,
			forbidSubstr:  "docker prune",
		},
		{
			name:          "timeout preserves deadline exceeded",
			reportErr:     errors.Join(context.DeadlineExceeded, errors.New("private-token")),
			wantRecord:    true,
			wantOperation: "workspace.after_run",
			wantErrIs:     context.DeadlineExceeded,
			forbidSubstr:  "private-token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			execution := &afterRunDiagnosticExecution{}
			backend := &reportingAfterRunWorkspace{reportErr: tc.reportErr}
			r := &Runner{
				afterRunTimeout: time.Second,
				now:             func() time.Time { return fixedNow },
			}
			req := RunRequest{
				Execution: execution,
				Issue:     connector.Issue{ID: "work-1"},
			}

			if err := r.finishExecution(t.Context(), req, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-1"}, true); err != nil {
				t.Fatalf("finishExecution() error = %v, want nil (non-blocking)", err)
			}
			if !backend.called {
				t.Fatal("AfterRunReport() was not called")
			}

			records := execution.snapshot()
			if !tc.wantRecord {
				if len(records) != 0 {
					t.Fatalf("HostOperation records = %+v, want none", records)
				}
				return
			}
			if len(records) != 1 {
				t.Fatalf("HostOperation record count = %d, want 1 (%+v)", len(records), records)
			}
			got := records[0]
			if got.operation != tc.wantOperation {
				t.Fatalf("operation = %q, want %q", got.operation, tc.wantOperation)
			}
			if got.pending {
				t.Fatal("pending = true, want false")
			}
			if !got.at.Equal(fixedNow) {
				t.Fatalf("at = %v, want %v", got.at, fixedNow)
			}
			if tc.wantErrIs != nil && !errors.Is(got.err, tc.wantErrIs) {
				t.Fatalf("err = %v, want errors.Is(%v)", got.err, tc.wantErrIs)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(got.err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err = %q, want containing %q", got.err.Error(), tc.wantErrSubstr)
			}
			if tc.forbidSubstr != "" && strings.Contains(got.err.Error(), tc.forbidSubstr) {
				t.Fatalf("err = %q, must not contain %q", got.err.Error(), tc.forbidSubstr)
			}
		})
	}
}

func TestSSHNativeExecutionForwardsHostOperationDiagnostics(t *testing.T) {
	t.Parallel()

	execution := &afterRunDiagnosticExecution{}
	handler := NewSSHCallbackHandler(RunRequest{Execution: execution}, nil, nil, nil)

	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	server := NewSSHPeer(t.Context(), serverRead, serverWrite, handler)
	client := NewSSHPeer(t.Context(), clientRead, clientWrite, nil)
	t.Cleanup(func() {
		_ = clientWrite.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		_ = serverRead.Close()
		client.Close()
		server.Close()
	})

	remote := &sshNativeExecution{sshExecution: &sshExecution{peer: client}}
	at := time.Date(2026, 4, 15, 13, 0, 0, 0, time.UTC)
	remote.HostOperation("workspace.host_after_run", at, workspace.ErrHookFailed, false)

	records := execution.snapshot()
	if len(records) != 1 {
		t.Fatalf("forwarded HostOperation records = %d, want 1", len(records))
	}
	if records[0].operation != "workspace.host_after_run" || records[0].pending || records[0].err == nil {
		t.Fatalf("forwarded record = %+v", records[0])
	}
	if !strings.Contains(records[0].err.Error(), workspace.ErrHookFailed.Error()) {
		t.Fatalf("forwarded err = %q, want containing %q", records[0].err.Error(), workspace.ErrHookFailed.Error())
	}
}

func TestFinishExecutionReportsBothProjectAndHostAfterRunFailures(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 4, 15, 14, 0, 0, 0, time.UTC)
	execution := &afterRunDiagnosticExecution{}
	backend := &reportingAfterRunWorkspace{
		reportErr: errors.Join(
			&workspace.HookError{Hook: "after_run", ExitCode: 5, Output: "project-secret"},
			&workspace.HookError{Hook: "host_after_run", ExitCode: 9, Output: "host-secret"},
		),
	}
	r := &Runner{
		afterRunTimeout: time.Second,
		now:             func() time.Time { return fixedNow },
	}
	req := RunRequest{Execution: execution, Issue: connector.Issue{ID: "work-both"}}

	if err := r.finishExecution(t.Context(), req, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-BOTH"}, true); err != nil {
		t.Fatalf("finishExecution() error = %v, want nil", err)
	}
	records := execution.snapshot()
	if len(records) != 2 {
		t.Fatalf("HostOperation record count = %d, want 2 (%+v)", len(records), records)
	}
	if records[0].operation != "workspace.after_run" || !strings.Contains(records[0].err.Error(), "after_run (exit status 5)") {
		t.Fatalf("first record = %+v", records[0])
	}
	if records[1].operation != "workspace.host_after_run" || !strings.Contains(records[1].err.Error(), "host_after_run (exit status 9)") {
		t.Fatalf("second record = %+v", records[1])
	}
	for _, rec := range records {
		if strings.Contains(rec.err.Error(), "secret") {
			t.Fatalf("diagnostic leaked private output: %q", rec.err.Error())
		}
	}
}

func TestFinishExecutionDoesNotStallWhenSSHDiagnosticPeerBlocks(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	called := make(chan struct{}, 1)
	var closeOnce sync.Once
	unblock := func() { closeOnce.Do(func() { close(release) }) }

	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	server := NewSSHPeer(t.Context(), serverRead, serverWrite, func(context.Context, string, []json.RawMessage) (any, error) {
		select {
		case called <- struct{}{}:
		default:
		}
		<-release
		return nil, nil
	})
	client := NewSSHPeer(t.Context(), clientRead, clientWrite, nil)
	t.Cleanup(func() {
		unblock()
		_ = clientWrite.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		_ = serverRead.Close()
		client.Close()
		server.Close()
	})

	remote := &sshNativeExecution{
		sshExecution:      &sshExecution{peer: client},
		diagnosticTimeout: 50 * time.Millisecond,
	}
	backend := &reportingAfterRunWorkspace{
		reportErr: &workspace.HookError{Hook: "host_after_run", ExitCode: 2},
	}
	r := &Runner{afterRunTimeout: time.Second}

	done := make(chan error, 1)
	go func() {
		done <- r.finishExecution(t.Context(), RunRequest{Execution: remote, Issue: connector.Issue{ID: "work-stall"}}, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-STALL"}, true)
	}()

	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled peer handler was not invoked")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finishExecution() error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishExecution() stalled on blocked SSH diagnostic peer")
	}
}

func TestFinishExecutionDoesNotStallWhenSSHDiagnosticPipeIsUnread(t *testing.T) {
	t.Parallel()

	unreadServerRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	client := NewSSHPeer(t.Context(), clientRead, clientWrite, nil)
	t.Cleanup(func() {
		_ = unreadServerRead.Close()
		_ = clientWrite.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		client.Close()
	})

	remote := &sshNativeExecution{
		sshExecution:      &sshExecution{peer: client},
		diagnosticTimeout: 50 * time.Millisecond,
	}
	backend := &reportingAfterRunWorkspace{
		reportErr: &workspace.HookError{Hook: "host_after_run", ExitCode: 2},
	}
	r := &Runner{afterRunTimeout: time.Second}

	done := make(chan error, 1)
	go func() {
		done <- r.finishExecution(t.Context(), RunRequest{Execution: remote, Issue: connector.Issue{ID: "work-unread"}}, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-UNREAD"}, true)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finishExecution() error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishExecution() stalled on unread SSH diagnostic pipe")
	}
	if len(client.writer) != 0 {
		t.Fatalf("client writer slot still held after unread-pipe timeout")
	}
	client.mu.Lock()
	pending := len(client.pending)
	client.mu.Unlock()
	if pending != 0 {
		t.Fatalf("client pending RPCs = %d, want 0 after unread-pipe timeout", pending)
	}
}

type nonClosingDeadlineWriter struct {
	file *os.File
}

func (w nonClosingDeadlineWriter) Write(p []byte) (int, error) { return w.file.Write(p) }
func (w nonClosingDeadlineWriter) SetWriteDeadline(t time.Time) error {
	return w.file.SetWriteDeadline(t)
}

func TestFinishExecutionDoesNotStallWhenNonClosableOSPipeIsUnread(t *testing.T) {
	unreadServerRead, clientWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe(clientWrite): %v", err)
	}
	clientRead, serverWrite := io.Pipe()

	if err := clientWrite.SetWriteDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
	chunk := make([]byte, 64*1024)
	for {
		if _, err := clientWrite.Write(chunk); err != nil {
			break
		}
	}
	_ = clientWrite.SetWriteDeadline(time.Time{})

	client := NewSSHPeer(t.Context(), clientRead, nonClosingDeadlineWriter{file: clientWrite}, nil)
	t.Cleanup(func() {
		client.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		_ = unreadServerRead.Close()
		_ = clientWrite.Close()
	})

	remote := &sshNativeExecution{
		sshExecution:      &sshExecution{peer: client},
		diagnosticTimeout: 50 * time.Millisecond,
	}
	backend := &reportingAfterRunWorkspace{
		reportErr: &workspace.HookError{Hook: "host_after_run", ExitCode: 2},
	}
	r := &Runner{afterRunTimeout: time.Second}

	done := make(chan error, 1)
	go func() {
		done <- r.finishExecution(t.Context(), RunRequest{Execution: remote, Issue: connector.Issue{ID: "work-ospipe"}}, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-OSPIPE"}, true)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finishExecution() error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishExecution() stalled on unread non-closable OS pipe")
	}
	if len(client.writer) != 0 {
		t.Fatalf("client writer slot still held after non-closable OS pipe timeout")
	}
	client.mu.Lock()
	pending := len(client.pending)
	client.mu.Unlock()
	if pending != 0 {
		t.Fatalf("client pending RPCs = %d, want 0 after non-closable OS pipe timeout", pending)
	}
	drain := make([]byte, 64*1024)
	_ = unreadServerRead.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	for {
		if _, err := unreadServerRead.Read(drain); err != nil {
			break
		}
	}
	_ = unreadServerRead.SetReadDeadline(time.Time{})
	if err := client.send(t.Context(), sshMessage{ID: 999, Method: "execution.Ping"}); err != nil {
		t.Fatalf("subsequent send after draining pipe failed: %v", err)
	}
}

type blockingNoDeadlineWriter struct {
	release chan struct{}
}

func (w blockingNoDeadlineWriter) Write(p []byte) (int, error) {
	<-w.release
	return 0, io.ErrClosedPipe
}

func (w blockingNoDeadlineWriter) SetWriteDeadline(time.Time) error {
	return os.ErrNoDeadline
}

func TestFinishExecutionDoesNotStallWhenOutputReturnsErrNoDeadline(t *testing.T) {
	clientRead, serverWrite := io.Pipe()
	release := make(chan struct{})
	client := NewSSHPeer(t.Context(), clientRead, blockingNoDeadlineWriter{release: release}, nil)
	t.Cleanup(func() {
		close(release)
		client.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
	})

	remote := &sshNativeExecution{
		sshExecution:      &sshExecution{peer: client},
		diagnosticTimeout: 50 * time.Millisecond,
	}
	backend := &reportingAfterRunWorkspace{
		reportErr: &workspace.HookError{Hook: "host_after_run", ExitCode: 2},
	}
	r := &Runner{afterRunTimeout: time.Second}

	done := make(chan error, 1)
	go func() {
		done <- r.finishExecution(t.Context(), RunRequest{Execution: remote, Issue: connector.Issue{ID: "work-nodeadline"}}, backend, workspace.Info{Path: t.TempDir()}, workspace.Issue{Identifier: "DD-NODEADLINE"}, true)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("finishExecution() error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finishExecution() stalled when output returned os.ErrNoDeadline")
	}
	if err := client.Context().Err(); err != nil {
		t.Fatalf("client peer context canceled on non-interruptible diagnostic timeout: %v", err)
	}
}
