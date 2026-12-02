package hostedbilling_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/digitaldrywood/detent/internal/billing"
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
	testHubAdminToken             = "example-hosted-billing-administrator"
	testHostedPlanAdminToken      = "plan-admin-token-for-isolated-tests-2195"
	browserHostedOrganizationBase = "/api/v2/organizations/org_browser_preview"
	hostedCookie                  = hubfixture.HostedCookie
	hostedSessionTTL              = 30 * 24 * time.Hour
	issueContractTestSections     = "\n## Acceptance criteria\nComplete the requested work.\n## Must not break\nExisting behavior.\n## How we know it worked\nRun the project checks."
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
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

func hostedTestPlansConfig(limits map[string]int64) hostedplans.HostedPlansConfig {
	allowances := map[string]int64{
		"members": 5, "projects": 10, "repositories": 10, "registered_runners": 5, "connected_runners": 5,
		"concurrent_work": 5, "api_mutations": 1000, "ingested_events": 1000, "collaboration_bytes": 1 << 20, "history_records": 1000,
	}
	for metric, limit := range limits {
		allowances[metric] = limit
	}
	free := hostedplans.HostedPlan{
		PlanReference: hostedplans.PlanReference{ID: "test_free", Version: 1},
		Features:      hostedplans.FeatureNames(),
		Allowances:    allowances,
	}
	paid := hostedplans.HostedPlan{
		PlanReference: hostedplans.PlanReference{ID: "test_paid", Version: 1},
		Features:      hostedplans.FeatureNames(),
		Allowances: map[string]int64{
			"members": 50, "projects": 50, "repositories": 50, "registered_runners": 50, "connected_runners": 50,
			"concurrent_work": 50, "api_mutations": 100000, "ingested_events": 100000, "collaboration_bytes": 1 << 30, "history_records": 100000,
		},
	}
	return hostedplans.HostedPlansConfig{
		Base:              free.PlanReference,
		WindowSeconds:     3600,
		RetentionWindows:  24,
		ConnectedSeconds:  90,
		InvitationSeconds: 86400,
		Plans:             []hostedplans.HostedPlan{free, paid},
	}
}

type hostedBillingProvider struct {
	mu           sync.Mutex
	snapshot     billing.Snapshot
	fail         bool
	checkoutFail bool
	calls        int
	checkouts    []billing.CheckoutRequest
	portals      []billing.Binding
}

func (p *hostedBillingProvider) Reconcile(_ context.Context, binding billing.Binding) (billing.Snapshot, error) {
	p.mu.Lock()
	p.calls++
	snapshot, fail := p.snapshot, p.fail
	p.mu.Unlock()
	if binding.CustomerID != "cus_fixture" || binding.OrganizationID != "org_browser_preview" {
		return billing.Snapshot{}, errors.New("incorrect organization binding")
	}
	if fail {
		return billing.Snapshot{}, errors.New("fixture Stripe outage")
	}
	return snapshot, nil
}

func (p *hostedBillingProvider) Checkout(_ context.Context, request billing.CheckoutRequest) (billing.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checkouts = append(p.checkouts, request)
	if p.checkoutFail {
		return billing.Session{}, errors.New("fixture uncertain checkout response")
	}
	return billing.Session{ID: "cs_test_fixture", URL: "https://checkout.stripe.com/c/pay/test_fixture", ExpiresAt: request.ExpiresAt}, nil
}

func (p *hostedBillingProvider) Portal(_ context.Context, binding billing.Binding, _, _ string) (billing.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.portals = append(p.portals, binding)
	if p.fail {
		return billing.Session{}, errors.New("fixture Stripe outage")
	}
	return billing.Session{ID: "bps_fixture", URL: "https://billing.stripe.com/p/session/test_fixture"}, nil
}

type hostedCustomerProvider struct {
	*hostedBillingProvider
	mu       sync.Mutex
	failures []error
	keys     []string
}

