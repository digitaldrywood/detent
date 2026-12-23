package hostedreports

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerops"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

func (s *Service) HostedReportExport(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.deps.HostedCredential(ctx, c)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	params := c.QueryParams()
	if format := params.Get("format"); format != "" && format != "html" {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("format must be html"))
	}
	generatedAt := s.deps.Clock().UTC()
	var doc reports.ExportDocument
	if params.Get("scope") == "organization" {
		project := params.Get("project")
		if project != "" && project != reports.ReportsAllProjects {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Organization report scope requires all projects"))
		}
		projects, found, err := s.exportReadableProjects(ctx, credential, reports.ReportsAllProjects)
		if err != nil {
			return s.deps.UsageCredentialError(c, err)
		}
		if !found {
			return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
		}
		w, err := reportsWindow(params, generatedAt)
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		filter, err := parseReportsFilter(params)
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		compare := params.Get("compare")
		if compare != "" && compare != "prior" && compare != "off" {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("compare must be prior or off"))
		}
		selectedProjects := reports.ReportsQueryValues(params, "projects")
		if len(selectedProjects) > reports.ReportsMaxFilterValues {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Report project filter accepts at most 32 values"))
		}
		projects = reports.FilterProductivityProjects(projects, selectedProjects)
		if len(projects) == 0 {
			return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
		}
		report, err := s.ReadOrganizationProductivityPostgres(ctx, credential, projects, w, filter)
		if errors.Is(err, reportstore.ErrPopulationExceeded) {
			return s.deps.NativeAPIError(c, &hubapi.NativeError{Code: "report_population_too_large", Message: "Report population exceeds its bounded read limit; narrow the range or project", Status: http.StatusUnprocessableEntity, PublicMessage: true})
		}
		if err != nil {
			s.deps.Logger().WarnContext(ctx, "read PostgreSQL organization report export", "error", err)
			return s.deps.HostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
		}
		doc = exportDocumentFromOrganizationProductivity(report, generatedAt)
	} else {
		project := params.Get("project")
		if params.Get("scope") != "" || project == "" {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Project report scope requires a project"))
		}
		projects, found, err := s.exportReadableProjects(ctx, credential, project)
		if err != nil {
			return s.deps.UsageCredentialError(c, err)
		}
		if !found {
			return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
		}
		if project != reports.ReportsAllProjects {
			if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: projects[0]}); err != nil {
				return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
			}
		}
		w, err := reportsWindow(params, generatedAt)
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		filter, err := parseReportsFilter(params)
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		compare := params.Get("compare")
		if compare != "" && compare != "prior" && compare != "off" {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("compare must be prior or off"))
		}
		selectedProjects := reports.ReportsQueryValues(params, "projects")
		if len(selectedProjects) > reports.ReportsMaxFilterValues {
			return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Report project filter accepts at most 32 values"))
		}
		projects = reports.FilterProductivityProjects(projects, selectedProjects)
		if len(projects) == 0 {
			return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
		}
		report, err := s.ReadPostgresHostedReport(ctx, credential, projects, w, filter, compare != "off")
		if errors.Is(err, reportstore.ErrPopulationExceeded) {
			return s.deps.NativeAPIError(c, &hubapi.NativeError{Code: "report_population_too_large", Message: "Report population exceeds its bounded read limit; narrow the range or project", Status: http.StatusUnprocessableEntity, PublicMessage: true})
		}
		if err != nil {
			s.deps.Logger().WarnContext(ctx, "read PostgreSQL project report export", "error", err)
			return s.deps.HostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
		}
		doc = reports.ExportFromHostedReport(s.deps.HostedOrganizationID(), projects, report, w, generatedAt)
	}

	htmlText, _, _, err := reports.RenderOperationsExportHTML(doc)
	if err != nil {
		s.deps.Logger().WarnContext(ctx, "render operations report export", "error", err)
		return s.deps.HostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
	}
	header := c.Response().Header()
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": reports.ExportFilename}))
	header.Set("Content-Security-Policy", reports.ExportCSPHeader)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	return c.HTML(http.StatusOK, htmlText)
}

func (s *Service) exportReadableProjects(ctx context.Context, credential hubapi.APICredential, project string) ([]string, bool, error) {
	granted, err := s.deps.UsageReadableProjects(ctx, credential)
	if err != nil {
		return nil, false, err
	}
	if project != "" && project != reports.ReportsAllProjects {
		return []string{project}, slices.Contains(granted, project), nil
	}
	return granted, len(granted) > 0, nil
}

