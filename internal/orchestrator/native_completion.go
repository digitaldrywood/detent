package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

var errNativeReviewPending = errors.New("waiting on review evidence for published Change version")

func (o *Orchestrator) completeNativeChangeRun(
	ctx context.Context,
	state *State,
	event runpkg.Completion,
	running Running,
	finalState string,
) bool {
	change := event.Result.NativeChange
	if change != nil && change.Landing != nil {
		event.Result.NativeLanding = change.Landing
		return o.completeNativeLandingRun(ctx, state, event, running)
	}
	if event.Result.NativeLanding != nil {
		return false
	}
	reader, ok := o.connector.(connector.WorkflowStateReader)
	if !ok {
		return false
	}
	if diffStatsPresent(event.Result.DiffStats) {
		running.DiffStats = event.Result.DiffStats
	}
	if event.Result.Output != runpkg.RunOutputPlanApprovalWait && o.handlePermissionWaitCompletion(ctx, state, event, running) {
		return true
	}
	mode := firstNonBlank(event.Request.Mode, running.Mode)
	recoveryRequired := errors.Is(event.Err, runpkg.ErrNativeRecoveryRequired)
	preProvider := !event.Result.TurnStarted && running.TurnCount == 0 && !running.WorkProductPushed && running.Tokens.TotalTokens == 0 && event.Result.Tokens.TotalTokens == 0
	mergeSourceCompletion := change != nil && (change.MergeResolution || change.NoChange != nil) && mode == runpkg.RunModeMerge
	if !mergeSourceCompletion && (event.Request.NativeLandingRework == nil && mergeWorkerIssue(running.Issue) || mode != "" && mode != runpkg.RunModeImplement) {
		return false
	}
	if finalState == "" {
		finalState = FinalStateCompleted
	}
	issue := running.Issue
	issueID := strings.TrimSpace(event.IssueID)
	handoff := func(err error) bool {
		o.warnNativeCompletion(issue, err)
		running.Issue = cloneIssue(issue)
		o.deferTrackerUnavailableCompletion(ctx, state, event, running, err)
		return true
	}
	if errors.Is(event.Err, runpkg.ErrExecutionAuthorityUnavailable) {
		return handoff(event.Err)
	}
	handoffPublished := func(issue connector.Issue, message string) bool {
		o.observeNativeCompletion(ctx, event, false)
		if err := o.abandonClaim(ctx, issue.ID); !claimReleaseSettled(err) {
			return handoff(err)
		}
		delete(state.Claimed, issue.ID)
		delete(state.Completed, issue.ID)
		attempt := nextAttempt(max(running.Attempt, state.Retry[issue.ID].Attempt))
		o.scheduleRetryAfter(state, issue, attempt, event.CompletedAt, o.machineRetryDelay(attempt), message, running.WorkerHost)
		o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", message, nativeChangeMetadata(event.Result.NativeChange))
		o.recordCompletionUsage(ctx, state, event, issue)
		return true
	}
	report, reported := phaserecovery.CompletionSignalFromMessage(event.Result.FinalMessage)
	if event.Err == nil && event.Result.Output == runpkg.RunOutputPlanApprovalWait {
		if !reported || report.Invalid != nil || report.Status != workpad.StatusBlocked || report.HumanAction != tracker.PlanApprovalQuestion {
			o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), "plan approval requires a typed question")
			return true
		}
		o.observeNativeCompletion(ctx, event, false)
		if execution := o.nativeCompletionExecution(event); execution != nil {
			if err := execution.Finish(ctx, "succeeded"); err != nil {
				return handoff(fmt.Errorf("persist plan approval question: %w", err))
			}
		}
		if normalizeState(issue.State) != normalizeState(blockedStatusState) {
			states, err := reader.WorkflowStates(ctx)
			if err != nil {
				return handoff(err)
			}
			if _, ok := connector.CompletionLane(states, issue.State, blockedStatusState, true); !ok || dispatchableState(states, blockedStatusState) {
				return handoff(errors.New("workflow has no human action destination for plan approval"))
			}
			if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issue.ID, issue, blockedStatusState, event.CompletedAt, "human_action", workflowLaneMetadata{ReasonDetail: event.Result.FinalMessage}); err != nil {
				return handoff(err)
			}
		}
		running.Issue.State, running.Issue.WorkpadSignal = blockedStatusState, report
		if err := o.abandonClaim(ctx, issueID); err != nil {
			return handoff(err)
		}
		o.completeDurableWorkAttempt(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", "plan approval requested")
		delete(state.Claimed, issueID)
		delete(state.Retry, issueID)
		o.recordCompletionUsage(ctx, state, event, running.Issue)
		return true
	}
	cfg := normalizeAutoPromoteConfig(o.cfg.AutoPromote)
	humanReview := cfg.humanReviewEnabled() || autoPromoteOptoutLabel(issue, cfg)
	var reviewInfrastructureErr error
	if !humanReview && nativeSourceReviewWait(event) {
		reviewInfrastructureErr = event.Err
		event.Err = nil
		finalState = FinalStateCompleted
		event.Result.FinalState = FinalStateCompleted
	}
	retryReason := terminalAttemptWithoutWorkProductReason
	retryErrorClass := terminalAttemptWithoutWorkProductReason
	retryMessage := noWorkProductMessage
	recordedWorkProduct := change != nil && (change.VersionID != "" || change.Changed && change.ChangeID != "" && change.HeadSHA != "")
	if !recordedWorkProduct && event.Err != nil && event.Request.Execution != nil {
		recovery := event.Request.Execution.Recovery()
		if current := recovery.ChangeDetail; current != nil && current.Change.ID != "" && (recovery.SourceVersionID == "" || recovery.SourceVersionID == current.Change.CurrentVersion) {
			var published *tracker.ChangeVersion
			for i := range current.Versions {
				if current.Versions[i].ID == current.Change.CurrentVersion {
					published = &current.Versions[i]
					break
				}
			}
			for _, attempt := range recovery.Attempts {
				source := attempt.Finalization
				if source == nil || !source.Changed || source.ChangeID != current.Change.ID || source.BaseSHA == "" || source.HeadSHA == "" || recovery.SourceAttemptID != "" && recovery.SourceAttemptID != attempt.AttemptID {
					continue
				}
				if current.Change.CurrentVersion == "" && source.VersionID == "" {
					recordedWorkProduct = true
					break
				}
				if published != nil && published.ID == source.VersionID && published.BaseSHA == source.BaseSHA && published.HeadSHA == source.HeadSHA && (published.Validation == nil || published.Validation.ExitCode == 0 && published.Validation.HeadSHA == published.HeadSHA) {
					recordedWorkProduct = true
				}
				if recordedWorkProduct {
					break
				}
			}
		}
	}
	if recordedWorkProduct || change != nil && change.NoChange != nil {
		retryReason = "state_transition"
		retryErrorClass = ""
		retryMessage = "published source requires further work"
	}

	if event.Err != nil || terminalStateForRun(nil, finalState) != store.WorkAttemptTerminalSuccess {
		headMoved := change != nil && change.VersionCode == workspace.LandRefusalHeadMoved
		decision, attributed := runpkg.FailureDecision(event.Err)
		if !headMoved && (preProvider || errors.Is(event.Err, runpkg.ErrValidatorInfrastructure) || errors.Is(event.Err, runpkg.ErrReviewConversationsUnavailable) || attributed && decision.Outcome == "instance") && o.handlePreTurnFailure(ctx, state, event, running) {
			return true
		}
		states, err := reader.WorkflowStates(ctx)
		if err != nil {
			return handoff(fmt.Errorf("read native workflow states: %w", err))
		}
		target := terminalAttemptTodoState(o.cfg.ActiveStates)
		var allowed bool
		if !headMoved && humanReview && !recoveryRequired && preTurnFailureClass(event, running) == "" {
			review := cfg.reviewTargetState()
			if autoPromoteOptoutLabel(issue, cfg) {
				review = cfg.SourceState
			}
			target, allowed = connector.LandingRefusalLane(states, issue.State, review, false)
			if !allowed {
				return handoff(fmt.Errorf("native workflow allows no move from %s to the review lane %s", issue.State, review))
			}
		} else {
			if running.DiffStats.RecoveryStateAvailable || (recordedWorkProduct || headMoved) && dispatchableState(states, cfg.ReworkState) {
				target = cfg.ReworkState
			}
			target, allowed = nativeRetryLane(states, issue.State, target)
			if !allowed && !recoveryRequired && !headMoved && running.Cancellation == nil && !errors.Is(event.Err, context.Canceled) {
				target, allowed = nativeMachineRetryLane(states, issue.State, cfg.ReworkState, issue.State)
			}
			if !allowed {
				return handoff(fmt.Errorf("native workflow allows no retry from %s", issue.State))
			}
		}
		if normalizeState(issue.State) != normalizeState(target) {
			metadata := workflowLaneMetadata{}
			if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, issue, target, event.CompletedAt, retryReason, metadata); err != nil {
				return handoff(fmt.Errorf("move failed native item to %s: %w", target, err))
			}
		}
		failed := running
		failed.Issue.State = target
		failed.CompletionLane = target
		if !headMoved && o.handlePreTurnFailure(ctx, state, event, failed) {
			o.recordCompletionUsage(ctx, state, event, issue)
			return true
		}
		terminal := terminalStateForRun(event.Err, finalState)
		class := runnerWorkAttemptErrorClass(event.Err)
		message := errorString(event.Err)
		issue.State = target
		if dispatchableState(states, target) && running.Cancellation == nil && !errors.Is(event.Err, context.Canceled) {
			if err := o.retryMachineFailureWithReceipt(ctx, state, issue, nextAttempt(max(running.Attempt, state.Retry[issueID].Attempt)), event.CompletedAt, message, running.WorkerHost, event.Request.Execution); err != nil {
				return handoff(err)
			}
		} else {
			if err := o.abandonClaim(ctx, issueID); err != nil {
				return handoff(err)
			}
			o.releaseClaim(state, issueID)
		}
		o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, terminal, class, message, "failed", "native worker failed; source preserved", nativeChangeMetadata(change))
		o.recordCompletionUsage(ctx, state, event, issue)
		return true
	}
	if change != nil && change.NoChange != nil {
		if source, ok := event.Request.Execution.(runpkg.NativeSourceIterationExecution); ok {
			current, err := source.SourceReview(ctx)
			if err != nil {
				return handoff(err)
			}
			if current.NoChange == nil || current.NoChange.VersionID() != change.NoChange.VersionID() {
				return handoff(runpkg.ErrNativeRecoveryRequired)
			}
			change = &current
		}
	}
	if change != nil && change.NoChange != nil {
		retryMessage = firstNonBlank(change.VersionError, "no-change evidence requires review and validation")
		retryMessage = nativeCompletionReason(retryMessage, nil, "", change.ImplementationReview)
		retryMessage = nativeCompletionReason(retryMessage, nil, "", change.Validator)
		if change.SecurityAudit != nil {
			retryMessage += "\n\n" + change.SecurityAudit.Run.RepairEvidence()
		}
	}
	reportedHumanAction := reported && report != nil && report.Invalid == nil && strings.TrimSpace(report.HumanAction) != ""
	if reportedHumanAction {
		issue.WorkpadSignal = report
	}
	humanReview = humanReview || reportedHumanAction
	blocked := reported && report != nil && report.Invalid == nil && report.Status == workpad.StatusBlocked
	clearedBlockers := false
	dependencyWait := false
	completionObserved := false
	if blocked {
		blocked = len(report.Blockers) > 0 && report.HumanAction == "" && report.ReasonCode == ""
		for _, blocker := range report.Blockers {
			blocked = blocked && blocker.Owner == workpad.BlockerOwnerOrchestrator && !blocker.Unverifiable && blocker.Predicate != nil && blocker.Predicate.Type == workpad.PredicateIssueState
		}
		if blocked {
			reportedIssue := cloneIssue(issue)
			reportedIssue.DependencySource = connector.BlockedRefSourceWorkpad
			resolved := o.resolveBlockerPredicateReferences(ctx, reportedIssue, report.Blockers, nil, false)
			evidence := o.evaluateRecordedBlockerSignal(ctx, state, reportedIssue, report, resolved, event.CompletedAt, true)
			clearedBlockers = evidence.Found && !evidence.Holds && !evidence.Unverifiable && !evidence.HumanOwned
			if evidence.Found && evidence.Holds && !evidence.Unverifiable && !evidence.HumanOwned && issue.DependencySource == connector.BlockedRefSourceNative && event.Request.Execution != nil {
				o.observeNativeCompletion(ctx, event, false)
				completionObserved = true
				if err := event.Request.Execution.Finish(ctx, "succeeded"); err != nil {
					return handoff(fmt.Errorf("persist dependency completion: %w", err))
				}
				refreshed, err := o.refreshCompletionLane(ctx, running)
				if err != nil {
					return handoff(fmt.Errorf("read completed dependencies: %w", err))
				}
				issue = refreshed
				dependencyWait = nativeDependencyWaitOwned(issue, evidence, resolved)
			}
			blocked = !clearedBlockers
		}
	}
	if o.completeRecordedInstanceBlockers(ctx, state, event, running, report) {
		return true
	}
	publicationRefused := !humanReview && change != nil && change.VersionCode == workspace.LandRefusalHeadMoved
	accepted := reported && report != nil && report.Invalid == nil && report.Status == workpad.StatusComplete && len(report.Blockers) == 0 && report.HumanAction == ""
	if change == nil && !blocked && !clearedBlockers && (humanReview || running.DiffStats.Status != "clean" || running.DiffStats.UnpushedCommits > 0) {
		return false
	}
	if change != nil && change.Error != "" {
		return handoff(errors.New(change.Error))
	}
	changed := change != nil && change.Changed
	if changed && change.ChangeID == "" {
		return handoff(fmt.Errorf("native change request was not opened: %s", change.Error))
	}
	if changed && change.VersionID == "" && change.VersionError == "" {
		return handoff(errors.New("the native change has no published current version"))
	}
	states, err := reader.WorkflowStates(ctx)
	if err != nil {
		return handoff(fmt.Errorf("read native workflow states: %w", err))
	}
	reviewChangesRequested := false
	var reviewUnsatisfiableCriteria []string
	repairPending := false
	if change != nil && change.NoChange == nil {
		var reviewErr error
		var review connector.ChangeReview
		change, review, reviewErr = o.refreshNativeChangeReview(ctx, issueID, change)
		if reviewErr != nil {
			return handoff(reviewErr)
		}
		repairPending = review.RepairPending
		reviewChangesRequested = review.ChangesRequested && (report == nil || len(report.Blockers) == 0 && report.HumanAction == "")
		reviewUnsatisfiableCriteria = review.UnsatisfiableCriteria
	}
	if repairPending && !humanReview && !blocked && !clearedBlockers && change != nil && change.VersionError == "" {
		target := issue.State
		if !dispatchableState(states, target) {
			var allowed bool
			target, allowed = nativeRetryLane(states, issue.State, cfg.ReworkState)
			if !allowed {
				return handoff(errors.New("native workflow has no dispatchable repair wait lane"))
			}
			if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, issue, target, event.CompletedAt, "state_transition", workflowLaneMetadata{}); err != nil {
				return handoff(err)
			}
		}
		issue.State = target
		if err := o.retryMachineFailure(ctx, state, issue, nextAttempt(max(running.Attempt, state.Retry[issueID].Attempt)), event.CompletedAt, "independent failure awaits repair dependency", running.WorkerHost); err != nil {
			return handoff(err)
		}
		o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", "independent failure awaits repair dependency", nativeChangeMetadata(change))
		o.recordCompletionUsage(ctx, state, event, issue)
		return true
	}
	noChangeAccepted := !humanReview && accepted && change.NoChangeAccepted(cfg.Gate)
	if noChangeAccepted {
		sha, evidence, valid := workpad.NoChangeCompletion(report)
		noChangeAccepted = valid && sha == change.NoChange.ReportedSHA && evidence == change.NoChange.Evidence
	}
	if noChangeAccepted && event.Request.Execution != nil {
		noChangeAccepted = event.Request.Execution.Recovery().Lease.PolicyID == change.NoChange.PolicyID
	}
	needsReview := change != nil && change.VersionError != "" || !changed && !noChangeAccepted || reported && !accepted
	review := cfg.reviewTargetState()
	if reportedHumanAction || explicitHumanAction(issue) != "" {
		review = blockedStatusState
	}
	if autoPromoteOptoutLabel(issue, cfg) {
		review = cfg.SourceState
	}
	target, ok := connector.CompletionLane(states, issue.State, review, changed || needsReview)
	if changed || needsReview {
		if humanReview {
			target, ok = connector.LandingRefusalLane(states, issue.State, review, false)
		} else {
			target, ok = "", false
		}
	}
	if blocked {
		if dependencyWait {
			target, ok = nativeDependencyWaitLane(states, issue, cfg.ReworkState)
		} else {
			target, ok = nativeRetryLane(states, issue.State, cfg.ReworkState)
			if !ok {
				target, ok = nativeRetryLane(states, issue.State, "Todo")
			}
		}
	}

	if clearedBlockers {
		target, ok = connector.CompletionLane(states, issue.State, normalizeDependencyAutoUnblockConfig(o.cfg.DependencyAutoUnblock).TargetState, true)
	}
	validatorRework := change != nil && change.Validator != nil && change.Validator.Verdict == "rework" && (report == nil || len(report.Blockers) == 0 && report.HumanAction == "")
	implementationRework := change != nil && change.ImplementationReview != nil && change.ImplementationReview.Verdict == gate.ValidatorVerdictRework && (report == nil || len(report.Blockers) == 0 && report.HumanAction == "")
	auditRework := change != nil && change.SecurityAudit != nil && (change.SecurityAudit.Verdict == "rework" || change.SecurityAudit.Verdict == "wait") && (report == nil || len(report.Blockers) == 0 && report.HumanAction == "")
	if auditRework && change.NoChange == nil {
		retryMessage += "\n\n" + change.SecurityAudit.Run.RepairEvidence()
	}
	var unsatisfiableCriteria []string
	if !blocked && !clearedBlockers && (report == nil || len(report.Blockers) == 0 && report.HumanAction == "") && change != nil && change.VersionError == "" {
		unsatisfiableCriteria = reviewUnsatisfiableCriteria
		if change.Validator != nil {
			unsatisfiableCriteria = change.Validator.UnsatisfiableCriteria()
		}
		if len(unsatisfiableCriteria) > 0 {
			validatorRework = true
			retryMessage += "\n\nPropose an equivalent pre-merge check for each unverified criterion. Preserve the original acceptance requirement and ask for a specific decision if meeting it requires a scope change.\n- " + strings.Join(unsatisfiableCriteria, "\n- ")
		}
	}
	unfinished := publicationRefused || (reviewChangesRequested || auditRework || validatorRework || implementationRework || change != nil && reported && report != nil && report.Invalid == nil && report.Status == workpad.StatusInProgress && len(report.Blockers) == 0 && report.HumanAction == "")
	start := running.CompletionSourceStart
	treeUnchanged := start.Captured && strings.TrimSpace(start.Fingerprint.WorkspaceTree) != "" && strings.TrimSpace(running.DiffStats.TreeSHA) != "" && strings.TrimSpace(start.Fingerprint.WorkspaceTree) == strings.TrimSpace(running.DiffStats.TreeSHA)
	headUnchanged := !changed || treeUnchanged || start.Captured && start.WorkspaceHeadAvailable && strings.TrimSpace(change.HeadSHA) != "" && strings.TrimSpace(start.Fingerprint.WorkspaceHead) == strings.TrimSpace(change.HeadSHA)
	staleRework := unfinished && headUnchanged && !blocked && !clearedBlockers && !humanReview && normalizeState(issue.State) == normalizeState(cfg.ReworkState) &&
		(reviewChangesRequested || auditRework || validatorRework || implementationRework)
	if staleRework {
		unfinished = false
		retryMessage = nativeCompletionReason(retryMessage, nil, "", change.Validator)
		retryMessage = nativeCompletionReason(retryMessage, nil, "", change.ImplementationReview)
		var rejection strings.Builder
		rejection.WriteString(retryMessage)
		if execution := event.Request.Execution; execution != nil {
			if detail := execution.Recovery().ChangeDetail; detail != nil && detail.Change.ID == change.ChangeID && detail.Change.CurrentVersion == change.VersionID {
				for _, review := range detail.Reviews {
					if review.VersionID == change.VersionID && review.Decision == "changes_requested" {
						fmt.Fprintf(&rejection, "\n\n%s: %s", review.ID, review.Body)
					}
				}
			}
		}
		retryMessage = rejection.String()
	}
	if unfinished {
		if rework, allowed := nativeRetryLane(states, issue.State, cfg.ReworkState); allowed {
			target, ok = rework, true
		}
	}
	if !humanReview && !blocked && !unfinished && !staleRework && changed && change.VersionID != "" && change.VersionError == "" && !change.Reviewed && (!reported || accepted) {
		event.Result.NativeChange = change
		validatorCapabilityWait := errors.Is(reviewInfrastructureErr, runpkg.ErrValidatorCapabilityUnavailable) ||
			change.Validator != nil && change.Validator.VersionID == change.VersionID && change.Validator.HeadSHA == change.HeadSHA && change.Validator.Verdict == gate.ValidatorVerdictWait
		if !validatorCapabilityWait {
			if execution := o.nativeCompletionExecution(event); o.supervisor != nil && execution != nil {
				if _, available := execution.(runpkg.NativeReviewContinuationExecution); available {
					if err := o.continueNativeRun(ctx, state, event, running, true); err == nil {
						return true
					} else {
						o.warnNativeCompletion(issue, err)
					}
				}
			}
		}
		message := "Review the published Change version using its retained source and check receipts."
		if reviewInfrastructureErr != nil {
			message += "\n\n" + reviewInfrastructureErr.Error()
		} else if change.Validator != nil && change.Validator.Verdict == gate.ValidatorVerdictWait && strings.TrimSpace(change.Validator.Summary) != "" {
			message += "\n\n" + strings.TrimSpace(change.Validator.Summary)
		}
		if target, allowed := nativeMachineRetryLane(states, issue.State, issue.State, cfg.ReworkState, "Todo"); allowed && normalizeState(target) != normalizeState(issue.State) {
			if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, issue, target, event.CompletedAt, "state_transition", workflowLaneMetadata{}); err != nil {
				return handoff(err)
			}
			issue.State = target
		}
		return handoffPublished(issue, message)
	}
	if !humanReview && !blocked && !publicationRefused && (staleRework || change != nil && change.VersionError != "" || !ok && (needsReview || changed && !change.Reviewed)) {
		o.observeNativeCompletion(ctx, event, false)
		if !changed || staleRework {
			retryState := terminalAttemptTodoState(o.cfg.ActiveStates)
			if running.DiffStats.RecoveryStateAvailable || staleRework {
				retryState = cfg.ReworkState
			}
			retryState, allowed := nativeRetryLane(states, issue.State, retryState)
			if !allowed && !staleRework {
				retryState, allowed = nativeMachineRetryLane(states, issue.State, cfg.ReworkState, issue.State)
			}
			if !allowed {
				return handoff(fmt.Errorf("native workflow allows no retry from %s", issue.State))
			}
			if normalizeState(issue.State) != normalizeState(retryState) {
				if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, issue, retryState, event.CompletedAt, retryReason, workflowLaneMetadata{}); err != nil {
					return handoff(fmt.Errorf("move unfinished native item to %s: %w", retryState, err))
				}
			}
			issue.State = retryState
			if err := o.retryMachineFailure(ctx, state, issue, nextAttempt(max(running.Attempt, state.Retry[issueID].Attempt)), event.CompletedAt, retryMessage, running.WorkerHost); err != nil {
				return handoff(err)
			}
			o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, retryErrorClass, retryMessage, "completed", "provider completed; issue acceptance is not recorded", nativeChangeMetadata(change))
			o.recordCompletionUsage(ctx, state, event, issue)
			return true
		}
		if err := o.retryMachineFailure(ctx, state, issue, nextAttempt(max(running.Attempt, state.Retry[issueID].Attempt)), event.CompletedAt, firstNonBlank(change.VersionError, retryMessage), running.WorkerHost); err != nil {
			return handoff(err)
		}
		o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", "provider completed; issue acceptance is not recorded", nativeChangeMetadata(change))
		o.recordCompletionUsage(ctx, state, event, issue)
		return true
	}
	unaddressedRefusal, resolvedRefusal := "", false
	if changed && change.Reviewed && !needsReview && !unfinished {
		if refusal := o.nativeReviewConversationRefusal(event, change); refusal != "" {
			unaddressedRefusal, resolvedRefusal = refusal, event.Result.ReviewConversationsCleared
			if resolvedRefusal {
				unaddressedRefusal = ""
			}
		}
	}
	if unaddressedRefusal != "" {
		target, ok = nativeMachineRetryLane(states, issue.State, cfg.ReworkState, issue.State)
		if !ok {
			return handoffPublished(issue, unaddressedRefusal)
		}
	} else if changed && change.Reviewed && !needsReview && !unfinished && !autoPromoteOptoutLabel(issue, cfg) {
		landing, direct := connector.CompletionLane(states, issue.State, autoPromoteMergingState, true)
		landingLane := direct && dispatchableState(states, landing)
		_, terminal := connector.CompletionLane(states, issue.State, "", false)
		_, landingExecution := o.nativeCompletionExecution(event).(runpkg.LandingExecution)
		canContinue := landingExecution && o.supervisor != nil
		if landingLane && (!terminal || normalizeState(issue.State) == normalizeState(cfg.ReworkState)) {
			if _, allowed := connector.CompletionLane(states, landing, "", false); allowed {
				if err := o.updateIssueStateByIDStrictWithMetadata(ctx, state, issueID, issue, landing, event.CompletedAt, string(AutoPromoteReasonReady), workflowLaneMetadata{}); err != nil {
					return handoff(err)
				}
				issue.State = landing
				running.Issue = cloneIssue(issue)
				running.DispatchTargetState = landing
				terminal = true
			}
		}
		if terminal && canContinue {
			if err := o.continueNativeRun(ctx, state, event, running, false); err == nil {
				comment := nativeReusedDispositionComment(change)
				if resolvedRefusal {
					comment = strings.TrimSpace(comment + "\n\n" + workspace.ReviewConversationsResolvedText)
				}
				if comment != "" {
					if err := o.connector.CreateComment(ctx, issueID, comment); err != nil {
						o.warnNativeCompletion(issue, fmt.Errorf("comment on the landing continuation: %w", err))
					}
				}
				return true
			} else {
				o.warnNativeCompletion(issue, err)
			}
		}
		event.Result.NativeChange = change
		if !terminal {
			message := fmt.Sprintf("The reviewed version is ready for landing. The workflow has no terminal path from %s.", strings.TrimSpace(issue.State))
			o.warnNativeCompletion(issue, errors.New(message))
			return handoffPublished(issue, message)
		}
		if runtime, ok := o.nativeCompletionExecution(event).(runpkg.LandingRuntimeExecution); ok {
			if err := runtime.ObserveLanding(ctx, runpkg.NativeLanding{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA, Waiting: true}); err != nil {
				return handoff(fmt.Errorf("record reviewed version awaiting landing: %w", err))
			}
		}
		issue.NativeLandingHeadSHA = change.HeadSHA
		return handoffPublished(issue, "Land the reviewed Change version using its current receipts.")
	}
	if !ok {
		if change != nil && change.VersionError != "" {
			return handoff(errors.New(change.VersionError))
		}
		if changed || needsReview {
			return handoff(fmt.Errorf("native workflow allows no move from %s to the review lane %s", strings.TrimSpace(issue.State), review))
		}
		return handoff(fmt.Errorf("native workflow allows no move from %s to a terminal lane", strings.TrimSpace(issue.State)))
	}
	var comment string
	if needsReview {
		disposition := "no valid complete detent-status disposition"
		if report != nil && report.Invalid == nil {
			disposition = "detent-status " + report.Status
		}
		comment = fmt.Sprintf("The provider turn completed with %s. Moved from %s to %s; the completed turn and any genuine source version are preserved, but issue acceptance is not recorded.", disposition, displayStateName(issue.State), displayStateName(target))
		if unfinished && normalizeState(target) == normalizeState(cfg.ReworkState) {
			comment = fmt.Sprintf("The provider turn completed with %s and no reported blocker or human action. Implementation remains unfinished in %s; the completed turn and any genuine source version are preserved for further work, but issue acceptance is not recorded.", disposition, displayStateName(target))
		}
	} else if unaddressedRefusal != "" {
		comment = fmt.Sprintf("Rework returned Change Request %s (head %s) unchanged and resolved none of the review conversations that blocked its landing, so it was not sent back to Merging. Moved from %s to %s. Address or dismiss each conversation on the pull request, then move the item to Merging.\n\n%s",
			change.ChangeID, shortCommit(change.HeadSHA), displayStateName(issue.State), displayStateName(target), unaddressedRefusal)
	} else if noChangeAccepted {
		comment = fmt.Sprintf("No change needed: required review and validation accepted the evidence on base %s. Moved from %s to %s.\n\n%s", change.NoChange.VerifiedSHA, displayStateName(issue.State), displayStateName(target), change.NoChange.Evidence)
	} else {
		comment = nativeCompletionComment(change, issue.State, target)
		if resolvedRefusal {
			comment += " " + workspace.ReviewConversationsResolvedText
		}
	}
	if needsReview {
		comment = nativeCompletionReason(comment, report, event.Result.FinalMessage, nil)
		if change != nil && change.NoChange != nil {
			comment = nativeCompletionReason(comment, nil, "", change.ImplementationReview)
			comment = nativeCompletionReason(comment, nil, "", change.Validator)
		}
		if change != nil && change.VersionError != "" {
			comment += "\n\n" + change.VersionError
		}
	}
	if auditRework {
		comment += "\n\n" + change.SecurityAudit.Run.RepairEvidence()
	}
	reason := "completed_active_review_transition"
	if validatorRework {
		reason = string(AutoPromoteReasonValidatorRework)
		comment = nativeCompletionComment(change, issue.State, target)
		if len(unsatisfiableCriteria) > 0 {
			if change.Validator == nil {
				comment = fmt.Sprintf("The validator requested changes to the acceptance evidence for Change Request %s (head %s). Moved from %s to %s.", change.ChangeID, shortCommit(change.HeadSHA), displayStateName(issue.State), displayStateName(target))
			}
			comment += "\n\nPropose equivalent pre-merge criteria and evidence in the Change outcome. Preserve the original acceptance requirement and ask for a specific decision if scope must change:\n- " + strings.Join(unsatisfiableCriteria, "\n- ")
		}
	}
	if normalizeState(issue.State) != normalizeState(target) {
		metadata := workflowLaneMetadata{ReasonDetail: workpad.FinalSummary(comment)}
		if reportedHumanAction && normalizeState(target) == normalizeState(blockedStatusState) {
			metadata.ReasonDetail = workpad.BlockedDetail(comment, report.HumanAction)
		}
		if err := o.updateIssueStateByIDWithMetadata(ctx, state, issueID, issue, target, event.CompletedAt, reason, metadata); err != nil {
			return handoff(fmt.Errorf("move native item to %s: %w", target, err))
		}
	}
	if err := o.connector.CreateComment(ctx, issueID, comment); err != nil {
		o.warnNativeCompletion(issue, fmt.Errorf("comment on the completed run: %w", err))
	}
	if !completionObserved && (!changed || needsReview) {
		o.observeNativeCompletion(ctx, event, !needsReview && !unfinished)
	}
	machineRetry := !dependencyWait && explicitHumanAction(issue) == "" && dispatchableState(states, target) && (blocked || needsReview || unfinished || staleRework || unaddressedRefusal != "")
	if !machineRetry {
		if err := o.abandonClaim(ctx, issueID); err != nil {
			return handoff(err)
		}
	}
	if machineRetry {
		issue.State = target
		attempt := nextAttempt(max(running.Attempt, state.Retry[issueID].Attempt))
		if unfinished && !blocked && !publicationRefused && !reviewChangesRequested && !validatorRework && !implementationRework && !auditRework && unaddressedRefusal == "" && change != nil && change.VersionError == "" && change.VersionID != "" && len(implementProgressSourceKinds(running, issue)) > 0 {
			attempt = 1
		}
		if err := o.retryMachineFailure(ctx, state, issue, attempt, event.CompletedAt, comment, running.WorkerHost); err != nil {
			return handoff(err)
		}
	}
	attemptCompleted := o.completeDurableWorkAttemptWithMetadata(ctx, state, running, event.CompletedAt, store.WorkAttemptTerminalSuccess, "", "", "completed", "worker completed", nativeChangeMetadata(change))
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
	if !machineRetry {
		delete(state.Retry, issueID)
		o.recordCompletedActiveReviewTransition(state, issue, completed, target)
		if dependencyWait {
			delete(state.Completed, issueID)
		}
	}
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      event.CompletedAt,
		Event:   "completed_issue_review_transition",
		Message: "moved " + issueLabel(issue) + " from " + strings.TrimSpace(issue.State) + " to " + target + " after successful completion",
	})
	if o.logger != nil {
		changeID := ""
		if change != nil {
			changeID = change.ChangeID
		}
		o.logger.Info("completed native issue transition",
			"issue_id", issueID, "identifier", issue.Identifier,
			"from_state", issue.State, "target_state", target,
			"changed", changed, "change_id", changeID)
	}
	return true
}

