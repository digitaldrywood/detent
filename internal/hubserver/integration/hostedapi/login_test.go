package hostedapi_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessmembers"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const hostedTransactionCookie = "detent_hosted_login"

type hostedLoginFixture struct {
	service      *hubserver.Service
	admin        *sql.DB
	repository   *postgres.Repository
	organization tracker.OrganizationID
	provider     *hostedLoginProvider
}

func openHostedLoginFixture(t *testing.T, provider *hostedLoginProvider, allocated bool) hostedLoginFixture {
	t.Helper()
	cfg := hubserver.Config{
		InitialAdminToken: []byte(testHubAdminToken),
		Logger:            discardLogger(),
		RunDetails:        hubtest.NewDetails(),
		SecretKeys:        hubfixture.SecretKeys(t),
		Clock:             time.Now,
		Hosted: &hostedplans.HostedConfig{
			OrganizationID:   "org_local_login",
			BootstrapSubject: "user_customer",
			PublicURL:        "https://login.example.test",
			Provider:         provider,
			StaffEmails:      []string{"staff@example.test", "support@example.test"},
			SupportActors:    []string{"support@example.test"},
			Directory:        []hostedplans.HostedDestination{{OrganizationID: "org_destination", WorkOSOrganizationID: "org_provider_destination", PublicURL: "https://destination.example.test"}},
		},
	}
	if allocated {
		cfg.Hosted.WorkOSOrganizationID = "org_provider_login"
	}
	admin := hubtest.Database(t)
	connection := hubtest.PostgresConfig(t, admin, hubtest.WithMaxConnections(4))
	cfg.DatabaseBackend, cfg.Postgres = hubserver.DatabasePostgres, &connection
	repository := hubtest.RepositoryOn(t, admin, hubtest.WithMaxConnections(4), hubtest.WithClock(cfg.Clock))
	hubfixture.SeedHostedOrganization(t, repository, cfg,
		hubfixture.WithOrganizationName("Example organization", "local-organization"),
		hubfixture.WithAdminToken(testHubAdminToken),
		hubfixture.WithHubIdentity(),
		hubfixture.WithCursorSecret("fixture", "create"),
	)
	service, err := hubserver.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return hostedLoginFixture{
		service:      service,
		admin:        admin,
		repository:   repository,
		organization: "org_local_login",
		provider:     provider,
	}
}

func (f hostedLoginFixture) providerOrganization(t *testing.T) (string, error) {
	t.Helper()
	var providerID string
	err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
		tenant, err := r.AccessTenant(t.Context())
		providerID = tenant.ProviderID
		return err
	})
	return providerID, err
}

func (f hostedLoginFixture) session(t *testing.T, identity auth.Identity) string {
	t.Helper()
	f.provider.sessions[identity.Hosted.SessionID] = *identity.Hosted
	token, _ := seedHostedSession(t, f.repository, f.organization, time.Now, identity)
	return token
}

func (f hostedLoginFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.admin.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f hostedLoginFixture) start(t *testing.T, staff bool) (*http.Cookie, string) {
	t.Helper()
	target := "/auth/oidc/start"
	if staff {
		target += "?staff=1"
	}
	recorder := hostedLoginRequest(f.service, http.MethodGet, target, "", nil, false)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("login start status = %d: %s", recorder.Code, recorder.Body.String())
	}
	location, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil || location.Host != "identity.example.test" || location.Query().Get("state") == "" || location.Query().Get("code_challenge") == "" {
		t.Fatalf("authorization redirect = %q, error = %v", recorder.Header().Get("Location"), err)
	}
	providerID, err := f.providerOrganization(t)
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

