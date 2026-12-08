package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func waitToolCall(t *testing.T, args operatortool.WaitForChangesArguments) operatortool.Call {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return operatortool.Call{Name: operatortool.WaitForChanges, Arguments: raw}
}

func decodeWaitResult(t *testing.T, result operatortool.Result) operatortool.WaitForChangesResult {
	t.Helper()
	var out operatortool.WaitForChangesResult
	if err := json.Unmarshal(result.Content, &out); err != nil {
		t.Fatalf("unmarshal wait result: %v (raw=%s)", err, string(result.Content))
	}
	return out
}

func waitUpdateWorkItemState(t *testing.T, f hostedSecurityFixture, id tracker.NativeWorkItemID, state string) int64 {
	t.Helper()
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
		row, err := w.WorkItem(t.Context(), f.project, id)
		if err != nil {
			return err
		}
		row.WorkflowStateName = new(state)
		row.UpdatedAt = f.service.config.Clock()
		_, err = w.UpdateWorkItem(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return dashboardPostgresHead(t, f)
}

func waitOperatorToken(t *testing.T, f hostedSecurityFixture, user hostedSecurityUser, rawToken string) string {
	t.Helper()
	f.service.config.SecretKeys = secretTestKeys(t, "1", "1")
	now := f.service.config.Clock().Add(-time.Minute)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), user.identity.Subject)
		if err != nil {
			return err
		}
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: "org_security",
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

func waitForSubscriptions(t *testing.T, d *dashboardDelivery, want int) {
	t.Helper()
	testenv.WaitUntil(t, t.Context(), func() error {
		d.mu.Lock()
		n := d.subs.Len()
		d.mu.Unlock()
		if n != want {
			return errors.New("waiting for subscriptions")
		}
		return nil
	})
}

func TestWaitForChangesSelectionAndRegistrationRace(t *testing.T) {
	t.Parallel()
	f, user, d := controlledPostgresDelivery(t, hubdeps.DashboardDelivery{})
	dashboardPostgresAppend(t, f, "one")
	dashboardPostgresAppend(t, f, "two")
	dashboardPostgresAppend(t, f, "three")

	token := waitOperatorToken(t, f, user, "wait_operator_tok")
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), "org_security", apikey.HashToken(token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := f.service.withOperatorCatalog(changeOperatorContext(t, f.service, token, "org_security"), credential, "org_security")
	exec := hostedOperatorExecutor{service: f.service}

	// Verify tool discovery and entry-key support include wait_for_changes.
	tools, err := (nativeOperatorExecutor{service: f.service}).ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	found := false
	for _, tool := range tools {
		if tool.Name == operatortool.WaitForChanges {
			found = true
			break
		}
	}
	if !found || !entryKeyToolSupported(operatortool.WaitForChanges) {
		t.Fatal("wait_for_changes missing from ListTools or entryKeyToolSupported")
	}

	// Establish initial cursor with timeout_seconds=0.
	zero := 0
	initialRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_one", "wi_two"},
		TimeoutSeconds: &zero,
	}))
	if err != nil {
		t.Fatalf("initial wait_for_changes error = %v", err)
	}
	initial := decodeWaitResult(t, initialRes)
	if initial.Cursor == "" || len(initial.Changes) != 0 || initial.TimedOut || initial.ResyncRequired {
		t.Fatalf("unexpected initial result: %+v", initial)
	}

	// Start a blocking wait on [wi_one, wi_two].
	waitSec := 10
	done := make(chan struct {
		res operatortool.Result
		err error
	}, 1)
	go func() {
		res, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
			ProjectID:      string(f.project),
			WorkItemIDs:    []string{"wi_one", "wi_two"},
			Cursor:         initial.Cursor,
			TimeoutSeconds: &waitSec,
		}))
		done <- struct {
			res operatortool.Result
			err error
		}{res, err}
	}()
	waitForSubscriptions(t, d, 1)

	// Unselected wi_three changes: waiter must stay blocked and not wake.
	waitUpdateWorkItemState(t, f, "wi_three", "In Progress")
	pumpHostedDelivery(t, d)
	select {
	case got := <-done:
		t.Fatalf("waiter woke on unselected work item: %+v err=%v", got.res, got.err)
	default:
	}

	// Selected wi_two transitions: waiter wakes with compact change and next cursor.
	waitUpdateWorkItemState(t, f, "wi_two", "In Progress")
	pumpHostedDelivery(t, d)
	got := <-done
	if got.err != nil {
		t.Fatalf("wait_for_changes error = %v", got.err)
	}
	changed := decodeWaitResult(t, got.res)
	if len(changed.Changes) == 0 || changed.Changes[0].WorkItemID != "wi_two" || changed.Changes[0].State != "In Progress" || changed.Cursor == "" || changed.Sequence <= initial.Sequence {
		t.Fatalf("unexpected change result: %+v", changed)
	}

	// Change during registration: mutate wi_one after initial.Sequence, then call with after_sequence.
	afterSeq := changed.Sequence
	waitUpdateWorkItemState(t, f, "wi_one", "Done")
	raceRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_one", "wi_two"},
		AfterSequence:  &afterSeq,
		TimeoutSeconds: &waitSec,
	}))
	if err != nil {
		t.Fatalf("after_sequence wait_for_changes error = %v", err)
	}
	raced := decodeWaitResult(t, raceRes)
	if len(raced.Changes) == 0 || raced.Changes[0].WorkItemID != "wi_one" || raced.Changes[0].State != "Done" {
		t.Fatalf("change during registration was missed: %+v", raced)
	}
}

