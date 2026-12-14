package runnerfleet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const SessionColumns = `organization_id,project_id,issue_id,attempt_id,id,revision,start_key,started_at,completed_at,backend_id,backend_kind,role,model,policy_id,provider_thread_id,provider_session_id,pr_number,pr_head_sha,pr_base_sha,final_state,worker_pid,worker_group_id,worker_started_at,worker_reaped_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes`

func ScanSession(row interface{ Scan(...any) error }) (runnersession.Record, error) {
	var record runnersession.Record
	var completed, workerStart, workerReap pgtype.Timestamptz
	var key, digest string
	var size, contentSize int64
	err := row.Scan(&record.Organization, &record.Project, &record.IssueID, &record.AttemptID, &record.ID, &record.Revision, &record.StartKey, &record.StartedAt, &completed, &record.BackendID, &record.BackendKind, &record.Role, &record.Model, &record.PolicyID, &record.ProviderThreadID, &record.ProviderSessionID, &record.PRNumber, &record.PRHeadSHA, &record.PRBaseSHA, &record.FinalState, &record.WorkerPID, &record.WorkerGroupID, &workerStart, &workerReap, &key, &digest, &size, &contentSize)
	if completed.Valid {
		record.CompletedAt = &completed.Time
	}
	if workerStart.Valid {
		record.WorkerStartedAt = &workerStart.Time
	}
	if workerReap.Valid {
		record.WorkerReapedAt = &workerReap.Time
	}
	record.Reference = eventstore.Reference(key, digest, size, contentSize)
	return record, err
}

func RunnerSession(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id int64) (runnersession.Record, error) {
	record, err := ScanSession(tx.DB.QueryRow(ctx, `SELECT `+SessionColumns+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=$3`, tx.Organization, project, id))
	return record, pgcore.MapError(ctx, err)
}

func FindRunnerSession(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, issue, attempt string, lookup store.AgentResumeLookup) (runnersession.Record, error) {
	record, err := ScanSession(tx.DB.QueryRow(ctx, `SELECT `+SessionColumns+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3 AND ($4='' OR backend_id=$4) AND ($5='' OR backend_kind=$5) AND ($6='' OR role=$6) AND ($7='' OR model=$7)
 AND (provider_thread_id<>'' OR provider_session_id<>'')
 AND (($8<>'' AND attempt_id=$8) OR ($8='' AND completed_at IS NOT NULL AND final_state='completed' AND $9>0 AND pr_number=$9 AND pr_head_sha=$10 AND pr_base_sha=$11))
 ORDER BY started_at DESC,id DESC LIMIT 1`, tx.Organization, project, issue, lookup.AgentBackendID, lookup.AgentBackendKind, lookup.AgentRole, lookup.RequestedModel, attempt, lookup.PRNumber, lookup.PRHeadSHA, lookup.PRBaseSHA))
	return record, pgcore.MapError(ctx, err)
}

