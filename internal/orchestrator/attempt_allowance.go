package orchestrator

import (
	"encoding/json"
	"errors"
	"strings"

	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func allowanceInfrastructureAttempt(attempt store.WorkAttempt) bool {
	if preTurnAttempt(telemetry.WorkAttempt{ErrorClass: attempt.ErrorClass, MetricsJSON: attempt.MetricsJSON, WorkerMetadataJSON: attempt.WorkerMetadataJSON}) {
		return true
	}
	if attempt.TerminalState == store.WorkAttemptTerminalAbandoned || attempt.TerminalState == store.WorkAttemptTerminalCapacity || attempt.Phase == "completion_deferred" {
		return true
	}
	class := strings.ToLower(strings.TrimSpace(attempt.ErrorClass))
	if class == workAttemptErrorRunner {
		class = runnerWorkAttemptErrorClass(errors.New(attempt.ErrorMessage))
	}
	if strings.HasPrefix(class, "backend_startup_") {
		return true
	}
	switch class {
	case "workspace_preparation", "deliverable_configuration_failure", "tracker_unavailable", "forge_unavailable",
		"service_restart", "lease_expired", "start_state_transition_failed", "backend_capacity", "transient_overload", "backend_protocol_error", "transport_error":
		return true
	}
	var metadata struct {
		Cancellation    *runpkg.CancellationCause   `json:"cancellation"`
		BlockerEvidence []telemetry.BlockerEvidence `json:"blocker_evidence"`
		Fence           struct {
			Excluded bool `json:"excluded_from_worker_outcomes"`
		} `json:"historical_completion_fence"`
	}
	if json.Unmarshal([]byte(attempt.WorkerMetadataJSON), &metadata) == nil {
		if metadata.Fence.Excluded || attempt.TerminalState == store.WorkAttemptTerminalCancelled && instanceCancellation(metadata.Cancellation) {
			return true
		}
		for _, evidence := range metadata.BlockerEvidence {
			if evidence.Owner == workpad.BlockerOwnerInstance {
				return true
			}
		}
	}
	return false
}

func instanceCancellation(cause *runpkg.CancellationCause) bool {
	return cause != nil && cause.Reason == "context_cancelled"
}
