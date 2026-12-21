package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/store"
)

type stubStaleFenceError struct{}

func (stubStaleFenceError) Error() string           { return "stale_fencing_token" }
func (stubStaleFenceError) StaleFencingToken() bool { return true }

type stubTerminalExecution struct {
	Execution
	finished bool
}

func (s stubTerminalExecution) TerminalFinished() bool { return s.finished }

type stubSessionFinishStore struct {
	SessionStore
	finish func(context.Context, int64, store.SessionFinish) error
}

func (s stubSessionFinishStore) FinishSession(ctx context.Context, id int64, finish store.SessionFinish) error {
	return s.finish(ctx, id, finish)
}

func TestSSHCallbacksStaleTerminalFinishSemantics(t *testing.T) {
	t.Parallel()

	t.Run("pure_stale_terminal_finish_clears_session", func(t *testing.T) {
		t.Parallel()
		calls := 0
		r := &Runner{store: stubSessionFinishStore{
			finish: func(context.Context, int64, store.SessionFinish) error {
				calls++
				return errors.Join(ErrExecutionAuthorityUnavailable, stubStaleFenceError{})
			},
		}}
		cb := r.SSHRunCallbacks(RunRequest{Execution: stubTerminalExecution{finished: true}})
		cb.active[101] = callbackSession{UsageUpdate: UsageUpdate{DetentSessionID: 101}}
		if err := cb.Finish(t.Context(), time.Now().UTC()); err != nil {
			t.Fatalf("Finish() = %v, want nil for stale terminal finish", err)
		}
		if calls != 1 || len(cb.active) != 0 {
			t.Fatalf("calls=%d remaining=%d, want 1 and 0", calls, len(cb.active))
		}
	})

	t.Run("pre_terminal_stale_finish_preserves_authority_error", func(t *testing.T) {
		t.Parallel()
		r := &Runner{store: stubSessionFinishStore{
			finish: func(context.Context, int64, store.SessionFinish) error {
				return errors.Join(ErrExecutionAuthorityUnavailable, stubStaleFenceError{})
			},
		}}
		cb := r.SSHRunCallbacks(RunRequest{Execution: stubTerminalExecution{finished: false}})
		cb.active[102] = callbackSession{UsageUpdate: UsageUpdate{DetentSessionID: 102}}
		err := cb.Finish(t.Context(), time.Now().UTC())
		if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
			t.Fatalf("Finish() = %v, want ErrExecutionAuthorityUnavailable", err)
		}
		if len(cb.active) != 1 {
			t.Fatalf("remaining=%d, want 1", len(cb.active))
		}
	})

	t.Run("non_stale_authority_refusal_is_preserved_after_terminal_finish", func(t *testing.T) {
		t.Parallel()
		r := &Runner{store: stubSessionFinishStore{
			finish: func(context.Context, int64, store.SessionFinish) error {
				return errors.Join(ErrExecutionAuthorityUnavailable, errors.New("forbidden"))
			},
		}}
		cb := r.SSHRunCallbacks(RunRequest{Execution: stubTerminalExecution{finished: true}})
		cb.active[103] = callbackSession{UsageUpdate: UsageUpdate{DetentSessionID: 103}}
		err := cb.Finish(t.Context(), time.Now().UTC())
		if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
			t.Fatalf("Finish() = %v, want ErrExecutionAuthorityUnavailable", err)
		}
		if len(cb.active) != 1 {
			t.Fatalf("remaining=%d, want 1", len(cb.active))
		}
	})

	t.Run("mixed_stale_terminal_finish_and_other_failure_preserves_real_error_in_both_orders", func(t *testing.T) {
		t.Parallel()
		reapErr := errors.New("worker reap failed")
		for range 20 {
			r := &Runner{store: stubSessionFinishStore{
				finish: func(_ context.Context, id int64, _ store.SessionFinish) error {
					if id == 201 {
						return errors.Join(ErrExecutionAuthorityUnavailable, stubStaleFenceError{})
					}
					return reapErr
				},
			}}
			cb := r.SSHRunCallbacks(RunRequest{Execution: stubTerminalExecution{finished: true}})
			cb.active[201] = callbackSession{UsageUpdate: UsageUpdate{DetentSessionID: 201}}
			cb.active[202] = callbackSession{UsageUpdate: UsageUpdate{DetentSessionID: 202}}
			err := cb.Finish(t.Context(), time.Now().UTC())
			if !errors.Is(err, reapErr) {
				t.Fatalf("Finish() = %v, want preserved %v", err, reapErr)
			}
			if errors.Is(err, ErrExecutionAuthorityUnavailable) {
				t.Fatalf("Finish() = %v, stale terminal error should be cleared while preserving reap error", err)
			}
			if _, ok := cb.active[201]; ok {
				t.Fatal("stale-finished session 201 remained active")
			}
			if _, ok := cb.active[202]; !ok {
				t.Fatal("failed session 202 was removed")
			}
		}
	})
}
