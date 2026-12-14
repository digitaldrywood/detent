package accessrecords

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/boardviewsql"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrLocalOrganizationRequired = errors.New("populated PostgreSQL database has no designated local organization")

const designatedLocalOrganizationQuery = `SELECT public.lookup_designated_local_organization()`

func AccessPublicNames(ctx context.Context, tx pgcore.Transaction, principals []string) (map[string]string, error) {
	names := make(map[string]string, len(principals))
	if len(principals) == 0 {
		return names, nil
	}
	rows, err := tx.DB.Query(ctx, `SELECT requested.principal_id,`+boardviewsql.PublicActorName("$1", "requested.principal_id")+` FROM unnest($2::text[]) AS requested(principal_id)`, tx.Organization, principals)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var principal, name string
		if err := rows.Scan(&principal, &name); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		names[principal] = name
	}
	return names, pgcore.MapError(ctx, rows.Err())
}

func HubIdentity(ctx context.Context, tx pgcore.Transaction) (accessstore.HubIdentity, error) {
	var row accessstore.HubIdentity
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,server_id,cursor_key FROM hub_server_identities WHERE organization_id=$1`, tx.Organization).Scan(&row.OrganizationID, &row.ID, &row.CursorKey)
	return row, pgcore.MapError(ctx, err)
}

func CreateHubIdentity(ctx context.Context, tx pgcore.Transaction, row accessstore.HubIdentity) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hub_server_identities (organization_id,server_id,cursor_key) VALUES ($1,$2,$3)`, row.OrganizationID, row.ID, row.CursorKey)
	return pgcore.MapError(ctx, err)
}

func DesignatedLocalOrganization(ctx context.Context, db RowQuerier) (tracker.OrganizationID, error) {
	return scanDesignatedLocalOrganization(ctx, db.QueryRow(ctx, designatedLocalOrganizationQuery))
}

func scanDesignatedLocalOrganization(ctx context.Context, row pgx.Row) (tracker.OrganizationID, error) {
	var organization *string
	if err := row.Scan(&organization); err != nil {
		var state interface{ SQLState() string }
		if errors.As(err, &state) && state.SQLState() == "55000" {
			return "", ErrLocalOrganizationRequired
		}
		return "", pgcore.MapError(ctx, err)
	}
	if organization == nil {
		return "", corestore.ErrNotFound
	}
	if strings.TrimSpace(*organization) == "" {
		return "", corestore.ErrTenantMismatch
	}
	return tracker.OrganizationID(*organization), nil
}

func BootstrapLocalOrganization(ctx context.Context, tx pgcore.Transaction, organization accessstore.Organization, credential accessstore.Credential, identity accessstore.HubIdentity, secret accessstore.Secret, audit accessstore.SecretAudit) (tracker.OrganizationID, error) {
	if _, err := tx.DB.Exec(ctx, `LOCK TABLE public.organizations IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return "", fmt.Errorf("lock organizations before bootstrap: %w", err)
	}
	selected, err := scanDesignatedLocalOrganization(ctx, tx.DB.QueryRow(ctx, designatedLocalOrganizationQuery))
	if err == nil {
		return selected, nil
	}
	if !errors.Is(err, corestore.ErrNotFound) {
		return "", err
	}
	if err := CreateAccessOrganization(ctx, tx, organization); err != nil {
		return "", err
	}
	if err := CreateAccessCredential(ctx, tx, credential); err != nil {
		return "", err
	}
	if err := CreateHubIdentity(ctx, tx, identity); err != nil {
		return "", err
	}
	if err := EnsureOrganizationSecret(ctx, tx, secret, audit); err != nil {
		return "", err
	}
	return organization.OrganizationID, nil
}

func AccessOrganization(ctx context.Context, tx pgcore.Transaction, readOnly bool) (accessstore.Organization, error) {
	var row accessstore.Organization
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,name,slug,local,created_at FROM organizations WHERE organization_id=$1`+accessLock(readOnly), tx.Organization).Scan(&row.OrganizationID, &row.Name, &row.Slug, &row.Local, &row.CreatedAt)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessOrganization(ctx context.Context, tx pgcore.Transaction, row accessstore.Organization) error {
	return createAccessOrganization(ctx, tx, row, true)
}

func createAccessOrganization(ctx context.Context, tx pgcore.Transaction, row accessstore.Organization, initializeUsage bool) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO organizations (organization_id,name,slug,local,created_at) VALUES ($1,$2,$3,$4,$5)`, row.OrganizationID, row.Name, row.Slug, row.Local, row.CreatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if initializeUsage {
		_, err = tx.DB.Exec(ctx, `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',0)`, row.OrganizationID)
	}
	return pgcore.MapError(ctx, err)
}