func (o *Orchestrator) nativeCompletionExecution(event runpkg.Completion) runpkg.Execution {
	if event.Request.Execution != nil {
		return event.Request.Execution
	}
	if source, ok := o.scheduling.(interface{ RunExecution(string) runpkg.Execution }); ok {
		return source.RunExecution(event.IssueID)
	}
	return nil
}

// nativeReviewConversationRefusal returns the review-conversation landing
// refusal recorded for exactly the version this run returned.
func (o *Orchestrator) nativeReviewConversationRefusal(event runpkg.Completion, change *runpkg.NativeChange) string {
	execution := o.nativeCompletionExecution(event)
	if execution == nil || change == nil {
		return ""
	}
	recovery := execution.Recovery()
	if recovery.Change == nil || recovery.Change.ChangeID != change.ChangeID || recovery.Change.VersionID != change.VersionID || recovery.Change.HeadSHA != change.HeadSHA {
		return ""
	}
	return runpkg.NativeReviewConversationRefusal(recovery)
}

func (o *Orchestrator) observeNativeCompletion(ctx context.Context, event runpkg.Completion, accepted bool) {
	execution := o.nativeCompletionExecution(event)
	if runtime, ok := execution.(runpkg.RuntimeExecution); ok {
		at := time.Now().UTC()
		if err := runtime.ObserveRuntime(ctx, tracker.NativeRuntimeObservation{HeartbeatAt: at, Phase: "completed", Completion: &tracker.NativeCompletionObservation{AcceptanceRecorded: accepted, ObservedAt: at}}); err != nil {
			o.warnNativeCompletion(event.Request.Issue, fmt.Errorf("observe host completion: %w", err))
		}
	}
}

