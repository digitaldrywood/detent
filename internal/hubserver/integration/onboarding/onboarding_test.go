package onboarding_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestOnboardingProgressRetryAndProjectIsolation(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other")
	request := map[string]any{"idempotency_key": "setup-1", "progress": onboarding.Progress{Repository: "existing", Doctor: true, Artifacts: "local"}}
	for _, tt := range []struct {
		name, path, token string
		body              any
		status            int
	}{
		{"save", f.Base, f.Token, request, http.StatusOK},
		{"retry", f.Base, f.Token, request, http.StatusOK},
		{"stale", f.Base, f.Token, map[string]any{"idempotency_key": "setup-2", "progress": onboarding.Progress{Repository: "generate"}}, http.StatusConflict},
		{"other project", other.Base, f.Token, request, http.StatusNotFound},
		{"unknown input", f.Base, f.Token, map[string]any{"idempotency_key": "setup-secret", "progress": map[string]any{"repository": "workflow source"}}, http.StatusUnprocessableEntity},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := f.Hub.Request(t, http.MethodPut, tt.path+"/onboarding", tt.token, tt.body)
			hubfixture.RequireStatus(t, response, tt.status)
		})
	}
	databaseName, previousRepository := f.Hub.Config.Postgres.Connection.Database, f.Hub.Repository
	if err := f.Hub.Service.Close(); err != nil {
		t.Fatal(err)
	}
	f.Hub = f.Hub.Reopen(t)
	if f.Hub.Config.Postgres.Connection.Database != databaseName || f.Hub.Repository == previousRepository {
		t.Fatal("restart did not reopen the same PostgreSQL database with a fresh repository")
	}
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var setup onboarding.Project
	hubfixture.Decode(t, response, &setup)
	if setup.Progress.Revision != 1 || !setup.Progress.Doctor || setup.Progress.Repository != "existing" || setup.Progress.Artifacts != "local" || len(setup.Steps) != 3 || setup.Ready {
		t.Fatalf("saved state = %+v", setup)
	}
	response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", other.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &setup)
	if setup.Progress.Revision != 0 {
		t.Fatal("setup leaked to another project")
	}
}

func TestOnboardingRepositoryPoliciesAndRunners(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, kind, scope                  string
		auto, match, admin, differentAdmin bool
	}{
		{"human review", "human_review", "projects", false, true, false, false},
		{"auto merge missing tag", "command", "projects", true, false, false, false},
		{"organization runner without project grant", "human_review", "organization", false, true, false, false},
		{"administrable sibling project runner", "human_review", "projects", false, true, true, false},
		{"unowned sibling project runner", "human_review", "projects", false, true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := hubfixture.NewNative(t, nil, "", tt.name)
			r := hubfixture.PrepareRunnerForScope(t, f, tt.scope, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.Enroll(t)
			adminToken := hubfixture.AdminToken
			if tt.differentAdmin {
				adminToken = createAdminToken(t, f.Hub, f.Project.OrganizationID, "other-runner-administrator")
			}
			descriptor := hubfixture.Policy()
			descriptor.Gates.Kind, descriptor.Gates.AutoPromote = tt.kind, tt.auto
			if tt.kind == "human_review" {
				descriptor.Gates.AutomatedReview = ""
			}
			if !tt.match {
				descriptor.Requirements.RequiredTags = []string{"gpu"}
			}
			descriptor = descriptor.WithID()
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
			response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var setup onboarding.Project
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 1 || setup.Runners[0].Runner.RunnerID != r.Binding.RunnerID || setup.Runners[0].OtherProjectCount != 0 {
				t.Fatalf("project-scoped runner missing from its routed project: %+v", setup.Runners)
			}
			response = f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", adminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if setup.Policy == nil || setup.Policy.Policy.ID != descriptor.ID || len(setup.Runners) != 1 {
				t.Fatalf("readiness = %+v", setup)
			}
			if (len(setup.Runners[0].Exclusions) == 0) != tt.match {
				t.Fatalf("exclusions = %+v", setup.Runners[0].Exclusions)
			}
			if strings.Contains(response.Body.String(), r.Redemption.Credential) || len(setup.Runners[0].Runner.Leases) != 0 {
				t.Fatal("private runner data exposed")
			}
			other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other")
			token := other.Token
			if tt.admin || tt.scope == "organization" {
				token = adminToken
			}
			response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if tt.differentAdmin {
				response = f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var before runnerauth.Runner
				hubfixture.Decode(t, response, &before)
				routing := before.Routing
				routing.ProjectIDs = append(slices.Clone(routing.ProjectIDs), other.Project.ID)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, r.IdentityPath()+"/routing", token, runnerauth.RoutingChange{ExpectedRevision: before.Revision, Routing: routing}), http.StatusForbidden)
				if len(setup.Runners) != 0 {
					t.Fatalf("unowned runner exposed for project routing: %+v", setup.Runners)
				}
				return
			}
			if tt.admin || tt.scope == "organization" {
				if len(setup.Runners) != 1 || setup.Runners[0].Runner.RunnerID != r.Binding.RunnerID || setup.Runners[0].OtherProjectCount != 1 {
					t.Fatalf("administrable or organization runner missing from ungranted project: %+v", setup.Runners)
				}
			} else if len(setup.Runners) != 0 {
				t.Fatalf("project-scoped runner exposed to ungranted project: %+v", setup.Runners)
			}
			if !tt.admin {
				return
			}
			if !slices.ContainsFunc(setup.Runners[0].Exclusions, func(e runnerauth.Exclusion) bool { return e.Code == "project_access_denied" }) {
				t.Fatalf("ungranted runner lacks routing exclusion: %+v", setup.Runners[0])
			}
			response = f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var before runnerauth.Runner
			hubfixture.Decode(t, response, &before)
			current := before.Routing
			current.ProjectRanks = map[tracker.ProjectID]int{f.Project.ID: 7}
			response = f.Hub.Request(t, http.MethodPut, r.IdentityPath()+"/routing", token, runnerauth.RoutingChange{ExpectedRevision: before.Revision, Routing: current})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var routed runnerauth.Runner
			hubfixture.Decode(t, response, &routed)
			current = routed.Routing
			current.ProjectIDs = append(current.ProjectIDs, other.Project.ID)
			current.ProjectRanks[other.Project.ID] = 0
			response = f.Hub.Request(t, http.MethodPut, r.IdentityPath()+"/routing", token, runnerauth.RoutingChange{ExpectedRevision: routed.Revision, Routing: current})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &routed)
			if !slices.Contains(routed.ProjectIDs, f.Project.ID) || !slices.Contains(routed.ProjectIDs, other.Project.ID) || routed.ProjectRanks[f.Project.ID] != 7 {
				t.Fatalf("routing lost sibling grant or rank: %+v", routed.Routing)
			}
			response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 1 || slices.ContainsFunc(setup.Runners[0].Exclusions, func(e runnerauth.Exclusion) bool { return e.Code == "project_access_denied" }) {
				t.Fatalf("routed runner remains unavailable: %+v", setup.Runners)
			}
			if setup.Runners[0].LocalChecks != nil || setup.Steps[2].State == "ready" {
				t.Fatalf("routing forged local validation evidence: %+v", setup)
			}
			hubfixture.ApprovePolicy(t, f.Hub, other.Base+"/policy", descriptor)
			for _, configuration := range []string{"missing", "passed"} {
				checks := runnerauth.LocalChecks{Checkout: "passed", Configuration: configuration, Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}
				if configuration == "missing" {
					checks.Doctor, checks.Provider = "pending", "pending"
				}
				response = f.Hub.Request(t, http.MethodPost, other.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{"display_name": "Runner", "capacity": 2, "version": "test", "local_checks": checks})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &setup)
				if len(setup.Runners) != 1 || setup.Runners[0].LocalChecks == nil {
					t.Fatalf("newly routed runner lost local checks: %+v", setup.Runners)
				}
				reported := setup.Runners[0].LocalChecks
				if reported.Checkout != "passed" || reported.Configuration != configuration || reported.Doctor != checks.Doctor || reported.Provider != checks.Provider || reported.ObservedAt.IsZero() || (setup.Steps[2].State == "ready") != (configuration == "passed" && setup.Policy != nil) {
					t.Fatalf("newly routed runner validation did not follow its report: %+v", setup)
				}
				if configuration == "missing" && !strings.Contains(setup.Steps[2].Detail, "Configuration missing") {
					t.Fatalf("missing configuration not distinct: %+v", setup.Steps[2])
				}
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, r.IdentityPath(), adminToken, nil), http.StatusNoContent)
			response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 0 {
				t.Fatalf("removed runner exposed: %+v", setup.Runners)
			}
			foreign := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID+"_second", "foreign onboarding")
			foreignRunner := hubfixture.PrepareRunner(t, foreign, runnerauth.Read, runnerauth.Heartbeat)
			foreignRunner.Enroll(t)
			response = f.Hub.Request(t, http.MethodGet, foreign.Base+"/onboarding", foreign.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 1 || setup.Runners[0].Runner.RunnerID != foreignRunner.Binding.RunnerID {
				t.Fatalf("foreign tenant runner is not usable in its own project: %+v", setup.Runners)
			}
			response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 0 {
				t.Fatalf("another organization runner exposed: %+v", setup.Runners)
			}
		})
	}
}

