package runner

import (
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestConfiguredBoardIdentity(t *testing.T) {
	for _, tt := range []struct{ name, routeModel, description, model, effort, role, validatorModel string }{
		{name: "explicit plan stage", role: RolePlan, model: "plan-model", effort: "low"},
		{name: "explicit validator stage", role: RoleValidator, model: "validator-model", effort: "medium"},
		{name: "validator model override", role: RoleValidator, validatorModel: "override-model", model: "override-model", effort: "medium"},
		{name: "explicit rework", role: RoleRework, model: "fleet-model", effort: "low"},
		{name: "fleet default", model: "fleet-model", effort: "low"},
		{name: "route", routeModel: "route-model", model: "route-model", effort: "low"},
		{name: "issue effort respects policy ceiling", description: "```detent-agent\nschema: 1\neffort: medium\n```", model: "fleet-model", effort: "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.Backends = []config.AgentBackend{{ID: "codex", Kind: config.AgentBackendCodex}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "codex", Default: true, Model: tt.routeModel}}
			cfg.Agents.ModelSelection = config.ModelSelection{Enabled: new(true), BackendKinds: &[]string{config.AgentBackendCodex}, DefaultLevel: new("normal"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Model: new("fleet-model"), Effort: new("low")}}}
			cfg.Agents.ModelSelection.Stages = map[string]config.ModelSelectionStage{RolePlan: {Model: new("plan-model"), Effort: new("low")}, RoleValidator: {Model: new("validator-model"), Effort: new("medium")}}
			cfg.Gate.Validator = gate.ValidatorConfig{Model: tt.validatorModel}
			resolver, err := NewBoardIdentityResolver(cfg, selector.Context{})
			if err != nil {
				t.Fatal(err)
			}
			issue := connector.Issue{Description: tt.description}
			got, err := resolver.Identity(issue)
			if tt.role != "" {
				got, err = resolver.IdentityForRole(issue, tt.role)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Model() != tt.model || got.ReasoningEffort.Value != tt.effort {
				t.Fatalf("identity = %+v, want %s/%s", got, tt.model, tt.effort)
			}
			if got.ObservedAt != nil {
				t.Fatal("preview must not claim an attempt observation")
			}
		})
	}
}

func TestBoardIdentitySelectionActivation(t *testing.T) {
	for _, tt := range []struct {
		name, kind, routeModel, body, model, effort string
		disabled                                    bool
		kinds                                       *[]string
	}{
		{name: "disabled policy", kind: config.AgentBackendCodex, disabled: true, routeModel: "route-model", model: "route-model", effort: "medium"},
		{name: "excluded backend", kind: config.AgentBackendClaudeCode, routeModel: "claude-model", model: "claude-model", effort: "medium"},
		{name: "empty eligible backends", kind: config.AgentBackendCodex, kinds: &[]string{}, routeModel: "route-model", model: "route-model", effort: "medium"},
		{name: "disabled issue override", kind: config.AgentBackendCodex, disabled: true, body: "model: issue-model\neffort: high", model: "issue-model", effort: "high"},
		{name: "unknown backend default", kind: config.AgentBackendClaudeCode, effort: "medium"},
		{name: "active policy", kind: config.AgentBackendCodex, model: "fleet-model", effort: "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agent.Effort.Code = "medium"
			cfg.Agents.Backends = []config.AgentBackend{{ID: "backend", Kind: tt.kind}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "backend", Default: true, Model: tt.routeModel}}
			if tt.kinds == nil {
				tt.kinds = &[]string{config.AgentBackendCodex}
			}
			cfg.Agents.ModelSelection = config.ModelSelection{Enabled: new(!tt.disabled), BackendKinds: tt.kinds, DefaultLevel: new("normal"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Model: new("fleet-model"), Effort: new("low")}}}
			resolver, err := NewBoardIdentityResolver(cfg, selector.Context{})
			if err != nil {
				t.Fatal(err)
			}
			issue := connector.Issue{}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			got, err := resolver.Identity(issue)
			if err != nil {
				t.Fatal(err)
			}
			if got.Model() != tt.model || got.ReasoningEffort.Value != tt.effort {
				t.Fatalf("identity = %+v, want %s/%s", got, tt.model, tt.effort)
			}
		})
	}
}

