package workrecords_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const runDetailReferenceCount = "SELECT count(*) FROM archive_objects o WHERE o.organization_id=$1 AND NOT EXISTS (SELECT 1 FROM archive_object_owners w WHERE w.organization_id=o.organization_id AND w.archive_id=o.id AND w.owner_kind='native-command')"

func TestNativeRunDetailUploadFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		failure  string
		sequence int64
		status   int
	}{
		{"upload unavailable", 1, http.StatusServiceUnavailable},
		{"upload unavailable", 2, http.StatusServiceUnavailable},
		{"upload unavailable", 3, http.StatusServiceUnavailable},
		{"verification unavailable", 1, http.StatusServiceUnavailable},
		{"verification unavailable", 2, http.StatusServiceUnavailable},
		{"verification unavailable", 3, http.StatusServiceUnavailable},
		{"verification mismatch", 1, http.StatusInternalServerError},
		{"verification mismatch", 2, http.StatusInternalServerError},
		{"verification mismatch", 3, http.StatusInternalServerError},
	} {
		t.Run(fmt.Sprintf("%s/sequence=%d", test.failure, test.sequence), func(t *testing.T) {
			store := &memoryRunDetails{}
			f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store}))
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "upload failure")
			worker := f.Worker(t, "worker")
			lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
			start := hubfixture.StartedEvent(lease)
			checkpoint := start
			checkpoint.Type, checkpoint.IdempotencyKey, checkpoint.Data.Sequence, checkpoint.Data.Handoff = "run.checkpointed", "checkpoint", 2, hubfixture.Checkpoint()
			finish := start
			finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "finish", 3, "succeeded"
			events := []tracker.NativeRunEvent{start, checkpoint, finish}
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
			for _, event := range events[:test.sequence-1] {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), http.StatusOK)
			}
			type durableState struct {
				present                           bool
				sequence                          int64
				status                            string
				usage, objects, commands, history int64
			}
			read := func() durableState {
				t.Helper()
				var state durableState
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					row, err := r.Attempt(t.Context(), start.Data.AttemptID)
					if err != nil && !errors.Is(err, corestore.ErrNotFound) {
						return err
					}
					state.present = err == nil
					if state.present {
						state.sequence, state.status = row.Sequence, row.Status
					}
					state.usage, err = r.CollaborationBytes(t.Context())
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if err := f.Hub.Admin.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM archive_objects WHERE organization_id=$1),(SELECT count(*) FROM native_command_states WHERE organization_id=$1),(SELECT count(*) FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3)`, f.Project.OrganizationID, f.Project.ID, issue.WorkItemID).Scan(&state.objects, &state.commands, &state.history); err != nil {
					t.Fatal(err)
				}
				return state
			}
			before := read()
			switch test.failure {
			case "upload unavailable":
				store.setFail(true)
			case "verification unavailable":
				store.setBeforeRead(func(context.Context) error { return errors.New("read unavailable") })
			case "verification mismatch":
				store.setAfterStore(func(ref attachment.ArchiveReference) {
					store.mu.Lock()
					defer store.mu.Unlock()
					store.data[ref.Key] = []byte("different payload")
				})
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, events[test.sequence-1]), test.status)
			if after := read(); after != before {
				t.Fatalf("unverified storage advanced durable publication: before=%+v after=%+v", before, after)
			}
			store.resetHooks()
			for _, event := range events[test.sequence-1:] {
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), http.StatusOK)
				stored := readReferencedRun(t, f, event.Data.AttemptID)
				if stored.Detail == nil || stored.Detail.ObjectKey == "" || stored.Sequence != event.Data.Sequence {
					t.Fatalf("restored storage lost readable reference: %+v", stored)
				}
			}
			after, uploads := read(), store.uploadCount()
			if !after.present || after.sequence != 3 || after.status != "succeeded" || after.objects <= before.objects || after.history <= before.history {
				t.Fatalf("restored storage lost ordered run publication: before=%+v after=%+v", before, after)
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, finish), http.StatusOK)
			if replay := read(); replay != after || store.uploadCount() != uploads {
				t.Fatalf("replay changed restored publication: before=%+v after=%+v uploads=%d want=%d", after, replay, store.uploadCount(), uploads)
			}
		})
	}
}

func TestNativeRunDetailAdmission(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		released       bool
		expired        bool
		sequence       int64
		cancelled      bool
		body           string
		status         int
		duringUpload   bool
		replay         bool
		batchGap       bool
		repeatedFinish bool
		reversed       bool
	}{
		{name: "repeated conflicting finish after ordered start", repeatedFinish: true, sequence: 1, status: http.StatusConflict},
		{name: "repeated finish with reversed usage interval", reversed: true, sequence: 2, status: http.StatusUnprocessableEntity},
		{name: "lease expires during upload", duringUpload: true, sequence: 2, status: http.StatusConflict},
		{name: "expired durable replay", expired: true, replay: true, status: http.StatusOK},
		{name: "released durable replay", released: true, replay: true, status: http.StatusOK},
		{name: "batch sequence gap", batchGap: true, sequence: 4, status: http.StatusConflict},
		{name: "expired checkpoint", expired: true, sequence: 2, status: http.StatusConflict},
		{name: "released checkpoint", released: true, sequence: 2, status: http.StatusConflict},
		{name: "skipped sequence", sequence: 3, status: http.StatusConflict},
		{name: "changed replay", sequence: 1, status: http.StatusConflict},
		{name: "released cancellation with content", released: true, cancelled: true, sequence: 2, body: "unowned completion", status: http.StatusConflict},
		{name: "released cancellation acknowledgment", released: true, cancelled: true, sequence: 2, status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &memoryRunDetails{}
			var clockMu sync.Mutex
			now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			setNow := func(next time.Time) {
				clockMu.Lock()
				defer clockMu.Unlock()
				now = next
			}
			f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store, Clock: clock}))
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "work")
			worker := f.Worker(t, "worker")
			lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
			event := hubfixture.StartedEvent(lease)
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
			var initialReferences int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), runDetailReferenceCount, f.Project.OrganizationID).Scan(&initialReferences); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), http.StatusOK)
			if test.repeatedFinish {
				plans := hostedplans.PilotPlans()
				limited := hostedplans.NormalizePlan(plans.Plans[0])
				limited.ID, limited.Allowances = "run_detail_limit", maps.Clone(limited.Allowances)
				limited.Allowances["collaboration_bytes"] = 1
				plan := billingstore.Plan{
					OrganizationID:  f.Project.OrganizationID,
					PlanReference:   billingstore.PlanReference{ID: limited.ID, Version: limited.Version},
					Name:            limited.Name,
					MonthlyUSDCents: limited.MonthlyUSDCents,
					RuntimeID:       limited.ID,
					Allowances:      limited.Allowances,
					Features:        limited.Features,
				}
				hubtest.PlanCatalog(t, f.Hub.Repository, f.Project.OrganizationID, []billingstore.Plan{plan})
				hubtest.PlanAssignment(t, f.Hub.Repository, f.Project.OrganizationID, hubtest.PlanAssignmentOptions{Base: plan.PlanReference})
			}
			original := event
			if test.released {
				if _, err := f.Hub.Admin.ExecContext(t.Context(), "UPDATE leases SET released_at=$1,release_reason='cancelled' WHERE organization_id=$2 AND lease_id=$3", clock(), f.Project.OrganizationID, lease.ID); err != nil {
					t.Fatal(err)
				}
			}
			if test.expired {
				setNow(lease.ExpiresAt)
			}
			event.Type, event.IdempotencyKey, event.Data.Sequence = "run.checkpointed", "next", test.sequence
			event.Data.Handoff = hubfixture.Checkpoint()
			if test.cancelled {
				event.Type, event.Data.Outcome, event.Data.Handoff = "run.finished", "cancelled", nil
				event.Data.CompletionBody = test.body
			}
			if test.repeatedFinish {
				event.Type, event.Data.Outcome, event.Data.Handoff = "run.finished", "failed", nil
			}
			if test.reversed {
				currentNow := clock()
				event.Type, event.Data.Outcome, event.Data.Handoff = "run.finished", "succeeded", nil
				event.Data.Usage = []tracker.NativeUsage{{Provider: "openai", Model: "example-model", Input: 1, From: currentNow.Add(-time.Minute), To: currentNow.Add(-2 * time.Minute)}}
			}
			if test.replay {
				event = original
			}
			if test.batchGap {
				observation := original
				observation.Type, observation.IdempotencyKey, observation.Data.Sequence = "run.observed", "observation", 2
				observation.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: clock()}
				event.Data.Runtime = observation.Data.Runtime
				event.PriorEvents = []tracker.NativeRunEvent{observation}
			}
			if test.duringUpload {
				store.setAfterStore(func(ref attachment.ArchiveReference) {
					data, err := store.ReadDetail(t.Context(), string(f.Project.OrganizationID), ref)
					if err != nil {
						t.Fatal(err)
					}
					if len(data) == 0 {
						t.Fatal("uploaded detail unavailable during upload callback")
					}
					setNow(lease.ExpiresAt)
				})
			}
			repeats := 1
			if test.repeatedFinish || test.reversed {
				repeats = 4
			}
			initialUploads := store.uploadCount()
			for i := range repeats {
				if test.repeatedFinish || test.reversed {
					event.IdempotencyKey = fmt.Sprintf("next-%d", i)
				}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), test.status)
			}
			wantUploads := initialUploads
			if test.duringUpload {
				wantUploads += 3
			}
			if test.cancelled && test.status == http.StatusOK {
				wantUploads += 2
			}
			if store.uploadCount() != wantUploads {
				t.Fatalf("rejected or identity-only event uploaded detail: %d uploads", store.uploadCount())
			}
			var references int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), runDetailReferenceCount, f.Project.OrganizationID).Scan(&references); err != nil {
				t.Fatal(err)
			}
			wantReferences := 2
			if test.cancelled && test.status == http.StatusOK {
				wantReferences = 4
			}
			if references-initialReferences != wantReferences {
				t.Fatalf("event committed %d references, want %d", references-initialReferences, wantReferences)
			}
			row := readAttemptRecord(t, f, event.Data.AttemptID)
			sequence, status := row.Sequence, row.Status
			if test.cancelled && test.status == http.StatusOK {
				if sequence != 2 || status != "cancelled" {
					t.Fatalf("cancellation acknowledgment lost: %d %s", sequence, status)
				}
			} else if sequence != 1 || status != "running" {
				t.Fatalf("rejected event changed attempt: %d %s", sequence, status)
			}
		})
	}
}

func TestNativeRunFirstFinishValidatesUsageBeforeUpload(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		usage  []tracker.NativeUsage
		status int
	}{
		{"reversed interval", []tracker.NativeUsage{{Provider: "openai", Model: "example-model", Input: 1, From: time.Date(2026, 10, 21, 11, 59, 0, 0, time.UTC), To: time.Date(2026, 10, 21, 11, 58, 0, 0, time.UTC)}}, http.StatusUnprocessableEntity},
		{"overlapping incremental sources", []tracker.NativeUsage{
			{Provider: "openai", Model: "example-model", UsageKind: "incremental", SourceID: "first", Revision: 1, Input: 1, From: time.Date(2026, 10, 21, 11, 57, 0, 0, time.UTC), To: time.Date(2026, 10, 21, 11, 59, 0, 0, time.UTC)},
			{Provider: "openai", Model: "example-model", UsageKind: "incremental", SourceID: "second", Revision: 1, Input: 1, From: time.Date(2026, 10, 21, 11, 58, 0, 0, time.UTC), To: time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)},
		}, http.StatusUnprocessableEntity},
		{"valid interval", []tracker.NativeUsage{{Provider: "openai", Model: "example-model", Input: 1, From: time.Date(2026, 10, 21, 11, 58, 0, 0, time.UTC), To: time.Date(2026, 10, 21, 11, 59, 0, 0, time.UTC)}}, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &memoryRunDetails{}
			now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
			f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store, Clock: func() time.Time { return now }}))
			hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
			issue := f.Create(t, "work")
			worker := f.Worker(t, "worker")
			lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
			event := hubfixture.StartedEvent(lease)
			event.Type, event.Data.Outcome, event.Data.Identity = "run.finished", "failed", nil
			event.Data.TerminalFailure = &tracker.NativeTerminalFailure{ObservedAt: now, Decision: &tracker.FailureAttribution{Outcome: "instance", Reason: "recorded decision", Evidence: tracker.FailureEvidence{Step: "checkout"}}}
			event.Data.Runtime = &tracker.NativeRuntimeObservation{LocalAttemptID: 1, Generation: 1, HeartbeatAt: now, Phase: "completed"}
			event.Data.Usage = test.usage
			path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
			repeats := 1
			if test.status != http.StatusOK {
				repeats = 3
			}
			initialUploads := store.uploadCount()
			var initialObjects int
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", f.Project.OrganizationID).Scan(&initialObjects); err != nil {
				t.Fatal(err)
			}
			for i := range repeats {
				event.IdempotencyKey = fmt.Sprintf("first-finish-%d", i)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), test.status)
			}
			if test.status != http.StatusOK && store.uploadCount() != initialUploads {
				t.Fatalf("rejected first finish uploaded %d payload objects", store.uploadCount()-initialUploads)
			}
			if test.status != http.StatusOK {
				var objects int
				if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM archive_objects WHERE organization_id=$1", f.Project.OrganizationID).Scan(&objects); err != nil {
					t.Fatal(err)
				}
				if objects != initialObjects {
					t.Fatalf("rejected first finish registered %d payload objects", objects-initialObjects)
				}
			}
			if test.status == http.StatusOK && store.uploadCount() == initialUploads {
				t.Fatal("accepted first finish uploaded no history")
			}
		})
	}
}

func TestNativeRunDetailIsolation(t *testing.T) {
	t.Parallel()
	store := &memoryRunDetails{}
	f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store}))
	otherOrg := f.Hub.CreateOrganization(t, "Other organization")
	other := hubfixture.NewNative(t, f.Hub, otherOrg, "other-project")
	refs := map[string]bool{}
	attempts := map[string]bool{}
	for _, fixture := range []hubfixture.Native{f, other} {
		hubfixture.ApprovePolicy(t, fixture.Hub, fixture.Base+"/policy", hubfixture.Policy())
		issue := fixture.Create(t, "isolated work")
		worker := fixture.Worker(t, "worker-"+string(fixture.Project.OrganizationID))
		path := fixture.Base + "/work-items/" + string(issue.WorkItemID)
		for _, session := range []string{"first", "second"} {
			lease := claimNativeAttempt(t, fixture, worker, "machine-"+string(fixture.Project.OrganizationID), string(fixture.Project.OrganizationID)+"-"+session, issue.WorkItemID)
			event := hubfixture.StartedEvent(lease)
			event.IdempotencyKey = "start-" + session
			hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
			if session == "first" {
				checkpoint := event
				checkpoint.Type, checkpoint.IdempotencyKey, checkpoint.Data.Sequence, checkpoint.Data.Handoff = "run.checkpointed", "checkpoint-"+session, 2, hubfixture.Checkpoint()
				checkpoint.Data.ArtifactIDs = []string{hubapi.NewID("artifact")}
				hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodPost, path+"/events", worker, checkpoint), http.StatusOK)
				uploads := store.uploadCount()
				store.setBeforeRead(func(context.Context) error {
					if held := fixture.Hub.Repository.Stats().AcquiredConns(); held != 0 {
						return fmt.Errorf("cancellation object read holds %d PostgreSQL connections", held)
					}
					return nil
				})
				store.setAfterStore(func(attachment.ArchiveReference) {
					if held := fixture.Hub.Repository.Stats().AcquiredConns(); held != 0 {
						t.Errorf("cancellation object upload holds %d PostgreSQL connections", held)
					}
				})
				hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodPost, fixture.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cancelled", CancelAttempt: true}), http.StatusNoContent)
				store.resetHooks()
				if store.uploadCount() != uploads+2 {
					t.Fatalf("lease cancellation uploaded %d payloads, want 2", store.uploadCount()-uploads)
				}
			} else {
				event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Outcome = "run.finished", "finish-"+session, 2, "failed"
				event.Data.CompletionBody = string(fixture.Project.OrganizationID) + " " + session
				hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
				hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodPost, fixture.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
			}
			stored := readReferencedRun(t, fixture, event.Data.AttemptID)
			if stored.Detail == nil {
				t.Fatal("missing immutable detail")
			}
			if refs[stored.Detail.AttachmentID] || attempts[event.Data.AttemptID] {
				t.Fatal("attempts shared an object or attempt identity")
			}
			refs[stored.Detail.AttachmentID], attempts[event.Data.AttemptID] = true, true
			response := fixture.Hub.Request(t, http.MethodGet, path+"/attempts/"+event.Data.AttemptID, worker, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var read tracker.NativeAttempt
			hubfixture.Decode(t, response, &read)
			if read.CompletionBody != event.Data.CompletionBody {
				t.Fatal("detail crossed attempt boundary")
			}
			if session == "first" {
				if read.Outcome != "cancelled" || read.Checkpoint == nil || read.TerminalFailure == nil || read.TerminalFailure.ErrorClass != "lease_released" {
					t.Fatal("released attempt lost retained checkpoint or terminal failure")
				}
				response := fixture.Hub.Request(t, http.MethodGet, path+"/history?limit=100", worker, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var history tracker.Page[tracker.CollaborationEvent]
				hubfixture.Decode(t, response, &history)
				var cancelled *tracker.NativeRunData
				for _, entry := range history.Items {
					if entry.Type == "run.finished" && entry.Data.Run != nil && entry.Data.Run.AttemptID == read.AttemptID {
						cancelled = entry.Data.Run
					}
				}
				if cancelled == nil {
					t.Fatal("history omitted lease cancellation")
				}
				if cancelled.Handoff != nil || len(cancelled.ArtifactIDs) != 0 {
					t.Error("cancellation history restored stale checkpoint or artifacts")
				}
				want := read.NativeRunData
				want.ArtifactIDs = nil
				if !reflect.DeepEqual(*cancelled, want) {
					t.Errorf("cancellation history differs from attempt: got %+v, want %+v", *cancelled, want)
				}
				row := readAttemptRecord(t, fixture, event.Data.AttemptID)
				if row.Status != "cancelled" || stored.TerminalFailure == nil || stored.TerminalFailure.ErrorClass != "lease_released" {
					t.Fatalf("released typed state=%s failure=%+v", row.Status, stored.TerminalFailure)
				}
			}
			foreign := other
			if fixture.Project.OrganizationID == other.Project.OrganizationID {
				foreign = f
			}
			hubfixture.RequireStatus(t, fixture.Hub.Request(t, http.MethodGet, foreign.Base+"/work-items/"+string(issue.WorkItemID)+"/attempts/"+event.Data.AttemptID, foreign.Token, nil), http.StatusNotFound)
		}
		response := fixture.Hub.Request(t, http.MethodGet, path+"/attempts?view=detail", worker, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var page tracker.Page[tracker.NativeAttempt]
		hubfixture.Decode(t, response, &page)
		if len(page.Items) != 2 || page.Items[0].AttemptID == page.Items[1].AttemptID || page.Items[0].CompletionBody == page.Items[1].CompletionBody {
			t.Fatal("both isolated attempts were not usable")
		}
	}
}

func TestNativeLeaseCancellationPreparation(t *testing.T) {
	t.Parallel()
	for _, human := range []bool{false, true} {
		for _, failure := range []string{"", "upload", "source changed"} {
			t.Run(fmt.Sprintf("human=%v/failure=%s", human, failure), func(t *testing.T) {
				store := &memoryRunDetails{}
				f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store}))
				if human {
					states := hubfixture.States()
					states[0].Transitions = append(states[0].Transitions, "Blocked")
					states = append(states, tracker.NativeState{Name: "Blocked", Transitions: []string{"Todo"}})
					setFixtureStates(t, f, states)
				}
				hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
				issue := f.Create(t, "cancellation archive")
				worker := f.Worker(t, "worker")
				lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
				path := f.Base + "/work-items/" + string(issue.WorkItemID)
				event := hubfixture.StartedEvent(lease)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
				event.Type, event.IdempotencyKey, event.Data.Sequence, event.Data.Handoff = "run.checkpointed", "checkpoint", 2, hubfixture.Checkpoint()
				event.Data.ArtifactIDs = []string{hubapi.NewID("artifact")}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
				if failure == "upload" {
					store.setFail(true)
				}
				if failure == "source changed" {
					store.setAfterStore(func(attachment.ArchiveReference) {
						store.setAfterStore(nil)
						event.IdempotencyKey, event.Data.Sequence = "concurrent-checkpoint", 3
						hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
					})
				}
				status := http.StatusNoContent
				if human {
					status = http.StatusOK
				}
				switch failure {
				case "upload":
					status = http.StatusServiceUnavailable
				case "source changed":
					status = http.StatusConflict
				}
				if human {
					request := tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "operator-hold"}, ExpectedRevision: issue.Revision, State: "Blocked", Reason: "user_requested"}
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/workflow", f.Token, request), status)
				} else {
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "cancelled", CancelAttempt: true}), status)
				}
				response := f.Hub.Request(t, http.MethodGet, path+"/attempts/"+event.Data.AttemptID, f.Token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var attempt tracker.NativeAttempt
				hubfixture.Decode(t, response, &attempt)
				if failure != "" {
					if attempt.Status != "running" || attempt.Sequence != event.Data.Sequence || !attempt.Current {
						t.Fatalf("failed cancellation changed execution authority: %+v", attempt)
					}
				}
			})
		}
	}
}

func TestNativeBoardRefreshReadsRunDetailReferences(t *testing.T) {
	t.Parallel()
	store := &memoryRunDetails{}
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := hubfixture.NewDefaultNative(t, hubfixture.WithoutBackgroundMaintenance(hubfixture.Config{RunDetails: store, Clock: func() time.Time { return now }}))
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "running work")
	worker := f.Worker(t, "worker")
	lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
	event := hubfixture.StartedEvent(lease)
	path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/events"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), http.StatusOK)
	event.Type, event.IdempotencyKey, event.Data.Sequence = "run.checkpointed", "checkpoint-1", 2
	event.Data.Handoff = hubfixture.Checkpoint()
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path, worker, event), http.StatusOK)
	if store.uploadCount() == 0 {
		t.Fatal("attempt detail was not stored as a reference")
	}
	maintenance := (hubmaintenance.Budget{Items: 1, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), hubmaintenance.Tenant{Organization: string(f.Project.OrganizationID), Generation: 1})
	if _, processed, err := f.Hub.Service.MaintainBoardRecord(maintenance, f.Project.OrganizationID, ""); err != nil || !processed {
		t.Fatalf("background refresh did not process referenced run: processed=%v error=%v", processed, err)
	}
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.BoardItem(t.Context(), f.Project.ID, issue.WorkItemID)
		if err != nil {
			return err
		}
		if row.Display.Execution == nil || !row.Display.Execution.Running || row.Display.Execution.ID != event.Data.AttemptID {
			t.Fatalf("background refresh lost running attempt: %+v", row.Display.Execution)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var dirty int
	if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM native_board_dirty WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", f.Project.OrganizationID, f.Project.ID, issue.WorkItemID).Scan(&dirty); err != nil || dirty != 0 {
		t.Fatalf("background refresh left dirty referenced run: dirty=%d error=%v", dirty, err)
	}
}
