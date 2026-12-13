package coordinator_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func coordinatorSettingsArguments(t *testing.T, f coordinatorFixture, tool, runnerID string, organizationRunner ...bool) json.RawMessage {
	t.Helper()
	var value any = map[string]any{"input": map[string]any{}}
	switch tool {
	case operatortool.UpdateRunnerCapacity, operatortool.UpdateRunnerRouting:
		config := runnerauth.CapacityConfig{Revision: strings.Repeat("a", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Now()}
		f.writeTenant(t, func(w tenantstore.Writer) error {
			now := f.Now()
			token := "tok_" + runnerID
			machine := "machine_" + runnerID
			enrollment := "enr_" + runnerID
			scope := "projects"
			projects := []tracker.ProjectID{f.Project}
			if len(organizationRunner) > 0 && organizationRunner[0] {
				scope = "organization"
				projects = nil
			}
			expires := now.Add(time.Hour)
			if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.Primary, ID: token, Name: token, Hash: apikey.HashToken(token), Fingerprint: runnerID, Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
				return err
			}
			if scope != "organization" {
				if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Primary, TokenID: token, ProjectID: f.Project}); err != nil {
					return err
				}
			}
			if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: f.Primary, ID: machine, Hostname: runnerID, DisplayName: runnerID, Capacity: 1, Version: "test"}); err != nil {
				return err
			}
			if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: f.Primary, ID: enrollment, TokenHash: apikey.HashToken(enrollment), Scope: scope, Operations: []string{runnerauth.Claim}, ProjectIDs: projects, CreatedAt: now, ExpiresAt: expires, CreatedBy: token}); err != nil {
				return err
			}
			if err := w.RedeemRunnerEnrollment(t.Context(), enrollment, runnerID, tracker.MachineID(machine), now); err != nil {
				return err
			}
			if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: f.Primary, RunnerID: runnerID, MachineID: tracker.MachineID(machine), TokenID: token, EnrollmentID: enrollment, Scope: scope, Operations: []string{runnerauth.Claim}, ProjectIDs: projects, CreatedAt: now, ExpiresAt: expires, DisplayName: runnerID, CapacityLimit: 1, ReportedCapacity: 1, OS: "linux", Architecture: "arm64", LastHeartbeatAt: now}); err != nil {
				return err
			}
			return w.UpdateRunnerCapacityConfig(t.Context(), runnerID, config)
		})
		r := f.readRunner(t, runnerID)
		if tool == operatortool.UpdateRunnerCapacity {
			value = map[string]any{"runner_id": r.Identity.RunnerID, "change": runnerfleet.RunnerCapacityChange{ExpectedRevision: r.Identity.Revision, CapacityRequest: runnerauth.CapacityRequest{ExpectedConfigRevision: config.Revision, Capacity: 6}}}
		} else {
			state := r.Identity.State
			if state == "" {
				state = "active"
			}
			routing := runnerauth.Routing{
				DisplayName:   r.Identity.DisplayName,
				State:         state,
				CapacityLimit: int(r.Identity.CapacityLimit),
				IsolationTier: r.Identity.IsolationTier,
				Scope:         r.Identity.Scope,
				ProjectIDs:    r.Identity.ProjectIDs,
				ProjectRanks:  map[tracker.ProjectID]int{f.Project: 7},
			}
			value = map[string]any{"runner_id": r.Identity.RunnerID, "change": runnerfleet.RunnerRoutingRequest{RoutingChange: runnerauth.RoutingChange{Routing: routing, ExpectedRevision: r.Identity.Revision}}}
		}
	case operatortool.UpdateProjectModelSelection:
		value = map[string]any{"input": map[string]any{"expected_revision": "1", "selection": map[string]any{"stages": map[string]any{"code": map[string]any{"model": "chat-model"}}}}}
	case "bind_native_repository":
		var settingsRevision int64
		if err := f.Repository.ReadTenant(t.Context(), f.Primary, corestore.Serving, func(r tenantstore.Reader) error {
			project, err := r.ProjectRecord(t.Context(), f.Project)
			settingsRevision = project.Settings.Revision
			return err
		}); err != nil {
			t.Fatal(err)
		}
		value = map[string]any{"input": map[string]any{"expected_revision": strconv.FormatInt(settingsRevision, 10), "repository": "example/repo", "source": "runner_checkout"}}
	case "approve_project_policy":
		value = map[string]any{"input": map[string]any{"expected_policy_id": hubfixture.Policy().ID, "policy": hubfixture.Policy()}}
	case "revoke_project_policy":
		value = map[string]any{"input": map[string]any{"expected_policy_id": hubfixture.Policy().ID}}
	case "save_onboarding":
		value = map[string]any{"input": map[string]any{"progress": map[string]any{"revision": "0", "repository": "existing"}}}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCoordinatorSettingsActions(t *testing.T) {
	t.Parallel()
	for _, tool := range coordinator.SettingsNames() {
		roles := []string{"owner", "admin", "member", "runner member", "viewer"}
		if tool == operatortool.UpdateRunnerCapacity {
			roles = append(roles, "organization owner")
		}
		for _, role := range roles {
			t.Run(tool+"/"+role, func(t *testing.T) {
				t.Parallel()
				f, _, conversationID := newCoordinatorReadFixture(t)
				name := role
				if role == "organization owner" {
					name = "owner"
				}
				if role == "runner member" {
					name = "member"
				}
				u := f.User(t, "settings-viewer", name, "settings@example.test", "write", "")
				f.Grant(t, u, f.Project, name != "viewer", role == "runner member")
				args := coordinatorSettingsArguments(t, f, tool, "settings-runner", role == "organization owner")
				tools := f.viewerTools(t, conversationID, u)
				result, err := tools.handle(t, runner.AgentToolCall{Name: tool, Arguments: args})
				want := name == "owner" || name == "admin" || role == "runner member" && isFleetTool(tool) || name == "member" && tool == "save_onboarding"
				if err != nil || result.Success != want {
					t.Fatalf("proposal = %+v, %v; allow=%t", result, err, want)
				}
				if !want {
					if !strings.Contains(result.Content, "access") || !strings.Contains(result.Content, "Settings") {
						t.Fatalf("missing named permission/screen refusal: %s", result.Content)
					}
					return
				}
				action := f.lastProposal(t, u, conversationID)
				if isFleetTool(tool) {
					r := f.readRunner(t, "settings-runner")
					if r.Identity.CapacityLimit != 1 || r.Identity.Revision != 1 || r.Identity.CapacityRequest != nil {
						t.Fatalf("preview changed runner configuration: %+v", r)
					}
				}
				if string(action.Kind) != tool || action.ProjectID != string(f.Project) || action.RequestID == "" || !strings.Contains(result.Content, "proposed") {
					t.Fatalf("incorrect proposal: %+v, %s", action, result.Content)
				}
				{
					action.Status = chat.ActionApproved
					response := f.Request(t, u, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action)
					if tool == "revoke_project_policy" {
						hubfixture.RequireStatus(t, response, http.StatusGone)
						if !strings.Contains(response.Body.String(), `"code":"operation_retired"`) {
							t.Fatalf("revocation did not report retirement: %s", response.Body.String())
						}
						return
					}
					hubfixture.RequireStatus(t, response, http.StatusOK)
					if tool == operatortool.UpdateRunnerCapacity {
						if !strings.Contains(response.Body.String(), `\"desired\":6`) || !strings.Contains(response.Body.String(), "application evidence") {
							t.Fatalf("capacity confirmation omitted read-back: %s", response.Body.String())
						}
						r := f.readRunner(t, "settings-runner")
						if r.Identity.CapacityLimit != 6 || r.Identity.CapacityRequest == nil || r.Identity.CapacityRequest.Capacity != 6 {
							t.Fatalf("capacity intent not applied: %+v", r)
						}
					}
				}
			})
		}
	}
}