func TestHostedOnboardingPermissionsAndArtifacts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, role, grant    string
		read, write, admin   int
		routed, manage, owns bool
	}{
		{"owner", "owner", "write", 200, 200, 200, false, false, false},
		{"owner reuses own runner", "owner", "write", 200, 200, 200, false, false, true},
		{"owner with routed runner", "owner", "write", 200, 200, 200, true, false, false},
		{"admin", "admin", "write", 200, 200, 200, false, false, false},
		{"admin reuses own runner", "admin", "write", 200, 200, 200, false, false, true},
		{"member", "member", "write", 200, 200, 403, false, false, false},
		{"member managing runner projects only", "member", "write", 200, 200, 403, false, true, true},
		{"member managing unowned runner", "member", "write", 200, 200, 403, false, true, false},
		{"member managing routed runner", "member", "write", 200, 200, 403, true, true, false},
		{"member with routed runner", "member", "write", 200, 200, 403, true, false, false},
		{"viewer", "viewer", "read", 200, 403, 403, false, false, false},
		{"viewer with routed runner", "viewer", "read", 200, 403, 403, true, false, false},
		{"ungranted owner", "owner", "", 200, 200, 200, false, false, false},
		{"ungranted member", "member", "", 404, 404, 404, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newArtifactHosted(t)
			organization := f.Primary
			ref := seedHostedArtifact(t, f)
			owner := f.User(t, "runner-owner", "owner", "owner@example.test", "write", "")
			createOnboardingFixtureProject(t, f.Hub, organization, f.Project, "prj_onboarding_sibling", "Sibling project", "native")
			user := f.User(t, "setup-user", tt.role, "setup@example.test", tt.grant, "")
			if tt.manage {
				f.Grant(t, user, f.Project, true, true)
				f.Grant(t, user, "prj_onboarding_sibling", true, true)
			}
			if tt.owns {
				owner = user
			}
			binding := runnerauth.NewBinding()
			projects := []tracker.ProjectID{"prj_onboarding_sibling"}
			if tt.routed {
				projects = append(projects, f.Project)
			}
			enrollmentResponse := f.Request(t, owner, http.MethodPost, "/api/v2/organizations/"+string(organization)+"/runner-enrollments", runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: projects, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat}, TTLSeconds: 60})
			hubfixture.RequireStatus(t, enrollmentResponse, http.StatusCreated)
			var enrollment runnerauth.Enrollment
			hubfixture.Decode(t, enrollmentResponse, &enrollment)
			credential, err := apikey.GenerateToken()
			if err != nil {
				t.Fatal(err)
			}
			redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "example-host", DisplayName: "Example runner", Capacity: 2, Version: "test"}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, "/api/v2/organizations/"+string(organization)+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
			if tt.manage {
				createOnboardingFixtureProject(t, f.Hub, organization, f.Project, "prj_onboarding_unrelated", "Unrelated project", "native")
			}
			route := "/api/v2/organizations/" + string(organization) + "/runners/" + binding.RunnerID + "/routing"
			routeRead := f.Request(t, user, http.MethodGet, route, nil)
			wantRoute := http.StatusNotFound
			if tt.role == "owner" || tt.role == "admin" || tt.manage {
				wantRoute = http.StatusOK
			}
			hubfixture.RequireStatus(t, routeRead, wantRoute)
			if wantRoute == http.StatusOK && !tt.routed && !tt.owns {
				var before runnerauth.Runner
				hubfixture.Decode(t, routeRead, &before)
				routing := before.Routing
				routing.ProjectIDs = append(slices.Clone(routing.ProjectIDs), f.Project)
				refused := f.Request(t, user, http.MethodPut, route, runnerauth.RoutingChange{ExpectedRevision: before.Revision, Routing: routing})
				hubfixture.RequireStatus(t, refused, http.StatusForbidden)
				var after runnerauth.Runner
				hubfixture.Decode(t, f.Request(t, user, http.MethodGet, route, nil), &after)
				if after.Revision != before.Revision || slices.Contains(after.ProjectIDs, f.Project) {
					t.Fatalf("refused routing change altered the runner: before=%+v after=%+v", before.Routing, after.Routing)
				}
			}
			if wantRoute == http.StatusNotFound && strings.Contains(routeRead.Body.String(), "Sibling project") {
				t.Fatal("runner read disclosed an inaccessible project name")
			}
			hubfixture.RequireStatus(t, f.Request(t, user, http.MethodGet, strings.Replace(route, string(organization), "org_other", 1), nil), http.StatusNotFound)
			response := f.Request(t, user, http.MethodGet, f.Base+"/onboarding", nil)
			hubfixture.RequireStatus(t, response, tt.read)
			if tt.read == 200 {
				var setup onboarding.Project
				hubfixture.Decode(t, response, &setup)
				wantRunners := 0
				if (tt.role == "owner" || tt.role == "admin" || tt.manage) && (tt.routed || tt.owns) {
					wantRunners = 1
				}
				if len(setup.Runners) != wantRunners {
					t.Fatalf("runner administration boundary: got %+v, want %d runners", setup.Runners, wantRunners)
				}
				if tt.manage && tt.owns {
					response = f.Request(t, user, http.MethodGet, route, nil)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var before runnerauth.Runner
					hubfixture.Decode(t, response, &before)
					for _, keyProjects := range [][]tracker.ProjectID{{f.Project}, {f.Project, "prj_onboarding_sibling"}} {
						token := createHostedScopedKey(t, f, user, "scoped-runner-read-"+string(f.Project)+fmt.Sprint(len(keyProjects)), keyProjects)
						want := http.StatusNotFound
						if len(keyProjects) == 2 {
							want = http.StatusOK
						}
						hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, route, token, nil), want)
					}
					routing := before.Routing
					routing.ProjectIDs = append(slices.Clone(routing.ProjectIDs), f.Project)
					response = f.Request(t, user, http.MethodPut, route, runnerauth.RoutingChange{ExpectedRevision: before.Revision, Routing: routing})
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var after runnerauth.Runner
					hubfixture.Decode(t, response, &after)
					if !slices.Contains(after.ProjectIDs, "prj_onboarding_sibling") || !slices.Contains(after.ProjectIDs, f.Project) || after.ProjectRanks["prj_onboarding_sibling"] != before.ProjectRanks["prj_onboarding_sibling"] {
						t.Fatalf("authorized routing lost existing grants or rank: before=%+v after=%+v", before.Routing, after.Routing)
					}
				}
				if len(setup.Artifacts) != 1 || setup.Artifacts[0].ServiceID != ref.ServiceID || setup.Artifacts[0].PublisherTokenID != "" {
					t.Fatalf("artifact binding = %+v", setup.Artifacts)
				}
			}
			saved := f.Request(t, user, http.MethodPut, f.Base+"/onboarding", map[string]any{"idempotency_key": "save", "progress": onboarding.Progress{Repository: "existing"}})
			hubfixture.RequireStatus(t, saved, tt.write)
			if tt.write == http.StatusForbidden {
				var refusal struct {
					Code string `json:"code"`
				}
				hubfixture.Decode(t, saved, &refusal)
				var unchanged onboarding.Project
				read := f.Request(t, user, http.MethodGet, f.Base+"/onboarding", nil)
				hubfixture.RequireStatus(t, read, http.StatusOK)
				hubfixture.Decode(t, read, &unchanged)
				if refusal.Code != "access_denied" || unchanged.Progress.Revision != 0 || unchanged.Progress.Repository != "" {
					t.Fatalf("visible read-only save refusal=%q progress=%+v", refusal.Code, unchanged.Progress)
				}
			}
			descriptor := hubfixture.Policy()
			policySave := f.Request(t, user, http.MethodPut, f.Base+"/onboarding/policy", policy.Change{ExpectedID: hubfixture.Policy().ID, Policy: descriptor})
			hubfixture.RequireStatus(t, policySave, tt.admin)
			if tt.admin == http.StatusForbidden {
				var refusal struct {
					Code string `json:"code"`
				}
				hubfixture.Decode(t, policySave, &refusal)
				if refusal.Code != "access_denied" {
					t.Fatalf("visible read-only policy refusal=%q", refusal.Code)
				}
			}
			if tt.role == "owner" && tt.grant != "" {
				f.Grant(t, user, "prj_onboarding_sibling", true, true)
				token := createHostedScopedKey(t, f, user, "scoped-unassigned-runner-read", []tracker.ProjectID{f.Project, "prj_onboarding_sibling"})
				if err := f.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(t.Context(), binding.RunnerID)
					if err != nil {
						return err
					}
					for _, project := range []tracker.ProjectID{f.Project, "prj_onboarding_sibling"} {
						if err := w.DeleteAccessTokenGrant(t.Context(), identity.TokenID, project); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				hubfixture.RequireStatus(t, f.Request(t, user, http.MethodGet, route, nil), http.StatusOK)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, route, token, nil), http.StatusNotFound)
			}
		})
	}
}

