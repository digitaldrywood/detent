package projects_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

var (
	workspaceTestCapabilities = workspacesession.Capabilities{Files: true, Diff: true}
	execCapabilities          = workspacesession.Capabilities{Files: true, Diff: true, Exec: true}
)

type projectActionList struct {
	Items []workspacesession.Action `json:"items"`
}

type projectActionRunReceipt struct {
	RunID string `json:"run_id"`
}

type projectActionRunList struct {
	Items []workspacesession.Run `json:"items"`
}

type workspaceWorkerIdentity = workspacehub.WorkerIdentity

type workspaceBindRequest struct {
	workspaceWorkerIdentity
	Capabilities workspacesession.Capabilities `json:"capabilities"`
	Isolation    string                        `json:"isolation"`
}

type workspaceBindResponse struct {
	Workspace workspacesession.Session  `json:"workspace"`
	Actions   []workspacesession.Action `json:"actions"`
}

type workspaceActionRunReport struct {
	WorkspaceIdentity workspaceWorkerIdentity `json:"workspace_identity"`
	ActionID          string                  `json:"action_id"`
	RunID             string                  `json:"run_id,omitempty"`
	Status            string                  `json:"status"`
	ExitCode          *int                    `json:"exit_code,omitempty"`
	Reason            string                  `json:"reason,omitempty"`
	StartedAt         *time.Time              `json:"started_at,omitempty"`
	FinishedAt        *time.Time              `json:"finished_at,omitempty"`
	Output            string                  `json:"output,omitempty"`
}

type actionFixture struct {
	hubfixture.Native
	ownerID string
	policy  string
	issue   tracker.NativeIssue
	runner  hubfixture.Runner
}

func newActionAuthoringFixture(t *testing.T) actionFixture {
	t.Helper()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	credential, err := f.Credential(t, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	return actionFixture{Native: f, ownerID: credential.ID}
}

func newActionFixture(t *testing.T) actionFixture {
	t.Helper()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{Workspace: &hubserver.WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50}})
	credential, err := f.Credential(t, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
	issue := f.Create(t, "workspace-subject")
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Redemption.Capacity = 8
	runner.Enroll(t)
	report := map[string]any{
		"id":                     runner.Binding.MachineID,
		"hostname":               "customer-host",
		"display_name":           "Runner",
		"backend_isolation":      runner.Redemption.BackendIsolation,
		"capacity":               8,
		"version":                "test",
		"workspace_capabilities": workspaceTestCapabilities,
		"workspace_isolation":    workspacesession.IsolationContainer,
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", runner.Redemption.Credential, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.Hub.Now()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(runner.Binding.MachineID)+"/heartbeat", runner.Redemption.Credential, report), http.StatusOK)
	return actionFixture{Native: f, ownerID: credential.ID, policy: descriptor.ID, issue: issue, runner: runner}
}

func (f actionFixture) workspaceIdentity(lease tracker.NativeLease) workspaceWorkerIdentity {
	return workspaceWorkerIdentity{
		LeaseID:      lease.ID,
		FencingToken: lease.FencingToken,
	}
}

func (f actionFixture) requested(t *testing.T) (workspacesession.Session, tracker.NativeLease) {
	t.Helper()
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
	claimResp := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential, tracker.NativeClaim{
		PolicyID:      f.policy,
		WorkItemID:    tracker.NativeWorkItemID(item),
		MachineID:     f.runner.Binding.MachineID,
		SessionID:     hubapi.NewID("session"),
		TTLSeconds:    600,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability},
	})
	hubfixture.RequireStatus(t, claimResp, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, claimResp, &lease)
	return session, lease
}

func (f actionFixture) workerPost(t *testing.T, workspaceID, suffix string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/workspaces/"+workspaceID+"/worker/"+suffix, f.runner.Redemption.Credential, body)
}

