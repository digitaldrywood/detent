package orchestrator

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/provenance"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/workpad"
)

const (
	blockedRecoveryOwnerOrchestrator               = "orchestrator"
	blockedRecoveryOwnerHuman                      = "human"
	blockedRecoveryOwnerOperator                   = "operator"
	blockedRecoveryPredicateManaged                = "managed"
	blockedReadyPullRequestLookupNoneReason        = "ready_pr_lookup_none"
	blockedReadyPullRequestLookupUnavailableReason = "ready_pr_lookup_unavailable"
)

const reworkBreakerStageUpdateSkew = time.Second

const (
	blockedRecoveryReasonMergeConflict        = "merge_conflict"
	blockedRecoveryReasonStaleBase            = "stale_base"
	blockedRecoveryReasonMissingCurrentHeadCI = "missing_current_head_ci"
)

type BlockedRecoveryConfig struct {
	Enabled      bool
	SourceStates []string
	TargetState  string
	ReasonCodes  []string
}

type BlockedRecoveryAction string

const (
	BlockedRecoveryActionNone   BlockedRecoveryAction = ""
	BlockedRecoveryActionRework BlockedRecoveryAction = "rework"
)

type BlockedRecoveryReason string

const (
	BlockedRecoveryReasonNotBlocked           BlockedRecoveryReason = "not_blocked"
	BlockedRecoveryReasonHumanBlocker         BlockedRecoveryReason = "human_blocker"
	BlockedRecoveryReasonDependencyBlocker    BlockedRecoveryReason = "dependency_blocker"
	BlockedRecoveryReasonMissingPullRequest   BlockedRecoveryReason = "missing_pull_request"
	BlockedRecoveryReasonPullRequestNotOpen   BlockedRecoveryReason = "pull_request_not_open"
	BlockedRecoveryReasonNoRecoverableSignal  BlockedRecoveryReason = "no_recoverable_signal"
	BlockedRecoveryReasonMergeConflicts       BlockedRecoveryReason = "merge_conflicts"
	BlockedRecoveryReasonStaleBase            BlockedRecoveryReason = "stale_base"
	BlockedRecoveryReasonMissingCurrentHeadCI BlockedRecoveryReason = "missing_current_head_ci"
)

type BlockedRecoveryDecision struct {
	Action      BlockedRecoveryAction
	Reason      BlockedRecoveryReason
	TargetState string
	Detail      string
}

func EvaluateBlockedRecovery(issue connector.Issue) BlockedRecoveryDecision {
	return evaluateBlockedRecovery(issue, normalizeBlockedRecoveryConfig(BlockedRecoveryConfig{
		Enabled:      true,
		SourceStates: []string{blockedStatusState},
		TargetState:  autoPromoteReworkState,
	}), []string{"Done", "Cancelled", "Canceled", "Closed"})
}

func EvaluateBlockedRecoveryWithConfig(issue connector.Issue, cfg BlockedRecoveryConfig) BlockedRecoveryDecision {
	decision, _, ok := evaluateStructuredBlockedRecovery(issue, cfg)
	if !ok {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonNoRecoverableSignal, "")
	}
	return decision
}

func evaluateBlockedRecovery(issue connector.Issue, cfg BlockedRecoveryConfig, terminalStates []string) BlockedRecoveryDecision {
	issue = issueWithoutSelfDependencies(issue)
	cfg = normalizeBlockedRecoveryConfig(cfg)
	if !stateIn(issue.State, cfg.SourceStates) {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonNotBlocked, "")
	}
	if blockedRecoveryHumanOnly(issue) {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonHumanBlocker, "blocked reason requires a human")
	}
	if blockedRefsUnresolved(issue.BlockedBy, terminalStates) {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonDependencyBlocker, "dependency blockers must clear first")
	}
	if issue.PullRequest == nil {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonMissingPullRequest, "")
	}
	pr := issue.PullRequest
	if normalizePullRequestState(pr.State) != "open" {
		return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonPullRequestNotOpen, "")
	}

	if connector.PullRequestConflicts(pr.MergeableState) {
		return blockedRecoveryDecisionWithTarget(BlockedRecoveryActionRework, BlockedRecoveryReasonMergeConflicts, cfg.TargetState, "linked PR has merge conflicts")
	}
	switch strings.ToLower(strings.TrimSpace(pr.MergeableState)) {
	case "behind":
		return blockedRecoveryDecisionWithTarget(BlockedRecoveryActionRework, BlockedRecoveryReasonStaleBase, cfg.TargetState, "linked PR branch is behind the base branch")
	}

	if blockedRecoveryNoCurrentHeadCI(pr) {
		return blockedRecoveryDecisionWithTarget(BlockedRecoveryActionRework, BlockedRecoveryReasonMissingCurrentHeadCI, cfg.TargetState, "latest PR head has no CI signal")
	}
	return blockedRecoveryDecision(BlockedRecoveryActionNone, BlockedRecoveryReasonNoRecoverableSignal, "")
}

