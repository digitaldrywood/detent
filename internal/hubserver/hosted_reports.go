package hubserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const reportRollupMaxActive = 200

type reportShippedProject struct {
	ProjectID   string     `json:"project_id"`
	Shipped1h   int        `json:"shipped_1h"`
	Shipped4h   int        `json:"shipped_4h"`
	Shipped24h  int        `json:"shipped_24h"`
	RefreshedAt *time.Time `json:"refreshed_at,omitempty"`
}

type reportShippedTotals struct {
	Shipped1h  int `json:"shipped_1h"`
	Shipped4h  int `json:"shipped_4h"`
	Shipped24h int `json:"shipped_24h"`
}

type reportShippedResponse struct {
	OrganizationID string                 `json:"organization_id"`
	Projects       []reportShippedProject `json:"projects"`
	Totals         reportShippedTotals    `json:"totals"`
	RefreshedAt    *time.Time             `json:"refreshed_at"`
}

func (s *Service) reportsReadableProjects(ctx context.Context, credential hubapi.APICredential, project string) ([]string, bool, error) {
	granted, err := s.usageReadableProjects(ctx, credential)
	if err != nil {
		return nil, false, err
	}
	if project != reportsAllProjects {
		return []string{project}, slices.Contains(granted, project), nil
	}
	readable := slices.DeleteFunc(granted, func(id string) bool {
		_, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: id})
		return err != nil
	})
	return readable, len(readable) > 0, nil
}

func (s *Service) hostedReports(c echo.Context) error {
	return s.hostedReportsPostgres(c)
}

func (s *Service) hostedReportOptions(c echo.Context) error {
	return s.hostedReportOptionsPostgres(c)
}

func (s *Service) hostedReportShipped(c echo.Context) error {
	return s.hostedReportShippedPostgres(c)
}

func (s *Service) readProjectReport(ctx context.Context, credential hubapi.APICredential, project string, w operatortool.AnalyticsWindow, filter reportsFilter) (hostedReportsReport, bool, error) {
	if s.config.TenantRepository == nil {
		return hostedReportsReport{}, false, errors.New("PostgreSQL report reader is unavailable")
	}
	projects, err := s.analyticsReadableProjects(ctx, credential, operatortool.AnalyticsRequest{ProjectID: project})
	if err != nil || len(projects) != 1 {
		return hostedReportsReport{}, false, err
	}
	report, err := s.readPostgresHostedReport(ctx, credential, projects, w, filter, true)
	return report, err == nil, err
}

func (s *Service) hostedReportShippedPostgres(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.hostedCredential(ctx, c)
	if err != nil {
		return s.usageCredentialError(c, err)
	}
	projects, found, err := s.reportsReadableProjects(ctx, credential, reportsAllProjects)
	if err != nil {
		return s.usageCredentialError(c, err)
	}
	if !found {
		return s.nativeAPIError(c, hubapi.NativeNotFound())
	}
	selected := reportsQueryValues(c.QueryParams(), "projects")
	if len(selected) > reportsMaxFilterValues {
		return s.nativeAPIError(c, hubapi.NativePublicInvalid("Report project filter accepts at most 32 values"))
	}
	projects = filterProductivityProjects(projects, selected)
	resp, err := s.readReportShippedPostgres(ctx, tracker.OrganizationID(s.config.Hosted.OrganizationID), projects)
	if err != nil {
		s.config.Logger.Warn("read PostgreSQL shipped report", "error", err)
		return s.hostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) readReportShippedPostgres(ctx context.Context, org tracker.OrganizationID, projects []string) (reportShippedResponse, error) {
	out := reportShippedResponse{
		OrganizationID: string(org),
		Projects:       make([]reportShippedProject, 0, len(projects)),
	}
	if len(projects) == 0 {
		return out, nil
	}
	ids := projectIDs(projects)
	var rows []reportstore.ShippedRollup
	err := s.config.TenantRepository.ReadTenant(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
		rollupReader, ok := reader.(reportstore.RollupReader)
		if !ok {
			return errors.New("PostgreSQL report rollup reader is unavailable")
		}
		var err error
		rows, err = rollupReader.ListReportShippedRollups(ctx, ids)
		return err
	})
	if err != nil {
		return out, err
	}
	byProject := make(map[string]reportstore.ShippedRollup, len(rows))
	for _, row := range rows {
		byProject[string(row.ProjectID)] = row
	}
	var latest *time.Time
	for _, project := range projects {
		item := reportShippedProject{ProjectID: project}
		if row, ok := byProject[project]; ok {
			item.Shipped1h = row.Shipped1h
			item.Shipped4h = row.Shipped4h
			item.Shipped24h = row.Shipped24h
			at := row.RefreshedAt.UTC()
			item.RefreshedAt = &at
			if latest == nil || at.After(*latest) {
				latest = &at
			}
			out.Totals.Shipped1h += row.Shipped1h
			out.Totals.Shipped4h += row.Shipped4h
			out.Totals.Shipped24h += row.Shipped24h
		}
		out.Projects = append(out.Projects, item)
	}
	out.RefreshedAt = latest
	return out, nil
}

