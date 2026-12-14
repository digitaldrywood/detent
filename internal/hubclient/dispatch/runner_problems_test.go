package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestIsolationProbeCancellation(t *testing.T) {
	for _, test := range []struct {
		name             string
		cached, complete bool
		workflowFailure  bool
		innerTimeout     bool
		completedPeer    string
		workflowLoad     bool
		cancel, killGit  bool
	}{
		{name: "unobserved cancellation"},
		{name: "cached cancellation", cached: true},
		{name: "cached inner timeout", cached: true, innerTimeout: true},
		{name: "cached missing backend with incomplete peer", cached: true, innerTimeout: true, completedPeer: "backend_missing"},
		{name: "cached missing sandbox with incomplete peer", cached: true, innerTimeout: true, completedPeer: "tier_unavailable"},
		{name: "cached completed native peer with incomplete peer", cached: true, innerTimeout: true, completedPeer: "native_only"},
		{name: "cached missing backend before aggregate timeout", cached: true, completedPeer: "backend_missing"},
		{name: "cached missing sandbox before aggregate timeout", cached: true, completedPeer: "tier_unavailable"},
		{name: "cached cancellation preserves workflow failure", cached: true, workflowFailure: true},
		{name: "cached expired workflow load", cached: true, workflowLoad: true},
		{name: "cached canceled workflow load", cached: true, workflowLoad: true, cancel: true},
		{name: "cached killed workflow load", cached: true, workflowLoad: true, killGit: true},
		{name: "cached killed workflow load preserves earlier failure", cached: true, workflowFailure: true, workflowLoad: true, killGit: true},
		{name: "completed native only", complete: true},
		{name: "refresh native only", cached: true, complete: true},
	} {
		cached := test.cached
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			configured := globalconfig.Project{ID: "example-project", Workdir: root, Workflow: filepath.Join(root, "WORKFLOW.md"), WorkflowRef: "origin/HEAD"}
			if test.killGit {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "absent"))
				t.Setenv("GIT_ALLOW_PROTOCOL", "git")
				for _, args := range [][]string{{"init", "--quiet", "--template="}, {"remote", "add", "origin", "git://" + listener.Addr().String() + "/example.git"}} {
					if output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
						t.Fatalf("prepare workflow repository: %v\n%s", err, output)
					}
				}
			}
			run := func(t *testing.T) {
				completed := time.Now()
				now := completed
				calls := 0
				followup := false
				holds, releases := 0, 0
				parent, cancel := context.WithCancel(t.Context())
				if test.killGit {
					cancel()
					parent, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				scheduler := &Scheduler{now: func() time.Time { return now }, leaseTTL: time.Minute, leaseHold: func(context.Context) (func(), error) {
					holds++
					return func() { releases++ }, nil
				}, isolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
					calls++
					if cached && calls == 1 {
						report := isolation.Report{"example-project/codex": {isolation.NativeTrusted, isolation.Sandbox}}
						if test.completedPeer != "" {
							report["example-project/claude"] = []string{isolation.NativeTrusted, isolation.Sandbox}
						}
						return report, nil
					}
					if test.complete {
						return isolation.Report{"example-project/codex": {isolation.NativeTrusted}}, nil
					}
					problem := runnerauth.Problem{Code: "backend_probe_failed", Subject: "example-project/codex", Check: "codex login status", Message: "Probe incomplete", ErrorOutput: "context deadline exceeded", FixHint: "Check the runner probe", ReportedAt: time.Now()}
					problems := []runnerauth.Problem{problem}
					report := isolation.Report{"example-project/codex": {}}
					if test.completedPeer != "" {
						report["example-project/claude"] = []string{}
						peer := runnerauth.NewProblem(test.completedPeer)
						peer.Subject = "example-project/claude"
						if followup {
							peer = problem
							peer.Subject = "example-project/claude"
						} else if test.completedPeer != "backend_missing" {
							report["example-project/claude"] = []string{isolation.NativeTrusted}
							peer.Subject += "/sandbox"
						}
						if followup || test.completedPeer != "native_only" {
							problems = append(problems, peer)
						}
					}
					if test.workflowFailure {
						problems = append(problems, runnerauth.WorkflowLoadProblems("example-project", errors.New("parse workflow: invalid settings (signal: killed)"))...)
					}
					if test.workflowLoad {
						wantCause := context.DeadlineExceeded
						if test.cancel {
							cancel()
							wantCause = context.Canceled
						}
						if !test.killGit {
							<-ctx.Done()
						}
						_, err := project.LoadWorkflowContext(ctx, configured)
						if !errors.Is(err, wantCause) {
							t.Fatalf("workflow load lost probe cause %v: %v", wantCause, err)
						}
						if test.killGit {
							var exitErr *exec.ExitError
							if !errors.As(err, &exitErr) || runtime.GOOS != "windows" && exitErr.Exited() {
								t.Fatalf("workflow git was not killed by the probe deadline: %v", err)
							}
						}
						problems = append(problems, runnerauth.WorkflowLoadProblems(configured.ID, err)...)
					}
					if !test.innerTimeout && !followup {
						<-ctx.Done()
					}
					return report, problems
				}}
				if cached {
					if _, _, err := scheduler.probeIsolation(parent); err != nil {
						t.Fatalf("initial cached probe error = %v", err)
					}
					now = now.Add(time.Minute)
				}
				report, problems, probeErr := scheduler.probeIsolation(parent)
				if holds != calls || releases != holds {
					t.Fatalf("probe hold leaked: calls=%d holds=%d releases=%d", calls, holds, releases)
				}
				if test.complete {
					if probeErr != nil {
						t.Fatalf("completed probe returned error: %v", probeErr)
					}
					if !report.Supports(isolation.NativeTrusted) || report.Supports(isolation.Sandbox) || len(problems) != 0 {
						t.Fatalf("native result unavailable or manufactured sandbox: report=%+v problems=%+v", report, problems)
					}
					if !reflect.DeepEqual(scheduler.lastIsolation, report) || !scheduler.lastIsolationAt.Equal(now) {
						t.Fatalf("completed native result was not refreshed: %+v at %v", scheduler.lastIsolation, scheduler.lastIsolationAt)
					}
					return
				}
				if probeErr == nil {
					t.Fatal("incomplete probe returned nil error")
				}
				if report.Supports(isolation.NativeTrusted) != (cached && test.completedPeer != "backend_missing") {
					t.Fatalf("probe changed readiness contrary to completed checks: %+v", report)
				}
				wantReport := isolation.Report{"example-project/codex": {isolation.NativeTrusted, isolation.Sandbox}}
				if test.completedPeer != "" {
					wantReport["example-project/claude"] = []string{}
					if test.completedPeer != "backend_missing" {
						wantReport["example-project/claude"] = []string{isolation.NativeTrusted}
					}
				}
				if cached && (!reflect.DeepEqual(report, wantReport) || !scheduler.lastIsolationAt.Equal(completed)) {
					t.Fatalf("cancelled workflow load changed the completed probe: report=%+v at %v", report, scheduler.lastIsolationAt)
				}
				wantProblems := 2
				if cached && !test.workflowFailure {
					wantProblems = 1
				}
				if test.completedPeer != "" && test.completedPeer != "native_only" {
					wantProblems++
					if problems[0].Code != test.completedPeer {
						t.Fatalf("completed prerequisite failure was dropped: %+v", problems)
					}
				}
				if len(problems) != wantProblems {
					t.Fatalf("partial probe problems were not consolidated: %+v", problems)
				}
				if test.workflowFailure && (problems[0].Code != "settings_invalid" || problems[0].ErrorOutput != "parse workflow: invalid settings (signal: killed)") {
					t.Fatalf("genuine workflow failure was dropped: %+v", problems)
				}
				observation := problems[len(problems)-1]
				if observation.CachedCapabilities != cached {
					t.Fatalf("cached capability provenance lost: %+v", observation)
				}
				if observation.Code != "backend_probe_failed" || observation.Check != "runner isolation probe" || !observation.ReportedAt.Equal(now) || observation.FixCommand != "" {
					t.Fatalf("incomplete probe observation=%+v", observation)
				}
				if cached && !strings.Contains(observation.Message, completed.UTC().Format(time.RFC3339Nano)) {
					t.Fatalf("cached capability observation time lost: %+v", observation)
				}
				if !cached && scheduler.lastIsolation != nil {
					t.Fatal("incomplete capabilities were cached as completed")
				}
				if test.completedPeer != "" {
					followup = true
					now = now.Add(time.Minute)
					report, _, _ := scheduler.probeIsolation(t.Context())
					if !reflect.DeepEqual(report, wantReport) {
						t.Fatalf("later incomplete checks restored revoked capabilities: %+v, want %+v", report, wantReport)
					}
				}
			}
			if test.killGit {
				run(t)
			} else {
				synctest.Test(t, run)
			}
		})
	}
}

