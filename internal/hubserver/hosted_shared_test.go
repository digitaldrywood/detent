package hubserver

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type hostedSharedFixture struct {
	hostedSecurityFixture
	key ed25519.PrivateKey
}

func hostedSharedKey(seed byte) ed25519.PrivateKey {
	value := make([]byte, ed25519.SeedSize)
	for i := range value {
		value[i] = seed
	}
	return ed25519.NewKeyFromSeed(value)
}

func hostedSharedTestConfig(provider auth.HostedProvider, key ed25519.PrivateKey, generation int64) Config {
	legacyPlans := hostedplans.PilotPlans()
	return Config{Hosted: &hostedplans.HostedConfig{
		Plans: &legacyPlans, OrganizationID: "org_security", WorkOSOrganizationID: "org_provider", BootstrapSubject: "user_owner",
		PublicURL: "https://hub.example.test", StaffEmails: []string{"staff@example.test", "support@example.test"}, SupportActors: []string{"support@example.test"}, Provider: provider,
		SharedEntry: &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, Generation: generation},
	}}
}

func newHostedSharedFixture(t *testing.T, configure ...func(*Config)) hostedSharedFixture {
	t.Helper()
	key := hostedSharedKey(7)
	provider := newHostedSecurityProvider()
	cfg := hostedSharedTestConfig(provider, key, 1)
	for _, apply := range configure {
		apply(&cfg)
	}
	service := openHostedPostgresService(t, cfg)
	project := tracker.ProjectID("prj_security")
	seedHostedPostgresProject(t, service, project)
	return hostedSharedFixture{hostedSecurityFixture: hostedSecurityFixture{service: service, provider: provider, project: project, base: "/api/v2/organizations/org_security/projects/" + string(project)}, key: key}
}

// accessRole is the role the entry would read from the user's access token.
func (f hostedSharedFixture) accessRole(subject string) string {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	for _, member := range f.provider.members {
		if member.UserID == subject && member.Status == "active" {
			return member.Role.Slug
		}
	}
	return "member"
}

func (f hostedSharedFixture) claims(user *hostedSecurityUser, kind, method, target string, body []byte) cloudassert.Claims {
	now := time.Now()
	if f.service != nil && f.service.config.Clock != nil {
		now = f.service.config.Clock()
	}
	id, _ := cloudassert.NewID()
	claims := cloudassert.Claims{Issuer: "entry", Audience: "org_security", Generation: 1, Kind: kind, Method: method, Path: target, BodyDigest: cloudassert.BodyDigest(body), IssuedAt: now, ExpiresAt: now.Add(20 * time.Second), ID: id}
	if user != nil && kind == cloudassert.KindBrowser {
		hosted := user.identity.Hosted
		claims.Subject, claims.Email, claims.ProviderOrganization, claims.ProviderSession = hosted.Subject, user.identity.Email, hosted.OrganizationID, hosted.SessionID
		claims.SessionCreatedAt, claims.SessionExpiresAt = hosted.CreatedAt, hosted.ExpiresAt
		claims.SupportActor, claims.SupportReason = hosted.SupportActor, hosted.SupportReason
		claims.Role, claims.AccessExpiresAt = f.accessRole(hosted.Subject), now.Add(5*time.Minute)
		claims.Binding = cloudassert.AuthorizationBinding("shared-"+hosted.Subject, "org_security", hosted.SessionID)
		claims.CSRF = cloudassert.CSRFToken("shared-"+hosted.Subject, "org_security")
	}
	if user != nil && kind == cloudassert.KindService {
		claims.Subject, claims.Email, claims.ProviderSession = user.identity.Subject, user.identity.Email, user.identity.Hosted.SessionID
	}
	return claims
}