func (s *Service) RefreshReportShippedForTenant(ctx context.Context, org tracker.OrganizationID, now time.Time) (int, error) {
	var projects []tracker.ProjectID
	err := s.config.TenantRepository.ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
		rollupReader, ok := reader.(reportstore.RollupReader)
		if !ok {
			return nil
		}
		var err error
		projects, err = rollupReader.ListActiveReportProjects(ctx, reportRollupMaxActive)
		return err
	})
	if err != nil {
		return 0, err
	}
	refreshed := 0
	for _, project := range projects {
		if err := s.config.TenantRepository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
			writer, ok := w.(reportstore.RollupWriter)
			if !ok {
				return nil
			}
			return writer.RefreshReportShippedRollup(ctx, project, now)
		}); err != nil {
			return refreshed, err
		}
		refreshed++
	}
	return refreshed, nil
}

func (s *Service) ReportRollupMaintenanceFeature() hubmaintenance.Feature {
	type cursor struct {
		mu         sync.Mutex
		generation int64
		step       int
	}
	var mu sync.Mutex
	cursors := map[string]*cursor{}
	return hubmaintenance.Feature{
		Name:  "report-shipped-rollups",
		Bytes: 4 << 20,
		Step: func(ctx context.Context, selected hubmaintenance.Tenant, _ hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
			if err := hubmaintenance.RequireTenant(ctx, selected); err != nil {
				return hubmaintenance.Outcome{}, err
			}
			if s.config.TenantRepository == nil || s.config.Hosted == nil {
				return hubmaintenance.Outcome{Items: 1}, nil
			}
			mu.Lock()
			cur := cursors[selected.Organization]
			if cur == nil {
				cur = new(cursor)
				cursors[selected.Organization] = cur
			}
			mu.Unlock()
			cur.mu.Lock()
			defer cur.mu.Unlock()
			if cur.generation != selected.Generation {
				cur.generation = selected.Generation
				cur.step = 0
			}
			org := tracker.OrganizationID(selected.Organization)
			now := s.config.Clock().UTC()
			var projects []tracker.ProjectID
			err := s.config.TenantRepository.ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
				rollupReader, ok := reader.(reportstore.RollupReader)
				if !ok {
					return nil
				}
				var err error
				projects, err = rollupReader.ListActiveReportProjects(ctx, reportRollupMaxActive)
				return err
			})
			if err != nil || len(projects) == 0 {
				return hubmaintenance.Outcome{Items: 1}, err
			}
			target := projects[cur.step%len(projects)]
			if err := s.config.TenantRepository.WriteTenant(ctx, org, corestore.Background, func(writer tenantstore.Writer) error {
				rollupWriter, ok := writer.(reportstore.RollupWriter)
				if !ok {
					return nil
				}
				return rollupWriter.RefreshReportShippedRollup(ctx, target, now)
			}); err != nil {
				return hubmaintenance.Outcome{Items: 1}, err
			}
			cur.step++
			return hubmaintenance.Outcome{Progress: true, Items: 1}, nil
		},
	}
}
