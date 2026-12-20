package dispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/codex"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/provider"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestProviderPreviewAdmission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"empty", "combined empty", "candidate", "paused during admission", "empty paused during admission", "stale draining receipt", "operator drain", "drain pending preview", "drain pending readiness", "drain pending second page", "drain during claim"} {
		t.Run(mode, func(t *testing.T) {
			issueID := "wi_test"
			if mode == "empty" || mode == "combined empty" || mode == "empty paused during admission" {
				issueID = ""
			}
			discoveryCtx, cancelDiscovery := context.WithCancel(t.Context())
			defer cancelDiscovery()
			previews := 0
			claims := 0
			observations := 0
			requirement := providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "sol"}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{"protocol_majors": []int{2}, "event_schema_versions": []int{1}, "features": []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeDispatchWaitCapability}})
				case "/api/v2/organizations/org_test/projects/prj_test/claims/preview":
					previews++
					if mode == "drain pending preview" || mode == "drain pending second page" && previews == 2 {
						cancelDiscovery()
						<-r.Context().Done()
						return
					}
					if mode == "drain pending second page" {
						_, _ = w.Write([]byte(`{"items":[{"work_item_id":"wi_test","state":"Todo","title":"test"}],"next":1}`))
						return
					}
					if issueID == "" {
						_, _ = w.Write([]byte(`{"items":[]}`))
					} else {
						_, _ = w.Write([]byte(`{"items":[{"work_item_id":"wi_test","state":"Todo","title":"test"}]}`))
					}
				case "/api/v2/organizations/org_test/projects/prj_test/claims":
					claims++
					if mode == "drain pending second page" || mode == "drain during claim" {
						if mode == "drain during claim" {
							cancelDiscovery()
						}
						if r.Context().Err() != nil {
							t.Error("discovery cancellation reached the claim context")
						}
						_ = json.NewEncoder(w).Encode(tracker.NativeLease{ID: "lease-test", WorkItemID: "wi_test", FencingToken: 7})
						return
					}
					w.WriteHeader(http.StatusConflict)
					if issueID == "" {
						_, _ = w.Write([]byte(`{"code":"no_claimable_work","message":"No work"}`))
					} else {
						_, _ = w.Write([]byte(`{"code":"provider_capacity","message":"private customer prompt token=secret"}`))
					}
				case "/api/v2/organizations/org_test/projects/prj_test/work-items/wi_test":
					if r.URL.Query().Get("view") == "recovery" {
						_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_test", Revision: 1}, State: "Todo", Title: "test"}})
						return
					}
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			client, err := newTestClient(t, Config{URL: "https://hub.test", TokenSource: func() string { return "test-token" }, HTTPClient: providerHandlerClient(handler)})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_test", "prj_test")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			scheduler := &Scheduler{
				client: client, now: func() time.Time { return now }, sessionID: func() (string, error) { return "test-session", nil },
				heartbeatInterval: time.Minute, nativeHeartbeats: map[tracker.ProjectID]time.Time{"prj_test": now},
				providerReports: func(context.Context) ([]providercapacity.Report, error) { return nil, nil },
			}
			if mode == "stale draining receipt" || mode == "operator drain" {
				scheduler.machine.Update = &runnerauth.UpdateObservation{Receipt: &runnerauth.UpdateReceipt{Status: "draining", DrainReason: "execution worker protocol is incompatible with the controller"}}
				if mode == "operator drain" {
					control, err := newTestClient(t, Config{URL: "https://hub.test", TokenSource: func() string { return "fixture" }, Enrollment: fixtureEnrollment(true, "")})
					if err != nil {
						t.Fatal(err)
					}
					control.Enrollment().ApplyRouting(runnerauth.RoutingSnapshot{Routing: runnerauth.Routing{State: "draining"}})
					scheduler.client = control
					scheduler.SetClaimAdmission(func() (func(), bool) { return func() {}, true })
				}
			}
			if mode == "drain pending second page" || mode == "drain during claim" {
				scheduler.providerReports = nil
			}
			request := orchestrator.SchedulingRequest{BeginDiscovery: func(context.Context) (context.Context, context.CancelFunc) { return discoveryCtx, func() {} }, CandidateReady: func(ctx context.Context, _ connector.Issue) bool {
				if mode == "drain pending readiness" {
					cancelDiscovery()
					<-ctx.Done()
					return false
				}
				return true
			}, ProviderRequirement: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
				if issueID == "" {
					t.Error("empty preview should not resolve a model")
				}
				return requirement, nil
			}, CandidateClaimObserved: func(_ context.Context, candidate connector.Issue, allowed bool, predicate string, required *providercapacity.Requirement) {
				observations++
				if mode == "drain pending second page" || mode == "drain during claim" {
					return
				}
				if candidate.ID != issueID || allowed || predicate != "hub_claim.provider_capacity" || required == nil || *required != requirement {
					t.Fatalf("claim observation: issue=%s allowed=%t predicate=%s requirement=%+v", candidate.ID, allowed, predicate, required)
				}
			}}
			if mode == "paused during admission" || mode == "empty paused during admission" {
				request.CandidateAdmission = func(connector.Issue) (func(), bool) {
					scheduler.SetClaimAdmission(func() (func(), bool) { return nil, false })
					return func() {}, true
				}
				native.ApplyHeartbeatChanges(&runnerauth.HeartbeatChanges{Cursor: "fixture", Claimable: true})
				source, _ := NewNativeConnector(native)
				issues, err := scheduler.fetchNativeCandidate(t.Context(), request, source)
				if err != nil || len(issues) != 0 || claims != 0 || observations != 0 {
					t.Fatalf("paused candidate claimed: claims=%d observations=%d issues=%+v err=%v", claims, observations, issues, err)
				}
				if !native.ClaimHint() {
					t.Fatal("local drain cleared the Hub claim hint")
				}
				scheduler.SetClaimAdmission(nil)
				request.CandidateAdmission = nil
				issues, err = scheduler.fetchNativeCandidate(t.Context(), request, source)
				if err != nil || len(issues) != 0 || claims != 1 {
					t.Fatalf("released drain did not resume claims: claims=%d issues=%+v err=%v", claims, issues, err)
				}
				if got, want := native.ClaimHint(), issueID != ""; got != want {
					t.Fatalf("Hub exhaustion hint=%t want=%t", got, want)
				}
				return
			}
			result, err := scheduler.claimPreviewCandidates(t.Context(), request, fixtureConnector(native), tracker.NativeClaim{}, mode == "combined empty")
			if strings.HasPrefix(mode, "drain pending") || mode == "drain during claim" {
				wantClaims := 0
				if mode == "drain pending second page" || mode == "drain during claim" {
					wantClaims = 1
				}
				if err != nil || claims != wantClaims || len(result.Candidates) != wantClaims {
					t.Fatalf("draining preview: claims=%d candidates=%+v error=%v", claims, result.Candidates, err)
				}
				if wantClaims == 1 {
					lease := result.Candidates[0].Lease
					if lease.ID != "lease-test" || lease.WorkItemID != "wi_test" || lease.FencingToken != 7 {
						t.Fatalf("drain lost claim identity: %+v", lease)
					}
				}
				return
			}
			if mode == "operator drain" {
				if claims != 0 || observations != 0 || err != nil {
					t.Fatalf("paused candidate claimed: claims=%d observations=%d err=%v", claims, observations, err)
				}
				return
			}

			if mode == "combined empty" {
				if previews != 1 || claims != 0 || observations != 0 || !errors.Is(err, ErrNoClaimableWork) {
					t.Fatalf("empty discovery: previews=%d claims=%d observations=%d err=%v", previews, claims, observations, err)
				}
				return
			}
			if claims != 1 || issueID == "" && (!errors.Is(err, ErrNoClaimableWork) || observations != 0) || issueID != "" && (hubErrorCode(err) != "provider_capacity" || observations != 1) {
				t.Fatalf("preview: claims=%d observations=%d error=%v", claims, observations, err)
			}
		})
	}
}

// Dispatch must not call any workspace operation before acquiring a claim.
type providerPreviewWorkspace struct{ workspace.Backend }

func TestProviderSchedulerEndToEnd(t *testing.T) {
	t.Parallel()
	for _, unavailable := range []string{"env-equivalent projects", "empty reports", "catalog failure", "intake off during admission", "fallback", "fail", "local wait", "bounded", "plain", "known waits", "six slots", "provider slots", "mixed providers", "provider hydration", "stage slots", "exhausted subscription", "revoked lease after quota reset"} {
		t.Run(unavailable, func(t *testing.T) { t.Parallel(); testProviderSchedulerEndToEnd(t, unavailable) })
	}
}

