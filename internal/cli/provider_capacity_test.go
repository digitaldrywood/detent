package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubclient/provider"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerProviderReports(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, account, alias                  string
		file, missing, malformed, fail, usage bool
		billing                               string
		billingFail                           bool
	}{
		{name: "default and refresh", account: "macbook-pro-m1", alias: "macbook-pro-m1"},
		{name: "normalized instance", account: "Owner's MacBook", alias: "owner-s-macbook"},
		{name: "bounded instance alias", account: strings.Repeat("a", 80), alias: strings.Repeat("a", 64)},
		{name: "explicit file precedence", file: true},
		{name: "observed default", account: "runner", alias: "runner", usage: true},
		{name: "observed explicit file", file: true, usage: true},
		{name: "native subscription", account: "runner", alias: "runner", billing: "subscription"},
		{name: "native API key with explicit file", file: true, billing: "api_key"},
		{name: "native subscription with explicit file", file: true, billing: "subscription"},
		{name: "unavailable native auth", file: true, billingFail: true},
		{name: "missing explicit file falls back to live raw observation", account: "replacement", alias: "replacement", file: true, missing: true},
		{name: "missing explicit file with unavailable live provider fails", account: "replacement", file: true, missing: true, fail: true},
		{name: "malformed explicit file does not fall back", file: true, malformed: true},
		{name: "catalog failure remains instance owned", fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Date(2026, 10, 9, 6, 0, 0, 0, time.UTC)
			cfg := globalconfig.Config{Global: globalconfig.Settings{MaxConcurrentAgents: 4}}
			explicit := providercapacity.Report{Billing: "unknown", Provider: "openai", Backend: "codex", AccountAlias: "example-runner", Models: []string{"configured-model"}, MaxConcurrent: 12, Availability: "available", ObservedAt: now}
			if test.file {
				cfg.Client.ProviderCapacityFile = filepath.Join(t.TempDir(), "capacity.json")
				if test.malformed {
					if err := os.WriteFile(cfg.Client.ProviderCapacityFile, []byte("not-json"), 0o600); err != nil {
						t.Fatal(err)
					}
				} else if !test.missing {
					raw, err := json.Marshal([]providercapacity.Report{explicit})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(cfg.Client.ProviderCapacityFile, raw, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			catalogFailure := errors.New("catalog unavailable")
			var usage *runner.ProviderUsage
			observed := now.Add(-time.Hour)
			percent := 85.0
			if test.usage {
				usage = &runner.ProviderUsage{}
				usage.ObserveBilling("codex", "subscription")
				explicit.Billing = "subscription"
				usage.Observe("codex", &telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &observed}})
				explicit.UsageWindows = []providercapacity.UsageWindow{{Kind: "five_hour", PercentUsed: &percent, ObservedAt: observed}}
			}
			var billing func(context.Context, workflowconfig.AgentBackend) (string, error)
			if test.billing != "" || test.billingFail {
				billing = func(_ context.Context, backend workflowconfig.AgentBackend) (string, error) {
					if backend.ID != "codex" {
						t.Fatalf("billing backend = %q", backend.ID)
					}
					if test.billingFail {
						return "subscription", errors.New("native auth unavailable")
					}
					return test.billing, nil
				}
				if !test.billingFail {
					explicit.Billing = test.billing
				}
			}
			probes := providerReportProbes{
				models: func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					if test.file && !test.missing {
						t.Fatal("explicit file invoked the default reporter")
					}
					if backend.ID != "codex" || backend.Command != "codex app-server" {
						t.Fatalf("backend=%+v", backend)
					}
					if test.fail {
						return nil, catalogFailure
					}
					return []runner.AgentModel{{ID: "sol", Model: "sol"}, {ID: "astra", Model: "astra"}}, nil
				},
			}
			if billing != nil {
				probes.account = func(ctx context.Context, backend workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
					observed, err := billing(ctx, backend)
					return runner.AgentAccountInfo{Billing: observed}, err
				}
			}
			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, test.account, func() time.Time { return now }, probes, usage)
			for range 6 {
				reports, err := source()
				if test.malformed || test.fail {
					if err == nil || test.fail && (!errors.Is(err, catalogFailure) || !errors.Is(err, providercapacity.ErrCatalogUnavailable)) {
						t.Fatalf("source error=%v", err)
					}
					return
				}
				if err != nil || len(reports) != 1 {
					t.Fatalf("reports=%+v, err=%v", reports, err)
				}
				if test.billing != "" && reports[0].Billing != test.billing {
					t.Fatalf("billing = %q, want %q", reports[0].Billing, test.billing)
				}
				if test.billingFail && reports[0].Billing != "unknown" {
					t.Fatalf("failed auth billing = %q", reports[0].Billing)
				}
				if test.usage && (reports[0].Billing != "subscription" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].PercentUsed == nil || *reports[0].UsageWindows[0].PercentUsed != 85 || !reports[0].UsageWindows[0].ObservedAt.Equal(observed)) {
					t.Fatalf("usage changed during heartbeat: %+v", reports[0].UsageWindows)
				}
				if test.file && !test.missing {
					public := reports[0]
					public.LocalBackends = nil
					if !reflect.DeepEqual(public, explicit) {
						t.Fatalf("explicit report replaced: %+v", reports)
					}
				} else {
					report := reports[0]
					wantAvailability := "unknown"
					if test.usage {
						wantAvailability = "available"
					}
					if report.Provider != "openai" || report.Backend != "codex" || report.AccountAlias != test.alias || report.SharedAccountAlias != "" || report.MaxConcurrent != 0 || report.Availability != wantAvailability || !report.ObservedAt.Equal(now) || !reflect.DeepEqual(report.Models, []string{"sol", "astra", "provider_default"}) {
						t.Fatalf("default report=%+v", report)
					}
					raw, err := json.Marshal(report)
					if err != nil || strings.Contains(string(raw), "max_concurrent") {
						t.Fatalf("default account limit was serialized: %s, %v", raw, err)
					}
				}
				now = now.Add(30 * time.Second)
			}
		})
	}
}