func (p *hostedCustomerProvider) EnsureCustomer(_ context.Context, request billing.CustomerRequest) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys = append(p.keys, request.IdempotencyKey)
	if len(p.failures) > 0 {
		err := p.failures[0]
		p.failures = p.failures[1:]
		return "", err
	}
	if request.OrganizationID != "org_browser_preview" || request.AccountID != "acct_fixture" {
		return "", errors.New("unexpected customer request")
	}
	return "cus_fixture", nil
}

func (p *hostedCustomerProvider) ChargeCustomer(context.Context, string) (string, error) {
	return "cus_fixture", nil
}

func (p *hostedCustomerProvider) CustomerOrganization(context.Context, string) (string, error) {
	return "org_browser_preview", nil
}

func activeBillingSnapshot(now time.Time) billing.Snapshot {
	return billing.Snapshot{
		SubscriptionID:   "sub_fixture",
		PriceID:          "price_fixture",
		Status:           "active",
		InvoiceID:        "in_fixture",
		InvoiceStatus:    "paid",
		InvoiceCreatedAt: now.Add(-time.Hour),
		PeriodEnd:        now.Add(time.Hour),
	}
}

type browserHostedProvider struct {
	mu           sync.Mutex
	base         string
	clock        func() time.Time
	organization auth.Organization
	members      map[string]auth.Membership
	sessions     map[string]auth.HostedIdentity
	emails       map[string]bool
	sequence     int
}

func (p *browserHostedProvider) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

func (p *browserHostedProvider) AuthorizationURL(state, _ string, _ string) string {
	return p.base + "/__preview/authorize?state=" + url.QueryEscape(state)
}

