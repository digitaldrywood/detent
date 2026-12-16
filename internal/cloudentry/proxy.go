package cloudentry

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var strippedRequestHeaders = []string{
	"Cookie", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port",
	"X-Real-Ip", "X-Original-Url", "X-Rewrite-Url", "X-Original-Forwarded-For", cloudassert.Header,
}

func (s *Service) tenantRequestBudget() time.Duration {
	if s.config.tenantRequestBudget > 0 {
		return s.config.tenantRequestBudget
	}
	return entryauthority.DefaultTenantRequestBudget
}

func (s *Service) proxyResponseHeaderTimeout() time.Duration {
	return max(s.tenantRequestBudget(), tracker.NativeLongPollRequestBudget)
}

func (s *Service) browserFailure(c echo.Context, organization string, status int) error {
	request := c.Request()
	if status == http.StatusServiceUnavailable {
		if strings.HasPrefix(request.URL.Path, "/api/") || request.Header.Get("Accept") == "application/json" {
			return c.JSON(status, map[string]string{"code": "unavailable", "message": "Service is temporarily unavailable"})
		}
		return s.browserUnavailable(c, status)
	}
	if (request.Method == http.MethodGet || request.Method == http.MethodHead) && !strings.Contains(request.URL.Path, "/api/") && !wantsJSON(c) &&
		request.Header.Get("Sec-Fetch-Mode") == "navigate" && request.Header.Get("Sec-Fetch-Dest") == "document" &&
		request.Header.Get("HX-Request") != "true" && request.Header.Get("X-Requested-With") == "" &&
		!strings.Contains(request.Header.Get("Accept"), "text/event-stream") && status == http.StatusUnauthorized {
		query := url.Values{"organization": {organization}}
		if validReturnPath(request.URL.Path, organization) {
			query.Set("return", request.URL.Path)
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+query.Encode())
	}
	if strings.HasPrefix(request.URL.Path, "/api/") || wantsJSON(c) {
		return c.JSON(status, map[string]string{"code": "unauthorized", "message": "Sign in to this organization to continue"})
	}
	if status == http.StatusUnauthorized {
		return s.denied(c, status, "Sign in again to continue")
	}
	return s.denied(c, status, "This organization is unavailable to your account. Choose another organization.")
}

func wantsHTMLNavigation(c echo.Context) bool {
	request := c.Request()
	if (request.Method != http.MethodGet && request.Method != http.MethodHead) || strings.Contains(request.URL.Path, "/api/") || request.Header.Get(echo.HeaderAuthorization) != "" || wantsJSON(c) {
		return false
	}
	for value := range strings.SplitSeq(request.Header.Get(echo.HeaderAccept), ",") {
		mediaType, params, err := mime.ParseMediaType(value)
		if err != nil || mediaType != echo.MIMETextHTML {
			continue
		}
		if quality, ok := params["q"]; ok {
			q, err := strconv.ParseFloat(quality, 64)
			if err != nil || !(q > 0 && q <= 1) {
				continue
			}
		}
		return true
	}
	return false
}

const (
	verificationToken     = "token"
	verificationRefreshed = "refreshed"
)

