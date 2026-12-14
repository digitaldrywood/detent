package billingrecords

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func BillingPlan(ctx context.Context, tx pgcore.Transaction, ref billingstore.PlanReference) (billingstore.Plan, error) {
	row, err := tx.Queries.BillingPlan(ctx, pgquery.BillingPlanParams{OrganizationID: tx.Organization, ID: ref.ID, Version: ref.Version})
	if err != nil {
		return billingstore.Plan{}, pgcore.MapError(ctx, err)
	}
	return billingPlan(ctx, tx, row)
}

func billingPlan(ctx context.Context, tx pgcore.Transaction, row pgquery.HostedPlan) (billingstore.Plan, error) {
	plan := billingstore.Plan{OrganizationID: row.OrganizationID, PlanReference: billingstore.PlanReference{ID: row.ID, Version: row.Version}, Name: row.Name, RuntimeID: row.RuntimeID, Allowances: map[string]int64{}}
	if row.MonthlyUsdCents.Valid {
		plan.MonthlyUSDCents = new(row.MonthlyUsdCents.Int64)
	}
	allowances, err := tx.Queries.BillingPlanAllowances(ctx, pgquery.BillingPlanAllowancesParams{OrganizationID: tx.Organization, PlanID: row.ID, PlanVersion: row.Version})
	if err != nil {
		return plan, pgcore.MapError(ctx, err)
	}
	for _, allowance := range allowances {
		plan.Allowances[allowance.Metric] = allowance.Amount
	}
	plan.Features, err = tx.Queries.BillingPlanFeatures(ctx, pgquery.BillingPlanFeaturesParams{OrganizationID: tx.Organization, PlanID: row.ID, PlanVersion: row.Version})
	return plan, pgcore.MapError(ctx, err)
}