func testProviderSchedulerEndToEnd(t *testing.T, unavailable string) {
	t.Helper()
	batch := unavailable == "six slots" || unavailable == "provider slots" || unavailable == "mixed providers" || unavailable == "provider hydration" || unavailable == "stage slots" || unavailable == "exhausted subscription"
	service, err := hubserver.Open(t.Context(), dispatchPostgresConfig(t, hubserver.Config{Content: newHubContentStore(), RunDetails: &archivedRunDetails{}, InitialAdminToken: []byte("provider-test-admin")}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	httpClient := providerHandlerClient(service.Handler())
	const hubURL = "https://hub.test"
	admin, err := newTestClient(t, Config{URL: hubURL, TokenSource: func() string { return "provider-test-admin" }, HTTPClient: httpClient})
	if err != nil {
		t.Fatal(err)
	}
	organization := tracker.OrganizationID("org_example")
	var project tracker.NativeProject
	if err := admin.Request(t.Context(), http.MethodPost, "/api/v2/organizations/"+string(organization)+"/projects", map[string]any{"name": "capacity", "idempotency_key": "capacity", "grant_access": true, "states": []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: "Rework", Dispatchable: true}}}, &project); err != nil {
		t.Fatal(err)
	}
	var otherProject tracker.NativeProject
	if err := admin.Request(t.Context(), http.MethodPost, "/api/v2/organizations/"+string(organization)+"/projects", map[string]any{"name": "other project", "idempotency_key": "other-project", "grant_access": true, "states": []tracker.NativeState{{Name: "Todo", Dispatchable: true}}}, &otherProject); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "private", "identity.json")
	file, err := runnerauth.Initialize(path, hubURL)
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := admin.CreateRunnerEnrollment(t.Context(), organization, runnerauth.EnrollmentRequest{Binding: file.Identity.Binding, ProjectIDs: []tracker.ProjectID{project.ID, otherProject.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, TTLSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	machine := Machine{BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, ID: file.Identity.MachineID, Hostname: "customer", DisplayName: "Runner", Capacity: 2, Version: "test"}
	if batch {
		machine.Capacity = 6
	}
	var enrolledIdentity runnerauth.Identity
	redemption := runnerauth.Redemption{BackendIsolation: machine.BackendIsolation, Binding: file.Identity.Binding, Credential: file.Credential, Hostname: machine.Hostname, DisplayName: machine.DisplayName, Capacity: machine.Capacity, Version: machine.Version}
	if err := fixtureRunnerRequest(t, admin, enrollment.Token, http.MethodPost, "/api/v2/organizations/"+string(organization)+"/runner-enrollments/redeem", redemption, &enrolledIdentity); err != nil {
		t.Fatal(err)
	}
	file.Identity = enrolledIdentity
	if err := runnerauth.Save(path, file); err != nil {
		t.Fatal(err)
	}
	routing := runnerauth.RoutingChange{ExpectedRevision: 1, Routing: runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: machine.Capacity, ProjectIDs: []tracker.ProjectID{project.ID, otherProject.ID}}}
	if unavailable == "plain" {
		routing.ProjectIDs = []tracker.ProjectID{project.ID}
	}
	if err := admin.Request(t.Context(), http.MethodPut, "/api/v2/organizations/"+string(organization)+"/runners/"+file.Identity.RunnerID+"/routing", routing, nil); err != nil {
		t.Fatal(err)
	}
	client, err := newTestClient(t, Config{URL: hubURL, IdentityFile: path, HTTPClient: httpClient})
	if err != nil {
		t.Fatal(err)
	}
	native, err := admin.Native(organization, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := clientTestPolicy()
	if _, err := native.ApproveProjectPolicy(t.Context(), policy.Change{Policy: descriptor}); err != nil {
		t.Fatal(err)
	}
	other, err := admin.Native(organization, otherProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ApproveProjectPolicy(t.Context(), policy.Change{Policy: descriptor}); err != nil {
		t.Fatal(err)
	}
	if unavailable != "env-equivalent projects" {
		if err := admin.Request(t.Context(), http.MethodPut, "/api/v2/organizations/"+string(organization)+"/projects/"+string(otherProject.ID)+"/model-selection", map[string]any{
			"idempotency_key":   "other-unsupported-backend",
			"expected_revision": "1",
			"selection": map[string]any{
				"stages": map[string]any{
					"code": map[string]any{"backend": "antigravity", "model": "gemini-4-neon-medium"},
				},
			},
		}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := other.CreateIssue(t.Context(), tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "other-unsupported"}, Title: "higher priority unsupported project", Body: "```detent-agent\nschema: 1\nmodel: astra\n```" + issueContractTestSections, State: "Todo", Priority: new(1)}); err != nil {
			t.Fatal(err)
		}
	}
	if unavailable == "known waits" {
		for i := range 12 {
			createIndependentNativeIssue(t, native, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("waiting-%d", i)}, Title: "Known waiting work", State: "Rework"})
		}
	}
	titles := []string{"unsupported model", "compatible model"}
	if unavailable == "env-equivalent projects" {
		titles = []string{"compatible model"}
	}
	if batch {
		titles = []string{"rework-0", "rework-1", "rework-2", "independent-0", "independent-1", "independent-2", "independent-3", "independent-4"}
	}
	for _, title := range titles {
		model := "sol"
		state := "Todo"
		var labels []string
		if title == "unsupported model" {
			state = "Rework"
			if unavailable != "local wait" && unavailable != "plain" {
				model = "astra"
				labels = []string{"unsupported-backend"}
			}
		}
		if strings.HasPrefix(title, "rework-") {
			state = "Rework"
		}
		body := "```detent-agent\nschema: 1\nmodel: " + model + "\n```" + issueContractTestSections
		createIndependentNativeIssue(t, native, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: title}, Title: title, Body: body, State: state, Labels: labels})
	}
	if unavailable == "env-equivalent projects" {
		createIndependentNativeIssue(t, other, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "other-compatible"}, Title: "other project work", Body: issueContractTestSections, State: "Todo"})
	}
	report := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "work", SharedAccountAlias: "team", Models: []string{"sol"}, MaxConcurrent: 1, Availability: "available", ObservedAt: time.Now()}
	if batch {
		report.MaxConcurrent = 6
	}
	if unavailable == "provider slots" {
		report.MaxConcurrent = 2
	}
	if unavailable == "mixed providers" {
		report.MaxConcurrent = 1
	}
	if unavailable == "exhausted subscription" {
		report.Availability = "exhausted"
		report.ResetAt = report.ObservedAt.Add(time.Hour)
	}
	providerReports := func(context.Context) ([]providercapacity.Report, error) {
		if unavailable == "empty reports" {
			return nil, nil
		}
		if unavailable == "catalog failure" {
			return nil, fmt.Errorf("%w: catalog unavailable", providercapacity.ErrCatalogUnavailable)
		}
		reports := []providercapacity.Report{report}
		if unavailable == "mixed providers" {
			reports = append(reports, providercapacity.Report{Provider: "anthropic", Backend: "claude", AccountAlias: "other", Models: []string{"sonnet"}, MaxConcurrent: 2, Availability: "available", ObservedAt: report.ObservedAt})
		}
		return reports, nil
	}
	if unavailable == "plain" {
		providerReports = nil
	}
	nativeProjects := map[string]tracker.ProjectID{"native": project.ID}
	if unavailable == "env-equivalent projects" {
		nativeProjects["other"] = otherProject.ID
	}
	scheduler, err := newTestScheduler(client, SchedulerConfig{OrganizationID: organization, NativeProjects: nativeProjects, Machine: machine, HeartbeatInterval: 30 * time.Second, LeaseTTL: 90 * time.Second, ProviderReports: providerReports})
	if err != nil {
		t.Fatal(err)
	}
	backend, launches := providerWorkspaceWrapper(t)
	cfg := config.Default()
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
		{ID: "antigravity", Kind: config.AgentBackendAntigravity, Protocol: "stream-json", Command: "agy"},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "unsupported-backend", Backend: "antigravity", Model: "gemini-4-neon-medium", Selector: selector.Selector{Labels: selector.Labels{Include: []string{"unsupported-backend"}}}},
		{Name: "default", Backend: "codex", Default: true},
	}
	cfg.Agents.ModelSelection = config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			runner.RoleCode:   {Model: new("gpt-5.6-sol"), Effort: new("medium")},
			runner.RoleRework: {Model: new("gpt-5.6-sol"), Effort: new("medium")},
		},
	}
	localRunner, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: &providerPreviewWorkspace{}, AgentBackend: backend, AgentBackends: map[string]runner.AgentBackend{"codex": backend, "antigravity": backend}})
	if err != nil {
		t.Fatal(err)
	}
	request := orchestrator.SchedulingRequest{ProjectID: "native", Policy: descriptor,
		WorkflowStates: []string{"Rework", "Todo"}, DispatchPriorityByState: []string{"Rework", "Todo"}, CandidateLimit: 2,
		CandidateKnownWait: func(issue connector.Issue) bool { return unavailable == "known waits" && issue.State == "Rework" },
		CandidateReady: func(_ context.Context, issue connector.Issue) bool {
			if unavailable == "known waits" && issue.State == "Rework" {
				t.Fatal("known wait consumed readiness evaluation")
			}
			return (unavailable != "local wait" && unavailable != "plain") || issue.State != "Rework"
		},
		ProviderRequirement: func(ctx context.Context, issue connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
			if (unavailable == "local wait" || unavailable == "plain") && issue.State == "Rework" {
				t.Fatal("unready head reached model selection")
			}
			return localRunner.DispatchCapacity(ctx, runner.RunRequest{Issue: issue, ProviderReports: reports})
		}}
	if unavailable == "env-equivalent projects" {
		commands := []string{"codex app-server", "/usr/bin/env GOFLAGS=-p=6 GOMAXPROCS=6 codex --config shell_environment_policy.inherit=all app-server"}
		canonical := config.Default()
		canonical.Codex.Command = commands[0]
		report.LocalBackends = []providercapacity.LocalBackend{{Identity: config.ProviderIdentity(canonical.AgentBackendConfigs()[0]), Models: append([]string(nil), report.Models...)}}
		for i, selected := range []struct {
			name   string
			client *NativeClient
		}{{"native", native}, {"other", other}} {
			cfg := config.Default()
			cfg.Codex.Command = commands[i]
			cfg.Agents.Routes = []config.AgentRoute{{Name: "default", Backend: "codex", Model: "sol", Default: true}}
			provider := backend
			workspaces, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			local, err := runner.NewRunner(runner.Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg}, Workspace: workspaces, AgentBackend: provider})
			if err != nil {
				t.Fatal(err)
			}
			request := orchestrator.SchedulingRequest{ProjectID: selected.name, Policy: descriptor, WorkflowStates: []string{"Todo"}, ProviderRequirement: func(ctx context.Context, issue connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
				return local.DispatchCapacity(ctx, runner.RunRequest{Issue: issue, ProviderReports: reports})
			}}
			candidates, err := scheduler.FetchCandidateIssues(t.Context(), request)
			if err != nil || len(candidates) != 1 {
				t.Fatalf("project %s claim: candidates=%v err=%v", selected.name, candidates, err)
			}
			issue := candidates[0]
			if _, err := scheduler.AdoptClaim(t.Context(), issue, time.Now()); err != nil {
				t.Fatal(err)
			}
			execution := scheduler.RunExecution(issue.ID)
			if execution == nil {
				t.Fatal("claim has no execution")
			}
			identity := tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "sol"}
			if err := execution.Start(t.Context(), identity); err != nil {
				t.Fatalf("project %s start: %v", selected.name, err)
			}
			root := t.TempDir()
			turn, err := provider.RunTurn(t.Context(), runner.AgentTurnRequest{Workspace: root, Model: "sol", Prompt: "Complete example work", Environment: procgroup.Environment{Variables: workspace.EnvironmentVariables(workspace.Info{Path: root}, workspace.Issue{ID: issue.ID, Identifier: issue.Identifier})}}, nil)
			if err != nil || turn.ThreadID != "thread-example" || turn.TurnID != "turn-example" {
				t.Fatalf("project %s turn=%+v error=%v", selected.name, turn, err)
			}
			attempt, err := selected.client.NativeAttempt(t.Context(), tracker.NativeWorkItemID(issue.ID), execution.(interface {
				DiagnosticAttempt(runnerauth.DiagnosticAttempt) runnerauth.DiagnosticAttempt
			}).DiagnosticAttempt(runnerauth.DiagnosticAttempt{}).NativeAttemptID)
			if err != nil || attempt.Identity == nil || attempt.Identity.Backend != "codex" || attempt.Identity.Model != "sol" {
				t.Fatalf("project %s durable start=%+v err=%v", selected.name, attempt, err)
			}
			if err := execution.Finish(t.Context(), "succeeded"); err != nil {
				t.Fatal(err)
			}
			if err := scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
				t.Fatal(err)
			}
			current, err := selected.client.Issue(t.Context(), tracker.NativeWorkItemID(issue.ID))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := selected.client.SetArchived(t.Context(), current.WorkItemID, current.Revision, true, nativeMutationKey()); err != nil {
				t.Fatal(err)
			}
		}
		if *launches != 2 {
			t.Fatalf("provider turns=%d, want 2", *launches)
		}
		return
	}
	if unavailable == "empty reports" || unavailable == "catalog failure" {
		transport := fixtureClient(client).requests.Load()
		published := false
		fixtureClient(client).requests.Store(executionRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/heartbeat") || strings.HasSuffix(r.URL.Path, "/machines/register")) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(strings.NewReader(string(raw)))
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(raw, &payload); err != nil {
					t.Fatal(err)
				}
				value, present := payload["provider_reports"]
				if !present || string(value) != "[]" {
					t.Fatalf("empty provider report omitted: %s", raw)
				}
				published = true
			}
			return transport.RoundTrip(r)
		}))
		if unavailable == "catalog failure" {
			now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
			scheduler.now = func() time.Time { return now }
			if err := scheduler.Heartbeat(t.Context()); err != nil {
				t.Fatalf("periodic Heartbeat() tick 1 with ErrCatalogUnavailable = %v, want nil", err)
			}
			if !scheduler.nativeHeartbeats[project.ID].Equal(now) {
				t.Fatalf("nativeHeartbeats after tick 1 = %v, want %v", scheduler.nativeHeartbeats[project.ID], now)
			}
		}
		issues, err := scheduler.FetchCandidateIssues(t.Context(), request)
		if len(issues) != 0 || len(scheduler.nativeClaims) != 0 || *launches != 0 || !published {
			t.Fatalf("empty reporter: issues=%v claims=%d launches=%d published=%t err=%v", issues, len(scheduler.nativeClaims), *launches, published, err)
		}
		if unavailable == "catalog failure" {
			if !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) {
				t.Fatalf("catalog error=%v, want ErrSchedulingUnavailable wrapping ErrCatalogUnavailable", err)
			}
			now := time.Date(2026, 12, 8, 10, 0, 30, 0, time.UTC)
			scheduler.now = func() time.Time { return now }
			if err := scheduler.Heartbeat(t.Context()); err != nil {
				t.Fatalf("periodic Heartbeat() tick 2 with ErrCatalogUnavailable = %v, want nil", err)
			}
			if !scheduler.nativeHeartbeats[project.ID].Equal(now) {
				t.Fatalf("nativeHeartbeats after tick 2 = %v, want %v", scheduler.nativeHeartbeats[project.ID], now)
			}
		}
		return
	}
	if unavailable == "intake off during admission" {
		request.CandidateAdmission = func(connector.Issue) (func(), bool) { return nil, false }
		issues, err := scheduler.FetchCandidateIssues(t.Context(), request)
		if err != nil || len(issues) != 0 || len(scheduler.nativeClaims) != 0 {
			t.Fatalf("intake-off preview claimed work: %v, %v", issues, err)
		}
		return
	}
	if batch {
		request.AdmissionLimit, request.CandidateLimit = 6, 14
		admittedRework := 0
		if unavailable == "stage slots" {
			request.CandidateAdmitted = func(issue connector.Issue) {
				if issue.State == "Rework" {
					admittedRework++
				}
			}
			request.CandidateReady = func(_ context.Context, issue connector.Issue) bool {
				return issue.State != "Rework" || admittedRework == 0
			}
		}
		ready := request.CandidateReady
		evaluations := 0
		request.CandidateReady = func(ctx context.Context, issue connector.Issue) bool {
			evaluations++
			return ready(ctx, issue)
		}
		request.ProviderRequirement = func(_ context.Context, issue connector.Issue, _ []providercapacity.Report) (providercapacity.Requirement, error) {
			if unavailable == "mixed providers" && issue.State == "Todo" {
				return providercapacity.Requirement{Role: runner.RoleCode, Backend: "claude", Model: "sonnet"}, nil
			}
			return providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "sol"}, nil
		}
		transport := fixtureClient(client).requests.Load()
		if unavailable == "provider hydration" {
			var acquired []tracker.NativeLease
			var recoveryIDs []string
			released := make(map[tracker.LeaseID]int)
			fixtureClient(client).requests.Store(executionRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Query().Get("view") == "recovery" {
					parts := strings.Split(r.URL.Path, "/")
					recoveryIDs = append(recoveryIDs, parts[len(parts)-1])
					if len(recoveryIDs) == 2 {
						return nil, errors.New("injected hydration failure")
					}
				}
				response, err := transport.RoundTrip(r)
				if err == nil && response.StatusCode == http.StatusOK && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims") {
					payload, readErr := io.ReadAll(response.Body)
					if readErr != nil {
						t.Fatal(readErr)
					}
					if err := response.Body.Close(); err != nil {
						t.Fatal(err)
					}
					response.Body = io.NopCloser(strings.NewReader(string(payload)))
					var lease tracker.NativeLease
					if err := json.Unmarshal(payload, &lease); err != nil {
						t.Fatal(err)
					}
					acquired = append(acquired, lease)
				}
				if err == nil && response.StatusCode < 300 && strings.HasSuffix(r.URL.Path, "/release") {
					parts := strings.Split(r.URL.Path, "/")
					released[tracker.LeaseID(parts[len(parts)-2])]++
				}
				return response, err
			}))
			first, err := scheduler.FetchCandidateIssues(t.Context(), request)
			if err != nil || len(first) != 1 || len(acquired) != 1 || len(recoveryIDs) != 1 {
				t.Fatalf("provider hydration first = %d issues, %d leases, %d recoveries, %v", len(first), len(acquired), len(recoveryIDs), err)
			}
			second, err := scheduler.FetchCandidateIssues(t.Context(), request)
			if err == nil || len(second) != 0 || len(acquired) != 2 || len(recoveryIDs) != 2 {
				t.Fatalf("provider hydration second = %d issues, %d leases, %d recoveries, %v", len(second), len(acquired), len(recoveryIDs), err)
			}
			if first[0].ID != string(acquired[0].WorkItemID) || first[0].ID != recoveryIDs[0] || recoveryIDs[1] != string(acquired[1].WorkItemID) || recoveryIDs[0] == recoveryIDs[1] {
				t.Fatal("failed hydration did not retain only the successfully hydrated lease")
			}
			if len(scheduler.nativeClaims) != 1 || len(scheduler.claims) != 1 || len(scheduler.claimPolicies) != 1 || len(released) != 1 {
				t.Fatal("failed hydration retained claims outside the hydrated lease")
			}
			for i, lease := range acquired {
				if lease.ProviderReservation == nil || released[lease.ID] != i {
					t.Fatalf("lease %s: reservation=%v releases=%d, want %d", lease.ID, lease.ProviderReservation, released[lease.ID], i)
				}
				_, cached := fixtureLeaseCached(t, client, native.Scope(), lease.WorkItemID)
				if cached != (i == 0) {
					t.Fatalf("lease %s cache retained=%t", lease.ID, cached)
				}
			}
			retained := scheduler.nativeClaims[first[0].ID]
			if !reflect.DeepEqual(retained.lease.ProviderReservation, acquired[0].ProviderReservation) || retained.lease.PolicyID != descriptor.ID {
				t.Fatal("retained lease lost its provider reservation or immutable policy")
			}
			fixtureClient(client).requests.Store(transport)
			if err := scheduler.ReleaseClaim(t.Context(), first[0].ID, "dispatch_deferred"); err != nil {
				t.Fatal(err)
			}
		}
		fetchBatch := func() ([]connector.Issue, error) {
			var admitted []connector.Issue
			for range request.AdmissionLimit {
				evaluations = 0
				got, err := scheduler.FetchCandidateIssues(t.Context(), request)
				if err != nil {
					return admitted, err
				}
				if evaluations > request.CandidateLimit {
					t.Fatalf("preview evaluated %d candidates, budget %d", evaluations, request.CandidateLimit)
				}
				if len(got) == 0 {
					break
				}
				if len(got) != 1 {
					t.Fatalf("preview admitted %d items in one handoff, want 1", len(got))
				}
				admitted = append(admitted, got...)
			}
			return admitted, nil
		}
		issues, err := fetchBatch()
		want := 6
		if unavailable == "provider slots" {
			want = 2
		}
		if unavailable == "mixed providers" {
			want = 3
		}
		if err != nil || len(issues) != want || issues[0].State != "Rework" {
			t.Fatalf("provider batch = %d, %v, want %d with Rework first", len(issues), err, want)
		}
		if unavailable == "stage slots" && admittedRework != 1 {
			t.Fatalf("overcommitted Rework slots: %d", admittedRework)
		}
		if unavailable == "provider slots" {
			for range 4 {
				evaluations = 0
				if full, err := scheduler.FetchCandidateIssues(t.Context(), request); err != nil || len(full) != 0 || evaluations > request.CandidateLimit {
					t.Fatalf("full provider refresh = %d, %v, evaluations=%d", len(full), err, evaluations)
				}
			}
			high := createIndependentNativeIssue(t, native, tracker.CreateIssue{Mutation: nativeMutationKey(), Title: "urgent after release", Body: "```detent-agent\nschema: 1\nmodel: sol\n```", State: "Rework", Priority: new(tracker.QueuePriorityUrgent)})
			if err := scheduler.ReleaseClaim(t.Context(), issues[0].ID, "dispatch_deferred"); err != nil {
				t.Fatal(err)
			}
			evaluations = 0
			next, err := scheduler.FetchCandidateIssues(t.Context(), request)
			if err != nil || len(next) != 1 || next[0].ID != string(high.WorkItemID) || len(scheduler.nativeClaims) != 2 {
				t.Fatalf("freed provider slot did not admit urgent work: %v, %v, retained=%d", next, err, len(scheduler.nativeClaims))
			}
			issues[0] = next[0]
		}
		used := make(map[string]int)
		for _, issue := range issues {
			execution := scheduler.RunExecution(issue.ID)
			if execution == nil {
				t.Fatal("claimed issue has no native execution")
			}
			reservation := execution.(runner.ProviderCapacityExecution).ProviderCapacity()
			if reservation == nil || scheduler.nativeClaims[issue.ID].lease.PolicyID != descriptor.ID {
				t.Fatal("batch lost provider reservation or immutable policy")
			}
			used[reservation.Backend]++
			if unavailable == "mixed providers" && issue.State == "Todo" && reservation.Backend != "claude" {
				t.Fatal("independent provider work was not admitted")
			}
			if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: reservation.Role, Backend: reservation.Backend, Model: reservation.Model}); err != nil {
				t.Fatal(err)
			}
			if err := scheduler.ReleaseClaim(t.Context(), issue.ID, "dispatch_deferred"); err != nil {
				t.Fatal(err)
			}
		}
		if unavailable == "mixed providers" && (used["codex"] != 1 || used["claude"] != 2) {
			t.Fatalf("overcommitted providers: %v", used)
		}
		admittedRework = 0
		evaluations = 0
		if again, err := fetchBatch(); err != nil || len(again) != want {
			t.Fatalf("released provider reservations retained slots: %d, %v", len(again), err)
		}
		return
	}
	if unavailable == "bounded" {
		request.CandidateLimit = 1
		candidates, err := scheduler.FetchCandidateIssues(t.Context(), request)
		if err != nil && !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || len(candidates) != 0 {
			t.Fatalf("bounded unavailable head = %+v, %v", candidates, err)
		}
		request.CandidateLimit = 2
	}
	candidates, err := scheduler.FetchCandidateIssues(t.Context(), request)
	if err != nil || len(candidates) != 1 || candidates[0].Title != "compatible model" {
		t.Fatalf("selection = %+v, %v", candidates, err)
	}
	if *launches != 0 {
		t.Fatalf("provider scheduling launched wrapper %d times before workspace existed", *launches)
	}
	issue := candidates[0]
	if unavailable == "local wait" || unavailable == "bounded" || unavailable == "plain" || unavailable == "known waits" {
		if unavailable == "plain" && scheduler.nativeClaims[issue.ID].lease.ProviderReservation != nil {
			t.Fatal("plain claim acquired a provider reservation")
		}
		if err := scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := scheduler.AdoptClaim(t.Context(), issue, time.Now()); err != nil {
		t.Fatal(err)
	}
	execution := scheduler.RunExecution(issue.ID)
	if execution == nil {
		t.Fatal("native claim has no execution lifecycle")
	}
	if unavailable == "revoked lease after quota reset" {
		held := scheduler.nativeClaims[issue.ID].lease
		if held.ID == "" || held.FencingToken == 0 {
			t.Fatalf("missing valid lease: %#v", held)
		}
		if err := execution.Validate(t.Context()); err != nil {
			t.Fatalf("acquired lease invalid: %v", err)
		}
		identity := tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "sol"}
		report.Availability = "exhausted"
		report.ResetAt = report.ObservedAt.Add(7 * 24 * time.Hour)
		if err := provider.ValidateStart(t.Context(), execution.(runner.ProviderCapacityExecution).ProviderCapacity(), identity, scheduler.providerReports, func(err error) error { return errors.Join(runner.ErrExecutionAuthorityUnavailable, err) }); err != nil {
			t.Fatalf("subscription exhaustion refused the admitted provider: %v", err)
		}
		if err := scheduler.nativeClaims[issue.ID].source.NativeClient().Release(t.Context(), held, "released"); err != nil {
			t.Fatalf("revoke acquired lease: %v", err)
		}
		report.Availability = "available"
		report.ResetAt = time.Time{}
		report.ObservedAt = time.Now()
		if err := provider.ValidateStart(t.Context(), execution.(runner.ProviderCapacityExecution).ProviderCapacity(), identity, scheduler.providerReports, func(err error) error { return errors.Join(runner.ErrExecutionAuthorityUnavailable, err) }); err != nil {
			t.Fatalf("quota did not recover: %v", err)
		}
		if err := execution.Start(t.Context(), identity); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			t.Fatalf("restored quota released revoked lease: %v", err)
		}
		if *launches != 0 {
			t.Fatalf("revoked execution started a provider process: %d", *launches)
		}
		return
	}
	attemptWorkspace := t.TempDir()
	process := runner.AgentProcessRequest{Workspace: attemptWorkspace, Environment: procgroup.Environment{Variables: workspace.EnvironmentVariables(workspace.Info{Path: attemptWorkspace}, workspace.Issue{ID: issue.ID, Identifier: issue.Identifier})}}
	models, err := backend.ListModels(t.Context(), process)
	if err != nil || len(models) != 1 || models[0].Model != "sol" || *launches != 1 {
		t.Fatalf("workspace wrapper catalog = %+v, %v; launches=%d", models, err, *launches)
	}
	report.AccountAlias = "other-account"
	if err := execution.Start(t.Context(), tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "sol"}); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("incompatible local account start = %v", err)
	}
	if err := scheduler.ReleaseClaim(t.Context(), issue.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	report.AccountAlias = "work"
	report.Models = []string{"sol"}
	candidates, err = scheduler.FetchCandidateIssues(t.Context(), request)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("released start did not free capacity: %v", err)
	}
	execution = scheduler.RunExecution(candidates[0].ID)
	if execution == nil {
		t.Fatal("reclaimed issue has no execution lifecycle")
	}
	identity := tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "sol"}
	transport := &executionTransport{next: fixtureClient(client).requests.Load()}
	fixtureClient(client).requests.Store(transport)
	t.Cleanup(func() { fixtureClient(client).requests.Store(transport.next) })
	transport.drop.Store(true)
	if err := execution.Start(t.Context(), identity); !errors.Is(err, ErrUnavailable) || errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("lost start acknowledgment must retain transient transport identity: %v", err)
	}
	pending := fixtureCompletion(t, execution).Pending
	if pending == nil || pending.Type != "run.started" || pending.Data.Sequence != 1 || pending.Data.Identity == nil || *pending.Data.Identity != identity {
		t.Fatalf("lost start acknowledgment lost pending execution identity: %#v", pending)
	}
	if err := execution.Start(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	report.Availability = "exhausted"
	if err := execution.Start(t.Context(), identity); err != nil {
		t.Fatalf("active identity changed: %v", err)
	}
	recovery, err := native.Recovery(t.Context(), tracker.NativeWorkItemID(candidates[0].ID))
	if err != nil || len(recovery.Attempts) != 1 || recovery.Attempts[0].Sequence != 1 {
		t.Fatalf("start retries duplicated or lost the durable attempt: attempts=%#v error=%v", recovery.Attempts, err)
	}
	next, err := scheduler.FetchCandidateIssues(t.Context(), request)
	var refusal *APIError
	if len(next) != 0 || err != nil && (!errors.As(err, &refusal) || refusal.Code != "provider_incompatible") {
		t.Fatalf("exhausted occupied capacity admitted another attempt: candidates=%#v error=%v", next, err)
	}
	if err := scheduler.ReleaseClaim(t.Context(), candidates[0].ID, "completed"); err != nil {
		t.Fatal(err)
	}
	report.Availability = "available"
	candidates, err = scheduler.FetchCandidateIssues(t.Context(), request)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("released completed start did not free capacity: %v", err)
	}
	execution = scheduler.RunExecution(candidates[0].ID)
	if execution == nil {
		t.Fatal("reclaimed issue has no execution lifecycle")
	}
	transport.drop.Store(true)
	if err := execution.Start(t.Context(), identity); !errors.Is(err, ErrUnavailable) || errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("lost start acknowledgment must retain transient transport identity: %v", err)
	}
	report.AccountAlias = "other-account"
	if err := execution.Start(t.Context(), identity); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("unacknowledged start skipped local account revalidation: %v", err)
	}
	report.AccountAlias = "work"
	report.Models = []string{"sol"}
	if err := execution.Start(t.Context(), identity); !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		t.Fatalf("revoked execution resumed after authority loss: %v", err)
	}
	if err := scheduler.ReleaseClaim(t.Context(), candidates[0].ID, "failed"); err != nil {
		t.Fatal(err)
	}
}

