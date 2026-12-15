package postgres

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
)

const providerOutageColumns = `backend_id,backend_kind,provider,kind,reason,trigger,detected_at,last_observed_at,reset_at,resume_at,next_probe_at,last_probe_at,last_probe_result,last_probe_detail,probe_attempts,probe_claim_id,probe_issue_id,probe_runner_id,probe_lease_id,probe_fencing_token,probe_claimed_at,probe_expires_at,quota_read_unsupported,updated_at`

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
		&outage.ProbeClaimID,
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
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	end := 0
	for i := range value {
		if i > limit {
			break
		}
		end = i
	}
	return value[:end]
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

func (s *session) ListProviderOutagesByLease(ctx context.Context, leaseID string, fencingToken int64) ([]providercapacity.Outage, error) {
	leaseID = clampString(leaseID, 128)
	if leaseID == "" || fencingToken <= 0 {
		return []providercapacity.Outage{}, nil
	}
	rows, err := s.db.Query(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1
			AND probe_lease_id=$2
			AND probe_fencing_token=$3
			AND probe_issue_id<>''
		ORDER BY backend_id,backend_kind,provider`,
		s.organization, leaseID, fencingToken)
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

func (s *session) ProviderOutage(ctx context.Context, scope providercapacity.OutageScope) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	item, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND provider=$4`,
		s.organization, scope.BackendID, scope.BackendKind, scope.Provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return item, true, nil
}

func (s *session) OwnedProviderOutageProbe(ctx context.Context, scope providercapacity.OutageScope, owner claimstore.ProviderOutageProbeOwner, now time.Time) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil || now.IsZero() || owner.FencingToken < 0 || owner.ProbeAttempt < 0 {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	item, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND ($4='' OR provider='' OR provider=$4)
			AND `+probeOwnerPredicate("$6", "$7", "$8", "$9", "$10", "$11", "$5")+`
		ORDER BY CASE WHEN provider=$4 THEN 1 ELSE 0 END DESC, provider DESC
		LIMIT 1`,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		recordTime(now),
		clampString(owner.IssueID, 256),
		clampString(owner.RunnerID, 128),
		clampString(owner.LeaseID, 128),
		owner.FencingToken,
		owner.ProbeAttempt,
		clampString(owner.ClaimID, 128),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return item, true, nil
}

func (s *session) MatchingProviderOutage(ctx context.Context, scope providercapacity.OutageScope) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	item, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND ($4='' OR provider='' OR provider=$4)
		ORDER BY CASE WHEN provider=$4 THEN 1 ELSE 0 END DESC, provider ASC
		LIMIT 1`, s.organization, scope.BackendID, scope.BackendKind, scope.Provider))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return item, true, nil
}

