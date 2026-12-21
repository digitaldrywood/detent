//go:build !windows

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerSetupLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup lifecycle integration test in -short mode")
	}

	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, ref := range []bool{false, true} {
		t.Run(map[bool]string{false: "checkout", true: "workflow ref"}[ref], func(t *testing.T) {
			root := t.TempDir()
			if ref {
				root = initWorkflowSourceRepo(t)
			}
			cfg := globalconfig.Project{ID: "project-one", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
			if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if ref {
				cfg.WorkflowRef = "HEAD"
			}
			write := func(content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				if ref {
					runWorkflowSourceGit(t, root, "add", "WORKFLOW.md", "setup.sh")
					runWorkflowSourceGit(t, root, "commit", "-m", "setup fixture")
				}
			}
			traceTarget := "trace"
			traceFile := filepath.Join(root, "trace")
			cliPathFile := ""
			if ref {
				outDir := t.TempDir()
				traceFile = filepath.Join(outDir, "trace")
				traceTarget = traceFile
				cliPathFile = filepath.Join(outDir, "cli-path")
			}
			script := "printf 'run\\n' >> " + traceTarget + "\nmkdir -p tools\nprintf '#!/bin/sh\\nprintf cli-ready' > tools/setup-cli\nchmod +x tools/setup-cli\n"
			if cliPathFile != "" {
				script += "printf '%s/tools/setup-cli' \"$PWD\" > " + cliPathFile + "\n"
			}
			write(script)
			if ref {
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("exit 9\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			first := NewRunnerSetup("runner-one", nil, logger)
			second := NewRunnerSetup("runner-two", nil, logger)
			assertRuns := func(want int) {
				t.Helper()
				content, err := os.ReadFile(traceFile)
				if err != nil || strings.Count(string(content), "\n") != want {
					t.Fatalf("setup runs = %q, error = %v; want %d", content, err, want)
				}
			}
			var callers sync.WaitGroup
			for range 8 {
				callers.Go(func() {
					if err := first.Prepare(t.Context(), cfg); err != nil {
						t.Error(err)
					}
				})
			}
			callers.Wait()
			assertRuns(8)
			for _, runner := range []*RunnerSetup{first, second} {
				if err := runner.Prepare(t.Context(), cfg); err != nil {
					t.Fatal(err)
				}
				cliPath := filepath.Join(root, "tools", "setup-cli")
				if cliPathFile != "" {
					raw, err := os.ReadFile(cliPathFile)
					if err != nil {
						t.Fatal(err)
					}
					cliPath = strings.TrimSpace(string(raw))
				}
				output, err := exec.CommandContext(t.Context(), cliPath).Output()
				if err != nil || string(output) != "cli-ready" {
					t.Fatalf("next turn CLI = %q, error = %v", output, err)
				}
			}
			assertRuns(10)
			script += "printf 'changed' > version\n"
			write(script)
			for _, runner := range []*RunnerSetup{first, second} {
				for range 2 {
					if err := runner.Prepare(t.Context(), cfg); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertRuns(14)
			first = NewRunnerSetup("runner-one", nil, logger)
			if err := first.Prepare(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			assertRuns(15)
			write("printf 'failure\\n' >> " + traceTarget + "\nexit 7\n")
			for range 2 {
				if err := first.Prepare(t.Context(), cfg); err == nil {
					t.Fatal("failing setup succeeded")
				}
			}
			assertRuns(17)
			if !strings.Contains(logs.String(), `"attribution":"instance"`) || !strings.Contains(logs.String(), `"project_id":"project-one"`) {
				t.Fatalf("missing instance setup report: %s", &logs)
			}
			write(script)
			if err := first.Prepare(t.Context(), cfg); err != nil {
				t.Fatal(err)
			}
			assertRuns(18)
			if ref {
				if matches, err := filepath.Glob(filepath.Join(root, ".git", "detent-runner-setup*.marker")); err != nil || len(matches) > 0 {
					t.Fatalf("stateless setup created a reusable local receipt: %v %v", matches, err)
				}
				for range 2 {
					if err := first.Prepare(t.Context(), cfg); err != nil {
						t.Fatal(err)
					}
				}
				assertRuns(20)
				return
			}
			moved := t.TempDir()
			for _, name := range []string{"WORKFLOW.md", "setup.sh"} {
				content, err := os.ReadFile(filepath.Join(root, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(moved, name), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			relocated := cfg
			relocated.Workdir, relocated.Workflow = moved, filepath.Join(moved, "WORKFLOW.md")
			for range 2 {
				if err := first.Prepare(t.Context(), relocated); err != nil {
					t.Fatal(err)
				}
			}
			if content, err := os.ReadFile(filepath.Join(moved, "trace")); err != nil || string(content) != "run\nrun\n" {
				t.Fatalf("relocated checkout setup runs = %q, error = %v; want one per preparation", content, err)
			}
		})
	}
}

func TestRunnerSetupWithoutLocalStoreRunsEachPreparation(t *testing.T) {

	root := t.TempDir()
	cfg := globalconfig.Project{ID: "example", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
	if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("printf 'run\\n' >> trace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setup := NewRunnerSetup("runner-example", nil, nil)
	for range 2 {
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	trace, err := os.ReadFile(filepath.Join(root, "trace"))
	if err != nil || string(trace) != "run\nrun\n" {
		t.Fatalf("setup runs = %q, error = %v", trace, err)
	}
}

type memoryRunnerSetupStore struct {
	mu     sync.Mutex
	hashes map[string]string
	onGet  func()
}

func (m *memoryRunnerSetupStore) ProjectRunnerSetupHash(_ context.Context, runnerID, projectID string) (string, error) {
	if m.onGet != nil {
		m.onGet()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hashes[runnerID+"\x00"+projectID], nil
}

func (m *memoryRunnerSetupStore) SetProjectRunnerSetupHash(_ context.Context, runnerID, projectID, hash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hashes == nil {
		m.hashes = make(map[string]string)
	}
	m.hashes[runnerID+"\x00"+projectID] = hash
	return nil
}

func TestRunnerSetupSelectedCheckoutAndReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup checkout integration test in -short mode")
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	tests := []struct {
		name string
		mode string
	}{
		{name: "non-checkout workdir inside repo with workflow ref", mode: "workdir_workspaces_ref"},
		{name: "stale dirty bootstrap checkout with workflow ref", mode: "stale_checkout_ref"},
		{name: "stale dirty bootstrap checkout with inherited git worktree override", mode: "stale_checkout_ref_inherited_git_worktree"},
		{name: "matching head with untracked sentinel at install path", mode: "matching_head_untracked_sentinel"},
		{name: "matching head with assume-unchanged manifest edit", mode: "matching_head_assume_unchanged"},
		{name: "matching head with fileMode false and non-executable helper", mode: "matching_head_filemode_false_exec_bit"},
		{name: "clean sparse checkout at matching head with workflow ref", mode: "sparse_checkout_ref"},
		{name: "legacy non-checkout workdir with source_root", mode: "legacy_source_root"},
		{name: "legacy non-checkout workdir via workflow path", mode: "legacy_workflow_path"},
		{name: "legacy non-checkout workdir via nested workflow path", mode: "legacy_nested_workflow_path"},
		{name: "legacy dirty checkout workdir via workflow path", mode: "legacy_workflow_path_dirty_workdir"},
		{name: "legacy dirty linked worktree via workflow path", mode: "legacy_dirty_linked_worktree"},
		{name: "symlinked hook to non-executable sibling in workflow ref", mode: "symlink_hook_ref"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := initWorkflowSourceRepo(t)
			outDir := t.TempDir()
			traceFile := filepath.Join(outDir, "trace")
			manifestOut := filepath.Join(outDir, "manifest")
			gitManifestOut := filepath.Join(outDir, "git-manifest")
			hookEnvOut := filepath.Join(outDir, "hook-env")
			cliPathOut := filepath.Join(outDir, "cli-path")

			writeFile := func(dir, rel, content string) {
				t.Helper()
				full := filepath.Join(dir, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			helperScript := "#!/bin/sh\nset -eu\nif [ ! -f package.json ]; then echo 'MODULE_NOT_FOUND: package.json' >&2; exit 1; fi\ncat package.json > " + manifestOut + "\nmkdir -p tools/bin\nprintf '#!/bin/sh\\nprintf cli-ready' > tools/bin/setup-cli\nchmod +x tools/bin/setup-cli\nprintf '%s/tools/bin/setup-cli' \"$PWD\" > " + cliPathOut + "\nprintf 'run\\n' >> " + traceFile + "\n"
			hookScript := "#!/bin/sh\nset -eu\nif [ ! -f tools/scripts/runner-setup.ts ]; then echo 'MODULE_NOT_FOUND: tools/scripts/runner-setup.ts' >&2; exit 1; fi\nsh tools/scripts/runner-setup.ts\n"

			var cfg globalconfig.Project
			var dirtyFile string
			var dirtyContent string
			var expectedHead string
			expectedHeadRepo := repo

			switch tc.mode {
			case "workdir_workspaces_ref":
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "add setup helper and manifest")

				workspacesDir := filepath.Join(repo, "workspaces")
				if err := os.MkdirAll(filepath.Join(workspacesDir, "active-issue"), 0o700); err != nil {
					t.Fatal(err)
				}
				cfg = globalconfig.Project{
					ID:          "project-workspaces-ref",
					Workdir:     workspacesDir,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

			case "stale_checkout_ref":
				writeFile(repo, "package.json", `{"name":"example","version":"1.0.0"}`)
				runWorkflowSourceGit(t, repo, "add", "package.json")
				runWorkflowSourceGit(t, repo, "commit", "-m", "stale base commit")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "newer setup revision")

				runWorkflowSourceGit(t, repo, "checkout", expectedHead)
				dirtyFile = filepath.Join(repo, "dirty.txt")
				if err := os.WriteFile(dirtyFile, []byte("keep-me\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg = globalconfig.Project{
					ID:          "project-stale-ref",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "refs/heads/newer-setup",
				}

			case "stale_checkout_ref_inherited_git_worktree":
				writeFile(repo, "package.json", `{"name":"example","version":"1.0.0"}`)
				runWorkflowSourceGit(t, repo, "add", "package.json")
				runWorkflowSourceGit(t, repo, "commit", "-m", "stale base commit")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				gitAwareHelper := helperScript + "git show HEAD:package.json > " + gitManifestOut + "\nprintf '%s|%s' \"${DETENT_HOOK_ORDINARY_ENV:-}\" \"${GIT_ASKPASS:-}\" > " + hookEnvOut + "\n"
				writeFile(repo, "tools/scripts/runner-setup.ts", gitAwareHelper)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "newer setup revision")

				runWorkflowSourceGit(t, repo, "checkout", expectedHead)
				dirtyFile = filepath.Join(repo, "package.json")
				dirtyContent = `{"name":"example","version":"9.9.9-dirty"}`
				writeFile(repo, "package.json", dirtyContent)
				t.Setenv("GIT_WORK_TREE", repo)
				t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
				t.Setenv("GIT_INDEX_FILE", filepath.Join(repo, ".git", "index"))
				t.Setenv("DETENT_HOOK_ORDINARY_ENV", "preserved-value")
				t.Setenv("GIT_ASKPASS", "/bin/true")
				cfg = globalconfig.Project{
					ID:          "project-stale-ref-git-work-tree",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "refs/heads/newer-setup",
				}

			case "matching_head_untracked_sentinel":
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "matching head setup revision")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				dirtyFile = filepath.Join(repo, "tools", "bin", "setup-cli")
				dirtyContent = "keep-me\n"
				writeFile(repo, "tools/bin/setup-cli", dirtyContent)
				cfg = globalconfig.Project{
					ID:          "project-matching-head-sentinel",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

			case "matching_head_assume_unchanged":
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "matching head assume-unchanged revision")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "update-index", "--assume-unchanged", "package.json")
				dirtyFile = filepath.Join(repo, "package.json")
				dirtyContent = `{"name":"example","version":"9.9.9-local"}`
				writeFile(repo, "package.json", dirtyContent)
				if status := strings.TrimSpace(runWorkflowSourceGit(t, repo, "status", "--porcelain=v1")); status != "" {
					t.Fatalf("expected empty porcelain status with assume-unchanged edit, status = %q", status)
				}
				cfg = globalconfig.Project{
					ID:          "project-matching-head-assume-unchanged",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

			case "matching_head_filemode_false_exec_bit":
				execHookScript := "#!/bin/sh\nset -eu\n./tools/scripts/runner-setup.ts\n"
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				if err := os.Chmod(filepath.Join(repo, "tools", "scripts", "runner-setup.ts"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(repo, "tools/scripts/runner-setup.sh", execHookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "commit executable helper")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "config", "core.fileMode", "false")
				helperPath := filepath.Join(repo, "tools", "scripts", "runner-setup.ts")
				if err := os.Chmod(helperPath, 0o644); err != nil {
					t.Fatal(err)
				}
				if status := strings.TrimSpace(runWorkflowSourceGit(t, repo, "status", "--porcelain=v1")); status != "" {
					t.Fatalf("expected empty porcelain status with core.fileMode=false, status = %q", status)
				}
				cfg = globalconfig.Project{
					ID:          "project-matching-head-filemode-false",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

			case "sparse_checkout_ref":
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "sparse checkout setup revision")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
				runWorkflowSourceGit(t, repo, "sparse-checkout", "init", "--cone")
				if _, err := os.Stat(filepath.Join(repo, "tools")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected sparse checkout to omit tools directory, stat err = %v", err)
				}
				if status := strings.TrimSpace(runWorkflowSourceGit(t, repo, "status", "--porcelain=v1")); status != "" {
					t.Fatalf("expected clean sparse checkout, status = %q", status)
				}
				cfg = globalconfig.Project{
					ID:          "project-sparse-ref",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

			case "legacy_source_root":
				workspacesDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(workspacesDir, "issue-1"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nworkspace:\n  kind: local_git\n  source_root: "+repo+"\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				cfg = globalconfig.Project{
					ID:       "project-legacy-source-root",
					Workdir:  workspacesDir,
					Workflow: filepath.Join(repo, "WORKFLOW.md"),
				}

			case "legacy_workflow_path":
				workspacesDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(workspacesDir, "issue-1"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFile(workspacesDir, "tools/scripts/runner-setup.sh", "#!/bin/sh\necho 'STALE_WORKDIR_HOOK' >&2\nexit 42\n")
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				cfg = globalconfig.Project{
					ID:       "project-legacy-workflow-path",
					Workdir:  workspacesDir,
					Workflow: filepath.Join(repo, "WORKFLOW.md"),
				}

			case "legacy_nested_workflow_path":
				workspacesDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(workspacesDir, "issue-1"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFile(workspacesDir, "tools/scripts/runner-setup.sh", "#!/bin/sh\necho 'STALE_WORKDIR_HOOK' >&2\nexit 42\n")
				writeFile(repo, "config/WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "config/package.json", `{"name":"example","version":"0.1.0"}`)
				writeFile(repo, "config/tools/scripts/runner-setup.sh", "#!/bin/sh\necho 'STALE_NESTED_HOOK' >&2\nexit 43\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				cfg = globalconfig.Project{
					ID:       "project-legacy-nested-workflow-path",
					Workdir:  workspacesDir,
					Workflow: filepath.Join(repo, "config", "WORKFLOW.md"),
				}

			case "legacy_workflow_path_dirty_workdir":
				dirtyWorkdir := initWorkflowSourceRepo(t)
				writeFile(dirtyWorkdir, "package.json", `{"name":"example","version":"0.0.1"}`)
				writeFile(dirtyWorkdir, "tools/scripts/runner-setup.ts", "#!/bin/sh\necho 'STALE_WORKDIR_HELPER' >&2\nexit 41\n")
				writeFile(dirtyWorkdir, "tools/scripts/runner-setup.sh", "#!/bin/sh\necho 'STALE_WORKDIR_HOOK' >&2\nexit 42\n")
				runWorkflowSourceGit(t, dirtyWorkdir, "add", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, dirtyWorkdir, "commit", "-m", "stale workdir checkout")
				expectedHeadRepo = dirtyWorkdir
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, dirtyWorkdir, "rev-parse", "HEAD"))
				dirtyFile = filepath.Join(dirtyWorkdir, "dirty.txt")
				if err := os.WriteFile(dirtyFile, []byte("keep-me\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				cfg = globalconfig.Project{
					ID:       "project-legacy-workflow-dirty-workdir",
					Workdir:  dirtyWorkdir,
					Workflow: filepath.Join(repo, "WORKFLOW.md"),
				}

			case "legacy_dirty_linked_worktree":
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "committed setup revision")

				linkedWorktree := filepath.Join(t.TempDir(), "active-worktree")
				runWorkflowSourceGit(t, repo, "worktree", "add", "-b", "active-feature", linkedWorktree, "HEAD")
				expectedHeadRepo = linkedWorktree
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, linkedWorktree, "rev-parse", "HEAD"))
				dirtyFile = filepath.Join(linkedWorktree, "tools", "bin", "setup-cli")
				dirtyContent = "keep-me\n"
				writeFile(linkedWorktree, "tools/bin/setup-cli", dirtyContent)
				cfg = globalconfig.Project{
					ID:       "project-legacy-dirty-linked-worktree",
					Workdir:  linkedWorktree,
					Workflow: filepath.Join(linkedWorktree, "WORKFLOW.md"),
				}

			case "symlink_hook_ref":
				writeFile(repo, "package.json", `{"name":"example","version":"1.0.0"}`)
				runWorkflowSourceGit(t, repo, "add", "package.json")
				runWorkflowSourceGit(t, repo, "commit", "-m", "stale base commit")
				expectedHead = strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/impl.sh", helperScript)
				if err := os.Symlink("impl.sh", filepath.Join(repo, "tools", "setup.sh")); err != nil {
					t.Fatal(err)
				}
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/impl.sh", "tools/setup.sh")
				runWorkflowSourceGit(t, repo, "commit", "-m", "symlinked setup revision")

				runWorkflowSourceGit(t, repo, "checkout", expectedHead)
				dirtyFile = filepath.Join(repo, "dirty.txt")
				if err := os.WriteFile(dirtyFile, []byte("keep-me\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg = globalconfig.Project{
					ID:          "project-symlink-ref",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "refs/heads/newer-setup",
				}
			}

			localStore := &memoryRunnerSetupStore{}
			setup := NewRunnerSetup("runner-one", localStore, nil)

			if err := setup.Prepare(t.Context(), cfg); err != nil {
				t.Fatalf("first Prepare failed: %v", err)
			}
			gotManifest, err := os.ReadFile(manifestOut)
			if err != nil || string(gotManifest) != `{"name":"example","version":"2.0.0"}` {
				t.Fatalf("manifest read = %q, err = %v; want version 2.0.0", gotManifest, err)
			}
			if tc.mode == "stale_checkout_ref_inherited_git_worktree" {
				gotGitManifest, err := os.ReadFile(gitManifestOut)
				if err != nil || strings.TrimSpace(string(gotGitManifest)) != `{"name":"example","version":"2.0.0"}` {
					t.Fatalf("git show HEAD:package.json = %q, err = %v; want version 2.0.0", gotGitManifest, err)
				}
				gotHookEnv, err := os.ReadFile(hookEnvOut)
				if err != nil || string(gotHookEnv) != "preserved-value|/bin/true" {
					t.Fatalf("hook preserved env = %q, err = %v; want %q", gotHookEnv, err, "preserved-value|/bin/true")
				}
			}
			gotTrace, err := os.ReadFile(traceFile)
			if err != nil || strings.Count(string(gotTrace), "\n") != 1 {
				t.Fatalf("first setup runs = %q, err = %v; want 1", gotTrace, err)
			}
			cliPathBytes, err := os.ReadFile(cliPathOut)
			if err != nil {
				t.Fatalf("read installed CLI path: %v", err)
			}
			installedCLI := strings.TrimSpace(string(cliPathBytes))
			if out, err := exec.CommandContext(t.Context(), installedCLI).Output(); err != nil || string(out) != "cli-ready" {
				t.Fatalf("checkout-relative CLI after first Prepare = %q, err = %v", out, err)
			}

			if err := setup.Prepare(t.Context(), cfg); err != nil {
				t.Fatalf("second Prepare failed: %v", err)
			}
			gotTrace, err = os.ReadFile(traceFile)
			if err != nil || strings.Count(string(gotTrace), "\n") != 1 {
				t.Fatalf("reused setup runs = %q, err = %v; want 1", gotTrace, err)
			}
			if out, err := exec.CommandContext(t.Context(), installedCLI).Output(); err != nil || string(out) != "cli-ready" {
				t.Fatalf("checkout-relative CLI after cached Prepare = %q, err = %v", out, err)
			}

			if tc.mode == "legacy_nested_workflow_path" {
				if err := os.Remove(filepath.Join(repo, "tools", "scripts", "runner-setup.sh")); err != nil {
					t.Fatal(err)
				}
				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("Prepare succeeded after removing root hook despite stale copies")
				}
				if strings.Contains(err.Error(), "STALE_NESTED_HOOK") || strings.Contains(err.Error(), "STALE_WORKDIR_HOOK") {
					t.Fatalf("missing root hook executed stale copy: %v", err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 1 {
					t.Fatalf("setup runs after removing root hook = %q, err = %v; want 1", gotTrace, err)
				}
			}

			if tc.mode == "symlink_hook_ref" {
				updateDir := filepath.Join(t.TempDir(), "update")
				runWorkflowSourceGit(t, repo, "worktree", "add", updateDir, "newer-setup")
				writeFile(updateDir, "tools/impl.sh", helperScript+"# updated target\n")
				runWorkflowSourceGit(t, updateDir, "add", "tools/impl.sh")
				runWorkflowSourceGit(t, updateDir, "commit", "-m", "update symlink target")
				runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", updateDir)

				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("third Prepare after target update failed: %v", err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 2 {
					t.Fatalf("setup runs after target update = %q, err = %v; want 2", gotTrace, err)
				}
			}

			if tc.mode == "stale_checkout_ref" {
				setupCheckoutDir := filepath.Dir(filepath.Dir(filepath.Dir(installedCLI)))
				if err := os.RemoveAll(setupCheckoutDir); err != nil {
					t.Fatal(err)
				}
				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("Prepare after removed managed setup checkout failed: %v", err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 2 {
					t.Fatalf("setup runs after removed managed setup checkout = %q, err = %v; want 2", gotTrace, err)
				}
				if out, err := exec.CommandContext(t.Context(), installedCLI).Output(); err != nil || string(out) != "cli-ready" {
					t.Fatalf("checkout-relative CLI after managed setup checkout recreation = %q, err = %v", out, err)
				}

				if err := os.RemoveAll(setupCheckoutDir); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(setupCheckoutDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("Prepare after empty replacement managed setup directory failed: %v", err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 3 {
					t.Fatalf("setup runs after empty replacement managed setup directory = %q, err = %v; want 3", gotTrace, err)
				}
				if out, err := exec.CommandContext(t.Context(), installedCLI).Output(); err != nil || string(out) != "cli-ready" {
					t.Fatalf("checkout-relative CLI after empty replacement managed setup directory = %q, err = %v", out, err)
				}

				updateDir := filepath.Join(t.TempDir(), "update-helper")
				runWorkflowSourceGit(t, repo, "worktree", "add", updateDir, "newer-setup")
				writeFile(updateDir, "package.json", `{"name":"example","version":"3.0.0"}`)
				writeFile(updateDir, "tools/scripts/runner-setup.ts", helperScript+"# updated helper\n")
				runWorkflowSourceGit(t, updateDir, "add", "package.json", "tools/scripts/runner-setup.ts")
				runWorkflowSourceGit(t, updateDir, "commit", "-m", "update helper and manifest with unchanged hook")
				runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", updateDir)

				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("Prepare after ref advance with unchanged hook failed: %v", err)
				}
				gotManifest, err = os.ReadFile(manifestOut)
				if err != nil || string(gotManifest) != `{"name":"example","version":"3.0.0"}` {
					t.Fatalf("manifest after ref advance = %q, err = %v; want version 3.0.0", gotManifest, err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 4 {
					t.Fatalf("setup runs after ref advance = %q, err = %v; want 4", gotTrace, err)
				}
				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("cached Prepare after ref advance failed: %v", err)
				}
				gotTrace, err = os.ReadFile(traceFile)
				if err != nil || strings.Count(string(gotTrace), "\n") != 4 {
					t.Fatalf("reused setup runs after ref advance = %q, err = %v; want 4", gotTrace, err)
				}
			}

			if expectedHead != "" {
				actualHead := strings.TrimSpace(runWorkflowSourceGit(t, expectedHeadRepo, "rev-parse", "HEAD"))
				if actualHead != expectedHead {
					t.Fatalf("stale checkout HEAD mutated: got %s, want %s", actualHead, expectedHead)
				}
				if dirtyFile != "" {
					wantDirty := dirtyContent
					if wantDirty == "" {
						wantDirty = "keep-me\n"
					}
					if dirty, err := os.ReadFile(dirtyFile); err != nil || string(dirty) != wantDirty {
						t.Fatalf("dirty file in stale checkout was modified: %q, want %q, err = %v", dirty, wantDirty, err)
					}
				}
				if tc.mode == "matching_head_filemode_false_exec_bit" {
					helperInfo, statErr := os.Stat(filepath.Join(repo, "tools", "scripts", "runner-setup.ts"))
					if statErr != nil {
						t.Fatalf("stat bootstrap helper: %v", statErr)
					}
					if helperInfo.Mode().Perm()&0o111 != 0 {
						t.Fatalf("bootstrap helper execute bit was mutated: mode = %o, want non-executable", helperInfo.Mode().Perm())
					}
				}
				if tc.mode == "sparse_checkout_ref" {
					if _, err := os.Stat(filepath.Join(repo, "tools")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("sparse checkout was materialized: tools stat err = %v", err)
					}
					if sparse := strings.TrimSpace(runWorkflowSourceGit(t, repo, "config", "--bool", "--get", "core.sparseCheckout")); sparse != "true" {
						t.Fatalf("sparse checkout config changed: got %q, want true", sparse)
					}
				}
				if cfg.WorkflowRef != "" {
					worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain")
					if count := strings.Count(worktrees, "detent-runner-setup-"); count != 1 {
						t.Fatalf("expected exactly 1 managed setup worktree, got %d:\n%s", count, worktrees)
					}
				}
			}
		})
	}

	t.Run("legacy dirty linked worktree rejects untracked hook", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json")
		runWorkflowSourceGit(t, repo, "commit", "-m", "workflow without committed setup hook")

		linkedWorktree := filepath.Join(t.TempDir(), "active-worktree")
		runWorkflowSourceGit(t, repo, "worktree", "add", "-b", "active-feature", linkedWorktree, "HEAD")
		expectedHead := strings.TrimSpace(runWorkflowSourceGit(t, linkedWorktree, "rev-parse", "HEAD"))

		sentinelPath := filepath.Join(linkedWorktree, "tools", "bin", "setup-cli")
		const sentinelContent = "keep-me\n"
		writeFile(linkedWorktree, "tools/bin/setup-cli", sentinelContent)
		writeFile(linkedWorktree, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nprintf 'overwritten\\n' > tools/bin/setup-cli\n")

		cfg := globalconfig.Project{
			ID:       "project-legacy-dirty-linked-untracked-hook",
			Workdir:  linkedWorktree,
			Workflow: filepath.Join(linkedWorktree, "WORKFLOW.md"),
		}
		localStore := &memoryRunnerSetupStore{}
		setup := NewRunnerSetup("runner-one", localStore, nil)
		if err := setup.Prepare(t.Context(), cfg); err == nil {
			t.Fatal("Prepare succeeded by executing untracked hook in dirty linked worktree")
		}
		gotSentinel, err := os.ReadFile(sentinelPath)
		if err != nil || string(gotSentinel) != sentinelContent {
			t.Fatalf("dirty sentinel in linked worktree was modified: %q, want %q, err = %v", gotSentinel, sentinelContent, err)
		}
		if actualHead := strings.TrimSpace(runWorkflowSourceGit(t, linkedWorktree, "rev-parse", "HEAD")); actualHead != expectedHead {
			t.Fatalf("linked worktree HEAD mutated: got %s, want %s", actualHead, expectedHead)
		}

		runWorkflowSourceGit(t, linkedWorktree, "checkout", "--orphan", "unborn-feature")
		if err := setup.Prepare(t.Context(), cfg); err == nil {
			t.Fatal("Prepare succeeded by executing untracked hook in dirty linked worktree on unborn branch")
		}
		gotSentinel, err = os.ReadFile(sentinelPath)
		if err != nil || string(gotSentinel) != sentinelContent {
			t.Fatalf("dirty sentinel in unborn linked worktree was modified: %q, want %q, err = %v", gotSentinel, sentinelContent, err)
		}
		if recordedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", cfg.ID); hashErr != nil || recordedHash != "" {
			t.Fatalf("setup hash recorded for unborn linked worktree: %q (err=%v)", recordedHash, hashErr)
		}

		if err := os.RemoveAll(repo); err != nil {
			t.Fatal(err)
		}
		if err := setup.Prepare(t.Context(), cfg); err == nil {
			t.Fatal("Prepare succeeded by executing local hook in dirty linked worktree with unavailable git directory")
		}
		gotSentinel, err = os.ReadFile(sentinelPath)
		if err != nil || string(gotSentinel) != sentinelContent {
			t.Fatalf("dirty sentinel in linked worktree with unavailable git directory was modified: %q, want %q, err = %v", gotSentinel, sentinelContent, err)
		}
		if recordedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", cfg.ID); hashErr != nil || recordedHash != "" {
			t.Fatalf("setup hash recorded for linked worktree with unavailable git directory: %q (err=%v)", recordedHash, hashErr)
		}

		outsideWorkdir := t.TempDir()
		writeFile(linkedWorktree, "config/WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(linkedWorktree, "config/tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nprintf 'overwritten\\n' > ../tools/bin/setup-cli\n")
		nestedCfg := globalconfig.Project{
			ID:       "project-legacy-dirty-linked-nested-unavailable-git",
			Workdir:  outsideWorkdir,
			Workflow: filepath.Join(linkedWorktree, "config", "WORKFLOW.md"),
		}
		if err := setup.Prepare(t.Context(), nestedCfg); err == nil {
			t.Fatal("Prepare succeeded by executing untracked hook in nested workflow of dirty linked worktree with unavailable git directory")
		}
		gotSentinel, err = os.ReadFile(sentinelPath)
		if err != nil || string(gotSentinel) != sentinelContent {
			t.Fatalf("dirty sentinel in nested linked worktree with unavailable git directory was modified: %q, want %q, err = %v", gotSentinel, sentinelContent, err)
		}
		if recordedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", nestedCfg.ID); hashErr != nil || recordedHash != "" {
			t.Fatalf("setup hash recorded for nested linked worktree with unavailable git directory: %q (err=%v)", recordedHash, hashErr)
		}
	})

	t.Run("legacy unreadable existing commit rejects local fallback", func(t *testing.T) {
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		repo := initWorkflowSourceRepo(t)
		sentinel := filepath.Join(t.TempDir(), "unreadable-commit-ran")
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nprintf 'ran\\n' > "+sentinel+"\n")
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "tools/scripts/runner-setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "commit hook")
		headSHA := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
		objPath := filepath.Join(repo, ".git", "objects", headSHA[:2], headSHA[2:])
		if err := os.Remove(objPath); err != nil {
			t.Fatalf("remove commit object %s: %v", objPath, err)
		}

		cfg := globalconfig.Project{
			ID:       "project-legacy-unreadable-commit",
			Workdir:  repo,
			Workflow: filepath.Join(repo, "WORKFLOW.md"),
		}
		setup := NewRunnerSetup("runner-one", &memoryRunnerSetupStore{}, nil)
		if err := setup.Prepare(t.Context(), cfg); err == nil {
			t.Fatal("Prepare succeeded despite unreadable existing commit object")
		}
		if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("hook wrote sentinel despite unreadable commit (stat err = %v)", statErr)
		}

		unbornRepo := t.TempDir()
		runWorkflowSourceGit(t, unbornRepo, "init")
		unbornSentinel := filepath.Join(t.TempDir(), "unborn-branch-ran")
		writeFile(unbornRepo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(unbornRepo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nprintf 'unborn\\n' > "+unbornSentinel+"\n")
		unbornCfg := globalconfig.Project{
			ID:       "project-legacy-unborn-branch",
			Workdir:  unbornRepo,
			Workflow: filepath.Join(unbornRepo, "WORKFLOW.md"),
		}
		if err := setup.Prepare(t.Context(), unbornCfg); err != nil {
			t.Fatalf("Prepare on confirmed unborn branch failed: %v", err)
		}
		if got, readErr := os.ReadFile(unbornSentinel); readErr != nil || string(got) != "unborn\n" {
			t.Fatalf("unborn branch sentinel = %q, err = %v; want %q", got, readErr, "unborn\n")
		}
	})

	t.Run("legacy hook inside initialized submodule uses pinned commit", func(t *testing.T) {
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		subRepo := initWorkflowSourceRepo(t)
		committedSentinel := filepath.Join(t.TempDir(), "submodule-hook-committed")
		writeFile(subRepo, "setup.sh", "#!/bin/sh\nset -eu\nprintf 'pinned-submodule-hook\\n' >> "+committedSentinel+"\n")
		runWorkflowSourceGit(t, subRepo, "add", "setup.sh")
		runWorkflowSourceGit(t, subRepo, "commit", "-m", "add submodule setup hook")

		repo := initWorkflowSourceRepo(t)
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/setup.sh\n  shell: sh\n---\nRun work.\n")
		runWorkflowSourceGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "tools")
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", ".gitmodules", "tools")
		runWorkflowSourceGit(t, repo, "commit", "-m", "commit legacy hook inside submodule")

		dirtySentinel := filepath.Join(t.TempDir(), "submodule-hook-dirty")
		dirtyContent := "#!/bin/sh\nset -eu\nprintf 'dirty-submodule-hook\\n' >> " + dirtySentinel + "\n"
		writeFile(repo, "tools/setup.sh", dirtyContent)

		cfg := globalconfig.Project{
			ID:       "project-legacy-submodule-hook",
			Workdir:  repo,
			Workflow: filepath.Join(repo, "WORKFLOW.md"),
		}
		setup := NewRunnerSetup("runner-one", &memoryRunnerSetupStore{}, nil)
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare with legacy submodule hook failed: %v", err)
		}
		if got, readErr := os.ReadFile(committedSentinel); readErr != nil || string(got) != "pinned-submodule-hook\n" {
			t.Fatalf("committed submodule hook output = %q, err = %v; want %q", got, readErr, "pinned-submodule-hook\n")
		}
		if _, statErr := os.Stat(dirtySentinel); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dirty bootstrap submodule hook executed (stat err = %v)", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(repo, "tools", "setup.sh")); readErr != nil || string(got) != dirtyContent {
			t.Fatalf("dirty bootstrap submodule hook was modified: %q, err = %v; want %q", got, readErr, dirtyContent)
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("second Prepare with legacy submodule hook failed: %v", err)
		}
		if got, readErr := os.ReadFile(committedSentinel); readErr != nil || strings.Count(string(got), "\n") != 1 {
			t.Fatalf("submodule hook ran more than once on reuse: %q, err = %v", got, readErr)
		}
	})

	t.Run("matching head with ignored local helper absent from commit", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		writeFile(repo, ".gitignore", "dist/\n")
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
		writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nif [ ! -f dist/setup.js ]; then echo 'MODULE_NOT_FOUND: dist/setup.js' >&2; exit 1; fi\nsh dist/setup.js\n")
		runWorkflowSourceGit(t, repo, "add", ".gitignore", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "commit hook without ignored dist helper")
		expectedHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

		ignoredHelper := filepath.Join(repo, "dist", "setup.js")
		ignoredContent := "#!/bin/sh\necho local-ignored-helper\n"
		writeFile(repo, "dist/setup.js", ignoredContent)
		if status := strings.TrimSpace(runWorkflowSourceGit(t, repo, "status", "--porcelain=v1")); status != "" {
			t.Fatalf("expected empty porcelain status with ignored helper, status = %q", status)
		}

		cfg := globalconfig.Project{
			ID:          "project-matching-head-ignored-helper",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "HEAD",
		}
		localStore := &memoryRunnerSetupStore{}
		setup := NewRunnerSetup("runner-one", localStore, nil)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected Prepare to fail when dist/setup.js is absent from selected commit")
		}
		if !strings.Contains(err.Error(), "MODULE_NOT_FOUND: dist/setup.js") {
			t.Fatalf("error missing expected helper diagnostic: %v", err)
		}
		if actualHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD")); actualHead != expectedHead {
			t.Fatalf("checkout HEAD mutated: got %s, want %s", actualHead, expectedHead)
		}
		if got, readErr := os.ReadFile(ignoredHelper); readErr != nil || string(got) != ignoredContent {
			t.Fatalf("ignored local helper was modified: %q, want %q, err = %v", got, ignoredContent, readErr)
		}
	})

	t.Run("matching head with submodule helper", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			deinit bool
		}{
			{name: "ignored dirty submodule helper"},
			{name: "deinitialized submodule helper", deinit: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				subRepo := initWorkflowSourceRepo(t)
				writeFile := func(dir, rel, content string) {
					t.Helper()
					full := filepath.Join(dir, rel)
					if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				committedSentinel := filepath.Join(t.TempDir(), "committed-submodule-ran")
				subManifestSentinel := filepath.Join(t.TempDir(), "submodule-git-manifest")
				subHeadSentinel := filepath.Join(t.TempDir(), "submodule-git-head")
				subManifest := `{"name":"sub-example","version":"1.0.0"}`
				writeFile(subRepo, "package.json", subManifest)
				writeFile(subRepo, "helper.sh", "#!/bin/sh\nprintf 'committed-submodule-ran\\n' >> "+committedSentinel+"\n")
				runWorkflowSourceGit(t, subRepo, "add", "package.json", "helper.sh")
				runWorkflowSourceGit(t, subRepo, "commit", "-m", "add submodule helper")
				expectedSubHead := strings.TrimSpace(runWorkflowSourceGit(t, subRepo, "rev-parse", "HEAD"))

				repo := initWorkflowSourceRepo(t)
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nif [ ! -f sub/helper.sh ]; then echo 'MODULE_NOT_FOUND: sub/helper.sh' >&2; exit 1; fi\ngit -C sub show HEAD:package.json > "+subManifestSentinel+"\ngit -C sub rev-parse HEAD > "+subHeadSentinel+"\nsh sub/helper.sh\n")
				runWorkflowSourceGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "sub")
				if !tc.deinit {
					runWorkflowSourceGit(t, repo, "config", "submodule.sub.ignore", "all")
				}
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.sh", ".gitmodules", "sub")
				runWorkflowSourceGit(t, repo, "commit", "-m", "commit hook with local submodule")
				expectedHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				subHelper := filepath.Join(repo, "sub", "helper.sh")
				editedSentinel := filepath.Join(t.TempDir(), "edited-submodule-ran")
				editedContent := "#!/bin/sh\nprintf 'edited-submodule-ran\\n' >> " + editedSentinel + "\n"
				if tc.deinit {
					runWorkflowSourceGit(t, repo, "submodule", "deinit", "-f", "sub")
					if _, statErr := os.Stat(filepath.Join(repo, "sub", ".git")); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("expected deinitialized submodule to omit .git, stat err = %v", statErr)
					}
					if _, statErr := os.Stat(subHelper); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("expected deinitialized submodule to omit helper.sh, stat err = %v", statErr)
					}
				} else {
					writeFile(repo, "sub/helper.sh", editedContent)
				}
				if status := strings.TrimSpace(runWorkflowSourceGit(t, repo, "status", "--porcelain=v1")); status != "" {
					t.Fatalf("expected empty porcelain status, status = %q", status)
				}

				cfg := globalconfig.Project{
					ID:          "project-matching-head-submodule-" + strings.ReplaceAll(tc.name, " ", "-"),
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}
				localStore := &memoryRunnerSetupStore{}
				setup := NewRunnerSetup("runner-one", localStore, nil)

				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("Prepare() error = %v", err)
				}
				if got, readErr := os.ReadFile(committedSentinel); readErr != nil || string(got) != "committed-submodule-ran\n" {
					t.Fatalf("committed submodule helper output = %q, want %q, err = %v", got, "committed-submodule-ran\n", readErr)
				}
				if got, readErr := os.ReadFile(subManifestSentinel); readErr != nil || string(got) != subManifest {
					t.Fatalf("submodule git HEAD:package.json = %q, want %q, err = %v", got, subManifest, readErr)
				}
				if got, readErr := os.ReadFile(subHeadSentinel); readErr != nil || strings.TrimSpace(string(got)) != expectedSubHead {
					t.Fatalf("submodule git HEAD = %q, want %q, err = %v", strings.TrimSpace(string(got)), expectedSubHead, readErr)
				}
				if actualHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD")); actualHead != expectedHead {
					t.Fatalf("checkout HEAD mutated: got %s, want %s", actualHead, expectedHead)
				}
				if tc.deinit {
					if _, statErr := os.Stat(filepath.Join(repo, "sub", ".git")); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("deinitialized submodule was reinitialized (.git stat err = %v)", statErr)
					}
					if _, statErr := os.Stat(subHelper); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("deinitialized submodule checkout was populated (helper stat err = %v)", statErr)
					}
				} else {
					if _, statErr := os.Stat(editedSentinel); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("locally edited submodule helper was executed (sentinel stat err = %v)", statErr)
					}
					if got, readErr := os.ReadFile(subHelper); readErr != nil || string(got) != editedContent {
						t.Fatalf("edited submodule helper was modified: %q, want %q, err = %v", got, editedContent, readErr)
					}
				}
			})
		}
	})

	t.Run("unavailable submodule commit", func(t *testing.T) {
		secretToken := "ghp_" + strings.Repeat("1234567890abcdef", 2) + "1234"
		secretSubPath := "deps/bearer_" + secretToken + "_secret42/sub"
		cases := []struct {
			name      string
			subPath   string
			hookPath  string
			wantPath  string
			forbidden []string
		}{
			{
				name:     "safe submodule path",
				subPath:  "sub",
				hookPath: "tools/scripts/runner-setup.sh",
				wantPath: `"sub"`,
			},
			{
				name:      "credential-shaped submodule path",
				subPath:   secretSubPath,
				hookPath:  "tools/scripts/runner-setup.sh",
				wantPath:  `"[redacted]"`,
				forbidden: []string{secretToken, "secret42", secretSubPath},
			},
			{
				name:      "hook inside credential-shaped unavailable submodule",
				subPath:   secretSubPath,
				hookPath:  secretSubPath + "/runner-setup.sh",
				wantPath:  `"[redacted]"`,
				forbidden: []string{secretToken, "secret42", secretSubPath},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				subRepo := initWorkflowSourceRepo(t)
				writeFile := func(dir, rel, content string) {
					t.Helper()
					full := filepath.Join(dir, rel)
					if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				hookSentinel := filepath.Join(t.TempDir(), "hook-ran")
				writeFile(subRepo, "helper.sh", "#!/bin/sh\nprintf 'v1\\n'\n")
				writeFile(subRepo, "runner-setup.sh", "#!/bin/sh\nset -eu\nprintf 'hook-ran\\n' >> "+hookSentinel+"\n")
				runWorkflowSourceGit(t, subRepo, "add", "helper.sh", "runner-setup.sh")
				runWorkflowSourceGit(t, subRepo, "commit", "-m", "initial submodule helper")

				repo := initWorkflowSourceRepo(t)
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: "+tc.hookPath+"\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nif [ -f "+tc.subPath+"/helper.sh ]; then sh "+tc.subPath+"/helper.sh; fi\nprintf 'hook-ran\\n' >> "+hookSentinel+"\n")
				runWorkflowSourceGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, tc.subPath)
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "tools/scripts/runner-setup.sh", ".gitmodules", tc.subPath)
				runWorkflowSourceGit(t, repo, "commit", "-m", "commit initial submodule")
				baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				writeFile(subRepo, "helper.sh", "#!/bin/sh\nprintf 'v2\\n'\n")
				runWorkflowSourceGit(t, subRepo, "add", "helper.sh")
				runWorkflowSourceGit(t, subRepo, "commit", "-m", "advance submodule helper")
				missingSubOID := strings.TrimSpace(runWorkflowSourceGit(t, subRepo, "rev-parse", "HEAD"))

				runWorkflowSourceGit(t, repo, "checkout", "-b", "selected-missing-sub")
				runWorkflowSourceGit(t, repo, "update-index", "--cacheinfo", "160000,"+missingSubOID+","+tc.subPath)
				runWorkflowSourceGit(t, repo, "commit", "-m", "advance submodule gitlink to unfetched commit")
				runWorkflowSourceGit(t, repo, "checkout", baseHead)

				cfg := globalconfig.Project{
					ID:          "project-unavailable-submodule-commit",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "selected-missing-sub",
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				localStore := &memoryRunnerSetupStore{}
				setup := NewRunnerSetup("runner-one", localStore, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("Prepare() succeeded despite unavailable selected submodule commit")
				}
				msg := err.Error()
				logText := logs.String()
				var logEntry struct {
					Attribution string `json:"attribution"`
					Error       string `json:"error"`
				}
				if unmarshalErr := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &logEntry); unmarshalErr != nil {
					t.Fatalf("parse instance log JSON %q: %v", logText, unmarshalErr)
				}
				if logEntry.Attribution != "instance" {
					t.Fatalf("instance log attribution = %q, want %q", logEntry.Attribution, "instance")
				}
				for _, want := range []string{tc.wantPath, "unavailable in local repository", missingSubOID} {
					if !strings.Contains(msg, want) {
						t.Fatalf("Prepare() error = %q, want %q", msg, want)
					}
					if !strings.Contains(logEntry.Error, want) {
						t.Fatalf("instance log error = %q, want %q", logEntry.Error, want)
					}
				}
				for _, forbidden := range tc.forbidden {
					if strings.Contains(msg, forbidden) {
						t.Fatalf("Prepare() error leaked %q: %q", forbidden, msg)
					}
					if strings.Contains(logText, forbidden) {
						t.Fatalf("instance log leaked %q: %s", forbidden, logText)
					}
				}
				if _, statErr := os.Stat(hookSentinel); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("hook executed despite unavailable submodule commit (stat err = %v)", statErr)
				}
				if recordedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", cfg.ID); hashErr != nil || recordedHash != "" {
					t.Fatalf("setup hash recorded despite unavailable submodule commit: %q (err=%v)", recordedHash, hashErr)
				}
			})
		}
	})

	t.Run("non-recursive clone with top-level helper and unrelated uninitialized gitlink", func(t *testing.T) {
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		unrelatedSubRepo := initWorkflowSourceRepo(t)
		writeFile(unrelatedSubRepo, "unused.txt", "unused\n")
		runWorkflowSourceGit(t, unrelatedSubRepo, "add", "unused.txt")
		runWorkflowSourceGit(t, unrelatedSubRepo, "commit", "-m", "commit unrelated submodule")

		originRepo := initWorkflowSourceRepo(t)
		sentinel := filepath.Join(t.TempDir(), "top-level-helper-ran")
		writeFile(originRepo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(originRepo, "package.json", `{"name":"example","version":"3.0.0"}`)
		writeFile(originRepo, "tools/scripts/helper.sh", "#!/bin/sh\nset -eu\ncat package.json >> "+sentinel+"\nprintf '\\n' >> "+sentinel+"\n")
		writeFile(originRepo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nsh tools/scripts/helper.sh\n")
		runWorkflowSourceGit(t, originRepo, "-c", "protocol.file.allow=always", "submodule", "add", unrelatedSubRepo, "vendor/unrelated")
		runWorkflowSourceGit(t, originRepo, "add", "WORKFLOW.md", "package.json", "tools/scripts/helper.sh", "tools/scripts/runner-setup.sh", ".gitmodules", "vendor/unrelated")
		runWorkflowSourceGit(t, originRepo, "commit", "-m", "commit top-level hook and unrelated submodule")

		cloneParent := t.TempDir()
		cloneDir := filepath.Join(cloneParent, "non-recursive-clone")
		runWorkflowSourceGit(t, cloneParent, "clone", originRepo, cloneDir)

		if _, statErr := os.Stat(filepath.Join(cloneDir, ".git", "modules")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected non-recursive clone to have no .git/modules, stat err = %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(cloneDir, "vendor", "unrelated", ".git")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected unrelated gitlink to be uninitialized, stat err = %v", statErr)
		}

		cfg := globalconfig.Project{
			ID:          "project-uninitialized-gitlink",
			Workdir:     cloneDir,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "HEAD",
		}
		localStore := &memoryRunnerSetupStore{}
		setup := NewRunnerSetup("runner-one", localStore, nil)

		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() error = %v", err)
		}
		wantOutput := `{"name":"example","version":"3.0.0"}` + "\n"
		if got, readErr := os.ReadFile(sentinel); readErr != nil || string(got) != wantOutput {
			t.Fatalf("top-level helper output = %q, err = %v; want %q", got, readErr, wantOutput)
		}
		if _, statErr := os.Stat(filepath.Join(cloneDir, "vendor", "unrelated", ".git")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("uninitialized gitlink was unexpectedly initialized (stat err = %v)", statErr)
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("second Prepare() error = %v", err)
		}
		if got, readErr := os.ReadFile(sentinel); readErr != nil || string(got) != wantOutput {
			t.Fatalf("hook ran again on unchanged reuse: output = %q, err = %v", got, readErr)
		}
	})

	t.Run("workdir below checkout root with embedded submodule gitdir", func(t *testing.T) {
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		subRepo := initWorkflowSourceRepo(t)
		sentinel := filepath.Join(t.TempDir(), "embedded-submodule-helper-ran")
		writeFile(subRepo, "helper.sh", "#!/bin/sh\nset -eu\ncat package.json >> "+sentinel+"\nprintf '\\n' >> "+sentinel+"\n")
		runWorkflowSourceGit(t, subRepo, "add", "helper.sh")
		runWorkflowSourceGit(t, subRepo, "commit", "-m", "commit embedded submodule helper")

		repo := initWorkflowSourceRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, "vendor"), 0o700); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "clone", subRepo, filepath.Join(repo, "vendor", "helper"))
		subGitInfo, statErr := os.Stat(filepath.Join(repo, "vendor", "helper", ".git"))
		if statErr != nil || !subGitInfo.IsDir() {
			t.Fatalf("expected embedded submodule .git directory, info=%v err=%v", subGitInfo, statErr)
		}
		if _, modErr := os.Stat(filepath.Join(repo, ".git", "modules")); !errors.Is(modErr, os.ErrNotExist) {
			t.Fatalf("expected no .git/modules entry in superproject, stat err = %v", modErr)
		}

		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "package.json", `{"name":"example","version":"4.0.0"}`)
		writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nsh vendor/helper/helper.sh\n")
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.sh", "vendor/helper")
		runWorkflowSourceGit(t, repo, "commit", "-m", "commit hook using embedded submodule helper")

		workspacesDir := filepath.Join(repo, "workspaces")
		if err := os.MkdirAll(filepath.Join(workspacesDir, "active-issue"), 0o700); err != nil {
			t.Fatal(err)
		}

		cfg := globalconfig.Project{
			ID:          "project-subdir-workdir-embedded-submodule",
			Workdir:     workspacesDir,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "HEAD",
		}
		localStore := &memoryRunnerSetupStore{}
		setup := NewRunnerSetup("runner-one", localStore, nil)

		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() error = %v", err)
		}
		wantOutput := `{"name":"example","version":"4.0.0"}` + "\n"
		if got, readErr := os.ReadFile(sentinel); readErr != nil || string(got) != wantOutput {
			t.Fatalf("embedded submodule helper output = %q, err = %v; want %q", got, readErr, wantOutput)
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("second Prepare() error = %v", err)
		}
		if got, readErr := os.ReadFile(sentinel); readErr != nil || string(got) != wantOutput {
			t.Fatalf("hook ran again on unchanged reuse: output = %q, err = %v", got, readErr)
		}
	})

	t.Run("deeply nested locally available submodules", func(t *testing.T) {
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		const nestedLevels = 9
		childRepo := initWorkflowSourceRepo(t)
		writeFile(childRepo, "required.txt", "deep-required-content\n")
		runWorkflowSourceGit(t, childRepo, "add", "required.txt")
		runWorkflowSourceGit(t, childRepo, "commit", "-m", "commit leaf submodule file")

		for level := nestedLevels - 1; level >= 1; level-- {
			parentRepo := initWorkflowSourceRepo(t)
			runWorkflowSourceGit(t, parentRepo, "-c", "protocol.file.allow=always", "submodule", "add", childRepo, "sub")
			runWorkflowSourceGit(t, parentRepo, "add", ".gitmodules", "sub")
			runWorkflowSourceGit(t, parentRepo, "commit", "-m", "add nested submodule")
			childRepo = parentRepo
		}

		repo := initWorkflowSourceRepo(t)
		hookSentinel := filepath.Join(t.TempDir(), "hook-ran")
		writeFile(repo, "base.txt", "base\n")
		runWorkflowSourceGit(t, repo, "add", "base.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

		leafPath := strings.Repeat("sub/", nestedLevels) + "required.txt"
		runWorkflowSourceGit(t, repo, "checkout", "-b", "deep-submodules")
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "tools/scripts/runner-setup.sh", "#!/bin/sh\nset -eu\nleaf=$(cat "+leafPath+")\n[ \"$leaf\" = \"deep-required-content\" ]\nprintf 'hook-ran\\n' >> "+hookSentinel+"\n")
		runWorkflowSourceGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", childRepo, "sub")
		runWorkflowSourceGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "tools/scripts/runner-setup.sh", ".gitmodules", "sub")
		runWorkflowSourceGit(t, repo, "commit", "-m", "commit deeply nested locally available submodules")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		cfg := globalconfig.Project{
			ID:          "project-deep-submodule-nesting",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "deep-submodules",
		}
		localStore := &memoryRunnerSetupStore{}
		setup := NewRunnerSetup("runner-one", localStore, nil)

		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() first run failed: %v", err)
		}
		sentinelData, err := os.ReadFile(hookSentinel)
		if err != nil {
			t.Fatalf("read hook sentinel: %v", err)
		}
		if string(sentinelData) != "hook-ran\n" {
			t.Fatalf("hook sentinel after first run = %q, want %q", string(sentinelData), "hook-ran\n")
		}
		recordedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", cfg.ID)
		if hashErr != nil || recordedHash == "" {
			t.Fatalf("recorded setup hash = %q (err=%v), want non-empty hash", recordedHash, hashErr)
		}

		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() second run failed: %v", err)
		}
		sentinelData, err = os.ReadFile(hookSentinel)
		if err != nil {
			t.Fatalf("read hook sentinel after reuse: %v", err)
		}
		if string(sentinelData) != "hook-ran\n" {
			t.Fatalf("hook sentinel after reuse = %q, want single execution %q", string(sentinelData), "hook-ran\n")
		}
		reusedHash, hashErr := localStore.ProjectRunnerSetupHash(t.Context(), "runner-one", cfg.ID)
		if hashErr != nil || reusedHash != recordedHash {
			t.Fatalf("reused setup hash = %q (err=%v), want %q", reusedHash, hashErr, recordedHash)
		}
	})

	t.Run("cleanup failure preserves unrelated worktree registration", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "base.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
		runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
		if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("#!/bin/sh\nrm -f .git\nexit 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "setup script breaks worktree gitfile and fails")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		unrelatedBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		unrelatedDir := filepath.Join(unrelatedBase, "unrelated-worktree")
		runWorkflowSourceGit(t, repo, "worktree", "add", "--detach", unrelatedDir, "HEAD")
		offlineDir := unrelatedDir + ".offline"
		if err := os.Rename(unrelatedDir, offlineDir); err != nil {
			t.Fatal(err)
		}

		setup := NewRunnerSetup("runner-cleanup", nil, nil)
		cfg := globalconfig.Project{
			ID:          "project-cleanup-failure",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "refs/heads/newer-setup",
		}
		if err := setup.Prepare(t.Context(), cfg); err == nil {
			t.Fatal("expected failing setup to return error")
		}

		worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain")
		if strings.Contains(worktrees, "detent-runner-setup-") {
			t.Fatalf("managed setup worktree leaked after failed setup cleanup:\n%s", worktrees)
		}
		if !strings.Contains(worktrees, "worktree "+unrelatedDir) {
			t.Fatalf("unrelated worktree registration was pruned during cleanup failure:\n%s", worktrees)
		}
		if err := os.Rename(offlineDir, unrelatedDir); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", unrelatedDir)
	})

	t.Run("stale copied gitfile in managed checkout preserves unrelated active worktree registration", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "base.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
		runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
		if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("#!/bin/sh\necho ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "newer setup revision")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		activeBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		activeDir := filepath.Join(activeBase, "active-worktree")
		runWorkflowSourceGit(t, repo, "worktree", "add", "--detach", activeDir, "HEAD")
		activeGitFile, err := os.ReadFile(filepath.Join(activeDir, ".git"))
		if err != nil {
			t.Fatal(err)
		}

		commonDir, err := runnerSetupGitCommonDir(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		managedDir := runnerSetupManagedWorktreeDir(commonDir, "runner-copied-gitfile", "project-copied-gitfile")
		if err := os.MkdirAll(managedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(managedDir, ".git"), activeGitFile, 0o600); err != nil {
			t.Fatal(err)
		}

		setup := NewRunnerSetup("runner-copied-gitfile", nil, nil)
		cfg := globalconfig.Project{
			ID:          "project-copied-gitfile",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "refs/heads/newer-setup",
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() error = %v", err)
		}

		worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain")
		if !strings.Contains(worktrees, "worktree "+activeDir) {
			t.Fatalf("active worktree registration was deleted during managed checkout cleanup:\n%s", worktrees)
		}
		if gotHead := strings.TrimSpace(runWorkflowSourceGit(t, activeDir, "rev-parse", "HEAD")); gotHead != baseHead {
			t.Fatalf("active worktree HEAD = %q, want %q", gotHead, baseHead)
		}
		runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", activeDir)
	})

	t.Run("cleanup does not delete linked worktree targeted by managed path symlink", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "base.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
		runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
		if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("#!/bin/sh\necho ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "newer setup revision")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		activeBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		activeDir := filepath.Join(activeBase, "active-worktree")
		runWorkflowSourceGit(t, repo, "worktree", "add", "--detach", activeDir, "HEAD")
		activeSentinel := filepath.Join(activeDir, "dirty-active.txt")
		if err := os.WriteFile(activeSentinel, []byte("keep-active\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		commonDir, err := runnerSetupGitCommonDir(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		managedDir := runnerSetupManagedWorktreeDir(commonDir, "runner-symlink-target", "project-symlink-target")
		if err := os.Symlink(activeDir, managedDir); err != nil {
			t.Fatal(err)
		}

		setup := NewRunnerSetup("runner-symlink-target", nil, nil)
		cfg := globalconfig.Project{
			ID:          "project-symlink-target",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "refs/heads/newer-setup",
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("Prepare() error = %v", err)
		}

		worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain")
		if !strings.Contains(worktrees, "worktree "+activeDir) {
			t.Fatalf("active worktree registration was deleted through managed path symlink:\n%s", worktrees)
		}
		if got, err := os.ReadFile(activeSentinel); err != nil || string(got) != "keep-active\n" {
			t.Fatalf("active worktree sentinel = %q, err = %v; want keep-active", got, err)
		}
		if gotHead := strings.TrimSpace(runWorkflowSourceGit(t, activeDir, "rev-parse", "HEAD")); gotHead != baseHead {
			t.Fatalf("active worktree HEAD = %q, want %q", gotHead, baseHead)
		}
		runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", activeDir)
	})

	t.Run("worktree registration lookup stays scoped to managed checkout owner", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		commonDir, err := runnerSetupGitCommonDir(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		managedDir := runnerSetupManagedWorktreeDir(commonDir, "runner-scoped-lookup", "project-scoped-lookup")
		unrelatedAdmin := filepath.Join(commonDir, "worktrees", "unrelated-attempt")
		if err := os.MkdirAll(unrelatedAdmin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unrelatedAdmin, "gitdir"), []byte(filepath.Join(managedDir, ".git")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := runnerSetupFindWorktreeAdminDir(t.Context(), managedDir, commonDir, nil); got != "" {
			t.Fatalf("runnerSetupFindWorktreeAdminDir() = %q, want empty when only unrelated registration exists", got)
		}

		ownerAdmin := filepath.Join(commonDir, "worktrees", filepath.Base(managedDir))
		if err := os.MkdirAll(ownerAdmin, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ownerAdmin, "gitdir"), []byte(filepath.Join(managedDir, ".git")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := runnerSetupFindWorktreeAdminDir(t.Context(), managedDir, commonDir, nil); got != ownerAdmin {
			t.Fatalf("runnerSetupFindWorktreeAdminDir() = %q, want %q", got, ownerAdmin)
		}
	})

	t.Run("separate runners sharing linked checkouts preserve installed tools", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		outDir := t.TempDir()
		traceOne := filepath.Join(outDir, "trace-one")
		traceTwo := filepath.Join(outDir, "trace-two")
		cliPathOneFile := filepath.Join(outDir, "cli-one")
		cliPathTwoFile := filepath.Join(outDir, "cli-two")

		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		writeFile(repo, "package.json", `{"name":"example","version":"1.0.0"}`)
		runWorkflowSourceGit(t, repo, "add", "package.json")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

		runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
		setupScript := "#!/bin/sh\nset -eu\nmkdir -p tools/bin\nprintf '#!/bin/sh\\nprintf cli-ready' > tools/bin/setup-cli\nchmod +x tools/bin/setup-cli\nif [ ! -f " + cliPathOneFile + " ]; then\n  printf '%s/tools/bin/setup-cli' \"$PWD\" > " + cliPathOneFile + "\n  printf 'run\\n' >> " + traceOne + "\nelse\n  printf '%s/tools/bin/setup-cli' \"$PWD\" > " + cliPathTwoFile + "\n  printf 'run\\n' >> " + traceTwo + "\nfi\n"
		writeFile(repo, "tools/scripts/runner-setup.sh", setupScript)
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "newer setup revision")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		linkedDir := filepath.Join(t.TempDir(), "linked-checkout")
		runWorkflowSourceGit(t, repo, "worktree", "add", "--detach", linkedDir, baseHead)

		localStore := &memoryRunnerSetupStore{}
		first := NewRunnerSetup("runner-one", localStore, nil)
		second := NewRunnerSetup("runner-two", localStore, nil)

		cfgOne := globalconfig.Project{ID: "project-shared", Workdir: repo, Workflow: "WORKFLOW.md", WorkflowRef: "refs/heads/newer-setup"}
		cfgTwo := globalconfig.Project{ID: "project-shared", Workdir: linkedDir, Workflow: "WORKFLOW.md", WorkflowRef: "refs/heads/newer-setup"}

		if err := first.Prepare(t.Context(), cfgOne); err != nil {
			t.Fatalf("first runner Prepare failed: %v", err)
		}
		cliOneBytes, err := os.ReadFile(cliPathOneFile)
		if err != nil {
			t.Fatalf("read first runner CLI path: %v", err)
		}
		cliOne := strings.TrimSpace(string(cliOneBytes))

		if err := second.Prepare(t.Context(), cfgTwo); err != nil {
			t.Fatalf("second runner Prepare failed: %v", err)
		}
		cliTwoBytes, err := os.ReadFile(cliPathTwoFile)
		if err != nil {
			t.Fatalf("read second runner CLI path: %v", err)
		}
		cliTwo := strings.TrimSpace(string(cliTwoBytes))

		if cliOne == cliTwo {
			t.Fatalf("distinct runners shared managed setup checkout path %q", cliOne)
		}
		if out, err := exec.CommandContext(t.Context(), cliOne).Output(); err != nil || string(out) != "cli-ready" {
			t.Fatalf("first runner CLI after second runner Prepare = %q, err = %v", out, err)
		}
		if out, err := exec.CommandContext(t.Context(), cliTwo).Output(); err != nil || string(out) != "cli-ready" {
			t.Fatalf("second runner CLI = %q, err = %v", out, err)
		}

		if err := first.Prepare(t.Context(), cfgOne); err != nil {
			t.Fatalf("first runner cached Prepare failed: %v", err)
		}
		if err := second.Prepare(t.Context(), cfgTwo); err != nil {
			t.Fatalf("second runner cached Prepare failed: %v", err)
		}
		if raw, err := os.ReadFile(traceOne); err != nil || strings.Count(string(raw), "\n") != 1 {
			t.Fatalf("first runner runs = %q, err = %v; want 1", raw, err)
		}
		if raw, err := os.ReadFile(traceTwo); err != nil || strings.Count(string(raw), "\n") != 1 {
			t.Fatalf("second runner runs = %q, err = %v; want 1", raw, err)
		}
		runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", linkedDir)
	})

	t.Run("concurrent bootstrap manifest edit during store lookup does not affect setup", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		outDir := t.TempDir()
		traceFile := filepath.Join(outDir, "trace")
		manifestOut := filepath.Join(outDir, "manifest")
		writeFile := func(dir, rel, content string) {
			t.Helper()
			full := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		helperScript := "#!/bin/sh\nset -eu\ncat package.json > " + manifestOut + "\nmkdir -p tools/bin\nprintf '#!/bin/sh\\nprintf cli-ready' > tools/bin/setup-cli\nchmod +x tools/bin/setup-cli\nprintf 'run\\n' >> " + traceFile + "\n"
		hookScript := "#!/bin/sh\nset -eu\nsh tools/scripts/runner-setup.ts\n"
		writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
		writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
		writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
		writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "package.json", "tools/scripts/runner-setup.ts", "tools/scripts/runner-setup.sh")
		runWorkflowSourceGit(t, repo, "commit", "-m", "committed setup and manifest")

		dirtyManifest := `{"name":"example","version":"9.9.9-dirty"}`
		var editOnce sync.Once
		localStore := &memoryRunnerSetupStore{
			onGet: func() {
				editOnce.Do(func() {
					if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte(dirtyManifest), 0o600); err != nil {
						t.Errorf("concurrent manifest edit failed: %v", err)
					}
				})
			},
		}
		setup := NewRunnerSetup("runner-concurrent", localStore, nil)
		cfg := globalconfig.Project{
			ID:          "project-concurrent-edit",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "HEAD",
		}

		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("first Prepare failed: %v", err)
		}
		if got, err := os.ReadFile(manifestOut); err != nil || string(got) != `{"name":"example","version":"2.0.0"}` {
			t.Fatalf("hook read manifest = %q, err = %v; want committed version 2.0.0", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(repo, "package.json")); err != nil || string(got) != dirtyManifest {
			t.Fatalf("bootstrap manifest edit was altered: %q, err = %v; want %q", got, err, dirtyManifest)
		}
		if _, err := os.Stat(filepath.Join(repo, "tools", "bin", "setup-cli")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("setup wrote into bootstrap checkout: stat err = %v", err)
		}
		if err := setup.Prepare(t.Context(), cfg); err != nil {
			t.Fatalf("second Prepare failed: %v", err)
		}
		if raw, err := os.ReadFile(traceFile); err != nil || strings.Count(string(raw), "\n") != 1 {
			t.Fatalf("setup runs after reuse = %q, err = %v; want 1", raw, err)
		}
	})
}