func (f actionFixture) execWorkspace(t *testing.T) string {
	t.Helper()
	session, lease := f.requested(t)
	hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
		Isolation: workspacesession.IsolationContainer}), http.StatusOK)
	return session.ID
}

func (f actionFixture) postAction(t *testing.T, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("actkey")}
	maps.Copy(filled, body)
	return f.Hub.Request(t, http.MethodPost, f.Base+"/actions", token, filled)
}

func (f actionFixture) authored(t *testing.T, body map[string]any) workspacesession.Action {
	t.Helper()
	response := f.postAction(t, f.Token, body)
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var action workspacesession.Action
	hubfixture.Decode(t, response, &action)
	return action
}

func (f actionFixture) patchAction(t *testing.T, id string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("actkey")}
	maps.Copy(filled, body)
	return f.Hub.Request(t, http.MethodPatch, f.Base+"/actions/"+id, f.Token, filled)
}

func (f actionFixture) actions(t *testing.T) projectActionList {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/actions", f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var listing projectActionList
	hubfixture.Decode(t, response, &listing)
	return listing
}

func (f actionFixture) postRun(t *testing.T, actionID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("runkey")}
	maps.Copy(filled, body)
	return f.Hub.Request(t, http.MethodPost, f.Base+"/actions/"+actionID+"/runs", f.Token, filled)
}

func (f actionFixture) queueRun(t *testing.T, actionID, workspaceID string) string {
	t.Helper()
	response := f.postRun(t, actionID, map[string]any{"workspace_id": workspaceID})
	hubfixture.RequireStatus(t, response, http.StatusAccepted)
	var receipt projectActionRunReceipt
	hubfixture.Decode(t, response, &receipt)
	return receipt.RunID
}

func (f actionFixture) readRun(t *testing.T, actionID, runID string) workspacesession.Run {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+actionID+"/runs/"+runID, f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var run workspacesession.Run
	hubfixture.Decode(t, response, &run)
	return run
}

func (f actionFixture) runListing(t *testing.T, actionID, query string) projectActionRunList {
	t.Helper()
	response := f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+actionID+"/runs"+query, f.Token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var listing projectActionRunList
	hubfixture.Decode(t, response, &listing)
	return listing
}

func (f actionFixture) at() time.Time { return f.Hub.Now().UTC().Truncate(time.Microsecond) }

func TestProjectActionCreateNormalizesAndRecordsProvenance(t *testing.T) {
	t.Parallel()
	f := newActionAuthoringFixture(t)

	action := f.authored(t, map[string]any{
		"name": "  Run tests  ", "command": "  go test ./...  ", "keybinding": " MOD+Shift+T ",
		"icon": " TEST ", "preview_url": " https://preview.example.test/app ",
		"open_preview": true, "run_on_worktree_creation": true,
	})
	if action.Name != "Run tests" || action.Command != "go test ./..." {
		t.Fatalf("action = %#v, want the trimmed name and command", action)
	}
	if action.Keybinding != "mod+shift+t" || action.Icon != "test" {
		t.Fatalf("action = %#v, want the folded chord and icon", action)
	}
	if action.PreviewURL != "https://preview.example.test/app" || !action.OpenPreview || !action.RunOnWorktreeCreation {
		t.Fatalf("action = %#v, want the preview fields carried", action)
	}
	if action.Revision != 1 || action.CreatedBy != f.ownerID || action.CreatedAt.IsZero() {
		t.Fatalf("action provenance = %#v", action)
	}
	if !strings.HasPrefix(action.ID, "action_") {
		t.Fatalf("action id = %q, want a typed identifier", action.ID)
	}

	t.Run("an omitted icon defaults to the glyph the dialog opens with", func(t *testing.T) {
		plain := f.authored(t, map[string]any{"name": "Build", "command": "make build"})
		if plain.Icon != "play" || plain.Keybinding != "" || plain.PreviewURL != "" {
			t.Fatalf("action = %#v, want the defaults", plain)
		}
	})

	t.Run("the listing is authoring order", func(t *testing.T) {
		local := newActionAuthoringFixture(t)
		first := local.authored(t, map[string]any{"name": "Install", "command": "npm install"})
		second := local.authored(t, map[string]any{"name": "Build", "command": "npm run build"})
		listing := local.actions(t)
		if len(listing.Items) != 2 || listing.Items[0].ID != first.ID || listing.Items[1].ID != second.ID {
			t.Fatalf("listing = %#v, want %s then %s", listing.Items, first.ID, second.ID)
		}
	})
}