func (s *session) MatchingProviderOutageForReport(ctx context.Context, report providercapacity.Report) (providercapacity.Outage, bool, error) {
	backend := strings.ToLower(strings.TrimSpace(report.Backend))
	provider := strings.ToLower(strings.TrimSpace(report.Provider))
	if backend == "" && provider == "" {
		return providercapacity.Outage{}, false, nil
	}
	item, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
		FROM provider_outages
		WHERE organization_id=$1
			AND ($3='' OR provider='' OR provider=$3)
			AND (
				($2<>'' AND (backend_kind=$2 OR backend_id=$2))
				OR
				($3<>'' AND backend_kind='' AND backend_id='' AND provider=$3)
			)
		ORDER BY
			CASE
				WHEN $2<>'' AND backend_id=$2 AND backend_kind=$2 THEN 3
				WHEN $2<>'' AND backend_id=$2 THEN 2
				WHEN $2<>'' AND backend_kind=$2 THEN 1
				ELSE 0
			END DESC,
			CASE WHEN $3<>'' AND provider=$3 THEN 1 ELSE 0 END DESC,
			backend_id,
			backend_kind,
			provider
		LIMIT 1`, s.organization, backend, provider))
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
	staleActiveProbe := clampString(outage.ProbeIssueID, 256) != ""
	if staleActiveProbe && outage.ProbeExpiresAt.IsZero() {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	updatedAt := outage.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = outage.LastObservedAt
	}
	insertNextProbeAt := outage.NextProbeAt
	insertLastProbeAt := outage.LastProbeAt
	insertLastProbeResult := clampString(outage.LastProbeResult, 64)
	insertLastProbeDetail := clampString(outage.LastProbeDetail, 1024)
	insertProbeAttempts := outage.ProbeAttempts
	if staleActiveProbe {
		if insertNextProbeAt.IsZero() {
			insertNextProbeAt = outage.ResumeAt
		}
		insertLastProbeAt = time.Time{}
		insertLastProbeResult = ""
		insertLastProbeDetail = ""
		insertProbeAttempts = 0
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `INSERT INTO provider_outages (
		organization_id,backend_id,backend_kind,provider,kind,reason,trigger,
		detected_at,last_observed_at,reset_at,resume_at,next_probe_at,last_probe_at,
		last_probe_result,last_probe_detail,probe_attempts,probe_claim_id,probe_issue_id,probe_runner_id,
		probe_lease_id,probe_fencing_token,probe_claimed_at,probe_expires_at,
		quota_read_unsupported,updated_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,'','','','',0,NULL,NULL,$17,$18)
	ON CONFLICT (organization_id,backend_id,backend_kind,provider) DO UPDATE SET
		kind=EXCLUDED.kind,
		reason=EXCLUDED.reason,
		trigger=EXCLUDED.trigger,
		detected_at=LEAST(provider_outages.detected_at,EXCLUDED.detected_at),
		last_observed_at=EXCLUDED.last_observed_at,
		reset_at=EXCLUDED.reset_at,
		resume_at=EXCLUDED.resume_at,
		next_probe_at=CASE
			WHEN (provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at))
				OR $19
				OR provider_outages.probe_attempts<>EXCLUDED.probe_attempts
				OR (provider_outages.last_observed_at=EXCLUDED.last_observed_at AND provider_outages.next_probe_at IS NOT NULL AND provider_outages.next_probe_at<=provider_outages.last_observed_at)
				OR (provider_outages.last_probe_at IS NOT NULL AND provider_outages.last_probe_at>=EXCLUDED.last_observed_at AND provider_outages.next_probe_at IS NOT NULL AND (EXCLUDED.next_probe_at IS NULL OR provider_outages.next_probe_at>EXCLUDED.next_probe_at))
			THEN provider_outages.next_probe_at
			ELSE EXCLUDED.next_probe_at
		END,
		last_probe_at=provider_outages.last_probe_at,
		last_probe_result=provider_outages.last_probe_result,
		last_probe_detail=provider_outages.last_probe_detail,
		probe_attempts=provider_outages.probe_attempts,
		probe_claim_id=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_claim_id
			ELSE ''
		END,
		probe_issue_id=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_issue_id
			ELSE ''
		END,
		probe_runner_id=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_runner_id
			ELSE ''
		END,
		probe_lease_id=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_lease_id
			ELSE ''
		END,
		probe_fencing_token=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_fencing_token
			ELSE 0
		END,
		probe_claimed_at=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_claimed_at
			ELSE NULL
		END,
		probe_expires_at=CASE
			WHEN provider_outages.probe_issue_id<>'' AND (provider_outages.probe_expires_at IS NULL OR provider_outages.probe_expires_at>EXCLUDED.updated_at)
			THEN provider_outages.probe_expires_at
			ELSE NULL
		END,
		quota_read_unsupported=provider_outages.quota_read_unsupported,
		updated_at=GREATEST(provider_outages.updated_at,EXCLUDED.updated_at)
	WHERE provider_outages.last_observed_at<=EXCLUDED.last_observed_at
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
		nullableRecordTime(insertNextProbeAt),
		nullableRecordTime(insertLastProbeAt),
		insertLastProbeResult,
		insertLastProbeDetail,
		insertProbeAttempts,
		outage.QuotaReadUnsupported,
		recordTime(updatedAt),
		staleActiveProbe,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		current, found, readErr := s.ProviderOutage(ctx, scope)
		if readErr != nil {
			return providercapacity.Outage{}, readErr
		}
		if !found {
			return providercapacity.Outage{}, corestore.ErrNotFound
		}
		return current, nil
	}
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) ScheduleProviderOutageProbe(ctx context.Context, scope providercapacity.OutageScope, scheduledAt time.Time) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil || scheduledAt.IsZero() {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	existing, found, err := s.MatchingProviderOutage(ctx, scope)
	if err != nil || !found {
		return providercapacity.Outage{}, false, err
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET last_observed_at=GREATEST(last_observed_at,$5),
			next_probe_at=$5,
			probe_attempts=0,
			probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			updated_at=GREATEST(updated_at,$5)
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND provider=$4
			AND (probe_issue_id='' OR (probe_expires_at IS NOT NULL AND probe_expires_at<=$5))
		RETURNING `+providerOutageColumns,
		s.organization,
		existing.Scope.BackendID,
		existing.Scope.BackendKind,
		existing.Scope.Provider,
		recordTime(scheduledAt),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return row, true, nil
}

func (s *session) ObserveProviderOutageStatus(ctx context.Context, outage providercapacity.Outage, observed claimstore.ProviderOutageObserved) (providercapacity.Outage, bool, error) {
	scope := outage.Scope.Normalize()
	if err := scope.Validate(); err != nil ||
		outage.DetectedAt.IsZero() ||
		outage.UpdatedAt.IsZero() ||
		outage.ProbeAttempts < 0 ||
		observed.DetectedAt.IsZero() ||
		!observed.HasProbeAttempts ||
		observed.ProbeAttempts < 0 ||
		observed.UpdatedAt.IsZero() {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET last_probe_at=$6,
			next_probe_at=$7,
			last_probe_result=$8,
			last_probe_detail=$11,
			probe_attempts=$10,
			probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			quota_read_unsupported=$12,
			updated_at=GREATEST(updated_at,$9)
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND provider=$4
			AND detected_at=$5
			AND probe_attempts=$13
			AND updated_at=$14
			AND (probe_issue_id='' OR (probe_expires_at IS NOT NULL AND probe_expires_at<=$9))
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		recordTime(observed.DetectedAt),
		nullableRecordTime(outage.LastProbeAt),
		nullableRecordTime(outage.NextProbeAt),
		clampString(outage.LastProbeResult, 64),
		recordTime(outage.UpdatedAt),
		outage.ProbeAttempts,
		clampString(outage.LastProbeDetail, 1024),
		outage.QuotaReadUnsupported,
		observed.ProbeAttempts,
		recordTime(observed.UpdatedAt),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, false, nil
	}
	if err != nil {
		return providercapacity.Outage{}, false, mapError(ctx, err)
	}
	return row, true, nil
}

func (s *session) ClaimProviderOutageProbe(ctx context.Context, claim claimstore.ProviderOutageProbeClaim) (providercapacity.Outage, error) {
	scope := claim.Scope.Normalize()
	issueID := clampString(claim.IssueID, 256)
	leaseID := clampString(claim.LeaseID, 128)
	if err := scope.Validate(); err != nil || issueID == "" || claim.ClaimedAt.IsZero() || !claim.ExpiresAt.After(claim.ClaimedAt) || claim.FencingToken < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	if leaseID != "" && claim.FencingToken > 0 {
		existing, err := scanProviderOutage(s.db.QueryRow(ctx, `SELECT `+providerOutageColumns+`
			FROM provider_outages
			WHERE organization_id=$1
				AND backend_id=$2
				AND backend_kind=$3
				AND provider=$4
				AND probe_issue_id=$5
				AND probe_lease_id=$6
				AND probe_fencing_token=$7
				AND (probe_expires_at IS NULL OR probe_expires_at>$8)`,
			s.organization,
			scope.BackendID,
			scope.BackendKind,
			scope.Provider,
			issueID,
			leaseID,
			claim.FencingToken,
			recordTime(claim.ClaimedAt),
		))
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return providercapacity.Outage{}, mapError(ctx, err)
		}
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET probe_claim_id='probe_' || replace(gen_random_uuid()::text, '-', ''),
			probe_issue_id=$5,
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
		leaseID,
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
		WHERE organization_id=$1 AND probe_lease_id=$2 AND probe_fencing_token=$3 AND probe_issue_id<>'' AND (probe_expires_at IS NULL OR probe_expires_at>$5)`,
		s.organization, leaseID, fencingToken, recordTime(expiresAt), recordTime(now))
	return mapError(ctx, err)
}

