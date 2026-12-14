package runnerfleet_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerAllowedWorkflowFilter(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
	r.Enroll(t)
	r.ReportCapacity(t)
	routing := runnerauth.RoutingChange{ExpectedRevision: 1, Routing: runnerauth.Routing{DisplayName: "Runner", State: "active", CapacityLimit: 2, ProjectIDs: []tracker.ProjectID{f.Project.ID}}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, r.IdentityPath()+"/routing", hubfixture.AdminToken, routing), http.StatusOK)
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	f.Create(t, "earlier todo")
	rework := f.Create(t, "eligible rework")

	setSelectionFixtureState(t, f, rework.WorkItemID, "Rework")
	claim := tracker.NativeClaim{PolicyID: hubfixture.Policy().ID, MachineID: r.Binding.MachineID, SessionID: "rework-only", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}, WorkflowStates: []string{" Rework "}}
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", r.Redemption.Credential, claim)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	if lease.WorkItemID != rework.WorkItemID {
		t.Fatalf("rework claim = %#v", lease)
	}
}

func readSelectionFixtureWorkItem(t *testing.T, f hubfixture.Native, item tracker.NativeWorkItemID) tracker.NativeIssue {
	t.Helper()
	f.Hub.RefreshBoard(t, f.Project.OrganizationID)
	response := f.Request(t, http.MethodGet, f.Base+"/work-items/"+string(item), nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	return issue
}

func setSelectionFixtureState(t *testing.T, f hubfixture.Native, item tracker.NativeWorkItemID, state string) tracker.NativeIssue {
	t.Helper()
	snapshot := readSelectionFixtureWorkItem(t, f, item)
	var updated corestore.WorkItem
	if err := f.Hub.Config.TenantRepository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), f.Project.ID, item)
		if err != nil {
			return err
		}
		project, err := w.ProjectRecord(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(project.States, func(candidate tracker.NativeState) bool { return candidate.Name == state }) {
			project.States = append(project.States, tracker.NativeState{Name: state, Dispatchable: state != "Done", Terminal: state == "Done"})
			if _, err := w.UpdateProjectRecord(t.Context(), project); err != nil {
				return err
			}
		}
		row.WorkflowStateName, snapshot.State = &state, state
		queue, err := w.QueueEntry(t.Context(), f.Project.ID, item, string(f.Project.ID))
		if err != nil {
			return err
		}
		queue.State = state
		if err := w.PutQueueEntry(t.Context(), queue); err != nil {
			return err
		}
		updated, err = w.UpdateWorkItem(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot.Revision, snapshot.UpdatedAt, snapshot.LastActivityAt = tracker.Revision(updated.Revision), updated.NativeUpdatedAt, updated.LastActivityAt
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	version, err := eventstore.NewContent(f.Hub.Config.RunDetails).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, WorkItemID: item, RecordID: string(item), Revision: updated.Revision}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Hub.Config.TenantRepository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateCollaborationVersion(t.Context(), version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return snapshot
}
