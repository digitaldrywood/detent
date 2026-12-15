package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runneradvice"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerenroll"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerops"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerrepos"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	runnerBase                    = "/api/v2/organizations/:organization/runners"
	enrollmentBase                = "/api/v2/organizations/:organization/runner-enrollments"
	capacityGiB                   = runneradvice.CapacityGiB
	minimumSupportedRunnerVersion = runnerupdate.MinimumSupportedVersion
	urgentRunnerUpdatePath        = "/api/v2/organizations/:organization/runner-update/urgent"
)

var (
	errHubOperatorUnavailable = runnerops.ErrOperatorUnavailable
	hubFleetTool              = runnerops.FleetTool
	hubFleetRequirement       = runnerops.FleetRequirement
	currentHubOperator        = runnerops.CurrentOperator
	hubOperatorResult         = runnerops.OperatorResult
	scopeHostUsage            = runnerops.ScopeHostUsage
	scopeProviderUsage        = runnerops.ScopeProviderUsage
	tenantFleetProviderViews  = runnerops.TenantFleetProviderViews
)

type (
	runnerEventAuthorityKey         struct{}
	hubOperatorResolverKey          = runnerops.OperatorResolverKey
	hubFleetRequest                 = operatortool.HubFleetArguments
	hubFleetExecutor                struct{ service *Service }
	hostedFleetLease                = runnerops.HostedFleetLease
	hostedFleetRunner               = runnerops.HostedFleetRunner
	hostedFleetAllowance            = runnerops.HostedFleetAllowance
	hostedFleetResponse             = runnerops.HostedFleetResponse
	hostedRunnerName                = runnerops.HostedRunnerName
	scopedProviderAccount           = runnerfleet.ProviderAccount
	preparedNativeLeaseCancellation = runnerops.PreparedLeaseCancellation
	nativeLeaseCommandReader        = runnerops.LeaseCommandReader
	runnerCapacityRead              = runneradvice.CapacityRead
	runnerRecommendation            = runneradvice.Recommendation
	slotRange                       = runneradvice.SlotRange
	recommendationHour              = runneradvice.Hour
	recommendationRun               = runneradvice.Run
	runnerHostHour                  = runneradvice.HostHour
	runnerUpdateChange              = runnerupdate.Change
	urgentRunnerUpdate              = runnerupdate.UrgentUpdate
	urgentRunnerUpdateChange        = runnerupdate.UrgentChange
)

type releasedExecutionCursorKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
	runner       string
}

func (s *Service) runnerFromFleetRecord(record runnerstore.FleetRecord, now time.Time, urgent runnerstore.UrgentUpdate) runnerauth.Runner {
	return runnerfleet.FromRecord(record, now, urgent, s.config.Version)
}

