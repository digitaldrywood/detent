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
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const runnerDeltaRetention = 2048

type ChangeTracker struct {
	changes       map[string][]string
	prior         map[string]runnerstore.ObservedState
	revivedLeases map[string]map[string]struct{}
}

func (t *ChangeTracker) MarkPrior(runnerID string, state runnerstore.ObservedState) {
	if runnerID == "" {
		return
	}
	if t.prior == nil {
		t.prior = make(map[string]runnerstore.ObservedState)
	}
	if _, exists := t.prior[runnerID]; !exists {
		t.prior[runnerID] = state
	}
}

func (t *ChangeTracker) Mark(runnerID string, fields ...string) {
	if runnerID == "" {
		return
	}
	if t.changes == nil {
		t.changes = make(map[string][]string)
	}
	existing := t.changes[runnerID]
	for _, field := range fields {
		if field != "" && !slices.Contains(existing, field) {
			existing = append(existing, field)
		}
	}
	t.changes[runnerID] = existing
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
	if id := t.resolveLeaseRunner(ctx, tx, leaseID, runnerID); id != "" {
		t.Mark(id, "occupied_slots")
	}
}

func (t *ChangeTracker) MarkRevivedLease(ctx context.Context, tx pgcore.Transaction, leaseID string, runnerID *string) {
	id := t.resolveLeaseRunner(ctx, tx, leaseID, runnerID)
	if id == "" {
		return
	}
	t.Mark(id, "occupied_slots")
	if t.revivedLeases == nil {
		t.revivedLeases = make(map[string]map[string]struct{})
	}
	if t.revivedLeases[id] == nil {
		t.revivedLeases[id] = make(map[string]struct{})
	}
	t.revivedLeases[id][leaseID] = struct{}{}
}

func (t *ChangeTracker) MarkMutatedLease(ctx context.Context, tx pgcore.Transaction, operation, leaseID string, runnerID *string, wasExpired bool, prevLanding, nextLanding int64) {
	switch {
	case operation == "release" || operation == "expire":
		t.MarkLeaseRunner(ctx, tx, leaseID, runnerID)
	case operation == "renew" && wasExpired:
		t.MarkRevivedLease(ctx, tx, leaseID, runnerID)
	case operation == "renew" && prevLanding == 0 && nextLanding > 0:
		t.MarkLeaseRunner(ctx, tx, leaseID, runnerID)
	}
}

func (t *ChangeTracker) MarkClaimedLease(ctx context.Context, tx pgcore.Transaction, leaseID, runnerID string, now time.Time, expiredSameRunner bool) error {
	if runnerID == "" {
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
	if revived {
		t.MarkRevivedLease(ctx, tx, leaseID, &runnerID)
		return nil
	}
	t.Mark(runnerID, "occupied_slots")
	return nil
}

func (t *ChangeTracker) MarkTokenRunner(ctx context.Context, tx pgcore.Transaction, tokenID string) {
	var runnerID string
	if err := tx.DB.QueryRow(ctx, `SELECT runner_id FROM runner_identities WHERE organization_id=$1 AND token_id=$2`, tx.Organization, tokenID).Scan(&runnerID); err == nil && runnerID != "" {
		t.Mark(runnerID, "connection_status")
	}
}

func (t *ChangeTracker) Flush(ctx context.Context, tx pgcore.Transaction, now time.Time) (bool, error) {
	if len(t.changes) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(t.changes))
	for id := range t.changes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	records, err := RunnerWaitRecords(ctx, tx, ids, now)
	if err != nil {
		return false, err
	}
	byID := make(map[string]runnerstore.WaitRunnerRecord, len(records))
	for _, rec := range records {
		byID[rec.RunnerID] = rec
	}
	var head int64
	wrote := false
	for _, id := range ids {
		rec, ok := byID[id]
		if !ok {
			continue
		}
		obs, _ := rec.Observe(now)
		fields := slices.Clone(t.changes[id])
		slices.Sort(fields)
		if revived := t.revivedLeases[id]; len(revived) > 0 {
			priorRec := rec
			priorRec.Leases = make([]runnerstore.WaitRunnerLease, 0, len(rec.Leases))
			for _, lease := range rec.Leases {
				if _, skip := revived[lease.LeaseID]; !skip {
					priorRec.Leases = append(priorRec.Leases, lease)
				}
			}
			priorObs, _ := priorRec.Observe(now)
			if len(runnerstore.DiffObservedState(priorObs, obs)) == 0 {
				continue
			}
			if priorObs.OccupiedSlots < obs.OccupiedSlots {
				if err := insertRunnerChangeDelta(ctx, tx, id, priorObs, []string{"occupied_slots"}, now, &head); err != nil {
					return false, err
				}
			}
		}
		if prior, hasPrior := t.prior[id]; hasPrior {
			if len(runnerstore.DiffObservedState(prior, obs)) == 0 {
				continue
			}
			if prior.ConnectionStatus != obs.ConnectionStatus && obs.ConnectionStatus == "online" {
				if err := insertRunnerChangeDelta(ctx, tx, id, prior, []string{"connection_status"}, now, &head); err != nil {
					return false, err
				}
			}
		}
		if err := insertRunnerChangeDelta(ctx, tx, id, obs, fields, now, &head); err != nil {
			return false, err
		}
		wrote = true
	}
	t.changes = nil
	t.prior = nil
	t.revivedLeases = nil
	return wrote, nil
}

