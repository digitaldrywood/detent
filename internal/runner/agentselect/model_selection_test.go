package agentselect

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
)

func selectionCatalog() []AgentModel {
	return []AgentModel{
		{ID: "gpt-6.1-sol", Model: "gpt-6.1-sol", SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "gpt-5.6-sol", Model: "gpt-5.6-sol", SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{ID: "gpt-6-astra", Model: "gpt-6-astra", Default: true, SupportedReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}},
	}
}

func TestCustomSelectionSettings(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		mutate                    func(*config.ModelSelection)
		kind, role, model, effort string
	}{
		{name: "disabled", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, model: "", effort: ""},
		{name: "cleared eligible backends", mutate: func(p *config.ModelSelection) { p.BackendKinds = &[]string{} }, model: "", effort: ""},
		{name: "custom backend excluded", kind: config.AgentBackendClaudeCode, model: "", effort: ""},
		{name: "cleared fallback", mutate: func(p *config.ModelSelection) { p.FallbackOrder = &[]string{} }, model: "gpt-5.6-sol", effort: "medium"},
		{name: "stage defaults", mutate: func(p *config.ModelSelection) {
			p.Stages = map[string]config.ModelSelectionStage{"merge": {Model: new("complex"), Effort: new("high")}}
		}, role: "merge", model: "gpt-6-astra", effort: "high"},
		{name: "role rule", mutate: func(p *config.ModelSelection) {
			p.Rules = &[]config.ModelSelectionRule{{Name: "merge-complex", Roles: []string{"merge"}, Level: "complex", Selector: selector.Selector{Fields: []selector.FieldEquals{{Name: "Complex", Value: "yes"}}}}}
		}, role: "merge", model: "gpt-6-astra", effort: "medium"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection.Preset = new("sol_first")
			if tt.mutate != nil {
				tt.mutate(&cfg.Agents.ModelSelection)
			}
			kind, role := tt.kind, tt.role
			if kind == "" {
				kind = config.AgentBackendCodex
			}
			if role == "" {
				role = roleCode
			}
			backend := &catalogAgentBackend{models: selectionCatalog()}
			got := Resolve(context.Background(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: connector.Issue{Fields: map[string]string{"Complex": "yes"}}},
				Role:             role,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: kind},
				Backend:          backend,
			})
			if got.Err != nil || got.Model != tt.model || got.Effort != tt.effort {
				t.Fatalf("selection=%+v", got)
			}
		})
	}
}

