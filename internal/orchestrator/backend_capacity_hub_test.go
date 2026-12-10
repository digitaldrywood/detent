package orchestrator

import (
	"context"
	"errors"
	"sync"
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
	mu      sync.Mutex
	now     func() time.Time
	outages map[string]providercapacity.Outage
}

func (m *memoryHubProviderOutageScheduling) ListProviderOutages(_ context.Context, _ string) (tracker.ProviderOutageList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
		if mutation.ResumeAt != nil {
			outage.ResumeAt = mutation.ResumeAt.UTC()
		}
		if mutation.NextProbeAt != nil {
			outage.NextProbeAt = mutation.NextProbeAt.UTC()
		}
		m.outages[key] = outage
		eval := outage.EvaluateProbe(now)
		return tracker.ProviderOutageMutationResponse{Outage: &eval, ServerTime: now}, nil
	case "claim_probe":
		outage, ok := m.outages[key]
		if !ok {
			return tracker.ProviderOutageMutationResponse{}, errors.New("not found")
		}
		eval := outage.EvaluateProbe(now)
		if !eval.ProbeEligible {
			return tracker.ProviderOutageMutationResponse{}, errors.New("probe already claimed or not due")
		}
		outage.ProbeIssueID = mutation.ProbeIssueID
		outage.ProbeRunnerID = "runner-1"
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
