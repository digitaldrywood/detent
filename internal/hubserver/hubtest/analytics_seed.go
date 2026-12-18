package hubtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func HistoryJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func PrepareAnalyticsWorkItem(t *testing.T, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, id string, number int, title, body, state string, at time.Time) (tracker.NativeIssue, func(tenantstore.Writer) error, func(tenantstore.Writer) error) {
	t.Helper()
	id = string(project) + "-" + id
	issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: organization, ProjectID: project, WorkItemID: tracker.NativeWorkItemID(id), Number: number, Revision: 1}, Title: title, Body: body, State: state, Type: "bug", Actor: tracker.Actor{Kind: "human", PrincipalID: "example"}, CreatedAt: at, UpdatedAt: at, LastActivityAt: at}
	content := eventstore.NewContent(details)
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	bodyReceipt, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: organization}, rawBody)
	if err != nil {
		t.Fatal(err)
	}
	version, err := content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: organization, ProjectID: project, WorkItemID: issue.WorkItemID, RecordID: id, Revision: 1}, HistoryJSON(t, issue))
	if err != nil {
		t.Fatal(err)
	}
	event, err := content.PrepareEvent(t.Context(), organization, HistoryJSON(t, tracker.CollaborationEvent{ID: "created-" + id, OrganizationID: organization, ProjectID: project, AggregateID: issue.WorkItemID, Type: "issue.created", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: at, Data: tracker.CollaborationData{Revision: 1}}))
	if err != nil {
		t.Fatal(err)
	}
	return issue, func(w tenantstore.Writer) error {
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: issue.WorkItemID, Number: int64(number), Revision: 1, Title: title, IssueType: issue.Type, BodyObjectKey: &bodyReceipt.PayloadObjectKey, WorkflowStateName: &state, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID, CreatedAt: at, UpdatedAt: at, NativeCreatedAt: at, NativeUpdatedAt: at, LastActivityAt: at}); err != nil {
				return err
			}
			if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
				return err
			}
			return w.BindDoctorProposalIdentities(t.Context(), corestore.DoctorProposalIdentityBinding{OrganizationID: organization, ProjectID: project, WorkItemID: issue.WorkItemID, Revision: version.Revision, VersionSHA256: version.PayloadSHA256, Identities: postgres.DeriveDoctorProposalIdentities(body)})
		}, func(w tenantstore.Writer) error {
			_, err := w.AppendEvent(t.Context(), event)
			return err
		}
}

func SeedAnalyticsWorkItem(t *testing.T, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, id string, number int, title, body, state string, at time.Time) tracker.NativeIssue {
	t.Helper()
	issue, create, created := PrepareAnalyticsWorkItem(t, details, organization, project, id, number, title, body, state, at)
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := create(w); err != nil {
			return err
		}
		return created(w)
	}); err != nil {
		t.Fatal(err)
	}
	return issue
}