func TestAutomaticModelSelection(t *testing.T) {
	for _, tt := range []struct {
		name, body, role, label, base, projectEffort, model, effort string
		cloud                                                       bool
	}{
		{name: "cloud code high", cloud: true, body: "effort: high", model: "gpt-6.1-sol", effort: "high"},
		{name: "cloud plan clamps high", cloud: true, role: rolePlan, body: "effort: high", model: "gpt-6-astra", effort: "low"},
		{name: "cloud validator clamps high", cloud: true, role: roleValidator, body: "effort: high", model: "gpt-6-astra", effort: "medium"},
		{name: "cloud complex stays sol", cloud: true, label: "complexity:complex", body: "effort: high", model: "gpt-6.1-sol", effort: "high"},
		{name: "cloud very complex clamps high", cloud: true, label: "complexity:very-complex", body: "effort: high", model: "gpt-6-astra", effort: "medium"},
		{name: "missing metadata", model: "gpt-5.6-sol", effort: "medium"},
		{name: "generic enhancement", label: "enhancement", model: "gpt-5.6-sol", effort: "medium"},
		{name: "high effort", body: "effort: high", model: "gpt-5.6-sol", effort: "medium"},
		{name: "complex metadata", label: "complexity:complex", model: "gpt-6-astra", effort: "medium"},
		{name: "very complex", label: "complexity:very-complex", model: "gpt-6-astra", effort: "high"},
		{name: "model only", body: "model: gpt-6-astra", model: "gpt-6-astra", effort: "medium"},
		{name: "explicit low", body: "effort: low", label: "complexity:very-complex", model: "gpt-6-astra", effort: "low"},
		{name: "xhigh signal", body: "effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "max signal", body: "effort: max", model: "gpt-5.6-sol", effort: "medium"},
		{name: "both explicit", body: "model: gpt-5.6-sol\neffort: max", label: "complexity:very-complex", model: "gpt-5.6-sol", effort: "high"},
		{name: "role fields", body: "model: gpt-6-astra\neffort: high\ncode:\n  model: gpt-5.6-sol\n  effort: low", model: "gpt-5.6-sol", effort: "low"},
		{name: "role model issue effort", body: "effort: xhigh\ncode:\n  model: gpt-5.6-sol", model: "gpt-5.6-sol", effort: "medium"},
		{name: "role effort issue model", body: "model: gpt-5.6-sol\ncode:\n  effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "code inherited in rework", role: "rework", body: "code:\n  model: gpt-6-astra\n  effort: low", model: "gpt-6-astra", effort: "low"},
		{name: "entering rework", role: "rework", model: "gpt-5.6-sol", effort: "medium"},
		{name: "routine stays normal", role: roleRoutine, label: "complexity:very-complex", body: "effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "merge stays normal", role: "merge", label: "complexity:very-complex", model: "gpt-5.6-sol", effort: "medium"},
		{name: "validator stays normal", role: roleValidator, label: "complexity:complex", model: "gpt-5.6-sol", effort: "medium"},
		{name: "role specific merge signal", role: "merge", body: "merge:\n  effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "route pin", base: "gpt-5.6-sol", label: "complexity:very-complex", model: "gpt-5.6-sol", effort: "high"},
		{name: "issue wins route", base: "gpt-6-astra", body: "model: gpt-5.6-sol", model: "gpt-5.6-sol", effort: "medium"},
		{name: "project effort not complexity", projectEffort: "xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "issue effort wins project", projectEffort: "high", body: "effort: low", model: "gpt-5.6-sol", effort: "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
			if tt.cloud {
				cfg.Agents.ModelSelection = config.ResolveCloudModelSelection(config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-6.1-sol"), Levels: map[string]config.ModelSelectionDefaults{
					"normal": {Effort: new("high")}, "complex": {Model: new("normal"), Effort: new("high")}, "very_complex": {Effort: new("medium")},
				}, Stages: map[string]config.ModelSelectionStage{
					rolePlan: {Model: new("complex"), Effort: new("low"), IssueComplexity: new(false)}, roleValidator: {Model: new("complex"), Effort: new("medium")},
				}}, config.ModelSelection{})
			}
			cfg.Agent.Effort.Code = tt.projectEffort
			issue := connector.Issue{Priority: new(1), State: "Rework"}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			if tt.label != "" {
				issue.Labels = []string{tt.label}
			}
			backend := &catalogAgentBackend{models: selectionCatalog(), defaultModel: "gpt-6-astra"}
			role := tt.role
			if role == "" {
				role = roleCode
			}
			got := Resolve(context.Background(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Process:          testProcessRequest{Workspace: t.TempDir()},
				BaseModel:        tt.base,
				Role:             role,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
			})
			if got.Err != nil || got.Model != tt.model || got.Effort != tt.effort {
				t.Fatalf("selection = %+v, want %s %s", got, tt.model, tt.effort)
			}
			if backend.defaultCalls != 0 || backend.calls != 1 {
				t.Fatalf("catalog/default calls = %d/%d", backend.calls, backend.defaultCalls)
			}
			if got.Selection.Reason == "" || got.Selection.ModelSource == "" || got.Selection.EffortSource == "" {
				t.Fatalf("missing provenance: %+v", got.Selection)
			}
		})
	}
}

func TestAutomaticModelSelectionFailures(t *testing.T) {
	for _, tt := range []struct {
		name, body, unavailable     string
		wantErrorDetail             string
		catalog                     []AgentModel
		catalogErr                  error
		fallbackReason              string
		fallback, failure, rejected bool
		clearFallbackOrder          bool
	}{
		{name: "Astra unavailable", catalog: selectionCatalog()[1:2], fallback: true},
		{name: "Astra retired", catalog: []AgentModel{selectionCatalog()[1], {ID: "gpt-6-astra", Upgrade: "replacement"}}, fallback: true},
		{name: "neither available", failure: true},
		{name: "catalog unavailable", catalogErr: errors.New("catalog transport details"), fallback: true, fallbackReason: "automatic model selection: model catalog unavailable: catalog transport details"},
		{name: "catalog unavailable with fail configured", catalogErr: errors.New("catalog transport details"), unavailable: "fail", failure: true, wantErrorDetail: "catalog transport details"},
		{name: "catalog unavailable with empty fallback order", catalogErr: errors.New("catalog transport details"), clearFallbackOrder: true, failure: true, wantErrorDetail: "catalog transport details"},
		{name: "catalog unavailable with explicit model", catalogErr: errors.New("catalog transport details"), body: "model: gpt-6-astra", failure: true, wantErrorDetail: "catalog transport details"},
		{name: "fail configured", catalog: selectionCatalog()[1:2], unavailable: "fail", failure: true},
		{name: "invalid explicit model", catalog: selectionCatalog(), body: "model: absent", rejected: true},
		{name: "invalid explicit effort", catalog: selectionCatalog(), body: "effort: absent", rejected: true},
		{name: "invalid role inherits global effort", catalog: selectionCatalog(), body: "effort: low\ncode:\n  effort: absent", rejected: true},
		{name: "malformed override", catalog: selectionCatalog(), body: "unknown: value", failure: true, rejected: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
			if tt.unavailable != "" {
				cfg.Agents.ModelSelection.Unavailable = &tt.unavailable
			}
			if tt.clearFallbackOrder {
				cfg.Agents.ModelSelection.FallbackOrder = &[]string{}
			}
			issue := connector.Issue{Labels: []string{"complexity:complex"}}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			backend := &catalogAgentBackend{models: tt.catalog, err: tt.catalogErr}
			got := Resolve(context.Background(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
			})
			if (got.Err != nil) != tt.failure || (len(got.Rejections) > 0) != tt.rejected {
				t.Fatalf("selection = %+v", got)
			}
			if (got.Selection.FallbackReason != "") != tt.fallback {
				t.Fatalf("fallback = %+v", got.Selection)
			}
			if tt.fallbackReason != "" && got.Selection.FallbackReason != tt.fallbackReason {
				t.Fatalf("fallback reason = %q, want %q", got.Selection.FallbackReason, tt.fallbackReason)
			}
			if tt.fallback && (got.Model != "gpt-5.6-sol" || got.Selection.RequestedModel != "gpt-6-astra") {
				t.Fatalf("fallback identity = %+v", got)
			}
			if tt.wantErrorDetail != "" && (got.Err == nil || !strings.Contains(got.Err.Error(), tt.wantErrorDetail)) {
				t.Fatalf("selection error = %v, want containing %q", got.Err, tt.wantErrorDetail)
			}
		})
	}
}

