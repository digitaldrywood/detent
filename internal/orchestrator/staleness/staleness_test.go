package staleness

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/observability"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/selector"
	corestaleness "github.com/digitaldrywood/detent/internal/staleness"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

type recordingDeps struct {
	events []telemetry.ActivityEvent
}

func (d *recordingDeps) IssueDispatchable(connector.Issue, time.Time) bool {
	return false
}

func (d *recordingDeps) CurrentBlockedHumanIntent(context.Context, connector.Issue) bool {
	return false
}

func (d *recordingDeps) IssueWorkflowTimelineEvents(context.Context, connector.Issue) []store.WorkflowPhaseEvent {
	return nil
}

func (d *recordingDeps) ArtifactGateBlocksDispatch(connector.Issue) bool {
	return false
}

func (d *recordingDeps) RecordEvent(event telemetry.ActivityEvent) {
	d.events = append(d.events, event)
}

func newTestState(auth selector.Selector) State {
	return State{
		Warnings:      map[string]Warning{},
		Reminders:     map[string]time.Time{},
		Authorization: auth,
		Blocked:       map[string]BlockedItem{},
		LaneEntries:   map[string]time.Time{},
	}
}

func TestRefreshStalenessWarningsRecordsDiagnosticWithoutDelivery(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)
	enteredAt := now.Add(-3 * time.Hour)
	issue := connector.Issue{
		ID:             "issue-1574",
		Identifier:     "digitaldrywood/detent#1574",
		State:          "Merging",
		StageUpdatedAt: &enteredAt,
	}
	deliveries := 0
	deps := &recordingDeps{}
	tracker := New(Config{
		ProjectID: "detent",
		Staleness: corestaleness.Config{
			Enabled: true,
			Lanes: []corestaleness.LaneThreshold{{
				State:     "Merging",
				Threshold: 2 * time.Hour,
			}},
		},
		Delivery: corestaleness.DeliveryConfig{
			WebhookURL: "https://example.test/warnings",
		},
		NewNotifier: func(corestaleness.DeliveryConfig) (corestaleness.Notifier, error) {
			return stalenessNotifierFunc(func(context.Context, corestaleness.Warning) error {
				deliveries++
				return nil
			}), nil
		},
	}, deps)
	state := newTestState(selector.Selector{})
	state.BoardIssues = []connector.Issue{issue}
	state.LaneEntryIssues = []connector.Issue{issue}
	state.LaneEntries[laneEntryKey(issue)] = enteredAt

	tracker.Refresh(t.Context(), &state, nil, now)
	tracker.Refresh(t.Context(), &state, nil, now.Add(time.Minute))

	if len(state.Warnings) != 1 {
		t.Fatalf("staleness warnings = %#v, want one active warning", state.Warnings)
	}
	if deliveries != 0 {
		t.Fatalf("webhook deliveries = %d, want 0", deliveries)
	}
	events := 0
	for _, event := range deps.events {
		if event.Event == "fleet_observability_condition" {
			events++
		}
	}
	if events != 1 {
		t.Fatalf("fleet_observability_condition events = %d, want 1", events)
	}
}

