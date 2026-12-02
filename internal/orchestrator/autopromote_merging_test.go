package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workpad"
)

func TestTickRequeuesObservedStaleMergingIssueForDispatch(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 15, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-stale-merging", []string{"bug"}, &connector.PullRequest{
		Number:                 54,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/54",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.State = "Merging"
	issue.Identifier = "digitaldrywood/creswoodcorners-phone#49"
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	tracker := &autoPromoteTickConnector{
		stateIssues:        []connector.Issue{issue},
		candidateIssuesSet: true,
	}
	runner := newWorkerHostRunner()
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		supervisor: newTestSupervisor(t, runner, cfg),
		runResults: make(chan runpkg.Completion, 1),
		logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)

	orch.tick(context.Background(), &state, now)

	request := receiveWorkerHostRunRequest(t, runner.started)
	if request.Issue.ID != issue.ID {
		t.Fatalf("RunRequest.Issue.ID = %q, want %q", request.Issue.ID, issue.ID)
	}
	if request.Issue.State != "Merging" {
		t.Fatalf("RunRequest.Issue.State = %q, want Merging", request.Issue.State)
	}
	if _, ok := state.Running[issue.ID]; !ok {
		t.Fatalf("Running[%q] missing after stale Merging dispatch", issue.ID)
	}
	if _, ok := state.Claimed[issue.ID]; !ok {
		t.Fatalf("Claimed[%q] missing after stale Merging dispatch", issue.ID)
	}
	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none", tracker.updates)
	}
	for _, fragment := range []string{"merge_worker_pickup", "source=stale_merging", "merge_worker_attempt", "pull_request_number=54"} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
	if running := state.Running[issue.ID]; running.cancel != nil {
		running.cancel()
	}
}

func TestTickDispatchesFreshAutoPromotedMergingIssue(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 17, 27, 1, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-auto-promoted-merging", []string{"bug"}, &connector.PullRequest{
		Number:                 70,
		URL:                    "https://github.test/digitaldrywood/creswoodcorners-phone/pull/70",
		State:                  "OPEN",
		MergeableState:         "clean",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	issue.Identifier = "digitaldrywood/creswoodcorners-phone#62"
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	runner := newWorkerHostRunner()
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		supervisor: newTestSupervisor(t, runner, cfg),
		runResults: make(chan runpkg.Completion, 1),
		logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)

	orch.tick(context.Background(), &state, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	request := receiveWorkerHostRunRequest(t, runner.started)
	if request.Issue.ID != issue.ID {
		t.Fatalf("RunRequest.Issue.ID = %q, want %q", request.Issue.ID, issue.ID)
	}
	if request.Issue.State != "Merging" {
		t.Fatalf("RunRequest.Issue.State = %q, want Merging", request.Issue.State)
	}
	for _, fragment := range []string{
		"merge_worker_pickup",
		"source=auto_promote",
		"merge_worker_attempt",
		"pull_request_number=70",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
	if running := state.Running[issue.ID]; running.cancel != nil {
		running.cancel()
	}
}

func TestTickDraftPullRequestDoesNotBlockReadyPeerMerge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 29, 16, 0, 0, 0, time.UTC)
	draft := autoPromoteTickIssue("issue-draft-peer", []string{"bug"}, &connector.PullRequest{
		Number:         45,
		URL:            "https://github.test/digitaldrywood/video-studio/pull/45",
		State:          "OPEN",
		Draft:          true,
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "draft-head",
	})
	draft.Identifier = "digitaldrywood/video-studio#41"
	ready := autoPromoteTickIssue("issue-ready-peer", []string{"bug"}, &connector.PullRequest{
		Number:         55,
		URL:            "https://github.test/digitaldrywood/video-studio/pull/55",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "ready-head",
	})
	ready.Identifier = "digitaldrywood/video-studio#50"
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		MergeMethod: "squash",
		AutoPromote: AutoPromoteConfig{
			Enabled: true,
			Gate: gate.Config{
				Kind:                   gate.KindCommand,
				RequireAutomatedReview: new(false),
			},
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	baseConnector := &autoPromoteTickConnector{stateIssues: []connector.Issue{draft, ready}}
	tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: baseConnector}
	runner := newWorkerHostRunner()
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		supervisor: newTestSupervisor(t, runner, cfg),
		runResults: make(chan runpkg.Completion, 1),
		logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)

	orch.tick(t.Context(), &state, now)

	request := receiveWorkerHostRunRequest(t, runner.started)
	if request.Issue.ID != ready.ID {
		t.Fatalf("RunRequest.Issue.ID = %q, want ready peer %q", request.Issue.ID, ready.ID)
	}
	if _, ok := state.Running[draft.ID]; ok {
		t.Fatalf("Running[%q] present, want draft peer to acquire no slot", draft.ID)
	}
	if running := state.Running[ready.ID]; running.cancel != nil {
		running.cancel()
	}
	orch.handleRunResult(t.Context(), &state, runpkg.Completion{
		IssueID:     ready.ID,
		CompletedAt: now.Add(time.Minute),
		Result: runpkg.RunResult{
			FinalState: runpkg.FinalStateCompleted,
			Output:     "validated current-head CI and updated the Workpad",
		},
	})

	if len(tracker.merges) != 1 || tracker.merges[0].number != 55 {
		t.Fatalf("merges = %#v, want ready PR #55 merged", tracker.merges)
	}
	wantUpdates := []autoPromoteTickUpdate{
		{issueID: ready.ID, state: "Merging"},
		{issueID: ready.ID, state: "Done"},
	}
	if !reflect.DeepEqual(baseConnector.updates, wantUpdates) {
		t.Fatalf("updates = %#v, want %#v", baseConnector.updates, wantUpdates)
	}
	logLines := strings.Split(logs.String(), "\n")
	draftSlotAcquisition := false
	for _, line := range logLines {
		if strings.Contains(line, "merge_worker_slot_acquired") && strings.Contains(line, "identifier="+draft.Identifier) {
			draftSlotAcquisition = true
			break
		}
	}
	if draftSlotAcquisition {
		t.Fatalf("logs = %q, want draft peer to acquire zero merge slots", logs.String())
	}
	for _, fragment := range []string{
		"identifier=" + draft.Identifier + " action=skip reason=draft_pull_request",
		"merge_worker_slot_acquired",
		"identifier=" + ready.Identifier,
		"merge_worker_success",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs = %q, missing %q", logs.String(), fragment)
		}
	}
}

