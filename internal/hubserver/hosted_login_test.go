package hubserver

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"golang.org/x/oauth2"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
)

func TestHostedLoginCallbackProtection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		wantStatus int
		exchanged  bool
	}{
		{name: "valid", wantStatus: http.StatusSeeOther, exchanged: true},
		{name: "wrong state", wantStatus: http.StatusUnauthorized},
		{name: "missing cookie", wantStatus: http.StatusUnauthorized},
		{name: "expired transaction", wantStatus: http.StatusUnauthorized},
		{name: "missing verifier", wantStatus: http.StatusUnauthorized},
		{name: "provider error callback", wantStatus: http.StatusUnauthorized},
		{name: "exchange failure", wantStatus: http.StatusUnauthorized, exchanged: true},
		{name: "wrong organization", wantStatus: http.StatusForbidden, exchanged: true},
		{name: "unverified email", wantStatus: http.StatusUnauthorized, exchanged: true},
		{name: "support without start", wantStatus: http.StatusForbidden, exchanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			var logs hostedLogBuffer
			cfg := hostedLoginConfig(t, p, true)
			cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			s := openHostedPostgresService(t, cfg)
			transaction, state := hostedLoginStart(t, s, false)
			query := url.Values{"code": {"callback_code"}, "state": {state}}
			cookies := []*http.Cookie{transaction}
			switch tt.name {
			case "wrong state":
				query.Set("state", "another_browser")
			case "missing cookie":
				cookies = nil
			case "expired transaction":
				hostedLoginExec(t, s, "UPDATE hosted_transactions SET expires_at = $1", hubapi.FormatHubTime(time.Now().Add(-time.Hour)))
			case "missing verifier":
				hostedLoginExec(t, s, "UPDATE hosted_transactions SET verifier = ''")
			case "provider error callback":
				query.Set("error", "access_denied")
			case "exchange failure":
				p.exchangeErr = errors.New("private provider error callback_code")
			case "wrong organization":
				p.identity.Hosted.OrganizationID = "org_other_provider"
			case "unverified email":
				p.identity.EmailVerified = false
			case "support without start":
				p.identity.Hosted.SupportActor, p.identity.Hosted.SupportReason = "support@example.test", "troubleshooting"
			}
			recorder := hostedLoginRequest(s, http.MethodGet, "/auth/oidc/callback?"+query.Encode(), "", nil, false, cookies...)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("callback status = %d, want %d: %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if (len(p.exchanges) != 0) != tt.exchanged {
				t.Fatalf("provider exchange calls = %d, want exchanged %v", len(p.exchanges), tt.exchanged)
			}
			if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("callback omitted sensitive-response headers")
			}
			if tt.exchanged && (p.exchanges[0].verifier == "" || p.exchanges[0].nonce != state) {
				t.Fatal("callback lost its server-side PKCE transaction")
			}
			if recorder.Code == http.StatusSeeOther {
				cookie := hostedLoginCookie(t, recorder, hostedCookie)
				if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || !cookie.Expires.Equal(p.identity.Hosted.ExpiresAt) {
					t.Fatalf("session cookie protection or expiry = %#v", cookie)
				}
				session, err := s.hostedSessions.Authenticate(t.Context(), cookie.Value)
				if err != nil || !session.ExpiresAt.Equal(p.identity.Hosted.ExpiresAt) {
					t.Fatalf("persisted session expiry = %v, error = %v", session.ExpiresAt, err)
				}
				replayed := hostedLoginRequest(s, http.MethodGet, "/auth/oidc/callback?"+query.Encode(), "", nil, false, transaction)
				if replayed.Code != http.StatusUnauthorized || len(p.exchanges) != 1 {
					t.Fatalf("callback replay status = %d, exchange count = %d", replayed.Code, len(p.exchanges))
				}
			}
			if strings.Contains(recorder.Body.String(), "private provider error") || strings.Contains(recorder.Body.String(), "callback_code") {
				t.Fatal("callback error exposed provider details")
			}
			for _, private := range []string{"callback_code", state, transaction.Value, "customer@example.test", "support@example.test"} {
				if strings.Contains(logs.String(), private) {
					t.Fatal("callback logs exposed a credential or private identity")
				}
			}
		})
	}
}