func TestRunnerSetupRetainsBoundedRedactedDiagnostics(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup diagnostics integration test in -short mode")
	}
	githubToken := "ghp_" + strings.Repeat("1234567890abcdef", 2)
	const boundarySecret = "short999"
	const boundaryTailErr = "Error: MODULE_NOT_FOUND\n"
	padLen := runnerSetupOutputLimit - len(boundarySecret) - 1 - len(boundaryTailErr)
	boundaryPadding := strings.Repeat("pad ", (padLen-1)/4)
	boundaryPadding += strings.Repeat(" ", padLen-1-len(boundaryPadding)) + "\n"
	boundaryPayload := strings.Repeat("p", 200) + "\nAPI_KEY=" + boundarySecret + "\n" + boundaryPadding + boundaryTailErr

	t.Run("complete credential lines", func(t *testing.T) {
		root := t.TempDir()
		cfg := globalconfig.Project{ID: "project-diag", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
		if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		script := strings.Join([]string{
			"i=0; while [ $i -lt 200 ]; do printf 'noise line %04d padding padding padding\\n' \"$i\"; i=$((i+1)); done",
			"echo 'Authorization: Bearer top-secret-bearer-value' >&2",
			"echo 'GITHUB_TOKEN=" + githubToken + "' >&2",
			"echo 'PASSWORD=,sample' >&2",
			"echo 'PASSWORD=part1,part2' >&2",
			`printf '%s\n' "+ PASSWORD='pa'\''ss9'" >&2`,
			`printf '%s\n' "+ API_KEY='trace1'\''trace2 trace3'" >&2`,
			`printf '%s\n' "+ export 'DB_PASSWORD=exp1'\''exp2 exp3'" >&2`,
			`printf '%s\n' "+ cli --password 'arg1'\''arg2 arg3'" >&2`,
			`printf '%s\n' "+ TOKEN='bs\\'\''tail1 tail2'" >&2`,
			"echo \"ARTIFACTORY_DEPLOYMENT_ACCESS_TOKEN='short-secret-val'\" >&2",
			"echo \"cli --password 'first second'\" >&2",
			`printf '%s\n' 'cli --password "quoted\"escaped-secret"' >&2`,
			"echo 'cli --token \"alpha beta\"' >&2",
			"echo 'clone https://alice:superpass@example.com/org/repo.git' >&2",
			`echo "clone https://alice:pa'ss9@example.com/org/repo.git" >&2`,
			"echo 'clone https://tokenonlysecret@example.com/org/repo.git' >&2",
			"echo 'DATABASE_URL=postgres://app:dbpass9@db.example.com:5432/detent?sslmode=require' >&2",
			"echo 'postgresql://admin:shortpw@localhost:5432/app' >&2",
			"echo 'redis://:rdpw7@cache.example.com:6379/0' >&2",
			`printf "+ PASSWORD='ml1\nmltail1'\n" >&2`,
			`printf 'PASSWORD="ml2\nmltail2"\n' >&2`,
			"echo '+ curl --user alice:cu1pass https://example.com/pkg' >&2",
			"echo '+ curl --user=alice:cu2pass https://example.com/pkg' >&2",
			"echo '+ curl -u alice:cu3pass https://example.com/pkg' >&2",
			`echo "+ curl -u 'alice:cu4pass' https://example.com/pkg" >&2`,
			"echo '+ curl -ualice:cu5pass https://example.com/pkg' >&2",
			`printf '%s\n' "PASSWORD='example phrase',suffix9" >&2`,
			`printf '%s\n' 'cli --password "quoted phrase",flagsuffix9' >&2`,
			`printf '%s\n' '{"access_token":"json-secret-val","error":"json-diag-kept"}' >&2`,
			`printf '%s\n' '{"headers":{"Cookie":"session=json-cookie-9","Set-Cookie":["sid=json-setcookie-9"],"Authorization":"Basic anNvbjoxMjM="},"error":"json-header-diag-kept"}' >&2`,
			`printf '{\n  "headers": {\n    "Cookie": [\n      "session=ml-cookie-1",\n      "other=ml-cookie-2"\n    ]\n  }\n}\n' >&2`,
			`printf '%s\n' '{"headers":[{"name":"Cookie","value":"session=nv-cookie-9"},{"value":"session=rev-cookie-9","name":"Cookie"},["Cookie","session=tup-cookie-9"]],"error":"nv-header-diag-kept"}' >&2`,
			`printf '{\n  "headers": [\n    {\n      "name": "Cookie",\n      "value":\n        "session=nv-nl-cookie-9"\n    }\n  ]\n}\n' >&2`,
			`echo "+ curl --cookie 'session=short123' https://example.com/pkg" >&2`,
			"echo '+ curl --cookie=session=ckeq123 https://example.com/pkg' >&2",
			`echo "+ curl -b 'session=ckshort456' https://example.com/pkg" >&2`,
			"echo '//registry.example.org/:_auth=dXNlcjpwdw==' >&2",
			"echo 'machine registry.example.org login build password fixture-pass' >&2",
			`printf 'password: |\n  yml-pw-1\nauth:\n  token: >-\n    yml-tok-1\n    yml-tok-2\n  user: yml-user-kept\n' >&2`,
			"echo 'redis-cli -a sample9 ping' >&2",
			"echo 'Error: MODULE_NOT_FOUND tools/scripts/runner-setup.ts' >&2",
			"exit 1",
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected setup failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Error: MODULE_NOT_FOUND tools/scripts/runner-setup.ts") {
			t.Fatalf("error missing diagnostic tail: %q", msg)
		}
		if len(msg) > 2500 {
			t.Fatalf("error output not bounded: len=%d", len(msg))
		}
		problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
		if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "Error: MODULE_NOT_FOUND tools/scripts/runner-setup.ts") {
			t.Fatalf("reported problem missing diagnostic: %+v", problems)
		}
		for _, secret := range []string{"sample9", "redis-cli", "top-secret-bearer-value", githubToken, "sample", "part1", "part2", "ss9", "trace1", "trace2", "trace3", "exp1", "exp2", "exp3", "arg1", "arg2", "arg3", "tail1", "tail2", "short-secret-val", "first", "second", "quoted", "escaped-secret", "alpha", "beta", "superpass", "pa'ss9", "tokenonlysecret", "dbpass9", "shortpw", "rdpw7", "mltail1", "mltail2", "cu1pass", "cu2pass", "cu3pass", "cu4pass", "cu5pass", "suffix9", "flagsuffix9", "json-secret-val", "json-cookie-9", "json-setcookie-9", "anNvbjoxMjM=", "ml-cookie-1", "ml-cookie-2", "nv-cookie-9", "rev-cookie-9", "tup-cookie-9", "nv-nl-cookie-9", "short123", "ckeq123", "ckshort456", "dXNlcjpwdw==", "fixture-pass", "yml-pw-1", "yml-tok-1", "yml-tok-2"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("error leaked secret %q: %q", secret, msg)
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("log leaked secret %q: %s", secret, logs.String())
			}
			if strings.Contains(problems[0].ErrorOutput, secret) {
				t.Fatalf("reported problem leaked secret %q: %+v", secret, problems)
			}
		}
		if !strings.Contains(logs.String(), "MODULE_NOT_FOUND") || !strings.Contains(logs.String(), `"attribution":"instance"`) {
			t.Fatalf("log missing instance diagnostic: %s", logs.String())
		}
	})

	t.Run("truncation boundary after credential field name", func(t *testing.T) {
		root := t.TempDir()
		cfg := globalconfig.Project{ID: "project-diag-boundary", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
		if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		payloadPath := filepath.Join(root, "stderr.txt")
		if err := os.WriteFile(payloadPath, []byte(boundaryPayload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected setup failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
			t.Fatalf("error missing later complete line: %q", msg)
		}
		if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
			t.Fatalf("log missing later complete line: %s", logs.String())
		}
		if strings.Contains(msg, boundarySecret) {
			t.Fatalf("error leaked boundary secret %q: %q", boundarySecret, msg)
		}
		if strings.Contains(logs.String(), boundarySecret) {
			t.Fatalf("log leaked boundary secret %q: %s", boundarySecret, logs.String())
		}
	})

	t.Run("multiline private key spanning truncation boundary", func(t *testing.T) {
		root := t.TempDir()
		cfg := globalconfig.Project{ID: "project-diag-pem", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
		if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		const shortPEMTail = "shortPem99=="
		pemBodyLine := strings.Repeat("MIIEowIBAAKCAQEA1234567890abcdef", 2) + "\n"
		pemTail := shortPEMTail + "\n-----END RSA PRIVATE KEY-----\n"
		tailPadLen := runnerSetupOutputLimit - len(pemTail) - len(boundaryTailErr) - 20
		tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
		tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
		pemPayload := strings.Repeat("p", 200) + "\n-----BEGIN RSA PRIVATE KEY-----\n" +
			strings.Repeat(pemBodyLine, 3) + pemTail + tailPad + boundaryTailErr
		payloadPath := filepath.Join(root, "pem-stderr.txt")
		if err := os.WriteFile(payloadPath, []byte(pemPayload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat pem-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected setup failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
			t.Fatalf("error missing later diagnostic: %q", msg)
		}
		if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
			t.Fatalf("log missing later diagnostic: %s", logs.String())
		}
		for _, leaked := range []string{shortPEMTail, "END RSA PRIVATE KEY"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("error leaked multiline PEM fragment %q: %q", leaked, msg)
			}
			if strings.Contains(logs.String(), leaked) {
				t.Fatalf("log leaked multiline PEM fragment %q: %s", leaked, logs.String())
			}
		}
	})

	t.Run("multiline quoted password spanning truncation boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			opening   string
			shortTail string
			closing   string
		}{
			{
				name:      "double quoted",
				opening:   `PASSWORD="first-line` + "\n" + strings.Repeat("middle-secret-line\n", 4),
				shortTail: "shortPass99",
				closing:   "\"\n",
			},
			{
				name:      "single quoted",
				opening:   "+ PASSWORD='first-line\n" + strings.Repeat("middle-secret-line\n", 4),
				shortTail: "shortSingle99",
				closing:   "'\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{ID: "project-diag-quoted-ml", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				secretTail := tc.shortTail + tc.closing
				tailPadLen := runnerSetupOutputLimit - len(secretTail) - len(boundaryTailErr) - 20
				tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
				tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
				payload := strings.Repeat("p", 200) + "\n" + tc.opening + secretTail + tailPad + boundaryTailErr
				if err := os.WriteFile(filepath.Join(root, "quoted-stderr.txt"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat quoted-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing later diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing later diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, tc.shortTail) {
					t.Fatalf("error leaked multiline quoted secret continuation %q: %q", tc.shortTail, msg)
				}
				if strings.Contains(logs.String(), tc.shortTail) {
					t.Fatalf("log leaked multiline quoted secret continuation %q: %s", tc.shortTail, logs.String())
				}
			})
		}
	})

	t.Run("multiline netrc password spanning truncation boundary", func(t *testing.T) {
		root := t.TempDir()
		cfg := globalconfig.Project{ID: "project-diag-netrc-trunc", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
		if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		const netrcPassword = "netrc99"
		machineLine := "machine registry.example.org\n"
		netrcRest := "  login build\n  password " + netrcPassword + "\n"
		tailPadLen := runnerSetupOutputLimit - len(netrcRest) - len(boundaryTailErr) - 10
		tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
		tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
		payload := strings.Repeat("p", 200) + "\n" + machineLine + netrcRest + tailPad + boundaryTailErr
		if err := os.WriteFile(filepath.Join(root, "netrc-stderr.txt"), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat netrc-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected setup failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
			t.Fatalf("error missing later diagnostic: %q", msg)
		}
		if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
			t.Fatalf("log missing later diagnostic: %s", logs.String())
		}
		if strings.Contains(msg, netrcPassword) {
			t.Fatalf("error leaked truncated netrc password %q: %q", netrcPassword, msg)
		}
		if strings.Contains(logs.String(), netrcPassword) {
			t.Fatalf("log leaked truncated netrc password %q: %s", netrcPassword, logs.String())
		}
	})

	t.Run("multiline JSON cookie array spanning truncation boundary", func(t *testing.T) {
		root := t.TempDir()
		cfg := globalconfig.Project{ID: "project-diag-json-array-trunc", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
		if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		const cookieTail = "short123"
		arrayHead := "{\n  \"headers\": {\n    \"Cookie\": [\n" + strings.Repeat("      \"pad=cookie-line\",\n", 6)
		arrayTail := "      \"session=" + cookieTail + "\"\n    ]\n  }\n}\n"
		tailPadLen := runnerSetupOutputLimit - len(arrayTail) - len(boundaryTailErr) - 10
		tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
		tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
		payload := strings.Repeat("p", 200) + "\n" + arrayHead + arrayTail + tailPad + boundaryTailErr
		if err := os.WriteFile(filepath.Join(root, "cookie-array-stderr.txt"), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat cookie-array-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected setup failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
			t.Fatalf("error missing later diagnostic: %q", msg)
		}
		if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
			t.Fatalf("log missing later diagnostic: %s", logs.String())
		}
		if strings.Contains(msg, cookieTail) {
			t.Fatalf("error leaked truncated JSON cookie array element %q: %q", cookieTail, msg)
		}
		if strings.Contains(logs.String(), cookieTail) {
			t.Fatalf("log leaked truncated JSON cookie array element %q: %s", cookieTail, logs.String())
		}
	})

	t.Run("multiline JSON header name/value cookie record spanning truncation boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			recordTail string
		}{
			{
				name:       "same line value",
				recordTail: "      \"value\": \"session=nvtrunc99\"\n    }\n  ]\n}\n",
			},
			{
				name:       "next line value",
				recordTail: "      \"value\":\n        \"session=nvtrunc99\"\n    }\n  ]\n}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{ID: "project-diag-header-nv-trunc", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				const cookieTail = "nvtrunc99"
				recordHead := "{\n  \"headers\": [\n    {\n      \"name\": \"Cookie\",\n"
				tailPadLen := runnerSetupOutputLimit - len(tc.recordTail) - len(boundaryTailErr) - 10
				tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
				tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
				payload := strings.Repeat("p", 200) + "\n" + recordHead + tc.recordTail + tailPad + boundaryTailErr
				if err := os.WriteFile(filepath.Join(root, "header-nv-stderr.txt"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat header-nv-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing later diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing later diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, cookieTail) {
					t.Fatalf("error leaked truncated JSON header name/value cookie %q: %q", cookieTail, msg)
				}
				if strings.Contains(logs.String(), cookieTail) {
					t.Fatalf("log leaked truncated JSON header name/value cookie %q: %s", cookieTail, logs.String())
				}
			})
		}
	})

	t.Run("multiline JSON password field spanning truncation boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			fieldHead string
			fieldTail string
		}{
			{
				name:      "quoted next line value",
				fieldHead: "{\n  \"password\":\n",
				fieldTail: "    \"pwtrunc99\"\n}\n",
			},
			{
				name:      "array next line value",
				fieldHead: "{\n  \"password\":\n",
				fieldTail: "    [\n      \"pwtrunc99\"\n    ]\n}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{ID: "project-diag-password-nl-trunc", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				const passwordTail = "pwtrunc99"
				tailPadLen := runnerSetupOutputLimit - len(tc.fieldTail) - len(boundaryTailErr) - 10
				tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
				tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
				payload := strings.Repeat("p", 200) + "\n" + tc.fieldHead + tc.fieldTail + tailPad + boundaryTailErr
				if err := os.WriteFile(filepath.Join(root, "password-nl-stderr.txt"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat password-nl-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing later diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing later diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, passwordTail) {
					t.Fatalf("error leaked truncated JSON password %q: %q", passwordTail, msg)
				}
				if strings.Contains(logs.String(), passwordTail) {
					t.Fatalf("log leaked truncated JSON password %q: %s", passwordTail, logs.String())
				}
			})
		}
	})

	t.Run("multiline JSON header tuple cookie spanning truncation boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			tupleHead string
			tupleTail string
		}{
			{
				name:      "same line header name",
				tupleHead: "{\n  \"headers\": [\n    [\"Cookie\",\n",
				tupleTail: "      \"session=tupletrunc99\"\n    ]\n  ]\n}\n",
			},
			{
				name:      "next line header name",
				tupleHead: "{\n  \"headers\": [\n    [\n      \"Cookie\",\n",
				tupleTail: "      \"session=tupletrunc99\"\n    ]\n  ]\n}\n",
			},
			{
				name:      "next line comma and array value",
				tupleHead: "{\n  \"headers\": [\n    [\n      \"Cookie\"\n      ,\n",
				tupleTail: "      [\n        \"session=tupletrunc99\"\n      ]\n    ]\n  ]\n}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{ID: "project-diag-header-tuple-trunc", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				const cookieTail = "tupletrunc99"
				tailPadLen := runnerSetupOutputLimit - len(tc.tupleTail) - len(boundaryTailErr) - 10
				tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
				tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
				payload := strings.Repeat("p", 200) + "\n" + tc.tupleHead + tc.tupleTail + tailPad + boundaryTailErr
				if err := os.WriteFile(filepath.Join(root, "header-tuple-stderr.txt"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat header-tuple-stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing later diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing later diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, cookieTail) {
					t.Fatalf("error leaked truncated JSON header tuple cookie %q: %q", cookieTail, msg)
				}
				if strings.Contains(logs.String(), cookieTail) {
					t.Fatalf("log leaked truncated JSON header tuple cookie %q: %s", cookieTail, logs.String())
				}
			})
		}
	})

	t.Run("YAML block scalar password spanning truncation boundary", func(t *testing.T) {
		const yamlSecretTail = "yml-trunc-pw9"
		prefix := strings.Repeat("noise line padding padding padding\n", 50)
		blockBody := strings.Repeat("  indented secret line padding\n", 60) + "\n  " + yamlSecretTail + "\n"
		for _, tc := range []struct {
			name string
			key  string
		}{
			{name: "password", key: "password"},
			{name: "MYSQL_PWD", key: "MYSQL_PWD"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{ID: "project-diag-yaml-block", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				payload := prefix + tc.key + ": |\n" + blockBody + "Error: MODULE_NOT_FOUND\n"
				if err := os.WriteFile(filepath.Join(root, "stderr.txt"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing later diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing later diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, yamlSecretTail) {
					t.Fatalf("error leaked YAML block password %q: %q", yamlSecretTail, msg)
				}
				if strings.Contains(logs.String(), yamlSecretTail) {
					t.Fatalf("log leaked YAML block password %q: %s", yamlSecretTail, logs.String())
				}
				problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "Error: MODULE_NOT_FOUND") || strings.Contains(problems[0].ErrorOutput, yamlSecretTail) {
					t.Fatalf("reported problem diagnostics = %+v", problems)
				}
			})
		}
	})

	t.Run("YAML inline comment before indented password", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{
				name:    "inline comment",
				payload: "password: # configured by CI\n  samplepass\nError: MODULE_NOT_FOUND\n",
			},
			{
				name:    "comment spanning truncation boundary",
				payload: strings.Repeat("noise line padding padding padding\n", 50) + "password: # " + strings.Repeat("c", 1800) + "\n  # rotated weekly\n  samplepass\nError: MODULE_NOT_FOUND\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{
					ID:       "prj_yaml_comment_diag",
					Workdir:  root,
					Workflow: filepath.Join(root, "WORKFLOW.md"),
				}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "stderr.txt"), []byte(tc.payload), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte("cat stderr.txt >&2\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				if !strings.Contains(msg, "MODULE_NOT_FOUND") {
					t.Fatalf("error missing diagnostic: %q", msg)
				}
				if !strings.Contains(logs.String(), "MODULE_NOT_FOUND") {
					t.Fatalf("log missing diagnostic: %s", logs.String())
				}
				if strings.Contains(msg, "samplepass") {
					t.Fatalf("error leaked YAML password: %q", msg)
				}
				if strings.Contains(logs.String(), "samplepass") {
					t.Fatalf("log leaked YAML password: %s", logs.String())
				}
				problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "MODULE_NOT_FOUND") || strings.Contains(problems[0].ErrorOutput, "samplepass") {
					t.Fatalf("reported problem diagnostics = %+v", problems)
				}
			})
		}
	})

	t.Run("YAML multiword plain scalar password", func(t *testing.T) {
		defaultWords := []string{"correct", "horse", "battery", "staple"}
		for _, tc := range []struct {
			name      string
			payload   string
			script    string
			forbidden []string
		}{
			{
				name:      "same line",
				payload:   "password: correct horse battery staple\nError: MODULE_NOT_FOUND\n",
				forbidden: defaultWords,
			},
			{
				name:      "indented next line",
				payload:   "password:\n  correct horse battery staple\nError: MODULE_NOT_FOUND\n",
				forbidden: defaultWords,
			},
			{
				name:      "inline comment before indented next line",
				payload:   "password: # configured by CI\n  correct horse battery staple\nError: MODULE_NOT_FOUND\n",
				forbidden: defaultWords,
			},
			{
				name:      "comment spanning truncation boundary before indented next line",
				payload:   strings.Repeat("noise line padding padding padding\n", 50) + "password: # " + strings.Repeat("c", 1800) + "\n  correct horse battery staple\nError: MODULE_NOT_FOUND\n",
				forbidden: defaultWords,
			},
			{
				name:      "comma in block mapping plain scalar",
				payload:   "password: alpha,bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "leading comma in block mapping plain scalar",
				payload:   "password: ,bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"bravo"},
			},
			{
				name:      "comma in indented next line plain scalar",
				payload:   "password:\n  alpha,bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "comma suffix split across writes",
				payload:   "password: " + strings.Repeat("a", runnerSetupOutputLimit+100) + ",bravo\nError: MODULE_NOT_FOUND\n",
				script:    "printf '%s' \"password: alpha\" >&2\nprintf '%s\\n' ',bravo' >&2\ncat stderr.txt >&2\nexit 1\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "flow mapping preserves sibling diagnostic",
				payload:   "{token: alpha, password: bravo, error: Error: MODULE_NOT_FOUND}\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "indented continuation after same line value",
				payload:   "password: alpha\n  bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "indented continuation with blank line",
				payload:   "password: alpha\n\n  bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "indented continuation after next line value",
				payload:   "password:\n  alpha\n  bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "indented continuation after oversized first line",
				payload:   "    context: ok\npassword: " + strings.Repeat("a", runnerSetupOutputLimit+100) + "\n  bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"bravo"},
			},
			{
				name:      "nested mapping indented continuation preserves sibling",
				payload:   "auth:\n  password: alpha\n    bravo\n  error: Error: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha", "bravo"},
			},
			{
				name:      "JSON object credential",
				payload:   `{"credentials":{"user":"ci","pass":"fixture-word"}}` + "\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"fixture-word"},
			},
			{
				name:      "JSON nested object credential preserves sibling",
				payload:   `{"credentials":{"user":"ci","nested":{"note":"a\"}b"},"pass":"fixture-word"},"error":"Error: MODULE_NOT_FOUND"}` + "\n",
				forbidden: []string{"fixture-word"},
			},
			{
				name:      "JSON object credential spanning truncation boundary",
				payload:   "{\n  \"credentials\": {\n" + strings.Repeat("    \"pad\": \"padding-line-padding-line\",\n", 60) + "    \"pass\": \"fixture-word\"\n  }\n}\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"fixture-word"},
			},
			{
				name:      "passphrase plain scalar",
				payload:   "passphrase: example phrase\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"example", "phrase"},
			},
			{
				name:      "passphrase spanning truncation boundary",
				payload:   "passphrase: |\n" + strings.Repeat("  pad pad pad pad\n", 120) + "  example phrase\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"example", "phrase"},
			},
			{
				name:      "docker config auths credential",
				payload:   `{"auths":{"registry.example.com":{"auth":"dXNlcjpwdw=="}}}` + "\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"dXNlcjpwdw=="},
			},
			{
				name:      "docker config auths credential spanning truncation boundary",
				payload:   strings.Repeat("p", 200) + "\n{\"auths\":{\"registry.example.com\":{\"auth\":\"dXNlcjpwdw==\"}}}\n" + strings.Repeat("pad ", 320) + "\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"dXNlcjpwdw=="},
			},
			{
				name:      "ODBC connection string password",
				payload:   "DSN=example;UID=runner;PWD=short-pass\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"short-pass"},
			},
			{
				name:      "ODBC connection string trailing multiword password",
				payload:   "DSN=example;UID=runner;PWD=alpha beta\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha beta", "alpha", "beta"},
			},
			{
				name:      "ODBC connection string comma password",
				payload:   "DSN=example;UID=runner;PWD=alpha,bravo\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"alpha,bravo", "alpha", "bravo"},
			},
			{
				name:      "ODBC connection string braced password",
				payload:   "Driver={ODBC Driver 18};Server=db.example.com;UID=runner;PWD={short;pass};Encrypt=yes\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"short;pass", "short", "pass"},
			},
			{
				name:      "ODBC connection string leading password",
				payload:   "PWD=lead-pass;UID=runner;DSN=example\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"lead-pass"},
			},
			{
				name:      "ODBC connection string leading password before custom attribute",
				payload:   "PWD=lead-pass;App=runner;DSN=example\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"lead-pass"},
			},
			{
				name:      "MYSQL_PWD environment assignment",
				payload:   "MYSQL_PWD=fixture\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"fixture"},
			},
			{
				name:      "SSHPASS environment assignment",
				payload:   "SSHPASS=fixture9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"fixture9"},
			},
			{
				name:      "shell xtrace printf short password",
				script:    "set -x\nPASSWORD='short-trace-pw'\nprintf '%s\\n' \"$PASSWORD\" | cat >/dev/null\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				forbidden: []string{"short-trace-pw"},
			},
			{
				name:      "shell xtrace printf multiline password",
				script:    "set -x\nPASSWORD='trace-line-one\ntrace-line-two'\nprintf '%s\\n' \"$PASSWORD\" | cat >/dev/null\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				forbidden: []string{"trace-line-one", "trace-line-two"},
			},
			{
				name:      "shell xtrace nested subshell printf short password",
				script:    "set -x\nPASSWORD='nested-pw'\n(printf '%s\\n' \"$PASSWORD\" | cat >/dev/null)\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				forbidden: []string{"nested-pw"},
			},
			{
				name:      "Maven settings XML password",
				payload:   "<settings><servers><server><id>repo</id><username>ci</username><password>fixture</password></server></servers></settings>\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"fixture"},
			},
			{
				name:      "Maven settings XML multiline password",
				payload:   "<server>\n  <password>\n    xml-line-one\n    xml-line-two\n  </password>\n</server>\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"xml-line-one", "xml-line-two"},
			},
			{
				name:      "Maven settings XML namespaced attributed password",
				payload:   "<mvn:password type=\"plain\">xml-attr-pw</mvn:password>\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"xml-attr-pw"},
			},
			{
				name:      "PostgreSQL pgpass line",
				payload:   "db:5432:app:user:sample9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"sample9"},
			},
			{
				name:      "PostgreSQL pgpass wildcard and escaped password",
				payload:   "*:5432:*:postgres:esc\\:pw space\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"esc\\:pw", "space"},
			},
			{
				name:      "PostgreSQL pgpass embedded in log line",
				payload:   "pgpass entry db.internal:6432:prod:svc:embed9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"embed9"},
			},
			{
				name:      "PostgreSQL pgpass database name with space",
				payload:   "db:5432:team db:role:sample9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"sample9"},
			},
			{
				name:      "PostgreSQL pgpass embedded database name with space",
				payload:   "pgpass entry db:5432:team db:app role:embed9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"embed9"},
			},
			{
				name:      "PostgreSQL pgpass leading space in database or role",
				payload:   "db:5432: team:role:sample9\ndb:5432:team: role:rolepw9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"sample9", "rolepw9"},
			},
			{
				name:      "PostgreSQL pgpass embedded leading space in database or role",
				payload:   "pgpass entry db:5432: team: role:embed9\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"embed9"},
			},
			{
				name:      "PostgreSQL pgpass prefixed multiword password",
				payload:   "notice db:5432:app:user:first second\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"first", "second"},
			},
			{
				name:      "PostgreSQL pgpass oversized prefixed multiword password",
				payload:   "notice db:5432:app:user:first " + strings.Repeat("p", 3000) + " second\nError: MODULE_NOT_FOUND\n",
				forbidden: []string{"first", "second"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				cfg := globalconfig.Project{
					ID:       "prj_yaml_multiword_diag",
					Workdir:  root,
					Workflow: filepath.Join(root, "WORKFLOW.md"),
				}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "stderr.txt"), []byte(tc.payload), 0o600); err != nil {
					t.Fatal(err)
				}
				script := tc.script
				if script == "" {
					script = "cat stderr.txt >&2\nexit 1\n"
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte(script), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				logOutput := logs.String()
				problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
				if !strings.Contains(msg, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("error missing diagnostic: %q", msg)
				}
				if !strings.Contains(logOutput, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("log missing diagnostic: %s", logOutput)
				}
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("reported problem missing diagnostic: %+v", problems)
				}
				for _, word := range tc.forbidden {
					if strings.Contains(msg, word) {
						t.Fatalf("error leaked YAML password word %q: %q", word, msg)
					}
					if strings.Contains(logOutput, word) {
						t.Fatalf("log leaked YAML password word %q: %s", word, logOutput)
					}
					if strings.Contains(problems[0].ErrorOutput, word) {
						t.Fatalf("reported problem leaked YAML password word %q: %+v", word, problems)
					}
				}
			})
		}
	})

	t.Run("inherited secret environment value without label", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			envKey   string
			envValue string
			script   string
			want     []string
			forbid   []string
		}{
			{
				name:     "printenv PGPASSWORD short unlabeled value",
				envKey:   "PGPASSWORD",
				envValue: "pw9",
				script:   "printenv PGPASSWORD\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				want:     []string{"Error: MODULE_NOT_FOUND", "exit status 1"},
				forbid:   []string{"pw9"},
			},
			{
				name:     "inline inherited PGPASSWORD value",
				envKey:   "PGPASSWORD",
				envValue: "shortpw9",
				script:   "printf 'auth failed for %s\\n' \"$PGPASSWORD\" >&2\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				want:     []string{"Error: MODULE_NOT_FOUND", "exit status 1"},
				forbid:   []string{"shortpw9"},
			},
			{
				name:     "bracketed one-byte inherited PGPASSWORD value",
				envKey:   "PGPASSWORD",
				envValue: "7",
				script:   "printf 'lookup failed for [%s]\\n' \"$PGPASSWORD\" >&2\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				want:     []string{"Error: MODULE_NOT_FOUND", "exit status 1"},
				forbid:   []string{"[7]", "7"},
			},
			{
				name:     "space-delimited one-byte inherited PGPASSWORD value",
				envKey:   "PGPASSWORD",
				envValue: "7",
				script:   "printf 'lookup failed for %s\\n' \"$PGPASSWORD\" >&2\necho 'Error: MODULE_NOT_FOUND' >&2\nexit 1\n",
				want:     []string{"Error: MODULE_NOT_FOUND", "exit status 1"},
				forbid:   []string{"7"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(tc.envKey, tc.envValue)
				root := t.TempDir()
				cfg := globalconfig.Project{
					ID:       "prj_inherited_env_secret_diag",
					Workdir:  root,
					Workflow: filepath.Join(root, "WORKFLOW.md"),
				}
				if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "setup.sh"), []byte(tc.script), 0o600); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag", nil, logger)

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected setup failure")
				}
				msg := err.Error()
				var logError string
				for line := range bytes.SplitSeq(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
					if len(bytes.TrimSpace(line)) == 0 {
						continue
					}
					var entry struct {
						Level string `json:"level"`
						Error string `json:"error"`
					}
					if err := json.Unmarshal(line, &entry); err != nil {
						t.Fatalf("unmarshal log entry %q: %v", string(line), err)
					}
					if entry.Level == "ERROR" {
						logError = entry.Error
					}
				}
				if logError == "" {
					t.Fatalf("missing ERROR log entry in %q", logs.String())
				}
				problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
				for _, want := range tc.want {
					if !strings.Contains(msg, want) {
						t.Fatalf("error missing diagnostic %q: %q", want, msg)
					}
					if !strings.Contains(logError, want) {
						t.Fatalf("log missing diagnostic %q: %q", want, logError)
					}
				}
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "Error: MODULE_NOT_FOUND") {
					t.Fatalf("reported problem missing diagnostic: %+v", problems)
				}
				for _, forbid := range tc.forbid {
					if strings.Contains(msg, forbid) {
						t.Fatalf("error leaked inherited %s value %q: %q", tc.envKey, forbid, msg)
					}
					if strings.Contains(logError, forbid) {
						t.Fatalf("log leaked inherited %s value %q: %q", tc.envKey, forbid, logError)
					}
					if strings.Contains(problems[0].ErrorOutput, forbid) {
						t.Fatalf("reported problem leaked inherited %s value %q: %+v", tc.envKey, forbid, problems)
					}
				}
			})
		}
	})

	t.Run("failing git worktree checkout filter", func(t *testing.T) {
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "GIT_") {
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
		}
		gitConfig := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		repo := initWorkflowSourceRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "base.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
		baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
		runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
		if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("echo ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("filtered.txt filter=failsetup\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "filtered.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh", ".gitattributes", "filtered.txt")
		runWorkflowSourceGit(t, repo, "commit", "-m", "add filtered checkout fixture")
		runWorkflowSourceGit(t, repo, "checkout", baseHead)

		secretFile := filepath.Join(t.TempDir(), "filter-secret.txt")
		if err := os.WriteFile(secretFile, []byte("sample9\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		filterScript := filepath.Join(t.TempDir(), "fail-filter.sh")
		filterBody := strings.Join([]string{
			"#!/bin/sh",
			"i=0; while [ $i -lt 200 ]; do printf 'filter noise %04d padding padding padding\\n' \"$i\" >&2; i=$((i+1)); done",
			"echo 'API_KEY=filter-secret-val' >&2",
			"echo 'Authorization: Bearer filter-bearer-val' >&2",
			"echo 'clone https://alice:filterpass@example.com/org/repo.git' >&2",
			"cat " + secretFile + " >&2",
			"echo 'Error: FILTER_CHECKOUT_BOOM' >&2",
			"exit 1",
		}, "\n") + "\n"
		if err := os.WriteFile(filterScript, []byte(filterBody), 0o700); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "config", "filter.failsetup.smudge", filterScript)
		runWorkflowSourceGit(t, repo, "config", "filter.failsetup.required", "true")

		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)
		cfg := globalconfig.Project{
			ID:          "project-git-fail",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "refs/heads/newer-setup",
		}

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected checkout failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "git reset") || !strings.Contains(msg, "external filter failed") {
			t.Fatalf("error missing git operation or failure classification: %q", msg)
		}
		if len(msg) > 2500 {
			t.Fatalf("checkout error output not bounded: len=%d", len(msg))
		}
		for _, secret := range []string{"filter-secret-val", "filter-bearer-val", "filterpass", "sample9", "FILTER_CHECKOUT_BOOM"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("checkout error leaked %q: %q", secret, msg)
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("checkout log leaked %q: %s", secret, logs.String())
			}
		}
		if !strings.Contains(logs.String(), "git reset") || !strings.Contains(logs.String(), "external filter failed") || !strings.Contains(logs.String(), `"attribution":"instance"`) {
			t.Fatalf("log missing bounded checkout diagnostic: %s", logs.String())
		}
		if worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(worktrees, "detent-runner-setup-") {
			t.Fatalf("temporary setup worktree leaked after failed checkout: %s", worktrees)
		}
	})

	t.Run("failing git transport during workflow ref resolution", func(t *testing.T) {
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "GIT_") {
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
		}
		gitConfig := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		remoteRepo := initWorkflowSourceRepo(t)
		repo := initWorkflowSourceRepo(t)
		runWorkflowSourceGit(t, repo, "remote", "add", "origin", remoteRepo)

		uploadPackScript := filepath.Join(t.TempDir(), "fail-upload-pack.sh")
		uploadPackBody := strings.Join([]string{
			"#!/bin/sh",
			"i=0; while [ $i -lt 200 ]; do printf 'remote noise %04d padding padding padding\\n' \"$i\" >&2; i=$((i+1)); done",
			"echo 'API_KEY=remote-secret-val' >&2",
			"echo 'Authorization: Bearer remote-bearer-val' >&2",
			"echo 'remote https://alice:remotepass@example.com/org/repo.git' >&2",
			"echo 'sample9' >&2",
			"echo 'Error: REMOTE_TRANSPORT_BOOM' >&2",
			"exit 1",
		}, "\n") + "\n"
		if err := os.WriteFile(uploadPackScript, []byte(uploadPackBody), 0o700); err != nil {
			t.Fatal(err)
		}
		runWorkflowSourceGit(t, repo, "config", "remote.origin.uploadpack", uploadPackScript)

		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)
		cfg := globalconfig.Project{
			ID:          "project-remote-fail",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: "origin/HEAD",
		}

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected workflow resolution failure")
		}
		msg := err.Error()
		if !strings.Contains(msg, "git ls-remote") || !strings.Contains(msg, "could not read from remote repository") {
			t.Fatalf("error missing git operation or remote classification: %q", msg)
		}
		if len(msg) > 2500 {
			t.Fatalf("remote error output not bounded: len=%d", len(msg))
		}
		for _, secret := range []string{"remote-secret-val", "remote-bearer-val", "remotepass", "sample9", "REMOTE_TRANSPORT_BOOM"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("remote error leaked %q: %q", secret, msg)
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("remote log leaked %q: %s", secret, logs.String())
			}
		}
		if !strings.Contains(logs.String(), "git ls-remote") || !strings.Contains(logs.String(), "could not read from remote repository") || !strings.Contains(logs.String(), `"attribution":"instance"`) {
			t.Fatalf("log missing bounded remote diagnostic: %s", logs.String())
		}
	})

	t.Run("failing workflow ref lookup omits raw ref and git args", func(t *testing.T) {
		repo := initWorkflowSourceRepo(t)
		longPadding := strings.Repeat("a", 3000)
		rawRef := "https://alice:refsecret42@example.com/org/repo/" + longPadding

		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		setup := NewRunnerSetup("runner-diag", nil, logger)
		cfg := globalconfig.Project{
			ID:          "project-bad-workflow-ref",
			Workdir:     repo,
			Workflow:    "WORKFLOW.md",
			WorkflowRef: rawRef,
		}

		err := setup.Prepare(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected workflow ref resolution failure")
		}
		msg := err.Error()
		logText := logs.String()
		if !strings.Contains(msg, "git rev-parse") {
			t.Fatalf("error missing git operation: %q", msg)
		}
		if len(msg) > 2500 {
			t.Fatalf("error not bounded: len=%d", len(msg))
		}
		if len(logText) > 3500 {
			t.Fatalf("log entry not bounded: len=%d", len(logText))
		}
		for _, forbidden := range []string{"refsecret42", strings.Repeat("a", 200), "git -C ", "--verify"} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("error leaked %q: %q", forbidden, msg)
			}
			if strings.Contains(logText, forbidden) {
				t.Fatalf("log leaked %q: %s", forbidden, logText)
			}
		}
		if !strings.Contains(logText, "git rev-parse") || !strings.Contains(logText, `"attribution":"instance"`) {
			t.Fatalf("log missing git operation or instance attribution: %s", logText)
		}
	})

	t.Run("missing hook path diagnostic is bounded and secret-safe", func(t *testing.T) {
		longMissing := "tools/" + strings.Repeat("segment/", 80) + "setup.sh"
		secretMissing := "tools/bearer_" + githubToken + "_secretpath42/setup.sh"
		cases := []struct {
			name      string
			script    string
			wantLabel string
			forbidden []string
		}{
			{
				name:      "oversized missing hook path",
				script:    longMissing,
				wantLabel: "[redacted]",
				forbidden: []string{strings.Repeat("segment/", 20), longMissing},
			},
			{
				name:      "credential-bearing missing hook path",
				script:    secretMissing,
				wantLabel: "[redacted]",
				forbidden: []string{githubToken, "secretpath42", secretMissing},
			},
			{
				name:      "safe missing hook path",
				script:    "tools/scripts/missing-setup.sh",
				wantLabel: "tools/scripts/missing-setup.sh",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				repo := initWorkflowSourceRepo(t)
				workflowBody := "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: " + tc.script + "\n  shell: sh\n---\nRun work.\n"
				if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte(workflowBody), 0o600); err != nil {
					t.Fatal(err)
				}
				runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md")
				runWorkflowSourceGit(t, repo, "commit", "-m", "configure missing runner_setup")
				headRev := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))

				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				setup := NewRunnerSetup("runner-diag-missing-hook", nil, logger)
				cfg := globalconfig.Project{
					ID:          "project-diag-missing-hook",
					Workdir:     repo,
					Workflow:    "WORKFLOW.md",
					WorkflowRef: "HEAD",
				}

				err := setup.Prepare(t.Context(), cfg)
				if err == nil {
					t.Fatal("expected missing runner_setup failure")
				}
				msg := err.Error()
				logText := logs.String()
				wantFragment := "runner project setup " + tc.wantLabel + " not found in revision " + headRev
				if !strings.Contains(msg, wantFragment) {
					t.Fatalf("error = %q, want %q", msg, wantFragment)
				}
				if !strings.Contains(logText, wantFragment) || !strings.Contains(logText, `"attribution":"instance"`) {
					t.Fatalf("log = %s, want %q and instance attribution", logText, wantFragment)
				}
				if len(msg) > 512 {
					t.Fatalf("error not bounded: len=%d msg=%q", len(msg), msg)
				}
				if len(logText) > 1024 {
					t.Fatalf("log not bounded: len=%d log=%s", len(logText), logText)
				}
				problems := runnerauth.WorkflowLoadProblems(cfg.ID, err)
				wantProblemFragment := "runner project setup " + tc.wantLabel + " not found in revision "
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, wantProblemFragment) {
					t.Fatalf("reported problem missing diagnostic: %+v", problems)
				}
				for _, forbidden := range tc.forbidden {
					if strings.Contains(msg, forbidden) {
						t.Fatalf("error leaked %q: %q", forbidden, msg)
					}
					if strings.Contains(logText, forbidden) {
						t.Fatalf("log leaked %q: %s", forbidden, logText)
					}
					if strings.Contains(problems[0].ErrorOutput, forbidden) {
						t.Fatalf("reported problem leaked %q: %+v", forbidden, problems)
					}
				}
			})
		}
	})
}

