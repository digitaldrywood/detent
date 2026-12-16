package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerRunRefusesDispatchWhenBudgetExceeded(t *testing.T) {
	t.Parallel()

	workspacePath := t.TempDir()
	startedAt := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{
			Path:   workspacePath,
			Key:    "digitaldrywood_detent_855",
			Branch: "detent/digitaldrywood_detent_855",
		},
	}
	agentBackend := &fakeCodexClient{
		updates: []AgentUpdate{
			{Type: AgentUpdateMessageDelta, Delta: "should not run"},
		},
	}
	spendStore := &fakeRunnerBudgetSpendStore{
		daily: store.TokenSpend{
			ByModel: []store.ModelTokenSpend{
				{Model: "gpt-budget", InputTokens: 120},
			},
		},
	}
	checker := budget.NewChecker(budget.Config{
		Enabled:         true,
		PerDayMaxUSD:    1.25,
		RefusalCooldown: time.Hour,
	}, spendStore, budget.PricingTable{
		"gpt-budget": {
			USDPerInputToken:  0.01,
			USDPerOutputToken: 0.02,
		},
	})
	estimator := &fakeDispatchEstimator{
		estimate: budget.TokenEstimate{
			InputTokens:  10,
			OutputTokens: 0,
			TotalTokens:  10,
			Sessions:     5,
		},
	}
	sessionStore := &fakeSessionStore{sessionID: 855}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{Budget: config.Budget{BillingMode: config.BillingModeMetered}},
			Prompt: "Work on {{ issue.identifier }}",
		},
		Workspace:         workspaceBackend,
		AgentBackend:      agentBackend,
		Store:             sessionStore,
		BudgetChecker:     checker,
		DispatchEstimator: estimator,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-855",
			Identifier:    "digitaldrywood/detent#855",
			URL:           "https://github.com/digitaldrywood/detent/issues/855",
			BranchName:    "detent/digitaldrywood_detent_855",
			ModelOverride: "gpt-budget",
		},
		StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.BudgetRefusal == nil {
		t.Fatal("BudgetRefusal = nil, want refusal")
	}
	if result.BudgetRefusal.Code != string(budget.ReasonPerDayMaxUSD) || result.BudgetRefusal.Message != "daily budget exceeded" {
		t.Fatalf("BudgetRefusal = %#v, want daily budget refusal", result.BudgetRefusal)
	}
	if !strings.Contains(result.BudgetRefusal.Comment, "projected dispatch would exceed the daily notional USD budget") {
		t.Fatalf("BudgetRefusal.Comment = %q, want refusal comment", result.BudgetRefusal.Comment)
	}
	if agentBackend.calls != 0 {
		t.Fatalf("RunTurn calls = %d, want 0", agentBackend.calls)
	}
	if sessionStore.startCalls != 0 || sessionStore.finishCalls != 0 || sessionStore.usageCalls != 0 {
		t.Fatalf("session store calls = start %d finish %d usage %d, want none", sessionStore.startCalls, sessionStore.finishCalls, sessionStore.usageCalls)
	}
	if workspaceBackend.created || workspaceBackend.beforeRun || workspaceBackend.afterRun {
		t.Fatalf("workspace calls = created:%t beforeRun:%t afterRun:%t, want none on pre-workspace budget refusal", workspaceBackend.created, workspaceBackend.beforeRun, workspaceBackend.afterRun)
	}
	if spendStore.dailyCalls != 1 {
		t.Fatalf("DailyTokenSpend calls = %d, want 1", spendStore.dailyCalls)
	}
	if estimator.model != "gpt-budget" {
		t.Fatalf("estimator model = %q, want gpt-budget", estimator.model)
	}
}

func TestRunnerRunLogsBudgetRefusalWithDerivedRole(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	now := time.Date(2026, 7, 4, 10, 0, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-903", Branch: "detent/issue-903"},
	}
	agentBackend := &fakeCodexClient{}
	checker := &fakeBudgetChecker{
		refusal: budget.Refusal{
			Code:      budget.ReasonPerDayMaxUSD,
			Message:   "daily budget exceeded",
			RefusedAt: now,
		},
	}

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{
				Budget: config.Budget{BillingMode: config.BillingModeMetered},
				Agents: config.Agents{
					Backends: []config.AgentBackend{{
						ID:       "codex-rework",
						Kind:     "codex",
						Protocol: "app-server",
						Command:  "codex app-server --profile rework",
					}},
					Routes: []config.AgentRoute{{
						Name:    "rework",
						Role:    RoleRework,
						Backend: "codex-rework",
						Model:   "gpt-5-rework",
						Default: true,
					}},
				},
			},
			Prompt: "work {{ issue.identifier }}",
		},
		Workspace:     workspaceBackend,
		AgentBackends: map[string]AgentBackend{"codex-rework": agentBackend},
		BudgetChecker: checker,
		Now:           newFakeClock(now).Now,
		Logger:        slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-903",
			Identifier: "digitaldrywood/detent#903",
			State:      "Rework",
		},
		Mode:      RunModeImplement,
		StartedAt: now,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.BudgetRefusal == nil {
		t.Fatal("BudgetRefusal = nil, want refusal")
	}
	logText := logs.String()
	if !strings.Contains(logText, "worker_budget_refused") {
		t.Fatalf("logs missing worker_budget_refused:\n%s", logText)
	}
	if !strings.Contains(logText, "role=rework") {
		t.Fatalf("budget refusal log = %q, want role=rework", logText)
	}
	if strings.Contains(logText, "worker_budget_refused") && strings.Contains(logText, "role=code") {
		t.Fatalf("budget refusal log = %q, want no code role for rework refusal", logText)
	}
}

