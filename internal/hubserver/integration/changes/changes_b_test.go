package changes_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/changefiles/sourcetest"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type changesLandingCapacityFixture struct {
	hubfixture.Native
	descriptor policy.Descriptor
}

type changesDuplicateChallenge struct {
	PossibleDuplicates []hubscope.PossibleDuplicate `json:"possible_duplicates"`
	ChallengeToken     string                       `json:"challenge_token"`
}

func changesSetFixtureStates(t *testing.T, f hubfixture.Native, states []tracker.NativeState) {
	t.Helper()
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		record.States = states
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func changesNewLandingCapacityFixture(t *testing.T, name string, github bool) changesLandingCapacityFixture {
	t.Helper()
	f := hubfixture.NewNative(t, nil, "", name)
	changesSetFixtureStates(t, f, hubserver.HostedProjectStates())
	descriptor := hubfixture.Policy()
	descriptor.Gates.GitHubPullRequest = github
	descriptor = descriptor.WithID()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
	return changesLandingCapacityFixture{Native: f, descriptor: descriptor}
}

func changesCreateIndependentIssue(t *testing.T, request tracker.CreateIssue, send func(tracker.CreateIssue) *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	if !strings.Contains(request.Body, "## Acceptance criteria") {
		request.Body += hubfixture.IssueContractSections
	}
	response := send(request)
	if response.Code == http.StatusConflict {
		var failure hubapi.APIErrorResponse
		hubfixture.Decode(t, response, &failure)
		var challenge changesDuplicateChallenge
		hubfixture.Decode(t, response, &challenge)
		if failure.Code != "possible_duplicates" || challenge.ChallengeToken == "" || len(challenge.PossibleDuplicates) == 0 {
			t.Fatalf("independent fixture challenge: %s", response.Body.String())
		}
		request.ChallengeToken = challenge.ChallengeToken
		for _, match := range challenge.PossibleDuplicates {
			request.NotDuplicateOf = append(request.NotDuplicateOf, match.Number)
		}
		response = send(request)
	}
	hubfixture.RequireStatus(t, response, http.StatusOK)
	return response
}

func (f changesLandingCapacityFixture) ready(t *testing.T, name string) tracker.NativeIssue {
	t.Helper()
	response := changesCreateIndependentIssue(t, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-" + name}, Title: name, Body: hubfixture.IssueContractSections, State: "Merging"}, func(request tracker.CreateIssue) *httptest.ResponseRecorder {
		return f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, request)
	})
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/changes"
	response = f.Hub.Request(t, http.MethodPost, path, f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change-" + name}, Title: name})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var change tracker.ChangeRequest
	hubfixture.Decode(t, response, &change)
	input := hubfixture.ChangeInput()
	input.PolicyID = f.descriptor.ID
	bundle := sourcetest.Source(t, &input)
	path += "/" + change.ID
	response = f.Hub.Request(t, http.MethodPost, path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "publish-" + name}, ChangeVersionInput: input, SourceBundle: bundle})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var version tracker.ChangeVersion
	hubfixture.Decode(t, response, &version)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/versions/"+version.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "review-" + name}, Decision: "approved"}), http.StatusOK)
	return issue
}

