package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimapi"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

// Workspace sessions end to end: the request and its
// limits, the dispatch item the hub creates for it, the worker tuple that
// fences it, and the deadlines that make a workspace nobody is using stop
// costing a runner slot.

// workspaceTestCapabilities is what a runner in these tests reports it can
// serve. It deliberately excludes the terminal: the terminal contract leaves that off
// until an owner turns it on, so the default fixture is the default product.
var workspaceTestCapabilities = workspacesession.Capabilities{Files: true, Diff: true}

// workspaceFixture is a token-authenticated hub with workspace sessions
// enabled, one ordinary issue to open them on, and a second operator in the
// same project. The second actor exists because the per-person and the
// per-organization cap differ only in who asked, and a test that cannot ask
// as somebody else cannot tell them apart.
type workspaceFixture struct {
	hubfixture.Native
	ownerID string
	other   string
	otherID string
	policy  string
	issue   tracker.NativeIssue
}

func newWorkspaceFixture(t *testing.T, cfg *hubserver.WorkspaceConfig, clocks ...func() time.Time) workspaceFixture {
	t.Helper()
	if cfg == nil {
		cfg = &hubserver.WorkspaceConfig{Enabled: true}
	}
	config := hubserver.Config{Workspace: cfg}
	if len(clocks) != 0 {
		config.Clock = clocks[0]
	}
	return workspaceFixtureOn(t, hubfixture.NewDefaultNative(t, config))
}

func workspaceFixtureOn(t *testing.T, f hubfixture.Native) workspaceFixture {
	t.Helper()
	credential, err := f.Hub.Credential(t, f.Project.OrganizationID, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	ownerID := credential.ID
	token := hubapi.TokenResponse{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}
	now := f.Hub.Now().UTC().Truncate(time.Microsecond)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.Project.OrganizationID, ID: token.ID, Name: "operator-workspace-other", Hash: apikey.HashToken(token.Token), Scope: "operator", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Project.OrganizationID, TokenID: token.ID, ProjectID: f.Project.ID})
	}); err != nil {
		t.Fatal(err)
	}
	descriptor := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
	return workspaceFixture{Native: f, ownerID: ownerID, other: token.Token, otherID: token.ID,
		policy: descriptor.ID, issue: f.Create(t, "workspace-subject")}
}

// post sends one POST /workspaces. Every call gets its own idempotency key
// unless the test names one: the key is scoped to the actor and the route, so
// a shared one would replay the first workspace instead of opening a second.
func (f workspaceFixture) post(t *testing.T, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("wsk")}
	maps.Copy(filled, body)
	return f.Hub.Request(t, http.MethodPost, f.Base+"/workspaces", token, filled)
}

func (f workspaceFixture) opened(t *testing.T, token string, body map[string]any) workspacesession.Session {
	t.Helper()
	response := f.post(t, token, body)
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var session workspacesession.Session
	hubfixture.Decode(t, response, &session)
	return session
}

func (f workspaceFixture) get(t *testing.T, token, id string) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodGet, f.Base+"/workspaces/"+id, token, nil)
}

// item resolves the dispatch issue a workspace was given, which is the handle
// the runner is actually offered.
func (f workspaceFixture) item(t *testing.T, workspaceID string) string {
	t.Helper()
	var item string
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.(postgres.WorkspaceReader).WorkspaceDispatchItem(t.Context(), f.Project.ID, workspaceID)
		item = string(row.WorkItemID)
		return err
	}); err != nil {
		t.Fatalf("read workspace item for %s: %v", workspaceID, err)
	}
	return item
}

func (f workspaceFixture) itemClosed(t *testing.T, workspaceID string) bool {
	t.Helper()
	var closed bool
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.(postgres.WorkspaceReader).WorkspaceDispatchItem(t.Context(), f.Project.ID, workspaceID)
		closed = row.ClosedAt != nil
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return closed
}

// occupancy reports the workspace's occupancy rows as (started, ended) pairs.
// The usage report adds runner seconds from this table and never from relay
// traffic, so a missing or never-ended row is a billing bug, not a detail.
func (f workspaceFixture) occupancy(t *testing.T, workspaceID string) (rows int, open int) {
	t.Helper()
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		entries, err := r.(postgres.WorkspaceReader).WorkspaceOccupancy(t.Context(), f.Project.ID, workspaceID, 100)
		if err != nil {
			return err
		}
		rows = len(entries)
		for _, entry := range entries {
			if entry.EndedAt == nil {
				open++
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("read workspace occupancy: %v", err)
	}
	return rows, open
}

// attempt claims an issue of its own with an ordinary worker token and starts
// a run, because an attempt exists only as the record of one. Each call gets
// its own subject so the leases it leaves behind cannot collide. running
// leaves the run in flight, which is what makes a workspace on it read-only.
func (f workspaceFixture) attempt(t *testing.T, name string, running bool) string {
	t.Helper()
	subject := f.Create(t, "attempt-subject-"+name)
	runner := hubfixture.PrepareRunner(t, f.Native, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Enroll(t)
	runner.ReportCapacity(t)
	worker := runner.Redemption.Credential
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker,
		tracker.NativeClaim{PolicyID: f.policy, WorkItemID: subject.WorkItemID, MachineID: runner.Binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration"}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	attempt, run := hubapi.NewID("attempt"), hubapi.NewID("run")
	identity := &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"}
	path := f.Base + "/work-items/" + string(subject.WorkItemID) + "/events"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("start")}, Type: "run.started", SchemaVersion: 1,
		Data: tracker.NativeRunData{Sequence: 1, Identity: identity, LeaseID: lease.ID, FencingToken: lease.FencingToken,
			RunID: run, AttemptID: attempt, PolicyID: f.policy},
	}), http.StatusOK)
	if running {
		return attempt
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("finish")}, Type: "run.finished", SchemaVersion: 1,
		Data: tracker.NativeRunData{Sequence: 2, Identity: identity, LeaseID: lease.ID, FencingToken: lease.FencingToken,
			RunID: run, AttemptID: attempt, PolicyID: f.policy, Outcome: "succeeded"},
	}), http.StatusOK)
	return attempt
}

