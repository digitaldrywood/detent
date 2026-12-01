package orchestrator

import (
	"context"
	"log/slog"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator/epics"
)

type epicDeps struct {
	orch  *Orchestrator
	state *State
}

func (d epicDeps) Connector() connector.Connector {
	return d.orch.connector
}

func (d epicDeps) TerminalStates() []string {
	return d.orch.cfg.TerminalStates
}

func (d epicDeps) Logger() *slog.Logger {
	return d.orch.logger
}

func (d epicDeps) CloneIssue(issue connector.Issue) connector.Issue {
	return cloneIssue(issue)
}

func (d epicDeps) UpdateIssueState(
	ctx context.Context,
	issue connector.Issue,
	targetState string,
	at time.Time,
	reason string,
) error {
	return d.orch.updateIssueState(ctx, d.state, issue, targetState, at, reason)
}

func (o *Orchestrator) epicResolver(state *State) *epics.Resolver {
	return epics.New(epicDeps{orch: o, state: state})
}

func (o *Orchestrator) closeCompletedEpicsForTerminalTransitions(
	ctx context.Context,
	state *State,
	issues []connector.Issue,
	previous []connector.Issue,
	lastRefreshAt time.Time,
	retryIssues []connector.Issue,
) (map[string]struct{}, map[string]connector.Issue) {
	return o.epicResolver(state).CloseCompletedForTerminalTransitions(ctx, issues, previous, lastRefreshAt, retryIssues)
}

func (o *Orchestrator) fetchEpicTransitionIssueStates(ctx context.Context, issues []connector.Issue) ([]connector.Issue, bool) {
	return o.epicResolver(nil).FetchTransitionIssueStates(ctx, issues)
}

func (o *Orchestrator) refreshPendingEpicParentLookups(
	ctx context.Context,
	pending map[string]connector.Issue,
) ([]connector.Issue, map[string]connector.Issue) {
	return o.epicResolver(nil).RefreshPendingParentLookups(ctx, pending)
}

func filterCompletedEpicCandidates(issues []connector.Issue, completed map[string]struct{}) []connector.Issue {
	return epics.FilterCompletedCandidates(issues, completed)
}