func (f changesLandingCapacityFixture) claim(t *testing.T, r hubfixture.Runner, issue tracker.NativeIssue, session string, capacity int, states ...string) *httptest.ResponseRecorder {
	t.Helper()
	claim := tracker.NativeClaim{LandingCapacity: capacity, WorkflowStates: states, PolicyID: f.descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: r.Binding.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	return f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
}

func changesClaimAttempt(t *testing.T, f hubfixture.Native, worker, hostname, session string, item tracker.NativeWorkItemID, policyIDs ...string) tracker.NativeLease {
	t.Helper()
	machineID := f.Runners[worker].Identity.MachineID
	report := map[string]any{"id": machineID, "hostname": hostname, "display_name": "Example runner", "version": "test", "capacity": 1, "backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Hub.Now()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(machineID)+"/heartbeat", worker, report), http.StatusOK)
	policyID := hubfixture.Policy().ID
	if len(policyIDs) > 0 {
		policyID = policyIDs[0]
	}
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{
		PolicyID: policyID, WorkItemID: item, MachineID: machineID, SessionID: session,
		TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func TestRequestChangesReturnsToWork(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		from        string
		want        string
		wantComment bool
	}{
		{name: "review returns to In Progress", from: "Human Review", want: "In Progress", wantComment: true},
		{name: "landing lane returns to In Progress", from: "Merging", want: "In Progress", wantComment: true},
		{name: "a working item stays where it is", from: "In Progress", want: "In Progress", wantComment: true},
		{name: "an operator hold stays where it is", from: "Blocked", want: "Blocked", wantComment: true},
		{name: "an intake item stays where it is", from: "Backlog", want: "Backlog", wantComment: true},
		{name: "a finished item is untouched", from: "Done", want: "Done", wantComment: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewNative(t, nil, "", "rework")
			changesSetFixtureStates(t, f, hubserver.HostedProjectStates())
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "work"}, Title: "Rework me", Body: hubfixture.IssueContractSections, State: test.from})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var issue tracker.NativeIssue
			hubfixture.Decode(t, response, &issue)
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/changes"
			response = f.Hub.Request(t, http.MethodPost, path, f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Native change"})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var change tracker.ChangeRequest
			hubfixture.Decode(t, response, &change)
			path += "/" + change.ID
			response = f.Hub.Request(t, http.MethodPost, path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "publish"}, ChangeVersionInput: hubfixture.ChangeInput()})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var version tracker.ChangeVersion
			hubfixture.Decode(t, response, &version)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/versions/"+version.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "rework"}, Decision: "changes_requested", Body: "Move the link to the end of the row."}), http.StatusOK)
			response = f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID), f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &issue)
			if issue.State != test.want {
				t.Fatalf("after the request the item is in %s, want %s", issue.State, test.want)
			}
			response = f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID)+"/comments", f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var comments tracker.Page[tracker.NativeComment]
			hubfixture.Decode(t, response, &comments)
			found := false
			for _, comment := range comments.Items {
				if strings.Contains(comment.Body, "Changes requested on Change Request "+change.ID) && strings.Contains(comment.Body, "Move the link to the end of the row.") && comment.Actor.Kind == "human" {
					found = true
				}
			}
			if found != test.wantComment {
				t.Fatalf("instruction comment present = %t, want %t: %#v", found, test.wantComment, comments.Items)
			}
		})
	}
}

func TestRequestChangesOnAnOlderVersionMovesNothing(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewChange(t, nil)
	first := f.Publish(t, "v1", "")
	f.Publish(t, "v2", first.ID)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Path+"/versions/"+first.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "late"}, Decision: "changes_requested", Body: "About round one."}), http.StatusOK)
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(f.Issue.WorkItemID)+"/comments", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var comments tracker.Page[tracker.NativeComment]
	hubfixture.Decode(t, response, &comments)
	for _, comment := range comments.Items {
		if strings.Contains(comment.Body, "About round one.") {
			t.Fatalf("a decision on an older version reached the issue: %#v", comment)
		}
	}
	if len(f.Detail(t).Reviews) != 1 {
		t.Fatal("the late review was not recorded on the change")
	}
}

