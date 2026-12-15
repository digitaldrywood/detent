package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator/runtimehealth"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type workspaceCleanupDiagnostic interface {
	WorkspacePath() string
	Remediation() string
}

const workspaceCleanupCandidateLimit = 100

func (o *Orchestrator) reapWorkspacesIfDue(ctx context.Context, state *State, now time.Time) {
	if o.reaper == nil || o.workspaceCleanupPassExhausted(ctx) {
		return
	}
	due := state.LastWorkspaceCleanupAt.IsZero() || !now.Before(state.LastWorkspaceCleanupAt.Add(o.cfg.WorkspaceCleanupSweepInterval))
	if inventory, ok := o.reaper.(interface {
		WorkspaceCleanupIssues(context.Context, string, int) ([]connector.Issue, string, error)
	}); ok {
		issues, cursor, err := inventory.WorkspaceCleanupIssues(ctx, state.workspaceCleanupInventoryCursor, workspaceCleanupCandidateLimit)
		if !errors.Is(err, errors.ErrUnsupported) {
			o.workspaceCleanupLocal = true
			if err != nil {
				o.logger.Warn("read workspace cleanup inventory failed", "error", err)
				return
			}
			ids := make([]string, 0, len(issues))
			seen := make(map[string]bool)
			for _, issue := range issues {
				ref := issue.ID
				if ref == "" {
					ref = issue.Identifier
				}
				if ref != "" && !seen[ref] {
					ids = append(ids, ref)
					seen[ref] = true
					delete(state.ReapedWorkspaces, issue.ID)
				}
			}
			if len(ids) > 0 {
				if ok, _ := o.reapWorkspaceIssueIDs(ctx, state, ids, now); !ok {
					return
				}
			}
			state.workspaceCleanupInventoryCursor = cursor
			return
		}
	}

	if ids := workspaceCleanupIssueIDs(state); len(ids) > 0 {
		ok, cleaned := o.reapWorkspaceIssueIDs(ctx, state, ids, now)
		if (ok && cleaned && !due) || o.workspaceCleanupPassExhausted(ctx) {
			return
		}
	}

	if due || o.workspaceCleanupPassExhausted(ctx) {
		return
	}

	terminalStates := cleanupTerminalFetchStates(o.cfg)
	if len(terminalStates) == 0 {
		return
	}
	o.reapWorkspaceStates(ctx, state, terminalStates, now)
}

func (o *Orchestrator) reapDueWorkspacesAfterRefresh(ctx context.Context, state *State, now time.Time) {
	if o.reaper == nil || o.workspaceCleanupPassExhausted(ctx) {
		return
	}
	if !state.LastWorkspaceCleanupAt.IsZero() && now.Before(state.LastWorkspaceCleanupAt.Add(o.cfg.WorkspaceCleanupSweepInterval)) {
		if o.workspaceCleanupLocal {
			o.reconcileResidualWorkspaces(ctx, state, now)
		}
		return
	}
	o.sweepRetention(ctx, state, now)
	if o.workspaceCleanupPassExhausted(ctx) {
		return
	}
	states := cleanupFetchStates(o.cfg)
	swept := o.workspaceCleanupLocal || len(states) == 0 || o.reapWorkspaceStates(ctx, state, states, now)
	if o.workspaceCleanupPassExhausted(ctx) {
		return
	}
	reconciled := o.reconcileResidualWorkspaces(ctx, state, now)
	if swept && reconciled {
		state.LastWorkspaceCleanupAt = now
	}
}

