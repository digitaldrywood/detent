package hubserver

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func TestWorkerFollowUpDoesNotBecomeOriginatingDependency(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 15, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	scope := nativeBoardFixtureScope(t, f)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), scope.Project)
		if err != nil {
			return err
		}
		project.States = append(project.States, tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo"}})
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	worker := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	worker.reportCapacity(t)

	originating := f.createIndependent(t, "Originating customer item")
	lease := nativeAttemptFixtureLease(t, worker, originating, "acceptance-followup")

	// Worker files an unrelated follow-up issue in Backlog during acceptance.
	followUpBody := issueorigin.Stamp(issueContractTestSections, issueorigin.Origin{
		Kind:        "worker",
		Instance:    string(worker.binding.MachineID),
		Source:      "acceptance-followup",
		Fingerprint: issueorigin.Fingerprint("unrelated-test-failure"),
	})
	followUpResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", worker.redemption.Credential, tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "worker-followup", LeaseID: lease.ID, FencingToken: lease.FencingToken},
		Title:    "Unrelated pre-existing failure",
		Body:     followUpBody,
		State:    "Backlog",
	})
	requireNativeStatus(t, followUpResp, http.StatusOK)
	var followUp tracker.NativeIssue
	decodeHubResponse(t, followUpResp, &followUp)

	// Worker reports run.finished referencing the worker-filed follow-up as a blocker.
	path := f.base + "/work-items/" + string(originating.WorkItemID)
	start := nativeStartedEvent(lease)
	start.IdempotencyKey = "followup-start"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, start), http.StatusOK)

	ref := fmt.Sprintf("%s#%d", f.project.ID, followUp.Number)
	finish := start
	finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "followup-finish", 2, "succeeded"
	finish.Data.Disposition = &tracker.NativeDisposition{
		Status: workpad.StatusBlocked,
		BlockerEvidence: []workpad.Blocker{{
			Owner:      workpad.BlockerOwnerOrchestrator,
			Ref:        ref,
			Identifier: ref,
			Predicate:  &workpad.Predicate{Type: workpad.PredicateIssueState, Ref: ref, Identifier: ref, States: []string{"Done"}},
		}},
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, finish), http.StatusOK)

	reloaded := readWorkItem(t, f, originating.WorkItemID, "")
	if err := f.service.hydrateWorkItemRelationshipFacts(t.Context(), scope, &reloaded); err != nil {
		t.Fatal(err)
	}
	if !reloaded.DependencyReady || len(reloaded.Dependencies) != 0 {
		t.Fatalf("worker follow-up became a required dependency: ready=%v deps=%v", reloaded.DependencyReady, reloaded.Dependencies)
	}

	// Human-declared customer dependency must still gate dispatch.
	humanBlocker := f.createIndependent(t, "Human-declared prerequisite")
	depResp := performHubAPIRequest(t, f.service, http.MethodPost, path+"/dependencies", f.token, tracker.DependencyMutation{
		Mutation:          tracker.Mutation{IdempotencyKey: "human-dep"},
		ExpectedRevision:  reloaded.Revision,
		RelatedWorkItemID: humanBlocker.WorkItemID,
		Operation:         "add",
	})
	requireNativeStatus(t, depResp, http.StatusOK)
	gated := readWorkItem(t, f, originating.WorkItemID, "")
	if err := f.service.hydrateWorkItemRelationshipFacts(t.Context(), scope, &gated); err != nil {
		t.Fatal(err)
	}
	if gated.DependencyReady || !slices.Equal(gated.Dependencies, []tracker.NativeWorkItemID{humanBlocker.WorkItemID}) {
		t.Fatalf("human-declared dependency did not gate dispatch: ready=%v deps=%v", gated.DependencyReady, gated.Dependencies)
	}
}

