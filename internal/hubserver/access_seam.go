package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessdirectory"
	"github.com/digitaldrywood/detent/internal/hubserver/accessinvites"
	"github.com/digitaldrywood/detent/internal/hubserver/accessmembers"
	"github.com/digitaldrywood/detent/internal/hubserver/accessops"
	"github.com/digitaldrywood/detent/internal/hubserver/accessreceipts"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/platformusers"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type accessMemberPreparation = accessmembers.Preparation
type SecretCursor = accessops.SecretCursor

func (s *Service) accessOps() *accessops.Service {
	deps := s.config.Deps()
	return accessops.New(accessops.Deps{
		Repository:               s.config.AccessRepository,
		Organization:             s.accessOrganization(),
		Clock:                    s.config.Clock,
		Logger:                   s.config.Logger,
		BusyTimeout:              s.config.BusyTimeout,
		SecretKeys:               s.config.SecretKeys,
		SpritesHTTPClient:        s.config.SpritesHTTPClient,
		CredentialMaintenance:    s.config.CredentialMaintenance,
		Hosted:                   s.config.Hosted,
		OrganizationBase:         hostedOrganizationBase,
		FlySpritesToken:          flySpritesToken,
		ErrHostedDatabaseBinding: ErrHostedDatabaseBinding,
		AuthorizeScope:           s.AuthorizeAccessScope,
		AccessAuthority:          s.accessAuthority,
		HostedMutationIdentity:   s.hostedMutationIdentity,
		HostedMemberIdentity:     s.hostedMemberIdentity,
		HostedMemberResponse:     s.hostedMemberResponse,
		HostedMemberByID:         s.hostedMemberByID,
		HostedManagedMember:      s.hostedManagedMemberFor,
		HostedGrant:              s.hostedGrant,
		HostedKeyCredential:      s.hostedKeyCredentialFor,
		ResolveProjectAccess:     resolveHostedProjectAccess,
		ValidAPIScope:            validAPIScope,
		GenerateToken:            deps.GenerateToken,
		NewTokenID:               deps.NewTokenID,
		NewCursorSecret: func(org tracker.OrganizationID) (accessstore.Secret, accessstore.SecretAudit, error) {
			return newNativeCursorSecret(s.config, org)
		},
		RunDetailStore: s.RunDetailStore,
		DecodeAccountFields: func(event string) accessops.AccountReceipt {
			r := decodeAccountFields(event)
			return accessops.AccountReceipt{Kind: r.Kind, Retry: r.Retry}
		},
		ClaimHostedOperation: func(ctx context.Context, cmd accessops.HostedCommand) (bool, json.RawMessage, error) {
			return s.claimHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input})
		},
		AbandonHostedOperation: func(ctx context.Context, cmd accessops.HostedCommand) {
			s.abandonHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input})
		},
		CompleteHostedOperation: func(ctx context.Context, cmd accessops.HostedCommand, value any) (json.RawMessage, error) {
			return s.completeHostedOperation(ctx, hostedCommand{actor: cmd.Actor, operation: cmd.Operation, key: cmd.Key, input: cmd.Input}, value)
		},
		ReserveInvitationSeat: s.reserveHostedInvitationSeatFor,
		PlanEntitlement: func(ctx context.Context, now time.Time) (accessops.PlanEntitlement, error) {
			runtimePlans := s.database.plansService().Plans()
			if runtimePlans == nil {
				return accessops.PlanEntitlement{}, errors.New("hosted entitlements are disabled")
			}
			entitlement, err := hubapi.FeatureResult(s.database.plansService().Entitlement(ctx, nil, now))
			if err != nil {
				return accessops.PlanEntitlement{}, err
			}
			return accessops.PlanEntitlement{InvitationSeconds: runtimePlans.InvitationSeconds, MemberAllowance: entitlement.Allowances["members"]}, nil
		},
		SecretActor:            secretActor,
		ValidateSpritesToken:   validateSpritesToken,
		FallbackSpritesSecret:  ResolveSpritesSecret,
		APIBearerToken:         apiBearerToken,
		AuthenticateAPIRequest: s.authenticateAPIRequest,
		NativeAPIError:         func(c echo.Context, err error) error { return s.NativeAPIError(c, err) },
		HostedJSONError:        s.hostedJSONError,
		HostedAudit:            s.hostedAudit,
	})
}

func nativeUnavailable(message string) error { return accessops.NativeUnavailable(message) }
func accessTokenResponse(row accessstore.Credential) hubapi.TokenResponse {
	return accessops.TokenResponse(row)
}
func validateCredentialMaintenance(cfg Config) error {
	return accessops.ValidateCredentialMaintenance(cfg.CredentialMaintenance, cfg.Hosted, cfg.ListenAddress, cfg.TrustedProxy)
}

