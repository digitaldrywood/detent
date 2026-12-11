package projects_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPlacementClaims(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mode, local, claimant string
		depth                       int
		want, desired               int
	}{
		{"blended warm Sprite", "blended", "free", "sprite", 1, http.StatusOK, -1},
		{"blended local", "blended", "free", "local", 1, http.StatusOK, -1},
		{"unsigned local remains eligible", "blended", "signing_warning", "local", 1, http.StatusOK, -1},
		{"unsigned local retains local-first preference", "local_first", "signing_warning", "sprite", 4, http.StatusConflict, -1},
		{"invalid local settings do not reserve preferred capacity", "local_first", "invalid_settings", "sprite", 4, http.StatusOK, -1},
		{"signing warning does not hide invalid settings", "local_first", "signing_and_settings", "sprite", 4, http.StatusOK, -1},
		{"Sprites-only excludes local", "sprites_only", "free", "local", 3, http.StatusConflict, -1},
		{"Sprites-only ignores free local", "sprites_only", "free", "sprite", 1, http.StatusOK, -1},
		{"local-first warm Sprite yields to local", "local_first", "free", "sprite", 4, http.StatusConflict, -1},
		{"local-first local remains eligible", "local_first", "free", "local", 4, http.StatusOK, -1},
		{"below threshold", "local_first", "full", "sprite", 2, http.StatusConflict, -1},
		{"equal threshold", "local_first", "full", "sprite", 3, http.StatusOK, -1},
		{"above threshold", "local_first", "full", "sprite", 4, http.StatusOK, -1},
		{"incompatible local", "local_first", "incompatible", "sprite", 3, http.StatusOK, -1},
		{"offline local", "local_first", "offline", "sprite", 3, http.StatusOK, -1},
		{"draining local", "local_first", "draining", "sprite", 3, http.StatusOK, -1},
		{"no local", "local_first", "absent", "sprite", 3, http.StatusOK, -1},
		{"no local below threshold", "local_first", "absent", "sprite", 2, http.StatusConflict, -1},
		{"non-Todo work uses Todo overflow eligibility", "local_first", "full", "sprite", 4, http.StatusOK, -1},
		{"managed blended manual Sprite desired 2", "blended", "free", "sprite", 3, http.StatusOK, 2},
		{"managed blended manual Sprite desired 0", "blended", "free", "sprite", 3, http.StatusOK, 0},
		{"managed manual Sprite preserves project grant", "blended", "grant", "sprite", 3, http.StatusNotFound, 2},
		{"managed manual Sprite preserves disabled state", "blended", "disabled", "sprite", 3, http.StatusConflict, 2},
		{"managed manual Sprite preserves unavailable execution", "blended", "execution", "sprite", 3, http.StatusConflict, 2},
		{"managed manual Sprite preserves dependency hold", "blended", "dependency", "sprite", 3, http.StatusConflict, 2},
		{"managed manual Sprite retains local-first preference", "local_first", "free", "sprite", 3, http.StatusConflict, 2},
		{"managed sprites_only admits manual Sprite", "sprites_only", "free", "sprite", 3, http.StatusOK, 2},
		{"managed blended local desired 2", "blended", "free", "local", 3, http.StatusOK, 2},
		{"managed blended local desired 0", "blended", "free", "local", 3, http.StatusOK, 0},
		{"managed local_first local desired 2", "local_first", "free", "local", 3, http.StatusOK, 2},
		{"managed local_first local desired 0", "local_first", "free", "local", 3, http.StatusOK, 0},
		{"managed sprites_only local desired 2", "sprites_only", "free", "local", 3, http.StatusConflict, 2},
		{"managed sprites_only local desired 0", "sprites_only", "free", "local", 3, http.StatusConflict, 0},
		{"managed local preserves runner capacity", "blended", "runner_full", "local", 3, http.StatusConflict, 2},
		{"managed local preserves host capacity", "blended", "host_full", "local", 3, http.StatusConflict, 2},
		{"managed local ignores quota exhaustion", "blended", "provider_full", "local", 3, http.StatusOK, 2},
		{"managed local preserves policy approval", "blended", "policy", "local", 3, http.StatusConflict, 2},
		{"managed local preserves project grant", "blended", "grant", "local", 3, http.StatusNotFound, 2},
		{"managed local preserves source refusal", "blended", "source", "local", 3, http.StatusConflict, 2},
		{"managed local preserves dependency hold", "blended", "dependency", "local", 3, http.StatusConflict, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := placementNativeFixture(t, hubfixture.Config{})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			sprite := placementFixtureRunner(t, f, "sprite-runner", "sprite", true, 4, "gpt-6.1-sol", "test-model")
			var live []tracker.NativeLease
			var local hubfixture.Runner
			if test.local != "absent" {
				models := []string{"gpt-6.1-sol", "test-model"}
				if test.local == "incompatible" {
					models = []string{"other-model"}
				}
				capacity := 1
				if test.desired >= 0 {
					capacity = 2
				}
				local = placementFixtureRunner(t, f, "local-runner", "local", false, capacity, models...)
				if test.local == "incompatible" {
					incompatible := hubfixture.CapacityReport(f.Hub.Config.Clock())
					incompatible.Provider, incompatible.Backend, incompatible.Models, incompatible.MaxConcurrent, incompatible.SharedAccountAlias = "anthropic", "claude", []string{"claude-sonnet-4-6"}, capacity, "local"
					hubfixture.PublishCapacity(t, f, local, incompatible)
				}
				if test.desired >= 0 {
					other := placementFixtureRunner(t, f, "other-local", "other", false, 2, models...)
					placementFixtureRunner(t, f, "idle-local", "idle", false, 1, models...)
					for i, r := range []hubfixture.Runner{local, other} {
						busy := f.Create(t, fmt.Sprintf("running %d", i))
						response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, busy, fmt.Sprintf("busy-%d", i)))
						hubfixture.RequireStatus(t, response, http.StatusOK)
						var lease tracker.NativeLease
						hubfixture.Decode(t, response, &lease)
						live = append(live, lease)
					}
				}
				switch test.local {
				case "signing_warning", "invalid_settings", "signing_and_settings":
					problem := runnerauth.NewProblem("settings_invalid")
					problem.Check = "commit_signing"
					problems := []runnerauth.Problem{problem}
					switch test.local {
					case "invalid_settings":
						problems[0].Check = "routing"
					case "signing_and_settings":
						problems = append(problems, runnerauth.NewProblem("settings_invalid"))
					}
					hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(local.Binding.MachineID)+"/heartbeat", local.Redemption.Credential,
						map[string]any{"backend_isolation": local.Redemption.BackendIsolation, "display_name": "Runner", "capacity": 1, "version": "test", "problems": problems}), http.StatusOK)
					view := readRunnerRoutingHTTP(t, f, local.Binding.RunnerID)
					if len(view.Problems) != len(problems) || view.Health != "needs_attention" {
						t.Fatalf("reported problems lost: %+v", view)
					}
				case "full":
					busy := f.Create(t, "already running")
					hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", local.Redemption.Credential, hubfixture.ProviderClaim(local, busy, "busy")), http.StatusOK)
				case "offline":
					placementFixtureHeartbeat(t, f, local.Binding.RunnerID, f.Hub.Config.Clock().Add(-3*time.Minute))
				case "draining":
					placementFixtureRouting(t, f, local.Binding.RunnerID, func(row *runnerstore.Identity) { row.State = "draining" })
				}
			}
			placement := policy.Placement{Mode: test.mode}
			if test.mode == "local_first" {
				placement.TodoThreshold, placement.OverflowSlots = 3, 2
			}
			scope := setPlacementFixture(t, f, placement, 4)
			if test.desired >= 0 {
				scope = setPlacementFixture(t, f, placement, 0)
				setPlacementAllocationFixture(t, f, test.desired, 0)
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					owner := w.(postgres.SpriteWriter)
					row, err := owner.SpriteAllocation(t.Context(), f.Project.ID)
					if err != nil {
						return err
					}
					row, err = owner.PutSpriteAllocation(t.Context(), row, row.Revision)
					if err != nil {
						return err
					}
					for range 3 {
						if err := owner.RecordSpriteProvisionFailure(t.Context(), f.Project.ID, row.Revision); err != nil {
							return err
						}
					}
					return nil
				})
				if test.claimant == "sprite" {
					for i := range 2 {
						historical := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim)
						placementFixtureMember(t, f, historical, fmt.Sprintf("historical-%d", i), "deleted")
					}
				}
				allocation, err := testSpriteOps(f.Hub).ReadProjectSpriteAllocation(t.Context(), scope)
				if err != nil || allocation.AllocatedCount != 0 || allocation.ProvisionFailures != 3 || allocation.Shortfall != test.desired {
					t.Fatalf("allocation=%+v err=%v", allocation, err)
				}
			}
			var issue tracker.NativeIssue
			for i := range test.depth {
				created := f.Create(t, fmt.Sprintf("ready %d", i))
				if i == 0 {
					issue = created
				}
			}
			r := sprite
			if test.name == "non-Todo work uses Todo overflow eligibility" {
				issue = placementFixtureState(t, f, issue, "In Progress")
			}
			if test.claimant == "local" {
				r = local
			}
			claim := hubfixture.ProviderClaim(r, issue, "placement")
			switch test.local {
			case "disabled":
				placementFixtureRouting(t, f, r.Binding.RunnerID, func(row *runnerstore.Identity) { row.State = "disabled" })
			case "execution":
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					return w.ReplaceRunnerBackendIsolation(t.Context(), r.Binding.RunnerID, isolation.Report{})
				})
			case "runner_full":
				placementFixtureRouting(t, f, r.Binding.RunnerID, func(row *runnerstore.Identity) { row.CapacityLimit = 1 })
			case "host_full":
				view := readRunnerRoutingHTTP(t, f, r.Binding.RunnerID)
				updateRunnerHostHTTP(t, f, r.Binding.MachineID, runnerauth.HostChange{ExpectedRevision: view.HostRevision, DisplayName: view.Hostname, Capacity: 1})
			case "provider_full":
				report := hubfixture.CapacityReport(f.Hub.Config.Clock())
				report.Availability = "exhausted"
				hubfixture.PublishCapacity(t, f, r, report)
			case "policy":
				result, err := f.Hub.Admin.ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", f.Project.OrganizationID, f.Project.ID)
				if err != nil {
					t.Fatal(err)
				}
				if count, err := result.RowsAffected(); err != nil || count != 1 {
					t.Fatalf("missing-policy fixture rows%d: %v", count, err)
				}
			case "grant":
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					row, err := w.RunnerIdentity(t.Context(), r.Binding.RunnerID)
					if err != nil {
						return err
					}
					return w.DeleteAccessTokenGrant(t.Context(), row.TokenID, f.Project.ID)
				})
			case "dependency":
				blocker := f.Create(t, "unfinished dependency")
				placementFixtureDependency(t, f, issue, blocker)
			case "source":
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, issue, "source"))
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, response, &lease)
				event := hubfixture.StartedEvent(lease)
				path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
				event.Type, event.IdempotencyKey, event.Data.Sequence = "run.checkpointed", "missing-source", 2
				event.Data.Handoff = hubfixture.Checkpoint()
				event.Data.Handoff.Availability = "missing"
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, path, r.Redemption.Credential, event), http.StatusOK)
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", r.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
			hubfixture.RequireStatus(t, response, test.want)
			if test.desired >= 0 {
				if test.claimant == "sprite" {
					var adopted int
					err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
						_, err := reader.RunnerSpriteMembershipByEnrollment(t.Context(), sprite.Enrollment.ID)
						if errors.Is(err, corestore.ErrNotFound) {
							return nil
						}
						if err == nil {
							adopted = 1
						}
						return err
					})
					if err != nil || adopted != 0 {
						t.Fatalf("manual runner adopted=%d err=%v", adopted, err)
					}
					allocation, err := testSpriteOps(f.Hub).ReadProjectSpriteAllocation(t.Context(), scope)
					if err != nil || allocation.DesiredCount != test.desired || allocation.AllocatedCount != 0 || allocation.ProvisionFailures != 3 {
						t.Fatalf("allocation changed: %+v err=%v", allocation, err)
					}
				}
				runners, err := placementFixtureRunners(t, f, scope)
				if err != nil {
					t.Fatal(err)
				}
				locals := 0
				for _, runner := range runners {
					if !runner.Sprite {
						locals++
					}
				}
				wantLocals := 3
				if test.local == "grant" && test.claimant == "local" {
					wantLocals = 2
				}
				if test.mode == "sprites_only" {
					wantLocals = 0
				}
				if locals != wantLocals {
					t.Fatalf("placement lost local runners: got %d, want %d", locals, wantLocals)
				}
				for _, lease := range live {
					var active bool
					err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
						row, err := reader.Lease(t.Context(), string(lease.ID))
						active = row.ReleasedAt == nil && row.FencingToken == int64(lease.FencingToken)
						return err
					})
					if err != nil || !active {
						t.Fatalf("existing lease changed: %s active=%t err=%v", lease.ID, active, err)
					}
				}
			}
		})
	}
}