// browserClaims authorizes a proxied browser request from the stored
// session and the organization's WorkOS access token, verified locally
// against the cached JWKS. The provider is called only to refresh an expired
// access token, so revocation and membership removal take effect at the next
// refresh, one access-token lifetime at most.
func (s *Service) browserClaims(c echo.Context, organization Organization, claims *cloudassert.Claims) (int, string, error) {
	ctx := c.Request().Context()
	session, err := s.storedSession(c)
	if err != nil {
		return entryAuthStatus(err, http.StatusUnauthorized), "", err
	}
	method := c.Request().Method
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions && !s.sameOrigin(c) {
		return http.StatusForbidden, "", errors.New("cross-origin browser mutation")
	}
	authorized, err := s.auth.authorization(ctx, session, organization.ID)
	if err != nil {
		return entryAuthStatus(err, http.StatusUnauthorized), "", err
	}
	role, err := s.readPlatformRole(ctx, session.Email)
	if err != nil {
		return http.StatusServiceUnavailable, "", err
	}
	subject, email := session.Subject, session.Email
	if authorized.Support {
		if (role != "admin" && role != "support") || authorized.EffectiveEmail == "" {
			s.dropAuthorization(ctx, authorized)
			return http.StatusForbidden, "", ErrNoSession
		}
		subject, email = authorized.Identity.Subject, authorized.EffectiveEmail
	}
	access, verification, status, err := s.verifiedAccess(ctx, authorized)
	if err != nil {
		return status, verification, err
	}
	switch {
	case access.Subject != subject || access.SessionID != authorized.Identity.SessionID || !strings.EqualFold(access.SupportActor, authorized.Identity.SupportActor):
		s.dropAuthorization(ctx, authorized)
		return http.StatusUnauthorized, verification, ErrNoSession
	case access.OrganizationID != organization.ProviderID || !auth.ValidOrganizationRole(access.Role):
		s.dropAuthorization(ctx, authorized)
		return http.StatusForbidden, verification, ErrNoSession
	}
	identity := authorized.Identity
	claims.Kind = cloudassert.KindBrowser
	claims.Subject, claims.Email, claims.ProviderOrganization, claims.ProviderSession = subject, email, organization.ProviderID, identity.SessionID
	claims.SupportActor, claims.SupportReason = identity.SupportActor, identity.SupportReason
	claims.SessionCreatedAt, claims.SessionExpiresAt = identity.CreatedAt, identity.ExpiresAt
	claims.Role, claims.AccessExpiresAt = access.Role, access.ExpiresAt
	if !authorized.Support {
		claims.PlatformRole = role
	}
	claims.Binding, claims.CSRF = authorized.Binding, cloudassert.CSRFToken(session.CSRFSecret, organization.ID)
	return http.StatusOK, verification, nil
}

