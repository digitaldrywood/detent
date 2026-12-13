package hubserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/gate"
	hubapi "github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	serverapi "github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

type pilotReviewVersion struct {
	path     string
	version  tracker.ChangeVersion
	human    bool
	ciStatus int
}

func pilotReviewVersions(t *testing.T, f *browserHostedFixture) []pilotReviewVersion {
	t.Helper()
	organization := f.service.config.Hosted.OrganizationID
	runner := pilotHostedRunner(t, f, 3)
	server := httptest.NewServer(f.service.Handler())
	t.Cleanup(server.Close)
	client, err := hubapi.New(hubapi.Config{URL: server.URL, TokenSource: func() string { return runner.Credential }, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	versions := make([]pilotReviewVersion, 0, 2)
	for _, project := range []string{f.project, f.privateProject} {
		base := "/api/v2/organizations/" + organization + "/projects/" + project
		response := f.page(t, "owner", base+"/policy")
		requireNativeStatus(t, response, http.StatusOK)
		var previous policy.Approval
		decodeHubResponse(t, response, &previous)
		descriptor := previous.Policy
		descriptor.Gates.RequiredChecks, descriptor.Gates.Validator = 1, true
		descriptor = descriptor.WithID()
		requireNativeStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/onboarding/policy", policy.Change{ExpectedID: previous.Policy.ID, Policy: descriptor}), http.StatusOK)
		principal := "pilot-ci-" + project
		seedHubAPIToken(t, f.service, principal, principal+"-credential", serverapi.APIScopeOperator)
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), tracker.OrganizationID(organization), corestore.Serving, func(w tenantstore.Writer) error {
			return w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: tracker.OrganizationID(organization), TokenID: principal, ProjectID: tracker.ProjectID(project)})
		}); err != nil {
			t.Fatal(err)
		}
		human := project == f.project
		rules := tracker.ChangeReviewPolicy{PolicyID: descriptor.ID, RequireReview: human, RequiredChecks: []tracker.ChangeCheckSpec{{Name: "test", PrincipalID: principal, WorkflowID: "ci.yml", WorkflowSHA256: policy.Digest([]byte("trusted pilot CI")), Source: "independent", MaxAgeSeconds: 3600}}}
		requireNativeStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/change-review-policy", tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "pilot-review-policy"}, Policy: rules}), http.StatusOK)
		response = createIndependentNativeIssue(t, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "pilot-policy-job"}, Title: "Pilot repository review journey", Body: issueContractTestSections, State: "Todo", Labels: []string{"pilot-review"}}, func(request tracker.CreateIssue) *httptest.ResponseRecorder {
			return f.setupRequest(t, "owner", http.MethodPost, base+"/work-items", request)
		})
		requireNativeStatus(t, response, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, response, &issue)
		path := base + "/work-items/" + string(issue.WorkItemID)
		response = performHubAPIRequest(t, f.service, http.MethodPost, base+"/claims", runner.Credential, tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: runner.MachineID, SessionID: "pilot-review-" + project, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}, LabelInclude: []string{"pilot-review"}})
		requireNativeStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		decodeHubResponse(t, response, &lease)
		native, err := client.Native(tracker.OrganizationID(organization), tracker.ProjectID(project))
		if err != nil {
			t.Fatal(err)
		}
		recordSession := func(role string) int64 {
			t.Helper()
			ctx := hubapi.WithMutationAuthority(t.Context(), native.Scope(), lease, nil)
			sessions := hubapi.NewRunnerSessions(native)
			now := f.service.config.Clock()
			id, err := sessions.StartSession(ctx, store.SessionStart{IssueID: string(issue.WorkItemID), StartedAt: now, AgentRole: role, Model: "example-model"})
			if err != nil {
				t.Fatal(err)
			}
			if err := sessions.FinishSession(ctx, id, store.SessionFinish{CompletedAt: now, FinalState: "completed"}); err != nil {
				t.Fatal(err)
			}
			if _, err := sessions.RecordUsageEvent(ctx, store.UsageEvent{IssueID: string(issue.WorkItemID), SessionID: id, StartedAt: now, FinishedAt: now, Outcome: "completed"}); err != nil {
				t.Fatal(err)
			}
			if _, err := sessions.RecordWorkflowPhaseEvent(ctx, store.WorkflowPhaseEvent{IssueID: string(issue.WorkItemID), SessionID: id, StartedAt: now, FinishedAt: now, PhaseType: store.WorkflowPhaseTypeAgentSession, PhaseName: "agent_active", Status: "completed"}); err != nil {
				t.Fatal(err)
			}
			return id
		}
		start := nativeStartedEvent(lease)
		start.Data.Identity.Role = "code"
		start.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", Activity: &workflowmetrics.ActivityProfile{Schema: 1, SessionID: 41}}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", runner.Credential, start), http.StatusOK)
		start.Data.Runtime.Activity.SessionID = recordSession("code")
		response = f.setupRequest(t, "owner", http.MethodPost, path+"/changes", tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "pilot-review-change"}, Title: "Pilot policy Change Request"})
		requireNativeStatus(t, response, http.StatusOK)
		var change tracker.ChangeRequest
		decodeHubResponse(t, response, &change)
		path += "/changes/" + change.ID
		input := changeTestInput()
		input.PolicyID, input.Repository = descriptor.ID, "https://github.com/example/"+project
		input.External = &tracker.ChangeExternalReference{Provider: "github", ID: "1", URL: input.Repository + "/pull/1"}
		input.RunID, input.AttemptID = start.Data.RunID, start.Data.AttemptID
		bundle := changeTestSource(t, &input, []byte("pilot source "+project))
		diff := tracker.AttemptDiffRequest{Producer: tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: start.Data.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken}, Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1}, BaseSHA: input.BaseSHA, HeadSHA: input.HeadSHA, Files: []tracker.AttemptDiffFile{{Path: "example.go", Status: tracker.DiffStatusModified, Patch: "@@ -1 +1 @@\n-old\n+new\n"}}}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, base+"/attempts/"+start.Data.AttemptID+"/diff", runner.Credential, diff), http.StatusAccepted)
		response = performHubAPIRequest(t, f.service, http.MethodPost, path+"/versions", runner.Credential, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "pilot-version", LeaseID: lease.ID, FencingToken: lease.FencingToken}, ChangeVersionInput: input, SourceBundle: bundle})
		requireNativeStatus(t, response, http.StatusOK)
		var version tracker.ChangeVersion
		decodeHubResponse(t, response, &version)
		if got := pilotChangeSummary(t, f, path); got.Status == "reviewed" || got.Checks != "missing" {
			t.Fatalf("missing CI marked ready: %+v", got)
		}
		response = performHubAPIRequest(t, f.service, http.MethodPost, path+"/versions/"+version.ID+"/checks", principal+"-credential", changeTestResult(version))
		versions = append(versions, pilotReviewVersion{path: path, version: version, human: human, ciStatus: response.Code})
		if got := pilotChangeSummary(t, f, path); got.Status != "needs_evidence" || got.Checks != "success" {
			t.Fatalf("missing validator marked ready: %+v", got)
		}
		validator := tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "pilot-validator", LeaseID: lease.ID, FencingToken: lease.FencingToken}, ExpectedVersionID: version.ID, Decision: "approved", Validator: &gate.ValidatorResult{SessionID: recordSession("validator"), VersionID: version.ID, Submitted: true, Verdict: "pass", Score: .95, Repository: version.Repository, BaseSHA: version.BaseSHA, HeadSHA: version.HeadSHA, DiffDigest: version.Source.DiffSHA256, CriteriaEvidence: []gate.CriterionEvidence{{Criterion: "Complete the requested work.", Kind: "test", Reference: "pilot_review_test.go:TestPilotHostedTwoRepositoryReadiness", Behavior: "A separate validator session reviews each repository version"}}}}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/versions/"+version.ID+"/reviews", runner.Credential, validator), http.StatusOK)
		finish := start
		finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "finish", 2, "succeeded"
		if human {
			finish.Data.CompletionBody = "Waiting for human review.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Review the change\n```"
			finish.Data.Disposition = &tracker.NativeDisposition{Status: "blocked", HumanAction: true}
		}
		item := base + "/work-items/" + string(issue.WorkItemID)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, item+"/events", runner.Credential, finish), http.StatusOK)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, base+"/leases/"+string(lease.ID)+"/release", runner.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	}
	return versions
}

