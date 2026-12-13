package activity_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/activitystore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestActivityIssueRead(t *testing.T) {
	t.Parallel()
	lanes := []tracker.NativeState{{Name: "Ideas"}, {Name: "Ready", Dispatchable: true}, {Name: "Build", Dispatchable: true}, {Name: "Waiting"}, {Name: "Shipped", Terminal: true}, {Name: "Cancelled", Terminal: true}}
	type entry struct {
		lane   string
		second int
	}
	for _, tt := range []struct {
		name                       string
		entries                    []entry
		live                       bool
		attempts                   int
		finished                   bool
		worked                     float64
		runner                     string
		reporter, expired, missing bool
		reset, missingRun          bool
	}{
		{name: "two overlapping attempts yield one running issue", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 2, worked: 80},
		{name: "live terminal candidates are deduplicated ordered and capped", entries: []entry{{"Ready", 0}, {"Shipped", 90}}, live: true, finished: true, attempts: 1, worked: 70},
		{name: "parked holding issue without live attempt omitted", entries: []entry{{"Ready", 0}, {"Waiting", 20}}, attempts: 1},
		{name: "active issue without live attempt omitted", entries: []entry{{"Ready", 0}}, attempts: 1},
		{name: "custom terminal in window with no attempts included", entries: []entry{{"Ready", 0}, {"Shipped", 90}}, finished: true},
		{name: "cancelled issue included with worked time excluding parked time", entries: []entry{{"Ready", 0}, {"Waiting", 20}, {"Cancelled", 90}}, attempts: 1, finished: true, worked: 30},
		{name: "terminal before window omitted", entries: []entry{{"Ready", 0}, {"Shipped", 10}}},
		{name: "runner filter matches a previous runner", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 2, worked: 80, runner: "runner_previous"},
		{name: "runner filter excludes other issues", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 1, runner: "runner_other"},
		{name: "reporter sees only their issue and baseline", entries: []entry{{"Ready", 0}, {"Shipped", 90}}, finished: true, attempts: 1, worked: 30, reporter: true},
		{name: "expired attempt is not live", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 1, expired: true},
		{name: "live issue remains visible without rollups", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 1, missing: true},
		{name: "reset excludes earlier attempt phases", entries: []entry{{"Ready", 0}, {"Build", 10}, {"Ideas", 20}, {"Ready", 60}, {"Build", 70}}, live: true, attempts: 2, worked: 40, reset: true},
		{name: "holding after active does not reset", entries: []entry{{"Ready", 0}, {"Waiting", 20}, {"Build", 60}}, live: true, attempts: 2, worked: 80},
		{name: "live issue without immutable run envelope has unknown worked timing", entries: []entry{{"Ready", 0}, {"Build", 20}}, live: true, attempts: 1, missingRun: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newActivityPostgresFixture(t, "org_browser_preview")
			now := f.now
			base := now.Add(-100 * time.Second)
			project := f.createProject(t, "Activity example "+tt.name)
			scope := nativeScope{organization: f.organization, project: tracker.ProjectID(project)}
			updateWorkflowPolicyFixtureProject(t, nativeFixture{service: f.service, project: tracker.NativeProject{OrganizationID: scope.organization, ID: scope.project}}, func(project *projectstore.Record) { project.States = lanes })
			identity := f.provider.Identity("reporter_0", "reporter@example.test", f.service.config.Hosted.WorkOSOrganizationID, "")
			membership, err := f.provider.CreateMembership(t.Context(), identity.Subject, identity.Hosted.OrganizationID, "reporter")
			if err != nil {
				t.Fatal(err)
			}
			if err := f.service.addHostedMember(t.Context(), identity, membership); err != nil {
				t.Fatal(err)
			}
			token, _ := browserHostedSession(t, f.service, identity)
			f.cookies["reporter"] = &http.Cookie{Name: hostedCookie, Value: token}
			operations := []string{runnerauth.Read, runnerauth.Claim, runnerauth.Events}
			if err := f.repository.WriteTenant(t.Context(), scope.organization, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: scope.organization, UserID: identity.Subject, ProjectID: scope.project}); err != nil {
					return err
				}
				if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: scope.organization, TokenID: "hosted_" + apikey.HashToken(identity.Subject)[:32], ProjectID: scope.project}); err != nil {
					return err
				}
				for _, runner := range []string{"runner_previous", "runner_current"} {
					machine := "machine_" + runner
					if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: scope.organization, ID: machine, Hostname: "example", Capacity: 64, Version: "example"}); err != nil {
						return err
					}
					if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: scope.organization, ID: runner, Name: runner, Hash: apikey.HashToken(runner), Scope: "worker", Kind: "service", NativeOnly: true, ProjectAccess: "all", CreatedAt: base, UpdatedAt: base}); err != nil {
						return err
					}
					if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: scope.organization, ID: runner, RunnerID: runner, MachineID: tracker.MachineID(machine), TokenHash: apikey.HashToken("enroll_" + runner), Scope: "organization", Operations: operations, CreatedAt: base, ExpiresAt: now.Add(time.Hour), CreatedBy: "user_browser_owner"}); err != nil {
						return err
					}
					if err := w.RedeemRunnerEnrollment(t.Context(), runner, runner, tracker.MachineID(machine), base); err != nil {
						return err
					}
					if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: scope.organization, RunnerID: runner, MachineID: tracker.MachineID(machine), TokenID: runner, EnrollmentID: runner, Scope: "organization", State: "active", Operations: operations, CapacityLimit: 64, ReportedCapacity: 64, CreatedAt: base, ExpiresAt: now.Add(time.Hour), LastHeartbeatAt: now}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			content := eventstore.NewContent(f.service.runDetailStore())
			appendEvent := func(value tracker.CollaborationEvent) {
				t.Helper()
				value.OrganizationID, value.SchemaVersion = scope.organization, 1
				if value.ProjectID == "" {
					value.ProjectID = scope.project
				}
				raw, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				record, err := content.PrepareEvent(t.Context(), scope.organization, raw)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.repository.WriteTenant(t.Context(), scope.organization, corestore.Serving, func(w tenantstore.Writer) error {
					_, err := w.AppendEvent(t.Context(), record)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			ids := []string{}
			for n := range 2 {
				id := tracker.NativeWorkItemID(fmt.Sprintf("activity_issue_%d", n))
				actor := tracker.Actor{Kind: "human", PrincipalID: fmt.Sprintf("reporter_%d", n)}
				if n == 0 {
					actor.PrincipalID = "hosted_" + apikey.HashToken(identity.Subject)[:32]
				}
				state := tt.entries[len(tt.entries)-1].lane
				updated := now
				if tt.name == "terminal before window omitted" {
					updated = base.Add(10 * time.Second)
				}
				var issue corestore.WorkItem
				if err := f.repository.WriteTenant(t.Context(), scope.organization, corestore.Serving, func(w tenantstore.Writer) error {
					var err error
					issue, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: scope.organization, ProjectID: scope.project, NativeID: id, Number: int64(n + 1), Title: fmt.Sprintf("Example issue %d", n), WorkflowStateName: &state, ActorKind: &actor.Kind, ActorPrincipalID: &actor.PrincipalID, NativeCreatedAt: base, NativeUpdatedAt: updated})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if tt.name == "terminal before window omitted" {
					if result, err := f.admin.ExecContext(t.Context(), "UPDATE issues SET terminal_entered_at=$1 WHERE organization_id=$2 AND project_id=$3 AND native_id=$4", updated, scope.organization, scope.project, id); err != nil {
						t.Fatal(err)
					} else if affected, err := result.RowsAffected(); err != nil || affected != 1 {
						t.Fatalf("old terminal fixture affected=%d error=%v", affected, err)
					}
					var terminal, storedUpdate time.Time
					if err := f.admin.QueryRowContext(t.Context(), "SELECT terminal_entered_at,native_updated_at FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3", scope.organization, scope.project, id).Scan(&terminal, &storedUpdate); err != nil {
						t.Fatal(err)
					}
					if !terminal.Equal(updated) || !storedUpdate.Equal(updated) || !terminal.Before(base.Add(50*time.Second)) {
						t.Fatalf("terminal source window setup terminal=%s updated=%s", terminal, storedUpdate)
					}
				}
				ids = append(ids, string(id))
				for i, e := range tt.entries {
					if tt.missing {
						continue
					}
					value := tracker.CollaborationEvent{ID: fmt.Sprintf("%s_transition_%d", id, i), AggregateID: id, Type: "issue.created", Actor: actor, RecordedAt: base.Add(time.Duration(e.second) * time.Second)}
					if i > 0 {
						value.Type = "workflow.transitioned"
						value.Data.FromState, value.Data.ToState = tt.entries[i-1].lane, e.lane
					}
					appendEvent(value)
				}
				for i := range tt.attempts {
					attemptID := fmt.Sprintf("activity_%s_%d_attempt", id, i)
					runner := "runner_previous"
					if i > 0 {
						runner = "runner_current"
					}
					status := "succeeded"
					end := base.Add(50 * time.Second)
					f.fence++
					lease := leasestore.Lease{OrganizationID: scope.organization, LeaseID: "lease_" + attemptID, IssueID: issue.ID, MachineID: "machine_" + runner, SessionID: "session_" + attemptID, FencingToken: f.fence, WorkItemRevision: issue.Revision, AcquiredAt: base, RenewedAt: base, ExpiresAt: now.Add(time.Hour), ReleasedAt: &end}
					if tt.live && i == tt.attempts-1 {
						status, lease.ReleasedAt = "running", nil
					}
					if tt.expired {
						lease.ExpiresAt = now.Add(-time.Second)
					}
					if err := f.repository.ImportCoreLease(t.Context(), postgres.CoreLeaseImport{Lease: lease, Receipt: f.receipt(t, "core-lease", lease.LeaseID, lease)}); err != nil {
						t.Fatal(err)
					}
					assignment := runnerstore.LeaseAssignment{OrganizationID: scope.organization, LeaseID: lease.LeaseID, RunnerID: runner, AssignedAt: base}
					if err := f.repository.ImportCoreRunnerLeaseAssignment(t.Context(), postgres.CoreRunnerLeaseAssignmentImport{Assignment: assignment, Receipt: f.receipt(t, "core-runner-lease-assignment", lease.LeaseID, assignment)}); err != nil {
						t.Fatal(err)
					}
					phase := tracker.NativePhase{StartedAt: base.Add(time.Duration(20+i*10) * time.Second), FinishedAt: end}
					if status == "running" {
						phase.FinishedAt = time.Time{}
					}
					run := tracker.NativeRunData{AttemptID: attemptID, RunID: attemptID, LeaseID: tracker.LeaseID(lease.LeaseID), FencingToken: tracker.FencingToken(lease.FencingToken), MachineID: tracker.MachineID(lease.MachineID), SessionID: lease.SessionID, Sequence: 1, RunnerID: runner, Runtime: &tracker.NativeRuntimeObservation{Identity: agentidentity.Identity{Role: "security_audit"}, Phases: []tracker.NativePhase{phase}}}
					kind := "run.observed"
					if status != "running" {
						run.Outcome, kind = status, "run.finished"
					}
					raw, err := json.Marshal(run)
					if err != nil {
						t.Fatal(err)
					}
					ref, err := f.service.runDetailStore().StoreDetail(t.Context(), string(scope.organization), raw)
					if err != nil {
						t.Fatal(err)
					}
					attempt := leasestore.Attempt{OrganizationID: scope.organization, ID: attemptID, IssueID: issue.ID, LeaseID: lease.LeaseID, FencingToken: lease.FencingToken, RunID: attemptID, Sequence: 1, Status: status, WorkItemRevision: issue.Revision, PayloadObjectKey: ref.Key, StartedAt: base, UpdatedAt: end}
					if err := f.repository.ImportCoreAttempt(t.Context(), postgres.CoreAttemptImport{Attempt: attempt, Receipt: f.receipt(t, "core-attempt", attemptID, attempt)}); err != nil {
						t.Fatal(err)
					}
					if !tt.missingRun {
						appendEvent(tracker.CollaborationEvent{ID: "event_" + attemptID, AggregateID: id, Type: kind, Actor: tracker.Actor{Kind: "machine", PrincipalID: lease.MachineID}, RecordedAt: end, Data: tracker.CollaborationData{Run: &run}})
					}
				}
			}
			connection := startupConnection(t, f.admin, "detent_runtime_v2", "")
			config, err := connection.PoolConfig()
			if err != nil {
				t.Fatal(err)
			}
			pgtransport.Configure(config)
			config.MaxConns = 3
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			reader, err := postgres.NewRepository(t.Context(), pool, postgres.PoolConfig{MaxConnections: 3, ServingConnections: 2, BackgroundConnections: 1})
			if err != nil {
				pool.Close()
				t.Fatal(err)
			}
			originalTenant, originalAccess, originalPostgres := f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.database.postgres
			t.Cleanup(func() {
				f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.database.postgres = originalTenant, originalAccess, originalPostgres
				if err := reader.Close(); err != nil {
					t.Error(err)
				}
			})
			f.service.config.TenantRepository, f.service.config.AccessRepository, f.service.database.postgres = reader, reader, reader
			if tt.live && tt.finished {
				slices.Sort(ids)
				for _, newer := range []bool{false, true} {
					stamp := now
					if newer {
						stamp = stamp.Add(time.Second)
					}
					if result, err := f.admin.ExecContext(t.Context(), `UPDATE issues SET native_updated_at=$1 WHERE organization_id=$2 AND project_id=$3 AND native_id=$4`, stamp, scope.organization, scope.project, ids[1]); err != nil {
						t.Fatal(err)
					} else if affected, err := result.RowsAffected(); err != nil || affected != 1 {
						t.Fatalf("ranking timestamp fixture affected=%d error=%v", affected, err)
					}
					for _, limit := range []int{1, 2, 3} {
						var got activitystore.Snapshot
						if err := reader.ReadTenant(t.Context(), scope.organization, corestore.Serving, func(r tenantstore.Reader) error {
							var err error
							got, err = r.(activitystore.Reader).ActivitySnapshot(t.Context(), activitystore.Filter{Projects: []tracker.ProjectID{scope.project}, From: base, To: now, Now: now, Limit: limit})
							return err
						}); err != nil {
							t.Fatal(err)
						}
						want := slices.Clone(ids)
						if newer {
							slices.Reverse(want)
						}
						want = want[:min(len(want), limit)]
						var actual []string
						for _, candidate := range got.Issues {
							actual = append(actual, string(candidate.WorkItemID))
						}
						if !slices.Equal(actual, want) {
							t.Fatalf("newer=%t limit=%d candidates=%v want=%v", newer, limit, actual, want)
						}
						query := url.Values{"project_id": {project}, "limit": {fmt.Sprint(limit)}, "from": {base.Format(time.RFC3339Nano)}, "to": {now.Format(time.RFC3339Nano)}}
						response := f.page(t, "owner", "/api/v2/organizations/"+string(scope.organization)+"/activity?"+query.Encode())
						requireNativeStatus(t, response, http.StatusOK)
						var page operatortool.ActivityReport
						decodeHubResponse(t, response, &page)
						actual = nil
						for _, issue := range page.RunningIssues {
							actual = append(actual, issue.WorkItemID)
						}
						liveWant := slices.Clone(ids)
						if newer {
							slices.Reverse(liveWant)
						}
						if !slices.Equal(actual, liveWant) || len(page.FinishedIssues) != 0 {
							t.Fatalf("newer=%t limit=%d public candidates=%v want=%v finished=%v", newer, limit, actual, liveWant, page.FinishedIssues)
						}
					}
				}
			}

			if tt.live && tt.finished {
				t.Run("HTTP limit caps finished work while older live work stays visible", func(t *testing.T) {
					otherProject := tracker.ProjectID("project_activity_terminal")
					otherID := tracker.NativeWorkItemID("activity_recent_terminal")
					state, kind := "Shipped", "human"
					var actor string
					if err := f.repository.WriteTenant(t.Context(), scope.organization, corestore.Serving, func(w tenantstore.Writer) error {
						if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: scope.organization, ID: otherProject, Name: "Recent terminal project", Profile: "native"}, States: lanes}); err != nil {
							return err
						}
						member, err := w.AccessMember(t.Context(), "user_browser_owner")
						if err != nil {
							return err
						}
						actor = member.PrincipalID
						if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: scope.organization, UserID: member.UserID, ProjectID: otherProject, CanWrite: true}); err != nil {
							return err
						}
						if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: scope.organization, TokenID: actor, ProjectID: otherProject}); err != nil {
							return err
						}
						_, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: scope.organization, ProjectID: otherProject, NativeID: otherID, Number: 1, Title: "Recent terminal item", WorkflowStateName: &state, ActorKind: &kind, ActorPrincipalID: &actor, NativeCreatedAt: base, NativeUpdatedAt: now.Add(2 * time.Second)})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					appendEvent(tracker.CollaborationEvent{ID: "recent_terminal_created", ProjectID: otherProject, AggregateID: otherID, Type: "issue.created", Actor: tracker.Actor{Kind: kind, PrincipalID: actor}, RecordedAt: base})
					appendEvent(tracker.CollaborationEvent{ID: "recent_terminal_finished", ProjectID: otherProject, AggregateID: otherID, Type: "workflow.transitioned", Actor: tracker.Actor{Kind: kind, PrincipalID: actor}, RecordedAt: base.Add(90 * time.Second), Data: tracker.CollaborationData{FromState: "Ready", ToState: state}})
					var selected activitystore.Snapshot
					if err := reader.ReadTenant(t.Context(), scope.organization, corestore.Serving, func(r tenantstore.Reader) error {
						var err error
						selected, err = r.(activitystore.Reader).ActivitySnapshot(t.Context(), activitystore.Filter{Projects: []tracker.ProjectID{scope.project, otherProject}, From: base, To: now, Now: now, Limit: 1})
						return err
					}); err != nil {
						t.Fatal(err)
					}
					if len(selected.Issues) != 1 || selected.Issues[0].WorkItemID != otherID || !selected.IssuesPartial {
						t.Fatalf("bounded owner cohort lost newest-first selection: %+v", selected)
					}
					query := url.Values{"limit": {"1"}, "from": {base.Format(time.RFC3339Nano)}, "to": {now.Format(time.RFC3339Nano)}}
					response := f.page(t, "owner", "/api/v2/organizations/"+string(scope.organization)+"/activity?"+query.Encode())
					requireNativeStatus(t, response, http.StatusOK)
					var page operatortool.ActivityReport
					decodeHubResponse(t, response, &page)
					var live []string
					for _, issue := range page.RunningIssues {
						live = append(live, issue.WorkItemID)
					}
					want := slices.Clone(ids)
					slices.Reverse(want)
					if !slices.Equal(live, want) || len(page.FinishedIssues) != 1 || page.FinishedIssues[0].WorkItemID != string(otherID) {
						t.Fatalf("HTTP request limit hid live work: live=%v want=%v finished=%v", live, want, page.FinishedIssues)
					}
				})
			}

			query := url.Values{"project_id": {project}, "limit": {"100"}, "from": {base.Add(50 * time.Second).Format(time.RFC3339Nano)}, "to": {now.Format(time.RFC3339Nano)}, "runner_id": {tt.runner}}
			account := "owner"
			if tt.reporter {
				account = "reporter"
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v2/organizations/"+string(scope.organization)+"/activity?"+query.Encode(), nil)
			request.AddCookie(f.cookies[account])
			response := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(response, request)
			requireNativeStatus(t, response, http.StatusOK)
			var out operatortool.ActivityReport
			decodeHubResponse(t, response, &out)

			rows := out.RunningIssues
			want := 0
			if tt.live && !tt.expired && tt.runner != "runner_other" {
				want = 2
			}
			if tt.reporter {
				want = 1
			}
			if tt.finished {
				if !tt.live {
					rows = out.FinishedIssues
				}
				want = 2
				if tt.reporter {
					want = 1
				}
				if out.IssueTypicalDurations[0].Total.Count != want || out.IssueTypicalDurations[0].Total.P50Seconds != 90 {
					t.Fatalf("baseline=%+v", out.IssueTypicalDurations)
				}
			}
			if len(rows) != want || !tt.finished && len(out.FinishedIssues) != 0 || !tt.live && len(out.RunningIssues) != 0 {
				t.Fatalf("running=%+v finished=%+v", out.RunningIssues, out.FinishedIssues)
			}
			for _, row := range rows {
				if tt.missingRun && (!row.Partial || !out.IssuesPartial) {
					t.Fatalf("missing run envelope presented complete worked timing: row=%+v report_partial=%t", row, out.IssuesPartial)
				}
				if tt.missing && (!row.ClockStartedAt.IsZero() || !row.Partial) {
					t.Fatalf("missing timing=%+v", row)
				}
				if !reflect.DeepEqual([]string{row.Lanes[0].Name, row.Lanes[1].Name}, []string{"Ready", "Build"}) || row.WorkedSeconds != tt.worked {
					t.Fatalf("row=%+v", row)
				}
				if tt.reset && (row.TotalSeconds != 40 || row.ClockStartedAt.Sub(base).Seconds() != 60) {
					t.Fatalf("reset=%+v", row)
				}
				if tt.attempts == 2 && !tt.reset && (len(row.RunnerIDs) != 2 || len(row.WorkedByRole) != 1 || row.WorkedByRole[0].Attempts != 2 || row.RunnerID != "runner_current") {
					t.Fatalf("work=%+v", row)
				}
			}
			if tt.name == "custom terminal in window with no attempts included" {
				t.Run("as-of sequence order and history sentinel", func(t *testing.T) {
					item := ids[0]
					var issueID int64
					if err := f.admin.QueryRowContext(t.Context(), "SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3", scope.organization, scope.project, item).Scan(&issueID); err != nil {
						t.Fatal(err)
					}
					_, err := f.admin.ExecContext(t.Context(), `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
 SELECT organization_id,project_id,work_item_id,id||'_history_'||n,1000+n,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,
 CASE WHEN n<=48 THEN $4::timestamptz-n*interval '1 second' ELSE $4::timestamptz+interval '1 hour' END,
 payload_object_key,payload_sha256,payload_bytes,payload_content_bytes FROM collaboration_events CROSS JOIN generate_series(1,2000) AS history(n)
 WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND type='workflow.transitioned'`, scope.organization, scope.project, item, now)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.admin.ExecContext(t.Context(), `INSERT INTO collaboration_events(organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,from_state,to_state,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
 SELECT organization_id,project_id,work_item_id,id||'_comment_'||n,100000+n,'comment.created',schema_version,actor_kind,actor_principal_id,from_state,to_state,$4::timestamptz-interval '2 hours'-n*interval '1 second',
 payload_object_key,payload_sha256,payload_bytes,payload_content_bytes FROM collaboration_events CROSS JOIN generate_series(1,5000) AS volume(n)
 WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND type='workflow.transitioned' AND sequence<1000`, scope.organization, scope.project, item, now)
					if err != nil {
						t.Fatal(err)
					}
					for _, test := range []struct {
						cutoff      time.Time
						newest      int64
						transitions int
						clipped     bool
					}{
						{now, 1048, 49, false},
						{now.Add(time.Hour), 3000, 50, true},
					} {
						ctx := t.Context()
						var snapshot activitystore.Snapshot
						if err := reader.ReadTenantSnapshot(ctx, scope.organization, corestore.Serving, func(r tenantstore.Reader) error {
							var err error
							snapshot, err = r.(activitystore.Reader).ActivitySnapshot(ctx, activitystore.Filter{Projects: []tracker.ProjectID{scope.project}, From: base, To: now, Now: test.cutoff, Limit: activitystore.IssuePopulationLimit})
							return err
						}); err != nil {
							t.Fatal(err)
						}
						var sequences []int64
						for _, event := range snapshot.Transitions {
							if event.IssueID == issueID {
								sequences = append(sequences, event.Sequence)
							}
						}
						if len(sequences) != test.transitions || sequences[0] != test.newest || sequences[1] != test.newest-1 || snapshot.Created[issueID] == test.clipped || snapshot.IssuesPartial != test.clipped {
							t.Fatalf("cutoff=%v sequences=%v created=%v partial=%v", test.cutoff, sequences, snapshot.Created[issueID], snapshot.IssuesPartial)
						}
					}
				})
			}
		})
	}
}