// verifiedAccess returns the authorization's current access claims. A valid
// stored token costs no provider call; an expired one is refreshed once,
// serialized per authorization because WorkOS refresh tokens are single use.
// A rejected refresh means the provider session ended, so the authorization
// is dropped; an unreachable provider is a transient 503.
func (s *Service) verifiedAccess(ctx context.Context, authorized authorization) (auth.HostedAccess, string, int, error) {
	tokens, err := s.auth.tokens(authorized)
	if err != nil && entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
		return auth.HostedAccess{}, verificationToken, http.StatusServiceUnavailable, err
	}
	if err != nil || tokens.AccessToken == "" || tokens.RefreshToken == "" {
		s.dropAuthorization(ctx, authorized)
		return auth.HostedAccess{}, verificationToken, http.StatusUnauthorized, ErrNoSession
	}
	access, err := s.config.Provider.VerifyAccess(ctx, tokens.AccessToken)
	if err == nil {
		return access, verificationToken, http.StatusOK, nil
	}
	if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
		return auth.HostedAccess{}, verificationToken, http.StatusServiceUnavailable, err
	}
	if !errors.Is(err, auth.ErrAccessExpired) {
		s.dropAuthorization(ctx, authorized)
		return auth.HostedAccess{}, verificationToken, http.StatusUnauthorized, ErrNoSession
	}
	unlock := s.refreshes.Lock(authorized.Binding)
	defer unlock()
	current, err := s.auth.authorizationByBinding(ctx, authorized.Binding)
	if err != nil {
		return auth.HostedAccess{}, verificationRefreshed, entryAuthStatus(err, http.StatusUnauthorized), err
	}
	if tokens, err = s.auth.tokens(current); err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, err
		}
		s.dropAuthorization(ctx, authorized)
		return auth.HostedAccess{}, verificationRefreshed, http.StatusUnauthorized, ErrNoSession
	}
	if access, err := s.config.Provider.VerifyAccess(ctx, tokens.AccessToken); err == nil {
		return access, verificationRefreshed, http.StatusOK, nil
	} else if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
		return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, err
	} else if !errors.Is(err, auth.ErrAccessExpired) {
		s.dropAuthorization(ctx, authorized)
		return auth.HostedAccess{}, verificationRefreshed, http.StatusUnauthorized, ErrNoSession
	}
	// The redeemed refresh token is spent, so the rotated pair is persisted
	// even if the browser gives up on this request.
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	access, rotated, err := s.config.Provider.RefreshAccess(detached, tokens.RefreshToken, current.Identity.OrganizationID)
	if err != nil && entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
		if rotated.RefreshToken != "" {
			if err := s.auth.storeTokens(detached, authorized.Binding, rotated, tokens); err != nil {
				s.config.Logger.WarnContext(ctx, "shared entry could not store rotated tokens", "organization", authorized.Organization)
			}
		}
		return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, err
	}
	if err != nil {
		latest, lookupErr := s.auth.authorizationByBinding(detached, authorized.Binding)
		if lookupErr != nil && entryAuthStatus(lookupErr, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, lookupErr
		}
		if lookupErr == nil && latest.sealedRefresh != current.sealedRefresh {
			if latestTokens, openErr := s.auth.tokens(latest); openErr == nil {
				if access, verifyErr := s.config.Provider.VerifyAccess(detached, latestTokens.AccessToken); verifyErr == nil {
					return access, verificationRefreshed, http.StatusOK, nil
				} else if entryAuthStatus(verifyErr, http.StatusUnauthorized) == http.StatusServiceUnavailable {
					return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, verifyErr
				}
			} else if entryAuthStatus(openErr, http.StatusUnauthorized) == http.StatusServiceUnavailable {
				return auth.HostedAccess{}, verificationRefreshed, http.StatusServiceUnavailable, openErr
			}
		}
		s.config.Logger.InfoContext(ctx, "shared entry token refresh rejected", "organization", authorized.Organization, "reason", auth.HostedIdentityReason(err))
		s.dropAuthorization(detached, authorized)
		return auth.HostedAccess{}, verificationRefreshed, http.StatusUnauthorized, ErrNoSession
	}
	if err := s.auth.storeTokens(detached, authorized.Binding, rotated, tokens); err != nil {
		return auth.HostedAccess{}, verificationRefreshed, entryAuthStatus(err, http.StatusUnauthorized), err
	}
	return access, verificationRefreshed, http.StatusOK, nil
}

func (s *Service) dropAuthorization(ctx context.Context, item authorization) {
	if err := s.auth.revokeAuthorization(ctx, item.Binding); err != nil {
		s.config.Logger.Warn("shared entry could not revoke an authorization")
	}
	s.revokeAtTenants(ctx, []authorization{item})
}

// logProxied records one proxied request's latency and how its browser
// identity was verified. It logs the path without its query and never
// tokens, cookies or email addresses.
func (s *Service) logProxied(c echo.Context, organization, verification string, started time.Time, extra ...any) {
	request := c.Request()
	requestID := auth.HostedRequestID(c.Response(), request)
	fields := append([]any{"request_id", requestID, "organization", organization, "method", request.Method, "path", request.URL.Path, "status", c.Response().Status, "duration_ms", time.Since(started).Milliseconds(), "verification", verification}, extra...)
	s.config.Logger.InfoContext(request.Context(), "shared entry proxied request", fields...)
}

