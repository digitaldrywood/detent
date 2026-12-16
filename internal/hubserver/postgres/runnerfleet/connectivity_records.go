package runnerfleet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func RunnerConnectivitySummary(ctx context.Context, tx pgcore.Transaction, runnerID string) (runnerauth.ConnectivitySummary, bool, error) {
	var summary runnerauth.ConnectivitySummary
	var lastFailureAt pgtype.Timestamptz
	err := tx.DB.QueryRow(ctx, `SELECT recent_failure_count,longest_stall_ms,last_classification,last_failure_phase,last_failure_at,last_request_id,phase_dns_count,phase_connect_count,phase_tls_count,phase_write_request_count,phase_wait_first_byte_count,phase_read_body_count,phase_unknown_count
		FROM runner_connectivity_summaries WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID).Scan(
		&summary.RecentFailureCount,
		&summary.LongestStallMS,
		&summary.LastClassification,
		&summary.LastFailurePhase,
		&lastFailureAt,
		&summary.LastRequestID,
		&summary.PhaseCounts.DNS,
		&summary.PhaseCounts.Connect,
		&summary.PhaseCounts.TLS,
		&summary.PhaseCounts.WriteRequest,
		&summary.PhaseCounts.WaitFirstByte,
		&summary.PhaseCounts.ReadBody,
		&summary.PhaseCounts.Unknown,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return runnerauth.ConnectivitySummary{}, false, nil
	}
	if err != nil {
		return runnerauth.ConnectivitySummary{}, false, pgcore.MapError(ctx, err)
	}
	if lastFailureAt.Valid {
		summary.LastFailureAt = lastFailureAt.Time.UTC()
	}
	return summary, true, nil
}

func UpsertRunnerConnectivitySummary(ctx context.Context, tx pgcore.Transaction, runnerID string, summary runnerauth.ConnectivitySummary, reportedAt time.Time, ensureRunner func() error) error {
	if runnerID == "" || summary.Validate() != nil {
		return runnerstore.ErrInvalidRecord
	}
	if err := ensureRunner(); err != nil {
		return err
	}
	var lastFailureAt pgtype.Timestamptz
	if !summary.LastFailureAt.IsZero() {
		lastFailureAt = pgtype.Timestamptz{Time: summary.LastFailureAt.UTC(), Valid: true}
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_connectivity_summaries (
			organization_id,runner_id,recent_failure_count,longest_stall_ms,last_classification,last_failure_phase,last_failure_at,last_request_id,
			phase_dns_count,phase_connect_count,phase_tls_count,phase_write_request_count,phase_wait_first_byte_count,phase_read_body_count,phase_unknown_count,reported_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT (organization_id,runner_id) DO UPDATE SET
			recent_failure_count=EXCLUDED.recent_failure_count,
			longest_stall_ms=EXCLUDED.longest_stall_ms,
			last_classification=EXCLUDED.last_classification,
			last_failure_phase=EXCLUDED.last_failure_phase,
			last_failure_at=EXCLUDED.last_failure_at,
			last_request_id=EXCLUDED.last_request_id,
			phase_dns_count=EXCLUDED.phase_dns_count,
			phase_connect_count=EXCLUDED.phase_connect_count,
			phase_tls_count=EXCLUDED.phase_tls_count,
			phase_write_request_count=EXCLUDED.phase_write_request_count,
			phase_wait_first_byte_count=EXCLUDED.phase_wait_first_byte_count,
			phase_read_body_count=EXCLUDED.phase_read_body_count,
			phase_unknown_count=EXCLUDED.phase_unknown_count,
			reported_at=EXCLUDED.reported_at`,
		tx.Organization,
		runnerID,
		summary.RecentFailureCount,
		summary.LongestStallMS,
		summary.LastClassification,
		summary.LastFailurePhase,
		lastFailureAt,
		summary.LastRequestID,
		summary.PhaseCounts.DNS,
		summary.PhaseCounts.Connect,
		summary.PhaseCounts.TLS,
		summary.PhaseCounts.WriteRequest,
		summary.PhaseCounts.WaitFirstByte,
		summary.PhaseCounts.ReadBody,
		summary.PhaseCounts.Unknown,
		reportedAt.UTC(),
	)
	return pgcore.MapError(ctx, err)
}

func fleetConnectivityRecords(ctx context.Context, tx pgcore.Transaction, records []runnerstore.FleetRecord, indices map[string]int, ids []string) error {
	rows, err := tx.DB.Query(ctx, `SELECT runner_id,recent_failure_count,longest_stall_ms,last_classification,last_failure_phase,last_failure_at,last_request_id,phase_dns_count,phase_connect_count,phase_tls_count,phase_write_request_count,phase_wait_first_byte_count,phase_read_body_count,phase_unknown_count
		FROM runner_connectivity_summaries WHERE organization_id=$1 AND runner_id=ANY($2)`, tx.Organization, ids)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var summary runnerauth.ConnectivitySummary
		var lastFailureAt pgtype.Timestamptz
		if err := rows.Scan(
			&id,
			&summary.RecentFailureCount,
			&summary.LongestStallMS,
			&summary.LastClassification,
			&summary.LastFailurePhase,
			&lastFailureAt,
			&summary.LastRequestID,
			&summary.PhaseCounts.DNS,
			&summary.PhaseCounts.Connect,
			&summary.PhaseCounts.TLS,
			&summary.PhaseCounts.WriteRequest,
			&summary.PhaseCounts.WaitFirstByte,
			&summary.PhaseCounts.ReadBody,
			&summary.PhaseCounts.Unknown,
		); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if lastFailureAt.Valid {
			summary.LastFailureAt = lastFailureAt.Time.UTC()
		}
		if idx, ok := indices[id]; ok {
			copy := summary
			records[idx].Connectivity = &copy
		}
	}
	return pgcore.MapError(ctx, rows.Err())
}
