package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/credits"

	"github.com/digitaldrywood/detent/internal/hubserver/sprites"

	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"

	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"

	"github.com/digitaldrywood/detent/internal/runnerauth"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/runner"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/artifact/cataloghub"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations/contenthttp"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations/contentrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/threads"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) registerArtifactRoutes(e *echo.Echo) {
	read := s.RequireNativeScope(hubapi.APIScopeOperator, hubapi.APIScopeWorker)
	e.PUT(hubapi.NativeBase+"/artifact-services/:service", s.bindArtifactService, s.RequireNativeScope(hubapi.APIScopeAdmin))
	e.GET(hubapi.NativeBase+"/artifact-services", s.artifactServices, read)
	e.POST(hubapi.NativeBase+"/artifact-services/:service/receipts", s.artifactReceipt, read)
	e.POST(hubapi.NativeBase+"/artifact-services/:service/authorize", s.authorizeArtifactRead, read)
	e.POST(hubapi.NativeBase+"/work-items/:item/artifact-authority", s.authorizeArtifactUpload, s.RequireNativeScope(hubapi.APIScopeWorker))
	e.GET(hubapi.NativeBase+"/work-items/:item/artifacts", s.artifactReferences, read)
	e.GET(hubapi.NativeBase+"/work-items/:item/artifacts/:artifact/revisions/:revision", s.getArtifactReference, read)
	e.POST(hubapi.NativeBase+"/work-items/:item/artifacts/:artifact/access", s.artifactReadGrant, read)
}

func (s *Service) artifactPublisherToken(ctx context.Context, scope hubscope.NativeScope, service string) (id string, err error) {
	if s.config.TenantRepository == nil {
		return "", hubapi.NativeWorkItemStorageUnavailable()
	}
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		binding, err := r.ArtifactService(ctx, scope.Project, service)
		id = binding.PublisherTokenID
		return err
	})
	return id, err
}

func (s *Service) readArtifactReferences(ctx context.Context, scope hubscope.NativeScope, item, attemptID string) ([]artifact.Reference, error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	row, _, err := s.ReadWorkItemRecord(ctx, scope, item)
	if err != nil {
		return nil, err
	}
	if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
		return nil, hubapi.NativeNotFound()
	}
	var refs []artifact.Reference
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		if attemptID != "" {
			refs, err = r.ArtifactReferencesByAttempt(ctx, scope.Project, tracker.NativeWorkItemID(item), attemptID, 64)
			return err
		}
		refs, err = r.ArtifactReferences(ctx, scope.Project, tracker.NativeWorkItemID(item), 64)
		return err
	})
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	for i := range refs {
		if !s.config.Clock().Before(refs[i].ExpiresAt) {
			refs[i].Availability = "expired"
		}
	}
	return refs, nil
}

func (s *Service) readArtifactPendingUploads(ctx context.Context, scope hubscope.NativeScope, item, attemptID string) ([]artifact.PendingUpload, error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	row, _, err := s.ReadWorkItemRecord(ctx, scope, item)
	if err != nil {
		return nil, err
	}
	if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
		return nil, hubapi.NativeNotFound()
	}
	var uploads []artifact.PendingUpload
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		uploads, err = r.ArtifactPendingUploadsByAttempt(ctx, scope.Project, tracker.NativeWorkItemID(item), attemptID, s.config.Clock(), 64)
		return err
	})
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	return uploads, nil
}

func (s *Service) hostedArtifactReader(c echo.Context, principal, sessionHash string) (hubapi.APICredential, error) {
	ctx := c.Request().Context()
	if sessionHash == "" {
		scope := hubscope.NativeRequestScope(c)
		var stored accessstore.Credential
		err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			stored, err = r.AccessCredential(ctx, principal)
			if err != nil {
				return err
			}
			member, err := r.AccessCredentialHasMember(ctx, principal)
			if err != nil {
				return err
			}
			if member {
				return auth.ErrHostedIdentity
			}
			return nil
		})
		if err != nil {
			return hubapi.APICredential{}, err
		}
		credential, _, err := s.authenticateTenantAPIHash(ctx, scope.Organization, stored.Hash, "", "")
		if err != nil || credential.ID != principal {
			return hubapi.APICredential{}, auth.ErrHostedIdentity
		}
		return credential, nil
	}
	session, err := s.WebSession(ctx, sessionHash, s.config.Clock())
	if err != nil {
		return hubapi.APICredential{}, err
	}
	if s.config.Hosted.SharedEntry == nil && hostedplans.EmailListed(s.config.Hosted.StaffEmails, session.Email) && (session.Identity == nil || session.Identity.SupportActor == "") {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	credential, _, err := s.hostedSessionCredential(ctx, session, sessionHash)
	if err != nil || credential.ID != principal {
		return hubapi.APICredential{}, auth.ErrHostedIdentity
	}
	scope := hubscope.NativeRequestScope(c)
	scope.Credential = credential
	if s.config.TenantRepository == nil {
		return hubapi.APICredential{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	if err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		return s.AuthorizeAccessScope(ctx, r, scope, false)
	}); err != nil {
		return hubapi.APICredential{}, err
	}
	return credential, s.hostedAudit(ctx, session.Identity, "action", c.Request().Method+" "+c.Path(), string(scope.Project), 0)
}

func (s *Service) artifactServicesCommand(ctx context.Context, scope hubscope.NativeScope) (result []artifact.Binding, err error) {
	if s.config.TenantRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		result, err = r.ArtifactServices(ctx, scope.Project)
		return err
	})
	for i := range result {
		result[i].PublisherTokenID = ""
	}
	return result, hubapi.ProjectRecordError(err)
}

func (s *Service) artifactReadGrantCommand(ctx context.Context, scope hubscope.NativeScope, item, artifactID string, revision int64, now time.Time) (artifact.Grant, error) {
	if s.config.TenantRepository == nil {
		return artifact.Grant{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.artifactReadGrantTenant(ctx, scope, item, artifactID, revision, now)
}

func (s *Service) artifactReferenceCommand(ctx context.Context, scope hubscope.NativeScope, item, id string, revision int64, now time.Time) (artifact.Reference, error) {
	var result artifact.Reference
	if s.config.TenantRepository == nil {
		return result, hubapi.NativeWorkItemStorageUnavailable()
	}
	row, _, err := s.ReadWorkItemRecord(ctx, scope, item)
	if err != nil {
		return result, err
	}
	if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
		return result, hubapi.NativeNotFound()
	}
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		result, err = r.ArtifactReference(ctx, scope.Project, tracker.NativeWorkItemID(item), id, revision)
		return err
	})
	if err != nil {
		return artifact.Reference{}, hubapi.ProjectRecordError(err)
	}
	if !now.Before(result.ExpiresAt) {
		result.Availability = "expired"
	}
	return result, nil
}

func (s *Service) hostedArtifactPublisher(c echo.Context, credential hubapi.APICredential) bool {
	return s.artifactHTTP().HostedArtifactPublisher(c, credential)
}

func (s *Service) bindArtifactService(c echo.Context) error {
	return s.artifactHTTP().BindArtifactService(c)
}

func (s *Service) artifactServices(c echo.Context) error {
	return s.artifactHTTP().ArtifactServices(c)
}

func (s *Service) artifactReceipt(c echo.Context) error {
	return s.artifactHTTP().ArtifactReceipt(c)
}

func (s *Service) artifactReferences(c echo.Context) error {
	return s.artifactHTTP().ArtifactReferences(c)
}

func (s *Service) authorizeArtifactUpload(c echo.Context) error {
	return s.artifactHTTP().AuthorizeArtifactUpload(c)
}

func (s *Service) artifactReadGrant(c echo.Context) error {
	return s.artifactHTTP().ArtifactReadGrant(c)
}

func (s *Service) authorizeArtifactRead(c echo.Context) error {
	return s.artifactHTTP().AuthorizeArtifactRead(c)
}

func (s *Service) getArtifactReference(c echo.Context) error {
	return s.artifactHTTP().GetArtifactReference(c)
}

func artifactReadGrantRequest(c echo.Context) bool {
	return contenthttp.ArtifactReadGrantRequest(c)
}

