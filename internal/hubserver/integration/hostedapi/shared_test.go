package hostedapi_test

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const conversationClientShell = "app/conversation/index.html"

func TestHostedSharedEntryRejectsBypass(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	owner := f.member(t, "owner", "owner", "write")
	origin := hostedSharedKey(9)
	tests := []struct {
		name    string
		request hostedSharedRequest
		status  int
	}{
		{"unsigned organization page", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization", unsigned: true}, http.StatusUnauthorized},
		{"unsigned native API with cookie", hostedSharedRequest{user: &owner, target: f.Base + "/work-items", unsigned: true, cookie: "spoofed"}, http.StatusUnauthorized},
		{"unsigned bearer API", hostedSharedRequest{target: f.Base + "/work-items", unsigned: true, bearer: "detent_token"}, http.StatusUnauthorized},
		{"untrusted signer", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization", signer: origin}, http.StatusUnauthorized},
		{"other tenant audience", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization", mutate: func(c *cloudassert.Claims) { c.Audience = "org_other" }}, http.StatusUnauthorized},
		{"stale allocation generation", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization", mutate: func(c *cloudassert.Claims) { c.Generation = 2 }}, http.StatusUnauthorized},
		{"path substitution", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization", mutate: func(c *cloudassert.Claims) { c.Path = "/organizations/org_security/projects/prj_security" }}, http.StatusUnauthorized},
		{"expired access token", hostedSharedRequest{user: &owner, target: f.Base + "/work-items", mutate: func(c *cloudassert.Claims) { c.AccessExpiresAt = time.Now().Add(-time.Second) }}, http.StatusUnauthorized},
		{"browser assertion with bearer", hostedSharedRequest{user: &owner, target: f.Base + "/work-items", bearer: "detent_token"}, http.StatusUnauthorized},
		{"machine assertion without bearer", hostedSharedRequest{kind: cloudassert.KindMachine, target: f.Base + "/work-items"}, http.StatusUnauthorized},
		{"other organization prefix", hostedSharedRequest{user: &owner, target: "/organizations/org_other/organization"}, http.StatusNotFound},
		{"unscoped legacy page", hostedSharedRequest{user: &owner, target: "/organization"}, http.StatusNotFound},
		{"unscoped project page", hostedSharedRequest{user: &owner, target: "/projects/prj_security"}, http.StatusNotFound},
		{"legacy v1 API", hostedSharedRequest{kind: cloudassert.KindMachine, target: "/api/v1/work-items", bearer: "detent_token"}, http.StatusNotFound},
		{"entry-owned login", hostedSharedRequest{user: &owner, target: "/organizations/org_security/auth/oidc/start"}, http.StatusNotFound},
		{"entry-owned invitation", hostedSharedRequest{user: &owner, target: "/organizations/org_security/invite?invitation_token=x"}, http.StatusNotFound},
		{"nested organization prefix", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organizations/org_security/organization"}, http.StatusNotFound},
		{"encoded separator", hostedSharedRequest{user: &owner, target: "/organizations/org_security/projects%2Fprj_security"}, http.StatusNotFound},
		{"dot segment", hostedSharedRequest{user: &owner, target: "/organizations/org_security/projects/../organization"}, http.StatusNotFound},
		{"empty segment", hostedSharedRequest{user: &owner, target: "/organizations/org_security//organization"}, http.StatusNotFound},
		{"duplicate scope parameter", hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization?cursor=a&cursor=b"}, http.StatusNotFound},
		{"browser assertion on internal route", hostedSharedRequest{user: &owner, method: http.MethodPost, target: "/internal/v1/sessions/revoke", body: `{"bindings":["x"]}`}, http.StatusNotFound},
		{"browser assertion on user search", hostedSharedRequest{user: &owner, method: http.MethodPost, target: "/internal/v1/platform/users", body: `{"q":"owner"}`}, http.StatusNotFound},
		{"service assertion on customer route", hostedSharedRequest{kind: cloudassert.KindService, target: "/organizations/org_security/organization"}, http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := f.serve(t, test.request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "private-project-sentinel") {
				t.Fatal("rejected response exposed tenant content")
			}
		})
	}
	for _, kind := range []string{cloudassert.KindBrowser, cloudassert.KindKey, cloudassert.KindMachine, cloudassert.KindService} {
		mutate := func(claims *cloudassert.Claims) {
			claims.OrganizationSlug = "example-org"
			if kind == cloudassert.KindKey {
				claims.Subject, claims.ProviderOrganization, claims.Role = owner.Identity.Subject, "org_provider", "owner"
				claims.Key = &apikey.KeyAuthority{ID: "key_routes", Kind: "personal", Permission: apikey.ScopeWrite, ProjectContext: apikey.ProjectContext{Access: "all"}}
			}
		}
		user := &owner
		bearer := ""
		if kind != cloudassert.KindBrowser {
			user = nil
		}
		if kind == cloudassert.KindMachine {
			bearer = "detent_token"
		}
		missing := f.serve(t, hostedSharedRequest{user: user, kind: kind, bearer: bearer, target: "/missing-org/work", mutate: func(claims *cloudassert.Claims) {
			mutate(claims)
			claims.OrganizationSlug = ""
		}})
		if missing.Code != http.StatusNotFound {
			t.Fatalf("missing slug status = %d: %s", missing.Code, missing.Body.String())
		}
		for _, prefix := range []string{"/example-org", "/organizations/org_security"} {
			for _, path := range []string{
				"/internal/v1/sessions/revoke", "/internal/v1/github/webhook", "/internal/v1/keys/catalog", "/internal/v1/keys/call",
				"/organizations/org_security/work", "/login", "/auth/oidc/start", "/auth/oidc/callback", "/invite", "/logout",
				"/support", "/support/start", "/webhooks/stripe", "/organization/switch", "/organization/create", "/organization/join",
			} {
				t.Run(kind+prefix+path, func(t *testing.T) {
					response := f.serve(t, hostedSharedRequest{user: user, kind: kind, bearer: bearer, method: http.MethodPost, target: prefix + path, body: `{"bindings":["` + strings.Repeat("a", 64) + `"]}`, csrf: cloudassert.CSRFToken("shared-user_owner", "org_security"), mutate: mutate})
					if response.Code != missing.Code || response.Body.String() != missing.Body.String() {
						t.Fatalf("refusal = %d %s, want missing slug response %d %s", response.Code, response.Body.String(), missing.Code, missing.Body.String())
					}
				})
			}
		}
		if kind == cloudassert.KindBrowser || kind == cloudassert.KindKey {
			t.Run(kind+" readable API", func(t *testing.T) {
				response := f.serve(t, hostedSharedRequest{user: user, kind: kind, target: "/example-org" + f.Base + "/work-items", mutate: mutate})
				if response.Code != http.StatusOK {
					t.Fatalf("readable API status = %d: %s", response.Code, response.Body.String())
				}
			})
		}
	}
}

func TestHostedSharedEntryReplayIsDenied(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	owner := f.member(t, "owner", "owner", "write")
	request := httptest.NewRequest(http.MethodGet, "/organizations/org_security/organization", nil)
	value, err := cloudassert.Sign(f.key, f.claims(&owner, cloudassert.KindBrowser, http.MethodGet, request.URL.RequestURI(), nil))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{http.StatusOK, http.StatusUnauthorized} {
		request := httptest.NewRequest(http.MethodGet, "/organizations/org_security/organization", nil)
		request.Header.Set(cloudassert.Header, value)
		response := httptest.NewRecorder()
		f.Handler().ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("attempt %d status = %d, want %d", i, response.Code, want)
		}
	}
}

func TestHostedSharedEntryScopesPagesAndMutations(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t, func(c *hubfixture.Config) {
		c.StaticFS = fstest.MapFS{conversationClientShell: &fstest.MapFile{Data: []byte("<!doctype html><html><head></head><body></body></html>")}}
	})
	owner := f.member(t, "owner", "owner", "write")
	csrf := cloudassert.CSRFToken("shared-user_owner", "org_security")
	page := f.serve(t, hostedSharedRequest{user: &owner, target: "/organizations/org_security/organization"})
	if page.Code != http.StatusOK {
		t.Fatalf("organization page status = %d: %s", page.Code, page.Body.String())
	}
	body := page.Body.String()
	for _, want := range []string{`href="/organizations/org_security/projects/prj_security"`, `action="/organizations/org_security/logout"`, `action="/organizations/org_security/organization/invite"`, `value="` + csrf + `"`, `href="/organizations?switch=1"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("organization page is missing %s", want)
		}
	}
	for _, unscoped := range []string{`href="/organization"`, `action="/logout"`, `href="/projects/`, `action="/organization/switch"`, `/organization/create`, `/organization/join`} {
		if strings.Contains(body, unscoped) {
			t.Fatalf("organization page contains unscoped %s", unscoped)
		}
	}
	form := url.Values{"name": {"Shared project"}, "grant_access": {"true"}}
	for _, test := range []struct {
		name   string
		csrf   string
		status int
	}{
		{"missing token", "", http.StatusForbidden},
		{"token for another organization", cloudassert.CSRFToken("shared-user_owner", "org_other"), http.StatusForbidden},
		{"session token", csrf, http.StatusSeeOther},
	} {
		t.Run(test.name, func(t *testing.T) {
			values := url.Values{}
			for key, value := range form {
				values[key] = value
			}
			if test.csrf != "" {
				values.Set("csrf", test.csrf)
			}
			response := f.serve(t, hostedSharedRequest{user: &owner, method: http.MethodPost, target: "/organizations/org_security/projects", body: values.Encode(), form: true})
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			if test.status == http.StatusSeeOther && !strings.HasPrefix(response.Header().Get("Location"), "/organizations/org_security/projects/") {
				t.Fatalf("redirect = %q", response.Header().Get("Location"))
			}
		})
	}
	mutate := func(claims *cloudassert.Claims) { claims.OrganizationSlug = "example-org" }
	raw, err := json.Marshal(tracker.CreateIssue{Body: issueContractTestSections, Mutation: tracker.Mutation{IdempotencyKey: "shared-readable"}, Title: "Readable issue", State: "Todo"})
	if err != nil {
		t.Fatal(err)
	}
	created := f.serve(t, hostedSharedRequest{user: &owner, method: http.MethodPost, target: "/example-org" + f.Base + "/work-items", body: string(raw), csrf: csrf, mutate: mutate})
	requireStatus(t, created, http.StatusOK)
	var issue tracker.NativeIssue
	decodeJSON(t, created, &issue)
	for _, path := range []string{"/example-org/work", fmt.Sprintf("/example-org/private-project-sentinel/issues/%d", issue.Number), "/example-org/private-project-sentinel/triage/ts_example"} {
		t.Run(path, func(t *testing.T) {
			response := f.serve(t, hostedSharedRequest{user: &owner, target: path, mutate: mutate})
			requireStatus(t, response, http.StatusOK)
			if !strings.Contains(response.Body.String(), `<meta name="detent-router-base" content="/example-org">`) {
				t.Fatal("readable page is missing its router base")
			}
		})
	}
	for _, path := range []string{"/example-org/missing-project/triage/ts_example", "/example-org/private-project-sentinel/triage/ts%20example"} {
		t.Run(path, func(t *testing.T) {
			requireStatus(t, f.serve(t, hostedSharedRequest{user: &owner, target: path, mutate: mutate}), http.StatusNotFound)
		})
	}
}

func TestHostedSharedEntryInvitationAcceptance(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	owner := f.member(t, "owner", "owner", "write")
	_ = owner
	invitation, err := f.Provider.Invite(t.Context(), "org_provider", "invitee@example.test", "member", "user_owner")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Repository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
		now := f.Now()
		return w.CreateAccessInvitation(t.Context(), accessstore.Invitation{OrganizationID: "org_security", ID: invitation.ID, Email: "invitee@example.test", Role: "member", CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	wrong := hubfixture.HostedUser{Identity: auth.Identity{Subject: "user_wrong", Email: "wrong@example.test", Hosted: &auth.HostedIdentity{Subject: "user_wrong", SessionID: "session_wrong"}}}
	invitee := hubfixture.HostedUser{Identity: auth.Identity{Subject: "user_invitee", Email: "invitee@example.test", Hosted: &auth.HostedIdentity{Subject: "user_invitee", SessionID: "session_invitee"}}}
	body := `{"token":"` + invitation.ID + `"}`
	for _, test := range []struct {
		name   string
		user   hubfixture.HostedUser
		status int
	}{
		{"different recipient", wrong, http.StatusForbidden},
		{"exact recipient", invitee, http.StatusNoContent},
		{"reused invitation", invitee, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.serve(t, hostedSharedRequest{user: &test.user, kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/invitations/accept", body: body})
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
	var members int
	if err := f.Repository.ReadTenant(t.Context(), "org_security", corestore.Serving, func(r tenantstore.Reader) error {
		member, err := r.AccessMember(t.Context(), "user_invitee")
		if err == nil && member.Active {
			members = 1
		}
		return err
	}); err != nil || members != 1 {
		t.Fatalf("invitee members = %d, %v", members, err)
	}
}

func TestHostedSharedBindingRequiresExplicitMigration(t *testing.T) {
	t.Parallel()
	key := hostedSharedKey(7)
	provider := hubfixture.NewHostedProvider()
	openHostedDB := func(cfg hubserver.Config) (*hubserver.Service, hubserver.Config, *hubtest.Details) {
		t.Helper()
		admin := hubtest.Database(t)
		connection := hubtest.PostgresConfig(t, admin, hubtest.WithMaxConnections(4))
		details := hubtest.NewDetails()
		cfg.DatabaseBackend, cfg.Postgres = hubserver.DatabasePostgres, &connection
		cfg.InitialAdminToken = []byte(testHubAdminToken)
		cfg.SecretKeys = hubfixture.SecretKeys(t)
		cfg.RunDetails = details
		cfg.Logger = discardLogger()
		repository := hubtest.RepositoryOn(t, admin, hubtest.WithMaxConnections(4))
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
		return service, cfg, details
	}
	reopenCfg := func(source, target hubserver.Config) hubserver.Config {
		target.DatabaseBackend, target.Postgres = source.DatabaseBackend, source.Postgres
		target.SecretKeys, target.RunDetails, target.Logger = source.SecretKeys, source.RunDetails, source.Logger
		target.InitialAdminToken = source.InitialAdminToken
		return target
	}
	origin := hubserver.Config{Hosted: &hostedplans.HostedConfig{OrganizationID: "org_security", WorkOSOrganizationID: "org_provider", BootstrapSubject: "user_owner", PublicURL: "https://hub.example.test", Provider: provider}}
	sharedCfg := func(generation int64) hubserver.Config {
		legacyPlans := hostedplans.PilotPlans()
		return hubserver.Config{Hosted: &hostedplans.HostedConfig{
			Plans: &legacyPlans, OrganizationID: "org_security", WorkOSOrganizationID: "org_provider", BootstrapSubject: "user_owner",
			PublicURL: "https://hub.example.test", StaffEmails: []string{"staff@example.test", "support@example.test"}, SupportActors: []string{"support@example.test"}, Provider: provider,
			SharedEntry: &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, Generation: generation},
		}}
	}
	service, originConfig, _ := openHostedDB(origin)
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := hubserver.Open(t.Context(), reopenCfg(originConfig, sharedCfg(1))); !errors.Is(err, hubserver.ErrHostedDatabaseBinding) {
		t.Fatalf("origin database opened in shared mode: %v", err)
	}
	sharedAdmin := hubtest.Database(t)
	sharedConn := hubtest.PostgresConfig(t, sharedAdmin, hubtest.WithMaxConnections(4))
	sharedBase := sharedCfg(1)
	sharedBase.DatabaseBackend, sharedBase.Postgres = hubserver.DatabasePostgres, &sharedConn
	sharedBase.InitialAdminToken = []byte(testHubAdminToken)
	sharedBase.SecretKeys = hubfixture.SecretKeys(t)
	sharedBase.RunDetails = hubtest.NewDetails()
	sharedBase.Logger = discardLogger()
	sharedRepo := hubtest.RepositoryOn(t, sharedAdmin, hubtest.WithMaxConnections(4))
	hubfixture.SeedHostedOrganization(t, sharedRepo, sharedBase,
		hubfixture.WithOrganizationName("Example organization", "local-organization"),
		hubfixture.WithAdminToken(testHubAdminToken),
		hubfixture.WithHubIdentity(),
		hubfixture.WithCursorSecret("fixture", "create"),
	)
	shared, err := hubserver.Open(t.Context(), sharedBase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedAdmin.ExecContext(t.Context(), "UPDATE hosted_tenant SET allocation_generation=2 WHERE organization_id=$1", "org_security"); err == nil {
		t.Fatal("generation changed without a migration record")
	}
	if _, err := sharedAdmin.ExecContext(t.Context(), "UPDATE hosted_tenant SET deployment='origin' WHERE organization_id=$1", "org_security"); err == nil {
		t.Fatal("deployment changed without a migration record")
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	matching, err := hubserver.Open(t.Context(), reopenCfg(sharedBase, sharedCfg(1)))
	if err != nil {
		t.Fatalf("matching PostgreSQL binding failed to reopen: %v", err)
	}
	if err := matching.Close(); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]hubserver.Config{
		"origin reopen":    origin,
		"stale generation": sharedCfg(2),
		"local reopen":     {},
		"different shared host": func() hubserver.Config {
			c := sharedCfg(1)
			c.Hosted.PublicURL = "https://other.example.test"
			return c
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			service, err := hubserver.Open(t.Context(), reopenCfg(sharedBase, cfg))
			if err == nil {
				_ = service.Close()
				t.Fatal("database opened with a mismatched binding")
			}
		})
	}
}

func TestHostedSharedSupportSessionAudit(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	f.member(t, "owner", "owner", "write")
	now := time.Now().UTC().Truncate(time.Second)
	support := hubfixture.HostedUser{Identity: auth.Identity{Subject: "user_owner", Email: "owner@example.test", Hosted: &auth.HostedIdentity{
		Subject: "user_owner", OrganizationID: "org_provider", SessionID: "session_support", CreatedAt: now, ExpiresAt: now.Add(time.Hour), SupportActor: "support@example.test", SupportReason: "troubleshooting",
	}}}
	f.Provider.AddSession(*support.Identity.Hosted)
	for range 2 {
		if response := f.serve(t, hostedSharedRequest{user: &support, target: "/organizations/org_security/organization"}); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "support@example.test is acting as owner@example.test") {
			t.Fatalf("support page status = %d", response.Code)
		}
	}
	unlisted := support
	unlistedHosted := *support.Identity.Hosted
	unlistedHosted.SupportActor, unlistedHosted.SessionID, unlistedHosted.SupportReason = "outsider@example.test", "session_outsider", "invalid"
	unlisted.Identity.Hosted = &unlistedHosted
	f.Provider.AddSession(unlistedHosted)
	if response := f.serve(t, hostedSharedRequest{user: &unlisted, target: "/organizations/org_security/organization"}); response.Code == http.StatusOK {
		t.Fatal("tenant accepted an invalid support reason")
	}
	binding := cloudassert.AuthorizationBinding("shared-user_owner", "org_security", "session_support")
	if response := f.serve(t, hostedSharedRequest{kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/sessions/revoke", body: `{"bindings":["` + binding + `"]}`}); response.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d", response.Code)
	}
	rows, err := f.Admin.QueryContext(t.Context(), "SELECT event, actual_actor, effective_user, reason FROM hosted_audit WHERE organization_id=$1 AND event LIKE 'session_%' ORDER BY id", "org_security")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []string
	for rows.Next() {
		var event, actor, effective, reason string
		if err := rows.Scan(&event, &actor, &effective, &reason); err != nil {
			t.Fatal(err)
		}
		if actor != "support@example.test" || effective != "user_owner" || reason != "troubleshooting" {
			t.Fatalf("audit row = %s %s %s %s", event, actor, effective, reason)
		}
		events = append(events, event)
	}
	if strings.Join(events, ",") != "session_started,session_ended" {
		t.Fatalf("support audit events = %v", events)
	}
}

func TestHostedSharedOwnerBootstrap(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	identity := func(subject string) *hubfixture.HostedUser {
		return &hubfixture.HostedUser{Identity: auth.Identity{Subject: subject, Email: subject + "@example.test", Hosted: &auth.HostedIdentity{Subject: subject}}}
	}
	if _, err := f.Provider.CreateMembership(t.Context(), "user_member", "org_provider", "member"); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"user_creator", "user_second_owner"} {
		if _, err := f.Provider.CreateMembership(t.Context(), subject, "org_provider", "owner"); err != nil {
			t.Fatal(err)
		}
	}
	body := `{"organization_name":"Created organization"}`
	for _, test := range []struct {
		name    string
		subject string
		body    string
		status  int
	}{
		{"not a provider member", "user_stranger", body, http.StatusForbidden},
		{"provider member without ownership", "user_member", body, http.StatusForbidden},
		{"missing name", "user_creator", `{"organization_name":""}`, http.StatusUnprocessableEntity},
		{"verified owner", "user_creator", body, http.StatusNoContent},
		{"repeat", "user_creator", body, http.StatusNoContent},
		{"second owner claim", "user_second_owner", body, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.serve(t, hostedSharedRequest{user: identity(test.subject), kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/owner/bootstrap", body: test.body})
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
	var name, role string
	if err := f.Repository.ReadTenant(t.Context(), "org_security", corestore.Serving, func(r tenantstore.Reader) error {
		organization, err := r.AccessOrganization(t.Context())
		if err != nil {
			return err
		}
		member, err := r.AccessMember(t.Context(), "user_creator")
		name, role = organization.Name, member.Role
		return err
	}); err != nil || name != "Created organization" || role != "owner" {
		t.Fatalf("bootstrap result = %q %q %v", name, role, err)
	}
	if response := f.serve(t, hostedSharedRequest{kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/health", body: `{}`}); response.Code != http.StatusOK {
		t.Fatalf("health = %d", response.Code)
	}
}
