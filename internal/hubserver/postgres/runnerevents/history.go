package runnerevents

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func validRecordPayload(organization tracker.OrganizationID, key, digest string, compressed, content int64) error {
	ref := eventstore.Reference(key, digest, compressed, content)
	if ref.Validate(string(organization)) != nil {
		return eventstore.ErrInvalidRecord
	}
	return nil
}

func recordTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now().UTC().Truncate(time.Microsecond)
	}
	return value.UTC().Truncate(time.Microsecond)
}

func replayEventActor(requested, previous eventstore.Event) eventstore.Event {
	if !previous.ActorEnvelopeKnown {
		requested.ActorEnvelopeKnown, requested.ActorViaKey, requested.ActorDisplayName, requested.ActorAgent = false, previous.ActorViaKey, previous.ActorDisplayName, previous.ActorAgent
	}
	return requested
}

func receiptOwnerID(record eventstore.Receipt) string {
	return artifact.Digest([]byte(strings.Join([]string{record.ActorID, record.Operation, record.CommandKey}, "\x00")))
}

func (f *Session) AppendEvent(ctx context.Context, record eventstore.Event) (eventstore.Event, error) {
	org := f.host.Organization()
	if record.OrganizationID != org || record.ProjectID != f.command.Project || record.WorkItemID != f.command.WorkItem {
		return eventstore.Event{}, corestore.ErrTenantMismatch
	}
	if record.Type == "scheduler.decision" && record.SchedulerOutcome == "" {
		return eventstore.Event{}, eventstore.ErrInvalidRecord
	}
	if record.ID == "" || record.Type == "" || record.SchemaVersion != 1 || record.Sequence != 0 || record.ActorKind == "" || record.ActorPrincipalID == "" {
		return eventstore.Event{}, eventstore.ErrInvalidRecord
	}
	if record.PayloadFormatVersion == 0 {
		record.PayloadFormatVersion = 2
	}
	if record.PayloadFormatVersion < 1 || record.PayloadFormatVersion > 2 {
		return eventstore.Event{}, eventstore.ErrInvalidRecord
	}
	if err := validRecordPayload(record.OrganizationID, record.PayloadObjectKey, record.PayloadSHA256, record.PayloadBytes, record.PayloadContentBytes); err != nil {
		return eventstore.Event{}, err
	}
	if previous, ok := f.events[record.ID]; ok {
		requested := record
		requested.Report = nil
		requested.Sequence = previous.Sequence
		requested.ProjectSequence = previous.ProjectSequence
		if requested.RecordedAt.IsZero() || recordTime(requested.RecordedAt).Equal(previous.RecordedAt) {
			requested.RecordedAt = previous.RecordedAt
		}
		requested = replayEventActor(requested, previous)
		if !reflect.DeepEqual(previous, requested) {
			return eventstore.Event{}, corestore.ErrRevisionConflict
		}
		return previous, nil
	}
	f.item.value.EventSequence++
	record.Sequence = f.item.value.EventSequence
	record.RecordedAt = recordTime(record.RecordedAt)
	_, err := pgquery.New(Queue{f.pending}).CommandAppendRunEvent(ctx, pgquery.CommandAppendRunEventParams{HistoryHidden: record.HistoryHidden, SchedulerOutcome: record.SchedulerOutcome, PushKnown: record.PushKnown, PushChangeID: record.PushChangeID, PushVersionID: record.PushVersionID, PushHeadSha: record.PushHeadSHA, PushExternalEffect: record.PushExternalEffect, PushEffectState: record.PushEffectState, OrganizationID: record.OrganizationID, ProjectID: record.ProjectID, WorkItemID: record.WorkItemID, ID: record.ID, Type: record.Type, SchemaVersion: record.SchemaVersion, ActorKind: record.ActorKind, ActorPrincipalID: record.ActorPrincipalID, ActorEnvelopeKnown: record.ActorEnvelopeKnown, ActorViaKey: record.ActorViaKey, ActorDisplayName: record.ActorDisplayName, ActorAgent: record.ActorAgent, EventRevision: record.EventRevision, ChangeID: record.ChangeID, VersionID: record.VersionID, HeadSHA: record.HeadSHA, LandingWaiting: record.LandingWaiting, LandingChangeID: record.LandingChangeID, LandingVersionID: record.LandingVersionID, LandingHeadSHA: record.LandingHeadSHA, RunID: record.RunID, AttemptID: record.AttemptID, FromState: record.FromState, ToState: record.ToState, RecordedAt: record.RecordedAt, PayloadObjectKey: record.PayloadObjectKey, PayloadSHA256: record.PayloadSHA256, PayloadBytes: record.PayloadBytes, PayloadContentBytes: record.PayloadContentBytes, PayloadFormatVersion: record.PayloadFormatVersion})
	if err != nil {
		return eventstore.Event{}, err
	}
	f.events[record.ID] = record
	if record.Report != nil {
		p := record.Report
		insertProjection, selectProjection := f.host.ReportEventProjectionSQL()
		f.pending.Queue(insertProjection+` ON CONFLICT (organization_id,event_id) DO UPDATE SET
phase_timing_status=CASE WHEN report_event_facts.phase_timing_status='' THEN EXCLUDED.phase_timing_status ELSE report_event_facts.phase_timing_status END,
activity_stage=CASE WHEN report_event_facts.activity_stage='' THEN EXCLUDED.activity_stage ELSE report_event_facts.activity_stage END,
activity_no_change_status=CASE WHEN report_event_facts.activity_stage='' THEN EXCLUDED.activity_no_change_status ELSE report_event_facts.activity_no_change_status END,
runtime_phase=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.runtime_phase ELSE report_event_facts.runtime_phase END,
phase_started_at=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phase_started_at ELSE report_event_facts.phase_started_at END,
phases_dropped=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phases_dropped ELSE report_event_facts.phases_dropped END,
phase_timing_live=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phase_timing_live ELSE report_event_facts.phase_timing_live END
WHERE (report_event_facts.phase_timing_status='' AND EXCLUDED.phase_timing_status<>'') OR (report_event_facts.activity_stage='' AND EXCLUDED.activity_stage<>'') OR (report_event_facts.phase_timing_live='' AND EXCLUDED.phase_timing_live<>'')`,
			append([]any{org, record.ID}, f.host.ReportEventProjectionArgs(p)...)...)
		f.pending.Queue(selectProjection, org, record.ID).QueryRow(func(row pgx.Row) error {
			actual, err := f.host.ScanReportEventProjection(row)
			if err != nil {
				return err
			}
			if actual.PhaseStartedAt != nil && p.PhaseStartedAt != nil && actual.PhaseStartedAt.Equal(*p.PhaseStartedAt) {
				actual.PhaseStartedAt = p.PhaseStartedAt
			}
			if actual != *p {
				return corestore.ErrRevisionConflict
			}
			return nil
		})
		f.pending.Queue(`INSERT INTO report_attempt_facts(organization_id,attempt_id,first_event_id,latest_event_id,outcome_event_id) SELECT $1,a.id,$2,$2,CASE WHEN $3='run.finished' THEN $2 END FROM native_attempts a WHERE a.organization_id=$1 AND a.id=$4
 ON CONFLICT(organization_id,attempt_id) DO UPDATE SET first_event_id=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.first_event_id)<(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.first_event_id) THEN EXCLUDED.first_event_id ELSE report_attempt_facts.first_event_id END,latest_event_id=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.latest_event_id)>(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.latest_event_id) THEN EXCLUDED.latest_event_id ELSE report_attempt_facts.latest_event_id END,outcome_event_id=CASE WHEN report_attempt_facts.outcome_event_id IS NULL THEN EXCLUDED.outcome_event_id WHEN EXCLUDED.outcome_event_id IS NOT NULL AND (SELECT (recorded_at,sequence) FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.outcome_event_id)<(SELECT (recorded_at,sequence) FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.outcome_event_id) THEN EXCLUDED.outcome_event_id ELSE report_attempt_facts.outcome_event_id END,events_compacted=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.latest_event_id)>(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.latest_event_id) THEN false ELSE report_attempt_facts.events_compacted END`, org, record.ID, record.Type, record.AttemptID)
	}
	if err := f.host.RecordActivityNotice(record); err != nil {
		return eventstore.Event{}, err
	}
	return record, nil
}

