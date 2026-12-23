package hostedreports

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/requesttiming"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type PostgresProductivityMetrics struct {
	Filed            int      `json:"filed"`
	Completed        int      `json:"completed"`
	Cancelled        int      `json:"cancelled"`
	NetBacklog       int      `json:"net_backlog"`
	ChangesLanded    *int     `json:"changes_landed"`
	Worked           *int     `json:"worked"`
	Reworked         *int     `json:"reworked"`
	CompletionCost   *float64 `json:"completion_cost_usd"`
	CostPerCompleted *float64 `json:"cost_per_completed_usd"`
	CycleP50         *float64 `json:"cycle_p50_seconds"`
	ReworkRate       *float64 `json:"rework_percent"`
	cycles           []float64
}

type PostgresProductivityProject struct {
	ProjectID     string                               `json:"project_id"`
	Current       PostgresProductivityMetrics          `json:"current"`
	Previous      PostgresProductivityMetrics          `json:"previous"`
	BlockedNights []operatortool.AnalyticsBlockedNight `json:"blocked_nights"`
}

type PostgresOrganizationProductivity struct {
	OrganizationID string                        `json:"organization_id"`
	Window         operatortool.AnalyticsWindow  `json:"window"`
	PreviousWindow operatortool.AnalyticsWindow  `json:"previous_window"`
	PriorRecorded  bool                          `json:"prior_recorded"`
	Current        PostgresProductivityMetrics   `json:"current"`
	Previous       PostgresProductivityMetrics   `json:"previous"`
	Projects       []PostgresProductivityProject `json:"projects"`
	Series         []reports.ProductivityBucket  `json:"series"`
	PreviousSeries []reports.ProductivityBucket  `json:"previous_series"`
	FiledBy        []reports.ProductivityActor   `json:"filed_by"`
	CompletedBy    []reports.ProductivityActor   `json:"completed_by"`
	Unavailable    []string                      `json:"unavailable"`
}

func (s *Service) hostedReportsPostgres(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.deps.HostedCredential(ctx, c)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	params := c.QueryParams()
	project := params.Get("project")
	if params.Get("scope") != "organization" {
		return s.hostedReportsDetailPostgres(c, credential)
	}
	if project != reports.ReportsAllProjects {
		return s.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Organization report scope requires all projects"))
	}
	projects, found, err := s.ReportsReadableProjects(ctx, credential, reports.ReportsAllProjects)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	if !found {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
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
	report, err := s.ReadOrganizationProductivityPostgres(ctx, credential, projects, w, filter)
	if errors.Is(err, reportstore.ErrPopulationExceeded) {
		return s.deps.NativeAPIError(c, &hubapi.NativeError{Code: "report_population_too_large", Message: "Report population exceeds its bounded read limit; narrow the range or project", Status: http.StatusUnprocessableEntity, PublicMessage: true})
	}
	if err != nil {
		s.deps.Logger().Warn("read PostgreSQL organization reports", "error", err)
		return s.deps.HostedJSONError(c, 503, "Reports are temporarily unavailable")
	}
	return c.JSON(200, report)
}

func (s *Service) hostedReportOptionsPostgres(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.deps.HostedCredential(ctx, c)
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	projects, found, err := s.ReportsReadableProjects(ctx, credential, c.QueryParam("project"))
	if err != nil {
		return s.deps.UsageCredentialError(c, err)
	}
	if !found {
		return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
	}
	if c.QueryParam("project") != reports.ReportsAllProjects {
		if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: projects[0]}); err != nil {
			return s.deps.NativeAPIError(c, hubapi.NativeNotFound())
		}
	}
	w, err := reportsWindow(c.QueryParams(), s.deps.Clock())
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	var facets reportstore.Facets
	principal := reportPrincipal(credential)
	err = s.deps.Repository().ReadTenant(ctx, tracker.OrganizationID(s.deps.HostedOrganizationID()), corestore.Serving, func(reader tenantstore.Reader) error {
		reportReader, ok := reader.(reportstore.Reader)
		if !ok {
			return errors.New("PostgreSQL report reader is unavailable")
		}
		var err error
		facets, err = reportReader.ReadFacets(ctx, projectIDs(projects), w.From, w.To, principal, reports.ReportsFacetLimit)
		if err != nil {
			return fmt.Errorf("read report facets: %w", err)
		}
		return nil
	})
	if errors.Is(err, reportstore.ErrPopulationExceeded) {
		return s.deps.NativeAPIError(c, &hubapi.NativeError{Code: "report_population_too_large", Message: "Report filter population exceeds its bounded read limit; narrow the range or project", Status: http.StatusUnprocessableEntity, PublicMessage: true})
	}
	if err != nil {
		return s.deps.HostedJSONError(c, 503, "Report filters are temporarily unavailable")
	}
	return c.JSON(200, struct {
		reports.ReportsFacets
		Unavailable []string `json:"unavailable"`
	}{reports.ReportsFacets{Labels: facets.Labels, FiledBy: reports.ConvertFacets(facets.FiledBy), Runners: reports.ConvertFacets(facets.Runners), Models: facets.Models, Stages: facets.Stages}, facets.Unavailable})
}

