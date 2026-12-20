package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
)

type httpStatusError struct {
	status int
}

func (e httpStatusError) Error() string       { return fmt.Sprintf("http %d", e.status) }
func (e httpStatusError) HTTPStatusCode() int { return e.status }

type releaseSequenceScheduling struct {
	SchedulingSource
	results   []error
	calls     []string
	calledIDs []string
	forgot    []string
}

func (s *releaseSequenceScheduling) ForgetClaim(id string) {
	s.forgot = append(s.forgot, id)
}

func (s *releaseSequenceScheduling) ReleaseClaim(_ context.Context, id string, reason string) error {
	s.calls = append(s.calls, reason)
	s.calledIDs = append(s.calledIDs, id)
	if len(s.results) == 0 {
		return nil
	}
	err := s.results[0]
	s.results = s.results[1:]
	return err
}

func TestPendingClaimReleaseRetry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	issue := connector.Issue{ID: "wi_example", Identifier: "owner/repository#42", State: "In Progress"}

	for _, test := range []struct {
		name              string
		reason            string
		results           []error
		wantRetainedAfter bool
		retries           int
		wantFinalClaimed  bool
		wantCalls         int
	}{
		{
			name:              "transient deadline exceeded is retained and released on retry",
			reason:            "orchestrator_release",
			results:           []error{context.DeadlineExceeded, nil},
			wantRetainedAfter: true,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         2,
		},
		{
			name:              "multiple transient failures settle when claim is lost",
			reason:            runpkg.FinalStateOperatorStopped,
			results:           []error{context.DeadlineExceeded, context.DeadlineExceeded, ErrSchedulingClaimLost},
			wantRetainedAfter: true,
			retries:           2,
			wantFinalClaimed:  false,
			wantCalls:         3,
		},
		{
			name:              "authority unavailable settles immediately without retry",
			reason:            "orchestrator_release",
			results:           []error{runpkg.ErrExecutionAuthorityUnavailable},
			wantRetainedAfter: false,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         1,
		},
		{
			name:              "not found 404 settles immediately without retry",
			reason:            "dispatch_deferred",
			results:           []error{httpStatusError{status: http.StatusNotFound}},
			wantRetainedAfter: false,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         1,
		},
		{
			name:              "forbidden 403 settles immediately without retry",
			reason:            "orchestrator_release",
			results:           []error{httpStatusError{status: http.StatusForbidden}},
			wantRetainedAfter: false,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         1,
		},
		{
			name:              "conflict 409 is retained and retried",
			reason:            "orchestrator_release",
			results:           []error{httpStatusError{status: http.StatusConflict}, nil},
			wantRetainedAfter: true,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         2,
		},
		{
			name:              "rate limited 429 is retained and retried",
			reason:            "orchestrator_release",
			results:           []error{httpStatusError{status: http.StatusTooManyRequests}, nil},
			wantRetainedAfter: true,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         2,
		},
		{
			name:              "service unavailable 503 is retained and retried",
			reason:            "orchestrator_release",
			results:           []error{httpStatusError{status: http.StatusServiceUnavailable}, nil},
			wantRetainedAfter: true,
			retries:           1,
			wantFinalClaimed:  false,
			wantCalls:         2,
		},
		{
			name:              "persistent transient failure remains pending across ticks",
			reason:            "orchestrator_release",
			results:           []error{context.DeadlineExceeded, context.DeadlineExceeded},
			wantRetainedAfter: true,
			retries:           1,
			wantFinalClaimed:  true,
			wantCalls:         2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			scheduling := &releaseSequenceScheduling{results: append([]error(nil), test.results...)}
			o := &Orchestrator{scheduling: scheduling}
			state := &State{
				Claimed: map[string]Claimed{
					issue.ID: {Issue: issue, ClaimedAt: now},
				},
			}
			if test.reason == "orchestrator_release" {
				o.releaseTerminalAttemptClaim(t.Context(), state, issue, now)
			} else {
				_ = o.releaseClaimWithRetry(t.Context(), state, issue, issue.ID, test.reason)
			}
			if _, stillClaimed := state.Claimed[issue.ID]; stillClaimed {
				t.Fatal("state.Claimed should be cleared after release attempt")
			}
			pending, ok := state.pendingClaimReleases[issue.ID]
			if ok != test.wantRetainedAfter {
				t.Fatalf("after initial release: pending=%t want %t", ok, test.wantRetainedAfter)
			}
			if ok {
				if pending.Reason != test.reason {
					t.Fatalf("pending release = %+v, want Reason=%q", pending, test.reason)
				}
				if state.UnsettledWork() != 1 || state.clone().UnsettledWork() != 1 {
					t.Fatalf("UnsettledWork = %d (clone=%d), want 1", state.UnsettledWork(), state.clone().UnsettledWork())
				}
			}
			for i := range test.retries {
				o.retryPendingClaimReleases(t.Context(), state, now.Add(time.Duration(i+1)*time.Minute))
			}
			_, finalPending := state.pendingClaimReleases[issue.ID]
			if finalPending != test.wantFinalClaimed {
				t.Fatalf("after retries: pending=%t want %t", finalPending, test.wantFinalClaimed)
			}
			if len(scheduling.calls) != test.wantCalls {
				t.Fatalf("ReleaseClaim calls = %d, want %d (%v)", len(scheduling.calls), test.wantCalls, scheduling.calls)
			}
			for _, gotReason := range scheduling.calls {
				if gotReason != test.reason {
					t.Fatalf("ReleaseClaim reason = %q, want %q", gotReason, test.reason)
				}
			}
		})
	}
}