func TestWorkerDependencyWriteLeaseFencing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 16, 0, 0, 0, time.UTC)
	currentTime := now
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return currentTime }})
	otherProject := newNativeFixture(t, f.service, f.project.OrganizationID, "other-project")
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	approveHubTestPolicy(t, f.service, otherProject.base+"/policy", hubTestPolicy())

	worker := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	worker.reportCapacity(t)

	otherWorker := prepareRunner(t, otherProject, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	otherWorker.enroll(t)
	otherWorker.reportCapacity(t)

	// Target item has ZERO previous attempts.
	source := f.createIndependent(t, "Zero-attempt source item")
	blocker := f.createIndependent(t, "Candidate blocker")
	otherItem := f.createIndependent(t, "Other item in same project")
	foreignItem := otherProject.createIndependent(t, "Item in other project")

	wrongItemLease := nativeAttemptFixtureLease(t, worker, otherItem, "wrong-item-lease")
	wrongProjectLease := nativeAttemptFixtureLease(t, otherWorker, foreignItem, "wrong-project-lease")

	expiredSource := f.createIndependent(t, "Expired lease item")
	expiredLease := nativeAttemptFixtureLease(t, worker, expiredSource, "expired-lease")
	currentTime = now.Add(2 * time.Hour)

	scope := nativeBoardFixtureScope(t, f)
	for _, tc := range []struct {
		name         string
		target       tracker.NativeIssue
		leaseID      tracker.LeaseID
		fencingToken tracker.FencingToken
	}{
		{name: "missing lease on zero-attempt item", target: source},
		{name: "expired lease", target: expiredSource, leaseID: expiredLease.ID, fencingToken: expiredLease.FencingToken},
		{name: "wrong-item lease on zero-attempt item", target: source, leaseID: wrongItemLease.ID, fencingToken: wrongItemLease.FencingToken},
		{name: "wrong-project lease on zero-attempt item", target: source, leaseID: wrongProjectLease.ID, fencingToken: wrongProjectLease.FencingToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := f.base + "/work-items/" + string(tc.target.WorkItemID)
			depResp := performHubAPIRequest(t, f.service, http.MethodPost, path+"/dependencies", worker.redemption.Credential, tracker.DependencyMutation{
				Mutation:          tracker.Mutation{IdempotencyKey: "direct-" + tc.name, LeaseID: tc.leaseID, FencingToken: tc.fencingToken},
				ExpectedRevision:  tc.target.Revision,
				RelatedWorkItemID: blocker.WorkItemID,
				Operation:         "add",
			})
			if depResp.Code == http.StatusOK {
				t.Fatalf("direct worker dependency write succeeded unexpectedly: %s", depResp.Body.String())
			}

			ref := fmt.Sprintf("%s#%d", f.project.ID, blocker.Number)
			finishEvent := tracker.NativeRunEvent{
				Mutation:      tracker.Mutation{IdempotencyKey: "event-" + tc.name, LeaseID: tc.leaseID, FencingToken: tc.fencingToken},
				Type:          "run.finished",
				SchemaVersion: 1,
				Data: tracker.NativeRunData{
					Sequence:     1,
					LeaseID:      tc.leaseID,
					FencingToken: tc.fencingToken,
					RunID:        "run_" + tc.name,
					AttemptID:    "att_" + tc.name,
					PolicyID:     hubTestPolicy().ID,
					Outcome:      "succeeded",
					Disposition: &tracker.NativeDisposition{
						Status: workpad.StatusBlocked,
						BlockerEvidence: []workpad.Blocker{{
							Owner:      workpad.BlockerOwnerOrchestrator,
							Ref:        ref,
							Identifier: ref,
							Predicate:  &workpad.Predicate{Type: workpad.PredicateIssueState, Ref: ref, Identifier: ref, States: []string{"Done"}},
						}},
					},
				},
			}
			eventResp := performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, finishEvent)
			if eventResp.Code == http.StatusOK {
				t.Fatalf("runner-reported dependency event succeeded unexpectedly: %s", eventResp.Body.String())
			}

			reloaded := readWorkItem(t, f, tc.target.WorkItemID, "")
			if err := f.service.hydrateWorkItemRelationshipFacts(t.Context(), scope, &reloaded); err != nil {
				t.Fatal(err)
			}
			if len(reloaded.Dependencies) != 0 {
				t.Fatalf("refused worker dependency write created edge: %v", reloaded.Dependencies)
			}
		})
	}
}
