package coordinator_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestCoordinatorScreenReads(t *testing.T) {
	t.Parallel()
	for _, role := range []struct {
		name, role string
		runner     bool
	}{
		{"owner", "owner", false}, {"admin", "admin", false}, {"member", "member", false}, {"runner member", "member", true}, {"viewer", "viewer", false},
	} {
		t.Run(role.name, func(t *testing.T) {
			t.Parallel()
			f, owner, conversationID := newCoordinatorReadFixture(t)
			user := f.User(t, "screen-viewer", role.role, "viewer@example.test", "read", "")
			f.Grant(t, user, f.Project, false, role.runner)
			f.seedRunner(t, "attached", f.Project, false)
			issueID := f.seedIssue(t, owner, 1)
			f.RefreshBoard(t, f.Primary)
			tools := f.viewerTools(t, conversationID, user)
			catalog := tools.tools()
			if slices.ContainsFunc(catalog, func(tool runner.AgentTool) bool { return tool.Name == "repository_freshness" }) {
				t.Fatal("retired repository_freshness read is offered in the coordinator catalog")
			}
			cases := []struct {
				name, args string
				allowed    bool
				permission string
			}{
				{"get_slack_integration", `{}`, role.role == "owner" || role.role == "admin", "Slack integration settings"},
				{"get_project_budget", `{}`, true, ""},
				{operatortool.GetOrganizationModelSelection, `{}`, true, ""},
				{operatortool.BoardActivity, fmt.Sprintf(`{"reference":%q}`, issueID), true, ""},
				{"get_project_fleet", `{}`, true, ""},
				{"get_project_members", `{}`, true, ""},
				{"get_project_runners", `{}`, role.role == "owner" || role.role == "admin" || role.runner, "runner details"},
				{operatortool.GetRunnerCapacity, `{"runner_id":"attached"}`, role.role == "owner" || role.role == "admin" || role.runner, "runner details"},
				{operatortool.GetRunnerUpdate, `{"runner_id":"attached"}`, role.role == "owner" || role.role == "admin" || role.runner, "runner details"},
				{"get_billing_status", `{}`, role.role == "owner", "billing"},
				{"get_billing_usage", `{}`, role.role == "owner", "billing"},
				{"get_organization_plan", `{}`, role.role == "owner" || role.role == "admin", "plan details"},
				{operatortool.MembershipList, `{}`, role.role == "owner" || role.role == "admin", "member management"},
				{"get_native_project", `{}`, true, ""}, {"get_onboarding", `{}`, true, ""}, {"project_setup", `{}`, true, ""},
				{"get_project_policy", `{}`, true, ""}, {operatortool.GetProjectModelSelection, `{}`, true, ""},
				{"project_secret_metadata", `{}`, true, ""}, {"monthly_usage_costs", `{}`, true, ""},
				{operatortool.WorkList, `{}`, true, ""}, {operatortool.HealthFindings, `{}`, true, ""}, {operatortool.BoardState, `{}`, true, ""},
				{operatortool.TimeSeries, `{"window":"1h","bucket":"5m"}`, true, ""},
				{operatortool.TimeSeries, fmt.Sprintf(`{"from":%q,"to":%q,"bucket":"5m"}`, f.Now().Add(-49*time.Hour).Format(time.RFC3339Nano), f.Now().Add(-48*time.Hour).Format(time.RFC3339Nano)), true, ""},
				{operatortool.AnalyticsDashboard, `{}`, true, ""}, {operatortool.Reports, `{}`, true, ""}, {"get_project_usage", `{"range":"24h"}`, true, ""},
				{"get_project_diagnostics", `{}`, true, ""}, {"get_project_reports", `{}`, true, ""},
			}
			for _, test := range cases {
				t.Run(test.name, func(t *testing.T) {
					if !slices.ContainsFunc(catalog, func(tool runner.AgentTool) bool { return tool.Name == test.name }) {
						t.Fatal("read is absent from coordinator catalog")
					}
					result, err := tools.handle(t, runner.AgentToolCall{Name: test.name, Arguments: json.RawMessage(test.args)})
					if err != nil {
						t.Fatal(err)
					}
					if !test.allowed {
						if result.Success || !strings.Contains(result.Content, "you don't have access to "+test.permission) {
							t.Fatalf("want named refusal, got %#v", result)
						}
						return
					}
					if !result.Success {
						t.Fatalf("allowed screen read failed: %s", result.Content)
					}
					if test.name == operatortool.TimeSeries && strings.Contains(test.args, `"from"`) {
						var report struct {
							Window struct {
								From time.Time `json:"from"`
								To   time.Time `json:"to"`
							} `json:"window"`
						}
						if err := json.Unmarshal([]byte(result.Content), &report); err != nil {
							t.Fatal(err)
						}
						if !report.Window.From.Equal(f.Now().Add(-49*time.Hour)) || !report.Window.To.Equal(f.Now().Add(-48*time.Hour)) {
							t.Fatalf("historical interval was not preserved: %+v", report.Window)
						}
					}
					if strings.Contains(result.Content, "ciphertext") || strings.Contains(result.Content, "token_hash") {
						t.Fatalf("unsafe result: %s", result.Content)
					}
					if coordinator.ProjectReadScoped(test.name) && test.name != operatortool.GetRunnerUpdate && test.name != operatortool.GetRunnerCapacity && test.name != "get_project_budget" && test.name != "get_slack_integration" && test.name != "get_project_runners" && test.name != "get_project_fleet" && test.name != "get_project_diagnostics" && test.name != "get_project_reports" {
						fields := map[string]json.RawMessage{}
						if err := json.Unmarshal([]byte(test.args), &fields); err != nil {
							t.Fatal(err)
						}
						fields["project_id"], err = json.Marshal(f.Project)
						if err != nil {
							t.Fatal(err)
						}
						if test.name == "monthly_usage_costs" {
							fields["scope"] = json.RawMessage(`"project"`)
						}
						direct := hostedMCPCall(t, f.Hosted, user, coordinator.ScreenTarget(test.name), fields)
						var got, want any
						if json.Unmarshal([]byte(result.Content), &got) != nil || json.Unmarshal(direct, &want) != nil {
							t.Fatal("invalid result")
						}
						if test.name == "get_project_policy" {
							gates := want.(map[string]any)["data"].(map[string]any)["policy"].(map[string]any)["gates"].(map[string]any)
							for _, key := range []string{"human_review", "github_pull_request"} {
								if _, present := gates[key]; !present {
									gates[key] = false
								}
							}
						}
						if !reflect.DeepEqual(got, want) && test.name == operatortool.HealthFindings {
							if retry, err := tools.handle(t, runner.AgentToolCall{Name: test.name, Arguments: json.RawMessage(test.args)}); err == nil && retry.Success {
								result = retry
								got = nil
								_ = json.Unmarshal([]byte(result.Content), &got)
							}
						}
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("coordinator diverged from application read: %s vs %s", result.Content, direct)
						}
					}
				})
			}
		})
	}
}

