package orchestrator

import (
	"context"
	"errors"

	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const ciUnavailableErrorClass = "ci_unavailable"

type CICondition = telemetry.CICondition

func (o *Orchestrator) handleCIUnavailableCompletion(
	ctx context.Context,
	state *State,
	event runpkg.Completion,
	running Running,
) bool {
	if !errors.Is(event.Err, runpkg.ErrCIUnavailable) {
		return false
	}
	if !o.nativeWorkflow() {
		o.releaseTerminalAttemptClaim(ctx, state, running.Issue, event.CompletedAt)
	}
	message := "CI interrupted this attempt. Retry the current step."
	o.completeDurableWorkAttempt(
		ctx,
		state,
		running,
		event.CompletedAt,
		store.WorkAttemptTerminalCapacity,
		ciUnavailableErrorClass,
		message,
		"waiting",
		message,
	)
	if workspaceIssueTerminal(running.Issue, o.cfg.TerminalStates) {
		o.releaseClaim(state, running.Issue.ID)
		return true
	}
	state.Retry[running.Issue.ID] = Retry{
		Issue:         cloneIssue(running.Issue),
		Attempt:       running.Attempt,
		DueAt:         event.CompletedAt,
		Error:         message,
		WorkerHost:    running.WorkerHost,
		CIUnavailable: true,
	}
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      event.CompletedAt.UTC(),
		Event:   "ci_unavailable_retry",
		Message: "retrying " + issueLabel(running.Issue),
	})
	return true
}

func cloneCICondition(condition *CICondition) *CICondition {
	if condition == nil {
		return nil
	}
	cloned := *condition
	return &cloned
}
