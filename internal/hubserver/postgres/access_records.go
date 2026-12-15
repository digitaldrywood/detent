package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/accessrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/boardviewsql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrLocalOrganizationRequired = accessrecords.ErrLocalOrganizationRequired
var ErrAccessImport = accessrecords.ErrAccessImport

const AccessImportLimit = accessrecords.AccessImportLimit

type AccessImportSource = accessrecords.AccessImportSource
type AccessImportProgress = accessrecords.AccessImportProgress
type AccessImporter = accessrecords.AccessImporter
type AccessCopyImportSource = accessrecords.AccessCopyImportSource

func publicActorNameSQL(organization, principal string) string {
	return boardviewsql.PublicActorName(organization, principal)
}

type accessAuthorizeHost struct{ s *session }

func (h accessAuthorizeHost) AccessCredential(ctx context.Context, id string) (accessstore.Credential, error) {
	return h.s.AccessCredential(ctx, id)
}

func (h accessAuthorizeHost) AccessMember(ctx context.Context, userID string) (accessstore.Member, error) {
	return h.s.AccessMember(ctx, userID)
}

func (h accessAuthorizeHost) AccessSession(ctx context.Context, tokenHash string) (accessstore.Session, error) {
	return h.s.AccessSession(ctx, tokenHash)
}

func (h accessAuthorizeHost) AccessProjectGrant(ctx context.Context, userID string, projectID tracker.ProjectID, role string) (accessstore.ProjectGrant, error) {
	return h.s.AccessProjectGrant(ctx, userID, projectID, role)
}

func (h accessAuthorizeHost) AccessTokenGrant(ctx context.Context, tokenID string, projectID tracker.ProjectID, role string) (accessstore.TokenGrant, error) {
	return h.s.AccessTokenGrant(ctx, tokenID, projectID, role)
}

func (h accessAuthorizeHost) RunnerCredentialProjectAuthorized(ctx context.Context, credentialID string, projectID tracker.ProjectID, now time.Time) (bool, error) {
	return runnerfleet.CredentialProjectAuthorized(ctx, h.s.transactionHandle(), credentialID, projectID, now)
}

type accessImportSessionHost struct{ s *session }

func (h accessImportSessionHost) AccessMember(ctx context.Context, userID string) (accessstore.Member, error) {
	return h.s.AccessMember(ctx, userID)
}

func (h accessImportSessionHost) ProjectExists(ctx context.Context, id tracker.ProjectID) error {
	_, err := h.s.Project(ctx, id)
	return err
}

func (h accessImportSessionHost) BindNeutralImportSource(ctx context.Context, arg pgquery.BindNeutralImportSourceParams) error {
	_, err := h.s.BindNeutralImportSource(ctx, arg)
	return err
}

func (h accessImportSessionHost) PutReceipt(ctx context.Context, receipt eventstore.Receipt) error {
	_, err := h.s.PutReceipt(ctx, receipt)
	return err
}

type accessImportHost struct{ r *Repository }

func (h accessImportHost) Transaction(ctx context.Context, organization tracker.OrganizationID, readOnly bool, fn func(pgcore.Transaction, accessrecords.ImportSessionHost) error) error {
	return h.r.transaction(ctx, organization, corestore.Background, readOnly, func(s *session) error {
		return fn(s.transactionHandle(), accessImportSessionHost{s: s})
	})
}

func (h accessImportHost) PinCoreImportSource(ctx context.Context, organization tracker.OrganizationID, checksum string, objects attachment.DetailStore) error {
	return h.r.PinCoreImportSource(ctx, organization, checksum, objects)
}

func (r *Repository) NewAccessImporter(ctx context.Context, source AccessImportSource) (*AccessImporter, error) {
	return accessrecords.NewAccessImporter(ctx, accessImportHost{r: r}, source)
}

func (r *Repository) ImportAccessCopy(ctx context.Context, source AccessCopyImportSource) (int64, error) {
	return accessrecords.ImportAccessCopy(ctx, accessImportHost{r: r}, source)
}

func (r *Repository) InitializeAccessCopyOrganization(ctx context.Context, source AccessCopyImportSource) error {
	return accessrecords.InitializeAccessCopyOrganization(ctx, accessImportHost{r: r}, source)
}

func (r *Repository) DesignatedLocalOrganization(ctx context.Context) (tracker.OrganizationID, error) {
	return accessrecords.DesignatedLocalOrganization(ctx, r.pool)
}

