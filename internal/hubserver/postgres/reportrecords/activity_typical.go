package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/activitystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func ListActivityTypicalRollups(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID, windowDays int) ([]activitystore.IssueTypicalRow, error) {
	if len(projects) == 0 {
		return []activitystore.IssueTypicalRow{}, nil
	}
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	if windowDays < 1 {
		return nil, errors.New("invalid activity typical rollup window")
	}
	ids := make([]string, len(projects))
	for i, project := range projects {
		if project == "" {
			return nil, errors.New("invalid activity typical rollup project")
		}
		ids[i] = string(project)
	}
	rows, err := tx.Queries.ListActivityTypicalRollups(ctx, pgquery.ListActivityTypicalRollupsParams{
		OrganizationID: tx.Organization,
		ProjectIds:     ids,
		WindowDays:     int32(windowDays),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]activitystore.IssueTypicalRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, activitystore.IssueTypicalRow{
			ProjectID:   row.ProjectID,
			LaneName:    row.LaneName,
			SampleCount: int(row.SampleCount),
			SecondsSum:  row.SecondsSum,
			P50Seconds:  row.P50Seconds,
			P90Seconds:  row.P90Seconds,
			Partial:     row.Partial,
			RefreshedAt: row.RefreshedAt.UTC(),
		})
	}
	return out, nil
}

func ReplaceActivityTypicalRollups(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, windowDays int, rows []activitystore.IssueTypicalRow, refreshedAt time.Time) error {
	if project == "" || windowDays < 1 {
		return errors.New("invalid activity typical rollup write")
	}
	if err := tx.Queries.DeleteActivityTypicalRollups(ctx, pgquery.DeleteActivityTypicalRollupsParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		WindowDays:     int32(windowDays),
	}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	at := refreshedAt.UTC()
	for _, row := range rows {
		if err := tx.Queries.InsertActivityTypicalRollup(ctx, pgquery.InsertActivityTypicalRollupParams{
			OrganizationID: tx.Organization,
			ProjectID:      project,
			WindowDays:     int32(windowDays),
			LaneName:       row.LaneName,
			SampleCount:    int32(row.SampleCount),
			SecondsSum:     row.SecondsSum,
			P50Seconds:     row.P50Seconds,
			P90Seconds:     row.P90Seconds,
			Partial:        row.Partial,
			RefreshedAt:    at,
		}); err != nil {
			return pgcore.MapError(ctx, err)
		}
	}
	return nil
}
