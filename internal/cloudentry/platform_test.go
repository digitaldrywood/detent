//go:build !windows

package cloudentry

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/platformusers"
)

var platformRoutes = []string{"/platform", "/platform/tenants", "/platform/users", "/platform/staff", "/platform/audit", "/platform/health", "/platform/allowlist", "/api/cloud/platform/organizations", "/api/cloud/platform/allowlist", "/api/cloud/platform/health", "/api/cloud/platform/audit", "/api/cloud/platform/users?q=alice"}

var platformEvents = map[string]string{
	"/api/cloud/platform/users?q=alice": "platform_users_searched",
	"/platform":                         "platform_opened",
	"/api/cloud/platform/organizations": "platform_organizations_viewed",
	"/api/cloud/platform/allowlist":     "platform_allowlist_viewed",
	"/api/cloud/platform/health":        "platform_health_viewed",
	"/api/cloud/platform/audit":         "platform_audit_viewed",
}

func withClientShell(s *Service) {
	s.config.ClientFS = fstest.MapFS{entryClientShell: {Data: []byte(`<html><head></head><body><div id="root"></div></body></html>`)}}
}

func supportIdentityBrowser(t *testing.T, f entryFixture) *browser {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	hosted := auth.HostedIdentity{Subject: "user_alice", OrganizationID: "porg_alpha", SessionID: "impersonation_session", CreatedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Hour), SupportActor: "support@example.test", SupportReason: "troubleshooting"}
	f.provider.Mu.Lock()
	f.provider.Sessions[hosted.SessionID] = hosted
	f.provider.Mu.Unlock()
	token := "impersonation-session-token"
	if err := f.service.auth.createSession(t.Context(), apikey.HashToken(token), "impersonation-csrf", auth.Identity{Subject: "user_alice", Email: "support@example.test", EmailVerified: true, Hosted: &hosted}); err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t, f.service.Handler())
	base, _ := url.Parse(testPublicURL)
	b.Jar.SetCookies(base, []*http.Cookie{{Name: f.service.cookieName("session"), Value: token, Path: "/"}})
	return b
}

func platformAuditCount(t *testing.T, s *Service, subject, event string) int {
	t.Helper()
	var count int
	if strings.HasPrefix(event, "support_requested:") {
		rows, err := s.auth.store.reader.QueryContext(t.Context(), "SELECT event_object_key FROM platform.audit WHERE subject = $1 AND event = 'support_requested'", subject)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			raw, err := s.readEntryObject(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) == event {
				count++
			}
		}
		return count
	}
	if err := s.auth.store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM platform.audit WHERE subject = $1 AND event = $2", subject, event).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func decodeJSON(t *testing.T, body string, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), target); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

func TestPlatformAuthorization(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	withClientShell(f.service)
	f.provider.Users["user_staff"] = "staff@example.test"
	anonymous := newBrowser(t, f.service.Handler())
	customer := newBrowser(t, f.service.Handler())
	customer.Login("/auth/oidc/start", "user_alice:")
	support := newBrowser(t, f.service.Handler())
	support.Login("/auth/oidc/start", "user_support:")
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	f.provider.Member("user_staff", "porg_alpha", "owner")
	scoped := newBrowser(t, f.service.Handler())
	scoped.Login("/auth/oidc/start", "user_staff:porg_alpha")
	impersonation := supportIdentityBrowser(t, f)

	for _, route := range platformRoutes {
		page := strings.HasPrefix(route, "/platform")
		for _, test := range []struct {
			name     string
			browser  *browser
			subject  string
			email    string
			status   int
			location string
		}{
			{"anonymous", anonymous, "", "", map[bool]int{true: http.StatusSeeOther, false: http.StatusUnauthorized}[page], map[bool]string{true: "/auth/oidc/start?return=%2Fplatform"}[page]},
			{"customer", customer, "user_alice", "alice@example.test", http.StatusForbidden, ""},
			{"support session identity", impersonation, "user_alice", "support@example.test", http.StatusForbidden, ""},
			{"staff organization session", scoped, "user_staff", "staff@example.test", http.StatusOK, ""},
			{"staff", staff, "user_staff", "staff@example.test", http.StatusOK, ""},
			{"support staff", support, "user_support", "support@example.test", http.StatusOK, ""},
		} {
			t.Run(test.name+" "+route, func(t *testing.T) {
				response, body := test.browser.Get(route)
				if response.StatusCode != test.status || response.Header.Get("Location") != test.location {
					t.Fatalf("GET %s = %d %q: %s", route, response.StatusCode, response.Header.Get("Location"), body)
				}
				if page && test.status == http.StatusForbidden {
					assertEntryFallback(t, test.browser, body, test.email)
					for _, action := range []string{`href="/organizations" class="entry-button entry-primary">Return to organization`, `href="/organizations" class="entry-button">Sign in again`} {
						if !strings.Contains(body, action) {
							t.Fatalf("denied page lost action %s: %s", action, body)
						}
					}
				}
				if !page && test.status != http.StatusOK && strings.Contains(body, "org_alpha") {
					t.Fatalf("refused platform response leaked registry data: %s", body)
				}
			})
		}
	}
	for _, event := range platformEvents {
		if got := platformAuditCount(t, f.service, "user_staff", event); got != 0 {
			t.Errorf("routine staff read audit %s = %d, want 0", event, got)
		}
		if got := platformAuditCount(t, f.service, "user_alice", event); got != 0 {
			t.Errorf("customer audit %s = %d, want 0", event, got)
		}
	}
}

