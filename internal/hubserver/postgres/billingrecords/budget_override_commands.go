package billingrecords

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type BudgetOverrideCommandWriter interface {
	BudgetOverrideWriter
	CompareAndSetBudgetOverride(context.Context, BudgetOverride, BudgetOverridePolicy, int64) (BudgetOverride, error)
}

func CompareAndSetBudgetOverride(ctx context.Context, tx pgcore.Transaction, value BudgetOverride, policy BudgetOverridePolicy, expected int64, projectSettingsRevision func(context.Context, tracker.ProjectID) (int64, error)) (BudgetOverride, error) {
	if expected < 0 {
		return BudgetOverride{}, ErrBudgetOverride
	}
	if _, err := tx.Queries.LockActiveProject(ctx, pgquery.LockActiveProjectParams{OrganizationID: tx.Organization, ID: value.ProjectID}); err != nil {
		return BudgetOverride{}, pgcore.MapError(ctx, err)
	}
	current, err := ActiveBudgetOverride(ctx, tx, value.ProjectID, policy.Now)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return BudgetOverride{}, err
	}
	if err == nil && current.Revision != expected || errors.Is(err, corestore.ErrNotFound) && expected != 0 {
		return BudgetOverride{}, corestore.ErrRevisionConflict
	}
	return SetBudgetOverride(ctx, tx, value, policy, projectSettingsRevision)
}
