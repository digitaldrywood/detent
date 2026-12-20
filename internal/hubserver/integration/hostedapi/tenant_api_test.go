package hostedapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const appShellTestBody = `<!doctype html><html><head><link rel="icon" href="/static/app/conversation/favicon.svg"><script type="module" crossorigin src="/static/app/conversation/app.js"></script><link rel="stylesheet" crossorigin href="/static/app/conversation/app.css"></head><body><div id="root"></div></body></html>`

func appShellWant(base, signIn string) string {
	return `<!doctype html><html><head><meta name="detent-base-path" content="` + base + `"><meta name="detent-sign-in-path" content="` + signIn + `"><link rel="icon" href="` + base + `/static/app/conversation/favicon.svg"><script type="module" crossorigin src="` + base + `/static/app/conversation/app.js"></script><link rel="stylesheet" crossorigin href="` + base + `/static/app/conversation/app.css"></head><body><div id="root"></div></body></html>`
}

func appClientBundle() fstest.MapFS {
	return fstest.MapFS{
		conversationClientShell:      &fstest.MapFile{Data: []byte(appShellTestBody)},
		"app/conversation/app.js":    &fstest.MapFile{Data: []byte("console.log(1)")},
		"fonts/Geist-Variable.woff2": &fstest.MapFile{Data: []byte("example-font")},
	}
}

type tenantInvitationView struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
}

type tenantMembersResponse struct {
	Members     []hostedMemberView     `json:"members"`
	Invitations []tenantInvitationView `json:"invitations"`
}

type fleetCheckoutGuidance struct {
	Status     string `json:"status"`
	FixCommand string `json:"fix_command"`
	Message    string `json:"message"`
}

type fleetLeaseView struct {
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
}

type fleetHostRunnerView struct {
	MachineID        string                                      `json:"machine_id"`
	HostUsed         int                                         `json:"host_used"`
	Leases           []fleetLeaseView                            `json:"leases"`
	ProjectCheckouts map[tracker.ProjectID]fleetCheckoutGuidance `json:"project_checkouts"`
}

type fleetHostResponse struct {
	Runners []fleetHostRunnerView `json:"runners"`
}

