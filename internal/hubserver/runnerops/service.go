package runnerops

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/changelanding"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runneradvice"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const flySpritesToken = "fly_sprites_token"

var ErrOperatorUnavailable = errors.New("operator command is unavailable")

type OperatorResolverKey struct{}

type HostedFleetLease struct {
	LeaseID    tracker.LeaseID          `json:"lease_id"`
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	Title      string                   `json:"title"`
	ProjectID  tracker.ProjectID        `json:"project_id"`
	ExpiresAt  time.Time                `json:"expires_at"`
}

type HostedRunnerCheckout struct {
	Status     string `json:"status"`
	Message    string `json:"message,omitempty"`
	FixCommand string `json:"fix_command,omitempty"`
}

type HostedFleetRunner struct {
	Lifecycle          *runnerauth.Lifecycle                      `json:"lifecycle,omitempty"`
	ProjectCheckouts   map[tracker.ProjectID]HostedRunnerCheckout `json:"project_checkouts,omitempty"`
	Sprite             *HostedFleetSprite                         `json:"sprite,omitempty"`
	Update             runnerauth.UpdateView                      `json:"update"`
	Capacity           *runnerauth.CapacityView                   `json:"capacity_configuration,omitempty"`
	Problems           []runnerauth.Problem                       `json:"problems"`
	Connectivity       *runnerauth.ConnectivitySummary            `json:"connectivity,omitempty"`
	ID                 string                                     `json:"id"`
	MachineID          string                                     `json:"machine_id"`
	DisplayName        string                                     `json:"display_name"`
	Hostname           string                                     `json:"hostname"`
	ConnectionHealth   string                                     `json:"connection_health"`
	Health             string                                     `json:"health"`
	CapacityHealth     string                                     `json:"capacity_health,omitempty"`
	State              string                                     `json:"state"`
	OS                 string                                     `json:"os"`
	Architecture       string                                     `json:"architecture"`
	AntigravityHome    string                                     `json:"antigravity_home,omitempty"`
	ClaimRefusalReason string                                     `json:"claim_refusal_reason"`
	Version            string                                     `json:"version"`
	HostCapacity       int                                        `json:"host_capacity"`
	HostUsed           int                                        `json:"host_used"`
	CapacityLimit      int                                        `json:"capacity_limit"`
	ReportedCapacity   int                                        `json:"reported_capacity"`
	ProviderCapacity   []providercapacity.View                    `json:"provider_capacity"`
	HasHeartbeat       bool                                       `json:"has_heartbeat"`
	LastHeartbeatAt    time.Time                                  `json:"last_heartbeat_at"`
	Leases             []HostedFleetLease                         `json:"leases"`
	IsolationTier      string                                     `json:"isolation_tier"`
	BackendIsolation   map[string][]string                        `json:"backend_isolation"`
	Availability       runnerauth.Availability                    `json:"availability"`
	Editable           bool                                       `json:"editable"`
	EditRefusalReason  string                                     `json:"edit_refusal_reason,omitempty"`
	CanConvertScope    bool                                       `json:"can_convert_scope"`
	CanEditProjects    bool                                       `json:"can_edit_projects"`
	Routing            *runnerauth.Routing                        `json:"routing,omitempty"`
	CheckOnly          bool                                       `json:"check_only,omitempty"`
	Revision           int64                                      `json:"revision,omitempty"`
}

type HostedFleetSprite struct {
	Name         string `json:"name"`
	Organization string `json:"organization,omitempty"`
	Status       string `json:"status"`
	CanWake      bool   `json:"can_wake"`
	WakeFailed   bool   `json:"wake_failed"`
}

type HostedFleetAllowance struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

type HostedFleetUsage struct {
	Unavailable  []string                        `json:"unavailable,omitempty"`
	WindowEndsAt string                          `json:"window_ends_at"`
	Allowances   map[string]HostedFleetAllowance `json:"allowances"`
}

type HostedProjectSpend struct {
	ProjectID string  `json:"project_id"`
	Amount    float64 `json:"amount"`
}

type HostedSpendPoint struct {
	At     string  `json:"at"`
	Amount float64 `json:"amount"`
}

type HostedSpend struct {
	Today     float64              `json:"today"`
	Window    float64              `json:"window"`
	Currency  string               `json:"currency,omitempty"`
	ByProject []HostedProjectSpend `json:"by_project"`
	Series    []HostedSpendPoint   `json:"series,omitempty"`
}

type HostedFleetResponse struct {
	RunnerNames          map[string]HostedRunnerName `json:"runner_names,omitempty"`
	Runners              []HostedFleetRunner         `json:"runners"`
	Editable             bool                        `json:"editable"`
	Usage                HostedFleetUsage            `json:"usage"`
	Spend                *HostedSpend                `json:"spend"`
	Current              string                      `json:"current"`
	MinimumRunnerVersion string                      `json:"minimum_runner_version"`
}

type HostedRunnerName struct {
	DisplayName string `json:"display_name"`
	Hostname    string `json:"hostname"`
}

type BootstrapProject struct {
	ID               string
	Name             string
	CanManageRunners bool
}

type HostedCommand struct {
	Actor     string
	Operation string
	Key       string
	Input     any
}

type LandingRenewal struct {
	Lease    leasestore.Lease
	Prepared *changelanding.Renewal
}