func TestCoordinatorScreenReadBoundaries(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, args string
		revoke     bool
	}{
		{"foreign project", `{"project_id":"prj_other"}`, false}, {"organization scope", `{"scope":"organization"}`, false},
		{"foreign organization", `{"organization_id":"org_foreign"}`, false},
		{"unknown field", `{"secret":true}`, false}, {"revoked project grant", `{}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, owner, conversationID := newCoordinatorReadFixture(t)
			viewer := owner
			if test.revoke {
				viewer = f.User(t, "screen-member", "member", "member@example.test", "read", "")
			}
			tools := f.viewerTools(t, conversationID, viewer)
			revoke := func(fixture coordinatorFixture, user hubfixture.HostedUser) {
				fixture.writeTenant(t, func(w tenantstore.Writer) error {
					return w.DeleteAccessProjectGrant(t.Context(), user.Identity.Subject, fixture.Project)
				})
			}
			if test.revoke {
				if result, err := tools.handle(t, runner.AgentToolCall{Name: "get_native_project", Arguments: json.RawMessage(`{}`)}); err != nil || !result.Success {
					t.Fatalf("granted member read before revocation: %#v, %v", result, err)
				}
				revoke(f, viewer)
			}
			for _, tool := range coordinator.ScreenTools() {
				result, err := tools.handle(t, runner.AgentToolCall{Name: tool.Name, Arguments: json.RawMessage(test.args)})
				if err != nil || result.Success {
					t.Fatalf("%s crossed boundary: %#v, %v", tool.Name, result, err)
				}
			}
			if test.revoke {
				fresh, freshOwner, freshConversationID := newCoordinatorReadFixture(t)
				ownerTools := fresh.viewerTools(t, freshConversationID, freshOwner)
				revoke(fresh, freshOwner)
				if result, err := ownerTools.handle(t, runner.AgentToolCall{Name: "get_native_project", Arguments: json.RawMessage(`{}`)}); err != nil || !result.Success {
					t.Fatalf("owner role access without a grant row: %#v, %v", result, err)
				}
			}
		})
	}
}

func TestCoordinatorWorkListRefusalNamesReason(t *testing.T) {
	t.Parallel()
	f, owner, conversationID := newCoordinatorReadFixture(t)
	tools := f.viewerTools(t, conversationID, owner)
	for _, test := range []struct{ args, reason string }{
		{`{"state":"Triage","include":["summary","work"]}`, "include accepts summary or work, not both"},
		{`{"state":"Triage","offset":20}`, "offset is not supported here; page with the returned next_cursor"},
	} {
		result, err := tools.handle(t, runner.AgentToolCall{Name: operatortool.WorkList, Arguments: json.RawMessage(test.args)})
		if err != nil || result.Success || !strings.Contains(result.Content, test.reason) {
			t.Fatalf("%s: want refusal naming %q, got %#v %v", test.args, test.reason, result, err)
		}
	}
}

func TestCoordinatorReadAudience(t *testing.T) {
	t.Parallel()
	f, owner, conversationID := newCoordinatorReadFixture(t)
	tools := f.viewerTools(t, conversationID, owner)
	result, err := tools.handle(t, runner.AgentToolCall{Name: "get_native_project", Arguments: json.RawMessage(`{}`)})
	if err != nil || !result.Success {
		t.Fatalf("read: %#v %v", result, err)
	}
	for _, test := range []struct {
		name, role, grant string
		providerDowngrade bool
		status            int
	}{
		{"same access", "owner", "write", false, http.StatusOK}, {"lower role", "member", "write", false, http.StatusNotFound},
		{"different grants", "owner", "read", false, http.StatusNotFound},
		{"provider downgrade", "owner", "write", true, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			viewer := f.User(t, test.name, test.role, test.name+"@example.test", test.grant, "")
			if test.providerDowngrade {
				f.Provider.Mu.Lock()
				for id, member := range f.Provider.Members {
					if member.UserID == viewer.Identity.Subject {
						member.Role.Slug = "member"
						f.Provider.Members[id] = member
					}
				}
				f.Provider.Mu.Unlock()
			}
			response := f.Request(t, viewer, http.MethodGet, f.Base+"/conversations/"+conversationID, nil)
			hubfixture.RequireStatus(t, response, test.status)
			response = f.Request(t, viewer, http.MethodGet, f.Base+"/conversations/"+conversationID+"/messages", nil)
			hubfixture.RequireStatus(t, response, test.status)
			response = f.Request(t, viewer, http.MethodGet, f.Base+"/conversations", nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			listed := strings.Contains(response.Body.String(), conversationID)
			if listed != (test.status == http.StatusOK) {
				t.Fatalf("list leaked restricted chat: %s", response.Body.String())
			}
		})
	}
	f.writeTenant(t, func(w tenantstore.Writer) error {
		grant, err := w.AccessProjectGrant(t.Context(), owner.Identity.Subject, f.Project, accessstore.NoRoleCeiling)
		if err != nil {
			return err
		}
		grant.CanWrite = false
		return w.SetAccessProjectGrant(t.Context(), grant)
	})
	response := f.Request(t, owner, http.MethodGet, f.Base+"/conversations/"+conversationID, nil)
	hubfixture.RequireStatus(t, response, http.StatusNotFound)
	result, err = tools.handle(t, runner.AgentToolCall{Name: "get_native_project", Arguments: json.RawMessage(`{}`)})
	if err != nil || result.Success || strings.Contains(result.Content, "context canceled") {
		t.Fatalf("changed owner access read persisted answers: %#v %v", result, err)
	}
}

func TestCoordinatorProjectRunners(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		count        int
		disabled     bool
		organization bool
	}{
		{"three healthy self-hosted runners", 3, false, false}, {"empty project", 0, false, false}, {"attached disabled runner", 1, true, false}, {"organization-scoped runner", 1, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, owner, conversationID := newCoordinatorReadFixture(t)
			f.writeTenant(t, func(w tenantstore.Writer) error {
				original, err := w.ProjectRecord(t.Context(), f.Project)
				if err != nil {
					return err
				}
				rank := int64(0)
				if test.count > 0 {
					rank = 2
				}
				_, err = w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: f.Primary, ID: "prj_other", Name: "foreign-project-sentinel", Profile: original.Core.Profile, SchedulingRank: rank}, States: original.States})
				return err
			})
			ids := []string{"self-hosted-one", "self-hosted-two", "self-hosted-three"}
			for _, id := range append(slices.Clone(ids[:test.count]), "unattached-sentinel") {
				project := f.Project
				if id == "unattached-sentinel" {
					project = "prj_other"
				}
				f.seedRunner(t, id, project, test.organization && id == ids[0])
			}

			if test.count > 0 && !test.organization {
				f.writeTenant(t, func(w tenantstore.Writer) error {
					return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Primary, TokenID: "tok_" + ids[0], ProjectID: "prj_other"})
				})
			}

			if test.count > 0 {
				problems := []runnerauth.Problem{
					{Code: "keep_awake_failed", Message: "shared-host-problem"},
					{ProjectID: string(f.Project), Code: "backend_missing", Message: "current-project-problem"},
					{ProjectID: "prj_other", Code: "settings_invalid", Message: "foreign-problem-sentinel", ErrorOutput: "foreign-error-sentinel", FixCommand: "foreign-command-sentinel"},
				}
				for i := range problems {
					problems[i].FixHint = runnerauth.NewProblem(problems[i].Code).FixHint
					problems[i].ReportedAt = f.Now()
					problems[i].FirstSeen = f.Now()
				}
				f.writeTenant(t, func(w tenantstore.Writer) error { return w.ReplaceRunnerProblems(t.Context(), ids[0], problems) })
			}

			if test.disabled {
				f.updateRunnerRouting(t, ids[0], func(row *runnerstore.Identity) { row.State = "disabled" })
			}
			foreignMember := f.User(t, "foreign-member", "member", "foreign@example.test", "", "")
			f.writeTenant(t, func(w tenantstore.Writer) error {
				return w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: f.Primary, UserID: foreignMember.Identity.Subject, ProjectID: "prj_other"})
			})
			tools := f.viewerTools(t, conversationID, owner)
			for _, read := range []string{"get_project_runners", "get_project_fleet"} {
				result, err := tools.handle(t, runner.AgentToolCall{Name: read, Arguments: json.RawMessage(`{}`)})
				if err != nil || !result.Success {
					t.Fatalf("runners: %#v %v", result, err)
				}
				var view struct {
					Runners []struct {
						ID                    string                   `json:"id"`
						Connected             bool                     `json:"connected"`
						Heartbeat             time.Time                `json:"last_heartbeat_at"`
						Capacity              int                      `json:"reported_capacity"`
						Used                  int                      `json:"host_used"`
						Sprite                any                      `json:"sprite"`
						CapacityConfiguration *runnerauth.CapacityView `json:"capacity_configuration"`
						Routing               struct {
							Projects []string       `json:"project_ids"`
							Ranks    map[string]int `json:"project_ranks"`
						} `json:"routing"`
					} `json:"runners"`
					Options []string `json:"runner_options"`
				}
				if err := json.Unmarshal([]byte(result.Content), &view); err != nil {
					t.Fatal(err)
				}
				if len(view.Runners) != test.count {
					t.Fatalf("attached runners: %s", result.Content)
				}
				if !slices.Contains(view.Options, "self-hosted") || !slices.Contains(view.Options, "Sprites") {
					t.Fatalf("missing runner options: %s", result.Content)
				}
				for _, r := range view.Runners {
					if r.CapacityConfiguration == nil {
						t.Fatalf("missing capacity configuration: %s", result.Content)
					}
					if _, ok := r.CapacityConfiguration.Projects[f.Project]; !ok {
						t.Fatalf("missing current project capacity: %s", result.Content)
					}
					if r.Connected == test.disabled || !r.Heartbeat.Equal(f.Now()) || r.Capacity != 1 || r.Used != 0 || r.Sprite != nil {
						t.Fatalf("incorrect runner health/capacity: %s", result.Content)
					}
					if test.organization && len(r.Routing.Projects) != 0 || !test.organization && (len(r.Routing.Projects) != 1 || r.Routing.Projects[0] != string(f.Project)) {
						t.Fatalf("foreign routing: %s", result.Content)
					}
				}
				for _, sentinel := range []string{"prj_other", "unattached-sentinel", "foreign-org", "tok_", "foreign-problem-sentinel", "foreign-error-sentinel", "foreign-command-sentinel"} {
					if strings.Contains(result.Content, sentinel) {
						t.Fatalf("foreign or credential data: %s", result.Content)
					}
				}
				if test.count > 0 && (!strings.Contains(result.Content, "shared-host-problem") || !strings.Contains(result.Content, "current-project-problem")) {
					t.Fatalf("missing visible runner problems: %s", result.Content)
				}
			}
			for _, name := range []string{"get_onboarding", "get_project_members", operatortool.MembershipList} {
				result, err := tools.handle(t, runner.AgentToolCall{Name: name, Arguments: json.RawMessage(`{}`)})
				if err != nil || !result.Success || strings.Contains(result.Content, "prj_other") {
					t.Fatalf("%s exposed an ungranted project: %#v %v", name, result, err)
				}
			}
			for _, tool := range []string{operatortool.GetRunnerUpdate, operatortool.GetRunnerCapacity} {
				if test.organization {
					raw, err := json.Marshal(map[string]string{"runner_id": ids[0]})
					if err != nil {
						t.Fatal(err)
					}
					result, err := tools.handle(t, runner.AgentToolCall{Name: tool, Arguments: raw})
					if err != nil || !result.Success {
						t.Fatalf("organization runner read: %#v %v", result, err)
					}
				}
				for _, id := range []string{"unattached-sentinel", "foreign-org-runner-sentinel"} {
					raw, err := json.Marshal(map[string]string{"runner_id": id})
					if err != nil {
						t.Fatal(err)
					}
					result, err := tools.handle(t, runner.AgentToolCall{Name: tool, Arguments: raw})
					if err != nil || result.Success {
						t.Fatalf("foreign runner read: %#v %v", result, err)
					}
				}
			}
		})
	}
}