func (s *Service) runnerOps() *runnerops.Service {
	_, compact := s.config.NativeRunEvents.(tenantNativeRunEventParticipant)
	var leaseReleased func(context.Context, tenantstore.Writer, string, int64, string) error
	if s.conversations != nil {
		leaseReleased = s.conversations.LeaseReleasedTenant
	}
	return runnerops.New(runnerops.Deps{
		Repository:            s.config.TenantRepository,
		Clock:                 s.config.Clock,
		Logger:                s.config.Logger,
		Version:               s.config.Version,
		HostedEnabled:         s.config.Hosted != nil,
		HasDatabase:           s.database != nil,
		CredentialMaintenance: s.config.CredentialMaintenance,
		SecretKeys:            s.config.SecretKeys,
		SpritesHTTPClient:     s.config.SpritesHTTPClient,
		NativeRunEvents:       s.config.NativeRunEvents,
		CompactLeaseReader:    compact,
		AppOrganizationID:     s.appOrganizationID,
		DetentVersion:         detentVersion,
		RunDetailStore:        s.RunDetailStore,
		PlansService:          func() *hostedplans.Service { return s.database.plansService() },
		NativeAPIError:        s.NativeAPIError,
		InvalidAPIRequest:     s.InvalidAPIRequest,
		HostedAudit: func(ctx context.Context, identity *auth.HostedIdentity, category, action, projectID string, status int) error {
			return s.hostedAudit(ctx, identity, category, action, projectID, status)
		},
		HostedReadableProjects: func(ctx context.Context, credential hubapi.APICredential) ([]runnerops.BootstrapProject, error) {
			projects, err := s.hostedReadableProjects(ctx, credential)
			if err != nil {
				return nil, err
			}
			out := make([]runnerops.BootstrapProject, len(projects))
			for i, p := range projects {
				out[i] = runnerops.BootstrapProject{ID: p.ID, Name: p.Name, CanManageRunners: p.CanManageRunners}
			}
			return out, nil
		},
		AuthorizeAccessScope: s.AuthorizeAccessScope,
		ResolveSpritesSecret: func(ctx context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error) {
			return s.ResolveSpritesSecret(ctx, nil, scope)
		},
		AuditSecretUse:        s.AuditSecretUse,
		SecretAAD:             secretAAD,
		ReadRunnerHostHistory: s.readRunnerHostHistory,
		OperatorChat:          s.operatorChat,
		AuthorizeCatalog:      s.authorizeCatalog,
		CatalogCredential: func(ctx context.Context) (hubapi.APICredential, error) {
			catalog, err := operatorCatalog(ctx)
			if err != nil {
				return hubapi.APICredential{}, err
			}
			return catalog.credential, nil
		},
		ExecuteActivityRead:    s.executeActivityRead,
		ExecuteAnalyticsRead:   s.executeAnalyticsRead,
		ReadInstanceHealth:     func(ctx context.Context) (any, int) { return s.readInstanceHealth(ctx) },
		ReadNativeCapabilities: func(ctx context.Context) (any, error) { return s.readNativeCapabilities(ctx) },
		ReadRunnerUpdate:       s.readRunnerUpdate,
		ReadUrgentRunnerUpdate: s.readUrgentRunnerUpdateCommand,
		ReadRunnerCapacity:     s.readRunnerCapacity,
		ReadRunnerRouting:      s.readRunnerRouting,
		ListRunnerRoutingData:  s.listRunnerRoutingData,
		GitHubRequestCounts: func() any {
			if s.config.GitHubRequestCounts != nil {
				return s.config.GitHubRequestCounts()
			}
			return []GitHubRequestCount{}
		},
		ReadHostedOperation: func(ctx context.Context, cmd runnerops.HostedCommand) (json.RawMessage, bool, error) {
			return s.readHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input})
		},
		ClaimHostedOperation: func(ctx context.Context, cmd runnerops.HostedCommand) (bool, json.RawMessage, error) {
			return s.claimHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input})
		},
		CompleteHostedOperation: func(ctx context.Context, cmd runnerops.HostedCommand, value any) (json.RawMessage, error) {
			return s.completeHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input}, value)
		},
		MarkUrgentRunnerUpdate: s.markUrgentRunnerUpdateCommand,
		CreateRunnerEnrollment: s.createRunnerEnrollmentCommand,
		RevokeRunnerEnrollment: s.revokeRunnerEnrollmentCommand,
		RevokeRunnerIdentity:   s.revokeRunnerIdentityCommand,
		ApplyRunnerUpdate:      s.applyRunnerUpdateCommand,
		UpdateRunnerCapacity:   s.updateRunnerCapacityCommand,
		ClearCapacityOutages:   s.clearCapacityOutagesCommand,
		UpdateRunnerRouting: func(ctx context.Context, scope hubscope.NativeScope, resource string, req runnerfleet.RunnerRoutingRequest) (any, error) {
			return s.updateRunnerRoutingCommand(ctx, scope, resource, runnerRoutingRequest(req))
		},
		UpdateRunnerHost: s.updateRunnerHostCommand,
		APITTL:           apiTTL,
		PrepareLandingRenewal: func(ctx context.Context, scope hubscope.NativeScope, leaseID string, capacity int) (*runnerops.LandingRenewal, error) {
			p, err := s.prepareNativeLandingRenewal(ctx, scope, leaseID, capacity)
			if p == nil || err != nil {
				return nil, err
			}
			return &runnerops.LandingRenewal{Lease: p.lease, Prepared: p.prepared}, nil
		},
		ReserveLandingRenewal: func(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, p *runnerops.LandingRenewal, lease leasestore.Lease, capacity int64) (int64, error) {
			if p == nil {
				return s.reserveNativeLandingRenewal(ctx, w, scope, nil, lease, capacity)
			}
			return s.reserveNativeLandingRenewal(ctx, w, scope, &nativeLandingRenewal{lease: p.Lease, prepared: p.Prepared}, lease, capacity)
		},
		CheckLegacyLeaseSelector: s.checkLegacyLeaseSelector,
		ReadAttemptRun:           s.readNativeAttemptRunTenant,
		ReadNativeRunCommand:     s.readNativeRunCommand,
		WriteNativeRunCommand:    s.writeNativeRunCommand,
		ValidateHumanLease: func(ctx context.Context, r tenantstore.Reader, authority *NativeLeaseAuthority) error {
			return (tenantNativeRunEventParticipant{service: s}).validateNativeLeaseMutation(ctx, r, authority, true)
		},
		ValidateNativeRunEvent:   validateNativeRunEvent,
		ValidateDetailReference:  validateNativeDetailReference,
		AttemptFailureSummary:    attemptFailureSummary,
		NativeRunCleanupRequired: nativeRunCleanupRequired,
		LeaseReleasedTenant:      leaseReleased,
		SignalNativeDispatch:     s.signalNativeDispatch,
	})
}