func TestRunnerImplementPreWorkspaceAdmissionSkipsWorkspaceAndHooks(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	tests := []struct {
		name               string
		routes             []config.AgentRoute
		budgetRefusal      *budget.Refusal
		permitErr          error
		wantErr            error
		wantAnyErr         bool
		wantBudgetRefusal  bool
		wantBudgetCalls    int
		wantPermitCalls    int
		wantWorkspaceUsed  bool
		wantAgentTurnCalls int
	}{
		{
			name: "backend selection failure skips workspace and hooks",
			routes: []config.AgentRoute{
				{Name: "only-plan", Role: RolePlan, Backend: "codex"},
			},
			wantAnyErr: true,
		},
		{
			name: "budget refusal skips workspace hooks and model permit",
			budgetRefusal: &budget.Refusal{
				Code:      budget.ReasonPerDayMaxUSD,
				Message:   "daily budget exceeded",
				RefusedAt: now,
			},
			wantBudgetRefusal: true,
			wantBudgetCalls:   1,
		},
		{
			name:            "unavailable model permit skips workspace and hooks",
			permitErr:       ErrModelPermitUnavailable,
			wantErr:         ErrModelPermitUnavailable,
			wantBudgetCalls: 1,
			wantPermitCalls: 1,
		},
		{
			name:               "admitted implement run creates workspace without duplicating checks",
			wantBudgetCalls:    1,
			wantPermitCalls:    1,
			wantWorkspaceUsed:  true,
			wantAgentTurnCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workspaceBackend := &fakeWorkspaceBackend{
				info: workspace.Info{
					Path:   t.TempDir(),
					Key:    "example_org_repo_6",
					Branch: "detent/example_org_repo_6",
				},
			}
			agentBackend := &fakeCodexClient{}
			checker := &fakeBudgetChecker{}
			if tt.budgetRefusal != nil {
				checker.refusal = *tt.budgetRefusal
			}
			cfg := config.Config{
				Budget: config.Budget{BillingMode: config.BillingModeMetered},
			}
			if len(tt.routes) > 0 {
				cfg.Agents = config.Agents{
					Backends: []config.AgentBackend{{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"}},
					Routes:   tt.routes,
				}
			}
			deps := Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: cfg, Prompt: "Work on {{ issue.identifier }}"},
				Workspace:     workspaceBackend,
				BudgetChecker: checker,
				Now:           newFakeClock(now).Now,
			}
			if len(tt.routes) > 0 {
				deps.AgentBackends = map[string]AgentBackend{"codex": agentBackend}
			} else {
				deps.AgentBackend = agentBackend
			}
			r, err := NewRunner(deps)
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			permitCalls := 0
			result, runErr := r.Run(t.Context(), RunRequest{
				Issue: connector.Issue{
					ID:         "issue-6",
					Identifier: "example-org/example-project#6",
					State:      "In Progress",
					BranchName: "detent/example_org_repo_6",
				},
				Mode:      RunModeImplement,
				StartedAt: now,
				AcquireModelPermit: func(context.Context) error {
					permitCalls++
					return tt.permitErr
				},
			})

			switch {
			case tt.wantErr != nil:
				if !errors.Is(runErr, tt.wantErr) {
					t.Fatalf("Run() error = %v, want %v", runErr, tt.wantErr)
				}
			case tt.wantAnyErr:
				if runErr == nil {
					t.Fatal("Run() error = nil, want non-nil error")
				}
			default:
				if runErr != nil {
					t.Fatalf("Run() error = %v", runErr)
				}
			}
			if got := result.BudgetRefusal != nil; got != tt.wantBudgetRefusal {
				t.Fatalf("BudgetRefusal present = %t, want %t", got, tt.wantBudgetRefusal)
			}
			if checker.calls != tt.wantBudgetCalls {
				t.Fatalf("CheckDispatch calls = %d, want %d", checker.calls, tt.wantBudgetCalls)
			}
			if permitCalls != tt.wantPermitCalls {
				t.Fatalf("AcquireModelPermit calls = %d, want %d", permitCalls, tt.wantPermitCalls)
			}
			if workspaceBackend.created != tt.wantWorkspaceUsed || workspaceBackend.beforeRun != tt.wantWorkspaceUsed || workspaceBackend.afterRun != tt.wantWorkspaceUsed {
				t.Fatalf("workspace calls = created:%t beforeRun:%t afterRun:%t, want all %t", workspaceBackend.created, workspaceBackend.beforeRun, workspaceBackend.afterRun, tt.wantWorkspaceUsed)
			}
			if agentBackend.calls != tt.wantAgentTurnCalls {
				t.Fatalf("RunTurn calls = %d, want %d", agentBackend.calls, tt.wantAgentTurnCalls)
			}
		})
	}
}

