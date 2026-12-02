package githubimport

import (
	"context"
	"encoding/json"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/githubcontract"
	"github.com/digitaldrywood/detent/internal/hubserver/githubhosted"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	Repository       tenantstore.Repository
	Organization     tracker.OrganizationID
	Ready            bool
	ImportBackend    githubcontract.ImportBackend
	OutboxBackend    githubcontract.OutboxBackend
	Details          func() attachment.DetailStore
	Now              func() time.Time
	Jitter           func() float64
	LinkedSourceBase string
	HostedBindingErr error

	HasPlans       func() bool
	Entitlement    func(ctx context.Context, r tenantstore.Reader, now time.Time) (hostedplans.HostedEntitlement, error)
	RequireFeature func(ctx context.Context, r tenantstore.Reader, feature string, now time.Time) error

	RecheckMutation               func(ctx context.Context, scope hubscope.NativeScope) error
	ReadReceipt                   func(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (json.RawMessage, bool, error)
	Mutate                        func(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error)
	AuthorizeAccessScope          func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	AuthorizeWorkItemScope        func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope) error
	ConfigurationRequestAuthority func(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time, operation string) error
	AuthorizeAttachmentLease      func(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, row corestore.WorkItem, command tracker.Mutation) error

	ReadProjectMetadata     func(ctx context.Context, scope hubscope.NativeScope) (projectstore.Metadata, error)
	ReadProjectRecord       func(ctx context.Context, scope hubscope.NativeScope) (projectstore.Record, error)
	ProjectWorkflow         func(ctx context.Context, record projectstore.Record) (string, error)
	ReadTenantProjectPolicy func(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (policy.Approval, error)

	ReadWorkItem            func(ctx context.Context, scope hubscope.NativeScope, id string) (corestore.WorkItem, eventstore.CollaborationVersion, error)
	HydrateWorkItem         func(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	HydrateCanonical        func(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	PrepareWorkItemFields   func(ctx context.Context, organization tracker.OrganizationID, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemRecordFields, error)
	ValidateWorkItemFiling  func(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan) (policystore.Revision, bool, error)
	PrepareLinkedComment    func(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, imported tracker.GitHubIssueComment, sequence int64, now time.Time) (hubrecords.LinkedIssueCommentPlan, error)
	CreateNativeIssue       func(ctx context.Context, scope hubscope.NativeScope, request tracker.CreateIssue) (json.RawMessage, error)
	ApplyLinkedIssue        func(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) (json.RawMessage, error)
	TransitionNativeIssue   func(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.Transition) (json.RawMessage, error)
	ObserveScheduledRepair  func(ctx context.Context, scope hubscope.NativeScope, snapshot tracker.GitHubIssueSnapshot) *hubscope.NativeScheduledRepair
	ResolveOperatorAuth     func(ctx context.Context, identity operatortool.Identity, origin string) (operatortool.Authority, error)
	ProjectScopeFromContext func(ctx context.Context) (hubscope.NativeScope, error)
	ReadNativeRuntime       func(ctx context.Context, scope hubscope.NativeScope, item, attemptID string, admission ...tracker.NativeAdmissionContext) (tracker.NativeRuntimeEvidence, error)

	ProjectOperationID       func(scope hubscope.NativeScope, method, suffix string) string
	NativeIssueCreationOp    func(scope hubscope.NativeScope) string
	NativeIntegrationActor   func(principalID string) *tracker.Actor
	ValidateLinkedSnapshot   func(snapshot tracker.GitHubIssueSnapshot) error
	ValidateImportProvenance func(provenance *tracker.Provenance) error
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}

func (s *Service) importRecords() githubhosted.ImportRecords {
	return githubhosted.ImportRecords{Repository: s.deps.Repository, Details: s.deps.Details}
}

func (s *Service) ReadImportRecord(ctx context.Context, scope hubscope.NativeScope, id string) (githubhosted.Import, error) {
	return s.importRecords().Read(ctx, scope, id)
}

func (s *Service) ListImportRecords(ctx context.Context, scope hubscope.NativeScope, id string, after int64, limit int) ([]projectstore.GitHubImportRecord, error) {
	return s.importRecords().List(ctx, scope, id, after, limit)
}

func (s *Service) DecodeImportRecord(ctx context.Context, row projectstore.GitHubImportRecord) (githubcontract.GitHubImportRecord, error) {
	return s.importRecords().Decode(ctx, row)
}
