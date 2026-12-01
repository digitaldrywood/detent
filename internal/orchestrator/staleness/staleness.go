package staleness

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/observability"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/selector"
	corestaleness "github.com/digitaldrywood/detent/internal/staleness"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const (
	deliveryRetryBase = 5 * time.Minute
	deliveryRetryMax  = time.Hour
	deliveriesPerTick = 1
	stateRetention    = 30 * 24 * time.Hour
)

type Warning struct {
	Warning               corestaleness.Warning
	Visible               bool
	DetectedAt            time.Time
	LastObservedAt        time.Time
	DeliveredAt           time.Time
	DeliveryAttempts      int
	LastDeliveryAttemptAt time.Time
	DeliveryError         string
}

type BlockedItem struct {
	Issue          connector.Issue
	HasRecovery    bool
	RecoveryReason string
	Reason         string
}

type CompletedItem struct {
	Issue       connector.Issue
	CompletedAt time.Time
	MergedAt    time.Time
}

type State struct {
	Warnings           map[string]Warning
	Reminders          map[string]time.Time
	Authorization      selector.Selector
	SelectorContext    selector.Context
	BoardIssues        []connector.Issue
	Pipeline           []connector.Issue
	RunningIssues      []connector.Issue
	RetryIssues        []connector.Issue
	Blocked            map[string]BlockedItem
	Completed          []CompletedItem
	WorkAttempts       []telemetry.WorkAttempt
	MergeMergedAts     []time.Time
	SchedulerDecisions []telemetry.SchedulerDecision
	LaneEntries        map[string]time.Time
	LaneEntryIssues    []connector.Issue
}

type Config struct {
	ProjectID       string
	Staleness       corestaleness.Config
	Delivery        corestaleness.DeliveryConfig
	Authorization   selector.Selector
	SelectorContext selector.Context
	TerminalStates  []string
	MergeState      string
	Store           store.StalenessWarningStore
	NewNotifier     func(corestaleness.DeliveryConfig) (corestaleness.Notifier, error)
	Logger          *slog.Logger
}

type Deps interface {
	IssueDispatchable(issue connector.Issue, now time.Time) bool
	CurrentBlockedHumanIntent(ctx context.Context, issue connector.Issue) bool
	IssueWorkflowTimelineEvents(ctx context.Context, issue connector.Issue) []store.WorkflowPhaseEvent
	ArtifactGateBlocksDispatch(issue connector.Issue) bool
	RecordEvent(event telemetry.ActivityEvent)
}

type Tracker struct {
	cfg  Config
	deps Deps
}

func New(cfg Config, deps Deps) *Tracker {
	return &Tracker{cfg: cfg, deps: deps}
}

func (t *Tracker) Refresh(ctx context.Context, state *State, candidates []connector.Issue, now time.Time) {
	if t == nil || state == nil {
		return
	}
	if !t.cfg.Staleness.Enabled {
		t.warningStates(ctx, state, nil, now)
		state.Warnings = map[string]Warning{}
		return
	}
	evaluated := corestaleness.Evaluate(t.cfg.Staleness, corestaleness.Input{
		ProjectID:    strings.TrimSpace(t.cfg.ProjectID),
		Items:        t.items(ctx, authorizedIssues(state.LaneEntryIssues, t.cfg.Authorization, t.cfg.SelectorContext), state, now),
		Dispatchable: t.dispatchableItems(candidates, state, now),
		MergeQueue:   t.mergeQueueItems(state),
		Completions:  completions(state),
		Decisions:    decisions(state.SchedulerDecisions, decisionIssueIndex(state, candidates), state.LaneEntries),
	}, now)
	evaluated = operatorFacingWarnings(evaluated, state)
	persisted := t.warningStates(ctx, state, evaluated, now)
	previous := state.Warnings
	next := make(map[string]Warning, len(evaluated))
	for _, warning := range evaluated {
		warningState := persisted[warning.ID]
		if warningState.AcknowledgedAt != nil {
			continue
		}
		current, exists := previous[warning.ID]
		visible := true
		if !exists {
			current = Warning{
				Warning:    warning,
				Visible:    visible,
				DetectedAt: now.UTC(),
			}
			if visible {
				if t.deps != nil {
					t.deps.RecordEvent(telemetry.ActivityEvent{
						At:      now.UTC(),
						Event:   "fleet_observability_condition",
						Message: warningMessage(warning),
					})
				}
				if t.cfg.Logger != nil {
					t.cfg.Logger.Debug("fleet observability condition", "class", warning.Class, "project_id", warning.ProjectID, "kind", warning.Kind, "issue_id", warning.IssueID, "identifier", warning.Identifier, "lane", warning.Lane, "reason", warning.Reason, "age_seconds", warning.AgeSeconds, "threshold_seconds", warning.ThresholdSeconds, "count", warning.Count, "waiting_on_human", warning.WaitingOnHuman)
				}
			}
		}
		current.Warning = warning
		current.Visible = visible
		current.LastObservedAt = now.UTC()
		next[warning.ID] = current
	}
	state.Warnings = next
	t.deliver(ctx, state, now)
}

