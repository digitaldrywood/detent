package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNewHubSchedulingRegistersRuntimeCapacityAndVersion(t *testing.T) {
	t.Setenv("HUB_WORKER_TOKEN", "worker-token")
	registered := make(chan hubclient.Machine, 1)
	descriptor := policy.Descriptor{SourceRevision: strings.Repeat("a", 40), SourceDigest: policy.Digest([]byte("source")), ConfigDigest: policy.Digest([]byte("config")), Gates: policy.Gates{Kind: "human_review", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("stop")), MergeMethod: "squash"}}.WithID()
	claims := 0
	handler := http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/v1/repositories/acme/widgets/policy/observed":
			response.WriteHeader(http.StatusNoContent)
		case "/api/v1/repositories/acme/widgets/policy":
			_ = json.NewEncoder(response).Encode(policy.Approval{Policy: descriptor})
		case "/api/v1/machines/register":
			var machine hubclient.Machine
			if err := json.NewDecoder(request.Body).Decode(&machine); err != nil {
				t.Errorf("decode machine: %v", err)
			}
			registered <- machine
			_ = json.NewEncoder(response).Encode(machine)
		case "/api/v1/claims":
			claims++
			response.WriteHeader(http.StatusConflict)
			_, _ = response.Write([]byte(`{"code":"no_claimable_work","message":"none"}`))
		default:
			http.NotFound(response, request)
		}
	})
	previousTransport := http.DefaultTransport
	http.DefaultTransport = readinessRoundTripper(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	cfg := globalconfig.Config{
		Client: globalconfig.HubClient{URL: "http://hub.test", TokenEnvironment: "HUB_WORKER_TOKEN", MachineID: "machine-a"},
		Global: globalconfig.Settings{MaxConcurrentAgents: 4},
	}
	source, err := newHubScheduling(t.Context(), cfg, "", hubSchedulingOptions{workspaceSupport: testWorkspaceSupport})
	if err != nil {
		t.Fatalf("newHubScheduling(t.Context(), ) error = %v", err)
	}
	for _, projectID := range []string{"", "legacy"} {
		t.Run("project="+projectID, func(t *testing.T) {
			issues, err := source.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{ProjectID: projectID, Repository: "acme/widgets", Policy: descriptor})
			if err == nil || !strings.Contains(err.Error(), "generic Hub tracker mode was removed") || len(issues) != 0 {
				t.Fatalf("FetchCandidateIssues() = %#v, %v", issues, err)
			}
		})
	}
	if claims != 0 {
		t.Fatalf("legacy claims = %d, want 0", claims)
	}
	select {
	case machine := <-registered:
		t.Fatalf("unmapped project registered legacy machine %#v", machine)
	default:
	}
}

func TestHubSchedulingUsesEnrolledIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "private", "identity.json")
	file, err := runnerauth.Initialize(path, "https://hub.example.test")
	if err != nil {
		t.Fatal(err)
	}
	file.Identity.OrganizationID = "org_example"
	file.Identity.ProjectIDs = []tracker.ProjectID{"prj_example"}
	if err := runnerauth.Save(path, file); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		scope  string
		change func(*globalconfig.HubClient)
		valid  bool
	}{
		{"enrolled", "projects", func(*globalconfig.HubClient) {}, true},
		{"hostname identity override", "projects", func(c *globalconfig.HubClient) { c.MachineID = "hostname" }, false},
		{"foreign organization", "projects", func(c *globalconfig.HubClient) { c.OrganizationID = "org_other" }, false},
		{"foreign project", "projects", func(c *globalconfig.HubClient) { c.NativeProjects = map[string]string{"native": "prj_other"} }, false},
		{"Cloud project discovery pending", "projects", func(c *globalconfig.HubClient) { c.NativeProjects = nil }, true},
		{"organization future project", "organization", func(c *globalconfig.HubClient) { c.NativeProjects = map[string]string{"native": "prj_later"} }, true},
		{"organization foreign organization", "organization", func(c *globalconfig.HubClient) { c.OrganizationID = "org_other" }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			file.Identity.Scope = test.scope
			if err := runnerauth.Save(path, file); err != nil {
				t.Fatal(err)
			}
			cfg := globalconfig.Config{Client: globalconfig.HubClient{URL: file.HubURL, IdentityFile: path, OrganizationID: "org_example", NativeProjects: map[string]string{"native": "prj_example"}}, Global: globalconfig.Settings{MaxConcurrentAgents: 1}}
			test.change(&cfg.Client)
			_, err := newHubScheduling(t.Context(), cfg, "test", hubSchedulingOptions{workspaceSupport: testWorkspaceSupport})
			if (err == nil) != test.valid {
				t.Fatalf("configured=%v, want %v: %v", err == nil, test.valid, err)
			}
		})
	}
}

