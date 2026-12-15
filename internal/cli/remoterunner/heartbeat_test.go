package remoterunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/dispatch"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type scriptedHeartbeater struct {
	interval time.Duration
	results  []error
	calls    int
	cancel   context.CancelFunc
}

func (s *scriptedHeartbeater) HeartbeatInterval() time.Duration { return s.interval }

func (s *scriptedHeartbeater) Heartbeat(context.Context) error {
	idx := s.calls
	s.calls++
	if idx >= len(s.results) {
		s.cancel()
		return nil
	}
	err := s.results[idx]
	if idx == len(s.results)-1 {
		s.cancel()
	}
	return err
}

func TestRunHeartbeatsBacksOffWithJitterAndRecovers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	probeTimeout := errors.Join(orchestrator.ErrSchedulingUnavailable, context.DeadlineExceeded)
	source := &scriptedHeartbeater{
		interval: 30 * time.Second,
		results: []error{
			probeTimeout,
			probeTimeout,
			probeTimeout,
			probeTimeout,
			probeTimeout,
			probeTimeout,
			nil,
			nil,
		},
		cancel: cancel,
	}

	var delays []time.Duration
	var jitterCalls int
	jitter := func(maxOffset time.Duration) time.Duration {
		jitterCalls++
		if jitterCalls%2 == 0 {
			return maxOffset
		}
		return time.Second
	}
	wait := func(ctx context.Context, d time.Duration) bool {
		if ctx.Err() != nil {
			return false
		}
		delays = append(delays, d)
		return true
	}

	runHeartbeats(ctx, source, nil, jitter, wait, slog.New(slog.NewTextHandler(io.Discard, nil)))

	want := []time.Duration{
		29 * time.Second,
		30*time.Second - 30*time.Second/8,
		59 * time.Second,
		120*time.Second - 120*time.Second/8,
		239 * time.Second,
		300*time.Second - 300*time.Second/8,
		299 * time.Second,
		30*time.Second - 30*time.Second/10,
	}
	if !slices.Equal(delays, want) {
		t.Fatalf("delays = %v, want %v", delays, want)
	}
	if jitterCalls != len(want) {
		t.Fatalf("jitter sampled %d times, want %d", jitterCalls, len(want))
	}
}

type heartbeatRoundTrip func(*http.Request) (*http.Response, error)