func (s *Service) artifactHTTP() contenthttp.ArtifactHTTP {
	return contenthttp.NewArtifactHTTP(contenthttp.ArtifactHTTPDeps{
		StorageAvailable: s.config.TenantRepository != nil,
		Hosted:           s.config.Hosted != nil,
		Now:              s.config.Clock,
		APIError:         s.NativeAPIError,
		InvalidRequest:   s.InvalidAPIRequest,
		Refused:          s.RefusedAPIError,
		Bind: func(ctx context.Context, scope hubscope.NativeScope, options hubapi.NativeCommandOptions, req contenthttp.BindArtifactServiceRequest) (json.RawMessage, error) {
			return s.executeProjectRecordMutation(ctx, scope, options, req.Mutation, req)
		},
		PublisherToken:  s.artifactPublisherToken,
		References:      s.readArtifactReferences,
		PendingUploads:  s.readArtifactPendingUploads,
		HostedReader:    s.hostedArtifactReader,
		Services:        s.artifactServicesCommand,
		ReadGrant:       s.artifactReadGrantCommand,
		Reference:       s.artifactReferenceCommand,
		PublishReceipt:  s.publishArtifactReceiptTenant,
		AuthorizeUpload: s.authorizeArtifactUploadTenant,
		ReadStoredGrant: s.readArtifactGrantTenant,
	})
}

func (s *Service) registerCloudAttachmentRoutes(e *echo.Echo) {
	if !s.hostedShared() {
		return
	}
	s.registerAttachmentArchiveRoutes(e)
	read := s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator)
	write := s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator)
	e.POST(attachmentMetadataBase+"/check", s.checkCloudAttachment, write)
	e.POST(attachmentMetadataBase, s.recordCloudAttachment, write)
	e.POST(hubapi.NativeBase+"/attempts/:attempt/evidence/check", s.checkCloudAttachment, s.RequireNativeScope(hubapi.APIScopeWorker))
	e.POST(hubapi.NativeBase+"/attempts/:attempt/evidence", s.recordCloudAttachment, s.RequireNativeScope(hubapi.APIScopeWorker))
	e.GET(attachmentMetadataBase+"/:attachment", s.getCloudAttachment, read)
	e.DELETE(attachmentMetadataBase+"/:attachment", s.deleteCloudAttachment, s.RequireNativeScope(hubapi.APIScopeOperator))
	e.POST(attachmentMetadataBase+"/:attachment/reference", s.referenceCloudAttachment, write)
	e.POST("/internal/v1/attachments/expired", s.expiredCloudAttachments)
	e.POST("/internal/v1/attachments/deleted", s.finishCloudAttachmentDeletion)
	e.POST("/internal/v1/attachments/exists", s.cloudAttachmentExists)
}

func (s *Service) readCloudAttachment(ctx context.Context, scope hubscope.NativeScope, id string) (attachment.Metadata, error) {
	return s.readAttachmentRecordTenant(ctx, scope, id)
}

func (s *Service) referenceCloudAttachmentCommand(ctx context.Context, scope hubscope.NativeScope, id string, input attachment.SourceReference, fence tracker.Mutation) error {
	return s.referenceCloudAttachmentTenant(ctx, scope, id, input, fence)
}

func (s *Service) checkCloudAttachment(c echo.Context) error {
	return s.attachmentHTTP().CheckCloudAttachment(c)
}

func (s *Service) recordCloudAttachment(c echo.Context) error {
	return s.attachmentHTTP().RecordCloudAttachment(c)
}

func (s *Service) getCloudAttachment(c echo.Context) error {
	return s.attachmentHTTP().GetCloudAttachment(c)
}

func (s *Service) deleteCloudAttachment(c echo.Context) error {
	return s.attachmentHTTP().DeleteCloudAttachment(c)
}

func (s *Service) referenceCloudAttachment(c echo.Context) error {
	return s.attachmentHTTP().ReferenceCloudAttachment(c)
}

func (s *Service) expiredCloudAttachments(c echo.Context) error {
	return s.attachmentHTTP().ExpiredCloudAttachments(c)
}

func (s *Service) finishCloudAttachmentDeletion(c echo.Context) error {
	return s.attachmentHTTP().FinishCloudAttachmentDeletion(c)
}

func (s *Service) cloudAttachmentExists(c echo.Context) error {
	return s.attachmentHTTP().CloudAttachmentExists(c)
}

func (s *Service) registerAttachmentArchiveRoutes(e *echo.Echo) {
	if !s.hostedShared() {
		return
	}
	base := attachmentMetadataBase + "/archives/:item"
	e.POST(base+"/check", s.checkAttachmentArchive, s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator))
	e.POST(base, s.recordAttachmentArchive, s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator))
	e.GET(base+"/:digest", s.readAttachmentArchive, s.RequireNativeScope(hubapi.APIScopeWorker, hubapi.APIScopeOperator))
}

func (s *Service) checkAttachmentArchive(c echo.Context) error {
	return s.attachmentArchiveHTTP().CheckAttachmentArchive(c)
}

func (s *Service) recordAttachmentArchive(c echo.Context) error {
	return s.attachmentArchiveHTTP().RecordAttachmentArchive(c)
}

func (s *Service) readAttachmentArchive(c echo.Context) error {
	return s.attachmentArchiveHTTP().ReadAttachmentArchive(c)
}

func (s *Service) getCloudContentSettings(c echo.Context) error {
	return s.contentSettingsHTTP().GetCloudContentSettings(c)
}

func (s *Service) updateCloudContentSettings(c echo.Context) error {
	return s.contentSettingsHTTP().UpdateCloudContentSettings(c)
}

func (s *Service) attachmentHTTP() contenthttp.AttachmentHTTP {
	return contenthttp.NewAttachmentHTTP(contenthttp.AttachmentHTTPDeps{
		StorageAvailable:  s.config.TenantRepository != nil,
		APIError:          s.NativeAPIError,
		CheckEvidence:     s.checkAttachmentEvidence,
		Authorize:         s.AuthorizeAccessScope,
		QuotaLimit:        s.attachmentQuotaLimit,
		ReadTenant:        s.readConversationTenant,
		SharedClaims:      hostedSharedClaims,
		PrepareUpload:     s.prepareCloudAttachmentTenant,
		RecordUpload:      s.recordCloudAttachmentTenant,
		ReadMetadata:      s.readCloudAttachment,
		DeleteMetadata:    s.deleteCloudAttachmentTenant,
		ReferenceMetadata: s.referenceCloudAttachmentCommand,
		Expired:           s.expiredCloudAttachmentsTenant,
		FinishDeletion:    s.finishCloudAttachmentDeletionTenant,
	})
}

func (s *Service) attachmentArchiveHTTP() contenthttp.AttachmentArchiveHTTP {
	return contenthttp.NewAttachmentArchiveHTTP(contenthttp.AttachmentArchiveHTTPDeps{
		Now:                   s.config.Clock,
		APIError:              s.NativeAPIError,
		InvalidRequest:        s.InvalidAPIRequest,
		ReadWorkItem:          s.ReadWorkItemRecord,
		RequireReporterTriage: requireReporterTriage,
		WriteAuthority:        s.attachmentWriteAuthority,
		AuthorizeFence:        s.AuthorizeAttachmentCommentLease,
		QuotaLimit:            s.attachmentQuotaLimit,
		ReadConversation:      s.readPGConversation,
		Authorize:             s.AuthorizeAccessScope,
		ReadTenant:            s.readConversationTenant,
		WriteTenant:           s.writeConversationTenant,
	})
}

func (s *Service) contentSettingsHTTP() contenthttp.ContentSettingsHTTP {
	return contenthttp.NewContentSettingsHTTP(contenthttp.ContentSettingsHTTPDeps{
		StorageAvailable: s.config.TenantRepository != nil,
		APIError:         s.NativeAPIError,
		InvalidRequest:   s.InvalidAPIRequest,
		ReadProject:      s.ReadProjectMetadata,
		MutationFeature:  hostedMutationFeature,
		UpdateProject: func(ctx context.Context, scope hubscope.NativeScope, options hubapi.NativeCommandOptions, req contenthttp.ContentSettingsRequest) (json.RawMessage, error) {
			return s.executeProjectRecordMutation(ctx, scope, options, req.Mutation, req)
		},
	})
}

func (s *Service) readConversationTenant(ctx context.Context, org tracker.OrganizationID, read func(tenantstore.Reader) error) error {
	return s.config.TenantRepository.ReadTenant(ctx, org, corestore.Serving, read)
}

func (s *Service) writeConversationTenant(ctx context.Context, org tracker.OrganizationID, write func(tenantstore.Writer) error) error {
	return s.config.TenantRepository.WriteTenant(ctx, org, corestore.Serving, write)
}

func (s *Service) registerArtifactCatalogRoutes(e *echo.Echo) {
	e.POST(hubapi.NativeBase+"/artifact-services/:service/catalog", s.artifactCatalog)
	e.POST("/api/v2/organizations/:organization/artifact-services/:service/catalog", s.artifactCatalog)
	e.PUT(hubapi.NativeBase+"/artifact-services/:service/catalog-policy", s.setArtifactCatalogPolicy, s.requireOnboardingAdmin())
}

func (s *Service) artifactCatalog(c echo.Context) error {
	return s.artifactCatalogHTTP().ArtifactCatalog(c)
}

