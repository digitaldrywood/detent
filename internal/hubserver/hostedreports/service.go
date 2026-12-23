package hostedreports

import (
	"context"
	"log/slog"
	"net/url"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

type Deps struct {
	Repository                func() tenantstore.Repository
	Clock                     func() time.Time
	Logger                    func() *slog.Logger
	HostedOrganizationID      func() string
	AppOrganizationID         func() string
	RunDetailStore            func() attachment.DetailStore
	RunDetailStoreFor         func(context.Context) attachment.DetailStore
	HostedCredential          func(context.Context, echo.Context) (hubapi.APICredential, int, error)
	UsageCredentialError      func(echo.Context, error) error
	HostedJSONError           func(echo.Context, int, string) error
	NativeAPIError            func(echo.Context, error) error
	AuthorizeAccessScope      func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	UsageReadableProjects     func(context.Context, hubapi.APICredential) ([]string, error)
	AnalyticsReadableProjects func(context.Context, hubapi.APICredential, operatortool.AnalyticsRequest) ([]string, error)
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}

func readPostgresReportUsage(ctx context.Context, r tenantstore.Reader, q reportstore.OverviewQuery, facts []reportstore.OverviewFact, w, prior operatortool.AnalyticsWindow) (reports.PostgresReportUsage, error) {
	u, err := reports.ReadPostgresReportUsage(ctx, r, q, facts, w, prior)
	return u, hubapi.FromFeatureError(err)
}

func applyPostgresReportUsage(out *reports.HostedReportsReport, facts []reportstore.OverviewFact, attempts []reportstore.AttemptFact, usage []reportstore.UsageFact, w, prior operatortool.AnalyticsWindow, compare bool) error {
	return hubapi.FromFeatureError(reports.ApplyPostgresReportUsage(out, facts, attempts, usage, w, prior, compare))
}

func readPostgresReportCompletionCosts(ctx context.Context, r tenantstore.Reader, q reportstore.OverviewQuery, facts []reportstore.OverviewFact, w, prior operatortool.AnalyticsWindow, compare bool) (map[reportstore.CompletionCostItem]reportstore.CompletionCostFact, error) {
	c, err := reports.ReadPostgresReportCompletionCosts(ctx, r, q, facts, w, prior, compare)
	return c, hubapi.FromFeatureError(err)
}

func parseReportsFilter(values url.Values) (reports.ReportsFilter, error) {
	f, err := reports.ParseReportsFilter(values)
	return f, hubapi.FromFeatureError(err)
}

func reportsWindow(values url.Values, now time.Time) (operatortool.AnalyticsWindow, error) {
	w, err := reports.ReportsWindow(values, now)
	return w, hubapi.FromFeatureError(err)
}
