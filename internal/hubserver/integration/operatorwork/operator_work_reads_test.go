package operatorwork_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type readsCountingDetails struct {
	mu       sync.Mutex
	data     map[string][]byte
	keyReads map[string]int
}

func (d *readsCountingDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.data == nil {
		d.data = make(map[string][]byte)
	}
	d.data[ref.Key] = bytes.Clone(data)
	return ref, nil
}

func (d *readsCountingDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.keyReads != nil {
		d.keyReads[ref.Key]++
	}
	data, ok := d.data[ref.Key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

type readsAttemptFixture struct {
	hubfixture.Native
	worker  string
	issue   tracker.NativeIssue
	policy  string
	lease   tracker.NativeLease
	attempt string
	run     string
}

func readsClaimAttempt(t *testing.T, f hubfixture.Native) *readsAttemptFixture {
	t.Helper()
	fixture := &readsAttemptFixture{Native: f}
	policy := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", policy)
	fixture.policy = policy.ID
	fixture.issue = f.Create(t, "diff-work")
	r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.Enroll(t)
	r.ReportCapacity(t)
	fixture.worker = r.Redemption.Credential
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", fixture.worker,
		tracker.NativeClaim{PolicyID: fixture.policy, WorkItemID: fixture.issue.WorkItemID, MachineID: r.Binding.MachineID, SessionID: hubapi.NewID("session"),
			TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &fixture.lease)
	fixture.attempt = hubapi.NewID("attempt")
	fixture.run = hubapi.NewID("run")
	return fixture
}

func (f *readsAttemptFixture) event(t *testing.T, kind string, sequence int64, outcome string) {
	t.Helper()
	event := tracker.NativeRunEvent{
		Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("event")}, Type: kind, SchemaVersion: 1,
		Data: tracker.NativeRunData{Sequence: sequence, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"},
			LeaseID: f.lease.ID, FencingToken: f.lease.FencingToken, RunID: f.run, AttemptID: f.attempt, PolicyID: f.policy, Outcome: outcome},
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost,
		f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/events", f.worker, event), http.StatusOK)
}

func TestOperatorWorkRunsHydrateEachListedAttemptOnce(t *testing.T) {
	t.Parallel()
	details := &readsCountingDetails{}
	f := readsClaimAttempt(t, hubfixture.NewDefaultNative(t, hubfixture.Config{RunDetails: details}))
	runAttempt := func(f *readsAttemptFixture, reclaim bool) string {
		t.Helper()
		if reclaim {
			response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", f.worker, tracker.NativeClaim{PolicyID: f.policy, WorkItemID: f.issue.WorkItemID, MachineID: f.lease.MachineID, SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration"}})
			hubfixture.RequireStatus(t, response, http.StatusOK)
			hubfixture.Decode(t, response, &f.lease)
			f.attempt, f.run = hubapi.NewID("attempt"), hubapi.NewID("run")
		}
		f.event(t, "run.started", 1, "")
		f.event(t, "run.finished", 2, "failed")
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(f.lease.ID)+"/release", f.worker, tracker.NativeLeaseMutation{FencingToken: f.lease.FencingToken, Reason: "failed"}), http.StatusNoContent)
		return f.attempt
	}
	attempts := []string{runAttempt(f, false), runAttempt(f, true), runAttempt(f, true)}
	payloads := map[string]string{}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		for _, id := range attempts {
			attempt, err := r.Attempt(t.Context(), id)
			if err != nil {
				return err
			}
			payloads[id] = attempt.PayloadObjectKey
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	list := func() ([]string, map[string]int) {
		t.Helper()
		details.mu.Lock()
		details.keyReads = map[string]int{}
		details.mu.Unlock()
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/attempts?view=blockers&limit=2", f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page tracker.Page[tracker.NativeAttempt]
		hubfixture.Decode(t, response, &page)
		details.mu.Lock()
		reads := details.keyReads
		details.keyReads = nil
		details.mu.Unlock()
		returned := make([]string, 0, len(page.Items))
		for _, attempt := range page.Items {
			returned = append(returned, attempt.AttemptID)
		}
		return returned, reads
	}
	check := func(label string, want []string) {
		t.Helper()
		returned, reads := list()
		if !slices.Equal(returned, want) || len(want) != 2 || want[0] == want[1] || !slices.Contains(attempts, want[0]) || !slices.Contains(attempts, want[1]) {
			t.Fatalf("%s returned attempts=%v want two distinct of %v", label, returned, attempts)
		}
		for _, id := range attempts {
			expected := 0
			if slices.Contains(returned, id) {
				expected = 1
			}
			if reads[payloads[id]] != expected {
				t.Fatalf("%s attempt %s payload hydrations=%d want %d", label, id, reads[payloads[id]], expected)
			}
		}
	}
	returned, _ := list()
	check("first page", returned)
	for index := range 24 {
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("excluded-history-%d", index)}, Body: "Excluded history comment"}), http.StatusOK)
	}
	other := readsClaimAttempt(t, hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "runs-second"))
	runAttempt(other, false)
	runAttempt(other, true)
	check("after excluded history and a second project's attempts", returned)
}
