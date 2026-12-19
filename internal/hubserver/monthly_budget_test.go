package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

func monthlyBudgetRunner(t *testing.T, f nativeFixture, name, account string, sprite bool, capacity int, models ...string) runnerFixture {
	t.Helper()
	r := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.redemption.Hostname, r.redemption.Capacity = name, capacity
	if sprite {
		r.redemption.SpriteName = name
	}
	r.enroll(t)
	report := capacityReport(f.service.config.Clock())
	report.Models, report.MaxConcurrent, report.SharedAccountAlias = models, capacity, account
	publishCapacity(t, f, r, report)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.UpdateRunnerCapacityConfig(t.Context(), r.binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, Manageable: true, ObservedAt: f.service.config.Clock()})
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

func monthlyBudgetAdmission(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID) bool {
	t.Helper()
	var admitted bool
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.WorkItem(t.Context(), f.project.ID, item)
		if err != nil {
			return err
		}
		_, err = r.BillingMonthlyAdmission(t.Context(), tracker.WorkItemID(row.ID))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		admitted = err == nil
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return admitted
}

func monthlyBudgetQueuePriority(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID) {
	t.Helper()
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.QueueEntry(t.Context(), f.project.ID, item, string(f.project.ID))
		if err != nil {
			return err
		}
		row.Priority = new(int64)
		return w.PutQueueEntry(t.Context(), row)
	}); err != nil {
		t.Fatal(err)
	}
}

func monthlyBudgetState(t *testing.T, f nativeFixture, item tracker.NativeWorkItemID, state string) tracker.NativeIssue {
	t.Helper()
	snapshot := readWorkItem(t, f, item, "")
	var updated corestore.WorkItem
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		current, err := w.WorkItem(t.Context(), f.project.ID, item)
		if err != nil {
			return err
		}
		current.WorkflowStateName = &state
		updated, err = w.UpdateWorkItem(t.Context(), current)
		if err != nil {
			return err
		}
		queue, err := w.QueueEntry(t.Context(), f.project.ID, item, string(f.project.ID))
		if err != nil {
			return err
		}
		queue.State = state
		return w.PutQueueEntry(t.Context(), queue)
	}); err != nil {
		t.Fatal(err)
	}
	snapshot.State, snapshot.Revision, snapshot.UpdatedAt, snapshot.LastActivityAt = state, tracker.Revision(updated.Revision), updated.NativeUpdatedAt, updated.LastActivityAt
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	version, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: item, RecordID: string(item), Revision: updated.Revision}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateCollaborationVersion(t.Context(), version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func monthlyBudgetDrainPolicy(t *testing.T, f nativeFixture) policy.Descriptor {
	t.Helper()
	var states []tracker.NativeState
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		for _, name := range []string{"In Review", "Rework", "Merging", "Blocked", "Backlog"} {
			exists := false
			for _, state := range project.States {
				exists = exists || strings.EqualFold(state.Name, name)
			}
			if !exists {
				project.States = append(project.States, tracker.NativeState{Name: name, Dispatchable: name != "Blocked" && name != "Backlog"})
			}
		}
		for i := range project.States {
			project.States[i].Transitions = nil
			for _, target := range project.States {
				if target.Name != project.States[i].Name {
					project.States[i].Transitions = append(project.States[i].Transitions, target.Name)
				}
			}
		}
		project, err = w.UpdateProjectRecord(t.Context(), project)
		states = project.States
		return err
	}); err != nil {
		t.Fatal(err)
	}
	descriptor := hubTestPolicy()
	descriptor.Workflow = &policy.Workflow{Source: "WORKFLOW.md", Revision: descriptor.SourceRevision, States: states}
	descriptor = descriptor.WithID()
	approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
	return descriptor
}

func setMonthlyBudgetFixture(t *testing.T, f nativeFixture, organization bool, p budget.MonthlyPolicy) {
	t.Helper()
	path := f.base + "/monthly-budget"
	if organization {
		path = "/api/v2/organizations/" + string(f.project.OrganizationID) + "/monthly-budget"
	}
	var current monthlyBudgetSettings
	response := performHubAPIRequest(t, f.service, http.MethodGet, path, testHubAdminToken, nil)
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &current)
	request := monthlyBudgetRequest{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("budget-%t-%d", organization, current.Revision)}, ExpectedRevision: current.Revision, Policy: p}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, path, testHubAdminToken, request), http.StatusOK)
}