func hostedLoginRequest(s *hubserver.Service, method, target, token string, values url.Values, csrf bool, cookies ...*http.Cookie) *httptest.ResponseRecorder {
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
	s.Handler().ServeHTTP(recorder, request)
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
		identity:     identity,
		sessions:     map[string]auth.HostedIdentity{identity.Hosted.SessionID: *identity.Hosted},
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

func (*hostedLoginProvider) SetMembershipRole(context.Context, string, string) error { return nil }
func (*hostedLoginProvider) RevokeMembership(context.Context, string) error          { return nil }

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

func (p *hostedLoginProvider) HasUser(context.Context, string) (bool, error) { return !p.newUser, nil }

func (*hostedLoginProvider) VerifyAccess(context.Context, string) (auth.HostedAccess, error) {
	return auth.HostedAccess{}, auth.ErrHostedIdentity
}

func (*hostedLoginProvider) RefreshAccess(context.Context, string, string) (auth.HostedAccess, auth.HostedTokens, error) {
	return auth.HostedAccess{}, auth.HostedTokens{}, auth.ErrHostedIdentity
}

var _ auth.HostedProvider = (*hostedLoginProvider)(nil)

func TestHostedLoginStaffAndUnallocatedStart(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		allocated    bool
		query        string
		organization string
		screenHint   string
	}{
		{name: "staff", allocated: true, query: "staff=1"},
		{name: "new organization"},
		{name: "sign in", allocated: true, organization: "org_provider_login"},
		{name: "create account", allocated: true, query: "screen_hint=sign-up", organization: "org_provider_login", screenHint: "sign-up"},
		{name: "unscoped create account", allocated: true, query: "unscoped=1&screen_hint=sign-up", screenHint: "sign-up"},
		{name: "unknown hint", allocated: true, query: "screen_hint=unexpected", organization: "org_provider_login"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			f := openHostedLoginFixture(t, p, tt.allocated)
			recorder := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/start?"+tt.query, "", nil, false)
			location, err := url.Parse(recorder.Header().Get("Location"))
			if recorder.Code != http.StatusSeeOther || err != nil {
				t.Fatalf("authorization redirect = %d %q, error = %v", recorder.Code, recorder.Header().Get("Location"), err)
			}
			query := location.Query()
			if query.Get("organization_id") != tt.organization || query.Get("screen_hint") != tt.screenHint || query.Has("screen_hint") != (tt.screenHint != "") {
				t.Fatalf("authorization query = %v", query)
			}
			if query.Get("state") == "" || query.Get("code_challenge") == "" {
				t.Fatal("authorization lost state or PKCE")
			}
			_ = hostedLoginCookie(t, recorder, hostedTransactionCookie)
		})
	}
}

func TestHostedLoginSupportStartRequiresAuthorizationAndCSRF(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		email         string
		csrf          bool
		authorization string
	}{
		{name: "ordinary staff", email: "staff@example.test", csrf: true},
		{name: "customer", email: "customer@example.test", csrf: true},
		{name: "missing CSRF", email: "support@example.test"},
		{name: "arbitrary authorization", email: "support@example.test", authorization: "arbitrary"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			f := openHostedLoginFixture(t, p, true)
			token := f.session(t, hostedLoginIdentity("user_staff", tt.email, ""))
			form := url.Values{}
			if tt.csrf {
				form.Set("csrf", hostedCSRF(token))
			}
			request := httptest.NewRequest(http.MethodPost, "/support/start", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.Header.Set("Authorization", tt.authorization)
			request.AddCookie(&http.Cookie{Name: hostedCookie, Value: token})
			recorder := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(recorder, request)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("support start status = %d, want forbidden", recorder.Code)
			}
		})
	}
}

