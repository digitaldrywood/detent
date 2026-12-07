package hubserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/actionstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectadmin"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type (
	deleteCloudProjectRequest      = projectops.DeleteCloudProjectRequest
	renameProjectRequest           = projectadmin.RenameRequest
	organizationProjectRank        = projectsettings.Rank
	projectRankChange              = projectsettings.RankChange
	setProjectIconRequest          = projectops.SetProjectIconRequest
	actionRunRecord                = projectops.ActionRunRecord
	projectActionList              = projectops.ProjectActionList
	projectActionRequest           = projectops.ProjectActionRequest
	projectActionPatch             = projectops.ProjectActionPatch
	projectActionRunRequest        = projectops.ProjectActionRunRequest
	projectActionRunList           = projectops.ProjectActionRunList
	projectActionRunReceipt        = projectops.ProjectActionRunReceipt
	configurationHeartbeat         = projectops.ConfigurationHeartbeat
	projectConfigurationPlan       = projectops.ProjectConfigurationPlan
	projectSpriteAllocation        = projectops.ProjectSpriteAllocation
	projectSpriteAllocationRequest = projectops.ProjectSpriteAllocationRequest
	spritePoolCommand              = projectops.SpritePoolCommand
	spritePoolMember               = projectops.SpritePoolMember
	spritePoolView                 = projectops.SpritePoolView
)

const (
	actionRunSweepBatch    = projectops.ActionRunSweepBatch
	actionRunDispatchBatch = projectops.ActionRunDispatchBatch
	spriteRunnerIdle       = projectops.SpriteRunnerIdle
)

var (
	errActionRunClaimed                = projectops.ErrActionRunClaimed
	actionRunReasonFor                 = projectops.ActionRunReasonFor
	validActionRunReason               = projectops.ValidActionRunReason
	forwardRunStatus                   = projectops.ForwardRunStatus
	readPlacementSpriteUsage           = projectops.ReadPlacementSpriteUsage
	placementRunnerCompatible          = projectops.PlacementRunnerCompatible
	errClaimPlacementSnapshotRequired  = projectops.ErrClaimPlacementSnapshotRequired
	pruneExpiredProjectDiagnostics     = projectops.PruneExpiredProjectDiagnostics
	projectConfigurationDigest         = projectops.ProjectConfigurationDigest
	errConfigurationPayloadUnavailable = projectops.ErrConfigurationPayloadUnavailable
	validateConfigurationRunner        = projectops.ValidateConfigurationRunner
	spriteAllocationRunnerAllowedFacts = projectops.SpriteAllocationRunnerAllowedFacts
	projectSpriteAllocationRecord      = projectops.ProjectSpriteAllocationRecord
)

func (s *Service) projectAdminOps() *projectops.Admin {
	return projectops.NewAdmin(projectops.AdminDeps{
		HostedEnabled:     s.config.Hosted != nil,
		AppOrganizationID: s.appOrganizationID,
		AppCredential:     s.appCredential,
		AppAdministrator:  s.appAdministrator,
		HostedAPIError:    s.hostedAPIError,
		InvalidAPIRequest: s.invalidAPIRequest,
		NativeAPIError:    s.nativeAPIError,
		NativeMutationStatus: func(c echo.Context, status int, mutation tracker.Mutation, input any) error {
			return s.nativeMutationStatus(c, status, mutation, input, nil)
		},
		ReadOrganizationRank:   s.readOrganizationRankRecord,
		UpdateOrganizationRank: s.updateOrganizationRankRecord,
	})
}

func (s *Service) deleteCloudProject(c echo.Context) error {
	return s.projectAdminOps().DeleteCloudProject(c)
}

func (s *Service) renameProject(c echo.Context) error {
	return projectadmin.Rename(c, projectadmin.RenameDeps{
		InvalidRequest: s.invalidAPIRequest,
		APIError:       s.nativeAPIError,
		Mutate: func(c echo.Context, request projectadmin.RenameRequest) error {
			return s.nativeMutation(c, request.Mutation, request, nil)
		},
	})
}

