package runnerfleet

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	runnerDeltaRetention         = 2048
	runnerDeltaDefaultPruneBatch = 512
)

type runnerDeltaEntry struct {
	connectionStatus       *string
	priorConnectionStatus  *string
	routingState           *string
	configuredSlots        *int
	verifiedRunningRelease *string
	occupiedInvalidated    bool
	occupiedRevived        bool
	scheduleChanged        bool
	fields                 []string
}

func (e *runnerDeltaEntry) addField(field string) {
	if field != "" && !slices.Contains(e.fields, field) {
		e.fields = append(e.fields, field)
	}
}

type ChangeTracker struct {
	entries map[string]*runnerDeltaEntry
}

func (t *ChangeTracker) entry(runnerID string) *runnerDeltaEntry {
	if runnerID == "" {
		return nil
	}
	if t.entries == nil {
		t.entries = make(map[string]*runnerDeltaEntry)
	}
	e := t.entries[runnerID]
	if e == nil {
		e = &runnerDeltaEntry{}
		t.entries[runnerID] = e
	}
	return e
}

func (t *ChangeTracker) MarkConnectionStatus(runnerID, priorStatus, nextStatus string) {
	e := t.entry(runnerID)
	if e == nil || nextStatus == "" {
		return
	}
	if priorStatus != "" && e.priorConnectionStatus == nil {
		v := priorStatus
		e.priorConnectionStatus = &v
	}
	v := nextStatus
	e.connectionStatus = &v
	e.addField("connection_status")
}

func (t *ChangeTracker) MarkPriorConnectionStatus(runnerID, priorStatus string) {
	e := t.entry(runnerID)
	if e == nil || priorStatus == "" {
		return
	}
	if e.priorConnectionStatus == nil {
		v := priorStatus
		e.priorConnectionStatus = &v
	}
}

func (t *ChangeTracker) MarkRoutingState(runnerID, routingState string) {
	e := t.entry(runnerID)
	if e == nil || routingState == "" {
		return
	}
	v := routingState
	e.routingState = &v
	e.addField("routing_state")
}

func (t *ChangeTracker) MarkConfiguredSlots(runnerID string, configuredSlots int) {
	e := t.entry(runnerID)
	if e == nil {
		return
	}
	v := configuredSlots
	e.configuredSlots = &v
	e.addField("configured_slots")
}

func (t *ChangeTracker) MarkAvailabilitySchedule(runnerID string) {
	e := t.entry(runnerID)
	if e == nil {
		return
	}
	e.scheduleChanged = true
	e.addField("availability_schedule")
}

func (t *ChangeTracker) MarkVerifiedRelease(runnerID, release string) {
	e := t.entry(runnerID)
	if e == nil {
		return
	}
	v := release
	e.verifiedRunningRelease = &v
	e.addField("verified_running_release")
}

func (t *ChangeTracker) MarkOccupiedSlots(runnerID string, revived bool) {
	e := t.entry(runnerID)
	if e == nil {
		return
	}
	e.occupiedInvalidated = true
	e.addField("occupied_slots")
	if revived {
		e.occupiedRevived = true
		e.addField("occupied_slots_revived")
	}
}

func (t *ChangeTracker) resolveLeaseRunner(ctx context.Context, tx pgcore.Transaction, leaseID string, runnerID *string) string {
	if runnerID != nil && *runnerID != "" {
		return *runnerID
	}
	var assigned string
	if err := tx.DB.QueryRow(ctx, `SELECT runner_id FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2`, tx.Organization, leaseID).Scan(&assigned); err == nil {
		return assigned
	}
	return ""
}

func (t *ChangeTracker) MarkLeaseRunner(ctx context.Context, tx pgcore.Transaction, leaseID string, runnerID *string) {
	if t == nil {
		return
	}
	if id := t.resolveLeaseRunner(ctx, tx, leaseID, runnerID); id != "" {
		t.MarkOccupiedSlots(id, false)
	}
}

func (t *ChangeTracker) MarkLeaseLandingCapacity(ctx context.Context, tx pgcore.Transaction, prevLanding, nextLanding int64, leaseID string, currentRunnerID *string, fallbackRunnerID string) {
	if t == nil || prevLanding != 0 || nextLanding <= 0 {
		return
	}
	runnerID := currentRunnerID
	if runnerID == nil && fallbackRunnerID != "" {
		runnerID = &fallbackRunnerID
	}
	t.MarkLeaseRunner(ctx, tx, leaseID, runnerID)
}

func (t *ChangeTracker) MarkRevivedLease(ctx context.Context, tx pgcore.Transaction, leaseID string, runnerID *string) {
	if t == nil {
		return
	}
	if id := t.resolveLeaseRunner(ctx, tx, leaseID, runnerID); id != "" {
		t.MarkOccupiedSlots(id, true)
	}
}

func (t *ChangeTracker) MarkExpiredLease(ctx context.Context, tx pgcore.Transaction, leaseID string, runnerID *string) {
	if t == nil {
		return
	}
	if id := t.resolveLeaseRunner(ctx, tx, leaseID, runnerID); id != "" {
		if e := t.entry(id); e != nil {
			e.occupiedInvalidated = true
			e.addField("occupied_slots")
			e.addField("occupied_slots_expired")
		}
	}
}

func (t *ChangeTracker) MarkMutatedLease(ctx context.Context, tx pgcore.Transaction, operation, leaseID string, runnerID *string, wasExpired bool, prevLanding, nextLanding int64) {
	if t == nil {
		return
	}
	switch {
	case operation == "release":
		t.MarkLeaseRunner(ctx, tx, leaseID, runnerID)
	case operation == "expire":
		t.MarkExpiredLease(ctx, tx, leaseID, runnerID)
	case operation == "renew" && wasExpired:
		t.MarkRevivedLease(ctx, tx, leaseID, runnerID)
	case operation == "renew" && prevLanding == 0 && nextLanding > 0:
		t.MarkLeaseRunner(ctx, tx, leaseID, runnerID)
	}
}