func blockedRecoveryDecision(action BlockedRecoveryAction, reason BlockedRecoveryReason, detail string) BlockedRecoveryDecision {
	return blockedRecoveryDecisionWithTarget(action, reason, autoPromoteReworkState, detail)
}

func blockedRecoveryDecisionWithTarget(
	action BlockedRecoveryAction,
	reason BlockedRecoveryReason,
	targetState string,
	detail string,
) BlockedRecoveryDecision {
	decision := BlockedRecoveryDecision{
		Action: action,
		Reason: reason,
		Detail: strings.TrimSpace(detail),
	}
	if action == BlockedRecoveryActionRework {
		decision.TargetState = strings.TrimSpace(defaultString(targetState, autoPromoteReworkState))
	}
	return decision
}

func normalizeBlockedRecoveryConfig(cfg BlockedRecoveryConfig) BlockedRecoveryConfig {
	cfg.SourceStates = normalizedStates(defaultStringSlice(cfg.SourceStates, []string{blockedStatusState}))
	cfg.TargetState = strings.TrimSpace(defaultString(cfg.TargetState, autoPromoteReworkState))
	cfg.ReasonCodes = normalizeBlockedRecoveryReasonCodes(defaultStringSlice(cfg.ReasonCodes, []string{
		blockedRecoveryReasonMergeConflict,
		blockedRecoveryReasonStaleBase,
		blockedRecoveryReasonMissingCurrentHeadCI,
	}))
	return cfg
}

func normalizeBlockedRecoveryReasonCodes(reasonCodes []string) []string {
	normalized := make([]string, 0, len(reasonCodes))
	seen := map[string]struct{}{}
	for _, reasonCode := range reasonCodes {
		reasonCode = normalizeBlockedRecoveryReasonCode(reasonCode)
		if reasonCode == "" {
			continue
		}
		if _, ok := seen[reasonCode]; ok {
			continue
		}
		seen[reasonCode] = struct{}{}
		normalized = append(normalized, reasonCode)
	}
	return normalized
}

func normalizeBlockedRecoveryReasonCode(reasonCode string) string {
	reasonCode = strings.ToLower(strings.TrimSpace(reasonCode))
	reasonCode = strings.ReplaceAll(reasonCode, "-", "_")
	reasonCode = strings.ReplaceAll(reasonCode, " ", "_")
	if reasonCode == "merge_conflicts" {
		return blockedRecoveryReasonMergeConflict
	}
	return reasonCode
}

func (o *Orchestrator) recoverBlockedIssues(
	ctx context.Context,
	state *State,
	issues []connector.Issue,
	now time.Time,
) map[string]struct{} {
	transitioned := map[string]struct{}{}
	for _, issue := range issues {
		if issue.ID != "" && o.recoverBlockedIssue(ctx, state, issue, now) {
			transitioned[issue.ID] = struct{}{}
		}
	}
	return transitioned
}

