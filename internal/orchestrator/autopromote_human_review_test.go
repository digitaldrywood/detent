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
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func TestTickAutoPromoteHumanReviewIssues(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 12, 14, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	recentReview := now.Add(-30 * time.Second)

	tests := []struct {
		name                 string
		cfg                  AutoPromoteConfig
		issue                connector.Issue
		wantUpdates          []autoPromoteTickUpdate
		wantCommentFragments []string
		wantLogFragments     []string
		rejectLogFragments   []string
	}{
		{
			name: "promotes ready issue to merging",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-ready", []string{"bug"}, &connector.PullRequest{
				Number:                 42,
				URL:                    "https://github.test/digitaldrywood/detent/pull/42",
				State:                  "OPEN",
				CIStatus:               "success",
				CodexReviewState:       "COMMENTED",
				CodexReviewSubmittedAt: &oldReview,
			}),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "issue-ready",
				state:   "Merging",
			}},
			wantCommentFragments: []string{
				"Auto-promoted this issue from Human Review to Merging.",
				"reason: ready",
				"https://github.test/digitaldrywood/detent/pull/42",
			},
		},
		{
			name: "promotes pre-existing linked pull request with arbitrary branch",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: func() connector.Issue {
				issue := autoPromoteTickIssue("I_74", []string{"bug"}, &connector.PullRequest{
					Number:                 186,
					URL:                    "https://github.com/gopherguides/corp/pull/186",
					BranchName:             "claude/add-object-lifecycle-module-i6pKl",
					State:                  "OPEN",
					MergeableState:         "clean",
					CIStatus:               "success",
					CodexReviewState:       "COMMENTED",
					CodexReviewSubmittedAt: &oldReview,
				})
				issue.Identifier = "gopherguides/corp#74"
				issue.PRRepository = "gopherguides/corp"
				return issue
			}(),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "I_74",
				state:   "Merging",
			}},
			wantCommentFragments: []string{
				"Auto-promoted this issue from Human Review to Merging.",
				"reason: ready",
				"https://github.com/gopherguides/corp/pull/186",
			},
			rejectLogFragments: []string{
				"reason=missing_pull_request",
			},
		},
		{
			name: "linked pull request without required automated review waits for review",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-linked-missing-review", []string{"bug"}, &connector.PullRequest{
				Number:     390,
				URL:        "https://github.test/digitaldrywood/detent/pull/390",
				BranchName: "detent/detent-digitaldrywood_detent_387-29d3e4765f21",
				State:      "OPEN",
				CIStatus:   "pass",
			}),
			wantLogFragments: []string{
				"reason=automated_review_missing",
			},
			rejectLogFragments: []string{
				"reason=missing_pull_request",
			},
		},
		{
			name: "degraded pull request hydration waits",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-degraded-pr", []string{"bug"}, &connector.PullRequest{
				Number:                  391,
				URL:                     "https://github.test/digitaldrywood/detent/pull/391",
				State:                   "OPEN",
				MergeableState:          "clean",
				CIStatus:                "success",
				CodexReviewState:        "COMMENTED",
				CodexReviewSubmittedAt:  &oldReview,
				HydrationDegradedReason: connector.PullRequestHydrationReasonStaleCachedPullData,
			}),
			wantLogFragments: []string{
				"reason=pull_request_hydration_unavailable",
				"pull_request_hydration_degraded_reason=stale_cached_pull_request",
			},
			rejectLogFragments: []string{
				"target_state=Merging",
			},
		},
		{
			name: "routes P1 findings to rework",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-p1", []string{"bug"}, &connector.PullRequest{
				Number:                 43,
				URL:                    "https://github.test/digitaldrywood/detent/pull/43",
				State:                  "OPEN",
				CIStatus:               "pass",
				CodexReviewState:       "P1",
				CodexReviewSubmittedAt: &oldReview,
				CodexReviewFindings: []connector.PullRequestFinding{{
					Body: "![P1 Badge](https://example.test/p1.svg) Unsafe migration.",
					URL:  "https://github.test/digitaldrywood/detent/pull/43#pullrequestreview-1",
				}},
			}),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "issue-p1",
				state:   "Rework",
			}},
			wantCommentFragments: []string{
				"Auto-promote routed this issue from Human Review to Rework.",
				"reason: p1_findings",
				"Unsafe migration.",
				"https://github.test/digitaldrywood/detent/pull/43#pullrequestreview-1",
			},
		},
		{
			name: "routes failing ci to rework by default",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-red-ci", []string{"bug"}, &connector.PullRequest{
				Number:   48,
				URL:      "https://github.test/digitaldrywood/detent/pull/48",
				State:    "OPEN",
				CIStatus: "fail",
				SlowChecks: []connector.PullRequestCheck{
					{Name: "browser-e2e", Status: "completed", Conclusion: "failure"},
					{Name: "lint", Status: "completed", Conclusion: "failure"},
					{Name: "backend", Status: "completed", Conclusion: "success"},
				},
			}),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "issue-red-ci",
				state:   "Rework",
			}},
			wantCommentFragments: []string{
				"Auto-promote routed this issue from Human Review to Rework: current-head CI is failing.",
				"reason: ci_not_green",
				"ci_status: red",
				"failed_checks: browser-e2e, lint",
				"https://github.test/digitaldrywood/detent/pull/48",
			},
			wantLogFragments: []string{
				"failed_checks=\"browser-e2e, lint\"",
			},
		},
		{
			name: "routes unresolved review threads to rework",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-unresolved-review-threads", []string{"bug"}, &connector.PullRequest{
				Number:   2103,
				URL:      "https://github.test/digitaldrywood/detent/pull/2104",
				State:    "OPEN",
				CIStatus: "pass",
				UnresolvedReviewThreads: []connector.PullRequestReviewThread{
					{Path: "internal/orchestrator/autopromote.go", Line: 181},
					{Path: "internal/connector/github/pull_requests.go", Line: 1092},
				},
			}),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "issue-unresolved-review-threads",
				state:   "Rework",
			}},
			wantCommentFragments: []string{
				"Auto-promote routed this issue from Human Review to Rework: linked PR has 2 unresolved review threads.",
				"reason: unresolved_review_threads",
				"unresolved_review_threads: 2",
				"first_unresolved_review_thread: internal/orchestrator/autopromote.go:181",
			},
			wantLogFragments: []string{
				"reason=unresolved_review_threads",
				"target_state=Rework",
			},
		},
		{
			name: "routes conflicting pull request to rework",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 0,
				Gate: gate.Config{
					Kind:            gate.KindCommand,
					CIFailureAction: gate.CIFailureActionRework,
				},
			},
			issue: autoPromoteTickIssue("issue-conflicting-pr", []string{"bug"}, &connector.PullRequest{
				Number:         49,
				URL:            "https://github.test/digitaldrywood/detent/pull/49",
				State:          "OPEN",
				MergeableState: "dirty",
			}),
			wantUpdates: []autoPromoteTickUpdate{{
				issueID: "issue-conflicting-pr",
				state:   "Rework",
			}},
			wantCommentFragments: []string{
				"Auto-promote routed this issue from Human Review to Rework: linked PR has merge conflicts.",
				"reason: merge_conflicts",
				"https://github.test/digitaldrywood/detent/pull/49",
			},
			wantLogFragments: []string{
				"reason=merge_conflicts",
				"target_state=Rework",
			},
		},
		{
			name: "waits for quiet period",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-recent", []string{"bug"}, &connector.PullRequest{
				Number:                 44,
				URL:                    "https://github.test/digitaldrywood/detent/pull/44",
				State:                  "OPEN",
				CIStatus:               "pass",
				CodexReviewState:       "COMMENTED",
				CodexReviewSubmittedAt: &recentReview,
			}),
		},
		{
			name: "skips closed pull request",
			cfg: AutoPromoteConfig{
				Enabled:       true,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-closed-pr", []string{"bug"}, &connector.PullRequest{
				Number:                 47,
				URL:                    "https://github.test/digitaldrywood/detent/pull/47",
				State:                  "CLOSED",
				CIStatus:               "pass",
				CodexReviewState:       "COMMENTED",
				CodexReviewSubmittedAt: &oldReview,
			}),
		},
		{
			name: "honors evaluator label filters",
			cfg: AutoPromoteConfig{
				Enabled:            true,
				QuietDuration:      10 * time.Minute,
				AllowedIssueLabels: []string{"release"},
			},
			issue: autoPromoteTickIssue("issue-label", []string{"bug"}, &connector.PullRequest{
				Number:                 45,
				URL:                    "https://github.test/digitaldrywood/detent/pull/45",
				State:                  "OPEN",
				CIStatus:               "pass",
				CodexReviewState:       "COMMENTED",
				CodexReviewSubmittedAt: &oldReview,
			}),
		},
		{
			name: "disabled config does not evaluate",
			cfg: AutoPromoteConfig{
				Enabled:       false,
				QuietDuration: 10 * time.Minute,
			},
			issue: autoPromoteTickIssue("issue-disabled", []string{"bug"}, &connector.PullRequest{
				Number:                 46,
				URL:                    "https://github.test/digitaldrywood/detent/pull/46",
				State:                  "OPEN",
				CIStatus:               "pass",
				CodexReviewState:       "COMMENTED",
				CodexReviewSubmittedAt: &oldReview,
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := normalizeConfig(Config{
				PollInterval:        time.Minute,
				MaxConcurrentAgents: 1,
				AutoPromote:         tt.cfg,
				ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates:      []string{"Done", "Cancelled"},
			})
			state := newState(cfg)
			mergingSlot := dispatchTestIssue("issue-merging-slot", "Merging")
			state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{tt.issue}}
			var logs strings.Builder
			orch := &Orchestrator{
				cfg:       cfg,
				connector: tracker,
				logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			}

			orch.tick(context.Background(), &state, now)

			if !reflect.DeepEqual(tracker.updates, tt.wantUpdates) {
				t.Fatalf("updates = %#v, want %#v", tracker.updates, tt.wantUpdates)
			}
			if len(tracker.fetchByStatesRequests) != 1 {
				t.Fatalf("FetchIssuesByStates() calls = %d, want 1", len(tracker.fetchByStatesRequests))
			}
			if !autoPromoteTickStatesEqual(tracker.fetchByStatesRequests[0], []string{"Blocked", "Human Review", "Merging"}) {
				t.Fatalf("FetchIssuesByStates() states = %#v, want Blocked/Human Review/Merging", tracker.fetchByStatesRequests[0])
			}
			if len(tt.wantCommentFragments) == 0 {
				if len(tracker.comments) != 0 {
					t.Fatalf("comments = %#v, want none", tracker.comments)
				}
			} else {
				if len(tracker.comments) != 1 {
					t.Fatalf("comments = %#v, want one comment", tracker.comments)
				}
				for _, fragment := range tt.wantCommentFragments {
					if !strings.Contains(tracker.comments[0].body, fragment) {
						t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
					}
				}
			}
			for _, fragment := range tt.wantLogFragments {
				if !strings.Contains(logs.String(), fragment) {
					t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
				}
			}
			for _, fragment := range tt.rejectLogFragments {
				if strings.Contains(logs.String(), fragment) {
					t.Fatalf("logs %q contain rejected fragment %q", logs.String(), fragment)
				}
			}
		})
	}
}

