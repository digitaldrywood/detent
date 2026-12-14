package policy_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type policyReadView struct {
	Policy           *policy.Descriptor      `json:"policy"`
	ApprovedBy       string                  `json:"approved_by"`
	ApprovedAt       string                  `json:"approved_at"`
	ObservedPolicies []policy.ObservedPolicy `json:"observed_policies"`
	History          []policy.WorkflowApply  `json:"history"`
}

type handlerTransport struct {
	handler http.Handler
}

func (t handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}

func claimPolicyAttempt(t *testing.T, f hubfixture.Native, worker, hostname, session string, item tracker.NativeWorkItemID, policyID string) tracker.NativeLease {
	t.Helper()
	seeded, ok := f.Runners[worker]
	if !ok {
		t.Fatalf("missing seeded runner for worker token")
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, map[string]any{"id": seeded.Record.MachineID, "hostname": hostname, "version": "test", "capacity": 1}), http.StatusOK)
	hubfixture.ReportRunnerCapacity(t, f.Hub, f.Base, worker, seeded.Record.MachineID, hostname, isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, 1)
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{PolicyID: policyID, WorkItemID: item, MachineID: seeded.Record.MachineID, SessionID: session, TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func requireClaimRefusedWithoutLease(t *testing.T, f hubfixture.Native, token string, claim tracker.NativeClaim, status int, code string) {
	t.Helper()
	hubfixture.RequireCode(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", token, claim), status, code)
	var leases int
	if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM leases l JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id WHERE l.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3 AND l.released_at IS NULL", f.Project.OrganizationID, f.Project.ID, claim.WorkItemID).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("refused claim for policy %s left %d active leases: %v", claim.PolicyID, leases, err)
	}
}

func monthlyBudgetRunner(t *testing.T, f hubfixture.Native, name, account string, sprite bool, capacity int, models ...string) hubfixture.Runner {
	t.Helper()
	r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.Redemption.Hostname, r.Redemption.Capacity = name, capacity
	if sprite {
		r.Redemption.SpriteName = name
	}
	r.Enroll(t)
	report := hubfixture.CapacityReport(f.Hub.Now())
	report.Models, report.MaxConcurrent, report.SharedAccountAlias = models, capacity, account
	hubfixture.PublishCapacity(t, f, r, report)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.UpdateRunnerCapacityConfig(t.Context(), r.Binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, Manageable: true, ObservedAt: f.Hub.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

func setMonthlyBudget(t *testing.T, f hubfixture.Native, organization bool, p budget.MonthlyPolicy) {
	t.Helper()
	path := f.Base + "/monthly-budget"
	if organization {
		path = hubfixture.OrganizationBase(f.Project.OrganizationID) + "/monthly-budget"
	}
	var current struct {
		Revision tracker.Revision `json:"revision,string"`
	}
	response := f.Hub.Request(t, http.MethodGet, path, f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &current)
	request := map[string]any{
		"idempotency_key":   fmt.Sprintf("budget-%t-%d", organization, current.Revision),
		"expected_revision": fmt.Sprint(current.Revision),
		"policy":            p,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, path, f.Hub.AdminToken(), request), http.StatusOK)
}

func readProjectPolicyApproval(t *testing.T, f hubfixture.Native) policy.Approval {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/policy", f.Hub.AdminToken(), nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var approval policy.Approval
	hubfixture.Decode(t, response, &approval)
	return approval
}

func resolvedWorkflowPolicy(t *testing.T, states []policy.State, revision string, promotion bool) policy.Descriptor {
	t.Helper()
	if !slices.ContainsFunc(states, func(state policy.State) bool { return state.Name == "Blocked" }) {
		states = append(slices.Clone(states), policy.State{Name: "Blocked"})
	}
	lanes := []config.Lane{}
	transitions := map[string][]string{}
	for _, state := range states {
		role := config.LaneHolding
		if state.Terminal {
			role = config.LaneTerminal
		} else if state.Dispatchable {
			role = config.LaneActive
		}
		lanes = append(lanes, config.Lane{Name: state.Name, Role: role})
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
	workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{
		Workflow: []byte("Implement the assigned issue."), Config: raw, HasConfig: true, ConfigPath: "detent.yaml",
	})
	if err != nil {
		t.Fatal(err)
	}
	workflow.Definition.Revision = revision
	descriptor, err := config.ResolvePolicy(workflow)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err = config.ResolveSharedPolicy(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func TestProjectPolicyApprovalAndRetiredRevocationPreservePinnedLease(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"unapproved", "approved", "revoked"} {
		t.Run(state, func(t *testing.T) {
			f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
			issue := f.Create(t, "policy-subject")
			worker := f.Worker(t, "policy-runner")
			f.ClearPolicy(t)
			descriptor := hubfixture.Policy()
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/policy/observed", worker, policy.Observation{Descriptor: descriptor}), http.StatusNoContent)
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
			lease := claimPolicyAttempt(t, f, worker, "policy-machine", "policy-session", issue.WorkItemID, descriptor.ID)
			if state == "unapproved" {
				f.ClearPolicy(t)
			}
			if state == "revoked" {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/policy", f.Hub.AdminToken(), map[string]string{"expected_policy_id": descriptor.ID}), http.StatusGone)
			}
			response := f.Hub.Request(t, http.MethodGet, f.Base+"/policy", f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var current struct {
				Policy *policy.Descriptor `json:"policy"`
			}
			hubfixture.Decode(t, response, &current)
			if state == "unapproved" {
				if current.Policy != nil || !strings.Contains(response.Body.String(), `"policy":null`) {
					t.Fatalf("absent project policy: %s", response.Body)
				}
			} else if current.Policy == nil || !reflect.DeepEqual(*current.Policy, descriptor) {
				t.Fatalf("approved project policy: %s", response.Body)
			}
			if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				pinned, err := r.LeasePolicy(t.Context(), lease.ID)
				if err == nil && (pinned.ProjectID != f.Project.ID || pinned.PolicyID != descriptor.ID) {
					t.Fatalf("lease lost pinned policy: %+v", pinned)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, hubfixture.StartedEvent(lease)), http.StatusOK)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cancelled"}), http.StatusNoContent)
		})
	}
}

func TestProjectPolicyAuthorizationAndAtomicClaims(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "policy")
	worker := f.Worker(t, "worker")
	seeded := f.Runners[worker]
	issue := f.Create(t, "work")
	descriptor := hubfixture.Policy()
	descriptor.Workflow = &policy.Workflow{Source: "detent.yaml", States: append(hubfixture.States(), tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"In Progress", "Done"}})}
	descriptor = descriptor.WithID()
	claim := tracker.NativeClaim{WorkItemID: issue.WorkItemID, MachineID: seeded.Record.MachineID, SessionID: "session", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, map[string]any{"id": claim.MachineID, "hostname": "runner", "capacity": 2, "version": "test"}), http.StatusOK)
	hubfixture.ReportRunnerCapacity(t, f.Hub, f.Base, worker, claim.MachineID, "runner", isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, 2)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: f.Project.OrganizationID, ID: string(claim.MachineID), Hostname: "runner", Capacity: 2, Version: "test"}); err != nil {
			return err
		}
		identity, err := w.RunnerIdentityByCredential(t.Context(), seeded.Credential.ID)
		if err != nil {
			return err
		}
		identity.CapacityLimit = 2
		return w.UpdateRunnerIdentity(t.Context(), identity)
	}); err != nil {
		t.Fatal(err)
	}
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	runner.Enroll(t)
	for _, token := range []string{worker, f.Token, runner.Redemption.Credential} {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/policy", token, policy.Change{Policy: descriptor}), http.StatusForbidden)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim), http.StatusUnprocessableEntity)
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
	readExecution := func() policy.Approval {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/policy?execution_configuration=1", worker, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var approval policy.Approval
		hubfixture.Decode(t, response, &approval)
		if approval.ExecutionConfiguration == nil || approval.ExecutionConfiguration.PolicyID != approval.Policy.ID {
			t.Fatal("policy read lost execution configuration")
		}
		return approval
	}
	initialExecution := readExecution()
	running, err := config.ApplyExecutionConfiguration(config.Workflow{Config: config.Default()}, initialExecution.Policy, initialExecution.ExecutionConfiguration)
	if err != nil {
		t.Fatal(err)
	}
	initialValues := string(initialExecution.ExecutionConfiguration.Values)
	for _, field := range []string{"states", "workflow_markdown"} {
		request := map[string]any{"idempotency_key": "repository-override-" + field, "expected_revision": "2", "intake": "disabled", "projection": "disabled"}
		if field == "states" {
			request[field] = hubfixture.States()
		} else {
			request[field] = "---\ntracker:\n  kind: hub_native\n---\nWork\n"
		}
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/integration", f.Hub.AdminToken(), request), http.StatusUnprocessableEntity)
	}
	for _, test := range []struct{ name, id string }{{"missing", ""}, {"unknown", "policy_" + strings.Repeat("b", 64)}} {
		t.Run(test.name, func(t *testing.T) {
			claim.PolicyID = test.id
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim), http.StatusUnprocessableEntity)
			var leases int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM leases WHERE organization_id=$1 AND project_id=$2", f.Project.OrganizationID, f.Project.ID).Scan(&leases); err != nil || leases != 0 {
				t.Fatalf("rejected claim allocated a lease: %d %v", leases, err)
			}
		})
	}
	claim.PolicyID = descriptor.ID
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	if lease.PolicyID != descriptor.ID {
		t.Fatalf("lease lost policy: %#v", lease)
	}
	event := hubfixture.StartedEvent(lease)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, event), http.StatusOK)
	changed := descriptor
	changed.Gates.AutoPromote = true
	changed.Workflow = &policy.Workflow{Source: "detent.yaml", States: append(append([]tracker.NativeState(nil), descriptor.Workflow.States...), tracker.NativeState{Name: "QA"})}
	changed = changed.WithID()
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/policy", f.Hub.AdminToken(), policy.Change{ExpectedID: descriptor.ID, Policy: changed}), http.StatusOK)
	var pinned string
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.LeasePolicy(t.Context(), lease.ID)
		pinned = row.PolicyID
		return err
	}); err != nil || pinned != descriptor.ID {
		t.Fatalf("approval changed existing lease policy: %s %v", pinned, err)
	}
	updatedExecution := readExecution()
	if updatedExecution.ExecutionConfiguration.PolicyID != changed.ID || running.Config.Policy.ID != pinned || string(initialExecution.ExecutionConfiguration.Values) != initialValues {
		t.Fatal("policy approval replaced a running attempt's execution configuration")
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
	reported := descriptor
	reported.SourceDigest = policy.Digest([]byte("reported configuration"))
	reported = reported.WithID()
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/policy/observed", worker, policy.Observation{Descriptor: reported}), http.StatusNoContent)
	claim.PolicyID = reported.ID
	newIssue := f.Create(t, "new policy work")
	claim.WorkItemID, claim.SessionID = newIssue.WorkItemID, "new-policy-session"
	requireClaimRefusedWithoutLease(t, f, worker, claim, http.StatusConflict, "policy_mismatch")
	claim.PolicyID = changed.ID
	response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var newLease tracker.NativeLease
	hubfixture.Decode(t, response, &newLease)
	if newLease.PolicyID != changed.ID || newLease.ID == lease.ID {
		t.Fatalf("new claim lost the approved current configuration: %+v", newLease)
	}
	event.Type, event.Data.Sequence, event.Data.Handoff = "run.checkpointed", 2, hubfixture.Checkpoint()
	event.IdempotencyKey, event.Data.PolicyID = "forged", changed.ID
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, event), http.StatusConflict)
	event.Data.PolicyID, event.IdempotencyKey = descriptor.ID, "pinned"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, event), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/policy", worker, map[string]string{"expected_policy_id": changed.ID}), http.StatusForbidden)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/policy", f.Hub.AdminToken(), map[string]string{"expected_policy_id": changed.ID}), http.StatusGone)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90}), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(newLease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: newLease.FencingToken, Reason: "cancelled"}), http.StatusNoContent)
	claim.WorkItemID = f.Create(t, "reported configuration without approval").WorkItemID
	claim.SessionID = "reported-without-approval"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim), http.StatusOK)
	event.Data.PolicyID = descriptor.ID
	event.IdempotencyKey = "revoked"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, event), http.StatusOK)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cancelled"}), http.StatusNoContent)
}