func SeedAnalyticsChange(t *testing.T, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, id string, at time.Time, landing *tracker.ChangeLanding) (tracker.ChangeRequest, tracker.ChangeVersion) {
	t.Helper()
	actor := tracker.Actor{Kind: "human", PrincipalID: "example"}
	version := tracker.ChangeVersion{ChangeVersionInput: tracker.ChangeVersionInput{HeadSHA: strings.Repeat("b", 40), PolicyID: "example-policy"}, ID: "version-" + id, ChangeID: id, Number: 1, Actor: actor, CreatedAt: at}
	change := tracker.ChangeRequest{ID: id, OrganizationID: organization, ProjectID: project, WorkItemID: item, Revision: 1, Title: id, CurrentVersion: version.ID, CreatedAt: at, UpdatedAt: at}
	if landing != nil {
		copy := *landing
		copy.VersionID, copy.HeadSHA = version.ID, version.HeadSHA
		change.Landed = &copy
	}
	content := eventstore.NewContent(details)
	changeRow, err := content.PrepareChange(t.Context(), organization, HistoryJSON(t, change))
	if err != nil {
		t.Fatal(err)
	}
	versionRow, err := content.PrepareVersion(t.Context(), organization, HistoryJSON(t, version))
	if err != nil {
		t.Fatal(err)
	}
	var frozen eventstore.VersionLanding
	if change.Landed != nil {
		frozen, err = content.PrepareVersionLanding(t.Context(), eventstore.VersionLanding{OrganizationID: organization, ProjectID: project, WorkItemID: item, ChangeID: id, VersionID: version.ID}, *change.Landed)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.CreateChange(t.Context(), changeRow); err != nil {
			return err
		}
		if _, err := w.CreateVersion(t.Context(), versionRow); err != nil {
			return err
		}
		if change.Landed != nil {
			return w.RecordVersionLanding(t.Context(), frozen)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return change, version
}

func SeedAnalyticsAttempt(t *testing.T, db *sql.DB, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, id, status string, started, recorded time.Time, data tracker.NativeRunData, malformedPhases ...bool) eventstore.Event {
	t.Helper()
	data.AttemptID, data.RunID, data.Sequence, data.Outcome = id, "run-"+id, 1, status
	eventType := "run.finished"
	var releasedAt any = recorded
	if status == "running" {
		eventType, data.Outcome, releasedAt = "run.started", "", nil
	}
	historicalMalformed := len(malformedPhases) > 0 && malformedPhases[0]
	if historicalMalformed {
		runtime := tracker.NativeRuntimeObservation{}
		if data.Runtime != nil {
			runtime = *data.Runtime
		}
		runtime.Phases = nil
		data.Runtime = &runtime
	}
	content := eventstore.NewContent(details)
	event, err := content.PrepareEvent(t.Context(), organization, HistoryJSON(t, tracker.CollaborationEvent{ID: "event-" + id, OrganizationID: organization, ProjectID: project, AggregateID: item, Type: eventType, SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "analytics-fixture"}, RecordedAt: recorded, Data: tracker.CollaborationData{Run: &data}}))
	if err != nil {
		t.Fatal(err)
	}
	if historicalMalformed {
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(HistoryJSON(t, tracker.CollaborationEvent{ID: event.ID, OrganizationID: organization, ProjectID: project, AggregateID: item, Type: event.Type, SchemaVersion: 1, Actor: tracker.Actor{Kind: event.ActorKind, PrincipalID: event.ActorPrincipalID}, RecordedAt: recorded, Data: tracker.CollaborationData{Run: &data}}), &envelope); err != nil {
			t.Fatal(err)
		}
		var fields, run, runtime map[string]json.RawMessage
		if err := json.Unmarshal(envelope["data"], &fields); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(fields["run"], &run); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(run["runtime"], &runtime); err != nil {
			t.Fatal(err)
		}
		runtime["phases"] = json.RawMessage(`"malformed"`)
		run["runtime"] = HistoryJSON(t, runtime)
		fields["run"] = HistoryJSON(t, run)
		envelope["data"] = HistoryJSON(t, fields)
		ref, err := content.PreparePayload(t.Context(), organization, HistoryJSON(t, envelope))
		if err != nil {
			t.Fatal(err)
		}
		event.PayloadObjectKey, event.PayloadSHA256, event.PayloadBytes, event.PayloadContentBytes = ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize
	}
	var issueID int64
	if err := db.QueryRowContext(t.Context(), "SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3", organization, project, item).Scan(&issueID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO machines(organization_id,id,hostname,version,capacity,last_heartbeat_at,registered_at,updated_at) VALUES($1,'analytics-fixture','example','example',1,$2,$2,$2) ON CONFLICT(organization_id,id) DO NOTHING`, organization, started); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO native_attempt_runs(organization_id,run_id,issue_id) VALUES($1,$2,$3)", organization, data.RunID, issueID); err != nil {
		t.Fatal(err)
	}
	var fence int64
	if err := db.QueryRowContext(t.Context(), `INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at) VALUES($1,$2,$3,'analytics-fixture',$4,1,$5,$5,$6,$7) RETURNING fencing_token`, organization, "lease-"+id, issueID, "session-"+id, started, recorded.Add(time.Hour), releasedAt).Scan(&fence); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO native_attempts(organization_id,project_id,id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,started_at_submicro_ns,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,1,$8,1,1,$9,$10,$11,$12)`, organization, project, id, issueID, "lease-"+id, fence, data.RunID, status, event.PayloadObjectKey, started.Truncate(time.Microsecond), started.Nanosecond()%1000, recorded); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error { _, err := w.AppendEvent(t.Context(), event); return err }); err != nil {
		t.Fatal(err)
	}
	return event
}