func TestTickAutoPromoteHumanReviewIssuesConflictParks(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		reason    string
		protected bool
	}{
		{"operator_move", true},
		{"attempt_allowance_exhausted", false},
		{"completed", false},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			now := time.Date(2026, 9, 16, 15, 49, 5, 0, time.UTC)
			issue := autoPromoteTickIssue("parked-conflict", nil, &connector.PullRequest{
				Number: 49, URL: "https://github.test/digitaldrywood/detent/pull/49",
				State: "OPEN", MergeableState: "dirty", CIStatus: "success",
			})
			cfg := normalizeConfig(Config{
				PollInterval: time.Minute, MaxConcurrentAgents: 1,
				AutoPromote:    AutoPromoteConfig{Enabled: true, Gate: gate.Config{Kind: gate.KindCommand, AutomatedReview: gate.AutomatedReviewOff}},
				ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			db := newRuntimeFixture()
			if _, err := db.RecordWorkflowPhaseEvent(ctx, store.WorkflowPhaseEvent{
				ProjectID: defaultWorkflowMetricsProjectID, IssueID: issue.ID, Identifier: issue.Identifier,
				PhaseType: store.WorkflowPhaseTypeLane, PhaseName: issue.State, Status: "entered",
				Reason: tt.reason, StartedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			for restart := range 2 {
				orch := &Orchestrator{cfg: cfg, connector: tracker, workflowMetrics: db, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				state := newState(cfg)
				for tick := range 3 {
					orch.tick(ctx, &state, now.Add(time.Duration(5+restart*3+tick)*time.Minute))
					if tt.protected {
						if len(tracker.updates) != 0 || len(tracker.comments) != 0 {
							t.Fatalf("restart %d tick %d: updates = %#v, comments = %#v; want untouched park", restart, tick, tracker.updates, tracker.comments)
						}
						if len(state.Running) != 0 || len(state.Claimed) != 0 {
							t.Fatalf("park dispatched: running=%v claimed=%v", state.Running, state.Claimed)
						}
					} else {
						if len(tracker.updates) != 1 || tracker.updates[0].state != "Rework" || len(tracker.comments) != 1 {
							t.Fatalf("ordinary conflict routing: updates=%#v comments=%#v", tracker.updates, tracker.comments)
						}
						return
					}
				}
			}
			// A protected lane entry must not prevent a subsequently ready head promoting.
			tracker.stateIssues[0].PullRequest.MergeableState = "clean"
			orch := &Orchestrator{cfg: cfg, connector: tracker, workflowMetrics: db, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			state := newState(cfg)
			// Keep the merge worker slot occupied; only the lane transition is under test.
			slot := dispatchTestIssue("merge-slot", "Merging")
			state.Running[slot.ID] = Running{Issue: slot}
			orch.tick(ctx, &state, now.Add(20*time.Minute))
			if len(tracker.updates) != 1 || tracker.updates[0].state != "Merging" {
				t.Fatalf("ready park updates = %#v, want Merging", tracker.updates)
			}
		})
	}
}

func TestApplyAutoPromoteDecisionArtifactReworkTicks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		initialState string
		statuses     []string
		wantWrites   int
	}{
		{
			name:         "already in rework remains a no-op",
			initialState: "Rework",
			statuses:     []string{"recut", "recut", "changes_requested", "changes_requested", "recut"},
			wantWrites:   0,
		},
		{
			name:         "source routes once and changed rework status remains a no-op",
			initialState: "Review",
			statuses:     []string{"recut", "recut", "changes_requested", "changes_requested", "recut"},
			wantWrites:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := normalizeConfig(Config{
				AutoPromote: AutoPromoteConfig{
					Enabled:     true,
					SourceState: "Review",
					PassState:   "Ready for Pickup",
					ReworkState: "Rework",
					Gate: gate.Config{
						Kind: gate.KindArtifact,
						Artifact: gate.ArtifactConfig{
							StatusField:    "render_status",
							PassStatuses:   []string{"approved"},
							WaitStatuses:   []string{"queued"},
							ReworkStatuses: []string{"recut", "changes_requested"},
						},
					},
				},
				ActiveStates:   []string{"Todo", "In Progress", "Rework"},
				ObservedStates: []string{"Review"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			issue := autoPromoteTickIssue("issue-artifact-rework", nil, nil)
			issue.State = tt.initialState
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			orch := &Orchestrator{
				cfg:       cfg,
				connector: tracker,
				logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			state := newState(cfg)
			now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)

			for tick, status := range tt.statuses {
				current := cloneIssue(tracker.stateIssues[0])
				current.Fields = map[string]string{"render_status": status}
				summary := AutoPromoteSummaryFromIssue(current)
				summary.ArtifactStatus = status
				decision := EvaluateAutoPromote(current, summary, cfg.AutoPromote, now.Add(time.Duration(tick)*time.Minute))
				if decision.Action != AutoPromoteActionRework {
					t.Fatalf("tick %d decision = %#v, want rework", tick, decision)
				}
				targetState := autoPromoteTargetState(decision.Action, cfg.AutoPromote)
				orch.applyAutoPromoteDecision(
					t.Context(),
					&state,
					current,
					summary,
					decision,
					targetState,
					now.Add(time.Duration(tick)*time.Minute),
				)
			}

			if got := len(tracker.updates); got != tt.wantWrites {
				t.Fatalf("state updates = %d, want %d: %#v", got, tt.wantWrites, tracker.updates)
			}
			if got := len(tracker.comments); got != tt.wantWrites {
				t.Fatalf("comments = %d, want %d: %#v", got, tt.wantWrites, tracker.comments)
			}
			if got := len(state.RecentEvents); got != tt.wantWrites {
				t.Fatalf("recent events = %d, want %d: %#v", got, tt.wantWrites, state.RecentEvents)
			}
			if tt.wantWrites == 1 {
				for _, fragment := range []string{
					"Auto-promote routed this issue from Review to Rework.",
					"reason: artifact_status_rework",
				} {
					if !strings.Contains(tracker.comments[0].body, fragment) {
						t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
					}
				}
			}
		})
	}
}

func TestAutoPromoteReadyPullRequestRepairs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, lane, ci, prState                                    string
		threads, draft, running, finalAttempt, optout, unavailable bool
		want                                                       AutoPromoteReason
	}{
		{name: "human review threads", lane: "Human Review", threads: true, want: AutoPromoteReasonUnresolvedReviewThreads},
		{name: "in progress threads", lane: "In Progress", threads: true, want: AutoPromoteReasonUnresolvedReviewThreads},
		{name: "running in progress threads", lane: "In Progress", threads: true, running: true, want: AutoPromoteReasonUnresolvedReviewThreads},
		{name: "final running attempt threads", lane: "In Progress", threads: true, running: true, finalAttempt: true, want: AutoPromoteReasonUnresolvedReviewThreads},
		{name: "human review failed check", lane: "Human Review", ci: "failure", want: AutoPromoteReasonCINotGreen},
		{name: "in progress failed check", lane: "In Progress", ci: "failure", want: AutoPromoteReasonCINotGreen},
		{name: "final running attempt failed check", lane: "In Progress", ci: "failure", running: true, finalAttempt: true, want: AutoPromoteReasonCINotGreen},
		{name: "draft threads", lane: "In Progress", threads: true, draft: true},
		{name: "draft failed check", lane: "In Progress", ci: "failure", draft: true},
		{name: "unfinished green PR", lane: "In Progress", ci: "success"},
		{name: "pending check", lane: "In Progress", ci: "pending"},
		{name: "closed PR threads", lane: "In Progress", threads: true, prState: "CLOSED"},
		{name: "opted out threads", lane: "In Progress", threads: true, optout: true},
		{name: "unavailable threads", lane: "In Progress", threads: true, unavailable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 22, 18, 0, 0, 0, time.UTC)
			issue := autoPromoteTickIssue("ready-repair", nil, &connector.PullRequest{
				Number: 2974, URL: "https://github.test/digitaldrywood/detent/pull/2974",
				State: firstNonBlank(tt.prState, "OPEN"), Draft: tt.draft, CIStatus: firstNonBlank(tt.ci, "success"),
				MergeableState: "clean", CodexReviewState: "COMMENTED",
			})
			issue.State = tt.lane
			if tt.lane == "In Progress" {
				issue.WorkpadSignal = &workpad.Signal{Source: workpad.SourceStructured, Status: workpad.StatusInProgress}
			}
			if tt.optout {
				issue.Labels = []string{"human-only"}
			}
			if tt.unavailable {
				issue.PullRequest.HydrationUnavailableReason = "unavailable"
			}
			if tt.threads {
				issue.PullRequest.UnresolvedReviewThreads = []connector.PullRequestReviewThread{{Path: "main.go", Line: 10}}
			}
			cfg := normalizeConfig(Config{
				AutoPromote:    AutoPromoteConfig{Enabled: true, OptoutLabel: "human-only", Gate: gate.Config{Kind: gate.KindCommand, RequireAutomatedReview: new(false)}},
				ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			state := newState(cfg)
			if tt.running {
				state.Running[issue.ID] = Running{Issue: issue}
			}
			tracker := &autoPromoteTickConnector{}
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if tt.finalAttempt {
				orch.workAttempts = &autoPromoteActiveAttemptStore{
					recordingWorkAttemptStore: &recordingWorkAttemptStore{history: []store.WorkAttempt{
						{IssueID: issue.ID, WorkerType: "agent", Lane: "In Progress", StartedAt: now.Add(-2 * time.Hour)},
						{IssueID: issue.ID, WorkerType: "agent", Lane: "In Progress", StartedAt: now.Add(-time.Hour)},
					}},
					active: []store.WorkAttempt{{IssueID: issue.ID, WorkerType: "agent", Lane: "In Progress", StartedAt: now.Add(-time.Minute)}},
				}
			}
			result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)
			if tt.want == "" {
				if len(tracker.updates) != 0 || len(result.transitioned) != 0 {
					t.Fatalf("unexpected transition: %#v", tracker.updates)
				}
				return
			}
			want := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Rework"}}
			if !reflect.DeepEqual(tracker.updates, want) {
				t.Fatalf("updates = %#v, want %#v", tracker.updates, want)
			}
			if len(tracker.comments) != 1 {
				t.Fatalf("comments = %#v, want one", tracker.comments)
			}
			for _, fragment := range []string{"Auto-promote routed this issue from " + tt.lane + " to Rework", "reason: " + string(tt.want)} {
				if !strings.Contains(tracker.comments[0].body, fragment) {
					t.Fatalf("comment %q missing %q", tracker.comments[0].body, fragment)
				}
			}
			if _, ok := result.transitioned[issue.ID]; !ok {
				t.Fatal("transition missing from result")
			}
		})
	}
}

