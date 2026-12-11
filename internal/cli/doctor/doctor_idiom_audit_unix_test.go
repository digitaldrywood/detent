//go:build unix

package doctor

import (
	"path/filepath"
	"syscall"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/gate"
)

func TestReadConfinedRegularFileDoesNotBlockOnFIFO(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fifoPath := filepath.Join(root, "Makefile")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	data, _, status := readConfinedRegularFile(root, fifoPath, maxMakefileBytes)
	if status != confinedFileUnverifiable || len(data) != 0 {
		t.Fatalf("fifo read = (len=%d, status=%d), want unverifiable with empty data", len(data), status)
	}

	writeRepoFile(t, root, "detent.yaml", "schema: 1\ntracker:\n  kind: hub_native\ngate:\n  kind: command\n  run: make verify\n  validator:\n    enabled: true\n")
	writeRepoFile(t, root, "WORKFLOW.md", "Complete the task.\n")

	cfg := workflowconfig.Default()
	cfg.Tracker.Kind = workflowconfig.TrackerHubNative
	cfg.Workspace.SourceRoot = root
	cfg.Gate.Kind = gate.KindCommand
	cfg.Gate.Run = "make verify"
	cfg.Gate.Validator.Enabled = true

	wf := workflowconfig.Workflow{
		Config: cfg,
		Prompt: "Complete the task.",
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
	check := CheckProjectIdiomAlignment(t.Context(), "example", project, wf, nil)
	if check.Status != OK {
		t.Fatalf("status = %q, want OK for unverifiable FIFO Makefile (detail=%q)", check.Status, check.Detail)
	}
}