type catalogResponseError struct {
	message string
	body    string
}

func (e *catalogResponseError) Error() string { return e.message + ": " + e.body }

func (e *catalogResponseError) BackendErrorMessage() string { return e.message }

func TestCatalogErrorDiagnosticOmitsResponseBodyAndBoundsMessage(t *testing.T) {
	t.Parallel()

	secret := strings.Repeat("é", 300)
	for _, tc := range []struct {
		name         string
		message      string
		want         string
		wantSuffix   string
		wantMaxBytes int
	}{
		{name: "bounded backend message", message: "models/list rejected " + secret, want: "models/list rejected", wantSuffix: "...", wantMaxBytes: 515},
		{name: "empty backend message", want: "backend returned a model catalog error without diagnostic detail"},
		{name: "whitespace backend message", message: " \n\t ", want: "backend returned a model catalog error without diagnostic detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := CatalogErrorDiagnostic(&catalogResponseError{message: tc.message, body: `{"token":"private"}`})
			if strings.Contains(got, "private") || !strings.Contains(got, tc.want) || !strings.HasSuffix(got, tc.wantSuffix) || strings.ToValidUTF8(got, "") != got {
				t.Fatalf("CatalogErrorDiagnostic() = %q", got)
			}
			if tc.wantMaxBytes > 0 && len(got) > tc.wantMaxBytes {
				t.Fatalf("CatalogErrorDiagnostic() bytes = %d, want <= %d", len(got), tc.wantMaxBytes)
			}
		})
	}
}

func TestCatalogErrorDiagnosticPreservesJoinedCauses(t *testing.T) {
	t.Parallel()

	responseErr := &catalogResponseError{message: "model/list response: invalid response id", body: `{"token":"private"}`}
	closeErr := errors.New("close codex app-server transport: context deadline exceeded")
	got := CatalogErrorDiagnostic(errors.Join(responseErr, closeErr))
	for _, want := range []string{responseErr.message, closeErr.Error()} {
		if !strings.Contains(got, want) {
			t.Fatalf("CatalogErrorDiagnostic() = %q, want containing %q", got, want)
		}
	}
	if strings.Contains(got, "private") {
		t.Fatalf("CatalogErrorDiagnostic() = %q, want response body omitted", got)
	}
}

func TestConfiguredEffortCeiling(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		effort string
		resume bool
		want   string
	}{
		{name: "legacy xhigh", effort: "xhigh", want: "low"},
		{name: "legacy max", effort: "max", want: "low"},
		{name: "supported high", effort: "high", want: "low"},
		{name: "resumed legacy xhigh", effort: "xhigh", resume: true, want: "low"},
		{name: "resumed operator reduction", effort: "medium", resume: true, want: "low"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-6-astra"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("low")}}}
			req := SelectionRequest{Issue: connector.Issue{Description: "```detent-agent\nschema: 1\neffort: " + test.effort + "\n```"}}
			if test.resume {
				identity := agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-6-astra", "", "xhigh", "", time.Now())
				req.Resume = true
				req.ResumeState = store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity}
			}
			backend := &catalogAgentBackend{models: selectionCatalog()}
			got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: req,
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
				CacheAttempt:     true,
			})
			if got.Err != nil || got.Model != "gpt-6-astra" || got.Effort != test.want {
				t.Fatalf("selection = %+v, want Astra effort %s", got, test.want)
			}
		})
	}
}