type Deps struct {
	Repository            tenantstore.Repository
	Clock                 func() time.Time
	Logger                *slog.Logger
	Version               string
	HostedEnabled         bool
	HasDatabase           bool
	CredentialMaintenance bool
	SecretKeys            *hubsecrets.Keyring
	SpritesHTTPClient     *http.Client
	NativeRunEvents       hubrecords.NativeRunEventParticipant
	CompactLeaseReader    bool

	AppOrganizationID func() string
	DetentVersion     func(string) string
	RunDetailStore    func() attachment.DetailStore
	PlansService      func() *hostedplans.Service

	NativeAPIError         func(c echo.Context, err error, attributes ...any) error
	InvalidAPIRequest      func(c echo.Context, err error) error
	HostedAudit            func(ctx context.Context, identity *auth.HostedIdentity, category, action, projectID string, status int) error
	HostedReadableProjects func(ctx context.Context, credential hubapi.APICredential) ([]BootstrapProject, error)
	AuthorizeAccessScope   func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	ResolveSpritesSecret   func(ctx context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error)
	AuditSecretUse         func(ctx context.Context, scope hubscope.NativeScope, keyVersion int) error
	SecretAAD              func(organization, project, kind string) []byte
	ReadRunnerHostHistory  func(ctx context.Context, organization tracker.OrganizationID, runner string, from, to time.Time) ([]runneradvice.HostHour, error)

	OperatorChat             *chatpkg.Service
	AuthorizeCatalog         func(ctx context.Context, req operatortool.Requirement) (context.Context, error)
	CatalogCredential        func(ctx context.Context) (hubapi.APICredential, error)
	ExecuteActivityRead      func(ctx context.Context, call operatortool.Call) (operatortool.Result, error)
	ExecuteAnalyticsRead     func(ctx context.Context, call operatortool.Call) (operatortool.Result, error)
	ReadInstanceHealth       func(ctx context.Context) (any, int)
	ReadNativeCapabilities   func(ctx context.Context) (any, error)
	ReadRunnerUpdate         func(ctx context.Context, scope hubscope.NativeScope, resource string) (any, error)
	ReadUrgentRunnerUpdate   func(ctx context.Context, scope hubscope.NativeScope) (any, error)
	ReadRunnerCapacity       func(ctx context.Context, scope hubscope.NativeScope, resource, backend string) (any, error)
	ReadRunnerRouting        func(ctx context.Context, scope hubscope.NativeScope, runnerID string) (runnerauth.Runner, error)
	ListRunnerRoutingData    func(ctx context.Context, organization tracker.OrganizationID, limit, offset int) ([]runnerauth.Runner, error)
	GitHubRequestCounts      func() any
	ReadHostedOperation      func(ctx context.Context, cmd HostedCommand) (json.RawMessage, bool, error)
	ClaimHostedOperation     func(ctx context.Context, cmd HostedCommand) (bool, json.RawMessage, error)
	CompleteHostedOperation  func(ctx context.Context, cmd HostedCommand, value any) (json.RawMessage, error)
	MarkUrgentRunnerUpdate   func(ctx context.Context, scope hubscope.NativeScope, change runnerupdate.UrgentChange) (any, error)
	CreateRunnerEnrollment   func(ctx context.Context, scope hubscope.NativeScope, req runnerauth.EnrollmentRequest) (any, error)
	RevokeRunnerEnrollment   func(ctx context.Context, scope hubscope.NativeScope, resource string) (any, error)
	RevokeRunnerIdentity     func(ctx context.Context, scope hubscope.NativeScope, resource string) (any, error)
	ApplyRunnerUpdate        func(ctx context.Context, scope hubscope.NativeScope, resource string, change runnerupdate.Change) (any, error)
	UpdateRunnerCapacity     func(ctx context.Context, scope hubscope.NativeScope, resource string, change runnerfleet.RunnerCapacityChange) (any, error)
	ClearCapacityOutages     func(ctx context.Context, scope hubscope.NativeScope, request runnerfleet.CapacityClearRequest) (any, error)
	UpdateRunnerRouting      func(ctx context.Context, scope hubscope.NativeScope, resource string, req runnerfleet.RunnerRoutingRequest) (any, error)
	UpdateRunnerHost         func(ctx context.Context, scope hubscope.NativeScope, resource string, change runnerauth.HostChange) (any, error)
	APITTL                   func(seconds int64) (time.Duration, error)
	PrepareLandingRenewal    func(ctx context.Context, scope hubscope.NativeScope, leaseID string, capacity int) (*LandingRenewal, error)
	ReserveLandingRenewal    func(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, p *LandingRenewal, lease leasestore.Lease, capacity int64) (int64, error)
	CheckLegacyLeaseSelector func(ctx context.Context, scope hubscope.NativeScope, leaseID tracker.LeaseID) error
	ReadAttemptRun           func(context.Context, hubrecords.TenantAttemptSnapshot) (tracker.NativeRunData, error)
	ReadNativeRunCommand     func(ctx context.Context, scope hubscope.NativeScope, cmd eventstore.RunCommand, fn func(context.Context, tenantstore.Reader) error) error
	WriteNativeRunCommand    func(ctx context.Context, scope hubscope.NativeScope, cmd eventstore.RunCommand, fn func(context.Context, tenantstore.Writer) error) error
	ValidateHumanLease       func(ctx context.Context, r tenantstore.Reader, authority *hubrecords.NativeLeaseAuthority) error
	ValidateNativeRunEvent   func(request tracker.NativeRunEvent) error
	ValidateDetailReference  func(ctx context.Context, store attachment.DetailStore, organization tracker.OrganizationID, ref attachment.ArchiveReference, expected []byte) error
	AttemptFailureSummary    func(data tracker.NativeRunData, status string) *leasestore.AttemptFailure
	NativeRunCleanupRequired func(run tracker.NativeRunData) bool
	LeaseReleasedTenant      func(ctx context.Context, w tenantstore.Writer, leaseID string, fencingToken int64, reason string) error
	SignalNativeDispatch     func(scope hubscope.NativeScope)
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}
