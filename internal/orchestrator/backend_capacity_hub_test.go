package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type memoryHubProviderOutageScheduling struct {
	SchedulingSource
	mu                  sync.Mutex
	now                 func() time.Time
	outages             map[string]providercapacity.Outage
	nextClaimSeq        int64
	claimsByID          map[string]Claimed
	onAdopt             func(issueID string)
	releasedIDs         []string
	onList              func() error
	onReport            func(key string, mutation tracker.ProviderOutageMutation) error
	reportNextProbeAt   func(now time.Time) time.Time
	onClaimProbeCommit  func()
	onClaimProbeDeliver func()
	claimProbeTTL       time.Duration
	onObserve           func(key string, mutation tracker.ProviderOutageMutation) error
	onRecover           func(key string, mutation tracker.ProviderOutageMutation) error
	onClear             func(filter string) error
	onCredentialChange  func() error
	onMutate            func(mutation tracker.ProviderOutageMutation) error
}

func (m *memoryHubProviderOutageScheduling) HeartbeatInterval() time.Duration {
	return 0
}

func (m *memoryHubProviderOutageScheduling) AdoptClaim(_ context.Context, issue connector.Issue, now time.Time) (Claimed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onAdopt != nil {
		m.onAdopt(issue.ID)
	}
	if claim, ok := m.claimsByID[issue.ID]; ok {
		claim.Issue = cloneIssue(issue)
		return claim, nil
	}
	return Claimed{Issue: cloneIssue(issue), ClaimedAt: now}, nil
}

func (m *memoryHubProviderOutageScheduling) ReleaseClaim(_ context.Context, issueID string, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releasedIDs = append(m.releasedIDs, issueID)
	return nil
}

func (m *memoryHubProviderOutageScheduling) ListProviderOutages(_ context.Context, _ string) (tracker.ProviderOutageList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onList != nil {
		if err := m.onList(); err != nil {
			return tracker.ProviderOutageList{}, err
		}
	}
	now := m.now()
	items := make([]providercapacity.Outage, 0, len(m.outages))
	for _, outage := range m.outages {
		items = append(items, outage.EvaluateProbe(now))
	}
	return tracker.ProviderOutageList{Items: items, ServerTime: now}, nil
}

