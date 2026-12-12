package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeRecoveryBoundedNonSourceCheckpoints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name             string
		prependSource    bool
		corruptSource    bool
		missingRun       bool
		noHandoff        bool
		pendingPush      bool
		unprojected      int
		newerEffect      string
		lostNewer        bool
		retainCheckpoint bool
		damagedHistory   bool
		outage           bool
		wrongFence       bool
		wantError        int
		skipCleanAfter   bool
		nullCleanFlags   bool
		beyondBudget     bool
		wantSourceID     string
	}{
		{name: "newer push with lost event takes precedence", prependSource: true, newerEffect: "git_push", skipCleanAfter: true, wantSourceID: "attempt_pending"},
		{name: "newer PR creation with lost event takes precedence", prependSource: true, newerEffect: "pr_create", skipCleanAfter: true, wantSourceID: "attempt_pending"},
		{name: "lost newer source does not hide pending push", prependSource: true, pendingPush: true, lostNewer: true, skipCleanAfter: true, wantSourceID: "attempt_source_0000"},
		{name: "orphan checkpoint does not hide pending push", prependSource: true, pendingPush: true, lostNewer: true, retainCheckpoint: true, skipCleanAfter: true, wantSourceID: "attempt_source_0000"},
		{name: "damaged classified history resumes at the pending push", prependSource: true, pendingPush: true, damagedHistory: true, beyondBudget: true, wantSourceID: "attempt_source_0000"},
		{name: "only non-source checkpoints", prependSource: false, wantSourceID: ""},
		{name: "missing run payload uses matching event", prependSource: true, missingRun: true, wantSourceID: "attempt_source_0000"},
		{name: "missing run and checkpoint history allows fresh start", prependSource: true, missingRun: true, corruptSource: true, skipCleanAfter: true},
		{name: "checkpoint event without handoff allows fresh start", prependSource: true, noHandoff: true},
		{name: "temporary storage outage retries", prependSource: true, outage: true, skipCleanAfter: true, wantError: http.StatusServiceUnavailable},
		{name: "surviving run preserves pending push without event handoff", prependSource: true, pendingPush: true, noHandoff: true, skipCleanAfter: true, wantSourceID: "attempt_source_0000"},
		{name: "surviving run behind legacy checkpoints retains pending push", prependSource: true, pendingPush: true, noHandoff: true, nullCleanFlags: true, beyondBudget: true, wantSourceID: "attempt_source_0000"},
		{name: "pending push beyond optional history is recovered", prependSource: true, pendingPush: true, nullCleanFlags: true, beyondBudget: true, wantSourceID: "attempt_source_0000"},
		{name: "unprojected pending push behind clean legacy checkpoints", prependSource: true, pendingPush: true, nullCleanFlags: true, beyondBudget: true, unprojected: 2, wantSourceID: "attempt_source_0000"},
		{name: "unprojected push backlog behind lost newer source resumes on retry", prependSource: true, lostNewer: true, pendingPush: true, nullCleanFlags: true, beyondBudget: true, unprojected: corestore.MaxPageSize + 1, wantSourceID: "attempt_source_0000"},
		{name: "lost pending push requires reconciliation", prependSource: true, pendingPush: true, missingRun: true, corruptSource: true, skipCleanAfter: true, wantError: http.StatusServiceUnavailable},
		{name: "wrong fence cannot supply a missing run", prependSource: true, missingRun: true, wrongFence: true, skipCleanAfter: true, wantError: http.StatusInternalServerError},
		{name: "older source checkpoint behind 205 non-source checkpoints", prependSource: true, wantSourceID: "attempt_source_0000"},
		{name: "older source checkpoint behind 205 legacy null non-source checkpoints", prependSource: true, nullCleanFlags: true, wantSourceID: "attempt_source_0000"},
		{name: "known source beyond optional history is recovered", prependSource: true, nullCleanFlags: true, beyondBudget: true, wantSourceID: "attempt_source_0000"},
		{name: "missing source checkpoint blob is skipped and recovery succeeds", prependSource: true, corruptSource: true, wantSourceID: ""},
		{name: "missing latest source checkpoint degrades during hydration", prependSource: true, corruptSource: true, skipCleanAfter: true, wantSourceID: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.beyondBudget {
				t.Parallel()
			}
			details := &memoryRunDetails{}
			var unavailable, olderCleanEvent string
			store := collaborationReadProbe{DetailStore: details, beforeRead: func(_ context.Context, ref attachment.ArchiveReference) error {
				if ref.Key == olderCleanEvent {
					return fmt.Errorf("read optional checkpoint beyond the recovery budget")
				}
				if ref.Key == unavailable {
					return artifact.ErrStorage
				}
				return nil
			}}
			f := newChangeFixture(t, newPostgresNativeService(t, Config{RunDetails: store}))
			worker := f.worker(t, "bounded-worker")
			lease := claimNativeAttempt(t, f.nativeFixture, worker, "bounded-machine", "bounded-session", f.issue.WorkItemID)
			started := nativeStartedEvent(lease)
			started.Data.Identity.Role, started.Data.MachineID = "code", lease.MachineID
			path := f.base + "/work-items/" + string(f.issue.WorkItemID)
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker, started), http.StatusOK)

			now := f.service.config.Clock().UTC()
			content := eventstore.NewContent(details)
			actor := tracker.Actor{Kind: "runner", PrincipalID: "runner_test"}
			admin := nativeAttemptTestDatabase(t, f.nativeFixture)
			var issueRowID int64
			if err := admin.QueryRowContext(t.Context(), `SELECT id FROM work_item_identities WHERE organization_id=$1 AND project_id=$2 AND native_id=$3`, f.project.OrganizationID, f.project.ID, f.issue.WorkItemID).Scan(&issueRowID); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(t.Context(), `UPDATE leases SET released_at=$1 WHERE organization_id=$2 AND lease_id=$3`, now, f.project.OrganizationID, string(lease.ID)); err != nil {
				t.Fatal(err)
			}

			unprojected := tc.unprojected
			recordCheckpoint := func(attemptID, leaseID, eventID string, ts time.Time, checkpoint *tracker.NativeCheckpoint) (string, string, string) {
				t.Helper()
				cpRaw, err := json.Marshal(checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				cpRef, err := content.PreparePayload(t.Context(), f.project.OrganizationID, cpRaw)
				if err != nil {
					t.Fatal(err)
				}
				var fencing int64
				if err := admin.QueryRowContext(t.Context(),
					`INSERT INTO leases (organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at,project_id) VALUES ($1,$2,$3,$4,$5,1,$6,$6,$7,$8) RETURNING fencing_token`,
					f.project.OrganizationID, leaseID, issueRowID, string(lease.MachineID), "session-"+leaseID, ts, ts.Add(time.Hour), f.project.ID,
				).Scan(&fencing); err != nil {
					t.Fatal(err)
				}
				runData := tracker.NativeRunData{
					AttemptID:    attemptID,
					RunID:        started.Data.RunID,
					LeaseID:      tracker.LeaseID(leaseID),
					FencingToken: tracker.FencingToken(fencing),
					Sequence:     1,
					Handoff:      checkpoint,
				}
				eventRun := runData
				if tc.noHandoff && attemptID == "attempt_source_0000" {
					eventRun.Handoff = nil
				}
				if tc.wrongFence {
					eventRun.FencingToken++
				}
				raw, err := json.Marshal(tracker.CollaborationEvent{
					ID:             eventID,
					OrganizationID: f.project.OrganizationID,
					ProjectID:      f.project.ID,
					AggregateType:  "issue",
					AggregateID:    f.issue.WorkItemID,
					Type:           "run.checkpointed",
					SchemaVersion:  1,
					Actor:          actor,
					RecordedAt:     ts,
					Data:           tracker.CollaborationData{Run: &eventRun},
				})
				if err != nil {
					t.Fatal(err)
				}
				ev, err := content.PrepareEvent(t.Context(), f.project.OrganizationID, raw)
				if err != nil {
					t.Fatal(err)
				}
				runRaw, err := json.Marshal(runData)
				if err != nil {
					t.Fatal(err)
				}
				runRef, err := content.PreparePayload(t.Context(), f.project.OrganizationID, runRaw)
				if err != nil {
					t.Fatal(err)
				}
				ev.WorkItemID = f.issue.WorkItemID
				ev.AttemptID = attemptID
				if unprojected > 0 {
					unprojected--
					ev.PushKnown = false
					ev.PushExternalEffect, ev.PushEffectState = "", ""
				}
				preserves := checkpoint.PreservesSource()
				if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					if _, err := w.AppendEvent(t.Context(), ev); err != nil {
						return fmt.Errorf("append event %s: %w", attemptID, err)
					}
					_, err := w.RecordAttempt(t.Context(), leasestore.AttemptEvent{
						ID:                        attemptID,
						Fence:                     leasestore.Fence{LeaseID: leaseID, FencingToken: fencing},
						RunID:                     started.Data.RunID,
						Sequence:                  1,
						Status:                    "running",
						StartedAt:                 ts,
						PayloadObjectKey:          runRef.Key,
						PayloadReference:          runRef,
						CheckpointObjectKey:       &cpRef.Key,
						CheckpointReference:       cpRef,
						CheckpointPreservesSource: &preserves,
					})
					if err != nil {
						return fmt.Errorf("record attempt %s: %w", attemptID, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.ExecContext(t.Context(), `UPDATE leases SET released_at=$1 WHERE organization_id=$2 AND lease_id=$3`, ts, f.project.OrganizationID, leaseID); err != nil {
					t.Fatal(err)
				}
				return ev.PayloadObjectKey, cpRef.Key, runRef.Key
			}

			if tc.prependSource {
				sourceCP := nativeTestCheckpoint()
				if tc.pendingPush {
					sourceCP.ExternalEffect, sourceCP.EffectState = "git_push", "pending"
				}
				if !sourceCP.PreservesSource() {
					t.Fatal("source test checkpoint unexpectedly does not preserve source")
				}
				evKey, cpKey, runKey := recordCheckpoint("attempt_source_0000", "lease_source_0000", "evt_source_0000", now.Add(time.Second), sourceCP)
				if tc.outage {
					unavailable = runKey
				}
				details.mu.Lock()
				if tc.corruptSource {
					delete(details.data, evKey)
				}
				if tc.corruptSource || tc.noHandoff {
					delete(details.data, cpKey)
				}
				if tc.missingRun {
					delete(details.data, runKey)
				}
				details.mu.Unlock()
			}

			if tc.newerEffect != "" {
				pending := nativeTestCheckpoint()
				pending.ExternalEffect, pending.EffectState, pending.EffectID = tc.newerEffect, "ambiguous", "effect_pending"
				key, _, _ := recordCheckpoint("attempt_pending", "lease_pending", "evt_pending", now.Add(2*time.Second), pending)
				details.mu.Lock()
				delete(details.data, key)
				details.mu.Unlock()
			}
			if !tc.skipCleanAfter {
				cleanCP := nativeTestCheckpoint()
				cleanCP.WorktreeState = "clean"
				cleanCP.Resume = "fresh_checkout"
				cleanCP.ExternalEffect = ""
				cleanCP.EffectState = ""
				if cleanCP.PreservesSource() {
					t.Fatal("clean test checkpoint unexpectedly preserves source")
				}
				total := claimPreparationLimit + 5
				if tc.beyondBudget {
					total = 2*corestore.MaxPageSize + 1
				}
				for i := 1; i <= total; i++ {
					if tc.damagedHistory {
						cleanCP.WorktreeState = "dirty"
					}
					eventKey, checkpointKey, runKey := recordCheckpoint(
						fmt.Sprintf("attempt_bounded_%04d", i),
						fmt.Sprintf("lease_bounded_%04d", i),
						fmt.Sprintf("evt_bounded_%04d", i),
						now.Add(time.Duration(i+1)*time.Second),
						cleanCP,
					)
					if tc.damagedHistory {
						details.mu.Lock()
						delete(details.data, eventKey)
						delete(details.data, checkpointKey)
						delete(details.data, runKey)
						details.mu.Unlock()
					}
					if i == 1 && tc.beyondBudget {
						olderCleanEvent = eventKey
					}
				}
				if tc.nullCleanFlags {
					if _, err := admin.ExecContext(t.Context(), `UPDATE native_attempts SET checkpoint_preserves_source=NULL WHERE organization_id=$1 AND issue_id=$2 AND id LIKE 'attempt_bounded_%'`, f.project.OrganizationID, issueRowID); err != nil {
						t.Fatal(err)
					}
				}
			}

			if tc.lostNewer {
				newer := nativeTestCheckpoint()
				eventKey, checkpointKey, runKey := recordCheckpoint("attempt_newer", "lease_newer", "evt_newer", now.Add(2*time.Second), newer)
				details.mu.Lock()
				delete(details.data, eventKey)
				if !tc.retainCheckpoint {
					delete(details.data, checkpointKey)
				}
				delete(details.data, runKey)
				details.mu.Unlock()
			}
			if tc.pendingPush && tc.beyondBudget && !tc.damagedHistory {
				if _, err := admin.ExecContext(t.Context(), "UPDATE native_attempts SET checkpoint_preserves_source=NULL WHERE organization_id=$1 AND issue_id=$2 AND id='attempt_source_0000'", f.project.OrganizationID, issueRowID); err != nil {
					t.Fatal(err)
				}
			}
			url := path + "?view=recovery"
			if tc.missingRun || tc.noHandoff || tc.outage || tc.newerEffect != "" {
				url += "&projection=bounded"
			}
			resp := performHubAPIRequest(t, f.service, http.MethodGet, url, worker, nil)
			if tc.beyondBudget {
				requireNativeStatus(t, resp, http.StatusServiceUnavailable)
				olderCleanEvent = ""
				resp = performHubAPIRequest(t, f.service, http.MethodGet, url, worker, nil)
			}
			if tc.wantError != 0 {
				requireNativeStatus(t, resp, tc.wantError)
				return
			}
			requireNativeStatus(t, resp, http.StatusOK)
			var recovery tracker.NativeRecovery
			decodeHubResponse(t, resp, &recovery)
			if recovery.SourceAttemptID != tc.wantSourceID {
				t.Fatalf("SourceAttemptID = %q, want %q", recovery.SourceAttemptID, tc.wantSourceID)
			}
			if tc.missingRun && tc.corruptSource && recovery.SourceAttempt() != nil {
				t.Fatal("lost history left a resume target")
			}
			if tc.wantSourceID != "" && (recovery.SourceAttempt() == nil || !recovery.SourceAttempt().Checkpoint.PreservesSource()) {
				t.Fatal("lost the usable checkpoint")
			}
			if tc.pendingPush && !recovery.SourceAttempt().Checkpoint.UncertainForgeEffect() {
				t.Fatal("lost pending push during recovery")
			}
			if tc.newerEffect != "" {
				checkpoint := recovery.SourceAttempt().Checkpoint
				if !checkpoint.UncertainForgeEffect() || checkpoint.ExternalEffect != tc.newerEffect || checkpoint.EffectID != "effect_pending" {
					t.Fatalf("lost the unresolved operation: %+v", checkpoint)
				}
			}
			if tc.damagedHistory {
				pending := nativeTestCheckpoint()
				pending.ExternalEffect, pending.EffectState = "pr_create", "pending"
				recordCheckpoint("attempt_recent", "lease_recent", "evt_recent", now.Add(time.Hour), pending)
				clean := &tracker.NativeCheckpoint{WorktreeState: "clean", Resume: "fresh_checkout"}
				recordCheckpoint("attempt_clean", "lease_clean", "evt_clean", now.Add(2*time.Hour), clean)
				updated := performHubAPIRequest(t, f.service, http.MethodGet, url, worker, nil)
				requireNativeStatus(t, updated, http.StatusOK)
				var latest tracker.NativeRecovery
				decodeHubResponse(t, updated, &latest)
				if latest.SourceAttemptID != "attempt_recent" || !latest.SourceAttempt().Checkpoint.UncertainForgeEffect() {
					t.Fatal("resumed an old search after a new checkpoint")
				}
			}
			if tc.skipCleanAfter && tc.corruptSource {
				for _, att := range recovery.Attempts {
					if att.AttemptID == "attempt_source_0000" && att.Checkpoint != nil {
						t.Fatalf("attempt_source_0000 Checkpoint = %+v, want nil", att.Checkpoint)
					}
				}
			}
		})
	}
}