func TestProjectActionCreateRefusesPastTheProjectCap(t *testing.T) {
	t.Parallel()
	f := newActionAuthoringFixture(t)
	for range workspacesession.MaxActionsPerProject {
		f.authored(t, map[string]any{"name": "Action", "command": "make target"})
	}
	hubfixture.RequireCode(t, f.postAction(t, f.Token, map[string]any{"name": "One more", "command": "make more"}),
		http.StatusUnprocessableEntity, "invalid_request")
	if listing := f.actions(t); len(listing.Items) != workspacesession.MaxActionsPerProject {
		t.Fatalf("listing held %d actions, want %d", len(listing.Items), workspacesession.MaxActionsPerProject)
	}
}

func TestProjectActionDeleteCascadesItsRuns(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./..."})
	workspace := f.execWorkspace(t)
	run := f.queueRun(t, action.ID, workspace)

	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/actions/"+action.ID, f.Token, nil), http.StatusNoContent)
	if listing := f.actions(t); len(listing.Items) != 0 {
		t.Fatalf("listing = %#v, want the action gone", listing.Items)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+action.ID+"/runs/"+run, f.Token, nil), http.StatusNotFound)
	var rows int
	if err := f.Hub.Admin.QueryRowContext(t.Context(),
		"SELECT count(*) FROM project_action_runs WHERE organization_id=$1 AND project_id=$2 AND id=$3", f.Project.OrganizationID, f.Project.ID, run).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the action's runs survived it: %d rows", rows)
	}

	t.Run("deleting an action that is not there is not found", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/actions/"+action.ID, f.Token, nil), http.StatusNotFound)
	})
}

func TestProjectActionRunQueuesARow(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./..."})
	workspace := f.execWorkspace(t)

	response := f.postRun(t, action.ID, map[string]any{"workspace_id": workspace})
	hubfixture.RequireStatus(t, response, http.StatusAccepted)
	var receipt projectActionRunReceipt
	hubfixture.Decode(t, response, &receipt)
	if !strings.HasPrefix(receipt.RunID, "actionrun_") {
		t.Fatalf("run id = %q, want a typed identifier", receipt.RunID)
	}

	run := f.readRun(t, action.ID, receipt.RunID)
	if run.Status != workspacesession.RunQueued || run.Revision != 1 {
		t.Fatalf("run = %#v, want queued at revision 1", run)
	}
	if run.Command != "go test ./..." || run.WorkspaceID != workspace || run.ActionID != action.ID {
		t.Fatalf("run = %#v", run)
	}
	if run.ExitCode != nil || run.StartedAt != nil || run.FinishedAt != nil || run.OutputArtifact != "" {
		t.Fatalf("run = %#v, want nothing recorded yet", run)
	}
	if run.CreatedBy != f.ownerID {
		t.Fatalf("created_by = %q, want the actor %q", run.CreatedBy, f.ownerID)
	}

	t.Run("editing the action afterwards does not rewrite the queued run", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.patchAction(t, action.ID, map[string]any{
			"expected_revision": 1, "command": "go test -race ./..."}), http.StatusOK)
		if again := f.readRun(t, action.ID, receipt.RunID); again.Command != "go test ./..." {
			t.Fatalf("command = %q, want the command as it was when the run was queued", again.Command)
		}
	})
}