func TestHostedLoginSupportBrowserBinding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		wantStatus int
	}{
		{name: "authorized browser", wantStatus: http.StatusSeeOther},
		{name: "missing staff cookie", wantStatus: http.StatusForbidden},
		{name: "different staff session", wantStatus: http.StatusForbidden},
		{name: "revoked staff session", wantStatus: http.StatusForbidden},
		{name: "wrong support actor", wantStatus: http.StatusForbidden},
		{name: "wrong organization", wantStatus: http.StatusForbidden},
		{name: "ordinary identity", wantStatus: http.StatusForbidden},
		{name: "unapproved reason", wantStatus: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			s := openHostedPostgresService(t, hostedLoginConfig(t, p, true))
			staff := hostedLoginIdentity("user_staff", "support@example.test", "")
			staffToken := hostedLoginSession(t, s, p, staff)
			start := hostedLoginRequest(s, http.MethodPost, "/support/start", staffToken, nil, true)
			if start.Code != http.StatusOK {
				t.Fatalf("support start status = %d: %s", start.Code, start.Body.String())
			}
			transaction := hostedLoginCookie(t, start, hostedTransactionCookie)
			p.identity.Hosted.SupportActor, p.identity.Hosted.SupportReason = staff.Email, "troubleshooting"
			p.identity.Hosted.ExpiresAt = time.Now().UTC().Add(7 * time.Minute).Truncate(time.Second)
			switch tt.name {
			case "missing staff cookie":
				staffToken = ""
			case "different staff session":
				staff.Hosted.SessionID = "session_another_staff_browser"
				staffToken = hostedLoginSession(t, s, p, staff)
			case "revoked staff session":
				delete(p.sessions, staff.Hosted.SessionID)
			case "wrong support actor":
				p.identity.Hosted.SupportActor = "other@example.test"
			case "wrong organization":
				p.identity.Hosted.OrganizationID = "org_another_provider"
			case "ordinary identity":
				p.identity.Hosted.SupportActor, p.identity.Hosted.SupportReason = "", ""
			case "unapproved reason":
				p.identity.Hosted.SupportReason = "private customer content"
			}
			p.sessions[p.identity.Hosted.SessionID] = *p.identity.Hosted
			callback := hostedLoginRequest(s, http.MethodGet, "/auth/oidc/callback?code=support_code", staffToken, nil, false, transaction)
			if callback.Code != tt.wantStatus {
				t.Fatalf("support callback status = %d, want %d: %s", callback.Code, tt.wantStatus, callback.Body.String())
			}
			if tt.wantStatus == http.StatusSeeOther {
				if len(p.exchanges) != 1 || p.exchanges[0].verifier != "" {
					t.Fatal("support callback did not use its support transaction")
				}
				cookie := hostedLoginCookie(t, callback, hostedCookie)
				if !cookie.Expires.Equal(p.identity.Hosted.ExpiresAt) {
					t.Fatal("support expiry became an ordinary session lifetime")
				}
				if _, err := s.hostedSessions.Authenticate(t.Context(), staffToken); !errors.Is(err, auth.ErrInvalidSession) {
					t.Fatalf("previous browser session remains active: %v", err)
				}
				var actor, effective, reason string
				if err := hostedPostgresAdmin(t, s).QueryRowContext(t.Context(), "SELECT actual_actor,effective_user,reason FROM hosted_audit WHERE event = 'session_started'").Scan(&actor, &effective, &reason); err != nil {
					t.Fatal(err)
				}
				if actor != staff.Email || effective != p.identity.Subject || reason != "troubleshooting" {
					t.Fatalf("support audit identities = %q, %q, %q", actor, effective, reason)
				}
			}
		})
	}
}

func TestHostedLoginCookieSecurity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, publicURL string
		secure          bool
		tls             bool
	}{
		{name: "hosted HTTPS", publicURL: "https://tenant.example.test", secure: true},
		{name: "loopback HTTP", publicURL: "http://127.0.0.1:1234"},
		{name: "loopback IPv6 HTTP", publicURL: "http://[::1]:1234"},
		{name: "localhost HTTP", publicURL: "http://localhost:1234"},
		{name: "loopback HTTP URL with TLS request", publicURL: "http://127.0.0.1:1234", secure: true, tls: true},
		{name: "external HTTP fails secure", publicURL: "http://tenant.example.test", secure: true},
		{name: "invalid URL fails secure", publicURL: "://invalid", secure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			service := &Service{config: Config{Hosted: &hostedplans.HostedConfig{PublicURL: tt.publicURL}}}
			for _, value := range []string{"session-fixture", ""} {
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, "/login", nil)
				if tt.tls {
					request.TLS = &tls.ConnectionState{}
				}
				c := echo.New().NewContext(request, response)
				service.hostedSetCookie(c, hostedCookie, value, "/", time.Now().Add(time.Hour))
				cookie := hostedLoginCookie(t, response, hostedCookie)
				if cookie.Secure != tt.secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Domain != "" || cookie.Path != "/" || cookie.Value != value {
					t.Fatalf("cookie security = %#v", cookie)
				}
				if value == "" && cookie.MaxAge != -1 {
					t.Fatal("clearing cookie retained the session")
				}
			}
		})
	}
}