func (o *Orchestrator) reconcileResidualWorkspaces(ctx context.Context, state *State, now time.Time) bool {
	if o.workspaceCleanupPassExhausted(ctx) {
		return false
	}
	timing := runtimehealth.NewRefreshTiming(o.logger, o.cfg.Project.ID, false)
	timing.SetPhase("workspace_cleanup")
	timing.Step("residual_workspaces")
	defer func() { timing.FinishStep(time.Now()) }()
	reconciler, ok := o.reaper.(WorkspaceReconciler)
	if !ok {
		return true
	}
	stageCtx, cancelStage := o.workspaceCleanupStageContext(ctx)
	defer cancelStage()
	result, err := reconciler.ReconcileWorkspaces(stageCtx, activeWorkspaceIssues(state, o.cfg.TerminalStates))
	if o.workspaceCleanupParentCancelled() && errors.Is(err, context.Canceled) {
		return false
	}
	if state.CleanupFailures == nil {
		state.CleanupFailures = map[string]string{}
	}
	for _, path := range result.CompletedPaths {
		delete(state.CleanupFailures, strings.TrimSpace(path))
	}
	for _, failure := range result.Failures {
		if path := strings.TrimSpace(failure.Path); path != "" {
			state.CleanupFailures[path] = strings.TrimSpace(failure.Error)
		}
	}
	if len(result.Failures) > 0 {
		state.CleanupFailureAt = cleanupEventAt(now)
	}
	if err != nil {
		o.logger.Warn(
			"workspace residual reconciliation failed",
			slog.Int("affected_path_count", len(state.CleanupFailures)),
			slog.Int("removed", result.Removed),
			slog.Int("active_skipped", result.ActiveSkipped),
			slog.Int("preserved_skipped", result.PreservedSkipped),
			slog.Int("registered_skipped", result.RegisteredSkipped),
			slog.Int("unowned_skipped", result.UnownedSkipped),
			slog.Any("error", err),
		)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_residual_cleanup_failed",
			Message: fmt.Sprintf("workspace residual cleanup failed affected_paths=%d: %v", len(state.CleanupFailures), err),
		})
		return false
	}
	if result.Removed > 0 {
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_residual_cleanup_succeeded",
			Message: fmt.Sprintf("workspace residual cleanup succeeded removed=%d active_skipped=%d", result.Removed, result.ActiveSkipped),
		})
	}
	return true
}

func activeWorkspaceIssues(state *State, terminalStates []string) []connector.Issue {
	if state == nil {
		return nil
	}
	seen := map[string]struct{}{}
	active := []connector.Issue{}
	appendIssue := func(issue connector.Issue, running bool) {
		if strings.TrimSpace(issue.Identifier) == "" || (!running && workspaceIssueTerminal(issue, terminalStates)) {
			return
		}
		key := strings.TrimSpace(issue.ID)
		if key == "" {
			key = strings.TrimSpace(issue.Identifier)
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		if running {
			issue = cloneIssue(issue)
			if issue.Metadata == nil {
				issue.Metadata = make(map[string]string)
			}
			issue.Metadata["workspace_cleanup_running"] = "true"
		}
		active = append(active, issue)
	}
	for _, running := range state.Running {
		appendIssue(running.Issue, true)
	}
	for _, issue := range state.BoardIssues {
		appendIssue(issue, false)
	}
	for _, issue := range state.Pipeline {
		appendIssue(issue, false)
	}
	for _, retry := range state.Retry {
		appendIssue(retry.Issue, false)
	}
	for _, blocked := range state.Blocked {
		appendIssue(blocked.Issue, false)
	}
	return active
}

func (o *Orchestrator) fetchWorkspaceCleanupIssueStatesByIDs(ctx context.Context, issueIDs []string) ([]connector.Issue, error) {
	var ids, identifiers []string
	for _, id := range issueIDs {
		if strings.Contains(id, "#") {
			identifiers = append(identifiers, id)
		} else {
			ids = append(ids, id)
		}
	}
	if len(identifiers) > 0 {
		resolver, ok := o.connector.(connector.IssueReferenceResolver)
		if !ok {
			return nil, errors.New("workspace cleanup requires issue reference resolution")
		}
		issues, err := resolver.FetchIssueStatesByIdentifiers(ctx, identifiers)
		if err != nil || len(ids) == 0 {
			return issues, err
		}
		byID, err := o.fetchWorkspaceCleanupIssueStatesByIDs(ctx, ids)
		return append(issues, byID...), err
	}
	if prober, ok := o.connector.(connector.IssueStateIDProber); ok {
		return prober.FetchIssueStateProbeByIDs(ctx, issueIDs)
	}
	return o.connector.FetchIssueStatesByIDs(ctx, issueIDs)
}

func (o *Orchestrator) reapWorkspaceIssueIDs(ctx context.Context, state *State, issueIDs []string, now time.Time) (bool, bool) {
	timing := runtimehealth.NewRefreshTiming(o.logger, o.cfg.Project.ID, false)
	timing.SetPhase("workspace_cleanup")
	timing.Step("fetch_cleanup_issue_ids")
	defer func() { timing.FinishStep(time.Now()) }()
	issues, err := o.fetchWorkspaceCleanupIssueStatesByIDs(ctx, issueIDs)
	if err != nil {
		o.logger.Warn("fetch workspace cleanup issue IDs failed", slog.Any("error", err))
		message := workspaceCleanupIssueIDsFetchFailedMessage(issueIDs, err)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_cleanup_fetch_failed",
			Message: message,
		})
		return false, false
	}
	timing.Step("reap_cleanup_issue_ids")
	cleaned := false
	for _, issue := range cleanupIssueOrder(issues, state.workspaceCleanupCursor) {
		for _, ref := range issueIDs {
			if ref == issue.Identifier {
				delete(state.ReapedWorkspaces, issue.ID)
				break
			}
		}
		if !o.shouldReapWorkspaceIssue(issue, now) {
			continue
		}
		if _, running := state.Running[issue.ID]; running {
			continue
		}
		if o.reapWorkspace(ctx, state, issue, workspaceReapReason(issue, o.cfg.TerminalStates), now) {
			cleaned = true
		}
	}
	return true, cleaned
}

