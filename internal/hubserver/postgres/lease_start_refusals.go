package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) HasAttemptForLease(ctx context.Context, leaseID string) (bool, error) {
	if strings.TrimSpace(leaseID) == "" {
		return false, tracker.ErrInvalidLeaseRequest
	}
	var exists bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM native_attempts WHERE organization_id=$1 AND lease_id=$2)`, s.organization, leaseID).Scan(&exists)
	if err != nil {
		return false, mapError(ctx, err)
	}
	return exists, nil
}

func (s *session) LeaseStartRefusal(ctx context.Context, leaseID string) (leasestore.StartRefusalReceipt, error) {
	if strings.TrimSpace(leaseID) == "" {
		return leasestore.StartRefusalReceipt{}, tracker.ErrInvalidLeaseRequest
	}
	var row leasestore.StartRefusalReceipt
	err := s.db.QueryRow(ctx, `SELECT organization_id,project_id,lease_id,fencing_token,issue_id,work_item_id,runner_id,stage,signature,refused_at,evidence_id,recorded_at
FROM lease_start_refusals WHERE organization_id=$1 AND lease_id=$2`, s.organization, leaseID).Scan(
		&row.OrganizationID, &row.ProjectID, &row.LeaseID, &row.FencingToken, &row.IssueID, &row.WorkItemID,
		&row.RunnerID, &row.Stage, &row.Signature, &row.RefusedAt, &row.EvidenceID, &row.RecordedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return leasestore.StartRefusalReceipt{}, corestore.ErrNotFound
	}
	if err != nil {
		return leasestore.StartRefusalReceipt{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) ListWorkItemStartRefusals(ctx context.Context, project tracker.ProjectID, issueID int64, limit int) ([]leasestore.StartRefusalReceipt, error) {
	if strings.TrimSpace(string(project)) == "" || issueID <= 0 {
		return nil, corestore.ErrNotFound
	}
	if limit <= 0 || limit > leasestore.MaxStartRefusalsPerRead {
		limit = leasestore.MaxStartRefusalsPerRead
	}
	rows, err := s.db.Query(ctx, `SELECT organization_id,project_id,lease_id,fencing_token,issue_id,work_item_id,runner_id,stage,signature,refused_at,evidence_id,recorded_at
