package runnerevents

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tenantauth"
)

func Options(readOnly bool) pgtransport.Options {
	if readOnly {
		return pgtransport.Options{ReadOnly: true, Isolation: pgx.RepeatableRead}
	}
	return pgtransport.Options{}
}

func ReadRunnerAuthority(ctx context.Context, pools *pgtransport.Pools, input tenantauth.RequestIdentity, now func() time.Time) (tenantauth.Scope, int, error) {
	var capacity int
	batch := new(pgx.Batch)
	batch.Queue(`SELECT coalesce((SELECT least(r.capacity_limit,m.capacity) FROM runner_identities r JOIN api_tokens t ON t.organization_id=r.organization_id AND t.id=r.token_id JOIN machines m ON m.organization_id=r.organization_id AND m.id=r.machine_id WHERE r.organization_id=$1 AND t.token_hash=$2),0)`, input.Organization, input.CredentialHash).QueryRow(func(row pgx.Row) error { return row.Scan(&capacity) })
	scope, err := tenantauth.New(pools, now).ReadTenantAuthorityBatch(ctx, input, batch)
	return scope, capacity, pgcore.MapError(ctx, err)
}