func TestPublishUnderTheDefaultPolicyLands(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		from        string
		want        string
		landingMode string
	}{
		{from: "Human Review", want: "Merging"},
		{from: "In Progress", want: "In Progress"},
		{from: "In Progress", want: "In Progress", landingMode: "rolling_barrier"},
	} {
		t.Run(test.from+"/"+test.landingMode, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewNative(t, nil, "", "default")
			changesSetFixtureStates(t, f, hubserver.HostedProjectStates())
			descriptor := hubfixture.Policy()
			if test.landingMode != "" {
				descriptor.Gates.LandingMode = test.landingMode
				descriptor.Gates.LandingCommandDigest = policy.Digest([]byte("make check-barrier"))
				descriptor = descriptor.WithID()
			}
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token, tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "work"}, Title: "Land me", State: test.from})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var issue tracker.NativeIssue
			hubfixture.Decode(t, response, &issue)
			var worker string
			var lease tracker.NativeLease
			if test.landingMode == "rolling_barrier" {
				worker = f.Worker(t, "legacy-worker")
				lease = changesClaimAttempt(t, f, worker, "legacy-machine", "legacy-session", issue.WorkItemID, descriptor.ID)
			}
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/changes"
			response = f.Hub.Request(t, http.MethodPost, path, f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Native change"})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var change tracker.ChangeRequest
			hubfixture.Decode(t, response, &change)
			path += "/" + change.ID
			input := hubfixture.ChangeInput()
			input.PolicyID = descriptor.ID
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "publish"}, ChangeVersionInput: input}), http.StatusOK)
			response = f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var detail tracker.ChangeDetail
			hubfixture.Decode(t, response, &detail)
			wantStatus := "reviewed"
			if test.landingMode == "rolling_barrier" {
				wantStatus = "stale_policy"
				request := tracker.LandChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "legacy-landing", LeaseID: lease.ID, FencingToken: lease.FencingToken}, MergeSHA: strings.Repeat("e", 40), BaseRef: "main", Method: "squash"}
				refused := f.Hub.Request(t, http.MethodPost, path+"/versions/"+detail.Change.CurrentVersion+"/landing", worker, request)
				hubfixture.RequireStatus(t, refused, http.StatusConflict)
				if !strings.Contains(refused.Body.String(), `"code":"not_reviewed"`) {
					t.Fatalf("legacy landing did not reach review authority: %s", refused.Body.String())
				}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
			}
			if detail.Summary.Status != wantStatus || detail.Summary.NativeReview != "not_required" {
				t.Fatalf("summary under the default policy = %#v, want %s with no review required", detail.Summary, wantStatus)
			}
			response = f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID), f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &issue)
			if issue.State != test.want {
				t.Fatalf("after publishing the item is in %s, want %s", issue.State, test.want)
			}
		})
	}
}

func TestRetiredLandingBarrierEndpoints(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			hubfixture.RequireStatus(t, f.Hub.Request(t, method, f.Base+"/landing-barrier", f.Token, nil), http.StatusNotFound)
		})
	}
}