func TestPlatformOrganizationsAndHealth(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	f.provider.Users["user_staff"] = "staff@example.test"
	for _, test := range []struct {
		code       string
		canSupport bool
	}{{"user_support:", true}, {"user_staff:", false}} {
		b := newBrowser(t, f.service.Handler())
		b.Login("/auth/oidc/start", test.code)
		response, body := b.Get("/api/cloud/platform/organizations")
		var listing struct {
			CSRF          string                 `json:"csrf"`
			CanSupport    bool                   `json:"can_support"`
			Organizations []platformOrganization `json:"organizations"`
			Unavailable   []string               `json:"unavailable"`
		}
		decodeJSON(t, body, &listing)
		if response.StatusCode != http.StatusOK || listing.CSRF == "" || listing.CanSupport != test.canSupport || len(listing.Organizations) != 2 || !slices.Contains(listing.Unavailable, "plan") || !slices.Contains(listing.Unavailable, "grants") {
			t.Fatalf("%s organizations = %d %+v", test.code, response.StatusCode, listing)
		}
		for _, organization := range listing.Organizations {
			if organization.State != "ready" || organization.CreatedAt == "" || !organization.Billing.Available || organization.Billing.Status != "free" || organization.CanSupport != test.canSupport || organization.RunnerCount == nil {
				t.Fatalf("%s organization = %+v", test.code, organization)
			}
		}
	}
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	_, body := staff.Get("/api/cloud/platform/health")
	var health struct {
		Registry  struct{ OK bool }               `json:"registry"`
		Tenants   struct{ Expected, Running int } `json:"tenants"`
		Admission *platformAdmission              `json:"admission"`
		Hubs      []platformTenantHealth          `json:"tenant_hubs"`
	}
	decodeJSON(t, body, &health)
	if !health.Registry.OK || health.Tenants.Expected != 2 || health.Tenants.Running != 2 || health.Admission != nil {
		t.Fatalf("health = %s", body)
	}
	if len(health.Hubs) != 2 {
		t.Fatalf("tenant Hubs = %s", body)
	}
	for _, hub := range health.Hubs {
		if hub.ID == "" || hub.Name == "" || !hub.Running || hub.UptimeSeconds != nil || hub.Restarts24h != nil || hub.DatabaseBytes != nil {
			t.Fatalf("tenant Hub = %+v", hub)
		}
	}
	root := t.TempDir()
	if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET managed = true WHERE id = 'org_alpha'"); err != nil {
		t.Fatal(err)
	}
	now := f.service.config.Now()
	f.service.config.Allocation = &AllocationConfig{TenantRoot: root, MaxTenants: 20, MaxConcurrent: 2,
		MinFreeDiskBytes: 4096, MinAvailableMemoryBytes: 8192,
		Launcher: &platformHealthLauncher{Launcher: &silentLauncher{}, started: now.Add(-time.Hour), restarts: 1},
	}
	_, body = staff.Get("/api/cloud/platform/health")
	decodeJSON(t, body, &health)
	if health.Admission == nil || health.Admission.MinFreeDiskBytes != 4096 || health.Admission.MinAvailableMemoryBytes != 8192 {
		t.Fatalf("admission floors = %s", body)
	}
	for _, hub := range health.Hubs {
		if hub.ID == "org_alpha" && (hub.UptimeSeconds == nil || *hub.UptimeSeconds < 3600 || hub.Restarts24h == nil || *hub.Restarts24h != 1 || hub.DatabaseBytes != nil) {
			t.Fatalf("managed tenant health = %+v", hub)
		}
	}
	original := f.service.config.Transport
	f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		if org.ID == "org_beta" {
			return timedOutPlatformTransport{}, nil
		}
		return original(org)
	}
	_, body = staff.Get("/api/cloud/platform/health")
	decodeJSON(t, body, &health)
	if !health.Registry.OK || health.Tenants.Expected != 2 || health.Tenants.Running != 1 || len(health.Hubs) != 2 {
		t.Fatalf("health with one Hub down = %s", body)
	}
	for _, hub := range health.Hubs {
		if hub.Running != (hub.ID != "org_beta") {
			t.Fatalf("tenant Hub with Beta down = %+v", hub)
		}
	}
	f.service.config.Allocation = nil
	_, body = staff.Get("/api/cloud/platform/allowlist")
	var allowlist map[string]any
	decodeJSON(t, body, &allowlist)
	if allowlist["self_service"] != false {
		t.Fatalf("allowlist without allocation = %s", body)
	}
}

func TestPlatformAllowlistAndAdmission(t *testing.T) {

	t.Parallel()
	f := newProvisioningFixture(t, 3, func(a *AllocationConfig) {
		a.AllowedEmails, a.AllowedDomains = []string{"member@example.test"}, []string{"example.org"}
	})
	f.service.config.ConfigPath = "/etc/detent/cloud.yaml"
	if err := os.MkdirAll(f.roots[0], 0o700); err != nil {
		t.Fatal(err)
	}
	f.provider.Users["user_staff"] = "staff@example.test"
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	_, body := staff.Get("/api/cloud/platform/allowlist")
	var allowlist struct {
		SelfService    bool     `json:"self_service"`
		Open           bool     `json:"open"`
		AllowedEmails  []string `json:"allowed_emails"`
		AllowedDomains []string `json:"allowed_domains"`
		Source         struct {
			File string   `json:"file"`
			Keys []string `json:"keys"`
		} `json:"source"`
	}
	decodeJSON(t, body, &allowlist)
	if !allowlist.SelfService || allowlist.Open || strings.Join(allowlist.AllowedEmails, ",") != "member@example.test" || strings.Join(allowlist.AllowedDomains, ",") != "example.org" ||
		allowlist.Source.File != "/etc/detent/cloud.yaml" || strings.Join(allowlist.Source.Keys, ",") != "allocation.allowed_emails,allocation.allowed_domains" {
		t.Fatalf("allowlist = %s", body)
	}
	_, body = staff.Get("/api/cloud/platform/health")
	var health struct {
		Admission platformAdmission `json:"admission"`
	}
	decodeJSON(t, body, &health)
	if health.Admission.MaxTenants != 3 || health.Admission.MaxConcurrent != 2 || !health.Admission.DiskMeasured || health.Admission.FreeDiskBytes == 0 {
		t.Fatalf("admission = %s", body)
	}
}

