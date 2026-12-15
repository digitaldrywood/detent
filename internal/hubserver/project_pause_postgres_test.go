package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresProjectPauseAndUnpause(t *testing.T) {
	t.Parallel()

	var currentTime atomic.Int64
	baseTime := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)
	currentTime.Store(baseTime.UnixNano())
	clock := func() time.Time { return time.Unix(0, currentTime.Load()).UTC() }
	setClock := func(ts time.Time) { currentTime.Store(ts.UTC().UnixNano()) }

	orgAProj1 := newDefaultNativeFixture(t, Config{Clock: clock})
	orgBProj1 := newNativeFixture(t, orgAProj1.service, orgAProj1.project.OrganizationID+"_second", "Org B Project 1")
	orgAProj2ID := tracker.ProjectID(hubapi.NewID("prj"))
	if err := orgAProj1.service.config.TenantRepository.WriteTenant(t.Context(), orgAProj1.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core:   corestore.Project{OrganizationID: orgAProj1.project.OrganizationID, ID: orgAProj2ID, Name: "Org A Project 2", Slug: "org-a-project-2", Profile: "native"},
			States: nativeFixtureStates(),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	orgAProj2 := nativeFixture{
		service: orgAProj1.service,
		project: tracker.NativeProject{OrganizationID: orgAProj1.project.OrganizationID, ID: orgAProj2ID, Name: "Org A Project 2", Slug: "org-a-project-2", Profile: "native", States: nativeFixtureStates()},
		base:    "/api/v2/organizations/" + string(orgAProj1.project.OrganizationID) + "/projects/" + string(orgAProj2ID),
		token:   testHubAdminToken,
	}

	service := orgAProj1.service
	executor := hubProjectExecutor{service: service}

	contexts := make(chan context.Context, 1)
	service.echo.GET("/api/v2/organizations/:organization/project-pause-context", func(c echo.Context) error {
		contexts <- context.WithoutCancel(c.Request().Context())
		return c.NoContent(http.StatusOK)
	}, service.operatorAuthority)

	openContext := func(t *testing.T, org tracker.OrganizationID, token, connID string) context.Context {
		t.Helper()
		path := "/api/v2/organizations/" + string(org) + "/project-pause-context"
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodGet, path, token, nil), http.StatusOK)
		ctx := operatortool.BindConnection(<-contexts, connID, "project-pause-test")
		if err := executor.OpenConnection(ctx); err != nil {
			t.Fatal(err)
		}
		return ctx
	}

	adminOrgA := openContext(t, orgAProj1.project.OrganizationID, testHubAdminToken, "admin-org-a")
	operatorOrgA := openContext(t, orgAProj1.project.OrganizationID, orgAProj1.token, "operator-org-a")
	adminOrgB := openContext(t, orgBProj1.project.OrganizationID, testHubAdminToken, "admin-org-b")

	descriptor := hubTestPolicy()
	policyID := descriptor.ID
	for _, f := range []nativeFixture{orgAProj1, orgAProj2, orgBProj1} {
		approveHubTestPolicy(t, service, f.base+"/policy", descriptor)
	}

	createIssue := func(t *testing.T, f nativeFixture, key, title string) tracker.NativeIssue {
		t.Helper()
		resp := performHubAPIRequest(t, service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: key},
			Title:    title,
			Body:     "Complete the requested work." + issueContractTestSections,
			State:    "Todo",
		})
		requireNativeStatus(t, resp, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, resp, &issue)
		return issue
	}

	moveIssue := func(t *testing.T, f nativeFixture, issue tracker.NativeIssue, targetState, key string) {
		t.Helper()
		resp := performHubAPIRequest(t, service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: key},
			ExpectedRevision: issue.Revision,
			State:            targetState,
			Reason:           "user_requested",
		})
		requireNativeStatus(t, resp, http.StatusOK)
	}

	sendHeartbeat := func(t *testing.T, f nativeFixture, r runnerFixture) {
		t.Helper()
		heartbeat := performHubAPIRequest(t, service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, map[string]any{
			"display_name":      r.redemption.DisplayName,
			"capacity":          4,
			"version":           r.redemption.Version,
			"backend_isolation": r.redemption.BackendIsolation,
			"capacity_configuration": runnerauth.CapacityConfig{
				Revision:     strings.Repeat("c", 64),
				LocalLimit:   4,
				ClientLimit:  4,
				RuntimeLimit: 4,
				Manageable:   true,
				ObservedAt:   clock(),
			},
		})
		requireNativeStatus(t, heartbeat, http.StatusOK)
	}

	enrollRunner := func(t *testing.T, f nativeFixture) runnerFixture {
		t.Helper()
		r := prepareRunnerForScope(t, f, "projects", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
		r.redemption.Capacity = 4
		r.enroll(t)
		sendHeartbeat(t, f, r)
		return r
	}

	tryClaim := func(t *testing.T, f nativeFixture, r runnerFixture, sessionID string) (tracker.NativeLease, int) {
		t.Helper()
		resp := performHubAPIRequest(t, service, http.MethodPost, f.base+"/claims", r.redemption.Credential, tracker.NativeClaim{
			PolicyID:      policyID,
			MachineID:     r.binding.MachineID,
			SessionID:     sessionID,
			TTLSeconds:    120,
			ProtocolMajor: tracker.NativeProtocolMajor,
			Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
		})
		if resp.Code == http.StatusOK || resp.Code == http.StatusCreated {
			var lease tracker.NativeLease
			decodeHubResponse(t, resp, &lease)
			return lease, resp.Code
		}
		return tracker.NativeLease{}, resp.Code
	}

	readNativeProject := func(t *testing.T, ctx context.Context, projectID tracker.ProjectID) tracker.NativeProject {
		t.Helper()
		res, err := executor.Execute(ctx, operatortool.Call{
			Name:      "get_native_project",
			Arguments: json.RawMessage(`{"project_id":"` + string(projectID) + `"}`),
		})
		if err != nil {
			t.Fatalf("get_native_project: %v", err)
		}
		var envelope struct {
			Data tracker.NativeProject `json:"data"`
		}
		if err := json.Unmarshal(res.Content, &envelope); err != nil {
			t.Fatalf("decode get_native_project: %v", err)
		}
		return envelope.Data
	}

	decodePauseAction := func(t *testing.T, content json.RawMessage) ProjectPauseView {
		t.Helper()
		var action chatpkg.Action
		if err := json.Unmarshal(content, &action); err != nil {
			t.Fatalf("decode action: %v", err)
		}
		if action.Status != chatpkg.ActionSucceeded {
			t.Fatalf("action status=%q, want %q (raw=%s)", action.Status, chatpkg.ActionSucceeded, content)
		}
		var view ProjectPauseView
		if err := json.Unmarshal([]byte(action.Result), &view); err != nil {
			t.Fatalf("decode pause view from action.Result=%q: %v", action.Result, err)
		}
		return view
	}

	readLocalConfig := func(t *testing.T, ctx context.Context, projectID tracker.ProjectID) runnerauth.ProjectConfiguration {
		t.Helper()
		res, err := executor.Execute(ctx, operatortool.Call{
			Name:      operatortool.LocalProjectConfiguration,
			Arguments: json.RawMessage(`{"project_id":"` + string(projectID) + `"}`),
		})
		if err != nil {
			t.Fatalf("local_project_configuration: %v", err)
		}
		var cfg runnerauth.ProjectConfiguration
		if err := json.Unmarshal(res.Content, &cfg); err != nil {
			t.Fatalf("decode local_project_configuration: %v", err)
		}
		return cfg
	}

	// Seed work items and runners across both organizations and both projects in org A.
	_ = createIssue(t, orgAProj1, "a1-first", "Org A Proj 1 Issue 1")
	_ = createIssue(t, orgAProj1, "a1-second", "Org A Proj 1 Issue 2")
	issueA1Exit := createIssue(t, orgAProj1, "a1-exit", "Org A Proj 1 Exit Blocker")
	issueA2 := createIssue(t, orgAProj2, "a2-first", "Org A Proj 2 Issue 1")
	issueB1 := createIssue(t, orgBProj1, "b1-first", "Org B Proj 1 Issue 1")

	runnerA1 := enrollRunner(t, orgAProj1)
	runnerA2 := enrollRunner(t, orgAProj2)
	runnerB1 := enrollRunner(t, orgBProj1)

	t.Run("catalog_visibility_and_authorization", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			ctx      context.Context
			wantTool bool
		}{
			{"admin sees pause and unpause", adminOrgA, true},
			{"operator does not see pause and unpause", operatorOrgA, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defs, err := executor.ListTools(tc.ctx)
				if err != nil {
					t.Fatalf("ListTools: %v", err)
				}
				hasPause := slices.ContainsFunc(defs, func(d operatortool.Definition) bool { return d.Name == operatortool.PauseProject })
				hasUnpause := slices.ContainsFunc(defs, func(d operatortool.Definition) bool { return d.Name == operatortool.UnpauseProject })
				if hasPause != tc.wantTool || hasUnpause != tc.wantTool {
					t.Fatalf("visibility pause=%v unpause=%v, want %v", hasPause, hasUnpause, tc.wantTool)
				}
			})
		}

		for _, tc := range []struct {
			name      string
			ctx       context.Context
			tool      string
			projectID tracker.ProjectID
			input     any
			wantErr   error
		}{
			{"operator cannot pause", operatorOrgA, operatortool.PauseProject, orgAProj1.project.ID, operatortool.PauseProjectInput{Reason: "nope"}, operatortool.ErrAccessDenied},
			{"operator cannot unpause", operatorOrgA, operatortool.UnpauseProject, orgAProj1.project.ID, operatortool.UnpauseProjectInput{}, operatortool.ErrAccessDenied},
			{"org A admin cannot pause org B project", adminOrgA, operatortool.PauseProject, orgBProj1.project.ID, operatortool.PauseProjectInput{Reason: "cross-tenant"}, nil},
			{"org B admin cannot unpause org A project", adminOrgB, operatortool.UnpauseProject, orgAProj1.project.ID, operatortool.UnpauseProjectInput{}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := executor.Execute(tc.ctx, projectCall(t, tc.tool, string(tc.projectID), "auth-"+tc.name, tc.input))
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("validation_and_foreign_exit_issue_refusal", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			input operatortool.PauseProjectInput
		}{
			{"whitespace reason", operatortool.PauseProjectInput{Reason: "   "}},
			{"nonexistent native id", operatortool.PauseProjectInput{Reason: "hold", ExitIssue: "wi_does_not_exist"}},
			{"nonexistent issue number", operatortool.PauseProjectInput{Reason: "hold", ExitIssue: "#99999"}},
			{"whitespace exit issue", operatortool.PauseProjectInput{Reason: "hold", ExitIssue: "   "}},
			{"same-org foreign project issue", operatortool.PauseProjectInput{Reason: "hold", ExitIssue: string(issueA2.WorkItemID)}},
			{"cross-org foreign issue", operatortool.PauseProjectInput{Reason: "hold", ExitIssue: string(issueB1.WorkItemID)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := executor.Execute(adminOrgA, projectCall(t, operatortool.PauseProject, string(orgAProj1.project.ID), "invalid-"+tc.name, tc.input))
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				var reqErr *operatortool.RequestError
				var nativeErr *hubapi.NativeError
				switch {
				case errors.Is(err, operatortool.ErrInvalidArguments):
				case errors.As(err, &reqErr) && reqErr.Code == "invalid_request":
				case errors.As(err, &nativeErr) && nativeErr.Code == "invalid_request":
				default:
					t.Fatalf("unexpected error classification %T: %v", err, err)
				}
			})
		}
	})

	t.Run("pause_blocks_new_claims_preserves_active_lease_and_isolates_other_projects", func(t *testing.T) {
		activeLease, code := tryClaim(t, orgAProj1, runnerA1, "sess-active-before-pause")
		if (code != http.StatusOK && code != http.StatusCreated) || activeLease.WorkItemID == "" {
			t.Fatalf("initial claim status=%d lease=%+v", code, activeLease)
		}

		pauseRes, err := executor.Execute(adminOrgA, projectCall(t, operatortool.PauseProject, string(orgAProj1.project.ID), "pause-manual-1", operatortool.PauseProjectInput{
			Reason: "release freeze",
		}))
		if err != nil {
			t.Fatalf("pause_project: %v", err)
		}
		pauseView := decodePauseAction(t, pauseRes.Content)
		if !pauseView.Paused || pauseView.PauseReason != "release freeze" || pauseView.PausedAt == nil || !pauseView.PausedAt.Equal(baseTime) {
			t.Fatalf("unexpected pause view: %+v", pauseView)
		}

		// Both get_native_project and local_project_configuration return typed pause fields.
		nativeProj := readNativeProject(t, adminOrgA, orgAProj1.project.ID)
		if !nativeProj.Paused || nativeProj.PauseReason != "release freeze" || nativeProj.PausedAt == nil || !nativeProj.PausedAt.Equal(baseTime) {
			t.Fatalf("get_native_project missing pause fields: %+v", nativeProj)
		}
		localCfg := readLocalConfig(t, adminOrgA, orgAProj1.project.ID)
		if !localCfg.Paused || localCfg.PauseReason != "release freeze" || localCfg.PausedAt == nil || !localCfg.PausedAt.Equal(baseTime) {
			t.Fatalf("local_project_configuration missing pause fields: %+v", localCfg)
		}

		// New claim on paused orgAProj1 is refused (other issues are still in Todo).
		if _, code := tryClaim(t, orgAProj1, runnerA1, "sess-blocked-while-paused"); code != http.StatusConflict {
			t.Fatalf("claim while paused status=%d, want 409", code)
		}

		// Unrelated project in same org (orgAProj2) and other org (orgBProj1) stay eligible.
		leaseA2, codeA2 := tryClaim(t, orgAProj2, runnerA2, "sess-a2-eligible")
		if (codeA2 != http.StatusOK && codeA2 != http.StatusCreated) || leaseA2.WorkItemID != issueA2.WorkItemID {
			t.Fatalf("unrelated project orgAProj2 claim status=%d lease=%+v", codeA2, leaseA2)
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj2.base+"/leases/"+string(leaseA2.ID)+"/release", runnerA2.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: leaseA2.FencingToken, Reason: "completed"}), http.StatusNoContent)

		leaseB1, codeB1 := tryClaim(t, orgBProj1, runnerB1, "sess-b1-eligible")
		if (codeB1 != http.StatusOK && codeB1 != http.StatusCreated) || leaseB1.WorkItemID != issueB1.WorkItemID {
			t.Fatalf("other org orgBProj1 claim status=%d lease=%+v", codeB1, leaseB1)
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgBProj1.base+"/leases/"+string(leaseB1.ID)+"/release", runnerB1.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: leaseB1.FencingToken, Reason: "completed"}), http.StatusNoContent)

		// Active lease on paused orgAProj1 still renews and completes cleanly.
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj1.base+"/leases/"+string(activeLease.ID)+"/renew", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: activeLease.FencingToken,
			TTLSeconds:   120,
		}), http.StatusOK)
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj1.base+"/leases/"+string(activeLease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{
			FencingToken: activeLease.FencingToken,
			Reason:       "completed",
		}), http.StatusNoContent)

		// Manual unpause restores dispatch and clears pause fields.
		unpauseRes, err := executor.Execute(adminOrgA, projectCall(t, operatortool.UnpauseProject, string(orgAProj1.project.ID), "unpause-manual-1", operatortool.UnpauseProjectInput{}))
		if err != nil {
			t.Fatalf("unpause_project: %v", err)
		}
		unpauseView := decodePauseAction(t, unpauseRes.Content)
		if unpauseView.Paused || unpauseView.PauseReason != "" || unpauseView.PausedAt != nil {
			t.Fatalf("unexpected unpause view: %+v", unpauseView)
		}
		afterUnpauseProj := readNativeProject(t, adminOrgA, orgAProj1.project.ID)
		if afterUnpauseProj.Paused || afterUnpauseProj.PauseReason != "" || afterUnpauseProj.PausedAt != nil {
			t.Fatalf("get_native_project not cleared after unpause: %+v", afterUnpauseProj)
		}
		afterUnpauseCfg := readLocalConfig(t, adminOrgA, orgAProj1.project.ID)
		if afterUnpauseCfg.Paused || afterUnpauseCfg.PauseReason != "" || afterUnpauseCfg.PausedAt != nil {
			t.Fatalf("local_project_configuration not cleared after unpause: %+v", afterUnpauseCfg)
		}

		resumedLease, code := tryClaim(t, orgAProj1, runnerA1, "sess-after-manual-unpause")
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("claim after manual unpause status=%d, want 200/201", code)
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj1.base+"/leases/"+string(resumedLease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: resumedLease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	})

	t.Run("time_based_exit_condition", func(t *testing.T) {
		exitAt := baseTime.Add(15 * time.Minute)
		_, err := executor.Execute(adminOrgA, projectCall(t, operatortool.PauseProject, string(orgAProj1.project.ID), "pause-time-exit", operatortool.PauseProjectInput{
			Reason: "maintenance window",
			ExitAt: &exitAt,
		}))
		if err != nil {
			t.Fatalf("pause_project with exit_at: %v", err)
		}

		proj := readNativeProject(t, adminOrgA, orgAProj1.project.ID)
		if !proj.Paused || proj.PauseExitAt == nil || !proj.PauseExitAt.Equal(exitAt) {
			t.Fatalf("expected pause_exit_at=%v, got %+v", exitAt, proj)
		}
		if _, code := tryClaim(t, orgAProj1, runnerA1, "sess-before-exit-at"); code != http.StatusConflict {
			t.Fatalf("claim before exit_at status=%d, want 409", code)
		}

		setClock(exitAt.Add(time.Second))
		sendHeartbeat(t, orgAProj1, runnerA1)

		feature := service.ProjectPauseMaintenanceFeature()
		tenant := hubmaintenance.Tenant{Organization: string(orgAProj1.project.OrganizationID), Generation: 1}
		budget := hubmaintenance.Budget{Items: 10, Bytes: hubmaintenance.ByteLimit}
		outcome, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget)
		if err != nil {
			t.Fatalf("ProjectPauseMaintenanceFeature.Step: %v", err)
		}
		if !outcome.Progress {
			t.Fatalf("expected maintenance progress=true, got %+v", outcome)
		}

		projAfter := readNativeProject(t, adminOrgA, orgAProj1.project.ID)
		if projAfter.Paused || projAfter.PauseExitAt != nil {
			t.Fatalf("expected project unpaused after exit_at sweep: %+v", projAfter)
		}
		lease, code := tryClaim(t, orgAProj1, runnerA1, "sess-after-exit-at")
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("claim after exit_at status=%d, want 200/201", code)
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj1.base+"/leases/"+string(lease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	})

	t.Run("issue_based_exit_condition", func(t *testing.T) {
		_, err := executor.Execute(adminOrgA, projectCall(t, operatortool.PauseProject, string(orgAProj1.project.ID), "pause-issue-exit", operatortool.PauseProjectInput{
			Reason:    "waiting on blocker issue",
			ExitIssue: string(issueA1Exit.WorkItemID),
		}))
		if err != nil {
			t.Fatalf("pause_project with exit_issue: %v", err)
		}

		proj := readNativeProject(t, adminOrgA, orgAProj1.project.ID)
		if !proj.Paused || proj.PauseExitIssue != issueA1Exit.WorkItemID {
			t.Fatalf("expected pause_exit_issue=%q, got %+v", issueA1Exit.WorkItemID, proj)
		}
		if _, code := tryClaim(t, orgAProj1, runnerA1, "sess-before-exit-issue-terminal"); code != http.StatusConflict {
			t.Fatalf("claim before exit_issue terminal status=%d, want 409", code)
		}

		// Transition exit issue to terminal state (Done).
		moveIssue(t, orgAProj1, issueA1Exit, "Done", "close-exit-issue")

		// Even before periodic sweep runs, claim-time evaluation restores eligibility and clears pause.
		lease, code := tryClaim(t, orgAProj1, runnerA1, "sess-after-exit-issue-terminal")
		if code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("claim after exit_issue terminal status=%d, want 200/201", code)
		}
		requireNativeStatus(t, performHubAPIRequest(t, service, http.MethodPost, orgAProj1.base+"/leases/"+string(lease.ID)+"/release", runnerA1.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)

		// Verify pause columns were cleared in PostgreSQL (no historical marker acting as veto).
		if err := service.config.TenantRepository.ReadTenant(t.Context(), orgAProj1.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			meta, err := r.ProjectMetadata(t.Context(), orgAProj1.project.ID)
			if err != nil {
				return err
			}
			if meta.Settings.Paused || meta.Settings.PauseReason != "" || meta.Settings.PausedAt != nil || meta.Settings.PauseExitAt != nil || meta.Settings.PauseExitIssueID != "" {
				t.Fatalf("pause columns not cleared in PostgreSQL: %+v", meta.Settings)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