func (r *Repository) BootstrapLocalOrganization(ctx context.Context, organization accessstore.Organization, credential accessstore.Credential, identity accessstore.HubIdentity, secret accessstore.Secret, audit accessstore.SecretAudit) (tracker.OrganizationID, error) {
	if !organization.Local || credential.OrganizationID != organization.OrganizationID || identity.OrganizationID != organization.OrganizationID || secret.OrganizationID != organization.OrganizationID || secret.Kind != accessstore.NativeCursorKeyKind {
		return "", corestore.ErrTenantMismatch
	}
	var selected tracker.OrganizationID
	err := r.transaction(ctx, organization.OrganizationID, corestore.Serving, false, func(s *session) error {
		var err error
		selected, err = accessrecords.BootstrapLocalOrganization(ctx, s.transactionHandle(), organization, credential, identity, secret, audit)
		return err
	})
	if err != nil {
		return "", err
	}
	return selected, nil
}

func (r *Repository) EnsureOrganizationSecret(ctx context.Context, row accessstore.Secret, audit accessstore.SecretAudit) (accessstore.Secret, error) {
	workload := corestore.Serving
	if request, ok := ctx.Value(readRequestKey{}).(*readRequest); ok {
		if request.repository != r || request.session.organization != row.OrganizationID {
			return accessstore.Secret{}, corestore.ErrTenantMismatch
		}
		ctx = context.WithValue(ctx, readRequestKey{}, struct{}{})
		workload = corestore.Background
	}
	var stored accessstore.Secret
	err := r.transaction(ctx, row.OrganizationID, workload, false, func(s *session) error {
		if _, err := s.AccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.EnsureOrganizationSecret(ctx, row, audit); err != nil {
			return err
		}
		var err error
		stored, err = s.AccessSecret(ctx, "", row.Kind)
		return err
	})
	return stored, err
}

func (s *session) accessLock() string {
	if s.readOnly {
		return ""
	}
	return " FOR SHARE"
}

func (s *session) AccessAccountAudit(ctx context.Context, actor, retry string) (accessstore.Audit, error) {
	return accessrecords.AccessAccountAudit(ctx, s.transactionHandle(), actor, retry)
}

func (s *session) BindAccessTenantProvider(ctx context.Context, provider string) error {
	return accessrecords.BindAccessTenantProvider(ctx, s.transactionHandle(), provider)
}

func (s *session) AccessMissingUsageGrant(ctx context.Context, user, role string) (bool, error) {
	return accessrecords.AccessMissingUsageGrant(ctx, s.transactionHandle(), user, role)
}

func (s *session) AccessCredentialHasMember(ctx context.Context, id string) (bool, error) {
	return accessrecords.AccessCredentialHasMember(ctx, s.transactionHandle(), id)
}

func (s *session) RecordAccessAudit(ctx context.Context, row accessstore.Audit) (int64, error) {
	return accessrecords.RecordAccessAudit(ctx, s.transactionHandle(), row)
}

func (s *session) AccessAudit(ctx context.Context, id int64) (accessstore.Audit, error) {
	return accessrecords.AccessAudit(ctx, s.transactionHandle(), id)
}

func (s *session) UpdateAccessKeyAudit(ctx context.Context, id int64, key, operation string, project tracker.ProjectID, resource string, status int) error {
	return accessrecords.UpdateAccessKeyAudit(ctx, s.transactionHandle(), id, key, operation, project, resource, status)
}

func (s *session) PruneAccessAuditReads(ctx context.Context, limit int) (int, error) {
	return accessrecords.PruneAccessAuditReads(ctx, s.transactionHandle(), s.readOnly, limit)
}

func (s *session) PruneAccessAuditsBefore(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	return accessrecords.PruneAccessAuditsBefore(ctx, s.transactionHandle(), s.readOnly, cutoff, limit)
}

func (s *session) AccessMembers(ctx context.Context, after string, limit int) ([]accessstore.Member, error) {
	return accessrecords.AccessMembers(ctx, s.transactionHandle(), after, limit)
}

func (s *session) AccessMembersByEmail(ctx context.Context, email, after string, limit int) ([]accessstore.Member, error) {
	return accessrecords.AccessMembersByEmail(ctx, s.transactionHandle(), email, after, limit)
}

func (s *session) AccessCredentials(ctx context.Context, after string, limit int) ([]accessstore.Credential, error) {
	return accessrecords.AccessCredentials(ctx, s.transactionHandle(), after, limit)
}

