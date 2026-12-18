package hubserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresConfiguredCreateAndDuplicateChallenge(t *testing.T) {
	t.Parallel()
	repository, admin := projectRecordPostgresWithAdmin(t, 4)
	if serving, _ := repository.WorkloadCapacities(); serving < 2 {
		t.Fatal("concurrent confirmation fixture requires two serving transactions")
	}
	now := time.Date(2026, 11, 4, 3, 0, 0, 0, time.UTC)
	for _, org := range []tracker.OrganizationID{"org_create_first", "org_create_second"} {
		t.Run(string(org), func(t *testing.T) {
			seedStartupOrganization(t, repository, org)
			if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',123) ON CONFLICT(organization_id,name) DO UPDATE SET value=excluded.value`, org); err != nil {
				t.Fatal(err)
			}
			accounting := func() [2]int64 {
				t.Helper()
				var values [2]int64
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					values[0], err = r.CollaborationBytes(t.Context())
					if err != nil {
						return err
					}
					values[1], err = r.ProjectEventSequence(t.Context(), tracker.ProjectID("project_"+string(org)))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return values
			}
			details := &memoryRunDetails{}
			plans := hostedplans.PilotPlans()
			provider := newHostedSecurityProvider()
			user := "example-owner-" + string(org)
			membership := auth.Membership{ID: "membership-" + string(org), UserID: user, OrganizationID: "provider_" + string(org), Status: "active"}
			membership.Role.Slug = "owner"
			provider.members[membership.ID] = membership
			service := &Service{echo: echo.New(), notifications: newNotificationBroker(), secretRewrapReady: make(chan struct{}), database: &database{postgres: repository, billingRepository: repository, billingAuditStore: details, hostedOrganization: org, now: func() time.Time { return now }, logger: discardLogger()}, config: Config{Hosted: &hostedplans.HostedConfig{OrganizationID: string(org), WorkOSOrganizationID: "provider_" + string(org), Provider: provider, PublicURL: "http://example.test", Plans: &plans}, Logger: discardLogger(), TenantRepository: repository, AccessRepository: repository, RunDetails: hubmaintenance.LimitDetails(details), Clock: func() time.Time { return now }}}
			service.ready.Store(true)
			service.registerNativeRoutes(service.echo)
			service.operatorChat = chat.NewService(nil, nil, hostedOperatorExecutor{service}, chat.WithClock(service.config.Clock))
			service.echo.POST("/internal/v1/keys/catalog", service.entryKeyCatalog, service.hostedSharedEntry, service.hostedSharedAccess, service.operatorAuthority)
			service.echo.POST("/internal/v1/keys/call", service.entryKeyCall, service.hostedSharedEntry, service.hostedSharedAccess, service.operatorAuthority)
			if err := hubapi.FromFeatureError(service.database.plansService().ConfigurePlans(t.Context(), hostedplans.PlansInput(&hostedplans.HostedConfig{OrganizationID: string(org), Plans: &plans}))); err != nil {
				t.Fatal(err)
			}
			project := tracker.ProjectID("project_" + string(org))
			states := hubrecords.NativeTriageStates([]tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"Verified"}}, {Name: "Verified", Terminal: true, Transitions: []string{"Todo"}}})
			descriptor := hubTestPolicy()
			descriptor.Workflow = &policy.Workflow{Source: "WORKFLOW.md", Revision: descriptor.SourceRevision, States: states}
			descriptor = descriptor.WithID()
			revision, err := eventstore.NewContent(details).PrepareProjectPolicy(t.Context(), org, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			revision.ProjectID, revision.ApprovedBy, revision.ApprovedAt = project, "example-owner", now
			token := "create-token-" + string(org)
			credential := "create-operator-" + string(org)
			err = repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: org, ID: credential, Name: "Example operator", Hash: apikey.HashToken(token), Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, KeyScope: "write", ProjectAccess: "selected", Kind: "personal", UserID: user, MembershipID: membership.ID}); err != nil {
					return err
				}
				if err := w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: org, UserID: user, Email: "owner@example.test", MembershipID: membership.ID, Role: "owner", Active: true, PrincipalID: credential, CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
				record := projectstore.Record{Core: corestore.Project{OrganizationID: org, ID: project, Name: "Example", Slug: "example", Profile: "native", CreatedAt: now, WorkflowSource: "WORKFLOW.md", WorkflowSourceRevision: descriptor.SourceRevision}, States: states}
				record.Settings.DuplicateChallenge = true
				if _, err := w.CreateProjectRecord(t.Context(), record); err != nil {
					return err
				}
				if err := w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: org, UserID: user, ProjectID: project, CanWrite: true}); err != nil {
					return err
				}
				if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: credential, ProjectID: project}); err != nil {
					return err
				}
				return w.ApproveProjectPolicy(t.Context(), revision, "")
			})
			if err != nil {
				t.Fatal(err)
			}
			refresh := func() {
				t.Helper()
				projectNativeItemPages(t, service, org)
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					page, err := r.(searchstore.DuplicateSourceReader).DuplicateSources(t.Context(), searchstore.DuplicateSourceQuery{ProjectID: project, Text: "readiness", Now: now})
					if err == nil && (!page.State.Ready || !page.Exhausted || page.NextID != "" || len(page.Sources) > 5) {
						t.Fatal("source fixture is not current and complete")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}

			call := func(request tracker.CreateIssue, status int) []byte {
				t.Helper()
				raw, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items", org, project), bytes.NewReader(raw))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				service.echo.ServeHTTP(out, req)
				if out.Code != status {
					t.Fatalf("create status=%d want=%d body=%s", out.Code, status, out.Body.String())
				}
				return out.Body.Bytes()
			}
			readDetail := func(id tracker.NativeWorkItemID) tracker.NativeIssue {
				t.Helper()
				path := fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items/%s", org, project, id)
				response := performHubAPIRequest(t, service, http.MethodGet, path, token, nil)
				requireNativeStatus(t, response, http.StatusOK)
				var issue tracker.NativeIssue
				decodeHubResponse(t, response, &issue)
				if issue.OrganizationID != org || issue.ProjectID != project || issue.WorkItemID != id {
					t.Fatal("authenticated detail returned another issue or tenant")
				}
				return issue
			}
			requireOmittedRelations := func(raw []byte) {
				t.Helper()
				var issue tracker.NativeIssue
				if err := json.Unmarshal(raw, &issue); err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"dependencies", "blockers", "dependents", "related", "dependency_ready", "blocked_reason", "unblocks_reason"} {
					if !slices.Contains(issue.OmittedFields, field) {
						t.Fatalf("mutation response did not declare %s omitted", field)
					}
				}
				if len(issue.Dependencies) != 0 || len(issue.Blockers) != 0 || len(issue.Dependents) != 0 || len(issue.Related) != 0 || issue.DependencyReady || issue.BlockedReason != (tracker.DependencyReason{}) || issue.UnblocksReason != (tracker.DependencyReason{}) {
					t.Fatal("mutation response included omitted relationship facts")
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"dependencies", "blockers", "dependents", "related"} {
					value, found := fields[field]
					if field == "related" && !found {
						continue
					}
					if !bytes.Equal(value, []byte("[]")) {
						t.Fatalf("mutation %s must be an empty array when present: %s", field, value)
					}
				}
			}
			refresh()
			request := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "create-first"}, Title: "Filesystem import loses attachment references", Body: workItemRecordBody, State: "Todo"}
			first := call(request, http.StatusOK)
			var issue tracker.NativeIssue
			if err := json.Unmarshal(first, &issue); err != nil {
				t.Fatal(err)
			}
			if issue.WorkItemID == "" || issue.Number != 1 || issue.Body != request.Body || issue.State != "Todo" {
				t.Fatal("configured create lost issue fields")
			}
			if issue.Actor.Kind != "human" || issue.IssueContract == nil || len(issue.IssueContract.ConfirmedSections) == 0 {
				t.Fatalf("ordinary human filing did not confirm its criteria: actor=%+v contract=%+v", issue.Actor, issue.IssueContract)
			}
			if !bytes.Equal(first, call(request, http.StatusOK)) {
				t.Fatal("create replay changed response")
			}
			refresh()
			mutateIssue := func(method, suffix string, payload any, result any) {
				t.Helper()
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(method, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items/%s%s", org, project, issue.WorkItemID, suffix), bytes.NewReader(raw))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				service.echo.ServeHTTP(out, req)
				if out.Code != http.StatusOK {
					t.Fatalf("candidate mutation status=%d body=%s", out.Code, out.Body.String())
				}
				if result != nil {
					if err := json.Unmarshal(out.Body.Bytes(), result); err != nil {
						t.Fatal(err)
					}
				}
			}
			changeCandidate := func(archived bool) {
				t.Helper()
				previous := issue.Revision
				issue.Revision++
				issue.Archived = archived
				raw, err := json.Marshal(issue)
				if err != nil {
					t.Fatal(err)
				}
				version, err := eventstore.NewContent(details).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: org, ProjectID: project, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: int64(issue.Revision)}, raw)
				if err != nil {
					t.Fatal(err)
				}
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					row, err := w.WorkItem(t.Context(), project, issue.WorkItemID)
					if err != nil {
						return err
					}
					if row.Revision != int64(previous) {
						return corestore.ErrRevisionConflict
					}
					row.Archived = archived
					row.ActorPrincipalID = new(issue.Actor.PrincipalID)
					if _, err := w.UpdateWorkItem(t.Context(), row); err != nil {
						return err
					}
					if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
						return err
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			setRole := func(role string) {
				t.Helper()
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					member, err := w.AccessMember(t.Context(), user)
					if err != nil {
						return err
					}
					member.Role, member.UpdatedAt = role, now
					return w.UpdateAccessMember(t.Context(), member)
				}); err != nil {
					t.Fatal(err)
				}
			}
			for _, test := range []struct {
				name       string
				mutate     func()
				status     int
				wantReason string
			}{
				{name: "candidate revision related_to", status: http.StatusConflict, wantReason: "changed", mutate: func() {
					changeCandidate(false)
				}},
				{name: "archived candidate related_to", status: http.StatusConflict, wantReason: "archived", mutate: func() {
					changeCandidate(true)
				}},
			} {
				t.Run(test.name, func(t *testing.T) {
					request.IdempotencyKey = "stale-" + test.name
					var challenge duplicateChallenge
					if err := json.Unmarshal(call(request, http.StatusConflict), &challenge); err != nil {
						t.Fatal(err)
					}
					test.mutate()
					confirmation := request
					confirmation.ChallengeToken, confirmation.RelatedTo = challenge.ChallengeToken, []int{issue.Number}
					body := call(confirmation, test.status)
					var failure hubapi.NativeError
					if err := json.Unmarshal(body, &failure); err != nil {
						t.Fatal(err)
					}
					if failure.Code != "revision_conflict" || !strings.Contains(failure.Message, "#1") || !strings.Contains(failure.Message, test.wantReason) || !strings.Contains(failure.Message, "related_to") {
						t.Fatalf("invalid related_to error=%+v", failure)
					}
					if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
						if _, err := r.WorkItemByNumber(t.Context(), project, 2); !errors.Is(err, corestore.ErrNotFound) {
							t.Fatalf("refused confirmation created issue: %v", err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if issue.Archived {
						changeCandidate(false)
					}
					refresh()
				})
			}
			request.IdempotencyKey = "hidden-candidate"
			var hiddenChallenge duplicateChallenge
			if err := json.Unmarshal(call(request, http.StatusConflict), &hiddenChallenge); err != nil {
				t.Fatal(err)
			}
			originalPrincipal := issue.Actor.PrincipalID
			issue.Actor.PrincipalID = "other-reporter"
			changeCandidate(false)
			setRole("reporter")
			hiddenConfirmation := request
			hiddenConfirmation.ChallengeToken, hiddenConfirmation.NotDuplicateOf = hiddenChallenge.ChallengeToken, []int{issue.Number}
			call(hiddenConfirmation, http.StatusNotFound)
			setRole("owner")
			issue.Actor.PrincipalID = originalPrincipal
			changeCandidate(false)
			refresh()
			archiveDebits := func() (debits string) {
				if err := admin.QueryRowContext(t.Context(), `SELECT coalesce(string_agg(id||'='||collaboration_bytes,',' ORDER BY id),'') FROM archive_objects WHERE organization_id=$1 AND collaboration_bytes<>0`, org).Scan(&debits); err != nil {
					t.Fatal(err)
				}
				return debits
			}
			beforeChallenge, debitsBeforeChallenge := accounting(), archiveDebits()
			request.IdempotencyKey = "create-expired-challenge"
			var expiredChallenge duplicateChallenge
			if err := json.Unmarshal(call(request, http.StatusConflict), &expiredChallenge); err != nil {
				t.Fatal(err)
			}
			request.ChallengeToken, request.NotDuplicateOf = expiredChallenge.ChallengeToken, []int{issue.Number}
			now = now.Add(duplicateChallengeLifetime)
			call(request, http.StatusGone)
			request.ChallengeToken, request.NotDuplicateOf = "", nil
			request.IdempotencyKey = "create-confirmed"
			challenged := call(request, http.StatusConflict)
			var challenge duplicateChallenge
			if err := json.Unmarshal(challenged, &challenge); err != nil {
				t.Fatal(err)
			}
			if challenge.ChallengeToken == "" || len(challenge.PossibleDuplicates) != 1 || challenge.PossibleDuplicates[0].WorkItemID != issue.WorkItemID {
				t.Fatal("enabled duplicate policy did not challenge matching source")
			}
			request.ChallengeToken = challenge.ChallengeToken
			request.NotDuplicateOf = []int{issue.Number}
			request.RelatedTo = []int{issue.Number}
			foreignOrg := org + "_foreign"
			seedStartupOrganization(t, repository, foreignOrg)
			foreignScope := hubscope.NativeScope{Organization: foreignOrg, Project: project, Credential: hubapi.APICredential{ID: credential, Scope: hubapi.APIScopeOperator}}
			if _, err := service.prepareWorkItemDuplicateConfirmation(t.Context(), foreignScope, request); !errors.Is(err, receiptstore.ErrExpired) {
				t.Fatalf("cross-tenant challenge accepted: %v", err)
			}
			wrong := request
			wrong.ChallengeToken = "dup_unknown"
			call(wrong, http.StatusGone)
			wrong = request
			wrong.IdempotencyKey += "-other"
			call(wrong, http.StatusGone)
			wrong = request
			wrong.NotDuplicateOf = []int{issue.Number + 1000}
			call(wrong, http.StatusUnprocessableEntity)
			changed := request
			changed.Title += " changed"
			call(changed, http.StatusGone)
			if !bytes.Equal(challenged, call(tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: request.IdempotencyKey}, Title: request.Title, Body: request.Body, State: request.State}, http.StatusConflict)) {
				t.Fatal("challenge replay changed its response")
			}
			if accounting() != beforeChallenge || !reflect.DeepEqual(archiveDebits(), debitsBeforeChallenge) {
				t.Fatal("issuing, replaying or refusing duplicate challenges charged collaboration bytes or events")
			}
			beforeRollback, debitsBeforeRollback := accounting(), archiveDebits()
			rollback := errors.New("injected create rollback")
			service.config.TenantRepository = createProofRepository{Repository: repository, receiptError: rollback}
			call(request, http.StatusInternalServerError)
			service.config.TenantRepository = repository
			if accounting() != beforeRollback || !reflect.DeepEqual(archiveDebits(), debitsBeforeRollback) {
				t.Fatal("rollback changed collaboration bytes, archive debits or project event sequence")
			}
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				if _, err := r.WorkItemByNumber(t.Context(), project, 2); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("rollback left issue: %v", err)
				}
				operation := fmt.Sprintf("POST /api/v2/organizations/%s/projects/%s/work-items/duplicate-confirmation", org, project)
				if _, err := r.Receipt(t.Context(), credential, operation, request.IdempotencyKey); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("rollback left confirmation receipt: %v", err)
				}
				items, err := r.WorkItems(t.Context(), project, 0, 10)
				if err != nil {
					return err
				}
				if len(items) != 1 || items[0].NativeID != issue.WorkItemID {
					t.Fatal("rollback changed project issue population")
				}
				stored, err := r.(corestore.DuplicateChallengeReader).DuplicateChallenge(t.Context(), project, challenge.ChallengeToken)
				if err == nil && (stored.RequestID != request.IdempotencyKey || len(stored.Candidates) != 1) {
					t.Fatal("rollback changed challenge")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(challenged, call(tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: request.IdempotencyKey}, Title: request.Title, Body: request.Body, State: request.State}, http.StatusConflict)) {
				t.Fatal("rollback changed original challenge replay")
			}
			arrived := make(chan struct{}, 2)
			release := make(chan struct{})
			var barrier sync.WaitGroup
			var arrivals atomic.Int32
			service.config.TenantRepository = createProofRepository{Repository: repository, beforeLock: func() {
				if arrivals.Add(1) <= 2 {
					arrived <- struct{}{}
				}
				<-release
			}}
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				barrier.Wait()
			})
			confirmRaw, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			confirmations := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				barrier.Add(1)
				go func() {
					defer barrier.Done()
					req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items", org, project), bytes.NewReader(confirmRaw))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.echo.ServeHTTP(response, req)
					confirmations <- response
				}()
			}
			for range 2 {
				select {
				case <-arrived:
				case result := <-confirmations:
					t.Fatalf("confirmation returned before collision barrier: status=%d body=%s", result.Code, result.Body.String())
				}
			}
			close(release)
			firstConfirmation, secondConfirmation := <-confirmations, <-confirmations
			barrier.Wait()
			service.config.TenantRepository = repository
			if firstConfirmation.Code != http.StatusOK || secondConfirmation.Code != http.StatusOK || !bytes.Equal(firstConfirmation.Body.Bytes(), secondConfirmation.Body.Bytes()) {
				t.Fatalf("concurrent confirmations status=%d/%d", firstConfirmation.Code, secondConfirmation.Code)
			}
			confirmed := firstConfirmation.Body.Bytes()
			var created tracker.NativeIssue
			if err := json.Unmarshal(confirmed, &created); err != nil {
				t.Fatal(err)
			}
			if created.Number != 2 || created.Revision != 2 {
				t.Fatalf("confirmed issue number=%d revision=%d", created.Number, created.Revision)
			}
			requireOmittedRelations(confirmed)
			createdDetail := readDetail(created.WorkItemID)
			if len(createdDetail.Related) != 1 || createdDetail.Related[0].ID != issue.WorkItemID {
				t.Fatal("confirmed issue detail lost related link")
			}
			afterConfirmation, debitsAfterConfirmation := accounting(), archiveDebits()
			if afterConfirmation[1] != beforeRollback[1]+2 || debitsAfterConfirmation != debitsBeforeRollback {
				t.Fatalf("confirmation advanced project event sequence %d -> %d (want +2) or charged archive objects %q beside its collaboration debit", beforeRollback[1], afterConfirmation[1], debitsAfterConfirmation)
			}
			committed := func() (events []eventstore.Event, population int, relationships []corestore.Relationship) {
				t.Helper()
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					if events, err = r.Events(t.Context(), project, created.WorkItemID, 0, 10); err != nil {
						return err
					}
					items, err := r.WorkItems(t.Context(), project, 0, 10)
					if err != nil {
						return err
					}
					population = len(items)
					links, err := r.Relationships(t.Context(), project, created.WorkItemID, corestore.RelationshipCursor{}, 10)
					relationships = links.Items
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return events, population, relationships
			}
			confirmedEvents, confirmedPopulation, confirmedRelationships := committed()
			if len(confirmedEvents) != 2 || confirmedEvents[0].Type != "issue.created" || confirmedEvents[1].Type != "issue.edited" || confirmedPopulation != 2 || len(confirmedRelationships) != 1 || confirmedRelationships[0].RelatedWorkItemID != issue.WorkItemID {
				t.Fatalf("concurrent confirmations committed events=%v population=%d relationships=%+v", confirmedEvents, confirmedPopulation, confirmedRelationships)
			}
			var committedContent int64
			committedStore := eventstore.NewContent(details)
			for revision := int64(1); revision <= 2; revision++ {
				var version eventstore.CollaborationVersion
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					version, err = r.CollaborationVersion(t.Context(), string(created.WorkItemID), revision)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				raw, err := committedStore.CollaborationVersion(t.Context(), version)
				if err != nil {
					t.Fatal(err)
				}
				committedContent += int64(len(raw))
				if revision == 1 {
					fields := struct{ Title, Body, Labels, Assignees json.RawMessage }{Labels: json.RawMessage("null"), Assignees: json.RawMessage("null")}
					var text struct{ Title, Body string }
					if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &text) != nil {
						t.Fatal("decode committed create version")
					}
					committedContent += int64(len(text.Title) + len(text.Body) + len(fields.Labels) + len(fields.Assignees))
				}
			}
			for _, event := range confirmedEvents {
				_, raw, err := committedStore.EventWithPayload(t.Context(), event)
				if err != nil {
					t.Fatal(err)
				}
				var envelope struct {
					Actor json.RawMessage `json:"actor"`
					Data  json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(raw, &envelope); err != nil {
					t.Fatal(err)
				}
				committedContent += int64(len(envelope.Actor) + len(envelope.Data))
			}
			if committedContent <= 0 || afterConfirmation[0] != beforeRollback[0]+committedContent {
				t.Fatalf("confirmation debit=%d want the committed content once=%d", afterConfirmation[0]-beforeRollback[0], committedContent)
			}
			beforeReplay := afterConfirmation
			if !bytes.Equal(confirmed, call(request, http.StatusOK)) {
				t.Fatal("consumed challenge did not replay successful receipt")
			}
			replayEvents, replayPopulation, replayRelationships := committed()
			if accounting() != beforeReplay || !reflect.DeepEqual(archiveDebits(), debitsAfterConfirmation) || !reflect.DeepEqual(replayEvents, confirmedEvents) || replayPopulation != confirmedPopulation || !reflect.DeepEqual(replayRelationships, confirmedRelationships) {
				t.Fatal("confirmation replay charged collaboration bytes or changed committed records")
			}
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				links, err := r.Relationships(t.Context(), project, created.WorkItemID, corestore.RelationshipCursor{}, 10)
				if err != nil {
					return err
				}
				if len(links.Items) != 1 || links.Items[0].RelatedWorkItemID != issue.WorkItemID {
					t.Fatal("confirmation lost related link")
				}
				items, err := r.WorkItems(t.Context(), project, 0, 10)
				if err != nil {
					return err
				}
				if len(items) != 2 {
					t.Fatal("confirmation replay created an additional issue")
				}
				events, err := r.Events(t.Context(), project, created.WorkItemID, 0, 10)
				if err != nil {
					return err
				}
				if len(events) != 2 || events[0].Type != "issue.created" || events[1].Type != "issue.edited" {
					t.Fatal("confirmation replay duplicated create or related events")
				}
				if _, err := r.(corestore.DuplicateChallengeReader).DuplicateChallenge(t.Context(), project, challenge.ChallengeToken); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("confirmation retained consumed challenge: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			refresh()
			racing := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "racing-no-match"}, Title: "Ultraviolet marmalade telescope", Body: "Copper hedgehog circuitry", State: "Verified"}
			var inserted sync.Once
			service.config.TenantRepository = createProofRepository{Repository: repository, beforeLock: func() {
				inserted.Do(func() {
					service.config.TenantRepository = repository
					matching := racing
					matching.IdempotencyKey = "new-matching-source"
					call(matching, http.StatusOK)
				})
			}}
			call(racing, http.StatusConflict)
			service.config.TenantRepository = repository
			refresh()
			var raceChallenge duplicateChallenge
			if err := json.Unmarshal(call(racing, http.StatusConflict), &raceChallenge); err != nil {
				t.Fatal(err)
			}
			if len(raceChallenge.PossibleDuplicates) != 1 || raceChallenge.PossibleDuplicates[0].Number != 3 {
				t.Fatal("concurrent matching source did not invalidate no-match")
			}
			racing.ChallengeToken, racing.NotDuplicateOf = raceChallenge.ChallengeToken, []int{3}
			var expire sync.Once
			service.config.TenantRepository = createProofRepository{Repository: repository, beforeLock: func() {
				expire.Do(func() { now = now.Add(duplicateChallengeLifetime) })
			}}
			call(racing, http.StatusGone)
			service.config.TenantRepository = repository
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				if _, err := r.WorkItemByNumber(t.Context(), project, 4); !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("refused stale/expired create left issue: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var workflowHook *projectUpdateBeforeWriteRepository
			var workflowErr error
			for _, test := range []struct {
				name    string
				key     string
				mutate  func()
				restore func()
			}{
				{
					name: "stale-source-sequence",
					key:  "stale-source-sequence",
					mutate: func() {
						mutateIssue(http.MethodPost, "/comments", tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "source-comment"}, Body: "Additional attachment reference evidence"}, nil)
					},
				},
				{
					name: "candidate revision",
					key:  "dismiss-candidate-revision",
					mutate: func() {
						changeCandidate(false)
					},
				},
				{
					name: "archived candidate",
					key:  "dismiss-archived-candidate",
					mutate: func() {
						changeCandidate(true)
					},
					restore: func() {
						changeCandidate(false)
					},
				},
				{
					name: "project workflow",
					key:  "dismiss-project-workflow",
					mutate: func() {
						workflowHook = &projectUpdateBeforeWriteRepository{Repository: repository, before: func() error {
							workflowErr = repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
								record, err := w.ProjectRecord(t.Context(), project)
								if err != nil {
									return err
								}
								record.Core.RequireDependencies = !record.Core.RequireDependencies
								_, err = w.UpdateProjectRecord(t.Context(), record)
								return err
							})
							return workflowErr
						}}
						service.config.TenantRepository = workflowHook
					},
					restore: func() {
						service.config.TenantRepository = repository
						if workflowErr != nil {
							t.Fatalf("update project workflow: %v", workflowErr)
						}
						if workflowHook.before != nil {
							t.Fatal("project update did not run before the confirmation write")
						}
						if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
							record, err := w.ProjectRecord(t.Context(), project)
							if err != nil {
								return err
							}
							record.Core.RequireDependencies = !record.Core.RequireDependencies
							_, err = w.UpdateProjectRecord(t.Context(), record)
							return err
						}); err != nil {
							t.Fatal(err)
						}
					},
				},
			} {
				t.Run(test.name, func(t *testing.T) {
					refresh()
					dismissRequest := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: test.key}, Title: request.Title, Body: request.Body, State: request.State}
					var dismissChallenge duplicateChallenge
					if err := json.Unmarshal(call(dismissRequest, http.StatusConflict), &dismissChallenge); err != nil || dismissChallenge.ChallengeToken == "" {
						t.Fatalf("challenge=%+v err=%v", dismissChallenge, err)
					}
					test.mutate()
					var replayed duplicateChallenge
					if err := json.Unmarshal(call(dismissRequest, http.StatusConflict), &replayed); err != nil || replayed.ChallengeToken != dismissChallenge.ChallengeToken {
						t.Fatalf("warning replay after %s=%+v err=%v", test.name, replayed, err)
					}
					numbers := make([]int, 0, len(dismissChallenge.PossibleDuplicates))
					for _, candidate := range dismissChallenge.PossibleDuplicates {
						numbers = append(numbers, candidate.Number)
					}
					confirm := dismissRequest
					confirm.ChallengeToken, confirm.NotDuplicateOf = dismissChallenge.ChallengeToken, numbers
					var confirmed tracker.NativeIssue
					if err := json.Unmarshal(call(confirm, http.StatusOK), &confirmed); err != nil || confirmed.WorkItemID == "" {
						t.Fatalf("confirmation after %s=%+v err=%v", test.name, confirmed, err)
					}
					if detail := readDetail(confirmed.WorkItemID); len(detail.Related) != 0 {
						t.Fatalf("dismissal created related links: %+v", detail.Related)
					}
					if test.restore != nil {
						test.restore()
					}
				})
			}
			refresh()
			entrySigner := hostedSharedKey(7)
			service.config.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{entrySigner.Public().(ed25519.PublicKey)}, Generation: 1}
			if err := service.config.Hosted.SharedEntry.Validate(string(org)); err != nil {
				t.Fatal(err)
			}
			service.config.Hosted.SharedEntry.Verifier().Now = service.config.Clock
			entryPermission := apikey.ScopeWrite
			entryCall := func(path string, payload any, statuses ...int) *httptest.ResponseRecorder {
				t.Helper()
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
				id, err := cloudassert.NewID()
				if err != nil {
					t.Fatal(err)
				}
				claims := cloudassert.Claims{Issuer: "entry", Audience: string(org), Generation: 1, Kind: cloudassert.KindKey, Method: http.MethodPost, Path: path, BodyDigest: cloudassert.BodyDigest(raw), IssuedAt: now, ExpiresAt: now.Add(20 * time.Second), ID: id, Subject: user, ProviderOrganization: "provider_" + string(org), Role: "owner", Key: &apikey.KeyAuthority{ID: "entry-key-" + string(org), Kind: "personal", Permission: entryPermission, ProjectContext: apikey.ProjectContext{Access: "selected", Projects: []string{string(project)}}}}
				assertion, err := cloudassert.Sign(entrySigner, claims)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set(cloudassert.Header, assertion)
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				service.echo.ServeHTTP(out, req)
				status := http.StatusOK
				if len(statuses) > 0 {
					status = statuses[0]
				}
				if out.Code != status {
					t.Fatalf("entry path=%s status=%d body=%s", path, out.Code, out.Body.String())
				}
				return out
			}
			catalog := entryCall("/internal/v1/keys/catalog", map[string]any{})
			var definitions []operatortool.Definition
			if err := json.Unmarshal(catalog.Body.Bytes(), &definitions); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, definition := range definitions {
				found = found || definition.Name == operatortool.FileIssue
			}
			if !found {
				t.Fatal("file_issue catalog leaf missing")
			}
			entryCreated := entryCall("/internal/v1/keys/call", map[string]any{"name": operatortool.FileIssue, "connection_id": "example-connection", "arguments": map[string]any{"project_id": project, "title": "Zebra quartz envelope", "description": "Cobalt lantern velocity", "state": "Verified", "request_id": "catalog-create"}})
			var entryEnvelope struct {
				ResourceID tracker.NativeWorkItemID `json:"resource_id"`
				Data       tracker.NativeIssue      `json:"data"`
			}
			if err := json.Unmarshal(entryCreated.Body.Bytes(), &entryEnvelope); err != nil {
				t.Fatal(err)
			}
			entryIssue := entryEnvelope.Data
			if entryEnvelope.ResourceID != entryIssue.WorkItemID {
				t.Fatal("file_issue resource identity differs from issue")
			}
			if entryIssue.WorkItemID == "" || entryIssue.OrganizationID != org || entryIssue.ProjectID != project || entryIssue.Title != "Zebra quartz envelope" || entryIssue.Body != "Cobalt lantern velocity" || entryIssue.State != "Verified" {
				t.Fatal("file_issue response lost canonical issue fields")
			}
			var storedRow corestore.WorkItem
			var storedVersion eventstore.CollaborationVersion
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				storedRow, err = r.WorkItem(t.Context(), project, entryIssue.WorkItemID)
				if err != nil {
					return err
				}
				storedVersion, err = r.CollaborationVersion(t.Context(), string(storedRow.NativeID), storedRow.Revision)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			stored, err := service.HydrateWorkItemRecord(t.Context(), storedRow, storedVersion)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Title != entryIssue.Title || stored.Body != entryIssue.Body || stored.State != entryIssue.State || stored.OrganizationID != org || stored.ProjectID != project {
				t.Fatal("file_issue stored fields differ from response")
			}
			refresh()
			entryArguments := map[string]any{"project_id": project, "title": entryIssue.Title, "description": entryIssue.Body, "state": "Verified", "request_id": "catalog-confirm"}
			entryPayload := map[string]any{"name": operatortool.FileIssue, "connection_id": "example-connection", "arguments": entryArguments}
			entryChallenged := entryCall("/internal/v1/keys/call", entryPayload)
			var challengeEnvelope struct {
				Data duplicateChallenge `json:"data"`
			}
			if err := json.Unmarshal(entryChallenged.Body.Bytes(), &challengeEnvelope); err != nil {
				t.Fatal(err)
			}
			entryChallenge := challengeEnvelope.Data
			if entryChallenge.ChallengeToken == "" || len(entryChallenge.PossibleDuplicates) != 1 || entryChallenge.PossibleDuplicates[0].WorkItemID != entryIssue.WorkItemID {
				t.Fatal("signed file_issue lost duplicate challenge")
			}
			entryArguments["challenge_token"], entryArguments["not_duplicate_of"], entryArguments["related_to"] = entryChallenge.ChallengeToken, []int{entryIssue.Number}, []int{entryIssue.Number}
			service.config.TenantRepository = duplicateBoundedRepository{Repository: repository}
			entryConfirmed := entryCall("/internal/v1/keys/call", entryPayload)
			service.config.TenantRepository = repository
			if err := json.Unmarshal(entryConfirmed.Body.Bytes(), &entryEnvelope); err != nil {
				t.Fatal(err)
			}
			if entryEnvelope.Data.Number != entryIssue.Number+1 {
				t.Fatal("signed file_issue confirmation lost issue number")
			}
			entryDetail := readDetail(entryEnvelope.Data.WorkItemID)
			if len(entryDetail.Related) != 1 || entryDetail.Related[0].ID != entryIssue.WorkItemID {
				t.Fatal("signed file_issue confirmation detail lost related link")
			}
			if related := entryDetail.Related[0]; related.Title != entryIssue.Title || related.State != entryIssue.State || !related.Terminal || related.ProjectID != project || related.WebURL != fmt.Sprintf("http://example.test/example-%s/example/issues/%d", strings.TrimPrefix(string(org), "org_"), entryIssue.Number) {
				t.Fatalf("confirmation link lost typed candidate fields: %+v", related)
			}
			beforeSignedReplay := accounting()
			entryReplayed := entryCall("/internal/v1/keys/call", entryPayload)
			var confirmationResponses [2]struct {
				ResourceID tracker.NativeWorkItemID `json:"resource_id"`
				Revision   tracker.Revision         `json:"revision,string"`
				URL        string                   `json:"url"`
				Data       json.RawMessage          `json:"data"`
			}
			for i, response := range []*httptest.ResponseRecorder{entryConfirmed, entryReplayed} {
				if err := json.Unmarshal(response.Body.Bytes(), &confirmationResponses[i]); err != nil {
					t.Fatal(err)
				}
				requireOmittedRelations(confirmationResponses[i].Data)
			}
			original, replayed := confirmationResponses[0], confirmationResponses[1]
			if original.ResourceID != replayed.ResourceID || original.Revision != replayed.Revision || original.URL != replayed.URL || !bytes.Equal(original.Data, replayed.Data) {
				t.Fatal("signed file_issue confirmation replay changed canonical outcome")
			}
			if accounting() != beforeSignedReplay {
				t.Fatal("signed confirmation replay changed accounting or events")
			}
			t.Run("machine fingerprint occurrence and terminal history", func(t *testing.T) {
				refresh()
				machine := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "machine-first"}, Title: "Example machine finding", Body: issueorigin.Stamp(workItemRecordBody+"\n\nRepeated example backend failure", issueorigin.Origin{Kind: "doctor", Instance: "example-instance", Fingerprint: "example-machine-fingerprint"}), State: "Todo"}
				var original tracker.NativeIssue
				if err := json.Unmarshal(call(machine, http.StatusOK), &original); err != nil {
					t.Fatal(err)
				}
				if original.Actor.Kind != "human" || original.Body != machine.Body || original.IssueContract == nil || original.IssueContract.Exempt || len(original.IssueContract.ConfirmedSections) != 0 {
					t.Fatalf("machine origin gained human confirmation or changed source: actor=%+v contract=%+v body_matches=%t", original.Actor, original.IssueContract, original.Body == machine.Body)
				}
				refresh()
				machine.IdempotencyKey = "machine-occurrence"
				machine.Priority = new(1)
				machine.Provenance = &tracker.Provenance{Provider: "github", ExternalID: "example-machine-occurrence", AuthorID: "example-author", CreatedAt: now, UpdatedAt: now, ObservedAt: now}
				var reused tracker.NativeIssue
				response := call(machine, http.StatusOK)
				if err := json.Unmarshal(response, &reused); err != nil {
					t.Fatal(err)
				}
				if reused.WorkItemID != original.WorkItemID || !reused.PublicationReused || reused.State != original.State || reused.Priority == nil || *reused.Priority != 1 {
					t.Fatal("machine fingerprint did not preserve current issue, priority and dispatch intent")
				}
				before := accounting()
				if !bytes.Equal(response, call(machine, http.StatusOK)) || accounting() != before {
					t.Fatal("machine occurrence replay created additional writes")
				}
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					comments, err := r.Comments(t.Context(), project, original.WorkItemID, 0, 10)
					if err == nil && len(comments) != 1 {
						t.Fatal("machine occurrence did not create exactly one comment")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				machine.Provenance = nil
				machine.Title, machine.State, machine.IdempotencyKey = "Example closed machine finding", "Verified", "machine-closed"
				machine.Body = issueorigin.Stamp("Closed example finding", issueorigin.Origin{Kind: "doctor", Instance: "example-instance", Fingerprint: "example-closed-fingerprint"})
				if err := json.Unmarshal(call(machine, http.StatusOK), &original); err != nil {
					t.Fatal(err)
				}
				refresh()
				machine.IdempotencyKey = "machine-closed-occurrence"
				before = accounting()
				if err := json.Unmarshal(call(machine, http.StatusOK), &reused); err != nil {
					t.Fatal(err)
				}
				if reused.WorkItemID != original.WorkItemID || !reused.PublicationReused || reused.State != "Verified" || accounting() != before {
					t.Fatal("machine duplicate reopened or rewrote closed history")
				}
			})
			for _, test := range []struct {
				name      string
				page      searchstore.DuplicateSourcePage
				err       error
				race      bool
				readMoved bool
			}{
				{name: "unavailable index", page: searchstore.DuplicateSourcePage{Exhausted: true}},
				{name: "pending index", err: searchstore.ErrIndexPending},
				{name: "index becomes pending before write", page: searchstore.DuplicateSourcePage{State: searchstore.DuplicateSourceState{Ready: true}}, race: true},
				{name: "duplicate source moves during read", page: searchstore.DuplicateSourcePage{State: searchstore.DuplicateSourceState{Ready: true}}, readMoved: true},
			} {
				t.Run(test.name, func(t *testing.T) {
					proof := createProofRepository{Repository: repository, duplicatePage: &test.page, duplicateError: test.err}
					if test.race {
						proof.sourceError = searchstore.ErrIndexPending
						proof.beforeWrite = func() { test.page.State.Ready = false }
					}
					if test.readMoved {
						var moved atomic.Bool
						proof.duplicateErrorFunc = func() error {
							if moved.CompareAndSwap(false, true) {
								return corestore.ErrRevisionConflict
							}
							return nil
						}
					}
					service.config.TenantRepository = proof
					defer func() { service.config.TenantRepository = repository }()
					fallback := request
					fallback.ChallengeToken, fallback.NotDuplicateOf, fallback.RelatedTo = "", nil, nil
					fallback.IdempotencyKey = "fallback-create-" + test.name
					created := call(fallback, http.StatusOK)
					if !bytes.Equal(created, call(fallback, http.StatusOK)) {
						t.Fatal("unavailable-index filing replay changed response")
					}
					if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
						current, err := r.ProjectRecord(t.Context(), project)
						if err == nil && !current.Settings.DuplicateChallenge {
							t.Fatal("unavailable-index filing disabled duplicate policy")
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				})
			}
			t.Run("actual pending index filing", func(t *testing.T) {
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					state, err := r.(searchstore.DuplicateSourceReader).DuplicateSourceState(t.Context(), project)
					if err == nil && state.Ready {
						t.Fatal("pending fixture unexpectedly has an available index")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				fallback := request
				fallback.ChallengeToken, fallback.NotDuplicateOf, fallback.RelatedTo = "", nil, nil
				fallback.IdempotencyKey = "actual-pending-create"
				response := call(fallback, http.StatusOK)
				before := accounting()
				if !bytes.Equal(response, call(fallback, http.StatusOK)) || accounting() != before {
					t.Fatal("pending-index replay added canonical writes")
				}
			})
			t.Run("edit_item preserves workflow and attachment authority", func(t *testing.T) {
				const attachmentID = "att_0123456789abcdef0123456789abcdef"
				const deletedAttachmentID = "att_1123456789abcdef0123456789abcdef"
				const foreignAttachmentID = "att_2123456789abcdef0123456789abcdef"
				foreignCredentialID := "foreign-owner-" + string(foreignOrg)
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					for _, id := range []string{attachmentID, deletedAttachmentID} {
						metadata := attachment.Metadata{ID: id, ProjectID: string(project), Uploader: credential, Name: "example.png", ContentType: "image/png", Size: 10, SHA256: strings.Repeat("a", 64), Width: 1, Height: 1, CreatedAt: now}
						if id == deletedAttachmentID {
							metadata.DeletedAt = new(now)
						}
						if err := w.CreateAttachment(t.Context(), attachmentstore.Record{OrganizationID: org, Kind: "attachment", Metadata: metadata}); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := repository.WriteTenant(t.Context(), foreignOrg, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: foreignOrg, ID: project, Name: "Example foreign project", Slug: "foreign-example", Profile: "native", CreatedAt: now}, States: states}); err != nil {
						return fmt.Errorf("create foreign project: %w", err)
					}
					if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: foreignOrg, ID: foreignCredentialID, Name: "Example foreign owner", Hash: apikey.HashToken("foreign-token-" + string(foreignOrg)), Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, KeyScope: "write", ProjectAccess: "selected", Kind: "personal", UserID: "foreign-user-" + string(foreignOrg), MembershipID: "foreign-member-" + string(foreignOrg)}); err != nil {
						return fmt.Errorf("create foreign uploader: %w", err)
					}
					if err := w.CreateAttachment(t.Context(), attachmentstore.Record{OrganizationID: foreignOrg, Kind: "attachment", Metadata: attachment.Metadata{ID: foreignAttachmentID, ProjectID: string(project), Uploader: foreignCredentialID, Name: "foreign.png", ContentType: "image/png", Size: 10, SHA256: strings.Repeat("b", 64), Width: 1, Height: 1, CreatedAt: now}}); err != nil {
						return fmt.Errorf("create foreign attachment: %w", err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				edit := func(key string, revision tracker.Revision, changes map[string]any, status int) []byte {
					t.Helper()
					arguments := map[string]any{"project_id": project, "identifier": issue.WorkItemID, "expected_revision": fmt.Sprint(revision), "request_id": key}
					for name, value := range changes {
						arguments[name] = value
					}
					return entryCall("/internal/v1/keys/call", map[string]any{"name": operatortool.EditItem, "connection_id": "example-connection", "arguments": arguments}, status).Body.Bytes()
				}
				read := func() tracker.NativeIssue {
					t.Helper()
					row, version, err := service.ReadWorkItemRecord(t.Context(), hubscope.NativeScope{Organization: org, Project: project}, string(issue.WorkItemID))
					if err != nil {
						t.Fatal(err)
					}
					stored, err := service.HydrateWorkItemRecord(t.Context(), row, version)
					if err != nil {
						t.Fatal(err)
					}
					return stored
				}
				current := read()
				issue = current
				issue.Body += "\n![Example](attachment:" + attachmentID + ")"
				changeCandidate(false)
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.BindAttachment(t.Context(), attachmentstore.Reference{ProjectID: project, AttachmentID: attachmentID, WorkItemID: issue.WorkItemID})
				}); err != nil {
					t.Fatal(err)
				}
				current = read()
				succeed := func(key string, changes map[string]any) {
					t.Helper()
					prior := accounting()
					response := edit(key, current.Revision, changes, http.StatusOK)
					next := read()
					if accounting()[1] != prior[1]+1 {
						t.Fatalf("edit %s advanced the event sequence %d -> %d, want one event", key, prior[1], accounting()[1])
					}
					if next.Revision != current.Revision+1 || next.WorkItemID != current.WorkItemID || next.State != current.State {
						t.Fatal("edit changed identity, workflow state or revision incorrectly")
					}
					if title, ok := changes["title"]; ok && next.Title != title {
						t.Fatal("edit did not persist title")
					}
					if body, ok := changes["body"]; ok && next.Body != body {
						t.Fatal("edit did not persist body")
					}
					if _, ok := changes["body"]; !ok && next.Body != current.Body {
						t.Fatal("edit lost existing body or attachment references")
					}
					if priority, ok := changes["priority"]; ok && (next.Priority == nil || *next.Priority != priority) {
						t.Fatal("edit did not persist priority")
					}
					before := accounting()
					var outcomes [2]struct {
						ResourceID tracker.NativeWorkItemID `json:"resource_id"`
						Revision   tracker.Revision         `json:"revision,string"`
						URL        string                   `json:"url"`
						Data       json.RawMessage          `json:"data"`
					}
					for i, raw := range [][]byte{response, edit(key, current.Revision, changes, http.StatusOK)} {
						if err := json.Unmarshal(raw, &outcomes[i]); err != nil {
							t.Fatal(err)
						}
					}
					original, replayed := outcomes[0], outcomes[1]
					if original.ResourceID != next.WorkItemID || original.Revision != next.Revision || original.ResourceID != replayed.ResourceID || original.Revision != replayed.Revision || original.URL != replayed.URL || !bytes.Equal(original.Data, replayed.Data) {
						t.Fatal("edit replay changed canonical resource or receipt payload")
					}
					if read().Revision != next.Revision || accounting() != before {
						t.Fatal("edit replay changed persisted revision, accounting or event sequence")
					}
					current = next
				}
				for index, changes := range []map[string]any{{"title": "Example edited attachment issue", "priority": 2}, {"body": workItemRecordBody + "\nUpdated evidence.\n![Example](attachment:" + attachmentID + ")"}, {"priority": 1}} {
					succeed(fmt.Sprintf("edit-item-%d", index), changes)
				}
				references := func(organization tracker.OrganizationID, id string) (refs []attachmentstore.Reference) {
					t.Helper()
					if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
						var err error
						refs, err = r.AttachmentReferences(t.Context(), project, id, 10)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return refs
				}
				unavailableReference := func(key string, id string) {
					t.Helper()
					response := edit(key, current.Revision, map[string]any{"body": workItemRecordBody + "\n![Example](attachment:" + id + ")"}, http.StatusUnprocessableEntity)
					var refusal struct {
						Code string `json:"code"`
					}
					if err := json.Unmarshal(response, &refusal); err != nil || refusal.Code != "not_ready" {
						t.Fatal("new attachment reference lost its existing storage refusal")
					}
				}
				before := accounting()
				edit("edit-stale", current.Revision-1, map[string]any{"title": "Stale edit"}, http.StatusConflict)
				edit("edit-invalid-contract", current.Revision, map[string]any{"body": "Missing required issue sections"}, http.StatusUnprocessableEntity)
				unavailableReference("edit-deleted-attachment", deletedAttachmentID)
				unavailableReference("edit-foreign-attachment", foreignAttachmentID)
				entryPermission = apikey.ScopeRead
				edit("edit-read-only", current.Revision, map[string]any{"title": "Unauthorized edit"}, http.StatusForbidden)
				entryPermission = apikey.ScopeWrite
				if read().Revision != current.Revision || accounting() != before {
					t.Fatal("refused edit changed persisted state, accounting or event sequence")
				}
				succeed("edit-remove-attachment", map[string]any{"body": workItemRecordBody + "\nUpdated issue without visual references."})
				if refs := references(org, attachmentID); len(refs) != 0 {
					t.Fatalf("removed reference kept this issue's ordinary binding: %+v", refs)
				}
				if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
					record, err := r.Attachment(t.Context(), project, attachmentID)
					if err == nil && (record.Metadata.DeletedAt != nil || record.ObjectDeletedAt != nil) {
						return errors.New("removed reference deleted the attachment itself")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				succeed("edit-re-add-attachment", map[string]any{"body": workItemRecordBody + "\nReadded evidence.\n![Example](attachment:" + attachmentID + ")"})
				if refs := references(org, attachmentID); len(refs) != 1 || refs[0].WorkItemID != issue.WorkItemID || refs[0].CommentID != "" {
					t.Fatalf("re-added readable attachment was not bound to this issue exactly once: %+v", refs)
				}
				if refs := references(foreignOrg, foreignAttachmentID); len(refs) != 0 {
					t.Fatal("refused edit bound another tenant's attachment")
				}
				issue = current
			})
			service.config.Hosted.SharedEntry = nil
			var currentProject projectstore.Record
			if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				currentProject, err = r.ProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			refresh()
			workflowReplay := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "workflow-replay"}, Title: request.Title, Body: request.Body, State: request.State}
			var workflowChallenge duplicateChallenge
			if err := json.Unmarshal(call(workflowReplay, http.StatusConflict), &workflowChallenge); err != nil || workflowChallenge.ChallengeToken == "" {
				t.Fatalf("workflow replay fixture did not challenge: %v", err)
			}
			mismatchedProject := currentProject
			mismatchedProject.Core.WorkflowSourceRevision = "unapproved-source"
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.UpdateProjectRecord(t.Context(), mismatchedProject)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			call(tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "mismatched-workflow-source"}, Title: "Unapproved workflow source", Body: workItemRecordBody, State: "Todo"}, http.StatusConflict)
			var refusedReplay duplicateChallenge
			if err := json.Unmarshal(call(workflowReplay, http.StatusConflict), &refusedReplay); err != nil || refusedReplay.ChallengeToken != "" {
				t.Fatalf("mismatched workflow replay exposed challenge: %v", err)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				current, err := w.ProjectRecord(t.Context(), project)
				if err != nil {
					return err
				}
				current.Core.WorkflowSourceRevision = currentProject.Core.WorkflowSourceRevision
				_, err = w.UpdateProjectRecord(t.Context(), current)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			ownerToken := token
			token = "read-token-" + string(org)
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				readID := "read-key-" + string(org)
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: org, ID: readID, Name: "Read only example", Hash: apikey.HashToken(token), Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, KeyScope: "read", ProjectAccess: "selected", Kind: "personal", UserID: user, MembershipID: membership.ID}); err != nil {
					return err
				}
				return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: readID, ProjectID: project})
			}); err != nil {
				t.Fatal(err)
			}
			call(request, http.StatusForbidden)
			token = ownerToken
			setRole("member")
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error { return w.DeleteAccessTokenGrant(t.Context(), credential, project) }); err != nil {
				t.Fatal(err)
			}
			call(request, http.StatusNotFound)
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: credential, ProjectID: project})
			}); err != nil {
				t.Fatal(err)
			}

			refresh()
			grantRace := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "grant-revoked-before-commit"}, Title: "Cobalt octopus conveyor", Body: "Unique filing for current project authorization", State: "Verified"}
			var revokeGrant sync.Once
			service.config.TenantRepository = createProofRepository{Repository: repository, beforeWrite: func() {
				revokeGrant.Do(func() {
					if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						return w.DeleteAccessTokenGrant(t.Context(), credential, project)
					}); err != nil {
						t.Fatal(err)
					}
				})
			}}
			beforeGrantRace := accounting()
			call(grantRace, http.StatusNotFound)
			service.config.TenantRepository = repository
			if accounting() != beforeGrantRace {
				t.Fatal("revoked project selection changed durable accounting or events")
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				return w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: credential, ProjectID: project})
			}); err != nil {
				t.Fatal(err)
			}
			setRole("viewer")
			call(request, http.StatusForbidden)
			setRole("owner")
			refresh()
			revokedRequest := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "challenge-current-key"}, Title: request.Title, Body: request.Body, State: request.State}
			var revokedChallenge duplicateChallenge
			if err := json.Unmarshal(call(revokedRequest, http.StatusConflict), &revokedChallenge); err != nil {
				t.Fatal(err)
			}
			revokedRequest.ChallengeToken, revokedRequest.NotDuplicateOf = revokedChallenge.ChallengeToken, []int{issue.Number}
			now = now.Add(receiptstore.ReplayRetention)
			call(request, http.StatusGone)
			now = now.Add(time.Nanosecond)
			if err := service.expireNativeRecords(t.Context(), now); err != nil {
				t.Fatal(err)
			}
			call(request, http.StatusGone)
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error { return w.RevokeAccessCredential(t.Context(), credential, now) }); err != nil {
				t.Fatal(err)
			}
			call(request, http.StatusUnauthorized)
			call(revokedRequest, http.StatusUnauthorized)
		})
	}
}