func TestHostedLoginInvitationEmailEntry(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                  string
		entryCode, resultCode int
		message               string
	}{
		{name: "new user sign-up", entryCode: 303, resultCode: 303},
		{name: "existing user sign-in", entryCode: 303, resultCode: 303},
		{name: "legacy token alias", entryCode: 303, resultCode: 303},
		{name: "canonical parameter wins", entryCode: 303, resultCode: 303},
		{name: "provider acceptance recovery", entryCode: 303, resultCode: 303},
		{name: "wrong recipient login", entryCode: 303, resultCode: 403, message: "different account at example.test"},
		{name: "expired invitation", entryCode: 403, message: "has expired"},
		{name: "already used invitation", entryCode: 403, message: "already been used"},
		{name: "wrong organization", entryCode: 403, message: "unavailable"},
		{name: "unissued invitation", entryCode: 403, message: "unavailable"},
		{name: "reused local invitation", entryCode: 403, message: "already been used"},
		{name: "accepted by another user during login", entryCode: 303, resultCode: 403, message: "already been used"},
		{name: "provider rejected expired invitation", entryCode: 303, resultCode: 403, message: "has expired"},
		{name: "expired during login", entryCode: 303, resultCode: 403, message: "has expired"},
		{name: "locally revoked during login", entryCode: 303, resultCode: 403, message: "unavailable"},
		{name: "membership role mismatch", entryCode: 303, resultCode: 403, message: "unavailable"},
		{name: "provider acceptance failure", entryCode: 303, resultCode: 403, message: "unavailable"},
		{name: "missing token", entryCode: 403, message: "unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			f := openHostedLoginFixture(t, p, true)
			p.identity = hostedLoginIdentity("user_invited", "invitee@example.test", "")
			p.newUser = tt.name == "new user sign-up"
			p.sessions[p.identity.Hosted.SessionID] = *p.identity.Hosted
			p.memberships = append(p.memberships, hostedLoginMembership(p.identity.Subject, "org_provider_login", "member"))
			p.invitation = auth.Invitation{ID: "invitation_email", Email: p.identity.Email, OrganizationID: "org_provider_login", State: "pending", ExpiresAt: time.Now().Add(time.Hour)}
			f.exec(t, "INSERT INTO hosted_invitations(id,email,organization_id,role,created_at,accepted_user_id,expires_at) VALUES ($1,$2,$3,$4,$5,'',$5::timestamptz + interval '1 day')", p.invitation.ID, p.identity.Email, "org_local_login", "member", hubapi.FormatHubTime(time.Now()))
			switch tt.name {
			case "wrong recipient login":
				p.identity.Email = "different@example.test"
			case "wrong organization":
				p.invitation.OrganizationID = "org_other_provider"
			case "unissued invitation":
				p.invitation.ID = "invitation_unissued"
			case "expired invitation":
				p.invitation.ExpiresAt = time.Now().Add(-time.Hour)
			case "already used invitation":
				p.invitation.State, p.invitation.AcceptedUserID = "accepted", p.identity.Subject
			case "reused local invitation":
				f.exec(t, "UPDATE hosted_invitations SET accepted_user_id = $1", p.identity.Subject)
			case "membership role mismatch":
				p.memberships[len(p.memberships)-1].Role.Slug = "admin"
			case "provider acceptance failure":
				p.acceptErr = auth.ErrHostedIdentity
			}
			path := "/invite?invitation_token=invitation_secret"
			switch tt.name {
			case "legacy token alias":
				path = "/invite?token=invitation_secret"
			case "canonical parameter wins":
				path += "&token=attacker_token"
			case "missing token":
				path = "/invite"
			}
			entry := hostedLoginRequest(f.service, http.MethodGet, path, "", nil, false)
			if entry.Code != tt.entryCode {
				t.Fatalf("entry = %d, want %d: %s", entry.Code, tt.entryCode, entry.Body.String())
			}
			assertExplanation := func(body string) {
				t.Helper()
				for _, want := range []string{tt.message, "Ask the person who invited you for a new invitation", `href="https://detent.build"`} {
					if !strings.Contains(body, want) {
						t.Errorf("explanation missing %q", want)
					}
				}
				if strings.Contains(body, "invitee@example.test") || strings.Contains(body, "invitation_secret") {
					t.Fatal("explanation leaked recipient or token")
				}
			}
			if entry.Code != http.StatusSeeOther {
				assertExplanation(entry.Body.String())
				return
			}
			authorization, err := url.Parse(entry.Header().Get("Location"))
			if err != nil || authorization.Query().Get("invitation_token") != "invitation_secret" || authorization.Query().Has("organization_id") {
				t.Fatalf("invitation AuthKit URL = %q, %v", entry.Header().Get("Location"), err)
			}
			wantHint := ""
			if p.newUser {
				wantHint = "sign-up"
			}
			if got := authorization.Query().Get("screen_hint"); got != wantHint {
				t.Fatalf("screen_hint = %q, want %q", got, wantHint)
			}
			switch tt.name {
			case "provider acceptance recovery":
				p.invitation.State, p.invitation.AcceptedUserID = "accepted", p.identity.Subject
			case "accepted by another user during login":
				p.invitation.State, p.invitation.AcceptedUserID = "accepted", "user_other"
			case "expired during login", "provider rejected expired invitation":
				p.invitation.ExpiresAt = time.Now().Add(-time.Hour)
			case "locally revoked during login":
				f.exec(t, "DELETE FROM hosted_invitations WHERE id=$1", p.invitation.ID)
			}
			transaction := hostedLoginCookie(t, entry, hostedTransactionCookie)
			query := url.Values{"code": {"invitation_callback"}, "state": {authorization.Query().Get("state")}, "invitation_token": {"attacker_token"}}
			if tt.name == "provider rejected expired invitation" {
				query.Set("error", "access_denied")
			}
			callback := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/callback?"+query.Encode(), "", nil, false, transaction)
			if callback.Code != tt.resultCode {
				t.Fatalf("callback = %d, want %d: %s", callback.Code, tt.resultCode, callback.Body.String())
			}
			if p.lastInvitationToken != "invitation_secret" {
				t.Fatal("callback used token outside protected transaction")
			}
			var members int
			if err := f.admin.QueryRowContext(t.Context(), "SELECT count(*) FROM hosted_members WHERE user_id = $1 AND active = true", p.identity.Subject).Scan(&members); err != nil {
				t.Fatal(err)
			}
			if callback.Code != http.StatusSeeOther {
				assertExplanation(callback.Body.String())
				if members != 0 {
					t.Fatal("rejected invitation granted membership")
				}
				if tt.name == "locally revoked during login" && p.accepted != 0 {
					t.Fatal("locally revoked invitation reached provider acceptance")
				}
				return
			}
			if members != 1 || callback.Header().Get("Location") != "/auth/oidc/start" {
				t.Fatal("invitation did not establish membership and restart scoped login")
			}
			var acceptedUser string
			if err := f.admin.QueryRowContext(t.Context(), "SELECT accepted_user_id FROM hosted_invitations WHERE id = $1", p.invitation.ID).Scan(&acceptedUser); err != nil || acceptedUser != p.identity.Subject {
				t.Fatalf("accepted recipient = %q, error = %v", acceptedUser, err)
			}
			replay := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/callback?"+query.Encode(), "", nil, false, transaction)
			if replay.Code != http.StatusUnauthorized || len(p.exchanges) != 1 {
				t.Fatal("callback transaction reusable")
			}
			replay = hostedLoginRequest(f.service, http.MethodGet, path, "", nil, false)
			if replay.Code != http.StatusForbidden {
				t.Fatal("used invitation started another login")
			}
			p.identity = hostedLoginIdentity(p.identity.Subject, p.identity.Email, "org_provider_login")
			p.sessions[p.identity.Hosted.SessionID] = *p.identity.Hosted
			scoped := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/start", "", nil, false)
			scopedURL, _ := url.Parse(scoped.Header().Get("Location"))
			landing := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/callback?"+url.Values{"code": {"scoped_callback"}, "state": {scopedURL.Query().Get("state")}}.Encode(), "", nil, false, hostedLoginCookie(t, scoped, hostedTransactionCookie))
			if landing.Code != http.StatusSeeOther || landing.Header().Get("Location") != "/organization" {
				t.Fatalf("scoped landing = %d %s", landing.Code, landing.Header().Get("Location"))
			}
		})
	}
}