func providerWorkspaceWrapper(t *testing.T) (*codex.AgentBackend, *int) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launches := new(int)
	factory, err := codex.NewLocalTransportFactory(func(ctx context.Context) *exec.Cmd {
		(*launches)++
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestProviderWorkspaceWrapperProcess$")
		cmd.Env = append(os.Environ(), "DETENT_TEST_PROVIDER_WRAPPER=1", "GOCOVERDIR="+t.TempDir())
		return cmd
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := codex.NewAppServer(factory, codex.WithReadTimeout(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	backend, err := codex.NewAgentBackend(server, codex.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return backend, launches
}

func TestProviderWorkspaceWrapperProcess(t *testing.T) {
	if os.Getenv("DETENT_TEST_PROVIDER_WRAPPER") != "1" {
		return
	}
	cwd, err := os.Getwd()
	expected := os.Getenv("DETENT_WORKSPACE")
	// This models a wrapper that acquires its work item using PWD/workspace.
	actualInfo, statErr := os.Stat(cwd)
	expectedInfo, expectedErr := os.Stat(expected)
	if err != nil || statErr != nil || expectedErr != nil || !os.SameFile(actualInfo, expectedInfo) || os.Getenv("PWD") != expected || os.Getenv("DETENT_ISSUE_ID") == "" || os.Getenv("DETENT_ISSUE_IDENTIFIER") == "" {
		os.Exit(12)
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params struct {
				Model string `json:"model"`
				Cwd   string `json:"cwd"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(13)
		}
		if request.ID == nil {
			continue
		}
		var result json.RawMessage
		switch request.Method {
		case "initialize":
			result = json.RawMessage(`{"userAgent":"workspace-wrapper"}`)
		case "thread/start":
			if request.Params.Model != "sol" || request.Params.Cwd != expected {
				os.Exit(17)
			}
			result = json.RawMessage(`{"thread":{"id":"thread-example"},"model":"sol","modelProvider":"openai"}`)
		case "turn/start":
			result = json.RawMessage(`{"turn":{"id":"turn-example"}}`)
		case "model/list":
			result = json.RawMessage(`{"data":[{"id":"sol","model":"sol","supportedReasoningEfforts":[{"reasoningEffort":"medium"}]}]}`)
		default:
			os.Exit(14)
		}
		if encoder.Encode(struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}{*request.ID, result}) != nil {
			os.Exit(15)
		}
		if request.Method == "turn/start" {
			if encoder.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-example", "turn": map[string]any{"id": "turn-example", "status": "completed"}}}) != nil {
				os.Exit(16)
			}
		}
	}
	os.Exit(0)
}

func providerHandlerClient(handler http.Handler) *http.Client {
	return &http.Client{Transport: executionRoundTrip(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		incoming := request.Clone(request.Context())
		incoming.RequestURI = incoming.URL.RequestURI()
		handler.ServeHTTP(recorder, incoming)
		return recorder.Result(), nil
	})}
}

func TestExecutionClaimHandoff(t *testing.T) {
	for _, test := range []struct {
		name            string
		projectCapacity int
		failRecovery    bool
		rounds          int
	}{
		{name: "project one machine three", projectCapacity: 1, rounds: 1},
		{name: "hydration failure releases exact fence", projectCapacity: 1, failRecovery: true, rounds: 1},
		{name: "successive handoffs fill capacity", projectCapacity: 3, rounds: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			state := "Rework"
			items := make([]tracker.NativeIssue, 93)
			for i := range items {
				items[i] = tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: tracker.NativeWorkItemID(fmt.Sprintf("wi_item%d", i)), Revision: 1}, State: state}
			}
			held := make(map[tracker.NativeWorkItemID]tracker.NativeLease)
			claims, recoveries, releases := 0, 0, 0
			var scheduler *Scheduler
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{"protocol_majors": []int{2}, "event_schema_versions": []int{1}, "features": []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeDispatchWaitCapability}})
				case strings.HasSuffix(r.URL.Path, "/claims/preview"):
					available := make([]tracker.NativeIssue, 0, len(items))
					for _, item := range items {
						if _, ok := held[item.WorkItemID]; !ok {
							available = append(available, item)
						}
					}
					_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: available})
				case strings.HasSuffix(r.URL.Path, "/claims"):
					claims++
					var request tracker.NativeClaim
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						return
					}
					if len(held) >= test.projectCapacity {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"code":"no_claimable_work"}`))
						return
					}
					if strings.HasPrefix(request.SessionID, "landing/") {
						t.Error("incorrect landing claim classification")
					}
					lease := tracker.NativeLease{ID: tracker.LeaseID(fmt.Sprintf("lease-%d", claims)), WorkItemID: request.WorkItemID, FencingToken: tracker.FencingToken(89555 + claims), ExpiresAt: now.Add(time.Minute)}
					held[request.WorkItemID] = lease
					_ = json.NewEncoder(w).Encode(lease)
				case r.URL.Query().Get("view") == "recovery":
					recoveries++
					if test.failRecovery {
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(`{"code":"forbidden"}`))
						return
					}
					for _, item := range items {
						if strings.HasSuffix(r.URL.Path, "/"+string(item.WorkItemID)) {
							_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{Issue: item})
							return
						}
					}
					t.Error("unknown recovery item")
				case strings.HasSuffix(r.URL.Path, "/release"):
					releases++
					var mutation tracker.NativeLeaseMutation
					if err := json.NewDecoder(r.Body).Decode(&mutation); err != nil {
						t.Error(err)
						return
					}
					for id, lease := range held {
						if strings.HasSuffix(r.URL.Path, "/"+string(lease.ID)+"/release") {
							if mutation.FencingToken != lease.FencingToken || mutation.Reason != "work_item_hydration_failed" {
								t.Errorf("incorrect release: %+v", mutation)
							}
							delete(held, id)
							w.WriteHeader(http.StatusNoContent)
							return
						}
					}
					t.Error("release did not identify the held lease")
				default:
					t.Errorf("unexpected request: %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			client, err := newTestClient(t, Config{URL: "https://hub.test", TokenSource: func() string { return "fixture" }, HTTPClient: providerHandlerClient(handler)})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_test", "prj_test")
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewNativeConnector(native)
			if err != nil {
				t.Fatal(err)
			}
			scheduler = &Scheduler{client: client, machine: Machine{ID: "machine-test", Capacity: 3}, now: func() time.Time { return now }, sessionID: func() (string, error) { return fmt.Sprintf("session-%d", claims), nil }, leaseTTL: time.Minute, heartbeatInterval: time.Minute, nativeHeartbeats: map[tracker.ProjectID]time.Time{"prj_test": now}, claims: make(map[string]tracker.Lease), nativeClaims: make(map[string]nativeClaim), claimPolicies: make(map[string]claimPolicy)}
			for round := range test.rounds {
				laterReady := make(chan struct{}, 1)
				unblock := make(chan struct{})
				var unblockOnce sync.Once
				releaseUnblock := func() { unblockOnce.Do(func() { close(unblock) }) }
				t.Cleanup(releaseUnblock)
				request := orchestrator.SchedulingRequest{ProjectID: "local", AdmissionLimit: 3, CandidateLimit: 100, WorkflowStates: []string{state}, CandidateReady: func(ctx context.Context, issue connector.Issue) bool {
					if len(held) > len(scheduler.nativeClaims) {
						select {
						case laterReady <- struct{}{}:
						default:
						}
						<-unblock
						return false
					}
					return true
				}}
				type result struct {
					issues []connector.Issue
					err    error
				}
				done := make(chan result, 1)
				go func() {
					issues, err := scheduler.fetchNativeCandidate(t.Context(), request, source)
					done <- result{issues, err}
				}()
				var got result
				select {
				case got = <-done:
					releaseUnblock()
				case <-laterReady:
					releaseUnblock()
					select {
					case got = <-done:
					case <-t.Context().Done():
						t.Fatal(t.Context().Err())
					}
					t.Error("next CandidateReady reached before acquired execution claim was hydrated and registered")
				case <-t.Context().Done():
					releaseUnblock()
					t.Fatal(t.Context().Err())
				}
				want := 1
				if test.failRecovery {
					if got.err == nil || len(got.issues) != 0 || len(held) != 0 || releases != 1 || recoveries != 1 || claims != 1 {
						t.Fatalf("failed hydration: issues=%d held=%d releases=%d recoveries=%d claims=%d err=%v", len(got.issues), len(held), releases, recoveries, claims, got.err)
					}
					if len(scheduler.nativeClaims) != 0 {
						t.Fatal("failed claim was registered")
					}
					continue
				}
				if got.err != nil || len(got.issues) != want {
					t.Fatalf("handoff returned %d issues, %v; want %d", len(got.issues), got.err, want)
				}
				if claims != (round+1)*want || recoveries != claims || len(held) != claims || len(scheduler.nativeClaims) != claims {
					t.Fatalf("handoff accounting: claims=%d recoveries=%d held=%d registered=%d", claims, recoveries, len(held), len(scheduler.nativeClaims))
				}
				for _, issue := range got.issues {
					registered := scheduler.nativeClaims[issue.ID]
					if registered.recovery.Issue.WorkItemID != tracker.NativeWorkItemID(issue.ID) || registered.lease.FencingToken != held[tracker.NativeWorkItemID(issue.ID)].FencingToken {
						t.Fatal("claim was not hydrated and registered with its fence")
					}
				}
			}
		})
	}
}

