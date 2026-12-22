package projects_test

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type spritePoolView struct {
	IsolationTier                  string           `json:"isolation_tier"`
	IsolationTierUnavailableReason string           `json:"isolation_tier_unavailable_reason"`
	Revision                       tracker.Revision `json:"revision"`
}

type projectSpriteAllocationView struct {
	Managed        bool             `json:"managed"`
	DesiredCount   int              `json:"desired_count"`
	AllocatedCount int              `json:"allocated_count"`
	Shortfall      int              `json:"shortfall"`
	Revision       tracker.Revision `json:"revision,string"`
}

var spriteMemberReady = runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}

func setSpritePlacement(t *testing.T, f hubfixture.Native, placement policy.Placement, maxRunners int) {
	t.Helper()
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		owner := w.(postgres.SpriteWriter)
		row, err := owner.SpritePool(t.Context())
		if errors.Is(err, corestore.ErrNotFound) {
			credential, credErr := w.CredentialByHash(t.Context(), apikey.HashToken(f.Hub.AdminToken()))
			if credErr != nil {
				return credErr
			}
			row = postgres.SpritePool{
				OrganizationID: f.Project.OrganizationID,
				IdleSeconds:    300,
				IsolationTier:  "native-trusted",
				ConfiguredBy:   credential.ID,
			}
		} else if err != nil {
			return err
		}
		expected := row.Revision
		row.MaxRunners = int32(maxRunners)
		row.PlacementMode = placement.Mode
		row.TodoThreshold = int32(placement.TodoThreshold)
		row.OverflowSlots = int32(placement.OverflowSlots)
		row.MaxSpriteSlots = int32(placement.MaxSpriteSlots)
		_, err = owner.PutSpritePool(t.Context(), row, expected)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func setSpriteAllocation(t *testing.T, f hubfixture.Native, desired int, revision tracker.Revision) {
	t.Helper()
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/sprite-pool/allocation", f.Hub.AdminToken(), map[string]any{
		"idempotency_key":   fmt.Sprintf("alloc-%s-%d-%d", f.Project.ID, revision, desired),
		"expected_revision": fmt.Sprint(revision),
		"desired_count":     desired,
	}), http.StatusOK)
}

func TestSpritePoolAccessSettings(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		tier   *string
		legacy bool
		status int
		want   string
	}{
		{"default", nil, false, http.StatusOK, "native-trusted"},
		{"full access", new("native-trusted"), false, http.StatusOK, "native-trusted"},
		{"sandbox refused", new("sandbox"), false, http.StatusUnprocessableEntity, "native-trusted"},
		{"legacy omitted", nil, true, http.StatusOK, "sandbox"},
		{"legacy sandbox refused", new("sandbox"), true, http.StatusUnprocessableEntity, "sandbox"},
		{"legacy switch approved", new("native-trusted"), true, http.StatusOK, "native-trusted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewNative(t, nil, "", "Example project")
			path := f.Base + "/sprite-pool"
			var before spritePoolView
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, path, f.Hub.AdminToken(), nil), &before)
			if test.legacy {
				response := f.Hub.Request(t, http.MethodPut, path, f.Hub.AdminToken(), map[string]any{"min_runners": 0, "max_runners": 0, "revision": before.Revision})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &before)
				if _, err := f.Hub.Admin.ExecContext(t.Context(), `UPDATE organization_sprite_pools SET isolation_tier='sandbox' WHERE organization_id=$1`, f.Project.OrganizationID); err != nil {
					t.Fatal(err)
				}
			}
			input := map[string]any{"min_runners": 0, "max_runners": 0, "revision": before.Revision}
			if test.tier != nil {
				input["isolation_tier"] = *test.tier
			}
			response := f.Hub.Request(t, http.MethodPut, path, f.Hub.AdminToken(), input)
			hubfixture.RequireStatus(t, response, test.status)
			if test.status != http.StatusOK && !strings.Contains(response.Body.String(), "Sandbox on a Fly Sprite needs a passing isolation probe on that runner: update the runner, then switch it to Sandbox once it reports sandbox support.") {
				t.Fatalf("sandbox rejection = %s", response.Body.String())
			}
			var after spritePoolView
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, path, f.Hub.AdminToken(), nil), &after)
			wantRevision := before.Revision
			if test.status == http.StatusOK {
				wantRevision++
			}
			if after.IsolationTier != test.want || after.Revision != wantRevision {
				t.Fatalf("pool = %+v, want tier %s revision %d", after, test.want, wantRevision)
			}
			if test.want == "sandbox" && after.IsolationTierUnavailableReason != "Sandbox on a Fly Sprite needs a passing isolation probe on that runner: update the runner, then switch it to Sandbox once it reports sandbox support." {
				t.Fatalf("legacy pool reason = %q", after.IsolationTierUnavailableReason)
			}
		})
	}
}

