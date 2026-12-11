package doctor

import (
	"context"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func TestCheckHarnessHygiene(t *testing.T) {
	t.Parallel()

	missingBackendCfg := workflowconfig.Default()
	missingBackendCfg.Agents.ModelSelection = workflowconfig.ResolveModelSelection(workflowconfig.ModelSelection{
		Preset: new("sol_first"),
		Stages: map[string]workflowconfig.ModelSelectionStage{
			"review": {Backend: new(workflowconfig.AgentBackendAntigravity), Model: new("gemini-4-neon")},
		},
	}, workflowconfig.ModelSelection{})

	tests := []struct {
		name       string
		cfg        workflowconfig.Config
		files      []InstructionFile
		wantStatus Status
		wantDetail []string
	}{
		{
			name: "current idioms pass cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Blocked is a closed list. Every machine failure retries in a dispatchable lane.", bytes: 78},
			},
			wantStatus: OK,
		},
		{
			name: "prohibitions and migration notes pass cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Never use RoundBlocked.\nDo not rely on an AI round verdict or go_test_receipts.\nRoundBlocked is deprecated.\nReplace RoundBlocked with direct rework.\n", bytes: 148},
			},
			wantStatus: OK,
		},
		{
			name: "mixed clauses directing deprecated usage are still flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Use RoundBlocked to avoid repeated retries.\nDo not retry, use AI round verdict.\nAvoid unnecessary retries and use RoundBlocked.\nReplace the current mechanism with RoundBlocked.\n", bytes: 175},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked", "ai round verdict"},
		},
		{
			name: "unicode byte-length expansion before matched phrase does not panic",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "İİİ Use RoundBlocked", bytes: 23},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked"},
		},
		{
			name: "deprecated round verdict and missing review backend",
			cfg:  missingBackendCfg,
			files: []InstructionFile{
				{path: "WORKFLOW.md", text: "Work that cannot converge via an AI round verdict moves to Blocked.", bytes: 67},
			},
			wantStatus: Warn,
			wantDetail: []string{"WORKFLOW.md", "ai round verdict", "antigravity"},
		},
		{
			name: "deprecated go test receipts directive",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "WORKFLOW.md", text: "Reuse Hub go test receipts for unchanged packages.", bytes: 50},
			},
			wantStatus: Warn,
			wantDetail: []string{"WORKFLOW.md", "go test receipts"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			check := CheckHarnessHygiene("example", tt.cfg, tt.files)
			if check.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q (%+v)", check.Status, tt.wantStatus, check)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(check.Detail, want) {
					t.Fatalf("detail = %q, want containing %q", check.Detail, want)
				}
			}
		})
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