func TestRunnerSubscriptionSkipsUSDBudgetGuards(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	workflowCfg := config.Default()
	workflowCfg.Budget.BillingMode = config.BillingModeSubscription
	workflowCfg.Budget.Enabled = true
	checker := &fakeBudgetChecker{refusal: budget.Refusal{Code: budget.ReasonPerDayMaxUSD}}
	estimator := &fakeDispatchEstimator{err: errors.New("estimator must not run")}
	backend := &fakeCodexClient{}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{Config: workflowCfg, Prompt: "work {{ issue.identifier }}"},
		Workspace: &fakeWorkspaceBackend{
			info: workspace.Info{Path: t.TempDir(), Key: "issue-subscription", Branch: "detent/issue-subscription"},
		},
		AgentBackend:      backend,
		BudgetChecker:     checker,
		DispatchEstimator: estimator,
		Now:               newFakeClock(now).Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(t.Context(), RunRequest{
		Issue: connector.Issue{ID: "issue-subscription", Identifier: "digitaldrywood/detent#1282", State: "Todo"},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.BudgetRefusal != nil || checker.calls != 0 || estimator.model != "" {
		t.Fatalf("result = %#v, checker calls = %d, estimator model = %q; want no USD guard execution", result, checker.calls, estimator.model)
	}
	if backend.calls != 1 {
		t.Fatalf("backend calls = %d, want dispatched agent turn", backend.calls)
	}
}

func TestRunnerRunKillsSessionAtTokenCeilingWithoutLessonWrites(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		enabled  bool
		existing string
	}{
		{name: "disabled default absent"},
		{name: "disabled default existing", existing: "human-authored lesson\n"},
		{name: "enabled default existing", enabled: true, existing: "human-authored lesson\n"},
		{name: "enabled configured existing", path: "project-lessons.md", enabled: true, existing: "configured human-authored lesson\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workspacePath := t.TempDir()
			lessonPath := tt.path
			if lessonPath == "" {
				lessonPath = ".detent/lessons.md"
			}
			lessonPath = filepath.Join(workspacePath, lessonPath)
			if tt.existing != "" {
				if err := os.MkdirAll(filepath.Dir(lessonPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(lessonPath, []byte(tt.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			startedAt := time.Date(2026, 7, 2, 14, 0, 0, 0, time.UTC)
			workspaceBackend := &fakeWorkspaceBackend{
				info: workspace.Info{Path: workspacePath, Key: "issue-853", Branch: "detent/issue-853"},
			}
			agentBackend := &fakeCodexClient{
				updates: []AgentUpdate{
					{
						Type:     AgentUpdateTokenUsage,
						ThreadID: "thread-853",
						TurnID:   "turn-1",
						Tokens: AgentTokenUsage{
							InputTokens:  80,
							OutputTokens: 10,
							TotalTokens:  90,
						},
					},
					{
						Type:     AgentUpdateTokenUsage,
						ThreadID: "thread-853",
						TurnID:   "turn-1",
						Tokens: AgentTokenUsage{
							InputTokens:  100,
							OutputTokens: 20,
							TotalTokens:  120,
						},
					},
				},
			}
			sessionStore := &fakeSessionStore{sessionID: 853}
			clock := newFakeClock(
				startedAt,
				startedAt,
				startedAt.Add(time.Second),
				startedAt.Add(2*time.Second),
				startedAt.Add(3*time.Second),
			)

			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionTokens: 100,
							Lessons: config.Lessons{
								Path:       tt.path,
								Enabled:    tt.enabled,
								MaxEntries: 5,
							},
						},
					},
					Prompt: "Work on {{ issue.identifier }}",
				},
				Workspace:    workspaceBackend,
				AgentBackend: agentBackend,
				Store:        sessionStore,
				Now:          clock.Now,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			var usageUpdates []UsageUpdate
			result, err := runner.Run(context.Background(), RunRequest{
				Issue: connector.Issue{
					ID:         "issue-853",
					Identifier: "digitaldrywood/detent#853",
					Title:      "Per-session token ceiling",
				},
				StartedAt: startedAt,
				OnUsageUpdate: func(update UsageUpdate) error {
					usageUpdates = append(usageUpdates, update)
					return nil
				},
			})
			if err == nil {
				t.Fatal("Run() error = nil, want token ceiling error")
			}
			if !errors.Is(err, ErrSessionTokenCeilingExceeded) {
				t.Fatalf("Run() error = %v, want ErrSessionTokenCeilingExceeded", err)
			}
			var ceilingErr *SessionTokenCeilingError
			if !errors.As(err, &ceilingErr) {
				t.Fatalf("Run() error = %T, want SessionTokenCeilingError", err)
			}
			if ceilingErr.TotalTokens != 120 || ceilingErr.CeilingTokens != 100 || ceilingErr.Source != TokenCeilingSourceAbsolute {
				t.Fatalf("ceiling error = %#v, want total 120 ceiling 100 absolute source", ceilingErr)
			}
			if result.FinalState != FinalStateTokenCeilingExceeded {
				t.Fatalf("FinalState = %q, want %q", result.FinalState, FinalStateTokenCeilingExceeded)
			}
			if sessionStore.finished.FinalState != FinalStateTokenCeilingExceeded || sessionStore.finished.TotalTokens != 120 {
				t.Fatalf("SessionFinish = %#v, want token ceiling final state and 120 tokens", sessionStore.finished)
			}
			if sessionStore.usage.Outcome != FinalStateTokenCeilingExceeded || sessionStore.usage.TotalTokens != 120 {
				t.Fatalf("UsageEvent = %#v, want token ceiling outcome and 120 tokens", sessionStore.usage)
			}
			if sessionStore.phase.Status != FinalStateTokenCeilingExceeded || sessionStore.phase.TotalTokens != 120 {
				t.Fatalf("WorkflowPhaseEvent = %#v, want token ceiling status and 120 tokens", sessionStore.phase)
			}
			if len(usageUpdates) != 5 {
				t.Fatalf("usage update count = %d, want workspace start, dispatch baseline, configured identity, and 2 token updates", len(usageUpdates))
			}
			if got := usageUpdates[len(usageUpdates)-1].Tokens.TotalTokens; got != 120 {
				t.Fatalf("last live usage total tokens = %d, want ceiling-crossing 120", got)
			}

			lesson, err := os.ReadFile(lessonPath)
			if tt.existing == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("ReadFile(lessons) error = %v, want absent file", err)
				}
			} else if err != nil || string(lesson) != tt.existing {
				t.Fatalf("lesson = %q, error = %v; want unchanged %q", lesson, err, tt.existing)
			}
		})
	}
}