func (s *Service) hostedFleet(c echo.Context) error {
	ctx := c.Request().Context()
	credential, _, err := s.appCredential(c)
	if err != nil {
		return s.hostedAPIError(c, err)
	}
	var result any
	switch c.QueryParam("include") {
	case "names":
		if s.config.TenantRepository == nil {
			return s.NativeAPIError(c, nativeUnavailable("Runner fleet storage is unavailable"))
		}
		var names map[string]hostedRunnerName
		names, err = s.readHostedRunnerNamesTenant(ctx, true)
		result = struct {
			RunnerNames map[string]hostedRunnerName `json:"runner_names"`
		}{RunnerNames: names}
	case "host_metrics":
		var from, to time.Time
		for _, bound := range []struct {
			name  string
			value *time.Time
		}{{"from", &from}, {"to", &to}} {
			if raw := c.QueryParam(bound.name); raw != "" {
				*bound.value, err = time.Parse(time.RFC3339, raw)
				if err != nil {
					return s.NativeAPIError(c, hubapi.NativePublicInvalid("Host history timestamps must use RFC3339"))
				}
			}
		}
		result, err = s.readHostedRunnerHostHistory(ctx, credential, c.QueryParam("runner_id"), from, to)
	default:
		result, err = s.readHostedFleet(ctx, credential)
	}
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	if err := s.hostedAudit(ctx, credential.Hosted, "action", "GET "+c.Path(), "", http.StatusOK); err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, result)
}
func (s *Service) readHostedFleet(ctx context.Context, credential hubapi.APICredential) (hostedFleetResponse, error) {
	return s.runnerOps().ReadHostedFleet(ctx, credential)
}
func (s *Service) readHostedRunnerNamesTenant(ctx context.Context, includeActive bool) (map[string]hostedRunnerName, error) {
	return s.runnerOps().ReadHostedRunnerNamesTenant(ctx, includeActive)
}
func (s *Service) readHostedRunnerHostHistory(ctx context.Context, credential hubapi.APICredential, runnerID string, from, to time.Time) ([]runnerHostHour, error) {
	return s.runnerOps().ReadHostedRunnerHostHistory(ctx, credential, runnerID, from, to)
}
func (s *Service) hostedPlanUsageTenant(ctx context.Context, unlimited ...string) (hostedplans.HostedEntitlement, error) {
	return s.runnerOps().HostedPlanUsageTenant(ctx, unlimited...)
}
func (s *Service) readHostedFleetSnapshotTenant(ctx context.Context, credential hubapi.APICredential, projects []appBootstrapProject, selectedProject tracker.ProjectID, now time.Time) (hostedFleetResponse, []scopedProviderAccount, error) {
	mapped := make([]runnerops.BootstrapProject, len(projects))
	for i, p := range projects {
		mapped[i] = runnerops.BootstrapProject{ID: p.ID, Name: p.Name, CanManageRunners: p.CanManageRunners}
	}
	return s.runnerOps().ReadHostedFleetSnapshotTenant(ctx, credential, mapped, selectedProject, now)
}
func (s *Service) hubFleetReadPermitted(name string, credential hubapi.APICredential) bool {
	return s.runnerOps().FleetReadPermitted(name, credential)
}
func (e hubFleetExecutor) OpenConnection(ctx context.Context) error {
	return e.service.runnerOps().OpenFleetConnection(ctx)
}
func (e hubFleetExecutor) ListTools(ctx context.Context) ([]operatortool.Definition, error) {
	return e.service.runnerOps().ListFleetTools(ctx)
}
func (e hubFleetExecutor) Execute(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	return e.service.runnerOps().ExecuteFleetTool(ctx, call)
}
func (e hubFleetExecutor) proposal(ctx context.Context, name string, arguments json.RawMessage) (chatpkg.Action, error) {
	return e.service.runnerOps().ProposeFleetAction(ctx, name, arguments)
}
func (e hubFleetExecutor) ExecuteAction(ctx context.Context, a chatpkg.Action) (chatpkg.ActionExecution, error) {
	return e.service.runnerOps().ExecuteFleetAction(ctx, a)
}
func (e hubFleetExecutor) actionResult(ctx context.Context, a chatpkg.Action) (operatortool.Result, error) {
	return e.service.runnerOps().FleetActionResult(ctx, a)
}
func (e hubFleetExecutor) AuditAction(ctx context.Context, a chatpkg.Action, outcome string) {
	e.service.runnerOps().AuditFleetAction(ctx, a, outcome)
}