func operatorFacingWarnings(warnings []corestaleness.Warning, state *State) []corestaleness.Warning {
	if state == nil || !state.Authorization.Configured() {
		return warnings
	}
	authorizer := newRuntimeAuthorizer(state)
	out := make([]corestaleness.Warning, 0, len(warnings))
	for _, warning := range warnings {
		if warning.Kind == corestaleness.KindRepeatedDecision && scheduler.IsAuthorizationBoundaryDecisionReason(warning.Reason) {
			out = append(out, warning)
			continue
		}
		issue := connector.Issue{
			ID:         strings.TrimSpace(warning.IssueID),
			Identifier: strings.TrimSpace(warning.Identifier),
			URL:        strings.TrimSpace(warning.IssueURL),
		}
		if issueIdentityKey(issue) == "" || authorizer.authorized(issue) {
			out = append(out, warning)
		}
	}
	return out
}

func (t *Tracker) warningStates(
	ctx context.Context,
	state *State,
	evaluated []corestaleness.Warning,
	now time.Time,
) map[string]store.StalenessWarningState {
	if state.Reminders == nil {
		state.Reminders = map[string]time.Time{}
	}
	persisted := make(map[string]store.StalenessWarningState)
	projectID := strings.TrimSpace(t.cfg.ProjectID)
	if t.cfg.Store != nil {
		activeWarningIDs := make([]string, 0, len(evaluated))
		for _, warning := range evaluated {
			if warningID := strings.TrimSpace(warning.ID); warningID != "" {
				activeWarningIDs = append(activeWarningIDs, warningID)
			}
		}
		states, err := t.cfg.Store.ReconcileStalenessWarningStates(
			ctx,
			projectID,
			activeWarningIDs,
			now,
			now.Add(-stateRetention),
		)
		if err != nil {
			if t.cfg.Logger != nil {
				t.cfg.Logger.Error("reconcile staleness warning states", "project_id", projectID, "error", err)
			}
		} else {
			for _, warningState := range states {
				persisted[warningState.WarningID] = warningState
				if warningState.RemindedAt != nil {
					state.Reminders[warningState.WarningID] = warningState.RemindedAt.UTC()
				}
			}
		}
	}
	return persisted
}

func (t *Tracker) recordReminder(ctx context.Context, state *State, warningID string, at time.Time) {
	if state.Reminders == nil {
		state.Reminders = map[string]time.Time{}
	}
	state.Reminders[warningID] = at.UTC()
	if t.cfg.Store == nil {
		return
	}
	projectID := strings.TrimSpace(t.cfg.ProjectID)
	if err := t.cfg.Store.RecordStalenessWarningReminder(ctx, projectID, warningID, at); err != nil && t.cfg.Logger != nil {
		t.cfg.Logger.Error("record staleness warning reminder", "project_id", projectID, "warning_id", warningID, "error", err)
	}
}

func (t *Tracker) items(ctx context.Context, issues []connector.Issue, state *State, now time.Time) []corestaleness.Item {
	items := make([]corestaleness.Item, 0, len(issues))
	seen := make(map[string]struct{})
	for _, issue := range issues {
		key := laneEntryKey(issue)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, t.item(ctx, issue, state, now))
	}
	return items
}

