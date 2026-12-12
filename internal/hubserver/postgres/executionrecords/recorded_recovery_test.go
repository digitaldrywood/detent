package executionrecords_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRecordedRecoveryRechecksCurrentLaneAndFence(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	content := eventstore.NewContent(pgstoretest.NewHistoryObjects())
	for _, organization := range []tracker.OrganizationID{"org_first", "org_second"} {
		recovery := seedRecordedRecovery(t, repository, admin, content, organization)
		for _, test := range []struct {
			name   string
			mutate func(*leasestore.RecordedRecovery)
			edit   bool
			stop   bool
			claim  bool
			newer  bool
			want   error
		}{
			{name: "current blocked lane"},
			{name: "lease", mutate: func(r *leasestore.RecordedRecovery) { r.Attempt.LeaseID += "_different" }, want: tracker.ErrStaleFencingToken},
			{name: "fence", mutate: func(r *leasestore.RecordedRecovery) { r.Attempt.FencingToken++ }, want: tracker.ErrStaleFencingToken},
			{name: "workflow", mutate: func(r *leasestore.RecordedRecovery) { r.WorkflowObjectKey += "/changed" }, want: corestore.ErrRevisionConflict},
			{name: "workflow sequence", mutate: func(r *leasestore.RecordedRecovery) { r.WorkflowSequence++ }, want: corestore.ErrRevisionConflict},
			{name: "item changed after planning", edit: true, want: corestore.ErrRevisionConflict},
			{name: "operator stop after planning", stop: true, want: corestore.ErrRevisionConflict},
			{name: "current source after refused edit"},
			{name: "new active claim", claim: true, want: tracker.ErrStaleFencingToken},
			{name: "newer released attempt", claim: true, newer: true, want: tracker.ErrStaleFencingToken},
		} {
			t.Run(string(organization)+"/"+test.name, func(t *testing.T) {
				changed := recovery
				if test.mutate != nil {
					test.mutate(&changed)
				}
				err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.LockRelationshipGraph(t.Context()); err != nil {
						return err
					}
					if _, err := w.LockWorkItem(t.Context(), recovery.ProjectID, recovery.WorkItemID); err != nil {
						return err
					}
					if test.edit {
						value := tracker.CollaborationEvent{ID: "later_edit", OrganizationID: organization, ProjectID: recovery.ProjectID, AggregateID: recovery.WorkItemID, Type: "issue.edited", SchemaVersion: 1, Actor: pgstoretest.HistoryActor(), RecordedAt: recovery.Now, Data: tracker.CollaborationData{Revision: 3}}
						event, err := content.PrepareEvent(t.Context(), organization, pgstoretest.HistoryJSON(t, value))
						if err != nil {
							return err
						}
						if _, err := w.AppendEvent(t.Context(), event); err != nil {
							return err
						}
					}
					if test.stop {
						value := tracker.CollaborationEvent{ID: "later_stop", OrganizationID: organization, ProjectID: recovery.ProjectID, AggregateID: recovery.WorkItemID, Type: "workflow.transitioned", SchemaVersion: 1, Actor: pgstoretest.HistoryActor(), RecordedAt: recovery.Now, Data: tracker.CollaborationData{Revision: tracker.Revision(recovery.ExpectedRevision), FromState: "Blocked", ToState: "Blocked", Operation: "operator_stop"}}
						event, err := content.PrepareEvent(t.Context(), organization, pgstoretest.HistoryJSON(t, value))
						if err != nil {
							return err
						}
						if _, err := w.AppendEvent(t.Context(), event); err != nil {
							return err
						}
					}
					if test.claim {
						request := pgstoretest.LeaseClaim(1)
						request.LeaseID, request.SessionID = "new_lease", "new_session"
						lease, err := w.Claim(t.Context(), request)
						if err != nil {
							return err
						}
						if test.newer {
							data := pgstoretest.AttemptEvent(lease)
							data.Status = "succeeded"
							if _, err := w.RecordAttempt(t.Context(), data); err != nil {
								return err
							}
							if _, err := w.Release(t.Context(), pgstoretest.LeaseFence(lease), "completed"); err != nil {
								return err
							}
						}
					}
					return w.(leasestore.RecordedRecoveryWriter).AuthorizeRecordedRecovery(t.Context(), changed)
				})
				if !errors.Is(err, test.want) {
					t.Fatalf("recovery error=%v want %v", err, test.want)
				}
			})
		}
	}
}