func TestRunnerRunRecordsBudgetProjectionWithoutStopping(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name             string
		estimateSessions int64
		wantFinalState   string
	}{
		{
			name:           "default estimate remains advisory",
			wantFinalState: FinalStateCompleted,
		},
		{
			name:             "historical estimate records overspend without stopping",
			estimateSessions: 5,
			wantFinalState:   FinalStateCompleted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			agentBackend := &fakeCodexClient{updates: []AgentUpdate{
				{
					Type:   AgentUpdateTokenUsage,
					Tokens: AgentTokenUsage{InputTokens: 5, TotalTokens: 5},
				},
				{
					Type:   AgentUpdateTokenUsage,
					Tokens: AgentTokenUsage{InputTokens: 11, TotalTokens: 11},
				},
			}}
			sessionStore := &fakeSessionStore{sessionID: 1943}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{Budget: config.Budget{BillingMode: config.BillingModeMetered}},
					Prompt: "Work on {{ issue.identifier }}",
				},
				Workspace: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: "issue-1943", Branch: "detent/issue-1943"},
				},
				AgentBackend: agentBackend,
				Store:        sessionStore,
				Pricing: budget.PricingTable{
					"gpt-budget": {USDPerInputToken: 0.01},
				},
				BudgetChecker: &fakeBudgetChecker{projection: &budget.Projection{
					Estimate: budget.TokenEstimate{InputTokens: 10, TotalTokens: 10, Sessions: tt.estimateSessions},
					CostUSD:  0.10,
				}},
				Now: newFakeClock(
					startedAt,
					startedAt.Add(time.Second),
					startedAt.Add(2*time.Second),
					startedAt.Add(3*time.Second),
					startedAt.Add(4*time.Second),
				).Now,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			result, err := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{
				ID:            "issue-1943",
				Identifier:    "digitaldrywood/detent#1943",
				ModelOverride: "gpt-budget",
			}})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result.FinalState != tt.wantFinalState {
				t.Fatalf("FinalState = %q, want %q", result.FinalState, tt.wantFinalState)
			}
			if agentBackend.calls != 1 {
				t.Fatalf("backend calls = %d, want one turn", agentBackend.calls)
			}
			if sessionStore.usage.CostUSD <= 0.10 || sessionStore.usage.ProjectedCostUSD == nil || *sessionStore.usage.ProjectedCostUSD != 0.10 {
				t.Fatalf("UsageEvent = %#v, want recorded projection and crossing cost", sessionStore.usage)
			}
			if sessionStore.usage.ProjectionOvershootUSD <= 0 {
				t.Fatalf("ProjectionOvershootUSD = %.6f, want recorded overshoot", sessionStore.usage.ProjectionOvershootUSD)
			}

		})
	}
}

func TestRunnerRunLeavesSessionTokenCeilingDisabledByDefault(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 7, 2, 14, 30, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-default", Branch: "detent/issue-default"},
	}
	contextWindow := int64(100)
	agentBackend := &fakeCodexClient{
		updates: []AgentUpdate{{
			Type:     AgentUpdateTokenUsage,
			ThreadID: "thread-default",
			TurnID:   "turn-1",
			Tokens: AgentTokenUsage{
				InputTokens:        1000000,
				OutputTokens:       250000,
				TotalTokens:        1250000,
				ModelContextWindow: &contextWindow,
			},
		}},
	}
	clock := newFakeClock(startedAt, startedAt.Add(time.Second), startedAt.Add(2*time.Second))

	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{}, Prompt: "Work"},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:         "issue-default",
			Identifier: "digitaldrywood/detent#854",
			Title:      "Default behavior",
		},
		StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if result.FinalState != FinalStateCompleted || result.Tokens.TotalTokens != 1250000 {
		t.Fatalf("Run() result = %#v, want completed with large token total", result)
	}
}

func TestRunnerRunSessionTokenOverrideBypassesLimit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		cfg   config.Agent
		issue connector.Issue
	}{
		{
			name: "label",
			cfg: config.Agent{
				MaxSessionTokens:             100,
				MaxSessionTokenOverrideLabel: "allow-large-session",
			},
			issue: connector.Issue{
				ID:         "issue-label",
				Identifier: "digitaldrywood/detent#855",
				Title:      "Large label session",
				Labels:     []string{"Allow-Large-Session"},
			},
		},
		{
			name: "field",
			cfg: config.Agent{
				MaxSessionTokens:             100,
				MaxSessionTokenOverrideField: "Token Override",
			},
			issue: connector.Issue{
				ID:         "issue-field",
				Identifier: "digitaldrywood/detent#856",
				Title:      "Large field session",
				Fields:     map[string]string{"Token Override": "true"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			startedAt := time.Date(2026, 7, 2, 15, 0, 0, 0, time.UTC)
			agentBackend := &fakeCodexClient{
				updates: []AgentUpdate{{
					Type:     AgentUpdateTokenUsage,
					ThreadID: "thread-override",
					TurnID:   "turn-1",
					Tokens: AgentTokenUsage{
						InputTokens:  100,
						OutputTokens: 20,
						TotalTokens:  120,
					},
				}},
			}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{Agent: tt.cfg},
					Prompt: "Work",
				},
				Workspace: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: tt.issue.ID, Branch: "detent/" + tt.issue.ID},
				},
				AgentBackend: agentBackend,
				Now:          newFakeClock(startedAt, startedAt.Add(time.Second), startedAt.Add(2*time.Second)).Now,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			result, err := runner.Run(context.Background(), RunRequest{Issue: tt.issue, StartedAt: startedAt})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if result.FinalState != FinalStateCompleted || result.Tokens.TotalTokens != 120 {
				t.Fatalf("Run() result = %#v, want completed with 120 tokens", result)
			}
		})
	}
}

