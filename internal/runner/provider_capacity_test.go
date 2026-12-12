package runner

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestDispatchCapacityPreservesRouting(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, state, mode, body, modelOverride, routeModel, wantModel, wantRole string
		landingHead                                                             string
		catalogErr                                                              error
		missing                                                                 bool
	}{
		{name: "absent backend", missing: true},
		{name: "configured model", routeModel: "sol", wantModel: "sol", wantRole: RoleCode},
		{name: "issue field", modelOverride: "astra", wantModel: "astra", wantRole: RoleCode},
		{name: "route precedes field", modelOverride: "astra", routeModel: "sol", wantModel: "sol", wantRole: RoleCode},
		{name: "explicit body model", routeModel: "sol", body: "```detent-agent\nschema: 1\nmodel: astra\neffort: high\n```", wantModel: "astra", wantRole: RoleCode},
		{name: "effort does not upgrade", routeModel: "sol", body: "```detent-agent\nschema: 1\neffort: xhigh\n```", wantModel: "sol", wantRole: RoleCode},
		{name: "retired override retains configured fallback", routeModel: "sol", body: "```detent-agent\nschema: 1\nmodel: retired\n```", wantModel: "sol", wantRole: RoleCode},
		{name: "catalog failure cannot affect dispatch", routeModel: "sol", body: "```detent-agent\nschema: 1\nmodel: astra\n```", catalogErr: errors.New("offline"), wantModel: "astra", wantRole: RoleCode},
		{name: "provider default remains explicit", wantModel: "provider_default", wantRole: RoleCode},
		{name: "plan role", mode: RunModePlan, routeModel: "sol", wantModel: "plan-model", wantRole: RolePlan},
		{name: "reviewed head reserves merge role in progress", state: "In Progress", mode: RunModeMerge, landingHead: strings.Repeat("a", 40), routeModel: "sol", wantModel: "sol", wantRole: RoleMerge},
		{name: "merge role fallback", state: "Merging", routeModel: "sol", wantModel: "sol", wantRole: RoleMerge},
		{name: "rework role", state: "Rework", routeModel: "sol", wantModel: "sol", wantRole: RoleRework},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := &catalogAgentBackend{models: []AgentModel{{ID: "sol", Model: "sol", SupportedReasoningEfforts: []string{"high", "xhigh"}}, {ID: "astra", Model: "astra", SupportedReasoningEfforts: []string{"high"}}, {ID: "retired", Model: "retired", Upgrade: "astra"}}, err: test.catalogErr}
			router, err := NewRouter([]Route{{BackendID: "code", Default: true, Model: test.routeModel}, {BackendID: "plan", Role: RolePlan, Default: true, Model: "plan-model"}})
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{agentRuntime: agentRuntime{router: router, backends: map[string]AgentBackend{"code": backend, "plan": backend}, backendConfigs: map[string]config.AgentBackend{"code": {ID: "code"}, "plan": {ID: "plan"}}}}
			issue := connector.Issue{State: test.state, Description: test.body, ModelOverride: test.modelOverride, NativeLandingHeadSHA: test.landingHead}
			reports := []providercapacity.Report{{Backend: "code", Models: []string{"sol", "astra"}}, {Backend: "plan", Models: []string{"plan-model"}}}
			if test.missing {
				reports = nil
			}
			result, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: issue, Mode: test.mode, SelectorContext: selector.Context{}, ProviderReports: reports})
			if test.missing {
				if err == nil {
					t.Fatal("absent backend remained eligible")
				}
				return
			}
			if err != nil || result.Role != test.wantRole || result.Model != test.wantModel {
				t.Fatalf("requirement = %+v, %v", result, err)
			}
			if issue.ModelOverride != test.modelOverride || issue.Description != test.body {
				t.Fatal("capacity selection mutated issue policy")
			}
		})
	}
}