func (f heartbeatRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunHeartbeatsRecoversIsolationProbeTimeoutWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_test"}
		file.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		type heartbeatBody struct {
			BackendIsolation isolation.Report     `json:"backend_isolation"`
			Problems         []runnerauth.Problem `json:"problems"`
		}
		type nativeCapabilities struct {
			Version        string   `json:"version"`
			ProtocolMajors []int    `json:"protocol_majors"`
			EventSchemas   []int    `json:"event_schema_versions"`
			Features       []string `json:"features"`
		}

		var mu sync.Mutex
		var published []heartbeatBody
		var publishedAt []time.Time
		recoveredCh := make(chan struct{})
		var recoveredOnce sync.Once
		transport := heartbeatRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{
					Version:        "test",
					ProtocolMajors: []int{2},
					EventSchemas:   []int{1},
					Features:       []string{"native_issues", "scoped_collaboration", "repository_policy"},
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_test"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_test", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				var body heartbeatBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode heartbeat body: %v", err)
				}
				mu.Lock()
				published = append(published, body)
				publishedAt = append(publishedAt, time.Now())
				mu.Unlock()
				if body.BackendIsolation.Supports(isolation.NativeTrusted) {
					recoveredOnce.Do(func() { close(recoveredCh) })
				}
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.NativeTrusted}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})

		client, err := api.New(api.Config{
			Now:          time.Now,
			URL:          file.HubURL,
			IdentityFile: path,
			HTTPClient:   &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var probeStarts []time.Time
		scheduler, err := dispatch.NewScheduler(client, dispatch.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"native": "prj_test"},
			Machine:           dispatch.Machine{ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			IsolationReport: func(probeCtx context.Context) (isolation.Report, []runnerauth.Problem) {
				probeStarts = append(probeStarts, time.Now())
				if len(probeStarts) <= 3 {
					<-probeCtx.Done()
					return isolation.Report{"example-project/codex": {}}, nil
				}
				timer := time.NewTimer(20 * time.Second)
				defer timer.Stop()
				select {
				case <-probeCtx.Done():
					return isolation.Report{"example-project/codex": {}}, nil
				case <-timer.C:
					return isolation.Report{"example-project/codex": {isolation.NativeTrusted}}, nil
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runHeartbeats(ctx, scheduler, nil, func(time.Duration) time.Duration { return 0 }, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-recoveredCh:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
		<-done

		if len(probeStarts) != 4 || len(published) <= len(probeStarts) {
			t.Fatalf("probeStarts=%d published=%d, want 4 probes with continuing liveness heartbeats during backoff", len(probeStarts), len(published))
		}
		const hubHeartbeatFreshnessLimit = 2 * time.Minute
		for i := 1; i < len(publishedAt); i++ {
			if gap := publishedAt[i].Sub(publishedAt[i-1]); gap >= hubHeartbeatFreshnessLimit {
				t.Fatalf("heartbeat gap %d->%d = %s, want < %s to preserve Hub heartbeat freshness", i, i+1, gap, hubHeartbeatFreshnessLimit)
			}
		}
		gap12 := probeStarts[1].Sub(probeStarts[0])
		gap23 := probeStarts[2].Sub(probeStarts[1])
		gap34 := probeStarts[3].Sub(probeStarts[2])
		if gap12 != 90*time.Second || gap23 != 120*time.Second || gap34 != 180*time.Second {
			t.Fatalf("probe retry gaps = (%s, %s, %s), want (1m30s, 2m0s, 3m0s)", gap12, gap23, gap34)
		}
		for i := range len(published) - 1 {
			if published[i].BackendIsolation.Supports(isolation.NativeTrusted) || len(published[i].Problems) == 0 {
				t.Fatalf("publish %d: incomplete probe advertised readiness: %+v", i+1, published[i])
			}
			if problems := api.IsolationProblems(published[i].BackendIsolation, isolation.NativeTrusted, nil); len(problems) == 0 {
				t.Fatalf("publish %d: unverified tier remained eligible", i+1)
			}
		}
		recovered := published[len(published)-1]
		if !recovered.BackendIsolation.Supports(isolation.NativeTrusted) || len(recovered.Problems) != 0 {
			t.Fatalf("attempt 4: slow probe did not restore readiness: %+v", recovered)
		}
		if problems := api.IsolationProblems(recovered.BackendIsolation, isolation.NativeTrusted, nil); len(problems) != 0 {
			t.Fatalf("attempt 4: recovered runner still refuses its tier: %+v", problems)
		}
	})
}

func TestRunHeartbeatsAllowsActiveClaimRenewalDuringProbeBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_test"}
		file.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		approved := policy.Descriptor{
			SourceRevision: strings.Repeat("a", 40),
			SourceDigest:   policy.Digest([]byte("source")),
			ConfigDigest:   policy.Digest([]byte("config")),
			Gates:          policy.Gates{Kind: "command", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("Plan Review")), AutomatedReview: "optional", MergeMethod: "squash"},
		}.WithID()
		type nativeCapabilities struct {
			Version        string   `json:"version"`
			ProtocolMajors []int    `json:"protocol_majors"`
			EventSchemas   []int    `json:"event_schema_versions"`
			Features       []string `json:"features"`
		}

		var mu sync.Mutex
		renewals := 0
		claims := 0
		type heartbeatBody struct {
			BackendIsolation isolation.Report     `json:"backend_isolation"`
			Problems         []runnerauth.Problem `json:"problems"`
		}
		var published []heartbeatBody
		transport := heartbeatRoundTrip(func(r *http.Request) (*http.Response, error) {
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
				mu.Lock()
				published = append(published, body)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing: runnerauth.Routing{
						DisplayName:   "Runner",
						State:         "active",
						CapacityLimit: 1,
						IsolationTier: isolation.NativeTrusted,
					}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/policy/observed"):
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/routing"):
				_ = json.NewEncoder(w).Encode(runnerauth.Runner{
					OrganizationID:   file.Identity.OrganizationID,
					Binding:          file.Identity.Binding,
					HostCapacity:     1,
					ReportedCapacity: 1,
					Routing: runnerauth.Routing{
						DisplayName:   "Runner",
						State:         "active",
						CapacityLimit: 1,
						IsolationTier: isolation.NativeTrusted,
					}.Normalized(),
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims"):
				mu.Lock()
				claims++
				claimNum := claims
				mu.Unlock()
				workItemID := tracker.NativeWorkItemID("wi_active")
				leaseID := tracker.LeaseID("lease_1")
				if claimNum > 1 {
					workItemID = tracker.NativeWorkItemID("wi_recovered")
					leaseID = tracker.LeaseID("lease_2")
				}
				_ = json.NewEncoder(w).Encode(tracker.NativeLease{
					ID:              leaseID,
					WorkItemID:      workItemID,
					PolicyID:        approved.ID,
					FencingToken:    tracker.FencingToken(claimNum),
					IsolationPolicy: &isolation.Policy{Tier: isolation.NativeTrusted},
					ServerTime:      now,
					ExpiresAt:       now.Add(5 * time.Minute),
				})
			case strings.HasSuffix(r.URL.Path, "/work-items/wi_active"), strings.HasSuffix(r.URL.Path, "/work-items/wi_recovered"):
				workItemID := tracker.NativeWorkItemID("wi_active")
				if strings.HasSuffix(r.URL.Path, "/work-items/wi_recovered") {
					workItemID = tracker.NativeWorkItemID("wi_recovered")
				}
				_ = json.NewEncoder(w).Encode(tracker.NativeRecovery{
					Issue: tracker.NativeIssue{
						NativeReference:    tracker.NativeReference{OrganizationID: "org_test", ProjectID: "prj_test", WorkItemID: workItemID, Number: 1957},
						Title:              "Active issue",
						State:              "In Progress",
						SchedulingEligible: new(true),
					},
					ContinuationEligible: new(true),
				})
			case strings.HasSuffix(r.URL.Path, "/renew"):
				mu.Lock()
				renewals++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(tracker.NativeLease{
					ID:           "lease_1",
					WorkItemID:   "wi_active",
					PolicyID:     approved.ID,
					FencingToken: 1,
					ServerTime:   now,
					RenewedAt:    now,
					ExpiresAt:    now.Add(5 * time.Minute),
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

		client, err := api.New(api.Config{
			Now:          time.Now,
			URL:          file.HubURL,
			IdentityFile: path,
			HTTPClient:   &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatal(err)
		}

		var probeMu sync.Mutex
		var probeStarts []time.Time
		expireCount := 0
		probeExpired := make(chan time.Time, 4)
		recovered := make(chan struct{}, 1)
		scheduler, err := dispatch.NewScheduler(client, dispatch.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"native": "prj_test"},
			Machine:           dispatch.Machine{ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			IsolationReport: func(probeCtx context.Context) (isolation.Report, []runnerauth.Problem) {
				probeMu.Lock()
				probeStarts = append(probeStarts, time.Now())
				remainingExpiries := expireCount
				if remainingExpiries > 0 {
					expireCount--
				}
				probeMu.Unlock()
				if remainingExpiries > 0 {
					<-probeCtx.Done()
					select {
					case probeExpired <- time.Now():
					default:
					}
					return isolation.Report{"example-project/codex": {isolation.NativeTrusted}, "example-project/claude": {}}, []runnerauth.Problem{{
						Code:        "backend_probe_failed",
						Subject:     "example-project/claude/sandbox",
						Check:       "claude sandbox verification",
						ErrorOutput: context.DeadlineExceeded.Error(),
						ReportedAt:  time.Now().UTC(),
					}}
				}
				select {
				case recovered <- struct{}{}:
				default:
				}
				return isolation.Report{
					"example-project/codex":  {isolation.NativeTrusted},
					"example-project/claude": {isolation.NativeTrusted},
				}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		issues, err := scheduler.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			ProjectID:      "native",
			Policy:         approved,
			AdmissionLimit: 1,
			WorkflowStates: []string{"Todo", "In Progress"},
		})
		if err != nil || len(issues) != 1 {
			t.Fatalf("FetchCandidateIssues() = (%d issues, %v), want 1 active claim", len(issues), err)
		}
		select {
		case <-recovered:
		default:
		}

		probeMu.Lock()
		expireCount = 2
		probeMu.Unlock()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			runHeartbeats(ctx, scheduler, nil, func(time.Duration) time.Duration { return 0 }, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		expiredAt1 := <-probeExpired
		synctest.Wait()
		time.Sleep(10 * time.Second)

		if _, err := scheduler.RenewClaim(ctx, issues[0].ID, time.Now()); err != nil {
			t.Fatalf("RenewClaim() during first probe backoff error = %v, want Hub renewal", err)
		}
		if _, err := scheduler.RenewClaimHeartbeat(ctx, issues[0].ID, time.Now()); err != nil {
			t.Fatalf("RenewClaimHeartbeat() during first probe backoff error = %v, want Hub renewal", err)
		}

		mu.Lock()
		gotRenewals := renewals
		firstBackoffPublish := published[len(published)-1]
		mu.Unlock()
		if gotRenewals != 2 {
			t.Fatalf("Hub renewals during first probe backoff = %d, want 2", gotRenewals)
		}
		codexReport := isolation.Report{"example-project/codex": firstBackoffPublish.BackendIsolation["example-project/codex"]}
		claudeReport := isolation.Report{"example-project/claude": firstBackoffPublish.BackendIsolation["example-project/claude"]}
		if !codexReport.Supports(isolation.NativeTrusted) {
			t.Fatalf("verified Codex capability lost during Claude backoff: %+v", firstBackoffPublish.BackendIsolation)
		}
		if claudeReport.Supports(isolation.NativeTrusted) || len(firstBackoffPublish.Problems) == 0 {
			t.Fatalf("unverified Claude capability advertised during backoff: %+v", firstBackoffPublish)
		}

		expiredAt2 := <-probeExpired
		synctest.Wait()
		time.Sleep(35 * time.Second)

		if _, err := scheduler.RenewClaimHeartbeat(ctx, issues[0].ID, time.Now()); err != nil {
			t.Fatalf("RenewClaimHeartbeat() during second probe backoff error = %v, want Hub renewal", err)
		}
		mu.Lock()
		secondBackoffPublish := published[len(published)-1]
		mu.Unlock()
		codexSecond := isolation.Report{"example-project/codex": secondBackoffPublish.BackendIsolation["example-project/codex"]}
		if !codexSecond.Supports(isolation.NativeTrusted) || len(secondBackoffPublish.Problems) == 0 {
			t.Fatalf("liveness heartbeat during second backoff lost verified Codex capability: %+v", secondBackoffPublish)
		}

		<-recovered
		synctest.Wait()
		if err := scheduler.CheckProjectPolicyWithSource(ctx, "native", "", approved, nil); err != nil {
			t.Fatalf("CheckProjectPolicyWithSource() after recovery error = %v", err)
		}
		recoveredIssues, err := scheduler.FetchCandidateIssues(ctx, orchestrator.SchedulingRequest{
			ProjectID:      "native",
			Policy:         approved,
			AdmissionLimit: 1,
			WorkflowStates: []string{"Todo", "In Progress"},
		})
		if err != nil || len(recoveredIssues) != 1 || recoveredIssues[0].ID != "wi_recovered" {
			t.Fatalf("FetchCandidateIssues() after recovery = (%+v, %v), want wi_recovered", recoveredIssues, err)
		}
		cancel()
		<-done

		mu.Lock()
		gotClaimsAfterRecovery := claims
		latestHeartbeat := published[len(published)-1]
		mu.Unlock()
		if gotClaimsAfterRecovery != 2 {
			t.Fatalf("Hub claims after recovery = %d, want 2", gotClaimsAfterRecovery)
		}
		if !latestHeartbeat.BackendIsolation.Supports(isolation.NativeTrusted) || len(latestHeartbeat.Problems) != 0 {
			t.Fatalf("recovered heartbeat did not restore isolation tier: %+v", latestHeartbeat)
		}

		probeMu.Lock()
		defer probeMu.Unlock()
		if len(probeStarts) != 4 {
			t.Fatalf("total probes = %d, want 4", len(probeStarts))
		}
		if retryWait1 := probeStarts[2].Sub(expiredAt1); retryWait1 != 30*time.Second {
			t.Fatalf("first retry probe waited %s after expiry, want 30s", retryWait1)
		}
		if retryWait2 := probeStarts[3].Sub(expiredAt2); retryWait2 != 60*time.Second {
			t.Fatalf("second retry probe waited %s after expiry, want 60s", retryWait2)
		}
	})
}

func TestRunHeartbeatsRecoversStalledProviderCatalogWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_alpha", "prj_beta"}
		file.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		type heartbeatBody struct {
			ProviderReports []providercapacity.Report `json:"provider_reports"`
			Problems        []runnerauth.Problem      `json:"problems"`
		}
		type nativeCapabilities struct {
			Version        string   `json:"version"`
			ProtocolMajors []int    `json:"protocol_majors"`
			EventSchemas   []int    `json:"event_schema_versions"`
			Features       []string `json:"features"`
		}

		var mu sync.Mutex
		published := map[string][]heartbeatBody{}
		publishedAt := map[string][]time.Time{}
		recoveredCh := make(chan struct{})
		var recoveredOnce sync.Once
		transport := heartbeatRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{
					Version:        "test",
					ProtocolMajors: []int{2},
					EventSchemas:   []int{1},
					Features:       []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeProviderCapacityCapability},
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_alpha"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_alpha", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_beta"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_beta", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				var body heartbeatBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode heartbeat body: %v", err)
				}
				project := "prj_alpha"
				if strings.Contains(r.URL.Path, "/projects/prj_beta/") {
					project = "prj_beta"
				}
				mu.Lock()
				published[project] = append(published[project], body)
				publishedAt[project] = append(publishedAt[project], time.Now())
				alphaRecovered := len(published["prj_alpha"]) > 0 && len(published["prj_alpha"][len(published["prj_alpha"])-1].ProviderReports) > 0
				betaRecovered := len(published["prj_beta"]) > 0 && len(published["prj_beta"][len(published["prj_beta"])-1].ProviderReports) > 0
				mu.Unlock()
				if alphaRecovered && betaRecovered {
					recoveredOnce.Do(func() { close(recoveredCh) })
				}
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.NativeTrusted}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})

		client, err := api.New(api.Config{
			Now:          time.Now,
			URL:          file.HubURL,
			IdentityFile: path,
			HTTPClient:   &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var probeStarts []time.Time
		scheduler, err := dispatch.NewScheduler(client, dispatch.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"alpha": "prj_alpha", "beta": "prj_beta"},
			Machine:           dispatch.Machine{BackendIsolation: isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}, ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			ProviderReports: func(probeCtx context.Context) ([]providercapacity.Report, error) {
				if _, ok := probeCtx.Deadline(); !ok {
					t.Errorf("provider catalog probe context missing lease-derived deadline")
				}
				probeStarts = append(probeStarts, time.Now())
				if len(probeStarts) <= 2 {
					<-probeCtx.Done()
					return nil, probeCtx.Err()
				}
				timer := time.NewTimer(10 * time.Second)
				defer timer.Stop()
				select {
				case <-probeCtx.Done():
					return nil, probeCtx.Err()
				case <-timer.C:
					return []providercapacity.Report{{
						Provider:     "openai",
						Backend:      "codex",
						AccountAlias: "local-runner",
						Models:       []string{"sol", "provider_default"},
						Availability: "available",
						ObservedAt:   time.Now().UTC(),
					}}, nil
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runHeartbeats(ctx, scheduler, nil, func(time.Duration) time.Duration { return 0 }, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-recoveredCh:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
		<-done

		if len(probeStarts) != 4 {
			t.Fatalf("probeStarts = %d, want 4 (2 stalled attempts shared across both projects + 2 recovery observations)", len(probeStarts))
		}
		gap12 := probeStarts[1].Sub(probeStarts[0])
		gap23 := probeStarts[2].Sub(probeStarts[1])
		if gap12 != 90*time.Second || gap23 != 120*time.Second {
			t.Fatalf("catalog probe retry gaps = (%s, %s), want (1m30s, 2m0s)", gap12, gap23)
		}

		const hubHeartbeatFreshnessLimit = 2 * time.Minute
		mu.Lock()
		defer mu.Unlock()
		for _, project := range []string{"prj_alpha", "prj_beta"} {
			bodies := published[project]
			times := publishedAt[project]
			if len(bodies) < 3 {
				t.Fatalf("project %s received %d heartbeats, want >= 3 (stalled attempts + recovery)", project, len(bodies))
			}
			for i := 1; i < len(times); i++ {
				if gap := times[i].Sub(times[i-1]); gap >= hubHeartbeatFreshnessLimit {
					t.Fatalf("project %s heartbeat gap %d->%d = %s, want < %s", project, i, i+1, gap, hubHeartbeatFreshnessLimit)
				}
			}
			for i, body := range bodies {
				for _, problem := range body.Problems {
					if problem.Code == "backend_probe_failed" {
						t.Fatalf("project %s heartbeat %d reported probe problem on transient catalog timeout: %+v", project, i+1, body.Problems)
					}
				}
			}
			latest := bodies[len(bodies)-1]
			if len(latest.ProviderReports) != 1 || latest.ProviderReports[0].Backend != "codex" || len(latest.Problems) != 0 {
				t.Fatalf("project %s recovered heartbeat = %+v, want codex report and no problems", project, latest)
			}
		}
	})
}

func TestRunHeartbeatsKeepsLivenessCurrentDuringSlowProbe(t *testing.T) {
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
		var mu sync.Mutex
		var published []heartbeatBody
		var publishedAt []time.Time
		completed := make(chan struct{})
		var completedOnce sync.Once

		transport := heartbeatRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(struct {
					Version        string   `json:"version"`
					ProtocolMajors []int    `json:"protocol_majors"`
					EventSchemas   []int    `json:"event_schema_versions"`
					Features       []string `json:"features"`
				}{
					Version:        "test",
					ProtocolMajors: []int{2},
					EventSchemas:   []int{1},
					Features:       []string{"native_issues", "scoped_collaboration", "repository_policy"},
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_test"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_test", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/heartbeat"):
				var body heartbeatBody
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode heartbeat body: %v", err)
				}
				mu.Lock()
				published = append(published, body)
				publishedAt = append(publishedAt, time.Now())
				claudeVerified := len(body.BackendIsolation["example-project/claude"]) > 0
				mu.Unlock()
				if claudeVerified {
					completedOnce.Do(func() { close(completed) })
				}
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.Sandbox}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})

		client, err := api.New(api.Config{
			Now:          time.Now,
			URL:          file.HubURL,
			IdentityFile: path,
			HTTPClient:   &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var probeCalls int
		var slowProbeDone time.Time
		scheduler, err := dispatch.NewScheduler(client, dispatch.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"native": "prj_test"},
			Machine:           dispatch.Machine{ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          90 * time.Minute,
			Now:               time.Now,
			IsolationReport: func(probeCtx context.Context) (isolation.Report, []runnerauth.Problem) {
				probeCalls++
				if probeCalls == 1 {
					return isolation.Report{
						"example-project/codex": {isolation.NativeTrusted, isolation.Sandbox},
					}, nil
				}
				timer := time.NewTimer(3 * time.Minute)
				defer timer.Stop()
				select {
				case <-probeCtx.Done():
					return isolation.Report{}, nil
				case <-timer.C:
					slowProbeDone = time.Now()
					return isolation.Report{
						"example-project/codex":  {isolation.NativeTrusted, isolation.Sandbox},
						"example-project/claude": {isolation.NativeTrusted, isolation.Sandbox},
					}, nil
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runHeartbeats(ctx, scheduler, nil, func(time.Duration) time.Duration { return 0 }, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-completed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
		<-done

		const hubHeartbeatFreshnessLimit = 2 * time.Minute
		mu.Lock()
		defer mu.Unlock()
		if len(published) < 4 {
			t.Fatalf("published heartbeats = %d, want >= 4 (initial healthy + in-flight keepalives + post-probe)", len(published))
		}
		for i := 1; i < len(publishedAt); i++ {
			if gap := publishedAt[i].Sub(publishedAt[i-1]); gap >= hubHeartbeatFreshnessLimit {
				t.Fatalf("heartbeat gap %d->%d = %s, want < %s", i, i+1, gap, hubHeartbeatFreshnessLimit)
			}
		}
		inFlightKeepalives := 0
		for i, body := range published {
			if publishedAt[i].Before(slowProbeDone) {
				if len(body.BackendIsolation["example-project/claude"]) > 0 {
					t.Fatalf("heartbeat %d advertised unverified claude capability before slow probe finished: %+v", i+1, body.BackendIsolation)
				}
				if i > 0 {
					inFlightKeepalives++
				}
			}
		}
		if inFlightKeepalives == 0 {
			t.Fatalf("expected in-flight keepalive heartbeats during 3m probe, got %d (total=%d)", inFlightKeepalives, len(published))
		}
		latest := published[len(published)-1]
		if len(latest.BackendIsolation["example-project/claude"]) == 0 || len(latest.BackendIsolation["example-project/codex"]) == 0 {
			t.Fatalf("final heartbeat missing verified capabilities: %+v", latest.BackendIsolation)
		}
	})
}

func TestRunHeartbeatsKeepsHealthyProjectFreshWhileOtherProjectAndProbeBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private", "identity.json")
		file, err := runnerauth.Initialize(path, "https://hub.test")
		if err != nil {
			t.Fatal(err)
		}
		file.Identity.OrganizationID = "org_test"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_a", "prj_b"}
		file.Identity.ExpiresAt = time.Now().Add(runnerauth.CredentialTTL)
		if err := runnerauth.Save(path, file); err != nil {
			t.Fatal(err)
		}

		type nativeCapabilities struct {
			Version        string   `json:"version"`
			ProtocolMajors []int    `json:"protocol_majors"`
			EventSchemas   []int    `json:"event_schema_versions"`
			Features       []string `json:"features"`
		}

		var mu sync.Mutex
		var attemptsA []time.Time
		var publishedB []time.Time
		doneCh := make(chan struct{})
		var doneOnce sync.Once
		transport := heartbeatRoundTrip(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/capabilities"):
				_ = json.NewEncoder(w).Encode(nativeCapabilities{
					Version:        "test",
					ProtocolMajors: []int{2},
					EventSchemas:   []int{1},
					Features:       []string{"native_issues", "scoped_collaboration", "repository_policy"},
				})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_a"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_a", Profile: "native"})
			case strings.HasSuffix(r.URL.Path, "/projects/prj_b"):
				_ = json.NewEncoder(w).Encode(tracker.NativeProject{ID: "prj_b", Profile: "native"})
			case strings.Contains(r.URL.Path, "/projects/prj_a/") && strings.HasSuffix(r.URL.Path, "/heartbeat"):
				mu.Lock()
				attemptsA = append(attemptsA, time.Now())
				enough := len(attemptsA) >= 5 && len(publishedB) >= 12
				mu.Unlock()
				if enough {
					doneOnce.Do(func() { close(doneCh) })
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"persistent project a rejection"}`))
			case strings.Contains(r.URL.Path, "/projects/prj_b/") && strings.HasSuffix(r.URL.Path, "/heartbeat"):
				mu.Lock()
				publishedB = append(publishedB, time.Now())
				enough := len(attemptsA) >= 5 && len(publishedB) >= 12
				mu.Unlock()
				if enough {
					doneOnce.Do(func() { close(doneCh) })
				}
				_ = json.NewEncoder(w).Encode(runnerauth.RoutingSnapshot{
					RunnerID: file.Identity.RunnerID,
					Revision: 1,
					Routing:  runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 1, IsolationTier: isolation.NativeTrusted}.Normalized(),
				})
			case strings.HasSuffix(r.URL.Path, "/claims"):
				_ = json.NewEncoder(w).Encode(tracker.Page[tracker.NativeLease]{})
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return w.Result(), nil
		})

		client, err := api.New(api.Config{
			Now:          time.Now,
			URL:          file.HubURL,
			IdentityFile: path,
			HTTPClient:   &http.Client{Transport: transport},
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		scheduler, err := dispatch.NewScheduler(client, dispatch.SchedulerConfig{
			OrganizationID:    "org_test",
			NativeProjects:    map[string]tracker.ProjectID{"project-a": "prj_a", "project-b": "prj_b"},
			Machine:           dispatch.Machine{ID: file.Identity.MachineID, Hostname: "host", DisplayName: "host", Capacity: 1, Version: "test"},
			HeartbeatInterval: 30 * time.Second,
			LeaseTTL:          time.Minute,
			Now:               time.Now,
			IsolationReport: func(probeCtx context.Context) (isolation.Report, []runnerauth.Problem) {
				<-probeCtx.Done()
				return isolation.Report{"example-project/codex": {}}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runHeartbeats(ctx, scheduler, nil, func(time.Duration) time.Duration { return 0 }, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()

		select {
		case <-doneCh:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		cancel()
		<-done

		mu.Lock()
		defer mu.Unlock()
		if len(attemptsA) < 5 {
			t.Fatalf("project-a attempts = %d, want >= 5", len(attemptsA))
		}
		if len(publishedB) <= len(attemptsA) {
			t.Fatalf("project-b heartbeats = %d, project-a attempts = %d; want project-b to keep refreshing during project-a backoff", len(publishedB), len(attemptsA))
		}
		totalSpanB := publishedB[len(publishedB)-1].Sub(publishedB[0])
		if totalSpanB <= 2*time.Minute {
			t.Fatalf("project-b observation span = %s, want > 2m", totalSpanB)
		}
		const hubHeartbeatFreshnessLimit = 2 * time.Minute
		for i := 1; i < len(publishedB); i++ {
			if gap := publishedB[i].Sub(publishedB[i-1]); gap >= hubHeartbeatFreshnessLimit {
				t.Fatalf("project-b heartbeat gap %d->%d = %s, want < %s while project-a backs off", i, i+1, gap, hubHeartbeatFreshnessLimit)
			}
		}
		n := len(attemptsA)
		gap1 := attemptsA[n-3].Sub(attemptsA[n-4])
		gap2 := attemptsA[n-2].Sub(attemptsA[n-3])
		gap3 := attemptsA[n-1].Sub(attemptsA[n-2])
		if gap2 <= gap1 || gap3 <= gap2 {
			t.Fatalf("project-a backoff retry gaps = (%s, %s, %s), want strictly growing backoff", gap1, gap2, gap3)
		}
	})
}
