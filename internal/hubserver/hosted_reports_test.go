package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/analytics"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/usagecost"
)

func TestReportsShippedPopulation(t *testing.T) {
	t.Parallel()
	t.Run("PostgreSQL report board and work include archived shipped items", func(t *testing.T) {
		to := time.Date(2026, time.November, 6, 18, 0, 0, 0, time.UTC)
		from := to.Add(-24 * time.Hour)
		created := from.Add(-time.Hour)
		service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}, Clock: func() time.Time { return to }})
		repository := service.config.TenantRepository
		content := eventstore.NewContent(service.RunDetailStore())
		for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
			t.Run(string(org), func(t *testing.T) {
				ctx := t.Context()
				for _, archivedOnly := range []bool{false, true} {
					t.Run(fmt.Sprintf("all archived %t", archivedOnly), func(t *testing.T) {
						fixture := newNativeFixture(t, service, org, fmt.Sprintf("Example reports all archived %t", archivedOnly))
						project := fixture.project.ID
						if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
							record, err := w.ProjectRecord(ctx, project)
							if err != nil {
								return err
							}
							record.States = append(record.States, tracker.NativeState{Name: "Cancelled", Terminal: true})
							_, err = w.UpdateProjectRecord(ctx, record)
							return err
						}); err != nil {
							t.Fatal(err)
						}
						for i := range 8 {
							state := "Done"
							if i >= 6 {
								state = "Cancelled"
							}
							id := tracker.NativeWorkItemID(fmt.Sprintf("wi_shipped_%t_%d", archivedOnly, i))
							closed := to.Add(-time.Duration(i+1) * time.Hour)
							issue := tracker.NativeIssue{
								NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: project, WorkItemID: id, Number: i + 1, Revision: 1, Profile: "native"},
								Title:           fmt.Sprintf("Example shipped item %d", i), Body: "Example body", State: state, Terminal: true, Archived: archivedOnly || i == 0,
								Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: created, UpdatedAt: closed, ClosedAt: &closed,
							}
							raw, err := json.Marshal(issue)
							if err != nil {
								t.Fatal(err)
							}
							version, err := content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: org, ProjectID: project, WorkItemID: id, RecordID: string(id), Revision: 1}, raw)
							if err != nil {
								t.Fatal(err)
							}
							events := []eventstore.Event{}
							for _, event := range []tracker.CollaborationEvent{
								{ID: string(id) + "_created", Type: "issue.created", RecordedAt: created},
								{ID: string(id) + "_closed", Type: "workflow.transitioned", RecordedAt: closed, Data: tracker.CollaborationData{FromState: "Todo", ToState: state}},
							} {
								event.OrganizationID, event.ProjectID, event.AggregateID, event.SchemaVersion, event.Actor = org, project, id, 1, issue.Actor
								raw, err := json.Marshal(event)
								if err != nil {
									t.Fatal(err)
								}
								prepared, err := content.PrepareEvent(ctx, org, raw)
								if err != nil {
									t.Fatal(err)
								}
								events = append(events, prepared)
							}
							if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
								if _, err := w.CreateWorkItem(ctx, corestore.WorkItem{OrganizationID: org, ProjectID: project, NativeID: id, Number: int64(i + 1), Title: issue.Title, Archived: issue.Archived, WorkflowStateName: &state, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID, CreatedAt: created, UpdatedAt: closed}); err != nil {
									return err
								}
								if _, err := w.CreateCollaborationVersion(ctx, version); err != nil {
									return err
								}
								for _, event := range events {
									if _, err := w.AppendEvent(ctx, event); err != nil {
										return err
									}
								}
								return nil
							}); err != nil {
								t.Fatal(err)
							}
							if err := service.refreshBoardRecord(ctx, org, viewstore.BoardCandidate{ProjectID: project, WorkItemID: id}, to); err != nil {
								t.Fatal(err)
							}
						}
						credential, status, err := service.authenticateTenantAPIHash(ctx, org, apikey.HashToken(fixture.token), "", "")
						if err != nil {
							t.Fatalf("fixture credential status=%d: %v", status, err)
						}
						reportService := &Service{config: Config{TenantRepository: repository, Hosted: &hostedplans.HostedConfig{OrganizationID: string(org)}}}
						report, err := reportService.readPostgresHostedReport(ctx, credential, []string{string(project)}, operatortool.AnalyticsWindow{From: from, To: to, Bucket: time.Hour}, reportsFilter{}, true)
						if err != nil {
							t.Fatal(err)
						}
						if report.Completion.Done != 6 || report.Completion.Cancelled != 2 {
							t.Fatalf("24h report completed=%d cancelled=%d, want 6 and 2", report.Completion.Done, report.Completion.Cancelled)
						}
						scope := hubscope.NativeScope{Organization: org, Project: project, Credential: credential}
						board := readTestWorkBoard(t, ctx, service, scope, savedWorkState{View: "board", Lanes: []string{"Todo"}, CompletedWindow: "24h"})
						work, err := service.readBoardRecordsFor(ctx, scope, url.Values{"include": {"work"}, "completed_window": {"24h"}}, true)
						if err != nil {
							t.Fatal(err)
						}
						for name, summary := range map[string]*tracker.NativeWorkSummary{"board": testBoardWork(board), "work": work.Work} {
							if summary == nil || summary.Done != report.Completion.Done || summary.Completed != report.Completion.Shipped || summary.Cancelled != report.Completion.Cancelled {
								t.Errorf("%s summary=%+v, reports done=%d shipped=%d cancelled=%d", name, summary, report.Completion.Done, report.Completion.Shipped, report.Completion.Cancelled)
							}
						}
					})
				}
			})
		}
	})
	t.Run("PostgreSQL lifetime shipped population and prior boundaries", func(t *testing.T) {
		to := time.Date(2026, time.November, 6, 18, 0, 0, 0, time.UTC)
		w := operatortool.AnalyticsWindow{From: to.Add(-48 * time.Hour), To: to, Bucket: time.Hour}
		service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}, Clock: func() time.Time { return to }})
		repository := service.config.TenantRepository
		content := eventstore.NewContent(service.RunDetailStore())
		for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
			t.Run(string(org), func(t *testing.T) {
				ctx := t.Context()
				fixture := newNativeFixture(t, service, org, "Example shipped history")
				project := fixture.project.ID
				encode := func(value any) []byte {
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					return raw
				}
				type step struct {
					at       time.Time
					from, to string
				}
				type seed struct {
					name, state string
					archived    bool
					steps       []step
				}
				seeds := []seed{
					{"reclosed", "Done", false, []step{{to.Add(-40 * time.Hour), "Todo", "Done"}, {to.Add(-39 * time.Hour), "Done", "Todo"}, {to.Add(-10 * time.Hour), "Todo", "Done"}}},
					{"window start", "Done", false, []step{{w.From, "Todo", "Done"}}},
					{"just outside", "Done", false, []step{{w.From.Add(-time.Second), "Todo", "Done"}}},
					{"cancelled", "Cancelled", false, []step{{to.Add(-5 * time.Hour), "Todo", "Cancelled"}}},
					{"archived", "Done", true, []step{{to.Add(-6 * time.Hour), "Todo", "Done"}}},
					{"reopened", "Todo", false, []step{{to.Add(-30 * time.Hour), "Todo", "Done"}, {to.Add(-29 * time.Hour), "Done", "Todo"}}},
					{"then cancelled", "Cancelled", false, []step{{to.Add(-15 * time.Hour), "Todo", "Done"}, {to.Add(-14 * time.Hour), "Done", "Cancelled"}}},
				}
				for i := range 4 {
					steps := []step{}
					for j := range 300 {
						from, next := "Todo", "In Progress"
						if j%2 == 1 {
							from, next = next, from
						}
						steps = append(steps, step{to.Add(-46*time.Hour + time.Duration(i*300+j)*time.Minute), from, next})
					}
					seeds = append(seeds, seed{fmt.Sprintf("busy %d", i), "Done", false, append(steps, step{to.Add(-20*time.Hour + time.Duration(i)*time.Minute), "Todo", "Done"})})
				}
				if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					configuration, err := w.ProjectRecord(ctx, project)
					if err != nil {
						return err
					}
					configuration.States = append(configuration.States, tracker.NativeState{Name: "Cancelled", Terminal: true})
					if _, err := w.UpdateProjectRecord(ctx, configuration); err != nil {
						return err
					}
					return w.RegisterMachine(ctx, leasestore.Machine{OrganizationID: org, ID: string(project) + "_machine", Hostname: "example", Capacity: 1, Version: "example"})
				}); err != nil {
					t.Fatal(err)
				}
				ids := map[string]tracker.NativeWorkItemID{}
				for index, seed := range seeds {
					id := tracker.NativeWorkItemID(fmt.Sprintf("wi_shipped_%d", index))
					ids[seed.name] = id
					created := to.Add(-100 * time.Hour)
					issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: project, WorkItemID: id, Number: index + 1, Revision: 1, Profile: "native"}, Title: seed.name, Body: nativeContractTestBody, State: seed.state, Terminal: seed.state == "Done" || seed.state == "Cancelled", Archived: seed.archived, Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: created, UpdatedAt: seed.steps[len(seed.steps)-1].at}
					for _, step := range seed.steps {
						switch terminal := step.to == "Done" || step.to == "Cancelled"; {
						case !terminal:
							issue.ClosedAt = nil
						case issue.ClosedAt == nil:
							issue.ClosedAt = &step.at
						}
					}
					version, err := content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: org, ProjectID: project, WorkItemID: id, RecordID: string(id), Revision: 1}, encode(issue))
					if err != nil {
						t.Fatal(err)
					}
					events := []eventstore.Event{}
					values := []tracker.CollaborationEvent{{ID: string(id) + "_created", OrganizationID: org, ProjectID: project, AggregateID: id, Type: "issue.created", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: created}}
					for n, step := range seed.steps {
						values = append(values, tracker.CollaborationEvent{ID: fmt.Sprintf("%s_step_%d", id, n), OrganizationID: org, ProjectID: project, AggregateID: id, Type: "workflow.transitioned", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: step.at, Data: tracker.CollaborationData{FromState: step.from, ToState: step.to}})
					}
					for _, value := range values {
						event, err := content.PrepareEvent(ctx, org, encode(value))
						if err != nil {
							t.Fatal(err)
						}
						events = append(events, event)
					}
					if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						if _, err := w.CreateWorkItem(ctx, corestore.WorkItem{OrganizationID: org, ProjectID: project, NativeID: id, Number: int64(index + 1), Title: issue.Title, Archived: issue.Archived, WorkflowStateName: &issue.State, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID, CreatedAt: created, UpdatedAt: issue.UpdatedAt}); err != nil {
							return err
						}
						if _, err := w.CreateCollaborationVersion(ctx, version); err != nil {
							return err
						}
						for _, event := range events {
							if _, err := w.AppendEvent(ctx, event); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if err := service.refreshBoardRecord(ctx, org, viewstore.BoardCandidate{ProjectID: project, WorkItemID: id}, to); err != nil {
						t.Fatal(err)
					}
				}
				seedAttempt := func(id tracker.NativeWorkItemID, name string, at time.Time, outcome string, amount *int64) {
					t.Helper()
					var lease leasestore.Lease
					if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						item, err := w.WorkItem(ctx, project, id)
						if err != nil {
							return err
						}
						lease, err = w.Claim(ctx, leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(project) + "_machine", SessionID: name + "_session", LeaseID: name + "_lease", TTL: time.Hour})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					fence := leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}
					run := tracker.NativeRunData{AttemptID: name, RunID: name + "_run", LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken), Sequence: 1, Outcome: outcome, Runtime: &tracker.NativeRuntimeObservation{Identity: agentidentity.Identity{Role: "implement", ResolvedModel: agentidentity.NewValue("example-model", agentidentity.ProvenanceRuntime)}}}
					if outcome == "failed" {
						run.TerminalFailure = &tracker.NativeTerminalFailure{Error: "Example failure"}
					}
					ref, err := content.PreparePayload(ctx, org, encode(run))
					if err != nil {
						t.Fatal(err)
					}
					event, err := content.PrepareEvent(ctx, org, encode(tracker.CollaborationEvent{ID: name + "_event", OrganizationID: org, ProjectID: project, AggregateID: id, Type: "run.finished", SchemaVersion: 1, Actor: tracker.Actor{Kind: "system", PrincipalID: "example-runner"}, RecordedAt: at, Data: tracker.CollaborationData{Run: &run}}))
					if err != nil {
						t.Fatal(err)
					}
					var cost billingstore.CostObservation
					if amount != nil {
						observation := usagecost.Observation{Provider: "example", ProviderAccount: "example", SourceID: name, ResourceID: name, AttemptID: name, WorkItemID: string(id), Model: "example-model", Bucket: "runner_api", Metric: "tokens", Unit: "tokens", Currency: "USD", Revision: 1, From: at.Add(-time.Minute), To: at, AmountMicros: amount, Coverage: "complete"}
						costRef, err := service.RunDetailStore().StoreDetail(ctx, string(org), encode(observation))
						if err != nil {
							t.Fatal(err)
						}
						cost = billingstore.CostObservation{OrganizationID: org, ProjectID: project, Observation: observation, Reference: billingstore.AuditReferenceFromArchive(costRef), ReceivedAt: at}
					}
					if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						if _, err := w.RecordAttempt(ctx, leasestore.AttemptEvent{ID: run.AttemptID, RunID: run.RunID, Fence: fence, Sequence: 1, Status: outcome, StartedAt: at.Add(-time.Minute), PayloadObjectKey: ref.Key, PayloadReference: ref}); err != nil {
							return err
						}
						if _, err := w.AppendEvent(ctx, event); err != nil {
							return err
						}
						if amount != nil {
							if _, err := w.RecordBillingCosts(ctx, []billingstore.CostObservation{cost}); err != nil {
								return err
							}
							if err := w.(reportstore.UsageWriter).RefreshReportUsage(ctx, []billingstore.CostObservation{cost}); err != nil {
								return err
							}
						}
						_, err := w.Release(ctx, fence, "completed")
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				seedAttempt(ids["reclosed"], "shipped_cost", w.From.Add(-30*time.Hour), "succeeded", new(int64(5000000)))
				seedAttempt(ids["cancelled"], "prior_failure_cost", w.From.Add(-2*time.Hour), "failed", new(int64(2000000)))
				credential, status, err := service.authenticateTenantAPIHash(ctx, org, apikey.HashToken(fixture.token), "", "")
				if err != nil {
					t.Fatalf("fixture credential status=%d: %v", status, err)
				}
				reader := &Service{config: Config{TenantRepository: repository, Hosted: &hostedplans.HostedConfig{OrganizationID: string(org)}}}
				report, err := reader.readPostgresHostedReport(ctx, credential, []string{string(project)}, w, reportsFilter{}, true)
				if err != nil {
					t.Fatal(err)
				}
				throughput := 0
				for _, bucket := range report.Throughput {
					throughput += bucket.Done
				}
				if c := report.Completion; c.Done != 7 || c.Cancelled != 2 || c.Partial || c.System.Count != 7 || throughput != 7 || c.Cost != 5 {
					t.Fatalf("completion=%+v throughput=%d want7shipped2cancelled lifetime5", c, throughput)
				}
				if c := report.Completion; c.CostP50 == nil || c.CostP90 == nil || *c.CostP50 != 0 || *c.CostP90 <= 0 || *c.CostP90 > 5 {
					t.Fatalf("knownzero shipped spend quantiles=%v/%v", c.CostP50, c.CostP90)
				}
				if p := report.Previous; p.Done != 1 || p.Cancelled != 0 || p.Partial || p.Cost != 0 {
					t.Fatalf("previous=%+v", p)
				}
				if report.Cancelled != 2 || report.PriorCost == nil || *report.PriorCost != 7 || report.PriorFailed == nil || *report.PriorFailed != 1 || report.PriorFirst != nil {
					t.Fatalf("prior cost/failure/first=%+v", report)
				}
				for _, window := range []struct {
					from, to time.Time
					want     bool
				}{{w.From.Add(-time.Hour), w.From, false}, {w.From, w.From.Add(time.Hour), true}} {
					if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
						facts, err := r.(reportstore.Reader).ReadOverviewFacts(ctx, reportstore.OverviewQuery{Projects: []tracker.ProjectID{project}, From: window.from, Split: window.from, To: window.to, Limit: 100})
						if err != nil {
							return err
						}
						found := slices.ContainsFunc(facts, func(f reportstore.OverviewFact) bool {
							return f.WorkItemID == ids["window start"] && f.CompletedAt != nil && !f.CompletedAt.Before(window.from) && f.CompletedAt.Before(window.to)
						})
						if found != window.want {
							t.Fatalf("close boundary[%s,%s)=%t want%t", window.from, window.to, found, window.want)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				day := operatortool.AnalyticsWindow{From: to.Add(-24 * time.Hour), To: to, Bucket: time.Hour}
				dayReport, err := reader.readPostgresHostedReport(ctx, credential, []string{string(project)}, day, reportsFilter{}, true)
				if err != nil {
					t.Fatal(err)
				}
				if dayReport.Completion.Done != 6 || dayReport.Completion.Cancelled != 2 {
					t.Fatalf("24h report=%+v", dayReport.Completion)
				}
				scope := hubscope.NativeScope{Organization: org, Project: project, Credential: credential}
				if err := service.refreshBoardRecord(ctx, org, viewstore.BoardCandidate{}, service.config.Clock()); err != nil {
					t.Fatal(err)
				}
				board := readTestWorkBoard(t, ctx, service, scope, savedWorkState{View: "board", Lanes: []string{"Todo"}, CompletedWindow: "24h"})
				work, err := service.readBoardRecordsFor(ctx, scope, url.Values{"include": {"work"}, "completed_window": {"24h"}}, true)
				if err != nil {
					t.Fatal(err)
				}
				for name, summary := range map[string]*tracker.NativeWorkSummary{"board": testBoardWork(board), "work": work.Work} {
					if summary == nil || summary.Done != dayReport.Completion.Done || summary.Completed != dayReport.Completion.Shipped || summary.Cancelled != dayReport.Completion.Cancelled {
						t.Fatalf("%s summary=%+v reports=%+v", name, summary, dayReport.Completion)
					}
				}
				seedAttempt(ids["busy 0"], "unknown_completion_cost", to.Add(-21*time.Hour), "succeeded", nil)
				unknown, err := reader.readPostgresHostedReport(ctx, credential, []string{string(project)}, w, reportsFilter{}, true)
				if err != nil {
					t.Fatal(err)
				}
				if unknown.Completion.Done != 7 || !unknown.Completion.Partial || unknown.Completion.CostP50 != nil || unknown.Completion.CostP90 != nil || !slices.Contains(unknown.Unavailable, "completion_usage") {
					t.Fatalf("unproven attempt cost masquerades as knownzero: %+v unavailable%v", unknown.Completion, unknown.Unavailable)
				}
			})
		}
	})
}