func insertRunnerChangeDelta(ctx context.Context, tx pgcore.Transaction, runnerID string, obs runnerstore.ObservedState, fields []string, now time.Time, head *int64) error {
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
		tx.Organization, *head, runnerID, obs.ConnectionStatus, obs.RoutingState, obs.OccupiedSlots, obs.ConfiguredSlots, obs.VerifiedRunningRelease, strings.Join(fields, ","), now,
	); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func TrimRunnerChangeDeltas(ctx context.Context, tx pgcore.Transaction, readOnly bool) error {
	if readOnly {
		return viewstore.ErrInvalidView
	}
	var head int64
	err := tx.DB.QueryRow(ctx,
		`SELECT sequence FROM runner_change_sequences WHERE organization_id=$1 AND sequence>$2 FOR UPDATE SKIP LOCKED`,
		tx.Organization, runnerDeltaRetention,
	).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return trimRunnerDeltas(ctx, tx, head)
}

func trimRunnerDeltas(ctx context.Context, tx pgcore.Transaction, head int64) error {
	if head <= runnerDeltaRetention {
		return nil
	}
	rows, err := tx.DB.Query(ctx,
		`SELECT ctid,sequence FROM runner_change_deltas WHERE organization_id=$1 AND sequence>0 AND sequence<=$2 ORDER BY sequence LIMIT 32`,
		tx.Organization, head-runnerDeltaRetention,
	)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	var ctids []pgtype.TID
	var floor int64
	for rows.Next() {
		var id pgtype.TID
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return pgcore.MapError(ctx, err)
		}
		ctids = append(ctids, id)
		floor = seq
	}
	if err := rows.Err(); err != nil {
		return pgcore.MapError(ctx, err)
	}
	rows.Close()
	if len(ctids) == 0 {
		return nil
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_change_deltas WHERE organization_id=$1 AND ctid=ANY($2::tid[])`, tx.Organization, ctids); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if _, err := tx.DB.Exec(ctx, `UPDATE runner_change_sequences SET replay_floor=GREATEST(replay_floor,$2) WHERE organization_id=$1`, tx.Organization, floor); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func ReplaceRunnerUpdateObservationTracked(ctx context.Context, tx pgcore.Transaction, identity runnerstore.Identity, runnerID string, observation *runnerauth.UpdateObservation, track bool) ([]string, error) {
	var prevVersion string
	var prevVerified bool
	if track {
		if err := tx.DB.QueryRow(ctx, `SELECT running_version,running_verified_release FROM runner_update_observations WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, runnerID).Scan(&prevVersion, &prevVerified); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, pgcore.MapError(ctx, err)
		}
	}
	if err := ReplaceRunnerUpdateObservation(ctx, tx, identity, runnerID, observation); err != nil {
		return nil, err
	}
	if !track {
		return nil, nil
	}
	nextVersion := ""
	nextVerified := false
	if observation != nil && observation.Running.VerifiedRelease {
		nextVersion = observation.Running.Version
		nextVerified = true
	}
	if prevVerified != nextVerified || (nextVerified && prevVersion != nextVersion) {
		return []string{"verified_running_release"}, nil
	}
	return nil, nil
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