func TestRunnerProviderProjectReports(t *testing.T) {
	t.Parallel()
	for _, catalog := range []bool{false, true} {
		t.Run(fmt.Sprintf("catalog=%t", catalog), func(t *testing.T) {
			t.Parallel()
			cfg := globalconfig.Config{Client: globalconfig.HubClient{IdentityFile: "enrolled"}}
			write := func(name, backend, kind, model string) globalconfig.Project {
				t.Helper()
				path := filepath.Join(t.TempDir(), "WORKFLOW.md")
				raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: %s\n      kind: %s\n  routes:\n    - name: default\n      default: true\n      backend: %s\n      model: %s\n---\nWork on the issue.\n", backend, kind, backend, model)
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				return globalconfig.Project{ID: name, Workflow: path}
			}
			cfg.Projects = []globalconfig.Project{write("code", "codex-code", "codex", "sol"), write("design", "claude", "claude_code", "opus")}
			projects := &runnerProjects{cfg: cfg, runtime: func() globalconfig.Config { return cfg }}
			now := time.Now().UTC()
			failedBackend := ""
			const incidentCommand = "codex --config shell_environment_policy.inherit=all --config model_reasoning_effort=low app-server"
			otherCommand := incidentCommand
			otherModel := "sol"
			source := runnerProviderReports(t.Context(), projects.providerConfiguration, "runner", func() time.Time { return now }, func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
				if backend.ID == failedBackend {
					return nil, errors.New("catalog unavailable")
				}
				if otherCommand != "" && backend.ID == "codex-code" && backend.CodexOptions().TurnTimeoutMS == 1000 && backend.Command != otherCommand {
					t.Fatalf("project execution command changed: %q", backend.Command)
				}
				if !catalog {
					return nil, nil
				}
				if backend.ID == "codex-code" {
					if backend.CodexOptions().TurnTimeoutMS == 1000 {
						return []runner.AgentModel{{ID: "astra", Model: "other-code-model"}}, nil
					}
					return []runner.AgentModel{{ID: "sol", Model: "code-model"}}, nil
				}
				return []runner.AgentModel{{ID: "opus", Model: "design-model"}}, nil
			}, nil)
			workspaces, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			check := func(designModel string, codeModels ...string) {
				t.Helper()
				reports, err := source()
				if err != nil || len(reports) != 2 {
					t.Fatalf("project reports=%+v, err=%v", reports, err)
				}
				if err := providercapacity.Validate(reports); err != nil {
					t.Fatalf("invalid project reports: %v", err)
				}
				for i, expected := range []struct{ backend, provider, model string }{{"codex-code", "openai", "sol"}, {"claude", "anthropic", designModel}} {
					index := slices.IndexFunc(reports, func(report providercapacity.Report) bool { return report.Backend == expected.backend })
					if index < 0 {
						t.Fatalf("missing backend %s: %+v", expected.backend, reports)
					}
					report := reports[index]
					codePresent := slices.ContainsFunc(projects.cfg.Projects, func(selected globalconfig.Project) bool { return selected.ID == "code" })
					if i == 0 && !codePresent {
						expected.model = "astra"
					}
					want := []string{expected.model, "provider_default"}
					if catalog {
						want = []string{expected.model, []string{"code-model", "design-model"}[i], "provider_default"}
						if i == 1 && designModel != "opus" {
							want = []string{"opus", "design-model", designModel, "provider_default"}
						}
						if i == 0 && !codePresent {
							want = []string{"astra", "other-code-model", "provider_default"}
						}
					}
					if i == 0 {
						want = append(want, codeModels...)
					}
					slices.Sort(want)
					got := slices.Clone(report.Models)
					slices.Sort(got)
					if report.Backend != expected.backend || report.Provider != expected.provider || report.Availability != "unknown" || report.MaxConcurrent != 0 || !slices.Equal(got, want) {
						t.Fatalf("project report=%+v, want backend=%s models=%v", report, expected.backend, want)
					}
				}
				for _, selected := range project.ManagerConfigFromGlobal(projects.providerConfiguration()).Projects {
					workflow, err := project.LoadWorkflowContext(t.Context(), selected)
					if err != nil {
						t.Fatal(err)
					}
					execution, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: workspaces, AgentBackendFactory: runner.AgentBackendFactoryFunc(buildAgentBackend)})
					if err != nil {
						t.Fatal(err)
					}
					requirement, err := execution.DispatchCapacity(t.Context(), runner.RunRequest{ProviderReports: reports})
					wantBackend, wantModel := "codex-code", "sol"
					switch selected.ID {
					case "design":
						wantBackend, wantModel = "claude", designModel
					case "other-code":
						wantModel = otherModel
					}
					if err != nil || requirement.Backend != wantBackend || requirement.Model != wantModel || !slices.ContainsFunc(reports, func(report providercapacity.Report) bool { return report.Supports(requirement) }) {
						t.Fatalf("project %s dispatch=%+v, err=%v", selected.ID, requirement, err)
					}
				}
			}
			check("opus")
			for _, failed := range []string{"codex-code", "claude"} {
				failedBackend = failed
				reports, err := source()
				healthy := providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex-code", Model: "sol"}
				provider := "openai"
				if failed == "codex-code" {
					healthy.Backend, healthy.Model, provider = "claude", "opus", "anthropic"
				}
				var partial *providercapacity.PartialCatalogError
				if !errors.As(err, &partial) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(partial.Failures) != 1 || partial.Failures[0].Backend != failed {
					t.Fatalf("partial failure error for %s = %v, want PartialCatalogError naming backend", failed, err)
				}
				if len(reports) != 1 || !reports[0].Supports(healthy) || reports[0].Provider != provider || reports[0].AccountAlias != "runner" || reports[0].Availability != "unknown" {
					t.Fatalf("healthy report lost after %s catalog failure: reports=%+v err=%v", failed, reports, err)
				}
				if reports[0].Backend == failed {
					t.Fatalf("failed backend remained claimable: %+v", reports)
				}
			}
			failedBackend = ""
			check("opus")
			raw, err := os.ReadFile(cfg.Projects[1].Workflow)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg.Projects[1].Workflow, []byte(strings.ReplaceAll(string(raw), "model: opus", "model: sonnet")), 0o600); err != nil {
				t.Fatal(err)
			}
			check("sonnet")
			cfg.Projects = append([]globalconfig.Project(nil), cfg.Projects...)
			cfg.Projects[1] = write("design", "claude", "claude_code", "haiku")
			check("haiku")
			projects.cfg.Projects = append(projects.cfg.Projects, write("other-code", "codex-code", "codex", "sol"))
			check("haiku")
			other := &projects.cfg.Projects[2]
			raw, err = os.ReadFile(other.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			raw = []byte(strings.ReplaceAll(string(raw), "kind: codex", "kind: codex\n      command: codex --config shell_environment_policy.inherit=all --config model_reasoning_effort=low app-server\n      options:\n        turn_timeout_ms: 1000"))
			raw = []byte(strings.ReplaceAll(string(raw), "model: sol", "model: astra"))
			otherModel = "astra"
			if err := os.WriteFile(other.Workflow, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if catalog {
				check("haiku", "astra", "other-code-model")
			} else {
				check("haiku", "astra")
			}
			selected := slices.Clone(projects.cfg.Projects)
			for _, command := range []string{incidentCommand, "codex -c model_reasoning_effort=high --config shell_environment_policy.inherit=all app-server", "/usr/bin/env GOFLAGS=-p=6 GOMAXPROCS=6 codex --config shell_environment_policy.inherit=all app-server", "env /opt/example/bin/codex app-server"} {
				otherCommand = command
				if err := os.WriteFile(other.Workflow, []byte(strings.ReplaceAll(string(raw), incidentCommand, command)), 0o600); err != nil {
					t.Fatal(err)
				}
				for _, order := range [][]globalconfig.Project{selected, {selected[2], selected[1], selected[0]}, {selected[0], selected[1]}, {selected[2], selected[1]}} {
					projects.cfg.Projects = slices.Clone(order)
					if len(order) == 3 && catalog {
						check("haiku", "astra", "other-code-model")
					} else if len(order) == 3 {
						check("haiku", "astra")
					} else {
						check("haiku")
					}
				}
			}
			projects.cfg.Projects = selected
			other = &projects.cfg.Projects[2]
			otherCommand = ""
			for _, conflict := range []struct{ name, from, to string }{
				{"provider", "kind: codex", "kind: codex\n      provider: other-provider"},
				{"account command", incidentCommand, "env CODEX_HOME=" + t.TempDir() + " codex app-server"},
				{"account config", incidentCommand, "codex --config forced_chatgpt_account_id=other app-server"},
				{"provider config", incidentCommand, "codex --config model_provider=other app-server"},
				{"profile", incidentCommand, "codex --profile other app-server"},
				{"wrapper", incidentCommand, "other-codex --config model_reasoning_effort=low app-server"},
				{"shell command", incidentCommand, "codex --config model_reasoning_effort=low app-server; other-command"},
				{"shell newline", "command: " + incidentCommand, "command: \"codex\\n--config model_reasoning_effort=low app-server\""},
				{"unknown config", incidentCommand, "codex --config other_option=low app-server"},
				{"incomplete config", incidentCommand, "codex --config app-server"},
				{"model provider", "turn_timeout_ms: 1000", "turn_timeout_ms: 1000\n        model_provider: other-provider"},
				{"shell", "turn_timeout_ms: 1000", "turn_timeout_ms: 1000\n        shell: other-shell"},
				{"backend kind", "kind: codex\n      command: " + incidentCommand + "\n      options:\n        turn_timeout_ms: 1000", "kind: claude_code"},
			} {
				t.Run(conflict.name, func(t *testing.T) {
					if err := os.WriteFile(other.Workflow, []byte(strings.ReplaceAll(string(raw), conflict.from, conflict.to)), 0o600); err != nil {
						t.Fatal(err)
					}
					reports, err := source()
					if err != nil || len(reports) != 2 || reports[0].Backend != "codex-code" || reports[1].Backend != "claude" {
						t.Fatalf("unrelated report after distinct identity=%+v, err=%v", reports, err)
					}
					if len(reports[0].LocalBackends) != 2 {
						t.Fatalf("expected 2 local backend identity entries, got %+v", reports[0].LocalBackends)
					}
					if !catalog && slices.Contains(reports[0].LocalBackends[0].Models, "astra") {
						t.Fatal("distinct identity model leaked into first project's local backend entry")
					}
					for _, selected := range project.ManagerConfigFromGlobal(projects.providerConfiguration()).Projects {
						workflow, err := project.LoadWorkflowContext(t.Context(), selected)
						if err != nil {
							t.Fatal(err)
						}
						execution, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: workspaces, AgentBackendFactory: runner.AgentBackendFactoryFunc(buildAgentBackend)})
						if err != nil {
							t.Fatal(err)
						}
						requirement, err := execution.DispatchCapacity(t.Context(), runner.RunRequest{ProviderReports: reports})
						if err != nil || !slices.ContainsFunc(reports, func(report providercapacity.Report) bool { return report.Supports(requirement) }) {
							t.Fatalf("project %s eligibility=%+v error=%v", selected.ID, requirement, err)
						}
					}
					if err := providercapacity.Validate(reports); err != nil {
						t.Fatal(err)
					}
				})
			}
			cfg.Client.ProviderCapacityFile = writeProviderCapacityFixture(t, t.TempDir())
			reports, err := source()
			if err != nil || len(reports) != 1 || reports[0].Backend != "codex" || !reflect.DeepEqual(reports[0].Models, []string{"provider_default"}) {
				t.Fatalf("explicit report after reload=%+v, err=%v", reports, err)
			}
		})
	}
}

