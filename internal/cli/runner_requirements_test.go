package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/requirements"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestRunnerProjectsEvaluateRequirementsIsolationAndRecovery(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "WORKFLOW.md"), []byte("Run the task.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dirA, "detent.yaml"), []byte(`schema: 1
tracker:
  kind: hub_native
requirements:
  os: [darwin, linux]
  tools:
    - name: initdb
      os: [darwin, linux]
      install:
        darwin: "brew install postgresql@18"
        linux: "sudo apt-get install -y postgresql"
    - name: wine64
      os: [linux]
      arch: [amd64]
      install:
        linux: "sudo apt-get install -y wine64"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "detent.yaml"), []byte(`schema: 1
tracker:
  kind: hub_native
`), 0o644); err != nil {
		t.Fatal(err)
	}

	var initdbInstalled atomic.Bool
	cfg := globalconfig.Config{
		Client: globalconfig.HubClient{
			NativeProjects: map[string]string{
				"project-a": "prj_a",
				"project-b": "prj_b",
			},
		},
		Projects: []globalconfig.Project{
			{ID: "project-a", Workdir: dirA, Workflow: filepath.Join(dirA, "WORKFLOW.md")},
			{ID: "project-b", Workdir: dirB, Workflow: filepath.Join(dirB, "WORKFLOW.md")},
		},
	}
	p := &runnerProjects{
		cfg: cfg,
		requirementsEval: &requirements.Evaluator{
			GOOS:   "darwin",
			GOARCH: "arm64",
			LookPath: func(file string) (string, error) {
				if file == "initdb" && initdbInstalled.Load() {
					return "/opt/homebrew/bin/initdb", nil
				}
				return "", errors.New("not found")
			},
			RunVersion: func(context.Context, string, ...string) (string, error) {
				return "", nil
			},
		},
	}

	p.evaluateRequirements(t.Context(), cfg)
	if !p.projectRequirementsBlocked("project-a") || !p.projectRequirementsBlocked("prj_a") {
		t.Fatal("project-a should be blocked while initdb is missing")
	}
	if p.projectRequirementsBlocked("project-b") || p.projectRequirementsBlocked("prj_b") {
		t.Fatal("project-b should remain claimable")
	}
	problems := p.reportedProblems()
	if err := runnerauth.ValidateReportedProblems(problems); err != nil {
		t.Fatalf("ValidateReportedProblems() = %v", err)
	}
	if len(problems) != 1 || problems[0].Code != "tool_missing" || problems[0].ProjectID != "prj_a" || problems[0].Subject != "initdb" || problems[0].FixCommand != "brew install postgresql@18" {
		t.Fatalf("reportedProblems() = %+v, want single darwin initdb tool_missing problem", problems)
	}

	initdbInstalled.Store(true)
	p.evaluateRequirements(t.Context(), cfg)
	if p.projectRequirementsBlocked("project-a") {
		t.Fatal("project-a should clear refusal after initdb is installed")
	}
	if got := p.reportedProblems(); len(got) != 0 {
		t.Fatalf("reportedProblems() after recovery = %+v, want empty", got)
	}
}
