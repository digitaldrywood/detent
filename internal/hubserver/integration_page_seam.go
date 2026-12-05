package hubserver

import (
	"context"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integrationpage"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const integrationPageMaintenanceBytes = integrationpage.MaintenanceBytes

func (s *Service) integrationPageService() *integrationpage.Service {
	return integrationpage.New(integrationpage.Deps{
		Repository: s.config.TenantRepository, Details: s.RunDetailStore(), Now: s.config.Clock, Logger: s.config.Logger,
		Workflow: s.ProjectRecordWorkflow, RecordError: hubapi.ProjectRecordError,
		Resolve: s.resolveNativeRequestScope, Scope: func(c echo.Context) hubapi.Scope { return s.authorization().Scope(hubscope.NativeRequestScope(c)) },
		ReadProject: func(ctx context.Context, scope hubapi.Scope) (projectstore.Record, error) {
			return s.ReadProjectRecord(ctx, hubscope.NativeScope{Organization: scope.Organization, Project: scope.Project})
		},
		Live: func(ctx context.Context, c echo.Context, value *projectstore.Integration) error {
			return s.applyProjectIntegrationLive(ctx, hubscope.NativeRequestScope(c), value)
		},
		Error: func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
		Audit: func(ctx context.Context, c echo.Context, _ hubapi.Scope) error {
			scope := hubscope.NativeRequestScope(c)
			if scope.Credential.Hosted != nil && (!hubscope.HostedReadRequest(c) || scope.Credential.Hosted.SupportActor != "") {
				return s.hostedAudit(ctx, scope.Credential.Hosted, "action", c.Request().Method+" "+c.Path(), string(scope.Project), 0)
			}
			return nil
		},
	})
}
func projectIntegrationRecord(record projectstore.Record) ProjectIntegration {
	return integrationpage.Record(record)
}

func (s *Service) IntegrationPageMaintenanceFeature() hubmaintenance.Feature {
	return s.integrationPageService().MaintenanceFeature()
}
func (s *Service) MaintainIntegrationPage(ctx context.Context, organization tracker.OrganizationID) (bool, error) {
	return s.integrationPageService().Maintain(ctx, organization)
}
func (s *Service) getProjectIntegrationPage(c echo.Context) error {
	return s.integrationPageService().Get(c)
}
