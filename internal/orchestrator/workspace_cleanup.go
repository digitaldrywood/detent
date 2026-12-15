package orchestrator

import (
	"context"
	"sort"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const workspaceCleanupBatchSize = 10

type workspaceCleanupResult struct {
	before State
	after  State
}

// The event loop owns state; the existing reaper works only on a private copy.
// There is at most one sweep, including retention and cache trimming, in flight.
func (o *Orchestrator) startWorkspaceCleanup(ctx context.Context, state *State, now time.Time) {
	o.startWorkspaceCleanupPass(ctx, state, now, false)
}

func (o *Orchestrator) startWorkspaceCleanupPass(ctx context.Context, state *State, now time.Time, force bool) {
	_, maintainsHistory := o.workAttempts.(store.RuntimeHistoryMaintainer)
	if (o.reaper == nil && o.trimHostCache == nil && !maintainsHistory) || o.workspaceCleanupCancel != nil {
		return
	}
	if o.workspaceCleanupResults == nil {
		o.workspaceCleanupResults = make(chan workspaceCleanupResult, 1)
	}
	before := state.clone()
	after := before.clone()
	if force {
		after.LastWorkspaceCleanupAt = time.Time{}
	}
	after.RecentEvents = nil
	if o.quarantineWarnings == nil {
		o.quarantineWarnings = make(map[string]struct{})
	}
	worker := &Orchestrator{
		cfg:                         o.cfg,
		connector:                   o.connector,
		reaper:                      o.reaper,
		workAttempts:                o.workAttempts,
		logger:                      o.logger,
		trimHostCache:               o.trimHostCache,
		quarantineWarnings:          o.quarantineWarnings,
		now:                         o.now,
		workspaceCleanupWithTimeout: o.workspaceCleanupWithTimeout,
	}
	remaining := workspaceCleanupBatchSize
	worker.workspaceCleanupRemaining = &remaining
	budget := o.cfg.PollInterval
	if budget <= 0 {
		budget = defaultPollInterval
	}
	baseCtx, cancelBase := context.WithCancel(ctx)
	restScope := &connector.RESTScope{ProjectID: o.cfg.Project.ID, Name: "async_workspace_cleanup"}
	baseCtx = connector.WithRESTScope(baseCtx, restScope)
	baseCtx = connector.WithRESTFanoutBudget(baseCtx, "workspace_cleanup")
	worker.workspaceCleanupPassDeadline = worker.clockNow().Add(budget)
	var cleanupCtx context.Context
	var cancelPass context.CancelFunc
	passExhausted := func() bool {
		return worker.workspaceCleanupPassExhausted(cleanupCtx)
	}
	baseCtx = workspace.WithCleanupBatchBudget(baseCtx, workspaceCleanupBatchSize, passExhausted)
	baseCtx = workspace.WithProcessScanTimeout(baseCtx, worker.workspaceCleanupTimeoutContext)
	worker.workspaceCleanupParentErr = baseCtx.Err
	worker.workspaceCleanupStageBase = func() context.Context { return baseCtx }
	cleanupCtx, cancelPass = worker.workspaceCleanupTimeoutContext(baseCtx, budget)
	o.workspaceCleanupCancel = cancelBase
	o.workspaceCleanupWG.Add(1)
	go func() {
		defer o.workspaceCleanupWG.Done()
		defer cancelPass()
		defer connector.LogRESTScope(o.logger, restScope)
		if maintainer, ok := worker.workAttempts.(store.RuntimeHistoryMaintainer); ok {
			if err := maintainer.PruneRuntimeHistory(cleanupCtx, now); err != nil {
				worker.logger.Warn("store history retention failed", "error", err)
			}
		}
		if worker.trimHostCache != nil && !worker.workspaceCleanupPassExhausted(cleanupCtx) {
			if err := worker.trimHostCache(cleanupCtx, worker.cfg.HostCache, now); err != nil {
				worker.logger.Warn("trim host Go cache", "error", err)
			}
		}
		if !worker.workspaceCleanupPassExhausted(cleanupCtx) {
			worker.reapWorkspacesIfDue(cleanupCtx, &after, now)
		}
		if !worker.workspaceCleanupPassExhausted(cleanupCtx) {
			worker.reapDueWorkspacesAfterRefresh(cleanupCtx, &after, now)
		}
		o.workspaceCleanupResults <- workspaceCleanupResult{before: before, after: after}
	}()
}

func (o *Orchestrator) workspaceCleanupTimeoutContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if o.workspaceCleanupWithTimeout != nil {
		return o.workspaceCleanupWithTimeout(parent, timeout)
	}
	return context.WithTimeout(parent, timeout)
}

