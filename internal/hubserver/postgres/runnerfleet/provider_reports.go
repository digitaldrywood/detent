package runnerfleet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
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
	rows, err := tx.DB.Query(ctx, `SELECT backend,provider,account_alias,account_label,account_state,shared_account_alias,billing,max_concurrent,availability,observed_at,reset_at FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2 ORDER BY backend`, tx.Organization, runnerID)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	reports := make([]providercapacity.Report, 0)
	indices := make(map[string]int)
	for rows.Next() {
		var report providercapacity.Report
		var resetAt pgtype.Timestamptz
		if err := rows.Scan(&report.Backend, &report.Provider, &report.AccountAlias, &report.AccountLabel, &report.AccountState, &report.SharedAccountAlias, &report.Billing, &report.MaxConcurrent, &report.Availability, &report.ObservedAt, &resetAt); err != nil {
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
	if len(reports) == 0 {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		return nil
	}
	backends := make([]string, 0, len(reports))
	for _, report := range reports {
		backends = append(backends, report.Backend)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_reports WHERE organization_id=$1 AND runner_id=$2 AND NOT (backend = ANY($3::text[]))`, tx.Organization, runnerID, backends); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if err := upsertRunnerProviderReports(ctx, tx, tables[0]); err != nil {
		return err
	}
	modelsEqual, err := ReportRowsMatch(ctx, tx, runnerID, "", []ReportRows{tables[1]})
	if err != nil {
		return err
	}
	if !modelsEqual {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_report_models WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if err := InsertCurrentRows(ctx, tx, tables[1]); err != nil {
			return err
		}
		if err := InsertCurrentRows(ctx, tx, tables[2]); err != nil {
			return err
		}
	} else {
		effortsEqual, err := ReportRowsMatch(ctx, tx, runnerID, "", []ReportRows{tables[2]})
		if err != nil {
			return err
		}
		if !effortsEqual {
			if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_model_efforts WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
				return pgcore.MapError(ctx, err)
			}
			if err := InsertCurrentRows(ctx, tx, tables[2]); err != nil {
				return err
			}
		}
	}
	windowsEqual, err := ReportRowsMatch(ctx, tx, runnerID, "", []ReportRows{tables[3]})
	if err != nil {
		return err
	}
	if !windowsEqual {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_provider_usage_windows WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if err := InsertCurrentRows(ctx, tx, tables[3]); err != nil {
			return err
		}
	}
	return nil
}

func upsertRunnerProviderReports(ctx context.Context, tx pgcore.Transaction, table ReportRows) error {
	if len(table.Rows) == 0 {
		return nil
	}
	input, args, err := table.Input(nil)
	if err != nil {
		return err
	}
	query := `INSERT INTO ` + table.Name + ` (` + table.Columns + `) ` + input + `
		ON CONFLICT (organization_id, runner_id, backend) DO UPDATE SET
			provider=EXCLUDED.provider,
			account_alias=EXCLUDED.account_alias,
			account_label=EXCLUDED.account_label,
			account_state=EXCLUDED.account_state,
			shared_account_alias=EXCLUDED.shared_account_alias,
			billing=EXCLUDED.billing,
			max_concurrent=EXCLUDED.max_concurrent,
			availability=EXCLUDED.availability,
			observed_at=EXCLUDED.observed_at,
			reset_at=EXCLUDED.reset_at
		WHERE (runner_provider_reports.provider,runner_provider_reports.account_alias,runner_provider_reports.account_label,runner_provider_reports.account_state,runner_provider_reports.shared_account_alias,runner_provider_reports.billing,runner_provider_reports.max_concurrent,runner_provider_reports.availability,runner_provider_reports.observed_at,runner_provider_reports.reset_at)
			IS DISTINCT FROM (EXCLUDED.provider,EXCLUDED.account_alias,EXCLUDED.account_label,EXCLUDED.account_state,EXCLUDED.shared_account_alias,EXCLUDED.billing,EXCLUDED.max_concurrent,EXCLUDED.availability,EXCLUDED.observed_at,EXCLUDED.reset_at)`
	if _, err := tx.DB.Exec(ctx, query, args...); err != nil {
		return pgcore.MapError(ctx, err)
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

func ProviderCapacityDeclarations(ctx context.Context, tx pgcore.Transaction) ([]providercapacity.Declaration, error) {
	rows, err := tx.DB.Query(ctx, `SELECT backend,provider,account_alias,shared_account_alias,max_concurrent FROM provider_capacity_declarations WHERE organization_id=$1 ORDER BY backend`, tx.Organization)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	declarations := []providercapacity.Declaration{}
	for rows.Next() {
		var d providercapacity.Declaration
		if err := rows.Scan(&d.Backend, &d.Provider, &d.AccountAlias, &d.SharedAccountAlias, &d.MaxConcurrent); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		declarations = append(declarations, d)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if providercapacity.ValidateDeclarations(declarations) != nil {
		return nil, corestore.ErrInvalidPage
	}
	return declarations, nil
}

func lockProviderCapacityDeclarations(ctx context.Context, tx pgcore.Transaction) error {
	key := fmt.Sprintf("provider_capacity_declarations:%d:%s", len(tx.Organization), tx.Organization)
	var acquired any
	return pgcore.MapError(ctx, tx.DB.QueryRow(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key).Scan(&acquired))
}

func ReplaceProviderCapacityDeclarations(ctx context.Context, tx pgcore.Transaction, declarations []providercapacity.Declaration, now time.Time) error {
	if now.IsZero() || providercapacity.ValidateDeclarations(declarations) != nil {
		return runnerstore.ErrInvalidRecord
	}
	if err := lockProviderCapacityDeclarations(ctx, tx); err != nil {
		return err
	}
	if len(declarations) == 0 {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM provider_capacity_declarations WHERE organization_id=$1`, tx.Organization); err != nil {
			return pgcore.MapError(ctx, err)
		}
		return nil
	}
	backends := make([]string, 0, len(declarations))
	for _, d := range declarations {
		backends = append(backends, d.Backend)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM provider_capacity_declarations WHERE organization_id=$1 AND NOT (backend = ANY($2::text[]))`, tx.Organization, backends); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, d := range declarations {
		if _, err := tx.DB.Exec(ctx, `INSERT INTO provider_capacity_declarations (organization_id,backend,provider,account_alias,shared_account_alias,max_concurrent,updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (organization_id,backend) DO UPDATE SET
				provider=EXCLUDED.provider,
				account_alias=EXCLUDED.account_alias,
				shared_account_alias=EXCLUDED.shared_account_alias,
				max_concurrent=EXCLUDED.max_concurrent,
				updated_at=EXCLUDED.updated_at
			WHERE (provider_capacity_declarations.provider,provider_capacity_declarations.account_alias,provider_capacity_declarations.shared_account_alias,provider_capacity_declarations.max_concurrent)
				IS DISTINCT FROM (EXCLUDED.provider,EXCLUDED.account_alias,EXCLUDED.shared_account_alias,EXCLUDED.max_concurrent)`,
			tx.Organization, d.Backend, d.Provider, d.AccountAlias, d.SharedAccountAlias, d.MaxConcurrent, now.UTC()); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func ClearProviderCapacityOutages(ctx context.Context, tx pgcore.Transaction, filter runnerstore.ProviderCapacityClearFilter, now time.Time) (runnerstore.ProviderCapacityClearCounts, error) {
	if now.IsZero() {
		return runnerstore.ProviderCapacityClearCounts{}, runnerstore.ErrInvalidRecord
	}
	projectID := string(filter.ProjectID)
	if projectID != "" {
		var exists int
		err := tx.DB.QueryRow(ctx, `SELECT 1 FROM projects WHERE organization_id=$1 AND id=$2 AND deleted_at IS NULL`, tx.Organization, projectID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return runnerstore.ProviderCapacityClearCounts{}, corestore.ErrNotFound
		}
		if err != nil {
			return runnerstore.ProviderCapacityClearCounts{}, pgcore.MapError(ctx, err)
		}
	}
	var requested int
	var err error
	if filter.Backend == "" && filter.Provider == "" && filter.Filter == "" {
		err = tx.DB.QueryRow(ctx, `SELECT COUNT(*)
			FROM runner_identities r
			WHERE r.organization_id=$1 AND r.removed_at IS NULL
				AND ($2='' OR r.scope='organization' OR EXISTS(
					SELECT 1 FROM token_grants g
					WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=$2
				))`, tx.Organization, projectID).Scan(&requested)
	} else {
		err = tx.DB.QueryRow(ctx, `SELECT COUNT(DISTINCT p.runner_id)
			FROM runner_provider_reports p
			JOIN runner_identities r ON r.organization_id=p.organization_id AND r.runner_id=p.runner_id
			WHERE p.organization_id=$1 AND r.removed_at IS NULL
				AND ($2='' OR r.scope='organization' OR EXISTS(
					SELECT 1 FROM token_grants g
					WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=$2
				))
				AND (
					($3<>'' AND $4<>'' AND LOWER(p.backend)=LOWER($3) AND LOWER(p.provider)=LOWER($4))
					OR ($5<>'' AND (LOWER(p.backend)=LOWER($5) OR LOWER(p.provider)=LOWER($5)))
				)`, tx.Organization, projectID, filter.Backend, filter.Provider, filter.Filter).Scan(&requested)
	}
	if err != nil {
		return runnerstore.ProviderCapacityClearCounts{}, pgcore.MapError(ctx, err)
	}
	var lockKeys []providerAccountLockKey
	err = func() error {
		rows, err := tx.DB.Query(ctx, `SELECT DISTINCT p.provider,p.shared_account_alias
			FROM runner_provider_reports p
			JOIN runner_identities r ON r.organization_id=p.organization_id AND r.runner_id=p.runner_id
			WHERE p.organization_id=$1 AND r.removed_at IS NULL AND p.availability='exhausted' AND p.shared_account_alias<>''
				AND ($2='' OR r.scope='organization' OR EXISTS(
					SELECT 1 FROM token_grants g
					WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=$2
				))
				AND (
					($3='' AND $4='' AND $5='')
					OR ($3<>'' AND $4<>'' AND LOWER(p.backend)=LOWER($3) AND LOWER(p.provider)=LOWER($4))
					OR ($5<>'' AND (LOWER(p.backend)=LOWER($5) OR LOWER(p.provider)=LOWER($5)))
				)
			ORDER BY p.provider,p.shared_account_alias`, tx.Organization, projectID, filter.Backend, filter.Provider, filter.Filter)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
		defer rows.Close()
		for rows.Next() {
			var key providerAccountLockKey
			if err := rows.Scan(&key.provider, &key.alias); err != nil {
				return pgcore.MapError(ctx, err)
			}
			lockKeys = append(lockKeys, key)
		}
		return pgcore.MapError(ctx, rows.Err())
	}()
	if err != nil {
		return runnerstore.ProviderCapacityClearCounts{}, err
	}
	for _, key := range lockKeys {
		if err := lockRunnerProviderSharedAccount(ctx, tx, key.provider, key.alias); err != nil {
			return runnerstore.ProviderCapacityClearCounts{}, err
		}
	}
	tag, err := tx.DB.Exec(ctx, `UPDATE runner_provider_reports p
		SET availability='available',
			reset_at=NULL,
			observed_at=CASE
				WHEN p.observed_at<=$6 AND p.observed_at+interval '2 minutes'>$6 THEN $6
				ELSE p.observed_at
			END
		FROM runner_identities r
		WHERE p.organization_id=$1 AND r.organization_id=p.organization_id AND r.runner_id=p.runner_id
			AND r.removed_at IS NULL AND p.availability='exhausted'
			AND ($2='' OR r.scope='organization' OR EXISTS(
				SELECT 1 FROM token_grants g
				WHERE g.organization_id=r.organization_id AND g.token_id=r.token_id AND g.project_id=$2
			))
			AND (
				($3='' AND $4='' AND $5='')
				OR ($3<>'' AND $4<>'' AND LOWER(p.backend)=LOWER($3) AND LOWER(p.provider)=LOWER($4))
				OR ($5<>'' AND (LOWER(p.backend)=LOWER($5) OR LOWER(p.provider)=LOWER($5)))
			)`, tx.Organization, projectID, filter.Backend, filter.Provider, filter.Filter, now.UTC())
	if err != nil {
		return runnerstore.ProviderCapacityClearCounts{}, pgcore.MapError(ctx, err)
	}
	outageTag, err := tx.DB.Exec(ctx, `DELETE FROM provider_outages
		WHERE organization_id=$1
			AND (
				($2='' AND $3='' AND $4='')
				OR ($2<>'' AND $3<>'' AND (backend_id=LOWER($2) OR backend_kind=LOWER($2)) AND (provider='' OR provider=LOWER($3)))
				OR ($4<>'' AND (backend_id=LOWER($4) OR backend_kind=LOWER($4) OR provider=LOWER($4)))
			)`, tx.Organization, filter.Backend, filter.Provider, filter.Filter)
	if err != nil {
		return runnerstore.ProviderCapacityClearCounts{}, pgcore.MapError(ctx, err)
	}
	return runnerstore.ProviderCapacityClearCounts{
		Requested: requested,
		Applied:   requested,
		Cleared:   int(tag.RowsAffected()) + int(outageTag.RowsAffected()),
	}, nil
}
