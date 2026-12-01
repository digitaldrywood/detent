package orchestrator

import (
	"fmt"
	"slices"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/staleness"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestStalenessDispatchableItemsUsesDispatchPlannerEligibility(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)
	enteredAt := now.Add(-2 * time.Hour)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo"},
		TerminalStates:      []string{"Done"},
		Authorization: selector.Selector{
			Labels: selector.Labels{Include: []string{"authorized"}},
		},
		Staleness: staleness.Config{
			Enabled:               true,
			NoCompletionThreshold: time.Hour,
		},
	})
	cfg.Project.ID = "detent"
	orch := &Orchestrator{cfg: cfg}
	unauthorized := connector.Issue{
		ID:               "issue-a",
		Identifier:       "issue-a",
		Title:            "Unauthorized issue",
		State:            "Todo",
		StageUpdatedAt:   &enteredAt,
		AssignedToWorker: true,
	}
	authorized := connector.Issue{
		ID:               "issue-b",
		Identifier:       "issue-b",
		Title:            "Authorized issue",
		State:            "Todo",
		Labels:           []string{"authorized"},
		StageUpdatedAt:   &enteredAt,
		AssignedToWorker: true,
	}

	unauthorizedOnly := newState(cfg)
	orch.refreshStalenessWarnings(t.Context(), &unauthorizedOnly, []connector.Issue{unauthorized}, now)
	if len(unauthorizedOnly.StalenessWarnings) != 0 {
		t.Fatalf("unauthorized-only warnings = %#v, want none", unauthorizedOnly.StalenessWarnings)
	}

	state := newState(cfg)
	orch.refreshStalenessWarnings(t.Context(), &state, []connector.Issue{unauthorized, authorized}, now)
	if len(state.StalenessWarnings) != 1 {
		t.Fatalf("staleness warnings = %#v, want one project liveness warning", state.StalenessWarnings)
	}
	for _, warning := range state.StalenessWarnings {
		if warning.Warning.Kind != staleness.KindProjectLiveness || warning.Warning.Count != 1 {
			t.Fatalf("project liveness warning = %#v, want kind=%q count=1", warning.Warning, staleness.KindProjectLiveness)
		}
	}
}

func TestRefreshStalenessWarningsProviderRateWindowPacing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 7, 15, 0, 0, 0, time.UTC)
	enteredAt := now.Add(-13 * time.Hour)
	candidate := dispatchTestIssue("issue-paced", "Todo")
	candidate.StageUpdatedAt = &enteredAt

	tests := []struct {
		name       string
		completion *time.Time
		wantKind   string
	}{
		{
			name:       "paced but progressing",
			completion: timePointer(now.Add(-time.Hour)),
		},
		{
			name:     "paced and stalled",
			wantKind: staleness.KindProjectLiveness,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := normalizeConfig(Config{
				BillingMode:         workflowconfig.BillingModeSubscription,
				MaxConcurrentAgents: 10,
				ActiveStates:        []string{"Todo"},
				TerminalStates:      []string{"Done"},
				Staleness: staleness.Config{
					Enabled:                       true,
					NoCompletionThreshold:         12 * time.Hour,
					RepeatedDecisionCount:         20,
					RepeatedDecisionWindow:        24 * time.Hour,
					RepeatedDecisionBenignReasons: []string{dispatchSkipRateWindowBackpressure},
				},
			})
			cfg.Project.ID = "detent"
			orch := &Orchestrator{cfg: cfg}
			state := newState(cfg)
			state.RateLimits = providerRateLimits(50, 100)
			for index := range 5 {
				id := fmt.Sprintf("running-%d", index)
				state.Running[id] = Running{Issue: dispatchTestIssue(id, "Todo")}
			}
			if tt.completion != nil {
				state.Completed["completed"] = Completed{CompletedAt: *tt.completion}
			}
			for index := range 20 {
				state.SchedulerDecisions = append(state.SchedulerDecisions, telemetry.SchedulerDecision{
					IssueID:    candidate.ID,
					Identifier: candidate.Identifier,
					Result:     "skipped",
					Reason:     dispatchSkipRateWindowBackpressure,
					DecisionAt: now.Add(-time.Hour).Add(time.Duration(index) * 3 * time.Minute),
				})
			}

			orch.refreshStalenessWarnings(t.Context(), &state, []connector.Issue{candidate}, now)
			if tt.wantKind == "" {
				if len(state.StalenessWarnings) != 0 {
					t.Fatalf("staleness warnings = %#v, want none", state.StalenessWarnings)
				}
				return
			}
			if len(state.StalenessWarnings) != 1 {
				t.Fatalf("staleness warnings = %#v, want one %s warning", state.StalenessWarnings, tt.wantKind)
			}
			for _, warning := range state.StalenessWarnings {
				if warning.Warning.Kind != tt.wantKind {
					t.Fatalf("warning kind = %q, want %q", warning.Warning.Kind, tt.wantKind)
				}
			}
		})
	}
}

func TestConfigFromWorkflowIncludesStalenessDecisionPolicy(t *testing.T) {
	t.Parallel()
	workflow := workflowconfig.Default()
	workflow.Observability.Staleness.RepeatedDecisionBenignReasons = []string{"planned_maintenance"}
	workflow.Tracker.TerminalStates = []string{"Done", "Cancelled"}

	got := ConfigFromWorkflow(workflow).Staleness
	if !slices.Equal(got.RepeatedDecisionBenignReasons, []string{"planned_maintenance"}) {
		t.Fatalf("RepeatedDecisionBenignReasons = %#v, want configured reason", got.RepeatedDecisionBenignReasons)
	}
	if !slices.Equal(got.TerminalStates, workflow.Tracker.TerminalStates) {
		t.Fatalf("TerminalStates = %#v, want %#v", got.TerminalStates, workflow.Tracker.TerminalStates)
	}
}
