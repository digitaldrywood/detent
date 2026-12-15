package runnerfleet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubclient/provider"
	"github.com/digitaldrywood/detent/internal/hubserver/changelanding"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/runneradvice"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type providerTestClock struct {
	mu    sync.Mutex
	value time.Time
}

func (c *providerTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}

func (c *providerTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = c.value.Add(d)
}

func (c *providerTestClock) Set(value time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = value
}

func marshalProviderJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertRunnerAdmissionFacts(t *testing.T, f hubfixture.Native, r hubfixture.Runner) runnerauth.Runner {
	t.Helper()
	full, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, r.Binding.RunnerID)
	if err != nil {
		t.Fatal(err)
	}
	now := f.Hub.Now()
	var snapshot runnerstore.RuntimeCapacitySnapshot
	var identity runnerstore.Identity
	var backend isolation.Report
	if err := f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		snapshot, err = reader.(runnerstore.RuntimeCapacityReader).RuntimeCapacitySnapshot(t.Context(), runnerstore.RuntimeCapacityQuery{ProjectID: f.Project.ID, RunnerID: r.Binding.RunnerID, At: now})
		if err != nil {
			return err
		}
		identity, err = reader.RunnerIdentity(t.Context(), r.Binding.RunnerID)
		if err != nil {
			return err
		}
		backend, err = reader.RunnerBackendIsolation(t.Context(), r.Binding.RunnerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runners := runnerfleet.RuntimeRunnersFromSnapshot(changelanding.LandingCapacityKey, snapshot, now)
	for _, runner := range runners {
		if runner.Scope != "organization" && !slices.Contains(runner.ProjectIDs, f.Project.ID) {
			t.Fatalf("admission snapshot exposed a runner without project access: %+v", runners)
		}
	}
	requested := slices.IndexFunc(runners, func(runner runnerauth.Runner) bool { return runner.RunnerID == r.Binding.RunnerID })
	if full.Scope != "organization" && !slices.Contains(full.ProjectIDs, f.Project.ID) {
		if requested >= 0 {
			t.Fatalf("admission snapshot exposed a runner without project access: %+v", runners)
		}
		return full
	}
	if requested != 0 {
		t.Fatalf("admission snapshot returned unexpected runners: %+v", runners)
	}
	admission := runners[0]
	if len(admission.Leases) != 0 {
		t.Fatal("dispatch read includes display lease details")
	}
	wantBackend := make(map[string][]string, len(backend))
	for name, tiers := range backend {
		for _, tier := range tiers {
			wantBackend[name] = append(wantBackend[name], string(tier))
		}
	}
	wantAvailability := runnerauth.Availability{Timezone: identity.Availability.Timezone, Windows: append([]string{}, identity.Availability.Windows...), HardDeadline: identity.Availability.HardDeadline}
	if len(identity.Availability.WindowSlots) > 0 {
		wantAvailability.WindowSlots = identity.Availability.WindowSlots
	}
	wantCapacityConfig := identity.CapacityConfig
	if wantCapacityConfig != nil {
		copied := *wantCapacityConfig
		copied.ObservedAt = copied.ObservedAt.UTC()
		wantCapacityConfig = &copied
	}
	if !reflect.DeepEqual(full.BackendIsolation, wantBackend) || !reflect.DeepEqual(full.CapacityConfig, wantCapacityConfig) || !reflect.DeepEqual(full.Availability, wantAvailability) || full.IsolationTier != identity.IsolationTier || full.MachineUse != identity.MachineUse || !slices.Equal(full.HostServices, identity.HostServices) || !maps.Equal(full.ProjectCapacityLimits, identity.ProjectCapacityLimits) || !maps.Equal(full.ProjectRankOverrides, identity.ProjectRanks) {
		t.Fatalf("routing dispatch configuration differs from typed authority: routing=%+v identity=%+v backend=%+v", full, identity, backend)
	}
	comparable := full
	comparable.Leases, comparable.Problems = nil, nil
	comparable.BackendIsolation, comparable.CapacityConfig, comparable.Update = nil, nil, nil
	comparable.HostDisplayName, comparable.HostRevision, comparable.OS, comparable.Architecture = "", 0, "", ""
	comparable.DisplayName, comparable.MachineUse, comparable.IsolationTier = "", "", ""
	comparable.HostServices, comparable.Availability = nil, runnerauth.Availability{}
	comparable.UpdateRequest, comparable.ProjectConfigurationCommand, comparable.CapacityRequest = nil, nil, nil
	comparable.ProjectRanks, comparable.ProjectRankOverrides = nil, nil
	if len(comparable.ProviderCapacity) == 0 {
		comparable.ProviderCapacity = nil
	}
	if len(admission.ProviderCapacity) == 0 {
		admission.ProviderCapacity = nil
	}
	if !bytes.Equal(marshalProviderJSON(t, comparable), marshalProviderJSON(t, admission)) {
		t.Fatalf("admission facts differ from full runner read: full=%+v admission=%+v", comparable, admission)
	}
	return admission
}

func TestProviderCapacityClaimObservations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*providercapacity.Report, *tracker.NativeClaim)
		want   int
		code   string
	}{
		{"available", func(*providercapacity.Report, *tracker.NativeClaim) {}, http.StatusOK, ""},
		{"multiple candidates retain selection", func(_ *providercapacity.Report, c *tracker.NativeClaim) {
			c.WorkItemID = ""
			missing := c.ProviderCandidates[0]
			missing.WorkItemID = "wi_missing"
			c.ProviderCandidates = append([]tracker.NativeCapacityCandidate{missing}, c.ProviderCandidates...)
		}, http.StatusOK, ""},
		{"unknown", func(r *providercapacity.Report, _ *tracker.NativeClaim) { r.Availability = "unknown" }, http.StatusOK, ""},
		{"default report without account limit", func(r *providercapacity.Report, _ *tracker.NativeClaim) {
			r.MaxConcurrent, r.Availability = 0, "unknown"
		}, http.StatusOK, ""},
		{"stale exhaustion", func(r *providercapacity.Report, _ *tracker.NativeClaim) {
			r.Availability = "exhausted"
			r.ObservedAt = r.ObservedAt.Add(-providercapacity.MaxAge)
		}, http.StatusOK, ""},
		{"future observation", func(r *providercapacity.Report, _ *tracker.NativeClaim) {
			r.Availability = "exhausted"
			r.ObservedAt = r.ObservedAt.Add(time.Second)
		}, http.StatusOK, ""},
		{"exhausted", func(r *providercapacity.Report, _ *tracker.NativeClaim) { r.Availability = "exhausted" }, http.StatusOK, ""},
		{"reset", func(r *providercapacity.Report, _ *tracker.NativeClaim) {
			r.Availability = "exhausted"
			r.ResetAt = r.ObservedAt
			r.ObservedAt = r.ObservedAt.Add(-time.Minute)
		}, http.StatusOK, ""},
		{"explicit model on same backend", func(_ *providercapacity.Report, c *tracker.NativeClaim) {
			c.ProviderCandidates[0].Requirement.Model = "expensive"
		}, http.StatusOK, ""},
		{"wrong backend", func(_ *providercapacity.Report, c *tracker.NativeClaim) {
			c.ProviderCandidates[0].Requirement.Backend = "other"
		}, http.StatusConflict, "provider_incompatible"},
		{"changed issue", func(_ *providercapacity.Report, c *tracker.NativeClaim) { c.ProviderCandidates[0].Revision++ }, http.StatusConflict, "provider_candidate_changed"},
		{"missing requirements", func(_ *providercapacity.Report, c *tracker.NativeClaim) { c.ProviderCandidates = nil }, http.StatusConflict, "provider_incompatible"},
		{"invalid requirements", func(_ *providercapacity.Report, c *tracker.NativeClaim) {
			c.ProviderCandidates[0].Requirement.Model = ""
		}, http.StatusUnprocessableEntity, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			clock := &providerTestClock{value: now}
			f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}), "", "provider")
			r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			r.Enroll(t)
			r.ReportCapacity(t)
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "work")
			report := hubfixture.CapacityReport(now)
			claim := hubfixture.ProviderClaim(r, issue, "work")
			test.change(&report, &claim)
			hubfixture.PublishCapacity(t, f, r, report)
			if report.MaxConcurrent == 0 {
				for range 6 {
					clock.Advance(30 * time.Second)
					now = clock.Now()
					report.ObservedAt = now
					config := runnerauth.CapacityConfig{Revision: strings.Repeat("a", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: now}
					response := f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{
						"backend_isolation": r.Redemption.BackendIsolation, "display_name": "runner", "capacity": 2, "version": "test", "provider_reports": []providercapacity.Report{report}, "capacity_configuration": config,
					})
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var view runnerauth.CapacityView
					response = f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/capacity?backend=codex", hubfixture.AdminToken, nil)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					hubfixture.Decode(t, response, &view)
					if view.Effective == nil || *view.Effective != 2 || view.Status != "applied" {
						t.Fatalf("refreshed default capacity=%+v", view)
					}
				}
			}
			assertRunnerAdmissionFacts(t, f, r)
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, test.want)
			if test.code != "" {
				var refusal hubapi.NativeError
				hubfixture.Decode(t, response, &refusal)
				if refusal.Code != test.code {
					t.Fatalf("refusal = %s, want %s", refusal.Code, test.code)
				}
			}
			var count int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM provider_reservations").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if test.want != http.StatusOK {
				if count != 0 {
					t.Fatal("failed claim retained reservation")
				}
				return
			}
			var lease tracker.NativeLease
			hubfixture.Decode(t, response, &lease)
			if lease.WorkItemID != issue.WorkItemID || count != 1 || lease.ProviderReservation == nil || lease.ProviderReservation.Model != claim.ProviderCandidates[0].Requirement.Model {
				t.Fatalf("lease = %+v", lease)
			}
			assertRunnerAdmissionFacts(t, f, r)
			response = f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var full runnerauth.Runner
			hubfixture.Decode(t, response, &full)
			if len(full.Leases) != 1 || full.Leases[0].ID != lease.ID || full.Leases[0].Title != issue.Title || full.Leases[0].Policy.ID != hubfixture.Policy().ID || full.Leases[0].ProviderReservation == nil || !reflect.DeepEqual(full.Leases[0].ProviderReservation, lease.ProviderReservation) {
				t.Fatalf("runner response lost lease enrichment: %+v", full.Leases)
			}
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var repeated tracker.NativeLease
			hubfixture.Decode(t, response, &repeated)
			if repeated.ID != lease.ID || repeated.ProviderReservation.Model != lease.ProviderReservation.Model {
				t.Fatal("idempotent claim changed reservation")
			}
			modelReplayClaim := claim
			modelReplayClaim.ProviderCandidates = slices.Clone(claim.ProviderCandidates)
			for i := range modelReplayClaim.ProviderCandidates {
				if modelReplayClaim.ProviderCandidates[i].WorkItemID == issue.WorkItemID {
					modelReplayClaim.ProviderCandidates[i].Requirement.Model = "different-model"
				}
			}
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, modelReplayClaim)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var modelRepeated tracker.NativeLease
			hubfixture.Decode(t, response, &modelRepeated)
			if modelRepeated.ID != lease.ID || modelRepeated.FencingToken != lease.FencingToken || modelRepeated.ProviderReservation == nil || modelRepeated.ProviderReservation.Backend != lease.ProviderReservation.Backend || modelRepeated.ProviderReservation.Report.AccountAlias != lease.ProviderReservation.Report.AccountAlias {
				t.Fatalf("model-changed replay changed lease or reservation: got=%+v want=%+v", modelRepeated, lease)
			}
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM provider_reservations").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("model-changed replay consumed %d slots, want 1", count)
			}
			clock.Advance(time.Second)
			raised := report
			raised.MaxConcurrent = 4
			raised.ObservedAt = clock.Now()
			raised.ResetAt = time.Time{}
			hubfixture.PublishCapacity(t, f, r, raised)
			response = f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var updated runnerauth.Runner
			hubfixture.Decode(t, response, &updated)
			if len(updated.ProviderCapacity) != 1 || updated.ProviderCapacity[0].MaxConcurrent != 4 {
				t.Fatalf("fleet routing retained stale reservation max_concurrent instead of fresh report limit: %+v", updated.ProviderCapacity)
			}
		})
	}
}

