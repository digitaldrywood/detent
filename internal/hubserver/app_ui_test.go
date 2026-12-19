package hubserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

const appShellTestBody = `<!doctype html><html><head><link rel="icon" href="/static/app/conversation/favicon.svg"><script type="module" crossorigin src="/static/app/conversation/app.js"></script><link rel="stylesheet" crossorigin href="/static/app/conversation/app.css"></head><body><div id="root"></div></body></html>`

func appShellWant(base, signIn string) string {
	return `<!doctype html><html><head><meta name="detent-base-path" content="` + base + `"><meta name="detent-sign-in-path" content="` + signIn + `"><link rel="icon" href="` + base + `/static/app/conversation/favicon.svg"><script type="module" crossorigin src="` + base + `/static/app/conversation/app.js"></script><link rel="stylesheet" crossorigin href="` + base + `/static/app/conversation/app.css"></head><body><div id="root"></div></body></html>`
}

func withAppClientFS(fsys fs.FS) func(*Config) {
	return func(cfg *Config) { cfg.StaticFS = fsys }
}

func appClientBundle() fstest.MapFS {
	return fstest.MapFS{
		conversationClientShell:      &fstest.MapFile{Data: []byte(appShellTestBody)},
		conversationClientEntry:      &fstest.MapFile{Data: []byte("console.log(1)")},
		"fonts/Geist-Variable.woff2": &fstest.MapFile{Data: []byte("example-font")},
	}
}

func (f *browserHostedFixture) appRequest(t *testing.T, account, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, f.server.URL+path, nil)
	request.Header.Set("Origin", f.server.URL)
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
		request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func TestAppShellServing(t *testing.T) {
	t.Parallel()
	f := newPostgresBrowserHostedOrganizationFixture(t, true, "org_browser_preview", withAppClientFS(appClientBundle()))
	var projectSlug string
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), tracker.OrganizationID(f.service.config.Hosted.OrganizationID), corestore.Serving, func(r tenantstore.Reader) error {
		project, err := r.ProjectRecord(t.Context(), tracker.ProjectID(f.project))
		projectSlug = project.Core.Slug
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		account  string
		method   string
		path     string
		status   int
		location string
		shell    bool
	}{
		{name: "anonymous work", path: "/work/board", status: http.StatusSeeOther, location: "/login"},
		{name: "anonymous chat", path: "/chat/c/conv_1", status: http.StatusSeeOther, location: "/login"},
		{name: "work", account: "owner", path: "/work", status: http.StatusOK, shell: true},
		{name: "work item", account: "owner", path: "/work/items/item_1", status: http.StatusOK, shell: true},
		{name: "organization members", account: "owner", path: "/organization/members", status: http.StatusOK, shell: true},
		{name: "settings", account: "owner", path: "/settings/integration", status: http.StatusOK, shell: true},
		{name: "activity", account: "owner", path: "/activity", status: http.StatusOK, shell: true},
		{name: "thread", account: "owner", path: "/threads/th_any", status: http.StatusOK, shell: true},
		{name: "fleet", account: "owner", path: "/fleet", status: http.StatusOK, shell: true},
		{name: "diagnostics", account: "viewer", path: "/diagnostics", status: http.StatusOK, shell: true},
		{name: "chat", account: "owner", path: "/chat", status: http.StatusOK, shell: true},
		{name: "reporter landing", account: "owner", path: "/reporter", status: http.StatusOK, shell: true},
		{name: "my issues", account: "owner", path: "/my-issues", status: http.StatusOK, shell: true},
		{name: "connect ai", account: "owner", path: "/connect-ai", status: http.StatusOK, shell: true},
		{name: "viewer", account: "viewer", path: "/work", status: http.StatusOK, shell: true},
		{name: "head", account: "owner", method: http.MethodHead, path: "/work", status: http.StatusOK, shell: true},
		{name: "root", account: "owner", path: "/", status: http.StatusOK, shell: true},
		{name: "project settings by slug", account: "owner", path: "/projects/" + projectSlug + "/settings", status: http.StatusOK, shell: true},
		{name: "project settings by id", account: "owner", path: "/projects/" + f.project + "/settings", status: http.StatusOK, shell: true},
		{name: "unknown project settings", account: "owner", path: "/projects/unknown-project/settings", status: http.StatusNotFound},
		{name: "unauthorized project settings", account: "support-staff", path: "/projects/" + projectSlug + "/settings", status: http.StatusNotFound},
		{name: "anonymous project settings", path: "/projects/" + projectSlug + "/settings", status: http.StatusSeeOther, location: "/login"},
		{name: "project", account: "owner", path: "/projects/" + f.project, status: http.StatusOK, shell: true},
		{name: "project issue", account: "owner", path: "/projects/" + f.project + "/issues/wi_any", status: http.StatusNotFound},
		{name: "project issue change", account: "owner", path: "/projects/" + f.project + "/issues/wi_any/changes/chg_any", status: http.StatusNotFound},
		{name: "project changes", account: "owner", path: "/projects/" + f.project + "/changes", status: http.StatusOK, shell: true},
		{name: "unknown project", account: "owner", path: "/projects/prj_any", status: http.StatusNotFound},
		{name: "ungranted project events stay with the hub", account: "viewer", path: "/projects/prj_any/events", status: http.StatusNotFound},
		{name: "anonymous project", path: "/projects/prj_any", status: http.StatusSeeOther, location: "/login"},
		{name: "templ organization keeps its page", account: "owner", path: "/organization", status: http.StatusOK},
		{name: "staff root keeps the organization page", account: "staff", path: "/", status: http.StatusOK},
		{name: "staff support shell", account: "support-staff", path: "/support/org_browser", status: http.StatusOK, shell: true},
		{name: "anonymous support shell", path: "/support/org_browser", status: http.StatusSeeOther, location: "/login"},
		{name: "staff project remains denied", account: "support-staff", path: "/projects/" + f.project, status: http.StatusNotFound},
		{name: "anonymous login serves client", path: "/login", status: http.StatusOK, shell: true},
		{name: "login error serves client", path: "/login?error=no_membership", status: http.StatusOK, shell: true},
		{name: "unknown api", account: "owner", path: "/api/v2/unknown", status: http.StatusNotFound},
		{name: "unknown v1 api", account: "owner", path: "/api/v1/unknown", status: http.StatusNotFound},
		{name: "reserved auth", account: "owner", path: "/auth/unknown", status: http.StatusNotFound},
		{name: "reserved webhooks", account: "owner", path: "/webhooks/unknown", status: http.StatusNotFound},
		{name: "reserved health", account: "owner", path: "/health", status: http.StatusNotFound},
		{name: "reserved logout", account: "owner", path: "/logout", status: http.StatusNotFound},
		{name: "reserved api root", account: "owner", path: "/api", status: http.StatusNotFound},
		{name: "reserved app root", account: "owner", path: "/app", status: http.StatusNotFound},
		{name: "reserved app subtree", account: "owner", path: "/app/unknown", status: http.StatusNotFound},
		{name: "reserved auth root", account: "owner", path: "/auth", status: http.StatusNotFound},
		{name: "reserved webhooks root", account: "owner", path: "/webhooks", status: http.StatusNotFound},
		{name: "reserved static root", account: "owner", path: "/static", status: http.StatusNotFound},
		{name: "reserved metrics", account: "owner", path: "/metrics", status: http.StatusNotFound},
		{name: "mutation", account: "owner", method: http.MethodPost, path: "/work", status: http.StatusNotFound},
		{name: "root mutation", account: "owner", method: http.MethodPost, path: "/", status: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			method := test.method
			if method == "" {
				method = http.MethodGet
			}
			response := f.appRequest(t, test.account, method, test.path)
			browserHostedStatus(t, response, test.status)
			if got := response.Header().Get("Location"); got != test.location {
				t.Fatalf("location = %q, want %q", got, test.location)
			}
			if got := response.Body.String() == appShellWant("", "/login"); got != test.shell {
				t.Fatalf("shell served = %t, want %t: %s", got, test.shell, response.Body.String())
			}
			if !test.shell {
				return
			}
			if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
				t.Fatalf("content type = %q", got)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-cache" {
				t.Fatalf("cache control = %q", got)
			}
		})
	}
	t.Run("missing client bundle", func(t *testing.T) {
		f.service.config.StaticFS = fstest.MapFS{}
		response := f.appRequest(t, "owner", http.MethodGet, "/work")
		browserHostedStatus(t, response, http.StatusServiceUnavailable)
		var failure hubapi.APIErrorResponse
		decodeHubResponse(t, response, &failure)
		if failure.Code != "client_unavailable" {
			t.Fatalf("code = %q", failure.Code)
		}
	})
}

