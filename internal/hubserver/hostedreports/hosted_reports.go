package hostedreports

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/activity"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	reportRollupMaxActive    = 200
	ReportRollupHorizonDays  = 180
	reportRollupSliceHours   = 24
	reportRollupTrailingHrs  = 2
	reportRollupBucketMicros = 1_000_000.0
)

func reportFilterEmpty(filter reports.ReportsFilter) bool {
	return len(filter.Labels) == 0 &&
		len(filter.Priorities) == 0 &&
		len(filter.Types) == 0 &&
		len(filter.FiledBy) == 0 &&
		len(filter.Runners) == 0 &&
		len(filter.Models) == 0 &&
		len(filter.Stages) == 0
}

type ReportShippedProject struct {
	ProjectID   string     `json:"project_id"`
	Shipped1h   int        `json:"shipped_1h"`
	Shipped4h   int        `json:"shipped_4h"`
	Shipped24h  int        `json:"shipped_24h"`
	RefreshedAt *time.Time `json:"refreshed_at,omitempty"`
}

type ReportShippedTotals struct {
	Shipped1h  int `json:"shipped_1h"`
	Shipped4h  int `json:"shipped_4h"`
	Shipped24h int `json:"shipped_24h"`
}

type ReportShippedResponse struct {
	OrganizationID string                 `json:"organization_id"`
	Projects       []ReportShippedProject `json:"projects"`
	Totals         ReportShippedTotals    `json:"totals"`
	RefreshedAt    *time.Time             `json:"refreshed_at"`
}

func (s *Service) ReportsReadableProjects(ctx context.Context, credential hubapi.APICredential, project string) ([]string, bool, error) {
	granted, err := s.deps.UsageReadableProjects(ctx, credential)
	if err != nil {
		return nil, false, err
	}
	if project != reports.ReportsAllProjects {
		return []string{project}, slices.Contains(granted, project), nil
	}
	readable := slices.DeleteFunc(granted, func(id string) bool {
		_, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: id})
		return err != nil
	})
	return readable, len(readable) > 0, nil
}

func (s *Service) HostedReports(c echo.Context) error {
	return s.hostedReportsPostgres(c)
}

func (s *Service) HostedReportOptions(c echo.Context) error {
	return s.hostedReportOptionsPostgres(c)
}

func (s *Service) HostedReportShipped(c echo.Context) error {
	return s.hostedReportShippedPostgres(c)
}

func (s *Service) ReadProjectReport(ctx context.Context, credential hubapi.APICredential, project string, w operatortool.AnalyticsWindow, filter reports.ReportsFilter) (reports.HostedReportsReport, bool, error) {
	if s.deps.Repository() == nil {
		return reports.HostedReportsReport{}, false, errors.New("PostgreSQL report reader is unavailable")
	}
	projects, err := s.deps.AnalyticsReadableProjects(ctx, credential, operatortool.AnalyticsRequest{ProjectID: project})
	if err != nil || len(projects) != 1 {
		return reports.HostedReportsReport{}, false, err
	}
	report, err := s.ReadPostgresHostedReport(ctx, credential, projects, w, filter, true)
	return report, err == nil, err
}