func TestIsolationProbeRecoversAfterTimeouts(t *testing.T) {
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

		type heartbeatBody struct {
			BackendIsolation isolation.Report     `json:"backend_isolation"`
			Problems         []runnerauth.Problem `json:"problems"`
		}
		var published []heartbeatBody
		transport := executionRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{Version: "test", ProtocolMajors: []int{2}, EventSchemas: []int{1}, Features: []string{"native_issues", "scoped_collaboration", "repository_policy"}})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_test"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_test", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				var body heartbeatBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode heartbeat body: %v", err)
				}
				published = append(published, body)
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{RunnerID: file.Identity.RunnerID, Revision: 1, Routing: runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.NativeTrusted}.Normalized()})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})
		client, err := newTestClient(t, Config{Now: time.Now, URL: file.HubURL, IdentityFile: path, HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		scheduler, err := newTestScheduler(client, SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"native": "prj_test"},
			Machine:           Machine{ID: file.Identity.MachineID, Hostname: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			IsolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
				calls++
				if calls <= 3 {
					<-ctx.Done()
					return isolation.Report{"example-project/codex": {}}, nil
				}
				timer := time.NewTimer(20 * time.Second)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return isolation.Report{"example-project/codex": {}}, nil
				case <-timer.C:
					return isolation.Report{"example-project/codex": {isolation.NativeTrusted}}, nil
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		source := scheduler.nativeProject("native")
		backoffs := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}
		for attempt := 1; attempt <= 4; attempt++ {
			before := len(published)
			hbErr := scheduler.Heartbeat(t.Context())
			if attempt < 4 {
				if !errors.Is(hbErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(hbErr, context.DeadlineExceeded) {
					t.Fatalf("attempt %d: Heartbeat() error = %v, want ErrSchedulingUnavailable + DeadlineExceeded", attempt, hbErr)
				}
				scheduler.SetHeartbeatBackoff(backoffs[attempt-1])
			} else if hbErr != nil {
				t.Fatalf("attempt %d: recovered Heartbeat() error = %v, want nil", attempt, hbErr)
			}
			if len(published) <= before {
				t.Fatalf("attempt %d: expected heartbeat publication, got %d total", attempt, len(published))
			}
			latest := published[len(published)-1]
			if attempt < 4 {
				if latest.BackendIsolation.Supports(isolation.NativeTrusted) || len(latest.Problems) == 0 {
					t.Fatalf("attempt %d: incomplete probe advertised readiness: %+v", attempt, latest)
				}
				time.Sleep(10 * time.Second)
				ensureErr := scheduler.ensureNativeMachine(t.Context(), source)
				if !errors.Is(ensureErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(ensureErr, context.DeadlineExceeded) {
					t.Fatalf("attempt %d: ensureNativeMachine() during backoff error = %v, want ErrSchedulingUnavailable + DeadlineExceeded", attempt, ensureErr)
				}
				if calls != attempt {
					t.Fatalf("attempt %d: ensureNativeMachine() re-ran probe during backoff (calls=%d, want %d)", attempt, calls, attempt)
				}
				time.Sleep(backoffs[attempt-1] - 10*time.Second)
				continue
			}
			if ensureErr := scheduler.ensureNativeMachine(t.Context(), source); ensureErr != nil {
				t.Fatalf("attempt %d: recovered ensureNativeMachine() error = %v", attempt, ensureErr)
			}
			if scheduler.nativeHeartbeats["prj_test"].IsZero() {
				t.Fatalf("attempt %d: recovered heartbeat did not record success", attempt)
			}
			if !latest.BackendIsolation.Supports(isolation.NativeTrusted) || len(latest.Problems) != 0 {
				t.Fatalf("slow probe did not restore readiness: %+v", latest)
			}
			if problems := api.IsolationProblems(latest.BackendIsolation, isolation.NativeTrusted, nil); len(problems) != 0 {
				t.Fatalf("recovered runner still refuses its tier: %+v", problems)
			}
		}
	})
}

func TestIsolationProbeSlowHostDerivesFromCallerOrLeaseContext(t *testing.T) {
	t.Run("lease TTL allows slow probe past one minute", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			scheduler := &Scheduler{
				now:      time.Now,
				leaseTTL: 2 * time.Minute,
				isolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
					timer := time.NewTimer(90 * time.Second)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return isolation.Report{"example-project/codex": {}}, nil
					case <-timer.C:
						return isolation.Report{"example-project/codex": {isolation.NativeTrusted}}, nil
					}
				},
			}
			report, problems, err := scheduler.probeIsolation(t.Context())
			if err != nil || !report.Supports(isolation.NativeTrusted) || len(problems) != 0 {
				t.Fatalf("slow probe under lease TTL failed: report=%+v problems=%+v err=%v", report, problems, err)
			}
		})
	})

	t.Run("caller deadline allows slow probe past one minute", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			scheduler := &Scheduler{
				now: time.Now,
				isolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
					timer := time.NewTimer(90 * time.Second)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return isolation.Report{"example-project/codex": {}}, nil
					case <-timer.C:
						return isolation.Report{"example-project/codex": {isolation.NativeTrusted}}, nil
					}
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			report, problems, err := scheduler.probeIsolation(ctx)
			if err != nil || !report.Supports(isolation.NativeTrusted) || len(problems) != 0 {
				t.Fatalf("slow probe under caller deadline failed: report=%+v problems=%+v err=%v", report, problems, err)
			}
		})
	})

	t.Run("definitive mismatch at deadline does not reuse prior cached sandbox capability", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			scheduler := &Scheduler{
				now:      time.Now,
				leaseTTL: time.Minute,
				isolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
					calls++
					if calls == 1 {
						return isolation.Report{
							"example-project/claude": {isolation.NativeTrusted, isolation.Sandbox},
						}, nil
					}
					<-ctx.Done()
					return isolation.Report{
						"example-project/claude": {isolation.NativeTrusted},
					}, []runnerauth.Problem{{
						Code:        "tier_unavailable",
						Subject:     "example-project/claude/sandbox",
						Check:       "claude --print",
						ErrorOutput: "claude effective settings do not enforce runner isolation",
						ReportedAt:  time.Now().UTC(),
					}}
				},
			}
			first, firstProblems, err := scheduler.probeIsolation(t.Context())
			if err != nil || !first.Supports(isolation.Sandbox) || len(firstProblems) != 0 {
				t.Fatalf("initial probe failed: report=%+v problems=%+v err=%v", first, firstProblems, err)
			}
			second, secondProblems, _ := scheduler.probeIsolation(t.Context())
			if second.Supports(isolation.Sandbox) {
				t.Fatalf("definitive mismatch at deadline reused cached sandbox capability: report=%+v problems=%+v", second, secondProblems)
			}
			if !second.Supports(isolation.NativeTrusted) {
				t.Fatalf("completed native-trusted capability lost: report=%+v", second)
			}
		})
	})
}

