package githubimport

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/githubcontract"
	"github.com/digitaldrywood/detent/internal/hubserver/githubhosted"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type PlanAccess interface {
	HasPlans() bool
	HostedEntitlement(ctx context.Context, r tenantstore.Reader, now time.Time) (hostedplans.HostedEntitlement, error)
	RequireFeature(ctx context.Context, r tenantstore.Reader, feature string, now time.Time) error
}

type Authorizer interface {
	RecheckProjectRecordMutation(ctx context.Context, scope hubscope.NativeScope) error
	AuthorizedChangeRecordReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (json.RawMessage, bool, error)
	TenantReceiptMutation(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error)
	AuthorizeAccessScope(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	AuthorizeWorkItemRecordScope(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope) error
	ConfigurationRequestAuthority(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time, operation string) error
	AuthorizeAttachmentCommentLease(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, row corestore.WorkItem, command tracker.Mutation) error
	ResolveOperatorChatAuthority(ctx context.Context, identity operatortool.Identity, origin string) (operatortool.Authority, error)
	ProjectScopeFromContext(ctx context.Context) (hubscope.NativeScope, error)
}

type ProjectReader interface {
	ReadProjectMetadata(ctx context.Context, scope hubscope.NativeScope) (projectstore.Metadata, error)
	ReadProjectRecord(ctx context.Context, scope hubscope.NativeScope) (projectstore.Record, error)
	ProjectRecordWorkflow(ctx context.Context, record projectstore.Record) (string, error)
	ReadTenantProjectPolicy(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (policy.Approval, error)
}

type WorkItemOps interface {
	RunDetailStore() attachment.DetailStore
	ReadWorkItemRecord(ctx context.Context, scope hubscope.NativeScope, id string) (corestore.WorkItem, eventstore.CollaborationVersion, error)
	HydrateWorkItemRecord(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	HydrateCanonicalWorkItemRecord(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	PrepareWorkItemFields(ctx context.Context, organization tracker.OrganizationID, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemRecordFields, error)
	ValidateWorkItemRecordFilingTenant(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan) (policystore.Revision, bool, error)
	PrepareLinkedIssueComment(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, imported tracker.GitHubIssueComment, sequence int64, now time.Time) (hubrecords.LinkedIssueCommentPlan, error)
	CreateNativeIssueCommand(ctx context.Context, scope hubscope.NativeScope, request tracker.CreateIssue) (json.RawMessage, error)
	ApplyLinkedIssueRecord(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) (json.RawMessage, error)
	TransitionNativeIssueTenant(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.Transition) (json.RawMessage, error)
	ObserveImportedScheduledRepair(ctx context.Context, scope hubscope.NativeScope, snapshot tracker.GitHubIssueSnapshot) *hubscope.NativeScheduledRepair
	ReadNativeRuntime(ctx context.Context, scope hubscope.NativeScope, item, attemptID string, admission ...tracker.NativeAdmissionContext) (tracker.NativeRuntimeEvidence, error)
}

type Deps struct {
	Repository       tenantstore.Repository
	Organization     tracker.OrganizationID
	Ready            bool
	ImportBackend    githubcontract.ImportBackend
	OutboxBackend    githubcontract.OutboxBackend
	Now              func() time.Time
	Jitter           func() float64
	LinkedSourceBase string
	HostedBindingErr error
	Plans            PlanAccess
	Auth             Authorizer
	Projects         ProjectReader
	WorkItems        WorkItemOps
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}

func (s *Service) importRecords() githubhosted.ImportRecords {
	var details func() attachment.DetailStore
	if s.deps.WorkItems != nil {
		details = s.deps.WorkItems.RunDetailStore
	}
	return githubhosted.ImportRecords{Repository: s.deps.Repository, Details: details}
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

func projectOperationID(scope hubscope.NativeScope, method, suffix string) string {
	path := "/api/v2/organizations/" + string(scope.Organization) + "/projects"
	if scope.Project != "" {
		path += "/" + string(scope.Project)
	}
	return method + " " + path + suffix
}

func nativeIssueCreationOperation(scope hubscope.NativeScope) string {
	return "POST /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items"
}

func nativeIntegrationActor(principalID string) *tracker.Actor {
	return &tracker.Actor{Kind: "integration", PrincipalID: principalID}
}

func ValidateImportProvenance(provenance *tracker.Provenance) error {
	if provenance.Provider != "github" {
		return hubapi.NativePublicInvalid("GitHub import source is invalid")
	}
	return ValidateSourceProvenance(provenance)
}

func ValidateSourceProvenance(provenance *tracker.Provenance) error {
	if strings.TrimSpace(provenance.ExternalID) == "" || len(provenance.ExternalID) > 200 || strings.TrimSpace(provenance.AuthorID) == "" || len(provenance.AuthorID) > 200 || len(provenance.AuthorDisplayName) > 200 {
		return hubapi.NativePublicInvalid("Import source and author are invalid")
	}
	if provenance.CreatedAt.IsZero() || provenance.UpdatedAt.Before(provenance.CreatedAt) || provenance.ObservedAt.Before(provenance.UpdatedAt) {
		return hubapi.NativePublicInvalid("Import timestamps are invalid")
	}
	return nil
}

func ValidateLinkedIssueSnapshot(snapshot tracker.GitHubIssueSnapshot) error {
	if err := hubrecords.ValidateNativeContent(snapshot.Title, snapshot.Body, nil, nil, nil); err != nil {
		return err
	}
	if err := ValidateImportProvenance(&snapshot.Provenance); err != nil {
		return err
	}
	seen := make(map[string]bool, len(snapshot.Comments))
	for _, comment := range snapshot.Comments {
		if err := ValidateImportProvenance(&comment.Provenance); err != nil {
			return err
		}
		if len(comment.Body) > 64<<10 || seen[comment.Provenance.ExternalID] {
			return hubapi.NativePublicInvalid("Intake discussion contains an oversized or duplicate comment")
		}
		seen[comment.Provenance.ExternalID] = true
	}
	return nil
}