func TestReviewConversationHistoryDoesNotVetoLanding(t *testing.T) {
	t.Parallel()
	refusal := "GitHub requires these review conversations to be resolved before the merge. Address each finding in Rework, then resolve its conversation with evidence of the fix or dismissal.\n- review-bot on internal/app.go:12: handle the empty case"
	for _, test := range []struct {
		name     string
		detail   string
		reentry  string
		publish  bool
		resolved bool
		want     bool
	}{
		{name: "runner re-entry recomputes readiness", detail: refusal, reentry: "runner", want: true},
		{name: "a human move into Merging releases the refusal", detail: refusal, reentry: "human", want: true},
		{name: "a newly published version releases the refusal", detail: refusal, reentry: "runner", publish: true, want: true},
		{name: "other landing refusals keep their retry path", detail: "GitHub refused the pull request operation: Pull Request is still a draft", reentry: "runner", want: true},
		{name: "a Rework that resolved the conversations releases the refusal", detail: refusal, reentry: "runner", resolved: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := changesNewLandingCapacityFixture(t, "review-refusal", true)
			issue := f.ready(t, "refused change")
			runner := hubfixture.PrepareRunner(t, f.Native, runnerauth.Read, runnerauth.Claim, runnerauth.Events, runnerauth.Collaborate, runnerauth.Heartbeat)
			runner.Enroll(t)
			runner.ReportCapacity(t)
			claimNumber := 0
			ready := func() bool {
				t.Helper()
				claimNumber++
				response := f.claim(t, runner, issue, fmt.Sprintf("readiness-%d", claimNumber), 1)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, response, &lease)
				if lease.ID == "" || lease.WorkItemID != issue.WorkItemID {
					t.Fatalf("landing claim = %+v", lease)
				}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
				return lease.ID != "" && lease.WorkItemID == issue.WorkItemID
			}
			if !ready() {
				t.Fatal("reviewed version was not ready before any refusal")
			}
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/workflow"
			move := func(state, detail string) {
				t.Helper()
				current := hubfixture.ReadWorkItem(t, f.Native, issue.WorkItemID, "")
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.Token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-" + state}, ExpectedRevision: current.Revision, State: state, Reason: "user_requested", ReasonDetail: detail}), http.StatusOK)
			}
			move("In Progress", test.detail)
			var recovery tracker.NativeRecovery
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, path[:len(path)-len("/workflow")]+"?view=recovery", f.Token, nil), &recovery)
			if len(recovery.History) != 1 || recovery.History[0].Data.FromState != "Merging" || recovery.History[0].Data.ReasonDetail != test.detail {
				t.Fatalf("recovery omitted the landing exit: %+v", recovery.History)
			}
			if test.reentry == "human" {
				move("Merging", "")
			} else {
				reentryDetail := "The run succeeded and opened Change Request change_1. The runner lands it next."
				if test.resolved {
					reentryDetail += " " + workspace.ReviewConversationsResolvedText
				}
				current := hubfixture.ReadWorkItem(t, f.Native, issue.WorkItemID, "")
				response := f.claim(t, runner, current, "runner-reentry", 1)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, response, &lease)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, runner.Redemption.Credential, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "runner-reentry", LeaseID: lease.ID, FencingToken: lease.FencingToken}, ExpectedRevision: current.Revision, State: "Merging", Reason: "worker_progress", ReasonDetail: reentryDetail}), http.StatusOK)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
			}
			var transition eventstore.Event
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				reader, ok := r.(eventstore.WorkflowTransitionReader)
				if !ok {
					return hubapi.ErrPostgresFeatureUnavailable
				}
				var err error
				transition, err = reader.LatestWorkflowTransition(t.Context(), f.Project.ID, issue.WorkItemID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if transition.ActorKind != test.reentry || transition.ToState != "Merging" {
				t.Fatalf("re-entry actor = %q, state = %q, want %s in Merging", transition.ActorKind, transition.ToState, test.reentry)
			}
			if test.publish {
				response := f.Hub.Request(t, http.MethodGet, strings.TrimSuffix(path, "/workflow")+"/changes", f.Token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var changes []tracker.ChangeRequest
				hubfixture.Decode(t, response, &changes)
				if len(changes) != 1 {
					t.Fatalf("changes = %+v", changes)
				}
				changePath := strings.TrimSuffix(path, "/workflow") + "/changes/" + changes[0].ID
				input := hubfixture.ChangeInput()
				input.PolicyID = f.descriptor.ID
				input.HeadSHA = strings.Repeat("c", 40)
				bundle := sourcetest.Source(t, &input)
				response = f.Hub.Request(t, http.MethodPost, changePath+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "republished"}, ExpectedVersionID: changes[0].CurrentVersion, ChangeVersionInput: input, SourceBundle: bundle})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var version tracker.ChangeVersion
				hubfixture.Decode(t, response, &version)
				if _, err := f.Hub.Repository.BackfillCurrentChangeReviews(t.Context(), f.Project.OrganizationID, eventstore.NewContent(f.Hub.Config.RunDetails), corestore.MaxPageSize); err != nil {
					t.Fatal(err)
				}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, changePath+"/versions/"+version.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "approve-republished"}, Decision: "approved"}), http.StatusOK)
			}
			if got := ready(); got != test.want {
				t.Fatalf("landing ready = %t, want %t", got, test.want)
			}
		})
	}
}