func TestConversationClientShellFor(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		content string
		base    string
		signIn  string
		want    string
	}{
		{name: "self-hosted", content: appShellTestBody, signIn: "/login", want: appShellWant("", "/login")},
		{name: "shared entry", content: appShellTestBody, base: "/organizations/org_a", signIn: "/organizations", want: appShellWant("/organizations/org_a", "/organizations")},
		{name: "no head", content: `<div id="root"></div>`, base: "/organizations/org_a", signIn: "/organizations", want: `<meta name="detent-base-path" content="/organizations/org_a"><meta name="detent-sign-in-path" content="/organizations"><div id="root"></div>`},
		{name: "escaped", content: "<head></head>", base: `/o/"x"`, signIn: "/login", want: `<head><meta name="detent-base-path" content="/o/&#34;x&#34;"><meta name="detent-sign-in-path" content="/login"></head>`},
		{name: "other static paths untouched", content: `<head><link href="/static/img/x.svg"></head>`, base: "/organizations/org_a", signIn: "/organizations", want: `<head><meta name="detent-base-path" content="/organizations/org_a"><meta name="detent-sign-in-path" content="/organizations"><link href="/static/img/x.svg"></head>`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := string(conversationClientShellFor([]byte(test.content), test.base, test.signIn)); got != test.want {
				t.Fatalf("shell = %s, want %s", got, test.want)
			}
		})
	}
}

