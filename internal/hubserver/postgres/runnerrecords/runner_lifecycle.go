package runnerrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const lifecycleColumns = `process_id,sequence,state,version,build_revision,target_version,reason,error_code,consecutive_failed_starts,last_transition_at`

type runnerLifecycle struct {
	runnerauth.Lifecycle
	rollout                runnerstore.Rollout
	rolloutGeneration      int64
	rolloutRestarting      bool
	refusedThroughSequence int64
	processGeneration      int64
	acceptedHistorySlot    int16
	lastReportDigest       string
	coalescedDigest        string
}

func (s *Store) currentLifecycle(ctx context.Context, id string) (*runnerLifecycle, error) {
	var l runnerLifecycle
	err := s.db.QueryRow(ctx, `SELECT `+lifecycleColumns+`,rollout_request_id,rollout_version,rollout_revision,rollout_generation,rollout_restarting,refused_through_sequence,process_generation,accepted_history_slot,last_report_digest,coalesced_digest FROM runner_lifecycle WHERE organization_id=$1 AND runner_id=$2`, s.organization, id).
		Scan(&l.ProcessID, &l.Sequence, &l.State, &l.Version, &l.BuildRevision, &l.TargetVersion, &l.Reason, &l.ErrorCode, &l.ConsecutiveFailedStarts, &l.LastTransitionAt,
			&l.rollout.RequestID, &l.rollout.Version, &l.rollout.OrganizationRevision, &l.rolloutGeneration, &l.rolloutRestarting, &l.refusedThroughSequence, &l.processGeneration, &l.acceptedHistorySlot, &l.lastReportDigest, &l.coalescedDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, corestore.ErrNotFound
	}
	if err != nil {
		return nil, s.mapError(ctx, err)
	}
	return &l, nil
}

func (s *Store) RunnerLifecycle(ctx context.Context, id string) (*runnerauth.Lifecycle, error) {
	current, err := s.currentLifecycle(ctx, id)
	if err != nil {
		return nil, err
	}
	return &current.Lifecycle, nil
}

func (s *Store) RunnerLifecycleHistory(ctx context.Context, id string, limit int) ([]runnerstore.LifecycleTransition, error) {
	if limit < 1 || limit > 100 {
		return nil, runnerstore.ErrInvalidRecord
	}
	rows, err := s.db.Query(ctx, `SELECT `+lifecycleColumns+`,refusal,rollout_request_id FROM runner_lifecycle_transitions WHERE organization_id=$1 AND runner_id=$2 ORDER BY last_transition_at DESC,transition_id DESC LIMIT $3`, s.organization, id, limit)
	if err != nil {
		return nil, s.mapError(ctx, err)
	}
	defer rows.Close()
	result := []runnerstore.LifecycleTransition{}
	for rows.Next() {
		var l runnerstore.LifecycleTransition
		if err := rows.Scan(&l.ProcessID, &l.Sequence, &l.State, &l.Version, &l.BuildRevision, &l.TargetVersion, &l.Reason, &l.ErrorCode, &l.ConsecutiveFailedStarts, &l.LastTransitionAt, &l.Refusal, &l.RolloutRequestID); err != nil {
			return nil, s.mapError(ctx, err)
		}
		result = append(result, l)
	}
	return result, s.mapError(ctx, rows.Err())
}

func (s *Store) RunnerLifecycleReceipt(ctx context.Context, id string, r runnerauth.LifecycleReport, digest, coalescedDigest string) (runnerstore.LifecycleRefusal, bool, error) {
	var refusal pgtype.Text
	err := s.db.QueryRow(ctx, `SELECT COALESCE(
 (SELECT '' FROM runner_lifecycle
  WHERE organization_id=$1 AND runner_id=$2 AND process_id=$3 AND sequence=$4 AND last_report_digest=$5 AND last_report_digest<>''),
 (SELECT refusal FROM runner_lifecycle_transitions
  WHERE organization_id=$1 AND runner_id=$2 AND process_id=$3 AND sequence=$4 AND report_digest=$5 AND report_digest<>''),
 (SELECT '' FROM runner_lifecycle_transitions
  WHERE organization_id=$1 AND runner_id=$2 AND accepted_slot IS NOT NULL AND process_id=$3 AND sequence<$4 AND $4<=coalesced_through_sequence AND coalesced_digest=$6 AND coalesced_digest<>''),
 (SELECT refusal FROM runner_lifecycle_transitions
  WHERE organization_id=$1 AND runner_id=$2 AND refusal_slot=($4::bigint % 64)::smallint AND process_id=$3 AND sequence=$4)
 )`, s.organization, id, r.ProcessID, r.Sequence, digest, coalescedDigest).Scan(&refusal)
	return runnerstore.LifecycleRefusal(refusal.String), refusal.Valid, s.mapError(ctx, err)
}