// A workspace request carries the default surfaces and creates the dispatch
// item that a runner -- and nothing else -- is meant to see.
func TestWorkspaceRequestCreatesSessionAndDispatchItem(t *testing.T) {
	t.Run("two subjects keep distinct sessions and dispatch items", func(t *testing.T) {
		pair := newWorkspaceFixture(t, nil)
		second := pair.Create(t, "second workspace subject")
		firstSession := pair.opened(t, pair.Token, map[string]any{"work_item_id": string(pair.issue.WorkItemID)})
		secondSession := pair.opened(t, pair.Token, map[string]any{"work_item_id": string(second.WorkItemID)})
		if firstSession.ID == secondSession.ID || firstSession.WorkItemID != string(pair.issue.WorkItemID) || secondSession.WorkItemID != string(second.WorkItemID) || firstSession.Ref != "" || secondSession.Ref != "" || firstSession.Revision != 1 || secondSession.Revision != 1 {
			t.Fatalf("workspace subjects collided: first=%+v second=%+v", firstSession, secondSession)
		}
		if pair.item(t, firstSession.ID) == pair.item(t, secondSession.ID) {
			t.Fatal("two workspaces shared one dispatch item")
		}
	})
	t.Run("association failure rolls back session issue history and receipt", func(t *testing.T) {
		failed := newWorkspaceFixture(t, nil)
		admin := failed.Hub.Admin
		counts := func() [4]int64 {
			t.Helper()
			var result [4]int64
			for index, table := range []string{"workspace_sessions", "issues", "collaboration_versions", "collaboration_events"} {
				if err := admin.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table+" WHERE organization_id=$1 AND project_id=$2", failed.Project.OrganizationID, failed.Project.ID).Scan(&result[index]); err != nil {
					t.Fatal(err)
				}
			}
			return result
		}
		before := counts()
		if _, err := admin.ExecContext(t.Context(), `CREATE FUNCTION reject_workspace_creation_link() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'workspace association refused'; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.ExecContext(t.Context(), `CREATE TRIGGER reject_workspace_creation_link BEFORE INSERT ON workspace_items FOR EACH ROW EXECUTE FUNCTION reject_workspace_creation_link()`); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, failed.post(t, failed.Token, map[string]any{"idempotency_key": "fail-link", "work_item_id": string(failed.issue.WorkItemID)}), http.StatusInternalServerError)
		if after := counts(); after != before {
			t.Fatalf("refused association leaked durable rows: before=%v after=%v", before, after)
		}
		if err := failed.Hub.Repository.ReadTenant(t.Context(), failed.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			_, err := r.Receipt(t.Context(), failed.ownerID, workspacehub.NativeOperation(hubscope.NativeScope{Organization: failed.Project.OrganizationID, Project: failed.Project.ID}, "POST", "/workspaces"), "fail-link")
			if !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("failed workspace retained a receipt: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Parallel()
	f := newWorkspaceFixture(t, nil)

	t.Run("a request without requires opens the two read-only surfaces and emits one workspace.requested", func(t *testing.T) {
		session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
		if session.State != workspacesession.StateRequested || session.ReadOnly || session.Revision != 1 {
			t.Fatalf("session = %#v", session)
		}
		if len(session.Requires) != 1 || session.Requires[0] != workspacesession.CapabilityFiles {
			t.Fatalf("requires = %v, want the workspace session contract default narrowed to what the relay serves", session.Requires)
		}
		if session.CreatedBy != f.ownerID || session.IdleTimeoutSeconds != int(workspacehub.DefaultWorkspaceIdleTimeout/time.Second) {
			t.Fatalf("session provenance = %#v", session)
		}
	})

	t.Run("the dispatch item is a detent:workspace issue the board does not show", func(t *testing.T) {
		session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
		item := f.item(t, session.ID)
		if item == string(f.issue.WorkItemID) {
			t.Fatal("the workspace dispatched its own subject instead of a workspace item")
		}
		f.Hub.RefreshBoard(t, f.Project.OrganizationID)
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items?limit=100", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page tracker.Page[tracker.NativeIssue]
		hubfixture.Decode(t, response, &page)
		if listedWorkItem(page, item) {
			t.Fatal("a workspace item appeared as project work")
		}
		response = f.Hub.Request(t, http.MethodGet, f.Base+"/work-items?limit=100&include=workspace", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		page = tracker.Page[tracker.NativeIssue]{}
		hubfixture.Decode(t, response, &page)
		if !listedWorkItem(page, item) {
			t.Fatal("include=workspace did not surface the workspace item")
		}
		call := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), f.Token)
		for _, include := range [][]string{nil, {"workspace"}} {
			args := map[string]any{"project_id": string(f.Project.ID), "limit": 100}
			if include != nil {
				args["include"] = include
			}
			raw := hubfixture.MCPData(t, call("tools/call", operatortool.WorkList, args), false)
			var result operatortool.WorkReadResult[operatortool.NativeWorkPage]
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, listed := range result.Data.Items {
				found = found || string(listed.WorkItemID) == item
			}
			if found != (include != nil) {
				t.Fatalf("http workspace projection: found=%v include=%v", found, include)
			}
		}
	})

	t.Run("the reserved detent:workspace label cannot be set by an API caller", func(t *testing.T) {
		// The label selects the runner's hold-open mode, so a tracker writer
		// who could set it would park a runner on any issue indefinitely.
		response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items", f.Token,
			tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("label")}, Title: "Smuggled",
				State: "Todo", Labels: []string{workspacehub.ItemLabel}})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})
}

// listedWorkItem reports whether a work item page names an item.
func listedWorkItem(page tracker.Page[tracker.NativeIssue], item string) bool {
	for _, listed := range page.Items {
		if string(listed.WorkItemID) == item {
			return true
		}
	}
	return false
}

// A request the hub cannot honour is refused before anything is created, and
// the refusal names what to do next rather than only that it failed.
func TestWorkspaceRequestRefusals(t *testing.T) {
	t.Parallel()
	f := newWorkspaceFixture(t, nil)

	t.Run("an unknown capability in requires is refused rather than silently dropped", func(t *testing.T) {
		response := f.post(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID), "requires": []string{"telnet"}})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("a body naming neither a work item nor an attempt is refused", func(t *testing.T) {
		hubfixture.RequireCode(t, f.post(t, f.Token, map[string]any{}), http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("a second workspace on one attempt names the one already open and is reopenable after it closes", func(t *testing.T) {
		attempt := f.attempt(t, "exists", false)
		first := f.opened(t, f.Token, map[string]any{"attempt_id": attempt})
		response := f.post(t, f.Token, map[string]any{"attempt_id": attempt})
		hubfixture.RequireCode(t, response, http.StatusConflict, "workspace_exists")
		var failure hubapi.NativeError
		hubfixture.Decode(t, response, &failure)
		// The client's next move is to use the workspace it already has, so
		// the refusal has to name it.
		if failure.Details["workspace_id"] != first.ID {
			t.Fatalf("details = %#v, want workspace_id %s", failure.Details, first.ID)
		}
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/workspaces/"+first.ID, f.Token, nil), http.StatusNoContent)
		second := f.opened(t, f.Token, map[string]any{"attempt_id": attempt})
		if second.ID == first.ID || second.AttemptID != attempt {
			t.Fatalf("reopened workspace = %#v", second)
		}
	})

	t.Run("a terminal is refused while the subject attempt is still running", func(t *testing.T) {
		attempt := f.attempt(t, "running", true)
		session := f.opened(t, f.Token, map[string]any{"attempt_id": attempt})
		// A person may look at the worktree the model is editing; typing into
		// it is what the read-only flag and the refusal below prevent.
		if !session.ReadOnly {
			t.Fatalf("workspace on a running attempt = %#v, want read_only", session)
		}
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/workspaces/"+session.ID, f.Token, nil), http.StatusNoContent)
		response := f.post(t, f.Token, map[string]any{"attempt_id": attempt, "requires": []string{workspacesession.CapabilityTerminal}})
		hubfixture.RequireCode(t, response, http.StatusForbidden, "forbidden")
	})

	t.Run("a terminal is refused when the organization has terminals turned off", func(t *testing.T) {
		response := f.post(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID),
			"requires": []string{workspacesession.CapabilityTerminal}})
		hubfixture.RequireCode(t, response, http.StatusForbidden, "forbidden")
	})
}

// The two caps of the workspace session contract are checked together and say which one was
// reached, because "you have too many" is only actionable if it names whose.
// workspaceRunnerFixture adds an enrolled runner that reports the read-only
// surfaces, which is the only kind of runner a workspace item is ever offered
// to (the workspace session contract's claim gate).
type workspaceRunnerFixture struct {
	workspaceFixture
	runner hubfixture.Runner
}

func newWorkspaceRunnerFixture(t *testing.T) *workspaceRunnerFixture {
	t.Helper()
	// The caps are lifted well clear of the subtests: these tests are about
	// the owner tuple, and a refusal from the workspace session contract's limits would only
	// hide it.
	return workspaceRunnerFixtureOn(t, newWorkspaceFixture(t, &hubserver.WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50}))
}

func workspaceRunnerFixtureOn(t *testing.T, f workspaceFixture) *workspaceRunnerFixture {
	t.Helper()
	r := hubfixture.PrepareRunner(t, f.Native, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	// The capacity is generous so that one fixture can hold several
	// workspaces at once; the claim gate, not the host, is what these tests
	// are about.
	r.Redemption.Capacity = 8
	r.Enroll(t)
	report := map[string]any{"id": r.Binding.MachineID, "hostname": "customer-host", "display_name": "Runner",
		"backend_isolation": r.Redemption.BackendIsolation, "capacity": 8, "version": "test", "workspace_capabilities": workspaceTestCapabilities,
		"workspace_isolation": workspacesession.IsolationContainer}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", r.Redemption.Credential, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.Hub.Now()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(r.Binding.MachineID)+"/heartbeat", r.Redemption.Credential, report), http.StatusOK)
	return &workspaceRunnerFixture{workspaceFixture: f, runner: r}
}

// claim takes the lease on one work item. A worker request presents that
// lease, so a test that wants to prove the fence has to hold a real one.
func (f *workspaceRunnerFixture) claim(t *testing.T, item string) tracker.NativeLease {
	t.Helper()
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential,
		tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			// The workspace lane declares the workspace capability; without it
			// the hub's candidate query excludes workspace items entirely.
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func workspaceIdentity(lease tracker.NativeLease) workspaceWorkerIdentity {
	return workspaceWorkerIdentity{LeaseID: lease.ID, FencingToken: lease.FencingToken}
}

func (f *workspaceRunnerFixture) workerPost(t *testing.T, id, endpoint string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/workspaces/"+id+"/worker/"+endpoint,
		f.runner.Redemption.Credential, body)
}

// requested opens a workspace and claims its dispatch item, leaving it exactly
// where a runner that has just been handed the job stands.
func (f *workspaceRunnerFixture) requested(t *testing.T) (workspacesession.Session, tracker.NativeLease) {
	t.Helper()
	session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
	return session, f.claim(t, f.item(t, session.ID))
}

// bound takes that one step further and binds, which is the shortest path to
// every state after requested.
func (f *workspaceRunnerFixture) bound(t *testing.T) (workspaceBindResponse, tracker.NativeLease) {
	t.Helper()
	session, lease := f.requested(t)
	response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities,
		Isolation: workspacesession.IsolationContainer})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var bind workspaceBindResponse
	hubfixture.Decode(t, response, &bind)
	return bind, lease
}

// Binding is the only way a runner takes a workspace, and it is fenced by this
// workspace's own generation: there is no state in which two runners hold it.
func TestWorkspaceWorkerBind(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)

	t.Run("a bind moves requested to starting and returns the tuple and the checkout", func(t *testing.T) {
		bind, lease := f.bound(t)
		if bind.Session.State != workspacesession.StateStarting {
			t.Fatalf("state = %q, want starting", bind.Session.State)
		}
		want := workspacesession.Owner{WorkspaceID: bind.Session.ID, RunnerID: f.runner.Binding.RunnerID,
			MachineID: string(f.runner.Binding.MachineID), LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)}
		if bind.Owner != want {
			t.Fatalf("owner = %#v, want %#v", bind.Owner, want)
		}
		checkout := bind.Checkout
		// The workspace names no attempt, so there is no worktree to retain
		// and the runner is told to check out fresh.
		if checkout.WorkItemID != string(f.issue.WorkItemID) || checkout.Worktree != workspacesession.WorktreeFresh || checkout.ReadOnly {
			t.Fatalf("checkout = %#v", checkout)
		}
		if checkout.HeartbeatSeconds != int(workspacesession.HeartbeatInterval/time.Second) ||
			checkout.IdleTimeoutSeconds != int(workspacehub.DefaultWorkspaceIdleTimeout/time.Second) ||
			!checkout.ExpiresAt.Equal(bind.Session.ExpiresAt) {
			t.Fatalf("checkout deadlines = %#v", checkout)
		}
		if rows, open := f.occupancy(t, bind.Session.ID); rows != 1 || open != 1 {
			t.Fatalf("occupancy rows = %d, open = %d, want one open row", rows, open)
		}
	})

	t.Run("a lease held on a different work item cannot bind this workspace", func(t *testing.T) {
		session, _ := f.requested(t)
		// Without this check any runner holding any lease in the project
		// could bind any workspace.
		claimed := f.ordinaryClaim(t, string(f.issue.WorkItemID), hubapi.NewID("session"))
		hubfixture.RequireStatus(t, claimed, http.StatusOK)
		var elsewhere tracker.NativeLease
		hubfixture.Decode(t, claimed, &elsewhere)
		response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: workspaceIdentity(elsewhere), Capabilities: workspaceTestCapabilities})
		hubfixture.RequireCode(t, response, http.StatusConflict, "stale_execution")
	})

	t.Run("a stale fencing token cannot bind", func(t *testing.T) {
		session, lease := f.requested(t)
		stale := workspaceIdentity(lease)
		stale.FencingToken++
		response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: stale, Capabilities: workspaceTestCapabilities})
		hubfixture.RequireCode(t, response, http.StatusConflict, "stale_execution")
	})

	t.Run("a second bind on a workspace that is already starting is refused", func(t *testing.T) {
		bind, lease := f.bound(t)
		response := f.workerPost(t, bind.Session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities})
		hubfixture.RequireCode(t, response, http.StatusConflict, "stale_execution")
	})
}

// The heartbeat renews the lease and carries the runner's report. It is the
// one call that must not fail on disagreement: a heartbeat that errored would
// also stop renewing, and the workspace would die of the argument.
func TestWorkspaceWorkerSharesClaimLockOrder(t *testing.T) {
	t.Parallel()
	admin := hubtest.Database(t)
	clock := time.Now
	repository := hubtest.RepositoryOn(t, admin, hubtest.WithClock(clock), hubtest.WithMaxConnections(4))
	for _, organization := range []tracker.OrganizationID{hubfixture.Secondary, hubfixture.Primary} {
		hubfixture.SeedOrganization(t, repository, organization, hubfixture.AdminToken, clock())
	}
	if _, err := admin.ExecContext(t.Context(), "UPDATE organizations SET local=true WHERE organization_id=$1", hubfixture.Primary); err != nil {
		t.Fatal(err)
	}
	conn := hubtest.PostgresConfig(t, admin, hubtest.WithClock(clock), hubtest.WithMaxConnections(4))
	cfg := hubserver.Config{
		Postgres:          &conn,
		DatabaseBackend:   hubserver.DatabasePostgres,
		TenantRepository:  repository,
		AccessRepository:  repository,
		BillingRepository: repository,
		SecretKeys:        hubfixture.SecretKeys(t),
		RunDetails:        hubtest.NewDetails(),
		Logger:            hubfixture.DiscardLogger(),
		InitialAdminToken: []byte(hubfixture.AdminToken),
		Clock:             clock,
		Workspace:         &hubserver.WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50},
	}
	srv, err := hubserver.Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	hub := &hubfixture.Hub{Service: srv, Config: cfg, Admin: admin, Repository: repository, Primary: hubfixture.Primary}
	f := workspaceRunnerFixtureOn(t, workspaceFixtureOn(t, hubfixture.NewNative(t, hub, "", "Example project")))
	bound, lease := f.bound(t)
	credential, err := f.Hub.Credential(t, f.Project.OrganizationID, f.runner.Redemption.Credential)
	if err != nil {
		t.Fatal(err)
	}
	commands := f.Hub.Repository
	ctx, cancel := context.WithCancel(t.Context())
	runnerLocked, claimOrganization, releaseClaim := make(chan struct{}), make(chan struct{}), make(chan struct{})
	claimResult, claimDone := make(chan error, 1), make(chan struct{})
	workerResult, workerDone := make(chan *httptest.ResponseRecorder, 1), make(chan struct{})
	go func() {
		defer close(claimDone)
		claimResult <- commands.WriteRunnerCommand(ctx, f.Project.OrganizationID, credential.ID, string(f.runner.Binding.RunnerID), func(ctx context.Context, w tenantstore.Writer) error {
			close(runnerLocked)
			select {
			case <-claimOrganization:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := w.LockRelationshipGraph(ctx); err != nil {
				return err
			}
			select {
			case <-releaseClaim:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-claimDone })
	select {
	case <-runnerLocked:
	case err := <-claimResult:
		t.Fatalf("claim runner lock: %v", err)
	}
	go func() {
		defer close(workerDone)
		request := hubfixture.NewRequest(t, http.MethodPost, f.Base+"/workspaces/"+bound.Session.ID+"/worker/heartbeat", f.runner.Redemption.Credential, workspaceHeartbeatRequest{workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities, Isolation: workspacesession.IsolationContainer}).WithContext(ctx)
		response := httptest.NewRecorder()
		f.Hub.Handler().ServeHTTP(response, request)
		workerResult <- response
	}()
	t.Cleanup(func() { cancel(); <-workerDone })
	testenv.WaitUntil(t, ctx, func() error {
		select {
		case response := <-workerResult:
			t.Fatalf("workspace heartbeat returned before runner lock wait: status=%d body=%s", response.Code, response.Body.String())
		default:
		}
		var waiting bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%runner_identities%')`).Scan(&waiting); err != nil {
			return err
		}
		if !waiting {
			return errors.New("workspace heartbeat has not reached runner identity lock")
		}
		return nil
	})
	close(claimOrganization)
	close(releaseClaim)
	if err := <-claimResult; err != nil {
		t.Fatalf("claim organization lock: %v", err)
	}
	response := <-workerResult
	hubfixture.RequireStatus(t, response, http.StatusOK)
	if rows, open := f.occupancy(t, bound.Session.ID); rows != 1 || open != 1 {
		t.Fatalf("concurrent claim changed occupancy: rows=%d open=%d", rows, open)
	}
}

