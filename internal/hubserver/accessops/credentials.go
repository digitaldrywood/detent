package accessops

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudorigin"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type credentialMaintenanceAuthorityKey struct{}

func ValidateCredentialMaintenance(enabled bool, hosted *hostedplans.HostedConfig, listenAddress string, trustedProxy bool) error {
	if !enabled {
		return nil
	}
	if hosted == nil || hosted.WorkOSOrganizationID == "" || !hubapi.ListenerAddressLoopback(listenAddress) || trustedProxy {
		return errors.New("credential maintenance requires hosted configuration with an explicit provider organization and private loopback without a trusted proxy")
	}
	return nil
}

func TokenResponse(row accessstore.Credential) hubapi.TokenResponse {
	result := hubapi.TokenResponse{Kind: row.Kind, ProjectAccess: hubapi.HostedProjectAccess(row.ProjectAccess), Projects: []string{}, Grants: []hubapi.TokenGrantResponse{}, ExpiresAt: row.ExpiresAt, KeyScope: apikey.Scope(row.KeyScope), NativeOnly: row.NativeOnly, RevokedAt: row.RevokedAt, ID: row.ID, Name: row.Name, Scope: hubapi.APIScope(row.Scope), Fingerprint: row.Fingerprint, CreatedAt: row.CreatedAt}
	if row.RotatedAt != nil {
		result.RotatedAt = *row.RotatedAt
	}
	return result
}