func (s *Service) AccessRead(ctx context.Context, organization tracker.OrganizationID, read func(tenantstore.Reader) error) error {
	if s.config.AccessRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.config.AccessRepository.ReadTenant(ctx, organization, corestore.Serving, read)
}
func (s *Service) accessWrite(ctx context.Context, organization tracker.OrganizationID, write func(tenantstore.Writer) error) error {
	if s.config.AccessRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	return s.config.AccessRepository.WriteTenant(ctx, organization, corestore.Serving, write)
}
func (s *Service) accessOrganization() tracker.OrganizationID {
	if s.config.Hosted == nil {
		return tracker.OrganizationID(s.localOrganization)
	}
	return tracker.OrganizationID(s.config.Hosted.OrganizationID)
}
func (s *Service) accessAuthority(scope hubscope.NativeScope, write bool) accessstore.Authority {
	return hubauth.Authority(s.authInput(scope), write)
}
func (s *Service) AuthorizeAccessScope(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error {
	if scope.ProgressOrigin != nil && nativeProgressActor(scope) && scope.Credential.ID == nativeProgressHubCredentialID {
		if err := scope.ProgressOrigin.AuthorizePlatformDefect(s, scope.Organization, scope.Project); err != nil {
			return err
		}
		return nil
	}
	return hubapi.FromFeatureError(s.requestAuth().Authorize(ctx, r, s.authInput(scope), write))
}
func (s *Service) accessWebSession(ctx context.Context, hash string, now time.Time) (auth.Session, error) {
	return s.requestAuth().StoredSession(ctx, hash, now)
}
func (s *Service) authenticateAccessHash(ctx context.Context, hash, renewalRunner, renewalOrganization string) (hubapi.APICredential, int, error) {
	return hubscope.NativeCredentialResult(s.requestAuth().AuthenticateAccessHash(ctx, hash, renewalRunner, renewalOrganization))
}
func (s *Service) activeAccessMember(ctx context.Context, user string) (accessstore.Member, error) {
	return s.requestAuth().ActiveMember(ctx, user)
}

func (s *Service) sharedAccessSession(ctx context.Context, c echo.Context, claims cloudassert.Claims) (auth.Session, string, error) {
	session, hash, err := s.requestAuth().SharedAccessSession(ctx, c, claims)
	return session, hash, hubapi.FromFeatureError(err)
}
func (s *Service) entryAccessKeyCredential(ctx context.Context, claims cloudassert.Claims) (hubapi.APICredential, int, error) {
	return hubscope.NativeCredentialResult(s.requestAuth().EntryKeyCredential(ctx, claims))
}
func (s *Service) ensureEntryServicePrincipal(ctx context.Context, claims cloudassert.Claims) error {
	return s.requestAuth().EnsureEntryServicePrincipal(ctx, claims)
}

func (s *Service) accessDirectoryService() *accessdirectory.Service {
	return accessdirectory.New(accessdirectory.Deps{Repository: s.config.AccessRepository, Organization: s.accessOrganization(), Now: s.config.Clock, Claims: hostedSharedClaims, Error: func(c echo.Context, err error) error { return s.NativeAPIError(c, hubapi.FromFeatureError(err)) }, Invalid: s.InvalidAPIRequest})
}
func (s *Service) hostedPlatformUsers(c echo.Context) error {
	return s.accessDirectoryService().ServeHTTP(c)
}
func (s *Service) hostedAccessPlatformUsers(c echo.Context, ctx context.Context, query platformusers.Query, input platformusers.Query, result platformusers.TenantResult) error {
	return s.accessDirectoryService().Search(c, ctx, query, input, result)
}

func (s *Service) accessInvitesService() *accessinvites.Service {
	return accessinvites.New(accessinvites.Deps{Repository: s.config.AccessRepository, Organization: s.accessOrganization(), Now: s.config.Clock, Provider: s.config.Hosted.Provider, Auth: s.requestAuth(), Members: s.accessMembersService(), StaffEmails: s.config.Hosted.StaffEmails, Classify: hubscope.OperatorAuthorizationError})
}
func (s *Service) acceptAccessInvitation(ctx context.Context, identity auth.Identity, token string, byID bool) error {
	return hubapi.FromFeatureError(s.accessInvitesService().Accept(ctx, identity, token, byID))
}

func (s *Service) accessMembersService() *accessmembers.Service {
	return accessmembers.New(accessmembers.Deps{Repository: s.config.AccessRepository, Organization: s.accessOrganization(), Now: s.config.Clock, GenerateToken: s.config.Deps().GenerateToken})
}
func (s *Service) prepareAccessMember(ctx context.Context, identity auth.Identity) (accessMemberPreparation, error) {
	prepared, err := s.accessMembersService().Prepare(ctx, identity)
	return prepared, hubapi.FromFeatureError(err)
}
func (s *Service) storeAccessMember(ctx context.Context, w tenantstore.Writer, identity auth.Identity, membership auth.Membership, prepared accessMemberPreparation) error {
	return hubapi.FromFeatureError(s.accessMembersService().Store(ctx, w, identity, membership, prepared))
}
func (s *Service) addHostedMember(ctx context.Context, identity auth.Identity, membership auth.Membership) error {
	return s.storeHostedMember(ctx, identity, membership, "")
}
func (s *Service) storeHostedMember(ctx context.Context, identity auth.Identity, membership auth.Membership, organizationName string) error {
	return hubapi.FromFeatureError(s.accessMembersService().Publish(ctx, identity, membership, organizationName))
}

func (s *Service) accessReceiptsService() *accessreceipts.Service {
	return accessreceipts.New(accessreceipts.Deps{Repository: s.config.AccessRepository, TenantRepository: s.config.TenantRepository, Organization: tracker.OrganizationID(s.appOrganizationID()), Now: s.config.Clock, Details: s.RunDetailStore(), ResolveJSON: func(ctx context.Context, raw []byte) ([]byte, error) {
		return hubcontent.ResolveStorageJSON(s.ContentContext(ctx), raw)
	}})
}
func (s *Service) accessReceiptCommand(ctx context.Context, c hostedCommand) accessreceipts.Command {
	return accessreceipts.Command{Organization: tracker.OrganizationID(s.commandOrganization(ctx, c)), Actor: c.actor, Operation: c.operation, Key: c.key, Input: c.input}
}
func (s *Service) readHostedOperationRecord(ctx context.Context, c hostedCommand) (json.RawMessage, bool, error) {
	raw, found, err := s.accessReceiptsService().Read(ctx, s.accessReceiptCommand(ctx, c))
	return raw, found, hubapi.FromFeatureError(err)
}
func (s *Service) claimHostedOperationRecord(ctx context.Context, c hostedCommand) (bool, json.RawMessage, error) {
	claimed, raw, err := s.accessReceiptsService().Claim(ctx, s.accessReceiptCommand(ctx, c))
	return claimed, raw, hubapi.FromFeatureError(err)
}
func (s *Service) completeHostedOperationRecord(ctx context.Context, c hostedCommand, value any) (json.RawMessage, error) {
	raw, err := s.accessReceiptsService().Complete(ctx, s.accessReceiptCommand(ctx, c), value)
	return raw, hubapi.FromFeatureError(err)
}
func (s *Service) abandonHostedOperationRecord(ctx context.Context, c hostedCommand) error {
	return hubapi.FromFeatureError(s.accessReceiptsService().Abandon(ctx, s.accessReceiptCommand(ctx, c)))
}
func (s *Service) retainHostedOperationRecords(ctx context.Context, cutoff time.Time) error {
	return hubapi.FromFeatureError(s.accessReceiptsService().Retain(ctx, cutoff))
}
func (s *Service) retainHostedOperationRecordsBudget(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	expired, err := s.accessReceiptsService().RetainBudget(ctx, cutoff, limit)
	return expired, hubapi.FromFeatureError(err)
}

func (s *Service) accessMemberEmails(ctx context.Context) (map[string]string, error) {
	return s.accessOps().MemberEmails(ctx)
}
func (s *Service) accessMemberGrants(ctx context.Context) (map[string][]hostedMemberGrant, error) {
	return s.accessOps().MemberGrants(ctx)
}
func (s *Service) accessPendingInvitations(ctx context.Context) ([]hostedInvitationView, error) {
	return s.accessOps().PendingInvitations(ctx)
}
func (s *Service) changeAccessGrant(ctx context.Context, credential hubapi.APICredential, user, project string, write, runner, revoke bool) error {
	return s.accessOps().ChangeGrant(ctx, credential, user, project, write, runner, revoke)
}
func (s *Service) accessMemberResponse(ctx context.Context, membership auth.Membership) (hostedMemberView, error) {
	return s.accessOps().MemberResponse(ctx, membership)
}
func (s *Service) hostedMembersFor(ctx context.Context, credential hubapi.APICredential) (hostedMembersResponse, error) {
	return s.accessOps().HostedMembers(ctx, credential)
}
func (s *Service) inviteHostedMemberFor(ctx context.Context, credential hubapi.APICredential, email, role, key string, grants []hostedMemberGrant) (hostedInvitationView, error) {
	return s.accessOps().InviteMember(ctx, credential, email, role, key, grants)
}
func (s *Service) removeHostedMemberFor(ctx context.Context, credential hubapi.APICredential, id string) error {
	return s.accessOps().RemoveMember(ctx, credential, id)
}
func (s *Service) changeHostedRoleFor(ctx context.Context, credential hubapi.APICredential, id, role string) (hostedMemberView, error) {
	return s.accessOps().ChangeHostedRole(ctx, credential, id, role)
}
func (s *Service) changeHostedGrantFor(ctx context.Context, credential hubapi.APICredential, id, project string, write, runner, revoke bool) (hostedMemberView, error) {
	return s.accessOps().ChangeHostedGrant(ctx, credential, id, project, write, runner, revoke)
}
func (s *Service) revokeHostedInvitationFor(ctx context.Context, credential hubapi.APICredential, id string) error {
	return s.accessOps().RevokeInvitation(ctx, credential, id)
}
func (s *Service) resendHostedInvitationFor(ctx context.Context, credential hubapi.APICredential, id string) error {
	return s.accessOps().ResendInvitation(ctx, credential, id)
}
func (s *Service) pendingHostedInvitationFor(ctx context.Context, credential hubapi.APICredential, id string) (hostedInvitationView, error) {
	return s.accessOps().PendingInvitation(ctx, credential, id)
}
func (s *Service) sendReservedHostedInvitationFor(ctx context.Context, credential hubapi.APICredential, email, role string, grants []hostedMemberGrant) (hostedInvitationView, error) {
	return s.accessOps().SendReservedInvitation(ctx, credential, email, role, grants)
}
func (s *Service) validateHostedInvitationGrants(ctx context.Context, credential hubapi.APICredential, email string, grants []hostedMemberGrant) error {
	return s.accessOps().ValidateHostedInvitationGrants(ctx, credential, email, grants)
}
func (s *Service) editHostedInvitationFor(ctx context.Context, credential hubapi.APICredential, id string, grants []hostedMemberGrant) error {
	return s.accessOps().EditInvitation(ctx, credential, id, grants)
}
func (s *Service) validateHostedInvitationEdit(ctx context.Context, credential hubapi.APICredential, view hostedInvitationView, grants []hostedMemberGrant) error {
	return s.accessOps().ValidateHostedInvitationEdit(ctx, credential, view, grants)
}
func (s *Service) createAccessInvitation(ctx context.Context, credential hubapi.APICredential, email, role string, grants []hostedMemberGrant) (hostedInvitationView, error) {
	return s.accessOps().CreateInvitation(ctx, credential, email, role, grants)
}
func (s *Service) editAccessInvitation(ctx context.Context, credential hubapi.APICredential, id string, grants []hostedMemberGrant) error {
	return s.accessOps().EditInvitation(ctx, credential, id, grants)
}
func (s *Service) revokeAccessInvitation(ctx context.Context, credential hubapi.APICredential, id string) error {
	return s.accessOps().RevokeInvitation(ctx, credential, id)
}
func (s *Service) reserveAccessInvitationSeat(ctx context.Context, credential hubapi.APICredential, email string) (bool, error) {
	return s.accessOps().ReserveInvitationSeat(ctx, credential, email)
}

func (s *Service) recordAccessAudit(ctx context.Context, identity *auth.HostedIdentity, event, route, project string, status int) error {
	return s.accessOps().RecordAudit(ctx, identity, event, route, project, status)
}
func (s *Service) prepareWorkItemMutationAudit(ctx context.Context, scope hubscope.NativeScope, options hubapi.NativeCommandOptions) (*accessstore.Audit, bool, error) {
	return s.accessOps().PrepareWorkItemMutationAudit(ctx, scope, options)
}
func (s *Service) logoutAccessSession(ctx context.Context, hash string, identity *auth.HostedIdentity) (operatortool.SignOutResult, error) {
	return s.accessOps().LogoutSession(ctx, hash, identity)
}
func (s *Service) recordEntryAccessKeyAudit(ctx context.Context, audit *hubscope.EntryKeyAudit, status int) error {
	return s.accessOps().RecordEntryKeyAudit(ctx, audit, status)
}
func (s *Service) recordEntryAccessKeyAuditWith(ctx context.Context, w tenantstore.Writer, audit *hubscope.EntryKeyAudit, status int) error {
	return s.accessOps().RecordEntryKeyAuditWith(ctx, w, audit, status)
}

func (s *Service) createAPITokenFor(ctx context.Context, request hubapi.TokenRequest) (hubapi.TokenResponse, error) {
	return s.accessOps().CreateToken(ctx, request)
}
func (s *Service) rotateAPITokenFor(ctx context.Context, id string) (hubapi.TokenResponse, error) {
	return s.accessOps().RotateToken(ctx, id)
}
func (s *Service) revokeAPITokenFor(ctx context.Context, id string) error {
	return s.accessOps().RevokeToken(ctx, id)
}
func (s *Service) grantNativeTokenFor(ctx context.Context, id, organization, project string) error {
	return s.accessOps().GrantNativeToken(ctx, id, organization, project)
}
func (s *Service) createNativeOrganizationFor(ctx context.Context, name string) (nativeOrganization, error) {
	org, err := s.accessOps().CreateNativeOrganization(ctx, name)
	return nativeOrganization{ID: org.ID, Name: org.Name, Slug: org.Slug}, err
}
func (s *Service) accessHostedKeys(ctx context.Context, credential hubapi.APICredential) ([]hostedAPIKey, error) {
	return s.accessOps().HostedKeys(ctx, credential)
}
func (s *Service) registerCredentialMaintenanceRoutes(e *echo.Echo) {
	admin := s.accessOps().RequireCredentialMaintenance
	e.POST("/api/v1/tokens", s.createAPIToken, admin)
	e.POST("/api/v1/tokens/:id/rotate", s.rotateAPIToken, admin)
	e.DELETE("/api/v1/tokens/:id", s.revokeAPIToken, admin)
	e.POST("/api/v2/tokens/:id/grants", s.grantNativeToken, admin)
}
func (s *Service) validateAccessHostedBinding(ctx context.Context) error {
	return s.accessOps().ValidateHostedBinding(ctx)
}

func toProjectSecretStatus(st accessops.SecretStatus) projectSecretStatus {
	return projectSecretStatus{Kind: st.Kind, Present: st.Present, OrganizationSlug: st.OrganizationSlug, KeyVersion: st.KeyVersion}
}
func (s *Service) readAccessSecretStatus(ctx context.Context, scope hubscope.NativeScope) (projectSecretStatus, error) {
	st, err := s.accessOps().ReadSecretStatus(ctx, scope)
	return toProjectSecretStatus(st), err
}
func (s *Service) accessSecretWrite(ctx context.Context, scope hubscope.NativeScope, write func(tenantstore.Writer) error) error {
	return s.accessOps().SecretWrite(ctx, scope, write)
}
func (s *Service) accessSecretAudit(scope hubscope.NativeScope, event string, version int) accessstore.SecretAudit {
	return s.accessOps().SecretAudit(scope, event, version)
}
func (s *Service) setAccessProjectSecret(c echo.Context, scope hubscope.NativeScope, token []byte) error {
	return s.accessOps().SetProjectSecret(c, scope, token, func(st accessops.SecretStatus) any { return toProjectSecretStatus(st) })
}
func (s *Service) removeAccessProjectSecret(ctx context.Context, scope hubscope.NativeScope) error {
	return s.accessOps().RemoveProjectSecret(ctx, scope)
}
func (s *Service) checkAccessSecretKeys(ctx context.Context) error {
	return s.accessOps().CheckSecretKeys(ctx)
}
func (s *Service) rewrapAccessSecrets(ctx context.Context) error {
	return s.accessOps().RewrapSecrets(ctx)
}
func (s *Service) MaintainSecret(ctx context.Context, organization tracker.OrganizationID, after SecretCursor) (SecretCursor, bool, error) {
	return s.accessOps().MaintainSecret(ctx, organization, after)
}
func (s *Service) ResolveSpritesSecret(ctx context.Context, db hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error) {
	return s.accessOps().ResolveSpritesSecret(ctx, db, scope)
}

type secretRewrapListener struct {
	net.Listener
	serving func()
}

func (l secretRewrapListener) Accept() (net.Conn, error) {
	l.serving()
	return l.Listener.Accept()
}
func (s *Service) signalSecretRewrap() { s.secretRewrapOnce.Do(func() { close(s.secretRewrapReady) }) }
func (s *Service) runSecretRewrap(ctx context.Context) {
	defer close(s.secretRewrapDone)
	select {
	case <-ctx.Done():
		return
	case <-s.secretRewrapReady:
	}
	s.rewrapSecrets(ctx)
}
func (s *Service) rewrapSecrets(ctx context.Context) {
	if s.config.SecretKeys == nil {
		return
	}
	if err := s.rewrapAccessSecrets(ctx); err != nil && ctx.Err() == nil {
		s.config.Logger.Error("rewrap tenant secrets", "error", err)
	}
}