func CreateRunnerSession(ctx context.Context, tx pgcore.Transaction, record runnersession.Record, history runnersession.History) (runnersession.Record, error) {
	key := history.Key
	ref := record.Reference
	created, err := ScanSession(tx.DB.QueryRow(ctx, `INSERT INTO runner_sessions(organization_id,project_id,issue_id,attempt_id,start_key,started_at,backend_id,backend_kind,role,model,policy_id,provider_thread_id,provider_session_id,pr_number,pr_head_sha,pr_base_sha,final_state,worker_pid,worker_group_id,worker_started_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$16,$17,$18,$19,$20,$21,$22,$23,$24,$12,$13,$14,$15) ON CONFLICT(organization_id,project_id,start_key) DO NOTHING RETURNING `+SessionColumns, tx.Organization, record.Project, record.IssueID, record.AttemptID, key, record.StartedAt, record.BackendID, record.BackendKind, record.Role, record.Model, record.PolicyID, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, record.ProviderThreadID, record.ProviderSessionID, record.PRNumber, record.PRHeadSHA, record.PRBaseSHA, record.FinalState, record.WorkerPID, record.WorkerGroupID, record.WorkerStartedAt))
	if errors.Is(err, pgx.ErrNoRows) {
		created, err = ScanSession(tx.DB.QueryRow(ctx, `SELECT `+SessionColumns+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND start_key=$3`, tx.Organization, record.Project, key))
		if err == nil && (created.AttemptID != record.AttemptID || created.Reference.SHA256 != record.Reference.SHA256) {
			err = corestore.ErrRevisionConflict
		}
		return created, pgcore.MapError(ctx, err)
	}
	if err != nil {
		return created, pgcore.MapError(ctx, err)
	}
	history.SessionID, history.Revision = created.ID, 1
	created.ReceiptID, err = insertRunnerSessionHistory(ctx, tx, history)
	return created, err
}

func UpdateRunnerSession(ctx context.Context, tx pgcore.Transaction, record runnersession.Record, history runnersession.History) (int64, error) {
	if record.Revision < 2 || history.Revision != record.Revision || history.SessionID != record.ID {
		return 0, corestore.ErrRevisionConflict
	}
	ref := record.Reference
	result, err := tx.DB.Exec(ctx, `UPDATE runner_sessions SET revision=$1,completed_at=$2,backend_id=$3,backend_kind=$4,role=$5,model=$6,payload_object_key=$7,payload_sha256=$8,payload_bytes=$9,payload_content_bytes=$10,worker_pid=$15,worker_group_id=$16,worker_started_at=$17,worker_reaped_at=$18,provider_thread_id=$19,provider_session_id=$20,final_state=$21 WHERE organization_id=$11 AND project_id=$12 AND id=$13 AND revision=$14`, record.Revision, record.CompletedAt, record.BackendID, record.BackendKind, record.Role, record.Model, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize, tx.Organization, record.Project, record.ID, record.Revision-1, record.WorkerPID, record.WorkerGroupID, record.WorkerStartedAt, record.WorkerReapedAt, record.ProviderThreadID, record.ProviderSessionID, record.FinalState)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count != 1 {
		return 0, corestore.ErrRevisionConflict
	}
	return insertRunnerSessionHistory(ctx, tx, history)
}

const RunnerSessionProcessesSQL = `SELECT ` + SessionColumns + ` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND attempt_id IN (SELECT a.id FROM native_attempts a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND l.machine_id=$3) AND worker_reaped_at IS NULL AND (worker_pid>0 OR completed_at IS NULL) ORDER BY id LIMIT $4`

const RunnerSessionProcessesByAttemptSQL = `SELECT ` + SessionColumns + ` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND attempt_id=$4 AND EXISTS (SELECT 1 FROM native_attempts a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND a.id=$4 AND l.machine_id=$3) AND worker_reaped_at IS NULL AND (worker_pid>0 OR completed_at IS NULL) ORDER BY id LIMIT $5`

func RunnerSessionProcesses(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, machine, attempt string, sessionIDs []int64, limit int) ([]runnersession.Record, error) {
	if limit < 1 || limit > 201 {
		return nil, corestore.ErrInvalidPage
	}
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case len(sessionIDs) > 0 && attempt != "":
		rows, err = tx.DB.Query(ctx, `SELECT `+SessionColumns+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=ANY($6::bigint[]) AND attempt_id=$4 AND EXISTS (SELECT 1 FROM native_attempts a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND a.id=$4 AND l.machine_id=$3) AND worker_reaped_at IS NULL AND (worker_pid>0 OR completed_at IS NULL) ORDER BY id LIMIT $5`, tx.Organization, project, machine, attempt, limit, sessionIDs)
	case len(sessionIDs) > 0:
		rows, err = tx.DB.Query(ctx, `SELECT `+SessionColumns+` FROM runner_sessions WHERE organization_id=$1 AND project_id=$2 AND id=ANY($5::bigint[]) AND attempt_id IN (SELECT a.id FROM native_attempts a JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id WHERE a.organization_id=$1 AND l.machine_id=$3) AND worker_reaped_at IS NULL AND (worker_pid>0 OR completed_at IS NULL) ORDER BY id LIMIT $4`, tx.Organization, project, machine, limit, sessionIDs)
	case attempt != "":
		rows, err = tx.DB.Query(ctx, RunnerSessionProcessesByAttemptSQL, tx.Organization, project, machine, attempt, limit)
	default:
		rows, err = tx.DB.Query(ctx, RunnerSessionProcessesSQL, tx.Organization, project, machine, limit)
	}
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var result []runnersession.Record
	for rows.Next() {
		record, err := ScanSession(rows)
		if err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, record)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func insertRunnerSessionHistory(ctx context.Context, tx pgcore.Transaction, history runnersession.History) (int64, error) {
	ref := history.Reference
	var id int64
	err := tx.DB.QueryRow(ctx, `INSERT INTO runner_session_history(organization_id,session_id,revision,mutation_key,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes) VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, tx.Organization, history.SessionID, history.Revision, history.Key, ref.Key, ref.SHA256, ref.CompressedSize, ref.UncompressedSize).Scan(&id)
	return id, pgcore.MapError(ctx, err)
}

func RunnerSessionHistory(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, id, after int64, limit int) ([]runnersession.History, error) {
	if limit < 1 || limit > runnersession.HistoryLimit {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT h.id,h.session_id,h.revision,h.mutation_key,h.payload_object_key,h.payload_sha256,h.payload_bytes,h.payload_content_bytes FROM runner_session_history h JOIN runner_sessions s ON s.organization_id=h.organization_id AND s.id=h.session_id WHERE s.organization_id=$1 AND s.project_id=$2 AND s.id=$3 AND h.revision>$4 ORDER BY h.revision LIMIT $5`, tx.Organization, project, id, after, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var result []runnersession.History
	for rows.Next() {
		var entry runnersession.History
		var key, digest string
		var size, contentSize int64
		if err := rows.Scan(&entry.ID, &entry.SessionID, &entry.Revision, &entry.Key, &key, &digest, &size, &contentSize); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		entry.Reference = eventstore.Reference(key, digest, size, contentSize)
		result = append(result, entry)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

const PruneHostValidationSessionsSQL = `SELECT s.id, s.project_id FROM runner_sessions s LEFT JOIN LATERAL (SELECT 1 AS blocked FROM runner_process_receipts p WHERE p.organization_id=s.organization_id AND p.project_id=s.project_id AND p.session_id=s.id AND p.reap_class NOT IN ('registered','committed') LIMIT 1) blocked ON true WHERE s.organization_id=$1 AND s.role='host_validation' AND s.completed_at IS NOT NULL AND s.completed_at<$2 AND s.worker_reaped_at IS NOT NULL AND blocked.blocked IS NULL ORDER BY s.completed_at, s.id LIMIT $3 FOR UPDATE OF s SKIP LOCKED`

func PruneHostValidationSessions(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, limit int) (int, error) {
	if cutoff.IsZero() || limit < 1 || limit > runnerstore.MaxHostValidationSessionPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, PruneHostValidationSessionsSQL, tx.Organization, cutoff.UTC(), limit)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	var sessionIDs []int64
	var projectIDs []string
	for rows.Next() {
		var id int64
		var projectID string
		if err := rows.Scan(&id, &projectID); err != nil {
			rows.Close()
			return 0, pgcore.MapError(ctx, err)
		}
		sessionIDs = append(sessionIDs, id)
		projectIDs = append(projectIDs, projectID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	if len(sessionIDs) == 0 {
		return 0, nil
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_process_receipts p USING unnest($2::text[], $3::bigint[]) AS d(project_id, session_id) WHERE p.organization_id=$1 AND p.project_id=d.project_id AND p.session_id=d.session_id`, tx.Organization, projectIDs, sessionIDs); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_session_history WHERE organization_id=$1 AND session_id=ANY($2::bigint[])`, tx.Organization, sessionIDs); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	tag, err := tx.DB.Exec(ctx, `DELETE FROM runner_sessions WHERE organization_id=$1 AND id=ANY($2::bigint[])`, tx.Organization, sessionIDs)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return int(tag.RowsAffected()), nil
}