func TestPlacementDemandAndCapacity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, excluded, model  string
		locals, providerMax    int
		shared, pending, local bool
		organization           bool
		wantDemand, wantLocal  int
		wantPending            int
	}{
		{name: "ready Todo", wantDemand: 3},
		{name: "Backlog excluded even if dispatchable", excluded: "backlog", wantDemand: 2},
		{name: "other dispatchable states excluded", excluded: "in_progress", wantDemand: 2},
		{name: "dependency excluded", excluded: "dependency", wantDemand: 2},
		{name: "leased excluded", excluded: "leased", wantDemand: 2},
		{name: "incompatible model excluded", model: "other-model", wantDemand: 2},
		{name: "heterogeneous demand overflows only incompatible local work", model: "gpt-6-astra", locals: 1, providerMax: 8, wantDemand: 3, wantLocal: 2},
		{name: "shared account capacity once", locals: 2, providerMax: 1, shared: true, wantDemand: 3, wantLocal: 1},
		{name: "independent accounts add capacity", locals: 2, providerMax: 1, wantDemand: 3, wantLocal: 2},
		{name: "runner local accounts add capacity with identical aliases", locals: 2, providerMax: 1, local: true, wantDemand: 3, wantLocal: 2},
		{name: "host and runner limit", locals: 1, providerMax: 8, wantDemand: 3, wantLocal: 2},
		{name: "pending creation is not double counted", pending: true, wantDemand: 3, wantPending: 1},
		{name: "organization local capacity is counted once", organization: true, locals: 1, providerMax: 8, wantDemand: 6, wantLocal: 2},
		{name: "organization pending member is counted once", organization: true, pending: true, wantDemand: 6, wantPending: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := placementNativeFixture(t, hubfixture.Config{})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			setPlacementFixture(t, f, policy.Placement{Mode: "local_first", TodoThreshold: 3, OverflowSlots: 2}, 5)
			runnerScope := "projects"
			if test.organization {
				runnerScope = "organization"
			}
			sprite := placementFixtureRunnerWithScope(t, f, "sprite-runner", "sprite", true, 1, runnerScope, "gpt-6.1-sol", "gpt-6-astra", "test-model")
			if test.model == "gpt-6-astra" {
				codexReport := hubfixture.CapacityReport(f.Hub.Config.Clock())
				codexReport.Models, codexReport.MaxConcurrent, codexReport.SharedAccountAlias = []string{"gpt-6.1-sol", "gpt-6-astra", "test-model"}, 1, "sprite"
				claudeReport := hubfixture.CapacityReport(f.Hub.Config.Clock())
				claudeReport.Provider, claudeReport.Backend, claudeReport.Models, claudeReport.MaxConcurrent, claudeReport.SharedAccountAlias = "anthropic", "claude", []string{"claude-sonnet-4-6"}, 1, "sprite"
				hubfixture.PublishCapacity(t, f, sprite, codexReport, claudeReport)
			}
			for i := range test.locals {
				account := fmt.Sprintf("local%d", i)
				if test.shared {
					account = "local"
				}
				r := placementFixtureRunnerWithScope(t, f, account, account, false, 2, runnerScope, "gpt-6.1-sol", "test-model")
				report := hubfixture.CapacityReport(f.Hub.Config.Clock())
				report.Models, report.SharedAccountAlias, report.MaxConcurrent = []string{"gpt-6.1-sol", "test-model"}, account, test.providerMax
				if test.local {
					report.SharedAccountAlias = ""
				}
				hubfixture.PublishCapacity(t, f, r, report)
			}
			first := f.Create(t, "first")
			f.Create(t, "second")
			third := f.Create(t, "third")
			switch test.excluded {
			case "in_progress":
				third = placementFixtureState(t, f, third, "In Progress")
			case "backlog":
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					project, err := w.ProjectRecord(t.Context(), f.Project.ID)
					if err != nil {
						return err
					}
					found := false
					for index := range project.States {
						if project.States[index].Name == "Backlog" {
							project.States[index].Dispatchable = true
							found = true
						}
						if project.States[index].Name == "Todo" {
							project.States[index].Transitions = append(project.States[index].Transitions, "Backlog")
						}
					}
					if !found {
						project.States = append(project.States, tracker.NativeState{Name: "Backlog", Dispatchable: true, Transitions: []string{"Todo"}})
					}
					_, err = w.UpdateProjectRecord(t.Context(), project)
					return err
				})
				third = placementFixtureState(t, f, third, "Backlog")
			case "dependency":
				placementFixtureDependency(t, f, third, first)
			case "leased":
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", sprite.Redemption.Credential, hubfixture.ProviderClaim(sprite, third, "leased")), http.StatusOK)
			}
			var overrides []tracker.NativeCapacityCandidate
			if test.model != "" {
				overrides = []tracker.NativeCapacityCandidate{{
					WorkItemID:  third.WorkItemID,
					Revision:    third.Revision,
					Requirement: providercapacity.Requirement{Role: "code", Backend: "claude", Model: "claude-sonnet-4-6"},
				}}
			}
			if test.pending {
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					now := f.Hub.Config.Clock()
					return w.CreateRunnerSpriteMembership(t.Context(), runnerstore.SpriteMembership{OrganizationID: f.Project.OrganizationID, Name: sprite.Redemption.Hostname, ProviderOrganization: "example-org", EnrollmentID: sprite.Enrollment.ID, State: "bootstrapping", IdleSince: now, CreatedAt: now})
				})
				placementFixtureHeartbeat(t, f, sprite.Binding.RunnerID, f.Hub.Config.Clock().Add(-time.Minute))
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					return w.UpdateMachineSpriteWake(t.Context(), leasestore.SpriteWake{MachineID: string(sprite.Binding.MachineID), RunnerID: sprite.Binding.RunnerID, Name: sprite.Redemption.Hostname, WokenAt: new(f.Hub.Config.Clock()), ObservedAt: f.Hub.Config.Clock()})
				})
			}
			scope := hubscope.NativeScope{Organization: f.Project.OrganizationID, Project: f.Project.ID}
			if test.organization {
				later := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "later")
				hubfixture.ApprovePolicy(t, f.Hub, later.Base+"/policy", hubfixture.Policy())
				for i := range 3 {
					later.Create(t, fmt.Sprintf("later %d", i))
				}
			}
			var usage int
			err := f.Hub.Repository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				usage, err = projectops.ReadPlacementSpriteUsage(t.Context(), r, f.Hub.Config.Clock())
				return err
			})
			wantUsage := 0
			if test.excluded == "leased" {
				wantUsage = 1
			}
			if err != nil || usage != wantUsage {
				t.Fatalf("Sprite usage=%d err=%v, want %d", usage, err, wantUsage)
			}

			placement := testPlacementOps(f.Hub)
			decision, err := placement.ReadPlacementSnapshot(t.Context(), scope, f.Hub.Config.Clock(), overrides)
			if err != nil {
				t.Fatal(err)
			}
			if test.organization {
				decision, err = placement.ReadOrganizationPlacementSnapshot(t.Context(), scope, f.Hub.Config.Clock())
				if err != nil {
					t.Fatal(err)
				}
			}
			if decision.ReadyTodo != test.wantDemand || decision.LocalFree != test.wantLocal || decision.Pending != test.wantPending {
				t.Fatalf("decision=%+v; want demand=%d local=%d pending=%d", decision.PlacementDecision, test.wantDemand, test.wantLocal, test.wantPending)
			}
			if test.model == "gpt-6-astra" && (decision.SpriteTarget != 1 || decision.SpriteFree != 1) {
				t.Fatalf("heterogeneous demand decision=%+v; want one Sprite slot", decision.PlacementDecision)
			}
		})
	}
}