func TestHeartbeatProviderObservationFailureAndHubDeclarations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	var receivedProblems []runnerauth.Problem
	var receivedReports []providercapacity.Report
	hubDeclarations := []providercapacity.Declaration{{
		Provider:           "openai",
		Backend:            "codex",
		AccountAlias:       "hub-codex",
		SharedAccountAlias: "shared-team",
		MaxConcurrent:      2,
	}}
	identityPath := filepath.Join(t.TempDir(), "runner", "identity.json")
	file, err := runnerauth.Initialize(identityPath, "https://hub.test")
	if err != nil {
		t.Fatal(err)
	}
	file.Identity.OrganizationID = "org_test"
	file.Identity.Scope = "organization"
	file.Identity.Operations = []string{runnerauth.Heartbeat, runnerauth.Read, runnerauth.Claim}
	file.Identity.ExpiresAt = time.Now().Add(24 * time.Hour).UTC()
	if err := runnerauth.Save(identityPath, file); err != nil {
		t.Fatal(err)
	}
	machineID := file.Identity.MachineID
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/capabilities":
			_ = json.NewEncoder(w).Encode(map[string]any{"protocol_majors": []int{2}, "event_schema_versions": []int{1}, "features": []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeProviderCapacityCapability}})
		case "/api/v2/organizations/org_test/projects/prj_test":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "prj_test", "organization_id": "org_test", "profile": "native"})
		case "/api/v2/organizations/org_test/projects/prj_test/machines/" + string(machineID) + "/heartbeat":
			var payload struct {
				Problems        []runnerauth.Problem      `json:"problems"`
				ProviderReports []providercapacity.Report `json:"provider_reports"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode heartbeat: %v", err)
			}
			receivedProblems = payload.Problems
			receivedReports = payload.ProviderReports
			_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
				RunnerID:                     file.Identity.RunnerID,
				Revision:                     1,
				Routing:                      runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 2}.Normalized(),
				ProviderCapacityDeclarations: hubDeclarations,
			})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client, err := newTestClient(t, Config{URL: "https://hub.test", IdentityFile: identityPath, HTTPClient: providerHandlerClient(handler)})
	if err != nil {
		t.Fatal(err)
	}
	native, err := client.Native("org_test", "prj_test")
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewNativeConnector(native)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unavailable live provider surfaces a provider_capacity backend_probe_failed problem on heartbeat.
	failScheduler := &Scheduler{
		client:            client,
		now:               func() time.Time { return now },
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now.Add(-2 * time.Minute)},
		machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox}}, ID: machineID, Hostname: "host-1", DisplayName: "host-1", Capacity: 2, Version: "test"},
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return nil, fmt.Errorf("%w: dial failed", providercapacity.ErrCatalogUnavailable)
		},
	}
	if err := failScheduler.heartbeatNativeMachine(t.Context(), source, nil, true, false); !errors.Is(err, providercapacity.ErrCatalogUnavailable) {
		t.Fatalf("heartbeat err = %v, want ErrCatalogUnavailable", err)
	}
	if len(receivedProblems) != 1 || receivedProblems[0].Code != "backend_probe_failed" || receivedProblems[0].Subject != "provider_capacity" || !strings.Contains(receivedProblems[0].ErrorOutput, "model catalog unavailable") {
		t.Fatalf("heartbeat problems = %+v", receivedProblems)
	}

	// 2. Live observation succeeds and merges Hub declarations returned in the heartbeat snapshot.
	okScheduler := &Scheduler{
		client:            client,
		now:               func() time.Time { return now },
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now.Add(-2 * time.Minute)},
		machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox}}, ID: machineID, Hostname: "host-1", DisplayName: "host-1", Capacity: 2, Version: "test"},
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return []providercapacity.Report{{
				Provider:     "openai",
				Backend:      "codex",
				AccountAlias: "local-runner",
				Models:       []string{"sol", "provider_default"},
				Availability: "unknown",
				ObservedAt:   now,
			}}, nil
		},
	}
	if err := okScheduler.heartbeatNativeMachine(t.Context(), source, nil, true, false); err != nil {
		t.Fatalf("healthy heartbeat err = %v", err)
	}
	if len(receivedProblems) != 0 {
		t.Fatalf("healthy heartbeat problems = %+v, want empty", receivedProblems)
	}
	if len(receivedReports) != 1 || receivedReports[0].AccountAlias != "local-runner" || receivedReports[0].SharedAccountAlias != "" || receivedReports[0].MaxConcurrent != 0 {
		t.Fatalf("heartbeat transport did not preserve raw observation: %+v", receivedReports)
	}
	if len(okScheduler.machine.ProviderReports) != 1 || okScheduler.machine.ProviderReports[0].AccountAlias != "hub-codex" || okScheduler.machine.ProviderReports[0].SharedAccountAlias != "shared-team" || okScheduler.machine.ProviderReports[0].MaxConcurrent != 2 {
		t.Fatalf("scheduler provider reports did not apply Hub declarations: %+v", okScheduler.machine.ProviderReports)
	}

	// 3. Partial provider failure preserves healthy report AND publishes failed backend problem in the same heartbeat.
	partialScheduler := &Scheduler{
		client:            client,
		now:               func() time.Time { return now },
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now.Add(-2 * time.Minute)},
		machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox}}, ID: machineID, Hostname: "host-1", DisplayName: "host-1", Capacity: 2, Version: "test"},
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return []providercapacity.Report{{
				Provider:     "openai",
				Backend:      "codex",
				AccountAlias: "local-runner",
				Models:       []string{"sol", "provider_default"},
				Availability: "unknown",
				ObservedAt:   now,
			}}, &providercapacity.PartialCatalogError{Failures: []providercapacity.BackendCatalogFailure{{Backend: "claude", Err: errors.New("dial failed")}}}
		},
	}
	if err := partialScheduler.heartbeatNativeMachine(t.Context(), source, nil, true, false); err != nil {
		t.Fatalf("partial heartbeat err = %v, want nil", err)
	}
	if len(receivedReports) != 1 || receivedReports[0].Backend != "codex" || receivedReports[0].AccountAlias != "local-runner" || receivedReports[0].SharedAccountAlias != "" || receivedReports[0].MaxConcurrent != 0 {
		t.Fatalf("partial heartbeat did not preserve raw healthy report: %+v", receivedReports)
	}
	if len(receivedProblems) != 1 || receivedProblems[0].Code != "backend_probe_failed" || receivedProblems[0].Subject != "provider_capacity/claude" || !strings.Contains(receivedProblems[0].ErrorOutput, "provider models for backend claude") {
		t.Fatalf("partial heartbeat problems = %+v", receivedProblems)
	}
	reservation := &providercapacity.Reservation{
		Requirement: providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "sol"},
		Report:      providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "hub-codex", SharedAccountAlias: "shared-team", MaxConcurrent: 2},
	}
	if err := provider.ValidateStart(t.Context(), reservation, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "sol"}, partialScheduler.ProviderObservations(), func(err error) error { return err }); err != nil {
		t.Fatalf("ValidateStart on healthy backend during partial failure = %v, want nil", err)
	}

	// 4. Partial provider timeout preserves healthy report + Hub declarations, returns ErrSchedulingUnavailable to runtime heartbeats for retry, and keeps ensureNativeMachine unblocked for healthy backend claims.
	receivedReports = nil
	receivedProblems = nil
	timeoutPartialScheduler := &Scheduler{
		client:            client,
		now:               func() time.Time { return now },
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now.Add(-2 * time.Minute)},
		machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox}}, ID: machineID, Hostname: "host-1", DisplayName: "host-1", Capacity: 2, Version: "test"},
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return []providercapacity.Report{{
				Provider:     "openai",
				Backend:      "codex",
				AccountAlias: "local-runner",
				Models:       []string{"sol", "provider_default"},
				Availability: "unknown",
				ObservedAt:   now,
			}}, &providercapacity.PartialCatalogError{Failures: []providercapacity.BackendCatalogFailure{{Backend: "claude", Err: context.DeadlineExceeded}}}
		},
	}
	timeoutErr := timeoutPartialScheduler.heartbeatNativeMachine(t.Context(), source, nil, false, true)
	var partialErr *providercapacity.PartialCatalogError
	if !errors.Is(timeoutErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(timeoutErr, context.DeadlineExceeded) || !errors.As(timeoutErr, &partialErr) {
		t.Fatalf("partial timeout runtime heartbeat err = %v, want ErrSchedulingUnavailable + PartialCatalogError + DeadlineExceeded", timeoutErr)
	}
	if err := timeoutPartialScheduler.ensureNativeMachine(t.Context(), source); err != nil {
		t.Fatalf("ensureNativeMachine during partial timeout backoff err = %v, want nil so healthy backend remains claimable", err)
	}
	if len(receivedReports) != 1 || receivedReports[0].Backend != "codex" {
		t.Fatalf("partial timeout heartbeat did not preserve healthy report: %+v", receivedReports)
	}
	if len(timeoutPartialScheduler.machine.ProviderReports) != 1 || timeoutPartialScheduler.machine.ProviderReports[0].AccountAlias != "hub-codex" || timeoutPartialScheduler.machine.ProviderReports[0].MaxConcurrent != 2 {
		t.Fatalf("partial timeout scheduler did not apply Hub declarations to healthy report: %+v", timeoutPartialScheduler.machine.ProviderReports)
	}
	if len(receivedProblems) != 0 {
		t.Fatalf("partial timeout heartbeat problems = %+v, want none for transient deadline expiry", receivedProblems)
	}

	// 5. Empty reports with one broken backend and one timed-out backend still reports the broken backend while retrying on the deadline.
	receivedReports = nil
	receivedProblems = nil
	mixedEmptyScheduler := &Scheduler{
		client:            client,
		now:               func() time.Time { return now },
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now.Add(-2 * time.Minute)},
		machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.Sandbox}}, ID: machineID, Hostname: "host-1", DisplayName: "host-1", Capacity: 2, Version: "test"},
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return nil, &providercapacity.PartialCatalogError{
				Failures: []providercapacity.BackendCatalogFailure{
					{Backend: "claude", Err: errors.New("binary missing")},
					{Backend: "codex", Err: context.DeadlineExceeded},
				},
			}
		},
	}
	mixedErr := mixedEmptyScheduler.heartbeatNativeMachine(t.Context(), source, nil, false, true)
	var mixedPartial *providercapacity.PartialCatalogError
	if !errors.Is(mixedErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(mixedErr, context.DeadlineExceeded) || !errors.As(mixedErr, &mixedPartial) {
		t.Fatalf("mixed empty partial heartbeat err = %v, want ErrSchedulingUnavailable + PartialCatalogError + DeadlineExceeded", mixedErr)
	}
	if len(receivedProblems) != 1 || receivedProblems[0].Code != "backend_probe_failed" || receivedProblems[0].Subject != "provider_capacity/claude" || !strings.Contains(receivedProblems[0].ErrorOutput, "binary missing") {
		t.Fatalf("mixed empty partial heartbeat problems = %+v, want only broken claude backend", receivedProblems)
	}
}

func TestPreviewRefusalSkipsToNextCandidate(t *testing.T) {
	t.Parallel()
	type failureSpec struct {
		status int
		code   string
	}
	tests := []struct {
		name                      string
		failStage                 string
		failAll                   bool
		failure                   failureSpec
		secondClaimFailure        *failureSpec
		deferSecondAdmission      bool
		emptySecondPage           bool
		wantIssues                []string
		wantAdmitted              []string
		wantReleasedLeases        int
		wantErr                   bool
		wantSchedulingUnavailable bool
	}{
		{
			name:               "hydration 404 skips to second candidate",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusNotFound, code: "not_found"},
			wantIssues:         []string{"wi_2"},
			wantAdmitted:       []string{"wi_2"},
			wantReleasedLeases: 1,
		},
		{
			name:               "hydration 409 issue_contract_unsatisfied skips to second candidate",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusConflict, code: "issue_contract_unsatisfied"},
			wantIssues:         []string{"wi_2"},
			wantAdmitted:       []string{"wi_2"},
			wantReleasedLeases: 1,
		},
		{
			name:               "hydration 409 revision_conflict skips to second candidate",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusConflict, code: "revision_conflict"},
			wantIssues:         []string{"wi_2"},
			wantAdmitted:       []string{"wi_2"},
			wantReleasedLeases: 1,
		},
		{
			name:               "hydration 503 storage_unreachable skips to second candidate",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			wantIssues:         []string{"wi_2"},
			wantAdmitted:       []string{"wi_2"},
			wantReleasedLeases: 1,
		},
		{
			name:                      "all candidates fail hydration 503 storage_unreachable returns error",
			failStage:                 "hydrate",
			failAll:                   true,
			failure:                   failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			wantReleasedLeases:        2,
			wantErr:                   true,
			wantSchedulingUnavailable: true,
		},
		{
			name:                      "hydration 503 storage_unreachable followed by no_claimable_work preserves storage outage",
			failStage:                 "hydrate",
			failure:                   failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			secondClaimFailure:        &failureSpec{status: http.StatusConflict, code: "no_claimable_work"},
			wantReleasedLeases:        1,
			wantErr:                   true,
			wantSchedulingUnavailable: true,
		},
		{
			name:                      "hydration 503 storage_unreachable followed by deferred admission preserves storage outage",
			failStage:                 "hydrate",
			failure:                   failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			deferSecondAdmission:      true,
			wantReleasedLeases:        1,
			wantErr:                   true,
			wantSchedulingUnavailable: true,
		},
		{
			name:                      "hydration 503 storage_unreachable followed by empty final preview page preserves storage outage",
			failStage:                 "hydrate",
			failure:                   failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			emptySecondPage:           true,
			wantReleasedLeases:        1,
			wantErr:                   true,
			wantSchedulingUnavailable: true,
		},
		{
			name:               "hydration 403 forbidden aborts and releases lease",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusForbidden, code: "forbidden"},
			wantReleasedLeases: 1,
			wantErr:            true,
		},
		{
			name:               "hydration 401 unauthorized aborts and releases lease",
			failStage:          "hydrate",
			failure:            failureSpec{status: http.StatusUnauthorized, code: "unauthorized"},
			wantReleasedLeases: 1,
			wantErr:            true,
		},
		{
			name:               "all candidates fail hydration 404 returns empty and nil error",
			failStage:          "hydrate",
			failAll:            true,
			failure:            failureSpec{status: http.StatusNotFound, code: "not_found"},
			wantReleasedLeases: 2,
		},
		{
			name:         "claim 404 skips to second candidate",
			failStage:    "claim",
			failure:      failureSpec{status: http.StatusNotFound, code: "not_found"},
			wantIssues:   []string{"wi_2"},
			wantAdmitted: []string{"wi_2"},
		},
		{
			name:         "claim 503 storage_unreachable skips to second candidate",
			failStage:    "claim",
			failure:      failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			wantIssues:   []string{"wi_2"},
			wantAdmitted: []string{"wi_2"},
		},
		{
			name:         "plan phase receipts 404 skips to second candidate",
			failStage:    "plan_phases",
			failure:      failureSpec{status: http.StatusNotFound, code: "not_found"},
			wantIssues:   []string{"wi_2"},
			wantAdmitted: []string{"wi_2"},
		},
		{
			name:         "plan recovery 404 skips to second candidate",
			failStage:    "plan_recovery",
			failure:      failureSpec{status: http.StatusNotFound, code: "not_found"},
			wantIssues:   []string{"wi_2"},
			wantAdmitted: []string{"wi_2"},
		},
		{
			name:         "plan recovery 503 storage_unreachable skips to second candidate",
			failStage:    "plan_recovery",
			failure:      failureSpec{status: http.StatusServiceUnavailable, code: "storage_unreachable"},
			wantIssues:   []string{"wi_2"},
			wantAdmitted: []string{"wi_2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			items := []tracker.NativeIssue{
				{NativeReference: tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_1", Revision: 1}, State: "Todo", Title: "first"},
				{NativeReference: tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_2", Revision: 1}, State: "Todo", Title: "second"},
			}
			providerMode := tc.failStage == "plan_phases" || tc.failStage == "plan_recovery" || tc.emptySecondPage
			requirement := providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "sol"}
			var (
				mu             sync.Mutex
				claimCount     int
				usedSessions   = make(map[string]tracker.NativeWorkItemID)
				held           = make(map[tracker.LeaseID]tracker.NativeLease)
				releaseReasons []string
			)
			writeFailure := func(w http.ResponseWriter, spec failureSpec) {
				w.WriteHeader(spec.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": spec.code, "message": spec.code})
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{"protocol_majors": []int{2}, "event_schema_versions": []int{1}, "features": []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeDispatchWaitCapability, tracker.NativeProviderCapacityCapability}})
				case strings.HasSuffix(r.URL.Path, "/claims/preview"):
					var previewReq tracker.NativeCapacityPreview
					_ = json.NewDecoder(r.Body).Decode(&previewReq)
					if tc.emptySecondPage {
						if previewReq.After == 0 {
							_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: items[:1], Next: 1})
						} else {
							_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{})
						}
						return
					}
					_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: items})
				case strings.HasSuffix(r.URL.Path, "/phases"):
					if tc.failStage == "plan_phases" && strings.Contains(r.URL.Path, "/work-items/wi_1/") {
						writeFailure(w, tc.failure)
						return
					}
					_ = json.NewEncoder(w).Encode([]tracker.NativePhaseReceipt{})
				case strings.HasSuffix(r.URL.Path, "/claims"):
					var req tracker.NativeClaim
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return
					}
					if tc.failStage == "claim" && req.WorkItemID == "wi_1" {
						writeFailure(w, tc.failure)
						return
					}
					if tc.secondClaimFailure != nil && req.WorkItemID == "wi_2" {
						writeFailure(w, *tc.secondClaimFailure)
						return
					}
					mu.Lock()
					if _, reused := usedSessions[req.SessionID]; reused {
						mu.Unlock()
						writeFailure(w, failureSpec{status: http.StatusConflict, code: "lease_conflict"})
						return
					}
					usedSessions[req.SessionID] = req.WorkItemID
					claimCount++
					lease := tracker.NativeLease{
						ID:           tracker.LeaseID(fmt.Sprintf("lease-%d", claimCount)),
						WorkItemID:   req.WorkItemID,
						FencingToken: tracker.FencingToken(claimCount),
						ExpiresAt:    now.Add(time.Minute),
					}
					if providerMode {
						lease.ProviderReservation = &providercapacity.Reservation{Requirement: requirement}
					}
					held[lease.ID] = lease
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(lease)
				case r.URL.Query().Get("view") == "recovery":
					isFirst := strings.HasSuffix(r.URL.Path, "/wi_1")
					if tc.failStage == "hydrate" && (tc.failAll || isFirst) {
						writeFailure(w, tc.failure)
						return
					}
					if tc.failStage == "plan_recovery" && isFirst {
						writeFailure(w, tc.failure)
						return
					}
					for _, item := range items {
						if strings.HasSuffix(r.URL.Path, "/"+string(item.WorkItemID)) {
							_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{Issue: item})
							return
						}
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"code":"not_found"}`))
				case strings.HasSuffix(r.URL.Path, "/release"):
					var mutation tracker.NativeLeaseMutation
					if err := json.NewDecoder(r.Body).Decode(&mutation); err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					for id, lease := range held {
						if strings.HasSuffix(r.URL.Path, "/"+string(id)+"/release") {
							if mutation.FencingToken != lease.FencingToken {
								t.Errorf("release fencing token = %d, want %d", mutation.FencingToken, lease.FencingToken)
							}
							releaseReasons = append(releaseReasons, mutation.Reason)
							delete(held, id)
							mu.Unlock()
							w.WriteHeader(http.StatusNoContent)
							return
						}
					}
					mu.Unlock()
					t.Errorf("release for unknown lease: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
					w.WriteHeader(http.StatusNotFound)
				}
			})

			client, err := newTestClient(t, Config{URL: "https://hub.test", TokenSource: func() string { return "fixture" }, HTTPClient: providerHandlerClient(handler)})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_test", "prj_test")
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewNativeConnector(native)
			if err != nil {
				t.Fatal(err)
			}
			nextSession := 0
			scheduler := &Scheduler{
				client:  client,
				machine: Machine{ID: "machine-test", Capacity: 6},
				now:     func() time.Time { return now },
				sessionID: func() (string, error) {
					nextSession++
					return fmt.Sprintf("session-test-%d", nextSession), nil
				},
				leaseTTL:          time.Minute,
				heartbeatInterval: time.Minute,
				nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now},
				claims:            make(map[string]tracker.Lease),
				nativeClaims:      make(map[string]nativeClaim),
				claimPolicies:     make(map[string]claimPolicy),
			}
			var admitted []string
			request := orchestrator.SchedulingRequest{
				ProjectID:      "local",
				AdmissionLimit: 6,
				CandidateLimit: 10,
				WorkflowStates: []string{"Todo"},
				CandidateReady: func(context.Context, connector.Issue) bool { return true },
				CandidateAdmitted: func(issue connector.Issue) {
					admitted = append(admitted, issue.ID)
				},
			}
			if tc.deferSecondAdmission {
				request.CandidateAdmission = func(issue connector.Issue) (func(), bool) {
					if issue.ID == "wi_2" {
						return nil, false
					}
					return func() {}, true
				}
			}
			if providerMode {
				scheduler.providerReports = func(context.Context) ([]providercapacity.Report, error) { return nil, nil }
				request.ProviderRequirement = func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
					return requirement, nil
				}
				if !tc.emptySecondPage {
					request.PlanProviderRequirement = func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
						return requirement, nil
					}
				}
			}

			issues, err := scheduler.fetchNativeCandidate(t.Context(), request, source)
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetchNativeCandidate err = %v, wantErr = %t", err, tc.wantErr)
			}
			if tc.wantSchedulingUnavailable && !errors.Is(err, orchestrator.ErrSchedulingUnavailable) {
				t.Fatalf("fetchNativeCandidate err = %v, want ErrSchedulingUnavailable", err)
			}
			var gotIssues []string
			for _, issue := range issues {
				gotIssues = append(gotIssues, issue.ID)
			}
			if !reflect.DeepEqual(gotIssues, tc.wantIssues) {
				t.Fatalf("issues = %v, want %v", gotIssues, tc.wantIssues)
			}
			if !reflect.DeepEqual(admitted, tc.wantAdmitted) {
				t.Fatalf("CandidateAdmitted = %v, want %v", admitted, tc.wantAdmitted)
			}
			mu.Lock()
			gotReleases := append([]string(nil), releaseReasons...)
			remainingHeld := len(held)
			mu.Unlock()
			if len(gotReleases) != tc.wantReleasedLeases {
				t.Fatalf("released leases = %d (%v), want %d", len(gotReleases), gotReleases, tc.wantReleasedLeases)
			}
			for _, reason := range gotReleases {
				if reason != "work_item_hydration_failed" {
					t.Fatalf("release reason = %q, want %q", reason, "work_item_hydration_failed")
				}
			}
			if remainingHeld != len(tc.wantIssues) {
				t.Fatalf("remaining held leases = %d, want %d", remainingHeld, len(tc.wantIssues))
			}
		})
	}
}

