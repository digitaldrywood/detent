package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (o *Orchestrator) handleWorkspaceResourceExhaustion(ctx context.Context, state *State, event runpkg.Completion, running Running) bool {
	if decision, ok := runpkg.FailureDecision(event.Err); ok && decision.Outcome != "instance" {
		return false
	}
	reason := tracker.WorkspaceResourceMessage(runpkg.WorkspaceResourceClass(event.Err))
	if reason == "" || event.Result.TurnStarted || running.TurnCount > 0 || running.WorkProductPushed || running.Tokens.TotalTokens > 0 || event.Result.Tokens.TotalTokens > 0 {
		return false
	}
	o.finishForgeAvailabilityProbe(state, event, running)
	complete := func() {
		o.completeDurableWorkAttempt(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalCapacity,
			workAttemptErrorWorkspace, reason, "waiting", reason)
		releaseBackendCapacityProbe(state, running)
	}
	if !o.nativeWorkflow() {
		complete()
	}
	issue, _, err := o.restorePreTurnIssue(ctx, state, running, event.CompletedAt)
	if err != nil {
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, err)
		return true
	}
	if o.nativeWorkflow() {
		complete()
	}
	attempt := nextAttempt(running.Attempt)
	if err := o.retryMachineFailure(ctx, state, issue, attempt, event.CompletedAt, reason, running.WorkerHost); err != nil {
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, err)
		return true
	}
	o.applyExecutionRetryReceipt(state, issue.ID, event.Request.Execution)
	eventName := "workspace_host_resource_exhausted"
	if reason == telemetry.WorkspaceDiskExhaustionMessage {
		eventName = "workspace_host_disk_full"
	}
	recordStateEvent(state, telemetry.ActivityEvent{At: event.CompletedAt, Event: eventName, Message: reason + "; retrying " + issueLabel(running.Issue)})
	if o.logger != nil {
		o.logger.Log(ctx, slog.LevelWarn, "workspace preparation waiting for host capacity", "reason", reason, "issue_id", running.Issue.ID, "worker_host", running.WorkerHost, "retry_at", state.Retry[running.Issue.ID].DueAt)
	}
	return true
}

func preTurnFailureClass(event runpkg.Completion, running Running) string {
	if errors.Is(event.Err, runpkg.ErrExecutionAuthorityUnavailable) {
		return ""
	}
	preProvider := !event.Result.TurnStarted && running.TurnCount == 0 && !running.WorkProductPushed && running.Tokens.TotalTokens == 0 && event.Result.Tokens.TotalTokens == 0
	if preProvider {
		if errors.Is(event.Err, runpkg.ErrMergeWorkerStartupTimeout) {
			return backendcapacity.StartupTimeoutErrorClass
		}
		if capacity, ok := backendcapacity.As(event.Err); ok {
			switch capacity.Details.Kind {
			case backendcapacity.StartupTimeoutKind:
				return backendcapacity.StartupTimeoutErrorClass
			case backendcapacity.StartupFailureKind:
				return backendcapacity.StartupFailureErrorClass
			}
		}
	}
	if running.Cancellation != nil {
		return ""
	}
	if errors.Is(event.Err, runpkg.ErrSessionMemoryCeilingExceeded) || errors.Is(event.Err, runpkg.ErrSessionDurationExceeded) {
		return workAttemptErrorWorkspace
	}
	if errors.Is(event.Err, context.Canceled) {
		return ""
	}
	if capacity, ok := backendcapacity.As(event.Err); ok {
		if capacity.Details.Kind == backendcapacity.StartupFailureKind {
			return backendcapacity.StartupFailureErrorClass
		}
		return ""
	}
	if decision, ok := runpkg.FailureDecision(event.Err); ok {
		if decision.Outcome == "instance" {
			return workAttemptErrorWorkspace
		}
		return ""
	}
	if (preProvider || errors.Is(event.Err, runpkg.ErrWorkspacePreparation)) && errors.Is(event.Err, runpkg.ErrNativeRecoveryRequired) {
		return workAttemptErrorWorkspace
	}
	return ""
}

func (o *Orchestrator) handlePreTurnFailure(ctx context.Context, state *State, event runpkg.Completion, running Running) bool {
	class := preTurnFailureClass(event, running)
	if class == "" {
		return false
	}
	terminal := store.WorkAttemptTerminalFailure
	switch {
	case class == backendcapacity.StartupTimeoutErrorClass, errors.Is(event.Err, runpkg.ErrSessionDurationExceeded):
		terminal = store.WorkAttemptTerminalTimedOut
	case errors.Is(event.Err, runpkg.ErrSessionMemoryCeilingExceeded):
		terminal = store.WorkAttemptTerminalMemoryCeiling
	}
	metadata := map[string]any{"dispatch_source_state": running.DispatchSourceState}
	if capacityErr, ok := backendcapacity.As(event.Err); ok {
		metadata = mergeWorkAttemptMetadata(metadata, startupFailureMetadata(capacityErr.Details))
	}
	complete := func() {
		o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, terminal, class, event.Err.Error(), "failed", "instance workspace or startup failure", metadata)
		releaseBackendCapacityProbe(state, running)
	}
	if !o.nativeWorkflow() {
		complete()
	}
	if err := o.retryInstanceFailure(ctx, state, running, event.CompletedAt, event.Err.Error()); err != nil {
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, err)
		return true
	}
	o.applyExecutionRetryReceipt(state, running.Issue.ID, event.Request.Execution)
	if o.nativeWorkflow() {
		complete()
	}
	return true
}

