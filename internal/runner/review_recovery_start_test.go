package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubPostImplementExecution struct {
	Execution
	reservation  *providercapacity.Reservation
	started      []tracker.NativeExecutionIdentity
	phaseSwaps   []providercapacity.Requirement
	phaseSwapErr error
	startErr     error
}

func (e *stubPostImplementExecution) ProviderCapacity() *providercapacity.Reservation {
	return e.reservation
}

func (e *stubPostImplementExecution) Start(_ context.Context, identity tracker.NativeExecutionIdentity) error {
	e.started = append(e.started, identity)
	return e.startErr
}

func (e *stubPostImplementExecution) StartPhased(_ context.Context, identity tracker.NativeExecutionIdentity) error {
	e.started = append(e.started, identity)
	return e.startErr
}

func (e *stubPostImplementExecution) SetPhaseProvider(_ context.Context, req providercapacity.Requirement) error {
	e.phaseSwaps = append(e.phaseSwaps, req)
	return e.phaseSwapErr
}

func (e *stubPostImplementExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{}
}

func (e *stubPostImplementExecution) Validate(context.Context) error { return nil }

func TestPostImplementationReservedStartAndTransfer(t *testing.T) {
	t.Parallel()

	for _, role := range []string{RoleReview, RoleValidator, RoleSecurityAudit} {
		t.Run("start_identity_uses_pinned_"+role+"_reservation_and_keeps_code_selection_separate", func(t *testing.T) {
			t.Parallel()
			exec := &stubPostImplementExecution{
				reservation: &providercapacity.Reservation{
					Requirement: providercapacity.Requirement{
						Role:    role,
						Backend: "codex",
						Model:   "codex-review-model",
					},
				},
			}
			run := &runnerRun{
				req:               RunRequest{Execution: exec},
				role:              RoleCode,
				selection:         agentselect.RouteSelection{BackendID: "antigravity"},
				sessionModel:      "agy-code-model",
				turnRequest:       AgentTurnRequest{Model: "agy-code-model"},
				executionIdentity: tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "antigravity", Model: "agy-code-model"},
			}
			startID, nonImpl := run.nativeStartIdentity()
			if !nonImpl {
				t.Fatalf("nativeStartIdentity() nonImpl = false, want true for reserved role %s", role)
			}
			if startID.Role != role || startID.Backend != "codex" || startID.Model != "codex-review-model" {
				t.Fatalf("startID = %+v, want role=%s backend=codex model=codex-review-model", startID, role)
			}
			if run.executionIdentity.Role != RoleCode || run.executionIdentity.Backend != "antigravity" || run.executionIdentity.Model != "agy-code-model" {
				t.Fatalf("executionIdentity mutated: %+v", run.executionIdentity)
			}
		})
	}

	t.Run("plan_phase_with_plan_reservation_keeps_plan_behavior_intact", func(t *testing.T) {
		t.Parallel()
		exec := &stubPostImplementExecution{
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RolePlan, Backend: "codex", Model: "codex-plan-model"},
			},
		}
		run := &runnerRun{
			req:               RunRequest{Execution: exec},
			planPhase:         true,
			role:              RoleCode,
			executionIdentity: tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "antigravity", Model: "agy-model"},
		}
		startID, nonImpl := run.nativeStartIdentity()
		if nonImpl || startID != run.executionIdentity {
			t.Fatalf("planPhase with plan reservation nativeStartIdentity = (%+v, %t), want (%+v, false)", startID, nonImpl, run.executionIdentity)
		}
	})

	t.Run("plan_phase_with_post_implement_reservation_uses_pinned_reservation", func(t *testing.T) {
		t.Parallel()
		exec := &stubPostImplementExecution{
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RoleReview, Backend: "codex", Model: "codex-review-model"},
			},
		}
		run := &runnerRun{
			req:               RunRequest{Execution: exec},
			planPhase:         true,
			role:              RoleCode,
			executionIdentity: tracker.NativeExecutionIdentity{Role: RoleCode, Backend: "antigravity", Model: "agy-model"},
		}
		startID, nonImpl := run.nativeStartIdentity()
		want := tracker.NativeExecutionIdentity{Role: RoleReview, Backend: "codex", Model: "codex-review-model"}
		if !nonImpl || startID != want {
			t.Fatalf("planPhase with review reservation nativeStartIdentity = (%+v, %t), want (%+v, true)", startID, nonImpl, want)
		}
	})

	t.Run("transfer_to_implementation_succeeds_and_is_idempotent", func(t *testing.T) {
		t.Parallel()
		exec := &stubPostImplementExecution{
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RoleSecurityAudit, Backend: "codex", Model: "codex-model"},
			},
		}
		run := &runnerRun{
			req:                       RunRequest{Execution: exec},
			role:                      RoleRework,
			selection:                 agentselect.RouteSelection{BackendID: "antigravity"},
			sessionModel:              "agy-model",
			turnRequest:               AgentTurnRequest{Model: "agy-model"},
			nonImplementStartReserved: true,
		}
		if err := run.ensureImplementationPhaseProvider(t.Context()); err != nil {
			t.Fatalf("ensureImplementationPhaseProvider = %v", err)
		}
		if len(exec.phaseSwaps) != 1 || exec.phaseSwaps[0] != (providercapacity.Requirement{Role: RoleRework, Backend: "antigravity", Model: "agy-model"}) {
			t.Fatalf("phaseSwaps = %+v, want 1 rework/antigravity/agy-model swap", exec.phaseSwaps)
		}
		if err := run.ensureImplementationPhaseProvider(t.Context()); err != nil {
			t.Fatalf("second ensureImplementationPhaseProvider = %v", err)
		}
		if len(exec.phaseSwaps) != 1 {
			t.Fatalf("second call triggered duplicate swap: %+v", exec.phaseSwaps)
		}
	})

	t.Run("refused_transfer_fails_closed_before_coding_access", func(t *testing.T) {
		t.Parallel()
		exec := &stubPostImplementExecution{
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: RoleReview, Backend: "codex", Model: "codex-model"},
			},
			phaseSwapErr: ErrExecutionAuthorityUnavailable,
		}
		run := &runnerRun{
			r:                         &Runner{},
			req:                       RunRequest{Execution: exec},
			role:                      RoleCode,
			selection:                 agentselect.RouteSelection{BackendID: "antigravity"},
			sessionModel:              "agy-model",
			turnRequest:               AgentTurnRequest{Model: "agy-model"},
			workflow:                  config.Workflow{},
			preStartBinding:           true,
			nonImplementStartReserved: false,
		}
		err := run.finishNativeExecutionSetup(t.Context())
		if !errors.Is(err, ErrExecutionAuthorityUnavailable) {
			t.Fatalf("finishNativeExecutionSetup = %v, want ErrExecutionAuthorityUnavailable", err)
		}
		if len(exec.started) != 1 || exec.started[0].Role != RoleReview || exec.started[0].Backend != "codex" {
			t.Fatalf("started = %+v, want 1 review/codex start before transfer", exec.started)
		}
		if len(exec.phaseSwaps) != 1 || exec.phaseSwaps[0].Role != RoleCode || exec.phaseSwaps[0].Backend != "antigravity" {
			t.Fatalf("phaseSwaps = %+v, want 1 code/antigravity transfer attempt", exec.phaseSwaps)
		}
	})
}