func (m *memoryHubProviderOutageScheduling) MutateProviderOutage(_ context.Context, _ string, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onMutate != nil {
		if err := m.onMutate(mutation); err != nil {
			return tracker.ProviderOutageMutationResponse{}, err
		}
	}
	now := m.now()
	scope := mutation.Scope.Normalize()
	key := scope.BackendID + "\x00" + scope.BackendKind + "\x00" + scope.Provider
	if m.outages == nil {
		m.outages = map[string]providercapacity.Outage{}
	}
	switch mutation.Action {
	case "report":
		if m.onReport != nil {
			if err := m.onReport(key, mutation); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		outage := m.outages[key]
		if outage.DetectedAt.IsZero() {
			outage.DetectedAt = now
		}
		outage.Scope = scope
		outage.Kind = mutation.Kind
		outage.Reason = mutation.Reason
		outage.LastObservedAt = now
		if mutation.ResetAt != nil {
			outage.ResetAt = mutation.ResetAt.UTC()
		}
		if mutation.ResumeAt != nil {
			outage.ResumeAt = mutation.ResumeAt.UTC()
		}
		if mutation.NextProbeAt != nil {
			outage.NextProbeAt = mutation.NextProbeAt.UTC()
		}
		if m.reportNextProbeAt != nil {
			outage.NextProbeAt = m.reportNextProbeAt(now).UTC()
			outage.ResumeAt = outage.NextProbeAt
		}
		outage.UpdatedAt = now
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "observe_status":
		if m.onObserve != nil {
			if err := m.onObserve(key, mutation); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		outage, ok := m.outages[key]
		if !ok {
			return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
		}
		if outage.ProbeClaimActive(now) {
			eval := outage.EvaluateProbe(now)
			return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
		}
		if (mutation.ExpectedDetectedAt != nil && !outage.DetectedAt.Equal(mutation.ExpectedDetectedAt.UTC())) ||
			(mutation.ExpectedProbeAttempts != nil && outage.ProbeAttempts != *mutation.ExpectedProbeAttempts) ||
			(mutation.ExpectedUpdatedAt != nil && !outage.UpdatedAt.Equal(mutation.ExpectedUpdatedAt.UTC())) {
			eval := outage.EvaluateProbe(now)
			return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
		}
		outage.ProbeClaimID = ""
		outage.ProbeIssueID = ""
		outage.ProbeRunnerID = ""
		outage.ProbeLeaseID = ""
		outage.ProbeFencingToken = 0
		outage.ProbeClaimedAt = time.Time{}
		outage.ProbeExpiresAt = time.Time{}
		outage.LastProbeAt = now
		outage.QuotaReadUnsupported = mutation.QuotaReadUnsupported
		if outage.QuotaReadUnsupported {
			if outage.NextProbeAt.Before(outage.ResumeAt) {
				outage.NextProbeAt = outage.ResumeAt
			}
		} else {
			outage.NextProbeAt = now.Add(providercapacity.OutageProbeDelay)
		}
		outage.ProbeAttempts++
		outage.LastProbeResult = mutation.LastProbeResult
		outage.LastProbeDetail = mutation.LastProbeDetail
		outage.UpdatedAt = now
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "credential_changed":
		if m.onCredentialChange != nil {
			if err := m.onCredentialChange(); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		outage, ok := m.outages[key]
		if !ok || outage.ProbeClaimActive(now) {
			return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
		}
		outage.NextProbeAt = now
		outage.ProbeAttempts = 0
		outage.ProbeClaimID = ""
		outage.ProbeIssueID = ""
		outage.ProbeRunnerID = ""
		outage.ProbeLeaseID = ""
		outage.ProbeFencingToken = 0
		outage.ProbeClaimedAt = time.Time{}
		outage.ProbeExpiresAt = time.Time{}
		outage.UpdatedAt = now
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "claim_probe":
		outage, ok := m.outages[key]
		if !ok {
			return tracker.ProviderOutageMutationResponse{}, errors.New("not found")
		}
		if mutation.LeaseID != "" && mutation.FencingToken > 0 &&
			outage.ProbeIssueID == mutation.ProbeIssueID &&
			outage.ProbeLeaseID == string(mutation.LeaseID) &&
			outage.ProbeFencingToken == mutation.FencingToken &&
			outage.ProbeClaimActive(now) {
			claimed := outage.EvaluateProbe(now)
			return tracker.ProviderOutageMutationResponse{Outage: &claimed, ServerTime: now}, nil
		}
		eval := outage.EvaluateProbe(now)
		if !eval.ProbeEligible {
			return tracker.ProviderOutageMutationResponse{}, errors.New("probe already claimed or not due")
		}
		m.nextClaimSeq++
		outage.ProbeClaimID = fmt.Sprintf("probe_%d", m.nextClaimSeq)
		outage.ProbeIssueID = mutation.ProbeIssueID
		outage.ProbeRunnerID = "runner-1"
		outage.ProbeLeaseID = string(mutation.LeaseID)
		outage.ProbeFencingToken = mutation.FencingToken
		outage.ProbeClaimedAt = now
		probeTTL := m.claimProbeTTL
		if probeTTL <= 0 {
			probeTTL = providercapacity.DefaultOutageProbeTTL
		}
		outage.ProbeExpiresAt = now.Add(probeTTL)
		outage.NextProbeAt = time.Time{}
		outage.LastProbeAt = now
		outage.LastProbeResult = "in_progress"
		outage.ProbeAttempts++
		outage.UpdatedAt = now
		m.outages[key] = outage
		if m.onClaimProbeCommit != nil {
			m.onClaimProbeCommit()
		}
		evaluatedAt := m.now()
		claimed := outage.EvaluateProbe(evaluatedAt)
		resp := tracker.ProviderOutageMutationResponse{Outage: &claimed, ServerTime: evaluatedAt}
		if m.onClaimProbeDeliver != nil {
			m.onClaimProbeDeliver()
		}
		return resp, nil
	case "release_probe":
		outage, ok := m.outages[key]
		if !ok || !outage.ProbeClaimActive(now) {
			return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
		}
		if outage.ProbeLeaseID != "" {
			if string(mutation.LeaseID) != outage.ProbeLeaseID || mutation.FencingToken != outage.ProbeFencingToken {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
			if mutation.ProbeClaimID != "" && mutation.ProbeClaimID != outage.ProbeClaimID {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
		} else {
			if mutation.LeaseID != "" || mutation.FencingToken != 0 ||
				mutation.ProbeIssueID == "" || mutation.ProbeIssueID != outage.ProbeIssueID ||
				mutation.ProbeAttempt <= 0 || mutation.ProbeAttempt != outage.ProbeAttempts ||
				mutation.ProbeClaimID == "" || mutation.ProbeClaimID != outage.ProbeClaimID {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
		}
		outage.ProbeClaimID = ""
		outage.ProbeIssueID = ""
		outage.ProbeRunnerID = ""
		outage.ProbeLeaseID = ""
		outage.ProbeFencingToken = 0
		outage.ProbeClaimedAt = time.Time{}
		outage.ProbeExpiresAt = time.Time{}
		if !outage.ResumeAt.IsZero() && outage.ResumeAt.After(now) {
			outage.NextProbeAt = now
		}
		outage.UpdatedAt = now
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "defer_probe":
		outage, ok := m.outages[key]
		if !ok || !outage.ProbeClaimActive(now) {
			return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
		}
		if outage.ProbeLeaseID != "" {
			if string(mutation.LeaseID) != outage.ProbeLeaseID || mutation.FencingToken != outage.ProbeFencingToken {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
			if mutation.ProbeClaimID != "" && mutation.ProbeClaimID != outage.ProbeClaimID {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
		} else {
			if mutation.LeaseID != "" || mutation.FencingToken != 0 ||
				mutation.ProbeIssueID == "" || mutation.ProbeIssueID != outage.ProbeIssueID ||
				mutation.ProbeAttempt <= 0 || mutation.ProbeAttempt != outage.ProbeAttempts ||
				mutation.ProbeClaimID == "" || mutation.ProbeClaimID != outage.ProbeClaimID {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
		}
		attempts := max(outage.ProbeAttempts, 1)
		delay := providercapacity.OutageProbeDelayForAttempt(attempts)
		outage.ProbeClaimID = ""
		outage.ProbeIssueID = ""
		outage.ProbeRunnerID = ""
		outage.ProbeLeaseID = ""
		outage.ProbeFencingToken = 0
		outage.ProbeClaimedAt = time.Time{}
		outage.ProbeExpiresAt = time.Time{}
		outage.LastProbeAt = now
		outage.LastProbeResult = cmp.Or(mutation.LastProbeResult, "failed")
		outage.LastProbeDetail = mutation.LastProbeDetail
		outage.NextProbeAt = providercapacity.OutageBoundedProbeAt(outage.ResumeAt, now.Add(delay), now)
		outage.UpdatedAt = now
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "recover":
		if m.onRecover != nil {
			if err := m.onRecover(key, mutation); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		if outage, ok := m.outages[key]; ok && !mutation.CapacityProbe {
			if outage.ProbeClaimActive(now) ||
				(mutation.ExpectedDetectedAt != nil && !outage.DetectedAt.Equal(mutation.ExpectedDetectedAt.UTC())) ||
				(mutation.ExpectedProbeAttempts != nil && outage.ProbeAttempts != *mutation.ExpectedProbeAttempts) ||
				(mutation.ExpectedUpdatedAt != nil && !outage.UpdatedAt.Equal(mutation.ExpectedUpdatedAt.UTC())) {
				return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
			}
		}
		delete(m.outages, key)
		return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
	case "clear":
		if m.onClear != nil {
			if err := m.onClear(mutation.ScopeFilter); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		cleared := []providercapacity.Outage{}
		for key, outage := range m.outages {
			if outage.Scope.MatchesFilter(mutation.ScopeFilter) {
				cleared = append(cleared, outage)
				delete(m.outages, key)
			}
		}
		return tracker.ProviderOutageMutationResponse{Cleared: cleared, ServerTime: now}, nil
	default:
		return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
	}
}

func TestOrchestratorRecoversOutageAndClaimedProbeAcrossRestart(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{now: clock}
	controller := backendCapacityTestController{scope: scope}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})

	first := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	firstState := newState(cfg)

	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
		errors.New("unexpected status 503"),
	))
	recorded := first.registerBackendOutage(t.Context(), &firstState, capacityErr, current, false)
	if recorded.NextProbeAt.IsZero() {
		t.Fatal("registerBackendOutage did not schedule next probe")
	}

	replacement := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	replacementState := newState(cfg)
	replacement.refreshBackendCapacity(t.Context(), &replacementState, current)

	recovered, ok := replacementState.BackendOutages[scope.Key()]
	if !ok {
		t.Fatal("replacement process did not recover provider outage from Hub")
	}
	if !recovered.NextProbeAt.Equal(recorded.NextProbeAt) || recovered.ProbeDueReason != "waiting_for_next_probe" {
		t.Fatalf("recovered outage = %+v, want NextProbeAt=%s waiting_for_next_probe", recovered, recorded.NextProbeAt)
	}

	current = recorded.NextProbeAt
	replacement.refreshBackendCapacity(t.Context(), &replacementState, current)
	due := replacementState.BackendOutages[scope.Key()]
	eligible, dueAt, reason, explanation := due.ProbeDecision(current)
	if !eligible || !dueAt.Equal(recorded.NextProbeAt) || reason != "next_probe_due" || explanation == "" {
		t.Fatalf("ProbeDecision = (%t, %s, %q, %q), want eligible next_probe_due", eligible, dueAt, reason, explanation)
	}

	if !first.markBackendCapacityProbe(t.Context(), &firstState, scope.Key(), "issue-probe-1", current) {
		t.Fatal("first runner failed to claim due probe")
	}

	restarted := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	restartedState := newState(cfg)
	restarted.refreshBackendCapacity(t.Context(), &restartedState, current)
	req := runpkg.RunRequest{Issue: connector.Issue{ID: "issue-other", State: "Todo"}}
	if _, _, paused := restarted.backendCapacityDispatch(&restartedState, req, current); !paused {
		t.Fatal("restarted process allowed concurrent probe before expiry")
	}
	claimed := restartedState.BackendOutages[scope.Key()]
	if claimed.ProbeIssueID != "issue-probe-1" || claimed.ProbeAttempts != 1 || claimed.ProbeDueReason != "probe_claimed" {
		t.Fatalf("restarted claimed outage = %+v, want issue-probe-1 attempt 1 probe_claimed", claimed)
	}

	current = claimed.ProbeExpiresAt
	restarted.refreshBackendCapacity(t.Context(), &restartedState, current)
	if _, key, paused := restarted.backendCapacityDispatch(&restartedState, req, current); paused || key == "" {
		t.Fatal("expired probe claim did not allow progress")
	}
	expired := restartedState.BackendOutages[scope.Key()]
	if expired.ProbeDueReason != "probe_claim_expired" {
		t.Fatalf("expired ProbeDueReason = %q, want probe_claim_expired", expired.ProbeDueReason)
	}
}

type probeLaunchCountingRunner struct {
	starts  atomic.Int32
	started chan runpkg.RunRequest
	release chan struct{}
}

func (r *probeLaunchCountingRunner) Run(ctx context.Context, req runpkg.RunRequest) (runpkg.RunResult, error) {
	r.starts.Add(1)
	if r.started != nil {
		r.started <- req
	}
	if r.release != nil {
		select {
		case <-r.release:
		case <-ctx.Done():
		}
	}
	return runpkg.RunResult{}, nil
}

func TestDispatchIssueHonorsRejectedProbeClaimAndNativeLeaseProbe(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{
		now:        clock,
		claimsByID: map[string]Claimed{},
	}
	controller := backendCapacityTestController{scope: scope}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

	first := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	firstState := newState(cfg)
	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
		errors.New("unexpected status 503"),
	))
	recorded := first.registerBackendOutage(t.Context(), &firstState, capacityErr, current, false)

	// Both runners observe the due deadline before either claims.
	current = recorded.NextProbeAt
	secondRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
	second, err := New(cfg, Dependencies{
		Connector:  &hubSchedulingConnector{},
		Scheduling: hub,
		Runner:     secondRunner,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("New(second) error = %v", err)
	}
	second.capacityController = controller
	secondState := newState(cfg)
	second.refreshBackendCapacity(t.Context(), &secondState, current)

	// First runner wins the Hub probe claim with a native lease.
	claimedOutage, ok := first.markBackendCapacityProbeWithLease(t.Context(), &firstState, scope.Key(), "issue-probe-1", "lease-1", 7, current)
	if !ok || claimedOutage.ProbeAttempts != 1 {
		t.Fatalf("first runner failed to claim due probe: ok=%t outage=%+v", ok, claimedOutage)
	}

	// Second runner still has the stale pre-claim view and attempts dispatch; Hub rejects claim_probe so no worker starts.
	issue2 := connector.Issue{ID: "issue-probe-2", Identifier: "ISSUE-2", State: "Todo"}
	outcome := second.dispatchIssueWithGlobalGrant(t.Context(), &secondState, issue2, 1, current, "", false, false, nil, nil)
	if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
		t.Fatalf("rejected probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
	}
	if secondRunner.starts.Load() != 0 || len(secondState.Running) != 0 {
		t.Fatalf("rejected probe claim launched worker: starts=%d running=%d", secondRunner.starts.Load(), len(secondState.Running))
	}
	if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue2.ID {
		t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue2.ID)
	}
	if synced := secondState.BackendOutages[scope.Key()]; synced.ProbeIssueID != "issue-probe-1" {
		t.Fatalf("second runner did not sync winning probe claim: %+v", synced)
	}

	// Competing lease with the refreshed post-claim snapshot must stay refused even for the same issue.
	competingRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
	competingDispatcher, err := New(cfg, Dependencies{
		Connector:  &hubSchedulingConnector{},
		Scheduling: hub,
		Runner:     competingRunner,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("New(competingDispatcher) error = %v", err)
	}
	competingDispatcher.capacityController = controller
	competingState := newState(cfg)
	competingDispatcher.refreshBackendCapacity(t.Context(), &competingState, current)
	if synced := competingState.BackendOutages[scope.Key()]; synced.ProbeLeaseID != "lease-1" || synced.ProbeFencingToken != 7 {
		t.Fatalf("competing runner refreshed outage = %+v, want active lease-1 token 7", synced)
	}
	issue1 := connector.Issue{ID: "issue-probe-1", Identifier: "ISSUE-1", State: "Todo"}
	hub.claimsByID[issue1.ID] = Claimed{LeaseID: "lease-2", FencingToken: 8}
	competingOutcome := competingDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &competingState, issue1, 1, current, "", false, false, nil, nil)
	if competingOutcome.reason != dispatchIssueFailureBackendCapacityPaused {
		t.Fatalf("competing lease dispatch reason = %q, want %q", competingOutcome.reason, dispatchIssueFailureBackendCapacityPaused)
	}
	if competingRunner.starts.Load() != 0 || len(competingState.Running) != 0 {
		t.Fatalf("competing lease launched worker: starts=%d running=%d", competingRunner.starts.Load(), len(competingState.Running))
	}

	// First runner dispatches with the refreshed post-claim snapshot and the matching native lease:
	// claim_probe succeeds idempotently without incrementing attempts and starts exactly one worker.
	firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
	defer close(firstRunner.release)
	firstDispatcher, err := New(cfg, Dependencies{
		Connector:  &hubSchedulingConnector{},
		Scheduling: hub,
		Runner:     firstRunner,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("New(firstDispatcher) error = %v", err)
	}
	firstDispatcher.capacityController = controller
	firstDispatcher.refreshBackendCapacity(t.Context(), &firstState, current)
	if synced := firstState.BackendOutages[scope.Key()]; synced.ProbeLeaseID != "lease-1" || synced.ProbeFencingToken != 7 {
		t.Fatalf("first runner refreshed outage = %+v, want active lease-1 token 7", synced)
	}
	hub.claimsByID[issue1.ID] = Claimed{LeaseID: "lease-1", FencingToken: 7}
	firstOutcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, current, "", false, false, nil, nil)
	if !firstOutcome.dispatched {
		t.Fatalf("native-lease probe dispatch failed: %+v", firstOutcome)
	}
	select {
	case <-firstRunner.started:
	case <-t.Context().Done():
		t.Fatal("native-lease probe worker did not start")
	}
	if firstRunner.starts.Load() != 1 {
		t.Fatalf("native-lease probe worker starts = %d, want 1", firstRunner.starts.Load())
	}
	running := firstState.Running[issue1.ID]
	if !running.CapacityProbe || running.CapacityProbeLeaseID != "lease-1" || running.CapacityProbeFencingToken != 7 || running.CapacityProbeAttempt != 1 {
		t.Fatalf("running probe metadata = %+v, want lease-1 token 7 attempt 1", running)
	}
	running.cancel()
	<-running.done

	t.Run("expired claim_probe response refuses launch and lets replacement claim", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
		clock := func() time.Time { return now }
		scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		providerScope := providerScopeFromBackend(scope)
		hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
		slowCommit := true
		hub := &memoryHubProviderOutageScheduling{
			now:           clock,
			claimProbeTTL: 2 * time.Second,
			onClaimProbeCommit: func() {
				if slowCommit {
					slowCommit = false
					now = now.Add(3 * time.Second)
				}
			},
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:          providerScope,
					Kind:           "http_503",
					Reason:         "upstream 503",
					DetectedAt:     now.Add(-time.Minute),
					LastObservedAt: now.Add(-time.Minute),
					ResumeAt:       now,
					NextProbeAt:    now,
					UpdatedAt:      now.Add(-time.Minute),
				},
			},
			claimsByID: map[string]Claimed{
				"issue-slow-claim": {LeaseID: "lease-slow-1", FencingToken: 11},
			},
		}
		controller := backendCapacityTestController{scope: scope}
		cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

		firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(firstRunner.release)
		firstDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     firstRunner,
			Now:        clock,
		})
		if err != nil {
			t.Fatalf("New(firstDispatcher) error = %v", err)
		}
		firstDispatcher.capacityController = controller
		firstState := newState(cfg)
		firstDispatcher.refreshBackendCapacity(t.Context(), &firstState, now)

		issue1 := connector.Issue{ID: "issue-slow-claim", Identifier: "ISSUE-SLOW-1", State: "Todo"}
		outcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, now, "", false, false, nil, nil)
		if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
			t.Fatalf("expired claim_probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
		}
		if firstRunner.starts.Load() != 0 || len(firstState.Running) != 0 {
			t.Fatalf("expired claim_probe launched worker: starts=%d running=%d", firstRunner.starts.Load(), len(firstState.Running))
		}
		if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue1.ID {
			t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue1.ID)
		}

		// Replacement runner can immediately claim the expired probe and launch.
		replacementRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(replacementRunner.release)
		replacementDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     replacementRunner,
			Now:        clock,
		})
		if err != nil {
			t.Fatalf("New(replacementDispatcher) error = %v", err)
		}
		replacementDispatcher.capacityController = controller
		replacementState := newState(cfg)
		replacementDispatcher.refreshBackendCapacity(t.Context(), &replacementState, now)
		issue2 := connector.Issue{ID: "issue-replacement-claim", Identifier: "ISSUE-REPL-1", State: "Todo"}
		hub.claimsByID[issue2.ID] = Claimed{LeaseID: "lease-repl-1", FencingToken: 12}
		replOutcome := replacementDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &replacementState, issue2, 1, now, "", false, false, nil, nil)
		if !replOutcome.dispatched {
			t.Fatalf("replacement dispatch after expired claim_probe failed: %+v", replOutcome)
		}
		select {
		case <-replacementRunner.started:
		case <-t.Context().Done():
			t.Fatal("replacement probe worker did not start")
		}
		if replacementRunner.starts.Load() != 1 {
			t.Fatalf("replacement probe worker starts = %d, want 1", replacementRunner.starts.Load())
		}
		replRunning := replacementState.Running[issue2.ID]
		if !replRunning.CapacityProbe || replRunning.CapacityProbeLeaseID != "lease-repl-1" || replRunning.CapacityProbeFencingToken != 12 || replRunning.CapacityProbeAttempt != 2 {
			t.Fatalf("replacement running probe = %+v, want lease-repl-1 token 12 attempt 2", replRunning)
		}
		replRunning.cancel()
		<-replRunning.done
	})

	t.Run("expired embedded lease probe refuses launch and lets replacement claim", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
		clock := func() time.Time { return now }
		scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		providerScope := providerScopeFromBackend(scope)
		hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
		issue1 := connector.Issue{ID: "issue-embedded-expired", Identifier: "ISSUE-EMB-1", State: "Todo"}

		claimedAt := now.Add(-3 * time.Second)
		expiresAt := now.Add(-1 * time.Second)
		expiredProbe := providercapacity.Outage{
			Scope:             providerScope,
			Kind:              "http_503",
			Reason:            "upstream 503",
			DetectedAt:        now.Add(-time.Minute),
			LastObservedAt:    now.Add(-time.Minute),
			ResumeAt:          now.Add(-10 * time.Second),
			ProbeAttempts:     1,
			ProbeClaimID:      "probe_embedded_1",
			ProbeIssueID:      issue1.ID,
			ProbeRunnerID:     "runner-1",
			ProbeLeaseID:      "lease-emb-1",
			ProbeFencingToken: 21,
			ProbeClaimedAt:    claimedAt,
			ProbeExpiresAt:    expiresAt,
			UpdatedAt:         claimedAt,
		}.EvaluateProbe(now)

		probeCopy := expiredProbe
		hub := &memoryHubProviderOutageScheduling{
			now: clock,
			outages: map[string]providercapacity.Outage{
				hubKey: expiredProbe,
			},
			claimsByID: map[string]Claimed{
				issue1.ID: {
					Issue:         issue1,
					ClaimedAt:     claimedAt,
					LeaseID:       "lease-emb-1",
					FencingToken:  21,
					ServerTime:    now,
					CapacityProbe: &probeCopy,
				},
			},
		}
		controller := backendCapacityTestController{scope: scope}
		cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

		firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(firstRunner.release)
		firstDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     firstRunner,
			Now:        clock,
		})
		if err != nil {
			t.Fatalf("New(firstDispatcher) error = %v", err)
		}
		firstDispatcher.capacityController = controller
		firstState := newState(cfg)
		// Empty snapshot before AdoptClaim ensures embedded lease probe rejection cannot fall through to an unprobed launch.
		firstState.providerOutagesSynced = false

		outcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, now, "", false, false, nil, nil)
		if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
			t.Fatalf("expired embedded lease probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
		}
		if firstRunner.starts.Load() != 0 || len(firstState.Running) != 0 {
			t.Fatalf("expired embedded lease probe launched worker: starts=%d running=%d", firstRunner.starts.Load(), len(firstState.Running))
		}
		if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue1.ID {
			t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue1.ID)
		}

		// Replacement runner can claim the expired probe.
		replacementRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(replacementRunner.release)
		replacementDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     replacementRunner,
			Now:        clock,
		})
		if err != nil {
			t.Fatalf("New(replacementDispatcher) error = %v", err)
		}
		replacementDispatcher.capacityController = controller
		replacementState := newState(cfg)
		replacementDispatcher.refreshBackendCapacity(t.Context(), &replacementState, now)
		issue2 := connector.Issue{ID: "issue-embedded-replacement", Identifier: "ISSUE-EMB-2", State: "Todo"}
		hub.claimsByID[issue2.ID] = Claimed{LeaseID: "lease-emb-2", FencingToken: 22}
		replOutcome := replacementDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &replacementState, issue2, 1, now, "", false, false, nil, nil)
		if !replOutcome.dispatched {
			t.Fatalf("replacement dispatch after expired embedded probe failed: %+v", replOutcome)
		}
		select {
		case <-replacementRunner.started:
		case <-t.Context().Done():
			t.Fatal("replacement probe worker did not start")
		}
		if replacementRunner.starts.Load() != 1 {
			t.Fatalf("replacement probe worker starts = %d, want 1", replacementRunner.starts.Load())
		}
		replRunning := replacementState.Running[issue2.ID]
		if !replRunning.CapacityProbe || replRunning.CapacityProbeLeaseID != "lease-emb-2" || replRunning.CapacityProbeFencingToken != 22 || replRunning.CapacityProbeAttempt != 2 {
			t.Fatalf("replacement running probe = %+v, want lease-emb-2 token 22 attempt 2", replRunning)
		}
		replRunning.cancel()
		<-replRunning.done
	})

	t.Run("active embedded lease probe expiring between receipt and adoption refuses launch and lets replacement claim", func(t *testing.T) {
		t.Parallel()

		receivedAt := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
		hubSkew := 5 * time.Minute
		hubReceivedAt := receivedAt.Add(hubSkew)
		current := receivedAt
		localClock := func() time.Time { return current }
		hubClock := func() time.Time { return current.Add(hubSkew) }
		scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		providerScope := providerScopeFromBackend(scope)
		hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
		issue1 := connector.Issue{ID: "issue-embedded-elapsed", Identifier: "ISSUE-ELAPSED-1", State: "Todo"}

		// Grant is active when received at T+0s with 2s remaining on the Hub clock.
		activeProbe := providercapacity.Outage{
			Scope:             providerScope,
			Kind:              "http_503",
			Reason:            "upstream 503",
			DetectedAt:        hubReceivedAt.Add(-time.Minute),
			LastObservedAt:    hubReceivedAt.Add(-time.Minute),
			ResumeAt:          hubReceivedAt.Add(-10 * time.Second),
			ProbeAttempts:     1,
			ProbeClaimID:      "probe_elapsed_1",
			ProbeIssueID:      issue1.ID,
			ProbeRunnerID:     "runner-1",
			ProbeLeaseID:      "lease-elapsed-1",
			ProbeFencingToken: 31,
			ProbeClaimedAt:    hubReceivedAt,
			ProbeExpiresAt:    hubReceivedAt.Add(2 * time.Second),
			UpdatedAt:         hubReceivedAt,
		}.EvaluateProbe(hubReceivedAt)
		if activeProbe.ProbeEligible || activeProbe.ProbeDueReason != "probe_claimed" {
			t.Fatalf("received probe = %+v, want active non-eligible probe_claimed grant", activeProbe)
		}

		probeCopy := activeProbe
		hub := &memoryHubProviderOutageScheduling{
			now: hubClock,
			outages: map[string]providercapacity.Outage{
				hubKey: activeProbe,
			},
			claimsByID: map[string]Claimed{
				issue1.ID: {
					Issue:              issue1,
					ClaimedAt:          hubReceivedAt,
					LeaseID:            "lease-elapsed-1",
					FencingToken:       31,
					LeaseExpiresAt:     hubReceivedAt.Add(time.Minute),
					LocalLeaseDeadline: receivedAt.Add(time.Minute),
					ServerTime:         hubReceivedAt,
					ServerTimeLocal:    receivedAt,
					CapacityProbe:      &probeCopy,
				},
			},
			onAdopt: func(issueID string) {
				if issueID == issue1.ID {
					// Advance clock 3s between claim receipt/AdoptClaim and probe adoption so the 2s grant expires.
					current = receivedAt.Add(3 * time.Second)
				}
			},
		}
		controller := backendCapacityTestController{scope: scope}
		cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

		firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(firstRunner.release)
		firstDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     firstRunner,
			Now:        localClock,
		})
		if err != nil {
			t.Fatalf("New(firstDispatcher) error = %v", err)
		}
		firstDispatcher.capacityController = controller
		firstState := newState(cfg)
		firstState.providerOutagesSynced = false

		outcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, receivedAt, "", false, false, nil, nil)
		if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
			t.Fatalf("elapsed embedded lease probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
		}
		if firstRunner.starts.Load() != 0 || len(firstState.Running) != 0 {
			t.Fatalf("elapsed embedded lease probe launched worker: starts=%d running=%d", firstRunner.starts.Load(), len(firstState.Running))
		}
		if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue1.ID {
			t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue1.ID)
		}

		// Replacement runner at T+3s observes expiry and claims the probe.
		replacementRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(replacementRunner.release)
		replacementDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     replacementRunner,
			Now:        localClock,
		})
		if err != nil {
			t.Fatalf("New(replacementDispatcher) error = %v", err)
		}
		replacementDispatcher.capacityController = controller
		replacementState := newState(cfg)
		replacementDispatcher.refreshBackendCapacity(t.Context(), &replacementState, current)
		issue2 := connector.Issue{ID: "issue-elapsed-replacement", Identifier: "ISSUE-ELAPSED-2", State: "Todo"}
		hub.claimsByID[issue2.ID] = Claimed{LeaseID: "lease-elapsed-2", FencingToken: 32}
		replOutcome := replacementDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &replacementState, issue2, 1, current, "", false, false, nil, nil)
		if !replOutcome.dispatched {
			t.Fatalf("replacement dispatch after elapsed embedded probe failed: %+v", replOutcome)
		}
		select {
		case <-replacementRunner.started:
		case <-t.Context().Done():
			t.Fatal("replacement probe worker did not start")
		}
		if replacementRunner.starts.Load() != 1 {
			t.Fatalf("replacement probe worker starts = %d, want 1", replacementRunner.starts.Load())
		}
		replRunning := replacementState.Running[issue2.ID]
		if !replRunning.CapacityProbe || replRunning.CapacityProbeLeaseID != "lease-elapsed-2" || replRunning.CapacityProbeFencingToken != 32 || replRunning.CapacityProbeAttempt != 2 {
			t.Fatalf("replacement running probe = %+v, want lease-elapsed-2 token 32 attempt 2", replRunning)
		}
		replRunning.cancel()
		<-replRunning.done
	})

	t.Run("cached matching-lease probe expiring during durable attempt startup refuses launch and lets replacement claim", func(t *testing.T) {
		t.Parallel()

		startAt := time.Date(2026, 12, 9, 8, 15, 0, 0, time.UTC)
		hubSkew := 5 * time.Minute
		hubStartAt := startAt.Add(hubSkew)
		current := startAt
		localClock := func() time.Time { return current }
		hubClock := func() time.Time { return current.Add(hubSkew) }
		scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		providerScope := providerScopeFromBackend(scope)
		hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
		issue1 := connector.Issue{ID: "issue-startup-expired", Identifier: "ISSUE-STARTUP-1", State: "Todo"}

		activeProbe := providercapacity.Outage{
			Scope:             providerScope,
			Kind:              "http_503",
			Reason:            "upstream 503",
			DetectedAt:        hubStartAt.Add(-time.Minute),
			LastObservedAt:    hubStartAt.Add(-time.Minute),
			ResumeAt:          hubStartAt.Add(-10 * time.Second),
			ProbeAttempts:     1,
			ProbeClaimID:      "probe_startup_1",
			ProbeIssueID:      issue1.ID,
			ProbeRunnerID:     "runner-1",
			ProbeLeaseID:      "lease-startup-1",
			ProbeFencingToken: 41,
			ProbeClaimedAt:    hubStartAt,
			ProbeExpiresAt:    hubStartAt.Add(2 * time.Second),
			UpdatedAt:         hubStartAt,
		}.EvaluateProbe(hubStartAt)

		hub := &memoryHubProviderOutageScheduling{
			now: hubClock,
			outages: map[string]providercapacity.Outage{
				hubKey: activeProbe,
			},
			claimsByID: map[string]Claimed{
				issue1.ID: {
					Issue:        issue1,
					ClaimedAt:    hubStartAt,
					LeaseID:      "lease-startup-1",
					FencingToken: 41,
				},
			},
		}
		attempts := &hookedWorkAttemptStore{
			recordingWorkAttemptStore: &recordingWorkAttemptStore{},
			onStart: func(attrs store.WorkAttemptStart) {
				if attrs.IssueID == issue1.ID {
					current = startAt.Add(3 * time.Second)
				}
			},
		}
		controller := backendCapacityTestController{scope: scope}
		cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

		firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(firstRunner.release)
		firstDispatcher, err := New(cfg, Dependencies{
			Connector:    &hubSchedulingConnector{},
			Scheduling:   hub,
			WorkAttempts: attempts,
			Runner:       firstRunner,
			Now:          localClock,
		})
		if err != nil {
			t.Fatalf("New(firstDispatcher) error = %v", err)
		}
		firstDispatcher.capacityController = controller
		firstState := newState(cfg)
		firstDispatcher.refreshBackendCapacity(t.Context(), &firstState, startAt)

		outcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, startAt, "", false, false, nil, nil)
		if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
			t.Fatalf("startup-expired cached lease probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
		}
		if firstRunner.starts.Load() != 0 || len(firstState.Running) != 0 {
			t.Fatalf("startup-expired cached lease probe launched worker: starts=%d running=%d", firstRunner.starts.Load(), len(firstState.Running))
		}
		if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue1.ID {
			t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue1.ID)
		}

		replacementRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(replacementRunner.release)
		replacementDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     replacementRunner,
			Now:        localClock,
		})
		if err != nil {
			t.Fatalf("New(replacementDispatcher) error = %v", err)
		}
		replacementDispatcher.capacityController = controller
		replacementState := newState(cfg)
		replacementDispatcher.refreshBackendCapacity(t.Context(), &replacementState, current)
		issue2 := connector.Issue{ID: "issue-startup-replacement", Identifier: "ISSUE-STARTUP-2", State: "Todo"}
		hub.claimsByID[issue2.ID] = Claimed{LeaseID: "lease-startup-2", FencingToken: 42}
		replOutcome := replacementDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &replacementState, issue2, 1, current, "", false, false, nil, nil)
		if !replOutcome.dispatched {
			t.Fatalf("replacement dispatch after startup-expired probe failed: %+v", replOutcome)
		}
		select {
		case <-replacementRunner.started:
		case <-t.Context().Done():
			t.Fatal("replacement probe worker did not start")
		}
		if replacementRunner.starts.Load() != 1 {
			t.Fatalf("replacement probe worker starts = %d, want 1", replacementRunner.starts.Load())
		}
		replRunning := replacementState.Running[issue2.ID]
		if !replRunning.CapacityProbe || replRunning.CapacityProbeLeaseID != "lease-startup-2" || replRunning.CapacityProbeFencingToken != 42 || replRunning.CapacityProbeAttempt != 2 {
			t.Fatalf("replacement running probe = %+v, want lease-startup-2 token 42 attempt 2", replRunning)
		}
		replRunning.cancel()
		<-replRunning.done
	})

	t.Run("direct claim_probe expiring in transit refuses launch and lets replacement claim", func(t *testing.T) {
		t.Parallel()

		startAt := time.Date(2026, 12, 9, 8, 30, 0, 0, time.UTC)
		hubSkew := 5 * time.Minute
		hubStartAt := startAt.Add(hubSkew)
		current := startAt
		localClock := func() time.Time { return current }
		hubClock := func() time.Time { return current.Add(hubSkew) }
		scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		providerScope := providerScopeFromBackend(scope)
		hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
		issue1 := connector.Issue{ID: "issue-transit-expired", Identifier: "ISSUE-TRANSIT-1", State: "Todo"}
		slowDelivery := true

		hub := &memoryHubProviderOutageScheduling{
			now:           hubClock,
			claimProbeTTL: 2 * time.Second,
			onClaimProbeDeliver: func() {
				if slowDelivery {
					slowDelivery = false
					current = startAt.Add(3 * time.Second)
				}
			},
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:          providerScope,
					Kind:           "http_503",
					Reason:         "upstream 503",
					DetectedAt:     hubStartAt.Add(-time.Minute),
					LastObservedAt: hubStartAt.Add(-time.Minute),
					ResumeAt:       hubStartAt,
					NextProbeAt:    hubStartAt,
					UpdatedAt:      hubStartAt.Add(-time.Minute),
				},
			},
			claimsByID: map[string]Claimed{
				issue1.ID: {LeaseID: "lease-transit-1", FencingToken: 51},
			},
		}
		controller := backendCapacityTestController{scope: scope}
		cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})

		firstRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(firstRunner.release)
		firstDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     firstRunner,
			Now:        localClock,
		})
		if err != nil {
			t.Fatalf("New(firstDispatcher) error = %v", err)
		}
		firstDispatcher.capacityController = controller
		firstState := newState(cfg)
		firstDispatcher.refreshBackendCapacity(t.Context(), &firstState, startAt)

		outcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, startAt, "", false, false, nil, nil)
		if outcome.reason != dispatchIssueFailureBackendCapacityPaused {
			t.Fatalf("transit-expired claim_probe dispatch reason = %q, want %q", outcome.reason, dispatchIssueFailureBackendCapacityPaused)
		}
		if firstRunner.starts.Load() != 0 || len(firstState.Running) != 0 {
			t.Fatalf("transit-expired claim_probe launched worker: starts=%d running=%d", firstRunner.starts.Load(), len(firstState.Running))
		}
		if len(hub.releasedIDs) != 1 || hub.releasedIDs[0] != issue1.ID {
			t.Fatalf("released claims = %v, want [%s]", hub.releasedIDs, issue1.ID)
		}

		replacementRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
		defer close(replacementRunner.release)
		replacementDispatcher, err := New(cfg, Dependencies{
			Connector:  &hubSchedulingConnector{},
			Scheduling: hub,
			Runner:     replacementRunner,
			Now:        localClock,
		})
		if err != nil {
			t.Fatalf("New(replacementDispatcher) error = %v", err)
		}
		replacementDispatcher.capacityController = controller
		replacementState := newState(cfg)
		replacementDispatcher.refreshBackendCapacity(t.Context(), &replacementState, current)
		issue2 := connector.Issue{ID: "issue-transit-replacement", Identifier: "ISSUE-TRANSIT-2", State: "Todo"}
		hub.claimsByID[issue2.ID] = Claimed{LeaseID: "lease-transit-2", FencingToken: 52}
		replOutcome := replacementDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &replacementState, issue2, 1, current, "", false, false, nil, nil)
		if !replOutcome.dispatched {
			t.Fatalf("replacement dispatch after transit-expired claim_probe failed: %+v", replOutcome)
		}
		select {
		case <-replacementRunner.started:
		case <-t.Context().Done():
			t.Fatal("replacement probe worker did not start")
		}
		if replacementRunner.starts.Load() != 1 {
			t.Fatalf("replacement probe worker starts = %d, want 1", replacementRunner.starts.Load())
		}
		replRunning := replacementState.Running[issue2.ID]
		if !replRunning.CapacityProbe || replRunning.CapacityProbeLeaseID != "lease-transit-2" || replRunning.CapacityProbeFencingToken != 52 || replRunning.CapacityProbeAttempt != 2 {
			t.Fatalf("replacement running probe = %+v, want lease-transit-2 token 52 attempt 2", replRunning)
		}
		replRunning.cancel()
		<-replRunning.done
	})
}

