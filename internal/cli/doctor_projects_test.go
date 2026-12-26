package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	ghconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestCheckDoctorProjects(t *testing.T) {
	t.Parallel()

	sourceRoot := t.TempDir()
	parsedDisabledBudget, err := workflowconfig.ParseWorkflow([]byte("---\nbudget:\n  per_day_max_usd: 50\n  per_issue_max_usd: 5\n---\n"))
	if err != nil {
		t.Fatalf("ParseWorkflow() error = %v", err)
	}
	disabledBudgetWorkflow := validDoctorWorkflow(sourceRoot)
	disabledBudgetWorkflow.Budget = parsedDisabledBudget.Config.Budget
	disabledProgressWorkflow := validDoctorWorkflow(sourceRoot)
	disabledProgressWorkflow.Budget.BillingMode = workflowconfig.BillingModeSubscription

	tests := []struct {
		name       string
		projects   []globalconfig.Project
		workflow   workflowconfig.Workflow
		loadErr    error
		gitErr     error
		wantStatus []doctorStatus
		wantDetail []string
	}{
		{
			name:       "no projects configured",
			wantStatus: []doctorStatus{doctorWarn},
			wantDetail: []string{"no projects configured"},
		},
		{
			name: "workflow cannot load",
			projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			},
			loadErr:    errors.New("missing workflow"),
			wantStatus: []doctorStatus{doctorFail, doctorWarn, doctorOK, doctorOK},
			wantDetail: []string{"missing workflow", "skipped", "skipped because WORKFLOW.md could not be loaded", "skipped because WORKFLOW.md could not be loaded"},
		},
		{
			name: "workflow invalid",
			projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			},
			workflow:   workflowconfig.Workflow{Config: workflowconfig.Config{}},
			wantStatus: []doctorStatus{doctorFail, doctorWarn, doctorOK, doctorOK},
			wantDetail: []string{"tracker.kind", "skipped", "skipped because WORKFLOW.md is invalid", "skipped because WORKFLOW.md is invalid"},
		},
		{
			name: "budget caps configured while disabled",
			projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			},
			workflow:   workflowconfig.Workflow{Config: disabledBudgetWorkflow},
			wantStatus: []doctorStatus{doctorOK, doctorWarn, doctorWarn, doctorWarn, doctorOK, doctorOK, doctorOK, doctorOK, doctorWarn, doctorOK, doctorOK, doctorOK, doctorOK, doctorWarn, doctorOK},
			wantDetail: []string{"is valid", "WORKFLOW.md", "estimated instruction load", "incomplete evidence", "automatic selection disabled", "not a GitHub tracker", "advisory:", "no user-level Codex instruction files", "budget.enabled=false disables configured caps", "enabled=true provides prompt guidance", "validated 0 pinned Codex route model(s)", "no Detent-owned cache roots", "is a git worktree", "contains no detent-agent guidance", "loaded=0; dropped=0"},
		},
		{
			name: "source repo missing",
			projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			},
			workflow:   workflowconfig.Workflow{Config: validDoctorWorkflow(sourceRoot)},
			gitErr:     errors.New("not a git worktree"),
			wantStatus: []doctorStatus{doctorOK, doctorWarn, doctorWarn, doctorWarn, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorFail, doctorOK, doctorWarn},
			wantDetail: []string{"is valid", "WORKFLOW.md", "estimated instruction load", "incomplete evidence", "automatic selection disabled", "not a GitHub tracker", "advisory:", "no user-level Codex instruction files", "enabled=true provides prompt guidance", "validated 0 pinned Codex route model(s)", "no Detent-owned cache roots", "not a git worktree", "skipped because source repository is unavailable locally", "skipped because source repository is unavailable locally"},
		},
		{
			name: "workflow and source repo valid",
			projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			},
			workflow:   workflowconfig.Workflow{Config: validDoctorWorkflow(sourceRoot)},
			wantStatus: []doctorStatus{doctorOK, doctorWarn, doctorWarn, doctorWarn, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorOK, doctorWarn, doctorOK},
			wantDetail: []string{"is valid", "WORKFLOW.md", "estimated instruction load", "incomplete evidence", "automatic selection disabled", "not a GitHub tracker", "advisory:", "no user-level Codex instruction files", "enabled=true provides prompt guidance", "validated 0 pinned Codex route model(s)", "no Detent-owned cache roots", "is a git worktree", "contains no detent-agent guidance", "loaded=0; dropped=0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			codexHome := t.TempDir()
			if len(tt.projects) > 0 {
				tt.wantStatus = append([]doctorStatus{doctorOK}, tt.wantStatus...)
				tt.wantDetail = append([]string{"GOCACHE=/cache/build"}, tt.wantDetail...)
			}
			got := checkDoctorProjects(context.Background(), globalconfig.Config{Projects: tt.projects}, doctorDeps{
				cacheCapacityBytes: func(string) (uint64, error) { return 1 << 50, nil },
				inspectCaches: func(context.Context) toolcache.Report {
					return toolcache.Report{BuildPath: "/cache/build", ModulePath: "/cache/modules"}
				},
				lookupEnv: func(key string) string {
					if key == "CODEX_HOME" {
						return codexHome
					}
					return ""
				},
				loadWorkflow: func(string) (workflowconfig.Workflow, error) {
					return tt.workflow, tt.loadErr
				},
				gitWorkTree: func(context.Context, string) error {
					return tt.gitErr
				},
			}, RuntimeSecret{}, false)
			checks := got[:0]
			for _, check := range got {
				if check.Name != "Project alpha Human Review policy" && check.Name != "Project alpha native workflow instructions" && check.Name != "Project alpha harness_hygiene" && check.Name != "Project alpha idiom_alignment" {
					checks = append(checks, check)
				}
			}
			got = checks
			if len(got) != len(tt.wantStatus) {
				t.Fatalf("len(checks) = %d, want %d", len(got), len(tt.wantStatus))
			}
			if len(tt.wantStatus) > 10 {
				for i, name := range []string{"workflow_source_drift", "instruction_budget", "gate_instruction_conflict", "model_policy", "ci_trigger_shape"} {
					if got[i+2].Name != "Project alpha "+name {
						t.Fatalf("check %d name = %q, want %s", i+1, got[i+2].Name, name)
					}
				}
			}
			for i, check := range got {
				if check.Status != tt.wantStatus[i] {
					t.Fatalf("checks[%d].Status = %s, want %s", i, check.Status, tt.wantStatus[i])
				}
				if !strings.Contains(check.Detail, tt.wantDetail[i]) {
					t.Fatalf("checks[%d].Detail = %q, want containing %q", i, check.Detail, tt.wantDetail[i])
				}
			}
		})
	}
}

