package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
)

func TestCancellationFirstCause(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		cause  error
		reason string
	}{
		{"operator", ErrOperatorStopped, "operator_stopped"},
		{"lane", ErrLaneRevoked, "lane_revoked"},
		{"merge", ErrMergeRevoked, "merge_revoked"},
		{"CI", ErrCIUnavailable, "ci_unavailable"},
		{"startup", ErrMergeWorkerStartupTimeout, "merge_worker_startup_timeout"},
		{"merge duration", ErrMergeWorkerDurationExceeded, "merge_worker_duration_exceeded"},
		{"session duration", ErrSessionDurationExceeded, "session_duration_exceeded"},
		{"session turn limit", ErrSessionTurnLimitExceeded, "session_turn_limit_exceeded"},
		{"turn duration", ErrTurnDurationExceeded, "turn_duration_exceeded"},
		{"memory", ErrSessionMemoryCeilingExceeded, "session_memory_ceiling_exceeded"},
		{"deadline", context.DeadlineExceeded, "deadline_exceeded"},
		{"shutdown", context.Canceled, "context_cancelled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancelCause(t.Context())
			first := NewCancellationCause(tt.cause, "test.initiator")
			cancel(first)
			cancel(NewCancellationCause(context.Canceled, "test.cleanup"))
			err := preserveCancellation(ctx, fmt.Errorf("stream turn: %w", context.Canceled), "test.backend")
			err = preserveCancellation(ctx, err, "test.completion")
			if got := firstCancellationCause(err, ErrOperatorStopped, "later.stop"); got != first {
				t.Fatalf("session finalization replaced first cause with %v", got)
			}
			var got *CancellationCause
			if !errors.As(err, &got) || got != first || got.Reason != tt.reason || !errors.Is(err, tt.cause) {
				t.Fatalf("cancellation = %v, want first cause %v", err, first)
			}
			if len(cancellationAttrs(err)) != 4 {
				t.Fatalf("missing cancellation log attributes: %v", cancellationAttrs(err))
			}
		})
	}
}

func TestCancellationDoesNotInventFailureOrExposeCause(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"success", nil, false},
		{"ordinary error", errors.New("failure"), false},
		{"cleanup deadline", errors.Join(ErrWorkerProcessReap, context.DeadlineExceeded), false},
		{"cleanup cancellation", errors.Join(ErrWorkerProcessReap, context.Canceled), false},
		{"workspace ownership deadline", errors.Join(ErrWorkspacePreparation, context.DeadlineExceeded), false},
		{"workspace ownership cancellation", errors.Join(ErrWorkspacePreparation, context.Canceled), false},
		{"backend cancellation", context.Canceled, true},
		{"backend deadline", context.DeadlineExceeded, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := preserveCancellation(t.Context(), tt.err, "runner.agent_backend")
			var cause *CancellationCause
			if errors.As(err, &cause) != tt.want || !errors.Is(err, tt.err) {
				t.Fatalf("preserveCancellation() = %v", err)
			}
		})
	}
	cause := NewCancellationCause(fmt.Errorf("private token: %w", context.Canceled), "test.source")
	data, err := json.Marshal(cause)
	if err != nil || strings.Contains(string(data)+cause.Error(), "private token") {
		t.Fatalf("cancellation serialization exposed underlying details: %s, %v", data, err)
	}
	if !errors.Is(NewCancellationCause(nil, "test.source"), context.Canceled) {
		t.Fatal("nil cancellation must retain context.Canceled semantics")
	}
	if got := firstCancellationCause(nil, ErrOperatorStopped, "test.source"); got.Reason != "operator_stopped" {
		t.Fatalf("unattributed session cause = %v", got)
	}
}

func TestFinishSessionAfterCancellation(t *testing.T) {
	t.Parallel()
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrOperatorStopped, ErrLaneRevoked} {
		t.Run(cause.Error(), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(cause)
			sessions := &cancellationSessionStore{}
			r := &Runner{store: sessions, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			err := r.finishSession(ctx, 5782, true, 4885, connector.Issue{ID: "issue"}, time.Now(), time.Now(), RunResult{FinalState: FinalStateFailed}, "model", "codex", 1, AgentTurnResult{ThreadID: "thread", SessionID: "session"}, 0)
			if err != nil {
				t.Fatalf("finishSession() = %v", err)
			}
			if !sessions.bounded || sessions.finishCalls != 1 {
				t.Fatalf("session finalization: bounded=%v, writes=%d", sessions.bounded, sessions.finishCalls)
			}
		})
	}
}

