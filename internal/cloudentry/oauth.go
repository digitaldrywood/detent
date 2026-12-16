package cloudentry

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
	"github.com/digitaldrywood/detent/internal/httpratelimit"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/web/templates"
)

func (s *Service) registerOAuth() {
	limiter := httpratelimit.New(120, 30)
	deviceAuthorizeIPLimiter := httpratelimit.New(deviceAuthorizeIPRatePerMinute, deviceAuthorizeIPBurst)
	s.deviceAuthorizeLimiter = httpratelimit.New(deviceAuthorizeRatePerMinute, deviceAuthorizeBurst)
	clientIP := echo.ExtractIPFromXFFHeader(echo.TrustLoopback(true), echo.TrustPrivateNet(false), echo.TrustLinkLocal(false))
	throttleWith := func(limit *httpratelimit.Limiter) echo.MiddlewareFunc {
		return func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error {
				allowed, remaining := limit.Allow(clientIP(c.Request()), s.config.Now())
				c.Response().Header().Set("X-RateLimit-Limit", strconv.Itoa(limit.Limit()))
				c.Response().Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
				if !allowed {
					c.Response().Header().Set("Retry-After", "60")
					return oauthError(c, http.StatusTooManyRequests, "rate_limited")
				}
				return next(c)
			}
		}
	}
	throttle := throttleWith(limiter)
	deviceIPThrottle := throttleWith(deviceAuthorizeIPLimiter)
	s.echo.GET("/.well-known/oauth-protected-resource", s.oauthResourceMetadata)
	s.echo.GET("/.well-known/oauth-protected-resource/mcp", s.oauthResourceMetadata)
	s.echo.GET("/.well-known/oauth-authorization-server", s.oauthServerMetadata)
	s.echo.POST("/oauth/register", s.oauthRegister, throttle)
	s.echo.GET("/oauth/authorize", s.oauthAuthorize, throttle)
	s.echo.GET("/oauth/consent/:request", s.oauthConsent)
	s.echo.POST("/oauth/consent/:request", s.oauthApprove)
	s.echo.POST("/oauth/token", s.oauthToken)
	s.echo.POST("/oauth/device_authorization", s.oauthDeviceAuthorize, deviceIPThrottle)
	s.echo.GET(devicePath, s.oauthDevicePage)
	s.deviceCodeLimiter = httpratelimit.New(2, 5)
	s.echo.POST(devicePath, s.oauthDeviceCodeEntry)
	s.echo.POST(devicePath+"/confirm/:request", s.oauthDeviceConfirm)
	s.echo.GET(devicePath+"/consent/:request", s.oauthDeviceConsent)
	s.echo.POST(devicePath+"/consent/:request", s.oauthDeviceApprove)
	s.echo.GET("/api/cloud/account/oauth-grants", s.oauthGrantsJSON)
	s.echo.DELETE("/api/cloud/account/oauth-grants/:grant", s.oauthRevokeJSON)
}

func (s *Service) oauthResourceMetadata(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]any{"resource": s.config.PublicURL + "/mcp", "authorization_servers": []string{s.config.PublicURL}, "scopes_supported": []string{oauth.Scope}, "bearer_methods_supported": []string{"header"}})
}

func isLoopbackOAuthRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (s *Service) validOAuthResource(resource string) bool {
	return resource == s.config.PublicURL+"/mcp" || resource == s.config.PublicURL+"/cli"
}

func (s *Service) oauthScopeForResource(resource string) string {
	if resource == s.config.PublicURL+"/cli" {
		return oauth.ScopeCLI
	}
	return oauth.Scope
}

func (s *Service) validOAuthScope(resource, scope string) bool {
	return scope == "" || scope == s.oauthScopeForResource(resource)
}

func (s *Service) oauthServerMetadata(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]any{
		"issuer": s.config.PublicURL, "authorization_endpoint": s.config.PublicURL + "/oauth/authorize", "token_endpoint": s.config.PublicURL + "/oauth/token", "registration_endpoint": s.config.PublicURL + "/oauth/register",
		"device_authorization_endpoint": s.config.PublicURL + "/oauth/device_authorization",
		"response_types_supported":      []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token", oauth.DeviceGrantType}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"}, "scopes_supported": []string{oauth.Scope, oauth.ScopeCLI}, "authorization_response_iss_parameter_supported": true,
	})
}