func TestPlatformStaffLanding(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	f.provider.Member("user_support", "porg_alpha", "owner")
	f.provider.Users["user_staff"] = "staff@example.test"
	f.provider.Users["user_admin"] = "bootstrap@example.test"
	for _, test := range []struct {
		name, target, code, landing, home string
		chooserStatus                     int
		chooserLocation                   string
		platformRole                      string
		canCreate                         bool
		loginLocation                     string
	}{
		{"member with organizations", "/auth/oidc/start", "user_support:", "/organizations", "/organizations", http.StatusOK, "", "support", false, ""},
		{"member without organizations", "/auth/oidc/start", "user_staff:", "/platform", "/platform", http.StatusOK, "", "viewer", false, ""},
		{"customer default", "/auth/oidc/start", "user_alice:", "/organizations", "/organizations", http.StatusOK, "", "", false, ""},
		{"member organization session", "/auth/oidc/start", "user_support:porg_alpha", "/organizations", "/organizations", http.StatusOK, "", "support", false, "/organizations/org_alpha/organization"},
		{"member without organizations may create", "/auth/oidc/start", "user_admin:", "/platform", "/platform", http.StatusOK, "", "admin", true, ""},
		{"member with one organization may create", "/auth/oidc/start", "user_support:", "/organizations", "/organizations", http.StatusOK, "", "support", true, ""},
		{"non-member may create", "/auth/oidc/start", "user_carol:", "/organizations", "/organizations", http.StatusOK, "", "", true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.service.config.Allocation = nil
			if test.canCreate {
				f.service.config.Allocation = &AllocationConfig{}
			}
			user, _, _ := strings.Cut(test.code, ":")
			session := accountSession{Subject: user, Email: f.provider.Users[user], Identity: auth.HostedIdentity{Subject: user}}
			if landing := f.service.landing(t.Context(), session.Email, session.Identity); landing != test.landing {
				t.Errorf("landing = %q, want %q", landing, test.landing)
			}
			account, err := f.service.accountContextFor(t.Context(), session)
			if err != nil || account.Destination != f.service.config.PublicURL+test.landing || account.CanCreate != test.canCreate {
				t.Errorf("administration context = %+v (%v)", account, err)
			}
			loginLocation := test.landing
			if test.loginLocation != "" {
				loginLocation = test.loginLocation
			}
			b := newBrowser(t, f.service.Handler())
			if location := b.Login(test.target, test.code); location != loginLocation {
				t.Fatalf("post-login location = %q, want %q", location, loginLocation)
			}
			if home, _ := b.Get("/"); home.StatusCode != http.StatusSeeOther || home.Header.Get("Location") != test.home {
				t.Fatalf("home = %d %q", home.StatusCode, home.Header.Get("Location"))
			}
			if chooser, _ := b.Get("/organizations"); chooser.StatusCode != test.chooserStatus || chooser.Header.Get("Location") != test.chooserLocation {
				t.Fatalf("chooser = %d %q", chooser.StatusCode, chooser.Header.Get("Location"))
			}
			for _, path := range []string{"/api/cloud/session", "/api/cloud/organizations"} {
				_, body := b.Get(path)
				var session map[string]any
				decodeJSON(t, body, &session)
				if prices, present := session["creation_prices"]; session["platform_role"] != test.platformRole || session["can_create"] != test.canCreate || present && prices == nil {
					t.Fatalf("%s = %s", path, body)
				}
			}
		})
	}
}

func TestPlatformMembersCreateAndJoinOrganizations(t *testing.T) {

	t.Parallel()
	json := map[string]string{"Accept": "application/json"}
	t.Run("create", func(t *testing.T) {
		t.Parallel()
		f := newProvisioningFixture(t, 3, nil)
		defer func() {
			if err := f.service.closeAllocator(); err != nil {
				t.Error(err)
			}
		}()
		f.provider.Users["user_staff"] = "staff@example.test"
		staff := newBrowser(t, f.service.Handler())
		if landing := staff.Login("/auth/oidc/start", "user_staff:"); landing != "/platform" {
			t.Fatalf("member who may create lands at %q", landing)
		}
		if response, _ := staff.Get("/organizations/new"); response.StatusCode != http.StatusOK {
			t.Fatalf("staff create page = %d %q", response.StatusCode, response.Header.Get("Location"))
		}
		_, body := staff.Get("/api/cloud/session")
		var session struct {
			CSRF      string `json:"csrf"`
			CanCreate bool   `json:"can_create"`
		}
		decodeJSON(t, body, &session)
		created := staff.Do(http.MethodPost, "/organizations", url.Values{"name": {"Staff org"}, "creation_key": {"staff-creation-key-0001"}, "csrf": {session.CSRF}}, json)
		if !session.CanCreate || created.StatusCode != http.StatusCreated {
			t.Fatalf("staff create = %d %s", created.StatusCode, created.Body)
		}
		organizations, err := f.service.registry.List(t.Context())
		if err != nil || len(organizations) != 1 {
			t.Fatalf("staff create recorded organizations %+v (%v)", organizations, err)
		}
	})
	t.Run("join", func(t *testing.T) {
		t.Parallel()
		f := newEntryFixture(t)
		alice := newBrowser(t, f.service.Handler())
		alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
		_, page := alice.Get("/organizations/org_alpha/app/bootstrap")
		invitation := inviteEntryTestMember(t, alice, "support@example.test", "member", csrfFrom(t, page))
		if invitation.StatusCode != http.StatusCreated {
			t.Fatalf("invite platform member = %d: %s", invitation.StatusCode, invitation.Body)
		}
		staff := newBrowser(t, f.service.Handler())
		staff.Login("/auth/oidc/start", "user_support:")
		invited := newBrowser(t, f.service.Handler())
		start, _ := invited.Get("/invite?invitation_token=inv_support")
		provider, err := url.Parse(start.Header.Get("Location"))
		if start.StatusCode != http.StatusSeeOther || err != nil {
			t.Fatalf("invitation start = %d", start.StatusCode)
		}
		callback, _ := invited.Get("/auth/oidc/callback?" + url.Values{"code": {"user_support:"}, "state": {provider.Query().Get("state")}}.Encode())
		if callback.StatusCode != http.StatusSeeOther {
			t.Fatalf("staff invitation callback = %d", callback.StatusCode)
		}
		if memberships, _ := f.provider.Memberships(t.Context(), "user_support", ""); len(memberships) != 1 {
			t.Fatalf("staff joined a customer organization: %+v", memberships)
		}
		if got := platformAuditCount(t, f.service, "user_support", "invitation_accepted"); got != 1 {
			t.Fatalf("staff invitation audited as accepted %d times", got)
		}
	})
}