func TestReportsFirstTryHistory(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.November, 6, 18, 0, 0, 0, time.UTC)
	service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}, Clock: func() time.Time { return now.Add(-96 * time.Hour) }})
	repository := service.config.TenantRepository
	content := eventstore.NewContent(service.RunDetailStore())
	encode := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		for _, tt := range []struct {
			name, role string
			receipt    *tracker.NativeLandingReceipt
			want       *float64
		}{
			{name: "first try", role: "code", want: reportsPercent(100)},
			{name: "conflict before reporting window", role: "merge", receipt: &tracker.NativeLandingReceipt{RefusalKind: "conflict", ObservedAt: now.Add(-72 * time.Hour)}, want: reportsPercent(0)},
			{name: "unknown earlier merge cannot imply first try", role: "merge"},
		} {
			t.Run(string(org)+"/"+tt.name, func(t *testing.T) {
				ctx := t.Context()
				fixture := newNativeFixture(t, service, org, "Example "+tt.name)
				project := fixture.project.ID
				issue := fixture.create(t, "Example merge history")
				changeID, versionID := "change_"+string(project), "version_"+string(project)
				if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.RegisterMachine(ctx, leasestore.Machine{OrganizationID: org, ID: string(project) + "_machine", Hostname: "example", Capacity: 1, Version: "example"})
				}); err != nil {
					t.Fatal(err)
				}
				for index, entry := range []struct {
					role    string
					at      time.Time
					receipt *tracker.NativeLandingReceipt
				}{
					{tt.role, now.Add(-72 * time.Hour), tt.receipt},
					{"merge", now, &tracker.NativeLandingReceipt{Landed: true, ChangeID: changeID, VersionID: versionID, ObservedAt: now}},
				} {
					name := fmt.Sprintf("%s_attempt_%d", project, index)
					var lease leasestore.Lease
					if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						item, err := w.WorkItem(ctx, project, issue.WorkItemID)
						if err != nil {
							return err
						}
						lease, err = w.Claim(ctx, leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(project) + "_machine", SessionID: name + "_session", LeaseID: name + "_lease", TTL: time.Hour})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					var landing *tracker.NativeLandingReceipt
					if entry.receipt != nil {
						copy := *entry.receipt
						copy.ChangeID = changeID
						landing = &copy
					}
					outcome := "succeeded"
					if index == 0 && entry.role == "merge" {
						outcome = "failed"
					}
					run := tracker.NativeRunData{AttemptID: name, RunID: name + "_run", LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken), Sequence: 1, Outcome: outcome, Runtime: &tracker.NativeRuntimeObservation{Identity: agentidentity.Identity{Role: entry.role, ResolvedModel: agentidentity.NewValue("example-model", agentidentity.ProvenanceRuntime)}, Landing: landing}}
					if outcome == "failed" {
						run.TerminalFailure = &tracker.NativeTerminalFailure{Error: "Example merge failure"}
					}
					ref, err := content.PreparePayload(ctx, org, encode(run))
					if err != nil {
						t.Fatal(err)
					}
					event, err := content.PrepareEvent(ctx, org, encode(tracker.CollaborationEvent{ID: name + "_event", OrganizationID: org, ProjectID: project, AggregateID: issue.WorkItemID, Type: "run.finished", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: entry.at, Data: tracker.CollaborationData{Run: &run}}))
					if err != nil {
						t.Fatal(err)
					}
					fence := leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}
					if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						if _, err := w.RecordAttempt(ctx, leasestore.AttemptEvent{ID: run.AttemptID, RunID: run.RunID, Fence: fence, Sequence: 1, Status: outcome, StartedAt: entry.at.Add(-time.Minute), PayloadObjectKey: ref.Key, PayloadReference: ref}); err != nil {
							return err
						}
						if _, err := w.AppendEvent(ctx, event); err != nil {
							return err
						}
						_, err := w.Release(ctx, fence, "completed")
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				change, err := content.PrepareChange(ctx, org, encode(tracker.ChangeRequest{ID: changeID, OrganizationID: org, ProjectID: project, WorkItemID: issue.WorkItemID, Title: "Example landed change", Revision: 1, CreatedAt: now.Add(-time.Hour), UpdatedAt: now, Landed: &tracker.ChangeLanding{VersionID: versionID, HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40), BaseRef: "develop", LandedAt: now}}))
				if err != nil {
					t.Fatal(err)
				}
				version, err := content.PrepareVersion(ctx, org, encode(tracker.ChangeVersion{ID: versionID, ChangeID: changeID, Number: 1, ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40), Repository: "owner/repository", PolicyID: "policy_example", AttemptID: string(project) + "_attempt_1"}, Actor: issue.Actor, CreatedAt: now.Add(-time.Hour)}))
				if err != nil {
					t.Fatal(err)
				}
				if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.CreateChange(ctx, change); err != nil {
						return err
					}
					_, err := w.CreateVersion(ctx, version)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				ready, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				abort := errors.New("rollback held first-try writer")
				var writerErr error
				go func() {
					defer close(finished)
					writerErr = repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
						item, err := w.WorkItem(ctx, project, issue.WorkItemID)
						if err != nil {
							return err
						}
						item.Title = "Uncommitted first-try title"
						if _, err := w.UpdateWorkItem(ctx, item); err != nil {
							return err
						}
						close(ready)
						<-release
						return abort
					})
				}()
				var releaseOnce sync.Once
				releaseWriter := func() {
					releaseOnce.Do(func() {
						close(release)
						<-finished
						if !errors.Is(writerErr, abort) {
							t.Errorf("held first-try rollback=%v", writerErr)
						}
					})
				}
				defer releaseWriter()
				t.Cleanup(releaseWriter)
				select {
				case <-ready:
				case <-finished:
					t.Fatalf("first-try writer exited before holding row: %v", writerErr)
				}
				w := operatortool.AnalyticsWindow{From: now.Add(-24 * time.Hour), To: now.Add(time.Hour), Bucket: time.Hour}
				var facts []reportstore.LandingFact
				if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					facts, err = r.(reportstore.LandingReader).ReadLandingFacts(ctx, reportstore.OverviewQuery{Projects: []tracker.ProjectID{project}, From: w.From, To: w.To, Limit: 10})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if len(facts) != 1 || facts[0].ChangeID != changeID {
					t.Fatalf("typed landing facts=%+v", facts)
				}
				out := hostedReportsReport{}
				applyPostgresReportLandings(&out, facts, w, operatortool.AnalyticsWindow{}, false)
				available := out.FirstTry != nil
				if available != (tt.want != nil) || available && *out.FirstTry != *tt.want {
					t.Fatalf("first try=%v want=%v", out.FirstTry, tt.want)
				}
			})
		}
	}
}