func TestResumeCatalogFailureDoesNotCreateIssueRejection(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
	identity := agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-6-astra", "", "xhigh", "", time.Now())
	req := SelectionRequest{
		Issue:       connector.Issue{Description: "```detent-agent\nschema: 1\neffort: medium\n```"},
		Resume:      true,
		ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity},
	}
	diagnostic := errors.New("stderr: failed to initialize sqlite state runtime")
	got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		SelectionRequest: req,
		Role:             roleCode,
		Config:           cfg,
		BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
		Backend:          &catalogAgentBackend{err: diagnostic},
		CacheAttempt:     true,
	})
	if got.Err == nil || !strings.Contains(got.Err.Error(), diagnostic.Error()) {
		t.Fatalf("attempt error = %v, want diagnostic %q", got.Err, diagnostic)
	}
	if len(got.Rejections) != 0 {
		t.Fatalf("public rejections = %#v, want none for instance-owned catalog failure", got.Rejections)
	}
}

func TestUltracodeEffortCeiling(t *testing.T) {
	t.Parallel()
	for _, resume := range []bool{false, true} {
		cfg := config.Default()
		cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
		cfg.Agent.Effort.Code = "ultracode"
		req := SelectionRequest{}
		if resume {
			req.Resume = true
			req.ResumeState = store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-5.6-sol", "", "ultracode", "", time.Now())}
		}
		catalog := selectionCatalog()
		catalog[0].SupportedReasoningEfforts = append(catalog[0].SupportedReasoningEfforts, "ultracode")
		got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
			SelectionRequest: req,
			Role:             roleCode,
			Config:           cfg,
			BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
			Backend:          &catalogAgentBackend{models: catalog},
			CacheAttempt:     true,
		})
		if got.Err != nil || got.Effort != "medium" {
			t.Fatalf("resume=%t selection=%+v, want medium effort", resume, got)
		}
	}
}

func TestEffortCeilingPolicyBoundaries(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		mutate          func(*config.ModelSelection)
		body            string
		role            string
		kind            string
		catalog         []AgentModel
		resume          bool
		catalogErr      error
		wantDetail      string
		wantNoRejection bool
		want            string
		wantError       bool
	}{
		{name: "policy permits xhigh", mutate: func(p *config.ModelSelection) {
			p.Levels = map[string]config.ModelSelectionDefaults{"normal": {Effort: new("xhigh")}}
		}, body: "effort: xhigh", want: "xhigh"},
		{name: "stage permits xhigh", mutate: func(p *config.ModelSelection) {
			p.Stages = map[string]config.ModelSelectionStage{"merge": {Effort: new("xhigh")}}
		}, role: "merge", body: "effort: xhigh", want: "xhigh"},
		{name: "other stage does not raise ceiling", mutate: func(p *config.ModelSelection) {
			p.Stages = map[string]config.ModelSelectionStage{"merge": {Effort: new("xhigh")}}
		}, body: "effort: xhigh", want: "medium"},
		{name: "disabled", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, body: "model: gpt-6-astra\neffort: max", want: "max"},
		{name: "disabled catalog unavailable", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, body: "model: gpt-6-astra", catalogErr: errors.New("initialize failed without automatic selection"), wantDetail: "initialize failed without automatic selection", wantError: true, wantNoRejection: true},
		{name: "excluded backend", kind: config.AgentBackendClaudeCode, body: "model: gpt-6-astra\neffort: xhigh", want: "xhigh"},
		{name: "fallback stays bounded", catalog: selectionCatalog()[1:2], body: "effort: xhigh", want: "medium"},
		{name: "resume no issue override", resume: true, want: "medium"},
		{name: "resume role override", resume: true, body: "code:\n  effort: low", want: "low"},
		{name: "resume unknown effort falls back", resume: true, body: "effort: unknown", want: "medium"},
		{name: "resume changed effort catalog unavailable", resume: true, catalogErr: errors.New("initialize failed during resume"), wantDetail: "initialize failed during resume", wantError: true, wantNoRejection: true},
		{name: "resume changed effort unsupported", resume: true, catalog: []AgentModel{{ID: "gpt-6-astra", Model: "gpt-6-astra", SupportedReasoningEfforts: []string{"xhigh"}}}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first")}
			if test.mutate != nil {
				test.mutate(&cfg.Agents.ModelSelection)
			}
			req := SelectionRequest{}
			if test.body != "" {
				req.Issue.Description = "```detent-agent\nschema: 1\n" + test.body + "\n```"
			}
			if test.resume {
				req.Resume = true
				req.ResumeState = store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-6-astra", "", "xhigh", "", time.Now())}
			}
			catalog := test.catalog
			if catalog == nil {
				catalog = selectionCatalog()
			}
			role, kind := test.role, test.kind
			if role == "" {
				role = roleCode
			}
			if kind == "" {
				kind = config.AgentBackendCodex
			}
			backend := &catalogAgentBackend{models: catalog, err: test.catalogErr}
			got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: req,
				Role:             role,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: kind},
				Backend:          backend,
				CacheAttempt:     true,
			})
			if (got.Err != nil) != test.wantError || !test.wantError && got.Effort != test.want {
				t.Fatalf("selection=%+v want effort=%s error=%v", got, test.want, test.wantError)
			}
			if test.wantDetail != "" && (got.Err == nil || !strings.Contains(got.Err.Error(), test.wantDetail)) {
				t.Fatalf("selection error = %v, want containing %q", got.Err, test.wantDetail)
			}
			if test.wantNoRejection && len(got.Rejections) != 0 {
				t.Fatalf("rejections = %#v, want no issue override rejection for catalog infrastructure failure", got.Rejections)
			}
		})
	}
}