func TestAppSharedEntry(t *testing.T) {
	t.Parallel()
	f := newOperatorSharedFixture(t, withAppClientFS(appClientBundle())).shared
	owner := f.member(t, "owner", "owner", "write")
	member := f.member(t, "member", "member", "write")
	viewer := f.member(t, "viewer", "viewer", "read")
	revoked := f.member(t, "revoked", "member", "read")
	revocation := `{"bindings":["` + cloudassert.AuthorizationBinding("shared-user_revoked", "org_security", "session_revoked") + `"]}`
	if response := f.serve(t, hostedSharedRequest{kind: cloudassert.KindService, method: http.MethodPost, target: "/internal/v1/sessions/revoke", body: revocation}); response.Code != http.StatusNoContent {
		t.Fatalf("revoke status = %d: %s", response.Code, response.Body.String())
	}
	prefix := "/organizations/org_security"
	csrf := func(user hostedSecurityUser) string {
		return cloudassert.CSRFToken("shared-"+user.identity.Subject, "org_security")
	}
	for _, test := range []struct {
		name        string
		user        *hostedSecurityUser
		target      string
		status      int
		location    string
		shell       bool
		contentType string
		body        string
	}{
		{name: "revoked work", user: &revoked, target: prefix + "/work", status: http.StatusSeeOther, location: "/organizations?switch=1"},
		{name: "revoked chat", user: &revoked, target: prefix + "/chat/c/conv_1", status: http.StatusSeeOther, location: "/organizations?switch=1"},
		{name: "work", user: &owner, target: prefix + "/work", status: http.StatusPermanentRedirect, location: "/org-security/work"},
		{name: "chat", user: &owner, target: prefix + "/chat?view=all", status: http.StatusPermanentRedirect, location: "/org-security/chat?view=all"},
		{name: "viewer settings", user: &viewer, target: prefix + "/settings/general", status: http.StatusPermanentRedirect, location: "/org-security/settings/general"},
		{name: "unscoped client route", user: &owner, target: "/work", status: http.StatusNotFound},
		{name: "unscoped bootstrap", user: &owner, target: "/app/bootstrap", status: http.StatusNotFound},
		{name: "unscoped static", user: &owner, target: "/static/app/conversation/app.js", status: http.StatusNotFound},
		{name: "scoped font", user: &owner, target: prefix + "/static/fonts/Geist-Variable.woff2", status: http.StatusOK, contentType: "font/woff2", body: "example-font"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.serve(t, hostedSharedRequest{user: test.user, target: test.target})
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			if test.body != "" && response.Body.String() != test.body {
				t.Fatalf("body = %q, want %q", response.Body.String(), test.body)
			}
			if got := response.Header().Get("Location"); got != test.location {
				t.Fatalf("location = %q, want %q", got, test.location)
			}
			if test.contentType != "" && !strings.HasPrefix(response.Header().Get("Content-Type"), test.contentType) {
				t.Fatalf("content type = %q, want %q", response.Header().Get("Content-Type"), test.contentType)
			}
			if got := response.Body.String() == appShellWant(prefix, "/organizations?switch=1"); got != test.shell {
				t.Fatalf("shell served = %t, want %t: %s", got, test.shell, response.Body.String())
			}
		})
	}
	for _, path := range []string{"/app/bootstrap", "/chat/bootstrap"} {
		t.Run("bootstrap "+path, func(t *testing.T) {
			response := f.serve(t, hostedSharedRequest{user: &owner, target: prefix + path, mutate: func(claims *cloudassert.Claims) { claims.PlatformRole = "admin" }})
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			var payload appBootstrap
			decodeHubResponse(t, response, &payload)
			if payload.BasePath != prefix || payload.SignInPath != "/organizations?switch=1" || payload.APIBase != "/api/v2/organizations/org_security" || payload.CSRFToken != csrf(owner) {
				t.Fatalf("bootstrap = %#v", payload)
			}
			if payload.Actor.PlatformRole != "admin" || payload.Actor.Subject != "user_owner" || payload.Actor.Role != "owner" || len(payload.Projects) != 1 || len(payload.Organizations) != 0 {
				t.Fatalf("bootstrap = %#v", payload)
			}
		})
	}
	t.Run("bootstrap per session csrf", func(t *testing.T) {
		response := f.serve(t, hostedSharedRequest{user: &viewer, target: prefix + "/app/bootstrap", mutate: func(claims *cloudassert.Claims) { claims.PlatformRole = "admin" }})
		var payload appBootstrap
		decodeHubResponse(t, response, &payload)
		if payload.Actor.PlatformRole != "admin" || payload.Actor.Role != "viewer" || payload.Actor.CanManage || payload.Actor.CanManageRunners || payload.CSRFToken != csrf(viewer) || payload.CSRFToken == csrf(owner) {
			t.Fatalf("viewer csrf = %q", payload.CSRFToken)
		}
	})
	t.Run("bootstrap revoked", func(t *testing.T) {
		if response := f.serve(t, hostedSharedRequest{user: &revoked, target: prefix + "/app/bootstrap"}); response.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
	})
	for _, test := range []struct {
		name       string
		state      string
		acceptedBy string
		status     int
	}{
		{name: "bootstrap completes provider-accepted invitation", state: "accepted", acceptedBy: "user_joiner", status: http.StatusOK},
		{name: "bootstrap refuses invitation accepted by another user", state: "accepted", acceptedBy: "user_other", status: http.StatusForbidden},
		{name: "bootstrap leaves a pending invitation for the explicit join", state: "pending", status: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			subject := "user_joiner_" + test.state + "_" + strconv.Itoa(test.status)
			acceptedBy := test.acceptedBy
			if acceptedBy == "user_joiner" {
				acceptedBy = subject
			}
			email := subject + "@example.test"
			joiner := hostedSecurityUser{identity: auth.Identity{Subject: subject, Email: email, EmailVerified: true, Hosted: &auth.HostedIdentity{Subject: subject, OrganizationID: "org_provider", SessionID: "session_" + subject, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}}
			id := "invitation_" + subject
			f.provider.mu.Lock()
			f.provider.sessions[joiner.identity.Hosted.SessionID] = *joiner.identity.Hosted
			f.provider.invitations[id] = auth.Invitation{ID: id, Email: email, OrganizationID: "org_provider", State: test.state, AcceptedUserID: acceptedBy, ExpiresAt: now.Add(time.Hour)}
			f.provider.mu.Unlock()
			if test.state == "accepted" {
				if _, err := f.provider.CreateMembership(t.Context(), subject, "org_provider", "admin"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateAccessInvitation(t.Context(), accessstore.Invitation{OrganizationID: "org_security", ID: id, Email: email, Role: "admin", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
					return err
				}
				return w.CreateAccessInvitationGrant(t.Context(), accessstore.InvitationGrant{OrganizationID: "org_security", InvitationID: id, ProjectID: f.project, CanWrite: true})
			}); err != nil {
				t.Fatal(err)
			}
			response := f.serve(t, hostedSharedRequest{user: &joiner, target: prefix + "/app/bootstrap"})
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			var members, accepted int
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), "org_security", corestore.Serving, func(r tenantstore.Reader) error {
				member, err := r.AccessMember(t.Context(), subject)
				if err != nil && !errors.Is(err, corestore.ErrNotFound) {
					return err
				}
				if member.Active && member.Role == "admin" {
					members++
				}
				invitation, err := r.AccessInvitation(t.Context(), id)
				if invitation.AcceptedUserID == subject {
					accepted++
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			want := 0
			if test.status == http.StatusOK {
				want = 1
				var payload appBootstrap
				decodeHubResponse(t, response, &payload)
				if payload.Actor.Role != "admin" || len(payload.Projects) != 1 {
					t.Fatalf("bootstrap = %#v", payload)
				}
			}
			if members != want || accepted != want {
				t.Fatalf("members = %d, accepted = %d, want %d", members, accepted, want)
			}
			if provider, _ := f.provider.Invitation(t.Context(), id); provider.State != test.state {
				t.Fatalf("provider invitation state = %q, want %q", provider.State, test.state)
			}
		})
	}
	t.Run("updates", func(t *testing.T) {
		if response := f.serve(t, hostedSharedRequest{user: &member, target: prefix + "/app/updates"}); response.Code != http.StatusNotFound {
			t.Fatalf("ungranted status = %d: %s", response.Code, response.Body.String())
		}
		if response := f.serve(t, hostedSharedRequest{user: &revoked, target: prefix + "/app/updates"}); response.Code != http.StatusUnauthorized {
			t.Fatalf("revoked status = %d: %s", response.Code, response.Body.String())
		}
		response := f.serve(t, hostedSharedRequest{user: &owner, target: prefix + "/app/updates"})
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", response.Code, response.Body.String())
		}
		var payload appUpdates
		decodeHubResponse(t, response, &payload)
		if payload.Source != "hub" || payload.Client != f.service.clientBuild || len(payload.Runners) != 0 {
			t.Fatalf("updates = %#v", payload)
		}
	})
}