func (s *Service) nativeLeaseReader(r tenantstore.Reader, scope hubscope.NativeScope) *nativeLeaseCommandReader {
	_, compact := s.config.NativeRunEvents.(tenantNativeRunEventParticipant)
	return runnerops.NewLeaseCommandReader(r, scope.Project, compact)
}
func (s *Service) renewNativeLeaseTenant(c echo.Context) error {
	return s.runnerOps().RenewNativeLeaseTenant(c)
}
func (s *Service) releaseNativeLeaseTenant(c echo.Context) error {
	return s.runnerOps().ReleaseNativeLeaseTenant(c)
}
func (s *Service) respondNativeLeaseTenant(c echo.Context, scope hubscope.NativeScope, leaseID string) error {
	return s.runnerOps().RespondNativeLeaseTenant(c, scope, leaseID)
}
func (s *Service) recordPreparedLeaseCancellation(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, lease leasestore.Lease, prepared *preparedNativeLeaseCancellation) error {
	return s.runnerOps().RecordPreparedLeaseCancellation(ctx, w, scope, lease, prepared)
}
func (s *Service) prepareNativeLeaseCancellationTenant(ctx context.Context, scope hubscope.NativeScope, leaseID string, request tracker.NativeLeaseMutation) (*preparedNativeLeaseCancellation, error) {
	return s.runnerOps().PrepareLeaseCancellationTenant(ctx, scope, leaseID, request, false)
}
func (s *Service) prepareLeaseCancellationTenant(ctx context.Context, scope hubscope.NativeScope, leaseID string, request tracker.NativeLeaseMutation, human bool) (*preparedNativeLeaseCancellation, error) {
	return s.runnerOps().PrepareLeaseCancellationTenant(ctx, scope, leaseID, request, human)
}
func (s *Service) prepareExpiredNativeLeaseCancellation(ctx context.Context, scope hubscope.NativeScope, issueID int64, includeReleased bool) (*preparedNativeLeaseCancellation, error) {
	return s.runnerOps().PrepareExpiredNativeLeaseCancellation(ctx, scope, issueID, includeReleased)
}

func (s *Service) authenticateTenantAPIHash(ctx context.Context, organization tracker.OrganizationID, hash, renewalRunner, renewalOrganization string) (hubapi.APICredential, int, error) {
	return s.authenticateRepositoryAPIHash(ctx, s.config.TenantRepository, organization, hash, renewalRunner, renewalOrganization)
}
func (s *Service) authenticateRepositoryAPIHash(ctx context.Context, repository tenantstore.Repository, organization tracker.OrganizationID, hash, renewalRunner, renewalOrganization string) (hubapi.APICredential, int, error) {
	return hubscope.NativeCredentialResult(s.requestAuth().AuthenticateRepositoryAPIHash(ctx, repository, organization, hash, renewalRunner, renewalOrganization))
}

