package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/selector"
)

func TestCheckDoctorClaudeCodeUsesVersionAndHint(t *testing.T) {
	t.Parallel()

	var gotArgs []string
	got := checkDoctorClaudeCode(context.Background(), doctorDeps{
		resolveCommandOnPath: func(_ string, binary string) (string, error) {
			if binary != "claude" {
				t.Fatalf("resolveCommandOnPath(%q), want claude", binary)
			}
			return "/usr/bin/claude", nil
		},
		runCommandInDir: func(_ context.Context, _ string, environment []string, path string, args ...string) error {
			if path != "/usr/bin/claude" {
				t.Fatalf("runCommandInDir path = %q, want /usr/bin/claude", path)
			}
			if !slices.Equal(environment, []string{"PATH=/usr/bin"}) {
				t.Fatalf("environment = %#v, want selected PATH", environment)
			}
			gotArgs = append([]string{}, args...)
			return errors.New("not logged in")
		},
	}, doctorBinaryEnvironment{Source: doctorBinaryPathSourceDoctor, CheckedPath: "/usr/bin", DoctorPath: "/usr/bin"})

	if got.Status != doctorFail {
		t.Fatalf("Status = %s, want %s", got.Status, doctorFail)
	}
	if !slices.Equal(gotArgs, []string{"--version"}) {
		t.Fatalf("runCommand args = %#v, want --version", gotArgs)
	}
	if !strings.Contains(got.Hint, "Install Claude Code and run `detent hub runner login claude` to log in (or set ANTHROPIC_API_KEY).") {
		t.Fatalf("Hint = %q, want Claude Code install/login hint", got.Hint)
	}
}

func TestCheckDoctorCodexRequiresInitializeHandshake(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		versionErr    error
		initializeErr error
		wantStatus    doctorStatus
		wantDetail    string
		wantProbes    int
	}{
		{
			name:       "version failure skips initialize",
			versionErr: errors.New("version failed"),
			wantStatus: doctorFail,
			wantDetail: "version failed",
		},
		{
			name:          "initialize failure includes diagnostics",
			initializeErr: errors.New("exit status 23: stderr: broken launch environment"),
			wantStatus:    doctorFail,
			wantDetail:    "broken launch environment",
			wantProbes:    1,
		},
		{
			name:       "initialize success",
			wantStatus: doctorOK,
			wantDetail: "completed an app-server initialize handshake",
			wantProbes: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			probes := 0
			check := checkDoctorCodex(context.Background(), doctorDeps{
				resolveCommandOnPath: func(_ string, binary string) (string, error) {
					if binary != "codex" {
						t.Fatalf("resolveCommandOnPath(%q), want codex", binary)
					}
					return "/usr/bin/codex", nil
				},
				runCommandInDir: func(_ context.Context, _ string, environment []string, path string, args ...string) error {
					if path != "/usr/bin/codex" || !slices.Equal(args, []string{"--version"}) {
						t.Fatalf("runCommandInDir(%q, %#v), want codex --version", path, args)
					}
					if !slices.Equal(environment, []string{"PATH=/usr/bin"}) {
						t.Fatalf("environment = %#v, want selected PATH", environment)
					}
					return tt.versionErr
				},
				codexInitialize: func(_ context.Context, path string, environment []string) error {
					probes++
					if path != "/usr/bin/codex" {
						t.Fatalf("codexInitialize(%q), want /usr/bin/codex", path)
					}
					if !slices.Equal(environment, []string{"PATH=/usr/bin"}) {
						t.Fatalf("initialize environment = %#v, want selected PATH", environment)
					}
					return tt.initializeErr
				},
			}, doctorBinaryEnvironment{Source: doctorBinaryPathSourceDoctor, CheckedPath: "/usr/bin", DoctorPath: "/usr/bin"})
			if check.Status != tt.wantStatus || !strings.Contains(check.Detail, tt.wantDetail) {
				t.Fatalf("check = %#v, want %s containing %q", check, tt.wantStatus, tt.wantDetail)
			}
			if probes != tt.wantProbes {
				t.Fatalf("initialize probes = %d, want %d", probes, tt.wantProbes)
			}
		})
	}
}