func TestRunnerProviderProtocolIdentity(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"app-server", "headless", "rpc"} {
		t.Run(protocol, func(t *testing.T) {
			a := workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendCodex, Command: "codex app-server", Protocol: "app-server"}
			b := a
			b.Protocol = protocol
			if got := runnerProviderCompatible(a, b); got != (protocol == "app-server") {
				t.Fatalf("backend protocols %s and %s compatible=%t", a.Protocol, b.Protocol, got)
			}
		})
	}
}

func writeProviderCapacityFixture(t *testing.T, dir string) string {
	t.Helper()
	raw, err := json.Marshal([]providercapacity.Report{{Provider: "openai", Backend: "codex", AccountAlias: "runner", Models: []string{"provider_default"}, Availability: "unknown", ObservedAt: time.Now().UTC()}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "provider-capacity.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAPIKeyReportSuppressesQuota(t *testing.T) {
	t.Parallel()
	usage := &runner.ProviderUsage{}
	usage.ObserveBilling("codex", "api_key")
	reports := withProviderUsage([]providercapacity.Report{{Backend: "codex", UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly"}}}}, []*runner.ProviderUsage{usage})
	if reports[0].Billing != "api_key" || len(reports[0].UsageWindows) != 0 {
		t.Fatalf("API report = %+v", reports[0])
	}
}

func TestRunnerProviderCommandIdentity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		command string
		same    bool
	}{
		{"codex app-server", true},
		{"/usr/bin/env GOFLAGS=-p=6 GOMAXPROCS=6 codex --config shell_environment_policy.inherit=all app-server", true},
		{"env NAME=value /opt/example/bin/codex app-server", true},
		{"/opt/example/bin/codex -c model_reasoning_effort=high app-server", true},
		{"env CODEX_HOME=/example/account codex app-server", false},
		{"env OPENAI_API_KEY=example codex app-server", false},
		{"codex --config model_provider=other app-server", false},
		{"other-codex app-server", false},
	} {
		t.Run(test.command, func(t *testing.T) {
			got := runnerProviderCommandIdentity(workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendCodex, Command: test.command})
			if (got == "codex app-server") != test.same {
				t.Fatalf("identity = %q, equivalent=%t", got, test.same)
			}
		})
	}
}

func TestRunnerProviderMultiProjectAntigravity(t *testing.T) {
	t.Parallel()
	writeWorkflow := func(name, content string) globalconfig.Project {
		t.Helper()
		path := filepath.Join(t.TempDir(), "WORKFLOW.md")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return globalconfig.Project{ID: name, Workflow: path}
	}
	projectA := writeWorkflow("project-a", "---\nagents:\n  backends:\n    - id: antigravity\n      kind: antigravity\n      protocol: stream-json\n      command: agy\n  routes:\n    - name: default\n      default: true\n      backend: antigravity\n      model: gemini-4-neon-high\n---\nWork on the issue.\n")
	projectB := writeWorkflow("project-b", "---\nagents:\n  backends:\n    - id: antigravity\n      kind: antigravity\n      command: agy\n      provider: google\n      options:\n        home: "+t.TempDir()+"\n        effort: medium\n  routes:\n    - name: default\n      default: true\n      backend: antigravity\n      model: gemini-4-neon-medium\n---\nWork on the issue.\n")

	cfg := globalconfig.Config{
		Client:   globalconfig.HubClient{IdentityFile: "enrolled"},
		Projects: []globalconfig.Project{projectA, projectB},
	}
	projects := &runnerProjects{cfg: cfg, runtime: func() globalconfig.Config { return cfg }}
	now := time.Now().UTC()
	source := runnerProviderReports(t.Context(), projects.providerConfiguration, "runner", func() time.Time { return now }, func(_ context.Context, _ workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
		return nil, nil
	}, nil)

	reports, err := source()
	if err != nil {
		t.Fatalf("source() error = %v", err)
	}
	if len(reports) != 1 || reports[0].Backend != "antigravity" || len(reports[0].LocalBackends) != 2 {
		t.Fatalf("reports = %+v, want 1 antigravity report with 2 local identities", reports)
	}
	if err := providercapacity.Validate(reports); err != nil {
		t.Fatalf("providercapacity.Validate() = %v", err)
	}
	workspaces, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		project globalconfig.Project
		model   string
	}{
		{projectA, "gemini-4-neon-high"},
		{projectB, "gemini-4-neon-medium"},
	} {
		workflow, err := project.LoadWorkflowContext(t.Context(), project.ManagerConfigFromGlobal(projects.providerConfiguration()).Projects[slices.IndexFunc(cfg.Projects, func(p globalconfig.Project) bool { return p.ID == want.project.ID })])
		if err != nil {
			t.Fatal(err)
		}
		execution, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, Workflow: workflow, Workspace: workspaces, AgentBackendFactory: runner.AgentBackendFactoryFunc(buildAgentBackend)})
		if err != nil {
			t.Fatal(err)
		}
		requirement, err := execution.DispatchCapacity(t.Context(), runner.RunRequest{ProviderReports: reports})
		if err != nil || requirement.Backend != "antigravity" || requirement.Model != want.model || !reports[0].Supports(requirement) {
			t.Fatalf("project %s DispatchCapacity = %+v, %v, want antigravity/%s", want.project.ID, requirement, err, want.model)
		}
	}
}