type autoPromoteActiveAttemptStore struct {
	*recordingWorkAttemptStore
	active []store.WorkAttempt
}

func (s *autoPromoteActiveAttemptStore) ListActiveWorkAttempts(context.Context, store.WorkAttemptQuery) ([]store.WorkAttempt, error) {
	return append([]store.WorkAttempt(nil), s.active...), nil
}

func TestAutoPromoteConfiguredInProgressSourcePromotesReadyPullRequest(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 22, 18, 0, 0, 0, time.UTC)
	issue := autoPromoteTickIssue("configured-source", nil, &connector.PullRequest{
		Number: 2974, State: "OPEN", CIStatus: "success", MergeableState: "clean", CodexReviewState: "COMMENTED",
	})
	issue.State = "In Progress"
	cfg := normalizeConfig(Config{
		AutoPromote:  AutoPromoteConfig{Enabled: true, SourceState: "In Progress", Gate: gate.Config{Kind: gate.KindCommand, RequireAutomatedReview: new(false)}},
		ActiveStates: []string{"Todo", "In Progress", "Rework", "Merging"}, TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{}
	orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)
	if want := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(tracker.updates, want) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, want)
	}
}

func TestTickAutoPromoteCompletedActiveIssues(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)

	tests := []struct {
		name                 string
		issue                connector.Issue
		gateWaitReason       string
		wantUpdates          []autoPromoteTickUpdate
		wantCommentFragments []string
	}{
		{
			name: "promotes active completed issue directly to merging",
			issue: func() connector.Issue {
				issue := autoPromoteTickIssue("issue-active-ready", []string{"bug"}, &connector.PullRequest{
					Number:                 142,
					URL:                    "https://github.test/digitaldrywood/detent/pull/142",
					State:                  "OPEN",
					CIStatus:               "success",
					CodexReviewState:       "COMMENTED",
					CodexReviewSubmittedAt: &oldReview,
				})
				issue.State = "In Progress"
				return issue
			}(),
			wantUpdates: []autoPromoteTickUpdate{{issueID: "issue-active-ready", state: "Merging"}},
			wantCommentFragments: []string{
				"Auto-promoted this issue from In Progress to Merging.",
				"reason: ready",
				"https://github.test/digitaldrywood/detent/pull/142",
			},
		},
		{
			name: "promotes completed Rework gate wait directly to merging",
			issue: func() connector.Issue {
				issue := autoPromoteTickIssue("issue-rework-ready", []string{"bug"}, &connector.PullRequest{
					Number:                 2030,
					URL:                    "https://github.test/digitaldrywood/detent/pull/2030",
					State:                  "OPEN",
					HeadSHA:                "same-head",
					MergeableState:         "clean",
					CIStatus:               "success",
					CodexReviewState:       "COMMENTED",
					CodexReviewSubmittedAt: &oldReview,
				})
				issue.State = "Rework"
				return issue
			}(),
			gateWaitReason: completedReworkGateWaitReason,
			wantUpdates:    []autoPromoteTickUpdate{{issueID: "issue-rework-ready", state: "Merging"}},
			wantCommentFragments: []string{
				"Auto-promoted this issue from Rework to Merging.",
				"reason: ready",
				"https://github.test/digitaldrywood/detent/pull/2030",
			},
		},
		{
			name: "promotes completed todo issue directly to merging",
			issue: func() connector.Issue {
				issue := autoPromoteTickIssue("issue-todo-ready", []string{"bug"}, &connector.PullRequest{
					Number:                 145,
					URL:                    "https://github.test/digitaldrywood/detent/pull/145",
					State:                  "OPEN",
					CIStatus:               "success",
					CodexReviewState:       "COMMENTED",
					CodexReviewSubmittedAt: &oldReview,
				})
				issue.State = "Todo"
				return issue
			}(),
			wantUpdates: []autoPromoteTickUpdate{{issueID: "issue-todo-ready", state: "Merging"}},
			wantCommentFragments: []string{
				"Auto-promoted this issue from Todo to Merging.",
				"reason: ready",
				"https://github.test/digitaldrywood/detent/pull/145",
			},
		},
		{
			name: "routes active completed issue directly to rework",
			issue: func() connector.Issue {
				issue := autoPromoteTickIssue("issue-active-rework", []string{"bug"}, &connector.PullRequest{
					Number:                 143,
					URL:                    "https://github.test/digitaldrywood/detent/pull/143",
					State:                  "OPEN",
					CIStatus:               "failure",
					CodexReviewState:       "COMMENTED",
					CodexReviewSubmittedAt: &oldReview,
				})
				issue.State = "In Progress"
				return issue
			}(),
			wantUpdates: []autoPromoteTickUpdate{{issueID: "issue-active-rework", state: "Rework"}},
			wantCommentFragments: []string{
				"Auto-promote routed this issue from In Progress to Rework: current-head CI is failing.",
				"reason: ci_not_green",
				"https://github.test/digitaldrywood/detent/pull/143",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := normalizeConfig(Config{
				Project:             scheduler.ProjectCandidate{ID: "detent"},
				PollInterval:        time.Minute,
				MaxConcurrentAgents: 1,
				AutoPromote: AutoPromoteConfig{
					Enabled:       true,
					QuietDuration: 10 * time.Minute,
					Gate:          gate.Config{Kind: gate.KindCommand},
				},
				ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			state := newState(cfg)
			state.Completed[tt.issue.ID] = Completed{
				Issue:          tt.issue,
				FinalState:     FinalStateCompleted,
				GateWaitReason: tt.gateWaitReason,
			}
			mergingSlot := dispatchTestIssue(tt.issue.ID+"-merging-slot", "Merging")
			state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{tt.issue}}
			orch := &Orchestrator{
				cfg:       cfg,
				connector: tracker,
				logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			}

			attempts := &implementProgressAttemptStore{}
			for i := 2; i >= 0; i-- {
				completed := now.Add(-time.Duration(9-i) * time.Minute)
				attempts.history = append(attempts.history, store.WorkAttempt{
					ID: int64(i + 1), ProjectID: cfg.Project.ID, IssueID: tt.issue.ID,
					WorkerType: "agent", Lane: "Rework", AttemptNumber: i + 1,
					StartedAt: now.Add(-time.Duration(10-i) * time.Minute), CompletedAt: completed,
					TerminalState: store.WorkAttemptTerminalFailure, Phase: "failed", ErrorClass: "runner_error",
				})
			}
			orch.workAttempts = attempts

			orch.tick(context.Background(), &state, now)

			if !reflect.DeepEqual(tracker.updates, tt.wantUpdates) {
				t.Fatalf("updates = %#v, want %#v", tracker.updates, tt.wantUpdates)
			}
			if len(tracker.comments) != 1 {
				t.Fatalf("comments = %#v, want one auto-promote audit comment", tracker.comments)
			}
			for _, fragment := range tt.wantCommentFragments {
				if !strings.Contains(tracker.comments[0].body, fragment) {
					t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
				}
			}
			if _, ok := state.Completed[tt.issue.ID]; ok {
				t.Fatalf("Completed[%q] present after auto-promote transition", tt.issue.ID)
			}
		})
	}
}