func TestWorkspaceWorkerRecoversWithOriginalLease(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	for range 2 {
		bound, lease := f.bound(t)
		f.Hub = f.Hub.Reopen(t)
		recovered := f.read(t, bound.Session.ID)
		if recovered.State != workspacesession.StateRequested || recovered.Reason != workspacesession.ReasonHubRestarted || recovered.RunnerID != bound.Session.RunnerID || recovered.MachineID != bound.Session.MachineID || recovered.Capabilities != nil {
			t.Fatalf("recovery lost original owner: before=%+v after=%+v", bound.Session, recovered)
		}
		response := f.workerPost(t, bound.Session.ID, "bind", workspaceBindRequest{workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities, Isolation: workspacesession.IsolationContainer})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var rebound workspaceBindResponse
		hubfixture.Decode(t, response, &rebound)
		if rebound.Session.State != workspacesession.StateReady || rebound.Owner != bound.Owner {
			t.Fatalf("restart bind replaced owner or failed to become ready: %+v", rebound)
		}
		if rows, open := f.occupancy(t, bound.Session.ID); rows != 1 || open != 1 {
			t.Fatalf("rebind duplicated occupancy: rows=%d open=%d", rows, open)
		}
	}
}

func TestWorkspaceWorkerHeartbeat(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	head := "0123456789abcdef0123456789abcdef01234567"

	t.Run("a ready report opens the workspace and records what the runner serves", func(t *testing.T) {
		bind, lease := f.bound(t)
		response := f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady, HeadSHA: head,
			Capabilities: workspaceTestCapabilities, Isolation: workspacesession.IsolationContainer,
			Worktree: workspacesession.WorktreeFresh})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var beat workspaceHeartbeatResponse
		hubfixture.Decode(t, response, &beat)
		if beat.Session.State != workspacesession.StateReady || beat.Session.HeadSHA != head {
			t.Fatalf("session = %#v", beat.Session)
		}
		if beat.Session.Capabilities == nil || *beat.Session.Capabilities != workspaceTestCapabilities ||
			beat.Session.Isolation != workspacesession.IsolationContainer || beat.Session.Worktree != workspacesession.WorktreeFresh {
			t.Fatalf("report = %#v", beat.Session)
		}
		// opened_at is when the surfaces became usable, which is the moment
		// the idle clock starts from.
		if beat.Session.OpenedAt == nil {
			t.Fatal("a ready workspace has no opened_at")
		}
	})

	t.Run("an illegal reported state answers the stored one instead of failing", func(t *testing.T) {
		bind, lease := f.bound(t)
		ready := workspaceHeartbeatRequest{workspaceWorkerIdentity: workspaceIdentity(lease),
			State: workspacesession.StateReady, Capabilities: workspaceTestCapabilities}
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "heartbeat", ready), http.StatusOK)
		confused := ready
		confused.State = workspacesession.StateStarting
		response := f.workerPost(t, bind.Session.ID, "heartbeat", confused)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var beat workspaceHeartbeatResponse
		hubfixture.Decode(t, response, &beat)
		if beat.Session.State != workspacesession.StateReady {
			t.Fatalf("state = %q, want the stored ready so the runner converges", beat.Session.State)
		}
	})

	t.Run("a worktree_missing report fails the workspace whatever state it claims", func(t *testing.T) {
		bind, lease := f.bound(t)
		// The worktree is what the surfaces are, so there is nothing left to
		// be ready about.
		response := f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady,
			Reason: workspacesession.ReasonWorktreeMissing, Capabilities: workspaceTestCapabilities})
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var beat workspaceHeartbeatResponse
		hubfixture.Decode(t, response, &beat)
		if beat.Session.State != workspacesession.StateFailed || beat.Session.Reason != workspacesession.ReasonWorktreeMissing {
			t.Fatalf("session = %#v, want failed with worktree_missing", beat.Session)
		}
		if !f.itemClosed(t, bind.Session.ID) {
			t.Fatal("a failed workspace left its dispatch item open")
		}
	})
}

