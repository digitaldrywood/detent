package coordinator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/config"
	convpkg "github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func workflowHubTestPolicy() policy.Descriptor {
	return policy.Descriptor{
		SourceRevision: strings.Repeat("a", 40),
		SourceDigest:   policy.Digest([]byte("source")),
		ConfigDigest:   policy.Digest([]byte("config")),
		Gates: policy.Gates{
			Kind:            "command",
			PlanReview:      "human",
			PlanStopDigest:  policy.Digest([]byte("Plan Review")),
			AutomatedReview: "optional",
			MergeMethod:     "squash",
		},
	}.WithID()
}

func workflowResolvedPolicy(t *testing.T, states []policy.State, revision string, promotion bool) policy.Descriptor {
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

func workflowDecodeToolResult(t *testing.T, result runner.AgentToolResult, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(result.Content), target); err != nil {
		t.Fatalf("decode tool result %q: %v", result.Content, err)
	}
}

func (f coordinatorFixture) lockWriteTenant(t *testing.T, change func(tenantstore.Writer) error) {
	t.Helper()
	f.writeTenant(t, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(t.Context()); err != nil {
			return err
		}
		return change(w)
	})
}

func (f coordinatorFixture) updateProject(t *testing.T, change func(*projectstore.Record)) {
	t.Helper()
	f.lockWriteTenant(t, func(w tenantstore.Writer) error {
		row, err := w.ProjectRecord(t.Context(), f.Project)
		if err != nil {
			return err
		}
		change(&row)
		_, err = w.UpdateProjectRecord(t.Context(), row)
		return err
	})
}

func (f coordinatorFixture) clearPolicyPin(t *testing.T) {
	t.Helper()
	if _, err := f.Admin.ExecContext(t.Context(), "DELETE FROM project_policies WHERE organization_id=$1 AND project_id=$2", f.Primary, f.Project); err != nil {
		t.Fatal(err)
	}
}

func (f coordinatorFixture) recordPolicyObservation(ctx context.Context, project tracker.ProjectID, reporter string, observation policy.Observation) error {
	row, err := eventstore.NewContent(f.Config.RunDetails).PrepareProjectPolicy(ctx, f.Primary, observation.Descriptor)
	if err != nil {
		return err
	}
	row.ProjectID = project
	return f.Repository.WriteTenant(ctx, f.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RecordProjectPolicyObservation(ctx, policystore.Observation{
			OrganizationID: f.Primary,
			ProjectID:      project,
			RunnerID:       reporter,
			PolicyID:       row.PolicyID,
			ObservedAt:     f.Now(),
			Revision:       row,
			Source:         observation.Source,
		})
		return err
	})
}

func (f coordinatorFixture) seedWorkflowMarkdown(t *testing.T, markdown string) {
	t.Helper()
	raw, err := json.Marshal(markdown)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := eventstore.NewContent(f.Config.RunDetails).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: f.Primary}, raw)
	if err != nil {
		t.Fatal(err)
	}
	f.updateProject(t, func(row *projectstore.Record) {
		row.Settings.WorkflowKey, row.Settings.WorkflowSHA256 = payload.PayloadObjectKey, payload.PayloadSHA256
		row.Settings.WorkflowBytes, row.Settings.WorkflowContentBytes = payload.PayloadBytes, payload.PayloadContentBytes
	})
}

func (f coordinatorFixture) seedHubConfiguration(t *testing.T, runnerID string, view runnerauth.ProjectConfiguration) {
	t.Helper()
	view.Authority = "hub_configuration"
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := f.Config.RunDetails.StoreDetail(t.Context(), string(f.Primary), raw)
	if err != nil {
		t.Fatal(err)
	}
	f.writeTenant(t, func(w tenantstore.Writer) error {
		identity, err := w.RunnerIdentity(t.Context(), runnerID)
		if err != nil {
			return err
		}
		owner := w.(postgres.ConfigurationWriter)
		now := f.Now().UTC()
		authority := postgres.ConfigurationAuthority{RunnerID: runnerID, EnrollmentID: identity.EnrollmentID, Revision: identity.Revision, At: now}
		if _, err := owner.InitializeConfiguration(t.Context(), postgres.ConfigurationHeader{OrganizationID: f.Primary, RunnerID: runnerID, SourceRevision: view.ConfigRevision, CreatedAt: now}, authority); err != nil {
			return err
		}
		header, err := owner.ConfigurationHeader(t.Context(), runnerID)
		if err != nil {
			return err
		}
		_, err = owner.ApplyConfiguration(t.Context(), postgres.ConfigurationChange{
			OrganizationID:         f.Primary,
			Authority:              authority,
			ExpectedRevision:       header.Revision,
			ExpectedSourceRevision: header.SourceRevision,
			SourceRevision:         view.ConfigRevision,
			Projects:               []postgres.ConfigurationProject{projectops.ConfigurationProjectRow(f.Primary, runnerID, view, ref, now)},
		})
		return err
	})
}

