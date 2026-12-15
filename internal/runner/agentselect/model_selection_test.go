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

func defaultTestStageSelection() config.ModelSelection {
	return config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			roleCode:          {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			rolePlan:          {Model: new("gpt-6-astra"), Effort: new("low")},
			"rework":          {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			"merge":           {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			roleRoutine:       {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			roleValidator:     {Model: new("gpt-6-astra"), Effort: new("medium")},
			roleSecurityAudit: {Model: new("gpt-5.6-sol"), Effort: new("medium")},
		},
	}
}

func TestCustomSelectionSettings(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		mutate                    func(*config.ModelSelection)
		kind, role, model, effort string
	}{
		{name: "disabled", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, model: "", effort: ""},
		{name: "cleared stages", mutate: func(p *config.ModelSelection) { p.Stages = map[string]config.ModelSelectionStage{} }, model: "", effort: ""},
		{name: "unconfigured stage", role: roleReview, model: "", effort: ""},
		{name: "stage defaults", mutate: func(p *config.ModelSelection) {
			p.Stages["merge"] = config.ModelSelectionStage{Model: new("gpt-6-astra"), Effort: new("high")}
		}, role: "merge", model: "gpt-6-astra", effort: "high"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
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
				Role:          role,
				Config:        cfg,
				BackendConfig: config.AgentBackend{Kind: kind},
				Backend:       backend,
			})
			if got.Err != nil || got.Model != tt.model || got.Effort != tt.effort {
				t.Fatalf("selection=%+v", got)
			}
		})
	}
}