func TestProjectActionRunRefusals(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./..."})

	t.Run("an action this project does not hold is not found", func(t *testing.T) {
		workspace := f.execWorkspace(t)
		hubfixture.RequireCode(t, f.postRun(t, hubapi.NewID("action"), map[string]any{"workspace_id": workspace}),
			http.StatusNotFound, "not_found")
	})

	t.Run("a workspace of another project is not found", func(t *testing.T) {
		other := newActionFixture(t)
		hubfixture.RequireCode(t, f.postRun(t, action.ID, map[string]any{"workspace_id": other.execWorkspace(t)}),
			http.StatusNotFound, "not_found")
	})

	t.Run("a workspace no runner has bound is stale rather than queued", func(t *testing.T) {
		session, _ := f.requested(t)
		hubfixture.RequireCode(t, f.postRun(t, action.ID, map[string]any{"workspace_id": session.ID}),
			http.StatusConflict, "stale_execution")
	})

	t.Run("a read-only workspace refuses a run", func(t *testing.T) {
		workspace := f.execWorkspace(t)
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
			owner := writer.(postgres.WorkspaceWriter)
			row, err := owner.WorkspaceSession(t.Context(), f.Project.ID, workspace)
			if err != nil {
				return err
			}
			arg := postgres.WorkspaceUpdate{
				OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID,
				ExpectedRevision: row.Revision, ExpectedRunnerID: row.RunnerID, ExpectedLeaseID: row.LeaseID, ExpectedFencingToken: row.FencingToken,
				State: row.State, Reason: row.Reason, RunnerID: row.RunnerID, MachineID: row.MachineID, LeaseID: row.LeaseID, FencingToken: row.FencingToken,
				HeadSHA: row.HeadSHA, Capabilities: row.Capabilities, Isolation: row.Isolation, Worktree: row.Worktree,
				MachineHostname: row.MachineHostname, WorktreePath: row.WorktreePath, ReadOnly: true,
				OpenedAt: row.OpenedAt, LastActivityAt: row.LastActivityAt, LastHeartbeatAt: row.LastHeartbeatAt, RebindDeadline: row.RebindDeadline, UpdatedAt: f.at(),
			}
			_, err = owner.UpdateWorkspaceSession(t.Context(), arg)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireCode(t, f.postRun(t, action.ID, map[string]any{"workspace_id": workspace}),
			http.StatusConflict, "read_only")
	})

	t.Run("a workspace whose runner does not serve exec refuses a run", func(t *testing.T) {
		session, lease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: workspaceTestCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		hubfixture.RequireCode(t, f.postRun(t, action.ID, map[string]any{"workspace_id": session.ID}),
			http.StatusConflict, "capability_missing")
	})

	t.Run("a body naming no workspace is not found", func(t *testing.T) {
		hubfixture.RequireCode(t, f.postRun(t, action.ID, map[string]any{}), http.StatusNotFound, "not_found")
	})
}

