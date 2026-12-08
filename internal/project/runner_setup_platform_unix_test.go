//go:build !windows

package project

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
)

func TestRunnerSetupLifecycle(t *testing.T) {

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
			outputRoot := root
			if ref {
				outputRoot = t.TempDir()
			}
			tracePath := filepath.Join(outputRoot, "trace")
			toolsDir := filepath.Join(outputRoot, "tools")
			setupCLI := filepath.Join(toolsDir, "setup-cli")
			script := "printf 'run\\n' >> " + tracePath + "\nmkdir -p " + toolsDir + "\nprintf '#!/bin/sh\\nprintf cli-ready' > " + setupCLI + "\nchmod +x " + setupCLI + "\n"
			if !ref {
				script = "printf 'run\\n' >> trace\nmkdir -p tools\nprintf '#!/bin/sh\\nprintf cli-ready' > tools/setup-cli\nchmod +x tools/setup-cli\n"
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
				content, err := os.ReadFile(tracePath)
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
				output, err := exec.CommandContext(t.Context(), setupCLI).Output()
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
			failScript := "printf 'failure\\n' >> trace\nexit 7\n"
			if ref {
				failScript = "printf 'failure\\n' >> " + tracePath + "\nexit 7\n"
			}
			write(failScript)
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
				if _, err := os.Stat(filepath.Join(root, ".git", "detent-runner-setup")); !os.IsNotExist(err) {
					t.Fatalf("stateless setup created a reusable local receipt: %v", err)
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
}

func (m *memoryRunnerSetupStore) ProjectRunnerSetupHash(_ context.Context, runnerID, projectID string) (string, error) {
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
		{name: "legacy non-checkout workdir with source_root", mode: "legacy_source_root"},
		{name: "legacy non-checkout workdir via workflow path", mode: "legacy_workflow_path"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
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

			helperScript := "#!/bin/sh\nset -eu\nif [ ! -f package.json ]; then echo 'MODULE_NOT_FOUND: package.json' >&2; exit 1; fi\ncat package.json > " + manifestOut + "\nprintf 'run\\n' >> " + traceFile + "\n"
			hookScript := "#!/bin/sh\nset -eu\nif [ ! -f tools/scripts/runner-setup.ts ]; then echo 'MODULE_NOT_FOUND: tools/scripts/runner-setup.ts' >&2; exit 1; fi\nsh tools/scripts/runner-setup.ts\n"

			var cfg globalconfig.Project
			var dirtyFile string
			var expectedHead string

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
				writeFile(repo, "WORKFLOW.md", "---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: tools/scripts/runner-setup.sh\n  shell: sh\n---\nRun work.\n")
				writeFile(repo, "package.json", `{"name":"example","version":"2.0.0"}`)
				writeFile(repo, "tools/scripts/runner-setup.ts", helperScript)
				writeFile(repo, "tools/scripts/runner-setup.sh", hookScript)
				cfg = globalconfig.Project{
					ID:       "project-legacy-workflow-path",
					Workdir:  workspacesDir,
					Workflow: filepath.Join(repo, "WORKFLOW.md"),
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
			gotTrace, err := os.ReadFile(traceFile)
			if err != nil || strings.Count(string(gotTrace), "\n") != 1 {
				t.Fatalf("first setup runs = %q, err = %v; want 1", gotTrace, err)
			}

			if err := setup.Prepare(t.Context(), cfg); err != nil {
				t.Fatalf("second Prepare failed: %v", err)
			}
			gotTrace, err = os.ReadFile(traceFile)
			if err != nil || strings.Count(string(gotTrace), "\n") != 1 {
				t.Fatalf("reused setup runs = %q, err = %v; want 1", gotTrace, err)
			}

			if expectedHead != "" {
				actualHead := strings.TrimSpace(runWorkflowSourceGit(t, repo, "rev-parse", "HEAD"))
				if actualHead != expectedHead {
					t.Fatalf("stale checkout HEAD mutated: got %s, want %s", actualHead, expectedHead)
				}
				if dirty, err := os.ReadFile(dirtyFile); err != nil || string(dirty) != "keep-me\n" {
					t.Fatalf("dirty file in stale checkout was modified: %q, err = %v", dirty, err)
				}
				if worktrees := runWorkflowSourceGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(worktrees, "detent-runner-setup-") {
					t.Fatalf("temporary setup worktree leaked: %s", worktrees)
				}
			}
		})
	}
}

func TestRunnerSetupRetainsBoundedRedactedDiagnostics(t *testing.T) {
	root := t.TempDir()
	cfg := globalconfig.Project{ID: "project-diag", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md")}
	if err := os.WriteFile(cfg.Workflow, []byte("---\ntracker:\n  kind: hub_native\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	githubToken := "ghp_" + strings.Repeat("1234567890abcdef", 2)
	script := strings.Join([]string{
		"i=0; while [ $i -lt 200 ]; do printf 'noise line %04d padding padding padding\\n' \"$i\"; i=$((i+1)); done",
		"echo 'Authorization: Bearer top-secret-bearer-value' >&2",
		"echo 'GITHUB_TOKEN=" + githubToken + "' >&2",
		"echo 'clone https://alice:superpass@example.com/org/repo.git' >&2",
		"echo 'clone https://tokenonlysecret@example.com/org/repo.git' >&2",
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
	if !strings.Contains(msg, "MODULE_NOT_FOUND") {
		t.Fatalf("error missing diagnostic tail: %q", msg)
	}
	if len(msg) > 2500 {
		t.Fatalf("error output not bounded: len=%d", len(msg))
	}
	for _, secret := range []string{"top-secret-bearer-value", githubToken, "superpass", "tokenonlysecret"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("error leaked secret %q: %q", secret, msg)
		}
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log leaked secret %q: %s", secret, logs.String())
		}
	}
	if !strings.Contains(logs.String(), "MODULE_NOT_FOUND") || !strings.Contains(logs.String(), `"attribution":"instance"`) {
		t.Fatalf("log missing instance diagnostic: %s", logs.String())
	}
}