func TestHostedProjectSetupJourney(t *testing.T) {
	t.Parallel()
	f := newBrowserOnboardingFixture(t)
	first := f.createProject(t, "Resumable project")
	if again := f.createProject(t, "Resumable project"); again != first {
		t.Fatal("project retry created duplicate")
	}
	base := "/api/v2/organizations/org_browser_preview/projects/" + first
	request := map[string]any{"idempotency_key": "progress", "progress": onboarding.Progress{Repository: "existing", Doctor: true, Provider: true, Artifacts: "local"}}
	for range 2 {
		hubfixture.RequireStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/onboarding", request), http.StatusOK)
	}
	response := f.page(t, "owner", "/api/v2/organizations/org_browser_preview/projects")
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var projects []struct {
		ID         string             `json:"id"`
		Onboarding onboarding.Project `json:"onboarding"`
	}
	hubfixture.Decode(t, response, &projects)
	if projects == nil {
		t.Fatal("project list omitted the created project")
	}
	index := slices.IndexFunc(projects, func(project struct {
		ID         string             `json:"id"`
		Onboarding onboarding.Project `json:"onboarding"`
	}) bool {
		return project.ID == first
	})
	if index < 0 || projects[index].Onboarding.Ready || len(projects[index].Onboarding.Steps) == 0 {
		t.Fatalf("project list readiness = %+v", projects)
	}
	response = f.page(t, "owner", base+"/onboarding")
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var setup onboarding.Project
	hubfixture.Decode(t, response, &setup)
	if setup.Progress.Repository != "existing" || setup.Ready {
		t.Fatalf("onboarding = %+v", setup)
	}
	issue := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "first-issue"}, Title: "First native issue", Body: "No GitHub issue required" + hubfixture.IssueContractSections, State: "Todo"}
	for range 2 {
		hubfixture.RequireStatus(t, f.setupRequest(t, "owner", http.MethodPost, base+"/work-items", issue), http.StatusOK)
	}
	var count int
	if err := f.Repository.ReadTenant(t.Context(), "org_browser_preview", corestore.Serving, func(r tenantstore.Reader) error {
		page, err := r.ScanWorkItems(t.Context(), tracker.ProjectID(first), corestore.ScanCursor{}, 2)
		count = len(page.Items)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("issues=%d", count)
	}
}

func TestOnboardingCustomerBindingValidation(t *testing.T) {
	t.Parallel()
	f := newArtifactHosted(t)
	ref := seedHostedArtifact(t, f)
	user := f.User(t, "setup-owner", "owner", "setup@example.test", "write", "")
	for _, tt := range []struct {
		name, mode, origin string
		want               int
	}{
		{"customer", "customer", "https://artifacts.example.test", 200},
		{"hosted without opt in", "hosted", "https://artifacts.example.test", 422},
		{"unsafe origin", "customer", "https://user:secret@example.test", 422},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binding := artifact.Binding{ServiceID: ref.ServiceID, Origin: tt.origin, Mode: tt.mode, PublisherTokenID: "artifact-publisher"}
			hubfixture.RequireStatus(t, f.Request(t, user, http.MethodPut, f.Base+"/onboarding/artifact-services/"+ref.ServiceID, binding), tt.want)
		})
	}
}

func TestHostedOnboardingFirstRun(t *testing.T) {
	t.Parallel()
	f := seedOnboardingBrowserJourney(t)
	for _, tt := range []struct{ project, contains string }{
		{f.project, `"latest_run":"succeeded"`},
		{f.privateProject, `"gpu"`},
	} {
		t.Run(tt.project, func(t *testing.T) {
			response := f.page(t, "owner", "/api/v2/organizations/org_browser_preview/projects/"+tt.project+"/onboarding")
			hubfixture.RequireStatus(t, response, http.StatusOK)
			if !strings.Contains(response.Body.String(), tt.contains) {
				t.Fatalf("missing %q", tt.contains)
			}
		})
	}
}

