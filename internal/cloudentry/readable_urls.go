package cloudentry

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/readableurl"
)

const maxOrganizationSlugBodyBytes = 4 << 10

func (s *Service) readableProxy(c echo.Context) error {
	parts := strings.Split(strings.Trim(c.Request().URL.Path, "/"), "/")
	if readableurl.Validate(parts[0]) != nil {
		return readableNotFound(c)
	}
	if wantsHTMLNavigation(c) {
		if _, err := s.session(c); err != nil {
			if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
				return c.NoContent(http.StatusServiceUnavailable)
			}
			returnPath := "/organizations"
			if validReturnPath(c.Request().URL.Path, "") {
				returnPath = c.Request().URL.Path
			}
			return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+url.Values{"return": {returnPath}}.Encode())
		}
	}
	var id string
	if err := s.registry.store.db.QueryRowContext(c.Request().Context(), "SELECT organization_id FROM platform.organization_slugs WHERE slug=$1", parts[0]).Scan(&id); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	if len(parts) == 1 {
		return s.readableOrganizationRoot(c, id)
	}
	c.SetParamNames("organization")
	c.SetParamValues(id)
	c.Set("readable_url", true)
	return s.proxy(c)
}

func (s *Service) readableOrganizationRoot(c echo.Context, id string) error {
	if c.Request().Method != http.MethodGet || c.Request().Header.Get(echo.HeaderAuthorization) != "" {
		return readableNotFound(c)
	}
	organization, err := s.readyOrganization(c.Request().Context(), id)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	claims := cloudassert.Claims{}
	if status, _, err := s.browserClaims(c, organization, &claims); err != nil {
		return s.readableSignIn(c, organization, status)
	}
	target := s.organizationRoleHome(organization, claims.Role)
	if query := c.Request().URL.RawQuery; query != "" {
		target += "?" + query
	}
	return c.Redirect(http.StatusSeeOther, target)
}

func (s *Service) readableSignIn(c echo.Context, organization Organization, status int) error {
	if status == http.StatusServiceUnavailable {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	if status != http.StatusUnauthorized || !wantsHTMLNavigation(c) {
		return readableNotFound(c)
	}
	session, err := s.session(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	choices, err := s.organizationChoices(c.Request().Context(), session)
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	for _, choice := range choices {
		if choice.ID != organization.ID {
			continue
		}
		returnPath := s.legacyOrganizationHome(organization.ID)
		if _, rest, ok := strings.Cut(strings.Trim(c.Request().URL.Path, "/"), "/"); ok && rest != "" && validReturnPath("/organizations/"+organization.ID+"/"+rest, organization.ID) {
			returnPath = "/organizations/" + organization.ID + "/" + rest
		}
		query := url.Values{"organization": {organization.ID}, "return": {returnPath}}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+query.Encode())
	}
	return readableNotFound(c)
}

func readableNotFound(c echo.Context) error {
	return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "The requested operation is unavailable"})
}

func (s *Service) organizationSlug(c echo.Context) (resultErr error) {
	ctx := c.Request().Context()
	organization, err := s.readyOrganization(ctx, c.Param("organization"))
	if err != nil {
		if entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	if c.Request().Header.Get(echo.HeaderAuthorization) != "" {
		return readableNotFound(c)
	}
	claims := cloudassert.Claims{}
	if status, _, err := s.browserClaims(c, organization, &claims); err != nil {
		if status == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		return readableNotFound(c)
	}
	if c.Request().Method == http.MethodGet {
		return c.JSON(http.StatusOK, map[string]string{"slug": organization.Slug})
	}
	if claims.Role != "owner" && claims.Role != "admin" {
		return readableNotFound(c)
	}
	if c.Request().Header.Get("X-CSRF-Token") != claims.CSRF {
		return c.JSON(http.StatusForbidden, map[string]string{"code": "invalid_csrf", "message": "Reload the form and try again"})
	}
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, maxOrganizationSlugBodyBytes)
	var input struct {
		Slug         string `json:"slug"`
		ExpectedSlug string `json:"expected_slug"`
	}
	if err := c.Bind(&input); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return c.JSON(http.StatusRequestEntityTooLarge, map[string]string{"code": "payload_too_large", "message": "Request body is too large"})
		}
		return c.JSON(http.StatusBadRequest, map[string]string{"code": "invalid_request", "message": "Invalid request"})
	}
	if err := readableurl.Validate(input.Slug); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"code": "invalid_request", "message": err.Error()})
	}
	tx, err := s.registry.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.cleanup(ctx, &resultErr)
	var current, owner string
	if err := tx.QueryRowContext(ctx, "SELECT slug FROM platform.organizations WHERE id=$1", organization.ID).Scan(&current); err != nil {
		return err
	}
	if current != input.ExpectedSlug {
		return c.JSON(http.StatusConflict, map[string]string{"code": "revision_conflict", "message": "The slug changed; reload and try again"})
	}
	err = tx.QueryRowContext(ctx, "SELECT organization_id FROM platform.organization_slugs WHERE slug=$1", input.Slug).Scan(&owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if owner != "" && owner != organization.ID {
		return c.JSON(http.StatusConflict, map[string]string{"code": "slug_conflict", "message": "This slug is already reserved"})
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO platform.organization_slugs(slug,organization_id) VALUES($1,$2) ON CONFLICT DO NOTHING", input.Slug, organization.ID); err != nil {
		return err
	}
	if _, err := tx.ExecOrganizationMutation(ctx, organization.ID, "UPDATE platform.organizations SET slug=$1,updated_at=$2 WHERE id=$3", input.Slug, formatTime(s.config.Now()), organization.ID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]string{"slug": input.Slug})
}