func TestProjectActionRunOutputEndpoint(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./..."})
	workspace := f.execWorkspace(t)
	run := f.queueRun(t, action.ID, workspace)
	path := f.Base + "/actions/" + action.ID + "/runs/" + run + "/output"

	t.Run("a run with no output answers an empty body rather than not found", func(t *testing.T) {
		response := f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		if body := response.Body.String(); body != "" {
			t.Fatalf("body = %q, want empty", body)
		}
	})

	t.Run("the stored bytes come back as text and the receipt names this path", func(t *testing.T) {
		var workspaceRow postgres.WorkspaceSession
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			workspaceRow, err = reader.(postgres.WorkspaceReader).WorkspaceSession(t.Context(), f.Project.ID, workspace)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, f.workerPost(t, workspace, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: workspaceWorkerIdentity{LeaseID: tracker.LeaseID(workspaceRow.LeaseID), FencingToken: tracker.FencingToken(workspaceRow.FencingToken)},
			ActionID:          action.ID, RunID: run, Status: workspacesession.RunRunning, Output: "ok\nPASS\n",
		}), http.StatusOK)
		response := f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		if got := response.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
			t.Fatalf("content type = %q, want text/plain; charset=utf-8", got)
		}
		if body := response.Body.String(); body != "ok\nPASS\n" {
			t.Fatalf("body = %q", body)
		}
		if artifact := f.readRun(t, action.ID, run).OutputArtifact; artifact != path {
			t.Fatalf("output_artifact = %q, want %q", artifact, path)
		}
	})

	t.Run("a run of another action is not found on this action's path", func(t *testing.T) {
		other := f.authored(t, map[string]any{"name": "Build", "command": "make build"})
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+other.ID+"/runs/"+run, f.Token, nil), http.StatusNotFound)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+other.ID+"/runs/"+run+"/output", f.Token, nil), http.StatusNotFound)
	})
}

func TestProjectActionRunListing(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./..."})
	other := f.authored(t, map[string]any{"name": "Build", "command": "make build"})
	workspace := f.execWorkspace(t)

	runs := make([]string, 0, 3)
	for range 3 {
		runs = append(runs, f.queueRun(t, action.ID, workspace))
	}
	otherRun := f.queueRun(t, other.ID, workspace)

	t.Run("the listing is newest first and scoped to its action", func(t *testing.T) {
		listing := f.runListing(t, action.ID, "")
		if len(listing.Items) != 3 {
			t.Fatalf("listing = %#v, want this action's three runs", listing.Items)
		}
		for index, item := range listing.Items {
			if item.ID != runs[len(runs)-1-index] {
				t.Fatalf("listing[%d] = %q, want %q", index, item.ID, runs[len(runs)-1-index])
			}
			if item.ActionID != action.ID {
				t.Fatalf("listing[%d] belongs to %q", index, item.ActionID)
			}
		}
		if single := f.runListing(t, other.ID, ""); len(single.Items) != 1 || single.Items[0].ID != otherRun {
			t.Fatalf("the other action's listing = %#v, want only %s", single.Items, otherRun)
		}
	})

	t.Run("limit bounds the page", func(t *testing.T) {
		listing := f.runListing(t, action.ID, "?limit=1")
		if len(listing.Items) != 1 || listing.Items[0].ID != runs[2] {
			t.Fatalf("listing = %#v, want the newest run only", listing.Items)
		}
	})

	t.Run("an invalid limit is refused", func(t *testing.T) {
		hubfixture.RequireCode(t, f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+action.ID+"/runs?limit=0", f.Token, nil),
			http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("an action this project does not hold has no listing", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, f.Base+"/actions/"+hubapi.NewID("action")+"/runs", f.Token, nil), http.StatusNotFound)
	})
}

func TestWorkspaceWorkerBindCarriesRunOnCreationActions(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	install := f.authored(t, map[string]any{"name": "Install", "command": "npm install",
		"run_on_worktree_creation": true})
	f.authored(t, map[string]any{"name": "Lint", "command": "npm run lint"})
	build := f.authored(t, map[string]any{"name": "Build", "command": "npm run build",
		"run_on_worktree_creation": true})

	tests := []struct {
		name         string
		capabilities workspacesession.Capabilities
		want         []string
	}{
		{name: "a runner serving exec gets the set in authoring order", capabilities: execCapabilities,
			want: []string{install.ID, build.ID}},
		{name: "a runner without exec gets none", capabilities: workspaceTestCapabilities, want: []string{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, lease := f.requested(t)
			response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
				workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: test.capabilities,
				Isolation: workspacesession.IsolationContainer})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var bind workspaceBindResponse
			hubfixture.Decode(t, response, &bind)
			got := []string{}
			for _, action := range bind.Actions {
				got = append(got, action.ID)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("bind actions = %v, want %v", got, test.want)
			}
		})
	}
}