func (t *ChangeTracker) MarkClaimedLease(ctx context.Context, tx pgcore.Transaction, leaseID, runnerID string, now time.Time, expiredSameRunner bool) error {
	if t == nil || runnerID == "" {
		return nil
	}
	revived := expiredSameRunner
	if !revived {
		var hasExpired bool
		if err := tx.DB.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM leases WHERE organization_id=$1 AND runner_id=$2 AND released_at IS NULL AND expires_at<=$3)`,
			tx.Organization, runnerID, now,
		).Scan(&hasExpired); err != nil {
			return pgcore.MapError(ctx, err)
		}
		revived = hasExpired
	}
	t.MarkOccupiedSlots(runnerID, revived)
	return nil
}

func (t *ChangeTracker) MarkIssueWorkflowStateChange(ctx context.Context, tx pgcore.Transaction, prevState, nextState *string, issueID int64, now time.Time) error {
	if t == nil || isMergingWorkflowState(prevState) == isMergingWorkflowState(nextState) {
		return nil
	}
	return t.MarkIssueLandingLeaseRunner(ctx, tx, issueID, now)
}

func isMergingWorkflowState(state *string) bool {
	return state != nil && strings.EqualFold(strings.TrimSpace(*state), "merging")
}

func (t *ChangeTracker) MarkIssueLandingLeaseRunner(ctx context.Context, tx pgcore.Transaction, issueID int64, now time.Time) error {
	if t == nil {
		return nil
	}
	var runnerID string
	err := tx.DB.QueryRow(ctx,
		`SELECT COALESCE(l.runner_id, a.runner_id, '')
		 FROM leases l
		 LEFT JOIN runner_lease_assignments a ON a.organization_id=l.organization_id AND a.lease_id=l.lease_id
		 WHERE l.organization_id=$1 AND l.issue_id=$2 AND l.released_at IS NULL AND l.expires_at>$3 AND l.landing_capacity=0 AND l.session_id LIKE 'landing/%'
		 LIMIT 1`,
		tx.Organization, issueID, now,
	).Scan(&runnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if runnerID != "" {
		t.MarkOccupiedSlots(runnerID, false)
	}
	return nil
}

func (t *ChangeTracker) MarkWorkItemLandingLeaseRunner(ctx context.Context, tx pgcore.Transaction, projectID tracker.ProjectID, workItemID tracker.NativeWorkItemID, now time.Time) error {
	if t == nil {
		return nil
	}
	var runnerID string
	err := tx.DB.QueryRow(ctx,
		`SELECT COALESCE(l.runner_id, a.runner_id, '')
		 FROM issues i
		 JOIN leases l ON l.organization_id=i.organization_id AND l.issue_id=i.id
		 LEFT JOIN runner_lease_assignments a ON a.organization_id=l.organization_id AND a.lease_id=l.lease_id
		 WHERE i.organization_id=$1 AND i.project_id=$2 AND i.native_id=$3
		   AND l.released_at IS NULL AND l.expires_at>$4 AND l.landing_capacity=0 AND l.session_id LIKE 'landing/%'
		 LIMIT 1`,
		tx.Organization, projectID, workItemID, now,
	).Scan(&runnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if runnerID != "" {
		t.MarkOccupiedSlots(runnerID, false)
	}
	return nil
}

func (t *ChangeTracker) MarkChangeLandingLeaseRunners(ctx context.Context, tx pgcore.Transaction, projectID tracker.ProjectID, changeID string, now time.Time) error {
	if t == nil {
		return nil
	}
	rows, err := tx.DB.Query(ctx,
		`SELECT DISTINCT COALESCE(l.runner_id, a.runner_id, '')
		 FROM change_issue_links link
		 JOIN issues i ON i.organization_id=link.organization_id AND i.project_id=link.project_id AND i.native_id=link.work_item_id
		 JOIN leases l ON l.organization_id=i.organization_id AND l.issue_id=i.id
		 LEFT JOIN runner_lease_assignments a ON a.organization_id=l.organization_id AND a.lease_id=l.lease_id
		 WHERE link.organization_id=$1 AND link.project_id=$2 AND link.change_id=$3
		   AND l.released_at IS NULL AND l.expires_at>$4 AND l.landing_capacity=0 AND l.session_id LIKE 'landing/%'`,
		tx.Organization, projectID, changeID, now,
	)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var runnerID string
		if err := rows.Scan(&runnerID); err != nil {
			return pgcore.MapError(ctx, err)
		}
		if runnerID != "" {
			t.MarkOccupiedSlots(runnerID, false)
		}
	}
	return pgcore.MapError(ctx, rows.Err())
}

func (t *ChangeTracker) MarkTokenRunner(ctx context.Context, tx pgcore.Transaction, tokenID string) {
	if t == nil {
		return
	}
	var runnerID string
	if err := tx.DB.QueryRow(ctx, `SELECT runner_id FROM runner_identities WHERE organization_id=$1 AND token_id=$2`, tx.Organization, tokenID).Scan(&runnerID); err == nil && runnerID != "" {
		t.MarkConnectionStatus(runnerID, "", "revoked")
	}
}

func (t *ChangeTracker) Flush(ctx context.Context, tx pgcore.Transaction, now time.Time) (bool, error) {
	if len(t.entries) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(t.entries))
	for id := range t.entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var head int64
	wrote := false
	for _, id := range ids {
		e := t.entries[id]
		if e == nil || len(e.fields) == 0 {
			continue
		}
		if e.priorConnectionStatus != nil && (e.connectionStatus == nil || (*e.priorConnectionStatus != *e.connectionStatus && *e.connectionStatus == "online")) {
			priorDelta := runnerstore.ChangeDelta{
				RunnerID:         id,
				ConnectionStatus: e.priorConnectionStatus,
				ChangedFields:    []string{"connection_status", "connection_status_prior"},
				OccurredAt:       now,
			}
			if err := insertRunnerChangeDelta(ctx, tx, priorDelta, &head); err != nil {
				return false, err
			}
		}
		fields := slices.Clone(e.fields)
		slices.Sort(fields)
		delta := runnerstore.ChangeDelta{
			RunnerID:               id,
			ConnectionStatus:       e.connectionStatus,
			RoutingState:           e.routingState,
			ConfiguredSlots:        e.configuredSlots,
			VerifiedRunningRelease: e.verifiedRunningRelease,
			ChangedFields:          fields,
			OccurredAt:             now,
		}
		if err := insertRunnerChangeDelta(ctx, tx, delta, &head); err != nil {
			return false, err
		}
		wrote = true
	}
	t.entries = nil
	return wrote, nil
}

func insertRunnerChangeDelta(ctx context.Context, tx pgcore.Transaction, delta runnerstore.ChangeDelta, head *int64) error {
	if err := tx.DB.QueryRow(ctx,
		`INSERT INTO runner_change_sequences(organization_id,sequence,replay_floor) VALUES($1,1,0)
		 ON CONFLICT(organization_id) DO UPDATE SET sequence=runner_change_sequences.sequence+1
		 RETURNING sequence`,
		tx.Organization,
	).Scan(head); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx,
		`INSERT INTO runner_change_deltas(organization_id,sequence,runner_id,connection_status,routing_state,occupied_slots,configured_slots,verified_running_release,changed_fields,occurred_at)
		 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		tx.Organization, *head, delta.RunnerID, delta.ConnectionStatus, delta.RoutingState, delta.OccupiedSlots, delta.ConfiguredSlots, delta.VerifiedRunningRelease, strings.Join(delta.ChangedFields, ","), delta.OccurredAt,
	); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func TrimRunnerChangeDeltas(ctx context.Context, tx pgcore.Transaction, readOnly bool, limit int) (int, error) {
	if readOnly {
		return 0, viewstore.ErrInvalidView
	}
	if limit <= 0 {
		limit = runnerDeltaDefaultPruneBatch
	}
	var head int64
	err := tx.DB.QueryRow(ctx,
		`SELECT sequence FROM runner_change_sequences WHERE organization_id=$1 AND sequence>$2 FOR UPDATE SKIP LOCKED`,
		tx.Organization, runnerDeltaRetention,
	).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return trimRunnerDeltas(ctx, tx, head, limit)
}

