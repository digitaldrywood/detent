package artifactrecords

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

type CatalogIntentTransition struct {
	CatalogScope
	ID               string
	State            string
	StorageVersion   string
	ReceiptObjectKey string
}

func (s *CatalogSession) CatalogManifestIntent(ctx context.Context, arg CatalogManifestIntentInput) (CatalogManifestIntent, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogManifestIntent{}, err
	}
	row, err := s.tx.Queries.CatalogManifestIntent(ctx, arg)
	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) CatalogManifestIntents(ctx context.Context, arg CatalogManifestIntentsInput) ([]CatalogManifestIntent, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if err := checkPage(int(arg.Limit)); err != nil {
		return nil, err
	}
	rows, err := s.tx.Queries.CatalogManifestIntents(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) PrepareCatalogManifestIntent(ctx context.Context, row CatalogManifestIntent, at time.Time) (CatalogManifestIntent, error) {
	scope := CatalogScope{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID}
	upload, err := s.lockCatalogUpload(ctx, scope)
	if err != nil {
		return CatalogManifestIntent{}, err
	}
	if !slices.Contains([]string{"partial", "complete", "interrupted"}, row.ManifestState) || row.ID == "" || len(row.ID) > 128 || !artifact.ValidHash(row.Sha256, 64) || row.BodyObjectKey == "" || row.Revision < 1 || row.Revision > artifact.MaxObjects+1 || row.BodyBytes < 1 || row.BodyBytes > artifact.MaxManifestBytes || at.IsZero() {
		return CatalogManifestIntent{}, artifact.ErrInvalid
	}
	existing, err := s.tx.Queries.ActiveCatalogManifestIntent(ctx, pgquery.ActiveCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID, Revision: row.Revision, Sha256: row.Sha256})
	if err == nil {
		if existing.BodyBytes != row.BodyBytes || existing.ManifestState != row.ManifestState {
			return CatalogManifestIntent{}, corestore.ErrRevisionConflict
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CatalogManifestIntent{}, pgcore.MapError(ctx, err)
	}
	if !at.Before(upload.ExpiresAt) || row.ManifestState != "interrupted" && !at.Before(upload.UploadDeadline) {
		return CatalogManifestIntent{}, artifact.ErrExpired
	}
	if upload.State != "uploading" || row.Revision != upload.ManifestRevision+1 {
		return CatalogManifestIntent{}, corestore.ErrRevisionConflict
	}
	history, err := s.tx.Queries.CatalogIntentHistory(ctx, pgquery.CatalogIntentHistoryParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID})
	if err != nil {
		return CatalogManifestIntent{}, pgcore.MapError(ctx, err)
	}
	if len(history) >= artifact.MaxIntentHistory {
		return CatalogManifestIntent{}, artifact.ErrQuota
	}
	row.ID = artifact.NewID("intent")
	row.BodyObjectKey = fmt.Sprintf("%s/%s/%s/%s/manifests/%d/%s/%s", row.OrganizationID, row.ProjectID, row.ServiceID, row.UploadID, row.Revision, row.Sha256, row.ID)
	totals, err := s.tx.Queries.CatalogObjectTotals(ctx, pgquery.CatalogObjectTotalsParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID})
	if err != nil {
		return CatalogManifestIntent{}, pgcore.MapError(ctx, err)
	}
	if row.BodyBytes > upload.ReservedBytes-upload.ManifestReservedBytes-totals.PendingBytes {
		return CatalogManifestIntent{}, artifact.ErrQuota
	}
	if _, err := s.tx.Queries.AccountCatalogManifestIntent(ctx, pgquery.AccountCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, ID: row.UploadID, ManifestReservedBytes: row.BodyBytes}); err != nil {
		return CatalogManifestIntent{}, pgcore.Updated(ctx, err)
	}
	result, err := s.tx.Queries.CreateCatalogManifestIntent(ctx, pgquery.CreateCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: row.ProjectID, ServiceID: row.ServiceID, UploadID: row.UploadID, ID: row.ID, Revision: row.Revision, BodyObjectKey: row.BodyObjectKey, Sha256: row.Sha256, BodyBytes: row.BodyBytes, CreatedAt: at, ManifestState: row.ManifestState})
	return result, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) TransitionCatalogManifestIntent(ctx context.Context, arg CatalogIntentTransition) (CatalogManifestIntent, error) {
	if _, err := s.lockCatalogUpload(ctx, arg.CatalogScope); err != nil {
		return CatalogManifestIntent{}, err
	}
	input := pgquery.CatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID}
	current, err := s.tx.Queries.CatalogManifestIntent(ctx, input)
	if err != nil {
		return CatalogManifestIntent{}, pgcore.MapError(ctx, err)
	}
	var result CatalogManifestIntent
	switch arg.State {
	case "verified":
		if current.WriteState != "written" {
			return CatalogManifestIntent{}, corestore.ErrRevisionConflict
		}
		if arg.StorageVersion == "" {
			return CatalogManifestIntent{}, artifact.ErrInvalid
		}
		if current.StorageVersion != arg.StorageVersion {
			return CatalogManifestIntent{}, corestore.ErrRevisionConflict
		}
		if current.StorageVersion == arg.StorageVersion && current.State == "committed" {
			return current, nil
		}
		result, err = s.tx.Queries.VerifyCatalogManifestIntent(ctx, pgquery.VerifyCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID, StorageVersion: arg.StorageVersion})
	case "discarding":
		if current.WriteState == "ready" {
			current, err = s.tx.Queries.SetCatalogManifestWrite(ctx, pgquery.SetCatalogManifestWriteParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID, WriteState: "rejected"})
			if err != nil {
				return CatalogManifestIntent{}, pgcore.MapError(ctx, err)
			}
		}
		if current.State == "discarded" {
			return current, nil
		}
		result, err = s.tx.Queries.BeginCatalogManifestDiscard(ctx, pgquery.BeginCatalogManifestDiscardParams(input))
	case "discarded":
		if arg.ReceiptObjectKey == "" {
			return CatalogManifestIntent{}, artifact.ErrInvalid
		}
		if current.WriteState != "written" && current.WriteState != "rejected" {
			return CatalogManifestIntent{}, corestore.ErrRevisionConflict
		}
		if current.State == "discarded" {
			if current.ReceiptObjectKey != arg.ReceiptObjectKey {
				return CatalogManifestIntent{}, corestore.ErrRevisionConflict
			}
			return current, nil
		}
		result, err = s.tx.Queries.FinishCatalogManifestDiscard(ctx, pgquery.FinishCatalogManifestDiscardParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID, ReceiptObjectKey: arg.ReceiptObjectKey})
		if err != nil {
			return CatalogManifestIntent{}, pgcore.Updated(ctx, err)
		}
		if _, err := s.tx.Queries.AccountCatalogManifestIntent(ctx, pgquery.AccountCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, ID: arg.UploadID, ManifestReservedBytes: -current.BodyBytes}); err != nil {
			return CatalogManifestIntent{}, pgcore.Updated(ctx, err)
		}
	default:
		return CatalogManifestIntent{}, artifact.ErrInvalid
	}
	return result, pgcore.Updated(ctx, err)
}

func (s *CatalogSession) PruneCatalogManifestIntent(ctx context.Context, arg CatalogIntentTransition) error {
	if _, err := s.lockCatalogUpload(ctx, arg.CatalogScope); err != nil {
		return err
	}
	row, err := s.tx.Queries.CatalogManifestIntent(ctx, pgquery.CatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if row.State != "committed" && row.State != "discarded" || row.State == "discarded" && (arg.ReceiptObjectKey == "" || arg.ReceiptObjectKey != row.ReceiptObjectKey) {
		return corestore.ErrRevisionConflict
	}
	return pgcore.MapError(ctx, s.tx.Queries.PruneCatalogManifestIntent(ctx, pgquery.PruneCatalogManifestIntentParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, UploadID: arg.UploadID, ID: arg.ID}))
}
