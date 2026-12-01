package orchestrator

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	orchstaleness "github.com/digitaldrywood/detent/internal/orchestrator/staleness"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

type stalenessDeps struct {
	orch    *Orchestrator
	state   *State
	planner dispatchPlanner
}

func (d stalenessDeps) IssueDispatchable(issue connector.Issue, now time.Time) bool {
	decision := d.planner.dispatchableIssueDecision(issue, d.state, false, now, "")
	return decision.dispatchable || decision.reason == dispatchSkipRateWindowBackpressure
}

func (d stalenessDeps) CurrentBlockedHumanIntent(ctx context.Context, issue connector.Issue) bool {
	return d.orch.currentBlockedHumanIntent(ctx, d.state, issue)
}

func (d stalenessDeps) IssueWorkflowTimelineEvents(ctx context.Context, issue connector.Issue) []store.WorkflowPhaseEvent {
	timeline, _ := d.orch.issueWorkflowTimeline(ctx, issue)
	return timeline.Events
}

func (d stalenessDeps) ArtifactGateBlocksDispatch(issue connector.Issue) bool {
	return artifactGateWaitStatusBlocksDispatch(issue, d.orch.cfg.AutoPromote.Gate)
}

func (d stalenessDeps) RecordEvent(event telemetry.ActivityEvent) {
	recordStateEvent(d.state, event)
}

func (o *Orchestrator) stalenessTracker(state *State) *orchstaleness.Tracker {
	return orchstaleness.New(orchstaleness.Config{
		ProjectID:       o.cfg.Project.ID,
		Staleness:       o.cfg.Staleness,
		Delivery:        o.cfg.StalenessDelivery,
		Authorization:   o.cfg.Authorization,
		SelectorContext: o.cfg.SelectorContext,
		TerminalStates:  o.cfg.TerminalStates,
		MergeState:      autoPromoteMergingState,
		Store:           o.stalenessWarningStore,
		NewNotifier:     o.newStalenessNotifier,
		Logger:          o.logger,
	}, stalenessDeps{
		orch:    o,
		state:   state,
		planner: o.dispatchPlanner(),
	})
}

func (o *Orchestrator) refreshStalenessWarnings(ctx context.Context, state *State, candidates []connector.Issue, now time.Time) {
	if o == nil || state == nil {
		return
	}
	if !o.cfg.Staleness.Enabled {
		view := orchstaleness.State{
			Warnings:  state.StalenessWarnings,
			Reminders: state.stalenessReminders,
		}
		o.stalenessTracker(state).Refresh(ctx, &view, nil, now)
		state.StalenessWarnings = view.Warnings
		state.stalenessReminders = view.Reminders
		return
	}
	view := stalenessStateView(state)
	o.stalenessTracker(state).Refresh(ctx, &view, candidates, now)
	state.StalenessWarnings = view.Warnings
	state.stalenessReminders = view.Reminders
}

func stalenessStateView(state *State) orchstaleness.State {
	running := make([]connector.Issue, 0, len(state.Running))
	for _, id := range sortedKeys(state.Running) {
		running = append(running, state.Running[id].Issue)
	}
	retry := make([]connector.Issue, 0, len(state.Retry))
	for _, id := range sortedKeys(state.Retry) {
		retry = append(retry, state.Retry[id].Issue)
	}
	blocked := make(map[string]orchstaleness.BlockedItem, len(state.Blocked))
	for id, item := range state.Blocked {
		blocked[id] = orchstaleness.BlockedItem{
			Issue:          item.Issue,
			HasRecovery:    item.Recovery != nil,
			RecoveryReason: item.RecoveryReason,
			Reason:         item.Reason,
		}
	}
	completed := make([]orchstaleness.CompletedItem, 0, len(state.Completed))
	for _, id := range sortedKeys(state.Completed) {
		item := state.Completed[id]
		completed = append(completed, orchstaleness.CompletedItem{
			Issue:       item.Issue,
			CompletedAt: item.CompletedAt,
			MergedAt:    item.MergeTiming.MergedAt,
		})
	}
	mergedAts := make([]time.Time, 0, len(state.MergeTimings))
	for _, id := range sortedKeys(state.MergeTimings) {
		mergedAts = append(mergedAts, state.MergeTimings[id].MergedAt)
	}
	return orchstaleness.State{
		Warnings:           state.StalenessWarnings,
		Reminders:          state.stalenessReminders,
		Authorization:      state.Authorization,
		SelectorContext:    state.SelectorContext,
		BoardIssues:        cloneIssues(state.BoardIssues),
		Pipeline:           state.Pipeline,
		RunningIssues:      running,
		RetryIssues:        retry,
		Blocked:            blocked,
		Completed:          completed,
		WorkAttempts:       state.WorkAttempts,
		MergeMergedAts:     mergedAts,
		SchedulerDecisions: state.SchedulerDecisions,
		LaneEntries:        state.laneEntries,
		LaneEntryIssues:    stateLaneEntryIssues(state),
	}
}