func trimRunnerDeltas(ctx context.Context, tx pgcore.Transaction, head int64, limit int) (int, error) {
	if head <= runnerDeltaRetention {
		return 0, nil
	}
	rows, err := tx.DB.Query(ctx,
		`SELECT ctid,sequence FROM runner_change_deltas WHERE organization_id=$1 AND sequence>0 AND sequence<=$2 ORDER BY sequence LIMIT $3`,
		tx.Organization, head-runnerDeltaRetention, limit,
	)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var ctids []pgtype.TID
	var floor int64
	for rows.Next() {
		var id pgtype.TID
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return 0, pgcore.MapError(ctx, err)
		}
		ctids = append(ctids, id)
		floor = seq
	}
	if err := rows.Err(); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	rows.Close()
	if len(ctids) == 0 {
		return 0, nil
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_change_deltas WHERE organization_id=$1 AND ctid=ANY($2::tid[])`, tx.Organization, ctids); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `UPDATE runner_change_sequences SET replay_floor=GREATEST(replay_floor,$2) WHERE organization_id=$1`, tx.Organization, floor); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return len(ctids), nil
}

func ReplaceRunnerUpdateObservationTracked(ctx context.Context, tx pgcore.Transaction, identity runnerstore.Identity, runnerID string, observation *runnerauth.UpdateObservation, now time.Time, tracker *ChangeTracker) error {
	var prevVersion string
	var prevVerified bool
	if tracker != nil {
		if err := tx.DB.QueryRow(ctx, `SELECT running_version,running_verified_release FROM runner_update_observations WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID).Scan(&prevVersion, &prevVerified); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return pgcore.MapError(ctx, err)
		}
	}
	if err := ReplaceRunnerUpdateObservation(ctx, tx, identity, runnerID, observation); err != nil {
		return err
	}
	if tracker == nil {
		return nil
	}
	nextVersion := ""
	nextVerified := false
	if observation != nil && observation.Running.VerifiedRelease {
		nextVersion = observation.Running.Version
		nextVerified = true
	}
	if prevVerified != nextVerified || (nextVerified && prevVersion != nextVersion) {
		tracker.MarkVerifiedRelease(runnerID, nextVersion)
		credRevoked, credCreatedAt, credExpiresAt, err := runnerTokenStatus(ctx, tx, identity.TokenID, identity.CreatedAt)
		if err != nil {
			return err
		}
		currentConn := runnerstore.ObserveConnectionStatus(identity.LastHeartbeatAt, identity.ExpiresAt, identity.RemovedAt, credRevoked, credCreatedAt, credExpiresAt, now)
		if currentConn != "online" {
			tracker.MarkPriorConnectionStatus(runnerID, currentConn)
		}
	}
	return nil
}

func IdentityChangedFields(prevHeartbeat time.Time, prevState string, prevCapacity int64, next runnerstore.Identity) []string {
	var fields []string
	wasOnline := !prevHeartbeat.IsZero() && !next.LastHeartbeatAt.Before(prevHeartbeat) && next.LastHeartbeatAt.Before(prevHeartbeat.Add(runnerauth.HeartbeatTimeout))
	if !wasOnline {
		fields = append(fields, "connection_status")
	}
	if prevState != next.State {
		fields = append(fields, "routing_state")
	}
	if prevCapacity != next.CapacityLimit {
		fields = append(fields, "configured_slots")
	}
	return fields
}

func runnerTokenStatus(ctx context.Context, tx pgcore.Transaction, tokenID string, fallbackCreatedAt time.Time) (bool, time.Time, *time.Time, error) {
	var revoked bool
	var createdAt time.Time
	var expiresAt pgtype.Timestamptz
	err := tx.DB.QueryRow(ctx, `SELECT revoked_at IS NOT NULL, created_at, expires_at FROM api_tokens WHERE organization_id=$1 AND id=$2`, tx.Organization, tokenID).Scan(&revoked, &createdAt, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, fallbackCreatedAt, nil, nil
	}
	if err != nil {
		return false, time.Time{}, nil, pgcore.MapError(ctx, err)
	}
	var expires *time.Time
	if expiresAt.Valid {
		t := expiresAt.Time
		expires = &t
	}
	return revoked, createdAt, expires, nil
}

type routingSnapshot struct {
	state           string
	capacityLimit   int64
	avail           runnerstore.Availability
	lastHeartbeatAt time.Time
	expiresAt       time.Time
	removedAt       *time.Time
	tokenID         string
	createdAt       time.Time
}

func runnerRoutingSnapshot(ctx context.Context, tx pgcore.Transaction, runnerID string) (routingSnapshot, bool, error) {
	var snap routingSnapshot
	var removedAt pgtype.Timestamptz
	var windows, slotKeys []string
	var slotValues []int64
	err := tx.DB.QueryRow(ctx,
		`SELECT r.state,r.capacity_limit,r.availability_timezone,r.availability_hard_deadline,
		        r.last_heartbeat_at,r.expires_at,r.removed_at,r.token_id,r.created_at,
		        ARRAY(SELECT window_spec FROM runner_availability_windows w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY position),
		        ARRAY(SELECT slot_key FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key),
		        ARRAY(SELECT capacity FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key)
		 FROM runner_identities r
		 WHERE r.organization_id=$1 AND r.runner_id=$2`,
		tx.Organization, runnerID,
	).Scan(
		&snap.state, &snap.capacityLimit, &snap.avail.Timezone, &snap.avail.HardDeadline,
		&snap.lastHeartbeatAt, &snap.expiresAt, &removedAt, &snap.tokenID, &snap.createdAt,
		&windows, &slotKeys, &slotValues,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return routingSnapshot{}, false, nil
	}
	if err != nil {
		return routingSnapshot{}, false, pgcore.MapError(ctx, err)
	}
	if removedAt.Valid {
		t := removedAt.Time
		snap.removedAt = &t
	}
	snap.avail.Windows = windows
	if len(slotKeys) > 0 {
		snap.avail.WindowSlots = make(map[string]int, len(slotKeys))
		for i, key := range slotKeys {
			snap.avail.WindowSlots[key] = int(slotValues[i])
		}
	}
	return snap, true, nil
}

