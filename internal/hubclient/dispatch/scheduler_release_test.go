package dispatch

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	hubapi "github.com/digitaldrywood/detent/internal/hubclient/api"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type releaseDeadlineExecution struct {
	executioncontract.Execution
	gotRemaining time.Duration
	gotReason    string
	retained     bool
	cancelledErr error
	finishErr    error
}

func (e *releaseDeadlineExecution) RetainCompletion() {
	e.retained = true
}

func (e *releaseDeadlineExecution) Cancel(cause error) {
	e.cancelledErr = cause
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

func TestDefinitiveReleaseFailureClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"not found 404", &hubapi.APIError{Status: http.StatusNotFound, Code: "not_found"}, true},
		{"forbidden 403", &hubapi.APIError{Status: http.StatusForbidden, Code: "forbidden"}, true},
		{"unauthorized 401", &hubapi.APIError{Status: http.StatusUnauthorized, Code: "unauthorized"}, true},
		{"gone 410", &hubapi.APIError{Status: http.StatusGone, Code: "idempotency_expired"}, true},
		{"conflict 409", &hubapi.APIError{Status: http.StatusConflict, Code: "idempotency_conflict"}, false},
		{"request timeout 408", &hubapi.APIError{Status: http.StatusRequestTimeout, Code: "timeout"}, false},
		{"rate limited 429", &hubapi.APIError{Status: http.StatusTooManyRequests, Code: "rate_limited"}, false},
		{"service unavailable 503", &hubapi.APIError{Status: http.StatusServiceUnavailable, Code: "unavailable"}, false},
		{"deadline exceeded", context.DeadlineExceeded, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := definitiveReleaseFailure(test.err); got != test.want {
				t.Fatalf("definitiveReleaseFailure(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

func TestReleaseClaimReconcilesDefinitiveExecutionFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		finishErr     error
		wantCleared   bool
		wantCancelled bool
		wantAuthority bool
	}{
		{
			name:          "404 not_found cancels execution and clears local claim",
			finishErr:     &hubapi.APIError{Status: http.StatusNotFound, Code: "not_found"},
			wantCleared:   true,
			wantCancelled: true,
			wantAuthority: true,
		},
		{
			name:          "409 idempotency_conflict retains execution and local claim",
			finishErr:     &hubapi.APIError{Status: http.StatusConflict, Code: "idempotency_conflict"},
			wantCleared:   false,
			wantCancelled: false,
			wantAuthority: false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			exec := &releaseDeadlineExecution{finishErr: test.finishErr}
			lease := tracker.NativeLease{ID: "lease_example", WorkItemID: "wi_example", FencingToken: 7}
			scheduler := &Scheduler{
				claims:        map[string]tracker.Lease{"wi_example": nativeTrackerLease(lease)},
				nativeClaims:  map[string]nativeClaim{"wi_example": {lease: lease, execution: exec}},
				claimPolicies: map[string]claimPolicy{"wi_example": {}},
			}
			err := scheduler.ReleaseClaim(t.Context(), "wi_example", "orchestrator_release")
			if errors.Is(err, runner.ErrExecutionAuthorityUnavailable) != test.wantAuthority {
				t.Fatalf("ErrExecutionAuthorityUnavailable = %t (err=%v), want %t", errors.Is(err, runner.ErrExecutionAuthorityUnavailable), err, test.wantAuthority)
			}
			if (exec.cancelledErr != nil) != test.wantCancelled {
				t.Fatalf("cancelled = %v, want %t", exec.cancelledErr, test.wantCancelled)
			}
			cleared := len(scheduler.claims) == 0 && len(scheduler.nativeClaims) == 0 && len(scheduler.claimPolicies) == 0
			if cleared != test.wantCleared {
				t.Fatalf("cleared = %t (claims=%d native=%d), want %t", cleared, len(scheduler.claims), len(scheduler.nativeClaims), test.wantCleared)
			}
		})
	}
}