func TestPlatformSupportStartRequiresCSRFAndReason(t *testing.T) {

	t.Parallel()
	f := newEntryFixture(t)
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_support:")
	_, body := staff.Get("/api/cloud/platform/organizations")
	var listing struct {
		CSRF string `json:"csrf"`
	}
	decodeJSON(t, body, &listing)
	f.provider.Users["user_staff"] = "staff@example.test"
	viewer := newBrowser(t, f.service.Handler())
	viewer.Login("/auth/oidc/start", "user_staff:")
	viewerResponse, viewerBody := viewer.Get("/api/cloud/session")
	var viewerSession struct {
		CSRF         string `json:"csrf"`
		PlatformRole string `json:"platform_role"`
	}
	decodeJSON(t, viewerBody, &viewerSession)
	if viewerResponse.StatusCode != http.StatusOK || viewerSession.PlatformRole != "viewer" || viewerSession.CSRF == "" {
		t.Fatalf("viewer session = %d %+v", viewerResponse.StatusCode, viewerSession)
	}
	for _, test := range []struct {
		name    string
		form    url.Values
		headers map[string]string
		status  int
		want    string
		client  *browser
	}{
		{"platform viewer cannot start support", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "csrf": {viewerSession.CSRF}}, nil, http.StatusForbidden, "", viewer},
		{"missing csrf", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}}, nil, http.StatusForbidden, "", staff},
		{"wrong csrf", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "csrf": {"forged"}}, nil, http.StatusForbidden, "", staff},
		{"cross origin", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "csrf": {listing.CSRF}}, map[string]string{"Origin": "https://attacker.example.test"}, http.StatusForbidden, "", staff},
		{"missing reason", url.Values{"organization": {"org_alpha"}, "csrf": {listing.CSRF}}, nil, http.StatusUnprocessableEntity, "", staff},
		{"invalid reason", url.Values{"organization": {"org_alpha"}, "reason": {"curiosity"}, "csrf": {listing.CSRF}}, nil, http.StatusUnprocessableEntity, "", staff},
		{"valid", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "csrf": {listing.CSRF}}, nil, http.StatusOK, "using reason troubleshooting", staff},
		{"with note", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "note": {" Ticket 123 "}, "csrf": {listing.CSRF}}, nil, http.StatusOK, "using reason troubleshooting", staff},
		{"oversized note", url.Values{"organization": {"org_alpha"}, "reason": {"troubleshooting"}, "note": {strings.Repeat("n", 2001)}, "csrf": {listing.CSRF}}, nil, http.StatusUnprocessableEntity, "", staff},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := test.client.Do(http.MethodPost, "/support/start", test.form, test.headers)
			if response.StatusCode != test.status || !strings.Contains(response.Body, test.want) {
				t.Fatalf("support start = %d: %s", response.StatusCode, response.Body)
			}
		})
	}
	if got := platformAuditCount(t, f.service, "user_staff", "support_requested:troubleshooting"); got != 0 {
		t.Fatalf("denied viewer support request audited %d times", got)
	}
	if got := platformAuditCount(t, f.service, "user_support", "support_requested:troubleshooting"); got != 1 {
		t.Fatalf("support request audit = %d, want 1", got)
	}
	if got := platformAuditCount(t, f.service, "user_support", "support_requested:troubleshooting · Ticket 123"); got != 1 {
		t.Fatalf("support note audited %d times", got)
	}

	callback, _ := staff.Get("/auth/oidc/callback?code=" + url.QueryEscape("support|support@example.test|user_alice|porg_alpha|troubleshooting"))
	if callback.StatusCode != http.StatusSeeOther {
		t.Fatalf("support callback = %d %s", callback.StatusCode, callback.Body)
	}
	for _, event := range []string{"support_requested:troubleshooting", "support_started:troubleshooting"} {
		if got := platformAuditCount(t, f.service, "user_support", event); got != 1 {
			t.Errorf("audit %s = %d, want 1", event, got)
		}
	}
}

type fanOutTransport struct {
	delay    time.Duration
	mu       sync.Mutex
	active   int
	peak     int
	requests int
}

func (f *fanOutTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Path, "/internal/v1/attachments/") || request.URL.Path == "/internal/v1/diff-bodies/prune" {
		recorder := httptest.NewRecorder()
		recorder.WriteHeader(http.StatusServiceUnavailable)
		return recorder.Result(), nil
	}
	f.mu.Lock()
	f.active++
	f.requests++
	f.peak = max(f.peak, f.active)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	select {
	case <-time.After(f.delay):
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	recorder := httptest.NewRecorder()
	if request.URL.Path == "/internal/v1/health" {
		recorder.WriteHeader(http.StatusNoContent)
	} else {
		recorder.Header().Set("Content-Type", "application/json")
		recorder.WriteHeader(http.StatusOK)
		_, _ = recorder.WriteString(`{"enabled":false,"status":"free"}`)
	}
	return recorder.Result(), nil
}