func TestClaimPreviewFallsBackToProviderObservationsBeforeHeartbeat(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	requirement := providercapacity.Requirement{Role: "code", Backend: "codex", Model: "provider_default"}
	issue := tracker.NativeIssue{
		NativeReference: tracker.NativeReference{
			OrganizationID: "org_test",
			ProjectID:      "prj_test",
			WorkItemID:     "wi_startup_preview",
			Number:         1,
			Revision:       1,
		},
		Title:              "Startup preview candidate",
		State:              "Todo",
		SchedulingEligible: new(true),
		DependencyReady:    true,
	}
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
					tracker.NativeProviderCapacityCapability,
					tracker.NativeDispatchWaitCapability,
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims/preview"):
			_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: []tracker.NativeIssue{issue}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims"):
			_ = json.NewEncoder(w).Encode(tracker.NativeLease{
				ID:                  "lease_startup_preview",
				WorkItemID:          issue.WorkItemID,
				MachineID:           "machine-test",
				SessionID:           "session-test-1",
				FencingToken:        1,
				ServerTime:          now,
				ExpiresAt:           now.Add(time.Minute),
				ProviderReservation: &providercapacity.Reservation{Requirement: requirement},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/work-items/"+string(issue.WorkItemID)):
			if r.URL.Query().Get("view") == "recovery" {
				_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{Issue: issue})
			} else {
				_ = json.NewEncoder(w).Encode(issue)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client, err := newTestClient(t, Config{URL: "https://hub.test", TokenSource: func() string { return "fixture" }, HTTPClient: providerHandlerClient(handler)})
	if err != nil {
		t.Fatal(err)
	}
	native, err := client.Native("org_test", "prj_test")
	if err != nil {
		t.Fatal(err)
	}
	source, err := NewNativeConnector(native)
	if err != nil {
		t.Fatal(err)
	}
	observedReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "runner",
		Models:       []string{"provider_default"},
		Availability: "available",
		ObservedAt:   now,
	}
	scheduler := &Scheduler{
		client:            client,
		machine:           Machine{ID: "machine-test", Capacity: 1},
		now:               func() time.Time { return now },
		sessionID:         func() (string, error) { return "session-test-1", nil },
		leaseTTL:          time.Minute,
		heartbeatInterval: time.Minute,
		nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now},
		claims:            make(map[string]tracker.Lease),
		nativeClaims:      make(map[string]nativeClaim),
		claimPolicies:     make(map[string]claimPolicy),
		providerReports: func(context.Context) ([]providercapacity.Report, error) {
			return []providercapacity.Report{observedReport}, nil
		},
	}
	var gotReports []providercapacity.Report
	request := orchestrator.SchedulingRequest{
		ProjectID:      "local",
		AdmissionLimit: 1,
		CandidateLimit: 1,
		WorkflowStates: []string{"Todo"},
		CandidateReady: func(context.Context, connector.Issue) bool { return true },
		ProviderRequirement: func(_ context.Context, _ connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
			gotReports = append([]providercapacity.Report(nil), reports...)
			if len(reports) == 0 {
				return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
			}
			return requirement, nil
		},
	}
	result, err := scheduler.claimPreviewCandidates(t.Context(), request, source, tracker.NativeClaim{MachineID: "machine-test", SessionID: "session-test-1"}, false)
	if err != nil {
		t.Fatalf("claimPreviewCandidates() error = %v", err)
	}
	if len(gotReports) != 1 || gotReports[0].Backend != "codex" {
		t.Fatalf("ProviderRequirement reports = %+v, want observed codex report before heartbeat", gotReports)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Issue.ID != string(issue.WorkItemID) {
		t.Fatalf("claimPreviewCandidates() candidates = %+v, want %s", result.Candidates, issue.WorkItemID)
	}

	t.Run("empty cache partial catalog timeout keeps healthy backend claimable and routes stalled backend to instance retry", func(t *testing.T) {
		t.Parallel()
		claudeReport := providercapacity.Report{
			Provider:     "anthropic",
			Backend:      "claude",
			AccountAlias: "runner",
			Models:       []string{"provider_default"},
			Availability: "available",
			ObservedAt:   now,
		}
		claudeReq := providercapacity.Requirement{Role: "code", Backend: "claude", Model: "provider_default"}
		partialTimeoutErr := &providercapacity.PartialCatalogError{
			Failures: []providercapacity.BackendCatalogFailure{{Backend: "codex", Err: context.DeadlineExceeded}},
		}
		partialSched := &Scheduler{
			client:            client,
			machine:           Machine{ID: "machine-test", Capacity: 1},
			now:               func() time.Time { return now },
			sessionID:         func() (string, error) { return "session-test-1", nil },
			leaseTTL:          time.Minute,
			heartbeatInterval: time.Minute,
			nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now},
			claims:            make(map[string]tracker.Lease),
			nativeClaims:      make(map[string]nativeClaim),
			claimPolicies:     make(map[string]claimPolicy),
			providerReports: func(context.Context) ([]providercapacity.Report, error) {
				return []providercapacity.Report{claudeReport}, partialTimeoutErr
			},
		}

		// Healthy backend (claude) remains claimable when returned alongside PartialCatalogError.
		var observedBackends []string
		healthyReq := request
		healthyReq.ProviderRequirement = func(_ context.Context, _ connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
			for _, report := range reports {
				observedBackends = append(observedBackends, report.Backend)
				if report.Backend == "claude" {
					return claudeReq, nil
				}
			}
			return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
		}
		healthyResult, err := partialSched.claimPreviewCandidates(t.Context(), healthyReq, source, tracker.NativeClaim{MachineID: "machine-test", SessionID: "session-test-1"}, false)
		if err != nil {
			t.Fatalf("healthy backend claimPreviewCandidates() error = %v", err)
		}
		if len(healthyResult.Candidates) != 1 || healthyResult.Candidates[0].Issue.ID != string(issue.WorkItemID) {
			t.Fatalf("healthy backend candidates = %+v, want %s", healthyResult.Candidates, issue.WorkItemID)
		}
		if !slices.Contains(observedBackends, "claude") {
			t.Fatalf("ProviderRequirement observed backends = %v, want claude retained", observedBackends)
		}
		var degradedPartial *providercapacity.PartialCatalogError
		if !errors.As(healthyResult.Degraded, &degradedPartial) || !errors.Is(healthyResult.Degraded, context.DeadlineExceeded) {
			t.Fatalf("healthy backend Degraded = %v, want PartialCatalogError wrapping context.DeadlineExceeded", healthyResult.Degraded)
		}

		// Candidate requiring the stalled backend (codex) surfaces ErrSchedulingUnavailable + DeadlineExceeded
		// instead of ErrNoClaimableWork, preserving the Hub claim hint for the instance retry owner.
		stalledReq := request
		stalledReq.ProviderRequirement = func(_ context.Context, _ connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
			for _, report := range reports {
				if report.Backend == "codex" {
					return requirement, nil
				}
			}
			return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
		}
		_, err = partialSched.claimPreviewCandidates(t.Context(), stalledReq, source, tracker.NativeClaim{MachineID: "machine-test", SessionID: "session-test-1"}, false)
		var returnedPartial *providercapacity.PartialCatalogError
		if !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &returnedPartial) {
			t.Fatalf("stalled backend claimPreviewCandidates() error = %v, want ErrSchedulingUnavailable + PartialCatalogError + DeadlineExceeded", err)
		}
		if errors.Is(err, ErrNoClaimableWork) {
			t.Fatalf("stalled backend error must not match ErrNoClaimableWork: %v", err)
		}
		if !source.NativeClient().ClaimHint() {
			t.Fatal("Hub claim hint was cleared on partial catalog expiry")
		}
	})

	t.Run("empty cache discovery context expiry during catalog observation reaches instance retry", func(t *testing.T) {
		t.Parallel()
		stalledSched := &Scheduler{
			client:            client,
			machine:           Machine{ID: "machine-test", Capacity: 1},
			now:               func() time.Time { return now },
			sessionID:         func() (string, error) { return "session-test-1", nil },
			leaseTTL:          time.Minute,
			heartbeatInterval: time.Minute,
			nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now},
			claims:            make(map[string]tracker.Lease),
			nativeClaims:      make(map[string]nativeClaim),
			claimPolicies:     make(map[string]claimPolicy),
			providerReports: func(ctx context.Context) ([]providercapacity.Report, error) {
				<-ctx.Done()
				return nil, &providercapacity.PartialCatalogError{
					Failures: []providercapacity.BackendCatalogFailure{{Backend: "codex", Err: ctx.Err()}},
				}
			},
		}
		expiredReq := request
		expiredReq.BeginDiscovery = func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithDeadline(parent, time.Now().Add(-time.Second))
		}
		_, err := stalledSched.claimPreviewCandidates(t.Context(), expiredReq, source, tracker.NativeClaim{MachineID: "machine-test", SessionID: "session-test-1"}, false)
		if !errors.Is(err, orchestrator.ErrSchedulingUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired discovery claimPreviewCandidates() error = %v, want ErrSchedulingUnavailable + context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrNoClaimableWork) {
			t.Fatalf("expired discovery error must not match ErrNoClaimableWork: %v", err)
		}
		if !source.NativeClient().ClaimHint() {
			t.Fatal("Hub claim hint was cleared on discovery catalog expiry")
		}
	})
}