func TestCoordinatorSettingsBoundaries(t *testing.T) {
	t.Parallel()
	for _, tool := range coordinator.SettingsNames() {
		for _, scenario := range []string{"foreign project", "unknown field", "revoked grant", "unattached runner", "stale runner"} {
			if !isFleetTool(tool) && (scenario == "unattached runner" || scenario == "stale runner") {
				continue
			}
			t.Run(tool+"/"+scenario, func(t *testing.T) {
				f, owner, conversationID := newCoordinatorReadFixture(t)
				args := coordinatorSettingsArguments(t, f, tool, "settings-runner")
				tools := f.viewerTools(t, conversationID, owner)
				if scenario == "revoked grant" || scenario == "stale runner" {
					result, err := tools.handle(t, runner.AgentToolCall{Name: tool, Arguments: args})
					if err != nil || !result.Success {
						t.Fatalf("preview: %+v, %v", result, err)
					}
					action := f.lastProposal(t, owner, conversationID)
					if scenario == "revoked grant" {
						f.writeTenant(t, func(w tenantstore.Writer) error {
							return w.DeleteAccessProjectGrant(t.Context(), owner.Identity.Subject, f.Project)
						})
					} else {
						f.updateRunnerRouting(t, "settings-runner", func(*runnerstore.Identity) {})
					}
					action.Status = chat.ActionApproved
					response := f.Request(t, owner, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action)
					if response.Code == http.StatusOK {
						t.Fatalf("stale/revoked action succeeded: %s", response.Body.String())
					}
					return
				}
				var fields map[string]json.RawMessage
				if json.Unmarshal(args, &fields) != nil {
					t.Fatal("invalid fixture")
				}
				if scenario == "foreign project" {
					fields["project_id"] = json.RawMessage(`"prj_other"`)
				}
				if scenario == "unknown field" {
					fields["secret_value"] = json.RawMessage(`"never-store-this"`)
				}
				if scenario == "unattached runner" {
					f.writeTenant(t, func(w tenantstore.Writer) error {
						row, err := w.RunnerIdentity(t.Context(), "settings-runner")
						if err != nil {
							return err
						}
						return w.DeleteAccessTokenGrant(t.Context(), row.TokenID, f.Project)
					})
				}
				raw, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				result, err := tools.handle(t, runner.AgentToolCall{Name: tool, Arguments: raw})
				if err != nil || result.Success {
					t.Fatalf("boundary accepted: %+v, %v", result, err)
				}
			})
		}
	}
}