func testIssueConfigurationErrorClassification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		effort            string
		catalogError      error
		wantConfiguration bool
		wantError         bool
	}{
		{name: "invalid issue effort", effort: "normal"},
		{name: "corrected effort", effort: "low"},
		{name: "catalog unavailable falls back", effort: "low", catalogError: errors.New("catalog unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection.Preset = new("sol_first")
			backend := &catalogAgentBackend{models: selectionCatalog(), err: tc.catalogError}
			issue := connector.Issue{Description: "```detent-agent\nschema: 1\neffort: " + tc.effort + "\n```"}
			selection := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
				CacheAttempt:     true,
			})
			var invalid *IssueConfigurationError
			if errors.As(selection.Err, &invalid) != tc.wantConfiguration || (selection.Err != nil) != tc.wantError {
				t.Fatalf("classification = %T (%v), want configuration %v, error %v", selection.Err, selection.Err, tc.wantConfiguration, tc.wantError)
			}
		})
	}
}

func testResumeEffortClampProvenance(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, want, clamped string }{
		{name: "unchanged custom effort rule", body: "effort: xhigh", want: "high"},
		{name: "lower request clears provenance", body: "effort: low", want: "low"},
		{name: "new clamp replaces provenance", body: "effort: medium", want: "low", clamped: "medium"},
		{name: "role request keeps custom rule", body: "code:\n  effort: xhigh", want: "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-6-astra"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("low")}, "very_complex": {Effort: new("high")}}, Rules: &[]config.ModelSelectionRule{{Name: "custom_effort", Level: "very_complex", Efforts: []string{"xhigh"}}}}
			backend := &catalogAgentBackend{models: selectionCatalog()}
			issue := connector.Issue{Description: "```detent-agent\nschema: 1\neffort: xhigh\n```"}
			fresh := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
			})
			if fresh.Err != nil || fresh.Effort != "high" || fresh.Selection.EffortClampedFrom != "xhigh" {
				t.Fatalf("fresh selection = %+v", fresh)
			}
			identity := agentidentity.Configured("codex", "codex", "default", roleCode, fresh.Model, "", fresh.Effort, "", time.Now())
			identity.Selection = fresh.Selection
			issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			req := SelectionRequest{Issue: issue, Resume: true, ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity}}
			got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: req,
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
				CacheAttempt:     true,
			})
			if got.Err != nil || got.Effort != tt.want || got.Selection.EffortClampedFrom != tt.clamped {
				t.Fatalf("resumed selection = %+v, want effort %s, clamped from %q", got, tt.want, tt.clamped)
			}
		})
	}
}

func testUnknownOverrideFallsBack(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, field, reason string }{
		{"unknown effort", "effort: small", "effort", `effort "small" is not one of low, medium, high, xhigh, max`},
		{"unknown role effort", "code:\n  effort: small", "code.effort", `effort "small" is not one of low, medium, high, xhigh, max`},
		{"unknown model", "model: absent", "model", `absent`},
		{"unknown role model", "code:\n  model: absent", "code.model", `absent`},
		{"unsupported known effort", "effort: minimal", "effort", `effort "minimal" is not one of low, medium, high, xhigh, max`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = config.ModelSelection{Preset: new("sol_first"), NormalModel: new("gpt-6-astra"), Levels: map[string]config.ModelSelectionDefaults{"normal": {Effort: new("low")}}}
			backend := &catalogAgentBackend{models: selectionCatalog()}
			issue := connector.Issue{Description: "```detent-agent\nschema: 1\n" + tt.body + "\n```"}
			got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
				Backend:          backend,
			})
			if got.Err != nil || got.Model != "gpt-6-astra" || got.Effort != "low" {
				t.Fatalf("selection = %+v; want Astra low without terminal error", got)
			}
			if len(got.Rejections) != 1 || got.Rejections[0].Field != tt.field || !strings.Contains(got.Rejections[0].Reason, tt.reason) {
				t.Fatalf("rejections = %+v", got.Rejections)
			}
		})
	}
}

