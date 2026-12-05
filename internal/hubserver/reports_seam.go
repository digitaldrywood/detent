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
func qualityCounts(p0 []reportdata.NativeAnalyticsLanding, p1 []reportdata.QualityHistoryEvent, p2 []reportdata.AnalyticsQualityEscape, p3 time.Time, p4 time.Time, p5 time.Time) reportdata.AnalyticsQualityCounts {
	return reportdata.QualityCounts(p0, p1, p2, p3, p4, p5)
}

func postgresReportOpenWork(p0 []reportstore.OpenFact, p1 time.Time, p2 []string) (reports.ReportsOpenWork, []string) {
	return reports.PostgresReportOpenWork(p0, p1, p2)
}
func summarizePostgresHostedReport(p0 []reportstore.OverviewFact, p1 []reportstore.AttemptFact, p2 map[reportstore.CostKey]float64, p3 bool, p4 bool, p5 bool, p6 []string, p7 operatortool.AnalyticsWindow, p8 operatortool.AnalyticsWindow, p9 bool) reports.HostedReportsReport {
	return reports.SummarizePostgresHostedReport(p0, p1, p2, p3, p4, p5, p6, p7, p8, p9)
}
func markPostgresReportCoverage(p0 *reports.HostedReportsReport, p1 []reportstore.ProjectHistory, p2 []reportstore.AttemptFact) {
	reports.MarkPostgresReportCoverage(p0, p1, p2)
}

type analyticsResidenceIssue = reports.AnalyticsResidenceIssue
type analyticsResidenceEvent = reports.AnalyticsResidenceEvent
type analyticsResidenceTimeline = reports.AnalyticsResidenceTimeline

func buildAnalyticsResidenceTimeline(p0 reportdata.AnalyticsResidenceIssue, p1 map[string]tracker.NativeState, p2 time.Time) reportdata.AnalyticsResidenceTimeline {
	return reportdata.BuildAnalyticsResidenceTimeline(p0, p1, p2)
}

func applyPostgresReportHistory(p0 *reports.HostedReportsReport, p1 []reportstore.ProjectHistory, p2 []reportstore.OverviewFact, p3 operatortool.AnalyticsWindow, p4 operatortool.AnalyticsWindow) {
	reports.ApplyPostgresReportHistory(p0, p1, p2, p3, p4)
}
func applyPostgresReportLandings(p0 *reports.HostedReportsReport, p1 []reportstore.LandingFact, p2 operatortool.AnalyticsWindow, p3 operatortool.AnalyticsWindow, p4 bool) {
	reports.ApplyPostgresReportLandings(p0, p1, p2, p3, p4)
}
func applyPostgresReportFailures(p0 *reports.HostedReportsReport, p1 []reportstore.AttemptFact, p2 operatortool.AnalyticsWindow, p3 operatortool.AnalyticsWindow, p4 bool) {
	reports.ApplyPostgresReportFailures(p0, p1, p2, p3, p4)
}

type hostedReportsReport = reports.HostedReportsReport

func reportFailureClasses(p0 []reports.NativeFailure) []reports.ReportClassTotal {
	return reports.ReportFailureClasses(p0)
}

type productivityCount = reports.ProductivityCount
type productivityBucket = reports.ProductivityBucket
type productivityActor = reports.ProductivityActor
type organizationProductivity = reports.OrganizationProductivity