func TestAppReserved(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "/api/v2/organizations", want: true},
		{path: "/auth/oidc/start", want: true},
		{path: "/webhooks/stripe", want: true},
		{path: "/static/app/conversation/app.js", want: true},
		{path: "/api", want: true},
		{path: "/app", want: true},
		{path: "/app/bootstrap", want: true},
		{path: "/auth", want: true},
		{path: "/webhooks", want: true},
		{path: "/static", want: true},
		{path: "/metrics", want: true},
		{path: "/health", want: true},
		{path: "/invite", want: true},
		{path: "/logout", want: true},
		{path: "/healthy"},
		{path: "/invites"},
		{path: "/apis"},
		{path: "/application"},
		{path: "/metrics/x"},
		{path: "/work"},
		{path: "/"},
	} {
		t.Run(test.path, func(t *testing.T) {
			t.Parallel()
			if got := appReserved(test.path); got != test.want {
				t.Fatalf("appReserved(%q) = %t, want %t", test.path, got, test.want)
			}
		})
	}
}

func TestAppBootstrapPayload(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	browserHostedStatus(t, f.appRequest(t, "", http.MethodGet, "/app/bootstrap"), http.StatusUnauthorized)
	browserHostedStatus(t, f.appRequest(t, "staff", http.MethodGet, "/app/bootstrap"), http.StatusForbidden)
	f.provider.mu.Lock()
	user := f.provider.users["user_browser_owner"]
	user.FirstName = "Example"
	user.LastName = "Person"
	user.ProfilePictureURL = "https://workoscdn.com/avatar.png"
	f.provider.users["user_browser_owner"] = user
	f.provider.mu.Unlock()
	for _, path := range []string{"/app/bootstrap", "/chat/bootstrap"} {
		t.Run(path, func(t *testing.T) {
			response := f.appRequest(t, "owner", http.MethodGet, path)
			browserHostedStatus(t, response, http.StatusOK)
			var raw map[string]json.RawMessage
			decodeHubResponse(t, response, &raw)
			keys := make([]string, 0, len(raw))
			for key := range raw {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			if want := "actor,api_base,base_path,capabilities,csrf_token,feature,has_unread,organization,organizations,plan,preferences,projects,sign_in_path,support"; strings.Join(keys, ",") != want {
				t.Fatalf("keys = %v, want %s", keys, want)
			}
			for field, want := range map[string]string{
				"capabilities": `{"coordinator":false,"attachments":false}`,
				"feature":      `{"conversation":false,"workspaces":false}`,
				"preferences":  `{"models":[],"efforts":[],"access":[]}`,
				"support":      `null`,
			} {
				if got := string(raw[field]); got != want {
					t.Fatalf("%s = %s, want %s", field, got, want)
				}
			}
			var payload appBootstrap
			decodeHubResponse(t, response, &payload)
			if payload.Organization.ID != "org_browser_preview" || payload.Organization.Name == "" || !payload.Organization.Current {
				t.Fatalf("organization = %#v", payload.Organization)
			}
			if len(payload.Organizations) != 1 || payload.Organizations[0].ID != "org_browser_preview" || !payload.Organizations[0].Current || payload.Organizations[0].Name != payload.Organization.Name || payload.Organizations[0].PublicURL == "" {
				t.Fatalf("organizations = %#v", payload.Organizations)
			}
			if payload.Actor.Subject != "user_browser_owner" || payload.Actor.Role != "owner" || payload.Actor.Email != "owner@example.test" || !payload.Actor.CanManage || payload.Actor.PrincipalID == "" || payload.Actor.FirstName != "Example" || payload.Actor.LastName != "Person" || payload.Actor.ProfilePictureURL != "https://workoscdn.com/avatar.png" {
				t.Fatalf("actor = %#v", payload.Actor)
			}
			if len(payload.Projects) != 2 || !payload.Projects[0].CanWrite || payload.Projects[0].Profile != "native" {
				t.Fatalf("projects = %#v", payload.Projects)
			}
			if payload.APIBase != "/api/v2/organizations/org_browser_preview" || payload.CSRFToken != hostedCSRF(f.cookies["owner"].Value) || payload.BasePath != "" || payload.SignInPath != "/login" {
				t.Fatalf("bootstrap = %#v", payload)
			}
			if payload.Plan == nil || payload.Plan.ID == "" || payload.Plan.WindowEndsAt == "" {
				t.Fatalf("plan = %#v", payload.Plan)
			}
		})
	}
	t.Run("storage warning", func(t *testing.T) {
		bootstrap := func() appBootstrap {
			t.Helper()
			response := f.appRequest(t, "owner", http.MethodGet, "/app/bootstrap")
			browserHostedStatus(t, response, http.StatusOK)
			var payload appBootstrap
			decodeHubResponse(t, response, &payload)
			if payload.Plan == nil {
				t.Fatal("bootstrap has no plan")
			}
			return payload
		}
		if warning := bootstrap().Plan.StorageWarning; warning != nil {
			t.Fatalf("organization with room received warning %+v", warning)
		}
		var allowance int64
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_browser_preview", corestore.Serving, func(w tenantstore.Writer) error {
			entitlement, err := hubapi.FeatureResult(f.service.database.plansService().EntitlementRecord(t.Context(), w, f.service.config.Clock()))
			if err != nil {
				return err
			}
			allowance = entitlement.Allowances["collaboration_bytes"]
			used, err := w.CollaborationBytes(t.Context())
			if err != nil {
				return err
			}
			_, err = w.AdjustCollaborationBytes(t.Context(), allowance-allowance/20-used, allowance)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		warning := bootstrap().Plan.StorageWarning
		if warning == nil || warning.AllowanceBytes != allowance || warning.UsedBytes != allowance-allowance/20 || !strings.HasPrefix(warning.Message, "Storage is 9") {
			t.Fatalf("nearly full organization warning=%+v allowance=%d", warning, allowance)
		}
	})
	t.Run("viewer cannot write", func(t *testing.T) {
		response := f.appRequest(t, "viewer", http.MethodGet, "/app/bootstrap")
		browserHostedStatus(t, response, http.StatusOK)
		var payload appBootstrap
		decodeHubResponse(t, response, &payload)
		if payload.Actor.CanManage || payload.Actor.CanManageRunners || len(payload.Projects) != 1 || payload.Projects[0].ID != f.project || payload.Projects[0].CanWrite {
			t.Fatalf("viewer bootstrap = %#v", payload)
		}
	})
	t.Run("runner grants", func(t *testing.T) {
		response := f.appRequest(t, "owner", http.MethodGet, "/app/bootstrap")
		browserHostedStatus(t, response, http.StatusOK)
		var payload appBootstrap
		decodeHubResponse(t, response, &payload)
		if !payload.Actor.CanManageRunners || !payload.Projects[0].CanManageRunners {
			t.Fatalf("owner bootstrap = %#v", payload)
		}
	})
}

func TestConversationClientIdentity(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 12, 8, 30, 0, 0, time.FixedZone("CEST", 2*60*60))
	bundle := func(body string) fstest.MapFS {
		return fstest.MapFS{conversationClientEntry: &fstest.MapFile{Data: []byte(body)}}
	}
	for _, test := range []struct {
		name    string
		fsys    fs.FS
		version string
		want    appClientBuild
	}{
		{name: "missing bundle", fsys: fstest.MapFS{}, version: "v1.2.3", want: appClientBuild{Version: "v1.2.3", ServedAt: "2026-09-12T06:30:00Z"}},
		{name: "version is trimmed", fsys: fstest.MapFS{}, version: "  v1.2.3\n", want: appClientBuild{Version: "v1.2.3", ServedAt: "2026-09-12T06:30:00Z"}},
		{name: "unversioned hub still identifies its bundle", fsys: bundle("console.log(1)"), want: appClientBuild{Build: sha256Hex("console.log(1)"), ServedAt: "2026-09-12T06:30:00Z"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := conversationClientIdentity(test.fsys, test.version, at); got != test.want {
				t.Fatalf("identity = %#v, want %#v", got, test.want)
			}
		})
	}
	t.Run("a changed bundle is a changed build", func(t *testing.T) {
		t.Parallel()
		first := conversationClientIdentity(bundle("console.log(1)"), "v1.2.3", at)
		second := conversationClientIdentity(bundle("console.log(2)"), "v1.2.3", at)
		if first.Build == "" || first.Build == second.Build {
			t.Fatalf("builds = %q and %q", first.Build, second.Build)
		}
		again := conversationClientIdentity(bundle("console.log(1)"), "v1.2.3", at.Add(time.Hour))
		if again.Build != first.Build || again.ServedAt == first.ServedAt {
			t.Fatalf("restart = %#v, first = %#v", again, first)
		}
	})
}

