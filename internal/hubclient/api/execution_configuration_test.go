package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestExecutionConfigurationProtocol(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		storedPolicy   string
		localBackends  []config.AgentBackend
		change         func(*policy.Approval)
		wantError      string
		wantReviewBack string
	}{
		{name: "server values bypass authored resolver"},
		{name: "previous Hub refuses explicitly", change: func(a *policy.Approval) { a.ExecutionConfiguration = nil }, wantError: "unsupported execution configuration version"},
		{name: "future version refuses explicitly", change: func(a *policy.Approval) { a.ExecutionConfiguration.Version++ }, wantError: "unsupported execution configuration version"},
		{name: "wrong policy refuses explicitly", change: func(a *policy.Approval) { a.ExecutionConfiguration.PolicyID = "policy_other" }, wantError: "policy_mismatch"},
		{name: "missing values refuses explicitly", change: func(a *policy.Approval) { a.ExecutionConfiguration.Values = json.RawMessage(`{}`) }, wantError: "execution configuration"},
		{
			name:           "stored legacy configured backend id loads through execution configuration",
			storedPolicy:   `{"enabled":true,"normal_model":"server-model","default_level":"normal","levels":{"normal":{"model":"normal","effort":"medium"}},"stages":{"code":{"issue_complexity":false},"review":{"backend":"agy-review","model":"gemini-4-neon-medium"}}}`,
			localBackends:  []config.AgentBackend{{ID: "agy-review", Kind: config.AgentBackendAntigravity}},
			wantReviewBack: "agy-review",
		},
		{
			name:          "stored legacy unknown backend id fails closed",
			storedPolicy:  `{"enabled":true,"normal_model":"server-model","default_level":"normal","levels":{"normal":{"model":"normal","effort":"medium"}},"stages":{"code":{"issue_complexity":false},"review":{"backend":"unknown-review","model":"gemini-4-neon-medium"}}}`,
			localBackends: []config.AgentBackend{{ID: "agy-review", Kind: config.AgentBackendAntigravity}},
			wantError:     "invalid Cloud model selection",
		},
		{
			name:          "execution configuration with unknown backend id fails closed",
			localBackends: []config.AgentBackend{{ID: "agy-review", Kind: config.AgentBackendAntigravity}},
			change: func(a *policy.Approval) {
				bad := config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{
					Enabled: new(true),
					Stages:  map[string]config.ModelSelectionStage{"review": {Backend: new("unknown-review"), Model: new("gemini-4-neon-medium")}},
				})
				var values map[string]any
				if err := json.Unmarshal(a.ExecutionConfiguration.Values, &values); err != nil {
					t.Fatal(err)
				}
				values["model_selection"] = bad
				raw, err := json.Marshal(values)
				if err != nil {
					t.Fatal(err)
				}
				a.ExecutionConfiguration.Values = raw
			},
			wantError: "execution configuration has invalid model selection",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := config.Default().ForNativeTracker()
			cfg.Gate.Run = "printf server-command"
			cfg.Gate.Validator.Enabled = true
			cfg.Gate.SecurityAudit.Enabled = true
			cfg.Agent.MaxTurns = 23
			cfg.Worker.ExtraNetworkDomains = []string{"example.test"}
			cfg.Worker.AllowLocalBinding = new(true)
			shared := config.Workflow{Config: cfg, Prompt: "Server instructions.", SharedPrompt: "## Issue Contract\n\n- Acceptance criteria\n- Execution evidence\n"}
			descriptor, err := config.ResolvePolicy(shared)
			if err != nil {
				t.Fatal(err)
			}
			digest := policy.Digest([]byte("future authored format"))
			descriptor.Authored = &policy.Authored{Version: 999, Digest: digest, Files: map[string]string{"WORKFLOW.md": "---\n: invalid: [\n---\n"}}
			descriptor.SourceRevision, descriptor.SourceDigest, descriptor.ConfigDigest = digest, digest, digest
			descriptor = descriptor.WithID()
			if err := descriptor.Validate(); err != nil {
				t.Fatal(err)
			}
			if _, err := config.ApplyNativePolicy(config.Workflow{Config: config.Default()}, descriptor); err == nil {
				t.Fatal("fixture must reject authored policy resolution")
			}
			selection := config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{Enabled: new(true), Stages: map[string]config.ModelSelectionStage{"code": {Model: new("server-model"), Effort: new("medium")}}})
			if test.storedPolicy != "" {
				recovered, err := config.UnmarshalStoredModelSelection([]byte(test.storedPolicy))
				if err != nil {
					t.Fatalf("UnmarshalStoredModelSelection() error = %v", err)
				}
				selection = config.ResolveCloudModelSelection(recovered, config.ModelSelection{})
			}
			execution, err := config.NewExecutionConfiguration(shared, descriptor, selection)
			if err != nil {
				t.Fatal(err)
			}
			approval := policy.Approval{Policy: descriptor, ExecutionConfiguration: execution}
			if test.change != nil {
				test.change(&approval)
			}
			client, err := New(Config{URL: "https://execution.example.test", TokenSource: func() string { return "worker" }, HTTPClient: &http.Client{Transport: executionRoundTrip(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				if strings.HasSuffix(r.URL.Path, "/policy") {
					if r.URL.Query().Get("execution_configuration") != "1" {
						t.Error("runner did not request execution configuration version")
					}
					_ = json.NewEncoder(w).Encode(approval)
				} else {
					raw, _ := json.Marshal(selection)
					_ = json.NewEncoder(w).Encode(tracker.NativeProject{ModelSelection: raw})
				}
				return w.Result(), nil
			})}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			local := config.Workflow{Config: config.Default()}
			local.Config.Agents.Backends = test.localBackends
			local.Config.Worker.GitHubToken = "local-credential"
			local.Config.Workspace.Root = "local-workspaces"
			local.Config.Hooks.BeforeRun = "local-hook"
			local.Config.Agent.MaxConcurrentAgents = 7
			resolved, err := native.ResolveProjectWorkflow(t.Context(), local, nil)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want %s", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if resolved.Config.Gate.Run != "printf server-command" || !resolved.Config.Gate.Validator.Enabled || !resolved.Config.Gate.SecurityAudit.Enabled || resolved.Config.Agent.MaxTurns != 23 || !resolved.Config.Worker.EffectiveAllowLocalBinding() || !reflect.DeepEqual(resolved.Config.Worker.ExtraNetworkDomains, []string{"example.test"}) || resolved.Prompt != "Server instructions." {
				t.Fatal("runner replaced server execution values")
			}
			if resolved.Config.EffectiveModelSelection().Stages["code"].Model == nil || *resolved.Config.EffectiveModelSelection().Stages["code"].Model != "server-model" || *resolved.Config.EffectiveModelSelection().Stages["code"].Effort != "medium" {
				t.Fatal("runner replaced server model or effort")
			}
			if test.wantReviewBack != "" {
				reviewStage := resolved.Config.EffectiveModelSelection().Stages["review"]
				if reviewStage.Backend == nil || *reviewStage.Backend != test.wantReviewBack || reviewStage.Model == nil || *reviewStage.Model != "gemini-4-neon-medium" {
					t.Fatalf("runner lost recovered review backend id: %+v", reviewStage)
				}
			}
			if resolved.Config.Worker.GitHubToken != "local-credential" || resolved.Config.Workspace.Root != "local-workspaces" || resolved.Config.Hooks.BeforeRun != "local-hook" || resolved.Config.Agent.MaxConcurrentAgents != 7 {
				t.Fatal("runner lost local execution inputs")
			}
			pinned, err := config.ResolvePolicy(resolved)
			if err != nil || !reflect.DeepEqual(pinned, descriptor) {
				t.Fatalf("runner re-resolved pinned policy: %v", err)
			}
			contract, err := resolved.Config.PolicyIssueContract()
			if err != nil || !reflect.DeepEqual(contract.Sections, []string{"Acceptance criteria", "Execution evidence"}) {
				t.Fatalf("runner re-resolved pinned issue contract: %v", err)
			}
			if !reflect.DeepEqual(orchestrator.ConfigFromWorkflow(resolved.Config).IssueContract.Sections, contract.Sections) {
				t.Fatal("scheduler setup re-resolved authored policy")
			}
			native.ApplyHeartbeatChanges(&runnerauth.HeartbeatChanges{Cursor: "configuration-cursor", PolicyID: descriptor.ID})
			state := native.heartbeatProject()
			state.mu.Lock()
			state.approval, state.approvalSet = approval, true
			state.mu.Unlock()
			shared.Config.Gate.Run = "printf updated-command"
			nextSelection := config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{Enabled: new(true), Stages: map[string]config.ModelSelectionStage{"code": {Model: new("updated-model")}}})
			approval.ExecutionConfiguration, err = config.NewExecutionConfiguration(shared, descriptor, nextSelection)
			if err != nil {
				t.Fatal(err)
			}
			updated, err := native.ResolveProjectWorkflow(t.Context(), local, nil)
			if err != nil || updated.Config.EffectiveModelSelection().Stages["code"].Model == nil || *updated.Config.EffectiveModelSelection().Stages["code"].Model != "updated-model" || updated.Config.Gate.Run != "printf updated-command" {
				t.Fatalf("new execution reused cached configuration: %v", err)
			}
			if resolved.Config.EffectiveModelSelection().Stages["code"].Model == nil || *resolved.Config.EffectiveModelSelection().Stages["code"].Model != "server-model" || resolved.Config.Gate.Run != "printf server-command" {
				t.Fatal("configuration refresh changed a running attempt")
			}
		})
	}
}

