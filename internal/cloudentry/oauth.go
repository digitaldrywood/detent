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
	"github.com/digitaldrywood/detent/internal/tenantauth"
	"github.com/digitaldrywood/detent/internal/web/templates"
)

func (s *Service) registerOAuth() {
	limiter := httpratelimit.New(120, 30)
	clientIP := echo.ExtractIPFromXFFHeader(echo.TrustLoopback(true), echo.TrustPrivateNet(false), echo.TrustLinkLocal(false))
	throttle := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			allowed, remaining := limiter.Allow(clientIP(c.Request()), s.config.Now())
			c.Response().Header().Set("X-RateLimit-Limit", strconv.Itoa(limiter.Limit()))
			c.Response().Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			if !allowed {
				c.Response().Header().Set("Retry-After", "60")
				return oauthError(c, http.StatusTooManyRequests, "rate_limited")
			}
			return next(c)
		}
	}
	s.echo.GET("/.well-known/oauth-protected-resource", s.oauthResourceMetadata)
	s.echo.GET("/.well-known/oauth-protected-resource/mcp", s.oauthResourceMetadata)
	s.echo.GET("/.well-known/oauth-authorization-server", s.oauthServerMetadata)
	s.echo.POST("/oauth/register", s.oauthRegister, throttle)
	s.echo.GET("/oauth/authorize", s.oauthAuthorize, throttle)
	s.echo.GET("/oauth/consent/:request", s.oauthConsent)
	s.echo.POST("/oauth/consent/:request", s.oauthApprove)
	s.echo.POST("/oauth/token", s.oauthToken)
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
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"}, "scopes_supported": []string{oauth.Scope, oauth.ScopeCLI}, "authorization_response_iss_parameter_supported": true,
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
	var client oauth.Client
	decoder := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 64<<10))
	if err := decoder.Decode(&client); err != nil {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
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
	if client.AuthMethod == "" {
		client.AuthMethod = "none"
	}
	if !slices.Contains([]string{"none", "client_secret_post", "client_secret_basic"}, client.AuthMethod) {
		return oauthError(c, http.StatusBadRequest, "invalid_client_metadata")
	}
	for _, grant := range client.GrantTypes {
		if grant != "authorization_code" && grant != "refresh_token" {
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
	sealed, err := s.sealOAuth("oauth-client", oauth.Registration{Name: client.Name, RedirectURIs: client.RedirectURIs, AuthMethod: client.AuthMethod, SecretHash: apikey.HashToken(client.Secret)})
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	client.ID = "oauth_client_" + sealed
	if len(client.ID) > 2048 {
		return oauthError(c, 400, "invalid_client_metadata")
	}
	client.GrantTypes = []string{"authorization_code", "refresh_token"}
	client.ResponseTypes = []string{"code"}
	return c.JSON(http.StatusCreated, client)
}

func (s *Service) oauthAuthorize(c echo.Context) error {
	q := c.QueryParams()
	for _, key := range []string{"client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "resource", "scope", "runner_scope"} {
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
	request := oauthRequest{ID: id, Client: q.Get("client_id"), Redirect: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"), Resource: q.Get("resource"), ExpiresAt: expires, RunnerChoice: q.Get("resource") == s.config.PublicURL+"/cli" && q.Get("runner_scope") == "choose"}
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
	ID           string             `json:"i"`
	Client       string             `json:"c"`
	Redirect     string             `json:"r"`
	State        string             `json:"s"`
	Challenge    string             `json:"p"`
	Resource     string             `json:"u"`
	ExpiresAt    time.Time          `json:"e"`
	RunnerChoice bool               `json:"n,omitempty"`
	Registration oauth.Registration `json:"-"`
}

func (s *Service) oauthBrowserRequest(c echo.Context) (oauthRequest, error) {
	var r oauthRequest
	cookie, err := c.Cookie(s.cookieName("oauth"))
	if err != nil {
		return r, ErrNoSession
	}
	if err := s.openOAuth("oauth-consent", cookie.Value, &r); err != nil {
		return r, err
	}
	if r.ID != c.Param("request") || !r.ExpiresAt.After(s.config.Now()) {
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

func (s *Service) oauthConsent(c echo.Context) error {
	r, err := s.oauthBrowserRequest(c)
	if err != nil {
		return oauthAuthorityError(c, err, 400, "invalid_request")
	}
	session, err := s.accountKeySession(c)
	if err != nil {
		if entryAuthStatus(err, http.StatusUnauthorized) == http.StatusServiceUnavailable {
			return oauthError(c, 503, "server_error")
		}
		return c.Redirect(http.StatusSeeOther, "/auth/oidc/start?"+url.Values{"return": {"/oauth/consent/" + r.ID}}.Encode())
	}
	choices, err := s.organizationChoices(c.Request().Context(), session)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	title := "Connect assistant"
	cli := r.Resource == s.config.PublicURL+"/cli"
	if cli {
		title = "Connect local CLI"
	}
	data := templates.HostedPageData{Mode: "oauth", Title: title, Email: session.Email, CSRF: cloudassert.CSRFToken(session.CSRFSecret, ""), OAuthClient: r.Registration.Name, OAuthRequest: r.ID, OAuthRedirect: r.Redirect, OAuthRunner: r.RunnerChoice}
	selected := c.QueryParam("organization")
	if len(choices) == 1 {
		selected = choices[0].ID
	}
	for _, choice := range choices {
		data.Organizations = append(data.Organizations, templates.HostedOrganizationChoice{ID: choice.ID, Name: choice.Name})
		if r.RunnerChoice && choice.ID == selected {
			data.OrganizationID, data.OrganizationName = choice.ID, choice.Name
		}
	}
	if data.OrganizationID != "" {
		data.Projects = s.oauthRunnerProjects(c.Request().Context(), session, data.OrganizationID)
		if c.QueryParam("error") == "projects" {
			data.Error = "Choose all projects with none ticked, or choose only selected projects and tick between 1 and 100."
		}
	}
	if redirectOrigin, ok := oauthRedirectOrigin(r.Redirect); ok {
		c.Response().Header().Set("Content-Security-Policy", contentSecurity+" "+redirectOrigin)
	}
	return s.render(c, http.StatusOK, data)
}

const oauthRunnerProjectLimit = 100

func (s *Service) oauthRunnerProjects(ctx context.Context, session accountSession, organization string) []templates.HostedProjectChoice {
	org, err := s.readyOrganization(ctx, organization)
	if err != nil {
		return nil
	}
	reach, err := s.ownerKeyReach(ctx, session.Subject, session.Email, org)
	if err != nil {
		return nil
	}
	projects := make([]templates.HostedProjectChoice, 0, len(reach.Projects))
	for _, project := range reach.Projects {
		projects = append(projects, templates.HostedProjectChoice{ID: project.ID, Name: project.Name})
	}
	return projects
}

func oauthRunnerScope(form url.Values, projects []keyProject) (string, []string, bool) {
	switch form.Get("runner_scope") {
	case "", "organization":
		return "organization", []string{}, len(form["project"]) == 0
	case "projects":
	default:
		return "", nil, false
	}
	selected := slices.Clone(form["project"])
	slices.Sort(selected)
	if len(selected) == 0 || len(selected) > oauthRunnerProjectLimit || len(slices.Compact(slices.Clone(selected))) != len(selected) {
		return "", nil, false
	}
	for _, id := range selected {
		if !slices.ContainsFunc(projects, func(project keyProject) bool { return project.ID == id }) {
			return "", nil, false
		}
	}
	return "projects", selected, true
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

func (s *Service) oauthApprove(c echo.Context) (resultErr error) {
	session, err := s.accountKeySession(c)
	if err != nil {
		return oauthAuthorityError(c, err, 403, "access_denied")
	}
	if !s.csrfValid(c, session, "") {
		return oauthError(c, 403, "access_denied")
	}
	r, err := s.oauthBrowserRequest(c)
	if err != nil {
		return oauthAuthorityError(c, err, 400, "invalid_request")
	}
	redirect, err := url.Parse(r.Redirect)
	if err != nil {
		return oauthError(c, 400, "invalid_request")
	}
	query := redirect.Query()
	query.Set("state", r.State)
	query.Set("iss", s.config.PublicURL)
	if c.FormValue("decision") == "deny" {
		s.setCookie(c, "oauth", "", time.Unix(1, 0))
		query.Set("error", "access_denied")
		redirect.RawQuery = query.Encode()
		return c.Redirect(http.StatusSeeOther, redirect.String())
	}
	if c.FormValue("decision") != "allow" {
		return oauthError(c, 400, "invalid_request")
	}
	org, err := s.readyOrganization(c.Request().Context(), c.FormValue("organization"))
	if err != nil {
		return oauthAuthorityError(c, err, 403, "access_denied")
	}
	reach, err := s.ownerKeyReach(c.Request().Context(), session.Subject, session.Email, org)
	if err != nil {
		return oauthAuthorityError(c, err, 403, "access_denied")
	}
	policy, err := s.personalKeyPolicy(c.Request().Context(), org.ID)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	if policy != "allowed" {
		return oauthError(c, 403, "access_denied")
	}
	runnerScope, runnerProjects := "", []string{}
	if r.RunnerChoice {
		form, err := c.FormParams()
		if err != nil {
			return oauthError(c, 400, "invalid_request")
		}
		var ok bool
		runnerScope, runnerProjects, ok = oauthRunnerScope(form, reach.Projects)
		if !ok && (form.Get("runner_scope") == "projects" || len(form["project"]) > 0) {
			return c.Redirect(http.StatusSeeOther, "/oauth/consent/"+r.ID+"?"+url.Values{"organization": {org.ID}, "error": {"projects"}}.Encode())
		}
		if !ok {
			return oauthError(c, 400, "invalid_request")
		}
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
		return oauthError(c, 503, "server_error")
	}
	id = "oauth_grant_" + id
	code, err := s.config.GenerateToken()
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	ctx := c.Request().Context()
	tx, err := s.auth.store.db.BeginTx(ctx, nil)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	defer tx.cleanup(ctx, &resultErr)
	_, err = tx.ExecContext(ctx, "INSERT INTO platform.oauth_clients(id,name,auth_method,secret_hash,created_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT(id) DO NOTHING", r.Client, r.Registration.Name, r.Registration.AuthMethod, r.Registration.SecretHash, formatTime(s.config.Now()))
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	if err := insertOAuthRedirectURIs(ctx, tx, r.Client, r.Registration.RedirectURIs); err != nil {
		return oauthError(c, 503, "server_error")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO platform.oauth_grants(id,client_id,owner_subject,owner_email,organization_id,permission,resource,created_at,runner_scope,runner_project_ids) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, id, r.Client, session.Subject, session.Email, org.ID, permission, r.Resource, formatTime(s.config.Now()), runnerScope, runnerProjects)
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO platform.oauth_requests(id,client_id,redirect_uri,challenge,resource,code_hash,code_expires_at,grant_id,organization_id) SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 WHERE $10::timestamptz>$11::timestamptz ON CONFLICT(id) DO NOTHING`, r.ID, r.Client, r.Redirect, r.Challenge, r.Resource, apikey.HashToken(code), formatTime(s.config.Now().Add(5*time.Minute)), id, org.ID, formatTime(r.ExpiresAt), formatTime(s.config.Now()))
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	count, err := result.RowsAffected()
	if err != nil {
		return oauthError(c, 503, "server_error")
	}
	if count != 1 {
		return oauthError(c, 400, "invalid_request")
	}
	if err := tx.Commit(ctx); err != nil {
		return oauthError(c, 503, "server_error")
	}
	s.setCookie(c, "oauth", "", time.Unix(1, 0))
	query.Set("code", code)
	if r.RunnerChoice {
		query.Set("runner_scope", runnerScope)
	}
	redirect.RawQuery = query.Encode()
	return c.Redirect(http.StatusSeeOther, redirect.String())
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

func (s *Service) oauthToken(c echo.Context) error {
	media, _, err := mime.ParseMediaType(c.Request().Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" {
		return oauthError(c, 400, "invalid_request")
	}
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16*1024)
	if err := c.Request().ParseForm(); err != nil {
		return oauthError(c, 400, "invalid_request")
	}
	form := c.Request().PostForm
	for _, values := range form {
		if len(values) != 1 {
			return oauthError(c, 400, "invalid_request")
		}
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
