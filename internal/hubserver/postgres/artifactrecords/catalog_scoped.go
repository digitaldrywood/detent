package artifactrecords

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type CatalogBinding = pgquery.ArtifactService
type CatalogTrafficUsage = pgquery.CatalogServiceTrafficRow
type CatalogServiceUploadsInput = pgquery.CatalogServiceUploadsParams

func (s *CatalogSession) CatalogServiceUploads(ctx context.Context, arg CatalogServiceUploadsInput) ([]CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	rows, err := s.tx.Queries.CatalogServiceUploads(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type CatalogServiceBindingInput = pgquery.CatalogServiceBindingParams

func (s *CatalogSession) CatalogServiceBinding(ctx context.Context, arg CatalogServiceBindingInput) (CatalogBinding, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogBinding{}, err
	}
	row, err := s.tx.Queries.CatalogServiceBinding(ctx, arg)
	return row, pgcore.MapError(ctx, err)
}

type CatalogServiceTrafficInput = pgquery.CatalogServiceTrafficParams

func (s *CatalogSession) CatalogServiceTraffic(ctx context.Context, arg CatalogServiceTrafficInput) (CatalogTrafficUsage, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return CatalogTrafficUsage{}, err
	}
	if !arg.Minute_2.After(arg.Minute) || arg.Minute_2.Sub(arg.Minute) > 24*time.Hour+time.Minute {
		return CatalogTrafficUsage{}, corestore.ErrInvalidPage
	}
	row, err := s.tx.Queries.CatalogServiceTraffic(ctx, arg)
	return row, pgcore.MapError(ctx, err)
}

type ScopedCatalogUploadsInput = pgquery.ScopedCatalogUploadsParams

