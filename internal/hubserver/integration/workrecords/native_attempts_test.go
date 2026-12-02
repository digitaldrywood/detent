package workrecords_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

func nativeAttemptListingPayload(t *testing.T, f hubfixture.Native, id string, raw []byte) {
	t.Helper()
	organization := f.Project.OrganizationID
	ref, err := f.Hub.Config.RunDetails.StoreDetail(t.Context(), string(organization), raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Hub.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{OrganizationID: organization, ID: hubapi.NewID("archive"), Reference: ref, CreatedAt: f.Hub.Now().UTC()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Hub.Admin.ExecContext(t.Context(), "UPDATE native_attempts SET payload_object_key=$1 WHERE organization_id=$2 AND id=$3", ref.Key, organization, id); err != nil {
		t.Fatal(err)
	}
}

func nativeAttemptFixtureLease(t *testing.T, runner hubfixture.Runner, issue tracker.NativeIssue, session string, duration ...time.Duration) tracker.NativeLease {
	t.Helper()
	ttl := time.Hour
	if len(duration) > 0 {
		ttl = duration[0]
	}
	f := runner.Native
	var claimed leasestore.Lease
	if err := f.Hub.Repository.WriteTenant(t.Context(), issue.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		item, err := w.WorkItem(t.Context(), issue.ProjectID, issue.WorkItemID)
		if err != nil {
			return fmt.Errorf("read attempt work item %s: %w", issue.WorkItemID, err)
		}
		claimed, err = w.Claim(t.Context(), leasestore.Claim{IssueID: item.ID, ExpectedRevision: item.Revision, MachineID: string(runner.Binding.MachineID), SessionID: session, LeaseID: hubapi.NewID("lease"), TTL: ttl})
		if err != nil {
			return fmt.Errorf("claim work item: %w", err)
		}
		now := f.Hub.Now().UTC()
		if err := w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: issue.OrganizationID, LeaseID: claimed.LeaseID, RunnerID: runner.Binding.RunnerID, AssignedAt: now}); err != nil {
			return fmt.Errorf("assign attempt runner: %w", err)
		}
		if err := w.BindLeasePolicy(t.Context(), policystore.LeasePolicy{OrganizationID: issue.OrganizationID, ProjectID: issue.ProjectID, LeaseID: tracker.LeaseID(claimed.LeaseID), PolicyID: hubfixture.Policy().ID, BoundAt: now}); err != nil {
			return fmt.Errorf("bind attempt policy: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("claim attempt lease: %v", err)
	}
	return tracker.NativeLease{ID: tracker.LeaseID(claimed.LeaseID), WorkItemID: issue.WorkItemID, MachineID: runner.Binding.MachineID, SessionID: claimed.SessionID, FencingToken: tracker.FencingToken(claimed.FencingToken), PolicyID: hubfixture.Policy().ID, ExpiresAt: claimed.ExpiresAt}
}

func nativeAttemptListingFixture(t *testing.T, count, bodyBytes int) (hubfixture.Native, tracker.NativeIssue, []tracker.NativeRunData) {
	t.Helper()
	var frozen atomic.Pointer[time.Time]
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{RunDetails: hubtest.NewDetails(), Clock: func() time.Time {
		if now := frozen.Load(); now != nil {
			return *now
		}
		return time.Now().UTC()
	}})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "attempt listing")
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Enroll(t)
	worker := runner.Redemption.Credential
	var records []tracker.NativeRunData
	for index := range count {
		lease := nativeAttemptFixtureLease(t, runner, issue, fmt.Sprintf("listing-session-%d", index))
		start := hubfixture.StartedEvent(lease)
		start.IdempotencyKey = fmt.Sprintf("listing-start-%d", index)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, start), http.StatusOK)
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
		response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID)+"/attempts/"+start.Data.AttemptID, f.Token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var attempt tracker.NativeAttempt
		hubfixture.Decode(t, response, &attempt)
		attempt.CompletionBody = strings.Repeat("x", bodyBytes)
		encoded, err := json.Marshal(attempt.NativeRunData)
		if err != nil {
			t.Fatal(err)
		}
		nativeAttemptListingPayload(t, f, attempt.AttemptID, encoded)
		records = append(records, attempt.NativeRunData)
	}
	now := time.Now().UTC()
	frozen.Store(&now)
	return f, issue, records
}

