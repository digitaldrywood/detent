package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type EventProjectionImport struct {
	Event  eventstore.Event
	Legacy *eventstore.Event
}

type LandingImport struct {
	Frozen  eventstore.VersionLanding
	Change  eventstore.Change
	Receipt eventstore.LandingReceipt
}

func ValidateEventProjectionImports(records []EventProjectionImport) (tracker.OrganizationID, error) {
	if len(records) < 1 || len(records) > 100 {
		return "", errors.New("invalid report event projection batch")
	}
	organization := records[0].Event.OrganizationID
	if organization == "" {
		return "", eventstore.ErrInvalidRecord
	}
	for _, record := range records {
		event := record.Event
		if event.OrganizationID != organization || event.ProjectID == "" || event.WorkItemID == "" || event.ID == "" || event.Report == nil || event.PayloadSHA256 == "" {
			return "", eventstore.ErrInvalidRecord
		}
		if record.Legacy != nil {
			legacy := record.Legacy
			if legacy.OrganizationID != organization || legacy.ProjectID != event.ProjectID || legacy.WorkItemID != event.WorkItemID || legacy.ID != event.ID || legacy.Report == nil || !EventProjectionEqual(*legacy.Report, *event.Report) || legacy.PayloadSHA256 == "" {
				return "", eventstore.ErrInvalidRecord
			}
		}
	}
	return organization, nil
}

const reportEventProjectionColumns = "run_sequence,run_status,role,model,effort,failed,failure_class,failure_kind,landing_receipt,landed,landing_change_id,rework_class,rework_kind,duration_seconds,phase_timing_status,process_evidence_status,process_peak_memory_bytes,process_user_cpu_seconds,process_system_cpu_seconds,process_wall_seconds,process_lease_id,process_fencing_token,process_runner_id,process_machine_id,activity_stage,activity_no_change_status,runtime_phase,phase_started_at,phases_dropped,phase_timing_live"

const insertReportEventProjection = `INSERT INTO report_event_facts (organization_id,event_id,` + reportEventProjectionColumns + `)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32)`

const selectReportEventProjection = `SELECT ` + reportEventProjectionColumns + ` FROM report_event_facts WHERE organization_id=$1 AND event_id=$2`

func EventProjectionSQL() (string, string) {
	return insertReportEventProjection, selectReportEventProjection
}

func EventProjectionFields(p *reportstore.EventProjection) []any {
	return []any{
		&p.RunSequence,
		&p.RunStatus,
		&p.Role,
		&p.Model,
		&p.Effort,
		&p.Failed,
		&p.FailureClass,
		&p.FailureKind,
		&p.LandingReceipt,
		&p.Landed,
		&p.LandingChangeID,
		&p.ReworkClass,
		&p.ReworkKind,
		&p.DurationSeconds,
		&p.PhaseTimingStatus,
		&p.ProcessEvidenceStatus,
		&p.ProcessPeakMemoryBytes,
		&p.ProcessUserCPUSeconds,
		&p.ProcessSystemCPUSeconds,
		&p.ProcessWallSeconds,
		&p.ProcessLeaseID,
		&p.ProcessFencingToken,
		&p.ProcessRunnerID,
		&p.ProcessMachineID,
		&p.ActivityStage,
		&p.ActivityNoChangeStatus,
		&p.RuntimePhase,
		&p.PhaseStartedAt,
		&p.PhasesDropped,
		&p.PhaseTimingLive,
	}
}

func EventProjectionArgs(p *reportstore.EventProjection) []any {
	var phaseStarted *time.Time
	if p.PhaseStartedAt != nil && !p.PhaseStartedAt.IsZero() {
		t := p.PhaseStartedAt.UTC().Truncate(time.Microsecond)
		phaseStarted = &t
	}
	return []any{
		p.RunSequence,
		p.RunStatus,
		p.Role,
		p.Model,
		p.Effort,
		p.Failed,
		p.FailureClass,
		p.FailureKind,
		p.LandingReceipt,
		p.Landed,
		p.LandingChangeID,
		p.ReworkClass,
		p.ReworkKind,
		p.DurationSeconds,
		p.PhaseTimingStatus,
		p.ProcessEvidenceStatus,
		p.ProcessPeakMemoryBytes,
		p.ProcessUserCPUSeconds,
		p.ProcessSystemCPUSeconds,
		p.ProcessWallSeconds,
		p.ProcessLeaseID,
		p.ProcessFencingToken,
		p.ProcessRunnerID,
		p.ProcessMachineID,
		p.ActivityStage,
		p.ActivityNoChangeStatus,
		p.RuntimePhase,
		phaseStarted,
		p.PhasesDropped,
		p.PhaseTimingLive,
	}
}