func LockAccessOrganization(ctx context.Context, tx pgcore.Transaction) error {
	var organization tracker.OrganizationID
	if err := tx.DB.QueryRow(ctx, `SELECT organization_id FROM organizations WHERE organization_id=$1 FOR NO KEY UPDATE`, tx.Organization).Scan(&organization); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func UpdateAccessOrganizationName(ctx context.Context, tx pgcore.Transaction, name string) error {
	result, err := tx.DB.Exec(ctx, `UPDATE organizations SET name=$2 WHERE organization_id=$1`, tx.Organization, name)
	var rows int64
	if err == nil {
		rows = result.RowsAffected()
	}
	return pgcore.Affected(ctx, rows, err)
}

func AccessTenant(ctx context.Context, tx pgcore.Transaction, readOnly bool) (accessstore.Tenant, error) {
	var row accessstore.Tenant
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,provider_id,bootstrap_subject,deployment,public_url,allocation_generation FROM hosted_tenant WHERE organization_id=$1`+accessLock(readOnly), tx.Organization).Scan(&row.OrganizationID, &row.ProviderID, &row.BootstrapSubject, &row.Deployment, &row.PublicURL, &row.AllocationGeneration)
	return row, accessLookupError(ctx, "tenant", err)
}

func CreateAccessTenant(ctx context.Context, tx pgcore.Transaction, row accessstore.Tenant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_tenant (organization_id,provider_id,bootstrap_subject,deployment,public_url,allocation_generation) VALUES ($1,$2,$3,$4,$5,$6)`, row.OrganizationID, row.ProviderID, row.BootstrapSubject, row.Deployment, row.PublicURL, row.AllocationGeneration)
	return pgcore.MapError(ctx, err)
}

func AccessCredential(ctx context.Context, tx pgcore.Transaction, readOnly bool, id string) (accessstore.Credential, error) {
	var row accessstore.Credential
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at,rotated_at,revoked_at,expires_at,last_used_at,hosted_user_id,hosted_membership_id,operator_key_scope,operator_project_access,key_kind FROM api_tokens WHERE organization_id=$1 AND id=$2`+accessLock(readOnly), tx.Organization, id).Scan(&row.OrganizationID, &row.ID, &row.Name, &row.Hash, &row.Fingerprint, &row.Scope, &row.NativeOnly, &row.CreatedAt, &row.UpdatedAt, &row.RotatedAt, &row.RevokedAt, &row.ExpiresAt, &row.LastUsedAt, &row.UserID, &row.MembershipID, &row.KeyScope, &row.ProjectAccess, &row.Kind)
	return row, accessLookupError(ctx, "credential", err)
}

func CreateAccessCredential(ctx context.Context, tx pgcore.Transaction, row accessstore.Credential) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO api_tokens (organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at,rotated_at,revoked_at,expires_at,last_used_at,hosted_user_id,hosted_membership_id,operator_key_scope,operator_project_access,key_kind) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`, row.OrganizationID, row.ID, row.Name, row.Hash, row.Fingerprint, row.Scope, row.NativeOnly, row.CreatedAt, row.UpdatedAt, row.RotatedAt, row.RevokedAt, row.ExpiresAt, row.LastUsedAt, row.UserID, row.MembershipID, row.KeyScope, row.ProjectAccess, row.Kind)
	return pgcore.MapError(ctx, err)
}

func AccessMember(ctx context.Context, tx pgcore.Transaction, readOnly bool, userID string) (accessstore.Member, error) {
	var row accessstore.Member
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at FROM hosted_members WHERE organization_id=$1 AND user_id=$2`+accessLock(readOnly), tx.Organization, userID).Scan(&row.OrganizationID, &row.UserID, &row.Email, &row.MembershipID, &row.Role, &row.Active, &row.PrincipalID, &row.NotifyIssues, &row.CreatedAt, &row.UpdatedAt)
	return row, accessLookupError(ctx, "member", err)
}

func CreateAccessMember(ctx context.Context, tx pgcore.Transaction, row accessstore.Member) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := LockHostedOrganization(ctx, tx); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_members (organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at,sessions_revoked_before) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,CASE WHEN NOT $6 THEN $10::timestamptz END)`, row.OrganizationID, row.UserID, row.Email, row.MembershipID, row.Role, row.Active, row.PrincipalID, row.NotifyIssues, row.CreatedAt, row.UpdatedAt)
	return pgcore.MapError(ctx, err)
}