func (o *Orchestrator) recoverBlockedIssue(
	ctx context.Context,
	state *State,
	issue connector.Issue,
	now time.Time,
) bool {
	if normalizeState(issue.State) != normalizeState(blockedStatusState) && (issue.IssueContract == nil || issue.IssueContract.ReturnState == "" || normalizeState(issue.State) != normalizeState(o.cfg.StopRunTargetState)) {
		return false
	}
	issue = issue.WithNativeWorkpadAuthority()
	if o.currentBlockedOperatorStop(ctx, state, issue) || explicitHumanAction(issue) != "" {
		return false
	}
	if o.currentBlockedHumanIntent(ctx, state, issue) {
		parkedAt, found := o.currentBlockedRecoveryParkedAt(ctx, state, issue)
		if !found {
			return false
		}
		evidence := clearedHumanActionEvidence(issue, parkedAt, now)
		if evidence == nil {
			return false
		}
		return o.applyRecordedBlockerRecovery(ctx, state, issue, nil, []telemetry.BlockerEvidence{*evidence}, now)
	}
	signal, _ := rawIssueWorkpadSignal(issue)
	if signal != nil && signal.Invalid == nil {
		dependencies := workpad.CloneSignal(signal)
		dependencies.Blockers = nil
		for _, blocker := range signal.Blockers {
			if blocker.Owner == workpad.BlockerOwnerOrchestrator && blocker.Predicate != nil && blocker.Predicate.Type == workpad.PredicateIssueState {
				dependencies.Blockers = append(dependencies.Blockers, blocker)
			}
		}
		recorded := o.evaluateRecordedBlockerSignal(ctx, state, issue, dependencies, nil, now)
		if recorded.Found {
			setBlockedEvidence(state, issue.ID, recorded.Evidence)
			if recorded.Holds {
				return false
			}
			if !recorded.Unverifiable {
				withDependencies, _, _ := o.issueWithCurrentWorkpadDependencyRefs(ctx, o.issueWithDependencyRefs(issue))
				blockers := o.resolveDependencyBlockers(ctx, withDependencies)
				return o.applyRecordedBlockerRecovery(ctx, state, withDependencies, blockers, recorded.Evidence, now)
			}
		}
	}
	if hasRecordedDependencyBlocker(issue) && blockedRefsExplicitlyUnresolved(issue.BlockedBy, o.cfg.TerminalStates) {
		return false
	}
	if o.nativeWorkflow() {
		return false
	}
	if err := o.retryMachineFailure(ctx, state, issue, nextAttempt(state.Retry[issue.ID].Attempt), now, issue.BlockerReason, ""); err != nil {
		if o.logger != nil {
			o.logger.Warn("blocked recovery retry failed", "issue_id", issue.ID, "error", err)
		}
		return false
	}
	return true
}

func (o *Orchestrator) newBlockedRecoveryMetadata(
	ctx context.Context,
	issue connector.Issue,
	runMode string,
	cause string,
	targetState string,
	fallback DiffStats,
) workflowLaneMetadata {
	resumable := dependencyAutoUnblockStartedSignal(issue)
	if !resumable {
		var present bool
		if o.recoveryInspector != nil {
			inspectionIssue := cloneIssue(issue)
			if strings.TrimSpace(targetState) != "" {
				inspectionIssue.State = targetState
			}
			present, resumable = o.recoveryInspector.BlockedRecoveryWorkspace(ctx, runpkg.RunRequest{
				Issue: inspectionIssue,
			})
		}
		if !present {
			resumable = fallback.UnpushedCommits > 0 || fallback.FilesChanged > 0
		}
	}
	if resumable {
		targetState = autoPromoteReworkState
	}
	return workflowLaneMetadata{
		BlockedRecovery: &workflowLaneBlockedRecoveryMetadata{
			Owner:           blockedRecoveryOwnerOrchestrator,
			SourceRevision:  holdSourceRevision(issue),
			ExpiresAt:       time.Now().UTC().Add(o.cfg.MaxRetryBackoff),
			Cause:           strings.TrimSpace(cause),
			Predicate:       blockedRecoveryPredicateManaged,
			TargetState:     firstNonBlank(targetState, "Todo"),
			RunMode:         strings.TrimSpace(runMode),
			IntentResumable: resumable,
		},
	}
}

func (o *Orchestrator) blockedCauseHoldReason(
	issue connector.Issue,
	state *State,
	workpadBlockers []dependencyBlocker,
	dependencyCfg DependencyAutoUnblockConfig,
	workpadCurrent bool,
) string {
	if reason := BlockedRecoveryHumanHoldReason(issue, o.cfg.AutoPromote.OptoutLabel); reason != "" {
		return reason
	}
	if workpadCurrent && workpadHasRecordedNonDependencyBlocker(issue.WorkpadSignal) {
		return "recorded_blocker"
	}
	if len(workpadBlockers) > 0 && !dependencyBlockersReady(workpadBlockers, dependencyCfg, o.cfg.TerminalStates) {
		return "workpad_blocker"
	}
	if state != nil {
		if blocked, ok := state.Blocked[strings.TrimSpace(issue.ID)]; ok && blocked.Source == BlockedSourceOperatorStop {
			return "operator_stop"
		}
	}
	return ""
}

