package hubserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/genkitbackend"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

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
	invitation := auth.Invitation{ID: fmt.Sprintf("invitation_browser_%d", p.sequence), Email: email, OrganizationID: organization, State: "pending", ExpiresAt: time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)}
	p.invitations[invitation.ID], p.inviteRoles[invitation.ID] = invitation, role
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

func (p *browserHostedProvider) AcceptInvitation(_ context.Context, token, user string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	invitation, ok := p.invitations[token]
	if !ok || invitation.State != "pending" {
		return auth.ErrHostedIdentity
	}
	invitation.State, invitation.AcceptedUserID = "accepted", user
	p.invitations[token] = invitation
	member := auth.Membership{ID: "membership_" + user, UserID: user, OrganizationID: invitation.OrganizationID, Status: "active"}
	member.Role.Slug = p.inviteRoles[token]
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

func (p *browserHostedProvider) identity(user, email, organization, support string) auth.Identity {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence++
	if p.users == nil {
		p.users = map[string]auth.HostedUser{}
	}
	p.users[user] = auth.HostedUser{ID: user, Email: email}
	now := time.Now().UTC()
	hosted := auth.HostedIdentity{Subject: user, OrganizationID: organization, SessionID: fmt.Sprintf("session_browser_%d", p.sequence), CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(browserHostedPreviewLifetime), SupportActor: support}
	if support != "" {
		hosted.SupportReason = "customer-request"
	}
	p.sessions[hosted.SessionID] = hosted
	return auth.Identity{Subject: user, Email: email, EmailVerified: true, Hosted: &hosted}
}

type browserHostedFixture struct {
	service        *Service
	server         *httptest.Server
	provider       *browserHostedProvider
	cookies        map[string]*http.Cookie
	project        string
	privateProject string
	conversation   string
	workItem       string
	workerChat     string
	workerItem     string
	chatOrigin     bool
	stop           chan struct{}
	stopOnce       sync.Once
}

// browserHostedPreviewLifetime bounds a preview the browser suite never
// stopped. It outlasts the browser job so a long serial spec ends through
// POST /__preview/stop, not this timer.
const browserHostedPreviewLifetime = 20 * time.Minute

func browserHostedSession(t *testing.T, service *Service, identity auth.Identity) (string, auth.Session) {
	t.Helper()
	if identity.Hosted.OrganizationID == service.config.Hosted.WorkOSOrganizationID {
		token, session, err := service.hostedSessions.CreateIdentitySession(t.Context(), identity)
		if err != nil {
			t.Fatal(err)
		}
		return token, session
	}
	token, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	hosted := identity.Hosted
	session := auth.Session{Email: identity.Email, Identity: hosted, ExpiresAt: hosted.ExpiresAt}
	organization := service.accessOrganization()
	if err := service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
		return writer.CreateAccessSession(t.Context(), accessstore.Session{OrganizationID: organization, Hash: apikey.HashToken(token), Email: identity.Email, Subject: hosted.Subject, ProviderOrganizationID: hosted.OrganizationID, SessionID: hosted.SessionID, IdentityCreatedAt: hosted.CreatedAt, IdentityExpiresAt: hosted.ExpiresAt, SupportActor: hosted.SupportActor, SupportReason: hosted.SupportReason, CreatedAt: service.config.Clock(), ExpiresAt: session.ExpiresAt})
	}); err != nil {
		t.Fatal(err)
	}
	return token, session
}

func hostedPostgresConfig(t *testing.T, cfg Config) Config {
	t.Helper()
	if cfg.Postgres != nil || cfg.TenantRepository != nil {
		return cfg
	}
	if cfg.SecretKeys == nil {
		cfg.SecretKeys = secretTestKeys(t, "1", "1")
	}
	admin := postgresStartupTemplate.Database(t)
	cfg.DatabaseBackend = DatabasePostgres

	defaults := startupConfig(startupConnection(t, admin, "detent_runtime_v2", ""))
	cfg.Postgres = defaults.Postgres
	if cfg.Clock != nil {
		cfg.Postgres.LeaseClock = cfg.Normalized().Clock
	}
	if len(cfg.InitialAdminToken) == 0 {
		cfg.InitialAdminToken = []byte(testHubAdminToken)
	}
	normalized := cfg.Normalized()
	now := normalized.Clock()
	store, err := openDatabase(t.Context(), normalized)
	if err != nil {
		t.Fatal(err)
	}
	repository := store.postgres
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	projectRecordDatabases.Store(cfg.Postgres.Connection.Database, admin)
	t.Cleanup(func() { projectRecordDatabases.Delete(cfg.Postgres.Connection.Database) })
	organization := tracker.OrganizationID(cfg.Hosted.OrganizationID)
	deployment, generation := cfg.Hosted.Deployment()
	cursorKey := []byte(strings.Repeat("k", 32))
	cursorEnvelope, err := cfg.SecretKeys.Seal(cursorKey, accessstore.SecretAAD(organization, "", accessstore.NativeCursorKeyKind))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: organization, Name: "Example organization", Slug: "local-organization", CreatedAt: now}); err != nil {
			return err
		}
		if err := w.AddAccessOrganizationSlug(t.Context(), "local-organization"); err != nil {
			return err
		}
		if err := w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: organization, ProviderID: cfg.Hosted.WorkOSOrganizationID, BootstrapSubject: cfg.Hosted.BootstrapSubject, Deployment: deployment, PublicURL: cfg.Hosted.PublicURL, AllocationGeneration: generation}); err != nil {
			return err
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "test_hub_admin", Name: "Example administrator", Hash: apikey.HashToken(string(cfg.InitialAdminToken)), Scope: "admin", CreatedAt: now, UpdatedAt: now, KeyScope: "admin", ProjectAccess: "all", Kind: "service"}); err != nil {
			return err
		}
		if err := w.CreateHubIdentity(t.Context(), accessstore.HubIdentity{OrganizationID: organization, ID: hubapi.NewID("hub"), CursorKey: cursorKey}); err != nil {
			return err
		}
		return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Envelope: cursorEnvelope, UpdatedAt: now}, accessstore.SecretAudit{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Actor: "fixture", Event: "create", KeyVersion: cursorEnvelope.Version, RecordedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newBrowserHostedFixture(t *testing.T, allocated bool) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedOrganizationFixture(t, allocated, "org_browser_preview")
}