func TestRefreshStalenessWarningLifecycle(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		run  func(*testing.T, *Tracker, *State, store.StalenessWarningStore)
	}{
		{
			name: "human review age remains visible as a review queue condition",
			run: func(t *testing.T, tracker *Tracker, state *State, _ store.StalenessWarningStore) {
				enteredAt := now.Add(-4 * time.Hour)
				issue := connector.Issue{ID: "issue-human", Identifier: "corp#74", State: "Human Review"}
				state.BoardIssues = []connector.Issue{issue}
				state.LaneEntryIssues = []connector.Issue{issue}
				state.LaneEntries[laneEntryKey(issue)] = enteredAt

				tracker.Refresh(t.Context(), state, nil, now)
				if len(state.Warnings) != 1 {
					t.Fatalf("first refresh warnings = %#v, want one reminder", state.Warnings)
				}
				tracker.Refresh(t.Context(), state, nil, now.Add(time.Minute))
				if len(state.Warnings) != 1 {
					t.Fatalf("second refresh warnings = %#v, want one diagnostic condition", state.Warnings)
				}
				tracker.Refresh(t.Context(), state, nil, now.Add(2*time.Hour))
				if len(state.Warnings) != 1 {
					t.Fatalf("aged refresh warnings = %#v, want one diagnostic condition", state.Warnings)
				}
				for _, warning := range state.Warnings {
					if warning.Warning.Class != observability.ClassReviewQueue || !warning.DeliveredAt.IsZero() || warning.DeliveryAttempts != 0 {
						t.Fatalf("review queue condition = %#v, want undelivered review queue class", warning)
					}
				}
			},
		},
		{
			name: "human review condition survives a sparse refresh cadence",
			run: func(t *testing.T, tracker *Tracker, state *State, _ store.StalenessWarningStore) {
				enteredAt := now.Add(-4 * time.Hour)
				issue := connector.Issue{ID: "issue-human", Identifier: "corp#74", State: "Human Review"}
				state.BoardIssues = []connector.Issue{issue}
				state.LaneEntryIssues = []connector.Issue{issue}
				state.LaneEntries[laneEntryKey(issue)] = enteredAt

				tracker.Refresh(t.Context(), state, nil, now)
				tracker.Refresh(t.Context(), state, nil, now.Add(2*time.Hour))
				if len(state.Warnings) != 1 {
					t.Fatalf("aged refresh warnings = %#v, want one diagnostic condition", state.Warnings)
				}
			},
		},
		{
			name: "acknowledgement survives recompute and clears on lane reentry",
			run: func(t *testing.T, tracker *Tracker, state *State, backend store.StalenessWarningStore) {
				firstEntry := now.Add(-4 * time.Hour)
				issue := connector.Issue{ID: "issue-ack", Identifier: "detent#1926", State: "Merging"}
				state.BoardIssues = []connector.Issue{issue}
				state.LaneEntryIssues = []connector.Issue{issue}
				key := laneEntryKey(issue)
				state.LaneEntries[key] = firstEntry

				tracker.Refresh(t.Context(), state, nil, now)
				if len(state.Warnings) != 1 {
					t.Fatalf("first refresh warnings = %#v, want one", state.Warnings)
				}
				var warningID string
				for id := range state.Warnings {
					warningID = id
				}
				if err := backend.AcknowledgeStalenessWarning(t.Context(), "detent", warningID, now); err != nil {
					t.Fatalf("AcknowledgeStalenessWarning() error = %v", err)
				}
				tracker.Refresh(t.Context(), state, nil, now.Add(time.Minute))
				if len(state.Warnings) != 0 {
					t.Fatalf("acknowledged warnings = %#v, want none", state.Warnings)
				}

				state.LaneEntries[key] = now.Add(-3 * time.Hour)
				tracker.Refresh(t.Context(), state, nil, now.Add(time.Minute))
				if len(state.Warnings) != 1 {
					t.Fatalf("new-entry warnings = %#v, want new condition", state.Warnings)
				}
				if _, exists := state.Warnings[warningID]; exists {
					t.Fatalf("new lane entry reused acknowledged warning ID %q", warningID)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var backend store.StalenessWarningStore = &stalenessReminderRecorder{}
			tracker := New(Config{
				ProjectID: "detent",
				Staleness: corestaleness.Config{
					Enabled:        true,
					HumanGateRearm: 2 * time.Hour,
					Lanes: []corestaleness.LaneThreshold{
						{State: "Human Review", Threshold: 2 * time.Hour, HumanGate: true},
						{State: "Merging", Threshold: 2 * time.Hour},
					},
				},
				Store: backend,
			}, nil)
			state := newTestState(selector.Selector{})
			tt.run(t, tracker, &state, backend)
		})
	}
}