func AccessProjectGrant(ctx context.Context, tx pgcore.Transaction, readOnly bool, userID string, projectID tracker.ProjectID, role string) (accessstore.ProjectGrant, error) {
	var row accessstore.ProjectGrant
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,user_id,project_id,can_write,manage_runner FROM hosted_project_grants WHERE organization_id=$1 AND user_id=$2 AND project_id=$3 AND (explicit OR NOT hosted_administrator_access(organization_id,user_id,''))`+accessLock(readOnly), tx.Organization, userID, projectID).Scan(&row.OrganizationID, &row.UserID, &row.ProjectID, &row.CanWrite, &row.ManageRunner)
	if accessstore.RoleGrantsProjectAccess(role) && (errors.Is(err, pgx.ErrNoRows) || err == nil && (!row.CanWrite || !row.ManageRunner)) {
		var administrator bool
		roleErr := tx.DB.QueryRow(ctx, `SELECT hosted_administrator_access(m.organization_id,m.user_id,'',$4) FROM hosted_members m JOIN projects p ON p.organization_id=m.organization_id AND p.id=$3 AND p.deleted_at IS NULL WHERE m.organization_id=$1 AND m.user_id=$2`+accessLockOf(readOnly, "m"), tx.Organization, userID, projectID, role).Scan(&administrator)
		switch {
		case roleErr == nil && administrator:
			row, err = accessstore.ProjectGrant{OrganizationID: tx.Organization, UserID: userID, ProjectID: projectID, CanWrite: true, ManageRunner: true}, nil
		case roleErr != nil && !errors.Is(roleErr, pgx.ErrNoRows):
			err = roleErr
		}
	}
	return row, accessLookupError(ctx, "project_grant", err)
}

func CreateAccessProjectGrant(ctx context.Context, tx pgcore.Transaction, row accessstore.ProjectGrant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_project_grants (organization_id,user_id,project_id,can_write,manage_runner,explicit) VALUES ($1,$2,$3,$4,$5,true)`, row.OrganizationID, row.UserID, row.ProjectID, row.CanWrite, row.ManageRunner)
	return pgcore.MapError(ctx, err)
}

func AccessTokenGrant(ctx context.Context, tx pgcore.Transaction, readOnly bool, tokenID string, projectID tracker.ProjectID, role string) (accessstore.TokenGrant, error) {
	var row accessstore.TokenGrant
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,token_id,project_id FROM token_grants WHERE organization_id=$1 AND token_id=$2 AND project_id=$3`+accessLock(readOnly), tx.Organization, tokenID, projectID).Scan(&row.OrganizationID, &row.TokenID, &row.ProjectID)
	if errors.Is(err, pgx.ErrNoRows) && accessstore.RoleGrantsProjectAccess(role) {
		var administrator bool
		roleErr := tx.DB.QueryRow(ctx, `SELECT hosted_administrator_access(m.organization_id,m.user_id,m.principal_id,$4) FROM hosted_members m JOIN projects p ON p.organization_id=m.organization_id AND p.id=$3 AND p.deleted_at IS NULL WHERE m.organization_id=$1 AND m.principal_id=$2`+accessLockOf(readOnly, "m"), tx.Organization, tokenID, projectID, role).Scan(&administrator)
		switch {
		case roleErr == nil && administrator:
			row, err = accessstore.TokenGrant{OrganizationID: tx.Organization, TokenID: tokenID, ProjectID: projectID}, nil
		case roleErr != nil && !errors.Is(roleErr, pgx.ErrNoRows):
			err = roleErr
		}
	}
	return row, accessLookupError(ctx, "token_grant", err)
}

func CreateAccessTokenGrant(ctx context.Context, tx pgcore.Transaction, row accessstore.TokenGrant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO token_grants (organization_id,token_id,project_id) VALUES ($1,$2,$3)`, row.OrganizationID, row.TokenID, row.ProjectID)
	return pgcore.MapError(ctx, err)
}

func AccessSession(ctx context.Context, tx pgcore.Transaction, readOnly bool, tokenHash string) (accessstore.Session, error) {
	var row accessstore.Session
	err := tx.DB.QueryRow(ctx, `SELECT hs.organization_id,hs.token_hash,hs.email,hs.identity_subject,hs.provider_organization_id,hs.session_id,hs.identity_created_at,hs.identity_expires_at,hs.support_actor,hs.support_reason,hs.created_at,hs.expires_at,hs.revoked_at
FROM hosted_sessions hs WHERE hs.organization_id=$1 AND hs.token_hash=$2
AND NOT EXISTS (SELECT 1 FROM hosted_members m WHERE m.organization_id=hs.organization_id AND m.user_id=hs.identity_subject
AND hs.identity_created_at<=COALESCE(m.sessions_revoked_before,CASE WHEN NOT m.active THEN m.updated_at END))`+accessLock(readOnly), tx.Organization, tokenHash).Scan(&row.OrganizationID, &row.Hash, &row.Email, &row.Subject, &row.ProviderOrganizationID, &row.SessionID, &row.IdentityCreatedAt, &row.IdentityExpiresAt, &row.SupportActor, &row.SupportReason, &row.CreatedAt, &row.ExpiresAt, &row.RevokedAt)
	return row, accessLookupError(ctx, "session", err)
}