func TestPlacementConcurrentClaims(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mode                     string
		ceiling, overflow, limit, want int
		organization                   bool
		allocation                     string
	}{
		{"overflow bounds concurrent warm claims", "local_first", 4, 2, 0, 2, false, ""},
		{"smaller Sprite maximum bounds overflow", "local_first", 4, 2, 1, 1, false, ""},
		{"explicit Sprite maximum bounds concurrent warm claims", "blended", 1, 0, 1, 1, false, ""},
		{"legacy blended retains deployed capacity", "blended", 1, 0, 0, 6, false, ""},
		{"organization Sprite maximum spans projects", "blended", 1, 0, 1, 1, true, ""},
		{"managed zero permits granted manual organization runners", "blended", 4, 0, 0, 6, true, "zero"},
		{"managed project permits granted manual Sprites", "blended", 4, 0, 0, 6, false, "manual"},
		{"desired members do not cap job slots", "blended", 4, 0, 0, 6, false, "owned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := placementNativeFixture(t, hubfixture.Config{})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			placement := policy.Placement{Mode: test.mode, OverflowSlots: test.overflow, MaxSpriteSlots: test.limit}
			if test.mode == "local_first" {
				placement.TodoThreshold = 1
			}
			setPlacementFixture(t, f, placement, test.ceiling)
			runnerScope := "projects"
			if test.organization {
				runnerScope = "organization"
			}
			sprite := placementFixtureRunnerWithScope(t, f, "sprite-runner", "sprite", true, 8, runnerScope, "gpt-6.1-sol", "test-model")
			if test.allocation != "" {
				desired := 1
				if test.allocation == "zero" {
					desired = 0
				}
				setPlacementAllocationFixture(t, f, desired, 0)
				if test.allocation == "owned" {
					placementFixtureMember(t, f, sprite, sprite.Redemption.Hostname, "enrolled")
					placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
						return w.ReplaceRunnerLocalChecks(t.Context(), sprite.Binding.RunnerID, f.Project.ID, runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}, ObservedAt: f.Hub.Config.Clock()})
					})
				}
			}
			var items []tracker.NativeIssue
			for i := range 6 {
				items = append(items, f.Create(t, fmt.Sprintf("queued %d", i)))
			}
			if test.organization && test.allocation == "" {
				later := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "later")
				hubfixture.ApprovePolicy(t, f.Hub, later.Base+"/policy", hubfixture.Policy())

				for i := range 3 {
					items[i] = later.Create(t, fmt.Sprintf("later %d", i))
				}
			}
			start := make(chan struct{})
			statuses := make(chan int, len(items))
			var workers sync.WaitGroup
			for i, issue := range items {
				workers.Go(func() {
					<-start
					response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, "/api/v2/organizations/"+string(issue.OrganizationID)+"/projects/"+string(issue.ProjectID)+"/claims", sprite.Redemption.Credential, hubfixture.ProviderClaim(sprite, issue, fmt.Sprintf("concurrent-%d", i)))
					statuses <- response.Code
				})
			}
			close(start)
			workers.Wait()
			close(statuses)
			claimed := 0
			for status := range statuses {
				if status == http.StatusOK {
					claimed++
				} else if status != http.StatusConflict {
					t.Fatalf("claim status=%d", status)
				}
			}
			if claimed != test.want {
				t.Fatalf("claimed=%d want=%d", claimed, test.want)
			}
			var running, promoted int
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				count, err := r.Usage(t.Context(), string(sprite.Binding.MachineID))
				if err != nil {
					return err
				}
				running = int(count)
				page, err := r.ScanWorkItems(t.Context(), f.Project.ID, corestore.ScanCursor{}, corestore.MaxPageSize)
				if err != nil {
					return err
				}
				if page.Next.After < page.Next.Through {
					return corestore.ErrInvalidPage
				}
				for _, item := range page.Items {
					if item.WorkflowStateName != nil && *item.WorkflowStateName != "Todo" {
						promoted++
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if running != claimed || promoted != 0 {
				t.Fatalf("running=%d claimed=%d promoted=%d", running, claimed, promoted)
			}
			if placement.SpriteLimit() > 0 {
				decision, err := testPlacementOps(f.Hub).ReadPlacementSnapshot(t.Context(), hubscope.NativeScope{Organization: f.Project.OrganizationID, Project: f.Project.ID}, f.Hub.Config.Clock(), nil)
				if err != nil || decision.Reason != "Configured maximum Sprite concurrency is full" || decision.SpriteTarget != 0 {
					t.Fatalf("concurrency diagnostic=%+v err=%v", decision.PlacementDecision, err)
				}
			}
		})
	}
}

