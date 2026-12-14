package hubserver

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

// Action runs end to end: the row that exists before
// the process, the refusals that stop a command reaching a worktree it must
// not touch, the reads a person comes back to, and the runner report that
// records a run nobody asked for.

// execWorkspace opens a workspace and binds it with the exec surface, which is
// the only kind of workspace a run may be queued on.
func (f actionFixture) execWorkspace(t *testing.T) string {
	t.Helper()
	session, lease := f.requested(t)
	requireNativeStatus(t, f.workerPost(t, session.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: execCapabilities,
		Isolation: workspacesession.IsolationContainer}), http.StatusOK)
	return session.ID
}

// postRun sends one POST /actions/:action/runs with its own idempotency key.
func (f actionFixture) postRun(t *testing.T, actionID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("runkey")}
	maps.Copy(filled, body)
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/actions/"+actionID+"/runs", f.token, filled)
}

func (f actionFixture) queueRun(t *testing.T, actionID, workspaceID string) string {
	t.Helper()
	response := f.postRun(t, actionID, map[string]any{"workspace_id": workspaceID})
	requireNativeStatus(t, response, http.StatusAccepted)
	var receipt projectActionRunReceipt
	decodeHubResponse(t, response, &receipt)
	return receipt.RunID
}

func (f actionFixture) readRun(t *testing.T, actionID, runID string) workspacesession.Run {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodGet,
		f.base+"/actions/"+actionID+"/runs/"+runID, f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var run workspacesession.Run
	decodeHubResponse(t, response, &run)
	return run
}

func TestCreatesWorktree(t *testing.T) {
	t.Parallel()
	exec := execCapabilities
	plain := workspaceTestCapabilities
	fresh := workspaceCheckout{Worktree: workspacesession.WorktreeFresh}
	retained := workspaceCheckout{Worktree: workspacesession.WorktreeRetained}
	tests := []struct {
		name     string
		record   workspaceRecord
		checkout workspaceCheckout
		want     bool
	}{
		{name: "fresh writable worktree on an exec runner", record: workspaceRecord{State: workspacesession.StateStarting, Capabilities: &exec}, checkout: fresh, want: true},
		{name: "retained worktree", record: workspaceRecord{State: workspacesession.StateStarting, Capabilities: &exec}, checkout: retained},
		{name: "re-bind after a hub restart", record: workspaceRecord{State: workspacesession.StateReady, Capabilities: &exec}, checkout: fresh},
		{name: "read-only workspace", record: workspaceRecord{State: workspacesession.StateStarting, ReadOnly: true, Capabilities: &exec}, checkout: fresh},
		{name: "runner without exec", record: workspaceRecord{State: workspacesession.StateStarting, Capabilities: &plain}, checkout: fresh},
		{name: "no reported capabilities", record: workspaceRecord{State: workspacesession.StateStarting}, checkout: fresh},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := createsWorktree(test.record, test.checkout); got != test.want {
				t.Fatalf("createsWorktree = %v, want %v", got, test.want)
			}
		})
	}
}