func TestWaitForChangesIdleTimeoutCancellationAndReconnect(t *testing.T) {
	t.Parallel()
	timerCh := make(chan time.Time, 1)
	f, user, d := controlledPostgresDelivery(t, hubdeps.DashboardDelivery{
		NewTimer: func(time.Duration) hubdeps.Timer {
			return hubdeps.Timer{C: timerCh, Reset: func(time.Duration) {}, Stop: func() {}}
		},
	})
	dashboardPostgresAppend(t, f, "alpha")
	dashboardPostgresAppend(t, f, "beta")

	token := waitOperatorToken(t, f, user, "wait_operator_tok")
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), "org_security", apikey.HashToken(token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := f.service.withOperatorCatalog(changeOperatorContext(t, f.service, token, "org_security"), credential, "org_security")
	exec := hostedOperatorExecutor{service: f.service}
	waitSec := 5

	// 1. Idle timeout returns empty result with timed_out=true and resumable cursor.
	done := make(chan struct {
		res operatortool.Result
		err error
	}, 1)
	go func() {
		res, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
			ProjectID:      string(f.project),
			WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
			TimeoutSeconds: &waitSec,
		}))
		done <- struct {
			res operatortool.Result
			err error
		}{res, err}
	}()
	waitForSubscriptions(t, d, 1)
	timerCh <- f.service.config.Clock().Add(5 * time.Second)
	got := <-done
	if got.err != nil {
		t.Fatalf("idle wait error = %v", got.err)
	}
	idle := decodeWaitResult(t, got.res)
	if !idle.TimedOut || len(idle.Changes) != 0 || idle.Cursor == "" || idle.ResyncRequired {
		t.Fatalf("unexpected idle result: %+v", idle)
	}
	waitForSubscriptions(t, d, 0)

	// 2. Cancellation removes waiter cleanly.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelDone := make(chan error, 1)
	go func() {
		_, err := exec.Execute(cancelCtx, waitToolCall(t, operatortool.WaitForChangesArguments{
			ProjectID:      string(f.project),
			WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
			Cursor:         idle.Cursor,
			TimeoutSeconds: &waitSec,
		}))
		cancelDone <- err
	}()
	waitForSubscriptions(t, d, 1)
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel error = %v, want context.Canceled", err)
	}
	waitForSubscriptions(t, d, 0)

	// 3. Reconnect with a fresh operator connection context resumes from saved cursor.
	waitUpdateWorkItemState(t, f, "wi_alpha", "Done")
	reconnectCtx := changeOperatorContext(t, f.service, token, "org_security")
	resumedRes, err := exec.Execute(reconnectCtx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_alpha", "wi_beta"},
		Cursor:         idle.Cursor,
		TimeoutSeconds: &waitSec,
	}))
	if err != nil {
		t.Fatalf("reconnect wait_for_changes error = %v", err)
	}
	resumed := decodeWaitResult(t, resumedRes)
	if len(resumed.Changes) == 0 || resumed.Changes[0].WorkItemID != "wi_alpha" || resumed.Changes[0].State != "Done" {
		t.Fatalf("reconnect missed change: %+v", resumed)
	}
}