func TestPlatformTenantFanOutIsBounded(t *testing.T) {
	t.Parallel()
	const tenants = 40
	for _, test := range []struct {
		name       string
		delay      time.Duration
		deadline   time.Duration
		allReached bool
	}{
		{"all tenants answer within the deadline", 20 * time.Millisecond, 10 * time.Second, true},
		{"slow tenants past the deadline are unavailable", 400 * time.Millisecond, 500 * time.Millisecond, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			transport := &fanOutTransport{delay: test.delay}
			seed := make([]byte, ed25519.SeedSize)
			provider := newFakeProvider()
			provider.Users["user_support"] = "support@example.test"
			cfg := Config{Platform: PlatformConfig{BootstrapAdminEmail: "bootstrap@example.test"}, PublicURL: testPublicURL, ListenAddress: "127.0.0.1:0", Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(seed), Provider: provider,
				StaffEmails: []string{"support@example.test"}, StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler), ClientFS: fstest.MapFS{},
				Transport: func(Organization) (http.RoundTripper, error) { return transport, nil }, platformDeadline: test.deadline}
			entryPostgresConfig(t)(&cfg)
			service, err := Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Close() })
			for index := range tenants {
				id := fmt.Sprintf("org_t%02d", index)
				if _, err := service.Registry().Register(t.Context(), Organization{ID: id, ProviderID: "p" + id, Name: id, Endpoint: testSocketEndpoint(id + ".sock"), Generation: 1}); err != nil {
					t.Fatal(err)
				}
			}
			staff := newBrowser(t, service.Handler())
			staff.Login("/auth/oidc/start", "user_support:")
			for _, route := range []string{"/api/cloud/platform/organizations", "/api/cloud/platform/health"} {
				transport.mu.Lock()
				transport.peak, transport.requests = 0, 0
				transport.mu.Unlock()
				response, body := staff.Get(route)
				if response.StatusCode != http.StatusOK {
					t.Fatalf("%s = %d", route, response.StatusCode)
				}
				transport.mu.Lock()
				peak, requests := transport.peak, transport.requests
				transport.mu.Unlock()
				calls := 1
				if route == "/api/cloud/platform/organizations" {
					calls = 4
				}
				if peak > platformTenantWorkers || test.allReached && (peak != platformTenantWorkers || requests != tenants*calls) || !test.allReached && requests >= tenants*calls {
					t.Fatalf("%s peak concurrency = %d, requests = %d", route, peak, requests)
				}
				reached := 0
				if route == "/api/cloud/platform/health" {
					var health struct {
						Tenants struct{ Expected, Running int } `json:"tenants"`
					}
					decodeJSON(t, body, &health)
					if health.Tenants.Expected != tenants {
						t.Fatalf("health = %s", body)
					}
					reached = health.Tenants.Running
				} else {
					var listing struct {
						Organizations []platformOrganization `json:"organizations"`
					}
					decodeJSON(t, body, &listing)
					for _, organization := range listing.Organizations {
						if organization.Billing.Available {
							reached++
						}
					}
				}
				if (reached == tenants) != test.allReached {
					t.Fatalf("%s reached %d of %d tenants", route, reached, tenants)
				}
			}
		})
	}
}

func TestStaffSessionsReverifyEveryRead(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, email string
		staff       bool
		wantExtra   int
	}{
		{name: "staff re-verify every read", email: "support@example.test", staff: true, wantExtra: 3},
		{name: "customers reuse the recent check", email: "member@example.test", wantExtra: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			seed := make([]byte, ed25519.SeedSize)
			provider := newFakeProvider()
			provider.Users["user_reader"] = test.email
			staff := []string{"other-staff@example.test"}
			if test.staff {
				staff = append(staff, test.email)
			}
			cfg := Config{Platform: PlatformConfig{BootstrapAdminEmail: "bootstrap@example.test"}, PublicURL: testPublicURL, ListenAddress: "127.0.0.1:0", Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(seed), Provider: provider,
				StaffEmails: staff, StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler), ClientFS: fstest.MapFS{},
				Transport: func(Organization) (http.RoundTripper, error) { return &fanOutTransport{}, nil }}
			entryPostgresConfig(t)(&cfg)
			service, err := Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Close() })
			reader := newBrowser(t, service.Handler())
			reader.Login("/auth/oidc/start", "user_reader:")
			reader.Get("/api/cloud/session")
			provider.Mu.Lock()
			before := provider.Verifications
			provider.Mu.Unlock()
			for range 3 {
				reader.Get("/api/cloud/session")
			}
			provider.Mu.Lock()
			extra := provider.Verifications - before
			provider.Mu.Unlock()
			if extra != test.wantExtra {
				t.Fatalf("provider verifications for 3 reads = %d, want %d", extra, test.wantExtra)
			}
		})
	}
}