func TestSelectedBillingLeaseAllowsDisabledPolicyAndFailsClosedWhenEnabled(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	f.service.registerCostUsageRoutes(f.service.echo)
	r := monthlyBudgetRunner(t, f, "selected-budget", "budget", true, 2, "test-model", "gpt-6.1-sol")
	issue := f.create(t, "selected-budget")
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issue, "selected-budget"))
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	result, err := usagePostgresAdmin(t, f.service).ExecContext(t.Context(), `DELETE FROM monthly_budget_leases WHERE organization_id=$1 AND lease_id=$2`, f.project.OrganizationID, lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		t.Fatalf("missing exposure fixture removed=%d error=%v", count, err)
	}
	check := func() error {
		return f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			return checkMonthlyLeasePG(t.Context(), r, f.project.ID, string(lease.ID), now)
		})
	}
	if err := check(); err != nil {
		t.Fatalf("disabled selected policy refused existing lease: %v", err)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/renew", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, TotalMicros: new(int64(1000))})
	if err := check(); !errors.Is(err, ErrBillingBudgetUnavailable) {
		t.Fatalf("enabled selected policy error = %v", err)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/renew", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusServiceUnavailable)
}

func monthlyPolicyFixture(t *testing.T, f nativeFixture, subscription bool) policy.Descriptor {
	t.Helper()
	descriptor := hubTestPolicy()
	if subscription {
		cfg := config.Default()
		cfg.Tracker.Kind = config.TrackerHubNative
		cfg.Budget.BillingMode = config.BillingModeSubscription
		resolved, err := config.ResolvePolicy(config.Workflow{Config: cfg})
		if err != nil {
			t.Fatal(err)
		}
		descriptor = resolved
	}
	approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
	return descriptor
}

func TestMonthlyBudgetAdmission(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                               string
		organization, subscription, sprite bool
		policy                             budget.MonthlyPolicy
		allowed                            bool
		directBeforePolicy                 bool
	}{
		{name: "org Sprite blocks Sprite", organization: true, sprite: true, policy: budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64)}},
		{name: "project Sprite allows local subscription", subscription: true, policy: budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64)}, allowed: true},
		{name: "local paid API remains billable", policy: budget.MonthlyPolicy{Enabled: true, RunnerMicros: new(int64)}},
		{name: "local subscription is free", subscription: true, policy: budget.MonthlyPolicy{Enabled: true, RunnerMicros: new(int64), TotalMicros: new(int64)}, allowed: true},
		{name: "Luna does not block runner", policy: budget.MonthlyPolicy{Enabled: true, LunaMicros: new(int64)}, allowed: true},
		{name: "total constrains paid Sprite", sprite: true, policy: budget.MonthlyPolicy{Enabled: true, TotalMicros: new(int64)}},
		{name: "disabled zero remains inert", sprite: true, policy: budget.MonthlyPolicy{SpriteMicros: new(int64)}, allowed: true},
		{name: "existing direct subscription remains free", directBeforePolicy: true, subscription: true, policy: budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, RunnerMicros: new(int64), TotalMicros: new(int64)}, allowed: true},
		{name: "existing direct paid API is stopped", directBeforePolicy: true, policy: budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, RunnerMicros: new(int64)}},
		{name: "existing direct Sprite is stopped", directBeforePolicy: true, sprite: true, policy: budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64)}},
		{name: "project Sprite blocks Sprite", sprite: true, policy: budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDefaultNativeFixture(t, Config{Workspace: &WorkspaceConfig{Enabled: true}})
			f.service.registerCostUsageRoutes(f.service.echo)
			if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
				t.Fatal(err)
			}
			descriptor := monthlyPolicyFixture(t, f, test.subscription)
			r := monthlyBudgetRunner(t, f, "budget-runner", "budget", test.sprite, 2, "test-model", "gpt-6.1-sol")
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
				machine, err := reader.Machine(t.Context(), string(r.binding.MachineID))
				if err != nil {
					return err
				}
				runnerAPI := true
				if descriptor.Configuration != nil {
					workflow, err := hubrecords.ProjectPolicyWorkflow(t.Context(), string(f.project.OrganizationID)+"/"+string(f.project.ID), descriptor)
					if err != nil {
						return err
					}
					runnerAPI = workflow.Config.Budget.EffectiveBillingMode() == config.BillingModeMetered
				}
				for _, workspace := range []bool{false, true} {
					exposure := monthlyCostExposure(machine, workspace, runnerAPI)
					if exposure.SpriteInfrastructure != test.sprite || exposure.RunnerAPI != (!workspace && !test.subscription) {
						t.Fatalf("workspace=%v exposure=%+v", workspace, exposure)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID+"_second", corestore.Serving, func(reader tenantstore.Reader) error {
				_, err := reader.Machine(t.Context(), string(r.binding.MachineID))
				return err
			}); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("cross-organization machine exposed budget facts: %v", err)
			}
			workspace := f.createIndependent(t, "monthly workspace exposure")
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
				now := f.service.config.Clock()
				id := workspacesession.NewID()
				if _, err := writer.(postgres.WorkspaceWriter).CreateWorkspaceSession(t.Context(), postgres.WorkspaceCreate{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, ID: id, SubjectWorkItemID: string(workspace.WorkItemID), Ref: "refs/heads/example", Requires: []string{workspacesession.CapabilityFiles}, IdleTimeoutSeconds: 300, ExpiresAt: now.Add(time.Hour), RequestedExpiresAt: now.Add(time.Hour), CreatedBy: "test_hub_admin", CreatedAt: now}); err != nil {
					return err
				}
				if err := writer.ReplaceRunnerWorkspaceReport(t.Context(), r.binding.RunnerID, workspacesession.Capabilities{Files: true}, ""); err != nil {
					return err
				}
				return writer.PutWorkspaceItem(t.Context(), claimstore.WorkspaceItem{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: workspace.WorkItemID, WorkspaceID: id, CreatedAt: now})
			}); err != nil {
				t.Fatal(err)
			}
			workspaceRequest := providerClaim(r, workspace, "workspace-exposure")
			workspaceRequest.PolicyID, workspaceRequest.ProviderCandidates = descriptor.ID, nil
			workspaceRequest.Capabilities = []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}
			workspaceResponse := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, workspaceRequest)
			requireNativeStatus(t, workspaceResponse, http.StatusOK)
			var workspaceLease tracker.NativeLease
			decodeHubResponse(t, workspaceResponse, &workspaceLease)
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
				exposure, err := reader.BillingMonthlyLease(t.Context(), workspaceLease.ID)
				if err != nil {
					return err
				}
				if exposure.RunnerAPI || exposure.LunaAPI || exposure.SpriteInfrastructure != test.sprite {
					t.Fatalf("persisted workspace exposure=%+v", exposure)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(workspaceLease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: workspaceLease.FencingToken, Reason: "completed"}), http.StatusNoContent)
			monthlyBudgetState(t, f, workspace.WorkItemID, "Done")
			issue := f.create(t, "budget issue")
			var directLease tracker.NativeLease
			if test.directBeforePolicy {
				request := providerClaim(r, issue, "direct-before-budget")
				request.PolicyID = descriptor.ID
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
				requireNativeStatus(t, response, http.StatusOK)
				decodeHubResponse(t, response, &directLease)
			}
			setMonthlyBudgetFixture(t, f, test.organization, test.policy)
			if test.organization {
				setMonthlyBudgetFixture(t, f, false, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64(1000000)), RunnerMicros: new(int64(1000000))})
			}
			request := providerClaim(r, issue, "monthly-admission")
			request.PolicyID = descriptor.ID
			status := http.StatusConflict
			if test.allowed {
				status = http.StatusOK
			}
			var claimed tracker.NativeLease
			if test.directBeforePolicy {
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(directLease.ID)+"/renew", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: directLease.FencingToken, TTLSeconds: 90})
				requireNativeStatus(t, response, status)
				claimed = directLease
			} else {
				response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
				requireNativeStatus(t, response, status)
				if test.allowed {
					decodeHubResponse(t, response, &claimed)
				}
			}
			if claimed.ID != "" {
				if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
					exposure, err := reader.BillingMonthlyLease(t.Context(), claimed.ID)
					if err != nil {
						return err
					}
					if exposure.SpriteInfrastructure != test.sprite || exposure.RunnerAPI != !test.subscription || exposure.LunaAPI {
						t.Fatalf("persisted claim exposure=%+v", exposure)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			var admissions int
			if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT count(*) FROM monthly_budget_admissions WHERE organization_id=$1`, f.project.OrganizationID).Scan(&admissions); err != nil {
				t.Fatal(err)
			}
			want := 0
			if test.allowed || test.directBeforePolicy {
				want = 1
			}
			if admissions != want {
				t.Fatalf("admissions=%d, want %d", admissions, want)
			}
		})
	}
}

func TestMonthlyBudgetHistoricalAdmissionsCannotFundNewClaims(t *testing.T) {
	t.Parallel()
	for _, organization := range []bool{true, false} {
		for _, archived := range []bool{false, true} {
			t.Run(fmt.Sprintf("organization=%t/archived=%t", organization, archived), func(t *testing.T) {
				now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
				first := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
				first.service.registerCostUsageRoutes(first.service.echo)
				second := newNativeFixture(t, first.service, first.project.OrganizationID+"_second", "Example second project")
				for i, f := range []nativeFixture{first, second} {
					t.Run(fmt.Sprint("tenant-", i), func(t *testing.T) {
						monthlyPolicyFixture(t, f, false)
						r := monthlyBudgetRunner(t, f, fmt.Sprint("example-budget-", i), "budget", true, 2, "test-model", "gpt-6.1-sol")
						if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
							return w.UpdateRunnerCapacityConfig(t.Context(), r.binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 2, ClientLimit: 2, RuntimeLimit: 2, Manageable: true, ObservedAt: now})
						}); err != nil {
							t.Fatal(err)
						}
						setMonthlyBudgetFixture(t, f, organization, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64(20000))})
						claim := func(issue tracker.NativeIssue, session string) tracker.NativeLease {
							t.Helper()
							response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issue, session+fmt.Sprint(i)))
							requireNativeStatus(t, response, http.StatusOK)
							var lease tracker.NativeLease
							decodeHubResponse(t, response, &lease)
							return lease
						}
						release := func(lease tracker.NativeLease) {
							t.Helper()
							requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
						}
						issue := f.create(t, "Example completed work")
						lease := claim(issue, "first")
						active := f.createIndependent(t, "Example ongoing work")
						activeLease := claim(active, "active")
						observation := costTestObservation("cpu", now.Add(-time.Hour), now)
						observation.AmountMicros, observation.Quantity = new(int64(30000)), new(3.0)
						if _, err := recordPostgresTestCost(t, f.service.database, string(f.project.OrganizationID), string(f.project.ID), observation, now); err != nil {
							t.Fatal(err)
						}
						if replay := claim(active, "active"); replay.ID != activeLease.ID || replay.FencingToken != activeLease.FencingToken {
							t.Fatalf("drain replay changed lease: got %+v, want %+v", replay, activeLease)
						}
						release(lease)
						for _, state := range []string{"Done", "Todo"} {
							path := f.base + "/work-items/" + string(issue.WorkItemID)
							var request any = tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-" + state}, ExpectedRevision: issue.Revision, State: state, Reason: "user_requested"}
							path += "/workflow"
							if archived {
								action := "archive"
								if state == "Todo" {
									action = "restore"
								}
								path = f.base + "/work-items/" + string(issue.WorkItemID) + "/" + action
								request = archiveRequest(issue, action)
							}
							response := performHubAPIRequest(t, f.service, http.MethodPost, path, f.token, request)
							requireNativeStatus(t, response, http.StatusOK)
							decodeHubResponse(t, response, &issue)
						}
						release(activeLease)
						continued := claim(active, "continue")
						if continued.ID == activeLease.ID || continued.FencingToken <= activeLease.FencingToken {
							t.Fatalf("active continuation lost fencing: before=%+v after=%+v", activeLease, continued)
						}
						release(continued)
						response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issue, "reopened"+fmt.Sprint(i)))
						requireNativeStatus(t, response, http.StatusConflict)
						var refusal struct {
							hubapi.APIErrorResponse
							Details struct {
								Budget budget.MonthlyDecision `json:"monthly_budget"`
							} `json:"details"`
						}
						decodeHubResponse(t, response, &refusal)
						if refusal.Code != "provider_capacity" || refusal.Details.Budget.Allowed || len(refusal.Details.Budget.Exhausted) != 1 {
							t.Fatalf("budget refusal=%+v", refusal)
						}
						wantScope := "project"
						if organization {
							wantScope = "organization"
						}
						exhausted := refusal.Details.Budget.Exhausted[0]
						if exhausted.Scope != wantScope || exhausted.Bucket != budget.SpriteInfrastructure || exhausted.CurrentMicros != 30000 || exhausted.CapMicros != 20000 {
							t.Fatalf("budget exhaustion=%+v", exhausted)
						}
						var leases, admissions int
						if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM leases WHERE organization_id=$1),(SELECT count(*) FROM monthly_budget_admissions WHERE organization_id=$1)`, f.project.OrganizationID).Scan(&leases, &admissions); err != nil {
							t.Fatal(err)
						}
						if leases != 3 || admissions != 1 {
							t.Fatalf("refused claim changed lifecycle: leases=%d admissions=%d, want 3 and 1", leases, admissions)
						}
						setMonthlyBudgetFixture(t, f, organization, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64(30001))})
						release(claim(issue, "recovered"))
					})
				}
			})
		}
	}
}