func TestAutoPromoteDoesNotReconcileReworkBeforeCompletion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 26, 18, 34, 0, 0, time.UTC)
	issue := autoPromoteTickIssue("issue-sticky-rework", []string{"bug"}, &connector.PullRequest{
		Number:         2928,
		URL:            "https://github.test/example-org/example-project/pull/2928",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.State = "Rework"
	cfg := normalizeConfig(Config{
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			GateWaitState: autoPromoteGateWaitReview,
			Gate: gate.Config{
				Kind:                   gate.KindCommand,
				RequireAutomatedReview: new(false),
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})

	tests := []struct {
		name           string
		completedState string
		running        bool
		wantTransition bool
	}{
		{name: "operator moved completed item to rework", completedState: "In Progress"},
		{name: "rework worker is running", completedState: "In Progress", running: true},
		{name: "rework worker completed", completedState: "Rework", wantTransition: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state := newState(cfg)
			state.Completed[issue.ID] = Completed{
				Issue:      promotedIssue(issue, tt.completedState, now.Add(-time.Hour)),
				FinalState: FinalStateCompleted,
			}
			if tt.running {
				state.Running[issue.ID] = Running{
					Issue:               issue,
					DispatchSourceState: "Rework",
					StartedAt:           now.Add(-time.Minute),
				}
			}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			orch := &Orchestrator{
				cfg:       cfg,
				connector: tracker,
				logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
			}

			result := orch.transitionCompletedActiveIssuesToReview(t.Context(), &state, []connector.Issue{issue}, now)

			_, transitioned := result.transitioned[issue.ID]
			if transitioned != tt.wantTransition {
				t.Fatalf("transitioned = %v, want %v", transitioned, tt.wantTransition)
			}
			if got := len(tracker.updates); got != boolInt(tt.wantTransition) {
				t.Fatalf("updates = %#v, want transition %v", tracker.updates, tt.wantTransition)
			}
		})
	}
}

func TestTickRoutesCompletedActiveArtifactToReview(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	issue := artifactCompletionTransitionIssue("Production", "approved")
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
			SourceState:   "Review",
			PassState:     "Ready for Pickup",
			ReworkState:   "Rework",
			GateWaitState: autoPromoteGateWaitSource,
			Gate:          artifactCompletionTestGate(),
		},
		ActiveStates:   []string{"Todo", "Production", "Rework"},
		ObservedStates: []string{"Review"},
		TerminalStates: []string{"Ready for Pickup", "Done", "Cancelled"},
	})
	state := newState(cfg)
	state.Completed[issue.ID] = Completed{
		Issue:      issue,
		FinalState: FinalStateCompleted,
	}
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Review"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if got := state.Completed[issue.ID].Issue.State; got != "Review" {
		t.Fatalf("Completed issue state = %q, want Review", got)
	}
}

func TestTickReleasesCompletedArtifactReworkNoopForNextDispatch(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 18, 17, 28, 32, 0, time.UTC)
	issue := artifactCompletionTransitionIssue("Rework", "recut")
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:     true,
			SourceState: "Review",
			PassState:   "Ready for Pickup",
			ReworkState: "Rework",
			Gate:        artifactCompletionTestGate(),
		},
		ActiveStates:   []string{"Todo", "Production", "Rework"},
		ObservedStates: []string{"Review"},
		TerminalStates: []string{"Ready for Pickup", "Done", "Cancelled"},
	})
	state := newState(cfg)
	state.Completed[issue.ID] = Completed{
		Issue:       issue,
		CompletedAt: now,
		FinalState:  FinalStateCompleted,
	}
	state.Retry[issue.ID] = Retry{Issue: issue, Attempt: 1, DueAt: now}
	mergingSlot := dispatchTestIssue("issue-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	attempts := &recordingWorkAttemptStore{}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:          cfg,
		connector:    tracker,
		workAttempts: attempts,
		logger:       slog.New(slog.NewTextHandler(&logs, nil)),
	}

	orch.tick(t.Context(), &state, now)

	if _, ok := state.Completed[issue.ID]; ok {
		t.Fatalf("Completed[%q] present after same-state auto-promote", issue.ID)
	}
	if retry, ok := state.Retry[issue.ID]; !ok || retry.Attempt != 1 {
		t.Fatalf("Retry[%q] = %#v, want preserved continuation attempt 1", issue.ID, retry)
	}
	if len(attempts.decisions) != 1 {
		t.Fatalf("scheduler decisions after completion tick = %#v, want one", attempts.decisions)
	}
	if got := attempts.decisions[0]; got.IssueID != issue.ID || got.Reason != dispatchSkipProjectCapacityFull {
		t.Fatalf("scheduler decision = %#v, want issue %q skipped for %q", got, issue.ID, dispatchSkipProjectCapacityFull)
	}
	for _, fragment := range []string{
		`level=INFO msg="auto promote decision"`,
		"action=rework",
		"target_state=Rework",
		`level=WARN msg="completed artifact gate status unchanged after successful rework"`,
		"gate_status_field=render_status",
		"gate_status=recut",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}

	nextRetry := state.Retry[issue.ID]
	orch.tick(t.Context(), &state, nextRetry.DueAt)

	if len(attempts.decisions) != 2 {
		t.Fatalf("scheduler decisions after next tick = %#v, want two", attempts.decisions)
	}
	if got := attempts.decisions[1]; got.IssueID != issue.ID || got.Reason != dispatchSkipProjectCapacityFull {
		t.Fatalf("scheduler decision = %#v, want issue %q skipped for %q", got, issue.ID, dispatchSkipProjectCapacityFull)
	}
	if retry, ok := state.Retry[issue.ID]; !ok || retry.Attempt != 1 {
		t.Fatalf("Retry[%q] after capacity skip = %#v, want rescheduled attempt 1", issue.ID, retry)
	}
}

func TestTickAutoPromoteRecoversActiveIssueAfterRestart(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 8, 12, 30, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-restart-gate-pending", []string{"bug"}, &connector.PullRequest{
		Number:                 144,
		URL:                    "https://github.test/digitaldrywood/detent/pull/144",
		State:                  "OPEN",
		HeadSHA:                "restart-head",
		CIStatus:               "pending",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.State = "In Progress"
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 0,
			Gate:          gate.Config{Kind: gate.KindCommand},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	mergingSlot := dispatchTestIssue("issue-restart-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	prNumber := int64(issue.PullRequest.Number)
	attempts := &recordingWorkAttemptStore{history: []store.WorkAttempt{{
		ProjectID:          cfg.Project.ID,
		IssueID:            issue.ID,
		Identifier:         issue.Identifier,
		IssueURL:           issue.URL,
		PRNumber:           &prNumber,
		WorkerType:         "agent",
		Status:             store.WorkAttemptStatusTerminal,
		StartedAt:          now.Add(-15 * time.Minute),
		CompletedAt:        now.Add(-10 * time.Minute),
		TerminalState:      store.WorkAttemptTerminalSuccess,
		WorkerMetadataJSON: implementProgressMetadataJSON(autoPromoteReworkSignature{PRNumber: prNumber, HeadSHA: "restart-head"}, store.WorkAttemptTerminalSuccess),
	}}}
	orch := &Orchestrator{
		cfg:          cfg,
		connector:    tracker,
		workAttempts: attempts,
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 0 {
		t.Fatalf("updates with pending CI = %#v, want none", tracker.updates)
	}
	if len(tracker.comments) != 0 {
		t.Fatalf("comments with pending CI = %#v, want none", tracker.comments)
	}
	if _, ok := state.Running[issue.ID]; ok {
		t.Fatalf("Running[%q] present after pending restart recovery tick", issue.ID)
	}
	if completed, ok := state.Completed[issue.ID]; !ok || completed.FinalState != FinalStateCompleted {
		t.Fatalf("Completed[%q] = %#v, want durable successful completion restored", issue.ID, completed)
	}
	if len(attempts.historyQueries) == 0 {
		t.Fatal("durable work attempt history was not queried")
	}

	tracker.stateIssues[0].PullRequest.CIStatus = "success"
	orch.tick(context.Background(), &state, now.Add(time.Minute))

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates after CI pass = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments after CI pass = %#v, want one auto-promote audit comment", tracker.comments)
	}
	for _, fragment := range []string{
		"Auto-promoted this issue from In Progress to Merging.",
		"reason: ready",
		"https://github.test/digitaldrywood/detent/pull/144",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
		}
	}
}

