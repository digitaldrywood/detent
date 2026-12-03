package hubserver

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestReportShippedRollupsAndIsolation(t *testing.T) {
	t.Parallel()
	repo := projectRecordPostgres(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)
	objects := &memoryRunDetails{}
	content := eventstore.NewContent(objects)
	doneState := "Done"

	seedOrg := func(org tracker.OrganizationID, projects []tracker.ProjectID) {
		if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateAccessOrganization(ctx, accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: now.Add(-48 * time.Hour)}); err != nil {
				return err
			}
			for _, project := range projects {
				if _, err := w.CreateProjectRecord(ctx, projectstore.Record{
					Core:   corestore.Project{OrganizationID: org, ID: project, Name: string(project), Profile: "native"},
					States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: doneState, Terminal: true}},
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	orgA := tracker.OrganizationID("org_shipped_a")
	orgB := tracker.OrganizationID("org_shipped_b")
	prjA1, prjA2 := tracker.ProjectID("prj_a1"), tracker.ProjectID("prj_a2")
	prjB1 := tracker.ProjectID("prj_b1")
	seedOrg(orgA, []tracker.ProjectID{prjA1, prjA2})
	seedOrg(orgB, []tracker.ProjectID{prjB1})

	if err := repo.WriteTenant(ctx, orgA, corestore.Serving, func(w tenantstore.Writer) error {
		for idx, id := range []tracker.NativeWorkItemID{"wi_manual", "wi_30m", "wi_2h", "wi_10h", "wi_25h"} {
			if _, err := w.CreateWorkItem(ctx, corestore.WorkItem{
				OrganizationID: orgA, ProjectID: prjA1, NativeID: id, Number: int64(idx + 1),
				Title: string(id), WorkflowStateName: &doneState, CreatedAt: now.Add(-30 * time.Hour),
			}); err != nil {
				return err
			}
		}
		_, err := w.CreateWorkItem(ctx, corestore.WorkItem{
			OrganizationID: orgA, ProjectID: prjA2, NativeID: "wi_a2_1", Number: 1,
			Title: "a2", WorkflowStateName: &doneState, CreatedAt: now.Add(-2 * time.Hour),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.WriteTenant(ctx, orgB, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateWorkItem(ctx, corestore.WorkItem{
			OrganizationID: orgB, ProjectID: prjB1, NativeID: "wi_b1", Number: 1,
			Title: "b1", WorkflowStateName: &doneState, CreatedAt: now.Add(-time.Hour),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	productivitySeedLanding(ctx, t, repo, content, orgA, prjA1, "wi_30m", now.Add(-30*time.Minute))
	productivitySeedLanding(ctx, t, repo, content, orgA, prjA1, "wi_2h", now.Add(-2*time.Hour))
	productivitySeedLanding(ctx, t, repo, content, orgA, prjA1, "wi_10h", now.Add(-10*time.Hour))
	productivitySeedLanding(ctx, t, repo, content, orgA, prjA1, "wi_25h", now.Add(-25*time.Hour))
	productivitySeedLanding(ctx, t, repo, content, orgA, prjA2, "wi_a2_1", now.Add(-20*time.Minute))
	productivitySeedLanding(ctx, t, repo, content, orgB, prjB1, "wi_b1", now.Add(-10*time.Minute))

	svcA := &Service{config: Config{TenantRepository: repo, Hosted: &hostedplans.HostedConfig{OrganizationID: string(orgA)}, Clock: func() time.Time { return now }}}
	svcB := &Service{config: Config{TenantRepository: repo, Hosted: &hostedplans.HostedConfig{OrganizationID: string(orgB)}, Clock: func() time.Time { return now }}}

	if count, err := svcA.RefreshReportShippedForTenant(ctx, orgA, now); err != nil || count != 2 {
		t.Fatalf("refresh orgA count=%d err=%v", count, err)
	}
	if count, err := svcB.RefreshReportShippedForTenant(ctx, orgB, now); err != nil || count != 1 {
		t.Fatalf("refresh orgB count=%d err=%v", count, err)
	}

	respA, err := svcA.readReportShippedPostgres(ctx, orgA, []string{string(prjA1), string(prjA2)})
	if err != nil {
		t.Fatalf("readReportShippedPostgres(orgA): %v", err)
	}
	if respA.RefreshedAt == nil || !respA.RefreshedAt.Equal(now) {
		t.Fatalf("orgA refreshed_at=%v want=%v", respA.RefreshedAt, now)
	}
	if respA.Totals.Shipped1h != 2 || respA.Totals.Shipped4h != 3 || respA.Totals.Shipped24h != 4 {
		t.Fatalf("orgA totals=%+v want={2,3,4}", respA.Totals)
	}
	if len(respA.Projects) != 2 || respA.Projects[0].Shipped1h != 1 || respA.Projects[0].Shipped4h != 2 || respA.Projects[0].Shipped24h != 3 {
		t.Fatalf("orgA projects=%+v", respA.Projects)
	}

	respB, err := svcB.readReportShippedPostgres(ctx, orgB, []string{string(prjB1)})
	if err != nil {
		t.Fatalf("readReportShippedPostgres(orgB): %v", err)
	}
	if respB.Totals.Shipped1h != 1 || respB.Totals.Shipped4h != 1 || respB.Totals.Shipped24h != 1 {
		t.Fatalf("orgB totals=%+v want={1,1,1}", respB.Totals)
	}
}

func BenchmarkReportShippedRollups(b *testing.B) {
	ctx, fixture, svc, _, project, now := benchmarkPostgresReportFacts(b)
	if _, err := svc.RefreshReportShippedForTenant(ctx, fixture.organization, now); err != nil {
		b.Fatal(err)
	}
	projects := []string{string(project)}
	b.ResetTimer()
	for b.Loop() {
		if _, err := svc.readReportShippedPostgres(ctx, fixture.organization, projects); err != nil {
			b.Fatal(err)
		}
	}
}