func (s *Service) hostedProjectRank(c echo.Context) error {
	return s.projectAdminOps().HostedProjectRank(c)
}

func (s *Service) updateHostedProjectRank(c echo.Context) error {
	return s.projectAdminOps().UpdateHostedProjectRank(c)
}

func (s *Service) updateOrganizationProjectRankCommand(ctx context.Context, credential hubapi.APICredential, change projectRankChange) (any, error) {
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(s.appOrganizationID()), Credential: credential, RequireHostedAdmin: true}
	return s.updateOrganizationRankRecord(ctx, scope, change)
}

func (s *Service) projectIconOps() *projectops.IconService {
	icons := s.config.Icons
	if s.hostedShared() {
		icons = s.config.Hosted.SharedEntry.Icons
	}
	return projectops.NewIcon(projectops.IconDeps{
		Repository:          s.config.TenantRepository,
		Clock:               s.config.Clock,
		Icons:               icons,
		InvalidAPIRequest:   s.invalidAPIRequest,
		NativeAPIError:      s.nativeAPIError,
		OperationID:         projectOperationID,
		NativeCommandReplay: s.nativeCommandReplay,
		ReadProjectRecord:   s.readProjectRecord,
		ProjectIntegrationRecord: func(record projectstore.Record) any {
			return projectIntegrationRecord(record)
		},
		RequireFeatureRecord: func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error {
			return s.database.plansService().RequireFeatureRecord(ctx, w, feature, now)
		},
		TenantReceiptMutation: s.tenantReceiptMutation,
		AuthorizeAccessScope:  s.authorizeAccessScope,
		AttachmentQuotaLimit:  s.attachmentQuotaLimit,
	})
}

func (s *Service) setProjectIcon(c echo.Context) error {
	return s.projectIconOps().SetProjectIcon(c)
}

func (s *Service) setProjectIconCommand(ctx context.Context, scope hubscope.NativeScope, request setProjectIconRequest) (json.RawMessage, error) {
	return s.projectIconOps().SetProjectIconCommand(ctx, scope, request)
}

func (s *Service) createIconAttachment(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, record attachment.Metadata) error {
	return s.projectIconOps().CreateIconAttachment(ctx, w, scope, record)
}

func (s *Service) projectPageMaintenanceOps() *projectops.PageMaintenance {
	return projectops.NewPageMaintenance(projectops.PageMaintenanceDeps{
		Repository:                s.config.TenantRepository,
		Clock:                     s.config.Clock,
		Logger:                    s.config.Logger,
		ProjectWorkflowMarkdown:   s.projectWorkflowMarkdown,
		ProjectRecordModel:        s.projectRecordModel,
		DecodeTenantProjectPolicy: s.decodeTenantProjectPolicy,
		ApprovedReporterTemplates: approvedReporterTemplates,
	})
}

func (s *Service) ProjectPageMaintenanceFeature() hubmaintenance.Feature {
	return s.projectPageMaintenanceOps().Feature()
}

func (s *Service) MaintainProjectPage(ctx context.Context, org tracker.OrganizationID, after tracker.ProjectID) (tracker.ProjectID, bool, error) {
	return s.projectPageMaintenanceOps().Maintain(ctx, org, after)
}