func TestPlacementClaimTenantBoundaries(t *testing.T) {
	t.Parallel()
	f := placementNativeFixture(t, hubfixture.Config{})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	second := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "second")
	hubfixture.ApprovePolicy(t, f.Hub, second.Base+"/policy", hubfixture.Policy())
	hubfixture.SeedOrganization(t, f.Hub.Repository, "org_placement_other", hubfixture.AdminToken, f.Hub.Config.Clock())
	other := hubfixture.NewNative(t, f.Hub, "org_placement_other", "other")
	hubfixture.ApprovePolicy(t, f.Hub, other.Base+"/policy", hubfixture.Policy())
	setPlacementFixture(t, f, policy.Placement{Mode: "sprites_only"}, 2)
	setPlacementAllocationFixture(t, f, 1, 0)
	sprite := placementFixtureRunnerWithScope(t, f, "sprite-runner", "sprite", true, 4, "organization", "gpt-6.1-sol", "test-model")
	placementFixtureMember(t, f, sprite, sprite.Redemption.Hostname, "enrolled")
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerLocalChecks(t.Context(), sprite.Binding.RunnerID, f.Project.ID, runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}, ObservedAt: f.Hub.Config.Clock()})
	})
	local := placementFixtureRunnerWithScope(t, f, "local-runner", "local", false, 4, "organization", "gpt-6.1-sol", "test-model")
	otherLocal := placementFixtureRunnerWithScope(t, other, "other-local", "other", false, 2, "projects", "gpt-6.1-sol", "test-model")
	for _, runner := range []hubfixture.Runner{sprite, local, otherLocal} {
		if len(runner.Redemption.BackendIsolation) == 0 {
			t.Fatalf("runner %s enrolled without a backend isolation report", runner.Binding.RunnerID)
		}
	}
	for _, test := range []struct {
		name    string
		project hubfixture.Native
		runner  hubfixture.Runner
		status  int
	}{
		{"allocated Sprite claims its project", f, sprite, http.StatusOK},
		{"allocated Sprite is refused outside its allocation", second, sprite, http.StatusConflict},
		{"local runner is refused by Sprites-only placement", f, local, http.StatusConflict},
		{"local runner is refused in an unallocated project of the same organization", second, local, http.StatusConflict},
		{"local runner in another organization keeps its default placement", other, otherLocal, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue := test.project.Create(t, test.name)
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, test.project.Base+"/claims", test.runner.Redemption.Credential, hubfixture.ProviderClaim(test.runner, issue, hubapi.NewID("session")))
			hubfixture.RequireStatus(t, response, test.status)
			if test.status == http.StatusOK {
				return
			}
			var refusal hubapi.NativeError
			hubfixture.Decode(t, response, &refusal)
			if refusal.Code != "no_claimable_work" {
				t.Fatalf("refusal code=%q, want no_claimable_work", refusal.Code)
			}
		})
	}
}