func TestHostedLoginOrganizationCreation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		wantStatus int
	}{
		{name: "reserved creator", wantStatus: http.StatusSeeOther},
		{name: "another creator", wantStatus: http.StatusForbidden},
		{name: "staff creator", wantStatus: http.StatusForbidden},
		{name: "empty name", wantStatus: http.StatusUnprocessableEntity},
		{name: "wrong stable identity", wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			f := openHostedLoginFixture(t, p, false)
			identity := hostedLoginIdentity("user_customer", "customer@example.test", "")
			form := url.Values{"name": {"Customer organization"}}
			switch tt.name {
			case "another creator":
				identity.Subject, identity.Hosted.Subject = "user_other", "user_other"
			case "staff creator":
				identity.Email = "staff@example.test"
			case "empty name":
				form.Set("name", "  ")
			case "wrong stable identity":
				p.organization.ExternalID = "org_another_local"
			}
			token := f.session(t, identity)
			recorder := hostedLoginRequest(f.service, http.MethodPost, "/organization/create", token, form, true)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("organization create status = %d, want %d: %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if recorder.Code == http.StatusSeeOther {
				providerID, err := f.providerOrganization(t)
				if err != nil || providerID != "org_provider_login" || p.createdOrganization != "org_local_login" || p.createdRole != "owner" {
					t.Fatalf("organization binding = %q, error = %v, external = %q, role = %q", providerID, err, p.createdOrganization, p.createdRole)
				}
				var role string
				if err := f.admin.QueryRowContext(t.Context(), "SELECT role FROM hosted_members WHERE user_id = $1", identity.Subject).Scan(&role); err != nil || role != "owner" {
					t.Fatalf("local creator role = %q, error = %v", role, err)
				}
				_, _ = f.start(t, false)
			}
		})
	}
}

