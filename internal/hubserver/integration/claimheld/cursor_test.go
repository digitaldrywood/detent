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
	seed := f.createNoDispatch(t, "Hydration refused 0")
	if _, err := f.Hub.Admin.ExecContext(t.Context(), `
		INSERT INTO issues (
			last_activity_at, id, created_at, updated_at, revision, native_created_at, native_updated_at,
			event_sequence, organization_id, native_id, project_id, number, native_source_key, title,
			issue_type, priority, body_object_key, issue_contract_object_key, report_context_object_key,
			actor_kind, actor_principal_id, provenance_provider, provenance_external_id, archived,
			workflow_state_name, terminal_entered_at, archive_restored_at, archive_restore_known,
			source_revision, source_scheduled, source_observed_at
		)
		SELECT
			last_activity_at, nextval('public.issues_id_seq'), created_at, updated_at, revision,
			native_created_at, native_updated_at, event_sequence, organization_id,
			'wi_00000000000000000000' || lpad(g::text, 12, '0'), project_id, number + g, native_source_key,
			'Hydration refused ' || g::text, issue_type, priority, body_object_key,
			issue_contract_object_key, report_context_object_key, actor_kind, actor_principal_id,
			provenance_provider, provenance_external_id, archived, workflow_state_name,
			terminal_entered_at, archive_restored_at, archive_restore_known,
			source_revision, source_scheduled, source_observed_at
		FROM issues, generate_series(1, $3) AS g
		WHERE organization_id = $1 AND native_id = $2
	`, f.Organization(), seed.WorkItemID, refused-1); err != nil {
		t.Fatalf("seed refused issues: %v", err)
	}
	if _, err := f.Hub.Admin.ExecContext(t.Context(), `
		INSERT INTO queue_entries (
			organization_id, project_id, work_item_id, scope, state, rank, priority_override, created_at, updated_at
		)
		SELECT
			organization_id, project_id, 'wi_00000000000000000000' || lpad(g::text, 12, '0'),
			scope, state, rank || lpad(g::text, 6, '0'), priority_override, created_at, updated_at
		FROM queue_entries, generate_series(1, $3) AS g
		WHERE organization_id = $1 AND work_item_id = $2
	`, f.Organization(), seed.WorkItemID, refused-1); err != nil {
		t.Fatalf("seed refused queue entries: %v", err)
	}
	if _, err := f.Hub.Admin.ExecContext(t.Context(), `
		INSERT INTO issue_claim_facts (
			organization_id, project_id, work_item_id, author_login, repository, assignees, dispatch_wait_since
		)
		SELECT
			organization_id, project_id, 'wi_00000000000000000000' || lpad(g::text, 12, '0'),
			author_login, repository, assignees, dispatch_wait_since
		FROM issue_claim_facts, generate_series(1, $3) AS g
		WHERE organization_id = $1 AND work_item_id = $2
	`, f.Organization(), seed.WorkItemID, refused-1); err != nil {
		t.Fatalf("seed refused claim facts: %v", err)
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