func AccessSessionMemberRevoked(ctx context.Context, tx pgcore.Transaction, tokenHash string) (bool, error) {
	var revoked bool
	err := tx.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosted_sessions hs JOIN hosted_members m ON m.organization_id=hs.organization_id AND m.user_id=hs.identity_subject
WHERE hs.organization_id=$1 AND hs.token_hash=$2 AND NOT m.active)`, tx.Organization, tokenHash).Scan(&revoked)
	return revoked, pgcore.MapError(ctx, err)
}

func CreateAccessSession(ctx context.Context, tx pgcore.Transaction, row accessstore.Session) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_sessions (organization_id,token_hash,email,identity_subject,provider_organization_id,session_id,identity_created_at,identity_expires_at,support_actor,support_reason,created_at,expires_at,revoked_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, row.OrganizationID, row.Hash, row.Email, row.Subject, row.ProviderOrganizationID, row.SessionID, row.IdentityCreatedAt, row.IdentityExpiresAt, row.SupportActor, row.SupportReason, row.CreatedAt, row.ExpiresAt, row.RevokedAt)
	return pgcore.MapError(ctx, err)
}

func AccessLoginTransaction(ctx context.Context, tx pgcore.Transaction, tokenHash string) (accessstore.LoginTransaction, error) {
	var row accessstore.LoginTransaction
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,token_hash,state,verifier,provider_organization_id,support_actor,support_session,invitation_token,expires_at,consumed_at FROM hosted_transactions WHERE organization_id=$1 AND token_hash=$2`, tx.Organization, tokenHash).Scan(&row.OrganizationID, &row.Hash, &row.State, &row.Verifier, &row.ProviderOrganizationID, &row.SupportActor, &row.SupportSession, &row.InvitationToken, &row.ExpiresAt, &row.ConsumedAt)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessLoginTransaction(ctx context.Context, tx pgcore.Transaction, row accessstore.LoginTransaction) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_transactions (organization_id,token_hash,state,verifier,provider_organization_id,support_actor,support_session,invitation_token,expires_at,consumed_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, row.OrganizationID, row.Hash, row.State, row.Verifier, row.ProviderOrganizationID, row.SupportActor, row.SupportSession, row.InvitationToken, row.ExpiresAt, row.ConsumedAt)
	return pgcore.MapError(ctx, err)
}

func AccessInvitation(ctx context.Context, tx pgcore.Transaction, readOnly bool, id string) (accessstore.Invitation, error) {
	var row accessstore.Invitation
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,id,email,role,accepted_user_id,created_at,expires_at FROM hosted_invitations WHERE organization_id=$1 AND id=$2`+accessLock(readOnly), tx.Organization, id).Scan(&row.OrganizationID, &row.ID, &row.Email, &row.Role, &row.AcceptedUserID, &row.CreatedAt, &row.ExpiresAt)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessInvitation(ctx context.Context, tx pgcore.Transaction, row accessstore.Invitation) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_invitations (organization_id,id,email,role,accepted_user_id,created_at,expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`, row.OrganizationID, row.ID, row.Email, row.Role, row.AcceptedUserID, row.CreatedAt, row.ExpiresAt)
	return pgcore.MapError(ctx, err)
}

func AccessInvitationGrant(ctx context.Context, tx pgcore.Transaction, invitationID string, projectID tracker.ProjectID) (accessstore.InvitationGrant, error) {
	var row accessstore.InvitationGrant
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,invitation_id,project_id,can_write,manage_runner FROM hosted_invitation_grants WHERE organization_id=$1 AND invitation_id=$2 AND project_id=$3`, tx.Organization, invitationID, projectID).Scan(&row.OrganizationID, &row.InvitationID, &row.ProjectID, &row.CanWrite, &row.ManageRunner)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessInvitationGrant(ctx context.Context, tx pgcore.Transaction, row accessstore.InvitationGrant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_invitation_grants (organization_id,invitation_id,project_id,can_write,manage_runner) VALUES ($1,$2,$3,$4,$5)`, row.OrganizationID, row.InvitationID, row.ProjectID, row.CanWrite, row.ManageRunner)
	return pgcore.MapError(ctx, err)
}

func AccessMemberReservation(ctx context.Context, tx pgcore.Transaction, email string) (accessstore.MemberReservation, error) {
	var row accessstore.MemberReservation
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,email,expires_at FROM hosted_member_reservations WHERE organization_id=$1 AND email=$2`, tx.Organization, email).Scan(&row.OrganizationID, &row.Email, &row.ExpiresAt)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessMemberReservation(ctx context.Context, tx pgcore.Transaction, row accessstore.MemberReservation) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_member_reservations (organization_id,email,expires_at) VALUES ($1,$2,$3)`, row.OrganizationID, row.Email, row.ExpiresAt)
	return pgcore.MapError(ctx, err)
}

func AccessMemberSeatCounts(ctx context.Context, tx pgcore.Transaction, now time.Time) (int64, int64, error) {
	var active, reserved int64
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM hosted_members WHERE organization_id=$1 AND active`, tx.Organization).Scan(&active); err != nil {
		return 0, 0, pgcore.MapError(ctx, err)
	}
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM hosted_member_reservations WHERE organization_id=$1 AND expires_at>$2`, tx.Organization, now).Scan(&reserved); err != nil {
		return 0, 0, pgcore.MapError(ctx, err)
	}
	return active, reserved, nil
}

