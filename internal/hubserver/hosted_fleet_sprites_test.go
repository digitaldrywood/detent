package hubserver

import (
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestHostedFleetSprites(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		status       string
		known        bool
		token        bool
		hidden       bool
		wakeFailure  bool
		oldFailure   bool
		organization string
		wantHealth   string
		wantSprite   bool
		wantCalls    int
	}{
		{name: "warm Sprite", status: "warm", known: true, token: true, wantHealth: "asleep", wantSprite: true, wantCalls: 1},
		{name: "cold Sprite", status: "cold", known: true, token: true, wantHealth: "asleep", wantSprite: true, wantCalls: 1},
		{name: "ordinary host sharing a Sprite name", status: "warm", token: true, wantHealth: "offline"},
		{name: "running Sprite with missing heartbeat", status: "running", known: true, token: true, wantHealth: "needs_attention", wantSprite: true, wantCalls: 1},
		{name: "missing token", known: true, wantHealth: "needs_attention", wantSprite: true},
		{name: "hidden project token", known: true, token: true, hidden: true, wantHealth: "needs_attention", wantSprite: true},
		{name: "ordinary offline host", wantHealth: "offline"},
		{name: "known Sprite cannot be found", known: true, token: true, status: "missing", wantHealth: "needs_attention", wantSprite: true, wantCalls: 1},
		{name: "provider redirect", known: true, token: true, status: "redirect", wantHealth: "needs_attention", wantSprite: true, wantCalls: 1},
		{name: "provider reports another organization", known: true, token: true, status: "warm", organization: "other", wantHealth: "needs_attention", wantSprite: true, wantCalls: 1},
		{name: "failed wake", known: true, token: true, status: "warm", wakeFailure: true, wantHealth: "needs_attention", wantSprite: true, wantCalls: 1},
		{name: "heartbeat supersedes wake failure", known: true, token: true, status: "warm", oldFailure: true, wantHealth: "asleep", wantSprite: true, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			organization := tt.organization
			if organization == "" {
				organization = "detent-test"
			}
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.Header.Get("Authorization") != "Bearer "+spritesSecretSentinel {
					t.Fatal("provider read did not use the selected project token")
				}
				if request.Method == http.MethodPost {
					return spritesTestResponse("", http.StatusServiceUnavailable), nil
				}
				calls++
				if request.Method != http.MethodGet || request.URL.String() != "https://api.sprites.dev/v1/sprites/customer-host" {
					t.Fatalf("unexpected provider request: %s %s", request.Method, request.URL)
				}
				if tt.status == "missing" {
					return spritesTestResponse("", http.StatusNotFound), nil
				}
				if tt.status == "redirect" {
					response := spritesTestResponse("", http.StatusFound)
					response.Header.Set("Location", "https://other.example.test/secret")
					return response, nil
				}
				return spritesTestResponse(`{"name":"customer-host","organization":"`+organization+`","status":"`+tt.status+`"}`, http.StatusOK), nil
			})}
			f, scope, runners := newSpriteWakeFixture(t, client, tt.token, 3*time.Minute, "customer-host")
			name := ""
			if tt.known {
				name = "customer-host"
			}
			spriteFixtureExec(t, f, "UPDATE machines SET sprite_name=$1 WHERE organization_id=$2 AND id=$3", name, scope.Organization, runners[0].binding.MachineID)
			if tt.wakeFailure {
				state := ""
				for _, candidate := range f.project.States {
					if candidate.Dispatchable && !candidate.Terminal {
						state = candidate.Name
						break
					}
				}
				if _, err := f.service.projectSpriteOps().WakeSpriteRunners(t.Context(), scope, state); err != nil {
					t.Fatal(err)
				}
			}
			if tt.oldFailure {
				spriteFixtureExec(t, f, "UPDATE machines SET sprite_wake_failed_at=$1 WHERE organization_id=$2 AND id=$3", f.service.config.Clock().Add(-5*time.Minute), scope.Organization, runners[0].binding.MachineID)
			}
			projects := []appBootstrapProject{}
			if !tt.hidden {
				projects = append(projects, appBootstrapProject{ID: string(scope.Project)})
			}
			fleet, _, err := f.service.readHostedFleetSnapshotTenant(t.Context(), scope.Credential, projects, "", f.service.config.Clock())
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, candidate := range fleet.Runners {
				if candidate.ID != runners[0].binding.RunnerID {
					continue
				}
				listed = true
				if candidate.Health != tt.wantHealth || (candidate.Sprite != nil) != tt.wantSprite || calls != tt.wantCalls {
					t.Fatalf("health=%q sprite=%+v provider calls=%d; want %q sprite=%t calls=%d", candidate.Health, candidate.Sprite, calls, tt.wantHealth, tt.wantSprite, tt.wantCalls)
				}
				if tt.wakeFailure && !candidate.Sprite.WakeFailed {
					t.Fatal("failed provider wake was not preserved in the fleet read")
				}
				wantOrg := ""
				if tt.known && tt.token && !tt.hidden && tt.status != "missing" && tt.status != "redirect" && tt.organization == "" {
					wantOrg = "detent-test"
				}
				if candidate.Sprite != nil && candidate.Sprite.Organization != wantOrg {
					t.Fatalf("sprite organization = %q, want %q", candidate.Sprite.Organization, wantOrg)
				}
			}
			if !listed {
				t.Fatalf("fleet view omitted the runner: %+v", fleet.Runners)
			}
			if calls > 0 {
				var auditUses int
				if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT count(*) FROM project_secret_audit WHERE organization_id=$1 AND project_id=$2 AND actor=$3 AND event='use'", scope.Organization, scope.Project, scope.Credential.ID).Scan(&auditUses); err != nil || auditUses < calls {
					t.Fatalf("provider reads were not attributed to the fleet reader: %d, %v", auditUses, err)
				}
			}
		})
	}
}