type hookedWorkAttemptStore struct {
	*recordingWorkAttemptStore
	onStart func(store.WorkAttemptStart)
}

func (s *hookedWorkAttemptStore) StartWorkAttempt(ctx context.Context, attrs store.WorkAttemptStart) (int64, error) {
	if s.onStart != nil {
		s.onStart(attrs)
	}
	return s.recordingWorkAttemptStore.StartWorkAttempt(ctx, attrs)
}

func TestStartValidatorStageHonorsRejectedProbeClaim(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{now: clock}
	controller := backendCapacityTestController{scope: scope}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})

	first := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	firstState := newState(cfg)
	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
		errors.New("unexpected status 503"),
	))
	recorded := first.registerBackendOutage(t.Context(), &firstState, capacityErr, current, false)

	current = recorded.NextProbeAt
	validator := &backendCapacityTestValidator{requests: make(chan ValidatorRequest, 1)}
	second := &Orchestrator{
		cfg:                     cfg,
		scheduling:              hub,
		validator:               validator,
		validatorCapacity:       controller,
		validatorRuns:           map[string]Running{},
		validatorResults:        map[string]validatorStageResult{},
		validatorFailures:       map[string]validatorStageFailure{},
		validatorCapacityEvents: make(chan validatorCapacityEvent, 1),
		now:                     clock,
		done:                    make(chan struct{}),
	}
	secondState := newState(cfg)
	second.refreshBackendCapacity(t.Context(), &secondState, current)

	if !first.markBackendCapacityProbe(t.Context(), &firstState, scope.Key(), "validator:issue-1", current) {
		t.Fatal("first runner failed to claim validator probe")
	}

	issue := connector.Issue{
		ID:          "issue-2",
		State:       "In Progress",
		PullRequest: &connector.PullRequest{HeadSHA: "head-2"},
	}
	second.startValidatorStage(t.Context(), &secondState, issue, current)
	second.validatorWG.Wait()
	select {
	case req := <-validator.requests:
		t.Fatalf("rejected validator probe claim started validator: %+v", req)
	default:
	}
	if len(second.validatorRuns) != 0 {
		t.Fatalf("validatorRuns not cleaned up after rejected probe claim: %+v", second.validatorRuns)
	}
	if synced := secondState.BackendOutages[scope.Key()]; synced.ProbeIssueID != "validator:issue-1" {
		t.Fatalf("second runner did not sync winning validator probe claim: %+v", synced)
	}
}

func TestReplacementValidatorUsesHubOutageDecision(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		firstReadFail    bool
		claimed          bool
		providerOnly     bool
		subscriptionDone bool
	}{
		{name: "provider-only outage waits then claims when due", providerOnly: true},
		{name: "unavailable snapshot then active probe blocks both launches", firstReadFail: true, claimed: true},
		{name: "subscription usage limit finalizes claimed http 503 probe", subscriptionDone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
			deadline := current.Add(time.Minute)
			clock := func() time.Time { return current }
			scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
			outageScope := providerScopeFromBackend(scope)
			if tc.providerOnly {
				outageScope = providercapacity.OutageScope{Provider: scope.Provider}
			}
			outage := providercapacity.Outage{Scope: outageScope, Kind: "http_503", NextProbeAt: deadline}
			if tc.claimed {
				outage.ProbeIssueID = "validator:first"
				outage.ProbeAttempts = 1
				outage.ProbeExpiresAt = deadline
			}
			hubScope := backendcapacity.Scope{BackendID: outageScope.BackendID, BackendKind: outageScope.BackendKind, Provider: outageScope.Provider}.Normalize()
			key := hubScope.Key()
			hub := &memoryHubProviderOutageScheduling{now: clock, outages: map[string]providercapacity.Outage{key: outage}}
			if tc.firstReadFail {
				hub.onList = func() error { return errors.New("outage list unavailable") }
			}
			validator := &backendCapacityTestValidator{requests: make(chan ValidatorRequest, 2)}
			if tc.subscriptionDone {
				resetAt := deadline.Add(30 * time.Minute)
				validator.err = backendcapacity.NewError(
					scope,
					backendcapacity.Details{
						Type:    backendcapacity.ErrorTypeUsageLimit,
						Kind:    "usage_limit",
						Reason:  "subscription usage limit reached",
						ResetAt: &resetAt,
					},
					errors.New("subscription usage limit"),
				)
			}
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
			replacement := &Orchestrator{
				cfg: cfg, scheduling: hub, validator: validator,
				validatorCapacity:       backendCapacityTestController{scope: scope},
				validatorCapacityEvents: make(chan validatorCapacityEvent, 2),
				now:                     clock, done: make(chan struct{}),
			}
			state := newState(cfg)
			issue := connector.Issue{ID: "replacement", State: "In Progress", PullRequest: &connector.PullRequest{HeadSHA: "head"}}
			start := func() {
				replacement.refreshBackendCapacity(t.Context(), &state, current)
				replacement.startValidatorStage(t.Context(), &state, issue, current)
				replacement.validatorWG.Wait()
			}
			start()
			if len(validator.requests) != 0 {
				t.Fatalf("validator started before Hub confirmed eligibility: %s", current)
			}
			hub.onList = nil
			if tc.claimed {
				start()
				if len(validator.requests) != 0 {
					t.Fatal("validator started while the recovered probe was owned")
				}
			}
			current = deadline
			start()
			if len(validator.requests) != 1 {
				t.Fatalf("validator launches when due = %d, want 1", len(validator.requests))
			}
			wantAttempts := outage.ProbeAttempts + 1
			claimed := hub.outages[key]
			if claimed.ProbeIssueID != "validator:replacement" || claimed.ProbeAttempts != wantAttempts {
				t.Fatalf("Hub claim when due = %+v, want replacement attempt %d", claimed, wantAttempts)
			}
			select {
			case event := <-replacement.validatorCapacityEvents:
				if event.Scope != hubScope || event.ProbeAttempt != wantAttempts {
					t.Fatalf("validator completion = %+v, want claimed scope and attempt %d", event, wantAttempts)
				}
				if tc.subscriptionDone {
					replacement.handleValidatorCapacityEvent(&state, event)
					current = deadline.Add(time.Minute)
					second := &Orchestrator{
						cfg:               cfg,
						scheduling:        hub,
						validatorCapacity: backendCapacityTestController{scope: scope},
						now:               clock,
					}
					secondState := newState(cfg)
					second.refreshBackendCapacity(t.Context(), &secondState, current)
					recovered := secondState.BackendOutages[key]
					if recovered.Kind != "http_503" {
						t.Fatalf("second runner outage kind = %q, want http_503", recovered.Kind)
					}
					eligible, _, reason, _ := recovered.ProbeDecision(current)
					if recovered.ProbeClaimID != "" || recovered.ProbeIssueID != "" || reason == "probe_claimed" || !eligible {
						t.Fatalf("second runner before expiry = %+v (eligible=%t reason=%q), want finalized unclaimed eligible probe", recovered, eligible, reason)
					}
				}
			default:
				t.Fatal("validator did not report its claimed probe completion")
			}
		})
	}
}

func TestOrchestratorPersistsUnsupportedCapacityReadAcrossRestart(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{now: clock}
	cfg := normalizeConfig(Config{BillingMode: "metered", ActiveStates: []string{"Todo", "In Progress"}})

	var firstReads atomic.Int32
	firstController := backendCapacityTestController{
		scope: scope,
		read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
			firstReads.Add(1)
			return runpkg.CapacityObservation{}, runpkg.ErrCapacityReadUnsupported
		},
	}
	first := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: firstController,
		capacityReader:     firstController,
		now:                clock,
	}
	firstState := newState(cfg)

	resetAt := current.Add(30 * time.Minute)
	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota exhausted", ResetAt: &resetAt},
		errors.New("metered quota exhausted"),
	))
	recorded := first.registerBackendOutage(t.Context(), &firstState, capacityErr, current, false)
	if recorded.ProbeDueReason != "waiting_for_provider_status" {
		t.Fatalf("initial ProbeDueReason = %q, want waiting_for_provider_status", recorded.ProbeDueReason)
	}

	// Advance clock to NextProbeAt so first runner performs live capacity read and observes ErrCapacityReadUnsupported.
	current = recorded.NextProbeAt
	first.refreshBackendCapacity(t.Context(), &firstState, current)
	if firstReads.Load() != 1 {
		t.Fatalf("first runner status reads = %d, want 1", firstReads.Load())
	}

	// Replacement runner restarts with empty memory and its own capacity reader.
	// It must recover the persisted unsupported-read decision from Hub without performing another status read.
	var replacementReads atomic.Int32
	replacementController := backendCapacityTestController{
		scope: scope,
		read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
			replacementReads.Add(1)
			return runpkg.CapacityObservation{}, runpkg.ErrCapacityReadUnsupported
		},
	}
	replacement := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: replacementController,
		capacityReader:     replacementController,
		now:                clock,
	}
	replacementState := newState(cfg)
	replacement.refreshBackendCapacity(t.Context(), &replacementState, current)
	if replacementReads.Load() != 0 {
		t.Fatalf("replacement runner performed redundant status read (%d) before delay elapsed", replacementReads.Load())
	}
	recovered, ok := replacementState.BackendOutages[scope.Key()]
	if !ok {
		t.Fatal("replacement runner did not recover outage after unsupported capacity read")
	}
	if !recovered.QuotaReadUnsupported || recovered.ProbeAttempts != 1 || !recovered.NextProbeAt.Equal(recorded.ResumeAt) || recovered.ProbeDueReason != "waiting_for_next_probe" {
		t.Fatalf("replacement recovered outage = %+v, want QuotaReadUnsupported=true ProbeAttempts=1 NextProbeAt=%s waiting_for_next_probe", recovered, recorded.ResumeAt)
	}

	// Once ResumeAt arrives, replacement runner sees canary probe is eligible.
	current = recorded.ResumeAt
	eligible, dueAt, reason, _ := recovered.ProbeDecision(current)
	if !eligible || !dueAt.Equal(recorded.ResumeAt) || reason != "next_probe_due" {
		t.Fatalf("replacement ProbeDecision at ResumeAt = (%t, %s, %q), want eligible next_probe_due at %s", eligible, dueAt, reason, recorded.ResumeAt)
	}
}