func TestRunnerBehind(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		current  string
		reported string
		minimum  string
		want     bool
		refused  bool
	}{
		{name: "same build", current: "v1.2.3", reported: "v1.2.3"},
		{name: "older build", current: "v1.2.4", reported: "v1.2.3", want: true},
		{name: "older minor", current: "v1.10.0", reported: "v1.9.9", want: true},
		{name: "prerelease of the hub's build", current: "v1.2.4", reported: "v1.2.4-rc.1", want: true},
		{name: "newer build", current: "v1.2.3", reported: "v1.2.4"},
		{name: "unprefixed versions", current: "1.2.4", reported: "1.2.3", want: true},
		{name: "older supported release", current: "v0.117.60", reported: "v0.117.57", want: true},
		{name: "below supported minimum", current: "v0.117.60", reported: "v0.117.55", want: true, refused: true},
		{name: "unprefixed below supported minimum", current: "0.117.60", reported: "0.117.55", want: true, refused: true},
		{name: "prerelease below supported minimum", current: "v0.117.60", reported: "v0.117.56-rc.1", want: true, refused: true},
		{name: "build metadata at minimum", current: "v0.117.60", reported: "v0.117.56+local", want: true},
		{name: "hub predates supported minimum", current: "v0.117.50", reported: "v0.117.49", minimum: "v0.117.50", want: true, refused: true},
		{name: "not a release version", current: "v1.2.3", reported: "abc123"},
		{name: "runner never reported", current: "v1.2.3", reported: ""},
		{name: "runner on a development build", current: "v1.2.3", reported: "dev"},
		{name: "hub on a development build", current: "dev", reported: "v1.2.3"},
		{name: "neither is versioned", current: "", reported: ""},
		{name: "whitespace is not a version", current: "v1.2.3", reported: "  "},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			minimum := minimumRunnerVersion(test.current)
			if test.minimum != "" && minimum != test.minimum {
				t.Fatalf("published minimum = %q, want %q", minimum, test.minimum)
			}
			wantReason := ""
			if test.refused {
				wantReason = "Too old to take work, needs " + minimum
			}
			if got := runnerClaimRefusal(minimum, test.reported); got != wantReason {
				t.Fatalf("claim refusal = %q, want %q", got, wantReason)
			}
			if got := runnerBehind(test.current, test.reported); got != test.want {
				t.Fatalf("runnerBehind(%q, %q) = %v, want %v", test.current, test.reported, got, test.want)
			}
		})
	}
}

