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

func AuthorizeUpload(ctx context.Context, tx pgcore.Transaction, reservation artifact.Reservation, now time.Time) error {
	if err := tx.CheckOrganization(tracker.OrganizationID(reservation.OrganizationID)); err != nil {
		return err
	}
	if now.IsZero() {
		return corestore.ErrInvalidCursor
	}
	project, now := tracker.ProjectID(reservation.ProjectID), recordTime(now)
	expires := now.Add(artifactstore.UploadAuthorizationLifetime)
	if err := tx.Queries.ArtifactUploadAuthorizationPruneAttempt(ctx, pgquery.ArtifactUploadAuthorizationPruneAttemptParams{OrganizationID: tx.Organization, ProjectID: project, AttemptID: reservation.AttemptID, Now: now, BatchLimit: artifactstore.UploadAuthorizationPruneBatch}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	refreshed, err := tx.Queries.ArtifactUploadAuthorizationRefresh(ctx, pgquery.ArtifactUploadAuthorizationRefreshParams{ExpiresAt: expires, OrganizationID: tx.Organization, ProjectID: project, ServiceID: reservation.ServiceID, IdempotencyKey: reservation.Key, WorkItemID: reservation.WorkItemID, RunID: reservation.RunID, AttemptID: reservation.AttemptID, Kind: reservation.Kind, Bytes: reservation.Bytes})
	if err != nil || refreshed == 1 {
		return pgcore.MapError(ctx, err)
	}
	live, err := tx.Queries.ArtifactUploadAuthorizationLiveCount(ctx, pgquery.ArtifactUploadAuthorizationLiveCountParams{OrganizationID: tx.Organization, ProjectID: project, AttemptID: reservation.AttemptID, Now: now, PageLimit: artifactstore.UploadAuthorizationLimit})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if live >= artifactstore.UploadAuthorizationLimit {
		return artifact.ErrQuota
	}
	inserted, err := tx.Queries.ArtifactUploadAuthorizationInsert(ctx, pgquery.ArtifactUploadAuthorizationInsertParams{OrganizationID: tx.Organization, ProjectID: project, ServiceID: reservation.ServiceID, IdempotencyKey: reservation.Key, WorkItemID: reservation.WorkItemID, RunID: reservation.RunID, AttemptID: reservation.AttemptID, Kind: reservation.Kind, Bytes: reservation.Bytes, CreatedAt: now, ExpiresAt: expires})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if inserted != 1 {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func ConsumeUpload(ctx context.Context, tx pgcore.Transaction, reference artifact.Reference, now time.Time) error {
	if err := tx.CheckOrganization(tracker.OrganizationID(reference.OrganizationID)); err != nil {
		return err
	}
	project := tracker.ProjectID(reference.ProjectID)
	published, err := tx.Queries.ArtifactReferencePublished(ctx, pgquery.ArtifactReferencePublishedParams{OrganizationID: tx.Organization, ProjectID: project, ArtifactID: reference.ArtifactID, ServiceID: reference.ServiceID, WorkItemID: reference.WorkItemID, RunID: reference.RunID, AttemptID: reference.AttemptID, Kind: reference.Kind})
	if err != nil || published {
		return pgcore.MapError(ctx, err)
	}
	consumed, err := tx.Queries.ArtifactUploadAuthorizationConsume(ctx, pgquery.ArtifactUploadAuthorizationConsumeParams{OrganizationID: tx.Organization, ProjectID: project, ServiceID: reference.ServiceID, AttemptID: reference.AttemptID, Kind: reference.Kind, Now: recordTime(now), WorkItemID: reference.WorkItemID, RunID: reference.RunID, Bytes: reference.Bytes})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if consumed != 1 {
		return corestore.ErrNotFound
	}
	return nil
}

func PruneExpiredUploadAuthorizations(ctx context.Context, tx pgcore.Transaction, limit int) (int64, error) {
	if limit < 1 || limit > artifactstore.MaxUploadAuthorizationPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	var count int64
	err := tx.DB.QueryRow(ctx, `SELECT prune_expired_artifact_upload_authorizations($1)`, limit).Scan(&count)
	return count, pgcore.MapError(ctx, err)
}
