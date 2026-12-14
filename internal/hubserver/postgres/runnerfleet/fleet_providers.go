package runnerfleet

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
)

func RunnerProviderAccount(ctx context.Context, tx pgcore.Transaction, key runnerstore.ProviderAccountKey, now time.Time) (runnerstore.ProviderAccountCapacity, error) {
	var result runnerstore.ProviderAccountCapacity
	err := tx.DB.QueryRow(ctx, `SELECT
    COALESCE(bool_or(p.runner_id=$4 AND p.backend=$7 AND COALESCE(NULLIF(d.account_alias,''),p.account_alias)=$6),false),
    COALESCE(min(NULLIF(COALESCE(NULLIF(d.max_concurrent,0),p.max_concurrent),0)),0)::integer,
    CASE
        WHEN count(*)=0 THEN 'unknown'
        WHEN bool_or(CASE WHEN p.observed_at>$3 OR p.observed_at+interval '2 minutes'<=$3 OR p.reset_at<=$3 THEN 'unknown' ELSE p.availability END='exhausted') THEN 'exhausted'
        WHEN bool_or(CASE WHEN p.observed_at>$3 OR p.observed_at+interval '2 minutes'<=$3 OR p.reset_at<=$3 THEN 'unknown' ELSE p.availability END='unknown') THEN 'unknown'
        ELSE 'available'
    END
FROM runner_provider_reports p
JOIN runner_identities r ON r.organization_id=p.organization_id AND r.runner_id=p.runner_id AND r.removed_at IS NULL AND r.expires_at>$3
JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id AND t.scope='worker' AND t.key_kind='service' AND t.revoked_at IS NULL AND t.created_at<=$3 AND (t.expires_at IS NULL OR t.expires_at>$3)
LEFT JOIN provider_capacity_declarations d ON d.organization_id=p.organization_id AND d.backend=p.backend AND d.provider=p.provider
WHERE p.organization_id=$1 AND p.provider=$2
AND COALESCE(NULLIF(d.shared_account_alias,''),p.shared_account_alias)=$5
AND ($5<>'' OR (p.runner_id=$4 AND COALESCE(NULLIF(d.account_alias,''),p.account_alias)=$6))`, tx.Organization, key.Provider, now, key.RunnerID, key.SharedAccountAlias, key.AccountAlias, key.Backend).Scan(&result.SelectedReport, &result.MaxConcurrent, &result.State)
	return result, pgcore.MapError(ctx, err)
}

func fleetProviderRecords(ctx context.Context, tx pgcore.Transaction, records []runnerstore.FleetRecord, runnerIndices map[string]int, ids []string) error {
	rows, err := tx.DB.Query(ctx, `SELECT runner_id,backend,provider,account_alias,account_label,account_state,shared_account_alias,billing,max_concurrent,availability,observed_at,reset_at FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=ANY($2) ORDER BY runner_id, backend`, tx.Organization, ids)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	reports := make(map[string][]providercapacity.Report)
	indices := make(map[[2]string]int)
	for rows.Next() {
		var runnerID string
		var report providercapacity.Report
		var resetAt pgtype.Timestamptz
		if err := rows.Scan(&runnerID, &report.Backend, &report.Provider, &report.AccountAlias, &report.AccountLabel, &report.AccountState, &report.SharedAccountAlias, &report.Billing, &report.MaxConcurrent, &report.Availability, &report.ObservedAt, &resetAt); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if resetAt.Valid {
			report.ResetAt = resetAt.Time
		}
		report.Models = []string{}
		report.ModelDetails = []providercapacity.ModelDetail{}
		report.UsageWindows = []providercapacity.UsageWindow{}
		indices[[2]string{runnerID, report.Backend}] = len(reports[runnerID])
		reports[runnerID] = append(reports[runnerID], report)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return err
	}
	rows, err = tx.DB.Query(ctx, `SELECT runner_id,backend,model_id,has_detail,label,model_provider,is_default,default_reasoning_effort,legacy FROM runner_provider_report_models WHERE organization_id=$1 AND runner_id=ANY($2) ORDER BY runner_id, backend,position`, tx.Organization, ids)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var runnerID string
		var backend, id, label, provider, defaultEffort string
		var hasDetail, isDefault, legacy bool
		if err := rows.Scan(&runnerID, &backend, &id, &hasDetail, &label, &provider, &isDefault, &defaultEffort, &legacy); err != nil {
			return pgcore.MapError(ctx, err)
		}
		index, ok := indices[[2]string{runnerID, backend}]
		if !ok {
			return corestore.ErrInvalidPage
		}
		report := &reports[runnerID][index]
		report.Models = append(report.Models, id)
		if hasDetail {
			report.ModelDetails = append(report.ModelDetails, providercapacity.ModelDetail{ID: id, Label: label, Provider: provider, Default: isDefault, DefaultReasoningEffort: defaultEffort, Legacy: legacy})
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return err
	}
	rows, err = tx.DB.Query(ctx, `SELECT runner_id,backend,model_id,position,effort FROM runner_provider_model_efforts WHERE organization_id=$1 AND runner_id=ANY($2) ORDER BY runner_id, backend,model_id,position`, tx.Organization, ids)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var runnerID string
		var backend, model, effort string
		var position int
		if err := rows.Scan(&runnerID, &backend, &model, &position, &effort); err != nil {
			return pgcore.MapError(ctx, err)
		}
		index, ok := indices[[2]string{runnerID, backend}]
		if !ok {
			return corestore.ErrInvalidPage
		}
		for i := range reports[runnerID][index].ModelDetails {
			if reports[runnerID][index].ModelDetails[i].ID == model {
				reports[runnerID][index].ModelDetails[i].ReasoningEfforts = append(reports[runnerID][index].ModelDetails[i].ReasoningEfforts, effort)
				break
			}
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return err
	}
	rows, err = tx.DB.Query(ctx, `SELECT runner_id,backend,kind,percent_used,reset_at,observed_at FROM runner_provider_usage_windows WHERE organization_id=$1 AND runner_id=ANY($2) ORDER BY runner_id, backend,position`, tx.Organization, ids)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var runnerID string
		var backend, kind string
		var percent pgtype.Float8
		var resetAt, observedAt pgtype.Timestamptz
		if err := rows.Scan(&runnerID, &backend, &kind, &percent, &resetAt, &observedAt); err != nil {
			return pgcore.MapError(ctx, err)
		}
		index, ok := indices[[2]string{runnerID, backend}]
		if !ok {
			return corestore.ErrInvalidPage
		}
		window := providercapacity.UsageWindow{Kind: kind}
		if percent.Valid {
			value := percent.Float64
			window.PercentUsed = &value
		}
		if resetAt.Valid {
			window.ResetAt = resetAt.Time
		}
		if observedAt.Valid {
			window.ObservedAt = observedAt.Time
		}
		reports[runnerID][index].UsageWindows = append(reports[runnerID][index].UsageWindows, window)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return err
	}
	for id, report := range reports {
		if len(report) > 32 || providercapacity.Validate(report) != nil {
			return corestore.ErrInvalidPage
		}
		records[runnerIndices[id]].Reports = report
	}
	return nil
}