func TestWorkspaceWorkerActionRunReport(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Install", "command": "npm install",
		"run_on_worktree_creation": true})

	t.Run("a report with no run id is refused for an ordinary action", func(t *testing.T) {
		manual := f.authored(t, map[string]any{"name": "Deploy", "command": "make deploy"})
		session, lease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		response := f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: manual.ID,
			Status: workspacesession.RunRunning})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("a report with no run id creates the run and leaves created_by empty", func(t *testing.T) {
		session, lease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		started := f.at()
		response := f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID,
			Status: workspacesession.RunRunning, StartedAt: &started})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var run workspacesession.Run
		hubfixture.Decode(t, response, &run)
		if run.Status != workspacesession.RunRunning || run.Command != "npm install" || run.WorkspaceID != session.ID {
			t.Fatalf("run = %#v", run)
		}
		if run.CreatedBy != "" {
			t.Fatalf("created_by = %q, want empty for a run the runner started", run.CreatedBy)
		}
		var row postgres.ActionRun
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			row, err = reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, ID: run.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(row.ClaimedBy, "runner:") {
			t.Fatalf("claimed_by = %q, want the runner that started it", row.ClaimedBy)
		}

		t.Run("a second report moves the same run and records its output", func(t *testing.T) {
			exit := 0
			finished := f.at()
			updated := f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
				WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID, RunID: run.ID,
				Status: workspacesession.RunSucceeded, ExitCode: &exit, FinishedAt: &finished,
				Output: "added 42 packages\n"})
			hubfixture.RequireStatus(t, updated, http.StatusOK)
			var moved workspacesession.Run
			hubfixture.Decode(t, updated, &moved)
			if moved.ID != run.ID || moved.Status != workspacesession.RunSucceeded || moved.Revision != 2 {
				t.Fatalf("moved = %#v", moved)
			}
			if moved.ExitCode == nil || *moved.ExitCode != 0 || moved.OutputBytes != int64(len("added 42 packages\n")) {
				t.Fatalf("moved = %#v", moved)
			}
			if moved.OutputArtifact == "" {
				t.Fatalf("moved = %#v, want the output receipt once there is output", moved)
			}
			body := f.Hub.Request(t, http.MethodGet, moved.OutputArtifact, f.Token, nil)
			hubfixture.RequireStatus(t, body, http.StatusOK)
			if body.Body.String() != "added 42 packages\n" {
				t.Fatalf("output = %q", body.Body.String())
			}
		})

		t.Run("a move off a terminal status is refused", func(t *testing.T) {
			hubfixture.RequireCode(t, f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
				WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID, RunID: run.ID,
				Status: workspacesession.RunRunning}), http.StatusConflict, "stale_execution")
		})

		t.Run("a stale tuple is refused before the run is read", func(t *testing.T) {
			stale := f.workspaceIdentity(lease)
			stale.FencingToken++
			hubfixture.RequireCode(t, f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
				WorkspaceIdentity: stale, ActionID: action.ID,
				Status: workspacesession.RunRunning}), http.StatusConflict, "stale_execution")
		})

		t.Run("an escape-dense output that fills the cap is not refused by the transport", func(t *testing.T) {
			report := f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
				WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID,
				Status: workspacesession.RunSucceeded,
				Output: strings.Repeat("\x1b", workspacesession.MaxExecOutputBytes)})
			hubfixture.RequireStatus(t, report, http.StatusOK)
			var dense workspacesession.Run
			hubfixture.Decode(t, report, &dense)
			if dense.OutputBytes != workspacesession.MaxExecOutputBytes || dense.Truncated {
				t.Fatalf("dense = %#v, want the whole cap stored untruncated", dense)
			}
		})

		t.Run("output past the cap is stored truncated", func(t *testing.T) {
			report := f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
				WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID,
				Status: workspacesession.RunFailed,
				Output: strings.Repeat("x", workspacesession.MaxExecOutputBytes+256)})
			hubfixture.RequireStatus(t, report, http.StatusOK)
			var capped workspacesession.Run
			hubfixture.Decode(t, report, &capped)
			if capped.OutputBytes != workspacesession.MaxExecOutputBytes || !capped.Truncated {
				t.Fatalf("capped = %#v, want exactly %d bytes and truncated",
					capped, workspacesession.MaxExecOutputBytes)
			}
		})
	})

	t.Run("a report naming an action of another project is not found", func(t *testing.T) {
		session, lease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		hubfixture.RequireCode(t, f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: hubapi.NewID("action"),
			Status: workspacesession.RunRunning}), http.StatusNotFound, "not_found")
	})

	t.Run("a run of another workspace is not found on this workspace's path", func(t *testing.T) {
		first, firstLease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, first.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(firstLease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		run := f.queueRun(t, action.ID, first.ID)
		second, secondLease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, second.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(secondLease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		hubfixture.RequireCode(t, f.workerPost(t, second.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(secondLease), ActionID: action.ID, RunID: run,
			Status: workspacesession.RunRunning}), http.StatusNotFound, "not_found")
		if unchanged := f.readRun(t, action.ID, run); unchanged.Status != workspacesession.RunQueued {
			t.Fatalf("run = %#v, want it untouched", unchanged)
		}
	})

	t.Run("an unknown status or reason is refused", func(t *testing.T) {
		session, lease := f.requested(t)
		hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer}), http.StatusOK)
		hubfixture.RequireCode(t, f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID, Status: "started"}),
			http.StatusUnprocessableEntity, "invalid_request")
		hubfixture.RequireCode(t, f.workerPost(t, session.ID, "action-runs", workspaceActionRunReport{
			WorkspaceIdentity: f.workspaceIdentity(lease), ActionID: action.ID,
			Status: workspacesession.RunFailed, Reason: "bored"}),
			http.StatusUnprocessableEntity, "invalid_request")
	})
}

