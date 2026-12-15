package hubserver

import (
	"context"
	"net/url"

	"github.com/digitaldrywood/detent/internal/hubserver/analytics"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) analyticsService() *analytics.Service {
	organizationID := ""
	if s.config.Hosted != nil {
		organizationID = s.config.Hosted.OrganizationID
	}
	return analytics.New(analytics.Deps{
		TenantRepository:             s.config.TenantRepository,
		SecretKeys:                   s.config.SecretKeys,
		Clock:                        s.config.Clock,
		Logger:                       s.config.Logger,
		OrganizationID:               organizationID,
		Available:                    func() bool { return s.database != nil && s.config.Hosted != nil },
		UnavailableError:             errHubOperatorUnavailable,
		CurrentOperator:              currentHubOperator,
		OperatorResult:               hubOperatorResult,
		AuthorizeAccessScope:         s.AuthorizeAccessScope,
		AccessAuthority:              s.accessAuthority,
		ReadPageLimit:                s.readNativePageLimit,
		RunDetailContext:             s.runDetailContext,
		RunDetailStoreFor:            s.runDetailStoreFor,
		UsageReadableProjects:        s.usageReadableProjects,
		ReadOrganizationProductivity: s.readOrganizationProductivityForAnalytics,
		ExportOperationsReport:       s.exportOperationsReportForAnalytics,
		AdminRequestMetrics:          s.adminRequestMetrics,
		AdminRouteLatency:            s.adminRouteLatency,
	})
}

func (s *Service) readOrganizationProductivityForAnalytics(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (operatortool.Result, error) {
	if s.config.TenantRepository != nil {
		projects, _, err := s.reportsReadableProjects(ctx, credential, reportsAllProjects)
		if err != nil {
			return operatortool.Result{}, err
		}
		if r.ProjectID != "" {
			projects = filterProductivityProjects(projects, []string{r.ProjectID})
		}
		projects = filterProductivityProjects(projects, r.Projects)
		if r.Range != "" {
			w, err = reportsWindow(url.Values{"range": {r.Range}}, s.config.Clock())
			if err != nil {
				return operatortool.Result{}, err
			}
		}
		filter := reportsFilter{Labels: r.Labels, Priorities: r.Priorities, Types: r.Types, FiledBy: r.FiledBy, Runners: r.Runners}
		report, err := s.readOrganizationProductivityPostgres(ctx, credential, projects, w, filter)
		if err != nil {
			return operatortool.Result{}, err
		}
		return hubOperatorResult(report)
	}
	if r.Range != "" {
		var err error
		w, err = reportsWindow(url.Values{"range": {r.Range}}, s.config.Clock())
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
	}
	projects, _, err := s.reportsReadableProjects(ctx, credential, reportsAllProjects)
	if err != nil {
		s.config.Logger.WarnContext(ctx, "resolve organization report projects", "error", err)
		return operatortool.Result{}, errHubOperatorUnavailable
	}
	if r.ProjectID != "" {
		projects = filterProductivityProjects(projects, []string{r.ProjectID})
	}
	projects = filterProductivityProjects(projects, r.Projects)
	filter := reportsFilter{Labels: r.Labels, Priorities: r.Priorities, Types: r.Types, FiledBy: r.FiledBy, Runners: r.Runners}
	report, err := s.readOrganizationProductivityPostgres(ctx, credential, projects, w, filter)
	if err != nil {
		s.config.Logger.WarnContext(ctx, "read organization productivity report", "error", err)
		return operatortool.Result{}, errHubOperatorUnavailable
	}
	return hubOperatorResult(report)
}

func (s *Service) executeAnalyticsRead(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	return s.analyticsService().ExecuteRead(ctx, call)
}

func (s *Service) analyticsReadableProjects(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest) ([]string, error) {
	return s.analyticsService().ReadableProjects(ctx, credential, r)
}

func (s *Service) readNativeAnalyticsTenant(ctx context.Context, scope hubscope.NativeScope, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (reportdata.NativeAnalyticsProject, error) {
	return s.analyticsService().ReadTenant(ctx, scope, r, w)
}

func (s *Service) readNativeAnalyticsAttemptPopulationTenant(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, runner string, usage []reportstore.UsageFact, usageClipped bool) (analytics.AttemptPopulation, string, error) {
	return s.analyticsService().ReadAttemptPopulation(ctx, scope, w, runner, usage, usageClipped)
}

func (s *Service) readNativeFailuresTenant(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, w operatortool.AnalyticsWindow) ([]reportdata.NativeFailure, bool, []string, error) {
	return s.analyticsService().ReadNativeFailures(ctx, scope, item, w)
}

func (s *Service) readAnalyticsReport(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (analytics.NativeAnalyticsReport, error) {
	return s.analyticsService().ReadReport(ctx, credential, r, w)
}

func (s *Service) readNativeAnalyticsUsagePopulationTenant(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow) (reportstore.AnalyticsUsagePage, string, error) {
	return s.analyticsService().ReadUsagePopulation(ctx, scope, w)
}

func (s *Service) readAnalyticsQualityTenant(ctx context.Context, scope hubscope.NativeScope, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (reportdata.AnalyticsQuality, error) {
	return s.analyticsService().ReadQuality(ctx, scope, r, w)
}

func (s *Service) readAnalyticsLandingPopulationTenant(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, name string, reopened []tracker.NativeWorkItemID, escaped []string) (analytics.LandingPopulation, error) {
	return s.analyticsService().ReadLandingPopulation(ctx, scope, w, name, reopened, escaped)
}