func (s *Service) hostedReportShippedPostgres(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.deps.HostedCredential(ctx, c)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	projects, found, err := s.ReportsReadableProjects(ctx, credential, reports.ReportsAllProjects)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	if !found {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	selected := reports.ReportsQueryValues(c.QueryParams(), "projects")
	if len(selected) > reports.ReportsMaxFilterValues {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Report project filter accepts at most 32 values"))
	}
	projects = reports.FilterProductivityProjects(projects, selected)
	resp, err := s.ReadReportShippedPostgres(ctx, tracker.OrganizationID(s.deps.HostedOrganizationID()), projects)
	if err != nil {
		s.deps.Logger().Warn("read PostgreSQL shipped report", "error", err)
		return s.deps.HostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) ReadReportShippedPostgres(ctx context.Context, org tracker.OrganizationID, projects []string) (ReportShippedResponse, error) {
	out := ReportShippedResponse{
		OrganizationID: string(org),
		Projects:       make([]ReportShippedProject, 0, len(projects)),
	}
	if len(projects) == 0 {
		return out, nil
	}
	ids := projectIDs(projects)
	var rows []reportstore.ShippedRollup
	err := s.deps.Repository().ReadTenant(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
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
		item := ReportShippedProject{ProjectID: project}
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
	err := s.deps.Repository().ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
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
		if err := s.deps.Repository().WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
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
			if s.deps.Repository() == nil || s.deps.HostedOrganizationID() == "" {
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
				cur.generation, cur.step = selected.Generation, 0
			}
			org, now := tracker.OrganizationID(selected.Organization), time.Now().UTC()
			if s.deps.Clock != nil {
				now = s.deps.Clock().UTC()
			}
			var projects []reportstore.ReportProjectMeta
			err := s.deps.Repository().ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
				if rollupReader, ok := reader.(reportstore.RollupReader); ok {
					var err error
					projects, err = rollupReader.ListActiveReportProjectMeta(ctx, reportRollupMaxActive)
					return err
				}
				return nil
			})
			if err != nil || len(projects) == 0 {
				return hubmaintenance.Outcome{Items: 1}, err
			}
			target := projects[cur.step%len(projects)]
			if err := s.deps.Repository().WriteTenant(ctx, org, corestore.Background, func(writer tenantstore.Writer) error {
				if rollupWriter, ok := writer.(reportstore.RollupWriter); ok {
					return rollupWriter.RefreshReportShippedRollup(ctx, target.ProjectID, now)
				}
				return nil
			}); err != nil {
				return hubmaintenance.Outcome{Items: 1}, err
			}
			if err := s.RefreshReportHourlyRollupsSlice(ctx, org, target.ProjectID, target.CreatedAt, now); err != nil {
				s.deps.Logger().WarnContext(ctx, "refresh report hourly rollups", "project_id", target.ProjectID, "error", err)
			}
			if err := activity.RefreshProjectTypicalRollup(ctx, s.deps.Repository(), org, target.ProjectID, now); err != nil {
				s.deps.Logger().WarnContext(ctx, "refresh activity typical rollups", "project_id", target.ProjectID, "error", err)
			}
			cur.step++
			return hubmaintenance.Outcome{Progress: true, Items: 1}, nil
		},
	}
}

func (s *Service) RefreshReportHourlyRollupsSlice(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID, projectCreatedAt, now time.Time) error {
	nowUTC := now.UTC()
	horizonTo := nowUTC.Truncate(time.Hour).Add(time.Hour)
	horizonFrom := horizonTo.Add(-ReportRollupHorizonDays * 24 * time.Hour)
	projectFloor := projectCreatedAt.UTC().Truncate(time.Hour)
	var existing *reportstore.RollupCoverage
	if err := s.deps.Repository().ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
		rollupReader, ok := reader.(reportstore.RollupReader)
		if !ok {
			return nil
		}
		rows, err := rollupReader.ListReportRollupCoverage(ctx, []tracker.ProjectID{project})
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			row := rows[0]
			existing = &row
		}
		return nil
	}); err != nil {
		return err
	}
	var sliceFrom, sliceTo time.Time
	effectiveFloor := horizonFrom
	if projectFloor.After(effectiveFloor) {
		effectiveFloor = projectFloor
	}
	if effectiveFloor.After(horizonTo.Add(-time.Hour)) {
		effectiveFloor = horizonTo.Add(-time.Hour)
	}
	sliceDuration := reportRollupSliceHours * time.Hour
	switch {
	case existing == nil:
		sliceTo = horizonTo
		sliceFrom = sliceTo.Add(-sliceDuration)
		if sliceFrom.Before(effectiveFloor) {
			sliceFrom = effectiveFloor
		}
	case existing.CoveredTo.Before(horizonTo):
		sliceFrom = existing.CoveredTo.Add(-reportRollupTrailingHrs * time.Hour)
		if sliceFrom.Before(effectiveFloor) {
			sliceFrom = effectiveFloor
		}
		sliceTo = existing.CoveredTo.Add(sliceDuration)
		if sliceTo.After(horizonTo) {
			sliceTo = horizonTo
		}
	case existing.CoveredFrom.After(horizonFrom):
		sliceTo = existing.CoveredFrom
		sliceFrom = sliceTo.Add(-sliceDuration)
		if sliceFrom.Before(effectiveFloor) {
			sliceFrom = effectiveFloor
		}
		if !sliceFrom.Before(sliceTo) {
			return s.deps.Repository().WriteTenant(ctx, org, corestore.Background, func(writer tenantstore.Writer) error {
				rollupWriter, ok := writer.(reportstore.RollupWriter)
				if !ok {
					return nil
				}
				_, err := rollupWriter.ReplaceReportHourlyRollups(ctx, project, sliceTo.Add(-time.Hour), sliceTo, nil, nil, horizonFrom, existing.CoveredTo, nowUTC)
				return err
			})
		}
	default:
		sliceTo = horizonTo
		sliceFrom = sliceTo.Add(-reportRollupTrailingHrs * time.Hour)
		if sliceFrom.Before(effectiveFloor) {
			sliceFrom = effectiveFloor
		}
	}
	coveredFrom := sliceFrom
	if !coveredFrom.After(effectiveFloor) {
		coveredFrom = horizonFrom
	}
	coveredTo := sliceTo
	return s.computeAndStoreReportHourlyRollups(ctx, org, project, sliceFrom, sliceTo, coveredFrom, coveredTo, nowUTC)
}