func (t *Tracker) dispatchableItems(candidates []connector.Issue, state *State, now time.Time) []corestaleness.Item {
	items := make([]corestaleness.Item, 0, len(candidates))
	seen := make(map[string]struct{})
	for _, issue := range candidates {
		if t.deps == nil || !t.deps.IssueDispatchable(issue, now) {
			continue
		}
		key := issueIdentityKey(issue)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, t.basicItem(issue, state))
	}
	return items
}

func (t *Tracker) mergeQueueItems(state *State) []corestaleness.Item {
	issues := make([]connector.Issue, 0, len(state.BoardIssues)+len(state.Pipeline))
	issues = append(issues, state.BoardIssues...)
	issues = append(issues, state.Pipeline...)
	items := make([]corestaleness.Item, 0)
	seen := make(map[string]struct{})
	mergeState := normalizeState(t.cfg.MergeState)
	if mergeState == "" {
		mergeState = "merging"
	}
	for _, issue := range issues {
		if normalizeState(issue.State) != mergeState {
			continue
		}
		if !issueAuthorized(issue, t.cfg.Authorization, t.cfg.SelectorContext) {
			continue
		}
		key := issueIdentityKey(issue)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, t.basicItem(issue, state))
	}
	return items
}

func (t *Tracker) item(ctx context.Context, issue connector.Issue, state *State, _ time.Time) corestaleness.Item {
	item := t.basicItem(issue, state)
	if t.deps != nil {
		if normalizeState(issue.State) == "blocked" {
			item.WaitingOnHuman = t.deps.CurrentBlockedHumanIntent(ctx, issue)
		}
		item.LaneVisits = laneVisits(t.deps.IssueWorkflowTimelineEvents(ctx, issue))
	}
	return item
}

func (t *Tracker) basicItem(issue connector.Issue, state *State) corestaleness.Item {
	enteredAt := state.LaneEntries[laneEntryKey(issue)]
	if enteredAt.IsZero() {
		enteredAt = laneFallbackAt(issue)
	}
	hasRecovery := blockedRefsUnresolved(issue.BlockedBy, t.cfg.TerminalStates)
	blockedCauseUnrecorded := false
	if blocked, ok := state.Blocked[strings.TrimSpace(issue.ID)]; ok {
		hasRecovery = hasRecovery || blocked.HasRecovery || strings.TrimSpace(blocked.RecoveryReason) != ""
		blockedCauseUnrecorded = strings.EqualFold(strings.TrimSpace(blocked.Reason), corestaleness.ReasonBlockedCauseUnrecorded)
	}
	waitingOnHuman := false
	if t.deps != nil {
		waitingOnHuman = t.deps.ArtifactGateBlocksDispatch(issue)
	}
	return corestaleness.Item{
		ID:                     strings.TrimSpace(issue.ID),
		Identifier:             strings.TrimSpace(issue.Identifier),
		URL:                    strings.TrimSpace(issue.URL),
		Title:                  strings.TrimSpace(issue.Title),
		State:                  strings.TrimSpace(issue.State),
		EnteredAt:              enteredAt.UTC(),
		WaitingOnHuman:         waitingOnHuman,
		HasRecoveryPredicate:   hasRecovery,
		BlockedCauseUnrecorded: blockedCauseUnrecorded,
	}
}

func laneVisits(events []store.WorkflowPhaseEvent) []corestaleness.LaneVisit {
	visits := make([]corestaleness.LaneVisit, 0)
	seen := make(map[string]struct{})
	for _, event := range events {
		if event.PhaseType != store.WorkflowPhaseTypeLane || !strings.EqualFold(strings.TrimSpace(event.Status), "exited") || event.StartedAt.IsZero() || event.FinishedAt.IsZero() || !event.FinishedAt.After(event.StartedAt) {
			continue
		}
		key := normalizeState(event.PhaseName) + "\x00" + eventTimestampKey(event.StartedAt) + "\x00" + eventTimestampKey(event.FinishedAt)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		visits = append(visits, corestaleness.LaneVisit{State: strings.TrimSpace(event.PhaseName), EnteredAt: event.StartedAt.UTC(), ExitedAt: event.FinishedAt.UTC()})
	}
	return visits
}

