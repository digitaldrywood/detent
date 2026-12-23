package hostedreports

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) hostedReportsDetailPostgres(c echo.Context, credential hubapi.APICredential) error {
	ctx := c.Request().Context()
	params := c.QueryParams()
	project := params.Get("project")
	if params.Get("scope") != "" || project == "" {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Project report scope requires a project"))
	}
	projects, found, err := s.ReportsReadableProjects(ctx, credential, project)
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
	w, err := reportsWindow(params, s.deps.Clock())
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
		s.deps.Logger().Warn("read PostgreSQL report", "error", err)
		return s.deps.HostedJSONError(c, http.StatusServiceUnavailable, "Reports are temporarily unavailable")
	}
	return c.JSON(http.StatusOK, report)
}

func (s *Service) ReadPostgresHostedReport(ctx context.Context, credential hubapi.APICredential, projects []string, w operatortool.AnalyticsWindow, filter reports.ReportsFilter, compare bool) (reports.HostedReportsReport, error) {
	prior := operatortool.AnalyticsWindow{From: w.From.Add(-w.To.Sub(w.From)), To: w.From, Bucket: w.Bucket}
	queryFrom := prior.From
	if !compare {
		queryFrom = w.From
	}
	ids := projectIDs(projects)
	if reportPrincipal(credential) == "" && reportFilterEmpty(filter) {
		if fast, ok, err := s.readProjectReportFromRollups(ctx, projects, ids, w, prior, queryFrom, compare); err != nil {
			return reports.HostedReportsReport{}, fmt.Errorf("read typed PostgreSQL report rollups: %w", err)
		} else if ok {
			return fast, nil
		}
	}
	priorities := make([]int, len(filter.Priorities))
	for i, value := range filter.Priorities {
		priorities[i] = mustAtoi(value)
	}
	query := reportstore.OverviewQuery{Projects: ids, Principal: reportPrincipal(credential), From: queryFrom, Split: w.From, To: w.To, Limit: 5000, Filter: reportstore.Filter{Labels: filter.Labels, Priorities: priorities, Types: filter.Types, FiledBy: filter.FiledBy, Runners: filter.Runners, Models: filter.Models, Stages: filter.Stages}}
	var openFacts []reportstore.OpenFact
	var openFactsAvailable bool
	var facts []reportstore.OverviewFact
	var attempts []reportstore.AttemptFact
	var history []reportstore.ProjectHistory
	var landings []reportstore.LandingFact
	var escapes []reportstore.EscapeFact
	var attemptFactsAvailable bool
	var costs map[reportstore.CostKey]float64
	var costAvailable bool
	var usage reports.PostgresReportUsage
	var completionCosts map[reportstore.CompletionCostItem]reportstore.CompletionCostFact
	var blockedDays []reportstore.ProjectBlockedDays
	var priorRecorded bool
	err := s.deps.Repository().ReadTenant(ctx, tracker.OrganizationID(s.deps.HostedOrganizationID()), corestore.Serving, func(reader tenantstore.Reader) error {
		store, ok := reader.(reportstore.Reader)
		if !ok {
			return errors.New("PostgreSQL report reader is unavailable")
		}
		var err error
		priorRecorded, err = store.HasPriorData(ctx, ids, prior.To, query.Principal)
		if err != nil {
			return err
		}
		facts, err = store.ReadOverviewFacts(ctx, query)
		if err != nil {
			return err
		}
		if openReader, ok := reader.(reportstore.OpenReader); ok && len(query.Filter.Models) == 0 && len(query.Filter.Stages) == 0 {
			openFacts, err = openReader.ReadOpenFacts(ctx, reportstore.OpenQuery{Projects: ids, Principal: query.Principal, At: w.To, Filter: query.Filter, Limit: query.Limit})
			if err != nil {
				return err
			}
			openFactsAvailable = true
		}
		if attemptReader, ok := reader.(reportstore.AttemptReader); ok {
			attempts, err = attemptReader.ReadAttemptFacts(ctx, reportstore.AttemptQuery{Projects: ids, Principal: query.Principal, From: queryFrom, To: w.To, Filter: query.Filter, Limit: 50000})
			attemptFactsAvailable = err == nil
			if err != nil {
				return err
			}
			query.AttemptIDs = make([]string, len(attempts))
			for i, a := range attempts {
				query.AttemptIDs[i] = a.AttemptID
			}
			query.AttemptIDsKnown = true
		}
		historyReader, ok := reader.(reportstore.HistoryReader)
		if !ok {
			return errors.New("PostgreSQL report history reader is unavailable")
		}
		history, err = historyReader.ReadHistory(ctx, query)
		if err != nil {
			return err
		}
		landingReader, ok := reader.(reportstore.LandingReader)
		if !ok {
			return errors.New("PostgreSQL report landing reader is unavailable")
		}
		landings, err = landingReader.ReadLandingFacts(ctx, query)
		if err != nil {
			return err
		}
		qualityReader, ok := reader.(reportstore.QualityReader)
		if !ok {
			return errors.New("PostgreSQL report quality reader is unavailable")
		}
		escapes, err = qualityReader.ReadEscapeFacts(ctx, query)
		if err != nil {
			return err
		}
		for _, attempt := range attempts {
			if !attempt.ProjectionKnown {
				attemptFactsAvailable = false
			}
		}
		usage, err = readPostgresReportUsage(ctx, reader, query, facts, w, prior)
		if err != nil {
			return err
		}
		costs, costAvailable = usage.Costs, usage.CostsAvailable

		completionCosts, err = readPostgresReportCompletionCosts(ctx, reader, query, facts, w, prior, compare)
		if err != nil {
			return err
		}
		if blockedReader, ok := reader.(reportstore.BlockedDaysReader); ok {
			blockedDays, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
				Projects:  ids,
				Principal: query.Principal,
				From:      w.From,
				To:        w.To,
				Filter:    query.Filter,
				Limit:     reportstore.MaxBlockedDaysIssueLimit,
			})
			if err != nil {
				return err
			}
		}

		return err
	})
	if err != nil {
		return reports.HostedReportsReport{}, fmt.Errorf("read typed PostgreSQL report facts: %w", err)
	}
	out := reports.SummarizePostgresHostedReport(facts, attempts, costs, costAvailable, attemptFactsAvailable, priorRecorded, projects, w, prior, compare)
	reports.ApplyPostgresReportHistory(&out, history, facts, w, prior)
	reports.ApplyPostgresReportLandings(&out, landings, w, prior, compare)
	reports.ApplyPostgresReportQuality(&out, history, landings, escapes, facts, w, prior)
	reports.ApplyPostgresReportFailures(&out, attempts, w, prior, compare)
	trackingPartial, err := s.populatePostgresReportTracking(ctx, credential, projects, attempts, w, &out)
	if err != nil {
		return reports.HostedReportsReport{}, err
	}
	if trackingPartial {
		out.Unavailable = append(out.Unavailable, "failure_tracking_partial")
		out.Analytics.Unavailable = append(out.Analytics.Unavailable, "failure_tracking_partial")
		out.Analytics.Partial = true
	}

	if usage.UsageAvailable {
		if err := applyPostgresReportUsage(&out, facts, attempts, usage.Facts, w, prior, compare); err != nil {
			return reports.HostedReportsReport{}, err
		}
	}
	reports.ApplyPostgresReportCompletionCosts(&out, facts, completionCosts, w, prior, compare)
	applyBlockedNights(&out, blockedDays)
	if openFactsAvailable {
		out.OpenWork, out.Unavailable = reports.PostgresReportOpenWork(openFacts, w.To, out.Unavailable)
	}
	reports.MarkPostgresReportCoverage(&out, history, attempts)
	if !compare {
		out = reports.WithoutPriorPeriod(out)
	}
	return out, nil
}