func (s *Service) setArtifactCatalogPolicy(c echo.Context) error {
	return s.artifactCatalogHTTP().SetArtifactCatalogPolicy(c)
}

var resolveConversationWorkItems = conversations.ResolveConversationWorkItems

func (s *Service) executeThreadTool(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	return threads.NewHTTP(s.threadHTTPDeps()).ExecuteTool(ctx, call, escapeCoordinatorData)
}

func (s *Service) artifactCatalogHTTP() contenthttp.ArtifactCatalogHTTP {
	return contenthttp.NewArtifactCatalogHTTP(contenthttp.ArtifactCatalogHTTPDeps{
		StorageAvailable: s.database.postgres != nil,
		Hosted:           s.config.Hosted != nil,
		Now:              s.config.Clock,
		Organization:     s.artifactCatalogOrganization,
		APIError:         s.NativeAPIError,
		InvalidRequest:   s.InvalidAPIRequest,
		Authenticate:     s.authenticateAPIRequest,
		Authorize:        s.AuthorizeAccessScope,
		NewCatalog: func(policy cataloghub.PolicyResolver, options cataloghub.Options) (*cataloghub.Catalog, error) {
			return cataloghub.New(s.database.postgres, policy, options)
		},
		Plans: s.database.plansService,
		WriteCatalog: func(ctx context.Context, org tracker.OrganizationID, write func(postgres.ArtifactCatalogWriter) error) error {
			return s.database.postgres.WriteArtifactCatalog(ctx, org, corestore.Serving, write)
		},
	})
}

var decodeCoordinatorArguments = coordinator.DecodeArguments
var escapeCoordinatorData = coordinator.EscapeData

func (s *Service) executeCoordinatorWorkflowAction(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	executor := hubProjectExecutor{s}
	return coordinator.ExecuteWorkflow(ctx, action, coordinator.WorkflowExecutionDeps{
		LocalConfiguration: executor.localProjectConfiguration,
		Approve: func(ctx context.Context, call operatortool.Call) (json.RawMessage, error) {
			return executor.command(ctx, call, projectCommandExecute)
		},
		Audit: executor.AuditAction,
	})
}

func (s *Service) coordinatorRunner(ctx context.Context, scope hubscope.NativeScope, id string) (runnerauth.Runner, error) {
	return s.coordinatorRunnerDeps().Runner(ctx, scope, id)
}

func (s *Service) executeCoordinatorRunnerAction(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.coordinatorRunnerDeps().Execute(ctx, action)
}

func coordinatorSettingsRequirement(name, project string) operatortool.Requirement {
	return coordinator.SettingsRequirement(name, project, hubFleetRequirement, projectToolScope)
}

func (s *Service) executeCoordinatorSettingsAction(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.coordinatorSettingsDeps().Execute(ctx, action)
}

func (s *Service) coordinatorRunnerDeps() coordinator.RunnerDeps {
	repository, available := s.config.TenantRepository.(tenantstore.SnapshotRepository)
	return coordinator.RunnerDeps{
		SnapshotAvailable: available,
		ReadSnapshot: func(ctx context.Context, org tracker.OrganizationID, read func(tenantstore.Reader) error) error {
			return repository.ReadTenantSnapshot(ctx, org, corestore.Serving, read)
		},
		Authorize: s.AuthorizeAccessScope,
		View:      s.runnerRoutingDeps().FromRoutingRecord,
		Scope:     s.coordinatorScope,
		Now:       s.config.Clock,
		UpdateRouting: func(ctx context.Context, scope hubscope.NativeScope, id string, change runnerauth.RoutingChange, tier *string) error {
			_, err := s.updateRunnerRoutingCommand(ctx, scope, id, runnerRoutingRequest{RoutingChange: change, IsolationTier: tier})
			return err
		},
	}
}

func (s *Service) coordinatorSettingsDeps() coordinator.SettingsDeps {
	return coordinator.SettingsDeps{
		Operator: currentHubOperator,
		Runner:   s.coordinatorRunner,
		DecodeRouting: func(raw json.RawMessage) (runnerauth.RoutingChange, error) {
			var request runnerRoutingRequest
			err := operatortool.DecodeArguments(raw, &request)
			return request.RoutingChange, err
		},
		DecodeCapacity: func(raw json.RawMessage) (string, string, error) {
			var args hubFleetRequest
			if err := operatortool.DecodeArguments(raw, &args); err != nil {
				return "", "", err
			}
			var change runnerCapacityChange
			err := operatortool.DecodeArguments(args.Change, &change)
			return args.RunnerID, change.Backend, err
		},
		FleetTool:          hubFleetTool,
		FleetPermitted:     s.hubFleetReadPermitted,
		ExecuteProject:     (hubProjectExecutor{s}).ExecuteAction,
		ExecuteFleet:       (hubFleetExecutor{s}).ExecuteAction,
		ReadCapacity:       s.readRunnerCapacity,
		ReadProjectRunners: s.coordinatorProjectRunners,
	}
}

func (s *Service) executeCoordinatorStopRun(ctx context.Context, scope hubscope.NativeScope, action chat.Action) (chat.ActionExecution, error) {
	return coordinator.ExecuteStopRun(ctx, scope, action, s.stopNativeRunCommand)
}

func (s *Service) stopNativeRunCommand(ctx context.Context, scope hubscope.NativeScope, requestID string, request coordinatorStopRunArguments) (json.RawMessage, error) {
	return coordinator.StopRun(ctx, scope, requestID, request, s.transitionNativeIssueTenantWithStop)
}

func (s *Service) coordinatorCatalog(ctx context.Context) ([]operatortool.Definition, error) {
	return coordinator.Catalog(ctx, (hostedOperatorExecutor{service: s}).ListTools, coordinator.CatalogExcluded)
}

func (s *Service) executeCoordinatorCatalogCall(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return coordinator.ExecuteCatalogCall(ctx, action, s.catalogExecutionDeps())
}

func (s *Service) resolveCoordinatorIssue(ctx context.Context, scope hubscope.NativeScope, reference string) (tracker.NativeIssue, error) {
	return s.resolveOperatorNativeItem(ctx, nil, scope, reference)
}

func (s *Service) readCoordinatorStopRunLease(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID) (lease leasestore.Lease, err error) {
	err = s.readConversationTenant(ctx, scope.Organization, func(r tenantstore.Reader) error {
		lease, err = coordinator.ReadStopRunLease(ctx, r, scope, item, s.AuthorizeAccessScope)
		return err
	})
	return lease, err
}

func (s *Service) catalogExecutionDeps() coordinator.CatalogExecutionDeps {
	return coordinator.CatalogExecutionDeps{
		BindConnection: s.bindCoordinatorConnection,
		Catalog:        s.coordinatorCatalog,
		Execute:        (hostedOperatorExecutor{service: s}).Execute,
	}
}

func (s *Service) attachmentQuotaLimit(ctx context.Context, r tenantstore.Reader) (int64, error) {
	return s.attachmentRecords().AttachmentQuotaLimit(ctx, r)
}

func (s *Service) attachmentWriteAuthority(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, evidence *attachment.EvidenceRequest) (corestore.WorkItem, error) {
	return s.attachmentRecords().AttachmentWriteAuthority(ctx, w, scope, evidence)
}

func (s *Service) prepareCloudAttachmentTenant(c echo.Context, input attachment.UploadRequest) error {
	return s.attachmentRecords().PrepareCloudAttachmentTenant(c, input)
}

func (s *Service) prepareEvidenceComment(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, body string, offset int64) (hubrecords.AttachmentEvidencePublication, error) {
	return s.attachmentRecords().PrepareEvidenceComment(ctx, scope, item, body, offset)
}

func (s *Service) prepareEvidenceCommentWithDetails(ctx context.Context, scope hubscope.NativeScope, details attachment.DetailStore, item tracker.NativeWorkItemID, body string, offset int64) (hubrecords.AttachmentEvidencePublication, error) {
	return s.attachmentRecordsWithDetails(details).PrepareEvidenceComment(ctx, scope, item, body, offset)
}

func (s *Service) prepareEvidenceCommentRecord(ctx context.Context, scope hubscope.NativeScope, details attachment.DetailStore, row corestore.WorkItem, version eventstore.CollaborationVersion, body string, offset int64) (hubrecords.AttachmentEvidencePublication, error) {
	return s.attachmentRecordsWithDetails(details).PrepareEvidenceCommentRecord(ctx, scope, row, version, body, offset)
}

func (s *Service) recordCloudAttachmentTenant(c echo.Context, input attachment.UploadRequest) error {
	return s.attachmentRecords().RecordCloudAttachmentTenant(c, input)
}

