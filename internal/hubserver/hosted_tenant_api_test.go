package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (f *browserHostedFixture) rawAPI(t *testing.T, account, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, f.server.URL+path, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func TestHostedInvitationExpiryIndependentOfSeat(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			f := newBrowserHostedFixtureServing(t, true, "org_browser_preview", false)
			service, provider := f.service, f.provider
			var created []hostedInvitationView
			for _, email := range []string{"older@example.test", "newest@example.test"} {
				var view hostedInvitationView
				browserHostedDecode(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/members/invitations", map[string]any{
					"email": email, "role": "member", "idempotency_key": email,
				}, http.StatusCreated), &view)
				issued, err := provider.Invitation(t.Context(), view.ID)
				if err != nil || view.ExpiresAt != hubapi.FormatHubTime(issued.ExpiresAt) {
					t.Fatalf("response expiry = %q, provider expiry = %v: %v", view.ExpiresAt, issued.ExpiresAt, err)
				}
				var stored accessstore.Invitation
				err = service.AccessRead(t.Context(), service.accessOrganization(), func(r tenantstore.Reader) error {
					var err error
					stored, err = r.AccessInvitation(t.Context(), view.ID)
					return err
				})
				storedExpiry := hubapi.FormatHubTime(stored.ExpiresAt.Truncate(time.Microsecond))
				expectedExpiry := hubapi.FormatHubTime(issued.ExpiresAt.Truncate(time.Microsecond))
				if err != nil || storedExpiry != expectedExpiry {
					t.Fatalf("stored expiry = %q, expected expiry = %q (response = %q): %v", storedExpiry, expectedExpiry, view.ExpiresAt, err)
				}
				if legacy {
					expires := time.Date(9999, time.December, 31, 23, 59, 59, 999999000, time.UTC)
					result, err := hostedPostgresAdmin(t, service).ExecContext(t.Context(), "UPDATE hosted_invitations SET expires_at=$3 WHERE organization_id=$1 AND id=$2 AND expires_at=$4", service.accessOrganization(), view.ID, expires, stored.ExpiresAt)
					if err != nil {
						t.Fatal(err)
					}
					if rows, err := result.RowsAffected(); err != nil || rows != 1 {
						t.Fatalf("historical invitation expiry rows=%d: %v", rows, err)
					}
					if err := service.AccessRead(t.Context(), service.accessOrganization(), func(r tenantstore.Reader) error {
						row, err := r.AccessInvitation(t.Context(), view.ID)
						if err != nil {
							return err
						}
						if !row.ExpiresAt.Equal(expires) {
							return errors.New("historical invitation expiry not preserved")
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					view.ExpiresAt = hubapi.FormatHubTime(expires)
				}
				created = append(created, view)
			}
			for _, releaseSeat := range []bool{false, true} {
				if releaseSeat {
					if err := service.accessWrite(t.Context(), service.accessOrganization(), func(w tenantstore.Writer) error {
						for _, invitation := range created {
							if err := w.DeleteAccessMemberReservation(t.Context(), invitation.Email); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				listed, err := service.hostedPendingInvitations(t.Context())
				if err != nil || len(listed) != len(created) {
					t.Fatalf("listed invitations = %#v: %v", listed, err)
				}
				for index, view := range listed {
					if !reflect.DeepEqual(view, created[len(created)-1-index]) {
						t.Fatalf("listed invitation = %#v, created = %#v", view, created[len(created)-1-index])
					}
				}
			}
		})
	}
}

func TestHostedProjectsAPI(t *testing.T) {
	t.Parallel()
	f, guard := newWriterGuardHostedFixture(t, true)
	installWriterReadGuard(t, f.service, guard)
	for _, test := range []struct {
		account  string
		projects []string
		write    bool
	}{
		{account: "owner", projects: []string{f.project, f.privateProject}, write: true},
		{account: "viewer", projects: []string{f.project}},
		{account: "support-viewer", projects: []string{f.project}},
	} {
		t.Run(test.account, func(t *testing.T) {
			var projects []hostedProjectView
			browserHostedDecode(t, f.api(t, test.account, http.MethodGet, browserHostedOrganizationBase+"/projects", nil, http.StatusOK), &projects)
			ids := []string{}
			for _, project := range projects {
				ids = append(ids, project.ID)
				if project.CanWrite != test.write || project.Onboarding.Steps == nil || len(project.States) == 0 {
					t.Fatalf("project = %#v", project)
				}
			}
			slices.Sort(ids)
			want := slices.Clone(test.projects)
			slices.Sort(want)
			if !slices.Equal(ids, want) {
				t.Fatalf("projects = %v, want %v", ids, want)
			}
		})
	}
	request := map[string]any{"name": "Client project", "grant_access": true, "idempotency_key": "client-project"}
	var created tracker.NativeProject
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/projects", request, http.StatusCreated), &created)
	if !strings.HasPrefix(string(created.ID), "prj_") || created.Name != "Client project" || created.OrganizationID != "org_browser_preview" {
		t.Fatalf("created project = %#v", created)
	}
	var again tracker.NativeProject
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/projects", request, http.StatusCreated), &again)
	if again.ID != created.ID {
		t.Fatalf("retry created %s, first %s", again.ID, created.ID)
	}
	var projects []hostedProjectView
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/projects", nil, http.StatusOK), &projects)
	if !slices.ContainsFunc(projects, func(project hostedProjectView) bool { return project.ID == string(created.ID) && project.CanWrite }) {
		t.Fatalf("creator has no write grant on %s: %#v", created.ID, projects)
	}
	var manageRunner bool
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), created.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		grant, err := r.AccessProjectGrant(t.Context(), "user_browser_owner", created.ID, accessstore.NoRoleCeiling)
		manageRunner = grant.ManageRunner
		return err
	}); err != nil || !manageRunner {
		t.Fatalf("owner-created project runner management = %v, %v; want granted", manageRunner, err)
	}
	browserHostedDecode(t, f.api(t, "viewer", http.MethodGet, browserHostedOrganizationBase+"/projects", nil, http.StatusOK), &projects)
	if slices.ContainsFunc(projects, func(project hostedProjectView) bool { return project.ID == string(created.ID) }) {
		t.Fatal("a new project was shared with a member who was not granted it")
	}
	f.service.tokenUseWork.Wait()
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if len(guard.violations) > 0 {
		t.Fatalf("hosted GET writer reads: %v", guard.violations)
	}

}

