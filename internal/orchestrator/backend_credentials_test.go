package orchestrator

import (
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
)

func TestScheduleBackendCredentialProbe(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 22, 14, 9, 51, 0, time.UTC)
	codexScope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	claudeScope := backendcapacity.Scope{BackendID: "claude", BackendKind: "claude_code", Provider: "anthropic"}
	tests := []struct {
		name         string
		outage       BackendOutage
		changedScope backendcapacity.Scope
		want         bool
	}{
		{
			name:         "matching idle outage schedules prompt probe",
			outage:       BackendOutage{Scope: codexScope, NextProbeAt: now.Add(52 * time.Minute), ProbeAttempts: 7},
			changedScope: codexScope,
			want:         true,
		},
		{
			name:         "different backend leaves outage unchanged",
			outage:       BackendOutage{Scope: codexScope, NextProbeAt: now.Add(52 * time.Minute), ProbeAttempts: 7},
			changedScope: claudeScope,
		},
		{
			name:         "probe already in progress is not duplicated",
			outage:       BackendOutage{Scope: codexScope, ProbeIssueID: "issue-probe", ProbeAttempts: 7},
			changedScope: codexScope,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := normalizeConfig(Config{})
			orch := &Orchestrator{cfg: cfg, now: func() time.Time { return now }}
			state := newState(cfg)
			state.BackendOutages[tt.outage.Scope.Key()] = tt.outage
			state.Retry["issue-codex"] = Retry{
				Issue:         connector.Issue{ID: "issue-codex"},
				DueAt:         now.Add(52 * time.Minute),
				CapacityScope: codexScope,
			}

			if got, err := orch.scheduleBackendCredentialProbe(t.Context(), &state, tt.changedScope, now); err != nil || got != tt.want {
				t.Fatalf("scheduleBackendCredentialProbe() = (%t, %v), want (%t, nil)", got, err, tt.want)
			}
			outage := state.BackendOutages[tt.outage.Scope.Key()]
			if !tt.want {
				if outage != tt.outage {
					t.Fatalf("outage = %#v, want unchanged %#v", outage, tt.outage)
				}
				return
			}
			if !outage.NextProbeAt.Equal(now) || outage.ProbeAttempts != 0 {
				t.Fatalf("outage = %#v, want immediate probe with reset attempts", outage)
			}
			if retry := state.Retry["issue-codex"]; !retry.DueAt.Equal(now) {
				t.Fatalf("retry due = %s, want %s", retry.DueAt, now)
			}
			if !stateEventExists(state, "backend_capacity_credential_changed") {
				t.Fatalf("events = %#v, want credential change event", state.RecentEvents)
			}
		})
	}
}

func TestCredentialTriggeredProbeFailureReentersNormalBackoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 22, 14, 9, 51, 0, time.UTC)
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	cfg := normalizeConfig(Config{})
	orch := &Orchestrator{cfg: cfg, now: func() time.Time { return now }}
	state := newState(cfg)
	state.BackendOutages[scope.Key()] = BackendOutage{
		Scope:         scope,
		Kind:          "http_503",
		NextProbeAt:   now.Add(52 * time.Minute),
		ProbeAttempts: 7,
	}

	if scheduled, err := orch.scheduleBackendCredentialProbe(t.Context(), &state, scope, now); err != nil || !scheduled {
		t.Fatalf("credential change did not schedule a probe: scheduled=%t err=%v", scheduled, err)
	}
	orch.markBackendCapacityProbe(t.Context(), &state, scope.Key(), "issue-probe", now)
	orch.deferBackendCapacityProbe(t.Context(), &state, Running{CapacityScope: scope, CapacityProbe: true}, now.Add(time.Minute), errors.New("workspace setup failed"))

	outage := state.BackendOutages[scope.Key()]
	wantNextProbe := now.Add(time.Minute).Add(backendCapacityProbeDelayForAttempt(1))
	if outage.ProbeAttempts != 1 || outage.ProbeIssueID != "" || !outage.NextProbeAt.Equal(wantNextProbe) {
		t.Fatalf("outage = %#v, want ordinary first-failure backoff until %s", outage, wantNextProbe)
	}
	request := backendCapacityTestController{scope: scope}
	orch.capacityController = request
	if _, _, paused := orch.backendCapacityDispatch(&state, runpkg.RunRequest{Issue: connector.Issue{ID: "issue-next"}}, wantNextProbe.Add(-time.Second)); !paused {
		t.Fatal("dispatch admitted another probe before normal backoff elapsed")
	}
}