func workpadHasRecordedNonDependencyBlocker(signal *workpad.Signal) bool {
	if signal == nil || signal.Invalid != nil || strings.TrimSpace(signal.Status) != workpad.StatusBlocked {
		return false
	}
	for _, blocker := range signal.Blockers {
		if blocker.Unverifiable || blocker.Predicate != nil && blocker.Predicate.Type != workpad.PredicateIssueState {
			return true
		}
	}
	return false
}

func BlockedRecoveryHumanHoldReason(issue connector.Issue, optoutLabel string) string {
	if issue.WorkpadSignal != nil {
		if strings.TrimSpace(issue.WorkpadSignal.HumanAction) != "" || issue.WorkpadSignal.ReasonCode == "permission_wait" {
			return "human_action"
		}
	}
	configuredOptout := normalizeLabel(optoutLabel)
	for _, label := range issue.Labels {
		normalized := normalizeLabel(label)
		if normalized == "requires-human-review" || configuredOptout != "" && normalized == configuredOptout {
			return "human_action"
		}
	}
	if issue.WorkpadSignal != nil && issue.WorkpadSignal.Invalid != nil {
		return "invalid_workpad_signal"
	}
	return ""
}

func (o *Orchestrator) currentBlockedOperatorStop(ctx context.Context, state *State, issue connector.Issue) bool {
	if state != nil {
		if intent, ok := state.Blocked[issue.ID]; ok && intent.Source == BlockedSourceOperatorStop {
			return true
		}
	}
	entry, ok := o.latestWorkflowLaneEntry(ctx, issue)
	return ok &&
		normalizeState(entry.Event.PhaseName) == normalizeState(blockedStatusState) &&
		workflowLaneEntryMatchesCurrent(issue, entry.Event) &&
		(strings.EqualFold(strings.TrimSpace(entry.Event.Reason), string(store.WorkAttemptTerminalOperatorStopped)) || strings.TrimSpace(entry.Event.Reason) == "operator_move" && entry.Metadata.Provenance.Basis == provenance.BasisAuthenticatedHuman)
}

func (o *Orchestrator) currentBlockedRecoveryPark(
	ctx context.Context,
	state *State,
	issue connector.Issue,
) (workflowLaneBlockedRecoveryMetadata, bool) {
	issueID := strings.TrimSpace(issue.ID)
	if state != nil && issueID != "" {
		if blocked, ok := state.Blocked[issueID]; ok &&
			blocked.Recovery != nil &&
			blockedEntryMatchesCurrent(issue, blocked.BlockedAt) && blocked.Recovery.validate(issue, time.Now()) == nil {
			return *blocked.Recovery, true
		}
	}
	entry, ok := o.latestWorkflowLaneEntry(ctx, issue)
	if !ok ||
		normalizeState(entry.Event.PhaseName) != normalizeState(blockedStatusState) ||
		!workflowLaneEntryMatchesCurrent(issue, entry.Event) {
		return workflowLaneBlockedRecoveryMetadata{}, false
	}
	if entry.Metadata.BlockedRecovery != nil && entry.Metadata.BlockedRecovery.validate(issue, time.Now()) == nil {
		return *entry.Metadata.BlockedRecovery, true
	}
	return workflowLaneBlockedRecoveryMetadata{}, false
}

func (o *Orchestrator) currentBlockedHumanIntent(ctx context.Context, state *State, issue connector.Issue) bool {
	if explicitHumanAction(issue) != "" {
		return true
	}
	if state != nil {
		if blocked, ok := state.Blocked[issue.ID]; ok && blockedEntryMatchesCurrent(issue, blocked.BlockedAt) && explicitHumanAction(blocked.Issue) != "" {
			return true
		}
	}
	entry, ok := o.latestWorkflowLaneEntry(ctx, issue)
	if !ok || normalizeState(entry.Event.PhaseName) != normalizeState(blockedStatusState) || !workflowLaneEntryMatchesCurrent(issue, entry.Event) {
		return false
	}
	if strings.TrimSpace(entry.Metadata.HumanAction) != "" {
		return true
	}
	signal, parsed := workpad.SignalFromComment(entry.Metadata.ReasonDetail, "", "")
	if parsed && signal != nil && signal.Invalid == nil && strings.TrimSpace(signal.HumanAction) != "" {
		return true
	}
	return false
}

