package claimheld_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const heldReport = "```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Approve scope\n```"

type heldFixture struct {
	hubfixture.Native
	runner hubfixture.Runner
}

func newHeldFixture(t *testing.T) heldFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	return newHeldProject(t, hubfixture.Open(t, hubfixture.Config{Clock: func() time.Time { return now }}), "", hubfixture.States())
}

func newHeldProject(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, states []tracker.NativeState) heldFixture {
	t.Helper()
	p := hubfixture.NewNativeWith(t, h, organization, hubtest.ProjectOptions{Name: "Example project " + hubapi.NewID("fixture"), States: states})
	hubfixture.ApprovePolicy(t, h, p.Base+"/policy", hubfixture.Policy())
	f := heldFixture{Native: p}
	f.runner = f.enroll(t)
	return f
}

func (f heldFixture) enroll(t *testing.T) hubfixture.Runner {
	t.Helper()
	r := hubfixture.PrepareRunner(t, f.Native, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.Redemption.Capacity = 64
	r.Enroll(t)
	hubfixture.ReportRunnerCapacity(t, f.Hub, f.Base, r.Redemption.Credential, r.Binding.MachineID, r.Redemption.DisplayName, r.Redemption.BackendIsolation, r.Redemption.Capacity)
	return r
}

func (f heldFixture) capacity(t *testing.T, runners ...hubfixture.Runner) {
	t.Helper()
	if len(runners) == 0 {
		runners = []hubfixture.Runner{f.runner}
	}
	for _, r := range runners {
		hubfixture.ReportRunnerCapacity(t, f.Hub, f.Base, r.Redemption.Credential, r.Binding.MachineID, r.Redemption.DisplayName, r.Redemption.BackendIsolation, r.Redemption.Capacity)
	}
}

func (f heldFixture) create(t *testing.T, title string, priority int) tracker.NativeIssue {
	t.Helper()
	return f.createIn(t, title, priority, "Todo")
}

func (f heldFixture) createIn(t *testing.T, title string, priority int, state string) tracker.NativeIssue {
	t.Helper()
	draft := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-" + title}, Title: title, Body: hubfixture.IssueBody(), State: state, Priority: &priority}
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

func (f heldFixture) claim(t *testing.T, item tracker.NativeWorkItemID, session string) *httptest.ResponseRecorder {
	t.Helper()
	return f.claimAs(t, f.runner, item, session, "todo")
}

func (f heldFixture) claimAs(t *testing.T, r hubfixture.Runner, item tracker.NativeWorkItemID, session string, states ...string) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, WorkItemID: item, MachineID: r.Binding.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}, WorkflowStates: states})
}

func (f heldFixture) hold(t *testing.T, issue tracker.NativeIssue) {
	t.Helper()
	response := f.claim(t, issue.WorkItemID, "hold-"+string(issue.WorkItemID))
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
	event := hubfixture.StartedEvent(lease)
	event.IdempotencyKey = "start-" + string(issue.WorkItemID)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.runner.Redemption.Credential, event), http.StatusOK)
	event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Outcome = "run.finished", "finish-"+string(issue.WorkItemID), 2, "succeeded"
	event.Data.CompletionBody = heldReport
	event.Data.Disposition = &tracker.NativeDisposition{Status: "blocked", HumanAction: true}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.runner.Redemption.Credential, event), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
}