func (s *Service) CreateToken(ctx context.Context, request hubapi.TokenRequest) (hubapi.TokenResponse, error) {
	request.Name = strings.TrimSpace(request.Name)
	if request.Name == "" || len(request.Name) > 200 || !s.deps.ValidAPIScope(request.Scope) {
		return hubapi.TokenResponse{}, hubapi.NativePublicInvalid("Token name and scope are required")
	}
	now := s.deps.Clock().UTC().Truncate(time.Microsecond)
	token, err := s.deps.GenerateToken()
	if err != nil {
		return hubapi.TokenResponse{}, err
	}
	hash := apikey.HashToken(token)
	row := accessstore.Credential{OrganizationID: s.deps.Organization, ID: strings.TrimSpace(s.deps.NewTokenID()), Name: request.Name, Hash: hash, Fingerprint: hubapi.TokenFingerprint(hash), Scope: string(request.Scope), CreatedAt: now, UpdatedAt: now, ExpiresAt: request.ExpiresAt, ProjectAccess: "selected", Kind: "service"}
	if row.ID == "" {
		return hubapi.TokenResponse{}, hubapi.NativePublicInvalid("Token identity is required")
	}
	var scope hubscope.NativeScope
	if request.Issuer != nil {
		issuer := *request.Issuer
		if issuer.Hosted == nil || issuer.Hosted.SupportActor != "" || issuer.HostedKeyScope != "" {
			return hubapi.TokenResponse{}, auth.ErrHostedIdentity
		}
		if request.Scope != hubapi.APIScopeOperator && request.Scope != hubapi.APIScopeAdmin || (request.Scope == hubapi.APIScopeAdmin) != (request.KeyScope == apikey.ScopeAdmin) || !hubscope.HostedRoleAllows(issuer.HostedRole, request.KeyScope, "credentials") {
			return hubapi.TokenResponse{}, hubapi.NativePublicInvalid("Select a scope allowed by your current role")
		}
		if request.ExpiresAt != nil && (!request.ExpiresAt.After(now) || request.ExpiresAt.After(now.Add(90*24*time.Hour))) {
			return hubapi.TokenResponse{}, hubapi.NativePublicInvalid("Select no expiry or an expiry within 90 days")
		}
		access, message := s.deps.ResolveProjectAccess(request.ProjectAccess, request.ProjectIDs)
		if message != "" {
			return hubapi.TokenResponse{}, hubapi.NativePublicInvalid(message)
		}
		identity, current, err := s.deps.HostedMutationIdentity(ctx, issuer)
		if err != nil {
			return hubapi.TokenResponse{}, hubscope.OperatorAuthorizationError(err)
		}
		if identity.Subject != issuer.Hosted.Subject || current.ID != issuer.HostedMembership {
			return hubapi.TokenResponse{}, auth.ErrHostedIdentity
		}
		row.Kind = request.Kind
		if row.Kind == "" {
			row.Kind = "personal"
		}
		if row.Kind != "personal" && row.Kind != "service" {
			return hubapi.TokenResponse{}, hubapi.NativePublicInvalid("Choose a personal or service key")
		}
		row.NativeOnly, row.UserID, row.MembershipID, row.KeyScope, row.ProjectAccess = true, issuer.Hosted.Subject, issuer.HostedMembership, string(request.KeyScope), string(access)
		scope = hubscope.NativeScope{Organization: row.OrganizationID, Credential: issuer, Action: "credentials", RequireHostedAdmin: request.KeyScope == apikey.ScopeAdmin}
	}
	err = s.write(ctx, row.OrganizationID, func(w tenantstore.Writer) error {
		if err := s.authorizeCredentialMaintenanceWrite(ctx, w, row.OrganizationID); err != nil {
			return err
		}
		if request.Issuer != nil {
			member, err := w.AuthorizeAccess(ctx, s.deps.AccessAuthority(scope, false), now)
			if err != nil {
				return err
			}
			if !hubscope.HostedRoleAllows(hubapi.LesserHostedRole(member.Role, scope.Credential.HostedRole), request.KeyScope, "credentials") {
				return auth.ErrHostedIdentity
			}
			for _, project := range request.ProjectIDs {
				if !hostedplans.SafeID(project) {
					return hubapi.NativeNotFound()
				}
				scope.Project = tracker.ProjectID(project)
				if err := s.deps.AuthorizeScope(ctx, w, scope, false); err != nil {
					return err
				}
			}
		}
		if err := w.CreateAccessCredential(ctx, row); err != nil {
			if errors.Is(err, corestore.ErrUniqueViolation) {
				return hubapi.NativeConflict(0)
			}
			return err
		}
		for _, project := range request.ProjectIDs {
			if err := w.SetAccessTokenGrant(ctx, accessstore.TokenGrant{OrganizationID: row.OrganizationID, TokenID: row.ID, ProjectID: tracker.ProjectID(project)}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return hubapi.TokenResponse{}, err
	}
	response := TokenResponse(row)
	response.Token = token
	response.Projects = append([]string{}, request.ProjectIDs...)
	return response, nil
}

func (s *Service) RotateToken(ctx context.Context, id string) (hubapi.TokenResponse, error) {
	token, err := s.deps.GenerateToken()
	if err != nil {
		return hubapi.TokenResponse{}, err
	}
	now := s.deps.Clock().UTC().Truncate(time.Microsecond)
	hash := apikey.HashToken(token)
	var response hubapi.TokenResponse
	err = s.write(ctx, s.deps.Organization, func(w tenantstore.Writer) error {
		if err := s.authorizeCredentialMaintenanceWrite(ctx, w, s.deps.Organization); err != nil {
			return err
		}
		if err := w.RotateAccessCredential(ctx, id, hash, hubapi.TokenFingerprint(hash), now); err != nil {
			return err
		}
		row, err := w.AccessCredential(ctx, id)
		response = TokenResponse(row)
		return err
	})
	if err != nil {
		return hubapi.TokenResponse{}, err
	}
	response.Token = token
	return response, nil
}

func (s *Service) RevokeToken(ctx context.Context, id string) error {
	return s.write(ctx, s.deps.Organization, func(w tenantstore.Writer) error {
		if err := s.authorizeCredentialMaintenanceWrite(ctx, w, s.deps.Organization); err != nil {
			return err
		}
		return w.RevokeAccessCredential(ctx, id, s.deps.Clock())
	})
}

func (s *Service) GrantNativeToken(ctx context.Context, id, organization, project string) error {
	if s.deps.CredentialMaintenance && tracker.OrganizationID(organization) != s.deps.Organization {
		return accessstore.ErrDenied
	}
	return s.write(ctx, tracker.OrganizationID(organization), func(w tenantstore.Writer) error {
		if err := s.authorizeCredentialMaintenanceWrite(ctx, w, tracker.OrganizationID(organization)); err != nil {
			return err
		}
		if _, err := w.RunnerIdentityByCredential(ctx, id); !errors.Is(err, corestore.ErrNotFound) {
			if err != nil {
				return err
			}
			return hubapi.NativeNotFound()
		}
		if err := w.ScopeAccessCredentialToNative(ctx, id, s.deps.Clock()); err != nil {
			return err
		}
		return w.SetAccessTokenGrant(ctx, accessstore.TokenGrant{OrganizationID: tracker.OrganizationID(organization), TokenID: id, ProjectID: tracker.ProjectID(project)})
	})
}

func (s *Service) CreateNativeOrganization(ctx context.Context, name string) (NativeOrganization, error) {
	if strings.TrimSpace(name) == "" || len(name) > 200 {
		return NativeOrganization{}, hubapi.NativePublicInvalid("Organization name is required")
	}
	organization := NativeOrganization{ID: tracker.OrganizationID(hubapi.NewID("org")), Name: name}
	organization.Slug = strings.ReplaceAll(string(organization.ID), "_", "-")
	secret, audit, err := s.deps.NewCursorSecret(organization.ID)
	if err != nil {
		return NativeOrganization{}, err
	}
	err = s.write(ctx, organization.ID, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(ctx, accessstore.Organization{OrganizationID: organization.ID, Name: organization.Name, Slug: organization.Slug, CreatedAt: s.deps.Clock()}); err != nil {
			return err
		}
		return w.EnsureOrganizationSecret(ctx, secret, audit)
	})
	return organization, err
}

func (s *Service) HostedKeys(ctx context.Context, credential hubapi.APICredential) ([]APIKey, error) {
	credential, err := s.deps.HostedKeyCredential(ctx, credential)
	if err != nil {
		return nil, err
	}
	result := []APIKey{}
	var after string
	for {
		var rows []accessstore.Credential
		err := s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
			if err := s.deps.AuthorizeScope(ctx, r, hubscope.NativeScope{Organization: s.deps.Organization, Credential: credential}, false); err != nil {
				return err
			}
			var err error
			rows, err = r.AccessMemberCredentials(ctx, credential.Hosted.Subject, after, 200)
			return err
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			after = row.ID
			if row.UserID != credential.Hosted.Subject || row.MembershipID != credential.HostedMembership {
				continue
			}
			key := APIKey{Kind: row.Kind, ProjectAccess: hubapi.HostedProjectAccess(row.ProjectAccess), ID: row.ID, Name: row.Name, Scope: apikey.Scope(row.KeyScope), CreatedAt: hubapi.FormatHubTime(row.CreatedAt), Fingerprint: row.Fingerprint, Revoked: row.RevokedAt != nil, Projects: []string{}}
			if row.ExpiresAt != nil {
				key.Expiry = new(hubapi.FormatHubTime(*row.ExpiresAt))
			}
			if row.RevokedAt != nil {
				key.RevokedAt = new(hubapi.FormatHubTime(*row.RevokedAt))
			}
			if row.ProjectAccess == "selected" {
				var project tracker.ProjectID
				for {
					var grants []accessstore.TokenGrant
					if err := s.read(ctx, row.OrganizationID, func(r tenantstore.Reader) error {
						var err error
						grants, err = r.AccessTokenGrants(ctx, row.ID, project, 200)
						return err
					}); err != nil {
						return nil, err
					}
					for _, grant := range grants {
						project = grant.ProjectID
						key.Projects = append(key.Projects, string(project))
					}
					if len(grants) < 200 {
						break
					}
				}
			}
			result = append(result, key)
		}
		if len(rows) < 200 {
			return result, nil
		}
	}
}

func (s *Service) RequireCredentialMaintenance(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		readCtx := c.Request().Context()
		c.Response().Header().Set("Cache-Control", "no-store")
		if _, err := s.deps.APIBearerToken(c); err != nil || c.Request().Header.Get("Origin") != "" {
			return c.NoContent(http.StatusUnauthorized)
		}
		credential, status, err := s.deps.AuthenticateAPIRequest(c)
		if err != nil {
			if status == http.StatusForbidden {
				return s.deps.HostedJSONError(c, status, "Instance administrator credential is not authorized")
			}
			return c.NoContent(status)
		}
		if credential.Scope != hubapi.APIScopeAdmin || credential.NativeOnly || credential.Hosted != nil || credential.Runner.RunnerID != "" || credential.HostedKeyKind != "service" || credential.HostedProjectAccess != hubapi.HostedProjectsAll {
			return s.deps.HostedJSONError(c, http.StatusForbidden, "A non-native instance administrator credential is required")
		}
		var member bool
		err = s.read(readCtx, s.deps.Organization, func(r tenantstore.Reader) error {
			var err error
			member, err = r.AccessCredentialHasMember(readCtx, credential.ID)
			return err
		})
		if err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		if member {
			return s.deps.HostedJSONError(c, http.StatusForbidden, "Hosted member credentials cannot maintain instance credentials")
		}
		identity := &auth.HostedIdentity{Subject: credential.ID, CreatedAt: s.deps.Clock()}
		route := c.Request().Method + " " + c.Request().URL.Path
		if err := s.deps.HostedAudit(c.Request().Context(), identity, "credential_maintenance_attempt", route, "", 0); err != nil {
			return s.deps.NativeAPIError(c, err)
		}
		c.Set("hub_api_credential", credential)
		ctx := context.WithValue(c.Request().Context(), credentialMaintenanceAuthorityKey{}, accessstore.Authority{CredentialID: credential.ID, Hash: credential.Hash, Admin: true, Write: true})
		c.SetRequest(c.Request().WithContext(ctx))
		if err := next(c); err != nil {
			c.Error(err)
		}
		return s.deps.HostedAudit(c.Request().Context(), identity, "credential_maintenance", route, "", c.Response().Status)
	}
}