func TestProjectPolicyIsolationAndRestart(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{})
	a := hubfixture.NewNative(t, h, "", "human")
	b := hubfixture.NewNative(t, h, a.Project.OrganizationID, "automatic")
	human := hubfixture.Policy()
	human.Gates.Kind, human.Gates.AutomatedReview = "human_review", ""
	human.Workflow = &policy.Workflow{Source: "WORKFLOW.md", States: append(a.Project.States, tracker.NativeState{Name: "Plan Review"})}
	human = human.WithID()
	automatic := hubfixture.Policy()
	automatic.Gates.AutoPromote, automatic.Gates.MergeMethod = true, "rebase"
	automatic.Workflow = &policy.Workflow{Source: "detent.yaml", States: append(b.Project.States, tracker.NativeState{Name: "Repair", Dispatchable: true})}
	automatic = automatic.WithID()
	hubfixture.ApprovePolicy(t, h, a.Base+"/policy", human)
	hubfixture.ApprovePolicy(t, h, b.Base+"/policy", automatic)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, b.Base+"/policy", a.Token, nil), http.StatusNotFound)
	if err := h.Service.Close(); err != nil {
		t.Fatal(err)
	}
	h = h.Reopen(t)
	for _, test := range []struct {
		name, path, token string
		want              policy.Descriptor
	}{
		{"human", a.Base, a.Token, human}, {"automatic", b.Base, b.Token, automatic},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := h.Request(t, http.MethodGet, test.path+"/policy", test.token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var approval policy.Approval
			hubfixture.Decode(t, response, &approval)
			if err := approval.Policy.Match(test.want); err != nil {
				t.Fatal(err)
			}
			if approval.ApprovedBy == "" || approval.ApprovedAt == "" {
				t.Fatalf("provenance missing: %#v", approval)
			}
			response = h.Request(t, http.MethodGet, test.path, test.token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var project tracker.NativeProject
			hubfixture.Decode(t, response, &project)
			if !reflect.DeepEqual(project.States, hubrecords.NativeTriageStates(test.want.Workflow.States)) {
				t.Fatalf("reopened project workflow = %#v", project.States)
			}
		})
	}
}

