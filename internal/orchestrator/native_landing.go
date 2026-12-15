package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

// nativeWorkflow reports whether the tracker is a hub-native project, whose
// workflow the hub states and whose Change Requests the runner lands.
func (o *Orchestrator) nativeWorkflow() bool {
	_, ok := o.connector.(connector.WorkflowStateReader)
	return ok
}

func (o *Orchestrator) completeNativeLandingRun(
	ctx context.Context,
	state *State,
	event runpkg.Completion,
	running Running,
) bool {
	landing := event.Result.NativeLanding
	reader, ok := o.connector.(connector.WorkflowStateReader)
	if landing == nil || !ok {
		return false
	}
	issue := running.Issue
	issueID := strings.TrimSpace(event.IssueID)
	protected := !landing.RequiresRework() && landing.RefusalKind == workspace.LandRefusalProtected
	unresolved := landing.Path == "merge_resolution_failed" && landing.RefusalKind == workspace.LandRefusalConflict && !landing.GateFailed
	if !landing.Landed && (protected || unresolved) {
		if signal, ok := workpad.SignalFromComment(event.Result.FinalMessage, "", ""); ok && signal != nil && permissionWaitCompletionAllowed(event) {
			if signal.Invalid != nil && strings.Contains(signal.Invalid.Message, "decision_request") {
				o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), "completion contract refused blocked human_action: "+signal.Invalid.Message)
				return true
			}
			if signal.Status == workpad.StatusBlocked && strings.TrimSpace(signal.HumanAction) != "" && signal.Fields["issue_contract_return_state"] == "" {
				if err := workpad.ValidateCompletionDecision(signal); err != nil {
					o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), "completion contract refused blocked human_action: "+err.Error())
					return true
				}
			}
		}
		if wait, reported := terminalPermissionWait(event.Result.FinalMessage); reported && wait.Source == "terminal_detent_status" && permissionWaitCompletionAllowed(event) {
			running.Issue = cloneIssue(issue)
			running.Issue.NativeLandingHeadSHA = landing.HeadSHA
			return o.parkPermissionWait(ctx, state, event, running, wait)
		}
	}
	pendingResolution := landing.Path == "merge_resolution_pending" && landing.RefusalKind == workspace.LandRefusalConflict
	if !landing.Landed && pendingResolution {
		if running.CompletionLane != "" || running.Cancellation != nil {
			return false
		}
		if !state.Draining && event.Request.DeferExecutionFinish && event.Request.RetainItemWorkspace && o.supervisor != nil {
			err := o.continueNativeRun(ctx, state, event, running, false)
			if err == nil {
				return true
			}
			o.warnNativeCompletion(issue, err)
		}
	}
	ciState := ""
	if landing.CI != nil {
		ciState = landing.CI.State
	}
	if tracker.NativeLandingPendingWait(landing.Landed, landing.Waiting, landing.RefusalKind, ciState) {
		if landing.HeadSHA != "" {
			issue.NativeLandingHeadSHA = landing.HeadSHA
		}
		o.waitForMergeWorkerRetry(ctx, state, event, running, issue, landing.Refusal,
			"merge_worker_waiting", "waiting to retry landing of ")
		return true
	}
	handoff := func(err error) bool {
		o.warnNativeCompletion(issue, err)
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, err)
		return true
	}
	finalState := event.Result.FinalState
	if finalState == "" {
		finalState = FinalStateCompleted
	}
	refusalDetail := nativeLandingRefusalDetail(landing)
	target := ""
	if landing.Landed {
		current, err := o.connector.FetchIssueStatesByIDs(ctx, []string{issueID})
		if err != nil {
			return handoff(fmt.Errorf("read the landed item: %w", err))
		}
		for _, candidate := range current {
			if strings.TrimSpace(candidate.ID) == issueID {
				target = candidate.State
			}
		}
		if target == "" {
			return handoff(fmt.Errorf("the landed item %s was not returned by the hub", issueID))
		}
		terminal := stateIn(target, o.cfg.TerminalStates)
		if !terminal {
			states, err := reader.WorkflowStates(ctx)
			if err != nil {
				return handoff(fmt.Errorf("read native workflow states: %w", err))
			}
			for _, candidate := range states {
				if normalizeState(candidate.Name) == normalizeState(target) && candidate.Terminal {
					terminal = true
				}
			}
			if !terminal {
				from := cloneIssue(issue)
				from.State = target
				lane, allowed := connector.CompletionLane(states, target, "", false)
				if !allowed {
					o.warnNativeCompletion(issue, fmt.Errorf("landed work has no terminal transition from %s", target))
				} else {
					if execution := o.nativeCompletionExecution(event); execution != nil && execution.Recovery().Issue.ReleaseDelivery != nil {
						if err := execution.Finish(ctx, "succeeded"); err != nil {
							return handoff(fmt.Errorf("record reconciled release delivery: %w", err))
						}
					}
					if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, from, lane, event.CompletedAt, "completed_active_review_transition", workflowLaneMetadata{}); err != nil {
						return handoff(fmt.Errorf("complete landed native item: %w", err))
					}
					target = lane
				}
			}
		}
	} else {
		states, err := reader.WorkflowStates(ctx)
		if err != nil {
			return handoff(fmt.Errorf("read native workflow states: %w", err))
		}
		cfg := normalizeAutoPromoteConfig(o.cfg.AutoPromote)
		lane, ok := nativeRetryLane(states, issue.State, cfg.ReworkState)
		if !ok {
			for _, candidate := range states {
				if normalizeState(candidate.Name) == normalizeState(issue.State) {
					continue
				}
				if lane, ok = nativeRetryLane(states, issue.State, candidate.Name); ok {
					break
				}
			}
		}
		if !ok {
			o.warnNativeCompletion(issue, fmt.Errorf("native workflow allows no dispatchable landing repair lane from %s", strings.TrimSpace(issue.State)))
			lane = issue.State
		}
		if normalizeState(lane) != normalizeState(issue.State) {
			if err := o.updateIssueStateByIDWithMetadata(ctx, state, issueID, issue, lane, event.CompletedAt, "completed_active_review_transition", workflowLaneMetadata{ReasonDetail: workpad.FinalSummary(refusalDetail)}); err != nil {
				return handoff(fmt.Errorf("move native item to %s: %w", lane, err))
			}
		}
		target = lane
	}
	comment := nativeLandingComment(landing, issue.State, target)
	message := nativeLandingEventMessage(landing, issue, target)
	metadata := nativeLandingMetadata(landing)

	if err := o.connector.CreateComment(ctx, issueID, comment); err != nil {
		o.warnNativeCompletion(issue, fmt.Errorf("comment on the landing: %w", err))
	}
	if err := o.abandonClaim(ctx, issueID); err != nil {
		return handoff(err)
	}
	attemptCompleted := o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", "worker completed", metadata)
	completed := Completed{
		Issue:                      cloneIssue(issue),
		SessionID:                  running.SessionID,
		StartedAt:                  running.StartedAt,
		CompletedAt:                event.CompletedAt,
		FinalState:                 finalState,
		successfulAttemptPersisted: attemptCompleted,
		Tokens:                     event.Result.Tokens,
		RuntimeIdentity:            running.RuntimeIdentity,
	}
	o.recordCompletionUsage(ctx, state, event, issue)
	o.recordCompletedActiveReviewTransition(state, issue, completed, target)
	if !landing.Landed {
		issue.State = target
		issue.NativeLandingHeadSHA = ""
		delete(state.Completed, issueID)
		attempt := nextAttempt(running.Attempt)
		o.scheduleRetryAfter(state, issue, attempt, event.CompletedAt, o.machineRetryDelay(attempt), refusalDetail, running.WorkerHost)
	}
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      event.CompletedAt,
		Event:   "completed_native_landing",
		Message: message,
	})
	if o.logger != nil {
		o.logger.Info("completed native landing",
			"issue_id", issueID, "identifier", issue.Identifier,
			"from_state", issue.State, "target_state", target,
			"landed", landing.Landed, "change_id", landing.ChangeID, "merge_sha", landing.MergeSHA, "refusal", landing.RefusalKind)
	}
	return true
}