func TestNativeAttemptNotFoundAcrossTenants(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: hubtest.NewDetails()})
	fixtures := []hubfixture.Native{
		hubfixture.NewNative(t, h, hubfixture.Primary, "first"),
		hubfixture.NewNative(t, h, hubfixture.Secondary, "second"),
	}
	var issues []tracker.NativeIssue
	var attempts []string
	for index, f := range fixtures {
		hubfixture.ApprovePolicy(t, h, f.Base+"/policy", hubfixture.Policy())
		issue := f.Create(t, "attempt lookup")
		hubfixture.RequireStatus(t, h.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID)+"/attempts", f.Token, nil), http.StatusOK)
		runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
		runner.Enroll(t)
		lease := nativeAttemptFixtureLease(t, runner, issue, fmt.Sprintf("lookup-%d", index))
		start := hubfixture.StartedEvent(lease)
		ref, err := h.Config.RunDetails.StoreDetail(t.Context(), string(f.Project.OrganizationID), []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.RecordAttempt(t.Context(), leasestore.AttemptEvent{ID: start.Data.AttemptID, RunID: start.Data.RunID,
				Fence: leasestore.Fence{LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)}, Sequence: 1, Status: "running", PayloadObjectKey: ref.Key, PayloadReference: ref})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		issues = append(issues, issue)
		attempts = append(attempts, start.Data.AttemptID)
	}
	for index, f := range fixtures {
		t.Run(string(f.Project.OrganizationID), func(t *testing.T) {
			item := f.Base + "/work-items/" + string(issues[index].WorkItemID)
			foreign := 1 - index
			for _, test := range []struct{ name, path string }{
				{"missing item", f.Base + "/work-items/wi_missing/attempts"},
				{"missing attempt", item + "/attempts/attempt_missing"},
				{"foreign item", f.Base + "/work-items/" + string(issues[foreign].WorkItemID) + "/attempts"},
				{"foreign attempt", item + "/attempts/" + attempts[foreign]},
			} {
				t.Run(test.name, func(t *testing.T) {
					hubfixture.RequireCode(t, h.Request(t, http.MethodGet, test.path, f.Token, nil), http.StatusNotFound, "not_found")
				})
			}
			t.Run("missing event page", func(t *testing.T) {
				response := h.Request(t, http.MethodGet, item+"/attempts", f.Token, nil)
				if response.Code != http.StatusOK {
					t.Fatalf("missing event page status=%d body=%s", response.Code, response.Body.String())
				}
				var page tracker.Page[tracker.NativeAttempt]
				if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Items) != 0 {
					t.Fatalf("missing event page items=%#v err=%v", page.Items, err)
				}
			})
			t.Run("missing event recorded blockers", func(t *testing.T) {
				response := h.Request(t, http.MethodGet, item+"/attempts?view=recorded_blockers", f.Token, nil)
				if response.Code != http.StatusOK {
					t.Fatalf("missing event recorded_blockers status=%d body=%s", response.Code, response.Body.String())
				}
				var page tracker.Page[tracker.NativeAttempt]
				if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Items) != 0 {
					t.Fatalf("missing event recorded_blockers items=%#v err=%v", page.Items, err)
				}
			})
			t.Run("missing event explanation", func(t *testing.T) {
				response := h.Request(t, http.MethodGet, item+"/explanation", f.Token, nil)
				if response.Code != http.StatusOK {
					t.Fatalf("missing event explanation status=%d body=%s", response.Code, response.Body.String())
				}
			})
			t.Run("missing event detail", func(t *testing.T) {
				hubfixture.RequireCode(t, h.Request(t, http.MethodGet, item+"/attempts/"+attempts[index], f.Token, nil), http.StatusNotFound, "not_found")
			})
		})
	}
}