func (s *Service) ReadOrganizationProductivityPostgres(ctx context.Context, credential hubapi.APICredential, projectIDsValue []string, w operatortool.AnalyticsWindow, filter reports.ReportsFilter) (PostgresOrganizationProductivity, error) {
	w.Bucket = time.Hour
	if w.To.Sub(w.From) >= 6*24*time.Hour {
		w.Bucket = 24 * time.Hour
	}
	prior := operatortool.AnalyticsWindow{From: w.From.Add(-w.To.Sub(w.From)), To: w.From, Bucket: w.Bucket}
	projectIDsTyped := projectIDs(projectIDsValue)
	out := PostgresOrganizationProductivity{
		OrganizationID: s.deps.HostedOrganizationID(),
		Window:         w,
		PreviousWindow: prior,
		Projects:       make([]PostgresProductivityProject, 0, len(projectIDsValue)),
		Series:         reports.ProductivityBuckets(w, projectIDsValue),
		PreviousSeries: reports.ProductivityBuckets(prior, projectIDsValue),
		Current:        PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
		Previous:       PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
		FiledBy:        []reports.ProductivityActor{},
		CompletedBy:    []reports.ProductivityActor{},
		Unavailable:    []string{},
	}
	projectIndex := make(map[string]int, len(projectIDsValue))
	for _, project := range projectIDsValue {
		projectIndex[project] = len(out.Projects)
		out.Projects = append(out.Projects, PostgresProductivityProject{ProjectID: project, BlockedNights: []operatortool.AnalyticsBlockedNight{}})
	}
	if len(projectIDsTyped) == 0 {
		return out, nil
	}
	priorities := make([]int, len(filter.Priorities))
	for i, value := range filter.Priorities {
		priorities[i] = mustAtoi(value)
	}
	if reportPrincipal(credential) == "" && reportFilterEmpty(filter) {
		if fast, ok, err := s.readOrganizationProductivityFromRollups(ctx, projectIDsValue, w, prior); err != nil {
			return out, fmt.Errorf("read PostgreSQL report rollups: %w", err)
		} else if ok {
			return fast, nil
		}
	}
	query := reportstore.OverviewQuery{Projects: projectIDsTyped, Principal: reportPrincipal(credential), From: prior.From, Split: w.From, To: w.To, Limit: 5000, Filter: reportstore.Filter{Labels: filter.Labels, Priorities: priorities, Types: filter.Types, FiledBy: filter.FiledBy, Runners: filter.Runners, Models: filter.Models, Stages: filter.Stages}}
	actorSources := map[string]eventstore.Event{}
	var facts []reportstore.OverviewFact
	var history []reportstore.ProjectHistory
	var landings []reportstore.LandingFact
	var issueCosts map[reportstore.CompletionCostItem]reportstore.CompletionCostFact
	var blockedDays []reportstore.ProjectBlockedDays
	var priorRecorded bool
	var historyAvailable, landingsAvailable bool
	err := s.deps.Repository().ReadTenant(ctx, tracker.OrganizationID(s.deps.HostedOrganizationID()), corestore.Serving, func(reader tenantstore.Reader) error {
		store, ok := reader.(reportstore.Reader)
		if !ok {
			return errors.New("PostgreSQL report reader is unavailable")
		}
		var err error
		if projects, ok := reader.(reportstore.PriorProjectReader); ok && query.Principal == "" {
			priorRecorded, err = projects.HasPriorProjects(ctx, projectIDsTyped, prior.To)
		} else {
			priorRecorded, err = store.HasPriorData(ctx, projectIDsTyped, prior.To, query.Principal)
		}
		if err != nil {
			return err
		}
		if historyReader, ok := reader.(reportstore.HistoryReader); ok {
			doneSpan := requesttiming.TimeSpan(ctx, "productivity_history")
			history, err = historyReader.ReadHistory(ctx, reportstore.OverviewQuery{Projects: projectIDsTyped, Principal: query.Principal, TransitionsOnly: true, From: prior.From, Split: w.From, To: w.To, Limit: 5000})
			doneSpan()
			if err != nil {
				return err
			}
			historyAvailable = true
			for _, project := range history {
				for _, issue := range project.Issues {
					for _, event := range issue.Events {
						if event.Type == "workflow.transitioned" && !event.At.Before(prior.From) && event.At.Before(w.To) {
							query.ActivityWorkItems = append(query.ActivityWorkItems, issue.WorkItemID)
							break
						}
					}
				}
			}
		}
		if landingReader, ok := reader.(reportstore.LandingReader); ok {
			doneSpan := requesttiming.TimeSpan(ctx, "productivity_landings")
			landings, err = landingReader.ReadLandingFacts(ctx, reportstore.OverviewQuery{Projects: projectIDsTyped, Principal: query.Principal, From: prior.From, Split: w.From, To: w.To, Limit: 5000})
			doneSpan()
			if err != nil {
				return err
			}
			landingsAvailable = true
			for _, landing := range landings {
				query.ActivityWorkItems = append(query.ActivityWorkItems, landing.WorkItemID)
			}
		}
		if len(query.ActivityWorkItems) > 0 {
			slices.Sort(query.ActivityWorkItems)
			query.ActivityWorkItems = slices.Compact(query.ActivityWorkItems)
		}
		doneOverview := requesttiming.TimeSpan(ctx, "productivity_overview")
		facts, err = store.ReadOverviewFacts(ctx, query)
		doneOverview()
		if err != nil {
			return err
		}
		keys := []eventstore.EventKey{}
		for _, fact := range facts {
			ids := []string{}
			filed := !fact.CreatedAt.Before(prior.From) && fact.CreatedAt.Before(w.To)
			if filed && !fact.FilerKnown {
				if !fact.FilerOriginKnown || fact.FilerEventID == "" {
					return errors.New("productivity filer classification is unavailable")
				}
				ids = append(ids, fact.FilerEventID)
			}
			if fact.CompletedState == "Done" && fact.CompletedAt != nil && !fact.CompletedAt.Before(w.From) && fact.CompletedAt.Before(w.To) && !fact.CompletedActorKnown {
				ids = append(ids, fact.CompletedEventID)
			}
			if fact.PreviousCompletedState == "Done" && fact.PreviousCompletedAt != nil && !fact.PreviousCompletedAt.Before(prior.From) && fact.PreviousCompletedAt.Before(prior.To) && !fact.PreviousCompletedActorKnown {
				ids = append(ids, fact.PreviousCompletedEventID)
			}
			for _, id := range ids {
				if id == "" {
					return errors.New("productivity actor source is unavailable")
				}
				keys = append(keys, eventstore.EventKey{ProjectID: fact.ProjectID, WorkItemID: fact.WorkItemID, ID: id})
			}
		}
		if len(keys) > 0 {
			point, ok := reader.(eventstore.EventsByKeyReader)
			if !ok {
				return errors.New("PostgreSQL event reader is unavailable")
			}
			found, err := point.EventsByKey(ctx, keys)
			if err != nil {
				return err
			}
			for _, key := range keys {
				event, ok := found[key.ID]
				if !ok {
					return corestore.ErrNotFound
				}
				actorSources[key.ID] = event
			}
		}
		doneCosts := requesttiming.TimeSpan(ctx, "productivity_completion_costs")
		issueCosts, err = readPostgresReportCompletionCosts(ctx, reader, query, facts, w, prior, true)
		doneCosts()
		if err != nil {
			return err
		}
		if blockedReader, ok := reader.(reportstore.BlockedDaysReader); ok {
			doneBlocked := requesttiming.TimeSpan(ctx, "productivity_blocked_nights")
			blockedDays, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
				Projects:  projectIDsTyped,
				Principal: query.Principal,
				From:      w.From,
				To:        w.To,
				Filter:    query.Filter,
				Limit:     reportstore.MaxBlockedDaysIssueLimit,
			})
			doneBlocked()
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("read PostgreSQL report facts: %w", err)
	}
	applyProductivityBlockedNights(out.Projects, projectIndex, blockedDays)
	actors := map[string]tracker.Actor{}
	if len(actorSources) > 0 {
		content := eventstore.NewContent(s.deps.RunDetailStoreFor(ctx))
		for id, source := range actorSources {
			event, err := content.Event(ctx, source)
			if err != nil {
				return out, fmt.Errorf("read productivity actor source: %w", err)
			}
			actors[id] = event.Actor
		}
	}
	for i := range facts {
		fact := &facts[i]
		if actor, ok := actors[fact.FilerEventID]; ok && !fact.FilerKnown {
			switch {
			case actor.Kind == "machine" || actor.Kind == "automation" || actor.Kind == "system" || actor.Kind == "integration":
				fact.FilerKind = "automation"
			case actor.Kind == "agent" || actor.Kind == "runner" || actor.Agent != "":
				fact.FilerKind = "agents"
			case actor.Kind == "human":
				fact.FilerKind = "people"
			default:
				fact.FilerKind = "unknown"
			}
			fact.FilerKnown = true
		}
		if actor, ok := actors[fact.CompletedEventID]; ok && !fact.CompletedActorKnown {
			if actor.Kind == "human" && actor.Agent == "" {
				fact.CompletedKind, fact.CompletedID, fact.CompletedName = "people", actor.PrincipalID, actor.DisplayName
			}
			fact.CompletedActorKnown = true
		}
		if actor, ok := actors[fact.PreviousCompletedEventID]; ok && !fact.PreviousCompletedActorKnown {
			if actor.Kind == "human" && actor.Agent == "" {
				fact.PreviousCompletedKind, fact.PreviousCompletedID, fact.PreviousCompletedName = "people", actor.PrincipalID, actor.DisplayName
			}
			fact.PreviousCompletedActorKnown = true
		}
	}
	historyByProject := make(map[string][]reports.QualityHistoryEvent, len(projectIDsValue))
	projectPeriodEventCounts := make(map[string][2]int, len(projectIDsValue))
	for _, project := range history {
		terminal := map[string]bool{}
		for _, state := range project.States {
			terminal[state.Name] = state.Terminal
		}
		counts := projectPeriodEventCounts[string(project.ProjectID)]
		for _, issue := range project.Issues {
			for _, event := range issue.Events {
				if event.Type == "workflow.transitioned" {
					if !event.At.Before(w.From) && event.At.Before(w.To) {
						counts[0]++
					} else if !event.At.Before(prior.From) && event.At.Before(prior.To) {
						counts[1]++
					}
					historyByProject[string(project.ProjectID)] = append(historyByProject[string(project.ProjectID)], reports.QualityHistoryEvent{
						ID:         event.ID,
						Item:       string(issue.WorkItemID),
						Kind:       event.Type,
						VersionID:  event.VersionID,
						ToTerminal: terminal[event.ToState],
						At:         event.At,
						Data:       tracker.CollaborationData{FromState: event.FromState, ToState: event.ToState, ReasonDetail: event.Class.Name},
					})
				}
			}
		}
		projectPeriodEventCounts[string(project.ProjectID)] = counts
	}
	for _, fact := range facts {
		if fact.Worked {
			historyByProject[string(fact.ProjectID)] = append(historyByProject[string(fact.ProjectID)], reports.QualityHistoryEvent{Item: string(fact.WorkItemID), Kind: "worked", At: w.From})
		}
		if fact.PreviousWorked {
			historyByProject[string(fact.ProjectID)] = append(historyByProject[string(fact.ProjectID)], reports.QualityHistoryEvent{Item: string(fact.WorkItemID), Kind: "worked", At: prior.From})
		}
	}
	landingsByProject := make(map[string][]reports.NativeAnalyticsLanding, len(projectIDsValue))
	for _, fact := range landings {
		landingsByProject[string(fact.ProjectID)] = append(landingsByProject[string(fact.ProjectID)], reports.NativeAnalyticsLanding{
			ChangeID:   fact.ChangeID,
			WorkItemID: fact.WorkItemID,
			Landing:    tracker.ChangeLanding{VersionID: fact.VersionID, HeadSHA: fact.HeadSHA, MergeSHA: fact.MergeSHA, BaseRef: fact.BaseRef, LandedAt: fact.At},
		})
	}
	if !historyAvailable || !landingsAvailable {
		out.Unavailable = append(out.Unavailable, "rework_timeline_unavailable")
	}
	out.PriorRecorded = priorRecorded
	filedBy, completedBy := map[string]*reports.ProductivityActor{}, map[string]*reports.ProductivityActor{}
	for _, fact := range facts {
		project := string(fact.ProjectID)
		row := &out.Projects[projectIndex[project]]
		for _, period := range []struct {
			window  operatortool.AnalyticsWindow
			metrics *PostgresProductivityMetrics
			series  []reports.ProductivityBucket
			landed  bool
			prior   bool
		}{{w, &row.Current, out.Series, fact.ChangesLanded, false}, {prior, &row.Previous, out.PreviousSeries, fact.PreviousChangesLanded, true}} {
			metrics := period.metrics
			if period.landed {
				if metrics.ChangesLanded == nil {
					metrics.ChangesLanded = new(int)
				}
				*metrics.ChangesLanded++
			}
			if fact.CreatedAt.Before(period.window.To) && !fact.CreatedAt.Before(period.window.From) {
				if !fact.FilerKnown {
					return out, errors.New("productivity filer classification is unavailable")
				}
				metrics.Filed++
				reports.ProductivityActorCount(filedBy, fact.FilerKind, "", "", period.prior)
				reports.ProductivityBucketCount(period.series, period.window, fact.CreatedAt, project, false)
			}
			completedAt, completedState, completedKind, completedID, completedName, cycle := fact.CompletedAt, fact.CompletedState, fact.CompletedKind, fact.CompletedID, fact.CompletedName, fact.CycleSeconds
			if period.prior {
				completedAt, completedState, completedKind, completedID, completedName, cycle = fact.PreviousCompletedAt, fact.PreviousCompletedState, fact.PreviousCompletedKind, fact.PreviousCompletedID, fact.PreviousCompletedName, fact.PreviousCycleSeconds
			}
			if completedAt != nil && !completedAt.Before(period.window.From) && completedAt.Before(period.window.To) {
				switch completedState {
				case "Done":
					known := fact.CompletedActorKnown
					if period.prior {
						known = fact.PreviousCompletedActorKnown
					}
					if !known {
						return out, errors.New("productivity completion attribution is unavailable")
					}
					metrics.Completed++
					reports.ProductivityActorCount(completedBy, completedKind, completedID, completedName, period.prior)
					reports.ProductivityBucketCount(period.series, period.window, *completedAt, project, true)
					if cycle != nil {
						metrics.cycles = append(metrics.cycles, *cycle)
					}
				case "Cancelled":
					metrics.Cancelled++
				}
			}
		}
	}
	for i := range out.Projects {
		row := &out.Projects[i]
		row.Current.CompletionCost, row.Previous.CompletionCost = new(float64), new(float64)
		currentKnown, previousKnown := true, true
		selected := map[tracker.NativeWorkItemID]bool{}
		for _, fact := range facts {
			if string(fact.ProjectID) != row.ProjectID {
				continue
			}
			selected[fact.WorkItemID] = true
			cost, exists := issueCosts[reportstore.CompletionCostItem{ProjectID: fact.ProjectID, WorkItemID: fact.WorkItemID}]
			if fact.CompletedAt != nil && fact.CompletedState == "Done" && !fact.CompletedAt.Before(w.From) && fact.CompletedAt.Before(w.To) {
				*row.Current.CompletionCost += cost.Cost
				currentKnown = currentKnown && exists && cost.Complete
			}
			if fact.PreviousCompletedAt != nil && fact.PreviousCompletedState == "Done" && !fact.PreviousCompletedAt.Before(prior.From) && fact.PreviousCompletedAt.Before(prior.To) {
				*row.Previous.CompletionCost += cost.PriorCost
				previousKnown = previousKnown && exists && cost.Complete
			}
		}
		if !currentKnown {
			row.Current.CompletionCost = nil
		}
		if !previousKnown {
			row.Previous.CompletionCost = nil
		}
		if historyAvailable && landingsAvailable {
			projectEvents := slices.DeleteFunc(slices.Clone(historyByProject[row.ProjectID]), func(event reports.QualityHistoryEvent) bool { return !selected[tracker.NativeWorkItemID(event.Item)] })
			projectLandings := slices.DeleteFunc(slices.Clone(landingsByProject[row.ProjectID]), func(landing reports.NativeAnalyticsLanding) bool { return !selected[landing.WorkItemID] })
			periodCounts := projectPeriodEventCounts[row.ProjectID]
			for idx, period := range []struct {
				metrics *PostgresProductivityMetrics
				window  operatortool.AnalyticsWindow
			}{{&row.Current, w}, {&row.Previous, prior}} {
				if periodCounts[idx] > reports.MaxAnalyticsPopulation {
					out.Unavailable = append(out.Unavailable, "rework_timeline_unavailable")
					continue
				}
				counts := reportdata.QualityCounts(projectLandings, projectEvents, nil, period.window.From, period.window.To, period.window.To)
				period.metrics.Worked, period.metrics.Reworked = new(counts.WorkedItems), new(counts.ReworkedItems)
			}
		}

		if row.Current.ChangesLanded == nil {
			row.Current.ChangesLanded = new(int)
		}
		if row.Previous.ChangesLanded == nil {
			row.Previous.ChangesLanded = new(int)
		}
		finishPostgresProductivityMetrics(&row.Current)
		finishPostgresProductivityMetrics(&row.Previous)
		addPostgresProductivityMetrics(&out.Current, row.Current)
		addPostgresProductivityMetrics(&out.Previous, row.Previous)
	}

	finishPostgresProductivityMetrics(&out.Current)
	finishPostgresProductivityMetrics(&out.Previous)
	if out.Current.CompletionCost == nil || out.Previous.CompletionCost == nil {
		out.Unavailable = append(out.Unavailable, "completion_cost")
	}
	slices.Sort(out.Unavailable)
	out.Unavailable = slices.Compact(out.Unavailable)
	out.FiledBy = reports.ProductivityActors(filedBy)
	out.CompletedBy = reports.ProductivityActors(completedBy)
	return out, nil
}