func (o *Orchestrator) workspaceCleanupPassExhausted(passCtx context.Context) bool {
	if passCtx != nil && passCtx.Err() != nil {
		return true
	}
	if o.workspaceCleanupParentCancelled() {
		return true
	}
	return !o.workspaceCleanupPassDeadline.IsZero() && !o.clockNow().Before(o.workspaceCleanupPassDeadline)
}

const workspaceCleanupStageTimeoutMultiplier = 3

func (o *Orchestrator) workspaceCleanupStageContext(ctx context.Context) (context.Context, context.CancelFunc) {
	parent := ctx
	if o.workspaceCleanupStageBase != nil {
		parent = o.workspaceCleanupStageBase()
	}
	stageBudget := max(o.cfg.PollInterval, workspaceCleanupStageTimeoutMultiplier*workspace.MinimumProcessScanTimeout)
	return o.workspaceCleanupTimeoutContext(parent, stageBudget)
}

func (o *Orchestrator) workspaceCleanupParentCancelled() bool {
	return o.workspaceCleanupParentErr != nil && o.workspaceCleanupParentErr() != nil
}

func (o *Orchestrator) reclaimWorkspaceStorage(ctx context.Context, state *State, now time.Time) {
	if o.workspaceCleanupCancel == nil {
		o.startWorkspaceCleanupPass(ctx, state, now, true)
	}
	if o.workspaceCleanupCancel == nil {
		return
	}
	if o.trimHostCache != nil {
		select {
		case result := <-o.workspaceCleanupResults:
			o.finishWorkspaceCleanup(state, result)
		default:
		}
		return
	}
	select {
	case result := <-o.workspaceCleanupResults:
		o.finishWorkspaceCleanup(state, result)
	case <-ctx.Done():
	}
}

func (o *Orchestrator) finishWorkspaceCleanup(state *State, result workspaceCleanupResult) {
	o.workspaceCleanupCancel()
	o.workspaceCleanupCancel = nil
	before, after := result.before, result.after
	state.LastWorkspaceCleanupAt = after.LastWorkspaceCleanupAt
	state.workspaceCleanupCursor = after.workspaceCleanupCursor
	state.workspaceCleanupInventoryCursor = after.workspaceCleanupInventoryCursor
	state.WorkspaceRetention = after.WorkspaceRetention
	for id, at := range after.ReapedWorkspaces {
		if _, existed := before.ReapedWorkspaces[id]; existed {
			continue
		}
		// A new dispatch clears this marker. A result from an older sweep must
		// not restore it while the replacement worker owns the workspace.
		if _, running := state.Running[id]; running {
			continue
		}
		if _, retry := state.Retry[id]; retry {
			continue
		}
		if _, blocked := state.Blocked[id]; blocked {
			continue
		}
		if state.Completed[id].StartedAt.After(before.Completed[id].StartedAt) {
			continue
		}
		state.ReapedWorkspaces[id] = at
	}
	for path, old := range before.CleanupFailures {
		if _, remains := after.CleanupFailures[path]; !remains && state.CleanupFailures[path] == old {
			delete(state.CleanupFailures, path)
		}
	}
	for path, failure := range after.CleanupFailures {
		if failure != before.CleanupFailures[path] {
			state.CleanupFailures[path] = failure
		}
	}
	if after.CleanupFailureAt.After(state.CleanupFailureAt) {
		state.CleanupFailureAt = after.CleanupFailureAt
	}
	for _, event := range after.RecentEvents {
		recordStateEvent(state, event)
	}
}

func (o *Orchestrator) stopWorkspaceCleanup() {
	if o.workspaceCleanupCancel != nil {
		o.workspaceCleanupCancel()
	}
	o.workspaceCleanupWG.Wait()
}

func cleanupIssueOrder(issues []connector.Issue, cursor string) []connector.Issue {
	ordered := make([]connector.Issue, len(issues))
	copy(ordered, issues)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	next := sort.Search(len(ordered), func(i int) bool { return ordered[i].ID > cursor })
	return append(ordered[next:], ordered[:next]...)
}
