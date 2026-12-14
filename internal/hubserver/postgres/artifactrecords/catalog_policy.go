package artifactrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type CatalogPolicyInput = pgquery.CatalogPolicyParams

func (s *CatalogSession) CatalogPolicy(ctx context.Context, arg CatalogPolicyInput) (CatalogBinding, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogBinding{}, err
	}
	if !s.readOnly {
		row, err := s.tx.Queries.LockCatalogPolicy(ctx, pgquery.LockCatalogPolicyParams(arg))
		return row, pgcore.MapError(ctx, err)
	}
	row, err := s.tx.Queries.CatalogPolicy(ctx, arg)
	return row, pgcore.MapError(ctx, err)
}

func (s *CatalogSession) SetCatalogPolicy(ctx context.Context, project tracker.ProjectID, service string, p artifact.Policy) (CatalogBinding, error) {
	if err := p.Validate(); err != nil {
		return CatalogBinding{}, err
	}
	row, err := s.tx.Queries.SetCatalogPolicy(ctx, pgquery.SetCatalogPolicyParams{OrganizationID: s.tx.Organization, ProjectID: project, ServiceID: service, PolicyID: p.ID, RetainedLimit: p.Limits.RetainedBytes, ReservedLimit: p.Limits.ReservedBytes, ArtifactLimit: p.Limits.ArtifactBytes, UploadLimit: p.Limits.UploadBytes, RetentionSeconds: p.Limits.RetentionSeconds, AbandonedSeconds: p.AbandonedUploadSeconds, DeletionSeconds: p.DeletionRecordSeconds, BackupSeconds: p.BackupSeconds})
	return row, pgcore.MapError(ctx, err)
}