func (p *browserHostedProvider) Exchange(_ context.Context, _, _, _ string) (auth.Identity, error) {
	return auth.Identity{}, auth.ErrHostedIdentity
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

func (p *browserHostedProvider) Invite(_ context.Context, _, _, _, _ string) (auth.Invitation, error) {
	return auth.Invitation{}, auth.ErrHostedIdentity
}

func (p *browserHostedProvider) Invitation(_ context.Context, _ string) (auth.Invitation, error) {
	return auth.Invitation{}, auth.ErrHostedIdentity
}

func (p *browserHostedProvider) AcceptInvitation(_ context.Context, _, _ string) error {
	return auth.ErrHostedIdentity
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
	details        attachment.DetailStore
	organization   tracker.OrganizationID
	clock          func() time.Time
	webhookSecret  []byte
	server         *httptest.Server
	provider       *browserHostedProvider
	cookies        map[string]*http.Cookie
	project        string
	privateProject string
}

func newBrowserHostedFixture(t *testing.T, configure ...func(*hubserver.Config)) *browserHostedFixture {
	t.Helper()
	server := &httptest.Server{URL: "https://browser.example.test"}
	base := server.URL
	organization := "org_browser_preview"
	provider := &browserHostedProvider{
		base:         base,
		organization: auth.Organization{ID: "org_browser_provider", ExternalID: organization, Name: "Browser organization"},
		members:      make(map[string]auth.Membership),
		sessions:     make(map[string]auth.HostedIdentity),
		emails:       make(map[string]bool),
	}
	legacyPlans := hostedplans.PilotPlans()
	details := hubtest.NewDetails()
	cfg := hubserver.Config{
		InitialAdminToken: []byte(testHubAdminToken),
		Logger:            discardLogger(),
		RunDetails:        details,
		SecretKeys:        hubfixture.SecretKeys(t),
		Clock:             time.Now,
		Hosted: &hostedplans.HostedConfig{
			Plans:                &legacyPlans,
			OrganizationID:       organization,
			WorkOSOrganizationID: provider.organization.ID,
			BootstrapSubject:     "user_browser_owner",
			PublicURL:            base,
			Provider:             provider,
			StaffEmails:          []string{"staff@example.test", "support@example.test"},
			SupportActors:        []string{"support@example.test"},
			Directory:            []hostedplans.HostedDestination{{OrganizationID: organization, WorkOSOrganizationID: provider.organization.ID, PublicURL: base}},
		},
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	provider.clock = cfg.Clock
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
	var secret []byte
	if cfg.Hosted.Billing != nil {
		secret = cfg.Hosted.Billing.WebhookSecret
	}
	fixture := &browserHostedFixture{
		service:       service,
		admin:         admin,
		repository:    repository,
		details:       details,
		organization:  orgID,
		clock:         cfg.Clock,
		webhookSecret: secret,
		server:        server,
		provider:      provider,
		cookies:       make(map[string]*http.Cookie),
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
		providerOrg := provider.organization.ID
		if account.name == "wrong-organization" {
			providerOrg = "org_browser_other"
		}
		identity := provider.identity(account.user, account.email, providerOrg, account.support)
		if account.name != "invitee" {
			provider.emails[account.email] = true
		}
		if account.role != "" {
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
	fixture.project = fixture.createProject(t, "Browser collaboration")
	fixture.privateProject = fixture.createProject(t, "Owner private project")
	seedProjectPolicy(t, repository, details, orgID, tracker.ProjectID(fixture.project), cfg.Clock())
	seedProjectPolicy(t, repository, details, orgID, tracker.ProjectID(fixture.privateProject), cfg.Clock())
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
	return fixture
}

func seedHostedSession(t *testing.T, repository tenantstore.Repository, organization tracker.OrganizationID, _ func() time.Time, identity auth.Identity) (string, time.Time) {
	t.Helper()
	token, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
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

func newHostedBillingFixture(t *testing.T, configure ...func(*hostedplans.HostedBillingConfig, *hostedBillingProvider)) (*browserHostedFixture, *hostedBillingProvider) {
	t.Helper()
	plans := hostedTestPlansConfig(map[string]int64{"projects": 2})
	p := &hostedBillingProvider{snapshot: billing.Snapshot{Status: "free"}}
	billingCfg := &hostedplans.HostedBillingConfig{
		AccountID:             "acct_fixture",
		CustomerID:            "cus_fixture",
		PortalConfigurationID: "bpc_fixture",
		WebhookSecret:         []byte("whsec_fixture_2196_secret"),
		GraceSeconds:          3600,
		ReconcileSeconds:      60,
		Provider:              p,
		Prices:                []hostedplans.HostedBillingPrice{{PriceID: "price_fixture", Label: "Extended pilot", Plan: plans.Plans[1].PlanReference}},
	}
	for _, apply := range configure {
		apply(billingCfg, p)
	}
	f := newBrowserHostedFixture(t, func(cfg *hubserver.Config) {
		cfg.Hosted.Plans = &plans
		cfg.Hosted.Billing = billingCfg
		cfg.Hosted.EntitlementAdminToken = []byte(testHostedPlanAdminToken)
		cfg.Hosted.EntitlementAdministrator = "test-operator"
	})
	return f, p
}

func newHostedCustomerFixture(t *testing.T, configure func(*hostedplans.HostedBillingConfig), failures ...error) (*browserHostedFixture, *hostedCustomerProvider) {
	t.Helper()
	var provider *hostedCustomerProvider
	f, _ := newHostedBillingFixture(t, func(cfg *hostedplans.HostedBillingConfig, base *hostedBillingProvider) {
		provider = &hostedCustomerProvider{hostedBillingProvider: base, failures: failures}
		cfg.CustomerID, cfg.Provider = "", provider
		if configure != nil {
			configure(cfg)
		}
	})
	return f, provider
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

func (f *browserHostedFixture) billingAPI(t *testing.T, account, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, f.server.URL+browserHostedOrganizationBase+path, reader)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
		request.Header.Set("Origin", f.server.URL)
		request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}