func TestProviderProjectBackendReservations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 16, 3, 0, 0, 0, time.UTC)
	hub := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})
	code := hubfixture.NewNative(t, hub, "", "code")
	otherCode := hubfixture.NewNative(t, hub, code.Project.OrganizationID, "other-code")
	design := hubfixture.NewNative(t, hub, code.Project.OrganizationID, "design")
	r := hubfixture.PrepareRunnerForScope(t, code, "organization", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.Redemption.Capacity = 3
	r.Enroll(t)
	r.ReportCapacity(t)
	reports := []providercapacity.Report{
		{Provider: "openai", Backend: "codex-code", AccountAlias: "runner", Models: []string{"sol", "code-model", "astra", "other-code-model", "provider_default"}, Availability: "unknown", ObservedAt: now},
		{Provider: "anthropic", Backend: "claude", AccountAlias: "runner", Models: []string{"opus", "design-model", "provider_default"}, Availability: "unknown", ObservedAt: now},
	}
	hubfixture.PublishCapacity(t, code, r, reports...)
	for _, test := range []struct {
		fixture        hubfixture.Native
		backend, model string
	}{{code, "codex-code", "sol"}, {otherCode, "codex-code", "astra"}, {design, "claude", "opus"}} {
		t.Run(test.model, func(t *testing.T) {
			f := test.fixture
			hubfixture.ApprovePolicy(t, hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "work")
			claim := hubfixture.ProviderClaim(r, issue, test.model)
			claim.ProviderCandidates[0].Requirement.Backend = test.backend
			claim.ProviderCandidates[0].Requirement.Model = test.model
			response := hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			hubfixture.Decode(t, response, &lease)
			if lease.WorkItemID != issue.WorkItemID || lease.ProviderReservation == nil || lease.ProviderReservation.Backend != test.backend || lease.ProviderReservation.Model != test.model || lease.ProviderReservation.Report.Backend != test.backend || lease.ProviderReservation.Report.AccountAlias != "runner" || lease.ProviderReservation.Report.Availability != "unknown" {
				t.Fatalf("project reservation=%+v", lease)
			}
			assertRunnerAdmissionFacts(t, f, r)
		})
	}
	response := hub.Request(t, http.MethodGet, r.IdentityPath()+"/capacity", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var capacity runneradvice.CapacityRead
	hubfixture.Decode(t, response, &capacity)
	if len(capacity.ProviderCapacity) != 2 {
		t.Fatalf("capacity=%+v", capacity)
	}
	for _, view := range capacity.ProviderCapacity {
		wantUsed := 1
		if view.Backend == "codex-code" {
			wantUsed = 2
		}
		if view.Used != wantUsed || view.State != "unknown" || view.Reason == "" {
			t.Fatalf("project capacity observation=%+v", view)
		}
	}
}

func TestProviderSharedCapacityConcurrentRecovery(t *testing.T) {
	t.Parallel()
	for _, sharing := range []string{"declared", "subscription weekly exhausted", "subscription stale quota", "subscription unknown quota", "unknown", "same local alias", "mixed", "mixed reversed"} {
		t.Run(sharing, func(t *testing.T) {
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			clock := &providerTestClock{value: now}
			cfg := hubfixture.Config{Clock: clock.Now}
			f := hubfixture.NewNative(t, hubfixture.Open(t, cfg), "", "shared-provider")
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			runners := make([]hubfixture.Runner, 2)
			for i := range runners {
				runners[i] = hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
				runners[i].Enroll(t)
				runners[i].ReportCapacity(t)
				report := hubfixture.CapacityReport(now)
				report.AccountAlias = fmt.Sprintf("local-%d", i)
				if strings.HasPrefix(sharing, "subscription") {
					used := 100.0
					report.Billing = "subscription"
					report.Availability = "exhausted"
					report.UsageWindows = []providercapacity.UsageWindow{{Kind: "weekly", PercentUsed: &used, ObservedAt: now, ResetAt: now.Add(7 * 24 * time.Hour)}}
					if sharing == "subscription stale quota" {
						report.ObservedAt = now.Add(-providercapacity.MaxAge)
					}
					if sharing == "subscription unknown quota" {
						report.Availability = "unknown"
						report.UsageWindows = nil
					}
				}
				if sharing == "same local alias" {
					report.AccountAlias = "local"
				}
				if sharing == "unknown" || sharing == "same local alias" || sharing == "mixed" && i == 1 || sharing == "mixed reversed" && i == 0 {
					report.SharedAccountAlias = ""
				}
				hubfixture.PublishCapacity(t, f, runners[i], report)
			}
			type result struct {
				status, runner int
				lease          tracker.NativeLease
			}
			outcomes := make(chan result, 8)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 8 {
				issue := f.Create(t, fmt.Sprintf("work-%d", i))
				wg.Go(func() {
					<-start
					response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runners[i%2].Redemption.Credential, hubfixture.ProviderClaim(runners[i%2], issue, fmt.Sprintf("session-%d", i)))
					outcome := result{status: response.Code, runner: i % 2}
					if response.Code == http.StatusOK {
						hubfixture.Decode(t, response, &outcome.lease)
					}
					outcomes <- outcome
				})
			}
			close(start)
			wg.Wait()
			close(outcomes)
			var winner result
			count := 0
			for outcome := range outcomes {
				if outcome.status == http.StatusOK {
					count++
					winner = outcome
				} else if outcome.status != http.StatusConflict {
					t.Fatalf("status = %d", outcome.status)
				}
			}
			want := 2
			if sharing == "declared" || strings.HasPrefix(sharing, "subscription") {
				want = 1
			}
			if count != want {
				t.Fatalf("concurrent reservations = %d, want %d", count, want)
			}
			if err := f.Hub.Service.Close(); err != nil {
				t.Fatal(err)
			}
			f.Hub = f.Hub.Reopen(t)
			response := f.Hub.Request(t, http.MethodGet, runners[0].OrgBase+"/runners", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var fleet []runnerauth.Runner
			hubfixture.Decode(t, response, &fleet)
			for _, r := range fleet {
				if len(r.ProviderCapacity) != 1 || r.ProviderCapacity[0].Used != 1 {
					t.Fatalf("restart capacity = %+v", r.ProviderCapacity)
				}
			}
			blockedIssue := f.Create(t, "blocked")
			claim := hubfixture.ProviderClaim(runners[1-winner.runner], blockedIssue, "blocked")
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runners[1-winner.runner].Redemption.Credential, claim), http.StatusConflict)
			clock.Advance(90 * time.Second)
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runners[1-winner.runner].Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var successor tracker.NativeLease
			hubfixture.Decode(t, response, &successor)
			if successor.FencingToken <= winner.lease.FencingToken {
				t.Fatal("recovery reused fencing token")
			}
			path := f.Base + "/leases/" + string(winner.lease.ID) + "/release"
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, runners[winner.runner].Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: winner.lease.FencingToken, Reason: "released"}), http.StatusConflict)
			path = f.Base + "/leases/" + string(successor.ID) + "/release"
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, runners[1-winner.runner].Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: successor.FencingToken, Reason: "cancelled"}), http.StatusNoContent)
			claim.SessionID = "after-cancel"
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", runners[1-winner.runner].Redemption.Credential, claim), http.StatusOK)
		})
	}
}