func newBrowserHostedOrganizationFixture(t *testing.T, allocated bool, organization string, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedFixtureServing(t, allocated, organization, true, configure...)
}

func newPostgresBrowserHostedFixture(t *testing.T, allocated bool) *browserHostedFixture {
	t.Helper()
	return newPostgresBrowserHostedOrganizationFixture(t, allocated, "org_browser_preview")
}

func newPostgresBrowserHostedOrganizationFixture(t *testing.T, allocated bool, organization string, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	return newPostgresBrowserHostedFixtureServing(t, allocated, organization, true, configure...)
}

func newPostgresBrowserHostedFixtureServing(t *testing.T, allocated bool, organization string, listen bool, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedFixtureBackend(t, allocated, organization, listen, configure...)
}

func newBrowserHostedFixtureServing(t *testing.T, allocated bool, organization string, listen bool, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedFixtureBackend(t, allocated, organization, listen, configure...)
}

func newBrowserHostedFixtureBackend(t *testing.T, allocated bool, organization string, listen bool, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	return newBrowserHostedFixtureBackendWithService(t, allocated, organization, listen, openHostedPostgresService, configure...)
}

func newBrowserHostedFixtureBackendWithService(t *testing.T, allocated bool, organization string, listen bool, open func(*testing.T, Config) *Service, configure ...func(*Config)) *browserHostedFixture {
	t.Helper()
	server := &httptest.Server{URL: "https://browser.example.test"}
	base := server.URL
	if listen {
		server = httptest.NewUnstartedServer(http.NotFoundHandler())
		base = "http://" + server.Listener.Addr().String()
	}
	provider := &browserHostedProvider{
		base: base, organization: auth.Organization{ID: "org_browser_provider", ExternalID: organization, Name: "Browser organization"},
		members: make(map[string]auth.Membership), sessions: make(map[string]auth.HostedIdentity), invitations: make(map[string]auth.Invitation), inviteRoles: make(map[string]string), authorizations: make(map[string]string), codes: make(map[string]auth.Identity),
	}
	legacyPlans := hostedplans.PilotPlans()
	cfg := Config{Content: (&changeObjectFixture{}).call, InitialAdminToken: []byte(testHubAdminToken), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Hosted: &hostedplans.HostedConfig{
		Plans: &legacyPlans, OrganizationID: organization, BootstrapSubject: "user_browser_owner", PublicURL: base, Provider: provider,
		StaffEmails: []string{"staff@example.test", "support@example.test"}, SupportActors: []string{"support@example.test"},
		Directory: []hostedplans.HostedDestination{{OrganizationID: organization, WorkOSOrganizationID: "org_browser_provider", PublicURL: base}},
	}}
	if allocated {
		cfg.Hosted.WorkOSOrganizationID = provider.organization.ID
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	service := open(t, cfg)
	fixture := &browserHostedFixture{service: service, server: server, provider: provider, cookies: make(map[string]*http.Cookie), stop: make(chan struct{})}
	accounts := make(map[string]auth.Identity)
	t.Cleanup(func() {
		if listen {
			fixture.server.CloseClientConnections()
			fixture.server.Close()
		}
	})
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
		organization := service.config.Hosted.WorkOSOrganizationID
		if allocated && (account.role != "" || account.support != "" || account.name == "revoked" || account.name == "expired") {
			organization = provider.organization.ID
		}
		if account.name == "wrong-organization" {
			organization = "org_browser_other"
		}
		identity := provider.identity(account.user, account.email, organization, account.support)
		accounts[account.name] = identity
		if provider.emails == nil {
			provider.emails = map[string]bool{}
		}
		if account.name != "invitee" {
			provider.emails[account.email] = true
		}
		if allocated && account.role != "" {
			membership, err := provider.CreateMembership(t.Context(), account.user, organization, account.role)
			if err != nil {
				t.Fatal(err)
			}
			if account.name == "owner" {
				err = service.bootstrapHostedMember(t.Context(), identity)
			} else {
				err = service.addHostedMember(t.Context(), identity, membership)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		token, session := browserHostedSession(t, service, identity)
		if account.name == "wrong-organization" {
			verified, err := service.hostedSessions.Authenticate(t.Context(), token)
			if err != nil || verified.Identity == nil || verified.Identity.OrganizationID != organization {
				t.Fatalf("foreign organization session identity=%+v error=%v", verified.Identity, err)
			}
		}
		fixture.cookies[account.name] = &http.Cookie{Name: hostedCookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: session.ExpiresAt}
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__preview/account/{account}", func(w http.ResponseWriter, r *http.Request) {
		cookie, ok := fixture.cookies[r.PathValue("account")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.SetCookie(w, cookie)
		http.SetCookie(w, &http.Cookie{Name: "detent_preview_account", Value: r.PathValue("account"), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/organization", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /__preview/authorize", func(w http.ResponseWriter, r *http.Request) {
		state := r.URL.Query().Get("state")
		provider.mu.Lock()
		organization := provider.organization.ID
		provider.mu.Unlock()
		account := "owner"
		if cookie, err := r.Cookie("detent_preview_account"); err == nil {
			account = cookie.Value
		}
		selected, ok := accounts[account]
		if !ok || selected.Hosted == nil {
			http.NotFound(w, r)
			return
		}
		identity := provider.identity(selected.Subject, selected.Email, organization, selected.Hosted.SupportActor)
		provider.mu.Lock()
		code := "code_" + identity.Hosted.SessionID
		provider.codes[code] = identity
		provider.mu.Unlock()
		http.Redirect(w, r, "/auth/oidc/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), http.StatusSeeOther)
	})
	mux.HandleFunc("POST /__preview/stop", func(w http.ResponseWriter, _ *http.Request) {
		fixture.stopOnce.Do(func() { close(fixture.stop) })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /__preview/attachments", func(w http.ResponseWriter, r *http.Request) {
		var metadata attachment.Metadata
		if err := json.NewDecoder(r.Body).Decode(&metadata); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if metadata.SHA256 == "" {
			metadata.SHA256 = strings.TrimPrefix(artifact.Digest([]byte(metadata.ID)), "sha256:")
		}
		if metadata.CreatedAt.IsZero() {
			metadata.CreatedAt = service.config.Clock().UTC()
		}
		if err := service.config.TenantRepository.WriteTenant(r.Context(), service.accessOrganization(), corestore.Serving, func(tx tenantstore.Writer) error {
			if metadata.Uploader == "" {
				members, err := tx.AccessMembers(r.Context(), "", 20)
				if err != nil {
					return err
				}
				for _, member := range members {
					if member.UserID == accounts["owner"].Subject && member.PrincipalID != "" {
						metadata.Uploader = member.PrincipalID
						break
					}
				}
			}
			return tx.CreateAttachment(r.Context(), attachmentstore.Record{OrganizationID: service.accessOrganization(), Kind: "attachment", Metadata: metadata})
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /__preview/invitations", func(w http.ResponseWriter, _ *http.Request) {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(provider.invitations); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST /__preview/invite/{state}", func(w http.ResponseWriter, r *http.Request) {
		state := r.PathValue("state")
		invited := accounts["invitee"]
		invitation, err := provider.Invite(r.Context(), provider.organization.ID, invited.Email, "member", accounts["owner"].Subject)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		provider.mu.Lock()
		provider.emails[invited.Email] = state != "new"
		switch state {
		case "expired":
			invitation.ExpiresAt = time.Now().Add(-time.Hour)
		case "used":
			invitation.State, invitation.AcceptedUserID = "accepted", invited.Subject
		}
		provider.invitations[invitation.ID] = invitation
		provider.mu.Unlock()
		if err := service.config.TenantRepository.WriteTenant(r.Context(), service.accessOrganization(), corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessInvitation(r.Context(), accessstore.Invitation{OrganizationID: service.accessOrganization(), ID: invitation.ID, Email: invited.Email, Role: "member", CreatedAt: service.config.Clock(), ExpiresAt: invitation.ExpiresAt})
		}); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]string{"url": base + "/invite?invitation_token=" + invitation.ID}); err != nil {
			t.Error(err)
		}
	})
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.service.Handler().ServeHTTP(w, r)
	}))
	if listen {
		server.Config.Handler = mux
		server.Start()
	}
	if allocated {
		fixture.project = fixture.createProject(t, "Browser collaboration")
		fixture.privateProject = fixture.createProject(t, "Owner private project")
		seedNativeFixturePolicy(t, service, organization+"/"+fixture.project)
		seedNativeFixturePolicy(t, service, organization+"/"+fixture.privateProject)
		response := fixture.form(t, "owner", "/organization/grants", url.Values{"user": {"user_browser_viewer"}, "project": {fixture.project}})
		browserHostedStatus(t, response, http.StatusSeeOther)
		payload, err := json.Marshal(tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "browser-preview-issue"}, Title: "Review the invitation flow", Body: "Browser fixture private body" + issueContractTestSections, State: "Todo"})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, base+"/api/v2/organizations/"+organization+"/projects/"+fixture.project+"/work-items", strings.NewReader(string(payload)))
		request.Header.Set("Content-Type", "application/json")
		cookie := fixture.cookies["owner"]
		if cookie == nil {
			t.Fatal("owner session cookie is missing")
		}
		request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
		request.AddCookie(cookie)
		response = httptest.NewRecorder()
		service.Handler().ServeHTTP(response, request)
		browserHostedStatus(t, response, http.StatusOK)
	}
	return fixture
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

func (f *browserHostedFixture) createProject(t *testing.T, name string) string {
	t.Helper()
	response := f.form(t, "owner", "/projects", url.Values{"name": {name}, "grant_access": {"true"}})
	browserHostedStatus(t, response, http.StatusSeeOther)
	project := strings.TrimPrefix(response.Header().Get("Location"), "/projects/")
	if !strings.HasPrefix(project, "prj_") {
		t.Fatal("project form returned an invalid project location")
	}
	seedNativeFixturePolicy(t, f.service, f.service.config.Hosted.OrganizationID+"/"+project)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), tracker.OrganizationID(f.service.config.Hosted.OrganizationID), corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), tracker.ProjectID(project))
		if err != nil {
			return err
		}
		record.Settings.DuplicateChallenge = false
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	return project
}