func (f heldFixture) scan(t *testing.T, session string) tracker.NativeLease {
	t.Helper()
	response := f.claim(t, "", session)
	if response.Code != http.StatusOK {
		return tracker.NativeLease{}
	}
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func (f heldFixture) seedHeldCopies(t *testing.T, seed tracker.NativeIssue, copies int) {
	t.Helper()
	if copies <= 0 {
		return
	}
	tx, err := f.Hub.Admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	const nid = "'wi_00000000000000000000'||lpad(g::text,12,'0')"
	steps := []struct {
		query string
		args  []any
	}{
		{"CREATE TEMP TABLE tmp_issues ON COMMIT DROP AS SELECT g, nextval('public.issues_id_seq') AS new_id, i.* FROM issues i, generate_series(1,$3::int) g WHERE i.organization_id=$1 AND i.native_id=$2", []any{f.Organization(), seed.WorkItemID, copies}},
		{"UPDATE tmp_issues SET id=new_id, native_id=" + nid + ", number=number+g, title='Held '||g::text", nil},
		{"CREATE TEMP TABLE tmp_facts ON COMMIT DROP AS SELECT g, f.* FROM issue_claim_facts f, generate_series(1,$3::int) g WHERE f.organization_id=$1 AND f.work_item_id=$2", []any{f.Organization(), seed.WorkItemID, copies}},
		{"UPDATE tmp_facts SET work_item_id=" + nid, nil},
		{"CREATE TEMP TABLE tmp_leases ON COMMIT DROP AS SELECT ti.g, ti.new_id, l.* FROM tmp_issues ti JOIN issues src ON src.organization_id=$1 AND src.native_id=$2 JOIN leases l ON l.organization_id=src.organization_id AND l.issue_id=src.id", []any{f.Organization(), seed.WorkItemID}},
		{"UPDATE tmp_leases SET lease_id='lease_seed_'||lpad(g::text,12,'0'), issue_id=new_id, session_id='session_seed_'||lpad(g::text,12,'0'), fencing_token=fencing_token+g", nil},
		{"CREATE TEMP TABLE tmp_runs ON COMMIT DROP AS SELECT ti.g, ti.new_id, r.* FROM tmp_issues ti JOIN issues src ON src.organization_id=$1 AND src.native_id=$2 JOIN native_attempt_runs r ON r.organization_id=src.organization_id AND r.issue_id=src.id", []any{f.Organization(), seed.WorkItemID}},
		{"UPDATE tmp_runs SET run_id='run_seed_'||lpad(g::text,12,'0'), issue_id=new_id", nil},
		{"CREATE TEMP TABLE tmp_attempts ON COMMIT DROP AS SELECT ti.g, ti.new_id, a.* FROM tmp_issues ti JOIN issues src ON src.organization_id=$1 AND src.native_id=$2 JOIN native_attempts a ON a.organization_id=src.organization_id AND a.issue_id=src.id", []any{f.Organization(), seed.WorkItemID}},
		{"UPDATE tmp_attempts SET id='att_seed_'||lpad(g::text,12,'0'), issue_id=new_id, lease_id='lease_seed_'||lpad(g::text,12,'0'), run_id='run_seed_'||lpad(g::text,12,'0'), fencing_token=fencing_token+g", nil},
		{"ALTER TABLE tmp_issues DROP COLUMN g, DROP COLUMN new_id", nil},
		{"ALTER TABLE tmp_facts DROP COLUMN g", nil},
		{"ALTER TABLE tmp_leases DROP COLUMN g, DROP COLUMN new_id", nil},
		{"ALTER TABLE tmp_runs DROP COLUMN g, DROP COLUMN new_id", nil},
		{"ALTER TABLE tmp_attempts DROP COLUMN g, DROP COLUMN new_id", nil},
		{"INSERT INTO issues OVERRIDING SYSTEM VALUE SELECT * FROM tmp_issues", nil},
		{"INSERT INTO queue_entries(organization_id,project_id,work_item_id,scope,state,rank,priority_override,created_at,updated_at) SELECT organization_id,project_id," + nid + ",scope,state,rank||lpad(g::text,6,'0'),priority_override,created_at,updated_at FROM queue_entries, generate_series(1,$3::int) g WHERE organization_id=$1 AND work_item_id=$2", []any{f.Organization(), seed.WorkItemID, copies}},
		{"INSERT INTO issue_claim_facts SELECT * FROM tmp_facts", nil},
		{"INSERT INTO leases OVERRIDING SYSTEM VALUE SELECT * FROM tmp_leases", nil},
		{"SELECT setval(pg_get_serial_sequence('leases', 'fencing_token'), (SELECT coalesce(max(fencing_token), 1) FROM leases))", nil},
		{"INSERT INTO native_attempt_runs SELECT * FROM tmp_runs", nil},
		{"INSERT INTO native_attempts SELECT * FROM tmp_attempts", nil},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(t.Context(), step.query, step.args...); err != nil {
			t.Fatalf("seed held copies (%s): %v", step.query, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestScanClaimSkipsCurrentlyHeldItems(t *testing.T) {
	t.Parallel()
	for _, held := range []int{3, 110} {
		t.Run(fmt.Sprintf("held %d", held), func(t *testing.T) {
			t.Parallel()
			f := newHeldFixture(t)
			first := f.create(t, "Held 0", 0)
			f.hold(t, first)
			f.seedHeldCopies(t, first, held-1)
			tail := f.create(t, "Eligible tail", 3)
			lease := f.scan(t, "scan-tail")
			if lease.WorkItemID != tail.WorkItemID || lease.FencingToken <= 0 {
				t.Fatalf("first scan claim took %+v, want the eligible tail %s", lease, tail.WorkItemID)
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
			if again := f.scan(t, "scan-held"); again.ID != "" && again.WorkItemID != tail.WorkItemID {
				t.Fatalf("a currently held item was claimed: %+v", again)
			}
			edited := first
			title := "Answered held item"
			hubfixture.RequireStatus(t, f.Request(t, http.MethodPatch, f.Base+"/work-items/"+string(edited.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "answer"}, ExpectedRevision: edited.Revision, Title: &title}), http.StatusOK)
			f.capacity(t)
			if reactivated := f.scan(t, "scan-reactivated"); reactivated.WorkItemID != edited.WorkItemID {
				t.Fatalf("changed held item was not discoverable again: %+v", reactivated)
			}
		})
	}
}

func TestHeldItemReactivatedBySupersedingAttempt(t *testing.T) {
	t.Parallel()
	f := newHeldFixture(t)
	reactivated := f.create(t, "Superseded hold", 0)
	f.hold(t, reactivated)
	unresolved := f.create(t, "Unresolved hold", 0)
	f.hold(t, unresolved)
	title := "Superseded hold answered"
	hubfixture.RequireStatus(t, f.Request(t, http.MethodPatch, f.Base+"/work-items/"+string(reactivated.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "supersede"}, ExpectedRevision: reactivated.Revision, Title: &title}), http.StatusOK)
	f.capacity(t)
	superseding := f.scan(t, "superseding")
	if superseding.WorkItemID != reactivated.WorkItemID {
		t.Fatalf("changed hold was not claimable: %+v", superseding)
	}
	path := f.Base + "/work-items/" + string(reactivated.WorkItemID) + "/events"
	started := hubfixture.StartedEvent(superseding)
	started.IdempotencyKey = "superseding-start"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.runner.Redemption.Credential, started), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(superseding.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: superseding.FencingToken, Reason: "released"}), http.StatusNoContent)
	f.capacity(t)
	again := f.scan(t, "after-superseding")
	if again.WorkItemID != reactivated.WorkItemID || again.ID == superseding.ID {
		t.Fatalf("item with a superseding attempt stayed hidden: %+v", again)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(again.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: again.FencingToken, Reason: "released"}), http.StatusNoContent)
	f.capacity(t)
	if response := f.claim(t, "", "only-unresolved"); response.Code == http.StatusOK {
		var lease tracker.NativeLease
		hubfixture.Decode(t, response, &lease)
		if lease.WorkItemID == unresolved.WorkItemID {
			t.Fatalf("unresolved hold was claimed: %+v", lease)
		}
	}
}