func testInvalidOverrideSchemaRemainsTerminal(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"effort: low", "schema: 2\neffort: low", "schema: ["} {
		for _, resume := range []bool{false, true} {
			t.Run(body+strconv.FormatBool(resume), func(t *testing.T) {
				cfg := config.Default()
				cfg.Agents.ModelSelection.Preset = new("sol_first")
				req := SelectionRequest{Issue: connector.Issue{Description: "```detent-agent\n" + body + "\n```"}}
				if resume {
					req.Resume = true
					req.ResumeState = store.AgentResumeState{ProviderThreadID: "thread", RuntimeIdentity: agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-6-astra", "", "low", "", time.Now())}
				}
				got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
					SelectionRequest: req,
					Role:             roleCode,
					Config:           cfg,
					BackendConfig:    config.AgentBackend{Kind: config.AgentBackendCodex},
					Backend:          &catalogAgentBackend{models: selectionCatalog()},
					CacheAttempt:     true,
				})
				var configurationErr *IssueConfigurationError
				if !errors.As(got.Err, &configurationErr) || configurationErr.Field != "block" {
					t.Fatalf("selection = %+v", got)
				}
			})
		}
	}
}

func testStageBackendRoutingAndNonCatalogBackend(t *testing.T) {
	t.Parallel()
	orgPolicy := config.ModelSelection{
		Preset: new("sol_first"),
		Stages: map[string]config.ModelSelectionStage{
			roleReview: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}
	projectOverride := config.ModelSelection{
		Stages: map[string]config.ModelSelectionStage{
			roleReview: {Model: new("gemini-4-neon-high")},
		},
	}
	resolved := config.ResolveModelSelection(orgPolicy, projectOverride)
	if got := *resolved.Stages[roleReview].Backend; got != config.AgentBackendAntigravity {
		t.Fatalf("resolved review backend = %q, want %q", got, config.AgentBackendAntigravity)
	}
	if got := *resolved.Stages[roleReview].Model; got != "gemini-4-neon-high" {
		t.Fatalf("resolved review model = %q, want %q", got, "gemini-4-neon-high")
	}

	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex},
		{ID: "agy-review", Kind: config.AgentBackendAntigravity},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "default", Role: roleCode, Backend: "codex-main", Default: true},
	}
	cfg.Agents.ModelSelection = resolved

	router := testRouter{defaultSel: RouteSelection{BackendID: "codex-main", RouteName: "default"}}
	codexBackend := &nonCatalogAgentBackend{}
	agyBackend := &nonCatalogAgentBackend{}
	set := BackendSet[any]{
		Backends: map[string]any{
			"codex-main": codexBackend,
			"agy-review": agyBackend,
		},
		BackendConfigs: map[string]config.AgentBackend{
			"codex-main": cfg.Agents.Backends[0],
			"agy-review": cfg.Agents.Backends[1],
		},
		BackendOrder:   []string{"codex-main", "agy-review"},
		Router:         router,
		ModelSelection: cfg.EffectiveModelSelection(),
	}
	sel, backend, backendCfg, err := SelectBackendForRole(set, connector.Issue{}, selector.Context{}, roleReview)
	if err != nil {
		t.Fatalf("SelectBackendForRole(review) error = %v", err)
	}
	if sel.BackendID != "agy-review" || backend != agyBackend || backendCfg.Kind != config.AgentBackendAntigravity || sel.Model != "gemini-4-neon-high" {
		t.Fatalf("review selection = %+v backendCfg=%+v", sel, backendCfg)
	}
	agentSel := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleReview,
		Config:        cfg,
		BackendConfig: backendCfg,
		Backend:       agyBackend,
	})
	if agentSel.Err != nil || agentSel.Model != "gemini-4-neon-high" {
		t.Fatalf("ResolveAgentSelection(review, antigravity) = %+v", agentSel)
	}
}

func TestModelSelectionOverridesAndRouting(t *testing.T) {
	t.Parallel()
	t.Run("issue_configuration_error_classification", testIssueConfigurationErrorClassification)
	t.Run("resume_effort_clamp_provenance", testResumeEffortClampProvenance)
	t.Run("unknown_override_falls_back", testUnknownOverrideFallsBack)
	t.Run("invalid_override_schema_remains_terminal", testInvalidOverrideSchemaRemainsTerminal)
	t.Run("stage_backend_routing_and_non_catalog_backend", testStageBackendRoutingAndNonCatalogBackend)
}

