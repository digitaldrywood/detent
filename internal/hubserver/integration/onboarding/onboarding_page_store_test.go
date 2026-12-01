package onboarding_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestOnboardingPageFencesPublicationAndAccess(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{})
	repository := h.Repository
	for _, organization := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(organization), func(t *testing.T) {
			fixture := hubfixture.NewNative(t, h, organization, "Example")
			key := strings.Repeat("a", 64)
			write := func(fn func(projectstore.OnboardingPageWriter) error) error {
				return repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error { return fn(w.(projectstore.OnboardingPageWriter)) })
			}
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.InvalidateOnboardingPage(t.Context(), fixture.Project.ID, key, projectstore.OnboardingViewer{ID: "example", Scope: "operator"})
			}); err != nil {
				t.Fatal(err)
			}
			claim := func() projectstore.OnboardingCandidate {
				var candidate projectstore.OnboardingCandidate
				if err := write(func(w projectstore.OnboardingPageWriter) error {
					var err error
					candidate, err = w.ClaimOnboardingPage(t.Context())
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return candidate
			}
			first, second := claim(), claim()
			setupDeclared := false
			now := h.Now().UTC().Truncate(time.Microsecond)
			value := onboarding.Project{
				Repository: "owner/repository",
				Progress:   onboarding.Progress{Revision: 2, Repository: "existing", Artifacts: "local"},
				Policy:     &policy.Approval{Policy: hubfixture.Policy()},
				Runners: []runnerauth.Eligibility{{
					Runner: runnerauth.Runner{
						OrganizationID: organization,
						Binding:        runnerauth.Binding{RunnerID: "example"},
						Routing: runnerauth.Routing{
							DisplayName: "Example", ProjectIDs: []tracker.ProjectID{fixture.Project.ID},
							ProjectRanks:          map[tracker.ProjectID]int{fixture.Project.ID: 3},
							ProjectCapacityLimits: map[tracker.ProjectID]int{}, Tags: []string{"example"},
							Availability: runnerauth.Availability{Windows: []string{}, WindowSlots: map[string]int{"second": 2, "first": 1}},
						},
						BackendIsolation: map[string][]string{"example": {"native", "sandbox"}},
						Problems:         []runnerauth.Problem{{Code: "example", Message: "Example", ReportedAt: now}},
						CapacityConfig:   &runnerauth.CapacityConfig{Revision: "example", LocalLimit: 2, Manageable: true, ObservedAt: now},
					},
					Exclusions: []runnerauth.Exclusion{},
					LocalChecks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", RunnerSetupDeclared: &setupDeclared,
						BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignedIn}}},
					RepositoryList: &runnerauth.RepositoryList{RequestID: "example", Repositories: []runnerauth.Repository{{Owner: "owner", Name: "repository", Private: true}}},
				}},
			}
			value.Evaluate()
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.PublishOnboardingPage(t.Context(), first, value, h.Now())
			}); !errors.Is(err, corestore.ErrRevisionConflict) {
				t.Fatalf("stale publication: %v", err)
			}
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.PublishOnboardingPage(t.Context(), second, value, h.Now())
			}); err != nil {
				t.Fatal(err)
			}
			changed := value
			changed.Repository = "owner/changed"
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.PublishOnboardingPage(t.Context(), second, changed, h.Now())
			}); err != nil {
				t.Fatal(err)
			}
			read := func(ctx context.Context, org tracker.OrganizationID, viewer string) (onboarding.Project, error) {
				var result onboarding.Project
				err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					result, err = r.(projectstore.OnboardingPageReader).OnboardingPage(ctx, fixture.Project.ID, viewer)
					return err
				})
				return result, err
			}
			got, err := read(t.Context(), organization, key)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, value) {
				t.Fatalf("typed page round trip changed the display:\ngot=%#v\nwant=%#v", got, value)
			}
			if _, err := read(t.Context(), organization, strings.Repeat("b", 64)); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("foreign viewer read: %v", err)
			}
			other := hubfixture.Primary
			if other == organization {
				other = hubfixture.Secondary
			}
			if _, err := read(t.Context(), other, key); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("foreign tenant read: %v", err)
			}
			third := claim()
			hubfixture.NewNative(t, h, organization, "Another example")
			if _, err := read(t.Context(), organization, key); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("access change did not invalidate readiness: %v", err)
			}
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.PublishOnboardingPage(t.Context(), third, value, h.Now())
			}); !errors.Is(err, corestore.ErrRevisionConflict) {
				t.Fatalf("publication crossed access revision: %v", err)
			}
			current := claim()
			if err := write(func(w projectstore.OnboardingPageWriter) error {
				return w.PublishOnboardingPage(t.Context(), current, value, h.Now())
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := read(t.Context(), organization, key); err != nil {
				t.Fatalf("current publication unavailable: %v", err)
			}
		})
	}
}