func TestHostedFleetSpriteOrganizationSelection(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		managedOrg string
		secondOrg  string
		wantOrg    string
	}{
		{name: "managed member prefers stored provider organization over conflicting project tokens", managedOrg: "managed-org", secondOrg: "other-org", wantOrg: "managed-org"},
		{name: "online unmanaged Sprite omits organization when visible project tokens disagree", secondOrg: "other-org", wantOrg: ""},
		{name: "online unmanaged Sprite publishes organization when visible project tokens agree", secondOrg: "detent-test", wantOrg: "detent-test"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, scope, runners := newSpriteWakeFixture(t, nil, true, 0, "customer-host")
			second := newNativeFixture(t, f.service, f.project.OrganizationID, "second")
			spriteFixtureExec(t, f, "UPDATE runner_identities SET scope='organization' WHERE organization_id=$1 AND runner_id=$2", scope.Organization, runners[0].binding.RunnerID)
			spriteFixtureExec(t, f, "UPDATE machines SET sprite_name=$1 WHERE organization_id=$2 AND id=$3", "customer-host", scope.Organization, runners[0].binding.MachineID)
			if tt.managedOrg != "" {
				createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{
					Name:                 "customer-host",
					ProviderOrganization: tt.managedOrg,
					EnrollmentID:         runners[0].enrollment.ID,
					State:                "enrolled",
				})
			}
			envelope, err := f.service.config.SecretKeys.Seal([]byte(spritesSecretSentinel), secretAAD(string(scope.Organization), string(second.project.ID), flySpritesToken))
			if err != nil {
				t.Fatal(err)
			}
			now := f.service.config.Clock()
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				return w.StoreAccessSecret(t.Context(), accessstore.Secret{
					OrganizationID:   scope.Organization,
					ProjectID:        second.project.ID,
					Kind:             flySpritesToken,
					OrganizationSlug: tt.secondOrg,
					Envelope:         envelope,
					UpdatedAt:        now,
				}, accessstore.SecretAudit{
					OrganizationID: scope.Organization,
					ProjectID:      second.project.ID,
					Kind:           flySpritesToken,
					Actor:          "fixture",
					Event:          "set",
					KeyVersion:     envelope.Version,
					RecordedAt:     now,
				})
			})
			projects := []appBootstrapProject{{ID: string(scope.Project)}, {ID: string(second.project.ID)}}
			fleet, _, err := f.service.readHostedFleetSnapshotTenant(t.Context(), scope.Credential, projects, "", now)
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range fleet.Runners {
				if candidate.ID != runners[0].binding.RunnerID {
					continue
				}
				if candidate.Sprite == nil || candidate.Sprite.Organization != tt.wantOrg {
					t.Fatalf("sprite=%+v, want organization %q", candidate.Sprite, tt.wantOrg)
				}
				return
			}
			t.Fatalf("runner %s missing from fleet snapshot", runners[0].binding.RunnerID)
		})
	}
}

func TestHostedFleetSpriteMissingExecutablePreservesGrantFilter(t *testing.T) {
	t.Parallel()
	f, scope, runners := newSpriteWakeFixture(t, nil, false, 0, "customer-host")
	r := runners[0]
	spriteFixtureExec(t, f, "UPDATE machines SET sprite_name=$1 WHERE organization_id=$2 AND id=$3", "customer-host", scope.Organization, r.binding.MachineID)

	projectID := string(scope.Project)
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, map[string]any{
		"display_name":      "customer-host",
		"capacity":          1,
		"version":           "test",
		"os":                "linux",
		"architecture":      "amd64",
		"protocol_major":    2,
		"backend_isolation": r.redemption.BackendIsolation,
		"local_checks": &runnerauth.LocalChecks{
			Checkout:      "passed",
			Configuration: "passed",
			Doctor:        "passed",
			Provider:      "failed",
			ProviderKinds: []string{"claude_code"},
			BackendSignIn: []runnerauth.BackendSignIn{{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}},
		},
		"problems": []runnerauth.Problem{{
			Code:       "backend_missing",
			ProjectID:  projectID,
			Subject:    projectID + "/design",
			Check:      "claude --version",
			Message:    "A configured agent backend is unavailable.",
			FixHint:    "Install the configured backend and verify its command can run on the runner.",
			FixCommand: "npm install -g @anthropic-ai/claude-code",
		}},
	})
	requireNativeStatus(t, response, http.StatusOK)

	for _, tc := range []struct {
		name        string
		projects    []appBootstrapProject
		wantInstall bool
	}{
		{name: "granted project sees install action and no login action", projects: []appBootstrapProject{{ID: projectID}}, wantInstall: true},
		{name: "ungranted caller hides project install action", projects: nil, wantInstall: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fleet, _, err := f.service.readHostedFleetSnapshotTenant(t.Context(), scope.Credential, tc.projects, "", f.service.config.Clock())
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range fleet.Runners {
				if candidate.ID != r.binding.RunnerID {
					continue
				}
				var hasInstall, hasLogin bool
				for _, problem := range candidate.Problems {
					if problem.ProjectID == projectID && problem.FixCommand == "npm install -g @anthropic-ai/claude-code" {
						hasInstall = true
					}
					if problem.FixCommand == "claude auth login" {
						hasLogin = true
					}
				}
				if hasInstall != tc.wantInstall || hasLogin {
					t.Fatalf("problems = %+v, want install=%t login=false", candidate.Problems, tc.wantInstall)
				}
				return
			}
			t.Fatalf("runner %s missing from fleet snapshot", r.binding.RunnerID)
		})
	}
}
