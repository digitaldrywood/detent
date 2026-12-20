package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
)

func TestDoctorProjectDefinitionLayouts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		legacy     bool
		split      bool
		promptOnly bool
		wantStatus doctorStatus
		wantLayout string
		wantFix    bool
	}{
		{name: "legacy", legacy: true, wantStatus: doctorWarn, wantLayout: "legacy", wantFix: true},
		{name: "split", split: true, wantStatus: doctorOK, wantLayout: "split"},
		{name: "mixed", legacy: true, split: true, wantStatus: doctorFail, wantLayout: "mixed"},
		{name: "incomplete", promptOnly: true, wantStatus: doctorFail, wantLayout: "incomplete"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sourceRoot := t.TempDir()
			definitionRoot := filepath.Join(t.TempDir(), "external-definition")
			if err := os.MkdirAll(definitionRoot, 0o755); err != nil {
				t.Fatalf("MkdirAll() error = %v", err)
			}
			workflowPath := filepath.Join(definitionRoot, "WORKFLOW.md")
			configRaw := doctorProjectDefinitionConfig(t, sourceRoot)
			workflowRaw := []byte("Portable agent direction.\n")
			if tt.legacy {
				workflowRaw = append([]byte("---\n"), configRaw...)
				workflowRaw = append(workflowRaw, "---\nPortable agent direction.\n"...)
			}
			if err := os.WriteFile(workflowPath, workflowRaw, 0o644); err != nil {
				t.Fatalf("WriteFile(WORKFLOW.md) error = %v", err)
			}
			if tt.split {
				detentRaw := append([]byte("schema: 1\n"), configRaw...)
				if err := os.WriteFile(filepath.Join(definitionRoot, "detent.yaml"), detentRaw, 0o644); err != nil {
					t.Fatalf("WriteFile(detent.yaml) error = %v", err)
				}
			}

			deps := successfulDoctorDeps()
			deps.loadWorkflow = workflowconfig.LoadWorkflow
			checks := checkDoctorProject(context.Background(), globalconfig.Project{
				ID:       "alpha",
				Workflow: workflowPath,
				Workdir:  sourceRoot,
			}, deps, RuntimeSecret{}, false)
			if len(checks) == 0 {
				t.Fatal("checkDoctorProject() returned no checks")
			}
			check := checks[0]
			if check.Status != tt.wantStatus {
				t.Fatalf("status = %s, want %s; detail = %s", check.Status, tt.wantStatus, check.Detail)
			}
			if check.ProjectDefinition == nil {
				t.Fatal("ProjectDefinition = nil")
			}
			if check.ProjectDefinition.Layout != tt.wantLayout {
				t.Fatalf("layout = %q, want %q", check.ProjectDefinition.Layout, tt.wantLayout)
			}
			if (check.ProjectDefinition.FixCommand != "") != tt.wantFix {
				t.Fatalf("FixCommand = %q, want present=%t", check.ProjectDefinition.FixCommand, tt.wantFix)
			}
			if tt.wantFix && !strings.Contains(check.Hint, "detent fix workflow-layout --workflow") {
				t.Fatalf("Hint = %q, want exact fix command", check.Hint)
			}

			report := doctorReport{Checks: []doctorCheck{check}}
			var pretty bytes.Buffer
			if err := writeDoctorReport(&pretty, report); err != nil {
				t.Fatalf("writeDoctorReport() error = %v", err)
			}
			if !strings.Contains(pretty.String(), "layout="+tt.wantLayout) {
				t.Fatalf("pretty output = %q, want layout", pretty.String())
			}
			raw, err := json.Marshal(newDoctorOutputReport(report))
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if !strings.Contains(string(raw), `"layout":"`+tt.wantLayout+`"`) {
				t.Fatalf("JSON output = %s, want layout", raw)
			}
		})
	}
}

func doctorProjectDefinitionConfig(t *testing.T, sourceRoot string) []byte {
	t.Helper()
	cfg := validDoctorWorkflow(sourceRoot)
	cfg.Agent.MaxTurns = 0
	cfg.Gate.Validator.MinScore = 0
	cfg.Gate.Validator.MaxAttempts = 0
	cfg.Gate.SecurityAudit.MaxAttempts = 0
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	return raw
}

func TestDoctorSandboxPolicySource(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"{type: invalid}", "{networkAccess: false}"} {
		for _, filename := range []string{"detent.yaml", "detent.local.yaml"} {
			t.Run(filename+policy, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				workflowPath := filepath.Join(dir, "WORKFLOW.md")
				for name, body := range map[string]string{
					"WORKFLOW.md": "Instructions.\n",
					"detent.yaml": "schema: 1\ntracker:\n  kind: hub_native\n",
				} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				source := filepath.Join(dir, filename)
				if err := os.WriteFile(source, []byte("schema: 1\ncodex:\n  thread_sandbox: ''\n  turn_sandbox_policy: "+policy+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				deps := successfulDoctorDeps()
				deps.loadWorkflow = workflowconfig.LoadWorkflow
				checks := checkDoctorProject(t.Context(), globalconfig.Project{ID: "alpha", Workflow: workflowPath, Workdir: dir}, deps, RuntimeSecret{}, false)
				if len(checks) == 0 || checks[0].Status != doctorFail || !strings.Contains(checks[0].Detail, source) || !strings.Contains(checks[0].Detail, "turn_sandbox_policy.type") {
					t.Fatalf("checks = %#v, want invalid sandbox policy failure naming %s", checks, source)
				}
			})
		}
	}

}