func (s *Service) ExportOperationsReportForAnalytics(ctx context.Context, credential hubapi.APICredential, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (operatortool.Result, error) {
	generatedAt := s.deps.Clock().UTC()
	projects, _, err := s.exportReadableProjects(ctx, credential, reports.ReportsAllProjects)
	if err != nil {
		s.deps.Logger().WarnContext(ctx, "resolve operations report export projects", "error", err)
		return operatortool.Result{}, runnerops.ErrOperatorUnavailable
	}
	if r.ProjectID != "" {
		projects = reports.FilterProductivityProjects(projects, []string{r.ProjectID})
	}
	projects = reports.FilterProductivityProjects(projects, r.Projects)
	if r.Scope == "organization" && r.Range != "" {
		w, err = reportsWindow(url.Values{"range": {r.Range}}, generatedAt)
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
	}
	filter := reports.ReportsFilter{Labels: r.Labels, Priorities: r.Priorities, Types: r.Types, FiledBy: r.FiledBy, Runners: r.Runners}
	var doc reports.ExportDocument
	if r.Scope == "organization" || r.ProjectID == "" {
		report, err := s.ReadOrganizationProductivityPostgres(ctx, credential, projects, w, filter)
		if err != nil {
			s.deps.Logger().WarnContext(ctx, "read organization productivity report export", "error", err)
			return operatortool.Result{}, runnerops.ErrOperatorUnavailable
		}
		doc = exportDocumentFromOrganizationProductivity(report, generatedAt)
		if r.Scope != "organization" {
			doc.Scope = "project"
		}
	} else {
		if len(projects) == 0 {
			doc = reports.ExportDocument{
				OrganizationID: s.deps.HostedOrganizationID(),
				Subject:        r.ProjectID,
				Scope:          "project",
				Window:         w,
				GeneratedAt:    generatedAt,
			}
		} else {
			report, err := s.ReadPostgresHostedReport(ctx, credential, projects, w, filter, false)
			if err != nil {
				s.deps.Logger().WarnContext(ctx, "read project report export", "error", err)
				return operatortool.Result{}, runnerops.ErrOperatorUnavailable
			}
			doc = reports.ExportFromHostedReport(s.deps.HostedOrganizationID(), projects, report, w, generatedAt)
		}
	}
	htmlText, partial, unavailable, err := reports.RenderOperationsExportHTML(doc)
	if err != nil {
		s.deps.Logger().WarnContext(ctx, "render operations report export", "error", err)
		return operatortool.Result{}, runnerops.ErrOperatorUnavailable
	}
	return runnerops.OperatorResult(reports.ExportResult{
		OrganizationID: s.deps.HostedOrganizationID(),
		Scope:          doc.Scope,
		Window:         w,
		GeneratedAt:    generatedAt,
		ContentType:    reports.ExportContentType,
		Filename:       reports.ExportFilename,
		Partial:        partial,
		Unavailable:    unavailable,
		HTML:           htmlText,
	})
}

func exportDocumentFromOrganizationProductivity(report PostgresOrganizationProductivity, generatedAt time.Time) reports.ExportDocument {
	projects := make([]reports.ExportProject, 0, len(report.Projects))
	for _, p := range report.Projects {
		projects = append(projects, reports.ExportProject{
			ProjectID:     p.ProjectID,
			Metrics:       productivityExportMetrics(p.Current),
			BlockedNights: slices.Clone(p.BlockedNights),
		})
	}
	return reports.ExportDocument{
		OrganizationID: report.OrganizationID,
		Subject:        report.OrganizationID,
		Scope:          "organization",
		Window:         report.Window,
		GeneratedAt:    generatedAt.UTC(),
		SummaryMetrics: productivityExportMetrics(report.Current),
		Projects:       projects,
		Unavailable:    slices.Clone(report.Unavailable),
	}
}

func productivityExportMetrics(m PostgresProductivityMetrics) []reports.ExportMetric {
	return []reports.ExportMetric{
		{Label: "Completed", Value: strconv.Itoa(m.Completed)},
		{Label: "Filed", Value: strconv.Itoa(m.Filed)},
		{Label: "Cancelled", Value: strconv.Itoa(m.Cancelled)},
		{Label: "Changes landed", Value: reports.FormatIntPtr(m.ChangesLanded)},
		{Label: "Cycle p50", Value: reports.FormatSecondsPtr(m.CycleP50)},
		{Label: "Rework rate", Value: reports.FormatPercentPtr(m.ReworkRate)},
		{Label: "Completion cost", Value: reports.FormatUSDPtr(m.CompletionCost)},
		{Label: "Cost per completed", Value: reports.FormatUSDPtr(m.CostPerCompleted)},
	}
}