func (s *Service) authorizeRunnerCapacity(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope) error {
	return hubapi.FromFeatureError(s.runnerAdviceService().Authorize(ctx, reader, s.authInput(scope)))
}
func (s *Service) readRunnerCapacity(ctx context.Context, scope hubscope.NativeScope, resource, backend string) (any, error) {
	value, err := s.runnerAdviceService().Read(ctx, s.authInput(scope), resource, backend)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) updateRunnerCapacityCommand(ctx context.Context, scope hubscope.NativeScope, resource string, request runnerCapacityChange) (any, error) {
	return s.persistRunnerCapacityCommand(ctx, scope, resource, request)
}

func (e hubProjectExecutor) runnerProjectDiagnostics(ctx context.Context, args operatortool.LocalProjectArguments) (operatortool.Result, error) {
	scope, err := e.projectScope(ctx)
	if err != nil {
		return operatortool.Result{}, err
	}
	page, err := e.service.readRunnerProjectDiagnostics(ctx, scope, args)
	if err != nil {
		return operatortool.Result{}, err
	}
	return hubProjectResult(page)
}

func (s *Service) registerRunnerRoutes(e *echo.Echo) {
	s.registerRunnerUpdateRoutes(e)
	s.registerRunnerEnrollmentRoutes(e)
	s.registerRunnerAdviceRoutes(e)
	admin := s.requireInstanceAdmin()
	worker := s.requireAPIScope(hubapi.APIScopeWorker)
	e.GET(runnerBase+"/:runner", s.getRunnerIdentity, worker)
	e.PUT(runnerBase+"/:runner/signing-key", s.updateRunnerSigningKey, worker)
	e.POST(runnerBase+"/:runner/renew", s.renewRunnerIdentity, worker)
	e.POST(runnerBase+"/:runner/rotate", s.rotateRunnerIdentity, worker)
	e.DELETE(runnerBase+"/:runner", s.revokeRunnerIdentity, admin)
	e.GET(runnerBase, s.listRunnerRouting, admin)
	e.GET(runnerBase+"/:runner/routing", s.getRunnerRouting, s.requireAPIScope(hubapi.APIScopeWorker, hubapi.APIScopeAdmin))
	e.PUT(runnerBase+"/:runner/routing", s.updateRunnerRouting, admin)
	e.PUT(runnerBase+"/:runner/state", s.updateRunnerSelfState, worker)
	e.PUT(runnerBase+"/:runner/capacity", s.updateRunnerCapacity, admin)
	e.GET("/api/v2/organizations/:organization/provider-capacity", s.getProviderCapacityDeclarations, admin)
	e.PUT("/api/v2/organizations/:organization/provider-capacity", s.putProviderCapacityDeclarations, admin)
	e.PUT("/api/v2/organizations/:organization/machines/:machine/routing", s.updateRunnerHost, admin)
	e.POST(hubapi.NativeBase+"/leases/:lease/validate", s.validateRunnerLease, s.RequireNativeScope(hubapi.APIScopeWorker))
	e.POST(hubapi.NativeBase+"/machines/:machine/heartbeat", s.heartbeatNativeMachine, s.RequireNativeScope(hubapi.APIScopeWorker))
}