func (s *session) AccessInvitations(ctx context.Context, after string, limit int) ([]accessstore.Invitation, error) {
	return accessrecords.AccessInvitations(ctx, s.transactionHandle(), after, limit)
}

func (s *session) AccessInvitationGrants(ctx context.Context, owner string, after tracker.ProjectID, limit int) ([]accessstore.InvitationGrant, error) {
	return accessrecords.AccessInvitationGrants(ctx, s.transactionHandle(), owner, after, limit)
}

func (s *session) AccessProjectGrants(ctx context.Context, owner string, after tracker.ProjectID, limit int) ([]accessstore.ProjectGrant, error) {
	return accessrecords.AccessProjectGrants(ctx, s.transactionHandle(), owner, after, limit)
}

func (s *session) AccessTokenGrants(ctx context.Context, owner string, after tracker.ProjectID, limit int) ([]accessstore.TokenGrant, error) {
	return accessrecords.AccessTokenGrants(ctx, s.transactionHandle(), owner, after, limit)
}

func (s *session) AccessMemberCredentials(ctx context.Context, user, after string, limit int) ([]accessstore.Credential, error) {
	return accessrecords.AccessMemberCredentials(ctx, s.transactionHandle(), user, after, limit)
}

func (s *session) AccessCredentialMetadataPage(ctx context.Context, offset, limit int) ([]accessstore.Credential, bool, error) {
	return accessrecords.AccessCredentialMetadataPage(ctx, s.transactionHandle(), offset, limit)
}

func (s *session) AccessInstanceOrganizationPage(ctx context.Context, credential, hash string, offset, limit int) ([]accessstore.Organization, bool, error) {
	return accessrecords.AccessInstanceOrganizationPage(ctx, s.transactionHandle(), credential, hash, offset, limit)
}

func (s *session) AccessSecret(ctx context.Context, project tracker.ProjectID, kind string) (accessstore.Secret, error) {
	return accessrecords.AccessSecret(ctx, s.transactionHandle(), project, kind)
}

func (s *session) AccessSecrets(ctx context.Context, afterProject tracker.ProjectID, afterKind string, limit int) ([]accessstore.Secret, error) {
	return accessrecords.AccessSecrets(ctx, s.transactionHandle(), afterProject, afterKind, limit)
}

func (s *session) AccessSecretsNeedingRewrap(ctx context.Context, activeVersion int, afterProject tracker.ProjectID, afterKind string, limit int) ([]accessstore.Secret, error) {
	return accessrecords.AccessSecretsNeedingRewrap(ctx, s.transactionHandle(), activeVersion, afterProject, afterKind, limit)
}

func (s *session) FirstProjectAccessSecret(ctx context.Context, kind string) (accessstore.Secret, error) {
	return accessrecords.FirstProjectAccessSecret(ctx, s.transactionHandle(), s.readOnly, kind)
}

func (s *session) PromoteAccessSecret(ctx context.Context, prior, row accessstore.Secret, audit accessstore.SecretAudit) error {
	return accessrecords.PromoteAccessSecret(ctx, s.transactionHandle(), prior, row, audit)
}

func (s *session) EnsureOrganizationSecret(ctx context.Context, row accessstore.Secret, audit accessstore.SecretAudit) error {
	return accessrecords.EnsureOrganizationSecret(ctx, s.transactionHandle(), row, audit)
}

func (s *session) StoreAccessSecret(ctx context.Context, row accessstore.Secret, audit accessstore.SecretAudit) error {
	return accessrecords.StoreAccessSecret(ctx, s.transactionHandle(), row, audit)
}

func (s *session) DeleteAccessSecret(ctx context.Context, project tracker.ProjectID, kind string, audit accessstore.SecretAudit) error {
	return accessrecords.DeleteAccessSecret(ctx, s.transactionHandle(), project, kind, audit)
}

func (s *session) RecordAccessSecretAudit(ctx context.Context, audit accessstore.SecretAudit) error {
	return accessrecords.RecordAccessSecretAudit(ctx, s.transactionHandle(), audit)
}

func (s *session) RewrapAccessSecret(ctx context.Context, prior accessstore.Secret, envelope hubsecrets.Envelope, audit accessstore.SecretAudit) error {
	return accessrecords.RewrapAccessSecret(ctx, s.transactionHandle(), prior, envelope, audit)
}

func (s *session) AccessPublicNames(ctx context.Context, principals []string) (map[string]string, error) {
	return accessrecords.AccessPublicNames(ctx, s.transactionHandle(), principals)
}

