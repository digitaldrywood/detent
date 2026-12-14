package access_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type entryCatalogKey struct {
	kind, access string
}

func (k entryCatalogKey) claims(org string) func(*cloudassert.Claims) {
	return func(c *cloudassert.Claims) {
		id := org + "_" + k.kind + "_" + k.access
		c.Kind, c.ProviderOrganization = cloudassert.KindKey, "provider_"+org
		c.Subject, c.Role = org+"_owner", "owner"
		if k.kind == "service" {
			c.Subject, c.Role = "service:"+id, "admin"
		}
		c.Key = &apikey.KeyAuthority{ID: id, CredentialBinding: strings.Repeat("e", 64), Kind: k.kind, Permission: apikey.ScopeAdmin, ProjectContext: apikey.ProjectContext{Access: k.access}}
		switch k.access {
		case "read_all":
			c.Key.Access, c.Key.Permission = "all", apikey.ScopeRead
		case "read_project":
			c.Key.Access, c.Key.Permission = "project", apikey.ScopeRead
			c.Key.Projects = []string{"project"}
		case "selected", "project":
			c.Key.Projects = []string{"project"}
		case "blocked":
			c.Key.Access, c.Key.BlockedProjects = "all", []string{"other_project"}
		}
	}
}

func entryCatalogKeyResolver(org string) entryauthority.Resolver {
	return func(_ context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
		for _, kind := range []string{"personal", "service"} {
			for _, access := range []string{"all", "selected", "project", "blocked", "read_all", "read_project"} {
				c := cloudassert.Claims{Issuer: origin.Issuer, Generation: origin.Generation, Audience: org, ExpiresAt: time.Now().Add(time.Minute)}
				entryCatalogKey{kind, access}.claims(org)(&c)
				if c.Key.ID == origin.KeyID && c.Key.CredentialBinding == origin.CredentialBinding && c.Subject == origin.Subject {
					return c, nil
				}
			}
		}
		return cloudassert.Claims{}, cloudassert.ErrInvalid
	}
}

func requireEntryCatalogRefusal(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusForbidden {
		t.Errorf("restricted tool returned HTTP %d, want 403", response.Code)
		return
	}
	var data map[string]json.RawMessage
	hubfixture.Decode(t, response, &data)
	if len(data) != 2 || len(data["code"]) == 0 || len(data["message"]) == 0 {
		t.Error("refusal must contain only an error code and message")
	}
}

type entryCatalogFixture struct {
	admin         *sql.DB
	repository    *postgres.Repository
	organizations []string
	handlers      map[string]http.Handler
	key           ed25519.PrivateKey
}

func openEntryCatalog(t *testing.T, configure ...func(*hubfixture.Config)) entryCatalogFixture {
	t.Helper()
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	admin := hubtest.Database(t)
	repository := hubtest.RepositoryOn(t, admin)
	fixture := entryCatalogFixture{
		admin: admin, repository: repository, organizations: []string{"org_startup", "org_other"},
		handlers: make(map[string]http.Handler), key: key,
	}
	keys, details := hubfixture.SecretKeys(t), hubtest.NewDetails()
	for _, org := range fixture.organizations {
		organization := tracker.OrganizationID(org)
		connection := hubtest.PostgresConfig(t, admin)
		cfg := hubfixture.Config{
			DatabaseBackend: hubserver.DatabasePostgres, Postgres: &connection,
			TenantRepository: repository, AccessRepository: repository,
			SecretKeys: keys, RunDetails: details, Logger: hubfixture.DiscardLogger(),
			Hosted: &hostedplans.HostedConfig{
				OrganizationID: org, WorkOSOrganizationID: "provider_" + org,
				PublicURL: "https://hub.example.test", Provider: hubfixture.NewHostedProvider(),
				SharedEntry: &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{public}, Generation: 1},
			},
		}
		for _, apply := range configure {
			apply(&cfg)
		}
		deployment, generation := cfg.Hosted.Deployment()
		now, owner := time.Now().UTC(), org+"_owner"
		if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: organization, Name: "Example " + org, Slug: strings.ReplaceAll(org, "_", "-"), CreatedAt: now}); err != nil {
				return err
			}
			if err := w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: organization, ProviderID: cfg.Hosted.WorkOSOrganizationID, Deployment: deployment, AllocationGeneration: generation, PublicURL: cfg.Hosted.PublicURL}); err != nil {
				return err
			}
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: owner, Name: "Example owner", Hash: owner, Scope: "admin", Kind: "personal", ProjectAccess: "all", CreatedAt: now, UpdatedAt: now, UserID: owner, MembershipID: owner, KeyScope: "admin"}); err != nil {
				return err
			}
			return w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: organization, UserID: owner, Email: owner + "@example.test", MembershipID: owner, Role: "owner", Active: true, PrincipalID: owner, CreatedAt: now, UpdatedAt: now})
		}); err != nil {
			t.Fatal(err)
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
		fixture.handlers[org] = service.Handler()
	}
	return fixture
}

func (f entryCatalogFixture) request(t *testing.T, org, path, body string, mutate func(*cloudassert.Claims)) *httptest.ResponseRecorder {
	t.Helper()
	id, err := cloudassert.NewID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	claims := cloudassert.Claims{Issuer: "entry", Audience: org, Email: org + "_owner@example.test", Subject: org + "_owner", Role: "owner", Generation: 1, Kind: cloudassert.KindService, Method: http.MethodPost, Path: path, BodyDigest: cloudassert.BodyDigest([]byte(body)), IssuedAt: now, ExpiresAt: now.Add(20 * time.Second), ID: id}
	mutate(&claims)
	assertion, err := cloudassert.Sign(f.key, claims)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), claims.Method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(cloudassert.Header, assertion)
	response := httptest.NewRecorder()
	f.handlers[org].ServeHTTP(response, request)
	return response
}

func (f entryCatalogFixture) call(t *testing.T, org, name, connection string, args json.RawMessage, claims func(*cloudassert.Claims)) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"name": name, "connection_id": connection, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	return f.request(t, org, "/internal/v1/keys/call", string(body), claims)
}

func (f entryCatalogFixture) catalog(t *testing.T, org string, claims func(*cloudassert.Claims)) []operatortool.Definition {
	t.Helper()
	response := f.request(t, org, "/internal/v1/keys/catalog", `{}`, claims)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var definitions []operatortool.Definition
	hubfixture.Decode(t, response, &definitions)
	return definitions
}