func TestWaitForChangesExpiryGapPermissionsAndRevocation(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	var clockMu sync.Mutex
	f, user, d := controlledPostgresDelivery(t, hubdeps.DashboardDelivery{})
	f.service.config.Clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	dashboardPostgresAppend(t, f, "item")
	token := waitOperatorToken(t, f, user, "wait_operator_tok")
	credential, _, err := f.service.authenticateTenantAPIHash(t.Context(), "org_security", apikey.HashToken(token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := f.service.withOperatorCatalog(changeOperatorContext(t, f.service, token, "org_security"), credential, "org_security")
	exec := hostedOperatorExecutor{service: f.service}
	zero := 0

	baseRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_item"},
		TimeoutSeconds: &zero,
	}))
	if err != nil {
		t.Fatalf("base wait_for_changes error = %v", err)
	}
	base := decodeWaitResult(t, baseRes)

	// 1. Cursor expiry returns resync_required=true with cursor_expired and a fresh cursor.
	clockMu.Lock()
	now = now.Add(workpage.WaitCursorTTL + time.Minute)
	clockMu.Unlock()
	expiredRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         base.Cursor,
		TimeoutSeconds: &zero,
	}))
	if err != nil {
		t.Fatalf("expired cursor wait_for_changes error = %v", err)
	}
	expired := decodeWaitResult(t, expiredRes)
	if !expired.ResyncRequired || expired.ResyncReason != "cursor_expired" || len(expired.Changes) != 0 || expired.Cursor == "" {
		t.Fatalf("unexpected expired result: %+v", expired)
	}

	// 2. History gap (replay_floor > cursor.Sequence) returns resync_required=true with history_gap.
	admin := usagePostgresAdmin(t, f.service)
	if _, err := admin.ExecContext(t.Context(), `UPDATE native_board_sequences SET sequence = sequence + 5, replay_floor = sequence + 5 WHERE organization_id = 'org_security' AND project_id = $1`, f.project); err != nil {
		t.Fatal(err)
	}
	gapRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         expired.Cursor,
		TimeoutSeconds: &zero,
	}))
	if err != nil {
		t.Fatalf("history gap wait_for_changes error = %v", err)
	}
	gap := decodeWaitResult(t, gapRes)
	if !gap.ResyncRequired || gap.ResyncReason != "history_gap" || len(gap.Changes) != 0 || gap.Cursor == "" {
		t.Fatalf("unexpected gap result: %+v", gap)
	}

	// 3. Permission change (access revision bumped while still authorized) returns permissions_changed.
	if _, err := admin.ExecContext(t.Context(), `INSERT INTO native_board_access_revisions(organization_id,subject_kind,subject_id,revision) VALUES('org_security','organization','org_security',1) ON CONFLICT(organization_id,subject_kind,subject_id) DO UPDATE SET revision = native_board_access_revisions.revision + 1`); err != nil {
		t.Fatal(err)
	}
	permRes, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_item"},
		Cursor:         gap.Cursor,
		TimeoutSeconds: &zero,
	}))
	if err != nil {
		t.Fatalf("permission change wait_for_changes error = %v", err)
	}
	perm := decodeWaitResult(t, permRes)
	if !perm.ResyncRequired || perm.ResyncReason != "permissions_changed" || len(perm.Changes) != 0 || perm.Cursor == "" {
		t.Fatalf("unexpected permission change result: %+v", perm)
	}

	// 4. Cross-project / nonexistent work item is rejected cleanly.
	if _, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
		ProjectID:      string(f.project),
		WorkItemIDs:    []string{"wi_nonexistent"},
		TimeoutSeconds: &zero,
	})); !errors.Is(err, explain.ErrNotFound) {
		t.Fatalf("nonexistent item error = %v, want explain.ErrNotFound", err)
	}

	// 5. Access revocation during an active wait immediately fails with ErrAccessDenied.
	waitSec := 10
	revokedDone := make(chan error, 1)
	go func() {
		_, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
			ProjectID:      string(f.project),
			WorkItemIDs:    []string{"wi_item"},
			Cursor:         perm.Cursor,
			TimeoutSeconds: &waitSec,
		}))
		revokedDone <- err
	}()
	waitForSubscriptions(t, d, 1)
	if _, err := admin.ExecContext(t.Context(), `UPDATE api_tokens SET revoked_at = $1 WHERE organization_id = 'org_security' AND token_hash = $2`, now, apikey.HashToken(token)); err != nil {
		t.Fatal(err)
	}
	pumpHostedDelivery(t, d)
	if err := <-revokedDone; !errors.Is(err, operatortool.ErrAccessDenied) {
		t.Fatalf("revoked wait error = %v, want ErrAccessDenied", err)
	}
	waitForSubscriptions(t, d, 0)
}

