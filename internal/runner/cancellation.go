package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

type CancellationCause struct {
	Reason string `json:"reason"`
	Source string `json:"source"`
	Err    error  `json:"-"`
}

func (c *CancellationCause) Error() string {
	return fmt.Sprintf("worker cancellation: %s (source: %s)", c.Reason, c.Source)
}

func (c *CancellationCause) Unwrap() error {
	return c.Err
}

func (c *CancellationCause) IsAvailabilityInterruption() bool {
	return c != nil && c.Reason == "context_cancelled" && c.Source == "runner.availability"
}

func IsAvailabilityInterruption(err error) bool {
	var cause *CancellationCause
	return errors.Is(err, context.Canceled) && errors.As(err, &cause) && cause.IsAvailabilityInterruption()
}

func NewCancellationCause(cause error, source string) *CancellationCause {
	var first *CancellationCause
	if errors.As(cause, &first) {
		return first
	}
	reason := "unclassified_cancellation"
	if cause == nil || errors.Is(cause, context.Canceled) {
		reason = "context_cancelled"
	}
	for _, candidate := range []struct {
		err    error
		reason string
	}{
		{ErrOperatorStopped, "operator_stopped"},
		{ErrExecutionAuthorityUnavailable, "execution_authority_unavailable"},
		{ErrLaneRevoked, "lane_revoked"},
		{ErrMergeRevoked, "merge_revoked"},
		{ErrCIUnavailable, "ci_unavailable"},
		{ErrMergeWorkerStartupTimeout, "merge_worker_startup_timeout"},
		{ErrMergeWorkerDurationExceeded, "merge_worker_duration_exceeded"},
		{ErrSessionDurationExceeded, "session_duration_exceeded"},
		{ErrSessionTurnLimitExceeded, "session_turn_limit_exceeded"},
		{ErrTurnDurationExceeded, "turn_duration_exceeded"},
		{ErrSessionMemoryCeilingExceeded, "session_memory_ceiling_exceeded"},
		{context.DeadlineExceeded, "deadline_exceeded"},
	} {
		if errors.Is(cause, candidate.err) {
			reason = candidate.reason
			break
		}
	}
	if cause == nil {
		cause = context.Canceled
	}
	return &CancellationCause{Reason: reason, Source: source, Err: cause}
}

func preserveCancellation(ctx context.Context, err error, source string) error {
	if err == nil {
		return nil
	}
	var first *CancellationCause
	if errors.As(err, &first) {
		return err
	}
	if cause := context.Cause(ctx); cause != nil {
		return errors.Join(NewCancellationCause(sanitizeGuardCancellation(err, cause), source), err)
	}
	if !errors.Is(err, ErrWorkerProcessReap) && !errors.Is(err, ErrWorkspacePreparation) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return errors.Join(NewCancellationCause(err, source), err)
	}
	return err
}

func UnretiredProviderSession(err error) bool {
	var timeout *sessiontimeout.Error
	return errors.Is(err, ErrProviderSessionUnretired) ||
		(errors.Is(err, ErrWorkerProcessReap) && errors.As(err, &timeout))
}

func sanitizeGuardCancellation(primary, cause error) error {
	if cause == nil || UnretiredProviderSession(primary) || UnretiredProviderSession(cause) || !UnretiredProviderSession(errors.Join(primary, cause)) {
		return cause
	}
	return stripWorkerProcessReap(cause)
}

func stripWorkerProcessReap(err error) error {
	if err == nil || !errors.Is(err, ErrWorkerProcessReap) {
		return err
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		parts := multi.Unwrap()
		cleaned := make([]error, 0, len(parts))
		for _, part := range parts {
			if part != nil {
				cleaned = append(cleaned, stripWorkerProcessReap(part))
			}
		}
		return errors.Join(cleaned...)
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		if inner := single.Unwrap(); inner != nil && errors.Is(inner, ErrWorkerProcessReap) {
			if _, ok := inner.(interface{ Unwrap() []error }); ok {
				return stripWorkerProcessReap(inner)
			}
			if _, ok := inner.(interface{ Unwrap() error }); ok {
				return stripWorkerProcessReap(inner)
			}
		}
	}
	return errors.New(err.Error())
}

func StopProviderSupervision(execution Execution, err error) bool {
	if !UnretiredProviderSession(err) {
		return false
	}
	if owner, ok := execution.(interface{ Cancel(error) }); ok {
		owner.Cancel(err)
	}
	return true
}

func executionCancellation(req RunRequest) error {
	if req.executionCancellation == nil {
		return nil
	}
	cause := req.executionCancellation()
	if errors.Is(cause, ErrOperatorStopped) {
		return cause
	}
	return nil
}

func cancellationAttrs(err error) []any {
	var cause *CancellationCause
	if !errors.As(err, &cause) {
		return nil
	}
	return []any{"cancellation_reason", cause.Reason, "cancellation_source", cause.Source}
}

func firstCancellationCause(err error, cause error, source string) *CancellationCause {
	var first *CancellationCause
	if errors.As(err, &first) {
		return first
	}
	return NewCancellationCause(cause, source)
}