func AppendAnalyticsEvent(t *testing.T, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, kind string, data tracker.CollaborationData, at time.Time) eventstore.Event {
	t.Helper()
	row, err := eventstore.NewContent(details).PrepareEvent(t.Context(), organization, HistoryJSON(t, tracker.CollaborationEvent{ID: hubapi.NewID("event"), OrganizationID: organization, ProjectID: project, AggregateID: item, Type: kind, SchemaVersion: 1, Actor: tracker.Actor{Kind: "human", PrincipalID: "example"}, RecordedAt: at, Data: data}))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		var err error
		row, err = w.AppendEvent(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

func TransitionAnalyticsWorkItem(t *testing.T, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, target string, at time.Time) {
	t.Helper()
	var row corestore.WorkItem
	var version eventstore.CollaborationVersion
	if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		row, err = r.WorkItem(t.Context(), project, item)
		if err != nil {
			return err
		}
		version, err = r.CollaborationVersion(t.Context(), string(item), row.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	content := eventstore.NewContent(details)
	rawVersion, err := content.CollaborationVersion(t.Context(), version)
	if err != nil {
		t.Fatal(err)
	}
	var issue tracker.NativeIssue
	if err := json.Unmarshal(rawVersion, &issue); err != nil {
		t.Fatal(err)
	}
	from := issue.State
	issue.State = target
	issue.Revision++
	issue.UpdatedAt = at
	version, err = content.PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: organization, ProjectID: project, WorkItemID: item, RecordID: string(item), Revision: int64(issue.Revision)}, HistoryJSON(t, issue))
	if err != nil {
		t.Fatal(err)
	}
	event, err := content.PrepareEvent(t.Context(), organization, HistoryJSON(t, tracker.CollaborationEvent{ID: hubapi.NewID("event"), OrganizationID: organization, ProjectID: project, AggregateID: item, Type: "workflow.transitioned", SchemaVersion: 1, Actor: issue.Actor, RecordedAt: at, Data: tracker.CollaborationData{Revision: issue.Revision, FromState: from, ToState: target}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockWorkItemProject(t.Context(), project); err != nil {
			return err
		}
		row.WorkflowStateName = &target
		if _, err := w.UpdateWorkItem(t.Context(), row); err != nil {
			return err
		}
		if _, err := w.CreateCollaborationVersion(t.Context(), version); err != nil {
			return err
		}
		if err := w.BindDoctorProposalIdentities(t.Context(), corestore.DoctorProposalIdentityBinding{OrganizationID: organization, ProjectID: project, WorkItemID: item, Revision: version.Revision, VersionSHA256: version.PayloadSHA256, Identities: postgres.DeriveDoctorProposalIdentities(issue.Body)}); err != nil {
			return err
		}
		_, err := w.AppendEvent(t.Context(), event)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func SeedDiagnosticAttempts(ctx context.Context, t testing.TB, repository tenantstore.Repository, admin *sql.DB, details attachment.DetailStore, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, prefix string, population, objects int, started, updated time.Time, data tracker.NativeRunData) {
	t.Helper()
	if err := repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.Project(ctx, project); errors.Is(err, corestore.ErrNotFound) {
			if _, err := w.CreateProjectRecord(ctx, projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: project, Name: "Other project", Profile: "native"}, States: States()}); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		state := "Todo"
		number, err := w.NextWorkItemNumber(ctx, project)
		if err != nil {
			return err
		}
		_, err = w.CreateWorkItem(ctx, corestore.WorkItem{OrganizationID: organization, ProjectID: project, NativeID: item, Number: number, Title: "Diagnostic source", WorkflowStateName: &state, NativeCreatedAt: started, NativeUpdatedAt: updated, CreatedAt: started, UpdatedAt: updated})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'diagnostics-machine','example',1,'example',$6,$6,$6) ON CONFLICT DO NOTHING`,
		`INSERT INTO native_attempt_runs(organization_id,run_id,issue_id) SELECT $1,$4||'-run-'||n,i.id FROM generate_series(1,$5::integer)n JOIN issues i ON i.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3`,
		`INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,released_at) SELECT $1,$4||'-lease-'||n,i.id,'diagnostics-machine',$4||'-session-'||n,1,$6,$6,greatest($6::timestamptz,$7::timestamptz)+interval '1 hour',greatest($6::timestamptz,$7::timestamptz) FROM generate_series(1,$5::integer)n JOIN issues i ON i.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3`,
		`INSERT INTO native_attempts(organization_id,id,issue_id,lease_id,fencing_token,run_id,sequence,status,work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at,project_id) SELECT $1,$4||'-attempt-'||n,i.id,l.lease_id,l.fencing_token,$4||'-run-'||n,1,'failed',1,1,'fixture/payload',$6,$7,i.project_id FROM generate_series(1,$5::integer)n JOIN issues i ON i.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3 JOIN leases l ON l.organization_id=$1 AND l.lease_id=$4||'-lease-'||n`,
	}
	for index, statement := range statements {
		args := []any{organization, project, item, prefix, population, started, updated}
		if index == 1 {
			args = args[:5]
		}
		if index == 0 {
			statement = `INSERT INTO machines(organization_id,id,hostname,capacity,version,last_heartbeat_at,registered_at,updated_at) VALUES($1,'diagnostics-machine','example',1,'example',$2,$2,$2) ON CONFLICT DO NOTHING`
			args = []any{organization, started}
		}
		if _, err := admin.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	content := eventstore.NewContent(details)
	events := make([]eventstore.Event, 0, objects)
	for index := 1; index <= objects; index++ {
		value := data
		value.AttemptID, value.RunID, value.Sequence = fmt.Sprintf("%s-attempt-%d", prefix, index), fmt.Sprintf("%s-run-%d", prefix, index), 1
		raw, err := json.Marshal(tracker.CollaborationEvent{ID: fmt.Sprintf("%s-event-%d", prefix, index), OrganizationID: organization, ProjectID: project, AggregateID: item, Type: "run.finished", SchemaVersion: 1, Actor: tracker.Actor{Kind: "runner", PrincipalID: "example-runner"}, RecordedAt: updated, Data: tracker.CollaborationData{Run: &value}})
		if err != nil {
			t.Fatal(err)
		}
		event, err := content.PrepareEvent(ctx, organization, raw)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if len(events) > 0 {
		if _, err := admin.ExecContext(ctx, `UPDATE native_attempts SET updated_at=$5::timestamptz-(split_part(id,'-attempt-',2)::integer)*interval '1 microsecond' WHERE organization_id=$1 AND issue_id=(SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3) AND id LIKE $4||'-attempt-%'`, organization, project, item, prefix, updated); err != nil {
			t.Fatal(err)
		}
		if err := repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
			for _, event := range events {
				if _, err := w.AppendEvent(ctx, event); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