func TestRetryPendingClaimReleasesSkipsActiveOrDeferredWork(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	scheduling := &releaseSequenceScheduling{results: []error{errors.New("should not be called")}}
	o := &Orchestrator{scheduling: scheduling}
	state := &State{
		pendingClaimReleases: map[string]pendingClaimRelease{
			"wi_claimed":  {Issue: connector.Issue{ID: "wi_claimed"}, Reason: "orchestrator_release"},
			"wi_running":  {Issue: connector.Issue{ID: "wi_running"}, Reason: "orchestrator_release"},
			"wi_deferred": {Issue: connector.Issue{ID: "wi_deferred"}, Reason: "orchestrator_release"},
		},
		Claimed: map[string]Claimed{
			"wi_claimed": {},
		},
		Running: map[string]Running{
			"wi_running": {},
		},
		deferredCompletions: map[string]deferredCompletion{
			"wi_deferred": {},
		},
	}
	o.retryPendingClaimReleases(t.Context(), state, now)
	if len(scheduling.calls) != 0 {
		t.Fatalf("ReleaseClaim called %d times for active/deferred work", len(scheduling.calls))
	}
	if len(state.pendingClaimReleases) != 3 {
		t.Fatalf("pendingClaimReleases count = %d, want 3", len(state.pendingClaimReleases))
	}
	o.releaseClaim(state, "wi_running")
	if len(scheduling.forgot) != 0 {
		t.Fatalf("releaseClaim called ForgetClaim(%v) while release is pending", scheduling.forgot)
	}
}

func TestRetryPendingClaimReleasesBoundedPerTick(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	results := make([]error, 12)
	for i := range results {
		results[i] = httpStatusError{status: http.StatusServiceUnavailable}
	}
	scheduling := &releaseSequenceScheduling{results: results}
	o := &Orchestrator{scheduling: scheduling}
	state := &State{pendingClaimReleases: map[string]pendingClaimRelease{}}
	for i := range 10 {
		id := fmt.Sprintf("wi_%02d", i)
		state.pendingClaimReleases[id] = pendingClaimRelease{Issue: connector.Issue{ID: id}, Reason: "orchestrator_release"}
	}

	o.retryPendingClaimReleases(t.Context(), state, now)
	wantFirst := []string{"wi_00", "wi_01", "wi_02", "wi_03"}
	if !slices.Equal(scheduling.calledIDs, wantFirst) {
		t.Fatalf("first tick called = %v, want %v", scheduling.calledIDs, wantFirst)
	}

	scheduling.calledIDs = nil
	o.retryPendingClaimReleases(t.Context(), state, now.Add(time.Minute))
	wantSecond := []string{"wi_04", "wi_05", "wi_06", "wi_07"}
	if !slices.Equal(scheduling.calledIDs, wantSecond) {
		t.Fatalf("second tick called = %v, want %v", scheduling.calledIDs, wantSecond)
	}

	scheduling.calledIDs = nil
	o.retryPendingClaimReleases(t.Context(), state, now.Add(2*time.Minute))
	wantThird := []string{"wi_08", "wi_09", "wi_00", "wi_01"}
	if !slices.Equal(scheduling.calledIDs, wantThird) {
		t.Fatalf("third tick called = %v, want %v", scheduling.calledIDs, wantThird)
	}
}