func TestProjectSpriteAllocationCommands(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	setSpritePlacement(t, f, policy.Placement{Mode: "blended"}, 2)
	later := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "later")
	for _, project := range []hubfixture.Native{f, later} {
		t.Run(string(project.Project.ID), func(t *testing.T) {
			for _, test := range []struct {
				name, key, revision string
				desired, status     int
			}{
				{"initial count may exceed ceiling", "allocate", "0", 5, http.StatusOK},
				{"replay preserves revision", "allocate", "0", 5, http.StatusOK},
				{"key cannot change count", "allocate", "0", 6, http.StatusConflict},
				{"stale writes fail", "stale", "0", 6, http.StatusConflict},
				{"operator cannot allocate", "operator", "1", 0, http.StatusForbidden},
				{"negative count", "negative", "1", -1, http.StatusUnprocessableEntity},
			} {
				t.Run(test.name, func(t *testing.T) {
					token := f.Hub.AdminToken()
					if test.name == "operator cannot allocate" {
						token = project.Token
					}
					response := f.Hub.Request(t, http.MethodPut, project.Base+"/sprite-pool/allocation", token, map[string]any{"idempotency_key": test.key + string(project.Project.ID), "expected_revision": test.revision, "desired_count": test.desired})
					hubfixture.RequireStatus(t, response, test.status)
				})
			}
			response := f.Hub.Request(t, http.MethodGet, project.Base+"/sprite-pool/allocation", project.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var allocation projectSpriteAllocationView
			hubfixture.Decode(t, response, &allocation)
			if !allocation.Managed || allocation.Revision != 1 || allocation.DesiredCount != 5 || allocation.Shortfall != 5 || allocation.AllocatedCount != 0 {
				t.Fatalf("allocation = %+v", allocation)
			}
		})
	}
}

