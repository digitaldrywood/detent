package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
)

const providerOutageColumns = `backend_id,backend_kind,provider,kind,reason,trigger,detected_at,last_observed_at,reset_at,resume_at,next_probe_at,last_probe_at,last_probe_result,last_probe_detail,probe_attempts,probe_issue_id,probe_runner_id,probe_lease_id,probe_fencing_token,probe_claimed_at,probe_expires_at,quota_read_unsupported,updated_at`

func scanProviderOutage(row pgx.Row) (providercapacity.Outage, error) {
	var outage providercapacity.Outage
	var resetAt, resumeAt, nextProbeAt, lastProbeAt, probeClaimedAt, probeExpiresAt pgtype.Timestamptz
	err := row.Scan(
		&outage.Scope.BackendID,
		&outage.Scope.BackendKind,
		&outage.Scope.Provider,
		&outage.Kind,
		&outage.Reason,
		&outage.Trigger,
		&outage.DetectedAt,
		&outage.LastObservedAt,
		&resetAt,
		&resumeAt,
		&nextProbeAt,
		&lastProbeAt,
		&outage.LastProbeResult,
		&outage.LastProbeDetail,
		&outage.ProbeAttempts,
		&outage.ProbeIssueID,
		&outage.ProbeRunnerID,
		&outage.ProbeLeaseID,
		&outage.ProbeFencingToken,
		&probeClaimedAt,
		&probeExpiresAt,
		&outage.QuotaReadUnsupported,
		&outage.UpdatedAt,
	)
	if err != nil {
		return providercapacity.Outage{}, err
	}
	outage.DetectedAt = outage.DetectedAt.UTC()
	outage.LastObservedAt = outage.LastObservedAt.UTC()
	outage.UpdatedAt = outage.UpdatedAt.UTC()
	if resetAt.Valid {
		outage.ResetAt = resetAt.Time.UTC()
	}
	if resumeAt.Valid {
		outage.ResumeAt = resumeAt.Time.UTC()
	}
	if nextProbeAt.Valid {
		outage.NextProbeAt = nextProbeAt.Time.UTC()
	}
	if lastProbeAt.Valid {
		outage.LastProbeAt = lastProbeAt.Time.UTC()
	}
	if probeClaimedAt.Valid {
		outage.ProbeClaimedAt = probeClaimedAt.Time.UTC()
	}
	if probeExpiresAt.Valid {
		outage.ProbeExpiresAt = probeExpiresAt.Time.UTC()
	}
	return outage, nil
}

func nullableRecordTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return recordTime(value)
}

