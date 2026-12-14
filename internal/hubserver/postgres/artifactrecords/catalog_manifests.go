package artifactrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func (s *CatalogSession) CommitCatalogManifest(ctx context.Context, row CatalogManifest) (CatalogManifest, error) {
	scope := CatalogScope{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID}
	upload, err := s.lockCatalogUpload(ctx, scope)
	if err != nil {
		return CatalogManifest{}, err
	}
	if row.ID == "" || row.Revision < 1 || row.Revision > artifact.MaxObjects+1 || row.RetentionPolicyID == "" || !artifact.ValidHash(row.Sha256, 64) || row.BodyObjectKey == "" || row.BodyBytes < 1 || row.BodyBytes > artifact.MaxManifestBytes || row.ObservedAt.IsZero() || row.State != "partial" && row.State != "complete" && row.State != "interrupted" || !row.CreatedAt.Equal(upload.CreatedAt) || !row.ExpiresAt.Equal(upload.ExpiresAt) {
		return CatalogManifest{}, artifact.ErrInvalid
	}
	existing, err := s.tx.Queries.CatalogManifest(ctx, pgquery.CatalogManifestParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID, Revision: row.Revision})
	if err == nil {
		if existing.ID != row.ID || existing.Sha256 != row.Sha256 || existing.BodyObjectKey != row.BodyObjectKey || existing.State != row.State || existing.TotalBytes != row.TotalBytes || existing.Objects != row.Objects || existing.BodyBytes != row.BodyBytes {
			return CatalogManifest{}, corestore.ErrRevisionConflict
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CatalogManifest{}, pgcore.MapError(ctx, err)
	}
	if upload.State != "uploading" || row.Revision != upload.ManifestRevision+1 {
		return CatalogManifest{}, corestore.ErrRevisionConflict
	}
	if row.State != "interrupted" && !row.ObservedAt.Before(upload.UploadDeadline) {
		return CatalogManifest{}, artifact.ErrExpired
	}
	if row.BodyBytes > upload.ReservedBytes {
		return CatalogManifest{}, artifact.ErrQuota
	}
	totals, err := s.tx.Queries.CatalogObjectTotals(ctx, pgquery.CatalogObjectTotalsParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID})
	if err != nil {
		return CatalogManifest{}, pgcore.MapError(ctx, err)
	}
	if totals.VerifiedCount != int64(row.Objects) || totals.VerifiedBytes != row.TotalBytes || row.State != "partial" && totals.PendingCount != 0 {
		return CatalogManifest{}, corestore.ErrRevisionConflict
	}
	intent, err := s.tx.Queries.CatalogManifestIntentByKey(ctx, pgquery.CatalogManifestIntentByKeyParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID, BodyObjectKey: row.BodyObjectKey})
	if err != nil {
		return CatalogManifest{}, pgcore.MapError(ctx, err)
	}
	if intent.WriteState != "written" || intent.ManifestState != row.State || intent.State != "pending" || intent.StorageVersion == "" || intent.Revision != row.Revision || intent.Sha256 != row.Sha256 || intent.BodyBytes != row.BodyBytes || row.State != "partial" && upload.ManifestReservedBytes != intent.BodyBytes {
		return CatalogManifest{}, corestore.ErrRevisionConflict
	}
	if _, err := s.tx.Queries.AccountCatalogManifestIntent(ctx, pgquery.AccountCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, ID: row.UploadID, ManifestReservedBytes: -intent.BodyBytes}); err != nil {
		return CatalogManifest{}, pgcore.Updated(ctx, err)
	}
	if _, err := s.tx.Queries.CommitCatalogManifestIntent(ctx, pgquery.CommitCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID, ID: intent.ID}); err != nil {
		return CatalogManifest{}, pgcore.Updated(ctx, err)
	}
	result, err := s.tx.Queries.CreateCatalogManifest(ctx, pgquery.CreateCatalogManifestParams(row))
	if err != nil {
		return CatalogManifest{}, pgcore.MapError(ctx, err)
	}
	sealed, err := s.tx.Queries.SealCatalogUpload(ctx, pgquery.SealCatalogUploadParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, ID: row.UploadID, Revision: row.Revision, State: row.State, BodyBytes: row.BodyBytes})
	if err != nil {
		return CatalogManifest{}, pgcore.Updated(ctx, err)
	}
	if err := s.adjustCatalogUsage(ctx, upload.ServiceID, upload.BindingMode, sealed.ReservedBytes-upload.ReservedBytes, row.BodyBytes); err != nil {
		return CatalogManifest{}, err
	}
	if err := s.tx.Queries.EnqueueCatalogPublication(ctx, pgquery.EnqueueCatalogPublicationParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, ManifestID: row.ID, UpdatedAt: row.ObservedAt}); err != nil {
		return CatalogManifest{}, pgcore.MapError(ctx, err)
	}
	return result, nil
}