func TestAppUpdates(t *testing.T) {
	t.Parallel()
	f := newPostgresBrowserHostedOrganizationFixture(t, true, "org_browser_preview", withAppClientFS(appClientBundle()))
	read := func(t *testing.T, account string) appUpdates {
		t.Helper()
		response := f.appRequest(t, account, http.MethodGet, "/app/updates")
		browserHostedStatus(t, response, http.StatusOK)
		var payload appUpdates
		decodeHubResponse(t, response, &payload)
		return payload
	}
	for _, test := range []struct {
		account string
		status  int
	}{
		{status: http.StatusUnauthorized},
		{account: "staff", status: http.StatusForbidden},
		{account: "wrong-organization", status: http.StatusForbidden},
		{account: "invitee", status: http.StatusForbidden},
		{account: "viewer", status: http.StatusNotFound},
	} {
		t.Run("denied "+test.account, func(t *testing.T) {
			response := f.appRequest(t, test.account, http.MethodGet, "/app/updates")
			browserHostedStatus(t, response, test.status)
		})
	}
	browserHostedStatus(t, f.appRequest(t, "owner", http.MethodGet, "/app/updates"), http.StatusOK)
	browserHostedStatus(t, f.appRequest(t, "viewer", http.MethodGet, "/app/updates"), http.StatusNotFound)
	payload := read(t, "owner")
	if payload.Source != "hub" || payload.Current != strings.TrimSpace(f.service.config.Version) {
		t.Fatalf("report = %#v", payload)
	}
	if payload.Client != f.service.clientBuild || payload.Client.Build != sha256Hex("console.log(1)") {
		t.Fatalf("client = %#v, want %#v", payload.Client, f.service.clientBuild)
	}
	if len(payload.Runners) != 0 || payload.BehindCount != 0 {
		t.Fatalf("an unenrolled organization reports %#v", payload)
	}

	f.service.config.Version = "v0.117.60"
	behind := enrollAppRunner(t, f, "Athens", "v0.117.55")
	offline := enrollAppRunner(t, f, "Cairo", "v0.117.57")
	revoked := enrollAppRunner(t, f, "Delhi", "v0.110.0")
	up := enrollAppRunner(t, f, "Dublin", "v0.117.60")
	ahead := enrollAppRunner(t, f, "Essen", "v0.118.0")
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(writer tenantstore.Writer) error {
		identity, err := writer.RunnerIdentity(t.Context(), string(offline.RunnerID))
		if err != nil {
			return err
		}
		identity.LastHeartbeatAt = f.service.config.Clock().Add(-2 * runnerauth.HeartbeatTimeout)
		if err := writer.UpdateRunnerIdentity(t.Context(), identity); err != nil {
			return err
		}
		identity, err = writer.RunnerIdentity(t.Context(), string(revoked.RunnerID))
		if err != nil {
			return err
		}
		return writer.RevokeAccessCredential(t.Context(), identity.TokenID, f.service.config.Clock())
	}); err != nil {
		t.Fatal(err)
	}

	payload = read(t, "owner")
	if payload.Current != "v0.117.60" || payload.MinimumRunnerVersion != "0.117.56" || payload.BehindCount != 1 || len(payload.Runners) != 4 {
		t.Fatalf("report = %#v", payload)
	}
	for index, want := range []appUpdateRunner{
		{RunnerID: behind.RunnerID, DisplayName: "Athens", Version: "v0.117.55", Online: true, Behind: true, ClaimRefusalReason: "Too old to take work, needs 0.117.56"},
		{RunnerID: offline.RunnerID, DisplayName: "Cairo", Version: "v0.117.57"},
		{RunnerID: up.RunnerID, DisplayName: "Dublin", Version: "v0.117.60", Online: true},
		{RunnerID: ahead.RunnerID, DisplayName: "Essen", Version: "v0.118.0", Online: true},
	} {
		if payload.Runners[index] != want {
			t.Fatalf("runner %d = %#v, want %#v", index, payload.Runners[index], want)
		}
	}

	var fleet hostedFleetResponse
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
	if fleet.MinimumRunnerVersion != payload.MinimumRunnerVersion {
		t.Fatalf("fleet and update minimum differ: %#v, %#v", fleet, payload)
	}
	for _, update := range payload.Runners {
		index := slices.IndexFunc(fleet.Runners, func(runner hostedFleetRunner) bool { return runner.ID == update.RunnerID })
		if index < 0 || fleet.Runners[index].ClaimRefusalReason != update.ClaimRefusalReason {
			t.Fatalf("fleet and update refusal differ: %#v, %#v", fleet.Runners, update)
		}
	}

	f.service.config.Version = "operator-landed-a69c4b1dd060"
	operator := read(t, "owner")
	if operator.Current != f.service.config.Version || operator.Source != "hub" || operator.MinimumRunnerVersion != "" || operator.BehindCount != 0 {
		t.Fatalf("operator Hub build was reported as a runner release: %#v", operator)
	}
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
	if fleet.Current != operator.Current || fleet.MinimumRunnerVersion != "" {
		t.Fatalf("fleet operator build = %#v", fleet)
	}
	f.service.config.Version = "v0.117.60"

	heartbeat := "/api/v2/organizations/org_browser_preview/projects/" + f.project + "/machines/" + string(behind.MachineID) + "/heartbeat"
	browserHostedStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, heartbeat, behind.Credential, map[string]any{"display_name": "Athens", "capacity": 1, "version": "v0.117.60"}), http.StatusOK)
	payload = read(t, "owner")
	if payload.BehindCount != 0 || payload.Runners[0].Version != "v0.117.60" || payload.Runners[0].Behind {
		t.Fatalf("after upgrade heartbeat = %#v", payload)
	}
}

func TestAppUpdatesPostgresProjectionAndFreshAuthorization(t *testing.T) {
	t.Parallel()
	repository := projectRecordPostgres(t)
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)
	organization := tracker.OrganizationID("org_app_updates")
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(writer tenantstore.Writer) error {
		if err := writer.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: organization, Name: "Example", CreatedAt: now}); err != nil {
			return err
		}
		if err := writer.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: organization, ProviderID: "provider_example"}); err != nil {
			return err
		}
		if _, err := writer.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: "project_example", Name: "Example", Profile: "native"}, States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}}}); err != nil {
			return err
		}
		if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "runner_token", Name: "Runner", Hash: apikey.HashToken("example-runner-token"), Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
			return err
		}
		if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: "runner_token_second", Name: "Second runner", Hash: apikey.HashToken("example-runner-token-second"), Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
			return err
		}
		if err := writer.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "machine_example", Hostname: "example", DisplayName: "Example runner", Capacity: 1, Version: "v1.2.4"}); err != nil {
			return err
		}
		if err := writer.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "machine_second", Hostname: "second.example", DisplayName: "Second runner", Capacity: 1, Version: "v1.2.4"}); err != nil {
			return err
		}
		if err := writer.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "enrollment_example", RunnerID: "runner_example", MachineID: "machine_example", TokenHash: apikey.HashToken("example-enrollment-token"), Scope: "projects", Operations: []string{"read"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour), CreatedBy: "example"}); err != nil {
			return err
		}
		if err := writer.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: "enrollment_second", RunnerID: "runner_second", MachineID: "machine_second", TokenHash: apikey.HashToken("second-enrollment-token"), Scope: "projects", Operations: []string{"read"}, CreatedAt: now, ExpiresAt: now.Add(time.Hour), CreatedBy: "example"}); err != nil {
			return err
		}
		if err := writer.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: "runner_example", MachineID: "machine_example", TokenID: "runner_token", EnrollmentID: "enrollment_example", Scope: "projects", Operations: []string{"read"}, DisplayName: "Example runner", CapacityLimit: 1, ReportedCapacity: 1, CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastHeartbeatAt: now}); err != nil {
			return err
		}
		return writer.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: "runner_second", MachineID: "machine_second", TokenID: "runner_token_second", EnrollmentID: "enrollment_second", Scope: "projects", Operations: []string{"read"}, DisplayName: "Second runner", CapacityLimit: 1, ReportedCapacity: 1, CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastHeartbeatAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	service := &Service{database: &database{}, config: Config{TenantRepository: repository, Hosted: &hostedplans.HostedConfig{OrganizationID: string(organization)}, Version: "v1.2.4", Clock: func() time.Time { return now }}}
	credential := hubapi.APICredential{ID: "operator_example", Hash: "example-hash", Scope: hubapi.APIScopeOperator, Hosted: &auth.HostedIdentity{Subject: "user_example", OrganizationID: "provider_example"}, HostedRole: "owner"}
	updates, err := service.readAppUpdates(t.Context(), credential)
	if err != nil {
		t.Fatal(err)
	}
	if len(updates.Runners) != 2 || updates.Runners[0].RunnerID != "runner_example" || updates.Runners[0].DisplayName != "Example runner" || updates.Runners[0].Version != "v1.2.4" || !updates.Runners[0].Online || updates.Runners[0].Behind || updates.Runners[1].RunnerID != "runner_second" || updates.Runners[1].DisplayName != "Second runner" || updates.Runners[1].Version != "v1.2.4" || !updates.Runners[1].Online || updates.Runners[1].Behind {
		t.Fatalf("updates=%+v", updates)
	}
	member := credential
	member.HostedRole = "member"
	if _, err := service.readAppUpdates(t.Context(), member); err == nil {
		t.Fatal("member without manage_runner grants read runner updates")
	}
	revoked := false
	resolve := func(context.Context) (hubapi.APICredential, error) {
		if revoked {
			return hubapi.APICredential{}, operatortool.ErrAccessDenied
		}
		return credential, nil
	}
	identity := hubscope.OperatorIdentity(credential, string(organization))
	ctx := context.WithValue(t.Context(), hubOperatorResolverKey{}, resolve)
	ctx = operatortool.WithConnection(ctx, operatortool.Connection{Identity: identity, Resolve: func(ctx context.Context) (operatortool.Authority, error) {
		current, err := resolve(ctx)
		if err != nil {
			return operatortool.Authority{}, err
		}
		return operatortool.Authority{Identity: hubscope.OperatorIdentity(current, string(organization)), Check: func(context.Context, operatortool.Requirement) error { return nil }}, nil
	}})
	executor := hostedContextExecutor{service: service}
	if _, _, err := executor.credential(ctx, operatortool.AppUpdates, ""); err != nil {
		t.Fatalf("current credential authorization failed: %v", err)
	}
	revoked = true
	if _, _, err := executor.credential(ctx, operatortool.AppUpdates, ""); err == nil {
		t.Fatal("revoked current credential remained authorized")
	}
}