func (o *Orchestrator) reapWorkspaceStates(ctx context.Context, state *State, states []string, now time.Time) bool {
	timing := runtimehealth.NewRefreshTiming(o.logger, o.cfg.Project.ID, false)
	timing.SetPhase("workspace_cleanup")
	timing.Step("fetch_cleanup_candidates")
	defer func() { timing.FinishStep(time.Now()) }()
	issues, err := o.fetchWorkspaceCleanupCandidates(ctx, states)
	if err != nil {
		o.logger.Warn("fetch workspace cleanup candidates failed", slog.Any("error", err))
		message := workspaceCleanupFetchFailedMessage(states, err)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_cleanup_fetch_failed",
			Message: message,
		})
		return false
	}
	timing.Step("reap_cleanup_candidates")
	for _, issue := range cleanupIssueOrder(issues, state.workspaceCleanupCursor) {
		if !o.shouldReapWorkspaceIssue(issue, now) {
			continue
		}
		if _, running := state.Running[issue.ID]; running {
			continue
		}
		o.reapWorkspace(ctx, state, issue, workspaceReapReason(issue, o.cfg.TerminalStates), now)
	}
	return true
}

func (o *Orchestrator) fetchWorkspaceCleanupCandidates(ctx context.Context, states []string) ([]connector.Issue, error) {
	if prober, ok := o.connector.(connector.IssueStateProber); ok {
		return prober.FetchIssueStateProbe(ctx, states, workspaceCleanupCandidateLimit)
	}
	if limiter, ok := o.connector.(connector.IssuesByStatesLimiter); ok {
		return limiter.FetchIssuesByStatesLimit(ctx, states, workspaceCleanupCandidateLimit)
	}
	return o.connector.FetchIssuesByStates(ctx, states)
}

func cleanupFetchStates(cfg Config) []string {
	return appendUniqueStates(cfg.TerminalStates, cfg.ObservedStates)
}

func cleanupTerminalFetchStates(cfg Config) []string {
	return appendUniqueStates(cfg.TerminalStates)
}

func appendUniqueStates(groups ...[]string) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, group := range groups {
		for _, state := range group {
			key := normalizeState(state)
			if key == "" {
				continue
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, state)
		}
	}
	return out
}