func TestBoardIdentityPlanRole(t *testing.T) {
	for _, tt := range []struct {
		name, state, model, effort string
		enabled, planRoute         bool
	}{
		{"planning enabled uses code role", "Todo", "code-model", "low", true, true},
		{"normalized todo uses code role", "  tOdO ", "code-model", "low", true, true},
		{"planning disabled", "Todo", "code-model", "low", false, true},
		{"already implementing", "In Progress", "code-model", "low", true, true},
		{"plan route fallback", "Todo", "code-model", "low", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Plan.Enabled = tt.enabled
			cfg.Agents.ModelSelection = config.ModelSelection{Enabled: new(true), BackendKinds: &[]string{config.AgentBackendCodex}, DefaultLevel: new("normal"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("high")}}, Stages: map[string]config.ModelSelectionStage{"plan": {Effort: new("high")}, "code": {Effort: new("low")}}}
			cfg.Agents.Backends = []config.AgentBackend{{ID: "codex", Kind: config.AgentBackendCodex}}
			cfg.Agents.Routes = []config.AgentRoute{{Name: "code", Backend: "codex", Default: true, Model: "code-model"}}
			if tt.planRoute {
				cfg.Agents.Routes = append(cfg.Agents.Routes, config.AgentRoute{Name: "plan", Role: RolePlan, Backend: "codex", Default: true, Model: "plan-model"})
			}
			resolver, err := NewBoardIdentityResolver(cfg, selector.Context{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := resolver.Identity(connector.Issue{State: tt.state})
			if err != nil {
				t.Fatal(err)
			}
			if got.Model() != tt.model || got.ReasoningEffort.Value != tt.effort {
				t.Fatalf("identity = %+v, want %s/%s", got, tt.model, tt.effort)
			}
		})
	}
}