func oauthError(c echo.Context, status int, code string) error {
	return c.JSON(status, map[string]string{"error": code})
}

func oauthAuthorityError(c echo.Context, err error, status int, code string) error {
	if entryAuthStatus(oauthCredentialError(err), status) == http.StatusServiceUnavailable {
		return oauthError(c, http.StatusServiceUnavailable, "server_error")
	}
	return oauthError(c, status, code)
}

func (s *Service) oauthChallenge(c echo.Context) error {
	c.Response().Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.config.PublicURL+`/.well-known/oauth-protected-resource", scope="`+oauth.Scope+`"`)
	return oauthError(c, http.StatusUnauthorized, "invalid_token")
}

func (s *Service) sealOAuth(purpose string, value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sealed, err := s.auth.sealToken(purpose, s.config.PublicURL+":"+purpose, string(raw))
	if err != nil {
		return "", err
	}
	return strings.NewReplacer("+", "-", "/", "_").Replace(sealed), nil
}

func (s *Service) openOAuth(purpose, value string, target any) error {
	if value == "" || len(value) > 3800 {
		return ErrNoSession
	}
	sealed := value
	if !strings.HasPrefix(value, "hk1.") {
		sealed = strings.NewReplacer("-", "+", "_", "/").Replace(value)
	}
	raw, err := s.auth.openToken(purpose, s.config.PublicURL+":"+purpose, sealed)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), target); err != nil {
		return ErrNoSession
	}
	return nil
}

func validOAuthRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Host == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
}

