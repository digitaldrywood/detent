package hubserver

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/analytics"
	"github.com/digitaldrywood/detent/internal/hubserver/diagnosticstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/usagereport"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) reportsService() *reports.Service {
	return reports.New(reports.Deps{
		TenantRepository:      s.config.TenantRepository,
		Clock:                 s.config.Clock,
		Organization:          func() tracker.OrganizationID { return tracker.OrganizationID(s.appOrganizationID()) },
		RunDetailContext:      s.runDetailContext,
		RunDetailStore:        s.RunDetailStore,
		GrantedAccessProjects: s.grantedAccessProjects,
		RequestMetrics:        s.diagnosticsRequestMetrics,
	})
}

func (s *Service) hostedDiagnostics(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.hostedCredential(ctx, c)
	if err != nil {
		return s.usageCredentialError(c, err)
	}
	window, err := usageRangeWindow(c.QueryParam("range"), s.config.Clock())
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	w := operatortool.AnalyticsWindow{From: window.From, To: window.To, Bucket: time.Hour}
	report, err := s.readCloudDiagnostics(ctx, credential, w)
	if err != nil {
		return s.hostedJSONError(c, http.StatusServiceUnavailable, "Diagnostics are temporarily unavailable")
	}
	return c.JSON(http.StatusOK, report)
}

func (s *Service) readCloudDiagnostics(ctx context.Context, credential hubapi.APICredential, w operatortool.AnalyticsWindow) (diagnosticsReport, error) {
	return s.reportsService().ReadCloudDiagnostics(ctx, credential, w)
}

func (s *Service) readDiagnosticsTenant(ctx context.Context, credential hubapi.APICredential, w operatortool.AnalyticsWindow, requested tracker.ProjectID) (diagnosticsReport, error) {
	return s.reportsService().ReadDiagnosticsTenant(ctx, credential, w, requested)
}

func (s *Service) diagnosticsRequestMetrics(ctx context.Context) (*requestMetricsReport, error) {
	requests, visible, err := s.adminRequestMetrics(ctx)
	if err != nil || !visible {
		return nil, err
	}
	return &requests, nil
}

const maxAnalyticsPopulation = reports.MaxAnalyticsPopulation

type nativeAnalyticsLanding = reports.NativeAnalyticsLanding

type qualityHistoryEvent = reports.QualityHistoryEvent

func summarizeAnalyticsQuality(p0 []reportdata.NativeAnalyticsLanding, p1 []reportdata.QualityHistoryEvent, p2 []reportdata.QualityDiscussion, p3 operatortool.AnalyticsWindow) reportdata.AnalyticsQuality {
	return reportdata.SummarizeAnalyticsQuality(p0, p1, p2, p3)
}

type analyticsResidenceIssue = reports.AnalyticsResidenceIssue
type analyticsResidenceEvent = reports.AnalyticsResidenceEvent
type analyticsResidenceTimeline = reports.AnalyticsResidenceTimeline

func buildAnalyticsResidenceTimeline(p0 reportdata.AnalyticsResidenceIssue, p1 map[string]tracker.NativeState, p2 time.Time) reportdata.AnalyticsResidenceTimeline {
	return reportdata.BuildAnalyticsResidenceTimeline(p0, p1, p2)
}

func applyPostgresReportLandings(p0 *reports.HostedReportsReport, p1 []reportstore.LandingFact, p2 operatortool.AnalyticsWindow, p3 operatortool.AnalyticsWindow, p4 bool) {
	reports.ApplyPostgresReportLandings(p0, p1, p2, p3, p4)
}

type hostedReportsReport = reports.HostedReportsReport

func reportFailureClasses(p0 []reports.NativeFailure) []reports.ReportClassTotal {
	return reports.ReportFailureClasses(p0)
}

type productivityCount = reports.ProductivityCount
type productivityActor = reports.ProductivityActor
type organizationProductivity = reports.OrganizationProductivity

func filterProductivityProjects(p0 []string, p1 []string) []string {
	return reports.FilterProductivityProjects(p0, p1)
}

const maxFailureExampleLength = reports.MaxFailureExampleLength

type nativeFailure = reports.NativeFailure

func failureFirstLine(p0 string) string {
	return reports.FailureFirstLine(p0)
}
func normalizeFailureSignature(p0 string) string {
	return reports.NormalizeFailureSignature(p0)
}
func failureFromAttempt(p0 tracker.NativeRunData, p1 string) (string, string) {
	return reports.FailureFromAttempt(p0, p1)
}
func latestNativeFailureSignature(p0 []reports.NativeFailure, p1 bool) *explain.FailureSignature {
	return reports.LatestNativeFailureSignature(p0, p1)
}

func readPostgresReportUsage(p0 context.Context, p1 tenantstore.Reader, p2 reportstore.OverviewQuery, p3 []reportstore.OverviewFact, p4 operatortool.AnalyticsWindow, p5 operatortool.AnalyticsWindow) (reports.PostgresReportUsage, error) {
	r0, r1 := reports.ReadPostgresReportUsage(p0, p1, p2, p3, p4, p5)
	return r0, hubapi.FromFeatureError(r1)
}
func postgresReportUsageRows(p0 []reportstore.UsageFact) (map[string][]usagereport.Row, error) {
	r0, r1 := reports.PostgresReportUsageRows(p0)
	return r0, hubapi.FromFeatureError(r1)
}

func analyticsPagingContext(p0 context.Context, p1 string) (context.Context, *analytics.Paging, error) {
	r0, r1, r2 := analytics.PagingContext(p0, p1)
	return r0, r1, hubapi.FromFeatureError(r2)
}

type diagnosticsCapacity = reports.DiagnosticsCapacity
type diagnosticsReport = reports.DiagnosticsReport

func projectTenantDiagnostics(p0 diagnosticstore.Snapshot, p1 operatortool.AnalyticsWindow) reports.DiagnosticsReport {
	return reports.ProjectTenantDiagnostics(p0, p1)
}

type reportClassTotal = reports.ReportClassTotal

const reportsAllProjects = reports.ReportsAllProjects
const reportsUnavailableName = reports.ReportsUnavailableName

type reportsFilter = reports.ReportsFilter

func reportsWindow(p0 url.Values, p1 time.Time) (operatortool.AnalyticsWindow, error) {
	r0, r1 := reports.ReportsWindow(p0, p1)
	return r0, hubapi.FromFeatureError(r1)
}

type reportsScopeKey = reports.ReportsScopeKey

func reportsScopeFrom(p0 context.Context) (reports.ReportsScope, bool) {
	return reports.ReportsScopeFrom(p0)
}

type reportsFacet = reports.ReportsFacet
type reportsFacets = reports.ReportsFacets
