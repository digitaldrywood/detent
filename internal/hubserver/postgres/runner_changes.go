package postgres

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
)

const runnerDeltaRetention = 2048

func (s *session) markRunnerChanged(runnerID string, fields ...string) {
	if !s.flushesBoardDeltas || s.readOnly || runnerID == "" {
		return
	}
	if s.runnerChanges == nil {
		s.runnerChanges = make(map[string][]string)
	}
	existing := s.runnerChanges[runnerID]
	for _, field := range fields {
		if field != "" && !slices.Contains(existing, field) {
			existing = append(existing, field)
		}
	}
	s.runnerChanges[runnerID] = existing
}

func (s *session) markLeaseRunnerChanged(ctx context.Context, leaseID string, runnerID *string) {
	if !s.flushesBoardDeltas || s.readOnly {
		return
	}
	if runnerID != nil && *runnerID != "" {
		s.markRunnerChanged(*runnerID, "occupied_slots")
		return
	}
	var assigned string
	if err := s.db.QueryRow(ctx, `SELECT runner_id FROM runner_lease_assignments WHERE organization_id=$1 AND lease_id=$2`, s.organization, leaseID).Scan(&assigned); err == nil && assigned != "" {
		s.markRunnerChanged(assigned, "occupied_slots")
	}
}

func (s *session) flushRunnerDeltas(ctx context.Context) (bool, error) {
	if !s.flushesBoardDeltas || s.readOnly || len(s.runnerChanges) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(s.runnerChanges))
	for id := range s.runnerChanges {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	now := time.Now().UTC()
	if s.leaseClock != nil {
		now = s.leaseClock().UTC()
	}
	records, err := s.RunnerWaitRecords(ctx, ids, now)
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
		fields := slices.Clone(s.runnerChanges[id])
		slices.Sort(fields)
		if err := s.db.QueryRow(ctx,
			`INSERT INTO runner_change_sequences(organization_id,sequence,replay_floor) VALUES($1,1,0)
			 ON CONFLICT(organization_id) DO UPDATE SET sequence=runner_change_sequences.sequence+1
			 RETURNING sequence`,
			s.organization,
		).Scan(&head); err != nil {
			return false, mapError(ctx, err)
		}
		if _, err := s.db.Exec(ctx,
			`INSERT INTO runner_change_deltas(organization_id,sequence,runner_id,connection_status,routing_state,occupied_slots,configured_slots,verified_running_release,changed_fields,occurred_at)
			 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			s.organization, head, id, obs.ConnectionStatus, obs.RoutingState, obs.OccupiedSlots, obs.ConfiguredSlots, obs.VerifiedRunningRelease, strings.Join(fields, ","), now,
		); err != nil {
			return false, mapError(ctx, err)
		}
		wrote = true
	}
	s.runnerChanges = nil
	if wrote && head > runnerDeltaRetention {
		if err := s.trimRunnerDeltas(ctx, head); err != nil {
			return false, err
		}
	}
	return wrote, nil
}

func (s *session) trimRunnerDeltas(ctx context.Context, head int64) error {
	if head <= runnerDeltaRetention {
		return nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT ctid,sequence FROM runner_change_deltas WHERE organization_id=$1 AND sequence>0 AND sequence<=$2 ORDER BY sequence LIMIT 32`,
		s.organization, head-runnerDeltaRetention,
	)
	if err != nil {
		return mapError(ctx, err)
	}
	defer rows.Close()
	var ctids []pgtype.TID
	var floor int64
	for rows.Next() {
		var id pgtype.TID
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return mapError(ctx, err)
		}
		ctids = append(ctids, id)
		floor = seq
	}
	if err := rows.Err(); err != nil {
		return mapError(ctx, err)
	}
	rows.Close()
	if len(ctids) == 0 {
		return nil
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM runner_change_deltas WHERE organization_id=$1 AND ctid=ANY($2::tid[])`, s.organization, ctids); err != nil {
		return mapError(ctx, err)
	}
	if _, err := s.db.Exec(ctx, `UPDATE runner_change_sequences SET replay_floor=GREATEST(replay_floor,$2) WHERE organization_id=$1`, s.organization, floor); err != nil {
		return mapError(ctx, err)
	}
	return nil
}

func (s *session) RunnerChangeDeliveryState(ctx context.Context, subjects []viewstore.BoardDeliverySubject, now time.Time) (runnerstore.RunnerDeliveryState, error) {
	var state runnerstore.RunnerDeliveryState
	if err := checkPage(len(subjects)); err != nil {
		return state, err
	}
	ids, hashes, users, memberships, sessions := make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects)), make([]string, len(subjects))
	for i, subject := range subjects {
		ids[i], hashes[i], users[i], memberships[i], sessions[i] = subject.CredentialID, subject.CredentialHash, subject.UserID, subject.MembershipID, subject.SessionHash
	}
	rows, err := s.db.Query(ctx, `WITH org_state AS MATERIALIZED (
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
 ORDER BY q.ordinal`, s.organization, ids, hashes, users, memberships, sessions, now)
	if err != nil {
		return state, mapError(ctx, err)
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
			return runnerstore.RunnerDeliveryState{}, mapError(ctx, err)
		}
		if expires != nil {
			access.ExpiresAt = *expires
		}
		state.Access = append(state.Access, access)
	}
	if err := rows.Err(); err != nil {
		return runnerstore.RunnerDeliveryState{}, mapError(ctx, err)
	}
	return state, nil
}

func (s *session) RunnerChangeDeltas(ctx context.Context, after, head int64, runnerIDs []string, limit int) ([]runnerstore.ChangeDelta, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	if len(runnerIDs) == 0 || after >= head {
		return []runnerstore.ChangeDelta{}, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT sequence,runner_id,connection_status,routing_state,occupied_slots,configured_slots,verified_running_release,changed_fields,occurred_at
		 FROM runner_change_deltas
		 WHERE organization_id=$1 AND sequence>$2 AND sequence<=$3 AND runner_id=ANY($4::text[])
		 ORDER BY sequence
		 LIMIT $5`,
		s.organization, after, head, runnerIDs, limit,
	)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer rows.Close()
	deltas := []runnerstore.ChangeDelta{}
	for rows.Next() {
		var d runnerstore.ChangeDelta
		var rawFields string
		if err := rows.Scan(&d.Sequence, &d.RunnerID, &d.State.ConnectionStatus, &d.State.RoutingState, &d.State.OccupiedSlots, &d.State.ConfiguredSlots, &d.State.VerifiedRunningRelease, &rawFields, &d.OccurredAt); err != nil {
			return nil, mapError(ctx, err)
		}
		if rawFields != "" {
			d.ChangedFields = strings.Split(rawFields, ",")
		}
		deltas = append(deltas, d)
	}
	if err := rows.Err(); err != nil {
		return nil, mapError(ctx, err)
	}
	return deltas, nil
}