type stalledInitializeTransport struct {
	starts  int
	methods []string
}

func (t *stalledInitializeTransport) NewTransport(context.Context) (codex.Transport, error) {
	t.starts++
	return t, nil
}

func (t *stalledInitializeTransport) Send(ctx context.Context, msg codex.Message) error {
	if msg.Method != "" {
		t.methods = append(t.methods, msg.Method)
	}
	return ctx.Err()
}

func (*stalledInitializeTransport) Receive(ctx context.Context) (codex.Message, error) {
	<-ctx.Done()
	return codex.Message{}, ctx.Err()
}

func (*stalledInitializeTransport) Close(context.Context) error { return nil }

type startupRoundTestExecution struct {
	verdicts []progresscheck.RoundInput
	finished []string
}

func (*startupRoundTestExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (*startupRoundTestExecution) Validate(context.Context) error { return nil }

func (*startupRoundTestExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}

func (*startupRoundTestExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}

func (e *startupRoundTestExecution) Finish(_ context.Context, outcome string) error {
	e.finished = append(e.finished, outcome)
	return nil
}

func (*startupRoundTestExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{}
}

func (*startupRoundTestExecution) LatestRoundVerdict(context.Context) (*progresscheck.RoundVerdict, error) {
	return nil, nil
}

func (e *startupRoundTestExecution) RecordRoundVerdict(_ context.Context, verdict progresscheck.RoundInput) error {
	e.verdicts = append(e.verdicts, verdict)
	return nil
}

func TestNativeImplementStalledCodexInitializeRoutesToInstanceOwner(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		provider      string
		readTimeout   time.Duration
		stallTimeout  time.Duration
		wantIdleError bool
		wantHosted    bool
	}{
		{
			name:         "default hosted provider read timeout",
			readTimeout:  25 * time.Millisecond,
			stallTimeout: 30 * time.Second,
			wantHosted:   true,
		},
		{
			name:          "local_ollama provider idle expiry",
			provider:      "local_ollama",
			stallTimeout:  25 * time.Millisecond,
			wantIdleError: true,
			wantHosted:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			transport := &stalledInitializeTransport{}
			var serverOpts []codex.AppServerOption
			if tt.readTimeout > 0 {
				serverOpts = append(serverOpts, codex.WithReadTimeout(tt.readTimeout))
			}
			server, err := codex.NewAppServer(transport, serverOpts...)
			if err != nil {
				t.Fatalf("codex.NewAppServer() error = %v", err)
			}
			backend, err := codex.NewAgentBackend(server, codex.Options{StallTimeout: tt.stallTimeout})
			if err != nil {
				t.Fatalf("codex.NewAgentBackend() error = %v", err)
			}
			workspaces, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir()})
			if err != nil {
				t.Fatalf("workspace.NewFilesystem() error = %v", err)
			}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Codex.ModelProvider = tt.provider
			cfg.Codex.StallTimeoutMS = int(tt.stallTimeout / time.Millisecond)
			cfg.Agent.MaxTurnDurationMS = int((5 * time.Minute) / time.Millisecond)
			localRunner, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the native issue"},
				Workspace:     workspaces,
				AgentBackend:  backend,
			})
			if err != nil {
				t.Fatalf("runner.NewRunner() error = %v", err)
			}

			execution := &startupRoundTestExecution{}
			_, err = localRunner.Run(t.Context(), runner.RunRequest{
				ProjectID: "local",
				Mode:      runner.RunModeImplement,
				Execution: execution,
				Issue:     connector.Issue{ID: "wi_stalled_init", Identifier: "PRJ#1957", State: "Rework"},
			})
			if err == nil {
				t.Fatal("Run() error = nil, want classified startup timeout")
			}
			if tt.wantIdleError && !errors.Is(err, sessiontimeout.ErrIdle) {
				t.Fatalf("Run() error = %v, want sessiontimeout.ErrIdle", err)
			}
			capacityErr, ok := backendcapacity.As(err)
			if !ok || capacityErr.Details.Type != backendcapacity.ErrorTypeTransientOverload || capacityErr.Details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("Run() error = %v (capacity=%+v, %v), want transient startup timeout", err, capacityErr, ok)
			}
			if capacityErr.Scope.Hosted() != tt.wantHosted {
				t.Fatalf("capacity scope Hosted() = %v (provider=%q), want %v", capacityErr.Scope.Hosted(), capacityErr.Scope.Provider, tt.wantHosted)
			}
			decision, attributed := runner.FailureDecision(err)
			if !attributed || decision.Outcome != "instance" {
				t.Fatalf("FailureDecision() = %+v, %v, want instance", decision, attributed)
			}
			if len(execution.verdicts) != 0 {
				t.Fatalf("round verdicts recorded on stalled initialize: %+v", execution.verdicts)
			}
			if transport.starts != 1 {
				t.Fatalf("transport starts = %d, want 1 (no round loop continuation or judge)", transport.starts)
			}
			if len(transport.methods) != 1 || transport.methods[0] != "initialize" {
				t.Fatalf("transport methods = %v, want [initialize]", transport.methods)
			}
		})
	}
}

