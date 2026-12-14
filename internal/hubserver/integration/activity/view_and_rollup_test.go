package activity_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/activity"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestActivityIssuesViewAndTypicalRollups(t *testing.T) {
	t.Parallel()
	f := newActivityPostgresFixture(t, "org_activity_view_rollup")
	now := f.now
	base := now.Add(-2 * time.Hour)
	lanes := []tracker.NativeState{
		{Name: "Ideas"},
		{Name: "Ready", Dispatchable: true},
		{Name: "Build", Dispatchable: true},
		{Name: "Done", Terminal: true},
	}
	projectAlpha := tracker.ProjectID(f.createProject(t, "Example Alpha"))
	projectBeta := tracker.ProjectID(f.createProject(t, "Example Beta"))
	projectEmpty := tracker.ProjectID(f.createProject(t, "Example Empty"))
	for _, project := range []tracker.ProjectID{projectAlpha, projectBeta, projectEmpty} {
		updateWorkflowPolicyFixtureProject(
			t,
			nativeFixture{service: f.service, project: tracker.NativeProject{OrganizationID: f.organization, ID: project}},
			func(record *projectstore.Record) { record.States = lanes },
		)
	}
	runners := []string{"runner_alpha", "runner_beta"}
	operations := []string{runnerauth.Read, runnerauth.Claim, runnerauth.Events}
	if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
		for _, runner := range runners {
			machine := "machine_" + runner
			if err := w.RegisterMachine(t.Context(), leasestore.Machine{
				OrganizationID: f.organization, ID: machine, Hostname: "example", Capacity: 64, Version: "example",
			}); err != nil {
				return err
			}
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
				OrganizationID: f.organization, ID: runner, Name: runner, Hash: apikey.HashToken(runner),
				Scope: "worker", Kind: "service", NativeOnly: true, ProjectAccess: "all", CreatedAt: base, UpdatedAt: base,
			}); err != nil {
				return err
			}
			if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{
				OrganizationID: f.organization, ID: runner, RunnerID: runner, MachineID: tracker.MachineID(machine),
				TokenHash: apikey.HashToken("enroll_" + runner), Scope: "organization", Operations: operations,
				CreatedAt: base, ExpiresAt: now.Add(time.Hour), CreatedBy: "user_browser_owner",
			}); err != nil {
				return err
			}
			if err := w.RedeemRunnerEnrollment(t.Context(), runner, runner, tracker.MachineID(machine), base); err != nil {
				return err
			}
			if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{
				OrganizationID: f.organization, RunnerID: runner, MachineID: tracker.MachineID(machine),
				TokenID: runner, EnrollmentID: runner, Scope: "organization", State: "active", Operations: operations,
				CapacityLimit: 64, ReportedCapacity: 64, CreatedAt: base, ExpiresAt: now.Add(time.Hour), LastHeartbeatAt: now,
			}); err != nil {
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
		value.OrganizationID, value.SchemaVersion = f.organization, 1
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		record, err := content.PrepareEvent(t.Context(), f.organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.AppendEvent(t.Context(), record)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	type issueSpec struct {
		project      tracker.ProjectID
		nativeID     tracker.NativeWorkItemID
		number       int64
		runner       string
		readySeconds int
		buildSeconds int
		live         bool
	}
	specs := []issueSpec{
		{project: projectAlpha, nativeID: "wi_alpha_1", number: 1, runner: "runner_alpha", readySeconds: 60, buildSeconds: 120},
		{project: projectAlpha, nativeID: "wi_alpha_2", number: 2, runner: "runner_beta", readySeconds: 120, buildSeconds: 240},
		{project: projectAlpha, nativeID: "wi_alpha_live", number: 3, runner: "runner_alpha", readySeconds: 30, buildSeconds: 60, live: true},
		{project: projectBeta, nativeID: "wi_beta_1", number: 1, runner: "runner_beta", readySeconds: 90, buildSeconds: 180},
	}
	for i, spec := range specs {
		createdAt := base.Add(time.Duration(i*10) * time.Minute)
		state := "Done"
		if spec.live {
			state = "Build"
		}
		actor := tracker.Actor{Kind: "human", PrincipalID: "user_browser_owner"}
		var item corestore.WorkItem
		if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
			var err error
			item, err = w.CreateWorkItem(t.Context(), corestore.WorkItem{
				OrganizationID: f.organization, ProjectID: spec.project, NativeID: spec.nativeID,
				Number: spec.number, Title: fmt.Sprintf("Example %s", spec.nativeID), WorkflowStateName: &state,
				ActorKind: &actor.Kind, ActorPrincipalID: &actor.PrincipalID, NativeCreatedAt: createdAt, NativeUpdatedAt: now.Add(-time.Minute),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		appendEvent(tracker.CollaborationEvent{
			ID: "evt_create_" + string(spec.nativeID), ProjectID: spec.project, AggregateID: spec.nativeID,
			Type: "issue.created", Actor: actor, RecordedAt: createdAt,
		})
		buildAt := createdAt.Add(time.Duration(spec.readySeconds) * time.Second)
		appendEvent(tracker.CollaborationEvent{
			ID: "evt_build_" + string(spec.nativeID), ProjectID: spec.project, AggregateID: spec.nativeID,
			Type: "workflow.transitioned", Actor: tracker.Actor{Kind: "machine", PrincipalID: "machine_" + spec.runner},
			RecordedAt: buildAt, Data: tracker.CollaborationData{FromState: "Ready", ToState: "Build"},
		})
		doneAt := buildAt.Add(time.Duration(spec.buildSeconds) * time.Second)
		if !spec.live {
			appendEvent(tracker.CollaborationEvent{
				ID: "evt_done_" + string(spec.nativeID), ProjectID: spec.project, AggregateID: spec.nativeID,
				Type: "workflow.transitioned", Actor: tracker.Actor{Kind: "machine", PrincipalID: "machine_" + spec.runner},
				RecordedAt: doneAt, Data: tracker.CollaborationData{FromState: "Build", ToState: "Done"},
			})
		}

		f.fence++
		attemptID := "attempt_" + string(spec.nativeID)
		leaseID := "lease_" + string(spec.nativeID)
		status := "succeeded"
		releasedAt := &doneAt
		updatedAt := doneAt
		if spec.live {
			status = "running"
			releasedAt = nil
			updatedAt = now
		}
		lease := leasestore.Lease{
			OrganizationID: f.organization, LeaseID: leaseID, IssueID: item.ID,
			MachineID: "machine_" + spec.runner, SessionID: "session_" + string(spec.nativeID),
			FencingToken: f.fence, WorkItemRevision: item.Revision,
			AcquiredAt: buildAt, RenewedAt: buildAt, ExpiresAt: now.Add(time.Hour), ReleasedAt: releasedAt,
		}
		if err := f.repository.ImportCoreLease(t.Context(), postgres.CoreLeaseImport{
			Lease: lease, Receipt: f.receipt(t, "core-lease", lease.LeaseID, lease),
		}); err != nil {
			t.Fatal(err)
		}
		assignment := runnerstore.LeaseAssignment{
			OrganizationID: f.organization, LeaseID: lease.LeaseID, RunnerID: spec.runner, AssignedAt: buildAt,
		}
		if err := f.repository.ImportCoreRunnerLeaseAssignment(t.Context(), postgres.CoreRunnerLeaseAssignmentImport{
			Assignment: assignment, Receipt: f.receipt(t, "core-runner-lease-assignment", lease.LeaseID, assignment),
		}); err != nil {
			t.Fatal(err)
		}
		phase := tracker.NativePhase{StartedAt: buildAt, FinishedAt: doneAt}
		kind := "run.finished"
		if spec.live {
			phase.FinishedAt = time.Time{}
			kind = "run.observed"
		}
		run := tracker.NativeRunData{
			AttemptID: attemptID, RunID: attemptID, LeaseID: tracker.LeaseID(lease.LeaseID),
			FencingToken: tracker.FencingToken(lease.FencingToken), MachineID: tracker.MachineID(lease.MachineID),
			SessionID: lease.SessionID, Sequence: 1, RunnerID: spec.runner,
			Runtime: &tracker.NativeRuntimeObservation{
				Identity: agentidentity.Identity{Role: "code"},
				Phases:   []tracker.NativePhase{phase},
			},
		}
		if !spec.live {
			run.Outcome = status
		}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := f.service.runDetailStore().StoreDetail(t.Context(), string(f.organization), raw)
		if err != nil {
			t.Fatal(err)
		}
		attempt := leasestore.Attempt{
			OrganizationID: f.organization, ID: attemptID, IssueID: item.ID, LeaseID: lease.LeaseID,
			FencingToken: lease.FencingToken, RunID: attemptID, Sequence: 1, Status: status,
			WorkItemRevision: item.Revision, PayloadObjectKey: ref.Key, StartedAt: buildAt, UpdatedAt: updatedAt,
		}
		if err := f.repository.ImportCoreAttempt(t.Context(), postgres.CoreAttemptImport{
			Attempt: attempt, Receipt: f.receipt(t, "core-attempt", attemptID, attempt),
		}); err != nil {
			t.Fatal(err)
		}
		appendEvent(tracker.CollaborationEvent{
			ID: "event_" + attemptID, ProjectID: spec.project, AggregateID: spec.nativeID,
			Type: kind, Actor: tracker.Actor{Kind: "machine", PrincipalID: lease.MachineID},
			RecordedAt: updatedAt, Data: tracker.CollaborationData{Run: &run},
		})
	}

	getReport := func(query url.Values) operatortool.ActivityReport {
		t.Helper()
		path := "/api/v2/organizations/" + string(f.organization) + "/activity"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		response := f.page(t, "owner", path)
		requireNativeStatus(t, response, http.StatusOK)
		var out operatortool.ActivityReport
		decodeHubResponse(t, response, &out)
		return out
	}

	invalid := f.page(t, "owner", "/api/v2/organizations/"+string(f.organization)+"/activity?view=bogus")
	requireNativeStatus(t, invalid, http.StatusUnprocessableEntity)

	fullCold := getReport(nil)
	issuesCold := getReport(url.Values{"view": {"issues"}})

	if len(fullCold.Running) != 1 || len(fullCold.Finished) != 3 || len(fullCold.TypicalDurations) == 0 {
		t.Fatalf("default /activity must preserve full attempt lists and typical durations: running=%d finished=%d typical=%d", len(fullCold.Running), len(fullCold.Finished), len(fullCold.TypicalDurations))
	}
	if len(issuesCold.Running) != 0 || len(issuesCold.Finished) != 0 || len(issuesCold.TypicalDurations) != 0 {
		t.Fatalf("view=issues must omit attempt lists and attempt typical durations: running=%d finished=%d typical=%d", len(issuesCold.Running), len(issuesCold.Finished), len(issuesCold.TypicalDurations))
	}
	if !reflect.DeepEqual(issuesCold.RunningIssues, fullCold.RunningIssues) ||
		!reflect.DeepEqual(issuesCold.FinishedIssues, fullCold.FinishedIssues) ||
		!reflect.DeepEqual(issuesCold.IssueTypicalDurations, fullCold.IssueTypicalDurations) ||
		!reflect.DeepEqual(issuesCold.ChangeSequences, fullCold.ChangeSequences) ||
		!issuesCold.ObservedAt.Equal(fullCold.ObservedAt) {
		t.Fatalf("view=issues diverged from full report:\nissues=%+v\nfull=%+v", issuesCold, fullCold)
	}
	if len(issuesCold.IssueTypicalDurations) != 2 {
		t.Fatalf("expected typical durations for 2 non-empty projects, got %+v", issuesCold.IssueTypicalDurations)
	}

	for _, project := range []tracker.ProjectID{projectAlpha, projectBeta, projectEmpty} {
		if err := activity.RefreshProjectTypicalRollup(t.Context(), f.repository, f.organization, project, now); err != nil {
			t.Fatalf("RefreshProjectTypicalRollup(%s): %v", project, err)
		}
	}
	var rollupRows int
	if err := f.admin.QueryRowContext(t.Context(),
		`SELECT count(*) FROM report_activity_typical_rollups WHERE organization_id=$1 AND window_days=7`,
		f.organization,
	).Scan(&rollupRows); err != nil {
		t.Fatal(err)
	}
	if rollupRows < 3 {
		t.Fatalf("expected persisted rollup rows for all 3 projects, got %d", rollupRows)
	}

	issuesWarm := getReport(url.Values{"view": {"issues"}})
	if !reflect.DeepEqual(issuesWarm.IssueTypicalDurations, issuesCold.IssueTypicalDurations) {
		t.Fatalf("warm rollup typical durations diverged from cold fallback:\nwarm=%+v\ncold=%+v", issuesWarm.IssueTypicalDurations, issuesCold.IssueTypicalDurations)
	}
	if !reflect.DeepEqual(issuesWarm.RunningIssues, issuesCold.RunningIssues) || !reflect.DeepEqual(issuesWarm.FinishedIssues, issuesCold.FinishedIssues) {
		t.Fatalf("warm rollup issues diverged from cold fallback")
	}

	truncated := getReport(url.Values{"view": {"issues"}, "project_id": {string(projectAlpha)}, "limit": {"1"}})
	if len(truncated.FinishedIssues) != 1 || !truncated.IssuesPartial {
		t.Fatalf("limit=1 should truncate finished_issues: len=%d issues_partial=%t", len(truncated.FinishedIssues), truncated.IssuesPartial)
	}
	if len(truncated.IssueTypicalDurations) != 1 || truncated.IssueTypicalDurations[0].Total.Count != 2 || truncated.IssueTypicalDurations[0].Partial {
		t.Fatalf("warm rollup typical durations should keep full population count even when limit=1: %+v", truncated.IssueTypicalDurations)
	}

	byRunner := getReport(url.Values{"view": {"issues"}, "project_id": {string(projectAlpha)}, "runner_id": {"runner_alpha"}})
	if len(byRunner.IssueTypicalDurations) != 1 || byRunner.IssueTypicalDurations[0].Total.Count != 1 {
		t.Fatalf("runner_id filter should bypass project-wide rollup and compute runner-scoped typicals: %+v", byRunner.IssueTypicalDurations)
	}
}