func TestNewHubSchedulingRequiresConfiguredToken(t *testing.T) {
	t.Setenv("EMPTY_HUB_TOKEN", "")
	_, err := newHubScheduling(t.Context(), globalconfig.Config{Client: globalconfig.HubClient{URL: "https://hub.example.test", TokenEnvironment: "EMPTY_HUB_TOKEN"}}, "dev")
	if err == nil {
		t.Fatal("newHubScheduling(t.Context(), ) error = nil, want missing token error")
	}
}

func TestNewHubSchedulingTokenRunnerProbesProviderStatusAndUsage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires POSIX sh")
	}
	t.Setenv("HUB_WORKER_TOKEN", "worker-token")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")

	workdir := t.TempDir()
	scriptPath := filepath.Join(t.TempDir(), "fake-claude.sh")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ] && [ \"$2\" = \"status\" ]; then\n  printf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiKeySource\":\"none\",\"email\":\"token-runner@example.com\"}'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	workflowPath := filepath.Join(workdir, "WORKFLOW.md")
	workflow := "---\nagents:\n  backends:\n    - id: claude\n      kind: claude_code\n      command: " + scriptPath + "\n  routes:\n    - name: default\n      default: true\n      backend: claude\n      model: sonnet\n---\nWork on the issue.\n"
	if err := os.WriteFile(workflowPath, []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotReports []providercapacity.Report
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/capabilities"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"protocol_majors":       []int{2},
				"event_schema_versions": []int{1},
				"features":              []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeProviderCapacityCapability},
			})
		case r.URL.Path == "/api/v2/organizations/org_example/projects/prj_example":
			_ = json.NewEncoder(w).Encode(tracker.NativeProject{Profile: "native"})
		case r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/machines/register") || strings.HasSuffix(r.URL.Path, "/heartbeat")):
			var payload struct {
				ProviderReports []providercapacity.Report `json:"provider_reports"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode heartbeat: %v", err)
			}
			gotReports = payload.ProviderReports
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()

	usage := &runner.ProviderUsage{}
	now := time.Now().UTC().Truncate(time.Second)
	pct := 37.0
	usage.Observe("claude", &telemetry.RateLimits{
		Secondary: &telemetry.RateLimitBucket{WindowKind: "seven_day", PercentUsed: &pct, ObservedAt: &now},
	})

	cfg := globalconfig.Config{
		Client: globalconfig.HubClient{
			URL:              server.URL,
			TokenEnvironment: "HUB_WORKER_TOKEN",
			MachineID:        "machine-token",
			OrganizationID:   "org_example",
			NativeProjects:   map[string]string{"native": "prj_example"},
		},
		Global:   globalconfig.Settings{MaxConcurrentAgents: 2},
		Projects: []globalconfig.Project{{ID: "native", Workflow: workflowPath, Workdir: workdir, Weight: 1}},
	}
	source, err := newHubScheduling(t.Context(), cfg, "test", hubSchedulingOptions{
		workspaceSupport: testWorkspaceSupport,
		providerUsage:    usage,
	})
	if err != nil {
		t.Fatalf("newHubScheduling() error = %v", err)
	}
	scheduler := source.(*hubclient.Scheduler)
	if err := scheduler.Heartbeat(t.Context()); err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if len(gotReports) != 1 {
		t.Fatalf("provider_reports = %+v, want 1 report", gotReports)
	}
	report := gotReports[0]
	if report.Backend != "claude" || report.Billing != "subscription" || report.AccountIdentity != "token-runner@example.com" {
		t.Fatalf("report = %+v, want claude subscription token-runner@example.com", report)
	}
	if len(report.UsageWindows) != 1 || report.UsageWindows[0].Kind != "seven_day" || report.UsageWindows[0].PercentUsed == nil || *report.UsageWindows[0].PercentUsed != 37 {
		t.Fatalf("UsageWindows = %+v, want seven_day 37%%", report.UsageWindows)
	}
}