FROM lease_start_refusals
WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3
ORDER BY refused_at DESC, fencing_token DESC
LIMIT $4`, s.organization, string(project), issueID, limit)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	var results []leasestore.StartRefusalReceipt
	for rows.Next() {
		var row leasestore.StartRefusalReceipt
		if err := rows.Scan(
			&row.OrganizationID, &row.ProjectID, &row.LeaseID, &row.FencingToken, &row.IssueID, &row.WorkItemID,
			&row.RunnerID, &row.Stage, &row.Signature, &row.RefusedAt, &row.EvidenceID, &row.RecordedAt,
		); err != nil {
			return nil, mapError(ctx, err)
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, mapError(ctx, err)
	}
	return results, nil
}

func (s *session) ListProjectStartRefusals(ctx context.Context, project tracker.ProjectID, from, to time.Time, limit int) ([]leasestore.StartRefusalReceipt, bool, error) {
	if strings.TrimSpace(string(project)) == "" {
		return nil, false, corestore.ErrNotFound
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.Query(ctx, `SELECT organization_id,project_id,lease_id,fencing_token,issue_id,work_item_id,runner_id,stage,signature,refused_at,evidence_id,recorded_at
FROM lease_start_refusals
WHERE organization_id=$1 AND project_id=$2 AND refused_at >= $3 AND refused_at < $4
ORDER BY refused_at DESC, fencing_token DESC
LIMIT $5`, s.organization, string(project), from.UTC(), to.UTC(), limit+1)
	if err != nil {
		return nil, false, mapError(ctx, err)
	}
	defer rows.Close()
	var results []leasestore.StartRefusalReceipt
	for rows.Next() {
		var row leasestore.StartRefusalReceipt
		if err := rows.Scan(
			&row.OrganizationID, &row.ProjectID, &row.LeaseID, &row.FencingToken, &row.IssueID, &row.WorkItemID,
			&row.RunnerID, &row.Stage, &row.Signature, &row.RefusedAt, &row.EvidenceID, &row.RecordedAt,
		); err != nil {
			return nil, false, mapError(ctx, err)
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, false, mapError(ctx, err)
	}
	partial := len(results) > limit
	if partial {
		results = results[:limit]
	}
	return results, partial, nil
}

func (s *session) RecordLeaseStartRefusal(ctx context.Context, receipt leasestore.StartRefusalReceipt) (leasestore.StartRefusalReceipt, bool, error) {
	if err := s.checkOrganization(receipt.OrganizationID); err != nil {
		return leasestore.StartRefusalReceipt{}, false, err
	}
	normalized, err := tracker.NormalizeStartRefusal(tracker.NativePreStartRefusal{
		Stage:     receipt.Stage,
		Signature: receipt.Signature,
		RefusedAt: receipt.RefusedAt,
	})
	if err != nil {
		return leasestore.StartRefusalReceipt{}, false, tracker.ErrInvalidLeaseRequest
	}
	if strings.TrimSpace(string(receipt.ProjectID)) == "" || strings.TrimSpace(receipt.LeaseID) == "" || receipt.FencingToken <= 0 || receipt.IssueID <= 0 || strings.TrimSpace(string(receipt.WorkItemID)) == "" || strings.TrimSpace(receipt.RunnerID) == "" || strings.TrimSpace(receipt.EvidenceID) == "" || normalized.RefusedAt.IsZero() {
		return leasestore.StartRefusalReceipt{}, false, tracker.ErrInvalidLeaseRequest
	}
	var stored leasestore.StartRefusalReceipt
	err = s.db.QueryRow(ctx, `INSERT INTO lease_start_refusals (
organization_id,project_id,lease_id,fencing_token,issue_id,work_item_id,runner_id,stage,signature,refused_at,evidence_id
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
ON CONFLICT (organization_id, lease_id) DO NOTHING
RETURNING organization_id,project_id,lease_id,fencing_token,issue_id,work_item_id,runner_id,stage,signature,refused_at,evidence_id,recorded_at`,
		string(receipt.OrganizationID), string(receipt.ProjectID), receipt.LeaseID, receipt.FencingToken,
		receipt.IssueID, string(receipt.WorkItemID), receipt.RunnerID, normalized.Stage, normalized.Signature,
		normalized.RefusedAt, receipt.EvidenceID,
	).Scan(
		&stored.OrganizationID, &stored.ProjectID, &stored.LeaseID, &stored.FencingToken, &stored.IssueID, &stored.WorkItemID,
		&stored.RunnerID, &stored.Stage, &stored.Signature, &stored.RefusedAt, &stored.EvidenceID, &stored.RecordedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		existing, readErr := s.LeaseStartRefusal(ctx, receipt.LeaseID)
		if readErr != nil {
			return leasestore.StartRefusalReceipt{}, false, readErr
		}
		if existing.FencingToken == receipt.FencingToken &&
			existing.ProjectID == receipt.ProjectID &&
			existing.IssueID == receipt.IssueID &&
			existing.WorkItemID == receipt.WorkItemID &&
			existing.RunnerID == receipt.RunnerID &&
			existing.Stage == normalized.Stage &&
			existing.Signature == normalized.Signature &&
			existing.EvidenceID == receipt.EvidenceID {
			return existing, true, nil
		}
		return leasestore.StartRefusalReceipt{}, false, tracker.ErrStaleFencingToken
	}
	if err != nil {
		return leasestore.StartRefusalReceipt{}, false, mapError(ctx, err)
	}
	return stored, false, nil
}
