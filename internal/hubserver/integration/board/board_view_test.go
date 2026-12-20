package board_test

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func openPeerHosted(t *testing.T, base *hubfixture.Hosted, org tracker.OrganizationID) *hubfixture.Hosted {
	t.Helper()
	provider := hubfixture.NewHostedProvider()
	cfg := hubfixture.HostedSecurityConfig(provider)
	cfg.Hosted.OrganizationID = string(org)
	cfg.Hosted.WorkOSOrganizationID = "provider_" + string(org)
	cfg.Clock = base.Config.Clock
	cfg.SecretKeys = base.Config.SecretKeys
	cfg.RunDetails = base.Config.RunDetails
	cfg.Logger = base.Config.Logger
	cfg.InitialAdminToken = base.Config.InitialAdminToken
	connection := hubtest.PostgresConfig(t, base.Admin, hubtest.WithClock(cfg.Clock))
	cfg.Postgres = &connection
	cfg.DatabaseBackend = hubserver.DatabasePostgres
	cfg.TenantRepository = base.Repository
	cfg.AccessRepository = base.Repository
	cfg.BillingRepository = base.Repository
	now := base.Now().UTC().Truncate(time.Microsecond)
	deployment, generation := cfg.Hosted.Deployment()
	slug := strings.ReplaceAll(string(org), "_", "-")
	if err := base.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: string(org), Slug: slug, CreatedAt: now}); err != nil {
			return err
		}
		if err := w.AddAccessOrganizationSlug(t.Context(), slug); err != nil {
			return err
		}
		return w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: org, ProviderID: cfg.Hosted.WorkOSOrganizationID, BootstrapSubject: cfg.Hosted.BootstrapSubject, Deployment: deployment, PublicURL: cfg.Hosted.PublicURL, AllocationGeneration: generation})
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.SeedAdmin(t, base.Repository, org, string(cfg.InitialAdminToken), now)
	service, err := hubserver.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return &hubfixture.Hosted{
		Hub:      &hubfixture.Hub{Service: service, Config: cfg, Admin: base.Admin, Repository: base.Repository, Primary: org},
		Provider: provider,
	}
}