func TestCheckDoctorProjectSkills(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configure  func(*testing.T, string, *workflowconfig.Skills)
		available  bool
		wantStatus doctorStatus
		wantDetail []string
	}{
		{
			name: "disabled reports configuration without reading files",
			configure: func(_ *testing.T, _ string, cfg *workflowconfig.Skills) {
				cfg.Enabled = false
			},
			available:  true,
			wantStatus: doctorOK,
			wantDetail: []string{"enabled=false", "loaded=0", "dropped=0"},
		},
		{
			name: "healthy directory reports loaded count",
			configure: func(t *testing.T, root string, _ *workflowconfig.Skills) {
				writeDoctorSkill(t, root, "deploy.md", "deploy")
			},
			available:  true,
			wantStatus: doctorOK,
			wantDetail: []string{"enabled=true", "path=.detent/skills", "max_skills_in_prompt=100", "files=1", "loaded=1", "dropped=0"},
		},
		{
			name: "within limit reports all files",
			configure: func(t *testing.T, root string, cfg *workflowconfig.Skills) {
				cfg.MaxSkillsInPrompt = 2
				writeDoctorSkill(t, root, "01-build.md", "build")
				writeDoctorSkill(t, root, "02-test.md", "test")
			},
			available:  true,
			wantStatus: doctorOK,
			wantDetail: []string{"max_skills_in_prompt=2", "files=2", "loaded=2", "dropped=0"},
		},
		{
			name: "over limit reports total and every dropped file",
			configure: func(t *testing.T, root string, cfg *workflowconfig.Skills) {
				cfg.MaxSkillsInPrompt = 2
				writeDoctorSkill(t, root, "01-build.md", "build")
				writeDoctorSkill(t, root, "02-test.md", "test")
				writeDoctorSkill(t, root, "03-release.md", "release")
				writeDoctorSkill(t, root, "04-diagnose.md", "diagnose")
			},
			available:  true,
			wantStatus: doctorWarn,
			wantDetail: []string{"max_skills_in_prompt=2", "files=4", "loaded=2", "dropped=2", filepath.Join(".detent", "skills", "03-release.md") + " (max_skills_in_prompt:", filepath.Join(".detent", "skills", "04-diagnose.md") + " (max_skills_in_prompt:"},
		},
		{
			name: "invalid duplicate and over limit files warn with reasons",
			configure: func(t *testing.T, root string, cfg *workflowconfig.Skills) {
				cfg.MaxSkillsInPrompt = 1
				writeDoctorSkill(t, root, "01-deploy.md", "deploy")
				writeDoctorSkill(t, root, "02-duplicate.md", "deploy")
				writeDoctorSkill(t, root, "03-test.md", "test")
				path := filepath.Join(root, ".detent", "skills", "04-invalid.md")
				if err := os.WriteFile(path, []byte("missing front matter\n"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			},
			available:  true,
			wantStatus: doctorWarn,
			wantDetail: []string{"files=4", "loaded=1", "dropped=3", "02-duplicate.md (duplicate:", "03-test.md (max_skills_in_prompt:", "04-invalid.md (invalid:"},
		},
		{
			name:       "missing source repository skips",
			available:  false,
			wantStatus: doctorWarn,
			wantDetail: []string{"enabled=true", "skipped because source repository is unavailable locally"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			cfg := workflowconfig.Default().Agent.Skills
			if tt.configure != nil {
				tt.configure(t, root, &cfg)
			}
			var got doctorCheck
			if tt.available {
				got = checkDoctorProjectSkills("alpha", root, cfg)
			} else {
				got = checkDoctorProjectSkillsUnavailable("alpha", cfg, "source repository is unavailable locally")
			}
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func TestCheckDoctorFilesystemProjectSkills(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		configure  func(*testing.T, *globalconfig.Project, *workflowconfig.Config)
		wantStatus doctorStatus
		wantDetail []string
	}{
		{
			name: "configured source root is inspected",
			configure: func(t *testing.T, _ *globalconfig.Project, cfg *workflowconfig.Config) {
				cfg.Workspace.SourceRoot = t.TempDir()
				writeDoctorSkill(t, cfg.Workspace.SourceRoot, "deploy.md", "deploy")
			},
			wantStatus: doctorOK,
			wantDetail: []string{"loaded=1", "dropped=0"},
		},
		{
			name: "project workdir is inspected",
			configure: func(t *testing.T, project *globalconfig.Project, _ *workflowconfig.Config) {
				project.Workdir = t.TempDir()
			},
			wantStatus: doctorOK,
			wantDetail: []string{"loaded=0", "dropped=0"},
		},
		{
			name: "missing source root skips",
			configure: func(t *testing.T, _ *globalconfig.Project, cfg *workflowconfig.Config) {
				cfg.Workspace.SourceRoot = filepath.Join(t.TempDir(), "missing")
			},
			wantStatus: doctorWarn,
			wantDetail: []string{"skipped because source repository is unavailable locally"},
		},
		{
			name:       "unconfigured source root skips",
			wantStatus: doctorWarn,
			wantDetail: []string{"skipped because source root is not configured"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			project := globalconfig.Project{}
			cfg := workflowconfig.Default()
			cfg.Workspace.Kind = workflowconfig.WorkspaceFilesystem
			cfg.Workspace.Root = ""
			cfg.Workspace.SourceRoot = ""
			if tt.configure != nil {
				tt.configure(t, &project, &cfg)
			}
			got := checkDoctorFilesystemProjectSkills("alpha", project, cfg)
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
		})
	}
}

func writeDoctorSkill(t *testing.T, root string, name string, skillName string) {
	t.Helper()

	dir := filepath.Join(root, ".detent", "skills")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	content := "---\nname: " + skillName + "\ndescription: Test skill.\nwhen_to_use: Doctor tests.\n---\nBody\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
}

func TestCheckDoctorProjectWorkflowReportsReviewFlowChoiceAndProseMismatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cfg        workflowconfig.Config
		prompt     string
		wantStatus doctorStatus
		wantDetail []string
	}{
		{
			name: "autopilot clean",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.Enabled = true
				cfg.Agent.AutoPromote.QuietSeconds = 0
				cfg.Agent.AutoPromote.GateWaitState = workflowconfig.AutoPromoteGateWaitStateSource
				return cfg
			}(),
			prompt:     "When complete, keep the issue in In Progress and set `detent-status` to `complete`.",
			wantStatus: doctorOK,
			wantDetail: []string{"review-flow=autopilot"},
		},
		{
			name: "autopilot contradicted by review prose",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.Enabled = true
				cfg.Agent.AutoPromote.QuietSeconds = 0
				cfg.Agent.AutoPromote.GateWaitState = workflowconfig.AutoPromoteGateWaitStateSource
				return cfg
			}(),
			prompt:     "When complete, move the issue to `Human Review`.",
			wantStatus: doctorWarn,
			wantDetail: []string{"review-flow=autopilot", "review-flow prose mismatch", "instructs agents to enter the review state"},
		},
		{
			name: "autopilot permits negated review prose",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.Enabled = true
				cfg.Agent.AutoPromote.QuietSeconds = 0
				cfg.Agent.AutoPromote.GateWaitState = workflowconfig.AutoPromoteGateWaitStateSource
				return cfg
			}(),
			prompt:     "Do NOT move the issue to Human Review. Never move the work item to Human Review.",
			wantStatus: doctorOK,
			wantDetail: []string{"review-flow=autopilot"},
		},
		{
			name: "autopilot detects affirmative instruction in mixed prose",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.Enabled = true
				cfg.Agent.AutoPromote.QuietSeconds = 0
				cfg.Agent.AutoPromote.GateWaitState = workflowconfig.AutoPromoteGateWaitStateSource
				return cfg
			}(),
			prompt:     "Do not move the issue to Human Review.\nWhen requested, move the issue to Human Review.",
			wantStatus: doctorWarn,
			wantDetail: []string{"review-flow=autopilot", "review-flow prose mismatch"},
		},
		{
			name: "autopilot contradicted by custom review state prose",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.Enabled = true
				cfg.Agent.AutoPromote.QuietSeconds = 0
				cfg.Agent.AutoPromote.GateWaitState = workflowconfig.AutoPromoteGateWaitStateSource
				cfg.Agent.AutoPromote.SourceState = "Review"
				return cfg
			}(),
			prompt:     "When complete, move the work item to `Review`.",
			wantStatus: doctorWarn,
			wantDetail: []string{"review-flow=autopilot", "review-flow prose mismatch", "instructs agents to enter the review state"},
		},
		{
			name:       "review gate clean",
			cfg:        validDoctorWorkflow("/repo"),
			prompt:     "When complete, move the issue to `Human Review` for approval.",
			wantStatus: doctorOK,
			wantDetail: []string{"review-flow=review-gate"},
		},
		{
			name:       "review gate contradicted by direct promotion prose",
			cfg:        validDoctorWorkflow("/repo"),
			prompt:     "Do not move the issue to Human Review; Detent promotes the issue directly to `Merging`.",
			wantStatus: doctorWarn,
			wantDetail: []string{"review-flow=review-gate", "review-flow prose mismatch", "promises direct review-state skipping"},
		},
		{
			name:       "review gate permits negated skip and direct promotion prose",
			cfg:        validDoctorWorkflow("/repo"),
			prompt:     "Do not skip Human Review. Do not promote the issue directly to Merging.",
			wantStatus: doctorOK,
			wantDetail: []string{"review-flow=review-gate"},
		},
		{
			name: "review gate contradicted by custom direct promotion prose",
			cfg: func() workflowconfig.Config {
				cfg := validDoctorWorkflow("/repo")
				cfg.Agent.AutoPromote.SourceState = "Review"
				cfg.Agent.AutoPromote.PassState = "Done"
				return cfg
			}(),
			prompt:     "Never move the issue to Review; promote directly to `Done`.",
			wantStatus: doctorWarn,
			wantDetail: []string{"review-flow=review-gate", "review-flow prose mismatch", "promises direct review-state skipping"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			checks := checkDoctorProject(context.Background(), globalconfig.Project{
				ID:       "alpha",
				Workflow: "WORKFLOW.md",
				Workdir:  "/repo",
			}, doctorDeps{
				loadWorkflow: func(string) (workflowconfig.Workflow, error) {
					return workflowconfig.Workflow{Config: tt.cfg, Prompt: tt.prompt}, nil
				},
				gitWorkTree: func(context.Context, string) error {
					return nil
				},
			}, RuntimeSecret{}, false)
			if len(checks) == 0 {
				t.Fatal("checks len = 0, want workflow check")
			}
			got := checks[0]
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
			if tt.wantStatus == doctorWarn && len(got.WorkflowOptimization.Proposals) == 0 {
				t.Fatalf("WorkflowOptimization.Proposals len = 0, want governed proposal: %#v", got.WorkflowOptimization)
			}
		})
	}
}

func TestCheckDoctorConfigReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "global.yaml")
	if err := os.WriteFile(path, []byte("global"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got := checkDoctorConfigReload(context.Background(), globalconfig.Config{Path: path}, func(context.Context, string, ...string) (string, error) {
		return "", errors.New("not a git repository")
	})
	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s", got.Status, doctorOK)
	}
	if !strings.Contains(got.Detail, "is watched for live reload") {
		t.Fatalf("Detail = %q, want live reload detail", got.Detail)
	}
}

func TestCheckDoctorConfigReloadReportsSymlinkTarget(t *testing.T) {
	t.Parallel()

	linkDir := t.TempDir()
	targetDir := t.TempDir()
	targetPath := filepath.Join(targetDir, "global.yaml")
	linkPath := filepath.Join(linkDir, "global.yaml")
	if err := os.WriteFile(targetPath, []byte("global"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Fatalf("symlink unavailable: %v", err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(targetPath)
	if err != nil {
		t.Fatalf("EvalSymlinks() error = %v", err)
	}

	got := checkDoctorConfigReload(context.Background(), globalconfig.Config{Path: linkPath}, func(context.Context, string, ...string) (string, error) {
		return "", errors.New("not a git repository")
	})
	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s", got.Status, doctorOK)
	}
	for _, want := range []string{linkPath, resolvedTarget, "symlink", "live reload watches"} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
		}
	}
}