// leaseWindow reads what the hub currently believes about one lease: when it
// expires and whether it has been released. Both are what the relay's per-frame
// authority check reads, so a test that wants to prove a workspace outlives its
// first lease TTL has to look here and not at workspace_sessions.
func (f *workspaceRunnerFixture) leaseWindow(t *testing.T, id tracker.LeaseID) (time.Time, bool) {
	t.Helper()
	var expires time.Time
	var released bool
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.Lease(t.Context(), string(id))
		expires, released = row.ExpiresAt, row.ReleasedAt != nil
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return expires, released
}

// setLeaseExpiry moves a lease's expiry to a known moment, so a renewal is
// observable whatever the clock's granularity and whatever TTL the claim asked
// for.
func (f *workspaceRunnerFixture) setLeaseExpiry(t *testing.T, id tracker.LeaseID, at time.Time) {
	t.Helper()
	if _, err := f.Hub.Admin.ExecContext(t.Context(),
		"UPDATE leases SET acquired_at=LEAST(acquired_at,$1::timestamptz-interval '2 seconds'),renewed_at=LEAST(renewed_at,$1::timestamptz-interval '1 second'),expires_at=$1::timestamptz WHERE organization_id=$2 AND lease_id=$3", at, f.Project.OrganizationID, id); err != nil {
		t.Fatal(err)
	}
}

// TestWorkspaceHeartbeatRenewsTheLease is the September 12 fifth dogfood
// defect: nothing on the workspace path renewed the workspace lease, so a Files
// session lived exactly one lease_ttl_seconds from the claim and then answered
// the person revoked. The workspace session contract puts the renewal on the heartbeat itself --
// "POST .../worker/heartbeat (renews the lease ...)" -- and it happens in the
// same transaction as the session row, so the runner needs no second call.
func TestWorkspaceHeartbeatRenewsTheLease(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)

	t.Run("a heartbeat moves the lease expiry a full lease TTL ahead", func(t *testing.T) {
		bind, lease := f.bound(t)
		// A lease about to run out is the case the defect was about: before
		// the fix the heartbeat wrote workspace_sessions and left this alone.
		about := f.Hub.Now().UTC().Add(2 * time.Second)
		f.setLeaseExpiry(t, lease.ID, about)
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady,
			Capabilities: workspaceTestCapabilities}), http.StatusOK)
		renewed, released := f.leaseWindow(t, lease.ID)
		if released {
			t.Fatal("an open workspace's lease was released by its own heartbeat")
		}
		if !renewed.After(about) {
			t.Fatalf("lease expiry = %s, want it moved past %s", renewed, about)
		}
		// The window is the workspace's own TTL, because that is what the
		// workspace machine measures lease_lost from.
		if ahead := renewed.Sub(f.Hub.Now().UTC()); ahead > workspacesession.LeaseTTL || ahead < workspacesession.LeaseTTL-10*time.Second {
			t.Fatalf("lease renewed %s ahead, want about %s", ahead, workspacesession.LeaseTTL)
		}
	})

	t.Run("a second heartbeat keeps a workspace alive past its first lease TTL", func(t *testing.T) {
		bind, lease := f.bound(t)
		first, _ := f.leaseWindow(t, lease.ID)
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady,
			Capabilities: workspaceTestCapabilities}), http.StatusOK)
		// The claim's own TTL is far longer than the workspace TTL in this
		// fixture, so the renewal is proved by the window being re-cut from
		// now rather than by it growing.
		renewed, _ := f.leaseWindow(t, lease.ID)
		if !renewed.Before(first) {
			t.Fatalf("lease expiry = %s, want it re-cut from now inside the claim's %s window", renewed, first)
		}
		f.setLeaseExpiry(t, lease.ID, f.Hub.Now().UTC().Add(time.Second))
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities}), http.StatusOK)
		again, _ := f.leaseWindow(t, lease.ID)
		if !again.After(f.Hub.Now().UTC().Add(workspacesession.LeaseTTL - 10*time.Second)) {
			t.Fatalf("lease expiry = %s, want a second renewal a lease TTL ahead", again)
		}
	})

	t.Run("a stale fencing token is refused and renews nothing", func(t *testing.T) {
		bind, lease := f.bound(t)
		before, _ := f.leaseWindow(t, lease.ID)
		stale := workspaceIdentity(lease)
		stale.FencingToken++
		hubfixture.RequireCode(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: stale, State: workspacesession.StateReady,
			Capabilities: workspaceTestCapabilities}), http.StatusConflict, "stale_execution")
		after, released := f.leaseWindow(t, lease.ID)
		if released || !after.Equal(before) {
			t.Fatalf("lease expiry = %s (released %v), want %s untouched", after, released, before)
		}
	})

	t.Run("an expired lease is refused rather than renewed back to life", func(t *testing.T) {
		bind, lease := f.bound(t)
		// A renewal that resurrected a lease the hub had already given up on
		// would put a runner back on a worktree the workspace machine has
		// already failed with lease_lost.
		f.setLeaseExpiry(t, lease.ID, f.Hub.Now().UTC().Add(-time.Second))
		hubfixture.RequireCode(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady,
			Capabilities: workspaceTestCapabilities}), http.StatusConflict, "stale_execution")
		after, _ := f.leaseWindow(t, lease.ID)
		if after.After(f.Hub.Now().UTC()) {
			t.Fatalf("lease expiry = %s, want the expired window left where it was", after)
		}
	})

	t.Run("a heartbeat that fails the workspace releases the lease instead of renewing it", func(t *testing.T) {
		bind, lease := f.bound(t)
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), State: workspacesession.StateReady,
			Reason: workspacesession.ReasonWorktreeMissing, Capabilities: workspaceTestCapabilities}), http.StatusOK)
		if session := f.read(t, bind.Session.ID); session.State != workspacesession.StateFailed {
			t.Fatalf("session = %#v, want failed", session)
		}
		if _, released := f.leaseWindow(t, lease.ID); !released {
			t.Fatal("a failed workspace kept a live claim on its runner's capacity")
		}
	})
}