func (o *Orchestrator) nativeContinuationContext(ctx context.Context, running *Running) context.Context {
	ctx, running.cancel = context.WithTimeoutCause(ctx, o.cfg.MergeWorkerMaxDuration, runpkg.ErrMergeWorkerDurationExceeded)
	ctx, running.stop = context.WithCancelCause(ctx)
	return ctx
}

func (o *Orchestrator) continueNativeRun(ctx context.Context, state *State, event runpkg.Completion, running Running, reviewOnly bool) error {
	request := event.Request
	request.Execution = o.nativeCompletionExecution(event)
	_, available := request.Execution.(runpkg.LandingExecution)
	landing := event.Result.NativeLanding
	repair := !reviewOnly && landing != nil && landing.Path == "merge_resolution_pending" && landing.RefusalKind == workspace.LandRefusalConflict
	if reviewOnly {
		_, available = request.Execution.(runpkg.NativeReviewContinuationExecution)
	} else if repair {
		_, available = request.Execution.(runpkg.NativeSourceIterationExecution)
	}
	if !available || o.supervisor == nil {
		return errors.New("native landing execution is unavailable")
	}
	if running.CompletionOwnershipReleased {
		delete(state.Running, event.IssueID)
		planner := o.dispatchPlanner()
		if planner.hardAvailableSlots(state) == 0 || !planner.stateSlotsAvailable(running.Issue, state) ||
			!dispatchHostConfig(o.cfg).SlotsAvailable(running.WorkerHost, workerHostCounts{state}.count) {
			return runpkg.ErrModelPermitUnavailable
		}
		slot, acquired, decision := o.acquireGlobalDispatchSlot(ctx, running.Issue, running.WorkerHost, o.clockNow(), 0)
		if !acquired {
			return fmt.Errorf("native worker capacity unavailable: %s", decision.Reason)
		}
		running.globalSlot = slot
	}
	if !reviewOnly {
		if running.cancel != nil {
			running.cancel()
		}
		ctx = o.nativeContinuationContext(ctx, &running)
	}
	request.Issue = running.Issue
	request.Policy = running.Policy
	request.Mode = runpkg.RunModeMerge
	request.NativeReviewContinuation = nil
	request.NativeLandingRework = nil
	_, ownsWorkspace := request.Execution.(runpkg.AttemptWorkerExecution)
	request.RetainItemWorkspace = request.RetainItemWorkspace || ownsWorkspace && event.Result.WorkspaceBranch != ""
	if reviewOnly {
		change := event.Result.NativeChange
		request.Mode = runpkg.RunModeImplement
		request.NativeReviewContinuation = &runpkg.NativeReviewContinuation{Source: tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: change.VersionID, HeadSHA: change.HeadSHA}, FinalMessage: event.Result.FinalMessage, ReviewOnly: true}
	} else if repair {
		request.Mode = runpkg.RunModeImplement
		request.NativeLandingRework = &tracker.NativeChangeReference{ChangeID: landing.ChangeID, VersionID: landing.VersionID, HeadSHA: landing.HeadSHA}
		request.ResumeState = store.AgentResumeState{}
		request.RetryMode = runpkg.RetryModeFresh
	}
	request.Attempt = running.Attempt
	request.WorkAttemptID = running.WorkAttemptID
	request.Generation = running.Generation
	request.WorkerHost = running.WorkerHost
	request.DeferExecutionFinish = true
	request.AcquireModelPermit = nil
	if repair {
		request.AcquireModelPermit = o.modelPermitAcquirer(event.IssueID)
	}
	if request.OnUsageUpdate != nil {
		request.OnUsageUpdate = o.usageUpdateHandler(ctx, event.IssueID, nil, running.progress)
	}
	if request.OnActivityUpdate != nil {
		request.OnActivityUpdate = o.activityUpdateHandler(ctx, running.Issue)
	}
	running.Mode = request.Mode
	running.ModelPermitExempt = !reviewOnly
	running.CompletionOwnershipReleased = false
	state.Running[event.IssueID] = running
	o.trackRunningHeartbeat(state, running, state.Claimed[event.IssueID], event.CompletedAt)
	o.publishRuntimeState(state)
	running.done = o.supervisor.Dispatch(ctx, request, o.runResults)
	state.Running[event.IssueID] = running
	return nil
}