func (s *Service) checkHostedBinding(tenant accessstore.Tenant) error {
	cfg := s.deps.Hosted
	if cfg == nil || tenant.OrganizationID != s.deps.Organization || tenant.BootstrapSubject != cfg.BootstrapSubject {
		return s.deps.ErrHostedDatabaseBinding
	}
	if s.deps.CredentialMaintenance && cfg.WorkOSOrganizationID == "" {
		return s.deps.ErrHostedDatabaseBinding
	}
	if tenant.ProviderID != cfg.WorkOSOrganizationID && (s.deps.CredentialMaintenance || cfg.WorkOSOrganizationID != "" || cfg.BootstrapSubject == "") {
		return s.deps.ErrHostedDatabaseBinding
	}
	deployment, generation := cfg.Deployment()
	if tenant.Deployment != deployment || tenant.AllocationGeneration != generation {
		return s.deps.ErrHostedDatabaseBinding
	}
	if tenant.PublicURL != cfg.PublicURL && (tenant.Deployment != "shared" || cfg.SharedEntry == nil || !cloudorigin.Aliases(tenant.PublicURL, cfg.PublicURL)) {
		return s.deps.ErrHostedDatabaseBinding
	}
	return nil
}

func (s *Service) ValidateHostedBinding(ctx context.Context) error {
	return s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error {
		tenant, err := r.AccessTenant(ctx)
		if errors.Is(err, tenantauth.ErrUnavailable) {
			return err
		}
		if errors.Is(err, corestore.ErrNotFound) {
			return s.deps.ErrHostedDatabaseBinding
		}
		if err != nil {
			return err
		}
		return s.checkHostedBinding(tenant)
	})
}