func TestTickAutoPromoteRecoversOptionalReviewDeadlineAfterRestart(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 13, 19, 0, 0, 0, time.UTC)
	issue := autoPromoteTickIssue("issue-restart-optional-review", []string{"bug"}, &connector.PullRequest{
		Number:         1297,
		URL:            "https://github.test/digitaldrywood/detent/pull/1297",
		State:          "OPEN",
		HeadSHA:        "optional-head",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	cfg := normalizeConfig(Config{
		Project:             scheduler.ProjectCandidate{ID: "detent"},
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:         true,
			QuietDuration:   0,
			GateWaitState:   autoPromoteGateWaitReview,
			GateWaitTimeout: 15 * time.Minute,
			Gate: gate.Config{
				Kind:            gate.KindCommand,
				AutomatedReview: gate.AutomatedReviewOptional,
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	mergingSlot := dispatchTestIssue("issue-restart-optional-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	prNumber := int64(issue.PullRequest.Number)
	completedAt := now.Add(-20 * time.Minute)
	attempts := &recordingWorkAttemptStore{history: []store.WorkAttempt{{
		ProjectID:          cfg.Project.ID,
		IssueID:            issue.ID,
		Identifier:         issue.Identifier,
		IssueURL:           issue.URL,
		PRNumber:           &prNumber,
		WorkerType:         "agent",
		Status:             store.WorkAttemptStatusTerminal,
		StartedAt:          completedAt.Add(-5 * time.Minute),
		CompletedAt:        completedAt,
		TerminalState:      store.WorkAttemptTerminalSuccess,
		WorkerMetadataJSON: implementProgressMetadataJSON(autoPromoteReworkSignature{PRNumber: prNumber, HeadSHA: "optional-head"}, store.WorkAttemptTerminalSuccess),
	}}}
	orch := &Orchestrator{
		cfg:          cfg,
		connector:    tracker,
		workAttempts: attempts,
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	wantUpdates := []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}
	if !reflect.DeepEqual(tracker.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", tracker.updates, wantUpdates)
	}
	if len(attempts.historyQueries) == 0 {
		t.Fatal("durable work attempt history was not queried")
	}
}

func TestLatestSuccessfulGateWaitAttemptRequiresCurrentImplementationEvidence(t *testing.T) {
	t.Parallel()

	currentPR := int64(144)
	otherPR := int64(143)
	currentSignature := autoPromoteReworkSignature{PRNumber: currentPR, HeadSHA: "current-head"}
	staleSignature := autoPromoteReworkSignature{PRNumber: currentPR, HeadSHA: "stale-head"}
	otherSignature := autoPromoteReworkSignature{PRNumber: otherPR, HeadSHA: "other-head"}
	issue := autoPromoteTickIssue("issue-gate-wait-evidence", []string{"bug"}, &connector.PullRequest{
		Number:  144,
		State:   "OPEN",
		HeadSHA: "current-head",
	})
	issue.State = "In Progress"

	tests := []struct {
		name     string
		attempts []store.WorkAttempt
		wantID   int64
	}{
		{
			name: "ignores plan success",
			attempts: []store.WorkAttempt{{
				ID:                 1,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: marshalWorkAttemptJSON(map[string]any{"run_mode": runpkg.RunModePlan}),
			}},
		},
		{
			name: "ignores implementation success without PR association",
			attempts: []store.WorkAttempt{{
				ID:                 2,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(autoPromoteReworkSignature{}, store.WorkAttemptTerminalSuccess),
			}},
		},
		{
			name: "ignores implementation success for another PR",
			attempts: []store.WorkAttempt{{
				ID:                 3,
				PRNumber:           &otherPR,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(otherSignature, store.WorkAttemptTerminalSuccess),
			}},
		},
		{
			name: "ignores current PR without head evidence",
			attempts: []store.WorkAttempt{{
				ID:                 4,
				PRNumber:           &currentPR,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(autoPromoteReworkSignature{}, store.WorkAttemptTerminalSuccess),
			}},
		},
		{
			name: "ignores success for an older current PR head",
			attempts: []store.WorkAttempt{{
				ID:                 5,
				PRNumber:           &currentPR,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(staleSignature, store.WorkAttemptTerminalSuccess),
			}},
		},
		{
			name: "accepts current PR and head from combined evidence",
			attempts: []store.WorkAttempt{{
				ID:                 6,
				PRNumber:           &currentPR,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(autoPromoteReworkSignature{HeadSHA: "current-head"}, store.WorkAttemptTerminalSuccess),
			}},
			wantID: 6,
		},
		{
			name: "accepts current PR from completion record",
			attempts: []store.WorkAttempt{{
				ID:                 7,
				TerminalState:      store.WorkAttemptTerminalSuccess,
				WorkerMetadataJSON: implementProgressMetadataJSON(currentSignature, store.WorkAttemptTerminalSuccess),
			}},
			wantID: 7,
		},
		{
			name: "skips newer unrelated success for older current completion",
			attempts: []store.WorkAttempt{
				{
					ID:                 9,
					TerminalState:      store.WorkAttemptTerminalSuccess,
					WorkerMetadataJSON: marshalWorkAttemptJSON(map[string]any{"run_mode": runpkg.RunModePlan}),
				},
				{
					ID:                 8,
					TerminalState:      store.WorkAttemptTerminalSuccess,
					WorkerMetadataJSON: implementProgressMetadataJSON(currentSignature, store.WorkAttemptTerminalSuccess),
				},
			},
			wantID: 8,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			attempts := &recordingWorkAttemptStore{history: tt.attempts}
			orch := &Orchestrator{
				cfg:          normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "detent"}}),
				workAttempts: attempts,
			}

			attempt, ok, err := orch.latestSuccessfulGateWaitAttempt(context.Background(), issue)
			if err != nil {
				t.Fatalf("latestSuccessfulGateWaitAttempt() error = %v", err)
			}
			if ok != (tt.wantID > 0) {
				t.Fatalf("latestSuccessfulGateWaitAttempt() ok = %v, want %v", ok, tt.wantID > 0)
			}
			if attempt.ID != tt.wantID {
				t.Fatalf("latestSuccessfulGateWaitAttempt() ID = %d, want %d", attempt.ID, tt.wantID)
			}
		})
	}
}

func TestRestoreDurableReworkGateWaitCompletion(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 28, 18, 45, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		Project: scheduler.ProjectCandidate{ID: "detent"},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			GateWaitState: autoPromoteGateWaitSource,
			Gate:          gate.Config{Kind: gate.KindCommand, RequireAutomatedReview: new(false)},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	tests := []struct {
		name             string
		recordedFailures []string
		prepareIssue     func(*connector.Issue)
		includeMarker    bool
		wantRestore      bool
	}{
		{name: "restores unchanged exact head", includeMarker: true, wantRestore: true},
		{
			name:          "head movement invalidates completion",
			includeMarker: true,
			prepareIssue: func(issue *connector.Issue) {
				issue.PullRequest.HeadSHA = "new-head"
			},
		},
		{
			name:          "new failing check invalidates completion",
			includeMarker: true,
			prepareIssue: func(issue *connector.Issue) {
				issue.PullRequest.RequiredCheckFailures = []connector.PullRequestCheck{{Name: "Test", Status: "completed", Conclusion: "failure"}}
			},
		},
		{
			name:          "new merge conflict invalidates completion",
			includeMarker: true,
			prepareIssue: func(issue *connector.Issue) {
				issue.PullRequest.MergeableState = "dirty"
			},
		},
		{
			name:             "cleared failing check retains completion",
			recordedFailures: []string{"Test"},
			includeMarker:    true,
			wantRestore:      true,
		},
		{
			name:          "new P1 review invalidates completion",
			includeMarker: true,
			prepareIssue: func(issue *connector.Issue) {
				submittedAt := now.Add(-time.Minute)
				issue.PullRequest.CodexReviewState = "P1"
				issue.PullRequest.CodexReviewSubmittedAt = &submittedAt
				issue.PullRequest.CodexReviewFindings = []connector.PullRequestFinding{{Body: "Fix the race."}}
			},
		},
		{
			name:          "later Rework entry invalidates completion",
			includeMarker: true,
			prepareIssue: func(issue *connector.Issue) {
				enteredAt := now.Add(-time.Minute)
				issue.StageUpdatedAt = &enteredAt
			},
		},
		{name: "ordinary success without marker is not restored"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			issue := autoPromoteTickIssue("issue-rework-gate-restart", []string{"bug"}, &connector.PullRequest{
				Number:         2030,
				State:          "OPEN",
				HeadSHA:        "same-head",
				MergeableState: "clean",
				CIStatus:       "success",
			})
			issue.State = "Rework"
			issue.Comments = []connector.IssueComment{{Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"}}
			recordedIssue := cloneIssue(issue)
			if tt.prepareIssue != nil {
				tt.prepareIssue(&issue)
			}
			signature := autoPromoteReworkSignature{PRNumber: 2030, HeadSHA: "same-head", FailedChecks: tt.recordedFailures}
			attempt := successfulReworkGateWaitAttempt(now.Add(-2*time.Minute), recordedIssue, signature, tt.includeMarker)
			attempts := &recordingWorkAttemptStore{history: []store.WorkAttempt{attempt}}
			orch := &Orchestrator{cfg: cfg, workAttempts: attempts, connector: &implementProgressConnector{refreshed: issue}}
			state := newState(cfg)

			orch.restoreDurableGateWaitCompletions(t.Context(), &state, []connector.Issue{issue})

			completed, restored := state.Completed[issue.ID]
			if restored != tt.wantRestore {
				t.Fatalf("Completed[%q] present = %v, want %v", issue.ID, restored, tt.wantRestore)
			}
			if !tt.wantRestore {
				return
			}
			if completed.GateWaitReason != completedReworkGateWaitReason {
				t.Fatalf("GateWaitReason = %q, want %q", completed.GateWaitReason, completedReworkGateWaitReason)
			}
			decision := newDispatchPlanner(cfg).dispatchableIssueDecision(issue, &state, false, now, "")
			if decision.dispatchable || decision.reason != dispatchSkipAwaitingGate {
				t.Fatalf("dispatch decision = %#v, want awaiting gate", decision)
			}
		})
	}
}

func successfulReworkGateWaitAttempt(
	completedAt time.Time,
	issue connector.Issue,
	signature autoPromoteReworkSignature,
	includeMarker bool,
) store.WorkAttempt {
	prNumber := signature.PRNumber
	metadata := implementCompletionProgressMetadata(implementCompletionProgressDecision{
		Outcome:            store.WorkAttemptTerminalSuccess,
		Reason:             "unchanged_signature_clean_diff",
		CurrentSignature:   signature,
		WorkspaceDiffStats: DiffStats{Status: "clean"},
		TrackerState:       issue.State,
	})
	if includeMarker {
		metadata = mergeWorkAttemptMetadata(metadata, completionGateWaitMetadata(completedReworkGateWaitReason, issue))
	}
	return store.WorkAttempt{
		ID:                 2030,
		ProjectID:          "detent",
		IssueID:            issue.ID,
		Identifier:         issue.Identifier,
		IssueURL:           issue.URL,
		PRNumber:           &prNumber,
		WorkerType:         "agent",
		Lane:               "Rework",
		Status:             store.WorkAttemptStatusTerminal,
		StartedAt:          completedAt.Add(-time.Minute),
		CompletedAt:        completedAt,
		TerminalState:      store.WorkAttemptTerminalSuccess,
		WorkerMetadataJSON: marshalWorkAttemptJSON(metadata),
	}
}

func TestTickAutoPromotesCompletedGateWaitWhileDispatchRunning(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	now := time.Date(2026, 7, 9, 18, 50, 0, 0, time.UTC)
	oldReview := now.Add(-10 * time.Minute)
	issue := autoPromoteTickIssue("issue-running-gate-wait", []string{"bug"}, &connector.PullRequest{
		Number:                 1125,
		URL:                    "https://github.test/digitaldrywood/detent/pull/1125",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.State = "In Progress"
	issue.Comments = []connector.IssueComment{{
		Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
	}}
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 0,
			GateWaitState: autoPromoteGateWaitSource,
			Gate: gate.Config{
				Kind:                   gate.KindCommand,
				RequireAutomatedReview: new(false),
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	state.Completed[issue.ID] = Completed{
		Issue:       issue,
		CompletedAt: now.Add(-5 * time.Minute),
		FinalState:  FinalStateCompleted,
	}
	state.Running[issue.ID] = Running{
		Issue:         issue,
		WorkAttemptID: 1,
		Generation:    1,
		StartedAt:     now.Add(-time.Minute),
	}
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		laneLedger: &recordingLaneLedger{},
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	result := orch.autoPromoteHumanReviewIssues(ctx, &state, []connector.Issue{issue}, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	if _, ok := result.transitioned[issue.ID]; !ok {
		t.Fatalf("transitioned = %#v, want %s", result.transitioned, issue.ID)
	}
	if _, ok := state.Running[issue.ID]; !ok {
		t.Fatalf("Running[%q] missing; promotion must not wait for stale dispatch completion", issue.ID)
	}
	if _, ok := state.Blocked[issue.ID]; ok {
		t.Fatalf("Blocked[%q] present after gate promotion", issue.ID)
	}
}

func TestTickAutoPromoteHydratesWorkpadBlockerBeforeTransition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 6, 15, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-workpad-blocker", []string{"bug"}, &connector.PullRequest{
		Number:                 185,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/185",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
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
	state := newState(cfg)
	mergingSlot := dispatchTestIssue("issue-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Approve copying the assets\n```",
			}},
		},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 1 || tracker.updates[0].state != "Blocked" {
		t.Fatalf("updates = %#v, want no transition while Workpad blocker is present", tracker.updates)
	}
	if got, want := tracker.fetchComments, []string{issue.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FetchIssueComments issue IDs = %#v, want %#v", got, want)
	}
}

func TestTickAutoPromoteFetchesStructuredWorkpadOverStaleBlockerReason(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 9, 19, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-stale-blocker-reason", []string{"bug"}, &connector.PullRequest{
		Number:                 1494,
		URL:                    "https://github.test/digitaldrywood/detent/pull/1494",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.BlockerReason = "Blocked by: #1462 stale issue-body prose"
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
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
				URL:  "https://github.test/comment/structured-complete",
			}},
		},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)

	if got, want := tracker.fetchComments, []string{issue.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FetchIssueComments issue IDs = %#v, want %#v", got, want)
	}
	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	if _, ok := result.transitioned[issue.ID]; !ok {
		t.Fatalf("transitioned = %#v, want %s", result.transitioned, issue.ID)
	}
	for _, fragment := range []string{
		"reason=ready",
		"workpad_signal_source=structured",
		"workpad_comment_url=https://github.test/comment/structured-complete",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
	if strings.Contains(logs.String(), "reason=workpad_blocker") {
		t.Fatalf("logs %q contain stale workpad_blocker decision", logs.String())
	}
}

