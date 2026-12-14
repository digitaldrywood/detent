package hubserver

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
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

func TestReportHourlyRollupsAnd90dFastRead(t *testing.T) {
	t.Parallel()
	repo := projectRecordPostgres(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 4, 16, 30, 0, 0, time.UTC)
	org := tracker.OrganizationID("org_hourly_rollup")
	project := tracker.ProjectID("prj_hourly_rollup")
	createdAt := now.Add(-10 * 24 * time.Hour)
	if err := repo.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(ctx, accessstore.Organization{OrganizationID: org, Name: "Hourly Rollup Org", CreatedAt: createdAt}); err != nil {
			return err
		}
		_, err := w.CreateProjectRecord(ctx, projectstore.Record{
			Core:   corestore.Project{OrganizationID: org, ID: project, Name: "Hourly Rollup Project", Profile: "native"},
			States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	horizonTo := now.Truncate(time.Hour).Add(time.Hour)
	horizonFrom := horizonTo.Add(-reportRollupHorizonDays * 24 * time.Hour)
	var hist [reportstore.CycleHistogramBuckets]int
	hist[reportstore.CycleHistogramIndex(1500)] = 2
	rollups := []reportstore.HourlyRollup{
		{
			ProjectID:              project,
			BucketStart:            now.Truncate(time.Hour).Add(-2 * time.Hour),
			FiledCount:             3,
			FiledPeople:            2,
			FiledAgents:            1,
			CompletedCount:         2,
			ChangesLanded:          2,
			WorkedCount:            2,
			ReworkedCount:          1,
			FailedAttempts:         1,
			FailedIssue:            1,
			Tokens:                 5000,
			InputTokens:            4000,
			CachedTokens:           1000,
			CostMicros:             2500000,
			UsageComplete:          true,
			CompletionCostMicros:   2000000,
			CompletionCostComplete: true,
			CycleSecondsSum:        3000,
			CycleSecondsCount:      2,
			CycleHistogram:         hist,
		},
	}
	actors := []reportstore.HourlyActor{
		{ProjectID: project, BucketStart: now.Truncate(time.Hour).Add(-2 * time.Hour), ActorKind: "runner", ActorID: "runner_1", ActorName: "Runner One", CompletedCount: 2},
	}
	if err := repo.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.(reportstore.RollupWriter).ReplaceReportHourlyRollups(ctx, project, horizonFrom, horizonTo, rollups, actors, horizonFrom, horizonTo, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	svc := &Service{config: Config{TenantRepository: repo, Hosted: &hostedplans.HostedConfig{OrganizationID: string(org)}, Clock: func() time.Time { return now }}}
	for _, rangeKey := range []string{"24h", "7d", "30d", "90d"} {
		w, err := reportsWindow(map[string][]string{"range": {rangeKey}}, now)
		if err != nil {
			t.Fatal(err)
		}
		orgRep, err := svc.readOrganizationProductivityPostgres(ctx, hubapi.APICredential{}, []string{string(project)}, w, reportsFilter{})
		if err != nil {
			t.Fatalf("readOrganizationProductivityPostgres(%s): %v", rangeKey, err)
		}
		if orgRep.Current.Filed != 3 || orgRep.Current.Completed != 2 || orgRep.Current.ChangesLanded == nil || *orgRep.Current.ChangesLanded != 2 || orgRep.Current.CycleP50 == nil || *orgRep.Current.CycleP50 <= 0 {
			t.Fatalf("org productivity(%s) unexpected current=%+v", rangeKey, orgRep.Current)
		}
		projRep, err := svc.readPostgresHostedReport(ctx, hubapi.APICredential{}, []string{string(project)}, w, reportsFilter{}, true)
		if err != nil {
			t.Fatalf("readPostgresHostedReport(%s): %v", rangeKey, err)
		}
		if projRep.Analytics.Source != "postgres_typed_hourly_rollups" || projRep.Completion.Done != 2 || projRep.Tokens != 5000 || projRep.Completion.System.P50Seconds <= 0 {
			t.Fatalf("project report(%s) source=%s done=%d tokens=%d p50=%v", rangeKey, projRep.Analytics.Source, projRep.Completion.Done, projRep.Tokens, projRep.Completion.System.P50Seconds)
		}
	}
}

func BenchmarkReportHourlyRollups90d(b *testing.B) {
	ctx, fixture, svc, _, project, now := benchmarkPostgresReportFacts(b)
	horizonTo := now.Truncate(time.Hour).Add(time.Hour)
	horizonFrom := horizonTo.Add(-reportRollupHorizonDays * 24 * time.Hour)
	rollups := make([]reportstore.HourlyRollup, 0, 180*24)
	var hist [reportstore.CycleHistogramBuckets]int
	hist[reportstore.CycleHistogramIndex(1800)] = 1
	for h := 0; h < 180*24; h++ {
		at := horizonFrom.Add(time.Duration(h) * time.Hour)
		rollups = append(rollups, reportstore.HourlyRollup{
			ProjectID:              project,
			BucketStart:            at,
			FiledCount:             1,
			FiledPeople:            1,
			CompletedCount:         1,
			ChangesLanded:          1,
			WorkedCount:            1,
			CostMicros:             100000,
			UsageComplete:          true,
			CompletionCostMicros:   100000,
			CompletionCostComplete: true,
			CycleSecondsSum:        1800,
			CycleSecondsCount:      1,
			CycleHistogram:         hist,
		})
	}
	if err := fixture.repository.WriteTenant(ctx, fixture.organization, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.(reportstore.RollupWriter).ReplaceReportHourlyRollups(ctx, project, horizonFrom, horizonTo, rollups, nil, horizonFrom, horizonTo, now)
		return err
	}); err != nil {
		b.Fatal(err)
	}
	w, err := reportsWindow(map[string][]string{"range": {"90d"}}, now)
	if err != nil {
		b.Fatal(err)
	}
	projects := []string{string(project)}
	b.Run("org_productivity_90d", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.readOrganizationProductivityPostgres(ctx, hubapi.APICredential{}, projects, w, reportsFilter{}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("project_report_90d", func(b *testing.B) {
		for b.Loop() {
			if _, err := svc.readPostgresHostedReport(ctx, hubapi.APICredential{}, projects, w, reportsFilter{}, true); err != nil {
				b.Fatal(err)
			}
		}
	})
	_ = operatortool.AnalyticsWindow{}
}

func TestReportHourlyRollupsFastSlowParity(t *testing.T) {
	t.Parallel()
	f := diagnosticsPostgresFixtures(t)[0]
	ctx := t.Context()
	service := f.hosted.service
	now := service.config.Clock().UTC().Truncate(time.Hour).Add(time.Hour)
	service.config.Clock = func() time.Time { return now }
	org := f.organization
	project := f.hosted.project
	states := append(nativeFixtureStates(), tracker.NativeState{Name: "Cancelled", Terminal: true}, tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Done"}})
	if err := f.repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(ctx, project)
		if err != nil {
			return err
		}
		record.States = states
		_, err = w.UpdateProjectRecord(ctx, record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.admin.ExecContext(ctx, `UPDATE projects SET created_at=$3 WHERE organization_id=$1 AND id=$2`, org, project, now.Add(-36*time.Hour)); err != nil {
		t.Fatal(err)
	}
	content := eventstore.NewContent(f.details)
	productivitySeedRunners(ctx, t, f.repository, org, now)
	human := tracker.Actor{Kind: "human", PrincipalID: "person_one"}
	runner := tracker.Actor{Kind: "runner", PrincipalID: "runner_browser_preview"}
	productivitySeedItem(ctx, t, f.repository, content, org, project, "wi_parity_1", 1, "Reworked done", "Done", "bug", nil, human, now.Add(-20*time.Hour), []productivityTransition{
		{from: "Todo", to: "In Progress", actor: runner, at: now.Add(-19*time.Hour - 30*time.Minute)},
		{from: "In Progress", to: "Rework", actor: runner, at: now.Add(-19 * time.Hour)},
		{from: "Rework", to: "In Progress", actor: runner, at: now.Add(-18*time.Hour - 30*time.Minute)},
		{from: "In Progress", to: "Done", actor: runner, at: now.Add(-18 * time.Hour)},
	})
	productivitySeedLanding(ctx, t, f.repository, content, org, project, "wi_parity_1", now.Add(-18*time.Hour))
	productivitySeedAttempt(ctx, t, f, project, "wi_parity_1", "att_parity_1", "runner_browser_preview", now.Add(-19*time.Hour-30*time.Minute), now.Add(-18*time.Hour))

	productivitySeedItem(ctx, t, f.repository, content, org, project, "wi_parity_2", 2, "Clean done", "Done", "bug", nil, human, now.Add(-6*time.Hour), []productivityTransition{
		{from: "Todo", to: "In Progress", actor: runner, at: now.Add(-5*time.Hour - 45*time.Minute)},
		{from: "In Progress", to: "Done", actor: runner, at: now.Add(-5 * time.Hour)},
	})
	productivitySeedLanding(ctx, t, f.repository, content, org, project, "wi_parity_2", now.Add(-5*time.Hour))
	productivitySeedAttempt(ctx, t, f, project, "wi_parity_2", "att_parity_2", "runner_browser_preview", now.Add(-5*time.Hour-45*time.Minute), now.Add(-5*time.Hour))

	productivitySeedItem(ctx, t, f.repository, content, org, project, "wi_parity_3", 3, "Cancelled item", "Cancelled", "", nil, human, now.Add(-3*time.Hour), []productivityTransition{
		{from: "Todo", to: "Cancelled", actor: human, at: now.Add(-2 * time.Hour)},
	})

	projects := []string{string(project)}
	w24, err := reportsWindow(map[string][]string{"range": {"24h"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	orgSlow, err := service.readOrganizationProductivityPostgres(ctx, hubapi.APICredential{}, projects, w24, reportsFilter{})
	if err != nil {
		t.Fatalf("slow org productivity: %v", err)
	}
	projSlow, err := service.readPostgresHostedReport(ctx, hubapi.APICredential{}, projects, w24, reportsFilter{}, true)
	if err != nil {
		t.Fatalf("slow project report: %v", err)
	}
	if projSlow.Analytics.Source == "postgres_typed_hourly_rollups" {
		t.Fatalf("expected slow path before rollup refresh")
	}

	for i := 0; i < 4; i++ {
		if err := service.RefreshReportHourlyRollupsSlice(ctx, org, project, now.Add(-36*time.Hour), now); err != nil {
			t.Fatalf("RefreshReportHourlyRollupsSlice(%d): %v", i, err)
		}
	}

	orgFast, err := service.readOrganizationProductivityPostgres(ctx, hubapi.APICredential{}, projects, w24, reportsFilter{})
	if err != nil {
		t.Fatalf("fast org productivity: %v", err)
	}
	projFast, err := service.readPostgresHostedReport(ctx, hubapi.APICredential{}, projects, w24, reportsFilter{}, true)
	if err != nil {
		t.Fatalf("fast project report: %v", err)
	}
	if projFast.Analytics.Source != "postgres_typed_hourly_rollups" {
		t.Fatalf("expected fast path source, got %q", projFast.Analytics.Source)
	}
	if orgFast.Current.Filed != orgSlow.Current.Filed || orgFast.Current.Completed != orgSlow.Current.Completed || orgFast.Current.Cancelled != orgSlow.Current.Cancelled {
		t.Fatalf("org counts mismatch fast=%+v slow=%+v", orgFast.Current, orgSlow.Current)
	}
	if orgFast.Current.ChangesLanded == nil || orgSlow.Current.ChangesLanded == nil || *orgFast.Current.ChangesLanded != *orgSlow.Current.ChangesLanded {
		t.Fatalf("org changes_landed mismatch fast=%v slow=%v", orgFast.Current.ChangesLanded, orgSlow.Current.ChangesLanded)
	}
	if projFast.Completion.Done != projSlow.Completion.Done || projFast.Analytics.Quality.ReworkedItems != projSlow.Analytics.Quality.ReworkedItems {
		t.Fatalf("project completion/rework mismatch fast=(done=%d reworked=%d) slow=(done=%d reworked=%d)", projFast.Completion.Done, projFast.Analytics.Quality.ReworkedItems, projSlow.Completion.Done, projSlow.Analytics.Quality.ReworkedItems)
	}
	if projFast.Completion.System.P50Seconds <= 0 || orgFast.Current.CycleP50 == nil || *orgFast.Current.CycleP50 <= 0 {
		t.Fatalf("expected positive cycle p50 fast proj=%v org=%v", projFast.Completion.System.P50Seconds, orgFast.Current.CycleP50)
	}
}

func TestNativeAnalyticsAttemptIntegrityDegrades(t *testing.T) {
	t.Parallel()
	f := diagnosticsPostgresFixtures(t)[0]
	ctx := t.Context()
	service := f.hosted.service
	now := service.config.Clock().UTC().Truncate(time.Hour).Add(time.Hour)
	service.config.Clock = func() time.Time { return now }
	org := f.organization
	project := f.hosted.project
	content := eventstore.NewContent(f.details)
	productivitySeedRunners(ctx, t, f.repository, org, now)
	human := tracker.Actor{Kind: "human", PrincipalID: "person_one"}
	productivitySeedItem(ctx, t, f.repository, content, org, project, "wi_corrupt_1", 1, "Corrupt attempt item", "Done", "bug", nil, human, now.Add(-4*time.Hour), nil)
	productivitySeedAttempt(ctx, t, f, project, "wi_corrupt_1", "att_corrupt_1", "runner_browser_preview", now.Add(-3*time.Hour), now.Add(-2*time.Hour))

	f.details.mu.Lock()
	for key, payload := range f.details.data {
		corrupted := append([]byte(nil), payload...)
		if len(corrupted) > 0 {
			corrupted[0] ^= 0xff
		}
		f.details.data[key] = corrupted
	}
	f.details.mu.Unlock()

	owner, status, err := service.hostedSessionCredential(ctx, auth.Session{Identity: f.owner.identity.Hosted, Email: f.owner.identity.Email}, apikey.HashToken(f.owner.token))
	if err != nil {
		t.Fatalf("owner credential status=%d: %v", status, err)
	}
	scope := hubscope.NativeScope{Organization: org, Project: project, Credential: owner}
	w := operatortool.AnalyticsWindow{From: now.Add(-24 * time.Hour), To: now}
	pop, _, err := service.readNativeAnalyticsAttemptPopulationTenant(ctx, scope, w, "", nil, false)
	if err != nil {
		t.Fatalf("expected graceful degradation on corrupt attempt detail, got err: %v", err)
	}
	if !pop.Partial || len(pop.Items) != 1 || pop.Items[0].ActivityUnavailable != "attempt_detail_unavailable" {
		t.Fatalf("unexpected degraded population: partial=%v items=%+v", pop.Partial, pop.Items)
	}
}
