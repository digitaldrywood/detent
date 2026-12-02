package runnerfleet

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func RunnerProblems(ctx context.Context, tx pgcore.Transaction, runnerID string) ([]runnerauth.Problem, error) {
	rows, err := tx.DB.Query(ctx, `SELECT code,project_id,subject,check_name,error_output,fix_command,message,fix_hint,reported_at,first_seen,cached_capabilities
		FROM runner_problem_reports WHERE organization_id=$1 AND runner_id=$2
		ORDER BY code,project_id,subject,check_name LIMIT $3`, tx.Organization, runnerID, runnerstore.MaxStoredProblems+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	problems := make([]runnerauth.Problem, 0, runnerstore.MaxStoredProblems)
	for rows.Next() {
		var problem runnerauth.Problem
		if err := rows.Scan(&problem.Code, &problem.ProjectID, &problem.Subject, &problem.Check, &problem.ErrorOutput, &problem.FixCommand, &problem.Message, &problem.FixHint, &problem.ReportedAt, &problem.FirstSeen, &problem.CachedCapabilities); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if len(problems) == runnerstore.MaxStoredProblems {
			return nil, corestore.ErrInvalidPage
		}
		problems = append(problems, problem)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	return problems, nil
}

func ReplaceRunnerProblems(ctx context.Context, tx pgcore.Transaction, runnerID string, problems []runnerauth.Problem, ensureRunner func() error) error {
	if runnerID == "" || len(problems) > runnerstore.MaxStoredProblems {
		return runnerstore.ErrInvalidRecord
	}
	if err := ensureRunner(); err != nil {
		return err
	}
	rows := make([][]any, 0, len(problems))
	for _, problem := range problems {
		if problem.Code == "" || len(problem.ProjectID) > 200 || len(problem.Subject) > 2000 || len(problem.Check) > 2000 || len(problem.ErrorOutput) > 2000 || len(problem.FixCommand) > 2000 || len(problem.Message) == 0 || len(problem.Message) > 1000 || len(problem.FixHint) == 0 || len(problem.FixHint) > 1000 || problem.ReportedAt.IsZero() || problem.FirstSeen.IsZero() {
			return runnerstore.ErrInvalidRecord
		}
		rows = append(rows, []any{tx.Organization, runnerID, problem.Code, problem.ProjectID, problem.Subject, problem.Check, problem.ErrorOutput, problem.FixCommand, problem.Message, problem.FixHint, problem.ReportedAt, problem.FirstSeen, problem.CachedCapabilities})
	}
	table := ReportRows{Name: "runner_problem_reports", Columns: "organization_id,runner_id,code,project_id,subject,check_name,error_output,fix_command,message,fix_hint,reported_at,first_seen,cached_capabilities", Types: "text,text,text,text,text,text,text,text,text,text,timestamptz,timestamptz,boolean", Rows: rows}
	equal, err := ReportRowsMatch(ctx, tx, runnerID, "", []ReportRows{table})
	if err != nil || equal {
		return err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_problem_reports WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return InsertCurrentRows(ctx, tx, table)
}