func ReserveAccessMemberReservation(ctx context.Context, tx pgcore.Transaction, row accessstore.MemberReservation, now time.Time, limit int64) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	if limit < 0 {
		return false, accessstore.ErrDenied
	}
	if err := LockAccessOrganization(ctx, tx); err != nil {
		return false, err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM hosted_member_reservations WHERE organization_id=$1 AND expires_at<=$2`, tx.Organization, now); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	var active int64
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM hosted_members WHERE organization_id=$1 AND lower(email)=lower($2) AND active`, tx.Organization, row.Email).Scan(&active); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	var held int64
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM hosted_member_reservations WHERE organization_id=$1 AND email=$2 AND expires_at>$3`, tx.Organization, row.Email, now).Scan(&held); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if active == 0 && held == 0 && limit > 0 {
		members, reservations, err := AccessMemberSeatCounts(ctx, tx, now)
		if err != nil {
			return false, err
		}
		if members+reservations >= limit {
			return false, accessstore.ErrSeatLimit
		}
	}
	if active > 0 {
		return false, nil
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_member_reservations(organization_id,email,expires_at) VALUES($1,$2,$3) ON CONFLICT(organization_id,email) DO UPDATE SET expires_at=excluded.expires_at`, row.OrganizationID, row.Email, row.ExpiresAt)
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	return held == 0, nil
}

func DeleteAccessMemberReservation(ctx context.Context, tx pgcore.Transaction, email string) error {
	_, err := tx.DB.Exec(ctx, `DELETE FROM hosted_member_reservations WHERE organization_id=$1 AND email=$2`, tx.Organization, email)
	return pgcore.MapError(ctx, err)
}

func AccessBindingMigration(ctx context.Context, tx pgcore.Transaction, id int64) (accessstore.BindingMigration, error) {
	var row accessstore.BindingMigration
	err := tx.DB.QueryRow(ctx, `SELECT organization_id,id,from_public_url,to_public_url,from_deployment,from_generation,to_generation,migrated_at,applied FROM hosted_binding_migrations WHERE organization_id=$1 AND id=$2`, tx.Organization, id).Scan(&row.OrganizationID, &row.ID, &row.FromPublicURL, &row.ToPublicURL, &row.FromDeployment, &row.FromGeneration, &row.ToGeneration, &row.MigratedAt, &row.Applied)
	return row, pgcore.MapError(ctx, err)
}

func CreateAccessBindingMigration(ctx context.Context, tx pgcore.Transaction, row accessstore.BindingMigration) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_binding_migrations (organization_id,id,from_public_url,to_public_url,from_deployment,from_generation,to_generation,migrated_at,applied) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, row.OrganizationID, row.ID, row.FromPublicURL, row.ToPublicURL, row.FromDeployment, row.FromGeneration, row.ToGeneration, row.MigratedAt, row.Applied)
	return pgcore.MapError(ctx, err)
}

func CredentialIDByHash(ctx context.Context, tx pgcore.Transaction, readOnly bool, hash string) (string, error) {
	var id string
	if err := tx.DB.QueryRow(ctx, `SELECT id FROM api_tokens WHERE organization_id=$1 AND token_hash=$2`+accessLock(readOnly), tx.Organization, hash).Scan(&id); err != nil {
		return "", pgcore.MapError(ctx, err)
	}
	return id, nil
}

func UpdateAccessMember(ctx context.Context, tx pgcore.Transaction, row accessstore.Member) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if err := LockHostedOrganization(ctx, tx); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_members SET sessions_revoked_before=CASE WHEN NOT active THEN GREATEST(sessions_revoked_before,updated_at) ELSE sessions_revoked_before END,
email=$3,membership_id=$4,role=$5,active=$6,notify_issues=$7,updated_at=$8 WHERE organization_id=$1 AND user_id=$2 AND principal_id=$9`, tx.Organization, row.UserID, row.Email, row.MembershipID, row.Role, row.Active, row.NotifyIssues, row.UpdatedAt, row.PrincipalID)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func RevokeAccessMember(ctx context.Context, tx pgcore.Transaction, user string, at time.Time) error {
	if err := LockHostedOrganization(ctx, tx); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `UPDATE hosted_members SET sessions_revoked_before=GREATEST(sessions_revoked_before,CASE WHEN NOT active THEN updated_at END,$3::timestamptz),active=false,updated_at=$3 WHERE organization_id=$1 AND user_id=$2`, tx.Organization, user, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return ClearAccessMemberGrants(ctx, tx, user)
}

func RotateAccessCredential(ctx context.Context, tx pgcore.Transaction, id, hash, fingerprint string, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE api_tokens SET token_hash=$3,token_fingerprint=$4,rotated_at=$5,updated_at=$5 WHERE organization_id=$1 AND id=$2 AND revoked_at IS NULL`, tx.Organization, id, hash, fingerprint, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func RenewAccessCredential(ctx context.Context, tx pgcore.Transaction, id, hash, fingerprint string, expires, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE api_tokens SET token_hash=$3,token_fingerprint=$4,expires_at=$5,rotated_at=$6,updated_at=$6 WHERE organization_id=$1 AND id=$2 AND revoked_at IS NULL`, tx.Organization, id, hash, fingerprint, expires, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func ScopeAccessCredentialToNative(ctx context.Context, tx pgcore.Transaction, id string, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE api_tokens SET native_only=true,updated_at=$3 WHERE organization_id=$1 AND id=$2`, tx.Organization, id, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return pgcore.Affected(ctx, result.RowsAffected(), nil)
}

