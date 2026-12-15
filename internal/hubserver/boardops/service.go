package boardops

import (
	"context"
	"log/slog"
	"net/url"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemchange"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemread"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type StreamSubscription struct {
	PageSize     int
	Sequence     int64
	Initial      bool
	GrantVersion string
	Params       url.Values
	Enqueue      func(sequence int64, event, data string) bool
}

type WorkBoardView struct {
	Projects     []boardview.Project       `json:"projects"`
	Cards        []tracker.NativeBoardCard `json:"cards"`
	Lanes        []boardview.Lane          `json:"lanes"`
	GrantVersion string                    `json:"grant_version"`
	Compact      *boardview.CompactBoard   `json:"-"`
}

type WorkBoardRequest struct {
	state    boardview.SavedViewState
	projects []tracker.ProjectID
	items    []tracker.NativeWorkItemID
	lanes    boardview.Lanes
	cursor   string
	Budget   int
	params   url.Values
}

type Deps struct {
	TenantRepository tenantstore.Repository
	AccessRepository tenantstore.Repository
	Clock            func() time.Time
	Logger           *slog.Logger
	SecretKeys       *hubsecrets.Keyring
	Hosted           bool
	AccessCache      *AccessCache

	AppOrganizationID                  func() string
	AuthorizeAccessScope               func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	RequireRunnerAdministration        func(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope) error
	AccessAuthority                    func(scope hubscope.NativeScope, write bool) accessstore.Authority
	ProjectAccessFilter                func(credential hubapi.APICredential, project, after tracker.ProjectID, limit int) accessstore.ProjectAccessFilter
	GrantedAccessProjects              func(ctx context.Context, r accessstore.Reader, org tracker.OrganizationID, credential hubapi.APICredential, rows []accessstore.ProjectAccess) ([]accessstore.ProjectAccess, error)
	RunDetailStore                     func() attachment.DetailStore
	RunDetailStoreFor                  func(ctx context.Context) attachment.DetailStore
	RunDetailContext                   func(ctx context.Context) context.Context
	RequestDetails                     func(ctx context.Context) context.Context
	PrefetchDetails                    func(ctx context.Context, org string, refs []attachment.ArchiveReference)
	NativeAPIError                     func(c echo.Context, err error) error
	NativeReadQuery                    func(c echo.Context) (url.Values, error)
	ReadNativePageLimit                func(ctx context.Context, scope hubscope.NativeScope, path string, params url.Values, maximum, defaultLimit int) (int, workpage.Cursor, []byte, error)
	WorkItemReader                     func() workitemread.Reader
	HydrateWorkItemRecord              func(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	HydrateWorkItemActorNames          func(ctx context.Context, organization tracker.OrganizationID, issues []*tracker.NativeIssue) error
	HydrateWorkItemRelationshipFacts   func(ctx context.Context, scope hubscope.NativeScope, issue *tracker.NativeIssue) error
	RelationshipProjectAccess          func(ctx context.Context, scope hubscope.NativeScope, visible map[tracker.ProjectID]bool) (map[tracker.ProjectID]bool, error)
	NativeIssueResponse                func(issue tracker.NativeIssue) tracker.NativeIssue
	ReadRuntimeAdmissionTenant         func(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, evidence *tracker.NativeRuntimeEvidence, supplied []tracker.NativeAdmissionContext) error
	HydrateChangeSummaryPolicy         func(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, rows hubrecords.CurrentChangePolicyRows) (hubrecords.ChangeVersionApproval, error)
	HydrateCurrentChangeDetailWithFact func(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, change eventstore.Change, version *eventstore.Version, policy hubrecords.CurrentChangePolicyRows, now time.Time, facts *tenantstore.BoardChangeRows, approval *hubrecords.ChangeVersionApproval, workload corestore.Workload) (tracker.ChangeDetail, error)
	SelectedChangeDetail               func(ctx context.Context, scope hubscope.NativeScope, item, id string, now time.Time) (tracker.ChangeDetail, error)
	ReadableOrganizationSlug           func(ctx context.Context) (string, error)
	PrepareAttemptClaimFacts           func(ctx context.Context, snapshot hubrecords.TenantAttemptSnapshot) (leasestore.AttemptClaimFacts, error)
	HydrateNativeAttemptTenant         func(ctx context.Context, snapshot hubrecords.TenantAttemptSnapshot, now time.Time) (tracker.NativeAttempt, error)
	RecordedAttemptIdentity            func(attempt leasestore.Attempt, runtime bool) (*tracker.NativeExecutionIdentity, bool)
	AttemptDisplayIdentity             func(attempt tracker.NativeAttempt) *tracker.NativeExecutionIdentity
	PrepareNativeIssueChange           func(snapshot workitemchange.Snapshot, issue *tracker.NativeIssue)
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}
