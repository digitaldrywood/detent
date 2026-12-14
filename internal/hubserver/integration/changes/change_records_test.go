package changes_test

import (
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const changeRecordsIssueBody = "## Acceptance criteria\nThe issue is served.\n## Must not break\nOther tenants.\n## How we know it worked\nRead the issue."

func TestChangeRecordReceiptRejectsChangedRequest(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewHostedSecurity(t)
	owner := f.User(t, "review_admin", "owner", "review-admin@example.test", "write", "")
	response := f.Request(t, owner, http.MethodPost, f.Base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "issue"}, Title: "Example issue", Body: changeRecordsIssueBody, State: "Todo"})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	changePath := f.Base + "/work-items/" + string(issue.WorkItemID) + "/changes"
	first := tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "same-key"}, Title: "Original title", Body: "Example body"}
	response = f.Request(t, owner, http.MethodPost, changePath, first)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var change tracker.ChangeRequest
	hubfixture.Decode(t, response, &change)
	if change.WorkItemID != issue.WorkItemID || change.Body != first.Body {
		t.Fatalf("created Change = %+v", change)
	}
	replay := f.Request(t, owner, http.MethodPost, changePath, first)
	hubfixture.RequireStatus(t, replay, http.StatusOK)
	var repeated tracker.ChangeRequest
	hubfixture.Decode(t, replay, &repeated)
	if repeated.ID != change.ID || repeated.Body != first.Body {
		t.Fatalf("create replay = %+v", repeated)
	}
	changed := first
	changed.Title = "Changed title"
	response = f.Request(t, owner, http.MethodPost, changePath, changed)
	hubfixture.RequireCode(t, response, http.StatusConflict, "revision_conflict")

	detailPath := changePath + "/" + change.ID
	discussion := tracker.DiscussChange{Mutation: tracker.Mutation{IdempotencyKey: "discussion"}, Body: "Append-only discussion"}
	for range 2 {
		hubfixture.RequireStatus(t, f.Request(t, owner, http.MethodPost, detailPath+"/discussion", discussion), http.StatusOK)
	}
	response = f.Request(t, owner, http.MethodGet, detailPath, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var detail tracker.ChangeDetail
	hubfixture.Decode(t, response, &detail)
	if detail.Change.ID != change.ID || detail.Change.Body != first.Body || len(detail.Discussion) != 1 || detail.Discussion[0].Body != discussion.Body {
		t.Fatalf("Change detail = %+v", detail)
	}

	if err := f.Repository.ReadTenant(t.Context(), issue.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		events, err := r.Events(t.Context(), f.Project, issue.WorkItemID, 0, 10)
		if err != nil {
			return err
		}
		counts := make(map[string]int)
		for _, event := range events {
			counts[event.Type]++
		}
		if counts["change.created"] != 1 || counts["change.discussion"] != 1 {
			t.Fatalf("Change and discussion events = %v", counts)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