func TestOnboardingPageKeepsViewerVisibilityAndRevocation(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{})
	for _, organization := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(organization), func(t *testing.T) {
			fixture := hubfixture.NewNative(t, h, organization, "Example")
			sibling := hubfixture.NewNative(t, h, organization, "Another example")
			runner := hubfixture.PrepareRunnerForScope(t, sibling, "projects", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			runner.Enroll(t)
			other := hubapi.TokenResponse{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}
			now := h.Now().UTC().Truncate(time.Microsecond)
			if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				return w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: other.ID, Name: other.ID, Hash: apikey.HashToken(other.Token), Scope: "admin", Kind: "service", ProjectAccess: "all", CreatedAt: now, UpdatedAt: now})
			}); err != nil {
				t.Fatal(err)
			}
			tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
			for _, test := range []struct {
				name, token string
				runners     int
			}{
				{name: "project operator", token: fixture.Token, runners: 0},
				{name: "owning administrator", token: hubfixture.AdminToken, runners: 1},
				{name: "other administrator", token: other.Token, runners: 0},
			} {
				t.Run(test.name, func(t *testing.T) {
					saveOnboardingView(t, h, fixture.Base, test.token)
					cold := h.Request(t, http.MethodGet, fixture.Base+"/onboarding", test.token, nil)
					hubfixture.RequireStatus(t, cold, http.StatusOK)
					var expected onboarding.Project
					hubfixture.Decode(t, cold, &expected)
					if len(expected.Runners) != test.runners {
						t.Fatalf("cold runner visibility=%d want=%d", len(expected.Runners), test.runners)
					}
					for range 3 {
						ctx := (hubmaintenance.Budget{Items: 1, Bytes: integrationPageMaintenanceBytes}).Context(t.Context(), tenant)
						if _, err := h.Service.OnboardingPageMaintenanceFeature().Step(ctx, tenant, hubmaintenance.Budget{}); err != nil {
							t.Fatal(err)
						}
					}
					credential, err := h.Credential(t, organization, test.token)
					if err != nil {
						t.Fatal(err)
					}
					key := onboardingViewerKey(t, credential)
					if err := h.Repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
						_, err := r.(projectstore.OnboardingPageReader).OnboardingPage(t.Context(), fixture.Project.ID, key)
						return err
					}); err != nil {
						t.Fatalf("viewer never became ready: %v", err)
					}
					warm := h.Request(t, http.MethodGet, fixture.Base+"/onboarding", test.token, nil)
					hubfixture.RequireStatus(t, warm, http.StatusOK)
					if warm.Body.String() != cold.Body.String() {
						t.Fatalf("projected visibility changed:\ncold=%s\nwarm=%s", cold.Body.String(), warm.Body.String())
					}
				})
			}
			credential, err := h.Credential(t, organization, fixture.Token)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				return w.DeleteAccessTokenGrant(t.Context(), credential.ID, fixture.Project.ID)
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, fixture.Base+"/onboarding", fixture.Token, nil), http.StatusNotFound)
		})
	}
}