func TestOnboardingOffersThePoliciesRunnersReported(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "observed policy")
	f.ClearPolicy(t)
	first := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	first.Enroll(t)
	second := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	second.Enroll(t)
	reader := hubfixture.PrepareRunner(t, f, runnerauth.Read)
	reader.Enroll(t)
	observedIDs := func(t *testing.T) ([]string, *policy.Approval) {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var setup onboarding.Project
		hubfixture.Decode(t, response, &setup)
		ids := []string{}
		for _, observed := range setup.ObservedPolicies {
			ids = append(ids, observed.Policy.ID+"@"+observed.RunnerID)
		}
		return ids, setup.Policy
	}
	report := func(t *testing.T, token string, body any, status int) {
		t.Helper()
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/policy/observed", token, body), status)
	}
	original := hubfixture.Policy()
	original.Workflow = &policy.Workflow{Source: "detent.yaml", States: hubfixture.States()}
	original = original.WithID()
	changed := original
	changed.Gates.AutoPromote = true
	changed.SourceRevision = strings.Repeat("b", 40)
	changed.Workflow = &policy.Workflow{Source: "detent.yaml", States: append(hubfixture.States(), tracker.NativeState{Name: "Repair", Dispatchable: true})}
	changed = changed.WithID()

	if ids, _ := observedIDs(t); len(ids) != 0 {
		t.Fatalf("observed policies before any report = %v", ids)
	}
	report(t, reader.Redemption.Credential, original, http.StatusForbidden)
	report(t, first.Redemption.Credential, policy.Descriptor{ID: "nope"}, http.StatusUnprocessableEntity)
	report(t, first.Redemption.Credential, original, http.StatusNoContent)
	report(t, second.Redemption.Credential, changed, http.StatusNoContent)
	ids, approved := observedIDs(t)
	want := []string{changed.ID + "@" + second.Binding.RunnerID, original.ID + "@" + first.Binding.RunnerID}
	if approved != nil || !slices.Equal(ids, want) {
		t.Fatalf("observed policies = %v, want %v (approved %+v)", ids, want, approved)
	}
	var storedProject projectstore.Record
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		storedProject, err = r.ProjectRecord(t.Context(), f.Project.ID)
		return err
	}); err != nil || !reflect.DeepEqual(storedProject.States, f.Project.States) {
		t.Fatalf("unapproved runner report changed workflow: %#v, %v", storedProject, err)
	}

	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", original)
	ids, approved = observedIDs(t)
	if approved == nil || approved.Policy.ID != original.ID || !slices.Equal(ids, want[:1]) {
		t.Fatalf("after approving the first runner's policy: observed %v, approved %+v", ids, approved)
	}

	report(t, first.Redemption.Credential, changed, http.StatusNoContent)
	if ids, _ = observedIDs(t); len(ids) != 1 || !strings.HasPrefix(ids[0], changed.ID+"@") {
		t.Fatalf("two runners reporting the same descriptor = %v, want it once", ids)
	}
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var setup onboarding.Project
	hubfixture.Decode(t, response, &setup)
	if len(setup.ObservedPolicies[0].RunnerIDs) != 2 || setup.ObservedPolicies[0].Conflict {
		t.Fatalf("converged reports lost runner identities or remained conflicting: %+v", setup.ObservedPolicies)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, first.IdentityPath(), hubfixture.AdminToken, nil), http.StatusNoContent)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, second.IdentityPath(), hubfixture.AdminToken, nil), http.StatusNoContent)
	if ids, _ = observedIDs(t); len(ids) != 0 {
		t.Fatalf("removed runners retain actionable reports: %v", ids)
	}
	stale := f.Hub.Request(t, http.MethodPut, f.Base+"/onboarding/policy", hubfixture.AdminToken, policy.Change{ExpectedID: original.ID, ObservedPolicyID: changed.ID})
	hubfixture.RequireStatus(t, stale, http.StatusConflict)
	var refusal hubapi.APIErrorResponse
	hubfixture.Decode(t, stale, &refusal)
	if refusal.Code != "policy_mismatch" {
		t.Fatalf("withdrawn observation refusal = %+v, want policy_mismatch", refusal)
	}
}

func TestOnboardingReportedConfigurationDoesNotBlockRunner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		selected bool
		legacy   bool
	}{{"default project", false, false}, {"selected project", true, false}, {"legacy approval default project", false, true}, {"legacy approval selected project", true, true}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewNative(t, nil, "", "default project")
			target := f
			if test.selected {
				target = hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "selected project")
			}
			runner := hubfixture.PrepareRunner(t, target, runnerauth.Read, runnerauth.Heartbeat)
			runner.Enroll(t)
			client, err := hubclient.New(hubclient.Config{URL: "https://pending-policy.example.test", TokenSource: func() string { return runner.Redemption.Credential }, HTTPClient: &http.Client{Transport: policyAPITransport{handler: f.Hub.Handler()}}})
			if err != nil {
				t.Fatal(err)
			}
			scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
				OrganizationID: f.Project.OrganizationID, NativeProjects: map[string]tracker.ProjectID{"selected": target.Project.ID},
				Machine: hubclient.Machine{ID: runner.Binding.MachineID, Hostname: "policy-host", Capacity: 2, Version: "test"}, HeartbeatInterval: time.Second, LeaseTTL: time.Minute,
			})
			if err != nil {
				t.Fatal(err)
			}
			original := resolvedWorkflowPolicy(t, hubfixture.States(), strings.Repeat("a", 40), false)
			candidate := resolvedWorkflowPolicy(t, append(hubfixture.States(), policy.State{Name: "Merging", Dispatchable: true}, policy.State{Name: "Blocked"}), strings.Repeat("b", 40), false)
			if test.legacy {
				legacy, err := workflowconfig.ApplyNativePolicy(workflowconfig.Workflow{Config: workflowconfig.Default()}, original)
				if err != nil {
					t.Fatal(err)
				}
				legacy.Authored, legacy.DefinitionSources = nil, nil
				original, err = workflowconfig.ResolvePolicy(legacy)
				if err != nil {
					t.Fatal(err)
				}
			}
			hubfixture.ApprovePolicy(t, f.Hub, target.Base+"/policy", original)
			local, err := workflowconfig.ApplyNativePolicy(workflowconfig.Workflow{Config: workflowconfig.Default()}, candidate)
			if err != nil {
				t.Fatal(err)
			}
			source := &policy.RepositorySource{Repository: "acme/orders", Commit: strings.Repeat("b", 40)}
			check := func() error {
				resolved, err := scheduler.ResolveProjectWorkflow(t.Context(), "selected", local, source)
				if err != nil {
					return err
				}
				descriptor, err := workflowconfig.ResolvePolicy(resolved)
				if err != nil {
					return err
				}
				return scheduler.CheckProjectPolicyWithSource(t.Context(), "selected", "", descriptor, source)
			}
			if err := check(); err != nil {
				t.Fatalf("reported configuration blocked runner: %v", err)
			}
			read := func(base, token string) onboarding.Project {
				t.Helper()
				response := f.Hub.Request(t, http.MethodGet, base+"/onboarding", token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var setup onboarding.Project
				hubfixture.Decode(t, response, &setup)
				return setup
			}
			setup := read(target.Base, target.Token)
			if setup.Policy == nil || setup.Policy.Policy.ID != original.ID || len(setup.ObservedPolicies) != 1 {
				t.Fatalf("pending policy not offered alongside its approval: %+v", setup)
			}
			pending := setup.ObservedPolicies[0]
			offered := candidate
			offered.Configuration = nil
			if pending.Conflict || pending.PreviouslyApproved || pending.RunnerID != runner.Binding.RunnerID || !reflect.DeepEqual(pending.Policy, offered) {
				t.Fatalf("runner candidate cannot be approved exactly: %+v", pending)
			}
			if test.selected && len(read(f.Base, f.Token).ObservedPolicies) != 0 {
				t.Fatal("selected project's candidate leaked into the default project")
			}
			for _, invalid := range []struct {
				name   string
				change policy.Change
				status int
			}{
				{"unknown observation", policy.Change{ExpectedID: original.ID, ObservedPolicyID: "policy_" + strings.Repeat("f", 64)}, http.StatusUnprocessableEntity},
				{"stale approval", policy.Change{ObservedPolicyID: pending.Policy.ID}, http.StatusConflict},
				{"ambiguous input", policy.Change{ExpectedID: original.ID, ObservedPolicyID: pending.Policy.ID, Policy: pending.Policy}, http.StatusUnprocessableEntity},
			} {
				t.Run(invalid.name, func(t *testing.T) {
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, target.Base+"/onboarding/policy", hubfixture.AdminToken, invalid.change), invalid.status)
				})
			}
			change := policy.Change{ExpectedID: setup.Policy.Policy.ID, ObservedPolicyID: pending.Policy.ID}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, target.Base+"/onboarding/policy", runner.Redemption.Credential, change), http.StatusForbidden)
			if test.selected {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/onboarding/policy", hubfixture.AdminToken, change), http.StatusUnprocessableEntity)
			}
			for range 2 {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, target.Base+"/onboarding/policy", hubfixture.AdminToken, change), http.StatusOK)
			}
			if err := check(); err != nil {
				t.Fatalf("same runner cannot load the approved candidate: %v", err)
			}
			applied := read(target.Base, target.Token)
			if applied.Policy == nil || !reflect.DeepEqual(applied.Policy.Policy, offered) || len(applied.ObservedPolicies) != 0 {
				t.Fatalf("approval did not apply the reported descriptor: %+v", applied)
			}
		})
	}
}