func (s *Service) oauthRegister(c echo.Context) error {
	clearDeadline := s.setBodyReadDeadline(c)
	var client oauth.Client
	decoder := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 64<<10))
	if err := decoder.Decode(&client); err != nil {
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return oauthError(c, http.StatusRequestTimeout, "request_timeout")
		}
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return oauthError(c, http.StatusRequestTimeout, "request_timeout")
		}
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	clearDeadline()
	if client.Name == "" {
		client.Name = "MCP assistant"
	}
	if len(client.Name) > 128 || len(client.RedirectURIs) == 0 || len(client.RedirectURIs) > 20 {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	for _, uri := range client.RedirectURIs {
		if !validOAuthRedirect(uri) {
			return oauthError(c, http.StatusBadRequest, "invalid_redirect_uri")
		}
	}
	if client.RunnerName != "" {
		name, ok := runnerauth.NormalizeDisplayName(client.RunnerName)
		if !ok {
			return oauthError(c, 400, "invalid_client_metadata")
		}
		client.RunnerName = name
	}
	if client.AuthMethod == "" {
		client.AuthMethod = "none"
	}
	if !slices.Contains([]string{"none", "client_secret_post", "client_secret_basic"}, client.AuthMethod) {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	for _, grant := range client.GrantTypes {
		if grant != "authorization_code" && grant != "refresh_token" && (grant != oauth.DeviceGrantType || client.AuthMethod != "none") {
			return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
		}
	}
	if len(client.ResponseTypes) > 0 && (len(client.ResponseTypes) != 1 || client.ResponseTypes[0] != "code") {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	var err error
	client.Secret = ""
	client.SecretExpiresAt = nil
	if client.AuthMethod != "none" {
		client.SecretExpiresAt = new(int64)
		client.Secret, err = s.config.GenerateToken()
		if err != nil {
			return oauthError(c, 503, "server_error")
		}
	}
	registration := oauth.Registration{Name: client.Name, RunnerName: client.RunnerName, RedirectURIs: client.RedirectURIs, AuthMethod: client.AuthMethod, SecretHash: apikey.HashToken(client.Secret)}
	if registration.RunnerName != "" {
		registration.Name = ""
	}
	sealed, err := s.sealOAuth("oauth-client", registration)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	client.ID = "oauth_client_" + sealed
	if len(client.ID) > 2048 {
		return oauthError(c, 400, "invalid_client_metadata")
	}
	grantTypes := []string{"authorization_code", "refresh_token"}
	if slices.Contains(client.GrantTypes, oauth.DeviceGrantType) {
		grantTypes = append(grantTypes, oauth.DeviceGrantType)
	}
	client.GrantTypes = grantTypes
	client.ResponseTypes = []string{"code"}
	return c.JSON(http.StatusCreated, client)
}

func (s *Service) oauthAuthorize(c echo.Context) error {
	q := c.QueryParams()
	for _, key := range []string{"client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "scope", "runner_scope", oauth.RunnerNameEditParameter, oauth.RunnerIsolationTierParameter, oauth.RunnerIsolationNoteParameter} {
		if len(q[key]) > 1 {
			return oauthError(c, 400, "invalid_request")
		}
	}
	registration, err := s.oauthRegistration(c.Request().Context(), q.Get("client_id"))
	if err != nil {
		return oauthAuthorityError(c, err, 400, "unauthorized_client")
	}
	if !slices.Contains(registration.RedirectURIs, q.Get("redirect_uri")) {
		return oauthError(c, 400, "invalid_request")
	}
	if q.Get("response_type") != "code" || !s.validOAuthResource(q.Get("resource")) || q.Get("code_challenge_method") != "S256" || len(q.Get("state")) > 2048 {
		return oauthError(c, 400, "invalid_request")
	}
	if q.Get("resource") == s.config.PublicURL+"/cli" && (registration.AuthMethod != "none" || !isLoopbackOAuthRedirect(q.Get("redirect_uri"))) {
		return oauthError(c, 400, "invalid_request")
	}
	challenge, err := base64.RawURLEncoding.DecodeString(q.Get("code_challenge"))
	if err != nil || len(challenge) != sha256.Size || len(q.Get("code_challenge")) != 43 {
		return oauthError(c, 400, "invalid_request")
	}
	if !s.validOAuthScope(q.Get("resource"), q.Get("scope")) {
		return oauthError(c, 400, "invalid_scope")
	}
	id, err := s.config.GenerateToken()
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	expires := s.config.Now().Add(10 * time.Minute)
	runnerChoice := q.Get("resource") == s.config.PublicURL+"/cli" && q.Get("runner_scope") == "choose"
	runnerIsolationTier := q.Get(oauth.RunnerIsolationTierParameter)
	if runnerIsolationTier != "" && (!runnerChoice || !validOAuthRunnerIsolationTier(runnerIsolationTier)) {
		return oauthError(c, 400, "invalid_request")
	}
	runnerIsolationNote := q.Get(oauth.RunnerIsolationNoteParameter)
	if runnerIsolationNote != "" && (!runnerChoice || !validOAuthRunnerIsolationNote(runnerIsolationNote)) {
		return oauthError(c, 400, "invalid_request")
	}
	request := oauthRequest{ID: id, Client: q.Get("client_id"), Redirect: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"),
		Resource: q.Get("resource"), ExpiresAt: expires, RunnerChoice: runnerChoice, RunnerNameEdit: runnerChoice && q.Get(oauth.RunnerNameEditParameter) == "true",
		RunnerIsolationTier: runnerIsolationTier, RunnerIsolationNote: runnerIsolationNote}
	browser, err := s.sealOAuth("oauth-consent", request)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	if len(browser) > 3800 {
		return oauthError(c, 400, "invalid_request")
	}
	s.setCookie(c, "oauth", browser, expires)
	return c.Redirect(http.StatusSeeOther, "/oauth/consent/"+id)
}

type oauthRequest struct {
	ID                  string             `json:"i"`
	Client              string             `json:"c"`
	Redirect            string             `json:"r"`
	State               string             `json:"s"`
	Challenge           string             `json:"p"`
	Resource            string             `json:"u"`
	ExpiresAt           time.Time          `json:"e"`
	RunnerChoice        bool               `json:"n,omitempty"`
	RunnerNameEdit      bool               `json:"m,omitempty"`
	RunnerIsolationTier string             `json:"t,omitempty"`
	RunnerIsolationNote string             `json:"o,omitempty"`
	Registration        oauth.Registration `json:"-"`
	DeviceHash          string             `json:"-"`
}

func validOAuthRunnerIsolationTier(value string) bool {
	return value == isolation.Sandbox || value == isolation.NativeTrusted
}

func validOAuthRunnerIsolationNote(value string) bool {
	switch value {
	case "", oauth.RunnerIsolationNotePlatform, oauth.RunnerIsolationNoteAntigravity, oauth.RunnerIsolationNoteOpenCode, oauth.RunnerIsolationNoteBackend:
		return true
	default:
		return false
	}
}

func oauthRunnerIsolationNoteCopy(code string) string {
	switch code {
	case oauth.RunnerIsolationNotePlatform:
		return "Sandbox is unavailable on this computer's platform. Full access (native-trusted) is required."
	case oauth.RunnerIsolationNoteAntigravity:
		return "Antigravity (agy) was detected on this computer and requires Full access (native-trusted)."
	case oauth.RunnerIsolationNoteOpenCode:
		return "OpenCode was detected on this computer and requires Full access (native-trusted)."
	case oauth.RunnerIsolationNoteBackend:
		return "A detected or configured backend on this computer requires Full access (native-trusted)."
	default:
		return ""
	}
}

func (s *Service) oauthBrowserRequest(c echo.Context) (oauthRequest, error) {
	var r oauthRequest
	cookie, err := c.Cookie(s.cookieName("oauth"))
	if err != nil {
		return r, ErrNoSession
	}
	if err := s.openOAuth("oauth-consent", cookie.Value, &r); err != nil {
		return oauthRequest{}, err
	}
	if r.ID != c.Param("request") {
		return oauthRequest{}, ErrNoSession
	}
	if !r.ExpiresAt.After(s.config.Now()) {
		return r, ErrNoSession
	}
	r.Registration, err = s.oauthRegistration(c.Request().Context(), r.Client)
	if err != nil {
		return r, err
	}
	var approved bool
	err = s.auth.store.reader.QueryRowContext(c.Request().Context(), "SELECT EXISTS(SELECT 1 FROM platform.oauth_requests WHERE id=$1)", r.ID).Scan(&approved)
	if err != nil {
		return r, err
	}
	if approved {
		return r, ErrNoSession
	}
	return r, nil
}

func (s *Service) oauthInvalidConsent(c echo.Context, resource string, err error) error {
	status := entryAuthStatus(oauthCredentialError(err), http.StatusBadRequest)
	if status == http.StatusServiceUnavailable {
		return s.oauthConsentError(c, status)
	}
	retry := "Start the connection again from where you began."
	if resource == s.config.PublicURL+"/cli" {
		retry = "Run detent connect again for a fresh link."
	}
	return s.render(c, status, templates.HostedPageData{
		Mode:  "oauth-error",
		Title: "This approval link is no longer valid",
		Error: "It expired, was already used, or a newer sign-in replaced it. " + retry,
	})
}

func (s *Service) oauthConsentError(c echo.Context, status int) error {
	title := "This approval could not be completed"
	if status == http.StatusServiceUnavailable {
		title = "Please try again shortly"
	}
	return s.render(c, status, templates.HostedPageData{Mode: "oauth-error", Title: title})
}

func (r oauthRequest) consentPath() string {
	if r.DeviceHash != "" {
		return devicePath + "/consent/" + r.ID
	}
	return "/oauth/consent/" + r.ID
}

func (s *Service) oauthConsent(c echo.Context) error {
	r, err := s.oauthBrowserRequest(c)
	if err != nil {
		return s.oauthInvalidConsent(c, r.Resource, err)
	}
	session, err := s.accountKeySession(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return s.oauthConsentError(c, http.StatusServiceUnavailable)
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+url.Values{"return": {"/oauth/consent/" + r.ID}}.Encode())
	}
	return s.renderOAuthConsent(c, r, session, nil)
}

func (s *Service) oauthRunnerPrefill(r oauthRequest) string {
	if r.Registration.RunnerName != "" {
		return r.Registration.RunnerName
	}
	sealed, _ := strings.CutPrefix(r.Client, "oauth_client_")
	var registration oauth.Registration
	if s.openOAuth("oauth-client", sealed, &registration) == nil && registration.RunnerName != "" {
		return registration.RunnerName
	}
	name, wrapped := strings.CutPrefix(r.Registration.Name, "Detent CLI (")
	if wrapped {
		return strings.TrimSuffix(name, ")")
	}
	return r.Registration.Name
}

type oauthConsentRetry struct {
	organization  string
	name          *string
	scope         string
	projects      []string
	isolationTier string
	projectError  bool
}

func (s *Service) renderOAuthConsent(c echo.Context, r oauthRequest, session accountSession, retry *oauthConsentRetry) error {
	ctx := c.Request().Context()
	choices, err := s.organizationChoices(ctx, session)
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	title := "Connect assistant"
	cli := r.Resource == s.config.PublicURL+"/cli"
	if cli {
		title = "Connect local CLI"
	}
	data := templates.HostedPageData{Mode: "oauth", Title: title, Email: session.Email, CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), OAuthClient: r.Registration.Name, OAuthConsentPath: r.consentPath(), OAuthRedirect: r.Redirect, OAuthCLI: cli, OAuthRunner: r.RunnerChoice}
	if r.RunnerChoice {
		data.OAuthRunnerName = s.oauthRunnerPrefill(r)
		data.OAuthRunnerNameEdit = r.RunnerNameEdit
		data.OAuthRunnerNameLimit = runnerauth.MaxDisplayNameBytes
		data.OAuthRunnerIsolationTier = r.RunnerIsolationTier
		data.OAuthRunnerIsolationNote = oauthRunnerIsolationNoteCopy(r.RunnerIsolationNote)
	}
	status := http.StatusOK
	selected := c.QueryParam("organization")
	if retry == nil && c.QueryParam("error") == "projects" {
		retry = &oauthConsentRetry{organization: selected, projectError: true}
	}
	var retryProjects []string
	var projectError bool
	if retry != nil {
		status = http.StatusBadRequest
		selected = retry.organization
		if retry.name != nil {
			data.OAuthRunnerName = *retry.name
		}
		data.OAuthRunnerScope = retry.scope
		projectError = retry.projectError
		if len(retry.projects) > oauthRunnerProjectLimit {
			projectError = true
		} else {
			retryProjects = retry.projects
		}
		if validOAuthRunnerIsolationTier(retry.isolationTier) {
			data.OAuthRunnerIsolationTier = retry.isolationTier
		}
		if !projectError {
			data.OAuthRunnerNameError = "Enter a name of 1 to 200 bytes without control characters."
		}
	}
	if len(choices) == 1 && retry == nil {
		selected = choices[0].ID
	}
	for _, choice := range choices {
		data.Organizations = append(data.Organizations, templates.HostedOrganizationChoice{ID: choice.ID, Name: choice.Name})
		if r.RunnerChoice && choice.ID == selected {
			data.OrganizationID, data.OrganizationName = choice.ID, choice.Name
		}
	}
	if data.OrganizationID != "" {
		data.Projects, err = s.oauthRunnerProjects(ctx, session, data.OrganizationID)
		if err != nil {
			return s.oauthConsentError(c, http.StatusServiceUnavailable)
		}
	}
	if retry != nil {
		if len(retryProjects) > 0 {
			selectedProjects := make(map[string]bool, len(retryProjects))
			for _, id := range retryProjects {
				selectedProjects[id] = true
			}
			data.OAuthRunnerProjects = selectedProjects
			if !projectError {
				visible := make(map[string]struct{}, len(data.Projects))
				for _, project := range data.Projects {
					visible[project.ID] = struct{}{}
				}
				for id := range selectedProjects {
					if _, ok := visible[id]; !ok {
						projectError = true
						break
					}
				}
			}
		}
		data.OAuthScopeRetry = projectError
		if data.OAuthScopeRetry {
			data.Error = "Choose project access again. Select all projects with none checked, or select and check 1 to 100 projects."
		}
	}
	if redirectOrigin, ok := oauthRedirectOrigin(r.Redirect); ok {
		c.Response().Header().Set("Content-Security-Policy", contentSecurity+" "+redirectOrigin)
	}
	return s.render(c, status, data)
}

