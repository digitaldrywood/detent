package doctor

import (
	"os"
	"os/exec"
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
		writeRepoFile(t, root, ".gitignore", "/generated/output.md\n")
		writeRepoFile(t, root, "detent.yaml", "schema: 1\ntracker:\n  kind: hub_native\ngate:\n  kind: command\n  run: make check-landing\n  validator:\n    enabled: true\nhooks:\n  runner_setup: scripts/runner-setup.sh\n")
		writeRepoFile(t, root, "WORKFLOW.md", "Run `make check-landing` via finalization. Setup uses `scripts/runner-setup.sh`. Ignore `tests/visual/<journey>.spec.js` and `generated/output.md`.\n")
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
			Prompt: "Run `make check-landing` via finalization. Setup uses `scripts/runner-setup.sh`. Ignore `tests/visual/<journey>.spec.js` and `generated/output.md`.",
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
		wantAbsent     []string
	}{
		{
			name:       "aligned thin-harness native project passes",
			wantStatus: OK,
		},
		{
			name: "required native automated review without pull requests is valid",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Deliverable.GitHubPullRequest = false
				wf.Config.Gate.AutomatedReview = gate.AutomatedReviewRequired
			},
			wantStatus: OK,
		},
		{
			name: "deprecated raw yaml knobs flagged at historical config paths",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\nplanphase:\n  enabled: true\ngate:\n  go_test_receipts: true\nagent:\n  round_blocked: true\n")
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"planphase", "gate.go_test_receipts", "agent.round_blocked"},
		},
		{
			name: "user-defined map keys with deprecated leaf names are not flagged",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\ntracker:\n  kind: hub_native\nagent:\n  instructions_by_state:\n    round_blocked: Keep state notes.\n")
			},
			wantStatus: OK,
		},
		{
			name: "pinned definition sources audited instead of stale working tree config",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\ntracker:\n  kind: hub_native\n")
				wf.Definition.Revision = "deadbeef"
				wf.Definition.ConfigPath = "deadbeef:detent.yaml"
				wf.DefinitionSources = &workflowconfig.ProjectDefinitionSources{
					ConfigPath:   "deadbeef:detent.yaml",
					Config:       []byte("schema: 1\nplanphase:\n  enabled: true\n"),
					HasConfig:    true,
					WorkflowPath: "deadbeef:WORKFLOW.md",
					Workflow:     []byte(wf.Prompt),
				}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"planphase"},
		},
		{
			name: "clean pinned definition sources ignore dirty working tree config",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\nplanphase:\n  enabled: true\n")
				wf.Definition.Revision = "deadbeef"
				wf.Definition.ConfigPath = "deadbeef:detent.yaml"
				wf.DefinitionSources = &workflowconfig.ProjectDefinitionSources{
					ConfigPath:   "deadbeef:detent.yaml",
					Config:       []byte("schema: 1\ntracker:\n  kind: hub_native\n"),
					HasConfig:    true,
					WorkflowPath: "deadbeef:WORKFLOW.md",
					Workflow:     []byte(wf.Prompt),
				}
			},
			wantStatus: OK,
		},
		{
			name: "unreadable pinned revision reports unavailable source without substituting checkout detent.yaml",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "detent.yaml", "schema: 1\nround_blocked: true\n")
				wf.Definition.Revision = "deadbeef"
				wf.Definition.ConfigPath = "deadbeef:detent.yaml"
				wf.DefinitionSources = nil
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"selected pinned configuration", "could not be read"},
			wantAbsent:     []string{"round_blocked"},
		},
		{
			name: "missing explicit source_root warns instead of falling back to unrelated workdir",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Workspace.SourceRoot = filepath.Join(root, "does-not-exist")
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"repository checkout is unavailable locally"},
		},
		{
			name: "legacy layout recommends registered workflow-layout fix command",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Definition.Layout = workflowconfig.ProjectDefinitionLegacy
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryConfig},
			wantSubstrings: []string{"legacy single-file WORKFLOW.md frontmatter"},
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
			name: "make -C, multiple -f, includes, pattern rules, cd, and comments resolve cleanly",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "Makefile", "base:\n\t@true\n")
				writeRepoFile(t, root, "extra.mk", "extra:\n\t@true\n")
				writeRepoFile(t, root, "sub/Makefile", "include extra.mk\ncheck-%:\n\t@true\n")
				writeRepoFile(t, root, "sub/extra.mk", "verify:\n\t@true\n")
				wf.Config.Gate.Run = "make -f Makefile -f extra.mk base extra # run both"
				wf.Prompt = "Run `cd sub && make verify` and `make -C sub check-fast`."
			},
			wantStatus: OK,
		},
		{
			name: "bare make -j does not swallow target and dynamic prefix does not hide later make missing",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Run = "make -j missing-target"
				wf.Prompt = "Run `echo $USER && make missing-prompt-target`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"missing-target", "missing-prompt-target"},
		},
		{
			name: "make -f - stdin makefile is unverifiable without missing-file warning",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Run = "make -f - verify"
			},
			wantStatus: OK,
		},
		{
			name: "make -f - still reports other missing explicit -f files",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Run = "make -f - -f absent.mk verify"
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"absent.mk"},
			wantAbsent:     []string{`"-"`},
		},
		{
			name: "missing explicit -f makefile is reported even when another -f defines target",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "Makefile", "verify:\n\t@true\n")
				wf.Config.Gate.Run = "make -f Makefile -f absent.mk verify"
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"absent.mk"},
		},
		{
			name: "cd does not leak across pipeline, pipe-comment-newline, or or-else while cd || exit 1 applies",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "Makefile", "root-verify:\n\t@true\n")
				writeRepoFile(t, root, "sub/Makefile", "sub-verify:\n\t@true\n")
				wf.Config.Gate.Run = "cd sub | # comment\nmake root-verify && cd missing || make root-verify && cd sub || exit 1; make sub-verify"
				wf.Prompt = "Run `cd sub | make root-verify`, `cd missing || make root-verify`, and `cd sub || exit 1; make sub-verify`."
			},
			wantStatus: OK,
		},
		{
			name: "cd || cd fallback marks directory ambiguous in isolation",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "sub/Makefile", "sub-verify:\n\t@true\n")
				writeRepoFile(t, root, "fallback/Makefile", "other:\n\t@true\n")
				wf.Config.Gate.Run = "cd sub || cd fallback; make sub-verify"
				wf.Prompt = "Run `cd sub || cd fallback; make sub-verify`."
			},
			wantStatus: OK,
		},
		{
			name: "external absolute cd remains unverifiable in both gate and workflow",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				outside := t.TempDir()
				writeRepoFile(t, outside, "Makefile", "ok:\n\t@true\n")
				writeRepoFile(t, root, "sub/Makefile", "sub-verify:\n\t@true\n")
				writeRepoFile(t, root, "fallback/Makefile", "other:\n\t@true\n")
				wf.Config.Gate.Run = "cd sub || cd fallback; cd " + shellSingleQuote(outside) + " && make ok"
				wf.Prompt = "Run `cd sub || cd fallback; cd " + shellSingleQuote(outside) + " && make ok`."
			},
			wantStatus: OK,
		},
		{
			name: "symlink cd to external dir is unverifiable without warning against root Makefile",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				outside := t.TempDir()
				writeRepoFile(t, outside, "Makefile", "outside-ok:\n\t@true\n")
				if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				wf.Config.Gate.Run = "cd linked\nmake outside-ok"
				wf.Prompt = "Run `cd linked; make outside-ok`."
			},
			wantStatus: OK,
		},
		{
			name: "failed cd through regular file path component keeps root and flags missing target",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Run = "cd Makefile/child\nmake missing-after-enotdir"
				wf.Prompt = "Run `cd Makefile/child; make missing-prompt-after-enotdir`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"missing-after-enotdir", "missing-prompt-after-enotdir"},
		},
		{
			name: "failed cd from known root before newline or semicolon keeps root and flags missing target",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				absent := filepath.Join(root, "absent-dir")
				wf.Config.Gate.Run = "cd " + shellSingleQuote(absent) + "\nmake missing-after-failed-cd"
				wf.Prompt = "Run `cd " + shellSingleQuote(absent) + "; make missing-prompt-after-failed-cd`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"missing-after-failed-cd", "missing-prompt-after-failed-cd"},
		},
		{
			name: "failed absolute cd before semicolon preserves previous directory ambiguity or root",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				absent := filepath.Join(root, "absent-dir")
				writeRepoFile(t, root, "Makefile", "ok:\n\t@true\n")
				writeRepoFile(t, root, "sub/Makefile", "ok:\n\t@true\n")
				writeRepoFile(t, root, "fallback/Makefile", "other:\n\t@true\n")
				wf.Config.Gate.Run = "cd sub || cd fallback; cd " + shellSingleQuote(absent) + "; make ok"
				wf.Prompt = "Run `cd sub || cd fallback; cd " + shellSingleQuote(absent) + "; make ok` and `cd " + shellSingleQuote(absent) + "; make ok`."
			},
			wantStatus: OK,
		},
		{
			name: "absolute cd after ambiguous cd re-establishes known directory",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				writeRepoFile(t, root, "sub/Makefile", "sub-verify:\n\t@true\n")
				writeRepoFile(t, root, "fallback/Makefile", "other:\n\t@true\n")
				wf.Config.Gate.Run = "cd sub || cd fallback; cd " + shellSingleQuote(root) + " && make missing-gate-target"
				wf.Prompt = "Run `cd sub || cd fallback; cd " + shellSingleQuote(root) + " && make missing-prompt-target`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"missing-gate-target", "missing-prompt-target"},
		},
		{
			name: "external symlink makefile include is confined and ordinary in-tree include resolves",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				outside := t.TempDir()
				outsidePath := filepath.Join(outside, "ext.mk")
				writeRepoFile(t, outside, "ext.mk", "ext-target:\n\t@true\n")
				if err := os.Symlink(outsidePath, filepath.Join(root, "link.mk")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				writeRepoFile(t, root, "in-tree.mk", "in-tree-target:\n\t@true\n")
				writeRepoFile(t, root, "Makefile", "include in-tree.mk\ninclude link.mk\n")
				wf.Config.Gate.Run = "make in-tree-target ext-target"
			},
			wantStatus: OK,
		},
		{
			name: "external makefile include is treated as unverifiable instead of reading outside root",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				outside := t.TempDir()
				writeRepoFile(t, outside, "ext.mk", "ext-target:\n\t@true\n")
				writeRepoFile(t, root, "Makefile", "include "+filepath.Join(outside, "ext.mk")+"\n")
				wf.Config.Gate.Run = "make ext-target"
			},
			wantStatus: OK,
		},
		{
			name: "workflow make invocation without Makefile is flagged",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				if err := os.Remove(filepath.Join(root, "Makefile")); err != nil {
					t.Fatalf("remove Makefile: %v", err)
				}
				wf.Config.Gate.Run = "scripts/runner-setup.sh"
				wf.Prompt = "Run `make verify` before landing."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"make verify", "no Makefile exists"},
		},
		{
			name: "chained shell commands and bash -e script invocations are checked for gate and hooks",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Run = "make check-landing && ./scripts/missing-after-and.sh"
				wf.Config.Hooks.RunnerSetup = "bash -e scripts/missing-setup.sh && bash -euo pipefail scripts/missing-second.sh"
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{"scripts/missing-after-and.sh", "scripts/missing-setup.sh", "scripts/missing-second.sh"},
		},
		{
			name: "bash -c inline script is not treated as missing script path",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Hooks.RunnerSetup = "bash -c 'echo ok'"
			},
			wantStatus: OK,
		},
		{
			name: "gate alignment and missing scripts and make targets flagged",
			mutate: func(_ *testing.T, _ string, _ *globalconfig.Project, wf *workflowconfig.Workflow, _ *[]InstructionFile) {
				wf.Config.Gate.Validator.Enabled = false
				wf.Config.Gate.Run = "make nonexistent-target"
				wf.Config.Hooks.RunnerSetup = "scripts/missing-setup.sh"
				wf.Prompt = "Run `make missing-prompt-target` and `scripts/missing-script.sh`."
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryGate},
			wantSubstrings: []string{
				"gate.validator.enabled=false",
				"nonexistent-target",
				"scripts/missing-setup.sh",
				"missing-prompt-target",
				"scripts/missing-script.sh",
			},
		},
		{
			name: "never prohibition is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Never use RoundBlocked."}}
			},
			wantStatus: OK,
		},
		{
			name: "do not rely prohibition is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Do not rely on an AI round verdict or go_test_receipts."}}
			},
			wantStatus: OK,
		},
		{
			name: "passive deprecation note is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "RoundBlocked is retired."}}
			},
			wantStatus: OK,
		},
		{
			name: "replace deprecated with rework is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Replace RoundBlocked with direct rework."}}
			},
			wantStatus: OK,
		},
		{
			name: "do not replace rework with deprecated is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Do not replace direct rework with RoundBlocked."}}
			},
			wantStatus: OK,
		},
		{
			name: "forbids replacing rework with deprecated is not flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Policy forbids replacing direct rework with RoundBlocked."}}
			},
			wantStatus: OK,
		},
		{
			name: "use deprecated to avoid retries is flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Use RoundBlocked to avoid repeated retries."}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"roundblocked"},
		},
		{
			name: "comma-separated directive after prohibition is flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Do not retry, use AI round verdict."}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"ai round verdict"},
		},
		{
			name: "avoid X and use deprecated is flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Avoid unnecessary retries and use RoundBlocked."}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"roundblocked"},
		},
		{
			name: "replace current mechanism with deprecated is flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Replace the current mechanism with RoundBlocked."}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"roundblocked"},
		},
		{
			name: "avoid X and replace rework with deprecated is flagged in instructions",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "Avoid retries and replace direct rework with RoundBlocked."}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"roundblocked"},
		},
		{
			name: "growing unicode lowercase mapping before clause-ending phrase is flagged without panic",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{{path: filepath.Join(root, "AGENTS.md"), text: "ȺȺȺ Use go_test_receipts"}}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"go_test_receipts"},
		},
		{
			name: "nested gitignore and globstar patterns respected in git repo while missing dot-paths reported",
			mutate: func(t *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				initGitRepo(t, root)
				writeRepoFile(t, root, ".gitignore", "**/bundle/**\n")
				writeRepoFile(t, root, "sub/.gitignore", "generated/\n")
				*files = []InstructionFile{
					{
						path: filepath.Join(root, "AGENTS.md"),
						text: "Ignored: `sub/generated/a.rs`, `pkg/a/bundle/out/a.rs`. Missing: `./tools.v2/main.rs`, `README.en.md`, `internal/admission/manager.go`.",
					},
				}
			},
			wantStatus:     Warn,
			wantCategories: []string{idiomCategoryInstructions},
			wantSubstrings: []string{"tools.v2/main.rs", "README.en.md", "internal/admission/manager.go"},
			wantAbsent:     []string{"sub/generated/a.rs", "pkg/a/bundle/out/a.rs"},
		},
		{
			name: "instruction contradictions and cross-language or root stale paths flagged",
			mutate: func(_ *testing.T, root string, _ *globalconfig.Project, _ *workflowconfig.Workflow, files *[]InstructionFile) {
				*files = []InstructionFile{
					{
						path: filepath.Join(root, "AGENTS.md"),
						text: "Work parks on RoundBlocked via AI round verdict. See `docs/config.md`, `MISSING.md`, `src/missing.rs`, and `docs/guide.md`. Uses local orchestrator and go test receipts.",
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
				"docs/config.md",
				"MISSING.md",
				"src/missing.rs",
			},
			wantAbsent: []string{"docs/guide.md"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, project, wf, files := newAlignedRepo(t)
			if tt.mutate != nil {
				tt.mutate(t, root, &project, &wf, &files)
			}

			check := CheckProjectIdiomAlignment(t.Context(), "example", project, wf, files)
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
			if tt.name == "legacy layout recommends registered workflow-layout fix command" {
				if !strings.Contains(check.Hint, "detent fix workflow-layout --workflow ") {
					t.Fatalf("Hint = %q, want detent fix workflow-layout --workflow command", check.Hint)
				}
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
			for _, absent := range tt.wantAbsent {
				if strings.Contains(check.Detail, absent) {
					t.Fatalf("Detail = %q, must not contain %q", check.Detail, absent)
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
	files, problems := InstructionFiles(t.Context(), repoRoot, wf.Prompt, project.Workflow)
	var loadedAgents, loadedInvariants bool
	for _, file := range files {
		rel := instructionDisplayName(file.path, repoRoot)
		if rel == "AGENTS.md" {
			loadedAgents = true
		}
		if rel == "docs/invariants.md" {
			loadedInvariants = true
		}
	}
	if !loadedAgents || !loadedInvariants {
		t.Fatalf("expected AGENTS.md and docs/invariants.md to load from %s (agents=%v invariants=%v)", repoRoot, loadedAgents, loadedInvariants)
	}
	for _, problem := range problems {
		if strings.Contains(problem, "resolve instruction repository") ||
			strings.Contains(problem, "outside instruction repository") ||
			strings.Contains(problem, "AGENTS.md") ||
			strings.Contains(problem, "docs/invariants.md") {
			t.Fatalf("unexpected primary instruction scan problem: %s", problem)
		}
	}
	check := CheckProjectIdiomAlignment(t.Context(), "detent", project, wf, files)
	if check.Status == Fail {
		t.Fatalf("idiom alignment check must be non-blocking, got FAIL: %+v", check)
	}
	for _, finding := range check.IdiomFindings {
		if finding.Category == "" || finding.Source == "" || finding.Issue == "" || finding.Hint == "" {
			t.Fatalf("incomplete finding on worktree: %+v", finding)
		}
		if finding.Category == idiomCategoryConfig || finding.Category == idiomCategoryGate {
			t.Fatalf("unexpected config/gate finding on Detent worktree: %+v", finding)
		}
		t.Logf("worktree finding: [%s] %s: %s", finding.Category, finding.Source, finding.Issue)
	}
}

func TestReadConfinedRegularFileRejectsExternalSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	writeRepoFile(t, outside, "secret.mk", "secret:\n\t@true\n")
	writeRepoFile(t, root, "local.mk", "local:\n\t@true\n")
	if err := os.Symlink(filepath.Join(outside, "secret.mk"), filepath.Join(root, "escape.mk")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if data, _, status := readConfinedRegularFile(root, filepath.Join(root, "escape.mk"), maxMakefileBytes); status != confinedFileUnverifiable || len(data) != 0 {
		t.Fatalf("external symlink = (len=%d, status=%d), want unverifiable with empty data", len(data), status)
	}
	if data, _, status := readConfinedRegularFile(root, filepath.Join(root, "local.mk"), maxMakefileBytes); status != confinedFileOK || !strings.Contains(string(data), "local:") {
		t.Fatalf("in-tree file = (%q, status=%d), want ok with local target", string(data), status)
	}
	if _, _, status := readConfinedRegularFile(root, filepath.Join(root, "missing.mk"), maxMakefileBytes); status != confinedFileNotExist {
		t.Fatalf("missing file status = %d, want confinedFileNotExist", status)
	}
}

func initGitRepo(t *testing.T, root string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "init", "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v (%s)", root, err, string(out))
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