func (s *CatalogSession) RecordCatalogPublication(ctx context.Context, arg CatalogPublicationResult) (CatalogPublication, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogPublication{}, err
	}
	if arg.UpdatedAt.IsZero() || arg.Outcome == "committed" && arg.ExternalReceipt == "" {
		return CatalogPublication{}, artifact.ErrInvalid
	}
	if _, err := s.lockCatalogUsage(ctx); err != nil {
		return CatalogPublication{}, err
	}
	result, err := s.tx.Queries.RecordCatalogPublication(ctx, arg)
	if errors.Is(err, pgx.ErrNoRows) {
		result, err = s.tx.Queries.CatalogPublication(ctx, pgquery.CatalogPublicationParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, ManifestID: arg.ManifestID})
		if err == nil && (result.Outcome != arg.Outcome || result.ExternalReceipt != arg.ExternalReceipt) {
			return CatalogPublication{}, corestore.ErrRevisionConflict
		}
	}
	return result, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) BeginCatalogDeletion(ctx context.Context, scope CatalogScope) (CatalogUpload, error) {
	row, err := s.lockCatalogUpload(ctx, scope)
	if err != nil {
		return CatalogUpload{}, err
	}
	if row.State == "deleted" || row.State == "deletion_pending" {
		return row, nil
	}
	result, err := s.tx.Queries.BeginCatalogDeletion(ctx, pgquery.BeginCatalogDeletionParams{OrganizationID: s.tx.Organization, ProjectID: scope.ProjectID, ServiceID: scope.ServiceID, ID: scope.UploadID})
	return result, pgcore.Updated(ctx, err)
}

func (s *CatalogSession) FinishCatalogDeletion(ctx context.Context, arg CatalogDeletion) (CatalogUpload, error) {
	row, err := s.lockCatalogUpload(ctx, arg.CatalogScope)
	if err != nil {
		return CatalogUpload{}, err
	}
	if arg.At.IsZero() || arg.ReceiptObjectKey == "" {
		return CatalogUpload{}, artifact.ErrInvalid
	}
	if row.State == "deleted" {
		if row.DeletionReceiptObjectKey == nil || *row.DeletionReceiptObjectKey != arg.ReceiptObjectKey {
			return CatalogUpload{}, corestore.ErrRevisionConflict
		}
		return row, nil
	}
	if row.State != "deletion_pending" {
		return CatalogUpload{}, corestore.ErrRevisionConflict
	}
	unsettled, err := s.tx.Queries.CatalogUnsettledWrites(ctx, pgquery.CatalogUnsettledWritesParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID})
	if err != nil {
		return CatalogUpload{}, pgcore.MapError(ctx, err)
	}
	totals, err := s.tx.Queries.CatalogObjectTotals(ctx, pgquery.CatalogObjectTotalsParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID})
	if err != nil {
		return CatalogUpload{}, pgcore.MapError(ctx, err)
	}
	if unsettled || totals.PendingCount != 0 {
		return CatalogUpload{}, corestore.ErrRevisionConflict
	}
	result, err := s.tx.Queries.FinishCatalogDeletion(ctx, pgquery.FinishCatalogDeletionParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, ID: arg.UploadID, DeletedAt: new(arg.At), DeletionReceiptObjectKey: new(arg.ReceiptObjectKey)})
	if err != nil {
		return CatalogUpload{}, pgcore.Updated(ctx, err)
	}
	if err := s.adjustCatalogUsage(ctx, row.ServiceID, row.BindingMode, -row.ReservedBytes, -row.RetainedBytes); err != nil {
		return CatalogUpload{}, err
	}
	return result, nil
}

func (s *CatalogSession) PruneCatalogUpload(ctx context.Context, scope CatalogScope, before time.Time) error {
	if before.IsZero() {
		return artifact.ErrInvalid
	}
	upload, err := s.lockCatalogUpload(ctx, scope)
	if err != nil {
		return err
	}
	if upload.State != "deleted" || upload.DeletedAt == nil || upload.DeletedAt.After(before) {
		return corestore.ErrNotFound
	}
	history, err := s.tx.Queries.CatalogIntentHistory(ctx, pgquery.CatalogIntentHistoryParams{OrganizationID: s.tx.Organization, ProjectID: scope.ProjectID, ServiceID: scope.ServiceID, UploadID: scope.UploadID})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if len(history) != 0 {
		return corestore.ErrRevisionConflict
	}
	count, err := s.tx.Queries.PruneCatalogUpload(ctx, pgquery.PruneCatalogUploadParams{OrganizationID: s.tx.Organization, ProjectID: scope.ProjectID, ServiceID: scope.ServiceID, ID: scope.UploadID, DeletedAt: new(before)})
	if err := pgcore.Affected(ctx, count, err); err != nil {
		return err
	}
	return pgcore.MapError(ctx, s.tx.Queries.PruneEmptyCatalogServiceUsage(ctx, pgquery.PruneEmptyCatalogServiceUsageParams{OrganizationID: s.tx.Organization, ServiceID: scope.ServiceID}))
}