func UpdateRunnerIdentityTracked(ctx context.Context, tx pgcore.Transaction, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	var prevHeartbeat time.Time
	var prevState string
	var prevCapacity int64
	hasPrev := false
	if tracker != nil {
		err := tx.DB.QueryRow(ctx, `SELECT last_heartbeat_at,state,capacity_limit FROM runner_identities WHERE organization_id=$1 AND runner_id=$2`, tx.Organization, row.RunnerID).Scan(&prevHeartbeat, &prevState, &prevCapacity)
		if err == nil {
			hasPrev = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return pgcore.MapError(ctx, err)
		}
	}
	var fields []string
	var prior *runnerstore.ObservedState
	if hasPrev {
		fields = IdentityChangedFields(prevHeartbeat, prevState, prevCapacity, row)
		if slices.Contains(fields, "connection_status") {
			records, err := RunnerWaitRecords(ctx, tx, []string{row.RunnerID}, now)
			if err != nil {
				return err
			}
			if len(records) == 1 {
				obs, _ := records[0].Observe(now)
				prior = &obs
			}
		}
	}
	if err := UpdateRunnerIdentity(ctx, tx, row); err != nil {
		return err
	}
	if tracker != nil && hasPrev {
		if prior != nil {
			tracker.MarkPrior(row.RunnerID, *prior)
		}
		if len(fields) > 0 {
			tracker.Mark(row.RunnerID, fields...)
		}
	}
	return nil
}

func UpdateHeartbeatIdentityTracked(ctx context.Context, tx pgcore.Transaction, prev, row runnerstore.Identity, now time.Time, tracker *ChangeTracker) error {
	var fields []string
	var prior *runnerstore.ObservedState
	if tracker != nil {
		fields = IdentityChangedFields(prev.LastHeartbeatAt, prev.State, prev.CapacityLimit, row)
		if slices.Contains(fields, "connection_status") {
			records, err := RunnerWaitRecords(ctx, tx, []string{row.RunnerID}, now)
			if err != nil {
				return err
			}
			if len(records) == 1 {
				obs, _ := records[0].Observe(now)
				prior = &obs
			}
		}
	}
	if err := UpdateRunnerIdentity(ctx, tx, row); err != nil {
		return err
	}
	if tracker != nil {
		if prior != nil {
			tracker.MarkPrior(row.RunnerID, *prior)
		}
		if len(fields) > 0 {
			tracker.Mark(row.RunnerID, fields...)
		}
	}
	return nil
}