func eventTimestampKey(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func completions(state *State) []corestaleness.Completion {
	out := make([]corestaleness.Completion, 0, len(state.WorkAttempts)+len(state.Completed)+len(state.MergeMergedAts))
	for _, attempt := range state.WorkAttempts {
		if attempt.TerminalState != string(store.WorkAttemptTerminalSuccess) || attempt.CompletedAt == nil || attempt.CompletedAt.IsZero() {
			continue
		}
		out = append(out, corestaleness.Completion{
			At:     attempt.CompletedAt.UTC(),
			Merged: strings.EqualFold(strings.TrimSpace(attempt.WorkerType), "merge"),
		})
	}
	for _, completed := range state.Completed {
		if completed.CompletedAt.IsZero() {
			continue
		}
		out = append(out, corestaleness.Completion{
			At:     completed.CompletedAt.UTC(),
			Merged: !completed.MergedAt.IsZero(),
		})
	}
	for _, mergedAt := range state.MergeMergedAts {
		if mergedAt.IsZero() {
			continue
		}
		out = append(out, corestaleness.Completion{At: mergedAt.UTC(), Merged: true})
	}
	return out
}

func decisions(items []telemetry.SchedulerDecision, issues map[string]connector.Issue, laneEntries map[string]time.Time) []corestaleness.Decision {
	out := make([]corestaleness.Decision, 0, len(items))
	for _, decision := range items {
		issue, _ := decisionIssue(decision, issues)
		laneEnteredAt := laneEntries[laneEntryKey(issue)]
		out = append(out, corestaleness.Decision{
			IssueID:       strings.TrimSpace(decision.IssueID),
			Identifier:    strings.TrimSpace(decision.Identifier),
			IssueURL:      strings.TrimSpace(decision.IssueURL),
			CurrentState:  strings.TrimSpace(issue.State),
			Closed:        issue.Closed,
			Merged:        pullRequestMerged(issue.PullRequest),
			Result:        strings.TrimSpace(decision.Result),
			Reason:        strings.TrimSpace(decision.Reason),
			Detail:        strings.TrimSpace(decision.WaitReason),
			At:            decision.DecisionAt.UTC(),
			LaneEnteredAt: laneEnteredAt.UTC(),
		})
	}
	return out
}

func decisionIssueIndex(state *State, candidates []connector.Issue) map[string]connector.Issue {
	issues := make(map[string]connector.Issue)
	if state == nil {
		return issues
	}
	for _, id := range sortedKeys(state.Blocked) {
		indexDecisionIssue(issues, state.Blocked[id].Issue)
	}
	for _, issue := range state.RetryIssues {
		indexDecisionIssue(issues, issue)
	}
	for _, issue := range state.RunningIssues {
		indexDecisionIssue(issues, issue)
	}
	for _, issue := range state.Pipeline {
		indexDecisionIssue(issues, issue)
	}
	for _, issue := range state.BoardIssues {
		indexDecisionIssue(issues, issue)
	}
	for _, issue := range candidates {
		indexDecisionIssue(issues, issue)
	}
	return issues
}

func indexDecisionIssue(issues map[string]connector.Issue, issue connector.Issue) {
	for _, key := range []string{
		decisionIssueIDKey(issue.ID),
		decisionIdentifierKey(issue.Identifier),
		decisionURLKey(issue.URL),
	} {
		if key != "" {
			issues[key] = issue
		}
	}
}

func decisionIssue(decision telemetry.SchedulerDecision, issues map[string]connector.Issue) (connector.Issue, bool) {
	for _, key := range []string{
		decisionIssueIDKey(decision.IssueID),
		decisionIdentifierKey(decision.Identifier),
		decisionURLKey(decision.IssueURL),
	} {
		if issue, ok := issues[key]; key != "" && ok {
			return issue, true
		}
	}
	return connector.Issue{}, false
}

func decisionIssueIDKey(value string) string {
	return decisionIssueKey("id:", value)
}

func decisionIdentifierKey(value string) string {
	return decisionIssueKey("identifier:", value)
}

func decisionURLKey(value string) string {
	return decisionIssueKey("url:", value)
}

func decisionIssueKey(prefix string, value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return prefix + value
	}
	return ""
}

