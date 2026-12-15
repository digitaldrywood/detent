package hubserver

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresDecisionRequestRoundTripAndAuthorization(t *testing.T) {
	t.Parallel()
	repository, _ := hubPostgresRepository(t, 3)
	clock := &leaseTestClock{value: time.Now().UTC().Truncate(time.Microsecond)}
	service := openPostgresHubTestService(t, repository, Config{
		RunDetails: &memoryRunDetails{},
		Clock:      clock.Now,
		SecretKeys: secretTestKeys(t, "1", "1"),
	})
	service.config.NativeRunEvents = tenantNativeRunEventParticipant{service: service}
	organization, err := service.createNativeOrganizationFor(t.Context(), "Example organization")
	if err != nil {
		t.Fatal(err)
	}
	seedPostgresHubAdmin(t, repository, service, organization)
	service.localOrganization = string(organization.ID)

	projectPath := "/api/v2/organizations/" + string(organization.ID) + "/projects"
	projectResponse := performHubAPIRequest(t, service, http.MethodPost, projectPath, testHubAdminToken, map[string]any{
		"idempotency_key": "decision-project",
		"name":            "Example project",
		"grant_access":    true,
		"states": []tracker.NativeState{
			{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Blocked", "Done"}},
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Rework", "Blocked", "Done"}},
			{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Todo", "Blocked", "Done"}},
			{Name: "Blocked", Dispatchable: false, Transitions: []string{"Todo", "Rework", "Done"}},
			{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
		},
	})
	requireNativeStatus(t, projectResponse, http.StatusCreated)
	var project tracker.NativeProject
	decodeHubResponse(t, projectResponse, &project)

	descriptor := hubTestPolicy()
	policyRevision, err := eventstore.NewContent(service.config.RunDetails).PrepareProjectPolicy(t.Context(), organization.ID, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRevision.ProjectID = project.ID
	policyRevision.ApprovedBy = "test_hub_admin"
	policyRevision.ApprovedAt = clock.Now().UTC()
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ApproveProjectPolicy(t.Context(), policyRevision, "")
	}); err != nil {
		t.Fatal(err)
	}

	itemsPath := projectPath + "/" + string(project.ID) + "/work-items"
	createItem := func(key, title string) tracker.NativeIssue {
		resp := performHubAPIRequest(t, service, http.MethodPost, itemsPath, testHubAdminToken, tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: key},
			Title:    title,
			Body:     workItemRecordBody,
			State:    "Todo",
			Labels:   []string{"example-label"},
		})
		requireNativeStatus(t, resp, http.StatusOK)
		var out tracker.NativeIssue
		decodeHubResponse(t, resp, &out)
		return out
	}
	first := createItem("decision-issue-1", "First decision issue")
	second := createItem("decision-issue-2", "Second decision issue")

	startedAt := clock.Now().UTC()
	const (
		runnerID       = "runner_7a0e2c1a9b8d4e7f6a3b2c1d0e9f8a7b"
		machineID      = "machine_7a0e2c1a9b8d4e7f6a3b2c1d0e9f8a7b"
		workerCredID   = "credential_decision_worker"
		enrollmentID   = "enrollment_decision_worker"
		workerSecret   = "example_runner_decision_secret"
		readOnlyCredID = "credential_decision_readonly"
		readOnlySecret = "example_readonly_decision_secret"
	)
	workerHash := apikey.HashToken(workerSecret)
	readOnlyHash := apikey.HashToken(readOnlySecret)
	expires := startedAt.Add(time.Hour)
	if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: organization.ID, ID: workerCredID, Name: "Example runner",
			Hash: workerHash, Fingerprint: hubapi.TokenFingerprint(workerHash),
			Scope: "worker", NativeOnly: true, CreatedAt: startedAt, UpdatedAt: startedAt,
			ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service",
		}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization.ID, TokenID: workerCredID, ProjectID: project.ID}); err != nil {
			return err
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: organization.ID, ID: readOnlyCredID, Name: "Read-only viewer",
			Hash: readOnlyHash, Fingerprint: hubapi.TokenFingerprint(readOnlyHash),
			Scope: "operator", KeyScope: "read", NativeOnly: true, CreatedAt: startedAt, UpdatedAt: startedAt,
			ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service",
		}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization.ID, TokenID: readOnlyCredID, ProjectID: project.ID}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{
			OrganizationID: organization.ID, ID: enrollmentID, RunnerID: runnerID, MachineID: machineID,
			TokenHash: apikey.HashToken("example_enrollment_secret"), Scope: "projects",
			ProjectIDs: []tracker.ProjectID{project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Collaborate},
			CreatedAt: startedAt, ExpiresAt: expires, CreatedBy: "example-admin",
		}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), enrollmentID, runnerID, machineID, startedAt); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization.ID, ID: machineID, Hostname: "example-host", Capacity: 2, Version: "example"}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{
			OrganizationID: organization.ID, RunnerID: runnerID, MachineID: machineID,
			TokenID: workerCredID, EnrollmentID: enrollmentID, Scope: "projects", State: "active",
			Operations:  []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Collaborate},
			DisplayName: "Example runner", CapacityLimit: 2, ReportedCapacity: 2,
			ProjectIDs:   []tracker.ProjectID{project.ID},
			Availability: runnerstore.Availability{Timezone: "UTC", Windows: []string{"Mon-Sun 00:00-24:00"}},
			CreatedAt:    startedAt, ExpiresAt: expires, LastHeartbeatAt: startedAt,
		}); err != nil {
			return err
		}
		return w.UpdateRunnerCapacityConfig(t.Context(), runnerID, runnerauth.CapacityConfig{
			Revision: strings.Repeat("d", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: startedAt,
		})
	}); err != nil {
		t.Fatal(err)
	}

	acquire := func(item tracker.NativeIssue, session string) leasestore.Lease {
		t.Helper()
		var lease leasestore.Lease
		if err := repository.WriteTenant(t.Context(), organization.ID, corestore.Serving, func(w tenantstore.Writer) error {
			row, err := w.WorkItem(t.Context(), project.ID, item.WorkItemID)
			if err != nil {
				return err
			}
			lease, err = w.Claim(t.Context(), leasestore.Claim{
				IssueID: row.ID, ExpectedRevision: row.Revision,
				MachineID: machineID, SessionID: session,
				LeaseID: "lease_" + session, TTL: 5 * time.Minute,
			})
			if err != nil {
				return err
			}
			return w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{
				OrganizationID: organization.ID, LeaseID: lease.LeaseID,
				RunnerID: runnerID, AssignedAt: clock.Now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		return lease
	}

	parkWithDecision := func(item tracker.NativeIssue, session, question string) tracker.NativeIssue {
		lease := acquire(item, session)
		startResp := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(item.WorkItemID)+"/workflow", workerSecret, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: "start-" + session, LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken)},
			ExpectedRevision: item.Revision,
			State:            "In Progress",
			Reason:           "worker_progress",
		})
		requireNativeStatus(t, startResp, http.StatusOK)
		var started tracker.NativeIssue
		decodeHubResponse(t, startResp, &started)

		reasonDetail := "Work paused awaiting human decision.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"" + question + "\"\ndecision_request:\n  summary: \"Implementation is staged; awaiting service naming confirmation.\"\n  question: \"" + question + "\"\n  custom_allowed: true\n  options:\n    - label: \"Use example-api\"\n      consequence: \"Resumes in Rework with example-api naming.\"\n      target_state: Rework\n      recommended: true\n    - label: \"Keep legacy-api\"\n      consequence: \"Returns to Todo with legacy-api scope.\"\n      target_state: Todo\n```"
		resp := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(item.WorkItemID)+"/workflow", workerSecret, tracker.Transition{
			Mutation:         tracker.Mutation{IdempotencyKey: "park-" + session, LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken)},
			ExpectedRevision: started.Revision,
			State:            "Blocked",
			Reason:           "worker_progress",
			ReasonDetail:     reasonDetail,
			BlockerAttemptID: "att_" + session,
		})
		requireNativeStatus(t, resp, http.StatusOK)
		var blocked tracker.NativeIssue
		decodeHubResponse(t, resp, &blocked)
		return blocked
	}

	blockedFirst := parkWithDecision(first, "session-first", "Which service name should first issue use?")
	blockedSecond := parkWithDecision(second, "session-second", "Which service name should second issue use?")

	if blockedFirst.DecisionRequest == nil || blockedFirst.DecisionRequest.Question != "Which service name should first issue use?" {
		t.Fatalf("blockedFirst.DecisionRequest = %#v", blockedFirst.DecisionRequest)
	}
	if len(blockedFirst.DecisionRequest.Options) != 2 || !blockedFirst.DecisionRequest.Options[0].Recommended || blockedFirst.DecisionRequest.Options[0].TargetState != "Rework" {
		t.Fatalf("blockedFirst.DecisionRequest.Options = %#v", blockedFirst.DecisionRequest.Options)
	}
	if blockedSecond.DecisionRequest == nil || blockedSecond.DecisionRequest.Question != "Which service name should second issue use?" {
		t.Fatalf("blockedSecond.DecisionRequest = %#v", blockedSecond.DecisionRequest)
	}

	// Verify HTTP work_item read returns typed decision_request.
	getResp := performHubAPIRequest(t, service, http.MethodGet, itemsPath+"/"+string(first.WorkItemID), testHubAdminToken, nil)
	requireNativeStatus(t, getResp, http.StatusOK)
	var readFirst tracker.NativeIssue
	decodeHubResponse(t, getResp, &readFirst)
	if readFirst.DecisionRequest == nil || readFirst.DecisionRequest.Question != "Which service name should first issue use?" || len(readFirst.DecisionRequest.Options) != 2 {
		t.Fatalf("GET work_item DecisionRequest = %#v", readFirst.DecisionRequest)
	}

	// Verify explain_item HTTP read returns required_gate.decision_request and human_action.
	explainResp := performHubAPIRequest(t, service, http.MethodGet, itemsPath+"/"+string(first.WorkItemID)+"/explanation", testHubAdminToken, nil)
	requireNativeStatus(t, explainResp, http.StatusOK)
	var explanation explain.IssueExplanation
	decodeHubResponse(t, explainResp, &explanation)
	if explanation.RequiredGate.DecisionRequest == nil || explanation.RequiredGate.DecisionRequest.Question != "Which service name should first issue use?" {
		t.Fatalf("Explain RequiredGate.DecisionRequest = %#v", explanation.RequiredGate.DecisionRequest)
	}
	if explanation.RequiredGate.HumanAction != "Which service name should first issue use?" {
		t.Fatalf("Explain RequiredGate.HumanAction = %q", explanation.RequiredGate.HumanAction)
	}

	// Verify unauthorized (read-only) caller is refused when attempting to resolve.
	unauthResp := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(first.WorkItemID)+"/workflow", readOnlySecret, tracker.Transition{
		Mutation:         tracker.Mutation{IdempotencyKey: "unauth-resolve"},
		ExpectedRevision: readFirst.Revision,
		State:            "Rework",
		Reason:           "user_requested",
		ReasonDetail:     "Use example-api",
	})
	if unauthResp.Code != http.StatusForbidden && unauthResp.Code != http.StatusUnauthorized && unauthResp.Code != http.StatusNotFound {
		t.Fatalf("unauthorized resolve status = %d, want 401, 403, or 404; body=%s", unauthResp.Code, unauthResp.Body.String())
	}

	// Verify authorized human moving out of Blocked with empty reason_detail is refused.
	emptyResp := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(first.WorkItemID)+"/workflow", testHubAdminToken, tracker.Transition{
		Mutation:         tracker.Mutation{IdempotencyKey: "empty-resolve"},
		ExpectedRevision: readFirst.Revision,
		State:            "Rework",
		Reason:           "user_requested",
	})
	if emptyResp.Code != http.StatusUnprocessableEntity && emptyResp.Code != http.StatusBadRequest {
		t.Fatalf("empty reason_detail resolve status = %d, want 400 or 422; body=%s", emptyResp.Code, emptyResp.Body.String())
	}

	// Verify authorized human resolving with an answer moves item, clears decision_request, and posts answer comment.
	resolveResp := performHubAPIRequest(t, service, http.MethodPost, itemsPath+"/"+string(first.WorkItemID)+"/workflow", testHubAdminToken, tracker.Transition{
		Mutation:         tracker.Mutation{IdempotencyKey: "resolve-first"},
		ExpectedRevision: readFirst.Revision,
		State:            "Rework",
		Reason:           "user_requested",
		ReasonDetail:     "Use example-api",
	})
	requireNativeStatus(t, resolveResp, http.StatusOK)
	var resolved tracker.NativeIssue
	decodeHubResponse(t, resolveResp, &resolved)
	if resolved.State != "Rework" {
		t.Fatalf("resolved.State = %q, want Rework", resolved.State)
	}
	if resolved.DecisionRequest != nil {
		t.Fatalf("resolved.DecisionRequest = %#v, want nil", resolved.DecisionRequest)
	}

	// Verify subsequent work_item and explain_item reads have nil DecisionRequest, while second item still has its own.
	afterResp := performHubAPIRequest(t, service, http.MethodGet, itemsPath+"/"+string(first.WorkItemID), testHubAdminToken, nil)
	requireNativeStatus(t, afterResp, http.StatusOK)
	var afterFirst tracker.NativeIssue
	decodeHubResponse(t, afterResp, &afterFirst)
	if afterFirst.DecisionRequest != nil {
		t.Fatalf("afterFirst.DecisionRequest = %#v, want nil", afterFirst.DecisionRequest)
	}
	afterSecondResp := performHubAPIRequest(t, service, http.MethodGet, itemsPath+"/"+string(second.WorkItemID), testHubAdminToken, nil)
	requireNativeStatus(t, afterSecondResp, http.StatusOK)
	var afterSecond tracker.NativeIssue
	decodeHubResponse(t, afterSecondResp, &afterSecond)
	if afterSecond.DecisionRequest == nil || afterSecond.DecisionRequest.Question != "Which service name should second issue use?" {
		t.Fatalf("afterSecond.DecisionRequest = %#v, want preserved", afterSecond.DecisionRequest)
	}

	// Verify answer comment was persisted on first item.
	commentsResp := performHubAPIRequest(t, service, http.MethodGet, itemsPath+"/"+string(first.WorkItemID)+"/comments", testHubAdminToken, nil)
	requireNativeStatus(t, commentsResp, http.StatusOK)
	var commentPage struct {
		Items []tracker.NativeComment `json:"items"`
	}
	decodeHubResponse(t, commentsResp, &commentPage)
	foundAnswer := false
	for _, c := range commentPage.Items {
		if strings.Contains(c.Body, "Use example-api") {
			foundAnswer = true
			break
		}
	}
	if !foundAnswer {
		t.Fatalf("expected answer comment containing %q, got %#v", "Use example-api", commentPage.Items)
	}
}