func TestCoordinatorSettingsCapacityBatch(t *testing.T) {
	t.Parallel()
	f, owner, conversationID := newCoordinatorReadFixture(t)
	tools := f.viewerTools(t, conversationID, owner)
	ids := []string{"settings-one", "settings-two", "settings-three"}
	for _, id := range ids {
		args := coordinatorSettingsArguments(t, f, operatortool.UpdateRunnerCapacity, id)
		result, err := tools.handle(t, runner.AgentToolCall{Name: operatortool.UpdateRunnerCapacity, Arguments: args})
		if err != nil || !result.Success {
			t.Fatalf("capacity preview for %s: %+v, %v", id, result, err)
		}
	}
	response := f.Request(t, owner, http.MethodGet, f.Base+"/conversations/"+conversationID+"/messages?limit=100", nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var page struct {
		Messages []struct {
			Data json.RawMessage `json:"data"`
		} `json:"messages"`
	}
	hubfixture.Decode(t, response, &page)
	requests := map[string]bool{}
	confirmed := []string{}
	for _, message := range page.Messages {
		var data struct {
			Proposal struct {
				Action chat.Action `json:"action"`
			} `json:"operator_action"`
		}
		if json.Unmarshal(message.Data, &data) != nil || data.Proposal.Action.ID == "" {
			continue
		}
		action := data.Proposal.Action
		if requests[action.RequestID] || !slices.Contains(ids, action.IssueID) {
			t.Fatalf("batch has duplicate or unrelated action: %+v", action)
		}
		requests[action.RequestID] = true
		action.Status = chat.ActionApproved
		resp := f.Request(t, owner, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		hubfixture.RequireStatus(t, f.Request(t, owner, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action), http.StatusOK)
		r := f.readRunner(t, action.IssueID)
		if r.Identity.CapacityLimit != 6 || r.Identity.Revision != 2 {
			t.Fatalf("runner applied more than once or unchanged: %+v", r)
		}
		confirmed = append(confirmed, action.IssueID)
	}
	slices.Sort(confirmed)
	slices.Sort(ids)
	if !slices.Equal(confirmed, ids) {
		t.Fatalf("confirmed runners = %v, want %v", confirmed, ids)
	}
}
