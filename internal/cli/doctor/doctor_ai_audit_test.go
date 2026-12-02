package doctor

import (
	"context"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func TestCheckHarnessHygieneDetectsLoopDirectivesAndMissingBackend(t *testing.T) {
	t.Parallel()
	cfg := workflowconfig.Default()
	cfg.Agents.ModelSelection = workflowconfig.ResolveModelSelection(workflowconfig.ModelSelection{
		Preset: new("sol_first"),
		Stages: map[string]workflowconfig.ModelSelectionStage{
			"review": {Backend: new(workflowconfig.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}, workflowconfig.ModelSelection{})

	check := CheckHarnessHygiene("example", cfg, []InstructionFile{
		{path: "AGENTS.md", text: "Every machine failure retries in a dispatchable lane.", bytes: 52},
	})
	if check.Status != Warn {
		t.Fatalf("status = %q, want %q (%+v)", check.Status, Warn, check)
	}
	if !strings.Contains(check.Detail, "AGENTS.md") || !strings.Contains(check.Detail, "antigravity") {
		t.Fatalf("unexpected detail: %s", check.Detail)
	}
}

func TestCheckAIHarnessAuditParsesRecommendations(t *testing.T) {
	t.Parallel()
	cfg := workflowconfig.Default()
	var gotPrompt string
	check := CheckAIHarnessAudit(t.Context(), "example", cfg, []InstructionFile{
		{path: "WORKFLOW.md", text: "Run make check-landing and never stop.", bytes: 38},
	}, func(_ context.Context, prompt string) (string, error) {
		gotPrompt = prompt
		return "```json\n{\"status\":\"warn\",\"findings\":[{\"severity\":\"p1\",\"file\":\"WORKFLOW.md\",\"issue\":\"Forces endless retries\",\"recommendation\":\"Allow blocked verdicts on repeated failures.\"}]}\n```", nil
	})
	if !strings.Contains(gotPrompt, "WORKFLOW.md") {
		t.Fatalf("prompt missing WORKFLOW.md:\n%s", gotPrompt)
	}
	if check.Status != Warn || !strings.Contains(check.Detail, "[P1] WORKFLOW.md: Forces endless retries") {
		t.Fatalf("unexpected check: %+v", check)
	}
}