func (s *Store) RefuseRunnerLifecycle(ctx context.Context, id string, report runnerauth.LifecycleReport, digest string, refusal runnerstore.LifecycleRefusal, now time.Time) error {
	next := runnerLifecycle{Lifecycle: runnerauth.Lifecycle{LifecycleReport: report, LastTransitionAt: now}}
	args := append(lifecycleArgs(string(s.organization), id, next), digest, refusal)
	_, err := s.db.Exec(ctx, `INSERT INTO runner_lifecycle_transitions(organization_id,runner_id,`+lifecycleColumns+`,report_digest,refusal,refusal_slot)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,($4::bigint % 64)::smallint
 WHERE NOT EXISTS (
  SELECT 1 FROM runner_lifecycle
  WHERE organization_id=$1 AND runner_id=$2
 ) OR EXISTS (
  SELECT 1 FROM runner_lifecycle
  WHERE organization_id=$1 AND runner_id=$2 AND process_id=$3 AND sequence<=$4
 ) OR (NOT EXISTS (
  SELECT 1 FROM runner_lifecycle
  WHERE organization_id=$1 AND runner_id=$2 AND process_id=$3
 ) AND COALESCE((
  SELECT MAX(GREATEST(sequence,coalesced_through_sequence)) FROM runner_lifecycle_transitions
  WHERE organization_id=$1 AND runner_id=$2 AND accepted_slot IS NOT NULL AND process_id=$3
 ),0)<$4)
 ON CONFLICT(organization_id,runner_id,refusal_slot) WHERE refusal_slot IS NOT NULL DO UPDATE SET
 transition_id=DEFAULT,process_id=EXCLUDED.process_id,sequence=EXCLUDED.sequence,state=EXCLUDED.state,version=EXCLUDED.version,
 build_revision=EXCLUDED.build_revision,target_version=EXCLUDED.target_version,reason=EXCLUDED.reason,error_code=EXCLUDED.error_code,
 last_transition_at=EXCLUDED.last_transition_at,report_digest=EXCLUDED.report_digest,refusal=EXCLUDED.refusal
 WHERE (runner_lifecycle_transitions.process_id=EXCLUDED.process_id AND runner_lifecycle_transitions.sequence<EXCLUDED.sequence)
 OR (runner_lifecycle_transitions.process_id<>EXCLUDED.process_id AND EXCLUDED.process_id=COALESCE((SELECT process_id FROM runner_lifecycle WHERE organization_id=$1 AND runner_id=$2),''))`, args...)
	if err != nil {
		return s.mapError(ctx, err)
	}
	_, err = s.db.Exec(ctx, `UPDATE runner_lifecycle SET refused_through_sequence=$4
 WHERE organization_id=$1 AND runner_id=$2 AND process_id=$3 AND refused_through_sequence<$4 AND sequence<$4`, s.organization, id, report.ProcessID, report.Sequence)
	return s.mapError(ctx, err)
}

