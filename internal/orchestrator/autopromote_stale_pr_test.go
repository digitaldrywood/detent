package orchestrator

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
)

func TestTickReconcilesStaleTodoLinkedPullRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	ready := autoPromoteTickIssue("issue-ready-todo", []string{"bug"}, &connector.PullRequest{
		Number:                 36,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/36",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	ready.State = "Todo"
	ready.Identifier = "digitaldrywood/creswoodcorners-phone#33"
	conflicting := autoPromoteTickIssue("issue-conflicting-todo", []string{"bug"}, &connector.PullRequest{
		Number:         38,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/38",
		State:          "OPEN",
		MergeableState: "DIRTY",
		CIStatus:       "success",
	})
	conflicting.State = "Todo"
	conflicting.Identifier = "digitaldrywood/creswoodcorners-phone#32"
	unresolved := autoPromoteTickIssue("issue-unresolved-todo", []string{"bug"}, &connector.PullRequest{
		Number:                 39,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/39",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
		UnresolvedReviewThreads: []connector.PullRequestReviewThread{{
			Path: "internal/orchestrator/autopromote_tick.go",
			Line: 976,
		}},
	})
	unresolved.State = "Todo"
	unresolved.Identifier = "digitaldrywood/creswoodcorners-phone#34"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{ready, conflicting, unresolved}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{
		{issueID: "issue-ready-todo", state: "Merging"},
		{issueID: "issue-conflicting-todo", state: "Rework"},
		{issueID: "issue-unresolved-todo", state: "Rework"},
	}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if want := []string{"issue-ready-todo", "issue-conflicting-todo", "issue-unresolved-todo"}; !reflect.DeepEqual(tracker.reviewThreadHydrations, want) {
		t.Fatalf("review thread hydrations = %#v, want %#v", tracker.reviewThreadHydrations, want)
	}
	if len(tracker.comments) != 3 {
		t.Fatalf("comments = %#v, want stale todo reconciliation comments", tracker.comments)
	}
	wantComments := map[string][]string{
		"issue-ready-todo": {
			"Auto-promoted this issue from Todo to Merging.",
			"reason: ready",
			"https://github.test/digitaldrywood/creswoodcorners-phone/pull/36",
		},
		"issue-conflicting-todo": {
			"Auto-promote routed this issue from Todo to Rework: linked PR has merge conflicts.",
			"reason: merge_conflicts",
			"mergeable_state: dirty",
			"https://github.test/digitaldrywood/creswoodcorners-phone/pull/38",
		},
		"issue-unresolved-todo": {
			"Auto-promote routed this issue from Todo to Rework: linked PR has 1 unresolved review thread.",
			"reason: unresolved_review_threads",
			"unresolved_review_threads: 1",
			"first_unresolved_review_thread: internal/orchestrator/autopromote_tick.go:976",
			"https://github.test/digitaldrywood/creswoodcorners-phone/pull/39",
		},
	}
	for _, comment := range tracker.comments {
		for _, fragment := range wantComments[comment.issueID] {
			if !strings.Contains(comment.body, fragment) {
				t.Fatalf("comment for %s = %q, missing %q", comment.issueID, comment.body, fragment)
			}
		}
	}
	for _, fragment := range []string{
		"stale_todo_pr_reconciled",
		"reason=ready",
		"reason=merge_conflicts",
		"reason=unresolved_review_threads",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
}

func TestStaleTodoPullRequestDecisionRoutesUnresolvedThreadsWhenDisabled(t *testing.T) {
	t.Parallel()

	decision := staleTodoPullRequestDecision(
		connector.Issue{},
		AutoPromoteSummary{UnresolvedReviewThreads: []connector.PullRequestReviewThread{{Path: "main.go", Line: 10}}},
		AutoPromoteConfig{Gate: gate.Config{Kind: gate.KindCommand}},
		time.Time{},
	)
	if decision.Action != AutoPromoteActionRework || decision.Reason != AutoPromoteReasonUnresolvedReviewThreads {
		t.Fatalf("decision = %#v, want unresolved review thread rework", decision)
	}
}

func TestTickReconcilesStaleTodoMergedPullRequestToDone(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 7, 15, 0, 0, 0, time.UTC)
	mergedAt := now.Add(-5 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-pyroapex-1462", []string{"bug"}, &connector.PullRequest{
		Number:   1471,
		URL:      "https://github.test/digitaldrywood/pyroapex/pull/1471",
		State:    "MERGED",
		CIStatus: "success",
		MergedAt: &mergedAt,
	})
	issue.State = "Todo"
	issue.Identifier = "digitaldrywood/pyroapex#1462"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	attempts := &recordingWorkAttemptStore{}
	recorder := &autoPromoteWorkflowMetricsRecorder{}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:             cfg,
		workflowMetrics: recorder,
		connector:       tracker,
		workAttempts:    attempts,
		logger:          slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	write := orch.laneWrites[issue.ID]
	if !write.WrittenAt.Equal(mergedAt) {
		t.Fatalf("delivery=%s, want forge %s", write.WrittenAt, mergedAt)
	}
	found := false
	for _, phase := range recorder.snapshot() {
		if phase.PhaseName == "Done" {
			metadata, ok := workflowLaneMetadataFromJSON(phase.MetadataJSON)
			if !ok || metadata.DeliveryTimeSource != "forge_merged_at" || metadata.PullRequest == nil || metadata.PullRequest.MergedAt == nil || !metadata.PullRequest.MergedAt.Equal(mergedAt) || !phase.StartedAt.Equal(mergedAt) {
				t.Fatalf("forge delivery phase=%#v", phase)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("forge delivery phase missing")
	}
	terminal := cloneIssue(issue)
	terminal.State = "Done"
	terminal.StageUpdatedAt = &now
	if got := terminalCompletedAt(terminal, cfg.TerminalStates, now); !got.Equal(mergedAt) {
		t.Fatalf("terminal time=%s, want forge %s", got, mergedAt)
	}
	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Done"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one merged PR reconciliation comment", tracker.comments)
	}
	for _, fragment := range []string{
		"Reconciled this issue from Todo to Done because its linked PR is already merged.",
		"reason: pull_request_merged",
		"https://github.test/digitaldrywood/pyroapex/pull/1471",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
		}
	}
	if strings.Contains(logs.String(), "skip_reason=duplicate_pull_request_work") {
		t.Fatalf("logs %q contain duplicate_pull_request_work skip", logs.String())
	}
	for _, decision := range attempts.decisions {
		if decision.IssueID == issue.ID && decision.Reason == dispatchSkipDuplicatePullRequest {
			t.Fatalf("scheduler decision = %#v, want merged PR reconciliation instead of duplicate skip", decision)
		}
	}
}