func TestDeliverStalenessWarningsBoundsWorkPerTick(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)
	deliveries := 0
	tracker := New(Config{
		ProjectID: "detent",
		Staleness: corestaleness.Config{
			Enabled: true,
			Lanes: []corestaleness.LaneThreshold{{
				State:     "Merging",
				Threshold: time.Hour,
			}},
		},
		Delivery: corestaleness.DeliveryConfig{
			WebhookURL: "https://example.test/warnings",
		},
		NewNotifier: func(corestaleness.DeliveryConfig) (corestaleness.Notifier, error) {
			return stalenessNotifierFunc(func(context.Context, corestaleness.Warning) error {
				deliveries++
				return nil
			}), nil
		},
	}, nil)
	state := newTestState(selector.Selector{})
	for _, id := range []string{"issue-a", "issue-b"} {
		state.Warnings[id] = Warning{
			Warning:    corestaleness.Warning{ID: id, Class: observability.ClassFault, IssueID: id},
			DetectedAt: now,
			Visible:    true,
		}
	}

	tracker.deliver(t.Context(), &state, now)
	if deliveries != 1 {
		t.Fatalf("first tick webhook deliveries = %d, want 1", deliveries)
	}
	tracker.deliver(t.Context(), &state, now.Add(time.Minute))
	if deliveries != 2 {
		t.Fatalf("second tick webhook deliveries = %d, want 2", deliveries)
	}
}

func TestHumanGateConditionNeverDelivers(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	backend := &stalenessReminderRecorder{}
	attempts := 0
	tracker := New(Config{
		ProjectID: "detent",
		Staleness: corestaleness.Config{
			Enabled:        true,
			HumanGateRearm: 24 * time.Hour,
			Lanes:          []corestaleness.LaneThreshold{{State: "Human Review", Threshold: time.Hour, HumanGate: true}},
		},
		Delivery: corestaleness.DeliveryConfig{
			WebhookURL: "https://example.test/warnings",
		},
		Store: backend,
		NewNotifier: func(corestaleness.DeliveryConfig) (corestaleness.Notifier, error) {
			return stalenessNotifierFunc(func(context.Context, corestaleness.Warning) error {
				attempts++
				return nil
			}), nil
		},
	}, nil)
	state := newTestState(selector.Selector{})
	issue := connector.Issue{ID: "issue-human", Identifier: "corp#74", State: "Human Review"}
	state.BoardIssues = []connector.Issue{issue}
	state.LaneEntryIssues = []connector.Issue{issue}
	state.LaneEntries[laneEntryKey(issue)] = now.Add(-2 * time.Hour)

	tracker.Refresh(t.Context(), &state, nil, now)
	states, err := backend.ListStalenessWarningStates(t.Context(), "detent")
	if err != nil {
		t.Fatalf("ListStalenessWarningStates() error = %v", err)
	}
	if len(states) != 0 {
		t.Fatalf("warning states after failed delivery = %#v, want no reminder marker", states)
	}
	tracker.Refresh(t.Context(), &state, nil, now.Add(deliveryRetryBase))
	if attempts != 0 {
		t.Fatalf("webhook attempts = %d, want none", attempts)
	}
	states, err = backend.ListStalenessWarningStates(t.Context(), "detent")
	if err != nil {
		t.Fatalf("ListStalenessWarningStates() after success error = %v", err)
	}
	if len(states) != 0 {
		t.Fatalf("warning states after diagnostic refresh = %#v, want none", states)
	}
}