func browserHostedStatus(t *testing.T, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status = %d, want %d: %s", response.Code, status, response.Body.String())
	}
}

func TestHostedBrowserHTTPPages(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedOrganizationFixture(t, true, "org_browser_preview", withAppClientFS(appClientBundle()))
	tests := []struct {
		name, account, path, contains, excludes string
		status                                  int
	}{
		{name: "login", path: "/login", status: http.StatusOK, contains: "<div id=\"root\"></div>"},
		{name: "owner organization", account: "owner", path: "/organization", status: http.StatusOK, contains: "Members and invitations"},
		{name: "viewer organization", account: "viewer", path: "/organization", status: http.StatusOK, contains: "Browser collaboration", excludes: "Owner private project"},
		{name: "ordinary staff", account: "staff", path: "/organization", status: http.StatusOK, contains: "Staff access is limited", excludes: "Browser collaboration"},
		{name: "support viewer", account: "support-viewer", path: "/organization", status: http.StatusOK, contains: "Exit support session"},
		{name: "wrong organization", account: "wrong-organization", path: "/organization", status: http.StatusOK, contains: "Create or join an organization", excludes: "Browser collaboration"},
		{name: "support entry", account: "support-staff", path: "/support", status: http.StatusOK, contains: "Start support sign-in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := f.page(t, tt.account, tt.path)
			browserHostedStatus(t, response, tt.status)
			html := response.Body.String()
			if tt.contains != "" && !strings.Contains(html, tt.contains) {
				t.Errorf("page missing %q", tt.contains)
			}
			if tt.excludes != "" && strings.Contains(html, tt.excludes) {
				t.Errorf("page contains forbidden %q", tt.excludes)
			}
			for _, forbidden := range []string{`sse-connect`, `hx-get`, `/api/v1/`, `chat-panel`} {
				if strings.Contains(html, forbidden) {
					t.Errorf("hosted response includes %q", forbidden)
				}
			}
			wantCache := "no-store"
			if tt.name == "login" {
				wantCache = "no-cache"
			}
			if response.Header().Get("Cache-Control") != wantCache {
				t.Error("hosted page is cacheable")
			}
		})
	}
}

