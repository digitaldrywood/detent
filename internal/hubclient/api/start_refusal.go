package api

import (
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func PreStartRefusalForReason(reason string, at time.Time) *tracker.NativePreStartRefusal {
	reason = strings.ToLower(strings.TrimSpace(reason))
	switch reason {
	case "", "completed", "cancelled", "failed", "interrupted", "operator_stopped", "released", "orchestrator_release", "waiting", "lost", "checkpointed", "global_slot_unavailable", "global_capacity_full":
		return nil
	}
	stage := tracker.StartRefusalStageDispatch
	switch reason {
	case "work_attempt_start_failed":
		stage = tracker.StartRefusalStageWorkAttemptStart
	case "start_state_transition_failed":
		stage = tracker.StartRefusalStageStartTransition
	case "work_item_hydration_failed", "work_item_identity_missing":
		stage = tracker.StartRefusalStageAdmission
	default:
		if strings.HasPrefix(reason, "provider_") {
			stage = tracker.StartRefusalStageProviderStart
		}
	}
	signature, err := tracker.NormalizeStartRefusalSignature(reason)
	if err != nil {
		return nil
	}
	return &tracker.NativePreStartRefusal{
		Stage:     stage,
		Signature: signature,
		RefusedAt: at.UTC(),
	}
}
