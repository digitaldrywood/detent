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
			name: "never prohibition passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Never use RoundBlocked.", bytes: 23},
			},
			wantStatus: OK,
		},
		{
			name: "do not rely prohibition passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Do not rely on an AI round verdict or go_test_receipts.", bytes: 55},
			},
			wantStatus: OK,
		},
		{
			name: "passive deprecation note passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "RoundBlocked is deprecated.", bytes: 27},
			},
			wantStatus: OK,
		},
		{
			name: "replace deprecated with rework passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Replace RoundBlocked with direct rework.", bytes: 40},
			},
			wantStatus: OK,
		},
		{
			name: "do not replace rework with deprecated passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Do not replace direct rework with RoundBlocked.", bytes: 47},
			},
			wantStatus: OK,
		},
		{
			name: "forbids replacing rework with deprecated passes cleanly",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Policy forbids replacing direct rework with RoundBlocked.", bytes: 57},
			},
			wantStatus: OK,
		},
		{
			name: "use deprecated to avoid retries is flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Use RoundBlocked to avoid repeated retries.", bytes: 43},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked"},
		},
		{
			name: "comma-separated directive after prohibition is flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Do not retry, use AI round verdict.", bytes: 35},
			},
			wantStatus: Warn,
			wantDetail: []string{"ai round verdict"},
		},
		{
			name: "avoid X and use deprecated is flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Avoid unnecessary retries and use RoundBlocked.", bytes: 47},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked"},
		},
		{
			name: "replace current mechanism with deprecated is flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Replace the current mechanism with RoundBlocked.", bytes: 48},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked"},
		},
		{
			name: "avoid X and replace rework with deprecated is flagged",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "Avoid retries and replace direct rework with RoundBlocked.", bytes: 58},
			},
			wantStatus: Warn,
			wantDetail: []string{"roundblocked"},
		},
		{
			name: "growing unicode lowercase mapping before clause-ending phrase does not panic",
			cfg:  workflowconfig.Default(),
			files: []InstructionFile{
				{path: "AGENTS.md", text: "ȺȺȺ Use RoundBlocked", bytes: 23},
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
