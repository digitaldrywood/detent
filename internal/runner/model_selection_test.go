package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nonCatalogAgentBackend struct{}

func (nonCatalogAgentBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

type nonCatalogTestBackend struct{}

func (*nonCatalogTestBackend) RunTurn(_ context.Context, _ AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

type catalogAgentBackend struct {
	models          []AgentModel
	err             error
	calls           int
	defaultModel    string
	defaultModelErr error
	defaultCalls    int
}

func (*catalogAgentBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b *catalogAgentBackend) ListModels(context.Context, AgentProcessRequest) ([]AgentModel, error) {
	b.calls++
	return b.models, b.err
}

func (b *catalogAgentBackend) DefaultModel(_ context.Context, process AgentProcessRequest) (string, error) {
	b.defaultCalls++
	if process.Workspace != "/tmp/workspace" {
		return "", errors.New("unexpected workspace")
	}
	return b.defaultModel, b.defaultModelErr
}

func selectionCatalog() []AgentModel {
	return []AgentModel{
		{ID: "gpt-6.1-sol", Model: "gpt-6.1-sol", SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "gpt-5.6-sol", Model: "gpt-5.6-sol", SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "gpt-6-astra", Model: "gpt-6-astra", Default: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
	}
}

func TestSelectionReloadAndResume(t *testing.T) {
	backend := &catalogAgentBackend{models: selectionCatalog()}
	cfg := config.Default()
	cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, AgentBackend: backend})
	if err != nil {
		t.Fatal(err)
	}
	initial, oldRuntime, _, _ := runner.runtimeSnapshot()
	identity := agentidentity.Configured("codex", "codex", "default", RoleCode, "gpt-5.6-sol", "", "medium", "", time.Now())
	identity.Selection = agentidentity.Selection{Policy: "sol_first", Reason: "default_complexity"}
	resume := RunRequest{RetryMode: RetryModeResume, ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity}}
	cfg.Agents.ModelSelection.NormalModel = new("gpt-6-astra")
	if err := runner.UpdateWorkflowChecked(config.Workflow{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		req  RunRequest
		want string
	}{
		{name: "new dispatch", want: "gpt-6-astra"},
		{name: "resumed dispatch", req: resume, want: "gpt-5.6-sol"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.req.ProviderReports = []providercapacity.Report{{Backend: "codex", Models: []string{"gpt-5.6-sol", "gpt-6-astra"}}}
			capacity, err := runner.DispatchCapacity(context.Background(), tt.req)
			if err != nil || capacity.Model != tt.want {
				t.Fatalf("capacity=%+v error=%v", capacity, err)
			}
		})
	}
	if initial.Config.EffectiveModelSelection().Model("normal") != "gpt-5.6-sol" || oldRuntime.backends["codex"] != backend {
		t.Fatal("active snapshot changed")
	}
	backend.err = errors.New("catalog unavailable")
	got := agentselect.Resolve(context.Background(), agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: resume.selectionRequest(), BaseModel: "gpt-6-astra", Role: RoleCode, Config: cfg, BackendConfig: config.AgentBackend{Kind: config.AgentBackendCodex}, Backend: backend, CacheAttempt: true})
	if got.Err != nil || got.Model != "gpt-5.6-sol" || got.Effort != "medium" {
		t.Fatalf("resume = %+v", got)
	}
	_, _, _, err = agentselect.SelectRequestBackend((agentRuntime{}).backendSet(), resume.selectionRequest(), selector.Context{}, RoleCode)
	if err == nil {
		t.Fatal("missing resume backend accepted")
	}
	bad := cfg
	bad.Agents.ModelSelection.DefaultLevel = new("missing")
	if err := runner.UpdateWorkflowChecked(config.Workflow{Config: bad}); err == nil {
		t.Fatal("invalid reload accepted")
	}
	lastGood, _, _, _ := runner.runtimeSnapshot()
	if *lastGood.Config.EffectiveModelSelection().DefaultLevel != "normal" {
		t.Fatal("invalid reload replaced last known good config")
	}
}

