package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresMCPCapacityClear(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
	first := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	second := newNativeFixture(t, first.service, first.project.OrganizationID+"_second", "Second org project")

	createSecondProject := func(t *testing.T, f nativeFixture, id, slug, name string) tracker.ProjectID {
		t.Helper()
		projectID := tracker.ProjectID(id)
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
				Core:   corestore.Project{OrganizationID: f.project.OrganizationID, ID: projectID, Name: name, Slug: slug, Profile: "native"},
				States: nativeFixtureStates(),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return projectID
	}

	firstProjectB := createSecondProject(t, first, "prj_first_b", "first-b", "First org project B")
	secondProjectB := createSecondProject(t, second, "prj_second_b", "second-b", "Second org project B")

	makeReport := func(backend, provider, alias, sharedAlias, availability string) providercapacity.Report {
		report := providercapacity.Report{
			Provider:           provider,
			Backend:            backend,
			AccountAlias:       alias,
			SharedAccountAlias: sharedAlias,
			Billing:            "api_key",
			MaxConcurrent:      2,
			Availability:       availability,
			ObservedAt:         now.Add(-15 * time.Second),
			Models:             []string{backend + "-model"},
		}
		if availability == "exhausted" {
			report.ResetAt = now.Add(30 * time.Minute)
		}
		return report
	}

	type orgRunners struct {
		projectA runnerFixture
		projectB runnerFixture
		orgWide  runnerFixture
		removed  runnerFixture
	}

	seedOrgRunners := func(t *testing.T, f nativeFixture, projectB tracker.ProjectID) orgRunners {
		t.Helper()
		enroll := func(scope string, projectID tracker.ProjectID, reports ...providercapacity.Report) runnerFixture {
			target := f
			if projectID != "" {
				target.project.ID = projectID
			}
			r := prepareRunnerForScope(t, target, scope, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.redemption.Capacity = 4
			r.enroll(t)
			publishCapacity(t, target, r, reports...)
			return r
		}
		ra := enroll("projects", f.project.ID,
			makeReport("codex", "openai", "acct-a", "shared-openai", "exhausted"),
			makeReport("claude", "anthropic", "acct-a", "", "exhausted"),
		)
		rb := enroll("projects", projectB,
			makeReport("codex", "openai", "acct-b", "shared-openai", "exhausted"),
			makeReport("gemini", "google", "acct-b", "", "available"),
		)
		ro := enroll("organization", "",
			makeReport("codex", "openai", "acct-org", "", "exhausted"),
		)
		rr := enroll("projects", f.project.ID,
			makeReport("codex", "openai", "acct-removed", "", "exhausted"),
		)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodDelete, rr.identityPath(), testHubAdminToken, nil), http.StatusNoContent)
		return orgRunners{projectA: ra, projectB: rb, orgWide: ro, removed: rr}
	}

	firstRunners := seedOrgRunners(t, first, firstProjectB)
	secondRunners := seedOrgRunners(t, second, secondProjectB)

	contexts := make(chan context.Context, 1)
	first.service.echo.GET("/api/v2/organizations/:organization/capacity-clear-context", func(c echo.Context) error {
		contexts <- context.WithoutCancel(c.Request().Context())
		return c.NoContent(http.StatusOK)
	}, first.service.operatorAuthority)

	openContext := func(t *testing.T, org tracker.OrganizationID, token, connID string) context.Context {
		t.Helper()
		path := "/api/v2/organizations/" + string(org) + "/capacity-clear-context"
		requireNativeStatus(t, performHubAPIRequest(t, first.service, http.MethodGet, path, token, nil), http.StatusOK)
		ctx := operatortool.BindConnection(<-contexts, connID, "capacity-clear-test")
		if err := (hubFleetExecutor{service: first.service}).OpenConnection(ctx); err != nil {
			t.Fatal(err)
		}
		return ctx
	}

	readAvailability := func(t *testing.T, org tracker.OrganizationID, runnerID, backend string) (string, time.Time, time.Time) {
		t.Helper()
		var report providercapacity.Report
		var found bool
		if err := first.service.config.TenantRepository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			reports, err := r.RunnerProviderReports(t.Context(), runnerID)
			if err != nil {
				return err
			}
			for _, candidate := range reports {
				if candidate.Backend == backend {
					report = candidate
					found = true
					return nil
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatalf("missing provider report org=%s runner=%s backend=%s", org, runnerID, backend)
		}
		return report.Availability, report.ResetAt, report.ObservedAt
	}

	executor := hubFleetExecutor{service: first.service}
	firstAdminCtx := openContext(t, first.project.OrganizationID, testHubAdminToken, "first-admin")
	firstOperatorCtx := openContext(t, first.project.OrganizationID, first.token, "first-operator")
	secondAdminCtx := openContext(t, second.project.OrganizationID, testHubAdminToken, "second-admin")

	t.Run("catalog visibility requires fleet administration authority", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ctx  context.Context
			want bool
		}{
			{"admin sees capacity_clear", firstAdminCtx, true},
			{"non-admin operator does not see capacity_clear", firstOperatorCtx, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tools, err := executor.ListTools(tc.ctx)
				if err != nil {
					t.Fatal(err)
				}
				got := slices.ContainsFunc(tools, func(d operatortool.Definition) bool { return d.Name == operatortool.CapacityClear })
				if got != tc.want {
					t.Fatalf("capacity_clear in catalog = %t, want %t", got, tc.want)
				}
			})
		}
	})

	t.Run("validation and authorization refusals modify no records", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			ctx     context.Context
			args    string
			wantErr error
		}{
			{"unknown recovery mode", firstAdminCtx, `{"request_id":"bad-rec","recovery":"fast"}`, operatortool.ErrInvalidArguments},
			{"missing request_id", firstAdminCtx, `{"scope":"codex/openai"}`, operatortool.ErrInvalidArguments},
			{"malformed scope leading slash", firstAdminCtx, `{"request_id":"bad-scope-1","scope":"/openai"}`, operatortool.ErrInvalidArguments},
			{"malformed scope trailing slash", firstAdminCtx, `{"request_id":"bad-scope-2","scope":"codex/"}`, operatortool.ErrInvalidArguments},
			{"malformed scope extra slash", firstAdminCtx, `{"request_id":"bad-scope-3","scope":"a/b/c"}`, operatortool.ErrInvalidArguments},
			{"non-admin operator refused", firstOperatorCtx, `{"request_id":"op-denied","recovery":"ramping"}`, operatortool.ErrAccessDenied},
			{"cross-org project_id refused", firstAdminCtx, `{"request_id":"foreign-proj","project_id":"` + string(second.project.ID) + `","recovery":"ramping"}`, operatortool.ErrAccessDenied},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := executor.Execute(tc.ctx, operatortool.Call{Name: operatortool.CapacityClear, Arguments: json.RawMessage(tc.args)})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Execute() error = %v, want %v", err, tc.wantErr)
				}
			})
		}
		if _, err := first.service.runnerCapacityDeps().ClearProviderCapacityOutages(t.Context(), hubscope.NativeScope{
			Organization: first.project.OrganizationID,
			Credential:   hubapi.APICredential{ID: "runner-cred", Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: firstRunners.projectA.binding.RunnerID}}},
		}, runnerfleet.CapacityClearRequest{IdempotencyKey: "runner-denied"}); !errors.Is(err, accessstore.ErrDenied) {
			t.Fatalf("runner credential error = %v, want %v", err, accessstore.ErrDenied)
		}
		if avail, _, _ := readAvailability(t, first.project.OrganizationID, firstRunners.projectA.binding.RunnerID, "codex"); avail != "exhausted" {
			t.Fatalf("refused calls altered org_first codex availability = %q", avail)
		}
		if avail, _, _ := readAvailability(t, second.project.OrganizationID, secondRunners.projectA.binding.RunnerID, "codex"); avail != "exhausted" {
			t.Fatalf("refused calls altered org_second codex availability = %q", avail)
		}
	})

	decodeReceipt := func(t *testing.T, result operatortool.Result) runnerfleet.CapacityClearResult {
		t.Helper()
		var envelope struct {
			Status  string                          `json:"status"`
			Receipt runnerfleet.CapacityClearResult `json:"receipt"`
		}
		if err := json.Unmarshal(result.Content, &envelope); err != nil {
			t.Fatalf("unmarshal result %s: %v", result.Content, err)
		}
		if envelope.Status != "succeeded" {
			t.Fatalf("envelope status = %q, want succeeded (%s)", envelope.Status, result.Content)
		}
		return envelope.Receipt
	}

	t.Run("clear by backend and provider with ramping and idempotent replay", func(t *testing.T) {
		args := json.RawMessage(`{"request_id":"clear-codex","scope":"codex/openai","recovery":"ramping"}`)
		res, err := executor.Execute(firstAdminCtx, operatortool.Call{Name: operatortool.CapacityClear, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		got := decodeReceipt(t, res)
		want := runnerfleet.CapacityClearResult{
			Status:            "cleared",
			Scope:             "codex/openai",
			RecoveryRequested: "ramping",
			RecoveryApplied:   "immediate",
			Requested:         3,
			Applied:           3,
			Cleared:           3,
		}
		if got != want {
			t.Fatalf("receipt = %+v, want %+v", got, want)
		}
		for _, runner := range []runnerFixture{firstRunners.projectA, firstRunners.projectB, firstRunners.orgWide} {
			avail, resetAt, observedAt := readAvailability(t, first.project.OrganizationID, runner.binding.RunnerID, "codex")
			if avail != "available" || !resetAt.IsZero() || !observedAt.Equal(now) {
				t.Fatalf("runner %s codex = avail:%q reset:%v obs:%v", runner.binding.RunnerID, avail, resetAt, observedAt)
			}
		}
		if avail, _, _ := readAvailability(t, first.project.OrganizationID, firstRunners.projectA.binding.RunnerID, "claude"); avail != "exhausted" {
			t.Fatalf("claude was cleared by codex/openai scope: %q", avail)
		}
		if avail, _, _ := readAvailability(t, first.project.OrganizationID, firstRunners.removed.binding.RunnerID, "codex"); avail != "exhausted" {
			t.Fatalf("removed runner was modified: %q", avail)
		}
		if avail, _, _ := readAvailability(t, second.project.OrganizationID, secondRunners.projectA.binding.RunnerID, "codex"); avail != "exhausted" {
			t.Fatalf("second organization was affected by first organization clear: %q", avail)
		}

		replay, err := executor.Execute(firstAdminCtx, operatortool.Call{Name: operatortool.CapacityClear, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if gotReplay := decodeReceipt(t, replay); gotReplay != want {
			t.Fatalf("replay receipt = %+v, want %+v", gotReplay, want)
		}
	})

	t.Run("clear by project with immediate recovery", func(t *testing.T) {
		res, err := executor.Execute(firstAdminCtx, operatortool.Call{
			Name:      operatortool.CapacityClear,
			Arguments: json.RawMessage(`{"request_id":"clear-project-a","project_id":"` + string(first.project.ID) + `","recovery":"immediate"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		got := decodeReceipt(t, res)
		want := runnerfleet.CapacityClearResult{
			Status:            "cleared",
			Project:           string(first.project.ID),
			Scope:             "all",
			RecoveryRequested: "immediate",
			RecoveryApplied:   "immediate",
			Requested:         2,
			Applied:           2,
			Cleared:           1,
		}
		if got != want {
			t.Fatalf("receipt = %+v, want %+v", got, want)
		}
		if avail, resetAt, _ := readAvailability(t, first.project.OrganizationID, firstRunners.projectA.binding.RunnerID, "claude"); avail != "available" || !resetAt.IsZero() {
			t.Fatalf("projectA claude = avail:%q reset:%v, want available and zero reset", avail, resetAt)
		}
		if avail, _, _ := readAvailability(t, second.project.OrganizationID, secondRunners.projectA.binding.RunnerID, "claude"); avail != "exhausted" {
			t.Fatalf("second org claude was affected: %q", avail)
		}
	})

	t.Run("clear all scope and second organization isolation", func(t *testing.T) {
		res, err := executor.Execute(firstAdminCtx, operatortool.Call{
			Name:      operatortool.CapacityClear,
			Arguments: json.RawMessage(`{"request_id":"clear-first-all"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		got := decodeReceipt(t, res)
		want := runnerfleet.CapacityClearResult{
			Status:            "cleared",
			Scope:             "all",
			RecoveryRequested: "ramping",
			RecoveryApplied:   "immediate",
			Requested:         3,
			Applied:           3,
			Cleared:           0,
		}
		if got != want {
			t.Fatalf("first org all receipt = %+v, want %+v", got, want)
		}

		// Second organization still has all 4 active exhausted reports intact and clears them independently.
		resSecond, err := executor.Execute(secondAdminCtx, operatortool.Call{
			Name:      operatortool.CapacityClear,
			Arguments: json.RawMessage(`{"request_id":"clear-second-all","scope":"all","recovery":"immediate"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		gotSecond := decodeReceipt(t, resSecond)
		wantSecond := runnerfleet.CapacityClearResult{
			Status:            "cleared",
			Scope:             "all",
			RecoveryRequested: "immediate",
			RecoveryApplied:   "immediate",
			Requested:         3,
			Applied:           3,
			Cleared:           4,
		}
		if gotSecond != wantSecond {
			t.Fatalf("second org all receipt = %+v, want %+v", gotSecond, wantSecond)
		}
		for _, check := range []struct {
			runner  runnerFixture
			backend string
		}{
			{secondRunners.projectA, "codex"},
			{secondRunners.projectA, "claude"},
			{secondRunners.projectB, "codex"},
			{secondRunners.orgWide, "codex"},
		} {
			if avail, resetAt, _ := readAvailability(t, second.project.OrganizationID, check.runner.binding.RunnerID, check.backend); avail != "available" || !resetAt.IsZero() {
				t.Fatalf("second org runner %s backend %s = avail:%q reset:%v", check.runner.binding.RunnerID, check.backend, avail, resetAt)
			}
		}
	})

	t.Run("clearing stale report does not refresh expired observed_at", func(t *testing.T) {
		staleAt := now.Add(-10 * time.Minute)
		staleReport := makeReport("codex", "openai", "acct-stale", "", "exhausted")
		staleReport.ObservedAt = staleAt
		if err := first.service.config.TenantRepository.WriteTenant(t.Context(), first.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			return w.ReplaceRunnerProviderReports(t.Context(), firstRunners.orgWide.binding.RunnerID, []providercapacity.Report{staleReport})
		}); err != nil {
			t.Fatal(err)
		}
		res, err := executor.Execute(firstAdminCtx, operatortool.Call{
			Name:      operatortool.CapacityClear,
			Arguments: json.RawMessage(`{"request_id":"clear-stale","scope":"codex/openai","recovery":"immediate"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := decodeReceipt(t, res); got.Cleared != 1 {
			t.Fatalf("stale clear receipt = %+v, want cleared=1", got)
		}
		avail, resetAt, observedAt := readAvailability(t, first.project.OrganizationID, firstRunners.orgWide.binding.RunnerID, "codex")
		if avail != "available" || !resetAt.IsZero() || !observedAt.Equal(staleAt) {
			t.Fatalf("stale report after clear = avail:%q reset:%v obs:%v, want obs:%v", avail, resetAt, observedAt, staleAt)
		}
	})

	t.Run("clearing capacity also clears matching provider outages and unblocks claims", func(t *testing.T) {
		codexScope := providercapacity.OutageScope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
		claudeScope := providercapacity.OutageScope{BackendID: "claude", BackendKind: "claude", Provider: "anthropic"}
		if err := first.service.config.TenantRepository.WriteTenant(t.Context(), first.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			for _, scope := range []providercapacity.OutageScope{codexScope, claudeScope} {
				if _, err := w.UpsertProviderOutage(t.Context(), providercapacity.Outage{
					Scope:          scope,
					Kind:           "http_503",
					Reason:         "provider outage",
					DetectedAt:     now.Add(-time.Minute),
					LastObservedAt: now.Add(-time.Minute),
					ResumeAt:       now.Add(15 * time.Minute),
					NextProbeAt:    now.Add(15 * time.Minute),
					UpdatedAt:      now.Add(-time.Minute),
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := first.service.config.TenantRepository.WriteTenant(t.Context(), first.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			return w.ReplaceRunnerProviderReports(t.Context(), firstRunners.projectA.binding.RunnerID, []providercapacity.Report{
				makeReport("codex", "openai", "acct-a", "", "available"),
			})
		}); err != nil {
			t.Fatal(err)
		}

		res, err := executor.Execute(firstAdminCtx, operatortool.Call{
			Name:      operatortool.CapacityClear,
			Arguments: json.RawMessage(`{"request_id":"clear-provider-outage","scope":"codex/openai","recovery":"immediate"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := decodeReceipt(t, res); got.Cleared != 1 {
			t.Fatalf("outage clear receipt = %+v, want cleared=1", got)
		}

		var remaining []providercapacity.Outage
		if err := first.service.config.TenantRepository.ReadTenant(t.Context(), first.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			var readErr error
			remaining, readErr = r.ListProviderOutages(t.Context())
			return readErr
		}); err != nil {
			t.Fatal(err)
		}
		if len(remaining) != 1 || remaining[0].Scope != claudeScope {
			t.Fatalf("remaining outages = %+v, want only %+v", remaining, claudeScope)
		}

		approveHubTestPolicy(t, first.service, first.base+"/policy", hubTestPolicy())
		firstRunners.projectA.reportCapacity(t)
		created := first.create(t, "Unblocked after capacity clear")
		claimResp := performHubAPIRequest(t, first.service, http.MethodPost, first.base+"/claims", firstRunners.projectA.redemption.Credential, tracker.NativeClaim{
			PolicyID:      hubTestPolicy().ID,
			WorkItemID:    created.WorkItemID,
			MachineID:     firstRunners.projectA.binding.MachineID,
			SessionID:     "sess-after-clear",
			TTLSeconds:    90,
			ProtocolMajor: 2,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability},
			ProviderCandidates: []tracker.NativeCapacityCandidate{{
				WorkItemID: created.WorkItemID,
				Revision:   created.Revision,
				Requirement: providercapacity.Requirement{
					Role:    "implement",
					Backend: "codex",
					Model:   "codex-model",
				},
			}},
		})
		requireNativeStatus(t, claimResp, http.StatusOK)
	})
}
