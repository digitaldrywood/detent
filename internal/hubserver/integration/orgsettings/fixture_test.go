package orgsettings_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }

const testHubAdminToken = "example-organization-settings-administrator"
const fleetProtocolMeta = `{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"fleet-test","version":"1"}}`
const browserHostedOrganizationBase = "/api/v2/organizations/org_browser_preview"

type memoryProjectIcons struct {
	objects  map[string][]byte
	afterPut func(context.Context) error
}

func (m *memoryProjectIcons) PutIcon(ctx context.Context, organization, id string, content []byte) error {
	m.objects[organization+"/"+id] = append([]byte{}, content...)
	if m.afterPut != nil {
		return m.afterPut(ctx)
	}
	return nil
}

func (m *memoryProjectIcons) DeleteIcon(ctx context.Context, organization, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(m.objects, organization+"/"+id)
	return nil
}

type settingsFixture struct {
	service    *hubserver.Service
	admin      *sql.DB
	repository *postgres.Repository
	config     hubserver.Config
	project    tracker.NativeProject
	base       string
	token      string
}

func openHub(t *testing.T, cfg hubserver.Config) (*hubserver.Service, *sql.DB, *postgres.Repository, hubserver.Config) {
	t.Helper()
	admin := hubtest.Database(t)
	connection := hubtest.PostgresConfig(t, admin, hubtest.WithMaxConnections(4))
	cfg.DatabaseBackend, cfg.Postgres = hubserver.DatabasePostgres, &connection
	cfg.InitialAdminToken = []byte(testHubAdminToken)
	cfg.SecretKeys = hubfixture.SecretKeys(t)
	cfg.RunDetails = hubtest.NewDetails()
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	repository := hubtest.RepositoryOn(t, admin, hubtest.WithMaxConnections(4))
	if cfg.Hosted != nil {
		hubfixture.SeedHostedOrganization(t, repository, cfg,
			hubfixture.WithOrganizationName("Example organization", "local-organization"),
			hubfixture.WithAdminToken(testHubAdminToken),
			hubfixture.WithHubIdentity(),
			hubfixture.WithCursorSecret("fixture", "create"),
		)
	}
	service, err := hubserver.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return service, admin, repository, cfg
}

func newSettingsFixture(t *testing.T, cfg hubserver.Config) settingsFixture {
	t.Helper()
	service, admin, repository, cfg := openHub(t, cfg)
	var organization tracker.OrganizationID
	if cfg.Hosted != nil {
		organization = tracker.OrganizationID(cfg.Hosted.OrganizationID)
	} else {
		var err error
		organization, err = repository.DesignatedLocalOrganization(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: organization, ProviderID: "provider_" + string(organization)})
		}); err != nil {
			t.Fatal(err)
		}
	}
	project := hubtest.Project(t, repository, organization, hubtest.ProjectOptions{Name: "Example project", RequireDependencies: true})
	hubtest.Policy(t, repository, cfg.RunDetails, project, hubtest.PolicyOptions{})
	operator := hubtest.Credential(t, repository, organization, hubtest.CredentialOptions{Projects: []tracker.ProjectID{project.ID}})
	return settingsFixture{service: service, admin: admin, repository: repository, config: cfg, project: project, base: "/api/v2/organizations/" + string(organization) + "/projects/" + string(project.ID), token: operator.Token}
}

func (f settingsFixture) otherOrganization(t *testing.T, name string) tracker.OrganizationID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	organization := hubtest.Organization(t, f.repository, hubtest.OrganizationOptions{Name: name, Now: now}).OrganizationID
	if err := f.repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "test_hub_admin", Name: "Example administrator", Hash: apikey.HashToken(testHubAdminToken), Scope: "admin", KeyScope: "admin", ProjectAccess: "all", Kind: "service", CreatedAt: now, UpdatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	return organization
}

type hostedFixture struct {
	settingsFixture
	provider *hubfixture.HostedProvider
	members  map[string]hubtest.SeededMember
	cookies  map[string]*http.Cookie
}

func newHostedFixture(t *testing.T, cfg hubserver.Config, collaborationBytes int64) *hostedFixture {
	t.Helper()
	provider := hubfixture.NewHostedSecurityProvider()
	plans := hubfixture.HostedPlans(collaborationBytes)
	cfg.Hosted = &hostedplans.HostedConfig{OrganizationID: "org_browser_preview", WorkOSOrganizationID: "provider_org_browser_preview", PublicURL: "https://browser.example.test", Provider: provider, Plans: &plans}
	base := newSettingsFixture(t, cfg)
	f := &hostedFixture{settingsFixture: base, provider: provider, members: map[string]hubtest.SeededMember{}, cookies: map[string]*http.Cookie{}}
	organization := tracker.OrganizationID(base.config.Hosted.OrganizationID)
	for _, account := range []struct {
		name, role string
		write      bool
	}{{"owner", "owner", true}, {"viewer", "viewer", false}} {
		member := hubtest.Member(t, f.repository, organization, hubtest.MemberOptions{Role: account.role, Projects: []tracker.ProjectID{f.project.ID}, ReadOnly: !account.write, ManageRunners: account.write})
		f.members[account.name] = member
		membership := auth.Membership{ID: member.Member.MembershipID, UserID: member.Member.UserID, OrganizationID: base.config.Hosted.WorkOSOrganizationID, Status: "active"}
		membership.Role.Slug = account.role
		provider.AddMembership(member.Member.UserID, membership)
		now := time.Now().UTC().Truncate(time.Microsecond)
		token := hubapi.NewID("session")
		sessionID := hubapi.NewID("provider_session")
		provider.AddSession(auth.HostedIdentity{Subject: member.Member.UserID, OrganizationID: base.config.Hosted.WorkOSOrganizationID, SessionID: sessionID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
		if err := f.repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			return w.CreateAccessSession(t.Context(), accessstore.Session{OrganizationID: organization, Hash: apikey.HashToken(token), Email: member.Member.Email, Subject: member.Member.UserID, ProviderOrganizationID: base.config.Hosted.WorkOSOrganizationID, SessionID: sessionID, IdentityCreatedAt: now, IdentityExpiresAt: now.Add(time.Hour), CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
		}); err != nil {
			t.Fatal(err)
		}
		f.cookies[account.name] = &http.Cookie{Name: "detent_hosted_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}
	}
	return f
}

func (f *hostedFixture) api(t *testing.T, account, method, path string, value any, want int) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, f.request(t, account, method, path, value))
	hubfixture.RequireStatus(t, response, want)
	return response
}

func (f *hostedFixture) request(t *testing.T, account, method, path string, value any) *http.Request {
	t.Helper()
	var body string
	if value != nil {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		body = string(raw)
	}
	request := httptest.NewRequest(method, f.config.Hosted.PublicURL+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", f.config.Hosted.PublicURL)
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
		request.Header.Set("X-CSRF-Token", hubfixture.HostedCSRF(cookie.Value))
	}
	return request
}
