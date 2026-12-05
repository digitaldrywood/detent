package config

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestModelSelectionValidation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		selection   ModelSelection
		wantProblem string
	}{
		{
			name: "flat stage-only config passes without legacy fields",
			selection: ModelSelection{
				Enabled: new(true),
				Stages: map[string]ModelSelectionStage{
					"code":           {Backend: new(AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
					"rework":         {Backend: new(AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
					"merge":          {Backend: new(AgentBackendAntigravity), Model: new("gemini-4-neon-medium"), Effort: new("medium")},
					"plan":           {Backend: new(AgentBackendClaudeCode), Model: new("claude-fable-5-2"), Effort: new("high")},
					"review":         {Backend: new(AgentBackendClaudeCode), Model: new("claude-fable-5-2"), Effort: new("high")},
					"validator":      {Backend: new(AgentBackendClaudeCode), Model: new("claude-fable-5-2"), Effort: new("high")},
					"security_audit": {Backend: new(AgentBackendClaudeCode), Model: new("claude-fable-5-2"), Effort: new("high")},
					"routine":        {Backend: new(AgentBackendClaudeCode), Model: new("claude-fable-5-2"), Effort: new("medium")},
				},
			},
		},
		{
			name: "disabled with no stages passes",
			selection: ModelSelection{
				Enabled: new(false),
			},
		},
		{
			name:        "enabled without stages fails",
			selection:   ModelSelection{Enabled: new(true)},
			wantProblem: "agents.model_selection.stages is required when enabled",
		},
		{
			name: "invalid stage name fails closed",
			selection: ModelSelection{
				Enabled: new(true),
				Stages: map[string]ModelSelectionStage{
					"bogus": {Backend: new(AgentBackendCodex), Model: new("gpt-6.1-sol")},
				},
			},
			wantProblem: "agents.model_selection.stages.bogus is not a supported stage",
		},
		{
			name: "invalid backend fails closed",
			selection: ModelSelection{
				Enabled: new(true),
				Stages: map[string]ModelSelectionStage{
					"code": {Backend: new("unknown_backend"), Model: new("gpt-6.1-sol")},
				},
			},
			wantProblem: "agents.model_selection.stages.code.backend must be one of",
		},
		{
			name: "max effort fails closed",
			selection: ModelSelection{
				Enabled: new(true),
				Stages: map[string]ModelSelectionStage{
					"plan": {Model: new("gpt-6-astra"), Effort: new("max")},
				},
			},
			wantProblem: "agents.model_selection.stages.plan.effort must not automatically assign max",
		},
		{
			name: "invalid effort fails closed",
			selection: ModelSelection{
				Enabled: new(true),
				Stages: map[string]ModelSelectionStage{
					"code": {Model: new("gpt-6.1-sol"), Effort: new("turbo")},
				},
			},
			wantProblem: "agents.model_selection.stages.code.effort must be one of",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			problems := strings.Join(tt.selection.Validate(), "; ")
			if tt.wantProblem == "" {
				if problems != "" {
					t.Fatalf("Validate() = %q, want no problems", problems)
				}
				return
			}
			if !strings.Contains(problems, tt.wantProblem) {
				t.Fatalf("Validate() = %q, want substring %q", problems, tt.wantProblem)
			}
		})
	}
}

func TestModelSelectionLegacyJSONDecoding(t *testing.T) {
	t.Parallel()
	legacyPayload := `{
		"enabled": true,
		"preset": "sol_first",
		"normal_model": "gpt-6.1-sol",
		"complex_model": "gpt-6-astra",
		"backend_kinds": ["codex"],
		"default_level": "normal",
		"levels": {
			"normal": {"model": "normal", "effort": "high", "max_session_tokens": 1000},
			"complex": {"model": "normal", "effort": "high"},
			"very_complex": {"model": "complex", "effort": "medium"}
		},
		"stages": {
			"plan": {"model": "complex", "effort": "low", "issue_complexity": false},
			"code": {"issue_complexity": true},
			"review": {"backend": "claude_code", "model": "claude-fable-5-2", "effort": "medium", "issue_complexity": false},
			"validator": {"model": "complex", "effort": "medium", "issue_complexity": false},
			"merge": {"issue_complexity": false}
		},
		"rules": [{"name": "very_complex", "level": "very_complex", "selector": {"labels": {"include": ["complexity:very-complex"]}}}],
		"unavailable": "fallback",
		"fallback_order": ["normal"]
	}`
	decoded, err := UnmarshalStoredModelSelection([]byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(legacy) error = %v", err)
	}
	if !decoded.Active() {
		t.Fatal("expected decoded legacy selection to be active")
	}
	if problems := decoded.Validate(); len(problems) > 0 {
		t.Fatalf("decoded legacy selection invalid: %v", problems)
	}
	checkStage := func(name, wantBackend, wantModel, wantEffort string) {
		t.Helper()
		st, ok := decoded.Stages[name]
		if !ok {
			t.Fatalf("missing stage %q", name)
		}
		if got := selectionString(st.Backend); got != wantBackend {
			t.Fatalf("stage %s backend = %q, want %q", name, got, wantBackend)
		}
		if got := selectionString(st.Model); got != wantModel {
			t.Fatalf("stage %s model = %q, want %q", name, got, wantModel)
		}
		if got := selectionString(st.Effort); got != wantEffort {
			t.Fatalf("stage %s effort = %q, want %q", name, got, wantEffort)
		}
	}
	checkStage("plan", "", "gpt-6-astra", "low")
	checkStage("code", "", "gpt-6.1-sol", "high")
	checkStage("review", "claude_code", "claude-fable-5-2", "medium")
	checkStage("validator", "", "gpt-6-astra", "medium")
	checkStage("merge", "", "gpt-6.1-sol", "high")

	// Re-marshaling writes only flat fields without legacy keys.
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("Marshal(decoded) error = %v", err)
	}
	for _, legacyKey := range []string{"normal_model", "complex_model", "default_level", "levels", "rules", "backend_kinds", "unavailable", "fallback_order", "issue_complexity"} {
		if strings.Contains(string(encoded), legacyKey) {
			t.Fatalf("re-encoded JSON still contains legacy key %q: %s", legacyKey, encoded)
		}
	}

	// Legacy review stage without backend/model must not gain a backfilled model.
	reviewUnset, err := UnmarshalStoredModelSelection([]byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"review":{"issue_complexity":false}}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(reviewUnset) error = %v", err)
	}
	if reviewUnset.Stages["review"].Model != nil || reviewUnset.Stages["review"].Backend != nil {
		t.Fatalf("review stage unexpectedly backfilled: %+v", reviewUnset.Stages["review"])
	}

	// Project override using legacy alias resolves against organization base and preserves inherited effort.
	projectOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"plan":{"model":"complex"}}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(project) error = %v", err)
	}
	if got := selectionString(projectOverride.Stages["plan"].Model); got != "gpt-6-astra" {
		t.Fatalf("project plan model = %q, want %q", got, "gpt-6-astra")
	}
	if projectOverride.Stages["plan"].Effort != nil {
		t.Fatalf("project plan effort = %q, want nil to preserve org effort", *projectOverride.Stages["plan"].Effort)
	}
	effective := ResolveCloudModelSelection(decoded, projectOverride)
	if got := selectionString(effective.Stages["plan"].Model); got != "gpt-6-astra" {
		t.Fatalf("effective plan model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(effective.Stages["plan"].Effort); got != "low" {
		t.Fatalf("effective plan effort = %q, want %q", got, "low")
	}

	// Strict decoding for current writes rejects legacy ladder fields.
	var strict ModelSelection
	dec := json.NewDecoder(bytes.NewReader([]byte(`{"enabled":true,"preset":"sol_first"}`)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err == nil {
		t.Fatalf("strict decode unexpectedly accepted legacy preset payload: %+v", strict)
	}
}