func (s *Service) projectActionOps() *projectops.ActionService {
	return projectops.NewActions(projectops.ActionDeps{
		Repository:                   s.config.TenantRepository,
		AccessRepository:             s.config.AccessRepository,
		Clock:                        s.config.Clock,
		RunDetailStore:               s.runDetailStore,
		ContentContext:               s.contentContext,
		InvalidAPIRequest:            s.invalidAPIRequest,
		NativeAPIError:               s.nativeAPIError,
		AuthorizeAccessScope:         s.authorizeAccessScope,
		RecheckProjectRecordMutation: s.recheckProjectRecordMutation,
		NativeOperation:              nativeOperation,
		WorkItemRecordReceipt:        s.workItemRecordReceipt,
		RequireFeatureRecord: func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error {
			return s.database.plansService().RequireFeatureRecord(ctx, w, feature, now)
		},
		ChargeProjectCommand:  s.chargeProjectCommand,
		AccessRead:            s.accessRead,
		AccessWrite:           s.accessWrite,
		RelayArchiveReference: s.relayArchiveReference,
		RetainRelayArchive:    s.retainRelayArchive,
		RequireWorkspaces: func() error {
			_, err := s.requireWorkspaces()
			return err
		},
		ReadRelayWorkspaceForActor: func(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, workspaceID string) (workspacehub.Record, error) {
			service, err := s.requireWorkspaces()
			if err != nil {
				return workspacehub.Record{}, err
			}
			record, err := service.readRelayWorkspaceForActor(ctx, r, scope, workspaceID)
			return workspacehub.Record(record), err
		},
		CommandCreateAction: s.commandCreateAction,
		CommandPatchAction:  s.commandPatchAction,
		CommandDeleteAction: s.commandDeleteAction,
		CommandRunAction:    s.commandRunAction,
	})
}

func (s *Service) listProjectActions(c echo.Context) error {
	return s.projectActionOps().ListProjectActions(c)
}

func (s *Service) createProjectAction(c echo.Context) error {
	return s.projectActionOps().CreateProjectAction(c)
}

func (s *Service) patchProjectAction(c echo.Context) error {
	return s.projectActionOps().PatchProjectAction(c)
}

func (s *Service) deleteProjectAction(c echo.Context) error {
	return s.projectActionOps().DeleteProjectAction(c)
}

func (s *Service) createProjectActionRun(c echo.Context) error {
	return s.projectActionOps().CreateProjectActionRun(c)
}

func (s *Service) listProjectActionRuns(c echo.Context) error {
	return s.projectActionOps().ListProjectActionRuns(c)
}

func (s *Service) getProjectActionRun(c echo.Context) error {
	return s.projectActionOps().GetProjectActionRun(c)
}

func (s *Service) getProjectActionRunOutput(c echo.Context) error {
	return s.projectActionOps().GetProjectActionRunOutput(c)
}

func (s *Service) readActions(ctx context.Context, scope hubscope.NativeScope) (json.RawMessage, error) {
	return s.projectActionOps().ReadActionRecords(ctx, scope)
}

func (s *Service) mutateActionRecord(ctx context.Context, scope hubscope.NativeScope, method, id string, mutation tracker.Mutation, input any) (json.RawMessage, error) {
	return s.projectActionOps().MutateActionRecord(ctx, scope, method, id, mutation, input)
}

func (s *Service) readActionRuns(ctx context.Context, scope hubscope.NativeScope, actionID string, limit int) (json.RawMessage, error) {
	return s.projectActionOps().ReadActionRuns(ctx, scope, actionID, limit)
}

func (s *Service) readActionRun(ctx context.Context, scope hubscope.NativeScope, actionID, runID string) (actionRunRecord, error) {
	return s.projectActionOps().ReadActionRun(ctx, scope, actionID, runID)
}

func (s *Service) actionRunRecord(ctx context.Context, row postgres.ActionRun, output bool) (actionRunRecord, error) {
	return s.projectActionOps().ActionRunRecord(ctx, row, output)
}

func (s *Service) hydrateActionRecord(ctx context.Context, scope hubscope.NativeScope, r actionstore.Record) (workspacesession.Action, error) {
	return s.projectActionOps().HydrateActionRecord(ctx, scope, r)
}

func (s *Service) queueActionRunRecord(ctx context.Context, scope hubscope.NativeScope, actionID string, request projectActionRunRequest) (json.RawMessage, error) {
	return s.projectActionOps().QueueActionRunRecord(ctx, scope, actionID, request)
}

