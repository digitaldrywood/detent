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