type failingInviteProvider struct {
	*browserHostedProvider
}

func (failingInviteProvider) Invite(context.Context, string, string, string, string) (auth.Invitation, error) {
	return auth.Invitation{}, errors.New("provider unavailable")
}

func (f *browserHostedFixture) invitationSeats(t *testing.T, email string) int {
	t.Helper()
	seats := 0
	err := f.service.AccessRead(t.Context(), f.service.accessOrganization(), func(r tenantstore.Reader) error {
		reservation, err := r.AccessMemberReservation(t.Context(), email)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if reservation.Email != email {
			return errors.New("reservation email changed")
		}
		seats = 1
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return seats
}

func (f *browserHostedFixture) providerInvitations() int {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	return len(f.provider.invitations)
}

func TestHostedInvitationIdempotency(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	path := browserHostedOrganizationBase + "/members/invitations"
	var first hostedInvitationView
	browserHostedDecode(t, f.api(t, "owner", http.MethodPost, path, map[string]any{"email": "retry@example.test", "role": "member", "idempotency_key": "retry"}, http.StatusCreated), &first)
	for _, test := range []struct {
		name        string
		account     string
		body        map[string]any
		status      int
		sameID      bool
		invitations int
	}{
		{name: "retry replays the first invitation", account: "owner", body: map[string]any{"email": "retry@example.test", "role": "member", "idempotency_key": "retry"}, status: http.StatusCreated, sameID: true, invitations: 1},
		{name: "retry with different case replays", account: "owner", body: map[string]any{"email": " Retry@Example.test", "role": "member", "idempotency_key": "retry"}, status: http.StatusCreated, sameID: true, invitations: 1},
		{name: "same key for another address conflicts", account: "owner", body: map[string]any{"email": "other@example.test", "role": "member", "idempotency_key": "retry"}, status: http.StatusConflict, invitations: 1},
		{name: "same key for another role conflicts", account: "owner", body: map[string]any{"email": "retry@example.test", "role": "viewer", "idempotency_key": "retry"}, status: http.StatusConflict, invitations: 1},
		{name: "a new key is a new invitation", account: "owner", body: map[string]any{"email": "second@example.test", "role": "member", "idempotency_key": "second"}, status: http.StatusCreated, invitations: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := f.api(t, test.account, http.MethodPost, path, test.body, test.status)
			if test.status == http.StatusCreated {
				var view hostedInvitationView
				browserHostedDecode(t, response, &view)
				if (view.ID == first.ID) != test.sameID {
					t.Fatalf("invitation %s, first %s, want same = %t", view.ID, first.ID, test.sameID)
				}
			}
			if got := f.providerInvitations(); got != test.invitations {
				t.Fatalf("provider invitations = %d, want %d", got, test.invitations)
			}
		})
	}
	t.Run("provider sends before its response is lost", func(t *testing.T) {
		f.service.config.Hosted.Provider = sendAndLoseInviteProvider{f.provider}
		input := map[string]any{"email": "lost@example.test", "role": "member", "idempotency_key": "lost"}
		failure := f.api(t, "owner", http.MethodPost, path, input, http.StatusServiceUnavailable)
		if strings.Contains(failure.Body.String(), "credential-invitation-support-billing-sensitive-sentinel") {
			t.Fatal("provider secret in error")
		}
		f.service.config.Hosted.Provider = f.provider
		f.api(t, "owner", http.MethodPost, path, input, http.StatusConflict)
		if count := f.providerInvitations(); count != 3 {
			t.Fatalf("duplicate invitation after lost response: %d", count)
		}
	})
	t.Run("hosted audit consumes content-free context", func(t *testing.T) {
		session, err := f.service.hostedSessions.Authenticate(t.Context(), f.cookies["owner"].Value)
		if err != nil {
			t.Fatal(err)
		}
		m := mutation.Metadata{PrincipalID: "untrusted-actor", OrganizationID: "untrusted-org", ProjectID: f.project, ResourceID: first.ID, Action: "invite_member", Source: "mcp", Confirmation: "approved", CorrelationID: "audit-correlation"}
		m, err = m.Bind("secret-business-key", map[string]string{"body": "credential-invitation-support-billing-sensitive-sentinel"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.hostedAudit(mutation.WithContext(t.Context(), m), session.Identity, "succeeded", "invite_member", f.project, http.StatusCreated); err != nil {
			t.Fatal(err)
		}
		var auditID int64
		if err := hostedPostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT id FROM hosted_audit WHERE organization_id=$1 AND event='succeeded' AND route='invite_member' ORDER BY id DESC LIMIT 1", f.service.accessOrganization()).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		var audit accessstore.Audit
		if err := f.service.AccessRead(t.Context(), f.service.accessOrganization(), func(r tenantstore.Reader) error {
			var err error
			audit, err = r.AccessAudit(t.Context(), auditID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if audit.Mutation == nil || audit.Mutation.Validate(string(f.service.accessOrganization())) != nil {
			t.Fatalf("audit mutation reference=%+v", audit.Mutation)
		}
		raw, err := f.service.RunDetailStore().ReadDetail(t.Context(), string(f.service.accessOrganization()), *audit.Mutation)
		if err != nil {
			t.Fatal(err)
		}
		summary := string(raw)
		for _, secret := range []string{"untrusted-actor", "untrusted-org", "secret-business-key", "credential-invitation-support-billing-sensitive-sentinel"} {
			if strings.Contains(summary, secret) {
				t.Fatalf("audit leaked %s", secret)
			}
		}
		var got struct {
			mutation.Metadata
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal([]byte(summary), &got); err != nil {
			t.Fatal(err)
		}
		if got.PrincipalID != session.Identity.Subject || got.OrganizationID != f.service.config.Hosted.OrganizationID || got.CorrelationID != "audit-correlation" || got.Confirmation != "approved" || got.Source != "mcp" {
			t.Fatalf("audit context=%+v; expected actor=%q organization=%q", got, session.Identity.Subject, f.service.config.Hosted.OrganizationID)
		}
	})

}

func TestHostedInvitationFailureKeepsHeldSeat(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		pending bool
		seats   int
	}{
		{name: "a new address keeps its seat while the provider outcome is uncertain", seats: 1},
		{name: "a pending address keeps its seat", pending: true, seats: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newBrowserHostedFixture(t, true)
			path := browserHostedOrganizationBase + "/members/invitations"
			if test.pending {
				f.api(t, "owner", http.MethodPost, path, map[string]any{"email": "seat@example.test", "role": "member", "idempotency_key": "first"}, http.StatusCreated)
			}
			f.service.config.Hosted.Provider = failingInviteProvider{f.provider}
			f.api(t, "owner", http.MethodPost, path, map[string]any{"email": "seat@example.test", "role": "member", "idempotency_key": "failed"}, http.StatusServiceUnavailable)
			f.api(t, "owner", http.MethodPost, path, map[string]any{"email": "seat@example.test", "role": "member", "idempotency_key": "failed"}, http.StatusConflict)
			var pending eventstore.Receipt
			err := f.service.AccessRead(t.Context(), f.service.accessOrganization(), func(r tenantstore.Reader) error {
				owner, err := r.AccessMember(t.Context(), "user_browser_owner")
				if err != nil {
					return err
				}
				pending, err = r.Receipt(t.Context(), owner.PrincipalID, "POST "+path, "failed")
				return err
			})
			if err != nil || !pending.ResponseClaimed || !pending.ResponsePending {
				t.Fatalf("uncertain invitation receipt=%+v %v", pending, err)
			}
			if _, err := eventstore.NewContent(f.service.RunDetailStore()).Receipt(t.Context(), pending); !errors.Is(err, mutation.ErrUncertain) {
				t.Fatalf("uncertain invitation response=%v", err)
			}
			if got := f.invitationSeats(t, "seat@example.test"); got != test.seats {
				t.Fatalf("seats = %d, want %d", got, test.seats)
			}
			form := f.form(t, "owner", "/organization/invite", url.Values{"email": {"seat@example.test"}, "role": {"member"}})
			browserHostedStatus(t, form, http.StatusServiceUnavailable)
			if got := f.invitationSeats(t, "seat@example.test"); got != test.seats {
				t.Fatalf("form failure left %d seats, want %d", got, test.seats)
			}
		})
	}
}

func TestScopeHostUsage(t *testing.T) {
	t.Parallel()
	lease := hostedFleetLease{LeaseID: "lease"}
	for _, test := range []struct {
		name    string
		runners []hostedFleetRunner
		want    []int
	}{
		{name: "no visible work", runners: []hostedFleetRunner{{HostUsed: 3, MachineID: "m1"}}, want: []int{0}},
		{name: "visible work on one runner", runners: []hostedFleetRunner{{HostUsed: 3, MachineID: "m1", Leases: []hostedFleetLease{lease}}}, want: []int{1}},
		{name: "runners sharing a host add up", runners: []hostedFleetRunner{
			{HostUsed: 4, MachineID: "m1", Leases: []hostedFleetLease{lease}},
			{HostUsed: 4, MachineID: "m1", Leases: []hostedFleetLease{lease, lease}},
			{HostUsed: 2, MachineID: "m2"},
		}, want: []int{3, 3, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			scopeHostUsage(test.runners)
			for index, runner := range test.runners {
				if runner.HostUsed != test.want[index] {
					t.Fatalf("runner %d host used = %d, want %d", index, runner.HostUsed, test.want[index])
				}
			}
		})
	}
}

func TestScopeProviderUsage(t *testing.T) {
	t.Parallel()
	codex := providercapacity.Report{Provider: "codex", AccountAlias: "team", SharedAccountAlias: "team", MaxConcurrent: 2, Availability: "available"}
	other := providercapacity.Report{Provider: "codex", AccountAlias: "solo", SharedAccountAlias: "solo", MaxConcurrent: 2}
	claude := providercapacity.Report{Provider: "claude", MaxConcurrent: 1}
	local := codex
	local.SharedAccountAlias = ""
	full := "Shared provider concurrency is fully reserved; wait for lease release or expiry"
	available := "Declared provider concurrency is available"
	for _, test := range []struct {
		name         string
		state        string
		local        bool
		reservations []scopedProviderAccount
		used         int
		reason       string
	}{
		{name: "local usage excludes same alias on another runner", local: true, state: "available", reservations: []scopedProviderAccount{{RunnerID: "other", Report: local}}, used: 0, reason: available},
		{name: "local usage includes own runner", local: true, state: "available", reservations: []scopedProviderAccount{{RunnerID: "runner", Report: local}}, used: 1, reason: available},
		{name: "no visible reservations", state: "available", used: 0, reason: available},
		{name: "one visible reservation", state: "available", reservations: []scopedProviderAccount{{RunnerID: "other", Report: codex}}, used: 1, reason: available},
		{name: "other accounts and providers do not count", state: "available", reservations: []scopedProviderAccount{{RunnerID: "runner", Report: other}, {RunnerID: "runner", Report: claude}}, used: 0, reason: available},
		{name: "visible reservations fill the account", state: "available", reservations: []scopedProviderAccount{{RunnerID: "other", Report: codex}, {RunnerID: "runner", Report: codex}}, used: 2, reason: full},
		{name: "an exhausted account uses its declared concurrency", state: "exhausted", reservations: []scopedProviderAccount{{RunnerID: "other", Report: codex}}, used: 1, reason: available},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			report := codex
			if test.local {
				report.SharedAccountAlias = ""
			}
			runners := []hostedFleetRunner{{ID: "runner", ProviderCapacity: []providercapacity.View{{Report: report, Used: 2, State: test.state, Reason: test.state}}}}
			if test.state != "exhausted" {
				runners[0].ProviderCapacity[0].Reason = full
			}
			scopeProviderUsage(runners, test.reservations)
			view := runners[0].ProviderCapacity[0]
			if view.Used != test.used || view.Reason != test.reason {
				t.Fatalf("view = used %d reason %q, want %d %q", view.Used, view.Reason, test.used, test.reason)
			}
		})
	}
}

func TestHostedInvitationKeyClaim(t *testing.T) {
	t.Parallel()
	path := browserHostedOrganizationBase + "/members/invitations"
	body := map[string]any{"email": "claim@example.test", "role": "member", "idempotency_key": "claim"}
	for _, test := range []struct {
		name        string
		prepare     func(t *testing.T, f *browserHostedFixture)
		status      int
		code        string
		invitations int
	}{
		{
			name:   "a pending claim left by an interrupted request answers a retryable conflict without inviting",
			status: http.StatusConflict, code: "idempotency_in_progress", invitations: 0,
			prepare: func(t *testing.T, f *browserHostedFixture) {
				var actor string
				if err := f.service.AccessRead(t.Context(), f.service.accessOrganization(), func(r tenantstore.Reader) error {
					member, err := r.AccessMember(t.Context(), "user_browser_owner")
					actor = member.PrincipalID
					return err
				}); err != nil {
					t.Fatal(err)
				}
				command := hostedCommand{actor: actor, operation: "POST " + path, key: "claim", input: struct{ Email, Role string }{"claim@example.test", "member"}}
				if claimed, response, err := f.service.claimHostedOperation(t.Context(), command); err != nil || !claimed || len(response) != 0 {
					t.Fatalf("interrupted command claim=%t response=%q: %v", claimed, response, err)
				}
			},
		},
		{
			name:   "a reservation failure before inviting releases the key so the same key succeeds",
			status: http.StatusCreated, invitations: 1,
			prepare: func(t *testing.T, f *browserHostedFixture) {
				if _, err := hostedPostgresAdmin(t, f.service).ExecContext(t.Context(), `CREATE FUNCTION reject_invitation_seat() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'fixture reservation failure'; END $$; CREATE TRIGGER reject_invitation_seat BEFORE INSERT ON hosted_member_reservations FOR EACH ROW EXECUTE FUNCTION reject_invitation_seat()`); err != nil {
					t.Fatal(err)
				}
				f.api(t, "owner", http.MethodPost, path, body, http.StatusServiceUnavailable)
				if got := f.providerInvitations(); got != 0 {
					t.Fatalf("reservation failure sent %d provider invitations", got)
				}
				if _, err := hostedPostgresAdmin(t, f.service).ExecContext(t.Context(), `DROP TRIGGER reject_invitation_seat ON hosted_member_reservations; DROP FUNCTION reject_invitation_seat()`); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "a provider failure retains the key because the outcome is uncertain",
			status: http.StatusConflict, code: "idempotency_in_progress", invitations: 0,
			prepare: func(t *testing.T, f *browserHostedFixture) {
				provider := f.service.config.Hosted.Provider
				f.service.config.Hosted.Provider = failingInviteProvider{f.provider}
				f.api(t, "owner", http.MethodPost, path, body, http.StatusServiceUnavailable)
				f.service.config.Hosted.Provider = provider
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newBrowserHostedFixture(t, true)
			test.prepare(t, f)
			response := f.api(t, "owner", http.MethodPost, path, body, test.status)
			if test.code != "" {
				var failure hubapi.APIErrorResponse
				browserHostedDecode(t, response, &failure)
				if failure.Code != test.code {
					t.Fatalf("code = %q, want %q", failure.Code, test.code)
				}
			}
			if got := f.providerInvitations(); got != test.invitations {
				t.Fatalf("provider invitations = %d, want %d", got, test.invitations)
			}
		})
	}
}

func TestClaimHostedCommandIsExclusive(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	var actor string
	if err := f.service.AccessRead(t.Context(), f.service.accessOrganization(), func(r tenantstore.Reader) error {
		member, err := r.AccessMember(t.Context(), "user_browser_owner")
		actor = member.PrincipalID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	command := hostedCommand{actor: actor, operation: "POST /claim", key: "exclusive", input: "same"}
	const callers = 8
	results := make(chan bool, callers)
	codes := make(chan int, callers)
	var group sync.WaitGroup
	for range callers {
		group.Go(func() {
			claimed, _, err := f.service.claimHostedOperation(t.Context(), command)
			results <- claimed
			if claimed {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if err == nil {
				t.Error("losing claim replayed a response, want a retryable conflict")
				return
			}
			recorder := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/claim", nil), recorder)
			if err := f.service.NativeAPIError(c, err); err != nil {
				t.Error(err)
			}
			codes <- recorder.Code
		})
	}
	group.Wait()
	close(results)
	close(codes)
	owners := 0
	for claimed := range results {
		if claimed {
			owners++
		}
	}
	for code := range codes {
		if code != http.StatusConflict {
			t.Fatalf("losing claim answered %d, want a retryable conflict", code)
		}
	}
	if owners != 1 {
		t.Fatalf("%d callers claimed the key, want exactly one", owners)
	}
}

type sendAndLoseInviteProvider struct{ *browserHostedProvider }

func (p sendAndLoseInviteProvider) Invite(ctx context.Context, org, email, role, actor string) (auth.Invitation, error) {
	if _, err := p.browserHostedProvider.Invite(ctx, org, email, role, actor); err != nil {
		return auth.Invitation{}, err
	}
	return auth.Invitation{}, errors.New("credential-invitation-support-billing-sensitive-sentinel")
}