func RevokeAccessCredential(ctx context.Context, tx pgcore.Transaction, id string, at time.Time) error {
	_, err := tx.DB.Exec(ctx, `UPDATE api_tokens SET revoked_at=COALESCE(revoked_at,$3),updated_at=$3 WHERE organization_id=$1 AND id=$2`, tx.Organization, id, at)
	return pgcore.MapError(ctx, err)
}

func RevokeAccessSession(ctx context.Context, tx pgcore.Transaction, hash string, at time.Time) error {
	_, _, err := EndAccessSession(ctx, tx, hash, at)
	return err
}

func EndAccessSession(ctx context.Context, tx pgcore.Transaction, hash string, at time.Time) (accessstore.Session, bool, error) {
	var row accessstore.Session
	err := tx.DB.QueryRow(ctx, `UPDATE hosted_sessions SET revoked_at=$3 WHERE organization_id=$1 AND token_hash=$2 AND revoked_at IS NULL
RETURNING organization_id,token_hash,email,identity_subject,provider_organization_id,session_id,identity_created_at,identity_expires_at,support_actor,support_reason,created_at,expires_at,revoked_at`, tx.Organization, hash, at).Scan(&row.OrganizationID, &row.Hash, &row.Email, &row.Subject, &row.ProviderOrganizationID, &row.SessionID, &row.IdentityCreatedAt, &row.IdentityExpiresAt, &row.SupportActor, &row.SupportReason, &row.CreatedAt, &row.ExpiresAt, &row.RevokedAt)
	if err == nil {
		return row, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return accessstore.Session{}, false, pgcore.MapError(ctx, err)
	}
	return accessstore.Session{}, false, EnsureRevokedAccessSession(ctx, tx, hash, at)
}

func EnsureRevokedAccessSession(ctx context.Context, tx pgcore.Transaction, hash string, at time.Time) error {
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_sessions(organization_id,token_hash,email,identity_subject,provider_organization_id,session_id,identity_created_at,identity_expires_at,support_actor,support_reason,created_at,expires_at,revoked_at) VALUES($1,$2,'','','','',$3,$3,'','',$3,$3,$3) ON CONFLICT(organization_id,token_hash) DO UPDATE SET revoked_at=COALESCE(hosted_sessions.revoked_at,excluded.revoked_at)`, tx.Organization, hash, at)
	return pgcore.MapError(ctx, err)
}

func ConsumeAccessTransaction(ctx context.Context, tx pgcore.Transaction, hash, state string, at time.Time) (accessstore.LoginTransaction, error) {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_transactions SET consumed_at=$4 WHERE organization_id=$1 AND token_hash=$2 AND (state=$3 OR support_actor<>'') AND consumed_at IS NULL AND expires_at>$4`, tx.Organization, hash, state, at)
	if err != nil {
		return accessstore.LoginTransaction{}, pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	if err := pgcore.Affected(ctx, n, err); err != nil {
		return accessstore.LoginTransaction{}, err
	}
	return AccessLoginTransaction(ctx, tx, hash)
}