func TestSessionTokenCeilingForUsageUsesTightestConfiguredLimit(t *testing.T) {
	t.Parallel()

	contextWindow := int64(1000)
	tests := []struct {
		name   string
		cfg    config.Agent
		tokens AgentTokenUsage
		want   sessionTokenCeiling
		ok     bool
	}{
		{
			name:   "disabled",
			cfg:    config.Agent{},
			tokens: AgentTokenUsage{TotalTokens: 1000000, ModelContextWindow: &contextWindow},
		},
		{
			name:   "absolute",
			cfg:    config.Agent{MaxSessionTokens: 5000},
			tokens: AgentTokenUsage{ModelContextWindow: &contextWindow},
			want:   sessionTokenCeiling{tokens: 5000, source: TokenCeilingSourceAbsolute},
			ok:     true,
		},
		{
			name:   "context multiplier",
			cfg:    config.Agent{MaxSessionContextMultiplier: 2.5},
			tokens: AgentTokenUsage{ModelContextWindow: &contextWindow},
			want: sessionTokenCeiling{
				tokens:             2500,
				source:             TokenCeilingSourceContextWindow,
				modelContextWindow: 1000,
				contextMultiplier:  2.5,
			},
			ok: true,
		},
		{
			name:   "tighter context multiplier",
			cfg:    config.Agent{MaxSessionTokens: 5000, MaxSessionContextMultiplier: 2},
			tokens: AgentTokenUsage{ModelContextWindow: &contextWindow},
			want: sessionTokenCeiling{
				tokens:             2000,
				source:             TokenCeilingSourceContextWindow,
				modelContextWindow: 1000,
				contextMultiplier:  2,
			},
			ok: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := sessionTokenCeilingForUsage(tt.cfg, tt.tokens)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("sessionTokenCeilingForUsage() = %#v, %v; want %#v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestSessionTokenCeilingUsesCumulativeSessionAndLastCallSemantics(t *testing.T) {
	t.Parallel()

	contextWindow := int64(100)
	tests := []struct {
		name         string
		cfg          config.Agent
		tokens       AgentTokenUsage
		wantSource   string
		wantObserved int64
		wantBreached bool
	}{
		{
			name:         "absolute ceiling uses cumulative session total",
			cfg:          config.Agent{MaxSessionTokens: 300},
			tokens:       AgentTokenUsage{TotalTokens: 340, Last: &AgentTokenCounts{TotalTokens: 150}, ModelContextWindow: &contextWindow},
			wantSource:   TokenCeilingSourceAbsolute,
			wantObserved: 340,
			wantBreached: true,
		},
		{
			name:         "context ceiling stays below on small last call",
			cfg:          config.Agent{MaxSessionContextMultiplier: 2},
			tokens:       AgentTokenUsage{TotalTokens: 340, Last: &AgentTokenCounts{TotalTokens: 150}, ModelContextWindow: &contextWindow},
			wantSource:   TokenCeilingSourceContextWindow,
			wantObserved: 150,
		},
		{
			name:         "context ceiling blocks large last call",
			cfg:          config.Agent{MaxSessionContextMultiplier: 2},
			tokens:       AgentTokenUsage{TotalTokens: 340, Last: &AgentTokenCounts{TotalTokens: 230}, ModelContextWindow: &contextWindow},
			wantSource:   TokenCeilingSourceContextWindow,
			wantObserved: 230,
			wantBreached: true,
		},
		{
			name:         "breached absolute ceiling wins over tighter unbreached context ceiling",
			cfg:          config.Agent{MaxSessionTokens: 300, MaxSessionContextMultiplier: 2},
			tokens:       AgentTokenUsage{TotalTokens: 340, Last: &AgentTokenCounts{TotalTokens: 150}, ModelContextWindow: &contextWindow},
			wantSource:   TokenCeilingSourceAbsolute,
			wantObserved: 340,
			wantBreached: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ceiling, ok := sessionTokenCeilingForUsage(tt.cfg, tt.tokens)
			if !ok {
				t.Fatal("sessionTokenCeilingForUsage() ok = false, want true")
			}
			observed := sessionTokenCeilingObservedTokens(ceiling, tt.tokens)
			if ceiling.source != tt.wantSource || observed != tt.wantObserved {
				t.Fatalf("ceiling = %#v observed = %d, want source %q observed %d", ceiling, observed, tt.wantSource, tt.wantObserved)
			}
			if breached := observed > ceiling.tokens; breached != tt.wantBreached {
				t.Fatalf("breached = %t, want %t", breached, tt.wantBreached)
			}
		})
	}
}

func TestRunnerFinishSessionWarnsOnImplausibleCompletedUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		finalState string
		runtime    float64
		output     int64
		wantWarn   bool
	}{
		{name: "long completed session with low output", finalState: FinalStateCompleted, runtime: 3600, output: 391, wantWarn: true},
		{name: "short completed session", finalState: FinalStateCompleted, runtime: 120, output: 391},
		{name: "long completed session at output threshold", finalState: FinalStateCompleted, runtime: 3600, output: implausibleUsageOutputTokens},
		{name: "failed session", finalState: FinalStateFailed, runtime: 3600, output: 391},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			sessionStore := &fakeSessionStore{sessionID: 1716}
			r := &Runner{
				projectID: "detent",
				store:     sessionStore,
				logger:    slog.New(slog.NewTextHandler(&logs, nil)),
			}
			startedAt := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
			err := r.finishSession(
				context.Background(),
				1716,
				true,
				88,
				connector.Issue{ID: "issue-1716", Identifier: "digitaldrywood/detent#1716"},
				startedAt,
				startedAt.Add(time.Duration(tt.runtime)*time.Second),
				RunResult{
					FinalState: tt.finalState,
					Tokens: TokenTotals{
						InputTokens:    113_000,
						OutputTokens:   tt.output,
						TotalTokens:    113_000 + tt.output,
						RuntimeSeconds: tt.runtime,
					},
				},
				"gpt-test",
				"codex",
				1,
				AgentTurnResult{ThreadID: "thread-1716", TurnID: "turn-1", SessionID: "thread-1716-turn-1"},
				0,
			)
			if err != nil {
				t.Fatalf("finishSession() error = %v", err)
			}
			gotWarn := strings.Contains(logs.String(), "worker_session_usage_implausible")
			if gotWarn != tt.wantWarn {
				t.Fatalf("warning present = %t, want %t\n%s", gotWarn, tt.wantWarn, logs.String())
			}
			if tt.wantWarn {
				for _, want := range []string{"runtime_seconds=3600", "turns=1", "output_tokens=391", "total_tokens=113391"} {
					if !strings.Contains(logs.String(), want) {
						t.Fatalf("warning missing %q:\n%s", want, logs.String())
					}
				}
			}
		})
	}
}

