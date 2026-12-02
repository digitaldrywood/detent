package projectops

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const flySpritesToken = "fly_sprites_token"

type SpriteDeps struct {
	Repository                        tenantstore.Repository
	AccessRepository                  tenantstore.Repository
	Clock                             func() time.Time
	Logger                            *slog.Logger
	Version                           string
	BusyTimeout                       time.Duration
	HostedEnabled                     bool
	HostedPublicURL                   string
	SecretKeys                        *hubsecrets.Keyring
	SpritesHTTPClient                 *http.Client
	WorkerCancel                      func()
	GenerateToken                     func() (string, error)
	RunDetailStore                    func() attachment.DetailStore
	ContentContext                    func(ctx context.Context) context.Context
	FreshRunDetailContext             func(ctx context.Context) context.Context
	AccessRead                        func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error
	AuthorizeAccessScope              func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	RequireNativeScope                func(scopes ...hubapi.APIScope) echo.MiddlewareFunc
	NativeAPIError                    func(c echo.Context, err error, attributes ...any) error
	InvalidAPIRequest                 func(c echo.Context, err error) error
	RefusedAPIError                   func(c echo.Context, status int, code, message string, body hubapi.APIErrorResponse) error
	RecheckProjectRecordMutation      func(ctx context.Context, scope hubscope.NativeScope) error
	AuthorizedChangeRecordReceipt     func(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (json.RawMessage, bool, error)
	TenantReceiptMutation             func(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error)
	RequireFeatureRecord              func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error
	ApplyRunnerTenantUsage            func(ctx context.Context, w tenantstore.Writer, now time.Time, usageID string, create, failOnLimit bool) error
	RevokeRunnerIdentityTenant        func(ctx context.Context, w tenantstore.Writer, organization tracker.OrganizationID, runnerID, actor string, clock func() time.Time) error
	ProjectRunnerSetupDeclaration     func(ctx context.Context, scope hubscope.NativeScope) (*bool, error)
	ProjectRecordActor                func(scope hubscope.NativeScope) tenantstore.ProjectActor
	RunnerFromRoutingRecord           func(record runnerstore.RoutingRecord, now time.Time, urgent runnerstore.UrgentUpdate) runnerauth.Runner
	PrepareChangeContent              func(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error)
	ProviderWait                      func(code, message string) error
	SecretAAD                         func(organization, project, kind string) []byte
	ResolveSpritesSecret              func(ctx context.Context, db hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error)
	AuditSecretUse                    func(ctx context.Context, scope hubscope.NativeScope, version int) error
	MonthlySpriteAllowed              func(ctx context.Context, scope hubscope.NativeScope, now time.Time) (bool, error)
	CheckMonthlyBudgetBilling         func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error)
	CheckMonthlyBudgetTenant          func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error)
	MonthlyBudgetRetainsRunner        func(ctx context.Context, scope hubscope.NativeScope, machine tracker.MachineID) (bool, error)
	ReadBillingMonthlyBudgetInput     func(ctx context.Context, reader billingstore.Reader, scope hubscope.NativeScope, now time.Time) (billingstore.MonthlyBudgetInput, error)
	ReadPlacementSnapshot             func(ctx context.Context, scope hubscope.NativeScope, now time.Time, overrides []tracker.NativeCapacityCandidate) (hubrecords.PlacementSnapshot, error)
	ReadOrganizationPlacementSnapshot func(ctx context.Context, scope hubscope.NativeScope, now time.Time) (hubrecords.PlacementSnapshot, error)
	ReadPlacementRunners              func(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time) ([]hubrecords.PlacementRunner, error)
	StartSpritePoolForQueue           func(ctx context.Context, scope hubscope.NativeScope)
}

type SpriteService struct {
	deps SpriteDeps
}

func NewSprites(deps SpriteDeps) *SpriteService {
	return &SpriteService{deps: deps}
}