func TestMonthlyBudgetDrainLifecycle(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	var logs hostedLogBuffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("server logs:\n%s", logs.String())
		}
	})
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	f.service.registerCostUsageRoutes(f.service.echo)
	descriptor := monthlyBudgetDrainPolicy(t, f)
	claimRequest := func(r runnerFixture, issue tracker.NativeIssue, session string) tracker.NativeClaim {
		request := providerClaim(r, issue, session)
		request.PolicyID = descriptor.ID
		return request
	}
	r := monthlyBudgetRunner(t, f, "sprite-budget", "budget", true, 2, "test-model", "gpt-6.1-sol")
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	admitted := f.create(t, "admitted")
	request := claimRequest(r, admitted, "first-admission")
	var lease tracker.NativeLease
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &lease)
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64)})
	release := func() {
		t.Helper()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/release", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
	}
	release()
	if err := f.service.Close(); err != nil {
		t.Fatal(err)
	}
	f.service = reopenPostgresNativeService(t, f.service)
	f.service.registerCostUsageRoutes(f.service.echo)
	if !monthlyBudgetAdmission(t, f, admitted.WorkItemID) {
		t.Fatal("restart lost cohort")
	}
	fresh := f.create(t, "new Todo")
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claimRequest(r, fresh, "fresh")), http.StatusConflict)
	monthlyBudgetQueuePriority(t, f, fresh.WorkItemID)
	request = claimRequest(r, admitted, "ranked-drain")
	request.WorkItemID = ""
	request.ProviderCandidates = append(request.ProviderCandidates, claimRequest(r, fresh, "fresh-candidate").ProviderCandidates...)
	response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &lease)
	if lease.WorkItemID != admitted.WorkItemID {
		t.Fatal("exhausted new urgent issue displaced drain continuation")
	}
	release()
	for i := range 100 {
		item := f.create(t, fmt.Sprintf("closed admission %d", i))
		monthlyBudgetQueuePriority(t, f, item.WorkItemID)
	}
	allowed, err := monthlySpriteAllowed(t.Context(), nil, scope, f.service.config.Clock(), f.service.config.TenantRepository)
	if err != nil || !allowed {
		t.Fatalf("ranked cohort beyond first page lost Sprite continuation: %t %v", allowed, err)
	}
	allowed, err = monthlySpriteAllowed(t.Context(), nil, hubscope.NativeScope{Organization: scope.Organization}, f.service.config.Clock(), f.service.config.TenantRepository)
	if err != nil || !allowed {
		t.Fatalf("organization Sprite lifecycle lost the admitted cohort: %t %v", allowed, err)
	}
	backlog := f.create(t, "untouched Backlog")
	backlog = monthlyBudgetState(t, f, backlog.WorkItemID, "Backlog")
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, claimRequest(r, backlog, "backlog")), http.StatusConflict)
	savedBacklog := readWorkItem(t, f, backlog.WorkItemID, "")
	if savedBacklog.State != "Backlog" {
		t.Fatal("budget promoted Backlog")
	}
	for _, state := range []string{"In Progress", "In Review", "Rework", "Merging"} {
		admitted = monthlyBudgetState(t, f, admitted.WorkItemID, state)
		retained, err := monthlyBudgetRetainsRunner(t.Context(), nil, scope, r.binding.MachineID, f.service.config.TenantRepository)
		if err != nil || !retained {
			t.Fatalf("%s lost retained Sprite workspace: %t %v", state, retained, err)
		}
		if state == "Merging" {
			if !monthlyBudgetAdmission(t, f, admitted.WorkItemID) {
				t.Fatal("merge cohort was lost")
			}
			decision, err := checkMonthlyBudget(t.Context(), nil, scope, budget.CostExposure{SpriteInfrastructure: true, RunnerAPI: true}, true, f.service.config.Clock(), f.service.config.TenantRepository)
			if err != nil || !decision.Allowed {
				t.Fatalf("merge drain=%+v err=%v", decision, err)
			}
			continue
		}
		request = claimRequest(r, admitted, "continue-"+state)
		response = performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, request)
		requireNativeStatus(t, response, http.StatusOK)
		decodeHubResponse(t, response, &lease)
		release()
	}
	for _, state := range []string{"Blocked", "Done"} {
		admitted = monthlyBudgetState(t, f, admitted.WorkItemID, state)
		if monthlyBudgetAdmission(t, f, admitted.WorkItemID) {
			t.Fatalf("%s retained admission", state)
		}
	}
}