func TestProviderPoolIsolation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, provider, shared, authority, availability, leaseEnd               string
		otherOrganization, stale, offline, reserve, unbounded, currentUnbounded bool
		currentLocal, sameAlias, sameRunner, missingOwner                       bool
		used, bound, finalBound                                                 int
		state                                                                   string
	}{
		{name: "same pool", reserve: true, used: 1, bound: 2, state: "available"},
		{name: "local report does not affect explicit account", unbounded: true, shared: "unknown", reserve: true, availability: "unknown", bound: 4, state: "available"},
		{name: "explicit unbounded account ignores local cap", currentUnbounded: true, shared: "unknown", reserve: true, bound: 0, state: "unknown"},
		{name: "default reports use runner limits", currentUnbounded: true, unbounded: true, shared: "unknown", reserve: true, bound: 0, state: "unknown"},
		{name: "explicit independent account", shared: "independent", reserve: true, bound: 4, state: "available"},
		{name: "local sharing stays independent", shared: "unknown", reserve: true, bound: 4, state: "available"},
		{name: "same local alias on different runners", currentLocal: true, sameAlias: true, shared: "unknown", reserve: true, bound: 4, state: "available"},
		{name: "local account ignores explicit exhaustion", currentLocal: true, sameAlias: true, availability: "exhausted", reserve: true, bound: 4, state: "available"},
		{name: "explicit account ignores local exhaustion", shared: "unknown", availability: "exhausted", reserve: true, bound: 4, state: "available"},
		{name: "local account retains own reservations", currentLocal: true, sameAlias: true, sameRunner: true, shared: "unknown", reserve: true, used: 1, bound: 2, state: "available"},
		{name: "ownerless local reservation is not global", currentLocal: true, sameAlias: true, shared: "unknown", missingOwner: true, reserve: true, bound: 4, state: "available"},
		{name: "other provider", provider: "anthropic", reserve: true, bound: 4, state: "available"},
		{name: "other organization", otherOrganization: true, reserve: true, bound: 4, state: "available"},
		{name: "valid lower report", bound: 2, state: "available"},
		{name: "valid offline authority", offline: true, bound: 2, state: "available"},
		{name: "valid exhaustion", availability: "exhausted", bound: 2, state: "exhausted"},
		{name: "valid unknown", availability: "unknown", bound: 2, state: "unknown"},
		{name: "valid stale report", stale: true, availability: "exhausted", bound: 2, state: "unknown"},
		{name: "expired historical report", authority: "expired", stale: true, offline: true, bound: 4, state: "available"},
		{name: "expired exhaustion", authority: "expired", availability: "exhausted", bound: 4, state: "available"},
		{name: "revoked exhaustion", authority: "revoked", availability: "exhausted", bound: 4, state: "available"},
		{name: "future authority", authority: "future", bound: 4, state: "available"},
		{name: "invalid expiry", authority: "invalid", bound: 4, state: "available"},
		{name: "missing expiry is non-expiring authority", authority: "missing", bound: 2, state: "available"},
		{name: "same alias on another owner does not supersede pinned shared bound", sameAlias: true, authority: "expired", reserve: true, leaseEnd: "expiry", used: 1, bound: 2, finalBound: 4, state: "available"},
		{name: "expired pinned lease until expiry", authority: "expired", reserve: true, leaseEnd: "expiry", used: 1, bound: 2, finalBound: 4, state: "available"},
		{name: "revoked pinned lease until expiry", authority: "revoked", reserve: true, leaseEnd: "expiry", used: 1, bound: 2, finalBound: 4, state: "available"},
		{name: "fresh report supersedes pinned lease bound before release", authority: "expired", reserve: true, leaseEnd: "release", used: 1, bound: 4, finalBound: 4, state: "available"},
		{name: "draining authority and lease", authority: "draining", reserve: true, leaseEnd: "release", used: 1, bound: 2, finalBound: 2, state: "available"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
			clock := &providerTestClock{value: now}
			f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}), "", "provider-authority")
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			current := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			current.Enroll(t)
			current.ReportCapacity(t)
			otherFixture := f
			if test.otherOrganization {
				otherFixture = hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID+"_second", "other-provider")
			}
			otherRunner := hubfixture.PrepareRunner(t, otherFixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			otherRunner.Enroll(t)
			otherRunner.ReportCapacity(t)
			report := hubfixture.CapacityReport(now)
			report.MaxConcurrent = 4
			if test.currentLocal {
				report.SharedAccountAlias = ""
			}
			if test.sameRunner {
				otherRunner = current
			}
			if test.currentUnbounded {
				report.MaxConcurrent, report.Availability = 0, "unknown"
			}
			if test.leaseEnd == "release" {
				report.MaxConcurrent = 2
			}
			hubfixture.PublishCapacity(t, f, current, report)
			other := hubfixture.CapacityReport(now)
			other.AccountAlias, other.MaxConcurrent = "older-runner", 2
			if test.sameAlias {
				other.AccountAlias = report.AccountAlias
			}
			if test.unbounded {
				other.MaxConcurrent = 0
			}
			if test.stale {
				other.ObservedAt = now.Add(-48 * time.Hour)
			}
			if test.provider != "" {
				other.Provider = test.provider
			}
			if test.shared != "" {
				other.SharedAccountAlias = test.shared
				if test.shared == "unknown" {
					other.SharedAccountAlias = ""
				}
			}
			hubfixture.PublishCapacity(t, otherFixture, otherRunner, other)
			var lease tracker.NativeLease
			if test.reserve {
				owner := otherRunner
				if test.leaseEnd == "release" {
					owner = current
				}
				issue := owner.Create(t, "reserved")
				response := f.Hub.Request(t, http.MethodPost, owner.Base+"/claims", owner.Redemption.Credential, hubfixture.ProviderClaim(owner, issue, "reserved"))
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &lease)
				if test.missingOwner {
					if _, err := f.Hub.Admin.ExecContext(t.Context(), "DELETE FROM runner_lease_assignments WHERE lease_id=$1", lease.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.leaseEnd == "release" {
				report.MaxConcurrent = 4
				hubfixture.PublishCapacity(t, f, current, report)
			}
			if test.availability != "" {
				other.Availability = test.availability
			}
			hubfixture.PublishCapacity(t, otherFixture, otherRunner, other)
			if test.offline {
				if _, err := f.Hub.Admin.ExecContext(t.Context(), "UPDATE runner_identities SET last_heartbeat_at = $1 WHERE runner_id= $2", now.Add(-48*time.Hour), otherRunner.Binding.RunnerID); err != nil {
					t.Fatal(err)
				}
			}
			var statement string
			switch test.authority {
			case "expired":
				statement = "UPDATE api_tokens SET expires_at = $1 WHERE id = $2"
			case "future":
				statement = "UPDATE api_tokens SET created_at = $1 WHERE id = $2"
			case "invalid":
				statement = "UPDATE api_tokens SET expires_at = 'invalid' WHERE id = $1"
			case "missing":
				statement = "UPDATE api_tokens SET expires_at = NULL WHERE id = $1"
			case "revoked":
				statement = "UPDATE api_tokens SET revoked_at = $1 WHERE id = $2"
			case "draining":
				if _, err := f.Hub.Admin.ExecContext(t.Context(), "UPDATE runner_identities SET state = 'draining' WHERE runner_id= $1", otherRunner.Binding.RunnerID); err != nil {
					t.Fatal(err)
				}
			}
			if statement != "" {
				args := []any{otherRunner.Binding.RunnerID}
				switch test.authority {
				case "expired", "revoked":
					args = []any{now, otherRunner.Binding.RunnerID}
				case "future":
					args = []any{now.Add(time.Second), otherRunner.Binding.RunnerID}
				}
				_, mutationErr := f.Hub.Admin.ExecContext(t.Context(), statement, args...)
				if test.authority == "invalid" {
					var pgError *pgconn.PgError
					if !errors.As(mutationErr, &pgError) || pgError.Code != "22007" {
						t.Fatalf("malformed typed expiry error=%v", mutationErr)
					}
					test.bound = other.MaxConcurrent
				} else if mutationErr != nil {
					t.Fatal(mutationErr)
				}
			}
			capacity, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, current.Binding.RunnerID)
			if err != nil || len(capacity.ProviderCapacity) != 1 {
				t.Fatalf("provider routing=%+v error=%v", capacity, err)
			}
			view := capacity.ProviderCapacity[0]
			if view.Used != test.used || view.MaxConcurrent != test.bound || view.State != test.state {
				t.Fatalf("view = %+v, %v; want used=%d bound=%d state=%s", view, err, test.used, test.bound, test.state)
			}
			if test.leaseEnd != "" {
				if test.leaseEnd == "release" {
					path := f.Base + "/leases/" + string(lease.ID) + "/release"
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, current.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
				} else {
					clock.Set(lease.ExpiresAt)
				}
				capacity, err = readRunnerRouting(t, f.Hub, f.Project.OrganizationID, current.Binding.RunnerID)
				if err != nil || len(capacity.ProviderCapacity) != 1 {
					t.Fatalf("ended provider routing=%+v error=%v", capacity, err)
				}
				view = capacity.ProviderCapacity[0]
				if view.Used != 0 || view.MaxConcurrent != test.finalBound {
					t.Fatalf("ended lease view = %+v, %v; want used=0 bound=%d", view, err, test.finalBound)
				}
			}
			stored, err := []providercapacity.Report(nil), error(nil)
			err = f.Hub.Config.TenantRepository.ReadTenant(t.Context(), otherFixture.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
				var readErr error
				stored, readErr = reader.RunnerProviderReports(t.Context(), otherRunner.Binding.RunnerID)
				return readErr
			})
			expectedReport := other
			if expectedReport.Billing == "" {
				expectedReport.Billing = "unknown"
			}
			if err != nil || len(stored) != 1 || !bytes.Equal(marshalProviderJSON(t, stored[0]), marshalProviderJSON(t, expectedReport)) {
				t.Fatalf("historical report changed: %+v, %v", stored, err)
			}
		})
	}
}