func TestDispatchCapacityMissingRoute(t *testing.T) {
	t.Parallel()
	r := &Runner{}
	if _, err := r.DispatchCapacity(t.Context(), RunRequest{}); !errors.Is(err, ErrMissingAgentRoutes) {
		t.Fatal(err)
	}
}

func TestDispatchCapacityDoesNotLaunchWorkspaceDependentBackend(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, body, unavailable string }{
		{"explicit model", "```detent-agent\nschema: 1\nmodel: gpt-5.6-sol\n```", "fallback"},
		{"automatic fail policy", "", "fail"},
		{"automatic fallback policy", "", "fallback"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := &workspaceDependentCatalogBackend{turnErr: errors.New("test turn reached")}
			cfg := config.Default()
			cfg.Agents.ModelSelection.Preset = new("sol_first")
			cfg.Agents.ModelSelection.Unavailable = &test.unavailable
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, AgentBackend: backend})
			if err != nil {
				t.Fatal(err)
			}
			req := RunRequest{Issue: connector.Issue{ID: "issue-2561", Identifier: "detent#2561", Description: test.body}, ProviderReports: []providercapacity.Report{{Backend: "codex", Models: []string{"gpt-5.6-sol"}}}}
			result, err := r.DispatchCapacity(t.Context(), req)
			if err != nil || result.Model != "gpt-5.6-sol" {
				t.Fatalf("dispatch = %+v, %v", result, err)
			}
			if backend.calls != 0 {
				t.Fatalf("dispatch launched %d workspace-dependent catalog probes", backend.calls)
			}
			if _, err := r.Run(t.Context(), req); !errors.Is(err, backend.turnErr) {
				t.Fatalf("attempt did not reach the turn: %v", err)
			}
			if backend.calls != 1 || backend.process.Workspace == "" || backend.process.Environment.Variables["DETENT_ISSUE_ID"] != req.Issue.ID || backend.process.Environment.Variables["DETENT_ISSUE_IDENTIFIER"] != req.Issue.Identifier {
				t.Fatalf("attempt catalog context = %+v, calls=%d", backend.process, backend.calls)
			}
		})
	}
}

type workspaceDependentCatalogBackend struct {
	catalogAgentBackend
	calls   int
	process AgentProcessRequest
	turnErr error
}

func (b *workspaceDependentCatalogBackend) ListModels(_ context.Context, process AgentProcessRequest) ([]AgentModel, error) {
	b.calls++
	b.process = process
	if process.Workspace == "" || process.Environment.Variables["DETENT_WORKSPACE"] != process.Workspace {
		return nil, errors.New("wrapper requires attempt workspace")
	}
	return selectionCatalog(), nil
}