func recordIdentityChanges(ctx context.Context, tx pgcore.Transaction, prevHeartbeat, prevExpiresAt time.Time, prevRemovedAt *time.Time, prevState string, prevCapacity int64, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	if tracker == nil {
		return nil
	}
	fields := IdentityChangedFields(prevHeartbeat, prevState, prevCapacity, row)
	if len(fields) == 0 {
		return nil
	}
	connMarked := false
	if slices.Contains(fields, "connection_status") {
		credRevoked, credCreatedAt, credExpiresAt, err := runnerTokenStatus(ctx, tx, row.TokenID, row.CreatedAt)
		if err != nil {
			return err
		}
		priorStatus := runnerstore.ObserveConnectionStatus(prevHeartbeat, prevExpiresAt, prevRemovedAt, credRevoked, credCreatedAt, credExpiresAt, now)
		nextStatus := runnerstore.ObserveConnectionStatus(row.LastHeartbeatAt, row.ExpiresAt, row.RemovedAt, credRevoked, credCreatedAt, credExpiresAt, now)
		if priorStatus != nextStatus {
			tracker.MarkConnectionStatus(row.RunnerID, priorStatus, nextStatus)
			connMarked = true
		}
	}
	if slices.Contains(fields, "routing_state") || slices.Contains(fields, "configured_slots") {
		snap, ok, err := runnerRoutingSnapshot(ctx, tx, row.RunnerID)
		if err != nil {
			return err
		}
		if ok {
			routingState, configuredSlots := runnerstore.ObserveRouting(row.State, row.CapacityLimit, snap.avail, now)
			if slices.Contains(fields, "routing_state") {
				tracker.MarkRoutingState(row.RunnerID, routingState)
			}
			if slices.Contains(fields, "configured_slots") {
				tracker.MarkConfiguredSlots(row.RunnerID, configuredSlots)
			}
			if !connMarked {
				credRevoked, credCreatedAt, credExpiresAt, err := runnerTokenStatus(ctx, tx, row.TokenID, row.CreatedAt)
				if err != nil {
					return err
				}
				currentConn := runnerstore.ObserveConnectionStatus(row.LastHeartbeatAt, row.ExpiresAt, row.RemovedAt, credRevoked, credCreatedAt, credExpiresAt, now)
				if currentConn != "online" {
					tracker.MarkPriorConnectionStatus(row.RunnerID, currentConn)
				}
			}
		}
	}
	return nil
}