func (s *Service) projectPlacementOps() *projectops.PlacementService {
	return projectops.NewPlacement(projectops.PlacementDeps{
		Repository:                     s.config.TenantRepository,
		RunDetailStore:                 s.runDetailStore,
		AccessRead:                     s.accessRead,
		RunnerFromRoutingRecord:        runnerFromRoutingRecord,
		ProjectRecordModel:             s.projectRecordModel,
		HydrateCanonicalWorkItemRecord: s.hydrateCanonicalWorkItemRecord,
		CheckMonthlyBudget: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			return checkMonthlyBudget(ctx, nil, scope, exposure, admitted, now, s.config.TenantRepository)
		},
	})
}

func readPlacementRunners(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time) ([]hubrecords.PlacementRunner, error) {
	return projectops.NewPlacement(projectops.PlacementDeps{
		RunnerFromRoutingRecord: runnerFromRoutingRecord,
	}).ReadPlacementRunners(ctx, r, scope, now)
}

func claimPlacementAllowed(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, identity runnerstore.Identity, machine leasestore.Machine, plan hubrecords.NativeClaimPlan, overrides []tracker.NativeCapacityCandidate, workspace bool, now time.Time, snapshot *hubrecords.PlacementSnapshot) (bool, string, error) {
	return projectops.NewPlacement(projectops.PlacementDeps{}).ClaimPlacementAllowed(ctx, r, scope, identity, machine, plan, overrides, workspace, now, snapshot)
}

func (s *Service) readPlacementSnapshot(ctx context.Context, scope hubscope.NativeScope, now time.Time, overrides []tracker.NativeCapacityCandidate) (hubrecords.PlacementSnapshot, error) {
	return s.projectPlacementOps().ReadPlacementSnapshot(ctx, scope, now, overrides)
}

func (s *Service) readOrganizationPlacementSnapshot(ctx context.Context, scope hubscope.NativeScope, now time.Time) (hubrecords.PlacementSnapshot, error) {
	return s.projectPlacementOps().ReadOrganizationPlacementSnapshot(ctx, scope, now)
}

func (s *Service) projectConfigurationOps() *projectops.ConfigurationService {
	return projectops.NewConfiguration(projectops.ConfigurationDeps{
		Repository:                               s.config.TenantRepository,
		Clock:                                    s.config.Clock,
		RunDetailStore:                           s.runDetailStore,
		ProjectScope:                             (hubProjectExecutor{s}).projectScope,
		AuthorizeAccessScope:                     s.authorizeAccessScope,
		AuthorizeWorkItemRecordScope:             s.authorizeWorkItemRecordScope,
		RecheckProjectRecordMutation:             s.recheckProjectRecordMutation,
		ReadTenantProjectPolicy:                  s.readTenantProjectPolicy,
		DecodeTenantProjectPolicy:                s.decodeTenantProjectPolicy,
		RegisterConfigurationContent:             s.registerConfigurationContent,
		ResolveOperatorChatAuthority:             s.resolveOperatorChatAuthority,
		TenantProjectPolicyRevisionForDescriptor: s.tenantProjectPolicyRevisionForDescriptor,
	})
}

func (e hubProjectExecutor) localProjectConfiguration(ctx context.Context, name string, args operatortool.LocalProjectArguments) (operatortool.Result, error) {
	return e.service.projectConfigurationOps().LocalProjectConfiguration(ctx, name, args)
}

func (e hubProjectExecutor) projectConfigurationCommand(ctx context.Context, name string, args operatortool.LocalProjectArguments, preview bool) (operatortool.Result, error) {
	return e.service.projectConfigurationOps().ProjectConfigurationCommand(ctx, name, args, preview)
}

func (s *Service) configurationRequestAuthority(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time, operation string) error {
	return s.projectConfigurationOps().ConfigurationRequestAuthority(ctx, r, scope, now, operation)
}