func TestMonthlyBudgetConcurrentAndDirectClaims(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	f.service.registerCostUsageRoutes(f.service.echo)
	monthlyPolicyFixture(t, f, false)
	r := monthlyBudgetRunner(t, f, "concurrent-budget", "budget", false, 8, "test-model", "gpt-6.1-sol")
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, RunnerMicros: new(int64)})
	issue := f.create(t, "concurrent")
	requests := make([]*http.Request, 8)
	for i := range requests {
		input := providerClaim(r, issue, fmt.Sprint("direct-", i))
		input.ProviderCandidates = nil
		requests[i] = newHubAPIRequest(t, http.MethodPost, f.base+"/claims", r.redemption.Credential, input)
	}
	var wg sync.WaitGroup
	outcomes := make(chan *httptest.ResponseRecorder, len(requests))
	for _, request := range requests {
		wg.Go(func() {
			response := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(response, request)
			outcomes <- response
		})
	}
	wg.Wait()
	close(outcomes)
	for response := range outcomes {
		requireNativeCode(t, response, http.StatusConflict, "provider_capacity")
	}
	requireNativeCode(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issue, "native-next")), http.StatusConflict, "provider_capacity")
	var count int
	if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT count(*) FROM leases WHERE organization_id=$1`, f.project.OrganizationID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("exhaustion admitted %d leases", count)
	}
}

func TestMonthlyBudgetHardStopAndRecovery(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	f.service.registerCostUsageRoutes(f.service.echo)
	monthlyPolicyFixture(t, f, false)
	r := monthlyBudgetRunner(t, f, "hard-budget", "budget", true, 2, "test-model", "gpt-6.1-sol")
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	issue := f.create(t, "hard-stop")
	var lease tracker.NativeLease
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", r.redemption.Credential, providerClaim(r, issue, "hard-first"))
	requireNativeStatus(t, response, http.StatusOK)
	decodeHubResponse(t, response, &lease)
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64(20000))})
	renewal := func(want int) {
		t.Helper()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/leases/"+string(lease.ID)+"/renew", r.redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), want)
	}
	renewal(http.StatusOK)
	o := costTestObservation("cpu", now.Add(-time.Hour), now)
	if _, err := recordPostgresTestCost(t, f.service.database, string(scope.Organization), string(scope.Project), o, now); err != nil {
		t.Fatal(err)
	}
	renewal(http.StatusConflict)
	allowed, err := monthlySpriteAllowed(t.Context(), nil, scope, now, f.service.config.TenantRepository)
	if err != nil || allowed {
		t.Fatalf("hard-stop wake=%t err=%v", allowed, err)
	}
	current := readWorkItem(t, f, issue.WorkItemID, "")
	if current.State != issue.State || current.Revision != issue.Revision || current.Body != issue.Body {
		t.Fatal("hard stop changed issue evidence")
	}
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64(20001))})
	renewal(http.StatusOK)
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64(20000))})
	renewal(http.StatusConflict)
	next := now.AddDate(0, 1, 0)
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		return checkMonthlyLeasePG(t.Context(), reader, scope.Project, string(lease.ID), next)
	}); err != nil {
		t.Fatalf("rollover did not recover: %v", err)
	}
}

func TestMonthlyBudgetCorrectionsAndSettingsAuthority(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC)
	f := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }})
	f.service.registerCostUsageRoutes(f.service.echo)
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	o := costTestObservation("cpu", now.Add(-time.Hour), now)
	if _, err := recordPostgresTestCost(t, f.service.database, string(scope.Organization), string(scope.Project), o, now); err != nil {
		t.Fatal(err)
	}
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64(20000)), TotalMicros: new(int64(20001))})
	t.Run("spend exhaustion", func(t *testing.T) {
		decision, err := checkMonthlyBudget(t.Context(), nil, scope, budget.CostExposure{SpriteInfrastructure: true}, false, now, f.service.config.TenantRepository)
		if err != nil || decision.Allowed || len(decision.Exhausted) != 1 {
			t.Fatalf("PostgreSQL monthly budget must evaluate recorded spend: decision=%+v err=%v", decision, err)
		}
	})
	o.Revision = 2
	o.AmountMicros = nil
	o.Quantity = new(1.0)
	if _, err := recordPostgresTestCost(t, f.service.database, string(scope.Organization), string(scope.Project), o, now); err != nil {
		t.Fatal(err)
	}
	t.Run("corrected spend", func(t *testing.T) {
		decision, err := checkMonthlyBudget(t.Context(), nil, scope, budget.CostExposure{SpriteInfrastructure: true}, false, now, f.service.config.TenantRepository)
		if err != nil || !decision.Allowed {
			t.Fatalf("PostgreSQL monthly budget must apply the recorded correction: decision=%+v err=%v", decision, err)
		}
	})
	request := monthlyBudgetRequest{Mutation: tracker.Mutation{IdempotencyKey: "worker-settings"}, Policy: budget.MonthlyPolicy{Enabled: true}}
	t.Run("worker cannot change settings", func(t *testing.T) {
		runner := prepareRunner(t, f, "read")
		runner.enroll(t)
		worker := runner.redemption.Credential
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/monthly-budget", worker, request), http.StatusForbidden)
	})
	t.Run("stale revision is rejected", func(t *testing.T) {
		request.ExpectedRevision = 0
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPut, "/api/v2/organizations/"+string(scope.Organization)+"/monthly-budget", testHubAdminToken, request), http.StatusConflict)
	})
	t.Run("rejected writes preserve audit count", func(t *testing.T) {
		var versions int
		if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT count(*) FROM monthly_budget_policies WHERE organization_id=$1`, scope.Organization).Scan(&versions); err != nil {
			t.Fatal(err)
		}
		if versions != 1 {
			t.Fatalf("settings audit has %d versions", versions)
		}
	})
	t.Run("negative cap is rejected", func(t *testing.T) {
		request := monthlyBudgetRequest{Mutation: tracker.Mutation{IdempotencyKey: "negative-cap"}, ExpectedRevision: 1, Policy: budget.MonthlyPolicy{Enabled: true, RunnerMicros: new(int64(-1))}}
		requireNativeCode(t, performHubAPIRequest(t, f.service, http.MethodPut, "/api/v2/organizations/"+string(scope.Organization)+"/monthly-budget", testHubAdminToken, request), http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestMonthlyBudgetClaimsApplyCorrectionsAcrossTenants(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	first := newDefaultNativeFixture(t, Config{Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	first.service.registerCostUsageRoutes(first.service.echo)
	second := newNativeFixture(t, first.service, first.project.OrganizationID+"_second", "Example second project")
	admin := usagePostgresAdmin(t, first.service)
	poolConfig, err := first.service.config.Postgres.Connection.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	pgtransport.Configure(poolConfig)
	poolConfig.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	measured, err := postgres.NewRepository(t.Context(), pool, postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	first.service.config.TenantRepository, first.service.config.AccessRepository = measured, measured
	first.service.database.billingRepository = measured
	projectRecordDatabases.Store(measured, admin)
	t.Cleanup(func() { projectRecordDatabases.Delete(measured) })
	fixtures := []nativeFixture{first, second}
	runners := make([]runnerFixture, len(fixtures))
	issues := make([][]tracker.NativeIssue, len(fixtures))
	for i, f := range fixtures {
		monthlyPolicyFixture(t, f, false)
		runners[i] = monthlyBudgetRunner(t, f, fmt.Sprint("example-budget-", i), "budget", true, 8, "test-model", "gpt-6.1-sol")
		if err := measured.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			return w.UpdateRunnerCapacityConfig(t.Context(), runners[i].binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: now})
		}); err != nil {
			t.Fatal(err)
		}
		for number := range 6 {
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: tracker.NativeWorkItemID(hubapi.NewID("wi")), Number: number + 1, Revision: 1, Profile: "native"}, Title: fmt.Sprint("Example issue ", number), Body: workItemRecordBody, State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "test_hub_admin"}, CreatedAt: now, UpdatedAt: now}
			raw, err := json.Marshal(issue)
			if err != nil {
				t.Fatal(err)
			}
			version, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: 1}, raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := measured.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				if _, err := w.CreateWorkItemWithClaimFacts(t.Context(), corestore.WorkItem{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, NativeID: issue.WorkItemID, Number: int64(issue.Number), Revision: 1, Title: issue.Title, WorkflowStateName: &issue.State, ActorKind: &issue.Actor.Kind, ActorPrincipalID: &issue.Actor.PrincipalID, CreatedAt: now, UpdatedAt: now, NativeCreatedAt: now, NativeUpdatedAt: now}, nil, claimstore.WorkItemFacts{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, Author: issue.Actor.PrincipalID, DispatchWaitSince: &now}, claimstore.QueueEntry{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, WorkItemID: issue.WorkItemID, Scope: string(f.project.ID), State: issue.State, Rank: string(issue.WorkItemID), CreatedAt: now, UpdatedAt: now}); err != nil {
					return err
				}
				_, err := w.CreateCollaborationVersion(t.Context(), version)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			issues[i] = append(issues[i], issue)
		}
		setMonthlyBudgetFixture(t, f, i == 0, budget.MonthlyPolicy{Enabled: true, SpriteMicros: new(int64(20000))})
	}
	check := func(t *testing.T, i int, allowed bool) {
		t.Helper()
		f, runner := fixtures[i], runners[i]
		issue := issues[i][0]
		issues[i] = issues[i][1:]
		request := newHubAPIRequest(t, http.MethodPost, f.base+"/claims", runner.redemption.Credential, providerClaim(runner, issue, hubapi.NewID("session")))
		request = request.WithContext(t.Context())
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, request)
		if allowed {
			requireNativeStatus(t, response, http.StatusOK)
			var lease tracker.NativeLease
			decodeHubResponse(t, response, &lease)
			var admitted, runnerAPI, sprite bool
			if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM monthly_budget_admissions a JOIN issues i ON i.organization_id=a.organization_id AND i.id=a.issue_id WHERE i.organization_id=$1 AND i.native_id=$2),b.runner_api,b.sprite_infrastructure FROM monthly_budget_leases b WHERE b.organization_id=$1 AND b.lease_id=$3`, f.project.OrganizationID, issue.WorkItemID, lease.ID).Scan(&admitted, &runnerAPI, &sprite); err != nil {
				t.Fatal(err)
			}
			if !admitted || !runnerAPI || !sprite {
				t.Fatalf("claim budget facts admitted=%t runner_api=%t sprite=%t", admitted, runnerAPI, sprite)
			}
			return
		}
		requireNativeStatus(t, response, http.StatusConflict)
		var refusal struct {
			hubapi.APIErrorResponse
			Details struct {
				Budget budget.MonthlyDecision `json:"monthly_budget"`
			} `json:"details"`
		}
		decodeHubResponse(t, response, &refusal)
		wantScope := "project"
		if i == 0 {
			wantScope = "organization"
		}
		if refusal.Code != "provider_capacity" || refusal.Details.Budget.Allowed || len(refusal.Details.Budget.Exhausted) != 1 {
			t.Fatalf("budget refusal=%+v", refusal)
		}
		exhausted := refusal.Details.Budget.Exhausted[0]
		if exhausted.Scope != wantScope || exhausted.Bucket != budget.SpriteInfrastructure || exhausted.CurrentMicros != 30000 || exhausted.CapMicros != 20000 {
			t.Fatalf("budget exhaustion=%+v", exhausted)
		}
		var leases, admissions int
		if err := usagePostgresAdmin(t, f.service).QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM leases l JOIN issues i ON i.id=l.issue_id WHERE i.organization_id=$1 AND i.native_id=$2),(SELECT count(*) FROM monthly_budget_admissions a JOIN issues i ON i.id=a.issue_id WHERE i.organization_id=$1 AND i.native_id=$2)`, f.project.OrganizationID, issue.WorkItemID).Scan(&leases, &admissions); err != nil {
			t.Fatal(err)
		}
		if leases != 0 || admissions != 0 {
			t.Fatalf("refused claim persisted leases=%d admissions=%d", leases, admissions)
		}
	}
	observations := make([]costObservation, len(fixtures))
	for i, f := range fixtures {
		observations[i] = costTestObservation("cpu", now.Add(-time.Hour), now)
		observations[i].AmountMicros = new(int64(10000))
		observations[i].Quantity = new(1.0)
		if _, err := recordPostgresTestCost(t, f.service.database, string(f.project.OrganizationID), string(f.project.ID), observations[i], now); err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint("below budget tenant ", i), func(t *testing.T) { check(t, i, true) })
	}
	for i, f := range fixtures {
		observations[i].Revision++
		observations[i].AmountMicros = new(int64(30000))
		observations[i].Quantity = new(3.0)
		if _, err := recordPostgresTestCost(t, f.service.database, string(f.project.OrganizationID), string(f.project.ID), observations[i], now); err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint("above budget tenant ", i), func(t *testing.T) { check(t, i, false) })
		if i == 0 {
			t.Run("other tenant remains below budget", func(t *testing.T) { check(t, 1, true) })
		}
	}
	for i, f := range fixtures {
		observations[i].Revision++
		observations[i].AmountMicros = nil
		observations[i].Quantity = new(1.0)
		if _, err := recordPostgresTestCost(t, f.service.database, string(f.project.OrganizationID), string(f.project.ID), observations[i], now); err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint("corrected tenant ", i), func(t *testing.T) { check(t, i, true) })
	}
}