func BillingPlans(ctx context.Context, tx pgcore.Transaction, after billingstore.PlanReference, limit int) ([]billingstore.Plan, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.BillingPlans(ctx, pgquery.BillingPlansParams{OrganizationID: tx.Organization, AfterID: after.ID, AfterVersion: after.Version, PageSize: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	plans := make([]billingstore.Plan, 0, len(rows))
	for _, row := range rows {
		plan, err := billingPlan(ctx, tx, row)
		if err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	return plans, nil
}

func CreateBillingPlan(ctx context.Context, tx pgcore.Transaction, plan billingstore.Plan) error {
	if err := tx.CheckOrganization(plan.OrganizationID); err != nil {
		return err
	}
	var price pgtype.Int8
	if plan.MonthlyUSDCents != nil {
		price = pgtype.Int8{Int64: *plan.MonthlyUSDCents, Valid: true}
	}
	if err := tx.Queries.CreateBillingPlan(ctx, pgquery.CreateBillingPlanParams{OrganizationID: tx.Organization, ID: plan.ID, Version: plan.Version, Name: plan.Name, MonthlyUsdCents: price, RuntimeID: plan.RuntimeID}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return createBillingPlanContents(ctx, tx, plan)
}

func createBillingPlanContents(ctx context.Context, tx pgcore.Transaction, plan billingstore.Plan) error {
	for _, metric := range slices.Sorted(maps.Keys(plan.Allowances)) {
		if err := tx.Queries.CreateBillingPlanAllowance(ctx, pgquery.CreateBillingPlanAllowanceParams{OrganizationID: tx.Organization, PlanID: plan.ID, PlanVersion: plan.Version, Metric: metric, Amount: plan.Allowances[metric]}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	for _, feature := range plan.Features {
		if err := tx.Queries.CreateBillingPlanFeature(ctx, pgquery.CreateBillingPlanFeatureParams{OrganizationID: tx.Organization, PlanID: plan.ID, PlanVersion: plan.Version, Feature: feature}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func ReplaceBillingPlan(ctx context.Context, tx pgcore.Transaction, plan billingstore.Plan) error {
	if err := tx.CheckOrganization(plan.OrganizationID); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_plans SET name=$4,monthly_usd_cents=$5,runtime_id=$6 WHERE organization_id=$1 AND id=$2 AND version=$3`, tx.Organization, plan.ID, plan.Version, plan.Name, plan.MonthlyUSDCents, plan.RuntimeID)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if err := pgcore.Affected(ctx, result.RowsAffected(), nil); err != nil {
		return err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM hosted_plan_allowances WHERE organization_id=$1 AND plan_id=$2 AND plan_version=$3`, tx.Organization, plan.ID, plan.Version); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM hosted_plan_features WHERE organization_id=$1 AND plan_id=$2 AND plan_version=$3`, tx.Organization, plan.ID, plan.Version); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return createBillingPlanContents(ctx, tx, plan)
}

func SetBillingPlanRuntime(ctx context.Context, tx pgcore.Transaction, ref billingstore.PlanReference, runtimeID string) error {
	_, err := tx.DB.Exec(ctx, `UPDATE hosted_plans SET runtime_id=$1 WHERE organization_id=$2 AND id=$3 AND version=$4`, runtimeID, tx.Organization, ref.ID, ref.Version)
	return pgcore.MapError(ctx, err)
}

func BillingAssignment(ctx context.Context, tx pgcore.Transaction) (billingstore.Assignment, error) {
	row, err := tx.Queries.BillingAssignment(ctx, tx.Organization)
	result := billingstore.Assignment{OrganizationID: row.OrganizationID, Base: billingstore.PlanReference{ID: row.BaseID, Version: row.BaseVersion}, ExpiresAt: row.SubscriptionExpiresAt, Revision: row.Revision}
	if row.SubscriptionID != nil && row.SubscriptionVersion.Valid {
		result.Subscription = &billingstore.PlanReference{ID: *row.SubscriptionID, Version: row.SubscriptionVersion.Int64}
	}
	return result, pgcore.MapError(ctx, err)
}

func SetBillingAssignment(ctx context.Context, tx pgcore.Transaction, row billingstore.Assignment, expected int64) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	var subscription *string
	var version pgtype.Int8
	if row.Subscription != nil {
		subscription = &row.Subscription.ID
		version = pgtype.Int8{Int64: row.Subscription.Version, Valid: true}
	}
	if expected == 0 {
		return pgcore.MapError(ctx, tx.Queries.CreateBillingAssignment(ctx, pgquery.CreateBillingAssignmentParams{OrganizationID: tx.Organization, BaseID: row.Base.ID, BaseVersion: row.Base.Version, SubscriptionID: subscription, SubscriptionVersion: version, SubscriptionExpiresAt: row.ExpiresAt}))
	}
	n, err := tx.Queries.SetBillingAssignment(ctx, pgquery.SetBillingAssignmentParams{OrganizationID: tx.Organization, BaseID: row.Base.ID, BaseVersion: row.Base.Version, SubscriptionID: subscription, SubscriptionVersion: version, SubscriptionExpiresAt: row.ExpiresAt, ExpectedRevision: expected})
	if err == nil && n == 0 {
		return corestore.ErrRevisionConflict
	}
	return pgcore.MapError(ctx, err)
}

func BillingGrants(ctx context.Context, tx pgcore.Transaction, after string, limit int) ([]billingstore.Grant, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.BillingGrants(ctx, pgquery.BillingGrantsParams{OrganizationID: tx.Organization, AfterID: after, PageSize: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]billingstore.Grant, 0, len(rows))
	for _, row := range rows {
		scopes, err := tx.Queries.BillingGrantScopes(ctx, pgquery.BillingGrantScopesParams{OrganizationID: tx.Organization, GrantID: row.ID})
		if err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, billingstore.Grant{OrganizationID: row.OrganizationID, ID: row.ID, Plan: billingstore.PlanReference{ID: row.PlanID, Version: row.PlanVersion}, Scope: scopes, StartsAt: row.StartsAt, ExpiresAt: row.ExpiresAt, RevokedAt: row.RevokedAt})
	}
	return result, nil
}

func BillingGrant(ctx context.Context, tx pgcore.Transaction, id string) (billingstore.Grant, error) {
	row, err := tx.Queries.BillingGrant(ctx, pgquery.BillingGrantParams{OrganizationID: tx.Organization, ID: id})
	if err != nil {
		return billingstore.Grant{}, pgcore.MapError(ctx, err)
	}
	scopes, err := tx.Queries.BillingGrantScopes(ctx, pgquery.BillingGrantScopesParams{OrganizationID: tx.Organization, GrantID: row.ID})
	if err != nil {
		return billingstore.Grant{}, pgcore.MapError(ctx, err)
	}
	return billingstore.Grant{OrganizationID: row.OrganizationID, ID: row.ID, Plan: billingstore.PlanReference{ID: row.PlanID, Version: row.PlanVersion}, Scope: scopes, StartsAt: row.StartsAt, ExpiresAt: row.ExpiresAt, RevokedAt: row.RevokedAt}, nil
}

func BillingEffectiveGrants(ctx context.Context, tx pgcore.Transaction, now time.Time) ([]billingstore.Grant, error) {
	rows, err := tx.Queries.BillingEffectiveGrants(ctx, pgquery.BillingEffectiveGrantsParams{OrganizationID: tx.Organization, StartsAt: now.UTC()})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]billingstore.Grant, 0, len(rows))
	for _, row := range rows {
		if len(result) == 0 || result[len(result)-1].ID != row.ID {
			result = append(result, billingstore.Grant{OrganizationID: row.OrganizationID, ID: row.ID, Plan: billingstore.PlanReference{ID: row.PlanID, Version: row.PlanVersion}, StartsAt: row.StartsAt})
			grant := &result[len(result)-1]
			grant.ExpiresAt = row.ExpiresAt
			grant.RevokedAt = row.RevokedAt
		}
		if row.Scope != nil {
			grant := &result[len(result)-1]
			grant.Scope = append(grant.Scope, *row.Scope)
		}
	}
	return result, nil
}

func BillingFeatureEnabled(ctx context.Context, tx pgcore.Transaction, feature string, now time.Time, capacityPlanRefs []string) (bool, error) {
	asOf := now.UTC()
	enabled, err := tx.Queries.BillingFeatureEnabled(ctx, pgquery.BillingFeatureEnabledParams{OrganizationID: tx.Organization, Feature: feature, SubscriptionExpiresAt: &asOf, CapacityPlanRefs: capacityPlanRefs})
	return enabled, pgcore.MapError(ctx, err)
}

func CreateBillingGrant(ctx context.Context, tx pgcore.Transaction, row billingstore.Grant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := tx.Queries.CreateBillingGrant(ctx, pgquery.CreateBillingGrantParams{OrganizationID: tx.Organization, ID: row.ID, PlanID: row.Plan.ID, PlanVersion: row.Plan.Version, StartsAt: row.StartsAt, ExpiresAt: row.ExpiresAt, RevokedAt: row.RevokedAt}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, scope := range row.Scope {
		if err := tx.Queries.CreateBillingGrantScope(ctx, pgquery.CreateBillingGrantScopeParams{OrganizationID: tx.Organization, GrantID: row.ID, Scope: scope}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func RevokeBillingGrant(ctx context.Context, tx pgcore.Transaction, id string, at time.Time) error {
	n, err := tx.Queries.RevokeBillingGrant(ctx, pgquery.RevokeBillingGrantParams{OrganizationID: tx.Organization, ID: id, RevokedAt: &at})
	return pgcore.Affected(ctx, n, err)
}

func MissingConfiguredBillingPlan(ctx context.Context, tx pgcore.Transaction, configured []billingstore.PlanReference, now time.Time) (billingstore.PlanReference, error) {
	refs := make([]string, 0, len(configured))
	for _, ref := range configured {
		refs = append(refs, fmt.Sprintf("%s:%d", ref.ID, ref.Version))
	}
	row, err := tx.Queries.MissingConfiguredBillingPlan(ctx, pgquery.MissingConfiguredBillingPlanParams{OrganizationID: tx.Organization, ConfiguredRefs: refs, AsOf: &now})
	return billingstore.PlanReference{ID: row.ID, Version: row.Version}, pgcore.MapError(ctx, err)
}