func clampString(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func (s *session) ListProviderOutages(ctx context.Context) ([]providercapacity.Outage, error) {
	rows, err := s.db.Query(ctx, `SELECT `+providerOutageColumns+` FROM provider_outages WHERE organization_id=$1 ORDER BY backend_id,backend_kind,provider`, s.organization)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	items := []providercapacity.Outage{}
	for rows.Next() {
		item, err := scanProviderOutage(rows)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		items = append(items, item)
	}
	return items, mapError(ctx, rows.Err())
}

func (s *session) MatchingProviderOutage(ctx context.Context, scope providercapacity.OutageScope) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	item, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND ($4='' OR provider='' OR provider=$4)
		ORDER BY provider DESC
		LIMIT 1`, s.organization, scope.BackendID, scope.BackendKind, scope.Provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return item, true, nil
}

func (s *session) UpsertProviderOutage(ctx context.Context, outage providercapacity.Outage) (providercapacity.Outage, error) {
	scope := outage.Scope.Normalize()
	if err := scope.Validate(); err != nil || outage.DetectedAt.IsZero() || outage.LastObservedAt.IsZero() || outage.ProbeAttempts < 0 || outage.ProbeFencingToken < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	probeIssueID := clampString(outage.ProbeIssueID, 256)
	if probeIssueID != "" && outage.ProbeExpiresAt.IsZero() {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	updatedAt := outage.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = outage.LastObservedAt
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `INSERT INTO provider_outages (
		organization_id,backend_id,backend_kind,provider,kind,reason,trigger,
		detected_at,last_observed_at,reset_at,resume_at,next_probe_at,last_probe_at,
		last_probe_result,last_probe_detail,probe_attempts,probe_issue_id,probe_runner_id,
		probe_lease_id,probe_fencing_token,probe_claimed_at,probe_expires_at,
		quota_read_unsupported,updated_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
	ON CONFLICT (organization_id,backend_id,backend_kind,provider) DO UPDATE SET
		kind=EXCLUDED.kind,
		reason=EXCLUDED.reason,
		trigger=EXCLUDED.trigger,
		detected_at=LEAST(provider_outages.detected_at,EXCLUDED.detected_at),
		last_observed_at=EXCLUDED.last_observed_at,
		reset_at=EXCLUDED.reset_at,
		resume_at=EXCLUDED.resume_at,
		next_probe_at=EXCLUDED.next_probe_at,
		last_probe_at=EXCLUDED.last_probe_at,
		last_probe_result=EXCLUDED.last_probe_result,
		last_probe_detail=EXCLUDED.last_probe_detail,
		probe_attempts=EXCLUDED.probe_attempts,
		probe_issue_id=EXCLUDED.probe_issue_id,
		probe_runner_id=EXCLUDED.probe_runner_id,
		probe_lease_id=EXCLUDED.probe_lease_id,
		probe_fencing_token=EXCLUDED.probe_fencing_token,
		probe_claimed_at=EXCLUDED.probe_claimed_at,
		probe_expires_at=EXCLUDED.probe_expires_at,
		quota_read_unsupported=EXCLUDED.quota_read_unsupported,
		updated_at=EXCLUDED.updated_at
	RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		clampString(outage.Kind, 128),
		clampString(outage.Reason, 1024),
		clampString(outage.Trigger, 128),
		recordTime(outage.DetectedAt),
		recordTime(outage.LastObservedAt),
		nullableRecordTime(outage.ResetAt),
		nullableRecordTime(outage.ResumeAt),
		nullableRecordTime(outage.NextProbeAt),
		nullableRecordTime(outage.LastProbeAt),
		clampString(outage.LastProbeResult, 64),
		clampString(outage.LastProbeDetail, 1024),
		outage.ProbeAttempts,
		probeIssueID,
		clampString(outage.ProbeRunnerID, 128),
		clampString(outage.ProbeLeaseID, 128),
		outage.ProbeFencingToken,
		nullableRecordTime(outage.ProbeClaimedAt),
		nullableRecordTime(outage.ProbeExpiresAt),
		outage.QuotaReadUnsupported,
		recordTime(updatedAt),
	))
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) ClaimProviderOutageProbe(ctx context.Context, claim claimstore.ProviderOutageProbeClaim) (providercapacity.Outage, error) {
	scope := claim.Scope.Normalize()
	issueID := clampString(claim.IssueID, 256)
	if err := scope.Validate(); err != nil || issueID == "" || claim.ClaimedAt.IsZero() || !claim.ExpiresAt.After(claim.ClaimedAt) || claim.FencingToken < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET probe_issue_id=$5,
			probe_runner_id=$6,
			probe_lease_id=$7,
			probe_fencing_token=$8,
			probe_claimed_at=$9,
			probe_expires_at=$10,
			next_probe_at=NULL,
			last_probe_at=$9,
			last_probe_result='in_progress',
			last_probe_detail='canary dispatch started',
			probe_attempts=probe_attempts+1,
			updated_at=$9
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND provider=$4
			AND (kind='http_404' OR (length(kind)=8 AND kind LIKE 'http_5%') OR quota_read_unsupported=true)
			AND (
				(probe_issue_id='' AND (COALESCE(next_probe_at,resume_at) IS NULL OR COALESCE(next_probe_at,resume_at)<=$9))
				OR
				(probe_issue_id<>'' AND probe_expires_at IS NOT NULL AND probe_expires_at<=$9)
			)
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		issueID,
		clampString(claim.RunnerID, 128),
		clampString(claim.LeaseID, 128),
		claim.FencingToken,
		recordTime(claim.ClaimedAt),
		recordTime(claim.ExpiresAt),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, claimstore.ErrProviderProbeUnavailable
	}
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) ExtendProviderOutageProbe(ctx context.Context, leaseID string, fencingToken int64, expiresAt, now time.Time) error {
	leaseID = clampString(leaseID, 128)
	if leaseID == "" || fencingToken <= 0 || expiresAt.IsZero() || now.IsZero() {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE provider_outages
		SET probe_expires_at=$4,updated_at=$5
		WHERE organization_id=$1 AND probe_lease_id=$2 AND probe_fencing_token=$3 AND probe_issue_id<>''`,
		s.organization, leaseID, fencingToken, recordTime(expiresAt), recordTime(now))
	return mapError(ctx, err)
}

func (s *session) ReleaseProviderOutageProbe(ctx context.Context, scope providercapacity.OutageScope, now time.Time) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil || now.IsZero() {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			updated_at=$5
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND ($4='' OR provider='' OR provider=$4)
		RETURNING `+providerOutageColumns,
		s.organization, scope.BackendID, scope.BackendKind, scope.Provider, recordTime(now)))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return row, true, nil
}

func (s *session) DeleteProviderOutage(ctx context.Context, scope providercapacity.OutageScope) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `DELETE FROM provider_outages
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND ($4='' OR provider='' OR provider=$4)
		RETURNING `+providerOutageColumns,
		s.organization, scope.BackendID, scope.BackendKind, scope.Provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return row, true, nil
}

func (s *session) ClearProviderOutages(ctx context.Context, filter string) ([]providercapacity.Outage, error) {
	items, err := s.ListProviderOutages(ctx)
	if err != nil {
		return nil, err
	}
	cleared := []providercapacity.Outage{}
	for _, item := range items {
		if !item.Scope.MatchesFilter(filter) {
			continue
		}
		deleted, ok, err := s.DeleteProviderOutage(ctx, item.Scope)
		if err != nil {
			return nil, err
		}
		if ok {
			cleared = append(cleared, deleted)
		}
	}
	return cleared, nil
}
