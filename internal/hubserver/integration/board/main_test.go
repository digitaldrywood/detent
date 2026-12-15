package board_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }

type guardedDetails struct {
	*hubtest.Details
	mu         sync.Mutex
	beforeRead func(context.Context) error
}

func newGuardedDetails() *guardedDetails {
	return &guardedDetails{Details: hubtest.NewDetails()}
}

func (d *guardedDetails) setBeforeRead(fn func(context.Context) error) {
	d.mu.Lock()
	d.beforeRead = fn
	d.mu.Unlock()
}

func (d *guardedDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	d.mu.Lock()
	fn := d.beforeRead
	d.mu.Unlock()
	if fn != nil {
		if err := fn(ctx); err != nil {
			return nil, err
		}
	}
	return d.Details.ReadDetail(ctx, organization, ref)
}

type boardSeedCard struct {
	id       tracker.NativeWorkItemID
	number   int
	state    string
	blockers []tracker.NativeDependency
}

func seedBoardCards(t *testing.T, h *hubfixture.Hub, org tracker.OrganizationID, project tracker.ProjectID, cards ...boardSeedCard) {
	t.Helper()
	now := h.Now().UTC().Truncate(time.Microsecond)
	if err := h.Repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
		record, err := w.Project(t.Context(), project)
		if err != nil {
			return err
		}
		for _, card := range cards {
			terminal := card.state == "Done"
			stored, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: project, NativeID: card.id, Number: int64(card.number), Title: "Example item", WorkflowStateName: new(card.state), ActorKind: new("human"), ActorPrincipalID: new("owner")})
			if err != nil {
				return err
			}
			ids := make([]tracker.NativeWorkItemID, len(card.blockers))
			for i, blocker := range card.blockers {
				ids[i] = blocker.ID
			}
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: project, WorkItemID: card.id, Number: card.number, Revision: 1, Profile: "native"}, Title: "Example item", State: card.state, Terminal: terminal,
				Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: now, UpdatedAt: now, LastActivityAt: now, Dependencies: ids, Blockers: slices.Clone(card.blockers), DependencyReady: len(card.blockers) == 0}
			if terminal {
				issue.ClosedAt = &now
			}
			payload, err := viewstore.NewContent(h.Config.RunDetails).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
			if err != nil {
				return err
			}
			row := viewstore.BoardRecord{OrganizationID: org, ProjectID: project, WorkItemID: card.id, SourceRevision: stored.Revision, SourceEventSequence: stored.EventSequence, SourceProjectRevision: record.ContentSettingsRevision,
				Position: viewstore.BoardPosition{State: card.state, Identifier: fmt.Sprintf("%s#%d", project, card.number), Activity: &now}, Terminal: terminal, ClosedAt: issue.ClosedAt, Dispatchable: !terminal, ActorPrincipalID: "owner", CreatedAt: now, UpdatedAt: now,
				Payload: payload, PageIssue: &issue, ListIssue: &issue, ListBytes: 4096, ProjectedAt: now,
				ReporterRelations: &viewstore.BoardReporterRelations{ReporterStatus: "reported", Dependencies: slices.Clone(ids), Blockers: slices.Clone(card.blockers), DependencyReady: issue.DependencyReady},
				Display:           viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Number: card.number, Actor: issue.Actor}}
			if err := w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: project, WorkItemID: card.id, ExpectedRevision: stored.Revision, ExpectedEventSequence: stored.EventSequence, ExpectedProjectRevision: record.ContentSettingsRevision, Current: &row}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func publishItemPage(ctx context.Context, admin *sql.DB, w tenantstore.Writer, issue tracker.NativeIssue) error {
	candidate := viewstore.PageCandidate{OrganizationID: issue.OrganizationID, ProjectID: issue.ProjectID, WorkItemID: issue.WorkItemID, Kind: "item"}
	if err := admin.QueryRowContext(ctx, "SELECT record_id,generation,source_at FROM native_work_item_page_dirty WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND kind='item'", issue.OrganizationID, issue.ProjectID, issue.WorkItemID).Scan(&candidate.RecordID, &candidate.Generation, &candidate.SourceAt); err != nil {
		return err
	}
	return w.(viewstore.WorkItemPageWriter).PublishWorkItemPage(ctx, candidate, &viewstore.ItemPageRecord{Value: issue, Generation: candidate.Generation, SourceAt: candidate.SourceAt, ProjectedAt: issue.UpdatedAt}, nil)
}

func openHostedForOrg(t *testing.T, org tracker.OrganizationID, details attachment.DetailStore) *hubfixture.Hosted {
	t.Helper()
	cfg := hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider())
	cfg.Hosted.OrganizationID = string(org)
	cfg.Hosted.WorkOSOrganizationID = "provider_" + string(org)
	cfg.RunDetails = details
	return hubfixture.OpenHosted(t, hubfixture.WithoutBackgroundMaintenance(cfg))
}

func memberPrincipalID(t *testing.T, h *hubfixture.Hosted, user hubfixture.HostedUser) string {
	t.Helper()
	var principal string
	if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		member, err := r.AccessMember(t.Context(), user.Identity.Subject)
		if err != nil {
			return err
		}
		principal = member.PrincipalID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return principal
}

type workBoardResponse struct {
	Projects []boardview.Project       `json:"projects"`
	Lanes    []json.RawMessage         `json:"lanes"`
	Cards    []tracker.NativeBoardCard `json:"cards"`
}

func boardViewParams(t *testing.T, state boardview.SavedViewState, projects []tracker.ProjectID, items ...tracker.NativeWorkItemID) url.Values {
	t.Helper()
	if state.Tab == "" {
		state.Tab = "all"
	}
	if state.Sort == "" {
		state.Sort = "default"
	}
	if state.CompletedWindow == "" {
		state.CompletedWindow = "24h"
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	params := url.Values{"state": {string(raw)}}
	for _, id := range projects {
		params.Add("project", string(id))
	}
	for _, id := range items {
		params.Add("item", string(id))
	}
	return params
}
