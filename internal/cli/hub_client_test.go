package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/providerprobe"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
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

func TestNewHubSchedulingTokenAuthHeartbeatReportsProviderUsage(t *testing.T) {
	t.Setenv("HUB_WORKER_TOKEN", "worker-token")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	root := t.TempDir()
	claudeBin := filepath.Join(root, "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\nprintf '{\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"email\":\"ops@example.com\"}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(root, "WORKFLOW.md")
	workflowBody := fmt.Sprintf("---\ntracker:\n  kind: hub_native\nagents:\n  backends:\n  - id: claude\n    kind: claude_code\n    command: %q\n---\nWork the issue.\n", claudeBin)
	if err := os.WriteFile(workflow, []byte(workflowBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var heartbeats []struct {
		ProviderReports []providercapacity.Report `json:"provider_reports"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/capabilities":
			_, _ = fmt.Fprintf(w, `{"protocol_majors":[2],"event_schema_versions":[1],"features":["native_issues","scoped_collaboration","repository_policy",%q,%q]}`, tracker.NativeProviderCapacityCapability, tracker.NativeLocalChecksCapability)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/organizations/org_example/projects/prj_example":
			_, _ = w.Write([]byte(`{"profile":"native"}`))
		case r.Method == http.MethodPost && (r.URL.Path == "/api/v2/organizations/org_example/projects/prj_example/machines/machine-token/heartbeat" || r.URL.Path == "/api/v2/organizations/org_example/projects/prj_example/machines/register"):
			var body struct {
				ProviderReports []providercapacity.Report `json:"provider_reports"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode heartbeat: %v", err)
			}
			mu.Lock()
			heartbeats = append(heartbeats, body)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	usage := &runner.ProviderUsage{}
	refreshes := 0
	pct := 42.0
	cfg := globalconfig.Config{
		Client: globalconfig.HubClient{
			URL:              server.URL,
			TokenEnvironment: "HUB_WORKER_TOKEN",
			MachineID:        "machine-token",
			OrganizationID:   "org_example",
			NativeProjects:   map[string]string{"example": "prj_example"},
			Capacity:         2,
		},
		Projects: []globalconfig.Project{{ID: "example", Workdir: root, Workflow: workflow}},
	}
	if !providerprobe.PublishesReports(cfg) {
		t.Fatal("providerprobe.PublishesReports(token-auth cfg) = false, want true")
	}
	var providerConfigs atomic.Pointer[providerprobe.ConfigurationSnapshot]
	poller := providerprobe.Poller{
		Configuration:  func() globalconfig.Config { return cfg },
		Usage:          usage,
		PublishConfigs: providerConfigs.Store,
		Now:            func() time.Time { return now },
		Timeout:        providerprobe.DefaultPollTimeout,
		BuildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
			return fakePollerCapacityBackend{
				account: backend.ID,
				read: func(context.Context) (runner.CapacityObservation, error) {
					refreshes++
					return runner.CapacityObservation{
						Billing:       "subscription",
						AccountID:     "acct-ops",
						AccountLabel:  "ops@example.com",
						AccountState:  "signed_in",
						AccountKnown:  true,
						Authenticated: true,
						Status:        runner.CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Secondary: &telemetry.RateLimitBucket{
								WindowKind:  "weekly",
								PercentUsed: &pct,
								ObservedAt:  &now,
							},
						},
					}, nil
				},
			}, nil
		},
	}
	poller.PollOnce(t.Context())
	if refreshes != 1 {
		t.Fatalf("poller refreshes = %d, want 1", refreshes)
	}
	source, err := newHubScheduling(t.Context(), cfg, "test", hubSchedulingOptions{
		workspaceSupport: testWorkspaceSupport,
		providerUsage:    usage,
		providerConfigs:  providerConfigs.Load,
		now:              func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("newHubScheduling() error = %v", err)
	}
	scheduler := source.(*hubclient.Scheduler)
	if err := scheduler.Heartbeat(t.Context()); err != nil {
		t.Fatalf("Heartbeat() error = %v", err)
	}
	if refreshes != 1 {
		t.Fatalf("refreshes after heartbeat = %d, want 1 (heartbeat must not refresh inline)", refreshes)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) != 1 || len(heartbeats[0].ProviderReports) != 1 {
		t.Fatalf("heartbeats = %+v, want 1 heartbeat with 1 provider report", heartbeats)
	}
	report := heartbeats[0].ProviderReports[0]
	if report.Backend != "claude" || report.AccountLabel != "ops@example.com" || report.AccountState != "signed_in" || report.Availability != "available" {
		t.Fatalf("provider report = (%q, %q, %q, %q), want (claude, ops@example.com, signed_in, available)", report.Backend, report.AccountLabel, report.AccountState, report.Availability)
	}
	if len(report.UsageWindows) != 1 || report.UsageWindows[0].Kind != "weekly" || report.UsageWindows[0].PercentUsed == nil || *report.UsageWindows[0].PercentUsed != 42 {
		t.Fatalf("provider report usage_windows = %+v, want weekly 42%%", report.UsageWindows)
	}
}