func TestQueuedHumanGateConditionsNeverDeliver(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	delivered := []string{}
	tracker := New(Config{
		ProjectID: "detent",
		Staleness: corestaleness.Config{
			Enabled:        true,
			HumanGateRearm: 24 * time.Hour,
			Lanes:          []corestaleness.LaneThreshold{{State: "Human Review", Threshold: time.Hour, HumanGate: true}},
		},
		Delivery: corestaleness.DeliveryConfig{
			WebhookURL: "https://example.test/warnings",
		},
		NewNotifier: func(corestaleness.DeliveryConfig) (corestaleness.Notifier, error) {
			return stalenessNotifierFunc(func(_ context.Context, warning corestaleness.Warning) error {
				delivered = append(delivered, warning.IssueID)
				return nil
			}), nil
		},
	}, nil)
	state := newTestState(selector.Selector{})
	for _, id := range []string{"issue-a", "issue-b"} {
		issue := connector.Issue{ID: id, Identifier: id, State: "Human Review"}
		state.BoardIssues = append(state.BoardIssues, issue)
		state.LaneEntryIssues = append(state.LaneEntryIssues, issue)
		state.LaneEntries[laneEntryKey(issue)] = now.Add(-2 * time.Hour)
	}

	tracker.Refresh(t.Context(), &state, nil, now)
	tracker.Refresh(t.Context(), &state, nil, now.Add(time.Minute))
	if len(delivered) != 0 {
		t.Fatalf("delivered warnings = %v, want none", delivered)
	}
	if len(state.Warnings) != 2 {
		t.Fatalf("diagnostic conditions = %#v, want both review queue items", state.Warnings)
	}
}