func (s *session) RetireProviderOutageProbesByLease(ctx context.Context, leaseID string, fencingToken int64, now time.Time) error {
	leaseID = clampString(leaseID, 128)
	if leaseID == "" || fencingToken <= 0 || now.IsZero() {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE provider_outages
		SET probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			next_probe_at=CASE WHEN resume_at IS NOT NULL AND resume_at>$4 THEN $4 ELSE next_probe_at END,
			updated_at=$4
		WHERE organization_id=$1
			AND probe_lease_id=$2
			AND probe_fencing_token=$3
			AND probe_issue_id<>''`,
		s.organization, leaseID, fencingToken, recordTime(now))
	return mapError(ctx, err)
}

func probeOwnerPredicate(issueParam, runnerParam, leaseParam, tokenParam, attemptParam, claimIDParam, nowParam string) string {
	return `(
		probe_issue_id<>''
		AND (probe_expires_at IS NULL OR probe_expires_at>` + nowParam + `)
		AND (
			(
				probe_lease_id<>''
				AND ` + leaseParam + `<>''
				AND probe_lease_id=` + leaseParam + `
				AND ` + tokenParam + `>0
				AND probe_fencing_token=` + tokenParam + `
				AND (` + issueParam + `='' OR probe_issue_id=` + issueParam + `)
				AND (` + runnerParam + `='' OR probe_runner_id='' OR probe_runner_id=` + runnerParam + `)
				AND (` + attemptParam + `<=0 OR probe_attempts=` + attemptParam + `)
				AND (` + claimIDParam + `='' OR probe_claim_id=` + claimIDParam + `)
			)
			OR
			(
				probe_lease_id=''
				AND ` + leaseParam + `=''
				AND ` + tokenParam + `=0
				AND ` + issueParam + `<>''
				AND probe_issue_id=` + issueParam + `
				AND (probe_runner_id='' OR probe_runner_id=` + runnerParam + `)
				AND ` + attemptParam + `>0
				AND probe_attempts=` + attemptParam + `
				AND ` + claimIDParam + `<>''
				AND probe_claim_id=` + claimIDParam + `
			)
		)
	)`
}

func (s *session) ReleaseProviderOutageProbe(ctx context.Context, scope providercapacity.OutageScope, owner claimstore.ProviderOutageProbeOwner, now time.Time) (providercapacity.Outage, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil || now.IsZero() || owner.FencingToken < 0 || owner.ProbeAttempt < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			next_probe_at=CASE WHEN resume_at IS NOT NULL AND resume_at>$5 THEN $5 ELSE next_probe_at END,
			updated_at=$5
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND ($4='' OR provider='' OR provider=$4)
			AND `+probeOwnerPredicate("$6", "$7", "$8", "$9", "$10", "$11", "$5")+`
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		recordTime(now),
		clampString(owner.IssueID, 256),
		clampString(owner.RunnerID, 128),
		clampString(owner.LeaseID, 128),
		owner.FencingToken,
		owner.ProbeAttempt,
		clampString(owner.ClaimID, 128),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, claimstore.ErrProviderProbeNotOwned
	}
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) DeferProviderOutageProbe(ctx context.Context, input claimstore.ProviderOutageProbeDefer) (providercapacity.Outage, error) {
	scope := input.Scope.Normalize()
	if err := scope.Validate(); err != nil || input.FailedAt.IsZero() || input.UpdatedAt.IsZero() || input.Owner.FencingToken < 0 || input.Owner.ProbeAttempt < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			probe_attempts=GREATEST(probe_attempts,1),
			last_probe_at=$5,
			last_probe_result=$6,
			last_probe_detail=$7,
			next_probe_at=$8,
			updated_at=$9
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND ($4='' OR provider='' OR provider=$4)
			AND `+probeOwnerPredicate("$10", "$11", "$12", "$13", "$14", "$15", "$9")+`
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		recordTime(input.FailedAt),
		clampString(input.LastProbeResult, 64),
		clampString(input.LastProbeDetail, 1024),
		nullableRecordTime(input.NextProbeAt),
		recordTime(input.UpdatedAt),
		clampString(input.Owner.IssueID, 256),
		clampString(input.Owner.RunnerID, 128),
		clampString(input.Owner.LeaseID, 128),
		input.Owner.FencingToken,
		input.Owner.ProbeAttempt,
		clampString(input.Owner.ClaimID, 128),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, claimstore.ErrProviderProbeNotOwned
	}
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) ReportProviderOutageProbeFailure(ctx context.Context, outage providercapacity.Outage, owner claimstore.ProviderOutageProbeOwner) (providercapacity.Outage, error) {
	scope := outage.Scope.Normalize()
	if err := scope.Validate(); err != nil || outage.LastObservedAt.IsZero() || owner.FencingToken < 0 || owner.ProbeAttempt < 0 {
		return providercapacity.Outage{}, claimstore.ErrInvalidCandidateFact
	}
	updatedAt := outage.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = outage.LastObservedAt
	}
	appliesToOutage := `(last_observed_at<=$8 OR (probe_claimed_at IS NOT NULL AND last_observed_at<=probe_claimed_at))`
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `UPDATE provider_outages
		SET kind=CASE WHEN `+appliesToOutage+` THEN $5 ELSE kind END,
			reason=CASE WHEN `+appliesToOutage+` THEN $6 ELSE reason END,
			trigger=CASE WHEN `+appliesToOutage+` THEN $7 ELSE trigger END,
			last_observed_at=GREATEST(last_observed_at,$8),
			reset_at=CASE WHEN `+appliesToOutage+` THEN $9 ELSE reset_at END,
			resume_at=CASE WHEN `+appliesToOutage+` THEN $10 ELSE resume_at END,
			next_probe_at=CASE WHEN `+appliesToOutage+` THEN $11 ELSE next_probe_at END,
			last_probe_at=CASE WHEN `+appliesToOutage+` THEN GREATEST(COALESCE(probe_claimed_at,$12),$12) ELSE $12 END,
			last_probe_result=$13,
			last_probe_detail=$14,
			probe_attempts=GREATEST(probe_attempts,1),
			probe_claim_id='',
			probe_issue_id='',
			probe_runner_id='',
			probe_lease_id='',
			probe_fencing_token=0,
			probe_claimed_at=NULL,
			probe_expires_at=NULL,
			updated_at=GREATEST(updated_at,$15)
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND ($4='' OR provider='' OR provider=$4)
			AND `+probeOwnerPredicate("$16", "$17", "$18", "$19", "$20", "$21", "$15")+`
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		clampString(outage.Kind, 128),
		clampString(outage.Reason, 1024),
		clampString(outage.Trigger, 128),
		recordTime(outage.LastObservedAt),
		nullableRecordTime(outage.ResetAt),
		nullableRecordTime(outage.ResumeAt),
		nullableRecordTime(outage.NextProbeAt),
		nullableRecordTime(outage.LastProbeAt),
		clampString(outage.LastProbeResult, 64),
		clampString(outage.LastProbeDetail, 1024),
		recordTime(updatedAt),
		clampString(owner.IssueID, 256),
		clampString(owner.RunnerID, 128),
		clampString(owner.LeaseID, 128),
		owner.FencingToken,
		owner.ProbeAttempt,
		clampString(owner.ClaimID, 128),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return providercapacity.Outage{}, claimstore.ErrProviderProbeNotOwned
	}
	if err != nil {
		return providercapacity.Outage{}, mapError(ctx, err)
	}
	return row, nil
}