const oauthRunnerProjectLimit = 100

func (s *Service) oauthRunnerProjects(ctx context.Context, session accountSession, organization string) ([]templates.HostedProjectChoice, error) {
	org, err := s.readyOrganization(ctx, organization)
	if err != nil {
		return nil, err
	}
	reach, err := s.ownerKeyReach(ctx, session.Subject, session.Email, org)
	if err != nil {
		return nil, err
	}
	projects := make([]templates.HostedProjectChoice, 0, len(reach.Projects))
	for _, project := range reach.Projects {
		projects = append(projects, templates.HostedProjectChoice{ID: project.ID, Name: project.Name})
	}
	return projects, nil
}

func oauthRunnerProjectsForScope(scope string, requested []string, projects []keyProject) ([]string, bool) {
	if scope == "organization" {
		return []string{}, len(requested) == 0
	}
	if len(requested) == 0 || len(requested) > oauthRunnerProjectLimit {
		return nil, false
	}
	selected := slices.Clone(requested)
	slices.Sort(selected)
	if len(slices.Compact(slices.Clone(selected))) != len(selected) {
		return nil, false
	}
	for _, id := range selected {
		if !slices.ContainsFunc(projects, func(project keyProject) bool { return project.ID == id }) {
			return nil, false
		}
	}
	return selected, true
}

