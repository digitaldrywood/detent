package hostedapi_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type organizationNameSettings struct {
	Name string `json:"name"`
}

type hostedRoleView struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type hostedGrantView struct {
	ProjectID string `json:"project_id"`
	Write     bool   `json:"write"`
	Runner    bool   `json:"runner"`
}

type hostedMemberView struct {
	ID            string            `json:"id"`
	UserID        string            `json:"user_id"`
	Email         string            `json:"email"`
	Name          string            `json:"name"`
	Role          string            `json:"role"`
	NeverSignedIn bool              `json:"never_signed_in"`
	Grants        []hostedGrantView `json:"grants"`
}

type hostedInvitationView struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"expires_at"`
}

type hostedMembersResponse struct {
	MemberCount int                    `json:"member_count"`
	Roles       []hostedRoleView       `json:"roles"`
	Members     []hostedMemberView     `json:"members"`
	Invitations []hostedInvitationView `json:"invitations"`
}

type organizationProjectRank struct {
	Revision   int64               `json:"revision"`
	ProjectIDs []tracker.ProjectID `json:"project_ids"`
}

type projectRankChange struct {
	ExpectedRevision int64               `json:"expected_revision"`
	ProjectIDs       []tracker.ProjectID `json:"project_ids"`
}

type hostedFleetRunnerView struct {
	Revision          int64               `json:"revision"`
	Editable          bool                `json:"editable"`
	EditRefusalReason string              `json:"edit_refusal_reason"`
	Routing           *runnerauth.Routing `json:"routing"`
}

type hostedFleetResponse struct {
	Editable bool                    `json:"editable"`
	Runners  []hostedFleetRunnerView `json:"runners"`
}

func TestHostedRunnerEnrollmentValidation(t *testing.T) {
	t.Parallel()
	var logs hostedLogBuffer
	f := newBrowserHostedFixtureServing(t, true, "org_browser_preview", func(cfg *hubserver.Config) {
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	path := browserHostedOrganizationBase + "/runner-enrollments"
	for _, test := range []struct {
		name, scope, reason string
		projects            []tracker.ProjectID
	}{
		{name: "selected projects", scope: "projects", projects: []tracker.ProjectID{tracker.ProjectID(f.project)}},
		{name: "organization", scope: "organization"},
		{name: "unknown project", scope: "projects", projects: []tracker.ProjectID{"project_unknown"}, reason: "Enrollment projects must be unique and belong to the organization"},
		{name: "duplicate projects", scope: "projects", projects: []tracker.ProjectID{tracker.ProjectID(f.project), tracker.ProjectID(f.project)}, reason: "Enrollment projects must be unique and belong to the organization"},
		{name: "empty selection", scope: "projects", reason: "Enrollment requires valid or omitted host IDs, a project or organization scope and operations, and a TTL of 1 to 900 seconds"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := runnerauth.EnrollmentRequest{Scope: test.scope, ProjectIDs: test.projects, Operations: []string{runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, TTLSeconds: 900}
			if test.reason == "" {
				var enrollment runnerauth.Enrollment
				decodeJSON(t, f.api(t, "owner", http.MethodPost, path, request, http.StatusCreated), &enrollment)
				if enrollment.ID == "" || enrollment.Token == "" || enrollment.ExpiresAt.IsZero() {
					t.Fatalf("incomplete enrollment: id=%q expires=%v", enrollment.ID, enrollment.ExpiresAt)
				}
				return
			}
			var failure hubapi.APIErrorResponse
			decodeJSON(t, f.api(t, "owner", http.MethodPost, path, request, http.StatusUnprocessableEntity), &failure)
			if failure.Code != "invalid_request" || failure.Message != test.reason {
				t.Fatalf("failure = %#v, want invalid_request and %q", failure, test.reason)
			}
			for _, want := range []string{"error=", "invalid_request", test.reason, "method=POST", "route=" + enrollmentBase} {
				if !strings.Contains(logs.String(), want) {
					t.Fatalf("enrollment failure log lacks %q: %s", want, logs.String())
				}
			}
		})
	}
	privateField := "private-token@example.test"
	for _, test := range []struct {
		name, body, message, reason string
	}{
		{name: "unknown field", body: `{"` + privateField + `":true}`, message: privateField, reason: "Request body contains an unknown field"},
		{name: "invalid field type", body: `{"ttl_seconds":"` + privateField + `"}`, message: "invalid type for field ttl_seconds", reason: "Request body contains an invalid field type"},
		{name: "malformed JSON", body: `{"scope":"` + privateField + `"`, message: "Request body is invalid", reason: "Malformed JSON request body"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cookie := f.cookies["owner"]
			request := httptest.NewRequest(http.MethodPost, f.server.URL+path, strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", f.server.URL)
			request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
			request.AddCookie(cookie)
			response := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(response, request)
			requireStatus(t, response, http.StatusUnprocessableEntity)
			var failure hubapi.APIErrorResponse
			decodeJSON(t, response, &failure)
			if failure.Code != "invalid_request" || !strings.Contains(failure.Message, test.message) {
				t.Fatalf("invalid request response lost its actionable reason: %#v", failure)
			}
			output := logs.String()
			if !strings.Contains(output, test.reason) {
				t.Fatalf("enrollment log lacks safe rejection reason %q", test.reason)
			}
			if strings.Contains(output, privateField) {
				t.Fatal("enrollment logs expose the request-controlled field or value")
			}
		})
	}
}

func TestHostedMemberManagement(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixtureServing(t, true, "org_browser_preview")
	base := browserHostedOrganizationBase + "/members/"
	t.Run("organization rename", func(t *testing.T) {
		for _, test := range []struct {
			name, role, value string
			status            int
		}{
			{"owner", "owner", " Renamed team ", http.StatusOK},
			{"admin", "admin", "Renamed team", http.StatusOK},
			{"member", "member", "Renamed team", http.StatusForbidden},
			{"viewer", "viewer", "Renamed team", http.StatusForbidden},
			{"empty", "owner", "  ", http.StatusUnprocessableEntity},
			{"long", "owner", strings.Repeat("a", 121), http.StatusUnprocessableEntity},
			{"wrong organization", "owner", "Renamed team", http.StatusNotFound},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newBrowserHostedFixtureServing(t, true, "org_browser_preview")
				if err := f.provider.SetMembershipRole(t.Context(), "membership_user_browser_owner", test.role); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					member, err := w.AccessMember(t.Context(), "user_browser_owner")
					if err != nil {
						return err
					}
					member.Role = test.role
					return w.UpdateAccessMember(t.Context(), member)
				}); err != nil {
					t.Fatal(err)
				}
				var before string
				if err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
					organization, err := r.AccessOrganization(t.Context())
					before = organization.Name
					return err
				}); err != nil {
					t.Fatal(err)
				}
				path := browserHostedOrganizationBase + "/name"
				if test.name == "wrong organization" {
					path = "/api/v2/organizations/org_other/name"
				}
				f.api(t, "owner", http.MethodPut, path, map[string]string{"name": test.value, "idempotency_key": "rename-" + test.name}, test.status)
				var after string
				if err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
					organization, err := r.AccessOrganization(t.Context())
					after = organization.Name
					return err
				}); err != nil {
					t.Fatal(err)
				}
				want := before
				if test.status == http.StatusOK {
					want = "Renamed team"
				}
				if after != want {
					t.Fatalf("organization name = %q, want %q", after, want)
				}
				if test.name == "owner" {
					f.api(t, "owner", http.MethodPut, path, map[string]string{"name": "Latest team", "idempotency_key": "rename-later"}, http.StatusOK)
					var replay organizationNameSettings
					decodeJSON(t, f.api(t, "owner", http.MethodPut, path, map[string]string{"name": test.value, "idempotency_key": "rename-owner"}, http.StatusOK), &replay)
					if replay.Name != "Renamed team" {
						t.Fatalf("replayed name = %q", replay.Name)
					}
					f.api(t, "owner", http.MethodPut, path, map[string]string{"name": "Conflicting name", "idempotency_key": "rename-owner"}, http.StatusConflict)
					f.api(t, "owner", http.MethodPut, path, map[string]string{"name": "Missing key"}, http.StatusUnprocessableEntity)
					var audits int
					if err := f.admin.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM hosted_audit WHERE organization_id=$1 AND event='action' AND route=$2", f.organization, "PUT /api/v2/organizations/:organization/name").Scan(&audits); err != nil {
						t.Fatal(err)
					}
					if audits != 2 {
						t.Fatalf("rename audits = %d, want 2", audits)
					}
					var current organizationNameSettings
					decodeJSON(t, f.api(t, "viewer", http.MethodGet, path, nil, http.StatusOK), &current)
					if current.Name != "Latest team" {
						t.Fatalf("current name = %q", current.Name)
					}
				}
			})
		}
	})
	t.Run("read-only member count", func(t *testing.T) {
		var members hostedMembersResponse
		decodeJSON(t, f.api(t, "viewer", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
		if members.MemberCount != 2 || len(members.Members) != 1 || members.Members[0].UserID != "user_browser_viewer" || len(members.Invitations) != 0 {
			t.Fatalf("read-only members = %#v", members)
		}
	})
	t.Run("member identities", func(t *testing.T) {
		for _, test := range []struct {
			name                                string
			neverSignedIn, missingEmail, hidden bool
		}{
			{name: "signed in member"},
			{name: "provider member without local row", neverSignedIn: true},
			{name: "signed in member with missing email", missingEmail: true},
			{name: "locally removed member stays hidden", hidden: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newBrowserHostedFixtureServing(t, true, "org_browser_preview")
				user := "user_browser_viewer"
				if test.neverSignedIn {
					user = "user_browser_unsigned"
					if _, err := f.provider.CreateMembership(t.Context(), user, f.provider.organization.ID, "member"); err != nil {
						t.Fatal(err)
					}
				}
				f.provider.users[user] = auth.HostedUser{ID: user, Email: "viewer@example.test", Name: "Provider Member"}
				if test.missingEmail || test.hidden {
					if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
						member, err := w.AccessMember(t.Context(), user)
						if err != nil {
							return err
						}
						if test.missingEmail {
							member.Email = ""
						}
						if test.hidden {
							member.Active = false
						}
						return w.UpdateAccessMember(t.Context(), member)
					}); err != nil {
						t.Fatal(err)
					}
				}
				var response hostedMembersResponse
				decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &response)
				var found bool
				for _, member := range response.Members {
					if member.UserID != user {
						continue
					}
					found = true
					if member.Email != "viewer@example.test" || member.NeverSignedIn != test.neverSignedIn {
						t.Fatalf("member identity = %#v", member)
					}
					if (test.missingEmail || test.hidden || test.neverSignedIn) && member.Name != "Provider Member" {
						t.Fatalf("provider name = %q", member.Name)
					}
				}
				if found == test.hidden {
					t.Fatalf("member found = %v, hidden = %v", found, test.hidden)
				}
				if test.neverSignedIn {
					var changed hostedMemberView
					decodeJSON(t, f.api(t, "owner", http.MethodPut, base+"membership_"+user+"/role", map[string]any{"role": "viewer"}, http.StatusOK), &changed)
					if changed.Email != "viewer@example.test" || changed.Name != "Provider Member" || !changed.NeverSignedIn {
						t.Fatalf("changed member identity = %#v", changed)
					}
					f.api(t, "owner", http.MethodDelete, base+"membership_"+user, nil, http.StatusNoContent)
					decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &response)
					for _, member := range response.Members {
						if member.UserID == user {
							t.Fatalf("unsigned member remains after removal: %#v", member)
						}
					}
				}
			})
		}
	})
	t.Run("owner reads the organization", func(t *testing.T) {
		var members hostedMembersResponse
		decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
		byUser := map[string]hostedMemberView{}
		for _, member := range members.Members {
			byUser[member.UserID] = member
		}
		owner, ok := byUser["user_browser_owner"]
		if !ok || owner.Role != "owner" || owner.Email != "owner@example.test" || len(owner.Grants) != 0 {
			t.Fatalf("owner membership = %#v", owner)
		}
		viewer, ok := byUser["user_browser_viewer"]
		if !ok || viewer.Role != "viewer" || len(viewer.Grants) != 1 || viewer.Grants[0].Write {
			t.Fatalf("viewer membership = %#v", viewer)
		}
	})
	t.Run("grant round trip", func(t *testing.T) {
		var member hostedMemberView
		decodeJSON(t, f.api(t, "owner", http.MethodPut, base+"membership_user_browser_viewer/grants", map[string]any{
			"idempotency_key": "grant-write", "project_id": f.project, "write": true, "runner": true,
		}, http.StatusOK), &member)
		if len(member.Grants) != 1 || !member.Grants[0].Write || !member.Grants[0].Runner {
			t.Fatalf("granted member = %#v", member)
		}
		decodeJSON(t, f.api(t, "owner", http.MethodPut, base+"membership_user_browser_viewer/grants", map[string]any{
			"idempotency_key": "grant-revoke", "project_id": f.project, "revoke": true,
		}, http.StatusOK), &member)
		if len(member.Grants) != 0 {
			t.Fatalf("revoked member = %#v", member)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		for _, test := range []struct {
			name, account, method, path string
			payload                     any
			status                      int
			message                     string
		}{
			{name: "viewer cannot change a role", account: "viewer", method: http.MethodPut, path: "membership_user_browser_owner/role", payload: map[string]any{"role": "member"}, status: http.StatusForbidden},
			{name: "unknown member", account: "owner", method: http.MethodPut, path: "membership_unknown/role", payload: map[string]any{"role": "member"}, status: http.StatusForbidden},
			{name: "invalid role", account: "owner", method: http.MethodPut, path: "membership_user_browser_viewer/role", payload: map[string]any{"role": "superuser"}, status: http.StatusForbidden},
			{name: "last owner keeps the organization", account: "owner", method: http.MethodDelete, path: "membership_user_browser_owner", status: http.StatusForbidden, message: "This member could not be removed; the organization must retain an owner"},
			{name: "unknown member grant", account: "owner", method: http.MethodPut, path: "membership_unknown/grants", payload: map[string]any{"project_id": "prj_x"}, status: http.StatusNotFound},
			{name: "viewer cannot grant", account: "viewer", method: http.MethodPut, path: "membership_user_browser_viewer/grants", payload: map[string]any{"project_id": "prj_x"}, status: http.StatusForbidden},
		} {
			t.Run(test.name, func(t *testing.T) {
				response := f.api(t, test.account, test.method, base+test.path, test.payload, test.status)
				var failure hubapi.APIErrorResponse
				decodeJSON(t, response, &failure)
				if failure.Code == "" || failure.Message == "" {
					t.Fatalf("error shape = %#v", failure)
				}
				if test.message != "" && failure.Message != test.message {
					t.Fatalf("error message = %q, want %q", failure.Message, test.message)
				}
			})
		}
	})
	t.Run("role change and removal", func(t *testing.T) {
		var member hostedMemberView
		decodeJSON(t, f.api(t, "owner", http.MethodPut, base+"membership_user_browser_viewer/role", map[string]any{"role": "member"}, http.StatusOK), &member)
		if member.Role != "member" {
			t.Fatalf("member = %#v", member)
		}
		f.api(t, "owner", http.MethodDelete, base+"membership_user_browser_viewer", nil, http.StatusNoContent)
		var members hostedMembersResponse
		decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
		for _, member := range members.Members {
			if member.UserID == "user_browser_viewer" {
				t.Fatalf("removed member is still listed: %#v", member)
			}
		}
	})
}

func TestListHostedMembersIsOrdered(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	for attempt := range 16 {
		var members hostedMembersResponse
		decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/members", nil, http.StatusOK), &members)
		if len(members.Roles) != 5 {
			t.Fatalf("roles = %#v", members.Roles)
		}
		for _, role := range members.Roles {
			if !auth.ValidOrganizationRole(role.Slug) || role.Name == "" || role.Description == "" {
				t.Fatalf("invalid role catalog entry: %#v", role)
			}
		}
		if len(members.Members) != 2 {
			t.Fatalf("members = %#v", members.Members)
		}
		if members.Members[0].Role != "owner" || members.Members[1].Role != "viewer" {
			t.Fatalf("attempt %d order = %s, %s", attempt, members.Members[0].Role, members.Members[1].Role)
		}
	}
}

func TestHostedProjectRank(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name, account, role string
		hidden, readOnly    bool
		change              func(*projectRankChange)
		status              int
	}{
		{name: "owner reorders", account: "owner", status: http.StatusOK},
		{name: "admin reorders", account: "viewer", role: "admin", status: http.StatusOK},
		{name: "owner ranks ungranted projects", account: "owner", hidden: true, status: http.StatusOK},
		{name: "member reads filtered order", account: "viewer", role: "member", hidden: true, readOnly: true},
		{name: "viewer reads filtered order", account: "viewer", hidden: true, readOnly: true},
		{name: "viewer cannot reorder", account: "viewer", status: http.StatusForbidden},
		{name: "member cannot reorder", account: "viewer", role: "member", status: http.StatusForbidden},
		{name: "stale revision", account: "owner", hidden: true, change: func(c *projectRankChange) { c.ExpectedRevision-- }, status: http.StatusConflict},
		{name: "duplicate project", account: "owner", change: func(c *projectRankChange) { c.ProjectIDs[1] = c.ProjectIDs[0] }, status: http.StatusUnprocessableEntity},
		{name: "unknown project", account: "owner", change: func(c *projectRankChange) { c.ProjectIDs[0] = "prj_unknown" }, status: http.StatusUnprocessableEntity},
		{name: "unreadable project", account: "owner", hidden: true, change: func(c *projectRankChange) { c.ProjectIDs[0] = "prj_rank_hidden_a" }, status: http.StatusUnprocessableEntity},
		{name: "omitted visible project", account: "owner", hidden: true, change: func(c *projectRankChange) { c.ProjectIDs = c.ProjectIDs[:1] }, status: http.StatusUnprocessableEntity},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newBrowserHostedFixture(t, true)
			if scenario.hidden {
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					template, err := w.ProjectRecord(t.Context(), tracker.ProjectID(f.project))
					if err != nil {
						return err
					}
					for i, id := range []tracker.ProjectID{"prj_rank_hidden_a", "prj_rank_hidden_b"} {
						if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.organization, ID: id, Name: "Hidden project " + string(id), Profile: template.Core.Profile, SchedulingRank: int64(i*2 + 1)}, States: template.States}); err != nil {
							return err
						}
						for _, user := range []string{"user_browser_owner", "user_browser_viewer"} {
							member, err := w.AccessMember(t.Context(), user)
							if err != nil {
								return err
							}
							if err := w.DeleteAccessProjectGrant(t.Context(), user, id); err != nil {
								return err
							}
							if err := w.DeleteAccessTokenGrant(t.Context(), member.PrincipalID, id); err != nil {
								return err
							}
						}
					}
					for i, id := range []tracker.ProjectID{tracker.ProjectID(f.project), tracker.ProjectID(f.privateProject)} {
						project, err := w.Project(t.Context(), id)
						if err != nil {
							return err
						}
						project.SchedulingRank = int64(i * 2)
						if _, err := w.UpdateProject(t.Context(), project); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			readRank := func() (organizationProjectRank, error) {
				rank := organizationProjectRank{ProjectIDs: []tracker.ProjectID{}}
				err := f.repository.ReadTenant(t.Context(), f.organization, corestore.Serving, func(r tenantstore.Reader) error {
					owner, ok := r.(projectstore.OrganizationReader)
					if !ok {
						t.Fatal("reader does not implement OrganizationReader")
					}
					var err error
					rank.Revision, err = owner.OrganizationSchedulingRevision(t.Context())
					if err != nil {
						return err
					}
					projects, err := owner.OrganizationRankProjects(t.Context(), 5)
					if err != nil {
						return err
					}
					if len(projects) > 4 {
						return corestore.ErrInvalidPage
					}
					for _, project := range projects {
						rank.ProjectIDs = append(rank.ProjectIDs, project.ID)
					}
					return nil
				})
				return rank, err
			}
			if scenario.role == "admin" {
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_viewer/grants", map[string]any{"project_id": f.privateProject, "write": true}, http.StatusOK)
			}
			if scenario.role != "" {
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_"+scenario.account+"/role", map[string]any{"role": scenario.role}, http.StatusOK)
			}
			path := browserHostedOrganizationBase + "/project-rank"
			before, err := readRank()
			if err != nil {
				t.Fatal(err)
			}
			var visible organizationProjectRank
			decodeJSON(t, f.api(t, scenario.account, http.MethodGet, path, nil, http.StatusOK), &visible)
			wantVisible := []tracker.ProjectID{tracker.ProjectID(f.project)}
			if scenario.account == "owner" || scenario.role == "admin" {
				wantVisible = slices.Clone(before.ProjectIDs)
			}
			if !slices.Equal(visible.ProjectIDs, wantVisible) || visible.Revision != before.Revision {
				t.Fatalf("read leaked or misordered projects: %#v, want %v", visible, wantVisible)
			}
			if scenario.readOnly {
				return
			}
			ids := slices.Clone(visible.ProjectIDs)
			slices.Reverse(ids)
			change := projectRankChange{ExpectedRevision: before.Revision, ProjectIDs: slices.Clone(ids)}
			if scenario.change != nil {
				scenario.change(&change)
			}
			response := f.api(t, scenario.account, http.MethodPut, path, change, scenario.status)
			if scenario.status == http.StatusOK {
				var saved organizationProjectRank
				decodeJSON(t, response, &saved)
				if !slices.Equal(saved.ProjectIDs, ids) || saved.Revision != before.Revision+1 {
					t.Fatalf("save leaked or misordered projects: %#v", saved)
				}
			}
			after, err := readRank()
			if err != nil {
				t.Fatal(err)
			}
			expected, revision := before.ProjectIDs, before.Revision
			if scenario.status == http.StatusOK {
				expected, revision = ids, revision+1
			}
			if !slices.Equal(after.ProjectIDs, expected) || after.Revision != revision {
				t.Fatalf("rank changed incorrectly: %#v, want %v revision %d", after, expected, revision)
			}
		})
	}
}

func TestHostedRunnerRoutingAuthority(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, role                                                 string
		allGrants, shared, unassigned, addProject, running, revoke bool
		organizationScope, widenScope, narrowScope, runningGranted bool
		editable                                                   bool
	}{
		{name: "owner", role: "owner", shared: true, editable: true},
		{name: "admin", role: "admin", shared: true, editable: true},
		{name: "member all grants", role: "member", allGrants: true, shared: true, editable: true},
		{name: "member unrelated project without grant", role: "member", editable: true},
		{name: "member missing served project grant", role: "member", shared: true},
		{name: "viewer", role: "viewer"},
		{name: "member missing grant for running work", role: "member", running: true},
		{name: "member grant revoked after fleet read", role: "member", editable: true, revoke: true},
		{name: "member unassigned runner", role: "member", unassigned: true},
		{name: "owner unassigned runner", role: "owner", unassigned: true, editable: true},
		{name: "member cannot add ungranted project", role: "member", addProject: true, editable: true},
		{name: "member organization scope all grants", role: "member", organizationScope: true, allGrants: true, editable: true},
		{name: "member organization scope missing grant", role: "member", organizationScope: true},
		{name: "member organization scope with work on granted project", role: "member", organizationScope: true, running: true, runningGranted: true},
		{name: "member cannot widen to organization scope", role: "member", widenScope: true, editable: true},
		{name: "member can widen to organization scope with all grants", role: "member", widenScope: true, allGrants: true, editable: true},
		{name: "member can narrow organization scope with all grants", role: "member", organizationScope: true, narrowScope: true, allGrants: true, editable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newBrowserHostedFixtureServing(t, true, "org_browser_preview")
			account := "viewer"
			if test.role == "owner" {
				account = "owner"
			} else if test.role != "viewer" {
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_viewer/role", map[string]any{"role": test.role}, http.StatusOK)
			}
			for _, project := range []string{f.project, f.privateProject} {
				if project == f.privateProject && !test.allGrants || test.role == "admin" {
					continue
				}
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_viewer/grants", map[string]any{
					"project_id": project, "write": true, "runner": true, "idempotency_key": "routing-grant-" + project,
				}, http.StatusOK)
			}
			binding := runnerauth.NewBinding()
			projects := []tracker.ProjectID{tracker.ProjectID(f.project)}
			if test.shared {
				projects = append(projects, tracker.ProjectID(f.privateProject))
			}
			var enrollment runnerauth.Enrollment
			if test.addProject || test.widenScope || test.narrowScope {
				token, err := apikey.GenerateToken()
				if err != nil {
					t.Fatal(err)
				}
				now := f.clock()
				enrollment = runnerauth.Enrollment{ID: hubapi.NewID("enrollment"), Token: token, ExpiresAt: now.Add(time.Minute)}
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					member, err := w.AccessMember(t.Context(), "user_browser_viewer")
					if err != nil {
						return err
					}
					return w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: f.organization, ID: enrollment.ID, RunnerID: binding.RunnerID, MachineID: binding.MachineID, TokenHash: apikey.HashToken(token), Scope: "projects", Operations: []string{runnerauth.Read}, ProjectIDs: slices.Clone(projects), CreatedAt: now, ExpiresAt: enrollment.ExpiresAt, CreatedBy: member.PrincipalID})
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				decodeJSON(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/runner-enrollments", runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: projects, Operations: []string{runnerauth.Read}, TTLSeconds: 60}, http.StatusCreated), &enrollment)
			}
			credential, err := apikey.GenerateToken()
			if err != nil {
				t.Fatal(err)
			}
			redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "routing-host", DisplayName: "Scoped runner", Capacity: 2, Version: "test"}
			requireStatus(t, bearerRequest(t, f.service.Handler(), http.MethodPost, browserHostedOrganizationBase+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
			var fleet hostedFleetResponse
			decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
			change := runnerauth.RoutingChange{ExpectedRevision: fleet.Runners[0].Revision, Routing: *fleet.Runners[0].Routing}
			change.State = "draining"
			change.Tags = []string{"build", "mac"}
			if test.unassigned {
				change.ProjectIDs = []tracker.ProjectID{}
			}
			if test.organizationScope {
				change.Scope = "organization"
				change.ProjectIDs = []tracker.ProjectID{}
			}
			slices.Sort(change.ProjectIDs)
			var stored runnerauth.Runner
			decodeJSON(t, f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/runners/"+binding.RunnerID+"/routing", change, http.StatusOK), &stored)
			if test.running {
				var issue tracker.NativeIssue
				runningProject := f.privateProject
				if test.runningGranted {
					runningProject = f.project
				}
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					record, err := w.ProjectRecord(t.Context(), tracker.ProjectID(runningProject))
					if err != nil {
						return err
					}
					record.Settings.DuplicateChallenge = false
					_, err = w.UpdateProjectRecord(t.Context(), record)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				decodeJSON(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/projects/"+runningProject+"/work-items", tracker.CreateIssue{Body: "## Acceptance criteria\n- Draining runner lease visibility enforces project authorization boundaries.\n\n## Must not break\n- Existing organization member scope grants remain isolated.\n\n## How we know it worked\n- Routing API returns authorized active leases without exposing ungranted projects.", Mutation: tracker.Mutation{IdempotencyKey: "private-running"}, Title: "Running work", State: "Todo"}, http.StatusOK), &issue)
				if err := f.repository.WriteTenant(t.Context(), f.organization, corestore.Serving, func(w tenantstore.Writer) error {
					item, err := w.WorkItem(t.Context(), tracker.ProjectID(runningProject), issue.WorkItemID)
					if err != nil {
						return err
					}
					lease, err := w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(binding.MachineID), SessionID: "routing-session", LeaseID: "routing-lease", RunnerID: binding.RunnerID, TTL: time.Hour})
					if err != nil {
						return err
					}
					if lease.ProjectID == nil || *lease.ProjectID != tracker.ProjectID(runningProject) || lease.RunnerID == nil || *lease.RunnerID != binding.RunnerID {
						t.Fatalf("routing lease lost project or runner: %#v", lease)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			decodeJSON(t, f.api(t, account, http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
			view := fleet.Runners[0]
			visibleProjects := change.ProjectIDs
			if (test.role == "member" || test.role == "viewer") && !test.allGrants {
				visibleProjects = slices.DeleteFunc(slices.Clone(change.ProjectIDs), func(project tracker.ProjectID) bool { return project == tracker.ProjectID(f.privateProject) })
			}
			if view.Editable != test.editable || view.Routing == nil || view.Routing.State != "draining" || !slices.Equal(view.Routing.Tags, []string{"build", "mac"}) || !slices.Equal(view.Routing.ProjectIDs, visibleProjects) {
				t.Fatalf("fleet runner = %#v, routing = %#v, want editable %v", view, view.Routing, test.editable)
			}
			if !test.editable && (!strings.Contains(view.EditRefusalReason, "owner or admin") || !test.unassigned && !strings.Contains(view.EditRefusalReason, "manage_runner")) {
				t.Fatalf("missing authority explanation: %q", view.EditRefusalReason)
			}
			if (test.role == "member" || test.role == "viewer") && !test.allGrants && strings.Contains(view.EditRefusalReason, f.privateProject) {
				t.Fatalf("refusal reveals a project the caller cannot see: %q", view.EditRefusalReason)
			}
			if test.role == "member" && !test.allGrants && !test.shared && !test.unassigned && fleet.Editable {
				t.Fatal("partial member unexpectedly gained organization-wide authority")
			}
			change = runnerauth.RoutingChange{ExpectedRevision: view.Revision, Routing: *view.Routing}
			change.State = "active"
			change.CapacityLimit = 1
			status := http.StatusOK
			if !test.editable {
				status = http.StatusNotFound
			}
			if test.revoke {
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_viewer/grants", map[string]any{"project_id": f.project, "revoke": true, "idempotency_key": "routing-revoke"}, http.StatusOK)
				status = http.StatusNotFound
			}
			if test.addProject {
				change.ProjectIDs = append(change.ProjectIDs, tracker.ProjectID(f.privateProject))
				status = http.StatusNotFound
			}
			if test.widenScope {
				change.Scope = "organization"
				change.ProjectIDs = []tracker.ProjectID{}
				if !test.allGrants {
					status = http.StatusForbidden
				}
			}
			if test.narrowScope {
				change.Scope = "projects"
				change.ProjectIDs = []tracker.ProjectID{tracker.ProjectID(f.project)}
			}
			f.api(t, account, http.MethodPut, browserHostedOrganizationBase+"/runners/"+binding.RunnerID+"/routing", change, status)
			decodeJSON(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
			wantState, wantCapacity := "draining", 2
			if status == http.StatusOK {
				wantState, wantCapacity = "active", 1
			}
			if fleet.Runners[0].Routing.State != wantState || fleet.Runners[0].Routing.CapacityLimit != wantCapacity {
				t.Fatalf("stored routing after mutation = %#v", fleet.Runners[0].Routing)
			}
			if status == http.StatusOK && (fleet.Runners[0].Routing.Scope != change.Scope || !slices.Equal(fleet.Runners[0].Routing.ProjectIDs, change.ProjectIDs)) {
				t.Fatalf("stored scope after mutation = %#v", fleet.Runners[0].Routing)
			}
		})
	}
}
