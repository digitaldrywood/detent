package board_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type boardTestRegistry []hubmaintenance.Tenant

func (r boardTestRegistry) Page(_ context.Context, after string, limit int) ([]hubmaintenance.Tenant, error) {
	var page []hubmaintenance.Tenant
	for _, tenant := range r {
		if tenant.Organization > after && len(page) < limit {
			page = append(page, tenant)
		}
	}
	return page, nil
}

func TestBoardMaintenanceFeatureDrainsDirtyItemsInBoundedBatches(t *testing.T) {
	t.Parallel()
	const batch = 32
	now := time.Date(2026, 11, 16, 6, 0, 0, 0, time.UTC)
	details := hubtest.NewDetails()
	h := hubfixture.OpenDeps(t, hubfixture.Config{
		RunDetails: hubmaintenance.LimitDetails(details),
		Clock:      func() time.Time { return now },
	}, hubdeps.Deps{
		RunMaintenance: func(ctx context.Context, _ *hubmaintenance.Scheduler, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		NewMaintenanceTimer: func(time.Duration) hubdeps.Timer {
			return hubdeps.Timer{Stop: func() {}}
		},
	})
	repository := h.Repository
	counts := map[tracker.OrganizationID]int{hubfixture.Primary: batch + 8, hubfixture.Secondary: 3}
	features := map[tracker.OrganizationID]hubmaintenance.Feature{}
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		for _, feature := range h.Service.ReadModelMaintenanceFeatures() {
			if feature.Name == "board" || feature.Name == "board-dirty" {
				features[org+"/"+tracker.OrganizationID(feature.Name)] = feature
			}
		}
		if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: org, ID: "example", Name: "Example", Profile: "native"}, States: hubfixture.States()})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for index := range counts[org] {
			id := tracker.NativeWorkItemID(fmt.Sprintf("wi_%02d", index))
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: "example", WorkItemID: id, Number: index + 1, Revision: 1}, Title: fmt.Sprintf("Example %d", index), State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "example"}, CreatedAt: now, UpdatedAt: now}
			raw, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			version, err := eventstore.NewContent(details).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: org, ProjectID: "example", WorkItemID: id, RecordID: string(id), Revision: 1}, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
				if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: "example", NativeID: id, Number: int64(index + 1), Title: issue.Title, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID, WorkflowStateName: &issue.State}); err != nil {
					return err
				}
				_, err := w.CreateCollaborationVersion(t.Context(), version)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cards := func(org tracker.OrganizationID) int {
		t.Helper()
		var count int
		if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			rows, err := r.BoardPage(t.Context(), viewstore.BoardSelection{ProjectID: "example", Limit: 200})
			for _, row := range rows {
				if row.OrganizationID != org {
					t.Errorf("cross-tenant card: %+v", row)
				}
			}
			count = len(rows)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return count
	}
	scheduled := h.Service.ReadModelMaintenanceFeatures()
	for i := range scheduled {
		if !strings.HasPrefix(scheduled[i].Name, "board") {
			scheduled[i].Step = func(context.Context, hubmaintenance.Tenant, hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
				return hubmaintenance.Outcome{Items: 1}, nil
			}
		}
	}
	scheduler, err := hubmaintenance.New(boardTestRegistry{{Organization: string(hubfixture.Primary), Generation: 1}, {Organization: string(hubfixture.Secondary), Generation: 1}}, scheduled)
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Tick(t.Context()); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	if first, second := cards(hubfixture.Primary), cards(hubfixture.Secondary); first != batch || second != 3 {
		t.Fatalf("first maintenance tick projected %d and %d dirty cards, want %d and 3", first, second, batch)
	}
	for _, step := range []struct {
		name        string
		org         tracker.OrganizationID
		feature     string
		wantFirst   int
		wantSecond  int
		wantItemMax int
	}{
		{name: "dirty-only lead drains the remaining backlog", org: hubfixture.Primary, feature: "board-dirty", wantFirst: batch + 8, wantSecond: 3, wantItemMax: 8},
		{name: "dirty-only lead never sweeps a settled board", org: hubfixture.Primary, feature: "board-dirty", wantFirst: batch + 8, wantSecond: 3},
		{name: "settled board probes one item per turn", org: hubfixture.Primary, feature: "board", wantFirst: batch + 8, wantSecond: 3, wantItemMax: 1},
	} {
		feature := features[step.org+"/"+tracker.OrganizationID(step.feature)]
		tenant := hubmaintenance.Tenant{Organization: string(step.org), Generation: 1}
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: feature.Bytes}
		outcome, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if outcome.Progress != (step.wantItemMax > 0) || outcome.Items > step.wantItemMax || step.wantItemMax > 0 && outcome.Items < 1 {
			t.Errorf("%s: outcome=%+v, want up to %d items", step.name, outcome, step.wantItemMax)
		}
		if got := cards(hubfixture.Primary); got != step.wantFirst {
			t.Errorf("%s: org_first has %d cards, want %d", step.name, got, step.wantFirst)
		}
		if got := cards(hubfixture.Secondary); got != step.wantSecond {
			t.Errorf("%s: org_second has %d cards, want %d", step.name, got, step.wantSecond)
		}
	}
}