const noWorkProductMessage = "provider completed without a new source version"

func nativeMachineRetryLane(states []connector.WorkflowState, current string, preferred ...string) (string, bool) {
	for _, name := range preferred {
		if lane, ok := nativeRetryLane(states, current, name); ok {
			return lane, true
		}
	}
	for _, candidate := range states {
		if lane, ok := nativeRetryLane(states, current, candidate.Name); ok {
			return lane, true
		}
	}
	return "", false
}

func nativeRetryLane(states []connector.WorkflowState, current, preferred string) (string, bool) {
	for _, state := range states {
		if normalizeState(state.Name) != normalizeState(preferred) || normalizeState(state.Name) == normalizeState(blockedStatusState) || state.Terminal || state.OperatorOnly || !state.Dispatchable {
			continue
		}
		if normalizeState(current) == normalizeState(state.Name) {
			return state.Name, true
		}
		return connector.CompletionLane(states, current, state.Name, true)
	}
	return "", false
}

func nativeCompletionReason(comment string, report *workpad.Signal, finalMessage string, validator *gate.ValidatorResult) string {
	if validator != nil {
		var detail strings.Builder
		detail.WriteString(comment)
		if len(validator.NotVerified) > 0 {
			detail.WriteString("\n\nAcceptance criteria not verified: " + strings.Join(validator.NotVerified, "; "))
		}
		for _, finding := range validator.Findings {
			fmt.Fprintf(&detail, "\n\n%s %s: %s", finding.Severity, finding.Path, finding.Body)
		}
		if summary := workpad.FinalSummary(validator.Summary); summary != "" {
			detail.WriteString("\n\nValidator summary:\n" + summary)
		}
		return workpad.FinalSummary(detail.String())
	}
	if report != nil && report.Invalid == nil {
		if reason := workpad.Reason(report); reason != "" {
			comment += "\n\nReason: " + workpad.FinalSummary(reason)
		}
	}
	if summary := workpad.FinalSummary(finalMessage); summary != "" {
		comment += "\n\nAgent summary:\n" + summary
	}
	return comment
}