func (s *session) HubIdentity(ctx context.Context) (accessstore.HubIdentity, error) {
	return accessrecords.HubIdentity(ctx, s.transactionHandle())
}

func (s *session) CreateHubIdentity(ctx context.Context, row accessstore.HubIdentity) error {
	return accessrecords.CreateHubIdentity(ctx, s.transactionHandle(), row)
}

func (s *session) AccessOrganization(ctx context.Context) (accessstore.Organization, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.organizationRecord != nil {
		return *s.organizationRecord, nil
	}
	row, err := accessrecords.AccessOrganization(ctx, s.transactionHandle(), s.readOnly)
	if err == nil && s.credentials != nil {
		s.organizationRecord = &row
	}
	return row, err
}

func (s *session) CreateAccessOrganization(ctx context.Context, row accessstore.Organization) error {
	return accessrecords.CreateAccessOrganization(ctx, s.transactionHandle(), row)
}

func (s *session) LockAccessOrganization(ctx context.Context) error {
	return accessrecords.LockAccessOrganization(ctx, s.transactionHandle())
}

func (s *session) UpdateAccessOrganizationName(ctx context.Context, name string) error {
	return accessrecords.UpdateAccessOrganizationName(ctx, s.transactionHandle(), name)
}

func (s *session) AccessTenant(ctx context.Context) (accessstore.Tenant, error) {
	return accessrecords.AccessTenant(ctx, s.transactionHandle(), s.readOnly)
}

func (s *session) CreateAccessTenant(ctx context.Context, row accessstore.Tenant) error {
	return accessrecords.CreateAccessTenant(ctx, s.transactionHandle(), row)
}

func (s *session) AccessCredential(ctx context.Context, id string) (accessstore.Credential, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if row, ok := s.credentials[id]; ok {
		return row, nil
	}
	row, err := accessrecords.AccessCredential(ctx, s.transactionHandle(), s.readOnly, id)
	if err == nil && s.credentials != nil {
		s.credentials[id] = row
	}
	return row, err
}

func (s *session) CreateAccessCredential(ctx context.Context, row accessstore.Credential) error {
	return accessrecords.CreateAccessCredential(ctx, s.transactionHandle(), row)
}

func (s *session) AccessMember(ctx context.Context, userID string) (accessstore.Member, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if row, ok := s.members[userID]; ok {
		return row, nil
	}
	row, err := accessrecords.AccessMember(ctx, s.transactionHandle(), s.readOnly, userID)
	if err == nil && s.members != nil {
		s.members[userID] = row
	}
	return row, err
}

func (s *session) CreateAccessMember(ctx context.Context, row accessstore.Member) error {
	return accessrecords.CreateAccessMember(ctx, s.transactionHandle(), row)
}

func (s *session) AccessProjectGrant(ctx context.Context, userID string, projectID tracker.ProjectID, role string) (accessstore.ProjectGrant, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	key := projectAccessKey{principal: userID, project: projectID, role: role}
	if row, ok := s.projectGrants[key]; ok {
		return row, nil
	}
	row, err := accessrecords.AccessProjectGrant(ctx, s.transactionHandle(), s.readOnly, userID, projectID, role)
	if err == nil && s.projectGrants != nil {
		s.projectGrants[key] = row
	}
	return row, err
}

func (s *session) CreateAccessProjectGrant(ctx context.Context, row accessstore.ProjectGrant) error {
	return accessrecords.CreateAccessProjectGrant(ctx, s.transactionHandle(), row)
}

func (s *session) AccessTokenGrant(ctx context.Context, tokenID string, projectID tracker.ProjectID, role string) (accessstore.TokenGrant, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	key := projectAccessKey{principal: tokenID, project: projectID, role: role}
	if row, ok := s.tokenGrants[key]; ok {
		return row, nil
	}
	row, err := accessrecords.AccessTokenGrant(ctx, s.transactionHandle(), s.readOnly, tokenID, projectID, role)
	if err == nil && s.tokenGrants != nil {
		s.tokenGrants[key] = row
	}
	return row, err
}

func (s *session) CreateAccessTokenGrant(ctx context.Context, row accessstore.TokenGrant) error {
	return accessrecords.CreateAccessTokenGrant(ctx, s.transactionHandle(), row)
}

func (s *session) AccessSession(ctx context.Context, tokenHash string) (accessstore.Session, error) {
	return accessrecords.AccessSession(ctx, s.transactionHandle(), s.readOnly, tokenHash)
}

func (s *session) AccessSessionMemberRevoked(ctx context.Context, tokenHash string) (bool, error) {
	return accessrecords.AccessSessionMemberRevoked(ctx, s.transactionHandle(), tokenHash)
}

