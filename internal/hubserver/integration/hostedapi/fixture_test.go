package hostedapi_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessmembers"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }

const (
	testHubAdminToken             = "example-hosted-api-administrator"
	browserHostedOrganizationBase = "/api/v2/organizations/org_browser_preview"
	enrollmentBase                = "/api/v2/organizations/:organization/runner-enrollments"
	hostedCookie                  = hubfixture.HostedCookie
	hostedSessionTTL              = 30 * 24 * time.Hour
	issueContractTestSections     = "\n## Acceptance criteria\nComplete the requested work.\n## Must not break\nExisting behavior.\n## How we know it worked\nRun the project checks."
)

type hostedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *hostedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *hostedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func nativeFixtureStates() []tracker.NativeState {
	return []tracker.NativeState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done", "Todo"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
}

func hostedCSRF(token string) string { return hubfixture.HostedCSRF(token) }

func requireStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d, want %d: %s", response.Code, want, response.Body.String())
	}
}

func decodeJSON(t *testing.T, response *httptest.ResponseRecorder, target any) {
	t.Helper()
	if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
		t.Fatalf("decode %s: %v", response.Body.String(), err)
	}
}

func bearerRequest(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type browserHostedProvider struct {
	mu                 sync.Mutex
	base               string
	organization       auth.Organization
	members            map[string]auth.Membership
	sessions           map[string]auth.HostedIdentity
	invitations        map[string]auth.Invitation
	inviteRoles        map[string]string
	authorizations     map[string]string
	codes              map[string]auth.Identity
	emails             map[string]bool
	users              map[string]auth.HostedUser
	sequence           int
	invitationDelivery func(context.Context, string, string) error
	inviteBarrier      func()
}

func (p *browserHostedProvider) RevokeInvitation(ctx context.Context, id string) error {
	return p.deliverInvitation(ctx, id, "revoke")
}

func (p *browserHostedProvider) ResendInvitation(ctx context.Context, id string) error {
	return p.deliverInvitation(ctx, id, "resend")
}

func (p *browserHostedProvider) deliverInvitation(ctx context.Context, id, action string) error {
	if p.invitationDelivery != nil {
		if err := p.invitationDelivery(ctx, id, action); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	invitation, ok := p.invitations[id]
	if !ok || invitation.State != "pending" {
		return auth.ErrHostedIdentity
	}
	if action == "revoke" {
		invitation.State = "revoked"
		p.invitations[id] = invitation
	}
	return nil
}

func (p *browserHostedProvider) AuthorizationURL(state, _ string, verifier string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.authorizations[state] = verifier
	return p.base + "/__preview/authorize?state=" + url.QueryEscape(state)
}

func (p *browserHostedProvider) Exchange(_ context.Context, code, verifier, nonce string) (auth.Identity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	identity, ok := p.codes[code]
	if !ok || verifier == "" || p.authorizations[nonce] != verifier {
		return auth.Identity{}, auth.ErrHostedIdentity
	}
	delete(p.codes, code)
	delete(p.authorizations, nonce)
	return identity, nil
}

func (p *browserHostedProvider) CurrentSession(_ context.Context, identity auth.HostedIdentity) (auth.HostedIdentity, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	current, ok := p.sessions[identity.SessionID]
	if !ok || !current.ExpiresAt.After(time.Now()) {
		return auth.HostedIdentity{}, auth.ErrHostedIdentity
	}
	return current, nil
}

func (p *browserHostedProvider) User(_ context.Context, id string) (auth.HostedUser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	user, ok := p.users[id]
	if !ok {
		return auth.HostedUser{}, auth.ErrHostedIdentity
	}
	return user, nil
}

func (p *browserHostedProvider) Memberships(_ context.Context, user, organization string) ([]auth.Membership, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var members []auth.Membership
	for _, member := range p.members {
		if (user == "" || member.UserID == user) && (organization == "" || member.OrganizationID == organization) {
			members = append(members, member)
		}
	}
	return members, nil
}

func (p *browserHostedProvider) Organization(_ context.Context, id string) (auth.Organization, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id != p.organization.ID {
		return auth.Organization{}, auth.ErrHostedIdentity
	}
	return p.organization, nil
}

func (p *browserHostedProvider) CreateOrganization(_ context.Context, externalID, name string) (auth.Organization, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.organization = auth.Organization{ID: "org_browser_provider", ExternalID: externalID, Name: name}
	return p.organization, nil
}

func (p *browserHostedProvider) CreateMembership(_ context.Context, user, organization, role string) (auth.Membership, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	member := auth.Membership{ID: "membership_" + user, UserID: user, OrganizationID: organization, Status: "active"}
	member.Role.Slug = role
	p.members[member.ID] = member
	return member, nil
}

func (p *browserHostedProvider) SetMembershipRole(_ context.Context, id, role string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	member, ok := p.members[id]
	if !ok {
		return auth.ErrHostedIdentity
	}
	member.Role.Slug = role
	p.members[id] = member
	return nil
}

func (p *browserHostedProvider) RevokeMembership(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.members, id)
	return nil
}

func (p *browserHostedProvider) Invite(_ context.Context, organization, email, role, _ string) (auth.Invitation, error) {
	p.mu.Lock()
	barrier := p.inviteBarrier
	p.mu.Unlock()
	if barrier != nil {
		barrier()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence++
	id := fmt.Sprintf("invitation_browser_%d", p.sequence)
	invitation := auth.Invitation{
		ID:             id,
		Email:          email,
		OrganizationID: organization,
		State:          "pending",
		ExpiresAt:      time.Now().UTC().Truncate(time.Microsecond).Add(24 * time.Hour),
	}
	p.invitations[id] = invitation
	p.inviteRoles[id] = role
	return invitation, nil
}

func (p *browserHostedProvider) Invitation(_ context.Context, token string) (auth.Invitation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	invitation, ok := p.invitations[token]
	if !ok {
		return auth.Invitation{}, auth.ErrHostedIdentity
	}
	return invitation, nil
}

func (p *browserHostedProvider) AcceptInvitation(_ context.Context, id, user string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	invitation, ok := p.invitations[id]
	if !ok || invitation.State != "pending" {
		return auth.ErrHostedIdentity
	}
	invitation.State, invitation.AcceptedUserID = "accepted", user
	p.invitations[id] = invitation
	role := p.inviteRoles[id]
	if role == "" {
		role = "member"
	}
	member := auth.Membership{ID: "membership_" + user, UserID: user, OrganizationID: invitation.OrganizationID, Status: "active"}
	member.Role.Slug = role
	p.members[member.ID] = member
	return nil
}

func (p *browserHostedProvider) InvitationByID(ctx context.Context, id string) (auth.Invitation, error) {
	return p.Invitation(ctx, id)
}

func (p *browserHostedProvider) AcceptInvitationByID(ctx context.Context, id, user string) error {
	return p.AcceptInvitation(ctx, id, user)
}

func (p *browserHostedProvider) RevokeSession(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sessions, id)
	return nil
}

func (p *browserHostedProvider) HasUser(_ context.Context, email string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.emails[email], nil
}

func (*browserHostedProvider) VerifyAccess(context.Context, string) (auth.HostedAccess, error) {
	return auth.HostedAccess{}, auth.ErrHostedIdentity
}

func (*browserHostedProvider) RefreshAccess(context.Context, string, string) (auth.HostedAccess, auth.HostedTokens, error) {
	return auth.HostedAccess{}, auth.HostedTokens{}, auth.ErrHostedIdentity
}

func (p *browserHostedProvider) identity(subject, email, organization, support string) auth.Identity {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence++
	now := time.Now().UTC().Truncate(time.Second)
	sessionID := fmt.Sprintf("session_%s_%d", subject, p.sequence)
	hosted := &auth.HostedIdentity{
		Subject:        subject,
		OrganizationID: organization,
		SessionID:      sessionID,
		CreatedAt:      now,
		ExpiresAt:      now.Add(time.Hour),
		SupportActor:   support,
	}
	if support != "" {
		hosted.SupportReason = "customer-request"
	}
	p.sessions[sessionID] = *hosted
	return auth.Identity{Subject: subject, Email: email, EmailVerified: true, Hosted: hosted}
}

type browserHostedFixture struct {
	service        *hubserver.Service
	admin          *sql.DB
	repository     *postgres.Repository
	organization   tracker.OrganizationID
	clock          func() time.Time
	server         *httptest.Server
	provider       *browserHostedProvider
	cookies        map[string]*http.Cookie
	project        string
	privateProject string
}

func newBrowserHostedFixture(t *testing.T, allocated bool, configure ...func(*hubserver.Config)) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedFixtureServing(t, allocated, "org_browser_preview", configure...)
}

