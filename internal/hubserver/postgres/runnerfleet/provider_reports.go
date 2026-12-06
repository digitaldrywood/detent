package runnerfleet

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RunnerProviderCatalog(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID, now time.Time) ([]runnerstore.ProviderCatalogModel, error) {
	if now.IsZero() {
		return nil, runnerstore.ErrInvalidRecord
	}
	models := []runnerstore.ProviderCatalogModel{}
	if projects != nil && len(projects) == 0 {
		return models, nil
	}
	ids := make([]string, len(projects))
	for index, project := range projects {
		if project == "" {
			return nil, runnerstore.ErrInvalidRecord
		}
		ids[index] = string(project)
	}
	rows, err := tx.DB.Query(ctx, `WITH selected AS MATERIALIZED (
SELECT DISTINCT ON (m.model_id) r.runner_id,p.backend,m.position,m.model_id
FROM runner_identities r
JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
JOIN runner_provider_reports p ON p.organization_id=r.organization_id AND p.runner_id=r.runner_id
JOIN runner_provider_report_models m ON m.organization_id=p.organization_id AND m.runner_id=p.runner_id AND m.backend=p.backend
WHERE r.organization_id=$1 AND r.state='active' AND r.removed_at IS NULL AND r.expires_at>$2
AND t.scope='worker' AND t.key_kind='service' AND t.revoked_at IS NULL
AND t.created_at<=$2 AND (t.expires_at IS NULL OR t.expires_at>$2)
AND p.observed_at<=$2 AND p.observed_at>$5
AND EXISTS(SELECT 1 FROM projects project WHERE project.organization_id=r.organization_id AND project.deleted_at IS NULL
AND ($3 OR project.id=ANY($4::text[]))
AND (r.scope='organization' OR EXISTS(SELECT 1 FROM token_grants g
WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=project.id)))
ORDER BY m.model_id,r.runner_id,p.backend,m.position
)
SELECT p.provider,m.model_id,m.has_detail,m.label,m.model_provider,m.is_default,m.default_reasoning_effort,m.legacy,
ARRAY(SELECT e.effort FROM runner_provider_model_efforts e
WHERE e.organization_id=m.organization_id AND e.runner_id=m.runner_id AND e.backend=m.backend AND e.model_id=m.model_id
ORDER BY e.position)
FROM selected
JOIN runner_provider_reports p ON p.organization_id=$1 AND p.runner_id=selected.runner_id AND p.backend=selected.backend
JOIN runner_provider_report_models m ON m.organization_id=p.organization_id AND m.runner_id=p.runner_id AND m.backend=p.backend AND m.position=selected.position AND m.model_id=selected.model_id
ORDER BY selected.runner_id,selected.backend,selected.position`, tx.Organization, now, projects == nil, ids, now.Add(-providercapacity.MaxAge))
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var model runnerstore.ProviderCatalogModel
		var detail providercapacity.ModelDetail
		var hasDetail bool
		if err := rows.Scan(&model.Provider, &model.ID, &hasDetail, &detail.Label, &detail.Provider, &detail.Default, &detail.DefaultReasoningEffort, &detail.Legacy, &detail.ReasoningEfforts); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if hasDetail {
			detail.ID = model.ID
			model.Detail = &detail
		}
		models = append(models, model)
	}
	return models, pgcore.MapError(ctx, rows.Err())
}