func TestOrchestratorLiveStatusRecoveryPreservesHubDecision(t *testing.T) {
	t.Parallel()

	scope := backendcapacity.Scope{BackendID: "codex-metered", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{BillingMode: "metered", ActiveStates: []string{"Todo", "In Progress"}})

	t.Run("canary recovery sends completion time", func(t *testing.T) {
		t.Parallel()
		completedAt := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		reportedAt := completedAt.Add(time.Minute)
		clock := func() time.Time { return reportedAt }
		hub := &memoryHubProviderOutageScheduling{now: clock}
		hub.onRecover = func(_ string, mutation tracker.ProviderOutageMutation) error {
			if !mutation.CapacityProbe || mutation.ObservedAt == nil || !mutation.ObservedAt.Equal(completedAt) {
				t.Errorf("canary recovery observed_at = %v, want completion time %s", mutation.ObservedAt, completedAt)
			}
			return nil
		}
		orch := &Orchestrator{cfg: cfg, scheduling: hub, now: clock}
		state := newState(cfg)
		state.BackendOutages[scope.Key()] = BackendOutage{Scope: scope, Kind: "http_503"}
		orch.recoverBackendCapacity(t.Context(), &state, Running{CapacityScope: scope, CapacityProbe: true}, completedAt)
		if _, recovered := state.BackendRecoveries[scope.Key()]; !recovered {
			t.Fatal("canary recovery was not applied")
		}
	})

	t.Run("rejected_by_concurrent_claim", func(t *testing.T) {
		t.Parallel()
		current := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		clock := func() time.Time { return current }
		hub := &memoryHubProviderOutageScheduling{now: clock}

		resetAt := current.Add(30 * time.Minute)
		capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
			scope,
			backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota exhausted", ResetAt: &resetAt},
			errors.New("metered quota exhausted"),
		))

		claimExpiresAt := current.Add(15 * time.Minute)
		controller := backendCapacityTestController{
			scope: scope,
			read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
				hub.mu.Lock()
				key := scope.BackendID + "\x00" + scope.BackendKind + "\x00" + scope.Provider
				outage := hub.outages[key]
				outage.ProbeIssueID = "wi_winning_probe"
				outage.ProbeRunnerID = "runner_b"
				outage.ProbeLeaseID = "lease_b"
				outage.ProbeFencingToken = 9
				outage.ProbeClaimedAt = current
				outage.ProbeExpiresAt = claimExpiresAt
				outage.NextProbeAt = time.Time{}
				outage.ProbeAttempts = 1
				outage.LastProbeResult = "in_progress"
				hub.outages[key] = outage
				hub.mu.Unlock()
				return runpkg.CapacityObservation{
					Status: runpkg.CapacityStatus{Available: true, Exhausted: false, Detail: "quota available"},
				}, nil
			},
		}

		orch := &Orchestrator{
			cfg:                cfg,
			scheduling:         hub,
			capacityController: controller,
			capacityReader:     controller,
			now:                clock,
		}
		state := newState(cfg)
		recorded := orch.registerBackendOutage(t.Context(), &state, capacityErr, current, false)
		retryDue := recorded.ResumeAt
		state.Retry["wi_waiting"] = Retry{
			DueAt:         retryDue,
			CapacityScope: scope,
		}

		current = recorded.NextProbeAt
		orch.refreshBackendCapacity(t.Context(), &state, current)

		kept, ok := state.BackendOutages[scope.Key()]
		if !ok {
			t.Fatal("rejected live-status recovery deleted cached outage")
		}
		if kept.ProbeIssueID != "wi_winning_probe" || kept.ProbeRunnerID != "runner_b" || kept.ProbeLeaseID != "lease_b" || kept.ProbeFencingToken != 9 {
			t.Fatalf("cached outage did not preserve winning claim: %+v", kept)
		}
		if _, recovered := state.BackendRecoveries[scope.Key()]; recovered {
			t.Fatal("rejected live-status recovery recorded BackendRecoveries")
		}
		if got := state.Retry["wi_waiting"].DueAt; !got.Equal(retryDue) {
			t.Fatalf("retry hold DueAt = %s, want preserved %s", got, retryDue)
		}
	})

	t.Run("uncertain_write_committed_on_hub", func(t *testing.T) {
		t.Parallel()
		current := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		clock := func() time.Time { return current }
		hub := &memoryHubProviderOutageScheduling{now: clock}
		hub.onRecover = func(key string, _ tracker.ProviderOutageMutation) error {
			delete(hub.outages, key)
			return errors.New("connection reset after commit")
		}

		resetAt := current.Add(30 * time.Minute)
		capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
			scope,
			backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota exhausted", ResetAt: &resetAt},
			errors.New("metered quota exhausted"),
		))
		controller := backendCapacityTestController{
			scope: scope,
			read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
				return runpkg.CapacityObservation{
					Status: runpkg.CapacityStatus{Available: true, Exhausted: false, Detail: "quota available"},
				}, nil
			},
		}
		orch := &Orchestrator{
			cfg:                cfg,
			scheduling:         hub,
			capacityController: controller,
			capacityReader:     controller,
			now:                clock,
		}
		state := newState(cfg)
		recorded := orch.registerBackendOutage(t.Context(), &state, capacityErr, current, false)
		state.Retry["wi_waiting"] = Retry{
			DueAt:         recorded.ResumeAt,
			CapacityScope: scope,
		}

		current = recorded.NextProbeAt
		orch.refreshBackendCapacity(t.Context(), &state, current)

		if _, stillActive := state.BackendOutages[scope.Key()]; stillActive {
			t.Fatal("reconciled committed recovery left outage active")
		}
		if _, recovered := state.BackendRecoveries[scope.Key()]; !recovered {
			t.Fatal("reconciled committed recovery did not record BackendRecoveries")
		}
		if got := state.Retry["wi_waiting"].DueAt; !got.Equal(current) {
			t.Fatalf("reconciled retry DueAt = %s, want released %s", got, current)
		}
	})

	t.Run("uncertain_write_unreconcilable", func(t *testing.T) {
		t.Parallel()
		current := time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)
		clock := func() time.Time { return current }
		hub := &memoryHubProviderOutageScheduling{now: clock}

		resetAt := current.Add(30 * time.Minute)
		capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
			scope,
			backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota exhausted", ResetAt: &resetAt},
			errors.New("metered quota exhausted"),
		))
		controller := backendCapacityTestController{
			scope: scope,
			read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
				hub.mu.Lock()
				hub.onRecover = func(string, tracker.ProviderOutageMutation) error { return errors.New("hub timeout") }
				hub.onList = func() error { return errors.New("hub unavailable") }
				hub.mu.Unlock()
				return runpkg.CapacityObservation{
					Status: runpkg.CapacityStatus{Available: true, Exhausted: false, Detail: "quota available"},
				}, nil
			},
		}
		orch := &Orchestrator{
			cfg:                cfg,
			scheduling:         hub,
			capacityController: controller,
			capacityReader:     controller,
			now:                clock,
		}
		state := newState(cfg)
		recorded := orch.registerBackendOutage(t.Context(), &state, capacityErr, current, false)
		retryDue := recorded.ResumeAt
		state.Retry["wi_waiting"] = Retry{
			DueAt:         retryDue,
			CapacityScope: scope,
		}

		current = recorded.NextProbeAt
		orch.refreshBackendCapacity(t.Context(), &state, current)

		if _, stillActive := state.BackendOutages[scope.Key()]; !stillActive {
			t.Fatal("unreconcilable recovery deleted cached outage")
		}
		if _, recovered := state.BackendRecoveries[scope.Key()]; recovered {
			t.Fatal("unreconcilable recovery recorded BackendRecoveries")
		}
		if got := state.Retry["wi_waiting"].DueAt; !got.Equal(retryDue) {
			t.Fatalf("unreconcilable retry hold DueAt = %s, want preserved %s", got, retryDue)
		}
	})
}

func TestOperatorClearRequiresHubConfirmationAndReconcilesUncertainWrite(t *testing.T) {
	t.Parallel()

	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	baseTime := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)

	cases := []struct {
		name             string
		configureHub     func(hub *memoryHubProviderOutageScheduling, key string)
		wantCleared      int
		wantOutageActive bool
		wantRecovered    bool
		wantRetryDueAt   time.Time
	}{
		{
			name: "rejected_clear_preserves_outage_and_retry_hold",
			configureHub: func(hub *memoryHubProviderOutageScheduling, _ string) {
				hub.onClear = func(_ string) error {
					return errors.New("hub rejected operator clear")
				}
			},
			wantCleared:      0,
			wantOutageActive: true,
			wantRecovered:    false,
			wantRetryDueAt:   baseTime.Add(5 * time.Minute),
		},
		{
			name: "uncertain_clear_committed_on_hub_reconciles_and_releases_retry",
			configureHub: func(hub *memoryHubProviderOutageScheduling, key string) {
				hub.onClear = func(_ string) error {
					delete(hub.outages, key)
					return errors.New("connection reset after commit")
				}
			},
			wantCleared:      1,
			wantOutageActive: false,
			wantRecovered:    true,
			wantRetryDueAt:   baseTime.Add(time.Minute),
		},
		{
			name: "uncertain_clear_unreconcilable_preserves_outage_and_retry_hold",
			configureHub: func(hub *memoryHubProviderOutageScheduling, _ string) {
				hub.onClear = func(_ string) error {
					return errors.New("hub timeout")
				}
				hub.onList = func() error {
					return errors.New("hub unavailable")
				}
			},
			wantCleared:      0,
			wantOutageActive: true,
			wantRecovered:    false,
			wantRetryDueAt:   baseTime.Add(5 * time.Minute),
		},
		{
			name:             "confirmed_clear_removes_outage_and_releases_retry",
			configureHub:     func(_ *memoryHubProviderOutageScheduling, _ string) {},
			wantCleared:      1,
			wantOutageActive: false,
			wantRecovered:    true,
			wantRetryDueAt:   baseTime.Add(time.Minute),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			current := baseTime
			clock := func() time.Time { return current }
			hub := &memoryHubProviderOutageScheduling{now: clock}
			orch := &Orchestrator{
				cfg:                cfg,
				scheduling:         hub,
				capacityController: backendCapacityTestController{scope: scope},
				now:                clock,
			}
			state := newState(cfg)
			capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
				scope,
				backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
				errors.New("unexpected status 503"),
			))
			orch.registerBackendOutage(t.Context(), &state, capacityErr, current, false)

			retryDue := baseTime.Add(5 * time.Minute)
			state.Retry["wi_waiting"] = Retry{
				DueAt:         retryDue,
				CapacityScope: scope,
			}

			hubKey := scope.BackendID + "\x00" + scope.BackendKind + "\x00" + scope.Provider
			tc.configureHub(hub, hubKey)

			clearedAt := baseTime.Add(time.Minute)
			current = clearedAt
			cleared := orch.clearBackendCapacity(&state, scope.BackendID, clearedAt)
			if len(cleared) != tc.wantCleared {
				t.Fatalf("clearBackendCapacity() len = %d, want %d", len(cleared), tc.wantCleared)
			}
			_, stillActive := state.BackendOutages[scope.Key()]
			if stillActive != tc.wantOutageActive {
				t.Fatalf("outage active = %t, want %t", stillActive, tc.wantOutageActive)
			}
			_, recovered := state.BackendRecoveries[scope.Key()]
			if recovered != tc.wantRecovered {
				t.Fatalf("BackendRecoveries recorded = %t, want %t", recovered, tc.wantRecovered)
			}
			if got := state.Retry["wi_waiting"].DueAt; !got.Equal(tc.wantRetryDueAt) {
				t.Fatalf("retry DueAt = %s, want %s", got, tc.wantRetryDueAt)
			}
		})
	}
}

func TestReportAndStatusObservationRequireHubConfirmationAndMatchFreshRunner(t *testing.T) {
	t.Parallel()

	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	baseTime := time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)

	t.Run("ordinary_report", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name             string
			configureHub     func(hub *memoryHubProviderOutageScheduling, now time.Time)
			wantOutageActive bool
			wantRetry        bool
			wantPaused       bool
		}{
			{
				name: "rejected_report_does_not_install_local_outage_or_schedule_retry",
				configureHub: func(hub *memoryHubProviderOutageScheduling, _ time.Time) {
					hub.onReport = func(_ string, _ tracker.ProviderOutageMutation) error {
						return errors.New("hub rejected report")
					}
				},
				wantOutageActive: false,
				wantRetry:        false,
				wantPaused:       false,
			},
			{
				name: "uncertain_report_committed_on_hub_reconciles_to_hub_facts",
				configureHub: func(hub *memoryHubProviderOutageScheduling, now time.Time) {
					hub.onReport = func(key string, mutation tracker.ProviderOutageMutation) error {
						outage := providercapacity.Outage{
							Scope:          mutation.Scope.Normalize(),
							Kind:           mutation.Kind,
							Reason:         mutation.Reason,
							DetectedAt:     now,
							LastObservedAt: now,
							ResumeAt:       now.Add(15 * time.Minute),
							NextProbeAt:    now.Add(15 * time.Minute),
							UpdatedAt:      now,
						}
						hub.outages[key] = outage
						return errors.New("connection reset after commit")
					}
				},
				wantOutageActive: true,
				wantRetry:        true,
				wantPaused:       true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				current := baseTime
				clock := func() time.Time { return current }
				hub := &memoryHubProviderOutageScheduling{now: clock, outages: map[string]providercapacity.Outage{}}
				tc.configureHub(hub, current)

				controller := backendCapacityTestController{scope: scope}
				orig := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
				origState := newState(cfg)
				issue := connector.Issue{ID: "wi_report_check", State: "Todo"}
				origState.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: current}
				running := Running{Issue: issue, Attempt: 1, CapacityScope: scope, StartedAt: current.Add(-time.Second)}

				capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
					scope,
					backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
					errors.New("unexpected status 503"),
				))
				orig.handleBackendCapacityError(t.Context(), &origState, runpkg.Completion{
					CompletedAt: current,
					Err:         capacityErr,
				}, running, capacityErr)

				fresh := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
				freshState := newState(cfg)
				fresh.refreshBackendCapacity(t.Context(), &freshState, current)

				origOutage, origActive := origState.BackendOutages[scope.Key()]
				freshOutage, freshActive := freshState.BackendOutages[scope.Key()]
				if origActive != tc.wantOutageActive || freshActive != tc.wantOutageActive {
					t.Fatalf("outage active orig=%t fresh=%t, want %t", origActive, freshActive, tc.wantOutageActive)
				}
				if origActive && (!origOutage.NextProbeAt.Equal(freshOutage.NextProbeAt) || origOutage.ProbeDueReason != freshOutage.ProbeDueReason) {
					t.Fatalf("orig outage (%+v) != fresh outage (%+v)", origOutage, freshOutage)
				}

				retry, hasRetry := origState.Retry[issue.ID]
				if hasRetry != tc.wantRetry {
					t.Fatalf("retry scheduled = %t, want %t (retry=%+v)", hasRetry, tc.wantRetry, retry)
				}
				if hasRetry && !retry.DueAt.Equal(freshOutage.NextProbeAt) {
					t.Fatalf("retry DueAt = %s, want Hub-confirmed %s", retry.DueAt, freshOutage.NextProbeAt)
				}

				req := runpkg.RunRequest{Issue: connector.Issue{ID: "wi_next", State: "Todo"}}
				_, _, origPaused := orig.backendCapacityDispatch(&origState, req, current)
				_, _, freshPaused := fresh.backendCapacityDispatch(&freshState, req, current)
				if origPaused != tc.wantPaused || freshPaused != tc.wantPaused {
					t.Fatalf("dispatch paused orig=%t fresh=%t, want %t", origPaused, freshPaused, tc.wantPaused)
				}
			})
		}
	})

	t.Run("observe_status", func(t *testing.T) {
		t.Parallel()
		meteredCfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, BillingMode: "metered"})
		resetAt := baseTime.Add(30 * time.Minute)
		cases := []struct {
			name                     string
			configureHub             func(hub *memoryHubProviderOutageScheduling, key string, now time.Time)
			wantQuotaReadUnsupported bool
			wantProbeAttempts        int
			wantNextProbeAt          time.Time
		}{
			{
				name: "rejected_observation_preserves_hub_state_and_matches_fresh_runner",
				configureHub: func(hub *memoryHubProviderOutageScheduling, _ string, _ time.Time) {
					hub.onObserve = func(_ string, _ tracker.ProviderOutageMutation) error {
						return errors.New("hub rejected observe_status")
					}
				},
				wantQuotaReadUnsupported: false,
				wantProbeAttempts:        0,
				wantNextProbeAt:          baseTime.Add(backendCapacityProbeDelay),
			},
			{
				name: "uncertain_observation_committed_on_hub_reconciles_to_hub_state",
				configureHub: func(hub *memoryHubProviderOutageScheduling, key string, now time.Time) {
					hub.onObserve = func(_ string, mutation tracker.ProviderOutageMutation) error {
						outage := hub.outages[key]
						outage.LastProbeAt = now
						outage.QuotaReadUnsupported = mutation.QuotaReadUnsupported
						if outage.QuotaReadUnsupported {
							if outage.NextProbeAt.Before(outage.ResumeAt) {
								outage.NextProbeAt = outage.ResumeAt
							}
						} else {
							outage.NextProbeAt = now.Add(providercapacity.OutageProbeDelay)
						}
						outage.ProbeAttempts++
						outage.LastProbeResult = mutation.LastProbeResult
						outage.LastProbeDetail = mutation.LastProbeDetail
						hub.outages[key] = outage
						return errors.New("connection reset after commit")
					}
				},
				wantQuotaReadUnsupported: true,
				wantProbeAttempts:        1,
				wantNextProbeAt:          resetAt.Add(backendCapacityResetJitter),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				current := baseTime
				clock := func() time.Time { return current }
				hub := &memoryHubProviderOutageScheduling{now: clock, outages: map[string]providercapacity.Outage{}}
				controller := backendCapacityTestController{
					scope: scope,
					read: func(context.Context, backendcapacity.Scope, time.Time) (runpkg.CapacityObservation, error) {
						return runpkg.CapacityObservation{}, runpkg.ErrCapacityReadUnsupported
					},
				}
				orig := &Orchestrator{
					cfg:                meteredCfg,
					scheduling:         hub,
					capacityController: controller,
					capacityReader:     controller,
					now:                clock,
				}
				origState := newState(meteredCfg)
				capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
					scope,
					backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota", ResetAt: &resetAt},
					errors.New("metered quota exhausted"),
				))
				recorded := orig.registerBackendOutage(t.Context(), &origState, capacityErr, current, false)

				hubKey := scope.BackendID + "\x00" + scope.BackendKind + "\x00" + scope.Provider
				current = recorded.NextProbeAt
				tc.configureHub(hub, hubKey, current)

				orig.refreshBackendCapacity(t.Context(), &origState, current)

				fresh := &Orchestrator{cfg: meteredCfg, scheduling: hub, capacityController: controller, now: clock}
				freshState := newState(meteredCfg)
				fresh.refreshBackendCapacity(t.Context(), &freshState, current)

				origOutage := origState.BackendOutages[scope.Key()]
				freshOutage := freshState.BackendOutages[scope.Key()]
				if origOutage.QuotaReadUnsupported != tc.wantQuotaReadUnsupported || freshOutage.QuotaReadUnsupported != tc.wantQuotaReadUnsupported {
					t.Fatalf("QuotaReadUnsupported orig=%t fresh=%t, want %t", origOutage.QuotaReadUnsupported, freshOutage.QuotaReadUnsupported, tc.wantQuotaReadUnsupported)
				}
				if origOutage.ProbeAttempts != tc.wantProbeAttempts || freshOutage.ProbeAttempts != tc.wantProbeAttempts {
					t.Fatalf("ProbeAttempts orig=%d fresh=%d, want %d", origOutage.ProbeAttempts, freshOutage.ProbeAttempts, tc.wantProbeAttempts)
				}
				if !origOutage.NextProbeAt.Equal(tc.wantNextProbeAt) || !freshOutage.NextProbeAt.Equal(tc.wantNextProbeAt) {
					t.Fatalf("NextProbeAt orig=%s fresh=%s, want %s", origOutage.NextProbeAt, freshOutage.NextProbeAt, tc.wantNextProbeAt)
				}
				origElig, origDue, origReason, _ := origOutage.ProbeDecision(current)
				freshElig, freshDue, freshReason, _ := freshOutage.ProbeDecision(current)
				if origElig != freshElig || !origDue.Equal(freshDue) || origReason != freshReason {
					t.Fatalf("ProbeDecision orig=(%t,%s,%q) != fresh=(%t,%s,%q)", origElig, origDue, origReason, freshElig, freshDue, freshReason)
				}
			})
		}

		t.Run("skewed_runner_clock_exhausted_observation_uses_hub_time", func(t *testing.T) {
			t.Parallel()
			hubNow := baseTime
			hubClock := func() time.Time { return hubNow }
			skew := 15 * time.Minute
			skewedRunnerClock := func() time.Time { return hubNow.Add(skew) }
			var observedMutation tracker.ProviderOutageMutation
			hub := &memoryHubProviderOutageScheduling{
				now:     hubClock,
				outages: map[string]providercapacity.Outage{},
				onObserve: func(_ string, mutation tracker.ProviderOutageMutation) error {
					observedMutation = mutation
					return nil
				},
			}
			controller := backendCapacityTestController{
				scope: scope,
				read: func(context.Context, backendcapacity.Scope, time.Time) (runpkg.CapacityObservation, error) {
					return runpkg.CapacityObservation{
						Status: runpkg.CapacityStatus{
							Available: false,
							Exhausted: true,
							Detail:    "still exhausted",
						},
					}, nil
				},
			}
			orig := &Orchestrator{
				cfg:                meteredCfg,
				scheduling:         hub,
				capacityController: controller,
				capacityReader:     controller,
				now:                skewedRunnerClock,
			}
			origState := newState(meteredCfg)
			capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
				scope,
				backendcapacity.Details{Type: backendcapacity.ErrorTypeUsageLimit, Kind: "usage_limit", Reason: "metered quota", ResetAt: &resetAt},
				errors.New("metered quota exhausted"),
			))
			recorded := orig.registerBackendOutage(t.Context(), &origState, capacityErr, skewedRunnerClock(), false)

			// Advance Hub clock to the first live-status read deadline; runner clock stays 15m ahead.
			hubNow = recorded.NextProbeAt
			orig.refreshBackendCapacity(t.Context(), &origState, skewedRunnerClock())

			if observedMutation.Action != "observe_status" || observedMutation.ObservedAt != nil || observedMutation.NextProbeAt != nil {
				t.Fatalf("observe_status mutation = %+v, want nil runner-clock ObservedAt/NextProbeAt", observedMutation)
			}
			wantNext := hubNow.Add(backendCapacityProbeDelay)
			fresh := &Orchestrator{cfg: meteredCfg, scheduling: hub, capacityController: controller, now: hubClock}
			freshState := newState(meteredCfg)
			fresh.refreshBackendCapacity(t.Context(), &freshState, hubClock())
			got := freshState.BackendOutages[scope.Key()]
			if !got.LastProbeAt.Equal(hubNow) || !got.NextProbeAt.Equal(wantNext) {
				t.Fatalf("replacement outage after skewed observe_status = %+v, want LastProbeAt=%s NextProbeAt=%s", got, hubNow, wantNext)
			}
		})
	})
}

