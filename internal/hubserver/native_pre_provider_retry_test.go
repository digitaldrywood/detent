package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	hubclientapi "github.com/digitaldrywood/detent/internal/hubclient/api"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type preProviderFuncBackend func(context.Context, runner.RunRequest) (runner.RunResult, error)

func (fn preProviderFuncBackend) Run(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
	return fn(ctx, req)
}

type preProviderEventCaptureTransport struct {
	next      http.RoundTripper
	mu        sync.Mutex
	lastEvent *tracker.NativeRunEvent
}

func (tr *preProviderEventCaptureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/events") && req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		var ev tracker.NativeRunEvent
		if json.Unmarshal(body, &ev) == nil && ev.Type == "run.finished" {
			tr.mu.Lock()
			tr.lastEvent = &ev
			tr.mu.Unlock()
		}
	}
	return tr.next.RoundTrip(req)
}

func (tr *preProviderEventCaptureTransport) lastFinishedEvent() *tracker.NativeRunEvent {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.lastEvent == nil {
		return nil
	}
	copied := *tr.lastEvent
	return &copied
}

type preProviderExecutionHost struct {
	client    *hubclientapi.NativeClient
	claim     executioncontract.ExecutionClaim
	pinned    policy.Descriptor
	now       func() time.Time
	report    providercapacity.Report
	available time.Time
}

func (h *preProviderExecutionHost) Now() time.Time                  { return h.now() }
func (h *preProviderExecutionHost) LeaseDuration() time.Duration    { return 10 * time.Minute }
func (h *preProviderExecutionHost) Transport() *hubclientapi.Client { return h.client.Transport() }
func (h *preProviderExecutionHost) MachineID() tracker.MachineID    { return h.claim.Lease.MachineID }
func (h *preProviderExecutionHost) ExecutionSource(string) *hubclientapi.NativeConnector {
	return h.claim.Source
}
func (h *preProviderExecutionHost) ExecutionClaim(item string) (executioncontract.ExecutionClaim, bool) {
	return h.claim, item == string(h.claim.Lease.WorkItemID) && !h.claim.Lost
}
func (h *preProviderExecutionHost) RegisterExecution(_ context.Context, _ orchestrator.SchedulingRequest, _ connector.Issue, claim executioncontract.ExecutionClaim, execution executioncontract.Execution) error {
	claim.Execution = execution
	h.claim = claim
	return nil
}
func (h *preProviderExecutionHost) CheckProjectPolicy(ctx context.Context, _, _ string, p policy.Descriptor) error {
	return h.ValidateExecutionPolicy(ctx, string(h.claim.Lease.WorkItemID), p.ID)
}
func (h *preProviderExecutionHost) ValidateExecutionPolicy(ctx context.Context, _ string, id string) error {
	if id != h.claim.Lease.PolicyID {
		return runner.ErrExecutionAuthorityUnavailable
	}
	return h.client.Transport().Request(ctx, http.MethodPost, h.client.Scope()+"/leases/"+string(h.claim.Lease.ID)+"/validate", tracker.NativeLeaseMutation{FencingToken: h.claim.Lease.FencingToken}, nil)
}
func (h *preProviderExecutionHost) PinnedExecutionPolicy(string) policy.Descriptor { return h.pinned }
func (h *preProviderExecutionHost) ExecutionError(_ context.Context, _ string, _ tracker.FencingToken, err error) error {
	return err
}
func (h *preProviderExecutionHost) CleanupExecution(_ context.Context, item string, fence tracker.FencingToken) {
	if item == string(h.claim.Lease.WorkItemID) && fence == h.claim.Lease.FencingToken {
		h.claim.Lost = true
	}
}
func (h *preProviderExecutionHost) RenewExecution(ctx context.Context, lease tracker.NativeLease, _ int) error {
	var renewed tracker.NativeLease
	err := h.client.Transport().Request(ctx, http.MethodPost, h.client.Scope()+"/leases/"+string(lease.ID)+"/renew", tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 600}, &renewed)
	if err == nil {
		h.claim.Lease = renewed
		h.claim.Deadline = renewed.ExpiresAt
	}
	return err
}
func (h *preProviderExecutionHost) RemainingExecution(tracker.NativeLease) time.Duration {
	return h.claim.Lease.ExpiresAt.Sub(h.now())
}
func (h *preProviderExecutionHost) ExecutionAvailability(tracker.NativeLease) time.Time {
	return h.available
}
func (h *preProviderExecutionHost) SetExecutionAvailability(_ tracker.NativeLease, value time.Time) {
	h.available = value
}
func (h *preProviderExecutionHost) ProviderObservations() func(context.Context) ([]providercapacity.Report, error) {
	return func(context.Context) ([]providercapacity.Report, error) {
		report := h.report
		report.ObservedAt = h.now()
		return []providercapacity.Report{report}, nil
	}
}

