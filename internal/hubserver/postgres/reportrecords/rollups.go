package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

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

func ListActiveReportProjectMeta(ctx context.Context, tx pgcore.Transaction, limit int) ([]reportstore.ReportProjectMeta, error) {
	if limit < 1 || limit > MaxReportProjects {
		limit = MaxReportProjects
	}
	rows, err := tx.Queries.ListActiveReportProjectMeta(ctx, pgquery.ListActiveReportProjectMetaParams{
		OrganizationID: tx.Organization,
		RowLimit:       int32(limit),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]reportstore.ReportProjectMeta, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportstore.ReportProjectMeta{
			ProjectID: row.ID,
			CreatedAt: row.CreatedAt.UTC(),
		})
	}
	return out, nil
}

func ListReportRollupCoverage(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID) ([]reportstore.RollupCoverage, error) {
	if len(projects) == 0 {
		return []reportstore.RollupCoverage{}, nil
	}
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = string(p)
	}
	rows, err := tx.Queries.ListReportRollupCoverage(ctx, pgquery.ListReportRollupCoverageParams{
		OrganizationID: tx.Organization,
		ProjectIds:     ids,
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]reportstore.RollupCoverage, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportstore.RollupCoverage{
			ProjectID:   row.ProjectID,
			CoveredFrom: row.CoveredFrom.UTC(),
			CoveredTo:   row.CoveredTo.UTC(),
			RefreshedAt: row.RefreshedAt.UTC(),
		})
	}
	return out, nil
}

func ReplaceReportHourlyRollups(ctx context.Context, tx pgcore.Transaction, project tracker.ProjectID, rangeFrom, rangeTo time.Time, rollups []reportstore.HourlyRollup, actors []reportstore.HourlyActor, coveredFrom, coveredTo, refreshedAt time.Time) (bool, error) {
	if project == "" || !rangeFrom.Before(rangeTo) {
		return false, errors.New("invalid report hourly rollup write")
	}
	_, err := tx.Queries.LockReportRollupCoverage(ctx, pgquery.LockReportRollupCoverageParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, pgcore.MapError(ctx, err)
	}
	if err := tx.Queries.DeleteReportHourlyRollupsRange(ctx, pgquery.DeleteReportHourlyRollupsRangeParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		RangeFrom:      rangeFrom.UTC(),
		RangeTo:        rangeTo.UTC(),
	}); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	for _, r := range rollups {
		if err := tx.Queries.InsertReportHourlyRollup(ctx, pgquery.InsertReportHourlyRollupParams{
			OrganizationID:         tx.Organization,
			ProjectID:              project,
			BucketStart:            r.BucketStart.UTC(),
			FiledCount:             int32(r.FiledCount),
			FiledPeople:            int32(r.FiledPeople),
			FiledAgents:            int32(r.FiledAgents),
			FiledAutomation:        int32(r.FiledAutomation),
			FiledUnknown:           int32(r.FiledUnknown),
			CompletedCount:         int32(r.CompletedCount),
			CancelledCount:         int32(r.CancelledCount),
			ChangesLanded:          int32(r.ChangesLanded),
			WorkedCount:            int32(r.WorkedCount),
			ReworkedCount:          int32(r.ReworkedCount),
			FailedAttempts:         int32(r.FailedAttempts),
			FailedInfra:            int32(r.FailedInfra),
			FailedIssue:            int32(r.FailedIssue),
			Tokens:                 r.Tokens,
			InputTokens:            r.InputTokens,
			CachedTokens:           r.CachedTokens,
			CostMicros:             r.CostMicros,
			UsageComplete:          r.UsageComplete,
			CompletionCostMicros:   r.CompletionCostMicros,
			CompletionCostComplete: r.CompletionCostComplete,
			CycleSecondsSum:        r.CycleSecondsSum,
			CycleSecondsCount:      int32(r.CycleSecondsCount),
			CycleB0:                int32(r.CycleHistogram[0]),
			CycleB1:                int32(r.CycleHistogram[1]),
			CycleB2:                int32(r.CycleHistogram[2]),
			CycleB3:                int32(r.CycleHistogram[3]),
			CycleB4:                int32(r.CycleHistogram[4]),
			CycleB5:                int32(r.CycleHistogram[5]),
			CycleB6:                int32(r.CycleHistogram[6]),
			CycleB7:                int32(r.CycleHistogram[7]),
			CycleB8:                int32(r.CycleHistogram[8]),
			CycleB9:                int32(r.CycleHistogram[9]),
			CycleB10:               int32(r.CycleHistogram[10]),
			CycleB11:               int32(r.CycleHistogram[11]),
			CycleB12:               int32(r.CycleHistogram[12]),
			CycleB13:               int32(r.CycleHistogram[13]),
			CycleB14:               int32(r.CycleHistogram[14]),
			CycleB15:               int32(r.CycleHistogram[15]),
			RefreshedAt:            refreshedAt.UTC(),
		}); err != nil {
			return false, pgcore.MapError(ctx, err)
		}
	}
	if err := tx.Queries.DeleteReportHourlyActorsRange(ctx, pgquery.DeleteReportHourlyActorsRangeParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		RangeFrom:      rangeFrom.UTC(),
		RangeTo:        rangeTo.UTC(),
	}); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	for _, a := range actors {
		if err := tx.Queries.InsertReportHourlyActor(ctx, pgquery.InsertReportHourlyActorParams{
			OrganizationID: tx.Organization,
			ProjectID:      project,
			BucketStart:    a.BucketStart.UTC(),
			ActorKind:      a.ActorKind,
			ActorID:        a.ActorID,
			ActorName:      a.ActorName,
			CompletedCount: int32(a.CompletedCount),
		}); err != nil {
			return false, pgcore.MapError(ctx, err)
		}
	}
	if err := tx.Queries.UpsertReportRollupCoverage(ctx, pgquery.UpsertReportRollupCoverageParams{
		OrganizationID: tx.Organization,
		ProjectID:      project,
		CoveredFrom:    coveredFrom.UTC(),
		CoveredTo:      coveredTo.UTC(),
		RefreshedAt:    refreshedAt.UTC(),
	}); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	return true, nil
}

