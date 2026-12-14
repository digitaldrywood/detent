//go:build !windows

package project

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
)

func TestLoadWorkflowWithSymlinkedSourceRoot(t *testing.T) {
	t.Parallel()

	repo, err := filepath.EvalSymlinks(initWorkflowSourceRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(repo, "WORKFLOW.md")
	writeWorkflowSourceFile(t, workflow, "from ref")
	docs := filepath.Join(repo, "docs")
	if err := os.Mkdir(docs, 0o700); err != nil {
		t.Fatal(err)
	}
	writeWorkflowSourceFile(t, filepath.Join(docs, "WORKFLOW.md"), "from ref")
	runWorkflowSourceGit(t, repo, "add", "docs/WORKFLOW.md")
	commitWorkflowSourceRepo(t, repo, "initial workflow")
	if err := os.RemoveAll(docs); err != nil {
		t.Fatal(err)
	}

	alias := filepath.Join(t.TempDir(), "linked-checkout")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeWorkflowSourceFile(t, filepath.Join(outside, "WORKFLOW.md"), "outside checkout")
	if err := os.Symlink(outside, filepath.Join(repo, "linked-outside")); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(outside, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nested, filepath.Join(repo, "linked-nested")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(workflow, filepath.Join(repo, "renamed.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("renamed.md", workflow); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, root, workflow string
		wantErr              error
	}{
		{name: "workflow under symlink root", root: alias, workflow: filepath.Join(alias, "WORKFLOW.md")},
		{name: "workflow under real root", root: alias, workflow: workflow},
		{name: "real root with stored symlink path", root: repo, workflow: filepath.Join(alias, "WORKFLOW.md")},
		{name: "ref-only workflow under symlink path", root: repo, workflow: filepath.Join(alias, "docs", "WORKFLOW.md")},
		{name: "absolute symlink escape", root: alias, workflow: filepath.Join(alias, "linked-outside", "WORKFLOW.md"), wantErr: errUnsafeWorkflowPath},
		{name: "relative symlink escape", root: alias, workflow: filepath.Join("linked-outside", "WORKFLOW.md"), wantErr: errUnsafeWorkflowPath},
		{name: "missing file through symlink escape", root: alias, workflow: filepath.Join("linked-outside", "missing", "WORKFLOW.md"), wantErr: errUnsafeWorkflowPath},
		{name: "parent traversal", root: alias, workflow: filepath.Join("..", "WORKFLOW.md"), wantErr: errUnsafeWorkflowPath},
		{name: "parent traversal inside checkout", root: alias, workflow: "directory/../WORKFLOW.md"},
		{name: "absolute symlink parent traversal", root: alias, workflow: alias + "/linked-nested/../WORKFLOW.md", wantErr: errUnsafeWorkflowPath},
		{name: "relative symlink parent traversal", root: alias, workflow: "linked-nested/../WORKFLOW.md", wantErr: errUnsafeWorkflowPath},
		{name: "missing workflow after symlink parent traversal", root: alias, workflow: "linked-nested/../docs/WORKFLOW.md", wantErr: errUnsafeWorkflowPath},
		{name: "source root symlink parent traversal", root: alias + "/linked-nested/..", workflow: "WORKFLOW.md", wantErr: errUnsafeWorkflowPath},
	} {
		t.Run(test.name, func(t *testing.T) {
			workflow, err := LoadWorkflow(globalconfig.Project{Workdir: test.root, Workflow: test.workflow, WorkflowRef: "HEAD"})
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("LoadWorkflow() error = %v, want %v", err, test.wantErr)
			}
			if err == nil && strings.TrimSpace(workflow.Prompt) != "from ref" {
				t.Fatalf("Prompt = %q, want from ref", workflow.Prompt)
			}
		})
	}
}

func TestGitRefWorkflowLocalOverlayContainment(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, overlay string
		outsideDir    bool
	}{
		{name: "workflow directory leaves and reenters checkout", overlay: "WORKFLOW.local.md", outsideDir: true},
		{name: "workflow overlay symlink", overlay: "WORKFLOW.local.md"},
		{name: "local definition symlink", overlay: "detent.local.yaml"},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo, err := filepath.EvalSymlinks(initWorkflowSourceRepo(t))
			if err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(t.TempDir(), "linked-checkout")
			if err := os.Symlink(repo, alias); err != nil {
				t.Fatal(err)
			}
			docs := filepath.Join(repo, "docs")
			if err := os.Mkdir(docs, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{
				"WORKFLOW.md": "committed workflow\n",
				"detent.yaml": "schema: 1\ntracker:\n  kind: hub_native\n",
			} {
				if err := os.WriteFile(filepath.Join(docs, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			runWorkflowSourceGit(t, repo, "add", "docs")
			runWorkflowSourceGit(t, repo, "commit", "-m", "add Git-ref workflow")

			outside := t.TempDir()
			externalOverlay := filepath.Join(outside, test.overlay)
			content := "external direction\n"
			if test.overlay == "detent.local.yaml" {
				content = "schema: 1\npolling:\n  interval_ms: 90000\n"
			}
			if err := os.WriteFile(externalOverlay, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.outsideDir {
				insideWorkflow := filepath.Join(repo, "WORKFLOW.md")
				if err := os.Rename(filepath.Join(docs, "WORKFLOW.md"), insideWorkflow); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(docs); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(insideWorkflow, filepath.Join(outside, "WORKFLOW.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, docs); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(externalOverlay, filepath.Join(docs, test.overlay)); err != nil {
				t.Fatal(err)
			}

			cfg := globalconfig.Project{Workdir: repo, Workflow: filepath.Join(alias, "docs", "WORKFLOW.md"), WorkflowRef: "HEAD"}
			source, err := newWorkflowGitRefSource(cfg)
			if err != nil {
				t.Fatal(err)
			}
			committed, _, err := source.loadSource(t.Context(), false)
			if err != nil || strings.TrimSpace(committed.Prompt) != "committed workflow" {
				t.Fatalf("committed workflow prompt = %q, error = %v", committed.Prompt, err)
			}
			if _, err := LoadWorkflowContext(t.Context(), cfg); !errors.Is(err, errUnsafeWorkflowPath) {
				t.Fatalf("LoadWorkflowContext() error = %v, want %v", err, errUnsafeWorkflowPath)
			}
		})
	}
}
