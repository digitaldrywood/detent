package nativework_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const reporterBugSections = "## Steps to reproduce\nOpen the app and save.\n## Expected\nThe change saves.\n## Actual\nThe change disappears.\n## Where\nSettings screen.\n## Environment\nFirefox on Linux, build example."

func TestReporterTriageEdits(t *testing.T) {
	t.Parallel()
	hosted, _, _ := hubfixture.OpenHostedSecurity(t)
	owner := hosted.User(t, "owner", "owner", "owner@example.test", "write", "")
	users := map[string]hubfixture.HostedUser{
		"reporter": hosted.User(t, "reporter", "reporter", "reporter@example.test", "write", ""),
		"tester":   hosted.User(t, "tester", "reporter", "tester@example.test", "write", ""),
		"member":   hosted.User(t, "member", "member", "member@example.test", "write", ""),
	}
	createResp := hosted.Request(t, owner, http.MethodPost, "/api/v2/organizations/org_security/projects", map[string]any{"name": "Verification project", "grant_access": true, "idempotency_key": "verification-project"})
	hubfixture.RequireStatus(t, createResp, http.StatusCreated)
	var project tracker.NativeProject
	hubfixture.Decode(t, createResp, &project)
	base := "/api/v2/organizations/org_security/projects/" + string(project.ID)
	hubtest.Policy(t, hosted.Repository, hosted.Config.RunDetails, project, hubtest.PolicyOptions{Now: hosted.Now()})
	for _, user := range users {
		hosted.Grant(t, user, project.ID, true, false)
	}
	if err := hosted.Repository.WriteTenant(t.Context(), project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), project.ID)
		if err != nil {
			return err
		}
		record.Settings.DuplicateChallenge = false
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"reporter", "tester"} {
		r := hosted.Request(t, users[user], http.MethodPost, base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: user}, Type: "bug", Title: "Editable report " + user, Body: reporterBugSections})
		hubfixture.RequireStatus(t, r, http.StatusOK)
		var issue tracker.NativeIssue
		hubfixture.Decode(t, r, &issue)
		path := base + "/work-items/" + string(issue.WorkItemID)
		if user == "tester" {
			hubfixture.RequireStatus(t, hosted.Request(t, users["reporter"], http.MethodPatch, path, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "other"}, ExpectedRevision: issue.Revision, Title: new("Changed")}), http.StatusNotFound)
			continue
		}
		for _, field := range []string{"labels", "priority", "assignees", "type", "state"} {
			patch := map[string]any{"idempotency_key": "restricted-" + field, "expected_revision": fmt.Sprint(issue.Revision), "title": "Changed"}
			switch field {
			case "labels", "assignees":
				patch[field] = []string{}
			case "priority":
				patch[field] = nil
			default:
				patch[field] = "Todo"
			}
			r := hosted.Request(t, users[user], http.MethodPatch, path, patch)
			if r.Code < 400 {
				t.Fatalf("%s allowed: %s", field, r.Body.String())
			}
		}
		body := reporterBugSections + hubfixture.IssueContractSections
		r = hosted.Request(t, users[user], http.MethodPatch, path, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "triage-edit"}, ExpectedRevision: issue.Revision, Title: new("Corrected title"), Body: &body})
		hubfixture.RequireStatus(t, r, http.StatusOK)
		hubfixture.Decode(t, r, &issue)
		if issue.Title != "Corrected title" || issue.Body != body || issue.ReporterStatus != "submitted" {
			t.Fatalf("edit=%+v", issue)
		}
		if issue.IssueContract != nil && len(issue.IssueContract.ConfirmedSections) != 0 {
			t.Fatalf("confirmed engineering contract: %+v", issue.IssueContract)
		}
		moveResp := hosted.Request(t, users["member"], http.MethodPost, path+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-Backlog"}, ExpectedRevision: issue.Revision, State: "Backlog", Reason: "user_requested"})
		hubfixture.RequireStatus(t, moveResp, http.StatusOK)
		hubfixture.Decode(t, moveResp, &issue)
		r = hosted.Request(t, users[user], http.MethodPatch, path, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "late-edit"}, ExpectedRevision: issue.Revision, Title: new("Late title")})
		hubfixture.RequireStatus(t, r, http.StatusForbidden)
		if !strings.Contains(r.Body.String(), "already with the team") || !strings.Contains(r.Body.String(), "comment") {
			t.Fatalf("message=%s", r.Body.String())
		}
	}
}