func TestAutoPromoteOperationalCompletionAfterRuntimeStateLoss(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 18, 18, 30, 0, 0, time.UTC)
	workpadRecordedAt := now.Add(-2 * time.Minute)
	successfulAttempt := store.WorkAttempt{
		ID:            1,
		StartedAt:     now.Add(-time.Minute),
		CompletedAt:   now.Add(-30 * time.Second),
		TerminalState: store.WorkAttemptTerminalSuccess,
		WorkerMetadataJSON: marshalWorkAttemptJSON(map[string]any{
			"run_mode": runpkg.RunModeImplement,
			implementProgressMetadataKey: implementProgressRecord{
				Outcome:            string(store.WorkAttemptTerminalSuccess),
				Reason:             implementOperationalCompletion,
				WorkspaceDiffStats: implementProgressDiffStats{Status: "clean"},
				WorkpadStatus:      workpad.StatusComplete,
				ProgressKinds:      []string{"operational_completion"},
				CompletionKind:     workpad.CompletionOperational,
			},
		}),
	}
	tests := []struct {
		name        string
		attempts    []store.WorkAttempt
		wantRestore bool
		mergedClaim bool
	}{
		{name: "successful attempt after declaration", attempts: []store.WorkAttempt{successfulAttempt}, wantRestore: true},
		{name: "merged branch completion after prior failed attempts", wantRestore: true, mergedClaim: true, attempts: []store.WorkAttempt{
			successfulAttempt,
			{ID: 2, WorkerType: "agent", StartedAt: now.Add(-time.Hour), TerminalState: store.WorkAttemptTerminalNoProgress, Phase: "no_progress"},
			{ID: 3, WorkerType: "agent", StartedAt: now.Add(-2 * time.Hour), TerminalState: store.WorkAttemptTerminalNoProgress, Phase: "no_progress"},
			{ID: 4, WorkerType: "agent", StartedAt: now.Add(-3 * time.Hour), TerminalState: store.WorkAttemptTerminalNoProgress, Phase: "no_progress"},
		}},
		{name: "no terminal attempt"},
		{
			name: "attempt before declaration",
			attempts: []store.WorkAttempt{func() store.WorkAttempt {
				attempt := successfulAttempt
				attempt.CompletedAt = workpadRecordedAt.Add(-time.Second)
				return attempt
			}()},
		},
		{
			name: "attempt without operational completion marker",
			attempts: []store.WorkAttempt{func() store.WorkAttempt {
				attempt := successfulAttempt
				attempt.WorkerMetadataJSON = marshalWorkAttemptJSON(map[string]any{
					"run_mode": runpkg.RunModeImplement,
					implementProgressMetadataKey: implementProgressRecord{
						Outcome:       string(store.WorkAttemptTerminalSuccess),
						Reason:        implementProgressReasonNonDiff,
						WorkpadStatus: workpad.StatusComplete,
					},
				})
				return attempt
			}()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			issue := autoPromoteTickIssue("issue-operational-restart", []string{"bug"}, nil)
			issue.State = "In Progress"
			issue.Description = operationalCompletionAuthorizationBody()
			issue.Comments = []connector.IssueComment{{
				Body:      operationalCompletionWorkpadBody("Runner service is healthy and accepting jobs."),
				URL:       "https://github.test/comment/operational-restart",
				CreatedAt: &workpadRecordedAt,
			}}
			if tt.mergedClaim {
				issue.Comments[0].Body = mergedCompletionWorkpadBody()
			}
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			attempts := &recordingWorkAttemptStore{history: tt.attempts}
			cfg := normalizeConfig(Config{
				AutoPromote: AutoPromoteConfig{
					Enabled: true,
					Gate:    gate.Config{Kind: gate.KindCommand},
				},
				ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts}
			state := newState(cfg)

			orch.restoreDurableGateWaitCompletions(t.Context(), &state, []connector.Issue{issue})
			_, restored := state.Completed[issue.ID]
			if restored != tt.wantRestore {
				t.Fatalf("state.Completed[%q] present = %v, want %v", issue.ID, restored, tt.wantRestore)
			}
			result := orch.autoPromoteHumanReviewIssues(t.Context(), &state, []connector.Issue{issue}, now)
			_, transitioned := result.transitioned[issue.ID]
			wantTransition := tt.wantRestore
			if transitioned != wantTransition {
				t.Fatalf("transitioned[%q] present = %v, want %v", issue.ID, transitioned, wantTransition)
			}
			wantUpdates := []autoPromoteTickUpdate(nil)
			if wantTransition {
				wantUpdates = []autoPromoteTickUpdate{{issueID: issue.ID, state: "Done"}}
			}
			if got, want := tracker.updates, wantUpdates; !reflect.DeepEqual(got, want) {
				t.Fatalf("updates = %#v, want %#v", got, want)
			}
			if len(result.dispatchCandidates) != 0 {
				t.Fatalf("dispatchCandidates = %#v, want none", result.dispatchCandidates)
			}
			if wantTransition {
				if len(tracker.comments) != 1 || strings.Contains(tracker.comments[0].body, string(AutoPromoteReasonMissingPullRequest)) {
					t.Fatalf("comments = %#v, want one operational audit comment", tracker.comments)
				}
				if !strings.Contains(tracker.comments[0].body, "reason: operational_completion") {
					t.Fatalf("comment = %q, want operational completion reason", tracker.comments[0].body)
				}
			} else if len(tracker.comments) != 0 {
				t.Fatalf("comments = %#v, want none", tracker.comments)
			}
			if len(attempts.historyQueries) != 1 {
				t.Fatalf("history queries = %d, want 1", len(attempts.historyQueries))
			}
		})
	}
}

func TestTickDispatchesDirtySameRepoMergingQueueHeadForRefresh(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 22, 0, 0, 0, time.UTC)
	headCreatedAt := now.Add(-2 * time.Hour)
	siblingCreatedAt := now.Add(-time.Hour)
	head := autoPromoteTickIssue("issue-head-dirty", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "DIRTY",
		CIStatus:       "success",
	})
	head.State = "Merging"
	head.Identifier = "digitaldrywood/creswoodcorners-phone#66"
	head.CreatedAt = &headCreatedAt
	sibling := autoPromoteTickIssue("issue-sibling-dirty", []string{"bug"}, &connector.PullRequest{
		Number:         76,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
		State:          "OPEN",
		MergeableState: "DIRTY",
		CIStatus:       "success",
	})
	sibling.State = "Merging"
	sibling.Identifier = "digitaldrywood/creswoodcorners-phone#68"
	sibling.CreatedAt = &siblingCreatedAt
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	tracker := &autoPromoteTickConnector{
		stateIssues:        []connector.Issue{sibling, head},
		candidateIssuesSet: true,
	}
	runner := newWorkerHostRunner()
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		supervisor: newTestSupervisor(t, runner, cfg),
		runResults: make(chan runpkg.Completion, 1),
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	state := newState(cfg)

	orch.tick(context.Background(), &state, now)

	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want no Rework transition before merge-worker refresh", tracker.updates)
	}
	request := receiveWorkerHostRunRequest(t, runner.started)
	if request.Issue.ID != head.ID {
		t.Fatalf("RunRequest.Issue.ID = %q, want queue head %q", request.Issue.ID, head.ID)
	}
	if _, ok := state.Running[head.ID]; !ok {
		t.Fatalf("Running[%q] missing after dirty Merging queue head dispatch", head.ID)
	}
	if _, ok := state.Running[sibling.ID]; ok {
		t.Fatalf("Running[%q] present, want same-repo sibling left queued", sibling.ID)
	}
	if running := state.Running[head.ID]; running.cancel != nil {
		running.cancel()
	}
}

func TestMergeWorkerLogsRunResultSuccessAndFailure(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 19, 0, 0, 0, time.UTC)
	enteredAt := now.Add(-8 * time.Minute)
	slotAcquiredAt := now.Add(-6 * time.Minute)
	startedAt := now.Add(-5 * time.Minute)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:      []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-merge-log", []string{"bug"}, &connector.PullRequest{
		Number:         73,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/73",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "head-merge-log",
		BaseSHA:        "base-merge-log",
	})
	issue.State = "Merging"
	issue.Identifier = "digitaldrywood/creswoodcorners-phone#65"

	var failureLogs strings.Builder
	failureState := newState(cfg)
	failureState.MergeTimings[issue.ID] = MergeTiming{
		EnteredMergingAt:          enteredAt,
		MergeWorkerSlotAcquiredAt: slotAcquiredAt,
		MergeStartedAt:            startedAt,
	}
	failureState.Running[issue.ID] = Running{TurnCount: 1, Issue: cloneIssue(issue), StartedAt: startedAt}
	failureOrch := &Orchestrator{
		cfg:    cfg,
		logger: slog.New(slog.NewTextHandler(&failureLogs, nil)),
	}
	failureOrch.handleRunResult(context.Background(), &failureState, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Err:         errors.New("merge command failed"),
	})
	for _, fragment := range []string{
		"merge_failed",
		"reason=runner_failed",
		"merge command failed",
		"queue_wait_seconds=120",
		"active_merge_duration_seconds=360",
		"total_merging_seconds=480",
		"head_sha=head-merge-log",
		"base_sha=base-merge-log",
	} {
		if !strings.Contains(failureLogs.String(), fragment) {
			t.Fatalf("failure logs %q missing fragment %q", failureLogs.String(), fragment)
		}
	}
	if timing := failureState.MergeTimings[issue.ID]; timing.MergeFailedAt.IsZero() || timing.MergeFailureReason != "runner_failed" {
		t.Fatalf("failure MergeTimings[%q] = %#v, want failed terminal state", issue.ID, timing)
	}

	var successLogs strings.Builder
	successIssue := cloneIssue(issue)
	successIssue.Closed = true
	successIssue.ClosedReason = "completed"
	successState := newState(cfg)
	successState.MergeTimings[successIssue.ID] = MergeTiming{
		EnteredMergingAt:          enteredAt,
		MergeWorkerSlotAcquiredAt: slotAcquiredAt,
		MergeStartedAt:            startedAt,
	}
	successState.Running[successIssue.ID] = Running{TurnCount: 1, Issue: cloneIssue(successIssue), StartedAt: startedAt}
	successOrch := &Orchestrator{
		cfg:       cfg,
		connector: &autoPromoteTickConnector{stateIssues: []connector.Issue{successIssue}},
		logger:    slog.New(slog.NewTextHandler(&successLogs, nil)),
	}
	successOrch.completeTerminalRunning(context.Background(), &successState, successIssue.ID, successState.Running[successIssue.ID], now, TokenTotals{}, now)
	for _, fragment := range []string{
		"merge_completed",
		"final_state=Done",
		"pull_request_number=73",
		"queue_wait_seconds=120",
		"active_merge_duration_seconds=360",
		"total_merging_seconds=480",
		"head_sha=head-merge-log",
		"base_sha=base-merge-log",
	} {
		if !strings.Contains(successLogs.String(), fragment) {
			t.Fatalf("success logs %q missing fragment %q", successLogs.String(), fragment)
		}
	}
	completed := successState.Completed[successIssue.ID]
	if completed.MergeTiming.MergedAt.IsZero() || completed.MergeTiming.ActiveMergeDurationSeconds != 360 {
		t.Fatalf("Completed[%q].MergeTiming = %#v, want successful terminal durations", successIssue.ID, completed.MergeTiming)
	}
}