func (o *Orchestrator) refreshNativeChangeReview(ctx context.Context, issueID string, change *runpkg.NativeChange) (*runpkg.NativeChange, connector.ChangeReview, error) {
	reader, ok := o.connector.(connector.ChangeReviewReader)
	if change.VersionError != "" {
		refused := *change
		refused.Reviewed = false
		return &refused, connector.ChangeReview{}, nil
	}
	if !ok || !change.Changed || change.ChangeID == "" || change.VersionID == "" || change.VersionError != "" {
		return change, connector.ChangeReview{}, nil
	}
	review, err := reader.ReadChangeReview(ctx, issueID, change.ChangeID, change.VersionID, change.HeadSHA)
	if err != nil {
		return change, review, fmt.Errorf("read published Change review evidence: %w", err)
	}
	refreshed := *change
	refreshed.Reviewed = review.Current && review.Reviewed
	if !review.Current {
		refreshed.VersionError = "published Change version no longer matches the current head or policy"
	}
	return &refreshed, review, nil
}

// dispatchableState reports a lane a runner claims work from. A landing lane
// that does not dispatch would hold an accepted change where nothing lands it.
func dispatchableState(states []connector.WorkflowState, name string) bool {
	for _, state := range states {
		if normalizeState(state.Name) == normalizeState(name) {
			return state.Dispatchable
		}
	}
	return false
}