func TestRunnerSetupSerializesWithWorkspaceSourceOperationLock(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup lock integration test in -short mode")
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	for _, tc := range []struct {
		name           string
		overrideGitDir bool
		setupFails     bool
	}{
		{name: "default environment"},
		{name: "inherited GIT_DIR points to another repository", overrideGitDir: true},
		{name: "inherited GIT_DIR points to another repository during failure cleanup", overrideGitDir: true, setupFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initWorkflowSourceRepo(t)
			if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runWorkflowSourceGit(t, repo, "add", "base.txt")
			runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
			baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
			runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
			if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			scriptBody := "echo ok\n"
			if tc.setupFails {
				scriptBody = "exit 1\n"
			}
			if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte(scriptBody), 0o600); err != nil {
				t.Fatal(err)
			}
			runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh")
			runWorkflowSourceGit(t, repo, "commit", "-m", "add setup hook")
			runWorkflowSourceGit(t, repo, "checkout", baseHead)

			repoCommonDir, err := runnerSetupGitCommonDir(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}

			rawReleaseWorkspaceLock, err := workspace.AcquireGitCommonDirLock(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			var releaseLockOnce sync.Once
			releaseWorkspaceLock := func() {
				releaseLockOnce.Do(rawReleaseWorkspaceLock)
			}
			t.Cleanup(releaseWorkspaceLock)

			if tc.overrideGitDir {
				otherRepo := initWorkflowSourceRepo(t)
				if err := os.WriteFile(filepath.Join(otherRepo, "other.txt"), []byte("other\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runWorkflowSourceGit(t, otherRepo, "add", "other.txt")
				runWorkflowSourceGit(t, otherRepo, "commit", "-m", "other repo commit")
				t.Setenv("GIT_DIR", filepath.Join(otherRepo, ".git"))
			}

			prevLock := runnerSetupSourceLock
			t.Cleanup(func() { runnerSetupSourceLock = prevLock })

			waiting := make(chan struct{})
			acquired := make(chan struct{})
			var waitOnce sync.Once
			var acquireOnce sync.Once
			var lockedMu sync.Mutex
			var lockedDirs []string
			runnerSetupSourceLock = func(ctx context.Context, dir string) (func(), error) {
				lockedMu.Lock()
				lockedDirs = append(lockedDirs, dir)
				lockedMu.Unlock()
				waitOnce.Do(func() { close(waiting) })
				unlock, lockErr := prevLock(ctx, dir)
				if lockErr == nil {
					acquireOnce.Do(func() { close(acquired) })
				}
				return unlock, lockErr
			}

			setup := NewRunnerSetup("runner-lock", nil, nil)
			cfg := globalconfig.Project{
				ID:          "project-lock",
				Workdir:     repo,
				Workflow:    "WORKFLOW.md",
				WorkflowRef: "refs/heads/newer-setup",
			}

			cancelCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- setup.Prepare(cancelCtx, cfg)
			}()

			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("Prepare finished before waiting on shared lock: %v", err)
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}

			canceledCtx, cancelImmediate := context.WithCancel(t.Context())
			cancelImmediate()
			if _, lockErr := workspace.AcquireGitCommonDirLockForPath(canceledCtx, repoCommonDir); !errors.Is(lockErr, context.Canceled) {
				t.Fatalf("expected held shared lock to reject canceled acquisition, got %v", lockErr)
			}

			select {
			case <-acquired:
				t.Fatal("Prepare acquired source lock while workspace.AcquireGitCommonDirLock held it")
			default:
			}

			releaseWorkspaceLock()

			select {
			case <-acquired:
			case <-t.Context().Done():
				t.Fatal(t.Context().Err())
			}
			err = <-done
			if tc.setupFails {
				if err == nil {
					t.Fatal("Prepare succeeded despite failing setup hook")
				}
			} else if err != nil {
				t.Fatalf("Prepare failed after workspace lock release: %v", err)
			}

			lockedMu.Lock()
			gotLocked := append([]string(nil), lockedDirs...)
			lockedMu.Unlock()
			wantLocks := 1
			if tc.setupFails {
				wantLocks = 2
			}
			if len(gotLocked) != wantLocks {
				t.Fatalf("lock acquisition count = %d (%v), want %d", len(gotLocked), gotLocked, wantLocks)
			}
			for _, dir := range gotLocked {
				if dir != repoCommonDir {
					t.Fatalf("runnerSetupSourceLock target = %q, want selected repo common dir %q", dir, repoCommonDir)
				}
			}
		})
	}
}

