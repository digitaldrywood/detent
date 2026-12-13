package orchestrator

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
)

func TestSyncCIAvailability(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 8, 18, 0, 0, 0, time.UTC)
	orch := Orchestrator{cfg: normalizeConfig(Config{Project: scheduler.ProjectCandidate{ID: "detent"}})}
	state := newState(orch.cfg)
	tests := []struct {
		name   string
		issues []connector.Issue
	}{
		{
			name: "healthy CI",
			issues: []connector.Issue{
				ciAvailabilityIssue("healthy", 11, 0, nil),
			},
		},
		{
			name: "one slow check does not raise condition",
			issues: []connector.Issue{
				ciAvailabilityIssue("slow", 12, 1, []connector.PullRequestCheck{{Name: "Verify", Status: "queued", QueueSeconds: 1_800}}),
			},
		},
		{
			name: "inactive pull requests do not raise condition",
			issues: func() []connector.Issue {
				closed := ciAvailabilityIssue("closed", 15, 2, []connector.PullRequestCheck{{Name: "Verify", Status: "queued", QueueSeconds: 3_600}})
				closed.PullRequest.State = "CLOSED"
				merged := ciAvailabilityIssue("merged", 16, 3, []connector.PullRequestCheck{{Name: "Lint", Status: "queued", QueueSeconds: 2_700}})
				merged.PullRequest.State = "MERGED"
				return []connector.Issue{closed, merged}
			}(),
		},
		{
			name: "queued checks across PRs do not establish an outage",
			issues: []connector.Issue{
				ciAvailabilityIssue("first", 13, 2, []connector.PullRequestCheck{{Name: "Verify", Status: "queued", QueueSeconds: 3_600}}),
				ciAvailabilityIssue("second", 14, 3, []connector.PullRequestCheck{{Name: "Lint", Status: "queued", QueueSeconds: 2_700}}),
			},
		},
		{
			name: "recovery clears condition",
			issues: []connector.Issue{
				ciAvailabilityIssue("first", 13, 0, nil),
				ciAvailabilityIssue("second", 14, 0, nil),
			},
		},
	}

	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observedAt := now.Add(time.Duration(index) * time.Minute)
			tracker := &rateLimitConnector{stateIssues: tt.issues}
			service := newRateLimitTestOrchestrator(orch.cfg, tracker)
			service.tick(t.Context(), &state, observedAt)
			if state.CIUnavailable != nil {
				t.Fatalf("queue counts created an outage: %+v", state.CIUnavailable)
			}
		})
	}
}

func TestCIUnavailableDispatchPolicy(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 8, 18, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		Project:             scheduler.ProjectCandidate{ID: "detent"},
		MaxConcurrentAgents: 3,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
		TerminalStates:      []string{"Done", "Cancelled"},
	})
	tests := []struct {
		name          string
		condition     bool
		stateName     string
		withPR        bool
		ciStatus      string
		wantAllowed   bool
		wantSkipCause string
	}{
		{name: "unrelated merge remains eligible", condition: true, stateName: "Merging", withPR: true, ciStatus: "success", wantAllowed: true},
		{name: "Todo still dispatches while CI unavailable", condition: true, stateName: "Todo", wantAllowed: true},
		{name: "Rework can repair pending CI", condition: true, stateName: "Rework", withPR: true, wantAllowed: true},
		{name: "Rework with terminal CI dispatches while CI unavailable", condition: true, stateName: "Rework", withPR: true, ciStatus: "failure", wantAllowed: true},
		{name: "Rework without PR dispatches while CI unavailable", condition: true, stateName: "Rework", wantAllowed: true},
		{name: "merge resumes after CI recovery", stateName: "Merging", withPR: true, wantAllowed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := newState(cfg)
			if tt.condition {
				state.CIUnavailable = &CICondition{DetectedAt: now}
			}
			issue := dispatchTestIssue("issue", tt.stateName)
			if tt.withPR {
				issue = dispatchTestIssueWithPullRequest("issue", tt.stateName, "open")
				issue.PullRequest.CIStatus = tt.ciStatus
				if tt.ciStatus == "" {
					issue.PullRequest.CIStatus = "pending"
				}
			}
			decision := newDispatchPlanner(cfg).dispatchableIssueDecision(issue, &state, false, now, "")
			if decision.dispatchable != tt.wantAllowed || decision.reason != tt.wantSkipCause {
				t.Fatalf("dispatch decision = %#v, want allowed %v reason %q", decision, tt.wantAllowed, tt.wantSkipCause)
			}
		})
	}
}

