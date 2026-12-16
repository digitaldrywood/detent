package hubserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemread"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type boardOverlapRepository struct {
	tenantstore.Repository
	tenantstore.SnapshotRepository
	beforePublish func()
}

func (r boardOverlapRepository) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	r.beforePublish()
	return r.Repository.WriteTenant(ctx, org, workload, write)
}

func TestBoardRefreshOverlappingReasonEdit(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	dependent, blocker := f.create(t, "Dependent"), f.create(t, "Blocker")
	edge := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "edge"}, ExpectedRevision: dependent.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(dependent.WorkItemID)+"/dependencies", f.token, edge), http.StatusOK)
	repository := f.service.config.TenantRepository
	drain := func(t *testing.T) {
		t.Helper()
		feature := f.service.boardFeature("board-dirty", hubmaintenance.ByteLimit, true)
		tenant := hubmaintenance.Tenant{Organization: string(f.project.OrganizationID), Generation: 1}
		budget := hubmaintenance.Budget{Items: 32, Bytes: hubmaintenance.ByteLimit}
		outcome, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Items >= budget.Items {
			t.Fatal("dirty board queue did not drain for two linked items")
		}
	}
	publishDuring := func(t *testing.T, id tracker.NativeWorkItemID, edit func()) {
		t.Helper()
		publisher := &Service{config: f.service.config}
		publisher.config.TenantRepository = boardOverlapRepository{Repository: repository, SnapshotRepository: repository.(tenantstore.SnapshotRepository), beforePublish: edit}
		candidate := viewstore.BoardCandidate{ProjectID: f.project.ID, WorkItemID: id}
		err := publisher.refreshBoardRecord(t.Context(), f.project.OrganizationID, candidate, f.service.config.Clock())
		if err != nil && !errors.Is(err, corestore.ErrRevisionConflict) {
			t.Fatal(err)
		}
		drain(t)
	}
	for _, tc := range []struct {
		name, kind string
		id         tracker.NativeWorkItemID
		requeued   bool
		drained    bool
	}{
		{"requeued while dirty", "blocked", dependent.WorkItemID, true, false},
		{"queued while clean", "unblocks", blocker.WorkItemID, false, false},
		{"newer publication already drained", "blocked", dependent.WorkItemID, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := readWorkItem(t, f, tc.id, "")
			reason := issue.BlockedReason
			if tc.kind == "unblocks" {
				reason = issue.UnblocksReason
			}
			edit := func(text string) {
				request := tracker.UpdateDependencyReason{Mutation: tracker.Mutation{IdempotencyKey: tc.name + text}, WorkItemID: tc.id, Kind: tc.kind, Text: text, Basis: reason.CurrentBasis, ExpectedRevision: reason.Revision}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(tc.id)+"/dependency-reasons", f.token, request), http.StatusOK)
				reason.Revision++
			}
			edit("Earlier reason.")
			if !tc.requeued {
				drain(t)
			}
			publishDuring(t, tc.id, func() {
				edit("Updated reason.")
				if tc.drained {
					drain(t)
				}
			})
			err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				board, err := r.BoardItem(t.Context(), f.project.ID, tc.id)
				if err != nil {
					return err
				}
				if board.PageIssue == nil || board.ListIssue == nil {
					t.Fatal("drained board is missing its page or list projection")
				}
				for _, projected := range []*tracker.NativeIssue{board.PageIssue, board.ListIssue} {
					got := projected.BlockedReason
					if tc.kind == "unblocks" {
						got = projected.UnblocksReason
					}
					if got.Text != "Updated reason." || got.Revision != reason.Revision || projected.Revision != issue.Revision {
						t.Fatalf("after drain got reason %q revision %d, issue revision %d; want updated reason revision %d, issue revision %d", got.Text, got.Revision, projected.Revision, reason.Revision, issue.Revision)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("neighbor requeues an already dirty item", func(t *testing.T) {
		source := readWorkItem(t, f, dependent.WorkItemID, "")
		target := readWorkItem(t, f, blocker.WorkItemID, "")
		mark := tracker.UpdateDependencyReason{Mutation: tracker.Mutation{IdempotencyKey: "mark dependent"}, WorkItemID: source.WorkItemID, Kind: "blocked", Text: "Needs the blocker.", Basis: source.BlockedReason.CurrentBasis, ExpectedRevision: source.BlockedReason.Revision}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(source.WorkItemID)+"/dependency-reasons", f.token, mark), http.StatusOK)
		publishDuring(t, source.WorkItemID, func() {
			edit := tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "rename blocker"}, ExpectedRevision: target.Revision, Title: new("Renamed blocker")}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(target.WorkItemID), f.token, edit), http.StatusOK)
			candidate := viewstore.BoardCandidate{ProjectID: f.project.ID, WorkItemID: target.WorkItemID}
			if err := f.service.refreshBoardRecord(t.Context(), f.project.OrganizationID, candidate, f.service.config.Clock()); err != nil {
				t.Fatal(err)
			}
		})
		err := repository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			board, err := r.BoardItem(t.Context(), f.project.ID, source.WorkItemID)
			if err != nil {
				return err
			}
			if board.PageIssue == nil || len(board.PageIssue.Blockers) != 1 || board.PageIssue.Blockers[0].Title != "Renamed blocker" {
				t.Fatal("drained board lost the concurrent blocker rename")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestNativeDependencyReasonCAS(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	dependent, blocker := f.create(t, "Dependent"), f.create(t, "Blocker")
	edge := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: "edge"}, ExpectedRevision: dependent.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(dependent.WorkItemID)+"/dependencies", f.token, edge), http.StatusOK)
	current := readWorkItem(t, f, dependent.WorkItemID, "")
	neighbor := readWorkItem(t, f, blocker.WorkItemID, "")
	if len(current.Blockers) != 1 || current.Blockers[0].Title != "Blocker" || current.Blockers[0].Number != blocker.Number || len(neighbor.Dependents) != 1 || neighbor.Dependents[0].Title != "Dependent" {
		t.Fatalf("dependency summaries: %+v %+v", current.Blockers, neighbor.Dependents)
	}
	path := f.base + "/work-items/" + string(dependent.WorkItemID) + "/dependency-reasons"
	drainTestNativeBoard(t, f.service)
	boardSequence := func() (int64, error) {
		var sequence int64
		err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			head, err := r.(viewstore.BoardReader).BoardSequence(t.Context(), f.project.ID)
			sequence = head.Sequence
			return err
		})
		return sequence, err
	}
	beforeSequence, err := boardSequence()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, basis string
		revision    int64
		want        int
	}{
		{"stale basis", "outdated", 0, http.StatusConflict},
		{"stale revision", current.BlockedReason.CurrentBasis, 1, http.StatusConflict},
		{"current", current.BlockedReason.CurrentBasis, 0, http.StatusOK},
		{"second writer", current.BlockedReason.CurrentBasis, 0, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := tracker.UpdateDependencyReason{Mutation: tracker.Mutation{IdempotencyKey: test.name}, WorkItemID: dependent.WorkItemID, Kind: "blocked", Text: "Waits for the shared foundation.", Basis: test.basis, ExpectedRevision: test.revision}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, request), test.want)
		})
	}
	current = readWorkItemWithoutBoardRefresh(t, f, dependent.WorkItemID, "")
	if current.BlockedReason.Text != "Waits for the shared foundation." || current.Revision != 2 || current.State != dependent.State {
		t.Fatalf("reason changed issue state or revision: %+v", current)
	}
	dirty := []string{}
	rows, err := usagePostgresAdmin(t, f.service).QueryContext(t.Context(), "SELECT work_item_id FROM native_board_dirty WHERE organization_id=$1 AND project_id=$2 ORDER BY work_item_id", f.project.OrganizationID, f.project.ID)
	if err == nil {
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			dirty = append(dirty, id)
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil || !slices.Equal(dirty, []string{string(dependent.WorkItemID)}) {
		t.Fatalf("reason invalidated other items: %v err=%v", dirty, err)
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for i := range 2 {
		wg.Go(func() {
			request := tracker.UpdateDependencyReason{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("concurrent-%d", i)}, WorkItemID: blocker.WorkItemID, Kind: "unblocks", Text: "Enables the dependent feature.", Basis: neighbor.UnblocksReason.CurrentBasis, ExpectedRevision: 0}
			statuses <- performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, request).Code
		})
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[http.StatusOK] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatalf("concurrent writers: %v", counts)
	}
	if afterSequence, err := boardSequence(); err != nil || afterSequence != beforeSequence {
		t.Fatalf("reason write synchronously projected cards: before=%d after=%d err=%v", beforeSequence, afterSequence, err)
	}
	drainTestNativeBoard(t, f.service)
	edge.IdempotencyKey = "remove"
	edge.ExpectedRevision = current.Revision
	edge.Operation = "remove"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(dependent.WorkItemID)+"/dependencies", f.token, edge), http.StatusOK)
	current = readWorkItem(t, f, dependent.WorkItemID, "")
	neighbor = readWorkItem(t, f, blocker.WorkItemID, "")
	if current.BlockedReason.Text != "" || neighbor.UnblocksReason.Text != "" || len(neighbor.Dependents) != 0 || current.BlockedReason.Basis == current.BlockedReason.CurrentBasis {
		t.Fatalf("stale reasons visible after removal: %+v %+v", current.BlockedReason, neighbor.UnblocksReason)
	}
}