// retryInstanceFailure attributes a failure to the instance: the issue keeps
// its dispatch lane and retries with backoff, and neither the issue nor the
// project is parked.
func (o *Orchestrator) retryInstanceFailure(ctx context.Context, state *State, running Running, at time.Time, message string) error {
	issue, _, err := o.restorePreTurnIssue(ctx, state, running, at)
	if err != nil {
		return err
	}
	if !stateIn(issue.State, o.cfg.ActiveStates) {
		o.releaseTerminalAttemptClaim(ctx, state, issue, at)
		return nil
	}
	if err := o.retryMachineFailure(ctx, state, issue, nextAttempt(running.Attempt), at, message, running.WorkerHost); err != nil {
		return err
	}
	recordStateEvent(state, telemetry.ActivityEvent{At: at, Event: "instance_failure_retry", Message: "instance failure for " + issueLabel(issue) + "; retrying without parking the issue or pausing the project"})
	return nil
}

func preTurnAttempt(attempt telemetry.WorkAttempt) bool {
	var metrics struct {
		Turns  *int `json:"turns"`
		Tokens int  `json:"total_tokens"`
	}
	if workAttemptHasPushedProduct(attempt) || json.Unmarshal([]byte(attempt.MetricsJSON), &metrics) != nil && strings.TrimSpace(attempt.MetricsJSON) != "" || metrics.Turns != nil && *metrics.Turns > 0 || metrics.Tokens > 0 {
		return false
	}
	switch strings.TrimSpace(attempt.ErrorClass) {
	case workAttemptErrorWorkspace, backendcapacity.StartupTimeoutErrorClass, backendcapacity.StartupFailureErrorClass:
		return true
	case workAttemptErrorRunner:
		return metrics.Turns != nil
	default:
		return false
	}
}

func (o *Orchestrator) restorePreTurnIssue(ctx context.Context, state *State, running Running, at time.Time) (connector.Issue, bool, error) {
	issue := running.Issue
	changed := false
	target := strings.TrimSpace(running.CompletionLane)
	if target == "" {
		target = strings.TrimSpace(running.DispatchSourceState)
	}
	if target == "" && normalizeState(issue.State) == normalizeState(planImplementationState) && !terminalAttemptHasWorkProduct(issue, running.WorkProductPushed) {
		target = terminalAttemptTodoState(o.cfg.ActiveStates)
	}
	reader, native := o.connector.(connector.WorkflowStateReader)
	if native && running.Mode == runpkg.RunModeMerge && running.CompletionLane == "" {
		target = issue.State
	}
	if native && running.CompletionLane == "" && (running.DispatchTargetState == "" || normalizeState(issue.State) == normalizeState(running.DispatchTargetState)) {
		states, err := reader.WorkflowStates(ctx)
		if err != nil {
			return issue, false, errors.Join(errors.New("read native workflow states"), err)
		}
		if !dispatchableState(states, target) {
			target = terminalAttemptTodoState(o.cfg.ActiveStates)
			if running.DiffStats.RecoveryStateAvailable {
				target = normalizeAutoPromoteConfig(o.cfg.AutoPromote).ReworkState
			}
		}
		lane, allowed := nativeRetryLane(states, issue.State, target)
		if !allowed {
			lane, allowed = nativeRetryLane(states, issue.State, issue.State)
		}
		if !allowed {
			return issue, false, errors.New("native workflow allows no instance retry from " + issue.State)
		}
		target = lane
	}
	if o.connector != nil && target != "" && normalizeState(issue.State) != normalizeState(target) && (running.DispatchTargetState == "" || normalizeState(issue.State) == normalizeState(running.DispatchTargetState)) {
		var err error
		if native {
			err = o.updateIssueStateByIDStrictWithMetadata(ctx, state, issue.ID, issue, target, at, terminalAttemptWithoutWorkProductReason, workflowLaneMetadata{})
		} else {
			err = o.updateIssueState(ctx, state, issue, target, at, terminalAttemptWithoutWorkProductReason)
		}
		if err != nil {
			return issue, false, err
		}
		issue.State = target
		changed = true
	}
	delete(state.Retry, issue.ID)
	delete(state.PriorAttempts, issue.ID)
	return issue, changed, nil
}

func failureUsesIssueRetry(err error) bool {
	decision, ok := runpkg.FailureDecision(err)
	return ok && decision.Outcome != "instance"
}
