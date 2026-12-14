package artifactrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

type CatalogServiceUsageInput = pgquery.CatalogServiceUsageParams

func (s *CatalogSession) CatalogServiceUsage(ctx context.Context, arg CatalogServiceUsageInput) (CatalogUsage, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogUsage{}, err
	}
	row, err := s.tx.Queries.CatalogServiceUsage(ctx, arg)
	if err != nil {
		return CatalogUsage{}, pgcore.MapError(ctx, err)
	}
	if !row.HasCounter && row.Active {
		return CatalogUsage{}, artifact.ErrIntegrity
	}
	return CatalogUsage{OrganizationID: s.tx.Organization, RetainedBytes: row.RetainedBytes, ReservedBytes: row.ReservedBytes}, nil
}

func (s *CatalogSession) ensureCatalogServiceUsage(ctx context.Context, service string) (CatalogUsage, error) {
	row, err := s.CatalogServiceUsage(ctx, CatalogServiceUsageInput{OrganizationID: s.tx.Organization, ServiceID: service})
	if err != nil {
		return CatalogUsage{}, err
	}
	if err := s.tx.Queries.EnsureCatalogServiceUsage(ctx, pgquery.EnsureCatalogServiceUsageParams{OrganizationID: s.tx.Organization, ServiceID: service}); err != nil {
		return CatalogUsage{}, pgcore.MapError(ctx, err)
	}
	return row, nil
}