func TestStaleMergingQueueDispatchCandidatesFiltersUnsafePullRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		pullRequest *connector.PullRequest
		closed      bool
		want        bool
	}{
		{
			name: "ready",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "clean",
				CIStatus:       "success",
			},
			want: true,
		},
		{
			name: "behind and ready for base refresh",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "behind",
				CIStatus:       "success",
			},
			want: true,
		},
		{
			name: "behind with pending required check",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "behind",
				CIStatus:       "pending",
				RequiredCheckFailures: []connector.PullRequestCheck{{
					Name:   "Portability Verify (windows-latest)",
					Status: "in_progress",
				}},
			},
		},
		{
			name: "behind with pending optional check",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "behind",
				CIStatus:       "pending",
			},
			want: true,
		},
		{
			name:        "missing pull request",
			pullRequest: nil,
		},
		{
			name:   "closed issue with merged pull request",
			closed: true,
			pullRequest: &connector.PullRequest{
				State:    "MERGED",
				CIStatus: "success",
			},
		},
		{
			name:   "closed issue with stale open pull request",
			closed: true,
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "clean",
				CIStatus:       "success",
			},
		},
		{
			name: "draft pull request",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				Draft:          true,
				MergeableState: "clean",
				CIStatus:       "success",
			},
		},
		{
			name: "conflicting pull request",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "dirty",
				CIStatus:       "success",
			},
			want: true,
		},
		{
			name: "non green ci",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "clean",
				CIStatus:       "pending",
			},
			want: true,
		},
		{
			name: "failed ci",
			pullRequest: &connector.PullRequest{
				State:          "OPEN",
				MergeableState: "clean",
				CIStatus:       "failure",
			},
		},
		{
			name: "hydration unavailable",
			pullRequest: &connector.PullRequest{
				State:                      "OPEN",
				MergeableState:             "clean",
				CIStatus:                   "success",
				HydrationUnavailableReason: "rate_limited",
			},
		},
		{
			name: "hydration degraded",
			pullRequest: &connector.PullRequest{
				State:                   "OPEN",
				MergeableState:          "clean",
				CIStatus:                "success",
				HydrationDegradedReason: connector.PullRequestHydrationReasonStaleCachedPullData,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := normalizeConfig(Config{
				MaxConcurrentAgents: 1,
				MaxConcurrentAgentsByState: map[string]int{
					"Merging": 1,
				},
				ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates: []string{"Done", "Cancelled"},
			})
			state := newState(cfg)
			orch := &Orchestrator{cfg: cfg}
			issue := autoPromoteTickIssue("issue-"+strings.ReplaceAll(tt.name, " ", "-"), []string{"bug"}, tt.pullRequest)
			issue.State = "Merging"
			issue.Closed = tt.closed
			got := orch.staleMergingQueueDispatchCandidates(&state, []connector.Issue{issue}, time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC))
			if tt.want {
				if len(got) != 1 || got[0].ID != issue.ID {
					t.Fatalf("staleMergingQueueDispatchCandidates() = %#v, want %s", got, issue.ID)
				}
				return
			}
			if len(got) != 0 {
				t.Fatalf("staleMergingQueueDispatchCandidates() = %#v, want none", got)
			}
		})
	}
}

func TestMergeWorkerDispatchCandidatesPreservesScheduledRetry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 24, 20, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:      []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-retrying-merge", []string{"bug"}, &connector.PullRequest{
		Number:         74,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/74",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.State = "Merging"
	state := newState(cfg)
	state.Claimed[issue.ID] = Claimed{
		Issue:     cloneIssue(issue),
		ClaimedAt: now.Add(-time.Minute),
	}
	state.Retry[issue.ID] = Retry{
		Issue:   cloneIssue(issue),
		Attempt: 2,
		DueAt:   now.Add(time.Hour),
		Error:   "merge worker failed",
	}
	orch := &Orchestrator{cfg: cfg}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{issue}, now)
	if len(got) != 0 {
		t.Fatalf("mergeWorkerDispatchCandidates() = %#v, want none while retry is scheduled", got)
	}
	if claimed, ok := state.Claimed[issue.ID]; !ok {
		t.Fatalf("Claimed[%q] missing after stale Merging dispatch candidate scan", issue.ID)
	} else if claimed.Issue.ID != issue.ID {
		t.Fatalf("Claimed[%q].Issue.ID = %q, want %q", issue.ID, claimed.Issue.ID, issue.ID)
	}
	if retry, ok := state.Retry[issue.ID]; !ok {
		t.Fatalf("Retry[%q] missing after stale Merging dispatch candidate scan", issue.ID)
	} else if retry.Attempt != 2 {
		t.Fatalf("Retry[%q].Attempt = %d, want 2", issue.ID, retry.Attempt)
	}
}

func TestMergeWorkerDispatchCandidatesPrefersReadyHead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 15, 8, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		ActiveStates:   []string{"Merging"},
		TerminalStates: []string{"Done"},
	})
	waitingCreatedAt := now.Add(-time.Hour)
	readyCreatedAt := now.Add(-time.Minute)
	waiting := nativeMergeQueueTestIssue(1321, "pending")
	waiting.ID = "issue-waiting-head"
	waiting.CreatedAt = &waitingCreatedAt
	ready := nativeMergeQueueTestIssue(1322, "success")
	ready.ID = "issue-ready-head"
	ready.Identifier = "digitaldrywood/pyroapex#1322"
	ready.PRRepository = "digitaldrywood/pyroapex"
	ready.PullRequest.URL = "https://github.test/digitaldrywood/pyroapex/pull/1322"
	ready.CreatedAt = &readyCreatedAt
	state := newState(cfg)
	orch := &Orchestrator{
		cfg: cfg,
	}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{waiting, ready}, now)
	if len(got) != 1 || got[0].ID != ready.ID {
		t.Fatalf("mergeWorkerDispatchCandidates() = %#v, want ready issue %q", got, ready.ID)
	}
}

func TestMergeWorkerDispatchCandidatesAgesWaitingHeadAheadOfReadyHead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 9, 4, 20, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		ActiveStates:   []string{"Merging"},
		TerminalStates: []string{"Done"},
	})
	agedAt := now.Add(-3 * time.Hour)
	recentAt := now.Add(-time.Minute)
	aged := nativeMergeQueueTestIssue(1748, "pending")
	aged.ID = "issue-aged-head"
	aged.StageUpdatedAt = &agedAt
	recent := nativeMergeQueueTestIssue(1749, "success")
	recent.ID = "issue-recent-ready-head"
	recent.Identifier = "digitaldrywood/pyroapex#1749"
	recent.PRRepository = "digitaldrywood/pyroapex"
	recent.PullRequest.URL = "https://github.test/digitaldrywood/pyroapex/pull/1749"
	recent.StageUpdatedAt = &recentAt
	state := newState(cfg)
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:    cfg,
		logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{aged, recent}, now)
	if len(got) != 1 || got[0].ID != aged.ID {
		t.Fatalf("mergeWorkerDispatchCandidates() = %#v, want aged issue %q", got, aged.ID)
	}
	for _, fragment := range []string{
		"selection_position=1",
		"selection_reason=aged_head",
		"lane_age_seconds=10800",
		"fairness_age_seconds=7200",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
}