func oauthRedirectOrigin(raw string) (string, bool) {
	if !validOAuthRedirect(raw) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || strings.ContainsAny(u.Host, " \t\r\n;,") {
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

func (s *Service) oauthApprove(c echo.Context) error {
	session, err := s.accountKeySession(c)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	if !s.csrfValid(c, session, "") {
		return s.oauthConsentError(c, http.StatusForbidden)
	}
	if err := parseForm(c); err != nil {
		if isRequestBodyTooLarge(err) {
			return s.oauthConsentError(c, http.StatusRequestEntityTooLarge)
		}
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	r, err := s.oauthBrowserRequest(c)
	if err != nil {
		return s.oauthInvalidConsent(c, r.Resource, err)
	}
	if c.FormValue("decision") == "deny" {
		return s.oauthLoopbackDecision(c, r, "error", "access_denied", "", "", "")
	}
	return s.approveOAuthConsent(c, r, session)
}

func (s *Service) oauthLoopbackDecision(c echo.Context, r oauthRequest, key, value, runnerScope, runnerName, runnerIsolationTier string) error {
	redirect, err := url.Parse(r.Redirect)
	if err != nil {
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	query := redirect.Query()
	query.Set("state", r.State)
	query.Set("iss", s.config.PublicURL)
	query.Set(key, value)
	if runnerScope != "" {
		query.Set("runner_scope", runnerScope)
	}
	if r.RunnerChoice {
		query.Del("runner_name")
		if runnerName != "" {
			query.Set("runner_name", runnerName)
		}
		query.Del(oauth.RunnerIsolationTierParameter)
		if runnerIsolationTier != "" {
			query.Set(oauth.RunnerIsolationTierParameter, runnerIsolationTier)
		}
	}
	redirect.RawQuery = query.Encode()
	s.setCookie(c, "oauth", "", time.Unix(1, 0))
	return c.Redirect(http.StatusSeeOther, redirect.String())
}

func (s *Service) approveOAuthConsent(c echo.Context, r oauthRequest, session accountSession) (resultErr error) {
	if c.FormValue("decision") != "allow" {
		return s.oauthConsentError(c, http.StatusBadRequest)
	}
	org, err := s.readyOrganizationFresh(c.Request().Context(), c.FormValue("organization"))
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	reach, err := s.ownerKeyReach(c.Request().Context(), session.Subject, session.Email, org)
	if err != nil {
		return s.oauthConsentError(c, entryAuthStatus(oauthCredentialError(err), http.StatusForbidden))
	}
	policy, err := s.personalKeyPolicy(c.Request().Context(), org.ID)
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	if policy != "allowed" {
		return s.oauthConsentError(c, http.StatusForbidden)
	}
	runnerScope, runnerProjects, runnerIsolationTier := "", []string{}, ""
	var runnerName sql.NullString
	if r.RunnerChoice {
		if _, err := c.FormParams(); err != nil {
			return s.oauthConsentError(c, http.StatusBadRequest)
		}
		form := c.Request().PostForm
		scope := form.Get("runner_scope")
		if len(form["runner_scope"]) != 1 || scope != "projects" && scope != "organization" {
			return s.oauthConsentError(c, http.StatusBadRequest)
		}
		if form.Has(oauth.RunnerIsolationTierParameter) {
			tier := form.Get(oauth.RunnerIsolationTierParameter)
			if len(form[oauth.RunnerIsolationTierParameter]) != 1 || !validOAuthRunnerIsolationTier(tier) {
				return s.oauthConsentError(c, http.StatusBadRequest)
			}
			runnerIsolationTier = tier
		} else if r.RunnerIsolationTier != "" {
			return s.oauthConsentError(c, http.StatusBadRequest)
		}
		retryProjects := form["project"]
		if len(retryProjects) > oauthRunnerProjectLimit {
			retryProjects = nil
		}
		retry := oauthConsentRetry{organization: org.ID, scope: scope, projects: retryProjects, isolationTier: runnerIsolationTier}
		if r.RunnerNameEdit && form.Has("runner_name") {
			raw := form.Get("runner_name")
			name, valid := runnerauth.NormalizeDisplayName(raw)
			if len(raw) > runnerauth.MaxDisplayNameBytes {
				raw = ""
			}
			retry.name = &raw
			runnerName = sql.NullString{String: name, Valid: valid && len(form["runner_name"]) == 1}
		}
		projects, valid := oauthRunnerProjectsForScope(scope, form["project"], reach.Projects)
		if !valid {
			retry.projectError = true
			return s.renderOAuthConsent(c, r, session, &retry)
		}
		if retry.name != nil && !runnerName.Valid {
			return s.renderOAuthConsent(c, r, session, &retry)
		}
		runnerScope, runnerProjects = scope, projects
	}
	permission := apikey.ScopeWrite
	switch reach.Role {
	case "viewer":
		permission = apikey.ScopeRead
	case "owner", "admin":
		permission = apikey.ScopeAdmin
	}
	id, err := s.config.GenerateToken()
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	id = "oauth_grant_" + id
	var code string
	if r.DeviceHash == "" {
		code, err = s.config.GenerateToken()
		if err != nil {
			return s.oauthConsentError(c, http.StatusServiceUnavailable)
		}
	}
	ctx := c.Request().Context()
	tx, err := s.auth.store.db.BeginTx(ctx, nil)
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	defer tx.cleanup(ctx, &resultErr)
	_, err = tx.ExecContext(ctx, "INSERT INTO platform.oauth_clients(id,name,auth_method,secret_hash,created_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT(id) DO NOTHING", r.Client, r.Registration.Name, r.Registration.AuthMethod, r.Registration.SecretHash, formatTime(s.config.Now()))
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	if err := insertOAuthRedirectURIs(ctx, tx, r.Client, r.Registration.RedirectURIs); err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO platform.oauth_grants(id,client_id,owner_subject,owner_email,organization_id,permission,resource,created_at,runner_scope,runner_project_ids,runner_name,runner_isolation_tier) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, id, r.Client, session.Subject, session.Email, org.ID, permission, r.Resource, formatTime(s.config.Now()), runnerScope, runnerProjects, runnerName, runnerIsolationTier)
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	now := s.config.Now()
	var result entryResult
	if r.DeviceHash != "" {
		result, err = tx.ExecContext(ctx, `UPDATE platform.oauth_device_requests
			SET organization_id=$1,grant_id=$2
			WHERE device_hash=$3 AND client_id=$4 AND grant_id IS NULL AND NOT denied AND expires_at>$5`,
			org.ID, id, r.DeviceHash, r.Client, now)
	} else {
		result, err = tx.ExecContext(ctx, `INSERT INTO platform.oauth_requests(id,client_id,redirect_uri,challenge,resource,code_hash,code_expires_at,grant_id,organization_id) SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 WHERE $10::timestamptz>$11::timestamptz ON CONFLICT(id) DO NOTHING`, r.ID, r.Client, r.Redirect, r.Challenge, r.Resource, apikey.HashToken(code), formatTime(now.Add(5*time.Minute)), id, org.ID, formatTime(r.ExpiresAt), formatTime(now))
	}
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	if count != 1 {
		if r.DeviceHash != "" {
			return s.renderOAuthDeviceEntry(c, http.StatusBadRequest, session, "", invalidDeviceCode)
		}
		return s.oauthInvalidConsent(c, r.Resource, nil)
	}
	if err := tx.Commit(ctx); err != nil {
		return s.oauthConsentError(c, http.StatusServiceUnavailable)
	}
	if r.DeviceHash != "" {
		return s.renderOAuthDeviceResult(c, session, "This computer is approved. Return to your terminal.")
	}
	return s.oauthLoopbackDecision(c, r, "code", code, runnerScope, runnerName.String, runnerIsolationTier)
}

func oauthPKCE(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func validOAuthVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-._~", r) {
			return false
		}
	}
	return true
}

func (s *Service) oauthClientAuthentication(c echo.Context, form url.Values) (string, error) {
	id, secret := form.Get("client_id"), form.Get("client_secret")
	method := "none"
	if secret != "" {
		method = "client_secret_post"
	}
	if c.Request().Header.Get("Authorization") != "" {
		user, password, ok := c.Request().BasicAuth()
		if !ok || secret != "" {
			return "", ErrNoSession
		}
		var err error
		user, err = url.QueryUnescape(user)
		if err != nil {
			return "", ErrNoSession
		}
		password, err = url.QueryUnescape(password)
		if err != nil {
			return "", ErrNoSession
		}
		if id != "" && id != user {
			return "", ErrNoSession
		}
		id, secret, method = user, password, "client_secret_basic"
	}
	registration, err := s.oauthRegistration(c.Request().Context(), id)
	if err != nil {
		return "", err
	}
	if registration.AuthMethod != method || method != "none" && subtle.ConstantTimeCompare([]byte(registration.SecretHash), []byte(apikey.HashToken(secret))) != 1 {
		return "", ErrNoSession
	}
	return id, nil
}

func (s *Service) oauthEndpointForm(c echo.Context) (url.Values, int) {
	media, _, err := mime.ParseMediaType(c.Request().Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" {
		return nil, http.StatusBadRequest
	}
	clearDeadline := s.setBodyReadDeadline(c)
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16*1024)
	if err := c.Request().ParseForm(); err != nil {
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return nil, http.StatusRequestTimeout
		}
		return nil, http.StatusBadRequest
	}
	clearDeadline()
	form := c.Request().PostForm
	for _, values := range form {
		if len(values) != 1 {
			return nil, http.StatusBadRequest
		}
	}
	return form, 0
}