func TestBackendCapacityDispatchFollowsHubOutagePrecedence(t *testing.T) {
	t.Parallel()

	baseTime := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	wideScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: ""}
	specificScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	req := runpkg.RunRequest{Issue: connector.Issue{ID: "issue-1", State: "Todo"}}

	cases := []struct {
		name            string
		requestScope    backendcapacity.Scope
		wideNextProbe   time.Time
		specificNext    time.Time
		wantPaused      bool
		wantSelectedKey string
	}{
		{
			name:            "specific_due_beats_waiting_backend_wide",
			requestScope:    specificScope,
			wideNextProbe:   baseTime.Add(5 * time.Minute),
			specificNext:    baseTime,
			wantPaused:      false,
			wantSelectedKey: specificScope.Key(),
		},
		{
			name:            "specific_waiting_beats_due_backend_wide",
			requestScope:    specificScope,
			wideNextProbe:   baseTime,
			specificNext:    baseTime.Add(5 * time.Minute),
			wantPaused:      true,
			wantSelectedKey: "",
		},
		{
			name:            "empty_request_provider_selects_waiting_backend_wide_over_due_specific",
			requestScope:    wideScope,
			wideNextProbe:   baseTime.Add(5 * time.Minute),
			specificNext:    baseTime,
			wantPaused:      true,
			wantSelectedKey: "",
		},
		{
			name:            "empty_request_provider_selects_due_backend_wide_over_waiting_specific",
			requestScope:    wideScope,
			wideNextProbe:   baseTime,
			specificNext:    baseTime.Add(5 * time.Minute),
			wantPaused:      false,
			wantSelectedKey: wideScope.Key(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := func() time.Time { return baseTime }
			hub := &memoryHubProviderOutageScheduling{
				now: clock,
				outages: map[string]providercapacity.Outage{
					wideScope.Key(): {
						Scope:          providerScopeFromBackend(wideScope),
						Kind:           "http_503",
						Reason:         "wide outage",
						DetectedAt:     baseTime.Add(-time.Minute),
						LastObservedAt: baseTime.Add(-time.Minute),
						NextProbeAt:    tc.wideNextProbe,
						UpdatedAt:      baseTime.Add(-time.Minute),
					},
					specificScope.Key(): {
						Scope:          providerScopeFromBackend(specificScope),
						Kind:           "http_503",
						Reason:         "specific outage",
						DetectedAt:     baseTime.Add(-time.Minute),
						LastObservedAt: baseTime.Add(-time.Minute),
						NextProbeAt:    tc.specificNext,
						UpdatedAt:      baseTime.Add(-time.Minute),
					},
				},
			}
			replacement := &Orchestrator{
				cfg:                cfg,
				scheduling:         hub,
				capacityController: backendCapacityTestController{scope: tc.requestScope},
				now:                clock,
			}
			state := newState(cfg)
			replacement.refreshBackendCapacity(t.Context(), &state, baseTime)
			if len(state.BackendOutages) != 2 {
				t.Fatalf("loaded outages = %d, want 2", len(state.BackendOutages))
			}

			for i := range 64 {
				_, key, paused := replacement.backendCapacityDispatch(&state, req, baseTime)
				if paused != tc.wantPaused || key != tc.wantSelectedKey {
					t.Fatalf("iteration %d: backendCapacityDispatch = (key=%q, paused=%t), want (key=%q, paused=%t)",
						i, key, paused, tc.wantSelectedKey, tc.wantPaused)
				}
			}
		})
	}
}

func TestOrchestratorRefreshBackendCapacityReadsLiveStatusAfterKindChangeExpiry(t *testing.T) {
	t.Parallel()

	baseTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{
		BillingMode:  "metered",
		ActiveStates: []string{"Todo", "In Progress"},
	})

	tests := []struct {
		name             string
		statusAvailable  bool
		statusExhausted  bool
		wantOutageActive bool
		wantLastResult   string
	}{
		{
			name:             "exhausted_live_status_clears_expired_probe_and_records_observation",
			statusAvailable:  false,
			statusExhausted:  true,
			wantOutageActive: true,
			wantLastResult:   "status_exhausted",
		},
		{
			name:             "available_live_status_recovers_outage_at_expiry",
			statusAvailable:  true,
			statusExhausted:  false,
			wantOutageActive: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			current := baseTime
			clock := func() time.Time { return current }
			probeClaimedAt := baseTime
			probeExpiresAt := baseTime.Add(90 * time.Second)
			hub := &memoryHubProviderOutageScheduling{
				now: clock,
				outages: map[string]providercapacity.Outage{
					scope.Key(): {
						Scope:             providerScopeFromBackend(scope),
						Kind:              "usage_limit",
						Reason:            "metered quota replaced claimed 503",
						DetectedAt:        baseTime.Add(-5 * time.Minute),
						LastObservedAt:    baseTime.Add(10 * time.Second),
						ResumeAt:          baseTime.Add(30 * time.Minute),
						LastProbeAt:       probeClaimedAt,
						LastProbeResult:   "in_progress",
						ProbeAttempts:     1,
						ProbeIssueID:      "wi_exited_owner",
						ProbeRunnerID:     "runner_1",
						ProbeLeaseID:      "lease_1",
						ProbeFencingToken: 7,
						ProbeClaimedAt:    probeClaimedAt,
						ProbeExpiresAt:    probeExpiresAt,
						UpdatedAt:         baseTime.Add(10 * time.Second),
					},
				},
			}
			reads := 0
			controller := backendCapacityTestController{
				scope: scope,
				read: func(context.Context, backendcapacity.Scope, time.Time) (runpkg.CapacityObservation, error) {
					reads++
					return runpkg.CapacityObservation{
						Status: runpkg.CapacityStatus{
							Available: tc.statusAvailable,
							Exhausted: tc.statusExhausted,
							Detail:    "live status read",
						},
					}, nil
				},
			}
			replacement := &Orchestrator{
				cfg:                cfg,
				scheduling:         hub,
				capacityController: controller,
				capacityReader:     controller,
				now:                clock,
			}
			state := newState(cfg)

			// Before expiry, replacement must not perform live status read while active owner holds the probe.
			current = baseTime.Add(30 * time.Second)
			replacement.refreshBackendCapacity(t.Context(), &state, current)
			if reads != 0 {
				t.Fatalf("live status reads before expiry = %d, want 0", reads)
			}
			beforeExpiry := state.BackendOutages[scope.Key()]
			if beforeExpiry.ProbeIssueID != "wi_exited_owner" || beforeExpiry.ProbeDueReason != "waiting_for_provider_status" {
				t.Fatalf("outage before expiry = %+v, want preserved owner wi_exited_owner and waiting_for_provider_status", beforeExpiry)
			}

			// At expiry (90s, still shorter than 5m backendCapacityProbeDelay), replacement must perform the live status read.
			current = probeExpiresAt
			replacement.refreshBackendCapacity(t.Context(), &state, current)
			if reads != 1 {
				t.Fatalf("live status reads at expiry = %d, want 1", reads)
			}
			got, active := state.BackendOutages[scope.Key()]
			if active != tc.wantOutageActive {
				t.Fatalf("outage active = %t, want %t (outage=%+v)", active, tc.wantOutageActive, got)
			}
			if tc.wantOutageActive {
				if got.ProbeIssueID != "" || got.ProbeLeaseID != "" || got.ProbeAttempts != 2 || got.LastProbeResult != tc.wantLastResult {
					t.Fatalf("outage after observe_status at expiry = %+v, want cleared owner, attempts=2, result=%q", got, tc.wantLastResult)
				}
			}
		})
	}
}

func TestOrchestratorSpecificReportPreservesWideOutageForSiblingProvider(t *testing.T) {
	t.Parallel()

	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	current := baseTime
	clock := func() time.Time { return current }
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, BillingMode: "metered"})
	wideScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex"}
	openaiScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	anthropicScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "anthropic"}
	wideHubKey := wideScope.BackendID + "\x00" + wideScope.BackendKind + "\x00" + wideScope.Provider
	hub := &memoryHubProviderOutageScheduling{
		now: clock,
		outages: map[string]providercapacity.Outage{
			wideHubKey: {
				Scope:          providerScopeFromBackend(wideScope),
				Kind:           "http_503",
				Reason:         "backend-wide outage",
				DetectedAt:     baseTime,
				LastObservedAt: baseTime,
				ResumeAt:       baseTime.Add(5 * time.Minute),
				NextProbeAt:    baseTime.Add(5 * time.Minute),
				UpdatedAt:      baseTime,
			},
		},
	}

	controller := backendCapacityTestController{scope: anthropicScope}
	runnerA := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	stateA := newState(cfg)
	runnerA.syncProviderOutagesFromHub(t.Context(), &stateA)

	current = baseTime.Add(time.Minute)
	specificErr, _ := backendcapacity.As(backendcapacity.NewError(
		openaiScope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "openai specific outage"},
		errors.New("openai 503"),
	))
	confirmed := runnerA.registerBackendOutage(t.Context(), &stateA, specificErr, current, false)
	if confirmed.Scope != openaiScope {
		t.Fatalf("confirmed scope = %+v, want %+v", confirmed.Scope, openaiScope)
	}
	if _, widePreserved := stateA.BackendOutages[wideScope.Key()]; !widePreserved {
		t.Fatalf("runner A overwrote wide outage %q: outages=%+v", wideScope.Key(), stateA.BackendOutages)
	}
	if gotSpecific, hasSpecific := stateA.BackendOutages[openaiScope.Key()]; !hasSpecific || gotSpecific.Scope != openaiScope {
		t.Fatalf("runner A missing confirmed specific outage %q: outages=%+v", openaiScope.Key(), stateA.BackendOutages)
	}

	runnerB := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	stateB := newState(cfg)
	runnerB.syncProviderOutagesFromHub(t.Context(), &stateB)

	siblingReq := runpkg.RunRequest{Issue: connector.Issue{ID: "wi_sibling", State: "Todo"}}
	scopeA, reasonA, pausedA := runnerA.backendCapacityDispatch(&stateA, siblingReq, current)
	scopeB, reasonB, pausedB := runnerB.backendCapacityDispatch(&stateB, siblingReq, current)
	if !pausedA || !pausedB {
		t.Fatalf("sibling provider dispatch mismatch: runnerA=(paused=%t,reason=%q,scope=%+v) runnerB=(paused=%t,reason=%q,scope=%+v), want both paused",
			pausedA, reasonA, scopeA, pausedB, reasonB, scopeB)
	}
	if scopeA != anthropicScope || scopeB != anthropicScope || reasonA != reasonB {
		t.Fatalf("sibling provider dispatch decision runnerA=(scope=%+v,reason=%q) runnerB=(scope=%+v,reason=%q), want scope %+v with identical reason",
			scopeA, reasonA, scopeB, reasonB, anthropicScope)
	}
	_, matchedA, okA := matchingBackendOutage(stateA.BackendOutages, anthropicScope)
	_, matchedB, okB := matchingBackendOutage(stateB.BackendOutages, anthropicScope)
	if !okA || !okB || matchedA.Scope != wideScope || matchedB.Scope != wideScope {
		t.Fatalf("sibling provider matched outage runnerA=(%t,%+v) runnerB=(%t,%+v), want wide scope %+v",
			okA, matchedA.Scope, okB, matchedB.Scope, wideScope)
	}
}

func TestDispatchIssueAdoptsAndRecoversProviderOnlyOutageProbe(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		preClaimed   bool
		leaseID      string
		fencingToken int64
	}{
		{
			name:         "hub_granted_lease_probe_for_provider_only_outage",
			preClaimed:   true,
			leaseID:      "lease-provider-only-1",
			fencingToken: 11,
		},
		{
			name:         "worker_claims_due_provider_only_outage_probe",
			preClaimed:   false,
			leaseID:      "lease-provider-only-2",
			fencingToken: 12,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			current := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time { return current }
			workerScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
			providerOnlyScope := providercapacity.OutageScope{Provider: "openai"}
			providerOnlyBackendScope := backendcapacity.Scope{Provider: "openai"}
			providerOnlyKey := providerOnlyScope.BackendID + "\x00" + providerOnlyScope.BackendKind + "\x00" + providerOnlyScope.Provider

			issue := connector.Issue{ID: "issue-provider-only", Identifier: "ISSUE-PO", State: "Todo"}
			outage := providercapacity.Outage{
				Scope:          providerOnlyScope,
				Kind:           "http_503",
				Reason:         "openai upstream 503",
				DetectedAt:     current.Add(-5 * time.Minute),
				LastObservedAt: current.Add(-5 * time.Minute),
				ResumeAt:       current,
				NextProbeAt:    current,
				UpdatedAt:      current.Add(-5 * time.Minute),
			}
			if tc.preClaimed {
				outage.NextProbeAt = time.Time{}
				outage.ProbeIssueID = issue.ID
				outage.ProbeRunnerID = "runner-1"
				outage.ProbeLeaseID = tc.leaseID
				outage.ProbeFencingToken = tc.fencingToken
				outage.ProbeClaimedAt = current
				outage.ProbeExpiresAt = current.Add(providercapacity.DefaultOutageProbeTTL)
				outage.ProbeAttempts = 1
				outage.LastProbeAt = current
				outage.LastProbeResult = "in_progress"
				outage.UpdatedAt = current
			}

			var recoveredMutation *tracker.ProviderOutageMutation
			hub := &memoryHubProviderOutageScheduling{
				now: clock,
				outages: map[string]providercapacity.Outage{
					providerOnlyKey: outage,
				},
				claimsByID: map[string]Claimed{
					issue.ID: {
						Issue:        issue,
						ClaimedAt:    current,
						LeaseID:      tc.leaseID,
						FencingToken: tc.fencingToken,
					},
				},
				onRecover: func(_ string, mutation tracker.ProviderOutageMutation) error {
					copied := mutation
					recoveredMutation = &copied
					return nil
				},
			}

			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})
			workerRunner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
			defer close(workerRunner.release)

			orch, err := New(cfg, Dependencies{
				Connector:  &hubSchedulingConnector{},
				Scheduling: hub,
				Runner:     workerRunner,
				Now:        clock,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			orch.capacityController = backendCapacityTestController{scope: workerScope}
			state := newState(cfg)
			orch.refreshBackendCapacity(t.Context(), &state, current)

			outcome := orch.dispatchIssueWithGlobalGrant(t.Context(), &state, issue, 1, current, "", false, false, nil, nil)
			if outcome.reason != "" {
				t.Fatalf("dispatchIssueWithGlobalGrant() reason = %q, want dispatched", outcome.reason)
			}
			<-workerRunner.started

			running, ok := state.Running[issue.ID]
			if !ok {
				t.Fatalf("state.Running missing %s", issue.ID)
			}
			if !running.CapacityProbe {
				t.Fatalf("running.CapacityProbe = false, want true")
			}
			if running.CapacityProbeScope != providerOnlyBackendScope {
				t.Fatalf("running.CapacityProbeScope = %+v, want %+v", running.CapacityProbeScope, providerOnlyBackendScope)
			}
			if running.CapacityProbeLeaseID != tc.leaseID || running.CapacityProbeFencingToken != tc.fencingToken || running.CapacityProbeAttempt != 1 {
				t.Fatalf("running probe lease/fence/attempt = (%q, %d, %d), want (%q, %d, 1)",
					running.CapacityProbeLeaseID, running.CapacityProbeFencingToken, running.CapacityProbeAttempt,
					tc.leaseID, tc.fencingToken)
			}

			current = current.Add(15 * time.Second)
			orch.recoverBackendCapacity(t.Context(), &state, running, current)
			if recoveredMutation == nil {
				t.Fatal("recoverBackendCapacity did not send Hub recover mutation")
			}
			if recoveredMutation.Scope != providerOnlyScope || !recoveredMutation.CapacityProbe ||
				string(recoveredMutation.LeaseID) != tc.leaseID || recoveredMutation.FencingToken != tc.fencingToken || recoveredMutation.ProbeAttempt != 1 {
				t.Fatalf("recover mutation = %+v, want provider-only scope %+v with lease=%q fence=%d attempt=1",
					*recoveredMutation, providerOnlyScope, tc.leaseID, tc.fencingToken)
			}

			replacement := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: backendCapacityTestController{scope: workerScope}, now: clock}
			replacementState := newState(cfg)
			replacement.refreshBackendCapacity(t.Context(), &replacementState, current)
			if len(replacementState.BackendOutages) != 0 {
				t.Fatalf("replacement still sees outage after successful canary: %+v", replacementState.BackendOutages)
			}
		})
	}
}

