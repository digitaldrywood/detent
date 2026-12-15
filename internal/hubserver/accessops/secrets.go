package accessops

import (
	"context"
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func secretStatusFor(secret accessstore.Secret) SecretStatus {
	return SecretStatus{Kind: secret.Kind, Present: true, OrganizationSlug: secret.OrganizationSlug, KeyVersion: secret.Envelope.Version}
}

func (s *Service) ReadSecretStatus(ctx context.Context, scope hubscope.NativeScope) (SecretStatus, error) {
	result := SecretStatus{Kind: s.deps.FlySpritesToken}
	err := s.read(ctx, scope.Organization, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeScope(ctx, r, scope, false); err != nil {
			return err
		}
		secret, err := r.AccessSecret(ctx, scope.Project, s.deps.FlySpritesToken)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		result = secretStatusFor(secret)
		return nil
	})
	return result, err
}

func (s *Service) SecretWrite(ctx context.Context, scope hubscope.NativeScope, write func(tenantstore.Writer) error) error {
	if scope.Credential.Hosted != nil {
		_, membership, err := s.deps.HostedMutationIdentity(ctx, scope.Credential)
		if err != nil {
			return err
		}
		if membership.ID != scope.Credential.HostedMembership {
			return accessstore.ErrDenied
		}
		scope.Credential.HostedRole = hubapi.LesserHostedRole(scope.Credential.HostedRole, membership.Role.Slug)
	}
	return s.write(ctx, scope.Organization, func(w tenantstore.Writer) error {
		if err := s.deps.AuthorizeScope(ctx, w, scope, true); err != nil {
			return err
		}
		return write(w)
	})
}

func (s *Service) SecretAudit(scope hubscope.NativeScope, event string, version int) accessstore.SecretAudit {
	return accessstore.SecretAudit{OrganizationID: scope.Organization, ProjectID: scope.Project, Actor: s.deps.SecretActor(scope), Kind: s.deps.FlySpritesToken, Event: event, KeyVersion: version, RecordedAt: s.deps.Clock()}
}

func (s *Service) SetProjectSecret(c echo.Context, scope hubscope.NativeScope, token []byte, statusJSON func(SecretStatus) any) error {
	ctx := c.Request().Context()
	if err := s.SecretWrite(ctx, scope, func(w tenantstore.Writer) error {
		return w.RecordAccessSecretAudit(ctx, s.SecretAudit(scope, "use", s.deps.SecretKeys.Version()))
	}); err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	slug, resolved, rollback, err := s.deps.ValidateSpritesToken(ctx, s.deps.SpritesHTTPClient, token)
	clear(token)
	if err != nil {
		clear(resolved)
		return s.deps.HostedJSONError(c, http.StatusUnprocessableEntity, err.Error())
	}
	saved := false
	defer func() {
		if !saved && rollback != nil {
			rollback(ctx)
		}
	}()
	envelope, err := s.deps.SecretKeys.Seal(resolved, accessstore.SecretAAD(scope.Organization, scope.Project, s.deps.FlySpritesToken))
	clear(resolved)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	secret := accessstore.Secret{OrganizationID: scope.Organization, ProjectID: scope.Project, Kind: s.deps.FlySpritesToken, OrganizationSlug: slug, Envelope: envelope, UpdatedAt: s.deps.Clock()}
	if err := accessstore.VerifySecret(s.deps.SecretKeys, secret); err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	err = s.SecretWrite(ctx, scope, func(w tenantstore.Writer) error {
		old, err := w.AccessSecret(ctx, scope.Project, s.deps.FlySpritesToken)
		event := "set"
		if err == nil {
			event = "replace"
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err == nil && old.Envelope.Version <= 0 {
			return accessstore.ErrDenied
		}
		return w.StoreAccessSecret(ctx, secret, s.SecretAudit(scope, event, envelope.Version))
	})
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	saved = true
	return c.JSON(http.StatusOK, statusJSON(secretStatusFor(secret)))
}

func (s *Service) RemoveProjectSecret(ctx context.Context, scope hubscope.NativeScope) error {
	return s.SecretWrite(ctx, scope, func(w tenantstore.Writer) error {
		old, err := w.AccessSecret(ctx, scope.Project, s.deps.FlySpritesToken)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return w.DeleteAccessSecret(ctx, scope.Project, s.deps.FlySpritesToken, s.SecretAudit(scope, "remove", old.Envelope.Version))
	})
}

func (s *Service) CheckSecretKeys(ctx context.Context) error {
	return accessstore.VerifyTenantSecrets(ctx, func(ctx context.Context, read func(accessstore.Reader) error) error {
		return s.read(ctx, s.deps.Organization, func(r tenantstore.Reader) error { return read(r) })
	}, s.deps.SecretKeys)
}

func (s *Service) RewrapSecrets(ctx context.Context) error {
	if s.deps.Repository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	if s.deps.SecretKeys == nil {
		return nil
	}
	var project tracker.ProjectID
	var kind string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var page []accessstore.Secret
		err := s.deps.Repository.ReadTenant(ctx, s.deps.Organization, corestore.Background, func(r tenantstore.Reader) error {
			var err error
			page, err = r.AccessSecrets(ctx, project, kind, 200)
			return err
		})
		if err != nil {
			return err
		}
		for _, secret := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			project, kind = secret.ProjectID, secret.Kind
			if secret.Envelope.Version == s.deps.SecretKeys.Version() {
				continue
			}
			envelope, err := s.deps.SecretKeys.Rewrap(secret.Envelope, accessstore.SecretAAD(secret.OrganizationID, secret.ProjectID, secret.Kind))
			if err == nil {
				err = s.deps.Repository.WriteTenant(ctx, secret.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
					return w.RewrapAccessSecret(ctx, secret, envelope, accessstore.SecretAudit{OrganizationID: secret.OrganizationID, ProjectID: secret.ProjectID, Kind: secret.Kind, Actor: "system:rewrap", Event: "rotate", KeyVersion: envelope.Version, RecordedAt: s.deps.Clock()})
				})
			}
			if err != nil && !errors.Is(err, corestore.ErrRevisionConflict) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				s.deps.Logger.Error("rewrap provider secret", "error", err, "organization_id", secret.OrganizationID, "project_id", secret.ProjectID, "kind", secret.Kind, "master_key_version", secret.Envelope.Version)
			}
		}
		if len(page) < 200 {
			return nil
		}
	}
}