func (o *Orchestrator) currentBlockedRecoveryParkedAt(
	ctx context.Context,
	state *State,
	issue connector.Issue,
) (time.Time, bool) {
	issueID := strings.TrimSpace(issue.ID)
	if state != nil && issueID != "" {
		if blocked, ok := state.Blocked[issueID]; ok &&
			blocked.Recovery != nil &&
			blockedEntryMatchesCurrent(issue, blocked.BlockedAt) &&
			!blocked.BlockedAt.IsZero() {
			return blocked.BlockedAt.UTC(), true
		}
	}
	entry, ok := o.latestWorkflowLaneEntry(ctx, issue)
	parkedAt := workflowLaneTransitionAt(entry.Event)
	target := blockedStatusState
	if issue.IssueContract != nil && issue.IssueContract.ReturnState != "" {
		target = firstNonBlank(o.cfg.StopRunTargetState, blockedStatusState)
	}
	if ok &&
		normalizeState(entry.Event.PhaseName) == normalizeState(target) &&
		workflowLaneEntryMatchesCurrent(issue, entry.Event) &&
		!parkedAt.IsZero() {
		return parkedAt, true
	}
	if issue.StageUpdatedAt != nil && !issue.StageUpdatedAt.IsZero() {
		return issue.StageUpdatedAt.UTC(), true
	}
	return time.Time{}, false
}

func BlockedRecoveryOperatorRemedy(issue connector.Issue, reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "invalid_workpad_signal":
		if issue.PullRequest == nil && issue.PRNumber == nil {
			return "Move the issue to Todo or another fresh-work lane; no pull request exists to resume."
		}
		return "Correct the latest Codex Workpad detent-status block, or move the issue to a fresh-work lane."
	case "human_action":
		if issue.WorkpadSignal != nil && strings.TrimSpace(issue.WorkpadSignal.HumanAction) != "" {
			return strings.TrimSpace(issue.WorkpadSignal.HumanAction)
		}
		return "Complete the requested human action, then update the Workpad."
	case "unverifiable_blocker":
		return "Replace the free-text blocker with a typed predicate, or resolve it and update the Workpad."
	case "recorded_blocker_holds":
		return "Detent will re-check the recorded blocker predicate on the next tick."
	case "recorded_blocker":
		return "Detent is retaining the issue while its recorded blocker predicate is active."
	case "workpad_blocker":
		return "Resolve or remove the current Workpad blocker references."
	case "operator_stop":
		return "Review the operator stop and route the issue to its intended lane."
	case "cause_unchanged":
		return "Change the blocking cause, or move the issue to a lane that starts fresh work."
	case "transition_failed":
		return "Retry the lane transition after restoring tracker write access."
	case githubRESTBudgetWaitingReason, githubRESTBudgetObservationPendingReason:
		return "Detent will return the issue to its prior lane after the matching GitHub REST budget rises above the worker reserve."
	case blockedReadyPullRequestLookupNoneReason:
		return "No PR found for the current workspace branch and head."
	case blockedReadyPullRequestLookupUnavailableReason:
		return "Retry exact-head pull request lookup after connector access recovers."
	case "no_recovery_predicate":
		return "Add a durable recovery predicate or move the issue to a lane that starts fresh work."
	default:
		return "Review the blocked recovery reason and move the issue to an appropriate lane."
	}
}

func explicitHumanAction(issue connector.Issue) string {
	if issue.IssueContract != nil && strings.TrimSpace(issue.IssueContract.HumanAction) != "" {
		return issue.IssueContract.HumanAction
	}
	signal, _ := rawIssueWorkpadSignal(issue)
	if current := issue.WorkpadSignal; current != nil && current.RecordedAt != nil && (signal == nil || signal.RecordedAt == nil || signal.RecordedAt.Before(*current.RecordedAt)) {
		signal = current
	}
	if signal != nil && signal.Invalid == nil && signal.Source == workpad.SourceStructured && strings.TrimSpace(signal.HumanAction) != "" {
		return strings.TrimSpace(signal.HumanAction)
	}
	index := currentWorkpadCommentIndex(issue.Comments)
	if index >= 0 && (signal == nil || signal.Invalid != nil || signal.Source != workpad.SourceStructured || signal.Status != workpad.StatusInProgress || !issue.Comments[index].AuthorAuthorized) {
		for _, comment := range issue.Comments {
			prior, ok := workpad.SignalFromComment(comment.Body, comment.URL, dependencyIssueRepo(issue.Identifier))
			if ok && prior != nil && prior.Invalid == nil && prior.Source == workpad.SourceStructured && strings.TrimSpace(prior.HumanAction) != "" {
				return strings.TrimSpace(prior.HumanAction)
			}
		}
	}
	return ""
}