func TestHostedBrowserHTTPForms(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	tests := []struct {
		name, account, path string
		values              url.Values
		status              int
	}{
		{name: "project requires explicit access", account: "owner", path: "/projects", values: url.Values{"name": {"Unapproved project"}}, status: http.StatusUnprocessableEntity},
		{name: "viewer cannot create", account: "viewer", path: "/projects", values: url.Values{"name": {"Viewer project"}, "grant_access": {"true"}}, status: http.StatusForbidden},
		{name: "owner creates project", account: "owner", path: "/projects", values: url.Values{"name": {"Form project"}, "grant_access": {"true"}}, status: http.StatusSeeOther},
		{name: "owner invites member", account: "owner", path: "/organization/invite", values: url.Values{"email": {"invitee@example.test"}, "role": {"viewer"}}, status: http.StatusSeeOther},
		{name: "staff cannot invite", account: "staff", path: "/organization/invite", values: url.Values{"email": {"other@example.test"}, "role": {"member"}}, status: http.StatusForbidden},
		{name: "wrong organization cannot switch", account: "viewer", path: "/organization/switch", values: url.Values{"organization": {"org_unknown"}}, status: http.StatusForbidden},
		{name: "authorized support starts", account: "support-staff", path: "/support/start", values: url.Values{}, status: http.StatusOK},
		{name: "ordinary staff cannot impersonate", account: "staff", path: "/support/start", values: url.Values{}, status: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := f.form(t, tt.account, tt.path, tt.values)
			browserHostedStatus(t, response, tt.status)
		})
	}
}