type countingWaitRepository struct {
	tenantstore.Repository
	snapshot       tenantstore.SnapshotRepository
	deliveryStates atomic.Int64
	boardDeltas    atomic.Int64
	boardPages     atomic.Int64
}

type countingWaitReader struct {
	tenantstore.Reader
	parent *countingWaitRepository
}

func (r *countingWaitRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, w corestore.Workload, fn func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, org, w, func(reader tenantstore.Reader) error {
		return fn(countingWaitReader{Reader: reader, parent: r})
	})
}

func (r *countingWaitRepository) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, w corestore.Workload, fn func(tenantstore.Reader) error) error {
	return r.snapshot.ReadTenantSnapshot(ctx, org, w, func(reader tenantstore.Reader) error {
		return fn(countingWaitReader{Reader: reader, parent: r})
	})
}

func (r countingWaitReader) BoardDeliveryState(ctx context.Context, project tracker.ProjectID, subjects []viewstore.BoardDeliverySubject, now time.Time) (viewstore.BoardDeliveryState, error) {
	r.parent.deliveryStates.Add(1)
	return r.Reader.(viewstore.BoardDeliveryReader).BoardDeliveryState(ctx, project, subjects, now)
}

func (r countingWaitReader) BoardDeltas(ctx context.Context, project tracker.ProjectID, after int64, limit int) ([]viewstore.BoardDelta, error) {
	r.parent.boardDeltas.Add(1)
	return r.Reader.BoardDeltas(ctx, project, after, limit)
}

func (r countingWaitReader) BoardPage(ctx context.Context, selection viewstore.BoardSelection) ([]viewstore.BoardRecord, error) {
	r.parent.boardPages.Add(1)
	return r.Reader.BoardPage(ctx, selection)
}

func TestWaitForChangesManyIdleWaitersShareReadsAndHoldNoDBConnections(t *testing.T) {
	t.Parallel()
	f, user, d := controlledPostgresDelivery(t, hubdeps.DashboardDelivery{})
	dashboardPostgresAppend(t, f, "shared")

	counting := &countingWaitRepository{
		Repository: f.service.config.TenantRepository,
		snapshot:   f.service.config.TenantRepository.(tenantstore.SnapshotRepository),
	}
	f.service.config.TenantRepository = counting

	const waiters = 16
	waitSec := 20
	exec := hostedOperatorExecutor{service: f.service}
	token := waitOperatorToken(t, f, user, "wait_operator_tok")
	ctx, cancel := context.WithCancel(changeOperatorContext(t, f.service, token, "org_security"))
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, waiters)
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := exec.Execute(ctx, waitToolCall(t, operatortool.WaitForChangesArguments{
				ProjectID:      string(f.project),
				WorkItemIDs:    []string{"wi_shared"},
				TimeoutSeconds: &waitSec,
			}))
			errs <- err
		}()
	}
	waitForSubscriptions(t, d, waiters)

	// Reset counters after registration completes.
	counting.deliveryStates.Store(0)
	counting.boardDeltas.Store(0)
	counting.boardPages.Store(0)

	// Verify zero database connections are held while 16 waiters are idle.
	if acquired := f.service.database.postgres.Stats().AcquiredConns(); acquired != 0 {
		t.Fatalf("AcquiredConns while %d waiters idle = %d, want 0", waiters, acquired)
	}

	// Pump 5 idle ticks across all 16 waiters: 1 batched BoardDeliveryState per tick, 0 BoardDeltas, 0 BoardPage.
	const ticks = 5
	for range ticks {
		pumpHostedDelivery(t, d)
	}
	if got := counting.deliveryStates.Load(); got != ticks {
		t.Fatalf("BoardDeliveryState calls across %d idle ticks for %d waiters = %d, want %d", ticks, waiters, got, ticks)
	}
	if got := counting.boardDeltas.Load(); got != 0 {
		t.Fatalf("BoardDeltas calls while idle = %d, want 0", got)
	}
	if got := counting.boardPages.Load(); got != 0 {
		t.Fatalf("BoardPage snapshot calls while idle = %d, want 0", got)
	}
	if acquired := f.service.database.postgres.Stats().AcquiredConns(); acquired != 0 {
		t.Fatalf("AcquiredConns after idle ticks = %d, want 0", acquired)
	}

	cancel()
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter error = %v, want context.Canceled", err)
		}
	}
	waitForSubscriptions(t, d, 0)
}