func (f *Session) PutReceipt(ctx context.Context, record eventstore.Receipt) (eventstore.Receipt, error) {
	if err := f.host.CheckReceipt(record); err != nil {
		return eventstore.Receipt{}, err
	}
	if f.receipt.err == nil {
		old := f.receipt.value
		if old.RequestHash != record.RequestHash || old.ResponseClaimed || old.ResponseExpired || old.PayloadSHA256 != record.PayloadSHA256 {
			return eventstore.Receipt{}, corestore.ErrRevisionConflict
		}
		return old, nil
	}
	if !errors.Is(f.receipt.err, corestore.ErrNotFound) {
		return eventstore.Receipt{}, f.receipt.err
	}
	f.pending.Queue(`INSERT INTO native_command_states(organization_id,actor_id,operation,command_key,request_hash,created_at,response_claimed,response_pending,response_request_id,response_expired,response_replay_until_ns,response_reconciliation_hash)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING command_key`, record.OrganizationID, record.ActorID, record.Operation, record.CommandKey, record.RequestHash, recordTime(record.CreatedAt), record.ResponseClaimed, record.ResponsePending, record.ResponseRequestID, record.ResponseExpired, record.ResponseReplayUntilNs, record.ResponseReconciliationHash).QueryRow(func(row pgx.Row) error { var key string; return row.Scan(&key) })
	q := pgquery.New(Queue{f.pending})
	if _, err := q.RecordInsertReceipt(ctx, pgquery.RecordInsertReceiptParams{OrganizationID: record.OrganizationID, ActorID: record.ActorID, Operation: record.Operation, CommandKey: record.CommandKey, RequestHash: record.RequestHash, CreatedAt: recordTime(record.CreatedAt), PayloadObjectKey: record.PayloadObjectKey, PayloadSHA256: record.PayloadSHA256, PayloadBytes: record.PayloadBytes, PayloadContentBytes: record.PayloadContentBytes}); err != nil {
		return eventstore.Receipt{}, err
	}
	ref := eventstore.Reference(record.PayloadObjectKey, record.PayloadSHA256, record.PayloadBytes, record.PayloadContentBytes)
	if _, err := f.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: record.OrganizationID, ID: "att_" + artifact.Digest([]byte(string(record.OrganizationID) + "\n" + ref.Key))[:32], Reference: ref, CreatedAt: record.CreatedAt}); err != nil {
		return eventstore.Receipt{}, err
	}
	f.pending.Queue(`WITH object AS MATERIALIZED(SELECT id,compressed_size,customer_owned FROM archive_objects WHERE organization_id=$1 AND object_key=$2 AND sha256=$3 FOR UPDATE),owned AS MATERIALIZED(SELECT EXISTS(SELECT 1 FROM archive_object_owners WHERE organization_id=$1 AND archive_id=(SELECT id FROM object)) AS present),added AS(INSERT INTO archive_object_owners(organization_id,archive_id,owner_kind,owner_id,created_at) SELECT $1,object.id,'native-command',$4,$5 FROM object CROSS JOIN owned ON CONFLICT DO NOTHING RETURNING archive_id), adjusted AS(UPDATE archive_usage_counters SET compressed_bytes=compressed_bytes+(SELECT compressed_size FROM object) WHERE organization_id=$1 AND EXISTS(SELECT 1 FROM added) AND NOT(SELECT present FROM owned) AND NOT(SELECT customer_owned FROM object) RETURNING organization_id) SELECT id FROM object`, record.OrganizationID, ref.Key, ref.SHA256, receiptOwnerID(record), recordTime(record.CreatedAt)).QueryRow(func(row pgx.Row) error { var id string; return row.Scan(&id) })
	f.receipt = runFact[eventstore.Receipt]{value: record}
	return record, nil
}
