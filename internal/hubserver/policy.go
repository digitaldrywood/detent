package hubserver

import (
	"context"
	"errors"
	"time"

	"github.com/labstack/echo/v4"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policyapi"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type tenantPolicyCommandReceipt = policyapi.CommandReceipt
type projectPolicyRead = policyapi.ProjectPolicyRead

func (s *Service) policyAPIService() *policyapi.Service {
	return policyapi.New(policyapi.Deps{
		Repository:        func() tenantstore.Repository { return s.config.TenantRepository },
		AccessRepository:  func() tenantstore.Repository { return s.config.AccessRepository },
		Clock:             func() time.Time { return s.config.Clock() },
		RunDetailStore:    s.RunDetailStore,
		RunDetailStoreFor: s.runDetailStoreFor,
		NativeAPIError: func(c echo.Context, err error) error {
			return s.NativeAPIError(c, err)
		},
		InvalidAPIRequest:   s.InvalidAPIRequest,
		ReadProjectMetadata: s.ReadProjectMetadata,
		ProjectEffectiveModel: func(ctx context.Context, settings projectstore.Settings) (workflowconfig.ModelSelection, error) {
			resolved, err := s.projectRecordModel(ctx, settings)
			if err != nil {
				return workflowconfig.ModelSelection{}, err
			}
			return resolved.Effective, nil
		},
		ProjectWorkflowMarkdown:         s.projectWorkflowMarkdown,
		AuthorizeAccessScope:            s.AuthorizeAccessScope,
		ChargeProjectCommand:            s.chargeProjectCommand,
		ChangeRecordReceipt:             s.changeRecordReceipt,
		ValidateApprovedWorkflowContent: validateApprovedWorkflowContent,
		ProjectOperationID:              projectOperationID,
	})
}

func (s *Service) getProjectPolicy(c echo.Context) error {
	return s.policyAPIService().GetProjectPolicy(c)
}

func (s *Service) tenantProjectPolicyRead(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, approval policy.Approval, limit int, after string) (projectPolicyRead, error) {
	return s.policyAPIService().TenantProjectPolicyRead(ctx, organization, project, approval, limit, after)
}

func (s *Service) projectPolicyDescriptor(ctx context.Context, content *eventstore.Content, organization tracker.OrganizationID, project tracker.ProjectID, revision policystore.Revision) (policy.Descriptor, error) {
	return s.policyAPIService().ProjectPolicyDescriptor(ctx, content, organization, project, revision)
}

func (s *Service) ReadTenantProjectPolicy(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (policy.Approval, error) {
	return s.policyAPIService().ReadTenantProjectPolicy(ctx, organization, project)
}

func (s *Service) readTenantProjectPolicyRevision(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (policy.Approval, policystore.Revision, error) {
	return s.policyAPIService().ReadTenantProjectPolicyRevision(ctx, organization, project)
}

func (s *Service) decodeTenantProjectPolicy(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, revision policystore.Revision) (policy.Approval, error) {
	return s.policyAPIService().DecodeTenantProjectPolicy(ctx, organization, project, revision)
}

func (s *Service) approveProjectPolicy(c echo.Context) error {
	return s.policyAPIService().ApproveProjectPolicy(c)
}

func (s *Service) approveTenantProjectPolicy(ctx context.Context, scope hubscope.NativeScope, actor string, change policy.Change) (policy.Approval, error) {
	return s.policyAPIService().ApproveTenantProjectPolicyWithReceipt(ctx, scope, actor, change, nil)
}

func (s *Service) approveTenantProjectPolicyWithReceipt(ctx context.Context, scope hubscope.NativeScope, actor string, change policy.Change, command *tenantPolicyCommandReceipt) (policy.Approval, error) {
	return s.policyAPIService().ApproveTenantProjectPolicyWithReceipt(ctx, scope, actor, change, command)
}

func (s *Service) observeProjectPolicy(c echo.Context) error {
	return s.policyAPIService().ObserveProjectPolicy(c)
}

func (s *Service) observeTenantProjectPolicy(ctx context.Context, scope hubscope.NativeScope, credential hubapi.APICredential, reporter string, observation policy.Observation) error {
	return s.policyAPIService().ObserveTenantProjectPolicy(ctx, scope, credential, reporter, observation)
}

func (s *Service) tenantProjectPolicyRevisionForDescriptor(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, descriptor policy.Descriptor, content *eventstore.Content) (policystore.Revision, bool, error) {
	return s.policyAPIService().RevisionForDescriptor(ctx, organization, project, descriptor, content)
}

func (s *Service) revokeProjectPolicy(c echo.Context) error {
	return s.policyAPIService().RevokeProjectPolicy(c)
}

func defaultChangeReviewPolicy(descriptor policy.Descriptor) tracker.ChangeReviewPolicy {
	return policyapi.DefaultChangeReviewPolicy(descriptor)
}

func followsRepositoryGate(rules tracker.ChangeReviewPolicy) bool {
	return policyapi.FollowsRepositoryGate(rules)
}

func sameTenantProjectPolicyRevisionContent(left, right policystore.Revision) bool {
	return policyapi.SameRevisionContent(left, right)
}

func sameProjectPolicySnapshot(current, planned policystore.Revision) bool {
	return policyapi.SameSnapshot(current, planned)
}

func (d *database) policyContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, hubrecords.ProjectPolicyCacheContextKey{}, &d.policies)
}

func (s *Service) policyCacheMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx := s.database.policyContext(c.Request().Context())
		c.SetRequest(c.Request().WithContext(s.database.postgres.WithProjectWorkflows(ctx)))
		return next(c)
	}
}

func (d *database) leasePolicyID(ctx context.Context, lease tracker.LeaseID) (string, error) {
	if d.postgres == nil || d.hostedOrganization == "" {
		return "", hubapi.NativeWorkItemStorageUnavailable()
	}
	var id string
	err := d.postgres.ReadTenant(ctx, d.hostedOrganization, corestore.Serving, func(reader tenantstore.Reader) error {
		record, err := reader.LeasePolicy(ctx, lease)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		id = record.PolicyID
		return nil
	})
	return id, err
}