func (s *Service) admitLargeBodyCaller(c echo.Context, organization Organization, started time.Time) (string, bool, bool, error) {
	request := c.Request()
	ctx := request.Context()
	if request.Header.Get(echo.HeaderAuthorization) != "" {
		hash, err := keyBearer(c)
		if err != nil {
			if strings.HasSuffix(request.URL.Path, "/mcp") {
				return "", false, true, s.oauthChallenge(c)
			}
			return "", false, true, keyError(c, err)
		}
		var key accessKey
		if strings.HasSuffix(request.URL.Path, "/mcp") {
			key, err = s.ActiveMCPKey(ctx, hash)
			_, token, _ := strings.Cut(request.Header.Get(echo.HeaderAuthorization), " ")
			if entryAuthStatus(err, http.StatusUnauthorized) != http.StatusServiceUnavailable && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession)) && strings.HasPrefix(token, oauth.AccessPrefix) {
				return "", false, true, s.oauthChallenge(c)
			}
		} else {
			key, err = s.ActiveCLIKey(ctx, hash)
		}
		if err != nil && (entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable || !errors.Is(err, sql.ErrNoRows)) {
			return "", false, true, keyError(c, err)
		}
		if err == nil {
			if _, err := s.keyClaims(ctx, key, organization, request.Method, request.URL.RequestURI(), nil); err != nil {
				return "", false, true, keyError(c, err)
			}
			return organization.ID + ":key:" + key.ID, true, false, nil
		}
		_, bearer, _ := strings.Cut(request.Header.Get(echo.HeaderAuthorization), " ")
		preflightClaims, claimErr := s.claims(organization, cloudassert.KindMachine, http.MethodGet, "/organizations/"+organization.ID+"/api/v2/capabilities", nil)
		if claimErr != nil {
			return "", false, true, c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Service is temporarily unavailable"})
		}
		preflightClaims.Preflight = true
		status, responseBody, callErr := s.signedCall(ctx, organization, preflightClaims, nil, bearer)
		if callErr != nil {
			s.config.Logger.WarnContext(ctx, "shared entry machine auth preflight failed", "organization", organization.ID, "error", callErr)
			return "", false, true, c.JSON(http.StatusBadGateway, map[string]string{"code": "tenant_unavailable", "message": "The organization is temporarily unavailable"})
		}
		if status != http.StatusOK && status != http.StatusForbidden {
			if len(responseBody) > 0 {
				return "", false, true, c.Blob(status, echo.MIMEApplicationJSON, responseBody)
			}
			return "", false, true, c.NoContent(status)
		}
		return organization.ID + ":machine:" + hash, false, false, nil
	}
	var probe cloudassert.Claims
	status, verified, err := s.browserClaims(c, organization, &probe)
	if err != nil {
		defer s.logProxied(c, organization.ID, verified, started)
		if c.Get("readable_url") == true {
			return "", false, true, s.readableSignIn(c, organization, status)
		}
		if status == http.StatusUnauthorized && strings.HasSuffix(request.URL.Path, "/mcp") {
			return "", false, true, s.oauthChallenge(c)
		}
		return "", false, true, s.browserFailure(c, organization.ID, status)
	}
	return organization.ID + ":browser:" + probe.Subject, false, false, nil
}