func (s *Service) readAttachmentRecordTenant(ctx context.Context, scope hubscope.NativeScope, id string) (attachment.Metadata, error) {
	return s.attachmentRecords().ReadAttachmentRecordTenant(ctx, scope, id)
}

func (s *Service) readAttachmentRecordWith(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, id string, metadata *attachment.Metadata) error {
	return s.attachmentRecords().ReadAttachmentRecordWith(ctx, r, scope, id, metadata)
}

func (s *Service) prepareWorkItemAttachmentReferences(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemAttachmentReferences, error) {
	return s.attachmentRecords().PrepareWorkItemAttachmentReferences(ctx, scope, plan)
}

func (s *Service) authorizeWorkerItemFence(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, row corestore.WorkItem, command tracker.Mutation) error {
	return s.attachmentRecords().AuthorizeWorkerItemFence(ctx, w, scope, row, command)
}

func (s *Service) AuthorizeAttachmentCommentLease(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, row corestore.WorkItem, command tracker.Mutation) error {
	return s.attachmentRecords().AuthorizeAttachmentCommentLease(ctx, w, scope, row, command)
}

func (s *Service) referenceCloudAttachmentTenant(ctx context.Context, scope hubscope.NativeScope, id string, input attachment.SourceReference, fence tracker.Mutation) error {
	return s.attachmentRecords().ReferenceCloudAttachmentTenant(ctx, scope, id, input, fence)
}

func (s *Service) deleteCloudAttachmentTenant(ctx context.Context, scope hubscope.NativeScope, id string) error {
	return s.attachmentRecords().DeleteCloudAttachmentTenant(ctx, scope, id)
}

func (s *Service) finishCloudAttachmentDeletionTenant(c echo.Context) error {
	return s.attachmentRecords().FinishCloudAttachmentDeletionTenant(c)
}

func (s *Service) expiredCloudAttachmentsTenant(c echo.Context) error {
	return s.attachmentRecords().ExpiredCloudAttachmentsTenant(c)
}

func (s *Service) artifactReadGrantTenant(ctx context.Context, scope hubscope.NativeScope, item, artifactID string, revision int64, now time.Time) (result artifact.Grant, err error) {
	return s.artifactRecords().ArtifactReadGrantTenant(ctx, scope, item, artifactID, revision, now)
}

func (s *Service) readArtifactGrantTenant(ctx context.Context, scope hubscope.NativeScope, service string, request artifact.ReadAuthorization) (grant artifactstore.ReadGrant, owner tracker.Actor, err error) {
	return s.artifactRecords().ReadArtifactGrantTenant(ctx, scope, service, request)
}

func (s *Service) authorizeArtifactUploadTenant(ctx context.Context, scope hubscope.NativeScope, reservation artifact.Reservation) error {
	return s.artifactRecords().AuthorizeArtifactUploadTenant(ctx, scope, reservation)
}

func (s *Service) publishArtifactReceiptTenant(ctx context.Context, scope hubscope.NativeScope, reference artifact.Reference) error {
	return s.artifactRecords().PublishArtifactReceiptTenant(ctx, scope, reference)
}

func (s *Service) prepareConversationPreferenceIssue(ctx context.Context, scope hubscope.NativeScope, record conversationRecord, preferences conversation.Preferences) (conversationPreferenceIssue, error) {
	return s.preferenceIssueDeps().PrepareConversationPreferenceIssue(ctx, scope, record, preferences)
}

type conversationPreferenceIssue = contentrecords.PreparedPreferenceIssue

var contentWriting = contentrecords.SetArchiveWriting

func (s *Service) attachmentRecords() contentrecords.AttachmentRecords {
	return s.attachmentRecordsWithDetails(nil)
}

func (s *Service) attachmentRecordsWithDetails(details attachment.DetailStore) contentrecords.AttachmentRecords {
	detailsFn := s.RunDetailStore
	prepareFields := s.PrepareWorkItemFields
	if details != nil {
		detailsFn = func() attachment.DetailStore { return details }
		prepareFields = func(ctx context.Context, organization tracker.OrganizationID, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemRecordFields, error) {
			return s.PrepareWorkItemFieldsWithDetails(ctx, details, organization, plan)
		}
	}
	return contentrecords.NewAttachmentRecords(contentrecords.AttachmentRecordDeps{
		Now:                   s.config.Clock,
		ReadTenant:            s.readConversationTenantWorkload,
		WriteTenant:           s.writeConversationTenantWorkload,
		Authorize:             s.AuthorizeAccessScope,
		CheckEvidence:         s.checkAttachmentEvidence,
		APIError:              s.NativeAPIError,
		SharedClaims:          hostedSharedClaims,
		Plans:                 s.database.plansService,
		Charge:                s.database.chargeAttachmentAPIMutationsPostgres,
		LeaseMatches:          runnerIdentityMatchesHeldLease,
		RequireReporterTriage: requireReporterTriage,
		EscapeEvidenceCaption: escapeEvidenceCaption,
		ReadWorkItem:          s.ReadWorkItemRecord,
		Hydrate:               s.HydrateWorkItemRecord,
		HydrateCanonical:      s.HydrateCanonicalWorkItemRecord,
		PrepareFields:         prepareFields,
		Receipt:               s.workItemRecordReceipt,
		Details:               detailsFn,
	})
}

func (s *Service) artifactRecords() contentrecords.ArtifactRecords {
	return contentrecords.NewArtifactRecords(contentrecords.ArtifactRecordDeps{
		StorageAvailable:       s.config.TenantRepository != nil,
		Now:                    s.config.Clock,
		ReadTenant:             s.readConversationTenantWorkload,
		WriteTenant:            s.writeConversationTenantWorkload,
		WebSession:             s.WebSession,
		HostedMutationIdentity: s.hostedMutationIdentity,
		RefuseStaffSession: func(session auth.Session) bool {
			return s.config.Hosted.SharedEntry == nil && hostedplans.EmailListed(s.config.Hosted.StaffEmails, session.Email) && (session.Identity == nil || session.Identity.SupportActor == "")
		},
		Authorize:      s.AuthorizeAccessScope,
		LeasePolicy:    s.dependencyReasonPolicy,
		AuthorizeLease: s.authorizeDependencyReasonLease,
		Charge:         s.ApplyRunnerTenantUsage,
	})
}

func (s *Service) preferenceIssueDeps() contentrecords.PreferenceIssueDeps {
	return contentrecords.PreferenceIssueDeps{
		LoadPlan: s.loadWorkItemPlan,
		Authorize: func(ctx context.Context, scope hubscope.NativeScope) error {
			return s.readConversationTenant(ctx, scope.Organization, func(reader tenantstore.Reader) error {
				return s.AuthorizeWorkItemRecordScope(ctx, reader, scope)
			})
		},
		Now:           s.config.Clock,
		PrepareFields: s.PrepareWorkItemFields,
		Details:       s.RunDetailStore,
	}
}

func (s *Service) readConversationTenantWorkload(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return s.config.TenantRepository.ReadTenant(ctx, org, workload, read)
}

func (s *Service) writeConversationTenantWorkload(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, write func(tenantstore.Writer) error) error {
	return s.config.TenantRepository.WriteTenant(ctx, org, workload, write)
}

var appendCoordinatorEvent = coordinator.AppendEvent

func (s *Service) executeCoordinatorIssueArchive(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.issueCommandDeps().ExecuteArchive(ctx, action)
}

func (s *Service) executeCoordinatorIssueSplit(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.issueCommandDeps().ExecuteSplit(ctx, action)
}

func (s *Service) issueCommandDeps() coordinator.IssueCommandDeps {
	return coordinator.IssueCommandDeps{
		StorageAvailable: s.config.TenantRepository != nil && s.config.AccessRepository != nil,
		ReadTenant:       s.readConversationTenantWorkload,
		WriteTenant:      s.writeConversationTenantWorkload,
		Now:              s.config.Clock,
		Operation:        nativeOperation,
		HydrateIssue:     s.HydrateWorkItemRecord,
		ReadWorkItem:     s.ReadWorkItemRecord,
		ReadProject:      s.ReadProjectRecord,
		BeginAuthority:   s.beginProjectRecordAuthority,
		RecheckMutation:  s.RecheckProjectRecordMutation,
		Authorize:        s.AuthorizeWorkItemRecordScope,
		LoadArchivePlan: func(ctx context.Context, scope hubscope.NativeScope, item string, revision tracker.Revision) (hubrecords.WorkItemRecordPlan, error) {
			input := workItemArchive{archiveIssueRequest: archiveIssueRequest{ExpectedRevision: revision}, Archived: true}
			return s.loadWorkItemPlan(ctx, scope, item, "", input)
		},
		PlanArchive: func(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan, revision tracker.Revision) (hubrecords.WorkItemRecordPlan, error) {
			input := workItemArchive{archiveIssueRequest: archiveIssueRequest{ExpectedRevision: revision}, Archived: true}
			return s.planWorkItemRecord(ctx, scope, plan, input)
		},
		LoadPlan:           s.loadWorkItemPlan,
		PlanWorkItem:       s.planWorkItemRecord,
		PrepareFields:      s.PrepareWorkItemFields,
		IssueResponse:      s.nativeIssueResponse,
		Receipt:            s.workItemRecordReceipt,
		RecordEntryAudit:   s.recordEntryAccessKeyAuditWith,
		SignalDispatch:     s.signalNativeDispatch,
		Details:            s.RunDetailStore,
		Plans:              s.database.plansService,
		ValidateCreate:     validateWorkItemRecordCreateInput,
		ValidateFiling:     s.ValidateWorkItemRecordFilingTenant,
		PrepareAttachments: s.prepareWorkItemAttachmentReferences,
		AttachmentQuota:    s.attachmentQuotaLimit,
		WakeSpriteRunners:  s.wakeSpriteRunnersAfter,
	}
}