func UpdateRunnerRoutingTracked(ctx context.Context, tx pgcore.Transaction, expectedRevision int64, row runnerstore.Identity, now time.Time, track bool) ([]string, error) {
	var beforeRec runnerstore.WaitRunnerRecord
	hasPrev := false
	if track {
		records, err := RunnerWaitRecords(ctx, tx, []string{row.RunnerID}, now)
		if err != nil {
			return nil, err
		}
		if len(records) == 1 {
			beforeRec = records[0]
			hasPrev = true
		}
	}
	if err := UpdateRunnerRouting(ctx, tx, expectedRevision, row); err != nil {
		return nil, err
	}
	if !track || !hasPrev {
		return nil, nil
	}
	beforeObs, _ := beforeRec.Observe(now)
	normalized := row.Normalized()
	afterRec := beforeRec
	afterRec.State = normalized.State
	afterRec.CapacityLimit = normalized.CapacityLimit
	afterRec.Availability = normalized.Availability
	afterObs, _ := afterRec.Observe(now)
	diff := runnerstore.DiffObservedState(beforeObs, afterObs)
	if !availabilityEqual(beforeRec.Availability, normalized.Availability) {
		diff = append(diff, "availability_schedule")
	}
	return diff, nil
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
		if err := rows.Scan(&d.Sequence, &d.RunnerID, &d.State.ConnectionStatus, &d.State.RoutingState, &d.State.OccupiedSlots, &d.State.ConfiguredSlots, &d.State.VerifiedRunningRelease, &rawFields, &d.OccurredAt); err != nil {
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

func RunnerWaitRecords(ctx context.Context, tx pgcore.Transaction, runnerIDs []string, now time.Time) ([]runnerstore.WaitRunnerRecord, error) {
	if len(runnerIDs) == 0 || len(runnerIDs) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx,
		`SELECT r.runner_id,r.machine_id,r.state,r.capacity_limit,r.availability_timezone,r.availability_hard_deadline,
		        r.last_heartbeat_at,r.expires_at,r.removed_at,
		        coalesce(c.revoked_at IS NOT NULL,true),coalesce(c.created_at,r.created_at),c.expires_at,
		        coalesce(u.running_version,''),coalesce(u.running_verified_release,false),
		        ARRAY(SELECT window_spec FROM runner_availability_windows w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY position),
		        ARRAY(SELECT slot_key FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key),
		        ARRAY(SELECT capacity FROM runner_availability_window_slots w WHERE w.organization_id=r.organization_id AND w.runner_id=r.runner_id ORDER BY slot_key)
		 FROM runner_identities r
		 LEFT JOIN api_tokens c ON c.organization_id=r.organization_id AND c.id=r.token_id
		 LEFT JOIN runner_update_observations u ON u.organization_id=r.organization_id AND u.runner_id=r.runner_id
		 WHERE r.organization_id=$1 AND r.runner_id=ANY($2::text[])
		 ORDER BY r.runner_id`,
		tx.Organization, runnerIDs,
	)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	records := make([]runnerstore.WaitRunnerRecord, 0, len(runnerIDs))
	index := make(map[string]int, len(runnerIDs))
	for rows.Next() {
		var rec runnerstore.WaitRunnerRecord
		var removedAt, credExpires pgtype.Timestamptz
		var windows, slotKeys []string
		var slotValues []int64
		if err := rows.Scan(
			&rec.RunnerID, &rec.MachineID, &rec.State, &rec.CapacityLimit,
			&rec.Availability.Timezone, &rec.Availability.HardDeadline,
			&rec.LastHeartbeatAt, &rec.ExpiresAt, &removedAt,
			&rec.CredentialRevoked, &rec.CredentialCreatedAt, &credExpires,
			&rec.RunningVersion, &rec.VerifiedRelease,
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

	leaseRows, err := tx.DB.Query(ctx,
		`SELECT a.runner_id,l.lease_id,i.project_id,
		        CASE WHEN l.landing_capacity>0 OR (lower(trim(coalesce(i.workflow_state_name,'')))='merging' AND landing_policy.gate_github_pull_request IS FALSE) THEN i.project_id ELSE '' END,
		        l.session_id,l.landing_capacity,l.expires_at
		 FROM runner_lease_assignments a
		 JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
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
		 WHERE a.organization_id=$1 AND a.runner_id=ANY($2::text[]) AND l.released_at IS NULL AND l.expires_at>$3
		 ORDER BY a.runner_id,l.lease_id`,
		tx.Organization, runnerIDs, now,
	)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer leaseRows.Close()
	for leaseRows.Next() {
		var runnerID string
		var lease runnerstore.WaitRunnerLease
		if err := leaseRows.Scan(&runnerID, &lease.LeaseID, &lease.ProjectID, &lease.CapacityProject, &lease.SessionID, &lease.LandingCapacity, &lease.ExpiresAt); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if pos, ok := index[runnerID]; ok {
			records[pos].Leases = append(records[pos].Leases, lease)
		}
	}
	if err := leaseRows.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return records, nil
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