func TestOnboardingRunnerLocalChecks(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "runner checks")
	f.ClearPolicy(t)
	other := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other checks")
	other.ClearPolicy(t)
	r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
	r.Enroll(t)
	mcp := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), hubfixture.AdminToken)
	path := f.Base + "/machines/" + string(r.Binding.MachineID) + "/heartbeat"
	for _, tt := range []struct {
		name, checkout, doctor, provider, setup, cause string
		valid                                          bool
	}{
		{"missing report", "", "", "", "", "", true},
		{"missing checkout", "failed", "pending", "pending", "", "", true},
		{"retired configuration", "passed", "pending", "pending", "", "", true},
		{"failed doctor", "passed", "failed", "passed", "", "", true},
		{"missing auth", "passed", "passed", "failed", "", "", true},
		{"checkout timeout", "failed", "pending", "pending", "failed", "context deadline exceeded", true},
		{"checkout auth", "failed", "pending", "pending", "failed", "authentication failed", true},
		{"checkout missing repository", "failed", "pending", "pending", "failed", "repository not found", true},
		{"success", "passed", "passed", "passed", "", "", true},
		{"failed setup", "passed", "passed", "passed", "failed", "", true},
		{"repaired setup", "passed", "passed", "passed", "passed", "", true},
		{"reject setup output", "passed", "passed", "passed", "secret-token", "", false},
		{"reject command output", "passed", "secret-token", "passed", "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checks := runnerauth.LocalChecks{Checkout: tt.checkout, Doctor: tt.doctor, Provider: tt.provider, ProviderKinds: []string{"codex"}, Setup: tt.setup}
			if tt.name == "retired configuration" {
				checks.Configuration = "failed"
				checks.ConfigurationMessage = "intake: retired configuration key; server.port: retired configuration key"
				checks.ConfigurationFix = "Run detent config migrate detent.yaml"
			}
			body := map[string]any{"display_name": "Runner", "capacity": 1, "version": "test"}
			if tt.cause != "" {
				checks.CheckoutMessage = "Cannot clone repository: " + tt.cause
				checks.CheckoutFix = "Check the reported repository failure"
				problem := runnerauth.NewProblem("settings_invalid")
				problem.ProjectID, problem.Subject = string(f.Project.ID), "checkout"
				problem.Message, problem.FixHint = checks.CheckoutMessage, checks.CheckoutFix
				problem.ErrorOutput = "git exited with status 128\n" + tt.cause
				body["problems"] = []runnerauth.Problem{problem}
			}
			if tt.checkout != "" {
				body["local_checks"] = checks
			}
			response := f.Hub.Request(t, http.MethodPost, path, r.Redemption.Credential, body)
			expected := http.StatusOK
			if !tt.valid {
				expected = http.StatusUnprocessableEntity
			}
			hubfixture.RequireStatus(t, response, expected)
			response = f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var setup onboarding.Project
			hubfixture.Decode(t, response, &setup)
			executionState := "ready"
			if tt.cause != "" {
				if setup.Runners[0].Runner.ConnectionHealth != "online" {
					t.Fatalf("checkout failure took runner offline: %+v", setup.Runners[0])
				}
			}
			if setup.Policy != nil || setup.Steps[0].State != executionState {
				t.Fatalf("enrollment lost runner health: %+v", setup)
			}
			if tt.valid && tt.checkout != "" && (setup.Runners[0].LocalChecks == nil || setup.Runners[0].LocalChecks.Doctor != tt.doctor || setup.Runners[0].LocalChecks.Setup != tt.setup || setup.Runners[0].LocalChecks.ObservedAt.IsZero()) {
				t.Fatalf("report=%+v", setup)
			}
			if tt.name == "retired configuration" && (setup.Runners[0].LocalChecks.ConfigurationMessage != checks.ConfigurationMessage || setup.Runners[0].LocalChecks.ConfigurationFix != checks.ConfigurationFix) {
				t.Fatalf("lost configuration guidance: %+v", setup.Runners[0])
			}
			if tt.valid && (setup.Steps[2].State == "ready") != (tt.checkout != "" && checks.Passed() && setup.Policy != nil) {
				t.Fatalf("local validation forged success or lost passed evidence: %+v", setup)
			}
			if tt.cause != "" {
				if setup.Runners[0].LocalChecks.CheckoutMessage != checks.CheckoutMessage || setup.Runners[0].LocalChecks.CheckoutFix != checks.CheckoutFix {
					t.Fatalf("onboarding lost checkout guidance: %+v", setup.Runners[0])
				}
				raw := hubfixture.MCPData(t, mcp("tools/call", operatortool.ListRunnerRouting, map[string]any{"project_id": string(f.Project.ID)}), false)
				var envelope struct {
					Data struct {
						Runners []runnerauth.Runner `json:"runners"`
					} `json:"data"`
				}
				if err := json.Unmarshal(raw, &envelope); err != nil {
					t.Fatal(err)
				}
				if len(envelope.Data.Runners) != 1 || !slices.ContainsFunc(envelope.Data.Runners[0].Problems, func(p runnerauth.Problem) bool {
					return p.ProjectID == string(f.Project.ID) && p.Subject == "checkout" && p.Message == checks.CheckoutMessage && strings.Contains(p.ErrorOutput, "128\n"+tt.cause)
				}) {
					t.Fatalf("routing lost checkout cause: %s", raw)
				}
			}
			if tt.checkout == "" && setup.Runners[0].LocalChecks != nil {
				t.Fatal("missing report became diagnostic evidence")
			}
			if strings.Contains(response.Body.String(), r.Redemption.Credential) || strings.Contains(response.Body.String(), "secret-token") {
				t.Fatal("sensitive report exposed")
			}
			response = f.Hub.Request(t, http.MethodGet, other.Base+"/onboarding", other.Token, nil)
			hubfixture.Decode(t, response, &setup)
			if len(setup.Runners) != 0 {
				t.Fatal("runner checks leaked to another project")
			}
		})
	}
}