func (t *Tracker) deliver(ctx context.Context, state *State, now time.Time) {
	if t.cfg.NewNotifier == nil || strings.TrimSpace(t.cfg.Delivery.WebhookURL) == "" {
		return
	}
	notifier, err := t.cfg.NewNotifier(t.cfg.Delivery)
	if err != nil {
		recordNotifierError(state, now, err)
		return
	}
	if notifier == nil {
		return
	}
	ids := sortedKeys(state.Warnings)
	attempted := 0
	for _, id := range ids {
		current := state.Warnings[id]
		if observability.Normalize(current.Warning.Class, observability.Staleness(current.Warning.WaitingOnHuman)) != observability.ClassFault {
			continue
		}
		if !current.DeliveredAt.IsZero() || !deliveryDue(current, now) {
			continue
		}
		if attempted >= deliveriesPerTick {
			break
		}
		attempted++
		current.DeliveryAttempts++
		current.LastDeliveryAttemptAt = now.UTC()
		err := notifier.Notify(ctx, current.Warning)
		if err != nil {
			current.DeliveryError = err.Error()
			if t.cfg.Logger != nil {
				t.cfg.Logger.Warn("deliver fleet staleness warning failed", "warning_id", id, "project_id", current.Warning.ProjectID, "error", err)
			}
		} else {
			current.DeliveredAt = now.UTC()
			current.DeliveryError = ""
			if current.Warning.WaitingOnHuman {
				t.recordReminder(ctx, state, current.Warning.ID, now)
			}
		}
		state.Warnings[id] = current
	}
}

func recordNotifierError(state *State, now time.Time, err error) {
	for id, current := range state.Warnings {
		if !current.DeliveredAt.IsZero() || !deliveryDue(current, now) {
			continue
		}
		current.DeliveryAttempts++
		current.LastDeliveryAttemptAt = now.UTC()
		current.DeliveryError = err.Error()
		state.Warnings[id] = current
	}
}

func deliveryDue(warning Warning, now time.Time) bool {
	if warning.LastDeliveryAttemptAt.IsZero() {
		return true
	}
	delay := deliveryRetryBase
	for attempt := 1; attempt < warning.DeliveryAttempts && delay < deliveryRetryMax; attempt++ {
		delay *= 2
	}
	if delay > deliveryRetryMax {
		delay = deliveryRetryMax
	}
	return !now.Before(warning.LastDeliveryAttemptAt.Add(delay))
}

func warningMessage(warning corestaleness.Warning) string {
	target := strings.TrimSpace(warning.Identifier)
	if target == "" {
		target = strings.TrimSpace(warning.IssueID)
	}
	if target == "" {
		target = strings.TrimSpace(warning.ProjectID)
	}
	return fmt.Sprintf("%s: %s (%s)", target, warning.Detail, warning.Reason)
}

func WarningSnapshots(values map[string]Warning) []telemetry.StalenessWarning {
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]telemetry.StalenessWarning, 0, len(ids))
	for _, id := range ids {
		value := values[id]
		if !value.Visible {
			continue
		}
		out = append(out, telemetry.StalenessWarning{
			ID:                    value.Warning.ID,
			Class:                 observability.Normalize(value.Warning.Class, observability.Staleness(value.Warning.WaitingOnHuman)),
			ProjectID:             value.Warning.ProjectID,
			Kind:                  value.Warning.Kind,
			IssueID:               value.Warning.IssueID,
			Identifier:            value.Warning.Identifier,
			IssueURL:              value.Warning.IssueURL,
			Title:                 value.Warning.Title,
			Lane:                  value.Warning.Lane,
			Reason:                value.Warning.Reason,
			Detail:                value.Warning.Detail,
			Since:                 value.Warning.Since,
			DetectedAt:            value.DetectedAt,
			LastObservedAt:        value.LastObservedAt,
			AgeSeconds:            value.Warning.AgeSeconds,
			ThresholdSeconds:      value.Warning.ThresholdSeconds,
			Count:                 value.Warning.Count,
			WaitingOnHuman:        value.Warning.WaitingOnHuman,
			HasRecoveryPredicate:  value.Warning.HasRecoveryPredicate,
			DeliveredAt:           timePointer(value.DeliveredAt),
			DeliveryAttempts:      value.DeliveryAttempts,
			LastDeliveryAttemptAt: timePointer(value.LastDeliveryAttemptAt),
			DeliveryError:         value.DeliveryError,
		})
	}
	return out
}

