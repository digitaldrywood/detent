package hubserver

import (
	"context"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/readableurls"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

func readIssueBrowserPath(ctx context.Context, query hubapi.NativeQueryer, id string) (string, error) {
	var organization, project string
	var number int
	if err := query.QueryRowContext(ctx, `SELECT o.slug,p.slug,i.number FROM issues i JOIN organizations o ON o.id=i.organization_id JOIN projects p ON p.id=i.project_id WHERE i.native_id=?`, id).Scan(&organization, &project, &number); err != nil {
		return "", err
	}
	return hubrecords.IssueBrowserPath(organization, project, number), nil
}

func (s *Service) readableURLsService() *readableurls.Service {
	return readableurls.New(readableurls.Deps{
		Repository:       func() tenantstore.Repository { return s.config.TenantRepository },
		AccessRepository: func() tenantstore.Repository { return s.config.AccessRepository },
		HostedPublicURL: func() (string, bool) {
			if s.config.Hosted == nil {
				return "", false
			}
			return s.config.Hosted.PublicURL, true
		},
		HostedBase:                   s.hostedBase,
		HostedShared:                 s.hostedShared,
		AppOrganizationID:            s.appOrganizationID,
		AppCredential:                s.appCredential,
		AccessRead:                   s.AccessRead,
		AuthorizeAccessScope:         s.AuthorizeAccessScope,
		RecheckProjectRecordMutation: s.RecheckProjectRecordMutation,
		ProjectRecordSlugSettings:    s.projectRecordSlugSettings,
		ReadIssueBrowserPath:         s.readIssueBrowserPath,
		NativeAPIError: func(c echo.Context, err error) error {
			return s.NativeAPIError(c, err)
		},
		InvalidAPIRequest: s.InvalidAPIRequest,
	})
}

func (s *Service) syncOrganizationSlug(ctx context.Context, slug string) error {
	return s.readableURLsService().SyncOrganizationSlug(ctx, slug)
}

func (s *Service) slugSettings(c echo.Context) error {
	return s.readableURLsService().SlugSettings(c)
}

func (s *Service) readableReference(ctx context.Context, scope hubscope.NativeScope, reference string) (string, error) {
	return s.readableURLsService().Reference(ctx, scope, reference)
}

func (s *Service) canonicalToolResult(ctx context.Context, result operatortool.Result, name string) (operatortool.Result, error) {
	return s.readableURLsService().CanonicalToolResult(ctx, result, name)
}

func (s *Service) canonicalBrowserLink(ctx context.Context, link string) (string, error) {
	return s.readableURLsService().CanonicalBrowserLink(ctx, link)
}

func (s *Service) resolveReadablePage(c echo.Context) error {
	return s.readableURLsService().ResolvePage(c)
}

func (s *Service) readableShellPath(c echo.Context) (string, bool, error) {
	return s.readableURLsService().ShellPath(c)
}

func (s *Service) normalizeToolReferences(ctx context.Context, call operatortool.Call) (operatortool.Call, error) {
	return s.readableURLsService().NormalizeToolReferences(ctx, call)
}

func (s *Service) readableOrganizationSlug(ctx context.Context) (string, error) {
	return s.readableURLsService().OrganizationSlug(ctx)
}