func TestModelSelectionCatalogErrorReachesAttemptAndLog(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		message            string
		automaticSelection bool
	}{
		{name: "automatic transport start", message: "start codex app-server transport: fork/exec codex: permission denied", automaticSelection: true},
		{name: "automatic initialize", message: "initialize codex app-server: unexpected EOF", automaticSelection: true},
		{name: "automatic model list response", message: "model/list response: invalid response id", automaticSelection: true},
		{name: "override transport start", message: "start codex app-server transport: fork/exec codex: permission denied"},
		{name: "override initialize", message: "initialize codex app-server: unexpected EOF"},
		{name: "override model list response", message: "model/list response: invalid response id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
			if tc.automaticSelection {
				unavailable := "fail"
				cfg.Agents.ModelSelection.Unavailable = &unavailable
			} else {
				cfg.Agents.ModelSelection.Enabled = new(false)
			}
			issue := connector.Issue{
				ID:         "issue-catalog",
				Identifier: "digitaldrywood/detent#2555",
				State:      "In Progress",
			}
			if !tc.automaticSelection {
				issue.Description = "```detent-agent\nschema: 1\nmodel: gpt-5.6-sol\n```"
			}
			catalogErr := errors.New(tc.message)
			backend := &catalogAgentBackend{err: catalogErr}
			run, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
				ProjectID:    "detent",
				Workflow:     config.Workflow{Config: cfg, Prompt: "work"},
				Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}
			var logs bytes.Buffer
			supervisor, err := NewSupervisor(run, SupervisorConfig{
				Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatalf("NewSupervisor() error = %v", err)
			}

			var rejected []AgentOverrideRejection
			completion := supervisor.Run(t.Context(), RunRequest{
				ProjectID: "detent",
				Issue:     issue,
				Mode:      RunModeImplement,
				OnOverrideRejected: func(got []AgentOverrideRejection) error {
					rejected = append(rejected, got...)
					return nil
				},
			})
			if completion.Err == nil || !strings.Contains(completion.Err.Error(), tc.message) {
				t.Fatalf("completion error = %v, want underlying catalog error %q", completion.Err, tc.message)
			}
			if !errors.Is(completion.Err, catalogErr) {
				t.Fatalf("completion error = %v, want wrapping %v", completion.Err, catalogErr)
			}
			if got := logs.String(); !strings.Contains(got, tc.message) {
				t.Fatalf("structured log missing underlying catalog error %q:\n%s", tc.message, got)
			}
			if len(rejected) != 0 {
				t.Fatalf("issue override rejections = %#v, want none for instance-owned catalog failure", rejected)
			}
		})
	}
}

func TestRunnerResumeUsesBoundedEffort(t *testing.T) {
	cfg := config.Default()
	cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
	backend := &fakeCodexClient{models: selectionCatalog(), result: AgentTurnResult{ThreadID: "thread-1", TurnID: "turn-2", SessionID: "thread-1-turn-2"}}
	sessionStore := &fakeSessionStore{sessionID: 1}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		ProjectID:    "detent",
		Workflow:     config.Workflow{Config: cfg, Prompt: "Work"},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
		AgentBackend: backend,
		Store:        sessionStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := agentidentity.Configured("codex", "codex", "default", RoleCode, "gpt-6-astra", "", "xhigh", "", time.Now())
	_, err = runner.Run(t.Context(), RunRequest{
		Issue:       connector.Issue{ID: "issue-1", Identifier: "repo#1", Description: "```detent-agent\nschema: 1\neffort: medium\n```"},
		RetryMode:   RetryModeResume,
		ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity},
	})
	if err != nil {
		t.Fatal(err)
	}
	if backend.request.Model != "gpt-6-astra" || backend.request.ReasoningEffort != "medium" || backend.request.Resume.ThreadID != "thread-1" {
		t.Fatalf("resumed request model=%s effort=%s thread=%s", backend.request.Model, backend.request.ReasoningEffort, backend.request.Resume.ThreadID)
	}
	if sessionStore.started.RuntimeIdentity.ReasoningEffort.Value != "medium" {
		t.Fatalf("persisted start effort=%+v", sessionStore.started.RuntimeIdentity.ReasoningEffort)
	}
}