func TestReplacementValidatorHonorsHubServerTimeAcrossClockSkew(t *testing.T) {
	t.Parallel()

	dueAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	expiresAt := dueAt.Add(10 * time.Minute)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	issue := connector.Issue{ID: "issue-clock-skew", Identifier: "ISSUE-SKEW", State: "In Progress"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})

	t.Run("due_boundary_with_independent_clocks", func(t *testing.T) {
		t.Parallel()

		hubNow := dueAt.Add(-time.Second)
		runnerNow := dueAt.Add(time.Minute)
		hub := &memoryHubProviderOutageScheduling{
			now: func() time.Time { return hubNow },
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:          hubScope,
					Kind:           "http_503",
					Reason:         "upstream 503",
					DetectedAt:     dueAt.Add(-5 * time.Minute),
					LastObservedAt: dueAt.Add(-5 * time.Minute),
					ResumeAt:       dueAt,
					NextProbeAt:    dueAt,
					UpdatedAt:      dueAt.Add(-5 * time.Minute),
				},
			},
		}

		validator := &Orchestrator{
			cfg:               cfg,
			scheduling:        hub,
			validatorCapacity: backendCapacityTestController{scope: scope},
			now:               func() time.Time { return runnerNow },
		}
		state := newState(cfg)

		// Runner clock is ahead (12:01), but Hub ServerTime is 11:59:59 -> must stay deferred.
		validator.refreshBackendCapacity(t.Context(), &state, runnerNow)
		if _, probeKey, paused := validator.validatorCapacityDispatch(&state, issue, runnerNow); !paused || probeKey != "" {
			t.Fatalf("validatorCapacityDispatch(hub=11:59:59, runner=12:01) = (probeKey=%q, paused=%t), want paused", probeKey, paused)
		}

		// Hub ServerTime reaches 12:00:00 while runner clock is behind at 11:59:00 -> must be eligible and claimable.
		hubNow = dueAt
		runnerNow = dueAt.Add(-time.Minute)
		validator.refreshBackendCapacity(t.Context(), &state, runnerNow)
		_, probeKey, paused := validator.validatorCapacityDispatch(&state, issue, runnerNow)
		if paused || probeKey == "" {
			t.Fatalf("validatorCapacityDispatch(hub=12:00:00, runner=11:59:00) = (probeKey=%q, paused=%t), want eligible probe", probeKey, paused)
		}
		claimed, ok := validator.markBackendCapacityProbeWithLease(t.Context(), &state, probeKey, "validator:"+issue.ID, "", 0, runnerNow)
		if !ok || claimed.ProbeAttempts != 1 {
			t.Fatalf("markBackendCapacityProbeWithLease() = (%+v, %t), want claimed attempt 1", claimed, ok)
		}
	})

	t.Run("expiry_boundary_with_independent_clocks", func(t *testing.T) {
		t.Parallel()

		hubNow := expiresAt.Add(-time.Second)
		runnerNow := expiresAt.Add(5 * time.Minute)
		hub := &memoryHubProviderOutageScheduling{
			now: func() time.Time { return hubNow },
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:           hubScope,
					Kind:            "http_503",
					Reason:          "upstream 503",
					DetectedAt:      dueAt.Add(-5 * time.Minute),
					LastObservedAt:  dueAt.Add(-5 * time.Minute),
					ResumeAt:        dueAt,
					ProbeAttempts:   1,
					ProbeIssueID:    "validator:other",
					ProbeRunnerID:   "runner-1",
					ProbeClaimedAt:  dueAt,
					ProbeExpiresAt:  expiresAt,
					LastProbeAt:     dueAt,
					LastProbeResult: "in_progress",
					UpdatedAt:       dueAt,
				},
			},
		}

		validator := &Orchestrator{
			cfg:               cfg,
			scheduling:        hub,
			validatorCapacity: backendCapacityTestController{scope: scope},
			now:               func() time.Time { return runnerNow },
		}
		state := newState(cfg)

		// Runner clock is ahead (12:15), but Hub ServerTime is 12:09:59 -> probe still active, must stay deferred.
		validator.refreshBackendCapacity(t.Context(), &state, runnerNow)
		if _, probeKey, paused := validator.validatorCapacityDispatch(&state, issue, runnerNow); !paused || probeKey != "" {
			t.Fatalf("validatorCapacityDispatch(hub=12:09:59, runner=12:15) = (probeKey=%q, paused=%t), want paused", probeKey, paused)
		}

		// Hub ServerTime reaches 12:10:00 while runner clock is behind at 12:05:00 -> probe expired, must be eligible.
		hubNow = expiresAt
		runnerNow = expiresAt.Add(-5 * time.Minute)
		validator.refreshBackendCapacity(t.Context(), &state, runnerNow)
		_, probeKey, paused := validator.validatorCapacityDispatch(&state, issue, runnerNow)
		if paused || probeKey == "" {
			t.Fatalf("validatorCapacityDispatch(hub=12:10:00, runner=12:05:00) = (probeKey=%q, paused=%t), want eligible expired probe", probeKey, paused)
		}
		claimed, ok := validator.markBackendCapacityProbeWithLease(t.Context(), &state, probeKey, "validator:"+issue.ID, "", 0, runnerNow)
		if !ok || claimed.ProbeAttempts != 2 {
			t.Fatalf("markBackendCapacityProbeWithLease() = (%+v, %t), want reclaimed attempt 2", claimed, ok)
		}
	})
}

func TestUnavailableHubConnectionPreservesRetryHoldsAndDefersValidator(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	issue := connector.Issue{ID: "issue-unavailable-hub", Identifier: "ISSUE-UH", State: "In Progress"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})

	listErr := errors.New("list provider outages: project has no native Hub connection")
	hub := &memoryHubProviderOutageScheduling{
		now:     clock,
		outages: map[string]providercapacity.Outage{},
		onList: func() error {
			return listErr
		},
	}

	orch := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: backendCapacityTestController{scope: scope},
		validatorCapacity:  backendCapacityTestController{scope: scope},
		now:                clock,
	}
	state := newState(cfg)
	futureDue := now.Add(5 * time.Minute)
	state.BackendOutages[scope.Key()] = BackendOutage{
		Scope:          scope,
		Kind:           "http_503",
		Reason:         "upstream 503",
		DetectedAt:     now.Add(-time.Minute),
		LastObservedAt: now.Add(-time.Minute),
		ResumeAt:       futureDue,
		NextProbeAt:    futureDue,
	}
	state.Retry[issue.ID] = Retry{
		Issue:         issue,
		Attempt:       1,
		DueAt:         futureDue,
		CapacityScope: scope,
	}

	orch.refreshBackendCapacity(t.Context(), &state, now)

	if state.providerOutagesSynced {
		t.Fatal("providerOutagesSynced = true after unavailable Hub read, want false")
	}
	if _, ok := state.BackendOutages[scope.Key()]; !ok {
		t.Fatal("cached outage was removed on unavailable Hub read")
	}
	if retry := state.Retry[issue.ID]; !retry.DueAt.Equal(futureDue) {
		t.Fatalf("retry hold DueAt = %s, want preserved %s", retry.DueAt, futureDue)
	}
	if _, probeKey, paused := orch.validatorCapacityDispatch(&state, issue, now); !paused || probeKey != "" {
		t.Fatalf("validatorCapacityDispatch() = (probeKey=%q, paused=%t), want paused while Hub read fails", probeKey, paused)
	}

	// Once the Hub connection recovers and reports no active outage, cached outage clears and retry hold releases.
	listErr = nil
	delete(hub.outages, hubKey)
	now = now.Add(time.Minute)
	orch.refreshBackendCapacity(t.Context(), &state, now)
	if !state.providerOutagesSynced {
		t.Fatal("providerOutagesSynced = false after successful Hub read, want true")
	}
	if len(state.BackendOutages) != 0 {
		t.Fatalf("cached outages = %+v, want cleared after successful Hub read", state.BackendOutages)
	}
	if retry := state.Retry[issue.ID]; !retry.DueAt.Equal(now) {
		t.Fatalf("retry hold DueAt = %s, want released at %s", retry.DueAt, now)
	}
	if _, probeKey, paused := orch.validatorCapacityDispatch(&state, issue, now); paused || probeKey != "" {
		t.Fatalf("validatorCapacityDispatch() after recovery = (probeKey=%q, paused=%t), want unpaused", probeKey, paused)
	}
}

func TestDispatchIssueEmptySnapshotAdoptsGrantedProbeAndClearsHubOutage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		carryProbeOnLease  bool
		listFailsDuringRun bool
	}{
		{
			name:               "granted lease carries probe identity while Hub list fails",
			carryProbeOnLease:  true,
			listFailsDuringRun: true,
		},
		{
			name:               "empty snapshot resolves probe by lease and fence from Hub",
			carryProbeOnLease:  false,
			listFailsDuringRun: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time { return now }
			scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
			providerScope := providerScopeFromBackend(scope)
			hubKey := providerScope.BackendID + "\x00" + providerScope.BackendKind + "\x00" + providerScope.Provider
			issue := connector.Issue{ID: "issue-empty-snap", Identifier: "ISSUE-EMPTY", State: "Todo"}
			claimedOutage := providercapacity.Outage{
				Scope:             providerScope,
				Kind:              "http_503",
				Reason:            "upstream 503",
				DetectedAt:        now.Add(-10 * time.Minute),
				LastObservedAt:    now.Add(-10 * time.Minute),
				ResumeAt:          now.Add(-5 * time.Minute),
				ProbeAttempts:     1,
				ProbeIssueID:      issue.ID,
				ProbeRunnerID:     "runner-1",
				ProbeLeaseID:      "lease-empty-snap",
				ProbeFencingToken: 9,
				ProbeClaimedAt:    now,
				ProbeExpiresAt:    now.Add(10 * time.Minute),
				UpdatedAt:         now,
			}.EvaluateProbe(now)

			claim := Claimed{
				Issue:        issue,
				ClaimedAt:    now,
				LeaseID:      "lease-empty-snap",
				FencingToken: 9,
				ServerTime:   now,
			}
			if tc.carryProbeOnLease {
				probeCopy := claimedOutage
				claim.CapacityProbe = &probeCopy
			}

			var recoverMutation tracker.ProviderOutageMutation
			recoverCalled := false
			hub := &memoryHubProviderOutageScheduling{
				now: clock,
				outages: map[string]providercapacity.Outage{
					hubKey: claimedOutage,
				},
				claimsByID: map[string]Claimed{
					issue.ID: claim,
				},
				onList: func() error {
					if tc.listFailsDuringRun {
						return errors.New("hub outage read unavailable")
					}
					return nil
				},
				onRecover: func(_ string, mutation tracker.ProviderOutageMutation) error {
					recoverCalled = true
					recoverMutation = mutation
					return nil
				},
			}

			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})
			runner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
			orch, err := New(cfg, Dependencies{
				Connector:  &hubSchedulingConnector{},
				Scheduling: hub,
				Runner:     runner,
				Now:        clock,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			orch.capacityController = backendCapacityTestController{scope: scope}
			state := newState(cfg)
			// Simulate empty runner snapshot after a failed refresh.
			state.providerOutagesSynced = false

			outcome := orch.dispatchIssueWithGlobalGrant(t.Context(), &state, issue, 1, now, "", false, false, nil, nil)
			if !outcome.dispatched {
				t.Fatalf("dispatchIssueWithGlobalGrant() = %+v, want dispatched", outcome)
			}
			<-runner.started
			close(runner.release)

			running, ok := state.Running[issue.ID]
			if !ok {
				t.Fatal("issue not present in state.Running")
			}
			if !running.CapacityProbe || running.CapacityProbeScope != scope || running.CapacityProbeLeaseID != "lease-empty-snap" || running.CapacityProbeFencingToken != 9 || running.CapacityProbeAttempt != 1 {
				t.Fatalf("Running probe fields = (probe=%t scope=%+v lease=%q fence=%d attempt=%d), want adopted probe",
					running.CapacityProbe, running.CapacityProbeScope, running.CapacityProbeLeaseID, running.CapacityProbeFencingToken, running.CapacityProbeAttempt)
			}

			// Successful canary completion clears the claimed Hub outage row.
			orch.recoverBackendCapacity(t.Context(), &state, running, now.Add(time.Minute))
			if !recoverCalled {
				t.Fatal("recover mutation was not sent to Hub on canary success")
			}
			if !recoverMutation.CapacityProbe || recoverMutation.LeaseID != "lease-empty-snap" || recoverMutation.FencingToken != 9 || recoverMutation.ProbeAttempt != 1 {
				t.Fatalf("recover mutation = %+v, want fenced canary recovery for lease-empty-snap token 9 attempt 1", recoverMutation)
			}
			if len(hub.outages) != 0 {
				t.Fatalf("hub outages after canary success = %+v, want cleared", hub.outages)
			}
		})
	}
}

func TestWorkAttemptRetryRecoveryAllowsExpiredProbeWithRetainedIssueIDAndSkewedClock(t *testing.T) {
	t.Parallel()

	hubNow := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	runnerNow := hubNow.Add(-15 * time.Minute)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	providerOnlyScope := backendcapacity.Scope{Provider: "openai"}
	issue := connector.Issue{ID: "issue-retry-probe", Identifier: "ISSUE-RETRY", State: "Todo"}
	intent := workAttemptRetryIntent{
		Request: WorkAttemptRecoveryRequest{
			AttemptID: 42,
			Action:    WorkAttemptRecoveryRetryFresh,
		},
		RecordedAt: runnerNow,
	}
	receipt := WorkAttemptRecoveryResponse{Attempt: telemetry.WorkAttempt{AttemptID: 42, IssueID: issue.ID, WorkerType: runpkg.RunModeImplement}}

	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	hub := &memoryHubProviderOutageScheduling{now: func() time.Time { return hubNow }}
	orch := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: backendCapacityTestController{scope: scope},
		now:                func() time.Time { return runnerNow },
	}

	// Expired claim retains ProbeIssueID in PostgreSQL so replacements can explain probe_claim_expired,
	// and runner clock is 15m behind Hub time. Replacement must queue recovery rather than returning blocked.
	state := newState(cfg)
	state.BackendOutages[providerOnlyScope.Key()] = BackendOutage{
		Scope:             providerOnlyScope,
		Kind:              "http_503",
		Reason:            "upstream 503",
		DetectedAt:        hubNow.Add(-20 * time.Minute),
		LastObservedAt:    hubNow.Add(-20 * time.Minute),
		ResumeAt:          hubNow.Add(-10 * time.Minute),
		ProbeAttempts:     1,
		ProbeIssueID:      "issue-previous-probe",
		ProbeLeaseID:      "lease-expired",
		ProbeFencingToken: 4,
		ProbeClaimedAt:    hubNow.Add(-10 * time.Minute),
		ProbeExpiresAt:    hubNow,
		HubEvaluatedAt:    hubNow,
		LocalSyncedAt:     runnerNow,
	}
	response, err := orch.applyWorkAttemptRetryIntent(t.Context(), &state, issue, intent, receipt, runnerNow)
	if err != nil {
		t.Fatalf("applyWorkAttemptRetryIntent() at expiry error = %v", err)
	}
	if response.Status != "queued" || len(response.Blockers) != 0 {
		t.Fatalf("applyWorkAttemptRetryIntent() at expiry with skewed clock = (status=%q blockers=%v), want queued with no blockers", response.Status, response.Blockers)
	}
	if retry, queued := state.Retry[issue.ID]; !queued || retry.RecoveryAttemptID != intent.Request.AttemptID {
		t.Fatalf("state.Retry[%q] = %+v, want queued recovery attempt %d", issue.ID, retry, intent.Request.AttemptID)
	}

	// Before expiry in Hub time (even with provider-only outage scope), recovery IS blocked.
	activeState := newState(cfg)
	activeState.BackendOutages[providerOnlyScope.Key()] = BackendOutage{
		Scope:             providerOnlyScope,
		Kind:              "http_503",
		Reason:            "upstream 503",
		DetectedAt:        hubNow.Add(-20 * time.Minute),
		LastObservedAt:    hubNow.Add(-20 * time.Minute),
		ResumeAt:          hubNow.Add(-10 * time.Minute),
		ProbeAttempts:     1,
		ProbeIssueID:      "issue-previous-probe",
		ProbeLeaseID:      "lease-active",
		ProbeFencingToken: 4,
		ProbeClaimedAt:    hubNow.Add(-5 * time.Minute),
		ProbeExpiresAt:    hubNow.Add(5 * time.Minute),
		HubEvaluatedAt:    hubNow,
		LocalSyncedAt:     runnerNow,
	}
	blockedResp, err := orch.applyWorkAttemptRetryIntent(t.Context(), &activeState, issue, intent, receipt, runnerNow)
	if err != nil {
		t.Fatalf("applyWorkAttemptRetryIntent() while active error = %v", err)
	}
	if blockedResp.Status != "blocked" || len(blockedResp.Blockers) != 1 {
		t.Fatalf("applyWorkAttemptRetryIntent() while claim active = (status=%q blockers=%v), want blocked with 1 blocker", blockedResp.Status, blockedResp.Blockers)
	}
}

type capacityRunnerWorkspace struct {
	workspace.Backend
}

type capacityRunnerStubAgent struct {
	account     string
	observation runpkg.CapacityObservation
	err         error
	reads       atomic.Int32
}

func (*capacityRunnerStubAgent) RunTurn(context.Context, runpkg.AgentTurnRequest, runpkg.AgentUpdateHandler) (runpkg.AgentTurnResult, error) {
	return runpkg.AgentTurnResult{}, nil
}

func (a *capacityRunnerStubAgent) CapacityAccount() string {
	return a.account
}

func (a *capacityRunnerStubAgent) ReadCapacity(context.Context) (runpkg.CapacityObservation, error) {
	a.reads.Add(1)
	return a.observation, a.err
}