func TestQueuedChecksLeaveRunningWorkAlone(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 8, 18, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		Project:             scheduler.ProjectCandidate{ID: "detent"},
		MaxConcurrentAgents: 2,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
	})
	state := newState(cfg)
	waitingCtx, waitingStop := context.WithCancelCause(context.Background())
	workingCtx, workingStop := context.WithCancelCause(context.Background())
	waiting := ciAvailabilityIssue("waiting", 21, 1, []connector.PullRequestCheck{{Name: "Verify", Status: "queued", QueueSeconds: 3_600}})
	waiting.State = "In Progress"
	working := ciAvailabilityIssue("working", 22, 1, []connector.PullRequestCheck{{Name: "Lint", Status: "queued", QueueSeconds: 3_600}})
	working.State = "In Progress"
	state.Running[waiting.ID] = Running{Issue: waiting, LastMessage: "waiting for CI checks", stop: waitingStop}
	state.Running[working.ID] = Running{Issue: working, LastMessage: "Consolidating operation decisions and checking authority", stop: workingStop}

	defer waitingStop(nil)
	defer workingStop(nil)
	issues := []connector.Issue{waiting, working}
	orch := newRateLimitTestOrchestrator(cfg, &rateLimitConnector{stateIssues: issues, issuesByID: issues})
	orch.tick(t.Context(), &state, now)
	for _, ctx := range []context.Context{waitingCtx, workingCtx} {
		if cause := context.Cause(ctx); cause != nil {
			t.Fatalf("unrelated checks stopped a worker: %v", cause)
		}
	}
}

func TestCIUnavailableCompletionResumesAfterRecovery(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 8, 18, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{
		Project:             scheduler.ProjectCandidate{ID: "detent"},
		MaxConcurrentAgents: 1,
		ActiveStates:        []string{"Todo", "In Progress", "Rework", "Merging"},
	})
	orch := Orchestrator{cfg: cfg}
	state := newState(cfg)
	state.CIUnavailable = &CICondition{DetectedAt: now.Add(-time.Hour)}
	issue := ciAvailabilityIssue("parked", 23, 1, []connector.PullRequestCheck{{Name: "Verify", Status: "queued", QueueSeconds: 3_600}})
	issue.State = "In Progress"
	running := Running{Issue: issue, Attempt: 2, WorkerHost: "worker-a"}

	if !orch.handleCIUnavailableCompletion(t.Context(), &state, runpkg.Completion{
		IssueID:     issue.ID,
		CompletedAt: now,
		Err:         runpkg.ErrCIUnavailable,
	}, running) {
		t.Fatal("handleCIUnavailableCompletion() = false, want true")
	}
	retry, ok := state.Retry[issue.ID]
	if !ok || retry.Attempt != running.Attempt || !retry.DueAt.Equal(now) || !retry.CIUnavailable {
		t.Fatalf("Retry[%q] = %#v, want parked same-attempt retry", issue.ID, retry)
	}
	_, allowed, reason := newDispatchPlanner(cfg).retryAction(&state, issue, retry, now)
	if !allowed || reason != "" {
		t.Fatalf("retry blocked by queue history: allowed %v reason %q", allowed, reason)
	}
}

func ciAvailabilityIssue(id string, number int, count int, checks []connector.PullRequestCheck) connector.Issue {
	return connector.Issue{
		ID:               id,
		Identifier:       "digitaldrywood/detent#" + id,
		Title:            id,
		State:            "Merging",
		AssignedToWorker: true,
		PRRepository:     "digitaldrywood/detent",
		PullRequest: &connector.PullRequest{
			Number:              number,
			URL:                 "https://github.com/digitaldrywood/detent/pull/" + id,
			State:               "OPEN",
			CIStatus:            "pending",
			UnstartedCheckCount: count,
			UnstartedChecks:     checks,
		},
	}
}

func TestCIUnavailableRepairImplementParity(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"In Progress", "Rework", "Merging"} {
		for _, mode := range []string{runpkg.RunModeImplement, runpkg.RunModeMerge} {
			for _, tt := range []struct {
				name    string
				pushed  bool
				message string
				phase   string
			}{
				{name: "implementing"},
				{name: "pushed", pushed: true},
				{name: "waiting phase", message: "waiting for CI", phase: "waiting_ci"},
				{name: "current head wait", message: "waiting on current-head CI", phase: "waiting_ci"},
				{name: "GitHub wait", message: "waiting for GitHub checks", phase: "waiting_ci"},
				{name: "CI tests wait", message: "Waiting for current-head CI tests", phase: "waiting_ci"},
				{name: "city approval is not CI", message: "waiting for city approval", phase: "implementing"},
				{name: "ordinary decisions", message: "Consolidating operation decisions and correcting authority", phase: "implementing"},
				{name: "source inspection", message: "Checking authorization decisions", phase: "implementing"},
				{name: "negated wait", message: "Not waiting for CI; implementing source changes", phase: "implementing"},
				{name: "local validation wait", message: "validation gate waiting: position=2", phase: "waiting_validation"},
			} {
				t.Run(fmt.Sprintf("%s/%s/%s", lane, mode, tt.name), func(t *testing.T) {
					t.Parallel()
					state := newState(normalizeConfig(Config{}))
					running := Running{Issue: connector.Issue{State: lane, PullRequest: &connector.PullRequest{UnstartedCheckCount: 1}}, Mode: mode, WorkProductPushed: tt.pushed, LastMessage: tt.message}
					if tt.phase != "" && lane != "Merging" && mode == runpkg.RunModeImplement {
						if got := runningWorkAttemptPhase(running, &state); got != tt.phase {
							t.Fatalf("phase = %q, want %q", got, tt.phase)
						}
					}

				})
			}
		}
	}
}
