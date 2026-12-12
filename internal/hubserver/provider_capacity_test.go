package hubserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testenv/pgtest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func capacityReport(now time.Time) providercapacity.Report {
	return providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "local", SharedAccountAlias: "team", Models: []string{"test-model"}, MaxConcurrent: 1, Availability: "available", ObservedAt: now}
}

func publishCapacity(t *testing.T, f nativeFixture, r runnerFixture, reports ...providercapacity.Report) {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential,
		map[string]any{"backend_isolation": r.redemption.BackendIsolation, "display_name": "runner", "capacity": 8, "version": "test", "provider_reports": reports,
			"capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.service.config.Clock()}})
	requireNativeStatus(t, response, http.StatusOK)
}

func providerClaim(r runnerFixture, issue tracker.NativeIssue, session string) tracker.NativeClaim {
	return tracker.NativeClaim{PolicyID: hubTestPolicy().ID, WorkItemID: issue.WorkItemID, MachineID: r.binding.MachineID, SessionID: session, TTLSeconds: 90,
		ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{WorkItemID: issue.WorkItemID, Revision: issue.Revision, Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"}}}}
}

func TestProviderQueueOrderAndSelectors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		states      []string
		priorities  []int
		order       []string
		labels      []string
		ranks       []string
		created     []string
		unavailable string
		want        []int
		winner      int
		targeted    bool
		byID        bool
	}{
		{name: "single provider candidate honors project rank and selectors", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{0, 1, 2}, want: []int{0, 1, 2}, winner: 1, targeted: true},
		{name: "legacy numeric order", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{0, 1, 2}, unavailable: "provider", want: []int{0, 1, 2}, winner: 1},
		{name: "reviewed merging follows priority without separate landing lane", states: []string{"Todo", "Merging", "Todo"}, priorities: []int{0, 3, 2}, order: []string{"Merging", "Rework", "In Progress", "Todo"}, want: []int{0, 2, 1}, winner: 0},
		{name: "merging lane follows creation order with same priority todo", states: []string{"Todo", "Merging", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Todo", "Merging"}, want: []int{0, 1, 2}, winner: 0},
		{name: "rework precedes merging and configured lane preference", states: []string{"Merging", "Todo", "Rework"}, priorities: []int{1, 1, 1}, order: []string{"Todo", "Rework", "Merging"}, want: []int{2, 0, 1}, winner: 2},
		{name: "rework then in progress precede older todo", states: []string{"Todo", "In Progress", "Rework"}, priorities: []int{1, 1, 1}, order: []string{"Rework", "In Progress", "Todo"}, want: []int{2, 1, 0}, winner: 2},
		{name: "rework then in progress precede higher priority todo", states: []string{"Todo", "In Progress", "Rework"}, priorities: []int{0, 1, 2}, order: []string{"Rework", "In Progress", "Todo"}, want: []int{2, 1, 0}, winner: 2},
		{name: "rework precedes configured labels and older todo", states: []string{"Todo", "Rework", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Rework", "Todo"}, labels: []string{"hotfix", "bug"}, want: []int{1, 0, 2}, winner: 1},
		{name: "queue rank yields to age", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Todo"}, ranks: []string{"c", "a", "b"}, want: []int{0, 1, 2}},
		{name: "precise creation order breaks unranked ties", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Todo"}, ranks: []string{" ", "  ", "   "}, created: []string{"2026-10-02T12:00:00.000002Z", "2026-10-02T12:00:00Z", "2026-10-02T12:00:00.000001Z"}, want: []int{1, 2, 0}, winner: 1},
		{name: "equal creation times break ties by work item ID", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Todo"}, ranks: []string{" ", " ", " "}, created: []string{"2026-10-02T12:00:00.000001Z", "2026-10-02T12:00:00.000001Z", "2026-10-02T12:00:00.000001Z"}, byID: true},
		{name: "unblocker count yields to age", states: []string{"Todo", "Todo", "Todo"}, priorities: []int{1, 1, 1}, order: []string{"Todo"}, unavailable: "unblocker", want: []int{0, 1}},
		{name: "retired red barrier does not hold merging", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{0, 1, 2}, order: []string{"Merging", "Todo"}, unavailable: "retired barrier", want: []int{0, 1, 2}},
		{name: "missing required review keeps merging unclaimable", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{3, 0, 2}, order: []string{"Merging", "Todo"}, unavailable: "required review", want: []int{1, 2}, winner: 1},
		{name: "unavailable merging provider falls through", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{0, 1, 2}, order: []string{"Merging", "Todo"}, unavailable: "provider", want: []int{0, 1, 2}, winner: 1},
		{name: "changed merging revision falls through", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{0, 1, 2}, order: []string{"Merging", "Todo"}, unavailable: "revision", want: []int{0, 1, 2}, winner: 1},
		{name: "unreviewed merging falls through", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{3, 0, 2}, order: []string{"Merging", "Todo"}, unavailable: "review", want: []int{1, 2}, winner: 1},
		{name: "dependency held merging falls through", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{3, 0, 2}, order: []string{"Merging", "Todo"}, unavailable: "dependency", want: []int{1, 2}, winner: 1},
		{name: "leased merging leaves next slot for todo", states: []string{"Merging", "Todo", "Todo"}, priorities: []int{3, 0, 2}, order: []string{"Merging", "Todo"}, unavailable: "lease", want: []int{1, 2}, winner: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newDefaultNativeFixture(t, Config{})
			if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
				t.Fatal(err)
			}
			r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.enroll(t)
			r.reportCapacity(t)
			approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
			if test.targeted {
				higher := newNativeFixture(t, f.service, f.project.OrganizationID, "higher-ranked")
				approveHubTestPolicy(t, f.service, higher.base+"/policy", hubTestPolicy())
				patchLabels(t, higher, higher.create(t, "unrequested head"), "head-label", []string{"excluded"})
				if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE projects SET scheduling_rank=CASE WHEN id=$1 THEN 0 ELSE 1 END WHERE organization_id=$2", higher.project.ID, f.project.OrganizationID); err != nil {
					t.Fatal(err)
				}
				routing := runnerauth.RoutingChange{ExpectedRevision: 1, Routing: runnerauth.Routing{DisplayName: "Provider runner", State: "active", CapacityLimit: 2, ProjectIDs: []tracker.ProjectID{f.project.ID, higher.project.ID}}}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, r.identityPath()+"/routing", testHubAdminToken, routing), http.StatusOK)
			}
			states := []tracker.NativeState{
				{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework"}},
				{Name: "Rework", Dispatchable: true},
			}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				record, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				record.States = append(record.States, states...)
				_, err = w.UpdateProjectRecord(t.Context(), record)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rules := tracker.ChangeReviewPolicy{PolicyID: hubTestPolicy().ID, RequireReview: test.unavailable == "required review"}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/change-review-policy", testHubAdminToken, tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "rules"}, Policy: rules}), http.StatusOK)
			report := capacityReport(f.service.config.Clock())
			report.MaxConcurrent = 2
			if test.targeted {
				report.Models = append(report.Models, "gpt-6.1-sol")
			}
			publishCapacity(t, f, r, report)
			issues := []tracker.NativeIssue{f.create(t, "head"), f.create(t, "next"), f.create(t, "tail")}
			claim := providerClaim(r, issues[0], "fair")
			claim.WorkItemID, claim.ProviderCandidates = "", nil
			claim.DispatchPriorityByState, claim.DispatchPriorityByLabel = test.order, test.labels
			claim.WorkflowStates = []string{"Merging", "Rework", "In Progress", "Todo"}
			claim.PrioritizeUnblockers = test.unavailable == "unblocker"
			for i, issue := range issues {
				rank := strconv.Itoa(i)
				if test.ranks != nil {
					rank = test.ranks[i]
				}
				issue = writeSelectionFixtureRecord(t, f, issue.WorkItemID, func(w tenantstore.Writer, item *corestore.WorkItem, snapshot *tracker.NativeIssue) error {
					item.WorkflowStateName, snapshot.State = &test.states[i], test.states[i]
					if test.created != nil {
						created, err := hubapi.ParseTimeValue(test.created[i])
						if err != nil {
							return err
						}
						item.NativeCreatedAt, snapshot.CreatedAt = created, created
					}
					queue, err := w.QueueEntry(t.Context(), f.project.ID, issue.WorkItemID, string(f.project.ID))
					if err != nil {
						return err
					}
					queue.Priority, queue.Rank, queue.State = new(int64(test.priorities[i])), rank, test.states[i]
					if err := w.PutQueueEntry(t.Context(), queue); err != nil {
						return err
					}
					if test.labels != nil && i < len(test.labels) {
						snapshot.Labels = []string{test.labels[i]}
						return w.SetWorkItemLabels(t.Context(), f.project.ID, issue.WorkItemID, snapshot.Labels)
					}
					return nil
				})
				issues[i] = issue
				if test.created != nil {
					if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE issues SET native_created_at=$1 WHERE organization_id=$2 AND project_id=$3 AND native_id=$4", issue.CreatedAt, f.project.OrganizationID, f.project.ID, issue.WorkItemID); err != nil {
						t.Fatal(err)
					}
					if _, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), "UPDATE queue_entries SET created_at=$1 WHERE organization_id=$2 AND project_id=$3 AND work_item_id=$4", issue.CreatedAt, f.project.OrganizationID, f.project.ID, issue.WorkItemID); err != nil {
						t.Fatal(err)
					}
				}
				if test.states[i] == "Merging" && test.unavailable != "review" {
					path := f.base + "/work-items/" + string(issue.WorkItemID) + "/changes"
					response := performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Reviewed work"})
					requireNativeStatus(t, response, http.StatusOK)
					var change tracker.ChangeRequest
					decodeHubResponse(t, response, &change)
					cf := changeFixture{nativeFixture: f, issue: issue, change: change, path: path + "/" + change.ID}
					cf.publish(t, "version", "", true)
					wantReviewed := test.unavailable != "required review"
					if detail := cf.detail(t); (detail.Summary.Status == "reviewed") != wantReviewed {
						t.Fatalf("change readiness = %+v", detail.Summary)
					} else if !wantReviewed && detail.Summary.Status != "needs_evidence" {
						t.Fatalf("missing required review status = %s, want needs_evidence", detail.Summary.Status)
					}
				}
				candidate := providerClaim(r, issue, "").ProviderCandidates[0]
				if i == 0 && test.unavailable == "provider" {
					candidate.Requirement.Backend = "unsupported"
				}
				if i == 0 && test.unavailable == "revision" {
					candidate.Revision++
				}
				claim.ProviderCandidates = append(claim.ProviderCandidates, candidate)
			}
			if test.byID {
				test.want = []int{0, 1, 2}
				slices.SortFunc(test.want, func(a, b int) int { return strings.Compare(string(issues[a].WorkItemID), string(issues[b].WorkItemID)) })
				test.winner = test.want[0]
			}
			if test.unavailable == "dependency" {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issues[0].WorkItemID, RelatedProjectID: f.project.ID, RelatedWorkItemID: issues[2].WorkItemID, Type: "dependency", Provenance: "native"}, "add", f.service.config.Clock())
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.unavailable == "unblocker" {
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.SetRelationship(t.Context(), corestore.Relationship{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issues[2].WorkItemID, RelatedProjectID: f.project.ID, RelatedWorkItemID: issues[1].WorkItemID, Type: "dependency", Provenance: "native"}, "add", f.service.config.Clock())
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.unavailable == "lease" {
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issues[0], "running")), http.StatusOK)
			}
			if test.unavailable == "retired barrier" {
				var absent bool
				if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT to_regclass('public.landing_barriers') IS NULL`).Scan(&absent); err != nil || !absent {
					t.Fatalf("retired landing barrier still has durable authority: absent=%v error=%v", absent, err)
				}
			}
			var writes []string
			var statements int
			var writesMu sync.Mutex
			writeStatement := regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|MERGE|TRUNCATE)\b`)
			traced := postgres.WithTransactionTiming(t.Context(), nil, func(_ time.Time, statement string) {
				writesMu.Lock()
				defer writesMu.Unlock()
				statements++
				if writeStatement.MatchString(statement) {
					writes = append(writes, statement)
				}
			})
			previewRequest := func() *httptest.ResponseRecorder {
				request := newHubAPIRequest(t, http.MethodPost, f.base+"/claims/preview", r.redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: claim}).WithContext(traced)
				response := httptest.NewRecorder()
				f.service.Handler().ServeHTTP(response, request)
				return response
			}
			for range 8 {
				requireNativeStatus(t, previewRequest(), http.StatusOK)
			}
			response := previewRequest()
			requireNativeStatus(t, response, http.StatusOK)
			writesMu.Lock()
			previewWrites, observedStatements := append([]string(nil), writes...), statements
			writesMu.Unlock()
			if observedStatements == 0 || len(previewWrites) != 0 {
				t.Fatalf("candidate previews statements=%d data writes=%v", observedStatements, previewWrites)
			}
			var page tracker.NativeCapacityPage
			decodeHubResponse(t, response, &page)
			if len(page.Items) != len(test.want) {
				t.Fatalf("preview count = %d, want %d", len(page.Items), len(test.want))
			}
			for i, index := range test.want {
				if page.Items[i].WorkItemID != issues[index].WorkItemID {
					t.Fatalf("preview[%d] = %s, want %s", i, page.Items[i].WorkItemID, issues[index].WorkItemID)
				}
			}
			preview := tracker.NativeCapacityPreview{NativeClaim: claim, Limit: 1}
			var paged []tracker.NativeWorkItemID
			for count := 0; ; count++ {
				if count > 4 {
					t.Fatal("bounded preview did not terminate")
				}
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims/preview", r.redemption.Credential, preview)
				requireNativeStatus(t, response, http.StatusOK)
				var bounded tracker.NativeCapacityPage
				decodeHubResponse(t, response, &bounded)
				if len(bounded.Items) > 1 {
					t.Fatal("preview exceeded requested hydration budget")
				}
				for _, item := range bounded.Items {
					paged = append(paged, item.WorkItemID)
				}
				if bounded.Next == 0 {
					break
				}
				if bounded.Next == preview.After {
					t.Fatal("preview repeated cursor")
				}
				preview.After = bounded.Next
			}
			if len(paged) != len(test.want) {
				t.Fatalf("paged=%v want=%v", paged, test.want)
			}
			for index, want := range test.want {
				if paged[index] != issues[want].WorkItemID {
					t.Fatalf("paged=%v want=%v", paged, test.want)
				}
			}
			if test.targeted {
				claim.ProviderCandidates = claim.ProviderCandidates[test.winner : test.winner+1]
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claim)
				requireNativeStatus(t, response, http.StatusConflict)
				var refusal hubapi.NativeError
				decodeHubResponse(t, response, &refusal)
				if refusal.Code != "no_claimable_work" {
					t.Fatalf("higher-ranked project refusal = %s, want no_claimable_work", refusal.Code)
				}
				claim.LabelExclude = []string{"excluded"}
			}
			response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claim)
			requireNativeStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			decodeHubResponse(t, response, &lease)
			if lease.WorkItemID != issues[test.winner].WorkItemID {
				t.Fatalf("claim = %s, want %s", lease.WorkItemID, issues[test.winner].WorkItemID)
			}
			var leases, reservations int
			if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM leases WHERE released_at IS NULL").Scan(&leases); err != nil {
				t.Fatal(err)
			}
			if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM provider_reservations").Scan(&reservations); err != nil {
				t.Fatal(err)
			}
			wantLeases := 1
			if test.unavailable == "lease" {
				wantLeases++
			}
			if leases != wantLeases || reservations != wantLeases {
				t.Fatalf("leases/reservations = %d/%d, want %d", leases, reservations, wantLeases)
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
			if test.unavailable == "lease" {
				return
			}
			descriptor := hubTestPolicy()
			descriptor.Requirements.MachineID = string(runnerauth.NewBinding().MachineID)
			descriptor = descriptor.WithID()
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/policy", testHubAdminToken, map[string]any{"expected_policy_id": hubTestPolicy().ID, "policy": descriptor}), http.StatusOK)
			claim.PolicyID, claim.SessionID = descriptor.ID, "wrong-host"
			for _, path := range []string{"/claims", "/claims/preview"} {
				response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+path, r.redemption.Credential, claim)
				requireNativeStatus(t, response, http.StatusConflict)
				var failure hubapi.NativeError
				decodeHubResponse(t, response, &failure)
				if failure.Code != "selector_no_match" {
					t.Fatalf("fixed host lost authority: %s", failure.Code)
				}
			}
		})
	}
}