func TestRefreshStalenessWarningsAppliesAuthorizationPolicy(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 15, 0, 0, 0, time.UTC)
	enteredAt := now.Add(-72 * time.Hour)
	issue := func(id string, authorized bool) connector.Issue {
		labels := []string{"bug"}
		if authorized {
			labels = append(labels, "detent:operator")
		}
		return connector.Issue{
			ID:             id,
			Identifier:     "example-org/example-project#" + id,
			State:          "Blocked",
			Labels:         labels,
			StageUpdatedAt: &enteredAt,
		}
	}
	tests := []struct {
		name      string
		issues    []connector.Issue
		decisions []telemetry.SchedulerDecision
		want      map[string]string
	}{
		{
			name:   "out of scope lane aging is omitted",
			issues: []connector.Issue{issue("1898", false)},
			want:   map[string]string{},
		},
		{
			name:   "authorization boundary warning survives",
			issues: []connector.Issue{issue("2267", false)},
			decisions: []telemetry.SchedulerDecision{
				{IssueID: "2267", Identifier: "example-org/example-project#2267", Result: "skipped", Reason: scheduler.DecisionReasonAuthorizationSelectorDeclined, DecisionAt: now.Add(-time.Hour)},
				{IssueID: "2267", Identifier: "example-org/example-project#2267", Result: "skipped", Reason: scheduler.DecisionReasonAuthorizationSelectorDeclined, DecisionAt: now.Add(-30 * time.Minute)},
			},
			want: map[string]string{"example-org/example-project#2267": corestaleness.KindRepeatedDecision},
		},
		{
			name: "count includes actionable and authorization boundary warnings only",
			issues: []connector.Issue{
				issue("1898", false),
				issue("2200", false),
				issue("2094", false),
				issue("2271", false),
				issue("2274", false),
				issue("1967", true),
				issue("2267", false),
			},
			decisions: []telemetry.SchedulerDecision{
				{IssueID: "2267", Identifier: "example-org/example-project#2267", Result: "skipped", Reason: scheduler.DecisionReasonAuthorizationSelectorDeclined, DecisionAt: now.Add(-time.Hour)},
				{IssueID: "2267", Identifier: "example-org/example-project#2267", Result: "skipped", Reason: scheduler.DecisionReasonAuthorizationSelectorDeclined, DecisionAt: now.Add(-30 * time.Minute)},
			},
			want: map[string]string{
				"example-org/example-project#2267": corestaleness.KindRepeatedDecision,
				"example-org/example-project#1967": corestaleness.KindLaneAging,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			auth := selector.Selector{Labels: selector.Labels{Include: []string{"detent:operator"}}}
			tracker := New(Config{
				ProjectID:     "example-project",
				Authorization: auth,
				Staleness: corestaleness.Config{
					Enabled:                true,
					Lanes:                  []corestaleness.LaneThreshold{{State: "Blocked", Threshold: 48 * time.Hour}},
					RepeatedDecisionCount:  2,
					RepeatedDecisionWindow: 24 * time.Hour,
				},
			}, nil)
			state := newTestState(auth)
			state.BoardIssues = tt.issues
			state.LaneEntryIssues = tt.issues
			state.SchedulerDecisions = tt.decisions
			for _, current := range tt.issues {
				state.LaneEntries[laneEntryKey(current)] = enteredAt
			}

			tracker.Refresh(t.Context(), &state, nil, now)

			got := make(map[string]string, len(state.Warnings))
			for _, warning := range state.Warnings {
				got[warning.Warning.Identifier] = warning.Warning.Kind
			}
			if !maps.Equal(got, tt.want) {
				t.Fatalf("warnings = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestStalenessDecisionsCarryCurrentIssueState(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 30, 15, 0, 0, 0, time.UTC)
	state := State{
		BoardIssues: []connector.Issue{
			{
				ID:     "issue-closed",
				State:  "Done",
				Closed: true,
			},
			{
				ID:    "issue-merged",
				State: "Merging",
				PullRequest: &connector.PullRequest{
					State: "MERGED",
				},
			},
		},
		Completed: []CompletedItem{
			{
				Issue: connector.Issue{
					ID:    "issue-stale-completed",
					State: "Human Review",
				},
			},
		},
	}
	input := []telemetry.SchedulerDecision{
		{IssueID: "issue-closed", Result: "skipped", Reason: "merge_slot_revoked", DecisionAt: now},
		{IssueID: "issue-merged", Reason: "merge_slot_revoked", DecisionAt: now},
		{IssueID: "issue-stale-completed", Reason: "merge_slot_revoked", DecisionAt: now},
		{IssueID: "issue-gone", Reason: "merge_slot_revoked", DecisionAt: now},
	}

	got := decisions(input, decisionIssueIndex(&state, nil), state.LaneEntries)
	if len(got) != len(input) {
		t.Fatalf("decisions() = %#v, want %d decisions", got, len(input))
	}
	if got[0].CurrentState != "Done" || !got[0].Closed {
		t.Fatalf("closed decision = %#v, want current Done and closed", got[0])
	}
	if got[0].Result != "skipped" {
		t.Fatalf("closed decision result = %q, want skipped", got[0].Result)
	}
	if got[1].CurrentState != "Merging" || !got[1].Merged {
		t.Fatalf("merged decision = %#v, want current Merging and merged", got[1])
	}
	for _, index := range []int{2, 3} {
		if got[index].CurrentState != "" || got[index].Closed || got[index].Merged {
			t.Fatalf("historical decision = %#v, want no current item state", got[index])
		}
	}
}

type stalenessNotifierFunc func(context.Context, corestaleness.Warning) error

func (fn stalenessNotifierFunc) Notify(ctx context.Context, warning corestaleness.Warning) error {
	return fn(ctx, warning)
}

type stalenessReminderRecorder struct {
	store.StalenessWarningStore
	states []store.StalenessWarningState
}

func (r *stalenessReminderRecorder) ListStalenessWarningStates(ctx context.Context, _ string) ([]store.StalenessWarningState, error) {
	return slices.Clone(r.states), ctx.Err()
}

func (r *stalenessReminderRecorder) ReconcileStalenessWarningStates(ctx context.Context, projectID string, _ []string, _, _ time.Time) ([]store.StalenessWarningState, error) {
	return r.ListStalenessWarningStates(ctx, projectID)
}

func (r *stalenessReminderRecorder) AcknowledgeStalenessWarning(ctx context.Context, projectID, warningID string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for index := range r.states {
		if r.states[index].ProjectID == projectID && r.states[index].WarningID == warningID {
			if r.states[index].AcknowledgedAt == nil {
				r.states[index].AcknowledgedAt = &at
			}
			r.states[index].LastSeenAt = &at
			return nil
		}
	}
	r.states = append(r.states, store.StalenessWarningState{ProjectID: projectID, WarningID: warningID, AcknowledgedAt: &at, LastSeenAt: &at})
	return nil
}

func (r *stalenessReminderRecorder) RecordStalenessWarningReminder(ctx context.Context, projectID, warningID string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.states = append(r.states, store.StalenessWarningState{ProjectID: projectID, WarningID: warningID, RemindedAt: &at})
	return nil
}