func TestRunnerFinishSessionRecordsBudgetProjectionOvershoot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		projectedCost  float64
		inputTokens    int64
		estimateSource budget.EstimateSource
		wantOvershoot  float64
		wantWarning    bool
	}{
		{name: "default projection overshoot remains observable", projectedCost: 0.10, inputTokens: 20, estimateSource: budget.EstimateSourceDefault, wantOvershoot: 0.10, wantWarning: true},
		{name: "historical projection stays below estimate", projectedCost: 0.25, inputTokens: 20, estimateSource: budget.EstimateSourceHistorical},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			sessionStore := &fakeSessionStore{sessionID: 1757}
			r := &Runner{
				projectID: "detent",
				store:     sessionStore,
				pricing: budget.PricingTable{
					"gpt-test": {USDPerInputToken: 0.01},
				},
				logger: slog.New(slog.NewTextHandler(&logs, nil)),
			}
			startedAt := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
			err := r.finishSession(
				context.Background(),
				1757,
				true,
				91,
				connector.Issue{ID: "issue-1757", Identifier: "digitaldrywood/detent#1757"},
				startedAt,
				startedAt.Add(time.Minute),
				RunResult{
					FinalState:       FinalStateCompleted,
					Tokens:           TokenTotals{InputTokens: tt.inputTokens, TotalTokens: tt.inputTokens, RuntimeSeconds: 60},
					budgetProjection: &dispatchBudgetProjection{CostUSD: tt.projectedCost, EstimateSource: tt.estimateSource},
				},
				"gpt-test",
				"codex",
				1,
				AgentTurnResult{},
				0,
			)
			if err != nil {
				t.Fatalf("finishSession() error = %v", err)
			}
			if sessionStore.usage.ProjectedCostUSD == nil || math.Abs(*sessionStore.usage.ProjectedCostUSD-tt.projectedCost) > 0.000001 {
				t.Fatalf("ProjectedCostUSD = %v, want %.2f", sessionStore.usage.ProjectedCostUSD, tt.projectedCost)
			}
			if math.Abs(sessionStore.usage.ProjectionOvershootUSD-tt.wantOvershoot) > 0.000001 {
				t.Fatalf("ProjectionOvershootUSD = %.6f, want %.6f", sessionStore.usage.ProjectionOvershootUSD, tt.wantOvershoot)
			}
			gotWarning := strings.Contains(logs.String(), "worker_budget_projection_overshoot")
			if gotWarning != tt.wantWarning {
				t.Fatalf("overshoot warning present = %t, want %t\n%s", gotWarning, tt.wantWarning, logs.String())
			}
			if tt.wantWarning {
				for _, want := range []string{"estimate_source=default", "projected_cost_usd=0.1", "actual_cost_usd=0.2", "projection_overshoot_usd=0.1"} {
					if !strings.Contains(logs.String(), want) {
						t.Fatalf("overshoot warning missing %q:\n%s", want, logs.String())
					}
				}
			}
		})
	}
}

func TestRunnerUsageCostUsesFallbackForUnknownModel(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	runner := &Runner{
		pricing: budget.PricingTable{},
		logger:  slog.New(slog.NewTextHandler(&logs, nil)),
	}

	cost := runner.usageCostUSD(" missing-model ", 10, 2, 5, "codex")
	if cost == 0 {
		t.Fatal("usageCostUSD() = 0, want fallback pricing")
	}
	if got := logs.String(); strings.Contains(got, "usage event model pricing not found") {
		t.Fatalf("log output = %q, want no unknown pricing warning", got)
	}
}

func TestRunnerUsageCostSkipsPricingWarningForEmptyModel(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	runner := &Runner{
		pricing: budget.PricingTable{},
		logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})),
	}

	cost := runner.usageCostUSD(" \t", 10, 2, 5, "claude_code")
	if cost == 0 {
		t.Fatal("usageCostUSD() = 0, want fallback pricing")
	}
	got := logs.String()
	if strings.Contains(got, "level=WARN") || strings.Contains(got, "usage event model pricing not found") {
		t.Fatalf("log output = %q, want no empty-model pricing warning", got)
	}
	if !strings.Contains(got, "usage event model unavailable; using fallback pricing") {
		t.Fatalf("log output = %q, want empty-model diagnostic", got)
	}
	if !strings.Contains(got, "backend_kind=claude_code") {
		t.Fatalf("log output = %q, want backend kind diagnostic", got)
	}
}