func finishPostgresProductivityMetrics(metrics *PostgresProductivityMetrics) {
	metrics.NetBacklog = metrics.Filed - metrics.Completed - metrics.Cancelled
	if metrics.CompletionCost != nil && metrics.Completed > 0 {
		metrics.CostPerCompleted = new(*metrics.CompletionCost / float64(metrics.Completed))
	}
	if metrics.Worked != nil && metrics.Reworked != nil && *metrics.Worked > 0 {
		metrics.ReworkRate = new(100 * float64(*metrics.Reworked) / float64(*metrics.Worked))
	}
	if len(metrics.cycles) > 0 {
		metrics.CycleP50 = new(hubapi.SampledDuration(metrics.cycles).P50Seconds)
	}
}

func addPostgresProductivityMetrics(to *PostgresProductivityMetrics, from PostgresProductivityMetrics) {
	to.Filed += from.Filed
	to.Completed += from.Completed
	to.Cancelled += from.Cancelled
	if to.Worked != nil && from.Worked != nil {
		*to.Worked += *from.Worked
	} else {
		to.Worked = nil
	}
	if to.Reworked != nil && from.Reworked != nil {
		*to.Reworked += *from.Reworked
	} else {
		to.Reworked = nil
	}
	if to.ChangesLanded == nil || from.ChangesLanded == nil {
		to.ChangesLanded = nil
	} else {
		*to.ChangesLanded += *from.ChangesLanded
	}
	if to.CompletionCost != nil && from.CompletionCost != nil {
		*to.CompletionCost += *from.CompletionCost
	} else {
		to.CompletionCost = nil
	}
	to.cycles = append(to.cycles, from.cycles...)
}