func TestTickAutoPromoteResolvesClosedWorkpadBlockerBeforeTransition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 8, 22, 30, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-resolved-workpad-blocker", []string{"bug"}, &connector.PullRequest{
		Number:                 1480,
		URL:                    "https://github.test/digitaldrywood/pyroapex/pull/1480",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.BlockedBy = []connector.BlockedRef{{Identifier: "digitaldrywood/detent#1462"}}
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
	state := newState(cfg)
	mergingSlot := dispatchTestIssue("issue-merging-slot", "Merging")
	state.Running[mergingSlot.ID] = Running{Issue: mergingSlot}
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: '#1462'\n    reason: dependency\nhuman_action: null\n```",
			}},
		},
		resolvedIssues: []connector.Issue{{
			ID:         "issue-1462",
			Identifier: "digitaldrywood/detent#1462",
			State:      "Done",
		}},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	if _, ok := result.transitioned[issue.ID]; !ok {
		t.Fatalf("transitioned = %#v, want %s", result.transitioned, issue.ID)
	}
	if got, want := tracker.fetchIdentifiers, [][]string{{"digitaldrywood/detent#1462"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FetchIssueStatesByIdentifiers = %#v, want %#v", got, want)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one auto-promote audit comment", tracker.comments)
	}
	for _, fragment := range []string{
		"action=promote",
		"reason=ready",
		"resolved_workpad_blockers=digitaldrywood/detent#1462",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
	if strings.Contains(logs.String(), "reason=workpad_blocker") {
		t.Fatalf("logs %q contain workpad_blocker after resolved dependency hydration", logs.String())
	}
}

func TestTickAutoPromoteKeepsOpenIssueWithMergedPullRequestBlocked(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 8, 22, 35, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-merged-workpad-blocker", []string{"bug"}, &connector.PullRequest{
		Number:                 1481,
		URL:                    "https://github.test/digitaldrywood/pyroapex/pull/1481",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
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
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: '#1462'\n    reason: dependency\nhuman_action: null\n```",
			}},
		},
		resolvedIssues: []connector.Issue{{
			ID:          "issue-1462",
			Identifier:  "digitaldrywood/detent#1462",
			State:       "In Progress",
			PullRequest: &connector.PullRequest{Number: 1482, State: "MERGED"},
		}},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)

	if len(tracker.updates) != 1 || tracker.updates[0].state != "Rework" {
		t.Fatalf("open dependency promoted: updates=%+v transitioned=%+v", tracker.updates, result.transitioned)
	}
}