func TestRunDoctorAgentBinaryChecksFollowWorkflowBackends(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		projects     []string
		workflows    map[string]workflowconfig.Config
		loadErrors   map[string]error
		wantChecks   []string
		wantMissing  []string
		wantCommands []string
	}{
		{
			name:     "codex only keeps existing codex check",
			projects: []string{"alpha"},
			workflows: map[string]workflowconfig.Config{
				"alpha/WORKFLOW.md": validDoctorWorkflow("/alpha"),
			},
			wantChecks:   []string{"codex binary"},
			wantMissing:  []string{"claude binary"},
			wantCommands: []string{"codex --version"},
		},
		{
			name:     "claude only checks claude",
			projects: []string{"alpha"},
			workflows: map[string]workflowconfig.Config{
				"alpha/WORKFLOW.md": validDoctorWorkflowWithBackends("/alpha", doctorClaudeCodeAgentBackend("claude-worker")),
			},
			wantChecks:   []string{"claude binary"},
			wantMissing:  []string{"codex binary"},
			wantCommands: []string{"claude --version"},
		},
		{
			name:       "pi only checks pi",
			projects:   []string{"alpha"},
			workflows:  map[string]workflowconfig.Config{"alpha/WORKFLOW.md": validDoctorWorkflowWithBackends("/alpha", workflowconfig.AgentBackend{ID: "pi", Kind: workflowconfig.AgentBackendPiAgent, Protocol: "rpc", Command: "pi"})},
			wantChecks: []string{"pi binary"}, wantMissing: []string{"codex binary", "claude binary"}, wantCommands: []string{"pi --version"},
		},
		{
			name:     "mixed backends are deduplicated",
			projects: []string{"alpha", "beta"},
			workflows: map[string]workflowconfig.Config{
				"alpha/WORKFLOW.md": validDoctorWorkflowWithBackends("/alpha", doctorCodexAgentBackend("codex-worker"), doctorClaudeCodeAgentBackend("claude-worker")),
				"beta/WORKFLOW.md":  validDoctorWorkflowWithBackends("/beta", doctorClaudeCodeAgentBackend("claude-worker")),
			},
			wantChecks:   []string{"codex binary", "claude binary"},
			wantCommands: []string{"claude --version", "codex --version"},
		},
		{
			name:     "falls back to codex when workflows cannot load",
			projects: []string{"alpha"},
			loadErrors: map[string]error{
				"alpha/WORKFLOW.md": errors.New("missing workflow"),
			},
			wantChecks:   []string{"codex binary"},
			wantMissing:  []string{"claude binary"},
			wantCommands: []string{"codex --version"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			configPath := filepath.Join(t.TempDir(), "global.yaml")
			global := validDoctorGlobalWithProjects(configPath, tt.projects...)
			deps := successfulDoctorDeps()
			deps.loadWorkflow = func(path string) (workflowconfig.Workflow, error) {
				if err := tt.loadErrors[path]; err != nil {
					return workflowconfig.Workflow{}, err
				}
				workflow, ok := tt.workflows[path]
				if !ok {
					return workflowconfig.Workflow{}, errors.New("unexpected workflow path: " + path)
				}
				return workflowconfig.Workflow{Config: workflow}, nil
			}

			var commandsMu sync.Mutex
			commands := []string{}
			deps.runCommandInDir = func(_ context.Context, _ string, _ []string, path string, args ...string) error {
				binary := filepath.Base(path)
				if binary == "codex" || binary == "claude" || binary == "pi" {
					commandsMu.Lock()
					commands = append(commands, binary+" "+strings.Join(args, " "))
					commandsMu.Unlock()
				}
				return nil
			}

			report := runDoctor(context.Background(), doctorConfig{
				ConfigPath:   configPath,
				Output:       io.Discard,
				CheckTimeout: time.Second,
				Flags: runtimeFlags{
					Port: runtimeIntFlag{Value: 0, Set: true},
				},
			}, successfulDoctorOptionsWithConfig(configPath, global), deps)

			for _, want := range tt.wantChecks {
				assertDoctorCheck(t, report, want, doctorOK, "is runnable")
			}
			for _, want := range tt.wantMissing {
				assertDoctorMissingCheck(t, report, want)
			}
			commandsMu.Lock()
			gotCommands := append([]string{}, commands...)
			commandsMu.Unlock()
			slices.Sort(gotCommands)
			wantCommands := append([]string{}, tt.wantCommands...)
			slices.Sort(wantCommands)
			if !slices.Equal(gotCommands, wantCommands) {
				t.Fatalf("agent commands = %#v, want %#v", gotCommands, wantCommands)
			}
		})
	}
}