func TestRunnerProviderReportsProactiveRefreshAndAccountLabel(t *testing.T) {
	t.Parallel()
	for _, fileMode := range []bool{false, true} {
		t.Run(map[bool]string{false: "catalog mode", true: "provider_capacity_file mode"}[fileMode], func(t *testing.T) {
			now := time.Date(2026, 12, 6, 17, 45, 0, 0, time.UTC)
			cfg := globalconfig.Config{Global: globalconfig.Settings{MaxConcurrentAgents: 4}}
			if fileMode {
				path := filepath.Join(t.TempDir(), "capacity.json")
				raw, err := json.Marshal([]providercapacity.Report{{
					Provider:      "openai",
					Backend:       "codex",
					AccountAlias:  "runner-alias",
					Models:        []string{"sol"},
					MaxConcurrent: 4,
					Availability:  "available",
					ObservedAt:    now,
				}})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				cfg.Client.ProviderCapacityFile = path
			}
			usage := &runner.ProviderUsage{}
			percent := 42.0
			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "runner-alias", func() time.Time { return now }, providerReportProbes{
				models: func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					return []runner.AgentModel{{ID: "sol", Model: "sol"}}, nil
				},
				account: func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
					return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "operator@example.com"}, nil
				},
			}, usage)

			reports, err := source()
			if err != nil || len(reports) != 1 {
				t.Fatalf("first source() = (%+v, %v)", reports, err)
			}
			if reports[0].AccountLabel != "operator@example.com" || reports[0].Billing != "subscription" {
				t.Fatalf("first report account/billing = (%q, %q), want (operator@example.com, subscription)", reports[0].AccountLabel, reports[0].Billing)
			}
			usage.Observe("codex", &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now},
			})
			reports, err = source()
			if err != nil || len(reports) != 1 {
				t.Fatalf("second source() = (%+v, %v)", reports, err)
			}
			if reports[0].AccountLabel != "operator@example.com" || reports[0].Billing != "subscription" || reports[0].Availability != "available" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || reports[0].UsageWindows[0].PercentUsed == nil || *reports[0].UsageWindows[0].PercentUsed != 42 {
				t.Fatalf("second report = %+v", reports[0])
			}
		})
	}
}