func (o *Orchestrator) blockHumanOwnedWorkerFailure(
	ctx context.Context,
	state *State,
	event runpkg.Completion,
	running Running,
	cause string,
	detail string,
	humanAction string,
	eventName string,
	eventAttrs ...any,
) bool {
	if state == nil || event.Err == nil || strings.TrimSpace(cause) == "" {
		return false
	}
	if cause != permissionWaitReason && cause != "human_action" && explicitHumanAction(running.Issue) == "" {
		return o.retryMachineCompletion(ctx, state, event, running, nextAttempt(running.Attempt), detail)
	}
	issue := cloneIssue(running.Issue)
	metadata := o.newBlockedRecoveryMetadata(
		ctx,
		issue,
		running.Mode,
		cause,
		autoPromoteReworkState,
		running.DiffStats,
	)
	metadata.BlockedRecovery.Owner = blockedRecoveryOwnerHuman
	metadata.BlockedRecovery.HoldReason = cause
	metadata.BlockedRecovery.OperatorRemedy = humanAction
	if issue.NativeLandingHeadSHA != "" {
		metadata.BlockedRecovery.TargetState = autoPromoteMergingState
	}
	metadata.ReasonDetail = workpad.BlockedDetail("", humanAction)
	metadata.BlockedRecovery.WorkAttemptID = running.WorkAttemptID
	metadata.BlockedRecovery.AttemptNumber = running.Attempt
	metadata.BlockedRecovery.AttemptError = detail
	if err := o.updateIssueStateByIDWithMetadata(ctx, state, issue.ID, issue, blockedStatusState, event.CompletedAt, cause, metadata); err != nil {
		if o.logger != nil {
			o.logger.Warn(eventName+" state transition failed", "issue_id", issue.ID, "identifier", issue.Identifier, "error", err)
		}
		return false
	}
	issue.State = blockedStatusState
	issue.BlockerReason = cause
	blockedAt := event.CompletedAt.UTC()
	issue.StageUpdatedAt = &blockedAt
	issue.WorkpadSignal = &workpad.Signal{Source: workpad.SourceStructured, Status: workpad.StatusBlocked, HumanAction: humanAction, RecordedAt: &blockedAt}
	if o.connector != nil {
		comment := "Detent parked this issue after a non-retryable worker safety failure.\n\n" +
			"- cause: `" + cause + "`\n" +
			"- detail: " + detail + "\n" +
			"- human_action: " + humanAction + "\n\n" + metadata.ReasonDetail
		if err := o.connector.CreateComment(ctx, issue.ID, comment); err != nil && o.logger != nil {
			o.logger.Warn(eventName+" comment failed", "issue_id", issue.ID, "identifier", issue.Identifier, "error", err)
		}
	}
	if err := o.releaseClaimWithRetry(ctx, state, issue, issue.ID, "orchestrator_release"); err != nil && o.logger != nil {
		o.logger.Warn(eventName+" claim release failed", "issue_id", issue.ID, "identifier", issue.Identifier, "error", err)
	}
	delete(state.Retry, issue.ID)
	delete(state.BudgetRefusals, issue.ID)
	delete(state.PriorAttempts, issue.ID)

	if state.Blocked == nil {
		state.Blocked = map[string]Blocked{}
	}
	state.Blocked[issue.ID] = Blocked{
		Issue:               issue,
		Reason:              cause,
		AttemptError:        detail,
		WorkAttemptID:       running.WorkAttemptID,
		RecoveryReason:      humanAction,
		RecoveryTarget:      metadata.BlockedRecovery.TargetState,
		RecoveryRemedy:      humanAction,
		NeedsHumanAttention: true,
		BlockedAt:           event.CompletedAt,
		Source:              BlockedSourceProjectStatus,
		Recovery:            metadata.BlockedRecovery,
	}
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      event.CompletedAt,
		Event:   eventName,
		Message: "parked " + issueLabel(issue) + ": " + detail,
	})
	attrs := []any{
		"cause", cause,
		"human_action", humanAction,
		"error", event.Err,
	}
	attrs = append(attrs, eventAttrs...)
	telemetry.LogLifecycleMessage(o.logger, slog.LevelError, telemetry.LifecycleSafetyControl, eventName, detail, o.runningLifecycleCorrelation(issue, running), attrs...)
	return true
}