func nativeLandingMetadata(landing *runpkg.NativeLanding) map[string]any {
	if landing == nil {
		return nil
	}
	metadata := map[string]any{"native_landing_path": landing.Path, "native_landing_packages": landing.Packages, "native_landed": landing.Landed, "native_change_id": landing.ChangeID, "native_version_id": landing.VersionID, "native_head_sha": landing.HeadSHA}
	if len(landing.ConflictFiles) > 0 {
		metadata["native_conflict_files"] = landing.ConflictFiles
	}
	if landing.CI != nil {
		metadata["native_ci"] = landing.CI
	}
	if landing.Rebased {
		metadata["rebased"] = true
	}
	if landing.BaseSHA != "" {
		metadata["native_base_sha"] = landing.BaseSHA
	}
	if landing.GateFailed {
		metadata["native_gate_failed"] = true
	}
	if landing.MergeSHA != "" {
		metadata["native_merge_sha"] = landing.MergeSHA
		metadata["native_base_ref"] = landing.BaseRef
	}
	if landing.RefusalKind != "" {
		metadata["native_landing_refusal"] = landing.RefusalKind
	}
	return metadata
}

func nativeLandingRefusalDetail(landing *runpkg.NativeLanding) string {
	reason := strings.TrimSpace(landing.Refusal)
	parts := make([]string, 0, 5)
	if reason != "" {
		parts = append(parts, reason)
	}
	if len(landing.ConflictFiles) > 0 {
		missing := make([]string, 0, len(landing.ConflictFiles))
		for _, file := range landing.ConflictFiles {
			if file != "" && !strings.Contains(reason, file) {
				missing = append(missing, file)
			}
		}
		if len(missing) > 0 {
			parts = append(parts, "conflict files: "+strings.Join(missing, ", "))
		}
	}
	if landing.ChangeID != "" && !strings.Contains(reason, landing.ChangeID) {
		id := "change " + landing.ChangeID
		if landing.VersionID != "" {
			id += " version " + landing.VersionID
		}
		if landing.HeadSHA != "" {
			id += " head " + shortCommit(landing.HeadSHA)
		}
		parts = append(parts, id)
	}
	if landing.BaseSHA != "" && !strings.Contains(reason, landing.BaseSHA) && !strings.Contains(reason, shortCommit(landing.BaseSHA)) {
		parts = append(parts, "base "+shortCommit(landing.BaseSHA))
	}
	return strings.Join(parts, "; ")
}