func (s *Service) runnerEnrollmentService() *runnerenroll.Service {
	return runnerenroll.New(runnerenroll.Deps{
		Repository: s.config.TenantRepository, Now: s.config.Clock, NewID: hubapi.NewID,
		GenerateToken: s.config.Deps().GenerateToken, TokenFingerprint: hubapi.TokenFingerprint, WorkerScope: string(hubapi.APIScopeWorker),
		ApplyUsage: s.ApplyRunnerTenantUsage, CheckAdmission: s.checkRunnerAdmission,
		ValidPlatform: validRunnerPlatform, ValidSpriteSlug: validSpritesSlug,
	})
}
func (s *Service) createRunnerEnrollmentCommand(ctx context.Context, scope hubscope.NativeScope, request runnerauth.EnrollmentRequest) (any, error) {
	scope, err := s.runnerEnrollmentScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	value, err := s.runnerEnrollmentService().Create(ctx, s.authorization().Scope(scope), request)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) revokeRunnerEnrollmentCommand(ctx context.Context, scope hubscope.NativeScope, resource string) (any, error) {
	scope, err := s.runnerEnrollmentScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	value, err := s.runnerEnrollmentService().Revoke(ctx, s.authorization().Scope(scope), resource)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) runnerEnrollmentScope(ctx context.Context, scope hubscope.NativeScope) (hubscope.NativeScope, error) {
	scope.RequireHostedAdmin = scope.Credential.Hosted == nil
	if scope.Credential.Hosted == nil {
		return scope, nil
	}
	if err := s.requireHostedRunnerAdministration(ctx, scope.Credential); err != nil {
		return scope, err
	}
	scope.Credential.ManageRunners = true
	return scope, nil
}
func (s *Service) registerRunnerEnrollmentRoutes(e *echo.Echo) {
	runnerenroll.RegisterRoutes(e.Group(""), runnerenroll.HTTPDeps{
		Service: s.runnerEnrollmentService, Auth: s.requestAuth,
		Credential: func(c echo.Context) (hubauth.Credential, bool) {
			credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
			return hubscope.AuthCredential(credential), ok
		},
		Admin:   s.requireInstanceAdmin(),
		Error:   func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
		Invalid: s.InvalidAPIRequest,
	})
}

func recommendRunner(r runnerauth.Routing, hours []recommendationHour, runs []recommendationRun) (runnerRecommendation, error) {
	return runneradvice.Recommend(r, hours, runs)
}
func runnerRecommendationFromFacts(r runnerauth.Routing, hours []recommendationHour, facts reportstore.RunnerCapacityFacts) (runnerRecommendation, error) {
	return runneradvice.FromFacts(r, hours, facts)
}
func recommendationHoursFromSegments(segments []hostmetrics.Summary) ([]recommendationHour, error) {
	return runneradvice.HoursFromSegments(segments)
}
func (s *Service) runnerAdviceService() *runneradvice.Service {
	return runneradvice.New(runneradvice.Deps{
		Repository: s.config.TenantRepository, Now: s.config.Clock, Auth: s.requestAuth, RecordError: hubapi.ProjectRecordError,
		ReadRouting: func(ctx context.Context, input hubauth.Input, resource string) (runnerauth.Runner, error) {
			return s.readRunnerRouting(ctx, hubscope.ScopeFromAuthInput(input), resource)
		},
		CapacityView: func(ctx context.Context, runner runnerauth.Runner, backend string, now time.Time) (runnerauth.CapacityView, error) {
			return s.runnerCapacityView(ctx, nil, runner, backend, now)
		},
	})
}
func (s *Service) registerRunnerAdviceRoutes(e *echo.Echo) {
	runneradvice.RegisterRoutes(e.Group(""), runneradvice.HTTPDeps{
		Service: s.runnerAdviceService,
		Credential: func(c echo.Context) (hubauth.Credential, bool) {
			credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
			return hubscope.AuthCredential(credential), ok
		},
		Admin: s.requireInstanceAdmin(),
		Error: func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
	})
}
func (s *Service) readRunnerHostHistory(ctx context.Context, organization tracker.OrganizationID, runner string, from, to time.Time) ([]runnerHostHour, error) {
	history, err := s.runnerAdviceService().HostHistory(ctx, organization, runner, from, to)
	return history, hubapi.FromFeatureError(err)
}

func (s *Service) runnerRepositoriesService() *runnerrepos.Service {
	db := s.database
	return runnerrepos.New(runnerrepos.Deps{
		Repository: s.config.TenantRepository, Now: s.config.Clock, Details: s.RunDetailStore, Auth: s.requestAuth,
		RequireFeature: func(ctx context.Context, r billingstore.Reader, feature string, at time.Time) error {
			return hubapi.FromFeatureError(db.plansService().RequireFeatureRecord(ctx, r, feature, at))
		}, ApplyUsage: s.ApplyRunnerTenantUsage, RecordError: hubapi.ProjectRecordError,
	})
}
func (s *Service) registerRunnerRepositoryRoutes(e *echo.Echo) {
	runnerrepos.RegisterRoutes(e.Group(""), runnerrepos.HTTPDeps{
		Service: s.runnerRepositoriesService, Admin: s.requireOnboardingAdmin(), Worker: s.RequireNativeScope(hubapi.APIScopeWorker),
		Input:   func(c echo.Context) hubauth.Input { return s.authInput(hubscope.NativeRequestScope(c)) },
		Feature: hostedMutationFeature, Decode: hubapi.DecodeAPIJSON,
		Error:   func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
		Invalid: s.InvalidAPIRequest,
	})
}
func runnerRepositoryReportRoute(path string) bool { return runnerrepos.ReportRoute(path) }
func (s *Service) authorizeRunnerRepositoryProject(ctx context.Context, scope hubscope.NativeScope) error {
	return hubapi.FromFeatureError(s.runnerRepositoriesService().AuthorizeProject(ctx, s.authInput(scope)))
}

