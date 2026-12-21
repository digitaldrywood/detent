package runnerfleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type runnerTokenDelta struct {
	day                             string
	model                           string
	input, cached, output, sessions int64
}

func RecordRunnerTokenUsage(ctx context.Context, tx pgcore.Transaction, attempt leasestore.Attempt, usage []tracker.NativeUsage) error {
	var project tracker.ProjectID
	if err := tx.DB.QueryRow(ctx, `SELECT project_id FROM issues WHERE organization_id=$1 AND id=$2`, tx.Organization, attempt.IssueID).Scan(&project); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if len(usage) > 0 {
		lockKey := fmt.Sprintf("runner-token-models:%d:%s:%d:%s", len(tx.Organization), tx.Organization, len(project), project)
		if _, err := tx.DB.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	models := map[string]tracker.NativeUsage{}
	for _, entry := range usage {
		combined := models[entry.Model]
		combined.Model = entry.Model
		combined.Input += entry.Input
		combined.CachedInput += entry.CachedInput
		combined.Output += entry.Output
		if combined.To.Before(entry.To) {
			combined.To = entry.To
		}
		models[entry.Model] = combined
	}
	names := make([]string, 0, len(models))
	for model := range models {
		names = append(names, model)
	}
	slices.Sort(names)
	var daily, issues []runnerTokenDelta
	for _, name := range names {
		entry := models[name]
		at := entry.To
		if at.IsZero() {
			at = attempt.UpdatedAt
		}
		day := at.UTC().Format(time.DateOnly)
		var old tracker.NativeUsage
		err := tx.DB.QueryRow(ctx, `SELECT input_tokens,cached_input_tokens,output_tokens FROM runner_attempt_token_usage WHERE organization_id=$1 AND attempt_id=$2 AND model=$3 FOR UPDATE`, tx.Organization, attempt.ID, name).Scan(&old.Input, &old.CachedInput, &old.Output)
		added := int64(0)
		if errors.Is(err, pgx.ErrNoRows) {
			added = 1
		} else if err != nil {
			return pgcore.MapError(ctx, err)
		}
		delta := runnerTokenDelta{day: day, model: name, input: max(entry.Input-old.Input, 0), cached: max(entry.CachedInput-old.CachedInput, 0), output: max(entry.Output-old.Output, 0), sessions: added}
		issues = append(issues, delta)
		daily = append(daily, delta)
		_, err = tx.DB.Exec(ctx, `INSERT INTO runner_attempt_token_usage(organization_id,attempt_id,model,project_id,issue_id,usage_day,observed_at,input_tokens,cached_input_tokens,output_tokens) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(organization_id,attempt_id,model) DO UPDATE SET usage_day=excluded.usage_day,observed_at=excluded.observed_at,input_tokens=excluded.input_tokens,cached_input_tokens=excluded.cached_input_tokens,output_tokens=excluded.output_tokens`, tx.Organization, attempt.ID, name, project, attempt.IssueID, day, at, old.Input+delta.input, old.CachedInput+delta.cached, old.Output+delta.output)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	if len(names) > 0 {
		var overflow bool
		if err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runner_attempt_token_usage WHERE organization_id=$1 AND attempt_id=$2 OFFSET 200)`, tx.Organization, attempt.ID).Scan(&overflow); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if overflow {
			return &leasestore.AttemptConflictError{Check: "spend_tokens_overflow"}
		}
	}
	slices.SortFunc(daily, func(a, b runnerTokenDelta) int {
		if a.day < b.day {
			return -1
		}
		if a.day > b.day {
			return 1
		}
		if a.model < b.model {
			return -1
		}
		if a.model > b.model {
			return 1
		}
		return 0
	})
	for _, delta := range daily {
		_, err := tx.DB.Exec(ctx, `INSERT INTO runner_project_daily_tokens(organization_id,project_id,usage_day,model,input_tokens,cached_input_tokens,output_tokens,sessions) SELECT $1,$2,$3::date,CASE WHEN EXISTS(SELECT 1 FROM runner_project_daily_tokens WHERE organization_id=$1 AND project_id=$2 AND usage_day=$3::date AND model=$4) OR NOT EXISTS(SELECT 1 FROM runner_project_daily_tokens WHERE organization_id=$1 AND project_id=$2 AND usage_day=$3::date AND model<>'' OFFSET 199) THEN $4::text ELSE '' END,$5::bigint,$6::bigint,$7::bigint,$8::bigint ON CONFLICT(organization_id,project_id,usage_day,model) DO UPDATE SET input_tokens=runner_project_daily_tokens.input_tokens+excluded.input_tokens,cached_input_tokens=runner_project_daily_tokens.cached_input_tokens+excluded.cached_input_tokens,output_tokens=runner_project_daily_tokens.output_tokens+excluded.output_tokens,sessions=runner_project_daily_tokens.sessions+excluded.sessions`, tx.Organization, project, delta.day, delta.model, delta.input, delta.cached, delta.output, delta.sessions)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	for _, delta := range issues {
		_, err := tx.DB.Exec(ctx, `INSERT INTO runner_issue_tokens(organization_id,project_id,issue_id,model,input_tokens,cached_input_tokens,output_tokens,sessions) SELECT $1,$2,$3::bigint,CASE WHEN EXISTS(SELECT 1 FROM runner_issue_tokens WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3::bigint AND model=$4) OR NOT EXISTS(SELECT 1 FROM runner_issue_tokens WHERE organization_id=$1 AND project_id=$2 AND issue_id=$3::bigint AND model<>'' OFFSET 199) THEN $4::text ELSE '' END,$5::bigint,$6::bigint,$7::bigint,$8::bigint ON CONFLICT(organization_id,project_id,issue_id,model) DO UPDATE SET input_tokens=runner_issue_tokens.input_tokens+excluded.input_tokens,cached_input_tokens=runner_issue_tokens.cached_input_tokens+excluded.cached_input_tokens,output_tokens=runner_issue_tokens.output_tokens+excluded.output_tokens,sessions=runner_issue_tokens.sessions+excluded.sessions`, tx.Organization, project, attempt.IssueID, delta.model, delta.input, delta.cached, delta.output, delta.sessions)
		if err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	_, err := tx.DB.Exec(ctx, `UPDATE native_attempts SET runner_tokens_recorded=true WHERE organization_id=$1 AND id=$2`, tx.Organization, attempt.ID)
	return pgcore.MapError(ctx, err)
}

func RunnerTokenSpend(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, issue string, day *time.Time, reporter *string) (store.TokenSpend, error) {
	result := store.TokenSpend{}
	if reporter != nil && day != nil {
		return result, accessstore.ErrDenied
	}
	var unaccounted bool
	if err := tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM native_attempts a JOIN issues i ON i.organization_id=a.organization_id AND i.id=a.issue_id WHERE a.organization_id=$1 AND i.project_id=$2 AND ($3='' OR i.native_id=$3) AND ($4::text IS NULL OR ($4<>'' AND i.actor_principal_id=$4)) AND NOT a.runner_tokens_recorded)`, tx.Organization, project, issue, reporter).Scan(&unaccounted); err != nil {
		return result, pgcore.MapError(ctx, err)
	}
	if unaccounted {
		return result, leasestore.ErrUnaccountedUsage
	}
	var rows pgx.Rows
	var err error
	if day != nil {
		result.Date = day.UTC().Format(time.DateOnly)
		rows, err = tx.DB.Query(ctx, `SELECT model,input_tokens,cached_input_tokens,output_tokens,sessions FROM runner_project_daily_tokens WHERE organization_id=$1 AND project_id=$2 AND usage_day=$3 ORDER BY model LIMIT 202`, tx.Organization, project, result.Date)
	} else {
		rows, err = tx.DB.Query(ctx, `SELECT u.model,u.input_tokens,u.cached_input_tokens,u.output_tokens,u.sessions FROM runner_issue_tokens u JOIN issues i ON i.organization_id=u.organization_id AND i.id=u.issue_id WHERE u.organization_id=$1 AND u.project_id=$2 AND i.native_id=$3 AND ($4::text IS NULL OR ($4<>'' AND i.actor_principal_id=$4)) ORDER BY u.model LIMIT 202`, tx.Organization, project, issue, reporter)
	}
	if err != nil {
		return result, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	named := 0
	for rows.Next() {
		var model store.ModelTokenSpend
		if err := rows.Scan(&model.Model, &model.InputTokens, &model.CachedInputTokens, &model.OutputTokens, &model.Sessions); err != nil {
			return result, pgcore.MapError(ctx, err)
		}
		if model.Model != store.OverflowTokenModel {
			named++
		}
		if named > 200 {
			return store.TokenSpend{}, corestore.ErrInvalidPage
		}
		model.TotalTokens = model.InputTokens + model.OutputTokens
		result.ByModel = append(result.ByModel, model)
		result.InputTokens += model.InputTokens
		result.CachedInputTokens += model.CachedInputTokens
		result.OutputTokens += model.OutputTokens
		result.TotalTokens += model.TotalTokens
		result.Sessions += model.Sessions
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func AccountRunnerTokenUsage(ctx context.Context, tx pgcore.Transaction, lockAttemptScope func(context.Context, int64) error, expected leasestore.Attempt, usage []tracker.NativeUsage) error {
	if err := lockAttemptScope(ctx, expected.IssueID); err != nil {
		return err
	}
	var sequence int64
	var issueID int64
	var key string
	var recorded bool
	if err := tx.DB.QueryRow(ctx, `SELECT issue_id,sequence,payload_object_key,runner_tokens_recorded FROM native_attempts WHERE organization_id=$1 AND id=$2 FOR UPDATE`, tx.Organization, expected.ID).Scan(&issueID, &sequence, &key, &recorded); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if issueID != expected.IssueID || sequence != expected.Sequence || key != expected.PayloadObjectKey {
		return corestore.ErrRevisionConflict
	}
	if recorded {
		return nil
	}
	return RecordRunnerTokenUsage(ctx, tx, expected, usage)
}

func RunnerModelTokenQuantiles(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, query store.ModelTokenQuantileQuery, reporter *string) (store.ModelTokenQuantiles, error) {
	result := store.ModelTokenQuantiles{Model: query.Model}
	if reporter != nil {
		return result, accessstore.ErrDenied
	}
	if query.Limit < 1 || query.Limit > 200 || query.Model == "" {
		return result, corestore.ErrInvalidPage
	}
	err := tx.DB.QueryRow(ctx, `WITH recent AS (
SELECT input_tokens,cached_input_tokens,output_tokens FROM runner_attempt_token_usage
WHERE organization_id=$1 AND project_id=$2 AND model=$3 ORDER BY observed_at DESC,attempt_id LIMIT $4)
SELECT count(*),coalesce(percentile_disc(0.5) WITHIN GROUP(ORDER BY input_tokens),0),coalesce(percentile_disc(0.9) WITHIN GROUP(ORDER BY input_tokens),0),
coalesce(percentile_disc(0.5) WITHIN GROUP(ORDER BY cached_input_tokens),0),coalesce(percentile_disc(0.9) WITHIN GROUP(ORDER BY cached_input_tokens),0),
coalesce(percentile_disc(0.5) WITHIN GROUP(ORDER BY output_tokens),0),coalesce(percentile_disc(0.9) WITHIN GROUP(ORDER BY output_tokens),0),
coalesce(percentile_disc(0.5) WITHIN GROUP(ORDER BY input_tokens+output_tokens),0),coalesce(percentile_disc(0.9) WITHIN GROUP(ORDER BY input_tokens+output_tokens),0) FROM recent`, tx.Organization, project, query.Model, query.Limit).Scan(&result.Sessions, &result.P50InputTokens, &result.P90InputTokens, &result.P50CachedInputTokens, &result.P90CachedInputTokens, &result.P50OutputTokens, &result.P90OutputTokens, &result.P50TotalTokens, &result.P90TotalTokens)
	return result, pgcore.MapError(ctx, err)
}
