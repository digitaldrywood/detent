//go:build unix

package doctor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

	dirRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer dirRoot.Close()

	type openResult struct {
		file *os.File
		err  error
	}
	ch := make(chan openResult, 1)
	go func() {
		f, openErr := openConfinedFileNonBlocking(dirRoot, "Makefile")
		ch <- openResult{file: f, err: openErr}
	}()

	guard := time.NewTimer(2 * time.Second)
	defer guard.Stop()
	var res openResult
	select {
	case res = <-ch:
	case <-guard.C:
		if w, openErr := os.OpenFile(fifoPath, os.O_WRONLY, 0); openErr == nil {
			_ = w.Close()
		}
		res = <-ch
		if res.file != nil {
			_ = res.file.Close()
		}
		t.Fatalf("openConfinedFileNonBlocking blocked on FIFO without a writer")
	}
	if res.err != nil {
		t.Fatalf("openConfinedFileNonBlocking on FIFO: %v", res.err)
	}
	st, err := res.file.Stat()
	_ = res.file.Close()
	if err != nil || st.Mode().IsRegular() {
		t.Fatalf("FIFO stat = (%v, %v), want non-regular mode", st, err)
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
