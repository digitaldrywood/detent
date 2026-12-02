package projectstore

import (
	"fmt"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/selector"
)

func TestModelPartsRejectOversizedPage(t *testing.T) {
	for _, kind := range []string{"levels", "selector tree"} {
		t.Run(kind, func(t *testing.T) {
			m := config.ModelSelection{}
			if kind == "levels" {
				m.Levels = map[string]config.ModelSelectionDefaults{}
				for i := 0; i < PagePartLimit; i++ {
					m.Levels[fmt.Sprint(i)] = config.ModelSelectionDefaults{}
				}
			} else {
				children := make([]selector.Selector, PagePartLimit)
				m.Rules = &[]config.ModelSelectionRule{{Selector: selector.Selector{Or: children}}}
			}
			if _, err := ModelParts(m); err == nil {
				t.Fatal("unbounded model page accepted")
			}
		})
	}
}

func TestModelPartsRoundTripStageBackend(t *testing.T) {
	t.Parallel()
	in := config.ResolveModelSelection(config.ModelSelection{
		Preset: new("sol_first"),
		Stages: map[string]config.ModelSelectionStage{
			"review": {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon")},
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
}