func TestBoardViewReadsOpenCardsPerTenant(t *testing.T) {
	t.Parallel()
	details := hubtest.NewDetails()
	first := openHostedForOrg(t, hubfixture.Primary, details)
	second := openPeerHosted(t, first, hubfixture.Secondary)
	hubs := map[tracker.OrganizationID]*hubfixture.Hosted{
		hubfixture.Primary:   first,
		hubfixture.Secondary: second,
	}
	repository := first.Repository
	now := first.Now().UTC().Truncate(time.Microsecond)
	type seeded struct {
		id    tracker.NativeWorkItemID
		state string
		actor string
	}
	cards := []seeded{{"wi_view_0001", "Todo", "example"}, {"wi_view_0002", "In Progress", "other"}, {"wi_view_0003", "Done", "example"}}
	projects := map[tracker.OrganizationID]tracker.ProjectID{}
	admins := map[tracker.OrganizationID]hubfixture.HostedUser{}
	reporters := map[tracker.OrganizationID]hubfixture.HostedUser{}
	owners := map[tracker.OrganizationID]string{}
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		h := hubs[org]
		fixture := hubfixture.NewNative(t, h.Hub, org, "Example")
		projects[org] = fixture.Project.ID
		admin := h.User(t, "admin", "admin", "admin@example.test", "", "")
		h.Grant(t, admin, fixture.Project.ID, true, false)
		admins[org] = admin
		reporter := h.User(t, "reporter", "reporter", "reporter@example.test", "", "")
		h.Grant(t, reporter, fixture.Project.ID, false, false)
		reporters[org] = reporter
		owner := memberPrincipalID(t, h, reporter)
		owners[org] = owner
		for index, card := range cards {
			actor := card.actor
			if actor == "example" {
				actor = owner
			}
			terminal := card.state == "Done"
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: fixture.Project.ID, WorkItemID: card.id, Number: index + 1, Revision: 1}, Title: "Example " + string(org), State: card.state, Terminal: terminal, Actor: tracker.Actor{Kind: "human", PrincipalID: actor}, CreatedAt: now, UpdatedAt: now, LastActivityAt: now}
			if terminal {
				issue.ClosedAt = &now
			}
			payload, err := viewstore.NewContent(details).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: fixture.Project.ID, NativeID: card.id, Number: int64(index + 1), Title: issue.Title, WorkflowStateName: new(card.state), ActorKind: new("human"), ActorPrincipalID: new(actor)})
				if err != nil {
					return err
				}
				row := viewstore.BoardRecord{OrganizationID: org, ProjectID: fixture.Project.ID, WorkItemID: card.id, SourceRevision: item.Revision, Position: viewstore.BoardPosition{State: card.state, Identifier: fmt.Sprintf("Example#%d", index+1), Activity: &now}, Terminal: terminal, ClosedAt: issue.ClosedAt, Dispatchable: !terminal, CreatedAt: now, UpdatedAt: now, Payload: payload, ActorPrincipalID: actor, PageIssue: &issue, ListIssue: &issue, ListBytes: 1024, ProjectedAt: now, ReporterRelations: &viewstore.BoardReporterRelations{DependencyReady: true}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Number: index + 1, Actor: issue.Actor}}
				return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: fixture.Project.ID, WorkItemID: card.id, ExpectedRevision: item.Revision, Current: &row})
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	readBoard := func(t *testing.T, org tracker.OrganizationID, user hubfixture.HostedUser, params url.Values) workBoardResponse {
		t.Helper()
		response := hubs[org].Request(t, user, http.MethodGet, hubfixture.OrganizationBase(org)+"/work-board?"+params.Encode(), nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var view workBoardResponse
		hubfixture.Decode(t, response, &view)
		return view
	}
	for org, project := range projects {
		state := boardview.SavedViewState{View: "board", CompletedWindow: "24h"}
		t.Run(string(org)+"/board", func(t *testing.T) {
			params := boardViewParams(t, state, []tracker.ProjectID{project})
			params.Set("lanes", "all")
			view := readBoard(t, org, admins[org], params)
			var open, closed []tracker.NativeWorkItemID
			for _, card := range view.Cards {
				if card.Issue.OrganizationID != org || card.Issue.ProjectID != project || card.Issue.Title != "Example "+string(org) {
					t.Fatalf("card from another tenant or project: %+v", card.Issue.NativeReference)
				}
				if card.Issue.Terminal {
					closed = append(closed, card.Issue.WorkItemID)
				} else {
					open = append(open, card.Issue.WorkItemID)
				}
			}
			slices.Sort(open)
			if !slices.Equal(open, []tracker.NativeWorkItemID{"wi_view_0001", "wi_view_0002"}) || !slices.Equal(closed, []tracker.NativeWorkItemID{"wi_view_0003"}) {
				t.Fatalf("open=%v closed=%v", open, closed)
			}
			var work *tracker.NativeWorkSummary
			if len(view.Projects) > 0 {
				work = view.Projects[0].Work
			}
			if len(view.Projects) != 1 || work == nil || len(view.Projects[0].Project.States) == 0 || view.Projects[0].Sequence == 0 {
				t.Fatalf("project=%+v", view.Projects)
			}
			lanes := map[string]int{}
			for _, lane := range work.Lanes {
				lanes[lane.State] = lane.Total
			}
			if lanes["Todo"] != 1 || lanes["In Progress"] != 1 || lanes["Done"] != 1 || work.Done != 1 || work.Completed != 0 {
				t.Fatalf("counts=%+v", work)
			}
		})
		t.Run(string(org)+"/reporter", func(t *testing.T) {
			params := boardViewParams(t, state, []tracker.ProjectID{project})
			params.Set("lanes", "all")
			view := readBoard(t, org, reporters[org], params)
			for _, card := range view.Cards {
				if card.Issue.Actor.PrincipalID != owners[org] {
					t.Fatalf("reporter saw another principal's card: %+v", card.Issue.NativeReference)
				}
			}
			if len(view.Cards) != 2 {
				t.Fatalf("reporter cards=%d want 2", len(view.Cards))
			}
		})
		t.Run(string(org)+"/delta", func(t *testing.T) {
			params := boardViewParams(t, state, []tracker.ProjectID{project}, "wi_view_0002", "wi_missing")
			view := readBoard(t, org, admins[org], params)
			if len(view.Cards) != 1 || view.Cards[0].Issue.WorkItemID != "wi_view_0002" || view.Cards[0].Issue.OrganizationID != org || len(view.Lanes) != 0 {
				t.Fatalf("delta=%+v", view.Cards)
			}
		})
	}
	t.Run("lane change shows before projection", func(t *testing.T) {
		find := func(org tracker.OrganizationID, item tracker.NativeWorkItemID, lanes string) (tracker.NativeBoardCard, bool) {
			params := boardViewParams(t, boardview.SavedViewState{View: "board", CompletedWindow: "24h"}, []tracker.ProjectID{projects[org]})
			params.Set("lanes", lanes)
			view := readBoard(t, org, admins[org], params)
			index := slices.IndexFunc(view.Cards, func(card tracker.NativeBoardCard) bool { return card.Issue.WorkItemID == item })
			if index < 0 {
				return tracker.NativeBoardCard{}, false
			}
			return view.Cards[index], true
		}
		for _, move := range []struct {
			item          tracker.NativeWorkItemID
			from, to      string
			terminal      bool
			openBefore    bool
			openAfterward bool
		}{
			{item: "wi_view_0002", from: "In Progress", to: "Done", terminal: true, openBefore: true},
			{item: "wi_view_0003", from: "Done", to: "Todo", openAfterward: true},
		} {
			if err := repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				item, err := w.WorkItem(t.Context(), projects[hubfixture.Primary], move.item)
				if err != nil {
					return err
				}
				item.WorkflowStateName = new(move.to)
				_, err = w.UpdateWorkItem(t.Context(), item)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			params := boardViewParams(t, boardview.SavedViewState{View: "board", CompletedWindow: "24h"}, []tracker.ProjectID{projects[hubfixture.Primary]}, move.item)
			view := readBoard(t, hubfixture.Primary, admins[hubfixture.Primary], params)
			if len(view.Cards) != 1 || view.Cards[0].Issue.State != move.to || view.Cards[0].Issue.Terminal != move.terminal {
				t.Fatalf("%s item read=%+v want %s terminal=%t", move.item, view.Cards, move.to, move.terminal)
			}
			if _, open := find(hubfixture.Primary, move.item, "open"); open != move.openAfterward {
				t.Fatalf("%s on the open board=%t after moving to %s", move.item, open, move.to)
			}
			if card, open := find(hubfixture.Primary, move.item, "all"); open && card.Issue.State != move.to {
				t.Fatalf("%s shown in %s after moving to %s", move.item, card.Issue.State, move.to)
			}
			other, open := find(hubfixture.Secondary, move.item, "all")
			if !open || other.Issue.State != move.from {
				t.Fatalf("other tenant's %s=%+v open=%t want %s", move.item, other.Issue.NativeReference, open, move.from)
			}
			if _, open := find(hubfixture.Secondary, move.item, "open"); open != move.openBefore {
				t.Fatalf("other tenant's %s on the open board=%t", move.item, open)
			}
		}
	})
	org := hubfixture.Primary
	if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
		item, err := w.WorkItem(t.Context(), projects[org], "wi_view_0001")
		if err != nil {
			return err
		}
		return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: projects[org], WorkItemID: "wi_view_0001", ExpectedRevision: item.Revision})
	}); err != nil {
		t.Fatal(err)
	}
	for _, card := range readBoard(t, org, admins[org], boardViewParams(t, boardview.SavedViewState{View: "board", CompletedWindow: "24h"}, []tracker.ProjectID{projects[org]})).Cards {
		if card.Issue.WorkItemID == "wi_view_0001" {
			t.Fatal("removed board item is still on the board")
		}
	}
	secondView := readBoard(t, hubfixture.Secondary, admins[hubfixture.Secondary], boardViewParams(t, boardview.SavedViewState{View: "board", CompletedWindow: "24h"}, []tracker.ProjectID{projects[hubfixture.Secondary]}))
	if !slices.ContainsFunc(secondView.Cards, func(card tracker.NativeBoardCard) bool { return card.Issue.WorkItemID == "wi_view_0001" }) {
		t.Fatal("removing one tenant's card removed the other tenant's card with the same id")
	}
}