func TestProviderUsageHeartbeatRoundTrip(t *testing.T) {
	t.Parallel()
	clock := &providerTestClock{value: time.Date(2026, 10, 15, 15, 0, 0, 0, time.UTC)}
	f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}), "", "usage")
	var organizationBase string
	for index, backend := range []string{"claude", "codex"} {
		t.Run(backend, func(t *testing.T) {
			r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.Enroll(t)
			organizationBase = r.OrgBase
			now := clock.Now()
			report := hubfixture.CapacityReport(now)
			report.Backend = backend
			report.Billing = []string{"subscription", "api_key"}[index]
			report.AccountLabel = []string{"claude-operator@example.com", "codex-operator@example.com"}[index]
			report.AccountState = "signed_in"
			percent := []float64{85, 40}[index]
			report.UsageWindows = []providercapacity.UsageWindow{{Kind: "five_hour", PercentUsed: &percent, ObservedAt: now.Add(-30 * time.Second), ResetAt: now.Add(time.Hour)}, {Kind: "weekly"}}
			hubfixture.PublishCapacity(t, f, r, report)
			check := func(want []providercapacity.UsageWindow, wantLabel, wantState string) {
				t.Helper()
				stored, err := readRunnerRouting(t, f.Hub, f.Project.OrganizationID, r.Binding.RunnerID)
				if err != nil || len(stored.ProviderCapacity) != 1 || !slices.EqualFunc(stored.ProviderCapacity[0].UsageWindows, want, func(a, b providercapacity.UsageWindow) bool { return reflect.DeepEqual(a, b) }) || stored.ProviderCapacity[0].Billing != report.BillingBasis() || stored.ProviderCapacity[0].AccountLabel != wantLabel || stored.ProviderCapacity[0].AccountState != wantState {
					t.Fatalf("runner = %+v, err = %v, want windows = %+v label = %q state = %q", stored.ProviderCapacity, err, want, wantLabel, wantState)
				}
				reports, err := []providercapacity.Report(nil), error(nil)
				err = f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					var readErr error
					reports, readErr = reader.RunnerProviderReports(t.Context(), r.Binding.RunnerID)
					return readErr
				})
				if err != nil || len(reports) != 1 || !slices.EqualFunc(reports[0].UsageWindows, want, func(a, b providercapacity.UsageWindow) bool { return reflect.DeepEqual(a, b) }) || reports[0].Billing != stored.ProviderCapacity[0].Billing || reports[0].AccountLabel != wantLabel || reports[0].AccountState != wantState {
					t.Fatalf("typed provider rows lost usage, billing or account: %+v, %v", reports, err)
				}
			}
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			response := f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/capacity", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var capacity runneradvice.CapacityRead
			hubfixture.Decode(t, response, &capacity)
			if len(capacity.ProviderCapacity) != 1 || !reflect.DeepEqual(capacity.ProviderCapacity[0].UsageWindows, report.UsageWindows) || capacity.ProviderCapacity[0].Billing != report.Billing || capacity.ProviderCapacity[0].AccountLabel != report.AccountLabel || capacity.ProviderCapacity[0].AccountState != report.AccountState {
				t.Fatalf("capacity API = %+v", capacity)
			}
			report.ObservedAt = now.Add(time.Second)
			clock.Advance(time.Second)
			hubfixture.PublishCapacity(t, f, r, report)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			malformed := report
			malformed.Billing = "invalid"
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{"backend_isolation": r.Redemption.BackendIsolation, "display_name": "runner", "capacity": 8, "version": "test", "provider_reports": []providercapacity.Report{malformed}})
			hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			malformed = report
			malformed.UsageWindows = []providercapacity.UsageWindow{{Kind: "private-account@example.com"}}
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{"backend_isolation": r.Redemption.BackendIsolation, "display_name": "runner", "capacity": 8, "version": "test", "provider_reports": []providercapacity.Report{malformed}})
			hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			malformed = report
			malformed.AccountState = "signed_out"
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{"backend_isolation": r.Redemption.BackendIsolation, "display_name": "runner", "capacity": 8, "version": "test", "provider_reports": []providercapacity.Report{malformed}})
			hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			signedOut := report
			signedOut.AccountLabel = ""
			signedOut.AccountState = "signed_out"
			signedOut.UsageWindows = nil
			hubfixture.PublishCapacity(t, f, r, signedOut)
			check([]providercapacity.UsageWindow{}, "", "signed_out")
			savedBilling := report.Billing
			report.Billing = ""
			hubfixture.PublishCapacity(t, f, r, report)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
			report.Billing = savedBilling
			hubfixture.PublishCapacity(t, f, r, report)
			check(report.UsageWindows, report.AccountLabel, report.AccountState)
		})
	}
	response := f.Hub.Request(t, http.MethodGet, organizationBase+"/runners", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var fleet []runnerauth.Runner
	hubfixture.Decode(t, response, &fleet)
	if len(fleet) != 2 {
		t.Fatalf("API runners = %d, want 2", len(fleet))
	}
	for _, r := range fleet {
		if len(r.ProviderCapacity) != 1 || len(r.ProviderCapacity[0].UsageWindows) != 2 || r.ProviderCapacity[0].UsageWindows[0].PercentUsed == nil {
			t.Fatalf("API capacity = %+v", r.ProviderCapacity)
		}
		want := 85.0
		if r.ProviderCapacity[0].Backend == "codex" {
			want = 40
		}
		wantBilling := "subscription"
		wantLabel := "claude-operator@example.com"
		if r.ProviderCapacity[0].Backend == "codex" {
			wantBilling = "api_key"
			wantLabel = "codex-operator@example.com"
		}
		if r.ProviderCapacity[0].Billing != wantBilling {
			t.Fatalf("API billing = %q, want %q", r.ProviderCapacity[0].Billing, wantBilling)
		}
		if r.ProviderCapacity[0].AccountLabel != wantLabel || r.ProviderCapacity[0].AccountState != "signed_in" {
			t.Fatalf("API account = (%q, %q), want (%q, signed_in)", r.ProviderCapacity[0].AccountLabel, r.ProviderCapacity[0].AccountState, wantLabel)
		}
		if *r.ProviderCapacity[0].UsageWindows[0].PercentUsed != want {
			t.Fatalf("API usage = %+v, want %v", r.ProviderCapacity, want)
		}
	}
	runners, err := f.Hub.Admin.QueryContext(t.Context(), `SELECT runner_id, count(*) FROM runner_provider_usage_windows GROUP BY runner_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer runners.Close()
	count := 0
	for runners.Next() {
		var id string
		var windows int
		if err := runners.Scan(&id, &windows); err != nil {
			t.Fatal(err)
		}
		if windows != 2 {
			t.Fatalf("runner %s has %d windows", id, windows)
		}
		count++
	}
	if err := runners.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("stored runners = %d, want 2", count)
	}
}

func TestProviderCapacityReportDisappearance(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"empty", "omitted"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
			clock := &providerTestClock{value: now}
			f := hubfixture.NewNative(t, hubfixture.Open(t, hubfixture.Config{Clock: clock.Now}), "", "provider")
			r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			r.Enroll(t)
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "work")
			hubfixture.PublishCapacity(t, f, r, hubfixture.CapacityReport(now))
			payload := map[string]any{"backend_isolation": r.Redemption.BackendIsolation, "display_name": "runner", "capacity": 8, "version": "test"}
			if state == "empty" {
				payload["provider_reports"] = []providercapacity.Report{}
			}
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, payload)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			reports, err := []providercapacity.Report(nil), error(nil)
			err = f.Hub.Config.TenantRepository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
				var readErr error
				reports, readErr = reader.RunnerProviderReports(t.Context(), r.Binding.RunnerID)
				return readErr
			})
			if state == "omitted" {
				if err != nil || len(reports) != 1 || !reports[0].ObservedAt.Equal(hubfixture.CapacityReport(now).ObservedAt) {
					t.Fatalf("omitted provider reports must stay unchanged without renewing their observation: %+v, err=%v", reports, err)
				}
				clock.Advance(providercapacity.MaxAge)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, payload), http.StatusOK)
			} else if err != nil || len(reports) != 0 {
				t.Fatalf("reports after disappearance=%+v, err=%v", reports, err)
			}
			claim := hubfixture.ProviderClaim(r, issue, "empty")
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, http.StatusConflict)
			claim.ProviderCandidates = nil
			claim.Capabilities = append(claim.Capabilities, tracker.NativeProviderCapacityCapability)
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, http.StatusConflict)
		})
	}
}

func TestProviderPhaseSwapIsTenantScoped(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	hub := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})
	first := hubfixture.NewNative(t, hub, "", "planning")
	second := hubfixture.NewNative(t, hub, first.Project.OrganizationID+"_second", "planning")
	pinned := hubfixture.Policy()
	pinned.Gates.PlanEnabled = true
	pinned.Gates.PlanReview = "automated"
	pinned.Gates.SecurityAudit = true
	pinned = pinned.WithID()
	plan := providercapacity.Requirement{Role: "plan", Backend: "planner", Model: "test-model"}
	code := providercapacity.Requirement{Role: "code", Backend: "codex", Model: "test-model"}
	type owner struct {
		runner   hubfixture.Runner
		lease    tracker.NativeLease
		sequence int64
	}
	claim := func(f hubfixture.Native, requirement providercapacity.Requirement, session string) owner {
		t.Helper()
		r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		r.Enroll(t)
		r.ReportCapacity(t)
		report := hubfixture.CapacityReport(now)
		planner := report
		planner.Backend, planner.AccountAlias, planner.SharedAccountAlias = "planner", "planning", "planning"
		hubfixture.PublishCapacity(t, f, r, report, planner)
		issue := f.Create(t, session)
		request := hubfixture.ProviderClaim(r, issue, session)
		request.PolicyID = pinned.ID
		request.ProviderCandidates[0].Requirement = requirement
		response := hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, request)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		hubfixture.Decode(t, response, &lease)
		if lease.ProviderReservation == nil || lease.ProviderReservation.Requirement != requirement {
			t.Fatalf("wrong starting permit: %+v", lease.ProviderReservation)
		}
		event := hubfixture.StartedEvent(lease)
		event.Data.Identity = &tracker.NativeExecutionIdentity{Role: requirement.Role, Backend: requirement.Backend, Model: requirement.Model}
		path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
		if requirement == plan {
			event.Data.Identity = new(tracker.WorkerBootstrapIdentity())
			event.Worker = &tracker.NativeAttemptWorker{PID: 101, PGID: 101, StartedAt: now, StartKey: "planner-bootstrap"}
			event.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "planning", HeartbeatAt: now, WorkerLaunch: &tracker.NativeWorkerLaunch{
				Bootstrap: true, PID: 101, ProcessStart: now, ExecutionVersion: "example", ExecutionCommit: strings.Repeat("a", 40),
				ExecutionSHA256: strings.Repeat("b", 64), ControlVersion: "example", PolicyID: pinned.ID, Protocol: 1, SelectedAt: now,
			}}
		}
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
		if event.Worker != nil {
			event.Worker = nil
			event.Type, event.IdempotencyKey = "run.observed", "bind_phased_worker"
			event.Data.Sequence++
			event.Data.Runtime.WorkerLaunch.Bootstrap = false
			event.Data.Identity = &tracker.NativeExecutionIdentity{Role: code.Role, Backend: code.Backend, Model: code.Model}
			hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
		}
		return owner{runner: r, lease: lease, sequence: event.Data.Sequence}
	}
	for _, f := range []hubfixture.Native{first, second} {
		hubfixture.ApprovePolicy(t, hub, f.Base+"/policy", pinned)
	}
	local := claim(first, plan, "local-plan")
	other := claim(second, code, "other-code")
	swap := func(f hubfixture.Native, lease tracker.NativeLease, requester hubfixture.Runner, from, to providercapacity.Requirement, sequence int64) *httptest.ResponseRecorder {
		t.Helper()
		return hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", requester.Redemption.Credential,
			tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90,
				ProviderPhase: &tracker.NativeProviderPhaseMutation{Expected: from, Requirement: to, Sequence: sequence}})
	}
	if refused := swap(second, other.lease, local.runner, code, plan, other.sequence); refused.Code < 400 {
		t.Fatal("runner from another tenant changed the permit")
	}
	response := swap(first, local.lease, local.runner, plan, code, local.sequence)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var renewed tracker.NativeLease
	hubfixture.Decode(t, response, &renewed)
	if renewed.ID != local.lease.ID || renewed.FencingToken != local.lease.FencingToken || renewed.ProviderReservation == nil || renewed.ProviderReservation.Requirement != code {
		t.Fatalf("swap changed the fence or selected the wrong account: %+v", renewed)
	}
	codeOtherModel := providercapacity.Requirement{Role: code.Role, Backend: code.Backend, Model: "different-model"}
	response = swap(first, local.lease, local.runner, plan, codeOtherModel, local.sequence)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &renewed)
	if renewed.ID != local.lease.ID || renewed.FencingToken != local.lease.FencingToken || renewed.ProviderReservation == nil || renewed.ProviderReservation.Requirement != code {
		t.Fatalf("model-only phase replay changed lease or reservation: %+v", renewed)
	}
	response = swap(second, other.lease, other.runner, plan, code, other.sequence)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &renewed)
	if renewed.ID != other.lease.ID || renewed.ProviderReservation == nil || renewed.ProviderReservation.Requirement != code {
		t.Fatalf("another tenant's permit changed: %+v", renewed)
	}
	audit := providercapacity.Requirement{Role: "security_audit", Backend: "planner", Model: "test-model"}
	hubfixture.RequireStatus(t, swap(first, local.lease, local.runner, code, audit, local.sequence), http.StatusUnprocessableEntity)
	response = hub.Request(t, http.MethodPost, first.Base+"/leases/"+string(local.lease.ID)+"/renew",
		local.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: local.lease.FencingToken, TTLSeconds: 90})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &renewed)
	if renewed.ID != local.lease.ID || renewed.FencingToken != local.lease.FencingToken || renewed.ProviderReservation == nil || renewed.ProviderReservation.Requirement != code {
		t.Fatalf("audit swap changed the existing reservation: %+v", renewed)
	}
}

func TestProviderPhaseSwapClaimsDueOutageProbe(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	hub := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})
	project := hubfixture.NewNative(t, hub, "", "planning-outage-probe")
	pinned := hubfixture.Policy()
	pinned.Gates.PlanEnabled = true
	pinned.Gates.PlanReview = "automated"
	pinned.Gates.SecurityAudit = true
	pinned = pinned.WithID()
	hubfixture.ApprovePolicy(t, hub, project.Base+"/policy", pinned)

	plan := providercapacity.Requirement{Role: "plan", Backend: "planner", Model: "test-model"}
	code := providercapacity.Requirement{Role: "code", Backend: "codex", Model: "test-model"}

	type owner struct {
		runner   hubfixture.Runner
		lease    tracker.NativeLease
		sequence int64
	}
	claimPlan := func(session string) owner {
		t.Helper()
		r := hubfixture.PrepareRunner(t, project, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		r.Enroll(t)
		r.ReportCapacity(t)
		codexReport := hubfixture.CapacityReport(now)
		codexReport.MaxConcurrent = 2
		plannerReport := codexReport
		plannerReport.Backend, plannerReport.AccountAlias, plannerReport.SharedAccountAlias = "planner", "planning", "planning"
		hubfixture.PublishCapacity(t, project, r, codexReport, plannerReport)
		issue := project.Create(t, session)
		request := hubfixture.ProviderClaim(r, issue, session)
		request.PolicyID = pinned.ID
		request.TTLSeconds = 600
		request.ProviderCandidates[0].Requirement = plan
		response := hub.Request(t, http.MethodPost, project.Base+"/claims", r.Redemption.Credential, request)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		hubfixture.Decode(t, response, &lease)
		event := hubfixture.StartedEvent(lease)
		event.Data.Identity = new(tracker.WorkerBootstrapIdentity())
		event.Worker = &tracker.NativeAttemptWorker{PID: 101, PGID: 101, StartedAt: now, StartKey: session + "-bootstrap"}
		event.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "planning", HeartbeatAt: now, WorkerLaunch: &tracker.NativeWorkerLaunch{
			Bootstrap: true, PID: 101, ProcessStart: now, ExecutionVersion: "example", ExecutionCommit: strings.Repeat("a", 40),
			ExecutionSHA256: strings.Repeat("b", 64), ControlVersion: "example", PolicyID: pinned.ID, Protocol: 1, SelectedAt: now,
		}}
		path := project.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
		event.Worker = nil
		event.Type, event.IdempotencyKey = "run.observed", "bind_phased_worker_"+session
		event.Data.Sequence++
		event.Data.Runtime.WorkerLaunch.Bootstrap = false
		event.Data.Identity = &tracker.NativeExecutionIdentity{Role: code.Role, Backend: code.Backend, Model: code.Model}
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
		return owner{runner: r, lease: lease, sequence: event.Data.Sequence}
	}

	first := claimPlan("phase-probe-first")
	second := claimPlan("phase-probe-second")
	replacement := hubfixture.PrepareRunner(t, project, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	replacement.Enroll(t)

	outageScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
	observedAt := now
	reportResp := hub.Request(t, http.MethodPost, project.Base+"/provider-outages", first.runner.Redemption.Credential, tracker.ProviderOutageMutation{
		Action:     "report",
		Scope:      outageScope,
		Kind:       "http_503",
		Reason:     "provider unavailable",
		Trigger:    "worker_failure",
		ObservedAt: &observedAt,
	})
	hubfixture.RequireStatus(t, reportResp, http.StatusOK)
	var reportedOutage tracker.ProviderOutageMutationResponse
	hubfixture.Decode(t, reportResp, &reportedOutage)

	now = reportedOutage.Outage.NextProbeAt
	swap := func(o owner) *httptest.ResponseRecorder {
		t.Helper()
		return hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(o.lease.ID)+"/renew", o.runner.Redemption.Credential,
			tracker.NativeLeaseMutation{
				FencingToken: o.lease.FencingToken,
				TTLSeconds:   90,
				ProviderPhase: &tracker.NativeProviderPhaseMutation{
					Expected:    plan,
					Requirement: code,
					Sequence:    o.sequence,
				},
			})
	}

	firstSwap := swap(first)
	hubfixture.RequireStatus(t, firstSwap, http.StatusOK)
	var firstRenewed tracker.NativeLease
	hubfixture.Decode(t, firstSwap, &firstRenewed)
	if firstRenewed.ProviderReservation == nil || firstRenewed.ProviderReservation.Requirement != code {
		t.Fatalf("first phase swap reservation = %+v, want %+v", firstRenewed.ProviderReservation, code)
	}

	secondSwap := swap(second)
	hubfixture.RequireStatus(t, secondSwap, http.StatusConflict)

	listResp := hub.Request(t, http.MethodGet, project.Base+"/provider-outages", replacement.Redemption.Credential, nil)
	hubfixture.RequireStatus(t, listResp, http.StatusOK)
	var list tracker.ProviderOutageList
	hubfixture.Decode(t, listResp, &list)
	if len(list.Items) != 1 {
		t.Fatalf("replacement outage count = %d, want 1", len(list.Items))
	}
	got := list.Items[0]
	if got.ProbeEligible ||
		got.ProbeLeaseID != string(first.lease.ID) ||
		got.ProbeFencingToken != int64(first.lease.FencingToken) ||
		got.ProbeIssueID != string(first.lease.WorkItemID) ||
		got.ProbeRunnerID != first.runner.Redemption.RunnerID ||
		got.ProbeAttempts != 1 {
		t.Fatalf("replacement read probe owner = %+v, want first lease %s (token %d, issue %s, runner %s, attempts 1) with ProbeEligible=false",
			got, first.lease.ID, first.lease.FencingToken, first.lease.WorkItemID, first.runner.Redemption.RunnerID)
	}

	// Same-backend phase transition: the lease already holding the active probe on codex
	// advances from plan to code on codex without incrementing probe_attempts, while a
	// competing lease trying to switch onto codex remains refused.
	planCodex := providercapacity.Requirement{Role: "plan", Backend: "codex", Model: "test-model"}
	reworkCodex := providercapacity.Requirement{Role: "rework", Backend: "codex", Model: "test-model"}
	sameBackendSwap := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
			ProviderPhase: &tracker.NativeProviderPhaseMutation{
				Expected:    code,
				Requirement: planCodex,
				Sequence:    first.sequence,
			},
		})
	hubfixture.RequireStatus(t, sameBackendSwap, http.StatusOK)

	planToCodeSameBackend := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
			ProviderPhase: &tracker.NativeProviderPhaseMutation{
				Expected:    planCodex,
				Requirement: reworkCodex,
				Sequence:    first.sequence,
			},
		})
	hubfixture.RequireStatus(t, planToCodeSameBackend, http.StatusOK)
	var advancedLease tracker.NativeLease
	hubfixture.Decode(t, planToCodeSameBackend, &advancedLease)
	if advancedLease.ProviderReservation == nil || advancedLease.ProviderReservation.Requirement != reworkCodex {
		t.Fatalf("same-backend phase advance reservation = %+v, want %+v", advancedLease.ProviderReservation, reworkCodex)
	}

	competingSwap := swap(second)
	hubfixture.RequireStatus(t, competingSwap, http.StatusConflict)

	afterResp := hub.Request(t, http.MethodGet, project.Base+"/provider-outages", replacement.Redemption.Credential, nil)
	hubfixture.RequireStatus(t, afterResp, http.StatusOK)
	var afterList tracker.ProviderOutageList
	hubfixture.Decode(t, afterResp, &afterList)
	if len(afterList.Items) != 1 {
		t.Fatalf("replacement outage count after same-backend advance = %d, want 1", len(afterList.Items))
	}
	after := afterList.Items[0]
	if after.ProbeEligible ||
		after.ProbeLeaseID != string(first.lease.ID) ||
		after.ProbeFencingToken != int64(first.lease.FencingToken) ||
		after.ProbeIssueID != string(first.lease.WorkItemID) ||
		after.ProbeAttempts != 1 {
		t.Fatalf("outage after same-backend advance = %+v, want lease %s token %d attempts 1",
			after, first.lease.ID, first.lease.FencingToken)
	}

	// Switching away from codex retires codex's probe in the phase transaction so heartbeats
	// on the new provider past codex's original expiry cannot keep codex blocked.
	originalCodexExpiry := advancedLease.ExpiresAt
	switchAway := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
			ProviderPhase: &tracker.NativeProviderPhaseMutation{
				Expected:    reworkCodex,
				Requirement: plan,
				Sequence:    first.sequence,
			},
		})
	hubfixture.RequireStatus(t, switchAway, http.StatusOK)
	secondKeepAliveEarly := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(second.lease.ID)+"/renew", second.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: second.lease.FencingToken,
			TTLSeconds:   90,
		})
	hubfixture.RequireStatus(t, secondKeepAliveEarly, http.StatusOK)

	now = originalCodexExpiry.Add(-10 * time.Second)
	heartbeatBeforeExpiry := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
		})
	hubfixture.RequireStatus(t, heartbeatBeforeExpiry, http.StatusOK)
	secondKeepAlive := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(second.lease.ID)+"/renew", second.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: second.lease.FencingToken,
			TTLSeconds:   90,
		})
	hubfixture.RequireStatus(t, secondKeepAlive, http.StatusOK)

	now = originalCodexExpiry.Add(time.Second)
	heartbeatPastExpiry := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
		})
	hubfixture.RequireStatus(t, heartbeatPastExpiry, http.StatusOK)

	secondAfterSwitch := swap(second)
	hubfixture.RequireStatus(t, secondAfterSwitch, http.StatusOK)
	var secondRenewed tracker.NativeLease
	hubfixture.Decode(t, secondAfterSwitch, &secondRenewed)
	if secondRenewed.ProviderReservation == nil || secondRenewed.ProviderReservation.Requirement != code {
		t.Fatalf("second phase swap after switch-away = %+v, want %+v", secondRenewed.ProviderReservation, code)
	}

	// Releasing the provider phase also retires its active probe immediately.
	releasePhase := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(second.lease.ID)+"/renew", second.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: second.lease.FencingToken,
			TTLSeconds:   90,
			ProviderPhase: &tracker.NativeProviderPhaseMutation{
				Expected:    code,
				Requirement: providercapacity.Requirement{},
				Sequence:    second.sequence,
			},
		})
	hubfixture.RequireStatus(t, releasePhase, http.StatusOK)

	afterReleaseResp := hub.Request(t, http.MethodGet, project.Base+"/provider-outages", replacement.Redemption.Credential, nil)
	hubfixture.RequireStatus(t, afterReleaseResp, http.StatusOK)
	var afterReleaseList tracker.ProviderOutageList
	hubfixture.Decode(t, afterReleaseResp, &afterReleaseList)
	if len(afterReleaseList.Items) != 1 || !afterReleaseList.Items[0].ProbeEligible || afterReleaseList.Items[0].ProbeLeaseID != "" || afterReleaseList.Items[0].ProbeIssueID != "" {
		t.Fatalf("outage after phase release = %+v, want unowned and eligible", afterReleaseList.Items)
	}

	// Backend-wide probe claimed, then a provider-specific outage appears before switching away:
	// switching away must still retire the backend-wide probe by ownership and scope so later
	// heartbeats on the new provider cannot extend it.
	clearResp := hub.Request(t, http.MethodPost, project.Base+"/provider-outages", first.runner.Redemption.Credential, tracker.ProviderOutageMutation{
		Action: "clear",
	})
	hubfixture.RequireStatus(t, clearResp, http.StatusOK)

	wideScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex"}
	wideObservedAt := now
	wideReportResp := hub.Request(t, http.MethodPost, project.Base+"/provider-outages", first.runner.Redemption.Credential, tracker.ProviderOutageMutation{
		Action:     "report",
		Scope:      wideScope,
		Kind:       "http_503",
		Reason:     "backend-wide outage",
		Trigger:    "worker_failure",
		ObservedAt: &wideObservedAt,
	})
	hubfixture.RequireStatus(t, wideReportResp, http.StatusOK)
	var wideReported tracker.ProviderOutageMutationResponse
	hubfixture.Decode(t, wideReportResp, &wideReported)
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   600,
		}), http.StatusOK)
	now = wideReported.Outage.NextProbeAt

	claimWideSwap := swap(first)
	hubfixture.RequireStatus(t, claimWideSwap, http.StatusOK)
	var wideClaimedLease tracker.NativeLease
	hubfixture.Decode(t, claimWideSwap, &wideClaimedLease)
	wideExpiry := wideClaimedLease.ExpiresAt

	specificObservedAt := now
	specificReportResp := hub.Request(t, http.MethodPost, project.Base+"/provider-outages", first.runner.Redemption.Credential, tracker.ProviderOutageMutation{
		Action:     "report",
		Scope:      outageScope,
		Kind:       "http_503",
		Reason:     "provider-specific outage appeared after wide claim",
		Trigger:    "worker_failure",
		ObservedAt: &specificObservedAt,
	})
	hubfixture.RequireStatus(t, specificReportResp, http.StatusOK)

	switchAwayAfterSpecific := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
			ProviderPhase: &tracker.NativeProviderPhaseMutation{
				Expected:    code,
				Requirement: plan,
				Sequence:    first.sequence,
			},
		})
	hubfixture.RequireStatus(t, switchAwayAfterSpecific, http.StatusOK)

	now = wideExpiry.Add(-10 * time.Second)
	heartbeatAfterSwitch := hub.Request(t, http.MethodPost, project.Base+"/leases/"+string(first.lease.ID)+"/renew", first.runner.Redemption.Credential,
		tracker.NativeLeaseMutation{
			FencingToken: first.lease.FencingToken,
			TTLSeconds:   90,
		})
	hubfixture.RequireStatus(t, heartbeatAfterSwitch, http.StatusOK)

	afterWideSwitchResp := hub.Request(t, http.MethodGet, project.Base+"/provider-outages", replacement.Redemption.Credential, nil)
	hubfixture.RequireStatus(t, afterWideSwitchResp, http.StatusOK)
	var afterWideSwitchList tracker.ProviderOutageList
	hubfixture.Decode(t, afterWideSwitchResp, &afterWideSwitchList)
	if len(afterWideSwitchList.Items) != 2 {
		t.Fatalf("outage count after wide switch-away = %d, want 2: %+v", len(afterWideSwitchList.Items), afterWideSwitchList.Items)
	}
	var gotWide, gotSpecific *providercapacity.Outage
	for i := range afterWideSwitchList.Items {
		item := &afterWideSwitchList.Items[i]
		switch item.Scope.Normalize() {
		case wideScope.Normalize():
			gotWide = item
		case outageScope.Normalize():
			gotSpecific = item
		}
	}
	if gotWide == nil || gotSpecific == nil {
		t.Fatalf("missing expected outage scopes after wide switch-away: %+v", afterWideSwitchList.Items)
	}
	if !gotWide.ProbeEligible || gotWide.ProbeLeaseID != "" || gotWide.ProbeIssueID != "" || !gotWide.ProbeExpiresAt.IsZero() {
		t.Fatalf("retired backend-wide probe = %+v, want unowned, eligible, and not extended by later heartbeat", gotWide)
	}
	if gotSpecific.ProbeEligible || gotSpecific.ProbeLeaseID != "" {
		t.Fatalf("provider-specific outage = %+v, want unowned and still waiting", gotSpecific)
	}
}

func TestReplacementRunnerHubProviderCapacity(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	clock := &providerTestClock{value: now}
	hub := hubfixture.Open(t, hubfixture.Config{Clock: clock.Now})
	tenantA := hubfixture.NewNative(t, hub, "", "alpha")
	tenantB := hubfixture.NewNative(t, hub, tenantA.Project.OrganizationID+"_other", "beta")
	for _, f := range []hubfixture.Native{tenantA, tenantB} {
		hubfixture.ApprovePolicy(t, hub, f.Base+"/policy", hubfixture.Policy())
	}

	declPath := func(org tracker.OrganizationID) string {
		return "/api/v2/organizations/" + string(org) + "/provider-capacity"
	}
	decls := []providercapacity.Declaration{{
		Provider:           "openai",
		Backend:            "codex",
		AccountAlias:       "team-codex",
		SharedAccountAlias: "shared-openai",
		MaxConcurrent:      1,
	}}
	// Store operator declarations in both independent tenants through the Hub capacity owner.
	for _, f := range []hubfixture.Native{tenantA, tenantB} {
		put := hub.Request(t, http.MethodPut, declPath(f.Project.OrganizationID), hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: decls})
		hubfixture.RequireStatus(t, put, http.StatusOK)
		var saved runnerfleet.ProviderCapacityDeclarationSet
		hubfixture.Decode(t, put, &saved)
		if !reflect.DeepEqual(saved.Declarations, decls) {
			t.Fatalf("saved declarations = %+v, want %+v", saved.Declarations, decls)
		}
		get := hub.Request(t, http.MethodGet, declPath(f.Project.OrganizationID), hubfixture.AdminToken, nil)
		hubfixture.RequireStatus(t, get, http.StatusOK)
		var loaded runnerfleet.ProviderCapacityDeclarationSet
		hubfixture.Decode(t, get, &loaded)
		if !reflect.DeepEqual(loaded.Declarations, decls) {
			t.Fatalf("loaded declarations = %+v, want %+v", loaded.Declarations, decls)
		}
	}
	// Reject invalid declarations.
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, declPath(tenantA.Project.OrganizationID), hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{
		Declarations: []providercapacity.Declaration{{Provider: "bad provider", Backend: "codex"}},
	}), http.StatusUnprocessableEntity)

	// Enroll two clean runners in tenantA (runnerA and replacement runnerB) and one in tenantB.
	enrollRunner := func(f hubfixture.Native) hubfixture.Runner {
		t.Helper()
		r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		r.Enroll(t)
		r.ReportCapacity(t)
		return r
	}
	runnerA := enrollRunner(tenantA)
	runnerB := enrollRunner(tenantA)
	runnerOtherTenant := enrollRunner(tenantB)

	// Worker credentials cannot mutate Hub provider declarations.
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, declPath(tenantA.Project.OrganizationID), runnerA.Redemption.Credential, runnerfleet.ProviderCapacityDeclarationSet{Declarations: decls}), http.StatusForbidden)

	// Both clean runners report live observations (no local report file: max_concurrent=0, shared_account_alias="").
	heartbeatLive := func(f hubfixture.Native, r hubfixture.Runner, report providercapacity.Report) runnerauth.RoutingSnapshot {
		t.Helper()
		resp := hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{
			"backend_isolation": r.Redemption.BackendIsolation,
			"display_name":      "runner",
			"capacity":          2,
			"version":           "test",
			"provider_reports":  []providercapacity.Report{report},
		})
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		var snap runnerauth.RoutingSnapshot
		hubfixture.Decode(t, resp, &snap)
		return snap
	}

	liveA := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "runner-a", Models: []string{"test-model", "provider_default"}, Availability: "unknown", ObservedAt: now}
	snapA := heartbeatLive(tenantA, runnerA, liveA)
	if !reflect.DeepEqual(snapA.ProviderCapacityDeclarations, decls) {
		t.Fatalf("runnerA heartbeat declarations = %+v, want %+v", snapA.ProviderCapacityDeclarations, decls)
	}

	// RunnerB (replacement host, clean workspace, missing local report) reports live observation with subscription exhaustion (must stay out of eligibility).
	percent := 100.0
	liveB := providercapacity.Report{
		Provider:     "openai",
		Backend:      "codex",
		AccountAlias: "runner-b",
		Billing:      "subscription",
		UsageWindows: []providercapacity.UsageWindow{{Kind: "five_hour", PercentUsed: &percent, ObservedAt: now}},
		Models:       []string{"test-model", "provider_default"},
		Availability: "exhausted",
		ObservedAt:   now,
	}
	snapB := heartbeatLive(tenantA, runnerB, liveB)
	if !reflect.DeepEqual(snapB.ProviderCapacityDeclarations, decls) {
		t.Fatalf("runnerB heartbeat declarations = %+v, want %+v", snapB.ProviderCapacityDeclarations, decls)
	}

	liveOther := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "tenant-b-runner", Models: []string{"test-model", "provider_default"}, Availability: "unknown", ObservedAt: now}
	heartbeatLive(tenantB, runnerOtherTenant, liveOther)

	// Verify storage preserves raw runner observations rather than baking operator declarations into runner_provider_reports.
	var storedRaw []providercapacity.Report
	if err := hub.Config.TenantRepository.ReadTenant(t.Context(), tenantA.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		storedRaw, err = reader.RunnerProviderReports(t.Context(), runnerA.Binding.RunnerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(storedRaw) != 1 || storedRaw[0].AccountAlias != "runner-a" || storedRaw[0].SharedAccountAlias != "" || storedRaw[0].MaxConcurrent != 0 {
		t.Fatalf("stored raw observation was mutated by Hub declarations: %+v", storedRaw)
	}

	issueA1 := tenantA.Create(t, "alpha-1")
	issueA2 := tenantA.Create(t, "alpha-2")
	issueB1 := tenantB.Create(t, "beta-1")

	// RunnerA claims issueA1 and progresses under Hub-declared shared concurrency limit = 1.
	claimA := hubfixture.ProviderClaim(runnerA, issueA1, "alpha-1")
	resp := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerA.Redemption.Credential, claimA)
	hubfixture.RequireStatus(t, resp, http.StatusOK)
	var leaseA tracker.NativeLease
	hubfixture.Decode(t, resp, &leaseA)
	if leaseA.ProviderReservation == nil || leaseA.ProviderReservation.Report.AccountAlias != "team-codex" || leaseA.ProviderReservation.Report.SharedAccountAlias != "shared-openai" || leaseA.ProviderReservation.Report.MaxConcurrent != 1 {
		t.Fatalf("runnerA reservation did not combine Hub declaration: %+v", leaseA.ProviderReservation)
	}
	// Runner-side progress admission validates combined live observation + Hub declarations.
	startIdentity := tracker.NativeExecutionIdentity{Role: leaseA.ProviderReservation.Role, Backend: "codex", Model: "test-model"}
	if err := provider.ValidateStart(t.Context(), leaseA.ProviderReservation, startIdentity, func(context.Context) ([]providercapacity.Report, error) {
		return providercapacity.ApplyDeclarations([]providercapacity.Report{liveA}, snapA.ProviderCapacityDeclarations), nil
	}, func(err error) error { return err }); err != nil {
		t.Fatalf("runnerA ValidateStart failed: %v", err)
	}
	// Retain existing admission fence: wrong backend is refused.
	if err := provider.ValidateStart(t.Context(), leaseA.ProviderReservation, tracker.NativeExecutionIdentity{Role: leaseA.ProviderReservation.Role, Backend: "claude", Model: "test-model"}, func(context.Context) ([]providercapacity.Report, error) {
		return providercapacity.ApplyDeclarations([]providercapacity.Report{liveA}, snapA.ProviderCapacityDeclarations), nil
	}, func(err error) error { return err }); !errors.Is(err, provider.ErrIdentityMismatch) {
		t.Fatalf("wrong backend start error = %v, want ErrIdentityMismatch", err)
	}
	startEventA := hubfixture.StartedEvent(leaseA)
	startEventA.Data.Identity = &startIdentity
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantA.Base+"/work-items/"+string(issueA1.WorkItemID)+"/events", runnerA.Redemption.Credential, startEventA), http.StatusOK)

	// Replacement RunnerB is blocked by Hub-declared shared concurrency limit = 1 while RunnerA holds the reservation.
	claimB := hubfixture.ProviderClaim(runnerB, issueA2, "alpha-2")
	refusedB := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerB.Redemption.Credential, claimB)
	hubfixture.RequireStatus(t, refusedB, http.StatusConflict)
	var refusal hubapi.NativeError
	hubfixture.Decode(t, refusedB, &refusal)
	if refusal.Code != "provider_capacity" {
		t.Fatalf("runnerB refusal = %+v, want provider_capacity", refusal)
	}

	// Independent tenantB with the same shared_account_alias is unaffected and claims + progresses.
	claimOther := hubfixture.ProviderClaim(runnerOtherTenant, issueB1, "beta-1")
	respOther := hub.Request(t, http.MethodPost, tenantB.Base+"/claims", runnerOtherTenant.Redemption.Credential, claimOther)
	hubfixture.RequireStatus(t, respOther, http.StatusOK)
	var leaseOther tracker.NativeLease
	hubfixture.Decode(t, respOther, &leaseOther)
	startEventOther := hubfixture.StartedEvent(leaseOther)
	startEventOther.Data.Identity = &startIdentity
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantB.Base+"/work-items/"+string(issueB1.WorkItemID)+"/events", runnerOtherTenant.Redemption.Credential, startEventOther), http.StatusOK)

	// Clearing the Hub declaration between heartbeat and claim immediately removes the retired shared pool and limit
	// without requiring a new heartbeat from RunnerB.
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, declPath(tenantA.Project.OrganizationID), hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: []providercapacity.Declaration{}}), http.StatusOK)
	clearedRouting, err := readRunnerRouting(t, hub, tenantA.Project.OrganizationID, runnerB.Binding.RunnerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(clearedRouting.ProviderCapacity) != 1 || clearedRouting.ProviderCapacity[0].AccountAlias != "runner-b" || clearedRouting.ProviderCapacity[0].SharedAccountAlias != "" || clearedRouting.ProviderCapacity[0].MaxConcurrent != 0 {
		t.Fatalf("routing retained cleared declaration: %+v", clearedRouting.ProviderCapacity)
	}
	issueCleared := tenantA.Create(t, "alpha-cleared")
	claimCleared := hubfixture.ProviderClaim(runnerB, issueCleared, "alpha-cleared")
	respCleared := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerB.Redemption.Credential, claimCleared)
	hubfixture.RequireStatus(t, respCleared, http.StatusOK)
	var leaseCleared tracker.NativeLease
	hubfixture.Decode(t, respCleared, &leaseCleared)
	if leaseCleared.ProviderReservation == nil || leaseCleared.ProviderReservation.Report.AccountAlias != "runner-b" || leaseCleared.ProviderReservation.Report.SharedAccountAlias != "" || leaseCleared.ProviderReservation.Report.MaxConcurrent != 0 {
		t.Fatalf("claim after clearing declaration retained stale pool: %+v", leaseCleared.ProviderReservation)
	}
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantA.Base+"/leases/"+string(leaseCleared.ID)+"/release", runnerB.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: leaseCleared.FencingToken, Reason: "completed"}), http.StatusNoContent)

	// Restore declaration so RunnerB's release-and-claim verification exercises the declared shared pool.
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, declPath(tenantA.Project.OrganizationID), hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: decls}), http.StatusOK)

	// Release RunnerA's lease; replacement RunnerB now claims and progresses without copying RunnerA's local file.
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantA.Base+"/leases/"+string(leaseA.ID)+"/release", runnerA.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: leaseA.FencingToken, Reason: "completed"}), http.StatusNoContent)
	respB := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerB.Redemption.Credential, claimB)
	hubfixture.RequireStatus(t, respB, http.StatusOK)
	var leaseB tracker.NativeLease
	hubfixture.Decode(t, respB, &leaseB)
	if leaseB.ProviderReservation == nil || leaseB.ProviderReservation.Report.AccountAlias != "team-codex" || leaseB.ProviderReservation.Report.SharedAccountAlias != "shared-openai" || leaseB.ProviderReservation.Report.MaxConcurrent != 1 {
		t.Fatalf("runnerB reservation did not inherit Hub declaration: %+v", leaseB.ProviderReservation)
	}
	if err := provider.ValidateStart(t.Context(), leaseB.ProviderReservation, startIdentity, func(context.Context) ([]providercapacity.Report, error) {
		return providercapacity.ApplyDeclarations([]providercapacity.Report{liveB}, snapB.ProviderCapacityDeclarations), nil
	}, func(err error) error { return err }); err != nil {
		t.Fatalf("runnerB ValidateStart failed: %v", err)
	}
	startEventB := hubfixture.StartedEvent(leaseB)
	startEventB.Data.Identity = &startIdentity
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantA.Base+"/work-items/"+string(issueA2.WorkItemID)+"/events", runnerB.Redemption.Credential, startEventB), http.StatusOK)

	// Unavailable live provider on a third clean runner: Hub declarations must NOT fabricate availability,
	// and the Hub must identify the observation failure in routing and capacity views.
	runnerUnavailable := enrollRunner(tenantA)
	probeProblem := runnerauth.NewProblem("backend_probe_failed")
	probeProblem.Subject = "provider_capacity"
	probeProblem.Check = "provider capacity observation"
	probeProblem.ErrorOutput = "agent provider model catalog unavailable: provider models for backend codex: dial failed"
	probeProblem.ReportedAt = now
	unavailResp := hub.Request(t, http.MethodPost, tenantA.Base+"/machines/"+string(runnerUnavailable.Binding.MachineID)+"/heartbeat", runnerUnavailable.Redemption.Credential, map[string]any{
		"backend_isolation": runnerUnavailable.Redemption.BackendIsolation,
		"display_name":      "runner-unavailable",
		"capacity":          2,
		"version":           "test",
		"provider_reports":  []providercapacity.Report{},
		"problems":          []runnerauth.Problem{probeProblem},
	})
	hubfixture.RequireStatus(t, unavailResp, http.StatusOK)

	issueA3 := tenantA.Create(t, "alpha-3")
	refusedUnavail := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerUnavailable.Redemption.Credential, hubfixture.ProviderClaim(runnerUnavailable, issueA3, "alpha-3"))
	hubfixture.RequireStatus(t, refusedUnavail, http.StatusConflict)
	var unavailErr hubapi.NativeError
	hubfixture.Decode(t, refusedUnavail, &unavailErr)
	if unavailErr.Code != "provider_incompatible" {
		t.Fatalf("unavailable live provider refusal = %+v, want provider_incompatible", unavailErr)
	}
	routingUnavail, err := readRunnerRouting(t, hub, tenantA.Project.OrganizationID, runnerUnavailable.Binding.RunnerID)
	if err != nil {
		t.Fatal(err)
	}
	if routingUnavail.Health != "needs_attention" || !slices.ContainsFunc(routingUnavail.Problems, func(p runnerauth.Problem) bool {
		return p.Code == "backend_probe_failed" && p.Subject == "provider_capacity" && strings.Contains(p.ErrorOutput, "model catalog unavailable")
	}) {
		t.Fatalf("Hub routing did not identify provider observation failure: health=%s problems=%+v", routingUnavail.Health, routingUnavail.Problems)
	}
	capResp := hub.Request(t, http.MethodGet, runnerUnavailable.IdentityPath()+"/capacity?backend=codex", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, capResp, http.StatusOK)
	var capView runnerauth.CapacityView
	hubfixture.Decode(t, capResp, &capView)
	if !slices.ContainsFunc(capView.Limits, func(l runnerauth.CapacityLimit) bool {
		return l.Owner == "provider" && strings.Contains(l.Constraint, "model catalog unavailable")
	}) {
		t.Fatalf("Hub capacity view did not identify provider observation failure: %+v", capView.Limits)
	}

	// Partial provider failure in the same heartbeat: healthy codex remains claimable while failed claude is refused and identified.
	runnerPartial := enrollRunner(tenantA)
	partialProblem := runnerauth.NewProblem("backend_probe_failed")
	partialProblem.Subject = "provider_capacity/claude"
	partialProblem.Check = "provider capacity observation"
	partialProblem.ErrorOutput = "agent provider model catalog unavailable: provider models for backend claude: dial failed"
	partialProblem.ReportedAt = now
	livePartial := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "runner-partial", Models: []string{"test-model", "provider_default"}, Availability: "unknown", ObservedAt: now}
	hubfixture.RequireStatus(t, hub.Request(t, http.MethodPost, tenantA.Base+"/machines/"+string(runnerPartial.Binding.MachineID)+"/heartbeat", runnerPartial.Redemption.Credential, map[string]any{
		"backend_isolation": runnerPartial.Redemption.BackendIsolation,
		"display_name":      "runner-partial",
		"capacity":          2,
		"version":           "test",
		"provider_reports":  []providercapacity.Report{livePartial},
		"problems":          []runnerauth.Problem{partialProblem},
	}), http.StatusOK)
	issueClaude := tenantA.Create(t, "alpha-claude")
	claimClaude := hubfixture.ProviderClaim(runnerPartial, issueClaude, "alpha-claude")
	claimClaude.ProviderCandidates[0].Requirement.Backend = "claude"
	refusedClaude := hub.Request(t, http.MethodPost, tenantA.Base+"/claims", runnerPartial.Redemption.Credential, claimClaude)
	hubfixture.RequireStatus(t, refusedClaude, http.StatusConflict)
	capClaudeResp := hub.Request(t, http.MethodGet, runnerPartial.IdentityPath()+"/capacity?backend=claude", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, capClaudeResp, http.StatusOK)
	var capClaude runnerauth.CapacityView
	hubfixture.Decode(t, capClaudeResp, &capClaude)
	if !slices.ContainsFunc(capClaude.Limits, func(l runnerauth.CapacityLimit) bool {
		return l.Owner == "provider" && strings.Contains(l.Constraint, "backend claude")
	}) {
		t.Fatalf("Hub capacity view did not identify partial claude failure: %+v", capClaude.Limits)
	}
	capCodexResp := hub.Request(t, http.MethodGet, runnerPartial.IdentityPath()+"/capacity?backend=codex", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, capCodexResp, http.StatusOK)
	var capCodex runnerauth.CapacityView
	hubfixture.Decode(t, capCodexResp, &capCodex)
	if capCodex.Status != "applied" && capCodex.Status != "partially_applied" {
		t.Fatalf("healthy codex capacity view lost during partial claude failure: %+v", capCodex)
	}
}

func TestProviderCapacityDeclarationsConcurrentReplace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	hub := hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }})
	tenant := hubfixture.NewNative(t, hub, "", "concurrent-decl")
	path := "/api/v2/organizations/" + string(tenant.Project.OrganizationID) + "/provider-capacity"

	makeSet := func(prefix string, count int) []providercapacity.Declaration {
		set := make([]providercapacity.Declaration, 0, count)
		for i := range count {
			set = append(set, providercapacity.Declaration{
				Provider:           "openai",
				Backend:            fmt.Sprintf("%s-%02d", prefix, i),
				AccountAlias:       fmt.Sprintf("%s-alias-%02d", prefix, i),
				SharedAccountAlias: prefix + "-pool",
				MaxConcurrent:      2,
			})
		}
		return set
	}
	// Two disjoint sets of 20 backends each: an unserialized union would produce 40 rows (> 32 limit) and fail validation.
	setA := makeSet("alpha", 20)
	setB := makeSet("beta", 20)

	for range 5 {
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, path, hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: []providercapacity.Declaration{}}), http.StatusOK)
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, set := range [][]providercapacity.Declaration{setA, setB} {
			wg.Go(func() {
				<-start
				resp := hub.Request(t, http.MethodPut, path, hubfixture.AdminToken, runnerfleet.ProviderCapacityDeclarationSet{Declarations: set})
				if resp.Code != http.StatusOK {
					errs <- fmt.Errorf("PUT status = %d body = %s", resp.Code, resp.Body.String())
					return
				}
				errs <- nil
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		get := hub.Request(t, http.MethodGet, path, hubfixture.AdminToken, nil)
		hubfixture.RequireStatus(t, get, http.StatusOK)
		var loaded runnerfleet.ProviderCapacityDeclarationSet
		hubfixture.Decode(t, get, &loaded)
		if !reflect.DeepEqual(loaded.Declarations, setA) && !reflect.DeepEqual(loaded.Declarations, setB) {
			t.Fatalf("concurrent PUTs produced merged or partial declaration set (len=%d): %+v", len(loaded.Declarations), loaded.Declarations)
		}
	}
}