func TestOnboardingColdFallbackSurvivesPreparationFailure(t *testing.T) {
	t.Parallel()
	fixture := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	h := fixture.Hub
	t.Cleanup(func() {
		_, _ = h.Admin.ExecContext(context.Background(), "GRANT INSERT, UPDATE ON project_onboarding_page_viewers TO detent_runtime_v2")
	})
	for _, test := range []struct {
		name   string
		revoke bool
		status int
	}{
		{name: "preparation unavailable", status: http.StatusOK},
		{name: "access revoked", revoke: true, status: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.revoke {
				credential, err := h.Credential(t, fixture.Project.OrganizationID, fixture.Token)
				if err != nil {
					t.Fatal(err)
				}
				if err := h.Repository.WriteTenant(t.Context(), fixture.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.DeleteAccessTokenGrant(t.Context(), credential.ID, fixture.Project.ID)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.Admin.ExecContext(t.Context(), "REVOKE INSERT, UPDATE ON project_onboarding_page_viewers FROM detent_runtime_v2"); err != nil {
				t.Fatal(err)
			}
			response := h.Request(t, http.MethodGet, fixture.Base+"/onboarding", fixture.Token, nil)
			hubfixture.RequireStatus(t, response, test.status)
			if test.status == http.StatusOK {
				var page onboarding.Project
				hubfixture.Decode(t, response, &page)
				if page.Policy == nil || len(page.Steps) != 4 {
					t.Fatalf("cold fallback lost existing content: %+v", page)
				}
			}
		})
	}
}

func TestOnboardingPageKeepsSavedProgressCurrent(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{})
	for _, organization := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(organization), func(t *testing.T) {
			fixture := hubfixture.NewNative(t, h, organization, "Example")
			tenant := hubmaintenance.Tenant{Organization: string(organization), Generation: 1}
			prepare := func(token string) {
				saveOnboardingView(t, h, fixture.Base, token)
				ctx := (hubmaintenance.Budget{Items: 1, Bytes: integrationPageMaintenanceBytes}).Context(t.Context(), tenant)
				if _, err := h.Service.OnboardingPageMaintenanceFeature().Step(ctx, tenant, hubmaintenance.Budget{}); err != nil {
					t.Fatal(err)
				}
			}
			prepare(fixture.Token)
			prepare(hubfixture.AdminToken)
			credential, err := h.Credential(t, organization, fixture.Token)
			if err != nil {
				t.Fatal(err)
			}
			key := onboardingViewerKey(t, credential)
			var candidate projectstore.OnboardingCandidate
			if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				var err error
				candidate, err = w.(projectstore.OnboardingPageWriter).ClaimOnboardingPage(t.Context())
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if candidate.ViewerKey != key {
				t.Fatal("claim did not select the older actor view")
			}
			var stale onboarding.Project
			if err := h.Repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				stale, err = r.(projectstore.OnboardingPageReader).OnboardingPage(t.Context(), fixture.Project.ID, key)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			response := h.Request(t, http.MethodPut, fixture.Base+"/onboarding", fixture.Token, map[string]any{"idempotency_key": "example-progress", "progress": onboarding.Progress{Revision: 2, Repository: "existing", Artifacts: "local"}})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				return w.(projectstore.OnboardingPageWriter).PublishOnboardingPage(t.Context(), candidate, stale, h.Now())
			}); !errors.Is(err, corestore.ErrRevisionConflict) {
				t.Errorf("saved progress accepted an older projection: %v", err)
			}
			response = h.Request(t, http.MethodGet, fixture.Base+"/onboarding", fixture.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var page onboarding.Project
			hubfixture.Decode(t, response, &page)
			if page.Progress.Revision != 3 || page.Progress.Artifacts != "local" {
				t.Errorf("saved progress disappeared on the next read: %+v", page.Progress)
			}
			admin, err := h.Credential(t, organization, hubfixture.AdminToken)
			if err != nil {
				t.Fatal(err)
			}
			adminKey := onboardingViewerKey(t, admin)
			if err := h.Repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
				_, err := r.(projectstore.OnboardingPageReader).OnboardingPage(t.Context(), fixture.Project.ID, adminKey)
				return err
			}); err != nil {
				t.Fatalf("saving one actor rebuilt another viewer: %v", err)
			}
		})
	}
}