func TestIsDefinitiveAuthorityLoss(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "execution authority unavailable", err: runner.ErrExecutionAuthorityUnavailable, want: true},
		{name: "wrapped execution authority unavailable", err: errors.Join(runner.ErrExecutionAuthorityUnavailable, errors.New("expired")), want: true},
		{name: "policy mismatch", err: &hubapi.APIError{Status: http.StatusConflict, Code: "policy_mismatch"}, want: true},
		{name: "selector no match", err: &hubapi.APIError{Status: http.StatusConflict, Code: "selector_no_match"}, want: true},
		{name: "stale fencing token", err: &hubapi.APIError{Status: http.StatusConflict, Code: "stale_fencing_token"}, want: true},
		{name: "transient unavailable", err: ErrUnavailable, want: false},
		{name: "503 unavailable", err: &hubapi.APIError{Status: http.StatusServiceUnavailable, Code: "unavailable"}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := isDefinitiveAuthorityLoss(test.err); got != test.want {
				t.Fatalf("isDefinitiveAuthorityLoss(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

func TestNativeLeaseHasAttempt(t *testing.T) {
	t.Parallel()
	lease := tracker.NativeLease{ID: "lease_example", WorkItemID: "wi_example", FencingToken: 7}
	for _, test := range []struct {
		name     string
		attempts []tracker.NativeAttempt
		want     bool
	}{
		{
			name:     "no attempts",
			attempts: nil,
			want:     false,
		},
		{
			name: "attempt on earlier lease or generation",
			attempts: []tracker.NativeAttempt{
				{NativeRunData: tracker.NativeRunData{LeaseID: "lease_other", FencingToken: 7}},
				{NativeRunData: tracker.NativeRunData{LeaseID: "lease_example", FencingToken: 6}},
			},
			want: false,
		},
		{
			name: "matching lease and generation",
			attempts: []tracker.NativeAttempt{
				{NativeRunData: tracker.NativeRunData{LeaseID: "lease_example", FencingToken: 7}, Status: "interrupted"},
			},
			want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := nativeLeaseHasAttempt(lease, tracker.NativeRecovery{Attempts: test.attempts})
			if got != test.want {
				t.Fatalf("nativeLeaseHasAttempt() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestAdoptClaimRefusesReleasingOrBoundNativeClaim(t *testing.T) {
	t.Parallel()
	lease := tracker.NativeLease{
		ID:           "lease_example",
		WorkItemID:   "wi_example",
		FencingToken: 7,
	}
	issue := connector.Issue{ID: "wi_example", Identifier: "owner/repository#344", State: "Rework"}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		setup          func(s *Scheduler)
		wantClaimLost  bool
		wantRetained   bool
		releaseAfterOK bool
	}{
		{
			name: "fresh native claim is not refused as lost",
			setup: func(s *Scheduler) {
				s.claims[issue.ID] = nativeTrackerLease(lease)
				s.nativeClaims[issue.ID] = nativeClaim{lease: lease}
			},
			wantClaimLost: false,
		},
		{
			name: "transient ReleaseClaim failure blocks AdoptClaim reuse",
			setup: func(s *Scheduler) {
				exec := &releaseDeadlineExecution{finishErr: &hubapi.APIError{Status: http.StatusServiceUnavailable, Code: "unavailable"}}
				s.claims[issue.ID] = nativeTrackerLease(lease)
				s.nativeClaims[issue.ID] = nativeClaim{lease: lease, execution: exec}
				if err := s.ReleaseClaim(t.Context(), issue.ID, "orchestrator_release"); err == nil {
					t.Fatal("initial ReleaseClaim() = nil, want transient error")
				}
				if !exec.retained {
					t.Fatal("initial ReleaseClaim did not call RetainCompletion")
				}
				exec.finishErr = nil
			},
			wantClaimLost:  true,
			wantRetained:   true,
			releaseAfterOK: true,
		},
		{
			name: "releasing native claim without execution refuses AdoptClaim",
			setup: func(s *Scheduler) {
				s.claims[issue.ID] = nativeTrackerLease(lease)
				s.nativeClaims[issue.ID] = nativeClaim{lease: lease, releasing: true}
			},
			wantClaimLost: true,
		},
		{
			name: "lost native claim refuses AdoptClaim",
			setup: func(s *Scheduler) {
				s.claims[issue.ID] = nativeTrackerLease(lease)
				s.nativeClaims[issue.ID] = nativeClaim{lease: lease, lost: true}
			},
			wantClaimLost: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &Scheduler{
				claims:        map[string]tracker.Lease{},
				nativeClaims:  map[string]nativeClaim{},
				claimPolicies: map[string]claimPolicy{},
			}
			tc.setup(s)

			_, err := s.AdoptClaim(t.Context(), issue, now)
			if tc.wantClaimLost {
				if !errors.Is(err, orchestrator.ErrSchedulingClaimLost) {
					t.Fatalf("AdoptClaim() error = %v, want %v", err, orchestrator.ErrSchedulingClaimLost)
				}
			} else if errors.Is(err, orchestrator.ErrSchedulingClaimLost) {
				t.Fatalf("AdoptClaim() error = %v, did not want ErrSchedulingClaimLost", err)
			}

			if tc.wantRetained {
				if _, ok := s.nativeClaims[issue.ID]; !ok {
					t.Fatal("releasing claim was evicted before retry succeeded")
				}
			}
			if tc.releaseAfterOK {
				if err := s.ReleaseClaim(t.Context(), issue.ID, "orchestrator_release"); err != nil {
					t.Fatalf("retry ReleaseClaim() error = %v, want nil", err)
				}
				if _, ok := s.nativeClaims[issue.ID]; ok {
					t.Fatal("claim remained after retry ReleaseClaim succeeded")
				}
			}
		})
	}
}
