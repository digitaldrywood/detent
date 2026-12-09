package operatorwork_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func waitMCPCallWithContext(ctx context.Context, handler http.Handler, path, token string, args operatortool.WaitForChangesArguments) (hubfixture.MCPReply, error) {
	params := map[string]any{
		"_meta":     json.RawMessage(hubfixture.MCPProtocolMeta),
		"name":      operatortool.WaitForChanges,
		"arguments": args,
	}
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		return hubfixture.MCPReply{}, err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(string(frame)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Protocol-Version", hubfixture.MCPProtocolVersion)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", operatortool.WaitForChanges)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if ctx.Err() != nil {
		return hubfixture.MCPReply{}, ctx.Err()
	}
	var reply hubfixture.MCPReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		return hubfixture.MCPReply{}, err
	}
	return reply, nil
}

func decodeWaitMCPResult(t *testing.T, reply hubfixture.MCPReply) operatortool.WaitForChangesResult {
	t.Helper()
	raw := hubfixture.MCPData(t, reply, false)
	var out operatortool.WaitForChangesResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal wait_for_changes result: %v (raw=%s)", err, string(raw))
	}
	return out
}

func seedWaitOperator(t *testing.T, h *hubfixture.Hosted, rawToken string) string {
	t.Helper()
	user := h.User(t, "waiter", "member", "waiter@example.test", "read", "")
	now := h.Now().UTC().Add(-time.Minute)
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), user.Identity.Subject)
		if err != nil {
			return err
		}
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: h.Primary,
			ID:             "key_" + rawToken,
			Name:           "Example waiter key",
			Hash:           apikey.HashToken(rawToken),
			Scope:          "operator",
			KeyScope:       "read",
			ProjectAccess:  "all",
			Kind:           "personal",
			UserID:         member.UserID,
			MembershipID:   member.MembershipID,
			CreatedAt:      now,
			UpdatedAt:      now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	return rawToken
}