func TestReplacementClientResolvesApprovedInputPaths(t *testing.T) {
	t.Parallel()
	sources := config.ProjectDefinitionSources{
		Workflow:  []byte("Run the approved work.\n"),
		Config:    []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/example-project\nbudget:\n  pricing_path: config/approved.yaml\n"),
		HasConfig: true, WorkflowPath: "WORKFLOW.md", ConfigPath: "detent.yaml",
	}
	shared, err := config.ParseProjectDefinition(sources)
	if err != nil {
		t.Fatal(err)
	}
	revision := strings.Repeat("a", 40)
	shared.Definition.Revision = revision
	descriptor, err := config.ResolvePolicy(shared)
	if err != nil {
		t.Fatal(err)
	}
	selection := config.ResolveCloudModelSelection(config.ModelSelection{}, config.ModelSelection{})
	execution, err := config.NewExecutionConfiguration(shared, descriptor, selection)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, overlay string
	}{
		{name: "original client"},
		{name: "replacement client", overlay: "schema: 1\nbudget:\n  pricing_path: config/conflicting.yaml\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localSources := sources
			localSources.LocalConfig, localSources.HasLocalConfig = []byte(tc.overlay), tc.overlay != ""
			local, err := config.ParseProjectDefinition(localSources)
			if err != nil {
				t.Fatal(err)
			}
			client, err := New(Config{
				URL: "https://execution.example.test", TokenSource: func() string { return "worker" },
				HTTPClient: &http.Client{Transport: executionRoundTrip(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch req.URL.Path {
					case "/api/v2/organizations/org_example/projects/prj_example":
						_ = json.NewEncoder(w).Encode(tracker.NativeProject{})
					case "/api/v2/organizations/org_example/projects/prj_example/policy":
						_ = json.NewEncoder(w).Encode(policy.Approval{Policy: descriptor, ExecutionConfiguration: execution})
					default:
						t.Errorf("unexpected request %s", req.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := native.ResolveProjectWorkflow(t.Context(), local, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resolved.Config.Budget.PricingPath != "config/approved.yaml" || resolved.Definition.Revision != revision || resolved.Config.Policy.ID != descriptor.ID {
				t.Fatalf("resolved pricing path %q, revision %q, policy %q", resolved.Config.Budget.PricingPath, resolved.Definition.Revision, resolved.Config.Policy.ID)
			}
		})
	}
}