func AcceptAccessInvitation(ctx context.Context, tx pgcore.Transaction, id, email, user string, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_invitations SET accepted_user_id=$4 WHERE organization_id=$1 AND id=$2 AND lower(email)=lower($3) AND accepted_user_id='' AND expires_at>$5`, tx.Organization, id, email, user, at)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func ReplaceAccessInvitationGrants(ctx context.Context, tx pgcore.Transaction, invitation string, grants []accessstore.InvitationGrant) error {
	if _, err := tx.DB.Exec(ctx, `DELETE FROM hosted_invitation_grants WHERE organization_id=$1 AND invitation_id=$2`, tx.Organization, invitation); err != nil {
		return pgcore.MapError(ctx, err)
	}
	for _, grant := range grants {
		if err := tx.CheckOrganization(grant.OrganizationID); err != nil || grant.InvitationID != invitation {
			return accessstore.ErrDenied
		}
		if err := CreateAccessInvitationGrant(ctx, tx, grant); err != nil {
			return err
		}
	}
	return nil
}

func DeleteAccessInvitation(ctx context.Context, tx pgcore.Transaction, id string) (string, error) {
	var email, accepted string
	if err := tx.DB.QueryRow(ctx, `SELECT email,accepted_user_id FROM hosted_invitations WHERE organization_id=$1 AND id=$2 FOR UPDATE`, tx.Organization, id).Scan(&email, &accepted); err != nil {
		return "", pgcore.MapError(ctx, err)
	}
	if accepted != "" {
		return "", accessstore.ErrDenied
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM hosted_invitation_grants WHERE organization_id=$1 AND invitation_id=$2`, tx.Organization, id); err != nil {
		return "", pgcore.MapError(ctx, err)
	}
	result, err := tx.DB.Exec(ctx, `DELETE FROM hosted_invitations WHERE organization_id=$1 AND id=$2 AND accepted_user_id=''`, tx.Organization, id)
	if err != nil {
		return "", pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	if err := pgcore.Affected(ctx, n, err); err != nil {
		return "", err
	}
	var remaining int64
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM hosted_invitations WHERE organization_id=$1 AND lower(email)=lower($2) AND accepted_user_id=''`, tx.Organization, email).Scan(&remaining); err != nil {
		return "", pgcore.MapError(ctx, err)
	}
	if remaining == 0 {
		if err := DeleteAccessMemberReservation(ctx, tx, email); err != nil {
			return "", err
		}
	}
	return email, nil
}

func DeleteAccessProjectGrant(ctx context.Context, tx pgcore.Transaction, user string, project tracker.ProjectID) error {
	_, err := tx.DB.Exec(ctx, `DELETE FROM hosted_project_grants WHERE organization_id=$1 AND user_id=$2 AND project_id=$3`, tx.Organization, user, project)
	return pgcore.MapError(ctx, err)
}

func AuthorizeAccess(ctx context.Context, host AuthorizeHost, authority accessstore.Authority, now time.Time) (accessstore.Member, error) {
	credential, err := host.AccessCredential(ctx, authority.CredentialID)
	if err != nil {
		return accessstore.Member{}, &accessstore.LookupError{Step: "credential", Cause: accessAuthorizationError(err)}
	}
	if !credential.Valid(authority.Hash, now) {
		return accessstore.Member{}, &accessstore.LookupError{Step: "credential", Cause: accessstore.ErrDenied}
	}
	required := apikey.ScopeRead
	if authority.Write {
		required = apikey.ScopeWrite
	}
	if authority.Admin {
		required = apikey.ScopeAdmin
	}
	if credential.KeyScope != "" && (!apikey.ValidScope(apikey.Scope(credential.KeyScope)) || !apikey.HasScope([]string{credential.KeyScope}, required)) {
		return accessstore.Member{}, accessstore.ErrDenied
	}
	var member accessstore.Member
	var role string
	if authority.UserID != "" {
		member, err = host.AccessMember(ctx, authority.UserID)
		if err != nil {
			return member, accessAuthorizationError(err)
		}
		if !member.Active || member.MembershipID != authority.MembershipID {
			return member, accessstore.ErrDenied
		}
		principal, err := host.AccessCredential(ctx, member.PrincipalID)
		if err != nil {
			return member, accessAuthorizationError(err)
		}
		if principal.RevokedAt != nil {
			return member, accessstore.ErrDenied
		}
		if credential.ID != member.PrincipalID && (credential.UserID != member.UserID || credential.MembershipID != member.MembershipID) {
			return member, accessstore.ErrDenied
		}
		role = authority.MemberRole(member.Role)
		if authority.Admin && !accessstore.RoleAllows(role, apikey.ScopeAdmin) {
			return member, accessstore.ErrDenied
		}
		if authority.Write && !accessstore.RoleAllows(role, apikey.ScopeWrite, authority.Action) {
			return member, accessstore.ErrDenied
		}
	}
	if authority.SessionHash != "" {
		session, err := host.AccessSession(ctx, authority.SessionHash)
		if err != nil {
			return member, accessAuthorizationError(err)
		}
		if session.RevokedAt != nil || !session.ExpiresAt.After(now) || session.Subject != member.UserID {
			return member, accessstore.ErrDenied
		}
	}
	if authority.ProjectID != "" && (credential.NativeOnly || credential.Scope != "admin") {
		if member.UserID != "" {
			grant, err := host.AccessProjectGrant(ctx, member.UserID, authority.ProjectID, role)
			if err != nil {
				return member, accessAuthorizationError(err)
			}
			if authority.Write && !grant.CanWrite {
				return member, accessstore.ErrDenied
			}
			if _, err := host.AccessTokenGrant(ctx, member.PrincipalID, authority.ProjectID, role); err != nil {
				return member, accessAuthorizationError(err)
			}
		}
		if credential.ProjectAccess != "all" {
			if _, err := host.AccessTokenGrant(ctx, credential.ID, authority.ProjectID, role); err != nil {
				if !errors.Is(err, corestore.ErrNotFound) || errors.Is(err, tenantauth.ErrUnavailable) || member.UserID != "" || credential.Scope != "worker" || credential.Kind != "service" {
					return member, accessAuthorizationError(err)
				}
				allowed, err := host.RunnerCredentialProjectAuthorized(ctx, credential.ID, authority.ProjectID, now)
				if err != nil {
					return member, accessAuthorizationError(accessLookupError(ctx, "runner_identity", err))
				}
				if !allowed {
					return member, accessstore.ErrDenied
				}
			}
		}
	}
	return member, nil
}

func EnsureAccessSession(ctx context.Context, tx pgcore.Transaction, row accessstore.Session) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	result, err := tx.DB.Exec(ctx, `INSERT INTO hosted_sessions(organization_id,token_hash,email,identity_subject,provider_organization_id,session_id,identity_created_at,identity_expires_at,support_actor,support_reason,created_at,expires_at,revoked_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT(organization_id,token_hash) DO NOTHING`, row.OrganizationID, row.Hash, row.Email, row.Subject, row.ProviderOrganizationID, row.SessionID, row.IdentityCreatedAt, row.IdentityExpiresAt, row.SupportActor, row.SupportReason, row.CreatedAt, row.ExpiresAt, row.RevokedAt)
	if err != nil {
		return false, accessLookupError(ctx, "session_create", err)
	}
	return result.RowsAffected() == 1, nil
}

func ClearAccessMemberGrants(ctx context.Context, tx pgcore.Transaction, user string) error {
	if err := LockHostedOrganization(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM token_grants WHERE organization_id=$1 AND token_id=(SELECT principal_id FROM hosted_members WHERE organization_id=$1 AND user_id=$2)`, tx.Organization, user); err != nil {
		return pgcore.MapError(ctx, err)
	}
	_, err := tx.DB.Exec(ctx, `DELETE FROM hosted_project_grants WHERE organization_id=$1 AND user_id=$2`, tx.Organization, user)
	return pgcore.MapError(ctx, err)
}