func (s *session) CreateAccessSession(ctx context.Context, row accessstore.Session) error {
	return accessrecords.CreateAccessSession(ctx, s.transactionHandle(), row)
}

func (s *session) AccessLoginTransaction(ctx context.Context, tokenHash string) (accessstore.LoginTransaction, error) {
	return accessrecords.AccessLoginTransaction(ctx, s.transactionHandle(), tokenHash)
}

func (s *session) CreateAccessLoginTransaction(ctx context.Context, row accessstore.LoginTransaction) error {
	return accessrecords.CreateAccessLoginTransaction(ctx, s.transactionHandle(), row)
}

func (s *session) AccessInvitation(ctx context.Context, id string) (accessstore.Invitation, error) {
	return accessrecords.AccessInvitation(ctx, s.transactionHandle(), s.readOnly, id)
}

func (s *session) CreateAccessInvitation(ctx context.Context, row accessstore.Invitation) error {
	return accessrecords.CreateAccessInvitation(ctx, s.transactionHandle(), row)
}

func (s *session) AccessInvitationGrant(ctx context.Context, invitationID string, projectID tracker.ProjectID) (accessstore.InvitationGrant, error) {
	return accessrecords.AccessInvitationGrant(ctx, s.transactionHandle(), invitationID, projectID)
}

func (s *session) CreateAccessInvitationGrant(ctx context.Context, row accessstore.InvitationGrant) error {
	return accessrecords.CreateAccessInvitationGrant(ctx, s.transactionHandle(), row)
}

func (s *session) AccessMemberReservation(ctx context.Context, email string) (accessstore.MemberReservation, error) {
	return accessrecords.AccessMemberReservation(ctx, s.transactionHandle(), email)
}

func (s *session) CreateAccessMemberReservation(ctx context.Context, row accessstore.MemberReservation) error {
	return accessrecords.CreateAccessMemberReservation(ctx, s.transactionHandle(), row)
}

func (s *session) AccessMemberSeatCounts(ctx context.Context, now time.Time) (int64, int64, error) {
	return accessrecords.AccessMemberSeatCounts(ctx, s.transactionHandle(), now)
}

func (s *session) ReserveAccessMemberReservation(ctx context.Context, row accessstore.MemberReservation, now time.Time, limit int64) (bool, error) {
	return accessrecords.ReserveAccessMemberReservation(ctx, s.transactionHandle(), row, now, limit)
}

func (s *session) DeleteAccessMemberReservation(ctx context.Context, email string) error {
	return accessrecords.DeleteAccessMemberReservation(ctx, s.transactionHandle(), email)
}

func (s *session) AccessBindingMigration(ctx context.Context, id int64) (accessstore.BindingMigration, error) {
	return accessrecords.AccessBindingMigration(ctx, s.transactionHandle(), id)
}

func (s *session) CreateAccessBindingMigration(ctx context.Context, row accessstore.BindingMigration) error {
	return accessrecords.CreateAccessBindingMigration(ctx, s.transactionHandle(), row)
}

func (s *session) CredentialByHash(ctx context.Context, hash string) (accessstore.Credential, error) {
	id, err := accessrecords.CredentialIDByHash(ctx, s.transactionHandle(), s.readOnly, hash)
	if err != nil {
		return accessstore.Credential{}, err
	}
	return s.AccessCredential(ctx, id)
}

func (s *session) UpdateAccessMember(ctx context.Context, row accessstore.Member) error {
	return accessrecords.UpdateAccessMember(ctx, s.transactionHandle(), row)
}

func (s *session) RevokeAccessMember(ctx context.Context, user string, at time.Time) error {
	return accessrecords.RevokeAccessMember(ctx, s.transactionHandle(), user, at)
}

func (s *session) RotateAccessCredential(ctx context.Context, id, hash, fingerprint string, at time.Time) error {
	return accessrecords.RotateAccessCredential(ctx, s.transactionHandle(), id, hash, fingerprint, at)
}

func (s *session) RenewAccessCredential(ctx context.Context, id, hash, fingerprint string, expires, at time.Time) error {
	return accessrecords.RenewAccessCredential(ctx, s.transactionHandle(), id, hash, fingerprint, expires, at)
}

func (s *session) ScopeAccessCredentialToNative(ctx context.Context, id string, at time.Time) error {
	return accessrecords.ScopeAccessCredentialToNative(ctx, s.transactionHandle(), id, at)
}

