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
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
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

func defaultRunnerStageSelection() config.ModelSelection {
	return config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			RoleCode:          {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			RolePlan:          {Model: new("gpt-6-astra"), Effort: new("low")},
			RoleRework:        {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			RoleMerge:         {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			RoleRoutine:       {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			RoleValidator:     {Model: new("gpt-6-astra"), Effort: new("medium")},
			RoleSecurityAudit: {Model: new("gpt-5.6-sol"), Effort: new("medium")},
		},
	}
}

func TestSelectionReloadAndResume(t *testing.T) {
	backend := &catalogAgentBackend{models: selectionCatalog()}
	cfg := config.Default()
	cfg.Agents.ModelSelection = defaultRunnerStageSelection()
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, AgentBackend: backend})
	if err != nil {
		t.Fatal(err)
	}
	initial, oldRuntime, _, _ := runner.runtimeSnapshot()
	identity := agentidentity.Configured("codex", "codex", "default", RoleCode, "gpt-5.6-sol", "", "medium", "", time.Now())
	identity.Selection = agentidentity.Selection{Policy: "stage", Reason: "stage"}
	resume := RunRequest{RetryMode: RetryModeResume, ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity}}
	updated := defaultRunnerStageSelection()
	updated.Stages[RoleCode] = config.ModelSelectionStage{Model: new("gpt-6-astra"), Effort: new("medium")}
	cfg.Agents.ModelSelection = updated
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
	if *initial.Config.EffectiveModelSelection().Stages[RoleCode].Model != "gpt-5.6-sol" || oldRuntime.backends["codex"] != backend {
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
	bad.Agents.ModelSelection = config.ModelSelection{
		Enabled: new(true),
		Stages:  map[string]config.ModelSelectionStage{"unknown_stage": {Model: new("gpt-6-astra")}},
	}
	if err := runner.UpdateWorkflowChecked(config.Workflow{Config: bad}); err == nil {
		t.Fatal("invalid reload accepted")
	}
	lastGood, _, _, _ := runner.runtimeSnapshot()
	if *lastGood.Config.EffectiveModelSelection().Stages[RoleCode].Model != "gpt-6-astra" {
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
			cfg.Agents.ModelSelection = defaultRunnerStageSelection()
			if !tc.automaticSelection {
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
	cfg.Agents.ModelSelection = defaultRunnerStageSelection()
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

func testIssueEffortUsesStageCeiling(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, role, want string }{
		{name: "code high clamped to low", body: "effort: high", role: RoleCode, want: "low"},
		{name: "code xhigh clamped to low", body: "effort: xhigh", role: RoleCode, want: "low"},
		{name: "code default", role: RoleCode, want: "low"},
		{name: "plan default", role: RolePlan, want: "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					RoleCode: {Model: new("gpt-5.6-sol"), Effort: new("low")},
					RolePlan: {Model: new("gpt-6-astra"), Effort: new("high")},
				},
			}
			issue := connector.Issue{}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			got := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[AgentProcessRequest]{SelectionRequest: agentselect.SelectionRequest{Issue: issue}, Role: tt.role, Config: cfg, BackendConfig: config.AgentBackend{Kind: config.AgentBackendCodex}, Backend: &catalogAgentBackend{models: selectionCatalog()}})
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
			cfg.Agents.ModelSelection = config.ModelSelection{
				Enabled: new(true),
				Stages:  map[string]config.ModelSelectionStage{RoleCode: {Model: new("gpt-6-astra"), Effort: new("low")}},
			}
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
		Enabled: new(true),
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
	t.Run("issue_effort_uses_stage_ceiling", testIssueEffortUsesStageCeiling)
	t.Run("override_fallback_reaches_agent", testOverrideFallbackReachesAgent)
	t.Run("stage_backend_routing_and_non_catalog_backend", testStageBackendRoutingAndNonCatalogBackend)
}

type catalogValidatorBackend struct {
	fakeCodexClient
	models []AgentModel
}

func (b *catalogValidatorBackend) ListModels(context.Context, AgentProcessRequest) ([]AgentModel, error) {
	return append([]AgentModel(nil), b.models...), nil
}

func TestStageModelSelectionFailClosedAndExecution(t *testing.T) {
	t.Parallel()

	const targetModel = "gpt-6.2-astra"
	codexCatalog := []AgentModel{
		{ID: targetModel, Model: targetModel, SupportedReasoningEfforts: []string{"low", "medium", "high"}},
	}

	for _, tt := range []struct {
		name                  string
		stage                 string
		nativeAudit           bool
		declareCodex          bool
		modelOnlyAllowedCodex bool
		codexCatalog          []AgentModel
		reportedModel         string
		resolvedProvenance    agentidentity.Provenance
		omitResolvedModel     bool
		landingReservation    *providercapacity.Reservation
		wantErr               bool
		wantErrIs             error
		wantErrContain        string
		wantCodexCalls        int
		wantModel             string
	}{
		{
			name:           "validator fails closed when codex omitted from detent.yaml",
			stage:          RoleValidator,
			declareCodex:   false,
			wantErr:        true,
			wantErrIs:      ErrMissingAgentBackend,
			wantErrContain: "not configured in detent.yaml",
		},
		{
			name:                  "model-only validator with allowed codex fails closed when codex omitted and route selects antigravity",
			stage:                 RoleValidator,
			declareCodex:          false,
			modelOnlyAllowedCodex: true,
			wantErr:               true,
			wantErrIs:             ErrMissingAgentBackend,
			wantErrContain:        "not configured in detent.yaml",
		},
		{
			name:         "validator executes on codex and records resolved model when declared",
			stage:        RoleValidator,
			declareCodex: true,
			codexCatalog: codexCatalog,
			wantModel:    targetModel,
		},
		{
			name:           "validator fails closed when configured model missing from codex catalog",
			stage:          RoleValidator,
			declareCodex:   true,
			codexCatalog:   []AgentModel{{ID: "gpt-6.1-sol", Model: "gpt-6.1-sol", SupportedReasoningEfforts: []string{"high"}}},
			wantErr:        true,
			wantErrContain: "unavailable or retired",
		},
		{
			name:           "validator fails closed when runtime reports mismatched resolved model",
			stage:          RoleValidator,
			declareCodex:   true,
			codexCatalog:   codexCatalog,
			reportedModel:  "provider_default",
			wantErr:        true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantErrContain: `executed on model "provider_default" instead of configured model "gpt-6.2-astra"`,
			wantCodexCalls: 1,
		},
		{
			name:              "validator fails closed when runtime omits resolved model",
			stage:             RoleValidator,
			declareCodex:      true,
			codexCatalog:      codexCatalog,
			omitResolvedModel: true,
			wantErr:           true,
			wantErrIs:         ErrValidatorInfrastructure,
			wantErrContain:    `did not report a resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:    1,
		},
		{
			name:               "validator fails closed when codex only echoes configured provenance model",
			stage:              RoleValidator,
			declareCodex:       true,
			codexCatalog:       codexCatalog,
			resolvedProvenance: agentidentity.ProvenanceConfigured,
			wantErr:            true,
			wantErrIs:          ErrValidatorInfrastructure,
			wantErrContain:     `did not report a runtime-observed resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:     1,
		},
		{
			name:           "review fails closed when codex omitted from detent.yaml",
			stage:          RoleReview,
			declareCodex:   false,
			wantErr:        true,
			wantErrIs:      ErrMissingAgentBackend,
			wantErrContain: "not configured in detent.yaml",
		},
		{
			name:                  "model-only review with allowed codex fails closed when codex omitted and route selects antigravity",
			stage:                 RoleReview,
			declareCodex:          false,
			modelOnlyAllowedCodex: true,
			wantErr:               true,
			wantErrIs:             ErrMissingAgentBackend,
			wantErrContain:        "not configured in detent.yaml",
		},
		{
			name:           "review fails closed when runtime reports mismatched resolved model",
			stage:          RoleReview,
			declareCodex:   true,
			codexCatalog:   codexCatalog,
			reportedModel:  "gpt-6.1-sol",
			wantErr:        true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantErrContain: `executed on model "gpt-6.1-sol" instead of configured model "gpt-6.2-astra"`,
			wantCodexCalls: 1,
		},
		{
			name:              "review fails closed when runtime omits resolved model",
			stage:             RoleReview,
			declareCodex:      true,
			codexCatalog:      codexCatalog,
			omitResolvedModel: true,
			wantErr:           true,
			wantErrIs:         ErrValidatorInfrastructure,
			wantErrContain:    `did not report a resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:    1,
		},
		{
			name:               "review fails closed when codex only echoes configured provenance model",
			stage:              RoleReview,
			declareCodex:       true,
			codexCatalog:       codexCatalog,
			resolvedProvenance: agentidentity.ProvenanceConfigured,
			wantErr:            true,
			wantErrIs:          ErrValidatorInfrastructure,
			wantErrContain:     `did not report a runtime-observed resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:     1,
		},
		{
			name:           "security_audit fails closed when codex omitted from detent.yaml",
			stage:          RoleSecurityAudit,
			declareCodex:   false,
			wantErr:        true,
			wantErrIs:      ErrMissingAgentBackend,
			wantErrContain: "not configured in detent.yaml",
		},
		{
			name:                  "model-only security_audit with allowed codex fails closed when codex omitted and route selects antigravity",
			stage:                 RoleSecurityAudit,
			declareCodex:          false,
			modelOnlyAllowedCodex: true,
			wantErr:               true,
			wantErrIs:             ErrMissingAgentBackend,
			wantErrContain:        "not configured in detent.yaml",
		},
		{
			name:           "security_audit fails closed when runtime reports mismatched resolved model",
			stage:          RoleSecurityAudit,
			declareCodex:   true,
			codexCatalog:   codexCatalog,
			reportedModel:  "provider_default",
			wantErr:        true,
			wantErrContain: `executed on model "provider_default" instead of configured model "gpt-6.2-astra"`,
			wantCodexCalls: 1,
		},
		{
			name:              "security_audit fails closed when runtime omits resolved model",
			stage:             RoleSecurityAudit,
			declareCodex:      true,
			codexCatalog:      codexCatalog,
			omitResolvedModel: true,
			wantErr:           true,
			wantErrContain:    `did not report a resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:    1,
		},
		{
			name:               "security_audit fails closed when codex only echoes configured provenance model",
			stage:              RoleSecurityAudit,
			declareCodex:       true,
			codexCatalog:       codexCatalog,
			resolvedProvenance: agentidentity.ProvenanceConfigured,
			wantErr:            true,
			wantErrContain:     `did not report a runtime-observed resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:     1,
		},
		{
			name:               "native security_audit does not approve when codex only echoes configured provenance model",
			stage:              RoleSecurityAudit,
			nativeAudit:        true,
			declareCodex:       true,
			codexCatalog:       codexCatalog,
			resolvedProvenance: agentidentity.ProvenanceConfigured,
			wantErr:            true,
			wantErrIs:          ErrValidatorInfrastructure,
			wantErrContain:     `did not report a runtime-observed resolved model for configured model "gpt-6.2-astra"`,
			wantCodexCalls:     1,
		},
		{
			name:           "native security_audit does not approve when runtime reports mismatched resolved model",
			stage:          RoleSecurityAudit,
			nativeAudit:    true,
			declareCodex:   true,
			codexCatalog:   codexCatalog,
			reportedModel:  "provider_default",
			wantErr:        true,
			wantErrIs:      ErrValidatorInfrastructure,
			wantErrContain: `executed on model "provider_default" instead of configured model "gpt-6.2-astra"`,
			wantCodexCalls: 1,
		},
		{
			name:         "landing security_audit fails closed when codex omitted even with merge reservation",
			stage:        RoleSecurityAudit,
			declareCodex: false,
			landingReservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RoleMerge, Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      providercapacity.Report{Backend: "antigravity", Models: []string{"gemini-4-neon-medium", "provider_default"}},
			},
			wantErr:        true,
			wantErrIs:      ErrMissingAgentBackend,
			wantErrContain: "not configured in detent.yaml",
		},
		{
			name:         "landing security_audit uses configured codex model instead of merge reservation",
			stage:        RoleSecurityAudit,
			declareCodex: true,
			codexCatalog: codexCatalog,
			landingReservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RoleMerge, Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      providercapacity.Report{Backend: "antigravity", Models: []string{"gemini-4-neon-medium", "provider_default"}},
			},
			wantModel: targetModel,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := config.Default()
			cfg.Gate.Validator.Enabled = true
			cfg.Gate.SecurityAudit.Enabled = true
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
				{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
			}
			if tt.declareCodex {
				cfg.Agents.Backends = append(cfg.Agents.Backends, config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"})
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: RoleCode, Backend: "antigravity", Model: "gemini-4-neon-medium", Default: true},
			}
			if tt.modelOnlyAllowedCodex {
				cfg.Agents.ModelSelection = config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						RoleCode:          {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
						RoleValidator:     {Model: new(targetModel), Effort: new("medium")},
						RoleReview:        {Model: new(targetModel), Effort: new("medium")},
						RoleSecurityAudit: {Model: new(targetModel), Effort: new("medium")},
					},
					Sources: map[string]string{
						config.StageAllowedBackendsKey(RoleValidator):     config.AgentBackendCodex,
						config.StageAllowedBackendsKey(RoleReview):        config.AgentBackendCodex,
						config.StageAllowedBackendsKey(RoleSecurityAudit): config.AgentBackendCodex,
					},
				}
			} else {
				cfg.Agents.ModelSelection = config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						RoleCode:          {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
						RoleValidator:     {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
						RoleReview:        {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
						RoleSecurityAudit: {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
					},
				}
			}

			agyBackend := &fakeCodexClient{}
			claudeBackend := &fakeCodexClient{}
			codexDelta := `{"verdict":"pass","score":1,"summary":"verified"}`
			if tt.stage == RoleSecurityAudit {
				codexDelta = `{"verdict":"pass","summary":"No findings","findings":[]}`
			}
			resolvedModel := targetModel
			if tt.reportedModel != "" {
				resolvedModel = tt.reportedModel
			}
			codexUpdates := []AgentUpdate{
				{Type: AgentUpdateTurnStarted, ThreadID: "thread-1", TurnID: "turn-1"},
			}
			if !tt.omitResolvedModel {
				provenance := tt.resolvedProvenance
				if provenance == "" {
					provenance = agentidentity.ProvenanceRuntime
				}
				codexUpdates = append(codexUpdates, AgentUpdate{Type: AgentUpdateRuntimeIdentity, RuntimeIdentity: agentidentity.Identity{
					BackendID:     "codex",
					BackendKind:   config.AgentBackendCodex,
					ResolvedModel: agentidentity.NewValue(resolvedModel, provenance),
				}})
			}
			codexUpdates = append(codexUpdates,
				AgentUpdate{Type: AgentUpdateMessageDelta, ThreadID: "thread-1", Delta: codexDelta},
				AgentUpdate{Type: AgentUpdateTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1"},
			)
			codexBackend := &catalogValidatorBackend{
				models: tt.codexCatalog,
				fakeCodexClient: fakeCodexClient{
					updates: codexUpdates,
					result:  AgentTurnResult{ThreadID: "thread-1", TurnID: "turn-1"},
				},
			}
			backends := map[string]AgentBackend{
				"antigravity": agyBackend,
				"claude":      claudeBackend,
			}
			if tt.declareCodex {
				backends["codex"] = codexBackend
			}

			sessions := &fakeSessionStore{sessionID: 91}
			ws := &implementationReviewWorkspace{attachmentValidatorWorkspace: attachmentValidatorWorkspace{reviewMutationWorkspace: reviewMutationWorkspace{
				fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "stage-model-test"}},
				heads:                []string{"head"},
			}}}
			r, err := NewRunner(Dependencies{
				ProcessSource:     emptyProcessSource,
				Workflow:          config.Workflow{Config: cfg, Prompt: "Complete the issue."},
				Workspace:         ws,
				AgentBackends:     backends,
				Store:             sessions,
				SecurityAuditRoot: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			issue := connector.Issue{ID: "wi_example", Identifier: "owner/repository#1"}
			var runErr error
			var valResult gate.ValidatorResult
			auditCompleteCalls := 0
			switch tt.stage {
			case RoleValidator:
				valResult, runErr = r.Validate(t.Context(), testValidatorRequest(issue))
			case RoleReview:
				req := testValidatorRequest(issue)
				req.implementationReview = true
				req.retainedReview = &retainedReviewWorkspace{backend: ws, info: ws.info}
				req.Diff = &connector.ValidationDiff{Repository: "owner/repository", BaseSHA: "base", HeadSHA: "head", Digest: "sha256:diff", Patch: "+change"}
				req.NativeVersion = &tracker.ChangeVersion{ID: "ver_1", ChangeID: "chg_1", ChangeVersionInput: tracker.ChangeVersionInput{Repository: "owner/repository", BaseSHA: "base", HeadSHA: "head"}}
				req.NativeVersion.Policy.Gates.AutomatedReview = gate.AutomatedReviewRequired
				valResult, runErr = r.Validate(t.Context(), req)
			case RoleSecurityAudit:
				if tt.nativeAudit {
					auditRoot := t.TempDir()
					r.securityAuditRoot = auditRoot
					exec := &nativeSecurityAuditTestExecution{
						workspace: func() string { return auditRoot },
					}
					exec.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
					var approved bool
					approved, runErr = r.auditNativeChange(t.Context(), RunRequest{Issue: issue, Execution: exec})
					if approved || exec.audit != nil {
						t.Fatalf("auditNativeChange() approved=%t audit=%+v, want false/nil", approved, exec.audit)
					}
					break
				}
				auditReq := SecurityAuditRequest{
					Issue: issue,
					Snapshot: securityaudit.Snapshot{
						ProjectID: "prj_example", IssueID: issue.ID, Repository: "owner/repository",
						BaseSHA: "base", HeadSHA: "head", Diff: "+change",
					},
					complete: func(context.Context, SecurityAuditExecution) error {
						auditCompleteCalls++
						return nil
					},
				}
				if tt.landingReservation != nil {
					auditReq.landing = true
					auditReq.usageExecution = &capacityTestExecution{reservation: tt.landingReservation}
				}
				var auditExec SecurityAuditExecution
				auditExec, runErr = r.Audit(t.Context(), auditReq)
				if runErr == nil && auditExec.Result.Verdict != securityaudit.VerdictPass {
					t.Fatalf("security_audit verdict = %q, want pass", auditExec.Result.Verdict)
				}
			}

			if tt.wantErr {
				if runErr == nil {
					t.Fatalf("%s unexpectedly succeeded (result=%+v)", tt.stage, valResult)
				}
				if tt.wantErrIs != nil && !errors.Is(runErr, tt.wantErrIs) {
					t.Fatalf("%s error = %v, want %v", tt.stage, runErr, tt.wantErrIs)
				}
				if tt.wantErrContain != "" && !strings.Contains(runErr.Error(), tt.wantErrContain) {
					t.Fatalf("%s error = %v, want substring %q", tt.stage, runErr, tt.wantErrContain)
				}
				if agyBackend.calls != 0 || claudeBackend.calls != 0 || codexBackend.calls != tt.wantCodexCalls {
					t.Fatalf("backend calls on error: agy=%d claude=%d codex=%d, want 0/0/%d", agyBackend.calls, claudeBackend.calls, codexBackend.calls, tt.wantCodexCalls)
				}
				if tt.wantCodexCalls == 0 && sessions.startCalls != 0 {
					t.Fatalf("session unexpectedly started on fail-closed error: startCalls=%d started=%+v", sessions.startCalls, sessions.started)
				}
				if auditCompleteCalls != 0 {
					t.Fatalf("security_audit complete callback unexpectedly invoked %d times on fail-closed error", auditCompleteCalls)
				}
				return
			}

			if runErr != nil {
				t.Fatalf("%s error = %v", tt.stage, runErr)
			}
			if tt.stage != RoleSecurityAudit && valResult.Verdict != gate.ValidatorVerdictPass {
				t.Fatalf("validator verdict = %q, want pass", valResult.Verdict)
			}
			if tt.stage == RoleSecurityAudit && auditCompleteCalls != 1 {
				t.Fatalf("security_audit complete calls = %d, want 1", auditCompleteCalls)
			}
			if codexBackend.calls != 1 || agyBackend.calls != 0 || claudeBackend.calls != 0 {
				t.Fatalf("backend calls = codex:%d agy:%d claude:%d, want 1/0/0", codexBackend.calls, agyBackend.calls, claudeBackend.calls)
			}
			if codexBackend.request.Model != tt.wantModel {
				t.Fatalf("codex request model = %q, want %q", codexBackend.request.Model, tt.wantModel)
			}
			if sessions.started.AgentBackendID != "codex" || sessions.started.RequestedModel != tt.wantModel {
				t.Fatalf("session start = backend:%q requested:%q, want codex/%q", sessions.started.AgentBackendID, sessions.started.RequestedModel, tt.wantModel)
			}
			if sessions.finished.Model != tt.wantModel || sessions.finished.RuntimeIdentity.ResolvedModel.Value != tt.wantModel {
				t.Fatalf("session finish = model:%q resolved:%q, want %q", sessions.finished.Model, sessions.finished.RuntimeIdentity.ResolvedModel.Value, tt.wantModel)
			}
		})
	}

	t.Run("recovered review and validator steps verify configured stage identity", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			step             string
			previousIdentity *agentidentity.Identity
			wantCodexCalls   int
		}{
			{
				name: "review skips prior fallback identity and executes codex",
				step: RoleReview,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("antigravity", config.AgentBackendAntigravity, "default", RoleReview, "provider_default", "", "", "", time.Now()).
						Merge(agentidentity.RuntimeUpdate("provider_default", "", "", "", time.Now()))
					return &id
				}(),
				wantCodexCalls: 1,
			},
			{
				name:             "review skips prior step without session finalization and executes codex",
				step:             RoleReview,
				previousIdentity: nil,
				wantCodexCalls:   1,
			},
			{
				name: "review refuses retained pass with configured-only provenance resolved model",
				step: RoleReview,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.review", RoleReview, targetModel, "", "", "", time.Now()).
						Merge(agentidentity.Identity{ResolvedModel: agentidentity.NewValue(targetModel, agentidentity.ProvenanceConfigured)})
					return &id
				}(),
				wantCodexCalls: 1,
			},
			{
				name: "review reuses prior step with matching codex identity",
				step: RoleReview,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.review", RoleReview, targetModel, "", "", "", time.Now()).
						Merge(agentidentity.RuntimeUpdate(targetModel, "openai", "medium", "", time.Now()))
					return &id
				}(),
				wantCodexCalls: 0,
			},
			{
				name: "validator skips prior fallback identity and executes codex",
				step: RoleValidator,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("antigravity", config.AgentBackendAntigravity, "default", RoleValidator, "provider_default", "", "", "", time.Now()).
						Merge(agentidentity.RuntimeUpdate("provider_default", "", "", "", time.Now()))
					return &id
				}(),
				wantCodexCalls: 1,
			},
			{
				name: "validator refuses retained pass with configured-only provenance resolved model",
				step: RoleValidator,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", RoleValidator, targetModel, "", "", "", time.Now()).
						Merge(agentidentity.Identity{ResolvedModel: agentidentity.NewValue(targetModel, agentidentity.ProvenanceConfigured)})
					return &id
				}(),
				wantCodexCalls: 1,
			},
			{
				name: "validator reuses prior step with matching codex identity",
				step: RoleValidator,
				previousIdentity: func() *agentidentity.Identity {
					id := agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", RoleValidator, targetModel, "", "", "", time.Now()).
						Merge(agentidentity.RuntimeUpdate(targetModel, "openai", "medium", "", time.Now()))
					return &id
				}(),
				wantCodexCalls: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cfg := config.Default()
				cfg.Tracker.Kind = config.TrackerHubNative
				cfg.Gate.SecurityAudit.Enabled = false
				cfg.Gate.AutomatedReview = gate.AutomatedReviewOff
				cfg.Gate.Validator.Enabled = false
				if tc.step == RoleReview {
					cfg.Gate.AutomatedReview = gate.AutomatedReviewRequired
				} else {
					cfg.Gate.Validator.Enabled = true
				}
				cfg.Agents.Backends = []config.AgentBackend{
					{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
					{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
				}
				cfg.Agents.Routes = []config.AgentRoute{
					{Name: "default", Role: RoleCode, Backend: "antigravity", Model: "gemini-4-neon-medium", Default: true},
				}
				cfg.Agents.ModelSelection = config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						RoleValidator: {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
						RoleReview:    {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
					},
				}
				codexBackend := &catalogValidatorBackend{
					models: codexCatalog,
					fakeCodexClient: fakeCodexClient{
						updates: []AgentUpdate{
							{Type: AgentUpdateTurnStarted, ThreadID: "thread-1", TurnID: "turn-1"},
							{Type: AgentUpdateRuntimeIdentity, RuntimeIdentity: agentidentity.Identity{
								BackendID:     "codex",
								BackendKind:   config.AgentBackendCodex,
								ResolvedModel: agentidentity.NewValue(targetModel, agentidentity.ProvenanceRuntime),
							}},
							{Type: AgentUpdateMessageDelta, ThreadID: "thread-1", Delta: `{"verdict":"pass","score":1,"summary":"verified"}`},
							{Type: AgentUpdateTurnCompleted, ThreadID: "thread-1", TurnID: "turn-1"},
						},
						result: AgentTurnResult{ThreadID: "thread-1", TurnID: "turn-1"},
					},
				}
				ws := &implementationReviewWorkspace{attachmentValidatorWorkspace: attachmentValidatorWorkspace{reviewMutationWorkspace: reviewMutationWorkspace{
					fakeWorkspaceBackend: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "stage-recovery-test"}},
					heads:                []string{"head"},
				}}}
				sessions := &fakeSessionStore{sessionID: 91}
				r, err := NewRunner(Dependencies{
					ProcessSource: emptyProcessSource,
					Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the issue."},
					Workspace:     ws,
					AgentBackends: map[string]AgentBackend{"antigravity": &fakeCodexClient{}, "codex": codexBackend},
					Store:         sessions,
				})
				if err != nil {
					t.Fatalf("NewRunner() error = %v", err)
				}
				events := []string{}
				exec := &receiptReviewExecution{implementationReviewExecution: &implementationReviewExecution{events: &events}}
				exec.recovery.Issue = tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example", WorkItemID: "wi_example"}}
				var input NativeValidation
				if tc.step == RoleReview {
					input, err = exec.ReviewVersion(t.Context())
				} else {
					input, err = exec.ValidatorVersion(t.Context())
				}
				if err != nil {
					t.Fatalf("version input error = %v", err)
				}
				binding, err := validationStepBinding(exec, input, tc.step)
				if err != nil {
					t.Fatalf("validationStepBinding() error = %v", err)
				}
				binding.Validator = &gate.ValidatorResult{Submitted: true, Verdict: gate.ValidatorVerdictPass, Score: 1, SessionID: 55, VersionID: input.Version.ID, HeadSHA: input.Version.HeadSHA, Summary: "prior pass"}
				if tc.previousIdentity != nil {
					binding.SessionFinalization = &sessionmodel.Finalization{
						SessionID: 55,
						Finish:    sessionmodel.SessionFinish{FinalState: FinalStateCompleted, RuntimeIdentity: *tc.previousIdentity},
					}
				}
				if err := exec.RecordStep(t.Context(), binding); err != nil {
					t.Fatalf("RecordStep() error = %v", err)
				}
				req := RunRequest{
					Execution:      exec,
					Issue:          connector.Issue{ID: "wi_example", Identifier: "prj_example#1"},
					retainedReview: &retainedReviewWorkspace{backend: ws, info: ws.info},
				}
				if tc.step == RoleReview {
					approved, err := r.reviewNativeChange(t.Context(), req)
					if err != nil || !approved {
						t.Fatalf("reviewNativeChange() approved=%t err=%v, want true/nil", approved, err)
					}
				} else {
					if err := r.validateNativeChange(t.Context(), req); err != nil {
						t.Fatalf("validateNativeChange() err = %v", err)
					}
				}
				if codexBackend.calls != tc.wantCodexCalls {
					t.Fatalf("codex calls = %d, want %d", codexBackend.calls, tc.wantCodexCalls)
				}
			})
		}
	})

	t.Run("chunked security_audit fails closed when an earlier chunk reports mismatched model", func(t *testing.T) {
		t.Parallel()
		chunkModels := []string{"provider_default", targetModel}
		var calls int
		chunkBackend := &chunkModelAuditBackend{
			models: codexCatalog,
			run: func(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
				idx := calls
				calls++
				model := targetModel
				if idx < len(chunkModels) {
					model = chunkModels[idx]
				}
				for _, update := range []AgentUpdate{
					{Type: AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: time.Now()}},
					{Type: AgentUpdateTurnStarted, ThreadID: "thread-chunk", TurnID: "turn-chunk"},
					{Type: AgentUpdateRuntimeIdentity, RuntimeIdentity: agentidentity.Identity{
						BackendID:     "codex",
						BackendKind:   config.AgentBackendCodex,
						ResolvedModel: agentidentity.NewValue(model, agentidentity.ProvenanceRuntime),
					}},
					{Type: AgentUpdateMessageDelta, ThreadID: "thread-chunk", Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`},
					{Type: AgentUpdateTurnCompleted, ThreadID: "thread-chunk", TurnID: "turn-chunk"},
				} {
					onUpdate(update)
				}
				return AgentTurnResult{ThreadID: "thread-chunk", TurnID: "turn-chunk"}, nil
			},
		}
		cfg := config.Default()
		cfg.Gate.SecurityAudit.Enabled = true
		cfg.Agents.Backends = []config.AgentBackend{
			{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
		}
		cfg.Agents.Routes = []config.AgentRoute{
			{Name: "default", Role: RoleCode, Backend: "codex", Default: true},
		}
		cfg.Agents.ModelSelection = config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				RoleSecurityAudit: {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
			},
		}
		r, err := NewRunner(Dependencies{
			ProcessSource:     emptyProcessSource,
			Workflow:          config.Workflow{Config: cfg, Prompt: "Complete the issue."},
			Workspace:         &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "chunk-audit-test"}},
			AgentBackends:     map[string]AgentBackend{"codex": chunkBackend},
			Store:             &fakeSessionStore{sessionID: 92},
			SecurityAuditRoot: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewRunner() error = %v", err)
		}
		completeCalls := 0
		snapshot := securityaudit.Snapshot{
			ProjectID:  "prj_example",
			IssueID:    "wi_example",
			Repository: "owner/repository",
			BaseSHA:    "base",
			HeadSHA:    "head",
			Diff:       "diff --git a/a.go b/a.go\n@@ -0,0 +1 @@\n+caller\n" + strings.Repeat("+record\n", 80000) + "diff --git a/b.go b/b.go\n@@ -0,0 +1 @@\n+unchecked helper\n",
		}
		_, err = r.Audit(t.Context(), SecurityAuditRequest{
			Issue:    connector.Issue{ID: "wi_example", Identifier: "owner/repository#1"},
			Snapshot: snapshot,
			complete: func(context.Context, SecurityAuditExecution) error {
				completeCalls++
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), `executed on model "provider_default" instead of configured model "gpt-6.2-astra"`) {
			t.Fatalf("Audit() error = %v, want chunk-0 model mismatch error", err)
		}
		if calls != 1 {
			t.Fatalf("chunk calls = %d, want 1 (must stop on chunk 0 mismatch before chunk 1 can overwrite identity)", calls)
		}
		if completeCalls != 0 {
			t.Fatalf("complete calls = %d, want 0", completeCalls)
		}
	})

	t.Run("triage fails closed when explicit stage backend cannot run read-only", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name           string
			issueState     string
			includeCodex   bool
			stages         map[string]config.ModelSelectionStage
			wantErrContain string
		}{
			{
				name:         "code stage on antigravity without routine stage fails closed instead of substituting available routine codex",
				issueState:   "Todo",
				includeCodex: true,
				stages: map[string]config.ModelSelectionStage{
					RoleCode: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
				},
				wantErrContain: "does not support read-only execution",
			},
			{
				name:         "rework stage on antigravity without routine stage fails closed instead of substituting available routine codex",
				issueState:   "Rework",
				includeCodex: true,
				stages: map[string]config.ModelSelectionStage{
					RoleCode: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
				},
				wantErrContain: "does not support read-only execution",
			},
			{
				name:         "code stage on antigravity with routine stage codex omitted from detent.yaml fails closed",
				issueState:   "Todo",
				includeCodex: false,
				stages: map[string]config.ModelSelectionStage{
					RoleCode:    {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
					RoleRoutine: {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
				},
				wantErrContain: "not configured in detent.yaml",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cfg := config.Default()
				cfg.Agents.Backends = []config.AgentBackend{
					{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
					{ID: "claude", Kind: config.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
				}
				cfg.Agents.Routes = []config.AgentRoute{
					{Name: "default", Role: RoleCode, Backend: "antigravity", Model: "gemini-4-neon-medium", Default: true},
				}
				agyBackend := &fakeCodexClient{}
				claudeBackend := &fakeCodexClient{}
				codexBackend := &fakeCodexClient{}
				backends := map[string]AgentBackend{"antigravity": agyBackend, "claude": claudeBackend}
				if tc.includeCodex {
					cfg.Agents.Backends = append(cfg.Agents.Backends, config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"})
					cfg.Agents.Routes = append(cfg.Agents.Routes, config.AgentRoute{Name: "routine", Role: RoleRoutine, Backend: "codex", Model: targetModel})
					backends["codex"] = codexBackend
				}
				cfg.Agents.ModelSelection = config.ModelSelection{
					Enabled: new(true),
					Stages:  tc.stages,
				}
				sessions := &fakeSessionStore{sessionID: 93}
				r, err := NewRunner(Dependencies{
					ProcessSource:     emptyProcessSource,
					Workflow:          config.Workflow{Config: cfg, Prompt: "Complete the issue."},
					Workspace:         &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "triage-fail-closed"}},
					AgentBackends:     backends,
					Store:             sessions,
					SecurityAuditRoot: t.TempDir(),
				})
				if err != nil {
					t.Fatalf("NewRunner() error = %v", err)
				}
				_, err = r.Run(t.Context(), RunRequest{
					Issue:         connector.Issue{ID: "wi_example", Identifier: "owner/repository#1", State: tc.issueState},
					Mode:          RunModeTriage,
					TriageContext: "stalled evidence",
				})
				if !errors.Is(err, ErrMissingAgentBackend) || !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("Run(triage) error = %v, want ErrMissingAgentBackend containing %q", err, tc.wantErrContain)
				}
				if agyBackend.calls != 0 || claudeBackend.calls != 0 || codexBackend.calls != 0 {
					t.Fatalf("backend calls on fail-closed triage = agy:%d claude:%d codex:%d, want 0/0/0", agyBackend.calls, claudeBackend.calls, codexBackend.calls)
				}
				if sessions.startCalls != 0 {
					t.Fatalf("sessions started on fail-closed triage = %d, want 0", sessions.startCalls)
				}
			})
		}
	})
}

type chunkModelAuditBackend struct {
	models []AgentModel
	run    func(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error)
}

func (b *chunkModelAuditBackend) ListModels(context.Context, AgentProcessRequest) ([]AgentModel, error) {
	return append([]AgentModel(nil), b.models...), nil
}

func (b *chunkModelAuditBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	return b.run(ctx, req, onUpdate)
}
