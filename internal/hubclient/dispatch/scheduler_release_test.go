package dispatch

import (
	"context"
	"testing"
	"time"

	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type releaseDeadlineExecution struct {
	executioncontract.Execution
	gotRemaining time.Duration
	gotReason    string
	retained     bool
	finishErr    error
}

func (e *releaseDeadlineExecution) RetainCompletion() {
	e.retained = true
}

func (e *releaseDeadlineExecution) FinishPrepared(ctx context.Context, reason string) error {
	e.gotReason = reason
	if deadline, ok := ctx.Deadline(); ok {
		e.gotRemaining = time.Until(deadline)
	}
	return e.finishErr
}

func TestReleaseClaimDeadlineExceedsFiveSeconds(t *testing.T) {
	t.Parallel()
	if defaultReleaseClaimTimeout < 30*time.Second {
		t.Fatalf("defaultReleaseClaimTimeout = %s, want >= 30s", defaultReleaseClaimTimeout)
	}
	exec := &releaseDeadlineExecution{}
	lease := tracker.NativeLease{
		ID:           "lease_example",
		WorkItemID:   "wi_example",
		FencingToken: 7,
	}
	scheduler := &Scheduler{
		claims: map[string]tracker.Lease{
			"wi_example": nativeTrackerLease(lease),
		},
		nativeClaims: map[string]nativeClaim{
			"wi_example": {
				lease:     lease,
				execution: exec,
			},
		},
		claimPolicies: map[string]claimPolicy{
			"wi_example": {},
		},
	}
	if err := scheduler.ReleaseClaim(t.Context(), "wi_example", "orchestrator_release"); err != nil {
		t.Fatalf("ReleaseClaim() error = %v", err)
	}
	if !exec.retained {
		t.Fatal("ReleaseClaim did not call RetainCompletion")
	}
	if exec.gotReason != "orchestrator_release" {
		t.Fatalf("FinishPrepared reason = %q, want %q", exec.gotReason, "orchestrator_release")
	}
	if exec.gotRemaining < 20*time.Second {
		t.Fatalf("FinishPrepared context remaining = %s, want >= 20s", exec.gotRemaining)
	}
	if len(scheduler.claims) != 0 || len(scheduler.nativeClaims) != 0 {
		t.Fatalf("claims not cleared after release: claims=%d nativeClaims=%d", len(scheduler.claims), len(scheduler.nativeClaims))
	}
}
