package workrecords_test

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresCookieIssueLifecycle(t *testing.T) {
	t.Parallel()
	f, project, base := hubfixture.OpenHostedSecurity(t)
	owner := f.User(t, "owner", "owner", "owner@example.test", "write", "")
	if err := f.Repository.WriteTenant(t.Context(), f.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), project)
		if err != nil {
			return err
		}
		record.States = hubrecords.NativeTriageStates(append(humanWorkflowFixtureStates(), tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo", "Cancelled"}}))
		record.Settings.DuplicateChallenge = true
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	configureHumanWorkflowProject(t, f.Hub, f.Primary, project)
	if err := f.Repository.ReadTenant(t.Context(), f.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		state, err := r.(searchstore.DuplicateSourceReader).DuplicateSourceState(t.Context(), project)
		if err == nil && !state.Ready {
			t.Fatal("cookie lifecycle must start with a ready duplicate index")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	items := base + "/work-items"
	create := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "cookie-lifecycle-create"}, Title: "Example cookie lifecycle", Body: workItemRecordBody, State: "Backlog", Type: "bug"}
	created := f.Request(t, owner, http.MethodPost, items, create)
	hubfixture.RequireStatus(t, created, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, created, &issue)
	if issue.WorkItemID == "" || issue.State != "Backlog" || issue.Body != create.Body || issue.Actor.Kind != "human" {
		t.Fatal("cookie creation lost issue identity, body, state or actor")
	}
	replayed := f.Request(t, owner, http.MethodPost, items, create)
	hubfixture.RequireStatus(t, replayed, http.StatusOK)
	if !bytes.Equal(created.Body.Bytes(), replayed.Body.Bytes()) {
		t.Fatal("cookie create replay changed the canonical response")
	}
	itemPath := items + "/" + string(issue.WorkItemID)
	read := f.Request(t, owner, http.MethodGet, itemPath, nil)
	hubfixture.RequireStatus(t, read, http.StatusOK)
	var opened tracker.NativeIssue
	hubfixture.Decode(t, read, &opened)
	if opened.WorkItemID != issue.WorkItemID || opened.Body != create.Body || opened.State != "Backlog" {
		t.Fatal("opening the cookie-created issue lost content or state")
	}
	comment := f.Request(t, owner, http.MethodPost, itemPath+"/comments", tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "cookie-lifecycle-comment"}, Body: "Example lifecycle observation"})
	hubfixture.RequireStatus(t, comment, http.StatusOK)
	var observation tracker.NativeComment
	hubfixture.Decode(t, comment, &observation)
	if observation.WorkItemID != issue.WorkItemID || observation.Body != "Example lifecycle observation" {
		t.Fatal("cookie comment lost its issue or body")
	}
	var firstTransition tracker.NativeIssue
	for index, target := range []string{"Todo", "Cancelled", "Todo"} {
		previous := issue
		transition := tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("cookie-lifecycle-transition-%d", index)}, ExpectedRevision: previous.Revision, State: target, Reason: "user_requested"}
		response := f.Request(t, owner, http.MethodPost, itemPath+"/workflow", transition)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		hubfixture.Decode(t, response, &issue)
		if issue.State != target || issue.Revision != previous.Revision+1 || issue.Body != create.Body || issue.WorkItemID != previous.WorkItemID {
			t.Fatalf("transition to %s lost canonical state, revision, body or identity", target)
		}
		if index == 0 {
			firstTransition = issue
		}
		replay := f.Request(t, owner, http.MethodPost, itemPath+"/workflow", transition)
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if !bytes.Equal(response.Body.Bytes(), replay.Body.Bytes()) {
			t.Fatalf("transition to %s did not replay canonically", target)
		}
		read = f.Request(t, owner, http.MethodGet, itemPath, nil)
		hubfixture.RequireStatus(t, read, http.StatusOK)
		hubfixture.Decode(t, read, &opened)
		if opened.State != target || opened.Revision != issue.Revision {
			t.Fatalf("opening after %s returned stale state", target)
		}
	}
	patch := f.Request(t, owner, http.MethodPatch, itemPath, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "cookie-lifecycle-edit"}, ExpectedRevision: issue.Revision, Title: new("Example edited issue")})
	hubfixture.RequireStatus(t, patch, http.StatusOK)
	hubfixture.Decode(t, patch, &opened)
	if opened.Title != "Example edited issue" || opened.Revision != issue.Revision+1 || opened.Body != issue.Body {
		t.Fatal("cookie edit lost canonical content or revision")
	}
	historical := f.Request(t, owner, http.MethodGet, itemPath+"/versions/"+fmt.Sprint(firstTransition.Revision), nil)
	hubfixture.RequireStatus(t, historical, http.StatusOK)
	var version tracker.NativeIssue
	hubfixture.Decode(t, historical, &version)
	if version.WorkItemID != firstTransition.WorkItemID || version.Revision != firstTransition.Revision || version.State != firstTransition.State || version.Body != firstTransition.Body || version.Title != firstTransition.Title {
		t.Fatal("a later edit changed an immutable workflow revision")
	}
}