var errCoordinatorLinked = coordinator.ErrLinked

func (s *Service) coordinatorProposalAgent(ctx context.Context, action chat.Action) (string, error) {
	return s.readCoordinatorProposalAgent(ctx, action)
}

func (s *Service) readCoordinatorProposalAgent(ctx context.Context, action chat.Action) (agent string, err error) {
	agent = coordinator.AgentName
	err = s.readConversationTenant(ctx, tracker.OrganizationID(action.OrganizationID), func(r tenantstore.Reader) error {
		agent, err = coordinator.ProposalAgent(ctx, r, action)
		return err
	})
	return agent, err
}

func (s *Service) coordinatorRunnerAttached(ctx context.Context, record conversationRecord, id string) (bool, error) {
	return coordinator.RunnerAttached(ctx, record, id, currentHubOperator, s.coordinatorRunner)
}

func (s *Service) coordinatorScreenReport(ctx context.Context, record conversationRecord, credential hubapi.APICredential, call runner.AgentToolCall) (any, error) {
	return s.screenReportDeps().Report(ctx, record, credential, call)
}

func (s *Service) coordinatorScope(ctx context.Context, project tracker.ProjectID, manage bool) (hubscope.NativeScope, error) {
	return coordinator.NativeScope(ctx, project, manage)
}

func (s *Service) executeCoordinatorSpriteAction(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.spriteCommandDeps().Execute(ctx, action)
}

var coordinatorSpriteMutation = coordinator.SpriteMutation

type coordinatorSpriteChange = coordinator.SpriteChange

func (s *Service) screenReportDeps() coordinator.ScreenReportDeps {
	return coordinator.ScreenReportDeps{
		Now:            s.config.Clock,
		FleetPermitted: s.hubFleetReadPermitted,
		UsageWindow: func(name string, now time.Time) (operatortool.AnalyticsWindow, error) {
			window, err := usageRangeWindow(name, now)
			return operatortool.AnalyticsWindow{From: window.From, To: window.To, Bucket: time.Hour}, err
		},
		ReadProjectReport: func(ctx context.Context, credential hubapi.APICredential, project string, window operatortool.AnalyticsWindow) (any, bool, error) {
			return s.readProjectReport(ctx, credential, project, window, reportsFilter{})
		},
		ReadDiagnostics: func(ctx context.Context, credential hubapi.APICredential, window operatortool.AnalyticsWindow, project tracker.ProjectID) (any, error) {
			return s.readDiagnosticsTenant(ctx, credential, window, project)
		},
	}
}

func (s *Service) spriteCommandDeps() coordinator.SpriteCommandDeps {
	return coordinator.SpriteCommandDeps{
		HostedSecrets: s.config.Hosted != nil && s.config.SecretKeys != nil,
		TokenPresent: func(ctx context.Context, scope hubscope.NativeScope) (bool, error) {
			status, err := s.readAccessSecretStatus(ctx, scope)
			return status.Present, err
		},
		ReadPool: func(ctx context.Context, scope hubscope.NativeScope) (coordinator.SpritePool, error) {
			view, err := s.projectSpriteOps().ReadSpritePool(ctx, scope)
			if err != nil {
				return coordinator.SpritePool{}, err
			}
			result := coordinator.SpritePool{
				Settings: view.PoolSettings,
				Status: func(ctx context.Context, scope hubscope.NativeScope, connector string, project tracker.ProjectID) (any, error) {
					return s.coordinatorSpritePoolStatus(ctx, scope, view, connector, project)
				},
			}
			if len(view.Members) > 0 {
				last := view.Members[len(view.Members)-1]
				result.LastBootstrap = &coordinator.SpriteBootstrap{Name: last.Name, State: last.State, BootstrapLog: last.BootstrapLog}
			}
			return result, nil
		},
		RecordAuthority: s.projectSpriteOps().SpritePoolRecordAuthority,
		Update: func(ctx context.Context, scope hubscope.NativeScope, command tracker.Mutation, change coordinator.SpriteChange, resolve func(sprites.PoolSettings) (sprites.PoolSettings, *string, error)) error {
			return s.projectSpriteOps().ExecuteSpritePoolSettingsCommand(ctx, scope, command, change, resolve)
		},
		ScaleUp: func(ctx context.Context, scope hubscope.NativeScope, command tracker.Mutation, change coordinator.SpriteChange, validate func(sprites.PoolSettings) error) error {
			return s.projectSpriteOps().ExecuteSpritePoolScaleUpCommand(ctx, scope, command, change, change.Revision, validate, s.startSpritePoolForQueue)
		},
		RecheckMutation: s.RecheckProjectRecordMutation,
		StartPool:       s.startSpritePoolForQueue,
	}
}

func (s *Service) coordinatorAllowedProjects(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, ids []tracker.ProjectID) ([]tracker.ProjectID, error) {
	return coordinator.AllowedProjects(ctx, r, scope, ids, s.AuthorizeAccessScope)
}

type coordinatorIssue = coordinator.IssueExplanation

func (s *Service) executeCoordinatorAction(ctx context.Context, action chat.Action) (chat.ActionExecution, error) {
	return s.actionDispatchDeps().Execute(ctx, action)
}

func (s *Service) authorizeCoordinatorAction(ctx context.Context, action chat.Action) (context.Context, error) {
	return s.actionAuthorizationDeps().Authorize(ctx, action)
}

func (s *Service) actionDispatchDeps() coordinator.ActionDispatchDeps {
	return coordinator.ActionDispatchDeps{
		Authorize:          s.authorizeCoordinatorAction,
		ProposalAgent:      s.coordinatorProposalAgent,
		WithAgent:          withCoordinatorAgent,
		CatalogWrite:       coordinatorCatalogWrite,
		ExecuteCatalog:     s.executeCoordinatorCatalogCall,
		ExecuteSettings:    s.executeCoordinatorSettingsAction,
		ExecuteArchive:     s.executeCoordinatorIssueArchive,
		ExecuteSplit:       s.executeCoordinatorIssueSplit,
		ExecuteRunner:      s.executeCoordinatorRunnerAction,
		PromoteSpriteToken: s.executePromoteSpritesToken,
		ExecuteSprite:      s.executeCoordinatorSpriteAction,
		ExecuteWorkflow:    s.executeCoordinatorWorkflowAction,
		ExecuteProject: func(ctx context.Context, call operatortool.Call) (json.RawMessage, error) {
			return (hubProjectExecutor{s}).command(ctx, call, projectCommandExecute)
		},
		StopRun:         s.executeCoordinatorStopRun,
		CreateIssue:     s.operatorCreateNativeWork,
		TransitionIssue: s.transitionNativeIssueCommandWithChat,
		MutateIssue:     s.operatorNativeWork,
	}
}

func (s *Service) actionAuthorizationDeps() coordinator.ActionAuthorizationDeps {
	return coordinator.ActionAuthorizationDeps{
		SettingsRequirement: coordinatorSettingsRequirement,
		CatalogWrite:        coordinatorCatalogWrite,
		CatalogRequirement:  coordinatorCatalogRequirement,
		Operator:            currentHubOperator,
		ReadConversation:    s.readPGConversation,
	}
}

func (s *Service) bindCoordinatorConnection(ctx context.Context, key string) (context.Context, error) {
	return coordinator.BindConnection(ctx, key, s.attachCoordinatorConnection)
}

func (s *Service) checkCoordinatorMoveAnswer(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, target, answer string) (coordinatorMoveAnswerAttempt, error) {
	attempt, err := s.moveAnswerDeps().Check(ctx, scope, issue, target, answer)
	return coordinatorMoveAnswerAttempt{attempt}, err
}

func (s *Service) postConversationAction(c echo.Context) error {
	return s.actionHTTPDeps().Post(c)
}