func RunnerProviderReports(ctx context.Context, tx pgcore.Transaction, runnerID string) ([]providercapacity.Report, error) {
	rows, err := tx.DB.Query(ctx, `SELECT backend,provider,account_alias,shared_account_alias,account_identity,billing,max_concurrent,availability,observed_at,reset_at FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	reports := make([]providercapacity.Report, 0)
	indices := make(map[string]int)
	for rows.Next() {
		var report providercapacity.Report
		var resetAt pgtype.Timestamptz
		if err := rows.Scan(&report.Backend, &report.Provider, &report.AccountAlias, &report.SharedAccountAlias, &report.AccountIdentity, &report.Billing, &report.MaxConcurrent, &report.Availability, &report.ObservedAt, &resetAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if resetAt.Valid {
			report.ResetAt = resetAt.Time
		}
		report.Models = []string{}
		report.ModelDetails = []providercapacity.ModelDetail{}
		report.UsageWindows = []providercapacity.UsageWindow{}
		indices[report.Backend] = len(reports)
		reports = append(reports, report)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT backend,model_id,has_detail,label,model_provider,is_default,default_reasoning_effort,legacy FROM runner_provider_report_models WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend,position`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var backend, id, label, provider, defaultEffort string
		var hasDetail, isDefault, legacy bool
		if err := rows.Scan(&backend, &id, &hasDetail, &label, &provider, &isDefault, &defaultEffort, &legacy); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		index, ok := indices[backend]
		if !ok {
			return nil, corestore.ErrInvalidPage
		}
		report := &reports[index]
		report.Models = append(report.Models, id)
		if hasDetail {
			report.ModelDetails = append(report.ModelDetails, providercapacity.ModelDetail{ID: id, Label: label, Provider: provider, Default: isDefault, DefaultReasoningEffort: defaultEffort, Legacy: legacy})
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT backend,model_id,position,effort FROM runner_provider_model_efforts WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend,model_id,position`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var backend, model, effort string
		var position int
		if err := rows.Scan(&backend, &model, &position, &effort); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		index, ok := indices[backend]
		if !ok {
			return nil, corestore.ErrInvalidPage
		}
		for i := range reports[index].ModelDetails {
			if reports[index].ModelDetails[i].ID == model {
				reports[index].ModelDetails[i].ReasoningEfforts = append(reports[index].ModelDetails[i].ReasoningEfforts, effort)
				break
			}
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT backend,kind,percent_used,reset_at,observed_at FROM runner_provider_usage_windows WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend,position`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var backend, kind string
		var percent pgtype.Float8
		var resetAt, observedAt pgtype.Timestamptz
		if err := rows.Scan(&backend, &kind, &percent, &resetAt, &observedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		index, ok := indices[backend]
		if !ok {
			return nil, corestore.ErrInvalidPage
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
		reports[index].UsageWindows = append(reports[index].UsageWindows, window)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT backend,position,account_identity,billing FROM runner_provider_profiles WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend,position`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var backend, accountIdentity, billing string
		var position int
		if err := rows.Scan(&backend, &position, &accountIdentity, &billing); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		index, ok := indices[backend]
		if !ok {
			return nil, corestore.ErrInvalidPage
		}
		reports[index].Profiles = append(reports[index].Profiles, providercapacity.ProfileStatus{
			AccountIdentity: accountIdentity,
			Billing:         billing,
		})
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	rows, err = tx.DB.Query(ctx, `SELECT backend,profile_position,kind,percent_used,reset_at,observed_at FROM runner_provider_profile_usage_windows WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend,profile_position,position`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var backend, kind string
		var profilePos int
		var percent pgtype.Float8
		var resetAt, observedAt pgtype.Timestamptz
		if err := rows.Scan(&backend, &profilePos, &kind, &percent, &resetAt, &observedAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		index, ok := indices[backend]
		if !ok || profilePos < 0 || profilePos >= len(reports[index].Profiles) {
			return nil, corestore.ErrInvalidPage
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
		reports[index].Profiles[profilePos].UsageWindows = append(reports[index].Profiles[profilePos].UsageWindows, window)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(reports) > 32 || providercapacity.Validate(reports) != nil {
		return nil, corestore.ErrInvalidPage
	}
	return reports, nil
}

func LockRunnerProviderAccount(ctx context.Context, tx pgcore.Transaction, key runnerstore.ProviderAccountKey, now time.Time) (runnerstore.ProviderAccountCapacity, error) {
	if key.RunnerID == "" || len(key.RunnerID) > 256 || key.Provider == "" || len(key.Provider) > 128 || key.Backend == "" || len(key.Backend) > 128 || key.AccountAlias == "" || len(key.AccountAlias) > 64 || len(key.SharedAccountAlias) > 64 || now.IsZero() {
		return runnerstore.ProviderAccountCapacity{}, runnerstore.ErrInvalidRecord
	}
	if err := lockRunnerProviderSharedAccount(ctx, tx, key.Provider, key.SharedAccountAlias); err != nil {
		return runnerstore.ProviderAccountCapacity{}, err
	}
	return RunnerProviderAccount(ctx, tx, key, now)
}

func ReplaceRunnerProviderReports(ctx context.Context, tx pgcore.Transaction, readOnly bool, locked *runnerstore.Identity, runnerID string, reports []providercapacity.Report) error {
	if runnerID == "" || len(reports) > 32 || providercapacity.Validate(reports) != nil {
		return runnerstore.ErrInvalidRecord
	}
	if _, err := RunnerIdentity(ctx, tx, readOnly, locked, runnerID); err != nil {
		return err
	}
	tables := ProviderReportRows(tx.Organization, runnerID, reports)
	unchanged, err := ReportRowsMatch(ctx, tx, runnerID, "", tables)
	if err != nil {
		return err
	}
	if unchanged {
		return nil
	}
	keys := make(map[providerAccountLockKey]struct{})
	err = func() error {
		rows, err := tx.DB.Query(ctx, `SELECT provider,shared_account_alias FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2 AND shared_account_alias<>''`, tx.Organization, runnerID)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		defer rows.Close()
		for rows.Next() {
			var key providerAccountLockKey
			if err := rows.Scan(&key.provider, &key.alias); err != nil {
				return pgcore.MapError(ctx, err)
			}
			keys[key] = struct{}{}
		}
		return pgcore.MapError(ctx, rows.Err())
	}()
	if err != nil {
		return err
	}
	for _, report := range reports {
		if report.SharedAccountAlias != "" {
			keys[providerAccountLockKey{provider: report.Provider, alias: report.SharedAccountAlias}] = struct{}{}
		}
	}
	ordered := make([]providerAccountLockKey, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].provider != ordered[j].provider {
			return ordered[i].provider < ordered[j].provider
		}
		return ordered[i].alias < ordered[j].alias
	})
	for _, key := range ordered {
		if err := lockRunnerProviderSharedAccount(ctx, tx, key.provider, key.alias); err != nil {
			return err
		}
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, table := range tables {
		if err := InsertCurrentRows(ctx, tx, table); err != nil {
			return err
		}
	}
	return nil
}

type providerAccountLockKey struct {
	provider string
	alias    string
}

func lockRunnerProviderSharedAccount(ctx context.Context, tx pgcore.Transaction, provider, alias string) error {
	if alias == "" {
		return nil
	}
	key := fmt.Sprintf("%d:%s%d:%s%d:%s", len(tx.Organization), tx.Organization, len(provider), provider, len(alias), alias)
	var acquired any
	return pgcore.MapError(ctx, tx.DB.QueryRow(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key).Scan(&acquired))
}