func QueryReportRollups(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID, from, to, origin time.Time, bucket time.Duration) ([]reportstore.HourlyRollup, error) {
	if len(projects) == 0 || !from.Before(to) {
		return []reportstore.HourlyRollup{}, nil
	}
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	if bucket <= 0 {
		bucket = time.Hour
	}
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = string(p)
	}
	rows, err := tx.Queries.QueryReportWindowRollups(ctx, pgquery.QueryReportWindowRollupsParams{
		OrganizationID: tx.Organization,
		ProjectIds:     ids,
		RangeFrom:      from.UTC(),
		RangeTo:        to.UTC(),
		OriginAt:       origin.UTC(),
		BucketSeconds:  bucket.Seconds(),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]reportstore.HourlyRollup, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportstore.HourlyRollup{
			ProjectID:              row.ProjectID,
			BucketStart:            row.BucketStart.UTC(),
			FiledCount:             int(row.FiledCount),
			FiledPeople:            int(row.FiledPeople),
			FiledAgents:            int(row.FiledAgents),
			FiledAutomation:        int(row.FiledAutomation),
			FiledUnknown:           int(row.FiledUnknown),
			CompletedCount:         int(row.CompletedCount),
			CancelledCount:         int(row.CancelledCount),
			ChangesLanded:          int(row.ChangesLanded),
			WorkedCount:            int(row.WorkedCount),
			ReworkedCount:          int(row.ReworkedCount),
			FailedAttempts:         int(row.FailedAttempts),
			FailedInfra:            int(row.FailedInfra),
			FailedIssue:            int(row.FailedIssue),
			Tokens:                 row.Tokens,
			InputTokens:            row.InputTokens,
			CachedTokens:           row.CachedTokens,
			CostMicros:             row.CostMicros,
			UsageComplete:          row.UsageComplete,
			CompletionCostMicros:   row.CompletionCostMicros,
			CompletionCostComplete: row.CompletionCostComplete,
			CycleSecondsSum:        row.CycleSecondsSum,
			CycleSecondsCount:      int(row.CycleSecondsCount),
			CycleHistogram: [reportstore.CycleHistogramBuckets]int{
				int(row.CycleB0), int(row.CycleB1), int(row.CycleB2), int(row.CycleB3),
				int(row.CycleB4), int(row.CycleB5), int(row.CycleB6), int(row.CycleB7),
				int(row.CycleB8), int(row.CycleB9), int(row.CycleB10), int(row.CycleB11),
				int(row.CycleB12), int(row.CycleB13), int(row.CycleB14), int(row.CycleB15),
			},
		})
	}
	return out, nil
}

func QueryReportActorsSummary(ctx context.Context, tx pgcore.Transaction, projects []tracker.ProjectID, from, split, to time.Time) ([]reportstore.ActorSummary, error) {
	if len(projects) == 0 || !from.Before(to) {
		return []reportstore.ActorSummary{}, nil
	}
	if len(projects) > MaxReportProjects {
		return nil, reportstore.ErrPopulationExceeded
	}
	ids := make([]string, len(projects))
	for i, p := range projects {
		ids[i] = string(p)
	}
	rows, err := tx.Queries.QueryReportHourlyActorsSummary(ctx, pgquery.QueryReportHourlyActorsSummaryParams{
		OrganizationID: tx.Organization,
		ProjectIds:     ids,
		RangeFrom:      from.UTC(),
		RangeTo:        to.UTC(),
		SplitAt:        split.UTC(),
	})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]reportstore.ActorSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, reportstore.ActorSummary{
			ActorKind:     row.ActorKind,
			ActorID:       row.ActorID,
			ActorName:     row.ActorName,
			CurrentCount:  int(row.CurrentCount),
			PreviousCount: int(row.PreviousCount),
		})
	}
	return out, nil
}