func (s *session) RevokeAccessCredential(ctx context.Context, id string, at time.Time) error {
	if err := accessrecords.RevokeAccessCredential(ctx, s.transactionHandle(), id, at); err != nil {
		return err
	}
	s.activeRunnerChangeTracker().MarkTokenRunner(ctx, s.transactionHandle(), id)
	return nil
}

func (s *session) RevokeAccessSession(ctx context.Context, hash string, at time.Time) error {
	return accessrecords.RevokeAccessSession(ctx, s.transactionHandle(), hash, at)
}

func (s *session) EndAccessSession(ctx context.Context, hash string, at time.Time) (accessstore.Session, bool, error) {
	return accessrecords.EndAccessSession(ctx, s.transactionHandle(), hash, at)
}

func (s *session) EnsureRevokedAccessSession(ctx context.Context, hash string, at time.Time) error {
	return accessrecords.EnsureRevokedAccessSession(ctx, s.transactionHandle(), hash, at)
}

func (s *session) ConsumeAccessTransaction(ctx context.Context, hash, state string, at time.Time) (accessstore.LoginTransaction, error) {
	return accessrecords.ConsumeAccessTransaction(ctx, s.transactionHandle(), hash, state, at)
}

func (s *session) AcceptAccessInvitation(ctx context.Context, id, email, user string, at time.Time) error {
	return accessrecords.AcceptAccessInvitation(ctx, s.transactionHandle(), id, email, user, at)
}

func (s *session) ReplaceAccessInvitationGrants(ctx context.Context, invitation string, grants []accessstore.InvitationGrant) error {
	return accessrecords.ReplaceAccessInvitationGrants(ctx, s.transactionHandle(), invitation, grants)
}

func (s *session) DeleteAccessInvitation(ctx context.Context, id string) (string, error) {
	return accessrecords.DeleteAccessInvitation(ctx, s.transactionHandle(), id)
}

func (s *session) DeleteAccessProjectGrant(ctx context.Context, user string, project tracker.ProjectID) error {
	return accessrecords.DeleteAccessProjectGrant(ctx, s.transactionHandle(), user, project)
}

func (s *session) AuthorizeAccess(ctx context.Context, authority accessstore.Authority, now time.Time) (accessstore.Member, error) {
	return accessrecords.AuthorizeAccess(ctx, accessAuthorizeHost{s: s}, authority, now)
}

var _ accessstore.Reader = (*session)(nil)
var _ accessstore.Writer = (*session)(nil)

func (s *session) EnsureAccessSession(ctx context.Context, row accessstore.Session) (bool, error) {
	return accessrecords.EnsureAccessSession(ctx, s.transactionHandle(), row)
}

func (s *session) ClearAccessMemberGrants(ctx context.Context, user string) error {
	return accessrecords.ClearAccessMemberGrants(ctx, s.transactionHandle(), user)
}

func (s *session) SetAccessProjectGrant(ctx context.Context, row accessstore.ProjectGrant) error {
	return accessrecords.SetAccessProjectGrant(ctx, s.transactionHandle(), row)
}

func (s *session) SetAccessTokenGrant(ctx context.Context, row accessstore.TokenGrant) error {
	return accessrecords.SetAccessTokenGrant(ctx, s.transactionHandle(), row)
}

func (s *session) DeleteAccessTokenGrant(ctx context.Context, token string, project tracker.ProjectID) error {
	return accessrecords.DeleteAccessTokenGrant(ctx, s.transactionHandle(), token, project)
}

func (s *session) SetAccessTransactionInvitation(ctx context.Context, hash, token string) error {
	return accessrecords.SetAccessTransactionInvitation(ctx, s.transactionHandle(), hash, token)
}

func (s *session) EnsureAccessCredential(ctx context.Context, row accessstore.Credential) error {
	return accessrecords.EnsureAccessCredential(ctx, s.transactionHandle(), row)
}

func (s *session) OrganizationLogo(ctx context.Context) (accessstore.Logo, error) {
	return accessrecords.OrganizationLogo(ctx, s.transactionHandle())
}

func (s *session) UpdateOrganizationLogo(ctx context.Context, logo accessstore.Logo, revision tracker.Revision) error {
	return accessrecords.UpdateOrganizationLogo(ctx, s.transactionHandle(), logo, revision)
}

func (s *session) LatestAccessSessionCreatedAt(ctx context.Context) (*time.Time, error) {
	return accessrecords.LatestAccessSessionCreatedAt(ctx, s.transactionHandle())
}