func TestPlacementIgnoresExhaustedSubscriptionQuota(t *testing.T) {
	t.Parallel()
	for _, claimant := range []string{"local", "sprite"} {
		t.Run(claimant, func(t *testing.T) {
			f := placementNativeFixture(t, hubfixture.Config{})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			sprite := placementFixtureRunner(t, f, "sprite-runner", "sprite", true, 2, "gpt-6.1-sol", "test-model")
			local := placementFixtureRunner(t, f, "local-runner", "local", false, 1, "gpt-6.1-sol", "test-model")
			report := hubfixture.CapacityReport(f.Hub.Config.Clock())
			report.Models, report.SharedAccountAlias, report.Availability = []string{"gpt-6.1-sol", "test-model"}, "sprite", "exhausted"
			hubfixture.PublishCapacity(t, f, sprite, report)
			scope := setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 3)
			issue := f.Create(t, "first")
			f.Create(t, "second")
			decision, err := testPlacementOps(f.Hub).ReadPlacementSnapshot(t.Context(), scope, f.Hub.Config.Clock(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Provisionable != 0 || decision.LocalFree != 1 || decision.SpriteFree != 1 {
				t.Fatalf("exhausted Sprite account decision=%+v", decision.PlacementDecision)
			}
			r, status := local, http.StatusOK
			if claimant == "sprite" {
				r, status = sprite, http.StatusOK
			}
			hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, issue, "budget")), status)
		})
	}
}