func TestPendingClaimReleaseBlocksRetryAndDispatch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	issue := connector.Issue{ID: "wi_344", Identifier: "owner/repository#344", Title: "Fix settled reuse", State: "Rework", URL: "https://example.test/issues/344", AssignedToWorker: true}

	for _, tc := range []struct {
		name         string
		dueRetry     bool
		releaseError error
		wantReason   string
	}{
		{
			name:         "due retry waits until pending claim release settles",
			dueRetry:     true,
			releaseError: httpStatusError{status: http.StatusServiceUnavailable},
			wantReason:   dispatchSkipAlreadyClaimed,
		},
		{
			name:         "fresh candidate waits until pending claim release settles",
			dueRetry:     false,
			releaseError: context.DeadlineExceeded,
			wantReason:   dispatchSkipAlreadyClaimed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := normalizeConfig(Config{
				ActiveStates:        []string{"Todo", "In Progress", "Rework"},
				TerminalStates:      []string{"Done"},
				MaxConcurrentAgents: 2,
			})
			scheduling := &releaseSequenceScheduling{
				results: []error{tc.releaseError, nil},
			}
			o := &Orchestrator{
				cfg:        cfg,
				connector:  &autoPromoteTickConnector{},
				scheduling: scheduling,
				now:        func() time.Time { return now },
			}
			state := newState(cfg)
			state.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: now}

			if tc.dueRetry {
				if err := o.retryMachineFailureWithReceipt(t.Context(), &state, issue, 1, now, "machine failure", "", nil); err != nil {
					t.Fatalf("retryMachineFailureWithReceipt() error = %v", err)
				}
				retry := state.Retry[issue.ID]
				retry.DueAt = now.Add(-time.Second)
				state.Retry[issue.ID] = retry
			} else {
				o.releaseTerminalAttemptClaim(t.Context(), &state, issue, now)
			}

			if _, ok := state.pendingClaimReleases[issue.ID]; !ok {
				t.Fatal("expected pending claim release after transient failure")
			}

			planner := o.dispatchPlanner()
			if planner.dispatchable(issue, &state, now) {
				t.Fatal("dispatchable() = true while claim release is pending, want false")
			}

			var dispatched []dispatchAction
			var decisions []dispatchPlanDecision
			planner.plan(&state, []connector.Issue{issue}, now, dispatchPlanHooks{
				dispatch: func(action dispatchAction) bool {
					dispatched = append(dispatched, action)
					return true
				},
				decision: func(decision dispatchPlanDecision) {
					decisions = append(decisions, decision)
				},
			})
			if len(dispatched) != 0 {
				t.Fatalf("dispatched %d actions while claim release is pending, want 0", len(dispatched))
			}
			if len(decisions) == 0 || decisions[0].SkipReason != tc.wantReason {
				t.Fatalf("decisions = %+v, want SkipReason=%q", decisions, tc.wantReason)
			}
			if tc.dueRetry {
				if _, kept := state.Retry[issue.ID]; !kept {
					t.Fatal("due retry was dropped while claim release is pending")
				}
			}

			outcome := o.dispatchIssueWithGlobalGrant(t.Context(), &state, issue, 1, now, "", false, false, nil, nil)
			if outcome.dispatched || outcome.reason != tc.wantReason {
				t.Fatalf("dispatchIssueWithGlobalGrant() = %+v, want dispatched=false reason=%q", outcome, tc.wantReason)
			}

			o.releaseDeferredSchedulingClaimsWithReasons(t.Context(), &state, []connector.Issue{issue}, map[string]string{issue.ID: dispatchSkipAlreadyClaimed})
			if got := state.pendingClaimReleases[issue.ID].Reason; got != "orchestrator_release" {
				t.Fatalf("pendingClaimReleases reason overwritten to %q, want %q", got, "orchestrator_release")
			}
			if len(scheduling.calls) != 1 {
				t.Fatalf("releaseDeferredSchedulingClaimsWithReasons triggered extra ReleaseClaim calls: %d", len(scheduling.calls))
			}

			o.retryPendingClaimReleases(t.Context(), &state, now.Add(time.Minute))
			if _, stillPending := state.pendingClaimReleases[issue.ID]; stillPending {
				t.Fatal("pending claim release did not settle on retry")
			}

			dispatched = nil
			planner.plan(&state, []connector.Issue{issue}, now.Add(time.Minute), dispatchPlanHooks{
				dispatch: func(action dispatchAction) bool {
					dispatched = append(dispatched, action)
					return true
				},
			})
			if len(dispatched) != 1 {
				t.Fatalf("dispatched after release settled = %d, want 1", len(dispatched))
			}
		})
	}
}