func (s *Service) readProjectReportFromRollups(ctx context.Context, projectStrs []string, ids []tracker.ProjectID, w, prior operatortool.AnalyticsWindow, queryFrom time.Time, compare bool) (reports.HostedReportsReport, bool, error) {
	org := tracker.OrganizationID(s.deps.HostedOrganizationID())
	now := time.Now().UTC()
	if s.deps.Clock != nil {
		now = s.deps.Clock().UTC()
	}
	out := reports.SummarizePostgresHostedReport(nil, nil, nil, true, true, false, projectStrs, w, prior, compare)
	bucketDur := time.Hour
	if len(out.Series) > 0 {
		bucketDur = out.Series[0].To.Sub(out.Series[0].From)
	}
	if bucketDur <= 0 {
		bucketDur = time.Hour
	}
	var covered bool
	var priorRecorded bool
	var rows []reportstore.HourlyRollup
	var blockedDays []reportstore.ProjectBlockedDays
	err := s.deps.Repository().ReadTenant(ctx, org, corestore.Serving, func(reader tenantstore.Reader) error {
		rollupReader, ok := reader.(reportstore.RollupReader)
		if !ok {
			return nil
		}
		coverage, err := rollupReader.ListReportRollupCoverage(ctx, ids)
		if err != nil {
			return err
		}
		if len(coverage) != len(ids) {
			return nil
		}
		for _, cov := range coverage {
			if cov.CoveredFrom.After(queryFrom) || cov.CoveredTo.Before(w.To) || cov.RefreshedAt.Before(w.To.Add(-time.Hour)) || now.Sub(cov.RefreshedAt) > 30*time.Minute {
				return nil
			}
		}
		covered = true
		if projectsReader, ok := reader.(reportstore.PriorProjectReader); ok {
			priorRecorded, err = projectsReader.HasPriorProjects(ctx, ids, prior.To)
			if err != nil {
				return err
			}
		}
		rows, err = rollupReader.QueryReportRollups(ctx, ids, queryFrom, w.To, queryFrom, bucketDur)
		if err != nil {
			return err
		}
		if blockedReader, ok := reader.(reportstore.BlockedDaysReader); ok {
			blockedDays, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
				Projects: ids,
				From:     w.From,
				To:       w.To,
				Limit:    reportstore.MaxBlockedDaysIssueLimit,
			})
		}
		return err
	})
	if err != nil || !covered {
		return reports.HostedReportsReport{}, false, err
	}
	out.PriorRecorded = priorRecorded
	var curHist, prevHist [reportstore.CycleHistogramBuckets]int
	var curWorked, curReworked, curLanded, prevWorked, prevReworked, prevFailed int
	var curCostMicros, prevCostMicros, curCompCostMicros, prevCompCostMicros int64
	curUsageComplete, prevUsageComplete := true, true
	curCompComplete, prevCompComplete := true, true
	var curCycleSum, prevCycleSum float64
	var curCycleCount, prevCycleCount int
	for _, r := range rows {
		isPrior := r.BucketStart.Before(w.From)
		if isPrior {
			out.Previous.Done += r.CompletedCount
			out.Previous.Shipped += r.ChangesLanded
			out.Previous.Cancelled += r.CancelledCount
			prevWorked += r.WorkedCount
			prevReworked += r.ReworkedCount
			prevFailed += r.FailedAttempts
			prevCostMicros += r.CostMicros
			prevUsageComplete = prevUsageComplete && r.UsageComplete
			prevCompCostMicros += r.CompletionCostMicros
			prevCompComplete = prevCompComplete && r.CompletionCostComplete
			prevCycleSum += r.CycleSecondsSum
			prevCycleCount += r.CycleSecondsCount
			for b := range reportstore.CycleHistogramBuckets {
				prevHist[b] += r.CycleHistogram[b]
			}
			if idx := int(r.BucketStart.Sub(prior.From) / bucketDur); idx >= 0 && idx < len(out.Series) {
				out.Series[idx].PriorDone += r.CompletedCount
				out.Series[idx].PriorShipped += r.ChangesLanded
			}
			continue
		}
		out.Completion.Done += r.CompletedCount
		out.Completion.Shipped += r.ChangesLanded
		out.Completion.Cancelled += r.CancelledCount
		out.Cancelled += r.CancelledCount
		curWorked += r.WorkedCount
		curReworked += r.ReworkedCount
		curLanded += r.ChangesLanded
		out.Tokens += r.Tokens
		out.Input += r.InputTokens
		out.Cached += r.CachedTokens
		curCostMicros += r.CostMicros
		curUsageComplete = curUsageComplete && r.UsageComplete
		curCompCostMicros += r.CompletionCostMicros
		curCompComplete = curCompComplete && r.CompletionCostComplete
		curCycleSum += r.CycleSecondsSum
		curCycleCount += r.CycleSecondsCount
		for b := range reportstore.CycleHistogramBuckets {
			curHist[b] += r.CycleHistogram[b]
		}
		if idx := int(r.BucketStart.Sub(w.From) / bucketDur); idx >= 0 && idx < len(out.Series) {
			out.Series[idx].Done += r.CompletedCount
			out.Series[idx].Shipped += r.ChangesLanded
			out.Series[idx].Failed += r.FailedAttempts
			out.Series[idx].FailedInfrastructure += r.FailedInfra
			out.Series[idx].FailedIssue += r.FailedIssue
			out.Throughput[idx].Done += r.CompletedCount
			out.Throughput[idx].Failed += r.FailedAttempts
			if r.CycleSecondsCount > 0 {
				d := operatortool.AnalyticsDuration{
					Count:      r.CycleSecondsCount,
					Seconds:    r.CycleSecondsSum,
					P50Seconds: reportstore.CycleHistogramQuantile(r.CycleHistogram, 0.5),
					P90Seconds: reportstore.CycleHistogramQuantile(r.CycleHistogram, 0.9),
				}
				out.Series[idx].Cycle = d
				out.Series[idx].Lead = d
			}
		}
	}
	if curUsageComplete {
		out.Cost = float64(curCostMicros) / reportRollupBucketMicros
		out.Unavailable = slices.DeleteFunc(out.Unavailable, func(v string) bool { return v == "recorded_usage" })
	} else {
		out.Tokens, out.Input, out.Cached = 0, 0, 0
		if !slices.Contains(out.Unavailable, "recorded_usage") {
			out.Unavailable = append(out.Unavailable, "recorded_usage")
		}
	}
	if curCompComplete {
		out.Completion.Cost = float64(curCompCostMicros) / reportRollupBucketMicros
	}
	if compare && priorRecorded {
		if prevUsageComplete {
			prevCost := float64(prevCostMicros) / reportRollupBucketMicros
			out.PriorCost = &prevCost
		}
		out.PriorFailed = &prevFailed
		if prevCompComplete {
			out.Previous.Cost = float64(prevCompCostMicros) / reportRollupBucketMicros
		}
	}
	if curCycleCount > 0 {
		d := operatortool.AnalyticsDuration{
			Count:      curCycleCount,
			Seconds:    curCycleSum,
			P50Seconds: reportstore.CycleHistogramQuantile(curHist, 0.5),
			P90Seconds: reportstore.CycleHistogramQuantile(curHist, 0.9),
		}
		out.Completion.Lead = d
		out.Completion.System = d
		out.Completion.Partial = false
	}
	if prevCycleCount > 0 {
		d := operatortool.AnalyticsDuration{
			Count:      prevCycleCount,
			Seconds:    prevCycleSum,
			P50Seconds: reportstore.CycleHistogramQuantile(prevHist, 0.5),
			P90Seconds: reportstore.CycleHistogramQuantile(prevHist, 0.9),
		}
		out.Previous.Lead = d
		out.Previous.System = d
		out.Previous.Partial = false
	}
	out.Analytics.Quality.WorkedItems = curWorked
	out.Analytics.Quality.ReworkedItems = curReworked
	out.Analytics.Quality.LandedVersions = curLanded
	if curWorked > 0 {
		out.Analytics.Quality.ReworkPercent = new(100 * float64(curReworked) / float64(curWorked))
	}
	if prevWorked > 0 {
		out.Prior.ReworkPercent = new(100 * float64(prevReworked) / float64(prevWorked))
	}
	out.Analytics.Source = "postgres_typed_hourly_rollups"
	out.Stages = []reportdata.Stage{}
	out.Spend = []reportdata.Spend{}
	applyBlockedNights(&out, blockedDays)
	if !compare {
		out = reports.WithoutPriorPeriod(out)
	}
	return out, true, nil
}

func applyBlockedNights(out *reports.HostedReportsReport, perProject []reportstore.ProjectBlockedDays) {
	nights := mergeBlockedNights(perProject)
	out.BlockedNights = nights
	out.Analytics.BlockedNights = nights
}

func mergeBlockedNights(perProject []reportstore.ProjectBlockedDays) []operatortool.AnalyticsBlockedNight {
	if len(perProject) == 0 {
		return []operatortool.AnalyticsBlockedNight{}
	}
	days := perProject[0].Days
	out := make([]operatortool.AnalyticsBlockedNight, len(days))
	for i, d := range days {
		out[i] = operatortool.AnalyticsBlockedNight{Date: d.Date, Issues: d.Issues}
	}
	for _, proj := range perProject[1:] {
		for i, d := range proj.Days {
			if i < len(out) {
				out[i].Issues += d.Issues
			}
		}
	}
	return out
}