func TestPrioritizeReadyMergingIssuesFairness(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 9, 4, 20, 0, 0, time.UTC)
	threshold := 2 * time.Hour
	issue := func(id string, number int, repository string, ciStatus string, enteredAt time.Time) connector.Issue {
		value := nativeMergeQueueTestIssue(number, ciStatus)
		value.ID = id
		value.Identifier = fmt.Sprintf("%s#%d", repository, number)
		value.PRRepository = repository
		value.PullRequest.URL = fmt.Sprintf("https://github.test/%s/pull/%d", repository, number)
		value.StageUpdatedAt = &enteredAt
		return value
	}
	aged := issue("aged", 1748, "digitaldrywood/detent", "pending", now.Add(-threshold-time.Second))
	oldestAged := issue("oldest-aged", 1747, "digitaldrywood/archive", "pending", now.Add(-threshold-time.Hour))
	boundary := issue("boundary", 1749, "digitaldrywood/pyroapex", "pending", now.Add(-threshold))
	cleanFirst := issue("clean-first", 1750, "digitaldrywood/phone", "success", now.Add(-time.Hour))
	cleanSecond := issue("clean-second", 1751, "digitaldrywood/outlet", "success", now.Add(-time.Minute))
	invalidated := cloneIssue(aged)
	invalidated.ID = "invalidated"
	invalidated.Identifier = "digitaldrywood/detent#1752"
	invalidated.PullRequest.Number = 1752
	invalidated.PullRequest.MergeableState = "behind"
	invalidated.PullRequest.CIStatus = "pending"

	tests := []struct {
		name        string
		issues      []connector.Issue
		state       func() *State
		wantOrder   []string
		wantReasons map[string]string
		wantSticky  string
	}{
		{
			name:        "empty queue",
			wantOrder:   []string{},
			wantReasons: map[string]string{},
		},
		{
			name:        "all clean queue preserves order",
			issues:      []connector.Issue{cleanFirst, cleanSecond},
			wantOrder:   []string{"clean-first", "clean-second"},
			wantReasons: map[string]string{"clean-first": mergeSelectionReasonClean, "clean-second": mergeSelectionReasonClean},
		},
		{
			name:        "aged head outranks clean head",
			issues:      []connector.Issue{cleanSecond, aged},
			wantOrder:   []string{"aged", "clean-second"},
			wantReasons: map[string]string{"aged": mergeSelectionReasonAged, "clean-second": mergeSelectionReasonClean},
		},
		{
			name:        "age boundary is inclusive",
			issues:      []connector.Issue{cleanFirst, boundary},
			wantOrder:   []string{"boundary", "clean-first"},
			wantReasons: map[string]string{"boundary": mergeSelectionReasonAged, "clean-first": mergeSelectionReasonClean},
		},
		{
			name:        "continuous clean arrivals stay behind oldest aged head",
			issues:      []connector.Issue{cleanFirst, aged, cleanSecond, oldestAged},
			wantOrder:   []string{"oldest-aged", "aged", "clean-first", "clean-second"},
			wantReasons: map[string]string{"oldest-aged": mergeSelectionReasonAged, "aged": mergeSelectionReasonAged, "clean-first": mergeSelectionReasonClean, "clean-second": mergeSelectionReasonClean},
		},
		{
			name:   "invalidated aged retry remains sticky",
			issues: []connector.Issue{cleanFirst, invalidated},
			state: func() *State {
				state := State{Retry: map[string]Retry{
					invalidated.ID: {Issue: invalidated, DueAt: now.Add(time.Minute)},
				}}
				return &state
			},
			wantOrder:   []string{"invalidated", "clean-first"},
			wantReasons: map[string]string{"invalidated": mergeSelectionReasonStickyAged, "clean-first": mergeSelectionReasonClean},
			wantSticky:  "invalidated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			issues := cloneIssues(tt.issues)
			var state *State
			if tt.state != nil {
				state = tt.state()
			}
			priority := prioritizeReadyMergingIssues(issues, state, now, Config{MergeFairnessAge: threshold})
			gotOrder := make([]string, 0, len(issues))
			for _, issue := range issues {
				gotOrder = append(gotOrder, issue.ID)
			}
			if !reflect.DeepEqual(gotOrder, tt.wantOrder) {
				t.Fatalf("order = %#v, want %#v", gotOrder, tt.wantOrder)
			}
			if !reflect.DeepEqual(priority.reasons, tt.wantReasons) {
				t.Fatalf("reasons = %#v, want %#v", priority.reasons, tt.wantReasons)
			}
			if priority.stickyIssueID != tt.wantSticky {
				t.Fatalf("sticky issue = %q, want %q", priority.stickyIssueID, tt.wantSticky)
			}
		})
	}
}

func TestMergeWorkerHeadReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*connector.Issue)
		want   bool
	}{
		{name: "clean green current head", want: true},
		{name: "pending checks", mutate: func(issue *connector.Issue) { issue.PullRequest.CIStatus = "pending" }},
		{name: "behind green", mutate: func(issue *connector.Issue) { issue.PullRequest.MergeableState = "behind" }},
		{name: "missing required check", mutate: func(issue *connector.Issue) {
			issue.PullRequest.RequiredCheckFailures = []connector.PullRequestCheck{{Name: "Test", Status: "missing"}}
		}},
		{name: "missing head", mutate: func(issue *connector.Issue) { issue.PullRequest.HeadSHA = "" }},
		{name: "draft", mutate: func(issue *connector.Issue) { issue.PullRequest.Draft = true }},
		{name: "not merging", mutate: func(issue *connector.Issue) { issue.State = "In Progress" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			issue := nativeMergeQueueTestIssue(1325, "success")
			if tt.mutate != nil {
				tt.mutate(&issue)
			}
			if got := mergeWorkerHeadReady(issue, Config{}); got != tt.want {
				t.Fatalf("mergeWorkerHeadReady() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestDecideMergeBaseRefresh(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		mergeableState  string
		ciStatus        string
		requiredChecks  []connector.PullRequestCheck
		laneAvailable   bool
		globalAvailable bool
		want            mergeBaseRefreshDecision
	}{
		{
			name:            "behind and ready",
			mergeableState:  "behind",
			ciStatus:        "success",
			laneAvailable:   true,
			globalAvailable: true,
			want:            mergeBaseRefreshDecision{applicable: true, proceed: true},
		},
		{
			name:           "behind with pending required check",
			mergeableState: "behind",
			ciStatus:       "pending",
			requiredChecks: []connector.PullRequestCheck{{Name: "Portability Verify", Status: "in_progress"}},
			laneAvailable:  true,
			want:           mergeBaseRefreshDecision{applicable: true, reason: mergeBaseRefreshRequiredChecksPending},
		},
		{
			name:            "behind with pending optional check",
			mergeableState:  "behind",
			ciStatus:        "pending",
			laneAvailable:   true,
			globalAvailable: true,
			want:            mergeBaseRefreshDecision{applicable: true, proceed: true},
		},
		{
			name:            "behind with occupied merge lane",
			mergeableState:  "behind",
			ciStatus:        "success",
			globalAvailable: true,
			want:            mergeBaseRefreshDecision{applicable: true, reason: mergeBaseRefreshLaneUnavailable},
		},
		{
			name:           "behind without global capacity",
			mergeableState: "behind",
			ciStatus:       "success",
			laneAvailable:  true,
			want:           mergeBaseRefreshDecision{applicable: true, reason: mergeBaseRefreshGlobalUnavailable},
		},
		{
			name:            "not behind",
			mergeableState:  "clean",
			ciStatus:        "success",
			laneAvailable:   true,
			globalAvailable: true,
			want:            mergeBaseRefreshDecision{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			issue := nativeMergeQueueTestIssue(1692, tt.ciStatus)
			issue.PullRequest.MergeableState = tt.mergeableState
			issue.PullRequest.RequiredCheckFailures = tt.requiredChecks
			got := decideMergeBaseRefresh(issue, tt.laneAvailable, tt.globalAvailable)
			if got != tt.want {
				t.Fatalf("decideMergeBaseRefresh() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestMergeWorkerDispatchCandidatesSelectsUpToStateCapacity(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 30, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 3,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 3,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	phoneHeadCreatedAt := now.Add(-3 * time.Hour)
	phoneSiblingCreatedAt := now.Add(-2 * time.Hour)
	outletCreatedAt := now.Add(-time.Hour)
	phoneHead := autoPromoteTickIssue("issue-phone-head", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	phoneHead.State = "Merging"
	phoneHead.Identifier = "digitaldrywood/creswoodcorners-phone#66"
	phoneHead.CreatedAt = &phoneHeadCreatedAt
	phoneSibling := autoPromoteTickIssue("issue-phone-sibling", []string{"bug"}, &connector.PullRequest{
		Number:         76,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	phoneSibling.State = "Merging"
	phoneSibling.Identifier = "digitaldrywood/creswoodcorners-phone#68"
	phoneSibling.CreatedAt = &phoneSiblingCreatedAt
	outlet := autoPromoteTickIssue("issue-outlet-head", []string{"bug"}, &connector.PullRequest{
		Number:         89,
		URL:            "https://github.test/digitaldrywood/creswoodcornersoutlet/pull/89",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	outlet.State = "Merging"
	outlet.Identifier = "digitaldrywood/creswoodcornersoutlet#89"
	outlet.CreatedAt = &outletCreatedAt
	state := newState(cfg)
	orch := &Orchestrator{cfg: cfg}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{phoneSibling, outlet, phoneHead}, now)
	gotIDs := make([]string, 0, len(got))
	for _, issue := range got {
		gotIDs = append(gotIDs, issue.ID)
	}
	wantIDs := []string{"issue-phone-head", "issue-phone-sibling", "issue-outlet-head"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("mergeWorkerDispatchCandidates() ids = %#v, want %#v", gotIDs, wantIDs)
	}
}

func TestMergeWorkerDispatchCandidatesSkipsNotReadyQueueHead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 45, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 3,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 3,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	phoneHeadCreatedAt := now.Add(-3 * time.Hour)
	phoneSiblingCreatedAt := now.Add(-2 * time.Hour)
	outletCreatedAt := now.Add(-time.Hour)
	phoneHead := autoPromoteTickIssue("issue-phone-head-hydration-blocked", []string{"bug"}, &connector.PullRequest{
		Number:                     75,
		URL:                        "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:                      "OPEN",
		MergeableState:             "clean",
		CIStatus:                   "success",
		HeadSHA:                    "head-phone-blocked",
		HydrationUnavailableReason: connector.PullRequestHydrationReasonSecondaryThrottled,
	})
	phoneHead.State = "Merging"
	phoneHead.Identifier = "digitaldrywood/creswoodcorners-phone#66"
	phoneHead.CreatedAt = &phoneHeadCreatedAt
	phoneSibling := autoPromoteTickIssue("issue-phone-sibling-ready", []string{"bug"}, &connector.PullRequest{
		Number:         76,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "head-phone-ready",
	})
	phoneSibling.State = "Merging"
	phoneSibling.Identifier = "digitaldrywood/creswoodcorners-phone#68"
	phoneSibling.CreatedAt = &phoneSiblingCreatedAt
	outlet := autoPromoteTickIssue("issue-outlet-head-ready", []string{"bug"}, &connector.PullRequest{
		Number:         89,
		URL:            "https://github.test/digitaldrywood/creswoodcornersoutlet/pull/89",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "head-outlet-ready",
	})
	outlet.State = "Merging"
	outlet.Identifier = "digitaldrywood/creswoodcornersoutlet#89"
	outlet.CreatedAt = &outletCreatedAt
	state := newState(cfg)
	orch := &Orchestrator{cfg: cfg}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{phoneSibling, outlet, phoneHead}, now)
	gotIDs := make([]string, 0, len(got))
	for _, issue := range got {
		gotIDs = append(gotIDs, issue.ID)
	}
	wantIDs := []string{"issue-phone-sibling-ready", "issue-outlet-head-ready"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("mergeWorkerDispatchCandidates() ids = %#v, want %#v", gotIDs, wantIDs)
	}
}

func TestMergeWorkerDispatchCandidatesWaitsWhenMergingLaneFull(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 2,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	running := autoPromoteTickIssue("issue-running-merge", []string{"bug"}, &connector.PullRequest{
		Number:         72,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/72",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	running.State = "Merging"
	running.Identifier = "digitaldrywood/creswoodcorners-phone#72"
	waiting := autoPromoteTickIssue("issue-waiting-merge", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcornersoutlet/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	waiting.State = "Merging"
	waiting.Identifier = "digitaldrywood/creswoodcornersoutlet#75"
	state := newState(cfg)
	state.Running[running.ID] = Running{
		Issue:     cloneIssue(running),
		StartedAt: now.Add(-time.Minute),
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:    cfg,
		logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}

	got := orch.mergeWorkerDispatchCandidates(&state, []connector.Issue{waiting}, now)
	if len(got) != 0 {
		t.Fatalf("mergeWorkerDispatchCandidates() = %#v, want none while Merging lane is full", got)
	}
	logText := logs.String()
	for _, fragment := range []string{
		"merge_worker_slot_wait",
		"reason=project_state_capacity_full",
		"project_state_capacity=1",
		"project_state_used=1",
		"project_state_available=0",
		"pull_request_number=75",
	} {
		if !strings.Contains(logText, fragment) {
			t.Fatalf("logs %q missing fragment %q", logText, fragment)
		}
	}
	if strings.Contains(logText, "merge_worker_pickup") {
		t.Fatalf("logs %q contain merge_worker_pickup, want wait telemetry without pickup", logText)
	}
}

func TestFetchTickIssuesIncludesMergingStatusHydrationWhenMergingLaneFull(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 5, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 2,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	running := autoPromoteTickIssue("issue-running-merge", []string{"bug"}, &connector.PullRequest{
		Number:         72,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/72",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	running.State = "Merging"
	stale := autoPromoteTickIssue("issue-stale-merge", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	stale.State = "Merging"
	tracker := &autoPromoteTickConnector{
		stateIssues:           []connector.Issue{running, stale},
		candidateIssues:       []connector.Issue{},
		candidateIssuesSet:    true,
		fetchByStatesRequests: nil,
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	state := newState(cfg)
	state.Running[running.ID] = Running{
		Issue:     cloneIssue(running),
		StartedAt: now.Add(-time.Minute),
	}

	fetched, ok := orch.fetchTickIssues(context.Background(), &state, now, githubBudgetReserveDecision{}, nil)
	if !ok {
		t.Fatal("fetchTickIssues() ok = false, want true")
	}
	if !fetched.statusOK {
		t.Fatal("fetchTickIssues().statusOK = false, want true")
	}
	if len(tracker.candidateByStates) != 1 {
		t.Fatalf("FetchCandidateIssuesByStates requests = %#v, want one candidate fetch", tracker.candidateByStates)
	}
	for _, stateName := range tracker.candidateByStates[0] {
		if normalizeState(stateName) == normalizeState(autoPromoteMergingState) {
			t.Fatalf("FetchCandidateIssuesByStates states = %#v, want Merging omitted while lane is full", tracker.candidateByStates[0])
		}
	}
	if len(tracker.fetchByStatesRequests) != 1 {
		t.Fatalf("FetchIssuesByStates requests = %#v, want one observed status fetch", tracker.fetchByStatesRequests)
	}
	mergingFetched := false
	for _, stateName := range tracker.fetchByStatesRequests[0] {
		if normalizeState(stateName) == normalizeState(autoPromoteMergingState) {
			mergingFetched = true
		}
	}
	if !mergingFetched {
		t.Fatalf("FetchIssuesByStates states = %#v, want Merging included while lane is full", tracker.fetchByStatesRequests[0])
	}
	if got := len(issuesInStates(fetched.status, []string{autoPromoteMergingState})); got != 2 {
		t.Fatalf("Merging status issue count = %d, want 2", got)
	}
}

func TestTickPreservesDueMergingRetryWhenLaneFullAndCandidateFetchOmitted(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 7, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 2,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		FailureRetryBaseDelay: time.Minute,
		MaxRetryBackoff:       time.Hour,
		ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:        []string{"Done", "Cancelled"},
	})
	running := autoPromoteTickIssue("issue-running-merge", []string{"bug"}, &connector.PullRequest{
		Number:         72,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/72",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	running.State = "Merging"
	retrying := autoPromoteTickIssue("issue-retrying-merge", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	retrying.State = "Merging"
	tracker := &autoPromoteTickConnector{
		stateIssues:        []connector.Issue{running, retrying},
		candidateIssues:    []connector.Issue{},
		candidateIssuesSet: true,
	}
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	state := newState(cfg)
	state.Running[running.ID] = Running{
		Issue:     cloneIssue(running),
		StartedAt: now.Add(-time.Minute),
	}
	state.Claimed[retrying.ID] = Claimed{
		Issue:     cloneIssue(retrying),
		ClaimedAt: now.Add(-time.Minute),
	}
	state.Retry[retrying.ID] = Retry{
		Issue:   cloneIssue(retrying),
		Attempt: 2,
		DueAt:   now.Add(-time.Second),
		Error:   "run agent turn: stream turn: EOF",
	}

	orch.tick(context.Background(), &state, now)

	if len(tracker.candidateByStates) != 1 {
		t.Fatalf("FetchCandidateIssuesByStates requests = %#v, want one candidate fetch", tracker.candidateByStates)
	}
	for _, stateName := range tracker.candidateByStates[0] {
		if normalizeState(stateName) == normalizeState(autoPromoteMergingState) {
			t.Fatalf("FetchCandidateIssuesByStates states = %#v, want Merging omitted while lane is full", tracker.candidateByStates[0])
		}
	}
	if retry, ok := state.Retry[retrying.ID]; !ok {
		t.Fatalf("Retry[%q] missing while Merging lane is full", retrying.ID)
	} else if retry.Attempt != 2 || retry.Error != "run agent turn: stream turn: EOF" {
		t.Fatalf("Retry[%q] = %#v, want original retry preserved", retrying.ID, retry)
	}
	if _, ok := state.Claimed[retrying.ID]; !ok {
		t.Fatalf("Claimed[%q] missing while Merging lane is full", retrying.ID)
	}
	if _, ok := state.Running[retrying.ID]; ok {
		t.Fatalf("Running[%q] present while Merging lane is full", retrying.ID)
	}
}

func TestHandleRunResultBlocksMergeWorkerAfterRepeatedInterruptedSessions(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 25, 21, 10, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents:   1,
		FailureRetryBaseDelay: time.Minute,
		MaxRetryBackoff:       time.Hour,
		ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:        []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-exhausted-merge", []string{"bug"}, &connector.PullRequest{
		Number:         72,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/72",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.State = "Merging"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Running[issue.ID] = Running{TurnCount: 1,
		Issue:     cloneIssue(issue),
		Attempt:   3,
		StartedAt: now.Add(-time.Minute),
	}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Err:         errors.New("codex turn failed: status interrupted: null"),
	})

	retry, ok := state.Retry[issue.ID]
	if !ok || !retry.DueAt.After(now) || retry.DueAt.After(now.Add(cfg.MaxRetryBackoff)) || retry.Error == "" {
		t.Fatalf("exhausted merge lost bounded retry: %+v", retry)
	}
	if len(state.Blocked) != 0 {
		t.Fatal("merge failure entered Blocked")
	}
	for _, update := range tracker.updates {
		if update.state == blockedStatusState {
			t.Fatal("merge failure wrote Blocked")
		}
	}
}

func TestHandleRunResultRetriesMergeWorkerWhenRunCompletesWithoutTerminalState(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 13, 15, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents:   1,
		FailureRetryBaseDelay: time.Minute,
		MaxRetryBackoff:       time.Hour,
		ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:        []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-incomplete-merge", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.State = "Merging"
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}},
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Running[issue.ID] = Running{
		Issue:      cloneIssue(issue),
		Attempt:    1,
		StartedAt:  now.Add(-time.Minute),
		WorkerHost: "worker-a",
	}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Result:      runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
	})

	if _, ok := state.Completed[issue.ID]; ok {
		t.Fatalf("Completed[%q] present after incomplete merge worker result", issue.ID)
	}
	if _, ok := state.Running[issue.ID]; ok {
		t.Fatalf("Running[%q] present after incomplete merge worker result", issue.ID)
	}
	retry, ok := state.Retry[issue.ID]
	if !ok {
		t.Fatalf("Retry[%q] missing after incomplete merge worker result", issue.ID)
	}
	if retry.Attempt != 2 {
		t.Fatalf("Retry[%q].Attempt = %d, want 2", issue.ID, retry.Attempt)
	}
	if retry.WorkerHost != "worker-a" {
		t.Fatalf("Retry[%q].WorkerHost = %q, want worker-a", issue.ID, retry.WorkerHost)
	}
	if retry.Error != "merge worker completed without reaching a terminal issue or pull request state" {
		t.Fatalf("Retry[%q].Error = %q", issue.ID, retry.Error)
	}
	if delay := retry.DueAt.Sub(now); delay < 2*time.Minute-2*time.Minute/8 || delay > 2*time.Minute {
		t.Fatalf("Retry[%q].DueAt = %v, want %v", issue.ID, retry.DueAt, now.Add(time.Minute*2))
	}
	for _, fragment := range []string{
		"merge_worker_failure",
		"reason=terminal_state_missing",
		"completed without reaching a terminal issue or pull request state",
		"pull_request_number=75",
	} {
		if !strings.Contains(logs.String(), fragment) {
			t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
		}
	}
}

func TestHandleRunResultProgrammaticallyMergesCleanMergeWorkerWithoutTerminalState(t *testing.T) {
	t.Parallel()

	// Replays #3445/#3465's recorded worker completion and actual integration,
	// then the same delay across Chicago midnight. Catches backdated delivery.
	for _, tt := range []struct {
		name             string
		worker, delivery time.Time
	}{
		{"recorded audit", time.Date(2026, 9, 30, 19, 35, 28, 0, time.UTC), time.Date(2026, 9, 30, 19, 40, 7, 0, time.UTC)},
		{"Chicago midnight", time.Date(2026, 10, 1, 4, 59, 0, 0, time.UTC), time.Date(2026, 10, 1, 5, 3, 39, 0, time.UTC)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := tt.worker
			clock := now
			backend := newRuntimeFixture()
			receipts := &efficiencyRecorderSpy{}
			cfg := normalizeConfig(Config{
				MaxConcurrentAgents:   1,
				FailureRetryBaseDelay: time.Minute,
				MaxRetryBackoff:       time.Hour,
				MergeMethod:           "merge",
				ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
				TerminalStates:        []string{"Done", "Cancelled"},
			})
			issue := autoPromoteTickIssue("issue-clean-merge", []string{"bug"}, &connector.PullRequest{
				Number:         76,
				URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
				State:          "OPEN",
				MergeableState: "clean",
				CIStatus:       "success",
				HeadSHA:        "head-clean",
			})
			issue.State = "Merging"
			issue.Identifier = "digitaldrywood/creswoodcorners-phone#68"
			tracker := &autoPromoteTickMergeConnector{
				autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}},
			}
			tracker.afterHydrate = func() { clock = now.Add(time.Minute) }
			tracker.afterMerge = func() { clock = tt.delivery }
			var logs strings.Builder
			orch := &Orchestrator{
				cfg:             cfg,
				now:             func() time.Time { return clock },
				workflowMetrics: backend,
				workAttempts:    backend,
				efficiency:      receipts,
				connector:       tracker,
				logger:          slog.New(slog.NewTextHandler(&logs, nil)),
			}
			state := newState(cfg)
			state.MergeTimings[issue.ID] = MergeTiming{EnteredMergingAt: now.Add(-time.Minute), MergeStartedAt: now.Add(-time.Minute)}
			attemptID, err := backend.StartWorkAttempt(t.Context(), store.WorkAttemptStart{ProjectID: defaultWorkflowMetricsProjectID, IssueID: issue.ID, WorkerType: "codex", Lane: "Merging", AttemptNumber: 1, StartedAt: now.Add(-time.Minute), LeaseExpiresAt: now.Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			state.Running[issue.ID] = Running{
				WorkAttemptID: attemptID,
				Issue:         cloneIssue(issue),
				Attempt:       1,
				StartedAt:     now.Add(-time.Minute),
				WorkerHost:    "worker-a",
				TurnCount:     3,
				LastEvent:     "workpad_update",
				LastMessage:   "validated current-head CI and updated the Workpad, but left the PR open",
			}
			state.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), ClaimedAt: now.Add(-time.Minute)}

			orch.handleRunResult(context.Background(), &state, runpkg.Completion{
				IssueID:     issue.ID,
				CompletedAt: now,
				Result: runpkg.RunResult{
					FinalState: runpkg.FinalStateCompleted,
					Output:     "validated current-head CI and updated the Workpad",
				},
			})

			if len(tracker.merges) != 1 {
				t.Fatalf("merges = %#v, want one programmatic merge", tracker.merges)
			}
			if got := tracker.merges[0]; got.repository != "digitaldrywood/creswoodcorners-phone" || got.number != 76 || got.headSHA != "head-clean" || got.method != "merge" {
				t.Fatalf("merge request = %#v, want repository digitaldrywood/creswoodcorners-phone PR 76 head-clean using merge", got)
			}
			if got := tracker.hydrations; !reflect.DeepEqual(got, []autoPromoteTickHydration{{
				issueID:    issue.ID,
				repository: "digitaldrywood/creswoodcorners-phone",
				number:     76,
			}}) {
				t.Fatalf("hydrations = %#v, want fresh PR hydration", got)
			}
			if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Done"}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("updates = %#v, want %#v", got, want)
			}
			if _, ok := state.Retry[issue.ID]; ok {
				t.Fatalf("Retry[%q] present after programmatic merge", issue.ID)
			}
			if _, ok := state.Running[issue.ID]; ok {
				t.Fatalf("Running[%q] present after programmatic merge", issue.ID)
			}
			if _, ok := state.Claimed[issue.ID]; ok {
				t.Fatalf("Claimed[%q] present after programmatic merge", issue.ID)
			}
			completed, ok := state.Completed[issue.ID]
			if !ok {
				t.Fatalf("Completed[%q] missing after programmatic merge", issue.ID)
			}
			if completed.FinalState != "Done" {
				t.Fatalf("Completed[%q].FinalState = %q, want Done", issue.ID, completed.FinalState)
			}
			if completed.Issue.PullRequest == nil || completed.Issue.PullRequest.State != "MERGED" {
				t.Fatalf("Completed[%q].Issue.PullRequest = %#v, want merged PR", issue.ID, completed.Issue.PullRequest)
			}
			for _, fragment := range []string{"merge_worker_programmatic_merge", "merge_worker_success"} {
				if !strings.Contains(logs.String(), fragment) {
					t.Fatalf("logs %q missing fragment %q", logs.String(), fragment)
				}
			}
			if strings.Contains(logs.String(), "terminal_state_missing") {
				t.Fatalf("logs %q contain terminal_state_missing", logs.String())
			}

			attempt, err := backend.WorkAttempt(t.Context(), attemptID)
			if err != nil || !attempt.CompletedAt.Equal(now) {
				t.Fatalf("worker completed=%s err=%v, want %s", attempt.CompletedAt, err, now)
			}
			timeline, err := backend.IssueWorkflowTimeline(t.Context(), store.IssueIdentity{ProjectID: defaultWorkflowMetricsProjectID, IssueID: issue.ID})
			if err != nil {
				t.Fatal(err)
			}
			foundSource := false
			for _, phase := range timeline.Events {
				if phase.PhaseName == "Done" && strings.Contains(phase.MetadataJSON, `"delivery_time_source":"post_api_observation"`) {
					foundSource = true
				}
			}
			if !foundSource {
				t.Fatal("post-API delivery attribution missing")
			}
			if completed.Issue.PullRequest.MergedAt != nil {
				t.Fatal("fabricated forge merge time")
			}
			if !completed.CompletedAt.Equal(tt.delivery) || !completed.MergeTiming.MergedAt.Equal(tt.delivery) {
				t.Fatalf("completion=%s merge=%s, want delivery %s", completed.CompletedAt, completed.MergeTiming.MergedAt, tt.delivery)
			}
			if completed.MergeTiming.TotalMergingSeconds != int64(tt.delivery.Sub(now.Add(-time.Minute))/time.Second) {
				t.Fatalf("merge duration = %#v", completed.MergeTiming)
			}
			write, result, err := backend.LatestLaneWrite(t.Context(), store.IssueIdentity{ProjectID: defaultWorkflowMetricsProjectID, IssueID: issue.ID})
			if err != nil || result != "applied" || !write.WrittenAt.Equal(tt.delivery) {
				t.Fatalf("write=%#v result=%s err=%v", write, result, err)
			}
			if receipts.calls != 1 || receipts.completion.IssueID != issue.ID || !receipts.completion.CompletedAt.Equal(tt.delivery) {
				t.Fatalf("receipt completion=%#v calls=%d", receipts.completion, receipts.calls)
			}
		})
	}
}

func TestHandleRunResultDoesNotProgrammaticallyMergeWhenFreshPullRequestNoLongerGreen(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 13, 15, 45, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents:   1,
		FailureRetryBaseDelay: time.Minute,
		MaxRetryBackoff:       time.Hour,
		ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:        []string{"Done", "Cancelled"},
	})
	runningIssue := autoPromoteTickIssue("issue-stale-merge-pr", []string{"bug"}, &connector.PullRequest{
		Number:         76,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "stale-head",
	})
	runningIssue.State = "Merging"
	runningIssue.Identifier = "digitaldrywood/creswoodcorners-phone#68"
	refreshedIssue := cloneIssue(runningIssue)
	refreshedIssue.PullRequest = nil
	hydratedIssue := cloneIssue(runningIssue)
	hydratedIssue.PullRequest.CIStatus = "failure"
	hydratedIssue.PullRequest.HeadSHA = "fresh-head"
	tracker := &autoPromoteTickMergeConnector{
		autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{refreshedIssue}},
		hydratedIssues:           []connector.Issue{hydratedIssue},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Running[runningIssue.ID] = Running{
		Issue:      cloneIssue(runningIssue),
		Attempt:    1,
		StartedAt:  now.Add(-time.Minute),
		WorkerHost: "worker-a",
	}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     runningIssue.ID,
		CompletedAt: now,
		Result: runpkg.RunResult{
			FinalState: runpkg.FinalStateCompleted,
			Output:     "validated current-head CI and updated the Workpad",
		},
	})

	if len(tracker.merges) != 0 {
		t.Fatalf("merges = %#v, want none when fresh PR status is not green", tracker.merges)
	}
	if got := tracker.hydrations; !reflect.DeepEqual(got, []autoPromoteTickHydration{{
		issueID:    runningIssue.ID,
		repository: "digitaldrywood/creswoodcorners-phone",
		number:     76,
	}}) {
		t.Fatalf("hydrations = %#v, want fresh PR hydration", got)
	}
	if got := tracker.updates; len(got) != 0 {
		t.Fatalf("updates = %#v, want none when fresh PR status is not green", got)
	}
	retry, ok := state.Retry[runningIssue.ID]
	if !ok {
		t.Fatalf("Retry[%q] missing after fresh PR status prevented programmatic merge", runningIssue.ID)
	}
	if retry.Attempt != 2 {
		t.Fatalf("Retry[%q].Attempt = %d, want 2", runningIssue.ID, retry.Attempt)
	}
	if !strings.Contains(logs.String(), "reason=terminal_state_missing") {
		t.Fatalf("logs %q missing terminal_state_missing retry", logs.String())
	}
}

func TestHandleRunResultAbandonsIncompleteMergeWorkerWhileDraining(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 13, 16, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:      []string{"Done", "Cancelled"},
		Claiming: ClaimingConfig{
			Enabled:    true,
			LeaseField: "Lease",
		},
	})
	issue := autoPromoteTickIssue("issue-incomplete-merge-drain", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
		HeadSHA:        "head-clean",
	})
	issue.State = "Merging"
	issue.Identifier = "digitaldrywood/creswoodcorners-phone#68"
	tracker := &autoPromoteTickMergeConnector{
		autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}},
	}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Draining = true
	state.Running[issue.ID] = Running{
		Issue:      cloneIssue(issue),
		Attempt:    1,
		StartedAt:  now.Add(-time.Minute),
		WorkerHost: "worker-a",
	}
	state.Claimed[issue.ID] = Claimed{Issue: cloneIssue(issue), ClaimedAt: now.Add(-time.Minute)}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Result:      runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
	})

	if _, ok := state.Running[issue.ID]; ok {
		t.Fatalf("Running[%q] present after draining incomplete merge worker result", issue.ID)
	}
	if _, ok := state.Claimed[issue.ID]; ok {
		t.Fatalf("Claimed[%q] present after draining incomplete merge worker result", issue.ID)
	}
	if _, ok := state.Retry[issue.ID]; ok {
		t.Fatalf("Retry[%q] present after draining incomplete merge worker result", issue.ID)
	}
	if len(tracker.hydrations) != 0 {
		t.Fatalf("hydrations = %#v, want none while draining", tracker.hydrations)
	}
	if len(tracker.merges) != 0 {
		t.Fatalf("merges = %#v, want none while draining", tracker.merges)
	}
	if got := tracker.setFields; !reflect.DeepEqual(got, []autoPromoteTickSetField{{
		issueID: issue.ID,
		field:   "Lease",
		value:   "",
	}}) {
		t.Fatalf("set fields = %#v, want lease release", got)
	}
	if len(tracker.comments) != 0 {
		t.Fatalf("comments = %#v, want none while draining", tracker.comments)
	}
	if len(tracker.updates) != 0 {
		t.Fatalf("updates = %#v, want none while draining", tracker.updates)
	}
	if strings.Contains(logs.String(), "terminal_state_missing") {
		t.Fatalf("logs %q contain terminal_state_missing", logs.String())
	}
}