func productivityBuckets(p0 operatortool.AnalyticsWindow, p1 []string) []reports.ProductivityBucket {
	return reports.ProductivityBuckets(p0, p1)
}
func productivityBucketCount(p0 []reports.ProductivityBucket, p1 operatortool.AnalyticsWindow, p2 time.Time, p3 string, p4 bool) {
	reports.ProductivityBucketCount(p0, p1, p2, p3, p4)
}
func productivityActorCount(p0 map[string]*reports.ProductivityActor, p1 string, p2 string, p3 string, p4 bool) {
	reports.ProductivityActorCount(p0, p1, p2, p3, p4)
}
func productivityActors(p0 map[string]*reports.ProductivityActor) []reports.ProductivityActor {
	return reports.ProductivityActors(p0)
}
func filterProductivityProjects(p0 []string, p1 []string) []string {
	return reports.FilterProductivityProjects(p0, p1)
}
func withoutPriorPeriod(p0 reports.HostedReportsReport) reports.HostedReportsReport {
	return reports.WithoutPriorPeriod(p0)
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

type postgresReportUsage = reports.PostgresReportUsage

func readPostgresReportUsage(p0 context.Context, p1 tenantstore.Reader, p2 reportstore.OverviewQuery, p3 []reportstore.OverviewFact, p4 operatortool.AnalyticsWindow, p5 operatortool.AnalyticsWindow) (reports.PostgresReportUsage, error) {
	r0, r1 := reports.ReadPostgresReportUsage(p0, p1, p2, p3, p4, p5)
	return r0, hubapi.FromFeatureError(r1)
}
func postgresReportUsageRows(p0 []reportstore.UsageFact) (map[string][]usagereport.Row, error) {
	r0, r1 := reports.PostgresReportUsageRows(p0)
	return r0, hubapi.FromFeatureError(r1)
}
func applyPostgresReportUsage(p0 *reports.HostedReportsReport, p1 []reportstore.OverviewFact, p2 []reportstore.AttemptFact, p3 []reportstore.UsageFact, p4 operatortool.AnalyticsWindow, p5 operatortool.AnalyticsWindow, p6 bool) error {
	r0 := reports.ApplyPostgresReportUsage(p0, p1, p2, p3, p4, p5, p6)
	return hubapi.FromFeatureError(r0)
}
func readPostgresReportCompletionCosts(p0 context.Context, p1 tenantstore.Reader, p2 reportstore.OverviewQuery, p3 []reportstore.OverviewFact, p4 operatortool.AnalyticsWindow, p5 operatortool.AnalyticsWindow, p6 bool) (map[reportstore.CompletionCostItem]reportstore.CompletionCostFact, error) {
	r0, r1 := reports.ReadPostgresReportCompletionCosts(p0, p1, p2, p3, p4, p5, p6)
	return r0, hubapi.FromFeatureError(r1)
}
func applyPostgresReportCompletionCosts(p0 *reports.HostedReportsReport, p1 []reportstore.OverviewFact, p2 map[reportstore.CompletionCostItem]reportstore.CompletionCostFact, p3 operatortool.AnalyticsWindow, p4 operatortool.AnalyticsWindow, p5 bool) {
	reports.ApplyPostgresReportCompletionCosts(p0, p1, p2, p3, p4, p5)
}

func analyticsPagingContext(p0 context.Context, p1 string) (context.Context, *analytics.Paging, error) {
	r0, r1, r2 := analytics.PagingContext(p0, p1)
	return r0, r1, hubapi.FromFeatureError(r2)
}

type diagnosticsCapacity = reports.DiagnosticsCapacity
type diagnosticsReport = reports.DiagnosticsReport

func reportsTrackingFingerprints(p0 []reports.NativeFailure) map[string]string {
	return reports.ReportsTrackingFingerprints(p0)
}
func projectTenantDiagnostics(p0 diagnosticstore.Snapshot, p1 operatortool.AnalyticsWindow) reports.DiagnosticsReport {
	return reports.ProjectTenantDiagnostics(p0, p1)
}

type reportClassTotal = reports.ReportClassTotal

func classifyFailure(p0 string) reports.ReportClass {
	return reports.ClassifyFailure(p0)
}
func applyPostgresReportQuality(p0 *reports.HostedReportsReport, p1 []reportstore.ProjectHistory, p2 []reportstore.LandingFact, p3 []reportstore.EscapeFact, p4 []reportstore.OverviewFact, p5 operatortool.AnalyticsWindow, p6 operatortool.AnalyticsWindow) {
	reports.ApplyPostgresReportQuality(p0, p1, p2, p3, p4, p5, p6)
}

const reportsAllProjects = reports.ReportsAllProjects
const reportsMaxFilterValues = reports.ReportsMaxFilterValues
const reportsFacetLimit = reports.ReportsFacetLimit
const reportsUnavailableName = reports.ReportsUnavailableName

type reportsFilter = reports.ReportsFilter

func reportsQueryValues(p0 url.Values, p1 string) []string {
	return reports.ReportsQueryValues(p0, p1)
}
func parseReportsFilter(p0 url.Values) (reports.ReportsFilter, error) {
	r0, r1 := reports.ParseReportsFilter(p0)
	return r0, hubapi.FromFeatureError(r1)
}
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