func laneEntryKey(issue connector.Issue) string {
	identity := issueIdentityKey(issue)
	lane := normalizeState(issue.State)
	if identity == "" || lane == "" {
		return ""
	}
	return identity + "\x00" + lane
}

func issueIdentityKey(issue connector.Issue) string {
	if value := strings.TrimSpace(issue.ID); value != "" {
		return "id:" + value
	}
	if value := strings.TrimSpace(issue.Identifier); value != "" {
		return "identifier:" + value
	}
	if value := strings.TrimSpace(issue.URL); value != "" {
		return "url:" + value
	}
	return ""
}

func laneFallbackAt(issue connector.Issue) time.Time {
	for _, candidate := range []*time.Time{issue.StageUpdatedAt, issue.UpdatedAt, issue.CreatedAt} {
		if candidate != nil && !candidate.IsZero() {
			return *candidate
		}
	}
	return time.Time{}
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

func stateIn(state string, states []string) bool {
	target := normalizeState(state)
	for _, candidate := range states {
		if normalizeState(candidate) == target {
			return true
		}
	}
	return false
}

func normalizeState(state string) string {
	return strings.ToLower(strings.TrimSpace(state))
}

func pullRequestMerged(pullRequest *connector.PullRequest) bool {
	return pullRequest != nil && strings.ToLower(strings.TrimSpace(pullRequest.State)) == "merged"
}

func authorizedIssues(issues []connector.Issue, authorization selector.Selector, ctx selector.Context) []connector.Issue {
	if !authorization.Configured() {
		return issues
	}
	out := make([]connector.Issue, 0, len(issues))
	for _, issue := range issues {
		if issueAuthorized(issue, authorization, ctx) {
			out = append(out, issue)
		}
	}
	return out
}

func issueAuthorized(issue connector.Issue, authorization selector.Selector, ctx selector.Context) bool {
	return !authorization.Configured() || selector.Match(issue, authorization, ctx)
}

type runtimeAuthorizer struct {
	authorization selector.Selector
	ctx           selector.Context
	byID          map[string]connector.Issue
	byIdentifier  map[string]connector.Issue
	byURL         map[string]connector.Issue
}

func newRuntimeAuthorizer(state *State) runtimeAuthorizer {
	authorizer := runtimeAuthorizer{
		authorization: state.Authorization,
		ctx:           state.SelectorContext,
		byID:          map[string]connector.Issue{},
		byIdentifier:  map[string]connector.Issue{},
		byURL:         map[string]connector.Issue{},
	}
	for _, issue := range state.BoardIssues {
		authorizer.add(issue)
	}
	for _, issue := range state.Pipeline {
		authorizer.add(issue)
	}
	for _, issue := range state.RetryIssues {
		authorizer.add(issue)
	}
	for _, issue := range state.RunningIssues {
		authorizer.add(issue)
	}
	for _, id := range sortedKeys(state.Blocked) {
		authorizer.add(state.Blocked[id].Issue)
	}
	for _, completed := range state.Completed {
		authorizer.add(completed.Issue)
	}
	return authorizer
}

func (a runtimeAuthorizer) add(issue connector.Issue) {
	if id := strings.TrimSpace(issue.ID); id != "" {
		if _, exists := a.byID[id]; !exists {
			a.byID[id] = issue
		}
	}
	if identifier := strings.TrimSpace(issue.Identifier); identifier != "" {
		if _, exists := a.byIdentifier[identifier]; !exists {
			a.byIdentifier[identifier] = issue
		}
	}
	if issueURL := strings.TrimSpace(issue.URL); issueURL != "" {
		if _, exists := a.byURL[issueURL]; !exists {
			a.byURL[issueURL] = issue
		}
	}
}

func (a runtimeAuthorizer) authorized(issue connector.Issue) bool {
	if !a.authorization.Configured() {
		return true
	}
	if current, ok := a.byID[strings.TrimSpace(issue.ID)]; ok {
		issue = current
	} else if current, ok := a.byIdentifier[strings.TrimSpace(issue.Identifier)]; ok {
		issue = current
	} else if current, ok := a.byURL[strings.TrimSpace(issue.URL)]; ok {
		issue = current
	}
	return issueAuthorized(issue, a.authorization, a.ctx)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func timePointer(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	copyValue := value.UTC()
	return &copyValue
}
