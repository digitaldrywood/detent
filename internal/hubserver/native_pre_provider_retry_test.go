package hubserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type preProviderReceiptExecution struct {
	runner.Execution
	receipt *tracker.NativeRetryReceipt
}

func (e preProviderReceiptExecution) RetryReceipt() *tracker.NativeRetryReceipt {
	if e.receipt == nil {
		return nil
	}
	copyReceipt := *e.receipt
	return &copyReceipt
}

type preProviderRefusalBackend struct {
	err error
}

func (b preProviderRefusalBackend) Run(context.Context, runner.RunRequest) (runner.RunResult, error) {
	return runner.RunResult{}, b.err
}

func TestPreProviderIdenticalRefusalBackoffEndToEnd(t *testing.T) {
	t.Parallel()
	f := newDispatchGuardFixture(t)
	f.release(t)

	// Deterministic jitter: subtract 4/5 of maxOffset (= delay/10), producing
	// exact whole-second growing delays: 9s, 18s, 36s, 72s, 144s, 270s, 270s.
	f.service.config.RetryJitter = func(maxOffset time.Duration) time.Duration {
		return maxOffset * 4 / 5
	}

	setNow := func(at time.Time) {
		f.mu.Lock()
		f.now = at.UTC()
		f.mu.Unlock()
	}
	currentNow := func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}

	r1 := prepareRunner(t, f.nativeFixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r1.enroll(t)
	r2 := prepareRunner(t, f.nativeFixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r2.enroll(t)

	heartbeat := func(r runnerFixture) {
		t.Helper()
		reportRunnerCapacity(t, f.service, f.base, r.redemption.Credential, r.binding.MachineID, r.redemption.DisplayName, r.redemption.BackendIsolation, r.redemption.Capacity)
		at := currentNow()
		ctx := tracker.NativeAdmissionContext{ObservedAt: at, PolicyID: f.policy, WorkflowStates: []string{"Todo", "Fixing"}}
		payload := map[string]any{
			"display_name":      r.redemption.DisplayName,
			"capacity":          r.redemption.Capacity,
			"version":           "test",
			"backend_isolation": r.redemption.BackendIsolation,
			"admission":         map[string]any{"context": ctx, "runner_revision": 1},
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, payload), http.StatusOK)
	}
	heartbeat(r1)
	heartbeat(r2)

	// Seed a second unrelated work item so we can verify unrelated healthy work
	// stays claimable and does not disturb the failing item's streak.
	unrelated := f.create(t, "unrelated-healthy-work")

	newSupervisor := func(logs *bytes.Buffer) *runner.Supervisor {
		t.Helper()
		sup, err := runner.NewSupervisor(preProviderRefusalBackend{
			err: errors.Join(runner.ErrExecutionAuthorityUnavailable, errors.New("provider execution identity differs from its dispatch reservation: model")),
		}, runner.SupervisorConfig{
			FailureRetryBaseDelay: 10 * time.Second,
			MaxRetryBackoff:       5 * time.Minute,
			OverloadRetryDelay:    45 * time.Second,
			Now:                   currentNow,
			Logger:                slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		if err != nil {
			t.Fatal(err)
		}
		return sup
	}

	claim := func(r runnerFixture, item tracker.NativeWorkItemID) (tracker.NativeLease, int) {
		t.Helper()
		resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, tracker.NativeClaim{
			PolicyID: f.policy, WorkItemID: item, MachineID: r.binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration"},
		})
		if resp.Code != http.StatusOK {
			return tracker.NativeLease{}, resp.Code
		}
		var lease tracker.NativeLease
		decodeHubResponse(t, resp, &lease)
		return lease, resp.Code
	}

	release := func(r runnerFixture, lease tracker.NativeLease, reason string) {
		t.Helper()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: lease.FencingToken, Reason: reason,
		}), http.StatusNoContent)
	}

	wantDelays := []time.Duration{
		9 * time.Second,
		18 * time.Second,
		36 * time.Second,
		72 * time.Second,
		144 * time.Second,
		270 * time.Second,
		270 * time.Second,
	}

	var firstLease tracker.NativeLease
	var lastDueAt time.Time
	for i, wantDelay := range wantDelays {
		wantAttempt := i + 1
		heartbeat(r1)
		heartbeat(r2)

		lease, status := claim(r1, f.issue.WorkItemID)
		if status != http.StatusOK {
			t.Fatalf("attempt %d: claim status = %d, want 200", wantAttempt, status)
		}
		if i == 0 {
			firstLease = lease
		}

		at := currentNow().Truncate(time.Microsecond)
		setNow(at)
		attemptID := hubapi.NewID("attempt")
		runID := hubapi.NewID("run")
		idemKey := hubapi.NewID("finish")
		event := tracker.NativeRunEvent{
			Mutation: tracker.Mutation{IdempotencyKey: idemKey},
			Type:     "run.finished", SchemaVersion: 1,
			Data: tracker.NativeRunData{
				LeaseID: lease.ID, FencingToken: lease.FencingToken,
				RunID: runID, AttemptID: attemptID,
				PolicyID: f.policy, Sequence: 1, Outcome: "failed",
				Runtime: &tracker.NativeRuntimeObservation{LocalAttemptID: int64(wantAttempt), Generation: 1, Phase: "completed", HeartbeatAt: at},
				TerminalFailure: &tracker.NativeTerminalFailure{
					Stage: "pre_provider", ErrorClass: "provider_identity_mismatch_model",
					Error:       "provider execution identity differs from its dispatch reservation: model",
					Attribution: "instance", ObservedAt: at,
				},
			},
		}

		evResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r1.redemption.Credential, event)
		requireNativeStatus(t, evResp, http.StatusOK)
		var receiptResp tracker.NativeRunEventResponse
		decodeHubResponse(t, evResp, &receiptResp)
		wantDueAt := at.Add(wantDelay)
		if !receiptResp.Accepted || receiptResp.Retry == nil {
			t.Fatalf("attempt %d: missing retry receipt in response: %+v", wantAttempt, receiptResp)
		}
		if receiptResp.Retry.Attempt != wantAttempt || !receiptResp.Retry.RetryEligibleAt.Equal(wantDueAt) {
			t.Fatalf("attempt %d: hub receipt = %+v, want attempt %d due %s", wantAttempt, receiptResp.Retry, wantAttempt, wantDueAt)
		}

		// Replay the acknowledgement with the exact same idempotency key:
		// must return the exact same durable deadline without advancing the streak.
		replayResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r1.redemption.Credential, event)
		requireNativeStatus(t, replayResp, http.StatusOK)
		var replayed tracker.NativeRunEventResponse
		decodeHubResponse(t, replayResp, &replayed)
		if replayed.Retry == nil || replayed.Retry.Attempt != wantAttempt || !replayed.Retry.RetryEligibleAt.Equal(wantDueAt) {
			t.Fatalf("attempt %d: replayed receipt = %+v, want attempt %d due %s", wantAttempt, replayed.Retry, wantAttempt, wantDueAt)
		}

		// Restart the controller (fresh Supervisor instance with no in-memory state)
		// and verify runner telemetry agrees with the Hub receipt.
		var logs bytes.Buffer
		sup := newSupervisor(&logs)
		completion := sup.Run(t.Context(), runner.RunRequest{
			Issue:     connector.Issue{ID: string(f.issue.WorkItemID), Identifier: string(f.issue.WorkItemID), State: "Todo"},
			Attempt:   0,
			Execution: preProviderReceiptExecution{receipt: receiptResp.Retry},
		})
		if !completion.Retryable || completion.RetryAttempt != wantAttempt || !completion.RetryAt.Equal(wantDueAt) || completion.RetryDelay != wantDelay {
			t.Fatalf("attempt %d: supervisor completion = retryable:%t attempt:%d delay:%s at:%s, want attempt %d delay %s at %s",
				wantAttempt, completion.Retryable, completion.RetryAttempt, completion.RetryDelay, completion.RetryAt, wantAttempt, wantDelay, wantDueAt)
		}
		logLine := logs.String()
		for _, want := range []string{
			fmt.Sprintf("retry_attempt=%d", wantAttempt),
			fmt.Sprintf("retry_delay_seconds=%d", int64(wantDelay/time.Second)),
		} {
			if !strings.Contains(logLine, want) {
				t.Fatalf("attempt %d: runner telemetry missing %q:\n%s", wantAttempt, want, logLine)
			}
		}

		release(r1, lease, "failed")

		// Verify persisted attempt receipt agrees.
		attemptResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/attempts/"+attemptID, r1.redemption.Credential, nil)
		requireNativeStatus(t, attemptResp, http.StatusOK)
		var persistedAttempt tracker.NativeAttempt
		decodeHubResponse(t, attemptResp, &persistedAttempt)
		if persistedAttempt.Retry == nil || persistedAttempt.Retry.Attempt != wantAttempt || !persistedAttempt.Retry.RetryEligibleAt.Equal(wantDueAt) {
			t.Fatalf("attempt %d: persisted attempt receipt = %+v, want attempt %d due %s", wantAttempt, persistedAttempt.Retry, wantAttempt, wantDueAt)
		}

		// Verify Hub runtime admission agrees for r1.
		runtimeResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/runtime", f.token, nil)
		requireNativeStatus(t, runtimeResp, http.StatusOK)
		var runtimeEvidence tracker.NativeRuntimeEvidence
		decodeHubResponse(t, runtimeResp, &runtimeEvidence)
		foundR1 := false
		for _, adm := range runtimeEvidence.Admission {
			if adm.RunnerID == r1.binding.RunnerID {
				foundR1 = true
				if adm.Outcome != "skipped" || adm.ReasonCode != "retry_backoff" || adm.AnsweredExclusion == nil || adm.AnsweredExclusion.RetryEligibleAt == nil || !adm.AnsweredExclusion.RetryEligibleAt.Equal(wantDueAt) {
					t.Fatalf("attempt %d: runtime admission for r1 = %+v, want retry_backoff due %s", wantAttempt, adm, wantDueAt)
				}
			}
		}
		if !foundR1 {
			t.Fatalf("attempt %d: runtime admission omitted r1", wantAttempt)
		}

		// Test stale receipt rejection (old fencing token cannot mutate streak or deadline).
		if i > 0 {
			stale := event
			stale.IdempotencyKey = hubapi.NewID("stale")
			stale.Data.LeaseID = firstLease.ID
			stale.Data.FencingToken = firstLease.FencingToken
			stale.Data.AttemptID = hubapi.NewID("attempt")
			stale.Data.RunID = hubapi.NewID("run")
			staleResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r1.redemption.Credential, stale)
			if staleResp.Code != http.StatusConflict && staleResp.Code != http.StatusPreconditionFailed {
				t.Fatalf("attempt %d: stale receipt status = %d, want 409/412", wantAttempt, staleResp.Code)
			}
		}

		// Just before due time: r1 MUST be refused; unrelated healthy work IS claimable.
		setNow(wantDueAt.Add(-time.Microsecond))
		heartbeat(r1)
		if _, status := claim(r1, f.issue.WorkItemID); status != http.StatusConflict {
			t.Fatalf("attempt %d: r1 claimed just before due time (%s): status=%d, want 409", wantAttempt, currentNow(), status)
		}
		if i == 1 {
			// Verify r1 can still claim unrelated healthy work and r2 completing it
			// does not disturb r1's streak on f.issue.
			uLease, uStatus := claim(r1, unrelated.WorkItemID)
			if uStatus != http.StatusOK {
				t.Fatalf("r1 could not claim unrelated healthy item during backoff: status=%d", uStatus)
			}
			release(r1, uLease, "completed")
		}

		// Exactly at due time: r1 becomes eligible again!
		setNow(wantDueAt)
		lastDueAt = wantDueAt
	}

	// Now advance slightly before a fresh refusal's deadline, let healthy unrelated runner r2
	// claim f.issue and record verified progress (succeeded), and assert r1's streak clears!
	setNow(lastDueAt)
	heartbeat(r1)
	heartbeat(r2)
	leaseR2, statusR2 := claim(r2, f.issue.WorkItemID)
	if statusR2 != http.StatusOK {
		t.Fatalf("healthy unrelated runner r2 could not claim eligible item: status=%d", statusR2)
	}
	at := currentNow()
	r2Attempt, r2Run := hubapi.NewID("attempt"), hubapi.NewID("run")
	startR2 := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("start")},
		Type:     "run.started", SchemaVersion: 1,
		Data: tracker.NativeRunData{
			LeaseID: leaseR2.ID, FencingToken: leaseR2.FencingToken,
			RunID: r2Run, AttemptID: r2Attempt, PolicyID: f.policy, Sequence: 1,
			Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"},
		},
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r2.redemption.Credential, startR2), http.StatusOK)
	finishR2 := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("finish")},
		Type:     "run.finished", SchemaVersion: 1,
		Data: tracker.NativeRunData{
			LeaseID: leaseR2.ID, FencingToken: leaseR2.FencingToken,
			RunID: r2Run, AttemptID: r2Attempt, PolicyID: f.policy, Sequence: 2, Outcome: "succeeded",
			Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"},
		},
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r2.redemption.Credential, finishR2), http.StatusOK)
	release(r2, leaseR2, "completed")

	// After verified progress, a new pre-provider refusal on r1 resets to attempt 1 (9s).
	setNow(at.Add(time.Second))
	heartbeat(r1)
	resetLease, resetStatus := claim(r1, f.issue.WorkItemID)
	if resetStatus != http.StatusOK {
		t.Fatalf("r1 claim after verified progress status = %d, want 200", resetStatus)
	}
	resetAt := currentNow().Truncate(time.Microsecond)
	setNow(resetAt)
	resetEvent := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("reset_finish")},
		Type:     "run.finished", SchemaVersion: 1,
		Data: tracker.NativeRunData{
			LeaseID: resetLease.ID, FencingToken: resetLease.FencingToken,
			RunID: hubapi.NewID("run"), AttemptID: hubapi.NewID("attempt"),
			PolicyID: f.policy, Sequence: 1, Outcome: "failed",
			Runtime: &tracker.NativeRuntimeObservation{LocalAttemptID: 99, Generation: 1, Phase: "completed", HeartbeatAt: resetAt},
			TerminalFailure: &tracker.NativeTerminalFailure{
				Stage: "pre_provider", ErrorClass: "provider_identity_mismatch_model",
				Error:       "provider execution identity differs from its dispatch reservation: model",
				Attribution: "instance", ObservedAt: resetAt,
			},
		},
	}
	resetResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(f.issue.WorkItemID)+"/events", r1.redemption.Credential, resetEvent)
	requireNativeStatus(t, resetResp, http.StatusOK)
	var resetReceipt tracker.NativeRunEventResponse
	decodeHubResponse(t, resetResp, &resetReceipt)
	if resetReceipt.Retry == nil || resetReceipt.Retry.Attempt != 1 || !resetReceipt.Retry.RetryEligibleAt.Equal(resetAt.Add(9*time.Second)) {
		t.Fatalf("after verified progress, receipt = %+v, want attempt 1 due %s", resetReceipt.Retry, resetAt.Add(9*time.Second))
	}
	release(r1, resetLease, "failed")
}