func TestDispatchCapacityMatchesAttemptModelScope(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		automatic         bool
		body, base, label string
	}{
		{name: "automatic fallback", automatic: true, label: "complexity:complex"},
		{name: "automatic unknown model", automatic: true, body: "```detent-agent\nschema: 1\nmodel: absent\n```"},
		{name: "automatic unknown role and global models", automatic: true, body: "```detent-agent\nschema: 1\nmodel: absent\ncode:\n  model: missing\n```"},
		{name: "automatic model outside report", automatic: true, body: "```detent-agent\nschema: 1\nmodel: gpt-6-astra\n```"},
		{name: "legacy override outside report", base: "gpt-5.6-sol", body: "```detent-agent\nschema: 1\nmodel: gpt-6-astra\n```"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection.Enabled = new(test.automatic)
			if test.automatic {
				cfg.Agents.ModelSelection.Preset = new("sol_first")
			}
			backend := &catalogAgentBackend{models: selectionCatalog()}
			router, err := NewRouter([]Route{{BackendID: "codex", Default: true, Model: test.base}})
			if err != nil {
				t.Fatal(err)
			}
			backendConfig := config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}
			r := &Runner{workflow: config.Workflow{Config: cfg}, agentRuntime: agentRuntime{router: router, backends: map[string]AgentBackend{"codex": backend}, backendConfigs: map[string]config.AgentBackend{"codex": backendConfig}}}
			report := providercapacity.Report{Backend: "codex", Models: []string{"gpt-5.6-sol"}}
			req := RunRequest{Issue: connector.Issue{Description: test.body, Labels: []string{test.label}}, ProviderReports: []providercapacity.Report{report}}
			capacity, err := r.DispatchCapacity(t.Context(), req)
			if err != nil || capacity.Model != "gpt-5.6-sol" {
				t.Fatalf("dispatch = %+v, %v", capacity, err)
			}
			if backend.calls != 0 {
				t.Fatal("dispatch launched catalog")
			}
			req.Execution = &capacityTestExecution{reservation: &providercapacity.Reservation{Requirement: capacity, Report: report}}
			selected := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: req.selectionRequest(), Process: AgentProcessRequest{Workspace: t.TempDir()}, BaseModel: test.base, Role: RoleCode, Config: cfg, BackendConfig: backendConfig, Backend: backend, CacheAttempt: true})
			if selected.Err != nil || selected.Model != capacity.Model {
				t.Fatalf("attempt = %+v, reservation = %+v", selected, capacity)
			}
			if !reflect.DeepEqual(backend.models, selectionCatalog()) {
				t.Fatal("selection changed shared backend catalog")
			}
		})
	}
}

func TestNativeCheckpointProviderReservation(t *testing.T) {
	const normal, complex, previous = "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.1-sol"
	for _, test := range []struct {
		name, checkpointModel, label, want string
		claimedLane, workerLane            string
		resume                             bool
	}{
		{name: "fresh", want: normal},
		{name: "rework lease retried in progress", claimedLane: "Rework", workerLane: "In Progress", want: normal},
		{name: "pre-upgrade checkpoint", checkpointModel: previous, want: normal},
		{name: "complex issue with pre-upgrade checkpoint", checkpointModel: previous, label: "complexity:complex", want: complex},
		{name: "authorized checkpoint", checkpointModel: normal, want: normal, resume: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.Config{Policy: runnerTestPolicy()}
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new(normal), ComplexModel: new(complex)}
			owner := newNativeSessionOwner(cfg.Policy)
			local := workspace.RecoveryState{HeadSHA: "head", WorkspaceFingerprint: "digest"}
			work := &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}, recoveryStates: []workspace.RecoveryState{local}}
			agent := &fakeCodexClient{err: errors.New("provider reached")}
			report := providercapacity.Report{Backend: "codex", Models: []string{normal, complex, previous}}
			for _, model := range report.Models {
				agent.models = append(agent.models, AgentModel{ID: model, Model: model, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh"}})
			}
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Store: owner.client("current"), ProjectID: "example", Workflow: config.Workflow{Config: cfg}, Workspace: work, AgentBackend: agent})
			if err != nil {
				t.Fatal(err)
			}
			req := RunRequest{ProjectID: "example", Issue: connector.Issue{ID: "work", State: "In Progress", Labels: []string{test.label}}, Policy: cfg.Policy, Mode: RunModeImplement, ProviderReports: []providercapacity.Report{report}}
			wantRole := RoleCode
			if test.claimedLane != "" {
				req.Issue.State = test.claimedLane
				wantRole = RoleRework
			}
			reserved, err := r.DispatchCapacity(t.Context(), req)
			if err != nil || reserved != (providercapacity.Requirement{Role: wantRole, Backend: "codex", Model: test.want}) {
				t.Fatalf("preview = %+v, %v", reserved, err)
			}
			execution := &testExecution{recovery: tracker.NativeRecovery{Lease: tracker.NativeLease{MachineID: "machine"}}}
			if model := test.checkpointModel; model != "" {
				now := time.Now()
				effort := "medium"
				identity := agentidentity.Configured("codex", "codex", "default", RoleCode, model, "", effort, "", now)
				owner.seed("previous", store.SessionStart{RequestedModel: model, AgentBackendID: "codex", AgentBackendKind: "codex", AgentRole: RoleCode, RuntimeIdentity: identity}, AgentResume{ThreadID: "thread"}, store.SessionFinish{FinalState: "failed"})
				checkpoint := executionCheckpoint(&local)
				checkpoint.Resume = "resume_session"
				execution.recovery.Attempts = []tracker.NativeAttempt{{Status: "failed", Checkpoint: &checkpoint, NativeRunData: tracker.NativeRunData{AttemptID: "previous", MachineID: "machine", Identity: &tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "codex", Model: model, ReasoningEffort: effort}}}}
			}
			req.Execution = &capacityTestExecution{Execution: execution, reservation: &providercapacity.Reservation{Requirement: reserved, Report: report}}
			if test.workerLane != "" {
				req.Issue.State = test.workerLane
			}
			_, err = r.Run(t.Context(), req)
			got := execution.identity
			t.Logf("reserved=%s/%s/%s start=%s/%s/%s", reserved.Role, reserved.Backend, reserved.Model, got.Role, got.Backend, got.Model)
			if !errors.Is(err, agent.err) || got.Role != reserved.Role || got.Backend != reserved.Backend || got.Model != reserved.Model || agent.request.Model != test.want || (agent.request.Resume.ThreadID == "thread") != test.resume {
				t.Fatalf("worker model=%q resume=%q error=%v", agent.request.Model, agent.request.Resume.ThreadID, err)
			}
		})
	}
}