func (o *Orchestrator) warnNativeCompletion(issue connector.Issue, err error) {
	if o.logger == nil {
		return
	}
	o.logger.Warn("native completion not applied",
		"issue_id", issue.ID, "identifier", issue.Identifier, "state", issue.State, "error", err)
}

func nativeChangeMetadata(change *runpkg.NativeChange) map[string]any {
	if change == nil {
		return nil
	}
	if change.Validator != nil && change.Validator.Attribution == "" {
		gate.NormalizeAttribution(change.Validator)
	}
	if change.ImplementationReview != nil && change.ImplementationReview.Attribution == "" {
		gate.NormalizeAttribution(change.ImplementationReview)
	}
	if change.SecurityAudit != nil && change.SecurityAudit.Run.Attribution == "" {
		securityaudit.NormalizeAttribution(&change.SecurityAudit.Run)
	}
	metadata := map[string]any{"native_changed": change.Changed, "native_files": change.Files}
	if change.NoChange != nil {
		metadata["no_change_completion"] = change.NoChange
	}
	if change.ChangeID != "" {
		metadata["native_change_id"] = change.ChangeID
	}
	if change.HeadSHA != "" {
		metadata["native_head_sha"] = change.HeadSHA
	}
	if change.VersionID != "" {
		metadata["native_version_id"] = change.VersionID
	}
	if change.VersionError != "" {
		metadata["native_version_error"] = change.VersionError
	}
	if change.VersionCode != "" {
		metadata["native_version_code"] = change.VersionCode
	}
	if change.Validator != nil {
		metadata["validator_attribution"] = change.Validator.Attribution
	}
	if change.ImplementationReview != nil {
		metadata["implementation_review_attribution"] = change.ImplementationReview.Attribution
	}
	if change.SecurityAudit != nil {
		metadata["security_audit_attribution"] = change.SecurityAudit.Run.Attribution
	}
	return metadata
}

