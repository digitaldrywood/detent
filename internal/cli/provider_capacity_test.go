package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/cli/providerprobe"
	"github.com/digitaldrywood/detent/internal/codex"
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
	"github.com/digitaldrywood/detent/internal/testenv"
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
			probes := providerprobe.ReportProbes{
				Models: func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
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
				probes.Account = func(ctx context.Context, backend workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
					observed, err := billing(ctx, backend)
					return runner.AgentAccountInfo{Billing: observed}, err
				}
			}
			source := providerprobe.ReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, test.account, func() time.Time { return now }, probes, usage)
			for range 6 {
				reports, err := source(t.Context())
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
					want := explicit
					want.AccountState = want.AccountStateValue()
					if !reflect.DeepEqual(public, want) {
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
			source := providerprobe.Reports(t.Context(), projects.providerConfiguration, "runner", func() time.Time { return now }, func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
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
				reports, err := source(t.Context())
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
				reports, err := source(t.Context())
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
					reports, err := source(t.Context())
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
			reports, err := source(t.Context())
			if err != nil || len(reports) != 3 || reports[0].Backend != "codex" || !reflect.DeepEqual(reports[0].Models, []string{"provider_default"}) || reports[1].Backend != "codex-code" || reports[2].Backend != "claude" {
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
			if got := workflowconfig.ProviderCompatible(a, b); got != (protocol == "app-server") {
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
	reports := providerprobe.WithUsage([]providercapacity.Report{{Backend: "codex", UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly"}}}}, []*runner.ProviderUsage{usage})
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
			got := workflowconfig.ProviderCommandIdentity(workflowconfig.AgentBackend{Kind: workflowconfig.AgentBackendCodex, Command: test.command})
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
	source := providerprobe.Reports(t.Context(), projects.providerConfiguration, "runner", func() time.Time { return now }, func(_ context.Context, _ workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
		return nil, nil
	}, nil)

	reports, err := source(t.Context())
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
			source := providerprobe.ReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "runner-alias", func() time.Time { return now }, providerprobe.ReportProbes{
				Models: func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					return []runner.AgentModel{{ID: "sol", Model: "sol"}}, nil
				},
				Account: func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
					return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "operator@example.com"}, nil
				},
			}, usage)

			reports, err := source(t.Context())
			if err != nil || len(reports) != 1 {
				t.Fatalf("first source() = (%+v, %v)", reports, err)
			}
			if reports[0].AccountLabel != "operator@example.com" || reports[0].Billing != "subscription" {
				t.Fatalf("first report account/billing = (%q, %q), want (operator@example.com, subscription)", reports[0].AccountLabel, reports[0].Billing)
			}
			usage.Observe("codex", &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now},
			})
			reports, err = source(t.Context())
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

	reports := providerprobe.WithUsage([]providercapacity.Report{{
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
	reports = providerprobe.WithUsage([]providercapacity.Report{{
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

		reports := providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "" || reports[0].AccountState != "signed_out" || len(reports[0].UsageWindows) != 0 {
			t.Fatalf("signed-out report = %+v, want signed_out with empty label and windows", reports[0])
		}
	})

	t.Run("account switch drops stale file windows and keeps new cached windows", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		usage.ObserveAccount("codex", "acct-2", "new@example.com")
		usage.ObserveBilling("codex", "subscription")
		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
		})

		reports := providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "new@example.com" || reports[0].AccountState != "signed_in" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || *reports[0].UsageWindows[0].PercentUsed != 12 {
			t.Fatalf("switched report = %+v, want signed_in new@example.com with only five_hour 12%%", reports[0])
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
		reports := providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "codex",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{signedOut})
		if reports[0].AccountLabel != "" || reports[0].AccountState != "signed_out" || len(reports[0].UsageWindows) != 0 {
			t.Fatalf("unlabeled signed-out report = %+v, want signed_out with empty label and windows", reports[0])
		}

		signedIn := &runner.ProviderUsage{}
		signedIn.ObserveAccount("codex", "acct-2", "new@example.com")
		signedIn.ObserveBilling("codex", "subscription")
		signedIn.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
		})
		reports = providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "codex",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{signedIn})
		if reports[0].AccountLabel != "new@example.com" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || *reports[0].UsageWindows[0].PercentUsed != 12 {
			t.Fatalf("unlabeled signed-in report = %+v, want new@example.com with only five_hour 12%%", reports[0])
		}
	})

	t.Run("unlabeled sign-in clears stale file label and windows", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		usage.ObserveAccountState("codex", "acct-unlabeled", "", "signed_in")
		usage.ObserveBilling("codex", "subscription")

		reports := providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			AccountState: "signed_in",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "" || reports[0].AccountState != "signed_in" || len(reports[0].UsageWindows) != 0 {
			t.Fatalf("unlabeled signed-in report = %+v, want signed_in with empty label and no stale file windows", reports[0])
		}

		usageWithFresh := &runner.ProviderUsage{}
		backends := []workflowconfig.AgentBackend{{ID: "codex", Kind: workflowconfig.AgentBackendCodex}}
		initial := []providercapacity.Report{{
			Backend:      "codex",
			AccountLabel: "old@example.com",
			AccountState: "signed_in",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}
		reports, _ = providerprobe.WithAccount(t.Context(), initial, backends, func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
			return runner.AgentAccountInfo{Billing: "subscription", AccountState: "signed_in", AccountKnown: true}, nil
		}, []*runner.ProviderUsage{usageWithFresh})
		usageWithFresh.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &newFiveHour, ObservedAt: &now},
		})
		reports = providerprobe.WithUsage(reports, []*runner.ProviderUsage{usageWithFresh})
		if reports[0].AccountLabel != "" || reports[0].AccountState != "signed_in" || len(reports[0].UsageWindows) != 1 || reports[0].UsageWindows[0].Kind != "five_hour" || *reports[0].UsageWindows[0].PercentUsed != 12 {
			t.Fatalf("unlabeled signed-in report with fresh window = %+v, want signed_in with empty label and only fresh five_hour 12%%", reports[0])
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
		reports := providerprobe.WithUsage([]providercapacity.Report{{
			Backend:      "antigravity",
			AccountLabel: "agy@example.com",
			UsageWindows: []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &fileWeekly, ObservedAt: now}},
		}}, []*runner.ProviderUsage{usage})
		if reports[0].AccountLabel != "agy@example.com" || reports[0].AccountState != "signed_in" || len(reports[0].UsageWindows) != 2 {
			t.Fatalf("agy file report = %+v, want signed_in agy@example.com with both weekly and five_hour", reports[0])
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

		reports := providerprobe.WithUsageAt([]providercapacity.Report{{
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
		expiredReports := providerprobe.WithUsageAt([]providercapacity.Report{{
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

		reports := providerprobe.WithUsageAt([]providercapacity.Report{{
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

		availableReports := providerprobe.WithUsageAt([]providercapacity.Report{{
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

		exhaustedReports := providerprobe.WithUsageAt([]providercapacity.Report{{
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
		reports := providerprobe.WithUsageAt([]providercapacity.Report{{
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

	t.Run("claude failed status probe with fresh usage clears stale email while full probe failure preserves fallback", func(t *testing.T) {
		root := t.TempDir()
		claudeDir := filepath.Join(root, "claude-profile")
		if err := os.MkdirAll(claudeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		validExpiry := now.Add(2 * time.Hour).UnixMilli()
		if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-seeded","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
			t.Fatal(err)
		}

		modePath := filepath.Join(root, "status-mode")
		if err := os.WriteFile(modePath, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		scriptPath := filepath.Join(root, "claude")
		script := fmt.Sprintf("#!/bin/sh\nmode=\"$(cat %q)\"\nif [ \"$mode\" = \"ok\" ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"seeded@example.com\"}'\n  exit 0\nelif [ \"$mode\" = \"account-b\" ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"account-b@example.com\"}'\n  exit 0\nfi\nexit 1\n", modePath)
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		var usagePhase atomic.Int32
		reset5h := now.Add(3 * time.Hour).Format(time.RFC3339)
		reset7d := now.Add(96 * time.Hour).Format(time.RFC3339)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch usagePhase.Load() {
			case 0:
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":22,"resets_at":%q},"seven_day":{"utilization":40,"resets_at":%q}}`, reset5h, reset7d)
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"upstream"}`))
			case 2:
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":77,"resets_at":%q},"seven_day":{"utilization":83,"resets_at":%q}}`, reset5h, reset7d)
			default:
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":51,"resets_at":%q},"seven_day":{"utilization":62,"resets_at":%q}}`, reset5h, reset7d)
			}
		}))
		defer server.Close()
		client := &http.Client{Transport: &http.Transport{}}
		t.Cleanup(client.CloseIdleConnections)

		currentTime := now
		claudeCfg := workflowconfig.AgentBackend{
			ID:      "claude",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", claudeDir, scriptPath),
		}
		claudeBackend, err := buildClaudeAgentBackendWithOptions(claudeCfg.Command, claudeCfg.ClaudeCodeOptions(), claudecode.Options{
			UsageURL:   server.URL,
			HTTPClient: client,
			Now:        func() time.Time { return currentTime },
		})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions() error = %v", err)
		}

		usage := &runner.ProviderUsage{}
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err != nil {
			t.Fatalf("initial RefreshCapacity() error = %v", err)
		}
		baseReport := []providercapacity.Report{{
			Provider:     "anthropic",
			Backend:      "claude",
			AccountAlias: "runner",
			Models:       []string{"sonnet"},
			Availability: "unknown",
			ObservedAt:   currentTime,
		}}
		seeded := providerprobe.WithUsage(slices.Clone(baseReport), []*runner.ProviderUsage{usage})
		if seeded[0].AccountLabel != "seeded@example.com" || seeded[0].AccountState != "signed_in" {
			t.Fatalf("seeded report = %+v, want signed_in seeded@example.com", seeded[0])
		}

		if err := os.WriteFile(modePath, []byte("fail"), 0o600); err != nil {
			t.Fatal(err)
		}
		usagePhase.Store(1)
		currentTime = now.Add(2 * time.Minute)
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err == nil {
			t.Fatal("full-failure RefreshCapacity() error = nil, want error")
		}
		fallback := providerprobe.WithUsage(slices.Clone(seeded), []*runner.ProviderUsage{usage})
		if fallback[0].AccountLabel != "seeded@example.com" || fallback[0].AccountState != "signed_in" || len(fallback[0].UsageWindows) != 2 || *fallback[0].UsageWindows[0].PercentUsed != 22 {
			t.Fatalf("full-failure fallback report = %+v, want preserved seeded@example.com with 22%% five_hour", fallback[0])
		}

		usagePhase.Store(2)
		currentTime = now.Add(4 * time.Minute)
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err != nil {
			t.Fatalf("partial-success RefreshCapacity() error = %v", err)
		}
		partial := providerprobe.WithUsage(slices.Clone(seeded), []*runner.ProviderUsage{usage})
		if err := providercapacity.Validate(partial); err != nil {
			t.Fatalf("Validate(partial) = %v", err)
		}
		heartbeatJSON, err := json.Marshal(partial)
		if err != nil {
			t.Fatalf("json.Marshal(partial) error = %v", err)
		}
		if strings.Contains(string(heartbeatJSON), "seeded@example.com") {
			t.Fatalf("serialized heartbeat leaked stale email: %s", heartbeatJSON)
		}
		if !strings.Contains(string(heartbeatJSON), "77") || !strings.Contains(string(heartbeatJSON), "83") {
			t.Fatalf("serialized heartbeat missing new usage percentages: %s", heartbeatJSON)
		}
		var decoded []providercapacity.Report
		if err := json.Unmarshal(heartbeatJSON, &decoded); err != nil {
			t.Fatalf("json.Unmarshal(heartbeatJSON) error = %v", err)
		}
		if len(decoded) != 1 || decoded[0].AccountState != "unknown" || decoded[0].AccountLabel != "" || decoded[0].Billing != "subscription" {
			t.Fatalf("decoded partial report = %+v, want unknown empty label subscription", decoded)
		}
		byKind := make(map[string]float64, len(decoded[0].UsageWindows))
		for _, win := range decoded[0].UsageWindows {
			if win.PercentUsed != nil {
				byKind[win.Kind] = *win.PercentUsed
			}
		}
		if byKind["five_hour"] != 77 || byKind["weekly"] != 83 {
			t.Fatalf("decoded usage windows = %v, want five_hour=77 weekly=83", byKind)
		}

		if err := os.WriteFile(modePath, []byte("account-b"), 0o600); err != nil {
			t.Fatal(err)
		}
		usagePhase.Store(1)
		currentTime = now.Add(6 * time.Minute)
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err == nil {
			t.Fatal("account-b status-only RefreshCapacity() error = nil, want usage endpoint error")
		}
		accountBOnly := providerprobe.WithUsage(slices.Clone(partial), []*runner.ProviderUsage{usage})
		if err := providercapacity.Validate(accountBOnly); err != nil {
			t.Fatalf("Validate(accountBOnly) = %v", err)
		}
		accountBJSON, err := json.Marshal(accountBOnly)
		if err != nil {
			t.Fatalf("json.Marshal(accountBOnly) error = %v", err)
		}
		if strings.Contains(string(accountBJSON), "77") || strings.Contains(string(accountBJSON), "83") {
			t.Fatalf("account-b heartbeat inherited unidentified usage percentages: %s", accountBJSON)
		}
		if accountBOnly[0].AccountState != "signed_in" || accountBOnly[0].AccountLabel != "account-b@example.com" || len(accountBOnly[0].UsageWindows) != 0 {
			t.Fatalf("account-b status-only report = %+v, want signed_in account-b@example.com with empty windows", accountBOnly[0])
		}

		usagePhase.Store(3)
		currentTime = now.Add(8 * time.Minute)
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err != nil {
			t.Fatalf("account-b full RefreshCapacity() error = %v", err)
		}
		usagePhase.Store(1)
		currentTime = now.Add(10 * time.Minute)
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, currentTime); err == nil {
			t.Fatal("account-b same-account usage-failure RefreshCapacity() error = nil, want usage endpoint error")
		}
		accountBFallback := providerprobe.WithUsage(slices.Clone(baseReport), []*runner.ProviderUsage{usage})
		if accountBFallback[0].AccountState != "signed_in" || accountBFallback[0].AccountLabel != "account-b@example.com" || len(accountBFallback[0].UsageWindows) != 2 || *accountBFallback[0].UsageWindows[0].PercentUsed != 51 {
			t.Fatalf("same-account fallback report = %+v, want preserved account-b@example.com with 51%% five_hour", accountBFallback[0])
		}
	})

	t.Run("signed-in, signed-out separately named claude, and failed-probe reports carry explicit account_state", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		backends := []workflowconfig.AgentBackend{
			{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
			{ID: "claude-design", Kind: workflowconfig.AgentBackendClaudeCode},
			{ID: "antigravity", Kind: workflowconfig.AgentBackendAntigravity},
		}
		initial := []providercapacity.Report{
			{Provider: "anthropic", Backend: "claude", AccountAlias: "runner", Models: []string{"sonnet"}, Availability: "unknown", ObservedAt: now},
			{Provider: "anthropic", Backend: "claude-design", AccountAlias: "runner", Models: []string{"sonnet"}, Availability: "unknown", ObservedAt: now},
			{Provider: "antigravity", Backend: "antigravity", AccountAlias: "runner", Models: []string{"gemini"}, Availability: "unknown", ObservedAt: now},
		}
		reports, _ := providerprobe.WithAccount(t.Context(), initial, backends, func(_ context.Context, cfg workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
			switch cfg.ID {
			case "claude":
				return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "claude@example.com", AccountState: "signed_in", AccountKnown: true}, nil
			case "claude-design":
				return runner.AgentAccountInfo{Billing: "unknown", AccountState: "signed_out", AccountKnown: true}, nil
			default:
				return runner.AgentAccountInfo{Billing: "unknown", AccountState: "unknown"}, errors.New("probe failed")
			}
		}, []*runner.ProviderUsage{usage})
		reports = providerprobe.WithUsage(reports, []*runner.ProviderUsage{usage})
		if err := providercapacity.Validate(reports); err != nil {
			t.Fatalf("Validate(reports) = %v", err)
		}
		raw, err := json.Marshal(reports)
		if err != nil {
			t.Fatal(err)
		}
		var decoded []providercapacity.Report
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded[0].AccountState != "signed_in" || decoded[0].AccountLabel != "claude@example.com" {
			t.Fatalf("claude report = %+v, want signed_in claude@example.com", decoded[0])
		}
		if decoded[1].AccountState != "signed_out" || decoded[1].AccountLabel != "" {
			t.Fatalf("claude-design report = %+v, want signed_out with empty label", decoded[1])
		}
		if decoded[2].AccountState != "unknown" || decoded[2].AccountLabel != "" {
			t.Fatalf("antigravity failed-probe report = %+v, want unknown with empty label", decoded[2])
		}
	})

	t.Run("distinct claude profiles preserve credential lookup and avoid refresh coalescing", func(t *testing.T) {
		root := t.TempDir()
		claudeDir := filepath.Join(root, "profile-claude")
		designDir := filepath.Join(root, "profile-design")
		designSpaceDir := designDir + " "
		for _, dir := range []string{claudeDir, designDir, designSpaceDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
		validExpiry := now.Add(time.Hour).UnixMilli()
		if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-claude","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(designDir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(designSpaceDir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design-space","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
			t.Fatal(err)
		}

		scriptPath := filepath.Join(root, "claude")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"claude@example.com\"}'\nelif [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"design@example.com\"}'\nelif [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"design-space@example.com\"}'\nelse\n  exit 1\nfi\n", claudeDir, designDir, designSpaceDir)
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		reset5h := now.Add(3 * time.Hour).Format(time.RFC3339)
		reset7d := now.Add(96 * time.Hour).Format(time.RFC3339)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer tok-claude":
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":15,"resets_at":%q},"seven_day":{"utilization":42,"resets_at":%q}}`, reset5h, reset7d)
			case "Bearer tok-design":
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":75,"resets_at":%q},"seven_day":{"utilization":88,"resets_at":%q}}`, reset5h, reset7d)
			case "Bearer tok-design-space":
				_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":33,"resets_at":%q},"seven_day":{"utilization":66,"resets_at":%q}}`, reset5h, reset7d)
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(server.Close)

		client := &http.Client{Transport: &http.Transport{}}
		t.Cleanup(client.CloseIdleConnections)

		claudeCfg := workflowconfig.AgentBackend{
			ID:      "claude",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", claudeDir, scriptPath),
		}
		designCfg := workflowconfig.AgentBackend{
			ID:      "claude-design",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", designDir, scriptPath),
		}
		designSpaceCfg := workflowconfig.AgentBackend{
			ID:      "claude-design-space",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR='%s' %q", designSpaceDir, scriptPath),
		}

		prodClaude, err := buildAgentBackend(claudeCfg)
		if err != nil {
			t.Fatalf("buildAgentBackend(claude) error = %v", err)
		}
		prodDesign, err := buildAgentBackend(designCfg)
		if err != nil {
			t.Fatalf("buildAgentBackend(claude-design) error = %v", err)
		}
		prodDesignSpace, err := buildAgentBackend(designSpaceCfg)
		if err != nil {
			t.Fatalf("buildAgentBackend(claude-design-space) error = %v", err)
		}
		claudeAccount := prodClaude.(runner.AgentCapacityReader).CapacityAccount()
		designAccount := prodDesign.(runner.AgentCapacityReader).CapacityAccount()
		designSpaceAccount := prodDesignSpace.(runner.AgentCapacityReader).CapacityAccount()
		if claudeAccount == designAccount || designAccount == designSpaceAccount || claudeAccount != claudeDir || designAccount != designDir || designSpaceAccount != designSpaceDir {
			t.Fatalf("CapacityAccount() = (%q, %q, %q), want (%q, %q, %q)", claudeAccount, designAccount, designSpaceAccount, claudeDir, designDir, designSpaceDir)
		}

		wrapperA, err := buildAgentBackend(workflowconfig.AgentBackend{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode, Command: "/bin/claude-a"})
		if err != nil {
			t.Fatal(err)
		}
		wrapperB, err := buildAgentBackend(workflowconfig.AgentBackend{ID: "claude-design", Kind: workflowconfig.AgentBackendClaudeCode, Command: "/bin/claude-b"})
		if err != nil {
			t.Fatal(err)
		}
		if wrapperA.(runner.AgentCapacityReader).CapacityAccount() == wrapperB.(runner.AgentCapacityReader).CapacityAccount() {
			t.Fatalf("distinct wrapper commands shared CapacityAccount %q", wrapperA.(runner.AgentCapacityReader).CapacityAccount())
		}

		overrides := claudecode.Options{
			UsageURL:   server.URL,
			HTTPClient: client,
			Now:        func() time.Time { return now },
		}
		claudeBackend, err := buildClaudeAgentBackendWithOptions(claudeCfg.Command, claudeCfg.ClaudeCodeOptions(), overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(claude) error = %v", err)
		}
		designBackend, err := buildClaudeAgentBackendWithOptions(designCfg.Command, designCfg.ClaudeCodeOptions(), overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(claude-design) error = %v", err)
		}
		designSpaceBackend, err := buildClaudeAgentBackendWithOptions(designSpaceCfg.Command, designSpaceCfg.ClaudeCodeOptions(), overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(claude-design-space) error = %v", err)
		}

		usage := &runner.ProviderUsage{}
		if _, err := usage.RefreshCapacity(t.Context(), claudeCfg, claudeBackend, now); err != nil {
			t.Fatalf("RefreshCapacity(claude) error = %v", err)
		}
		if _, err := usage.RefreshCapacity(t.Context(), designCfg, designBackend, now); err != nil {
			t.Fatalf("RefreshCapacity(claude-design) error = %v", err)
		}
		if _, err := usage.RefreshCapacity(t.Context(), designSpaceCfg, designSpaceBackend, now); err != nil {
			t.Fatalf("RefreshCapacity(claude-design-space) error = %v", err)
		}

		reports := providerprobe.WithUsage([]providercapacity.Report{
			{Provider: "anthropic", Backend: "claude", AccountAlias: "runner", Models: []string{"sonnet"}, Availability: "unknown", ObservedAt: now},
			{Provider: "anthropic", Backend: "claude-design", AccountAlias: "runner", Models: []string{"sonnet"}, Availability: "unknown", ObservedAt: now},
			{Provider: "anthropic", Backend: "claude-design-space", AccountAlias: "runner", Models: []string{"sonnet"}, Availability: "unknown", ObservedAt: now},
		}, []*runner.ProviderUsage{usage})
		if err := providercapacity.Validate(reports); err != nil {
			t.Fatalf("Validate(reports) = %v", err)
		}
		want := []struct {
			backend, label string
			fiveHour       float64
			weekly         float64
		}{
			{"claude", "claude@example.com", 15, 42},
			{"claude-design", "design@example.com", 75, 88},
			{"claude-design-space", "design-space@example.com", 33, 66},
		}
		for i, w := range want {
			got := reports[i]
			if got.Backend != w.backend || got.AccountLabel != w.label || got.AccountState != "signed_in" {
				t.Fatalf("report[%d] = (%q, %q, %q), want (%q, %q, signed_in)", i, got.Backend, got.AccountLabel, got.AccountState, w.backend, w.label)
			}
			byKind := make(map[string]float64, len(got.UsageWindows))
			for _, win := range got.UsageWindows {
				if win.PercentUsed != nil {
					byKind[win.Kind] = *win.PercentUsed
				}
			}
			if byKind["five_hour"] != w.fiveHour || byKind["weekly"] != w.weekly {
				t.Fatalf("report[%d] usage windows = %v, want five_hour=%.0f weekly=%.0f", i, byKind, w.fiveHour, w.weekly)
			}
		}

		wrapperScript := filepath.Join(root, "claude-design-wrapper")
		wrapperBody := "#!/bin/sh\nprintf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"wrapper@example.com\"}'\n"
		if err := os.WriteFile(wrapperScript, []byte(wrapperBody), 0o700); err != nil {
			t.Fatal(err)
		}
		keychainCalled := false
		wrapperBackend, err := buildClaudeAgentBackendWithOptions(wrapperScript, workflowconfig.ClaudeCodeOptions{}, claudecode.Options{
			UsageURL:   server.URL,
			HTTPClient: client,
			ReadKeychain: func(context.Context, string) ([]byte, error) {
				keychainCalled = true
				return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-claude","expiresAt":%d}}`, validExpiry)), nil
			},
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(wrapper) error = %v", err)
		}
		wrapperObs, err := wrapperBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
		if err != nil {
			t.Fatalf("wrapper ReadCapacity() error = %v", err)
		}
		if keychainCalled {
			t.Fatal("wrapper ReadCapacity() queried default keychain despite undeclared CLAUDE_CONFIG_DIR")
		}
		if wrapperObs.AccountLabel != "wrapper@example.com" || wrapperObs.AccountState != "signed_in" {
			t.Fatalf("wrapper observation = (%q, %q), want (wrapper@example.com, signed_in)", wrapperObs.AccountLabel, wrapperObs.AccountState)
		}
		if wrapperObs.RateLimits != nil {
			t.Fatalf("wrapper observation inherited default profile RateLimits = %+v, want nil", wrapperObs.RateLimits)
		}

		overrideCmd := fmt.Sprintf("env CLAUDE_CONFIG_DIR=%q CLAUDE_CONFIG_DIR=%q %q", claudeDir, designDir, scriptPath)
		overrideBackend, err := buildClaudeAgentBackendWithOptions(overrideCmd, workflowconfig.ClaudeCodeOptions{}, overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(override) error = %v", err)
		}
		overrideObs, err := overrideBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
		if err != nil {
			t.Fatalf("override ReadCapacity() error = %v", err)
		}
		if overrideObs.AccountLabel != "design@example.com" || overrideObs.AccountState != "signed_in" {
			t.Fatalf("override observation = (%q, %q), want (design@example.com, signed_in)", overrideObs.AccountLabel, overrideObs.AccountState)
		}
		if overrideObs.RateLimits == nil || overrideObs.RateLimits.Primary == nil || overrideObs.RateLimits.Secondary == nil ||
			overrideObs.RateLimits.Primary.PercentUsed == nil || overrideObs.RateLimits.Secondary.PercentUsed == nil {
			t.Fatalf("override observation RateLimits = %+v, want primary and secondary windows from effective profile", overrideObs.RateLimits)
		}
		if *overrideObs.RateLimits.Primary.PercentUsed != 75 || *overrideObs.RateLimits.Secondary.PercentUsed != 88 {
			t.Fatalf("override observation usage = (%.0f, %.0f), want (75, 88) from effective profile B",
				*overrideObs.RateLimits.Primary.PercentUsed, *overrideObs.RateLimits.Secondary.PercentUsed)
		}

		envTerminatorCmd := fmt.Sprintf("env -- CLAUDE_CONFIG_DIR=%q %q", designDir, scriptPath)
		envTerminatorBackend, err := buildClaudeAgentBackendWithOptions(envTerminatorCmd, workflowconfig.ClaudeCodeOptions{}, overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(env --) error = %v", err)
		}
		envTerminatorObs, err := envTerminatorBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
		if err != nil {
			t.Fatalf("env -- ReadCapacity() error = %v", err)
		}
		if envTerminatorObs.AccountLabel != "design@example.com" || envTerminatorObs.AccountState != "signed_in" {
			t.Fatalf("env -- observation = (%q, %q), want (design@example.com, signed_in)", envTerminatorObs.AccountLabel, envTerminatorObs.AccountState)
		}
		if envTerminatorObs.RateLimits == nil || envTerminatorObs.RateLimits.Primary == nil || envTerminatorObs.RateLimits.Secondary == nil ||
			envTerminatorObs.RateLimits.Primary.PercentUsed == nil || envTerminatorObs.RateLimits.Secondary.PercentUsed == nil {
			t.Fatalf("env -- observation RateLimits = %+v, want primary and secondary windows from design profile", envTerminatorObs.RateLimits)
		}
		if *envTerminatorObs.RateLimits.Primary.PercentUsed != 75 || *envTerminatorObs.RateLimits.Secondary.PercentUsed != 88 {
			t.Fatalf("env -- observation usage = (%.0f, %.0f), want (75, 88) from design profile",
				*envTerminatorObs.RateLimits.Primary.PercentUsed, *envTerminatorObs.RateLimits.Secondary.PercentUsed)
		}

		subshellCmd := fmt.Sprintf("CLAUDE_CONFIG_DIR=%q sh -c 'CLAUDE_CONFIG_DIR=%s %s'", claudeDir, designDir, scriptPath)
		subshellBackend, err := buildClaudeAgentBackendWithOptions(subshellCmd, workflowconfig.ClaudeCodeOptions{}, overrides)
		if err != nil {
			t.Fatalf("buildClaudeAgentBackendWithOptions(subshell) error = %v", err)
		}
		subshellObs, err := subshellBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
		if err != nil {
			t.Fatalf("subshell ReadCapacity() error = %v", err)
		}
		if subshellObs.AccountLabel != "design@example.com" || subshellObs.AccountState != "signed_in" {
			t.Fatalf("subshell observation = (%q, %q), want (design@example.com, signed_in)", subshellObs.AccountLabel, subshellObs.AccountState)
		}
		if subshellObs.RateLimits != nil {
			t.Fatalf("subshell observation RateLimits = %+v, want nil when effective profile cannot be determined", subshellObs.RateLimits)
		}
	})
}

func TestClaudeWrapperDoesNotInheritAmbientDefaultProfile(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	defaultDir := filepath.Join(root, ".claude")
	if err := os.MkdirAll(defaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validExpiry := now.Add(time.Hour).UnixMilli()
	if err := os.WriteFile(filepath.Join(defaultDir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-default","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("CLAUDE_CONFIG_DIR", defaultDir)

	wrapperScript := filepath.Join(root, "claude-design-wrapper")
	wrapperBody := "#!/bin/sh\nprintf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"wrapper@example.com\"}'\n"
	if err := os.WriteFile(wrapperScript, []byte(wrapperBody), 0o700); err != nil {
		t.Fatal(err)
	}
	reset5h := now.Add(3 * time.Hour).Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":91,"resets_at":%q}}`, reset5h)
	}))
	t.Cleanup(server.Close)

	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)

	wrapperBackend, err := buildClaudeAgentBackendWithOptions(wrapperScript, workflowconfig.ClaudeCodeOptions{}, claudecode.Options{
		UsageURL:   server.URL,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(wrapper) error = %v", err)
	}
	obs, err := wrapperBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("wrapper ReadCapacity() error = %v", err)
	}
	if obs.AccountLabel != "wrapper@example.com" || obs.AccountState != "signed_in" {
		t.Fatalf("wrapper observation = (%q, %q), want (wrapper@example.com, signed_in)", obs.AccountLabel, obs.AccountState)
	}
	if obs.RateLimits != nil {
		t.Fatalf("wrapper observation inherited ambient CLAUDE_CONFIG_DIR/HOME RateLimits = %+v, want nil", obs.RateLimits)
	}

	profileADir := filepath.Join(root, "profile-a")
	if err := os.MkdirAll(profileADir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileADir, ".credentials.json"), []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-profile-a","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	profileBWrapper := filepath.Join(root, "design-wrapper")
	profileBWrapperBody := "#!/bin/sh\nprintf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"profile-b@example.com\"}'\n"
	if err := os.WriteFile(profileBWrapper, []byte(profileBWrapperBody), 0o700); err != nil {
		t.Fatal(err)
	}
	explicitWrapperKeychainCalled := false
	explicitWrapperBackend, err := buildClaudeAgentBackendWithOptions(
		fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", profileADir, profileBWrapper),
		workflowconfig.ClaudeCodeOptions{},
		claudecode.Options{
			UsageURL:   server.URL,
			HTTPClient: client,
			ReadKeychain: func(context.Context, string) ([]byte, error) {
				explicitWrapperKeychainCalled = true
				return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-profile-a","expiresAt":%d}}`, validExpiry)), nil
			},
			Now: func() time.Time { return now },
		},
	)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(explicit wrapper) error = %v", err)
	}
	explicitWrapperObs, err := explicitWrapperBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("explicit wrapper ReadCapacity() error = %v", err)
	}
	if explicitWrapperKeychainCalled {
		t.Fatal("explicit wrapper ReadCapacity() queried keychain despite opaque wrapper")
	}
	if explicitWrapperObs.AccountLabel != "profile-b@example.com" || explicitWrapperObs.AccountState != "signed_in" {
		t.Fatalf("explicit wrapper observation = (%q, %q), want (profile-b@example.com, signed_in)", explicitWrapperObs.AccountLabel, explicitWrapperObs.AccountState)
	}
	if explicitWrapperObs.RateLimits != nil {
		t.Fatalf("explicit wrapper observation attributed outer profile RateLimits = %+v, want nil", explicitWrapperObs.RateLimits)
	}
}

func TestParseClaudeCommandProfileHomeOverride(t *testing.T) {
	homeA := filepath.Join(t.TempDir(), "home-a")
	homeB := filepath.Join(t.TempDir(), "home-b")
	explicitDir := filepath.Join(t.TempDir(), "explicit")
	runnerHome := filepath.Join(t.TempDir(), "runner-home")

	cases := []struct {
		name              string
		command           string
		ambientEnv        map[string]string
		resolveLeading    leadingEnvResolver
		wantDir           string
		wantHome          string
		wantDisable       bool
		wantIgnoreAmbient bool
	}{
		{
			name:        "HOME override selects overridden home without custom config dir",
			command:     fmt.Sprintf("HOME=%q claude", homeB),
			wantHome:    homeB,
			wantDisable: false,
		},
		{
			name:        "env HOME override selects overridden home without custom config dir",
			command:     fmt.Sprintf("env HOME=%q claude", homeB),
			wantHome:    homeB,
			wantDisable: false,
		},
		{
			name:        "last HOME assignment wins",
			command:     fmt.Sprintf("HOME=%q env HOME=%q claude", homeA, homeB),
			wantHome:    homeB,
			wantDisable: false,
		},
		{
			name:        "leading HOME assignment into CLAUDE_CONFIG_DIR variable fails closed without shell resolver",
			command:     fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" claude`, homeB),
			ambientEnv:  map[string]string{"HOME": homeA},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:       "leading HOME assignment into CLAUDE_CONFIG_DIR variable uses shell resolver",
			command:    fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" claude`, homeB),
			ambientEnv: map[string]string{"HOME": homeA},
			resolveLeading: func(prefix string) (string, bool, string, bool, bool) {
				wantPrefix := fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude"`, homeB)
				if prefix != wantPrefix {
					t.Errorf("resolver prefix = %q, want %q", prefix, wantPrefix)
					return "", false, "", false, false
				}
				return filepath.Join(homeB, ".claude"), true, homeB, true, true
			},
			wantDir:     filepath.Join(homeB, ".claude"),
			wantDisable: false,
		},
		{
			name:        "leading HOME assignment into CLAUDE_CONFIG_DIR tilde fails closed without shell resolver",
			command:     fmt.Sprintf("HOME=%q CLAUDE_CONFIG_DIR=~/.claude claude", homeB),
			ambientEnv:  map[string]string{"HOME": homeA},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:       "leading HOME assignment into CLAUDE_CONFIG_DIR tilde uses shell resolver",
			command:    fmt.Sprintf("HOME=%q CLAUDE_CONFIG_DIR=~/.claude claude", homeB),
			ambientEnv: map[string]string{"HOME": homeA},
			resolveLeading: func(prefix string) (string, bool, string, bool, bool) {
				return filepath.Join(homeA, ".claude"), true, homeB, true, true
			},
			wantDir:     filepath.Join(homeA, ".claude"),
			wantDisable: false,
		},
		{
			name:       "leading HOME assignment into CLAUDE_CONFIG_DIR with wrapper skips shell resolver",
			command:    fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" design-wrapper`, homeB),
			ambientEnv: map[string]string{"HOME": homeA},
			resolveLeading: func(string) (string, bool, string, bool, bool) {
				t.Error("resolver should not run for opaque wrapper")
				return "", false, "", false, false
			},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:       "leading dependent assignments preserve subsequent env -u CLAUDE_CONFIG_DIR",
			command:    fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" env -u CLAUDE_CONFIG_DIR claude`, homeB),
			ambientEnv: map[string]string{"HOME": homeA, "CLAUDE_CONFIG_DIR": explicitDir},
			resolveLeading: func(string) (string, bool, string, bool, bool) {
				return filepath.Join(homeB, ".claude"), true, homeB, true, true
			},
			wantHome:          homeB,
			wantIgnoreAmbient: true,
		},
		{
			name:        "env HOME assignment does not expand into sibling CLAUDE_CONFIG_DIR argument",
			command:     fmt.Sprintf(`env HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" claude`, homeB),
			ambientEnv:  map[string]string{"HOME": homeA},
			wantDir:     filepath.Join(homeA, ".claude"),
			wantDisable: false,
		},
		{
			name:        "leading HOME assignment does not expand into env CLAUDE_CONFIG_DIR argument",
			command:     fmt.Sprintf(`HOME=%q env CLAUDE_CONFIG_DIR="$HOME/.claude" claude`, homeB),
			ambientEnv:  map[string]string{"HOME": homeA},
			wantDir:     filepath.Join(homeA, ".claude"),
			wantDisable: false,
		},
		{
			name:        "CLAUDE_CONFIG_DIR takes precedence over HOME",
			command:     fmt.Sprintf("HOME=%q CLAUDE_CONFIG_DIR=%q claude", homeB, explicitDir),
			wantDir:     explicitDir,
			wantDisable: false,
		},
		{
			name:        "ambient CLAUDE_CONFIG_DIR takes precedence over command HOME when not cleared",
			command:     fmt.Sprintf("HOME=%q claude", homeB),
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: false,
		},
		{
			name:              "env -u CLAUDE_CONFIG_DIR with HOME uses command HOME despite ambient CLAUDE_CONFIG_DIR",
			command:           fmt.Sprintf("env -u CLAUDE_CONFIG_DIR HOME=%q claude", homeB),
			ambientEnv:        map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantHome:          homeB,
			wantDisable:       false,
			wantIgnoreAmbient: true,
		},
		{
			name:              "env -u CLAUDE_CONFIG_DIR with inherited HOME uses default profile and ignores ambient CLAUDE_CONFIG_DIR",
			command:           "env -u CLAUDE_CONFIG_DIR claude",
			ambientEnv:        map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:           "",
			wantDisable:       false,
			wantIgnoreAmbient: true,
		},
		{
			name:              "empty CLAUDE_CONFIG_DIR with inherited HOME uses default profile and ignores ambient CLAUDE_CONFIG_DIR",
			command:           "CLAUDE_CONFIG_DIR= claude",
			ambientEnv:        map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:           "",
			wantDisable:       false,
			wantIgnoreAmbient: true,
		},
		{
			name:        "env -u CLAUDE_CONFIG_DIR with unset HOME disables default fallback",
			command:     "env -u CLAUDE_CONFIG_DIR -u HOME claude",
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:              "env -i with HOME uses command HOME despite ambient CLAUDE_CONFIG_DIR",
			command:           fmt.Sprintf("env -i HOME=%q claude", homeB),
			ambientEnv:        map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantHome:          homeB,
			wantDisable:       false,
			wantIgnoreAmbient: true,
		},
		{
			name:              "empty CLAUDE_CONFIG_DIR with HOME uses command HOME",
			command:           fmt.Sprintf("CLAUDE_CONFIG_DIR= HOME=%q claude", homeB),
			ambientEnv:        map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantHome:          homeB,
			wantDisable:       false,
			wantIgnoreAmbient: true,
		},
		{
			name:        "HOME tilde expands against runner home",
			command:     "HOME=~/design-profile claude",
			wantHome:    filepath.Join(runnerHome, "design-profile"),
			wantDisable: false,
		},
		{
			name:        "unset HOME disables default fallback",
			command:     "env -u HOME claude",
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "empty HOME disables default fallback",
			command:     "HOME= claude",
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "env -- passes following CLAUDE_CONFIG_DIR assignment",
			command:     fmt.Sprintf("env -- CLAUDE_CONFIG_DIR=%q claude", explicitDir),
			wantDir:     explicitDir,
			wantDisable: false,
		},
		{
			name:        "env -- treats following -u as executable rather than option",
			command:     fmt.Sprintf("env -- -u CLAUDE_CONFIG_DIR=%q claude", explicitDir),
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "double-quoted CLAUDE_CONFIG_DIR with ampersand resolves profile",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=%q claude", filepath.Join(explicitDir, "r&d")),
			wantDir:     filepath.Join(explicitDir, "r&d"),
			wantDisable: false,
		},
		{
			name:        "single-quoted CLAUDE_CONFIG_DIR with ampersand resolves profile",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR='%s' claude", filepath.Join(explicitDir, "r&d")),
			wantDir:     filepath.Join(explicitDir, "r&d"),
			wantDisable: false,
		},
		{
			name:        "backslash-escaped ampersand in CLAUDE_CONFIG_DIR resolves profile",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=%s claude", filepath.Join(explicitDir, `r\&d`)),
			wantDir:     filepath.Join(explicitDir, "r&d"),
			wantDisable: false,
		},
		{
			name:        "unquoted ampersand disables default fallback",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=%s claude", filepath.Join(explicitDir, "r&d")),
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "double-quoted command substitution disables default fallback",
			command:     `CLAUDE_CONFIG_DIR="$(pwd)/design" claude`,
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "double-quoted backtick substitution disables default fallback",
			command:     "CLAUDE_CONFIG_DIR=\"`pwd`/design\" claude",
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "double-quoted CLAUDE_CONFIG_DIR preserves backslash before ordinary character",
			command:     fmt.Sprintf(`CLAUDE_CONFIG_DIR="%s" claude`, filepath.Join(explicitDir, `team\design`)),
			wantDir:     filepath.Join(explicitDir, `team\design`),
			wantDisable: false,
		},
		{
			name:        "double-quoted CLAUDE_CONFIG_DIR unescapes doubled backslash",
			command:     fmt.Sprintf(`CLAUDE_CONFIG_DIR="%s" claude`, filepath.Join(explicitDir, `team\\design`)),
			wantDir:     filepath.Join(explicitDir, `team\design`),
			wantDisable: false,
		},
		{
			name:        "double-quoted CLAUDE_CONFIG_DIR unescapes dollar and backtick literally",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=\"%s\" claude", filepath.Join(explicitDir, `\$team\`+"`d")),
			wantDir:     filepath.Join(explicitDir, "$team`d"),
			wantDisable: false,
		},
		{
			name:        "wrapper with HOME override disables default fallback",
			command:     fmt.Sprintf("HOME=%q /usr/local/bin/claude-wrapper", homeB),
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "wrapper with explicit CLAUDE_CONFIG_DIR disables default fallback",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=%q /usr/local/bin/design-wrapper", explicitDir),
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "exec claude preserves inherited CLAUDE_CONFIG_DIR",
			command:     "exec claude",
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: false,
		},
		{
			name:        "exec with -l and -a preserves inherited CLAUDE_CONFIG_DIR",
			command:     "exec -l -a claude-design -- claude",
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: false,
		},
		{
			name:        "exec with -c clears environment and disables default fallback",
			command:     "exec -c claude",
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "exec -c env with explicit CLAUDE_CONFIG_DIR resolves profile",
			command:     fmt.Sprintf("exec -c env CLAUDE_CONFIG_DIR=%q claude", explicitDir),
			wantDir:     explicitDir,
			wantDisable: false,
		},
		{
			name:        "exec with leading CLAUDE_CONFIG_DIR resolves profile",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR=%q exec claude", explicitDir),
			wantDir:     explicitDir,
			wantDisable: false,
		},
		{
			name:        "exec with unknown flag disables default fallback",
			command:     "exec -x claude",
			ambientEnv:  map[string]string{"CLAUDE_CONFIG_DIR": explicitDir},
			wantDir:     "",
			wantDisable: true,
		},
		{
			name:        "shell-quoted CLAUDE_CONFIG_DIR preserves trailing space",
			command:     fmt.Sprintf("CLAUDE_CONFIG_DIR='%s ' claude", explicitDir),
			wantDir:     explicitDir + " ",
			wantDisable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				v, ok := tc.ambientEnv[key]
				return v, ok
			}
			got := parseClaudeCommandProfileWithResolver(tc.command, lookup, func() (string, error) {
				return runnerHome, nil
			}, tc.resolveLeading)
			want := claudeCommandProfile{
				configDir:               tc.wantDir,
				homeDir:                 tc.wantHome,
				disableDefaultConfigDir: tc.wantDisable,
				ignoreAmbientConfigDir:  tc.wantIgnoreAmbient,
			}
			if got != want {
				t.Fatalf("parseClaudeCommandProfile(%q) = %+v, want %+v", tc.command, got, want)
			}
		})
	}
}

func TestClaudeHomeOverrideReadsMatchingAccountAndUsage(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	runnerHome := filepath.Join(root, "runner-home")
	designHome := filepath.Join(root, "design-home")
	for _, home := range []string{runnerHome, designHome} {
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	validExpiry := now.Add(time.Hour).UnixMilli()
	if err := os.WriteFile(filepath.Join(runnerHome, ".claude", ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-runner","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(designHome, ".claude", ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", runnerHome)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	ambientConfigDir := filepath.Join(root, "ambient-config")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	claudeBin := filepath.Join(binDir, "claude")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$CLAUDE_CONFIG_DIR\" = %q ] || [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"design@example.com\"}'\nelif [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"runner@example.com\"}'\nelif [ \"$HOME\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"runner@example.com\"}'\nelif [ \"$HOME\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"design@example.com\"}'\nelse\n  exit 1\nfi\n", ambientConfigDir, filepath.Join(designHome, ".claude"), filepath.Join(runnerHome, ".claude"), runnerHome, designHome)
	if err := os.WriteFile(claudeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	reset5h := now.Add(3 * time.Hour).Format(time.RFC3339)
	reset7d := now.Add(96 * time.Hour).Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer tok-runner":
			_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":15,"resets_at":%q},"seven_day":{"utilization":42,"resets_at":%q}}`, reset5h, reset7d)
		case "Bearer tok-design":
			_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":75,"resets_at":%q},"seven_day":{"utilization":88,"resets_at":%q}}`, reset5h, reset7d)
		case "Bearer tok-backslash":
			_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":31,"resets_at":%q},"seven_day":{"utilization":64,"resets_at":%q}}`, reset5h, reset7d)
		case "Bearer tok-plain":
			_, _ = fmt.Fprintf(w, `{"five_hour":{"utilization":91,"resets_at":%q},"seven_day":{"utilization":95,"resets_at":%q}}`, reset5h, reset7d)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(server.Close)

	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)

	overrides := claudecode.Options{
		UsageURL:   server.URL,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	}
	defaultBackend, err := buildClaudeAgentBackendWithOptions(claudeBin, workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(default) error = %v", err)
	}
	designBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf("HOME=%q %q", designHome, claudeBin), workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(design) error = %v", err)
	}

	defaultObs, err := defaultBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("default ReadCapacity() error = %v", err)
	}
	designObs, err := designBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("design ReadCapacity() error = %v", err)
	}

	if defaultObs.AccountLabel != "runner@example.com" || defaultObs.RateLimits == nil || defaultObs.RateLimits.Primary == nil || *defaultObs.RateLimits.Primary.PercentUsed != 15 || *defaultObs.RateLimits.Secondary.PercentUsed != 42 {
		t.Fatalf("default observation = %+v, want runner@example.com with 15%%/42%%", defaultObs)
	}
	if designObs.AccountLabel != "design@example.com" || designObs.RateLimits == nil || designObs.RateLimits.Primary == nil || *designObs.RateLimits.Primary.PercentUsed != 75 || *designObs.RateLimits.Secondary.PercentUsed != 88 {
		t.Fatalf("design observation = %+v, want design@example.com with 75%%/88%%", designObs)
	}

	chainedCommand := fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" %q`, designHome, claudeBin)
	chainedBackend, err := buildClaudeAgentBackendWithOptions(chainedCommand, workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(chained HOME and CLAUDE_CONFIG_DIR) error = %v", err)
	}
	chainedObs, err := chainedBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("chained ReadCapacity() error = %v", err)
	}
	if chainedObs.RateLimits == nil || chainedObs.RateLimits.Primary == nil || chainedObs.RateLimits.Secondary == nil {
		t.Fatalf("chained observation missing rate limits: %+v", chainedObs)
	}
	switch chainedObs.AccountLabel {
	case "design@example.com":
		if *chainedObs.RateLimits.Primary.PercentUsed != 75 || *chainedObs.RateLimits.Secondary.PercentUsed != 88 {
			t.Fatalf("chained observation = %+v, want design@example.com with 75%%/88%%", chainedObs)
		}
	case "runner@example.com":
		if *chainedObs.RateLimits.Primary.PercentUsed != 15 || *chainedObs.RateLimits.Secondary.PercentUsed != 42 {
			t.Fatalf("chained observation = %+v, want runner@example.com with 15%%/42%%", chainedObs)
		}
	default:
		t.Fatalf("chained observation = %+v, want design@example.com (75%%/88%%) or runner@example.com (15%%/42%%)", chainedObs)
	}

	leftToRightShell := ""
	for _, candidate := range []string{"bash", "zsh", "sh"} {
		if _, err := exec.LookPath(candidate); err != nil {
			continue
		}
		resolvedDir, hasDir, _, _, ok := resolveLeadingAssignmentsWithShell(t.Context(), candidate)(fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude"`, designHome))
		if ok && hasDir && resolvedDir == filepath.Join(designHome, ".claude") {
			leftToRightShell = candidate
			break
		}
	}
	if leftToRightShell == "" {
		t.Fatal("expected at least one POSIX shell (bash, zsh, or sh) with left-to-right leading assignment expansion")
	}
	leftToRightBackend, err := buildClaudeAgentBackendWithOptions(chainedCommand, workflowconfig.ClaudeCodeOptions{Shell: leftToRightShell}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(%s chained HOME and CLAUDE_CONFIG_DIR) error = %v", leftToRightShell, err)
	}
	leftToRightObs, err := leftToRightBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("%s chained ReadCapacity() error = %v", leftToRightShell, err)
	}
	if leftToRightObs.AccountLabel != "design@example.com" || leftToRightObs.RateLimits == nil || leftToRightObs.RateLimits.Primary == nil || leftToRightObs.RateLimits.Secondary == nil ||
		*leftToRightObs.RateLimits.Primary.PercentUsed != 75 || *leftToRightObs.RateLimits.Secondary.PercentUsed != 88 {
		t.Fatalf("%s chained observation = %+v, want design@example.com with 75%%/88%%", leftToRightShell, leftToRightObs)
	}

	tildeCommand := fmt.Sprintf("HOME=%q CLAUDE_CONFIG_DIR=~/.claude %q", designHome, claudeBin)
	tildeBackend, err := buildClaudeAgentBackendWithOptions(tildeCommand, workflowconfig.ClaudeCodeOptions{Shell: leftToRightShell}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(%s tilde HOME and CLAUDE_CONFIG_DIR) error = %v", leftToRightShell, err)
	}
	tildeObs, err := tildeBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("%s tilde ReadCapacity() error = %v", leftToRightShell, err)
	}
	if tildeObs.RateLimits == nil || tildeObs.RateLimits.Primary == nil || tildeObs.RateLimits.Secondary == nil {
		t.Fatalf("%s tilde observation missing rate limits: %+v", leftToRightShell, tildeObs)
	}
	switch tildeObs.AccountLabel {
	case "design@example.com":
		if *tildeObs.RateLimits.Primary.PercentUsed != 75 || *tildeObs.RateLimits.Secondary.PercentUsed != 88 {
			t.Fatalf("%s tilde observation = %+v, want design@example.com with 75%%/88%%", leftToRightShell, tildeObs)
		}
	case "runner@example.com":
		if *tildeObs.RateLimits.Primary.PercentUsed != 15 || *tildeObs.RateLimits.Secondary.PercentUsed != 42 {
			t.Fatalf("%s tilde observation = %+v, want runner@example.com with 15%%/42%%", leftToRightShell, tildeObs)
		}
	default:
		t.Fatalf("%s tilde observation = %+v, want matching account and usage", leftToRightShell, tildeObs)
	}

	if err := os.Remove(filepath.Join(designHome, ".claude", ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	homeKeychainOverrides := overrides
	var gotHomeKeychainService string
	homeKeychainOverrides.ReadKeychain = func(_ context.Context, service string) ([]byte, error) {
		gotHomeKeychainService = service
		if service != "Claude Code-credentials" {
			return nil, fmt.Errorf("unexpected keychain service %q", service)
		}
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design","expiresAt":%d}}`, validExpiry)), nil
	}
	designKeychainBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf("HOME=%q %q", designHome, claudeBin), workflowconfig.ClaudeCodeOptions{}, homeKeychainOverrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(design keychain) error = %v", err)
	}
	designKeychainObs, err := designKeychainBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("design keychain ReadCapacity() error = %v", err)
	}
	if gotHomeKeychainService != "Claude Code-credentials" {
		t.Fatalf("HOME-only keychain service = %q, want %q", gotHomeKeychainService, "Claude Code-credentials")
	}
	if designKeychainObs.AccountLabel != "design@example.com" || designKeychainObs.RateLimits == nil || designKeychainObs.RateLimits.Primary == nil || designKeychainObs.RateLimits.Secondary == nil ||
		*designKeychainObs.RateLimits.Primary.PercentUsed != 75 || *designKeychainObs.RateLimits.Secondary.PercentUsed != 88 {
		t.Fatalf("design keychain observation = %+v, want design@example.com with 75%%/88%%", designKeychainObs)
	}

	if err := os.MkdirAll(ambientConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ambientConfigDir, ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", ambientConfigDir)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	execBackend, err := buildClaudeAgentBackendWithOptions("exec claude", workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(exec claude) error = %v", err)
	}
	execObs, err := execBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("exec claude ReadCapacity() error = %v", err)
	}
	if execObs.AccountLabel != "design@example.com" || execObs.AccountState != "signed_in" ||
		execObs.RateLimits == nil || execObs.RateLimits.Primary == nil || execObs.RateLimits.Secondary == nil ||
		*execObs.RateLimits.Primary.PercentUsed != 75 || *execObs.RateLimits.Secondary.PercentUsed != 88 {
		t.Fatalf("exec claude observation = %+v, want design@example.com with 75%%/88%%", execObs)
	}

	unsetBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf("env -u CLAUDE_CONFIG_DIR %q", claudeBin), workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(env -u CLAUDE_CONFIG_DIR) error = %v", err)
	}
	unsetObs, err := unsetBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("env -u CLAUDE_CONFIG_DIR ReadCapacity() error = %v", err)
	}
	if unsetObs.AccountLabel != "runner@example.com" || unsetObs.RateLimits == nil || unsetObs.RateLimits.Primary == nil || *unsetObs.RateLimits.Primary.PercentUsed != 15 || *unsetObs.RateLimits.Secondary.PercentUsed != 42 {
		t.Fatalf("env -u CLAUDE_CONFIG_DIR observation = %+v, want runner@example.com with 15%%/42%%", unsetObs)
	}

	if err := os.Remove(filepath.Join(runnerHome, ".claude", ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	keychainOverrides := overrides
	var gotKeychainService string
	keychainOverrides.ReadKeychain = func(_ context.Context, service string) ([]byte, error) {
		gotKeychainService = service
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-runner","expiresAt":%d}}`, validExpiry)), nil
	}
	unsetKeychainBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf("env -u CLAUDE_CONFIG_DIR %q", claudeBin), workflowconfig.ClaudeCodeOptions{}, keychainOverrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(env -u CLAUDE_CONFIG_DIR keychain) error = %v", err)
	}
	unsetKeychainObs, err := unsetKeychainBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("env -u CLAUDE_CONFIG_DIR keychain ReadCapacity() error = %v", err)
	}
	if gotKeychainService != "Claude Code-credentials" {
		t.Fatalf("keychain service = %q, want %q", gotKeychainService, "Claude Code-credentials")
	}
	if unsetKeychainObs.AccountLabel != "runner@example.com" || unsetKeychainObs.RateLimits == nil || unsetKeychainObs.RateLimits.Primary == nil || *unsetKeychainObs.RateLimits.Primary.PercentUsed != 15 || *unsetKeychainObs.RateLimits.Secondary.PercentUsed != 42 {
		t.Fatalf("env -u CLAUDE_CONFIG_DIR keychain observation = %+v, want runner@example.com with 15%%/42%%", unsetKeychainObs)
	}

	ampDir := filepath.Join(root, "r&d-profile")
	if err := os.MkdirAll(ampDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ampDir, ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-design","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	ampBinDir := filepath.Join(root, "amp-bin")
	if err := os.MkdirAll(ampBinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ampBin := filepath.Join(ampBinDir, "claude")
	ampScript := fmt.Sprintf("#!/bin/sh\nif [ \"$CLAUDE_CONFIG_DIR\" = %q ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"o\\047brien@example.com\"}'\nelse\n  exit 1\nfi\n", ampDir)
	if err := os.WriteFile(ampBin, []byte(ampScript), 0o700); err != nil {
		t.Fatal(err)
	}
	ampBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf("CLAUDE_CONFIG_DIR=%q %q", ampDir, ampBin), workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(ampersand dir) error = %v", err)
	}
	ampObs, err := ampBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("ampersand dir ReadCapacity() error = %v", err)
	}
	if ampObs.AccountLabel != "o'brien@example.com" || ampObs.AccountState != "signed_in" {
		t.Fatalf("ampersand dir account = (%q, %q), want (o'brien@example.com, signed_in)", ampObs.AccountLabel, ampObs.AccountState)
	}
	if ampObs.RateLimits == nil || ampObs.RateLimits.Primary == nil || ampObs.RateLimits.Secondary == nil ||
		*ampObs.RateLimits.Primary.PercentUsed != 75 || *ampObs.RateLimits.Secondary.PercentUsed != 88 {
		t.Fatalf("ampersand dir RateLimits = %+v, want 75%%/88%%", ampObs.RateLimits)
	}

	backslashDir := filepath.Join(root, `team\design`)
	plainDir := filepath.Join(root, "teamdesign")
	for _, dir := range []string{backslashDir, plainDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(backslashDir, ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-backslash","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, ".credentials.json"),
		[]byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-plain","expiresAt":%d}}`, validExpiry)), 0o600); err != nil {
		t.Fatal(err)
	}
	backslashBinDir := filepath.Join(root, "backslash-bin")
	if err := os.MkdirAll(backslashBinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	backslashBin := filepath.Join(backslashBinDir, "claude")
	backslashScript := fmt.Sprintf("#!/bin/sh\nif [ \"$CLAUDE_CONFIG_DIR\" = '%s' ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"backslash@example.com\"}'\nelif [ \"$CLAUDE_CONFIG_DIR\" = '%s' ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"plain@example.com\"}'\nelse\n  exit 1\nfi\n", backslashDir, plainDir)
	if err := os.WriteFile(backslashBin, []byte(backslashScript), 0o700); err != nil {
		t.Fatal(err)
	}
	backslashBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf(`CLAUDE_CONFIG_DIR="%s" %q`, backslashDir, backslashBin), workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(backslash dir) error = %v", err)
	}
	plainBackend, err := buildClaudeAgentBackendWithOptions(fmt.Sprintf(`CLAUDE_CONFIG_DIR="%s" %q`, plainDir, backslashBin), workflowconfig.ClaudeCodeOptions{}, overrides)
	if err != nil {
		t.Fatalf("buildClaudeAgentBackendWithOptions(plain dir) error = %v", err)
	}
	backslashObs, err := backslashBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("backslash dir ReadCapacity() error = %v", err)
	}
	plainObs, err := plainBackend.(runner.AgentCapacityReader).ReadCapacity(t.Context())
	if err != nil {
		t.Fatalf("plain dir ReadCapacity() error = %v", err)
	}
	if backslashObs.AccountLabel != "backslash@example.com" || backslashObs.RateLimits == nil || backslashObs.RateLimits.Primary == nil || backslashObs.RateLimits.Secondary == nil ||
		*backslashObs.RateLimits.Primary.PercentUsed != 31 || *backslashObs.RateLimits.Secondary.PercentUsed != 64 {
		t.Fatalf("backslash dir observation = %+v, want backslash@example.com with 31%%/64%%", backslashObs)
	}
	if plainObs.AccountLabel != "plain@example.com" || plainObs.RateLimits == nil || plainObs.RateLimits.Primary == nil || plainObs.RateLimits.Secondary == nil ||
		*plainObs.RateLimits.Primary.PercentUsed != 91 || *plainObs.RateLimits.Secondary.PercentUsed != 95 {
		t.Fatalf("plain dir observation = %+v, want plain@example.com with 91%%/95%%", plainObs)
	}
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
		reporter := providerprobe.ReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, name, clock, providerprobe.ReportProbes{
			Models: func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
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
	if err := provider.ValidateStart(t.Context(), resB, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "claude", Model: "test-model"}, schedB.ProviderObservations(), func(err error) error { return err }); !errors.Is(err, provider.ErrIdentityMismatch) {
		t.Fatalf("runnerB wrong backend start error = %v, want ErrIdentityMismatch", err)
	}
	if err := execB.Start(t.Context(), startIdentity); err != nil {
		t.Fatalf("replacement runnerB Start (production reporter + ProviderObservations + started event) failed: %v", err)
	}
	if err := schedB.ReleaseClaim(t.Context(), claimedB[0].ID, "completed"); err != nil {
		t.Fatalf("runnerB ReleaseClaim failed: %v", err)
	}
}

func TestStalledClaudeProfileResolverDoesNotDelayHeartbeat(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	designHome := filepath.Join(root, "design-home")
	if err := os.MkdirAll(filepath.Join(designHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(root, "stall.fifo")
	if out, err := exec.CommandContext(t.Context(), "mkfifo", fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v (%s)", err, out)
	}
	markerPath := filepath.Join(root, "resolver-calls.log")
	fakeBash := filepath.Join(root, "bash")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"auth status --json"*)
    printf '{"loggedIn":true,"authMethod":"claude.ai","email":"design@example.com"}'
    exit 0
    ;;
  *)
    printf 'resolve\n' >> %q
    cat < %q
    exit 0
    ;;
esac
`, markerPath, fifoPath)
	if err := os.WriteFile(fakeBash, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	reportCtx, cancel := context.WithCancel(t.Context())
	usage := &runner.ProviderUsage{}
	pollerDone := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-pollerDone
	})

	workflowPath := filepath.Join(root, "WORKFLOW.md")
	workflowBody := fmt.Sprintf("---\ntracker:\n  kind: hub_native\nagents:\n  backends:\n  - id: claude-design\n    kind: claude_code\n    command: %q\n    options:\n      shell: %q\n---\nWork the issue.\n",
		fmt.Sprintf(`HOME=%q CLAUDE_CONFIG_DIR="$HOME/.claude" claude`, designHome),
		fakeBash,
	)
	if err := os.WriteFile(workflowPath, []byte(workflowBody), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := globalconfig.Config{
		Projects: []globalconfig.Project{
			{ID: "example", Workdir: root, Workflow: workflowPath},
		},
	}

	go func() {
		defer close(pollerDone)
		providerprobe.RunPoller(reportCtx, providerprobe.Poller{
			Configuration: func() globalconfig.Config { return cfg },
			Usage:         usage,
			BuildBackend:  buildAgentBackendContext,
			Now:           func() time.Time { return now },
			Jitter:        func(time.Duration) time.Duration { return 0 },
		})
	}()

	reporter := providerprobe.ReportsWithProbes(
		reportCtx,
		func() globalconfig.Config { return cfg },
		"example-runner",
		func() time.Time { return now },
		providerprobe.ReportProbes{
			Models: providerprobe.ModelsFunc(buildAgentBackendContext),
		},
		usage,
	)

	firstReports, err := reporter(t.Context())
	if err != nil {
		t.Fatalf("first reporter() error = %v", err)
	}
	if len(firstReports) != 1 || firstReports[0].Backend != "claude-design" {
		t.Fatalf("first reporter() = %+v, want 1 claude-design report", firstReports)
	}

	testenv.WaitUntil(t, t.Context(), func() error {
		raw, readErr := os.ReadFile(markerPath)
		if readErr != nil || !strings.Contains(string(raw), "resolve\n") {
			return fmt.Errorf("waiting for async profile resolver invocation")
		}
		return nil
	})

	secondReports, err := reporter(t.Context())
	if err != nil {
		t.Fatalf("second reporter() error = %v", err)
	}
	if len(secondReports) != 1 || secondReports[0].Backend != "claude-design" {
		t.Fatalf("second reporter() = %+v, want 1 claude-design report", secondReports)
	}

	cancel()
	<-pollerDone

	raw, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read resolver marker: %v", err)
	}
	calls := strings.Count(string(raw), "resolve\n")
	if calls != 1 {
		t.Fatalf("resolver shell invocations = %d, want 1 (cached in async probe, never synchronous on report path)", calls)
	}
}

type stalledInitializeCodexTransport struct {
	mu      sync.Mutex
	methods []string
	closed  bool
}

func (s *stalledInitializeCodexTransport) NewTransport(context.Context) (codex.Transport, error) {
	return s, nil
}

func (s *stalledInitializeCodexTransport) Send(ctx context.Context, msg codex.Message) error {
	s.mu.Lock()
	if msg.Method != "" {
		s.methods = append(s.methods, msg.Method)
	}
	s.mu.Unlock()
	return ctx.Err()
}

func (*stalledInitializeCodexTransport) Receive(ctx context.Context) (codex.Message, error) {
	<-ctx.Done()
	return codex.Message{}, ctx.Err()
}

func (s *stalledInitializeCodexTransport) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSchedulerProviderObservationHonorsActiveRequestContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		setupCtx, cancelSetup := context.WithCancel(t.Context())
		defer cancelSetup()

		transport := &stalledInitializeCodexTransport{}
		cfg := globalconfig.Config{}
		reporter := providerprobe.ReportsWithProbes(setupCtx, func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerprobe.ReportProbes{
			Models: func(ctx context.Context, _ workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
				server, err := codex.NewAppServer(transport)
				if err != nil {
					return nil, err
				}
				agent, err := codex.NewAgentBackend(server, codex.Options{})
				if err != nil {
					return nil, err
				}
				return agent.ListModels(ctx, runner.AgentProcessRequest{})
			},
		})

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v2/capabilities":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version":               "dev",
					"protocol_majors":       []int{2},
					"event_schema_versions": []int{1},
					"features": []string{
						"native_issues",
						"scoped_collaboration",
						"repository_policy",
						tracker.NativeProviderCapacityCapability,
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"organization_id": "org_test",
					"project_id":      "prj_test",
					"profile":         "native",
				})
			default:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			}
		})
		httpClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		})}
		client, err := hubclient.New(hubclient.Config{
			URL:         "https://hub.test",
			TokenSource: func() string { return "fixture" },
			HTTPClient:  httpClient,
		})
		if err != nil {
			t.Fatalf("hubclient.New() error = %v", err)
		}
		scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"local": "prj_test"},
			Machine:           hubclient.Machine{ID: "machine-test", Hostname: "host-1", DisplayName: "host-1", Capacity: 1, Version: "test"},
			HeartbeatInterval: time.Minute,
			LeaseTTL:          5 * time.Minute,
			Now:               time.Now,
			ProviderReports:   reporter,
		})
		if err != nil {
			t.Fatalf("hubclient.NewScheduler() error = %v", err)
		}

		heartbeatCtx, cancelHeartbeat := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelHeartbeat()

		err = scheduler.Heartbeat(heartbeatCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Heartbeat() error = %v, want context.DeadlineExceeded", err)
		}
		if setupCtx.Err() != nil {
			t.Fatalf("setupCtx.Err() = %v, want nil (setup context must stay live)", setupCtx.Err())
		}
		transport.mu.Lock()
		methods := slices.Clone(transport.methods)
		closed := transport.closed
		transport.mu.Unlock()
		if !slices.Contains(methods, "initialize") {
			t.Fatalf("transport methods = %v, want initialize", methods)
		}
		if !closed {
			t.Fatal("stalled codex transport was not closed after heartbeat context expired")
		}
	})
}
