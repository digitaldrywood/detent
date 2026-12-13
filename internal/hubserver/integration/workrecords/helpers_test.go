package workrecords_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	workItemRecordBody  = "## Acceptance criteria\nThe issue is served.\n## Must not break\nOther tenants.\n## How we know it worked\nRead the issue."
	reporterBugSections = "## Steps to reproduce\nOpen the app and save.\n## Expected\nThe change saves.\n## Actual\nThe change disappears.\n## Where\nSettings screen.\n## Environment\nFirefox on Linux, build example."
)

type memoryRunDetails struct {
	mu         sync.Mutex
	data       map[string][]byte
	uploads    int
	reads      int
	fail       bool
	failErr    error
	afterStore func(attachment.ArchiveReference)
	beforeRead func(context.Context) error
}

func (m *memoryRunDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	m.mu.Lock()
	if m.fail {
		err := m.failErr
		m.mu.Unlock()
		if err != nil {
			return attachment.ArchiveReference{}, err
		}
		return attachment.ArchiveReference{}, errors.New("upload unavailable")
	}
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	if _, ok := m.data[ref.Key]; !ok {
		m.uploads++
	}
	m.data[ref.Key] = bytes.Clone(data)
	after := m.afterStore
	m.mu.Unlock()
	if after != nil {
		after(ref)
	}
	return ref, nil
}

func (m *memoryRunDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	m.mu.Lock()
	before := m.beforeRead
	m.mu.Unlock()
	if before != nil {
		if err := before(ctx); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	m.reads++
	raw, ok := m.data[ref.Key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(raw), nil
}

func (m *memoryRunDetails) uploadCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uploads
}

func (m *memoryRunDetails) setFail(fail bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = fail
}

func (m *memoryRunDetails) setBeforeRead(fn func(context.Context) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.beforeRead = fn
}

func (m *memoryRunDetails) setAfterStore(fn func(attachment.ArchiveReference)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.afterStore = fn
}

func (m *memoryRunDetails) resetHooks() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fail = false
	m.beforeRead = nil
	m.afterStore = nil
}

func humanWorkflowFixtureStates() []tracker.NativeState {
	states := hubfixture.States()
	states[2].Transitions = append(states[2].Transitions, "Rework", "Cancelled", "Blocked")
	states[0].Transitions = append(states[0].Transitions, "Rework", "Cancelled", "Blocked", "Todo")
	return append(states,
		tracker.NativeState{Name: "Blocked", Transitions: []string{"Todo", "Cancelled"}},
		tracker.NativeState{Name: "Rework", Dispatchable: true, Transitions: []string{"Todo", "Cancelled"}},
		tracker.NativeState{Name: "Cancelled", Terminal: true, Transitions: []string{"Todo"}},
	)
}

func configureHumanWorkflowProject(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, project tracker.ProjectID) {
	t.Helper()
	var original projectstore.Record
	if err := h.Repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		original, err = r.ProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	record := original
	record.States = append(slices.Clone(original.States), tracker.NativeState{Name: "Needs input", Transitions: []string{"Todo", "Cancelled"}})
	for i := range record.States {
		if record.States[i].Name == "Backlog" {
			record.States[i].Transitions = append(slices.Clone(record.States[i].Transitions), "Blocked", "Needs input")
		}
	}
	record.States = hubrecords.NativeTriageStates(record.States)
	record.Core.WorkflowSource, record.Core.WorkflowSourceRevision = "detent.yaml", strings.Repeat("a", 40)
	descriptor := hubfixture.Policy()
	descriptor.Workflow = &policy.Workflow{Source: "detent.yaml", Revision: strings.Repeat("a", 40), States: slices.Clone(record.States)}
	descriptor.Configuration = &policy.Configuration{Behavior: json.RawMessage(`{"BacklogAdmission":{"Sources":{"States":["Backlog"]},"TargetState":"Todo"}}`), Prompt: "Follow the approved workflow"}
	descriptor = descriptor.WithID()
	approved, err := eventstore.NewContent(h.Config.RunDetails).PrepareProjectPolicy(t.Context(), organization, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	approved.ProjectID, approved.ApprovedBy, approved.ApprovedAt = project, "credential_owner", h.Now()
	var previousApproval policystore.Revision
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		previous, err := w.ProjectPolicy(t.Context(), project)
		if err != nil {
			return err
		}
		previousApproval = previous
		if _, err := w.UpdateProjectRecord(t.Context(), record); err != nil {
			return err
		}
		return w.ApproveProjectPolicy(t.Context(), approved, previous.PolicyID)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if err := h.Repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
			current, err := w.ProjectRecord(ctx, project)
			if err != nil {
				return err
			}
			current.Core.WorkflowSource, current.Core.WorkflowSourceRevision = original.Core.WorkflowSource, original.Core.WorkflowSourceRevision
			current.States = original.States
			if _, err := w.UpdateProjectRecord(ctx, current); err != nil {
				return err
			}
			return w.ApproveProjectPolicy(ctx, previousApproval, approved.PolicyID)
		}); err != nil {
			t.Error(err)
		}
	})
}

func claimNativeAttempt(t *testing.T, f hubfixture.Native, worker, hostname, session string, item tracker.NativeWorkItemID, policyIDs ...string) tracker.NativeLease {
	t.Helper()
	machine := tracker.MachineID(hostname)
	if runner, ok := f.Runners[worker]; ok && runner.Identity.MachineID != "" {
		machine = runner.Identity.MachineID
	}
	report := map[string]any{"id": machine, "hostname": hostname, "display_name": "Example runner", "version": "test", "capacity": 1, "backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Hub.Now()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(machine)+"/heartbeat", worker, report), http.StatusOK)
	policyID := hubfixture.Policy().ID
	if len(policyIDs) > 0 && policyIDs[0] != "" {
		policyID = policyIDs[0]
	}
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{
		PolicyID: policyID, WorkItemID: item, MachineID: machine, SessionID: session, TTLSeconds: 90,
		ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func setFixtureStates(t *testing.T, f hubfixture.Native, states []tracker.NativeState) {
	t.Helper()
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		record.States = states
		_, err = w.UpdateProjectRecord(t.Context(), record)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func readAttemptRecord(t *testing.T, f hubfixture.Native, id string) leasestore.Attempt {
	t.Helper()
	var row leasestore.Attempt
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		row, err = r.Attempt(t.Context(), id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

func readReferencedRun(t *testing.T, f hubfixture.Native, attempt string) hubrecords.StoredRun {
	t.Helper()
	row := readAttemptRecord(t, f, attempt)
	var eventRow eventstore.Event
	var archive artifactstore.ArchiveObject
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		eventRow, err = r.LatestRunEvent(t.Context(), f.Project.ID, attempt)
		if err != nil {
			return err
		}
		reader, ok := r.(hubrecords.AttemptArchiveReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		archive, err = reader.ArchiveObjectByKey(t.Context(), row.PayloadObjectKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	event, err := eventstore.NewContent(f.Hub.Config.RunDetails).Event(t.Context(), eventRow)
	if err != nil {
		t.Fatal(err)
	}
	if event.Data.Run == nil {
		t.Fatal("attempt history missing run payload")
	}
	run := *event.Data.Run
	detail := hubrecords.NewRunDetailReference(archive.Reference, string(f.Project.OrganizationID), hubrecords.RunDetailEntry(run))
	detail.ObjectKey = row.PayloadObjectKey
	return hubrecords.StoredRun{NativeRunData: run, Detail: detail}
}