func TestProjectPolicyConcurrentApproval(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "concurrent-policy")
	initial := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", initial)
	var wait sync.WaitGroup
	statuses := make(chan int, 2)
	for _, method := range []string{"merge", "rebase"} {
		wait.Go(func() {
			proposal := initial
			proposal.Gates.MergeMethod = method
			proposal = proposal.WithID()
			statuses <- f.Hub.Request(t, http.MethodPut, f.Base+"/policy", f.Hub.AdminToken(), policy.Change{ExpectedID: initial.ID, Policy: proposal}).Code
		})
	}
	wait.Wait()
	close(statuses)
	winners := 0
	for status := range statuses {
		if status == http.StatusOK {
			winners++
		} else if status != http.StatusConflict {
			t.Fatalf("unexpected status %d", status)
		}
	}
	if winners != 1 {
		t.Fatalf("approval winners = %d, want 1", winners)
	}
}

func TestPolicyRequirementsNeverEnrollOrGrantCapabilities(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		requirements policy.Requirements
	}{
		{"privileged tag", policy.Requirements{RequiredTags: []string{"production"}}},
		{"runner selector", policy.Requirements{RunnerID: "runner_privileged"}},
		{"machine selector", policy.Requirements{MachineID: "machine_other"}},
		{"forged matching machine", policy.Requirements{MachineID: "machine_abc"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := hubfixture.NewNative(t, nil, "", "requirements")
			worker := f.Worker(t, "worker")
			seeded := f.Runners[worker]
			f.Create(t, "work")
			descriptor := hubfixture.Policy()
			descriptor.Requirements = test.requirements
			descriptor = descriptor.WithID()
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, map[string]any{"id": seeded.Record.MachineID, "hostname": "runner", "capacity": 1, "version": "test"}), http.StatusOK)
			hubfixture.ReportRunnerCapacity(t, f.Hub, f.Base, worker, seeded.Record.MachineID, "runner", isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, 1)
			if test.name == "forged matching machine" {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, map[string]any{"id": "machine_abc", "hostname": "runner", "capacity": 1, "version": "test"}), http.StatusNotFound)
			}
			claim := tracker.NativeClaim{PolicyID: descriptor.ID, MachineID: seeded.Record.MachineID, SessionID: "session", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}}
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, claim)
			hubfixture.RequireStatus(t, response, http.StatusConflict)
			if !strings.Contains(response.Body.String(), "selector_no_match") {
				t.Fatal(response.Body.String())
			}
			var count int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM machines WHERE organization_id=$1", f.Project.OrganizationID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("requirements enrolled a machine: %d %v", count, err)
			}
		})
	}
}