func (s *session) RunnerWaitRecords(ctx context.Context, runnerIDs []string, now time.Time) ([]runnerstore.WaitRunnerRecord, error) {
	if len(runnerIDs) == 0 || len(runnerIDs) > corestore.MaxPageSize {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := s.db.Query(ctx,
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
		s.organization, runnerIDs,
	)
	if err != nil {
		return nil, mapError(ctx, err)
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
			return nil, mapError(ctx, err)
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
		return nil, mapError(ctx, err)
	}
	rows.Close()
	if len(records) == 0 {
		return records, nil
	}

	leaseRows, err := s.db.Query(ctx,
		`SELECT a.runner_id,l.lease_id,i.project_id,CASE WHEN l.landing_capacity>0 THEN i.project_id ELSE '' END,l.session_id,l.landing_capacity,l.expires_at
		 FROM runner_lease_assignments a
		 JOIN leases l ON l.organization_id=a.organization_id AND l.lease_id=a.lease_id
		 JOIN issues i ON i.organization_id=l.organization_id AND i.id=l.issue_id
		 WHERE a.organization_id=$1 AND a.runner_id=ANY($2::text[]) AND l.released_at IS NULL AND l.expires_at>$3
		 ORDER BY a.runner_id,l.lease_id`,
		s.organization, runnerIDs, now,
	)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	defer leaseRows.Close()
	for leaseRows.Next() {
		var runnerID string
		var lease runnerstore.WaitRunnerLease
		if err := leaseRows.Scan(&runnerID, &lease.LeaseID, &lease.ProjectID, &lease.CapacityProject, &lease.SessionID, &lease.LandingCapacity, &lease.ExpiresAt); err != nil {
			return nil, mapError(ctx, err)
		}
		if pos, ok := index[runnerID]; ok {
			records[pos].Leases = append(records[pos].Leases, lease)
		}
	}
	if err := leaseRows.Err(); err != nil {
		return nil, mapError(ctx, err)
	}
	return records, nil
}