// Unbinding releases the workspace, and the reason decides where it lands: a
// restarting runner fails it, a close that was already asked for ends it.
func TestWorkspaceWorkerUnbind(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)

	t.Run("a runner_restarted unbind fails the workspace", func(t *testing.T) {
		bind, lease := f.bound(t)
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "unbind", workspaceUnbindRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), Reason: workspacesession.ReasonRunnerRestarted}), http.StatusNoContent)
		// A failed workspace is never resumed; the person opens a new one.
		session := f.read(t, bind.Session.ID)
		if session.State != workspacesession.StateFailed || session.Reason != workspacesession.ReasonRunnerRestarted {
			t.Fatalf("session = %#v", session)
		}
		if _, open := f.occupancy(t, bind.Session.ID); open != 0 {
			t.Fatal("a failed workspace kept accruing runner time")
		}
	})

	t.Run("an unbind cancels a run started on the workspace lease before releasing it", func(t *testing.T) {
		bind, lease := f.bound(t)
		item := f.item(t, bind.Session.ID)
		attempt := hubapi.NewID("attempt")
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+item+"/events", f.runner.Redemption.Credential, tracker.NativeRunEvent{
			Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("start")}, Type: "run.started", SchemaVersion: 1,
			Data: tracker.NativeRunData{Sequence: 1, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"}, LeaseID: lease.ID, FencingToken: lease.FencingToken, RunID: hubapi.NewID("run"), AttemptID: attempt, PolicyID: f.policy},
		}), http.StatusOK)
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "unbind", workspaceUnbindRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), Reason: workspacesession.ReasonRunnerRestarted}), http.StatusNoContent)
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			stored, err := r.Attempt(t.Context(), attempt)
			if err != nil {
				return err
			}
			if stored.Status != "cancelled" || stored.Sequence != 2 {
				t.Errorf("released workspace lease left its run without a cancellation: status=%s sequence=%d", stored.Status, stored.Sequence)
			}
			history, err := r.LatestRunEvent(t.Context(), f.Project.ID, attempt)
			if err != nil {
				return err
			}
			if history.Type != "run.finished" {
				t.Errorf("cancellation history type = %q", history.Type)
			}
			released, err := r.Lease(t.Context(), string(lease.ID))
			if err != nil {
				return err
			}
			if released.ReleasedAt == nil || released.ReleaseReason != workspacesession.ReasonRunnerRestarted {
				t.Errorf("workspace lease released=%v reason=%q", released.ReleasedAt, released.ReleaseReason)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an unbind from closing ends the workspace closed", func(t *testing.T) {
		bind, lease := f.bound(t)
		// closing is the hub asking the runner to let go; it is reached by a
		// sweep or a delete, neither of which leaves it there long enough for
		// a test to observe, so the row is put there directly.
		if _, err := f.Hub.Admin.ExecContext(t.Context(),
			"UPDATE workspace_sessions SET state = 'closing', reason = $1 WHERE organization_id=$2 AND project_id=$3 AND id = $4",
			workspacesession.ReasonClosedByActor, f.Project.OrganizationID, f.Project.ID, bind.Session.ID); err != nil {
			t.Fatal(err)
		}
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "unbind", workspaceUnbindRequest{
			workspaceWorkerIdentity: workspaceIdentity(lease), Reason: workspacesession.ReasonClosedByActor}), http.StatusNoContent)
		if session := f.read(t, bind.Session.ID); session.State != workspacesession.StateClosed {
			t.Fatalf("session = %#v, want closed", session)
		}
	})

	t.Run("a terminal workspace refuses every worker call that would revive it", func(t *testing.T) {
		bind, lease := f.bound(t)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete,
			f.Base+"/workspaces/"+bind.Session.ID, f.Token, nil), http.StatusNoContent)
		identity := workspaceIdentity(lease)
		hubfixture.RequireCode(t, f.workerPost(t, bind.Session.ID, "bind", workspaceBindRequest{
			workspaceWorkerIdentity: identity, Capabilities: workspaceTestCapabilities}), http.StatusConflict, "stale_execution")
		hubfixture.RequireCode(t, f.workerPost(t, bind.Session.ID, "heartbeat", workspaceHeartbeatRequest{
			workspaceWorkerIdentity: identity, Capabilities: workspaceTestCapabilities}), http.StatusConflict, "stale_execution")
		// unbind is the exception on purpose: releasing something already
		// released is the runner agreeing with the hub, so it answers 204
		// rather than sending the runner into a retry loop it cannot win.
		hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "unbind", workspaceUnbindRequest{
			workspaceWorkerIdentity: identity, Reason: workspacesession.ReasonRunnerRestarted}), http.StatusNoContent)
	})
}

func (f workspaceFixture) read(t *testing.T, id string) workspacesession.Session {
	t.Helper()
	response := f.get(t, f.Token, id)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var session workspacesession.Session
	hubfixture.Decode(t, response, &session)
	return session
}

// Deleting a workspace closes it and stops the accounting; it never touches
// the attempt's artifacts, and asking twice is not an error.
func TestWorkspaceDeleteClosesSessionAndAccounting(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	bind, _ := f.bound(t)
	path := f.Base + "/workspaces/" + bind.Session.ID
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, path, f.Token, nil), http.StatusNoContent)

	t.Run("the workspace closes with closed_by_actor through closing", func(t *testing.T) {
		closed := f.read(t, bind.Session.ID)
		if closed.State != workspacesession.StateClosed || closed.Reason != workspacesession.ReasonClosedByActor {
			t.Fatalf("session = %#v", closed)
		}
	})

	t.Run("the dispatch item closes so the claim gate stops offering it", func(t *testing.T) {
		if !f.itemClosed(t, bind.Session.ID) {
			t.Fatal("the workspace item is still open, so a runner would still be offered it")
		}
	})

	t.Run("the occupancy the bind opened is ended", func(t *testing.T) {
		// Nothing else closes the row, and the usage report bills runner
		// seconds from it.
		if rows, open := f.occupancy(t, bind.Session.ID); rows != 1 || open != 0 {
			t.Fatalf("occupancy rows = %d, open = %d, want one ended row", rows, open)
		}
	})

	t.Run("a second delete is still no content", func(t *testing.T) {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, path, f.Token, nil), http.StatusNoContent)
	})
}

// TestWorkspaceRequestAfterThePreviousOneClosedIsAccepted covers the second
// half of the same story: the pre-warmed workspace expires on its idle
// timeout, and the next Files click has to be able to open another one.
//
// The workspace session contract refuses a second workspace only while one is open on the same
// worktree -- 409 workspace_exists -- so a closed or closing predecessor must
// not be treated as that conflict. Getting this wrong would turn a panel that
// merely waits into one that cannot be opened again at all for the life of the
// hub, so it is worth pinning at both ends of the close.
func TestWorkspaceRequestAfterThePreviousOneClosedIsAccepted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// close drives the predecessor to the state under test and reports
		// what it reached.
		closeTo func(t *testing.T, f *workspaceRunnerFixture, id string) string
	}{
		{
			name: "while the predecessor is still closing",
			closeTo: func(t *testing.T, f *workspaceRunnerFixture, id string) string {
				t.Helper()
				// DELETE on a bound workspace asks the runner to let go, so it
				// sits in closing until the runner answers.
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete, f.Base+"/workspaces/"+id, f.Token, nil), http.StatusNoContent)
				return f.read(t, id).State
			},
		},
		{
			// The preview's own case: the pre-warmed workspace reached its
			// idle timeout and the hub closed it as expired hours before the
			// next Files click.
			name: "once the predecessor has expired and closed",
			closeTo: func(t *testing.T, f *workspaceRunnerFixture, id string) string {
				t.Helper()
				if _, err := f.Hub.Admin.ExecContext(t.Context(),
					"UPDATE workspace_sessions SET state = 'closed', reason = $1 WHERE organization_id=$2 AND project_id=$3 AND id = $4",
					workspacesession.ReasonExpired, f.Project.OrganizationID, f.Project.ID, id); err != nil {
					t.Fatal(err)
				}
				return f.read(t, id).State
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkspaceRunnerFixture(t)
			bind, _ := f.bound(t)
			reached := test.closeTo(t, f, bind.Session.ID)
			if reached != workspacesession.StateClosing && reached != workspacesession.StateClosed {
				t.Fatalf("the predecessor reached %q, want closing or closed", reached)
			}

			opened := f.opened(t, f.Token, map[string]any{
				"work_item_id": string(f.issue.WorkItemID),
				"requires":     []string{workspacesession.CapabilityFiles},
			})
			if opened.ID == bind.Session.ID {
				t.Fatalf("the request replayed the %s workspace instead of opening a new one", reached)
			}
			if opened.State != workspacesession.StateRequested {
				t.Fatalf("the new workspace = %#v, want requested", opened)
			}
		})
	}
}

