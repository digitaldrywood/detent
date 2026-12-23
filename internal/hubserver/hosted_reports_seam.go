package hubserver

import (
	"context"
	"log/slog"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedreports"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type reportShippedResponse = hostedreports.ReportShippedResponse
type postgresProductivityMetrics = hostedreports.PostgresProductivityMetrics
type postgresOrganizationProductivity = hostedreports.PostgresOrganizationProductivity

func (s *Service) hostedReportsService() *hostedreports.Service {
	return hostedreports.New(hostedreports.Deps{
		Repository: func() tenantstore.Repository { return s.config.TenantRepository },
		Clock:      s.config.Clock,
		Logger:     func() *slog.Logger { return s.config.Logger },
		HostedOrganizationID: func() string {
			if s.config.Hosted == nil {
				return ""
			}
			return s.config.Hosted.OrganizationID
		},
		AppOrganizationID:         s.appOrganizationID,
		RunDetailStore:            s.RunDetailStore,
		RunDetailStoreFor:         s.runDetailStoreFor,
		HostedCredential:          s.hostedCredential,
		UsageCredentialError:      s.usageCredentialError,
		HostedJSONError:           s.hostedJSONError,
		NativeAPIError:            func(c echo.Context, err error) error { return s.NativeAPIError(c, err) },
		AuthorizeAccessScope:      s.AuthorizeAccessScope,
		UsageReadableProjects:     s.usageReadableProjects,
		AnalyticsReadableProjects: s.analyticsReadableProjects,
	})
}

func (s *Service) readReportsFacets(ctx context.Context, projects []string, w operatortool.AnalyticsWindow) (reportsFacets, error) {
	return s.hostedReportsService().ReadReportsFacets(ctx, projects, w)
}

func (s *Service) reportsReadableProjects(ctx context.Context, credential hubapi.APICredential, project string) ([]string, bool, error) {
	return s.hostedReportsService().ReportsReadableProjects(ctx, credential, project)
}

func (s *Service) hostedReports(c echo.Context) error {
	return s.hostedReportsService().HostedReports(c)
}

func (s *Service) hostedReportOptions(c echo.Context) error {
	return s.hostedReportsService().HostedReportOptions(c)
}

func (s *Service) hostedReportShipped(c echo.Context) error {
	return s.hostedReportsService().HostedReportShipped(c)
}

func (s *Service) hostedReportExport(c echo.Context) error {
	return s.hostedReportsService().HostedReportExport(c)
}

func (s *Service) readProjectReport(ctx context.Context, credential hubapi.APICredential, project string, w operatortool.AnalyticsWindow, filter reportsFilter) (hostedReportsReport, bool, error) {
	return s.hostedReportsService().ReadProjectReport(ctx, credential, project, w, filter)
}

func (s *Service) readPostgresHostedReport(ctx context.Context, credential hubapi.APICredential, projects []string, w operatortool.AnalyticsWindow, filter reportsFilter, compare bool) (hostedReportsReport, error) {
	return s.hostedReportsService().ReadPostgresHostedReport(ctx, credential, projects, w, filter, compare)
}

func (s *Service) readOrganizationProductivityPostgres(ctx context.Context, credential hubapi.APICredential, projectIDsValue []string, w operatortool.AnalyticsWindow, filter reportsFilter) (postgresOrganizationProductivity, error) {
	return s.hostedReportsService().ReadOrganizationProductivityPostgres(ctx, credential, projectIDsValue, w, filter)
}

func (s *Service) exportOperationsReportForAnalytics(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (operatortool.Result, error) {
	return s.hostedReportsService().ExportOperationsReportForAnalytics(ctx, credential, r, w)
}

func (s *Service) RefreshReportShippedForTenant(ctx context.Context, org tracker.OrganizationID, now time.Time) (int, error) {
	return s.hostedReportsService().RefreshReportShippedForTenant(ctx, org, now)
}

func (s *Service) ReportRollupMaintenanceFeature() hubmaintenance.Feature {
	return s.hostedReportsService().ReportRollupMaintenanceFeature()
}

const reportRollupHorizonDays = hostedreports.ReportRollupHorizonDays

func (s *Service) reportsTrackingIssues(ctx context.Context, scope hubscope.NativeScope, classes []reportClassTotal, failures []nativeFailure) error {
	return s.hostedReportsService().ReportsTrackingIssues(ctx, scope, classes, failures)
}

func (s *Service) readReportShippedPostgres(ctx context.Context, org tracker.OrganizationID, projects []string) (reportShippedResponse, error) {
	return s.hostedReportsService().ReadReportShippedPostgres(ctx, org, projects)
}

func (s *Service) RefreshReportHourlyRollupsSlice(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID, projectCreatedAt, now time.Time) error {
	return s.hostedReportsService().RefreshReportHourlyRollupsSlice(ctx, org, project, projectCreatedAt, now)
}