func TestContinueVerdictRemainsClaimableAfterDispatchRequest(t *testing.T) {
	t.Parallel()
	f := newHeldFixture(t)
	db := f.Hub.Admin
	completeAttempt := func(issue tracker.NativeIssue, outcome, nextStep, disposition string) {
		t.Helper()
		resp := f.claimAs(t, f.runner, issue.WorkItemID, "run-"+string(issue.WorkItemID), "in progress")
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		var lease tracker.NativeLease
		hubfixture.Decode(t, resp, &lease)
		path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
		event := hubfixture.StartedEvent(lease)
		event.IdempotencyKey = "start-" + string(issue.WorkItemID)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.runner.Redemption.Credential, event), http.StatusOK)
		event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Outcome = "run.finished", "finish-"+string(issue.WorkItemID), 2, "succeeded"
		event.Data.Disposition = &tracker.NativeDisposition{Status: "complete"}
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, f.runner.Redemption.Credential, event), http.StatusOK)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
		if _, err := db.ExecContext(t.Context(), `UPDATE issues SET dispatch_requested_at = now() WHERE organization_id = $1 AND project_id = $2 AND native_id = $3`, f.Organization(), f.Project.ID, issue.WorkItemID); err != nil {
			t.Fatalf("set dispatch_requested_at: %v", err)
		}
		if _, err := db.ExecContext(t.Context(), `UPDATE native_attempts SET verdict_outcome = NULLIF($1,''), verdict_next_step = NULLIF($2,''), verdict_disposition = NULLIF($3,'') WHERE organization_id = $4 AND lease_id = $5`, outcome, nextStep, disposition, f.Organization(), lease.ID); err != nil {
			t.Fatalf("set verdict fields: %v", err)
		}
	}

	landedReroute := f.createIn(t, "Reroute landed disposition item", 0, "In Progress")
	completeAttempt(landedReroute, "reroute", "", "landed")
	continueItem := f.createIn(t, "Continue verdict item", 1, "In Progress")
	completeAttempt(continueItem, "continue", "implement", "")
	progressingItem := f.createIn(t, "Progressing next step item", 2, "In Progress")
	completeAttempt(progressingItem, "progressing", "implement", "")

	f.capacity(t)
	resp := f.claimAs(t, f.runner, "", "scan-continue", "in progress")
	hubfixture.RequireStatus(t, resp, http.StatusOK)
	var first tracker.NativeLease
	hubfixture.Decode(t, resp, &first)
	if first.WorkItemID != continueItem.WorkItemID {
		t.Fatalf("first scan claimed %s, want continue item %s", first.WorkItemID, continueItem.WorkItemID)
	}

	resp = f.claimAs(t, f.runner, "", "scan-progressing", "in progress")
	hubfixture.RequireStatus(t, resp, http.StatusOK)
	var second tracker.NativeLease
	hubfixture.Decode(t, resp, &second)
	if second.WorkItemID != progressingItem.WorkItemID {
		t.Fatalf("second scan claimed %s, want progressing item %s", second.WorkItemID, progressingItem.WorkItemID)
	}

	resp = f.claimAs(t, f.runner, "", "scan-landed-excluded", "in progress")
	hubfixture.RequireCode(t, resp, http.StatusConflict, "no_claimable_work")

	resp = f.claimAs(t, f.runner, landedReroute.WorkItemID, "explicit-landed-excluded", "in progress")
	hubfixture.RequireCode(t, resp, http.StatusConflict, "no_claimable_work")
}