func TestProviderPreviewAnswersWhileTheWriterIsHeld(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.enroll(t)
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	now := f.service.config.Clock().UTC().Truncate(time.Microsecond)
	report := capacityReport(now)
	report.MaxConcurrent = 2
	publishCapacity(t, f, r, report)
	issues := []tracker.NativeIssue{f.create(t, "head"), f.create(t, "next"), f.create(t, "tail")}
	repository := f.service.database.postgres
	for index, issue := range issues {
		if err := repository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			entry, err := w.QueueEntry(t.Context(), f.project.ID, issue.WorkItemID, string(f.project.ID))
			if err != nil {
				return err
			}
			entry.Priority = new(int64(index))
			entry.Rank = strconv.Itoa(index)
			return w.PutQueueEntry(t.Context(), entry)
		}); err != nil {
			t.Fatal(err)
		}
	}
	claim := providerClaim(r, issues[0], "fair")
	claim.WorkItemID, claim.ProviderCandidates = "", nil
	claim.WorkflowStates = []string{"Merging", "Rework", "In Progress", "Todo"}
	for _, issue := range issues {
		claim.ProviderCandidates = append(claim.ProviderCandidates, providerClaim(r, issue, "").ProviderCandidates[0])
	}
	finding := newHealthFinding("scheduler_loop_behind", "instance", "project", string(f.project.ID), "Scheduler refresh is behind.", "Check scheduler refresh health.", []string{string(f.project.ID)}, healthEvidence{})
	if err := f.service.publishHealthEvaluation(t.Context(), f.project.OrganizationID, now, []healthFinding{finding}); err != nil {
		t.Fatal(err)
	}
	var original postgres.HealthRecord
	if err := repository.WriteHealth(t.Context(), f.project.OrganizationID, corestore.Background, func(w postgres.HealthWriter) error {
		var err error
		original, err = w.RecentHealthFingerprint(t.Context(), postgres.RecentHealthFingerprintInput{OrganizationID: f.project.OrganizationID, Fingerprint: finding.Fingerprint, ResolvedAt: new(now.Add(-healthReopenWindow))})
		if err != nil {
			return err
		}
		return w.LinkHealthIssue(t.Context(), postgres.LinkHealthIssueInput{OrganizationID: f.project.OrganizationID, FindingID: original.ID, ProjectID: f.project.ID, WorkItemID: string(issues[0].WorkItemID)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.publishHealthEvaluation(t.Context(), f.project.OrganizationID, now.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	readHealth := func() (postgres.HealthRecord, []postgres.HealthIssueLink) {
		t.Helper()
		var row postgres.HealthRecord
		var links []postgres.HealthIssueLink
		err := repository.ReadHealth(t.Context(), f.project.OrganizationID, corestore.Serving, func(r postgres.HealthReader) error {
			var err error
			row, err = r.HealthRecord(t.Context(), postgres.HealthRecordInput{OrganizationID: f.project.OrganizationID, ID: original.ID})
			if err != nil {
				return err
			}
			links, err = r.HealthRecordIssues(t.Context(), postgres.HealthRecordIssuesInput{OrganizationID: f.project.OrganizationID, FindingID: original.ID, Limit: 2})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return row, links
	}
	beforeHealth, beforeLinks := readHealth()
	if beforeHealth.ResolvedAt == nil || !beforeHealth.ResolvedAt.Equal(now.Add(time.Minute)) || len(beforeLinks) != 1 || beforeLinks[0].WorkItemID != string(issues[0].WorkItemID) {
		t.Fatalf("resolved linked finding=%+v links=%+v", beforeHealth, beforeLinks)
	}
	f.service.tokenUseWork.Wait()
	admin := usagePostgresAdmin(t, f.service)
	writer, err := pgx.ConnectConfig(t.Context(), postgresStartupTemplate.NativeConfig(t, admin, "", "").ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := writer.Begin(t.Context())
	if err != nil {
		closeContext, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), hubapi.DefaultCleanupBudget)
		defer cancel()
		_ = writer.Close(closeContext)
		t.Fatal(err)
	}
	var release sync.Once
	releaseWriter := func() {
		t.Helper()
		release.Do(func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), hubapi.DefaultCleanupBudget)
			defer cancel()
			if err := hold.Rollback(cleanup); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
				t.Error(err)
			}
			if err := writer.Close(cleanup); err != nil {
				t.Error(err)
			}
		})
	}
	t.Cleanup(releaseWriter)
	if _, err := hold.Exec(pgtest.UnboundProbe(t.Context()), "LOCK TABLE health_findings IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	writeStatement := regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|MERGE|TRUNCATE)\b`)
	var traceMu sync.Mutex
	var statements int
	var writes []string
	traced := postgres.WithTransactionTiming(t.Context(), nil, func(_ time.Time, statement string) {
		traceMu.Lock()
		defer traceMu.Unlock()
		statements++
		if writeStatement.MatchString(statement) {
			writes = append(writes, statement)
		}
	})
	preview := func(input tracker.NativeCapacityPreview) *httptest.ResponseRecorder {
		t.Helper()
		ctx, cancel := context.WithCancel(traced)
		request := newHubAPIRequest(t, http.MethodPost, f.base+"/claims/preview", r.redemption.Credential, input).WithContext(ctx)
		response := httptest.NewRecorder()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			f.service.Handler().ServeHTTP(response, request)
		}()
		t.Cleanup(func() {
			cancel()
			releaseWriter()
			cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), hubapi.DefaultCleanupBudget)
			defer stop()
			select {
			case <-finished:
			case <-cleanup.Done():
				t.Error("preview did not exit after writer release and request cancellation")
			}
		})
		select {
		case <-finished:
			cancel()
			return response
		case <-testenv.WaitContext(t, t.Context()).Done():
			t.Fatal("claim preview waited on the held writer")
			return nil
		}
	}
	var response *httptest.ResponseRecorder
	for range 9 {
		response = preview(tracker.NativeCapacityPreview{NativeClaim: claim})
		requireNativeStatus(t, response, http.StatusOK)
	}
	var page tracker.NativeCapacityPage
	decodeHubResponse(t, response, &page)
	if len(page.Items) != len(issues) {
		t.Fatalf("preview count=%d want=%d", len(page.Items), len(issues))
	}
	for index, issue := range issues {
		if page.Items[index].WorkItemID != issue.WorkItemID {
			t.Fatalf("preview[%d]=%s want=%s", index, page.Items[index].WorkItemID, issue.WorkItemID)
		}
	}
	paged := tracker.NativeCapacityPreview{NativeClaim: claim, Limit: 1}
	var ids []tracker.NativeWorkItemID
	for count := 0; ; count++ {
		if count > 4 {
			t.Fatal("bounded preview did not terminate")
		}
		response := preview(paged)
		requireNativeStatus(t, response, http.StatusOK)
		var next tracker.NativeCapacityPage
		decodeHubResponse(t, response, &next)
		if len(next.Items) > 1 {
			t.Fatal("preview exceeded requested hydration budget")
		}
		for _, item := range next.Items {
			ids = append(ids, item.WorkItemID)
		}
		if next.Next == 0 {
			break
		}
		if next.Next == paged.After {
			t.Fatal("preview repeated cursor")
		}
		paged.After = next.Next
	}
	if len(ids) != len(issues) {
		t.Fatalf("paged=%v want=%v", ids, issues)
	}
	for index, issue := range issues {
		if ids[index] != issue.WorkItemID {
			t.Fatalf("paged[%d]=%s want=%s", index, ids[index], issue.WorkItemID)
		}
	}
	f.service.tokenUseWork.Wait()
	traceMu.Lock()
	readStatements, dataWrites := statements, append([]string(nil), writes...)
	traceMu.Unlock()
	if readStatements == 0 || len(dataWrites) != 0 {
		t.Fatalf("preview statements=%d data writes=%v", readStatements, dataWrites)
	}
	afterHealth, afterLinks := readHealth()
	if !reflect.DeepEqual(afterHealth, beforeHealth) || !reflect.DeepEqual(afterLinks, beforeLinks) {
		t.Fatalf("preview mutated resolved finding or links: %+v %+v", afterHealth, afterLinks)
	}
	releaseWriter()
	response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claim)
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	if lease.WorkItemID != issues[0].WorkItemID {
		t.Fatalf("claim=%s want=%s", lease.WorkItemID, issues[0].WorkItemID)
	}
	if err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		capacity, err := reader.ClaimCapacityUsage(t.Context(), string(r.binding.MachineID), r.binding.RunnerID, f.project.ID, f.service.config.Clock())
		if err != nil {
			return err
		}
		used, err := reader.ProviderReservationUsage(t.Context(), report, r.binding.RunnerID, "", f.service.config.Clock())
		if err != nil {
			return err
		}
		reservation, err := reader.ProviderReservation(t.Context(), lease.ID)
		if err != nil {
			return err
		}
		if capacity.Host != 1 || capacity.Runner != 1 || capacity.Project != 1 || used != 1 || reservation.LeaseID != lease.ID || reservation.OrganizationID != f.project.OrganizationID {
			t.Fatalf("leases/reservations=%+v/%d reservation=%+v", capacity, used, reservation)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	descriptor := hubTestPolicy()
	descriptor.Requirements.MachineID = string(runnerauth.NewBinding().MachineID)
	descriptor = descriptor.WithID()
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/policy", testHubAdminToken, map[string]any{"expected_policy_id": hubTestPolicy().ID, "policy": descriptor}), http.StatusOK)
	claim.PolicyID, claim.SessionID = descriptor.ID, "wrong-host"
	for _, path := range []string{"/claims", "/claims/preview"} {
		response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+path, r.redemption.Credential, claim)
		requireNativeStatus(t, response, http.StatusConflict)
		var failure hubapi.NativeError
		decodeHubResponse(t, response, &failure)
		if failure.Code != "selector_no_match" {
			t.Fatalf("fixed host lost authority: %s", failure.Code)
		}
	}
}

func patchLabels(t *testing.T, f nativeFixture, issue tracker.NativeIssue, key string, labels []string) tracker.NativeIssue {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token,
		tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: key}, ExpectedRevision: issue.Revision, Labels: &labels})
	requireNativeStatus(t, response, http.StatusOK)
	var updated tracker.NativeIssue
	decodeHubResponse(t, response, &updated)
	return updated
}