type capacityTestExecution struct {
	Execution
	reservation *providercapacity.Reservation
}

func (e *capacityTestExecution) ProviderCapacity() *providercapacity.Reservation {
	return e.reservation
}

func (b *workspaceDependentCatalogBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, b.turnErr
}

func TestDispatchCapacityCrossModelNonCatalogBackends(t *testing.T) {
	t.Parallel()
	newCrossModelRunner := func(t *testing.T, enabled bool, codeRouteModel string) (*Runner, []providercapacity.Report) {
		t.Helper()
		cfg := config.Default()
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
			{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
		}
		if codeRouteModel != "" {
			cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "antigravity", Model: codeRouteModel, Default: true}}
		}
		selection := config.SolFirstModelSelection()
		selection.Enabled = new(enabled)
		selection.BackendKinds = &[]string{config.AgentBackendAntigravity, config.AgentBackendClaudeCode}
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
		staticBackends := map[string]AgentBackend{
			"antigravity": nonCatalogAgentBackend{},
			"claude":      nonCatalogAgentBackend{},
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
		reports := []providercapacity.Report{
			{Backend: "antigravity", Models: []string{"provider_default"}},
			{Backend: "claude", Models: []string{"provider_default"}},
		}
		return r, reports
	}

	t.Run("explicit stages with non-catalog backend_kinds", func(t *testing.T) {
		t.Parallel()
		r, reports := newCrossModelRunner(t, true, "")
		workflow, rt, _, _ := r.runtimeSnapshot()
		for _, test := range []struct {
			name, mode, state, wantRole, wantBackend, wantAttemptModel string
		}{
			{name: "code", mode: RunModeImplement, state: "Todo", wantRole: RoleCode, wantBackend: "antigravity", wantAttemptModel: "gemini-4-neon-medium"},
			{name: "rework", mode: RunModeImplement, state: "Rework", wantRole: RoleRework, wantBackend: "antigravity", wantAttemptModel: "gemini-4-neon-medium"},
			{name: "merge", mode: RunModeMerge, state: "Merging", wantRole: RoleMerge, wantBackend: "antigravity", wantAttemptModel: "gemini-4-neon-medium"},
			{name: "plan", mode: RunModePlan, state: "Todo", wantRole: RolePlan, wantBackend: "claude", wantAttemptModel: "claude-fable-5-2"},
			{name: "routine", mode: RunModeRoutine, state: "Todo", wantRole: RoleRoutine, wantBackend: "claude", wantAttemptModel: "claude-fable-5-2"},
		} {
			t.Run(test.name, func(t *testing.T) {
				req := RunRequest{Issue: connector.Issue{State: test.state}, Mode: test.mode, ProviderReports: reports}
				got, err := r.DispatchCapacity(t.Context(), req)
				if err != nil {
					t.Fatalf("DispatchCapacity(%s) error = %v", test.name, err)
				}
				if got.Role != test.wantRole || got.Backend != test.wantBackend || got.Model != test.wantAttemptModel {
					t.Fatalf("DispatchCapacity(%s) = %+v, want role=%s backend=%s model=%s", test.name, got, test.wantRole, test.wantBackend, test.wantAttemptModel)
				}
				supported := false
				for _, report := range reports {
					if report.Supports(got) {
						supported = true
						break
					}
				}
				if !supported {
					t.Fatalf("provider reports do not support %+v", got)
				}
				sel, backend, backendCfg, err := agentselect.SelectRequestBackend(rt.backendSet(), req.selectionRequest(), selector.Context{}, got.Role)
				if err != nil || sel.BackendID != test.wantBackend {
					t.Fatalf("SelectRequestBackend(%s) = %+v, %v", test.name, sel, err)
				}
				selected := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: req.selectionRequest(), Process: AgentProcessRequest{Workspace: t.TempDir()}, BaseModel: sel.Model, Role: got.Role, Config: workflow.Config, BackendConfig: backendCfg, Backend: backend, CacheAttempt: true})
				if selected.Err != nil || selected.Model != test.wantAttemptModel {
					t.Fatalf("attempt selection(%s) = %+v, want model=%s", test.name, selected, test.wantAttemptModel)
				}
				var report providercapacity.Report
				for _, candidate := range reports {
					if candidate.Backend == got.Backend {
						report = candidate
						break
					}
				}
				exec := &capacityTestExecution{reservation: &providercapacity.Reservation{Requirement: got, Report: report}}
				attemptCtx := agentselect.WithAttemptSelectionFor(t.Context(), exec, got.Role)
				turn := AgentTurnRequest{Model: selected.Model, ReasoningEffort: selected.Effort}
				firstID := agentselect.NativeAttemptIdentity(attemptCtx, exec, got.Role, sel.BackendID, &turn.Model, &turn.ReasoningEffort)
				if firstID.Role != got.Role || firstID.Backend != got.Backend || firstID.Model != test.wantAttemptModel || turn.Model != test.wantAttemptModel {
					t.Fatalf("first NativeAttemptIdentity(%s) = %+v turn.Model=%q, want reservation %+v and turn.Model=%q", test.name, firstID, turn.Model, got, test.wantAttemptModel)
				}
				turn.Model = ""
				reusedID := agentselect.NativeAttemptIdentity(attemptCtx, exec, got.Role, sel.BackendID, &turn.Model, &turn.ReasoningEffort)
				if reusedID != firstID || turn.Model != test.wantAttemptModel {
					t.Fatalf("reused NativeAttemptIdentity(%s) = %+v turn.Model=%q, want %+v and turn.Model=%q", test.name, reusedID, turn.Model, firstID, test.wantAttemptModel)
				}
			})
		}
		triageReq := RunRequest{Issue: connector.Issue{State: "Todo"}, Mode: RunModeTriage, ProviderReports: reports}
		triageGot, err := r.DispatchCapacity(t.Context(), triageReq)
		if err != nil || triageGot.Role != RoleRoutine || triageGot.Backend != "claude" || triageGot.Model != "claude-fable-5-2" {
			t.Fatalf("DispatchCapacity(triage) = %+v, %v, want routine/claude/claude-fable-5-2", triageGot, err)
		}
	})

	t.Run("unstaged rework inherits code stage backend", func(t *testing.T) {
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
		r, err := NewRunner(Dependencies{
			ProcessSource: emptyProcessSource,
			Workflow:      config.Workflow{Config: cfg},
			Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
			AgentBackends: map[string]AgentBackend{"claude": nonCatalogAgentBackend{}, "antigravity": nonCatalogAgentBackend{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		reports := []providercapacity.Report{
			{Backend: "claude", Models: []string{"provider_default"}},
			{Backend: "antigravity", Models: []string{"provider_default"}},
		}
		got, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: connector.Issue{State: "Rework"}, Mode: RunModeImplement, ProviderReports: reports})
		if err != nil || got.Backend != "antigravity" || got.Role != RoleRework {
			t.Fatalf("DispatchCapacity(rework) = %+v, %v, want antigravity/rework", got, err)
		}
		planGot, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: connector.Issue{State: "Todo"}, Mode: RunModePlan, ProviderReports: reports})
		if err != nil || planGot.Backend != "claude" || planGot.Role != RolePlan {
			t.Fatalf("DispatchCapacity(plan) = %+v, %v, want claude/plan", planGot, err)
		}
	})

	t.Run("disabled model_selection skips non-read-only backend for read-only roles without leaking code model", func(t *testing.T) {
		t.Parallel()
		r, reports := newCrossModelRunner(t, false, "gemini-4-neon-medium")
		reports[0].Models = []string{"gemini-4-neon-medium", "provider_default"}
		for _, test := range []struct {
			name, mode, state, wantRole, wantBackend, wantModel string
		}{
			{name: "code stays on antigravity", mode: RunModeImplement, state: "Todo", wantRole: RoleCode, wantBackend: "antigravity", wantModel: "gemini-4-neon-medium"},
			{name: "plan falls back to claude", mode: RunModePlan, state: "Todo", wantRole: RolePlan, wantBackend: "claude", wantModel: "provider_default"},
			{name: "routine falls back to claude", mode: RunModeRoutine, state: "Todo", wantRole: RoleRoutine, wantBackend: "claude", wantModel: "provider_default"},
		} {
			t.Run(test.name, func(t *testing.T) {
				req := RunRequest{Issue: connector.Issue{State: test.state}, Mode: test.mode, ProviderReports: reports}
				got, err := r.DispatchCapacity(t.Context(), req)
				if err != nil {
					t.Fatalf("DispatchCapacity(%s) error = %v", test.name, err)
				}
				if got.Role != test.wantRole || got.Backend != test.wantBackend || got.Model != test.wantModel {
					t.Fatalf("DispatchCapacity(%s) = %+v, want role=%s backend=%s model=%s", test.name, got, test.wantRole, test.wantBackend, test.wantModel)
				}
			})
		}
		_, rt, _, _ := r.runtimeSnapshot()
		for _, role := range []string{RolePlan, RoleReview, RoleValidator, RoleSecurityAudit, RoleRoutine} {
			sel, _, cfg, err := agentselect.SelectBackendForRole(rt.backendSet(), connector.Issue{}, selector.Context{}, role)
			if err != nil {
				t.Fatalf("SelectBackendForRole(%s) error = %v", role, err)
			}
			if sel.BackendID != "claude" || cfg.Kind != config.AgentBackendClaudeCode || sel.Model != "" {
				t.Fatalf("SelectBackendForRole(%s) = sel %+v kind %q, want claude with empty model", role, sel, cfg.Kind)
			}
			if leaked := agentselect.DefaultModelForSelection(rt.router, role, sel); leaked != "" {
				t.Fatalf("DefaultModelForSelection(%s, %+v) = %q, want empty", role, sel, leaked)
			}
		}
	})
}

