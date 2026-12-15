package hubserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReporterFingerprintCannotDivertMachineFiling(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	reporter := f.user(t, "reporter", "reporter", "reporter@example.test", "write", "")
	member := f.user(t, "member", "member", "member@example.test", "write", "")
	owner := f.user(t, "owner", "owner", "owner@example.test", "write", "")

	created := f.serve(t, hostedSharedRequest{
		user:   &owner,
		method: http.MethodPost,
		target: "/api/v2/organizations/org_security/projects",
		csrf:   cloudassert.CSRFToken("shared-"+owner.identity.Subject, "org_security"),
		body:   `{"idempotency_key":"reporter-fp-project","name":"Reporter fingerprint project","grant_access":true}`,
	})
	requireNativeStatus(t, created, http.StatusCreated)
	var project tracker.NativeProject
	decodeHubResponse(t, created, &project)

	f.project = project.ID
	f.base = "/api/v2/organizations/org_security/projects/" + string(project.ID)
	f.grant(t, owner, true, false)
	f.grant(t, member, true, false)
	f.grant(t, reporter, true, false)
	seedNativeFixturePolicy(t, f.service, "org_security/"+string(project.ID))

	request := func(user hostedSecurityUser, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := hostedSharedRequest{
			user:   &user,
			method: method,
			target: path,
			csrf:   cloudassert.CSRFToken("shared-"+user.identity.Subject, "org_security"),
		}
		if body != nil {
			r.body = string(raw)
		}
		return f.serve(t, r)
	}

	issueOrigin := issueorigin.Origin{
		Kind:        "doctor",
		Instance:    "example-instance",
		Source:      "example-run",
		Fingerprint: "example-recurring-issue-fingerprint",
	}
	commentOrigin := issueorigin.Origin{
		Kind:        "worker",
		Instance:    "example-runner",
		Source:      "example-attempt",
		Fingerprint: "example-recurring-comment-fingerprint",
	}
	memberOrigin := issueorigin.Origin{
		Kind:        "doctor",
		Instance:    "example-instance",
		Source:      "example-member-run",
		Fingerprint: "example-member-authored-fingerprint",
	}

	reporterBody := issueorigin.Stamp(reporterBugSections+"\n\nRepeated example backend failure", issueOrigin)
	reporterCreate := request(reporter, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "reporter-hijack-issue"},
		Title:    "Example recurring machine finding",
		Body:     reporterBody,
		Type:     "bug",
	})
	requireNativeStatus(t, reporterCreate, http.StatusOK)
	var reporterIssue tracker.NativeIssue
	decodeHubResponse(t, reporterCreate, &reporterIssue)
	if reporterIssue.State != "Triage" {
		t.Fatalf("reporter issue state=%q, want Triage", reporterIssue.State)
	}

	reporterComment := request(reporter, http.MethodPost, f.base+"/work-items/"+string(reporterIssue.WorkItemID)+"/comments", tracker.CreateComment{
		Mutation: tracker.Mutation{IdempotencyKey: "reporter-hijack-comment"},
		Body:     issueorigin.Stamp("Reporter comment carrying machine fingerprint", commentOrigin),
	})
	requireNativeStatus(t, reporterComment, http.StatusOK)

	projectNativeItemPages(t, f.service, "org_security")

	var reporterFingerprintRows int
	if err := conversationTestAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT count(*) FROM native_work_item_fingerprints WHERE organization_id='org_security' AND project_id=$1 AND work_item_id=$2`, project.ID, reporterIssue.WorkItemID).Scan(&reporterFingerprintRows); err != nil {
		t.Fatal(err)
	}
	if reporterFingerprintRows != 0 {
		t.Fatalf("reporter-authored issue/comment indexed %d fingerprint rows, want 0", reporterFingerprintRows)
	}

	machineBody := issueorigin.Stamp("Confidential internal machine diagnostic"+issueContractTestSections, issueOrigin)
	machineFirstResp := request(owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "machine-issue-first"},
		Title:    "Example recurring machine finding",
		Body:     machineBody,
		State:    "Backlog",
	})
	requireNativeStatus(t, machineFirstResp, http.StatusOK)
	var machineFirst tracker.NativeIssue
	decodeHubResponse(t, machineFirstResp, &machineFirst)
	if machineFirst.WorkItemID == reporterIssue.WorkItemID || machineFirst.PublicationReused {
		t.Fatalf("machine filing was diverted to reporter issue: got=%s reused=%t reporter=%s", machineFirst.WorkItemID, machineFirst.PublicationReused, reporterIssue.WorkItemID)
	}

	reporterReadMachine := request(reporter, http.MethodGet, f.base+"/work-items/"+string(machineFirst.WorkItemID), nil)
	requireNativeStatus(t, reporterReadMachine, http.StatusNotFound)

	projectNativeItemPages(t, f.service, "org_security")

	machineSecondResp := request(owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "machine-issue-second"},
		Title:    "Example recurring machine finding",
		Body:     machineBody,
		State:    "Backlog",
	})
	requireNativeStatus(t, machineSecondResp, http.StatusOK)
	var machineSecond tracker.NativeIssue
	decodeHubResponse(t, machineSecondResp, &machineSecond)
	if machineSecond.WorkItemID != machineFirst.WorkItemID || !machineSecond.PublicationReused {
		t.Fatalf("second machine filing did not deduplicate onto machine issue: got=%s reused=%t want=%s", machineSecond.WorkItemID, machineSecond.PublicationReused, machineFirst.WorkItemID)
	}

	commentMachineResp := request(owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "machine-comment-fp"},
		Title:    "Example worker finding",
		Body:     issueorigin.Stamp("Confidential worker diagnostic"+issueContractTestSections, commentOrigin),
		State:    "Backlog",
	})
	requireNativeStatus(t, commentMachineResp, http.StatusOK)
	var commentMachine tracker.NativeIssue
	decodeHubResponse(t, commentMachineResp, &commentMachine)
	if commentMachine.WorkItemID == reporterIssue.WorkItemID || commentMachine.PublicationReused {
		t.Fatalf("machine filing was diverted by reporter comment fingerprint: got=%s reused=%t reporter=%s", commentMachine.WorkItemID, commentMachine.PublicationReused, reporterIssue.WorkItemID)
	}

	reporterCommentsResp := request(reporter, http.MethodGet, f.base+"/work-items/"+string(reporterIssue.WorkItemID)+"/comments", nil)
	requireNativeStatus(t, reporterCommentsResp, http.StatusOK)
	var reporterComments tracker.Page[tracker.NativeComment]
	decodeHubResponse(t, reporterCommentsResp, &reporterComments)
	if len(reporterComments.Items) != 1 {
		t.Fatalf("reporter issue comment count=%d, want 1 (no machine report appended)", len(reporterComments.Items))
	}

	memberCreate := request(member, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "member-stamped-issue"},
		Title:    "Member filed machine incident",
		Body:     issueorigin.Stamp("Member observed incident"+issueContractTestSections, memberOrigin),
		State:    "Backlog",
	})
	requireNativeStatus(t, memberCreate, http.StatusOK)
	var memberIssue tracker.NativeIssue
	decodeHubResponse(t, memberCreate, &memberIssue)

	projectNativeItemPages(t, f.service, "org_security")

	memberDedupResp := request(owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "machine-dedup-member"},
		Title:    "Member filed machine incident",
		Body:     issueorigin.Stamp("Follow-up machine occurrence"+issueContractTestSections, memberOrigin),
		State:    "Backlog",
	})
	requireNativeStatus(t, memberDedupResp, http.StatusOK)
	var memberDedup tracker.NativeIssue
	decodeHubResponse(t, memberDedupResp, &memberDedup)
	if memberDedup.WorkItemID != memberIssue.WorkItemID || !memberDedup.PublicationReused {
		t.Fatalf("machine filing did not deduplicate onto member-authored issue: got=%s reused=%t want=%s", memberDedup.WorkItemID, memberDedup.PublicationReused, memberIssue.WorkItemID)
	}

	staleOrigin := issueorigin.Origin{
		Kind:        "doctor",
		Instance:    "example-instance",
		Source:      "example-stale-run",
		Fingerprint: "example-stale-indexed-reporter-fingerprint",
	}
	if _, err := conversationTestAdmin(t, f.service).ExecContext(t.Context(), `INSERT INTO native_work_item_fingerprints(organization_id,project_id,work_item_id,kind,record_id,fingerprint_digest,is_origin,origin_kind,release_series) VALUES('org_security',$1,$2,'item',$2,$3,true,'doctor','')`, project.ID, reporterIssue.WorkItemID, searchstore.FingerprintDigest(staleOrigin.Fingerprint)); err != nil {
		t.Fatal(err)
	}
	staleMachineResp := request(owner, http.MethodPost, f.base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "machine-stale-fp"},
		Title:    "Example stale indexed machine finding",
		Body:     issueorigin.Stamp("Confidential diagnostic for stale fingerprint"+issueContractTestSections, staleOrigin),
		State:    "Backlog",
	})
	requireNativeStatus(t, staleMachineResp, http.StatusOK)
	var staleMachine tracker.NativeIssue
	decodeHubResponse(t, staleMachineResp, &staleMachine)
	if staleMachine.WorkItemID == reporterIssue.WorkItemID || staleMachine.PublicationReused {
		t.Fatalf("machine filing was diverted by pre-existing reporter fingerprint row: got=%s reused=%t reporter=%s", staleMachine.WorkItemID, staleMachine.PublicationReused, reporterIssue.WorkItemID)
	}
}