func TestScheduleBackendCredentialProbePersistsThroughHubAndFencesLiveClaim(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	clock := func() time.Time { return current }
	scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	hub := &memoryHubProviderOutageScheduling{now: clock}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress"}})
	controller := backendCapacityTestController{scope: scope}

	first := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	firstState := newState(cfg)
	capacityErr, _ := backendcapacity.As(backendcapacity.NewError(
		scope,
		backendcapacity.Details{Type: backendcapacity.ErrorTypeProviderOutage, Kind: "http_503", Reason: "upstream 503"},
		errors.New("unexpected status 503"),
	))
	recorded := first.registerBackendOutage(t.Context(), &firstState, capacityErr, current, false)
	hubKey := providerScopeFromBackend(scope).BackendID + "\x00" + providerScopeFromBackend(scope).BackendKind + "\x00" + providerScopeFromBackend(scope).Provider
	stored := hub.outages[hubKey]
	stored.ProbeAttempts = 4
	stored.NextProbeAt = current.Add(30 * time.Minute)
	hub.outages[hubKey] = stored

	// Hub write failure returns error and does not mutate runner state or report success.
	hub.onCredentialChange = func() error { return errors.New("hub unavailable") }
	if scheduled, err := first.scheduleBackendCredentialProbe(t.Context(), &firstState, scope, current); err == nil || scheduled {
		t.Fatalf("scheduleBackendCredentialProbe() on Hub error = (%t, %v), want (false, error)", scheduled, err)
	}
	if got := firstState.BackendOutages[scope.Key()].NextProbeAt; !got.Equal(recorded.NextProbeAt) {
		t.Fatalf("local NextProbeAt mutated on Hub failure: got %s, want %s", got, recorded.NextProbeAt)
	}

	// Successful Hub write persists immediate deadline and attempt reset for replacement runners.
	hub.onCredentialChange = nil
	current = current.Add(time.Minute)
	if scheduled, err := first.scheduleBackendCredentialProbe(t.Context(), &firstState, scope, current); err != nil || !scheduled {
		t.Fatalf("scheduleBackendCredentialProbe() = (%t, %v), want (true, nil)", scheduled, err)
	}
	replacement := &Orchestrator{cfg: cfg, scheduling: hub, capacityController: controller, now: clock}
	replacementState := newState(cfg)
	replacement.refreshBackendCapacity(t.Context(), &replacementState, current)
	got := replacementState.BackendOutages[scope.Key()]
	if !got.NextProbeAt.Equal(current) || got.ProbeAttempts != 0 || got.ProbeDueReason != "next_probe_due" {
		t.Fatalf("replacement outage = %+v, want immediate next_probe_due at %s with 0 attempts", got, current)
	}

	// An existing live claim stays fenced against a credential change.
	if !first.markBackendCapacityProbe(t.Context(), &firstState, scope.Key(), "issue-live-probe", current) {
		t.Fatal("first runner failed to claim due probe")
	}
	liveBefore := hub.outages[hubKey]
	current = current.Add(15 * time.Second)
	if scheduled, err := replacement.scheduleBackendCredentialProbe(t.Context(), &replacementState, scope, current); err != nil || scheduled {
		t.Fatalf("scheduleBackendCredentialProbe() during live claim = (%t, %v), want (false, nil)", scheduled, err)
	}
	if after := hub.outages[hubKey]; after.ProbeIssueID != liveBefore.ProbeIssueID || !after.ProbeExpiresAt.Equal(liveBefore.ProbeExpiresAt) || after.ProbeAttempts != liveBefore.ProbeAttempts {
		t.Fatalf("live claim altered by credential change: got %+v, want %+v", after, liveBefore)
	}
}