func pilotChangeSummary(t *testing.T, f *browserHostedFixture, path string) tracker.ChangeSummary {
	t.Helper()
	response := f.page(t, "owner", path)
	requireNativeStatus(t, response, http.StatusOK)
	var detail tracker.ChangeDetail
	decodeHubResponse(t, response, &detail)
	return detail.Summary
}

func TestPilotHostedTwoRepositoryReadiness(t *testing.T) {
	t.Parallel()
	f, _, _ := pilotHostedJourney(t)
	versions := pilotReviewVersions(t, f)
	if len(versions) != 2 {
		t.Fatalf("repository versions = %d, want 2", len(versions))
	}
	for _, version := range versions {
		t.Run(version.version.Repository, func(t *testing.T) {
			summary := pilotChangeSummary(t, f, version.path)
			if version.ciStatus != http.StatusOK || summary.Checks != "success" || summary.ExternalReview != "external_gate" {
				t.Fatalf("independent CI or external gate = %d, %+v", version.ciStatus, summary)
			}
			if !version.human {
				if summary.NativeReview != "not_required" || summary.Status != "reviewed" {
					t.Fatalf("automatic policy review = %+v", summary)
				}
				return
			}
			if summary.NativeReview != "pending" || summary.Status != "needs_evidence" {
				t.Fatalf("human policy bypassed: %+v", summary)
			}
			path := version.path + "/versions/" + version.version.ID + "/reviews"
			review := tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "pilot-approval"}, Decision: "approved"}
			requireNativeStatus(t, f.page(t, "viewer", version.path), http.StatusOK)
			denied := f.setupRequest(t, "viewer", http.MethodPost, path, review)
			requireNativeStatus(t, denied, http.StatusForbidden)
			if !strings.Contains(denied.Body.String(), `"code":"access_denied"`) {
				t.Fatalf("viewer review refusal = %s", denied.Body.String())
			}
			if got := pilotChangeSummary(t, f, version.path); got.Status == "reviewed" {
				t.Fatal("denied review changed readiness")
			}
			requireNativeStatus(t, f.setupRequest(t, "owner", http.MethodPost, path, review), http.StatusOK)
			if got := pilotChangeSummary(t, f, version.path); got.Status != "reviewed" || got.NativeReview != "approved" || got.Checks != "success" || got.ExternalReview != "external_gate" {
				t.Fatalf("approved repository status = %+v", got)
			}
		})
	}
	if versions[0].version.PolicyID == versions[1].version.PolicyID || versions[0].version.ReviewPolicy.ID == versions[1].version.ReviewPolicy.ID {
		t.Fatal("repository policies share an identity")
	}
	t.Log("PILOT readiness independent_ci_http=200 validator_http=200 human_approval_http=200 checks=success human_before_review=needs_evidence human_after_review=reviewed automatic=reviewed external=external_gate repositories=2 shared_runner=true")
}