func TestWithProviderUsageMergesFileAndCachedWindows(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	older := base.Add(-10 * time.Minute)
	newer := base.Add(-1 * time.Minute)
	fileWeekly := 20.0
	fileFiveHour := 55.0
	cachedFiveHour := 15.0
	cachedSevenDay := 70.0

	usage := &runner.ProviderUsage{}
	usage.ObserveBilling("codex", "subscription")
	usage.Observe("codex", &telemetry.RateLimits{
		Primary:   &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &cachedFiveHour, ObservedAt: &older},
		Secondary: &telemetry.RateLimitBucket{WindowKind: "seven_day", PercentUsed: &cachedSevenDay, ObservedAt: &newer},
	})

	reports := withProviderUsage([]providercapacity.Report{{
		Backend: "codex",
		UsageWindows: []providercapacity.UsageWindow{
			{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: older},
			{Kind: "five_hour", PercentUsed: &fileFiveHour, ObservedAt: newer},
		},
	}}, []*runner.ProviderUsage{usage})

	got := make(map[string]providercapacity.UsageWindow, len(reports[0].UsageWindows))
	for _, w := range reports[0].UsageWindows {
		got[w.Kind] = w
	}
	if len(got) != 3 {
		t.Fatalf("merged windows = %+v, want 3 distinct kinds", reports[0].UsageWindows)
	}
	if got["weekly"].PercentUsed == nil || *got["weekly"].PercentUsed != 20 {
		t.Fatalf("weekly = %+v, want file 20%% preserved", got["weekly"])
	}
	if got["five_hour"].PercentUsed == nil || *got["five_hour"].PercentUsed != 55 {
		t.Fatalf("five_hour = %+v, want newer file 55%% preserved over older cache 15%%", got["five_hour"])
	}
	if got["seven_day"].PercentUsed == nil || *got["seven_day"].PercentUsed != 70 {
		t.Fatalf("seven_day = %+v, want cached 70%% merged", got["seven_day"])
	}

	// Now update cache with a NEWER five_hour window; cache should win.
	newerCacheFiveHour := 80.0
	evenNewer := base
	usage.Observe("codex", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newerCacheFiveHour, ObservedAt: &evenNewer},
	})
	reports = withProviderUsage([]providercapacity.Report{{
		Backend: "codex",
		UsageWindows: []providercapacity.UsageWindow{
			{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: older},
			{Kind: "five_hour", PercentUsed: &fileFiveHour, ObservedAt: newer},
		},
	}}, []*runner.ProviderUsage{usage})
	for _, w := range reports[0].UsageWindows {
		if w.Kind == "five_hour" && (w.PercentUsed == nil || *w.PercentUsed != 80) {
			t.Fatalf("five_hour = %+v, want newer cache 80%%", w)
		}
	}
}

