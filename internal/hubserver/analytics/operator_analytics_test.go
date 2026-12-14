package analytics

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func TestHostedAnalyticsReads(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	states := []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: "In Progress", Dispatchable: true}, {Name: "Done", Terminal: true}}
	f := newAnalyticsTestFixture(t, now, nil, states)
	otherProject := hubtest.Project(t, f.repo, f.org, hubtest.ProjectOptions{ID: "prj_other", Name: "foreign-project-sentinel", States: states})
	scope := f.scope()
	issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "analytics-residence", 1, "lane residence", testContractBody, "Todo", now.Add(-6*time.Minute))
	hubtest.TransitionAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "In Progress", now.Add(-2*time.Minute))

	call := func(ctx context.Context, svc *Service, name string, args map[string]any) (json.RawMessage, error) {
		t.Helper()
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.ExecuteRead(ctx, operatortool.Call{Name: name, Arguments: rawArgs})
		if err != nil {
			return nil, err
		}
		return res.Content, nil
	}

	for _, grant := range []string{"native", "github", "both"} {
		var projects []tracker.ProjectID
		if grant != "github" {
			projects = append(projects, f.project.ID)
		}
		if grant != "native" {
			projects = append(projects, otherProject.ID)
		}
		seeded := hubtest.Credential(t, f.repo, f.org, hubtest.CredentialOptions{Now: now, Scope: "operator", Projects: projects})
		cred := hubapi.APICredential{ID: seeded.ID, Hash: seeded.Hash, Scope: "operator"}
		allowed := func(projectID string) bool {
			return slices.Contains(projects, tracker.ProjectID(projectID))
		}
		userCtx := f.operatorContext(t.Context(), cred, allowed)

		for _, name := range []string{operatortool.AnalyticsDashboard, operatortool.TimeSeries, operatortool.Reports} {
			t.Run(grant+"/"+name, func(t *testing.T) {
				raw, err := call(userCtx, f.service, name, map[string]any{})
				if err != nil || len(raw) == 0 {
					t.Fatalf("read %s err=%v", raw, err)
				}
				var report NativeAnalyticsReport
				if err := json.Unmarshal(raw, &report); err != nil {
					t.Fatal(err)
				}
				if report.Requests != nil || report.RouteLatency != nil {
					t.Fatalf("member received tenant-wide traffic: %s", raw)
				}
				want := 1
				if grant != "github" && name == operatortool.Reports {
					for _, filter := range []struct {
						kind string
						want int
					}{{"bug", 1}, {"change_request", 0}} {
						filteredRaw, err := call(userCtx, f.service, name, map[string]any{"projects": []string{string(f.project.ID)}, "types": []string{filter.kind}})
						var filtered NativeAnalyticsReport
						if err != nil || json.Unmarshal(filteredRaw, &filtered) != nil || len(filtered.Projects) != 1 {
							t.Fatalf("filtered aggregate=%s error=%v", filteredRaw, err)
						}
						project := filtered.Projects[0]
						if project.Quality.WorkedItems != filter.want || len(project.LaneResidence.Issues.Items) != filter.want || project.LaneResidence.SystemTotal.Seconds != float64(filter.want*360) {
							t.Fatalf("%s cohort %s=%s", name, filter.kind, filteredRaw)
						}
					}
				}
				if grant == "both" {
					want = 2
				}
				if !strings.Contains(string(raw), `"failure_signatures":`) || len(report.Projects) != want || report.ObservedAt.IsZero() || report.OrganizationID != string(f.org) {
					t.Fatalf("population %s", raw)
				}
				if grant == "native" && strings.Contains(string(raw), "prj_other") || grant == "github" && strings.Contains(string(raw), string(f.project.ID)) {
					t.Fatalf("cross-project data %s", raw)
				}
				for _, project := range report.Projects {
					if project.ProjectID != string(f.project.ID) {
						continue
					}
					if project.Quality.WorkedItems != 1 || project.Quality.ReworkedItems != 0 || project.Quality.ReworkPercent == nil || *project.Quality.ReworkPercent != 0 || project.Quality.EscapePercent != nil {
						t.Fatalf("MCP quality scope and null denominator %s", raw)
					}
					if project.LaneResidence.SystemTotal.Seconds != 360 || project.QueueTime.Seconds != 240 || len(project.LaneResidence.Issues.Items) != 1 || len(project.LaneResidence.Aging.Items) != 1 {
						t.Fatalf("MCP residence %s", raw)
					}
					var queueSeconds float64
					for _, bucket := range project.Digest {
						queueSeconds += bucket.QueueSeconds
					}
					if queueSeconds != 240 {
						t.Fatalf("MCP queue buckets %s", raw)
					}
				}
				if grant == "both" {
					for offset := range 2 {
						pageRaw, err := call(userCtx, f.service, name, map[string]any{"limit": 1, "offset": offset})
						var page NativeAnalyticsReport
						if err != nil || json.Unmarshal(pageRaw, &page) != nil || len(page.Projects) != 1 || (page.NextOffset != nil) != (offset == 0) {
							t.Fatalf("native project page %d: %s error=%v", offset, pageRaw, err)
						}
					}
				}
				stdio := analyticsStdioCall(t, operatortool.BindConnection(userCtx, "analytics-"+grant+"-"+name, "analytics-test"), testMCPExecutor{svc: f.service}, name)
				if string(stdio) != string(raw) {
					t.Fatalf("stdio/direct divergence:\n%s\n%s", stdio, raw)
				}
				if name == operatortool.TimeSeries && grant != "github" {
					for _, interval := range []struct {
						from, to     time.Time
						queueSeconds float64
					}{
						{now.Add(-6 * time.Minute), now.Add(-3 * time.Minute), 180},
						{now.Add(-49 * time.Hour), now.Add(-48 * time.Hour), 0},
					} {
						history, err := call(userCtx, f.service, name, map[string]any{"project_id": f.project.ID, "from": interval.from.Format(time.RFC3339Nano), "to": interval.to.Format(time.RFC3339Nano), "bucket": "1m"})
						var report NativeAnalyticsReport
						if err != nil || json.Unmarshal(history, &report) != nil || len(report.Projects) != 1 {
							t.Fatalf("historical read failed: %s, %v", history, err)
						}
						var queueSeconds float64
						for _, bucket := range report.Projects[0].Digest {
							if bucket.From.Before(interval.from) || bucket.To.After(interval.to) {
								t.Fatalf("bucket outside requested interval: %+v", bucket)
							}
							queueSeconds += bucket.QueueSeconds
						}
						if queueSeconds != interval.queueSeconds || !report.Window.From.Equal(interval.from) || !report.Window.To.Equal(interval.to) {
							t.Fatalf("historical queue read: %s", history)
						}
					}
				}
				for _, args := range []map[string]any{{"from": now.Add(-time.Hour).Format(time.RFC3339Nano), "to": now.Add(time.Hour).Format(time.RFC3339Nano)}, {"from": now.Add(-91 * 24 * time.Hour).Format(time.RFC3339Nano), "to": now.Format(time.RFC3339Nano)}, {"from": now.Add(-time.Hour).Format(time.RFC3339Nano), "to": now.Add(-2 * time.Hour).Format(time.RFC3339Nano)}, {"limit": 201}, {"window": "25h"}, {"from": "bad"}, {"bucket": "1ns"}} {
					if raw, err := call(userCtx, f.service, name, args); err == nil || len(raw) != 0 {
						t.Fatalf("invalid window accepted: %s", raw)
					}
				}
				selected := string(f.project.ID)
				if grant == "github" {
					selected = "prj_other"
				}
				if raw, err := call(userCtx, f.service, name, map[string]any{"project_id": selected, "limit": 1}); err != nil || len(raw) == 0 {
					t.Fatalf("selected %s err=%v", raw, err)
				}
			})
		}
		revokedCtx := f.operatorContext(t.Context(), cred, func(string) bool { return false })
		for _, name := range []string{operatortool.AnalyticsDashboard, operatortool.TimeSeries, operatortool.Reports} {
			if raw, err := call(revokedCtx, f.service, name, map[string]any{"project_id": string(f.project.ID)}); !errors.Is(err, operatortool.ErrAccessDenied) || len(raw) > 0 {
				t.Fatalf("revoked grant %s err=%v", raw, err)
			}
		}
	}

	adminSvc := f.buildService(f.repo, f.keys)
	var metricsVisible bool
	adminSvc.deps.AdminRequestMetrics = func(context.Context) (requestmetrics.Report, bool, error) {
		return requestmetrics.Report{Callers: []requestmetrics.Top{{Caller: "runner_report", Latency: requestmetrics.Latency{Count: 1}}}}, metricsVisible, nil
	}
	adminSvc.deps.AdminRouteLatency = func(context.Context, time.Time, time.Time, time.Duration) (requestmetrics.History, bool, error) {
		return requestmetrics.History{Buckets: []requestmetrics.Bucket{{Route: "GET /items/:item", StatusClass: "2xx", Latency: requestmetrics.Latency{Count: 1, P95: 10}}}}, metricsVisible, nil
	}
	adminCtx := f.operatorContext(t.Context(), f.credential, func(string) bool { return true })
	raw, err := call(adminCtx, adminSvc, operatortool.Reports, map[string]any{})
	var report NativeAnalyticsReport
	if err != nil || json.Unmarshal(raw, &report) != nil || report.Requests != nil || report.RouteLatency != nil {
		t.Fatalf("non-visible traffic leaked: %s err=%v", raw, err)
	}
	metricsVisible = true
	raw, err = call(adminCtx, adminSvc, operatortool.Reports, map[string]any{})
	report = NativeAnalyticsReport{}
	if err != nil || json.Unmarshal(raw, &report) != nil || report.Requests == nil || report.RouteLatency != nil {
		t.Fatalf("reports traffic attachment: %s err=%v", raw, err)
	}
	raw, err = call(adminCtx, adminSvc, operatortool.TimeSeries, map[string]any{"window": "2h", "bucket": "1h"})
	report = NativeAnalyticsReport{}
	if err != nil || json.Unmarshal(raw, &report) != nil || report.RouteLatency == nil || report.Requests != nil {
		t.Fatalf("time series route latency attachment: %s err=%v", raw, err)
	}

	t.Run("analytics reads beside a held writer", func(t *testing.T) {
		guarded := hubtest.RepositoryOn(t, f.db, hubtest.WithMaxConnections(4), hubtest.WithPoolConfig(func(cfg *pgxpool.Config) {
			cfg.ConnConfig.Tracer = analyticsReadPoolTrace{}
		}))
		guardedSvc := f.buildService(guarded, f.keys)
		seeded := hubtest.Credential(t, guarded, f.org, hubtest.CredentialOptions{Now: now, Scope: "operator", Projects: []tracker.ProjectID{f.project.ID}})
		cred := hubapi.APICredential{ID: seeded.ID, Hash: seeded.Hash, Scope: "operator"}
		authorityContext := f.operatorContext(t.Context(), cred, func(string) bool { return true })
		for _, read := range []struct {
			name   string
			revoke bool
		}{
			{"analytics", false},
			{"analytics revoked grants", true},
		} {
			t.Run(read.name, func(t *testing.T) {
				if read.revoke {
					if err := guarded.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
						return w.DeleteAccessTokenGrant(t.Context(), cred.ID, scope.Project)
					}); err != nil {
						t.Fatal(err)
					}
				}
				want, err := guardedSvc.ReadReport(authorityContext, cred, operatortool.AnalyticsRequest{ProjectID: string(f.project.ID), Limit: 1}, report.Window)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(testenv.WaitContext(t, authorityContext))
				defer cancel()
				writer, err := f.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, "UPDATE projects SET name=name WHERE organization_id=$1 AND id=$2", scope.Organization, scope.Project); err != nil {
					t.Fatal(err)
				}
				connection := operatortool.CurrentConnection(ctx)
				resolve := connection.Resolve
				connection.Resolve = func(ctx context.Context) (operatortool.Authority, error) {
					if held := guarded.Stats().AcquiredConns(); held != 0 {
						return operatortool.Authority{}, fmt.Errorf("analytics authority retained %d PostgreSQL connections", held)
					}
					authority, err := resolve(ctx)
					if err != nil {
						return authority, err
					}
					check := authority.Check
					authority.Check = func(ctx context.Context, requirement operatortool.Requirement) error {
						if held := guarded.Stats().AcquiredConns(); held != 0 {
							return fmt.Errorf("analytics authorization retained %d PostgreSQL connections", held)
						}
						return check(ctx, requirement)
					}
					return authority, nil
				}
				ctx = operatortool.WithConnection(ctx, connection)
				guard := &analyticsReadAcquireGuard{cancel: cancel}
				ctx = context.WithValue(ctx, analyticsReadAcquireKey{}, guard)
				got, err := guardedSvc.ReadReport(ctx, cred, operatortool.AnalyticsRequest{ProjectID: string(f.project.ID), Limit: 1}, report.Window)
				if guard.nested.Load() {
					t.Fatal("analytics read requested another reader while holding the only connection")
				}
				if err != nil {
					t.Fatalf("read beside held writer: %v", err)
				}
				wantProjects := 1
				if read.revoke {
					wantProjects = 0
				}
				if len(got.Projects) != wantProjects {
					t.Fatalf("authorized projects = %d, want %d", len(got.Projects), wantProjects)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("response changed beside held writer:\ngot: %+v\nwant: %+v", got, want)
				}
			})
		}
	})
}