func nativeReusedDispositionComment(change *runpkg.NativeChange) string {
	if change.ReusedDispositionAttemptID == "" {
		return ""
	}
	return fmt.Sprintf("Detent reused the completed disposition from attempt %s to resume review without rerunning implementation.", change.ReusedDispositionAttemptID)
}

func nativeCompletionComment(change *runpkg.NativeChange, from, to string) (comment string) {
	defer func() {
		if reused := nativeReusedDispositionComment(change); reused != "" {
			comment += "\n\n" + reused
		}
	}()
	from, to = displayStateName(from), displayStateName(to)
	if change.Validator != nil && change.Validator.Verdict == gate.ValidatorVerdictRework {
		comment := fmt.Sprintf("The validator requested changes to Change Request %s (head %s). Moved from %s to %s.", change.ChangeID, shortCommit(change.HeadSHA), from, to)
		return nativeCompletionReason(comment, nil, "", change.Validator)
	}
	if change.VersionError != "" {
		return fmt.Sprintf("The run completed, but Change Request %s could not publish its final version for head %s: %s. Moved from %s to %s.",
			change.ChangeID, shortCommit(change.HeadSHA), change.VersionError, from, to)
	}
	if change.Changed {
		comment := fmt.Sprintf("The run succeeded and opened Change Request %s (%d files, head %s). Moved from %s to %s.",
			change.ChangeID, change.Files, shortCommit(change.HeadSHA), from, to)
		switch {
		case change.Reviewed && normalizeState(to) == normalizeState(autoPromoteMergingState):
			comment += " The current version needs no further review, so the runner lands it next."
		case change.Reviewed:
			comment += fmt.Sprintf(" The current version needs no further review, but the workflow has no move from %s to %s, so it waits in %s.", from, displayStateName(autoPromoteMergingState), to)
		}
		return comment
	}
	return fmt.Sprintf("The run succeeded without committing a change against %s, so there is nothing to review. Moved from %s to %s so it is not run again.",
		shortCommit(change.BaseSHA), from, to)
}