func TestRunDoctorFailsRejectedPinnedRouteModelWithoutChangingModelChoice(t *testing.T) {
	t.Parallel()

	// This tests rejection diagnostics, not elapsed time. Keep suite scheduling
	// and filesystem work from consuming the doctor inactivity timeout.
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		workflowPath := filepath.Join(dir, "WORKFLOW.md")
		if err := os.WriteFile(workflowPath, []byte(`---
tracker:
  kind: hub_native
workspace:
  source_root: `+dir+`
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex app-server
  routes:
    - name: default
      backend: codex-main
      default: true
      model: gpt-5-codex
---
Prompt
`), 0o600); err != nil {
			t.Fatalf("WriteFile(WORKFLOW.md) error = %v", err)
		}
		configPath := filepath.Join(dir, "global.yaml")
		global := globalconfig.Config{
			Path:       configPath,
			APIVersion: globalconfig.APIVersion,
			Kind:       globalconfig.Kind,
			Global: globalconfig.Settings{
				MaxConcurrentAgents: 1,
				Scheduling:          globalconfig.SchedulingWeighted,
			},
			Projects: []globalconfig.Project{{
				ID:       "pyroapex",
				Workflow: workflowPath,
				Workdir:  dir,
				Weight:   1,
			}},
		}
		deps := successfulDoctorDeps()
		deps.loadWorkflow = workflowconfig.LoadWorkflow
		deps.modelProbe = func(_ context.Context, req doctorRouteModelProbeRequest) error {
			if req.ProjectID != "pyroapex" || req.RouteName != "default" || req.Model != "gpt-5-codex" {
				t.Fatalf("probe request = %#v, want pyroapex default gpt-5-codex", req)
			}
			return errors.New(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"model rejected"}}`)
		}

		report := runDoctor(context.Background(), doctorConfig{
			ConfigPath:       configPath,
			Output:           io.Discard,
			CheckTimeout:     time.Second,
			WorkflowDiff:     true,
			AllowWriteProbes: false,
			Flags: runtimeFlags{
				Port: runtimeIntFlag{Value: 0, Set: true},
			},
		}, successfulDoctorOptionsWithConfig(configPath, global), deps)

		assertDoctorCheck(t, report, "Project pyroapex pinned route models", doctorFail, "gpt-5-codex")
		check := doctorCheckByName(t, report, "Project pyroapex pinned route models")
		for _, want := range []string{"pyroapex", "default", "gpt-5-codex", "model rejected"} {
			if !strings.Contains(check.Detail, want) {
				t.Fatalf("route model detail missing %q:\n%s", want, check.Detail)
			}
		}
		if strings.Contains(report.WorkflowOptimization.Diff, "model:") {
			t.Fatalf("diff changed the project's model choice:\n%s", report.WorkflowOptimization.Diff)
		}
		proposal := doctorWorkflowProposalBySignal(t, report.WorkflowOptimization.Proposals, "doctor_finding", doctorWorkflowRulePinnedRouteModelRejected)
		if !strings.Contains(proposal.SuggestedChange, "backend-supported pin") || !strings.Contains(proposal.SuggestedChange, "remove the pin") {
			t.Fatalf("proposal is not model-choice neutral: %#v", proposal)
		}

		written, err := writeDoctorWorkflowOptimizationPatches(report.WorkflowOptimization)
		if err != nil {
			t.Fatalf("writeDoctorWorkflowOptimizationPatches() error = %v", err)
		}
		if len(written) != 0 {
			t.Fatalf("written = %#v, want no automatic model-choice change", written)
		}
		workflow, err := workflowconfig.LoadWorkflow(workflowPath)
		if err != nil {
			t.Fatalf("LoadWorkflow() error = %v", err)
		}
		if got := workflow.Config.AgentRouteConfigs()[0].Model; got != "gpt-5-codex" {
			t.Fatalf("route model after write = %q, want preserved pin", got)
		}
	})
}

func TestCheckDoctorRouteModelsFailsRejectedBackendCommandPin(t *testing.T) {
	t.Parallel()

	workflow, err := workflowconfig.ParseWorkflow([]byte(`---
tracker:
  kind: hub_native
agents:
  backends:
    - id: codex-main
      kind: codex
      command: codex --config 'model="gpt-5.5"' app-server
  routes:
    - name: default
      backend: codex-main
      default: true
---
Prompt
`))
	if err != nil {
		t.Fatalf("ParseWorkflow() error = %v", err)
	}
	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "WORKFLOW.md")
	check := checkDoctorRouteModels(context.Background(), "detent", globalconfig.Project{ID: "detent", Workflow: workflowPath, Workdir: dir}, workflow.Config, doctorDeps{
		modelProbe: func(_ context.Context, req doctorRouteModelProbeRequest) error {
			if req.Model != "gpt-5.5" || req.RouteName != "default" || req.Backend.ID != "codex-main" {
				t.Fatalf("probe request = %#v, want backend command pin", req)
			}
			return errors.New("model retired")
		},
	})
	if check.Status != doctorFail || !strings.Contains(check.Detail, "agents.backends.command") || !strings.Contains(check.Detail, "model retired") {
		t.Fatalf("check = %#v, want rejected backend command pin", check)
	}
	finding := doctorWorkflowFindingByRule(t, check.WorkflowOptimization.Findings, doctorWorkflowRulePinnedRouteModelRejected)
	if got := finding.Evidence["configured_model_source"]; got != "agents.backends.command" {
		t.Fatalf("configured_model_source = %#v, want agents.backends.command", got)
	}
	proposal := doctorWorkflowProposalBySignal(t, check.WorkflowOptimization.Proposals, "doctor_finding", doctorWorkflowRulePinnedRouteModelRejected)
	if proposal.TargetPath != "agents.backends.command" {
		t.Fatalf("proposal target = %q, want agents.backends.command", proposal.TargetPath)
	}
}

func TestCheckDoctorRouteModelsProbesRoleBackendCommandPins(t *testing.T) {
	t.Parallel()

	workflow, err := workflowconfig.ParseWorkflow([]byte(`---
tracker:
  kind: hub_native
agents:
  backends:
    - id: codex-code
      kind: codex
      command: codex app-server
    - id: codex-plan
      kind: codex
      command: codex --config 'model="gpt-retired-plan"' app-server
  routes:
    - name: code-default
      backend: codex-code
      default: true
    - name: plan-default
      role: plan
      backend: codex-plan
      default: true
---
Prompt
`))
	if err != nil {
		t.Fatalf("ParseWorkflow() error = %v", err)
	}
	dir := t.TempDir()
	check := checkDoctorRouteModels(context.Background(), "detent", globalconfig.Project{ID: "detent", Workflow: filepath.Join(dir, "WORKFLOW.md"), Workdir: dir}, workflow.Config, doctorDeps{
		modelProbe: func(_ context.Context, req doctorRouteModelProbeRequest) error {
			if req.Model != "gpt-retired-plan" || req.RouteName != "plan-default" || req.RouteRole != "plan" || req.Backend.ID != "codex-plan" {
				t.Fatalf("probe request = %#v, want plan backend command pin", req)
			}
			return errors.New("model retired")
		},
	})
	if check.Status != doctorFail || !strings.Contains(check.Detail, "plan-default") || !strings.Contains(check.Detail, "gpt-retired-plan") {
		t.Fatalf("check = %#v, want rejected role backend command pin", check)
	}
}

func TestCheckDoctorIssueAgentModels(t *testing.T) {
	t.Parallel()

	models := []runnerpkg.AgentModel{
		{ID: "gpt-default", Model: "gpt-default", SupportedReasoningEfforts: []string{"low", "high"}},
		{ID: "gpt-5.5", Model: "gpt-5.5", SupportedReasoningEfforts: []string{"low", "medium", "high"}},
		{ID: "gpt-retired", Model: "gpt-retired", Upgrade: "gpt-5.5", SupportedReasoningEfforts: []string{"medium"}},
	}
	tests := []struct {
		name         string
		issue        connector.Issue
		defaultModel string
		configure    func(*workflowconfig.Config)
		wantStatus   doctorStatus
		wantDetail   []string
		wantHint     string
		wantModel    string
		wantEffort   string
		wantBackend  string
		wantProbes   int
	}{
		{
			name:       "no block",
			issue:      connector.Issue{ID: "issue-1", Identifier: "digitaldrywood/detent#1", Description: "Ship it."},
			wantStatus: doctorOK,
			wantDetail: []string{"validated 0 detent-agent model override(s)", "0 effort override(s)"},
		},
		{
			name:       "healthy model",
			issue:      connector.Issue{ID: "issue-2", Identifier: "digitaldrywood/detent#2", Description: "```detent-agent\nschema: 1\nmodel: gpt-5.5\n```"},
			wantStatus: doctorOK,
			wantDetail: []string{"validated 1 detent-agent model override(s)", "0 effort override(s)"},
			wantModel:  "gpt-5.5",
			wantProbes: 1,
		},
		{
			name:         "valid effort uses project default model",
			issue:        connector.Issue{ID: "issue-3", Identifier: "digitaldrywood/detent#3", Description: "```detent-agent\nschema: 1\neffort: high\n```"},
			defaultModel: "gpt-default",
			wantStatus:   doctorOK,
			wantDetail:   []string{"validated 0 detent-agent model override(s)", "1 effort override(s)"},
			wantModel:    "gpt-default",
			wantEffort:   "high",
			wantProbes:   1,
		},
		{
			name:         "issue model controls effort validation",
			issue:        connector.Issue{ID: "issue-4", Identifier: "digitaldrywood/detent#4", Description: "```detent-agent\nschema: 1\nmodel: gpt-5.5\neffort: medium\n```"},
			defaultModel: "gpt-default",
			wantStatus:   doctorOK,
			wantDetail:   []string{"validated 1 detent-agent model override(s)", "1 effort override(s)"},
			wantModel:    "gpt-5.5",
			wantEffort:   "medium",
			wantProbes:   1,
		},
		{
			name: "effort uses issue routed model and backend",
			issue: connector.Issue{
				ID:          "issue-routed",
				Identifier:  "digitaldrywood/detent#8",
				Description: "```detent-agent\nschema: 1\neffort: medium\n```",
				Labels:      []string{"tier:routed"},
			},
			configure: func(cfg *workflowconfig.Config) {
				cfg.Agents.Backends = []workflowconfig.AgentBackend{
					doctorCodexAgentBackend("codex-default"),
					doctorCodexAgentBackend("codex-routed"),
				}
				cfg.Agents.Routes = []workflowconfig.AgentRoute{
					{
						Name:    "routed",
						Backend: "codex-routed",
						Model:   "gpt-5.5",
						Selector: selector.Selector{
							Labels: selector.Labels{Include: []string{"tier:routed"}},
						},
					},
					{Name: "default", Backend: "codex-default", Model: "gpt-default", Default: true},
				}
			},
			wantStatus:  doctorOK,
			wantDetail:  []string{"validated 0 detent-agent model override(s)", "1 effort override(s)"},
			wantModel:   "gpt-5.5",
			wantEffort:  "medium",
			wantBackend: "codex-routed",
			wantProbes:  1,
		},
		{
			name:         "unsupported effort names issue and supported efforts",
			issue:        connector.Issue{ID: "issue-5", Identifier: "digitaldrywood/detent#5", Description: "```detent-agent\nschema: 1\neffort: bogus\n```"},
			defaultModel: "gpt-default",
			wantStatus:   doctorFail,
			wantDetail:   []string{"digitaldrywood/detent#5 detent-agent effort bogus", `effort "bogus" is not supported by model "gpt-default"`, "supported efforts: low, high"},
			wantHint:     "remove the effort key",
			wantModel:    "gpt-default",
			wantEffort:   "bogus",
			wantProbes:   1,
		},
		{
			name:         "unsupported merge effort names role field",
			issue:        connector.Issue{ID: "issue-merge", Identifier: "digitaldrywood/detent#9", Description: "```detent-agent\nschema: 1\nmerge:\n  effort: bogus\n```"},
			defaultModel: "gpt-default",
			wantStatus:   doctorFail,
			wantDetail:   []string{"digitaldrywood/detent#9 detent-agent merge.effort bogus", `effort "bogus" is not supported by model "gpt-default"`, "supported efforts: low, high"},
			wantHint:     "remove the effort key",
			wantModel:    "gpt-default",
			wantEffort:   "bogus",
			wantProbes:   1,
		},
		{
			name:       "retired model",
			issue:      connector.Issue{ID: "issue-6", Identifier: "digitaldrywood/detent#6", Description: "```detent-agent\nschema: 1\nmodel: gpt-retired\n```"},
			wantStatus: doctorFail,
			wantDetail: []string{"digitaldrywood/detent#6 detent-agent model gpt-retired", `retired; use "gpt-5.5"`},
			wantModel:  "gpt-retired",
			wantProbes: 1,
		},
		{
			name: "comment block ignored",
			issue: connector.Issue{ID: "issue-7", Identifier: "digitaldrywood/detent#7", Comments: []connector.IssueComment{{
				Body: "```detent-agent\nschema: 1\nmodel: gpt-retired\n```",
			}}},
			wantStatus: doctorOK,
			wantDetail: []string{"validated 0 detent-agent model override(s)", "0 effort override(s)"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := validDoctorWorkflow(t.TempDir())
			if tt.configure != nil {
				tt.configure(&cfg)
			}
			if tt.defaultModel != "" {
				cfg.Agents.Routes = []workflowconfig.AgentRoute{{
					Name:    "default",
					Backend: workflowconfig.DefaultAgentBackendID,
					Model:   tt.defaultModel,
					Default: true,
				}}
			}
			probes := 0
			check := checkDoctorIssueAgentModels(context.Background(), "detent", globalconfig.Project{ID: "detent", Workdir: t.TempDir()}, cfg, doctorDeps{
				autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
					return &fakeDoctorAutoPromoteConnector{issues: []connector.Issue{tt.issue}}, nil
				},
				modelProbe: func(_ context.Context, req doctorRouteModelProbeRequest) error {
					probes++
					wantBackend := tt.wantBackend
					if wantBackend == "" {
						wantBackend = workflowconfig.DefaultAgentBackendID
					}
					if req.Model != tt.wantModel || req.Effort != tt.wantEffort {
						t.Fatalf("probe model/effort = %q/%q, want %q/%q", req.Model, req.Effort, tt.wantModel, tt.wantEffort)
					}
					if req.Backend.ID != wantBackend {
						t.Fatalf("probe backend = %q, want %q", req.Backend.ID, wantBackend)
					}
					if err := validateDoctorModelCatalog(models, req.Model); err != nil {
						return err
					}
					if req.Effort == "" {
						return nil
					}
					return validateDoctorEffortCatalog(models, req.Model, req.Effort)
				},
			})
			if check.Status != tt.wantStatus {
				t.Fatalf("check status = %s, want %s: %#v", check.Status, tt.wantStatus, check)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(check.Detail, want) {
					t.Fatalf("check detail = %q, want containing %q", check.Detail, want)
				}
			}
			if tt.wantHint != "" && !strings.Contains(check.Hint, tt.wantHint) {
				t.Fatalf("check hint = %q, want containing %q", check.Hint, tt.wantHint)
			}
			if probes != tt.wantProbes {
				t.Fatalf("probes = %d, want %d", probes, tt.wantProbes)
			}
		})
	}
}

func TestCheckDoctorIssueAgentModelsProbesInheritedReworkEffort(t *testing.T) {
	t.Parallel()

	cfg := validDoctorWorkflow(t.TempDir())
	cfg.Agents.Backends = []workflowconfig.AgentBackend{
		doctorCodexAgentBackend("codex-code"),
		doctorCodexAgentBackend("codex-rework"),
	}
	cfg.Agents.Routes = []workflowconfig.AgentRoute{
		{Name: "rework", Role: runnerpkg.RoleRework, Backend: "codex-rework", Model: "gpt-rework", Default: true},
		{Name: "default", Backend: "codex-code", Model: "gpt-code", Default: true},
	}
	issue := connector.Issue{
		ID:          "issue-inherited-rework",
		Identifier:  "digitaldrywood/detent#10",
		Description: "```detent-agent\nschema: 1\ncode:\n  effort: high\n```",
	}
	probedRoles := []string{}
	check := checkDoctorIssueAgentModels(context.Background(), "detent", globalconfig.Project{ID: "detent", Workdir: t.TempDir()}, cfg, doctorDeps{
		autoPromoteConnector: func(workflowconfig.Config) (doctorAutoPromoteConnector, error) {
			return &fakeDoctorAutoPromoteConnector{issues: []connector.Issue{issue}}, nil
		},
		modelProbe: func(_ context.Context, req doctorRouteModelProbeRequest) error {
			probedRoles = append(probedRoles, req.RouteName)
			if req.Effort != "high" {
				t.Fatalf("probe effort = %q, want high", req.Effort)
			}
			if strings.HasSuffix(req.RouteName, ":rework") {
				if req.Model != "gpt-rework" || req.Backend.ID != "codex-rework" {
					t.Fatalf("rework probe = %#v, want routed rework model/backend", req)
				}
				return errors.New("effort high is not supported by rework model")
			}
			if req.Model != "gpt-code" || req.Backend.ID != "codex-code" {
				t.Fatalf("code probe = %#v, want routed code model/backend", req)
			}
			return nil
		},
	})
	if check.Status != doctorFail || !strings.Contains(check.Detail, "code.effort high") || !strings.Contains(check.Detail, "not supported by rework model") {
		t.Fatalf("check = %#v, want inherited rework rejection", check)
	}
	if len(probedRoles) != 2 || !strings.HasSuffix(probedRoles[0], ":code") || !strings.HasSuffix(probedRoles[1], ":rework") {
		t.Fatalf("probed roles = %#v, want code then rework", probedRoles)
	}
}

func TestValidateDoctorEffortCatalog(t *testing.T) {
	t.Parallel()

	models := []runnerpkg.AgentModel{
		{ID: "gpt-default", Model: "gpt-default", SupportedReasoningEfforts: []string{"low", "high"}},
		{ID: "gpt-5.5", Model: "gpt-5.5", SupportedReasoningEfforts: []string{"low", "medium", "high"}},
		{ID: "gpt-retired", Model: "gpt-retired", Upgrade: "gpt-5.5", SupportedReasoningEfforts: []string{"medium"}},
	}
	tests := []struct {
		name    string
		model   string
		effort  string
		wantErr []string
	}{
		{name: "supported effort", model: "gpt-default", effort: "HIGH"},
		{name: "model-specific effort", model: "gpt-5.5", effort: "medium"},
		{name: "unsupported effort", model: "gpt-default", effort: "medium", wantErr: []string{`effort "medium"`, `model "gpt-default"`, "supported efforts: low, high"}},
		{name: "unknown model", model: "gpt-unknown", effort: "high", wantErr: []string{"not available"}},
		{name: "retired model", model: "gpt-retired", effort: "medium", wantErr: []string{`retired; use "gpt-5.5"`}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateDoctorEffortCatalog(models, tt.model, tt.effort)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("validateDoctorEffortCatalog() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("validateDoctorEffortCatalog() error = nil")
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("validateDoctorEffortCatalog() error = %v, want containing %q", err, want)
				}
			}
		})
	}
}

func TestValidateDoctorModelCatalog(t *testing.T) {
	t.Parallel()

	models := []runnerpkg.AgentModel{
		{ID: "gpt-5.5", Model: "gpt-5.5"},
		{ID: "gpt-retired", Model: "gpt-retired", Upgrade: "gpt-5.5"},
	}
	tests := []struct {
		name    string
		model   string
		wantErr string
	}{
		{name: "available model", model: "gpt-5.5"},
		{name: "retired model", model: "gpt-retired", wantErr: `retired; use "gpt-5.5"`},
		{name: "unknown model", model: "gpt-unknown", wantErr: "not available"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateDoctorModelCatalog(models, tt.model)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateDoctorModelCatalog() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateDoctorModelCatalog() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckDoctorBillingMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		budget     workflowconfig.Budget
		spendLimit float64
		wantOK     bool
		wantDetail string
	}{
		{
			name:       "undeclared enabled budget warns about default subscription mode",
			budget:     workflowconfig.Budget{Enabled: true},
			wantOK:     true,
			wantDetail: "subscription billing is the default",
		},
		{
			name: "undeclared mode without USD controls does not warn",
		},
		{
			name:       "declared metered mode warns for subscription auth",
			budget:     workflowconfig.Budget{BillingMode: workflowconfig.BillingModeMetered, Enabled: true},
			spendLimit: 3,
			wantOK:     true,
			wantDetail: "notional USD brakes",
		},
		{
			name:       "subscription budget cap warns that enforcement is advisory",
			budget:     workflowconfig.Budget{BillingMode: workflowconfig.BillingModeSubscription, Enabled: true},
			wantOK:     true,
			wantDetail: "budget.enabled=true",
		},
		{
			name:   "subscription without USD controls does not warn",
			budget: workflowconfig.Budget{BillingMode: workflowconfig.BillingModeSubscription},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := checkDoctorBillingMode("detent", workflowconfig.Config{
				Budget: tt.budget,
			}, true)
			if ok != tt.wantOK {
				t.Fatalf("checkDoctorBillingMode() ok = %t, want %t: %#v", ok, tt.wantOK, got)
			}
			if tt.wantOK && (got.Status != doctorWarn || !strings.Contains(got.Detail, tt.wantDetail)) {
				t.Fatalf("checkDoctorBillingMode() = %#v, want warning containing %q", got, tt.wantDetail)
			}
			if tt.name == "declared metered mode warns for subscription auth" {
				for _, want := range []string{"budget.per_day_max_usd", "budget.per_issue_max_usd", "billing_mode: subscription"} {
					if !strings.Contains(got.Detail+" "+got.Hint, want) {
						t.Fatalf("checkDoctorBillingMode() = %#v, want %q", got, want)
					}
				}
			}
		})
	}
	cfg := workflowconfig.Config{
		Budget: workflowconfig.Budget{BillingMode: workflowconfig.BillingModeMetered},
		Worker: workflowconfig.Worker{GitHubToken: "gh"},
	}
	if got, ok := checkDoctorBillingMode("detent", cfg, false); ok {
		t.Fatalf("checkDoctorBillingMode() = %#v, want worker credential warning excluded", got)
	}
}

func TestCheckDoctorMeteredBillingAuth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		account    codex.Account
		wantStatus doctorStatus
		wantDetail []string
	}{
		{
			name:       "flat subscription warns with every armed brake",
			account:    codex.Account{Type: "chatgpt", PlanType: "plus"},
			wantStatus: doctorWarn,
			wantDetail: []string{"subscription auth", "backend codex-wrapper", `command "codex-wrapper app-server"`, "budget.per_day_max_usd", "budget.per_issue_max_usd", "billing_mode: subscription"},
		},
		{
			name:       "API key preserves metered enforcement",
			account:    codex.Account{Type: "apiKey"},
			wantStatus: doctorOK,
			wantDetail: []string{"apiKey", "does not use a flat subscription"},
		},
		{
			name:       "usage based ChatGPT plan preserves metered enforcement",
			account:    codex.Account{Type: "chatgpt", PlanType: "enterprise_cbp_usage_based"},
			wantStatus: doctorOK,
			wantDetail: []string{"enterprise_cbp_usage_based", "does not use a flat subscription"},
		},
		{
			name:       "unknown auth warns",
			account:    codex.Account{},
			wantStatus: doctorWarn,
			wantDetail: []string{"did not identify an account type"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := validDoctorWorkflow("/repo")
			workflow.Agents.Backends = []workflowconfig.AgentBackend{{
				ID:       "codex-wrapper",
				Kind:     workflowconfig.AgentBackendCodex,
				Protocol: "app-server",
				Command:  "codex-wrapper app-server",
			}}
			var gotBackend workflowconfig.AgentBackend
			checks := checkDoctorMeteredBillingAuth(context.Background(), globalconfig.Config{
				Projects: []globalconfig.Project{{ID: "detent", Workflow: "WORKFLOW.md"}},
			}, doctorDeps{
				loadWorkflow: func(string) (workflowconfig.Workflow, error) {
					return workflowconfig.Workflow{Config: workflow}, nil
				},
				codexAccount: func(_ context.Context, backend workflowconfig.AgentBackend, _ []string) (codex.Account, error) {
					gotBackend = backend
					return tt.account, nil
				},
			}, doctorBinaryEnvironment{CheckedPath: "/usr/local/bin"})
			if len(checks) != 1 || checks[0].Status != tt.wantStatus {
				t.Fatalf("checkDoctorMeteredBillingAuth() = %#v, want one %s check", checks, tt.wantStatus)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(checks[0].Detail+" "+checks[0].Hint, want) {
					t.Fatalf("checkDoctorMeteredBillingAuth() = %#v, want %q", checks, want)
				}
			}
			if gotBackend.ID != "codex-wrapper" || gotBackend.Command != "codex-wrapper app-server" {
				t.Fatalf("probed backend = %#v, want configured Codex wrapper", gotBackend)
			}
		})
	}
}

func TestCheckDoctorMeteredBillingAuthSkipsUnroutedCodexBackend(t *testing.T) {
	t.Parallel()

	workflow := validDoctorWorkflow("/repo")
	workflow.Agents.Backends = []workflowconfig.AgentBackend{
		{ID: "unused-codex", Kind: workflowconfig.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
		{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode, Protocol: "headless", Command: "claude"},
	}
	workflow.Agents.Routes = []workflowconfig.AgentRoute{{Name: "default", Backend: "claude", Default: true}}
	called := false
	checks := checkDoctorMeteredBillingAuth(context.Background(), globalconfig.Config{
		Projects: []globalconfig.Project{{ID: "detent", Workflow: "WORKFLOW.md"}},
	}, doctorDeps{
		loadWorkflow: func(string) (workflowconfig.Workflow, error) {
			return workflowconfig.Workflow{Config: workflow}, nil
		},
		codexAccount: func(context.Context, workflowconfig.AgentBackend, []string) (codex.Account, error) {
			called = true
			return codex.Account{}, nil
		},
	}, doctorBinaryEnvironment{})
	if called || len(checks) != 0 {
		t.Fatalf("checkDoctorMeteredBillingAuth() = %#v, probe called=%t; want unrouted Codex backend skipped", checks, called)
	}
}

func TestCheckDoctorIssueEffortGuidance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		files       map[string]string
		directories []string
		missingRepo bool
		wantStatus  doctorStatus
		wantDetail  string
		wantHint    string
	}{
		{
			name:       "workflow guidance passes case insensitively",
			files:      map[string]string{"WORKFLOW.md": "Choose effort with a DETENT-AGENT block."},
			wantStatus: doctorOK,
			wantDetail: "WORKFLOW.md mentions detent-agent effort guidance",
		},
		{
			name:       "agent docs are not workflow guidance",
			files:      map[string]string{"WORKFLOW.md": "General workflow.", "AGENTS.md": "Use a detent-agent block.", "CLAUDE.md": "Use a detent-agent block."},
			wantStatus: doctorWarn,
			wantDetail: "contains no detent-agent guidance",
			wantHint:   "docs/admission.md#issue-effort-selection",
		},
		{
			name:       "missing docs warn",
			wantStatus: doctorWarn,
			wantDetail: "contains no detent-agent guidance",
			wantHint:   "effort-selection rubric",
		},
		{
			name:        "unreadable agent doc skips",
			directories: []string{"WORKFLOW.md"},
			wantStatus:  doctorOK,
			wantDetail:  "skipped because WORKFLOW.md could not be read",
		},
		{
			name:        "missing source repo skips",
			missingRepo: true,
			wantStatus:  doctorOK,
			wantDetail:  "skipped because source repository is unavailable locally",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
					t.Fatalf("WriteFile(%s) error = %v", name, err)
				}
			}
			for _, name := range tt.directories {
				if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
					t.Fatalf("Mkdir(%s) error = %v", name, err)
				}
			}

			var got doctorCheck
			if tt.missingRepo {
				got = checkDoctorIssueEffortGuidanceForSource("alpha", globalconfig.Project{Workdir: filepath.Join(root, "missing")}, workflowconfig.Default())
			} else {
				got = checkDoctorIssueEffortGuidance("alpha", root)
			}
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
			if tt.wantHint != "" && !strings.Contains(got.Hint, tt.wantHint) {
				t.Fatalf("Hint = %q, want containing %q", got.Hint, tt.wantHint)
			}
		})
	}
}

func TestCheckDoctorFollowupGuidance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cfg        workflowconfig.Followups
		body       string
		available  bool
		wantStatus doctorStatus
		wantDetail string
		wantHint   string
	}{
		{
			name:       "enabled passes without workflow prose",
			cfg:        workflowconfig.Followups{Enabled: true},
			available:  true,
			wantStatus: doctorOK,
			wantDetail: "enabled=true provides prompt guidance",
		},
		{
			name:       "disabled passes with workflow prose",
			body:       "File a separate follow-up issue in Backlog for meaningful out-of-scope work.",
			available:  true,
			wantStatus: doctorOK,
			wantDetail: "WORKFLOW.md body provides out-of-scope follow-up filing guidance",
		},
		{
			name:       "disabled warns without workflow prose",
			body:       "Keep changes scoped to the current issue.",
			available:  true,
			wantStatus: doctorWarn,
			wantDetail: "contains no out-of-scope follow-up filing guidance",
			wantHint:   "Enable agent.followups.enabled",
		},
		{
			name:       "unavailable workflow body skips",
			wantStatus: doctorOK,
			wantDetail: "skipped because WORKFLOW.md could not be loaded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got doctorCheck
			if tt.available {
				got = checkDoctorFollowupGuidance("alpha", tt.cfg, tt.body)
			} else {
				got = checkDoctorFollowupGuidanceUnavailable("alpha", "WORKFLOW.md could not be loaded")
			}
			if got.Status != tt.wantStatus {
				t.Fatalf("Status = %s, want %s: %#v", got.Status, tt.wantStatus, got)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
			if tt.wantHint != "" && !strings.Contains(got.Hint, tt.wantHint) {
				t.Fatalf("Hint = %q, want containing %q", got.Hint, tt.wantHint)
			}
		})
	}
}

func TestDoctorWorkflowDetailReportsPinnedModelAndSessionGuard(t *testing.T) {
	t.Parallel()

	cfg := validDoctorWorkflow("/repo")
	cfg.Agents.Routes = []workflowconfig.AgentRoute{{
		Name:    "default",
		Backend: workflowconfig.DefaultAgentBackendID,
		Model:   "gpt-5.5",
		Default: true,
	}}
	cfg.Agent.MaxSessionTokens = 2_000_000
	cfg.Agent.MaxSessionContextMultiplier = 4
	cfg.Agent.MaxTurnDurationMS = 900000
	cfg.Agent.MaxSessionDurationMS = 3600000
	cfg.Agent.MergeWorkerMaxDurationMS = 7200000

	got := doctorWorkflowDetail("WORKFLOW.md", globalconfig.Project{}, cfg)
	for _, want := range []string{
		"worker-model=pinned gpt-5.5 via agents.routes.model",
		"session-guard=max_turn_duration_ms=900000, max_session_duration_ms=3600000, merge_worker_max_duration_ms=7200000, max_session_tokens=2000000, max_session_context_multiplier=4",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("doctorWorkflowDetail() = %q, want substring %q", got, want)
		}
	}
}