func TestProjectPolicyApprovalSeedsChangeReviewPolicy(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewNative(t, nil, "", "seeded")
	rulesPath := f.Base + "/change-review-policy"
	read := func(t *testing.T, status int) tracker.ChangeReviewPolicy {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, rulesPath, f.Token, nil)
		hubfixture.RequireStatus(t, response, status)
		var rules tracker.ChangeReviewPolicy
		if status == http.StatusOK {
			hubfixture.Decode(t, response, &rules)
		}
		return rules
	}
	read(t, http.StatusOK)
	first := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", first)
	seeded := read(t, http.StatusOK)
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		stored, err := r.ReviewPolicy(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		if stored.Revision != 1 || stored.PolicyRevisionID != first.ID {
			t.Fatalf("seeded review revision=%+v", stored)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if first.Gates.Kind == "human_review" {
		t.Fatal("the fixture descriptor must not ask for human review")
	}
	if seeded.PolicyID != first.ID || seeded.RequireReview || len(seeded.RequiredChecks) != 0 || seeded.ID != changerequest.PolicyID(seeded) {
		t.Fatalf("seeded review policy = %#v", seeded)
	}
	second := first
	second.ConfigDigest = policy.Digest([]byte("second"))
	second = second.WithID()
	response := f.Hub.Request(t, http.MethodPut, f.Base+"/policy", f.Hub.AdminToken(), policy.Change{ExpectedID: first.ID, Policy: second})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	if followed := read(t, http.StatusOK); followed.PolicyID != second.ID || followed.RequireReview || len(followed.RequiredChecks) != 0 {
		t.Fatalf("default review policy did not follow the descriptor: %#v", followed)
	}
	var principal string
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		credential, err := r.CredentialByHash(t.Context(), apikey.HashToken(f.Token))
		principal = credential.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	custom := tracker.ChangeReviewPolicy{PolicyID: second.ID, RequireReview: true, RequiredChecks: []tracker.ChangeCheckSpec{{Name: "test", PrincipalID: principal, WorkflowID: "ci.yml", WorkflowSHA256: policy.Digest([]byte("trusted CI")), Source: "independent", MaxAgeSeconds: 3600}}}
	response = f.Hub.Request(t, http.MethodPut, rulesPath, f.Hub.AdminToken(), tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "custom"}, ExpectedID: read(t, http.StatusOK).ID, Policy: custom})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	third := second
	third.ConfigDigest = policy.Digest([]byte("third"))
	third = third.WithID()
	response = f.Hub.Request(t, http.MethodPut, f.Base+"/policy", f.Hub.AdminToken(), policy.Change{ExpectedID: second.ID, Policy: third})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	if kept := read(t, http.StatusOK); kept.PolicyID != second.ID || len(kept.RequiredChecks) != 1 {
		t.Fatalf("an administrator's review policy was rewritten: %#v", kept)
	}

	checked := hubfixture.NewNative(t, nil, "", "checked")
	descriptor := hubfixture.Policy()
	descriptor.Gates.RequiredChecks = 1
	descriptor = descriptor.WithID()
	hubfixture.ApprovePolicy(t, checked.Hub, checked.Base+"/policy", descriptor)
	if err := checked.Hub.Repository.ReadTenant(t.Context(), checked.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.ReviewPolicy(t.Context(), checked.Project.ID)
		if !errors.Is(err, corestore.ErrNotFound) {
			t.Fatalf("unsatisfiable default seeded review: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	reviewed := hubfixture.NewNative(t, nil, "", "reviewed")
	gated := hubfixture.Policy()
	gated.Gates.Kind, gated.Gates.AutomatedReview = "human_review", ""
	gated.Gates.HumanReview = true
	gated = gated.WithID()
	hubfixture.ApprovePolicy(t, reviewed.Hub, reviewed.Base+"/policy", gated)
	response = reviewed.Hub.Request(t, http.MethodGet, reviewed.Base+"/change-review-policy", reviewed.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var asked tracker.ChangeReviewPolicy
	hubfixture.Decode(t, response, &asked)
	if asked.PolicyID != gated.ID || !asked.RequireReview {
		t.Fatalf("a human-review gate seeded %#v, want a review requirement", asked)
	}
	for _, humanReview := range []bool{false, true} {
		t.Run(fmt.Sprintf("validator human review=%t", humanReview), func(t *testing.T) {
			f := hubfixture.NewNative(t, nil, "", "validator")
			descriptor := hubfixture.Policy()
			descriptor.Gates.Validator, descriptor.Gates.HumanReview = true, humanReview
			descriptor = descriptor.WithID()
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
			response := f.Hub.Request(t, http.MethodGet, f.Base+"/change-review-policy", f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var rules tracker.ChangeReviewPolicy
			hubfixture.Decode(t, response, &rules)
			if rules.PolicyID != descriptor.ID || rules.RequireReview != humanReview || len(rules.RequiredChecks) != 0 {
				t.Fatalf("validator default policy = %+v", rules)
			}
		})
	}
}

func TestApprovedPolicyClaimExposure(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.BillingModeMetered, config.BillingModeSubscription} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Budget.BillingMode = mode
			cfg.Plan.Enabled = false
			cfg.Gate.SecurityAudit.Enabled = false
			cfg.Gate.Validator.Enabled = true
			cfg.Runners = config.Runners{Profile: "approved", Profiles: map[string]policy.Requirements{"approved": {RequiredTags: []string{"linux"}}}}
			descriptor, err := config.ResolvePolicy(config.Workflow{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			var behavior map[string]json.RawMessage
			if err := json.Unmarshal(descriptor.Configuration.Behavior, &behavior); err != nil {
				t.Fatal(err)
			}
			behavior["RetiredBehavior"] = json.RawMessage(`{"Enabled":true}`)
			delete(behavior, "Gate")
			descriptor.Configuration.Behavior, err = json.Marshal(behavior)
			if err != nil {
				t.Fatal(err)
			}
			descriptor.SourceRevision = strings.Repeat("b", 64)
			descriptor = descriptor.WithID()
			policyScope := string(f.Project.OrganizationID) + "/" + string(f.Project.ID)
			f.ClearPolicy(t)
			revision, err := eventstore.NewContent(f.Hub.Config.RunDetails).PrepareProjectPolicy(t.Context(), f.Project.OrganizationID, descriptor)
			if err != nil {
				t.Fatal(err)
			}
			revision.ProjectID, revision.ApprovedBy, revision.ApprovedAt = f.Project.ID, "fixture", f.Hub.Now()
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.ImportProjectPolicyRevision(t.Context(), revision, true); err != nil {
					return err
				}
				return w.ImportProjectPolicyCurrent(t.Context(), f.Project.ID, descriptor.ID)
			}); err != nil {
				t.Fatal(err)
			}
			r := monthlyBudgetRunner(t, f, "local-runner", "local", false, 1, "test-model", "gpt-6.1-sol")

			approved := readProjectPolicyApproval(t, f)
			resolved, err := hubrecords.ProjectPolicyWorkflow(t.Context(), policyScope, approved.Policy)
			contract := resolved.Config
			if err != nil || contract.Budget.EffectiveBillingMode() != mode || contract.Plan.Enabled || contract.Gate.SecurityAudit.Enabled != descriptor.Gates.SecurityAudit || contract.Gate.Validator.Enabled != descriptor.Gates.Validator {
				t.Fatalf("issue contract configuration = %+v, error = %v", contract, err)
			}
			subject := f.Create(t, "approved-placement-subject")

			request := hubfixture.ProviderClaim(r, subject, "approved-placement-selector")
			request.PolicyID = descriptor.ID
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, request)
			hubfixture.RequireCode(t, response, http.StatusConflict, "selector_no_match")
			if strings.Contains(strings.ToLower(response.Body.String()), "approval") {
				t.Fatalf("approved placement reported an approval refusal: %s", response.Body)
			}
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				identity, err := w.RunnerIdentity(t.Context(), r.Binding.RunnerID)
				if err != nil {
					return err
				}
				identity.Tags = []string{"linux"}
				return w.UpdateRunnerRouting(t.Context(), identity.Revision, identity)
			}); err != nil {
				t.Fatal(err)
			}
			setMonthlyBudget(t, f, false, budget.MonthlyPolicy{Enabled: true, RunnerMicros: new(int64), Mode: budget.HardStop})
			request.SessionID = "approved-placement-budget"
			response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, request)
			if mode == config.BillingModeMetered {
				refusal := hubfixture.RequireCode(t, response, http.StatusConflict, "provider_capacity")
				raw, err := json.Marshal(refusal.Details["monthly_budget"])
				if err != nil {
					t.Fatal(err)
				}
				var decision budget.MonthlyDecision
				if err := json.Unmarshal(raw, &decision); err != nil || decision.Allowed || len(decision.Exhausted) != 1 || decision.Exhausted[0].Bucket != budget.RunnerAPI {
					t.Fatalf("metered production monthly decision=%+v error=%v", decision, err)
				}
			} else {
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var lease tracker.NativeLease
				hubfixture.Decode(t, response, &lease)
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					exposure, err := r.BillingMonthlyLease(t.Context(), lease.ID)
					if err != nil {
						return err
					}
					if exposure.RunnerAPI || exposure.SpriteInfrastructure || exposure.LunaAPI {
						t.Fatalf("subscription production claim exposure=%+v", exposure)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Contains(strings.ToLower(response.Body.String()), "approval") {
				t.Fatalf("approved placement reported an approval refusal: %s", response.Body)
			}
			approved = readProjectPolicyApproval(t, f)
			if !reflect.DeepEqual(approved.Policy, descriptor) {
				t.Fatalf("stored policy changed: %+v", approved)
			}
		})
	}
}

