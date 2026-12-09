package api

import (
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPreStartRefusalForReason(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		reason    string
		wantStage string
		wantSig   string
	}{
		{name: "empty", reason: ""},
		{name: "completed", reason: "completed"},
		{name: "cancelled", reason: "cancelled"},
		{name: "released", reason: "released"},
		{name: "orchestrator_release", reason: "orchestrator_release"},
		{name: "lost", reason: "lost"},
		{name: "checkpointed", reason: "checkpointed"},
		{name: "global slot unavailable", reason: "global_slot_unavailable"},
		{name: "global capacity full", reason: "global_capacity_full"},
		{name: "invalid characters", reason: "exec --token=secret"},
		{name: "memory pressure", reason: "MEMORY_PRESSURE_HIGH", wantStage: tracker.StartRefusalStageDispatch, wantSig: "memory_pressure_high"},
		{name: "worker host unavailable", reason: "worker_host_unavailable", wantStage: tracker.StartRefusalStageDispatch, wantSig: "worker_host_unavailable"},
		{name: "work attempt start failed", reason: "work_attempt_start_failed", wantStage: tracker.StartRefusalStageWorkAttemptStart, wantSig: "work_attempt_start_failed"},
		{name: "start state transition failed", reason: "start_state_transition_failed", wantStage: tracker.StartRefusalStageStartTransition, wantSig: "start_state_transition_failed"},
		{name: "hydration failed", reason: "work_item_hydration_failed", wantStage: tracker.StartRefusalStageAdmission, wantSig: "work_item_hydration_failed"},
		{name: "provider capacity", reason: "provider_capacity", wantStage: tracker.StartRefusalStageProviderStart, wantSig: "provider_capacity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := PreStartRefusalForReason(test.reason, at)
			if test.wantStage == "" {
				if got != nil {
					t.Fatalf("PreStartRefusalForReason(%q) = %+v, want nil", test.reason, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("PreStartRefusalForReason(%q) = nil, want stage=%s sig=%s", test.reason, test.wantStage, test.wantSig)
			}
			if got.Stage != test.wantStage || got.Signature != test.wantSig || !got.RefusedAt.Equal(at) {
				t.Fatalf("PreStartRefusalForReason(%q) = %+v, want stage=%s sig=%s at=%s", test.reason, got, test.wantStage, test.wantSig, at)
			}
		})
	}
}