func seedWaitWorkItem(t *testing.T, h *hubfixture.Hosted, id tracker.NativeWorkItemID, number int64) {
	t.Helper()
	now := h.Now().UTC()
	state := "Todo"
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		created, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{
			OrganizationID:    h.Primary,
			ProjectID:         h.Project,
			NativeID:          id,
			Number:            number,
			Revision:          1,
			Title:             "Example " + string(id),
			WorkflowStateName: &state,
			CreatedAt:         now,
			UpdatedAt:         now,
			LastActivityAt:    now,
		})
		if err != nil {
			return err
		}
		itemRaw, err := json.Marshal(tracker.NativeIssue{
			NativeReference: tracker.NativeReference{
				OrganizationID: h.Primary,
				ProjectID:      h.Project,
				WorkItemID:     created.NativeID,
				Number:         int(created.Number),
				Revision:       tracker.Revision(created.Revision),
			},
			Title: created.Title,
			State: state,
		})
		if err != nil {
			return err
		}
		version, err := eventstore.NewContent(h.Config.RunDetails).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     created.NativeID,
			RecordID:       string(created.NativeID),
			Revision:       created.Revision,
		}, itemRaw)
		if err != nil {
			return err
		}
		_, err = w.CreateCollaborationVersion(t.Context(), version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func updateWaitWorkItemState(t *testing.T, h *hubfixture.Hosted, id tracker.NativeWorkItemID, state string) {
	t.Helper()
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), h.Project, id)
		if err != nil {
			return err
		}
		row.WorkflowStateName = new(state)
		row.UpdatedAt = h.Now().UTC()
		updated, err := w.UpdateWorkItem(t.Context(), row)
		if err != nil {
			return err
		}
		itemRaw, err := json.Marshal(tracker.NativeIssue{
			NativeReference: tracker.NativeReference{
				OrganizationID: h.Primary,
				ProjectID:      h.Project,
				WorkItemID:     updated.NativeID,
				Number:         int(updated.Number),
				Revision:       tracker.Revision(updated.Revision),
			},
			Title: updated.Title,
			State: state,
		})
		if err != nil {
			return err
		}
		version, err := eventstore.NewContent(h.Config.RunDetails).PrepareCollaborationVersion(t.Context(), eventstore.CollaborationVersion{
			OrganizationID: h.Primary,
			ProjectID:      h.Project,
			WorkItemID:     updated.NativeID,
			RecordID:       string(updated.NativeID),
			Revision:       updated.Revision,
		}, itemRaw)
		if err != nil {
			return err
		}
		_, err = w.CreateCollaborationVersion(t.Context(), version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForChangesSelectionAndRegistrationRace(t *testing.T) {
	t.Parallel()
	registered := make(chan struct{}, 4)
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 10*time.Second {
						registered <- struct{}{}
						return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
					}
					timer := time.NewTimer(dur)
					return hubdeps.Timer{C: timer.C, Reset: func(d time.Duration) { timer.Reset(d) }, Stop: func() { timer.Stop() }}
				},
			},
		})
	})
	seedWaitWorkItem(t, h, "wi_one", 1)
	seedWaitWorkItem(t, h, "wi_two", 2)
	seedWaitWorkItem(t, h, "wi_three", 3)
	token := seedWaitOperator(t, h, "wait_sel_tok")
	mcp := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(h.Primary), token)

	// Verify wait_for_changes is exposed in tools/list.
	listReply := mcp("tools/list", "", nil)
	if !strings.Contains(string(listReply.Result), `"wait_for_changes"`) {
		t.Fatalf("tools/list missing wait_for_changes: %s", string(listReply.Result))
	}

	// 1. Cursor-first bootstrap through actual MCP entry points: establish cursor, read work_item snapshot, mutate, then wait from cursor.
	zero := 0
	initial := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_one", "wi_two"},
		TimeoutSeconds: &zero,
	}))
	if initial.Cursor == "" || len(initial.Changes) != 0 || initial.TimedOut || initial.ResyncRequired {
		t.Fatalf("unexpected initial result: %+v", initial)
	}
	itemRaw := hubfixture.MCPData(t, mcp("tools/call", operatortool.WorkItem, map[string]any{
		"project_id": string(h.Project),
		"reference":  "wi_one",
	}), false)
	var itemSnap operatortool.WorkReadResult[operatortool.NativeItem]
	if err := json.Unmarshal(itemRaw, &itemSnap); err != nil {
		t.Fatalf("unmarshal work_item result: %v (raw=%s)", err, string(itemRaw))
	}
	if itemSnap.Data.ChangeSequence != initial.Sequence || itemSnap.Data.State != "Todo" {
		t.Fatalf("work_item bootstrap = %+v, want change_sequence=%d state=Todo", itemSnap.Data, initial.Sequence)
	}

	// Start blocking wait on [wi_one, wi_two].
	waitSec := 10
	type waitOut struct {
		reply hubfixture.MCPReply
		err   error
	}
	done := make(chan waitOut, 1)
	go func() {
		reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), hubfixture.MCPPath(h.Primary), token, operatortool.WaitForChangesArguments{
			ProjectID:      string(h.Project),
			WorkItemIDs:    []string{"wi_one", "wi_two"},
			Cursor:         initial.Cursor,
			TimeoutSeconds: &waitSec,
		})
		done <- waitOut{reply: reply, err: err}
	}()
	<-registered

	// Mutate unselected wi_three, then mutate selected wi_two; response must contain wi_two and not wi_three.
	updateWaitWorkItemState(t, h, "wi_three", "Done")
	updateWaitWorkItemState(t, h, "wi_two", "Done")

	got := <-done
	if got.err != nil {
		t.Fatalf("wait_for_changes error = %v", got.err)
	}
	changed := decodeWaitMCPResult(t, got.reply)
	if len(changed.Changes) == 0 || changed.Cursor == "" || changed.Sequence <= initial.Sequence {
		t.Fatalf("unexpected change result: %+v", changed)
	}
	for _, ch := range changed.Changes {
		if ch.WorkItemID == "wi_three" {
			t.Fatalf("unselected work item wi_three leaked into changes: %+v", changed.Changes)
		}
	}
	if changed.Changes[0].WorkItemID != "wi_two" || changed.Changes[0].State != "Done" {
		t.Fatalf("unexpected first change: %+v", changed.Changes[0])
	}

	// 2. work_item change_sequence bootstrap + two successive moves of wi_one (Todo -> Done -> Todo) before reconnect.
	beforeMovesRaw := hubfixture.MCPData(t, mcp("tools/call", operatortool.WorkItem, map[string]any{
		"project_id": string(h.Project),
		"reference":  "wi_one",
	}), false)
	var beforeMoves operatortool.WorkReadResult[operatortool.NativeItem]
	if err := json.Unmarshal(beforeMovesRaw, &beforeMoves); err != nil {
		t.Fatalf("unmarshal work_item before moves: %v", err)
	}
	if beforeMoves.Data.ChangeSequence < changed.Sequence {
		t.Fatalf("work_item change_sequence = %d, want >= %d", beforeMoves.Data.ChangeSequence, changed.Sequence)
	}
	updateWaitWorkItemState(t, h, "wi_one", "Done")
	updateWaitWorkItemState(t, h, "wi_one", "Todo")
	replayed := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_one", "wi_two"},
		AfterSequence:  &beforeMoves.Data.ChangeSequence,
		TimeoutSeconds: &waitSec,
	}))
	var states []string
	var revisions []int64
	for _, ch := range replayed.Changes {
		if ch.WorkItemID == "wi_one" && ch.Topic == "work_item" {
			states = append(states, ch.State)
			if ch.EntityRevision != nil {
				revisions = append(revisions, *ch.EntityRevision)
			}
		}
	}
	if len(states) != 2 || states[0] != "Done" || states[1] != "Todo" {
		t.Fatalf("two successive moves replayed states = %v (changes=%+v), want [Done, Todo]", states, replayed.Changes)
	}
	if len(revisions) != 2 || revisions[0] >= revisions[1] {
		t.Fatalf("two successive moves revisions = %v, want strictly increasing", revisions)
	}
}