func TestAutomaticModelSelection(t *testing.T) {
	for _, tt := range []struct {
		name, body, role, base, projectEffort, model, effort string
		cloud                                                bool
	}{
		{name: "cloud code high", cloud: true, body: "effort: high", model: "gpt-6.1-sol", effort: "high"},
		{name: "cloud plan clamps high", cloud: true, role: rolePlan, body: "effort: high", model: "gpt-6-astra", effort: "low"},
		{name: "cloud validator clamps high", cloud: true, role: roleValidator, body: "effort: high", model: "gpt-6-astra", effort: "medium"},
		{name: "missing metadata", model: "gpt-5.6-sol", effort: "medium"},
		{name: "high effort clamped to stage", body: "effort: high", model: "gpt-5.6-sol", effort: "medium"},
		{name: "model only", body: "model: gpt-6-astra", model: "gpt-6-astra", effort: "medium"},
		{name: "explicit low", body: "effort: low", model: "gpt-5.6-sol", effort: "low"},
		{name: "xhigh signal clamped", body: "effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "max signal clamped", body: "effort: max", model: "gpt-5.6-sol", effort: "medium"},
		{name: "role fields", body: "model: gpt-6-astra\neffort: high\ncode:\n  model: gpt-5.6-sol\n  effort: low", model: "gpt-5.6-sol", effort: "low"},
		{name: "role model issue effort", body: "effort: xhigh\ncode:\n  model: gpt-5.6-sol", model: "gpt-5.6-sol", effort: "medium"},
		{name: "role effort issue model", body: "model: gpt-5.6-sol\ncode:\n  effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "code inherited in rework", role: "rework", body: "code:\n  model: gpt-6-astra\n  effort: low", model: "gpt-6-astra", effort: "low"},
		{name: "entering rework", role: "rework", model: "gpt-5.6-sol", effort: "medium"},
		{name: "routine stage", role: roleRoutine, body: "effort: xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "merge stage", role: "merge", model: "gpt-5.6-sol", effort: "medium"},
		{name: "validator stage", role: roleValidator, model: "gpt-6-astra", effort: "medium"},
		{name: "route pin", base: "gpt-5.6-sol", model: "gpt-5.6-sol", effort: "medium"},
		{name: "issue wins route", base: "gpt-6-astra", body: "model: gpt-5.6-sol", model: "gpt-5.6-sol", effort: "medium"},
		{name: "project effort clamped", projectEffort: "xhigh", model: "gpt-5.6-sol", effort: "medium"},
		{name: "issue effort wins project", projectEffort: "high", body: "effort: low", model: "gpt-5.6-sol", effort: "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
			if tt.cloud {
				cfg.Agents.ModelSelection = config.ResolveCloudModelSelection(config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						roleCode:      {Model: new("gpt-6.1-sol"), Effort: new("high")},
						rolePlan:      {Model: new("gpt-6-astra"), Effort: new("low")},
						roleValidator: {Model: new("gpt-6-astra"), Effort: new("medium")},
					},
				}, config.ModelSelection{})
			}
			cfg.Agent.Effort.Code = tt.projectEffort
			issue := connector.Issue{Priority: new(1), State: "Rework"}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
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
		name, body        string
		wantErrorDetail   string
		catalog           []AgentModel
		catalogErr        error
		failure, rejected bool
	}{
		{name: "configured model unavailable", catalog: selectionCatalog()[2:3], failure: true},
		{name: "configured model retired", catalog: []AgentModel{{ID: "gpt-5.6-sol", Upgrade: "replacement"}}, failure: true},
		{name: "catalog unavailable", catalogErr: errors.New("catalog transport details"), failure: true, wantErrorDetail: "catalog transport details"},
		{name: "catalog unavailable with explicit model", catalogErr: errors.New("catalog transport details"), body: "model: gpt-6-astra", failure: true, wantErrorDetail: "catalog transport details"},
		{name: "invalid explicit model", catalog: selectionCatalog(), body: "model: absent", rejected: true},
		{name: "invalid explicit effort", catalog: selectionCatalog(), body: "effort: absent", rejected: true},
		{name: "invalid role inherits global effort", catalog: selectionCatalog(), body: "effort: low\ncode:\n  effort: absent", rejected: true},
		{name: "malformed override", catalog: selectionCatalog(), body: "unknown: value", failure: true, rejected: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
			issue := connector.Issue{}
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
			cfg.Agents.ModelSelection = config.ModelSelection{
				Enabled: new(true),
				Stages:  map[string]config.ModelSelectionStage{roleCode: {Model: new("gpt-6-astra"), Effort: new("low")}},
			}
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
	cfg.Agents.ModelSelection = defaultTestStageSelection()
	identity := agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-6-astra", "", "xhigh", "", time.Now())
	req := SelectionRequest{
		Issue:       connector.Issue{Description: "```detent-agent\nschema: 1\neffort: medium\n```"},
		Resume:      true,
		ResumeState: store.AgentResumeState{ProviderThreadID: "thread-1", RuntimeIdentity: identity},
	}
	diagnostic := errors.New("stderr: failed to initialize state runtime")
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
		cfg.Agents.ModelSelection = defaultTestStageSelection()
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
		{name: "stage permits xhigh", mutate: func(p *config.ModelSelection) {
			p.Stages["merge"] = config.ModelSelectionStage{Model: new("gpt-5.6-sol"), Effort: new("xhigh")}
		}, role: "merge", body: "effort: xhigh", want: "xhigh"},
		{name: "other stage does not raise ceiling", mutate: func(p *config.ModelSelection) {
			p.Stages["merge"] = config.ModelSelectionStage{Model: new("gpt-5.6-sol"), Effort: new("xhigh")}
		}, body: "effort: xhigh", want: "medium"},
		{name: "disabled", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, body: "model: gpt-6-astra\neffort: max", want: "max"},
		{name: "disabled catalog unavailable", mutate: func(p *config.ModelSelection) { p.Enabled = new(false) }, body: "model: gpt-6-astra", catalogErr: errors.New("initialize failed without automatic selection"), wantDetail: "initialize failed without automatic selection", wantError: true, wantNoRejection: true},
		{name: "resume no issue override", resume: true, want: "medium"},
		{name: "resume role override", resume: true, body: "code:\n  effort: low", want: "low"},
		{name: "resume unknown effort falls back", resume: true, body: "effort: unknown", want: "medium"},
		{name: "resume changed effort catalog unavailable", resume: true, catalogErr: errors.New("initialize failed during resume"), wantDetail: "initialize failed during resume", wantError: true, wantNoRejection: true},
		{name: "resume changed effort unsupported", resume: true, catalog: []AgentModel{{ID: "gpt-6-astra", Model: "gpt-6-astra", SupportedReasoningEfforts: []string{"xhigh"}}}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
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
		{name: "catalog unavailable fails", effort: "low", catalogError: errors.New("catalog unavailable"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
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
		{name: "clamped above stage ceiling", body: "effort: xhigh", want: "medium", clamped: "xhigh"},
		{name: "lower request clears provenance", body: "effort: low", want: "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Agents.ModelSelection = defaultTestStageSelection()
			backend := &catalogAgentBackend{models: selectionCatalog()}
			identity := agentidentity.Configured("codex", "codex", "default", roleCode, "gpt-5.6-sol", "", "xhigh", "", time.Now())
			issue := connector.Issue{Description: "```detent-agent\nschema: 1\n" + tt.body + "\n```"}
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
			cfg.Agents.ModelSelection = config.ModelSelection{
				Enabled: new(true),
				Stages:  map[string]config.ModelSelectionStage{roleCode: {Model: new("gpt-6-astra"), Effort: new("low")}},
			}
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
				cfg.Agents.ModelSelection = defaultTestStageSelection()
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
		Enabled: new(true),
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

	// Exact configured backend ID from a recovered legacy policy routes to that backend.
	recoveredID, err := config.UnmarshalStoredModelSelection([]byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"review":{"backend":"agy-review","model":"gemini-4-neon-medium"}}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection() error = %v", err)
	}
	if problems := recoveredID.ValidateWithBackends(cfg.Agents.Backends); len(problems) > 0 {
		t.Fatalf("ValidateWithBackends() = %v, want valid configured backend ID", problems)
	}
	set.ModelSelection = recoveredID
	sel, backend, backendCfg, err = SelectBackendForRole(set, connector.Issue{}, selector.Context{}, roleReview)
	if err != nil {
		t.Fatalf("SelectBackendForRole(review, exact id) error = %v", err)
	}
	if sel.BackendID != "agy-review" || backend != agyBackend || backendCfg.Kind != config.AgentBackendAntigravity || sel.Model != "gemini-4-neon-medium" {
		t.Fatalf("review exact-id selection = %+v backendCfg=%+v", sel, backendCfg)
	}

	// Legacy Codex-only policy applies to Codex routes, leaves unpinned Claude Code routes alone, and honors pinned stage backends.
	legacyCodexOnly, err := config.UnmarshalStoredModelSelection([]byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"code":{"issue_complexity":true},"review":{"backend":"claude_code","model":"claude-fable-5-2"}}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(legacyCodexOnly) error = %v", err)
	}
	legacyCfg := config.Default()
	legacyCfg.Agents.ModelSelection = legacyCodexOnly
	codexSel := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleCode,
		Config:        legacyCfg,
		BackendConfig: config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex},
		Backend:       codexBackend,
	})
	if codexSel.Err != nil || codexSel.Model != "gpt-6.1-sol" || codexSel.Effort != "high" {
		t.Fatalf("legacy Codex-only Code on Codex = %+v, want gpt-6.1-sol/high", codexSel)
	}
	claudeSel := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleCode,
		Config:        legacyCfg,
		BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		Backend:       &nonCatalogAgentBackend{},
	})
	if claudeSel.Err != nil || claudeSel.Model != "" || claudeSel.Effort != "" {
		t.Fatalf("legacy Codex-only Code on Claude Code = %+v, want empty model and effort", claudeSel)
	}
	claudeReviewSel := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleReview,
		Config:        legacyCfg,
		BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		Backend:       &nonCatalogAgentBackend{},
	})
	if claudeReviewSel.Err != nil || claudeReviewSel.Model != "claude-fable-5-2" {
		t.Fatalf("legacy Codex-only pinned Review on Claude Code = %+v, want claude-fable-5-2", claudeReviewSel)
	}

	// Flat v2 stage with explicit codex backend applies to Codex and does not apply to Claude Code.
	pinnedCodexCfg := config.Default()
	pinnedCodexCfg.Agents.ModelSelection = config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.1-sol"), Effort: new("high")},
		},
	}
	pinnedCodexOnCodex := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleCode,
		Config:        pinnedCodexCfg,
		BackendConfig: config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex},
		Backend:       codexBackend,
	})
	if pinnedCodexOnCodex.Err != nil || pinnedCodexOnCodex.Model != "gpt-6.1-sol" || pinnedCodexOnCodex.Effort != "high" {
		t.Fatalf("pinned codex stage on Codex = %+v, want gpt-6.1-sol/high", pinnedCodexOnCodex)
	}
	pinnedCodexOnClaude := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
		Role:          roleCode,
		Config:        pinnedCodexCfg,
		BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		Backend:       &nonCatalogAgentBackend{},
	})
	if pinnedCodexOnClaude.Err != nil || pinnedCodexOnClaude.Model != "" || pinnedCodexOnClaude.Effort != "" {
		t.Fatalf("pinned codex stage on Claude Code = %+v, want empty model and effort", pinnedCodexOnClaude)
	}

	inheritedPlanCfg := config.Default()
	inheritedPlanCfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
	}
	inheritedPlanCfg.Agents.ModelSelection = config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol"), Effort: new("high")},
			rolePlan: {Backend: new(""), Model: new("gpt-6.1-sol"), Effort: new("low")},
		},
	}
	inheritedSet := BackendSet[any]{
		Backends:       map[string]any{"codex-main": codexBackend},
		BackendConfigs: map[string]config.AgentBackend{"codex-main": inheritedPlanCfg.Agents.Backends[0]},
		BackendOrder:   []string{"codex-main"},
		Router:         router,
		ModelSelection: inheritedPlanCfg.EffectiveModelSelection(),
	}
	for _, tc := range []struct {
		role       string
		wantModel  string
		wantEffort string
	}{
		{role: roleCode, wantModel: "gpt-6.2-sol", wantEffort: "high"},
		{role: rolePlan, wantModel: "gpt-6.1-sol", wantEffort: "low"},
		{role: "rework", wantModel: "", wantEffort: ""},
	} {
		routeSel, routeBackend, routeCfg, err := SelectRequestBackend(inheritedSet, SelectionRequest{}, selector.Context{}, tc.role)
		if err != nil {
			t.Fatalf("SelectRequestBackend(%s) error = %v", tc.role, err)
		}
		if routeCfg.Kind != config.AgentBackendCodex || routeSel.BackendID != "codex-main" {
			t.Fatalf("SelectRequestBackend(%s) = %+v cfg=%+v, want codex-main", tc.role, routeSel, routeCfg)
		}
		resolved := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
			BaseModel:     routeSel.Model,
			Role:          tc.role,
			Config:        inheritedPlanCfg,
			BackendConfig: routeCfg,
			Backend:       routeBackend,
		})
		if resolved.Err != nil || resolved.Model != tc.wantModel || resolved.Effort != tc.wantEffort {
			t.Fatalf("Resolve(%s, base=%q) = %q/%q err=%v, want %q/%q", tc.role, routeSel.Model, resolved.Model, resolved.Effort, resolved.Err, tc.wantModel, tc.wantEffort)
		}
	}

	routedPlanCfg := config.Default()
	routedPlanCfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex-main", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
	}
	routedPlanCfg.Agents.ModelSelection = config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			rolePlan: {Model: new("gpt-6.1-sol"), Effort: new("low")},
		},
	}
	routedPlanSet := BackendSet[any]{
		Backends:       map[string]any{"codex-main": codexBackend},
		BackendConfigs: map[string]config.AgentBackend{"codex-main": routedPlanCfg.Agents.Backends[0]},
		BackendOrder:   []string{"codex-main"},
		Router:         testRouter{defaultSel: RouteSelection{BackendID: "codex-main", Model: "gpt-6.2-sol", RouteName: "default-code"}},
		ModelSelection: routedPlanCfg.EffectiveModelSelection(),
	}
	for _, tc := range []struct {
		role       string
		wantModel  string
		wantEffort string
	}{
		{role: roleCode, wantModel: "gpt-6.2-sol", wantEffort: ""},
		{role: rolePlan, wantModel: "gpt-6.1-sol", wantEffort: "low"},
	} {
		routeSel, routeBackend, routeCfg, err := SelectRequestBackend(routedPlanSet, SelectionRequest{}, selector.Context{}, tc.role)
		if err != nil {
			t.Fatalf("SelectRequestBackend(code-route %s) error = %v", tc.role, err)
		}
		if routeCfg.Kind != config.AgentBackendCodex || routeSel.BackendID != "codex-main" {
			t.Fatalf("SelectRequestBackend(code-route %s) = %+v cfg=%+v, want codex-main", tc.role, routeSel, routeCfg)
		}
		resolved := Resolve(t.Context(), ResolveRequest[testProcessRequest]{
			BaseModel:     routeSel.Model,
			Role:          tc.role,
			Config:        routedPlanCfg,
			BackendConfig: routeCfg,
			Backend:       routeBackend,
		})
		if resolved.Err != nil || resolved.Model != tc.wantModel || resolved.Effort != tc.wantEffort {
			t.Fatalf("Resolve(code-route %s, base=%q) = %q/%q err=%v, want %q/%q", tc.role, routeSel.Model, resolved.Model, resolved.Effort, resolved.Err, tc.wantModel, tc.wantEffort)
		}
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
			wantModel: "",
			wantRejections: []AgentOverrideRejection{
				{Field: "code.model", Value: normalCodex, Reason: noCatalogMsg},
				{Field: "model", Value: complexCodex, Reason: noCatalogMsg},
			},
		},
		{
			name:      "non-catalog antigravity without stage model leaves model empty",
			kind:      config.AgentBackendAntigravity,
			wantModel: "",
		},
		{
			name:        "codex backend with stage model uses configured stage model",
			kind:        config.AgentBackendCodex,
			stageModel:  complexCodex,
			withCatalog: true,
			wantModel:   complexCodex,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			selection := config.ModelSelection{
				Enabled: new(true),
			}
			stage := config.ModelSelectionStage{}
			if tt.kind != "" {
				stage.Backend = new(tt.kind)
			}
			if tt.stageModel != "" {
				stage.Model = new(tt.stageModel)
			}
			if tt.withCatalog {
				stage.Effort = new("medium")
			}
			if stage.Backend != nil || stage.Model != nil {
				selection.Stages = map[string]config.ModelSelectionStage{roleCode: stage}
			}
			cfg.Agents.ModelSelection = selection
			issue := connector.Issue{}
			if tt.body != "" {
				issue.Description = "```detent-agent\nschema: 1\n" + tt.body + "\n```"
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

	t.Run("ConfiguredSelection with empty backend kind uses configured stage model", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.Agents.ModelSelection = config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				roleCode: {Model: new(normalCodex)},
			},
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

func TestStageBackendSelectionFailsClosedWhenMissingOrUnavailable(t *testing.T) {
	t.Parallel()

	antigravityCfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity}
	claudeCfg := config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}
	codexCfg := config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}

	for _, tt := range []struct {
		name           string
		role           string
		enabled        bool
		stages         map[string]config.ModelSelectionStage
		sources        map[string]string
		backendConfigs map[string]config.AgentBackend
		backends       map[string]string
		wantBackend    string
		wantModel      string
		wantErrText    string
	}{
		{
			name:    "validator requires codex omitted from detent.yaml",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode:      {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "review requires codex omitted from detent.yaml",
			role:    roleReview,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "security_audit requires codex omitted from detent.yaml",
			role:    roleSecurityAudit,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleSecurityAudit: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "code requires codex omitted from detent.yaml",
			role:    roleCode,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
			backends:       map[string]string{"antigravity": "agy-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "rework requires codex omitted from detent.yaml",
			role:    "rework",
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				"rework": {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
			backends:       map[string]string{"antigravity": "agy-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "merge requires codex omitted from detent.yaml",
			role:    "merge",
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				"merge": {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
			backends:       map[string]string{"antigravity": "agy-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "plan requires codex omitted from detent.yaml",
			role:    rolePlan,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				rolePlan: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "validator requires codex declared in detent.yaml but unavailable on runner",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
			backends:       map[string]string{"antigravity": "agy-backend"},
			wantErrText:    "unavailable on this runner",
		},
		{
			name:    "validator fails closed when backend id codex belongs to another provider kind",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{
				"antigravity": antigravityCfg,
				"codex":       {ID: "codex", Kind: config.AgentBackendClaudeCode},
			},
			backends:    map[string]string{"antigravity": "agy-backend", "codex": "claude-backend"},
			wantErrText: "not configured in detent.yaml",
		},
		{
			name:    "validator skips mismatched id and selects matching provider kind",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{
				"codex":      {ID: "codex", Kind: config.AgentBackendClaudeCode},
				"codex-real": {ID: "codex-real", Kind: config.AgentBackendCodex},
			},
			backends:    map[string]string{"codex": "claude-backend", "codex-real": "codex-backend"},
			wantBackend: "codex-real",
			wantModel:   "gpt-6.2-astra",
		},
		{
			name:    "validator resolves codex and model when codex is declared and available",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode:      {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "codex": "codex-backend"},
			wantBackend:    "codex",
			wantModel:      "gpt-6.2-astra",
		},
		{
			name:    "disabled model selection continues to use default route",
			role:    roleValidator,
			enabled: false,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantBackend:    "claude",
			wantModel:      "",
		},
		{
			name:    "enabled model selection with unset validator stage keeps read-only fallback",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
			},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantBackend:    "claude",
			wantModel:      "",
		},
		{
			name:    "model-only validator stage with allowed codex fails closed when codex omitted and route selects another provider",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Model: new("gpt-6.2-astra")},
			},
			sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "model-only validator stage with per-stage allowed codex fails closed when code uses antigravity and codex omitted",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode:      {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				roleValidator: {Model: new("gpt-6.2-astra")},
			},
			sources:        map[string]string{config.StageAllowedBackendsKey(roleValidator): config.AgentBackendCodex},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
			wantErrText:    "not configured in detent.yaml",
		},
		{
			name:    "model-only validator stage with allowed codex fails closed when codex unavailable on runner",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Model: new("gpt-6.2-astra")},
			},
			sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
			backends:       map[string]string{"antigravity": "agy-backend"},
			wantErrText:    "unavailable on this runner",
		},
		{
			name:    "model-only validator stage with allowed codex selects codex over non-allowed default route when declared",
			role:    roleValidator,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleValidator: {Model: new("gpt-6.2-astra")},
			},
			sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
			wantBackend:    "codex",
			wantModel:      "gpt-6.2-astra",
		},
		{
			name:    "model-only code stage with legacy allowed codex preserves non-codex code route",
			role:    roleCode,
			enabled: true,
			stages: map[string]config.ModelSelectionStage{
				roleCode: {Model: new("gpt-6.1-sol")},
			},
			sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
			backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
			backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
			wantBackend:    "antigravity",
			wantModel:      "gemini-4-neon-medium",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			set := BackendSet[string]{
				Backends:       tt.backends,
				BackendConfigs: tt.backendConfigs,
				BackendOrder:   []string{"antigravity", "claude", "codex"},
				Router:         testRouter{defaultSel: RouteSelection{BackendID: "antigravity", Model: "gemini-4-neon-medium", RouteName: "default"}},
				ModelSelection: config.ModelSelection{
					Enabled: new(tt.enabled),
					Stages:  tt.stages,
					Sources: tt.sources,
				},
			}
			sel, backend, cfg, err := SelectBackendForRole(set, connector.Issue{}, selector.Context{}, tt.role)
			if tt.wantErrText != "" {
				if !errors.Is(err, ErrMissingAgentBackend) || !strings.Contains(err.Error(), tt.wantErrText) {
					t.Fatalf("SelectBackendForRole(%s) err = %v, want ErrMissingAgentBackend containing %q", tt.role, err, tt.wantErrText)
				}
				if sel.BackendID != "" || backend != "" || cfg.ID != "" {
					t.Fatalf("SelectBackendForRole(%s) returned fallback selection=%+v backend=%q cfg=%+v on error", tt.role, sel, backend, cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("SelectBackendForRole(%s) error = %v", tt.role, err)
			}
			if sel.BackendID != tt.wantBackend || sel.Model != tt.wantModel || cfg.ID != tt.wantBackend {
				t.Fatalf("SelectBackendForRole(%s) = sel=%+v cfg=%+v, want backend=%q model=%q", tt.role, sel, cfg, tt.wantBackend, tt.wantModel)
			}
		})
	}

	t.Run("resume fails closed when required stage backend is missing or mismatched", func(t *testing.T) {
		t.Parallel()
		fallbackResume := SelectionRequest{
			Resume: true,
			ResumeState: store.AgentResumeState{
				ProviderThreadID: "thread-fallback",
				RuntimeIdentity:  agentidentity.Configured("antigravity", config.AgentBackendAntigravity, "default", roleCode, "gemini-4-neon-medium", "", "", "", time.Now()),
			},
		}
		codexResume := SelectionRequest{
			Resume: true,
			ResumeState: store.AgentResumeState{
				ProviderThreadID: "thread-codex",
				RuntimeIdentity:  agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.code", roleCode, "gpt-6.2-sol", "", "", "", time.Now()),
			},
		}
		for _, tc := range []struct {
			name           string
			role           string
			req            SelectionRequest
			stages         map[string]config.ModelSelectionStage
			sources        map[string]string
			backendConfigs map[string]config.AgentBackend
			backends       map[string]string
			wantBackend    string
			wantModel      string
			wantErrText    string
		}{
			{
				name: "retained fallback session fails closed when required codex omitted from detent.yaml",
				req:  fallbackResume,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
				backends:       map[string]string{"antigravity": "agy-backend"},
				wantErrText:    "not configured in detent.yaml",
			},
			{
				name: "retained fallback session fails closed when required codex is configured",
				req:  fallbackResume,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "codex": "codex-backend"},
				wantErrText:    "does not match stage",
			},
			{
				name: "retained fallback session fails closed for model-only validator stage with allowed codex omitted",
				role: roleValidator,
				req:  fallbackResume,
				stages: map[string]config.ModelSelectionStage{
					roleValidator: {Model: new("gpt-6.2-astra")},
				},
				sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
				backends:       map[string]string{"antigravity": "agy-backend"},
				wantErrText:    "not configured in detent.yaml",
			},
			{
				name: "retained code session continues for model-only code stage with legacy allowed codex",
				role: roleCode,
				req:  fallbackResume,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Model: new("gpt-6.2-sol")},
				},
				sources:        map[string]string{"allowed_backends": config.AgentBackendCodex},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg},
				backends:       map[string]string{"antigravity": "agy-backend"},
				wantBackend:    "antigravity",
				wantModel:      "gemini-4-neon-medium",
			},
			{
				name: "retained codex session continues when required codex is configured and available",
				req:  codexResume,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "codex": "codex-backend"},
				wantBackend:    "codex",
				wantModel:      "gpt-6.2-sol",
			},
			{
				name: "rework inheriting code stage backend fails closed on mismatched retained session",
				role: "rework",
				req:  fallbackResume,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "codex": "codex-backend"},
				wantErrText:    "does not match stage",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				set := BackendSet[string]{
					Backends:       tc.backends,
					BackendConfigs: tc.backendConfigs,
					BackendOrder:   []string{"antigravity", "codex"},
					Router:         testRouter{defaultSel: RouteSelection{BackendID: "antigravity", Model: "gemini-4-neon-medium", RouteName: "default"}},
					ModelSelection: config.ModelSelection{
						Enabled: new(true),
						Stages:  tc.stages,
						Sources: tc.sources,
					},
				}
				role := tc.role
				if role == "" {
					role = roleCode
				}
				sel, backend, cfg, err := SelectRequestBackend(set, tc.req, selector.Context{}, role)
				if tc.wantErrText != "" {
					if !errors.Is(err, ErrMissingAgentBackend) || !strings.Contains(err.Error(), tc.wantErrText) {
						t.Fatalf("SelectRequestBackend() err = %v, want ErrMissingAgentBackend containing %q", err, tc.wantErrText)
					}
					if sel.BackendID != "" || backend != "" || cfg.ID != "" {
						t.Fatalf("SelectRequestBackend() returned fallback selection=%+v backend=%q cfg=%+v on error", sel, backend, cfg)
					}
					return
				}
				if err != nil {
					t.Fatalf("SelectRequestBackend() error = %v", err)
				}
				if sel.BackendID != tc.wantBackend || sel.Model != tc.wantModel || cfg.ID != tc.wantBackend {
					t.Fatalf("SelectRequestBackend() = sel=%+v cfg=%+v, want backend=%q model=%q", sel, cfg, tc.wantBackend, tc.wantModel)
				}
			})
		}
	})

	t.Run("SelectReadOnlyBackend fails closed when explicit stage backend cannot run read-only", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name           string
			role           string
			stages         map[string]config.ModelSelectionStage
			backendConfigs map[string]config.AgentBackend
			backends       map[string]string
			wantRole       string
			wantBackend    string
			wantModel      string
			wantErrText    string
		}{
			{
				name: "explicit plan stage on antigravity fails closed instead of substituting route or claude",
				role: rolePlan,
				stages: map[string]config.ModelSelectionStage{
					rolePlan: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
				wantErrText:    "does not support read-only execution",
			},
			{
				name: "explicit code stage on antigravity without routine stage fails closed instead of substituting routine codex or claude",
				role: roleCode,
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
				wantErrText:    "does not support read-only execution",
			},
			{
				name: "rework inheriting explicit code stage on antigravity without routine stage fails closed instead of substituting routine codex",
				role: "rework",
				stages: map[string]config.ModelSelectionStage{
					roleCode: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
				wantErrText:    "does not support read-only execution",
			},
			{
				name: "explicit code stage on antigravity with routine stage missing from detent.yaml fails closed",
				role: roleCode,
				stages: map[string]config.ModelSelectionStage{
					roleCode:    {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
					roleRoutine: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
				wantErrText:    "not configured in detent.yaml",
			},
			{
				name: "explicit code stage on antigravity with routine stage on antigravity fails closed",
				role: roleCode,
				stages: map[string]config.ModelSelectionStage{
					roleCode:    {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
					roleRoutine: {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend"},
				wantErrText:    "does not support read-only execution",
			},
			{
				name: "explicit code stage on antigravity uses explicitly configured read-only routine stage",
				role: roleCode,
				stages: map[string]config.ModelSelectionStage{
					roleCode:    {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon-medium")},
					roleRoutine: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-astra")},
				},
				backendConfigs: map[string]config.AgentBackend{"antigravity": antigravityCfg, "claude": claudeCfg, "codex": codexCfg},
				backends:       map[string]string{"antigravity": "agy-backend", "claude": "claude-backend", "codex": "codex-backend"},
				wantRole:       roleRoutine,
				wantBackend:    "codex",
				wantModel:      "gpt-6.2-astra",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				set := BackendSet[string]{
					Backends:       tc.backends,
					BackendConfigs: tc.backendConfigs,
					BackendOrder:   []string{"antigravity", "claude", "codex"},
					Router: roleMapRouter{routes: map[string]RouteSelection{
						roleCode:    {BackendID: "antigravity", Model: "gemini-4-neon-medium", RouteName: "default"},
						rolePlan:    {BackendID: "codex", Model: "gpt-5-plan", RouteName: "plan"},
						roleRoutine: {BackendID: "codex", Model: "gpt-6.2-astra", RouteName: "routine"},
					}},
					ModelSelection: config.ModelSelection{
						Enabled: new(true),
						Stages:  tc.stages,
					},
				}
				gotRole, sel, backend, cfg, err := SelectReadOnlyBackend(set, connector.Issue{}, selector.Context{}, tc.role)
				if tc.wantErrText != "" {
					if !errors.Is(err, ErrMissingAgentBackend) || !strings.Contains(err.Error(), tc.wantErrText) {
						t.Fatalf("SelectReadOnlyBackend(%s) err = %v, want ErrMissingAgentBackend containing %q", tc.role, err, tc.wantErrText)
					}
					if sel.BackendID != "" || backend != "" || cfg.ID != "" {
						t.Fatalf("SelectReadOnlyBackend(%s) returned fallback selection=%+v backend=%q cfg=%+v on error", tc.role, sel, backend, cfg)
					}
					return
				}
				if err != nil {
					t.Fatalf("SelectReadOnlyBackend(%s) error = %v", tc.role, err)
				}
				if gotRole != tc.wantRole || sel.BackendID != tc.wantBackend || sel.Model != tc.wantModel || cfg.ID != tc.wantBackend {
					t.Fatalf("SelectReadOnlyBackend(%s) = role=%q sel=%+v cfg=%+v, want role=%q backend=%q model=%q", tc.role, gotRole, sel, cfg, tc.wantRole, tc.wantBackend, tc.wantModel)
				}
			})
		}
	})

	t.Run("VerifyStageExecutionIdentity rejects absent or non-runtime resolved model or backend when required", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			observed        agentidentity.Identity
			requireObserved bool
			wantErr         string
		}{
			{
				name:            "missing resolved model fails when required",
				observed:        agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", roleValidator, "gpt-6.2-astra", "", "", "", time.Now()),
				requireObserved: true,
				wantErr:         "did not report a resolved model",
			},
			{
				name: "configured provenance resolved model fails when required",
				observed: agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", roleValidator, "gpt-6.2-astra", "", "", "", time.Now()).
					Merge(agentidentity.Identity{ResolvedModel: agentidentity.NewValue("gpt-6.2-astra", agentidentity.ProvenanceConfigured)}),
				requireObserved: true,
				wantErr:         "did not report a runtime-observed resolved model",
			},
			{
				name: "catalog default provenance resolved model fails when required",
				observed: agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", roleValidator, "gpt-6.2-astra", "", "", "", time.Now()).
					Merge(agentidentity.Identity{ResolvedModel: agentidentity.NewValue("gpt-6.2-astra", agentidentity.ProvenanceCatalogDefault)}),
				requireObserved: true,
				wantErr:         "did not report a runtime-observed resolved model",
			},
			{
				name: "unknown provenance resolved model fails when required",
				observed: agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", roleValidator, "gpt-6.2-astra", "", "", "", time.Now()).
					Merge(agentidentity.Identity{ResolvedModel: agentidentity.NewValue("gpt-6.2-astra", agentidentity.ProvenanceUnknown)}),
				requireObserved: true,
				wantErr:         "did not report a runtime-observed resolved model",
			},
			{
				name:            "empty observed identity fails when required",
				observed:        agentidentity.Identity{},
				requireObserved: true,
				wantErr:         "did not report an execution backend",
			},
			{
				name: "matching runtime-observed resolved model passes",
				observed: agentidentity.Configured("codex", config.AgentBackendCodex, "model_selection.validator", roleValidator, "gpt-6.2-astra", "", "", "", time.Now()).
					Merge(agentidentity.RuntimeUpdate("gpt-6.2-astra", "openai", "medium", "", time.Now())),
				requireObserved: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				err := VerifyStageExecutionIdentity(roleValidator, "codex", config.AgentBackendCodex, "gpt-6.2-astra", tc.observed, tc.requireObserved)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("VerifyStageExecutionIdentity() err = %v, want substring %q", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("VerifyStageExecutionIdentity() error = %v", err)
				}
			})
		}
	})
}