func (s *session) RecoverProviderOutage(ctx context.Context, scope providercapacity.OutageScope, owner claimstore.ProviderOutageProbeOwner, observed claimstore.ProviderOutageObserved, capacityProbe bool, now time.Time) (providercapacity.Outage, bool, error) {
	scope = scope.Normalize()
	if err := scope.Validate(); err != nil || now.IsZero() || owner.FencingToken < 0 || owner.ProbeAttempt < 0 {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	if !capacityProbe && (observed.DetectedAt.IsZero() || !observed.HasProbeAttempts || observed.ProbeAttempts < 0 || observed.UpdatedAt.IsZero()) {
		return providercapacity.Outage{}, false, claimstore.ErrInvalidCandidateFact
	}
	row, err := scanProviderOutage(s.db.QueryRow(ctx, `DELETE FROM provider_outages
		WHERE organization_id=$1
			AND backend_id=$2
			AND backend_kind=$3
			AND (provider=$4 OR ($5 AND ($4='' OR provider='')))
			AND (
				(
					NOT $5
					AND (probe_issue_id='' OR (probe_expires_at IS NOT NULL AND probe_expires_at<=$11))
					AND detected_at=$12
					AND probe_attempts=$13
					AND updated_at=$14
				)
				OR (
					$5
					AND (($15::timestamptz IS NOT NULL AND last_observed_at<=$15::timestamptz) OR (probe_claimed_at IS NOT NULL AND last_observed_at<=probe_claimed_at))
					AND `+probeOwnerPredicate("$6", "$7", "$8", "$9", "$10", "$16", "$11")+`
				)
			)
		RETURNING `+providerOutageColumns,
		s.organization,
		scope.BackendID,
		scope.BackendKind,
		scope.Provider,
		capacityProbe,
		clampString(owner.IssueID, 256),
		clampString(owner.RunnerID, 128),
		clampString(owner.LeaseID, 128),
		owner.FencingToken,
		owner.ProbeAttempt,
		recordTime(now),
		nullableRecordTime(observed.DetectedAt),
		observed.ProbeAttempts,
		nullableRecordTime(observed.UpdatedAt),
		nullableRecordTime(observed.ObservedAt),
		clampString(owner.ClaimID, 128),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		if capacityProbe {
			return providercapacity.Outage{}, false, claimstore.ErrProviderProbeNotOwned
		}
		if _, found, readErr := s.ProviderOutage(ctx, scope); readErr != nil {
			return providercapacity.Outage{}, false, readErr
		} else if found {
			return providercapacity.Outage{}, false, claimstore.ErrProviderProbeNotOwned
		}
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
		WHERE organization_id=$1 AND backend_id=$2 AND backend_kind=$3 AND provider=$4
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
	normalized := strings.ToLower(strings.TrimSpace(filter))
	rows, err := s.db.Query(ctx, `DELETE FROM provider_outages
		WHERE organization_id=$1
			AND (
				$2=''
				OR backend_id=$2
				OR backend_kind=$2
				OR provider=$2
				OR (backend_id<>'' AND provider<>'' AND (backend_id || '/' || provider)=$2)
			)
		RETURNING `+providerOutageColumns,
		s.organization, normalized)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	cleared := []providercapacity.Outage{}
	for rows.Next() {
		deleted, err := scanProviderOutage(rows)
		if err != nil {
			return nil, mapError(ctx, err)
		}
		cleared = append(cleared, deleted)
	}
	return cleared, mapError(ctx, rows.Err())
}