func (s *Service) prepareConfigurationHeartbeat(ctx context.Context, credential hubapi.APICredential, projectID tracker.ProjectID, reported *runnerauth.ProjectConfiguration) (*configurationHeartbeat, error) {
	return s.projectConfigurationOps().PrepareConfigurationHeartbeat(ctx, credential, projectID, reported)
}

func (s *Service) applyConfigurationHeartbeat(ctx context.Context, w tenantstore.Writer, identity runnerstore.Identity, projectID tracker.ProjectID, p *configurationHeartbeat, snapshot *runnerauth.RoutingSnapshot) error {
	return s.projectConfigurationOps().ApplyConfigurationHeartbeat(ctx, w, identity, projectID, p, snapshot)
}

func (s *Service) recordConfigurationPolicyObservation(ctx context.Context, scope hubscope.NativeScope, observation policy.Observation) error {
	return s.projectConfigurationOps().RecordConfigurationPolicyObservation(ctx, scope, observation)
}

func (s *Service) projectSpriteOps() *projectops.SpriteService {
	publicURL := ""
	if s.config.Hosted != nil {
		publicURL = s.config.Hosted.PublicURL
	}
	return projectops.NewSprites(projectops.SpriteDeps{
		Repository:            s.config.TenantRepository,
		AccessRepository:      s.config.AccessRepository,
		Clock:                 s.config.Clock,
		Logger:                s.config.Logger,
		Version:               s.config.Version,
		BusyTimeout:           s.config.BusyTimeout,
		HostedEnabled:         s.config.Hosted != nil,
		HostedPublicURL:       publicURL,
		SecretKeys:            s.config.SecretKeys,
		SpritesHTTPClient:     s.config.SpritesHTTPClient,
		WorkerCancel:          s.workerCancel,
		GenerateToken:         func() (string, error) { return s.config.Deps().GenerateToken() },
		RunDetailStore:        s.runDetailStore,
		ContentContext:        s.contentContext,
		FreshRunDetailContext: s.freshRunDetailContext,
		AccessRead:            s.accessRead,
		AuthorizeAccessScope:  s.authorizeAccessScope,
		RequireNativeScope:    s.requireNativeScope,
		NativeAPIError:        s.nativeAPIError,
		InvalidAPIRequest:     s.invalidAPIRequest,
		RefusedAPIError: func(c echo.Context, status int, code, message string, body hubapi.APIErrorResponse) error {
			return s.refusedAPIError(c, status, code, message, body)
		},
		RecheckProjectRecordMutation:  s.recheckProjectRecordMutation,
		AuthorizedChangeRecordReceipt: s.authorizedChangeRecordReceipt,
		TenantReceiptMutation:         s.tenantReceiptMutation,
		RequireFeatureRecord: func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error {
			return s.database.plansService().RequireFeatureRecord(ctx, w, feature, now)
		},
		ApplyRunnerTenantUsage: func(ctx context.Context, w tenantstore.Writer, now time.Time, usageID string, create, failOnLimit bool) error {
			return s.applyRunnerTenantUsage(ctx, w, now, usageID, create, failOnLimit)
		},
		RevokeRunnerIdentityTenant:    s.revokeRunnerIdentityTenant,
		ProjectRunnerSetupDeclaration: s.projectRunnerSetupDeclaration,
		ProjectRecordActor:            projectRecordActor,
		RunnerFromRoutingRecord:       runnerFromRoutingRecord,
		PrepareChangeContent:          prepareChangeContent,
		ProviderWait:                  providerWait,
		SecretAAD:                     secretAAD,
		ResolveSpritesSecret:          s.resolveSpritesSecret,
		AuditSecretUse:                s.auditSecretUse,
		MonthlySpriteAllowed: func(ctx context.Context, scope hubscope.NativeScope, now time.Time) (bool, error) {
			return monthlySpriteAllowed(ctx, nil, scope, now, s.database.billingRepository)
		},
		CheckMonthlyBudgetBilling: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			return checkMonthlyBudget(ctx, nil, scope, exposure, admitted, now, s.database.billingRepository)
		},
		CheckMonthlyBudgetTenant: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			return checkMonthlyBudget(ctx, nil, scope, exposure, admitted, now, s.config.TenantRepository)
		},
		MonthlyBudgetRetainsRunner: func(ctx context.Context, scope hubscope.NativeScope, machine tracker.MachineID) (bool, error) {
			return monthlyBudgetRetainsRunner(ctx, nil, scope, machine, s.database.billingRepository)
		},
		ReadBillingMonthlyBudgetInput:     readBillingMonthlyBudgetInput,
		ReadPlacementSnapshot:             s.readPlacementSnapshot,
		ReadOrganizationPlacementSnapshot: s.readOrganizationPlacementSnapshot,
		ReadPlacementRunners:              readPlacementRunners,
		StartSpritePoolForQueue: func(ctx context.Context, scope hubscope.NativeScope) {
			if s.startSpritePoolForQueue != nil {
				s.startSpritePoolForQueue(ctx, scope)
			}
		},
	})
}