func (s *Service) proxy(c echo.Context) error {
	started := time.Now()
	request := c.Request()
	ctx := request.Context()
	if strings.Contains(request.URL.Path, "/attachment-metadata") {
		return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "Resource was not found"})
	}
	organization, err := s.registry.Organization(ctx, c.Param("organization"))
	if err != nil || organization.State != "ready" {
		if err != nil && entryAuthStatus(err, http.StatusNotFound) == http.StatusServiceUnavailable {
			return c.NoContent(http.StatusServiceUnavailable)
		}
		if c.Get("readable_url") == true {
			return readableNotFound(c)
		}
		if err == nil && organization.Managed && (organization.State == "requested" || organization.State == "allocating" || organization.State == "failed") && request.Method == http.MethodGet && !strings.HasPrefix(request.URL.Path, "/api/") {
			return c.Redirect(http.StatusSeeOther, "/organizations/"+organization.ID+"/provisioning")
		}
		return c.JSON(http.StatusNotFound, map[string]string{"code": "not_found", "message": "Resource was not found"})
	}
	limit := hubapi.SharedEntryRequestBodyLimit(request.Method, request.URL.Path)
	largeBody := hubapi.LargeBodyRequest(request.Method, request.URL.Path, request.ContentLength)
	if !largeBody && limit > cloudassert.MaxBodyBytes {
		limit = cloudassert.MaxBodyBytes
	}
	var earlyKey bool
	if largeBody {
		caller, isKey, handled, err := s.admitLargeBodyCaller(c, organization, started)
		if handled {
			return err
		}
		earlyKey = isKey
		release, ok := s.largeBodies.Acquire(caller)
		if !ok {
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "large_body_busy", "message": "Large request body admission is busy; retry the request"})
		}
		defer release()
	}
	clearDeadline := func() {}
	if !largeBody {
		clearDeadline = s.setBodyReadDeadline(c)
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, limit+1))
	if err != nil {
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return c.JSON(http.StatusRequestTimeout, map[string]string{"code": "request_timeout", "message": "Request body read timed out"})
		}
		return c.JSON(http.StatusBadRequest, map[string]string{"code": "invalid_request", "message": "Request body could not be read"})
	}
	if int64(len(body)) > limit {
		return c.JSON(http.StatusRequestEntityTooLarge, map[string]string{"code": "payload_too_large", "message": "Request body is too large"})
	}
	clearDeadline()
	claims, err := s.claims(organization, cloudassert.KindMachine, request.Method, request.URL.RequestURI(), body)
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Service is temporarily unavailable"})
	}
	verification := "machine"
	if request.Header.Get(echo.HeaderAuthorization) != "" {
		hash, err := keyBearer(c)
		if err != nil {
			if strings.HasSuffix(request.URL.Path, "/mcp") {
				return s.oauthChallenge(c)
			}
			return keyError(c, err)
		}
		var key accessKey
		if strings.HasSuffix(request.URL.Path, "/mcp") {
			key, err = s.ActiveMCPKey(ctx, hash)
			_, token, _ := strings.Cut(request.Header.Get(echo.HeaderAuthorization), " ")
			if entryAuthStatus(err, http.StatusUnauthorized) != http.StatusServiceUnavailable && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession)) && strings.HasPrefix(token, oauth.AccessPrefix) {
				return s.oauthChallenge(c)
			}
		} else {
			key, err = s.ActiveCLIKey(ctx, hash)
		}
		if err != nil && (entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable || !errors.Is(err, sql.ErrNoRows)) {
			return keyError(c, err)
		}
		if err != nil && earlyKey {
			return keyError(c, ErrNoSession)
		}
		if err == nil {
			claims, err = s.keyClaims(ctx, key, organization, request.Method, request.URL.RequestURI(), body)
			if err != nil {
				return keyError(c, err)
			}
			if err := s.recordCredentialUse(ctx, key, organization.ID); err != nil {
				return keyError(c, err)
			}
			verification = "key"
		}
	} else {
		status, verified, err := s.browserClaims(c, organization, &claims)
		verification = verified
		if err != nil {
			defer s.logProxied(c, organization.ID, verification, started)
			if c.Get("readable_url") == true {
				return s.readableSignIn(c, organization, status)
			}
			if status == http.StatusUnauthorized && strings.HasSuffix(request.URL.Path, "/mcp") {
				return s.oauthChallenge(c)
			}
			return s.browserFailure(c, organization.ID, status)
		}
	}
	if diffUploadRequest(request) {
		replacement, status, result, err := s.uploadAttemptDiff(c, organization, claims, body)
		if status != 0 || err != nil {
			if len(result) > 0 {
				return c.Blob(status, echo.MIMEApplicationJSON, result)
			}
			if status == 0 {
				status = http.StatusBadGateway
			}
			return c.JSON(status, map[string]string{"code": "diff_unavailable", "message": "Diff could not be stored"})
		}
		body = replacement
		claims.BodyDigest = cloudassert.BodyDigest(body)
		claims.IssuedAt = s.config.Now()
		claims.ExpiresAt = claims.IssuedAt.Add(assertionLifetime)
	}
	authorized := time.Since(started)
	var responseError string
	defer func() {
		fields := []any{"auth_ms", authorized.Milliseconds()}
		if responseError != "" {
			fields = append(fields, "error", responseError)
		}
		s.logProxied(c, organization.ID, verification, started, fields...)
	}()
	assertion, err := cloudassert.Sign(s.config.SigningKey, claims)
	if err != nil {
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Service is temporarily unavailable"})
	}
	requestID := auth.HostedRequestID(c.Response(), request)
	transport, err := s.config.Transport(organization)
	if err != nil {
		s.config.Logger.WarnContext(ctx, "shared entry tenant transport unavailable", "request_id", requestID, "organization", organization.ID, "error", err)
		if s.draining.Load() || errors.Is(err, net.ErrClosed) {
			c.Response().Header().Set("Retry-After", "1")
			if wantsHTMLNavigation(c) {
				return s.browserUnavailable(c, http.StatusServiceUnavailable)
			}
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"code": "unavailable", "message": "Service is temporarily unavailable"})
		}
		if wantsHTMLNavigation(c) {
			return s.browserUnavailable(c, http.StatusBadGateway)
		}
		return c.JSON(http.StatusBadGateway, map[string]string{"code": "tenant_unavailable", "message": "The organization is temporarily unavailable"})
	}
	static := strings.HasPrefix(request.URL.Path, "/organizations/"+organization.ID+"/static/")
	entryAuthenticated := claims.Kind != cloudassert.KindMachine || largeBody
	var responseReceived bool
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "tenant", "tenant"
			r.Out.URL.Path, r.Out.URL.RawPath, r.Out.URL.RawQuery = request.URL.Path, request.URL.RawPath, request.URL.RawQuery
			for _, header := range strippedRequestHeaders {
				r.Out.Header.Del(header)
			}
			r.Out.Header.Set(cloudassert.Header, assertion)
			r.Out.Header.Set(auth.RequestIDHeader, requestID)
			if claims.Kind == cloudassert.KindKey {
				r.Out.Header.Del(echo.HeaderAuthorization)
			}
			r.Out.Body = io.NopCloser(bytes.NewReader(body))
			r.Out.ContentLength = int64(len(body))
		},
		ModifyResponse: func(response *http.Response) error {
			responseReceived = true
			if response.StatusCode >= http.StatusBadRequest {
				responseError = http.StatusText(response.StatusCode)
			}
			if request.Method == http.MethodPut && request.URL.Path == "/api/v2/organizations/"+organization.ID+"/name" && response.StatusCode == http.StatusOK {
				read := claims
				read.Method, read.Path, read.BodyDigest = http.MethodGet, request.URL.Path, cloudassert.BodyDigest(nil)
				read.ID, err = cloudassert.NewID()
				if err != nil {
					return err
				}
				status, raw, err := s.signedCall(c.Request().Context(), organization, read, nil, "")
				if err != nil {
					return err
				}
				if status != http.StatusOK {
					return fmt.Errorf("read organization name: status %d", status)
				}
				var rename struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(raw, &rename); err != nil {
					return err
				}
				if _, err := s.registry.store.db.ExecOrganizationMutation(c.Request().Context(), organization.ID, "UPDATE platform.organizations SET name=$1, updated_at=$2 WHERE id=$3", strings.TrimSpace(rename.Name), formatTime(s.registry.now()), organization.ID); err != nil {
					return err
				}
			}
			if request.Method != http.MethodGet && request.Method != http.MethodHead && response.StatusCode < http.StatusBadRequest {
				var pending []string
				var pendingErr error
				if len(s.config.GitHubWebhookSecret) != 0 {
					pending, pendingErr = pendingGitHubRepositories(request, body, response)
				}
				refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Request().Context()), githubRouteRefreshTimeout)
				refreshErr := s.refreshGitHubRoutes(refreshCtx, organization, pending...)
				cancel()
				if pendingErr != nil {
					return pendingErr
				}
				if refreshErr != nil {
					return refreshErr
				}
			}
			if err := s.attemptDiffResponse(c, organization, body, response); err != nil {
				return err
			}
			if err := s.attachmentMCPResponse(c, body, response); err != nil {
				return err
			}
			response.Header.Del("Set-Cookie")
			if !static || !tenantCachePolicy(response) {
				response.Header.Set("Cache-Control", "no-store")
			}
			c.Response().Header().Set("Content-Security-Policy", s.archiveContentSecurity(c))
			response.Header.Del("Content-Security-Policy")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !responseReceived && entryAuthenticated && len(s.config.GitHubWebhookSecret) != 0 && mayMutateGitHubRepositories(request, body) {
				s.enqueueGitHubRouteRefresh(organization)
			}
			w.Header().Set("Cache-Control", "no-store")
			s.config.Logger.Warn("shared entry tenant proxy failed", "request_id", requestID, "organization", organization.ID, "error", err)
			if s.draining.Load() || errors.Is(err, net.ErrClosed) {
				w.Header().Set("Retry-After", "1")
				if wantsHTMLNavigation(c) {
					if err := s.browserUnavailable(c, http.StatusServiceUnavailable); err != nil {
						c.Error(err)
					}
					return
				}
				w.Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"unavailable","message":"Service is temporarily unavailable"}`))
				return
			}
			if wantsHTMLNavigation(c) {
				if err := s.browserUnavailable(c, http.StatusBadGateway); err != nil {
					c.Error(err)
				}
				return
			}
			w.Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":"tenant_unavailable","message":"The organization is temporarily unavailable"}`))
		},
	}
	if static {
		c.Response().Header().Del("Cache-Control")
	}
	proxy.ServeHTTP(c.Response(), request)
	return nil
}