func TestHostedLoginOrganizationSetupRecovery(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		membershipFailed bool
	}{
		{name: "provider membership failed", membershipFailed: true},
		{name: "local organization name failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := newHostedLoginProvider()
			f := openHostedLoginFixture(t, provider, false)
			identity := hostedLoginIdentity("user_customer", "customer@example.test", "")
			token := f.session(t, identity)
			if tt.membershipFailed {
				provider.createMembershipErr = auth.ErrHostedIdentity
			} else {
				f.exec(t, `CREATE FUNCTION reject_hosted_name() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture'; END $$; CREATE TRIGGER reject_hosted_name BEFORE UPDATE OF name ON organizations FOR EACH ROW EXECUTE FUNCTION reject_hosted_name()`)
			}
			form := url.Values{"name": {"Recovered organization"}}
			response := hostedLoginRequest(f.service, http.MethodPost, "/organization/create", token, form, true)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("interrupted setup status = %d", response.Code)
			}
			providerID, err := f.providerOrganization(t)
			if err != nil || providerID != provider.organization.ID {
				t.Fatalf("interrupted provider binding = %q, error = %v", providerID, err)
			}
			var members int
			if err := f.admin.QueryRowContext(t.Context(), "SELECT count(*) FROM hosted_members").Scan(&members); err != nil || members != 0 {
				t.Fatalf("incomplete local setup persisted members = %d, error = %v", members, err)
			}
			page := hostedLoginRequest(f.service, http.MethodGet, "/organization", token, nil, false)
			if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/organization/create"`) {
				t.Fatal("interrupted setup lost the organization creation form")
			}
			provider.createMembershipErr = nil
			if !tt.membershipFailed {
				f.exec(t, "DROP TRIGGER reject_hosted_name ON organizations; DROP FUNCTION reject_hosted_name()")
			}
			response = hostedLoginRequest(f.service, http.MethodPost, "/organization/create", token, form, true)
			if response.Code != http.StatusSeeOther {
				t.Fatalf("recovered setup status = %d: %s", response.Code, response.Body.String())
			}
			var name string
			if err := f.admin.QueryRowContext(t.Context(), "SELECT name FROM organizations WHERE organization_id = $1", f.organization).Scan(&name); err != nil || name != "Recovered organization" {
				t.Fatalf("recovered organization name = %q, error = %v", name, err)
			}
			page = hostedLoginRequest(f.service, http.MethodGet, "/organization", token, nil, false)
			if page.Code != http.StatusOK || strings.Contains(page.Body.String(), `action="/organization/create"`) {
				t.Fatal("completed setup still offers organization creation")
			}
		})
	}
}