func TestHostedBrowserFirstOrganization(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, false)
	response := f.page(t, "owner", "/organization")
	browserHostedStatus(t, response, http.StatusOK)
	for _, expected := range []string{`action="/organization/create"`, `Ask an owner to send you an invitation.`} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("onboarding missing %q", expected)
		}
	}
	response = f.form(t, "owner", "/organization/create", url.Values{"name": {"New browser organization"}})
	browserHostedStatus(t, response, http.StatusSeeOther)
	var organization, role string
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(r tenantstore.Reader) error {
		tenant, err := r.AccessTenant(t.Context())
		if err != nil {
			return err
		}
		member, err := r.AccessMember(t.Context(), "user_browser_owner")
		organization, role = tenant.ProviderID, member.Role
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if organization != "org_browser_provider" || role != "owner" || response.Header().Get("Location") != "/auth/oidc/start" {
		t.Fatalf("organization creation = organization %q, role %q, location %q", organization, role, response.Header().Get("Location"))
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(f.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(base, []*http.Cookie{f.cookies["owner"]})
	client := f.server.Client()
	client.Jar = jar
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.server.URL+"/auth/oidc/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(result.Body)
	closeErr := result.Body.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read sign-in response: %v; close: %v", readErr, closeErr)
	}
	if result.StatusCode != http.StatusOK || result.Request.URL.Path != "/organization" || !strings.Contains(string(body), "New browser organization") || !strings.Contains(string(body), `action="/projects"`) {
		t.Fatalf("first sign-in after organization creation failed: status %d, path %s, body %s", result.StatusCode, result.Request.URL.Path, body)
	}
	for _, cookie := range jar.Cookies(base) {
		if cookie.Name == hostedCookie {
			f.cookies["owner"] = cookie
		}
	}
	project := f.createProject(t, "First browser project")
	response = f.page(t, "owner", "/api/v2/organizations/org_browser_preview/projects")
	browserHostedStatus(t, response, http.StatusOK)
	if !strings.Contains(response.Body.String(), `"id":"`+project+`"`) {
		t.Error("new project is not listed for its creator")
	}
}

func TestHostedBrowserProviderAccountSelection(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	base, err := url.Parse(f.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"owner", "viewer"} {
		t.Run(account, func(t *testing.T) {
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			client := f.server.Client()
			client.Jar = jar
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.server.URL+"/__preview/account/"+account, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			jar.SetCookies(base, []*http.Cookie{{Name: hostedCookie, Value: "invalid-preview-session", Path: "/"}})
			request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, f.server.URL+"/auth/oidc/start", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err = client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("sign-in status = %d", response.StatusCode)
			}
			for _, cookie := range jar.Cookies(base) {
				if cookie.Name != hostedCookie {
					continue
				}
				session, err := f.service.hostedSessions.Authenticate(t.Context(), cookie.Value)
				if err != nil || session.Identity == nil || session.Identity.Subject != "user_browser_"+account {
					t.Fatalf("provider selected another account: %+v, %v", session, err)
				}
				return
			}
			t.Fatal("sign-in cookie missing")
		})
	}
}

func browserPreviewConfig(cfg *Config) {
	cfg.Content = (&changeObjectFixture{}).call
	if os.Getenv("DETENT_HOSTED_BROWSER_RUNNER_CAPACITY") != "" {
		plans := hostedplans.PilotPlans()
		plan := plans.Plans[0]
		plan.ID = "browser_capacity"
		plan.Allowances["concurrent_work"] = 16
		plans.Plans, plans.Base = []hostedplans.HostedPlan{plan}, plan.PlanReference
		cfg.Hosted.Plans = &plans
	}
	cfg.Conversation = &ConversationConfig{Enabled: true, Backend: newFakeCoordinatorBackend(), Model: genkitbackend.Model, ReasoningEffort: "low", ArchiveContents: &conversationContentFixture{}}
	cfg.Usage = &UsageConfig{Currency: "USD", Prices: map[string]UsagePrice{
		"gpt-6-astra":   {Input: 1.25, CachedInput: 0.125, Output: 10},
		"claude-opus-5": {Input: 5, CachedInput: 0.5, Output: 25},
	}}
}

func (f *browserHostedFixture) seedPreview(t *testing.T) {
	t.Helper()
	if os.Getenv("DETENT_HOSTED_BROWSER_UNSIGNED_MEMBER") != "" {
		user := auth.HostedUser{ID: "user_browser_unsigned", Email: "unsigned@example.test", Name: "Unsigned Member"}
		f.provider.users[user.ID] = user
		if _, err := f.provider.CreateMembership(t.Context(), user.ID, f.provider.organization.ID, "member"); err != nil {
			t.Fatal(err)
		}
	}
	f.seedConversation(t)
}