func newNonShortPreProviderRetryFixture(t *testing.T) (nativeFixture, policy.Descriptor, func(time.Time), func() time.Time) {
	t.Helper()
	var mu sync.Mutex
	now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)
	currentNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(at time.Time) {
		mu.Lock()
		now = at.UTC()
		mu.Unlock()
	}

	admin := postgresStartupTemplate.Database(t)
	cfg := Config{
		RunDetails: &verifiedAttemptDetails{},
		Clock:      currentNow,
		RetryJitter: func(maxOffset time.Duration) time.Duration {
			return maxOffset * 4 / 5
		},
	}

	f := newNativeFixture(t, newClockedPostgresNativeServiceWithAdmin(t, cfg, admin), "", "Example project")
	pol := hubTestPolicy()
	approveHubTestPolicy(t, f.service, f.base+"/policy", pol)
	return f, pol, setNow, currentNow
}

func TestPreProviderIdenticalRefusalBackoffEndToEnd(t *testing.T) {
	t.Parallel()
	f, pol, setNow, currentNow := newNonShortPreProviderRetryFixture(t)

	server := httptest.NewServer(f.service.Handler())
	t.Cleanup(server.Close)

	r1 := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r1.enroll(t)
	r2 := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r2.enroll(t)

	issue := f.create(t, "pre-provider-refusal-work")
	unrelated := f.create(t, "unrelated-healthy-work")

	heartbeat := func(r runnerFixture) {
		t.Helper()
		reportRunnerCapacity(t, f.service, f.base, r.redemption.Credential, r.binding.MachineID, r.redemption.DisplayName, r.redemption.BackendIsolation, r.redemption.Capacity)
		at := currentNow()
		ctx := tracker.NativeAdmissionContext{ObservedAt: at, PolicyID: pol.ID, WorkflowStates: []string{"Todo", "In Progress"}}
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

	claim := func(r runnerFixture, item tracker.NativeWorkItemID) (tracker.NativeLease, int) {
		t.Helper()
		resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, tracker.NativeClaim{
			PolicyID: pol.ID, WorkItemID: item, MachineID: r.binding.MachineID,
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

	captureTransport := &preProviderEventCaptureTransport{next: server.Client().Transport}
	client, err := hubclientapi.New(hubclientapi.Config{
		URL:         server.URL,
		TokenSource: func() string { return r1.redemption.Credential },
		HTTPClient:  &http.Client{Transport: captureTransport},
	})
	if err != nil {
		t.Fatal(err)
	}
	nativeClient, err := client.Native(f.project.OrganizationID, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	nativeSource, err := hubclientapi.NewNativeConnector(nativeClient)
	if err != nil {
		t.Fatal(err)
	}

	providerReport := providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "studio",
		Models: []string{"gpt-6-astra"}, MaxConcurrent: 2, Availability: "available",
	}
	reservation := &providercapacity.Reservation{
		Requirement: providercapacity.Requirement{Role: "code", Backend: "codex", Model: "gpt-6-astra"},
		Report:      providerReport,
	}

	runFencedPreProviderRefusal := func(t *testing.T, lease tracker.NativeLease) (runner.Completion, string, *tracker.NativeRunEvent) {
		t.Helper()
		if lease.ProviderReservation == nil {
			copyRes := *reservation
			copyRes.Report.ObservedAt = currentNow()
			lease.ProviderReservation = &copyRes
		}
		claimView := executioncontract.ExecutionClaim{
			Source:   nativeSource,
			Lease:    lease,
			Deadline: lease.ExpiresAt,
		}
		host := &preProviderExecutionHost{
			client: nativeClient,
			claim:  claimView,
			pinned: pol,
			now:    currentNow,
			report: providerReport,
		}
		exec := nativechange.NewExecution(host, claimView)
		host.claim.Execution = exec

		var logs bytes.Buffer
		sup, err := runner.NewSupervisor(preProviderFuncBackend(func(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
			guarded, stop, err := req.Execution.Guard(ctx)
			if err != nil {
				return runner.RunResult{}, err
			}
			defer stop()
			startErr := req.Execution.Start(guarded, tracker.NativeExecutionIdentity{Role: "code", Backend: "other-backend", Model: "gpt-6-astra"})
			if !errors.Is(startErr, runner.ErrExecutionAuthorityUnavailable) {
				return runner.RunResult{}, fmt.Errorf("expected ErrExecutionAuthorityUnavailable, got %v", startErr)
			}
			if !errors.Is(context.Cause(guarded), runner.ErrExecutionAuthorityUnavailable) {
				return runner.RunResult{}, fmt.Errorf("execution guard not fenced immediately: %v", context.Cause(guarded))
			}
			if finishErr := req.Execution.Finish(context.WithoutCancel(ctx), "failed"); finishErr != nil {
				return runner.RunResult{}, finishErr
			}
			return runner.RunResult{}, startErr
		}), runner.SupervisorConfig{
			FailureRetryBaseDelay: 10 * time.Second,
			MaxRetryBackoff:       5 * time.Minute,
			OverloadRetryDelay:    45 * time.Second,
			Now:                   currentNow,
			Logger:                slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		if err != nil {
			t.Fatal(err)
		}
		completion := sup.Run(t.Context(), runner.RunRequest{
			Issue:     connector.Issue{ID: string(issue.WorkItemID), Identifier: string(issue.WorkItemID), State: "Todo"},
			Attempt:   0,
			Execution: exec,
		})
		return completion, logs.String(), captureTransport.lastFinishedEvent()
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
		if i == 2 {
			if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE native_pre_provider_retries SET failure_signature = 'pre_provider:checkout' WHERE organization_id = $1 AND issue_id = (SELECT id FROM issues WHERE organization_id = $1 AND native_id = $2)", f.project.OrganizationID, issue.WorkItemID); err != nil {
				t.Fatal(err)
			}
		}
		wantAttempt := i + 1
		heartbeat(r1)
		heartbeat(r2)

		lease, status := claim(r1, issue.WorkItemID)
		if status != http.StatusOK {
			t.Fatalf("attempt %d: claim status = %d, want 200", wantAttempt, status)
		}
		if i == 0 {
			firstLease = lease
		}

		at := currentNow().Truncate(time.Microsecond)
		setNow(at)
		wantDueAt := at.Add(wantDelay)

		completion, logLine, sentEvent := runFencedPreProviderRefusal(t, lease)
		if !errors.Is(completion.Err, runner.ErrExecutionAuthorityUnavailable) {
			t.Fatalf("attempt %d: completion.Err = %v, want ErrExecutionAuthorityUnavailable", wantAttempt, completion.Err)
		}
		if !completion.Retryable || completion.RetryAttempt != wantAttempt || !completion.RetryAt.Equal(wantDueAt) || completion.RetryDelay != wantDelay {
			t.Fatalf("attempt %d: supervisor completion = retryable:%t attempt:%d delay:%s at:%s, want attempt %d delay %s at %s",
				wantAttempt, completion.Retryable, completion.RetryAttempt, completion.RetryDelay, completion.RetryAt, wantAttempt, wantDelay, wantDueAt)
		}
		for _, want := range []string{
			fmt.Sprintf("retry_attempt=%d", wantAttempt),
			fmt.Sprintf("retry_delay_seconds=%d", int64(wantDelay/time.Second)),
		} {
			if !strings.Contains(logLine, want) {
				t.Fatalf("attempt %d: runner telemetry missing %q:\n%s", wantAttempt, want, logLine)
			}
		}
		if sentEvent == nil {
			t.Fatalf("attempt %d: native execution did not send run.finished event", wantAttempt)
		}

		// Replay the acknowledgement with the exact same idempotency key:
		// must return the exact same durable deadline without advancing the streak.
		replayResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/events", r1.redemption.Credential, sentEvent)
		requireNativeStatus(t, replayResp, http.StatusOK)
		var replayed tracker.NativeRunEventResponse
		decodeHubResponse(t, replayResp, &replayed)
		if !replayed.Accepted || replayed.Retry == nil || replayed.Retry.Attempt != wantAttempt || !replayed.Retry.RetryEligibleAt.Equal(wantDueAt) {
			t.Fatalf("attempt %d: replayed receipt = %+v, want attempt %d due %s", wantAttempt, replayed.Retry, wantAttempt, wantDueAt)
		}

		release(r1, lease, "failed")

		// Verify persisted attempt receipt agrees.
		attemptResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(issue.WorkItemID)+"/attempts/"+sentEvent.Data.AttemptID, r1.redemption.Credential, nil)
		requireNativeStatus(t, attemptResp, http.StatusOK)
		var persistedAttempt tracker.NativeAttempt
		decodeHubResponse(t, attemptResp, &persistedAttempt)
		if persistedAttempt.Retry == nil || persistedAttempt.Retry.Attempt != wantAttempt || !persistedAttempt.Retry.RetryEligibleAt.Equal(wantDueAt) {
			t.Fatalf("attempt %d: persisted attempt receipt = %+v, want attempt %d due %s", wantAttempt, persistedAttempt.Retry, wantAttempt, wantDueAt)
		}

		// Verify Hub runtime admission agrees for r1.
		runtimeResp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(issue.WorkItemID)+"/runtime", f.token, nil)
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

		// Stale receipt rejection: old fencing token cannot mutate streak or deadline.
		if i > 0 {
			stale := *sentEvent
			stale.IdempotencyKey = hubapi.NewID("stale")
			stale.Data.LeaseID = firstLease.ID
			stale.Data.FencingToken = firstLease.FencingToken
			stale.Data.AttemptID = hubapi.NewID("attempt")
			stale.Data.RunID = hubapi.NewID("run")
			staleResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/events", r1.redemption.Credential, stale)
			if staleResp.Code != http.StatusConflict && staleResp.Code != http.StatusPreconditionFailed {
				t.Fatalf("attempt %d: stale receipt status = %d, want 409/412", wantAttempt, staleResp.Code)
			}
		}

		lastDueAt = wantDueAt
		if i < len(wantDelays)-1 {
			// Just before due time: r1 MUST be refused; unrelated healthy work IS claimable.
			setNow(wantDueAt.Add(-time.Microsecond))
			heartbeat(r1)
			if _, status := claim(r1, issue.WorkItemID); status != http.StatusConflict {
				t.Fatalf("attempt %d: r1 claimed just before due time (%s): status=%d, want 409", wantAttempt, currentNow(), status)
			}
			if i == 1 {
				uLease, uStatus := claim(r1, unrelated.WorkItemID)
				if uStatus != http.StatusOK {
					t.Fatalf("r1 could not claim unrelated healthy item during backoff: status=%d", uStatus)
				}
				release(r1, uLease, "completed")
			}
			setNow(wantDueAt)
		}
	}

	// While r1 is STILL inside its capped backoff window (clock stays monotonic),
	// r1 remains refused while healthy unrelated runner r2 CAN claim issue and record verified progress.
	setNow(lastDueAt.Add(-time.Second))
	heartbeat(r1)
	heartbeat(r2)
	if _, status := claim(r1, issue.WorkItemID); status != http.StatusConflict {
		t.Fatalf("r1 claimed while still inside capped backoff window: status=%d, want 409", status)
	}
	leaseR2, statusR2 := claim(r2, issue.WorkItemID)
	if statusR2 != http.StatusOK {
		t.Fatalf("healthy unrelated runner r2 could not claim eligible item while r1 was backed off: status=%d", statusR2)
	}
	at := currentNow()
	r2Attempt, r2Run := hubapi.NewID("attempt"), hubapi.NewID("run")
	startR2 := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("start")},
		Type:     "run.started", SchemaVersion: 1,
		Data: tracker.NativeRunData{
			LeaseID: leaseR2.ID, FencingToken: leaseR2.FencingToken,
			RunID: r2Run, AttemptID: r2Attempt, PolicyID: pol.ID, Sequence: 1,
			Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "gpt-6-astra"},
		},
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/events", r2.redemption.Credential, startR2), http.StatusOK)
	finishR2 := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("finish")},
		Type:     "run.finished", SchemaVersion: 1,
		Data: tracker.NativeRunData{
			LeaseID: leaseR2.ID, FencingToken: leaseR2.FencingToken,
			RunID: r2Run, AttemptID: r2Attempt, PolicyID: pol.ID, Sequence: 2, Outcome: "succeeded",
			Identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "gpt-6-astra"},
		},
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/events", r2.redemption.Credential, finishR2), http.StatusOK)
	release(r2, leaseR2, "completed")

	// Still before r1's old deadline: verified progress cleared r1's backoff and streak,
	// so r1 can claim immediately and a new identical refusal resets to attempt 1 (9s).
	setNow(at.Add(100 * time.Millisecond))
	heartbeat(r1)
	resetLease, resetStatus := claim(r1, issue.WorkItemID)
	if resetStatus != http.StatusOK {
		t.Fatalf("r1 claim after verified progress status = %d, want 200", resetStatus)
	}
	resetAt := currentNow().Truncate(time.Microsecond)
	setNow(resetAt)
	resetCompletion, _, _ := runFencedPreProviderRefusal(t, resetLease)
	if !errors.Is(resetCompletion.Err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("after verified progress, completion.Err = %v, want ErrExecutionAuthorityUnavailable", resetCompletion.Err)
	}
	if resetCompletion.RetryAttempt != 1 || !resetCompletion.RetryAt.Equal(resetAt.Add(9*time.Second)) {
		t.Fatalf("after verified progress, completion = attempt %d due %s, want attempt 1 due %s", resetCompletion.RetryAttempt, resetCompletion.RetryAt, resetAt.Add(9*time.Second))
	}
	release(r1, resetLease, "failed")
}