type spriteWakeKey struct {
	organization tracker.OrganizationID
	runnerID     string
}

type spriteLifecyclePass struct {
	cancel       context.CancelFunc
	done         chan struct{}
	pendingState string
}

func (s *Service) configureSpriteLifecycle(workerCtx context.Context) {
	s.wakeSpriteRunnersAfter = func(ctx context.Context, scope hubscope.NativeScope, result json.RawMessage) {
		s.scheduleSpriteWake(ctx, workerCtx, scope, result)
	}
	s.startSpriteLifecycle = func(ctx context.Context, scope hubscope.NativeScope, state string) {
		s.scheduleSpriteLifecycle(ctx, workerCtx, scope, state)
	}
	s.startSpritePoolForQueue = func(ctx context.Context, scope hubscope.NativeScope) {
		s.startSpriteLifecycle(ctx, scope, "organization")
	}
	s.wakePausedSpriteRunner = func(ctx context.Context, scope hubscope.NativeScope, runnerID string) {
		s.schedulePausedSpriteRunnerWake(ctx, workerCtx, scope, runnerID)
	}
}

func (s *Service) schedulePausedSpriteRunnerWake(ctx, workerCtx context.Context, scope hubscope.NativeScope, runnerID string) {
	runnerID = strings.TrimSpace(runnerID)
	if s.config.SecretKeys == nil || workerCtx.Err() != nil || ctx.Err() != nil || runnerID == "" {
		return
	}
	key := spriteWakeKey{organization: scope.Organization, runnerID: runnerID}
	s.spriteWakeMu.Lock()
	if workerCtx.Err() != nil || s.spriteWakes[key] != nil {
		s.spriteWakeMu.Unlock()
		return
	}
	wakeContext, cancel := context.WithTimeout(s.freshRunDetailContext(workerCtx), runnerauth.MaxEnrollmentTTL)
	pass := &spriteLifecyclePass{done: make(chan struct{}), cancel: cancel}
	s.spriteWakes[key] = pass
	s.spriteWakeWork.Add(1)
	s.spriteWakeMu.Unlock()
	go func() {
		defer s.spriteWakeWork.Done()
		defer func() {
			s.spriteWakeMu.Lock()
			delete(s.spriteWakes, key)
			close(pass.done)
			s.spriteWakeMu.Unlock()
		}()
		defer cancel()
		if _, err := s.projectSpriteOps().WakeSpriteRunnerIfPaused(wakeContext, scope, runnerID); err != nil && wakeContext.Err() == nil {
			s.config.Logger.Warn("paused sprite runner could not be woken", "runner_id", runnerID, "error", err)
		}
	}()
}