func (s *Service) prepareCoordinatorAnswerComment(ctx context.Context, scope hubscope.NativeScope, item corestore.WorkItem, conversationID string, request tracker.Transition, now time.Time, details attachment.DetailStore) (*coordinatorAnswerComment, error) {
	if details == nil {
		details = s.RunDetailStore()
	}
	comment, err := coordinator.PrepareAnswerComment(ctx, scope, item, conversationID, request, now, details)
	if err != nil {
		return nil, err
	}
	return &coordinatorAnswerComment{comment}, nil
}

type coordinatorMoveAnswerAttempt struct{ coordinator.MoveAnswerAttempt }

type coordinatorAnswerComment struct{ *coordinator.AnswerComment }

func (a coordinatorMoveAnswerAttempt) recheck(ctx context.Context, w tenantstore.Writer, issueID int64) error {
	return a.Recheck(ctx, w, issueID)
}

func (c *coordinatorAnswerComment) write(ctx context.Context, w tenantstore.Writer) error {
	return c.Write(ctx, w)
}

func (s *Service) claimCoordinatorDecision(ctx context.Context, action chat.Action) (coordinator.ActionClaim, error) {
	if action.ConversationID == "" || action.Mutation.Source != "chat" {
		return coordinator.ActionClaim{}, nil
	}
	runtime, ok := s.conversations.Coordinator.(*coordinator.Coordinator)
	if !ok {
		return coordinator.ActionClaim{}, operatortool.ErrAccessDenied
	}
	return coordinator.ClaimDecision(ctx, action, runtime.Write, s.coordinatorActionOwnerReceipt(ctx, action))
}

func (s *Service) coordinatorActionOwnerReceipt(ctx context.Context, action chat.Action) conversations.ActionReceiptRef {
	scope, err := coordinator.NativeScope(ctx, tracker.ProjectID(action.ProjectID), false)
	if err != nil || scope.Credential.ID == "" || action.RequestID == "" {
		return conversations.ActionReceiptRef{}
	}
	if scope.Organization == "" {
		scope.Organization = tracker.OrganizationID(action.OrganizationID)
	}
	operation, key, requestHash := s.coordinatorActionOwnerOperation(ctx, scope, action)
	if operation == "" || key == "" || requestHash == "" {
		return conversations.ActionReceiptRef{}
	}
	return conversations.ActionReceiptRef{
		Actor:       scope.Credential.ID,
		Operation:   operation,
		Key:         key,
		RequestHash: requestHash,
	}
}

func (s *Service) coordinatorActionOwnerOperation(ctx context.Context, scope hubscope.NativeScope, action chat.Action) (string, string, string) {
	retryKey := cmp.Or(action.Mutation.RetryIdentity, action.RequestID)
	switch string(action.Kind) {
	case operatortool.FileIssue:
		var fields map[string]json.RawMessage
		if json.Unmarshal(action.Arguments, &fields) != nil {
			return "", "", ""
		}
		delete(fields, "request_id")
		raw, err := json.Marshal(fields)
		if err != nil {
			return "", "", ""
		}
		request, err := operatortool.DecodeFileIssue(raw)
		if err != nil || request.ProjectID != action.ProjectID {
			return "", "", ""
		}
		var priority *int
		if request.Priority != nil {
			priority = new(*request.Priority - 1)
		}
		state := request.State
		if state == "" {
			project, err := s.ReadProjectRecord(ctx, scope)
			if err != nil {
				return "", "", ""
			}
			state = defaultNativeIssueState(project.States)
		}
		input := tracker.CreateIssue{
			Mutation:  tracker.Mutation{IdempotencyKey: retryKey},
			Title:     request.Title,
			Body:      request.Description,
			State:     state,
			Labels:    request.Labels,
			Assignees: request.Assignees,
			Priority:  priority,
		}
		hash, err := hubapi.CommandHash(input)
		if err != nil {
			return "", "", ""
		}
		return nativeIssueCreationOperation(scope), retryKey, hash
	case "set_sprite_pool", "scale_up_sprite_pool":
		var change coordinator.SpriteChange
		if coordinator.DecodeArguments(action.Arguments, &change) != nil {
			return "", "", ""
		}
		hash, err := hubapi.CommandHash(change)
		if err != nil {
			return "", "", ""
		}
		return string(action.Kind), retryKey, hash
	case string(chat.ActionArchiveItems):
		var archive chat.IssueArchive
		if coordinator.DecodeArguments(action.Arguments, &archive) != nil {
			return "", "", ""
		}
		hash, err := hubapi.CommandHash(archive)
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPost, "/work-items/archive"), retryKey, hash
	case string(chat.ActionIssueSplit):
		var split chat.IssueSplit
		if coordinator.DecodeArguments(action.Arguments, &split) != nil || split.ParentID == "" {
			return "", "", ""
		}
		hash, err := hubapi.CommandHash(split)
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPost, "/work-items/"+split.ParentID+"/split"), retryKey, hash
	case "update_project_integration":
		r, err := projectCommandInput[operatortool.IntegrationInput](action.Arguments)
		if err != nil {
			return "", "", ""
		}
		request := updateProjectIntegrationRequest{
			Mutation:           tracker.Mutation{IdempotencyKey: r.RequestID},
			ExpectedRevision:   r.Input.ExpectedRevision,
			Intake:             r.Input.Intake,
			Projection:         r.Input.Projection,
			RepositoryEnabled:  r.Input.RepositoryEnabled,
			DuplicateChallenge: r.Input.DuplicateChallenge,
			States:             r.Input.States,
			WorkflowMarkdown:   r.Input.WorkflowMarkdown,
		}
		hash, err := hubapi.CommandHash(request)
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPut, "/integration"), r.RequestID, hash
	case "approve_project_policy":
		var request operatortool.ProjectRequest[operatortool.PolicyApprovalInput]
		if operatortool.DecodeProjectArguments(action.Arguments, &request) != nil {
			return "", "", ""
		}
		change := policy.Change{
			ExpectedID:       request.Input.ExpectedID,
			ObservedPolicyID: request.Input.ObservedPolicyID,
			Policy:           request.Input.Policy,
		}
		hash, err := hubapi.CommandHash(struct {
			Change           policy.Change
			RepositoryPolicy bool
		}{change, request.Input.RepositoryPolicy})
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPut, "/policy"), request.RequestID, hash
	case "set_model_selection":
		var input operatortool.ProjectRequest[operatortool.ModelSelectionInput]
		if operatortool.DecodeModelSelectionArguments(operatortool.Call{Name: string(action.Kind), Arguments: action.Arguments}, &input) != nil {
			return "", "", ""
		}
		request := cloudModelSelectionRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: input.RequestID},
			ExpectedRevision: input.Input.ExpectedRevision,
			Selection:        input.Input.Selection,
		}
		hash, err := hubapi.CommandHash(request)
		if err != nil {
			return "", "", ""
		}
		operation := projectOperationID(scope, http.MethodPut, "/model-selection")
		if scope.Project == "" {
			operation = http.MethodPut + " /api/v2/organizations/" + string(scope.Organization) + "/model-selection"
		}
		return operation, input.RequestID, hash
	case operatortool.AddComment:
		var request struct {
			operatortool.WorkArguments
			ReasonDetail string `json:"reason_detail,omitempty"`
		}
		if operatortool.DecodeArguments(action.Arguments, &request) != nil || request.Identifier == "" || request.Body == nil {
			return "", "", ""
		}
		input := tracker.CreateComment{
			Mutation: tracker.Mutation{IdempotencyKey: retryKey},
			Body:     *request.Body,
		}
		hash, err := hubapi.CommandHash(input)
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPost, "/work-items/"+request.Identifier+"/comments"), retryKey, hash
	case operatortool.EditItem:
		var request struct {
			operatortool.WorkArguments
			ReasonDetail string `json:"reason_detail,omitempty"`
		}
		if operatortool.DecodeArguments(action.Arguments, &request) != nil || request.Identifier == "" {
			return "", "", ""
		}
		input := tracker.UpdateIssue{
			Mutation:         tracker.Mutation{IdempotencyKey: retryKey},
			ExpectedRevision: tracker.Revision(request.ExpectedRevision),
			Type:             request.Type,
			Title:            request.Title,
			Body:             request.Body,
			Labels:           request.Labels,
			Assignees:        request.Assignees,
			Priority:         tracker.SetPriority(request.Priority),
		}
		hash, err := hubapi.CommandHash(input)
		if err != nil {
			return "", "", ""
		}
		return projectOperationID(scope, http.MethodPatch, "/work-items/"+request.Identifier), retryKey, hash
	case operatortool.MoveItem:
		var request struct {
			operatortool.WorkArguments
			ReasonDetail string `json:"reason_detail,omitempty"`
		}
		if operatortool.DecodeArguments(action.Arguments, &request) != nil || request.Identifier == "" {
			return "", "", ""
		}
		payload := struct {
			tracker.Transition
			ConversationID string                       `json:"conversation_id,omitempty"`
			Stop           *coordinatorStopRunArguments `json:"stop,omitempty"`
		}{
			Transition: tracker.Transition{
				Mutation:         tracker.Mutation{IdempotencyKey: retryKey},
				ExpectedRevision: tracker.Revision(request.ExpectedRevision),
				State:            request.State,
				Reason:           "user_requested",
				ReasonDetail:     request.ReasonDetail,
			},
			ConversationID: action.ConversationID,
		}
		hash, err := hubapi.CommandHash(payload)
		if err != nil {
			return "", "", ""
		}
		return nativeOperation(scope, http.MethodPost, "/work-items/"+request.Identifier+"/workflow"), retryKey, hash
	default:
		return "", "", ""
	}
}

