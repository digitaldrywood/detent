package runnerrecords

import (
	"context"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const rolloutFailureThreshold = 3

func (s *Store) recordRolloutOutcome(ctx context.Context, id string, previous, current *runnerLifecycle) error {
	failed := current.rolloutRestarting && current.Version == current.rollout.Version &&
		current.State == runnerauth.LifecycleStartFailed && current.ConsecutiveFailedStarts >= rolloutFailureThreshold &&
		(previous == nil || previous.Version != current.Version || previous.ConsecutiveFailedStarts < rolloutFailureThreshold)
	recovered := previous != nil && previous.rolloutRestarting && current.Version == previous.rollout.Version &&
		current.State == runnerauth.LifecycleReady &&
		(previous.State == runnerauth.LifecycleStarting || previous.State == runnerauth.LifecycleStartFailed)
	if !failed && !recovered {
		return nil
	}
	rollout := current.rollout
	if recovered {
		rollout = previous.rollout
	}
	if err := s.LockOrganizationUpdateTarget(ctx, true); err != nil {
		return err
	}
	if recovered {
		_, err := s.db.Exec(ctx, `DELETE FROM runner_update_pauses
 WHERE organization_id=$1 AND runner_id=$2 AND version=$3 AND rollout_revision=$4`, s.organization, id, rollout.Version, rollout.OrganizationRevision)
		return s.mapError(ctx, err)
	}
	_, err := s.db.Exec(ctx, `INSERT INTO runner_update_pauses(organization_id,runner_id,version,rollout_revision,failed_starts)
 SELECT $1,$2,$3,$4,$5 WHERE $4=COALESCE((SELECT revision FROM runner_update_targets WHERE organization_id=$1 AND runner_id=''),0)
 ON CONFLICT(organization_id,runner_id,version) DO UPDATE SET rollout_revision=EXCLUDED.rollout_revision,failed_starts=EXCLUDED.failed_starts
 WHERE runner_update_pauses.rollout_revision<EXCLUDED.rollout_revision OR runner_update_pauses.failed_starts<3`,
		s.organization, id, rollout.Version, rollout.OrganizationRevision, current.ConsecutiveFailedStarts)
	return s.mapError(ctx, err)
}