func TestHostedLoginLogoutRevokesLocalAndProviderSessions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		wantStatus int
	}{
		{name: "customer", wantStatus: http.StatusSeeOther},
		{name: "support", wantStatus: http.StatusSeeOther},
		{name: "expired local session", wantStatus: http.StatusSeeOther},
		{name: "provider failure", wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			s := openHostedPostgresService(t, hostedLoginConfig(t, p, true))
			identity := p.identity
			if tt.name == "support" {
				identity.Hosted.SupportActor, identity.Hosted.SupportReason = "support@example.test", "troubleshooting"
			}
			if tt.name == "provider failure" {
				p.revokeErr = errors.New("private provider credential")
			}
			token := hostedLoginSession(t, s, p, identity)
			if tt.name == "expired local session" {
				hostedLoginExec(t, s, "UPDATE hosted_sessions SET expires_at = $1", hubapi.FormatHubTime(time.Now().Add(-time.Minute)))
				if _, err := s.hostedSessions.Authenticate(t.Context(), token); !errors.Is(err, auth.ErrInvalidSession) {
					t.Fatalf("expired local session authenticated before logout: %v", err)
				}
				page := hostedLoginRequest(s, http.MethodGet, "/organization", token, nil, false)
				if page.Code != http.StatusSeeOther || page.Header().Get("Location") != "/login" {
					t.Fatal("expired session reopened organization access")
				}
			}
			recorder := hostedLoginRequest(s, http.MethodPost, "/logout?return=https%3A%2F%2Fattacker.example.test", token, url.Values{"redirect": {"https://attacker.example.test"}}, true)
			if recorder.Code != tt.wantStatus || len(p.revoked) != 1 || p.revoked[0] != identity.Hosted.SessionID {
				t.Fatalf("logout status = %d, revoked = %#v", recorder.Code, p.revoked)
			}
			wantLocation := "https://detent.build"
			if tt.wantStatus == http.StatusServiceUnavailable {
				wantLocation = ""
				if !strings.Contains(recorder.Body.String(), "Provider sign-out could not be confirmed") {
					t.Fatal("provider failure did not retain the sign-out error page")
				}
			}
			if location := recorder.Header().Get("Location"); location != wantLocation {
				t.Fatalf("logout location = %q, want %q", location, wantLocation)
			}
			cookie := hostedLoginCookie(t, recorder, hostedCookie)
			if cookie.Value != "" || cookie.MaxAge != -1 {
				t.Fatal("logout did not clear browser session")
			}
			if _, err := s.hostedSessions.Authenticate(t.Context(), token); !errors.Is(err, auth.ErrInvalidSession) {
				t.Fatalf("logged-out local session remains active: %v", err)
			}
			if strings.Contains(recorder.Body.String(), "private provider credential") {
				t.Fatal("logout exposed provider error")
			}

			retry := hostedLoginRequest(s, http.MethodPost, "/logout", token, nil, true)
			if retry.Code != http.StatusSeeOther || len(p.revoked) != 1 {
				t.Fatalf("logout retry repeated provider effects: %d %v", retry.Code, p.revoked)
			}
		})
	}
}