func (s *Service) authorizeCredentialMaintenanceWrite(ctx context.Context, w tenantstore.Writer, organization tracker.OrganizationID) error {
	if !s.deps.CredentialMaintenance {
		return nil
	}
	authority, ok := ctx.Value(credentialMaintenanceAuthorityKey{}).(accessstore.Authority)
	if !ok || authority.CredentialID == "" || authority.Hash == "" || organization != s.deps.Organization {
		return accessstore.ErrDenied
	}
	if err := w.LockAccessOrganization(ctx); err != nil {
		return err
	}
	tenant, err := w.AccessTenant(ctx)
	if err != nil {
		return err
	}
	if err := s.checkHostedBinding(tenant); err != nil {
		return err
	}
	if _, err := w.AuthorizeAccess(ctx, authority, s.deps.Clock()); err != nil {
		return err
	}
	credential, err := w.AccessCredential(ctx, authority.CredentialID)
	if err != nil {
		return err
	}
	if credential.Scope != string(hubapi.APIScopeAdmin) || credential.Kind != "service" || credential.ProjectAccess != string(hubapi.HostedProjectsAll) || credential.NativeOnly || credential.UserID != "" || credential.MembershipID != "" {
		return accessstore.ErrDenied
	}
	member, err := w.AccessCredentialHasMember(ctx, credential.ID)
	if err != nil {
		return err
	}
	if member {
		return accessstore.ErrDenied
	}
	return nil
}
