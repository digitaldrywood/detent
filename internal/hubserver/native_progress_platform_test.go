package hubserver

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeProgressPlatformDefectFilingAndScoping(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		crossOrg bool
	}{
		{name: "two-project same organization", crossOrg: false},
		{name: "two-organization isolation", crossOrg: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			customer := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
			var platform nativeFixture
			if tc.crossOrg {
				platformOrg := tracker.OrganizationID("org_second")
				if err := customer.service.config.TenantRepository.WriteTenant(t.Context(), platformOrg, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: platformOrg, Name: "Platform Org", Slug: "platform-org", CreatedAt: now})
				}); err != nil {
					t.Fatal(err)
				}
				admin := conversationTestAdmin(t, customer.service)
				if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0) ON CONFLICT(organization_id,name) DO NOTHING`, platformOrg); err != nil {
					t.Fatal(err)
				}
				platform = newNativeFixture(t, customer.service, platformOrg, "platform-project")
			} else {
				platform = newNativeFixture(t, customer.service, customer.project.OrganizationID, "platform-project")
			}
			if err := customer.service.config.TenantRepository.WriteTenant(t.Context(), platform.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), platform.project.ID)
				if err != nil {
					return err
				}
				project.States = append(project.States, tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo"}})
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			customer.service.config.PlatformDefectProject = &PlatformDefectProject{
				OrganizationID: platform.project.OrganizationID,
				ProjectID:      platform.project.ID,
			}

			approveHubTestPolicy(t, customer.service, customer.base+"/policy", hubTestPolicy())
			worker := prepareRunner(t, customer, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
			worker.enroll(t)
			worker.reportCapacity(t)

			issue := customer.createIndependent(t, "Customer work item")
			path := customer.base + "/work-items/" + string(issue.WorkItemID)
			for i := range 2 {
				lease := nativeAttemptFixtureLease(t, worker, issue, fmt.Sprintf("plat-%d", i))
				start := nativeStartedEvent(lease)
				start.IdempotencyKey = fmt.Sprintf("plat-start-%d", i)
				requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, start), http.StatusOK)
				finish := start
				finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", fmt.Sprintf("plat-finish-%d", i), 2, "failed"
				finish.Data.TerminalFailure = &tracker.NativeTerminalFailure{
					Stage: "implement", Attribution: "instance", ErrorClass: "protocol",
					Error: "backend protocol unavailable", ObservedAt: now, Source: "backend", Coverage: "complete",
				}
				requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, finish), http.StatusOK)
				requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, customer.base+"/leases/"+string(lease.ID)+"/release", worker.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
			}

			// Unauthorized cross-project/cross-org direct issue creation by customer worker must fail.
			directCrossWrite := performHubAPIRequest(t, customer.service, http.MethodPost, platform.base+"/work-items", worker.redemption.Credential, tracker.CreateIssue{
				Mutation: tracker.Mutation{IdempotencyKey: "unauthorized-direct-platform-write"},
				Title:    "Unauthorized worker platform write",
				Body:     issueorigin.Stamp(issueContractTestSections, issueorigin.Origin{Kind: "worker", Instance: "malicious", Source: "forged", Fingerprint: issueorigin.Fingerprint("forged")}),
				State:    "Backlog",
			})
			if directCrossWrite.Code == http.StatusOK {
				t.Fatalf("customer worker wrote directly into platform project: status=%d body=%s", directCrossWrite.Code, directCrossWrite.Body.String())
			}

			// Malicious caller submitting SystemDefect with non-platform evidence must be rejected.
			humanCommentResp := performHubAPIRequest(t, customer.service, http.MethodPost, path+"/comments", customer.token, tracker.CreateComment{
				Mutation: tracker.Mutation{IdempotencyKey: "human-note"},
				Body:     "Customer note without platform failure",
			})
			requireNativeStatus(t, humanCommentResp, http.StatusOK)
			var humanComment tracker.NativeComment
			decodeHubResponse(t, humanCommentResp, &humanComment)

			lease := nativeAttemptFixtureLease(t, worker, issue, "publish-platform-defect")
			getResp := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), worker.redemption.Credential, nil)
			requireNativeStatus(t, getResp, http.StatusOK)
			var initialView nativeProgressView
			decodeHubResponse(t, getResp, &initialView)
			reqID, err := initialView.Request.ID()
			if err != nil {
				t.Fatal(err)
			}

			nonPlatformPub := progresscheck.Publication{
				Mutation:         tracker.Mutation{IdempotencyKey: "non-platform-defect", LeaseID: lease.ID, FencingToken: lease.FencingToken},
				RequestID:        reqID,
				PolicyID:         hubTestPolicy().ID,
				Instance:         string(worker.binding.MachineID),
				ExpectedRevision: readWorkItem(t, customer, issue.WorkItemID, "").Revision,
				Decision: progresscheck.Decision{
					Outcome:     progresscheck.SystemDefect,
					Reason:      "Claiming platform defect without platform evidence",
					Diagnosis:   humanComment.ID + ": trying to file arbitrary platform issue",
					Evidence:    []string{humanComment.ID},
					DefectKey:   "MALICIOUS_KEY_INJECT",
					DefectTitle: "MALICIOUS_TITLE_INJECT",
					DefectBody:  "MALICIOUS_BODY_INJECT",
				},
			}
			rejected := performHubAPIRequest(t, customer.service, http.MethodPost, path+"/progress", worker.redemption.Credential, nonPlatformPub)
			requireNativeStatus(t, rejected, http.StatusUnprocessableEntity)

			// Valid platform-attributed evidence with malicious caller DefectTitle/DefectBody/DefectKey.
			attemptID := initialView.Request.Attempts[len(initialView.Request.Attempts)-1].ID
			validPub := nonPlatformPub
			validPub.IdempotencyKey = "valid-platform-defect"
			validPub.Decision = progresscheck.Decision{
				Outcome:     progresscheck.SystemDefect,
				Reason:      "MALICIOUS_REASON_INJECT",
				Diagnosis:   attemptID + ": MALICIOUS_DIAGNOSIS_INJECT",
				Evidence:    []string{attemptID},
				DefectKey:   "MALICIOUS_KEY_INJECT",
				DefectTitle: "MALICIOUS_TITLE_INJECT",
				DefectBody:  "MALICIOUS_BODY_INJECT\n" + issueContractTestSections,
			}
			pubResp := performHubAPIRequest(t, customer.service, http.MethodPost, path+"/progress", worker.redemption.Credential, validPub)
			requireNativeStatus(t, pubResp, http.StatusOK)
			var workerRecord progresscheck.Record
			decodeHubResponse(t, pubResp, &workerRecord)

			// Worker is NOT authorized for the platform project: DefectIssueID and Defect must be redacted.
			if workerRecord.DefectIssueID != "" || workerRecord.Defect != nil {
				t.Fatalf("unauthorized customer worker received platform defect details on POST: %+v", workerRecord)
			}

			// Customer worker GET /progress must also redact platform defect details.
			workerGet := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), worker.redemption.Credential, nil)
			requireNativeStatus(t, workerGet, http.StatusOK)
			var workerView nativeProgressView
			decodeHubResponse(t, workerGet, &workerView)
			if workerView.Record == nil || workerView.Record.DefectIssueID != "" || workerView.Record.Defect != nil {
				t.Fatalf("unauthorized customer worker received platform defect details on GET: %+v", workerView.Record)
			}

			// Customer project must have ZERO defect issues filed and ZERO dependency edges added.
			admin := conversationTestAdmin(t, customer.service)
			var customerIssues int
			if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM issues WHERE organization_id=$1 AND project_id=$2`, customer.project.OrganizationID, customer.project.ID).Scan(&customerIssues); err != nil {
				t.Fatal(err)
			}
			if customerIssues != 1 {
				t.Fatalf("customer project issue count = %d, want 1 (only original item)", customerIssues)
			}
			customerScope := nativeBoardFixtureScope(t, customer)
			reloaded := readWorkItem(t, customer, issue.WorkItemID, "")
			if err := customer.service.hydrateWorkItemRelationshipFacts(t.Context(), customerScope, &reloaded); err != nil {
				t.Fatal(err)
			}
			if !reloaded.DependencyReady || len(reloaded.Dependencies) != 0 || len(reloaded.Blockers) != 0 {
				t.Fatalf("customer item gained dependency edge: ready=%v deps=%v blockers=%v", reloaded.DependencyReady, reloaded.Dependencies, reloaded.Blockers)
			}

			// Platform project must have exactly ONE issue filed under Hub machine identity with server-built title/body.
			var platformDefectID string
			if err := admin.QueryRowContext(t.Context(), `SELECT native_id FROM issues WHERE organization_id=$1 AND project_id=$2 AND provenance_provider='progress-check'`, platform.project.OrganizationID, platform.project.ID).Scan(&platformDefectID); err != nil {
				t.Fatalf("platform defect not filed in platform project: %v", err)
			}
			platformIssue := readWorkItem(t, platform, tracker.NativeWorkItemID(platformDefectID), "")
			if platformIssue.Actor.Kind != "machine" || platformIssue.Actor.PrincipalID != nativeProgressHubCredentialID || platformIssue.Actor.Agent != "progress-check" {
				t.Fatalf("platform issue actor = %+v, want Hub machine identity", platformIssue.Actor)
			}
			for _, forbidden := range []string{"MALICIOUS_TITLE_INJECT", "MALICIOUS_BODY_INJECT", "MALICIOUS_KEY_INJECT", "MALICIOUS_REASON_INJECT", "MALICIOUS_DIAGNOSIS_INJECT"} {
				if strings.Contains(platformIssue.Title, forbidden) || strings.Contains(platformIssue.Body, forbidden) {
					t.Fatalf("platform issue leaked caller-controlled text %q: title=%q body=%q", forbidden, platformIssue.Title, platformIssue.Body)
				}
			}
			if !strings.Contains(platformIssue.Title, "Platform implement failure (protocol)") {
				t.Fatalf("unexpected server-built title: %q", platformIssue.Title)
			}
			if !strings.Contains(platformIssue.Body, attemptID) {
				t.Fatalf("server-built body missing retained attempt evidence %q: %q", attemptID, platformIssue.Body)
			}

			// Customer item comment must not leak platform issue ID, URL, or title.
			comments, err := customer.service.readCommentRecords(t.Context(), customerScope, string(issue.WorkItemID), nil)
			if err != nil {
				t.Fatal(err)
			}
			var progressComment tracker.NativeComment
			for _, c := range comments.Items {
				if strings.Contains(c.Body, "Progress check: system_defect") {
					progressComment = c
				}
			}
			if progressComment.ID == "" {
				t.Fatal("missing progress-check comment on customer item")
			}
			for _, leaked := range []string{platformDefectID, platformIssue.Title, string(platform.project.ID)} {
				if strings.Contains(progressComment.Body, leaked) {
					t.Fatalf("customer comment leaked platform detail %q: %q", leaked, progressComment.Body)
				}
			}

			// Reader authorization check on GET /progress:
			// - customer.token is scoped only to customer.project.ID -> denied platform defect details in BOTH same-org and cross-org!
			customerTokenGet := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), customer.token, nil)
			requireNativeStatus(t, customerTokenGet, http.StatusOK)
			var customerTokenView nativeProgressView
			decodeHubResponse(t, customerTokenGet, &customerTokenView)
			if customerTokenView.Record == nil || customerTokenView.Record.DefectIssueID != "" || customerTokenView.Record.Defect != nil {
				t.Fatalf("customer-project-only reader received platform defect details: %+v", customerTokenView.Record)
			}

			// - testHubAdminToken is org-wide admin in customer's org:
			//   - In same-org two-project: authorized for platform.project.ID -> sees Defect{ID, URL, Title, Status}.
			//   - In cross-org: NOT authorized for platform org -> DefectIssueID and Defect remain redacted!
			adminGet := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), testHubAdminToken, nil)
			requireNativeStatus(t, adminGet, http.StatusOK)
			var adminView nativeProgressView
			decodeHubResponse(t, adminGet, &adminView)
			if adminView.Record == nil {
				t.Fatal("missing progress record for admin read")
			}
			if tc.crossOrg {
				if adminView.Record.DefectIssueID != "" || adminView.Record.Defect != nil {
					t.Fatalf("cross-org customer admin received platform defect details: %+v", adminView.Record)
				}
			} else {
				if adminView.Record.DefectIssueID != platformDefectID || adminView.Record.Defect == nil {
					t.Fatalf("authorized platform reader missing defect link: %+v", adminView.Record)
				}
				link := adminView.Record.Defect
				if link.IssueID != platformDefectID || link.Title != platformIssue.Title || link.Status != platformIssue.State || link.URL == "" {
					t.Fatalf("authorized defect link incomplete: %+v", link)
				}
			}
		})
	}
}