func TestRunnerUpdateWorkflowAppliesToFutureRuns(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"prompt", "workspace", "workspace failure", "in flight"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			initial := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "issue-41", Branch: "detent/issue-41"}}
			replacement := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "issue-42", Branch: "detent/issue-42"}}
			codexClient := &fakeCodexClient{}
			workflow := config.Workflow{Config: config.Config{Hooks: config.Hooks{AfterCreate: "hook A"}}, Prompt: "initial {{ issue.identifier }}"}
			deps := Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: initial, AgentBackend: codexClient}
			factoryErr := errors.New("workspace reload failed")
			if scenario != "prompt" {
				deps.WorkspaceFactory = func(cfg config.Config, current workspace.Backend) (workspace.Backend, error) {
					if cfg.Hooks.AfterCreate != "hook B" || current != initial {
						t.Fatalf("workspace factory inputs = %q, %v", cfg.Hooks.AfterCreate, current)
					}
					if scenario == "workspace failure" {
						return nil, factoryErr
					}
					return replacement, nil
				}
			}
			runner, err := NewRunner(deps)
			if err != nil {
				t.Fatal(err)
			}
			workflow.Prompt = "reloaded {{ issue.identifier }}"
			workflow.Config.Hooks.AfterCreate = "hook B"
			request := RunRequest{Issue: connector.Issue{ID: "issue-41", Identifier: "owner/repository#41", Title: "Reload workflow"}}
			if scenario == "in flight" {
				codexClient.updates = []AgentUpdate{{Type: AgentUpdateTurnStarted}}
				reloaded := false
				request.OnUsageUpdate = func(UsageUpdate) error {
					if !reloaded {
						reloaded = true
						return runner.UpdateWorkflowChecked(workflow)
					}
					return nil
				}
				if _, err := runner.Run(t.Context(), request); err != nil {
					t.Fatal(err)
				}
				if !reloaded || !initial.afterRun || replacement.afterRun || replacement.created {
					t.Fatal("reload did not preserve the active run's backend")
				}
				request.OnUsageUpdate = nil
			} else {
				apply, err := runner.PrepareWorkflowUpdate(workflow)
				if scenario == "workspace failure" {
					wantErr := factoryErr
					if !errors.Is(err, wantErr) || apply != nil {
						t.Fatalf("prepare = %v, want %v and no apply", err, wantErr)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if runner.workspaceSnapshot() != initial {
						t.Fatal("workspace changed before applying the prepared update")
					}
					apply()
				}
			}
			if _, err := runner.Run(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			wantBackend, wantPrompt := replacement, "reloaded owner/repository#41"
			switch scenario {
			case "prompt":
				wantBackend = initial
			case "workspace failure":
				wantBackend, wantPrompt = initial, "initial owner/repository#41"
			}
			if codexClient.request.Workspace != wantBackend.info.Path || !wantBackend.afterRun || !strings.Contains(codexClient.request.Prompt, wantPrompt) {
				t.Fatalf("future run = workspace %q, prompt %q", codexClient.request.Workspace, codexClient.request.Prompt)
			}
		})
	}
}