func TestPlatformAuditTimeline(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.provider.Users["user_staff"] = "staff@example.test"
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	ctx := t.Context()
	for _, statement := range []struct {
		auth  bool
		query string
	}{
		{false, "UPDATE platform.organizations SET state='deleted' WHERE id='org_beta'"},
		{true, `INSERT INTO platform.audit(subject,organization_id,event,reason,recorded_at) VALUES ('user_staff','','operator_administration','private-replay private-token','2026-10-01T12:00:01Z')`},
		{true, "INSERT INTO platform.audit(subject,organization_id,event,recorded_at) VALUES ('user_staff','org_alpha','support_requested:troubleshooting','2026-10-01T12:00:00.1Z'),('user_staff','org_alpha','support_started:troubleshooting','2026-10-01T12:00:00Z'),('missing_subject','org_beta','organization_deleted','2026-09-30T23:59:59.999999Z'),('user_staff','','platform_opened','2026-10-01T12:00:00.000001Z')"},
		{false, "INSERT INTO platform.entitlement_changes(organization_id,idempotency_key,action,grant_id,plan_id,plan_version,expires_at,reason,staff_email,staff_subject,recorded_at) VALUES ('org_alpha','grant_key','grant','comp_a','growth',1,'2026-12-31T23:59:59Z','pilot','staff@example.test','user_staff','2026-10-01T12:00:00.100000000Z'),('org_beta','revoke_key','revoke','comp_b','team',2,NULL,'ended','billing@example.test','user_billing','2026-09-29T12:00:00Z')"},
		{false, "INSERT INTO platform.organization_events(organization_id,event,generation,recorded_at) VALUES ('org_alpha','ready',1,'2026-10-01T12:00:00.1Z')"},
		{false, "INSERT INTO platform.platform_member_changes(email,action,previous_role,role,actor_email,actor_subject,reason,recorded_at) VALUES ('new@example.test','added','','support','staff@example.test','user_staff','new hire','2026-10-01T12:00:00.1Z'),('new@example.test','role_changed','support','viewer','staff@example.test','user_staff','read only','2026-09-28T12:00:00Z'),('old@example.test','removed','viewer','','staff@example.test','user_staff','left','2026-09-27T12:00:00Z'),('seed@example.test','seeded','','admin','bootstrap','','bootstrap','2026-09-26T12:00:00Z')"},
	} {
		db := f.service.registry.store.db
		if statement.auth {
			db = f.service.auth.store.db
		}
		if _, err := db.ExecContext(ctx, statement.query); err != nil {
			t.Fatal(err)
		}
	}
	all := []string{"member_added", "organization_ready", "plan_granted", "support_requested", "platform_opened", "support_started", "organization_deleted", "plan_revoked", "member_role_changed", "member_removed", "member_seeded"}
	read := func(query string) platformAuditResult {
		t.Helper()
		response, body := staff.Get("/api/cloud/platform/audit?" + query)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("audit = %d: %s", response.StatusCode, body)
		}
		var result platformAuditResult
		decodeJSON(t, body, &result)
		return result
	}
	names := func(rows []platformAuditRow) []string {
		result := []string{}
		for _, row := range rows {
			result = append(result, row.Event)
		}
		return result
	}
	for _, test := range []struct {
		name, query string
		want        []string
	}{
		{"merged", "", all},
		{"tenant", "tenant=org_alpha", []string{"organization_ready", "plan_granted", "support_requested", "support_started"}},
		{"actor email substring", "actor=STAFF%40", []string{"member_added", "plan_granted", "support_requested", "platform_opened", "support_started", "member_role_changed", "member_removed"}},
		{"subject fallback", "actor=missing_subject", []string{"organization_deleted"}},
		{"system", "actor=system", []string{"organization_ready"}},
		{"event", "event=support_requested", []string{"support_requested"}},
		{"from", "from=2026-10-01", all[:6]},
		{"to", "to=2026-09-27", all[9:]},
		{"combined", "tenant=org_alpha&actor=staff&event=plan_granted&from=2026-10-01&to=2026-10-01", []string{"plan_granted"}},
		{"microsecond boundary", "from=2026-10-01T12%3A00%3A00.000001Z&to=2026-10-01T12%3A00%3A00.000001Z", []string{"platform_opened"}},
		{"empty", "tenant=unknown", []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := "to=2026-10-01"
			if test.query != "" {
				query = test.query + "&" + query
			}
			if strings.Contains(test.query, "to=") {
				query = test.query
			}
			result := read(query)
			if got := names(result.Rows); !slices.Equal(got, test.want) {
				t.Fatalf("events = %v, want %v", got, test.want)
			}
			if !slices.Contains(result.Events, "support_requested") || slices.Contains(result.Events, "support_requested:troubleshooting") {
				t.Fatalf("event choices = %v", result.Events)
			}
		})
	}
	first := read("to=2026-10-01")
	for _, test := range []struct {
		query string
		match func(platformAuditRow) bool
	}{
		{"tenant=org_beta", func(row platformAuditRow) bool { return row.OrganizationID == "org_beta" }},
		{"actor=staff%40", func(row platformAuditRow) bool { return strings.Contains(row.Actor, "staff@") }},
		{"event=member_seeded", func(row platformAuditRow) bool { return row.Event == "member_seeded" }},
		{"from=2026-10-01T12%3A00%3A00.1Z", func(row platformAuditRow) bool {
			at, err := parseTime(row.At)
			return err == nil && !at.Before(time.Date(2026, 10, 1, 12, 0, 0, 100000000, time.UTC))
		}},
		{"to=2026-09-30", func(row platformAuditRow) bool { return row.At < "2026-10-01" }},
	} {
		t.Run("individual "+test.query, func(t *testing.T) {
			page := read(test.query)
			if len(page.Rows) == 0 {
				t.Fatal("filter excluded every matching event")
			}
			for _, row := range page.Rows {
				if !test.match(row) {
					t.Fatalf("filter admitted %+v", row)
				}
			}
		})
	}
	for _, row := range first.Rows {
		switch row.Event {
		case "support_requested", "support_started":
			if row.Actor != "staff@example.test" || row.Detail != "troubleshooting" || row.OrganizationName != "Alpha" {
				t.Fatalf("support row = %+v", row)
			}
		case "organization_ready":
			if row.Actor != "system" || row.Detail != "generation 1" {
				t.Fatalf("system row = %+v", row)
			}
		case "plan_granted":
			if row.Detail != "growth v1 until 2026-12-31T23:59:59Z · pilot" {
				t.Fatalf("grant row = %+v", row)
			}
		case "member_role_changed":
			if row.Detail != "new@example.test from support to viewer · read only" {
				t.Fatalf("member row = %+v", row)
			}
		case "organization_deleted":
			if row.Actor != "missing_subject" || !row.OrganizationDeleted || row.OrganizationName != "" {
				t.Fatalf("deleted row = %+v", row)
			}
		case "platform_opened":
			if row.Detail != "" {
				t.Fatalf("unexpected detail = %q", row.Detail)
			}
		}
	}
	for _, limit := range []int{1, 2, 3, 5, 200} {
		t.Run(fmt.Sprintf("cursor limit %d", limit), func(t *testing.T) {
			var got []string
			cursor := ""
			seen := map[string]bool{}
			for range len(all) + 1 {
				page := read(fmt.Sprintf("to=2026-10-01&limit=%d&cursor=%s", limit, url.QueryEscape(cursor)))
				got = append(got, names(page.Rows)...)
				for _, row := range page.Rows {
					key := row.Source + ":" + row.ID
					if seen[key] {
						t.Fatalf("duplicate %s", key)
					}
					seen[key] = true
				}
				if page.NextCursor == "" {
					break
				}
				cursor = page.NextCursor
			}
			if !slices.Equal(got, all) {
				t.Fatalf("pagination = %v, want %v", got, all)
			}
		})
	}
	for _, query := range []string{"limit=0", "limit=201", "limit=bad", "from=yesterday", "to=bad", "from=2026-10-02&to=2026-10-01", "cursor=bad"} {
		t.Run(query, func(t *testing.T) {
			response, _ := staff.Get("/api/cloud/platform/audit?" + query)
			if response.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d", response.StatusCode)
			}
		})
	}
	for _, role := range []string{"admin", "billing", "support", "viewer"} {
		t.Run(role, func(t *testing.T) {
			if _, err := f.service.registry.store.db.ExecContext(ctx, "UPDATE platform.platform_members SET role=$1 WHERE email='staff@example.test'", role); err != nil {
				t.Fatal(err)
			}
			page := read("event=support_requested")
			if len(page.Rows) != 1 || page.Rows[0].Actor != "staff@example.test" {
				t.Fatalf("security event filter = %+v", page.Rows)
			}
			if page := read("event=platform_audit_viewed"); len(page.Rows) != 0 {
				t.Fatalf("audit read recorded itself: %+v", page.Rows)
			}
		})
	}
}