func TestPlacementUsesBackendSignInWhenHealthProblemsFill(t *testing.T) {
	f := placementNativeFixture(t, hubfixture.Config{})
	now := f.Hub.Config.Clock()
	scope := setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 3)
	r := placementFixtureRunner(t, f, "local-runner", "local", false, 2, "test-model")
	report := hubfixture.CapacityReport(now)
	report.Backend = "design"
	hubfixture.PublishCapacity(t, f, r, hubfixture.CapacityReport(now), report)
	checks := runnerauth.LocalChecks{
		Checkout: "passed", Doctor: "passed", Provider: "failed", ObservedAt: now, ProviderAt: now,
		BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed},
			{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignedIn}},
	}
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerLocalChecks(t.Context(), r.Binding.RunnerID, f.Project.ID, checks)
	})
	runners, err := placementFixtureRunners(t, f, scope)
	if err != nil || len(runners) != 1 {
		t.Fatalf("read placement runners: count = %d, error = %v", len(runners), err)
	}
	capacity := projectops.NewPlacementCapacity()
	for _, test := range []struct {
		backend string
		want    int
	}{{"codex", 0}, {"design", 1}} {
		requirement := providercapacity.Requirement{Backend: test.backend, Role: "code", Model: "test-model"}
		if got := capacity.Available(runners[0], scope.Project, policy.Requirements{}, requirement, now, false); got != test.want {
			t.Errorf("placement capacity for %s = %d, want %d", test.backend, got, test.want)
		}
	}
	reported := make([]runnerauth.Problem, runnerauth.MaxReportedProblems)
	for i := range reported {
		reported[i] = runnerauth.NewProblem("settings_invalid")
		reported[i].Subject = fmt.Sprintf("example-%d", i)
		reported[i].Check = "commit_signing"
	}
	reported[len(reported)-1] = runnerauth.NewProblem("host_service_unreachable")
	heartbeat := f.Base + "/machines/" + string(r.Binding.MachineID) + "/heartbeat"
	manyFailures := checks
	manyFailures.BackendSignIn = slices.Clone(checks.BackendSignIn)
	for i := range runnerstore.MaxStoredProblems - runnerauth.MaxReportedProblems {
		manyFailures.BackendSignIn = append(manyFailures.BackendSignIn, runnerauth.BackendSignIn{
			ID: fmt.Sprintf("backend-%d", i), Kind: "claude_code", Status: runnerauth.BackendSignInFailed,
		})
	}
	for _, test := range []struct {
		name             string
		observation      *runnerauth.LocalChecks
		settingsRejected bool
		wantProblems     int
	}{
		{"new sign-in failure", &checks, false, len(reported) + 1},
		{"retained sign-in failure", nil, false, len(reported) + 1},
		{"stored problem limit", &manyFailures, true, runnerstore.MaxStoredProblems},
	} {
		response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, heartbeat, r.Redemption.Credential, map[string]any{
			"display_name": "Example runner", "capacity": 2, "version": "test", "backend_isolation": r.Redemption.BackendIsolation,
			"local_checks": test.observation, "problems": reported, "settings_rejected": test.settingsRejected,
		})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		runners, err := placementFixtureRunners(t, f, scope)
		if err != nil || len(runners) != 1 {
			t.Fatalf("%s: read updated placement runners: count = %d, error = %v", test.name, len(runners), err)
		}
		problems := runners[0].Problems
		if len(problems) != test.wantProblems {
			t.Errorf("%s: health problem count = %d, want %d", test.name, len(problems), test.wantProblems)
		}
		if !slices.ContainsFunc(problems, func(p runnerauth.Problem) bool {
			return p.IsProviderSignInFailure() && p.Subject == "codex" && p.ProjectID == string(scope.Project)
		}) {
			t.Errorf("%s: health lost the known sign-in failure", test.name)
		}
		if !slices.ContainsFunc(problems, func(p runnerauth.Problem) bool {
			return p.Code == "host_service_unreachable"
		}) {
			t.Errorf("%s: health lost the host service failure", test.name)
		}
		if test.settingsRejected && !slices.ContainsFunc(problems, func(p runnerauth.Problem) bool {
			return p.Code == "settings_rejected"
		}) {
			t.Errorf("%s: health lost the Hub's settings rejection", test.name)
		}
		requirement := providercapacity.Requirement{Backend: "design", Role: "code", Model: "test-model"}
		if got := capacity.Available(runners[0], scope.Project, policy.Requirements{}, requirement, now, false); got != 0 {
			t.Errorf("%s: placement capacity for signed-in backend with unreachable host service = %d, want 0", test.name, got)
		}
	}
}

func TestPlacementWake(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mode           string
		depth                int
		localFree, exhausted bool
		want                 int
	}{
		{"local-first below threshold", "local_first", 2, false, false, 0},
		{"local-first at threshold", "local_first", 3, false, false, 1},
		{"local-first above threshold", "local_first", 4, false, false, 1},
		{"local-first yields to free local", "local_first", 3, true, false, 0},
		{"Sprites-only ignores free local", "sprites_only", 1, true, false, 1},
		{"blended unmet demand", "blended", 2, true, false, 1},
		{"exhausted account wakes within declared capacity", "sprites_only", 3, false, true, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := &http.Client{Transport: spritesTestTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
			})}
			keys := hubfixture.SecretKeys(t)
			f := placementNativeFixture(t, hubfixture.Config{})
			scope := placementFixtureScope(t, f)
			envelope, err := keys.Seal([]byte(spritesSecretSentinel), accessstore.SecretAAD(scope.Organization, scope.Project, flySpritesToken))
			if err != nil {
				t.Fatal(err)
			}
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: scope.Organization, ProjectID: scope.Project, Kind: flySpritesToken, OrganizationSlug: "example-org", Envelope: envelope, UpdatedAt: f.Hub.Config.Clock()}, accessstore.SecretAudit{OrganizationID: scope.Organization, ProjectID: scope.Project, Actor: scope.Credential.ID, Kind: flySpritesToken, Event: "set", KeyVersion: envelope.Version, RecordedAt: f.Hub.Config.Clock()})
			})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			sprite := placementFixtureRunner(t, f, "sprite-runner", "sprite", true, 2, "gpt-6.1-sol")
			if test.exhausted {
				report := hubfixture.CapacityReport(f.Hub.Config.Clock())
				report.Models, report.SharedAccountAlias, report.Availability = []string{"gpt-6.1-sol"}, "sprite", "exhausted"
				hubfixture.PublishCapacity(t, f, sprite, report)
			}
			placementFixtureHeartbeat(t, f, sprite.Binding.RunnerID, f.Hub.Config.Clock().Add(-time.Minute))
			if test.localFree {
				placementFixtureRunner(t, f, "local-runner", "local", false, 1, "gpt-6.1-sol")
			}
			for i := range test.depth {
				f.Create(t, fmt.Sprintf("ready %d", i))
			}
			placement := policy.Placement{Mode: test.mode}
			if test.mode == "local_first" {
				placement.TodoThreshold, placement.OverflowSlots = 3, 1
			}
			setPlacementFixture(t, f, placement, 2)
			f.Hub.Config.SecretKeys = keys
			f.Hub.Config.SpritesHTTPClient = client
			woken, err := testSpriteOps(f.Hub).WakeSpriteRunners(t.Context(), scope, "Todo")
			if err != nil {
				t.Fatal(err)
			}
			if woken != test.want || int(calls.Load()) != test.want {
				t.Fatalf("woken=%d calls=%d want=%d", woken, calls.Load(), test.want)
			}
			if test.want > 0 {
				again, err := testSpriteOps(f.Hub).WakeSpriteRunners(t.Context(), scope, "Todo")
				if err != nil || again != 0 || int(calls.Load()) != test.want {
					t.Fatalf("pending wake repeated: again=%d calls=%d err=%v", again, calls.Load(), err)
				}
			}
		})
	}
}