func TestNativeSharedConfigurationAcrossRunners(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "shared policy")
	httpClient := &http.Client{Transport: policyAPITransport{handler: f.Hub.Handler()}}
	makeRunner := func(host string, planning, validator, promotion bool) (*hubclient.Scheduler, workflowconfig.Workflow, *hubclient.NativeClient) {
		t.Helper()
		r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat, runnerauth.Claim)
		r.Redemption.DisplayName, r.Redemption.Hostname = host, host
		r.Enroll(t)
		client, err := hubclient.New(hubclient.Config{URL: "https://shared-policy.example.test", TokenSource: func() string { return r.Redemption.Credential }, HTTPClient: httpClient})
		if err != nil {
			t.Fatal(err)
		}
		native, err := client.Native(f.Project.OrganizationID, f.Project.ID)
		if err != nil {
			t.Fatal(err)
		}
		scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			OrganizationID: f.Project.OrganizationID, NativeProjects: map[string]tracker.ProjectID{"shared": f.Project.ID},
			Machine: hubclient.Machine{ID: r.Binding.MachineID, Hostname: host, Capacity: 2, Version: "test"}, HeartbeatInterval: time.Second, LeaseTTL: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		workflow, err := workflowconfig.ParseWorkflow([]byte(fmt.Sprintf("---\ntracker:\n  kind: hub_native\n  api_key: %s-credential\nworkspace:\n  root: %s/worktrees\nworker:\n  ssh_hosts: [local]\nhooks:\n  runner_setup: %s/setup.sh\n  before_run: %s/isolate.sh\nplan:\n  enabled: %t\ngate:\n  run: true\n  validator:\n    enabled: %t\nagent:\n  auto_promote:\n    enabled: %t\n---\nImplement the issue and preserve explicit human review holds.\n", host, host, host, host, planning, validator, promotion)))
		if err != nil {
			t.Fatal(err)
		}
		workflow.Config.Plan.Enabled, workflow.Config.Gate.Validator.Enabled, workflow.Config.Agent.AutoPromote.Enabled = planning, validator, promotion
		workflow.Config.Gate.Run = "true"
		workflow.Config.Agent.MaxConcurrentAgents = len(host)
		return scheduler, workflow, native
	}
	pro, proWorkflow, proClient := makeRunner("MacBook Pro", true, true, false)
	air, airWorkflow, airClient := makeRunner("MacBook Air", false, false, true)
	descriptors := make([]policy.Descriptor, 2)
	for i, runner := range []*hubclient.Scheduler{pro, air} {
		workflow := []workflowconfig.Workflow{proWorkflow, airWorkflow}[i]
		descriptor, err := workflowconfig.ResolvePolicy(workflow)
		if err != nil {
			t.Fatal(err)
		}
		descriptors[i] = descriptor
		if err := runner.CheckProjectPolicy(t.Context(), "shared", "", descriptor); err != nil {
			t.Fatalf("runner configuration report required approval: %v", err)
		}
	}
	read := func() onboarding.Project {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var setup onboarding.Project
		hubfixture.Decode(t, response, &setup)
		return setup
	}
	pending := read()
	if pending.Policy == nil || pending.Policy.Policy.ID != hubfixture.Policy().ID || len(pending.ObservedPolicies) != 2 {
		t.Fatalf("runner configuration reports changed approval without a human: %+v", pending)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/policy", hubfixture.AdminToken, policy.Change{ExpectedID: hubfixture.Policy().ID, ObservedPolicyID: descriptors[0].ID}), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/policy", hubfixture.AdminToken, policy.Change{ExpectedID: descriptors[0].ID, ObservedPolicyID: descriptors[1].ID}), http.StatusOK)
	initial := read()
	if initial.Policy == nil || initial.Policy.Policy.ID != descriptors[1].ID {
		t.Fatalf("latest runner configuration was not selected: %+v", initial.Policy)
	}
	if len(initial.ObservedPolicies) != 1 || initial.ObservedPolicies[0].Policy.ID != descriptors[0].ID || !initial.ObservedPolicies[0].PreviouslyApproved || !initial.ObservedPolicies[0].Conflict {
		t.Fatalf("historical conflicting report lost its provenance: %+v", initial.ObservedPolicies)
	}
	combined, err := workflowconfig.ParseWorkflowOverlay(proWorkflow.DefinitionSources.Workflow, []byte("---\nagent:\n  auto_promote:\n    enabled: true\n---\n"), "operator-approved.local.md")
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := workflowconfig.ResolvePolicy(combined)
	if err != nil {
		t.Fatal(err)
	}
	if err := pro.CheckProjectPolicy(t.Context(), "shared", "", descriptor); err != nil {
		t.Fatal(err)
	}
	if current := read(); current.Policy == nil || current.Policy.Policy.ID != descriptors[1].ID {
		t.Fatalf("combined runner report changed approval without a human: %+v", current.Policy)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/policy", hubfixture.AdminToken, policy.Change{ExpectedID: descriptors[1].ID, ObservedPolicyID: descriptor.ID}), http.StatusOK)
	for i, runner := range []*hubclient.Scheduler{pro, air} {
		local := []workflowconfig.Workflow{proWorkflow, airWorkflow}[i]
		resolved, err := runner.ResolveProjectWorkflow(t.Context(), "shared", local, nil)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := workflowconfig.ResolvePolicy(resolved)
		if err != nil {
			t.Fatal(err)
		}
		if err := runner.CheckProjectPolicy(t.Context(), "shared", "", actual); err != nil {
			t.Fatal(err)
		}
		if err := actual.Match(descriptor); err != nil {
			t.Fatal(err)
		}
		if !resolved.Config.Plan.Enabled || !resolved.Config.Gate.Validator.Enabled || !resolved.Config.Agent.AutoPromote.Enabled {
			t.Fatal("shared combined gates did not reach both runners")
		}
		if resolved.Config.Workspace.Root != local.Config.Workspace.Root || resolved.Config.Hooks != local.Config.Hooks || resolved.Config.Tracker.APIKey != local.Config.Tracker.APIKey || resolved.Config.Agent.MaxConcurrentAgents != local.Config.Agent.MaxConcurrentAgents {
			t.Fatal("shared definition replaced host configuration")
		}
	}
	for i, client := range []*hubclient.NativeClient{proClient, airClient} {
		approval, err := client.ProjectPolicy(t.Context())
		if err != nil || approval.Policy.ID != descriptor.ID {
			t.Fatalf("runner approval = %+v, %v", approval, err)
		}
		inspected, err := client.ResolveProjectWorkflow(t.Context(), []workflowconfig.Workflow{proWorkflow, airWorkflow}[i], nil)
		if err != nil {
			t.Fatal(err)
		}
		actual, err := workflowconfig.ResolvePolicy(inspected)
		if err != nil || actual.Match(descriptor) != nil {
			t.Fatalf("authenticated inspection differs from runtime: %+v, %v", actual, err)
		}
	}
	if setup := read(); len(setup.ObservedPolicies) != 0 {
		t.Fatalf("converged runners retain stale mismatch reports: %+v", setup.ObservedPolicies)
	}
	if os.Getenv("DETENT_POLICY_CAPTURE") != "" {
		evidence := map[string]onboarding.Project{"conflict": initial, "resolved": read()}
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(os.TempDir(), "native-policy-evidence.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunnerFirstOnboardingSteps(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                      string
		runner, repository, checks, config, files bool
		states                                    []string
	}{
		{name: "no runner", states: []string{"action_required", "action_required", "action_required", "action_required"}},
		{name: "routed runner without checkout", runner: true, states: []string{"ready", "action_required", "action_required", "action_required"}},
		{name: "verified checkout without config", runner: true, repository: true, checks: true, states: []string{"ready", "ready", "action_required", "action_required"}},
		{name: "all checks passed", runner: true, repository: true, checks: true, config: true, states: []string{"ready", "ready", "ready", "action_required"}},
		{name: "run files saved", runner: true, repository: true, checks: true, config: true, files: true, states: []string{"ready", "ready", "ready", "ready"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := hubfixture.NewNative(t, nil, "", "runner-first")
			if !test.config {
				f.ClearPolicy(t)
			}
			if test.repository {
				updateOnboardingFixtureProject(t, f.Hub, f.Project.OrganizationID, f.Project.ID, func(project *projectstore.Record) {
					project.Settings.CheckoutRepository = "example-org/example-project"
				})
			}
			if test.runner {
				r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
				r.Enroll(t)
				if test.checks {
					checks := runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed"}
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{"display_name": "Runner", "capacity": 2, "version": "test", "local_checks": checks, "checkout_repository": "example-org/example-project"}), http.StatusOK)
				}
			}
			if test.files {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/onboarding", f.Token, map[string]any{"idempotency_key": "run-files", "progress": onboarding.Progress{Repository: "existing", Doctor: true, Provider: true, Artifacts: "local"}}), http.StatusOK)
			}
			response := f.Hub.Request(t, http.MethodGet, f.Base+"/onboarding", f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var setup onboarding.Project
			hubfixture.Decode(t, response, &setup)
			if len(setup.Steps) != 3 {
				t.Fatalf("steps = %+v", setup.Steps)
			}
			for index, name := range []string{"Runner", "Repository", "Checkout"} {
				if setup.Steps[index].Name != name || setup.Steps[index].State != test.states[index] {
					t.Fatalf("steps = %+v", setup.Steps)
				}
			}
			wantReady := test.states[0] == "ready" && test.states[1] == "ready" && test.states[2] == "ready"
			if setup.Ready != wantReady {
				t.Fatalf("ready = %t, want %t", setup.Ready, wantReady)
			}
		})
	}
}