func TestRunnerUpdateWorkflowRefreshesBudgetGuards(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 2, 11, 0, 0, 0, time.UTC)
	workspaceBackend := &fakeWorkspaceBackend{
		info: workspace.Info{Path: t.TempDir(), Key: "issue-42", Branch: "detent/issue-42"},
	}
	agentBackend := &fakeCodexClient{}
	maxUSD := 2.0
	checker := &fakeBudgetChecker{
		refusal: budget.Refusal{
			Code:              budget.ReasonPerDayMaxUSD,
			Message:           "daily budget exceeded",
			Model:             "gpt-budget",
			CurrentSpendUSD:   1.90,
			ProjectedCostUSD:  0.20,
			ProjectedSpendUSD: 2.10,
			MaxUSD:            &maxUSD,
			RefusedAt:         now,
			CooldownUntil:     now.Add(time.Hour),
		},
	}
	estimator := &fakeDispatchEstimator{
		estimate: budget.TokenEstimate{
			InputTokens: 10,
			TotalTokens: 10,
			Sessions:    5,
		},
	}
	var guardCalls []bool
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow: config.Workflow{
			Config: config.Config{},
			Prompt: "initial {{ issue.identifier }}",
		},
		Workspace:    workspaceBackend,
		AgentBackend: agentBackend,
		BudgetGuardBuilder: func(cfg config.Budget) (BudgetChecker, DispatchEstimator, error) {
			guardCalls = append(guardCalls, cfg.Enabled)
			if !cfg.Enabled {
				return nil, nil, nil
			}
			return checker, estimator, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	enabled := config.Config{}
	enabled.Budget.Enabled = true
	enabled.Budget.BillingMode = config.BillingModeMetered
	runner.UpdateWorkflow(config.Workflow{
		Config: enabled,
		Prompt: "reloaded {{ issue.identifier }}",
	})

	result, err := runner.Run(context.Background(), RunRequest{
		Issue: connector.Issue{
			ID:            "issue-42",
			Identifier:    "digitaldrywood/detent#42",
			ModelOverride: "gpt-budget",
		},
		StartedAt: now,
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(guardCalls) != 2 || guardCalls[0] || !guardCalls[1] {
		t.Fatalf("budget guard builder calls = %v, want [false true]", guardCalls)
	}
	if result.BudgetRefusal == nil || result.BudgetRefusal.Code != string(budget.ReasonPerDayMaxUSD) {
		t.Fatalf("BudgetRefusal = %#v, want daily budget refusal", result.BudgetRefusal)
	}
	if checker.calls != 1 || checker.model != "gpt-budget" {
		t.Fatalf("budget checker calls/model = %d/%q, want 1/gpt-budget", checker.calls, checker.model)
	}
	if estimator.model != "gpt-budget" {
		t.Fatalf("estimator model = %q, want gpt-budget", estimator.model)
	}
	if agentBackend.calls != 0 {
		t.Fatalf("RunTurn calls = %d, want 0 after budget refusal", agentBackend.calls)
	}
}

func TestRunnerUpdateWorkflowAppliesReloadedDailyBudget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		initialCap         float64
		reloadedCap        float64
		wantInitialAllowed bool
		wantReloadAllowed  bool
	}{
		{
			name:               "increased cap unblocks next check",
			initialCap:         0.05,
			reloadedCap:        0.20,
			wantInitialAllowed: false,
			wantReloadAllowed:  true,
		},
		{
			name:               "decreased cap refuses next check",
			initialCap:         0.20,
			reloadedCap:        0.05,
			wantInitialAllowed: true,
			wantReloadAllowed:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pricing := budget.PricingTable{
				"gpt-test": {USDPerInputToken: 0.01},
			}
			spend := &fakeRunnerBudgetSpendStore{
				daily: store.TokenSpend{
					ByModel: []store.ModelTokenSpend{{Model: "gpt-test", InputTokens: 10}},
				},
			}
			workflowCfg := config.Config{}
			workflowCfg.Budget = config.Budget{Enabled: true, PerDayMaxUSD: tt.initialCap}
			runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{Config: workflowCfg},
				Workspace: &fakeWorkspaceBackend{
					info: workspace.Info{Path: t.TempDir(), Key: "budget-reload", Branch: "detent/budget-reload"},
				},
				AgentBackend: &fakeCodexClient{},
				BudgetGuardBuilder: func(cfg config.Budget) (BudgetChecker, DispatchEstimator, error) {
					return budget.NewChecker(budget.Config{
						Enabled:      cfg.Enabled,
						PerDayMaxUSD: cfg.PerDayMaxUSD,
					}, spend, pricing), nil, nil
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			assertBudgetDecision := func(wantAllowed bool) {
				t.Helper()
				_, _, checker, _ := runner.runtimeSnapshot()
				decision, err := checker.CheckDispatch(context.Background(), budget.DispatchRequest{
					Model:    "gpt-test",
					Now:      time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC),
					Estimate: budget.TokenEstimate{InputTokens: 1},
				})
				if err != nil {
					t.Fatalf("CheckDispatch() error = %v", err)
				}
				if decision.Allowed != wantAllowed {
					t.Fatalf("Decision.Allowed = %t, want %t", decision.Allowed, wantAllowed)
				}
			}

			assertBudgetDecision(tt.wantInitialAllowed)
			workflowCfg.Budget.PerDayMaxUSD = tt.reloadedCap
			runner.UpdateWorkflow(config.Workflow{Config: workflowCfg})
			assertBudgetDecision(tt.wantReloadAllowed)

			enforced, ok := runner.EnforcedBudget()
			if !ok || enforced.PerDayMaxUSD != tt.reloadedCap {
				t.Fatalf("EnforcedBudget() = %#v, %t, want per_day_max_usd %.2f", enforced, ok, tt.reloadedCap)
			}
			status, known, err := runner.DailyBudgetStatus(context.Background(), time.Date(2026, 7, 11, 15, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatalf("DailyBudgetStatus() error = %v", err)
			}
			if !known || !status.Active || status.CurrentSpendUSD != 0.10 || status.MaxUSD != tt.reloadedCap {
				t.Fatalf("DailyBudgetStatus() = %#v, %t, want live spend 0.10 and cap %.2f", status, known, tt.reloadedCap)
			}
		})
	}
}

func TestRunnerUpdateWorkflowReportsReloadedIssueBudget(t *testing.T) {
	t.Parallel()

	pricing := budget.PricingTable{"gpt-test": {USDPerInputToken: 0.01}}
	issue := connector.Issue{ID: "issue-held", Identifier: "digitaldrywood/detent#1251"}
	spend := &fakeRunnerBudgetSpendStore{issue: store.TokenSpend{
		ByModel: []store.ModelTokenSpend{{Model: "gpt-test", InputTokens: 125}},
	}}
	workflowCfg := config.Config{}
	workflowCfg.Budget = config.Budget{Enabled: true, PerIssueMaxUSD: 1}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: workflowCfg},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "budget-reload", Branch: "detent/budget-reload"}},
		AgentBackend: &fakeCodexClient{},
		BudgetGuardBuilder: func(cfg config.Budget) (BudgetChecker, DispatchEstimator, error) {
			if !cfg.Enabled {
				return nil, nil, nil
			}
			return budget.NewChecker(budget.Config{
				Enabled:        cfg.Enabled,
				PerIssueMaxUSD: cfg.PerIssueMaxUSD,
			}, spend, pricing), nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	assertStatus := func(want IssueBudgetStatus) {
		t.Helper()
		got, known, err := runner.IssueBudgetStatus(context.Background(), issue)
		if err != nil {
			t.Fatalf("IssueBudgetStatus() error = %v", err)
		}
		if !known || got != want {
			t.Fatalf("IssueBudgetStatus() = %#v, %t, want %#v, true", got, known, want)
		}
	}

	assertStatus(IssueBudgetStatus{Active: true, CurrentSpendUSD: 1.25, MaxUSD: 1})
	workflowCfg.Budget.PerIssueMaxUSD = 2
	runner.UpdateWorkflow(config.Workflow{Config: workflowCfg})
	assertStatus(IssueBudgetStatus{Active: true, CurrentSpendUSD: 1.25, MaxUSD: 2})
	workflowCfg.Budget.PerIssueMaxUSD = 0
	runner.UpdateWorkflow(config.Workflow{Config: workflowCfg})
	assertStatus(IssueBudgetStatus{})
	workflowCfg.Budget.Enabled = false
	runner.UpdateWorkflow(config.Workflow{Config: workflowCfg})
	assertStatus(IssueBudgetStatus{})
}