func TestMonthlyBudgetLunaQueueAndHardStop(t *testing.T) {
	t.Parallel()
	for _, hardStop := range []bool{false, true} {
		t.Run(fmt.Sprint("hard-stop-", hardStop), func(t *testing.T) {
			f := newCoordinatorFixture(t, fmt.Sprint("monthly-luna-", hardStop))
			record := f.seed(t, "budget Luna", nil)
			setBudget := func(policy budget.MonthlyPolicy) {
				key := claimapi.DispatchNotificationKey(f.organization)
				before := f.service.notifications.Cursor(key)
				setMonthlyBudgetFixture(t, f.nativeFixture, false, policy)
				if after := f.service.notifications.Cursor(key); after == before {
					t.Fatal("budget update did not notify dispatch")
				}
			}
			if !hardStop {
				setBudget(budget.MonthlyPolicy{Enabled: true, LunaMicros: new(int64)})
				f.history(t, &record, conversation.RoleUser, "wait for budget", conversation.DeliverySaved)
				ran, err := f.coordinator().(*coordinator.Coordinator).Pass(record.ID)
				if err != nil || ran {
					t.Fatalf("exhausted Luna started=%t err=%v", ran, err)
				}
				messages := f.messages(t, record.ID)
				if len(messages) != 1 || messages[0].Delivery != conversation.DeliverySaved {
					t.Fatalf("queued evidence=%+v", messages)
				}
				setBudget(budget.MonthlyPolicy{Enabled: true, LunaMicros: new(int64(1))})
				f.backend.waitStarted(t)
				f.waitAssistant(t, record.ID, conversation.DeliveryCompleted)
				return
			}
			release := make(chan struct{})
			t.Cleanup(func() {
				if t.Failed() {
					select {
					case <-release:
					default:
						close(release)
					}
				}
			})
			f.backend.setRun(blockingRun(release, "partial answer"))
			f.say(t, &record, "finish when eligible")
			f.backend.waitStarted(t)
			waitUntil(t, "partial answer", func() bool {
				reply, ok := lastReply(f.messages(t, record.ID))
				return ok && reply.Text == "partial answer"
			})
			other := newNativeFixture(t, f.service, f.organization, "unaffected-Luna")
			f.write(t, func(w tenantstore.Writer) error {
				return w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.organization, TokenID: f.owner, ProjectID: other.project.ID})
			})
			unrelated := f.seed(t, "other project", func(r *conversationRecord) { r.ProjectID = other.project.ID })
			f.say(t, &unrelated, "unrelated turn")
			f.backend.waitStarted(t)
			setBudget(budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, LunaMicros: new(int64)})
			stopped := f.waitAssistant(t, record.ID, conversation.DeliveryInterrupted)
			if stopped.Text != "partial answer" {
				t.Fatal("lost partial answer")
			}
			waitUntil(t, "budget message saved", func() bool { return f.messages(t, record.ID)[0].Delivery == conversation.DeliverySaved })
			if !f.coordinator().Cancel(unrelated.ID) {
				t.Fatal("project cap stopped an unrelated active turn")
			}
			f.waitAssistant(t, unrelated.ID, conversation.DeliveryInterrupted)
			close(release)
			setBudget(budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, LunaMicros: new(int64(1000000))})
			f.backend.waitStarted(t)
			f.waitAssistant(t, record.ID, conversation.DeliveryCompleted)
		})
	}
}