func reportsPercent(value float64) *float64 { return &value }

type hostedReportReadAcquireKey struct{}
type hostedReportReadAcquireGuard struct {
	nested atomic.Bool
	cancel context.CancelFunc
}

type hostedReportReadPoolTrace struct{}

func (hostedReportReadPoolTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (hostedReportReadPoolTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (hostedReportReadPoolTrace) TraceAcquireStart(ctx context.Context, pool *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	guard, _ := ctx.Value(hostedReportReadAcquireKey{}).(*hostedReportReadAcquireGuard)
	if guard != nil && pool.Stat().AcquiredConns() != 0 {
		guard.nested.Store(true)
		guard.cancel()
	}
	return ctx
}
func (hostedReportReadPoolTrace) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {
}

func TestHostedReportsAndBoardMCPReads(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 1, 5, 4, 0, time.UTC)
	f := newHostedSecurityFixture(t, func(cfg *Config) {
		cfg.Clock = func() time.Time { return now }
		cfg.RunDetails = &memoryRunDetails{}
	})
	states := []tracker.NativeState{{Name: "Todo", Dispatchable: true}, {Name: "In Progress", Dispatchable: true}, {Name: "Done", Terminal: true}}
	scope := hubscope.NativeScope{Organization: "org_security", Project: f.project}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), scope.Project)
		if err != nil {
			return err
		}
		project.States = states
		if _, err := w.UpdateProjectRecord(t.Context(), project); err != nil {
			return err
		}
		_, err = w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: scope.Organization, ID: "prj_other", Name: "foreign-project-sentinel", Profile: "github_compatible"}, States: states})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	other := f
	other.project = "prj_other"
	issue := seedAnalyticsTestWorkItem(t, f.service, scope.Organization, scope.Project, "analytics-residence", 1, "lane residence", "Todo", now.Add(-6*time.Minute))
	transitionAnalyticsTestWorkItem(t, f.service, scope, issue.WorkItemID, "In Progress", now.Add(-2*time.Minute))
	call := func(user hostedSecurityUser, name string, args map[string]any) (*httptest.ResponseRecorder, json.RawMessage) {
		t.Helper()
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args, "_meta": json.RawMessage(fleetProtocolMeta)}}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(raw)))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		request.Header.Set("Mcp-Method", "tools/call")
		request.Header.Set("Mcp-Name", name)
		request.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
		request.Header.Set("X-CSRF-Token", hostedCSRF(user.token))
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, request)
		var envelope struct {
			Result struct {
				Data json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("response %s", response.Body.String())
		}
		return response, envelope.Result.Data
	}
	for _, grant := range []string{"native", "github", "both"} {
		user := f.user(t, grant, "member", grant+"@example.test", "", "")
		if grant != "github" {
			f.grant(t, user, false, false)
		}
		if grant != "native" {
			other.grant(t, user, false, false)
		}
		for _, name := range []string{operatortool.Dashboard, operatortool.BoardState} {
			t.Run(grant+"/"+name, func(t *testing.T) {
				response, raw := call(user, name, map[string]any{})
				var board nativeBoardResult
				if err := json.Unmarshal(raw, &board); err != nil || response.Code != http.StatusOK || board.GeneratedAt.IsZero() {
					t.Fatalf("hosted board: %s err=%v", response.Body.String(), err)
				}
				want := 1
				if grant == "github" {
					want = 0
				}
				if len(board.Projects) != want || strings.Contains(string(raw), "prj_other") || grant == "github" && strings.Contains(string(raw), string(f.project)) {
					t.Fatalf("hosted board project authority: %s", raw)
				}
			})
		}
		t.Run(grant+"/organization reports", func(t *testing.T) {
			for _, filter := range []bool{false, true} {
				args := map[string]any{"scope": "organization", "range": "24h"}
				if filter {
					args["projects"] = []string{string(f.project), "prj_ungranted"}
					args["types"] = []string{"bug"}
				}
				response, raw := call(user, operatortool.Reports, args)
				var report postgresOrganizationProductivity
				if err := json.Unmarshal(raw, &report); err != nil || response.Code != http.StatusOK || report.OrganizationID != "org_security" {
					t.Fatalf("organization response=%s err=%v", response.Body.String(), err)
				}
				want := 1
				if grant == "both" && !filter {
					want = 2
				}
				if grant == "github" && filter {
					want = 0
				}
				if len(report.Projects) != want {
					t.Fatalf("project count=%d want=%d", len(report.Projects), want)
				}
				if grant == "native" && strings.Contains(string(raw), "prj_other") || grant == "github" && strings.Contains(string(raw), string(f.project)) || strings.Contains(string(raw), "prj_ungranted") {
					t.Fatalf("organization leaked project: %s", raw)
				}
				wantFiled := 1
				if grant == "github" {
					wantFiled = 0
				}
				if report.Current.Filed != wantFiled {
					t.Fatalf("filed count=%d want=%d", report.Current.Filed, wantFiled)
				}
				assertProductivitySums(t, report)
			}
		})
		for _, name := range []string{operatortool.AnalyticsDashboard, operatortool.TimeSeries, operatortool.Reports} {
			t.Run(grant+"/stdio-http-parity/"+name, func(t *testing.T) {
				response, raw := call(user, name, map[string]any{})
				if response.Code != http.StatusOK || len(raw) == 0 {
					t.Fatalf("read %s", response.Body.String())
				}
				var report analytics.NativeAnalyticsReport
				if err := json.Unmarshal(raw, &report); err != nil {
					t.Fatal(err)
				}
				if report.Requests != nil || report.RouteLatency != nil {
					t.Fatalf("member received tenant-wide traffic: %s", raw)
				}
				request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
				request.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
				c := f.service.echo.NewContext(request, httptest.NewRecorder())
				c.SetPath("/mcp")
				authorityContexts := make(chan context.Context, 1)
				if err := f.service.operatorAuthority(func(c echo.Context) error {
					authorityContexts <- context.WithoutCancel(c.Request().Context())
					return nil
				})(c); err != nil {
					t.Fatal(err)
				}
				if len(authorityContexts) == 0 {
					t.Fatal("current application authority unavailable")
				}
				authorityContext := context.WithoutCancel(<-authorityContexts)
				authorityContext = operatortool.BindConnection(authorityContext, "analytics-"+grant+"-"+name, "analytics-test")
				stdio := hostedAnalyticsStdioCall(t, authorityContext, hostedOperatorExecutor{f.service}, name)
				if string(stdio) != string(raw) {
					t.Fatalf("stdio/HTTP application divergence:\n%s\n%s", stdio, raw)
				}
			})
		}
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			member, err := w.AccessMember(t.Context(), user.identity.Subject)
			if err != nil {
				return err
			}
			for _, project := range []tracker.ProjectID{f.project, other.project} {
				if err := w.DeleteAccessProjectGrant(t.Context(), user.identity.Subject, project); err != nil {
					return err
				}
				if err := w.DeleteAccessTokenGrant(t.Context(), member.PrincipalID, project); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{operatortool.Dashboard, operatortool.BoardState} {
			response, raw := call(user, name, map[string]any{"project_id": string(f.project)})
			if len(raw) > 0 || !strings.Contains(response.Body.String(), `"isError":true`) {
				t.Fatalf("revoked grant %s", response.Body.String())
			}
		}
	}

	m := f.service.requestMetrics
	m.Record(now.Add(-time.Minute), "GET /items/:item", "runner", "runner_report", 200, 10*time.Millisecond)
	if err := m.Flush(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	owner := f.user(t, "owner", "owner", "owner@example.test", "", "")
	f.grant(t, owner, false, false)
	response, raw := call(owner, operatortool.Reports, map[string]any{})
	var adminReport analytics.NativeAnalyticsReport
	if err := json.Unmarshal(raw, &adminReport); err != nil || response.Code != http.StatusOK || adminReport.Requests == nil || len(adminReport.Requests.Callers) != 1 || adminReport.Requests.Callers[0].Caller != "runner_report" {
		t.Fatalf("admin MCP traffic: %s err=%v", response.Body.String(), err)
	}
	response, raw = call(owner, operatortool.TimeSeries, map[string]any{"window": "2h", "bucket": "1h"})
	adminReport = analytics.NativeAnalyticsReport{}
	if err := json.Unmarshal(raw, &adminReport); err != nil || response.Code != http.StatusOK || adminReport.RouteLatency == nil {
		t.Fatalf("admin MCP route latency: %s err=%v", response.Body.String(), err)
	}
	recorded := slices.IndexFunc(adminReport.RouteLatency.Buckets, func(bucket requestmetrics.Bucket) bool { return bucket.Route == "GET /items/:item" })
	if recorded < 0 || adminReport.RouteLatency.Buckets[recorded].StatusClass != "2xx" || adminReport.RouteLatency.Buckets[recorded].Count != 1 || adminReport.RouteLatency.Buckets[recorded].P95 != 10 {
		t.Fatalf("admin MCP route latency buckets: %+v", adminReport.RouteLatency.Buckets)
	}
	t.Run("diagnostics and reports reads beside a held writer", func(t *testing.T) {
		if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
			t.Fatal(err)
		}
		if f.service.outbox != nil {
			f.service.outbox.stop()
		}
		f.service.workerCancel()
		select {
		case <-f.service.workerDone:
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for service worker shutdown: %v", t.Context().Err())
		}
		select {
		case <-f.service.secretRewrapDone:
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for secret rewrap shutdown: %v", t.Context().Err())
		}
		poolConfig, err := f.service.config.Postgres.Connection.PoolConfig()
		if err != nil {
			t.Fatal(err)
		}
		poolConfig.MaxConns = 4
		poolConfig.ConnConfig.Tracer = hostedReportReadPoolTrace{}
		pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
		if err != nil {
			t.Fatal(err)
		}
		guarded, err := postgres.NewRepository(t.Context(), pool, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1})
		if err != nil {
			pool.Close()
			t.Fatal(err)
		}
		oldTenant, oldAccess, oldBilling := f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.config.BillingRepository
		oldDatabase, oldMetrics, oldDatabaseBilling := f.service.database.postgres, f.service.requestMetrics.Repository, f.service.database.billingRepository
		f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.config.BillingRepository = guarded, guarded, guarded
		f.service.database.postgres, f.service.requestMetrics.Repository, f.service.database.billingRepository = guarded, guarded, guarded
		defer func() {
			f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.config.BillingRepository = oldTenant, oldAccess, oldBilling
			f.service.database.postgres, f.service.requestMetrics.Repository, f.service.database.billingRepository = oldDatabase, oldMetrics, oldDatabaseBilling
			_ = guarded.Close()
		}()
		request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(t.Context())
		request.AddCookie(&http.Cookie{Name: hostedCookie, Value: owner.token})
		c := f.service.echo.NewContext(request, httptest.NewRecorder())
		c.SetPath("/mcp")
		authorityContexts := make(chan context.Context, 1)
		if err := f.service.operatorAuthority(func(c echo.Context) error {
			authorityContexts <- context.WithoutCancel(c.Request().Context())
			return nil
		})(c); err != nil || len(authorityContexts) == 0 {
			t.Fatalf("operator authority: %v", err)
		}
		authorityContext := operatortool.BindConnection(<-authorityContexts, "reports-held-writer", "reports-test")
		credential, err := currentHubOperator(authorityContext)
		if err != nil {
			t.Fatal(err)
		}
		window := operatortool.AnalyticsWindow{From: now.Add(-2 * time.Hour), To: now, Bucket: time.Hour}
		type projectReportResult struct {
			report hostedReportsReport
			found  bool
		}
		readProjectReport := func(ctx context.Context) (any, error) {
			projects, found, err := f.service.reportsReadableProjects(ctx, credential, string(f.project))
			if err != nil || !found {
				return projectReportResult{found: found}, err
			}
			result, err := f.service.readPostgresHostedReport(ctx, credential, projects, window, reportsFilter{}, true)
			return projectReportResult{report: result, found: found}, err
		}
		for _, read := range []struct {
			name string
			run  func(context.Context) (any, error)
		}{
			{"diagnostics", func(ctx context.Context) (any, error) {
				return f.service.readCloudDiagnostics(ctx, credential, window)
			}},
			{"reports", readProjectReport},
			{"reports revoked grants", readProjectReport},
		} {
			t.Run(read.name, func(t *testing.T) {
				if read.name == "reports revoked grants" {
					if err := f.service.config.TenantRepository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
						member, err := w.AccessMember(t.Context(), owner.identity.Subject)
						member.Role = "member"
						return errors.Join(err, w.UpdateAccessMember(t.Context(), member), w.DeleteAccessProjectGrant(t.Context(), owner.identity.Subject, scope.Project))
					}); err != nil {
						t.Fatal(err)
					}
				}
				want, err := read.run(authorityContext)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(testenv.WaitContext(t, authorityContext))
				defer cancel()
				writer, err := hostedPostgresAdmin(t, f.service).BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, "UPDATE projects SET name=name WHERE organization_id=$1 AND id=$2", scope.Organization, scope.Project); err != nil {
					t.Fatal(err)
				}
				repository := f.service.config.TenantRepository.(*postgres.Repository)
				connection := operatortool.CurrentConnection(ctx)
				resolve := connection.Resolve
				connection.Resolve = func(ctx context.Context) (operatortool.Authority, error) {
					if held := repository.Stats().AcquiredConns(); held != 0 {
						return operatortool.Authority{}, fmt.Errorf("reports authority retained %d PostgreSQL connections", held)
					}
					authority, err := resolve(ctx)
					if err != nil {
						return authority, err
					}
					check := authority.Check
					authority.Check = func(ctx context.Context, requirement operatortool.Requirement) error {
						if held := repository.Stats().AcquiredConns(); held != 0 {
							return fmt.Errorf("reports authorization retained %d PostgreSQL connections", held)
						}
						return check(ctx, requirement)
					}
					return authority, nil
				}
				ctx = operatortool.WithConnection(ctx, connection)
				guard := &hostedReportReadAcquireGuard{cancel: cancel}
				ctx = context.WithValue(ctx, hostedReportReadAcquireKey{}, guard)
				got, err := read.run(ctx)
				if guard.nested.Load() {
					t.Fatal("reports read requested another reader while holding the only connection")
				}
				if err != nil {
					t.Fatalf("read beside held writer: %v", err)
				}
				if result, ok := got.(projectReportResult); ok {
					if found := read.name == "reports"; result.found != found {
						t.Fatalf("project report readable = %t, want %t", result.found, found)
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("response changed beside held writer:\ngot: %+v\nwant: %+v", got, want)
				}
			})
		}
	})
}

func hostedAnalyticsStdioCall(t *testing.T, ctx context.Context, executor mcp.Executor, name string) json.RawMessage {
	t.Helper()
	input, inputWriter := io.Pipe()
	output, outputWriter := io.Pipe()
	done := make(chan error, 1)
	t.Cleanup(func() { input.Close(); inputWriter.Close(); output.Close(); outputWriter.Close() })
	go func() { done <- mcp.NewServer(executor, "test").Serve(ctx, input, outputWriter) }()
	request := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":{},"_meta":` + fleetProtocolMeta + `}}` + "\n"
	if _, err := io.WriteString(inputWriter, request); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Data json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	var frame json.RawMessage
	if err := json.NewDecoder(output).Decode(&frame); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		t.Fatal(err)
	}
	if err := inputWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(envelope.Result.Data) == 0 || string(envelope.Result.Data) == "null" {
		t.Fatalf("stdio frame=%s", frame)
	}
	return envelope.Result.Data
}
