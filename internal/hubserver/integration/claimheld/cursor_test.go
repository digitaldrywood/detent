package claimheld_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (f heldFixture) cursorCount(t *testing.T, r hubfixture.Runner) int {
	t.Helper()
	var count int
	if err := f.Hub.Admin.QueryRowContext(t.Context(), `SELECT count(*) FROM runner_selection_cursors WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, f.Organization(), r.Binding.RunnerID, f.Project.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f heldFixture) scanAs(t *testing.T, r hubfixture.Runner, session string) (tracker.NativeLease, *httptest.ResponseRecorder) {
	t.Helper()
	f.capacity(t, r)
	response := f.claimAs(t, r, "", session)
	var lease tracker.NativeLease
	if response.Code == http.StatusOK {
		hubfixture.Decode(t, response, &lease)
	} else if response.Code != http.StatusConflict {
		t.Fatalf("scan claim status=%d: %s", response.Code, response.Body.Bytes())
	}
	return lease, response
}

func (f heldFixture) createNoDispatch(t *testing.T, title string) tracker.NativeIssue {
	t.Helper()
	priority := 0
	draft := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-" + title}, Title: title, Body: hubfixture.IssueBody() + "\n\ndetent:no-dispatch", State: "Todo", Priority: &priority}
	response := f.Request(t, http.MethodPost, f.Base+"/work-items", draft)
	if response.Code == http.StatusConflict {
		var challenge struct {
			Token   string `json:"challenge_token"`
			Matches []struct {
				Number int `json:"number"`
			} `json:"possible_duplicates"`
		}
		hubfixture.Decode(t, response, &challenge)
		draft.ChallengeToken = challenge.Token
		for _, match := range challenge.Matches {
			draft.NotDuplicateOf = append(draft.NotDuplicateOf, match.Number)
		}
		response = f.Request(t, http.MethodPost, f.Base+"/work-items", draft)
	}
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	return issue
}

func TestScanCursorProgressesPastHydrationRefusals(t *testing.T) {
	t.Parallel()
	const refused = 510
	h := hubfixture.Open(t, hubfixture.Config{})
	f := newHeldProject(t, h, "", hubserver.HostedProjectStates())
	for index := range refused {
		f.createNoDispatch(t, fmt.Sprintf("Hydration refused %d", index))
	}
	target := f.create(t, "Eligible after the landing prefix", 3)
	other := f.enroll(t)

	if lease, _ := f.scanAs(t, f.runner, "progress-1"); lease.ID != "" {
		t.Fatalf("claim 1 reached the eligible item before exhausting the 5-page scan bound: %+v", lease)
	}
	if count := f.cursorCount(t, f.runner); count != 0 {
		t.Fatalf("scan wrote %d hot-path cursor rows to runner_selection_cursors", count)
	}
	claimed, _ := f.scanAs(t, f.runner, "progress-2")
	if claimed.WorkItemID != target.WorkItemID {
		t.Fatalf("eligible item not reached on continuation claim: %+v", claimed)
	}

	if lease, _ := f.scanAs(t, other, "other-runner"); lease.ID != "" {
		t.Fatalf("second runner skipped its own prefix: %+v", lease)
	}
	tenant := newHeldProject(t, h, hubfixture.Secondary, hubserver.HostedProjectStates())
	for index := range 5 {
		tenant.createNoDispatch(t, fmt.Sprintf("Tenant refused %d", index))
	}
	tenant.scanAs(t, tenant.runner, "tenant-runner")

	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(claimed.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: claimed.FencingToken, Reason: "released"}), http.StatusNoContent)
	var wrapped tracker.NativeLease
	for attempt := 1; attempt <= 3 && wrapped.ID == ""; attempt++ {
		wrapped, _ = f.scanAs(t, f.runner, fmt.Sprintf("wrap-%d", attempt))
	}
	if wrapped.WorkItemID != target.WorkItemID || wrapped.ID == claimed.ID {
		t.Fatalf("continuation did not wrap back to the eligible item: %+v", wrapped)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(wrapped.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: wrapped.FencingToken, Reason: "released"}), http.StatusNoContent)

	f.capacity(t)
	explicit := f.claimAs(t, f.runner, target.WorkItemID, "explicit-race")
	hubfixture.RequireStatus(t, explicit, http.StatusOK)
	var owner tracker.NativeLease
	hubfixture.Decode(t, explicit, &owner)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(owner.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: owner.FencingToken, Reason: "released"}), http.StatusNoContent)
	start := make(chan struct{})
	responses := make([]*httptest.ResponseRecorder, 2)
	var workers sync.WaitGroup
	for index := range responses {
		workers.Go(func() {
			<-start
			responses[index] = f.claimAs(t, f.runner, target.WorkItemID, fmt.Sprintf("race-%d", index))
		})
	}
	close(start)
	workers.Wait()
	leases := 0
	for _, response := range responses {
		if response.Code == http.StatusOK {
			leases++
		} else if response.Code != http.StatusConflict {
			t.Fatalf("race status=%d: %s", response.Code, response.Body.Bytes())
		}
	}
	if leases != 1 {
		t.Fatalf("concurrent claims granted %d leases", leases)
	}
}