func reportPrincipal(credential hubapi.APICredential) string {
	if credential.HostedRole != "reporter" {
		return ""
	}
	return hubscope.OperatorIdentity(credential, "").PrincipalID
}

func projectIDs(projects []string) []tracker.ProjectID {
	ids := make([]tracker.ProjectID, len(projects))
	for i, project := range projects {
		ids[i] = tracker.ProjectID(project)
	}
	return ids
}

func mustAtoi(value string) int {
	valueInt, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return valueInt
}

func (s *Service) readOrganizationProductivityFromRollups(ctx context.Context, projectIDsValue []string, w, prior operatortool.AnalyticsWindow) (PostgresOrganizationProductivity, bool, error) {
	org := tracker.OrganizationID(s.deps.HostedOrganizationID())
	ids := projectIDs(projectIDsValue)
	now := time.Now().UTC()
	if s.deps.Clock != nil {
		now = s.deps.Clock().UTC()
	}
	var covered bool
	var priorRecorded bool
	var rows []reportstore.HourlyRollup
	var actorRows []reportstore.ActorSummary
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
			if cov.CoveredFrom.After(prior.From) || cov.CoveredTo.Before(w.To) || cov.RefreshedAt.Before(w.To.Add(-time.Hour)) || now.Sub(cov.RefreshedAt) > 30*time.Minute {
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
		doneRollups := requesttiming.TimeSpan(ctx, "productivity_rollups")
		rows, err = rollupReader.QueryReportRollups(ctx, ids, prior.From, w.To, prior.From, w.Bucket)
		doneRollups()
		if err != nil {
			return err
		}
		doneActors := requesttiming.TimeSpan(ctx, "productivity_actors")
		actorRows, err = rollupReader.QueryReportActorsSummary(ctx, ids, prior.From, w.From, w.To)
		doneActors()
		if err != nil {
			return err
		}
		if blockedReader, ok := reader.(reportstore.BlockedDaysReader); ok {
			doneBlocked := requesttiming.TimeSpan(ctx, "productivity_blocked_nights")
			blockedDays, err = blockedReader.ReadBlockedDays(ctx, reportstore.BlockedDaysQuery{
				Projects: ids,
				From:     w.From,
				To:       w.To,
				Limit:    reportstore.MaxBlockedDaysIssueLimit,
			})
			doneBlocked()
		}
		return err
	})
	if err != nil || !covered {
		return PostgresOrganizationProductivity{}, false, err
	}
	out := PostgresOrganizationProductivity{
		OrganizationID: s.deps.HostedOrganizationID(),
		Window:         w,
		PreviousWindow: prior,
		PriorRecorded:  priorRecorded,
		Projects:       make([]PostgresProductivityProject, 0, len(projectIDsValue)),
		Series:         reports.ProductivityBuckets(w, projectIDsValue),
		PreviousSeries: reports.ProductivityBuckets(prior, projectIDsValue),
		Current:        PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
		Previous:       PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
		FiledBy:        []reports.ProductivityActor{},
		CompletedBy:    []reports.ProductivityActor{},
		Unavailable:    []string{},
	}
	projectIndex := make(map[string]int, len(projectIDsValue))
	for _, project := range projectIDsValue {
		projectIndex[project] = len(out.Projects)
		out.Projects = append(out.Projects, PostgresProductivityProject{
			ProjectID:     project,
			Current:       PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
			Previous:      PostgresProductivityMetrics{ChangesLanded: new(int), CompletionCost: new(float64), Worked: new(int), Reworked: new(int)},
			BlockedNights: []operatortool.AnalyticsBlockedNight{},
		})
	}
	applyProductivityBlockedNights(out.Projects, projectIndex, blockedDays)
	type histPair struct {
		current, previous [reportstore.CycleHistogramBuckets]int
	}
	projectHists := make([]histPair, len(projectIDsValue))
	var totalCurHist, totalPrevHist [reportstore.CycleHistogramBuckets]int
	projectCostComplete := make([][2]bool, len(projectIDsValue))
	for i := range projectCostComplete {
		projectCostComplete[i] = [2]bool{true, true}
	}
	filedBy := map[string]*reports.ProductivityActor{}
	addFiled := func(kind string, count int, isPrior bool) {
		if count <= 0 {
			return
		}
		entry := filedBy[kind]
		if entry == nil {
			entry = &reports.ProductivityActor{Kind: kind}
			filedBy[kind] = entry
		}
		if isPrior {
			entry.Previous += count
		} else {
			entry.Current += count
		}
	}
	addSeriesCount := func(series []reports.ProductivityBucket, window operatortool.AnalyticsWindow, at time.Time, project string, filed, completed int) {
		if at.Before(window.From) || !at.Before(window.To) {
			return
		}
		idx := int(at.Sub(window.From) / window.Bucket)
		if idx < 0 || idx >= len(series) {
			return
		}
		series[idx].Filed += filed
		series[idx].Completed += completed
		counts := series[idx].Projects[project]
		counts.Filed += filed
		counts.Completed += completed
		series[idx].Projects[project] = counts
	}
	for _, r := range rows {
		project := string(r.ProjectID)
		pIdx, ok := projectIndex[project]
		if !ok {
			continue
		}
		isPrior := r.BucketStart.Before(w.From)
		var metrics *PostgresProductivityMetrics
		var hist *[reportstore.CycleHistogramBuckets]int
		var totalHist *[reportstore.CycleHistogramBuckets]int
		if isPrior {
			metrics = &out.Projects[pIdx].Previous
			hist = &projectHists[pIdx].previous
			totalHist = &totalPrevHist
			if !r.CompletionCostComplete {
				projectCostComplete[pIdx][1] = false
			}
			addSeriesCount(out.PreviousSeries, prior, r.BucketStart, project, r.FiledCount, r.CompletedCount)
		} else {
			metrics = &out.Projects[pIdx].Current
			hist = &projectHists[pIdx].current
			totalHist = &totalCurHist
			if !r.CompletionCostComplete {
				projectCostComplete[pIdx][0] = false
			}
			addSeriesCount(out.Series, w, r.BucketStart, project, r.FiledCount, r.CompletedCount)
		}
		metrics.Filed += r.FiledCount
		metrics.Completed += r.CompletedCount
		metrics.Cancelled += r.CancelledCount
		*metrics.ChangesLanded += r.ChangesLanded
		*metrics.Worked += r.WorkedCount
		*metrics.Reworked += r.ReworkedCount
		*metrics.CompletionCost += float64(r.CompletionCostMicros) / reportRollupBucketMicros
		for b := range reportstore.CycleHistogramBuckets {
			hist[b] += r.CycleHistogram[b]
			totalHist[b] += r.CycleHistogram[b]
		}
		addFiled("people", r.FiledPeople, isPrior)
		addFiled("agents", r.FiledAgents, isPrior)
		addFiled("automation", r.FiledAutomation, isPrior)
		addFiled("unknown", r.FiledUnknown, isPrior)
	}
	for i := range out.Projects {
		row := &out.Projects[i]
		if !projectCostComplete[i][0] {
			row.Current.CompletionCost = nil
		}
		if !projectCostComplete[i][1] {
			row.Previous.CompletionCost = nil
		}
		if p50 := reportstore.CycleHistogramQuantile(projectHists[i].current, 0.5); p50 > 0 {
			row.Current.CycleP50 = new(p50)
		}
		if p50 := reportstore.CycleHistogramQuantile(projectHists[i].previous, 0.5); p50 > 0 {
			row.Previous.CycleP50 = new(p50)
		}
		finishPostgresProductivityMetrics(&row.Current)
		finishPostgresProductivityMetrics(&row.Previous)
		addPostgresProductivityMetrics(&out.Current, row.Current)
		addPostgresProductivityMetrics(&out.Previous, row.Previous)
	}
	if p50 := reportstore.CycleHistogramQuantile(totalCurHist, 0.5); p50 > 0 {
		out.Current.CycleP50 = new(p50)
	}
	if p50 := reportstore.CycleHistogramQuantile(totalPrevHist, 0.5); p50 > 0 {
		out.Previous.CycleP50 = new(p50)
	}
	finishPostgresProductivityMetrics(&out.Current)
	finishPostgresProductivityMetrics(&out.Previous)
	if out.Current.CompletionCost == nil || out.Previous.CompletionCost == nil {
		out.Unavailable = append(out.Unavailable, "completion_cost")
	}
	completedBy := map[string]*reports.ProductivityActor{}
	for _, a := range actorRows {
		key := a.ActorKind + ":" + a.ActorID
		completedBy[key] = &reports.ProductivityActor{
			Kind:     a.ActorKind,
			ID:       a.ActorID,
			Name:     a.ActorName,
			Current:  a.CurrentCount,
			Previous: a.PreviousCount,
		}
	}
	out.FiledBy = reports.ProductivityActors(filedBy)
	out.CompletedBy = reports.ProductivityActors(completedBy)
	return out, true, nil
}

func applyProductivityBlockedNights(projects []PostgresProductivityProject, projectIndex map[string]int, perProject []reportstore.ProjectBlockedDays) {
	for _, item := range perProject {
		idx, ok := projectIndex[string(item.ProjectID)]
		if !ok {
			continue
		}
		nights := make([]operatortool.AnalyticsBlockedNight, len(item.Days))
		for i, d := range item.Days {
			nights[i] = operatortool.AnalyticsBlockedNight{Date: d.Date, Issues: d.Issues}
		}
		projects[idx].BlockedNights = nights
	}
}