func (s *Service) computeAndStoreReportHourlyRollups(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID, from, to, coveredFrom, coveredTo, now time.Time) error {
	ids := []tracker.ProjectID{project}
	query := reportstore.OverviewQuery{Projects: ids, From: from, Split: from, To: to, Limit: 5000}
	var facts []reportstore.OverviewFact
	var hasHistory bool
	var history []reportstore.ProjectHistory
	var landings []reportstore.LandingFact
	var attempts []reportstore.AttemptFact
	var usage []reportstore.UsageFact
	var usageComplete bool
	var completionCosts map[reportstore.CompletionCostItem]reportstore.CompletionCostFact
	err := s.deps.Repository().ReadTenant(ctx, org, corestore.Background, func(reader tenantstore.Reader) error {
		store, ok := reader.(reportstore.Reader)
		if !ok {
			return errors.New("PostgreSQL report reader is unavailable")
		}
		var err error
		facts, err = store.ReadOverviewFacts(ctx, query)
		if err != nil {
			return err
		}
		if historyReader, ok := reader.(reportstore.HistoryReader); ok {
			hasHistory = true
			historyQuery := query
			historyQuery.TransitionsOnly = true
			historyQuery.ToState = "Rework"
			history, err = historyReader.ReadHistory(ctx, historyQuery)
			if err != nil {
				return err
			}
		}
		if landingReader, ok := reader.(reportstore.LandingReader); ok {
			landings, err = landingReader.ReadLandingFacts(ctx, query)
			if err != nil {
				return err
			}
		}
		if attemptReader, ok := reader.(reportstore.AttemptReader); ok {
			attempts, err = attemptReader.ReadAttemptFacts(ctx, reportstore.AttemptQuery{Projects: ids, From: from, To: to, Limit: 50000})
			if err != nil {
				return err
			}
			query.AttemptIDs = make([]string, len(attempts))
			for i, a := range attempts {
				query.AttemptIDs[i] = a.AttemptID
			}
			query.AttemptIDsKnown = true
		}
		if usageReader, ok := reader.(reportstore.UsageReader); ok {
			uq := query
			uq.Limit = 100000
			usage, err = usageReader.ReadReportUsage(ctx, uq)
			if err != nil {
				return err
			}
			if covReader, ok := reader.(reportstore.UsageCoverageReader); ok {
				usageComplete, err = covReader.ReadReportUsageCoverage(ctx, uq)
				if err != nil {
					return err
				}
			}
		}
		w := operatortool.AnalyticsWindow{From: from, To: to, Bucket: time.Hour}
		prior := operatortool.AnalyticsWindow{From: from, To: from, Bucket: time.Hour}
		completionCosts, err = readPostgresReportCompletionCosts(ctx, reader, query, facts, w, prior, false)
		return err
	})
	if err != nil {
		return err
	}
	reworkedBefore := map[tracker.NativeWorkItemID]time.Time{}
	for _, ph := range history {
		for _, issue := range ph.Issues {
			for _, ev := range issue.Events {
				if ev.Type == "workflow.transitioned" && ev.ToState == "Rework" && ev.Class.Kind != "infrastructure" {
					if prev, ok := reworkedBefore[issue.WorkItemID]; !ok || ev.At.Before(prev) {
						reworkedBefore[issue.WorkItemID] = ev.At
					}
				}
			}
		}
	}
	byHour := map[time.Time]*reportstore.HourlyRollup{}
	getBucket := func(at time.Time) *reportstore.HourlyRollup {
		hour := at.UTC().Truncate(time.Hour)
		b := byHour[hour]
		if b == nil {
			b = &reportstore.HourlyRollup{ProjectID: project, BucketStart: hour, UsageComplete: usageComplete, CompletionCostComplete: true}
			byHour[hour] = b
		}
		return b
	}
	for _, landing := range landings {
		if !landing.At.Before(from) && landing.At.Before(to) {
			getBucket(landing.At).ChangesLanded++
		}
	}
	type actorKey struct {
		hour time.Time
		kind string
		id   string
	}
	actorsMap := map[actorKey]*reportstore.HourlyActor{}
	for _, fact := range facts {
		if !fact.CreatedAt.Before(from) && fact.CreatedAt.Before(to) {
			b := getBucket(fact.CreatedAt)
			b.FiledCount++
			switch fact.FilerKind {
			case "people":
				b.FiledPeople++
			case "agents":
				b.FiledAgents++
			case "automation":
				b.FiledAutomation++
			default:
				b.FiledUnknown++
			}
		}
		if fact.CompletedAt != nil && !fact.CompletedAt.Before(from) && fact.CompletedAt.Before(to) {
			b := getBucket(*fact.CompletedAt)
			switch fact.CompletedState {
			case "Done":
				b.CompletedCount++
				b.WorkedCount++
				if firstRework, ok := reworkedBefore[fact.WorkItemID]; ok && !firstRework.After(*fact.CompletedAt) {
					b.ReworkedCount++
				} else if !hasHistory && fact.Reworked {
					b.ReworkedCount++
				}
				if fact.CycleSeconds != nil && *fact.CycleSeconds >= 0 {
					b.CycleSecondsSum += *fact.CycleSeconds
					b.CycleSecondsCount++
					b.CycleHistogram[reportstore.CycleHistogramIndex(*fact.CycleSeconds)]++
				}
				if cc, ok := completionCosts[reportstore.CompletionCostItem{ProjectID: fact.ProjectID, WorkItemID: fact.WorkItemID}]; ok && cc.Complete {
					b.CompletionCostMicros += int64(math.Round(cc.Cost * reportRollupBucketMicros))
				} else {
					b.CompletionCostComplete = false
				}
				kind := fact.CompletedKind
				if kind != "runner" && kind != "people" {
					kind = "unknown"
				}
				ak := actorKey{hour: b.BucketStart, kind: kind, id: fact.CompletedID}
				entry := actorsMap[ak]
				if entry == nil {
					entry = &reportstore.HourlyActor{ProjectID: project, BucketStart: b.BucketStart, ActorKind: kind, ActorID: fact.CompletedID, ActorName: fact.CompletedName}
					actorsMap[ak] = entry
				} else if fact.CompletedName != "" {
					entry.ActorName = fact.CompletedName
				}
				entry.CompletedCount++
			case "Cancelled":
				b.CancelledCount++
			}
		}
	}
	for _, attempt := range attempts {
		if attempt.Failed && !attempt.OutcomeAt.Before(from) && attempt.OutcomeAt.Before(to) {
			b := getBucket(attempt.OutcomeAt)
			b.FailedAttempts++
			if attempt.FailureKind == "infrastructure" {
				b.FailedInfra++
			} else {
				b.FailedIssue++
			}
		}
	}
	if usageComplete {
		for _, u := range usage {
			if !u.Period.Before(from) && u.Period.Before(to) {
				b := getBucket(u.Period)
				b.InputTokens += u.Input
				b.CachedTokens += u.CachedInput
				b.Tokens += u.Input + u.Output
				b.CostMicros += int64(math.Round(u.Cost * reportRollupBucketMicros))
			}
		}
	}
	rollups := make([]reportstore.HourlyRollup, 0, len(byHour))
	for _, b := range byHour {
		rollups = append(rollups, *b)
	}
	actors := make([]reportstore.HourlyActor, 0, len(actorsMap))
	for _, a := range actorsMap {
		actors = append(actors, *a)
	}
	return s.deps.Repository().WriteTenant(ctx, org, corestore.Background, func(writer tenantstore.Writer) error {
		rollupWriter, ok := writer.(reportstore.RollupWriter)
		if !ok {
			return nil
		}
		_, err := rollupWriter.ReplaceReportHourlyRollups(ctx, project, from, to, rollups, actors, coveredFrom, coveredTo, now)
		return err
	})
}