func TestPlacementSettingsCompatibility(t *testing.T) {
	t.Parallel()
	f := placementNativeFixture(t, hubfixture.Config{})
	scope := placementFixtureScope(t, f)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		_, err := w.(postgres.SpriteWriter).PutSpritePool(t.Context(), postgres.SpritePool{OrganizationID: scope.Organization, ConfiguredBy: scope.Credential.ID, IdleSeconds: 300, IsolationTier: isolation.NativeTrusted, PlacementMode: "blended"}, 0)
		return err
	})
	spriteOps := testSpriteOps(f.Hub)
	view, err := spriteOps.ReadSpritePool(t.Context(), scope)
	if err != nil || view.Placement == nil || view.Placement.Mode != "blended" {
		t.Fatalf("stored settings=%+v err=%v", view, err)
	}
	settings := view.PoolSettings
	settings.Placement = &policy.Placement{Mode: "local_first", TodoThreshold: 12, OverflowSlots: 2}
	if err := spriteOps.UpdateSpritePool(t.Context(), scope, settings, nil); err != nil {
		t.Fatal(err)
	}
	view, err = spriteOps.ReadSpritePool(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	legacy := view.PoolSettings
	legacy.Placement = nil
	legacy.IdleSeconds = 600
	if err := spriteOps.UpdateSpritePool(t.Context(), scope, legacy, nil); err != nil {
		t.Fatal(err)
	}
	updated, err := spriteOps.ReadSpritePool(t.Context(), scope)
	if err != nil || updated.Placement == nil || *updated.Placement != *settings.Placement || updated.IdleSeconds != 600 {
		t.Fatalf("legacy PUT changed placement: %+v err=%v", updated, err)
	}
	if err := spriteOps.UpdateSpritePool(t.Context(), scope, legacy, nil); err == nil {
		t.Fatal("stale settings revision accepted")
	}
}

func TestClaimSourceAvailabilityFollowsCurrentSource(t *testing.T) {
	t.Parallel()
	f := placementNativeFixture(t, hubfixture.Config{})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	holder := placementFixtureRunner(t, f, "source-runner", "source", false, 2, "gpt-6.1-sol", "test-model")
	other := placementFixtureRunner(t, f, "other-runner", "other", false, 2, "gpt-6.1-sol", "test-model")
	issue := f.Create(t, "source pinned to its runner")
	item := f.Base + "/work-items/" + string(issue.WorkItemID)
	claim := func(r hubfixture.Runner, session string, want int) tracker.NativeLease {
		t.Helper()
		var current tracker.NativeIssue
		hubfixture.Decode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, item, f.Token, nil), &current)
		response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, current, session))
		var lease tracker.NativeLease
		if hubfixture.RequireStatus(t, response, want); want == http.StatusOK {
			hubfixture.Decode(t, response, &lease)
		} else {
			hubfixture.RequireCode(t, response, want, "no_claimable_work")
		}
		return lease
	}
	publish := func(key string, input tracker.ChangeVersionInput, bundle []byte, expected, change string) tracker.ChangeVersion {
		t.Helper()
		response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, item+"/changes/"+change+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: key}, ExpectedVersionID: expected, ChangeVersionInput: input, SourceBundle: bundle})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var version tracker.ChangeVersion
		hubfixture.Decode(t, response, &version)
		return version
	}
	release := func(r hubfixture.Runner, lease tracker.NativeLease) {
		hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", r.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
	}
	lease := claim(holder, "holder-first", http.StatusOK)
	event := hubfixture.StartedEvent(lease)
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, item+"/events", holder.Redemption.Credential, event), http.StatusOK)
	event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Handoff = "run.checkpointed", "holder-local-checkpoint", 2, hubfixture.Checkpoint()
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, item+"/events", holder.Redemption.Credential, event), http.StatusOK)
	var change tracker.ChangeRequest
	hubfixture.Decode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, item+"/changes", f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "source-change"}, Title: "Source pinned change"}), &change)
	unsourced := publish("unsourced-version", hubfixture.ChangeInput(), nil, "", change.ID)
	release(holder, lease)
	claim(other, "other-refused", http.StatusConflict)
	claim(other, "other-refused", http.StatusConflict)
	var evidence tracker.NativeRuntimeEvidence
	hubfixture.Decode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, item+"/runtime", f.Token, nil), &evidence)
	want := fmt.Sprintf("Change %s version %s has no verified Hub source; recapture the exact head on source runner %s", change.ID, unsourced.ID, holder.Binding.MachineID)
	if evidence.LatestDecision == nil || evidence.LatestDecision.Data.Decision == nil || *evidence.LatestDecision.Data.Decision != (tracker.NativeSchedulerDecision{RunnerID: other.Binding.RunnerID, Source: "native_runner_routing", Outcome: "skipped", Reason: want, At: evidence.LatestDecision.Data.Decision.At, WorkItemRevision: evidence.LatestDecision.Data.Decision.WorkItemRevision}) {
		t.Fatalf("source refusal decision=%#v", evidence.LatestDecision)
	}
	for _, entry := range evidence.Admission {
		if refused := entry.Outcome == "skipped" && entry.Reason == want; refused != (entry.RunnerID == other.Binding.RunnerID) {
			t.Fatalf("admission explanation disagrees with the claim source decision: %#v", entry)
		}
	}
	if len(evidence.Admission) != 2 {
		t.Fatalf("admission explanation entries=%#v", evidence.Admission)
	}
	release(holder, claim(holder, "holder-second", http.StatusOK))
	input := hubfixture.ChangeInput()
	publish("sourced-version", input, changeTestSource(t, &input), unsourced.ID, change.ID)
	claim(other, "other-after-source", http.StatusOK)
}