func TestWorkspaceBindCarriesRunOnCreationActions(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	install := f.authored(t, map[string]any{"name": "Install", "command": "npm install",
		"run_on_worktree_creation": true})
	build := f.authored(t, map[string]any{"name": "Build", "command": "npm run build",
		"run_on_worktree_creation": true})
	f.authored(t, map[string]any{"name": "Run tests", "command": "npm test"})

	session, lease := f.requested(t)
	response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: f.workspaceIdentity(lease), Capabilities: execCapabilities,
		Isolation: workspacesession.IsolationContainer})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var bind workspaceBindResponse
	hubfixture.Decode(t, response, &bind)
	if len(bind.Actions) != 2 {
		t.Fatalf("actions = %#v, want only the run-on-creation set", bind.Actions)
	}
	if bind.Actions[0].ID != install.ID || bind.Actions[1].ID != build.ID {
		t.Fatalf("actions = %#v, want %s then %s", bind.Actions, install.ID, build.ID)
	}
	if bind.Actions[0].Command != "npm install" || bind.Actions[1].Command != "npm run build" {
		t.Fatalf("actions = %#v, want the commands carried", bind.Actions)
	}

	t.Run("a project with no run-on-creation action carries none", func(t *testing.T) {
		local := newActionFixture(t)
		local.authored(t, map[string]any{"name": "Run tests", "command": "npm test"})
		session, lease := local.requested(t)
		answer := local.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: local.workspaceIdentity(lease), Capabilities: execCapabilities,
			Isolation: workspacesession.IsolationContainer})
		hubfixture.RequireStatus(t, answer, http.StatusOK)
		var empty workspaceBindResponse
		hubfixture.Decode(t, answer, &empty)
		if len(empty.Actions) != 0 {
			t.Fatalf("actions = %#v, want none", empty.Actions)
		}
	})
}