func TestHostedAnalyticsReaderSnapshotHoldsPopulation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 6, 14, 0, 0, 0, time.UTC)
	f := newAnalyticsTestFixture(t, now, nil, nil)
	scope := f.scope()
	hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "first", 1, "first", testContractBody, "Todo", now)
	hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "second", 2, "second", testContractBody, "Todo", now)
	window := operatortool.AnalyticsWindow{From: now.Add(-time.Hour), To: now.Add(time.Hour), Bucket: time.Hour}
	if err := f.repo.ReadTenantSnapshot(t.Context(), scope.Organization, corestore.Background, func(reader tenantstore.Reader) error {
		principal, err := f.service.SnapshotPrincipal(t.Context(), reader, scope)
		if err != nil {
			return err
		}
		read := func() (int, error) {
			page, err := reader.(eventstore.AnalyticsResidenceReader).ReadAnalyticsResidencePage(t.Context(), eventstore.AnalyticsResidenceQuery{ProjectID: scope.Project, Principal: principal, From: window.From, To: window.To, Limit: 10})
			return len(page.Issues), err
		}
		if got, err := read(); err != nil || got != 2 {
			t.Fatalf("initial analytics population = %d, want 2: %v", got, err)
		}
		hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "third", 3, "third", testContractBody, "Todo", now)
		if got, err := read(); err != nil || got != 2 {
			t.Fatalf("held analytics snapshot after write = %d, want 2: %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report, err := f.service.ReadTenant(t.Context(), scope, operatortool.AnalyticsRequest{Limit: 10}, window)
	if err != nil || report.LaneResidence.IssuesObserved != 3 {
		t.Fatalf("committed population = %d, want 3: %v", report.LaneResidence.IssuesObserved, err)
	}
}

func TestNativeAnalyticsUnavailableServices(t *testing.T) {
	t.Parallel()
	identity := operatortool.Identity{PrincipalID: "test", OrganizationID: "org_test", CredentialID: "test"}
	ctx := operatortool.WithConnection(t.Context(), operatortool.Connection{Identity: identity, Resolve: func(context.Context) (operatortool.Authority, error) {
		return operatortool.Authority{Identity: identity, Check: func(context.Context, operatortool.Requirement) error { return nil }}, nil
	}})
	ctx = context.WithValue(ctx, testOperatorResolverKey{}, func(context.Context) (hubapi.APICredential, error) { return hubapi.APICredential{}, nil })
	for _, orgID := range []string{"", "org_test"} {
		svc := New(Deps{
			Clock:            time.Now,
			OrganizationID:   orgID,
			Available:        func() bool { return false },
			UnavailableError: errTestOperatorUnavailable,
			CurrentOperator:  testCurrentOperator,
			OperatorResult:   testOperatorResult,
		})
		for _, name := range []string{operatortool.AnalyticsDashboard, operatortool.TimeSeries, operatortool.Reports} {
			_, err := svc.ExecuteRead(ctx, operatortool.Call{Name: name, Arguments: []byte(`{}`)})
			if !errors.Is(err, errTestOperatorUnavailable) {
				t.Fatalf("missing service %s: %v", name, err)
			}
			_, err = svc.ExecuteRead(t.Context(), operatortool.Call{Name: name, Arguments: []byte(`{}`)})
			if !errors.Is(err, operatortool.ErrAccessDenied) {
				t.Fatalf("missing authority %s: %v", name, err)
			}
		}
	}
	_, err := testOperatorResult(reportdata.NativeAnalyticsProject{SkipReasons: []reportdata.NativeAnalyticsSkip{{Reason: strings.Repeat("x", operatortool.MaxResultBytes)}}})
	if !errors.Is(err, errTestOperatorUnavailable) {
		t.Fatalf("oversized native report: %v", err)
	}
	t.Run("receipt pages retain offsets under byte limit", func(t *testing.T) {
		attempts := make([]reportdata.NativeAnalyticsAttempt, 200)
		sources := make([]workflowmetrics.InstructionRef, 64)
		for i := range sources {
			sources[i] = workflowmetrics.InstructionRef{Name: "AGENTS.md (effective)", Hash: strings.Repeat("a", 64), PathRef: strings.Repeat("b", 64), Version: strings.Repeat("c", 64), ObservedAt: time.Now().UTC()}
		}
		for i := range attempts {
			attempts[i] = reportdata.NativeAnalyticsAttempt{Activity: &workflowmetrics.ActivityProfile{Sources: sources}, Pipeline: make([]gate.PipelineTiming, 1024)}
		}
		timings := make([]gate.PipelineTiming, 200)
		for i := range timings {
			timings[i] = (gate.CommandResult{Command: "make " + strings.Repeat("v", 3000), StartedAt: time.Now().UTC(), FinishedAt: time.Now().UTC(), HeadSHA: strings.Repeat("a", 40), TreeSHA: strings.Repeat("b", 40)}).PipelineTiming("finalization")
		}
		for offset := 0; offset < len(timings); {
			page := reportdata.PipelineTimingPage(timings, offset, 200)
			raw, err := json.Marshal(page.Items)
			if err != nil || len(raw) > operatortool.WorkListPageBytes || len(page.Items) == 0 || page.Offset != offset {
				t.Fatalf("timing page offset=%d size=%d err=%v", offset, len(raw), err)
			}
			offset += len(page.Items)
			if offset < len(timings) && (page.NextOffset == nil || *page.NextOffset != offset) || offset == len(timings) && page.NextOffset != nil {
				t.Fatalf("lost timing continuation %#v", page)
			}
		}
		offset := 0
		for offset < len(attempts) {
			page := reportdata.NativeAnalyticsAttemptPage(attempts, offset, 200)
			raw, err := json.Marshal(page.Items)
			if err != nil || len(raw) > operatortool.WorkListPageBytes || len(page.Items) == 0 || page.Offset != offset {
				t.Fatalf("bounded page offset=%d size=%d err=%v", offset, len(raw), err)
			}
			offset += len(page.Items)
			if offset < len(attempts) && (page.NextOffset == nil || *page.NextOffset != offset) || offset == len(attempts) && page.NextOffset != nil {
				t.Fatalf("lost page continuation %#v", page)
			}
		}
	})
	t.Run("typed attempt objects counts and confidential continuation", func(t *testing.T) {
		base := time.Date(2026, 10, 6, 14, 0, 0, 0, time.UTC)
		f := newAnalyticsTestFixture(t, base, testSecretKeys(t, "1", "1"), nil)
		scope := f.scope()
		issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "typed-attempt", 1, "typed analytics attempt", testContractBody, "Todo", base.Add(-time.Hour))
		attemptID := "attempt-typed-1"
		runData := tracker.NativeRunData{
			Identity: &tracker.NativeExecutionIdentity{Role: "merge"},
			Runtime: &tracker.NativeRuntimeObservation{
				Phase:       "merging",
				HeartbeatAt: base,
				Phases:      []tracker.NativePhase{{Name: "planning", StartedAt: base.Add(-time.Minute), FinishedAt: base}},
				Identity:    agentidentity.RuntimeUpdate("merge-model", "openai", "high", "", base),
				Pipeline:    []gate.PipelineTiming{gate.Interval("rebase", base.Add(-time.Minute), base, "clean")},
			},
		}
		runData.Runtime.Identity.Role = "merge"
		hubtest.SeedAnalyticsAttempt(t, f.db, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, attemptID, "running", base.Add(-time.Minute), base, runData)
		record := func(index int) reportstore.UsageRecord {
			return reportstore.UsageRecord{OrganizationID: scope.Organization, UpdatedAt: base, UsageFact: reportstore.UsageFact{ProjectID: scope.Project, WorkItemID: issue.WorkItemID, AttemptID: attemptID, Period: base.Add(time.Duration(index) * time.Millisecond), Provider: "example", Model: "example-model", Currency: "USD", Input: 1}}
		}
		if err := f.repo.ImportReportUsageFact(t.Context(), record(0)); err != nil {
			t.Fatal(err)
		}
		window := operatortool.AnalyticsWindow{From: base.Add(-time.Hour), To: base.Add(time.Hour), Bucket: time.Hour}
		readUsage := func() []reportstore.UsageFact {
			t.Helper()
			var facts []reportstore.UsageFact
			if err := f.repo.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				facts, err = r.(reportstore.UsageReader).ReadReportUsage(t.Context(), reportstore.OverviewQuery{Projects: []tracker.ProjectID{scope.Project}, From: window.From, To: window.To, Limit: 1001})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return facts
		}
		var objectReads atomic.Int64
		f.details.setBeforeRead(func(context.Context) error {
			if held := f.repo.Stats().AcquiredConns(); held != 0 {
				return fmt.Errorf("analytics object read retained %d PostgreSQL connections", held)
			}
			objectReads.Add(1)
			return nil
		})
		population, next, err := f.service.ReadAttemptPopulation(t.Context(), scope, window, "", readUsage(), false)
		if err != nil || len(population.Items) != 1 || next != "" || population.Partial || population.Clipped {
			t.Fatalf("typed attempt population=%+v next=%q error=%v", population, next, err)
		}
		attempt := population.Items[0]
		if attempt.AttemptID != attemptID || attempt.WorkItemID != string(issue.WorkItemID) || attempt.Identity.Role != "merge" || attempt.Identity.ResolvedModel.Value != "merge-model" || len(attempt.Phases) != 1 || len(attempt.Pipeline) != 1 || attempt.UsageRowsObserved != 1 || objectReads.Load() == 0 {
			t.Fatalf("typed attempt receipt=%+v object reads=%d", attempt, objectReads.Load())
		}
		f.details.setBeforeRead(nil)
		for start := 1; start <= 1000; start += 100 {
			records := []reportstore.UsageRecord{}
			for index := start; index < start+100 && index <= 1000; index++ {
				records = append(records, record(index))
			}
			if err := f.repo.ImportReportUsageFacts(t.Context(), records); err != nil {
				t.Fatal(err)
			}
		}
		usage := readUsage()
		if len(usage) != 1001 {
			t.Fatalf("bounded actual usage population=%d", len(usage))
		}
		clipped, _, err := f.service.ReadAttemptPopulation(t.Context(), scope, window, "", usage, false)
		if err != nil || len(clipped.Items) != 1 || clipped.Items[0].UsageRowsObserved != 1000 || !clipped.Partial || !clipped.Clipped {
			t.Fatalf("clipped observed usage=%+v error=%v", clipped, err)
		}
		usagePage, usageNext, err := f.service.ReadUsagePopulation(t.Context(), scope, window)
		if err != nil || len(usagePage.Items) != 1000 || usagePage.Examined != 1001 || !usagePage.Partial || usageNext == "" {
			t.Fatalf("typed usage head rows=%d examined=%d partial=%v next=%q error=%v", len(usagePage.Items), usagePage.Examined, usagePage.Partial, usageNext, err)
		}
		usageCtx, _, err := PagingContext(t.Context(), usageNext)
		if err != nil {
			t.Fatal(err)
		}
		usageTail, usageDone, err := f.service.ReadUsagePopulation(usageCtx, scope, window)
		if err != nil || len(usageTail.Items) != 1 || usageTail.Items[0].AttemptID != attemptID || !usageTail.Items[0].Period.Equal(base.Add(time.Second)) || usageTail.Examined != 1 || !usageTail.Partial || usageDone != "" {
			t.Fatalf("typed usage tail=%+v next=%q error=%v", usageTail, usageDone, err)
		}
		associated, _, err := f.service.ReadAttemptPopulation(t.Context(), scope, window, "", usagePage.Items, usagePage.Partial)
		if err != nil || len(associated.Items) != 1 || associated.Items[0].UsageRowsObserved != 1000 || !associated.Partial || !associated.Clipped {
			t.Fatalf("bounded usage association=%+v error=%v", associated, err)
		}
		usageParts := strings.Split(usageNext, ":")
		usageSigned := strings.Split(usageParts[1], ".")
		usagePayload, err := base64.RawURLEncoding.DecodeString(usageSigned[0])
		if err != nil || strings.Contains(string(usagePayload), attemptID) {
			t.Fatalf("usage cursor confidentiality error=%v", err)
		}
		for _, change := range []string{"project", "caller", "window"} {
			changedScope, changedWindow := scope, window
			switch change {
			case "project":
				changedScope.Project = "different-project"
			case "caller":
				changedScope.Credential.ID = "different-caller"
			case "window":
				changedWindow.From = window.From.Add(time.Second)
			}
			_, _, decodedKey, err := f.service.UsageCursor(usageCtx, changedScope, changedWindow)
			clear(decodedKey)
			if err == nil {
				t.Fatalf("usage continuation accepted changed %s", change)
			}
		}
		usageAfter, usageCursor, usageKey, err := f.service.UsageCursor(usageCtx, scope, window)
		if err != nil {
			t.Fatal(err)
		}
		if usageAfter.Source != 1 || usageAfter.SourceKey != "USD" {
			t.Fatalf("historical currency tie key=%+v", usageAfter)
		}
		oversizedUsage := usageAfter
		oversizedUsage.SourceKey = strings.Repeat("x", 4096)
		if token, err := f.service.EncodeUsageCursor(usageCursor, usageKey, oversizedUsage); err == nil || token != "" {
			t.Fatalf("oversized encrypted usage cursor length=%d error=%v", len(token), err)
		}
		clear(usageKey)
		_, emptyScope := f.addProject(t, "historical empty usage dimensions")
		emptyItem := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, emptyScope.Organization, emptyScope.Project, "empty-dimensions", 1, "empty dimensions", testContractBody, "Todo", base.Add(-time.Hour))
		emptyAttempt := "empty-" + string(emptyScope.Project)
		hubtest.SeedAnalyticsAttempt(t, f.db, f.repo, f.details, emptyScope.Organization, emptyScope.Project, emptyItem.WorkItemID, emptyAttempt, "succeeded", base.Add(-time.Minute), base, tracker.NativeRunData{Identity: &tracker.NativeExecutionIdentity{Role: "code"}})
		var workedReads atomic.Int64
		f.details.setBeforeRead(func(context.Context) error {
			if held := f.repo.Stats().AcquiredConns(); held != 0 {
				return fmt.Errorf("worked role object read retained %d PostgreSQL connections", held)
			}
			workedReads.Add(1)
			return nil
		})
		worked, workedPartial, workedUnavailable, err := f.service.ReadWorkedPopulation(t.Context(), emptyScope, window)
		f.details.setBeforeRead(nil)
		if err != nil || workedPartial || len(workedUnavailable) != 0 || len(worked) != 1 || worked[0].Item != string(emptyItem.WorkItemID) || worked[0].Kind != "worked" || !worked[0].At.Equal(base.Add(-time.Minute)) || workedReads.Load() == 0 {
			t.Fatalf("declared-role worked population=%+v partial=%v unavailable=%v reads=%d error=%v", worked, workedPartial, workedUnavailable, workedReads.Load(), err)
		}
		if _, err := f.db.ExecContext(t.Context(), `INSERT INTO attempt_usage(organization_id,project_id,attempt_id,period,provider,model,input,cached_input,output,cost_estimate,currency,updated_at) SELECT $1,$2,$3,$4::timestamptz+n*interval '1 millisecond','','',1,0,0,0,'USD',$4 FROM generate_series(0,1000)n`, emptyScope.Organization, emptyScope.Project, emptyAttempt, base); err != nil {
			t.Fatal(err)
		}
		emptyHead, emptyNext, err := f.service.ReadUsagePopulation(t.Context(), emptyScope, window)
		if err != nil || len(emptyHead.Items) != 1000 || !emptyHead.Partial || emptyNext == "" {
			t.Fatalf("empty usage head=%+v next=%q error=%v", emptyHead, emptyNext, err)
		}
		emptyCtx, _, err := PagingContext(t.Context(), emptyNext)
		if err != nil {
			t.Fatal(err)
		}
		emptyTail, emptyDone, err := f.service.ReadUsagePopulation(emptyCtx, emptyScope, window)
		if err != nil || len(emptyTail.Items) != 1 || emptyTail.Items[0].Provider != "" || emptyTail.Items[0].Model != "" || !emptyTail.Items[0].Period.Equal(base.Add(time.Second)) || emptyDone != "" || !emptyTail.Partial {
			t.Fatalf("empty dimensions continuation=%+v next=%q error=%v", emptyTail, emptyDone, err)
		}
		withoutKeys := f.buildService(f.repo, nil)
		firstWithoutKeys, noKeyNext, err := withoutKeys.ReadUsagePopulation(t.Context(), scope, window)
		if err != nil || len(firstWithoutKeys.Items) != 1000 || !firstWithoutKeys.Partial || !firstWithoutKeys.ContinuationUnavailable || noKeyNext != "" {
			t.Fatalf("no-keyring first usage page rows=%d partial=%v unavailable=%v next=%q error=%v", len(firstWithoutKeys.Items), firstWithoutKeys.Partial, firstWithoutKeys.ContinuationUnavailable, noKeyNext, err)
		}
		if _, _, err := withoutKeys.ReadUsagePopulation(usageCtx, scope, window); err == nil {
			t.Fatal("no-keyring service accepted encrypted usage continuation")
		}
		noKeyAttempts, _, err := withoutKeys.ReadAttemptPopulation(t.Context(), scope, window, "", firstWithoutKeys.Items, firstWithoutKeys.Partial)
		if err != nil || len(noKeyAttempts.Items) != 1 || noKeyAttempts.Items[0].UsageRowsObserved != 1000 || !noKeyAttempts.Partial || !noKeyAttempts.Clipped {
			t.Fatalf("no-keyring actual attempts=%+v error=%v", noKeyAttempts, err)
		}
		content := eventstore.NewContent(f.details)
		for _, source := range []struct {
			id, source, outcome, reason string
			at                          time.Time
		}{
			{"analytics-capacity-initial-claim", "native_claim", "claimed", "owned", base.Add(-2 * time.Minute)},
			{"analytics-capacity-skip", "native_provider_capacity", "skipped", "capacity", base.Add(time.Minute)},
			{"analytics-capacity-claim", "native_claim", "claimed", "owned", base.Add(2 * time.Minute)},
		} {
			raw, err := json.Marshal(tracker.CollaborationEvent{ID: source.id, OrganizationID: scope.Organization, ProjectID: scope.Project, AggregateID: issue.WorkItemID, Type: "scheduler.decision", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "analytics-runner"}, RecordedAt: source.at, Data: tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{Source: source.source, Outcome: source.outcome, Reason: source.reason, At: source.at, RunnerID: "analytics-runner", WorkItemRevision: 1}}})
			if err != nil {
				t.Fatal(err)
			}
			event, err := content.PrepareEvent(t.Context(), scope.Organization, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.repo.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error { _, err := w.AppendEvent(t.Context(), event); return err }); err != nil {
				t.Fatal(err)
			}
		}
		scheduler := reportdata.NativeAnalyticsProject{Window: window, Digest: []reportdata.NativeAnalyticsBucket{{From: base, To: base.Add(time.Hour)}}}
		f.details.setBeforeRead(func(context.Context) error {
			if held := f.repo.Stats().AcquiredConns(); held != 0 {
				return fmt.Errorf("scheduler object read retained %d PostgreSQL connections", held)
			}
			return nil
		})
		if err := f.service.ProjectSkips(t.Context(), scope, &scheduler); err != nil {
			t.Fatal(err)
		}
		if scheduler.DecisionsObserved != 1 || len(scheduler.SkipReasons) != 1 || scheduler.SkipReasons[0].Source != "native_provider_capacity" || scheduler.SkipReasons[0].Reason != "capacity" || scheduler.SkipReasons[0].Count != 1 {
			t.Fatalf("typed scheduler skips=%+v", scheduler.SkipReasons)
		}
		if err := f.service.ProjectCapacityWait(t.Context(), scope, &scheduler); err != nil {
			t.Fatal(err)
		}
		if scheduler.ProviderCapacityWait.ClaimsObserved != 2 || scheduler.ProviderCapacityWait.IntervalsObserved != 1 || scheduler.ProviderCapacityWait.IntervalsUnavailable != 1 || scheduler.ProviderCapacityWait.Seconds != 60 || scheduler.Digest[0].ProviderCapacityWaitSeconds != 60 {
			t.Fatalf("typed scheduler capacity=%+v digest=%+v", scheduler.ProviderCapacityWait, scheduler.Digest)
		}
		f.details.setBeforeRead(nil)
		_, cursor, key, err := f.service.AttemptCursor(t.Context(), scope, window, "", "attempts")
		if err != nil {
			t.Fatal(err)
		}
		defer clear(key)
		hidden := reportstore.AnalyticsAttemptCursor{StartedAt: base, Submicro: 7, ID: "unreadable-attempt-sentinel"}
		token, err := f.service.EncodeAttemptCursor(cursor, key, hidden, "attempts")
		if err != nil {
			t.Fatal(err)
		}
		if len(token) > 4096 {
			t.Fatalf("typed continuation length=%d", len(token))
		}
		parts := strings.Split(token, ":")
		signed := strings.Split(parts[1], ".")
		payload, err := base64.RawURLEncoding.DecodeString(signed[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(payload), hidden.ID) || strings.Contains(token, hidden.ID) {
			t.Fatal("continuation exposed an unreadable attempt identity")
		}
		ctx, _, err := PagingContext(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		after, _, decodedKey, err := f.service.AttemptCursor(ctx, scope, window, "", "attempts")
		clear(decodedKey)
		if err != nil || after.ID != hidden.ID || after.Submicro != 7 || !after.StartedAt.Equal(base) {
			t.Fatalf("typed seek continuation=%+v error=%v", after, err)
		}
		for _, change := range []string{"project", "caller", "role", "window", "runner"} {
			changedScope, changedWindow, runner := scope, window, ""
			switch change {
			case "project":
				changedScope.Project = "different-project"
			case "caller":
				changedScope.Credential.ID = "different-caller"
			case "role":
				changedScope.Credential.HostedRole = "reporter"
			case "window":
				changedWindow.From = window.From.Add(time.Second)
			case "runner":
				runner = "different-runner"
			}
			_, _, decodedKey, err := f.service.AttemptCursor(ctx, changedScope, changedWindow, runner, "attempts")
			clear(decodedKey)
			if err == nil {
				t.Fatalf("continuation accepted changed %s authority/filter", change)
			}
		}
	})
}

func TestNativeAnalyticsCostPerOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		usageRows          int
		landings           int
		sharedAttempt      bool
		usageAtWindowEnd   bool
		partialHour        bool
		clipped            bool
		populationObserved int
		costPerShipped     float64
		tokensPerShipped   float64
	}{
		{name: "complete aligned population", usageRows: 2, landings: 2, populationObserved: 2, costPerShipped: 4, tokensPerShipped: 120},
		{name: "multiple rows from one attempt", usageRows: 2, landings: 2, sharedAttempt: true, populationObserved: 1, costPerShipped: 4, tokensPerShipped: 120},
		{name: "partial hour attribution", usageRows: 2, landings: 2, partialHour: true, populationObserved: 2, costPerShipped: 4, tokensPerShipped: 120},
		{name: "usage population beyond one page", usageRows: reportdata.MaxAnalyticsPopulation + 1, landings: 2, clipped: true, populationObserved: 1000, costPerShipped: 2000, tokensPerShipped: 60000},
		{name: "partial hour population beyond one page", usageRows: reportdata.MaxAnalyticsPopulation + 1, landings: 2, partialHour: true, clipped: true, populationObserved: 1000, costPerShipped: 2000, tokensPerShipped: 60000},
		{name: "exclusive end does not clip population", usageRows: reportdata.MaxAnalyticsPopulation + 1, landings: 2, usageAtWindowEnd: true, populationObserved: reportdata.MaxAnalyticsPopulation, costPerShipped: 2000, tokensPerShipped: 60000},
		{name: "landing population beyond one page", usageRows: reportdata.MaxAnalyticsPopulation + 1, landings: reportdata.MaxAnalyticsPopulation + 1, clipped: true, populationObserved: 1000, costPerShipped: 4, tokensPerShipped: 120},
		{name: "missing recorded usage", landings: 2},
		{name: "no shipped outcomes", usageRows: 2, populationObserved: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 10, 6, 14, 0, 0, 0, time.UTC)
			f := newAnalyticsTestFixture(t, now, nil, nil)
			scope := f.scope()
			issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "cost-item", 1, "cost item", testContractBody, "Todo", now.Add(-2*time.Hour))
			w := operatortool.AnalyticsWindow{From: now.Add(-2 * time.Hour), To: now, Bucket: time.Hour}
			if test.partialHour {
				w.From = w.From.Add(15 * time.Minute)
				w.To = w.To.Add(15 * time.Minute)
			}
			stamp := now.Add(-time.Hour)
			attempts := map[string]bool{}
			for i := range test.usageRows {
				period := stamp
				if test.usageAtWindowEnd && i == test.usageRows-1 {
					period = w.To
				}
				attemptID := fmt.Sprintf("attempt-%04d", i)
				if test.sharedAttempt {
					attemptID = "shared-attempt"
				}
				if !attempts[attemptID] {
					started, recorded := stamp.Add(-time.Minute), stamp
					if test.usageAtWindowEnd && i == test.usageRows-1 {
						started, recorded = w.To, w.To.Add(time.Minute)
					}
					hubtest.SeedAnalyticsAttempt(t, f.db, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, attemptID, "succeeded", started, recorded, tracker.NativeRunData{})
					attempts[attemptID] = true
				}
				if err := f.repo.ImportReportUsageFact(t.Context(), reportstore.UsageRecord{OrganizationID: scope.Organization, UpdatedAt: stamp, UsageFact: reportstore.UsageFact{ProjectID: scope.Project, WorkItemID: issue.WorkItemID, AttemptID: attemptID, Period: period, Provider: "openai", Model: fmt.Sprintf("model-%04d", i), Input: 100, Output: 20, Cost: 4, Currency: "USD"}}); err != nil {
					t.Fatal(err)
				}
			}
			for i := range test.landings {
				hubtest.SeedAnalyticsChange(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, fmt.Sprintf("change-%04d", i), stamp, &tracker.ChangeLanding{MergeSHA: strings.Repeat("e", 40), BaseRef: "develop", LandedAt: stamp})
			}
			ctx := f.operatorContext(t.Context(), f.credential, func(string) bool { return true })
			report, err := f.service.ReadReport(ctx, f.credential, operatortool.AnalyticsRequest{ProjectID: string(f.project.ID), Limit: 1}, w)
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Projects) != 1 {
				t.Fatalf("projects = %#v", report.Projects)
			}
			project := report.Projects[0]
			if project.PopulationLimit != 1000 || (test.clipped && !project.Partial) {
				t.Fatalf("population contract: %+v", project)
			}
			if test.usageRows > 1000 && !test.usageAtWindowEnd {
				cursor := project.PopulationCursors["usage"]
				if cursor == "" {
					t.Fatal("missing continuation cursor")
				}
				next, err := f.service.ReadReport(ctx, f.credential, operatortool.AnalyticsRequest{ProjectID: string(f.project.ID), Limit: 1, PopulationCursor: cursor}, w)
				if err != nil {
					t.Fatal(err)
				}
				tail := next.Projects[0]
				if tail.UsageRowsObserved != 1 || !tail.Partial || !tail.CostPerOutcome.Clipped || tail.PopulationCursors["usage"] != "" {
					t.Fatalf("continuation: %+v", tail)
				}
			}
			outcome := project.CostPerOutcome
			if outcome.Shipped != min(test.landings, reportdata.MaxAnalyticsPopulation) || outcome.PopulationObserved != test.populationObserved || outcome.Clipped != test.clipped {
				t.Fatalf("outcome coverage = %#v", outcome)
			}
			if test.clipped {
				if outcome.PopulationTotal != nil {
					t.Fatalf("clipped population total = %d", *outcome.PopulationTotal)
				}
			} else if outcome.PopulationTotal == nil || *outcome.PopulationTotal != test.populationObserved {
				t.Fatalf("complete population total = %#v", outcome.PopulationTotal)
			}
			if test.usageRows > 0 && test.landings > 0 {
				if outcome.CostPerShipped == nil || *outcome.CostPerShipped != test.costPerShipped || outcome.TokensPerShipped == nil || *outcome.TokensPerShipped != test.tokensPerShipped {
					t.Fatalf("outcome ratios = %#v", outcome)
				}
			} else if outcome.CostPerShipped != nil || outcome.TokensPerShipped != nil {
				t.Fatalf("ratio without usage or outcomes = %#v", outcome)
			}
			if slices.Contains(project.Unavailable, "cost_per_outcome_complete_population") != test.clipped || slices.Contains(project.Unavailable, "usage_partial_hour_attribution") != test.partialHour || slices.Contains(project.Unavailable, "recorded_usage") != (test.usageRows == 0) {
				t.Fatalf("unavailable = %v", project.Unavailable)
			}
			raw, err := json.Marshal(outcome)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), fmt.Sprintf(`"population_observed":%d`, test.populationObserved)) || !strings.Contains(string(raw), fmt.Sprintf(`"clipped":%t`, test.clipped)) || strings.Contains(string(raw), `"population_total"`) == test.clipped {
				t.Fatalf("serialized coverage = %s", raw)
			}
		})
	}
}