type createProofRepository struct {
	tenantstore.Repository
	beforeWrite        func()
	beforeLock         func()
	receiptError       error
	duplicatePage      *searchstore.DuplicateSourcePage
	duplicateError     error
	duplicateErrorFunc func() error
	sourceError        error
}

func (r createProofRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		if r.duplicatePage != nil || r.duplicateErrorFunc != nil {
			var page searchstore.DuplicateSourcePage
			if r.duplicatePage != nil {
				page = *r.duplicatePage
			}
			return read(createProofReader{Reader: reader, page: page, err: r.duplicateError, errFunc: r.duplicateErrorFunc})
		}
		return read(reader)
	})
}

type createProofReader struct {
	tenantstore.Reader
	page    searchstore.DuplicateSourcePage
	err     error
	errFunc func() error
}

func (r createProofReader) DuplicateSources(ctx context.Context, query searchstore.DuplicateSourceQuery) (searchstore.DuplicateSourcePage, error) {
	if r.errFunc != nil {
		if err := r.errFunc(); err != nil {
			return searchstore.DuplicateSourcePage{}, err
		}
		return r.Reader.(searchstore.DuplicateSourceReader).DuplicateSources(ctx, query)
	}
	return r.page, r.err
}

func (r createProofReader) DuplicateSourceState(ctx context.Context, project tracker.ProjectID) (searchstore.DuplicateSourceState, error) {
	if r.errFunc != nil {
		return r.Reader.(searchstore.DuplicateSourceReader).DuplicateSourceState(ctx, project)
	}
	return r.page.State, r.err
}