func (f coordinatorFixture) readRunnerIdentity(t *testing.T, id string) (runnerstore.Identity, bool) {
	t.Helper()
	var record runnerstore.Identity
	var hasCommand bool
	if err := f.Repository.ReadTenant(t.Context(), f.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		record, err = r.RunnerIdentity(t.Context(), id)
		if err != nil {
			return err
		}
		cmd, err := r.(postgres.ConfigurationReader).ConfigurationCommand(t.Context(), id, f.Project)
		if err == nil {
			hasCommand = cmd.RequestID != ""
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return record, hasCommand
}

func (f coordinatorFixture) approvePolicy(t *testing.T, owner hubfixture.HostedUser, project tracker.ProjectID, change policy.Change) {
	t.Helper()
	path := hubfixture.ProjectBase(f.Primary, project) + "/policy"
	response := f.Request(t, owner, http.MethodPut, path, change)
	hubfixture.RequireStatus(t, response, http.StatusOK)
}

func (f coordinatorFixture) readProjectPolicy(t *testing.T, owner hubfixture.HostedUser, project tracker.ProjectID) policy.Approval {
	t.Helper()
	path := hubfixture.ProjectBase(f.Primary, project) + "/policy"
	response := f.Request(t, owner, http.MethodGet, path, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var approval policy.Approval
	hubfixture.Decode(t, response, &approval)
	return approval
}

func TestCoordinatorWorkflowTools(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, tool, role string
		refuse           bool
		status           int
	}{
		{name: "grounded reads", tool: "get_project_policy", role: "member"},
		{name: "disabled delivery", tool: "get_project_policy", role: "member"},
		{name: "runner discovery", tool: operatortool.LocalProjectConfiguration, role: "member"},
		{name: "ambiguous runners", tool: operatortool.LocalProjectConfiguration, role: "owner", refuse: true},
		{name: "explicit runner selection", tool: operatortool.LocalProjectConfiguration, role: "owner"},
		{name: "missing runner owner", tool: operatortool.LocalProjectConfiguration, role: "member"},
		{name: "foreign project", tool: "get_project_policy", role: "owner", refuse: true},
		{name: "first approval", tool: "approve_project_policy", role: "owner", status: http.StatusOK},
		{name: "approve authored policy", tool: "approve_project_policy", role: "owner", status: http.StatusOK},
		{name: "approve gates", tool: "approve_project_policy", role: "owner", status: http.StatusOK},
		{name: "uncommitted policy denied", tool: "approve_project_policy", role: "owner", refuse: true},
		{name: "admin approval", tool: "approve_project_policy", role: "admin", status: http.StatusOK},
		{name: "viewer approval denied", tool: "approve_project_policy", role: "viewer", refuse: true},
		{name: "member approval denied", tool: "approve_project_policy", role: "member", refuse: true},
		{name: "stale approval preview", tool: "approve_project_policy", role: "owner", refuse: true},
		{name: "stale approval submission", tool: "approve_project_policy", role: "owner", status: http.StatusConflict},
		{name: "selected policy changes after preview", tool: "approve_project_policy", role: "owner", status: http.StatusConflict},
		{name: "selected policy unavailable after preview", tool: "approve_project_policy", role: "owner", status: http.StatusConflict},
		{name: "selected source becomes read only", tool: "approve_project_policy", role: "owner", status: http.StatusConflict},
		{name: "approval foreign project submission", tool: "approve_project_policy", role: "owner", status: http.StatusForbidden},
		{name: "approval foreign request submission", tool: "approve_project_policy", role: "owner", status: http.StatusForbidden},
		{name: "grant revoked", tool: "approve_project_policy", role: "owner", status: http.StatusNotFound},
		{name: "apply pending then adopted", tool: "apply_local_project_policy", role: "owner", status: http.StatusOK},
		{name: "member application denied", tool: "apply_local_project_policy", role: "member", refuse: true},
		{name: "stale application preview", tool: "apply_local_project_policy", role: "owner", refuse: true},
		{name: "stale runner submission", tool: "apply_local_project_policy", role: "owner", status: http.StatusConflict},
		{name: "unapproved application", tool: "apply_local_project_policy", role: "owner", refuse: true},
		{name: "stale cloud workflow", tool: "update_project_integration", role: "owner", status: http.StatusConflict},
		{name: "changed selected policy", tool: "approve_project_policy", role: "owner", refuse: true},
		{name: "cloud workflow", tool: "update_project_integration", role: "owner", status: http.StatusOK},
		{name: "maximum cloud workflow", tool: "update_project_integration", role: "owner", status: http.StatusOK},
		{name: "escaped cloud workflow", tool: "update_project_integration", role: "owner", status: http.StatusOK},
		{name: "leased work item refuses cloud workflow", tool: "update_project_integration", role: "owner", status: http.StatusUnprocessableEntity},
		{name: "oversized cloud workflow", tool: "update_project_integration", role: "owner", refuse: true},
		{name: "repository workflow refusal", tool: "update_project_integration", role: "owner", refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := newInteractiveBackend()
			h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
				cfg.Conversation = &hubserver.ConversationConfig{
					Enabled:         true,
					Backend:         backend,
					Workspace:       t.TempDir(),
					ArchiveContents: &contents{objects: map[string][]byte{}},
				}
			})
			f := coordinatorFixture{Hosted: h, backend: backend}
			f.clearPolicyPin(t)
			f.updateProject(t, func(row *projectstore.Record) {
				if !slices.ContainsFunc(row.States, func(state tracker.NativeState) bool { return state.Name == "Human Review" }) {
					row.States = append(row.States, tracker.NativeState{Name: "Human Review", Transitions: []string{"Todo", "Done"}})
				}
			})
			owner := f.User(t, "workflow-owner", "owner", "owner@example.test", "write", "")
			f.Grant(t, owner, f.Project, true, true)
			user := owner
			if test.role != "owner" {
				user = f.User(t, "workflow-caller", test.role, "caller@example.test", "write", "")
				f.Grant(t, user, f.Project, true, true)
			}
			native := hubfixture.Native{
				Hub:     f.Hub,
				Project: tracker.NativeProject{ID: f.Project, OrganizationID: f.Primary},
				Base:    f.Base,
			}
			enroll := func() hubfixture.Runner {
				t.Helper()
				response := f.Request(t, owner, http.MethodPost, hubfixture.OrganizationBase(f.Primary)+"/runner-enrollments", runnerauth.EnrollmentRequest{
					ProjectIDs: []tracker.ProjectID{f.Project},
					Operations: []string{runnerauth.Read, runnerauth.Heartbeat, runnerauth.Claim},
					TTLSeconds: 900,
				})
				hubfixture.RequireStatus(t, response, http.StatusCreated)
				var enrollment runnerauth.Enrollment
				hubfixture.Decode(t, response, &enrollment)
				credential, err := apikey.GenerateToken()
				if err != nil {
					t.Fatal(err)
				}
				binding := runnerauth.NewBinding()
				return hubfixture.Runner{
					Native:     native,
					OrgBase:    hubfixture.OrganizationBase(f.Primary),
					Enrollment: enrollment,
					Binding:    binding,
					Redemption: runnerauth.Redemption{
						Binding:          binding,
						Credential:       credential,
						Hostname:         "customer-host",
						DisplayName:      "Workflow runner",
						Capacity:         2,
						Version:          "test",
						BackendIsolation: isolation.Report{"test": {isolation.NativeTrusted, isolation.Sandbox}},
					},
				}
			}
			r := enroll()
			r.Enroll(t)
			current := workflowHubTestPolicy()
			if test.name == "grounded reads" || test.name == "disabled delivery" {
				current.Gates.GitHubPullRequest = test.name == "grounded reads"
				current.Gates.Validator = true
				states := append(hubserver.HostedProjectStates(), tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"Human Review", "Merging", "Blocked"}})
				current.Workflow = &policy.Workflow{Source: "detent.yaml", Revision: current.SourceRevision, States: states}
				current = current.WithID()
			}
			selected := current
			selected.SourceRevision = strings.Repeat("b", 40)
			selected.Gates.GitHubPullRequest = true
			selected.Gates.HumanReview = test.name == "disabled delivery"
			selected.Gates.Validator = true
			selected = selected.WithID()
			repository := "example-org/example-project"
			if test.name == "approve authored policy" {
				repository = "acme/orders"
				selected = workflowResolvedPolicy(t, hubserver.HostedProjectStates(), strings.Repeat("b", 40), false)
			}
			f.updateProject(t, func(row *projectstore.Record) { row.Settings.CheckoutRepository = repository })
			if test.name != "first approval" {
				f.approvePolicy(t, owner, f.Project, policy.Change{Policy: current})
			}
			view := runnerauth.ProjectConfiguration{
				ProjectID:         string(f.Project),
				Authority:         "hub_configuration",
				Registered:        true,
				RuntimeRegistered: true,
				Source:            "configured_committed_workflow",
				ConfigRevision:    strings.Repeat("c", 64),
				SelectedPolicy:    &selected,
				EffectivePolicy:   &current,
				ObservedAt:        f.Now(),
			}
			if test.name == "uncommitted policy denied" {
				view.Source = "configured_local_workflow_read_only"
			}
			post := func() (routing runnerauth.RoutingSnapshot) {
				t.Helper()
				response := f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, map[string]any{
					"display_name":          "Workflow runner",
					"capacity":              2,
					"version":               "test",
					"protocol_major":        2,
					"backend_isolation":     r.Redemption.BackendIsolation,
					"project_configuration": view,
				})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &routing)
				return routing
			}
			if test.name != "first approval" && test.name != "missing runner owner" {
				f.seedHubConfiguration(t, r.Binding.RunnerID, view)
			}
			if test.name != "missing runner owner" {
				post()
			}
			if err := f.recordPolicyObservation(t.Context(), f.Project, r.Binding.RunnerID, policy.Observation{
				Descriptor: selected,
				Source:     &policy.RepositorySource{Repository: repository, Commit: selected.SourceRevision},
			}); err != nil {
				t.Fatal(err)
			}
			if test.name == "ambiguous runners" || test.name == "explicit runner selection" {
				second := enroll()
				second.Enroll(t)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(second.Binding.MachineID)+"/heartbeat", second.Redemption.Credential, map[string]any{
					"display_name":          "Second runner",
					"capacity":              2,
					"version":               "test",
					"protocol_major":        2,
					"backend_isolation":     second.Redemption.BackendIsolation,
					"project_configuration": view,
				}), http.StatusOK)
			}
			if test.tool == "apply_local_project_policy" && test.name != "unapproved application" {
				f.approvePolicy(t, owner, f.Project, policy.Change{ExpectedID: current.ID, Policy: selected})
			}
			holdResponse := f.Request(t, owner, http.MethodPost, f.Base+"/work-items", map[string]any{
				"idempotency_key": "held-issue",
				"title":           "Keep this issue in review",
				"body":            hubfixture.IssueBody() + "\n<!-- detent:no-dispatch -->",
				"state":           "Human Review",
			})
			hubfixture.RequireStatus(t, holdResponse, http.StatusOK)
			var held tracker.NativeIssue
			hubfixture.Decode(t, holdResponse, &held)
			if test.name == "repository workflow refusal" {
				f.updateProject(t, func(row *projectstore.Record) {
					row.Core.WorkflowSource = "detent.yaml"
					row.Core.WorkflowSourceRevision = current.SourceRevision
				})
			}
			var foreignProject tracker.ProjectID
			if test.name == "approval foreign project submission" {
				response := f.Request(t, owner, http.MethodPost, hubfixture.OrganizationBase(f.Primary)+"/projects", map[string]any{
					"idempotency_key": "second-project",
					"name":            "Second workflow project",
					"grant_access":    true,
					"states":          hubserver.HostedProjectStates(),
				})
				hubfixture.RequireStatus(t, response, http.StatusCreated)
				var second tracker.NativeProject
				hubfixture.Decode(t, response, &second)
				f.Grant(t, user, second.ID, true, true)
				foreignProject = second.ID
				f.approvePolicy(t, owner, second.ID, policy.Change{Policy: current})
				if err := f.recordPolicyObservation(t.Context(), second.ID, r.Binding.RunnerID, policy.Observation{
					Descriptor: selected,
					Source:     &policy.RepositorySource{Repository: repository, Commit: selected.SourceRevision},
				}); err != nil {
					t.Fatal(err)
				}
			}

			var conversationID string
			var session *turnSession
			if test.role == "viewer" {
				response := f.Request(t, owner, http.MethodPost, f.Base+"/conversations", map[string]any{"key": "workflow-chat"})
				hubfixture.RequireStatus(t, response, http.StatusCreated)
				var created struct {
					Conversation struct {
						ID string `json:"id"`
					} `json:"conversation"`
				}
				hubfixture.Decode(t, response, &created)
				conversationID = created.Conversation.ID
				f.lockWriteTenant(t, func(w tenantstore.Writer) error {
					row, err := w.Conversation(t.Context(), f.Project, conversationID)
					if err != nil {
						return err
					}
					row.Visibility = convpkg.VisibilityShared
					_, err = w.UpdateConversation(t.Context(), row, row.Revision)
					return err
				})
				session = f.viewerTools(t, conversationID, user)
			} else {
				response := f.Request(t, user, http.MethodPost, f.Base+"/conversations", map[string]any{
					"key":           "workflow-chat",
					"first_message": map[string]any{"key": "workflow-message", "text": "Explain this project's workflow"},
				})
				hubfixture.RequireStatus(t, response, http.StatusCreated)
				var created struct {
					Conversation struct {
						ID string `json:"id"`
					} `json:"conversation"`
				}
				hubfixture.Decode(t, response, &created)
				conversationID = created.Conversation.ID
				select {
				case session = <-backend.sessions:
					t.Cleanup(session.close)
				case <-testenv.WaitContext(t, t.Context()).Done():
					t.Fatal("coordinator turn did not start")
				}
			}

			before, _ := f.readRunnerIdentity(t, r.Binding.RunnerID)
			args := map[string]any{}
			switch test.tool {
			case "approve_project_policy":
				expected := current.ID
				if test.name == "first approval" {
					expected = ""
				}
				if test.name == "stale approval preview" {
					expected = "stale"
				}
				args["expected_policy_id"], args["selected_policy_id"], args["runner_id"] = expected, selected.ID, r.Binding.RunnerID
			case "apply_local_project_policy":
				revision := before.Revision
				if test.name == "stale application preview" {
					revision++
				}
				args = map[string]any{
					"runner_id":                r.Binding.RunnerID,
					"expected_runner_revision": revision,
					"expected_config_revision": view.ConfigRevision,
					"expected_policy_id":       current.ID,
					"source_revision":          selected.SourceRevision,
					"policy_id":                selected.ID,
				}
			case "update_project_integration":
				args["workflow_markdown"] = "---\ntracker:\n  kind: hub_native\n  lanes: [{name: Backlog, role: holding}, {name: Todo, role: active}, {name: In Progress, role: active}, {name: Rework, role: active}, {name: Merging, role: active}, {name: Blocked, role: holding}, {name: Human Review, role: holding}, {name: Plan Review, role: holding}, {name: Done, role: terminal}, {name: Cancelled, role: terminal}]\nplan:\n  enabled: true\n---\nComplete the issue.\n"
				if test.name == "maximum cloud workflow" || test.name == "escaped cloud workflow" || test.name == "oversized cloud workflow" {
					markdown := args["workflow_markdown"].(string)
					size, padding := 128*1024, "w"
					if test.name == "oversized cloud workflow" {
						size++
					}
					if test.name == "escaped cloud workflow" {
						padding = "&"
						f.seedWorkflowMarkdown(t, markdown+strings.Repeat(">", size-len(markdown)))
					}
					args["workflow_markdown"] = markdown + strings.Repeat(padding, size-len(markdown))
					for _, tool := range session.tools() {
						if tool.Name == test.tool {
							var schema struct {
								Properties map[string]struct {
									MaxLength int `json:"maxLength"`
								} `json:"properties"`
							}
							if err := json.Unmarshal(tool.InputSchema, &schema); err != nil || schema.Properties["workflow_markdown"].MaxLength != 128*1024 {
								t.Fatalf("workflow tool does not advertise the supported document limit: %s err=%v", tool.InputSchema, err)
							}
						}
					}
				}
			}
			if test.name == "changed selected policy" {
				args["selected_policy_id"] = "policy_old_observation"
			}
			if test.name == "foreign project" {
				args["project_id"] = "prj_foreign"
			}
			if test.name == "explicit runner selection" {
				args["runner_id"] = r.Binding.RunnerID
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			result, err := session.handle(t, runner.AgentToolCall{Name: test.tool, Arguments: raw})
			if err != nil || result.Success == test.refuse {
				t.Fatalf("tool result=%+v err=%v", result, err)
			}
			if test.name == "grounded reads" || test.name == "disabled delivery" {
				request := session.request
				seen := map[string]bool{}
				for _, tool := range session.tools() {
					if seen[tool.Name] {
						t.Fatalf("duplicate coordinator tool: %s", tool.Name)
					}
					seen[tool.Name] = true
				}
				if !strings.Contains(request.Prompt, "<workflow_evidence>") || !strings.Contains(request.Prompt, current.ID) || !strings.Contains(request.Prompt, `"workflow_source":"detent.yaml"`) || !strings.Contains(request.Prompt, `"name":"Rework","terminal":false,"dispatchable":true`) || !strings.Contains(request.Prompt, `"human_review":false`) || !strings.Contains(request.Prompt, fmt.Sprintf(`"github_pull_request":%t`, current.Gates.GitHubPullRequest)) {
					t.Fatalf("coordinator lacked workflow grounding: %s", request.Prompt)
				}
				_, afterEvidence, hasEvidence := strings.Cut(request.Prompt, "<workflow_evidence>")
				evidenceBlock, _, hasClose := strings.Cut(afterEvidence, "</workflow_evidence>")
				if !hasEvidence || !hasClose || !strings.Contains(evidenceBlock, current.ID) || !strings.Contains(evidenceBlock, selected.ID) || !strings.Contains(evidenceBlock, r.Binding.RunnerID) || !strings.Contains(evidenceBlock, `"project_id":"`+string(f.Project)+`"`) {
					t.Fatalf("missing workflow evidence: %s", evidenceBlock)
				}
				var approved struct {
					Data struct {
						Policy json.RawMessage `json:"policy"`
					} `json:"data"`
				}
				workflowDecodeToolResult(t, result, &approved)
				configuration, err := session.handle(t, runner.AgentToolCall{Name: operatortool.LocalProjectConfiguration, Arguments: json.RawMessage(`{}`)})
				if err != nil || !configuration.Success {
					t.Fatalf("configuration result=%+v err=%v", configuration, err)
				}
				var policies struct {
					Selected  json.RawMessage `json:"selected_policy"`
					Effective json.RawMessage `json:"effective_policy"`
				}
				workflowDecodeToolResult(t, configuration, &policies)
				for _, check := range []struct {
					name string
					raw  json.RawMessage
					want policy.Descriptor
				}{
					{"approved", approved.Data.Policy, current},
					{"selected", policies.Selected, selected},
					{"effective", policies.Effective, current},
				} {
					var descriptor policy.Descriptor
					var fields struct {
						Gates map[string]any `json:"gates"`
					}
					if err := json.Unmarshal(check.raw, &descriptor); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(check.raw, &fields); err != nil {
						t.Fatal(err)
					}
					for key, want := range map[string]bool{"human_review": check.want.Gates.HumanReview, "github_pull_request": check.want.Gates.GitHubPullRequest} {
						if got, present := fields.Gates[key]; !present || got != want {
							t.Fatalf("%s gate %s=%v present=%t, want %t", check.name, key, got, present, want)
						}
					}
					if !reflect.DeepEqual(descriptor, check.want) || descriptor.WithID().ID != check.want.ID {
						t.Fatalf("%s explanatory policy changed identity or settings", check.name)
					}
				}
				stored := f.readProjectPolicy(t, owner, f.Project)
				if !reflect.DeepEqual(stored.Policy, current) {
					t.Fatalf("grounded reads changed stored policy: %+v", stored)
				}
				holdResponse = f.Request(t, owner, http.MethodGet, f.Base+"/work-items/"+string(held.WorkItemID), nil)
				hubfixture.RequireStatus(t, holdResponse, http.StatusOK)
				var preserved tracker.NativeIssue
				hubfixture.Decode(t, holdResponse, &preserved)
				if preserved.State != held.State || preserved.Body != held.Body || preserved.Revision != held.Revision {
					t.Fatalf("grounded reads changed issue hold: %+v", preserved)
				}
			}
			if test.name == "runner discovery" || test.name == "explicit runner selection" {
				var configuration runnerauth.ProjectConfiguration
				workflowDecodeToolResult(t, result, &configuration)
				if configuration.RunnerID != r.Binding.RunnerID || configuration.SelectedPolicy.ID != selected.ID || configuration.EffectivePolicy.ID != current.ID {
					t.Fatalf("configuration=%+v", configuration)
				}
			}
			if test.name == "missing runner owner" && !strings.Contains(result.Content, "unavailable") && !strings.Contains(result.Content, "stopped") {
				t.Fatalf("missing owner=%s", result.Content)
			}
			after, hasCommand := f.readRunnerIdentity(t, r.Binding.RunnerID)
			if after.Revision != before.Revision || hasCommand {
				t.Fatal("read/preview mutated runner")
			}

			msgReader := user
			if test.role == "viewer" {
				msgReader = owner
			}
			msgResp := f.Request(t, msgReader, http.MethodGet, f.Base+"/conversations/"+conversationID+"/messages?limit=100", nil)
			hubfixture.RequireStatus(t, msgResp, http.StatusOK)
			var msgPage struct {
				Messages []struct {
					Data json.RawMessage `json:"data"`
				} `json:"messages"`
			}
			hubfixture.Decode(t, msgResp, &msgPage)
			var action chat.Action
			for _, m := range msgPage.Messages {
				var data struct {
					Proposal struct {
						Action chat.Action `json:"action"`
					} `json:"operator_action"`
				}
				if json.Unmarshal(m.Data, &data) == nil && string(data.Proposal.Action.Kind) == test.tool {
					action = data.Proposal.Action
				}
			}
			if test.status == 0 {
				if action.ID != "" {
					t.Fatal("read/refusal created mutation preview")
				}
				return
			}
			if action.ID == "" || action.ProjectID != string(f.Project) {
				t.Fatalf("preview=%+v", action)
			}
			if test.tool == "approve_project_policy" && test.name != "first approval" && test.name != "approve authored policy" && !strings.Contains(action.Description, "gates.github_pull_request: false → true") {
				t.Fatalf("missing diff: %s", action.Description)
			}
			if test.tool == "apply_local_project_policy" && !strings.Contains(action.Description, "Application is pending until this runner reports it applied") {
				t.Fatalf("application preview does not state pending adoption: %s", action.Description)
			}
			readPolicy := func() policy.Descriptor {
				t.Helper()
				return f.readProjectPolicy(t, owner, f.Project).Policy
			}
			previewed := current
			if test.tool == "apply_local_project_policy" {
				previewed = selected
			}
			if test.name != "first approval" && test.tool != "update_project_integration" && readPolicy().ID != previewed.ID {
				t.Fatal("preview changed the approved policy before confirmation")
			}
			switch test.name {
			case "selected policy changes after preview":
				newSelected := selected
				newSelected.SourceRevision = strings.Repeat("d", 40)
				newSelected = newSelected.WithID()
				view.SelectedPolicy = &newSelected
				post()
			case "selected policy unavailable after preview":
				view.SelectedPolicy = nil
				post()
			case "selected source becomes read only":
				view.Source = "configured_local_workflow_read_only"
				post()
			case "approval foreign project submission", "approval foreign request submission":
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(action.Arguments, &payload); err != nil {
					t.Fatal(err)
				}
				if test.name == "approval foreign project submission" {
					payload["project_id"], _ = json.Marshal(string(foreignProject))
				} else {
					payload["request_id"], _ = json.Marshal("another-request")
				}
				action.Arguments, err = json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
			case "stale approval submission":
				other := selected
				other.Gates.AutoPromote = true
				other = other.WithID()
				f.approvePolicy(t, owner, f.Project, policy.Change{ExpectedID: current.ID, Policy: other})
			case "stale cloud workflow":
				f.updateProject(t, func(*projectstore.Record) {})
			case "leased work item refuses cloud workflow":
				leasedBody := "## Acceptance criteria\nActive runner lease blocks cloud workflow mutation.\n## Must not break\nRunning claims keep their pinned configuration.\n## How we know it worked\nWorkflow edits return unprocessable entity while leased."
				leasedResponse := f.Request(t, owner, http.MethodPost, f.Base+"/work-items", map[string]any{
					"idempotency_key": "leased-issue",
					"title":           "Work in progress",
					"body":            leasedBody,
					"state":           "Todo",
				})
				hubfixture.RequireStatus(t, leasedResponse, http.StatusOK)
				var leased tracker.NativeIssue
				hubfixture.Decode(t, leasedResponse, &leased)
				f.lockWriteTenant(t, func(w tenantstore.Writer) error {
					row, err := w.WorkItem(t.Context(), f.Project, leased.WorkItemID)
					if err != nil {
						return err
					}
					_, err = w.Claim(t.Context(), leasestore.Claim{
						IssueID:          row.ID,
						ExpectedRevision: row.Revision,
						MachineID:        string(r.Binding.MachineID),
						RunnerID:         r.Binding.RunnerID,
						SessionID:        "session_leased",
						LeaseID:          "lease_leased",
						TTL:              time.Hour,
					})
					return err
				})
			case "stale runner submission":
				f.updateRunnerRouting(t, r.Binding.RunnerID, func(*runnerstore.Identity) {})
			case "grant revoked":
				f.Grant(t, user, f.Project, false, false)
			}
			action.Status = chat.ActionApproved
			response := f.Request(t, user, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action)
			hubfixture.RequireStatus(t, response, test.status)
			if test.name == "leased work item refuses cloud workflow" {
				var refusal hubapi.Error
				hubfixture.Decode(t, response, &refusal)
				if refusal.Code != "invalid_request" || refusal.Message != "Finish or cancel active work before deleting this project" {
					t.Fatalf("leased refusal=%s", response.Body.String())
				}
				read, err := session.handle(t, runner.AgentToolCall{Name: "get_project_integration", Arguments: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				var integration hubserver.ProjectIntegration
				workflowDecodeToolResult(t, read, &integration)
				if integration.WorkflowMarkdown == args["workflow_markdown"] {
					t.Fatal("refused workflow edit was persisted")
				}
			}
			if foreignProject != "" {
				approval := f.readProjectPolicy(t, owner, foreignProject)
				if !reflect.DeepEqual(approval.Policy, current) {
					t.Fatalf("foreign project policy changed: %+v", approval)
				}
			}
			if test.name == "grant revoked" {
				return
			}
			holdResponse = f.Request(t, owner, http.MethodGet, f.Base+"/work-items/"+string(held.WorkItemID), nil)
			hubfixture.RequireStatus(t, holdResponse, http.StatusOK)
			var preserved tracker.NativeIssue
			hubfixture.Decode(t, holdResponse, &preserved)
			if preserved.State != held.State || preserved.Body != held.Body || preserved.Revision != held.Revision {
				t.Fatalf("issue hold was changed: %+v", preserved)
			}
			if test.status != http.StatusOK {
				if test.name != "stale approval submission" {
					approval := f.readProjectPolicy(t, owner, f.Project)
					want := current
					if test.tool == "apply_local_project_policy" {
						want = selected
					}
					if !reflect.DeepEqual(approval.Policy, want) {
						t.Fatalf("refused submission changed policy: %+v", approval)
					}
				}
				return
			}
			if test.tool == "approve_project_policy" {
				approval := f.readProjectPolicy(t, owner, f.Project)
				if !reflect.DeepEqual(approval.Policy, selected) {
					t.Fatalf("approval=%+v", approval)
				}
				if persisted := readPolicy(); persisted.ID != selected.ID || persisted.Gates != selected.Gates {
					t.Fatalf("approved policy not served after approval: %+v", persisted)
				}
				read, err := session.handle(t, runner.AgentToolCall{Name: operatortool.LocalProjectConfiguration, Arguments: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				var configuration runnerauth.ProjectConfiguration
				workflowDecodeToolResult(t, read, &configuration)
				if test.name == "first approval" && configuration.EffectivePolicy.ID != "" || test.name != "first approval" && configuration.EffectivePolicy.ID != current.ID {
					t.Fatal("approval claimed adoption")
				}
			}
			if test.tool == "apply_local_project_policy" {
				read, err := session.handle(t, runner.AgentToolCall{Name: operatortool.LocalProjectConfiguration, Arguments: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				var configuration runnerauth.ProjectConfiguration
				workflowDecodeToolResult(t, read, &configuration)
				if !configuration.Pending || configuration.Applied || configuration.EffectivePolicy.ID != current.ID {
					t.Fatalf("application not pending: %+v", configuration)
				}
				view = *post().ProjectConfigurationRequest.Desired
				view.RuntimeRegistered, view.Applied, view.Saved, view.Pending = true, true, true, false
				post()
				read, err = session.handle(t, runner.AgentToolCall{Name: operatortool.LocalProjectConfiguration, Arguments: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				configuration = runnerauth.ProjectConfiguration{}
				workflowDecodeToolResult(t, read, &configuration)
				if configuration.Pending || !configuration.Applied || configuration.EffectivePolicy.ID != selected.ID || configuration.LastOperation == nil || configuration.LastOperation.RequestID != action.RequestID {
					t.Fatalf("adoption receipt=%+v", configuration)
				}
			}
			if test.tool == "update_project_integration" {
				read, err := session.handle(t, runner.AgentToolCall{Name: "get_project_integration", Arguments: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				var integration hubserver.ProjectIntegration
				workflowDecodeToolResult(t, read, &integration)
				if integration.WorkflowMarkdown != args["workflow_markdown"] || !strings.Contains(read.Content, `"name":"Rework","terminal":false,"dispatchable":true`) {
					t.Fatalf("workflow persistence=%s", read.Content)
				}
			}
		})
	}
}