type appTestRunner struct {
	runnerauth.Binding
	Credential string
}

func enrollAppRunner(t *testing.T, f *browserHostedFixture, name string, version string, operations ...string) appTestRunner {
	t.Helper()
	organization := "/api/v2/organizations/org_browser_preview"
	binding := runnerauth.NewBinding()
	request := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{tracker.ProjectID(f.project)}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 900}
	request.Operations = append(request.Operations, operations...)
	response := f.setupRequest(t, "owner", http.MethodPost, organization+"/runner-enrollments", request)
	browserHostedStatus(t, response, http.StatusCreated)
	var enrollment runnerauth.Enrollment
	decodeHubResponse(t, response, &enrollment)
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: strings.ToLower(name) + ".example.test", DisplayName: name, Capacity: 1, Version: version}
	browserHostedStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, organization+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
	return appTestRunner{Binding: binding, Credential: credential}
}

func TestAppBootstrapWorkspaceAvailability(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                         string
		service, terminal            bool
		isolation, account, mutation string
		wantFiles, wantTerminal      bool
	}{
		{name: "disabled service", isolation: "container"},
		{name: "terminal disabled", service: true, isolation: "container", wantFiles: true},
		{name: "supported terminal", service: true, terminal: true, isolation: "container", wantFiles: true, wantTerminal: true},
		{name: "Mac user under sandbox policy", service: true, terminal: true, isolation: "user", wantFiles: true},
		{name: "viewer", service: true, terminal: true, isolation: "container", account: "viewer"},
		{name: "stale report", service: true, terminal: true, isolation: "container", mutation: "stale report"},
		{name: "revoked runner", service: true, terminal: true, isolation: "container", mutation: "revoked runner"},
		{name: "missing project grant", service: true, terminal: true, isolation: "container", mutation: "missing project grant"},
		{name: "disabled runner", service: true, terminal: true, isolation: "container", mutation: "disabled runner"},
		{name: "missing claim operation", service: true, terminal: true, isolation: "container", mutation: "missing claim operation"},
		{name: "missing runner grant", service: true, terminal: true, isolation: "container", mutation: "missing runner grant", wantFiles: true},
		{name: "missing write grant", service: true, terminal: true, isolation: "container", mutation: "missing write grant"},
		{name: "split capabilities", service: true, terminal: true, isolation: "container", mutation: "split capabilities"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPostgresBrowserHostedFixtureServing(t, true, "org_browser_preview", false, func(config *Config) {
				if test.service {
					config.Workspace = &WorkspaceConfig{Enabled: true, Terminal: WorkspaceTerminalConfig{Enabled: test.terminal}}
				}
			})
			operations := []string{runnerauth.Claim}
			if test.mutation == "missing claim operation" {
				operations = nil
			}
			runner := enrollAppRunner(t, f, "Workspace", "test", operations...)
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(writer tenantstore.Writer) error {
				identity, err := writer.RunnerIdentity(t.Context(), string(runner.RunnerID))
				if err != nil {
					return err
				}
				capabilities := workspacesession.Capabilities{Files: true, Exec: true, Terminal: true}
				switch test.mutation {
				case "stale report":
					identity.LastHeartbeatAt = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				case "revoked runner":
					if err := writer.RevokeAccessCredential(t.Context(), identity.TokenID, f.service.config.Clock()); err != nil {
						return err
					}
				case "missing project grant":
					for _, project := range []tracker.ProjectID{tracker.ProjectID(f.project), tracker.ProjectID(f.privateProject)} {
						if err := writer.DeleteAccessTokenGrant(t.Context(), identity.TokenID, project); err != nil {
							return err
						}
					}
				case "disabled runner":
					identity.State = "disabled"
					if err := writer.UpdateRunnerRouting(t.Context(), identity.Revision, identity); err != nil {
						return err
					}
				case "missing runner grant", "missing write grant":
					owner, err := writer.AccessMember(t.Context(), "user_browser_owner")
					if err != nil {
						return err
					}
					owner.Role = "member"
					if err := writer.UpdateAccessMember(t.Context(), owner); err != nil {
						return err
					}
					for _, project := range []string{f.project, f.privateProject} {
						grant := accessstore.ProjectGrant{OrganizationID: f.service.accessOrganization(), UserID: owner.UserID, ProjectID: tracker.ProjectID(project), CanWrite: true, ManageRunner: true}
						if test.mutation == "missing runner grant" {
							grant.ManageRunner = false
						} else {
							grant.CanWrite = false
						}
						if err := writer.SetAccessProjectGrant(t.Context(), grant); err != nil {
							return err
						}
						if err := writer.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: grant.OrganizationID, TokenID: owner.PrincipalID, ProjectID: grant.ProjectID}); err != nil {
							return err
						}
					}
				case "split capabilities":
					capabilities.Exec = false
				}
				if err := writer.UpdateRunnerIdentity(t.Context(), identity); err != nil {
					return err
				}
				return writer.ReplaceRunnerWorkspaceReport(t.Context(), string(runner.RunnerID), capabilities, test.isolation)
			}); err != nil {
				t.Fatal(err)
			}

			account := test.account
			if account == "" {
				account = "owner"
			}
			response := f.appRequest(t, account, http.MethodGet, "/app/bootstrap")
			browserHostedStatus(t, response, http.StatusOK)
			var payload appBootstrap
			decodeHubResponse(t, response, &payload)
			if payload.Feature.Workspaces != test.service {
				t.Fatalf("workspace feature = %t, want %t", payload.Feature.Workspaces, test.service)
			}
			for _, project := range payload.Projects {
				wantFiles, wantTerminal := test.wantFiles, test.wantTerminal
				if project.ID != f.project {
					wantFiles, wantTerminal = false, false
				}
				if project.Capabilities.Files != wantFiles || project.Capabilities.Terminal != wantTerminal {
					t.Fatalf("project %s workspace capabilities = %+v, want files=%t terminal=%t", project.ID, project.Capabilities, wantFiles, wantTerminal)
				}
			}
		})
	}
}