func TestHostedLoginBootstrapMembershipLifecycle(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		role       string
		existing   bool
		wrongOrg   bool
		wantStatus int
	}{
		{name: "initial owner", role: "owner", wantStatus: http.StatusSeeOther},
		{name: "initial member", role: "member", wantStatus: http.StatusForbidden},
		{name: "changed owner role", role: "viewer", existing: true, wantStatus: http.StatusSeeOther},
		{name: "wrong provider organization", role: "owner", wrongOrg: true, wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			provider := newHostedLoginProvider()
			f := openHostedLoginFixture(t, provider, true)
			provider.memberships[0].Role.Slug = tt.role
			if tt.wrongOrg {
				provider.organization.ID = "org_unrelated"
			}
			if tt.existing {
				if err := accessmembers.New(accessmembers.Deps{Repository: f.repository, Organization: f.organization, Now: time.Now, GenerateToken: apikey.GenerateToken}).Publish(t.Context(), provider.identity, provider.memberships[0], ""); err != nil {
					t.Fatal(err)
				}
			}
			transaction, state := f.start(t, false)
			callback := hostedLoginRequest(f.service, http.MethodGet, "/auth/oidc/callback?"+url.Values{"code": {"callback"}, "state": {state}}.Encode(), "", nil, false, transaction)
			if callback.Code != tt.wantStatus {
				t.Fatalf("bootstrap callback=%d, want=%d: %s", callback.Code, tt.wantStatus, callback.Body.String())
			}
			if tt.wantStatus == http.StatusSeeOther && !tt.existing {
				var name string
				if err := f.admin.QueryRowContext(t.Context(), "SELECT name FROM organizations WHERE organization_id = $1", f.organization).Scan(&name); err != nil || name != provider.organization.Name {
					t.Fatalf("organization name=%q, error=%v", name, err)
				}
			}
		})
	}
}

func TestHostedLoginOrganizationSwitching(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		wantStatus int
	}{
		{name: "trusted target", wantStatus: http.StatusSeeOther},
		{name: "untrusted target", wantStatus: http.StatusForbidden},
		{name: "no membership", wantStatus: http.StatusForbidden},
		{name: "inactive membership", wantStatus: http.StatusForbidden},
		{name: "support session", wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newHostedLoginProvider()
			f := openHostedLoginFixture(t, p, true)
			identity := p.identity
			form := url.Values{"organization": {"org_destination"}, "url": {"https://attacker.example.test"}}
			p.memberships = append(p.memberships, hostedLoginMembership(identity.Subject, "org_provider_destination", "member"))
			switch tt.name {
			case "untrusted target":
				form.Set("organization", "https://attacker.example.test")
			case "no membership":
				p.memberships = nil
			case "inactive membership":
				p.memberships[len(p.memberships)-1].Status = "inactive"
			case "support session":
				identity.Hosted.SupportActor, identity.Hosted.SupportReason = "support@example.test", "troubleshooting"
			}
			token := f.session(t, identity)
			recorder := hostedLoginRequest(f.service, http.MethodPost, "/organization/switch", token, form, true)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("switch status = %d, want %d", recorder.Code, tt.wantStatus)
			}
			if recorder.Code == http.StatusSeeOther && recorder.Header().Get("Location") != "https://destination.example.test/auth/oidc/start" {
				t.Fatalf("untrusted redirect %q", recorder.Header().Get("Location"))
			}
		})
	}
}