func TestTickParksStaleTodoMergedPullRequestWhenHydrationUnavailable(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 7, 15, 5, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-pyroapex-merged-stale", []string{"bug"}, &connector.PullRequest{
		Number:                  1472,
		URL:                     "https://github.test/digitaldrywood/pyroapex/pull/1472",
		State:                   "MERGED",
		CIStatus:                "success",
		HydrationDegradedReason: connector.PullRequestHydrationReasonStaleCachedPullData,
	})
	issue.State = "Todo"
	issue.Identifier = "digitaldrywood/pyroapex#1464"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Human Review"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one hydration reconciliation comment", tracker.comments)
	}
	for _, fragment := range []string{
		"Reconciled this issue from Todo to Human Review because linked PR status hydration is unavailable.",
		"reason: pull_request_hydration_unavailable",
		"pull_request_hydration_degraded_reason: stale_cached_pull_request",
		"https://github.test/digitaldrywood/pyroapex/pull/1472",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
		}
	}
	for _, fragment := range []string{
		"reason=pull_request_hydration_unavailable",
		"pull_request_hydration_degraded_reason=stale_cached_pull_request",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
}

func TestTickReconcilesStaleTodoMergedPullRequestWithFailedChecksToRework(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 7, 15, 10, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-pyroapex-1463", []string{"bug"}, &connector.PullRequest{
		Number:   1470,
		URL:      "https://github.test/digitaldrywood/pyroapex/pull/1470",
		State:    "MERGED",
		CIStatus: "fail",
		RequiredCheckFailures: []connector.PullRequestCheck{{
			Name:       "Tier-1 Race Tests",
			Status:     "completed",
			Conclusion: "failure",
		}},
	})
	issue.State = "Todo"
	issue.Identifier = "digitaldrywood/pyroapex#1463"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	attempts := &recordingWorkAttemptStore{}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:          cfg,
		connector:    tracker,
		workAttempts: attempts,
		logger:       slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Rework"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one failed merged PR reconciliation comment", tracker.comments)
	}
	for _, fragment := range []string{
		"Reconciled this issue from Todo to Rework because its merged linked PR has failing CI evidence.",
		"reason: ci_not_green",
		"ci_status: fail",
		"failed_checks: Tier-1 Race Tests",
		"https://github.test/digitaldrywood/pyroapex/pull/1470",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
		}
	}
	if strings.Contains(logs.String(), "skip_reason=duplicate_pull_request_work") {
		t.Fatalf("logs %q contain duplicate_pull_request_work skip", logs.String())
	}
	for _, decision := range attempts.decisions {
		if decision.IssueID == issue.ID && decision.Reason == dispatchSkipDuplicatePullRequest {
			t.Fatalf("scheduler decision = %#v, want failed merged PR reconciliation instead of duplicate skip", decision)
		}
	}
}