func (s *Service) scheduleSpriteWake(ctx, workerCtx context.Context, scope hubscope.NativeScope, result json.RawMessage) {
	if s.config.SecretKeys == nil || workerCtx.Err() != nil {
		return
	}
	var issue struct {
		State string `json:"state"`
	}
	if json.Unmarshal(result, &issue) != nil || issue.State == "" {
		return
	}
	dispatchable, err := s.projectSpriteOps().SpriteWakeDispatchable(ctx, scope, issue.State)
	if err != nil || !dispatchable {
		return
	}
	s.scheduleSpriteLifecycle(ctx, workerCtx, scope, issue.State)
}

func (s *Service) scheduleSpriteLifecycle(ctx, workerCtx context.Context, scope hubscope.NativeScope, state string) {
	if s.config.SecretKeys == nil || workerCtx.Err() != nil {
		return
	}
	if state != "" && !s.spriteLifecycleBudgetAllowed(ctx, scope.Organization) {
		return
	}
	if ctx.Err() == nil {
		s.startSpriteLifecyclePass(workerCtx, scope, state, false)
	}
}

func (s *Service) spriteLifecycleBudgetAllowed(ctx context.Context, organization tracker.OrganizationID) bool {
	allowed, err := monthlySpriteAllowed(ctx, nil, hubscope.NativeScope{Organization: organization}, s.config.Clock(), s.database.billingRepository)
	if err != nil && ctx.Err() == nil {
		s.config.Logger.Warn("Check Sprite lifecycle monthly budget", "error", err)
	}
	return err == nil && allowed
}

func (s *Service) startSpriteLifecyclePass(ctx context.Context, scope hubscope.NativeScope, state string, recheckBudget bool) {
	key := spriteWakeKey{organization: scope.Organization}
	s.spriteWakeMu.Lock()
	defer s.spriteWakeMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if active := s.spriteWakes[key]; active != nil {
		if state != "" {
			active.pendingState = state
		}
		return
	}
	wakeContext, cancel := context.WithTimeout(s.freshRunDetailContext(ctx), runnerauth.MaxEnrollmentTTL)
	pass := &spriteLifecyclePass{done: make(chan struct{}), cancel: cancel}
	s.spriteWakes[key] = pass
	s.spriteWakeWork.Add(1)
	go func() {
		defer s.spriteWakeWork.Done()
		defer func() {
			s.spriteWakeMu.Lock()
			pending := pass.pendingState
			delete(s.spriteWakes, key)
			close(pass.done)
			s.spriteWakeMu.Unlock()
			if pending != "" && ctx.Err() == nil {
				s.startSpriteLifecyclePass(ctx, scope, pending, true)
			}
		}()
		defer cancel()
		if state != "" {
			if recheckBudget && !s.spriteLifecycleBudgetAllowed(wakeContext, scope.Organization) {
				return
			}
			if _, err := s.wakeOrganizationSpriteRunners(wakeContext, scope); err != nil {
				if wakeContext.Err() == nil {
					s.config.Logger.Warn("sprite runners could not be woken", "error", err)
				}
				return
			}
		}
		if err := s.scaleSpritePool(wakeContext, scope, state != ""); err != nil && wakeContext.Err() == nil {
			s.config.Logger.Warn("Sprite pool lifecycle failed", "organization", scope.Organization, "project", scope.Project, "error", err)
		}
	}()
}

func (s *Service) stopSpriteRunners() {
	s.spriteWakeMu.Lock()
	s.workerCancel()
	s.spriteWakeMu.Unlock()
	s.spriteWakeWork.Wait()
}

func (s *Service) checkProjectSprites(ctx context.Context, scope hubscope.NativeScope) (string, error) {
	return s.projectSpriteOps().CheckProjectSprites(ctx, scope)
}

func (s *Service) wakeSpriteRunners(ctx context.Context, scope hubscope.NativeScope, state string) (int, error) {
	return s.projectSpriteOps().WakeSpriteRunners(ctx, scope, state)
}