// TestWorkspaceItemsAreNotOrdinaryWork is the September 12 dogfood defect: the
// preview fixture pre-warmed a workspace session, and the real runner claimed
// its dispatch issue through its ordinary issue lane and spent a Codex turn on
// it. A workspace is its own work item kind and never project work, whether
// its workspace is open or long closed.
func TestWorkspaceItemsAreNotOrdinaryWork(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
	item := f.item(t, session.ID)

	// The issue lane asks for whatever is next. It reaches the subject issue,
	// never the workspace item, even though the workspace item is a
	// dispatchable issue in the same project.
	claimed := f.ordinaryClaim(t, "", "ordinary-next")
	hubfixture.RequireStatus(t, claimed, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, claimed, &lease)
	if string(lease.WorkItemID) != string(f.issue.WorkItemID) {
		t.Fatalf("the issue lane claimed %q, want the subject issue %q", lease.WorkItemID, f.issue.WorkItemID)
	}

	// Naming it outright is refused too: the exclusion is the candidate
	// query, not a preference the caller can talk its way past.
	if pinned := f.ordinaryClaim(t, item, "ordinary-pinned"); pinned.Code == http.StatusOK {
		t.Fatalf("the issue lane claimed the workspace item: %s", pinned.Body.String())
	}

	// The workspace lane, which declares the workspace capability, still gets
	// it.
	workspaceLease := f.claim(t, item)
	if string(workspaceLease.WorkItemID) != item {
		t.Fatalf("the workspace lane claimed %q, want the workspace item %q", workspaceLease.WorkItemID, item)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(workspaceLease.ID)+"/release",
		f.runner.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: workspaceLease.FencingToken, Reason: "completed"}), http.StatusNoContent)

	// Once the workspace has ended the association closes. Its issue is a
	// spent dispatch record, so neither lane picks it up again: before the
	// fix this was the state the dogfood runner found it in.
	if _, err := f.Hub.Admin.ExecContext(t.Context(),
		"UPDATE workspace_items SET closed_at = $1 WHERE organization_id=$2 AND project_id=$3 AND work_item_id = $4", f.Hub.Now(), f.Project.OrganizationID, f.Project.ID, item); err != nil {
		t.Fatal(err)
	}
	if reclaimed := f.ordinaryClaim(t, item, "ordinary-closed"); reclaimed.Code == http.StatusOK {
		t.Fatalf("the issue lane claimed a closed workspace item: %s", reclaimed.Body.String())
	}
	if reclaimed := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential,
		tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}}); reclaimed.Code == http.StatusOK {
		t.Fatalf("the workspace lane claimed a closed workspace item: %s", reclaimed.Body.String())
	}
}

// ordinaryClaim is the issue lane's claim: no workspace capability declared.
// An empty item asks for whatever is next.
func (f *workspaceRunnerFixture) ordinaryClaim(t *testing.T, item, session string) *httptest.ResponseRecorder {
	t.Helper()
	return f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential,
		tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID,
			SessionID: session, TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
}

// The claim gate decides which runner may be handed a workspace item, and it
// is stricter than the coordinator's because the runner has to be able to
// serve the surfaces and, when a worktree is retained, to be the one holding
// it.
func TestWorkspaceClaimable(t *testing.T) {
	t.Parallel()
	const runner = "runner_one"
	surfaces := []string{workspacesession.CapabilityFiles, workspacesession.CapabilityDiff}
	terminal := []string{workspacesession.CapabilityFiles, workspacesession.CapabilityDiff, workspacesession.CapabilityTerminal}
	withTerminal := workspacesession.Capabilities{Files: true, Diff: true, Terminal: true}
	for _, test := range []struct {
		name           string
		requires       []string
		capabilities   workspacesession.Capabilities
		fresh          bool
		retained       string
		isolation      string
		configured     string
		publicRetained string
		finished       bool
		expired        bool
		leaseLost      bool
		want           bool
		reason         string
	}{
		{
			name: "a runner with no fresh report serves nothing", requires: surfaces, capabilities: workspaceTestCapabilities,
			want: false, reason: "the runner has no fresh workspace capability report",
		},
		{
			name: "a runner missing a required surface is not offered the item", requires: surfaces,
			// The request asked for a diff; handing it to a runner that only
			// serves files would open a workspace that cannot do the job.
			capabilities: workspacesession.Capabilities{Files: true}, fresh: true,
			want: false, reason: "the runner does not serve every required surface",
		},
		{
			name: "a retained worktree is only offered to the runner that produced it", requires: surfaces,
			// Nobody else has that tree, so a second runner would silently
			// show the reader a fresh checkout of a different one.
			capabilities: workspaceTestCapabilities, fresh: true, retained: "runner_two",
			want: false, reason: "the attempt's retained worktree belongs to another runner",
		},
		{
			name: "an eligible runner holding the retained worktree may claim", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, retained: runner, want: true,
		},
		{
			name: "a user-isolation runner is refused a terminal in a container organization", requires: terminal,
			capabilities: withTerminal, fresh: true, isolation: workspacesession.IsolationUser,
			configured: workspacesession.IsolationContainer,
			want:       false, reason: "the runner's terminal isolation is not allowed by the organization",
		},
		{
			name: "a container runner serves a terminal in a container organization", requires: terminal,
			capabilities: withTerminal, fresh: true, isolation: workspacesession.IsolationContainer,
			configured: workspacesession.IsolationContainer, want: true,
		},
		{
			name: "a user-isolation runner serves a terminal where the organization chose user", requires: terminal,
			capabilities: withTerminal, fresh: true, isolation: workspacesession.IsolationUser,
			configured: workspacesession.IsolationUser, want: true,
		},
		{
			name: "a finished retained attempt stays with its runner", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, retained: runner, finished: true, want: true,
		},
		{
			name: "a finished retained attempt excludes another runner", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, retained: "runner_two", finished: true,
			reason: "the attempt's retained worktree belongs to another runner",
		},
		{
			name: "expired retention permits a fresh checkout on another runner", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, publicRetained: "runner_two", finished: true, expired: true, want: true,
		},
		{
			name: "a lost lease past retention permits a fresh checkout on another runner", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, publicRetained: "runner_two", expired: true, leaseLost: true, want: true,
		},
		{
			name: "isolation does not matter without a terminal", requires: surfaces,
			capabilities: workspaceTestCapabilities, fresh: true, isolation: workspacesession.IsolationUser,
			configured: workspacesession.IsolationContainer, want: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
			f := workspaceRunnerFixtureOn(t, newWorkspaceFixture(t, &hubserver.WorkspaceConfig{
				Enabled:        true,
				PersonMaxOpen:  50,
				PlanMaxOpen:    50,
				RetainAfterRun: workspacehub.DefaultWorkspaceRetainAfterRun,
				Terminal:       workspacehub.TerminalConfig{Isolation: test.configured},
			}, clock.Now))
			admin := f.Hub.Admin
			heartbeat := func(capabilities workspacesession.Capabilities, isolation string) {
				t.Helper()
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(f.runner.Binding.MachineID)+"/heartbeat", f.runner.Redemption.Credential, map[string]any{
					"display_name": "Runner", "capacity": 8, "version": runnerupdate.MinimumSupportedVersion, "backend_isolation": f.runner.Redemption.BackendIsolation,
					"workspace_capabilities": capabilities, "workspace_isolation": isolation,
					"capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.Hub.Now()},
				}), http.StatusOK)
			}
			heartbeat(workspacesession.Capabilities{Files: true, Diff: true, Exec: true}, workspacesession.IsolationContainer)
			session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			item := f.item(t, session.ID)
			f.setRequires(t, session.ID, test.requires)
			isolation := test.isolation
			if isolation == "" {
				isolation = workspacesession.IsolationContainer
			}
			heartbeat(test.capabilities, isolation)
			if !test.fresh {
				if _, err := admin.ExecContext(t.Context(), "DELETE FROM runner_workspace_reports WHERE organization_id=$1 AND runner_id=$2", f.Project.OrganizationID, f.runner.Binding.RunnerID); err != nil {
					t.Fatal(err)
				}
			}
			retainedOwner := test.retained
			if test.publicRetained != "" {
				retainedOwner = test.publicRetained
			}
			attempt := ""
			if retainedOwner != "" {
				owner := f.runner
				if retainedOwner != runner {
					owner = hubfixture.PrepareRunner(t, f.Native, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
					owner.Enroll(t)
				}
				lease := nativeAttemptFixtureLease(t, owner, f.issue, hubapi.NewID("retained-session"))
				start := hubfixture.StartedEvent(lease)
				start.IdempotencyKey = hubapi.NewID("start")
				attempt = start.Data.AttemptID
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/events", owner.Redemption.Credential, start), http.StatusOK)
				if test.finished {
					finish := start
					finish.IdempotencyKey, finish.Type, finish.Data.Sequence, finish.Data.Outcome = hubapi.NewID("finish"), "run.finished", 2, "succeeded"
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/events", owner.Redemption.Credential, finish), http.StatusOK)
				}
				if test.expired {
					now := clock.Now().UTC()
					if _, err := admin.ExecContext(t.Context(), "UPDATE native_attempts SET updated_at=$3 WHERE organization_id=$1 AND id=$2", f.Project.OrganizationID, attempt, now.Add(-workspacehub.DefaultWorkspaceRetainAfterRun)); err != nil {
						t.Fatal(err)
					}
				}
				if test.leaseLost {
					f.setLeaseExpiry(t, lease.ID, f.Hub.Now().UTC().Add(-time.Second))
				}
				if _, err := admin.ExecContext(t.Context(), "UPDATE workspace_sessions SET attempt_id=$4 WHERE organization_id=$1 AND project_id=$2 AND id=$3", f.Project.OrganizationID, f.Project.ID, session.ID, attempt); err != nil {
					t.Fatal(err)
				}
			}
			request := tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID, SessionID: hubapi.NewID("workspace-claim"), TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}}
			preview := f.Hub.Request(t, http.MethodPost, f.Base+"/claims/preview", f.runner.Redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: request})
			hubfixture.RequireStatus(t, preview, http.StatusOK)
			var page tracker.NativeCapacityPage
			hubfixture.Decode(t, preview, &page)
			listed := slices.ContainsFunc(page.Items, func(value tracker.NativeIssue) bool { return value.WorkItemID == tracker.NativeWorkItemID(item) })
			wantPreview := test.want
			if listed != wantPreview {
				t.Fatalf("workspace preview listed=%t want=%t", listed, wantPreview)
			}
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential, request)
			wantStatus := http.StatusConflict
			if test.want {
				wantStatus = http.StatusOK
			}
			hubfixture.RequireStatus(t, response, wantStatus)
			if !test.want {
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					row, err := r.WorkItem(t.Context(), f.Project.ID, tracker.NativeWorkItemID(item))
					if err != nil {
						return err
					}
					_, err = r.ActiveLeaseForIssue(t.Context(), row.ID)
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("refused workspace acquired a lease: %v", err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}

		})
	}
	t.Run("ordinary candidates cannot crowd the workspace page", func(t *testing.T) {
		f := newWorkspaceRunnerFixture(t)
		heartbeat := func() {
			t.Helper()
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(f.runner.Binding.MachineID)+"/heartbeat", f.runner.Redemption.Credential, map[string]any{"display_name": "Runner", "capacity": 8, "version": runnerupdate.MinimumSupportedVersion, "backend_isolation": f.runner.Redemption.BackendIsolation, "workspace_capabilities": workspacesession.Capabilities{Files: true, Diff: true, Exec: true}, "workspace_isolation": workspacesession.IsolationContainer, "capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.Hub.Now()}}), http.StatusOK)
		}
		ordinary := []tracker.NativeWorkItemID{f.issue.WorkItemID}
		for index := range claimapi.NativeClaimCandidatePageSize {
			ordinary = append(ordinary, f.Create(t, fmt.Sprintf("Ordinary item %03d", index)).WorkItemID)
		}
		heartbeat()
		session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
		item := tracker.NativeWorkItemID(f.item(t, session.ID))
		if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			for index, id := range append(ordinary, item) {
				entry, err := w.QueueEntry(t.Context(), f.Project.ID, id, string(f.Project.ID))
				if err != nil {
					return err
				}
				entry.Priority, entry.Rank = new(int64(0)), fmt.Sprintf("%05d", index)
				if err := w.PutQueueEntry(t.Context(), entry); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		request := tracker.NativeClaim{PolicyID: f.policy, MachineID: f.runner.Binding.MachineID, SessionID: hubapi.NewID("uncrowded-workspace"), TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}}
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
			query := claimapi.NativeTenantCandidateQuery(hubscope.NativeScope{Organization: f.Project.OrganizationID, Project: f.Project.ID}, request, "", f.Hub.Now())
			query.WorkspaceLane, query.Limit = false, claimapi.NativeClaimCandidatePageSize
			page, err := r.CandidatePage(t.Context(), query)
			if err != nil {
				return err
			}
			if len(page.Items) != claimapi.NativeClaimCandidatePageSize || slices.ContainsFunc(page.Items, func(value claimstore.Candidate) bool { return value.WorkItemID == item }) {
				t.Fatalf("ordinary claim population=%+v", page)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		heartbeat()
		preview := f.Hub.Request(t, http.MethodPost, f.Base+"/claims/preview", f.runner.Redemption.Credential, tracker.NativeCapacityPreview{NativeClaim: request, Limit: claimapi.NativeClaimCandidatePageSize})
		hubfixture.RequireStatus(t, preview, http.StatusOK)
		var page tracker.NativeCapacityPage
		hubfixture.Decode(t, preview, &page)
		if len(page.Items) != 1 || page.Items[0].WorkItemID != item {
			t.Fatalf("ordinary population displaced workspace preview: %+v", page)
		}
		hubfixture.RequireStatus(t, f.ordinaryClaim(t, "", hubapi.NewID("ordinary-poll")), http.StatusOK)
		response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential, request)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var lease tracker.NativeLease
		hubfixture.Decode(t, response, &lease)
		if lease.WorkItemID != item {
			t.Fatalf("ordinary poll displaced workspace claim: %+v", lease)
		}
	})

}