func TestBoardIdentityDispatchParity(t *testing.T) {
	t.Parallel()
	newFixture := func(t *testing.T, cfg config.Config) (*BoardIdentityResolver, *Runner, []providercapacity.Report) {
		t.Helper()
		resolver, err := NewBoardIdentityResolver(cfg, selector.Context{})
		if err != nil {
			t.Fatal(err)
		}
		staticBackends := make(map[string]AgentBackend, len(cfg.Agents.Backends))
		reports := make([]providercapacity.Report, 0, len(cfg.Agents.Backends))
		for _, backend := range cfg.Agents.Backends {
			staticBackends[backend.ID] = nonCatalogAgentBackend{}
			reports = append(reports, providercapacity.Report{Backend: backend.ID, Models: []string{"provider_default"}})
		}
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow:      config.Workflow{Config: cfg},
			Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackends: staticBackends,
		})
		if err != nil {
			t.Fatal(err)
		}
		return resolver, r, reports
	}

	t.Run("explicit cross-model stages", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
			{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
		}
		selection := config.SolFirstModelSelection()
		selection.Enabled = new(true)
		selection.Stages = map[string]config.ModelSelectionStage{
			RoleCode:          {Backend: new("antigravity"), Model: new("gemini-4-neon-medium"), Effort: new("medium"), IssueComplexity: new(false)},
			RoleRework:        {Backend: new("antigravity"), Model: new("gemini-4-neon-medium"), Effort: new("medium"), IssueComplexity: new(false)},
			RoleMerge:         {Backend: new("antigravity"), Model: new("gemini-4-neon-medium"), Effort: new("medium"), IssueComplexity: new(false)},
			RolePlan:          {Backend: new("claude_code"), Model: new("claude-fable-5-2"), Effort: new("high"), IssueComplexity: new(false)},
			RoleReview:        {Backend: new("claude_code"), Model: new("claude-fable-5-2"), Effort: new("high"), IssueComplexity: new(false)},
			RoleValidator:     {Backend: new("claude_code"), Model: new("claude-fable-5-2"), Effort: new("high"), IssueComplexity: new(false)},
			RoleSecurityAudit: {Backend: new("claude_code"), Model: new("claude-fable-5-2"), Effort: new("high"), IssueComplexity: new(false)},
			RoleRoutine:       {Backend: new("claude_code"), Model: new("claude-fable-5-2"), Effort: new("medium"), IssueComplexity: new(false)},
		}
		cfg.Agents.ModelSelection = selection
		resolver, r, reports := newFixture(t, cfg)
		_, rt, _, _ := r.runtimeSnapshot()

		for _, tt := range []struct {
			role, mode, state, wantBackend, wantModel, wantEffort string
		}{
			{role: RoleCode, mode: RunModeImplement, state: "Todo", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantEffort: "medium"},
			{role: RoleRework, mode: RunModeImplement, state: "Rework", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantEffort: "medium"},
			{role: RoleMerge, mode: RunModeMerge, state: "Merging", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantEffort: "medium"},
			{role: RolePlan, mode: RunModePlan, state: "Todo", wantBackend: "claude", wantModel: "claude-fable-5-2", wantEffort: "high"},
			{role: RoleReview, wantBackend: "claude", wantModel: "claude-fable-5-2", wantEffort: "high"},
			{role: RoleValidator, wantBackend: "claude", wantModel: "claude-fable-5-2", wantEffort: "high"},
			{role: RoleSecurityAudit, wantBackend: "claude", wantModel: "claude-fable-5-2", wantEffort: "high"},
			{role: RoleRoutine, mode: RunModeRoutine, state: "Todo", wantBackend: "claude", wantModel: "claude-fable-5-2", wantEffort: "medium"},
		} {
			t.Run(tt.role, func(t *testing.T) {
				issue := connector.Issue{State: tt.state}
				boardID, err := resolver.IdentityForRole(issue, tt.role)
				if err != nil {
					t.Fatalf("IdentityForRole(%s) error = %v", tt.role, err)
				}
				sel, _, _, err := agentselect.SelectBackendForRole(rt.backendSet(), issue, selector.Context{}, tt.role)
				if err != nil {
					t.Fatalf("SelectBackendForRole(%s) error = %v", tt.role, err)
				}
				if boardID.BackendID != tt.wantBackend || sel.BackendID != tt.wantBackend {
					t.Fatalf("backend mismatch for %s: board=%q select=%q want=%q", tt.role, boardID.BackendID, sel.BackendID, tt.wantBackend)
				}
				if boardID.Model() != tt.wantModel || boardID.ReasoningEffort.Value != tt.wantEffort {
					t.Fatalf("IdentityForRole(%s) = %s/%s, want %s/%s", tt.role, boardID.Model(), boardID.ReasoningEffort.Value, tt.wantModel, tt.wantEffort)
				}
				if tt.mode != "" {
					capReq, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: issue, Mode: tt.mode, ProviderReports: reports})
					if err != nil {
						t.Fatalf("DispatchCapacity(%s) error = %v", tt.role, err)
					}
					if capReq.Backend != boardID.BackendID || capReq.Model != boardID.Model() {
						t.Fatalf("parity mismatch for %s: capacity=%+v board=%s/%s", tt.role, capReq, boardID.BackendID, boardID.Model())
					}
				}
			})
		}

		triageIssue := connector.Issue{State: "Todo"}
		triageBoard, err := resolver.IdentityForMode(triageIssue, RunModeTriage)
		if err != nil {
			t.Fatalf("IdentityForMode(triage) error = %v", err)
		}
		triageCap, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: triageIssue, Mode: RunModeTriage, ProviderReports: reports})
		if err != nil {
			t.Fatalf("DispatchCapacity(triage) error = %v", err)
		}
		if triageBoard.Role != triageCap.Role || triageBoard.BackendID != triageCap.Backend || triageBoard.Model() != triageCap.Model {
			t.Fatalf("triage parity mismatch: board=%+v capacity=%+v", triageBoard, triageCap)
		}
	})

	t.Run("unstaged rework and merge inherit stages.code.backend while read-only roles fall back", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
			{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
		}
		selection := config.SolFirstModelSelection()
		selection.Enabled = new(true)
		selection.Stages = map[string]config.ModelSelectionStage{
			RoleCode: {Backend: new("antigravity"), Model: new("gemini-4-neon-medium"), Effort: new("medium"), IssueComplexity: new(false)},
		}
		cfg.Agents.ModelSelection = selection
		resolver, r, reports := newFixture(t, cfg)
		_, rt, _, _ := r.runtimeSnapshot()

		for _, tt := range []struct {
			role, mode, state, wantBackend string
		}{
			{role: RoleCode, mode: RunModeImplement, state: "Todo", wantBackend: "antigravity"},
			{role: RoleRework, mode: RunModeImplement, state: "Rework", wantBackend: "antigravity"},
			{role: RoleMerge, mode: RunModeMerge, state: "Merging", wantBackend: "antigravity"},
			{role: RolePlan, mode: RunModePlan, state: "Todo", wantBackend: "claude"},
			{role: RoleReview, wantBackend: "claude"},
			{role: RoleValidator, wantBackend: "claude"},
			{role: RoleSecurityAudit, wantBackend: "claude"},
			{role: RoleRoutine, mode: RunModeRoutine, state: "Todo", wantBackend: "claude"},
		} {
			t.Run(tt.role, func(t *testing.T) {
				issue := connector.Issue{State: tt.state}
				boardID, err := resolver.IdentityForRole(issue, tt.role)
				if err != nil {
					t.Fatalf("IdentityForRole(%s) error = %v", tt.role, err)
				}
				sel, _, _, err := agentselect.SelectBackendForRole(rt.backendSet(), issue, selector.Context{}, tt.role)
				if err != nil {
					t.Fatalf("SelectBackendForRole(%s) error = %v", tt.role, err)
				}
				if boardID.BackendID != tt.wantBackend || sel.BackendID != tt.wantBackend {
					t.Fatalf("backend mismatch for %s: board=%q select=%q want=%q", tt.role, boardID.BackendID, sel.BackendID, tt.wantBackend)
				}
				if tt.mode != "" {
					capReq, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: issue, Mode: tt.mode, ProviderReports: reports})
					if err != nil {
						t.Fatalf("DispatchCapacity(%s) error = %v", tt.role, err)
					}
					if capReq.Backend != boardID.BackendID {
						t.Fatalf("parity mismatch for %s: capacity=%q board=%q", tt.role, capReq.Backend, boardID.BackendID)
					}
				}
			})
		}
	})

	t.Run("disabled model_selection falls back for read-only roles and inherits default code route for rework and merge", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
			{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
		}
		cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "antigravity", Model: "gemini-4-neon-medium", Default: true}}
		cfg.Agents.ModelSelection = config.ModelSelection{Enabled: new(false)}
		resolver, r, reports := newFixture(t, cfg)
		reports[0].Models = []string{"gemini-4-neon-medium", "provider_default"}
		_, rt, _, _ := r.runtimeSnapshot()

		for _, tt := range []struct {
			role, mode, state, wantBackend, wantModel, wantCapacityModel string
		}{
			{role: RoleCode, mode: RunModeImplement, state: "Todo", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantCapacityModel: "gemini-4-neon-medium"},
			{role: RoleRework, mode: RunModeImplement, state: "Rework", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantCapacityModel: "gemini-4-neon-medium"},
			{role: RoleMerge, mode: RunModeMerge, state: "Merging", wantBackend: "antigravity", wantModel: "gemini-4-neon-medium", wantCapacityModel: "gemini-4-neon-medium"},
			{role: RolePlan, mode: RunModePlan, state: "Todo", wantBackend: "claude", wantModel: "", wantCapacityModel: "provider_default"},
			{role: RoleReview, wantBackend: "claude", wantModel: ""},
			{role: RoleValidator, wantBackend: "claude", wantModel: ""},
			{role: RoleSecurityAudit, wantBackend: "claude", wantModel: ""},
			{role: RoleRoutine, mode: RunModeRoutine, state: "Todo", wantBackend: "claude", wantModel: "", wantCapacityModel: "provider_default"},
		} {
			t.Run(tt.role, func(t *testing.T) {
				issue := connector.Issue{State: tt.state}
				boardID, err := resolver.IdentityForRole(issue, tt.role)
				if err != nil {
					t.Fatalf("IdentityForRole(%s) error = %v", tt.role, err)
				}
				sel, _, _, err := agentselect.SelectBackendForRole(rt.backendSet(), issue, selector.Context{}, tt.role)
				if err != nil {
					t.Fatalf("SelectBackendForRole(%s) error = %v", tt.role, err)
				}
				if boardID.BackendID != tt.wantBackend || sel.BackendID != tt.wantBackend {
					t.Fatalf("backend mismatch for %s: board=%q select=%q want=%q", tt.role, boardID.BackendID, sel.BackendID, tt.wantBackend)
				}
				if boardID.Model() != tt.wantModel {
					t.Fatalf("IdentityForRole(%s) model = %q, want %q", tt.role, boardID.Model(), tt.wantModel)
				}
				if tt.mode != "" {
					capReq, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: issue, Mode: tt.mode, ProviderReports: reports})
					if err != nil {
						t.Fatalf("DispatchCapacity(%s) error = %v", tt.role, err)
					}
					if capReq.Backend != boardID.BackendID || capReq.Model != tt.wantCapacityModel {
						t.Fatalf("parity mismatch for %s: capacity=%+v board=%s/%q", tt.role, capReq, boardID.BackendID, boardID.Model())
					}
				}
			})
		}
	})

	t.Run("hub preview resolves stage backend without local backend list", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, stageBackend, stageModel, wantID, wantKind string
		}{
			{name: "claude stage backend", stageBackend: "claude", stageModel: "claude-sonnet-4-6", wantID: "claude", wantKind: config.AgentBackendClaudeCode},
			{name: "antigravity stage backend", stageBackend: "antigravity", stageModel: "gemini-4-neon-medium", wantID: "antigravity", wantKind: config.AgentBackendAntigravity},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				cfg := config.Default()
				cfg.Agents.ModelSelection = config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						RoleCode: {Backend: new(tt.stageBackend), Model: new(tt.stageModel)},
					},
				}
				resolver, err := NewBoardIdentityResolver(cfg, selector.Context{})
				if err != nil {
					t.Fatal(err)
				}
				got, err := resolver.Identity(connector.Issue{State: "Todo"})
				if err != nil {
					t.Fatal(err)
				}
				if got.BackendID != tt.wantID || got.BackendKind != tt.wantKind || got.Model() != tt.stageModel {
					t.Fatalf("identity = %+v, want %s (%s) / %s", got, tt.wantID, tt.wantKind, tt.stageModel)
				}
			})
		}
	})
}