func (f *browserHostedFixture) invitationSeats(t *testing.T, email string) int {
	t.Helper()
	var count int
	if err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
		if _, err := r.AccessMemberReservation(t.Context(), email); errors.Is(err, corestore.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		count = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

func (f *browserHostedFixture) providerInvitations() int {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	return len(f.provider.invitations)
}

func (f *browserHostedFixture) setupRequest(t *testing.T, account, method, path string, value any) *httptest.ResponseRecorder {
	t.Helper()
	cookie := f.cookies[account]
	if cookie == nil {
		t.Fatal("account session cookie is missing")
	}
	var encoded string
	if value != nil {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		encoded = string(raw)
	}
	return f.rawAPI(t, account, method, path, encoded, map[string]string{
		"Origin":       f.server.URL,
		"X-CSRF-Token": hostedCSRF(cookie.Value),
	})
}

func TestHostedTenantAPIAuthorization(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	owner := f.cookies["owner"]
	viewer := f.cookies["viewer"]
	if owner == nil || viewer == nil {
		t.Fatal("owner or viewer session cookie is missing")
	}
	csrf := map[string]string{"X-CSRF-Token": hostedCSRF(owner.Value)}
	invite := `{"email":"boundary@example.test","role":"member","idempotency_key":"boundary"}`
	project := `{"name":"Boundary project","grant_access":true,"idempotency_key":"boundary"}`
	for _, test := range []struct {
		name, account, method, path, body string
		headers                           map[string]string
		status                            int
		code                              string
	}{
		{name: "anonymous members", method: http.MethodGet, path: "/members", status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "anonymous fleet", method: http.MethodGet, path: "/fleet", status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "anonymous projects", method: http.MethodGet, path: "/projects", status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "staff members", account: "staff", method: http.MethodGet, path: "/members", status: http.StatusForbidden, code: "forbidden"},
		{name: "staff projects", account: "staff", method: http.MethodGet, path: "/projects", status: http.StatusForbidden, code: "forbidden"},
		{name: "wrong organization session", account: "wrong-organization", method: http.MethodGet, path: "/members", status: http.StatusForbidden, code: "forbidden"},
		{name: "revoked session", account: "revoked", method: http.MethodGet, path: "/fleet", status: http.StatusUnauthorized, code: "unauthorized"},
		{name: "invite without CSRF", account: "owner", method: http.MethodPost, path: "/members/invitations", body: invite, status: http.StatusForbidden, code: "invalid_csrf"},
		{name: "invite with a foreign CSRF", account: "owner", method: http.MethodPost, path: "/members/invitations", body: invite, headers: map[string]string{"X-CSRF-Token": hostedCSRF("other")}, status: http.StatusForbidden, code: "invalid_csrf"},
		{name: "role change without CSRF", account: "owner", method: http.MethodPut, path: "/members/membership_user_browser_viewer/role", body: `{"role":"member"}`, status: http.StatusForbidden, code: "invalid_csrf"},
		{name: "project without CSRF", account: "owner", method: http.MethodPost, path: "/projects", body: project, status: http.StatusForbidden, code: "invalid_csrf"},
		{name: "bearer on the session API", method: http.MethodPost, path: "/members/invitations", body: invite, headers: map[string]string{"Authorization": "Bearer " + testHubAdminToken}, status: http.StatusForbidden, code: "forbidden"},
		{name: "bearer member read", method: http.MethodGet, path: "/members", headers: map[string]string{"Authorization": "Bearer " + testHubAdminToken}, status: http.StatusForbidden, code: "forbidden"},
		{name: "viewer invites", account: "viewer", method: http.MethodPost, path: "/members/invitations", body: invite, headers: map[string]string{"X-CSRF-Token": hostedCSRF(viewer.Value)}, status: http.StatusForbidden, code: "forbidden"},
		{name: "viewer revokes an invitation", account: "viewer", method: http.MethodDelete, path: "/members/invitations/invitation_browser_1", headers: map[string]string{"X-CSRF-Token": hostedCSRF(viewer.Value)}, status: http.StatusForbidden, code: "forbidden"},
		{name: "viewer creates a project", account: "viewer", method: http.MethodPost, path: "/projects", body: project, headers: map[string]string{"X-CSRF-Token": hostedCSRF(viewer.Value)}, status: http.StatusNotFound, code: "not_found"},
		{name: "invite without idempotency key", account: "owner", method: http.MethodPost, path: "/members/invitations", body: `{"email":"key@example.test","role":"member"}`, headers: csrf, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "invite with unknown field", account: "owner", method: http.MethodPost, path: "/members/invitations", body: `{"email":"key@example.test","role":"member","idempotency_key":"k","admin":true}`, headers: csrf, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "invite staff address", account: "owner", method: http.MethodPost, path: "/members/invitations", body: `{"email":"staff@example.test","role":"member","idempotency_key":"staff"}`, headers: csrf, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "project without explicit access", account: "owner", method: http.MethodPost, path: "/projects", body: `{"name":"Unapproved","grant_access":false,"idempotency_key":"unapproved"}`, headers: csrf, status: http.StatusUnprocessableEntity, code: "invalid_request"},
		{name: "project without idempotency key", account: "owner", method: http.MethodPost, path: "/projects", body: `{"name":"Keyless","grant_access":true}`, headers: csrf, status: http.StatusUnprocessableEntity},
		{name: "unknown invitation", account: "owner", method: http.MethodDelete, path: "/members/invitations/invitation_missing", headers: csrf, status: http.StatusNotFound, code: "not_found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.rawAPI(t, test.account, test.method, browserHostedOrganizationBase+test.path, test.body, test.headers)
			requireStatus(t, response, test.status)
			if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("content type = %q", response.Header().Get("Content-Type"))
			}
			var failure hubapi.APIErrorResponse
			decodeJSON(t, response, &failure)
			if test.code != "" && failure.Code != test.code || failure.Message == "" {
				t.Fatalf("error = %#v, want code %q", failure, test.code)
			}
		})
	}
	t.Run("another organization is not found", func(t *testing.T) {
		for _, path := range []string{"/members", "/fleet", "/projects", "/members/invitations"} {
			method := http.MethodGet
			if path == "/members/invitations" {
				method = http.MethodPost
			}
			response := f.rawAPI(t, "owner", method, "/api/v2/organizations/org_other"+path, invite, csrf)
			requireStatus(t, response, http.StatusNotFound)
		}
	})
}