func TestNativeAttemptsSkipUnusedHydration(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		limit     int
		bodyBytes int
		corrupt   int
		want      int
	}{
		{"count lookahead", 1, 0, 1, 1},
		{"after byte boundary", 100, 400 << 10, 3, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, issue, records := nativeAttemptListingFixture(t, 4, test.bodyBytes)
			nativeAttemptListingPayload(t, f, records[test.corrupt].AttemptID, []byte(`{"attempt_id":42}`))
			response := f.Hub.Request(t, http.MethodGet, f.Base+"/work-items/"+string(issue.WorkItemID)+"/attempts?view=detail&limit="+strconv.Itoa(test.limit), f.Token, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var page tracker.Page[tracker.NativeAttempt]
			hubfixture.Decode(t, response, &page)
			if len(page.Items) != test.want || page.NextCursor == "" {
				t.Fatalf("items=%d cursor=%q, want %d and continuation", len(page.Items), page.NextCursor, test.want)
			}
		})
	}
	t.Run("oversized record", func(t *testing.T) {
		f, issue, _ := nativeAttemptListingFixture(t, 1, (1<<20)+1)
		path := f.Base + "/work-items/" + string(issue.WorkItemID) + "/attempts?view=detail"
		hubfixture.RequireCode(t, f.Hub.Request(t, http.MethodGet, path, f.Token, nil), http.StatusUnprocessableEntity, "attempt_record_too_large")
	})
}

