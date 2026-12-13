package hubserver

import (
	"context"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/usagecosts"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const costTimeLayout = usagecosts.TimeLayout
const spriteCostBucket = usagecosts.SpriteBucket
const runnerCostBucket = usagecosts.RunnerBucket
const lunaCostBucket = usagecosts.LunaBucket

type usageWindow = usagecosts.Window
type costObservation = usagecosts.Observation
type attributedCostObservation = usagecosts.AttributedObservation
type monthlyCostTotal = usagecosts.Total
type monthlyCostReport = usagecosts.Report
type costResource = usagecosts.Resource
type runnerUsageFacts = usagecosts.RunnerFacts
type spriteUsageRequest = usagecosts.SpriteRequest

func normalizeCostObservation(o *costObservation, now time.Time) error {
	return hubapi.FromFeatureError(usagecosts.Normalize(o, now))
}
func costMonth(value string, now time.Time) (usageWindow, error) {
	v, e := usagecosts.Month(value, now)
	return v, hubapi.FromFeatureError(e)
}
func buildMonthlyCostReport(organization, scope string, window usageWindow, now time.Time, observations []attributedCostObservation, resources []costResource) (monthlyCostReport, error) {
	v, e := usagecosts.BuildReport(organization, scope, window, now, observations, resources)
	return v, hubapi.FromFeatureError(e)
}
func boundedMonthlyCostDetails(report monthlyCostReport) monthlyCostReport {
	return usagecosts.BoundedDetails(report)
}
func validateSpriteUsageRequest(request *spriteUsageRequest, now time.Time) error {
	return hubapi.FromFeatureError(usagecosts.ValidateSpriteRequest(request, now))
}
func validateRunnerCostUsage(entry tracker.NativeUsage) error {
	return hubapi.FromFeatureError(usagecosts.ValidateRunnerUsage(entry))
}
func nativeUsageCorrection(previous, next tracker.NativeRunData) bool {
	return usagecosts.UsageCorrection(previous, next)
}
func (d *database) costService() *usagecosts.Service {
	return usagecosts.New(usagecosts.Deps{Repository: d.billingRepository, Details: d.billingAuditStore})
}
func (d *database) monthlyCosts(ctx context.Context, organization, scope string, projects []string, window usageWindow, now time.Time) (monthlyCostReport, error) {
	v, e := d.costService().Monthly(ctx, organization, scope, projects, window, now)
	return v, hubapi.FromFeatureError(e)
}
func (d *database) spriteSpend(ctx context.Context, organization, scope, projectID, windowName string, projects []string, now time.Time) (usagecosts.SpriteSpendReport, error) {
	v, e := d.costService().SpriteSpend(ctx, organization, scope, projectID, windowName, projects, now)
	return v, hubapi.FromFeatureError(e)
}
func (s *Service) costService() *usagecosts.Service {
	return s.costServiceWithDetails(s.RunDetailStore())
}
func (s *Service) costServiceWithDetails(details attachment.DetailStore) *usagecosts.Service {
	if details == nil {
		details = s.RunDetailStore()
	}
	deps := usagecosts.Deps{Repository: s.config.TenantRepository, Details: details, Now: s.config.Clock, Prices: s.usagePrices(), ContentContext: func(ctx context.Context) context.Context {
		return hubcontent.IsolateContentContext(s.runDetailContext(ctx))
	}, RecordError: hubapi.ProjectRecordError, ValidateDetail: validateNativeDetailReference}
	if s.database != nil && s.database.billingRepository != nil {
		deps.RequireCollaboration = func(ctx context.Context, w tenantstore.Writer, now time.Time) error {
			return hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, w, "collaboration", now))
		}
	}
	deps.AccountUsage = func(ctx context.Context, w tenantstore.Writer, now time.Time, id string) error {
		return s.ApplyRunnerTenantUsage(ctx, w, now, id, false, false)
	}
	return usagecosts.New(deps)
}
func (s *Service) prepareRunnerCostRecords(ctx context.Context, scope hubscope.NativeScope, details attachment.DetailStore, request tracker.NativeRunEvent, facts runnerUsageFacts, now time.Time, historical ...billingstore.CostObservation) ([]billingstore.CostObservation, error) {
	v, e := s.costServiceWithDetails(details).PrepareRunnerRecords(ctx, s.authorization().Scope(scope), request, facts, now, historical...)
	return v, hubapi.FromFeatureError(e)
}

func (s *Service) registerCostUsageRoutes(e *echo.Echo) {
	if s.config.Hosted == nil {
		e.GET("/api/v2/organizations/:organization/monthly-budget", s.instanceMonthlyBudgetScope, s.requireInstanceAdmin())
		e.PUT("/api/v2/organizations/:organization/monthly-budget", s.instanceMonthlyBudgetScope, s.requireInstanceAdmin())
	}
	e.GET(hubapi.NativeBase+"/monthly-budget", s.getMonthlyBudget, s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator, hubapi.APIScopeAdmin))
	e.PUT(hubapi.NativeBase+"/monthly-budget", s.updateMonthlyBudget, s.RequireNativeScope(hubapi.APIScopeOperator, hubapi.APIScopeAdmin))
	hosted := ""
	if s.config.Hosted != nil {
		hosted = s.config.Hosted.OrganizationID
	}
	usagecosts.RegisterRoutes(e.Group(""), usagecosts.HTTPDeps{Service: s.costService(), Reports: s.database.costService(), Native: func(roles ...hubauth.TokenScope) echo.MiddlewareFunc {
		allowed := make([]hubapi.APIScope, len(roles))
		for i, role := range roles {
			allowed[i] = hubapi.APIScope(role)
		}
		return s.RequireNativeScope(allowed...)
	}, InstanceAdmin: s.requireInstanceAdmin(), HostedOrganization: hosted, AccessRead: s.AccessRead, Error: func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
		Scope: func(c echo.Context, admin bool) hubapi.Scope {
			scope := hubscope.NativeRequestScope(c)
			if admin {
				scope.RequireHostedAdmin = true
				c.Set("native_scope", scope)
			}
			return s.authorization().Scope(scope)
		},
		CanManage: func(c echo.Context) bool {
			return hubscope.CanManageProjectSecrets(hubscope.NativeRequestScope(c).Credential)
		},
		RefuseImport: func(c echo.Context) error {
			return s.RefusedAPIError(c, http.StatusForbidden, "forbidden", "Importing infrastructure usage requires owner or admin access", hubapi.APIErrorResponse{Code: "forbidden", Message: "Importing infrastructure usage requires owner or admin access"})
		}})
}
func (s *Service) importSpriteUsageCommand(ctx context.Context, scope hubscope.NativeScope, request spriteUsageRequest) ([]byte, error) {
	manage := hubscope.CanManageProjectSecrets(scope.Credential)
	scope.RequireHostedAdmin = true
	raw, err := s.costService().Import(ctx, s.authorization().Scope(scope), request, manage)
	return raw, hubapi.FromFeatureError(err)
}

type UsagePrice = usagecosts.Price
type UsageConfig = usagecosts.Prices

const defaultUsageCurrency = usagecosts.DefaultCurrency

func (s *Service) usagePrices() UsageConfig {
	if s.config.Usage == nil {
		return UsageConfig{Currency: defaultUsageCurrency}
	}
	return *s.config.Usage
}