// A run the runner started itself has no stream, so nothing in the relay ends
// it: the sweep is its whole recovery path, and it must fail exactly the runs
// whose workspace is gone.
func TestProjectActionRunSweepEndsRunsOfEndedWorkspaces(t *testing.T) {
	t.Parallel()
	f := newActionFixture(t)
	action := f.authored(t, map[string]any{"name": "Install", "command": "npm install",
		"run_on_worktree_creation": true})

	// Two workspaces, one run reported running on each. One workspace then
	// ends; the other stays ready.
	ended, endedLease := f.requested(t)
	requireNativeStatus(t, f.workerPost(t, ended.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: workspaceIdentity(endedLease), Capabilities: execCapabilities,
		Isolation: workspacesession.IsolationContainer}), http.StatusOK)
	alive, aliveLease := f.requested(t)
	requireNativeStatus(t, f.workerPost(t, alive.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: workspaceIdentity(aliveLease), Capabilities: execCapabilities,
		Isolation: workspacesession.IsolationContainer}), http.StatusOK)

	orphan := f.reportRun(t, ended.ID, endedLease, action.ID)
	live := f.reportRun(t, alive.ID, aliveLease, action.ID)

	// The runner's next report never arrives -- it crashed, or the hub
	// restarted, or the report was refused and not retried -- and the
	// workspace ends. Nothing but the sweep can end this run.
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodDelete,
		f.base+"/workspaces/"+ended.ID, f.token, nil), http.StatusNoContent)
	if before := f.readRun(t, action.ID, orphan); before.Status != workspacesession.RunRunning {
		t.Fatalf("run = %#v, want it still running before the sweep", before)
	}

	f.service.workspaces.sweepActionRuns(t.Context())

	swept := f.readRun(t, action.ID, orphan)
	if swept.Status != workspacesession.RunFailed || swept.Reason != workspacesession.RunReasonWorkspaceEnd {
		t.Fatalf("run = %#v, want failed with workspace_closed", swept)
	}
	if swept.FinishedAt == nil || swept.ExitCode != nil {
		t.Fatalf("run = %#v, want a finish time and no exit code", swept)
	}

	// The negative half, and the reason the predicate is the workspace's state
	// rather than a run's age: a long test run on a healthy workspace is
	// indistinguishable from a stuck row by age alone.
	if untouched := f.readRun(t, action.ID, live); untouched.Status != workspacesession.RunRunning {
		t.Fatalf("run = %#v, want a run on a ready workspace left alone", untouched)
	}

	t.Run("a second sweep leaves the failed run alone", func(t *testing.T) {
		before := f.readRun(t, action.ID, orphan)
		f.service.workspaces.sweepActionRuns(t.Context())
		after := f.readRun(t, action.ID, orphan)
		if after.Revision != before.Revision || after.UpdatedAt != before.UpdatedAt {
			t.Fatalf("run = %#v, want the terminal row untouched at revision %d", after, before.Revision)
		}
	})

	t.Run("a run still queued when its workspace ended is failed too", func(t *testing.T) {
		// A queued run of an ended workspace can never start: the row would
		// otherwise sit queued for ever, which reads as "waiting".
		workspace := f.execWorkspace(t)
		run := f.queueRun(t, action.ID, workspace)
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodDelete,
			f.base+"/workspaces/"+workspace, f.token, nil), http.StatusNoContent)
		f.service.workspaces.sweepActionRuns(t.Context())
		failed := f.readRun(t, action.ID, run)
		if failed.Status != workspacesession.RunFailed || failed.Reason != workspacesession.RunReasonWorkspaceEnd {
			t.Fatalf("run = %#v, want failed with workspace_closed", failed)
		}
		// A finished_at with no started_at would read as a run of negative
		// length, so the sweep stamps both.
		if failed.StartedAt == nil || failed.FinishedAt == nil {
			t.Fatalf("run = %#v, want both timestamps stamped", failed)
		}
	})
}

// reportRun records one running run through the worker endpoint, the way a
// runner reports a run it started itself, and returns its id.
func (f actionFixture) reportRun(t *testing.T, workspaceID string, lease tracker.NativeLease, actionID string) string {
	t.Helper()
	started := f.at(t)
	response := f.workerPost(t, workspaceID, "action-runs", workspaceActionRunReport{
		WorkspaceIdentity: workspaceIdentity(lease), ActionID: actionID,
		Status: workspacesession.RunRunning, StartedAt: &started})
	requireNativeStatus(t, response, http.StatusOK)
	var run workspacesession.Run
	decodeHubResponse(t, response, &run)
	return run.ID
}

// at reads the hub's own clock, so a timestamp a test sends is one the hub
// would accept rather than whatever the wall clock says.
func (f actionFixture) at(t *testing.T) time.Time {
	t.Helper()
	now, err := f.service.database.currentTime()
	if err != nil {
		t.Fatal(err)
	}
	return now
}

// forwardRunStatus is the whole lifecycle rule, so it is a table rather than a
// sequence of endpoint calls: a run that already failed because its stream
// closed must never be rewritten as succeeded.
func TestForwardRunStatus(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		from, to string
		want     bool
	}{
		{workspacesession.RunQueued, workspacesession.RunRunning, true},
		{workspacesession.RunQueued, workspacesession.RunSucceeded, true},
		{workspacesession.RunQueued, workspacesession.RunFailed, true},
		{workspacesession.RunQueued, workspacesession.RunQueued, true},
		{workspacesession.RunRunning, workspacesession.RunRunning, true},
		{workspacesession.RunRunning, workspacesession.RunSucceeded, true},
		{workspacesession.RunRunning, workspacesession.RunFailed, true},
		{workspacesession.RunRunning, workspacesession.RunQueued, false},
		{workspacesession.RunSucceeded, workspacesession.RunFailed, false},
		{workspacesession.RunSucceeded, workspacesession.RunSucceeded, false},
		{workspacesession.RunFailed, workspacesession.RunSucceeded, false},
		{workspacesession.RunRunning, "started", false},
	} {
		t.Run(test.from+" to "+test.to+" is "+strconv.FormatBool(test.want), func(t *testing.T) {
			if got := forwardRunStatus(test.from, test.to); got != test.want {
				t.Fatalf("forwardRunStatus(%q, %q) = %v, want %v", test.from, test.to, got, test.want)
			}
		})
	}
}