func TestCancellationProcessReapAttribution(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		cause error
		want  string
	}{
		{context.Canceled, "context_cancelled:test.source"},
		{context.DeadlineExceeded, "deadline_exceeded:test.source"},
		{ErrOperatorStopped, "operator_stopped:test.source"},
		{ErrLaneRevoked, "lane_revoked:test.source"},
		{ErrSessionDurationExceeded, "maximum_session_lifetime_exceeded"},
		{ErrTurnDurationExceeded, "maximum_turn_lifetime_exceeded"},
	} {
		t.Run(tt.cause.Error(), func(t *testing.T) {
			t.Parallel()
			cause := NewCancellationCause(tt.cause, "test.source")
			if got := workerProcessReapReason(t.Context(), cause); got != tt.want {
				t.Fatalf("workerProcessReapReason() = %q, want %q", got, tt.want)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(NewCancellationCause(ErrOperatorStopped, "later.stop"))
			if got := workerProcessReapReason(ctx, cause); got != tt.want {
				t.Fatalf("later parent cancellation replaced first reap reason with %q", got)
			}
		})
	}
}

type cancellationSessionStore struct {
	fakeSessionStore
	bounded bool
}

func (s *cancellationSessionStore) FinishSession(ctx context.Context, id int64, attrs store.SessionFinish) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, s.bounded = ctx.Deadline()
	return s.fakeSessionStore.FinishSession(ctx, id, attrs)
}

func TestCancellationDuringDispatchPacing(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		cause     error
		source    string
		retryable bool
	}{
		{name: "parent cancellation", cause: context.Canceled, source: "runner.dispatch_pacer", retryable: true},
		{name: "deadline", cause: context.DeadlineExceeded, source: "runner.dispatch_pacer", retryable: true},
		{name: "operator", cause: NewCancellationCause(ErrOperatorStopped, "operator.stop_run"), source: "operator.stop_run"},
		{name: "lane", cause: NewCancellationCause(ErrLaneRevoked, "orchestrator.lane_revocation"), source: "orchestrator.lane_revocation"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			pacer := NewStartupDispatchPacer(StartupDispatchPacerConfig{
				MaxStartsPerSecond: 1,
				RampStarts:         2,
				Sleep: func(ctx context.Context, _ time.Duration) error {
					cancel(tt.cause)
					return ctx.Err()
				},
			})
			if err := pacer.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			var calls []string
			var logs bytes.Buffer
			supervisor, err := NewSupervisor(orderRecordingBackend{order: &calls}, SupervisorConfig{
				DispatchPacer: pacer,
				Logger:        slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			completion := supervisor.Run(ctx, RunRequest{Issue: connector.Issue{ID: "queued-worker"}})
			var cause *CancellationCause
			if !errors.As(completion.Err, &cause) || cause.Source != tt.source || !errors.Is(completion.Err, tt.cause) {
				t.Fatalf("pacing cancellation = %v, want source %s", completion.Err, tt.source)
			}
			if len(calls) != 0 || completion.Retryable != tt.retryable {
				t.Fatalf("backend calls = %v, retryable = %v", calls, completion.Retryable)
			}
			if !strings.Contains(logs.String(), "cancellation_source="+tt.source) {
				t.Fatalf("completion log lacks pacing attribution: %s", logs.String())
			}
		})
	}
}

func TestSleepInhibitorCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		platform, name string
		args           []string
	}{
		{"darwin", "caffeinate", []string{"-i", "-w", strconv.Itoa(os.Getpid())}},
		{"linux", "systemd-inhibit", []string{"--what=sleep", "--mode=block", "--who=Detent", "--why=Runner job", "cat"}},
		{"windows", "", nil},
	} {
		t.Run(tt.platform, func(t *testing.T) {
			name, args := sleepInhibitorCommand(tt.platform)
			if name != tt.name || strings.Join(args, "|") != strings.Join(tt.args, "|") {
				t.Fatalf("command = %s %v", name, args)
			}
		})
	}
}

func TestKeepAwakeProblems(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			r := &Runner{logger: slog.Default(), sleepInhibitor: func(_ context.Context, report func()) (func(), error) {
				if fail {
					return nil, errors.New("inhibitor unavailable")
				}
				return func() {}, nil
			}}
			release := r.keepAwake(t.Context())
			if got := len(r.Problems()) > 0; got != fail {
				t.Fatalf("has problems=%v want=%v", got, fail)
			}
			release()
			if len(r.Problems()) != 0 {
				t.Fatal("finished job retained sleep diagnostic")
			}
		})
	}
}

func TestSleepInhibitorProcess(t *testing.T) {
	if os.Getenv("DETENT_TEST_SLEEP_INHIBITOR") != "1" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func TestSleepInhibitorRelease(t *testing.T) {
	for _, platform := range []string{"darwin", "linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			var process *exec.Cmd
			command := func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				process = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSleepInhibitorProcess$")
				process.Env = append(os.Environ(), "DETENT_TEST_SLEEP_INHIBITOR=1")
				return process
			}
			release, err := startSleepInhibitor(t.Context(), platform, command)
			if err != nil {
				t.Fatal(err)
			}
			if platform != "windows" && (process == nil || process.Process == nil) {
				t.Fatal("inhibitor did not start")
			}
			release()
			if process != nil && process.ProcessState == nil {
				t.Fatal("inhibitor was not reaped")
			}
		})
	}
}
