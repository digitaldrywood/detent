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

	// Legacy parts with level/rule/selector rows still decode cleanly.
	legacyParts := []ModelPart{
		{Kind: "model", Enabled: new(true), NormalModel: new("gpt-6.1-sol"), ComplexModel: new("gpt-6-astra"), StagesPresent: true, LevelsPresent: true, RulesPresent: true},
		{Kind: "level", Name: "normal", Model: new("normal"), Effort: new("high")},
		{Kind: "stage", Name: "plan", Model: new("complex"), Effort: new("low")},
		{Kind: "rule", Name: "complex", Level: new("complex")},
		{Kind: "selector", Parent: 3, Edge: "root"},
	}
	legacyOut, err := ModelFromParts(legacyParts)
	if err != nil {
		t.Fatalf("ModelFromParts(legacy) error = %v", err)
	}
	if legacyOut.Stages["plan"].Model == nil || *legacyOut.Stages["plan"].Model != "gpt-6-astra" {
		t.Fatalf("legacy stage model = %+v, want gpt-6-astra", legacyOut.Stages["plan"])
	}
}