func (s *Service) oauthToken(c echo.Context) error {
	oauthNoStore(c)
	form, status := s.oauthEndpointForm(c)
	if status != 0 {
		code := "invalid_request"
		if status == http.StatusRequestTimeout {
			code = "request_timeout"
		}
		return oauthError(c, status, code)
	}
	if form.Get("grant_type") == oauth.DeviceGrantType {
		return s.oauthDeviceToken(c, form)
	}
	client, err := s.oauthClientAuthentication(c, form)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return oauthError(c, 503, "server_error")
		}
		c.Response().Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		return oauthError(c, 401, "invalid_client")
	}
	if !s.validOAuthResource(form.Get("resource")) {
		return oauthError(c, 400, "invalid_target")
	}
	if !s.validOAuthScope(form.Get("resource"), form.Get("scope")) {
		return oauthError(c, 400, "invalid_scope")
	}
	if form.Get("grant_type") != "authorization_code" && form.Get("grant_type") != "refresh_token" {
		return oauthError(c, 400, "unsupported_grant_type")
	}
	response, err := s.exchangeOAuthToken(c.Request().Context(), client, form)
	if err != nil {
		if !errors.Is(err, tenantauth.ErrUnavailable) && (errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNoSession)) {
			return oauthError(c, 400, "invalid_grant")
		}
		return oauthError(c, 503, "server_error")
	}
	return c.JSON(http.StatusOK, response)
}
