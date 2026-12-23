package hostedreports

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReadReportsFacets(ctx context.Context, projects []string, w operatortool.AnalyticsWindow) (reports.ReportsFacets, error) {
	return reports.ReadFacets(ctx, s.deps.Repository(), tracker.OrganizationID(s.deps.AppOrganizationID()), projectIDs(projects), w)
}