func ScanEventProjection(row interface{ Scan(...any) error }) (reportstore.EventProjection, error) {
	var p reportstore.EventProjection
	if err := row.Scan(EventProjectionFields(&p)...); err != nil {
		return reportstore.EventProjection{}, err
	}
	if p.PhaseStartedAt != nil {
		t := p.PhaseStartedAt.UTC().Truncate(time.Microsecond)
		p.PhaseStartedAt = &t
	}
	return p, nil
}

func EventProjectionEqual(a, b reportstore.EventProjection) bool {
	if a.PhaseStartedAt != nil && b.PhaseStartedAt != nil && a.PhaseStartedAt.Equal(*b.PhaseStartedAt) {
		a.PhaseStartedAt = b.PhaseStartedAt
	}
	return a == b
}

func PutEventProjection(ctx context.Context, tx pgcore.Transaction, event eventstore.Event) error {
	if event.Report == nil {
		return nil
	}
	p := event.Report
	_, err := tx.DB.Exec(ctx, insertReportEventProjection+` ON CONFLICT (organization_id,event_id) DO UPDATE SET activity_stage=CASE WHEN report_event_facts.activity_stage='' THEN EXCLUDED.activity_stage ELSE report_event_facts.activity_stage END,activity_no_change_status=CASE WHEN report_event_facts.activity_stage='' THEN EXCLUDED.activity_no_change_status ELSE report_event_facts.activity_no_change_status END,phase_timing_status=CASE WHEN report_event_facts.phase_timing_status='' THEN EXCLUDED.phase_timing_status ELSE report_event_facts.phase_timing_status END,runtime_phase=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.runtime_phase ELSE report_event_facts.runtime_phase END,phase_started_at=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phase_started_at ELSE report_event_facts.phase_started_at END,phases_dropped=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phases_dropped ELSE report_event_facts.phases_dropped END,phase_timing_live=CASE WHEN report_event_facts.phase_timing_live='' THEN EXCLUDED.phase_timing_live ELSE report_event_facts.phase_timing_live END,process_evidence_status=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_evidence_status ELSE report_event_facts.process_evidence_status END,process_peak_memory_bytes=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_peak_memory_bytes ELSE report_event_facts.process_peak_memory_bytes END,process_user_cpu_seconds=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_user_cpu_seconds ELSE report_event_facts.process_user_cpu_seconds END,process_system_cpu_seconds=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_system_cpu_seconds ELSE report_event_facts.process_system_cpu_seconds END,process_wall_seconds=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_wall_seconds ELSE report_event_facts.process_wall_seconds END,process_lease_id=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_lease_id ELSE report_event_facts.process_lease_id END,process_fencing_token=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_fencing_token ELSE report_event_facts.process_fencing_token END,process_runner_id=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_runner_id ELSE report_event_facts.process_runner_id END,process_machine_id=CASE WHEN report_event_facts.process_evidence_status='unknown' THEN EXCLUDED.process_machine_id ELSE report_event_facts.process_machine_id END WHERE (report_event_facts.process_evidence_status='unknown' AND EXCLUDED.process_evidence_status<>'unknown') OR (report_event_facts.phase_timing_status='' AND EXCLUDED.phase_timing_status<>'') OR (report_event_facts.activity_stage='' AND EXCLUDED.activity_stage<>'') OR (report_event_facts.phase_timing_live='' AND EXCLUDED.phase_timing_live<>'')`, append([]any{tx.Organization, event.ID}, EventProjectionArgs(p)...)...)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	actual, err := ScanEventProjection(tx.DB.QueryRow(ctx, selectReportEventProjection, tx.Organization, event.ID))
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !EventProjectionEqual(actual, *p) {
		return errors.Join(corestore.ErrRevisionConflict, errors.New("report projection differs from immutable source"))
	}
	if event.AttemptID != "" {
		_, err := tx.DB.Exec(ctx, `INSERT INTO report_attempt_facts(organization_id,attempt_id,first_event_id,latest_event_id,outcome_event_id) SELECT $1,a.id,$2,$2,CASE WHEN $3='run.finished' THEN $2 END FROM native_attempts a WHERE a.organization_id=$1 AND a.id=$4
 ON CONFLICT(organization_id,attempt_id) DO UPDATE SET first_event_id=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.first_event_id)<(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.first_event_id) THEN EXCLUDED.first_event_id ELSE report_attempt_facts.first_event_id END,latest_event_id=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.latest_event_id)>(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.latest_event_id) THEN EXCLUDED.latest_event_id ELSE report_attempt_facts.latest_event_id END,outcome_event_id=CASE WHEN report_attempt_facts.outcome_event_id IS NULL THEN EXCLUDED.outcome_event_id WHEN EXCLUDED.outcome_event_id IS NOT NULL AND (SELECT (recorded_at,sequence) FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.outcome_event_id)<(SELECT (recorded_at,sequence) FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.outcome_event_id) THEN EXCLUDED.outcome_event_id ELSE report_attempt_facts.outcome_event_id END,events_compacted=CASE WHEN (SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=EXCLUDED.latest_event_id)>(SELECT sequence FROM collaboration_events WHERE organization_id=$1 AND id=report_attempt_facts.latest_event_id) THEN false ELSE report_attempt_facts.events_compacted END`, tx.Organization, event.ID, event.Type, event.AttemptID)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func ValidateEscapeProjectionImports(records []eventstore.Evidence) (tracker.OrganizationID, error) {
	if len(records) < 1 || len(records) > 100 {
		return "", errors.New("invalid report escape projection batch")
	}
	organization := records[0].OrganizationID
	if organization == "" {
		return "", eventstore.ErrInvalidRecord
	}
	for _, record := range records {
		if record.OrganizationID != organization || record.ChangeID == "" || record.Sequence < 1 || record.ReportEscape == nil || record.PayloadSHA256 == "" {
			return "", eventstore.ErrInvalidRecord
		}
	}
	return organization, nil
}

func PutEscapeProjection(ctx context.Context, tx pgcore.Transaction, evidence eventstore.Evidence) error {
	p := evidence.ReportEscape
	if p == nil {
		return nil
	}
	if p.OccurrenceID == "" || p.ObservedAt.IsZero() {
		return eventstore.ErrInvalidRecord
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO report_escape_facts(organization_id,change_id,evidence_sequence,occurrence_id,kind,cause,observed_at,instance_id,human_override) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(organization_id,change_id,evidence_sequence) DO NOTHING`, tx.Organization, evidence.ChangeID, evidence.Sequence, p.OccurrenceID, p.Kind, p.Cause, p.ObservedAt, p.InstanceID, p.HumanOverride)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	var actual reportstore.EscapeProjection
	err = tx.DB.QueryRow(ctx, `SELECT occurrence_id,kind,cause,observed_at,instance_id,human_override FROM report_escape_facts WHERE organization_id=$1 AND change_id=$2 AND evidence_sequence=$3`, tx.Organization, evidence.ChangeID, evidence.Sequence).Scan(&actual.OccurrenceID, &actual.Kind, &actual.Cause, &actual.ObservedAt, &actual.InstanceID, &actual.HumanOverride)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if actual.ObservedAt.Equal(p.ObservedAt) {
		actual.ObservedAt = p.ObservedAt
	}
	if actual != *p {
		return corestore.ErrRevisionConflict
	}
	if _, err := tx.DB.Exec(ctx, `UPDATE change_evidence SET quality_at=$4 WHERE organization_id=$1 AND change_id=$2 AND sequence=$3 AND kind='discussion' AND quality_at IS NULL`, tx.Organization, evidence.ChangeID, evidence.Sequence, recordTime(p.ObservedAt)); err != nil {
		return pgcore.MapError(ctx, err)
	}
	var bound bool
	if err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM change_evidence WHERE organization_id=$1 AND change_id=$2 AND sequence=$3 AND kind='discussion' AND quality_at=$4)`, tx.Organization, evidence.ChangeID, evidence.Sequence, recordTime(p.ObservedAt)).Scan(&bound); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if !bound {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func ValidateLandingImports(records []LandingImport) (tracker.OrganizationID, error) {
	if len(records) < 1 || len(records) > 100 {
		return "", errors.New("invalid report landing batch")
	}
	organization := records[0].Change.OrganizationID
	if organization == "" {
		return "", eventstore.ErrInvalidRecord
	}
	for _, record := range records {
		change, proof := record.Change, record.Receipt
		if change.OrganizationID != organization || proof.OrganizationID != organization || change.ID == "" || change.LandedVersionID == nil || change.LandedAt == nil || change.LandedHeadSHA == nil || change.LandedMergeSHA == nil || change.LandedBaseRef == nil || proof.AttemptID == "" || proof.PayloadSHA256 == "" {
			return "", eventstore.ErrInvalidRecord
		}
		frozen := record.Frozen
		if frozen.OrganizationID != organization || frozen.ProjectID != change.ProjectID || frozen.WorkItemID != change.WorkItemID || frozen.ChangeID != change.ID || frozen.VersionID != *change.LandedVersionID || !recordTime(frozen.At).Equal(recordTime(*change.LandedAt)) || frozen.HeadSHA != *change.LandedHeadSHA || frozen.MergeSHA != *change.LandedMergeSHA || frozen.BaseRef != *change.LandedBaseRef {
			return "", corestore.ErrRevisionConflict
		}
	}
	return organization, nil
}