type hostedSharedRequest struct {
	headers  map[string]string
	user     *hostedSecurityUser
	kind     string
	method   string
	target   string
	body     string
	form     bool
	bearer   string
	csrf     string
	mutate   func(*cloudassert.Claims)
	unsigned bool
	signer   ed25519.PrivateKey
	cookie   string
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
	for name, value := range r.headers {
		request.Header.Set(name, value)
	}
	if r.form {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else if r.body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if r.bearer != "" {
		request.Header.Set("Authorization", "Bearer "+r.bearer)
	}
	if r.csrf != "" {
		request.Header.Set("X-CSRF-Token", r.csrf)
	}
	if r.cookie != "" {
		request.AddCookie(&http.Cookie{Name: hostedCookie, Value: r.cookie})
	}
	if !r.unsigned {
		claims := f.claims(r.user, r.kind, r.method, request.URL.RequestURI(), []byte(r.body))
		if r.mutate != nil {
			r.mutate(&claims)
		}
		signer := f.key
		if r.signer != nil {
			signer = r.signer
		}
		value, err := cloudassert.Sign(signer, claims)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(cloudassert.Header, value)
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func (f hostedSharedFixture) sessionCredential(t *testing.T, user hostedSecurityUser) hubapi.APICredential {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/organizations/org_security/organization", nil)
	claims := f.claims(&user, cloudassert.KindBrowser, request.Method, request.URL.RequestURI(), nil)
	session, binding, err := f.service.sharedAccessSession(t.Context(), f.service.echo.NewContext(request, httptest.NewRecorder()), claims)
	if err != nil {
		t.Fatal(err)
	}
	credential, _, err := f.service.hostedSharedCredential(t.Context(), session, binding, claims.Role)
	if err != nil {
		t.Fatal(err)
	}
	return credential
}

func (f hostedSharedFixture) member(t *testing.T, name, role, grant string, subjects ...string) hostedSecurityUser {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	subject := "user_" + name
	if len(subjects) > 0 {
		subject = subjects[0]
	}
	identity := auth.Identity{Subject: subject, Email: name + "@example.test", EmailVerified: true, Hosted: &auth.HostedIdentity{
		Subject: subject, OrganizationID: "org_provider", SessionID: "session_" + name, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}}
	f.provider.mu.Lock()
	f.provider.sessions[identity.Hosted.SessionID] = *identity.Hosted
	f.provider.mu.Unlock()
	membership, err := f.provider.CreateMembership(t.Context(), identity.Subject, "org_provider", role)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.addHostedMember(t.Context(), identity, membership); err != nil {
		t.Fatal(err)
	}
	user := hostedSecurityUser{identity: identity}
	if grant != "" {
		f.grant(t, user, grant == "write", false)
	}
	return user
}

func TestHostedSharedEntryRevokesSessionsAndChecksProvider(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t)
	owner := f.member(t, "owner", "owner", "write")
	viewer := f.member(t, "viewer", "viewer", "read")
	for _, handler := range []struct {
		name string
		call echo.HandlerFunc
	}{
		{"revocation", f.service.revokeHostedSharedSessions},
		{"owner bootstrap", f.service.bootstrapHostedSharedOwner},
		{"invitation acceptance", f.service.acceptHostedSharedInvitation},
		{"billing binding", f.service.hostedSharedBillingBinding},
		{"billing event", f.service.hostedSharedBillingEvent},
	} {
		for _, kind := range []string{"", cloudassert.KindBrowser, cloudassert.KindKey, cloudassert.KindMachine} {
			t.Run(handler.name+"/"+kind, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodPost, "/internal/v1/test", strings.NewReader(`{"bindings":["`+cloudassert.AuthorizationBinding("shared-user_owner", "org_security", "session_owner")+`"]}`))
				request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				response := httptest.NewRecorder()
				c := f.service.echo.NewContext(request, response)
				if kind != "" {
					c.Set(hostedSharedClaimsKey, f.claims(&owner, kind, request.Method, request.URL.Path, nil))
				}
				if err := handler.call(c); err != nil {
					t.Fatal(err)
				}
				if response.Code != http.StatusNotFound {
					t.Fatalf("status = %d, want not found: %s", response.Code, response.Body.String())
				}
			})
		}
	}
	target := f.base + "/work-items"
	if response := f.serve(t, hostedSharedRequest{user: &owner, target: target}); response.Code != http.StatusOK {
		t.Fatalf("owner read status = %d: %s", response.Code, response.Body.String())
	}
	binding := cloudassert.AuthorizationBinding("shared-user_owner", "org_security", "session_owner")
	revoke := f.serve(t, hostedSharedRequest{kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/sessions/revoke", body: `{"bindings":["` + binding + `"]}`})
	if revoke.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d: %s", revoke.Code, revoke.Body.String())
	}
	if response := f.serve(t, hostedSharedRequest{user: &owner, target: target}); response.Code == http.StatusOK {
		t.Fatal("revoked shared authorization still reads tenant content")
	}
	early := hostedSharedRequest{user: &viewer, target: target}
	earlyBinding := cloudassert.AuthorizationBinding("shared-user_viewer", "org_security", "session_viewer")
	if response := f.serve(t, hostedSharedRequest{kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/sessions/revoke", body: `{"bindings":["` + earlyBinding + `"]}`}); response.Code != http.StatusNoContent {
		t.Fatalf("early revoke status = %d", response.Code)
	}
	if response := f.serve(t, early); response.Code == http.StatusOK {
		t.Fatal("binding revoked before first use still reads tenant content")
	}
	f.provider.mu.Lock()
	delete(f.provider.sessions, "session_viewer")
	f.provider.mu.Unlock()
	if response := f.serve(t, hostedSharedRequest{user: &viewer, target: target}); response.Code == http.StatusOK {
		t.Fatal("ended provider session still reads tenant content")
	}
	stranger := hostedSecurityUser{identity: auth.Identity{Subject: "user_stranger", Email: "stranger@example.test", Hosted: &auth.HostedIdentity{Subject: "user_stranger", OrganizationID: "org_provider", SessionID: "session_stranger", CreatedAt: time.Now().Add(-time.Minute), ExpiresAt: time.Now().Add(time.Hour)}}}
	f.provider.mu.Lock()
	f.provider.sessions["session_stranger"] = *stranger.identity.Hosted
	f.provider.mu.Unlock()
	if response := f.serve(t, hostedSharedRequest{user: &stranger, target: target}); response.Code == http.StatusOK {
		t.Fatal("non-member assertion reads tenant content")
	}
}