func TestHostedInvitationLifecycle(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixtureServing(t, true, "org_browser_preview")
	var created tenantInvitationView
	decodeJSON(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/members/invitations", map[string]any{
		"email": "Pending@Example.test", "role": "member", "idempotency_key": "pending",
	}, http.StatusCreated), &created)
	if created.ID == "" || created.Email != "pending@example.test" || created.Role != "member" || created.CreatedAt == "" {
		t.Fatalf("invitation = %#v", created)
	}
	for _, test := range []struct {
		account     string
		invitations int
		members     []string
	}{
		{account: "owner", invitations: 1, members: []string{"user_browser_owner", "user_browser_viewer"}},
		{account: "viewer", members: []string{"user_browser_viewer"}},
		{account: "support-viewer", members: []string{"user_browser_viewer"}},
	} {
		t.Run("list as "+test.account, func(t *testing.T) {
			var members tenantMembersResponse
			decodeJSON(t, f.api(t, test.account, http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
			users := []string{}
			for _, member := range members.Members {
				users = append(users, member.UserID)
			}
			if !slices.Equal(users, test.members) || len(members.Invitations) != test.invitations {
				t.Fatalf("members = %v, invitations = %#v", users, members.Invitations)
			}
			if test.invitations == 1 && (members.Invitations[0].ID != created.ID || members.Invitations[0].ExpiresAt != created.ExpiresAt) {
				t.Fatalf("pending invitation = %#v", members.Invitations[0])
			}
		})
	}
	seats := f.invitationSeats(t, "pending@example.test")
	if seats != 1 {
		t.Fatalf("reserved seats = %d", seats)
	}
	path := browserHostedOrganizationBase + "/members/invitations/" + url.PathEscape(created.ID)
	for _, action := range []string{"resend", "revoke"} {
		t.Run(action+" refusal preserves invitation and seat", func(t *testing.T) {
			method, target := http.MethodDelete, path
			if action == "resend" {
				method, target = http.MethodPost, path+"/resend"
			}
			f.api(t, "viewer", method, target, map[string]any{"idempotency_key": action + "-viewer"}, http.StatusForbidden)
			calls := 0
			f.provider.invitationDelivery = func(ctx context.Context, id, gotAction string) error {
				calls++
				if id != created.ID || gotAction != action {
					t.Fatalf("provider invitation action = %s %s", gotAction, id)
				}
				var invitation accessstore.Invitation
				var reservation accessstore.MemberReservation
				err := f.repository.ReadTenant(ctx, f.organization, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					invitation, err = r.AccessInvitation(ctx, id)
					if err != nil {
						return err
					}
					reservation, err = r.AccessMemberReservation(ctx, created.Email)
					return err
				})
				if err != nil || invitation.ID != id || invitation.AcceptedUserID != "" || reservation.Email != created.Email {
					t.Fatalf("provider called after local removal: pending=%+v held=%+v err=%v", invitation, reservation, err)
				}
				return auth.ErrHostedIdentity
			}
			defer func() { f.provider.invitationDelivery = nil }()
			f.api(t, "owner", method, target, map[string]any{"idempotency_key": action + "-failure"}, http.StatusServiceUnavailable)
			var members tenantMembersResponse
			decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
			if calls != 1 || len(members.Invitations) != 1 || members.Invitations[0].ID != created.ID {
				t.Fatalf("failed provider action: calls=%d invitations=%#v", calls, members.Invitations)
			}
			if seats = f.invitationSeats(t, created.Email); seats != 1 {
				t.Fatalf("failed provider action released seat: %d", seats)
			}
		})
	}
	f.api(t, "owner", http.MethodPost, path+"/resend", map[string]any{"idempotency_key": "resend"}, http.StatusNoContent)
	called := false
	f.provider.invitationDelivery = func(ctx context.Context, id, action string) error {
		called = true
		var pending accessstore.Invitation
		err := f.repository.ReadTenant(ctx, f.organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			pending, err = r.AccessInvitation(ctx, id)
			return err
		})
		if err != nil || pending.ID != id || action != "revoke" {
			t.Fatalf("revoke called after local deletion: pending=%+v action=%s err=%v", pending, action, err)
		}
		return nil
	}
	response := f.api(t, "owner", http.MethodDelete, path, map[string]any{"idempotency_key": "revoke"}, http.StatusNoContent)
	f.provider.invitationDelivery = nil
	providerInvitation, err := f.provider.Invitation(t.Context(), created.ID)
	if err != nil || !called || providerInvitation.State != "revoked" {
		t.Fatalf("provider revoke: called=%t invitation=%#v err=%v", called, providerInvitation, err)
	}
	if response.Body.Len() != 0 {
		t.Fatalf("revocation body = %q", response.Body.String())
	}
	f.api(t, "owner", http.MethodDelete, path, map[string]any{"idempotency_key": "revoke"}, http.StatusNotFound)
	var members tenantMembersResponse
	decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
	if len(members.Invitations) != 0 {
		t.Fatalf("revoked invitation is still pending: %#v", members.Invitations)
	}
	if seats = f.invitationSeats(t, "pending@example.test"); seats != 0 {
		t.Fatalf("revocation kept %d reserved seats", seats)
	}
	if response := f.page(t, "", "/invite?invitation_token="+url.QueryEscape(created.ID)); response.Code != http.StatusForbidden {
		t.Fatalf("revoked invitation link status = %d", response.Code)
	}
}