func TestRunnerSetupReleasesSourceLockDuringCheckoutFilter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup filter integration test in -short mode")
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := initWorkflowSourceRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte("{\"version\":\"1.0.0\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runWorkflowSourceGit(t, repo, "add", "base.txt", "package.json")
	runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
	baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
	runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
	if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("exit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("setup.sh filter=signaled\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte("{\"version\":\"2.0.0\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh", ".gitattributes", "package.json")
	runWorkflowSourceGit(t, repo, "commit", "-m", "add filtered setup revision")
	runWorkflowSourceGit(t, repo, "checkout", baseHead)

	sigDir := t.TempDir()
	readyFIFO := filepath.Join(sigDir, "ready.fifo")
	releaseFIFO := filepath.Join(sigDir, "release.fifo")
	manifestOut := filepath.Join(sigDir, "manifest-out.json")
	if err := syscall.Mkfifo(readyFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(releaseFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	readyFD, err := os.OpenFile(readyFIFO, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	releaseFD, err := os.OpenFile(releaseFIFO, os.O_RDWR, 0)
	if err != nil {
		_ = readyFD.Close()
		t.Fatal(err)
	}
	var releaseOnce sync.Once
	releaseFilter := func() {
		releaseOnce.Do(func() {
			_, _ = releaseFD.WriteString("go\n")
			_ = releaseFD.Close()
		})
	}
	t.Cleanup(releaseFilter)

	filterScript := filepath.Join(sigDir, "signaled-filter.sh")
	filterBody := strings.Join([]string{
		"#!/bin/sh",
		"set -eu",
		"printf 'ready\\n' > " + readyFIFO,
		"IFS= read -r _ < " + releaseFIFO,
		"cat >/dev/null",
		"printf '#!/bin/sh\\nset -eu\\ncp package.json %s\\n' '" + manifestOut + "'",
	}, "\n") + "\n"
	if err := os.WriteFile(filterScript, []byte(filterBody), 0o700); err != nil {
		t.Fatal(err)
	}
	runWorkflowSourceGit(t, repo, "config", "filter.signaled.smudge", filterScript)
	runWorkflowSourceGit(t, repo, "config", "filter.signaled.required", "true")

	filterStarted := make(chan struct{})
	go func() {
		var buf [8]byte
		_, _ = readyFD.Read(buf[:])
		close(filterStarted)
	}()
	t.Cleanup(func() {
		_, _ = readyFD.WriteString("stop\n")
		<-filterStarted
		_ = readyFD.Close()
	})

	localStore := &memoryRunnerSetupStore{}
	setup := NewRunnerSetup("runner-filter-lock", localStore, nil)
	cfg := globalconfig.Project{
		ID:          "project-filter-lock",
		Workdir:     repo,
		Workflow:    "WORKFLOW.md",
		WorkflowRef: "refs/heads/newer-setup",
	}

	done := make(chan error, 1)
	go func() {
		done <- setup.Prepare(t.Context(), cfg)
	}()

	select {
	case <-filterStarted:
	case err := <-done:
		t.Fatalf("Prepare finished before checkout filter started: %v", err)
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}

	unlock, lockErr := workspace.AcquireGitCommonDirLock(t.Context(), repo)
	if lockErr != nil {
		t.Fatalf("AcquireGitCommonDirLock while checkout filter was running: %v", lockErr)
	}
	unlock()

	releaseFilter()

	if err := <-done; err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	gotManifest, err := os.ReadFile(manifestOut)
	if err != nil {
		t.Fatalf("materialized setup hook did not write manifest output: %v", err)
	}
	if string(gotManifest) != "{\"version\":\"2.0.0\"}\n" {
		t.Fatalf("materialized setup hook manifest = %q, want %q", string(gotManifest), "{\"version\":\"2.0.0\"}\n")
	}
	if err := setup.Prepare(t.Context(), cfg); err != nil {
		t.Fatalf("second Prepare() reuse error = %v", err)
	}
}

func TestRunnerSetupReleasesSourceLockWhenDeletingRetiredCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner setup retirement integration test in -short mode")
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	for _, tc := range []struct {
		name           string
		replaceRev     bool
		expectErr      bool
		wantWorktrees  int
		expectedMarker string
		expectedBody   string
	}{
		{
			name:           "replace existing checkout on revision change",
			replaceRev:     true,
			wantWorktrees:  1,
			expectedMarker: filepath.Join("worktree", "node_modules", "pkg", "index.js"),
			expectedBody:   "v1\n",
		},
		{
			name:           "cleanup managed checkout after failing hook",
			expectErr:      true,
			wantWorktrees:  0,
			expectedMarker: filepath.Join("worktree", "node_modules", "failed", "index.js"),
			expectedBody:   "failed\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initWorkflowSourceRepo(t)
			if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runWorkflowSourceGit(t, repo, "add", "base.txt")
			runWorkflowSourceGit(t, repo, "commit", "-m", "base commit")
			baseHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
			runWorkflowSourceGit(t, repo, "checkout", "-b", "newer-setup")
			if err := os.WriteFile(filepath.Join(repo, "WORKFLOW.md"), []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.replaceRev {
				if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("#!/bin/sh\nset -eu\nmkdir -p node_modules/pkg\nprintf 'v1\\n' > node_modules/pkg/index.js\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(filepath.Join(repo, "setup.sh"), []byte("#!/bin/sh\nset -eu\nmkdir -p node_modules/failed\nprintf 'failed\\n' > node_modules/failed/index.js\nexit 1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runWorkflowSourceGit(t, repo, "add", "WORKFLOW.md", "setup.sh")
			runWorkflowSourceGit(t, repo, "commit", "-m", "initial setup revision")
			runWorkflowSourceGit(t, repo, "checkout", baseHead)

			repoCommonDir, err := runnerSetupGitCommonDir(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}

			setup := NewRunnerSetup("runner-retire-lock", nil, nil)
			cfg := globalconfig.Project{
				ID:          "project-retire-lock",
				Workdir:     repo,
				Workflow:    "WORKFLOW.md",
				WorkflowRef: "refs/heads/newer-setup",
			}

			if tc.replaceRev {
				if err := setup.Prepare(t.Context(), cfg); err != nil {
					t.Fatalf("initial Prepare() error = %v", err)
				}
				updateDir := filepath.Join(t.TempDir(), "update-ref")
				runWorkflowSourceGit(t, repo, "worktree", "add", updateDir, "newer-setup")
				if err := os.WriteFile(filepath.Join(updateDir, "rev2.txt"), []byte("rev2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(updateDir, "setup.sh"), []byte("#!/bin/sh\nset -eu\ntest -f rev2.txt\nmkdir -p node_modules/pkg\nprintf 'v2\\n' > node_modules/pkg/index.js\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runWorkflowSourceGit(t, updateDir, "add", "rev2.txt", "setup.sh")
				runWorkflowSourceGit(t, updateDir, "commit", "-m", "second setup revision")
				runWorkflowSourceGit(t, repo, "worktree", "remove", "--force", updateDir)
			}

			prevLock := runnerSetupSourceLock
			prevRemove := runnerSetupRemoveRetiredTree
			t.Cleanup(func() {
				runnerSetupSourceLock = prevLock
				runnerSetupRemoveRetiredTree = prevRemove
			})

			var lockHeld atomic.Int32
			runnerSetupSourceLock = func(ctx context.Context, dir string) (func(), error) {
				unlock, lockErr := prevLock(ctx, dir)
				if lockErr != nil {
					return nil, lockErr
				}
				lockHeld.Add(1)
				var once sync.Once
				return func() {
					once.Do(func() {
						lockHeld.Add(-1)
						unlock()
					})
				}, nil
			}

			var retiredRemovals atomic.Int32
			var observedMarker atomic.Bool
			var lockWasHeld atomic.Bool
			var lockProbeErr error
			runnerSetupRemoveRetiredTree = func(path string) error {
				retiredRemovals.Add(1)
				if lockHeld.Load() != 0 {
					lockWasHeld.Store(true)
				} else {
					unlockProbe, err := workspace.AcquireGitCommonDirLockForPath(t.Context(), repoCommonDir)
					if err != nil {
						lockProbeErr = err
					} else {
						unlockProbe()
					}
				}
				if got, err := os.ReadFile(filepath.Join(path, tc.expectedMarker)); err == nil && string(got) == tc.expectedBody {
					observedMarker.Store(true)
				}
				return prevRemove(path)
			}

			err = setup.Prepare(t.Context(), cfg)
			if tc.expectErr {
				if err == nil {
					t.Fatal("Prepare() succeeded despite failing setup hook")
				}
			} else if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}

			if got := retiredRemovals.Load(); got != 1 {
				t.Fatalf("retired tree removals = %d, want 1", got)
			}
			if lockWasHeld.Load() {
				t.Fatal("runnerSetupRemoveRetiredTree ran while repository common-dir lock was held")
			}
			if lockProbeErr != nil {
				t.Fatalf("AcquireGitCommonDirLockForPath during retired tree removal failed: %v", lockProbeErr)
			}
			if !observedMarker.Load() {
				t.Fatalf("retired tree did not contain expected previous installation %q", tc.expectedMarker)
			}

			worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain")
			if got := strings.Count(worktrees, "detent-runner-setup-"); got != tc.wantWorktrees {
				t.Fatalf("managed setup worktree count = %d, want %d:\n%s", got, tc.wantWorktrees, worktrees)
			}
			if retiring, err := filepath.Glob(filepath.Join(repoCommonDir, "*.retiring-*")); err != nil || len(retiring) != 0 {
				t.Fatalf("retired checkout directories remained: %v (err=%v)", retiring, err)
			}
			if tc.replaceRev {
				managedDir := runnerSetupManagedWorktreeDir(repoCommonDir, "runner-retire-lock", "project-retire-lock")
				got, err := os.ReadFile(filepath.Join(managedDir, "node_modules", "pkg", "index.js"))
				if err != nil || string(got) != "v2\n" {
					t.Fatalf("replaced checkout dependency = %q, err = %v; want v2", got, err)
				}
			}
		})
	}
}