func (s *Store) ReportRunnerLifecycle(ctx context.Context, id string, r runnerauth.LifecycleReport, previousGeneration int64, digest, coalescedDigest string, rollout runnerstore.Rollout, now time.Time) error {
	if r.Validate() != nil || now.IsZero() {
		return runnerstore.ErrInvalidRecord
	}
	old, err := s.currentLifecycle(ctx, id)
	if errors.Is(err, corestore.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}
	next := runnerLifecycle{
		Lifecycle:           runnerauth.Lifecycle{LifecycleReport: r, LastTransitionAt: now},
		acceptedHistorySlot: 63, processGeneration: 1, lastReportDigest: digest, coalescedDigest: coalescedDigest,
	}
	if old != nil {
		next.acceptedHistorySlot = old.acceptedHistorySlot
		next.processGeneration = old.processGeneration
		next.rollout = old.rollout
		next.rolloutGeneration = old.rolloutGeneration
		next.rolloutRestarting = old.rolloutRestarting
	}
	if old != nil && old.ProcessID == r.ProcessID {
		if expired, err := s.expireStarting(ctx, id, old, now); err != nil {
			return err
		} else if expired {
			next.acceptedHistorySlot = old.acceptedHistorySlot
		}
		if r.Sequence <= old.Sequence || r.Sequence <= old.refusedThroughSequence || old.Version != r.Version || old.BuildRevision != r.BuildRevision || !lifecycleTransition(old.State, r.State) {
			return corestore.ErrRevisionConflict
		}
		next.ConsecutiveFailedStarts = old.ConsecutiveFailedStarts
		next.refusedThroughSequence = old.refusedThroughSequence
		if r.State == runnerauth.LifecycleShuttingDown && r.Reason == "update" &&
			(old.rollout.RequestID == "" || old.rolloutGeneration != old.processGeneration || r.TargetVersion != old.rollout.Version ||
				old.State != runnerauth.LifecycleUpdating &&
					old.State != runnerauth.LifecycleReady &&
					old.State != runnerauth.LifecycleDraining &&
					(old.State != runnerauth.LifecycleShuttingDown || old.Reason != "update")) {
			return corestore.ErrRevisionConflict
		}
		switch {
		case r.State == runnerauth.LifecycleUpdating:
			next.rollout = rollout
			next.rolloutGeneration = old.processGeneration
			next.rolloutRestarting = false
		case r.State == runnerauth.LifecycleShuttingDown && r.Reason == "update":
			next.rolloutRestarting = true
		case r.State == runnerauth.LifecycleReady && old.State == runnerauth.LifecycleUpdating:
			next.rollout = runnerstore.Rollout{}
			next.rolloutGeneration = 0
			next.rolloutRestarting = false
		case r.State == runnerauth.LifecycleReady && old.State == runnerauth.LifecycleShuttingDown && old.Reason == "update":
			next.rolloutRestarting = false
		}
		if old.State == runnerauth.LifecycleStarting && r.State == runnerauth.LifecycleStartFailed {
			next.ConsecutiveFailedStarts++
		}
	} else {
		if r.State != runnerauth.LifecycleStarting || r.Sequence != 1 {
			return corestore.ErrRevisionConflict
		}
		var generation int64
		if old != nil {
			generation = old.processGeneration
		}
		if previousGeneration != generation {
			if previousGeneration == 0 {
				return runnerstore.LifecycleStartConflict{Generation: generation}
			}
			return corestore.ErrRevisionConflict
		}
		if expired, err := s.expireStarting(ctx, id, old, now); err != nil {
			return err
		} else if expired {
			next.acceptedHistorySlot = old.acceptedHistorySlot
		}
		next.processGeneration = generation + 1
		next.rolloutGeneration = 0
		if err := s.db.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0) FROM runner_lifecycle_transitions WHERE organization_id=$1 AND runner_id=$2 AND refusal_slot IS NOT NULL AND process_id=$3`, s.organization, id, r.ProcessID).Scan(&next.refusedThroughSequence); err != nil {
			return s.mapError(ctx, err)
		}
		if old != nil && old.State == runnerauth.LifecycleShuttingDown {
			stopped := *old
			stopped.State = runnerauth.LifecycleStopped
			stopped.LastTransitionAt = now
			stopped.coalescedDigest = ""
			if err := s.storeRunnerLifecycle(ctx, id, &stopped, ""); err != nil {
				return err
			}
			next.acceptedHistorySlot = stopped.acceptedHistorySlot
		}
		if old != nil && old.Version == r.Version {
			next.ConsecutiveFailedStarts = old.ConsecutiveFailedStarts
			if old.State == runnerauth.LifecycleStarting {
				next.ConsecutiveFailedStarts++
			}
		}
		if next.ConsecutiveFailedStarts >= 2 {
			next.ConsecutiveFailedStarts++
			next.State = runnerauth.LifecycleStartFailed
			next.ErrorCode = "repeated_start"
		}
	}
	if r.State == runnerauth.LifecycleReady {
		next.ConsecutiveFailedStarts = 0
	}
	if old != nil && old.ProcessID == r.ProcessID {
		prior := old.LifecycleReport
		prior.Sequence = next.Sequence
		if prior == next.LifecycleReport && old.rollout == next.rollout && old.rolloutGeneration == next.rolloutGeneration &&
			old.rolloutRestarting == next.rolloutRestarting && old.ConsecutiveFailedStarts == next.ConsecutiveFailedStarts &&
			r.Sequence == old.Sequence+1 && coalescedDigest != "" && old.coalescedDigest == coalescedDigest {
			tag, err := s.db.Exec(ctx, `UPDATE runner_lifecycle_transitions SET coalesced_through_sequence=$4
 WHERE organization_id=$1 AND runner_id=$2 AND accepted_slot=$3 AND process_id=$5 AND coalesced_through_sequence=$6 AND coalesced_digest=$7`,
				s.organization, id, old.acceptedHistorySlot, r.Sequence, r.ProcessID, old.Sequence, coalescedDigest)
			if err != nil {
				return s.mapError(ctx, err)
			}
			if tag.RowsAffected() == 1 {
				_, err := s.db.Exec(ctx, `UPDATE runner_lifecycle SET sequence=$3,last_report_digest=$4,coalesced_digest=$5 WHERE organization_id=$1 AND runner_id=$2`,
					s.organization, id, r.Sequence, digest, coalescedDigest)
				return s.mapError(ctx, err)
			}
		}
	}
	if err := s.storeRunnerLifecycle(ctx, id, &next, digest); err != nil {
		return err
	}
	return s.recordRolloutOutcome(ctx, id, old, &next)
}

func lifecycleArgs(organization string, id string, next runnerLifecycle) []any {
	return []any{organization, id, next.ProcessID, next.Sequence, next.State, next.Version, next.BuildRevision, next.TargetVersion, next.Reason, next.ErrorCode, next.ConsecutiveFailedStarts, next.LastTransitionAt}
}

func (s *Store) storeRunnerLifecycle(ctx context.Context, id string, next *runnerLifecycle, digest string) error {
	next.acceptedHistorySlot = (next.acceptedHistorySlot + 1) % 64
	transitionCoalescedDigest := ""
	if digest != "" {
		transitionCoalescedDigest = next.coalescedDigest
	}
	args := append(lifecycleArgs(string(s.organization), id, *next), digest, next.rollout.RequestID, next.acceptedHistorySlot, next.Sequence, transitionCoalescedDigest)
	_, err := s.db.Exec(ctx, `INSERT INTO runner_lifecycle_transitions(organization_id,runner_id,`+lifecycleColumns+`,report_digest,rollout_request_id,accepted_slot,coalesced_through_sequence,coalesced_digest)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
 ON CONFLICT(organization_id,runner_id,accepted_slot) WHERE accepted_slot IS NOT NULL DO UPDATE SET
 transition_id=DEFAULT,process_id=EXCLUDED.process_id,sequence=EXCLUDED.sequence,state=EXCLUDED.state,version=EXCLUDED.version,
 build_revision=EXCLUDED.build_revision,target_version=EXCLUDED.target_version,reason=EXCLUDED.reason,error_code=EXCLUDED.error_code,
 consecutive_failed_starts=EXCLUDED.consecutive_failed_starts,last_transition_at=EXCLUDED.last_transition_at,
 report_digest=EXCLUDED.report_digest,rollout_request_id=EXCLUDED.rollout_request_id,
 coalesced_through_sequence=EXCLUDED.coalesced_through_sequence,coalesced_digest=EXCLUDED.coalesced_digest`, args...)
	if err != nil {
		return s.mapError(ctx, err)
	}
	args = append(lifecycleArgs(string(s.organization), id, *next), next.rollout.RequestID, next.rollout.Version, next.rollout.OrganizationRevision, next.rolloutGeneration, next.rolloutRestarting, next.refusedThroughSequence, next.processGeneration, next.acceptedHistorySlot, next.lastReportDigest, next.coalescedDigest)
	_, err = s.db.Exec(ctx, `INSERT INTO runner_lifecycle(organization_id,runner_id,`+lifecycleColumns+`,rollout_request_id,rollout_version,rollout_revision,rollout_generation,rollout_restarting,refused_through_sequence,process_generation,accepted_history_slot,last_report_digest,coalesced_digest)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
 ON CONFLICT(organization_id,runner_id) DO UPDATE SET process_id=EXCLUDED.process_id,sequence=EXCLUDED.sequence,state=EXCLUDED.state,version=EXCLUDED.version,
 build_revision=EXCLUDED.build_revision,target_version=EXCLUDED.target_version,reason=EXCLUDED.reason,error_code=EXCLUDED.error_code,
 consecutive_failed_starts=EXCLUDED.consecutive_failed_starts,last_transition_at=EXCLUDED.last_transition_at,rollout_request_id=EXCLUDED.rollout_request_id,
 rollout_version=EXCLUDED.rollout_version,rollout_revision=EXCLUDED.rollout_revision,rollout_generation=EXCLUDED.rollout_generation,rollout_restarting=EXCLUDED.rollout_restarting,refused_through_sequence=EXCLUDED.refused_through_sequence,
 process_generation=EXCLUDED.process_generation,accepted_history_slot=EXCLUDED.accepted_history_slot,last_report_digest=EXCLUDED.last_report_digest,coalesced_digest=EXCLUDED.coalesced_digest`, args...)
	return s.mapError(ctx, err)
}

func lifecycleTransition(from, to runnerauth.LifecycleState) bool {
	if from == to {
		return to != runnerauth.LifecycleStarting
	}
	switch from {
	case runnerauth.LifecycleStarting, runnerauth.LifecycleStartFailed:
		return to == runnerauth.LifecycleReady || to == runnerauth.LifecycleStartFailed || to == runnerauth.LifecycleShuttingDown
	case runnerauth.LifecycleReady:
		return to == runnerauth.LifecycleDraining || to == runnerauth.LifecycleUpdating || to == runnerauth.LifecycleShuttingDown
	case runnerauth.LifecycleDraining:
		return to == runnerauth.LifecycleUpdating || to == runnerauth.LifecycleShuttingDown || to == runnerauth.LifecycleReady
	case runnerauth.LifecycleUpdating:
		return to == runnerauth.LifecycleShuttingDown || to == runnerauth.LifecycleReady
	case runnerauth.LifecycleShuttingDown:
		return to == runnerauth.LifecycleStopped || to == runnerauth.LifecycleReady
	}
	return false
}

func (s *Store) FillLifecycles(ctx context.Context, records []runnerstore.FleetRecord, indices map[string]int, ids []string) error {
	rows, err := s.db.Query(ctx, `SELECT runner_id,`+lifecycleColumns+` FROM runner_lifecycle WHERE organization_id=$1 AND runner_id=ANY($2)`, s.organization, ids)
	if err != nil {
		return s.mapError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var l runnerauth.Lifecycle
		if err := rows.Scan(&id, &l.ProcessID, &l.Sequence, &l.State, &l.Version, &l.BuildRevision, &l.TargetVersion, &l.Reason, &l.ErrorCode, &l.ConsecutiveFailedStarts, &l.LastTransitionAt); err != nil {
			return s.mapError(ctx, err)
		}
		records[indices[id]].Lifecycle = &l
	}
	return s.mapError(ctx, rows.Err())
}

func (s *Store) RunnerStartDeadlines(ctx context.Context, now time.Time, limit int) ([]string, error) {
	if limit < 1 || limit > 100 {
		return nil, runnerstore.ErrInvalidRecord
	}
	rows, err := s.db.Query(ctx, `SELECT runner_id FROM runner_lifecycle WHERE organization_id=$1 AND state IN ('starting','shutting_down') AND last_transition_at <= $2 ORDER BY last_transition_at,runner_id LIMIT $3`, s.organization, now.Add(-runnerauth.RunnerReadyTimeout), limit)
	if err != nil {
		return nil, s.mapError(ctx, err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, s.mapError(ctx, err)
		}
		ids = append(ids, id)
	}
	return ids, s.mapError(ctx, rows.Err())
}

func (s *Store) expireStarting(ctx context.Context, id string, current *runnerLifecycle, now time.Time) (bool, error) {
	if current == nil || current.State != runnerauth.LifecycleStarting || now.Before(current.LastTransitionAt.Add(runnerauth.RunnerReadyTimeout)) {
		return false, nil
	}
	previous := *current
	current.Lifecycle = current.Effective(now)
	current.coalescedDigest = ""
	if err := s.storeRunnerLifecycle(ctx, id, current, ""); err != nil {
		return false, err
	}
	return true, s.recordRolloutOutcome(ctx, id, &previous, current)
}

func (s *Store) ExpireRunnerStart(ctx context.Context, id string, now time.Time) error {
	if err := s.LockRunnerUpdate(ctx, id); err != nil {
		return err
	}
	current, err := s.currentLifecycle(ctx, id)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if current == nil || current.State != runnerauth.LifecycleStarting && current.State != runnerauth.LifecycleShuttingDown || now.Before(current.LastTransitionAt.Add(runnerauth.RunnerReadyTimeout)) {
		return nil
	}
	if current.State == runnerauth.LifecycleStarting {
		_, err := s.expireStarting(ctx, id, current, now)
		return err
	}
	previous := *current
	current.State = runnerauth.LifecycleStopped
	current.LastTransitionAt = now
	current.coalescedDigest = ""
	if err := s.storeRunnerLifecycle(ctx, id, current, ""); err != nil {
		return err
	}
	return s.recordRolloutOutcome(ctx, id, &previous, current)
}