func seedRecordedRecovery(t *testing.T, repository *postgres.Repository, admin *sql.DB, content *eventstore.Content, organization tracker.OrganizationID) leasestore.RecordedRecovery {
	t.Helper()
	pgstoretest.SeedLeaseFamily(t, repository, organization)
	lease := pgstoretest.ClaimLease(t, repository, organization, pgstoretest.LeaseClaim(1))
	for _, statement := range []string{
		`INSERT INTO project_workflow_states(organization_id,project_id,name,board_rank,terminal,dispatchable,operator_only) VALUES($1,'prj_1','Done',0,true,false,false),($1,'prj_1','Blocked',9,false,false,false)`,
		`UPDATE issues SET workflow_state_name='Blocked' WHERE organization_id=$1 AND id=1`,
		`INSERT INTO issues(organization_id,id,native_id,project_id,number,title,workflow_state_name) VALUES($1,3,'wi_dependency','prj_1',2,'Example prerequisite','Done')`,
		`INSERT INTO issue_dependencies(organization_id,dependent_project_id,dependent_issue_id,blocker_project_id,blocker_issue_id) VALUES($1,'prj_1',1,'prj_1',3)`,
	} {
		if _, err := admin.ExecContext(t.Context(), statement, organization); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := &tracker.NativeCheckpoint{Resume: "fresh_checkout", Availability: "available", Storage: "local_only", WorktreeState: "clean", ExternalEffect: "none", EffectState: "none"}
	checkpointRef, err := content.PreparePayload(t.Context(), organization, pgstoretest.HistoryJSON(t, struct {
		Checkpoint *tracker.NativeCheckpoint `json:"checkpoint"`
	}{Checkpoint: checkpoint}))
	if err != nil {
		t.Fatal(err)
	}
	var attempt leasestore.Attempt
	var lane eventstore.Event
	var row corestore.WorkItem
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		data := pgstoretest.AttemptEvent(lease)
		data.Status, data.CheckpointObjectKey = "succeeded", &checkpointRef.Key
		data.CheckpointReference = checkpointRef
		data.CheckpointPreservesSource = new(checkpoint.PreservesSource())
		var err error
		attempt, err = w.RecordAttempt(t.Context(), data)
		if err != nil {
			return err
		}
		value := tracker.CollaborationEvent{ID: "block", OrganizationID: organization, ProjectID: "prj_1", AggregateID: "wi_1", Type: "workflow.transitioned", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "example"}, RecordedAt: lease.AcquiredAt, Data: tracker.CollaborationData{Revision: 1, FromState: "Todo", ToState: "Blocked"}}
		lane, err = content.PrepareEvent(t.Context(), organization, pgstoretest.HistoryJSON(t, value))
		if err != nil {
			return err
		}
		lane, err = w.AppendEvent(t.Context(), lane)
		if err != nil {
			return err
		}
		row, err = w.WorkItem(t.Context(), "prj_1", "wi_1")
		if err != nil {
			return err
		}
		_, err = w.Release(t.Context(), pgstoretest.LeaseFence(lease), "completed")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return leasestore.RecordedRecovery{ProjectID: "prj_1", WorkItemID: "wi_1", FromState: "Blocked", IssueID: row.ID, ExpectedRevision: row.Revision, EventSequence: row.EventSequence,
		Attempt: attempt, WorkflowEventID: lane.ID, WorkflowSequence: lane.Sequence, WorkflowObjectKey: lane.PayloadObjectKey, Now: time.Now().UTC()}
}
