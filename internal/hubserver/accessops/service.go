package accessops

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatoradmin"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type MemberGrant = operatoradmin.ProjectGrant

type MemberView struct {
	ID                string        `json:"id"`
	UserID            string        `json:"user_id"`
	Email             string        `json:"email"`
	Name              string        `json:"name,omitempty"`
	ProfilePictureURL string        `json:"profile_picture_url,omitempty"`
	NeverSignedIn     bool          `json:"never_signed_in"`
	Role              string        `json:"role"`
	Status            string        `json:"status"`
	Grants            []MemberGrant `json:"grants"`
}

type InvitationView struct {
	ID        string        `json:"id"`
	Email     string        `json:"email"`
	Role      string        `json:"role"`
	CreatedAt string        `json:"created_at"`
	ExpiresAt string        `json:"expires_at"`
	Grants    []MemberGrant `json:"grants"`
}

type MembersResponse struct {
	Roles       []auth.OrganizationRole `json:"roles"`
	MemberCount int                     `json:"member_count"`
	Members     []MemberView            `json:"members"`
	Invitations []InvitationView        `json:"invitations"`
}

type APIKey struct {
	Kind          string                     `json:"kind"`
	ProjectAccess hubapi.HostedProjectAccess `json:"project_access"`
	ID            string                     `json:"id"`
	Name          string                     `json:"name"`
	Scope         apikey.Scope               `json:"scope"`
	Expiry        *string                    `json:"expires_at"`
	CreatedAt     string                     `json:"created_at"`
	RevokedAt     *string                    `json:"revoked_at,omitempty"`
	Fingerprint   string                     `json:"fingerprint"`
	Revoked       bool                       `json:"revoked"`
	Projects      []string                   `json:"project_ids"`
}

type SecretStatus struct {
	Kind             string
	Present          bool
	OrganizationSlug string
	KeyVersion       int
}

type SecretCursor struct {
	ProjectID tracker.ProjectID
	Kind      string
}

type HostedCommand struct {
	Actor     string
	Operation string
	Key       string
	Input     any
}

type AccountReceipt struct {
	Kind  string
	Retry string
}

type PlanEntitlement struct {
	InvitationSeconds int64
	MemberAllowance   int64
}

type NativeOrganization struct {
	ID   tracker.OrganizationID
	Name string
	Slug string
}

type Deps struct {
	Repository               tenantstore.Repository
	Organization             tracker.OrganizationID
	Clock                    func() time.Time
	Logger                   *slog.Logger
	BusyTimeout              time.Duration
	SecretKeys               *hubsecrets.Keyring
	SpritesHTTPClient        *http.Client
	CredentialMaintenance    bool
	Hosted                   *hostedplans.HostedConfig
	OrganizationBase         string
	FlySpritesToken          string
	ErrHostedDatabaseBinding error

	AuthorizeScope          func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	AccessAuthority         func(scope hubscope.NativeScope, write bool) accessstore.Authority
	HostedMutationIdentity  func(ctx context.Context, credential hubapi.APICredential) (auth.HostedIdentity, auth.Membership, error)
	HostedMemberIdentity    func(ctx context.Context, member auth.Membership, emails map[string]string) (MemberView, error)
	HostedMemberResponse    func(ctx context.Context, member auth.Membership) (MemberView, error)
	HostedMemberByID        func(ctx context.Context, credential hubapi.APICredential, id string) (auth.Membership, error)
	HostedManagedMember     func(ctx context.Context, credential hubapi.APICredential, id string, removingOwner bool) (auth.Membership, error)
	HostedGrant             func(ctx context.Context, credential hubapi.APICredential, user, project string, write, runner, revoke bool) error
	HostedKeyCredential     func(ctx context.Context, credential hubapi.APICredential) (hubapi.APICredential, error)
	ResolveProjectAccess    func(access hubapi.HostedProjectAccess, projects []string) (hubapi.HostedProjectAccess, string)
	ValidAPIScope           func(scope hubapi.APIScope) bool
	GenerateToken           func() (string, error)
	NewTokenID              func() string
	NewCursorSecret         func(organization tracker.OrganizationID) (accessstore.Secret, accessstore.SecretAudit, error)
	RunDetailStore          func() attachment.DetailStore
	DecodeAccountFields     func(event string) AccountReceipt
	ClaimHostedOperation    func(ctx context.Context, cmd HostedCommand) (bool, json.RawMessage, error)
	AbandonHostedOperation  func(ctx context.Context, cmd HostedCommand)
	CompleteHostedOperation func(ctx context.Context, cmd HostedCommand, value any) (json.RawMessage, error)
	ReserveInvitationSeat   func(ctx context.Context, credential hubapi.APICredential, email string) (bool, error)
	PlanEntitlement         func(ctx context.Context, now time.Time) (PlanEntitlement, error)
	SecretActor             func(scope hubscope.NativeScope) string
	ValidateSpritesToken    func(ctx context.Context, client *http.Client, token []byte) (string, []byte, func(context.Context), error)
	FallbackSpritesSecret   func(ctx context.Context, db hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error)
	APIBearerToken          func(c echo.Context) (string, error)
	AuthenticateAPIRequest  func(c echo.Context) (hubapi.APICredential, int, error)
	NativeAPIError          func(c echo.Context, err error) error
	HostedJSONError         func(c echo.Context, status int, message string) error
	HostedAudit             func(ctx context.Context, identity *auth.HostedIdentity, event, route, project string, status int) error
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	if deps.BusyTimeout <= 0 {
		deps.BusyTimeout = hubapi.DefaultCleanupBudget
	}
	return &Service{deps: deps}
}

func (s *Service) read(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
	if s.deps.Repository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.deps.Repository.ReadTenant(ctx, organization, corestore.WorkloadOr(ctx, corestore.Serving), fn)
}

func (s *Service) write(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Writer) error) error {
	if s.deps.Repository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.deps.Repository.WriteTenant(ctx, organization, corestore.WorkloadOr(ctx, corestore.Serving), fn)
}

func NativeUnavailable(message string) error {
	return &hubapi.NativeError{Code: "unavailable", Message: message, Status: 503}
}