func TestHandleRunResultCompletesMergeWorkerWhenLatestIssueIsTerminal(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 13, 18, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:      []string{"Done", "Cancelled"},
	})
	runningIssue := autoPromoteTickIssue("issue-terminal-merge", []string{"bug"}, &connector.PullRequest{
		Number:         75,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/75",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	runningIssue.State = "Merging"
	terminalIssue := cloneIssue(runningIssue)
	terminalIssue.Closed = true
	terminalIssue.ClosedReason = "completed"
	terminalIssue.PullRequest.State = "MERGED"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{terminalIssue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Running[runningIssue.ID] = Running{
		Issue:     cloneIssue(runningIssue),
		StartedAt: now.Add(-time.Minute),
	}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     runningIssue.ID,
		CompletedAt: now,
		Result:      runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
	})

	if _, ok := state.Running[runningIssue.ID]; ok {
		t.Fatalf("Running[%q] present after terminal merge worker result", runningIssue.ID)
	}
	if _, ok := state.Retry[runningIssue.ID]; ok {
		t.Fatalf("Retry[%q] present after terminal merge worker result", runningIssue.ID)
	}
	completed, ok := state.Completed[runningIssue.ID]
	if !ok {
		t.Fatalf("Completed[%q] missing after terminal merge worker result", runningIssue.ID)
	}
	if completed.FinalState != "Done" {
		t.Fatalf("Completed[%q].FinalState = %q, want Done", runningIssue.ID, completed.FinalState)
	}
	if got := tracker.updates; !reflect.DeepEqual(got, []autoPromoteTickUpdate{{issueID: runningIssue.ID, state: "Done"}}) {
		t.Fatalf("updates = %#v, want Done reconciliation", got)
	}
	if !strings.Contains(logs.String(), "merge_worker_success") {
		t.Fatalf("logs %q missing merge_worker_success", logs.String())
	}
	if strings.Contains(logs.String(), "terminal_state_missing") {
		t.Fatalf("logs %q contain terminal_state_missing", logs.String())
	}
}