func (s *Service) publishCoordinatorDecision(ctx context.Context, action chat.Action, claim coordinator.ActionClaim) error {
	if action.ConversationID == "" || action.Mutation.Source != "chat" {
		return nil
	}
	runtime, ok := s.conversations.Coordinator.(*coordinator.Coordinator)
	if !ok {
		return operatortool.ErrAccessDenied
	}
	return coordinator.PublishDecision(ctx, action, claim, runtime.Write)
}

func (s *Service) attachCoordinatorConnection(ctx context.Context) error {
	if s.operatorChat == nil {
		return fmt.Errorf("bind coordinator connection: %w", chat.ErrUnavailable)
	}
	return s.operatorChat.AttachConnection(ctx)
}

func (s *Service) moveAnswerDeps() coordinator.MoveAnswerDeps {
	return coordinator.MoveAnswerDeps{ReadTenant: s.readConversationTenant, ReadAttempt: s.readNativeAttemptTenant}
}

func (s *Service) readCoordinatorActionOutcome(ctx context.Context, receipt eventstore.Receipt) (conversations.ActionReceiptOutcome, error) {
	raw, err := eventstore.NewContent(s.RunDetailStore()).Receipt(ctx, receipt)
	if err != nil {
		return conversations.ActionReceiptOutcome{}, err
	}
	var outcome conversations.ActionReceiptOutcome
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return conversations.ActionReceiptOutcome{}, err
	}
	return outcome, nil
}

func (s *Service) recordCoordinatorActionCompletion(ctx context.Context, action chat.Action, result chat.ActionExecution) error {
	if action.ConversationID == "" || action.Mutation.Source != "chat" || action.Mutation.InputHash == "" {
		return nil
	}
	status := action.Status
	if status == "" {
		status = chat.ActionSucceeded
	}
	raw, err := json.Marshal(conversations.ActionReceiptOutcome{
		Status:  string(status),
		Message: result.Message,
	})
	if err != nil {
		return err
	}
	receipt, err := eventstore.NewContent(s.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{
		OrganizationID: tracker.OrganizationID(action.OrganizationID),
		ActorID:        conversations.ActionReceiptActor(action.ConversationID),
		Operation:      conversations.ActionReceiptOperation,
		CommandKey:     action.ID,
		RequestHash:    action.Mutation.InputHash,
	}, raw)
	if err != nil {
		return err
	}
	return s.writeConversationTenant(ctx, tracker.OrganizationID(action.OrganizationID), func(w tenantstore.Writer) error {
		_, err := w.PutReceipt(ctx, receipt)
		return err
	})
}

func (s *Service) readCoordinatorActionState(ctx context.Context, action chat.Action) (coordinator.ActionState, error) {
	var state coordinator.ActionState
	var decisionData json.RawMessage
	var decisionRef attachment.ArchiveReference
	hasDecisionRef := false
	var completedReceipt eventstore.Receipt
	hasCompletedReceipt := false
	var proposalData json.RawMessage
	var proposalRef attachment.ArchiveReference
	hasProposalRef := false
	err := s.readConversationTenant(ctx, tracker.OrganizationID(action.OrganizationID), func(r tenantstore.Reader) error {
		decisions, err := r.FilteredMessages(ctx, conversationstore.MessageFilter{ConversationID: action.ConversationID, OperatorResult: action.ID, Limit: 1})
		if err != nil {
			return err
		}
		if len(decisions.Items) > 0 {
			item := decisions.Items[0]
			state.Decision = coordinator.DecisionStatusFromStore(item)
			state.Claim = coordinator.ActionClaim{
				Decision:  state.Decision,
				MessageID: item.ID,
				Sequence:  item.Sequence,
				CreatedAt: item.CreatedAt,
			}
			decisionData = item.Data
			if item.ContentReference != "" {
				object, err := r.ConversationContent(ctx, item.ContentReference)
				if err != nil {
					return err
				}
				decisionRef = object.Reference
				hasDecisionRef = true
			}
			if state.Decision == chat.ActionPending {
				receipt, err := r.Receipt(ctx, conversations.ActionReceiptActor(action.ConversationID), conversations.ActionReceiptOperation, action.ID)
				if err == nil {
					completedReceipt = receipt
					hasCompletedReceipt = true
				} else if !errors.Is(err, corestore.ErrNotFound) {
					return err
				}
			}
		}
		proposals, err := r.FilteredMessages(ctx, conversationstore.MessageFilter{ConversationID: action.ConversationID, OperatorActionID: action.ID, Limit: 1})
		if err != nil {
			return err
		}
		if len(proposals.Items) > 0 {
			proposalData = proposals.Items[0].Data
			if proposals.Items[0].ContentReference != "" {
				object, err := r.ConversationContent(ctx, proposals.Items[0].ContentReference)
				if err != nil {
					return err
				}
				proposalRef = object.Reference
				hasProposalRef = true
			}
		}
		return nil
	})
	if err != nil {
		return coordinator.ActionState{}, err
	}
	if hasDecisionRef {
		var content conversations.ConversationContent
		if err := s.readConversationObject(ctx, action.OrganizationID, decisionRef, &content); err != nil {
			return coordinator.ActionState{}, err
		}
		decisionData = content.Data
	}
	state.InputHash = coordinator.DecodeDecisionInputHash(decisionData)
	state.Claim.InputHash = state.InputHash
	if hasCompletedReceipt {
		outcome, err := s.readCoordinatorActionOutcome(ctx, completedReceipt)
		if err != nil {
			return coordinator.ActionState{}, err
		}
		if state.InputHash == "" {
			state.InputHash = completedReceipt.RequestHash
			state.Claim.InputHash = completedReceipt.RequestHash
		}
		if chat.ActionStatus(outcome.Status) == chat.ActionFailed {
			state.RecoveredDecision = chat.ActionFailed
		} else {
			state.CompletedResult = &chat.ActionExecution{Message: outcome.Message}
		}
	} else if state.Decision == chat.ActionPending {
		ownerRef, ok := conversations.DecodeActionReceiptRef(decisionData)
		if !ok {
			ownerRef = s.coordinatorActionOwnerReceipt(ctx, action)
		}
		if ownerRef.Valid() {
			var ownerCompleted bool
			err := s.readConversationTenant(ctx, tracker.OrganizationID(action.OrganizationID), func(r tenantstore.Reader) error {
				var err error
				ownerCompleted, err = conversations.ActionReceiptCompleted(ctx, r, ownerRef)
				return err
			})
			if err != nil {
				return coordinator.ActionState{}, err
			}
			if ownerCompleted {
				state.CompletedResult = &chat.ActionExecution{Message: "Change completed."}
			}
		}
	}
	if hasProposalRef {
		var content conversations.ConversationContent
		if err := s.readConversationObject(ctx, action.OrganizationID, proposalRef, &content); err != nil {
			return coordinator.ActionState{}, err
		}
		proposalData = content.Data
	}
	if proposal, ok := coordinator.DecodeProposalAction(proposalData); ok {
		state.Proposal = proposal
	}
	return state, nil
}

func (s *Service) actionHTTPDeps() coordinator.ActionHTTPDeps {
	return coordinator.ActionHTTPDeps{
		InvalidRequest:   s.InvalidAPIRequest,
		APIError:         s.NativeAPIError,
		ReadConversation: s.readPGConversation,
		Authorize:        s.authorizeConversationScopePG,
		AuthorizeAction:  s.authorizeCoordinatorAction,
		ReadState:        s.readCoordinatorActionState,
		Claim:            s.claimCoordinatorDecision,
		CatalogWrite:     coordinatorCatalogWrite,
		Execute:          s.executeCoordinatorAction,
		Publish:          s.publishCoordinatorDecision,
		RecordCompletion: s.recordCoordinatorActionCompletion,
	}
}

