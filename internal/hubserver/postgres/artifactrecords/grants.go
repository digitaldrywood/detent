package artifactrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func ReadGrant(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, hash string) (artifactstore.ReadGrant, error) {
	row, err := tx.Queries.ArtifactReadGrantGet(ctx, pgquery.ArtifactReadGrantGetParams{OrganizationID: tx.Organization, ProjectID: project, TokenHash: hash})
	return artifactstore.ReadGrant{ProjectID: row.ProjectID, WorkItemID: tracker.NativeWorkItemID(row.WorkItemID), TokenHash: row.TokenHash, PrincipalID: row.PrincipalID, ServiceID: row.ServiceID, ArtifactID: row.ArtifactID, Revision: row.Revision, ExpiresAt: row.ExpiresAt, SessionHash: row.HostedSessionHash}, pgcore.MapError(ctx, err)
}

func CreateReadGrant(ctx context.Context, tx pgcore.Transaction, grant artifactstore.ReadGrant, now time.Time) error {
	if !artifact.ValidHash(grant.TokenHash, 64) || grant.PrincipalID == "" || grant.ExpiresAt.IsZero() || now.IsZero() {
		return corestore.ErrInvalidCursor
	}
	if _, err := tx.DB.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "artifact_grants|"+string(tx.Organization)+"|"+grant.PrincipalID); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if err := tx.Queries.ArtifactReadGrantDeleteExpired(ctx, pgquery.ArtifactReadGrantDeleteExpiredParams{OrganizationID: tx.Organization, PrincipalID: grant.PrincipalID, Now: recordTime(now), BatchLimit: artifactstore.ReadGrantPruneBatch}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	live, err := tx.Queries.ArtifactReadGrantLiveCount(ctx, pgquery.ArtifactReadGrantLiveCountParams{OrganizationID: tx.Organization, PrincipalID: grant.PrincipalID, ExpiresAt: recordTime(now), Limit: artifactstore.ReadGrantLimit})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if live >= artifactstore.ReadGrantLimit {
		return artifact.ErrQuota
	}
	return pgcore.MapError(ctx, tx.Queries.ArtifactReadGrantInsert(ctx, pgquery.ArtifactReadGrantInsertParams{OrganizationID: tx.Organization, ProjectID: grant.ProjectID, TokenHash: grant.TokenHash, PrincipalID: grant.PrincipalID, ServiceID: grant.ServiceID, ArtifactID: grant.ArtifactID, Revision: grant.Revision, ExpiresAt: recordTime(grant.ExpiresAt), HostedSessionHash: grant.SessionHash}))
}

func PruneExpiredReadGrants(ctx context.Context, tx pgcore.Transaction, now time.Time, limit int) (int64, error) {
	if now.IsZero() || limit < 1 || limit > artifactstore.MaxReadGrantPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	count, err := tx.Queries.ArtifactReadGrantPruneExpired(ctx, pgquery.ArtifactReadGrantPruneExpiredParams{OrganizationID: tx.Organization, Now: recordTime(now), BatchLimit: int32(limit)})
	return count, pgcore.MapError(ctx, err)
}
