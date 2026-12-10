package runnerfleet

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const RunnerProjectSkillsSQL = `WITH headers AS (
			SELECT h.runner_id,h.reported_at
			FROM runner_project_skill_reports h
			JOIN runner_identities r ON r.organization_id=h.organization_id AND r.runner_id=h.runner_id
			JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
			WHERE h.organization_id=$1 AND h.project_id=$2 AND h.has_skills AND ($3='' OR h.runner_id=$3)
			AND r.state='active' AND r.removed_at IS NULL AND r.expires_at>$4 AND t.revoked_at IS NULL AND t.created_at<=$4 AND (t.expires_at IS NULL OR t.expires_at>$4)
			AND (r.scope='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=h.organization_id AND g.token_id=t.id AND g.project_id=h.project_id))
			ORDER BY h.reported_at DESC,h.runner_id LIMIT $5
		)
		SELECT s.runner_id,s.position,s.name,s.description,s.path,s.scope,s.enabled,s.user_invocable,s.invocation,h.reported_at
		FROM headers h
		JOIN runner_project_skills s ON s.organization_id=$1 AND s.project_id=$2 AND s.runner_id=h.runner_id
		ORDER BY h.reported_at DESC,s.runner_id,s.position LIMIT $5`

func RunnerProjectSkills(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, runnerID string, now time.Time, limit int) ([]runnerstore.ProjectSkill, bool, error) {
	if project == "" || now.IsZero() || limit < 1 || limit > runnerstore.MaxProjectSkills {
		return nil, false, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, RunnerProjectSkillsSQL, tx.Organization, project, runnerID, now, limit+1)
	if err != nil {
		return nil, false, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	reports := make([]runnerstore.ProjectSkill, 0, min(limit, 64))
	for rows.Next() {
		var report runnerstore.ProjectSkill
		report.OrganizationID = tx.Organization
		report.ProjectID = project
		if err := rows.Scan(&report.RunnerID, &report.Position, &report.Skill.Name, &report.Skill.Description, &report.Skill.Path, &report.Skill.Scope, &report.Skill.Enabled, &report.Skill.UserInvocable, &report.Skill.Invocation, &report.ReportedAt); err != nil {
			return nil, false, pgcore.MapError(ctx, err)
		}
		reports = append(reports, report)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, false, err
	}
	if len(reports) > limit {
		return reports[:limit], true, nil
	}
	return reports, false, nil
}

func RunnerCheckoutReport(ctx context.Context, tx pgcore.Transaction, runner string, project tracker.ProjectID) (runnerstore.CheckoutReport, error) {
	row := runnerstore.CheckoutReport{OrganizationID: tx.Organization, RunnerID: runner, ProjectID: project}
	err := tx.DB.QueryRow(ctx, `SELECT repository,reported_at FROM runner_checkout_repositories WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runner, project).Scan(&row.Repository, &row.ReportedAt)
	return row, pgcore.MapError(ctx, err)
}

func RunnerCheckoutVerified(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, repository string, now time.Time) (bool, error) {
	if project == "" || repository == "" || now.IsZero() {
		return false, runnerstore.ErrInvalidRecord
	}
	var verified bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM runner_checkout_repositories cr
		JOIN runner_identities r ON r.organization_id=cr.organization_id AND r.runner_id=cr.runner_id
		JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id
		WHERE cr.organization_id=$1 AND cr.project_id=$2 AND lower(cr.repository)=lower($3)
		AND r.state='active' AND r.removed_at IS NULL AND r.expires_at>$4 AND t.revoked_at IS NULL AND t.created_at<=$4
		AND (t.expires_at IS NULL OR t.expires_at>$4) AND cr.reported_at>$5
		AND (r.scope='organization' OR EXISTS (SELECT 1 FROM token_grants g WHERE g.organization_id=t.organization_id AND g.token_id=t.id AND g.project_id=cr.project_id)))`,
		tx.Organization, project, repository, now, now.Add(-5*time.Minute)).Scan(&verified)
	return verified, pgcore.MapError(ctx, err)
}

func ReplaceRunnerProjectSkills(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, report []skills.ProviderSkill, receivedAt time.Time, ensureRunner func() error) error {
	if runnerID == "" || project == "" || receivedAt.IsZero() || len(report) > runnerstore.MaxProjectSkills {
		return runnerstore.ErrInvalidRecord
	}
	if err := ensureRunner(); err != nil {
		return err
	}
	rows := make([][]any, 0, len(report))
	semanticRows := make([][]any, 0, len(report))
	for position, skill := range report {
		record := runnerstore.ProjectSkill{OrganizationID: tx.Organization, RunnerID: runnerID, ProjectID: project, Position: position, Skill: skill, ReportedAt: receivedAt}
		if err := record.Validate(); err != nil {
			return err
		}
		rows = append(rows, []any{tx.Organization, runnerID, project, position, skill.Name, skill.Description, skill.Path, skill.Scope, skill.Enabled, skill.UserInvocable, skill.Invocation, receivedAt})
		semanticRows = append(semanticRows, []any{tx.Organization, runnerID, project, position, skill.Name, skill.Description, skill.Path, skill.Scope, skill.Enabled, skill.UserInvocable, skill.Invocation})
	}
	table := ReportRows{Name: "runner_project_skills", Columns: "organization_id,runner_id,project_id,position,name,description,path,scope,enabled,user_invocable,invocation,reported_at", Types: "text,text,text,integer,text,text,text,text,boolean,boolean,text,timestamptz", Rows: rows}
	hasSkills := len(rows) > 0
	semantic := ReportRows{Name: "runner_project_skills", Columns: "organization_id,runner_id,project_id,position,name,description,path,scope,enabled,user_invocable,invocation", Types: "text,text,text,integer,text,text,text,text,boolean,boolean,text", Rows: semanticRows}
	semanticEqual, err := ReportRowsMatch(ctx, tx, runnerID, project, []ReportRows{semantic})
	if err != nil {
		return err
	}
	if !semanticEqual {
		if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_project_skills WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if err := InsertCurrentRows(ctx, tx, table); err != nil {
			return err
		}
	}
	_, err = tx.DB.Exec(ctx, `INSERT INTO runner_project_skill_reports (organization_id,project_id,runner_id,reported_at,has_skills)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (organization_id,project_id,runner_id) DO UPDATE SET reported_at=EXCLUDED.reported_at,has_skills=EXCLUDED.has_skills
		WHERE (runner_project_skill_reports.reported_at,runner_project_skill_reports.has_skills) IS DISTINCT FROM (EXCLUDED.reported_at,EXCLUDED.has_skills)`,
		tx.Organization, project, runnerID, receivedAt, hasSkills)
	return pgcore.MapError(ctx, err)
}

func ReplaceRunnerCheckoutReport(ctx context.Context, tx pgcore.Transaction, report runnerstore.CheckoutReport, ensureRunner func() error) error {
	if err := report.Validate(); err != nil || report.OrganizationID != tx.Organization {
		return runnerstore.ErrInvalidRecord
	}
	if err := ensureRunner(); err != nil {
		return err
	}
	if report.Repository == "" {
		_, err := tx.DB.Exec(ctx, `DELETE FROM runner_checkout_repositories WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, report.RunnerID, report.ProjectID)
		return pgcore.MapError(ctx, err)
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO runner_checkout_repositories (organization_id,runner_id,project_id,repository,reported_at)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (organization_id,runner_id,project_id) DO UPDATE SET repository=EXCLUDED.repository,reported_at=EXCLUDED.reported_at
		WHERE (runner_checkout_repositories.repository,runner_checkout_repositories.reported_at) IS DISTINCT FROM (EXCLUDED.repository,EXCLUDED.reported_at)`,
		tx.Organization, report.RunnerID, report.ProjectID, report.Repository, report.ReportedAt)
	return pgcore.MapError(ctx, err)
}

type ReportRows struct {
	Name    string
	Columns string
	Types   string
	Rows    [][]any
}

func RunnerProviderReportsMatch(ctx context.Context, tx pgcore.Transaction, runnerID string, reports []providercapacity.Report) (bool, error) {
	if runnerID == "" || len(reports) > 32 || providercapacity.Validate(reports) != nil {
		return false, runnerstore.ErrInvalidRecord
	}
	return ReportRowsMatch(ctx, tx, runnerID, "", ProviderReportRows(tx.Organization, runnerID, reports))
}

func ProviderReportRows(organization tracker.OrganizationID, runnerID string, reports []providercapacity.Report) []ReportRows {
	reportRows := make([][]any, 0)
	modelRows := make([][]any, 0)
	effortRows := make([][]any, 0)
	windowRows := make([][]any, 0)
	for _, report := range reports {
		var resetAt any
		if !report.ResetAt.IsZero() {
			resetAt = report.ResetAt
		}
		reportRows = append(reportRows, []any{organization, runnerID, report.Backend, report.Provider, report.AccountAlias, report.AccountLabel, report.AccountState, report.SharedAccountAlias, report.BillingBasis(), report.MaxConcurrent, report.Availability, report.ObservedAt, resetAt})
		details := make(map[string]providercapacity.ModelDetail, len(report.ModelDetails))
		for _, detail := range report.ModelDetails {
			details[detail.ID] = detail
		}
		for position, model := range report.Models {
			detail, hasDetail := details[model]
			modelRows = append(modelRows, []any{organization, runnerID, report.Backend, position, model, hasDetail, detail.Label, detail.Provider, detail.Default, detail.DefaultReasoningEffort, detail.Legacy})
			for effortPosition, effort := range detail.ReasoningEfforts {
				effortRows = append(effortRows, []any{organization, runnerID, report.Backend, model, effortPosition, effort})
			}
		}
		for position, window := range report.UsageWindows {
			var percent any
			if window.PercentUsed != nil {
				percent = *window.PercentUsed
			}
			var windowResetAt, observedAt any
			if !window.ResetAt.IsZero() {
				windowResetAt = window.ResetAt
			}
			if !window.ObservedAt.IsZero() {
				observedAt = window.ObservedAt
			}
			windowRows = append(windowRows, []any{organization, runnerID, report.Backend, position, window.Kind, percent, windowResetAt, observedAt})
		}
	}

	return []ReportRows{
		{Name: "runner_provider_reports", Columns: "organization_id,runner_id,backend,provider,account_alias,account_label,account_state,shared_account_alias,billing,max_concurrent,availability,observed_at,reset_at", Types: "text,text,text,text,text,text,text,text,text,integer,text,timestamptz,timestamptz", Rows: reportRows},
		{Name: "runner_provider_report_models", Columns: "organization_id,runner_id,backend,position,model_id,has_detail,label,model_provider,is_default,default_reasoning_effort,legacy", Types: "text,text,text,integer,text,boolean,text,text,boolean,text,boolean", Rows: modelRows},
		{Name: "runner_provider_model_efforts", Columns: "organization_id,runner_id,backend,model_id,position,effort", Types: "text,text,text,text,integer,text", Rows: effortRows},
		{Name: "runner_provider_usage_windows", Columns: "organization_id,runner_id,backend,position,kind,percent_used,reset_at,observed_at", Types: "text,text,text,integer,text,double precision,timestamptz,timestamptz", Rows: windowRows},
	}
}

func ReportRowsMatch(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, tables []ReportRows) (bool, error) {
	for _, table := range tables {
		args := []any{tx.Organization, runnerID}
		predicate := "organization_id=$1 AND runner_id=$2"
		if project != "" {
			args = append(args, project)
			predicate += " AND project_id=$3"
		}
		input, args, err := table.Input(args)
		if err != nil {
			return false, err
		}
		query := `SELECT sha256(convert_to(ARRAY(SELECT ROW(stored.*)::text FROM (SELECT ` + table.Columns + ` FROM ` + table.Name + ` WHERE ` + predicate + `) stored ORDER BY ROW(stored.*)::text)::text,'UTF8')) = sha256(convert_to(ARRAY(SELECT ROW(incoming.*)::text FROM (` + input + `) incoming ORDER BY ROW(incoming.*)::text)::text,'UTF8'))`
		var equal bool
		if err := tx.DB.QueryRow(ctx, query, args...).Scan(&equal); err != nil {
			return false, pgcore.MapError(ctx, err)
		}
		if !equal {
			return false, nil
		}
	}
	return true, nil
}

func InsertCurrentRows(ctx context.Context, tx pgcore.Transaction, table ReportRows) error {
	const maxRows = 500
	for offset := 0; offset < len(table.Rows); offset += maxRows {
		chunk := table
		chunk.Rows = table.Rows[offset:min(len(table.Rows), offset+maxRows)]
		input, args, err := chunk.Input(nil)
		if err != nil {
			return err
		}
		if _, err := tx.DB.Exec(ctx, "INSERT INTO "+table.Name+" ("+table.Columns+") "+input, args...); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func (table ReportRows) Input(args []any) (string, []any, error) {
	arrayTypes := pgtype.NewMap()
	names, types := strings.Split(table.Columns, ","), strings.Split(table.Types, ",")
	incoming := make([]string, len(names))
	columns := make([]string, len(names))
	for i, name := range names {
		values := make([]*string, len(table.Rows))
		for j, row := range table.Rows {
			value := row[i]
			switch typed := value.(type) {
			case time.Time:
				value = typed.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
			case *time.Time:
				value = nil
				if typed != nil {
					value = typed.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
				}
			case []string:
				encoded, err := arrayTypes.Encode(pgtype.TextArrayOID, pgtype.TextFormatCode, typed, nil)
				if err != nil {
					return "", nil, err
				}
				value = nil
				if encoded != nil {
					value = string(encoded)
				}
			}
			if value != nil {
				values[j] = new(fmt.Sprint(value))
			}
		}
		args = append(args, values)
		incoming[i] = fmt.Sprintf("$%d::text[]", len(args))
		columns[i] = name + "::" + types[i]
	}
	return "SELECT " + strings.Join(columns, ",") + " FROM unnest(" + strings.Join(incoming, ",") + ") AS input(" + table.Columns + ")", args, nil
}