// requireTerminal makes a requested workspace require a terminal. A terminal
// request needs a hosted session to create, so the row is changed directly:
// what is under test is the runner side, not who may ask for one.
func (f *workspaceRunnerFixture) requireTerminal(t *testing.T, id string) {
	t.Helper()
	f.setRequires(t, id, []string{workspacesession.CapabilityFiles, workspacesession.CapabilityDiff, workspacesession.CapabilityTerminal})
}

func (f *workspaceRunnerFixture) setRequires(t *testing.T, id string, requires []string) {
	t.Helper()
	if _, err := f.Hub.Admin.ExecContext(t.Context(),
		`UPDATE workspace_sessions SET requires = $4 WHERE organization_id=$1 AND project_id=$2 AND id = $3`, f.Project.OrganizationID, f.Project.ID, id, requires); err != nil {
		t.Fatal(err)
	}
}

// reportRunner re-registers the fixture's machine with a capacity, surfaces
// and terminal isolation.
func (f *workspaceRunnerFixture) reportRunner(t *testing.T, capacity int, capabilities workspacesession.Capabilities, isolation string) {
	t.Helper()
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", f.runner.Redemption.Credential,
		map[string]any{"id": f.runner.Binding.MachineID, "hostname": "customer-host", "display_name": "Runner",
			"backend_isolation": f.runner.Redemption.BackendIsolation, "capacity": capacity, "version": "test", "workspace_capabilities": capabilities,
			"workspace_isolation": isolation}), http.StatusOK)
}

// A workspace that requires a terminal is served only by a runner whose
// terminal is confined at least as tightly as the organization configured, and
// that is checked at the claim, the bind and every heartbeat.
func TestWorkspaceTerminalIsolationIsEnforced(t *testing.T) {
	t.Parallel()
	withTerminal := workspacesession.Capabilities{Files: true, Diff: true, Terminal: true}

	t.Run("the claim gate skips a user-isolation runner", func(t *testing.T) {
		t.Parallel()
		f := newWorkspaceRunnerFixture(t)
		f.reportRunner(t, 8, withTerminal, workspacesession.IsolationUser)
		session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
		f.requireTerminal(t, session.ID)
		item := f.item(t, session.ID)
		response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential,
			tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID,
				SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
				Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}})
		if response.Code == http.StatusOK {
			t.Fatalf("a user-isolation runner claimed a terminal workspace in a container organization: %s", response.Body.String())
		}
		f.reportRunner(t, 8, withTerminal, workspacesession.IsolationContainer)
		f.claim(t, item)
	})

	for _, test := range []struct {
		name          string
		bindIsolation string
		beatIsolation string
		wantBind      int
		wantBeat      int
	}{
		{name: "a container bind and beat are accepted", bindIsolation: workspacesession.IsolationContainer,
			beatIsolation: workspacesession.IsolationContainer, wantBind: http.StatusOK, wantBeat: http.StatusOK},
		{name: "a beat that omits isolation keeps the bound level", bindIsolation: workspacesession.IsolationContainer,
			wantBind: http.StatusOK, wantBeat: http.StatusOK},
		{name: "a user bind is refused", bindIsolation: workspacesession.IsolationUser, wantBind: http.StatusForbidden},
		{name: "a bind reporting no isolation is refused", wantBind: http.StatusForbidden},
		{name: "a beat that switches to user is refused", bindIsolation: workspacesession.IsolationContainer,
			beatIsolation: workspacesession.IsolationUser, wantBind: http.StatusOK, wantBeat: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkspaceRunnerFixture(t)
			f.reportRunner(t, 8, withTerminal, workspacesession.IsolationContainer)
			session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			f.requireTerminal(t, session.ID)
			lease := f.claim(t, f.item(t, session.ID))
			identity := workspaceIdentity(lease)
			bind := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
				workspaceWorkerIdentity: identity, Capabilities: withTerminal, Isolation: test.bindIsolation})
			hubfixture.RequireStatus(t, bind, test.wantBind)
			if test.wantBind != http.StatusOK {
				if state := f.read(t, session.ID).State; state != workspacesession.StateRequested {
					t.Fatalf("a refused bind moved the workspace to %q", state)
				}
				return
			}
			beat := f.workerPost(t, session.ID, "heartbeat", workspaceHeartbeatRequest{
				workspaceWorkerIdentity: identity, State: workspacesession.StateReady,
				Capabilities: withTerminal, Isolation: test.beatIsolation})
			hubfixture.RequireStatus(t, beat, test.wantBeat)
			if isolation := f.read(t, session.ID).Isolation; isolation != workspacesession.IsolationContainer {
				t.Fatalf("stored isolation = %q, want container", isolation)
			}
		})
	}
}