func TestWaitForChangesIdleTimeoutCancellationAndReconnect(t *testing.T) {
	t.Parallel()
	waitTimerCh := make(chan time.Time, 1)
	registered := make(chan struct{}, 4)
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 5*time.Second {
						registered <- struct{}{}
						return hubdeps.Timer{C: waitTimerCh, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
				},
			},
		})
	})
	seedWaitWorkItem(t, h, "wi_alpha", 1)
	seedWaitWorkItem(t, h, "wi_beta", 2)
	token := seedWaitOperator(t, h, "wait_idle_tok")
	waitSec := 5

	// 1. Idle timeout returns empty result with timed_out=true and resumable cursor.
	type waitOut struct {
		reply hubfixture.MCPReply
		err   error
	}
	done := make(chan waitOut, 1)
	go func() {
		reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), hubfixture.MCPPath(h.Primary), token, operatortool.WaitForChangesArguments{
			ProjectID:      string(h.Project),
			WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
			TimeoutSeconds: &waitSec,
		})
		done <- waitOut{reply: reply, err: err}
	}()
	<-registered
	waitTimerCh <- h.Now().Add(5 * time.Second)
	got := <-done
	if got.err != nil {
		t.Fatalf("idle wait error = %v", got.err)
	}
	idle := decodeWaitMCPResult(t, got.reply)
	if !idle.TimedOut || len(idle.Changes) != 0 || idle.Cursor == "" || idle.ResyncRequired {
		t.Fatalf("unexpected idle result: %+v", idle)
	}

	// 2. Cancellation unblocks cleanly.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelDone := make(chan error, 1)
	go func() {
		_, err := waitMCPCallWithContext(cancelCtx, h.Handler(), hubfixture.MCPPath(h.Primary), token, operatortool.WaitForChangesArguments{
			ProjectID:      string(h.Project),
			WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
			Cursor:         idle.Cursor,
			TimeoutSeconds: &waitSec,
		})
		cancelDone <- err
	}()
	<-registered
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want context.Canceled", err)
	}

	// 3. Reconnect with a fresh MCP request resumes from saved cursor.
	updateWaitWorkItemState(t, h, "wi_alpha", "Done")
	mcp := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(h.Primary), token)
	resumed := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
		Cursor:         idle.Cursor,
		TimeoutSeconds: &waitSec,
	}))
	if len(resumed.Changes) == 0 || resumed.Changes[0].WorkItemID != "wi_alpha" || resumed.Changes[0].State != "Done" {
		t.Fatalf("reconnect missed change: %+v", resumed)
	}
}