func TestDefaultCodexReplacementDispatchStartsWithWaitingSiblingProviderOutage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	wfCfg := workflowconfig.Default()
	wfCfg.Agents.Backends = []workflowconfig.AgentBackend{
		{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
	}
	wfCfg.Agents.Routes = []workflowconfig.AgentRoute{
		{Backend: "codex", Default: true},
	}
	stubAgent := &capacityRunnerStubAgent{account: "openai-acct"}
	realRunner, err := runpkg.NewRunner(runpkg.Dependencies{
		Workflow:      workflowconfig.Workflow{Config: wfCfg},
		Workspace:     capacityRunnerWorkspace{},
		ProviderUsage: &runpkg.ProviderUsage{},
		AgentBackendFactory: runpkg.AgentBackendFactoryFunc(func(workflowconfig.AgentBackend) (runpkg.AgentBackend, error) {
			return stubAgent, nil
		}),
	})
	if err != nil {
		t.Fatalf("runpkg.NewRunner() error = %v", err)
	}

	azureScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "azure"}
	resetAt := now.Add(10 * time.Minute)
	hub := &memoryHubProviderOutageScheduling{now: clock}
	_, err = hub.MutateProviderOutage(t.Context(), "proj-default-codex", tracker.ProviderOutageMutation{
		Action:  "report",
		Scope:   providerScopeFromBackend(azureScope),
		Kind:    "http_503",
		Reason:  "azure codex outage",
		ResetAt: &resetAt,
	})
	if err != nil {
		t.Fatalf("seed waiting azure outage error = %v", err)
	}

	issue := connector.Issue{ID: "issue-default-codex", Identifier: "ISSUE-DEFAULT-CODEX", State: "Todo"}
	worker := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
	defer close(worker.release)
	cfg := normalizeConfig(Config{
		ActiveStates:        []string{"Todo", "In Progress"},
		MaxConcurrentAgents: 2,
	})
	cfg.Project.ID = "proj-default-codex"
	orch, err := New(cfg, Dependencies{
		Connector:  &hubSchedulingConnector{},
		Runner:     worker,
		Scheduling: hub,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	orch.capacityController = realRunner

	state := newState(cfg)
	orch.syncProviderOutagesFromHub(t.Context(), &state)

	outcome := orch.dispatchIssueWithGlobalGrant(t.Context(), &state, issue, 1, now, "", false, false, nil, nil)
	if !outcome.dispatched {
		t.Fatalf("dispatchIssueWithGlobalGrant() = %+v, want dispatched healthy default-Codex worker", outcome)
	}
	select {
	case <-worker.started:
	case <-t.Context().Done():
		t.Fatal("default-Codex worker did not start")
	}

	running, ok := state.Running[issue.ID]
	if !ok {
		t.Fatal("issue not present in state.Running")
	}
	defer func() {
		running.cancel()
		<-running.done
	}()
	wantScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	if running.CapacityScope != wantScope {
		t.Fatalf("running.CapacityScope = %+v, want %+v", running.CapacityScope, wantScope)
	}
	if running.CapacityProbe {
		t.Fatal("healthy default-Codex worker was unexpectedly marked as a capacity probe for sibling azure outage")
	}
	list, err := hub.ListProviderOutages(t.Context(), "proj-default-codex")
	if err != nil {
		t.Fatalf("ListProviderOutages() error = %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].Scope.Provider != "azure" || list.Items[0].ProbeIssueID != "" {
		t.Fatalf("hub outages = %+v, want waiting unclaimed azure outage preserved", list.Items)
	}
}

func TestRefreshBackendCapacityFromUnrelatedRunnerPreservesHubOutage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 3, 15, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	azureScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "azure"}
	openaiScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	initialResumeAt := now.Add(10 * time.Minute)
	initialNextProbeAt := now.Add(-time.Minute)

	tests := []struct {
		name              string
		outageScope       backendcapacity.Scope
		backends          []workflowconfig.AgentBackend
		routes            []workflowconfig.AgentRoute
		wantReads         int32
		wantRecoverCalls  int32
		wantOutagePresent bool
	}{
		{
			name:        "default codex runner with available openai capacity preserves sibling azure outage",
			outageScope: azureScope,
			backends: []workflowconfig.AgentBackend{
				{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
			},
			routes: []workflowconfig.AgentRoute{
				{Backend: "codex", Default: true},
			},
			wantReads:         0,
			wantRecoverCalls:  0,
			wantOutagePresent: true,
		},
		{
			name:        "claude-only runner without codex backend preserves codex outage",
			outageScope: azureScope,
			backends: []workflowconfig.AgentBackend{
				{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
			},
			routes: []workflowconfig.AgentRoute{
				{Backend: "claude", Default: true},
			},
			wantReads:         0,
			wantRecoverCalls:  0,
			wantOutagePresent: true,
		},
		{
			name:        "matching default codex runner reads and recovers matching openai outage",
			outageScope: openaiScope,
			backends: []workflowconfig.AgentBackend{
				{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
			},
			routes: []workflowconfig.AgentRoute{
				{Backend: "codex", Default: true},
			},
			wantReads:         1,
			wantRecoverCalls:  1,
			wantOutagePresent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			wfCfg := workflowconfig.Default()
			wfCfg.Agents.Backends = tt.backends
			wfCfg.Agents.Routes = tt.routes
			stubAgent := &capacityRunnerStubAgent{
				account: "local-acct",
				observation: runpkg.CapacityObservation{
					Status: runpkg.CapacityStatus{Available: true, Detail: "local provider available"},
				},
			}
			realRunner, err := runpkg.NewRunner(runpkg.Dependencies{
				Workflow:      workflowconfig.Workflow{Config: wfCfg},
				Workspace:     capacityRunnerWorkspace{},
				ProviderUsage: &runpkg.ProviderUsage{},
				AgentBackendFactory: runpkg.AgentBackendFactoryFunc(func(workflowconfig.AgentBackend) (runpkg.AgentBackend, error) {
					return stubAgent, nil
				}),
			})
			if err != nil {
				t.Fatalf("runpkg.NewRunner() error = %v", err)
			}

			var observeCalls, recoverCalls atomic.Int32
			hub := &memoryHubProviderOutageScheduling{
				now: clock,
				outages: map[string]providercapacity.Outage{
					tt.outageScope.Key(): {
						Scope:           providerScopeFromBackend(tt.outageScope),
						Kind:            "rate_limit",
						Reason:          "provider rate limited",
						DetectedAt:      now.Add(-20 * time.Minute),
						LastObservedAt:  now.Add(-10 * time.Minute),
						ResumeAt:        initialResumeAt,
						NextProbeAt:     initialNextProbeAt,
						ProbeAttempts:   2,
						LastProbeResult: "probe_failed",
						LastProbeDetail: "provider still rate limited",
					},
				},
				onObserve: func(string, tracker.ProviderOutageMutation) error {
					observeCalls.Add(1)
					return nil
				},
				onRecover: func(string, tracker.ProviderOutageMutation) error {
					recoverCalls.Add(1)
					return nil
				},
			}

			cfg := normalizeConfig(Config{
				ActiveStates: []string{"Todo", "In Progress"},
				BillingMode:  workflowconfig.BillingModeMetered,
			})
			cfg.Project.ID = "proj-unrelated-refresh"
			orch := &Orchestrator{
				cfg:            cfg,
				scheduling:     hub,
				capacityReader: realRunner,
				now:            clock,
			}
			state := newState(cfg)
			orch.syncProviderOutagesFromHub(t.Context(), &state)

			orch.refreshBackendCapacity(t.Context(), &state, now)

			if stubAgent.reads.Load() != tt.wantReads {
				t.Fatalf("ReadCapacity calls = %d, want %d", stubAgent.reads.Load(), tt.wantReads)
			}
			if observeCalls.Load() != 0 || recoverCalls.Load() != tt.wantRecoverCalls {
				t.Fatalf("Hub mutations = (observe=%d recover=%d), want (0, %d)", observeCalls.Load(), recoverCalls.Load(), tt.wantRecoverCalls)
			}
			stored, ok := hub.outages[tt.outageScope.Key()]
			if ok != tt.wantOutagePresent {
				t.Fatalf("hub outage present = %t, want %t (stored=%+v)", ok, tt.wantOutagePresent, stored)
			}
			if tt.wantOutagePresent {
				if !stored.NextProbeAt.Equal(initialNextProbeAt) || stored.ProbeAttempts != 2 || stored.LastProbeResult != "probe_failed" {
					t.Fatalf("stored Hub outage mutated = %+v, want NextProbeAt=%v ProbeAttempts=2 LastProbeResult=probe_failed", stored, initialNextProbeAt)
				}
			}
		})
	}
}

func TestDelayedReportAndDeferAnchorHubClockToRequestTime(t *testing.T) {
	t.Parallel()

	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	controller := backendCapacityTestController{scope: scope}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})

	t.Run("delayed_report", func(t *testing.T) {
		t.Parallel()

		failureAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		current := failureAt.Add(3 * time.Minute)
		deadline := current.Add(2 * time.Minute)
		clock := func() time.Time { return current }
		hub := &memoryHubProviderOutageScheduling{
			now: clock,
			reportNextProbeAt: func(time.Time) time.Time {
				return deadline
			},
		}
		reporter := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
		replacement := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
		reporterState := newState(cfg)
		replacementState := newState(cfg)

		capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
			scope,
			backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
			errors.New("unexpected status 503"),
		))
		reported := reporter.registerBackendOutage(t.Context(), &reporterState, capacityErr, failureAt, false)
		replacement.refreshBackendCapacity(t.Context(), &replacementState, current)
		recovered, ok := replacementState.BackendOutages[scope.Key()]
		if !ok {
			t.Fatal("replacement runner did not observe reported outage")
		}

		// Before the 12:05 deadline (at 12:03), both runners must agree the probe is waiting.
		repEligible, repDue, repReason, _ := reported.ProbeDecision(current)
		replEligible, replDue, replReason, _ := recovered.ProbeDecision(current)
		if repEligible || repReason != "waiting_for_next_probe" || !repDue.Equal(deadline) {
			t.Fatalf("reporting runner before deadline = (eligible=%t, due=%s, reason=%q), want (false, %s, waiting_for_next_probe)", repEligible, repDue, repReason, deadline)
		}
		if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
			t.Fatalf("runner decisions before deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
		}

		// At the 12:05 deadline, both runners must agree the probe is due.
		current = deadline
		repEligible, repDue, repReason, _ = reported.ProbeDecision(current)
		replEligible, replDue, replReason, _ = recovered.ProbeDecision(current)
		if !repEligible || repReason != "next_probe_due" || !repDue.Equal(deadline) {
			t.Fatalf("reporting runner at deadline = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", repEligible, repDue, repReason, deadline)
		}
		if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
			t.Fatalf("runner decisions at deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
		}
	})

	t.Run("delayed_defer_probe", func(t *testing.T) {
		t.Parallel()

		claimAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		delay := providercapacity.OutageProbeDelayForAttempt(1)
		failedAt := claimAt
		current := claimAt.Add(delay + time.Minute)
		clock := func() time.Time { return current }
		hubScope := providerScopeFromBackend(scope)
		hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
		hub := &memoryHubProviderOutageScheduling{
			now: clock,
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:             hubScope,
					Kind:              "http_503",
					Reason:            "upstream 503",
					DetectedAt:        claimAt.Add(-time.Minute),
					LastObservedAt:    claimAt.Add(-time.Minute),
					ResumeAt:          claimAt,
					ProbeAttempts:     1,
					ProbeClaimID:      "probe_1",
					ProbeIssueID:      "issue-probe-1",
					ProbeRunnerID:     "runner-1",
					ProbeLeaseID:      "lease-1",
					ProbeFencingToken: 7,
					ProbeClaimedAt:    claimAt,
					ProbeExpiresAt:    claimAt.Add(delay + 5*time.Minute),
					LastProbeAt:       claimAt,
					LastProbeResult:   "in_progress",
					UpdatedAt:         claimAt,
				},
			},
		}
		reporter := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
		replacement := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
		reporterState := newState(cfg)
		replacementState := newState(cfg)
		reporter.refreshBackendCapacity(t.Context(), &reporterState, current)

		running := Running{
			Issue:                     connector.Issue{ID: "issue-probe-1", Identifier: "ISSUE-1", State: "In Progress"},
			CapacityScope:             scope,
			CapacityProbe:             true,
			CapacityProbeScope:        scope,
			CapacityProbeClaimID:      "probe_1",
			CapacityProbeLeaseID:      "lease-1",
			CapacityProbeFencingToken: 7,
			CapacityProbeAttempt:      1,
		}
		reporter.deferBackendCapacityProbe(t.Context(), &reporterState, running, failedAt, errors.New("probe failed"))
		replacement.refreshBackendCapacity(t.Context(), &replacementState, current)

		deferred := reporterState.BackendOutages[scope.Key()]
		recovered := replacementState.BackendOutages[scope.Key()]
		deadline := current.Add(providercapacity.OutageProbeDelayForAttempt(1))

		// Before the deferred deadline (at 12:03), both runners must agree the probe is waiting.
		repEligible, repDue, repReason, _ := deferred.ProbeDecision(current)
		replEligible, replDue, replReason, _ := recovered.ProbeDecision(current)
		if repEligible || repReason != "waiting_for_next_probe" || !repDue.Equal(deadline) {
			t.Fatalf("deferring runner before deadline = (eligible=%t, due=%s, reason=%q), want (false, %s, waiting_for_next_probe)", repEligible, repDue, repReason, deadline)
		}
		if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
			t.Fatalf("runner decisions before deferred deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
		}

		// At the deferred deadline (12:05), both runners must agree the probe is due.
		current = deadline
		repEligible, repDue, repReason, _ = deferred.ProbeDecision(current)
		replEligible, replDue, replReason, _ = recovered.ProbeDecision(current)
		if !repEligible || repReason != "next_probe_due" || !repDue.Equal(deadline) {
			t.Fatalf("deferring runner at deadline = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", repEligible, repDue, repReason, deadline)
		}
		if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
			t.Fatalf("runner decisions at deferred deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
		}
	})
}

func TestLaggingClockQueuedCapacityRetryClaimsAtHubDeadline(t *testing.T) {
	t.Parallel()

	hubNow := time.Date(2026, 12, 10, 12, 10, 0, 0, time.UTC)
	runnerNow := hubNow.Add(-10 * time.Minute)
	hubDeadline := hubNow.Add(providercapacity.OutageProbeDelay)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{
		now:        func() time.Time { return hubNow },
		claimsByID: map[string]Claimed{},
		reportNextProbeAt: func(now time.Time) time.Time {
			return now.Add(providercapacity.OutageProbeDelay)
		},
	}
	controller := backendCapacityTestController{scope: scope}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}, MaxConcurrentAgents: 2})
	runner := &probeLaunchCountingRunner{started: make(chan runpkg.RunRequest, 1), release: make(chan struct{})}
	defer close(runner.release)

	issue := dispatchTestIssue("issue-lagging-retry", "Todo")
	issue.Fields = map[string]string{"title": "lagging"}
	hub.claimsByID[issue.ID] = Claimed{Issue: issue, LeaseID: "lease-lag-1", FencingToken: 11}
	orch, err := New(cfg, Dependencies{
		Connector:  &hubSchedulingConnector{statuses: []connector.Issue{issue}},
		Scheduling: hub,
		Runner:     runner,
		Now:        func() time.Time { return runnerNow },
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	orch.capacityController = controller
	state := newState(cfg)

	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
		errors.New("unexpected status 503"),
	))
	running := Running{
		Issue:         issue,
		Attempt:       1,
		CapacityScope: scope,
		StartedAt:     runnerNow.Add(-time.Second),
	}
	state.Claimed[issue.ID] = Claimed{Issue: issue, LeaseID: "lease-lag-1", FencingToken: 11}
	orch.handleBackendCapacityError(t.Context(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: runnerNow,
		Err:         capacityErr,
	}, running, capacityErr)

	retry, ok := state.Retry[issue.ID]
	if !ok {
		t.Fatal("expected capacity retry to be queued")
	}
	wantLocalDue := runnerNow.Add(providercapacity.OutageProbeDelay)
	if !retry.DueAt.Equal(wantLocalDue) {
		t.Fatalf("Retry.DueAt = %s, want runner-local %s (hub deadline %s)", retry.DueAt, wantLocalDue, hubDeadline)
	}

	// Just before the Hub deadline, the queued item must not dispatch.
	hubNow = hubDeadline.Add(-time.Second)
	runnerNow = wantLocalDue.Add(-time.Second)
	orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, runnerNow)
	if runner.starts.Load() != 0 || len(state.Running) != 0 {
		t.Fatalf("queued retry dispatched before Hub deadline: starts=%d running=%d", runner.starts.Load(), len(state.Running))
	}

	// At the Hub deadline (runner clock still 10 minutes behind Hub), the queued item must dispatch and claim the probe.
	hubNow = hubDeadline
	runnerNow = wantLocalDue
	orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, runnerNow)
	dispatched, isRunning := state.Running[issue.ID]
	if !isRunning {
		t.Fatalf("queued retry did not dispatch at Hub deadline with lagging clock: retry=%+v decision=%+v", state.Retry[issue.ID], orch.dispatchPlanner().dispatchableIssueDecision(issue, &state, true, runnerNow, ""))
	}
	select {
	case <-runner.started:
	case <-t.Context().Done():
		t.Fatal("lagging-clock probe worker did not start")
	}
	if runner.starts.Load() != 1 {
		t.Fatalf("lagging-clock probe worker starts = %d, want 1", runner.starts.Load())
	}
	outage := state.BackendOutages[scope.Key()]
	if outage.ProbeIssueID != issue.ID || outage.ProbeLeaseID != "lease-lag-1" || outage.ProbeFencingToken != 11 {
		t.Fatalf("probe claim after lagging-clock dispatch = %+v, want issue=%s lease=lease-lag-1 token=11", outage, issue.ID)
	}
	if dispatched.cancel != nil {
		dispatched.cancel()
	}
}

func TestRefreshBackendCapacityStatusReadClockAdvancePreservesHubDeadline(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	canaryDeadline := current.Add(30 * time.Second)
	hub := &memoryHubProviderOutageScheduling{
		now: clock,
		outages: map[string]providercapacity.Outage{
			hubKey: {
				Scope:          hubScope,
				Kind:           "usage_limit",
				Reason:         "metered quota exhausted",
				DetectedAt:     current.Add(-5 * time.Minute),
				LastObservedAt: current.Add(-5 * time.Minute),
				ResetAt:        canaryDeadline.Add(-providercapacity.OutageResetJitter),
				ResumeAt:       canaryDeadline,
				NextProbeAt:    current,
				UpdatedAt:      current.Add(-5 * time.Minute),
			},
		},
	}

	cfg := normalizeConfig(Config{BillingMode: "metered"})
	slowReader := backendCapacityTestController{
		scope: scope,
		read: func(_ context.Context, _ backendcapacity.Scope, _ time.Time) (runpkg.CapacityObservation, error) {
			current = current.Add(10 * time.Second)
			return runpkg.CapacityObservation{}, runpkg.ErrCapacityReadUnsupported
		},
	}
	reporter := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: slowReader,
		capacityReader:     slowReader,
		now:                clock,
	}
	replacement := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: backendCapacityTestController{scope: scope},
		now:                clock,
	}
	reporterState := newState(cfg)
	replacementState := newState(cfg)

	startNow := current
	reporter.refreshBackendCapacity(t.Context(), &reporterState, startNow)
	replacement.refreshBackendCapacity(t.Context(), &replacementState, current)

	reported := reporterState.BackendOutages[scope.Key()]
	recovered := replacementState.BackendOutages[scope.Key()]

	current = canaryDeadline.Add(-5 * time.Second)
	repEligible, repDue, repReason, _ := reported.ProbeDecision(current)
	replEligible, replDue, replReason, _ := recovered.ProbeDecision(current)
	if repEligible || repReason != "waiting_for_next_probe" || !repDue.Equal(canaryDeadline) {
		t.Fatalf("reporting runner before canary deadline = (eligible=%t, due=%s, reason=%q), want (false, %s, waiting_for_next_probe)", repEligible, repDue, repReason, canaryDeadline)
	}
	if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
		t.Fatalf("runner decisions before canary deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
	}

	current = canaryDeadline
	repEligible, repDue, repReason, _ = reported.ProbeDecision(current)
	replEligible, replDue, replReason, _ = recovered.ProbeDecision(current)
	if !repEligible || repReason != "next_probe_due" || !repDue.Equal(canaryDeadline) {
		t.Fatalf("reporting runner at canary deadline = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", repEligible, repDue, repReason, canaryDeadline)
	}
	if replEligible != repEligible || replReason != repReason || !replDue.Equal(repDue) {
		t.Fatalf("runner decisions at canary deadline diverged: reporter=(%t,%s,%q) replacement=(%t,%s,%q)", repEligible, repDue, repReason, replEligible, replDue, replReason)
	}
}