func TestRunnerCatalogFailureUsesConfiguredNormalModel(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-5.6-sol")}
	backend := &fakeCodexClient{
		catalogErr: errors.New("app-server models/list failed"),
		result:     AgentTurnResult{ThreadID: "thread-1", TurnID: "turn-1", SessionID: "thread-1-turn-1"},
	}
	sessions := &fakeSessionStore{sessionID: 1}
	var logs bytes.Buffer
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		ProjectID:    "detent",
		Workflow:     config.Workflow{Config: cfg, Prompt: "Work"},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}},
		AgentBackend: backend,
		Store:        sessions,
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.Run(t.Context(), RunRequest{
		Issue: connector.Issue{ID: "issue-1", Identifier: "repo#1", Labels: []string{"complexity:complex"}},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	wantReason := "automatic model selection: model catalog unavailable: app-server models/list failed"
	if backend.request.Model != "gpt-5.6-sol" {
		t.Fatalf("request model = %q, want configured normal model", backend.request.Model)
	}
	selection := sessions.started.RuntimeIdentity.Selection
	if selection.RequestedModel != "gpt-6-astra" || selection.FallbackReason != wantReason {
		t.Fatalf("persisted selection = %+v", selection)
	}
	if !strings.Contains(logs.String(), `model_selection_fallback_reason="`+wantReason+`"`) {
		t.Fatalf("worker log did not record catalog fallback: %s", logs.String())
	}
}

func testIssueEffortUsesComplexityCeiling(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, label, want string }{
		{name: "normal high", body: "effort: high", want: "low"},
		{name: "normal xhigh", body: "effort: xhigh", want: "low"},
		{name: "very complex xhigh", body: "effort: xhigh", label: "complexity:very-complex", want: "high"},
		{name: "normal default", want: "low"},
		{name: "very complex default", label: "complexity:very-complex", want: "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("low")}, "very_complex": {Effort: new("high")}}}
			issue := connector.Issue{Labels: []string{tt.label}}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			got := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: agentselect.SelectionRequest{Issue: issue}, Role: RoleCode, Config: cfg, BackendConfig: config.AgentBackend{Kind: config.AgentBackendCodex}, Backend: &catalogAgentBackend{models: selectionCatalog()}})
			if got.Err != nil || got.Effort != tt.want {
				t.Fatalf("selection=%+v, want effort %s", got, tt.want)
			}
			if tt.body != "" {
				wantFrom := strings.TrimPrefix(tt.body, "effort: ")
				if got.Selection.EffortSource != "issue.effort" || got.Selection.EffortClampedFrom != wantFrom {
					t.Fatalf("clamp provenance = %+v", got.Selection)
				}
				var logs bytes.Buffer
				slog.New(slog.NewTextHandler(&logs, nil)).Info("selection", runtimeIdentityLogAttrs(agentidentity.Identity{Selection: got.Selection})...)
				if !strings.Contains(logs.String(), "model_selection_effort_clamped_from="+wantFrom) {
					t.Fatalf("missing clamp log: %s", logs.String())
				}
			} else if got.Selection.EffortClampedFrom != "" {
				t.Fatalf("default effort was clamped: %+v", got.Selection)
			}
		})
	}
}