func createAdminToken(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, name string) string {
	t.Helper()
	token := hubapi.NewID("admin_token")
	now := h.Now().UTC().Truncate(time.Microsecond)
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: organization, ID: hubapi.NewID("credential"), Name: name,
			Hash: apikey.HashToken(token), Scope: "admin", KeyScope: "admin", ProjectAccess: "all",
			Kind: "service", CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func createHostedScopedKey(t *testing.T, f *hubfixture.Hosted, user hubfixture.HostedUser, name string, projects []tracker.ProjectID) string {
	t.Helper()
	token := hubapi.NewID("scoped_key")
	id := hubapi.NewID("token")
	now := f.Now().UTC().Truncate(time.Microsecond)
	expiry := now.Add(time.Hour)
	if err := f.Repository.WriteTenant(t.Context(), f.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), user.Identity.Subject)
		if err != nil {
			return err
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: f.Primary, ID: id, Name: name, Hash: apikey.HashToken(token),
			Scope: "operator", NativeOnly: true, UserID: user.Identity.Subject, MembershipID: member.MembershipID,
			KeyScope: string(apikey.ScopeWrite), Kind: "personal", ProjectAccess: string(hubapi.HostedProjectsSelected),
			ExpiresAt: &expiry, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		for _, project := range projects {
			if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Primary, TokenID: id, ProjectID: project}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func seedHostedProjectPolicy(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, projectID tracker.ProjectID) {
	t.Helper()
	hubtest.Policy(t, h.Repository, h.Config.RunDetails, tracker.NativeProject{OrganizationID: organization, ID: projectID}, hubtest.PolicyOptions{})
}

func newArtifactHosted(t *testing.T) *hubfixture.Hosted {
	t.Helper()
	cfg := hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider())
	plans := hostedplans.PilotPlans()
	cfg.Hosted.OrganizationID = artifact.NewID("org")
	cfg.Hosted.WorkOSOrganizationID = "provider_" + cfg.Hosted.OrganizationID
	cfg.Hosted.Plans = &plans
	cfg.Hosted.PublicURL = "http://127.0.0.1:7777"
	f := hubfixture.OpenHosted(t, cfg)
	project := f.SeedProject(t, tracker.ProjectID(artifact.NewID("prj")), "Artifact project")
	f.Project, f.Base = project.ID, hubfixture.ProjectBase(f.Primary, project.ID)
	return f
}

func seedHostedArtifact(t *testing.T, f *hubfixture.Hosted) artifact.Reference {
	t.Helper()
	now := f.Now().UTC().Truncate(time.Microsecond)
	org := f.Primary
	seeder := f.User(t, "artifact-seeder", "owner", "seeder@example.test", "write", "")
	created := f.Request(t, seeder, http.MethodPost, f.Base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "artifact-item"}, Title: "Artifact item", Body: hubfixture.IssueContractSections, State: "Todo"})
	hubfixture.RequireStatus(t, created, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, created, &issue)
	item := issue.WorkItemID
	publisher := "artifact-publisher-token"
	binding := artifact.Binding{ServiceID: artifact.NewID("service"), Origin: "https://artifacts.example.test", Mode: "customer", PublisherTokenID: "artifact-publisher"}
	ref := artifact.Reference{SchemaVersion: 1, Scope: artifact.Scope{OrganizationID: string(org), ProjectID: string(f.Project), WorkItemID: string(item), RunID: artifact.NewID("run"), AttemptID: artifact.NewID("attempt")}, ServiceID: binding.ServiceID, ArtifactID: artifact.NewID("artifact"), ManifestID: artifact.NewID("manifest"), Revision: 1, SHA256: artifact.Digest([]byte("manifest")), Kind: "log", State: "partial", Availability: "available", Bytes: 100, Objects: 1, ExpiresAt: now.Add(time.Hour), ObservedAt: now}
	if err := ref.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := f.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: org, ID: binding.PublisherTokenID, Name: "Example publisher", Hash: apikey.HashToken(publisher), Scope: "worker", NativeOnly: true, ProjectAccess: "selected", Kind: "service", CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: binding.PublisherTokenID, ProjectID: f.Project}); err != nil {
			return err
		}
		if err := w.BindArtifactService(t.Context(), f.Project, binding); err != nil {
			return err
		}
		_, err := w.AppendArtifactReference(t.Context(), ref)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return ref
}

type browserOnboardingFixture struct {
	*hubfixture.Hosted
	server         *httptest.Server
	project        string
	privateProject string
	cookies        map[string]*http.Cookie
	stop           chan struct{}
}

func newBrowserOnboardingFixture(t *testing.T) *browserOnboardingFixture {
	t.Helper()
	provider := hubfixture.NewHostedProvider()
	plans := hostedplans.PilotPlans()
	stop := make(chan struct{})
	f := &browserOnboardingFixture{cookies: map[string]*http.Cookie{}, stop: stop}
	var handler http.Handler
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__preview/stop" {
			select {
			case <-stop:
			default:
				close(stop)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	hosted := hubfixture.OpenHosted(t, hubserver.Config{Hosted: &hostedplans.HostedConfig{
		Plans: &plans, OrganizationID: "org_browser_preview", WorkOSOrganizationID: "provider_org_browser_preview",
		BootstrapSubject: "user_owner", PublicURL: server.URL, Provider: provider,
	}})
	handler = hosted.Handler()
	f.Hosted = hosted
	f.server = server
	viewers := map[string]hubfixture.HostedUser{}
	for _, account := range []struct {
		name, role string
		write      bool
	}{{"owner", "owner", true}, {"viewer", "viewer", false}} {
		identity := hosted.Identity("user_"+account.name, account.name+"@example.test", hosted.Config.Hosted.WorkOSOrganizationID, "")
		identity.Hosted.SessionID = "session_" + account.name
		membership, err := provider.CreateMembership(t.Context(), identity.Subject, identity.Hosted.OrganizationID, account.role)
		if err != nil {
			t.Fatal(err)
		}
		hosted.AddMember(t, identity, membership)
		user := hubfixture.HostedUser{Identity: identity, Token: hosted.Session(t, identity)}
		viewers[account.name] = user
		f.cookies[account.name] = &http.Cookie{Name: hubfixture.HostedCookie, Value: user.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}
	}
	f.project = f.createProject(t, "Browser collaboration")
	f.privateProject = f.createProject(t, "Owner private project")
	hosted.Grant(t, viewers["viewer"], tracker.ProjectID(f.project), false, false)
	return f
}

func (f *browserOnboardingFixture) setupRequest(t *testing.T, account, method, path string, value any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, f.server.URL+path, strings.NewReader(string(raw))).WithContext(t.Context())
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", f.server.URL)
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
		request.Header.Set("X-CSRF-Token", hubfixture.HostedCSRF(cookie.Value))
	}
	response := httptest.NewRecorder()
	f.Handler().ServeHTTP(response, request)
	return response
}