func TestHeartbeatBackoffIsolatesUnrelatedProject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_a", "prj_b"}
		file.Identity.ExpiresAt = time.Now().Add(24 * time.Hour)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		heartbeats := map[string]int{}
		transport := executionRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{Version: "test", ProtocolMajors: []int{2}, EventSchemas: []int{1}, Features: []string{"native_issues", "scoped_collaboration", "repository_policy"}})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_a"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_a", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_b"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_b", Profile: "native"})
			case strings.Contains(r.URL.Path, "/projects/prj_a/") && strings.HasSuffix(r.URL.Path, "/heartbeat"):
				heartbeats["prj_a"]++
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"temporary project a failure"}`))
			case strings.Contains(r.URL.Path, "/projects/prj_b/") && strings.HasSuffix(r.URL.Path, "/heartbeat"):
				heartbeats["prj_b"]++
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{RunnerID: file.Identity.RunnerID, Revision: 1, Routing: runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.NativeTrusted}.Normalized()})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})
		client, err := newTestClient(t, Config{Now: time.Now, URL: file.HubURL, IdentityFile: path, HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		scheduler, err := newTestScheduler(client, SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"project-a": "prj_a", "project-b": "prj_b"},
			Machine:           Machine{ID: file.Identity.MachineID, Hostname: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
		})
		if err != nil {
			t.Fatal(err)
		}

		if hbErr := scheduler.Heartbeat(t.Context()); hbErr == nil {
			t.Fatal("Heartbeat() = nil, want project-a failure")
		}
		scheduler.SetHeartbeatBackoff(90 * time.Second)
		initialA := heartbeats["prj_a"]
		initialB := heartbeats["prj_b"]
		if initialA == 0 || initialB == 0 {
			t.Fatalf("initial heartbeats = %+v, want at least 1 for each project", heartbeats)
		}

		time.Sleep(35 * time.Second)

		sourceA := scheduler.nativeProject("project-a")
		sourceB := scheduler.nativeProject("project-b")
		if err := scheduler.ensureNativeMachine(t.Context(), sourceA); err == nil {
			t.Fatal("ensureNativeMachine(project-a) during backoff = nil, want recorded failure")
		}
		if heartbeats["prj_a"] != initialA {
			t.Fatalf("project-a heartbeats during backoff = %d, want %d", heartbeats["prj_a"], initialA)
		}
		if err := scheduler.ensureNativeMachine(t.Context(), sourceB); err != nil {
			t.Fatalf("ensureNativeMachine(project-b) during project-a backoff error = %v, want nil", err)
		}
		if heartbeats["prj_b"] != initialB+1 {
			t.Fatalf("project-b heartbeats after refresh = %d, want %d", heartbeats["prj_b"], initialB+1)
		}
	})
}

func TestIsolationProbePartialTimeoutPreservesVerifiedBackendClaims(t *testing.T) {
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
			SourceRevision: strings.Repeat("b", 40),
			SourceDigest:   policy.Digest([]byte("source")),
			ConfigDigest:   policy.Digest([]byte("config")),
			Gates:          policy.Gates{Kind: "command", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("Plan Review")), AutomatedReview: "optional", MergeMethod: "squash"},
		}.WithID()

		type heartbeatBody struct {
			BackendIsolation isolation.Report     `json:"backend_isolation"`
			Problems         []runnerauth.Problem `json:"problems"`
		}
		var published []heartbeatBody
		claims := 0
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
					Features:       []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeExecutionCapability},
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
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.Sandbox}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/policy/observed"):
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/routing"):
				_ = json.NewEncoder(w).Encode(runnerauth.Runner{
					OrganizationID:   file.Identity.OrganizationID,
					Binding:          file.Identity.Binding,
					HostCapacity:     1,
					ReportedCapacity: 1,
					Routing:          runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.Sandbox}.Normalized(),
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims"):
				claims++
				if len(published) == 0 {
					t.Errorf("claim arrived before any heartbeat")
				} else {
					latest := published[len(published)-1]
					codexOnly := isolation.Report{"example-project/codex": latest.BackendIsolation["example-project/codex"]}
					if !codexOnly.Supports(isolation.Sandbox) {
						t.Errorf("claim arrived without verified Codex sandbox capability: %+v", latest.BackendIsolation)
					}
				}
				_ = json.NewEncoder(w).Encode(tracker.NativeLease{
					ID:              "lease_codex",
					WorkItemID:      "wi_codex",
					PolicyID:        approved.ID,
					FencingToken:    1,
					IsolationPolicy: &isolation.Policy{Tier: isolation.Sandbox},
					ServerTime:      now,
					ExpiresAt:       now.Add(5 * time.Minute),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			case strings.HasSuffix(r.URL.Path, "/work-items/wi_codex"):
				_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{
					Issue: tracker.NativeIssue{
						NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: "wi_codex", Number: 1957},
						Title:              "Codex issue",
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
			Machine:           Machine{ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			IsolationReport: func(context.Context) (isolation.Report, []runnerauth.Problem) {
				probeCalls++
				if probeCalls == 1 {
					return isolation.Report{
						"example-project/codex":  {isolation.NativeTrusted, isolation.Sandbox},
						"example-project/claude": {},
					}, []runnerauth.Problem{{
						Code:        "backend_probe_failed",
						Subject:     "example-project/claude/sandbox",
						Check:       "claude sandbox verification",
						ErrorOutput: context.DeadlineExceeded.Error(),
						ReportedAt:  time.Now().UTC(),
					}}
				}
				return isolation.Report{
					"example-project/codex":  {isolation.NativeTrusted, isolation.Sandbox},
					"example-project/claude": {isolation.NativeTrusted, isolation.Sandbox},
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := scheduler.Heartbeat(t.Context()); !errors.Is(err, orchestrator.ErrSchedulingUnavailable) {
			t.Fatalf("Heartbeat() with partial probe failure error = %v, want ErrSchedulingUnavailable", err)
		}
		scheduler.SetHeartbeatBackoff(30 * time.Second)
		if probeCalls != 1 || len(published) == 0 {
			t.Fatalf("after initial heartbeat: probeCalls=%d published=%d, want 1 probe and >=1 heartbeat", probeCalls, len(published))
		}
		partial := published[len(published)-1]
		codexReport := isolation.Report{"example-project/codex": partial.BackendIsolation["example-project/codex"]}
		claudeReport := isolation.Report{"example-project/claude": partial.BackendIsolation["example-project/claude"]}
		if !codexReport.Supports(isolation.Sandbox) {
			t.Fatalf("verified Codex capability lost during Claude timeout: %+v", partial.BackendIsolation)
		}
		if claudeReport.Supports(isolation.Sandbox) || len(api.IsolationProblems(claudeReport, isolation.Sandbox, nil)) == 0 {
			t.Fatalf("unverified Claude sandbox tier remained eligible: %+v", partial.BackendIsolation)
		}
		if claudeReport.Supports(isolation.NativeTrusted) || len(api.IsolationProblems(claudeReport, isolation.NativeTrusted, nil)) == 0 {
			t.Fatalf("unverified Claude native tier remained eligible: %+v", partial.BackendIsolation)
		}

		time.Sleep(10 * time.Second)
		issues, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			ProjectID:      "native",
			Policy:         approved,
			AdmissionLimit: 1,
			WorkflowStates: []string{"Todo", "In Progress"},
		})
		if err != nil || len(issues) != 1 || issues[0].ID != "wi_codex" {
			t.Fatalf("FetchCandidateIssues() during Claude backoff = (%+v, %v), want Codex claim wi_codex", issues, err)
		}
		if claims != 1 {
			t.Fatalf("Hub claims during Claude backoff = %d, want 1", claims)
		}
		if probeCalls != 1 {
			t.Fatalf("probeCalls during Claude backoff = %d, want 1 (no re-probe before backoff elapses)", probeCalls)
		}

		beforeRecovery := len(published)
		time.Sleep(25 * time.Second)
		if err := scheduler.Heartbeat(t.Context()); err != nil {
			t.Fatalf("recovered Heartbeat() error = %v", err)
		}
		if probeCalls != 2 || len(published) <= beforeRecovery {
			t.Fatalf("after backoff recovery: probeCalls=%d published=%d (before=%d), want 2 probes and new heartbeat", probeCalls, len(published), beforeRecovery)
		}
		recovered := published[len(published)-1]
		if !recovered.BackendIsolation.Supports(isolation.Sandbox) || !recovered.BackendIsolation.Supports(isolation.NativeTrusted) || len(recovered.Problems) != 0 {
			t.Fatalf("recovered heartbeat did not restore both backends: %+v", recovered)
		}
	})
}