func TestProviderCatalogPartialTimeoutPreservesHealthyBackendClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_test"}
		file.Identity.ExpiresAt = time.Now().Add(24 * time.Hour)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		approved := policy.Descriptor{
			SourceRevision: strings.Repeat("c", 40),
			SourceDigest:   policy.Digest([]byte("source")),
			ConfigDigest:   policy.Digest([]byte("config")),
			Gates:          policy.Gates{Kind: "command", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("Plan Review")), AutomatedReview: "optional", MergeMethod: "squash"},
		}.WithID()

		type heartbeatBody struct {
			ProviderReports []providercapacity.Report `json:"provider_reports"`
			Problems        []runnerauth.Problem      `json:"problems"`
		}
		var published []heartbeatBody
		var previewItems []tracker.NativeIssue
		var claimedIDs []tracker.NativeWorkItemID
		transport := executionRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			now := time.Now().UTC()
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{
					Version:        "test",
					ProtocolMajors: []int{2},
					EventSchemas:   []int{1},
					Features: []string{
						"native_issues",
						"scoped_collaboration",
						"repository_policy",
						tracker.NativeExecutionCapability,
						tracker.NativeProviderCapacityCapability,
						tracker.NativeClaimPreviewCapacityCapability,
					},
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_test"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_test", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				var body heartbeatBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode heartbeat body: %v", err)
				}
				published = append(published, body)
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 2}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/policy/observed"):
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/claims/preview"):
				_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: previewItems})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims"):
				var req tracker.NativeClaim
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode claim request: %v", err)
				}
				claimedIDs = append(claimedIDs, req.WorkItemID)
				var reservation *providercapacity.Reservation
				if len(req.ProviderCandidates) == 1 {
					requirement := req.ProviderCandidates[0].Requirement
					reservation = &providercapacity.Reservation{
						Requirement: requirement,
						Report: providercapacity.Report{
							Provider:     "anthropic",
							Backend:      requirement.Backend,
							AccountAlias: "local-runner",
							Models:       []string{requirement.Model},
							Availability: "available",
							ObservedAt:   now,
						},
					}
				}
				_ = json.NewEncoder(w).Encode(tracker.NativeLease{
					ID:                  tracker.LeaseID("lease_" + string(req.WorkItemID)),
					WorkItemID:          req.WorkItemID,
					PolicyID:            approved.ID,
					FencingToken:        1,
					IsolationPolicy:     &isolation.Policy{Tier: isolation.Sandbox},
					ProviderReservation: reservation,
					ServerTime:          now,
					ExpiresAt:           now.Add(5 * time.Minute),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			case strings.HasSuffix(r.URL.Path, "/work-items/wi_claude"):
				_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{
					Issue: tracker.NativeIssue{
						NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_claude", Number: 2},
						Title:              "Claude issue",
						State:              "Todo",
						SchedulingEligible: new(true),
					},
					ContinuationEligible: new(true),
				})
			case strings.HasSuffix(r.URL.Path, "/validate"):
				_ = json.NewEncoder(w).Encode(runnerauth.Runner{
					OrganizationID: file.Identity.OrganizationID,
					Binding:        file.Identity.Binding,
				})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})

		client, err := newTestClient(t, Config{Now: time.Now, URL: file.HubURL, IdentityFile: path, HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		probeCalls := 0
		scheduler, err := newTestScheduler(client, SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"native": "prj_test"},
			Machine:           Machine{BackendIsolation: isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}, "claude": {isolation.NativeTrusted, isolation.Sandbox}}, ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 2, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			ProviderReports: func(context.Context) ([]providercapacity.Report, error) {
				probeCalls++
				claudeReport := providercapacity.Report{
					Provider:     "anthropic",
					Backend:      "claude",
					AccountAlias: "local-runner",
					Models:       []string{"sonnet"},
					Availability: "available",
					ObservedAt:   time.Now().UTC(),
				}
				if probeCalls == 1 {
					return []providercapacity.Report{claudeReport}, &providercapacity.PartialCatalogError{
						Failures: []providercapacity.BackendCatalogFailure{{Backend: "codex", Err: context.DeadlineExceeded}},
					}
				}
				codexReport := providercapacity.Report{
					Provider:     "openai",
					Backend:      "codex",
					AccountAlias: "local-runner",
					Models:       []string{"sol"},
					Availability: "available",
					ObservedAt:   time.Now().UTC(),
				}
				return []providercapacity.Report{claudeReport, codexReport}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		heartbeatErr := scheduler.Heartbeat(t.Context())
		var partialErr *providercapacity.PartialCatalogError
		if !errors.Is(heartbeatErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(heartbeatErr, context.DeadlineExceeded) || !errors.As(heartbeatErr, &partialErr) {
			t.Fatalf("Heartbeat() partial catalog timeout error = %v, want ErrSchedulingUnavailable + PartialCatalogError + DeadlineExceeded", heartbeatErr)
		}
		scheduler.SetHeartbeatBackoff(30 * time.Second)
		if probeCalls != 1 || len(published) == 0 {
			t.Fatalf("after initial heartbeat: probeCalls=%d published=%d, want 1 and >=1", probeCalls, len(published))
		}
		initial := published[len(published)-1]
		if len(initial.ProviderReports) != 1 || initial.ProviderReports[0].Backend != "claude" || len(initial.Problems) != 0 {
			t.Fatalf("initial partial heartbeat = %+v, want claude report with no problems", initial)
		}

		resolveRequirement := func(_ context.Context, issue connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
			wantBackend := "claude"
			wantModel := "sonnet"
			if issue.ID == "wi_codex" {
				wantBackend = "codex"
				wantModel = "sol"
			}
			for _, report := range reports {
				if report.Backend == wantBackend {
					return providercapacity.Requirement{Role: runner.RoleCode, Backend: wantBackend, Model: wantModel}, nil
				}
			}
			return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
		}

		// During backoff, a same-project claim requiring only timed-out backend A (codex) stays unavailable.
		time.Sleep(5 * time.Second)
		previewItems = []tracker.NativeIssue{{
			NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_codex", Number: 1},
			Title:              "Codex issue",
			State:              "Todo",
			SchedulingEligible: new(true),
		}}
		codexIssues, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			ProjectID:           "native",
			Policy:              approved,
			AdmissionLimit:      1,
			WorkflowStates:      []string{"Todo", "In Progress"},
			ProviderRequirement: resolveRequirement,
		})
		if err != nil && !errors.Is(err, ErrNoClaimableWork) {
			t.Fatalf("FetchCandidateIssues() for codex-only during backoff error = %v, want nil or ErrNoClaimableWork", err)
		}
		if len(codexIssues) != 0 || len(claimedIDs) != 0 {
			t.Fatalf("timed-out backend A claimed during backoff: issues=%+v claimed=%+v", codexIssues, claimedIDs)
		}

		// During the same backoff window, a same-project claim requiring healthy backend B (claude) succeeds while skipping codex.
		time.Sleep(5 * time.Second)
		previewItems = []tracker.NativeIssue{
			{
				NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_codex", Number: 1},
				Title:              "Codex issue",
				State:              "Todo",
				SchedulingEligible: new(true),
			},
			{
				NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_claude", Number: 2},
				Title:              "Claude issue",
				State:              "Todo",
				SchedulingEligible: new(true),
			},
		}
		claudeIssues, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			ProjectID:           "native",
			Policy:              approved,
			AdmissionLimit:      1,
			WorkflowStates:      []string{"Todo", "In Progress"},
			ProviderRequirement: resolveRequirement,
		})
		if err != nil || len(claudeIssues) != 1 || claudeIssues[0].ID != "wi_claude" {
			t.Fatalf("FetchCandidateIssues() for healthy backend B during backoff = (%+v, %v), want [wi_claude]", claudeIssues, err)
		}
		if !slices.Equal(claimedIDs, []tracker.NativeWorkItemID{"wi_claude"}) {
			t.Fatalf("claimedIDs during backoff = %+v, want [wi_claude]", claimedIDs)
		}
		if probeCalls != 1 {
			t.Fatalf("probeCalls during backoff = %d, want 1 (no re-probe before backoff elapses)", probeCalls)
		}

		// After backoff elapses, Heartbeat retries backend A and restores both backends.
		beforeRecovery := len(published)
		time.Sleep(25 * time.Second)
		if err := scheduler.Heartbeat(t.Context()); err != nil {
			t.Fatalf("recovered Heartbeat() error = %v", err)
		}
		if probeCalls != 2 || len(published) <= beforeRecovery {
			t.Fatalf("after recovery: probeCalls=%d published=%d (before=%d), want 2 and new heartbeat", probeCalls, len(published), beforeRecovery)
		}
		recovered := published[len(published)-1]
		if len(recovered.ProviderReports) != 2 || len(recovered.Problems) != 0 {
			t.Fatalf("recovered heartbeat = %+v, want 2 backends and no problems", recovered)
		}
	})
}