func TestHostedSharedTenantAPI(t *testing.T) {
	t.Parallel()
	f := newHostedSharedFixture(t, func(cfg *hubfixture.Config) {
		cfg.StaticFS = appClientBundle()
	})
	owner := f.member(t, "owner", "owner", "write")
	viewer := f.member(t, "viewer", "viewer", "read")
	staff := f.member(t, "staffer", "owner", "write")
	staff.Identity.Email = "staff@example.test"
	ownerCSRF := cloudassert.CSRFToken("shared-user_owner", "org_security")
	api := "/api/v2/organizations/org_security"
	invite := `{"email":"shared@example.test","role":"member","idempotency_key":"shared"}`
	for _, test := range []struct {
		name     string
		request  hostedSharedRequest
		status   int
		shell    bool
		location string
	}{
		{name: "owner members", request: hostedSharedRequest{user: &owner, target: api + "/members"}, status: http.StatusOK},
		{name: "viewer members", request: hostedSharedRequest{user: &viewer, target: api + "/members"}, status: http.StatusOK},
		{name: "viewer fleet", request: hostedSharedRequest{user: &viewer, target: api + "/fleet"}, status: http.StatusOK},
		{name: "viewer projects", request: hostedSharedRequest{user: &viewer, target: api + "/projects"}, status: http.StatusOK},
		{name: "invite without CSRF", request: hostedSharedRequest{user: &owner, method: http.MethodPost, target: api + "/members/invitations", body: invite}, status: http.StatusForbidden},
		{name: "invite with another organization's CSRF", request: hostedSharedRequest{user: &owner, method: http.MethodPost, target: api + "/members/invitations", body: invite, csrf: cloudassert.CSRFToken("shared-user_owner", "org_other")}, status: http.StatusForbidden},
		{name: "invite with the entry CSRF", request: hostedSharedRequest{user: &owner, method: http.MethodPost, target: api + "/members/invitations", body: invite, csrf: ownerCSRF}, status: http.StatusCreated},
		{name: "other organization API", request: hostedSharedRequest{user: &owner, target: "/api/v2/organizations/org_other/members"}, status: http.StatusNotFound},
		{name: "platform member uses tenant role", request: hostedSharedRequest{user: &staff, target: api + "/members"}, status: http.StatusOK},
		{name: "member root", request: hostedSharedRequest{user: &owner, target: "/organizations/org_security"}, status: http.StatusPermanentRedirect, location: "/local-organization/work"},
		{name: "member project", request: hostedSharedRequest{user: &viewer, target: "/organizations/org_security/projects/prj_security"}, status: http.StatusPermanentRedirect, location: "/local-organization/projects/prj_security"},
		{name: "member project issue", request: hostedSharedRequest{user: &viewer, target: "/organizations/org_security/projects/prj_security/issues/wi_any"}, status: http.StatusNotFound},
		{name: "member project changes", request: hostedSharedRequest{user: &viewer, target: "/organizations/org_security/projects/prj_security/changes"}, status: http.StatusPermanentRedirect, location: "/local-organization/projects/prj_security/changes"},
		{name: "platform member uses tenant shell", request: hostedSharedRequest{user: &staff, target: "/organizations/org_security"}, status: http.StatusPermanentRedirect, location: "/local-organization/work"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.serve(t, test.request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
			if got := response.Header().Get("Location"); got != test.location {
				t.Fatalf("location = %q, want %q", got, test.location)
			}
			if got := response.Body.String() == appShellWant("/organizations/org_security", "/organizations?switch=1"); got != test.shell {
				t.Fatalf("shell served = %t, want %t: %s", got, test.shell, response.Body.String())
			}
			if test.status != http.StatusOK || test.shell || !strings.HasPrefix(test.request.target, api) {
				return
			}
			var payload any
			if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode %s: %v", response.Body.String(), err)
			}
		})
	}
	response := f.serve(t, hostedSharedRequest{user: &viewer, target: api + "/members"})
	var members tenantMembersResponse
	if err := json.Unmarshal(response.Body.Bytes(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Members) != 1 || members.Members[0].UserID != "user_viewer" || len(members.Invitations) != 0 {
		t.Fatalf("viewer members = %#v", members)
	}
	response = f.serve(t, hostedSharedRequest{user: &owner, target: api + "/members"})
	if err := json.Unmarshal(response.Body.Bytes(), &members); err != nil {
		t.Fatal(err)
	}
	if len(members.Invitations) != 1 || members.Invitations[0].Email != "shared@example.test" {
		t.Fatalf("owner invitations = %#v", members.Invitations)
	}
	revoke := f.serve(t, hostedSharedRequest{user: &owner, method: http.MethodDelete, target: api + "/members/invitations/" + members.Invitations[0].ID, body: `{"idempotency_key":"revoke"}`, csrf: ownerCSRF})
	if revoke.Code != http.StatusNoContent {
		t.Fatalf("shared revocation = %d: %s", revoke.Code, revoke.Body.String())
	}
}