func (s *Service) MaintainSecret(ctx context.Context, organization tracker.OrganizationID, after SecretCursor) (SecretCursor, bool, error) {
	if organization == "" || s.deps.Repository == nil {
		return after, false, corestore.ErrTenantMismatch
	}
	if s.deps.SecretKeys == nil {
		return after, false, nil
	}
	var page []accessstore.Secret
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Background, func(r tenantstore.Reader) error {
		var err error
		page, err = r.AccessSecretsNeedingRewrap(ctx, s.deps.SecretKeys.Version(), after.ProjectID, after.Kind, 1)
		return err
	})
	if err != nil {
		return after, false, err
	}
	if len(page) == 0 {
		return SecretCursor{}, false, nil
	}
	secret := page[0]
	next := SecretCursor{ProjectID: secret.ProjectID, Kind: secret.Kind}
	if secret.Envelope.Version == s.deps.SecretKeys.Version() {
		return next, true, nil
	}
	envelope, err := s.deps.SecretKeys.Rewrap(secret.Envelope, accessstore.SecretAAD(organization, secret.ProjectID, secret.Kind))
	if err != nil {
		return next, true, err
	}
	err = s.deps.Repository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
		return w.RewrapAccessSecret(ctx, secret, envelope, accessstore.SecretAudit{OrganizationID: organization, ProjectID: secret.ProjectID, Kind: secret.Kind, Actor: "system:rewrap", Event: "rotate", KeyVersion: envelope.Version, RecordedAt: s.deps.Clock()})
	})
	if errors.Is(err, corestore.ErrRevisionConflict) {
		err = nil
	}
	return next, true, err
}

func (s *Service) ResolveSpritesSecret(ctx context.Context, db hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error) {
	if s.deps.Repository == nil {
		return s.deps.FallbackSpritesSecret(ctx, db, scope)
	}
	var secret accessstore.Secret
	err := s.read(ctx, scope.Organization, func(r tenantstore.Reader) error {
		var err error
		secret, err = r.AccessSecret(ctx, scope.Project, s.deps.FlySpritesToken)
		if errors.Is(err, corestore.ErrNotFound) && scope.Project != "" {
			secret, err = r.AccessSecret(ctx, "", s.deps.FlySpritesToken)
		}
		return err
	})
	if err != nil {
		return scope, "", hubsecrets.Envelope{}, err
	}
	if err := accessstore.VerifySecret(s.deps.SecretKeys, secret); err != nil {
		return scope, "", hubsecrets.Envelope{}, err
	}
	scope.Project = secret.ProjectID
	return scope, secret.OrganizationSlug, secret.Envelope, nil
}