func TestNativeOrderedAttemptLifecycle(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "work")
	worker := f.Worker(t, "worker")
	lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
	start := hubfixture.StartedEvent(lease)
	forged := start
	forged.IdempotencyKey = "forged-evidence"
	forged.Data.Evidence = []tracker.NativeEvidence{{AttachmentID: "att_forged", Caption: "Not uploaded", Reference: "![forged](attachment:att_forged)"}}
	path := f.Base + "/work-items/" + string(issue.WorkItemID)
	checkpoint := start
	checkpoint.Type, checkpoint.IdempotencyKey, checkpoint.Data.Sequence = "run.checkpointed", "checkpoint", 2
	checkpoint.Data.Handoff = hubfixture.Checkpoint()
	finish := start
	finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "finish", 3, "succeeded"
	reconnect := finish
	reconnect.Type, reconnect.IdempotencyKey, reconnect.Data.Sequence, reconnect.Data.Outcome = "run.observed", "reconnect-terminal", 4, ""
	reconnect.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: time.Now()}
	invalid := reconnect
	invalid.IdempotencyKey, invalid.Data.Sequence = "invalid-observation", 2
	invalid.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", LocalAttemptID: 4, Generation: 9, Activity: &workflowmetrics.ActivityProfile{Schema: 1, AttemptID: 99}, Identity: agentidentity.Identity{BackendID: "sentinel-private-value"}}
	invalidCheckpoint := invalid
	invalidCheckpoint.Type, invalidCheckpoint.IdempotencyKey, invalidCheckpoint.Data.Handoff = "run.checkpointed", "invalid-checkpoint", hubfixture.Checkpoint()
	invalidValidation := invalid
	invalidValidation.IdempotencyKey = "invalid-validation"
	invalidValidation.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "completed", Validation: &gate.CommandResult{Command: "sentinel-private-value", Output: "sentinel-private-output"}}
	foreignPreProvider := start
	foreignPreProvider.Type, foreignPreProvider.IdempotencyKey, foreignPreProvider.Data.Outcome = "run.finished", "foreign-pre-provider-session", "cancelled"
	foreignPreProvider.Data.Identity = nil
	foreignPreProvider.Data.SessionID = "another-session"
	foreignPreProvider.Data.TerminalFailure = &tracker.NativeTerminalFailure{ObservedAt: time.Now().UTC(), Stage: "pre_provider", ErrorClass: "lease_released", Error: "dispatch deferred"}

	lifecycleTest := t
	startedPublished := false
	for _, test := range []struct {
		name     string
		event    tracker.NativeRunEvent
		status   int
		restart  bool
		revision int64
	}{
		{"evidence without upload", forged, http.StatusUnprocessableEntity, false, 0},
		{"invalid runtime observation", invalid, http.StatusUnprocessableEntity, false, 0},
		{"invalid checkpoint observation", invalidCheckpoint, http.StatusUnprocessableEntity, false, 0},
		{"invalid source validation", invalidValidation, http.StatusUnprocessableEntity, false, 0},
		{"foreign pre-provider session", foreignPreProvider, http.StatusUnprocessableEntity, false, 0},
		{"checkpoint before start", checkpoint, http.StatusConflict, false, 0},
		{"start", start, http.StatusOK, false, 0},
		{"same command", start, http.StatusOK, false, 0},
		{"completion skips checkpoint", finish, http.StatusConflict, false, 0},
		{"checkpoint", checkpoint, http.StatusOK, false, 1},
		{"complete after restart", finish, http.StatusOK, true, 2},
		{"duplicate completion", finish, http.StatusOK, false, 2},
		{"completed attempt cannot reconnect", reconnect, http.StatusConflict, false, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.restart {
				started := time.Now()
				if err := f.Hub.Service.Shutdown(testenv.WaitContext(t, context.Background())); err != nil {
					t.Fatal(err)
				}
				if err := f.Hub.Service.Close(); err != nil {
					t.Fatal(err)
				}
				f.Hub = f.Hub.Reopen(lifecycleTest)
				t.Logf("hub_restart_seconds=%.6f", time.Since(started).Seconds())
				response := f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/renew", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, TTLSeconds: 90})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var renewed tracker.NativeLease
				hubfixture.Decode(t, response, &renewed)
				if renewed.ID != lease.ID || renewed.FencingToken != lease.FencingToken || renewed.SessionID != lease.SessionID {
					t.Fatalf("restart changed execution ownership: %+v", renewed)
				}
				response = f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{PolicyID: lease.PolicyID, WorkItemID: issue.WorkItemID, MachineID: lease.MachineID, SessionID: "replacement", TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}})
				hubfixture.RequireStatus(t, response, http.StatusConflict)
			}
			response := f.Hub.Request(t, http.MethodPost, path+"/events", worker, test.event)
			hubfixture.RequireStatus(t, response, test.status)
			if test.name == "foreign pre-provider session" {
				var result struct {
					Details struct {
						Rejection struct{ Category, Field string }
					}
				}
				hubfixture.Decode(t, response, &result)
				if result.Details.Rejection.Category != "owner_validation" || result.Details.Rejection.Field != "data" {
					t.Fatalf("foreign session bypassed lease ownership: %+v", result)
				}
			}
			if test.name == "start" {
				startedPublished = true
			}
			var projectedSequence int64
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT COALESCE((SELECT e.run_sequence FROM report_attempt_facts a JOIN report_event_facts e ON e.organization_id=a.organization_id AND e.event_id=a.latest_event_id WHERE a.organization_id=$1 AND a.attempt_id=$2),0)", f.Project.OrganizationID, start.Data.AttemptID).Scan(&projectedSequence); err != nil {
				t.Fatal(err)
			}
			wantSequence := test.revision
			if startedPublished {
				wantSequence++
			}
			if projectedSequence != wantSequence {
				t.Fatalf("report projected sequence=%d, want %d", projectedSequence, wantSequence)
			}
			if strings.Contains(response.Body.String(), "sentinel-private") {
				t.Fatal("public rejection disclosed private payload")
			}
			if test.name == "invalid runtime observation" || test.name == "invalid checkpoint observation" || test.name == "invalid source validation" {
				var result struct {
					Details struct {
						Rejection struct{ Category, Field string }
					}
				}
				hubfixture.Decode(t, response, &result)
				field := "data.runtime.activity"
				if test.name == "invalid source validation" {
					field = "data.runtime.validation"
				}
				if result.Details.Rejection.Category != "runtime_validation" || result.Details.Rejection.Field != field {
					t.Fatalf("lost structural rejection: %+v", result)
				}
			}
		})
	}
	for _, event := range []tracker.NativeRunEvent{start, checkpoint, finish} {
		event.IdempotencyKey += "-new-key"
		hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusOK)
	}
	for _, test := range []struct {
		name string
		edit func(*tracker.NativeRunEvent)
	}{
		{"different terminal result", func(e *tracker.NativeRunEvent) { e.Data.Outcome = "failed" }},
		{"late progress", func(e *tracker.NativeRunEvent) {
			e.Type = "run.checkpointed"
			e.Data.Sequence = 4
			e.Data.Outcome = ""
			e.Data.Handoff = hubfixture.Checkpoint()
		}},
		{"second attempt on same lease", func(e *tracker.NativeRunEvent) { *e = hubfixture.StartedEvent(lease) }},
		{"changed earlier checkpoint", func(e *tracker.NativeRunEvent) {
			*e = checkpoint
			e.Data.Handoff = hubfixture.Checkpoint()
			e.Data.Handoff.WorktreeState = "clean"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			event := finish
			test.edit(&event)
			event.IdempotencyKey = test.name
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", worker, event), http.StatusConflict)
		})
	}
	var full tracker.Page[tracker.NativeAttempt]
	for _, view := range []string{"", "blockers", "recorded_blockers"} {
		response := f.Hub.Request(t, http.MethodGet, path+"/attempts?"+url.Values{"view": {view}}.Encode(), worker, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var attempts tracker.Page[tracker.NativeAttempt]
		hubfixture.Decode(t, response, &attempts)
		if len(attempts.Items) != 1 || attempts.Items[0].Sequence != 3 || attempts.Items[0].Status != "succeeded" || attempts.Items[0].Checkpoint == nil || attempts.Items[0].Checkpoint.WorktreeState != "dirty" || attempts.Items[0].MachineID != lease.MachineID || attempts.Items[0].SessionID != lease.SessionID {
			t.Fatalf("view=%q attempt projection = %#v", view, attempts)
		}
		if attempts.Items[0].Runtime != nil || attempts.Items[0].RuntimeFreshness != "unavailable" {
			t.Fatalf("view=%q fabricated runtime evidence: %+v", view, attempts.Items[0])
		}
		want := full
		if view == "recorded_blockers" {
			want.Items = slices.Clone(full.Items)
			want.Items[0].Evidence, want.Items[0].Unavailable = nil, []string{"evidence"}
		}
		if view == "" {
			full = attempts
		} else if !reflect.DeepEqual(attempts, want) {
			t.Fatalf("view=%q changed attempt without runtime", view)
		}
	}
	var count int
	if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM collaboration_events WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3 AND type LIKE 'run.%'", f.Project.OrganizationID, f.Project.ID, issue.WorkItemID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("run event count = %d, error = %v", count, err)
	}
}

func TestNativeConcurrentOrderedEvents(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{RunDetails: &memoryRunDetails{}})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "work")
	runner := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Enroll(t)
	worker := runner.Redemption.Credential
	event := hubfixture.StartedEvent(nativeAttemptFixtureLease(t, runner, issue, "concurrent-session"))
	start := make(chan struct{})
	var group sync.WaitGroup
	for index := range 8 {
		group.Go(func() {
			<-start
			request := event
			request.IdempotencyKey = fmt.Sprintf("concurrent-%d", index)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", worker, request), http.StatusOK)
		})
	}
	close(start)
	group.Wait()
	var count int
	if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT count(*) FROM native_attempt_events WHERE organization_id=$1 AND attempt_id=$2", issue.OrganizationID, event.Data.AttemptID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate progress: %d, %v", count, err)
	}
}
