package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func RefreshReportShippedRollup(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, now time.Time) error {
	if project == "" {
		return errors.New("invalid report shipped rollup project")
	}
	refreshedAt := now.UTC()
	err := tx.Queries.UpsertReportShippedRollup(ctx, pgquery.UpsertReportShippedRollupParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		Cutoff1h:       refreshedAt.Add(-time.Hour),
		Cutoff4h:       refreshedAt.Add(-4 * time.Hour),
		Cutoff24h:      refreshedAt.Add(-24 * time.Hour),
		RefreshedAt:    refreshedAt,
	})
	return pgcore.MapError(ctx, err)
}

func ListReportShippedRollups(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID) ([]reportstore.ShippedRollup, error) {
	if len(projects) == 0 {
		return []reportstore.ShippedRollup{}, nil
	}
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	ids := make([]string, len(projects))
	for i, project := range projects {
		if project == "" {
			return nil, errors.New("invalid report shipped rollup project")
		}
		ids[i] = string(project)
	}
	rows, err := tx.Queries.ListReportShippedRollups(ctx, pgquery.ListReportShippedRollupsParams{
		OrganizationID: tx.Organization,
		ProjectIds:     ids,
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]reportstore.ShippedRollup, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportstore.ShippedRollup{
			ProjectID:   row.ProjectID,
			Shipped1h:   int(row.Shipped1h),
			Shipped4h:   int(row.Shipped4h),
			Shipped24h:  int(row.Shipped24h),
			RefreshedAt: row.RefreshedAt.UTC(),
		})
	}
	return out, nil
}

func ListActiveReportProjects(ctx context.Context, tx pgcore.Transaction, limit int) ([]tracker.ProjectID, error) {
	if limit < 1 || limit > MaxReportProjects {
		limit = MaxReportProjects
	}
	rows, err := tx.Queries.ListActiveReportProjects(ctx, pgquery.ListActiveReportProjectsParams{
		OrganizationID: tx.Organization,
		RowLimit:       int32(limit),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return rows, nil
}