type timedOutPlatformTransport struct{}

func (timedOutPlatformTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, context.DeadlineExceeded
}

func TestPlatformUsersSearch(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	f.provider.Users["user_staff"] = "staff@example.test"
	staff := newBrowser(t, f.service.Handler())
	staff.Login("/auth/oidc/start", "user_staff:")
	alice := newBrowser(t, f.service.Handler())
	alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
	_, body := alice.Get("/organizations/org_alpha/app/bootstrap")
	invited := inviteEntryTestMember(t, alice, "carol@example.test", "member", csrfFrom(t, body))
	if invited.StatusCode != http.StatusCreated {
		t.Fatalf("invite = %d %s", invited.StatusCode, invited.Body)
	}
	now := f.service.auth.now().Truncate(time.Microsecond)
	for _, item := range []struct {
		hash, subject, email string
		at                   time.Time
		support              string
	}{
		{"carol-old", "user_carol", "CAROL@example.test", now.Add(-time.Hour), ""},
		{"carol-new", "user_carol", "carol@example.test", now, ""},
		{"carol-support", "user_carol", "carol@example.test", now.Add(time.Hour), "support@example.test"},
		{"session-only", "user_only", "only@example.test", now, ""},
		{"suffix", "user_suffix", "only@example.test.example.org", now, ""},
		{"literal", "user_literal", "literal_%@example.test", now, ""},
	} {
		identity := auth.Identity{Subject: item.subject, Email: item.email, EmailVerified: true, Hosted: &auth.HostedIdentity{Subject: item.subject, SessionID: item.hash, CreatedAt: now, ExpiresAt: now.Add(time.Hour), SupportActor: item.support}}
		if err := f.service.auth.createSession(t.Context(), item.hash, "csrf", identity); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.auth.store.db.ExecContext(t.Context(), "UPDATE platform.sessions SET created_at=$1,revoked_at=$2 WHERE token_hash=$3", formatTime(item.at), formatTime(now), item.hash); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name, query                             string
		status, count, memberships, invitations int
	}{
		{"full address memberships", "ALICE@example.test", 200, 1, 2, 0},
		{"substring", "EXAMPLE.test", 200, 8, -1, -1},
		{"session and invitation", "carol", 200, 1, 0, 1},
		{"exact is not substring", "only@example.test", 200, 1, 0, 0},
		{"literal wildcard", "_%@", 200, 1, 0, 0},
		{"session-only substring", "only", 200, 2, 0, 0},
		{"no matches", "absent", 200, 0, -1, -1},
		{"short", "ab", 200, 0, -1, -1},
		{"empty", "", 200, 8, -1, -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, body := staff.Get("/api/cloud/platform/users?" + url.Values{"q": {test.query}}.Encode())
			if response.StatusCode != test.status {
				t.Fatalf("search = %d %s", response.StatusCode, body)
			}
			if test.status != 200 {
				return
			}
			var result platformusers.Result
			decodeJSON(t, body, &result)
			if len(result.Users) != test.count || len(result.Unsearched) != 0 {
				t.Fatalf("result = %+v", result)
			}
			if test.count > 0 && test.memberships >= 0 {
				for _, user := range result.Users {
					if len(user.Memberships) != test.memberships || len(user.Invitations) != test.invitations || user.Subject == "" {
						t.Fatalf("user = %+v", user)
					}
					if user.Email == "carol@example.test" && user.LastSignInAt != formatTime(now) {
						t.Fatalf("last sign in = %q", user.LastSignInAt)
					}
					for _, membership := range user.Memberships {
						if membership.Name == "" || membership.JoinedAt == "" || membership.Role != "owner" {
							t.Fatalf("membership = %+v", membership)
						}
					}
				}
			}
			if count := platformAuditCount(t, f.service, "user_staff", "platform_users_searched"); count != 0 || strings.Contains(body, "Alpha secret project") {
				t.Fatalf("routine search audit=%d or content leak: %s", count, body)
			}
		})
	}
	for _, role := range []string{"admin", "billing", "support", "viewer"} {
		t.Run(role, func(t *testing.T) {
			if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.platform_members SET role=$1 WHERE email='staff@example.test'", role); err != nil {
				t.Fatal(err)
			}
			response, body := staff.Get("/api/cloud/platform/users?q=staff")
			var result platformusers.Result
			decodeJSON(t, body, &result)
			if response.StatusCode != 200 || len(result.Users) != 1 || result.Users[0].PlatformRole != role {
				t.Fatalf("role result = %d %s", response.StatusCode, body)
			}
		})
	}
	for i := range 60 {
		email := fmt.Sprintf("cap%02d@example.test", i)
		identity := auth.Identity{Subject: email, Email: email, EmailVerified: true, Hosted: &auth.HostedIdentity{Subject: email, SessionID: email, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}}
		if err := f.service.auth.createSession(t.Context(), email, "csrf", identity); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.auth.store.db.ExecContext(t.Context(), "UPDATE platform.sessions SET created_at=$1 WHERE token_hash=$2", formatTime(now.Add(time.Duration(i+1)*time.Hour)), email); err != nil {
			t.Fatal(err)
		}
	}
	_, body = staff.Get("/api/cloud/platform/users?q=cap&sort=email")
	var capped platformusers.Result
	decodeJSON(t, body, &capped)
	if len(capped.Users) != 50 || capped.Users[49].Email != "cap49@example.test" {
		t.Fatalf("cap = %+v", capped)
	}
	for _, test := range []struct {
		name, query, first string
		total, page, count int
	}{
		{"newest sign-in default", "q=cap", "cap59@example.test", 60, 1, 50},
		{"oldest sign-in", "q=cap&sort=last_sign_in&direction=asc", "cap00@example.test", 60, 1, 50},
		{"sign-in paging", "q=cap&page=2", "cap09@example.test", 60, 2, 10},
		{"second page", "q=cap&sort=email&page=2", "cap50@example.test", 60, 2, 10},
		{"descending before paging", "q=cap&sort=email&direction=desc&page=2", "cap09@example.test", 60, 2, 10},
		{"clamp page", "q=cap&sort=email&page=999", "cap50@example.test", 60, 2, 10},
		{"invalid page", "q=cap&sort=email&page=-1", "cap00@example.test", 60, 1, 50},
		{"staff", "segment=staff", "staff@example.test", 3, 1, 3},
		{"role", "role=viewer", "staff@example.test", 1, 1, 1},
		{"role none before paging", "q=cap&role=none&page=2&sort=email", "cap50@example.test", 60, 2, 10},
		{"no organization before paging", "q=cap&segment=no_organization&page=2&sort=email", "cap50@example.test", 60, 2, 10},
		{"organization", "organization=org_alpha&q=alice", "alice@example.test", 1, 1, 1},
		{"invited", "segment=invited", "carol@example.test", 1, 1, 1},
		{"invitation organization", "organization=org_alpha&q=carol", "carol@example.test", 1, 1, 1},
		{"combined filters", "organization=org_alpha&segment=staff", "", 0, 1, 0},
		{"membership count sort", "sort=organizations&direction=desc", "alice@example.test", 68, 1, 50},
		{"role sort", "sort=role&direction=desc", "staff@example.test", 68, 1, 50},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, body := staff.Get("/api/cloud/platform/users?" + test.query)
			var result platformusers.Result
			decodeJSON(t, body, &result)
			if response.StatusCode != 200 || result.Total != test.total || result.Page != test.page || len(result.Users) != test.count || result.PageSize != 50 || len(result.Organizations) != 2 {
				t.Fatalf("page result = %d %+v", response.StatusCode, result)
			}
			if test.first != "" && result.Users[0].Email != test.first {
				t.Fatalf("first user = %s, want %s", result.Users[0].Email, test.first)
			}
		})
	}
	_, body = staff.Get("/api/cloud/platform/users?segment=staff")
	var counts platformusers.Result
	decodeJSON(t, body, &counts)
	if counts.Counts.All != 68 || counts.Counts.Staff != 3 || counts.Counts.Invited != 1 || counts.Counts.NoOrganization != 67 {
		t.Fatalf("segment counts = %+v", counts.Counts)
	}
	alpha, ok := f.fixtures["org_alpha"]
	if !ok {
		t.Fatal("missing alpha tenant fixture")
	}
	db := alpha.Database
	for i := range 900 {
		email := fmt.Sprintf("large%03d@example.test", i)
		if _, err := db.ExecContext(t.Context(), "INSERT INTO public.hosted_invitations(id,email,organization_id,role,accepted_user_id,created_at,expires_at) VALUES($1,$2,'org_alpha','member','',$3,$4)", email, email, formatTime(now), formatTime(now.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		query, first string
		total        int
	}{
		{"", "cap59@example.test", 968},
		{"q=large&sort=email", "large000@example.test", 900},
		{"q=large&sort=email&page=18", "large850@example.test", 900},
		{"q=large&segment=invited&sort=email&page=2", "large050@example.test", 900},
		{"q=large&organization=org_alpha&sort=email&page=2", "large050@example.test", 900},
		{"q=large899@example.test", "large899@example.test", 1},
	} {
		t.Run(test.query, func(t *testing.T) {
			response, body := staff.Get("/api/cloud/platform/users?" + test.query)
			var result platformusers.Result
			decodeJSON(t, body, &result)
			if response.StatusCode != http.StatusOK || result.Total != test.total || len(result.Unsearched) != 0 || len(result.Users) == 0 || result.Users[0].Email != test.first {
				t.Fatalf("large tenant = %d %+v", response.StatusCode, result)
			}
		})
	}
	original := f.service.config.Transport
	f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		if org.ID == "org_beta" {
			return timedOutPlatformTransport{}, nil
		}
		return original(org)
	}
	_, body = staff.Get("/api/cloud/platform/users?q=alice")
	var partial platformusers.Result
	decodeJSON(t, body, &partial)
	if len(partial.Users) != 1 || len(partial.Users[0].Memberships) != 1 || len(partial.Unsearched) != 1 || partial.Unsearched[0].ID != "org_beta" {
		t.Fatalf("partial = %+v", partial)
	}
	for _, query := range []string{"q=only", "q=only&segment=no_organization", "q=staff&segment=no_organization", "q=carol&segment=no_organization"} {
		t.Run("partial "+query, func(t *testing.T) {
			_, body := staff.Get("/api/cloud/platform/users?" + query)
			var result platformusers.Result
			decodeJSON(t, body, &result)
			if len(result.Unsearched) != 1 || result.Counts.NoOrganization != 0 || strings.Contains(query, "segment=") && result.Total != 0 {
				t.Fatalf("unknown memberships classified as absent: %+v", result)
			}
		})
	}
}

type platformHealthLauncher struct {
	Launcher
	started  time.Time
	restarts int
}

func (l *platformHealthLauncher) Health(_ string, now time.Time) (*int64, *int) {
	uptime := int64(now.Sub(l.started) / time.Second)
	return &uptime, &l.restarts
}