func TestMonthlyBudgetStopsSpriteLifecycleByScope(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	f.service.registerCostUsageRoutes(f.service.echo)
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	otherCtx, otherCancel := context.WithCancel(t.Context())
	defer otherCancel()
	key := spriteWakeKey{organization: scope.Organization}
	otherKey := spriteWakeKey{organization: "org_other"}
	f.service.spriteWakeMu.Lock()
	f.service.spriteWakes[key] = &spriteLifecyclePass{cancel: cancel, pendingState: "Todo"}
	f.service.spriteWakes[otherKey] = &spriteLifecyclePass{cancel: otherCancel, pendingState: "Todo"}
	f.service.spriteWakeMu.Unlock()
	defer func() {
		f.service.spriteWakeMu.Lock()
		delete(f.service.spriteWakes, key)
		delete(f.service.spriteWakes, otherKey)
		f.service.spriteWakeMu.Unlock()
	}()
	setMonthlyBudgetFixture(t, f, false, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64)})
	if ctx.Err() != nil {
		t.Fatal("project budget cancelled the organization pool")
	}
	setMonthlyBudgetFixture(t, f, true, budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64)})
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("affected lifecycle was not cancelled")
	}
	if otherCtx.Err() != nil {
		t.Fatal("unrelated lifecycle was cancelled")
	}
	f.service.spriteWakeMu.Lock()
	pending := f.service.spriteWakes[key].pendingState
	f.service.spriteWakeMu.Unlock()
	if pending != "" {
		t.Fatal("stopped lifecycle retained a reprovision request")
	}
}