func (r createProofRepository) WriteTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	if r.beforeWrite == nil && r.beforeLock == nil && r.receiptError == nil && r.sourceError == nil {
		return r.Repository.WriteTenant(ctx, organization, workload, write)
	}
	if r.beforeWrite != nil {
		r.beforeWrite()
	}
	return r.Repository.WriteTenant(ctx, organization, workload, func(w tenantstore.Writer) error {
		return write(createProofWriter{Writer: w, DuplicateChallengeWriter: w.(corestore.DuplicateChallengeWriter), DuplicateSourceWriter: w.(searchstore.DuplicateSourceWriter), beforeLock: r.beforeLock, receiptError: r.receiptError, sourceError: r.sourceError})
	})
}

type createProofWriter struct {
	tenantstore.Writer
	corestore.DuplicateChallengeWriter
	searchstore.DuplicateSourceWriter
	beforeLock   func()
	receiptError error
	sourceError  error
}

func (w createProofWriter) LockDuplicateSource(ctx context.Context, project tracker.ProjectID, sequence int64) error {
	if w.sourceError != nil {
		return w.sourceError
	}
	return w.DuplicateSourceWriter.LockDuplicateSource(ctx, project, sequence)
}

func (w createProofWriter) LockWorkItemProject(ctx context.Context, project tracker.ProjectID) error {
	if w.beforeLock != nil {
		w.beforeLock()
	}
	return w.Writer.LockWorkItemProject(ctx, project)
}