func TestAutoPromoteFailedChecksIgnoreCancelledAndSkippedArtifacts(t *testing.T) {
	t.Parallel()

	pullRequest := &connector.PullRequest{
		SlowChecks: []connector.PullRequestCheck{
			{Name: "Cancelled coverage", Conclusion: "cancelled"},
			{Name: "Skipped label gate", Conclusion: "skipped"},
			{Name: "Neutral snapshot", Conclusion: "neutral"},
		},
		RequiredCheckFailures: []connector.PullRequestCheck{
			{Name: "Checks", Conclusion: "failure"},
			{Name: "Canceled spelling", Conclusion: "canceled"},
		},
	}

	want := []string{"Neutral snapshot", "Checks"}
	if got := autoPromoteFailedChecksFromPullRequest(pullRequest); !reflect.DeepEqual(got, want) {
		t.Fatalf("autoPromoteFailedChecksFromPullRequest() = %#v, want %#v", got, want)
	}
}

func TestTickReconcilesStaleTodoHydratesWorkpadBlockerBeforePromotion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 6, 16, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
			Gate:          gate.Config{Kind: gate.KindCommand, RequireAutomatedReview: new(false)},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-stale-todo-workpad-blocker", []string{"bug"}, &connector.PullRequest{
		Number:                 180,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/180",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.State = "Todo"
	issue.Identifier = "digitaldrywood/creswoodcorners-phone#175"
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				AuthorAuthorized: true, Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Approve copying the assets\n```",
			}},
		},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Blocked"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if got, want := tracker.fetchComments, []string{issue.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FetchIssueComments issue IDs = %#v, want %#v", got, want)
	}
	if len(state.Blocked) != 0 {
		t.Fatal("prose-only blocker created a human hold")
	}
}

func TestTickDoesNotReconcileActiveTodoPullRequests(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 13, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	running := autoPromoteTickIssue("issue-running-todo-pr", []string{"bug"}, &connector.PullRequest{
		Number:                 40,
		URL:                    "https://github.test/digitaldrywood/detent/pull/40",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	running.State = "Todo"
	claimed := autoPromoteTickIssue("issue-claimed-todo-pr", []string{"bug"}, &connector.PullRequest{
		Number:                 41,
		URL:                    "https://github.test/digitaldrywood/detent/pull/41",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	claimed.State = "Todo"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{running, claimed}}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	state := newState(cfg)
	state.Running[running.ID] = Running{Issue: cloneIssue(running), StartedAt: now.Add(-time.Minute)}
	state.Claimed[running.ID] = Claimed{Issue: cloneIssue(running), ClaimedAt: now.Add(-time.Minute)}
	state.Claimed[claimed.ID] = Claimed{Issue: cloneIssue(claimed), ClaimedAt: now.Add(-time.Minute)}

	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none for active Todo PRs", tracker.updates)
	}
	if len(tracker.comments) != 0 {
		t.Fatalf("comments = %#v, want none for active Todo PRs", tracker.comments)
	}
	if _, ok := state.Running[running.ID]; !ok {
		t.Fatalf("Running[%q] missing after stale Todo PR reconciliation", running.ID)
	}
	if _, ok := state.Claimed[running.ID]; !ok {
		t.Fatalf("Claimed[%q] missing after stale Todo PR reconciliation", running.ID)
	}
	if _, ok := state.Claimed[claimed.ID]; !ok {
		t.Fatalf("Claimed[%q] missing after stale Todo PR reconciliation", claimed.ID)
	}
}