func TestTickAutoPromoteCommentsOnceForInvalidStructuredWorkpad(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 9, 13, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-invalid-workpad-status", []string{"bug"}, &connector.PullRequest{
		Number:                 1490,
		URL:                    "https://github.test/digitaldrywood/detent/pull/1490",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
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
	invalidWorkpad := connector.IssueComment{
		Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: null\n```",
		URL:  "https://github.test/comment/invalid-workpad",
	}
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {invalidWorkpad},
		},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	result := orch.autoPromoteHumanReviewIssues(context.Background(), &State{}, []connector.Issue{issue}, now)

	if len(result.transitioned) != 0 {
		t.Fatalf("transitioned = %#v, want no transition", result.transitioned)
	}
	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none", tracker.updates)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one invalid Workpad comment", tracker.comments)
	}
	for _, fragment := range []string{
		"<!-- detent-workpad-status-invalid:",
		"status blocked requires at least one blocker ref, human_action, or reason_code",
		"https://github.test/comment/invalid-workpad",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("invalid comment %q missing %q", tracker.comments[0].body, fragment)
		}
	}
	for _, fragment := range []string{
		"reason=workpad_status_invalid",
		"workpad_signal_source=structured",
		"workpad_comment_url=https://github.test/comment/invalid-workpad",
		"workpad_status_hash=",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}

	tracker.issueComments[issue.ID] = append(tracker.issueComments[issue.ID], connector.IssueComment{Body: tracker.comments[0].body})
	orch.autoPromoteHumanReviewIssues(context.Background(), &State{}, []connector.Issue{issue}, now)
	if len(tracker.comments) != 1 {
		t.Fatalf("comments after dedupe = %#v, want still one invalid Workpad comment", tracker.comments)
	}
}

func TestTickAutoPromoteRoutesSuccessfulInvalidStructuredWorkpadToRework(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 9, 13, 30, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-invalid-workpad-success", []string{"bug"}, &connector.PullRequest{
		Number:                 1491,
		URL:                    "https://github.test/digitaldrywood/detent/pull/1491",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "pass",
		CodexReviewSubmittedAt: &oldReview,
	})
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
	state := newState(cfg)
	state.Completed[issue.ID] = Completed{
		Issue:      issue,
		FinalState: FinalStateCompleted,
	}
	tracker := &autoPromoteTickConnector{
		stateIssues: []connector.Issue{issue},
		issueComments: map[string][]connector.IssueComment{
			issue.ID: {{
				Body: "## Codex Workpad\n\n```detent-status\nschema: 1\nstatus: human-review\nblockers: []\nhuman_action: null\n```",
				URL:  "https://github.test/comment/invalid-status-value",
			}},
		},
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Rework"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	if _, ok := result.transitioned[issue.ID]; !ok {
		t.Fatalf("transitioned = %#v, want %s", result.transitioned, issue.ID)
	}
	if len(tracker.comments) != 1 {
		t.Fatalf("comments = %#v, want one rework comment", tracker.comments)
	}
	for _, fragment := range []string{
		"Auto-promote routed this issue from Human Review to Rework",
		"reason: workpad_status_invalid",
		"human-review",
		"in_progress, blocked, complete",
		"https://github.test/comment/invalid-status-value",
	} {
		if !strings.Contains(tracker.comments[0].body, fragment) {
			t.Fatalf("comment %q missing fragment %q", tracker.comments[0].body, fragment)
		}
	}
}

func TestTickAutoUnparksClearedReworkBreaker(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 16, 21, 0, 0, 0, time.UTC)
	issue := autoPromoteTickIssue("issue-cleared-rework-breaker", []string{"bug"}, &connector.PullRequest{
		Number:         1585,
		URL:            "https://github.test/digitaldrywood/pyroapex/pull/1585",
		State:          "OPEN",
		HeadSHA:        "parked-head",
		MergeableState: "clean",
		CIStatus:       "success",
		CheckRunCount:  4,
	})
	issue.Identifier = "digitaldrywood/pyroapex#1521"
	issue.URL = "https://github.test/digitaldrywood/pyroapex/issues/1521"
	issue.State = "Blocked"
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled: true,
			Gate: gate.Config{
				Kind:            gate.KindCommand,
				AutomatedReview: gate.AutomatedReviewOff,
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	metrics := &autoPromoteWorkflowMetricsRecorder{}
	prNumber := int64(1585)
	for _, event := range []store.WorkflowPhaseEvent{
		{
			ProjectID:    defaultWorkflowMetricsProjectID,
			IssueID:      issue.ID,
			Identifier:   issue.Identifier,
			IssueURL:     issue.URL,
			PRNumber:     &prNumber,
			PhaseType:    store.WorkflowPhaseTypeLane,
			PhaseName:    autoPromoteReworkState,
			Reason:       string(AutoPromoteReasonCINotGreen),
			Status:       "entered",
			StartedAt:    now.Add(-2 * time.Hour),
			MetadataJSON: autoPromoteReworkEventMetadata(1585, "parked-head", "Test"),
		},
		{
			ProjectID:    defaultWorkflowMetricsProjectID,
			IssueID:      issue.ID,
			Identifier:   issue.Identifier,
			IssueURL:     issue.URL,
			PRNumber:     &prNumber,
			PhaseType:    store.WorkflowPhaseTypeLane,
			PhaseName:    blockedStatusState,
			Reason:       "rework_limit",
			Status:       "entered",
			StartedAt:    now.Add(-time.Hour),
			MetadataJSON: autoPromoteReworkEventMetadata(1585, "parked-head", "Test"),
		},
	} {
		if _, err := metrics.RecordWorkflowPhaseEvent(context.Background(), event); err != nil {
			t.Fatalf("RecordWorkflowPhaseEvent() error = %v", err)
		}
	}
	orch := &Orchestrator{
		cfg:             cfg,
		connector:       tracker,
		workflowMetrics: metrics,
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	assertMachineRecoveryRetry(t, orch, &state, issue)
	if len(tracker.updates) != 1 || tracker.updates[0].state != "Rework" {
		t.Fatalf("updates = %#v, want Rework retry", tracker.updates)
	}
}

func TestTickRetriesTransientHumanReviewCIBeforeRework(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 12, 14, 5, 0, 0, time.UTC)
	reviewedAt := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-transient-ci", []string{"bug"}, &connector.PullRequest{
		Number:                 51,
		URL:                    "https://github.test/digitaldrywood/detent/pull/51",
		State:                  "OPEN",
		HeadSHA:                "head-transient",
		CIStatus:               "fail",
		BranchName:             "detent/transient-ci",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &reviewedAt,
		TransientFailedChecks: []connector.PullRequestCheck{{
			ID:            9001,
			WorkflowRunID: 8001,
			Name:          "Checks",
			Status:        "completed",
			Conclusion:    "failure",
			DetailsURL:    "https://github.test/digitaldrywood/detent/actions/runs/8001/job/9001",
		}},
	})
	retryLimit := 2
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled: true,
			Gate: gate.Config{
				Kind:                  gate.KindCommand,
				CIFailureAction:       gate.CIFailureActionRework,
				TransientCIRetryLimit: &retryLimit,
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{
		stateIssues:        []connector.Issue{issue},
		candidateIssuesSet: true,
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	if len(tracker.reruns) != 1 || tracker.reruns[0].issueID != issue.ID || len(tracker.reruns[0].checks) != 1 {
		t.Fatalf("reruns = %#v, want one rerun for transient check", tracker.reruns)
	}
	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want no Rework transition while retrying transient CI", tracker.updates)
	}
	if len(tracker.comments) != 1 || !strings.Contains(tracker.comments[0].body, "Transient CI failure detected") {
		t.Fatalf("comments = %#v, want transient CI retry audit comment", tracker.comments)
	}
}

func TestTickDoesNotRetryTransientHumanReviewCIBeforeGateBlocksOnCI(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 12, 14, 6, 0, 0, time.UTC)
	reviewedAt := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-transient-ci-waiting-review", []string{"bug"}, &connector.PullRequest{
		Number:                 53,
		URL:                    "https://github.test/digitaldrywood/detent/pull/53",
		State:                  "OPEN",
		HeadSHA:                "head-transient",
		CIStatus:               "fail",
		BranchName:             "detent/transient-ci",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &reviewedAt,
		TransientFailedChecks: []connector.PullRequestCheck{{
			ID:            9003,
			WorkflowRunID: 8003,
			Name:          "Checks",
			Status:        "completed",
			Conclusion:    "failure",
			DetailsURL:    "https://github.test/digitaldrywood/detent/actions/runs/8003/job/9003",
		}},
	})
	retryLimit := 2
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		AutoPromote: AutoPromoteConfig{
			Enabled:            true,
			AllowedIssueLabels: []string{"allowed"},
			Gate: gate.Config{
				Kind:                  gate.KindCommand,
				CIFailureAction:       gate.CIFailureActionRework,
				TransientCIRetryLimit: &retryLimit,
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	tracker := &autoPromoteTickConnector{
		stateIssues:        []connector.Issue{issue},
		candidateIssuesSet: true,
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orch.tick(context.Background(), &state, now)

	if len(tracker.reruns) != 0 {
		t.Fatalf("reruns = %#v, want no reruns before CI is the blocking gate reason", tracker.reruns)
	}
	if len(state.TransientCheckRetries) != 0 {
		t.Fatalf("TransientCheckRetries = %#v, want none before CI blocks promotion", state.TransientCheckRetries)
	}
	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want no Rework transition while label is disallowed", tracker.updates)
	}
}

func TestObservedStatusFetchStatesForTickDoesNotThrottleCustomPassState(t *testing.T) {
	t.Parallel()

	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		AutoPromote: AutoPromoteConfig{
			Enabled:     true,
			SourceState: "Review",
			PassState:   "Ready for Pickup",
			ReworkState: "Production Rework",
			Gate: gate.Config{
				Kind: gate.KindArtifact,
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Production Rework"},
		ObservedStates: []string{"Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	state := newState(cfg)
	state.Running["issue-merging"] = Running{
		Issue: connector.Issue{
			ID:    "issue-merging",
			State: "Merging",
		},
	}
	orch := Orchestrator{cfg: cfg}

	got := orch.observedStatusFetchStatesForTick(&state)
	want := []string{"Blocked", "Review", "Merging"}
	if !autoPromoteTickStatesEqual(got, want) {
		t.Fatalf("observedStatusFetchStatesForTick() = %#v, want %#v", got, want)
	}
}

func TestTickAutoPromoteLogsNonTransitionDecisionsAtInfo(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 22, 14, 0, 0, 0, time.UTC)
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
	issue := autoPromoteTickIssue("issue-missing-review", []string{"bug"}, &connector.PullRequest{
		Number:     390,
		URL:        "https://github.test/digitaldrywood/detent/pull/390",
		BranchName: "detent/detent-digitaldrywood_detent_387-29d3e4765f21",
		State:      "OPEN",
		CIStatus:   "pass",
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	state := newState(cfg)
	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none", tracker.updates)
	}
	for _, fragment := range []string{
		"level=INFO",
		"auto promote decision",
		"action=await_review",
		"reason=automated_review_missing",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
}

func TestTickAutoPromoteDefersWhenPullRequestHydrationRateLimited(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 7, 24, 0, 0, time.UTC)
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
	prior := autoPromoteTickIssue("issue-rate-limited-pr", []string{"bug"}, &connector.PullRequest{
		Number:                 77,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/77",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	prior.Identifier = "digitaldrywood/creswoodcorners-phone#69"
	current := autoPromoteTickIssue("issue-rate-limited-pr", []string{"bug"}, &connector.PullRequest{
		Number:                     77,
		HydrationUnavailableReason: "rate_limited",
	})
	current.Identifier = prior.Identifier
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{current}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	state := newState(cfg)
	state.Pipeline = []connector.Issue{prior}
	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none", tracker.updates)
	}
	if strings.Contains(logs.String(), "reason=missing_pull_request") {
		t.Fatalf("logs %q contain missing_pull_request", logs.String())
	}
	for _, fragment := range []string{
		"reason=pull_request_hydration_unavailable",
		"pull_request_hydration_reason=rate_limited",
		"pull_request_number=77",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
	if len(state.Pipeline) != 1 || state.Pipeline[0].PullRequest == nil {
		t.Fatalf("Pipeline = %#v, want retained pull request metadata", state.Pipeline)
	}
	pr := state.Pipeline[0].PullRequest
	if pr.URL != "https://github.test/digitaldrywood/creswoodcorners-phone/pull/77" {
		t.Fatalf("retained PullRequest.URL = %q, want prior URL", pr.URL)
	}
	if pr.HydrationUnavailableReason != "rate_limited" {
		t.Fatalf("retained HydrationUnavailableReason = %q, want rate_limited", pr.HydrationUnavailableReason)
	}
}

func TestLogAutoPromoteDecisionIncludesHydrationReasons(t *testing.T) {
	t.Parallel()

	retryAt := time.Date(2026, 6, 25, 12, 5, 0, 0, time.UTC)
	tests := []struct {
		name        string
		pullRequest *connector.PullRequest
		want        []string
	}{
		{
			name: "primary exhausted",
			pullRequest: &connector.PullRequest{
				Number:                     77,
				HydrationUnavailableReason: connector.PullRequestHydrationReasonPrimaryExhausted,
			},
			want: []string{"pull_request_hydration_reason=primary_exhausted"},
		},
		{
			name: "secondary throttled",
			pullRequest: &connector.PullRequest{
				Number:                     77,
				HydrationUnavailableReason: connector.PullRequestHydrationReasonSecondaryThrottled,
				HydrationNextRetryAt:       &retryAt,
			},
			want: []string{
				"pull_request_hydration_reason=secondary_throttled",
				"pull_request_hydration_next_retry_at=2026-06-25T12:05:00Z",
			},
		},
		{
			name: "rest budget reserved",
			pullRequest: &connector.PullRequest{
				Number:                     77,
				HydrationUnavailableReason: connector.PullRequestHydrationReasonRESTBudgetReserved,
			},
			want: []string{"pull_request_hydration_reason=rest_budget_reserved"},
		},
		{
			name: "stale cached data",
			pullRequest: &connector.PullRequest{
				Number:                  77,
				HydrationDegradedReason: connector.PullRequestHydrationReasonStaleCachedPullData,
				HydrationNextRetryAt:    &retryAt,
			},
			want: []string{
				"pull_request_hydration_degraded_reason=stale_cached_pull_request",
				"pull_request_hydration_next_retry_at=2026-06-25T12:05:00Z",
			},
		},
		{
			name: "stale successful check run",
			pullRequest: &connector.PullRequest{
				Number:   77,
				CIStatus: "pass",
				StaleSuccessfulChecks: []connector.PullRequestCheck{{
					Name:       "Installer Smoke (ubuntu-latest)",
					Status:     "in_progress",
					Conclusion: "success",
				}},
			},
			want: []string{
				"ci_anomaly=stale_successful_check_run",
				"stale_successful_checks=\"Installer Smoke (ubuntu-latest)\"",
				"ci_anomaly_action=treated_completed_successful_check_runs_as_passed",
			},
		},
		{
			name: "review state disagreement",
			pullRequest: &connector.PullRequest{
				Number:                  77,
				CodexReviewAPIState:     "APPROVED",
				CodexReviewBodySeverity: "P1",
			},
			want: []string{
				"review_api_state=APPROVED",
				"review_body_severity=P1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logs strings.Builder
			orch := &Orchestrator{
				logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
			}
			issue := autoPromoteTickIssue("issue-hydration-log", []string{"bug"}, tt.pullRequest)
			orch.logAutoPromoteDecision(issue, AutoPromoteDecision{
				Action: AutoPromoteActionSkip,
				Reason: AutoPromoteReasonPullRequestHydrationUnavailable,
			}, "")

			for _, fragment := range tt.want {
				if !strings.Contains(logs.String(), fragment) {
					t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
				}
			}
		})
	}
}

func TestLogAutoPromoteDecisionNamesPendingChecks(t *testing.T) {
	t.Parallel()

	var logs strings.Builder
	orch := &Orchestrator{
		logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	issue := autoPromoteTickIssue("issue-pending-ci-log", []string{"bug"}, &connector.PullRequest{
		Number:        1648,
		CIStatus:      "pending",
		RunningChecks: []string{"Checks"},
		RequiredCheckFailures: []connector.PullRequestCheck{{
			Name:   "Race Tests",
			Status: "pending",
		}},
	})
	orch.logAutoPromoteDecision(issue, AutoPromoteDecision{
		Action:   AutoPromoteActionSkip,
		Reason:   AutoPromoteReasonCINotGreen,
		CIStatus: "pending",
	}, "")

	if !strings.Contains(logs.String(), `pending_checks="Checks, Race Tests"`) {
		t.Fatalf("logs %q missing pending check names", logs.String())
	}
}

func TestLogAutoPromoteDecisionIncludesOperationalCompletionKind(t *testing.T) {
	t.Parallel()

	var logs strings.Builder
	orch := &Orchestrator{
		logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	orch.logAutoPromoteDecision(
		autoPromoteTickIssue("issue-operational-log", []string{"operations"}, nil),
		AutoPromoteDecision{
			Action:              AutoPromoteActionComplete,
			Reason:              AutoPromoteReasonOperationalCompletion,
			OperationalEvidence: "Backfill verified.",
		},
		"Done",
	)

	if !strings.Contains(logs.String(), "completion_kind=operational") {
		t.Fatalf("logs %q missing operational completion kind", logs.String())
	}
}

func TestTickAutoPromoteMalformedRework(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, extra, blockerState, wantState string
		running                              bool
	}{
		{name: "malformed refs promote", wantState: "Merging"},
		{name: "running worker waits", running: true},
		{name: "open dependency waits", extra: "  - ref: '#42'\n    reason: waiting\n", blockerState: "In Progress"},
		{name: "closed dependency promotes", extra: "  - ref: '#42'\n    reason: waiting\n", blockerState: "Done", wantState: "Merging"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			issue := autoPromoteTickIssue("malformed-rework", []string{"bug"}, &connector.PullRequest{Number: 2641, HeadSHA: "head-2641", URL: "https://github.test/digitaldrywood/detent/pull/2641", State: "OPEN", MergeableState: "clean", CIStatus: "pass"})
			issue.State = "Rework"
			issue.Comments = []connector.IssueComment{{Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers:\n  - ref: malformed-local-ref\n    reason: local check\n" + tt.extra + "human_action: null\n```"}}
			cfg := normalizeConfig(Config{AutoPromote: AutoPromoteConfig{Enabled: true, Gate: gate.Config{Kind: gate.KindCommand, RequireAutomatedReview: new(false)}}, ActiveStates: []string{"In Progress", "Rework", "Merging"}, TerminalStates: []string{"Done"}})
			state := newState(cfg)
			if tt.running {
				state.Running[issue.ID] = Running{Issue: issue}
			}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}, issueComments: map[string][]connector.IssueComment{issue.ID: issue.Comments}, resolvedIssues: []connector.Issue{{ID: "42", Identifier: "digitaldrywood/detent#42", State: tt.blockerState}}}
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			result := orch.autoPromoteHumanReviewIssues(context.Background(), &state, []connector.Issue{issue}, now)
			if tt.wantState == "" {
				if len(tracker.updates) != 0 {
					t.Fatalf("updates = %#v, want wait", tracker.updates)
				}
			} else if len(tracker.updates) != 1 || tracker.updates[0].state != tt.wantState || len(result.transitioned) != 1 {
				t.Fatalf("updates = %#v, transitioned = %#v", tracker.updates, result.transitioned)
			}
			if tt.running {
				if len(tracker.comments) != 0 {
					t.Fatalf("comments for running worker: %#v", tracker.comments)
				}
				return
			}
			if len(tracker.comments) == 0 || !strings.Contains(tracker.comments[0].body, `blockers[0].ref "malformed-local-ref" must be #N or owner/repo#N`) {
				t.Fatalf("missing diagnostic: %#v", tracker.comments)
			}
		})
	}
}