func TestDependencyReasonPlainText(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		text string
		want bool
	}{
		{"Waits for the settings foundation.", true}, {"Provides the HTTP v1.2 handlers.", true}, {"Uses ftp://example.test/files.", false}, {strings.Repeat("界", 140), true}, {strings.Repeat("界", 141), false}, {"<script>alert(1)</script>", false}, {"[settings](https://example.test)", false}, {"**Settings**", false}, {"Two\nlines", false}, {"First sentence. Second sentence.", false}, {" trailing ", false},
	} {
		t.Run(fmt.Sprintf("%q", test.text), func(t *testing.T) {
			if got := validDependencyReason(test.text); got != test.want {
				t.Fatalf("valid=%v want %v", got, test.want)
			}
		})
	}
}

func TestNativeDependencyBatchHydratesRelationshipFacts(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	blocker := f.create(t, "Shared foundation")
	dependent := f.create(t, "Dependent feature")
	for start := 3; start <= 5; start += corestore.MaxPageSize {
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			for number := start; number < min(start+corestore.MaxPageSize, 6); number++ {
				if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID,
					NativeID: tracker.NativeWorkItemID(fmt.Sprintf("wi_batch_%d", number)), Number: int64(number), Title: fmt.Sprintf("Dependent feature %d", number),
					WorkflowStateName: new(dependent.State), ActorKind: new(dependent.Actor.Kind), ActorPrincipalID: new(dependent.Actor.PrincipalID)}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for start := 2; start <= 5; start += corestore.MaxPageSize {
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			for number := start; number < min(start+corestore.MaxPageSize, 6); number++ {
				id := dependent.WorkItemID
				if number > 2 {
					id = tracker.NativeWorkItemID(fmt.Sprintf("wi_batch_%d", number))
				}
				for _, relation := range []corestore.Relationship{
					{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: id, RelatedProjectID: f.project.ID, RelatedWorkItemID: blocker.WorkItemID, Type: "dependency"},
					{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: id, RelatedProjectID: f.project.ID, RelatedWorkItemID: blocker.WorkItemID, Type: "related"},
				} {
					if err := w.SetRelationship(t.Context(), relation, "add", f.service.config.Clock()); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	scope := analyticsTestScope(t, f)
	for _, size := range []int{2, 5} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			issues := make([]*tracker.NativeIssue, size)
			issues[0] = &tracker.NativeIssue{NativeReference: blocker.NativeReference}
			issues[1] = &tracker.NativeIssue{NativeReference: dependent.NativeReference}
			for index := 2; index < size; index++ {
				issues[index] = &tracker.NativeIssue{NativeReference: tracker.NativeReference{WorkItemID: tracker.NativeWorkItemID(fmt.Sprintf("wi_batch_%d", index+1)), ProjectID: f.project.ID}}
			}
			if err := f.service.hydrateWorkItemRelationshipFactsPage(t.Context(), scope, issues); err != nil {
				t.Fatal(err)
			}
			if len(issues[0].Dependents) != 4 || !issues[0].DependencyReady || len(issues[0].Blockers) != 0 {
				t.Fatalf("blocker hydration: dependents=%d ready=%v", len(issues[0].Dependents), issues[0].DependencyReady)
			}
			for _, issue := range issues[1:] {
				if len(issue.Blockers) != 1 || issue.Blockers[0].ID != blocker.WorkItemID || issue.Blockers[0].Title != "Shared foundation" || issue.DependencyReady || len(issue.Related) != 1 || issue.Related[0].ID != blocker.WorkItemID {
					t.Fatalf("dependent hydration: %+v", issue)
				}
			}
		})
	}
}

func TestHydrateRelationshipFactsClearsBasisForHiddenCrossProjectDependency(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	org := f.project.OrganizationID
	primary := f.project.ID
	hiddenProject := tracker.ProjectID("prj_hidden_cross")
	deletedProject := tracker.ProjectID("prj_deleted_cross")
	now := f.service.config.Clock().UTC()
	const scopedCredentialID = "credential_scoped_worker"

	sameDependent := f.create(t, "Same-project dependent")
	sameBlocker := f.create(t, "Same-project blocker")
	hiddenDependent := f.create(t, "Hidden cross-project dependent")
	deletedDependent := f.create(t, "Deleted cross-project dependent")

	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateProject(t.Context(), corestore.Project{OrganizationID: org, ID: hiddenProject, Name: "Hidden project", Slug: "hidden-project", Profile: "native"}); err != nil {
			return err
		}
		deletedRecord, err := w.CreateProject(t.Context(), corestore.Project{OrganizationID: org, ID: deletedProject, Name: "Deleted project", Slug: "deleted-project", Profile: "native"})
		if err != nil {
			return err
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: org, ID: scopedCredentialID, Name: "Scoped operator", Hash: "scoped-hash",
			Scope: "operator", NativeOnly: true, CreatedAt: now, UpdatedAt: now, KeyScope: "read", ProjectAccess: "selected", Kind: "service",
		}); err != nil {
			return err
		}
		if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: scopedCredentialID, ProjectID: primary}); err != nil {
			return err
		}
		for _, item := range []corestore.WorkItem{
			{OrganizationID: org, ProjectID: hiddenProject, NativeID: "wi_hidden_blocker", Number: 1, Title: "Hidden blocker", ActorKind: new("human"), ActorPrincipalID: new("principal_other")},
			{OrganizationID: org, ProjectID: deletedProject, NativeID: "wi_deleted_blocker", Number: 1, Title: "Deleted blocker", ActorKind: new("human"), ActorPrincipalID: new("principal_other")},
		} {
			if _, err := w.CreateWorkItem(t.Context(), item); err != nil {
				return err
			}
		}
		for _, edge := range []corestore.Relationship{
			{OrganizationID: org, ProjectID: primary, WorkItemID: sameDependent.WorkItemID, RelatedProjectID: primary, RelatedWorkItemID: sameBlocker.WorkItemID, Type: "dependency"},
			{OrganizationID: org, ProjectID: primary, WorkItemID: hiddenDependent.WorkItemID, RelatedProjectID: hiddenProject, RelatedWorkItemID: "wi_hidden_blocker", Type: "dependency"},
			{OrganizationID: org, ProjectID: primary, WorkItemID: deletedDependent.WorkItemID, RelatedProjectID: deletedProject, RelatedWorkItemID: "wi_deleted_blocker", Type: "dependency"},
		} {
			if err := w.SetRelationship(t.Context(), edge, "add", now); err != nil {
				return err
			}
		}
		deletedRecord.DeletedAt = &now
		if _, err := w.UpdateProject(t.Context(), deletedRecord); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	scopedWorker := hubscope.NativeScope{
		Organization: org,
		Project:      primary,
		Credential:   hubapi.APICredential{ID: scopedCredentialID, Hash: "scoped-hash", Scope: hubapi.APIScopeWorker},
	}
	scopedOperator := hubscope.NativeScope{
		Organization: org,
		Project:      primary,
		Credential:   hubapi.APICredential{ID: scopedCredentialID, Hash: "scoped-hash", Scope: hubapi.APIScopeOperator},
	}
	admin := analyticsTestScope(t, f)

	for _, tc := range []struct {
		name      string
		scope     hubscope.NativeScope
		item      tracker.NativeWorkItemID
		wantBasis string
	}{
		{name: "unauthorized cross-project blocker clears basis for worker", scope: scopedWorker, item: hiddenDependent.WorkItemID, wantBasis: ""},
		{name: "unauthorized cross-project blocker leaves no trace for operator", scope: scopedOperator, item: hiddenDependent.WorkItemID, wantBasis: workitemread.DependencyBasis(nil)},
		{name: "deleted cross-project blocker clears basis", scope: admin, item: deletedDependent.WorkItemID, wantBasis: ""},
		{name: "same-project blocker keeps basis", scope: scopedWorker, item: sameDependent.WorkItemID, wantBasis: workitemread.DependencyBasis([]string{string(sameBlocker.WorkItemID)})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			single := &tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: primary, WorkItemID: tc.item}}
			if err := f.service.hydrateWorkItemRelationshipFacts(t.Context(), tc.scope, single); err != nil {
				t.Fatal(err)
			}
			if single.BlockedReason.CurrentBasis != tc.wantBasis {
				t.Fatalf("single hydration CurrentBasis=%q, want %q", single.BlockedReason.CurrentBasis, tc.wantBasis)
			}
			batch := &tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: primary, WorkItemID: tc.item}}
			if err := f.service.hydrateWorkItemRelationshipFactsPage(t.Context(), tc.scope, []*tracker.NativeIssue{batch}); err != nil {
				t.Fatal(err)
			}
			if batch.BlockedReason.CurrentBasis != tc.wantBasis {
				t.Fatalf("batch hydration CurrentBasis=%q, want %q", batch.BlockedReason.CurrentBasis, tc.wantBasis)
			}
		})
	}
}