func (f *browserOnboardingFixture) page(t *testing.T, account, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, f.server.URL+path, nil).WithContext(t.Context())
	if cookie := f.cookies[account]; cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	f.Handler().ServeHTTP(response, request)
	return response
}

func (f *browserOnboardingFixture) createProject(t *testing.T, name string) string {
	t.Helper()
	cookie := f.cookies["owner"]
	values := url.Values{"name": {name}, "grant_access": {"true"}, "csrf": {hubfixture.HostedCSRF(cookie.Value)}}
	request := httptest.NewRequest(http.MethodPost, f.server.URL+"/projects", strings.NewReader(values.Encode())).WithContext(t.Context())
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", f.server.URL)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	f.Handler().ServeHTTP(response, request)
	hubfixture.RequireStatus(t, response, http.StatusSeeOther)
	project := strings.TrimPrefix(response.Header().Get("Location"), "/projects/")
	if !strings.HasPrefix(project, "prj_") {
		t.Fatal("project form returned an invalid project location")
	}
	seedHostedProjectPolicy(t, f.Hub, f.Primary, tracker.ProjectID(project))
	if err := f.Repository.WriteTenant(t.Context(), f.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), tracker.ProjectID(project))
		if err != nil {
			return err
		}
		record.Settings.DuplicateChallenge = false
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return project
}

func seedOnboardingBrowserJourney(t *testing.T) *browserOnboardingFixture {
	t.Helper()
	f := newBrowserOnboardingFixture(t)
	organization := "/api/v2/organizations/" + f.Config.Hosted.OrganizationID
	base := organization + "/projects/" + f.project
	descriptor := hubfixture.Policy()
	descriptor.Gates.Kind, descriptor.Gates.AutomatedReview = "human_review", ""
	descriptor = descriptor.WithID()
	hubfixture.RequireStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/onboarding/policy", policy.Change{ExpectedID: hubfixture.Policy().ID, Policy: descriptor}), http.StatusOK)
	automatic := hubfixture.Policy()
	automatic.Gates.AutoPromote = true
	automatic.Requirements.RequiredTags = []string{"gpu"}
	automatic = automatic.WithID()
	hubfixture.RequireStatus(t, f.setupRequest(t, "owner", http.MethodPut, organization+"/projects/"+f.privateProject+"/onboarding/policy", policy.Change{ExpectedID: hubfixture.Policy().ID, Policy: automatic}), http.StatusOK)
	binding := runnerauth.NewBinding()
	enrollmentRequest := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{tracker.ProjectID(f.project), tracker.ProjectID(f.privateProject)}, Operations: []string{runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, TTLSeconds: 900}
	response := f.setupRequest(t, "owner", http.MethodPost, organization+"/runner-enrollments", enrollmentRequest)
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var enrollment runnerauth.Enrollment
	hubfixture.Decode(t, response, &enrollment)
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	redemption := runnerauth.Redemption{BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, Binding: binding, Credential: credential, Hostname: "customer-build-host", DisplayName: "Customer build runner", Capacity: 2, Version: "test", OS: "linux", Architecture: "amd64"}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, organization+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
	hubfixture.RequireStatus(t, f.setupRequest(t, "owner", http.MethodPut, base+"/onboarding", map[string]any{"idempotency_key": "ready", "progress": onboarding.Progress{Repository: "existing", Doctor: true, Provider: true, Artifacts: "local"}}), http.StatusOK)
	response = f.setupRequest(t, "owner", http.MethodPost, base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "first-run"}, Title: "First native run", Body: hubfixture.IssueContractSections, State: "Todo"})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	hubfixture.ReportRunnerCapacity(t, f.Hub, base, credential, binding.MachineID, redemption.DisplayName, redemption.BackendIsolation, redemption.Capacity)
	response = f.Hub.Request(t, http.MethodPost, base+"/claims", credential, tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: binding.MachineID, SessionID: "first-run", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	start := hubfixture.StartedEvent(lease)
	finish := start
	finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "finish", 2, "succeeded"
	for _, event := range []tracker.NativeRunEvent{start, finish} {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, base+"/work-items/"+string(issue.WorkItemID)+"/events", credential, event), http.StatusOK)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, base+"/leases/"+string(lease.ID)+"/release", credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	return f
}

func resolvedWorkflowPolicy(t *testing.T, states []policy.State, revision string, promotion bool) policy.Descriptor {
	t.Helper()
	if !slices.ContainsFunc(states, func(state policy.State) bool { return state.Name == "Blocked" }) {
		states = append(slices.Clone(states), policy.State{Name: "Blocked"})
	}
	lanes := []workflowconfig.Lane{}
	transitions := map[string][]string{}
	for _, state := range states {
		role := workflowconfig.LaneHolding
		if state.Terminal {
			role = workflowconfig.LaneTerminal
		} else if state.Dispatchable {
			role = workflowconfig.LaneActive
		}
		lanes = append(lanes, workflowconfig.Lane{Name: state.Name, Role: role})
		transitions[state.Name] = state.Transitions
	}
	raw, err := yaml.Marshal(map[string]any{
		"schema":  1,
		"tracker": map[string]any{"kind": "hub_native", "repository": "example-org/example-project", "lanes": lanes},
		"gate":    map[string]any{"run": "true"},
		"plan":    map[string]any{"enabled": false},
		"agent":   map[string]any{"auto_promote": map[string]any{"enabled": promotion}},
		"server":  map[string]any{"kanban": map[string]any{"allowed_transitions": transitions}},
	})
	if err != nil {
		t.Fatal(err)
	}
	workflow, err := workflowconfig.ParseProjectDefinition(workflowconfig.ProjectDefinitionSources{
		Workflow: []byte("Implement the assigned issue."), Config: raw, HasConfig: true, ConfigPath: "detent.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	workflow.Definition.Revision = revision
	descriptor, err := workflowconfig.ResolvePolicy(workflow)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err = workflowconfig.ResolveSharedPolicy(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func createOnboardingFixtureProject(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, template, id tracker.ProjectID, name, profile string) {
	t.Helper()
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		source, err := w.ProjectRecord(t.Context(), template)
		if err != nil {
			return err
		}
		_, err = w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: id, Name: name, Profile: profile, RequireDependencies: source.Core.RequireDependencies}, States: source.States})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func updateOnboardingFixtureProject(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, id tracker.ProjectID, mutate func(*projectstore.Record)) projectstore.Record {
	t.Helper()
	var stored projectstore.Record
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), id)
		if err != nil {
			return err
		}
		mutate(&project)
		stored, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return stored
}
