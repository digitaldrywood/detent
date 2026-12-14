package hostedbilling_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const bootstrapTokenID = "bootstrap-admin"

func TestHostedPlanCommandsAndPermissions(t *testing.T) {
	t.Parallel()
	config := hostedTestPlansConfig(nil)
	f := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Hosted.Plans = &config
		cfg.Hosted.EntitlementAdminToken = []byte(testHostedPlanAdminToken)
		cfg.Hosted.EntitlementAdministrator = "test-operator"
	})
	owner := f.User(t, "owner", "owner", "owner@example.test", "", "")
	member := f.User(t, "member", "member", "member@example.test", "", "")
	command := hostedplans.PlanCommand{ID: "grant", Action: "grant", ExpectedRevision: 1, GrantID: "comp", Plan: config.Plans[1].PlanReference, Scope: []string{"projects"}, Reason: "pilot approval"}
	path := "/api/v2/organizations/org_security/entitlements"
	for _, test := range []struct {
		name, path string
		user       hubfixture.HostedUser
		want       int
	}{
		{"owner cannot self grant", path, owner, http.StatusForbidden},
		{"member cannot self grant", path, member, http.StatusForbidden},
		{"foreign organization", strings.Replace(path, "org_security", "org_foreign", 1), owner, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireStatus(t, f.Request(t, test.user, http.MethodPost, test.path, command), test.want)
		})
	}
	requireStatus(t, bearerRequest(t, f.Handler(), http.MethodPost, path, string(f.Config.InitialAdminToken), command), http.StatusForbidden)
	requireStatus(t, bearerRequest(t, f.Handler(), http.MethodPost, path, testHostedPlanAdminToken, command), http.StatusNoContent)
	requireStatus(t, bearerRequest(t, f.Handler(), http.MethodPost, path, testHostedPlanAdminToken, command), http.StatusNoContent)
	command.Scope = []string{"concurrent_work"}
	requireStatus(t, bearerRequest(t, f.Handler(), http.MethodPost, path, testHostedPlanAdminToken, command), http.StatusConflict)
	var audits int
	if err := f.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM hosted_plan_audit WHERE organization_id=$1 AND action='grant'", f.Primary).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("duplicate command produced %d audits", audits)
	}
	for _, test := range []struct {
		name string
		user hubfixture.HostedUser
		want int
	}{
		{"owner sees billing", owner, http.StatusOK}, {"member cannot see billing", member, http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			requireStatus(t, f.Request(t, test.user, http.MethodGet, "/api/cloud/billing", nil), test.want)
		})
	}
	bootstrapToken := hubapi.NewID("token")
	now := f.Now().UTC()
	if err := f.Repository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: "org_security", ID: bootstrapTokenID, Name: "Bootstrap administrator", Hash: apikey.HashToken(bootstrapToken), Scope: "admin", KeyScope: "admin", ProjectAccess: "all", Kind: "service", CreatedAt: now, UpdatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, bearerRequest(t, f.Handler(), http.MethodGet, "/api/cloud/metadata", string(f.Config.InitialAdminToken), nil), http.StatusForbidden)
	report := bearerRequest(t, f.Handler(), http.MethodGet, "/api/cloud/metadata", bootstrapToken, nil)
	requireStatus(t, report, http.StatusOK)
	for _, forbidden := range []string{"pilot approval", "private-project-sentinel", "owner@example.test", "record_json", "request_hash"} {
		if strings.Contains(report.Body.String(), forbidden) {
			t.Fatalf("metadata leaked %q", forbidden)
		}
	}
}

func TestHostedRunnerAdmission(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, metric string
		limit        int64
		want         int
	}{
		{"available registration", "registered_runners", 1, http.StatusCreated},
		{"registration exhausted", "registered_runners", 0, http.StatusTooManyRequests},
		{"connections exhausted", "connected_runners", 0, http.StatusTooManyRequests},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			plans := hostedTestPlansConfig(map[string]int64{test.metric: test.limit})
			f := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
				cfg.Hosted.Plans = &plans
				cfg.Hosted.EntitlementAdminToken = []byte(testHostedPlanAdminToken)
				cfg.Hosted.EntitlementAdministrator = "test-operator"
			})
			owner := f.User(t, "owner", "owner", "owner@example.test", "", "")
			f.Grant(t, owner, f.Project, true, true)
			binding := runnerauth.NewBinding()
			path := "/api/v2/organizations/org_security/runner-enrollments"
			request := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{f.Project}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 60}
			response := f.Request(t, owner, http.MethodPost, path, request)
			requireStatus(t, response, http.StatusCreated)
			var enrollment runnerauth.Enrollment
			decodeJSON(t, response, &enrollment)
			credential, err := apikey.GenerateToken()
			if err != nil {
				t.Fatal(err)
			}
			redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "pilot-host", DisplayName: "Pilot runner", Capacity: 1, Version: "test"}
			response = bearerRequest(t, f.Handler(), http.MethodPost, path+"/redeem", enrollment.Token, redemption)
			requireStatus(t, response, test.want)
			var count int
			if err := f.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM runner_identities WHERE organization_id=$1", f.Primary).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if test.want == http.StatusCreated && count != 1 || test.want == http.StatusTooManyRequests && count != 0 {
				t.Fatalf("registered runners = %d after status %d", count, test.want)
			}
			if test.want == http.StatusTooManyRequests && !strings.Contains(response.Body.String(), test.metric) {
				t.Fatalf("missing contextual limit: %s", response.Body.String())
			}
		})
	}
}
