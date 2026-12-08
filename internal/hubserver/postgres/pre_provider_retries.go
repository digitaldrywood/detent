package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	selectPreProviderRetrySQL = `SELECT organization_id,project_id,issue_id,runner_id,failure_signature,streak,retry_eligible_at,attempt_id,fencing_token,updated_at
FROM native_pre_provider_retries
WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3 AND runner_id=$4`

	upsertPreProviderRetrySQL = `INSERT INTO native_pre_provider_retries (
    organization_id,project_id,issue_id,runner_id,failure_signature,streak,retry_eligible_at,attempt_id,fencing_token,updated_at
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (organization_id,project_id,issue_id,runner_id) DO UPDATE SET
    failure_signature=EXCLUDED.failure_signature,
    streak=EXCLUDED.streak,
    retry_eligible_at=EXCLUDED.retry_eligible_at,
    attempt_id=EXCLUDED.attempt_id,
    fencing_token=EXCLUDED.fencing_token,
    updated_at=EXCLUDED.updated_at
WHERE native_pre_provider_retries.fencing_token < EXCLUDED.fencing_token
   OR native_pre_provider_retries.attempt_id = EXCLUDED.attempt_id`

	updateAttemptRetryReceiptSQL = `UPDATE native_attempts
SET retry_attempt=$3,retry_eligible_at=$4,retry_signature=$5
WHERE organization_id=$1 AND id=$2`

	clearPreProviderRetriesSQL = `DELETE FROM native_pre_provider_retries
WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3`
)

func (s *session) PreProviderRetry(ctx context.Context, project tracker.ProjectID, issueID int64, runnerID string) (leasestore.PreProviderRetryRecord, bool, error) {
	if project == "" || issueID <= 0 || runnerID == "" {
		return leasestore.PreProviderRetryRecord{}, false, nil
	}
	var record leasestore.PreProviderRetryRecord
	err := s.db.QueryRow(ctx, selectPreProviderRetrySQL, s.organization, project, issueID, runnerID).Scan(
		&record.OrganizationID, &record.ProjectID, &record.IssueID, &record.RunnerID,
		&record.FailureSignature, &record.Streak, &record.RetryEligibleAt,
		&record.AttemptID, &record.FencingToken, &record.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return leasestore.PreProviderRetryRecord{}, false, nil
	}
	if err != nil {
		return leasestore.PreProviderRetryRecord{}, false, mapError(ctx, err)
	}
	record.RetryEligibleAt = record.RetryEligibleAt.UTC()
	record.UpdatedAt = record.UpdatedAt.UTC()
	return record, true, nil
}

func (s *session) RecordPreProviderRetry(ctx context.Context, record leasestore.PreProviderRetryRecord) error {
	if _, err := s.db.Exec(ctx, upsertPreProviderRetrySQL,
		s.organization, record.ProjectID, record.IssueID, record.RunnerID,
		record.FailureSignature, record.Streak, recordTime(record.RetryEligibleAt),
		record.AttemptID, record.FencingToken, recordTime(record.UpdatedAt),
	); err != nil {
		return mapError(ctx, err)
	}
	if _, err := s.db.Exec(ctx, updateAttemptRetryReceiptSQL,
		s.organization, record.AttemptID, record.Streak, recordTime(record.RetryEligibleAt), record.FailureSignature,
	); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) ClearPreProviderRetries(ctx context.Context, project tracker.ProjectID, issueID int64) error {
	if _, err := s.db.Exec(ctx, clearPreProviderRetriesSQL, s.organization, project, issueID); err != nil {
		return mapError(ctx, err)
	}
	return nil
}