func TestNativePolicySubmissionConsistency(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*policy.Descriptor)
	}{
		{"gates", func(d *policy.Descriptor) { d.Gates.SecurityAudit = !d.Gates.SecurityAudit }},
		{"validator", func(d *policy.Descriptor) { d.Gates.Validator = !d.Gates.Validator }},
		{"planning", func(d *policy.Descriptor) { d.Gates.PlanEnabled = !d.Gates.PlanEnabled }},
		{"requirements", func(d *policy.Descriptor) { d.Requirements.RequiredTags = []string{"privileged"} }},
		{"profile", func(d *policy.Descriptor) { d.Profile = "privileged" }},
		{"revision", func(d *policy.Descriptor) { d.SourceRevision = strings.Repeat("b", 64) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
			before := readProjectPolicyApproval(t, f)
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			descriptor, err := config.ResolvePolicy(config.Workflow{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			test.change(&descriptor)
			descriptor = descriptor.WithID()
			if err := descriptor.Validate(); err != nil {
				t.Fatal(err)
			}
			for _, submission := range []struct {
				method, path string
				body         any
			}{
				{http.MethodPut, f.Base + "/policy", policy.Change{ExpectedID: before.Policy.ID, Policy: descriptor}},
				{http.MethodPost, f.Base + "/policy/observed", policy.Observation{Descriptor: descriptor}},
			} {
				response := f.Hub.Request(t, submission.method, submission.path, f.Hub.AdminToken(), submission.body)
				hubfixture.RequireStatus(t, response, http.StatusUnprocessableEntity)
				if !strings.Contains(response.Body.String(), "policy_mismatch") {
					t.Fatalf("submission refused for unrelated reason: %s", response.Body.String())
				}
			}
			after := readProjectPolicyApproval(t, f)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("inconsistent submission changed approval: %+v", after)
			}
			var observations int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM project_policy_observations WHERE organization_id=$1 AND project_id=$2", f.Project.OrganizationID, f.Project.ID).Scan(&observations); err != nil {
				t.Fatal(err)
			}
			if observations != 0 {
				t.Fatalf("inconsistent observations stored: %d", observations)
			}
		})
	}
}