// An unbind gives the runner's slot back in the same transaction, so a
// capacity-one runner can take its next job straight away rather than waiting
// out the lease TTL.
func TestWorkspaceUnbindReleasesTheLease(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{workspacesession.ReasonRunnerRestarted, workspacesession.ReasonClosedByActor, ""} {
		t.Run("reason "+reason, func(t *testing.T) {
			t.Parallel()
			f := newWorkspaceRunnerFixture(t)
			f.reportRunner(t, 1, workspaceTestCapabilities, workspacesession.IsolationContainer)
			bind, lease := f.bound(t)
			second := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			secondItem := f.item(t, second.ID)
			held := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.runner.Redemption.Credential,
				tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(secondItem), MachineID: f.runner.Binding.MachineID,
					SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
					Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}})
			if held.Code == http.StatusOK {
				t.Fatal("a capacity-one runner holding a workspace claimed a second one")
			}
			hubfixture.RequireStatus(t, f.workerPost(t, bind.Session.ID, "unbind", workspaceUnbindRequest{
				workspaceWorkerIdentity: workspaceIdentity(lease), Reason: reason}), http.StatusNoContent)
			if _, released := f.leaseWindow(t, lease.ID); !released {
				t.Fatal("the unbound workspace's lease was not released")
			}
			f.claim(t, secondItem)
		})
	}
}

// reportProviderCapacity gives the runner the provider report a real one sends
// on every heartbeat, and the capacity the claim path measures it against.
//
// The fixture's runner reports no provider account by default, which is what
// hid the defect below: a claim from a runner that reports nothing leaves the
// provider path before it can refuse anything.
func (f *workspaceRunnerFixture) reportProviderCapacity(t *testing.T, capacity int) {
	t.Helper()
	report := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "local",
		Models: []string{"gpt-6-astra"}, MaxConcurrent: 4, Availability: "available", ObservedAt: f.Hub.Now().UTC()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost,
		f.Base+"/machines/"+string(f.runner.Binding.MachineID)+"/heartbeat", f.runner.Redemption.Credential,
		map[string]any{"display_name": "Runner", "capacity": capacity, "version": "test", "backend_isolation": f.runner.Redemption.BackendIsolation,
			"provider_reports": []providercapacity.Report{report}}), http.StatusOK)
}

// reservations counts the provider reservations written against a lease.
func (f workspaceFixture) reservations(t *testing.T, lease tracker.LeaseID) int {
	t.Helper()
	rows := 0
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.ProviderReservation(t.Context(), lease)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err == nil {
			rows = 1
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestWorkspaceClaimTakesCapacityNotAProviderReservation is the September 12
// fourth dogfood run's first observation. The runner's workspace lane was
// running and was being offered workspace items, and every claim it made was
// refused 409 provider_incompatible, "Work item needs local model selection
// before a provider reservation can be claimed".
//
// A workspace session serves files over the relay and runs no model. The workspace session contract
// gives its claim one slot of the runner's capacity and a workspace lease
// with its own fencing token, and says nothing about a provider reservation,
// so the provider path is not this claim's to walk.
func TestWorkspaceClaimTakesCapacityNotAProviderReservation(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	// One slot, and a Codex account reported the way a real runner reports it.
	// The report is the whole precondition: it is what made the hub look for a
	// model selection the lane has no reason to carry.
	f.reportProviderCapacity(t, 1)

	session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
	item := f.item(t, session.ID)

	// f.claim sends what hubclient.WorkspaceClaimer sends: the workspace
	// capability, and no provider candidates.
	lease := f.claim(t, item)
	if string(lease.WorkItemID) != item {
		t.Fatalf("the workspace lane claimed %q, want the workspace item %q", lease.WorkItemID, item)
	}
	if lease.FencingToken <= 0 {
		t.Fatalf("the workspace claim returned fencing token %d, want a real one", lease.FencingToken)
	}
	if lease.ProviderReservation != nil {
		t.Fatalf("the workspace claim carried a provider reservation %+v, want none", lease.ProviderReservation)
	}
	if rows := f.reservations(t, lease.ID); rows != 0 {
		t.Fatalf("the workspace claim wrote %d provider reservations, want 0", rows)
	}

	// The slot is genuinely taken. A second workspace, eligible in every other
	// way, is refused by capacity and by nothing else: two claims cannot both
	// be admitted against one remaining slot.
	second := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
	failure := hubfixture.RequireCode(t, f.Hub.Request(t, http.MethodPost, f.Base+"/claims",
		f.runner.Redemption.Credential, tracker.NativeClaim{PolicyID: f.policy,
			WorkItemID: tracker.NativeWorkItemID(f.item(t, second.ID)), MachineID: f.runner.Binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}}),
		http.StatusConflict, "runner_capacity")
	if failure.Message == "" {
		t.Fatal("the capacity refusal carried no message")
	}

	// The issue lane is unchanged by any of this: a workspace item is not
	// project work, with or without a provider report in play.
	if claimed := f.ordinaryClaim(t, item, "ordinary-workspace-item"); claimed.Code == http.StatusOK {
		t.Fatalf("the issue lane claimed the workspace item: %s", claimed.Body.String())
	}
}

// TestWorkspaceCloseEndsItsDispatchItem is the fourth run's second
// observation: closing a workspace left its work item in Todo and
// dispatchable, so the board carried a row that looked like outstanding work
// and was not. Closing now moves the item to a terminal state, the way
// closeCoordinatorItem does for a coordinator item.
func TestWorkspaceCloseEndsItsDispatchItem(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRunnerFixture(t)
	for _, test := range []struct {
		name  string
		close func(t *testing.T, session workspacesession.Session)
	}{
		{
			name: "an owner deleting a workspace ends its item",
			close: func(t *testing.T, session workspacesession.Session) {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodDelete,
					f.Base+"/workspaces/"+session.ID, f.Token, nil), http.StatusNoContent)
			},
		},
		{
			name: "a workspace that fails ends its item too",
			close: func(t *testing.T, session workspacesession.Session) {
				lease := f.claim(t, f.item(t, session.ID))
				hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
					workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities,
					Isolation: workspacesession.IsolationContainer}), http.StatusOK)
				hubfixture.RequireStatus(t, f.workerPost(t, session.ID, "unbind", workspaceUnbindRequest{
					workspaceWorkerIdentity: workspaceIdentity(lease),
					Reason:                  workspacesession.ReasonRunnerRestarted}), http.StatusNoContent)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := f.opened(t, f.Token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
			item := f.item(t, session.ID)
			issue := hubfixture.ReadWorkItem(t, f.Native, tracker.NativeWorkItemID(item), "")
			if issue.Terminal {
				t.Fatalf("the workspace item opened terminal in %q", issue.State)
			}
			test.close(t, session)
			if !f.itemClosed(t, session.ID) {
				t.Fatal("closing the workspace left the association open")
			}
			closed := hubfixture.ReadWorkItem(t, f.Native, tracker.NativeWorkItemID(item), "")
			if !closed.Terminal {
				t.Fatalf("the workspace item stayed in %q, want a terminal state", closed.State)
			}
			// Terminal is what a person reading the board sees; the candidate
			// query reads dispatchable. Neither lane reaches it again.
			if claimed := f.ordinaryClaim(t, item, hubapi.NewID("ordinary")); claimed.Code == http.StatusOK {
				t.Fatalf("the issue lane claimed a closed workspace item: %s", claimed.Body.String())
			}
			if claimed := f.Hub.Request(t, http.MethodPost, f.Base+"/claims",
				f.runner.Redemption.Credential, tracker.NativeClaim{PolicyID: f.policy,
					WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.Binding.MachineID,
					SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
					Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability},
				}); claimed.Code == http.StatusOK {
				t.Fatalf("the workspace lane claimed a closed workspace item: %s", claimed.Body.String())
			}
		})
	}
}

type workspaceWorkerIdentity = workspacehub.WorkerIdentity
type workspaceBindResponse = workspacehub.BindResponse
type workspaceHeartbeatResponse = workspacehub.HeartbeatResponse
type workspaceBindRequest struct {
	workspaceWorkerIdentity
	Capabilities workspacesession.Capabilities `json:"capabilities"`
	Isolation    string                        `json:"isolation,omitempty"`
}

type workspaceHeartbeatRequest struct {
	workspaceWorkerIdentity
	State           string                        `json:"state,omitempty"`
	Reason          string                        `json:"reason,omitempty"`
	HeadSHA         string                        `json:"head_sha,omitempty"`
	Capabilities    workspacesession.Capabilities `json:"capabilities"`
	Isolation       string                        `json:"isolation,omitempty"`
	Worktree        string                        `json:"worktree,omitempty"`
	WorktreePath    string                        `json:"worktree_path,omitempty"`
	MachineHostname string                        `json:"machine_hostname,omitempty"`
}

type workspaceUnbindRequest struct {
	workspaceWorkerIdentity
	Reason string `json:"reason"`
}