func TestNativeAnalyticsRuntimePopulation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 6, 3, 7, 0, 0, time.UTC)
	f := newAnalyticsTestFixture(t, now, nil, nil)
	scope := f.scope()
	issue := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, scope.Organization, scope.Project, "runtime-item", 1, "recorded phase", testContractBody, "Todo", now.Add(-15*time.Minute))
	runnerID := "analytics-runner"
	hubtest.AppendAnalyticsEvent(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "scheduler.decision", tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{RunnerID: runnerID, Source: "native_provider_capacity", Outcome: "skipped", Reason: "Current provider requirement has no available reservation", At: now.Add(-15 * time.Minute), WorkItemRevision: issue.Revision}}, now.Add(-15*time.Minute))
	hubtest.AppendAnalyticsEvent(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "scheduler.decision", tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{RunnerID: runnerID, Source: "native_claim", Outcome: "claimed", Reason: "owned", At: now.Add(-10 * time.Minute), WorkItemRevision: issue.Revision}}, now.Add(-10*time.Minute))

	commandTiming := (gate.CommandResult{Command: "make check-land", HeadSHA: strings.Repeat("a", 40), TreeSHA: strings.Repeat("b", 40), StartedAt: now.Add(-4 * time.Minute), FinishedAt: now.Add(-3 * time.Minute), ExitCode: 1}).PipelineTiming("worker_check_land")
	activityProfile := &workflowmetrics.ActivityProfile{
		Schema: 1, AttemptID: 1, Generation: 1,
		StartedAt: now.Add(-10 * time.Minute), AsOf: now.Add(-5 * time.Minute), FinishedAt: now.Add(-5 * time.Minute),
		Status: "completed", Dropped: 2,
		Sources: []workflowmetrics.InstructionRef{{Name: "AGENTS.md (effective)", Hash: strings.Repeat("a", 64), ObservedAt: now.Add(-10 * time.Minute)}},
		Spans: []workflowmetrics.ActivitySpan{
			{ID: "context", Kind: "context_read", StartedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-9 * time.Minute), Outcome: "completed"},
			{ID: "edit", Kind: "implementation", StartedAt: now.Add(-9 * time.Minute), FinishedAt: now.Add(-7 * time.Minute), Outcome: "completed"},
			{ID: "wait", Kind: "waiting", StartedAt: now.Add(-8 * time.Minute), FinishedAt: now.Add(-6 * time.Minute), Outcome: "completed"},
		},
	}
	runtimeObs := &tracker.NativeRuntimeObservation{
		Phase:          "merging",
		HeartbeatAt:    now,
		Phases:         []tracker.NativePhase{{Name: "planning", StartedAt: now.Add(-10 * time.Minute), FinishedAt: now.Add(-5 * time.Minute)}},
		LocalAttemptID: 1,
		Generation:     1,
		Pipeline:       []gate.PipelineTiming{commandTiming, gate.Interval("rebase", now.Add(-2*time.Minute), now.Add(-time.Minute), "conflict")},
		Identity:       agentidentity.RuntimeUpdate("merge-model", "openai", "high", "", now),
		Landing:        &tracker.NativeLandingReceipt{RefusalKind: "conflict", Refusal: "conflict", ObservedAt: now},
		Activity:       activityProfile,
	}
	runtimeObs.Identity.Role, runtimeObs.Identity.BackendKind = "merge", "codex"
	attemptID := "attempt-runtime-1"
	hubtest.SeedAnalyticsAttempt(t, f.db, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, attemptID, "running", now.Add(-10*time.Minute), now, tracker.NativeRunData{
		Identity: &tracker.NativeExecutionIdentity{Role: "merge"},
		Runtime:  runtimeObs,
		Usage:    []tracker.NativeUsage{{Provider: "openai", Model: "merge-model", Input: 10}},
	})
	if err := f.repo.ImportReportUsageFact(t.Context(), reportstore.UsageRecord{OrganizationID: scope.Organization, UpdatedAt: now, UsageFact: reportstore.UsageFact{ProjectID: scope.Project, WorkItemID: issue.WorkItemID, AttemptID: attemptID, Period: now.Truncate(time.Hour), Provider: "openai", Model: "merge-model", Currency: "USD", Input: 10}}); err != nil {
		t.Fatal(err)
	}

	w := operatortool.AnalyticsWindow{From: now.Truncate(time.Hour).Add(-time.Hour), To: now.Truncate(time.Hour).Add(time.Hour), Bucket: time.Hour}
	report, err := f.service.ReadTenant(t.Context(), scope, operatortool.AnalyticsRequest{Limit: 1}, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Pipeline.Stages) != 2 || len(report.PipelineReceipts.Items) != 1 || report.PipelineReceipts.NextOffset == nil || *report.PipelineReceipts.NextOffset != 1 || report.Pipeline.Stages[1].Duration.Seconds != 60 || report.Pipeline.Stages[1].Executed != 1 {
		t.Fatalf("persisted pipeline timing or pagination missing: %+v", report.Pipeline)
	}
	if report.CostPerOutcome.Shipped != 0 || len(report.Efficiency) != 1 || report.Efficiency[0].Seconds != 300 || len(report.Attempts.Items) != 1 {
		t.Fatalf("runtime %#v", report)
	}
	attempt := report.Attempts.Items[0]
	if attempt.Identity.Role != "merge" || attempt.Identity.ResolvedModel.Value != "merge-model" || attempt.Landing == nil || attempt.Landing.Refusal != "conflict" || attempt.UsageRowsObserved != 1 {
		t.Fatalf("merge analytics = %#v", attempt)
	}
	if report.ProviderCapacityWait.IntervalsObserved != 1 || report.ProviderCapacityWait.Seconds < 300 || report.ProviderCapacityWait.Seconds > 305 || !report.ProviderCapacityWait.Partial {
		t.Fatalf("recorded queue %#v", report.ProviderCapacityWait)
	}
	if report.Activity.ProfilesObserved != 1 || report.Activity.Timing.ElapsedSeconds != 300 || report.Activity.Timing.ObservedSeconds != 240 || report.Activity.Timing.UnknownSeconds != 60 || report.Activity.Timing.ConcurrentSeconds != 60 || report.Activity.DroppedEvents != 2 {
		t.Fatalf("activity %#v", report.Activity)
	}
	if report.Digest[0].Activity.Timing.ObservedSeconds != 180 || report.Digest[0].Activity.Timing.ConcurrentSeconds != 60 || report.Digest[1].Activity.Timing.ObservedSeconds != 60 || report.Digest[1].Activity.Timing.UnknownSeconds != 60 {
		t.Fatalf("cross-hour detailed activity %#v", report.Digest)
	}
	receipt := report.Attempts.Items[0].Activity
	if receipt == nil || len(receipt.Spans) != 0 || receipt.Summary == nil || len(receipt.Sources) != 1 || receipt.Sources[0].Hash != strings.Repeat("a", 64) || !strings.Contains(strings.Join(report.Unavailable, ","), "private_instruction_causality") {
		t.Fatalf("bounded activity receipt %#v", receipt)
	}
	if len(receipt.Summary.Hourly) != 2 {
		t.Fatalf("hourly receipt missing: %+v", receipt.Summary)
	}
	for _, test := range []struct {
		name                                       string
		profile                                    *workflowmetrics.ActivityProfile
		from, to                                   time.Time
		observed, unknown, concurrent, unallocated float64
		unavailable                                int
		malformedPhases                            bool
		bucket                                     time.Duration
	}{
		{name: "hourly totals survive omitted spans", profile: receipt, from: w.From, to: w.To, observed: 240, unknown: 60, concurrent: 60, bucket: time.Hour},
		{name: "malformed phases preserve activity", profile: activityProfile, from: w.From, to: w.To, observed: 240, unknown: 60, concurrent: 60, malformedPhases: true},
		{name: "clipped detailed intervals", profile: activityProfile, from: now.Add(-9*time.Minute - 30*time.Second), to: now.Add(-6*time.Minute - 30*time.Second), observed: 180, concurrent: 60},
		{name: "missing receipt", from: w.From, to: w.To, unavailable: 1},
		{name: "malformed timestamps", profile: &workflowmetrics.ActivityProfile{Schema: 1}, from: w.From, to: w.To, unavailable: 1},
		{name: "compacted whole attempt", profile: func() *workflowmetrics.ActivityProfile {
			p := *receipt
			p.DetailOmitted = 3
			p.Summary = &workflowmetrics.ActivitySummary{Through: p.Summary.Through, DetailFrom: p.Summary.Through, Breakdown: p.Summary.Breakdown}
			return &p
		}(), from: w.From, to: w.To, observed: 240, unknown: 60, concurrent: 60},
		{name: "compacted partial window", profile: func() *workflowmetrics.ActivityProfile {
			p := *receipt
			p.DetailOmitted = 3
			p.Summary = &workflowmetrics.ActivitySummary{Through: p.Summary.Through, DetailFrom: p.Summary.Through, Breakdown: p.Summary.Breakdown}
			return &p
		}(), from: now.Add(-9 * time.Minute), to: now.Add(-7 * time.Minute), unallocated: 120},
		{name: "compacted prefix with retained tail", profile: func() *workflowmetrics.ActivityProfile {
			p := *receipt
			p.DetailOmitted = 2
			p.ProjectionOmitted = 1
			p.Unpaired = 1
			p.Summary = &workflowmetrics.ActivitySummary{Through: p.Summary.Through, DetailFrom: now.Add(-7 * time.Minute), Breakdown: p.Summary.Breakdown}
			p.Spans = []workflowmetrics.ActivitySpan{activityProfile.Spans[2]}
			return &p
		}(), from: now.Add(-9 * time.Minute), to: now.Add(-5 * time.Minute), observed: 60, unknown: 60, unallocated: 120},
		{name: "malformed summary", profile: func() *workflowmetrics.ActivityProfile {
			p := *receipt
			p.Summary = &workflowmetrics.ActivitySummary{Through: p.AsOf, DetailFrom: p.StartedAt}
			return &p
		}(), from: w.From, to: w.To, unavailable: 1},
		{name: "malformed hourly summary", profile: func() *workflowmetrics.ActivityProfile {
			p := *receipt
			summary := *p.Summary
			summary.Hourly = append([]workflowmetrics.ActivityHour(nil), summary.Hourly...)
			summary.Hourly[0].Breakdown.ElapsedSeconds++
			p.Summary = &summary
			return &p
		}(), from: w.From, to: w.To, unavailable: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := *runtimeObs
			runtime.Activity = test.profile
			_, caseScope := f.addProject(t, "activity "+test.name)
			caseItem := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, caseScope.Organization, caseScope.Project, "activity-item", 1, test.name, testContractBody, "Todo", now.Add(-15*time.Minute))
			hubtest.SeedAnalyticsAttempt(t, f.db, f.repo, f.details, caseScope.Organization, caseScope.Project, caseItem.WorkItemID, "activity-"+string(caseScope.Project), "succeeded", now.Add(-10*time.Minute), now, tracker.NativeRunData{Runtime: &runtime}, test.malformedPhases)
			bucket := test.bucket
			if bucket == 0 {
				bucket = time.Minute
			}
			window := operatortool.AnalyticsWindow{From: test.from, To: test.to, Bucket: bucket}
			got, err := f.service.ReadTenant(t.Context(), caseScope, operatortool.AnalyticsRequest{Limit: 1}, window)
			if err != nil {
				t.Fatal(err)
			}
			if test.malformedPhases && (!got.Partial || len(got.Efficiency) != 0 || !slices.Contains(got.Unavailable, "recorded_phases_malformed")) {
				t.Fatalf("phase boundary %#v", got)
			}
			activity := got.Activity
			if activity.Timing.ObservedSeconds != test.observed || activity.Timing.UnknownSeconds != test.unknown || activity.Timing.ConcurrentSeconds != test.concurrent || activity.UnallocatedSeconds != test.unallocated || activity.ProfilesUnavailable != test.unavailable {
				t.Fatalf("window activity %#v", activity)
			}
			if test.bucket == time.Hour && (got.Digest[0].Activity.ProfilesObserved != 1 || got.Digest[1].Activity.ProfilesObserved != 1 || got.Digest[0].Activity.Timing.ObservedSeconds != 180 || got.Digest[1].Activity.Timing.ObservedSeconds != 60 || got.Digest[1].Activity.Timing.UnknownSeconds != 60) {
				t.Fatalf("receipt not attributed to both hours: %+v", got.Digest)
			}
			var observed, unknown, concurrent, unallocated float64
			for _, b := range got.Digest {
				observed += b.Activity.Timing.ObservedSeconds
				unknown += b.Activity.Timing.UnknownSeconds
				concurrent += b.Activity.Timing.ConcurrentSeconds
				unallocated += b.Activity.UnallocatedSeconds
			}
			if test.name == "compacted whole attempt" {
				if observed != 0 || unallocated != 300 {
					t.Fatalf("compacted hour allocation: observed=%v unallocated=%v", observed, unallocated)
				}
			} else if observed != test.observed || unknown != test.unknown || concurrent != test.concurrent || unallocated != test.unallocated {
				t.Fatalf("bucket allocation: %v %v %v %v; receipt=%+v", observed, unknown, concurrent, unallocated, test.profile.Summary)
			}
		})
	}
	for range reportdata.MaxAnalyticsPopulation + 1 {
		hubtest.AppendAnalyticsEvent(t, f.repo, f.details, scope.Organization, scope.Project, issue.WorkItemID, "scheduler.decision", tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{Source: "recorded", Outcome: "skipped", Reason: "capacity", At: now}}, now)
	}
	report, err = f.service.ReadTenant(t.Context(), scope, operatortool.AnalyticsRequest{Limit: 1}, w)
	if err != nil {
		t.Fatal(err)
	}
	if report.DecisionsObserved != 1000 || len(report.SkipReasons) != 2 || report.SkipReasons[1].Count != 999 {
		t.Fatalf("bounded history %#v", report)
	}
	for _, test := range []struct {
		name        string
		source      string
		runner      string
		revision    tracker.Revision
		interrupted bool
		seconds     float64
	}{
		{name: "capacity wait clipped to window", source: "native_provider_capacity", revision: 1, seconds: 60},
		{name: "host capacity precedes eligibility", source: "native_host_capacity", revision: 1},
		{name: "different runner", source: "native_provider_capacity", runner: "other", revision: 1},
		{name: "changed item revision", source: "native_provider_capacity", revision: 2},
		{name: "operator hold intervenes", source: "native_provider_capacity", revision: 1, interrupted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, caseScope := f.addProject(t, test.name)
			item := hubtest.SeedAnalyticsWorkItem(t, f.repo, f.details, caseScope.Organization, caseScope.Project, "capacity-item", 1, test.name, testContractBody, "Todo", now.Add(-15*time.Minute))
			priorAt, claimedAt := now.Add(-4*time.Minute), now.Add(-time.Minute)
			prior := tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{Source: test.source, Outcome: "skipped", RunnerID: test.runner, WorkItemRevision: test.revision, At: priorAt}}
			claim := tracker.CollaborationData{Decision: &tracker.NativeSchedulerDecision{Source: "native_claim", Outcome: "claimed", WorkItemRevision: 1, At: claimedAt}}
			hubtest.AppendAnalyticsEvent(t, f.repo, f.details, caseScope.Organization, caseScope.Project, item.WorkItemID, "scheduler.decision", prior, priorAt)
			if test.interrupted {
				hubtest.AppendAnalyticsEvent(t, f.repo, f.details, caseScope.Organization, caseScope.Project, item.WorkItemID, "workflow.transitioned", tracker.CollaborationData{FromState: "Todo", ToState: "Human Review"}, now.Add(-3*time.Minute))
			}
			hubtest.AppendAnalyticsEvent(t, f.repo, f.details, caseScope.Organization, caseScope.Project, item.WorkItemID, "scheduler.decision", claim, claimedAt)
			window := operatortool.AnalyticsWindow{From: now.Add(-2 * time.Minute), To: now, Bucket: time.Minute}
			got, err := f.service.ReadTenant(t.Context(), caseScope, operatortool.AnalyticsRequest{Limit: 1}, window)
			if err != nil {
				t.Fatal(err)
			}
			if got.ProviderCapacityWait.ClaimsObserved != 1 || got.ProviderCapacityWait.Seconds != test.seconds || got.Digest[0].ProviderCapacityWaitSeconds != test.seconds || got.Digest[1].ProviderCapacityWaitSeconds != 0 || (got.ProviderCapacityWait.IntervalsObserved == 1) != (test.seconds > 0) {
				t.Fatalf("queue boundary %#v", got.ProviderCapacityWait)
			}
		})
	}
	foreign := scope
	foreign.Project = "prj_foreign"
	hidden, err := f.service.ReadTenant(t.Context(), foreign, operatortool.AnalyticsRequest{Limit: 1}, w)
	if !hubapi.IsNativeNotFound(err) {
		t.Fatalf("foreign project authorization error=%v", err)
	}
	if hidden.AttemptsObserved != 0 || hidden.DecisionsObserved != 0 || hidden.CostPerOutcome.Shipped != 0 {
		t.Fatalf("foreign population %#v", hidden)
	}
}

type analyticsReadAcquireKey struct{}
type analyticsReadAcquireGuard struct {
	nested atomic.Bool
	cancel context.CancelFunc
}

type analyticsReadPoolTrace struct{}

func (analyticsReadPoolTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (analyticsReadPoolTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (analyticsReadPoolTrace) TraceAcquireStart(ctx context.Context, pool *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	guard, _ := ctx.Value(analyticsReadAcquireKey{}).(*analyticsReadAcquireGuard)
	if guard != nil && pool.Stat().AcquiredConns() != 0 {
		guard.nested.Store(true)
		guard.cancel()
	}
	return ctx
}
func (analyticsReadPoolTrace) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {
}