func TestClaimScanSkipsUnreadableSourceCheckpoint(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		bad    int
		damage func(*testing.T, *sql.DB, *hubfixture.MemoryDetails, []leasestore.Attempt)
		status int
	}{
		{"missing across a page boundary", claimapi.NativeClaimCandidatePageSize, func(_ *testing.T, _ *sql.DB, objects *hubfixture.MemoryDetails, attempts []leasestore.Attempt) {
			keys := make([]string, 0, len(attempts))
			for _, attempt := range attempts {
				keys = append(keys, *attempt.CheckpointObjectKey)
			}
			objects.Delete(keys...)
		}, http.StatusConflict},
		{"corrupt", 1, func(_ *testing.T, _ *sql.DB, objects *hubfixture.MemoryDetails, attempts []leasestore.Attempt) {
			for _, attempt := range attempts {
				objects.Set(*attempt.CheckpointObjectKey, []byte(`{"resume":`))
			}
		}, http.StatusConflict},
		{"run events missing", 1, func(t *testing.T, admin *sql.DB, _ *hubfixture.MemoryDetails, attempts []leasestore.Attempt) {
			for _, attempt := range attempts {
				tx, err := admin.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(t.Context(), "SET LOCAL session_replication_role=replica"); err != nil {
					t.Fatal(err)
				}
				result, err := tx.ExecContext(t.Context(), `DELETE FROM collaboration_events WHERE organization_id=$1 AND attempt_id=$2`, attempt.OrganizationID, attempt.ID)
				if err != nil {
					t.Fatal(err)
				}
				if count, err := result.RowsAffected(); err != nil || count == 0 {
					t.Fatalf("deleted run events=%d error=%v", count, err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
		}, http.StatusConflict},
		{"storage outage", 1, func(_ *testing.T, _ *sql.DB, objects *hubfixture.MemoryDetails, _ []leasestore.Attempt) {
			objects.SetBeforeRead(func(context.Context) error { return errors.New("object store unavailable") })
		}, http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			objects := hubfixture.NewMemoryDetails()
			f := placementNativeFixture(t, hubfixture.Config{RunDetails: objects})
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			runner := hubfixture.PrepareRunnerForScope(t, f, "projects", runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
			runner.Enroll(t)
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				return w.UpdateRunnerCapacityConfig(t.Context(), runner.Binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Hub.Config.Clock()})
			})
			request := func(session string, item tracker.NativeWorkItemID) tracker.NativeClaim {
				return tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, WorkItemID: item, MachineID: runner.Binding.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
			}
			var items []tracker.NativeWorkItemID
			for index := range test.bad {
				issue := f.Create(t, fmt.Sprintf("unreadable checkpoint %03d", index))
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, request(fmt.Sprintf("bad-%03d", index), issue.WorkItemID))
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, response, &lease)
				event := hubfixture.StartedEvent(lease)
				path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, path, runner.Redemption.Credential, event), http.StatusOK)
				event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Handoff = "run.checkpointed", "bad-checkpoint", 2, hubfixture.Checkpoint()
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, path, runner.Redemption.Credential, event), http.StatusOK)
				itemPath := f.Base + "/work-items/" + string(issue.WorkItemID)
				var change tracker.ChangeRequest
				hubfixture.Decode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, itemPath+"/changes", f.Token, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("bad-change-%03d", index)}, Title: "Unverified change"}), &change)
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, itemPath+"/changes/"+change.ID+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("bad-version-%03d", index)}, ChangeVersionInput: hubfixture.ChangeInput()}), http.StatusOK)
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
				items = append(items, issue.WorkItemID)
			}
			healthy := f.Create(t, "healthy after unreadable checkpoints").WorkItemID
			var attempts []leasestore.Attempt
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				for index, id := range append(items, healthy) {
					entry, err := w.QueueEntry(t.Context(), f.Project.ID, id, string(f.Project.ID))
					if err != nil {
						return err
					}
					entry.Priority, entry.Rank = new(int64(0)), fmt.Sprintf("%05d", index)
					if err := w.PutQueueEntry(t.Context(), entry); err != nil {
						return err
					}
					if id == healthy {
						continue
					}
					item, err := w.WorkItem(t.Context(), f.Project.ID, id)
					if err != nil {
						return err
					}
					attempt, err := w.(leasestore.CheckpointAttemptReader).SourceCheckpointAttempt(t.Context(), item.ID)
					if err != nil {
						return err
					}
					attempts = append(attempts, attempt)
				}
				return nil
			})
			test.damage(t, f.Hub.Admin, objects, attempts)
			if test.status == http.StatusConflict {
				hubfixture.RequireCode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, request("explicit-damaged", items[0])), http.StatusConflict, "no_claimable_work")
			}
			if test.bad > 1 {
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, request("scan-first-page", "")), test.status)
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", runner.Redemption.Credential, request("scan", ""))
			if test.status != http.StatusConflict {
				hubfixture.RequireStatus(t, response, test.status)
				return
			}
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			hubfixture.Decode(t, response, &lease)
			if lease.WorkItemID != healthy {
				t.Fatalf("scan claimed %s, want healthy %s", lease.WorkItemID, healthy)
			}
			var decision tracker.CollaborationEvent
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				rows, err := r.(eventstore.SchedulerDecisionReader).SchedulerDecisions(t.Context(), f.Project.ID, items[0])
				if err != nil || rows.Latest == nil {
					return errors.Join(err, corestore.ErrNotFound)
				}
				decision, err = eventstore.NewContent(f.Hub.Config.RunDetails).Event(t.Context(), *rows.Latest)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if decision.Data.Decision == nil || decision.Data.Decision.Source != "native_runner_routing" || decision.Data.Decision.Outcome != "skipped" || !strings.Contains(decision.Data.Decision.Reason, "is unreadable; restore and verify source") {
				t.Fatalf("unreadable checkpoint diagnostic=%#v", decision.Data.Decision)
			}
		})
	}
}