func TestActivityObjectLimitUsesProjectedTiming(t *testing.T) {
	t.Parallel()
	f := newActivityPostgresFixture(t, "org_object_limit_projected")
	now := f.now
	content := eventstore.NewContent(f.service.runDetailStore())
	const finishedCount = activitystore.ObjectLimit + 8
	const liveCount = 2

	for i := range finishedCount {
		issue := f.issue(t, f.project, fmt.Sprintf("Finished item %d", i))
		finishedAt := now.Add(-time.Duration(finishedCount-i+1) * time.Minute)
		startedAt := finishedAt.Add(-time.Minute)
		runtime := &tracker.NativeRuntimeObservation{
			Phase:    "implement",
			Identity: agentidentity.Configured("codex", "codex", "", "code", "a", "openai", "high", "", startedAt),
			Phases:   []tracker.NativePhase{{Name: "implement", StartedAt: startedAt, FinishedAt: finishedAt}},
		}
		f.storeAttempt(t, issue, fmt.Sprintf("projected_finished_%02d", i), "succeeded", startedAt, finishedAt, runtime, true)
		raw, err := json.Marshal(tracker.CollaborationEvent{
			ID:             fmt.Sprintf("projected_done_%02d", i),
			OrganizationID: f.organization,
			ProjectID:      issue.ProjectID,
			AggregateID:    issue.NativeID,
			Type:           "workflow.transitioned",
			SchemaVersion:  1,
			Actor:          tracker.Actor{Kind: "human", PrincipalID: "user_browser_owner"},
			RecordedAt:     finishedAt,
			Data:           tracker.CollaborationData{FromState: "Todo", ToState: "Done"},
		})
		if err != nil {
			t.Fatal(err)
		}
		event, err := content.PrepareEvent(t.Context(), f.organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.AppendEvent(t.Context(), event)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.ExecContext(t.Context(), `UPDATE issues SET workflow_state_name='Done',native_updated_at=$1,terminal_entered_at=$1 WHERE organization_id=$2 AND id=$3`, finishedAt, f.organization, issue.ID); err != nil {
			t.Fatal(err)
		}
	}

	livePhases := [][]tracker.NativePhase{
		{{Name: "implement", StartedAt: now.Add(-2 * time.Minute)}},
		{
			{Name: "prepare", StartedAt: now.Add(-2 * time.Minute), FinishedAt: now.Add(-90 * time.Second)},
			{Name: "implement", StartedAt: now.Add(-60 * time.Second)},
		},
	}
	for i := range liveCount {
		issue := f.issue(t, f.project, fmt.Sprintf("Live item %d", i))
		startedAt := now.Add(-2 * time.Minute)
		runtime := &tracker.NativeRuntimeObservation{
			Phase:    "implement",
			Identity: agentidentity.Configured("codex", "codex", "", "code", "a", "openai", "high", "", startedAt),
			Phases:   livePhases[i],
		}
		f.storeAttempt(t, issue, fmt.Sprintf("projected_live_%02d", i), "running", startedAt, now.Add(-time.Second), runtime, true)
	}

	var objectReads atomic.Int64
	details := f.service.runDetailStore().(*memoryRunDetails)
	details.mu.Lock()
	prevRead := details.beforeRead
	details.beforeRead = func(context.Context) error {
		objectReads.Add(1)
		return nil
	}
	details.mu.Unlock()
	response := f.page(t, "owner", "/api/v2/organizations/"+string(f.organization)+"/activity?limit=100")
	details.mu.Lock()
	details.beforeRead = prevRead
	details.mu.Unlock()
	requireNativeStatus(t, response, http.StatusOK)
	var report operatortool.ActivityReport
	decodeHubResponse(t, response, &report)
	if got := objectReads.Load(); got != 0 {
		t.Fatalf("object reads for healthy org with %d live and %d finished projected attempts = %d, want 0", liveCount, finishedCount, got)
	}

	if report.Partial || report.IssuesPartial {
		t.Fatalf("healthy org above ObjectLimit marked partial: partial=%t issues_partial=%t", report.Partial, report.IssuesPartial)
	}
	if len(report.RunningIssues) != liveCount || len(report.FinishedIssues) != finishedCount {
		t.Fatalf("issues running=%d finished=%d, want %d/%d", len(report.RunningIssues), len(report.FinishedIssues), liveCount, finishedCount)
	}
	if len(report.Running) != liveCount || len(report.Finished) != finishedCount {
		t.Fatalf("attempts running=%d finished=%d, want %d/%d", len(report.Running), len(report.Finished), liveCount, finishedCount)
	}
	wantLive := map[string]struct {
		stageStarted time.Time
		elapsed      float64
		worked       float64
	}{
		"projected_live_00": {stageStarted: now.Add(-2 * time.Minute), elapsed: 120, worked: 120},
		"projected_live_01": {stageStarted: now.Add(-60 * time.Second), elapsed: 60, worked: 90},
	}
	wantLiveByTitle := map[string]float64{
		"Live item 0": 120,
		"Live item 1": 90,
	}
	for _, attempt := range report.Running {
		want, ok := wantLive[attempt.AttemptID]
		if !ok {
			t.Fatalf("unexpected running attempt: %+v", attempt)
		}
		if attempt.Partial || attempt.Stage != "code" || attempt.Phase != "implement" || attempt.StageStartedAt == nil || !attempt.StageStartedAt.Equal(want.stageStarted) || attempt.StageElapsedSeconds == nil || *attempt.StageElapsedSeconds != want.elapsed {
			t.Fatalf("live attempt %s projected timing mismatch: %+v", attempt.AttemptID, attempt)
		}
	}
	for _, issue := range report.RunningIssues {
		wantWorked, ok := wantLiveByTitle[issue.Title]
		if !ok {
			t.Fatalf("unexpected running issue: %+v", issue)
		}
		if issue.Partial || !issue.WorkedRunning || issue.WorkedSeconds != wantWorked || len(issue.WorkedByRole) != 1 || issue.WorkedByRole[0].Role != "code" || issue.WorkedByRole[0].Seconds != wantWorked {
			t.Fatalf("live issue %q projected work mismatch: %+v", issue.Title, issue)
		}
	}
	for _, issue := range report.FinishedIssues {
		if issue.Partial || issue.WorkedSeconds != 60 || len(issue.WorkedByRole) != 1 || issue.WorkedByRole[0].Role != "code" || issue.WorkedByRole[0].Seconds != 60 {
			t.Fatalf("finished issue beyond ObjectLimit lost projected timing: %+v", issue)
		}
	}
	projectedFinishedCount := 0
	for _, attempt := range report.Finished {
		if attempt.Partial || attempt.Stage != "code" || attempt.StageDurationSeconds == nil || *attempt.StageDurationSeconds != 60 {
			t.Fatalf("finished attempt beyond ObjectLimit lost projected timing: %+v", attempt)
		}
		if attempt.StageStartedAt == nil {
			projectedFinishedCount++
		}
	}
	if projectedFinishedCount != finishedCount {
		t.Fatalf("projected finished attempts without fabricated StageStartedAt = %d, want %d", projectedFinishedCount, finishedCount)
	}

	t.Run("unprojected live attempt falls back to object store and corrupt run detail marks partial without 500", func(t *testing.T) {
		if _, err := f.admin.ExecContext(t.Context(), `UPDATE report_event_facts SET phase_timing_live='',phase_started_at=NULL WHERE organization_id=$1 AND event_id='event_projected_live_00'`, f.organization); err != nil {
			t.Fatal(err)
		}
		var fallbackReads atomic.Int64
		details := f.service.runDetailStore().(*memoryRunDetails)
		details.mu.Lock()
		prev := details.beforeRead
		details.beforeRead = func(context.Context) error {
			fallbackReads.Add(1)
			return nil
		}
		details.mu.Unlock()
		t.Cleanup(func() {
			details.mu.Lock()
			details.beforeRead = prev
			details.mu.Unlock()
		})
		resp := f.page(t, "owner", "/api/v2/organizations/"+string(f.organization)+"/activity?limit=100")
		requireNativeStatus(t, resp, http.StatusOK)
		var recovered operatortool.ActivityReport
		decodeHubResponse(t, resp, &recovered)
		if got := fallbackReads.Load(); got != 1 {
			t.Fatalf("fallback object reads for 1 unprojected live attempt = %d, want 1", got)
		}
		if recovered.Partial || recovered.IssuesPartial {
			t.Fatalf("unprojected live attempt fallback marked partial: partial=%t issues_partial=%t", recovered.Partial, recovered.IssuesPartial)
		}

		details.mu.Lock()
		details.beforeRead = func(context.Context) error { return artifact.ErrIntegrity }
		details.mu.Unlock()
		resp = f.page(t, "owner", "/api/v2/organizations/"+string(f.organization)+"/activity?limit=100")
		requireNativeStatus(t, resp, http.StatusOK)
		var degraded operatortool.ActivityReport
		decodeHubResponse(t, resp, &degraded)
		if !degraded.IssuesPartial {
			t.Fatalf("corrupt run detail did not mark issues_partial: %+v", degraded)
		}
	})

	t.Run("future-dated run event is not treated as object-budget skip", func(t *testing.T) {
		isolated := newActivityPostgresFixture(t, "org_future_event_not_budget_skip")
		issue := isolated.issue(t, isolated.project, "Future event item")
		finishedAt := isolated.now.Add(-time.Minute)
		startedAt := finishedAt.Add(-time.Minute)
		runtime := &tracker.NativeRuntimeObservation{
			Phase:    "implement",
			Identity: agentidentity.Configured("codex", "codex", "", "code", "a", "openai", "high", "", startedAt),
			Phases:   []tracker.NativePhase{{Name: "implement", StartedAt: startedAt, FinishedAt: finishedAt}},
		}
		stored := isolated.storeAttempt(t, issue, "future_event_attempt", "succeeded", startedAt, finishedAt, runtime, false)
		raw, err := json.Marshal(tracker.CollaborationEvent{
			ID:             "event_future_event_attempt",
			OrganizationID: isolated.organization,
			ProjectID:      issue.ProjectID,
			AggregateID:    issue.NativeID,
			Type:           "run.finished",
			SchemaVersion:  1,
			Actor:          tracker.Actor{Kind: "machine", PrincipalID: "machine_browser_preview"},
			RecordedAt:     isolated.now.Add(time.Hour),
			Data:           tracker.CollaborationData{Run: &stored.data},
		})
		if err != nil {
			t.Fatal(err)
		}
		futureEvent, err := eventstore.NewContent(isolated.service.runDetailStore()).PrepareEvent(t.Context(), isolated.organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := isolated.repository.WriteTenant(t.Context(), isolated.organization, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.AppendEvent(t.Context(), futureEvent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		resp := isolated.page(t, "owner", "/api/v2/organizations/"+string(isolated.organization)+"/activity?limit=100")
		requireNativeStatus(t, resp, http.StatusOK)
		var got operatortool.ActivityReport
		decodeHubResponse(t, resp, &got)
		if len(got.Finished) != 1 || !got.Finished[0].Partial || !got.Partial || len(got.TypicalDurations) != 0 {
			t.Fatalf("future-dated run event treated as complete via DB projection: %+v", got)
		}
	})

	t.Run("future-dated run event beyond ObjectLimit does not return complete projected timing", func(t *testing.T) {
		isolated := newActivityPostgresFixture(t, "org_future_event_beyond_limit")
		futureIssue := isolated.issue(t, isolated.project, "Older future-event item")
		olderFinishedAt := isolated.now.Add(-time.Duration(activitystore.ObjectLimit+5) * time.Minute)
		olderStartedAt := olderFinishedAt.Add(-time.Minute)
		olderRuntime := &tracker.NativeRuntimeObservation{
			Phase:    "implement",
			Identity: agentidentity.Configured("codex", "codex", "", "code", "a", "openai", "high", "", olderStartedAt),
			Phases:   []tracker.NativePhase{{Name: "implement", StartedAt: olderStartedAt, FinishedAt: olderFinishedAt}},
		}
		stored := isolated.storeAttempt(t, futureIssue, "future_beyond_limit_attempt", "succeeded", olderStartedAt, olderFinishedAt, olderRuntime, false)
		raw, err := json.Marshal(tracker.CollaborationEvent{
			ID:             "event_future_beyond_limit_attempt",
			OrganizationID: isolated.organization,
			ProjectID:      futureIssue.ProjectID,
			AggregateID:    futureIssue.NativeID,
			Type:           "run.finished",
			SchemaVersion:  1,
			Actor:          tracker.Actor{Kind: "machine", PrincipalID: "machine_browser_preview"},
			RecordedAt:     isolated.now.Add(time.Hour),
			Data:           tracker.CollaborationData{Run: &stored.data},
		})
		if err != nil {
			t.Fatal(err)
		}
		futureEvent, err := eventstore.NewContent(isolated.service.runDetailStore()).PrepareEvent(t.Context(), isolated.organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := isolated.repository.WriteTenant(t.Context(), isolated.organization, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.AppendEvent(t.Context(), futureEvent)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for i := range activitystore.ObjectLimit {
			issue := isolated.issue(t, isolated.project, fmt.Sprintf("Newer item %d", i))
			finishedAt := isolated.now.Add(-time.Duration(activitystore.ObjectLimit-i) * time.Minute)
			startedAt := finishedAt.Add(-time.Minute)
			runtime := &tracker.NativeRuntimeObservation{
				Phase:    "implement",
				Identity: agentidentity.Configured("codex", "codex", "", "code", "a", "openai", "high", "", startedAt),
				Phases:   []tracker.NativePhase{{Name: "implement", StartedAt: startedAt, FinishedAt: finishedAt}},
			}
			isolated.storeAttempt(t, issue, fmt.Sprintf("newer_attempt_%02d", i), "succeeded", startedAt, finishedAt, runtime, true)
		}
		resp := isolated.page(t, "owner", "/api/v2/organizations/"+string(isolated.organization)+"/activity?limit=100")
		requireNativeStatus(t, resp, http.StatusOK)
		var got operatortool.ActivityReport
		decodeHubResponse(t, resp, &got)
		if len(got.Finished) != activitystore.ObjectLimit+1 || !got.Partial {
			t.Fatalf("expected %d finished attempts with report.Partial=true, got len=%d partial=%t", activitystore.ObjectLimit+1, len(got.Finished), got.Partial)
		}
		found := false
		for _, attempt := range got.Finished {
			if attempt.AttemptID == "future_beyond_limit_attempt" {
				found = true
				if !attempt.Partial {
					t.Fatalf("future-dated attempt beyond ObjectLimit marked complete: %+v", attempt)
				}
			}
		}
		if !found {
			t.Fatal("future_beyond_limit_attempt missing from finished attempts")
		}
		if len(got.TypicalDurations) != 1 || got.TypicalDurations[0].Count != activitystore.ObjectLimit {
			t.Fatalf("future-dated sample leaked into TypicalDurations: %+v", got.TypicalDurations)
		}
	})
}
