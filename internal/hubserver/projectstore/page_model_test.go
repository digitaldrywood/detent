package projectstore

import (
	"fmt"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
)

func TestModelPartsRejectOversizedPage(t *testing.T) {
	m := config.ModelSelection{Stages: map[string]config.ModelSelectionStage{}}
	for i := 0; i < PagePartLimit; i++ {
		m.Stages[fmt.Sprint(i)] = config.ModelSelectionStage{}
	}
	if _, err := ModelParts(m); err == nil {
		t.Fatal("unbounded model page accepted")
	}
}

func TestModelPartsRoundTripStageBackend(t *testing.T) {
	t.Parallel()
	in := config.ResolveModelSelection(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			"review": {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon"), Effort: new("high")},
		},
	}, config.ModelSelection{})
	parts, err := ModelParts(in)
	if err != nil {
		t.Fatalf("ModelParts() error = %v", err)
	}
	out, err := ModelFromParts(parts)
	if err != nil {
		t.Fatalf("ModelFromParts() error = %v", err)
	}
	stage := out.Stages["review"]
	if stage.Backend == nil || *stage.Backend != config.AgentBackendAntigravity {
		t.Fatalf("round-tripped review backend = %v, want %q", stage.Backend, config.AgentBackendAntigravity)
	}
	if stage.Model == nil || *stage.Model != "gemini-4-neon" {
		t.Fatalf("round-tripped review model = %v, want %q", stage.Model, "gemini-4-neon")
	}
	if stage.Effort == nil || *stage.Effort != "high" {
		t.Fatalf("round-tripped review effort = %v, want %q", stage.Effort, "high")
	}

	// Legacy parts with level/rule/selector rows still decode cleanly and recover level-inherited stage defaults.
	legacyParts := []ModelPart{
		{Kind: "model", Enabled: new(true), NormalModel: new("gpt-6.1-sol"), ComplexModel: new("gpt-6-astra"), DefaultLevel: new("normal"), StagesPresent: true, LevelsPresent: true, RulesPresent: true},
		{Kind: "level", Name: "normal", Model: new("normal"), Effort: new("high")},
		{Kind: "stage", Name: "code", IssueComplexity: new(true)},
		{Kind: "stage", Name: "plan", Model: new("complex"), Effort: new("low")},
		{Kind: "stage", Name: "review", IssueComplexity: new(false)},
		{Kind: "rule", Name: "complex", Level: new("complex")},
		{Kind: "selector", Parent: 3, Edge: "root"},
	}
	legacyOut, err := ModelFromParts(legacyParts)
	if err != nil {
		t.Fatalf("ModelFromParts(legacy) error = %v", err)
	}
	if legacyOut.Stages["plan"].Model == nil || *legacyOut.Stages["plan"].Model != "gpt-6-astra" {
		t.Fatalf("legacy plan stage = %+v, want gpt-6-astra", legacyOut.Stages["plan"])
	}
	if legacyOut.Stages["code"].Model == nil || *legacyOut.Stages["code"].Model != "gpt-6.1-sol" || legacyOut.Stages["code"].Effort == nil || *legacyOut.Stages["code"].Effort != "high" {
		t.Fatalf("legacy code stage = %+v, want inherited gpt-6.1-sol/high", legacyOut.Stages["code"])
	}
	if legacyOut.Stages["review"].Model != nil || legacyOut.Stages["review"].Effort == nil || *legacyOut.Stages["review"].Effort != "high" {
		t.Fatalf("legacy review stage = %+v, want nil model and inherited high effort", legacyOut.Stages["review"])
	}

	for _, tc := range []struct {
		name          string
		stagesPresent bool
		extraParts    []ModelPart
		wantPlanModel string
		wantPlanEff   string
	}{
		{
			name:          "empty stages map",
			stagesPresent: true,
			wantPlanModel: "gpt-6.1-sol",
			wantPlanEff:   "high",
		},
		{
			name:          "omitted stages map",
			stagesPresent: false,
			wantPlanModel: "gpt-6.1-sol",
			wantPlanEff:   "high",
		},
		{
			name:          "single code stage row",
			stagesPresent: true,
			extraParts:    []ModelPart{{Kind: "stage", Name: "code", IssueComplexity: new(true)}},
			wantPlanModel: "gpt-6.1-sol",
			wantPlanEff:   "high",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zeroStageParts := []ModelPart{
				{Kind: "model", Enabled: new(true), NormalModel: new("gpt-6.1-sol"), ComplexModel: new("gpt-6-astra"), DefaultLevel: new("normal"), LevelsPresent: true, StagesPresent: tc.stagesPresent},
				{Kind: "level", Name: "normal", Model: new("normal"), Effort: new("high")},
			}
			zeroStageParts = append(zeroStageParts, tc.extraParts...)
			got, err := ModelFromParts(zeroStageParts)
			if err != nil {
				t.Fatalf("ModelFromParts(zero-stage legacy) error = %v", err)
			}
			if problems := got.Validate(); len(problems) > 0 {
				t.Fatalf("ModelFromParts(zero-stage legacy) invalid: %v", problems)
			}
			for _, stageName := range []string{"code", "plan", "validator"} {
				if got.Stages[stageName].Model == nil || *got.Stages[stageName].Model != tc.wantPlanModel {
					t.Fatalf("legacy %s = %+v, want model %q", stageName, got.Stages[stageName], tc.wantPlanModel)
				}
				if got.Stages[stageName].Effort == nil || *got.Stages[stageName].Effort != tc.wantPlanEff {
					t.Fatalf("legacy %s effort = %+v, want %q", stageName, got.Stages[stageName].Effort, tc.wantPlanEff)
				}
			}
		})
	}

	flatParts, err := ModelParts(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			"code": {Model: new("normal"), Effort: new("medium")},
		},
	})
	if err != nil {
		t.Fatalf("ModelParts(flat literal normal) error = %v", err)
	}
	flatOut, err := ModelFromParts(flatParts)
	if err != nil {
		t.Fatalf("ModelFromParts(flat literal normal) error = %v", err)
	}
	if flatOut.Stages["code"].Model == nil || *flatOut.Stages["code"].Model != "normal" {
		t.Fatalf("flat literal model = %+v, want literal normal", flatOut.Stages["code"])
	}

	clearedBackendKindsOut, err := ModelFromParts([]ModelPart{
		{Kind: "model", Enabled: new(true), BackendKinds: []string{}, StagesPresent: true},
		{Kind: "stage", Name: "code", Model: new("gpt-6.1-sol"), Effort: new("high")},
	})
	if err != nil {
		t.Fatalf("ModelFromParts(cleared backend_kinds) error = %v", err)
	}
	if clearedBackendKindsOut.Active() {
		t.Fatalf("cleared backend_kinds page unexpectedly active: %+v", clearedBackendKindsOut)
	}
	if problems := clearedBackendKindsOut.Validate(); len(problems) > 0 {
		t.Fatalf("cleared backend_kinds page invalid: %v", problems)
	}
}
