package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (f *browserHostedFixture) seedCoordinatorWorkflow(t *testing.T) {
	t.Helper()
	r := enrollAppRunner(t, f, "Workflow runner", "test", runnerauth.Claim)
	current := hubTestPolicy()
	states := HostedProjectStates()
	states = append(states, tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"Human Review", "Merging", "Blocked"}})
	current.Workflow = &policy.Workflow{Source: "detent.yaml", Revision: current.SourceRevision, States: states}
	current = current.WithID()
	selected := current
	selected.SourceRevision = strings.Repeat("b", 40)
	selected.Workflow = &policy.Workflow{Source: "detent.yaml", Revision: selected.SourceRevision, States: states}
	selected.Gates.GitHubPullRequest = true
	selected.Gates.Validator = true
	selected = selected.WithID()
	coordinatorFixtureProject(t, f.service, "org_browser_preview", tracker.ProjectID(f.project), func(row *projectstore.Record) { row.Settings.CheckoutRepository = "example-org/example-project" })
	scope := "org_browser_preview/" + f.project
	if _, err := f.service.approveTestTenantPolicy(t.Context(), scope, "fixture", policy.Change{ExpectedID: hubTestPolicy().ID, Policy: current}); err != nil {
		t.Fatal(err)
	}
	view := runnerauth.ProjectConfiguration{ProjectID: f.project, Authority: "local_global_configuration", Registered: true, RuntimeRegistered: true, Source: "configured_committed_workflow", ConfigRevision: strings.Repeat("c", 64), SelectedPolicy: &selected, EffectivePolicy: &current, ObservedAt: f.service.config.Clock()}
	heartbeat := func() {
		t.Helper()
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, browserHostedOrganizationBase+"/projects/"+f.project+"/machines/"+string(r.MachineID)+"/heartbeat", r.Credential, map[string]any{"display_name": "Workflow runner", "capacity": 1, "version": "test", "project_configuration": view}), http.StatusOK)
	}
	heartbeat()
	if err := coordinatorFixturePolicyObservation(t.Context(), f.service, scope, r.RunnerID, policy.Observation{Descriptor: selected, Source: &policy.RepositorySource{Repository: "example-org/example-project", Commit: selected.SourceRevision}}); err != nil {
		t.Fatal(err)
	}
	backend := f.service.conversations.Config.Backend.(*fakeCoordinatorBackend)
	backend.setRun(func(ctx context.Context, turn int, handle runner.AgentToolHandler, update runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
		heartbeat()
		configuration, err := handle(ctx, runner.AgentToolCall{Name: operatortool.LocalProjectConfiguration, Arguments: json.RawMessage(`{}`)})
		if err != nil {
			return runner.AgentTurnResult{}, err
		}
		approval, err := handle(ctx, runner.AgentToolCall{Name: "get_project_policy", Arguments: json.RawMessage(`{}`)})
		if err != nil {
			return runner.AgentTurnResult{}, err
		}
		if !configuration.Success || !approval.Success {
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "Workflow configuration is unavailable."})
		}
		var observed runnerauth.ProjectConfiguration
		if err := json.Unmarshal([]byte(configuration.Content), &observed); err != nil {
			return runner.AgentTurnResult{}, err
		}
		var approved struct {
			Data policy.Approval `json:"data"`
		}
		if err := json.Unmarshal([]byte(approval.Content), &approved); err != nil {
			return runner.AgentTurnResult{}, err
		}
		if observed.SelectedPolicy == nil || observed.EffectivePolicy == nil || approved.Data.Policy.Workflow == nil {
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "The runner configuration owner is unavailable; inspect its current report before changing workflow."})
		}
		prompt := strings.ToLower(backend.request(t, turn-1).Prompt)
		if _, pending, ok := strings.Cut(prompt, "</transcript>"); ok {
			prompt = pending
		}
		var call runner.AgentToolCall
		if strings.Contains(prompt, "approve workflow policy") {
			raw, err := json.Marshal(map[string]any{"runner_id": r.RunnerID, "expected_policy_id": approved.Data.Policy.ID, "selected_policy_id": observed.SelectedPolicy.ID})
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			call = runner.AgentToolCall{Name: "approve_project_policy", Arguments: raw}
		} else if strings.Contains(prompt, "apply workflow policy") {
			raw, err := json.Marshal(map[string]any{"runner_id": r.RunnerID, "expected_runner_revision": observed.RunnerRevision, "expected_config_revision": observed.ConfigRevision, "expected_policy_id": observed.EffectivePolicy.ID, "policy_id": approved.Data.Policy.ID, "source_revision": approved.Data.Policy.SourceRevision})
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			call = runner.AgentToolCall{Name: "apply_local_project_policy", Arguments: raw}
		}
		if call.Name != "" {
			result, err := handle(ctx, call)
			if err != nil {
				return runner.AgentTurnResult{}, err
			}
			text := "Review the settings diff in the proposal. Approval and runner adoption are separate."
			if !result.Success {
				text = "The change was refused: " + result.Content
			}
			return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: text})
		}
		text := fmt.Sprintf("The repository owns the workflow from %s at revision %s. Rework dispatchable: %t; Human Review dispatchable: %t. The Hub-approved policy requires a GitHub PR: %t; validator: %t; project human review: %t. An issue hold can still require review. The registered runner's host finalizer owns signing and native Change publication; its delivery owner creates the required PR.\n\nApproved policy: %s. Effective runner policy: %s. Runner application pending: %t. Approval alone does not prove adoption.", approved.Data.Policy.Workflow.Source, approved.Data.Policy.SourceRevision, slices.ContainsFunc(approved.Data.Policy.Workflow.States, func(state policy.State) bool { return state.Name == "Rework" && state.Dispatchable }), slices.ContainsFunc(approved.Data.Policy.Workflow.States, func(state policy.State) bool { return state.Name == "Human Review" && state.Dispatchable }), approved.Data.Policy.Gates.GitHubPullRequest, approved.Data.Policy.Gates.Validator, approved.Data.Policy.Gates.HumanReview, approved.Data.Policy.ID, observed.EffectivePolicy.ID, observed.Pending)
		return runner.AgentTurnResult{}, update(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: text})
	})
}

