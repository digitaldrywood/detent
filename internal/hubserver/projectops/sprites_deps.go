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
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

const flySpritesToken = "fly_sprites_token"

type SpriteAPI interface {
	RequireNativeScope(scopes ...hubapi.APIScope) echo.MiddlewareFunc
	NativeAPIError(c echo.Context, err error, attributes ...any) error
	InvalidAPIRequest(c echo.Context, err error) error
	RefusedAPIError(c echo.Context, status int, code, reason string, response any, attributes ...any) error
}

type SpriteAuthorizer interface {
	AuthorizeAccessScope(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	RecheckProjectRecordMutation(ctx context.Context, scope hubscope.NativeScope) error
	AuthorizedChangeRecordReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (json.RawMessage, bool, error)
	TenantReceiptMutation(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error)
	RequireFeatureRecord(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error
	ProjectRecordActor(scope hubscope.NativeScope) tenantstore.ProjectActor
}

type SpriteSecrets interface {
	ResolveSpritesSecret(ctx context.Context, db hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error)
	AuditSecretUse(ctx context.Context, scope hubscope.NativeScope, version int) error
}

type SpriteBudget interface {
	MonthlySpriteAllowed(ctx context.Context, scope hubscope.NativeScope, now time.Time) (bool, error)
	CheckMonthlyBudgetBilling(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error)
	CheckMonthlyBudgetTenant(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error)
	MonthlyBudgetRetainsRunner(ctx context.Context, scope hubscope.NativeScope, machine tracker.MachineID) (bool, error)
	ReadBillingMonthlyBudgetInput(ctx context.Context, reader billingstore.Reader, scope hubscope.NativeScope, now time.Time) (billingstore.MonthlyBudgetInput, error)
}

type SpritePlacement interface {
	ReadPlacementSnapshot(ctx context.Context, scope hubscope.NativeScope, now time.Time, overrides []tracker.NativeCapacityCandidate) (hubrecords.PlacementSnapshot, error)
	ReadOrganizationPlacementSnapshot(ctx context.Context, scope hubscope.NativeScope, now time.Time) (hubrecords.PlacementSnapshot, error)
	ReadPlacementRunners(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time) ([]hubrecords.PlacementRunner, error)
}

type SpriteRuntime interface {
	AccessRead(ctx context.Context, organization tracker.OrganizationID, read func(tenantstore.Reader) error) error
	GenerateToken() (string, error)
	RunDetailStore() attachment.DetailStore
	ContentContext(ctx context.Context) context.Context
	PrepareChangeContent(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error)
	ApplyRunnerTenantUsage(ctx context.Context, w billingstore.Writer, now time.Time, usageID string, create, failOnLimit bool) error
	ProjectRunnerSetupDeclaration(ctx context.Context, scope hubscope.NativeScope) (*bool, error)
	RunnerFromRoutingRecord(record runnerstore.RoutingRecord, now time.Time, urgent runnerstore.UrgentUpdate) runnerauth.Runner
	ProviderWait(code, message string) error
	StartSpritePoolForQueue(ctx context.Context, scope hubscope.NativeScope)
}

type SpriteDeps struct {
	Repository          tenantstore.Repository
	AccessRepository    tenantstore.Repository
	Clock               func() time.Time
	Logger              *slog.Logger
	Version             string
	HostedEnabled       bool
	HostedPublicURL     string
	SecretKeys          *hubsecrets.Keyring
	SpritesHTTPClient   *http.Client
	SigningKeyAuthority func(ctx context.Context, host, account string) signing.SigningKeyAuthority
	API                 SpriteAPI
	Auth                SpriteAuthorizer
	Secrets             SpriteSecrets
	Budget              SpriteBudget
	Placement           SpritePlacement
	Runtime             SpriteRuntime
}

type SpriteService struct {
	deps SpriteDeps
}

func NewSprites(deps SpriteDeps) *SpriteService {
	return &SpriteService{deps: deps}
}

func (s *SpriteService) WithSigningKeyAuthority(authority func(ctx context.Context, host, account string) signing.SigningKeyAuthority) *SpriteService {
	copied := *s
	copied.deps.SigningKeyAuthority = authority
	return &copied
}

func (s *SpriteService) accessRead(ctx context.Context, organization tracker.OrganizationID, read func(tenantstore.Reader) error) error {
	return s.deps.Runtime.AccessRead(ctx, organization, read)
}