func SetAccessProjectGrant(ctx context.Context, tx pgcore.Transaction, row accessstore.ProjectGrant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_project_grants(organization_id,user_id,project_id,can_write,manage_runner,explicit) VALUES($1,$2,$3,$4,$5,true) ON CONFLICT(organization_id,user_id,project_id) DO UPDATE SET can_write=excluded.can_write,manage_runner=excluded.manage_runner,explicit=true`, row.OrganizationID, row.UserID, row.ProjectID, row.CanWrite, row.ManageRunner)
	return pgcore.MapError(ctx, err)
}

func SetAccessTokenGrant(ctx context.Context, tx pgcore.Transaction, row accessstore.TokenGrant) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO token_grants(organization_id,token_id,project_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, row.OrganizationID, row.TokenID, row.ProjectID)
	return pgcore.MapError(ctx, err)
}

func DeleteAccessTokenGrant(ctx context.Context, tx pgcore.Transaction, token string, project tracker.ProjectID) error {
	_, err := tx.DB.Exec(ctx, `DELETE FROM token_grants WHERE organization_id=$1 AND token_id=$2 AND project_id=$3`, tx.Organization, token, project)
	return pgcore.MapError(ctx, err)
}

func SetAccessTransactionInvitation(ctx context.Context, tx pgcore.Transaction, hash, token string) error {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_transactions SET invitation_token=$3 WHERE organization_id=$1 AND token_hash=$2 AND consumed_at IS NULL`, tx.Organization, hash, token)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	return pgcore.Affected(ctx, n, err)
}

func EnsureAccessCredential(ctx context.Context, tx pgcore.Transaction, row accessstore.Credential) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO api_tokens (organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at,rotated_at,revoked_at,expires_at,last_used_at,hosted_user_id,hosted_membership_id,operator_key_scope,operator_project_access,key_kind) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18) ON CONFLICT(organization_id,id) DO NOTHING`, row.OrganizationID, row.ID, row.Name, row.Hash, row.Fingerprint, row.Scope, row.NativeOnly, row.CreatedAt, row.UpdatedAt, row.RotatedAt, row.RevokedAt, row.ExpiresAt, row.LastUsedAt, row.UserID, row.MembershipID, row.KeyScope, row.ProjectAccess, row.Kind)
	return pgcore.MapError(ctx, err)
}

func OrganizationLogo(ctx context.Context, tx pgcore.Transaction) (accessstore.Logo, error) {
	var logo accessstore.Logo
	err := tx.DB.QueryRow(ctx, `SELECT logo_image_key,logo_image_sha256,logo_revision FROM organizations WHERE organization_id=$1`, tx.Organization).Scan(&logo.ImageKey, &logo.ImageSHA256, &logo.Revision)
	return logo, pgcore.MapError(ctx, err)
}

func UpdateOrganizationLogo(ctx context.Context, tx pgcore.Transaction, logo accessstore.Logo, revision tracker.Revision) error {
	result, err := tx.DB.Exec(ctx, `UPDATE organizations SET logo_image_key=$2,logo_image_sha256=$3,logo_revision=logo_revision+1 WHERE organization_id=$1 AND logo_revision=$4`, tx.Organization, logo.ImageKey, logo.ImageSHA256, revision)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	n := result.RowsAffected()
	if n == 0 {
		return corestore.ErrRevisionConflict
	}
	return err
}

func LatestAccessSessionCreatedAt(ctx context.Context, tx pgcore.Transaction) (*time.Time, error) {
	var created time.Time
	if err := tx.DB.QueryRow(ctx, `SELECT created_at FROM hosted_sessions WHERE organization_id=$1 ORDER BY created_at DESC,token_hash DESC LIMIT 1`, tx.Organization).Scan(&created); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	created = created.UTC()
	return &created, nil
}
