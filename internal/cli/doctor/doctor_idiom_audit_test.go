package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/gate"
)

func TestCheckProjectIdiomAlignment(t *testing.T) {
	t.Parallel()

	newAlignedRepo := func(t *testing.T) (string, globalconfig.Project, workflowconfig.Workflow, []InstructionFile) {
		t.Helper()
		root := t.TempDir()
		writeRepoFile(t, root, "detent.yaml", "schema: 1\ntracker:\n  kind: hub_native\ngate:\n  kind: command\n  run: make check-landing\n  validator:\n    enabled: true\nhooks:\n  runner_setup: scripts/runner-setup.sh\n")
		writeRepoFile(t, root, "WORKFLOW.md", "Run `make check-landing` via finalization. Setup uses `scripts/runner-setup.sh`. Ignore `tests/visual/<journey>.spec.js` and `docs/config.md`.\n")
		writeRepoFile(t, root, "AGENTS.md", "Blocked is a closed list. Every machine failure retries in a dispatchable lane. See `docs/guide.md` and `example-org/example-project/foo.go`.\n")
		writeRepoFile(t, root, "docs/guide.md", "# Guide\n")
		writeRepoFile(t, root, "scripts/runner-setup.sh", "#!/usr/bin/env bash\nexit 0\n")
		writeRepoFile(t, root, "Makefile", ".PHONY: check-landing\ncheck-landing:\n\t@true\n")

		cfg := workflowconfig.Default()
		cfg.Tracker.Kind = workflowconfig.TrackerHubNative
		cfg.Workspace.SourceRoot = root
		cfg.Gate.Kind = gate.KindCommand
		cfg.Gate.Run = "make check-landing"
		cfg.Gate.Validator.Enabled = true
		cfg.Hooks.RunnerSetup = "scripts/runner-setup.sh"

		wf := workflowconfig.Workflow{
			Config: cfg,
			Prompt: "Run `make check-landing` via finalization. Setup uses `scripts/runner-setup.sh`. Ignore `tests/visual/<journey>.spec.js` and `docs/config.md`.",
			Definition: workflowconfig.ProjectDefinition{
				Layout:       workflowconfig.ProjectDefinitionSplit,
				ConfigPath:   filepath.Join(root, "detent.yaml"),
				WorkflowPath: filepath.Join(root, "WORKFLOW.md"),
			},
		}
		project := globalconfig.Project{
			ID:       "example",
			Workdir:  root,
			Workflow: filepath.Join(root, "WORKFLOW.md"),
		}
		files := []InstructionFile{
			{path: filepath.Join(root, "AGENTS.md"), text: "Blocked is a closed list. Every machine failure retries in a dispatchable lane. See `docs/guide.md` and `example-org/example-project/foo.go`."},
			{path: "WORKFLOW.md (effective prompt)", text: wf.Prompt},
		}
		return root, project, wf, files
	}

	tests := []struct {
		name           string
		mutate         func(t *testing.T, root string, project *globalconfig.Project, wf *workflowconfig.Workflow, files *[]InstructionFile)
		wantStatus     Status
		wantCategories []string
		wantSubstrings []string
	}{
		{
			name:       "aligned thin-harness native project passes",
			wantStatus: OK,
		},
		{
			name: "deprecated raw yaml knobs flagged",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\nplanphase:\n  enabled: true\ngo_test_receipts: true\nround_blocked: true\n")
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"planphase", "go_test_receipts", "round_blocked"},
		},
		{
			name: "legacy plan gate and local orchestrator loops flagged",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Plan.Enabled = true
				wf.Config.Tracker.BlockedRecovery.Enabled = true
				wf.Config.Agent.AutoPromote.Enabled = true
				wf.Config.Hooks.AfterCreate = "scripts/runner-setup.sh"
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"plan.enabled=true", "tracker.blocked_recovery", "agent.auto_promote", "hooks.after_create"},
		},
		{
			name: "github working-state polling flagged",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Tracker.Kind = workflowconfig.TrackerGitHub
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"legacy GitHub working-state polling"},
		},
		{
			name: "native github pull request ci polling flagged",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Deliverable.GitHubPullRequest = true
				wf.Config.Gate.RequiredStatusChecks = []string{"ci/test"}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"GitHub PR CI polling"},
		},
		{
			name: "gate alignment and missing scripts and make targets flagged",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Validator.Enabled = false
				wf.Config.Gate.AutomatedReview = gate.AutomatedReviewRequired
				wf.Config.Gate.Run = "make nonexistent-target"
				wf.Config.Hooks.RunnerSetup = "scripts/missing-setup.sh"
				wf.Prompt = "Run `make missing-prompt-target` and `scripts/missing-script.sh`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{
				"gate.validator.enabled=false",
				"gate.automated_review=required",
				"nonexistent-target",
				"scripts/missing-setup.sh",
				"missing-prompt-target",
				"scripts/missing-script.sh",
			},
		},
		{
			name: "instruction contradictions and stale paths flagged",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{
					{
						path: filepath.Join(root, "AGENTS.md"),
						text: "Work parks on RoundBlocked via AI round verdict. See `internal/legacy/deleted.go` and `docs/guide.md`. Uses local orchestrator and go test receipts.",
					},
				}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{
				"ai round verdict",
				"roundblocked",
				"go test receipts",
				"local orchestrator",
				"internal/legacy/deleted.go",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, project, wf, files := newAlignedRepo(t)
			if tt.mutate != nil {
				tt.mutate(t, root, &project, &wf, &files)
			}

			check := CheckProjectIdiomAlignment("example", project, wf, files)
			if check.Name != "Project example idiom_alignment" {
				t.Fatalf("Name = %q, want %q", check.Name, "Project example idiom_alignment")
			}
			if check.Status != tt.wantStatus {
				t.Fatalf("Status = %q, want %q (detail=%q)", check.Status, tt.wantStatus, check.Detail)
			}
			if tt.wantStatus == OK {
				if len(check.IdiomFindings) != 0 {
					t.Fatalf("expected 0 findings for OK, got %+v", check.IdiomFindings)
				}
				return
			}
			if len(check.IdiomFindings) == 0 {
				t.Fatalf("expected structured IdiomFindings for WARN check")
			}
			if strings.TrimSpace(check.Hint) == "" {
				t.Fatalf("expected non-empty Hint for WARN check")
			}
			for _, finding := range check.IdiomFindings {
				if finding.Category == "" || finding.Source == "" || finding.Issue == "" || finding.Hint == "" {
					t.Fatalf("incomplete finding: %+v", finding)
				}
			}
			for _, wantCat := range tt.wantCategories {
				found := false
				for _, finding := range check.IdiomFindings {
					if finding.Category == wantCat {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("missing category %q in findings %+v", wantCat, check.IdiomFindings)
				}
			}
			for _, want := range tt.wantSubstrings {
				if !strings.Contains(check.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", check.Detail, want)
				}
			}
		})
	}
}

func TestCheckProjectIdiomAlignmentOnCurrentWorktree(t *testing.T) {
	t.Parallel()

	repoRoot := findRepoRoot(t)
	wf, err := workflowconfig.LoadWorkflow(filepath.Join(repoRoot, "WORKFLOW.md"))
	if err != nil {
		t.Fatalf("LoadWorkflow(%s): %v", repoRoot, err)
	}
	project := globalconfig.Project{
		ID:       "detent",
		Workdir:  repoRoot,
		Workflow: filepath.Join(repoRoot, "WORKFLOW.md"),
	}
	files, _ := InstructionFiles(t.Context(), repoRoot, wf.Prompt, project.Workflow)
	check := CheckProjectIdiomAlignment("detent", project, wf, files)
	if check.Status == Fail {
		t.Fatalf("idiom alignment check must be non-blocking, got FAIL: %+v", check)
	}
	for _, finding := range check.IdiomFindings {
		if finding.Category == "" || finding.Source == "" || finding.Issue == "" || finding.Hint == "" {
			t.Fatalf("incomplete finding on worktree: %+v", finding)
		}
		t.Logf("worktree finding: [%s] %s: %s (hint: %s)", finding.Category, finding.Source, finding.Issue, finding.Hint)
	}
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}