func TestCheckDoctorConfigReloadReportsGitStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		setup      func(*testing.T) (globalconfig.Config, CommandRunner)
		wantStatus doctorStatus
		wantDetail []string
		wantHint   []string
		avoid      []string
	}{
		{
			name: "regular tracked config is clean",
			setup: func(t *testing.T) (globalconfig.Config, CommandRunner) {
				repo := t.TempDir()
				path := filepath.Join(repo, "global.yaml")
				if err := os.WriteFile(path, []byte("global"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				runDoctorWorkflowSourceGit(t, repo, "init")
				runDoctorWorkflowSourceGit(t, repo, "add", "global.yaml")
				runDoctorWorkflowSourceGit(t, repo, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "commit", "-m", "initial")
				return globalconfig.Config{Path: path}, defaultCommandRunner
			},
			wantStatus: doctorOK,
			wantDetail: []string{"is watched for live reload", "git repository", "global.yaml", "tracked and clean"},
		},
		{
			name: "symlink target has tracked changes",
			setup: func(t *testing.T) (globalconfig.Config, CommandRunner) {
				repo := t.TempDir()
				targetPath := filepath.Join(repo, "global.yaml")
				if err := os.WriteFile(targetPath, []byte("before"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				runDoctorWorkflowSourceGit(t, repo, "init")
				runDoctorWorkflowSourceGit(t, repo, "add", "global.yaml")
				runDoctorWorkflowSourceGit(t, repo, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "commit", "-m", "initial")
				if err := os.WriteFile(targetPath, []byte("after"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				linkPath := filepath.Join(t.TempDir(), "global.yaml")
				if err := os.Symlink(targetPath, linkPath); err != nil {
					t.Fatalf("symlink unavailable: %v", err)
				}
				return globalconfig.Config{Path: linkPath}, defaultCommandRunner
			},
			wantStatus: doctorWarn,
			wantDetail: []string{"symlink", "git repository", "global.yaml", "tracked status", " M global.yaml"},
			wantHint:   []string{"not durably recorded", "git checkout", "git reset", "discard"},
		},
		{
			name: "config outside repository is skipped",
			setup: func(t *testing.T) (globalconfig.Config, CommandRunner) {
				path := filepath.Join(t.TempDir(), "global.yaml")
				if err := os.WriteFile(path, []byte("global"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				return globalconfig.Config{Path: path}, func(context.Context, string, ...string) (string, error) {
					return "", errors.New("not a git repository")
				}
			},
			wantStatus: doctorOK,
			wantDetail: []string{"is watched for live reload"},
			avoid:      []string{"git repository", "not durably recorded"},
		},
		{
			name: "git unavailable is skipped",
			setup: func(t *testing.T) (globalconfig.Config, CommandRunner) {
				path := filepath.Join(t.TempDir(), "global.yaml")
				if err := os.WriteFile(path, []byte("global"), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				return globalconfig.Config{Path: path}, func(context.Context, string, ...string) (string, error) {
					return "", errors.New("git unavailable")
				}
			},
			wantStatus: doctorOK,
			wantDetail: []string{"is watched for live reload"},
			avoid:      []string{"git repository", "not durably recorded"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, runner := tt.setup(t)
			got := checkDoctorConfigReload(context.Background(), cfg, runner)
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(got.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
				}
			}
			for _, want := range tt.wantHint {
				if !strings.Contains(got.Hint, want) {
					t.Fatalf("Hint = %q, want containing %q", got.Hint, want)
				}
			}
			for _, avoid := range tt.avoid {
				if strings.Contains(got.Detail+got.Hint, avoid) {
					t.Fatalf("check output = %q, want not containing %q", got.Detail+got.Hint, avoid)
				}
			}
		})
	}
}

func TestProjectSourceRootPrefersProjectWorkdirBeforeWorkspaceRoot(t *testing.T) {
	t.Parallel()

	cfg := workflowconfig.Default()
	cfg.Workspace.Root = "/worktrees"
	project := globalconfig.Project{Workdir: "/source"}

	if got := projectSourceRoot(project, cfg); got != "/source" {
		t.Fatalf("projectSourceRoot() = %q, want /source", got)
	}

	cfg.Workspace.SourceRoot = "/configured-source"
	if got := projectSourceRoot(project, cfg); got != "/configured-source" {
		t.Fatalf("projectSourceRoot() with source_root = %q, want /configured-source", got)
	}
}

func TestDoctorWorkflowDetailSurfacesIdentityAndAuthorization(t *testing.T) {
	t.Parallel()

	cfg := validDoctorWorkflow("/repo")
	cfg.Identity = workflowconfig.Identity{
		Name:          "release-captain",
		GitHubLogin:   "detent-bot",
		OwnershipMode: workflowconfig.IdentityOwnershipField,
		OwnerField:    "Owner",
	}
	cfg.Tracker.Authorization = selector.Selector{
		AssigneeIn: []string{"@me"},
	}
	project := globalconfig.Project{
		Authorization: selector.Selector{
			Labels: selector.Labels{Include: []string{"release"}},
		},
	}

	got := doctorWorkflowDetail("WORKFLOW.md", project, cfg)
	for _, want := range []string{
		"WORKFLOW.md is valid",
		"identity release-captain",
		"worker-model=provider-default",
		"session-guard=max_turn_duration_ms=disabled, max_session_duration_ms=disabled, merge_worker_max_duration_ms=21600000, max_session_tokens=disabled, max_session_context_multiplier=disabled",
		"billing-mode=metered",
		"orphan-recovery=resume_orphaned_sessions=true, experimental_thread_resume=true",
		"prioritize-unblockers=true",
		"authorization selectors from global.yaml and WORKFLOW.md",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("doctorWorkflowDetail() = %q, want substring %q", got, want)
		}
	}
}

func TestCheckDoctorLocalWorkflowOverlay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		overlay    workflowconfig.WorkflowOverlay
		tracked    bool
		trackedErr error
		wantOK     bool
		wantStatus doctorStatus
		wantDetail []string
		wantHint   string
	}{
		{
			name: "active untracked overlay",
			overlay: workflowconfig.WorkflowOverlay{
				Path:           "/repo/WORKFLOW.local.md",
				OverriddenKeys: []string{"polling.interval_ms", "tracker.assignee"},
			},
			wantOK:     true,
			wantStatus: doctorOK,
			wantDetail: []string{"is active", "polling.interval_ms, tracker.assignee", "not tracked by Git"},
		},
		{
			name: "tracked overlay warns",
			overlay: workflowconfig.WorkflowOverlay{
				Path:           "/repo/WORKFLOW.local.md",
				OverriddenKeys: []string{"tracker.assignee"},
			},
			tracked:    true,
			wantOK:     true,
			wantStatus: doctorWarn,
			wantDetail: []string{"is active", "tracker.assignee", "tracked by Git"},
			wantHint:   "Add WORKFLOW.local.md to .gitignore",
		},
		{
			name: "prose-only overlay",
			overlay: workflowconfig.WorkflowOverlay{
				Path: "/repo/WORKFLOW.local.md",
			},
			wantOK:     true,
			wantStatus: doctorOK,
			wantDetail: []string{"is active", "prose only"},
		},
		{
			name:       "tracking lookup failure warns",
			overlay:    workflowconfig.WorkflowOverlay{Path: "/repo/WORKFLOW.local.md"},
			trackedErr: errors.New("git unavailable"),
			wantOK:     true,
			wantStatus: doctorWarn,
			wantDetail: []string{"could not be determined", "git unavailable"},
			wantHint:   "listed in .gitignore",
		},
		{name: "inactive overlay"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			check, ok := checkDoctorLocalWorkflowOverlay(context.Background(), "detent", workflowconfig.Workflow{Overlay: tt.overlay}, doctorDeps{
				gitTracked: func(context.Context, string) (bool, error) {
					return tt.tracked, tt.trackedErr
				},
			})
			if ok != tt.wantOK {
				t.Fatalf("ok = %t, want %t", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if check.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s", check.Status, tt.wantStatus)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(check.Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", check.Detail, want)
				}
			}
			if tt.wantHint != "" && !strings.Contains(check.Hint, tt.wantHint) {
				t.Fatalf("Hint = %q, want containing %q", check.Hint, tt.wantHint)
			}
		})
	}
}

func TestDefaultGitWorkspaceChecks(t *testing.T) {
	t.Parallel()

	repo := filepath.Join(t.TempDir(), "example project; echo injected")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := runDoctorCommandInDir(context.Background(), ".", nil, "git", "-C", repo, "init"); err != nil {
		t.Fatalf("git init error = %v", err)
	}
	bare := t.TempDir()
	if err := runDoctorCommandInDir(t.Context(), ".", nil, "git", "init", "--bare", bare); err != nil {
		t.Fatalf("git init --bare error = %v", err)
	}
	for _, tt := range []struct {
		name string
		path string
		want bool
	}{
		{name: "literal checkout path", path: repo, want: true},
		{name: "bare repository", path: bare},
		{name: "missing directory", path: filepath.Join(repo, "missing")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := defaultGitWorkTree(t.Context(), tt.path); (err == nil) != tt.want {
				t.Fatalf("defaultGitWorkTree() error = %v, want success %t", err, tt.want)
			}
		})
	}
	path := filepath.Join(repo, "WORKFLOW.local.md")
	if err := os.WriteFile(path, []byte("---\n---\nlocal\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tracked, err := defaultGitTracked(context.Background(), path)
	if err != nil {
		t.Fatalf("defaultGitTracked() untracked error = %v", err)
	}
	if tracked {
		t.Fatal("defaultGitTracked() = true, want false before git add")
	}

	if err := runDoctorCommandInDir(context.Background(), ".", nil, "git", "-C", repo, "add", "WORKFLOW.local.md"); err != nil {
		t.Fatalf("git add error = %v", err)
	}
	tracked, err = defaultGitTracked(context.Background(), path)
	if err != nil {
		t.Fatalf("defaultGitTracked() tracked error = %v", err)
	}
	if !tracked {
		t.Fatal("defaultGitTracked() = false, want true after git add")
	}
}

func TestCheckDoctorProjectsExpandsSourceRootBeforeGit(t *testing.T) {
	for _, tt := range []struct {
		name      string
		populated bool
	}{
		{"missing repo", false},
		{"populated repo", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			if tt.populated {
				if err := os.MkdirAll(filepath.Join(home, "repo", "workdir"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			workflow := validDoctorWorkflow("~/repo")
			var gotPath string
			checks := checkDoctorProjects(context.Background(), globalconfig.Config{
				Projects: []globalconfig.Project{{ID: "alpha", Workflow: "WORKFLOW.md"}},
			}, doctorDeps{
				loadWorkflow: func(string) (workflowconfig.Workflow, error) {
					return workflowconfig.Workflow{Config: workflow}, nil
				},
				gitWorkTree: func(_ context.Context, path string) error {
					gotPath = path
					return nil
				},
			}, RuntimeSecret{}, false)

			wantPath := filepath.Join(home, "repo")
			if gotPath != wantPath {
				t.Fatalf("git path = %q, want %q", gotPath, wantPath)
			}
			var sourceRepo doctorCheck
			for _, check := range checks {
				if check.Name == "Project alpha source repo" {
					sourceRepo = check
					break
				}
			}
			if sourceRepo.Status != doctorOK {
				t.Fatalf("checks = %#v, want source repo OK", checks)
			}
		})
	}
}

func TestRunDoctorWithProjectScopeSkipsUnrelatedProjectFailures(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	global := globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{
			{ID: "alpha", Workflow: "alpha/WORKFLOW.md", Workdir: "/alpha", Weight: 1},
			{ID: "beta", Workflow: "beta/WORKFLOW.md", Workdir: "/beta", Weight: 1},
		},
	}
	deps := successfulDoctorDeps()
	deps.loadWorkflow = func(path string) (workflowconfig.Workflow, error) {
		if strings.Contains(path, "beta") {
			return workflowconfig.Workflow{}, errors.New("beta workflow is broken")
		}
		return workflowconfig.Workflow{Config: validDoctorWorkflow("/alpha")}, nil
	}

	report := runDoctor(context.Background(), doctorConfig{
		ConfigPath:       configPath,
		Output:           io.Discard,
		CheckTimeout:     time.Second,
		ProjectID:        "alpha",
		AllowWriteProbes: false,
		Flags: runtimeFlags{
			Port: runtimeIntFlag{Value: 0, Set: true},
		},
	}, successfulDoctorOptionsWithConfig(configPath, global), deps)

	if report.HasFailures() {
		t.Fatalf("HasFailures() = true, want scoped doctor to ignore beta failures: %#v", report.Checks)
	}
	if report.Scope.SelectedProject != "alpha" {
		t.Fatalf("SelectedProject = %q, want alpha", report.Scope.SelectedProject)
	}
	if !slices.Equal(report.Scope.SkippedProjects, []string{"beta"}) {
		t.Fatalf("SkippedProjects = %#v, want beta", report.Scope.SkippedProjects)
	}
	assertDoctorCheck(t, report, "Project alpha workflow", doctorOK, "is valid")
	assertDoctorMissingCheck(t, report, "Project beta workflow")

	output := newDoctorOutputReport(report)
	if output.Scope.SelectedProject != "alpha" || !slices.Equal(output.Scope.SkippedProjects, []string{"beta"}) {
		t.Fatalf("JSON scope = %#v, want selected alpha and skipped beta", output.Scope)
	}
}

func TestRunDoctorWithMissingProjectScopeFails(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	global := globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{
			{ID: "alpha", Workflow: "alpha/WORKFLOW.md", Workdir: "/alpha", Weight: 1},
			{ID: "beta", Workflow: "beta/WORKFLOW.md", Workdir: "/beta", Weight: 1},
		},
	}

	report := runDoctor(context.Background(), doctorConfig{
		ConfigPath:   configPath,
		Output:       io.Discard,
		CheckTimeout: time.Second,
		ProjectID:    "missing",
		Flags: runtimeFlags{
			Port: runtimeIntFlag{Value: 0, Set: true},
		},
	}, successfulDoctorOptionsWithConfig(configPath, global), successfulDoctorDeps())

	if !report.HasFailures() {
		t.Fatalf("HasFailures() = false, want missing project to fail: %#v", report.Checks)
	}
	if report.Scope.SelectedProject != "missing" {
		t.Fatalf("SelectedProject = %q, want missing", report.Scope.SelectedProject)
	}
	if !slices.Equal(report.Scope.SkippedProjects, []string{"alpha", "beta"}) {
		t.Fatalf("SkippedProjects = %#v, want alpha and beta", report.Scope.SkippedProjects)
	}
	assertDoctorCheck(t, report, "Project scope", doctorFail, "project missing not found")
	assertDoctorMissingCheck(t, report, "Project alpha workflow")
	assertDoctorMissingCheck(t, report, "Project beta workflow")
}

func TestRunDoctorHostWideIncludesAllProjectFailures(t *testing.T) {
	t.Parallel()

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	global := globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{
			{ID: "alpha", Workflow: "alpha/WORKFLOW.md", Workdir: "/alpha", Weight: 1},
			{ID: "beta", Workflow: "beta/WORKFLOW.md", Workdir: "/beta", Weight: 1},
		},
	}
	deps := successfulDoctorDeps()
	deps.loadWorkflow = func(path string) (workflowconfig.Workflow, error) {
		if strings.Contains(path, "beta") {
			return workflowconfig.Workflow{}, errors.New("beta workflow is broken")
		}
		return workflowconfig.Workflow{Config: validDoctorWorkflow("/alpha")}, nil
	}

	report := runDoctor(context.Background(), doctorConfig{
		ConfigPath:   configPath,
		Output:       io.Discard,
		CheckTimeout: time.Second,
		Flags: runtimeFlags{
			Port: runtimeIntFlag{Value: 0, Set: true},
		},
	}, successfulDoctorOptionsWithConfig(configPath, global), deps)

	if !report.HasFailures() {
		t.Fatalf("HasFailures() = false, want host-wide doctor to include beta failure: %#v", report.Checks)
	}
	if report.Scope.SelectedProject != "" || len(report.Scope.SkippedProjects) != 0 {
		t.Fatalf("Scope = %#v, want empty host-wide scope", report.Scope)
	}
	assertDoctorCheck(t, report, "Project alpha workflow", doctorOK, "is valid")
	assertDoctorCheck(t, report, "Project beta workflow", doctorFail, "beta workflow is broken")
}

func TestDoctorCommandProjectFlagScopesJSONReport(t *testing.T) {
	t.Setenv("DETENT_FORMAT", "json")

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	global := globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{
			{ID: "alpha", Workflow: "alpha/WORKFLOW.md", Workdir: "/alpha", Weight: 1},
			{ID: "beta", Workflow: "beta/WORKFLOW.md", Workdir: "/beta", Weight: 1},
		},
	}
	deps := successfulDoctorDeps()
	deps.loadWorkflow = func(path string) (workflowconfig.Workflow, error) {
		if strings.Contains(path, "beta") {
			return workflowconfig.Workflow{}, errors.New("beta workflow is broken")
		}
		return workflowconfig.Workflow{Config: validDoctorWorkflow("/alpha")}, nil
	}
	envFlag := ""
	logLevelFlag := ""
	hostFlag := "127.0.0.1"
	portFlag := 0
	cmd := newDoctorCommandWithDeps(&configPath, &envFlag, &logLevelFlag, &hostFlag, &portFlag, successfulDoctorOptionsWithConfig(configPath, global), deps)
	cmd.SetArgs([]string{"--project", "alpha"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v\n%s", err, stdout.String())
	}

	var got struct {
		Checks []struct {
			Name string `json:"name"`
		} `json:"checks"`
		Scope doctorScope `json:"scope"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("Unmarshal() error = %v\n%s", err, stdout.String())
	}
	if got.Scope.SelectedProject != "alpha" || !slices.Equal(got.Scope.SkippedProjects, []string{"beta"}) {
		t.Fatalf("scope = %#v, want selected alpha and skipped beta", got.Scope)
	}
	for _, check := range got.Checks {
		if strings.Contains(check.Name, "beta") {
			t.Fatalf("check %q contains skipped project beta in JSON output:\n%s", check.Name, stdout.String())
		}
	}
}

func TestDoctorCommandAllowWriteProbesKeepsNativeTrackerReadOnly(t *testing.T) {
	t.Parallel()

	workflow := validDoctorWorkflow("/repo")
	workflow.Tracker.GitHubStatusSource = workflowconfig.GitHubStatusSourceLabel
	workflow.Tracker.Repository = "example-org/example-project"
	workflow.Tracker.StatusLabelPrefix = "detent:"
	workflow.Tracker.ActiveStates = []string{"Todo", "In Progress"}
	workflow.Tracker.WriteProbeIssue = "example-org/example-project#1"
	workflow.Server.Kanban.Mode = workflowconfig.KanbanModeIntegration

	configPath := filepath.Join(t.TempDir(), "global.yaml")
	global := globalconfig.Config{
		Path:       configPath,
		APIVersion: globalconfig.APIVersion,
		Kind:       globalconfig.Kind,
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 1,
			Scheduling:          globalconfig.SchedulingWeighted,
		},
		Projects: []globalconfig.Project{{
			ID:       "existing",
			Workflow: "WORKFLOW.md",
			Workdir:  "/repo",
			Weight:   1,
		}},
	}
	deps := successfulDoctorDeps()
	deps.loadWorkflow = func(string) (workflowconfig.Workflow, error) {
		return workflowconfig.Workflow{Config: workflow}, nil
	}
	deps.gitRemoteURL = func(context.Context, string) (string, error) {
		return "https://github.com/example-org/example-project.git", nil
	}
	deps.autoPromoteConnector = func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
		return &fakeDoctorAutoPromoteConnector{}, nil
	}
	deps.githubReadiness = func(context.Context, ghconnector.Config, ghconnector.ReadinessConfig) ([]ghconnector.ReadinessCheck, error) {
		t.Error("native tracker must not run retired GitHub tracker write probes")
		return nil, nil
	}

	configFlag := configPath
	envFlag := ""
	logLevelFlag := ""
	hostFlag := ""
	portFlag := 0
	cmd := newDoctorCommandWithDeps(&configFlag, &envFlag, &logLevelFlag, &hostFlag, &portFlag, successfulDoctorOptionsWithConfig(configPath, global), deps)
	cmd.SetArgs([]string{"--allow-write-probes"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v\n%s", err, stdout.String())
	}
	if !strings.Contains(stdout.String(), "Project existing workflow") {
		t.Fatalf("native project workflow check missing: %s", stdout.String())
	}
}

func TestDoctorChecksSuppressConnectorLogsFromProgress(t *testing.T) {
	workflow := validDoctorWorkflow("/repo")
	workflow.Tracker.Kind = workflowconfig.TrackerGitHub
	workflow.Tracker.APIKey = "token"
	workflow.Tracker.ProjectSlug = "PVT_1"
	workflow.Tracker.ActiveStates = []string{"Todo", "In Progress"}
	workflow.Tracker.ObservedStates = []string{"Human Review", "Blocked"}
	workflow.Tracker.TerminalStates = []string{"Done", "Cancelled"}

	deps := successfulDoctorDeps()

	var progress bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&progress, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))
	t.Cleanup(func() {
		slog.SetDefault(previous)
	})

	deps.githubReadiness = func(_ context.Context, connectorCfg ghconnector.Config, _ ghconnector.ReadinessConfig) ([]ghconnector.ReadinessCheck, error) {
		logger := connectorCfg.Logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn(
			"github rest budget preserved",
			"method", "GET",
			"path", "/repos/digitaldrywood/detent/pulls?state=all",
			"endpoint_family", "pull requests",
		)
		return []ghconnector.ReadinessCheck{{
			Name:   "GitHub readiness",
			Status: ghconnector.ReadinessOK,
			Detail: "ready",
		}}, nil
	}

	// Exercise connector logging and progress without unrelated project diagnostics
	// (including real invariant-evidence probes) sharing a short timeout.
	jobs := []doctorCheckJob{{
		Name: "Project alpha checks",
		Run: func(ctx context.Context) []doctorCheck {
			return checkDoctorGitHubReadiness(ctx, "alpha", globalconfig.Project{ID: "alpha"}, workflow, deps, RuntimeSecret{}, "", false)
		},
	}}
	var report doctorReport
	for _, checks := range runDoctorChecks(context.Background(), jobs, doctorTestSafetyTimeout, &progress) {
		for _, check := range checks {
			report.Add(check)
		}
	}

	assertDoctorCheck(t, report, "Project alpha GitHub readiness", doctorOK, "ready")
	got := progress.String()
	if strings.Contains(got, "github rest budget preserved") {
		t.Fatalf("doctor progress contains connector log record:\n%s", got)
	}
	if !strings.Contains(got, "RUN    Project alpha checks") || !strings.Contains(got, "OK     Project alpha GitHub readiness") {
		t.Fatalf("doctor progress missing expected check lines:\n%s", got)
	}
}

func TestCheckDoctorFilesystemWorkspaceValidatesRootAndOutput(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outputRoot := t.TempDir()
	cfg := workflowconfig.Default()
	cfg.Workspace.Kind = workflowconfig.WorkspaceFilesystem
	cfg.Workspace.Root = root
	cfg.Deliverable.OutputRoot = outputRoot

	got := checkDoctorFilesystemWorkspace("video", cfg)
	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorOK, got)
	}
	for _, want := range []string{root, outputRoot, "artifact output"} {
		if !strings.Contains(got.Detail, want) {
			t.Fatalf("Detail = %q, want containing %q", got.Detail, want)
		}
	}
}

func TestCheckDoctorWorkflowDriftReportsStaleLiveConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "WORKFLOW.md")
	if err := os.WriteFile(workflowPath, []byte("---\ntracker:\n  kind: hub_native\n---\ncurrent\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	loadedAt := time.Date(2026, 7, 12, 14, 0, 0, 0, time.UTC)
	payload, err := json.Marshal(map[string]any{
		"status": "ok",
		"mode":   "running",
		"checks": map[string]string{
			"hub": "configured", "store": "configured", "registry": "configured", "connector": "configured",
		},
		"workflows": []map[string]any{{
			"project_id":  "detent",
			"path":        workflowPath,
			"source_hash": "stale-hash",
			"loaded_at":   loadedAt,
		}},
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	port := 4001
	checks := checkDoctorWorkflowDrift(context.Background(), globalconfig.Config{
		Projects: []globalconfig.Project{{ID: "detent", Workflow: workflowPath}},
	}, BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{
		loadWorkflow: workflowconfig.LoadWorkflow,
		httpDo: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewReader(payload)),
			}, nil
		},
	})

	if len(checks) != 1 {
		t.Fatalf("checks = %#v, want one", checks)
	}
	if checks[0].Status != doctorFail {
		t.Fatalf("Status = %s, want %s: %#v", checks[0].Status, doctorFail, checks[0])
	}
	for _, want := range []string{
		"project detent is running stale config",
		"file changed at ",
		"loaded at 2026-07-12T14:00:00Z",
	} {
		if !strings.Contains(checks[0].Detail, want) {
			t.Fatalf("Detail = %q, want containing %q", checks[0].Detail, want)
		}
	}
}

func TestCheckDoctorWorkflowDriftReportsLastGoodReloadFailure(t *testing.T) {
	t.Parallel()

	loadedAt := time.Date(2026, 8, 20, 15, 0, 0, 0, time.UTC)
	failedAt := loadedAt.Add(5 * time.Minute)
	tests := []struct {
		name      string
		reloadErr string
		want      string
	}{
		{name: "watch reload validation", reloadErr: "workflow reload validation failed: effort section missing", want: "workflow reload validation failed"},
		{name: "reconcile load", reloadErr: "workflow reconcile failed: invalid detent.yaml", want: "workflow reconcile failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			payload, err := json.Marshal(map[string]any{
				"status": "ok",
				"mode":   "running",
				"checks": map[string]string{
					"hub": "configured", "store": "configured", "registry": "configured", "connector": "configured",
				},
				"workflows": []map[string]any{{
					"project_id":        "detent",
					"path":              "WORKFLOW.md",
					"source_hash":       "last-good-hash",
					"loaded_at":         loadedAt,
					"last_reload_error": tt.reloadErr,
					"reload_failed_at":  failedAt,
				}},
			})
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			port := 4001
			checks := checkDoctorWorkflowDrift(context.Background(), globalconfig.Config{
				Projects: []globalconfig.Project{{ID: "detent", Workflow: "WORKFLOW.md"}},
			}, BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{
				httpDo: func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(payload))}, nil
				},
			})

			if len(checks) != 1 || checks[0].Status != doctorFail {
				t.Fatalf("checks = %#v, want one failure", checks)
			}
			for _, want := range []string{"running its last-good workflow", "loaded at 2026-08-20T15:00:00Z", "reload failed at 2026-08-20T15:05:00Z", tt.want} {
				if !strings.Contains(checks[0].Detail, want) {
					t.Fatalf("Detail = %q, want containing %q", checks[0].Detail, want)
				}
			}
		})
	}
}

func TestCheckDoctorWorkflowDriftDefersPausedProject(t *testing.T) {
	t.Parallel()

	port := 4001
	checks := checkDoctorWorkflowDrift(context.Background(), globalconfig.Config{
		Projects: []globalconfig.Project{{ID: "detent", Workflow: "WORKFLOW.md", Paused: true}},
	}, BootConfig{Host: "127.0.0.1", Port: &port}, doctorDeps{
		httpDo: func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"status":"ok","mode":"running","checks":{"hub":"configured","store":"configured","registry":"configured","connector":"configured"},"workflows":[{"project_id":"detent","source_hash":"stale-hash"}]}`)),
			}, nil
		},
	})

	if len(checks) != 1 {
		t.Fatalf("checks = %#v, want one", checks)
	}
	if checks[0].Status != doctorOK {
		t.Fatalf("Status = %s, want %s: %#v", checks[0].Status, doctorOK, checks[0])
	}
	if !strings.Contains(checks[0].Detail, "paused; workflow drift comparison deferred until unpause") {
		t.Fatalf("Detail = %q, want paused drift deferral", checks[0].Detail)
	}
}