func sha256Hex(body string) string {
	digest := sha256.Sum256([]byte(body))
	return hex.EncodeToString(digest[:])
}

func TestAppBootstrapPreferenceChoices(t *testing.T) {
	t.Parallel()
	backend := newFakeCoordinatorBackend()
	for _, test := range []struct {
		name            string
		conversation    *ConversationConfig
		wantModels      string
		wantModelLead   string
		wantEfforts     string
		wantEffortLead  string
		wantAccess      string
		wantCoordinator bool
	}{
		{name: "conversation disabled publishes empty pickers"},
		{
			name:         "no configured defaults leave auto as the default",
			conversation: &ConversationConfig{Enabled: true},
			wantModels:   "auto", wantModelLead: "auto",
			wantEfforts: "auto,low,medium,high", wantEffortLead: "auto",
			wantAccess: "auto,read_only,full",
		},
		{
			name:         "configured coordinator model and effort become the defaults",
			conversation: &ConversationConfig{Enabled: true, Backend: backend, Workspace: t.TempDir(), Model: "gpt-6-astra", ReasoningEffort: "medium"},
			wantModels:   "auto,gpt-6-astra", wantModelLead: "gpt-6-astra",
			wantEfforts: "auto,low,medium,high", wantEffortLead: "medium",
			wantAccess:      "auto,read_only,full",
			wantCoordinator: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			service := openTestService(t, Config{Conversation: test.conversation})
			preferences, err := service.appBootstrapPreferences(t.Context(), "org", []appBootstrapProject{})
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range []struct {
				name, want, lead string
				choices          []appBootstrapChoice
			}{
				{name: "models", want: test.wantModels, lead: test.wantModelLead, choices: preferences.Models},
				{name: "efforts", want: test.wantEfforts, lead: test.wantEffortLead, choices: preferences.Efforts},
				{name: "access", want: test.wantAccess, lead: "auto", choices: preferences.Access},
			} {
				ids := make([]string, 0, len(check.choices))
				defaults := []string{}
				for _, choice := range check.choices {
					ids = append(ids, choice.ID)
					if choice.Default {
						defaults = append(defaults, choice.ID)
					}
				}
				if got := strings.Join(ids, ","); got != check.want {
					t.Fatalf("%s = %q, want %q", check.name, got, check.want)
				}
				if check.want == "" {
					continue
				}
				if len(defaults) != 1 || defaults[0] != check.lead {
					t.Fatalf("%s defaults = %v, want [%s]", check.name, defaults, check.lead)
				}
			}
			coordinator := service.conversations != nil && service.conversations.Coordinator.Available()
			if coordinator != test.wantCoordinator {
				t.Fatalf("coordinator available = %t, want %t", coordinator, test.wantCoordinator)
			}
		})
	}
	t.Run("reported details preserve provider order and clone efforts", func(t *testing.T) {
		report := providercapacity.Report{Provider: "example", ModelDetails: []providercapacity.ModelDetail{{ID: "z-model", Label: "Example model", Provider: "model-provider", ReasoningEfforts: []string{"medium", "max"}, DefaultReasoningEffort: "max", Legacy: true, Default: true}}}
		models := []conversationModel{conversationModelFromReport(report, "z-model"), conversationModelFromReport(report, "a-model")}
		choices := appBootstrapModelChoices(models, "a-model")
		if len(choices) != 3 || choices[0].ID != "auto" || choices[0].Default || choices[1].ID != "z-model" || choices[2].ID != "a-model" || !choices[2].Default {
			t.Fatalf("model ordering/defaults = %+v", choices)
		}
		choice := choices[1]
		if choice.Label != "Example model" || choice.Provider != "model-provider" || choice.Default || !choice.BackendDefault || !choice.Legacy || choice.DefaultEffort != "max" || !slices.Equal(choice.Efforts, []string{"medium", "max"}) {
			t.Fatalf("model detail = %+v", choice)
		}
		if choices[2].Label != "a-model" || choices[2].Provider != "example" || len(choices[2].Efforts) != 0 {
			t.Fatalf("identifier-only model = %+v", choices[2])
		}
		report.ModelDetails[0].ReasoningEfforts[0] = "changed"
		if !slices.Equal(choices[1].Efforts, []string{"medium", "max"}) {
			t.Fatal("published effort ladder aliases the source report")
		}
	})

}

func TestConversationChoiceLabel(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ value, want string }{
		{value: "read_only", want: "Read only"},
		{value: "high", want: "High"},
		{value: "", want: ""},
	} {
		if got := conversationChoiceLabel(test.value); got != test.want {
			t.Fatalf("conversationChoiceLabel(%q) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestAppBootstrapFeatureReportsConversations(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		service *Service
		want    bool
	}{
		{name: "conversations served", service: &Service{conversations: &conversationService{}}, want: true},
		{name: "conversations off", service: &Service{}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := test.service.appBootstrapFeature().Conversation; got != test.want {
				t.Fatalf("feature.conversation = %t, want %t", got, test.want)
			}
		})
	}
}