func (s *Service) wakeOrganizationSpriteRunners(ctx context.Context, scope hubscope.NativeScope) (int, error) {
	return s.projectSpriteOps().WakeOrganizationSpriteRunners(ctx, scope)
}

func (s *Service) registerSpritePoolRoutes(e *echo.Echo) {
	s.projectSpriteOps().RegisterSpritePoolRoutes(e)
}

func (s *Service) getSpritePool(c echo.Context) error {
	return s.projectSpriteOps().GetSpritePool(c)
}

func (s *Service) setSpritePool(c echo.Context) error {
	return s.projectSpriteOps().SetSpritePool(c)
}

func (s *Service) describeSpritePoolMembers(ctx context.Context, scope hubscope.NativeScope, members []spritePoolMember) error {
	return s.projectSpriteOps().DescribeSpritePoolMembers(ctx, scope, members)
}

func (s *Service) spritePoolResponse(ctx context.Context, scope hubscope.NativeScope) (spritePoolView, error) {
	return s.projectSpriteOps().SpritePoolResponse(ctx, scope)
}

func (s *Service) readSpritePool(ctx context.Context, scope hubscope.NativeScope) (spritePoolView, error) {
	return s.projectSpriteOps().ReadSpritePool(ctx, scope)
}

func (s *Service) setSpritePoolCommand(ctx context.Context, scope hubscope.NativeScope, input spritePoolCommand) (spritePoolView, error) {
	return s.projectSpriteOps().SetSpritePoolCommand(ctx, scope, input)
}

func (s *Service) executeSpritePoolSettingsCommand(ctx context.Context, scope hubscope.NativeScope, command tracker.Mutation, input any, resolve func(spritePoolSettings) (spritePoolSettings, *string, error)) error {
	return s.projectSpriteOps().ExecuteSpritePoolSettingsCommand(ctx, scope, command, input, resolve)
}

func (s *Service) updateSpritePool(ctx context.Context, scope hubscope.NativeScope, settings spritePoolSettings, tier *string) error {
	return s.projectSpriteOps().UpdateSpritePool(ctx, scope, settings, tier)
}

func (s *Service) scaleSpritePool(ctx context.Context, scope hubscope.NativeScope, allowCreate bool) error {
	return s.projectSpriteOps().ScaleSpritePool(ctx, scope, allowCreate)
}

func (s *Service) spritePoolRecordAuthority(ctx context.Context, scope hubscope.NativeScope, revision *int64) (string, error) {
	return s.projectSpriteOps().SpritePoolRecordAuthority(ctx, scope, revision)
}

func (s *Service) spritePoolRunner(ctx context.Context, scope hubscope.NativeScope, id string) (runnerauth.Runner, error) {
	return s.projectSpriteOps().SpritePoolRunner(ctx, scope, id)
}

func (s *Service) readProjectSpriteAllocation(ctx context.Context, scope hubscope.NativeScope) (projectSpriteAllocation, error) {
	return s.projectSpriteOps().ReadProjectSpriteAllocation(ctx, scope)
}

func (s *Service) setProjectSpriteAllocationRecord(ctx context.Context, scope hubscope.NativeScope, operation string, request projectSpriteAllocationRequest) (json.RawMessage, error) {
	return s.projectSpriteOps().SetProjectSpriteAllocationRecord(ctx, scope, operation, request)
}

func (s *Service) createPoolSpriteWithNames(ctx context.Context, scope hubscope.NativeScope, settings spritePoolSettings, allowOrganization bool, names *spriteNameGenerator) (bool, error) {
	if names.generator == nil {
		names.generator = sprites.NewNameGenerator(names.intN)
	}
	return s.projectSpriteOps().CreatePoolSpriteWithNames(ctx, scope, settings, allowOrganization, names.generator)
}

func (s *Service) deletePoolSprite(ctx context.Context, scope hubscope.NativeScope, member spritePoolMember) error {
	return s.projectSpriteOps().DeletePoolSprite(ctx, scope, member)
}