func testOverrideFallbackReachesAgent(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"effort: small", "code:\n  effort: small", "model: absent"} {
		t.Run(body, func(t *testing.T) {
			backend := &overrideFallbackBackend{catalogAgentBackend: catalogAgentBackend{models: selectionCatalog()}}
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-6-astra"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("low")}}}
			var logs bytes.Buffer
			r, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "work"}, Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, AgentBackend: backend, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			if err != nil {
				t.Fatal(err)
			}
			var warnings []AgentOverrideRejection
			_, err = r.Run(t.Context(), RunRequest{Issue: connector.Issue{ID: "2841", Identifier: "detent#2841", Description: "```detent-agent\nschema: 1\n" + body + "\n```"}, OnOverrideRejected: func(got []AgentOverrideRejection) error { warnings = append(warnings, got...); return nil }})
			if err != nil || backend.turn.Model != "gpt-6-astra" || backend.turn.ReasoningEffort != "low" || len(warnings) != 1 {
				t.Fatalf("run error=%v turn=%+v warnings=%+v", err, backend.turn, warnings)
			}
			if !strings.Contains(logs.String(), "ignored detent-agent override") {
				t.Fatalf("warning missing from logs: %s", logs.String())
			}
		})
	}
}

type overrideFallbackBackend struct {
	catalogAgentBackend
	turn AgentTurnRequest
}

func (b *overrideFallbackBackend) RunTurn(_ context.Context, req AgentTurnRequest, _ AgentUpdateHandler) (AgentTurnResult, error) {
	b.turn = req
	return AgentTurnResult{}, nil
}

func testStageBackendRoutingAndNonCatalogBackend(t *testing.T) {
	t.Parallel()
	orgPolicy := config.ModelSelection{
		Preset: new("sol_first"),
		Stages: map[string]config.ModelSelectionStage{
			RoleReview: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}
	projectOverride := config.ModelSelection{
		Stages: map[string]config.ModelSelectionStage{
			RoleReview: {Model: new("gemini-4-neon-high")},
		},
	}
	resolved := config.ResolveModelSelection(orgPolicy, projectOverride)
	if got := *resolved.Stages[RoleReview].Backend; got != config.AgentBackendAntigravity {
		t.Fatalf("resolved review backend = %q, want %q", got, config.AgentBackendAntigravity)
	}
	if got := *resolved.Stages[RoleReview].Model; got != "gemini-4-neon-high" {
		t.Fatalf("resolved review model = %q, want %q", got, "gemini-4-neon-high")
	}

	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex},
		{ID: "agy-review", Kind: config.AgentBackendAntigravity},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "default", Role: RoleCode, Backend: "codex-main", Default: true},
	}
	cfg.Agents.ModelSelection = resolved

	codexBackend := &nonCatalogTestBackend{}
	agyBackend := &nonCatalogTestBackend{}
	rt, err := newAgentRuntime(config.Workflow{Config: cfg}, map[string]AgentBackend{
		"codex-main": codexBackend,
		"agy-review": agyBackend,
	}, nil)
	if err != nil {
		t.Fatalf("newAgentRuntime() error = %v", err)
	}
	sel, backend, backendCfg, err := agentselect.SelectBackendForRole(rt.backendSet(), connector.Issue{}, selector.Context{}, RoleReview)
	if err != nil {
		t.Fatalf("SelectBackendForRole(review) error = %v", err)
	}
	if sel.BackendID != "agy-review" || backend != agyBackend || backendCfg.Kind != config.AgentBackendAntigravity || sel.Model != "gemini-4-neon-high" {
		t.Fatalf("review selection = %+v backendCfg=%+v", sel, backendCfg)
	}
	agentSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{Role: RoleReview, Config: cfg, BackendConfig: backendCfg, Backend: agyBackend})
	if agentSel.Err != nil || agentSel.Model != "gemini-4-neon-high" {
		t.Fatalf("ResolveAgentSelection(review, antigravity) = %+v", agentSel)
	}
}

func TestModelSelectionOverridesAndRouting(t *testing.T) {
	t.Parallel()
	t.Run("issue_effort_uses_complexity_ceiling", testIssueEffortUsesComplexityCeiling)
	t.Run("override_fallback_reaches_agent", testOverrideFallbackReachesAgent)
	t.Run("stage_backend_routing_and_non_catalog_backend", testStageBackendRoutingAndNonCatalogBackend)
}