func workspaceCleanupIssueIDs(state *State) []string {
	if state == nil {
		return nil
	}
	seen := map[string]struct{}{}
	out := []string{}
	appendIssue := func(issue connector.Issue) {
		id := strings.TrimSpace(issue.ID)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, running := range state.Running {
		appendIssue(running.Issue)
	}
	for _, retry := range state.Retry {
		appendIssue(retry.Issue)
	}
	for _, blocked := range state.Blocked {
		appendIssue(blocked.Issue)
	}
	// Completed workers join the same sweep instead of deleting inline on the
	// event loop. Bound tracker lookups and rotate retained work across passes.
	completed := make([]connector.Issue, 0, len(state.Completed))
	for id, entry := range state.Completed {
		if _, reaped := state.ReapedWorkspaces[id]; !reaped {
			completed = append(completed, entry.Issue)
		}
	}
	for _, issue := range cleanupIssueOrder(completed, state.workspaceCleanupCursor) {
		if len(out) >= workspaceCleanupCandidateLimit {
			break
		}
		appendIssue(issue)
	}
	return out
}

func (o *Orchestrator) shouldReapWorkspaceIssue(issue connector.Issue, now time.Time) bool {
	if strings.TrimSpace(issue.ID) == "" || strings.TrimSpace(issue.Identifier) == "" {
		return false
	}
	if workspaceIssueTerminal(issue, o.cfg.TerminalStates) {
		return true
	}
	if stateIn(issue.State, o.cfg.ActiveStates) {
		return false
	}
	if o.cfg.WorkspaceCleanupIdleTTL <= 0 {
		return false
	}
	idleSince, ok := workspaceIssueIdleSince(issue)
	if !ok {
		return false
	}
	return !now.Before(idleSince.Add(o.cfg.WorkspaceCleanupIdleTTL))
}

func workspaceIssueTerminal(issue connector.Issue, terminalStates []string) bool {
	if issue.Closed || stateIn(issue.State, terminalStates) {
		return true
	}
	if issue.PullRequest != nil && normalizePullRequestState(issue.PullRequest.State) == "merged" {
		return true
	}
	return false
}

func workspaceIssueIdleSince(issue connector.Issue) (time.Time, bool) {
	for _, candidate := range []*time.Time{issue.StageUpdatedAt, issue.UpdatedAt, issue.CreatedAt} {
		if candidate != nil && !candidate.IsZero() {
			return *candidate, true
		}
	}
	return time.Time{}, false
}

func workspaceReapReason(issue connector.Issue, terminalStates []string) string {
	switch {
	case stateIn(issue.State, terminalStates) && workspaceIssueCancelled(issue.State):
		return "cancelled"
	case issue.Closed:
		return "closed"
	case issue.PullRequest != nil && normalizePullRequestState(issue.PullRequest.State) == "merged":
		return "merged"
	case stateIn(issue.State, terminalStates):
		return "terminal"
	default:
		return "idle"
	}
}

func workspaceIssueCancelled(state string) bool {
	switch normalizeState(state) {
	case "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func (o *Orchestrator) reapWorkspace(ctx context.Context, state *State, issue connector.Issue, reason string, now time.Time) bool {
	timing := runtimehealth.NewRefreshTiming(o.logger, o.cfg.Project.ID, false)
	timing.SetPhase("workspace_cleanup")
	if o.logger != nil {
		timing.SetLogger(o.logger.With("issue_id", issue.ID, "identifier", issue.Identifier))
	}
	timing.Step("reap_workspace")
	defer func() { timing.FinishStep(time.Now()) }()
	if o.reaper == nil {
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_reap_unverified",
			Message: workspaceReapUnverifiedMessage(issue, reason),
		})
		return false
	}
	if _, ok := state.ReapedWorkspaces[issue.ID]; ok {
		return false
	}
	if o.workspaceCleanupPassExhausted(ctx) {
		return false
	}
	if o.workspaceCleanupRemaining != nil && *o.workspaceCleanupRemaining == 0 {
		return false
	}
	issue.CleanupDeliveredHeadSHA = ""
	if issue.Closed {
		head, verificationErr := o.verifyCleanupDelivery(ctx, issue)
		issue.CleanupDeliveredHeadSHA = head
		if verificationErr != nil && o.logger != nil {
			o.logger.Warn("verify workspace PR delivery", "identifier", issue.Identifier, "error", verificationErr)
		}
		if o.workspaceCleanupPassExhausted(ctx) {
			return false
		}
	}
	if o.workspaceCleanupRemaining != nil {
		*o.workspaceCleanupRemaining--
		state.workspaceCleanupCursor = issue.ID
	}
	stageCtx, cancelStage := o.workspaceCleanupStageContext(ctx)
	defer cancelStage()
	result, err := o.reaper.ReapWorkspace(stageCtx, issue)
	if errors.Is(err, workspace.ErrWorkspacePreserved) {
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_reap_preserved",
			Message: "workspace retained for " + issueLabel(issue) + ": " + err.Error(),
		})
		return false
	}
	if err != nil {
		if o.workspaceCleanupParentCancelled() && errors.Is(err, context.Canceled) {
			return false
		}
		args := []any{
			slog.String("issue_id", issue.ID),
			slog.String("issue_identifier", issue.Identifier),
			slog.String("reason", reason),
			slog.Any("error", err),
		}
		var diagnostic workspaceCleanupDiagnostic
		if errors.As(err, &diagnostic) {
			if path := strings.TrimSpace(diagnostic.WorkspacePath()); path != "" {
				args = append(args, slog.String("workspace_path", path))
				if state.CleanupFailures == nil {
					state.CleanupFailures = map[string]string{}
				}
				state.CleanupFailures[path] = err.Error()
				state.CleanupFailureAt = cleanupEventAt(now)
			}
			if remediation := strings.TrimSpace(diagnostic.Remediation()); remediation != "" {
				args = append(args, slog.String("remediation", remediation))
			}
		}
		o.logger.Warn("workspace reap failed", args...)
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      cleanupEventAt(now),
			Event:   "workspace_reap_failed",
			Message: workspaceReapFailedMessage(issue, reason, err),
		})
		return false
	}
	if path := strings.TrimSpace(result.Path); path != "" {
		delete(state.CleanupFailures, path)
	}
	state.ReapedWorkspaces[issue.ID] = cleanupEventAt(now)
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      cleanupEventAt(now),
		Event:   "workspace_reap_succeeded",
		Message: workspaceReapSucceededMessage(issue, reason, result),
	})
	o.logger.Info(
		"workspace reaped",
		slog.String("issue_id", issue.ID),
		slog.String("issue_identifier", issue.Identifier),
		slog.String("reason", reason),
		slog.Int("worktrees", result.Worktrees),
		slog.Int("branches", result.Branches),
		slog.Int("processes", result.Processes),
	)
	return true
}

