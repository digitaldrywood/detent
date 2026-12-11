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
			name: "disabled with invalid stage name fails closed",
			selection: ModelSelection{
				Enabled: new(false),
				Stages: map[string]ModelSelectionStage{
					"bogus": {Backend: new(AgentBackendCodex)},
				},
			},
			wantProblem: "agents.model_selection.stages.bogus is not a supported stage",
		},
		{
			name: "disabled with invalid backend fails closed",
			selection: ModelSelection{
				Enabled: new(false),
				Stages: map[string]ModelSelectionStage{
					"code": {Backend: new("unknown_backend")},
				},
			},
			wantProblem: "agents.model_selection.stages.code.backend must be one of",
		},
		{
			name: "disabled with invalid effort fails closed",
			selection: ModelSelection{
				Enabled: new(false),
				Stages: map[string]ModelSelectionStage{
					"code": {Effort: new("turbo")},
				},
			},
			wantProblem: "agents.model_selection.stages.code.effort must be one of",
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

	t.Run("configured backend IDs accepted and unknown or disabled IDs rejected", func(t *testing.T) {
		t.Parallel()
		backends := []AgentBackend{
			{ID: "agy-review", Kind: AgentBackendAntigravity},
			{ID: "disabled-review", Kind: AgentBackendAntigravity, Disabled: true},
		}
		for _, tc := range []struct {
			name        string
			backend     string
			wantProblem string
		}{
			{name: "configured backend id passes", backend: "agy-review"},
			{name: "disabled backend id rejected", backend: "disabled-review", wantProblem: "agents.model_selection.stages.review.backend must be one of"},
			{name: "unknown backend id rejected", backend: "missing-review", wantProblem: "agents.model_selection.stages.review.backend must be one of"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sel := ModelSelection{
					Enabled: new(true),
					Stages: map[string]ModelSelectionStage{
						"review": {Backend: new(tc.backend), Model: new("gemini-4-neon-medium")},
					},
				}
				problems := strings.Join(sel.ValidateWithBackends(backends), "; ")
				if tc.wantProblem == "" {
					if problems != "" {
						t.Fatalf("ValidateWithBackends() = %q, want no problems", problems)
					}
					return
				}
				if !strings.Contains(problems, tc.wantProblem) {
					t.Fatalf("ValidateWithBackends() = %q, want substring %q", problems, tc.wantProblem)
				}
			})
		}
	})

	t.Run("preserved recovered stage backend IDs accepted only on their original stage", func(t *testing.T) {
		t.Parallel()
		previous := ModelSelection{
			Enabled: new(true),
			Stages: map[string]ModelSelectionStage{
				"review": {Backend: new("agy-review"), Model: new("gemini-4-neon-medium")},
			},
		}
		for _, tc := range []struct {
			name        string
			stages      map[string]ModelSelectionStage
			wantProblem string
		}{
			{
				name: "unchanged recovered review backend passes alongside plan edit",
				stages: map[string]ModelSelectionStage{
					"plan":   {Backend: new("claude_code"), Model: new("claude-sonnet-4-6"), Effort: new("low")},
					"review": {Backend: new("agy-review"), Model: new("gemini-4-neon-medium")},
				},
			},
			{
				name: "moving recovered backend id to another stage is rejected",
				stages: map[string]ModelSelectionStage{
					"plan": {Backend: new("agy-review"), Model: new("gemini-4-neon-medium")},
				},
				wantProblem: "agents.model_selection.stages.plan.backend must be one of",
			},
			{
				name: "newly supplied unknown backend id on review is rejected",
				stages: map[string]ModelSelectionStage{
					"review": {Backend: new("unknown-review"), Model: new("gemini-4-neon-medium")},
				},
				wantProblem: "agents.model_selection.stages.review.backend must be one of",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				sel := ModelSelection{Enabled: new(true), Stages: tc.stages}
				problems := strings.Join(sel.ValidatePreservingStageBackends(previous), "; ")
				if tc.wantProblem == "" {
					if problems != "" {
						t.Fatalf("ValidatePreservingStageBackends() = %q, want no problems", problems)
					}
					return
				}
				if !strings.Contains(problems, tc.wantProblem) {
					t.Fatalf("ValidatePreservingStageBackends() = %q, want substring %q", problems, tc.wantProblem)
				}
			})
		}
	})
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

	// Project level-only override preserves inherited explicit stage fields before filling from level.
	levelOnlyOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"plan":{"level":"normal"},"code":{"level":"very_complex"}}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(levelOnly) error = %v", err)
	}
	if levelOnlyOverride.Stages["plan"].Model != nil || levelOnlyOverride.Stages["plan"].Effort != nil {
		t.Fatalf("level-only plan override unexpectedly overwrote inherited fields: %+v", levelOnlyOverride.Stages["plan"])
	}
	levelOnlyEffective := ResolveCloudModelSelection(decoded, levelOnlyOverride)
	if got := selectionString(levelOnlyEffective.Stages["plan"].Model); got != "gpt-6-astra" {
		t.Fatalf("level-only effective plan model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(levelOnlyEffective.Stages["plan"].Effort); got != "low" {
		t.Fatalf("level-only effective plan effort = %q, want %q", got, "low")
	}
	if got := selectionString(levelOnlyEffective.Stages["code"].Model); got != "gpt-6-astra" {
		t.Fatalf("level-only effective code model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(levelOnlyEffective.Stages["code"].Effort); got != "medium" {
		t.Fatalf("level-only effective code effort = %q, want %q", got, "medium")
	}

	// Partial legacy stages map preserves custom normal_model on omitted stages.
	partialLegacy := []byte(`{
		"enabled": true,
		"normal_model": "gpt-6.2-custom",
		"default_level": "normal",
		"levels": {"normal": {"model": "normal", "effort": "high"}},
		"stages": {
			"plan": {"model": "gpt-6-astra", "effort": "low", "issue_complexity": false}
		}
	}`)
	partialDecoded, err := UnmarshalStoredModelSelection(partialLegacy)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(partialLegacy) error = %v", err)
	}
	if got := selectionString(partialDecoded.Stages["code"].Model); got != "gpt-6.2-custom" {
		t.Fatalf("partial legacy code model = %q, want %q", got, "gpt-6.2-custom")
	}
	if got := selectionString(partialDecoded.Stages["code"].Effort); got != "high" {
		t.Fatalf("partial legacy code effort = %q, want %q", got, "high")
	}
	if got := selectionString(partialDecoded.Stages["plan"].Model); got != "gpt-6-astra" {
		t.Fatalf("partial legacy plan model = %q, want %q", got, "gpt-6-astra")
	}
	if partialDecoded.Stages["review"].Model != nil {
		t.Fatalf("partial legacy review model unexpectedly set: %+v", partialDecoded.Stages["review"])
	}

	// Partial legacy stages map without preset preserves default_level on omitted plan and validator stages.
	singleCodeLegacy := []byte(`{
		"enabled": true,
		"normal_model": "gpt-6.1-sol",
		"complex_model": "gpt-6-astra",
		"default_level": "normal",
		"levels": {"normal": {"model": "normal", "effort": "high"}},
		"stages": {
			"code": {"issue_complexity": true}
		}
	}`)
	singleCodeDecoded, err := UnmarshalStoredModelSelection(singleCodeLegacy)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(singleCodeLegacy) error = %v", err)
	}
	for _, stageName := range []string{"code", "plan", "validator"} {
		if got := selectionString(singleCodeDecoded.Stages[stageName].Model); got != "gpt-6.1-sol" {
			t.Fatalf("single-code legacy %s model = %q, want %q", stageName, got, "gpt-6.1-sol")
		}
		if got := selectionString(singleCodeDecoded.Stages[stageName].Effort); got != "high" {
			t.Fatalf("single-code legacy %s effort = %q, want %q", stageName, got, "high")
		}
	}

	// Legacy empty stages map clears inherited stage overrides and materializes default_level defaults.
	emptyStagesOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"default_level":"normal","stages":{}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(emptyStages) error = %v", err)
	}
	emptyStagesEffective := ResolveCloudModelSelection(decoded, emptyStagesOverride)
	if problems := emptyStagesEffective.Validate(); len(problems) > 0 {
		t.Fatalf("empty stages effective invalid: %v", problems)
	}
	if got := selectionString(emptyStagesEffective.Stages["code"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("empty stages effective code model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(emptyStagesEffective.Stages["code"].Effort); got != "high" {
		t.Fatalf("empty stages effective code effort = %q, want %q", got, "high")
	}
	if got := selectionString(emptyStagesEffective.Stages["plan"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("empty stages effective plan model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(emptyStagesEffective.Stages["plan"].Effort); got != "high" {
		t.Fatalf("empty stages effective plan effort = %q, want %q", got, "high")
	}
	if got := selectionString(emptyStagesEffective.Stages["review"].Backend); got != "" {
		t.Fatalf("empty stages effective review backend = %q, want empty", got)
	}
	if got := selectionString(emptyStagesEffective.Stages["review"].Model); got != "" {
		t.Fatalf("empty stages effective review model = %q, want empty", got)
	}
	if got := selectionString(emptyStagesEffective.Stages["review"].Effort); got != "high" {
		t.Fatalf("empty stages effective review effort = %q, want %q", got, "high")
	}

	// Split legacy records: org clears stages ({}) and project changes default_level (very_complex).
	orgClearedStages, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgClearedStages) error = %v", err)
	}
	projectVeryComplex, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"default_level":"very_complex"}`), []byte(legacyPayload), []byte(`{"stages":{}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectVeryComplex) error = %v", err)
	}
	splitEffective := ResolveCloudModelSelection(ResolveCloudModelSelection(decoded, orgClearedStages), projectVeryComplex)
	if problems := splitEffective.Validate(); len(problems) > 0 {
		t.Fatalf("split empty-stages/default_level effective invalid: %v", problems)
	}
	if got := selectionString(splitEffective.Stages["code"].Model); got != "gpt-6-astra" {
		t.Fatalf("split effective code model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(splitEffective.Stages["code"].Effort); got != "medium" {
		t.Fatalf("split effective code effort = %q, want %q", got, "medium")
	}

	// Legacy project override supplying only review backend preserves inherited normal-level model.
	reviewBackendOnly, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"review":{"backend":"codex"}}}`), []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"review":{"issue_complexity":false}}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(reviewBackendOnly) error = %v", err)
	}
	reviewBackendEffective := ResolveCloudModelSelection(reviewUnset, reviewBackendOnly)
	if got := selectionString(reviewBackendEffective.Stages["review"].Backend); got != "codex" {
		t.Fatalf("review backend-only effective backend = %q, want %q", got, "codex")
	}
	if got := selectionString(reviewBackendEffective.Stages["review"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("review backend-only effective model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(reviewBackendEffective.Stages["review"].Effort); got != "high" {
		t.Fatalf("review backend-only effective effort = %q, want %q", got, "high")
	}

	// Explicit empty legacy effort resolves against the selected level instead of clearing the ceiling.
	emptyEffortOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"code":{"level":"normal","effort":""}}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(emptyEffort) error = %v", err)
	}
	if got := selectionString(emptyEffortOverride.Stages["code"].Effort); got != "high" {
		t.Fatalf("empty effort override code effort = %q, want %q", got, "high")
	}
	emptyEffortEffective := ResolveCloudModelSelection(decoded, emptyEffortOverride)
	if got := selectionString(emptyEffortEffective.Stages["code"].Effort); got != "high" {
		t.Fatalf("empty effort effective code effort = %q, want %q", got, "high")
	}

	// Explicit empty legacy level clears an inherited stage level back to default_level.
	orgVeryComplexCode, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"code":{"level":"very_complex"}}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgVeryComplexCode) error = %v", err)
	}
	projectClearedCodeLevel, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"stages":{"code":{"level":""}}}`), []byte(legacyPayload), []byte(`{"stages":{"code":{"level":"very_complex"}}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectClearedCodeLevel) error = %v", err)
	}
	clearedCodeLevelEffective := ResolveCloudModelSelection(ResolveCloudModelSelection(decoded, orgVeryComplexCode), projectClearedCodeLevel)
	if got := selectionString(clearedCodeLevelEffective.Stages["code"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("cleared code level effective model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(clearedCodeLevelEffective.Stages["code"].Effort); got != "high" {
		t.Fatalf("cleared code level effective effort = %q, want %q", got, "high")
	}

	// Explicit empty review model clears inherited org review model without retaining it or backfilling a default.
	orgReviewModelOnlyRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"review":{"model":"claude-fable-5-2","issue_complexity":false}}}`)
	orgReviewModelOnly, err := UnmarshalStoredModelSelection(orgReviewModelOnlyRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(orgReviewModelOnly) error = %v", err)
	}
	projectClearedReviewModel, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"review":{"model":""}}}`), orgReviewModelOnlyRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(projectClearedReviewModel) error = %v", err)
	}
	if projectClearedReviewModel.Stages["review"].Model == nil || *projectClearedReviewModel.Stages["review"].Model != "" {
		t.Fatalf("project cleared review model = %v, want explicit empty string", projectClearedReviewModel.Stages["review"].Model)
	}
	clearedReviewModelEffective := ResolveCloudModelSelection(orgReviewModelOnly, projectClearedReviewModel)
	if got := selectionString(clearedReviewModelEffective.Stages["review"].Model); got != "" {
		t.Fatalf("cleared review model effective model = %q, want empty", got)
	}

	// Explicit empty review backend and model clears both org review fields without backfilling normal level model.
	projectClearedReviewBackendAndModel, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"review":{"backend":"","model":""}}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(projectClearedReviewBackendAndModel) error = %v", err)
	}
	clearedReviewBothEffective := ResolveCloudModelSelection(decoded, projectClearedReviewBackendAndModel)
	if got := selectionString(clearedReviewBothEffective.Stages["review"].Backend); got != "" {
		t.Fatalf("cleared review backend+model effective backend = %q, want empty", got)
	}
	if got := selectionString(clearedReviewBothEffective.Stages["review"].Model); got != "" {
		t.Fatalf("cleared review backend+model effective model = %q, want empty", got)
	}

	// Clearing only an inherited review backend clears a model synthesized solely from that backend,
	// while preserving an explicitly inherited org review model.
	legacyReviewUnsetDefaultsRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"review":{"issue_complexity":false}}}`)
	legacyReviewUnsetDefaults, err := UnmarshalStoredModelSelection(legacyReviewUnsetDefaultsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(legacyReviewUnsetDefaults) error = %v", err)
	}
	orgReviewBackendOnlyRaw := []byte(`{"stages":{"review":{"backend":"codex","issue_complexity":false}}}`)
	orgReviewBackendOnly, err := UnmarshalStoredModelSelectionWithBase(orgReviewBackendOnlyRaw, legacyReviewUnsetDefaultsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgReviewBackendOnly) error = %v", err)
	}
	orgReviewBackendEffective := ResolveCloudModelSelection(legacyReviewUnsetDefaults, orgReviewBackendOnly)
	if got := selectionString(orgReviewBackendEffective.Stages["review"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("org review backend-only effective model = %q, want %q", got, "gpt-6.1-sol")
	}
	projectClearedReviewBackendOnly, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"stages":{"review":{"backend":""}}}`), legacyReviewUnsetDefaultsRaw, orgReviewBackendOnlyRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectClearedReviewBackendOnly) error = %v", err)
	}
	clearedReviewBackendEffective := ResolveCloudModelSelection(orgReviewBackendEffective, projectClearedReviewBackendOnly)
	if got := selectionString(clearedReviewBackendEffective.Stages["review"].Backend); got != "" {
		t.Fatalf("cleared review backend-only effective backend = %q, want empty", got)
	}
	if got := selectionString(clearedReviewBackendEffective.Stages["review"].Model); got != "" {
		t.Fatalf("cleared review backend-only effective model = %q, want empty", got)
	}

	orgReviewExplicitModelRaw := []byte(`{"stages":{"review":{"backend":"codex","model":"claude-fable-5-2","issue_complexity":false}}}`)
	orgReviewExplicitModel, err := UnmarshalStoredModelSelectionWithBase(orgReviewExplicitModelRaw, legacyReviewUnsetDefaultsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgReviewExplicitModel) error = %v", err)
	}
	orgReviewExplicitModelEffective := ResolveCloudModelSelection(legacyReviewUnsetDefaults, orgReviewExplicitModel)
	projectClearedBackendPreservesExplicitModel, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"stages":{"review":{"backend":""}}}`), legacyReviewUnsetDefaultsRaw, orgReviewExplicitModelRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectClearedBackendPreservesExplicitModel) error = %v", err)
	}
	preservedModelEffective := ResolveCloudModelSelection(orgReviewExplicitModelEffective, projectClearedBackendPreservesExplicitModel)
	if got := selectionString(preservedModelEffective.Stages["review"].Backend); got != "" {
		t.Fatalf("cleared review backend with explicit org model effective backend = %q, want empty", got)
	}
	if got := selectionString(preservedModelEffective.Stages["review"].Model); got != "claude-fable-5-2" {
		t.Fatalf("cleared review backend with explicit org model effective model = %q, want %q", got, "claude-fable-5-2")
	}

	// Saved legacy review stage with explicit level and inherited backend retains the level model and effort.
	orgReviewExplicitLevelRaw := []byte(`{"stages":{"review":{"level":"very_complex"}}}`)
	legacyReviewUnsetBaseRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"review":{"issue_complexity":false}}}`)
	legacyReviewUnsetBase, err := UnmarshalStoredModelSelection(legacyReviewUnsetBaseRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(legacyReviewUnsetBase) error = %v", err)
	}
	orgReviewLevelOnly, err := UnmarshalStoredModelSelectionWithBase(orgReviewExplicitLevelRaw, legacyReviewUnsetBaseRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgReviewLevelOnly) error = %v", err)
	}
	orgReviewLevelOnlyEffective := ResolveCloudModelSelection(legacyReviewUnsetBase, orgReviewLevelOnly)
	if got := selectionString(orgReviewLevelOnlyEffective.Stages["review"].Backend); got != "" {
		t.Fatalf("review level-only inherited backend = %q, want empty", got)
	}
	if got := selectionString(orgReviewLevelOnlyEffective.Stages["review"].Model); got != "gpt-6-astra" {
		t.Fatalf("review level-only inherited backend model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(orgReviewLevelOnlyEffective.Stages["review"].Effort); got != "medium" {
		t.Fatalf("review level-only inherited backend effort = %q, want %q", got, "medium")
	}
	projectClearedReviewLevel, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"stages":{"review":{"level":""}}}`), legacyReviewUnsetBaseRaw, orgReviewExplicitLevelRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectClearedReviewLevel) error = %v", err)
	}
	clearedReviewLevelEffective := ResolveCloudModelSelection(orgReviewLevelOnlyEffective, projectClearedReviewLevel)
	if got := selectionString(clearedReviewLevelEffective.Stages["review"].Model); got != "" {
		t.Fatalf("cleared review explicit level model = %q, want empty", got)
	}
	if got := selectionString(clearedReviewLevelEffective.Stages["review"].Effort); got != "high" {
		t.Fatalf("cleared review explicit level effort = %q, want %q", got, "high")
	}

	// Current stored writes preserve literal model IDs like "normal" and "complex" even against a base.
	currentStored, err := MarshalStoredModelSelection(ModelSelection{
		Stages: map[string]ModelSelectionStage{
			"code": {Model: new("normal")},
			"plan": {Model: new("complex")},
		},
	})
	if err != nil {
		t.Fatalf("MarshalStoredModelSelection(current) error = %v", err)
	}
	currentDecoded, err := UnmarshalStoredModelSelectionWithBase(currentStored, []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(current) error = %v", err)
	}
	if got := selectionString(currentDecoded.Stages["code"].Model); got != "normal" {
		t.Fatalf("current stored code model = %q, want literal %q", got, "normal")
	}
	if got := selectionString(currentDecoded.Stages["plan"].Model); got != "complex" {
		t.Fatalf("current stored plan model = %q, want literal %q", got, "complex")
	}

	// Legacy project override without a stage model preserves literal model IDs inherited from a version-2 org record.
	currentOrgWithLiteralComplex, err := MarshalStoredModelSelection(ModelSelection{
		Enabled: new(true),
		Stages: map[string]ModelSelectionStage{
			"code": {Model: new("complex"), Effort: new("high")},
		},
	})
	if err != nil {
		t.Fatalf("MarshalStoredModelSelection(org literal complex) error = %v", err)
	}
	legacyProjectDefaultNormal, err := UnmarshalStoredModelSelectionWithBases(
		[]byte(`{"default_level":"normal"}`),
		[]byte(legacyPayload),
		currentOrgWithLiteralComplex,
	)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(legacy project over v2 org) error = %v", err)
	}
	if got := selectionString(legacyProjectDefaultNormal.Stages["code"].Model); got != "complex" {
		t.Fatalf("legacy project over v2 org code model = %q, want literal %q", got, "complex")
	}
	if got := selectionString(legacyProjectDefaultNormal.Stages["plan"].Model); got != "gpt-6-astra" {
		t.Fatalf("legacy project over v2 org plan model = %q, want %q", got, "gpt-6-astra")
	}

	// Legacy project override that explicitly writes "complex" still resolves that legacy alias.
	legacyProjectExplicitAlias, err := UnmarshalStoredModelSelectionWithBases(
		[]byte(`{"default_level":"normal","stages":{"code":{"model":"complex"}}}`),
		[]byte(legacyPayload),
		currentOrgWithLiteralComplex,
	)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(legacy project explicit alias) error = %v", err)
	}
	if got := selectionString(legacyProjectExplicitAlias.Stages["code"].Model); got != "gpt-6-astra" {
		t.Fatalf("legacy project explicit complex alias code model = %q, want %q", got, "gpt-6-astra")
	}

	// Disabled legacy org clearing stages preserves inherited level defaults when a project re-enables selection.
	orgDisabledEmptyStages, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"enabled":false,"default_level":"normal","stages":{}}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(orgDisabledEmptyStages) error = %v", err)
	}
	projectReenabled, err := UnmarshalStoredModelSelectionWithBases([]byte(`{"enabled":true}`), []byte(legacyPayload), []byte(`{"enabled":false,"default_level":"normal","stages":{}}`))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBases(projectReenabled) error = %v", err)
	}
	reenabledEffective := ResolveCloudModelSelection(ResolveCloudModelSelection(decoded, orgDisabledEmptyStages), projectReenabled)
	if problems := reenabledEffective.Validate(); len(problems) > 0 {
		t.Fatalf("re-enabled disabled-org effective invalid: %v", problems)
	}
	if got := selectionString(reenabledEffective.Stages["code"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("re-enabled effective code model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(reenabledEffective.Stages["code"].Effort); got != "high" {
		t.Fatalf("re-enabled effective code effort = %q, want %q", got, "high")
	}

	// Legacy project override clearing backend_kinds disables selection when no stage pins a backend.
	orgNoStageBackendsRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"plan":{"model":"complex","effort":"low","issue_complexity":false},"code":{"issue_complexity":true}}}`)
	orgNoStageBackends, err := UnmarshalStoredModelSelection(orgNoStageBackendsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(orgNoStageBackends) error = %v", err)
	}
	clearedBackendsOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"backend_kinds":[]}`), orgNoStageBackendsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(clearedBackends) error = %v", err)
	}
	clearedBackendsEffective := ResolveCloudModelSelection(orgNoStageBackends, clearedBackendsOverride)
	if problems := clearedBackendsEffective.Validate(); len(problems) > 0 {
		t.Fatalf("cleared backend_kinds effective invalid: %v", problems)
	}
	if clearedBackendsEffective.Active() {
		t.Fatalf("cleared backend_kinds effective unexpectedly active: %+v", clearedBackendsEffective)
	}

	// Legacy project override clearing backend_kinds preserves stages with explicit backends and clears others.
	clearedWithReviewBackendOverride, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"backend_kinds":[]}`), []byte(legacyPayload))
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(clearedWithReviewBackend) error = %v", err)
	}
	clearedWithReviewBackendEffective := ResolveCloudModelSelection(decoded, clearedWithReviewBackendOverride)
	if problems := clearedWithReviewBackendEffective.Validate(); len(problems) > 0 {
		t.Fatalf("cleared backend_kinds with review backend effective invalid: %v", problems)
	}
	if !clearedWithReviewBackendEffective.Active() {
		t.Fatalf("cleared backend_kinds with review backend should stay active: %+v", clearedWithReviewBackendEffective)
	}
	if got := selectionString(clearedWithReviewBackendEffective.Stages["code"].Model); got != "" {
		t.Fatalf("cleared backend_kinds code model = %q, want empty", got)
	}
	if got := selectionString(clearedWithReviewBackendEffective.Stages["code"].Effort); got != "" {
		t.Fatalf("cleared backend_kinds code effort = %q, want empty", got)
	}
	if got := selectionString(clearedWithReviewBackendEffective.Stages["review"].Backend); got != "claude_code" {
		t.Fatalf("cleared backend_kinds review backend = %q, want %q", got, "claude_code")
	}
	if got := selectionString(clearedWithReviewBackendEffective.Stages["review"].Model); got != "claude-fable-5-2" {
		t.Fatalf("cleared backend_kinds review model = %q, want %q", got, "claude-fable-5-2")
	}

	// Legacy org with cleared backend_kinds can be re-enabled by a project restoring backend_kinds.
	orgClearedBackendsRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","backend_kinds":[],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"code":{"issue_complexity":true}}}`)
	orgClearedBackends, err := UnmarshalStoredModelSelection(orgClearedBackendsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(orgClearedBackends) error = %v", err)
	}
	if orgClearedBackends.Active() {
		t.Fatalf("org cleared backend_kinds unexpectedly active: %+v", orgClearedBackends)
	}
	projectRestoredBackends, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"backend_kinds":["codex"]}`), orgClearedBackendsRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(projectRestoredBackends) error = %v", err)
	}
	restoredBackendsEffective := ResolveCloudModelSelection(orgClearedBackends, projectRestoredBackends)
	if problems := restoredBackendsEffective.Validate(); len(problems) > 0 {
		t.Fatalf("restored backend_kinds effective invalid: %v", problems)
	}
	if !restoredBackendsEffective.Active() {
		t.Fatalf("restored backend_kinds effective should be active: %+v", restoredBackendsEffective)
	}
	if got := selectionString(restoredBackendsEffective.Stages["code"].Model); got != "gpt-6.1-sol" {
		t.Fatalf("restored backend_kinds code model = %q, want %q", got, "gpt-6.1-sol")
	}
	if got := selectionString(restoredBackendsEffective.Stages["code"].Effort); got != "high" {
		t.Fatalf("restored backend_kinds code effort = %q, want %q", got, "high")
	}

	// Enabled legacy org with cleared backend_kinds and custom normal level preserves inherited model/effort when project pins code backend.
	orgClearedCustomLevelRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","backend_kinds":[],"default_level":"normal","levels":{"normal":{"model":"gpt-6-astra","effort":"medium"}},"stages":{"code":{"issue_complexity":true},"plan":{"issue_complexity":false}}}`)
	orgClearedCustomLevel, err := UnmarshalStoredModelSelection(orgClearedCustomLevelRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(orgClearedCustomLevel) error = %v", err)
	}
	if orgClearedCustomLevel.Active() {
		t.Fatalf("org cleared custom level unexpectedly active: %+v", orgClearedCustomLevel)
	}
	projectPinnedCodeBackend, err := UnmarshalStoredModelSelectionWithBase([]byte(`{"stages":{"code":{"backend":"codex"}}}`), orgClearedCustomLevelRaw)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelectionWithBase(projectPinnedCodeBackend) error = %v", err)
	}
	pinnedCodeEffective := ResolveCloudModelSelection(orgClearedCustomLevel, projectPinnedCodeBackend)
	if problems := pinnedCodeEffective.Validate(); len(problems) > 0 {
		t.Fatalf("pinned code effective invalid: %v", problems)
	}
	if !pinnedCodeEffective.Active() {
		t.Fatalf("pinned code effective should be active: %+v", pinnedCodeEffective)
	}
	if got := selectionString(pinnedCodeEffective.Stages["code"].Backend); got != "codex" {
		t.Fatalf("pinned code backend = %q, want %q", got, "codex")
	}
	if got := selectionString(pinnedCodeEffective.Stages["code"].Model); got != "gpt-6-astra" {
		t.Fatalf("pinned code model = %q, want %q", got, "gpt-6-astra")
	}
	if got := selectionString(pinnedCodeEffective.Stages["code"].Effort); got != "medium" {
		t.Fatalf("pinned code effort = %q, want %q", got, "medium")
	}
	if got := selectionString(pinnedCodeEffective.Stages["plan"].Model); got != "" {
		t.Fatalf("unpinned plan model = %q, want empty", got)
	}
	if got := selectionString(pinnedCodeEffective.Stages["plan"].Effort); got != "" {
		t.Fatalf("unpinned plan effort = %q, want empty", got)
	}

	// Flat v2 project override pinning code backend over legacy cleared backend_kinds org preserves inherited level when enabled is omitted or true, and stays disabled when false.
	for _, tc := range []struct {
		name       string
		enabled    *bool
		wantActive bool
	}{
		{name: "enabled omitted", enabled: nil, wantActive: true},
		{name: "enabled true", enabled: new(true), wantActive: true},
		{name: "enabled false", enabled: new(false), wantActive: false},
	} {
		v2PinnedCodeRaw, err := MarshalStoredModelSelection(ModelSelection{
			Enabled: tc.enabled,
			Stages: map[string]ModelSelectionStage{
				"code": {Backend: new(AgentBackendCodex)},
			},
		})
		if err != nil {
			t.Fatalf("%s: MarshalStoredModelSelection(v2PinnedCode) error = %v", tc.name, err)
		}
		v2PinnedCode, err := UnmarshalStoredModelSelectionWithBase(v2PinnedCodeRaw, orgClearedCustomLevelRaw)
		if err != nil {
			t.Fatalf("%s: UnmarshalStoredModelSelectionWithBase(v2PinnedCode) error = %v", tc.name, err)
		}
		v2PinnedCodeEffective := ResolveCloudModelSelection(orgClearedCustomLevel, v2PinnedCode)
		if v2PinnedCodeEffective.Active() != tc.wantActive {
			t.Fatalf("%s: v2 pinned code effective active = %t, want %t (%+v)", tc.name, v2PinnedCodeEffective.Active(), tc.wantActive, v2PinnedCodeEffective)
		}
		if !tc.wantActive {
			continue
		}
		if got := selectionString(v2PinnedCodeEffective.Stages["code"].Backend); got != AgentBackendCodex {
			t.Fatalf("%s: v2 pinned code backend = %q, want %q", tc.name, got, AgentBackendCodex)
		}
		if got := selectionString(v2PinnedCodeEffective.Stages["code"].Model); got != "gpt-6-astra" {
			t.Fatalf("%s: v2 pinned code model = %q, want %q", tc.name, got, "gpt-6-astra")
		}
		if got := selectionString(v2PinnedCodeEffective.Stages["code"].Effort); got != "medium" {
			t.Fatalf("%s: v2 pinned code effort = %q, want %q", tc.name, got, "medium")
		}
		if got := selectionString(v2PinnedCodeEffective.Stages["plan"].Model); got != "" {
			t.Fatalf("%s: v2 unpinned plan model = %q, want empty", tc.name, got)
		}
	}

	// Flat v2 project override pinning code backend while also configuring Plan on Default backend preserves Plan's explicit model/effort without leaking org defaults onto omitted fields or unconfigured stages.
	for _, tc := range []struct {
		name           string
		enabled        *bool
		plan           ModelSelectionStage
		wantPlanModel  string
		wantPlanEffort string
	}{
		{
			name:           "explicit model and effort on default backend",
			plan:           ModelSelectionStage{Model: new("gpt-6.1-sol"), Effort: new("low")},
			wantPlanModel:  "gpt-6.1-sol",
			wantPlanEffort: "low",
		},
		{
			name:           "explicit empty backend with model and effort",
			enabled:        new(true),
			plan:           ModelSelectionStage{Backend: new(""), Model: new("gpt-6.1-sol"), Effort: new("low")},
			wantPlanModel:  "gpt-6.1-sol",
			wantPlanEffort: "low",
		},
		{
			name:           "model only on default backend clears effort",
			enabled:        new(true),
			plan:           ModelSelectionStage{Model: new("gpt-6.1-sol")},
			wantPlanModel:  "gpt-6.1-sol",
			wantPlanEffort: "",
		},
		{
			name:           "effort only on default backend clears model",
			enabled:        new(true),
			plan:           ModelSelectionStage{Effort: new("low")},
			wantPlanModel:  "",
			wantPlanEffort: "low",
		},
	} {
		v2MixedRaw, err := MarshalStoredModelSelection(ModelSelection{
			Enabled: tc.enabled,
			Stages: map[string]ModelSelectionStage{
				"code": {Backend: new(AgentBackendCodex)},
				"plan": tc.plan,
			},
		})
		if err != nil {
			t.Fatalf("%s: MarshalStoredModelSelection(v2Mixed) error = %v", tc.name, err)
		}
		v2Mixed, err := UnmarshalStoredModelSelectionWithBase(v2MixedRaw, orgClearedCustomLevelRaw)
		if err != nil {
			t.Fatalf("%s: UnmarshalStoredModelSelectionWithBase(v2Mixed) error = %v", tc.name, err)
		}
		v2MixedEffective := ResolveCloudModelSelection(orgClearedCustomLevel, v2Mixed)
		if !v2MixedEffective.Active() {
			t.Fatalf("%s: v2 mixed effective should be active: %+v", tc.name, v2MixedEffective)
		}
		if got := selectionString(v2MixedEffective.Stages["code"].Backend); got != AgentBackendCodex {
			t.Fatalf("%s: v2 mixed code backend = %q, want %q", tc.name, got, AgentBackendCodex)
		}
		if got := selectionString(v2MixedEffective.Stages["code"].Model); got != "gpt-6-astra" {
			t.Fatalf("%s: v2 mixed code model = %q, want %q", tc.name, got, "gpt-6-astra")
		}
		if got := selectionString(v2MixedEffective.Stages["plan"].Backend); got != "" {
			t.Fatalf("%s: v2 mixed plan backend = %q, want empty", tc.name, got)
		}
		if got := selectionString(v2MixedEffective.Stages["plan"].Model); got != tc.wantPlanModel {
			t.Fatalf("%s: v2 mixed plan model = %q, want %q", tc.name, got, tc.wantPlanModel)
		}
		if got := selectionString(v2MixedEffective.Stages["plan"].Effort); got != tc.wantPlanEffort {
			t.Fatalf("%s: v2 mixed plan effort = %q, want %q", tc.name, got, tc.wantPlanEffort)
		}
		if got := selectionString(v2MixedEffective.Stages["rework"].Model); got != "" {
			t.Fatalf("%s: v2 mixed unconfigured rework model = %q, want empty", tc.name, got)
		}
		if got := selectionString(v2MixedEffective.Stages["rework"].Effort); got != "" {
			t.Fatalf("%s: v2 mixed unconfigured rework effort = %q, want empty", tc.name, got)
		}
	}

	// Non-empty legacy backend_kinds membership is preserved on read and across v2 writes while provenance sources are stripped.
	if !orgNoStageBackends.AppliesToBackendKind(AgentBackendCodex) {
		t.Fatalf("codex-only legacy policy should apply to codex")
	}
	if orgNoStageBackends.AppliesToBackendKind(AgentBackendClaudeCode) {
		t.Fatalf("codex-only legacy policy must not apply to claude_code")
	}
	withProvenance := orgNoStageBackends
	withProvenance.Sources = map[string]string{
		"allowed_backends":                     "codex, claude_code, codex, invalid_backend",
		StageAllowedBackendsKey("rework"):      "codex, invalid_backend",
		StageAllowedBackendsKey("not_a_stage"): "codex",
		"authority":                            "cloud",
		"enabled":                              "organization",
	}
	marshaledV2, err := MarshalStoredModelSelection(withProvenance)
	if err != nil {
		t.Fatalf("MarshalStoredModelSelection() error = %v", err)
	}
	roundTrippedV2, err := UnmarshalStoredModelSelection(marshaledV2)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(roundTrippedV2) error = %v", err)
	}
	if !roundTrippedV2.AppliesToBackendKind(AgentBackendCodex) || !roundTrippedV2.AppliesToBackendKind(AgentBackendClaudeCode) {
		t.Fatalf("v2 stored policy must preserve normalized allowed_backends membership: %+v", roundTrippedV2.Sources)
	}
	if roundTrippedV2.AppliesToBackendKind(AgentBackendAntigravity) {
		t.Fatalf("v2 stored policy must exclude unlisted backend kind: %+v", roundTrippedV2.Sources)
	}
	if !roundTrippedV2.AppliesToStageBackendKind("rework", AgentBackendCodex) || roundTrippedV2.AppliesToStageBackendKind("rework", AgentBackendClaudeCode) {
		t.Fatalf("v2 stored policy must preserve per-stage allowed_backends: %+v", roundTrippedV2.Sources)
	}
	if _, hasInvalidStage := roundTrippedV2.Sources[StageAllowedBackendsKey("not_a_stage")]; hasInvalidStage {
		t.Fatalf("v2 stored policy must strip invalid stage allowed_backends: %+v", roundTrippedV2.Sources)
	}
	if _, hasAuthority := roundTrippedV2.Sources["authority"]; hasAuthority {
		t.Fatalf("v2 stored policy must strip provenance sources: %+v", roundTrippedV2.Sources)
	}

	// Recovering a legacy project override against a flat v2 org record carrying per-stage allowed_backends preserves the stage restriction across overlay.
	flatOrgWithStageRestriction := ModelSelection{
		Enabled: new(true),
		Stages: map[string]ModelSelectionStage{
			"code": {Model: new("gpt-6.1-sol"), Effort: new("high")},
			"plan": {Model: new("gpt-6.2-astra"), Effort: new("medium")},
		},
		Sources: map[string]string{
			StageAllowedBackendsKey("code"): AgentBackendCodex,
		},
	}
	flatOrgWithStageRestrictionRaw, err := MarshalStoredModelSelection(flatOrgWithStageRestriction)
	if err != nil {
		t.Fatalf("MarshalStoredModelSelection(flatOrgWithStageRestriction) error = %v", err)
	}
	legacyDefaultsRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","backend_kinds":["codex"],"default_level":"normal"}`)
	legacyProjectEffortOnlyRaw := []byte(`{"stages":{"code":{"effort":"low"}}}`)
	for _, tc := range []struct {
		name  string
		bases [][]byte
	}{
		{name: "with legacy defaults and flat v2 org base", bases: [][]byte{legacyDefaultsRaw, flatOrgWithStageRestrictionRaw}},
		{name: "with flat v2 org base only", bases: [][]byte{flatOrgWithStageRestrictionRaw}},
	} {
		decodedProject, err := UnmarshalStoredModelSelectionWithBases(legacyProjectEffortOnlyRaw, tc.bases...)
		if err != nil {
			t.Fatalf("%s: UnmarshalStoredModelSelectionWithBases() error = %v", tc.name, err)
		}
		effective := ResolveCloudModelSelection(flatOrgWithStageRestriction, decodedProject)
		if got := selectionString(effective.Stages["code"].Model); got != "gpt-6.1-sol" {
			t.Fatalf("%s: effective code model = %q, want gpt-6.1-sol", tc.name, got)
		}
		if got := selectionString(effective.Stages["code"].Effort); got != "low" {
			t.Fatalf("%s: effective code effort = %q, want low", tc.name, got)
		}
		if !effective.AppliesToStageBackendKind("code", AgentBackendCodex) {
			t.Fatalf("%s: effective code should apply to codex: %+v", tc.name, effective.Sources)
		}
		if effective.AppliesToStageBackendKind("code", AgentBackendClaudeCode) {
			t.Fatalf("%s: effective code must not apply to claude_code: %+v", tc.name, effective.Sources)
		}
		if !effective.AppliesToStageBackendKind("plan", AgentBackendClaudeCode) {
			t.Fatalf("%s: effective plan should remain unrestricted for claude_code: %+v", tc.name, effective.Sources)
		}
	}

	// Preserving legacy level definitions across a flat org save keeps legacy project level references stable,
	// including levels whose model is a legacy alias resolved against a project's normal_model/complex_model override.
	seededLegacyDefaultsRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"complex":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low","issue_complexity":false},"code":{"issue_complexity":true},"rework":{"issue_complexity":true},"merge":{"issue_complexity":false},"review":{"issue_complexity":false},"validator":{"model":"complex","effort":"medium","issue_complexity":false},"routine":{"issue_complexity":false},"security_audit":{"issue_complexity":false}}}`)
	for _, levelTC := range []struct {
		name             string
		orgLegacyRaw     []byte
		projectLegacyRaw []byte
		orgCodeModel     string
		orgCodeEffort    string
		wantModel        string
		wantEffort       string
		wantPlanAfter    string
	}{
		{
			name:             "literal custom level",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","levels":{"build":{"model":"gpt-6.2-sol","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":true}}}`),
			projectLegacyRaw: []byte(`{"stages":{"code":{"level":"build"}}}`),
			wantModel:        "gpt-6.2-sol",
			wantEffort:       "medium",
		},
		{
			name:             "alias custom level with project normal_model override",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","levels":{"build":{"model":"normal","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":true}}}`),
			projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol","stages":{"code":{"level":"build"}}}`),
			wantModel:        "gpt-6.2-sol",
			wantEffort:       "medium",
		},
		{
			name:             "alias custom level without project override keeps org normal_model",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","levels":{"build":{"model":"normal","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":true}}}`),
			projectLegacyRaw: []byte(`{"stages":{"code":{"level":"build"}}}`),
			wantModel:        "gpt-6.1-sol",
			wantEffort:       "medium",
		},
		{
			name:             "direct normal alias on org code stage with project normal_model override",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","stages":{"plan":{"model":"complex","effort":"low"},"code":{"model":"normal","effort":"high"}}}`),
			projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol","complex_model":"gpt-6.2-astra"}`),
			wantModel:        "gpt-6.2-sol",
			wantEffort:       "high",
			wantPlanAfter:    "claude-sonnet-4-6",
		},
		{
			name:             "org stage level very_complex inherited by project with normal_model override",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"level":"very_complex"}}}`),
			projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
			orgCodeModel:     "gpt-6-astra",
			orgCodeEffort:    "medium",
			wantModel:        "gpt-6-astra",
			wantEffort:       "medium",
			wantPlanAfter:    "claude-sonnet-4-6",
		},
		{
			name:             "org stage level very_complex with explicit model and effort preserved for project clearing code fields",
			orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"level":"very_complex","model":"gpt-6.2-sol","effort":"high"}}}`),
			projectLegacyRaw: []byte(`{"stages":{"code":{"model":"","effort":""}}}`),
			orgCodeModel:     "gpt-6.2-sol",
			orgCodeEffort:    "high",
			wantModel:        "gpt-6-astra",
			wantEffort:       "medium",
		},
		{
			name:             "saved org with only backend_kinds preserves project normal_model override",
			orgLegacyRaw:     []byte(`{"backend_kinds":["codex"]}`),
			projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
			wantModel:        "gpt-6.2-sol",
			wantEffort:       "high",
			wantPlanAfter:    "claude-sonnet-4-6",
		},
	} {
		orgCodeModel := levelTC.orgCodeModel
		if orgCodeModel == "" {
			orgCodeModel = "gpt-6.1-sol"
		}
		orgCodeEffort := levelTC.orgCodeEffort
		if orgCodeEffort == "" {
			orgCodeEffort = "high"
		}
		flatOrgEditPlan := ModelSelection{
			Enabled: new(true),
			Stages: map[string]ModelSelectionStage{
				"plan": {Model: new("claude-sonnet-4-6"), Effort: new("low")},
				"code": {Model: new(orgCodeModel), Effort: new(orgCodeEffort)},
			},
		}
		previous, err := UnmarshalStoredModelSelectionWithBase(levelTC.orgLegacyRaw, seededLegacyDefaultsRaw)
		if err != nil {
			t.Fatalf("%s: decode previous organization selection: %v", levelTC.name, err)
		}
		if err := PreserveLegacyModelSelectionSources(&flatOrgEditPlan, previous, levelTC.orgLegacyRaw, seededLegacyDefaultsRaw); err != nil {
			t.Fatalf("%s: PreserveLegacyModelSelectionSources(first flat save) error = %v", levelTC.name, err)
		}
		if got := PublicModelSelectionSources(flatOrgEditPlan.Sources); len(got) != 0 {
			t.Fatalf("%s: PublicModelSelectionSources() leaked internal recovery keys: %+v", levelTC.name, got)
		}
		flatOrgEditPlanRaw, err := MarshalStoredModelSelection(flatOrgEditPlan)
		if err != nil {
			t.Fatalf("%s: MarshalStoredModelSelection(flatOrgEditPlan) error = %v", levelTC.name, err)
		}
		flatOrgSecondEdit := ModelSelection{
			Enabled: new(true),
			Stages: map[string]ModelSelectionStage{
				"plan":   {Model: new("claude-sonnet-4-6"), Effort: new("low")},
				"code":   {Model: new(orgCodeModel), Effort: new(orgCodeEffort)},
				"review": {Effort: new("medium")},
			},
		}
		if err := PreserveLegacyModelSelectionSources(&flatOrgSecondEdit, flatOrgEditPlan, flatOrgEditPlanRaw, seededLegacyDefaultsRaw); err != nil {
			t.Fatalf("%s: PreserveLegacyModelSelectionSources(second flat save) error = %v", levelTC.name, err)
		}
		flatOrgSecondEditRaw, err := MarshalStoredModelSelection(flatOrgSecondEdit)
		if err != nil {
			t.Fatalf("%s: MarshalStoredModelSelection(flatOrgSecondEdit) error = %v", levelTC.name, err)
		}
		for _, tc := range []struct {
			name   string
			orgRaw []byte
		}{
			{name: "before flat org save", orgRaw: levelTC.orgLegacyRaw},
			{name: "after first flat org save", orgRaw: flatOrgEditPlanRaw},
			{name: "after second flat org save", orgRaw: flatOrgSecondEditRaw},
		} {
			decodedProj, err := UnmarshalStoredModelSelectionWithBases(levelTC.projectLegacyRaw, seededLegacyDefaultsRaw, tc.orgRaw)
			if err != nil {
				t.Fatalf("%s (%s): UnmarshalStoredModelSelectionWithBases() error = %v", levelTC.name, tc.name, err)
			}
			if got := selectionString(decodedProj.Stages["code"].Model); got != levelTC.wantModel {
				t.Fatalf("%s (%s): code model = %q, want %s", levelTC.name, tc.name, got, levelTC.wantModel)
			}
			if got := selectionString(decodedProj.Stages["code"].Effort); got != levelTC.wantEffort {
				t.Fatalf("%s (%s): code effort = %q, want %s", levelTC.name, tc.name, got, levelTC.wantEffort)
			}
			if tc.name != "before flat org save" && levelTC.wantPlanAfter != "" {
				if got := selectionString(decodedProj.Stages["plan"].Model); got != levelTC.wantPlanAfter {
					t.Fatalf("%s (%s): plan model = %q, want %s", levelTC.name, tc.name, got, levelTC.wantPlanAfter)
				}
			}
		}
	}

	plainV2, err := MarshalStoredModelSelection(ModelSelection{
		Enabled: new(true),
		Stages:  map[string]ModelSelectionStage{"code": {Model: new("gpt-6.1-sol")}},
		Sources: map[string]string{"authority": "cloud"},
	})
	if err != nil {
		t.Fatalf("MarshalStoredModelSelection(plainV2) error = %v", err)
	}
	decodedPlainV2, err := UnmarshalStoredModelSelection(plainV2)
	if err != nil {
		t.Fatalf("UnmarshalStoredModelSelection(plainV2) error = %v", err)
	}
	if !decodedPlainV2.AppliesToBackendKind(AgentBackendAntigravity) || len(decodedPlainV2.Sources) != 0 {
		t.Fatalf("plain v2 stored policy should have no restriction or sources: %+v", decodedPlainV2.Sources)
	}

	// Current format_version rejects unknown versions, legacy fields, and trailing JSON data.
	for _, bad := range []string{
		`{"format_version":99,"enabled":true}`,
		`{"format_version":2,"enabled":true,"preset":"sol_first"}`,
		`{"format_version":2,"stages":{"plan":{"model":"gpt-6-astra","issue_complexity":false}}}`,
		`{} {}`,
		`{"enabled":true} {"enabled":false}`,
		`{} trailing`,
	} {
		if _, err := UnmarshalStoredModelSelection([]byte(bad)); err == nil {
			t.Fatalf("UnmarshalStoredModelSelection(%s) succeeded, want error", bad)
		}
	}

	// Strict decoding for current writes rejects legacy ladder fields.
	var strict ModelSelection
	dec := json.NewDecoder(bytes.NewReader([]byte(`{"enabled":true,"preset":"sol_first"}`)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err == nil {
		t.Fatalf("strict decode unexpectedly accepted legacy preset payload: %+v", strict)
	}
}