func TestDispatchCapacityMultiProjectDistinctIdentities(t *testing.T) {
	t.Parallel()

	defaultAntigravity := config.AgentBackend{
		ID:       "antigravity",
		Kind:     config.AgentBackendAntigravity,
		Protocol: "stream-json",
		Command:  "agy",
	}
	customCfg, err := config.ParseWorkflow([]byte("---\nagents:\n  backends:\n    - id: antigravity\n      kind: antigravity\n      command: agy\n      provider: google\n      options:\n        home: /var/tmp/example-agy-home\n        effort: medium\n    - id: claude\n      kind: claude_code\n  routes:\n    - name: claude\n      backend: claude\n      selector:\n        labels:\n          include: [agent:claude]\n    - name: default\n      default: true\n      backend: antigravity\n      model: gemini-4-neon-medium\n---\nWork on the issue.\n"))
	if err != nil {
		t.Fatal(err)
	}
	customAntigravity := customCfg.Config.AgentBackendConfigs()[0]
	claudeBackend := customCfg.Config.AgentBackendConfigs()[1]

	reports := []providercapacity.Report{
		{
			Backend:  "antigravity",
			Provider: "antigravity",
			Models:   []string{"gemini-4-neon-high", "gemini-4-neon-medium", "provider_default"},
			LocalBackends: []providercapacity.LocalBackend{
				{Identity: config.ProviderIdentity(defaultAntigravity), Models: []string{"gemini-4-neon-high", "provider_default"}},
				{Identity: config.ProviderIdentity(customAntigravity), Models: []string{"gemini-4-neon-medium", "provider_default"}},
			},
		},
		{
			Backend:  "claude",
			Provider: "anthropic",
			Models:   []string{"provider_default"},
			LocalBackends: []providercapacity.LocalBackend{
				{Identity: config.ProviderIdentity(claudeBackend), Models: []string{"provider_default"}},
			},
		},
	}

	defaultCfg := config.Default()
	defaultCfg.Agents.Backends = []config.AgentBackend{defaultAntigravity}
	defaultCfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "antigravity", Model: "gemini-4-neon-high", Default: true}}

	unreportedAntigravity := config.AgentBackend{
		ID:       "antigravity",
		Kind:     config.AgentBackendAntigravity,
		Protocol: "stream-json",
		Command:  "/opt/example/agy",
	}
	unreportedCfg := config.Default()
	unreportedCfg.Agents.Backends = []config.AgentBackend{unreportedAntigravity}
	unreportedCfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "antigravity", Model: "gemini-4-neon-high", Default: true}}

	for _, test := range []struct {
		name        string
		cfg         config.Config
		issue       connector.Issue
		wantBackend string
		wantModel   string
		wantErr     bool
	}{
		{
			name:        "first project identity resolves its own model scope",
			cfg:         defaultCfg,
			issue:       connector.Issue{State: "Todo"},
			wantBackend: "antigravity",
			wantModel:   "gemini-4-neon-high",
		},
		{
			name:        "second project distinct identity resolves without cross-project conflict",
			cfg:         customCfg.Config,
			issue:       connector.Issue{State: "Todo"},
			wantBackend: "antigravity",
			wantModel:   "gemini-4-neon-medium",
		},
		{
			name:        "non-catalog claude candidate resolves to provider_default",
			cfg:         customCfg.Config,
			issue:       connector.Issue{State: "Todo", Labels: []string{"agent:claude"}},
			wantBackend: "claude",
			wantModel:   "provider_default",
		},
		{
			name:    "absent distinct identity fails only that candidate",
			cfg:     unreportedCfg,
			issue:   connector.Issue{State: "Todo"},
			wantErr: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: test.cfg},
				Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				AgentBackends: map[string]AgentBackend{
					"antigravity": nonCatalogAgentBackend{},
					"claude":      nonCatalogAgentBackend{},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.DispatchCapacity(t.Context(), RunRequest{Issue: test.issue, ProviderReports: reports})
			if test.wantErr {
				if err == nil {
					t.Fatalf("DispatchCapacity(%s) = %+v, want error", test.name, got)
				}
				return
			}
			if err != nil || got.Backend != test.wantBackend || got.Model != test.wantModel {
				t.Fatalf("DispatchCapacity(%s) = %+v, %v, want backend=%s model=%s", test.name, got, err, test.wantBackend, test.wantModel)
			}
		})
	}
}