type testRouter struct{ defaultSel RouteSelection }

func (r testRouter) HasRole(role string) bool { return normalizeRole(role) == roleCode }
func (r testRouter) RouteForRole(connector.Issue, selector.Context, string) (RouteSelection, error) {
	return r.defaultSel, nil
}

type roleMapRouter struct {
	routes map[string]RouteSelection
}

func (r roleMapRouter) HasRole(role string) bool {
	_, ok := r.routes[normalizeRole(role)]
	return ok
}

func (r roleMapRouter) RouteForRole(_ connector.Issue, _ selector.Context, role string) (RouteSelection, error) {
	if sel, ok := r.routes[normalizeRole(role)]; ok {
		return sel, nil
	}
	if sel, ok := r.routes[roleCode]; ok {
		return sel, nil
	}
	return RouteSelection{}, ErrMissingAgentRoutes
}

func TestSelectReadOnlyFallbackRoutePrecedence(t *testing.T) {
	t.Parallel()

	backends := map[string]string{
		"claude":      "claude-backend",
		"antigravity": "agy-backend",
		"codex":       "codex-backend",
	}
	configs := map[string]config.AgentBackend{
		"claude":      {ID: "claude", Kind: config.AgentBackendClaudeCode},
		"antigravity": {ID: "antigravity", Kind: config.AgentBackendAntigravity},
		"codex":       {ID: "codex", Kind: config.AgentBackendCodex},
	}
	order := []string{"claude", "antigravity", "codex"}

	for _, tt := range []struct {
		name        string
		role        string
		routes      map[string]RouteSelection
		stages      map[string]config.ModelSelectionStage
		wantBackend string
		wantModel   string
	}{
		{
			name: "explicit plan route beats declaration order",
			role: rolePlan,
			routes: map[string]RouteSelection{
				roleCode: {BackendID: "antigravity", Model: "gemini-4", RouteName: "code"},
				rolePlan: {BackendID: "codex", Model: "gpt-5-plan", RouteName: "plan"},
			},
			stages: map[string]config.ModelSelectionStage{
				rolePlan: {Backend: new("antigravity")},
			},
			wantBackend: "codex",
			wantModel:   "gpt-5-plan",
		},
		{
			name: "explicit routine route beats declaration order when target role has no read-only route",
			role: rolePlan,
			routes: map[string]RouteSelection{
				roleCode:    {BackendID: "antigravity", RouteName: "code"},
				roleRoutine: {BackendID: "codex", Model: "gpt-5-routine", RouteName: "routine"},
			},
			stages: map[string]config.ModelSelectionStage{
				roleCode: {Backend: new("antigravity")},
			},
			wantBackend: "codex",
			wantModel:   "gpt-5-routine",
		},
		{
			name: "non-read-only explicit plan route is skipped in favor of routine route",
			role: rolePlan,
			routes: map[string]RouteSelection{
				roleCode:    {BackendID: "antigravity", RouteName: "code"},
				rolePlan:    {BackendID: "antigravity", RouteName: "plan"},
				roleRoutine: {BackendID: "codex", Model: "gpt-5-routine", RouteName: "routine"},
			},
			wantBackend: "codex",
			wantModel:   "gpt-5-routine",
		},
		{
			name: "no explicit read-only route falls back to declaration order",
			role: rolePlan,
			routes: map[string]RouteSelection{
				roleCode: {BackendID: "antigravity", RouteName: "code"},
				rolePlan: {BackendID: "antigravity", RouteName: "plan"},
			},
			wantBackend: "claude",
			wantModel:   "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			selection := config.ModelSelection{}
			if len(tt.stages) > 0 {
				selection.Enabled = new(true)
				selection.Stages = tt.stages
			}
			set := BackendSet[string]{
				Backends:       backends,
				BackendConfigs: configs,
				BackendOrder:   order,
				Router:         roleMapRouter{routes: tt.routes},
				ModelSelection: selection,
			}

			gotSel, gotBackend, gotCfg := selectReadOnlyFallback(
				set,
				connector.Issue{State: "Rework"},
				selector.Context{},
				tt.role,
				RouteSelection{BackendID: "antigravity"},
				backends["antigravity"],
				configs["antigravity"],
			)
			if gotSel.BackendID != tt.wantBackend || gotBackend != backends[tt.wantBackend] || gotCfg.ID != tt.wantBackend || gotSel.Model != tt.wantModel {
				t.Fatalf("selectReadOnlyFallback() = sel %+v backend %q cfg %q, want backend %q model %q", gotSel, gotBackend, gotCfg.ID, tt.wantBackend, tt.wantModel)
			}

			_, roSel, roBackend, roCfg, err := SelectReadOnlyBackend(set, connector.Issue{State: "Rework"}, selector.Context{}, tt.role)
			if err != nil {
				t.Fatalf("SelectReadOnlyBackend() error = %v", err)
			}
			if roSel.BackendID != tt.wantBackend || roBackend != backends[tt.wantBackend] || roCfg.ID != tt.wantBackend || roSel.Model != tt.wantModel {
				t.Fatalf("SelectReadOnlyBackend() = sel %+v backend %q cfg %q, want backend %q model %q", roSel, roBackend, roCfg.ID, tt.wantBackend, tt.wantModel)
			}
		})
	}
}