func (f *browserHostedFixture) seedConversation(t *testing.T) {
	t.Helper()
	base := browserHostedOrganizationBase + "/projects/" + f.project
	var created struct {
		Conversation struct {
			ID string `json:"id"`
		} `json:"conversation"`
	}
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, base+"/conversations", map[string]any{
		"key":   "browser-preview-conversation",
		"title": "Lease renewal under load",
	}, http.StatusCreated), &created)
	f.conversation = created.Conversation.ID
	if f.conversation == "" {
		t.Fatal("created conversation has no id")
	}
	var linked struct {
		Issue struct {
			ID string `json:"id"`
		} `json:"issue"`
	}
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, base+"/conversations/"+f.conversation+"/link", map[string]any{
		"key":           "browser-preview-link",
		"share_history": true,
		"issue": map[string]any{
			"title":       "Renew the lease before the handoff completes",
			"description": "Move the lease renewal behind the handoff acknowledgement." + issueContractTestSections,
		},
	}, http.StatusOK), &linked)
	f.workItem = linked.Issue.ID
	if f.workItem == "" {
		t.Fatal("linked issue has no work item id")
	}
	f.api(t, "owner", http.MethodPost, base+"/conversations/"+f.conversation+"/commands", map[string]any{
		"key": "browser-preview-message", "kind": "message", "text": "Why does the lease lapse under load?",
	}, http.StatusOK)
	if !f.chatOrigin && os.Getenv("DETENT_HOSTED_BROWSER_CHAT_ORIGIN") == "" {
		return
	}
	var issue tracker.NativeIssue
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, base+"/work-items", tracker.CreateIssue{Body: nativeContractTestBody,
		Mutation: tracker.Mutation{IdempotencyKey: "browser-worker-issue"}, Title: "Runner session isolation", State: "Todo",
	}, http.StatusOK), &issue)
	var owner, existing conversationstore.Conversation
	principal := ""
	found := false
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		owner, err = r.Conversation(t.Context(), tracker.ProjectID(f.project), f.conversation)
		if err != nil {
			return err
		}
		principal = owner.OwnerPrincipalID
		if issue.Actor.PrincipalID != "" {
			actor, err := r.AccessCredential(t.Context(), issue.Actor.PrincipalID)
			if err == nil {
				principal = actor.ID
			} else if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		existing, err = r.ConversationByWorkItem(t.Context(), owner.ProjectID, string(issue.WorkItemID))
		found = err == nil
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if found {
		f.workerChat, f.workerItem = existing.ID, existing.WorkItemID
		return
	}
	now := f.service.config.Clock().UTC().Truncate(time.Microsecond)
	worker := conversationRecord{
		ID: conversation.NewConversationID(), OrganizationID: owner.OrganizationID, ProjectID: owner.ProjectID,
		OwnerPrincipalID: principal, Title: deriveConversationTitle(issue.Title), Origin: conversationOriginWorker,
		Visibility: conversation.VisibilityShared, Status: conversation.StatusActive, WorkItemID: string(issue.WorkItemID), LinkedAt: &now,
		Execution:   conversation.Execution{Status: conversation.ExecutionWaitingForRunner, UpdatedAt: now},
		Preferences: conversation.DefaultPreferences(), Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := validateConversationRecord(&worker); err != nil {
		t.Fatal(err)
	}
	ctx := prepareTestConversationRecord(t, f.service.conversations.Store, worker)
	prepared, _ := ctx.Value(conversationContentsKey{}).(preparedConversationContents)
	if len(prepared) != 1 {
		t.Fatalf("worker conversation content objects=%d, want 1", len(prepared))
	}
	for _, reference := range prepared {
		worker.ContentID = contentArchiveID(string(owner.OrganizationID), reference)
	}
	if err := f.service.config.TenantRepository.WriteTenant(ctx, owner.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockWorkItemProject(ctx, owner.ProjectID); err != nil {
			return err
		}
		if _, err := w.LockWorkItem(ctx, owner.ProjectID, issue.WorkItemID); err != nil {
			return err
		}
		existing, err := w.ConversationByWorkItem(ctx, owner.ProjectID, string(issue.WorkItemID))
		if err == nil {
			worker = conversationRecordFromStore(existing)
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := registerPreparedConversationObjects(ctx, w, owner.OrganizationID, prepared, now); err != nil {
			return err
		}
		stored, err := w.CreateConversation(ctx, conversationRecordToStore(worker))
		if err == nil {
			worker = conversationRecordFromStore(stored)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.workerChat, f.workerItem = worker.ID, worker.WorkItemID
}

func (f *browserHostedFixture) sessionRefreshHandler(t *testing.T, next http.Handler) http.Handler {
	t.Helper()
	var mu sync.Mutex
	refreshed := make(map[string]*http.Cookie)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(hostedCookie)
		if r.Method == http.MethodPost && r.URL.Path == "/__preview/session/expire" {
			if err != nil {
				http.Error(w, "session cookie required", http.StatusUnauthorized)
				return
			}
			session, err := f.service.hostedSessions.Authenticate(r.Context(), cookie.Value)
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			identity := auth.Identity{Subject: session.Identity.Subject, Email: session.Email, EmailVerified: true, Hosted: session.Identity}
			token, fresh, err := f.service.hostedSessions.CreateIdentitySession(r.Context(), identity)
			if err != nil {
				t.Error(err)
				http.Error(w, "session refresh failed", http.StatusInternalServerError)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			result, err := hostedPostgresAdmin(t, f.service).ExecContext(r.Context(), "UPDATE hosted_sessions SET expires_at=$1 WHERE organization_id=$2 AND token_hash=$3", f.service.config.Clock().Add(-time.Second), f.service.accessOrganization(), apikey.HashToken(cookie.Value))
			if err != nil {
				t.Error(err)
				http.Error(w, "session expiry failed", http.StatusInternalServerError)
				return
			}
			if changed, err := result.RowsAffected(); err != nil || changed != 1 {
				t.Errorf("session expiry rows=%d, want 1: %v", changed, err)
				http.Error(w, "session expiry failed", http.StatusInternalServerError)
				return
			}
			refreshed[cookie.Value] = &http.Cookie{Name: hostedCookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: fresh.ExpiresAt}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err == nil {
			mu.Lock()
			fresh := refreshed[cookie.Value]
			mu.Unlock()
			if fresh != nil {
				cookies := r.Cookies()
				r.Header.Del("Cookie")
				for _, current := range cookies {
					if current.Name == hostedCookie {
						current = fresh
					}
					r.AddCookie(current)
				}
				http.SetCookie(w, fresh)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func TestHostedBrowserPreviewSeed(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedOrganizationFixture(t, true, "org_browser_preview", browserPreviewConfig)
	f.chatOrigin = true

	f.seedPreview(t)
	if os.Getenv("DETENT_HOSTED_BROWSER_ISSUE_ASK") != "" {
		f.seedIssueAsk(t)
	}
	if os.Getenv("DETENT_HOSTED_BROWSER_CHAT_ACTIONS") != "" {
		f.seedCoordinatorActions(t)
	}
	if os.Getenv("DETENT_HOSTED_BROWSER_CHAT_WORKFLOW") != "" {
		f.seedCoordinatorWorkflow(t)
	}
	base := browserHostedOrganizationBase + "/projects/" + f.project
	tests := []struct {
		name, account, path string
		status              int
		contains            string
	}{
		{name: "owner reads the conversation", account: "owner", path: base + "/conversations/" + f.conversation, status: http.StatusOK, contains: f.workItem},
		{name: "owner lists project conversations", account: "owner", path: base + "/conversations", status: http.StatusOK, contains: f.conversation},
		{name: "viewer reads the shared transcript", account: "viewer", path: base + "/conversations/" + f.conversation, status: http.StatusOK, contains: "Why does the lease lapse under load?"},
		{name: "viewer lists the shared conversation", account: "viewer", path: base + "/conversations", status: http.StatusOK, contains: f.conversation},
		{name: "owner reads the worker conversation", account: "owner", path: base + "/conversations/" + f.workerChat, status: http.StatusOK, contains: f.workerItem},
		{name: "viewer reads the linked work item", account: "viewer", path: base + "/work-items/" + f.workItem, status: http.StatusOK, contains: "Renew the lease"},
		{name: "owner reads runner updates", account: "owner", path: "/app/updates", status: http.StatusOK, contains: `"runners":[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := f.api(t, tt.account, http.MethodGet, tt.path, nil, tt.status)
			if !strings.Contains(response.Body.String(), tt.contains) {
				t.Errorf("response missing %q: %s", tt.contains, response.Body.String())
			}
		})
	}
}

func (f *browserHostedFixture) shutdownForRestart(ctx context.Context) error {
	if err := f.service.Shutdown(ctx); err != nil {
		return err
	}
	if err := f.server.Config.Shutdown(ctx); err != nil {
		return err
	}
	f.server.Close()
	return f.service.CloseContext(ctx)
}

type browserShutdownFrameWriter struct {
	http.ResponseWriter
	done     <-chan struct{}
	draining <-chan struct{}
}

func (w browserShutdownFrameWriter) Write(data []byte) (int, error) {
	if strings.Contains(string(data), `"reason":"server_shutdown"`) {
		select {
		case <-w.draining:
		case <-w.done:
			return 0, context.Canceled
		}
	}
	return w.ResponseWriter.Write(data)
}

func (w browserShutdownFrameWriter) Flush() {
	w.ResponseWriter.(http.Flusher).Flush()
}

func TestHostedBrowserPreviewRestartDrainsStreams(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedOrganizationFixture(t, true, "org_browser_preview", browserPreviewConfig, func(cfg *Config) { cfg.Deps().ConversationStreamHeartbeat = time.Millisecond })
	f.seedConversation(t)
	draining := make(chan struct{})
	f.server.Config.RegisterOnShutdown(func() { close(draining) })
	handler := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(browserShutdownFrameWriter{ResponseWriter: w, done: r.Context().Done(), draining: draining}, r)
	})
	ctx := testenv.WaitContext(t, t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, f.server.URL+browserHostedOrganizationBase+"/projects/"+f.project+"/conversations/"+f.conversation+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(f.cookies["owner"])
	response, err := f.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", response.StatusCode)
	}
	reader := bufio.NewReader(response.Body)
	for {
		frame, err := readSSEFrame(reader)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Event == "heartbeat" {
			break
		}
	}
	if err := f.shutdownForRestart(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		frame, err := readSSEFrame(reader)
		if err != nil {
			t.Fatalf("stream ended before shutdown frame: %v", err)
		}
		if frame.Event == "closed" {
			requireClosed(t, frame, conversationClosedShutdown)
			break
		}
	}
	if _, err := readSSEFrame(reader); !errors.Is(err, io.EOF) {
		t.Fatalf("stream end = %v, want EOF", err)
	}
}

func TestHostedBrowserPreviewStopClosesStreams(t *testing.T) {
	t.Parallel()
	parent := t
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}
	var streams []io.ReadCloser
	if !t.Run("stop with active streams", func(t *testing.T) {
		f := newBrowserHostedFixture(t, true)
		for range 2 {
			request, err := http.NewRequestWithContext(parent.Context(), http.MethodGet, f.server.URL+"/projects/"+f.project+"/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.AddCookie(f.cookies["owner"])
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			parent.Cleanup(func() {
				if err := response.Body.Close(); err != nil {
					parent.Error(err)
				}
			})
			streams = append(streams, response.Body)
			if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatalf("stream response = %d %s", response.StatusCode, response.Header.Get("Content-Type"))
			}
		}
		request, err := http.NewRequestWithContext(parent.Context(), http.MethodPost, f.server.URL+"/__preview/stop", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("stop status = %d, want %d", response.StatusCode, http.StatusNoContent)
		}
		<-f.stop
	}) {
		return
	}
	for i, response := range streams {
		if _, err := io.Copy(io.Discard, response); err == nil {
			t.Errorf("stream %d ended without the fixture closing its connection", i)
		}
	}
}

func (p *browserHostedProvider) HasUser(_ context.Context, email string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.emails[email], nil
}

func (f *browserHostedFixture) seedIssueAsk(t *testing.T) {
	t.Helper()
	next := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
	base := browserHostedOrganizationBase + "/projects/" + f.project + "/work-items/" + f.workItem
	var issue tracker.NativeIssue
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, base, nil, http.StatusOK), &issue)
	if issue.State == "Todo" {
		browserHostedDecode(t, f.api(t, "owner", http.MethodPost, base+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "ask-in-progress"}, ExpectedRevision: issue.Revision, State: "In Progress", Reason: "user_requested"}, http.StatusOK), &issue)
	}
	if issue.State != "Blocked" {
		browserHostedDecode(t, f.api(t, "owner", http.MethodPost, base+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "ask-blocked"}, ExpectedRevision: issue.Revision, State: "Blocked", Reason: "user_requested"}, http.StatusOK), &issue)
	}
	drainTestNativeBoard(t, f.service)
	backend := f.service.conversations.Config.Backend.(*fakeCoordinatorBackend)
	backend.setRun(func(ctx context.Context, turn int, handle runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
		request := backend.request(t, turn-1)
		if !strings.Contains(request.Prompt, "<issue_context>") {
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "This is a project-wide chat."})
		}
		if !strings.Contains(request.Prompt, f.workItem) {
			return runner.AgentTurnResult{}, errors.New("issue subject missing")
		}
		prompt, _, _ := strings.Cut(request.Prompt, "\n\n## Available skills")
		if strings.HasSuffix(prompt, "Use the split-issue skill to break this issue into smaller issues that can each land on their own. Wire up the dependencies so independent pieces can run in parallel, and show me the whole split as one proposal so I can confirm it once.") {
			result, err := f.proposeBrowserIssueSplit(ctx, handle, false, false, "Blocked")
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			if !result.Success {
				return runner.AgentTurnResult{}, errors.New(result.Content)
			}
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: fmt.Sprintf("All 3 children will be created in Blocked, matching #%d.", issue.Number)})
		}
		if strings.HasSuffix(prompt, "Post answer as comment") {
			raw, err := json.Marshal(map[string]string{"work_item_id": f.workItem, "body": "The issue was blocked for the recorded reason: user_requested."})
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			result, err := handle(ctx, runner.AgentToolCall{Name: "add_comment", Arguments: raw})
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			if !result.Success {
				return runner.AgentTurnResult{}, errors.New(result.Content)
			}
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "Review the comment and approve it to post."})
		}
		result, err := handle(ctx, runner.AgentToolCall{Name: "read_issue_history", Arguments: json.RawMessage(`{"section":"work_history","limit":200}`)})
		if err != nil {
			return runner.AgentTurnResult{}, err
		}
		if !result.Success {
			return runner.AgentTurnResult{}, errors.New(result.Content)
		}
		var records operatortool.WorkReadResult[tracker.Page[tracker.CollaborationEvent]]
		if err := json.Unmarshal([]byte(result.Content), &records); err != nil {
			return runner.AgentTurnResult{}, err
		}
		for _, event := range records.Data.Items {
			if event.Type == "workflow.transitioned" && event.Data.ToState == "Blocked" {
				text := fmt.Sprintf("The issue is Blocked because the lane history records **%s**. [Lane history · %s](#issue-history-%s)", event.Data.Reason, event.RecordedAt.Format(time.RFC3339), event.ID)
				return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: text})
			}
		}
		return runner.AgentTurnResult{}, errors.New("blocked history not found")
	})
}