func TestHostedLoginSessionExpiryAndRevocation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"short expiry", "expired identity", "remote revocation", "remote organization change", "shortened remote expiry"} {
		t.Run(mode, func(t *testing.T) {
			p := newHostedLoginProvider()
			s := openHostedPostgresService(t, hostedLoginConfig(t, p, true))
			identity := p.identity
			identity.Hosted.ExpiresAt = time.Now().UTC().Add(2 * time.Minute).Truncate(time.Second)
			if mode == "expired identity" {
				identity.Hosted.ExpiresAt = time.Now().Add(-time.Minute)
				if _, _, err := s.hostedSessions.CreateIdentitySession(t.Context(), identity); !errors.Is(err, auth.ErrInvalidSession) {
					t.Fatalf("expired identity session creation = %v", err)
				}
				return
			}
			token := hostedLoginSession(t, s, p, identity)
			switch mode {
			case "remote revocation":
				delete(p.sessions, identity.Hosted.SessionID)
			case "remote organization change":
				changed := *identity.Hosted
				changed.OrganizationID = "org_other_provider"
				p.sessions[changed.SessionID] = changed
			case "shortened remote expiry":
				changed := *identity.Hosted
				changed.ExpiresAt = time.Now().UTC().Add(time.Minute).Truncate(time.Second)
				p.sessions[changed.SessionID] = changed
			}
			session, err := s.hostedSessions.Authenticate(t.Context(), token)
			if mode == "remote revocation" || mode == "remote organization change" {
				if !errors.Is(err, auth.ErrInvalidSession) {
					t.Fatalf("stale session error = %v", err)
				}
			} else if err != nil || session.ExpiresAt.After(identity.Hosted.ExpiresAt) || (mode == "shortened remote expiry" && !session.ExpiresAt.Equal(p.sessions[identity.Hosted.SessionID].ExpiresAt)) {
				t.Fatalf("bounded session expiry = %v, error = %v", session.ExpiresAt, err)
			}
		})
	}
}

func hostedLoginConfig(t *testing.T, provider *hostedLoginProvider, allocated bool) Config {
	t.Helper()
	cfg := Config{Hosted: &hostedplans.HostedConfig{
		OrganizationID: "org_local_login", BootstrapSubject: "user_customer", PublicURL: "https://login.example.test", Provider: provider,
		StaffEmails: []string{"staff@example.test", "support@example.test"}, SupportActors: []string{"support@example.test"},
		Directory: []hostedplans.HostedDestination{{OrganizationID: "org_destination", WorkOSOrganizationID: "org_provider_destination", PublicURL: "https://destination.example.test"}},
	}}
	if allocated {
		cfg.Hosted.WorkOSOrganizationID = "org_provider_login"
	}
	return hostedPostgresConfig(t, cfg)
}

func hostedLoginStart(t *testing.T, s *Service, staff bool) (*http.Cookie, string) {
	t.Helper()
	target := "/auth/oidc/start"
	if staff {
		target += "?staff=1"
	}
	recorder := hostedLoginRequest(s, http.MethodGet, target, "", nil, false)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("login start status = %d: %s", recorder.Code, recorder.Body.String())
	}
	location, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil || location.Host != "identity.example.test" || location.Query().Get("state") == "" || location.Query().Get("code_challenge") == "" {
		t.Fatalf("authorization redirect = %q, error = %v", recorder.Header().Get("Location"), err)
	}
	providerID, err := s.hostedProviderOrganization(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if staff {
		providerID = ""
	}
	if location.Query().Get("organization_id") != providerID {
		t.Fatalf("authorization organization = %q, want %q", location.Query().Get("organization_id"), providerID)
	}
	return hostedLoginCookie(t, recorder, hostedTransactionCookie), location.Query().Get("state")
}

func hostedLoginRequest(s *Service, method, target, token string, values url.Values, csrf bool, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	if values == nil {
		values = url.Values{}
	}
	if csrf {
		values.Set("csrf", hostedCSRF(token))
	}
	request := httptest.NewRequest(method, target, strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		request.AddCookie(&http.Cookie{Name: hostedCookie, Value: token})
	}
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	s.echo.ServeHTTP(recorder, request)
	return recorder
}

func hostedLoginCookie(t *testing.T, recorder *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("missing cookie %s", name)
	return nil
}