func newBrowserHostedFixtureServing(t *testing.T, allocated bool, organization string, configure ...func(*hubserver.Config)) *browserHostedFixture {
	t.Helper()
	server := &httptest.Server{URL: "https://browser.example.test"}
	base := server.URL
	provider := &browserHostedProvider{
		base:           base,
		organization:   auth.Organization{ID: "org_browser_provider", ExternalID: organization, Name: "Browser organization"},
		members:        make(map[string]auth.Membership),
		sessions:       make(map[string]auth.HostedIdentity),
		invitations:    make(map[string]auth.Invitation),
		inviteRoles:    make(map[string]string),
		authorizations: make(map[string]string),
		codes:          make(map[string]auth.Identity),
		emails:         make(map[string]bool),
		users:          make(map[string]auth.HostedUser),
	}
	legacyPlans := hostedplans.PilotPlans()
	cfg := hubserver.Config{
		InitialAdminToken: []byte(testHubAdminToken),
		Logger:            discardLogger(),
		RunDetails:        hubtest.NewDetails(),
		SecretKeys:        hubfixture.SecretKeys(t),
		Clock:             time.Now,
		Hosted: &hostedplans.HostedConfig{
			Plans:            &legacyPlans,
			OrganizationID:   organization,
			BootstrapSubject: "user_browser_owner",
			PublicURL:        base,
			Provider:         provider,
			StaffEmails:      []string{"staff@example.test", "support@example.test"},
			SupportActors:    []string{"support@example.test"},
			Directory:        []hostedplans.HostedDestination{{OrganizationID: organization, WorkOSOrganizationID: "org_browser_provider", PublicURL: base}},
		},
	}
	if allocated {
		cfg.Hosted.WorkOSOrganizationID = provider.organization.ID
	}
	for _, apply := range configure {
		apply(&cfg)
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
	orgID := tracker.OrganizationID(organization)
	fixture := &browserHostedFixture{
		service:      service,
		admin:        admin,
		repository:   repository,
		organization: orgID,
		clock:        cfg.Clock,
		server:       server,
		provider:     provider,
		cookies:      make(map[string]*http.Cookie),
	}
	members := accessmembers.New(accessmembers.Deps{Repository: repository, Organization: orgID, Now: cfg.Clock, GenerateToken: apikey.GenerateToken})
	for _, account := range []struct {
		name, user, email, role, support string
	}{
		{name: "owner", user: "user_browser_owner", email: "owner@example.test", role: "owner"},
		{name: "viewer", user: "user_browser_viewer", email: "viewer@example.test", role: "viewer"},
		{name: "staff", user: "user_browser_staff", email: "staff@example.test"},
		{name: "support-staff", user: "user_browser_support", email: "support@example.test"},
		{name: "support-viewer", user: "user_browser_viewer", email: "viewer@example.test", support: "support@example.test"},
		{name: "invitee", user: "user_browser_invitee", email: "invitee@example.test"},
		{name: "wrong-organization", user: "user_browser_owner", email: "owner@example.test"},
		{name: "revoked", user: "user_browser_viewer", email: "viewer@example.test"},
		{name: "expired", user: "user_browser_viewer", email: "viewer@example.test"},
	} {
		providerOrg := cfg.Hosted.WorkOSOrganizationID
		if allocated && (account.role != "" || account.support != "" || account.name == "revoked" || account.name == "expired") {
			providerOrg = provider.organization.ID
		}
		if account.name == "wrong-organization" {
			providerOrg = "org_browser_other"
		}
		identity := provider.identity(account.user, account.email, providerOrg, account.support)
		if account.name != "invitee" {
			provider.emails[account.email] = true
		}
		if allocated && account.role != "" {
			membership, err := provider.CreateMembership(t.Context(), account.user, providerOrg, account.role)
			if err != nil {
				t.Fatal(err)
			}
			if err := members.Publish(t.Context(), identity, membership, ""); err != nil {
				t.Fatal(err)
			}
		}
		token, expiresAt := seedHostedSession(t, repository, orgID, cfg.Clock, identity)
		fixture.cookies[account.name] = &http.Cookie{Name: hostedCookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: expiresAt}
		if account.name == "revoked" {
			if err := provider.RevokeSession(t.Context(), identity.Hosted.SessionID); err != nil {
				t.Fatal(err)
			}
		}
		if account.name == "expired" {
			provider.mu.Lock()
			identity.Hosted.ExpiresAt = time.Now().Add(-time.Second)
			provider.sessions[identity.Hosted.SessionID] = *identity.Hosted
			provider.mu.Unlock()
		}
	}
	if allocated {
		fixture.project = fixture.createProject(t, "Browser collaboration")
		fixture.privateProject = fixture.createProject(t, "Owner private project")
		seedProjectPolicy(t, repository, cfg.RunDetails, orgID, tracker.ProjectID(fixture.project), cfg.Clock())
		seedProjectPolicy(t, repository, cfg.RunDetails, orgID, tracker.ProjectID(fixture.privateProject), cfg.Clock())
		response := fixture.form(t, "owner", "/organization/grants", url.Values{"user": {"user_browser_viewer"}, "project": {fixture.project}})
		requireStatus(t, response, http.StatusSeeOther)
		payload, err := json.Marshal(tracker.CreateIssue{
			Mutation: tracker.Mutation{IdempotencyKey: "browser-preview-issue"},
			Title:    "Review the invitation flow",
			Body:     "Browser fixture private body" + issueContractTestSections,
			State:    "Todo",
		})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, base+"/api/v2/organizations/"+organization+"/projects/"+fixture.project+"/work-items", strings.NewReader(string(payload)))
		request.Header.Set("Content-Type", "application/json")
		cookie := fixture.cookies["owner"]
		request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
		request.AddCookie(cookie)
		response = httptest.NewRecorder()
		service.Handler().ServeHTTP(response, request)
		requireStatus(t, response, http.StatusOK)
	}
	return fixture
}