func TestWithProviderUsageFileModeSignOutAndAccountSwitch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 18, 5, 0, 0, time.UTC)
	fileWeekly := 75.0
	newFiveHour := 12.0

	t.Run("sign out clears file label and stale windows", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		usage.ObserveAccount("codex", "", "")
		usage.ObserveBilling("codex", "unknown")

		reports := withProviderUsage([]providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "" || len(reports[0].UsageWindows) != 0 {
			t.Fatalf("signed-out report = %+v, want empty label and windows", reports[0])
		}
	})

	t.Run("account switch drops stale file windows and keeps new cached windows", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		usage.ObserveAccount("codex", "acct-2", "new@example.com")
		usage.ObserveBilling("codex", "subscription")
		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
		})

		reports := withProviderUsage([]providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "new@example.com" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || *reports[0].UsageWindows[0].PercentUsed != 12 {
			t.Fatalf("switched report = %+v, want new@example.com with only five_hour 12%%", reports[0])
		}
	})

	t.Run("unlabeled file drops windows on confirmed sign-out and sign-in", func(t *testing.T) {
		signedOut := &runner.ProviderUsage{}
		signedOut.ObserveAccount("codex", "acct-unlabeled", "")
		signedOut.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "weekly", PercentUsed: &fileWeekly, ObservedAt: &now},
		})
		signedOut.ObserveAccount("codex", "", "")
		signedOut.ObserveBilling("codex", "unknown")
		reports := withProviderUsage([]providercapacity.Report{{
			Backend:      "codex",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{signedOut})
		if reports[0].AccountLabel != "" || len(reports[0].UsageWindows) != 0 {
			t.Fatalf("unlabeled signed-out report = %+v, want empty label and windows", reports[0])
		}

		signedIn := &runner.ProviderUsage{}
		signedIn.ObserveAccount("codex", "acct-2", "new@example.com")
		signedIn.ObserveBilling("codex", "subscription")
		signedIn.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
		})
		reports = withProviderUsage([]providercapacity.Report{{
			Backend:      "codex",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{signedIn})
		if reports[0].AccountLabel != "new@example.com" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || *reports[0].UsageWindows[0].PercentUsed != 12 {
			t.Fatalf("unlabeled signed-in report = %+v, want new@example.com with only five_hour 12%%", reports[0])
		}
	})

	t.Run("identity-agnostic agy quota read preserves file label and unrefreshed windows", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		cfg := workflowconfig.AgentBackend{ID: "antigravity", Kind: workflowconfig.AgentBackendAntigravity}
		backend := fakeAntigravityCapacityBackend{
			read: func(context.Context) (runner.CapacityObservation, error) {
				return runner.CapacityObservation{
					AccountKnown: false,
					Billing:      "subscription",
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
					},
				}, nil
			},
		}
		if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now); err != nil {
			t.Fatal(err)
		}
		if snap := usage.Snapshot("antigravity"); snap.AccountObserved {
			t.Fatalf("agy snapshot marked AccountObserved=true: %+v", snap)
		}
		reports := withProviderUsage([]providercapacity.Report{{
			Backend:      "antigravity",
			AccountLabel: "agy@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "agy@example.com" || len(reports[0].UsageWindows) != 2 {
			t.Fatalf("agy file report = %+v, want agy@example.com with both weekly and five_hour", reports[0])
		}
	})

	t.Run("old file-backed report gets fresh ObservedAt and heartbeat-time reset check from poll", func(t *testing.T) {
		t.Parallel()
		heartbeatAt := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
		staleFileAt := heartbeatAt.Add(-10 * time.Minute)
		pollAt := heartbeatAt.Add(-30 * time.Second)
		pct := 25.0

		usage := &runner.ProviderUsage{}
		cfg := workflowconfig.AgentBackend{ID: "codex", Kind: workflowconfig.AgentBackendCodex}
		if err := usage.PollProvider(t.Context(), cfg, fakeAntigravityCapacityBackend{
			read: func(context.Context) (runner.CapacityObservation, error) {
				return runner.CapacityObservation{
					Billing: "subscription",
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &pollAt},
					},
				}, nil
			},
		}, pollAt); err != nil {
			t.Fatal(err)
		}

		reports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "openai",
			Backend:      "codex",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "unknown",
			ObservedAt:   staleFileAt,
		}}, []*runner.ProviderUsage{usage}, heartbeatAt)
		if err := providercapacity.Validate(reports); err != nil {
			t.Fatalf("Validate() = %v", err)
		}
		if !reports[0].ObservedAt.Equal(heartbeatAt) || reports[0].State(heartbeatAt) != "available" {
			t.Fatalf("old file + fresh poll = %+v, state=%q, want ObservedAt=%v state=available", reports[0], reports[0].State(heartbeatAt), heartbeatAt)
		}

		// A reset that is after the old file timestamp but already expired by heartbeatAt must not be emitted.
		expiredReset := heartbeatAt.Add(-time.Minute)
		exhaustedAt := heartbeatAt.Add(-5 * time.Minute)
		full := 100.0
		expiredUsage := &runner.ProviderUsage{}
		expiredUsage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &full,
				Status:      telemetry.RateLimitStatusExhausted,
				ResetAt:     &expiredReset,
				ObservedAt:  &exhaustedAt,
			},
		})
		expiredReports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "openai",
			Backend:      "codex",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "unknown",
			ObservedAt:   staleFileAt,
		}}, []*runner.ProviderUsage{expiredUsage}, heartbeatAt)
		if err := providercapacity.Validate(expiredReports); err != nil {
			t.Fatalf("Validate(expired) = %v", err)
		}
		if expiredReports[0].Availability != "unknown" || !expiredReports[0].ResetAt.IsZero() || expiredReports[0].State(heartbeatAt) != "unknown" {
			t.Fatalf("expired reset report = %+v, want unknown with cleared ResetAt", expiredReports[0])
		}
	})

	t.Run("newer exhausted file-backed report survives older available poll", func(t *testing.T) {
		t.Parallel()
		heartbeatAt := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
		olderPollAt := heartbeatAt.Add(-5 * time.Minute)
		newerFileAt := heartbeatAt.Add(-10 * time.Second)
		fileResetAt := heartbeatAt.Add(30 * time.Minute)
		pct := 15.0

		usage := &runner.ProviderUsage{}
		cfg := workflowconfig.AgentBackend{ID: "codex", Kind: workflowconfig.AgentBackendCodex}
		if err := usage.PollProvider(t.Context(), cfg, fakeAntigravityCapacityBackend{
			read: func(context.Context) (runner.CapacityObservation, error) {
				return runner.CapacityObservation{
					Billing: "subscription",
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &olderPollAt},
					},
				}, nil
			},
		}, olderPollAt); err != nil {
			t.Fatal(err)
		}

		reports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "openai",
			Backend:      "codex",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "exhausted",
			ObservedAt:   newerFileAt,
			ResetAt:      fileResetAt,
		}}, []*runner.ProviderUsage{usage}, heartbeatAt)
		if err := providercapacity.Validate(reports); err != nil {
			t.Fatalf("Validate() = %v", err)
		}
		if reports[0].Availability != "exhausted" || !reports[0].ResetAt.Equal(fileResetAt) || !reports[0].ObservedAt.Equal(newerFileAt) || reports[0].State(heartbeatAt) != "exhausted" {
			t.Fatalf("newer file + older poll = %+v, state=%q, want exhausted with ResetAt=%v ObservedAt=%v", reports[0], reports[0].State(heartbeatAt), fileResetAt, newerFileAt)
		}
	})

	t.Run("antigravity rounded 100 percent available stays available in heartbeat while zero balance reports exhausted", func(t *testing.T) {
		t.Parallel()
		heartbeatAt := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
		resetAt := heartbeatAt.Add(30 * time.Minute)
		full := 100.0
		half := 50.0
		cfg := workflowconfig.AgentBackend{ID: "antigravity", Kind: workflowconfig.AgentBackendAntigravity}

		availableUsage := &runner.ProviderUsage{}
		if err := availableUsage.PollProvider(t.Context(), cfg, fakeAntigravityCapacityBackend{
			read: func(context.Context) (runner.CapacityObservation, error) {
				return runner.CapacityObservation{
					Billing: "subscription",
					Status:  runner.CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &full,
							Status:      telemetry.RateLimitStatusAvailable,
							ResetAt:     &resetAt,
							ObservedAt:  &heartbeatAt,
						},
						Secondary: &telemetry.RateLimitBucket{
							WindowKind:  "weekly",
							PercentUsed: &half,
							Status:      telemetry.RateLimitStatusAvailable,
							ObservedAt:  &heartbeatAt,
						},
					},
				}, nil
			},
		}, heartbeatAt); err != nil {
			t.Fatal(err)
		}

		availableReports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "antigravity",
			Backend:      "antigravity",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "unknown",
			ObservedAt:   heartbeatAt,
		}}, []*runner.ProviderUsage{availableUsage}, heartbeatAt)
		if err := providercapacity.Validate(availableReports); err != nil {
			t.Fatalf("Validate(available) = %v", err)
		}
		if availableReports[0].Availability != "available" || !availableReports[0].ResetAt.IsZero() || availableReports[0].State(heartbeatAt) != "available" {
			t.Fatalf("small positive balance heartbeat report = %+v, want available with cleared ResetAt", availableReports[0])
		}

		exhaustedUsage := &runner.ProviderUsage{}
		if err := exhaustedUsage.PollProvider(t.Context(), cfg, fakeAntigravityCapacityBackend{
			read: func(context.Context) (runner.CapacityObservation, error) {
				return runner.CapacityObservation{
					Billing: "subscription",
					Status:  runner.CapacityStatus{Available: false, Exhausted: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &full,
							Status:      telemetry.RateLimitStatusExhausted,
							ResetAt:     &resetAt,
							ObservedAt:  &heartbeatAt,
						},
					},
				}, nil
			},
		}, heartbeatAt); err != nil {
			t.Fatal(err)
		}

		exhaustedReports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "antigravity",
			Backend:      "antigravity",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "unknown",
			ObservedAt:   heartbeatAt,
		}}, []*runner.ProviderUsage{exhaustedUsage}, heartbeatAt)
		if err := providercapacity.Validate(exhaustedReports); err != nil {
			t.Fatalf("Validate(exhausted) = %v", err)
		}
		if exhaustedReports[0].Availability != "exhausted" || !exhaustedReports[0].ResetAt.Equal(resetAt) || exhaustedReports[0].State(heartbeatAt) != "exhausted" {
			t.Fatalf("zero balance heartbeat report = %+v, want exhausted with ResetAt=%v", exhaustedReports[0], resetAt)
		}
	})

	t.Run("delayed pre-reset poll after post-reset active update keeps heartbeat available with no reset", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		noon := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
		initialAt := noon.Add(-time.Hour)
		activeAt := noon.Add(time.Second)
		delayedAt := noon.Add(-time.Second)
		fiveHourReset := activeAt.Add(5 * time.Hour)
		p100 := 100.0
		p20 := 20.0
		p60 := 60.0

		usage.Observe("codex", &telemetry.RateLimits{
			Secondary: &telemetry.RateLimitBucket{
				WindowKind:  "weekly",
				PercentUsed: &p100,
				Status:      telemetry.RateLimitStatusExhausted,
				ResetAt:     &noon,
				ObservedAt:  &initialAt,
			},
		})
		usage.ObserveUpdate("codex", runner.AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &p20,
					ResetAt:     &fiveHourReset,
					ObservedAt:  &activeAt,
				},
			},
		})
		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &p60,
				ResetAt:     &fiveHourReset,
				ObservedAt:  &delayedAt,
			},
		})

		heartbeatAt := activeAt.Add(time.Second)
		reports := withProviderUsageAt([]providercapacity.Report{{
			Provider:     "openai",
			Backend:      "codex",
			AccountAlias: "runner-alias",
			Models:       []string{"provider_default"},
			Availability: "unknown",
			ObservedAt:   heartbeatAt,
		}}, []*runner.ProviderUsage{usage}, heartbeatAt)
		if err := providercapacity.Validate(reports); err != nil {
			t.Fatalf("Validate() = %v", err)
		}
		if reports[0].Availability != "available" || !reports[0].ResetAt.IsZero() {
			t.Fatalf("heartbeat report after delayed pre-reset poll = %+v, want available with zero reset", reports[0])
		}
	})
}

