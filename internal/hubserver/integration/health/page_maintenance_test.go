package health_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/operatorcommands"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerops"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHealthPageSchedulerAndLiveRoute(t *testing.T) {
	details := newCountingDetails()
	probe := &pageObjectProbe{DetailStore: details, t: t}
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: hubmaintenance.LimitDetails(probe)})
	probe.repository = h.Repository
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			fixture := hubfixture.NewNative(t, h, org, "Example")
			raw, err := json.Marshal(healthsignals.Evidence{Reason: string(org), EventIDs: []string{"event"}, Counts: map[string]int{"attempts": 3}, Values: map[string]float64{"rate": 2.5}, Queues: map[string]healthsignals.QueueEvidence{string(fixture.Project.ID): {QueueDepth: 4}}, Productivity: &healthsignals.ProductivityEvidence{WindowFrom: h.Now(), WindowTo: h.Now(), LatestFailureStage: "pre_provider"}})
			if err != nil {
				t.Fatal(err)
			}
			ref, err := details.StoreDetail(t.Context(), string(org), raw)
			if err != nil {
				t.Fatal(err)
			}
			scheduler, err := hubmaintenance.New(maintenanceTenantRegistry{{Organization: string(org), Generation: 1}}, []hubmaintenance.Feature{h.Service.HealthPageMaintenanceFeature()})
			if err != nil {
				t.Fatal(err)
			}
			for _, size := range []int{50} {
				_, err = h.Admin.ExecContext(t.Context(), `INSERT INTO health_findings(organization_id,id,fingerprint,signal,class,subject_kind,subject_id,opened_at,last_seen_at,severity,summary,next_action,evidence_object_key,evidence_sha256,evidence_bytes,evidence_content_bytes)
 SELECT $1,'finding_'||n,'fingerprint_'||n,'signal','class','project',$2,now(),now(),'attention',$1,'inspect',$3,$4,$5,$6 FROM generate_series(1,$7::int) n ON CONFLICT DO NOTHING`, org, fixture.Project.ID, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, size)
				if err != nil {
					t.Fatal(err)
				}
				_, err = h.Admin.ExecContext(t.Context(), `INSERT INTO health_finding_projects(organization_id,finding_id,project_id) SELECT organization_id,id,$2 FROM health_findings WHERE organization_id=$1 ON CONFLICT DO NOTHING`, org, fixture.Project.ID)
				if err != nil {
					t.Fatal(err)
				}
				path := fixture.Base + "/health/findings?limit=100"
				probe.forbidden = false
				cold := h.Request(t, http.MethodGet, path, hubfixture.AdminToken, nil)
				hubfixture.RequireStatus(t, cold, http.StatusOK)
				var fallback healthsignals.FindingsPage
				hubfixture.Decode(t, cold, &fallback)
				if len(fallback.Items) != size || fallback.Items[0].Evidence.Reason != string(org) {
					t.Fatalf("cold fallback lost findings: %+v", fallback)
				}
				probe.forbidden = false
				for range size {
					if err := scheduler.Tick(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				probe.forbidden = true
				response := h.Request(t, http.MethodGet, path, hubfixture.AdminToken, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var page healthsignals.FindingsPage
				hubfixture.Decode(t, response, &page)
				if len(page.Items) != size || page.Items[0].Evidence.Reason != string(org) || page.Items[0].Evidence.Counts["attempts"] != 3 || page.Items[0].Evidence.Values["rate"] != 2.5 || page.Items[0].Evidence.Queues[string(fixture.Project.ID)].QueueDepth != 4 || page.Items[0].Evidence.Productivity == nil {
					t.Fatalf("wrong projected page: %+v", page)
				}
				probe.forbidden = false
			}

			probe.forbidden = false
			if _, err := h.Admin.ExecContext(t.Context(), `UPDATE health_findings SET resolved_at=CASE WHEN id IN('finding_5','finding_9','finding_50') THEN NULL ELSE now() END WHERE organization_id=$1`, org); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"ready", "cold"} {
				if mode == "cold" {
					if _, err := h.Admin.ExecContext(t.Context(), `UPDATE health_finding_projects SET page_sequence=0 WHERE organization_id=$1`, org); err != nil {
						t.Fatal(err)
					}
					if _, err := h.Admin.ExecContext(t.Context(), `UPDATE health_findings SET page_checkpoint=0 WHERE organization_id=$1`, org); err != nil {
						t.Fatal(err)
					}
				}
				for _, state := range []string{"open", "all"} {
					t.Run(mode+"/cursor/"+state, func(t *testing.T) {
						var ids []string
						cursor := ""
						emptyContinuation := false
						for windows := 0; ; windows++ {
							if windows > 50 {
								t.Fatal("health cursor did not terminate")
							}
							path := fixture.Base + "/health/findings?state=" + state + "&limit=2"
							if cursor != "" {
								path += "&cursor=" + cursor
							}
							response := h.Request(t, http.MethodGet, path, hubfixture.AdminToken, nil)
							hubfixture.RequireStatus(t, response, http.StatusOK)
							var page healthsignals.FindingsPage
							hubfixture.Decode(t, response, &page)
							if len(page.Items) > 2 {
								t.Fatalf("page exceeds requested limit: %d", len(page.Items))
							}
							for _, item := range page.Items {
								ids = append(ids, item.ID)
							}
							if page.NextCursor == "" {
								break
							}
							if page.NextCursor == cursor {
								t.Fatal("health cursor repeated")
							}
							if len(page.Items) == 0 {
								emptyContinuation = true
							}
							cursor = page.NextCursor
						}
						if state == "open" {
							if !slices.Equal(ids, []string{"finding_5", "finding_9", "finding_50"}) || !emptyContinuation {
								t.Fatalf("sparse cursor matches=%v empty continuation=%v", ids, emptyContinuation)
							}
						} else {
							unique := map[string]bool{}
							for _, id := range ids {
								unique[id] = true
							}
							if len(ids) != 50 || len(unique) != 50 {
								t.Fatalf("dense cursor findings=%d unique=%d", len(ids), len(unique))
							}
						}
					})
				}
			}
		})
	}
	t.Run("maintenance produces and clears scheduled health for both tenants", func(t *testing.T) {
		clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
		current := hubfixture.Open(t, hubfixture.Config{RunDetails: newCountingDetails(), Clock: clock.Now})
		organizations := []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary}
		fixtures := map[tracker.OrganizationID]hubfixture.Native{}
		for _, organization := range organizations {
			fixtures[organization] = hubfixture.NewNative(t, current, organization, "Example scheduled health source")
		}
		slices.SortFunc(organizations, func(a, b tracker.OrganizationID) int {
			return strings.Compare(string(fixtures[b].Project.ID), string(fixtures[a].Project.ID))
		})
		feature := current.Service.HealthPageMaintenanceFeature()
		for _, organization := range organizations {
			fixture := fixtures[organization]
			if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
				project, err := writer.ProjectRecord(t.Context(), fixture.Project.ID)
				if err != nil {
					return err
				}
				project.Settings.RepositoryEnabled = true
				project.Settings.Repository = "example-org/example-project"
				project.Settings.CheckoutRepository = project.Settings.Repository
				if _, err := writer.UpdateProjectRecord(t.Context(), project); err != nil {
					return err
				}
				_, err = writer.(healthstore.ScheduledWriter).RecordHealthScheduledReport(t.Context(), healthstore.ScheduledReport{OrganizationID: organization, ProjectID: fixture.Project.ID, RecordedAt: clock.Now().Add(-7 * time.Hour), ScheduledValidationReport: gate.ScheduledValidationReport{Repository: "example-org/example-project", RunID: "1001", RunAttempt: "1", RunURL: "https://github.com/example-org/example-project/actions/runs/1001/attempts/1", HeadSHA: strings.Repeat("a", 40), Conclusion: "success"}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			scheduler, err := hubmaintenance.New(maintenanceTenantRegistry{{Organization: string(organization), Generation: 1}}, []hubmaintenance.Feature{feature})
			if err != nil {
				t.Fatal(err)
			}
			if err := scheduler.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			read := func() healthsignals.FindingsPage {
				t.Helper()
				return readHealthFindingsHTTP(t, current.Handler(), fixture.Base, "all")
			}
			before := read()
			if len(before.Items) != 1 || before.Items[0].Signal != "dead_man" || before.Items[0].ResolvedAt != nil || before.Items[0].Evidence.ScheduledValidation == nil || before.Items[0].Evidence.ScheduledValidation.LastRunURL != "https://github.com/example-org/example-project/actions/runs/1001/attempts/1" {
				t.Fatalf("live health producer did not publish scoped scheduled evidence: %+v", before)
			}
			clock.Advance(healthsignals.Interval)
			if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
				_, err := writer.(healthstore.ScheduledWriter).RecordHealthScheduledReport(t.Context(), healthstore.ScheduledReport{OrganizationID: organization, ProjectID: fixture.Project.ID, RecordedAt: clock.Now(), ScheduledValidationReport: gate.ScheduledValidationReport{Repository: "example-org/example-project", RunID: "1002", RunAttempt: "1", RunURL: "https://github.com/example-org/example-project/actions/runs/1002/attempts/1", HeadSHA: strings.Repeat("b", 40), Conclusion: "success"}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := scheduler.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			after := read()
			if len(after.Items) != 1 || after.Items[0].ID != before.Items[0].ID || after.Items[0].ResolvedAt == nil {
				t.Fatalf("live health producer did not resolve recovered subject: %+v", after)
			}
		}
		failures := make(chan error, 2*len(organizations))
		for _, organization := range organizations {
			for range 2 {
				go func() {
					tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
					budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
					_, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget)
					failures <- err
				}()
			}
		}
		for range 2 * len(organizations) {
			if err := <-failures; err != nil {
				t.Error(err)
			}
		}
		for _, organization := range organizations {
			page := readHealthFindingsHTTP(t, current.Handler(), fixtures[organization].Base, "all")
			if len(page.Items) != 1 || page.Items[0].ResolvedAt == nil {
				t.Fatalf("concurrent shared feature changed tenant findings: organization=%s page=%+v", organization, page)
			}
		}
	})

	t.Run("completed clipped cycle advances freshness while storage failure withholds it", func(t *testing.T) {
		clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
		details := newCountingDetails()
		current := hubfixture.Open(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: details, Clock: clock.Now}))
		maintainer := testHealthMaintainer(current)
		organization := hubfixture.Primary
		clipped := hubfixture.NewNative(t, current, organization, "Example clipped health source")
		healthy := hubfixture.NewNative(t, current, organization, "Example healthy health source")
		if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
			project, err := writer.ProjectRecord(t.Context(), clipped.Project.ID)
			if err != nil {
				return err
			}
			project.Core.RequireDependencies = true
			if _, err = writer.UpdateProjectRecord(t.Context(), project); err != nil {
				return err
			}
			for number := int64(1); number <= 201; number++ {
				if _, err := writer.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: clipped.Project.ID, NativeID: tracker.NativeWorkItemID(fmt.Sprintf("wi_clipped_%03d", number)), Number: number, Title: "Example completed item", WorkflowStateName: new("Done")}); err != nil {
					return err
				}
			}
			project, err = writer.ProjectRecord(t.Context(), healthy.Project.ID)
			if err != nil {
				return err
			}
			project.Settings.RepositoryEnabled = true
			project.Settings.Repository = "example-org/example-project"
			project.Settings.CheckoutRepository = project.Settings.Repository
			if _, err = writer.UpdateProjectRecord(t.Context(), project); err != nil {
				return err
			}
			_, err = writer.(healthstore.ScheduledWriter).RecordHealthScheduledReport(t.Context(), healthstore.ScheduledReport{OrganizationID: organization, ProjectID: healthy.Project.ID, RecordedAt: clock.Now().Add(-7 * time.Hour), ScheduledValidationReport: gate.ScheduledValidationReport{Repository: "example-org/example-project", RunID: "1001", RunAttempt: "1", RunURL: "https://github.com/example-org/example-project/actions/runs/1001/attempts/1", HeadSHA: strings.Repeat("a", 40), Conclusion: "success"}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
		ctx := budget.Context(t.Context(), tenant)
		old := healthsignals.NewFinding("dependency_hold", "flow", "project", string(clipped.Project.ID), "Example previous observed hold", "Inspect", []string{string(clipped.Project.ID)}, healthsignals.Evidence{Reason: "previous_observation"})
		if err := maintainer.PublishEvaluationScope(ctx, organization, clock.Now(), []healthsignals.Finding{old}, healthsignals.EvaluationScope{Projects: map[tracker.ProjectID]bool{clipped.Project.ID: true}, Fingerprints: map[string]bool{old.Fingerprint: true}}); err != nil {
			t.Fatal(err)
		}
		feature := current.Service.HealthPageMaintenanceFeature()
		read := func(fixture hubfixture.Native) healthsignals.FindingsPage {
			t.Helper()
			return readHealthFindingsHTTP(t, current.Handler(), fixture.Base, "all")
		}
		clock.Advance(time.Second)
		for range 20 {
			if outcome, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil || !outcome.Progress || outcome.Items != budget.Items {
				t.Fatalf("health composite step outcome=%+v err=%v: it may make durable source progress and reserves the whole envelope", outcome, err)
			}
		}
		clippedPage, healthyPage := read(clipped), read(healthy)
		if clippedPage.LastTickAt == nil || !clippedPage.LastTickAt.Equal(clock.Now()) || healthyPage.LastTickAt == nil || !healthyPage.LastTickAt.Equal(clock.Now()) {
			t.Fatalf("unequal phase lengths or clipping withheld completed cycle: clipped=%+v healthy=%+v", clippedPage, healthyPage)
		}
		if !slices.ContainsFunc(clippedPage.BaselineUnavailable, func(gap healthsignals.BaselineUnavailable) bool { return gap.Signal == "dependency_hold" }) || !slices.ContainsFunc(clippedPage.Items, func(finding healthsignals.Finding) bool {
			return finding.Fingerprint == old.Fingerprint && finding.ResolvedAt == nil
		}) {
			t.Fatalf("clipped dependency lost unavailable truth or resolved unexamined finding: %+v", clippedPage)
		}
		if !slices.ContainsFunc(healthyPage.Items, func(finding healthsignals.Finding) bool {
			return finding.Signal == "dead_man" && finding.ResolvedAt == nil
		}) {
			t.Fatalf("healthy project did not publish beside clipped input: %+v", healthyPage)
		}

		issue := healthy.Create(t, "Example running health source")
		var item corestore.WorkItem
		var lease leasestore.Lease
		if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
			var err error
			item, err = writer.WorkItem(t.Context(), healthy.Project.ID, issue.WorkItemID)
			if err != nil {
				return err
			}
			if err := writer.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "health_machine", Hostname: "example", Capacity: 1, Version: "example"}); err != nil {
				return err
			}
			lease, err = writer.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: "health_machine", SessionID: "health_session", LeaseID: "health_lease", TTL: time.Hour})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(tracker.CollaborationEvent{ID: "health_run_started", OrganizationID: organization, ProjectID: healthy.Project.ID, AggregateID: issue.WorkItemID, AggregateSequence: item.EventSequence + 1, Type: "run.started", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "health_machine"}, RecordedAt: clock.Now(), Data: tracker.CollaborationData{Revision: issue.Revision, Run: &tracker.NativeRunData{AttemptID: "health_attempt", RunID: "health_run", LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken), MachineID: "health_machine", SessionID: lease.SessionID, PolicyID: hubfixture.Policy().ID, Sequence: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		event, err := eventstore.NewContent(details).PrepareEvent(t.Context(), organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		reference := eventstore.Reference(event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes)
		if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
			_, err := writer.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: "health_attempt", Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, RunID: "health_run", Sequence: 1, Status: "running", StartedAt: clock.Now(), PayloadObjectKey: reference.Key, PayloadReference: reference})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		retained := healthsignals.NewFinding("retry_storm", "flow", "work_item", string(issue.WorkItemID), "Example previously observed retry condition", "Inspect", []string{string(healthy.Project.ID)}, healthsignals.Evidence{Reason: "previous_observation"})
		if err := maintainer.PublishEvaluationScope(budget.Context(t.Context(), tenant), organization, clock.Now(), []healthsignals.Finding{retained}, healthsignals.EvaluationScope{Projects: map[tracker.ProjectID]bool{healthy.Project.ID: true}, Fingerprints: map[string]bool{retained.Fingerprint: true}}); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"attempt before first event", "missing immutable object"} {
			if kind == "missing immutable object" {
				if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error { _, err := writer.AppendEvent(t.Context(), event); return err }); err != nil {
					t.Fatal(err)
				}
				details.mu.Lock()
				delete(details.data, event.PayloadObjectKey)
				details.keyReads = map[string]int{}
				details.mu.Unlock()
			}
			clock.Advance(healthsignals.Interval)
			source, err := maintainer.ReadProjectSource(budget.Context(t.Context(), tenant), organization, healthy.Project.ID, "", clock.Now())
			if err != nil {
				t.Fatalf("%s failed an otherwise healthy project: %v", kind, err)
			}
			if source.AttemptsKnown || len(source.Diagnostics.AttemptRecords) != 1 || (source.Diagnostics.AttemptRecords[0].Event.ID == "") != (kind == "attempt before first event") {
				t.Fatalf("%s lost current unknown attempt metadata: %+v", kind, source)
			}
			for range 20 {
				if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
					t.Fatalf("%s failed observation cycle: %v", kind, err)
				}
			}
			healthyPage = read(healthy)
			if healthyPage.LastTickAt == nil || !healthyPage.LastTickAt.Equal(clock.Now()) || !slices.ContainsFunc(healthyPage.BaselineUnavailable, func(gap healthsignals.BaselineUnavailable) bool { return gap.Signal == "runner_setup_failures" }) || !slices.ContainsFunc(healthyPage.Items, func(finding healthsignals.Finding) bool {
				return finding.Fingerprint == retained.Fingerprint && finding.ResolvedAt == nil
			}) || !slices.ContainsFunc(healthyPage.Items, func(finding healthsignals.Finding) bool {
				return finding.Signal == "dead_man" && finding.ResolvedAt == nil
			}) {
				t.Fatalf("%s froze tick, discarded healthy output, or lost unavailable truth: %+v", kind, healthyPage)
			}
			if kind == "missing immutable object" {
				details.mu.Lock()
				reads := details.keyReads[event.PayloadObjectKey]
				details.mu.Unlock()
				if reads == 0 {
					t.Fatal("missing-object case never read its actual selected immutable object")
				}
			}
		}
		clippedPage = read(clipped)
		completed := *clippedPage.LastTickAt
		clock.Advance(healthsignals.Interval)
		details.mu.Lock()
		details.fail = true
		details.mu.Unlock()
		failures := 0
		for range 20 {
			if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
				failures++
			}
		}
		after := read(clipped)
		if failures == 0 || after.LastTickAt == nil || !after.LastTickAt.Equal(completed) {
			t.Fatalf("storage error falsely advanced completed cycle: failures=%d page=%+v", failures, after)
		}
	})
	t.Run("conversation-only wait retires beyond unresolved prefix", func(t *testing.T) {
		clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
		current := hubfixture.Open(t, hubfixture.Config{RunDetails: newCountingDetails(), Clock: clock.Now})
		maintainer := testHealthMaintainer(current)
		organizations := []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary}
		fixtures := map[tracker.OrganizationID]hubfixture.Native{}
		for _, organization := range organizations {
			fixtures[organization] = hubfixture.NewNative(t, current, organization, "Example conversation health")
			filler := hubfixture.NewNative(t, current, organization, "Example other question project")
			if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
				if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "health_wait_owner", Name: "Example owner", Hash: "health_wait_hash_" + string(organization), Fingerprint: "health_wait_fingerprint_" + string(organization), Scope: "operator", Kind: "service", ProjectAccess: "selected", CreatedAt: clock.Now(), UpdatedAt: clock.Now()}); err != nil {
					return err
				}
				row, err := writer.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: organization, ProjectID: filler.Project.ID, ID: "conv_00000000000000000000000000000001", OwnerPrincipalID: "health_wait_owner", Origin: "user", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, ExecutionContinuation: true, CreatedAt: clock.Now().Add(-time.Hour), UpdatedAt: clock.Now()})
				if err != nil {
					return err
				}
				for number := 1; number <= 201; number++ {
					q := conversation.Question{ID: fmt.Sprintf("q_%032x", number), ConversationID: row.ID, Status: conversation.QuestionUnknown, Prompts: []conversation.Prompt{{ID: "example", Question: "Example question", FreeText: true}}, CreatedAt: clock.Now().Add(-time.Hour), UpdatedAt: clock.Now()}
					if err := writer.UpsertQuestion(t.Context(), conversationstore.Question{OrganizationID: organization, ConversationID: row.ID, Question: q}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
		read := func(organization tracker.OrganizationID) healthsignals.FindingsPage {
			t.Helper()
			return readHealthFindingsHTTP(t, current.Handler(), fixtures[organization].Base, "all")
		}
		for index, kind := range []string{"answered", "settled", "archived", "deleted", "expired"} {
			conversationID := fmt.Sprintf("conv_%032x", 1000+index)
			questionID := fmt.Sprintf("q_%032x", 1000+index)
			for _, organization := range organizations {
				fixture := fixtures[organization]
				if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
					if _, err := writer.CreateConversation(t.Context(), conversationstore.Conversation{OrganizationID: organization, ProjectID: fixture.Project.ID, ID: conversationID, OwnerPrincipalID: "health_wait_owner", Origin: "user", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive, ExecutionContinuation: true, CreatedAt: clock.Now().Add(-time.Hour), UpdatedAt: clock.Now()}); err != nil {
						return err
					}
					return writer.UpsertQuestion(t.Context(), conversationstore.Question{OrganizationID: organization, ConversationID: conversationID, Question: conversation.Question{ID: questionID, ConversationID: conversationID, Status: conversation.QuestionUnknown, Prompts: []conversation.Prompt{{ID: "example", Question: "Example question", FreeText: true}}, CreatedAt: clock.Now().Add(-time.Hour), UpdatedAt: clock.Now()}})
				}); err != nil {
					t.Fatal(err)
				}
				tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
				ctx := budget.Context(t.Context(), tenant)
				var afterConversation, afterQuestion string
				for range 5 {
					if err := maintainer.MaintainQuestions(ctx, organization, &afterConversation, &afterQuestion, hubmaintenance.ItemLimit); err != nil {
						t.Fatal(err)
					}
				}
				page := read(organization)
				if len(page.Items) != 1 || page.Items[0].Subject.Kind != "project" || page.Items[0].Subject.ID != string(fixture.Project.ID) || page.Items[0].ResolvedAt != nil {
					t.Fatalf("unknown conversation-only question did not publish project wait: kind=%s organization=%s page=%+v", kind, organization, page)
				}
			}
			for position, organization := range organizations {
				if err := current.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
					row, err := writer.Conversation(t.Context(), fixtures[organization].Project.ID, conversationID)
					if err != nil {
						return err
					}
					switch kind {
					case "answered", "expired":
						question, err := writer.Question(t.Context(), conversationID, questionID)
						if err != nil {
							return err
						}
						question.UpdatedAt = clock.Now()
						if kind == "answered" {
							question.Status = conversation.QuestionAnswered
						} else {
							question.ExpiresAt = new(clock.Now().Add(-time.Microsecond))
						}
						return writer.UpsertQuestion(t.Context(), question)
					case "settled":
						row.Status = conversation.StatusSettled
					case "archived":
						row.Archived = true
					case "deleted":
						return writer.(conversationstore.RemovalWriter).DeleteConversation(t.Context(), fixtures[organization].Project.ID, conversationID, clock.Now())
					}
					row.UpdatedAt = clock.Now()
					_, err = writer.UpdateConversation(t.Context(), row, row.Revision)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
				ctx := budget.Context(t.Context(), tenant)
				var after string
				var proof healthsignals.ProjectWaitCursor
				for range 12 {
					if err := maintainer.MaintainRetiredSubjects(ctx, organization, &after, &proof, hubmaintenance.ItemLimit); err != nil {
						t.Fatal(err)
					}
				}
				page := read(organization)
				if len(page.Items) != 1 || page.Items[0].ResolvedAt == nil {
					t.Fatalf("conversation-only wait remained after current question retired: kind=%s organization=%s page=%+v", kind, organization, page)
				}
				if position == 0 {
					untouched := read(organizations[1])
					if len(untouched.Items) != 1 || untouched.Items[0].ResolvedAt != nil {
						t.Fatalf("one tenant retired another tenant wait: kind=%s page=%+v", kind, untouched)
					}
				}
			}
		}
	})

	t.Run("repeated runner setup refusals publish on partial pages, notify once on open and recovery, isolate tenants and keep claim eligibility unchanged", func(t *testing.T) {
		clock := hubtest.NewClock(time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC))
		details := newCountingDetails()
		var deliveryMu sync.Mutex
		deliveries := map[string][]string{}
		slackClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			deliveryMu.Lock()
			deliveries[req.URL.Path] = append(deliveries[req.URL.Path], string(body))
			deliveryMu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		})}
		current := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
		slackDeliverer := operatorcommands.SlackDeliveryDeps{
			Store: current.Repository,
			AccessRead: func(ctx context.Context, org tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
				return current.Repository.ReadTenant(ctx, org, corestore.Background, fn)
			},
			AccessWrite: func(ctx context.Context, org tracker.OrganizationID, fn func(tenantstore.Writer) error) error {
				return current.Repository.WriteTenant(ctx, org, corestore.Background, fn)
			},
			Now:         clock.Now,
			BasePath:    func() string { return "" },
			PublicURL:   func() string { return "https://example.detent.test" },
			Keyring:     current.Config.SecretKeys,
			HTTPClient:  slackClient,
			BusyTimeout: 5 * time.Second,
		}
		organizations := []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary}
		fixtures := map[tracker.OrganizationID]hubfixture.Native{}
		runners := map[tracker.OrganizationID]hubfixture.Runner{}
		webhookPaths := map[tracker.OrganizationID]string{
			hubfixture.Primary:   "/services/T00000001/B00000001/primarywebhooksecret000001",
			hubfixture.Secondary: "/services/T00000002/B00000002/secondarywebhooksecret0002",
		}
		for _, org := range organizations {
			fixture := hubfixture.NewNative(t, current, org, "Example runner setup refusals")
			fixtures[org] = fixture
			r := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			r.Enroll(t)
			r.ReportCapacity(t)
			runners[org] = r
			envelope, err := current.Config.SecretKeys.Seal([]byte("https://hooks.slack.com"+webhookPaths[org]), accessstore.SecretAAD(org, "", operatorcommands.SlackWebhookSecret))
			if err != nil {
				t.Fatal(err)
			}
			if err := current.Repository.WriteSlack(t.Context(), org, corestore.Serving, func(w postgres.SlackWriter) error {
				if _, err := w.CreateSlackIntegration(t.Context(), postgres.CreateSlackIntegrationInput{OrganizationID: org, ChannelName: "health", Enabled: true, UpdatedAt: clock.Now()}); err != nil {
					return err
				}
				return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: org, Kind: operatorcommands.SlackWebhookSecret, Envelope: envelope, UpdatedAt: clock.Now()}, accessstore.SecretAudit{OrganizationID: org, Kind: operatorcommands.SlackWebhookSecret, Actor: "fixture", Event: "create", KeyVersion: envelope.Version, RecordedAt: clock.Now()})
			}); err != nil {
				t.Fatal(err)
			}
		}

		recordAttempt := func(org tracker.OrganizationID, fixture hubfixture.Native, runner hubfixture.Runner, issue tracker.NativeIssue, status string, failure *tracker.NativeTerminalFailure, withEvent bool) eventstore.Event {
			t.Helper()
			var item corestore.WorkItem
			var lease leasestore.Lease
			attemptID := hubapi.NewID("attempt")
			runID := hubapi.NewID("run")
			eventID := hubapi.NewID("evt")
			leaseID := hubapi.NewID("lease")
			at := clock.Now()
			if err := current.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(writer tenantstore.Writer) error {
				var err error
				item, err = writer.WorkItem(t.Context(), fixture.Project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				lease, err = writer.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(runner.Binding.MachineID), SessionID: hubapi.NewID("session"), LeaseID: leaseID, TTL: time.Hour})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			eventType := "run.finished"
			if status == "running" {
				eventType = "run.started"
			}
			raw, err := json.Marshal(tracker.CollaborationEvent{
				ID: eventID, OrganizationID: org, ProjectID: fixture.Project.ID, AggregateID: issue.WorkItemID,
				AggregateSequence: item.EventSequence + 1, Type: eventType, SchemaVersion: 1,
				Actor: tracker.Actor{Kind: "runner", PrincipalID: string(runner.Binding.MachineID)}, RecordedAt: at,
				Data: tracker.CollaborationData{
					Revision: issue.Revision,
					Run: &tracker.NativeRunData{
						AttemptID: attemptID, RunID: runID, RunnerID: runner.Binding.RunnerID,
						LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken),
						MachineID: runner.Binding.MachineID, SessionID: lease.SessionID, PolicyID: hubfixture.Policy().ID,
						Sequence: 1, Outcome: status, TerminalFailure: failure,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			event, err := eventstore.NewContent(details).PrepareEvent(t.Context(), org, raw)
			if err != nil {
				t.Fatal(err)
			}
			ref := eventstore.Reference(event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes)
			if err := current.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(writer tenantstore.Writer) error {
				if _, err := writer.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: attemptID, Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, RunID: runID, Sequence: 1, Status: status, StartedAt: at, PayloadObjectKey: ref.Key, PayloadReference: ref}); err != nil {
					return err
				}
				if withEvent {
					if _, err := writer.AppendEvent(t.Context(), event); err != nil {
						return err
					}
				}
				_, err := writer.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "completed")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return event
		}

		claimEligible := func(org tracker.OrganizationID, projectID tracker.ProjectID, workItemID tracker.NativeWorkItemID) bool {
			t.Helper()
			eligible := false
			if err := current.Repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
				page, err := r.CandidatePage(t.Context(), claimstore.CandidateQuery{ProjectID: projectID, Scope: string(projectID), WorkItemID: workItemID, AvailableAt: clock.Now(), Limit: 1})
				if err != nil {
					return err
				}
				eligible = len(page.Items) == 1 && page.Items[0].WorkItemID == workItemID
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return eligible
		}

		primary := fixtures[hubfixture.Primary]
		primaryRunner := runners[hubfixture.Primary]
		probeIssue := primary.Create(t, "Example claim eligibility probe")
		if !claimEligible(hubfixture.Primary, primary.Project.ID, probeIssue.WorkItemID) {
			t.Fatal("probe issue was not claimable before health finding opened")
		}

		recordStartRefusal := func(org tracker.OrganizationID, fixture hubfixture.Native, runner hubfixture.Runner, issue tracker.NativeIssue, stage, signature string) {
			t.Helper()
			at := clock.Now()
			leaseID := hubapi.NewID("lease")
			if err := current.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(writer tenantstore.Writer) error {
				item, err := writer.WorkItem(t.Context(), fixture.Project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				lease, err := writer.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(runner.Binding.MachineID), SessionID: hubapi.NewID("session"), LeaseID: leaseID, TTL: time.Hour})
				if err != nil {
					return err
				}
				refusalWriter := writer.(leasestore.StartRefusalWriter)
				receipt := leasestore.StartRefusalReceipt{
					OrganizationID: org,
					ProjectID:      fixture.Project.ID,
					LeaseID:        lease.LeaseID,
					FencingToken:   lease.FencingToken,
					IssueID:        item.ID,
					WorkItemID:     issue.WorkItemID,
					RunnerID:       runner.Binding.RunnerID,
					Stage:          stage,
					Signature:      signature,
					RefusedAt:      at,
					EvidenceID:     tracker.StartRefusalEvidenceID(org, fixture.Project.ID, tracker.LeaseID(lease.LeaseID), tracker.FencingToken(lease.FencingToken)),
				}
				if _, _, err := refusalWriter.RecordLeaseStartRefusal(t.Context(), receipt); err != nil {
					return err
				}
				_, err = writer.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "released")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}

		for i := range 5 {
			issue := primary.Create(t, fmt.Sprintf("Example refused item %d", i+1))
			clock.Advance(10 * time.Second)
			recordStartRefusal(hubfixture.Primary, primary, primaryRunner, issue, tracker.StartRefusalStageProviderStart, "provider_identity_mismatch_model")
		}
		normalCancelIssue := primary.Create(t, "Example normal cancelled item")
		clock.Advance(5 * time.Second)
		recordAttempt(hubfixture.Primary, primary, primaryRunner, normalCancelIssue, "cancelled", nil, true)
		partialIssue := primary.Create(t, "Example partial attempt without event")
		clock.Advance(5 * time.Second)
		partialEvent := recordAttempt(hubfixture.Primary, primary, primaryRunner, partialIssue, "running", nil, false)

		feature := testHealthMaintainerWithSlack(current, slackDeliverer.Process).Feature()
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
		stepTenant := func(org tracker.OrganizationID, count int) {
			t.Helper()
			tenant := hubmaintenance.Tenant{Organization: string(org), Generation: 1}
			for range count {
				if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
					t.Fatalf("health step org=%s: %v", org, err)
				}
			}
		}

		clock.Advance(healthsignals.Interval)
		primaryRunner.ReportCapacity(t)
		runners[hubfixture.Secondary].ReportCapacity(t)
		stepTenant(hubfixture.Primary, 6)
		stepTenant(hubfixture.Secondary, 6)

		var wg sync.WaitGroup
		stepErrs := make(chan error, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tenant := hubmaintenance.Tenant{Organization: string(hubfixture.Primary), Generation: 1}
				_, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget)
				stepErrs <- err
			}()
		}
		wg.Wait()
		close(stepErrs)
		for err := range stepErrs {
			if err != nil {
				t.Fatalf("concurrent duplicate health step failed: %v", err)
			}
		}

		primaryPage := readHealthFindingsHTTP(t, current.Handler(), primary.Base, "all")
		var setupFindings []healthsignals.Finding
		for _, finding := range primaryPage.Items {
			if finding.Signal == "runner_setup_failures" {
				setupFindings = append(setupFindings, finding)
			}
		}
		if len(setupFindings) != 1 || setupFindings[0].ResolvedAt != nil || setupFindings[0].Subject.Kind != "runner" || setupFindings[0].Subject.ID != primaryRunner.Binding.RunnerID {
			t.Fatalf("primary runner_setup_failures findings = %+v, want 1 open finding for %s", setupFindings, primaryRunner.Binding.RunnerID)
		}
		ev := setupFindings[0].Evidence
		if ev.Counts["failures_1h"] != 5 || ev.Counts["affected_items"] != 5 || len(ev.AttemptIDs) != 0 || len(ev.WorkItemIDs) != 5 || len(ev.EventIDs) != 5 || len(ev.Signatures) != 1 || ev.Productivity == nil || ev.Productivity.LatestFailureStage != tracker.StartRefusalStageProviderStart {
			t.Fatalf("primary runner_setup_failures evidence = %+v", ev)
		}
		if !slices.ContainsFunc(primaryPage.BaselineUnavailable, func(gap healthsignals.BaselineUnavailable) bool { return gap.Signal == "runner_setup_failures" }) {
			t.Fatalf("partial attempt page lost runner_setup_failures uncertainty: %+v", primaryPage.BaselineUnavailable)
		}

		secondaryPage := readHealthFindingsHTTP(t, current.Handler(), fixtures[hubfixture.Secondary].Base, "all")
		for _, finding := range secondaryPage.Items {
			if finding.Signal == "runner_setup_failures" {
				t.Fatalf("secondary tenant saw primary runner_setup_failures finding: %+v", finding)
			}
		}

		countSetupDeliveries := func(org tracker.OrganizationID) (opened, resolved int) {
			deliveryMu.Lock()
			defer deliveryMu.Unlock()
			for _, body := range deliveries[webhookPaths[org]] {
				if !strings.Contains(body, "runner_setup_failures") {
					continue
				}
				if strings.Contains(body, "Opened") {
					opened++
				}
				if strings.Contains(body, "Resolved") {
					resolved++
				}
			}
			return opened, resolved
		}
		primaryOpened, primaryResolved := countSetupDeliveries(hubfixture.Primary)
		secondaryOpened, secondaryResolved := countSetupDeliveries(hubfixture.Secondary)
		if primaryOpened != 1 || primaryResolved != 0 || secondaryOpened != 0 || secondaryResolved != 0 {
			t.Fatalf("open deliveries primary=(%d,%d) secondary=(%d,%d), want (1,0) and (0,0)", primaryOpened, primaryResolved, secondaryOpened, secondaryResolved)
		}

		readFleetRunnerHealth := func(org tracker.OrganizationID, runnerID string) string {
			t.Helper()
			resp := current.Request(t, http.MethodGet, hubfixture.OrganizationBase(org)+"/fleet", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, resp, http.StatusOK)
			var fleet runnerops.HostedFleetResponse
			hubfixture.Decode(t, resp, &fleet)
			for _, runner := range fleet.Runners {
				if runner.ID == runnerID {
					return runner.Health
				}
			}
			t.Fatalf("runner %s missing from fleet response for %s", runnerID, org)
			return ""
		}
		if got := readFleetRunnerHealth(hubfixture.Primary, primaryRunner.Binding.RunnerID); got != "needs_attention" {
			t.Fatalf("fleet runner health while setup finding open = %q, want needs_attention", got)
		}
		if !claimEligible(hubfixture.Primary, primary.Project.ID, probeIssue.WorkItemID) {
			t.Fatal("claim eligibility changed while runner_setup_failures finding was open")
		}

		secondary := fixtures[hubfixture.Secondary]
		secondaryRunner := runners[hubfixture.Secondary]
		for i := range 3 {
			issue := secondary.Create(t, fmt.Sprintf("Example review prep cancelled %d", i+1))
			clock.Advance(10 * time.Second)
			recordAttempt(hubfixture.Secondary, secondary, secondaryRunner, issue, "cancelled", &tracker.NativeTerminalFailure{
				ObservedAt:  clock.Now(),
				Stage:       "review",
				Attribution: "instance",
				ErrorClass:  "workspace_hook",
				Error:       "review preparation failed: worktree sync refused",
			}, true)
		}
		clock.Advance(healthsignals.Interval)
		primaryRunner.ReportCapacity(t)
		secondaryRunner.ReportCapacity(t)
		stepTenant(hubfixture.Secondary, 6)
		secondaryPage = readHealthFindingsHTTP(t, current.Handler(), secondary.Base, "all")
		var secondarySetup []healthsignals.Finding
		for _, finding := range secondaryPage.Items {
			if finding.Signal == "runner_setup_failures" {
				secondarySetup = append(secondarySetup, finding)
			}
		}
		if len(secondarySetup) != 1 || secondarySetup[0].ResolvedAt != nil || secondarySetup[0].Evidence.Counts["failures_1h"] != 3 || secondarySetup[0].Evidence.Productivity == nil || secondarySetup[0].Evidence.Productivity.LatestFailureStage != "review" {
			t.Fatalf("secondary review-preparation cancellation finding = %+v", secondarySetup)
		}

		if err := current.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
			_, err := writer.AppendEvent(t.Context(), partialEvent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(10 * time.Second)
		recordAttempt(hubfixture.Primary, primary, primaryRunner, primary.Create(t, "Example recovered item"), "succeeded", nil, true)
		clock.Advance(healthsignals.Interval)
		primaryRunner.ReportCapacity(t)
		secondaryRunner.ReportCapacity(t)
		stepTenant(hubfixture.Primary, 6)
		clock.Advance(healthsignals.Interval)
		primaryRunner.ReportCapacity(t)
		stepTenant(hubfixture.Primary, 6)

		primaryAfter := readHealthFindingsHTTP(t, current.Handler(), primary.Base, "all")
		setupFindings = nil
		for _, finding := range primaryAfter.Items {
			if finding.Signal == "runner_setup_failures" {
				setupFindings = append(setupFindings, finding)
			}
		}
		if len(setupFindings) != 1 || setupFindings[0].ResolvedAt == nil {
			t.Fatalf("primary runner_setup_failures did not resolve after recovery: %+v", setupFindings)
		}
		primaryOpened, primaryResolved = countSetupDeliveries(hubfixture.Primary)
		secondaryOpened, secondaryResolved = countSetupDeliveries(hubfixture.Secondary)
		if primaryOpened != 1 || primaryResolved != 1 || secondaryOpened != 1 || secondaryResolved != 0 {
			t.Fatalf("deliveries after recovery primary=(%d,%d) secondary=(%d,%d), want (1,1) and (1,0)", primaryOpened, primaryResolved, secondaryOpened, secondaryResolved)
		}
		if got := readFleetRunnerHealth(hubfixture.Primary, primaryRunner.Binding.RunnerID); got != "online" {
			t.Fatalf("fleet runner health after recovery = %q, want online", got)
		}
		if !claimEligible(hubfixture.Primary, primary.Project.ID, probeIssue.WorkItemID) {
			t.Fatal("claim eligibility changed after runner_setup_failures finding resolved")
		}
	})

	t.Run("project-scoped cross-runner workspace_preparation refusals publish on partial pages and resolve after recovery", func(t *testing.T) {
		clock := hubtest.NewClock(time.Date(2026, 12, 4, 16, 0, 0, 0, time.UTC))
		details := newCountingDetails()
		var deliveryMu sync.Mutex
		deliveries := []string{}
		webhookPath := "/services/T00000001/B00000003/crossrunnerwebhooksecret003"
		slackClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			deliveryMu.Lock()
			if req.URL.Path == webhookPath {
				deliveries = append(deliveries, string(body))
			}
			deliveryMu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok")), Header: make(http.Header)}, nil
		})}
		current := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
		slackDeliverer := operatorcommands.SlackDeliveryDeps{
			Store: current.Repository,
			AccessRead: func(ctx context.Context, org tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
				return current.Repository.ReadTenant(ctx, org, corestore.Background, fn)
			},
			AccessWrite: func(ctx context.Context, org tracker.OrganizationID, fn func(tenantstore.Writer) error) error {
				return current.Repository.WriteTenant(ctx, org, corestore.Background, fn)
			},
			Now:         clock.Now,
			BasePath:    func() string { return "" },
			PublicURL:   func() string { return "https://example.detent.test" },
			Keyring:     current.Config.SecretKeys,
			HTTPClient:  slackClient,
			BusyTimeout: 5 * time.Second,
		}
		envelope, err := current.Config.SecretKeys.Seal([]byte("https://hooks.slack.com"+webhookPath), accessstore.SecretAAD(hubfixture.Primary, "", operatorcommands.SlackWebhookSecret))
		if err != nil {
			t.Fatal(err)
		}
		if err := current.Repository.WriteSlack(t.Context(), hubfixture.Primary, corestore.Serving, func(w postgres.SlackWriter) error {
			if _, err := w.CreateSlackIntegration(t.Context(), postgres.CreateSlackIntegrationInput{OrganizationID: hubfixture.Primary, ChannelName: "health", Enabled: true, UpdatedAt: clock.Now()}); err != nil {
				return err
			}
			return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: hubfixture.Primary, Kind: operatorcommands.SlackWebhookSecret, Envelope: envelope, UpdatedAt: clock.Now()}, accessstore.SecretAudit{OrganizationID: hubfixture.Primary, Kind: operatorcommands.SlackWebhookSecret, Actor: "fixture", Event: "create", KeyVersion: envelope.Version, RecordedAt: clock.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		fixture := hubfixture.NewNative(t, current, hubfixture.Primary, "Example cross-runner setup refusals")
		runnerA := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		runnerA.Enroll(t)
		runnerA.ReportCapacity(t)
		runnerB := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		runnerB.Enroll(t)
		runnerB.ReportCapacity(t)

		recordAttempt := func(runner hubfixture.Runner, issue tracker.NativeIssue, status string, failure *tracker.NativeTerminalFailure, withEvent bool) eventstore.Event {
			t.Helper()
			var item corestore.WorkItem
			var lease leasestore.Lease
			attemptID := hubapi.NewID("attempt")
			runID := hubapi.NewID("run")
			eventID := hubapi.NewID("evt")
			leaseID := hubapi.NewID("lease")
			at := clock.Now()
			if err := current.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
				var err error
				item, err = writer.WorkItem(t.Context(), fixture.Project.ID, issue.WorkItemID)
				if err != nil {
					return err
				}
				lease, err = writer.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(runner.Binding.MachineID), SessionID: hubapi.NewID("session"), LeaseID: leaseID, TTL: time.Hour})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			eventType := "run.finished"
			if status == "running" {
				eventType = "run.started"
			}
			raw, err := json.Marshal(tracker.CollaborationEvent{
				ID: eventID, OrganizationID: hubfixture.Primary, ProjectID: fixture.Project.ID, AggregateID: issue.WorkItemID,
				AggregateSequence: item.EventSequence + 1, Type: eventType, SchemaVersion: 1,
				Actor: tracker.Actor{Kind: "runner", PrincipalID: string(runner.Binding.MachineID)}, RecordedAt: at,
				Data: tracker.CollaborationData{
					Revision: issue.Revision,
					Run: &tracker.NativeRunData{
						AttemptID: attemptID, RunID: runID, RunnerID: runner.Binding.RunnerID,
						LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken),
						MachineID: runner.Binding.MachineID, SessionID: lease.SessionID, PolicyID: hubfixture.Policy().ID,
						Sequence: 1, Outcome: status, TerminalFailure: failure,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			event, err := eventstore.NewContent(details).PrepareEvent(t.Context(), hubfixture.Primary, raw)
			if err != nil {
				t.Fatal(err)
			}
			ref := eventstore.Reference(event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes)
			if err := current.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
				if _, err := writer.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: attemptID, Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, RunID: runID, Sequence: 1, Status: status, StartedAt: at, PayloadObjectKey: ref.Key, PayloadReference: ref}); err != nil {
					return err
				}
				if withEvent {
					if _, err := writer.AppendEvent(t.Context(), event); err != nil {
						return err
					}
				}
				_, err := writer.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "completed")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return event
		}

		for i, runner := range []hubfixture.Runner{runnerA, runnerA, runnerB} {
			issue := fixture.Create(t, fmt.Sprintf("Example shared workspace hook failure %d", i+1))
			clock.Advance(10 * time.Second)
			recordAttempt(runner, issue, "failed", &tracker.NativeTerminalFailure{
				ObservedAt:  clock.Now(),
				Stage:       "workspace_preparation",
				Attribution: "instance",
				ErrorClass:  "workspace_hook",
				Error:       "workspace hook after_create failed (exit status 1)",
			}, true)
		}
		partialIssue := fixture.Create(t, "Example partial attempt on project setup finding")
		clock.Advance(5 * time.Second)
		partialEvent := recordAttempt(runnerB, partialIssue, "running", nil, false)

		feature := testHealthMaintainerWithSlack(current, slackDeliverer.Process).Feature()
		budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
		stepPrimary := func(count int) {
			t.Helper()
			tenant := hubmaintenance.Tenant{Organization: string(hubfixture.Primary), Generation: 1}
			for range count {
				if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
					t.Fatalf("health step: %v", err)
				}
			}
		}
		countDeliveries := func() (opened, resolved int) {
			deliveryMu.Lock()
			defer deliveryMu.Unlock()
			for _, body := range deliveries {
				if !strings.Contains(body, "runner_setup_failures") {
					continue
				}
				if strings.Contains(body, "Opened") {
					opened++
				}
				if strings.Contains(body, "Resolved") {
					resolved++
				}
			}
			return opened, resolved
		}

		clock.Advance(healthsignals.Interval)
		runnerA.ReportCapacity(t)
		runnerB.ReportCapacity(t)
		stepPrimary(6)

		openPage := readHealthFindingsHTTP(t, current.Handler(), fixture.Base, "all")
		var setupFindings []healthsignals.Finding
		for _, finding := range openPage.Items {
			if finding.Signal == "runner_setup_failures" {
				setupFindings = append(setupFindings, finding)
			}
		}
		if len(setupFindings) != 1 || setupFindings[0].ResolvedAt != nil || setupFindings[0].Subject.Kind != "project" || setupFindings[0].Subject.ID != string(fixture.Project.ID) {
			t.Fatalf("project runner_setup_failures findings = %+v, want 1 open project finding for %s", setupFindings, fixture.Project.ID)
		}
		ev := setupFindings[0].Evidence
		if ev.Counts["failures_1h"] != 3 || ev.Counts["affected_runners"] != 2 || ev.Counts["affected_items"] != 3 || len(ev.AttemptIDs) != 3 || len(ev.EventIDs) != 3 || len(ev.WorkItemIDs) != 3 || len(ev.Signatures) != 1 || ev.Productivity == nil || ev.Productivity.LatestFailureStage != "workspace_preparation" {
			t.Fatalf("project runner_setup_failures evidence = %+v", ev)
		}
		if !slices.ContainsFunc(openPage.BaselineUnavailable, func(gap healthsignals.BaselineUnavailable) bool { return gap.Signal == "runner_setup_failures" }) {
			t.Fatalf("partial attempt page lost project runner_setup_failures uncertainty: %+v", openPage.BaselineUnavailable)
		}
		if opened, resolved := countDeliveries(); opened != 1 || resolved != 0 {
			t.Fatalf("cross-runner open deliveries = (%d,%d), want (1,0)", opened, resolved)
		}

		if err := current.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
			_, err := writer.AppendEvent(t.Context(), partialEvent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		clock.Advance(10 * time.Second)
		recordAttempt(runnerA, fixture.Create(t, "Example shared workspace hook failure 4"), "failed", &tracker.NativeTerminalFailure{
			ObservedAt:  clock.Now(),
			Stage:       "workspace_preparation",
			Attribution: "instance",
			ErrorClass:  "workspace_hook",
			Error:       "workspace hook after_create failed (exit status 1)",
		}, true)
		clock.Advance(healthsignals.Interval)
		runnerA.ReportCapacity(t)
		runnerB.ReportCapacity(t)
		stepPrimary(6)

		escalatedPage := readHealthFindingsHTTP(t, current.Handler(), fixture.Base, "all")
		var escalatedSetup []healthsignals.Finding
		for _, finding := range escalatedPage.Items {
			if finding.Signal == "runner_setup_failures" {
				escalatedSetup = append(escalatedSetup, finding)
			}
		}
		if len(escalatedSetup) != 1 || escalatedSetup[0].ResolvedAt != nil || escalatedSetup[0].Subject.Kind != "project" || escalatedSetup[0].Subject.ID != string(fixture.Project.ID) || escalatedSetup[0].Evidence.Counts["failures_1h"] != 4 || escalatedSetup[0].Evidence.Counts["affected_runners"] != 2 {
			t.Fatalf("runner_setup_failures after runner escalation = %+v, want 1 consolidated open project finding with 4 failures across 2 runners", escalatedSetup)
		}
		if opened, resolved := countDeliveries(); opened != 1 || resolved != 0 {
			t.Fatalf("deliveries after runner escalation = (%d,%d), want (1,0) with no duplicate finding or notification", opened, resolved)
		}

		clock.Advance(10 * time.Second)
		recordAttempt(runnerB, fixture.Create(t, "Example recovered workspace preparation item B"), "succeeded", nil, true)
		clock.Advance(10 * time.Second)
		recordAttempt(runnerA, fixture.Create(t, "Example recovered workspace preparation item A"), "succeeded", nil, true)
		clock.Advance(healthsignals.Interval)
		runnerA.ReportCapacity(t)
		runnerB.ReportCapacity(t)
		stepPrimary(6)
		clock.Advance(healthsignals.Interval)
		runnerA.ReportCapacity(t)
		runnerB.ReportCapacity(t)
		stepPrimary(6)

		afterPage := readHealthFindingsHTTP(t, current.Handler(), fixture.Base, "all")
		setupFindings = nil
		for _, finding := range afterPage.Items {
			if finding.Signal == "runner_setup_failures" {
				setupFindings = append(setupFindings, finding)
			}
		}
		if len(setupFindings) != 1 || setupFindings[0].ResolvedAt == nil {
			t.Fatalf("runner_setup_failures did not resolve after recovery: %+v", setupFindings)
		}
		if opened, resolved := countDeliveries(); opened != 1 || resolved != 1 {
			t.Fatalf("deliveries after cross-runner recovery = (%d,%d), want (1,1)", opened, resolved)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestHealthMaintenanceSpriteStandbyAndRemoteCheckQueue(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: newCountingDetails(), Clock: clock.Now})
	fixture := hubfixture.NewNative(t, h, hubfixture.Primary, "Example Sprite standby health")

	normalRunner := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	normalRunner.Enroll(t)
	normalRunner.ReportCapacity(t)

	spriteRunner := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	spriteRunner.Enroll(t)
	spriteRunner.ReportCapacity(t)

	if _, err := h.Admin.ExecContext(t.Context(), `UPDATE machines SET hostname='example-sprite',sprite_name='example-sprite' WHERE organization_id=$1 AND id=$2`, hubfixture.Primary, spriteRunner.Binding.MachineID); err != nil {
		t.Fatal(err)
	}

	scheduler, err := hubmaintenance.New(maintenanceTenantRegistry{{Organization: string(hubfixture.Primary), Generation: 1}}, []hubmaintenance.Feature{h.Service.HealthPageMaintenanceFeature()})
	if err != nil {
		t.Fatal(err)
	}
	step := func(ticks int) {
		t.Helper()
		for range ticks {
			if err := scheduler.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Queue a remote check job before advancing the clock past both 2m (remote check) and 5m (heartbeat gap).
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		store, ok := writer.(leasestore.RemoteCheckJobStore)
		if !ok {
			t.Fatalf("writer %T does not implement RemoteCheckJobStore", writer)
		}
		_, err := store.SubmitRemoteCheckJob(t.Context(), fixture.Project.ID, "chk_stalled_1", tracker.RemoteCheckJobSubmitRequest{
			IdempotencyKey: "idem-stalled-1",
			HeadSHA:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			GitRef:         "refs/detent/checks/item-1",
			Command:        "make check-landing",
			RequiredOS:     "linux",
			RequiredArch:   "amd64",
		}, clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	clock.Advance(6 * time.Minute)
	step(12)

	page := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
	hasFinding := func(signal, subjectID string) (healthsignals.Finding, bool) {
		for _, item := range page.Items {
			if item.Signal == signal && item.Subject.ID == subjectID {
				return item, true
			}
		}
		return healthsignals.Finding{}, false
	}

	if _, ok := hasFinding("runner_heartbeat_gap", normalRunner.Binding.RunnerID); !ok {
		t.Fatalf("normal stale runner missing runner_heartbeat_gap: %+v", page.Items)
	}
	if f, ok := hasFinding("runner_heartbeat_gap", spriteRunner.Binding.RunnerID); ok {
		t.Fatalf("sleeping sprite with 0 leases emitted runner_heartbeat_gap: %+v", f)
	}
	if f, ok := hasFinding("remote_check_queue_stalled", string(fixture.Project.ID)); !ok || f.Evidence.Counts["queued_remote_checks"] != 1 {
		t.Fatalf("missing or wrong remote_check_queue_stalled finding: found=%v finding=%+v items=%+v", ok, f, page.Items)
	}

	// Mark Sprite wake failure and cancel the queued remote check job; advance past ScanInterval.
	if _, err := h.Admin.ExecContext(t.Context(), `UPDATE machines SET sprite_wake_failed_at=$1 WHERE organization_id=$2 AND id=$3`, clock.Now(), hubfixture.Primary, spriteRunner.Binding.MachineID); err != nil {
		t.Fatal(err)
	}
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		store, ok := writer.(leasestore.RemoteCheckJobStore)
		if !ok {
			t.Fatalf("writer %T does not implement RemoteCheckJobStore", writer)
		}
		_, err := store.CancelRemoteCheckJob(t.Context(), fixture.Project.ID, "chk_stalled_1", clock.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	clock.Advance(healthsignals.Interval)
	step(12)

	page = readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
	if f, ok := hasFinding("runner_heartbeat_gap", spriteRunner.Binding.RunnerID); !ok || f.Evidence.Reason != "sprite_wake_failed" {
		t.Fatalf("sleeping sprite with wake failure missing expected finding: found=%v finding=%+v items=%+v", ok, f, page.Items)
	}
	if f, ok := hasFinding("remote_check_queue_stalled", string(fixture.Project.ID)); ok {
		t.Fatalf("cancelled remote check job did not resolve remote_check_queue_stalled: %+v", f)
	}
}

func TestRunnerSetupFailuresResolvesWhenOnlyBaselineAttemptsArePartial(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	details := newCountingDetails()
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
	fixture := hubfixture.NewNative(t, h, hubfixture.Primary, "Example stale setup resolution")
	runner := hubfixture.PrepareRunner(t, fixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Enroll(t)
	runner.ReportCapacity(t)

	// Record one attempt with no event more than 1 hour before evaluation so baseline AttemptsKnown is false while the 1h setup window stays complete.
	oldIssue := fixture.Create(t, "Example old partial attempt")
	var item corestore.WorkItem
	var lease leasestore.Lease
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		var err error
		item, err = writer.WorkItem(t.Context(), fixture.Project.ID, oldIssue.WorkItemID)
		if err != nil {
			return err
		}
		lease, err = writer.Claim(t.Context(), leasestore.Claim{
			IssueID:          item.ID,
			ExpectedRevision: item.Revision,
			MachineID:        string(runner.Binding.MachineID),
			SessionID:        "old_partial_session",
			LeaseID:          "lease_old_partial",
			TTL:              time.Hour,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(tracker.CollaborationEvent{
		ID:                "old_partial_run_started",
		OrganizationID:    hubfixture.Primary,
		ProjectID:         fixture.Project.ID,
		AggregateID:       oldIssue.WorkItemID,
		AggregateSequence: item.EventSequence + 1,
		Type:              "run.started",
		SchemaVersion:     1,
		Actor:             tracker.Actor{Kind: "runner", PrincipalID: runner.Binding.RunnerID},
		RecordedAt:        clock.Now(),
		Data: tracker.CollaborationData{
			Revision: oldIssue.Revision,
			Run: &tracker.NativeRunData{
				AttemptID:    "att_old_partial",
				RunID:        "run_old_partial",
				LeaseID:      tracker.LeaseID(lease.LeaseID),
				FencingToken: tracker.FencingToken(lease.FencingToken),
				MachineID:    runner.Binding.MachineID,
				SessionID:    lease.SessionID,
				PolicyID:     hubfixture.Policy().ID,
				Sequence:     1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := eventstore.NewContent(details).PrepareEvent(t.Context(), hubfixture.Primary, raw)
	if err != nil {
		t.Fatal(err)
	}
	reference := eventstore.Reference(event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes)
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		if _, err := writer.RecordAttempt(t.Context(), leasestore.AttemptEvent{
			ID:               "att_old_partial",
			Fence:            leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken},
			RunID:            "run_old_partial",
			Sequence:         1,
			Status:           "failed",
			StartedAt:        clock.Now(),
			PayloadObjectKey: reference.Key,
			PayloadReference: reference,
		}); err != nil {
			return err
		}
		_, err := writer.Release(t.Context(), leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, "released")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	clock.Advance(2 * time.Hour)
	runner.ReportCapacity(t)

	// Publish an open runner_setup_failures finding (as if opened from earlier failures).
	maintainer := testHealthMaintainer(h)
	budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
	tenant := hubmaintenance.Tenant{Organization: string(hubfixture.Primary), Generation: 1}
	staleFinding := healthsignals.NewFinding(
		"runner_setup_failures",
		"instance",
		"runner",
		runner.Binding.RunnerID,
		"Workspace setup on this runner keeps failing before the provider starts.",
		"The runner operator checks the workspace hook output and the runner's repository credential.",
		[]string{string(fixture.Project.ID)},
		healthsignals.Evidence{Reason: "dispatch", Signatures: []string{"global_slot_unavailable"}},
	)
	if err := maintainer.PublishEvaluationScope(
		budget.Context(t.Context(), tenant),
		hubfixture.Primary,
		clock.Now().Add(-2*time.Hour),
		[]healthsignals.Finding{staleFinding},
		healthsignals.EvaluationScope{
			Runners:      map[string]bool{runner.Binding.RunnerID: true},
			Fingerprints: map[string]bool{staleFinding.Fingerprint: true},
		},
	); err != nil {
		t.Fatal(err)
	}

	source, err := maintainer.ReadProjectSource(budget.Context(t.Context(), tenant), hubfixture.Primary, fixture.Project.ID, runner.Binding.RunnerID, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if source.AttemptsKnown {
		t.Fatal("expected baseline AttemptsKnown=false with old missing-event attempt")
	}
	if !source.SetupAttemptsKnown {
		t.Fatal("expected SetupAttemptsKnown=true when the 1h setup window has no partial attempts")
	}

	scheduler, err := hubmaintenance.New(maintenanceTenantRegistry{{Organization: string(hubfixture.Primary), Generation: 1}}, []hubmaintenance.Feature{h.Service.HealthPageMaintenanceFeature()})
	if err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if err := scheduler.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	page := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
	for _, item := range page.Items {
		if item.Signal == "runner_setup_failures" {
			t.Fatalf("stale runner_setup_failures did not resolve with partial baseline: %+v", item)
		}
	}
}

func TestHealthDetectorRecordsTickAndResolvesTerminalWorkItemFindings(t *testing.T) {
	clock := hubtest.NewClock(time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC))
	h := hubfixture.Open(t, hubfixture.Config{Clock: clock.Now})
	fixture := hubfixture.NewNative(t, h, hubfixture.Primary, "Example health tick recovery")

	// Create three work items: one Done, one Archived, one Active (In Progress).
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		for _, item := range []corestore.WorkItem{
			{OrganizationID: hubfixture.Primary, ProjectID: fixture.Project.ID, NativeID: "wi_done_unproductive", Number: 101, Title: "Done item", WorkflowStateName: new("Done")},
			{OrganizationID: hubfixture.Primary, ProjectID: fixture.Project.ID, NativeID: "wi_archived_unproductive", Number: 102, Title: "Archived item", WorkflowStateName: new("In Progress"), Archived: true},
			{OrganizationID: hubfixture.Primary, ProjectID: fixture.Project.ID, NativeID: "wi_active_unproductive", Number: 103, Title: "Active item", WorkflowStateName: new("In Progress")},
		} {
			if _, err := writer.CreateWorkItem(t.Context(), item); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	maintainer := testHealthMaintainer(h)
	budget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
	tenant := hubmaintenance.Tenant{Organization: string(hubfixture.Primary), Generation: 1}
	openedAt := clock.Now().Add(-24 * time.Hour)

	doneUnproductive := healthsignals.NewFinding("unproductive_attempts", "human", "work_item", "wi_done_unproductive", "3 consecutive attempts ended with the same failure.", "Inspect", []string{string(fixture.Project.ID)}, healthsignals.Evidence{})
	archivedUnproductive := healthsignals.NewFinding("unproductive_attempts", "human", "work_item", "wi_archived_unproductive", "3 consecutive attempts ended with the same failure.", "Inspect", []string{string(fixture.Project.ID)}, healthsignals.Evidence{})
	activeUnproductive := healthsignals.NewFinding("unproductive_attempts", "human", "work_item", "wi_active_unproductive", "3 consecutive attempts ended with the same failure.", "Inspect", []string{string(fixture.Project.ID)}, healthsignals.Evidence{})
	doneCost := healthsignals.NewFinding("cost_anomaly", "flow", "work_item", "wi_done_unproductive", "Completed item cost exceeded baseline.", "Inspect", []string{string(fixture.Project.ID)}, healthsignals.Evidence{})

	for _, finding := range []healthsignals.Finding{doneUnproductive, archivedUnproductive, activeUnproductive, doneCost} {
		if err := maintainer.PublishEvaluationScope(
			budget.Context(t.Context(), tenant),
			hubfixture.Primary,
			openedAt,
			[]healthsignals.Finding{finding},
			healthsignals.EvaluationScope{
				Projects:     map[tracker.ProjectID]bool{fixture.Project.ID: true},
				Fingerprints: map[string]bool{finding.Fingerprint: true},
			},
		); err != nil {
			t.Fatal(err)
		}
	}

	// Verify MaintainRetiredSubjects resolves Done/Archived unproductive_attempts
	// while preserving Active unproductive_attempts and Done cost_anomaly.
	var after string
	var wait healthsignals.ProjectWaitCursor
	if err := maintainer.MaintainRetiredSubjects(budget.Context(t.Context(), tenant), hubfixture.Primary, &after, &wait, hubmaintenance.ItemLimit); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if _, err := maintainer.MaintainPage(budget.Context(t.Context(), tenant), hubfixture.Primary); err != nil {
			t.Fatal(err)
		}
	}

	retiredPage := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
	retiredOpen := map[string]bool{}
	for _, item := range retiredPage.Items {
		retiredOpen[item.Fingerprint] = true
	}
	if retiredOpen[doneUnproductive.Fingerprint] {
		t.Error("expected unproductive_attempts on Done work item to auto-resolve")
	}
	if retiredOpen[archivedUnproductive.Fingerprint] {
		t.Error("expected unproductive_attempts on Archived work item to auto-resolve")
	}
	if !retiredOpen[activeUnproductive.Fingerprint] {
		t.Error("expected unproductive_attempts on Active work item to remain open during retired-subject sweep")
	}
	if !retiredOpen[doneCost.Fingerprint] {
		t.Error("expected cost_anomaly on Done work item to remain open")
	}

	// Run the full health maintenance scheduler and confirm last_tick_at is persisted.
	scheduler, err := hubmaintenance.New(maintenanceTenantRegistry{{Organization: string(hubfixture.Primary), Generation: 1}}, []hubmaintenance.Feature{h.Service.HealthPageMaintenanceFeature()})
	if err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if err := scheduler.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	page := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
	if page.LastTickAt == nil || !page.LastTickAt.Equal(clock.Now()) {
		t.Fatalf("last_tick_at = %v, want %v", page.LastTickAt, clock.Now())
	}
}

func TestHealthDetectorResilienceMultiTenantAndStaleAlert(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC))
	details := newCountingDetails()
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
	primary := hubfixture.NewNative(t, h, hubfixture.Primary, "Example Primary")
	secondary := hubfixture.NewNative(t, h, hubfixture.Secondary, "Example Secondary")

	// Seed a corrupt immutable attempt event on primary to verify checksum_mismatch does not wedge LastTickAt.
	issue := primary.Create(t, "Example corrupt object attempt")
	var item corestore.WorkItem
	var lease leasestore.Lease
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		var err error
		item, err = writer.WorkItem(t.Context(), primary.Project.ID, issue.WorkItemID)
		if err != nil {
			return err
		}
		if err := writer.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: hubfixture.Primary, ID: "corrupt_machine", Hostname: "example", Capacity: 1, Version: "example"}); err != nil {
			return err
		}
		lease, err = writer.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: "corrupt_machine", SessionID: "corrupt_session", LeaseID: "corrupt_lease", TTL: time.Hour})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(tracker.CollaborationEvent{
		ID:                "corrupt_run_started",
		OrganizationID:    hubfixture.Primary,
		ProjectID:         primary.Project.ID,
		AggregateID:       issue.WorkItemID,
		AggregateSequence: item.EventSequence + 1,
		Type:              "run.started",
		SchemaVersion:     1,
		Actor:             tracker.Actor{Kind: "runner", PrincipalID: "corrupt_machine"},
		RecordedAt:        clock.Now(),
		Data: tracker.CollaborationData{
			Revision: issue.Revision,
			Run: &tracker.NativeRunData{
				AttemptID:    "corrupt_attempt",
				RunID:        "corrupt_run",
				LeaseID:      tracker.LeaseID(lease.LeaseID),
				FencingToken: tracker.FencingToken(lease.FencingToken),
				MachineID:    "corrupt_machine",
				SessionID:    lease.SessionID,
				PolicyID:     hubfixture.Policy().ID,
				Sequence:     1,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := eventstore.NewContent(details).PrepareEvent(t.Context(), hubfixture.Primary, raw)
	if err != nil {
		t.Fatal(err)
	}
	reference := eventstore.Reference(event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes)
	if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
		if _, err := writer.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: "corrupt_attempt", Fence: leasestore.Fence{LeaseID: lease.LeaseID, FencingToken: lease.FencingToken}, RunID: "corrupt_run", Sequence: 1, Status: "running", StartedAt: clock.Now(), PayloadObjectKey: reference.Key, PayloadReference: reference}); err != nil {
			return err
		}
		_, err := writer.AppendEvent(t.Context(), event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	details.mu.Lock()
	details.corrupt[event.PayloadObjectKey] = true
	details.mu.Unlock()

	feature := h.Service.HealthPageMaintenanceFeature()
	if feature.Bytes >= hubmaintenance.ByteLimit {
		t.Fatalf("health-pages byte budget %d monopolizes entire tick envelope (%d)", feature.Bytes, hubmaintenance.ByteLimit)
	}
	registry := maintenanceTenantRegistry{
		{Organization: string(hubfixture.Primary), Generation: 1},
		{Organization: string(hubfixture.Secondary), Generation: 1},
	}
	scheduler, err := hubmaintenance.New(registry, []hubmaintenance.Feature{feature})
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if err := scheduler.Tick(t.Context()); err != nil {
			t.Fatalf("health scheduler tick failed on corrupt object: %v", err)
		}
	}
	for _, fixture := range []hubfixture.Native{primary, secondary} {
		page := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
		if page.LastTickAt == nil || !page.LastTickAt.Equal(clock.Now()) {
			t.Fatalf("org %s last_tick_at = %v, want %v", fixture.Organization(), page.LastTickAt, clock.Now())
		}
		if slices.ContainsFunc(page.Items, func(f healthsignals.Finding) bool { return f.Signal == "health_detector_stale" }) {
			t.Fatalf("fresh detector reported stale finding: %+v", page.Items)
		}
	}

	// Advance past stale threshold without ticking and verify health_detector_stale is surfaced.
	clock.Advance(healthsignals.DetectorStaleWindow + time.Minute)
	for _, fixture := range []hubfixture.Native{primary, secondary} {
		stalePage := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
		if !slices.ContainsFunc(stalePage.Items, func(f healthsignals.Finding) bool {
			return f.Signal == "health_detector_stale" && f.Subject.Kind == "project" && f.Subject.ID == string(fixture.Project.ID)
		}) {
			t.Fatalf("stale detector did not surface health_detector_stale for %s: %+v", fixture.Organization(), stalePage.Items)
		}
	}

	// Tick again and verify health_detector_stale clears.
	for range 6 {
		if err := scheduler.Tick(t.Context()); err != nil {
			t.Fatalf("recovery health scheduler tick failed: %v", err)
		}
	}
	for _, fixture := range []hubfixture.Native{primary, secondary} {
		recoveredPage := readHealthFindingsHTTP(t, h.Handler(), fixture.Base, "open")
		if recoveredPage.LastTickAt == nil || !recoveredPage.LastTickAt.Equal(clock.Now()) {
			t.Fatalf("recovered org %s last_tick_at = %v, want %v", fixture.Organization(), recoveredPage.LastTickAt, clock.Now())
		}
		if slices.ContainsFunc(recoveredPage.Items, func(f healthsignals.Finding) bool { return f.Signal == "health_detector_stale" }) {
			t.Fatalf("recovered detector still reported stale finding: %+v", recoveredPage.Items)
		}
	}
}

type byteBudgetOnceDetails struct {
	attachment.DetailStore
	remaining atomic.Int32
}

func (d *byteBudgetOnceDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if d.remaining.Add(-1) >= 0 {
		return nil, hubmaintenance.ErrByteBudget
	}
	return d.DetailStore.ReadDetail(ctx, organization, ref)
}

func TestHealthPageMaintenanceDefersWaitItemsOnByteBudgetExhaustion(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC))
	base := newCountingDetails()
	details := &byteBudgetOnceDetails{DetailStore: base}
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
	primary := hubfixture.NewNative(t, h, hubfixture.Primary, "Example Primary")
	primary.Create(t, "Example budgeted wait item")

	details.remaining.Store(1)
	feature := h.Service.HealthPageMaintenanceFeature()
	registry := maintenanceTenantRegistry{
		{Organization: string(hubfixture.Primary), Generation: 1},
	}
	scheduler, err := hubmaintenance.New(registry, []hubmaintenance.Feature{feature})
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := scheduler.Tick(t.Context()); err != nil {
			t.Fatalf("health scheduler tick failed on byte budget exhaustion: %v", err)
		}
	}
	if got := details.remaining.Load(); got >= 0 {
		t.Fatalf("expected byte budget exhaustion to trigger at least once, remaining=%d", got)
	}
	page := readHealthFindingsHTTP(t, h.Handler(), primary.Base, "open")
	if page.LastTickAt == nil || !page.LastTickAt.Equal(clock.Now()) {
		t.Fatalf("last_tick_at = %v, want %v", page.LastTickAt, clock.Now())
	}
	if slices.ContainsFunc(page.Items, func(f healthsignals.Finding) bool { return f.Signal == "health_detector_stale" }) {
		t.Fatalf("deferred tick surfaced stale finding: %+v", page.Items)
	}
}

func TestHealthDetectorAdvancesTickDuringMultiTickCycle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		stopTicking    bool
		failDetails    bool
		wantStale      bool
		wantTickChange bool
	}{
		{
			name:           "healthy multi-tick progress stays fresh past stale window",
			wantStale:      false,
			wantTickChange: true,
		},
		{
			name:           "stopped ticking emits stale finding",
			stopTicking:    true,
			wantStale:      true,
			wantTickChange: false,
		},
		{
			name:           "storage failure withholds tick progress and emits stale finding",
			failDetails:    true,
			wantStale:      true,
			wantTickChange: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clock := hubtest.NewClock(time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC))
			details := newCountingDetails()
			h := hubfixture.Open(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: details, Clock: clock.Now}))
			primary := hubfixture.NewNative(t, h, hubfixture.Primary, "Example Multi-Tick")
			for number := 1; number <= 3; number++ {
				primary.Create(t, fmt.Sprintf("Example non-terminal item %d", number))
			}
			if err := h.Repository.WriteTenant(t.Context(), hubfixture.Primary, corestore.Serving, func(writer tenantstore.Writer) error {
				for number := int64(4); number <= 16; number++ {
					if _, err := writer.CreateWorkItem(t.Context(), corestore.WorkItem{
						OrganizationID:    hubfixture.Primary,
						ProjectID:         primary.Project.ID,
						NativeID:          tracker.NativeWorkItemID(fmt.Sprintf("wi_multitick_%03d", number)),
						Number:            number,
						Title:             "Example non-terminal item",
						WorkflowStateName: new("Todo"),
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			feature := h.Service.HealthPageMaintenanceFeature()
			tenant := hubmaintenance.Tenant{Organization: string(hubfixture.Primary), Generation: 1}
			budget := hubmaintenance.Budget{Items: 7, Bytes: hubmaintenance.ByteLimit}
			if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
				t.Fatalf("first health step failed: %v", err)
			}
			clock.Advance(healthsignals.Interval)
			if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
				t.Fatalf("second health step failed: %v", err)
			}
			initialTick := clock.Now()
			initialPage := readHealthFindingsHTTP(t, h.Handler(), primary.Base, "open")
			if initialPage.LastTickAt == nil || !initialPage.LastTickAt.Equal(initialTick) {
				t.Fatalf("initial last_tick_at = %v, want %v", initialPage.LastTickAt, initialTick)
			}

			if tc.failDetails {
				details.mu.Lock()
				details.fail = true
				details.mu.Unlock()
			}

			failures := 0
			for range 12 {
				clock.Advance(healthsignals.Interval)
				if tc.stopTicking {
					continue
				}
				if _, err := feature.Step(budget.Context(t.Context(), tenant), tenant, budget); err != nil {
					failures++
				}
			}
			if tc.failDetails && failures == 0 {
				t.Fatal("expected storage failure to return at least one step error")
			}
			if !tc.failDetails && failures > 0 {
				t.Fatalf("unexpected step failures: %d", failures)
			}

			page := readHealthFindingsHTTP(t, h.Handler(), primary.Base, "open")
			wantTick := initialTick
			if tc.wantTickChange {
				wantTick = clock.Now()
			}
			if page.LastTickAt == nil || !page.LastTickAt.Equal(wantTick) {
				t.Fatalf("last_tick_at = %v, want %v", page.LastTickAt, wantTick)
			}
			gotStale := slices.ContainsFunc(page.Items, func(f healthsignals.Finding) bool {
				return f.Signal == "health_detector_stale" && f.Subject.Kind == "project" && f.Subject.ID == string(primary.Project.ID)
			})
			if gotStale != tc.wantStale {
				t.Fatalf("health_detector_stale present = %v, want %v (items=%+v)", gotStale, tc.wantStale, page.Items)
			}
		})
	}
}