func TestProjectSpriteWorkspaceClaims(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mode, state                   string
		desired                             int
		owned, sprite, other, unready, pool bool
		status                              int
	}{
		{name: "zero holds managed Sprite workspace jobs", desired: 0, owned: true, sprite: true, status: http.StatusConflict},
		{name: "blended local workspace jobs", desired: 2, status: http.StatusOK},
		{name: "blended zero permits local workspace jobs", status: http.StatusOK},
		{name: "local-first local workspace jobs", mode: "local_first", desired: 2, status: http.StatusOK},
		{name: "local-first zero permits local workspace jobs", mode: "local_first", status: http.StatusOK},
		{name: "Sprites-only excludes local workspace jobs", mode: "sprites_only", desired: 2, status: http.StatusConflict},
		{name: "Sprites-only zero excludes local workspace jobs", mode: "sprites_only", status: http.StatusConflict},
		{name: "manual Sprites can claim workspace jobs", desired: 2, sprite: true, status: http.StatusOK},
		{name: "manual Sprites can claim workspace jobs at zero desired", sprite: true, status: http.StatusOK},
		{name: "owned members can claim workspace jobs", desired: 1, owned: true, sprite: true, status: http.StatusOK},
		{name: "owned member without marker retains readiness checks", desired: 1, owned: true, unready: true, status: http.StatusConflict},
		{name: "owned member without marker retains desired count checks", owned: true, status: http.StatusConflict},
		{name: "unready owned member", desired: 1, owned: true, sprite: true, unready: true, status: http.StatusConflict},
		{name: "retiring owned member", desired: 1, owned: true, sprite: true, state: "deleting", status: http.StatusConflict},
		{name: "other project member excludes managed project", desired: 1, owned: true, sprite: true, other: true, status: http.StatusConflict},
		{name: "other project member excludes unmanaged project", desired: -1, owned: true, sprite: true, other: true, status: http.StatusConflict},
		{name: "other project member without marker", desired: 1, owned: true, other: true, status: http.StatusConflict},
		{name: "organization pool member excludes allocated project", desired: 2, owned: true, sprite: true, pool: true, status: http.StatusConflict},
		{name: "organization pool member excludes zero allocation", owned: true, sprite: true, pool: true, status: http.StatusConflict},
		{name: "organization pool member retains unmanaged project eligibility", desired: -1, owned: true, sprite: true, pool: true, status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newActionFixture(t)
			mode := test.mode
			if mode == "" {
				mode = "blended"
			}
			placement := policy.Placement{Mode: mode}
			if mode == "local_first" {
				placement.TodoThreshold, placement.OverflowSlots = 3, 2
			}
			setSpritePlacement(t, f.Native, placement, 2)
			if test.desired >= 0 {
				setSpriteAllocation(t, f.Native, test.desired, 0)
			}
			if test.sprite {
				if _, err := f.Hub.Admin.ExecContext(t.Context(), `UPDATE machines SET sprite_name=hostname WHERE organization_id=$1 AND id=$2`, f.Project.OrganizationID, f.runner.Binding.MachineID); err != nil {
					t.Fatal(err)
				}
			}
			if test.owned {
				owner := f.Native
				if test.other {
					owner = hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "other")
					setSpriteAllocation(t, owner, 1, 0)
				}
				state := test.state
				if state == "" {
					state = "enrolled"
				}
				allocationProject := owner.Project.ID
				if test.pool {
					allocationProject = ""
				}
				now := f.Hub.Now()
				if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateRunnerSpriteMembership(t.Context(), runnerstore.SpriteMembership{
						OrganizationID:       f.Project.OrganizationID,
						AllocationProjectID:  allocationProject,
						Name:                 f.runner.Redemption.Hostname,
						ProviderOrganization: "test",
						EnrollmentID:         f.runner.Enrollment.ID,
						State:                state,
						IdleSince:            now,
						CreatedAt:            now,
					})
				}); err != nil {
					t.Fatal(err)
				}
				if !test.unready {
					checks := spriteMemberReady
					checks.ObservedAt = now
					if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						members, err := w.(postgres.SpriteReader).SpritePoolMembers(t.Context())
						if err != nil {
							return err
						}
						for _, member := range members {
							if member.AllocationProjectID != string(owner.Project.ID) || member.RunnerID == "" {
								continue
							}
							if err := w.ReplaceRunnerLocalChecks(t.Context(), member.RunnerID, owner.Project.ID, checks); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			openResp := f.Hub.Request(t, http.MethodPost, f.Base+"/workspaces", f.Token, map[string]any{
				"idempotency_key": hubapi.NewID("wskey"),
				"work_item_id":    string(f.issue.WorkItemID),
			})
			hubfixture.RequireStatus(t, openResp, http.StatusCreated)
			var session workspacesession.Session
			hubfixture.Decode(t, openResp, &session)
			var item string
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				row, err := r.(postgres.WorkspaceReader).WorkspaceDispatchItem(t.Context(), f.Project.ID, session.ID)
				item = string(row.WorkItemID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential, tracker.NativeClaim{
				PolicyID:      f.policy,
				WorkItemID:    tracker.NativeWorkItemID(item),
				MachineID:     f.runner.Binding.MachineID,
				SessionID:     hubapi.NewID("session"),
				TTLSeconds:    600,
				ProtocolMajor: 2,
				Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability},
			})
			hubfixture.RequireStatus(t, response, test.status)
		})
	}
}
