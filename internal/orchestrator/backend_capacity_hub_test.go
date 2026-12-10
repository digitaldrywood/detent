package orchestrator

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type memoryHubProviderOutageScheduling struct {
	SchedulingSource
	mu          sync.Mutex
	now         func() time.Time
	outages     map[string]providercapacity.Outage
	claimsByID  map[string]Claimed
	releasedIDs []string
	onList      func() error
	onRecover   func(key string) error
}

func (m *memoryHubProviderOutageScheduling) HeartbeatInterval() time.Duration {
	return 0
}

func (m *memoryHubProviderOutageScheduling) AdoptClaim(_ context.Context, issue connector.Issue, now time.Time) (Claimed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	now := m.now()
	scope := mutation.Scope.Normalize()
	key := scope.BackendID + "\x00" + scope.BackendKind + "\x00" + scope.Provider
	if m.outages == nil {
		m.outages = map[string]providercapacity.Outage{}
	}
	switch mutation.Action {
	case "report":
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
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "observe_status":
		outage, ok := m.outages[key]
		if !ok {
			return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
		}
		if outage.ProbeClaimActive(now) {
			eval := outage.EvaluateProbe(now)
			return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
		}
		observedAt := now
		if mutation.ObservedAt != nil && !mutation.ObservedAt.IsZero() {
			observedAt = mutation.ObservedAt.UTC()
		}
		outage.LastProbeAt = observedAt
		outage.QuotaReadUnsupported = mutation.QuotaReadUnsupported
		if mutation.NextProbeAt != nil && !mutation.NextProbeAt.IsZero() {
			outage.NextProbeAt = mutation.NextProbeAt.UTC()
		}
		outage.ProbeAttempts++
		outage.LastProbeResult = mutation.LastProbeResult
		outage.LastProbeDetail = mutation.LastProbeDetail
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
		outage.ProbeIssueID = mutation.ProbeIssueID
		outage.ProbeRunnerID = "runner-1"
		outage.ProbeLeaseID = string(mutation.LeaseID)
		outage.ProbeFencingToken = mutation.FencingToken
		outage.ProbeClaimedAt = now
		outage.ProbeExpiresAt = now.Add(providercapacity.DefaultOutageProbeTTL)
		outage.NextProbeAt = time.Time{}
		outage.LastProbeAt = now
		outage.LastProbeResult = "in_progress"
		outage.ProbeAttempts++
		m.outages[key] = outage
		claimed := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &claimed, ServerTime: now}, nil
	case "recover":
		if m.onRecover != nil {
			if err := m.onRecover(key); err != nil {
				return tracker.ProviderOutageMutationResponse{}, err
			}
		}
		if outage, ok := m.outages[key]; ok && !mutation.CapacityProbe && outage.ProbeIssueID != "" {
			return tracker.ProviderOutageMutationResponse{}, errors.New("provider_probe_stale")
		}
		delete(m.outages, key)
		return tracker.ProviderOutageMutationResponse{ServerTime: now}, nil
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

	// First runner dispatches with the native lease that already owns the Hub probe claim:
	// claim_probe succeeds idempotently without incrementing attempts and launches the worker.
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
	// Seed pre-claim view (as if POST /claims granted the probe before dispatch ran).
	firstState.BackendOutages[scope.Key()] = recorded
	hub.claimsByID["issue-probe-1"] = Claimed{LeaseID: "lease-1", FencingToken: 7}
	issue1 := connector.Issue{ID: "issue-probe-1", Identifier: "ISSUE-1", State: "Todo"}
	firstOutcome := firstDispatcher.dispatchIssueWithGlobalGrant(t.Context(), &firstState, issue1, 1, current, "", false, false, nil, nil)
	if !firstOutcome.dispatched {
		t.Fatalf("native-lease probe dispatch failed: %+v", firstOutcome)
	}
	select {
	case <-firstRunner.started:
	case <-t.Context().Done():
		t.Fatal("native-lease probe worker did not start")
	}
	running := firstState.Running[issue1.ID]
	if !running.CapacityProbe || running.CapacityProbeLeaseID != "lease-1" || running.CapacityProbeFencingToken != 7 || running.CapacityProbeAttempt != 1 {
		t.Fatalf("running probe metadata = %+v, want lease-1 token 7 attempt 1", running)
	}
	running.cancel()
	<-running.done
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
		hub.onRecover = func(key string) error {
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
				hub.onRecover = func(_ string) error { return errors.New("hub timeout") }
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
