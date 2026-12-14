package billingrecords

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func ApplyBillingUsage(ctx context.Context, tx pgcore.Transaction, receipt billingstore.UsageReceipt, limit int64) (billingstore.UsageResult, error) {
	if err := tx.CheckOrganization(receipt.OrganizationID); err != nil {
		return billingstore.UsageResult{}, err
	}
	if receipt.ID == "" || receipt.Metric == "" || receipt.Amount <= 0 || limit < 0 || receipt.WindowStart.IsZero() {
		return billingstore.UsageResult{}, billingstore.ErrInvalidUsage
	}
	window := receipt.WindowStart.UTC()
	if err := tx.Queries.EnsureBillingUsageWindow(ctx, pgquery.EnsureBillingUsageWindowParams{OrganizationID: tx.Organization, WindowStart: window, Metric: receipt.Metric}); err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	used, err := tx.Queries.LockBillingUsageWindow(ctx, pgquery.LockBillingUsageWindowParams{OrganizationID: tx.Organization, WindowStart: window, Metric: receipt.Metric})
	if err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	previous, err := tx.Queries.BillingUsageReceipt(ctx, pgquery.BillingUsageReceiptParams{OrganizationID: tx.Organization, ReceiptID: receipt.ID})
	if err == nil {
		if !previous.WindowStart.Equal(window) || previous.Metric != receipt.Metric || previous.Amount != receipt.Amount {
			return billingstore.UsageResult{}, billingstore.ErrUsageReceiptConflict
		}
		return billingstore.UsageResult{Allowed: true, Used: used}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	if used > limit || receipt.Amount > limit-used {
		return billingstore.UsageResult{Allowed: false, Used: used}, nil
	}
	n, err := tx.Queries.CreateBillingUsageReceipt(ctx, pgquery.CreateBillingUsageReceiptParams{OrganizationID: tx.Organization, ReceiptID: receipt.ID, WindowStart: window, Metric: receipt.Metric, Amount: receipt.Amount})
	if err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	if n == 0 {
		previous, err := tx.Queries.BillingUsageReceipt(ctx, pgquery.BillingUsageReceiptParams{OrganizationID: tx.Organization, ReceiptID: receipt.ID})
		if err != nil {
			return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
		}
		if !previous.WindowStart.Equal(window) || previous.Metric != receipt.Metric || previous.Amount != receipt.Amount {
			return billingstore.UsageResult{}, billingstore.ErrUsageReceiptConflict
		}
		return billingstore.UsageResult{Allowed: true, Used: used}, nil
	}
	amount := min(receipt.Amount, max(billingstore.MaxUsageWindow-used, 0))
	if err := tx.Queries.AddBillingUsage(ctx, pgquery.AddBillingUsageParams{OrganizationID: tx.Organization, WindowStart: window, Metric: receipt.Metric, Amount: amount}); err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	used += amount
	return billingstore.UsageResult{Applied: true, Allowed: true, Used: used}, nil
}

func ChargeBillingUsageWindow(ctx context.Context, tx pgcore.Transaction, usage billingstore.Usage, limit int64) (billingstore.UsageResult, error) {
	if err := tx.CheckOrganization(usage.OrganizationID); err != nil {
		return billingstore.UsageResult{}, err
	}
	if usage.Metric == "" || usage.Amount <= 0 || limit < 0 || usage.WindowStart.IsZero() {
		return billingstore.UsageResult{}, billingstore.ErrInvalidUsage
	}
	window := usage.WindowStart.UTC()
	used, err := tx.Queries.ChargeBillingUsageWindow(ctx, pgquery.ChargeBillingUsageWindowParams{
		OrganizationID: tx.Organization, WindowStart: window, Metric: usage.Metric,
		Amount: usage.Amount, Allowance: min(limit, billingstore.MaxUsageWindow),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		used, err := BillingUsage(ctx, tx, window, usage.Metric)
		if errors.Is(err, corestore.ErrNotFound) {
			err = nil
		}
		return billingstore.UsageResult{Used: used}, err
	}
	if err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	return billingstore.UsageResult{Applied: true, Allowed: true, Used: used}, nil
}

func CollaborationBytes(ctx context.Context, tx pgcore.Transaction) (int64, error) {
	var used int64
	err := tx.DB.QueryRow(ctx, `SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes'`, tx.Organization).Scan(&used)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	if used < 0 {
		return 0, billingstore.ErrInvalidCollaborationBytes
	}
	return used, nil
}

func AdjustCollaborationBytes(ctx context.Context, tx pgcore.Transaction, state *CollaborationState, delta, limit int64) (billingstore.UsageResult, error) {
	if limit < 0 {
		return billingstore.UsageResult{}, billingstore.ErrInvalidCollaborationBytes
	}
	before := state.Used
	if !state.Locked {
		err := tx.DB.QueryRow(ctx, `SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes' FOR UPDATE`, tx.Organization).Scan(&before)
		if err != nil {
			return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
		}
		state.Locked, state.Used = true, before
	}
	if before < 0 || delta > 0 && before > math.MaxInt64-delta || delta < 0 && delta < -before {
		return billingstore.UsageResult{}, billingstore.ErrInvalidCollaborationBytes
	}
	after := before + delta
	if delta > 0 && after > limit {
		return billingstore.UsageResult{Allowed: false, Used: before}, nil
	}
	if delta == 0 {
		return billingstore.UsageResult{Allowed: true, Used: before}, nil
	}
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_usage_counters SET value=$2 WHERE organization_id=$1 AND name='collaboration_bytes'`, tx.Organization, after)
	if err != nil {
		return billingstore.UsageResult{}, pgcore.MapError(ctx, err)
	}
	rows := result.RowsAffected()
	if rows != 1 {
		state.Locked = false
		return billingstore.UsageResult{}, corestore.ErrNotFound
	}
	state.Used = after
	return billingstore.UsageResult{Applied: true, Allowed: true, Used: after}, nil
}

const (
	PruneHostedUsageReceiptsSQL = `WITH expired AS MATERIALIZED (
		SELECT receipt_id FROM (
			(SELECT window_start,receipt_id FROM hosted_usage_receipts WHERE organization_id=$1 AND window_start <= $2 AND metric IN ('http_requests','http_duration_microseconds','http_response_bytes','http_request_bytes','http_request_bytes_known') ORDER BY window_start,receipt_id LIMIT $3)
			UNION ALL
			(SELECT window_start,receipt_id FROM hosted_usage_receipts WHERE organization_id=$1 AND window_start <= $2 AND metric IN ('api_mutations','heartbeats','ingested_events') ORDER BY window_start,receipt_id LIMIT $3)
		) candidates ORDER BY window_start,receipt_id LIMIT $3
	)
	DELETE FROM hosted_usage_receipts t USING expired e WHERE t.organization_id=$1 AND t.receipt_id=e.receipt_id`
	PruneHostedUsageWindowsSQL = `WITH expired AS MATERIALIZED (
		SELECT window_start,metric FROM (
			(SELECT window_start,metric FROM hosted_usage_windows WHERE organization_id=$1 AND window_start <= $2 AND metric IN ('http_requests','http_duration_microseconds','http_response_bytes','http_request_bytes','http_request_bytes_known') ORDER BY window_start,metric LIMIT $3)
			UNION ALL
			(SELECT window_start,metric FROM hosted_usage_windows WHERE organization_id=$1 AND window_start <= $2 AND metric IN ('api_mutations','heartbeats','ingested_events') ORDER BY window_start,metric LIMIT $3)
			UNION ALL
			(SELECT window_start,metric FROM hosted_usage_windows WHERE organization_id=$1 AND window_start <= $2 AND (metric='scheduled-ci' OR starts_with(metric,'scheduled-ci/')) ORDER BY window_start,metric LIMIT $3)
		) candidates ORDER BY window_start,metric LIMIT $3
	)
	DELETE FROM hosted_usage_windows t USING expired e WHERE t.organization_id=$1 AND t.window_start=e.window_start AND t.metric=e.metric`
	PruneScheduledClaimsSQL = `WITH expired AS MATERIALIZED (
		SELECT organization_id,project_id,job_key,receipt_id FROM scheduled_ci_classification_claims
		WHERE organization_id=$1 AND expires_at <= $2
		ORDER BY expires_at,project_id,job_key LIMIT $3
	)
	DELETE FROM scheduled_ci_classification_claims t USING expired e
	WHERE t.organization_id=e.organization_id AND t.project_id=e.project_id AND t.job_key=e.job_key AND t.receipt_id=e.receipt_id AND t.expires_at <= $2`
)

func PruneRequestBillingUsage(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, limit int) error {
	if cutoff.IsZero() || limit < 1 || limit > billingstore.RequestBillingPruneBatch {
		return corestore.ErrInvalidPage
	}
	if _, err := tx.DB.Exec(ctx, PruneHostedUsageReceiptsSQL, tx.Organization, cutoff, limit); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, PruneHostedUsageWindowsSQL, tx.Organization, cutoff, limit); err != nil {
		return pgcore.MapError(ctx, err)
	}
	_, err := tx.DB.Exec(ctx, PruneScheduledClaimsSQL, tx.Organization, cutoff, limit)
	return pgcore.MapError(ctx, err)
}

func PruneRequestBillingUsageBudget(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	if cutoff.IsZero() {
		return 0, corestore.ErrInvalidPage
	}
	remaining := min(limit, billingstore.RequestBillingPruneBatch)
	deleted := 0
	for _, query := range []string{PruneHostedUsageReceiptsSQL, PruneHostedUsageWindowsSQL, PruneScheduledClaimsSQL} {
		if remaining <= 0 {
			break
		}
		tag, err := tx.DB.Exec(ctx, query, tx.Organization, cutoff, remaining)
		if err != nil {
			return deleted, pgcore.MapError(ctx, err)
		}
		n := int(tag.RowsAffected())
		deleted += n
		remaining = max(0, remaining-n)
	}
	return deleted, nil
}
