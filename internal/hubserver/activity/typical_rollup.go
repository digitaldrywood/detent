package activity

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/activitystore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func buildActivityIssueFromFact(
	fact activitystore.Issue,
	history []activitystore.Transition,
	states []tracker.NativeState,
	created bool,
	now time.Time,
) operatortool.ActivityIssue {
	slices.SortFunc(history, func(a, b activitystore.Transition) int { return cmp.Compare(a.Sequence, b.Sequence) })
	initial := fact.State
	if len(history) > 0 {
		initial = history[0].From
	}
	samples := []reportdata.ResidenceSample{{
		Sequence: 0,
		At:       fact.CreatedAt,
		Created:  fact.CreatedAt,
		Initial:  initial,
		State:    initial,
		Entered:  fact.CreatedAt,
		Partial:  fact.Partial || !created,
	}}
	if !created {
		samples[0].Sequence = -1
	}
	for _, transition := range history {
		samples = append(samples, reportdata.ResidenceSample{
			Sequence: transition.Sequence,
			At:       transition.At,
			State:    transition.To,
			Entered:  transition.At,
		})
	}
	issue := activityIssueResidence(operatortool.ActivityIssue{
		WorkItemID:     string(fact.WorkItemID),
		Number:         fact.Number,
		Title:          fact.Title,
		ProjectID:      string(fact.ProjectID),
		ProjectName:    fact.ProjectName,
		CurrentLane:    fact.State,
		Partial:        fact.Partial,
		ChangeID:       fact.ChangeID,
		PullRequestURL: fact.PublicationURL,
	}, states, samples, now)
	if issue.CurrentLane != fact.State {
		issue.CurrentLane = fact.State
		issue.Partial = true
	}
	return issue
}

func buildIssueTypicalFromRollups(rows []activitystore.IssueTypicalRow, partial bool) []operatortool.ActivityIssueTypical {
	byProject := map[tracker.ProjectID][]activitystore.IssueTypicalRow{}
	for _, row := range rows {
		byProject[row.ProjectID] = append(byProject[row.ProjectID], row)
	}
	out := make([]operatortool.ActivityIssueTypical, 0, len(byProject))
	for project, group := range byProject {
		var totalRow *activitystore.IssueTypicalRow
		lanes := map[string]operatortool.AnalyticsDuration{}
		for i := range group {
			row := &group[i]
			if row.LaneName == "" {
				totalRow = row
				continue
			}
			lanes[row.LaneName] = operatortool.AnalyticsDuration{
				Count:      row.SampleCount,
				Seconds:    row.SecondsSum,
				P50Seconds: row.P50Seconds,
				P90Seconds: row.P90Seconds,
			}
		}
		if totalRow == nil || totalRow.SampleCount == 0 {
			continue
		}
		out = append(out, operatortool.ActivityIssueTypical{
			ProjectID: string(project),
			Total: operatortool.AnalyticsDuration{
				Count:      totalRow.SampleCount,
				Seconds:    totalRow.SecondsSum,
				P50Seconds: totalRow.P50Seconds,
				P90Seconds: totalRow.P90Seconds,
			},
			Lanes:   lanes,
			Partial: totalRow.Partial || partial,
		})
	}
	slices.SortFunc(out, func(a, b operatortool.ActivityIssueTypical) int { return cmp.Compare(a.ProjectID, b.ProjectID) })
	return out
}

func RefreshProjectTypicalRollup(ctx context.Context, repo tenantstore.Repository, org tracker.OrganizationID, project tracker.ProjectID, now time.Time) error {
	if repo == nil || org == "" || project == "" {
		return nil
	}
	nowUTC := now.UTC()
	from := nowUTC.Add(-activitystore.TypicalWindowDays * 24 * time.Hour)
	var snapshot activitystore.Snapshot
	var hasReader bool
	if err := repo.ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
		activityReader, ok := reader.(activitystore.Reader)
		if !ok {
			return nil
		}
		hasReader = true
		var err error
		snapshot, err = activityReader.ActivitySnapshot(ctx, activitystore.Filter{
			Projects:     []tracker.ProjectID{project},
			From:         from,
			To:           nowUTC,
			Now:          nowUTC,
			Limit:        activitystore.IssuePopulationLimit,
			DisplayLimit: activitystore.IssuePopulationLimit,
			TypicalOnly:  true,
		})
		return err
	}); err != nil {
		return err
	}
	if !hasReader {
		return nil
	}
	transitions := map[int64][]activitystore.Transition{}
	for _, tr := range snapshot.Transitions {
		transitions[tr.IssueID] = append(transitions[tr.IssueID], tr)
	}
	totals := []float64{}
	laneValues := map[string][]float64{}
	partial := snapshot.Partial || snapshot.IssuesPartial
	for _, fact := range snapshot.Issues {
		issue := buildActivityIssueFromFact(fact, transitions[fact.ID], snapshot.States[fact.ProjectID], snapshot.Created[fact.ID], nowUTC)
		if issue.FinishedAt == nil || issue.FinishedAt.Before(from) || !issue.FinishedAt.Before(nowUTC) {
			continue
		}
		partial = partial || issue.Partial
		totals = append(totals, issue.TotalSeconds)
		for _, lane := range issue.Lanes {
			if lane.Entries > 0 {
				laneValues[lane.Name] = append(laneValues[lane.Name], lane.Seconds)
			}
		}
	}
	totalDur := reportdata.Duration(totals)
	rows := make([]activitystore.IssueTypicalRow, 0, 1+len(laneValues))
	rows = append(rows, activitystore.IssueTypicalRow{
		ProjectID:   project,
		LaneName:    "",
		SampleCount: totalDur.Count,
		SecondsSum:  totalDur.Seconds,
		P50Seconds:  totalDur.P50Seconds,
		P90Seconds:  totalDur.P90Seconds,
		Partial:     partial,
		RefreshedAt: nowUTC,
	})
	laneNames := make([]string, 0, len(laneValues))
	for name := range laneValues {
		laneNames = append(laneNames, name)
	}
	slices.Sort(laneNames)
	for _, name := range laneNames {
		dur := reportdata.Duration(laneValues[name])
		rows = append(rows, activitystore.IssueTypicalRow{
			ProjectID:   project,
			LaneName:    name,
			SampleCount: dur.Count,
			SecondsSum:  dur.Seconds,
			P50Seconds:  dur.P50Seconds,
			P90Seconds:  dur.P90Seconds,
			Partial:     partial,
			RefreshedAt: nowUTC,
		})
	}
	return repo.WriteTenant(ctx, org, corestore.Background, func(writer tenantstore.Writer) error {
		rollupWriter, ok := writer.(activitystore.TypicalRollupWriter)
		if !ok {
			return nil
		}
		return rollupWriter.ReplaceActivityTypicalRollups(ctx, project, activitystore.TypicalWindowDays, rows, nowUTC)
	})
}