func TestWaitForChangesExpiryGapPermissionsAndRevocation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	var clockMu sync.Mutex
	registered := make(chan struct{}, 2)
	recoveryCh := make(chan time.Time, 4)
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Clock = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 10*time.Second {
						registered <- struct{}{}
						return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
					}
					if dur >= 500*time.Millisecond {
						return hubdeps.Timer{C: recoveryCh, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
				},
			},
		})
	})
	seedWaitWorkItem(t, h, "wi_item", 1)
	token := seedWaitOperator(t, h, "wait_exp_tok")
	mcp := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(h.Primary), token)
	zero := 0

	base := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_item"},
		TimeoutSeconds: &zero,
	}))

	// 1. Cursor expiry returns resync_required=true with cursor_expired and a fresh cursor.
	clockMu.Lock()
	now = now.Add(workpage.WaitCursorTTL + time.Minute)
	clockMu.Unlock()
	expired := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         base.Cursor,
		TimeoutSeconds: &zero,
	}))
	if !expired.ResyncRequired || expired.ResyncReason != "cursor_expired" || len(expired.Changes) != 0 || expired.Cursor == "" {
		t.Fatalf("unexpected expired result: %+v", expired)
	}

	// 2. History gap (replay_floor > cursor.Sequence) returns resync_required=true with history_gap.
	if _, err := h.Admin.ExecContext(t.Context(), `UPDATE native_board_sequences SET sequence = sequence + 5, replay_floor = sequence + 5 WHERE organization_id = $1 AND project_id = $2`, h.Primary, h.Project); err != nil {
		t.Fatal(err)
	}
	gap := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         expired.Cursor,
		TimeoutSeconds: &zero,
	}))
	if !gap.ResyncRequired || gap.ResyncReason != "history_gap" || len(gap.Changes) != 0 || gap.Cursor == "" {
		t.Fatalf("unexpected gap result: %+v", gap)
	}

	// 3. Permission change (access revision bumped while still authorized) returns permissions_changed.
	if _, err := h.Admin.ExecContext(t.Context(), `INSERT INTO native_board_access_revisions(organization_id,subject_kind,subject_id,revision) VALUES($1,'organization',$1,1) ON CONFLICT(organization_id,subject_kind,subject_id) DO UPDATE SET revision = native_board_access_revisions.revision + 1`, h.Primary); err != nil {
		t.Fatal(err)
	}
	perm := decodeWaitMCPResult(t, mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         gap.Cursor,
		TimeoutSeconds: &zero,
	}))
	if !perm.ResyncRequired || perm.ResyncReason != "permissions_changed" || len(perm.Changes) != 0 || perm.Cursor == "" {
		t.Fatalf("unexpected permission change result: %+v", perm)
	}

	// 4. Nonexistent work item is rejected cleanly.
	notFoundReply := mcp("tools/call", operatortool.WaitForChanges, operatortool.WaitForChangesArguments{
		ProjectID:      string(h.Project),
		WorkItemIDs:    []string{"wi_nonexistent"},
		TimeoutSeconds: &zero,
	})
	hubfixture.MCPData(t, notFoundReply, true)

	// 5. Access revocation during an active wait fails closed with access denied.
	waitSec := 10
	type waitOut struct {
		reply hubfixture.MCPReply
		err   error
	}
	revokedDone := make(chan waitOut, 1)
	go func() {
		reply, err := waitMCPCallWithContext(t.Context(), h.Handler(), hubfixture.MCPPath(h.Primary), token, operatortool.WaitForChangesArguments{
			ProjectID:      string(h.Project),
			WorkItemIDs:    []string{"wi_item"},
			Cursor:         perm.Cursor,
			TimeoutSeconds: &waitSec,
		})
		revokedDone <- waitOut{reply: reply, err: err}
	}()
	<-registered
	clockMu.Lock()
	revokedAt := now
	clockMu.Unlock()
	if _, err := h.Admin.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at = $1 WHERE organization_id = $2 AND token_hash = $3`, revokedAt, h.Primary, apikey.HashToken(token)); err != nil {
		t.Fatal(err)
	}
	recoveryCh <- revokedAt.Add(time.Second)
	got := <-revokedDone
	if got.err != nil {
		t.Fatalf("revoked wait transport error = %v", got.err)
	}
	hubfixture.MCPData(t, got.reply, true)
}

func TestWaitForChangesManyIdleWaitersShareReadsAndHoldNoDBConnections(t *testing.T) {
	t.Parallel()
	const waiters = 16
	registered := make(chan struct{}, waiters)
	recoveryCh := make(chan time.Time, 8)
	now := time.Now().UTC().Truncate(time.Microsecond)

	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Clock = func() time.Time { return now }
		*cfg = hubserver.WithDeps(*cfg, hubdeps.Deps{
			DashboardDelivery: &hubdeps.DashboardDelivery{
				NewTimer: func(dur time.Duration) hubdeps.Timer {
					if dur == 20*time.Second {
						registered <- struct{}{}
						return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
					}
					if dur >= 500*time.Millisecond {
						return hubdeps.Timer{C: recoveryCh, Reset: func(time.Duration) {}, Stop: func() {}}
					}
					return hubdeps.Timer{C: make(chan time.Time), Reset: func(time.Duration) {}, Stop: func() {}}
				},
			},
		})
	})
	seedWaitWorkItem(t, h, "wi_shared", 1)
	token := seedWaitOperator(t, h, "wait_many_idle_tok")

	waitSec := 20
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	type waiterOutcome struct {
		reply hubfixture.MCPReply
		err   error
	}
	var wg sync.WaitGroup
	outcomes := make(chan waiterOutcome, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reply, err := waitMCPCallWithContext(ctx, h.Handler(), hubfixture.MCPPath(h.Primary), token, operatortool.WaitForChangesArguments{
				ProjectID:      string(h.Project),
				WorkItemIDs:    []string{"wi_shared"},
				TimeoutSeconds: &waitSec,
			})
			outcomes <- waiterOutcome{reply: reply, err: err}
		}()
	}
	for range waiters {
		select {
		case <-registered:
		case out := <-outcomes:
			t.Fatalf("waiter exited before registering: err=%v result=%s error=%s", out.err, string(out.reply.Result), string(out.reply.Error))
		}
	}

	// Verify 16 idle waiters settle to 0 active/in-transaction database connections and do not multiply snapshot reads.
	testenv.WaitUntil(t, t.Context(), func() error {
		var activeConns int
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state IN ('active', 'idle in transaction', 'idle in transaction (aborted)') AND pid <> pg_backend_pid()`).Scan(&activeConns); err != nil {
			return err
		}
		if activeConns != 0 {
			return fmt.Errorf("active/in-transaction DB connections while %d waiters idle = %d, want 0", waiters, activeConns)
		}
		return nil
	})

	workItemScans := func() int64 {
		t.Helper()
		if _, err := h.Admin.ExecContext(t.Context(), `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatal(err)
		}
		var scans int64
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(COALESCE(seq_scan, 0) + COALESCE(idx_scan, 0)), 0) FROM pg_stat_user_tables WHERE relname IN ('issues', 'native_board_items', 'native_board_deltas')`).Scan(&scans); err != nil {
			t.Fatal(err)
		}
		return scans
	}
	scansBefore := workItemScans()

	// Fire 5 idle recovery ticks across all 16 waiters and verify no work-item snapshot reads occur while idle.
	const ticks = 5
	for i := range ticks {
		recoveryCh <- now.Add(time.Duration(i+1) * time.Second)
	}
	testenv.WaitUntil(t, t.Context(), func() error {
		if len(recoveryCh) != 0 {
			return fmt.Errorf("waiting for %d recovery ticks to drain", len(recoveryCh))
		}
		var activeConns int
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND state IN ('active', 'idle in transaction', 'idle in transaction (aborted)') AND pid <> pg_backend_pid()`).Scan(&activeConns); err != nil {
			return err
		}
		if activeConns != 0 {
			return fmt.Errorf("active/in-transaction DB connections after idle ticks = %d, want 0", activeConns)
		}
		return nil
	})
	if scansAfter := workItemScans(); scansAfter != scansBefore {
		t.Fatalf("issues/board snapshot scans increased during %d idle ticks across %d waiters: before=%d after=%d", ticks, waiters, scansBefore, scansAfter)
	}

	// Verify a concurrent MCP read succeeds immediately while all 16 waiters remain idle.
	mcp := hubfixture.MCP(t, h.Handler(), hubfixture.MCPPath(h.Primary), token)
	listReply := mcp("tools/call", operatortool.WorkList, map[string]any{
		"project_id": string(h.Project),
	})
	hubfixture.MCPData(t, listReply, false)

	cancel()
	wg.Wait()
	close(outcomes)
	for out := range outcomes {
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("cancelled waiter error = %v, want context.Canceled", out.err)
		}
	}
}
