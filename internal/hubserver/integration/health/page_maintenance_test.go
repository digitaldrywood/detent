package health_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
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
		current := hubfixture.Open(t, hubfixture.Config{RunDetails: details, Clock: clock.Now})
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
}