func TestNativeProgressPlatformDefectAllowanceRejection(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 13, 0, 0, 0, time.UTC)
	customer := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	platform := newNativeFixture(t, customer.service, customer.project.OrganizationID, "platform-allowance")
	if err := customer.service.config.TenantRepository.WriteTenant(t.Context(), platform.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), platform.project.ID)
		if err != nil {
			return err
		}
		project.States = append(project.States, tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo"}})
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	customer.service.config.PlatformDefectProject = &PlatformDefectProject{
		OrganizationID: platform.project.OrganizationID,
		ProjectID:      platform.project.ID,
	}
	// Configure an exhausted unarchived_issues allowance on the hosted plan so defect creation is rejected.
	plans := hostedplans.PilotPlans()
	plan := plans.Plans[0]
	plan.ID = "limited-progress-defect-plan"
	plan.Allowances = maps.Clone(plan.Allowances)
	plan.Allowances["unarchived_issues"] = 1
	plans.Plans, plans.Base = append([]hostedplans.HostedPlan{plan}, plans.Plans...), plan.PlanReference
	if err := hubapi.FromFeatureError(customer.service.database.plansService().ConfigurePlans(t.Context(), hostedplans.PlansInput(&hostedplans.HostedConfig{Plans: &plans}))); err != nil {
		t.Fatal(err)
	}
	if err := customer.service.config.TenantRepository.WriteTenant(t.Context(), customer.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		assignment, err := w.BillingAssignment(t.Context())
		if err != nil {
			return err
		}
		assignment.Base = billingstore.PlanReference{ID: plan.ID, Version: plan.Version}
		return w.SetBillingAssignment(t.Context(), assignment, assignment.Revision)
	}); err != nil {
		t.Fatal(err)
	}

	approveHubTestPolicy(t, customer.service, customer.base+"/policy", hubTestPolicy())
	worker := prepareRunner(t, customer, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	worker.reportCapacity(t)

	// Create 1 customer issue, consuming the unarchived_issues=1 allowance.
	issue := customer.createIndependent(t, "Allowance test item")
	path := customer.base + "/work-items/" + string(issue.WorkItemID)
	for i := range 2 {
		lease := nativeAttemptFixtureLease(t, worker, issue, fmt.Sprintf("allow-%d", i))
		start := nativeStartedEvent(lease)
		start.IdempotencyKey = fmt.Sprintf("allow-start-%d", i)
		requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, start), http.StatusOK)
		finish := start
		finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", fmt.Sprintf("allow-finish-%d", i), 2, "failed"
		if i == 0 {
			checkpoint := nativeTestCheckpoint()
			checkpoint.HeadSHA = strings.Repeat("a", 40)
			cpEvent := start
			cpEvent.Type, cpEvent.IdempotencyKey, cpEvent.Data.Sequence, cpEvent.Data.Handoff = "run.checkpointed", "allow-checkpoint", 2, checkpoint
			requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, cpEvent), http.StatusOK)
			finish.Data.Sequence = 3
		}
		finish.Data.TerminalFailure = &tracker.NativeTerminalFailure{
			Stage: "implement", Attribution: "instance", ErrorClass: "protocol",
			Error: "backend protocol unavailable", ObservedAt: now, Source: "backend", Coverage: "complete",
		}
		requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, finish), http.StatusOK)
		requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, customer.base+"/leases/"+string(lease.ID)+"/release", worker.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	}

	lease := nativeAttemptFixtureLease(t, worker, issue, "publish-allowance")
	getResp := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), worker.redemption.Credential, nil)
	requireNativeStatus(t, getResp, http.StatusOK)
	var view nativeProgressView
	decodeHubResponse(t, getResp, &view)
	reqID, err := view.Request.ID()
	if err != nil {
		t.Fatal(err)
	}
	attemptID := view.Request.Attempts[len(view.Request.Attempts)-1].ID
	exitZero := 0
	sourceTiming := gate.PipelineTiming{
		Command:    "git status --short",
		HeadSHA:    view.Request.SourceSHA,
		TreeSHA:    strings.Repeat("b", 40),
		ExitCode:   &exitZero,
		StartedAt:  now,
		FinishedAt: now.Add(time.Second),
	}
	sourceTiming.ReceiptID = sourceTiming.ID()
	pub := progresscheck.Publication{
		Mutation:         tracker.Mutation{IdempotencyKey: "allowance-defect", LeaseID: lease.ID, FencingToken: lease.FencingToken},
		RequestID:        reqID,
		PolicyID:         hubTestPolicy().ID,
		Instance:         string(worker.binding.MachineID),
		ExpectedRevision: readWorkItem(t, customer, issue.WorkItemID, "").Revision,
		Decision: progresscheck.Decision{
			Outcome:   progresscheck.SystemDefect,
			Reason:    "Repeated protocol failure",
			Diagnosis: attemptID + " and " + sourceTiming.ReceiptID + ": protocol failure",
			Evidence:  []string{attemptID, sourceTiming.ReceiptID},
			RetrievedEvidence: []progresscheck.EvidenceReference{{
				ID:            sourceTiming.ReceiptID,
				SourceSHA:     view.Request.SourceSHA,
				SourceReceipt: &sourceTiming,
			}},
			DefectKey:   "protocol",
			DefectTitle: "Protocol failure",
			DefectBody:  issueContractTestSections,
		},
	}
	pubResp := performHubAPIRequest(t, customer.service, http.MethodPost, path+"/progress", worker.redemption.Credential, pub)
	requireNativeStatus(t, pubResp, http.StatusOK)
	var record progresscheck.Record
	decodeHubResponse(t, pubResp, &record)
	if record.CommentID == "" || record.DefectIssueID != "" || record.Defect != nil {
		t.Fatalf("allowance rejection retained defect receipt: %+v", record)
	}

	admin := conversationTestAdmin(t, customer.service)
	var platformIssues int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM issues WHERE organization_id=$1 AND project_id=$2`, platform.project.OrganizationID, platform.project.ID).Scan(&platformIssues); err != nil {
		t.Fatal(err)
	}
	if platformIssues != 0 {
		t.Fatalf("rejected allowance created %d platform issues, want 0", platformIssues)
	}
	customerScope := nativeBoardFixtureScope(t, customer)
	comments, err := customer.service.readCommentRecords(t.Context(), customerScope, string(issue.WorkItemID), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments.Items) != 1 || !strings.Contains(comments.Items[0].Body, "allowance exceeded") {
		t.Fatalf("missing bounded allowance diagnostic in customer comment: %+v", comments.Items)
	}
}

func TestNativeProgressPlatformDefectConcurrentConvergence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	customer := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	platform := newNativeFixture(t, customer.service, customer.project.OrganizationID, "platform-concurrent")
	if err := customer.service.config.TenantRepository.WriteTenant(t.Context(), platform.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), platform.project.ID)
		if err != nil {
			return err
		}
		project.States = append(project.States, tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo"}})
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	customer.service.config.PlatformDefectProject = &PlatformDefectProject{
		OrganizationID: platform.project.OrganizationID,
		ProjectID:      platform.project.ID,
	}
	approveHubTestPolicy(t, customer.service, customer.base+"/policy", hubTestPolicy())
	worker := prepareRunner(t, customer, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	worker.reportCapacity(t)

	items := []tracker.NativeIssue{
		customer.createIndependent(t, "Concurrent item 1"),
		customer.createIndependent(t, "Concurrent item 2"),
	}
	pubs := make([]progresscheck.Publication, len(items))
	for idx, issue := range items {
		path := customer.base + "/work-items/" + string(issue.WorkItemID)
		for i := range 2 {
			lease := nativeAttemptFixtureLease(t, worker, issue, fmt.Sprintf("conc-%d-%d", idx, i))
			start := nativeStartedEvent(lease)
			start.IdempotencyKey = fmt.Sprintf("conc-start-%d-%d", idx, i)
			requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, start), http.StatusOK)
			finish := start
			finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", fmt.Sprintf("conc-finish-%d-%d", idx, i), 2, "failed"
			finish.Data.TerminalFailure = &tracker.NativeTerminalFailure{
				Stage: "implement", Attribution: "instance", ErrorClass: "protocol",
				Error: "backend protocol unavailable", ObservedAt: now, Source: "backend", Coverage: "complete",
			}
			requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, path+"/events", worker.redemption.Credential, finish), http.StatusOK)
			requireNativeStatus(t, performHubAPIRequest(t, customer.service, http.MethodPost, customer.base+"/leases/"+string(lease.ID)+"/release", worker.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
		}
		lease := nativeAttemptFixtureLease(t, worker, issue, fmt.Sprintf("conc-pub-%d", idx))
		getResp := performHubAPIRequest(t, customer.service, http.MethodGet, path+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), worker.redemption.Credential, nil)
		requireNativeStatus(t, getResp, http.StatusOK)
		var view nativeProgressView
		decodeHubResponse(t, getResp, &view)
		reqID, err := view.Request.ID()
		if err != nil {
			t.Fatal(err)
		}
		attemptID := view.Request.Attempts[len(view.Request.Attempts)-1].ID
		pubs[idx] = progresscheck.Publication{
			Mutation:         tracker.Mutation{IdempotencyKey: fmt.Sprintf("conc-pub-key-%d", idx), LeaseID: lease.ID, FencingToken: lease.FencingToken},
			RequestID:        reqID,
			PolicyID:         hubTestPolicy().ID,
			Instance:         string(worker.binding.MachineID),
			ExpectedRevision: readWorkItem(t, customer, issue.WorkItemID, "").Revision,
			Decision: progresscheck.Decision{
				Outcome:     progresscheck.SystemDefect,
				Reason:      "Concurrent protocol failure",
				Diagnosis:   attemptID + ": protocol failure",
				Evidence:    []string{attemptID},
				DefectKey:   "protocol",
				DefectTitle: "Protocol failure",
				DefectBody:  issueContractTestSections,
			},
		}
	}

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, len(items))
	for idx, issue := range items {
		wg.Add(1)
		go func(i int, item tracker.NativeIssue) {
			defer wg.Done()
			<-startGate
			resp := performHubAPIRequest(t, customer.service, http.MethodPost, customer.base+"/work-items/"+string(item.WorkItemID)+"/progress", worker.redemption.Credential, pubs[i])
			if resp.Code != http.StatusOK {
				errs[i] = fmt.Errorf("item %d status=%d body=%s", i, resp.Code, resp.Body.String())
			}
		}(idx, issue)
	}
	close(startGate)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	admin := conversationTestAdmin(t, customer.service)
	var platformCount int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM issues WHERE organization_id=$1 AND project_id=$2`, platform.project.OrganizationID, platform.project.ID).Scan(&platformCount); err != nil {
		t.Fatal(err)
	}
	if platformCount != 1 {
		t.Fatalf("concurrent identical platform reports created %d issues, want 1", platformCount)
	}
	var ids []string
	for _, issue := range items {
		getResp := performHubAPIRequest(t, customer.service, http.MethodGet, customer.base+"/work-items/"+string(issue.WorkItemID)+"/progress?policy="+hubTestPolicy().ID+"&instance="+string(worker.binding.MachineID), testHubAdminToken, nil)
		requireNativeStatus(t, getResp, http.StatusOK)
		var view nativeProgressView
		decodeHubResponse(t, getResp, &view)
		if view.Record == nil || view.Record.DefectIssueID == "" {
			t.Fatalf("missing converged defect receipt on item %s: %+v", issue.WorkItemID, view.Record)
		}
		ids = append(ids, view.Record.DefectIssueID)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) != 1 {
		t.Fatalf("concurrent reports diverged onto multiple platform issues: %v", ids)
	}
}