func TestNonCatalogNonCodexSelectionRejectsOverridesAndAvoidsCodexDefaults(t *testing.T) {
	t.Parallel()
	const (
		normalCodex  = "gpt-6.2-sol"
		complexCodex = "gpt-6.2-astra"
		stageModel   = "gemini-4-neon-medium"
		noCatalogMsg = "selected backend does not advertise a model catalog"
	)

	for _, tt := range []struct {
		name           string
		kind           string
		stageModel     string
		body           string
		label          string
		withCatalog    bool
		wantModel      string
		wantRejections []AgentOverrideRejection
	}{
		{
			name:       "non-catalog antigravity rejects global model override and keeps stage model",
			kind:       config.AgentBackendAntigravity,
			stageModel: stageModel,
			body:       "model: " + complexCodex,
			wantModel:  stageModel,
			wantRejections: []AgentOverrideRejection{
				{Field: "model", Value: complexCodex, Reason: noCatalogMsg},
			},
		},
		{
			name:      "non-catalog antigravity rejects role and global overrides without codex fallback",
			kind:      config.AgentBackendAntigravity,
			body:      "model: " + complexCodex + "\ncode:\n  model: " + normalCodex,
			label:     "complexity:complex",
			wantModel: "",
			wantRejections: []AgentOverrideRejection{
				{Field: "code.model", Value: normalCodex, Reason: noCatalogMsg},
				{Field: "model", Value: complexCodex, Reason: noCatalogMsg},
			},
		},
		{
			name:      "non-catalog antigravity without stage model leaves model empty",
			kind:      config.AgentBackendAntigravity,
			label:     "complexity:complex",
			wantModel: "",
		},
		{
			name:        "codex backend without stage model still uses complex default",
			kind:        config.AgentBackendCodex,
			label:       "complexity:complex",
			withCatalog: true,
			wantModel:   complexCodex,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			selection := config.ModelSelection{
				Preset:       new("sol_first"),
				NormalModel:  new(normalCodex),
				ComplexModel: new(complexCodex),
			}
			stage := config.ModelSelectionStage{}
			if tt.kind != "" {
				stage.Backend = new(tt.kind)
			}
			if tt.stageModel != "" {
				stage.Model = new(tt.stageModel)
			}
			if stage.Backend != nil || stage.Model != nil {
				selection.Stages = map[string]config.ModelSelectionStage{roleCode: stage}
			}
			cfg.Agents.ModelSelection = selection
			issue := connector.Issue{}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
			}
			if tt.label != "" {
				issue.Labels = []string{tt.label}
			}
			var backend any = &nonCatalogAgentBackend{}
			if tt.withCatalog {
				backend = &catalogAgentBackend{models: []AgentModel{
					{ID: normalCodex, Model: normalCodex, SupportedReasoningEfforts: []string{"low", "medium", "high"}},
					{ID: complexCodex, Model: complexCodex, SupportedReasoningEfforts: []string{"low", "medium", "high"}},
				}}
			}
			got := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
				SelectionRequest: SelectionRequest{Issue: issue},
				Role:             roleCode,
				Config:           cfg,
				BackendConfig:    config.AgentBackend{Kind: tt.kind},
				Backend:          backend,
			})
			if got.Err != nil || got.Model != tt.wantModel {
				t.Fatalf("Resolve() = %+v, want model %q with nil err", got, tt.wantModel)
			}
			if len(got.Rejections) != len(tt.wantRejections) {
				t.Fatalf("rejections = %+v, want %+v", got.Rejections, tt.wantRejections)
			}
			for i, want := range tt.wantRejections {
				if got.Rejections[i] != want {
					t.Fatalf("rejections[%d] = %+v, want %+v", i, got.Rejections[i], want)
				}
			}
		})
	}

	t.Run("ConfiguredSelection with empty backend kind keeps normal default", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.ModelSelection = config.ModelSelection{
			Preset:       new("sol_first"),
			NormalModel:  new(normalCodex),
			ComplexModel: new(complexCodex),
		}
		got := ConfiguredSelection(ConfiguredRequest{
			Role:   roleCode,
			Config: cfg,
		})
		if got.Err != nil || got.Model != normalCodex {
			t.Fatalf("ConfiguredSelection() = %+v, want model %q", got, normalCodex)
		}
	})
}