func TestHostedFleetHostUsageScope(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	if _, err := f.admin.ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", f.organization, f.project); err != nil {
		t.Fatal(err)
	}
	organization := browserHostedOrganizationBase
	base := organization + "/projects/" + f.privateProject
	descriptor := hubtest.PolicyDescriptor()
	expectedID := descriptor.ID
	descriptor.Gates.Kind, descriptor.Gates.AutomatedReview = "human_review", ""
	descriptor = descriptor.WithID()
	requireStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/onboarding/policy", policy.Change{ExpectedID: expectedID, Policy: descriptor}), http.StatusOK)
	binding := runnerauth.NewBinding()
	enrollment := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{tracker.ProjectID(f.project), tracker.ProjectID(f.privateProject)}, Operations: []string{runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, TTLSeconds: 900}
	response := f.setupRequest(t, "owner", http.MethodPost, organization+"/runner-enrollments", enrollment)
	requireStatus(t, response, http.StatusCreated)
	var issued runnerauth.Enrollment
	decodeJSON(t, response, &issued)
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	redemption := runnerauth.Redemption{BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, Binding: binding, Credential: credential, Hostname: "shared-host", DisplayName: "Shared runner", Capacity: 2, Version: "test", OS: "linux", Architecture: "amd64"}
	requireStatus(t, bearerRequest(t, f.service.Handler(), http.MethodPost, organization+"/runner-enrollments/redeem", issued.Token, redemption), http.StatusCreated)
	requireStatus(t, bearerRequest(t, f.service.Handler(), http.MethodPost, base+"/machines/"+string(binding.MachineID)+"/heartbeat", credential, map[string]any{
		"version":           "test",
		"capacity":          redemption.Capacity,
		"display_name":      redemption.DisplayName,
		"backend_isolation": redemption.BackendIsolation,
		"capacity_configuration": runnerauth.CapacityConfig{
			Revision:     strings.Repeat("c", 64),
			LocalLimit:   redemption.Capacity,
			ClientLimit:  redemption.Capacity,
			RuntimeLimit: redemption.Capacity,
			Manageable:   true,
			ObservedAt:   f.clock(),
		},
	}), http.StatusOK)
	response = f.setupRequest(t, "owner", http.MethodPost, base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "private-run"}, Title: "Private billing ledger export", Body: "Export invoice ledger rows for private tenant billing reconciliation.\n## Acceptance criteria\nCSV invoice totals match monthly ledger balances.\n## Must not break\nExisting invoice PDF generation.\n## How we know it worked\nLedger export integration tests pass.", State: "Todo"})
	requireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	decodeJSON(t, response, &issue)
	response = bearerRequest(t, f.service.Handler(), http.MethodPost, base+"/claims", credential, tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: binding.MachineID, SessionID: "private-run", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
	requireStatus(t, response, http.StatusOK)
	response = f.setupRequest(t, "owner", http.MethodPost, base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "second-run"}, Title: "Rotate webhook signing certificate", Body: "Generate fresh webhook signing keypairs and update delivery verification.\n## Acceptance criteria\nDual-key HMAC signatures validate during rollover.\n## Must not break\nActive subscriber delivery retries.\n## How we know it worked\nWebhook signature rollover unit tests pass.", State: "Todo"})
	requireStatus(t, response, http.StatusOK)
	var second tracker.NativeIssue
	decodeJSON(t, response, &second)
	response = bearerRequest(t, f.service.Handler(), http.MethodPost, base+"/claims", credential, tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: second.WorkItemID, MachineID: binding.MachineID, SessionID: "second-run", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
	requireStatus(t, response, http.StatusOK)
	var reporterPrincipal string
	if err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
		member, err := r.AccessMember(t.Context(), "user_browser_viewer")
		reporterPrincipal = member.PrincipalID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	checks := runnerauth.LocalChecks{Checkout: "failed", Setup: "failed", Doctor: "pending", Provider: "pending", CheckoutMessage: "Cannot clone https://github.com/acme/private.git", CheckoutFix: "gh auth login"}
	requireStatus(t, bearerRequest(t, f.service.Handler(), http.MethodPost, base+"/machines/"+string(binding.MachineID)+"/heartbeat", credential, map[string]any{"version": "test", "capacity": 2, "display_name": "Shared runner", "local_checks": checks}), http.StatusOK)
	for _, test := range []struct {
		name, account, role   string
		allProjects, ownIssue bool
		used, leases          int
	}{
		{name: "owner all projects", account: "owner", role: "owner", allProjects: true, used: 2, leases: 2},
		{name: "viewer restricted projects", account: "viewer", role: "viewer"},
		{name: "reporter restricted projects", account: "viewer", role: "reporter"},
		{name: "reporter all projects hidden work", account: "viewer", role: "reporter", allProjects: true},
		{name: "reporter all projects own and hidden work", account: "viewer", role: "reporter", allProjects: true, ownIssue: true, used: 1, leases: 1},
		{name: "member all projects", account: "viewer", role: "member", allProjects: true, used: 2, leases: 2},
		{name: "admin all projects", account: "viewer", role: "admin", allProjects: true, used: 2, leases: 2},
		{name: "viewer all projects", account: "viewer", role: "viewer", allProjects: true, used: 2, leases: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.account == "viewer" {
				if err := f.provider.SetMembershipRole(t.Context(), "membership_user_browser_viewer", test.role); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					member, err := w.AccessMember(t.Context(), "user_browser_viewer")
					if err != nil {
						return err
					}
					member.Role = test.role
					return w.UpdateAccessMember(t.Context(), member)
				}); err != nil {
					t.Fatal(err)
				}
				if test.allProjects && test.role != "admin" {
					requireStatus(t, f.form(t, "owner", "/organization/grants", url.Values{"user": {"user_browser_viewer"}, "project": {f.privateProject}}), http.StatusSeeOther)
				} else if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					return w.DeleteAccessProjectGrant(t.Context(), "user_browser_viewer", tracker.ProjectID(f.privateProject))
				}); err != nil {
					t.Fatal(err)
				}
			}
			actor := second.Actor
			if test.ownIssue {
				actor.PrincipalID = reporterPrincipal
			}
			if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
				item, err := w.WorkItem(t.Context(), tracker.ProjectID(f.privateProject), tracker.NativeWorkItemID(second.WorkItemID))
				if err != nil {
					return err
				}
				item.ActorKind, item.ActorPrincipalID = &actor.Kind, &actor.PrincipalID
				_, err = w.UpdateWorkItem(t.Context(), item)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			var fleet fleetHostResponse
			decodeJSON(t, f.api(t, test.account, http.MethodGet, organization+"/fleet", nil, http.StatusOK), &fleet)
			if len(fleet.Runners) != 1 || fleet.Runners[0].MachineID != string(binding.MachineID) || fleet.Runners[0].HostUsed != test.used || len(fleet.Runners[0].Leases) != test.leases {
				t.Fatalf("fleet = %#v", fleet.Runners)
			}
			if test.role == "reporter" {
				for _, lease := range fleet.Runners[0].Leases {
					if !test.ownIssue || lease.WorkItemID != second.WorkItemID {
						t.Fatalf("hidden lease=%+v", lease)
					}
				}
			}
			checkout, reported := fleet.Runners[0].ProjectCheckouts[tracker.ProjectID(f.privateProject)]
			if reported != test.allProjects || reported && (checkout.Status != "missing" || checkout.FixCommand != "gh auth login" || checkout.Message != checks.CheckoutMessage) {
				t.Fatalf("checkout guidance leaked or missing: %+v", fleet.Runners[0].ProjectCheckouts)
			}
		})
	}
}