func (s *Service) validateCoordinatorMoveAnswer(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, target, answer string) error {
	_, err := s.checkCoordinatorMoveAnswer(ctx, scope, issue, target, answer)
	return err
}

var coordinatorCatalogWrite = coordinator.CatalogWrite
var coordinatorCatalogRequirement = coordinator.CatalogRequirement

type bindArtifactServiceRequest = contenthttp.BindArtifactServiceRequest

type cloudContentSettingsRequest = contenthttp.ContentSettingsRequest

type conversationArchiveStore = conversations.ArchiveStore

type coordinatorStopRunArguments = operatortool.NativeStopRunArguments

// withCoordinatorAgent attributes application writes made under ctx to the
// agent acting for the credential's principal.
func withCoordinatorAgent(ctx context.Context, agent string) context.Context {
	if resolve, ok := ctx.Value(hubOperatorResolverKey{}).(func(context.Context) (hubapi.APICredential, error)); ok {
		ctx = context.WithValue(ctx, hubOperatorResolverKey{}, func(ctx context.Context) (hubapi.APICredential, error) {
			credential, err := resolve(ctx)
			credential.Agent = agent
			return credential, err
		})
	}
	return coordinator.WithAgent(ctx, agent)
}

var errCoordinatorNothingPending = coordinator.ErrNothingPending

func (s *Service) coordinatorDeps() coordinator.Deps {
	now := func() time.Time { return s.config.Clock() }
	projectExecutor := hubProjectExecutor{s}
	operatorExecutor := hostedOperatorExecutor{service: s}
	return coordinator.Deps{
		Hosted: func() bool { return s.config.Hosted != nil },
		IsDurableUsageSink: func(sink conversations.ConversationUsageSink) bool {
			return sink != nil && sink == s.database
		},
		StopMonthlyBudgetTurns: s.stopMonthlyBudgetTurns,
		Now:                    now,
		Operator:               currentHubOperator,
		ReadTenant:             s.readConversationTenant,
		WriteTenant:            s.writeConversationTenant,
		ReadObject: func(ctx context.Context, org string, ref attachment.ArchiveReference, target *conversations.ConversationContent) error {
			return s.readConversationObject(ctx, org, ref, target)
		},
		Authorize:        s.AuthorizeAccessScope,
		RunDetailContext: s.runDetailContext,
		Admission: coordinator.TurnAdmissionDeps{
			RequireExecution: func(ctx context.Context, r tenantstore.Reader, now time.Time) error {
				return hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, r, "native_execution", now))
			},
			HasLuna:    s.hasLunaCoordinator,
			CreditMode: func() string { return s.database.aiCreditMode },
			IncludedCredits: func(ctx context.Context, r tenantstore.Reader, now time.Time) (int64, error) {
				included, err := s.database.includedAICreditsFromReader(ctx, r, now)
				if err != nil {
					return 0, err
				}
				return included.remaining(), nil
			},
			ModelChoice: s.conversationModelChoiceGranted,
			Models: func(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, now time.Time) ([]conversationModel, error) {
				return s.conversationModelChoices(ctx, r, []tracker.ProjectID{project}, now)
			},
		},
		PrepareUsage: func(ctx context.Context, usage ConversationUsage) (func(context.Context, tenantstore.Writer) error, error) {
			prepared, err := hubapi.FeatureResult(s.database.creditsService().PrepareUsage(ctx, credits.Usage(usage)))
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, writer tenantstore.Writer) error {
				return hubapi.FromFeatureError(s.database.creditsService().WriteUsage(ctx, writer, prepared))
			}, nil
		},
		ActionContext: coordinator.ActionContextDeps{
			Now:         now,
			TurnTimeout: coordinator.TurnTimeout,
			AccessTime: func(ctx context.Context, at time.Time) context.Context {
				return context.WithValue(ctx, operatorAccessTimeKey{}, at)
			},
			Organization: func(ctx context.Context, org tracker.OrganizationID) context.Context {
				return context.WithValue(ctx, operatorChatOrganizationKey{}, org)
			},
			RestoreConnection: func(ctx context.Context, id string) error {
				return s.operatorChat.RestoreConnection(ctx, id)
			},
			OriginatingContext: func(ctx context.Context, id, principal, org string) (context.Context, error) {
				return s.operatorChat.OriginatingContext(ctx, id, principal, org)
			},
		},
		WorkflowPreview: coordinator.WorkflowPreviewDeps{
			ProjectScope:       projectToolScope,
			LocalConfiguration: projectExecutor.localProjectConfiguration,
			ReadConfiguration:  projectExecutor.Execute,
			ReadPolicy:         projectExecutor.read,
			PreviewApproval: func(ctx context.Context, call operatortool.Call) (json.RawMessage, error) {
				return projectExecutor.command(ctx, call, projectCommandPreview)
			},
			PreviewConfiguration: func(ctx context.Context, name string, args operatortool.LocalProjectArguments) (operatortool.Result, error) {
				return projectExecutor.projectConfigurationCommand(ctx, name, args, true)
			},
		},
		WorkReader: func(scope hubscope.NativeScope) operatortool.WorkReader {
			return operatorWorkReads{service: s, scope: scope}
		},
		RunnerDeps: s.coordinatorRunnerDeps,
		SettingsPreview: coordinator.SettingsPreviewDeps{
			Settings:     s.coordinatorSettingsDeps(),
			Requirement:  coordinatorSettingsRequirement,
			PreviewFleet: (hubFleetExecutor{s}).proposal,
			PreviewProject: func(ctx context.Context, call operatortool.Call) (json.RawMessage, error) {
				return projectExecutor.command(ctx, call, projectCommandPreview)
			},
			ProjectError: projectToolError,
		},
		SlashAction: coordinator.SlashActionDeps{
			ResolveIssue: s.resolveCoordinatorIssue,
			ReadProject:  s.ReadProjectRecord,
		},
		StopRunPreview: coordinator.StopRunPreviewDeps{
			ResolveIssue: s.resolveCoordinatorIssue,
			ReadProject:  s.ReadProjectRecord,
			ActiveLease:  s.readCoordinatorStopRunLease,
			Now:          now,
		},
		CatalogTool: coordinator.CatalogToolDeps{
			Operator:     currentHubOperator,
			WithOperator: s.withOperatorCatalog,
			Catalog:      s.coordinatorCatalog,
			Execute:      operatorExecutor.Execute,
			Excluded:     coordinator.CatalogExcluded,
		},
		IssueCommands: s.issueCommandDeps,
		ScreenRead: coordinator.ScreenReadDeps{
			Operator: currentHubOperator,
			ReadSlack: func(ctx context.Context, org tracker.OrganizationID) (any, error) {
				return s.coordinatorSlackIntegration(ctx, org)
			},
			ReadBudget: func(ctx context.Context, scope hubscope.NativeScope) (any, error) {
				return readBillingMonthlySettings(ctx, s.config.TenantRepository, scope)
			},
			ReadRunners:      s.coordinatorProjectRunners,
			AllRunnerGrants:  s.hostedAllRunnerGrants,
			ReadReport:       s.coordinatorScreenReport,
			FleetRequirement: hubFleetRequirement,
			RunnerAttached:   s.coordinatorRunnerAttached,
			ExecuteOperator:  operatorExecutor.Execute,
			ProjectMembers:   coordinatorProjectMembers,
		},
		SpritePreview: func() coordinator.SpritePreviewDeps {
			return coordinator.SpritePreviewDeps{Commands: s.spriteCommandDeps(), HostedPath: s.hostedPath}
		},
		WorkTool: coordinator.WorkToolDeps{
			Operator:        currentHubOperator,
			ReadTenant:      s.readConversationTenant,
			Authorize:       s.AuthorizeAccessScope,
			AllowedProjects: s.coordinatorAllowedProjects,
			Now:             now,
			ResolveIssue:    s.resolveCoordinatorIssue,
			ReadWorkItem:    s.ReadWorkItemRecord,
			HydrateIssue:    s.HydrateWorkItemRecord,
			ReadAttempt:     s.readNativeAttemptTenant,
			ReadComments:    s.readCommentRecords,
		},
		ProjectAction: func() coordinator.ProjectActionDeps {
			return coordinator.ProjectActionDeps{
				GitHubAvailable: s.config.ReconcileBackend != nil,
				ReadProject:     s.ReadProjectRecord,
				ReadWorkflow:    s.ProjectRecordWorkflow,
				PreviewCommand: func(ctx context.Context, call operatortool.Call) (json.RawMessage, error) {
					return projectExecutor.command(ctx, call, projectCommandPreview)
				},
				ObserveIssue:       s.nativeWorkObservation,
				ValidateMoveAnswer: s.validateCoordinatorMoveAnswer,
			}
		},
		PromoteSpritesToken: s.previewPromoteSpritesToken,
	}
}