func (s *Service) acceptInvitation(ctx context.Context, organization Organization, subject, email, providerSession, token string) error {
	status, err := s.serviceRequest(ctx, organization, "/internal/v1/invitations/accept", map[string]string{"token": token}, func(claims *cloudassert.Claims) {
		claims.Subject, claims.Email, claims.ProviderSession = subject, email, providerSession
	})
	if err != nil || status != http.StatusNoContent {
		return errors.Join(errors.New("tenant rejected the invitation"), err)
	}
	return nil
}

func (s *Service) revokeAtTenants(parent context.Context, items []authorization) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	byOrganization := make(map[string][]string)
	for _, item := range items {
		byOrganization[item.Organization] = append(byOrganization[item.Organization], item.Binding)
	}
	for id, bindings := range byOrganization {
		organization, err := s.registry.Organization(ctx, id)
		if err != nil {
			continue
		}
		status, err := s.serviceRequest(ctx, organization, "/internal/v1/sessions/revoke", map[string][]string{"bindings": bindings}, nil)
		if err != nil || status != http.StatusNoContent {
			s.config.Logger.Warn("shared entry could not confirm tenant session revocation", "organization", id)
		}
	}
}

func (s *Service) acceptInvitationID(ctx context.Context, organization Organization, subject, email, providerSession, id string) error {
	status, err := s.serviceRequest(ctx, organization, "/internal/v1/invitations/accept", map[string]string{"invitation_id": id}, func(claims *cloudassert.Claims) {
		claims.Subject, claims.Email, claims.ProviderSession = subject, email, providerSession
	})
	if err != nil || status != http.StatusNoContent {
		return errors.Join(errors.New("tenant rejected the invitation"), err)
	}
	return nil
}

// tenantCachePolicy reports whether a tenant answered a request for its
// embedded static tree with a cache policy of its own, which the entry keeps:
// those files are the same build artifacts for every reader and carry no
// tenant data.
func tenantCachePolicy(response *http.Response) bool {
	switch response.StatusCode {
	case http.StatusOK, http.StatusNotModified, http.StatusPartialContent:
		return response.Header.Get("Cache-Control") != ""
	}
	return false
}