func TestHandleRunResultBlocksMergeWorkerAfterRepeatedIncompleteResults(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 26, 13, 20, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		MaxConcurrentAgents:   1,
		FailureRetryBaseDelay: time.Minute,
		MaxRetryBackoff:       time.Hour,
		ActiveStates:          []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:        []string{"Done", "Cancelled"},
	})
	issue := autoPromoteTickIssue("issue-incomplete-merge-exhausted", []string{"bug"}, &connector.PullRequest{
		Number:         76,
		URL:            "https://github.test/digitaldrywood/creswoodcorners-phone/pull/76",
		State:          "OPEN",
		MergeableState: "clean",
		CIStatus:       "success",
	})
	issue.State = "Merging"
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	var logs strings.Builder
	orch := &Orchestrator{
		cfg:       cfg,
		connector: tracker,
		logger:    slog.New(slog.NewTextHandler(&logs, nil)),
	}
	state := newState(cfg)
	state.Running[issue.ID] = Running{
		Issue:     cloneIssue(issue),
		Attempt:   3,
		StartedAt: now.Add(-time.Minute),
	}

	orch.handleRunResult(context.Background(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Result:      runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
	})

	retry, ok := state.Retry[issue.ID]
	if !ok || !retry.DueAt.After(now) || retry.DueAt.After(now.Add(cfg.MaxRetryBackoff)) || retry.Error == "" {
		t.Fatalf("exhausted merge lost bounded retry: %+v", retry)
	}
	if len(state.Blocked) != 0 {
		t.Fatal("merge failure entered Blocked")
	}
	for _, update := range tracker.updates {
		if update.state == blockedStatusState {
			t.Fatal("merge failure wrote Blocked")
		}
	}
}