func shortCommit(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "its base"
	}
	return sha
}

func nativeSourceReviewWait(event runpkg.Completion) bool {
	if failureUsesIssueRetry(event.Err) {
		return false
	}
	change := event.Result.NativeChange
	if change == nil || !change.Changed || change.ChangeID == "" || change.VersionID == "" || change.HeadSHA == "" || change.Error != "" || change.VersionError != "" || event.Err != nil && change.ImplementationReviewError == "" && !errors.Is(event.Err, runpkg.ErrValidatorInfrastructure) {
		return false
	}
	disposition := runpkg.NativeDispositionFromMessage(event.Result.FinalMessage)
	if disposition == nil || disposition.Status != workpad.StatusComplete || disposition.Blockers || disposition.HumanAction {
		return false
	}
	if change.Validator != nil && change.Validator.Verdict == gate.ValidatorVerdictRework || change.SecurityAudit != nil && change.SecurityAudit.Verdict == gate.ValidatorVerdictRework {
		return false
	}
	if review := change.ImplementationReview; review != nil && review.VersionID == change.VersionID && review.HeadSHA == change.HeadSHA && review.Verdict == gate.ValidatorVerdictRework {
		return false
	}
	return errors.Is(event.Err, runpkg.ErrValidatorInfrastructure) ||
		change.ImplementationReviewError != "" ||
		change.ImplementationReview != nil && change.ImplementationReview.VersionID == change.VersionID && change.ImplementationReview.HeadSHA == change.HeadSHA && change.ImplementationReview.Verdict == gate.ValidatorVerdictWait ||
		change.Validator != nil && change.Validator.VersionID == change.VersionID && change.Validator.HeadSHA == change.HeadSHA && change.Validator.Verdict == gate.ValidatorVerdictWait
}

func nativeDependencyWaitOwned(issue connector.Issue, evidence recordedBlockerEvaluation, resolved map[string]connector.Issue) bool {
	if issue.DependencySource != connector.BlockedRefSourceNative || !evidence.Found || !evidence.Holds || evidence.Unverifiable || evidence.HumanOwned {
		return false
	}
	native := make(map[string]struct{}, len(issue.BlockedBy))
	for _, ref := range issue.BlockedBy {
		if ref.Source == connector.BlockedRefSourceNative && ref.ID != "" {
			native[ref.ID] = struct{}{}
		}
	}
	holding := false
	for _, item := range evidence.Evidence {
		if item.Status != blockerEvidenceStatusHolds {
			continue
		}
		holding = true
		if item.Type != workpad.PredicateIssueState || item.Owner != workpad.BlockerOwnerOrchestrator || item.Unverifiable {
			return false
		}
		referenced, ok := resolved[normalizedIssueIdentifier(item.Reference)]
		if !ok || referenced.ID == "" {
			return false
		}
		if _, ok := native[referenced.ID]; !ok {
			return false
		}
	}
	return holding
}

func nativeDependencyWaitLane(states []connector.WorkflowState, issue connector.Issue, rework string) (string, bool) {
	if mergeWorkerIssue(issue) {
		if target, ok := nativeRetryLane(states, issue.State, issue.State); ok {
			return target, true
		}
	}
	if target, ok := nativeRetryLane(states, issue.State, rework); ok {
		return target, true
	}
	return nativeRetryLane(states, issue.State, "Todo")
}