func TestMonthlyBudgetUpdateDoesNotDeadlockArchiveAccounting(t *testing.T) {
	t.Parallel()
	f := newDefaultNativeFixture(t, Config{})
	f.service.registerCostUsageRoutes(f.service.echo)
	if err := f.service.database.billingRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.ArchiveBytes(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	admin := usagePostgresAdmin(t, f.service)
	holding := make(chan struct{})
	proceed := make(chan struct{})
	holderDone := make(chan struct{})
	holderErr := make(chan error, 1)
	releaseProceed := func() {
		select {
		case <-proceed:
		default:
			close(proceed)
		}
	}
	t.Cleanup(func() {
		releaseProceed()
		<-holderDone
	})
	go func() {
		defer close(holderDone)
		holderErr <- f.service.database.billingRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
			if _, err := w.AdjustCollaborationBytes(t.Context(), 0, math.MaxInt64); err != nil {
				return err
			}
			close(holding)
			select {
			case <-proceed:
			case <-t.Context().Done():
				return t.Context().Err()
			}
			_, err := w.ArchiveBytes(t.Context())
			return err
		})
	}()
	select {
	case <-holding:
	case err := <-holderErr:
		t.Fatalf("archive accounting holder failed before locking: %v", err)
	}
	request := monthlyBudgetRequest{
		Mutation: tracker.Mutation{IdempotencyKey: "budget-lock-order"},
		Policy:   budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, LunaMicros: new(int64)},
	}
	responseCh := make(chan *httptest.ResponseRecorder, 1)
	requestDone := make(chan struct{})
	t.Cleanup(func() {
		releaseProceed()
		<-requestDone
	})
	go func() {
		defer close(requestDone)
		responseCh <- performHubAPIRequest(t, f.service, http.MethodPut, f.base+"/monthly-budget", testHubAdminToken, request)
	}()
	waitUntil(t, "budget update waiting on archive accounting lock", func() bool {
		select {
		case resp := <-responseCh:
			t.Fatalf("budget update finished early: status=%d body=%s", resp.Code, resp.Body.String())
		case err := <-holderErr:
			t.Fatalf("archive accounting holder finished early: %v", err)
		default:
		}
		var waiting bool
		if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	close(proceed)
	if err := <-holderErr; err != nil {
		t.Fatalf("archive accounting transaction failed: %v", err)
	}
	requireNativeStatus(t, <-responseCh, http.StatusOK)
}