func coordinatorFixtureWrite(t *testing.T, s *Service, organization tracker.OrganizationID, change func(tenantstore.Writer) error) {
	t.Helper()
	if err := s.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(t.Context()); err != nil {
			return err
		}
		return change(w)
	}); err != nil {
		t.Fatal(err)
	}
}

func coordinatorFixtureProject(t *testing.T, s *Service, organization tracker.OrganizationID, project tracker.ProjectID, change func(*projectstore.Record)) {
	t.Helper()
	coordinatorFixtureWrite(t, s, organization, func(w tenantstore.Writer) error {
		row, err := w.ProjectRecord(t.Context(), project)
		if err != nil {
			return err
		}
		change(&row)
		_, err = w.UpdateProjectRecord(t.Context(), row)
		return err
	})
}

func coordinatorFixtureClearPolicyPin(t *testing.T, s *Service, organization tracker.OrganizationID, project tracker.ProjectID) {
	t.Helper()
	if _, err := hostedPostgresAdmin(t, s).ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", organization, project); err != nil {
		t.Fatal(err)
	}
}

func coordinatorFixturePolicyObservation(ctx context.Context, s *Service, scope, reporter string, observation policy.Observation) error {
	organization, project, ok := strings.Cut(scope, "/")
	if !ok {
		return hubapi.NativeNotFound()
	}
	row, err := eventstore.NewContent(s.RunDetailStore()).PrepareProjectPolicy(ctx, tracker.OrganizationID(organization), observation.Descriptor)
	if err != nil {
		return err
	}
	row.ProjectID = tracker.ProjectID(project)
	return s.config.TenantRepository.WriteTenant(ctx, row.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RecordProjectPolicyObservation(ctx, policystore.Observation{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, RunnerID: reporter, PolicyID: row.PolicyID, ObservedAt: s.config.Clock(), Revision: row, Source: observation.Source})
		return err
	})
}

func reportConversationModels(t *testing.T, f conversationAPIFixture, models ...string) {
	t.Helper()
	runner := prepareRunner(t, f.nativeFixture, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.enroll(t)
	now, err := f.service.database.currentTime()
	if err != nil {
		t.Fatal(err)
	}
	publishCapacity(t, f.nativeFixture, runner, providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "primary", Models: models,
		MaxConcurrent: 2, Availability: "available", ObservedAt: now,
	})
}