func seedHostedSession(t *testing.T, repository tenantstore.Repository, organization tracker.OrganizationID, clock func() time.Time, identity auth.Identity) (string, time.Time) {
	t.Helper()
	token, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	now := clock().UTC()
	expires := now.Add(hostedSessionTTL)
	if identity.Hosted.ExpiresAt.Before(expires) {
		expires = identity.Hosted.ExpiresAt
	}
	hosted := identity.Hosted
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessSession(t.Context(), accessstore.Session{
			OrganizationID:         organization,
			Hash:                   apikey.HashToken(token),
			Email:                  strings.ToLower(strings.TrimSpace(identity.Email)),
			Subject:                hosted.Subject,
			ProviderOrganizationID: hosted.OrganizationID,
			SessionID:              hosted.SessionID,
			IdentityCreatedAt:      hosted.CreatedAt,
			IdentityExpiresAt:      hosted.ExpiresAt,
			SupportActor:           hosted.SupportActor,
			SupportReason:          hosted.SupportReason,
			CreatedAt:              now,
			ExpiresAt:              expires,
		})
	}); err != nil {
		t.Fatal(err)
	}
	return token, expires
}

func seedProjectPolicy(t *testing.T, repository tenantstore.Repository, details attachment.DetailStore, organization tracker.OrganizationID, projectID tracker.ProjectID, now time.Time) {
	t.Helper()
	var project corestore.Project
	if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		project, err = r.Project(t.Context(), projectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hubtest.Policy(t, repository, details, tracker.NativeProject{
		ID:             project.ID,
		OrganizationID: project.OrganizationID,
		Name:           project.Name,
	}, hubtest.PolicyOptions{Now: now})
}

func (f *browserHostedFixture) createProject(t *testing.T, name string) string {
	t.Helper()
	response := f.form(t, "owner", "/projects", url.Values{"name": {name}, "grant_access": {"true"}})
	requireStatus(t, response, http.StatusSeeOther)
	location := response.Header().Get("Location")
	if !strings.HasPrefix(location, "/projects/") {
		t.Fatalf("create project location = %q", location)
	}
	return strings.TrimPrefix(location, "/projects/")
}

func (f *browserHostedFixture) form(t *testing.T, account, path string, values url.Values) *httptest.ResponseRecorder {
	t.Helper()
	cookie := f.cookies[account]
	if cookie == nil {
		t.Fatal("account session cookie is missing")
	}
	values.Set("csrf", hostedCSRF(cookie.Value))
	request := httptest.NewRequest(http.MethodPost, f.server.URL+path, strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", f.server.URL)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func (f *browserHostedFixture) api(t *testing.T, account, method, path string, body any, status int) *httptest.ResponseRecorder {
	t.Helper()
	cookie := f.cookies[account]
	if cookie == nil {
		t.Fatal("account session cookie is missing")
	}
	var encoded []byte
	var err error
	if body != nil {
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	var reader io.Reader
	if encoded != nil {
		reader = bytes.NewReader(encoded)
	}
	request := httptest.NewRequest(method, f.server.URL+path, reader)
	if encoded != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Origin", f.server.URL)
	request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	requireStatus(t, response, status)
	return response
}

func (f *browserHostedFixture) rawAPI(t *testing.T, account, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, f.server.URL+path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func (f *browserHostedFixture) page(t *testing.T, account, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, f.server.URL+path, nil)
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

type hostedSharedFixture struct {
	*hubfixture.Hosted
	key ed25519.PrivateKey
}

type hostedSharedRequest struct {
	headers  map[string]string
	user     *hubfixture.HostedUser
	kind     string
	method   string
	target   string
	body     string
	csrf     string
	bearer   string
	cookie   string
	form     bool
	unsigned bool
	signer   ed25519.PrivateKey
	mutate   func(*cloudassert.Claims)
}

func hostedSharedKey(seed byte) ed25519.PrivateKey {
	value := make([]byte, ed25519.SeedSize)
	for i := range value {
		value[i] = seed
	}
	return ed25519.NewKeyFromSeed(value)
}

func hostedSharedTestConfig(provider auth.HostedProvider, key ed25519.PrivateKey, generation int64) hubfixture.Config {
	legacyPlans := hostedplans.PilotPlans()
	return hubfixture.Config{Hosted: &hostedplans.HostedConfig{
		Plans:                &legacyPlans,
		OrganizationID:       "org_security",
		WorkOSOrganizationID: "org_provider",
		BootstrapSubject:     "user_owner",
		PublicURL:            "https://hub.example.test",
		StaffEmails:          []string{"staff@example.test", "support@example.test"},
		SupportActors:        []string{"support@example.test"},
		Provider:             provider,
		SharedEntry:          &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, Generation: generation},
	}}
}

func newHostedSharedFixture(t *testing.T, configure ...func(*hubfixture.Config)) hostedSharedFixture {
	t.Helper()
	key := hostedSharedKey(7)
	provider := hubfixture.NewHostedProvider()
	cfg := hostedSharedTestConfig(provider, key, 1)
	for _, apply := range configure {
		apply(&cfg)
	}
	h := hubfixture.OpenHosted(t, cfg)
	project := tracker.ProjectID("prj_security")
	h.SeedProject(t, project, "private-project-sentinel")
	h.Project = project
	h.Base = hubfixture.ProjectBase(h.Primary, project)
	return hostedSharedFixture{Hosted: h, key: key}
}

func (f hostedSharedFixture) accessRole(subject string) string {
	f.Provider.Mu.Lock()
	defer f.Provider.Mu.Unlock()
	for _, member := range f.Provider.Members {
		if member.UserID == subject && member.Status == "active" {
			return member.Role.Slug
		}
	}
	return "member"
}

func (f hostedSharedFixture) claims(user *hubfixture.HostedUser, kind, method, target string, body []byte) cloudassert.Claims {
	now := time.Now()
	id, _ := cloudassert.NewID()
	claims := cloudassert.Claims{
		Issuer:     "entry",
		Audience:   "org_security",
		Generation: 1,
		Kind:       kind,
		Method:     method,
		Path:       target,
		BodyDigest: cloudassert.BodyDigest(body),
		IssuedAt:   now,
		ExpiresAt:  now.Add(20 * time.Second),
		ID:         id,
	}
	if user != nil && kind == cloudassert.KindBrowser {
		hosted := user.Identity.Hosted
		claims.Subject, claims.Email, claims.ProviderOrganization, claims.ProviderSession = hosted.Subject, user.Identity.Email, hosted.OrganizationID, hosted.SessionID
		claims.SessionCreatedAt, claims.SessionExpiresAt = hosted.CreatedAt, hosted.ExpiresAt
		claims.SupportActor, claims.SupportReason = hosted.SupportActor, hosted.SupportReason
		claims.Role, claims.AccessExpiresAt = f.accessRole(hosted.Subject), now.Add(5*time.Minute)
		claims.Binding = cloudassert.AuthorizationBinding("shared-"+hosted.Subject, "org_security", hosted.SessionID)
		claims.CSRF = cloudassert.CSRFToken("shared-"+hosted.Subject, "org_security")
	}
	if user != nil && kind == cloudassert.KindService {
		claims.Subject, claims.Email, claims.ProviderSession = user.Identity.Subject, user.Identity.Email, user.Identity.Hosted.SessionID
	}
	return claims
}

func (f hostedSharedFixture) serve(t *testing.T, r hostedSharedRequest) *httptest.ResponseRecorder {
	t.Helper()
	if r.method == "" {
		r.method = http.MethodGet
	}
	if r.kind == "" {
		r.kind = cloudassert.KindBrowser
	}
	request := httptest.NewRequest(r.method, r.target, strings.NewReader(r.body))
	if r.body != "" {
		if r.form {
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			request.Header.Set("Content-Type", "application/json")
		}
	}
	if r.csrf != "" {
		request.Header.Set("X-CSRF-Token", r.csrf)
	}
	if r.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	if r.cookie != "" {
		request.AddCookie(&http.Cookie{Name: hostedCookie, Value: r.cookie})
	}
	for name, value := range r.headers {
		request.Header.Set(name, value)
	}
	if !r.unsigned {
		claims := f.claims(r.user, r.kind, r.method, r.target, []byte(r.body))
		if r.mutate != nil {
			r.mutate(&claims)
		}
		key := r.signer
		if len(key) == 0 {
			key = f.key
		}
		header, err := cloudassert.Sign(key, claims)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(cloudassert.Header, header)
	}
	response := httptest.NewRecorder()
	f.Handler().ServeHTTP(response, request)
	return response
}

func (f hostedSharedFixture) member(t *testing.T, name, role, grant string, subjects ...string) hubfixture.HostedUser {
	t.Helper()
	subject := "user_" + name
	if len(subjects) > 0 {
		subject = subjects[0]
	}
	now := time.Now().UTC()
	identity := auth.Identity{
		Subject:       subject,
		Email:         name + "@example.test",
		EmailVerified: true,
		Hosted: &auth.HostedIdentity{
			Subject:        subject,
			OrganizationID: "org_provider",
			SessionID:      "session_" + name,
			CreatedAt:      now,
			ExpiresAt:      now.Add(time.Hour),
		},
	}
	f.Provider.AddSession(*identity.Hosted)
	membership, err := f.Provider.CreateMembership(t.Context(), subject, "org_provider", role)
	if err != nil {
		t.Fatal(err)
	}
	f.AddMember(t, identity, membership)
	user := hubfixture.HostedUser{Identity: identity}
	if grant != "" {
		f.Grant(t, user, f.Project, grant == "write", false)
	}
	return user
}