func TestTickAutoPromoteMergingIssueDispatchesAndClearsStaleMemory(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 23, 15, 0, 0, 0, time.UTC)
	oldReview := now.Add(-20 * time.Minute)
	issue := autoPromoteTickIssue("issue-promoted-merge", []string{"bug"}, &connector.PullRequest{
		Number:                 639,
		URL:                    "https://github.test/digitaldrywood/detent/pull/639",
		State:                  "OPEN",
		CIStatus:               "success",
		CodexReviewState:       "COMMENTED",
		CodexReviewSubmittedAt: &oldReview,
	})
	cfg := normalizeConfig(Config{
		PollInterval:        time.Minute,
		MaxConcurrentAgents: 3,
		MaxConcurrentAgentsByState: map[string]int{
			"Merging": 1,
		},
		AutoPromote: AutoPromoteConfig{
			Enabled:       true,
			QuietDuration: 10 * time.Minute,
		},
		ActiveStates:   []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates: []string{"Done", "Cancelled"},
	})
	tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	runner := newWorkerHostRunner()
	orch := &Orchestrator{
		cfg:        cfg,
		connector:  tracker,
		supervisor: newTestSupervisor(t, runner, cfg),
		runResults: make(chan runpkg.Completion, 1),
	}
	state := newState(cfg)
	state.Completed[issue.ID] = Completed{
		Issue:       cloneIssue(issue),
		CompletedAt: now.Add(-5 * time.Minute),
		FinalState:  "Human Review",
	}
	state.Claimed[issue.ID] = Claimed{
		Issue:     cloneIssue(issue),
		ClaimedAt: now.Add(-5 * time.Minute),
	}
	state.Retry[issue.ID] = Retry{
		Issue:   cloneIssue(issue),
		Attempt: 1,
		DueAt:   now.Add(time.Hour),
	}
	runningMerging := dispatchTestIssue("issue-running-merge", "Merging")
	state.Running[runningMerging.ID] = Running{Issue: runningMerging}

	orch.tick(context.Background(), &state, now)

	if got, want := tracker.updates, []autoPromoteTickUpdate{{issueID: issue.ID, state: "Merging"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("updates = %#v, want %#v", got, want)
	}
	select {
	case request := <-runner.started:
		t.Fatalf("unexpected dispatch while Merging limit is full = %#v", request)
	default:
	}
	if _, ok := state.Claimed[issue.ID]; ok {
		t.Fatalf("Claimed[%q] present after Merging auto-promote", issue.ID)
	}
	if _, ok := state.Retry[issue.ID]; ok {
		t.Fatalf("Retry[%q] present after Merging auto-promote", issue.ID)
	}

	orch.tick(context.Background(), &state, now.Add(time.Minute))

	select {
	case request := <-runner.started:
		t.Fatalf("unexpected dispatch while Merging limit is full on candidate refresh = %#v", request)
	default:
	}

	delete(state.Running, runningMerging.ID)
	orch.tick(context.Background(), &state, now.Add(2*time.Minute))

	request := receiveWorkerHostRunRequest(t, runner.started)
	if request.Issue.ID != issue.ID {
		t.Fatalf("RunRequest.Issue.ID = %q, want %q", request.Issue.ID, issue.ID)
	}
	if request.Issue.State != "Merging" {
		t.Fatalf("RunRequest.Issue.State = %q, want Merging", request.Issue.State)
	}
	if running := state.Running[issue.ID]; running.cancel != nil {
		running.cancel()
	}
	if _, ok := state.Completed[issue.ID]; ok {
		t.Fatalf("Completed[%q] present after Merging dispatch", issue.ID)
	}
}