func TestTickWorkpadHumanDecisionLane(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, kind, source, want string
		optout, noBlocked        bool
	}{
		{name: "command todo", kind: gate.KindCommand, source: "Todo", want: "Blocked"},
		{name: "command review", kind: gate.KindCommand, source: "Human Review", want: "Blocked"},
		{name: "human gate", kind: gate.KindHumanReview, source: "Todo", want: "Human Review"},
		{name: "opt out", kind: gate.KindCommand, source: "Todo", optout: true, want: "Human Review"},
		{name: "no blocked lane", kind: gate.KindCommand, source: "Todo", noBlocked: true, want: "Blocked"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
			cfg := laneMutationTestConfig()
			cfg.AutoPromote.Gate = gate.Config{Kind: tt.kind, RequireAutomatedReview: new(false)}
			cfg.AutoPromote.OptoutLabel = "manual-review"
			if tt.noBlocked {
				cfg.ObservedStates = []string{"Human Review"}
			}
			issue := autoPromoteTickIssue("human-decision", nil, &connector.PullRequest{
				Number: 180, URL: "https://github.test/owner/repo/pull/180", State: "OPEN", MergeableState: "clean", CIStatus: "pass",
			})
			issue.State = tt.source
			if tt.optout {
				issue.Labels = []string{"manual-review"}
			}
			tracker := &autoPromoteTickConnector{
				stateIssues:   []connector.Issue{issue},
				issueComments: map[string][]connector.IssueComment{issue.ID: {{Body: "## Codex Workpad\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: Approve copying the assets\n```"}}},
			}
			var logs strings.Builder
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(&logs, nil))}
			state := newState(cfg)
			orch.tick(t.Context(), &state, now)
			want := []autoPromoteTickUpdate{{issueID: issue.ID, state: tt.want}}
			if !reflect.DeepEqual(tracker.updates, want) {
				t.Fatalf("updates = %#v, want %#v", tracker.updates, want)
			}
			if !tt.optout && tt.kind != gate.KindHumanReview && !strings.Contains(logs.String(), "reason=workpad_blocker") {
				t.Fatalf("missing blocker reason: %s", logs.String())
			}
		})
	}
}

func TestCompletedReworkCIGateDispatch(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		ci       string
		wait     bool
		noMarker bool
	}{
		{name: "failed head", ci: "failure"},
		{name: "failed head without Rework marker", ci: "failure", noMarker: true},
		{name: "pending CI", ci: "pending", wait: true},
		{name: "green CI pending review", ci: "success", wait: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 18, 5, 0, 0, 0, time.UTC)
			cfg := normalizeConfig(Config{
				MaxConcurrentAgents: 1,
				ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates:      []string{"Done", "Cancelled"},
				AutoPromote: AutoPromoteConfig{Enabled: true, GateWaitState: autoPromoteGateWaitSource,
					Gate: gate.Config{Kind: gate.KindCommand, CIFailureAction: gate.CIFailureActionRework}},
			})
			issue := autoPromoteTickIssue("completed-rework", nil, &connector.PullRequest{
				Number: 2909, State: "OPEN", HeadSHA: "completed-head", MergeableState: "clean", CIStatus: tt.ci,
			})
			issue.State = "Rework"
			state := newState(cfg)
			state.Completed[issue.ID] = Completed{Issue: cloneIssue(issue), FinalState: FinalStateCompleted,
				CompletedAt: now.Add(-time.Minute), GateWaitReason: completedReworkGateWaitReason}
			if tt.noMarker {
				completed := state.Completed[issue.ID]
				completed.GateWaitReason = ""
				state.Completed[issue.ID] = completed
			}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			var logs strings.Builder
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(&logs, nil))}
			orch.autoPromoteHumanReviewIssues(t.Context(), &state, []connector.Issue{issue}, now)
			var reason string
			plan := newDispatchPlanner(cfg).plan(&state, []connector.Issue{issue}, now, dispatchPlanHooks{
				decision: func(d dispatchPlanDecision) { reason = d.SkipReason },
			})
			if tt.wait {
				wantReason := dispatchSkipAwaitingGate
				if tt.ci == "pending" {
					wantReason = dispatchSkipCurrentHeadCIWait
				}
				if len(plan.Dispatches) != 0 || reason != wantReason {
					t.Fatalf("dispatches = %v, reason = %q; want %s", plan.DispatchOrder(), reason, wantReason)
				}
			} else {
				if len(plan.Dispatches) != 1 || reason == dispatchSkipAwaitingGate {
					t.Fatalf("dispatches = %v, reason = %q; want Rework dispatch", plan.DispatchOrder(), reason)
				}
				if _, ok := state.Completed[issue.ID]; ok {
					t.Fatal("failed head retains completion gate wait")
				}
				if got := state.PriorAttempts[issue.ID].Reason; got != string(AutoPromoteReasonCINotGreen) {
					t.Fatalf("handoff reason = %q", got)
				}
				if !strings.Contains(logs.String(), "ci_not_green") {
					t.Fatalf("missing CI routing: %s", logs.String())
				}
			}
		})
	}
}
