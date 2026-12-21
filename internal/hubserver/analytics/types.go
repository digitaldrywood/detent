package analytics

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/diagnosticstore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	TenantRepository             tenantstore.Repository
	SecretKeys                   *hubsecrets.Keyring
	Clock                        func() time.Time
	Logger                       *slog.Logger
	OrganizationID               string
	Available                    func() bool
	UnavailableError             error
	CurrentOperator              func(context.Context) (hubapi.APICredential, error)
	OperatorResult               func(any) (operatortool.Result, error)
	AuthorizeAccessScope         func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	AccessAuthority              func(hubscope.NativeScope, bool) accessstore.Authority
	ReadPageLimit                func(context.Context, hubscope.NativeScope, string, url.Values, int, int) (int, workpage.Cursor, []byte, error)
	RunDetailContext             func(context.Context) context.Context
	RunDetailStoreFor            func(context.Context) attachment.DetailStore
	UsageReadableProjects        func(context.Context, hubapi.APICredential) ([]string, error)
	ReadOrganizationProductivity func(context.Context, hubapi.APICredential, operatortool.AnalyticsRequest, operatortool.AnalyticsWindow) (operatortool.Result, error)
	ExportOperationsReport       func(context.Context, hubapi.APICredential, operatortool.AnalyticsRequest, operatortool.AnalyticsWindow) (operatortool.Result, error)
	AdminRequestMetrics          func(context.Context) (requestmetrics.Report, bool, error)
	AdminRouteLatency            func(context.Context, time.Time, time.Time, time.Duration) (requestmetrics.History, bool, error)
	PopulationLimit              int
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	if deps.Clock == nil {
		deps.Clock = time.Now
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.PopulationLimit <= 0 {
		deps.PopulationLimit = reportdata.MaxAnalyticsPopulation
	}
	return &Service{deps: deps}
}

func (s *Service) populationLimit() int {
	if s != nil && s.deps.PopulationLimit > 0 {
		return s.deps.PopulationLimit
	}
	return reportdata.MaxAnalyticsPopulation
}

type NativeAnalyticsReport struct {
	Requests       *requestmetrics.Report              `json:"requests,omitempty"`
	RouteLatency   *requestmetrics.History             `json:"route_latency,omitempty"`
	OrganizationID string                              `json:"organization_id"`
	Projects       []reportdata.NativeAnalyticsProject `json:"projects"`
	ObservedAt     time.Time                           `json:"observed_at"`
	Window         operatortool.AnalyticsWindow        `json:"window"`
	NextOffset     *int                                `json:"next_offset,omitempty"`
}

type AttemptPopulation struct {
	Items                   []reportdata.NativeAnalyticsAttempt
	Partial                 bool
	Malformed               bool
	Clipped                 bool
	ContinuationUnavailable bool
}

type LandingPopulation struct {
	Items                                            []reportdata.NativeAnalyticsLanding
	Partial, HistoryUnknown, ContinuationUnavailable bool
}

type SchedulerPopulation struct {
	Events                  []tracker.CollaborationEvent
	Prior                   map[string]tracker.CollaborationEvent
	Partial                 bool
	ContinuationUnavailable bool
}

func CapacityInterval(prior, claim *tracker.NativeSchedulerDecision, start, finish time.Time) bool {
	return reportdata.CapacityInterval(prior, claim, start, finish)
}

type CohortKey struct{}

type CohortSelection struct {
	Runners     []string                          `json:"-"`
	Items       map[tracker.NativeWorkItemID]bool `json:"-"`
	Fingerprint string                            `json:"-"`
}

func CohortAllows(ctx context.Context, id tracker.NativeWorkItemID) bool {
	selection, ok := ctx.Value(CohortKey{}).(*CohortSelection)
	return !ok || selection == nil || selection.Items[id]
}

func BindCohort(params url.Values, ctx context.Context) {
	if selection, ok := ctx.Value(CohortKey{}).(*CohortSelection); ok && selection != nil {
		params.Set("cohort", selection.Fingerprint)
	}
}

func CohortRunners(ctx context.Context) []string {
	selection, ok := ctx.Value(CohortKey{}).(*CohortSelection)
	if !ok || selection == nil {
		return nil
	}
	return selection.Runners
}

func CohortRunnerAllows(ctx context.Context, runner string) bool {
	selected := CohortRunners(ctx)
	return len(selected) == 0 || slices.Contains(selected, runner)
}

type PagingKey struct{}

type Paging struct {
	Name            string `json:"-"`
	PopulationToken string `json:"-"`
	Offset          int    `json:"-"`
	issuesOffset    int
	Next            map[string]string `json:"-"`
}

func PagingContext(ctx context.Context, cursor string) (context.Context, *Paging, error) {
	if page := PagingFromContext(ctx); page != nil {
		return ctx, page, nil
	}
	page := &Paging{Next: map[string]string{}}
	if cursor != "" {
		parts := strings.Split(cursor, ":")
		if len(parts) != 3 {
			return ctx, nil, errors.New("invalid analytics population cursor")
		}
		switch parts[0] {
		case "attempts", "landings", "usage", "decisions", "capacity", "residence_issues", "residence_events", "failures", "quality_landings", "quality_events", "quality_evidence", "quality_worked":
		default:
			return ctx, nil, errors.New("invalid analytics population cursor")
		}
		if strings.Contains(parts[1], ".") && parts[2] == "0" {
			if len(cursor) > 4096 {
				return ctx, nil, errors.New("invalid analytics population cursor")
			}
			page.Name, page.PopulationToken = parts[0], parts[1]
			return context.WithValue(ctx, PagingKey{}, page), page, nil
		}
		offset, err := strconv.Atoi(parts[1])
		issues, issueErr := strconv.Atoi(parts[2])
		if err != nil || issueErr != nil || offset < 0 || offset > int(^uint(0)>>1)-reportdata.MaxAnalyticsPopulation || issues < 0 || issues > int(^uint(0)>>1)-reportdata.MaxAnalyticsPopulation {
			return ctx, nil, errors.New("invalid analytics population cursor")
		}
		page.Name, page.Offset, page.issuesOffset = parts[0], offset, issues
	}
	return context.WithValue(ctx, PagingKey{}, page), page, nil
}

func PagingFromContext(ctx context.Context) *Paging {
	if page, ok := ctx.Value(PagingKey{}).(*Paging); ok {
		return page
	}
	return nil
}

type ResidenceCursor struct {
	IssuesAfter   tracker.NativeWorkItemID
	EventItem     tracker.NativeWorkItemID
	EventSequence int64
}

type FactCursor struct {
	Failure  diagnosticstore.AnalyticsFailureCursor
	Landing  eventstore.AnalyticsLandingCursor
	Workflow eventstore.AnalyticsWorkflowCursor
	Evidence eventstore.AnalyticsEvidenceCursor
}
