package runner

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func nativeRuntimePhase(req RunRequest) string {
	if req.runtimePhase != "" {
		return req.runtimePhase
	}
	switch req.Mode {
	case RunModePlan:
		return "planning"
	case RunModeMerge:
		return "merging"
	}
	switch req.executionRole() {
	case RoleRework:
		return "rework"
	case RoleReview:
		return "review"
	case RoleSecurityAudit:
		return "security_audit"
	case RoleValidator:
		return "validation"
	}
	return "implementation"
}

func (r *Runner) observeRuntimePhase(ctx context.Context, execution Execution, localAttempt int64, generation uint64, phase string, at time.Time, identity ...agentidentity.Identity) error {
	runtime, ok := execution.(RuntimeExecution)
	if !ok || phase == "" {
		return nil
	}
	if at.IsZero() {
		if r != nil && r.now != nil {
			at = r.now()
		} else {
			at = time.Now().UTC()
		}
	}
	obs := tracker.NativeRuntimeObservation{
		LocalAttemptID: localAttempt,
		Generation:     generation,
		Phase:          phase,
		HeartbeatAt:    at,
	}
	if len(identity) > 0 {
		obs.Identity = identity[0]
	}
	return runtime.ObserveRuntime(ctx, obs)
}