func TestHostedInvitationConcurrentKeyInvitesOnce(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	owner := f.cookies["owner"]
	if owner == nil {
		t.Fatal("owner session cookie is missing")
	}
	path := browserHostedOrganizationBase + "/members/invitations"
	body := `{"email":"race@example.test","role":"member","idempotency_key":"race"}`
	headers := map[string]string{"X-CSRF-Token": hostedCSRF(owner.Value)}
	entered, release := make(chan struct{}), make(chan struct{})
	var enter, unblock sync.Once
	f.provider.mu.Lock()
	f.provider.inviteBarrier = func() {
		enter.Do(func() {
			close(entered)
			<-release
		})
	}
	f.provider.mu.Unlock()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- f.rawAPI(t, "owner", http.MethodPost, path, body, headers) }()
	t.Cleanup(func() {
		unblock.Do(func() { close(release) })
		<-first
	})
	select {
	case <-entered:
	case response := <-first:
		first <- response
		t.Fatalf("first request finished before the provider call: status=%d body=%s", response.Code, response.Body.String())
	}
	overlap := f.rawAPI(t, "owner", http.MethodPost, path, body, headers)
	if overlap.Code != http.StatusConflict || !strings.Contains(overlap.Body.String(), `"code":"idempotency_in_progress"`) {
		t.Fatalf("overlapping duplicate status = %d, want 409 idempotency_in_progress: %s", overlap.Code, overlap.Body.String())
	}
	unblock.Do(func() { close(release) })
	created := <-first
	first <- created
	if created.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201: %s", created.Code, created.Body.String())
	}
	var invitation tenantInvitationView
	decodeJSON(t, created, &invitation)
	if invitation.ID == "" || f.providerInvitations() != 1 {
		t.Fatalf("invitation %q, provider invitations %d", invitation.ID, f.providerInvitations())
	}
	retry := f.rawAPI(t, "owner", http.MethodPost, path, body, headers)
	if retry.Code != http.StatusCreated {
		t.Fatalf("retry status = %d: %s", retry.Code, retry.Body.String())
	}
	var replay tenantInvitationView
	decodeJSON(t, retry, &replay)
	if replay.ID != invitation.ID || f.providerInvitations() != 1 {
		t.Fatalf("retry invitation %s, first %s, provider invitations %d", replay.ID, invitation.ID, f.providerInvitations())
	}
}