func blockedRecoveryReasonAllowed(cfg BlockedRecoveryConfig, reasonCode string) bool {
	reasonCode = normalizeBlockedRecoveryReasonCode(reasonCode)
	for _, allowed := range cfg.ReasonCodes {
		if normalizeBlockedRecoveryReasonCode(allowed) == reasonCode {
			return true
		}
	}
	return false
}

func blockedRecoveryConditionMatches(reasonCode string, reason BlockedRecoveryReason) bool {
	switch normalizeBlockedRecoveryReasonCode(reasonCode) {
	case blockedRecoveryReasonMergeConflict:
		return reason == BlockedRecoveryReasonMergeConflicts
	case blockedRecoveryReasonStaleBase:
		return reason == BlockedRecoveryReasonStaleBase
	case blockedRecoveryReasonMissingCurrentHeadCI:
		return reason == BlockedRecoveryReasonMissingCurrentHeadCI
	default:
		return false
	}
}

func evaluateStructuredBlockedRecovery(
	issue connector.Issue,
	cfg BlockedRecoveryConfig,
) (BlockedRecoveryDecision, string, bool) {
	cfg = normalizeBlockedRecoveryConfig(cfg)
	signal := issue.WorkpadSignal
	if signal == nil ||
		signal.Invalid != nil ||
		signal.Source != workpad.SourceStructured ||
		strings.TrimSpace(signal.Status) != workpad.StatusBlocked {
		return BlockedRecoveryDecision{}, "", false
	}
	reasonCode := normalizeBlockedRecoveryReasonCode(signal.ReasonCode)
	if !blockedRecoveryReasonAllowed(cfg, reasonCode) {
		return BlockedRecoveryDecision{}, "", false
	}
	decision := evaluateBlockedRecovery(issue, cfg, []string{"Done", "Cancelled", "Canceled", "Closed"})
	if decision.Action != BlockedRecoveryActionRework ||
		!blockedRecoveryConditionMatches(reasonCode, decision.Reason) {
		return BlockedRecoveryDecision{}, "", false
	}
	return decision, reasonCode, true
}

func blockedRefsUnresolved(refs []connector.BlockedRef, terminalStates []string) bool {
	for _, ref := range refs {
		switch strings.ToLower(strings.TrimSpace(ref.TrackerState)) {
		case connector.BlockedRefTrackerStateClosed:
			continue
		case connector.BlockedRefTrackerStateOpen:
			return true
		}
		if !stateIn(ref.State, terminalStates) {
			return true
		}
	}
	return false
}

func hasRecordedDependencyBlocker(issue connector.Issue) bool {
	signal, _ := rawIssueWorkpadSignal(issue)
	if signal == nil || signal.Invalid != nil {
		return false
	}
	for _, blocker := range signal.Blockers {
		if blocker.Owner == workpad.BlockerOwnerOrchestrator && blocker.Predicate != nil && blocker.Predicate.Type == workpad.PredicateIssueState {
			return true
		}
	}
	return false
}

func blockedRefsExplicitlyUnresolved(refs []connector.BlockedRef, terminalStates []string) bool {
	for _, ref := range refs {
		switch strings.ToLower(strings.TrimSpace(ref.TrackerState)) {
		case connector.BlockedRefTrackerStateClosed:
			continue
		case connector.BlockedRefTrackerStateOpen:
			return true
		}
		if strings.TrimSpace(ref.State) != "" && !stateIn(ref.State, terminalStates) {
			return true
		}
	}
	return false
}

func blockedRecoveryHumanOnly(issue connector.Issue) bool {
	return BlockedRecoveryHumanHoldReason(issue, "") == "human_action" || issue.WorkpadSignal != nil && issue.WorkpadSignal.ReasonCode == "permission_wait"
}

func blockedRecoveryNoCurrentHeadCI(pr *connector.PullRequest) bool {
	if pr == nil || strings.TrimSpace(pr.HeadSHA) == "" || strings.TrimSpace(pr.CIStatus) != "" {
		return false
	}
	return pr.CheckRunCount == 0 && pr.StatusContextCount == 0
}
