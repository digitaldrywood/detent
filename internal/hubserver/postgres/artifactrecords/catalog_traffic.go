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

func (s *CatalogSession) RecordCatalogTraffic(ctx context.Context, arg CatalogTrafficReport) error {
	return s.recordCatalogTraffic(ctx, arg, false)
}

func (s *CatalogSession) RecordCatalogTrafficNow(ctx context.Context, arg CatalogTrafficReport, at time.Time) error {
	arg.Minute = at.UTC().Truncate(time.Minute)
	return s.recordCatalogTraffic(ctx, arg, true)
}

func (s *CatalogSession) recordCatalogTraffic(ctx context.Context, arg CatalogTrafficReport, authoritativeTime bool) error {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}
	if arg.ID == "" || len(arg.ID) > 200 || arg.Minute.IsZero() || !arg.Minute.Equal(arg.Minute.UTC().Truncate(time.Minute)) || arg.UploadBytes < 0 || arg.UploadBytes > artifact.MaxArtifactBytes || arg.DownloadBytes < 0 || arg.DownloadBytes > artifact.MaxArtifactBytes || arg.Requests < 0 || arg.Requests > artifact.MaxObjects {
		return artifact.ErrInvalid
	}
	if _, err := s.lockCatalogUsage(ctx); err != nil {
		return err
	}
	existing, err := s.tx.Queries.CatalogTrafficReceipt(ctx, pgquery.CatalogTrafficReceiptParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, ID: arg.ID})
	if err == nil {
		if authoritativeTime {
			arg.Minute = existing.Minute
		}
		if !existing.Minute.Equal(arg.Minute) || existing.UploadBytes != arg.UploadBytes || existing.DownloadBytes != arg.DownloadBytes || existing.Requests != arg.Requests {
			return corestore.ErrRevisionConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return pgcore.MapError(ctx, err)
	}
	if err := s.tx.Queries.CreateCatalogTrafficReceipt(ctx, arg); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if err := s.tx.Queries.AddCatalogTraffic(ctx, pgquery.AddCatalogTrafficParams{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ServiceID: arg.ServiceID, Minute: arg.Minute, UploadBytes: arg.UploadBytes, DownloadBytes: arg.DownloadBytes, Requests: arg.Requests}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	binding, err := s.CatalogPolicy(ctx, CatalogPolicyInput{OrganizationID: s.tx.Organization, ProjectID: arg.ProjectID, ID: arg.ServiceID})
	if err != nil {
		return err
	}
	services := []string{arg.ServiceID}
	if binding.BindingMode == "hosted" && binding.HostedOptIn {
		services = append(services, "")
	}
	for _, service := range services {
		if err := s.tx.Queries.AddCatalogServiceTraffic(ctx, pgquery.AddCatalogServiceTrafficParams{OrganizationID: s.tx.Organization, ServiceID: service, Minute: arg.Minute, UploadBytes: arg.UploadBytes, DownloadBytes: arg.DownloadBytes, Requests: arg.Requests}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}

func (s *CatalogSession) PutCatalogTrafficSettings(ctx context.Context, arg CatalogTrafficPolicy) (CatalogTrafficSettings, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogTrafficSettings{}, err
	}
	if arg.WindowSeconds < 1 || arg.RetentionSeconds < arg.WindowSeconds {
		return CatalogTrafficSettings{}, artifact.ErrInvalid
	}
	if _, err := s.lockCatalogUsage(ctx); err != nil {
		return CatalogTrafficSettings{}, err
	}
	row, err := s.tx.Queries.PutCatalogTrafficSettings(ctx, arg)
	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) PruneCatalogTraffic(ctx context.Context, before time.Time, limit int) error {
	if before.IsZero() {
		return artifact.ErrInvalid
	}
	if err := checkPage(limit); err != nil {
		return err
	}
	if _, err := s.tx.Queries.PruneCatalogTraffic(ctx, pgquery.PruneCatalogTrafficParams{OrganizationID: s.tx.Organization, Minute: before, Limit: int32(limit)}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	_, err := s.tx.Queries.PruneCatalogTrafficReceipts(ctx, pgquery.PruneCatalogTrafficReceiptsParams{OrganizationID: s.tx.Organization, Minute: before, Limit: int32(limit)})
	return pgcore.MapError(ctx, err)
}