func TestLaggingClockRunnerReportAndRecoveryBindHubClockDomain(t *testing.T) {
	t.Parallel()
	hubNow := time.Date(2026, 4, 2, 12, 4, 0, 0, time.UTC)
	runnerNow := hubNow.Add(-10 * time.Minute)
	scope := backendcapacity.Scope{BackendID: "codex-main", BackendKind: "codex", Provider: "openai"}.Normalize()

	var (
		capturedReport  tracker.ProviderOutageMutation
		capturedRecover tracker.ProviderOutageMutation
	)
	hub := &memoryHubProviderOutageScheduling{
		now: func() time.Time { return hubNow },
		onReport: func(_ string, mutation tracker.ProviderOutageMutation) error {
			capturedReport = mutation
			return nil
		},
		onRecover: func(_ string, mutation tracker.ProviderOutageMutation) error {
			capturedRecover = mutation
			return nil
		},
	}

	cfg := normalizeConfig(Config{BillingMode: "metered"})
	orch := &Orchestrator{
		cfg:        cfg,
		scheduling: hub,
		now:        func() time.Time { return runnerNow },
	}
	state := newState(cfg)
	resetAt := hubNow.Add(time.Hour)
	orch.registerBackendOutageWithProbe(t.Context(), &state, &backendcapacity.Error{
		Scope: scope,
		Details: backendcapacity.Details{
			Type:    backendcapacity.ErrorTypeUsageLimit,
			Kind:    "usage_limit",
			Reason:  "metered exhaustion",
			Trigger: "provider_status",
			ResetAt: &resetAt,
		},
	}, runnerNow, Running{})

	if capturedReport.ObservedAt == nil || !capturedReport.ObservedAt.Equal(runnerNow) {
		t.Fatalf("unsynced report ObservedAt = %v, want %s", capturedReport.ObservedAt, runnerNow)
	}
	if capturedReport.ReportedAt == nil || !capturedReport.ReportedAt.Equal(runnerNow) {
		t.Fatalf("unsynced report ReportedAt = %v, want %s", capturedReport.ReportedAt, runnerNow)
	}

	hubNow = hubNow.Add(2 * time.Minute)
	runnerNow = runnerNow.Add(2 * time.Minute)
	outage := state.BackendOutages[scope.Key()]
	orch.completeBackendCapacityRecovery(t.Context(), &state, scope.Key(), outage, outage, Running{
		Issue:                     connector.Issue{ID: "wi_probe"},
		CapacityProbe:             true,
		CapacityProbeClaimID:      "claim-1",
		CapacityProbeLeaseID:      "lease-1",
		CapacityProbeFencingToken: 1,
		CapacityProbeAttempt:      1,
	}, runnerNow, "canary")

	if capturedRecover.ObservedAt == nil || !capturedRecover.ObservedAt.Equal(hubNow) {
		t.Fatalf("synced recovery ObservedAt = %v, want Hub time %s", capturedRecover.ObservedAt, hubNow)
	}
	if capturedRecover.ReportedAt != nil {
		t.Fatalf("synced recovery ReportedAt = %v, want nil (already in Hub clock domain)", capturedRecover.ReportedAt)
	}
}

func TestSyncProviderOutagesFromHubDelayedListPreservesHubDeadline(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	probeDeadline := current.Add(8 * time.Second)

	advanceOnList := false
	hub := &memoryHubProviderOutageScheduling{
		now: clock,
		onList: func() error {
			if advanceOnList {
				current = current.Add(5 * time.Second)
			}
			return nil
		},
		outages: map[string]providercapacity.Outage{
			hubKey: {
				Scope:          hubScope,
				Kind:           "http_503",
				Reason:         "provider outage",
				DetectedAt:     current.Add(-time.Minute),
				LastObservedAt: current.Add(-time.Minute),
				ResumeAt:       probeDeadline,
				NextProbeAt:    probeDeadline,
				UpdatedAt:      current.Add(-time.Minute),
			},
		},
	}

	cfg := normalizeConfig(Config{BillingMode: "metered"})
	controller := backendCapacityTestController{scope: scope}
	runnerA := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: controller,
		now:                clock,
	}
	runnerB := &Orchestrator{
		cfg:                cfg,
		scheduling:         hub,
		capacityController: controller,
		now:                clock,
	}
	stateA := newState(cfg)
	stateB := newState(cfg)

	startNow := current
	if !runnerA.syncProviderOutagesFromHub(t.Context(), &stateA) {
		t.Fatal("runnerA.syncProviderOutagesFromHub() = false, want true")
	}

	advanceOnList = true
	runnerB.refreshBackendCapacity(t.Context(), &stateB, startNow)
	advanceOnList = false
	if !stateB.providerOutagesSynced {
		t.Fatal("runnerB.refreshBackendCapacity() did not sync provider outages from Hub")
	}
	if !stateB.providerOutageHubTime.Equal(current) || !stateB.providerOutageLocalSync.Equal(current) {
		t.Fatalf("runnerB clock sync = (hub=%s, local=%s), want both %s", stateB.providerOutageHubTime, stateB.providerOutageLocalSync, current)
	}

	outageA := stateA.BackendOutages[scope.Key()]
	outageB := stateB.BackendOutages[scope.Key()]

	runnerB.scheduleBackendCapacityRetry(&stateB, Running{
		Issue:   connector.Issue{ID: "wi_retry", Identifier: "PRJ#1", State: "Todo"},
		Attempt: 1,
	}, outageB)
	retryEntry, ok := stateB.Retry["wi_retry"]
	if !ok {
		t.Fatal("replacement did not schedule capacity retry")
	}
	if !retryEntry.DueAt.Equal(probeDeadline) {
		t.Fatalf("replacement retry DueAt = %s, want %s", retryEntry.DueAt, probeDeadline)
	}

	for _, checkAt := range []time.Time{
		current,
		probeDeadline.Add(-time.Second),
	} {
		current = checkAt
		eligibleA, dueA, reasonA, _ := outageA.ProbeDecision(current)
		eligibleB, dueB, reasonB, _ := outageB.ProbeDecision(current)
		if eligibleA || reasonA != "waiting_for_next_probe" || !dueA.Equal(probeDeadline) {
			t.Fatalf("runnerA at %s = (eligible=%t, due=%s, reason=%q), want (false, %s, waiting_for_next_probe)", checkAt, eligibleA, dueA, reasonA, probeDeadline)
		}
		if eligibleB || reasonB != "waiting_for_next_probe" || !dueB.Equal(probeDeadline) {
			t.Fatalf("runnerB at %s = (eligible=%t, due=%s, reason=%q), want (false, %s, waiting_for_next_probe)", checkAt, eligibleB, dueB, reasonB, probeDeadline)
		}
		if _, claimed := runnerB.markBackendCapacityProbeWithLease(t.Context(), &stateB, scope.Key(), "wi_early", "lease-early", 1, current); claimed {
			t.Fatalf("runnerB claimed probe early at %s before deadline %s", checkAt, probeDeadline)
		}
	}

	current = probeDeadline
	eligibleA, dueA, reasonA, _ := outageA.ProbeDecision(current)
	eligibleB, dueB, reasonB, _ := outageB.ProbeDecision(current)
	if !eligibleA || reasonA != "next_probe_due" || !dueA.Equal(probeDeadline) {
		t.Fatalf("runnerA at deadline %s = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", probeDeadline, eligibleA, dueA, reasonA, probeDeadline)
	}
	if !eligibleB || reasonB != "next_probe_due" || !dueB.Equal(probeDeadline) {
		t.Fatalf("runnerB at deadline %s = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", probeDeadline, eligibleB, dueB, reasonB, probeDeadline)
	}
	claimedOutage, claimed := runnerB.markBackendCapacityProbeWithLease(t.Context(), &stateB, scope.Key(), "wi_due", "lease-due", 2, current)
	if !claimed || claimedOutage.ProbeIssueID != "wi_due" {
		t.Fatalf("runnerB claim at deadline = (claimed=%t, outage=%+v), want claimed for wi_due", claimed, claimedOutage)
	}

	t.Run("read crossing probe deadline reports next_probe_due immediately", func(t *testing.T) {
		crossNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		crossDeadline := crossNow.Add(3 * time.Second)
		crossHub := &memoryHubProviderOutageScheduling{
			now: func() time.Time { return crossNow },
			onList: func() error {
				crossNow = crossNow.Add(5 * time.Second)
				return nil
			},
			outages: map[string]providercapacity.Outage{
				hubKey: {
					Scope:          hubScope,
					Kind:           "http_503",
					Reason:         "provider outage",
					DetectedAt:     crossNow.Add(-time.Minute),
					LastObservedAt: crossNow.Add(-time.Minute),
					ResumeAt:       crossDeadline,
					NextProbeAt:    crossDeadline,
					UpdatedAt:      crossNow.Add(-time.Minute),
				},
			},
		}
		replacement := &Orchestrator{
			cfg:                cfg,
			scheduling:         crossHub,
			capacityController: controller,
			now:                func() time.Time { return crossNow },
		}
		replacementState := newState(cfg)
		replacement.refreshBackendCapacity(t.Context(), &replacementState, crossNow)
		outage := replacementState.BackendOutages[scope.Key()]
		eligible, due, reason, _ := outage.ProbeDecision(crossNow)
		if !eligible || reason != "next_probe_due" || !due.Equal(crossDeadline) {
			t.Fatalf("replacement after crossing-deadline read = (eligible=%t, due=%s, reason=%q), want (true, %s, next_probe_due)", eligible, due, reason, crossDeadline)
		}
		claimedCross, ok := replacement.markBackendCapacityProbeWithLease(t.Context(), &replacementState, scope.Key(), "wi_cross", "lease-cross", 1, crossNow)
		if !ok || claimedCross.ProbeIssueID != "wi_cross" {
			t.Fatalf("replacement claim after crossing-deadline read = (claimed=%t, outage=%+v), want claimed for wi_cross", ok, claimedCross)
		}
	})
}

type stubPhaseCapacityProbeExecution struct {
	runpkg.Execution
	probe   *providercapacity.Outage
	changed bool
}

func (s *stubPhaseCapacityProbeExecution) PhaseCapacityProbe() (*providercapacity.Outage, bool) {
	if !s.changed {
		return nil, false
	}
	if s.probe == nil {
		return nil, true
	}
	probeCopy := *s.probe
	return &probeCopy, true
}

func TestPhaseTransitionCapacityProbeRecoveryUsesPhaseProbeOwnership(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 3, 30, 0, 0, time.UTC)
	codexScope := backendcapacity.Scope{BackendID: "codex", BackendKind: workflowconfig.AgentBackendCodex, Provider: "openai"}
	claudeScope := backendcapacity.Scope{BackendID: "claude", BackendKind: workflowconfig.AgentBackendClaudeCode, Provider: "anthropic"}
	hubClaudeScope := providerScopeFromBackend(claudeScope)
	hubClaudeKey := hubClaudeScope.BackendID + "\x00" + hubClaudeScope.BackendKind + "\x00" + hubClaudeScope.Provider
	claudeProbe := providercapacity.Outage{
		Scope:             hubClaudeScope,
		Kind:              "http_503",
		Reason:            "provider outage",
		DetectedAt:        now.Add(-5 * time.Minute),
		LastObservedAt:    now.Add(-5 * time.Minute),
		ResumeAt:          now.Add(5 * time.Minute),
		ProbeAttempts:     2,
		ProbeClaimID:      "probe_phase_2",
		ProbeIssueID:      "wi_phase_1",
		ProbeLeaseID:      "lease-phase-1",
		ProbeFencingToken: 7,
		ProbeClaimedAt:    now.Add(-time.Minute),
		ProbeExpiresAt:    now.Add(10 * time.Minute),
		UpdatedAt:         now.Add(-time.Minute),
	}
	var recoverMutation tracker.ProviderOutageMutation
	hub := &memoryHubProviderOutageScheduling{
		now: func() time.Time { return now },
		outages: map[string]providercapacity.Outage{
			hubClaudeKey: claudeProbe,
		},
		onMutate: func(m tracker.ProviderOutageMutation) error {
			if m.Action == "recover" {
				recoverMutation = m
			}
			return nil
		},
	}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	orch := &Orchestrator{
		cfg:        cfg,
		scheduling: hub,
		now:        func() time.Time { return now },
	}
	state := newState(cfg)
	running := Running{
		Issue:         connector.Issue{ID: "wi_phase_1"},
		CapacityScope: codexScope,
		execution:     &stubPhaseCapacityProbeExecution{probe: &claudeProbe, changed: true},
	}

	orch.recoverBackendCapacity(t.Context(), &state, running, now)

	if recoverMutation.Action != "recover" || !recoverMutation.CapacityProbe ||
		recoverMutation.Scope != hubClaudeScope ||
		recoverMutation.ProbeClaimID != "probe_phase_2" ||
		recoverMutation.LeaseID != "lease-phase-1" ||
		recoverMutation.FencingToken != 7 ||
		recoverMutation.ProbeAttempt != 2 {
		t.Fatalf("recover mutation = %+v, want claude phase probe ownership", recoverMutation)
	}
	if _, stillPresent := state.BackendOutages[claudeScope.Key()]; stillPresent {
		t.Fatal("claude outage was not cleared after phase probe recovery")
	}
}

func TestWorkerPreTurnSubscriptionUsageLimitReleasesHTTPOutageProbe(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 3, 35, 0, 0, time.UTC)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: workflowconfig.AgentBackendCodex, Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	probeOutage := providercapacity.Outage{
		Scope:             hubScope,
		Kind:              "http_503",
		Reason:            "provider outage",
		DetectedAt:        now.Add(-5 * time.Minute),
		LastObservedAt:    now.Add(-5 * time.Minute),
		ResumeAt:          now.Add(5 * time.Minute),
		ProbeAttempts:     1,
		ProbeClaimID:      "probe_sub_1",
		ProbeIssueID:      "wi_sub_1",
		ProbeLeaseID:      "lease-sub-1",
		ProbeFencingToken: 3,
		ProbeClaimedAt:    now.Add(-time.Minute),
		ProbeExpiresAt:    now.Add(10 * time.Minute),
		UpdatedAt:         now.Add(-time.Minute),
	}
	actions := []string{}
	hub := &memoryHubProviderOutageScheduling{
		now: func() time.Time { return now },
		outages: map[string]providercapacity.Outage{
			hubKey: probeOutage,
		},
		onMutate: func(m tracker.ProviderOutageMutation) error {
			actions = append(actions, m.Action)
			return nil
		},
	}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	orch := &Orchestrator{
		cfg:        cfg,
		scheduling: hub,
		now:        func() time.Time { return now },
	}
	state := newState(cfg)
	state.BackendOutages[scope.Key()] = backendOutageFromHub(probeOutage, now, now)
	issue := connector.Issue{ID: "wi_sub_1", Identifier: "#1", State: "In Progress"}
	running := Running{
		Issue:                     issue,
		Attempt:                   1,
		CapacityScope:             scope,
		CapacityProbe:             true,
		CapacityProbeScope:        scope,
		CapacityProbeClaimID:      "probe_sub_1",
		CapacityProbeLeaseID:      "lease-sub-1",
		CapacityProbeFencingToken: 3,
		CapacityProbeAttempt:      1,
	}
	state.Running[issue.ID] = running
	usageErr := backendcapacity.NewError(scope, backendcapacity.Details{
		Type:   backendcapacity.ErrorTypeUsageLimit,
		Kind:   "subscription_window_exhausted",
		Reason: "usage limit reached",
	}, errors.New("usage limit reached"))

	orch.handleRunResult(t.Context(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Err:         usageErr,
	})

	if len(actions) != 1 || actions[0] != "release_probe" {
		t.Fatalf("hub outage actions = %v, want [release_probe]", actions)
	}
}

func TestDeferBackendCapacityProbeSanitizesErrorDetail(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 3, 40, 0, 0, time.UTC)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: workflowconfig.AgentBackendCodex, Provider: "openai"}
	hubScope := providerScopeFromBackend(scope)
	hubKey := hubScope.BackendID + "\x00" + hubScope.BackendKind + "\x00" + hubScope.Provider
	probeOutage := providercapacity.Outage{
		Scope:             hubScope,
		Kind:              "http_503",
		Reason:            "provider outage",
		DetectedAt:        now.Add(-5 * time.Minute),
		LastObservedAt:    now.Add(-5 * time.Minute),
		ResumeAt:          now.Add(5 * time.Minute),
		ProbeAttempts:     1,
		ProbeClaimID:      "probe_err_1",
		ProbeIssueID:      "wi_err_1",
		ProbeLeaseID:      "lease-err-1",
		ProbeFencingToken: 4,
		ProbeClaimedAt:    now.Add(-time.Minute),
		ProbeExpiresAt:    now.Add(10 * time.Minute),
		UpdatedAt:         now.Add(-time.Minute),
	}
	var deferMutation tracker.ProviderOutageMutation
	hub := &memoryHubProviderOutageScheduling{
		now: func() time.Time { return now },
		outages: map[string]providercapacity.Outage{
			hubKey: probeOutage,
		},
		onMutate: func(m tracker.ProviderOutageMutation) error {
			if m.Action == "defer_probe" {
				deferMutation = m
			}
			return nil
		},
	}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	orch := &Orchestrator{
		cfg:        cfg,
		scheduling: hub,
		now:        func() time.Time { return now },
	}
	state := newState(cfg)
	state.BackendOutages[scope.Key()] = backendOutageFromHub(probeOutage, now, now)
	running := Running{
		Issue:                     connector.Issue{ID: "wi_err_1"},
		CapacityScope:             scope,
		CapacityProbe:             true,
		CapacityProbeScope:        scope,
		CapacityProbeClaimID:      "probe_err_1",
		CapacityProbeLeaseID:      "lease-err-1",
		CapacityProbeFencingToken: 4,
		CapacityProbeAttempt:      1,
	}

	orch.deferBackendCapacityProbe(t.Context(), &state, running, now, errors.New("secret token sk-live-12345 for Customer Title"))

	if deferMutation.Action != "defer_probe" {
		t.Fatalf("defer action = %q, want defer_probe", deferMutation.Action)
	}
	if deferMutation.LastProbeDetail != "provider probe failed" {
		t.Fatalf("LastProbeDetail = %q, want %q", deferMutation.LastProbeDetail, "provider probe failed")
	}
	if strings.Contains(deferMutation.LastProbeDetail, "sk-live") || strings.Contains(deferMutation.LastProbeDetail, "Customer Title") {
		t.Fatalf("LastProbeDetail leaked raw error content: %q", deferMutation.LastProbeDetail)
	}
}