func (s *CatalogSession) ScopedCatalogUploads(ctx context.Context, arg ScopedCatalogUploadsInput) ([]CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogUploads(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedPendingCatalogManifestsInput = pgquery.ScopedPendingCatalogManifestsParams

func (s *CatalogSession) ScopedPendingCatalogManifests(ctx context.Context, arg ScopedPendingCatalogManifestsInput) ([]CatalogManifest, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedPendingCatalogManifests(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedCatalogRetentionInput = pgquery.ScopedCatalogRetentionParams

func (s *CatalogSession) ScopedCatalogRetention(ctx context.Context, arg ScopedCatalogRetentionInput) ([]CatalogUpload, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	if arg.Category < 0 || arg.Category > 4 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogRetention(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedCatalogObjectsInput = pgquery.ScopedCatalogObjectsParams

func (s *CatalogSession) ScopedCatalogObjects(ctx context.Context, arg ScopedCatalogObjectsInput) ([]CatalogObject, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogObjects(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedCatalogManifestsInput = pgquery.ScopedCatalogManifestsParams

func (s *CatalogSession) ScopedCatalogManifests(ctx context.Context, arg ScopedCatalogManifestsInput) ([]CatalogManifest, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogManifests(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedCatalogIntentsInput = pgquery.ScopedCatalogIntentsParams

func (s *CatalogSession) ScopedCatalogIntents(ctx context.Context, arg ScopedCatalogIntentsInput) ([]CatalogManifestIntent, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogIntents(ctx, arg)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}

type ScopedCatalogTrafficPrune struct {
	OrganizationID                                      tracker.OrganizationID
	ServiceID, ProjectID, PublisherID, AfterProject     string
	Before, AfterServiceMinute, AfterOrganizationMinute time.Time
	PageLimit                                           int32
}

type CatalogTrafficPruneProgress struct {
	ProjectID                         string
	ServiceMinute, OrganizationMinute time.Time
}

func (s *CatalogSession) PruneScopedCatalogTraffic(ctx context.Context, arg ScopedCatalogTrafficPrune) (CatalogTrafficPruneProgress, error) {
	var progress CatalogTrafficPruneProgress
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return progress, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 || arg.Before.IsZero() {
		return progress, corestore.ErrInvalidPage
	}
	projectLimit := min(int32(8), arg.PageLimit)
	var projects []tracker.ProjectID
	var err error
	if arg.PublisherID == "" {
		projects, err = s.tx.Queries.CatalogTrafficPruneOwnerProjects(ctx, pgquery.CatalogTrafficPruneOwnerProjectsParams{OrganizationID: arg.OrganizationID, ServiceID: arg.ServiceID, ProjectID: arg.ProjectID, AfterProject: arg.AfterProject, PageLimit: projectLimit})
	} else {
		projects, err = s.tx.Queries.CatalogTrafficPruneProjects(ctx, pgquery.CatalogTrafficPruneProjectsParams{OrganizationID: arg.OrganizationID, ServiceID: arg.ServiceID, ProjectID: arg.ProjectID, PublisherID: arg.PublisherID, AfterProject: arg.AfterProject, PageLimit: projectLimit})
	}
	if err != nil {
		return progress, pgcore.MapError(ctx, err)
	}
	budget := max(int32(1), arg.PageLimit/int32(max(1, len(projects))))
	for _, project := range projects {
		input := pgquery.PruneScopedCatalogTrafficParams{OrganizationID: arg.OrganizationID, ProjectID: project, ServiceID: arg.ServiceID, Before: arg.Before, PageLimit: budget}
		if err := s.tx.Queries.PruneScopedCatalogTraffic(ctx, input); err != nil {
			return progress, pgcore.MapError(ctx, err)
		}
		if err := s.tx.Queries.PruneScopedCatalogTrafficReceipts(ctx, pgquery.PruneScopedCatalogTrafficReceiptsParams(input)); err != nil {
			return progress, pgcore.MapError(ctx, err)
		}
	}
	if len(projects) == int(projectLimit) {
		progress.ProjectID = string(projects[len(projects)-1])
	}
	progress.ServiceMinute, err = s.pruneCatalogServiceTrafficPage(ctx, pgquery.CatalogServiceTrafficExpiryPageParams{OrganizationID: arg.OrganizationID, ServiceID: arg.ServiceID, AfterMinute: arg.AfterServiceMinute, Before: arg.Before, PageLimit: arg.PageLimit})
	if err != nil {
		return progress, err
	}
	progress.OrganizationMinute, err = s.pruneCatalogServiceTrafficPage(ctx, pgquery.CatalogServiceTrafficExpiryPageParams{OrganizationID: arg.OrganizationID, AfterMinute: arg.AfterOrganizationMinute, Before: arg.Before.Add(-30 * 24 * time.Hour), PageLimit: arg.PageLimit})
	return progress, err
}

func (s *CatalogSession) pruneCatalogServiceTrafficPage(ctx context.Context, arg pgquery.CatalogServiceTrafficExpiryPageParams) (time.Time, error) {
	minutes, err := s.tx.Queries.CatalogServiceTrafficExpiryPage(ctx, arg)
	if err != nil {
		return time.Time{}, pgcore.MapError(ctx, err)
	}
	if len(minutes) != 0 {
		if err := s.tx.Queries.PruneCatalogServiceTraffic(ctx, pgquery.PruneCatalogServiceTrafficParams{OrganizationID: arg.OrganizationID, ServiceID: arg.ServiceID, Minutes: minutes}); err != nil {
			return time.Time{}, pgcore.MapError(ctx, err)
		}
	}
	if len(minutes) == int(arg.PageLimit) {
		return minutes[len(minutes)-1], nil
	}
	return time.Time{}, nil
}

type ScopedCatalogPublicationsInput = pgquery.ScopedCatalogPublicationsParams

func (s *CatalogSession) ScopedCatalogPublications(ctx context.Context, arg ScopedCatalogPublicationsInput) ([]CatalogPublication, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogPublications(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

type ScopedCatalogTrafficBucketsInput = pgquery.ScopedCatalogTrafficBucketsParams

func (s *CatalogSession) ScopedCatalogTrafficBuckets(ctx context.Context, arg ScopedCatalogTrafficBucketsInput) ([]CatalogTrafficBucket, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogTrafficBuckets(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

type ScopedCatalogTrafficReceiptsInput = pgquery.ScopedCatalogTrafficReceiptsParams

func (s *CatalogSession) ScopedCatalogTrafficReceipts(ctx context.Context, arg ScopedCatalogTrafficReceiptsInput) ([]CatalogTrafficReceipt, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogTrafficReceipts(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

type ScopedCatalogSettingsInput = pgquery.ScopedCatalogSettingsParams

func (s *CatalogSession) ScopedCatalogSettings(ctx context.Context, arg ScopedCatalogSettingsInput) ([]CatalogTrafficSettings, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogSettings(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}

type CatalogExecutionAuthorityInput = pgquery.CatalogExecutionAuthorityParams

func (s *CatalogSession) CatalogExecutionAuthority(ctx context.Context, arg CatalogExecutionAuthorityInput) error {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return err
	}
	_, err := s.tx.Queries.CatalogExecutionAuthority(ctx, arg)
	return pgcore.MapError(ctx, err)
}

type ScopedCatalogPoliciesInput = pgquery.ScopedCatalogPoliciesParams

func (s *CatalogSession) ScopedCatalogPolicies(ctx context.Context, arg ScopedCatalogPoliciesInput) ([]CatalogBinding, error) {
	if err := s.tx.CheckOrganization(arg.OrganizationID); err != nil {
		return nil, err
	}
	if arg.PageLimit < 1 || arg.PageLimit > 32 {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.tx.Queries.ScopedCatalogPolicies(ctx, arg)
	return rows, pgcore.MapError(ctx, err)
}