func TestPolicyAutoAppliedDefaultBranchRetainsDefinition(t *testing.T) {
	t.Parallel()
	h := hubfixture.OpenHosted(t, hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider()))
	orgID := h.Primary
	orgBase := hubfixture.OrganizationBase(orgID)
	mainProject := h.SeedProject(t, "prj_policy_main", "Main project")
	privateProject := h.SeedProject(t, "prj_policy_private", "Private project")
	owner := h.User(t, "owner", "owner", "owner@example.test", "", "")
	h.Grant(t, owner, mainProject.ID, true, true)
	h.Grant(t, owner, privateProject.ID, true, true)

	apiCall := func(method, path string, body any, status int) *httptest.ResponseRecorder {
		t.Helper()
		response := h.Request(t, owner, method, path, body)
		hubfixture.RequireStatus(t, response, status)
		return response
	}

	seedRevisions := func(project tracker.ProjectID, defaultBranchReachable bool) {
		t.Helper()
		base := hubfixture.ProjectBase(orgID, project)
		if err := h.Repository.WriteTenant(t.Context(), orgID, corestore.Serving, func(w tenantstore.Writer) error {
			row, err := w.ProjectRecord(t.Context(), project)
			if err != nil {
				return err
			}
			row.Settings.CheckoutRepository = "example-org/example-project"
			_, err = w.UpdateProjectRecord(t.Context(), row)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		binding := runnerauth.NewBinding()
		request := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{project}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 900}
		var enrollment runnerauth.Enrollment
		hubfixture.Decode(t, apiCall(http.MethodPost, orgBase+"/runner-enrollments", request, http.StatusCreated), &enrollment)
		credential, err := apikey.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		redemption := runnerauth.Redemption{BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, Binding: binding, Credential: credential, Hostname: "test-host", DisplayName: "Workflow runner", Capacity: 2, Version: "test", OS: "linux", Architecture: "arm64"}
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, orgBase+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
		original := resolvedWorkflowPolicy(t, append(hubfixture.States(), policy.State{Name: "Archive", Terminal: true}), strings.Repeat("a", 40), false)
		if _, err := h.Admin.ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", orgID, project); err != nil {
			t.Fatal(err)
		}
		apiCall(http.MethodPut, base+"/onboarding/policy", policy.Change{Policy: original}, http.StatusOK)
		applied := resolvedWorkflowPolicy(t, []policy.State{
			{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Review"}},
			{Name: "Review", Transitions: []string{"Done"}},
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Review"}},
			{Name: "Done", Terminal: true},
		}, strings.Repeat("b", 40), true)
		source := &policy.RepositorySource{Repository: "example-org/example-project", Commit: applied.Workflow.Revision, DefaultBranch: "develop", DefaultBranchHead: original.Workflow.Revision, DefaultBranchReachable: false}
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, base+"/policy/observed", credential, policy.Observation{Descriptor: applied, Source: source}), http.StatusNoContent)
		apiCall(http.MethodPut, base+"/onboarding/policy", policy.Change{ExpectedID: original.ID, Policy: applied}, http.StatusOK)
		pending := resolvedWorkflowPolicy(t, []policy.State{
			{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Review"}},
			{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}},
			{Name: "Review", Dispatchable: true, Transitions: []string{"Done"}},
			{Name: "Done", Terminal: true},
		}, strings.Repeat("c", 40), false)
		pendingSource := *source
		pendingSource.DefaultBranchHead = applied.Workflow.Revision
		pendingSource.Commit, pendingSource.DefaultBranchReachable = pending.Workflow.Revision, defaultBranchReachable
		client, err := hubclient.New(hubclient.Config{URL: "https://workflow-browser.example.test", TokenSource: func() string { return credential }, HTTPClient: &http.Client{Transport: handlerTransport{handler: h.Handler()}}})
		if err != nil {
			t.Fatal(err)
		}
		scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{
			OrganizationID: orgID, NativeProjects: map[string]tracker.ProjectID{"workflow": project},
			Machine: hubclient.Machine{ID: binding.MachineID, Hostname: "workflow-host", Capacity: 2, Version: "test"}, HeartbeatInterval: time.Second, LeaseTTL: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		local, err := config.ApplyNativePolicy(config.Workflow{Config: config.Default()}, pending)
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := scheduler.ResolveProjectWorkflow(t.Context(), "workflow", local, &pendingSource)
		if err != nil {
			t.Fatal(err)
		}
		descriptor, err := config.ResolvePolicy(resolved)
		if err != nil {
			t.Fatal(err)
		}
		if err := scheduler.CheckProjectPolicyWithSource(t.Context(), "workflow", "example-org/example-project", descriptor, &pendingSource); err != nil {
			t.Fatal(err)
		}
	}
	seedRevisions(mainProject.ID, false)

	t.Run("auto-applied repository history retains previous and current definitions", func(t *testing.T) {
		var stored policyReadView
		hubfixture.Decode(t, apiCall(http.MethodGet, hubfixture.ProjectBase(orgID, mainProject.ID)+"/policy", nil, http.StatusOK), &stored)
		if len(stored.History) != 3 || stored.History[0].Commit != strings.Repeat("c", 40) || stored.History[1].Commit != strings.Repeat("b", 40) || stored.History[2].Commit != strings.Repeat("a", 40) {
			t.Fatalf("history commits = %+v", stored.History)
		}
		latest, applied, original := stored.History[0], stored.History[1], stored.History[2]
		if !reflect.DeepEqual(latest.PreviousDefinition, applied.Definition) || !reflect.DeepEqual(latest.Definition, stored.Policy) || latest.PreviousDefinitionDigest != applied.DefinitionDigest {
			t.Fatalf("latest history mismatch: latest=%+v applied=%+v", latest, applied)
		}
		if !reflect.DeepEqual(applied.PreviousDefinition, original.Definition) || applied.PreviousDefinitionDigest != original.DefinitionDigest {
			t.Fatalf("applied history mismatch: applied=%+v original=%+v", applied, original)
		}
		if !strings.HasPrefix(applied.RunnerID, "runner_") || applied.AppliedBy != "repository-default-branch" {
			t.Fatalf("unexpected actor/runner: runner=%q applied_by=%q", applied.RunnerID, applied.AppliedBy)
		}
		if applied.PreviousDefinition.Gates.AutoPromote || !applied.Definition.Gates.AutoPromote {
			t.Fatalf("unexpected auto_promote transition: prev=%t curr=%t", applied.PreviousDefinition.Gates.AutoPromote, applied.Definition.Gates.AutoPromote)
		}
		if len(stored.ObservedPolicies) != 0 {
			t.Fatalf("expected no conflicting observed policies after auto-adopt: %+v", stored.ObservedPolicies)
		}
	})

	t.Run("auto-applied cloud guidance retains stored definition and clears observed policies", func(t *testing.T) {
		base := hubfixture.ProjectBase(orgID, privateProject.ID)
		var integration struct {
			Revision string `json:"revision"`
		}
		hubfixture.Decode(t, apiCall(http.MethodGet, base+"/integration", nil, http.StatusOK), &integration)
		markdown := "---\ntracker:\n  kind: hub_native\n---\nImplement the assigned issue carefully.\n"
		apiCall(http.MethodPut, base+"/onboarding/integration", map[string]any{
			"idempotency_key":   "save-cloud-guidance",
			"expected_revision": integration.Revision,
			"intake":            "disabled",
			"projection":        "disabled",
			"workflow_markdown": markdown,
		}, http.StatusOK)
		wf, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{WorkflowPath: "Cloud WORKFLOW.md", Workflow: []byte(markdown)})
		if err != nil {
			t.Fatal(err)
		}
		wf.Definition.Layout = config.ProjectDefinitionCloud
		candidate, err := config.ResolvePolicy(wf)
		if err != nil {
			t.Fatal(err)
		}
		binding := runnerauth.NewBinding()
		var enrollment runnerauth.Enrollment
		hubfixture.Decode(t, apiCall(http.MethodPost, orgBase+"/runner-enrollments", runnerauth.EnrollmentRequest{
			Binding: binding, ProjectIDs: []tracker.ProjectID{privateProject.ID}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 900,
		}, http.StatusCreated), &enrollment)
		credential, err := apikey.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, orgBase+"/runner-enrollments/redeem", enrollment.Token, runnerauth.Redemption{
			BackendIsolation: isolation.Report{"test": {isolation.Sandbox, isolation.NativeTrusted}}, Binding: binding, Credential: credential, Hostname: "cloud-guidance-host", DisplayName: "Guidance runner", Capacity: 1, Version: "test", OS: "linux", Architecture: "arm64",
		}), http.StatusCreated)
		if _, err := h.Admin.ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", orgID, privateProject.ID); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, h.Hub.Request(t, http.MethodPost, base+"/policy/observed", credential, policy.Observation{Descriptor: candidate}), http.StatusNoContent)

		var setup struct {
			ObservedPolicies []policy.ObservedPolicy `json:"observed_policies"`
			Policy           struct {
				Policy *policy.Descriptor `json:"policy"`
			} `json:"policy"`
		}
		hubfixture.Decode(t, apiCall(http.MethodGet, base+"/onboarding", nil, http.StatusOK), &setup)
		if len(setup.ObservedPolicies) != 0 {
			t.Fatalf("expected empty observed_policies, got %d", len(setup.ObservedPolicies))
		}
		if setup.Policy.Policy == nil || setup.Policy.Policy.ID != candidate.ID || setup.Policy.Policy.Authored == nil || !strings.Contains(setup.Policy.Policy.Authored.Files["WORKFLOW.md"], "Implement the assigned issue carefully.") {
			t.Fatalf("unexpected onboarding policy: %+v", setup.Policy.Policy)
		}
		var stored policyReadView
		hubfixture.Decode(t, apiCall(http.MethodGet, base+"/policy", nil, http.StatusOK), &stored)
		if stored.Policy == nil || stored.Policy.ID != setup.Policy.Policy.ID || stored.Policy.Configuration == nil || !reflect.DeepEqual(stored.Policy.Authored, setup.Policy.Policy.Authored) || stored.ApprovedBy != "repository-default-branch" {
			t.Fatalf("auto-applied policy = %+v (approved_by=%q)", stored.Policy, stored.ApprovedBy)
		}
	})
}
