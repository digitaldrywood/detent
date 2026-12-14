package accessrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/mutation"
)

func AccessAccountAudit(ctx context.Context, tx pgcore.Transaction, actor, retry string) (accessstore.Audit, error) {
	id, err := tx.Queries.AccessAccountAuditID(ctx, pgquery.AccessAccountAuditIDParams{OrganizationID: tx.Organization, ActualActor: actor, AccountRetry: retry})
	if err != nil {
		return accessstore.Audit{}, pgcore.MapError(ctx, err)
	}
	return AccessAudit(ctx, tx, id)
}

func BindAccessTenantProvider(ctx context.Context, tx pgcore.Transaction, provider string) error {
	if provider == "" {
		return accessstore.ErrDenied
	}
	rows, err := tx.Queries.BindAccessTenantProvider(ctx, pgquery.BindAccessTenantProviderParams{OrganizationID: tx.Organization, ProviderID: provider})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if rows != 1 {
		return mutation.ErrConflict
	}
	return nil
}

func AccessMissingUsageGrant(ctx context.Context, tx pgcore.Transaction, user, role string) (bool, error) {
	missing, err := tx.Queries.AccessMissingUsageGrant(ctx, pgquery.AccessMissingUsageGrantParams{OrganizationID: tx.Organization, UserID: user, Role: role})
	return missing, pgcore.MapError(ctx, err)
}

func AccessCredentialHasMember(ctx context.Context, tx pgcore.Transaction, id string) (bool, error) {
	member, err := tx.Queries.AccessCredentialHasMember(ctx, pgquery.AccessCredentialHasMemberParams{OrganizationID: tx.Organization, PrincipalID: id})
	return member, pgcore.MapError(ctx, err)
}