func TestAuditOnlyRunnerClaimsNextUnreceiptedSecurityAuditPhase(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	auditReq := providercapacity.Requirement{
		Role:    runner.RoleSecurityAudit,
		Backend: "claude",
		Model:   "claude-model",
	}
	claudeReport := providercapacity.Report{
		Provider:     "anthropic",
		Backend:      "claude",
		AccountAlias: "work",
		AccountState: "signed_in",
		Models:       []string{"claude-model"},
		Availability: "available",
		ObservedAt:   now,
	}
	codexSignedOutReport := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "work",
		AccountState: "signed_out",
		Models:       []string{"codex-model"},
		Availability: "available",
		ObservedAt:   now,
	}

	cases := []struct {
		name           string
		reports        []providercapacity.Report
		localChecks    runnerauth.LocalChecks
		resolveCode    func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error)
		wantClaimed    bool
		wantSchedUnavl bool
	}{
		{
			name:    "code_backend_absent",
			reports: []providercapacity.Report{claudeReport},
			resolveCode: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
				return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
			},
			wantClaimed: true,
		},
		{
			name:    "code_backend_signed_out",
			reports: []providercapacity.Report{codexSignedOutReport, claudeReport},
			localChecks: runnerauth.LocalChecks{
				BackendSignIn: []runnerauth.BackendSignIn{
					{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed},
					{ID: "claude", Kind: "claude", Status: runnerauth.BackendSignedIn},
				},
			},
			resolveCode: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
				return providercapacity.Requirement{Role: runner.RoleCode, Backend: "codex", Model: "codex-model"}, nil
			},
			wantClaimed: true,
		},
		{
			name:    "audit_backend_signed_out_skipped",
			reports: []providercapacity.Report{claudeReport},
			localChecks: runnerauth.LocalChecks{
				BackendSignIn: []runnerauth.BackendSignIn{
					{ID: "claude", Kind: "claude", Status: runnerauth.BackendSignInFailed},
				},
			},
			resolveCode: func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error) {
				return providercapacity.Requirement{}, providercapacity.ErrBackendAbsent
			},
			wantClaimed:    false,
			wantSchedUnavl: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const (
				workItemID = tracker.NativeWorkItemID("wi_audit_only")
				policyID   = "pol_audit_only"
				headSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				treeSHA    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			)
			issue := tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: "org_test",
					ProjectID:      "prj_test",
					WorkItemID:     workItemID,
					Number:         7,
					Revision:       2,
					Profile:        "native",
				},
				Title:                   "Audit handoff item",
				Body:                    "Implement and audit",
				State:                   "In Progress",
				SchedulingEligible:      new(true),
				NextProviderRequirement: new(auditReq),
			}
			recovery := tracker.NativeRecovery{
				Issue: issue,
				Lease: tracker.NativeLease{
					ID:           "lease_audit_1",
					WorkItemID:   workItemID,
					MachineID:    "machine_audit",
					SessionID:    "sess_audit_1",
					FencingToken: 2,
					PolicyID:     policyID,
					ExpiresAt:    now.Add(5 * time.Minute),
				},
			}
			implementDigest := tracker.PhaseInputDigest("implement", headSHA, treeSHA, policyID, tracker.NativeStepReviewState(recovery), "")
			implementReceipt := tracker.NativePhaseReceipt{
				Phase:       "implement",
				AttemptID:   "att_impl_1",
				Branch:      "detent/wi_audit_only",
				HeadSHA:     headSHA,
				TreeSHA:     treeSHA,
				PolicyID:    policyID,
				InputDigest: implementDigest,
			}

			var mu sync.Mutex
			var claimRequests []tracker.NativeClaim
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"protocol_majors":       []int{tracker.NativeProtocolMajor},
						"event_schema_versions": []int{1},
						"features":              []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeDispatchWaitCapability},
					})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test/claims/preview":
					_ = json.NewEncoder(w).Encode(tracker.NativeCapacityPage{Items: []tracker.NativeIssue{issue}})
				case r.Method == http.MethodPost && r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test/claims":
					var req tracker.NativeClaim
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode claim request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					claimRequests = append(claimRequests, req)
					mu.Unlock()
					lease := recovery.Lease
					lease.ProviderReservation = &providercapacity.Reservation{
						Requirement: req.ProviderCandidates[0].Requirement,
						Report:      claudeReport,
					}
					_ = json.NewEncoder(w).Encode(lease)
				case r.Method == http.MethodGet && r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test/work-items/wi_audit_only":
					_ = json.NewEncoder(w).Encode(recovery)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})

			client, err := newTestClient(t, Config{
				URL:         "https://hub.test",
				TokenSource: func() string { return "test-token" },
				HTTPClient:  providerHandlerClient(handler),
			})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_test", "prj_test")
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewNativeConnector(native)
			if err != nil {
				t.Fatal(err)
			}
			scheduler := &Scheduler{
				client:            client,
				now:               func() time.Time { return now },
				sessionID:         func() (string, error) { return "sess_audit_1", nil },
				heartbeatInterval: time.Minute,
				nativeHeartbeats:  map[tracker.ProjectID]time.Time{"prj_test": now},
				claims:            map[string]tracker.Lease{},
				nativeClaims:      map[string]nativeClaim{},
				claimPolicies:     map[string]claimPolicy{},
				providerReports:   func(context.Context) ([]providercapacity.Report, error) { return tc.reports, nil },
				localChecks:       map[string]runnerauth.LocalChecks{"prj_test": tc.localChecks},
			}

			resolveCodeCalls := 0
			request := orchestrator.SchedulingRequest{
				ProjectID:      "prj_test",
				Policy:         policy.Descriptor{ID: policyID, Gates: policy.Gates{SecurityAudit: true}},
				WorkflowStates: []string{"In Progress"},
				CandidateReady: func(context.Context, connector.Issue) bool { return true },
				ProviderRequirement: func(ctx context.Context, candidate connector.Issue, reports []providercapacity.Report) (providercapacity.Requirement, error) {
					resolveCodeCalls++
					return tc.resolveCode(ctx, candidate, reports)
				},
			}

			issues, err := scheduler.fetchNativeCandidate(t.Context(), request, source)
			if !tc.wantClaimed {
				if tc.wantSchedUnavl && !errors.Is(err, orchestrator.ErrSchedulingUnavailable) {
					t.Fatalf("fetchNativeCandidate() err = %v, want ErrSchedulingUnavailable", err)
				}
				if len(issues) != 0 {
					t.Fatalf("fetchNativeCandidate() issues = %+v, want none", issues)
				}
				mu.Lock()
				gotClaims := len(claimRequests)
				mu.Unlock()
				if gotClaims != 0 {
					t.Fatalf("claim requests = %d, want 0", gotClaims)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchNativeCandidate() error = %v", err)
			}
			if len(issues) != 1 || issues[0].ID != string(workItemID) {
				t.Fatalf("fetchNativeCandidate() issues = %+v, want [%s]", issues, workItemID)
			}
			if resolveCodeCalls != 0 {
				t.Fatalf("implementation ProviderRequirement called %d times, want 0 when NextProviderRequirement is present", resolveCodeCalls)
			}
			mu.Lock()
			if len(claimRequests) != 1 || len(claimRequests[0].ProviderCandidates) != 1 {
				mu.Unlock()
				t.Fatalf("claimRequests = %+v, want 1 request with 1 provider candidate", claimRequests)
			}
			gotReq := claimRequests[0].ProviderCandidates[0].Requirement
			mu.Unlock()
			if gotReq != auditReq {
				t.Fatalf("claimed ProviderCandidates[0].Requirement = %+v, want %+v", gotReq, auditReq)
			}

			sel := phaserecovery.Select(phaserecovery.SelectionInput{
				Recovery:         recovery,
				UsePhaseReceipts: true,
				ActivePolicyID:   policyID,
				Continuation: &tracker.NativePhaseContinuation{
					LastPushed: &implementReceipt,
					NextPhase:  "security_audit",
					Receipts:   []tracker.NativePhaseReceipt{implementReceipt},
				},
			})
			if !sel.BoundPhase || sel.PhaseSource == nil || sel.PhaseSource.Phase != "implement" {
				t.Fatalf("phaserecovery.Select() = %+v, want BoundPhase=true continuing past implement into security_audit", sel)
			}
		})
	}
}