func (s *Service) runnerUpdateService() *runnerupdate.Service {
	return runnerupdate.New(runnerupdate.Deps{
		Repository: s.config.TenantRepository, Now: s.config.Clock, Version: s.config.Version,
		ReleaseClient: s.config.RunnerReleaseClient, VerifySignature: s.config.Deps().VerifyReleaseSignature,
		Published: &s.runnerPublishedReleases, ApplyUsage: s.ApplyRunnerTenantUsage, Details: s.RunDetailStore, ContentContext: s.ContentContext,
		OnUrgentMarked: s.wakeSpritesForUrgentUpdate,
	})
}
func minimumRunnerVersion(version string) string { return runnerupdate.MinimumVersion(version) }
func runnerClaimRefusal(minimum, reported string) string {
	return runnerupdate.ClaimRefusal(minimum, reported)
}
func runnerVersionError(minimum, reported string) error {
	return hubapi.FromFeatureError(runnerupdate.VersionError(minimum, reported))
}
func (s *Service) runnerReleasePublished(ctx context.Context, version, platform, architecture string) bool {
	return s.runnerUpdateService().ReleasePublished(ctx, version, platform, architecture)
}
func (s *Service) recordWorkerHubVersion(previous *tracker.NativeRunData, current *tracker.NativeRunData) {
	s.runnerUpdateService().RecordWorkerHubVersion(previous, current)
}
func (s *Service) storeRunnerUpdateObservationTenant(ctx context.Context, writer tenantstore.Writer, identity runnerstore.Identity, report *runnerauth.UpdateObservation, protocol int, version, platform, architecture string, now time.Time, releasePublished bool) error {
	return hubapi.FromFeatureError(s.runnerUpdateService().StoreObservation(ctx, writer, identity, report, protocol, version, platform, architecture, now, releasePublished))
}
func (s *Service) readRunnerUpdate(ctx context.Context, scope hubscope.NativeScope, resource string) (any, error) {
	scope.ManagedRunner = resource
	value, err := s.runnerUpdateService().View(ctx, s.authorization().Scope(scope), resource)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) applyRunnerUpdateCommand(ctx context.Context, scope hubscope.NativeScope, resource string, request runnerUpdateChange) (any, error) {
	scope.ManagedRunner = resource
	value, err := s.runnerUpdateService().Apply(ctx, s.authorization().Scope(scope), resource, request)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) readUrgentRunnerUpdateCommand(ctx context.Context, scope hubscope.NativeScope) (any, error) {
	value, err := s.runnerUpdateService().ReadUrgent(ctx, s.authorization().Scope(scope))
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) markUrgentRunnerUpdateCommand(ctx context.Context, scope hubscope.NativeScope, request urgentRunnerUpdateChange) (any, error) {
	value, err := s.runnerUpdateService().MarkUrgent(ctx, s.authorization().Scope(scope), request)
	return value, hubapi.FromFeatureError(err)
}
func (s *Service) registerRunnerUpdateRoutes(e *echo.Echo) {
	runnerupdate.RegisterRoutes(e.Group(""), runnerupdate.HTTPDeps{
		Service: s.runnerUpdateService, Auth: s.requestAuth,
		Credential: func(c echo.Context) (hubauth.Credential, bool) {
			credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
			return hubscope.AuthCredential(credential), ok
		},
		Admin: s.requireInstanceAdmin(), Worker: s.requireAPIScope(hubapi.APIScopeWorker),
		Error:   func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) },
		Invalid: s.InvalidAPIRequest,
	})
}