func nativeLandingComment(landing *runpkg.NativeLanding, from, to string) string {
	from, to = displayStateName(from), displayStateName(to)
	if landing.Landed {
		if landing.ChangeID == "" {
			return fmt.Sprintf("Verified source %s already delivered on %s as %s. Moved from %s to %s.", shortCommit(landing.HeadSHA), landing.BaseRef, shortCommit(landing.MergeSHA), from, to)
		}
		return fmt.Sprintf("Landed Change Request %s (head %s) on %s as %s by %s. Moved from %s to %s.",
			landing.ChangeID, shortCommit(landing.HeadSHA), landing.BaseRef, shortCommit(landing.MergeSHA), landing.Method, from, to)
	}
	detail := nativeLandingRefusalDetail(landing)
	if landing.VersionID != "" {
		return fmt.Sprintf("Change Request %s version %s (head %s) was not landed: %s Moved from %s to %s.",
			landing.ChangeID, landing.VersionID, shortCommit(landing.HeadSHA), detail, from, to)
	}
	return fmt.Sprintf("Change Request %s (head %s) was not landed: %s Moved from %s to %s.",
		landing.ChangeID, shortCommit(landing.HeadSHA), detail, from, to)
}

func nativeLandingEventMessage(landing *runpkg.NativeLanding, issue connector.Issue, target string) string {
	if landing.Landed {
		return "landed " + issueLabel(issue) + " on " + landing.BaseRef + " as " + shortCommit(landing.MergeSHA)
	}
	return "landing of " + issueLabel(issue) + " refused (" + landing.RefusalKind + "), moved to " + target
}