func (w createProofWriter) PutReceipt(ctx context.Context, receipt eventstore.Receipt) (eventstore.Receipt, error) {
	stored, err := w.Writer.PutReceipt(ctx, receipt)
	if err == nil && w.receiptError != nil {
		return stored, w.receiptError
	}
	return stored, err
}

type duplicateBoundedRepository struct{ tenantstore.Repository }

func (r duplicateBoundedRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, org, workload, func(reader tenantstore.Reader) error {
		return read(duplicateBoundedReader{Reader: reader, DuplicateChallengeReader: reader.(corestore.DuplicateChallengeReader)})
	})
}

type duplicateBoundedReader struct {
	tenantstore.Reader
	corestore.DuplicateChallengeReader
}

func (duplicateBoundedReader) CollaborationVersion(context.Context, string, int64) (eventstore.CollaborationVersion, error) {
	return eventstore.CollaborationVersion{}, errors.New("confirmation must not hydrate candidate content")
}

func (duplicateBoundedReader) Relationships(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, corestore.RelationshipCursor, int) (corestore.RelationshipPage, error) {
	return corestore.RelationshipPage{}, errors.New("confirmation must not scan candidate relationships")
}

func TestPostgresDuplicateChallengeDismissalAndRelated(t *testing.T) {
	t.Parallel()
	repository, _ := projectRecordPostgresWithAdmin(t, 4)
	now := time.Date(2026, 11, 12, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name           string
		notDuplicateOf []int
		relatedTo      []int
		wantRelated    []int
		wantRevision   tracker.Revision
	}{
		{
			name:           "all dismissed with not_duplicate_of",
			notDuplicateOf: []int{1, 2, 3},
			wantRevision:   1,
		},
		{
			name:         "all dismissed without naming candidates",
			wantRevision: 1,
		},
		{
			name:           "subset explicitly related with not_duplicate_of",
			notDuplicateOf: []int{1, 2, 3},
			relatedTo:      []int{2},
			wantRelated:    []int{2},
			wantRevision:   2,
		},
		{
			name:         "subset explicitly related without not_duplicate_of",
			relatedTo:    []int{1, 3},
			wantRelated:  []int{1, 3},
			wantRevision: 3,
		},
	}
	for _, org := range []tracker.OrganizationID{"org_dismiss_first", "org_dismiss_second"} {
		t.Run(string(org), func(t *testing.T) {
			seedStartupOrganization(t, repository, org)
			details := &memoryRunDetails{}
			plans := hostedplans.PilotPlans()
			provider := newHostedSecurityProvider()
			user := "example-owner-" + string(org)
			membership := auth.Membership{ID: "membership-" + string(org), UserID: user, OrganizationID: "provider_" + string(org), Status: "active"}
			membership.Role.Slug = "owner"
			provider.members[membership.ID] = membership
			service := &Service{
				echo:              echo.New(),
				notifications:     newNotificationBroker(),
				secretRewrapReady: make(chan struct{}),
				database:          &database{postgres: repository, billingRepository: repository, billingAuditStore: details, hostedOrganization: org, now: func() time.Time { return now }, logger: discardLogger()},
				config:            Config{Hosted: &hostedplans.HostedConfig{OrganizationID: string(org), WorkOSOrganizationID: "provider_" + string(org), Provider: provider, PublicURL: "http://example.test", Plans: &plans}, Logger: discardLogger(), TenantRepository: repository, AccessRepository: repository, RunDetails: hubmaintenance.LimitDetails(details), Clock: func() time.Time { return now }},
			}
			service.ready.Store(true)
			service.registerNativeRoutes(service.echo)
			if err := hubapi.FromFeatureError(service.database.plansService().ConfigurePlans(t.Context(), hostedplans.PlansInput(&hostedplans.HostedConfig{OrganizationID: string(org), Plans: &plans}))); err != nil {
				t.Fatal(err)
			}
			token := "dismiss-token-" + string(org)
			credential := "dismiss-operator-" + string(org)
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: org, ID: credential, Name: "Example operator", Hash: apikey.HashToken(token), Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, KeyScope: "write", ProjectAccess: "selected", Kind: "personal", UserID: user, MembershipID: membership.ID}); err != nil {
					return err
				}
				return w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: org, UserID: user, Email: "owner@example.test", MembershipID: membership.ID, Role: "owner", Active: true, PrincipalID: credential, CreatedAt: now, UpdatedAt: now})
			}); err != nil {
				t.Fatal(err)
			}
			states := hubrecords.NativeTriageStates([]tracker.NativeState{{Name: "Todo", Dispatchable: true, Transitions: []string{"Verified"}}, {Name: "Verified", Terminal: true, Transitions: []string{"Todo"}}})
			for caseIndex, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					project := tracker.ProjectID(fmt.Sprintf("project_%s_%d", org, caseIndex))
					if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						record := projectstore.Record{Core: corestore.Project{OrganizationID: org, ID: project, Name: fmt.Sprintf("Example %d", caseIndex), Slug: fmt.Sprintf("example-%d", caseIndex), Profile: "native", CreatedAt: now}, States: states}
						record.Settings.DuplicateChallenge = false
						if _, err := w.CreateProjectRecord(t.Context(), record); err != nil {
							return err
						}
						if err := w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: org, UserID: user, ProjectID: project, CanWrite: true}); err != nil {
							return err
						}
						return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: credential, ProjectID: project})
					}); err != nil {
						t.Fatal(err)
					}
					call := func(body any, wantStatus int) []byte {
						t.Helper()
						raw, err := json.Marshal(body)
						if err != nil {
							t.Fatal(err)
						}
						req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items", org, project), bytes.NewReader(raw))
						req.Header.Set("Authorization", "Bearer "+token)
						req.Header.Set("Content-Type", "application/json")
						res := httptest.NewRecorder()
						service.echo.ServeHTTP(res, req)
						if res.Code != wantStatus {
							t.Fatalf("status=%d want=%d body=%s", res.Code, wantStatus, res.Body.String())
						}
						return res.Body.Bytes()
					}
					readDetail := func(id tracker.NativeWorkItemID) tracker.NativeIssue {
						t.Helper()
						req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items/%s", org, project, id), nil)
						req.Header.Set("Authorization", "Bearer "+token)
						res := httptest.NewRecorder()
						service.echo.ServeHTTP(res, req)
						if res.Code != http.StatusOK {
							t.Fatalf("read %s status=%d body=%s", id, res.Code, res.Body.String())
						}
						var issue tracker.NativeIssue
						if err := json.Unmarshal(res.Body.Bytes(), &issue); err != nil {
							t.Fatal(err)
						}
						return issue
					}
					candidates := make([]tracker.NativeIssue, 3)
					for i := range candidates {
						raw := call(tracker.CreateIssue{
							Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("seed-%d-%d", caseIndex, i)},
							Title:    fmt.Sprintf("CLI command behavior divergence %d", i+1),
							Body:     fmt.Sprintf("Current detent cli command behavior issue %d", i+1),
							State:    "Verified",
						}, http.StatusOK)
						if err := json.Unmarshal(raw, &candidates[i]); err != nil {
							t.Fatal(err)
						}
					}
					if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
						record, err := w.ProjectRecord(t.Context(), project)
						if err != nil {
							return err
						}
						record.Settings.DuplicateChallenge = true
						_, err = w.UpdateProjectRecord(t.Context(), record)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					projectNativeItemPages(t, service, org)
					request := tracker.CreateIssue{
						Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("file-%d", caseIndex)},
						Title:    "CLI command behavior regression in runner",
						Body:     "Current detent cli command behavior report",
						State:    "Verified",
					}
					challenged := call(request, http.StatusConflict)
					var challenge duplicateChallenge
					if err := json.Unmarshal(challenged, &challenge); err != nil {
						t.Fatal(err)
					}
					if challenge.ChallengeToken == "" || len(challenge.PossibleDuplicates) != 3 {
						t.Fatalf("expected 3 duplicate candidates, got %s", challenged)
					}
					request.ChallengeToken = challenge.ChallengeToken
					request.NotDuplicateOf = tc.notDuplicateOf
					request.RelatedTo = tc.relatedTo
					confirmed := call(request, http.StatusOK)
					var created tracker.NativeIssue
					if err := json.Unmarshal(confirmed, &created); err != nil {
						t.Fatal(err)
					}
					if created.Number != 4 || created.Revision != tc.wantRevision {
						t.Fatalf("created number=%d revision=%d want number=4 revision=%d", created.Number, created.Revision, tc.wantRevision)
					}
					detail := readDetail(created.WorkItemID)
					gotRelated := make([]int, 0, len(detail.Related))
					for _, rel := range detail.Related {
						gotRelated = append(gotRelated, rel.Number)
					}
					slices.Sort(gotRelated)
					wantRelated := slices.Clone(tc.wantRelated)
					slices.Sort(wantRelated)
					if !slices.Equal(gotRelated, wantRelated) {
						t.Fatalf("created related=%v want=%v", gotRelated, wantRelated)
					}
					for _, candidate := range candidates {
						candDetail := readDetail(candidate.WorkItemID)
						wantLinked := slices.Contains(tc.wantRelated, candidate.Number)
						if wantLinked {
							if len(candDetail.Related) != 1 || candDetail.Related[0].ID != created.WorkItemID {
								t.Fatalf("candidate #%d related=%+v want [%s]", candidate.Number, candDetail.Related, created.WorkItemID)
							}
						} else if len(candDetail.Related) != 0 {
							t.Fatalf("candidate #%d unexpectedly linked: %+v", candidate.Number, candDetail.Related)
						}
					}
					replayed := call(request, http.StatusOK)
					if !bytes.Equal(confirmed, replayed) {
						t.Fatalf("replay changed response:\nfirst:  %s\nreplay: %s", confirmed, replayed)
					}
					if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
						items, err := r.WorkItems(t.Context(), project, 0, 10)
						if err != nil {
							return err
						}
						if len(items) != 4 {
							t.Fatalf("replay created duplicate issue: count=%d", len(items))
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