type fakeAntigravityCapacityBackend struct {
	read func(context.Context) (runner.CapacityObservation, error)
}

func (fakeAntigravityCapacityBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (fakeAntigravityCapacityBackend) CapacityAccount() string { return "agy" }

func (b fakeAntigravityCapacityBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.read(ctx)
}

func TestReplacementRunnerWorkspacesProductionReporterAndProgressAdmission(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	hub := hubfixture.Open(t, hubfixture.Config{Clock: clock})
	server := httptest.NewServer(hub.Handler())
	t.Cleanup(server.Close)

	tenant := hubfixture.NewNative(t, hub, "", "alpha")
	descriptor := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, hub, tenant.Base+"/policy", descriptor)

	decls := []providercapacity.Declaration{{
		Provider:           "openai",
		Backend:            "codex",
		AccountAlias:       "team-codex",
		SharedAccountAlias: "shared-openai",
		MaxConcurrent:      1,
	}}
	declPath := "/api/v2/organizations/" + string(tenant.Project.OrganizationID) + "/provider-capacity"
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, declPath, hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: decls}), http.StatusOK)

	const projectKey = "alpha"
	newRunner := func(name string, writeFile bool) (*hubclient.Scheduler, string) {
		t.Helper()
		workspaceDir := t.TempDir()
		enrolled := hubfixture.PrepareRunner(t, tenant, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		enrolled.Enroll(t)
		enrolled.ReportCapacity(t)

		reportPath := filepath.Join(workspaceDir, "provider-capacity.json")
		if writeFile {
			local := []providercapacity.Report{{
				Provider:     "openai",
				Backend:      "codex",
				AccountAlias: "legacy-host",
				Models:       []string{"test-model", "provider_default"},
				Availability: "available",
				ObservedAt:   now,
			}}
			raw, err := json.Marshal(local)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(reportPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		cfg := globalconfig.Config{
			Global: globalconfig.Settings{MaxConcurrentAgents: 2},
			Client: globalconfig.HubClient{ProviderCapacityFile: reportPath},
		}
		reporter := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, name, clock, providerReportProbes{
			models: func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
				return []runner.AgentModel{{ID: "test-model", Model: "test-model"}}, nil
			},
		})
		identityPath := filepath.Join(workspaceDir, "private", "runner.json")
		if err := os.MkdirAll(filepath.Dir(identityPath), 0o700); err != nil {
			t.Fatal(err)
		}
		identityRaw, err := json.Marshal(runnerauth.File{
			Schema:     1,
			HubURL:     server.URL,
			Identity:   enrolled.Identity,
			Credential: enrolled.Redemption.Credential,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(identityPath, identityRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		transport := &http.Transport{}
		t.Cleanup(transport.CloseIdleConnections)
		client, err := hubclient.New(hubclient.Config{
			URL:          server.URL,
			IdentityFile: identityPath,
			HTTPClient:   &http.Client{Transport: transport},
			Now:          clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			Machine: hubclient.Machine{
				ID:          enrolled.Binding.MachineID,
				DisplayName: name,
				Hostname:    name,
				Capacity:    2,
				Version:     "test",
			},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          5 * time.Minute,
			Now:               clock,
			IsolationReport: func(context.Context) (isolation.Report, []runnerauth.Problem) {
				return enrolled.Redemption.BackendIsolation, nil
			},
			ProviderReports: reporter,
			OrganizationID:  tenant.Project.OrganizationID,
			NativeProjects:  map[string]tracker.ProjectID{projectKey: tenant.Project.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := scheduler.CheckProjectPolicy(t.Context(), projectKey, tenant.Project.Repository, descriptor); err != nil {
			t.Fatal(err)
		}
		return scheduler, reportPath
	}

	schedA, reportPathA := newRunner("runner-a", true)
	schedB, reportPathB := newRunner("runner-b", false)
	if filepath.Dir(reportPathA) == filepath.Dir(reportPathB) {
		t.Fatalf("runner workspaces must be distinct: %s", reportPathA)
	}
	if _, err := os.Stat(reportPathB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replacement runner report path %s should be absent, err=%v", reportPathB, err)
	}

	issue1 := tenant.Create(t, "alpha-1")
	issue2 := tenant.Create(t, "alpha-2")

	advanceClock(31 * time.Second)
	if err := schedA.Heartbeat(t.Context()); err != nil {
		t.Fatalf("runnerA heartbeat failed: %v", err)
	}
	if err := schedB.Heartbeat(t.Context()); err != nil {
		t.Fatalf("runnerB heartbeat failed: %v", err)
	}
	if got := schedB.Transport().ProviderCapacityDeclarations(); !reflect.DeepEqual(got, decls) {
		t.Fatalf("runnerB heartbeat declarations = %+v, want %+v", got, decls)
	}

	requirement := providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "test-model"}
	startIdentity := tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test-model"}
	claimRequest := func(observed func(allowed bool, predicate string)) orchestrator.SchedulingRequest {
		return orchestrator.SchedulingRequest{
			ProjectID:      projectKey,
			Repository:     tenant.Project.Repository,
			Policy:         descriptor,
			WorkflowStates: []string{"Todo"},
			CandidateLimit: 1,
			CandidateReady: func(context.Context, connector.Issue) bool { return true },
			ProviderRequirement: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
				return requirement, nil
			},
			CandidateClaimObserved: func(_ context.Context, _ connector.Issue, allowed bool, predicate string, _ *providercapacity.Requirement) {
				if observed != nil {
					observed(allowed, predicate)
				}
			},
		}
	}

	var predicateA string
	claimedA, err := schedA.FetchCandidateIssues(t.Context(), claimRequest(func(allowed bool, predicate string) {
		predicateA = fmt.Sprintf("allowed=%t predicate=%s", allowed, predicate)
	}))
	if err != nil || len(claimedA) != 1 || claimedA[0].ID != string(issue1.WorkItemID) && claimedA[0].ID != string(issue2.WorkItemID) {
		ncA, _ := schedA.NativeClient(projectKey)
		t.Fatalf("runnerA claim = %+v, obs=%q, claimHint=%t, err=%v, want %s or %s", claimedA, predicateA, ncA.ClaimHint(), err, issue1.WorkItemID, issue2.WorkItemID)
	}
	if _, err := schedA.AdoptClaim(t.Context(), claimedA[0], clock()); err != nil {
		t.Fatalf("runnerA AdoptClaim failed: %v", err)
	}
	execA := schedA.RunExecution(claimedA[0].ID)
	if execA == nil {
		t.Fatal("runnerA RunExecution returned nil")
	}
	resA := execA.(runner.ProviderCapacityExecution).ProviderCapacity()
	if resA == nil || resA.Report.AccountAlias != "team-codex" || resA.Report.SharedAccountAlias != "shared-openai" || resA.Report.MaxConcurrent != 1 {
		t.Fatalf("runnerA reservation = %+v, want Hub declaration", resA)
	}
	if err := execA.Start(t.Context(), startIdentity); err != nil {
		t.Fatalf("runnerA Start failed: %v", err)
	}

	var refusedPredicate string
	claimedBWhileBusy, err := schedB.FetchCandidateIssues(t.Context(), claimRequest(func(allowed bool, predicate string) {
		if !allowed {
			refusedPredicate = predicate
		}
	}))
	if err != nil || len(claimedBWhileBusy) != 0 || refusedPredicate != "hub_claim.provider_capacity" {
		t.Fatalf("runnerB claim while shared pool full = %+v, predicate=%q, err=%v", claimedBWhileBusy, refusedPredicate, err)
	}

	if err := schedA.ReleaseClaim(t.Context(), claimedA[0].ID, "completed"); err != nil {
		t.Fatalf("runnerA ReleaseClaim failed: %v", err)
	}

	advanceClock(31 * time.Second)
	if err := schedB.Heartbeat(t.Context()); err != nil {
		t.Fatalf("runnerB post-release heartbeat failed: %v", err)
	}
	claimedB, err := schedB.FetchCandidateIssues(t.Context(), claimRequest(nil))
	if err != nil || len(claimedB) != 1 || claimedB[0].ID != string(issue1.WorkItemID) && claimedB[0].ID != string(issue2.WorkItemID) {
		t.Fatalf("replacement runnerB claim with missing local report = %+v, err=%v, want %s or %s", claimedB, err, issue1.WorkItemID, issue2.WorkItemID)
	}
	if _, err := schedB.AdoptClaim(t.Context(), claimedB[0], clock()); err != nil {
		t.Fatalf("runnerB AdoptClaim failed: %v", err)
	}
	execB := schedB.RunExecution(claimedB[0].ID)
	if execB == nil {
		t.Fatal("runnerB RunExecution returned nil")
	}
	resB := execB.(runner.ProviderCapacityExecution).ProviderCapacity()
	if resB == nil || resB.Report.AccountAlias != "team-codex" || resB.Report.SharedAccountAlias != "shared-openai" || resB.Report.MaxConcurrent != 1 {
		t.Fatalf("runnerB reservation = %+v, want Hub declaration", resB)
	}
	if err := provider.ValidateStart(resB, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "claude", Model: "test-model"}, schedB.ProviderObservations(), func(err error) error { return err }); !errors.Is(err, provider.ErrIdentityMismatch) {
		t.Fatalf("runnerB wrong backend start error = %v, want ErrIdentityMismatch", err)
	}
	if err := execB.Start(t.Context(), startIdentity); err != nil {
		t.Fatalf("replacement runnerB Start (production reporter + ProviderObservations + started event) failed: %v", err)
	}
	if err := schedB.ReleaseClaim(t.Context(), claimedB[0].ID, "completed"); err != nil {
		t.Fatalf("runnerB ReleaseClaim failed: %v", err)
	}
}
