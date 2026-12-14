package billingrecords

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrBudgetOverride = errors.New("invalid budget override or override policy")

type BudgetOverride struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	PerDayMaxUSD   *float64
	PerIssueMaxUSD *float64
	ExpiresAt      time.Time
	CreatedAt      time.Time
	Reason         string
	Revision       int64
}

type BudgetOverridePolicy struct {
	ProjectID          tracker.ProjectID
	SettingsRevision   int64
	Enabled            bool
	BasePerDayMaxUSD   float64
	BasePerIssueMaxUSD float64
	MaxDuration        time.Duration
	MaxMultiplier      float64
	Now                time.Time
}

type BudgetOverrideReader interface {
	ActiveBudgetOverride(context.Context, tracker.ProjectID, time.Time) (BudgetOverride, error)
	ListActiveBudgetOverrides(context.Context, time.Time, tracker.ProjectID, int) ([]BudgetOverride, error)
}

type BudgetOverrideWriter interface {
	BudgetOverrideReader
	SetBudgetOverride(context.Context, BudgetOverride, BudgetOverridePolicy) (BudgetOverride, error)
	ClearBudgetOverride(context.Context, tracker.ProjectID) error
}

func budgetOverrideRecord(row pgquery.ProjectBudgetOverride) BudgetOverride {
	result := BudgetOverride{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ExpiresAt: row.ExpiresAt, CreatedAt: row.CreatedAt, Reason: row.Reason, Revision: row.Revision}
	if row.PerDayMaxUsd.Valid {
		result.PerDayMaxUSD = new(row.PerDayMaxUsd.Float64)
	}
	if row.PerIssueMaxUsd.Valid {
		result.PerIssueMaxUSD = new(row.PerIssueMaxUsd.Float64)
	}
	return result
}

func ActiveBudgetOverride(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, at time.Time) (BudgetOverride, error) {
	if project == "" || at.IsZero() {
		return BudgetOverride{}, ErrBudgetOverride
	}
	row, err := tx.Queries.ActiveBudgetOverride(ctx, pgquery.ActiveBudgetOverrideParams{OrganizationID: tx.Organization, ProjectID: project, ExpiresAt: at})
	return budgetOverrideRecord(row), pgcore.MapError(ctx, err)
}

func ListActiveBudgetOverrides(ctx context.Context, tx pgcore.Transaction, at time.Time, after tracker.ProjectID, limit int) ([]BudgetOverride, error) {
	if at.IsZero() {
		return nil, ErrBudgetOverride
	}
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.ListActiveBudgetOverrides(ctx, pgquery.ListActiveBudgetOverridesParams{OrganizationID: tx.Organization, ExpiresAt: at, ProjectID: after, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]BudgetOverride, len(rows))
	for i, row := range rows {
		result[i] = budgetOverrideRecord(row)
	}
	return result, nil
}

func validOverrideCap(value *float64, base, multiplier float64) bool {
	if value == nil {
		return true
	}
	maximum := base * multiplier
	return *value > 0 && base > 0 && !math.IsNaN(*value) && !math.IsInf(*value, 0) && !math.IsNaN(maximum) && !math.IsInf(maximum, 0) && *value <= maximum
}

func SetBudgetOverride(ctx context.Context, tx pgcore.Transaction, override BudgetOverride, policy BudgetOverridePolicy, projectSettingsRevision func(context.Context, tracker.ProjectID) (int64, error)) (BudgetOverride, error) {
	if err := tx.CheckOrganization(override.OrganizationID); err != nil {
		return BudgetOverride{}, err
	}
	override.Reason = strings.TrimSpace(override.Reason)
	if override.Revision < 0 || override.ProjectID == "" || override.ProjectID != policy.ProjectID || !policy.Enabled || policy.SettingsRevision < 1 || policy.Now.IsZero() || policy.MaxDuration <= 0 || policy.MaxMultiplier <= 0 || math.IsNaN(policy.MaxMultiplier) || math.IsInf(policy.MaxMultiplier, 0) || override.Reason == "" || override.PerDayMaxUSD == nil && override.PerIssueMaxUSD == nil || !override.ExpiresAt.After(policy.Now) || override.ExpiresAt.Sub(policy.Now) > policy.MaxDuration || !validOverrideCap(override.PerDayMaxUSD, policy.BasePerDayMaxUSD, policy.MaxMultiplier) || !validOverrideCap(override.PerIssueMaxUSD, policy.BasePerIssueMaxUSD, policy.MaxMultiplier) {
		return BudgetOverride{}, ErrBudgetOverride
	}
	if _, err := tx.Queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: tx.Organization, ID: override.ProjectID}); err != nil {
		return BudgetOverride{}, pgcore.MapError(ctx, err)
	}
	settingsRevision, err := projectSettingsRevision(ctx, override.ProjectID)
	if err != nil {
		return BudgetOverride{}, err
	}
	if settingsRevision != policy.SettingsRevision {
		return BudgetOverride{}, corestore.ErrRevisionConflict
	}
	current, err := tx.Queries.CurrentBudgetOverride(ctx, pgquery.CurrentBudgetOverrideParams{OrganizationID: tx.Organization, ProjectID: override.ProjectID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return BudgetOverride{}, pgcore.MapError(ctx, err)
	}
	if override.Revision > 0 && (err != nil || current.Revision != override.Revision) {
		return BudgetOverride{}, corestore.ErrRevisionConflict
	}
	override.CreatedAt = policy.Now.UTC()
	if err == nil && current.ExpiresAt.After(policy.Now) {
		override.CreatedAt = current.CreatedAt
	}
	if override.ExpiresAt.After(override.CreatedAt.Add(policy.MaxDuration)) {
		return BudgetOverride{}, ErrBudgetOverride
	}
	arg := pgquery.SetBudgetOverrideParams{OrganizationID: tx.Organization, ProjectID: override.ProjectID, ExpiresAt: override.ExpiresAt, CreatedAt: override.CreatedAt, Reason: override.Reason}
	if override.PerDayMaxUSD != nil {
		arg.PerDayMaxUsd = pgtype.Float8{Float64: *override.PerDayMaxUSD, Valid: true}
	}
	if override.PerIssueMaxUSD != nil {
		arg.PerIssueMaxUsd = pgtype.Float8{Float64: *override.PerIssueMaxUSD, Valid: true}
	}
	row, err := tx.Queries.SetBudgetOverride(ctx, arg)
	return budgetOverrideRecord(row), pgcore.MapError(ctx, err)
}

func ClearBudgetOverride(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID) error {
	if project == "" {
		return ErrBudgetOverride
	}
	if _, err := tx.Queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: tx.Organization, ID: project}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	count, err := tx.Queries.ClearBudgetOverride(ctx, pgquery.ClearBudgetOverrideParams{OrganizationID: tx.Organization, ProjectID: project})
	return pgcore.Affected(ctx, count, err)
}