func hostedLoginSession(t *testing.T, s *Service, provider *hostedLoginProvider, identity auth.Identity) string {
	t.Helper()
	provider.sessions[identity.Hosted.SessionID] = *identity.Hosted
	token, _, err := s.hostedSessions.CreateIdentitySession(t.Context(), identity)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func hostedLoginExec(t *testing.T, s *Service, query string, args ...any) {
	t.Helper()
	if _, err := hostedPostgresAdmin(t, s).ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func hostedLoginIdentity(subject, email, organization string) auth.Identity {
	now := time.Now().UTC().Truncate(time.Second)
	return auth.Identity{Subject: subject, Email: email, EmailVerified: true, Hosted: &auth.HostedIdentity{
		Subject: subject, OrganizationID: organization, SessionID: "session_" + subject, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(30 * time.Minute),
	}}
}

func hostedLoginMembership(user, organization, role string) auth.Membership {
	membership := auth.Membership{ID: "membership_" + user, UserID: user, OrganizationID: organization, Status: "active"}
	membership.Role.Slug = role
	return membership
}

type hostedLoginExchange struct {
	code, verifier, nonce string
}

type hostedLoginProvider struct {
	mu                  sync.Mutex
	identity            auth.Identity
	sessions            map[string]auth.HostedIdentity
	memberships         []auth.Membership
	organization        auth.Organization
	invitation          auth.Invitation
	exchanges           []hostedLoginExchange
	exchangeErr         error
	acceptErr           error
	revokeErr           error
	accepted            int
	revoked             []string
	createdOrganization string
	createdRole         string
	createMembershipErr error
	lastInvitationToken string
	newUser             bool
}

func newHostedLoginProvider() *hostedLoginProvider {
	identity := hostedLoginIdentity("user_customer", "customer@example.test", "org_provider_login")
	return &hostedLoginProvider{
		identity: identity, sessions: map[string]auth.HostedIdentity{identity.Hosted.SessionID: *identity.Hosted},
		memberships:  []auth.Membership{hostedLoginMembership(identity.Subject, identity.Hosted.OrganizationID, "owner")},
		organization: auth.Organization{ID: "org_provider_login", ExternalID: "org_local_login", Name: "Customer organization"},
	}
}

func (*hostedLoginProvider) AuthorizationURL(state, _ string, verifier string) string {
	return "https://identity.example.test/authorize?" + url.Values{"state": {state}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}}.Encode()
}

func (p *hostedLoginProvider) Exchange(_ context.Context, code, verifier, nonce string) (auth.Identity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchanges = append(p.exchanges, hostedLoginExchange{code, verifier, nonce})
	return p.identity, p.exchangeErr
}

func (p *hostedLoginProvider) CurrentSession(_ context.Context, identity auth.HostedIdentity) (auth.HostedIdentity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	session, ok := p.sessions[identity.SessionID]
	if !ok || !session.ExpiresAt.After(time.Now()) {
		return auth.HostedIdentity{}, auth.ErrHostedIdentity
	}
	return session, nil
}

func (p *hostedLoginProvider) Memberships(_ context.Context, user, organization string) ([]auth.Membership, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var result []auth.Membership
	for _, membership := range p.memberships {
		if (user == "" || membership.UserID == user) && (organization == "" || membership.OrganizationID == organization) {
			result = append(result, membership)
		}
	}
	return result, nil
}

func (p *hostedLoginProvider) Organization(context.Context, string) (auth.Organization, error) {
	return p.organization, nil
}

func (p *hostedLoginProvider) CreateOrganization(_ context.Context, external, _ string) (auth.Organization, error) {
	p.createdOrganization = external
	return p.organization, nil
}

func (p *hostedLoginProvider) CreateMembership(_ context.Context, user, organization, role string) (auth.Membership, error) {
	p.createdRole = role
	return hostedLoginMembership(user, organization, role), p.createMembershipErr
}

func (*hostedLoginProvider) SetMembershipRole(context.Context, string, string) error {
	return nil
}

func (*hostedLoginProvider) RevokeMembership(context.Context, string) error {
	return nil
}

func (p *hostedLoginProvider) Invite(context.Context, string, string, string, string) (auth.Invitation, error) {
	return p.invitation, nil
}

func (p *hostedLoginProvider) Invitation(_ context.Context, token string) (auth.Invitation, error) {
	p.lastInvitationToken = token
	return p.invitation, nil
}

func (p *hostedLoginProvider) AcceptInvitation(_ context.Context, _, user string) error {
	p.accepted++
	if p.acceptErr != nil {
		return p.acceptErr
	}
	p.invitation.State, p.invitation.AcceptedUserID = "accepted", user
	return nil
}

func (p *hostedLoginProvider) RevokeSession(_ context.Context, id string) error {
	p.revoked = append(p.revoked, id)
	if p.revokeErr != nil {
		return p.revokeErr
	}
	delete(p.sessions, id)
	return nil
}

var _ auth.HostedProvider = (*hostedLoginProvider)(nil)

func (p *hostedLoginProvider) HasUser(context.Context, string) (bool, error) { return !p.newUser, nil }