func UpdateRunnerIdentityTracked(ctx context.Context, tx pgcore.Transaction, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	var prevHeartbeat, prevExpiresAt time.Time
	var prevRemovedAt pgtype.Timestamptz
	var prevState string
	var prevCapacity int64
	hasPrev := false
	if tracker != nil {
		err := tx.DB.QueryRow(ctx, `SELECT last_heartbeat_at,expires_at,removed_at,state,capacity_limit FROM runner_identities WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, row.RunnerID).Scan(&prevHeartbeat, &prevExpiresAt, &prevRemovedAt, &prevState, &prevCapacity)
		if err == nil {
			hasPrev = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return pgcore.MapError(ctx, err)
		}
	}
	if err := UpdateRunnerIdentity(ctx, tx, row); err != nil {
		return err
	}
	if !hasPrev {
		return nil
	}
	var removedAt *time.Time
	if prevRemovedAt.Valid {
		t := prevRemovedAt.Time
		removedAt = &t
	}
	return recordIdentityChanges(ctx, tx, prevHeartbeat, prevExpiresAt, removedAt, prevState, prevCapacity, row, now, tracker)
}

func AssignRunnerLeaseTracked(ctx context.Context, tx pgcore.Transaction, readOnly bool, heartbeat *runnerstore.Identity, row runnerstore.LeaseAssignment, tracker *ChangeTracker) error {
	if err := AssignRunnerLease(ctx, tx, readOnly, heartbeat, row); err != nil {
		return err
	}
	if tracker != nil {
		tracker.MarkOccupiedSlots(row.RunnerID, false)
	}
	return nil
}

func RemoveRunnerIdentityTracked(ctx context.Context, tx pgcore.Transaction, id string, at time.Time, tracker *ChangeTracker) error {
	if err := RemoveRunnerIdentity(ctx, tx, id, at); err != nil {
		return err
	}
	if tracker != nil {
		tracker.MarkConnectionStatus(id, "", "revoked")
	}
	return nil
}

func ReloadRunnerIdentity(ctx context.Context, tx pgcore.Transaction, runnerID string) (runnerstore.Identity, error) {
	current, err := ScanIdentity(ctx, tx.DB.QueryRow(ctx, IdentitySelect+`runner_id=$2`, tx.Organization, runnerID))
	if err != nil {
		return runnerstore.Identity{}, err
	}
	current.ProjectIDs, err = RoutingProjects(ctx, tx, &current, runnerstore.MaxRunnerProjectList)
	if err != nil {
		return runnerstore.Identity{}, err
	}
	return current, nil
}

func UpdateHeartbeatIdentityTracked(ctx context.Context, tx pgcore.Transaction, target *runnerstore.Identity, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	prev := *target
	if err := UpdateRunnerIdentity(ctx, tx, row); err != nil {
		return err
	}
	if err := recordIdentityChanges(ctx, tx, prev.LastHeartbeatAt, prev.ExpiresAt, prev.RemovedAt, prev.State, prev.CapacityLimit, row, now, tracker); err != nil {
		return err
	}
	target.DisplayName = row.DisplayName
	target.CapacityLimit = row.CapacityLimit
	target.ReportedCapacity = row.ReportedCapacity
	target.OS = row.OS
	target.Architecture = row.Architecture
	target.AntigravityHome = row.AntigravityHome
	target.LastHeartbeatAt = pgtransport.Timestamp(row.LastHeartbeatAt)
	target.ExpiresAt = pgtransport.Timestamp(row.ExpiresAt)
	return nil
}

func UpdateRunnerRoutingTracked(ctx context.Context, tx pgcore.Transaction, expectedRevision int64, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	var snap routingSnapshot
	hasPrev := false
	if tracker != nil {
		var err error
		snap, hasPrev, err = runnerRoutingSnapshot(ctx, tx, row.RunnerID)
		if err != nil {
			return err
		}
	}
	if err := UpdateRunnerRouting(ctx, tx, expectedRevision, row); err != nil {
		return err
	}
	if tracker == nil || !hasPrev {
		return nil
	}
	beforeRouting, beforeSlots := runnerstore.ObserveRouting(snap.state, snap.capacityLimit, snap.avail, now)
	normalized := row.Normalized()
	afterRouting, afterSlots := runnerstore.ObserveRouting(normalized.State, normalized.CapacityLimit, normalized.Availability, now)
	changed := false
	if beforeRouting != afterRouting {
		tracker.MarkRoutingState(row.RunnerID, afterRouting)
		changed = true
	}
	if beforeSlots != afterSlots {
		tracker.MarkConfiguredSlots(row.RunnerID, afterSlots)
		changed = true
	}
	if !availabilityEqual(snap.avail, normalized.Availability) {
		tracker.MarkAvailabilitySchedule(row.RunnerID)
		changed = true
	}
	if changed {
		credRevoked, credCreatedAt, credExpiresAt, err := runnerTokenStatus(ctx, tx, snap.tokenID, snap.createdAt)
		if err != nil {
			return err
		}
		currentConn := runnerstore.ObserveConnectionStatus(snap.lastHeartbeatAt, snap.expiresAt, snap.removedAt, credRevoked, credCreatedAt, credExpiresAt, now)
		if currentConn != "online" {
			tracker.MarkPriorConnectionStatus(row.RunnerID, currentConn)
		}
	}
	return nil
}

func availabilityEqual(a, b runnerstore.Availability) bool {
	return a.Timezone == b.Timezone &&
		a.HardDeadline == b.HardDeadline &&
		slices.Equal(a.Windows, b.Windows) &&
		maps.Equal(a.WindowSlots, b.WindowSlots)
}

func RunnerChangeDeliveryState(ctx context.Context, tx pgcore.Transaction, subjects []viewstore.BoardDeliverySubject, now time.Time) (runnerstore.RunnerDeliveryState, error) {
	var state runnerstore.RunnerDeliveryState
	if err := checkPage(len(subjects)); err != nil {
		return state, err
	}
	ids, hashes, users, memberships, sessions := make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects))
	for i, subject := range subjects {
		ids[i], hashes[i], users[i], memberships[i], sessions[i] = subject.CredentialID, subject.CredentialHash, subject.UserID, subject.MembershipID, subject.SessionHash
	}
	rows, err := tx.DB.Query(ctx, `WITH org_state AS MATERIALIZED (
 SELECT coalesce(r.sequence,0) AS head,coalesce(r.replay_floor,0) AS floor,
        coalesce((SELECT revision FROM native_board_access_revisions WHERE organization_id=$1 AND subject_kind='organization' AND subject_id=$1),0) AS access_revision
 FROM (VALUES (1)) seed(value)
 LEFT JOIN runner_change_sequences r ON r.organization_id=$1
)
SELECT o.head,o.floor,o.access_revision,
       coalesce((SELECT revision FROM native_board_access_revisions WHERE organization_id=$1 AND subject_kind='token' AND subject_id=q.credential_id),0),
       coalesce((SELECT revision FROM native_board_access_revisions WHERE organization_id=$1 AND subject_kind='member' AND subject_id=q.user_id),0),
       coalesce((SELECT revision FROM native_board_access_revisions WHERE organization_id=$1 AND subject_kind='token' AND subject_id=m.principal_id),0),
       coalesce(t.token_hash=q.credential_hash AND t.revoked_at IS NULL AND t.created_at<=$7
         AND (t.expires_at IS NULL OR t.expires_at>$7)
         AND (q.user_id='' OR (m.active AND m.membership_id=q.membership_id AND principal.id IS NOT NULL AND principal.revoked_at IS NULL
           AND (t.id=m.principal_id OR (t.hosted_user_id=q.user_id AND t.hosted_membership_id=m.membership_id))))
         AND (q.session_hash='' OR (h.identity_subject=q.user_id AND h.revoked_at IS NULL AND h.expires_at>$7 AND h.identity_expires_at>$7
           AND (COALESCE(m.sessions_revoked_before,CASE WHEN NOT m.active THEN m.updated_at END) IS NULL
             OR h.identity_created_at>COALESCE(m.sessions_revoked_before,CASE WHEN NOT m.active THEN m.updated_at END)))),false),
       least(t.expires_at,h.expires_at,h.identity_expires_at),
       coalesce(t.scope,''),coalesce(t.operator_key_scope,''),coalesce(t.operator_project_access,''),coalesce(t.native_only,false),
       coalesce(m.role,''),coalesce(m.principal_id,'')
 FROM org_state o
 CROSS JOIN unnest($2::text[],$3::text[],$4::text[],$5::text[],$6::text[]) WITH ORDINALITY
 AS q(credential_id,credential_hash,user_id,membership_id,session_hash,ordinal)
 LEFT JOIN LATERAL (SELECT id,token_hash,revoked_at,created_at,expires_at,hosted_user_id,hosted_membership_id,scope,operator_key_scope,operator_project_access,native_only
   FROM api_tokens WHERE organization_id=$1 AND id=q.credential_id OFFSET 0) t ON true
 LEFT JOIN LATERAL (SELECT active,membership_id,principal_id,role,sessions_revoked_before,updated_at
   FROM hosted_members WHERE organization_id=$1 AND user_id=q.user_id OFFSET 0) m ON true
 LEFT JOIN LATERAL (SELECT id,revoked_at FROM api_tokens WHERE organization_id=$1 AND id=m.principal_id OFFSET 0) principal ON true
 LEFT JOIN LATERAL (SELECT identity_subject,revoked_at,expires_at,identity_created_at,identity_expires_at
   FROM hosted_sessions WHERE organization_id=$1 AND token_hash=q.session_hash OFFSET 0) h ON true
 ORDER BY q.ordinal`, tx.Organization, ids, hashes, users, memberships, sessions, now)
	if err != nil {
		return state, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	state.Access = make([]viewstore.BoardDeliveryAccess, 0, len(subjects))
	for rows.Next() {
		var access viewstore.BoardDeliveryAccess
		var expires *time.Time
		if err := rows.Scan(&state.Head.Sequence, &state.Head.ReplayFloor,
			&access.Revisions[0], &access.Revisions[1], &access.Revisions[2], &access.Revisions[3], &access.Live, &expires,
			&access.CredentialScope, &access.CredentialKeyScope, &access.CredentialProjectAccess, &access.CredentialNativeOnly,
			&access.MemberRole, &access.MemberPrincipalID); err != nil {
			return runnerstore.RunnerDeliveryState{}, pgcore.MapError(ctx, err)
		}
		if expires != nil {
			access.ExpiresAt = *expires
		}
		state.Access = append(state.Access, access)
	}
	if err := rows.Err(); err != nil {
		return runnerstore.RunnerDeliveryState{}, pgcore.MapError(ctx, err)
	}
	return state, nil
}

func RunnerChangeDeltas(ctx context.Context, tx pgcore.Transaction, after, head int64, runnerIDs []string, limit int) ([]runnerstore.ChangeDelta, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	if len(runnerIDs) == 0 || after >= head {
		return []runnerstore.ChangeDelta{}, nil
	}
	rows, err := tx.DB.Query(ctx,
		`SELECT sequence,runner_id,connection_status,routing_state,occupied_slots,configured_slots,verified_running_release,changed_fields,occurred_at
		 FROM runner_change_deltas
		 WHERE organization_id=$1 AND sequence>$2 AND sequence<=$3 AND runner_id=ANY($4::text[])
		 ORDER BY sequence
		 LIMIT $5`,
		tx.Organization, after, head, runnerIDs, limit,
	)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	deltas := []runnerstore.ChangeDelta{}
	for rows.Next() {
		var d runnerstore.ChangeDelta
		var rawFields string
		if err := rows.Scan(&d.Sequence, &d.RunnerID, &d.ConnectionStatus, &d.RoutingState, &d.OccupiedSlots, &d.ConfiguredSlots, &d.VerifiedRunningRelease, &rawFields, &d.OccurredAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if rawFields != "" {
			d.ChangedFields = strings.Split(rawFields, ",")
		}
		deltas = append(deltas, d)
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return deltas, nil
}

const RunnerWaitRecordsSQL = `SELECT r.runner_id,r.machine_id,r.state,r.capacity_limit,r.availability_timezone,r.availability_hard_deadline,
        r.last_heartbeat_at,r.expires_at,r.removed_at,
        coalesce(c.revoked_at IS NOT NULL,true),coalesce(c.created_at,r.created_at),c.expires_at,
        coalesce(u.running_version,''),coalesce(u.running_verified_release,false),
        (SELECT l.expires_at FROM leases l WHERE l.organization_id=r.organization_id AND l.runner_id=r.runner_id AND l.runner_id IS NOT NULL AND l.expires_at<=$3 AND (l.released_at IS NULL OR l.release_reason='expired') ORDER BY l.expires_at DESC LIMIT 1),
        ARRAY(SELECT window_spec FROM runner_availability_windows w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY position),
        ARRAY(SELECT slot_key FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key),
        ARRAY(SELECT capacity FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key)
 FROM runner_identities r
 LEFT JOIN api_tokens c ON c.organization_id=r.organization_id AND c.id=r.token_id
 LEFT JOIN runner_update_observations u ON u.organization_id=r.organization_id AND u.runner_id=r.runner_id
 WHERE r.organization_id=$1 AND r.runner_id=ANY($2::text[])
 ORDER BY r.runner_id`

func RunnerWaitRecords(ctx context.Context, tx pgcore.Transaction, runnerIDs []string, now time.Time) ([]runnerstore.WaitRunnerRecord, error) {
	if len(runnerIDs) == 0 || len(runnerIDs) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, RunnerWaitRecordsSQL, tx.Organization, runnerIDs, now)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	records := make([]runnerstore.WaitRunnerRecord, 0, len(runnerIDs))
	index := make(map[string]int, len(runnerIDs))
	for rows.Next() {
		var rec runnerstore.WaitRunnerRecord
		var removedAt, credExpires, latestExpiredLease pgtype.Timestamptz
		var windows, slotKeys []string
		var slotValues []int64
		if err := rows.Scan(
			&rec.RunnerID, &rec.MachineID, &rec.State, &rec.CapacityLimit,
			&rec.Availability.Timezone, &rec.Availability.HardDeadline,
			&rec.LastHeartbeatAt, &rec.ExpiresAt, &removedAt,
			&rec.CredentialRevoked, &rec.CredentialCreatedAt, &credExpires,
			&rec.RunningVersion, &rec.VerifiedRelease,
			&latestExpiredLease,
			&windows, &slotKeys, &slotValues,
		); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if removedAt.Valid {
			t := removedAt.Time
			rec.RemovedAt = &t
		}
		if credExpires.Valid {
			t := credExpires.Time
			rec.CredentialExpiresAt = &t
		}
		if latestExpiredLease.Valid {
			rec.LatestExpiredLeaseAt = latestExpiredLease.Time
		}
		rec.Availability.Windows = windows
		if len(slotKeys) > 0 {
			rec.Availability.WindowSlots = make(map[string]int, len(slotKeys))
			for i, key := range slotKeys {
				rec.Availability.WindowSlots[key] = int(slotValues[i])
			}
		}
		index[rec.RunnerID] = len(records)
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	rows.Close()
	if len(records) == 0 {
		return records, nil
	}

	leasesByRunner, err := activeWaitRunnerLeases(ctx, tx, runnerIDs, now)
	if err != nil {
		return nil, err
	}
	for runnerID, leases := range leasesByRunner {
		if pos, ok := index[runnerID]; ok {
			records[pos].Leases = leases
		}
	}
	return records, nil
}

func activeWaitRunnerLeases(ctx context.Context, tx pgcore.Transaction, runnerIDs []string, now time.Time) (map[string][]runnerstore.WaitRunnerLease, error) {
	leaseRows, err := tx.DB.Query(ctx,
		`SELECT l.runner_id,l.lease_id,i.project_id,
		        CASE WHEN l.landing_capacity>0 OR (lower(trim(coalesce(i.workflow_state_name,'')))='merging' AND landing_policy.gate_github_pull_request IS FALSE) THEN i.project_id ELSE '' END,
		        l.session_id,l.landing_capacity,l.expires_at
		 FROM leases l
		 JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id
		 LEFT JOIN LATERAL (
		  SELECT approved.gate_github_pull_request
		  FROM change_issue_links link
		  JOIN change_requests change ON change.organization_id=link.organization_id AND change.project_id=link.project_id AND change.id=link.change_id
		  JOIN change_versions version ON version.organization_id=change.organization_id AND version.change_id=change.id AND version.id=change.current_version_id
		  JOIN policy_revisions approved ON approved.organization_id=version.organization_id AND approved.project_id=i.project_id AND approved.policy_id=version.policy_revision_id
		  JOIN projects project ON project.organization_id=i.organization_id AND project.id=i.project_id AND project.profile IN ('native','github_compatible')
		  WHERE l.landing_capacity=0 AND lower(trim(coalesce(i.workflow_state_name,'')))='merging'
		    AND link.organization_id=i.organization_id AND link.project_id=i.project_id AND link.work_item_id=i.native_id
		  ORDER BY link.created_at DESC,link.change_id DESC LIMIT 1
		 ) landing_policy ON true
		 WHERE l.organization_id=$1 AND l.runner_id=ANY($2::text[]) AND l.runner_id IS NOT NULL AND l.released_at IS NULL AND l.expires_at>$3
		 ORDER BY l.runner_id,l.lease_id`,
		tx.Organization, runnerIDs, now,
	)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer leaseRows.Close()
	leasesByRunner := make(map[string][]runnerstore.WaitRunnerLease, len(runnerIDs))
	for leaseRows.Next() {
		var runnerID string
		var lease runnerstore.WaitRunnerLease
		if err := leaseRows.Scan(&runnerID, &lease.LeaseID, &lease.ProjectID, &lease.CapacityProject, &lease.SessionID, &lease.LandingCapacity, &lease.ExpiresAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		leasesByRunner[runnerID] = append(leasesByRunner[runnerID], lease)
	}
	if err := leaseRows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return leasesByRunner, nil
}

type HeartbeatSnapshotRows struct {
	Machine         leasestore.Machine
	PolicyID        string
	Allowed         bool
	HasRepositories bool
	HasUpdate       bool
	HasUrgent       bool
	Repositories    runnerstore.RepositoryList
	Slots           []runnerauth.ClaimSlot
}

func ReadHeartbeatSnapshotRows(ctx context.Context, tx pgcore.Transaction, identity *runnerstore.Identity, project tracker.ProjectID, now time.Time) (HeartbeatSnapshotRows, error) {
	query := `WITH routing AS MATERIALIZED (` + RoutingProjectsSQL + `), slots AS MATERIALIZED (
 SELECT l.lease_id,COALESCE(a.runner_id,'') AS runner_id FROM leases l
 LEFT JOIN runner_lease_assignments a ON a.organization_id=l.organization_id AND a.lease_id=l.lease_id
 WHERE l.organization_id=$1 AND l.machine_id=$8 AND l.released_at IS NULL AND l.expires_at>$9
 ORDER BY l.lease_id LIMIT 10001
 ) SELECT kind,keys,counts,flags,instants FROM (
 SELECT kind,ARRAY[key,value] AS keys,ARRAY[number::bigint] AS counts,ARRAY[]::boolean[] AS flags,ARRAY[]::timestamptz[] AS instants FROM routing
 UNION ALL
 SELECT 5,ARRAY[m.id,m.hostname,m.display_name,m.version,m.sprite_name,COALESCE(policy.policy_id,''),COALESCE(repositories.request_id,''),COALESCE(repositories.reason,'')],ARRAY[m.capacity],
 ARRAY[EXISTS (` + strings.NewReplacer("$3", "$7", "$4", "$9").Replace(ProjectAuthorizedSQL) + `),
 repositories.runner_id IS NOT NULL,COALESCE(repositories.pending,false),
 EXISTS(SELECT 1 FROM runner_update_desired WHERE organization_id=$1 AND runner_id=$2) OR EXISTS(SELECT 1 FROM runner_update_observations WHERE organization_id=$1 AND runner_id=$2),
 EXISTS(SELECT 1 FROM runner_urgent_updates WHERE organization_id=$1)],ARRAY[m.sprite_woken_at,m.sprite_wake_failed_at,repositories.listed_at]
 FROM machines m LEFT JOIN runner_repository_lists repositories ON repositories.organization_id=$1 AND repositories.runner_id=$2
 LEFT JOIN (SELECT r.policy_id FROM project_policies p JOIN policy_revisions r ON r.organization_id=p.organization_id AND r.project_id=p.project_id AND r.policy_id=p.policy_id WHERE p.organization_id=$1 AND p.project_id=$7) policy ON true
 WHERE m.organization_id=$1 AND m.id=$8
 UNION ALL SELECT 6,ARRAY[lease_id,runner_id],ARRAY[]::bigint[],ARRAY[]::boolean[],ARRAY[]::timestamptz[] FROM slots
 ) snapshot_rows ORDER BY kind,keys[1],counts[1]`
	rows, err := tx.DB.Query(ctx, query, tx.Organization, identity.RunnerID, identity.TokenID, identity.Scope, runnerstore.MaxRunnerProjectList+1, runnerstore.MaxRunnerProjectRanks+1, project, string(identity.MachineID), now)
	if err != nil {
		return HeartbeatSnapshotRows{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	identity.Availability.Windows = nil
	identity.Availability.WindowSlots = map[string]int{}
	identity.ProjectCapacityLimits = map[tracker.ProjectID]int{}
	identity.ProjectRanks = map[tracker.ProjectID]int{}
	identity.ProjectIDs = []tracker.ProjectID{}
	var result HeartbeatSnapshotRows
	foundMachine := false
	for rows.Next() {
		var kind int
		var keys []string
		var counts []int64
		var flags []bool
		var instants []*time.Time
		if err := rows.Scan(&kind, &keys, &counts, &flags, &instants); err != nil {
			return HeartbeatSnapshotRows{}, pgcore.MapError(ctx, err)
		}
		switch kind {
		case 0, 1, 2, 3, 4:
			if len(keys) != 2 || len(counts) != 1 {
				return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
			}
			number := int(counts[0])
			switch kind {
			case 0:
				if number != len(identity.Availability.Windows) {
					return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
				}
				identity.Availability.Windows = append(identity.Availability.Windows, keys[1])
			case 1:
				identity.Availability.WindowSlots[keys[0]] = number
			case 2:
				identity.ProjectCapacityLimits[tracker.ProjectID(keys[0])] = number
			case 3:
				identity.ProjectRanks[tracker.ProjectID(keys[0])] = number
				if len(identity.ProjectRanks) > runnerstore.MaxRunnerProjectRanks {
					return HeartbeatSnapshotRows{}, runnerstore.ErrInvalidRecord
				}
			case 4:
				identity.ProjectIDs = append(identity.ProjectIDs, tracker.ProjectID(keys[0]))
				if len(identity.ProjectIDs) > runnerstore.MaxRunnerProjectList {
					return HeartbeatSnapshotRows{}, runnerstore.ErrLimitExceeded
				}
			}
		case 5:
			if foundMachine || len(keys) != 8 || len(counts) != 1 || len(flags) != 5 || len(instants) != 3 {
				return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
			}
			foundMachine = true
			result.Machine = leasestore.Machine{OrganizationID: tx.Organization, ID: keys[0], Hostname: keys[1], DisplayName: keys[2], Version: keys[3], SpriteName: keys[4], Capacity: counts[0], SpriteWokenAt: instants[0], SpriteWakeFailedAt: instants[1]}
			result.PolicyID = keys[5]
			result.Allowed = flags[0]
			result.HasRepositories = flags[1]
			result.HasUpdate = flags[3]
			result.HasUrgent = flags[4]
			result.Repositories = runnerstore.RepositoryList{OrganizationID: tx.Organization, RunnerID: identity.RunnerID, RequestID: keys[6], Reason: keys[7], Pending: flags[2], ListedAt: instants[2]}
		case 6:
			if len(keys) != 2 {
				return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
			}
			result.Slots = append(result.Slots, runnerauth.ClaimSlot{ID: tracker.LeaseID(keys[0]), RunnerID: keys[1]})
			if len(result.Slots) > 10000 {
				return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
			}
		default:
			return HeartbeatSnapshotRows{}, corestore.ErrInvalidPage
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return HeartbeatSnapshotRows{}, err
	}
	if !foundMachine {
		return HeartbeatSnapshotRows{}, corestore.ErrNotFound
	}
	return result, nil
}

const HeartbeatPreloadSQL = `SELECT ARRAY[COALESCE(r.request_id,''),COALESCE(r.reason,'')],ARRAY[r.runner_id IS NOT NULL,COALESCE(r.pending,false),
 EXISTS(SELECT 1 FROM runner_update_desired WHERE organization_id=$1 AND runner_id=$2) OR EXISTS(SELECT 1 FROM runner_update_observations WHERE organization_id=$1 AND runner_id=$2),
 EXISTS(SELECT 1 FROM runner_urgent_updates WHERE organization_id=$1)],ARRAY[r.listed_at]
 FROM (SELECT 1) seed LEFT JOIN runner_repository_lists r ON r.organization_id=$1 AND r.runner_id=$2
 UNION ALL
 SELECT ARRAY[code,project_id,subject,check_name,error_output,fix_command,message,fix_hint],ARRAY[cached_capabilities],ARRAY[reported_at,first_seen]
 FROM (SELECT * FROM runner_problem_reports WHERE organization_id=$1 AND runner_id=$2 ORDER BY code,project_id,subject,check_name LIMIT 129) problems`

type HeartbeatPreloadRows struct {
	HasRepositories bool
	HasUpdate       bool
	HasUrgent       bool
	Repositories    runnerstore.RepositoryList
	Problems        []runnerauth.Problem
}

func ReadHeartbeatRows(ctx context.Context, organization tracker.OrganizationID, runnerID string, results pgx.BatchResults) (HeartbeatPreloadRows, error) {
	rows, err := results.Query()
	if err != nil {
		return HeartbeatPreloadRows{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var result HeartbeatPreloadRows
	for rows.Next() {
		var values []string
		var flags []bool
		var times []*time.Time
		if err := rows.Scan(&values, &flags, &times); err != nil {
			rows.Close()
			return HeartbeatPreloadRows{}, pgcore.MapError(ctx, err)
		}
		if len(flags) == 4 {
			result.HasRepositories, result.HasUpdate, result.HasUrgent = flags[0], flags[2], flags[3]
			result.Repositories = runnerstore.RepositoryList{OrganizationID: organization, RunnerID: runnerID, RequestID: values[0], Reason: values[1], Pending: flags[1], ListedAt: times[0]}
		} else {
			if len(result.Problems) == runnerstore.MaxStoredProblems {
				rows.Close()
				return HeartbeatPreloadRows{}, corestore.ErrInvalidPage
			}
			result.Problems = append(result.Problems, runnerauth.Problem{Code: values[0], ProjectID: values[1], Subject: values[2], Check: values[3], ErrorOutput: values[4], FixCommand: values[5], Message: values[6], FixHint: values[7], ReportedAt: *times[0], FirstSeen: *times[1], CachedCapabilities: flags[0]})
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return HeartbeatPreloadRows{}, err
	}
	return result, nil
}

type heartbeatCredentialRow struct {
	pgx.Row
	credential *accessstore.Credential
}

func (r heartbeatCredentialRow) Scan(dest ...any) error {
	c := r.credential
	dest = append(dest, &c.OrganizationID, &c.ID, &c.Name, &c.Hash, &c.Fingerprint, &c.Scope, &c.NativeOnly, &c.CreatedAt, &c.UpdatedAt, &c.RotatedAt, &c.RevokedAt, &c.ExpiresAt, &c.LastUsedAt, &c.UserID, &c.MembershipID, &c.KeyScope, &c.ProjectAccess, &c.Kind)
	return r.Row.Scan(dest...)
}

func ReadHeartbeatSnapshotIdentity(ctx context.Context, tx pgcore.Transaction, credentialID, runnerID string) (runnerstore.Identity, accessstore.Credential, error) {
	columns, _, ok := strings.Cut(strings.TrimPrefix(IdentitySelect, "SELECT "), " FROM ")
	if !ok {
		return runnerstore.Identity{}, accessstore.Credential{}, corestore.ErrInvalidPage
	}
	query := "SELECT r." + strings.ReplaceAll(columns, ",", ",r.") + `,c.organization_id,c.id,c.name,c.token_hash,c.token_fingerprint,c.scope,c.native_only,c.created_at,c.updated_at,c.rotated_at,c.revoked_at,c.expires_at,c.last_used_at,c.hosted_user_id,c.hosted_membership_id,c.operator_key_scope,c.operator_project_access,c.key_kind FROM runner_identities r JOIN api_tokens c ON c.organization_id=r.organization_id AND c.id=r.token_id WHERE r.organization_id=$1 AND r.token_id=$2 AND r.runner_id=$3`
	var credential accessstore.Credential
	identity, err := ScanIdentity(ctx, heartbeatCredentialRow{Row: tx.DB.QueryRow(ctx, query, tx.Organization, credentialID, runnerID), credential: &credential})
	if err != nil {
		return runnerstore.Identity{}, accessstore.Credential{}, err
	}
	return identity, credential, nil
}