func workspaceCleanupFailureSnapshots(state State) []telemetry.CleanupFault {
	if len(state.CleanupFailures) == 0 {
		return nil
	}
	paths := make([]string, 0, len(state.CleanupFailures))
	for path := range state.CleanupFailures {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return []telemetry.CleanupFault{{
		AffectedPathCount: len(paths),
		LastError:         state.CleanupFailures[paths[0]],
		ObservedAt:        state.CleanupFailureAt,
	}}
}

func cleanupEventAt(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now().UTC()
	}
	return now.UTC()
}

func workspaceReapSucceededMessage(issue connector.Issue, reason string, result WorkspaceReapResult) string {
	return fmt.Sprintf(
		"workspace cleanup succeeded for %s reason=%s worktrees=%d branches=%d processes=%d",
		issueLabel(issue),
		reason,
		result.Worktrees,
		result.Branches,
		result.Processes,
	)
}

func workspaceReapFailedMessage(issue connector.Issue, reason string, err error) string {
	return fmt.Sprintf("workspace cleanup failed for %s reason=%s: %v", issueLabel(issue), reason, err)
}

func workspaceReapUnverifiedMessage(issue connector.Issue, reason string) string {
	return fmt.Sprintf("workspace cleanup could not be verified for %s reason=%s: workspace reaper unavailable", issueLabel(issue), reason)
}

func workspaceCleanupFetchFailedMessage(states []string, err error) string {
	return fmt.Sprintf("workspace cleanup candidate fetch failed for states=%s: %v", strings.Join(states, ","), err)
}

func workspaceCleanupIssueIDsFetchFailedMessage(issueIDs []string, err error) string {
	return fmt.Sprintf("workspace cleanup candidate fetch failed for issue_ids=%s: %v", strings.Join(issueIDs, ","), err)
}

// verifyCleanupDelivery refreshes both association and PR state. Cached PR state,
// issue closure, and a deleted branch alone never authorize cleanup.
func (o *Orchestrator) verifyCleanupDelivery(ctx context.Context, issue connector.Issue) (string, error) {
	validator, ok := o.connector.(connector.PullRequestAssociationRevalidator)
	if !ok {
		return "", nil
	}
	candidate := cloneIssue(issue)
	// Revalidation may reuse matching snapshot state. Do not let it reuse the
	// snapshot head; keep the reference only to support branch associations.
	candidate.PullRequest = nil
	fresh, err := validator.RevalidatePullRequestAssociation(ctx, candidate, false)
	if err != nil {
		return "", fmt.Errorf("verify cleanup PR association: %w", err)
	}
	if fresh.ID != issue.ID || fresh.Identifier != issue.Identifier || fresh.PRVerifiedAt.IsZero() ||
		fresh.PRNumber == nil || *fresh.PRNumber <= 0 || strings.TrimSpace(fresh.PRRepository) == "" {
		return "", nil
	}
	verifiedNumber := *fresh.PRNumber
	pr := fresh.PullRequest
	if pr == nil || pr.Number != verifiedNumber || normalizePullRequestState(pr.State) != "merged" ||
		pr.MergedAt == nil || pr.MergedAt.IsZero() || pr.HydrationUnavailableReason != "" || pr.HydrationDegradedReason != "" {
		return "", nil
	}
	return strings.TrimSpace(pr.HeadSHA), nil
}