func TestDispatchCapacityNonCatalogStripsModelOverridesAndAvoidsCodexLeak(t *testing.T) {
	t.Parallel()
	const (
		normalCodex  = "gpt-6.2-sol"
		complexCodex = "gpt-6.2-astra"
		stageModel   = "gemini-4-neon-medium"
	)

	for _, test := range []struct {
		name             string
		stageModel       string
		body             string
		label            string
		wantCapacity     string
		wantAttemptModel string
	}{
		{
			name:             "explicit global model override stripped to stage model",
			stageModel:       stageModel,
			body:             "```detent-agent\nschema: 1\nmodel: " + complexCodex + "\n```",
			wantCapacity:     stageModel,
			wantAttemptModel: stageModel,
		},
		{
			name:             "role and global overrides stripped to provider_default without stage model",
			body:             "```detent-agent\nschema: 1\nmodel: " + complexCodex + "\ncode:\n  model: " + normalCodex + "\n```",
			label:            "complexity:complex",
			wantCapacity:     "provider_default",
			wantAttemptModel: "",
		},
		{
			name:             "complex label without stage model does not leak codex model",
			label:            "complexity:complex",
			wantCapacity:     "provider_default",
			wantAttemptModel: "",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
			}
			stage := config.ModelSelectionStage{Backend: new("antigravity"), Effort: new("medium")}
			if test.stageModel != "" {
				stage.Model = new(test.stageModel)
			}
			selection := config.SolFirstModelSelection()
			selection.Enabled = new(true)
			selection.NormalModel = new(normalCodex)
			selection.ComplexModel = new(complexCodex)
			selection.BackendKinds = &[]string{config.AgentBackendAntigravity}
			selection.Stages = map[string]config.ModelSelectionStage{RoleCode: stage}
			cfg.Agents.ModelSelection = selection
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: cfg},
				Workspace:     &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				AgentBackends: map[string]AgentBackend{"antigravity": nonCatalogAgentBackend{}},
			})
			if err != nil {
				t.Fatal(err)
			}
			reports := []providercapacity.Report{{Backend: "antigravity", Models: []string{"provider_default"}}}
			issue := connector.Issue{State: "Todo", Description: test.body}
			if test.label != "" {
				issue.Labels = []string{test.label}
			}
			req := RunRequest{Issue: issue, Mode: RunModeImplement, ProviderReports: reports}
			got, err := r.DispatchCapacity(t.Context(), req)
			if err != nil {
				t.Fatalf("DispatchCapacity() error = %v", err)
			}
			if got.Backend != "antigravity" || got.Model != test.wantCapacity {
				t.Fatalf("DispatchCapacity() = %+v, want backend=antigravity model=%q", got, test.wantCapacity)
			}
			workflow, rt, _, _ := r.runtimeSnapshot()
			sel, backend, backendCfg, err := agentselect.SelectRequestBackend(rt.backendSet(), req.selectionRequest(), selector.Context{}, got.Role)
			if err != nil {
				t.Fatalf("SelectRequestBackend() error = %v", err)
			}
			selected := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{
				SelectionRequest: req.selectionRequest(),
				Process:          AgentProcessRequest{Workspace: t.TempDir()},
				BaseModel:        sel.Model,
				Role:             got.Role,
				Config:           workflow.Config,
				BackendConfig:    backendCfg,
				Backend:          backend,
				CacheAttempt:     true,
			})
			if selected.Err != nil || selected.Model != test.wantAttemptModel {
				t.Fatalf("Resolve() = %+v, want model %q", selected, test.wantAttemptModel)
			}
		})
	}
}
