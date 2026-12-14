package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/gate"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestReadyMergeAtWorkerCapacity(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		workers int
		full    bool
		outage  bool
	}{{0, true, true}, {10, true, true}, {0, false, true}, {0, false, false}, {10, true, false}} {
		t.Run(fmt.Sprintf("validation_waiters_%d_global_full_%t_outage_%t", tt.workers, tt.full, tt.outage), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{
				MaxConcurrentAgents: 10, MergeFastPathEnabled: true,
				ActiveStates: []string{"Todo", "In Progress", "Merging", "Rework"}, TerminalStates: []string{"Done"},
				Project: scheduler.ProjectCandidate{ID: "detent"},
			})
			state := providerWindowState(cfg, tt.workers)
			if tt.outage {
				state.ForgeUnavailable["github.test"] = ForgeCondition{
					Host: "github.test", Operation: "git ls-remote", ErrorClass: forgeavailability.ClassTransport,
					NextProbeAt: now.Add(time.Hour),
				}
			}
			for id, running := range state.Running {
				running.LastEvent = "validation_waiting"
				state.Running[id] = running
			}
			issue := readyMergeCapacityIssue("ready", 2371)
			limit := &controlledMergeDurationLimit{}
			tracker := &contextCheckedMergeConnector{workerLimit: limit, autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}}}
			global := scheduler.NewStrictPriority(scheduler.Config{Capacity: 1})
			globalGate := scheduler.NewGlobalDispatchGate(global)
			if tt.full {
				_, acquired, err := globalGate.TryAcquire(t.Context(), cfg.Project, scheduler.SlotRequest{State: "In Progress"}, now)
				if err != nil || !acquired {
					t.Fatalf("fill global capacity: acquired=%t err=%v", acquired, err)
				}
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker, globalDispatchGate: globalGate, mergeWorkerLimit: limit.Context, supervisor: newTestSupervisor(t, instantMergeRunner{}, cfg), runResults: make(chan runpkg.Completion, 1), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				orch.dispatchReadyIssues(ctx, &state, []connector.Issue{issue}, now)
			})
			if len(tracker.merges) != 1 {
				t.Fatalf("merges = %v, want one ready merge with %d validation waiters (global full %t)", tracker.merges, tt.workers, tt.full)
			}
			wantUsed := 0
			if tt.full {
				wantUsed = 1
			}
			if pool := globalGate.PoolSnapshot(); pool.Used != wantUsed {
				t.Fatalf("global pool used=%d, want %d", pool.Used, wantUsed)
			}
			if len(state.Running) != tt.workers || len(state.Claimed) != 0 {
				t.Fatalf("running=%d claimed=%d, want unchanged workers and released merge claim", len(state.Running), len(state.Claimed))
			}
		})
	}
}

func TestMergeControlCompletion(t *testing.T) {
	for _, tt := range []struct {
		name           string
		wait           time.Duration
		cancel         bool
		laneRetry      bool
		receiptRetry   bool
		lostResponse   bool
		staleTracker   bool
		attemptTTL     time.Duration
		heartbeatError error
		wantMerge      bool
	}{
		{name: "slow completion", wait: 70 * time.Second, wantMerge: true},
		{name: "lane write retried after merge", wait: 11 * time.Second, laneRetry: true, wantMerge: true},
		{name: "committed merge response lost", wait: 70 * time.Second, lostResponse: true, wantMerge: true},
		{name: "committed merge visible only on forge refresh", wait: 70 * time.Second, lostResponse: true, staleTracker: true, wantMerge: true},
		{name: "retained receipt read retried", wait: 11 * time.Second, receiptRetry: true, attemptTTL: time.Minute, wantMerge: true},
		{name: "caller canceled", wait: time.Second, cancel: true},
		{name: "attempt expires during pre-merge read", wait: 2 * time.Minute, attemptTTL: time.Minute, heartbeatError: errors.New("attempt heartbeat unavailable")},
		{name: "attempt retired before expiry", wait: 25 * time.Second, attemptTTL: time.Minute, heartbeatError: store.ErrNotFound},
		{name: "attempt renewal extends completion authority", wait: 2 * time.Minute, attemptTTL: time.Minute, wantMerge: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				now := time.Now()
				cfg := Config{}
				cfg.ActiveStates = []string{"Merging"}
				cfg.PollInterval = time.Second
				cfg.MergeFastPathEnabled = true
				cfg.Claiming.LeaseTTL = tt.attemptTTL
				cfg = normalizeConfig(cfg)
				issue := readyMergeCapacityIssue("ready", 1)
				issue.Identifier = "example-org/example-project#1"
				issue.PRRepository = "example-org/example-project"
				issue.PullRequest.URL = "https://github.test/example-org/example-project/pull/1"
				durableReceipt := tt.attemptTTL > 0
				current := cloneIssue(issue)
				if durableReceipt {
					current.PullRequest.State = "merged"
				}
				tracker := &mergeControlClaimConnector{
					autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{
						autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{current}},
					},
					hideMergedInTracker: tt.staleTracker || durableReceipt,
				}
				if durableReceipt {
					observed := cloneIssue(current)
					observed.State = "Done"
					tracker.hydratedIssues = []connector.Issue{observed}
				}
				if tt.receiptRetry {
					tracker.hydrateErr = errors.New("temporary merge receipt read failure")
				}
				if tt.lostResponse {
					tracker.mergeResponseError = io.ErrUnexpectedEOF
					if !tt.staleTracker {
						tracker.afterMerge = func() {
							tracker.stateIssues[0].Closed = true
							tracker.stateIssues[0].ClosedReason = "completed"
						}
					}
				}
				readStarted, releaseRead := make(chan context.Context, 1), make(chan struct{})
				tracker.hydrate = func(ctx context.Context) {
					select {
					case readStarted <- ctx:
						<-releaseRead
					default:
					}
				}
				var attempts store.WorkAttemptStore
				if durableReceipt {
					attempts = &completionAttemptRecorder{}
				}
				if tt.heartbeatError != nil {
					attempts = &unavailableMergeHeartbeat{completionAttemptRecorder: &completionAttemptRecorder{}, err: tt.heartbeatError}
				}
				manager := newHeartbeatManager(cfg, tracker, attempts, time.Now, slog.New(slog.NewTextHandler(io.Discard, nil)))
				orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, heartbeats: manager, now: time.Now, supervisor: newTestSupervisor(t, instantMergeRunner{}, cfg), logger: manager.logger}
				state := newState(cfg)
				var running Running
				if durableReceipt {
					attemptID, ok := orch.startDurableWorkAttempt(ctx, &state, issue, 1, now, "", runpkg.RunModeMerge, completionSourceStartRecord{}, cfg.Policy)
					if !ok {
						t.Fatal("start retained attempt")
					}
					running = Running{Issue: issue, Mode: runpkg.RunModeMerge, WorkAttemptID: attemptID, mergeControl: true, StartedAt: now}
					state.Running[issue.ID] = running
					orch.trackRunningHeartbeat(&state, running, Claimed{}, now)
				}
				managerDone, dispatchDone := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(managerDone)
					manager.Run(ctx)
				}()
				go func() {
					defer close(dispatchDone)
					if durableReceipt {
						orch.handleRunResult(ctx, &state, runpkg.Completion{
							IssueID: issue.ID, CompletedAt: now, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
							Request: runpkg.RunRequest{Issue: issue, WorkAttemptID: running.WorkAttemptID, Mode: runpkg.RunModeMerge},
						})
						return
					}
					orch.dispatchReadyIssues(ctx, &state, []connector.Issue{issue}, now)
				}()
				synctest.Wait()
				var readCtx context.Context
				select {
				case readCtx = <-readStarted:
				default:
					close(releaseRead)
					t.Fatal("merge completion did not reach the pre-merge read")
				}
				tracker.mu.Lock()
				if tt.laneRetry {
					tracker.updateErr = errors.New("temporary lane write failure")
				}
				tracker.mu.Unlock()
				if tt.cancel {
					cancel()
				}
				timer := time.NewTimer(tt.wait)
				<-timer.C
				synctest.Wait()
				close(releaseRead)
				<-dispatchDone
				if tt.heartbeatError != nil && !errors.Is(context.Cause(readCtx), ErrSchedulingClaimLost) {
					t.Fatalf("pre-merge read cancellation = %v, want claim lost", context.Cause(readCtx))
				}
				wantMergeCalls := 0
				if tt.wantMerge && !durableReceipt {
					wantMergeCalls = 1
				}
				if tt.laneRetry || tt.lostResponse || tt.receiptRetry {
					retry, ok := state.Retry[issue.ID]
					if !ok || !retry.CompletionDeferred || len(tracker.merges) != wantMergeCalls || tracker.stateIssues[0].State != "Merging" {
						t.Fatal("completion retry did not retain the already-merged PR")
					}
					tracker.mu.Lock()
					tracker.updateErr = nil
					tracker.hydrateErr = nil
					tracker.mu.Unlock()
					if tt.lostResponse && len(tracker.updates) != 0 {
						t.Fatalf("pending merge completion changed lanes: updates=%v", tracker.updates)
					}
					if durableReceipt {
						attempt, err := attempts.WorkAttempt(ctx, running.WorkAttemptID)
						if err != nil || attempt.Status != store.WorkAttemptStatusActive {
							t.Fatalf("pending merge completion settled early: attempt=%s error=%v", attempt.Status, err)
						}
						state = newState(cfg)
						orch.recoverDeferredCompletions(ctx, &state, []store.WorkAttempt{attempt}, time.Now())
					}
					<-time.NewTimer(time.Until(retry.DueAt)).C
					if !orch.retryDeferredCompletion(ctx, &state, issue.ID, time.Now()) {
						t.Fatal("completion owner did not finish the retained lane write")
					}
				}
				cancel()
				<-managerDone
				if tt.wantMerge {
					if len(tracker.merges) != wantMergeCalls || state.Completed[issue.ID].FinalState != "Done" || len(state.Completed) != 1 {
						t.Fatalf("merges=%v lane=%s completed=%d, want Done and %d forge writes", tracker.merges, tracker.stateIssues[0].State, len(state.Completed), wantMergeCalls)
					}
					if tt.lostResponse && len(tracker.updates) != 1 {
						t.Fatalf("lost response produced %d lane writes, want one", len(tracker.updates))
					}
					if durableReceipt {
						if len(tracker.updates) != 0 {
							t.Fatalf("observing Done wrote a lane: %v", tracker.updates)
						}
						settled, err := attempts.WorkAttempt(t.Context(), running.WorkAttemptID)
						if err != nil || settled.TerminalState != store.WorkAttemptTerminalSuccess {
							t.Fatalf("original attempt did not complete successfully: state=%s error=%v", settled.TerminalState, err)
						}
					}
				} else if len(tracker.merges) != 0 || len(tracker.updates) != 0 {
					t.Fatalf("writes after completion lost authority: merges=%v lanes=%v", tracker.merges, tracker.updates)
				}
			})
		})
	}
}

type unavailableMergeHeartbeat struct {
	*completionAttemptRecorder
	err error
}

func (s *unavailableMergeHeartbeat) RecordWorkAttemptHeartbeat(context.Context, store.WorkAttemptHeartbeat) error {
	return s.err
}

func TestDelayedTerminalMergeCompletionChecksOriginalRevision(t *testing.T) {
	for _, change := range []string{"unchanged", "repository", "number", "head", "base repository", "base branch", "missing base branch"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				cfg := normalizeConfig(Config{ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}})
				checked := readyMergeCapacityIssue("item", 1)
				checked.Identifier = "example-org/example-project#1"
				checked.PRRepository = "example-org/example-project"
				checked.PullRequest.URL = "https://github.test/example-org/example-project/pull/1"
				readStarted, releaseRead := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(releaseRead) })
				defer release()
				tracker := &mergeControlClaimConnector{
					autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{
						autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{checked}},
					},
					beforeRead: sync.OnceFunc(func() {
						close(readStarted)
						<-releaseRead
					}),
				}
				orch := &Orchestrator{cfg: cfg, connector: tracker, now: time.Now}
				state := newState(cfg)
				running := Running{Issue: checked, Mode: runpkg.RunModeMerge, mergeControl: true}
				state.Running[checked.ID] = running
				event := runpkg.Completion{
					IssueID: checked.ID, Request: runpkg.RunRequest{Issue: checked, Mode: runpkg.RunModeMerge},
					CompletedAt: now, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
				}
				handled := make(chan bool, 1)
				go func() {
					handled <- orch.completeLatestTerminalMergeWorkerResult(t.Context(), &state, event, running)
				}()
				synctest.Wait()
				select {
				case <-readStarted:
				default:
					t.Fatal("completion did not start the tracker read")
				}
				<-time.After(45 * time.Second)
				current := cloneIssue(checked)
				current.PullRequest.State = "merged"
				switch change {
				case "repository":
					current.PRRepository = "example-org/other-project"
				case "number":
					current.PullRequest.Number++
				case "head":
					current.PullRequest.HeadSHA = "replacement-head"
				case "base repository":
					current.PullRequest.BaseRepository = "example-org/other-project"
				case "base branch":
					current.PullRequest.BaseRef = "release"
				case "missing base branch":
					current.PullRequest.BaseRef = ""
				}
				tracker.stateIssues[0] = current
				release()
				if !<-handled {
					t.Fatal("terminal merge completion was not handled")
				}
				if change == "unchanged" {
					if len(tracker.updates) != 1 || tracker.stateIssues[0].State != "Done" || len(state.Completed) != 1 {
						t.Fatalf("checked merge did not complete once: updates=%v completed=%d", tracker.updates, len(state.Completed))
					}
					return
				}
				retry := state.Retry[checked.ID]
				if len(tracker.updates) != 0 || len(state.Completed) != 0 || retry.Wait.Kind != retryWaitCurrentHeadCI ||
					pullRequestRepository(retry.Issue) != pullRequestRepository(current) || pullRequestNumber(retry.Issue) != pullRequestNumber(current) ||
					retry.Issue.PullRequest == nil || retry.Issue.PullRequest.HeadSHA != current.PullRequest.HeadSHA ||
					retry.Issue.PullRequest.BaseRef != current.PullRequest.BaseRef || retry.Issue.PullRequest.BaseRepository != current.PullRequest.BaseRepository {
					t.Fatalf("replacement revision must require a fresh merge decision: updates=%v completed=%d retry kind=%q", tracker.updates, len(state.Completed), retry.Wait.Kind)
				}
			})
		})
	}
}

func TestLegacyDeferredMergeChecksOriginalRevision(t *testing.T) {
	for _, change := range []string{"unchanged", "head", "repository", "number", "strict base"} {
		t.Run(change, func(t *testing.T) {
			now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
			cfg := normalizeConfig(Config{ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}, MergeFastPathEnabled: true})
			original := readyMergeCapacityIssue("ready", 1)
			original.Identifier = "example-org/example-project#1"
			original.PRRepository = "example-org/example-project"
			original.PullRequest.URL = "https://github.test/example-org/example-project/pull/1"
			current := cloneIssue(original)
			switch change {
			case "head":
				current.PullRequest.HeadSHA = "new-head"
			case "repository":
				current.PRRepository = "example-org/other-project"
			case "number":
				current.PullRequest.Number++
			case "strict base":
				current.PullRequest.BaseBranchStrict = true
			}
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{current}}}
			orch := &Orchestrator{cfg: cfg, connector: tracker, now: func() time.Time { return now }}
			event := runpkg.Completion{
				IssueID: original.ID, Request: runpkg.RunRequest{Issue: original, Mode: runpkg.RunModeMerge},
				CompletedAt: now, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted, Output: "merge_control_checked_head"},
			}
			record := newDeferredCompletion(event, Running{Issue: original, Mode: runpkg.RunModeMerge}, errors.New("tracker unavailable"), now)
			record.MergeControl = nil
			metadata, err := deferredCompletionMetadataJSON(record)
			if err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Minute)
			state := newState(cfg)
			orch.recoverDeferredCompletions(t.Context(), &state, []store.WorkAttempt{{Phase: deferredCompletionPhase, WorkerMetadataJSON: metadata}}, now)
			orch.retryDeferredCompletion(t.Context(), &state, original.ID, now)
			if change != "unchanged" {
				if len(tracker.merges) != 0 || state.Retry[original.ID].Wait.Kind != retryWaitCurrentHeadCI {
					t.Fatalf("changed revision must require a fresh merge decision: merges=%v retry=%+v", tracker.merges, state.Retry[original.ID])
				}
			} else if len(tracker.merges) != 1 || tracker.merges[0].headSHA != original.PullRequest.HeadSHA {
				t.Fatalf("matching revision did not merge once: %v", tracker.merges)
			}
		})
	}
}

func TestLeaseBoundCompletionCannotStartDirectForgeMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const attemptID = 17
		now := time.Now()
		issue := readyMergeCapacityIssue("ready", 1)
		cfg := normalizeConfig(Config{ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}})
		started := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		tracker := &mergeControlClaimConnector{
			autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{
				autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{cloneIssue(issue)}},
			},
			hydrate: func(context.Context) {},
			beforeWrite: func() {
				close(started)
				<-release
			},
		}
		manager := newHeartbeatManager(cfg, tracker, nil, time.Now, nil)
		manager.upsert(heartbeatTarget{
			issueID: issue.ID, attemptDeadline: now.Add(time.Minute),
			workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: attemptID},
		})
		orch := &Orchestrator{cfg: cfg, connector: tracker, heartbeats: manager, now: time.Now}
		state := newState(cfg)
		running := Running{Issue: issue, Mode: runpkg.RunModeMerge, WorkAttemptID: attemptID, legacyDeferredMerge: true}
		event := runpkg.Completion{
			IssueID: issue.ID, Request: runpkg.RunRequest{Issue: issue, Mode: runpkg.RunModeMerge, WorkAttemptID: attemptID},
			CompletedAt: now, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
		}
		done := make(chan bool, 1)
		go func() { done <- orch.completeProgrammaticMergeWorkerResult(t.Context(), &state, event, running, issue) }()
		synctest.Wait()
		select {
		case <-started:
			<-time.After(time.Minute)
			unblock()
			<-done
			t.Fatalf("forge received a lease-bound merge that could commit after handoff: merges=%v", tracker.merges)
		default:
		}
		if !<-done || len(tracker.merges) != 0 || len(tracker.updates) != 0 {
			t.Fatalf("lease-bound completion reached the forge or changed lanes: merges=%v updates=%v", tracker.merges, tracker.updates)
		}
	})
}

func TestLegacyMergeRejectsUnfencedMutations(t *testing.T) {
	for _, operation := range []string{"retargeted merge", "successor lane", "successor lane with missing checks"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				issue := readyMergeCapacityIssue("ready", 1)
				issue.Identifier = "example-org/example-project#1"
				issue.PRRepository = "example-org/example-project"
				issue.PullRequest.URL = "https://github.test/example-org/example-project/pull/1"
				cfg := normalizeConfig(Config{ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}})
				started, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				current := cloneIssue(issue)
				if operation == "successor lane" {
					current.PullRequest.State = "merged"
				}
				if operation == "successor lane with missing checks" {
					cfg.AutoPromote.Gate.RequiredStatusChecks = []string{"verify"}
					current.PullRequest.CIStatus = "failure"
					current.PullRequest.RequiredCheckFailures = []connector.PullRequestCheck{{Name: "verify", Status: "missing"}}
				}
				tracker := &unfencedMergeMutationConnector{current: current, started: started, release: release}
				tracker.Connector = &autoPromoteTickConnector{stateIssues: []connector.Issue{current}}
				orch := &Orchestrator{cfg: cfg, connector: tracker, now: time.Now}
				state := newState(cfg)
				running := Running{Issue: issue, Mode: runpkg.RunModeMerge, Attempt: 2, legacyDeferredMerge: true}
				if operation != "retargeted merge" {
					running.WorkAttemptID = 17
					orch.heartbeats = newHeartbeatManager(cfg, tracker, nil, time.Now, nil)
					orch.heartbeats.upsert(heartbeatTarget{
						issueID:              issue.ID,
						workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: running.WorkAttemptID, LeaseExpiresAt: now.Add(time.Minute)},
					})
				}
				event := runpkg.Completion{
					IssueID: issue.ID, Request: runpkg.RunRequest{Issue: issue, WorkAttemptID: running.WorkAttemptID, Mode: runpkg.RunModeMerge},
					CompletedAt: now, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted},
				}
				ctx, unbind := orch.heartbeats.bindCompletion(t.Context(), issue.ID, running.WorkAttemptID)
				defer unbind()
				done := make(chan bool, 1)
				go func() { done <- orch.completeProgrammaticMergeWorkerResult(ctx, &state, event, running, issue) }()
				synctest.Wait()
				requestAccepted := false
				select {
				case <-started:
					requestAccepted = true
				default:
				}
				<-time.After(time.Minute)
				if orch.heartbeats != nil {
					orch.heartbeats.upsert(heartbeatTarget{
						issueID:              issue.ID,
						workAttemptHeartbeat: store.WorkAttemptHeartbeat{AttemptID: running.WorkAttemptID + 1, LeaseExpiresAt: time.Now().Add(time.Minute)},
					})
					tracker.current.State = "In Progress"
				} else {
					tracker.current.PullRequest.BaseRef = "release"
				}
				unblock()
				if !<-done || len(state.Completed) != 0 {
					t.Fatalf("unfenced result was not refused: completed=%v", state.Completed)
				}
				if requestAccepted {
					t.Fatalf("unfenced mutation reached the receiver: lane=%s merged base=%s completion cancellation=%v", tracker.current.State, tracker.mergedBase, context.Cause(ctx))
				}
				if orch.heartbeats != nil && tracker.current.State != "In Progress" {
					t.Fatalf("successor lane changed to %s", tracker.current.State)
				}
			})
		})
	}
}

type unfencedMergeMutationConnector struct {
	connector.Connector
	current    connector.Issue
	started    chan struct{}
	release    chan struct{}
	mergedBase string
}

func (c *unfencedMergeMutationConnector) HydratePullRequest(context.Context, connector.Issue) (connector.Issue, error) {
	return cloneIssue(c.current), nil
}

func (c *unfencedMergeMutationConnector) MergePullRequest(context.Context, string, int, string, string) error {
	close(c.started)
	<-c.release
	c.mergedBase = c.current.PullRequest.BaseRef
	c.current.PullRequest.State = "merged"
	return nil
}

func (c *unfencedMergeMutationConnector) UpdateIssueState(_ context.Context, _ string, state string) error {
	if c.mergedBase == "" {
		close(c.started)
		<-c.release
	}
	c.current.State = state
	return nil
}

func TestTrackerCompletionCannotWriteAcrossClaimHandoff(t *testing.T) {
	for _, operation := range []string{"merge", "release"} {
		t.Run(operation, func(t *testing.T) {
			now := time.Now()
			cfg := claimTestConfig("alpha", "alpha")
			issue := readyMergeCapacityIssue("ready", 1)
			issue.Identifier = "example-org/example-project#1"
			issue.PRRepository = "example-org/example-project"
			issue.PullRequest.URL = "https://github.test/example-org/example-project/pull/1"
			issue.AssigneeID = "alpha"
			issue = issueWithLeaseField(issue, cfg.Claiming.LeaseField, now)
			successorLease := formatClaimTime(now.Add(time.Second))
			tracker := &mergeControlClaimConnector{
				autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{
					autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}},
				},
				hydrate: func(context.Context) {},
			}
			handoff := sync.OnceFunc(func() {
				successor := issueWithLeaseField(tracker.stateIssues[0], cfg.Claiming.LeaseField, now.Add(time.Second))
				successor.AssigneeID = "beta"
				tracker.stateIssues[0] = successor
			})
			tracker.beforeWrite = handoff
			o := &Orchestrator{cfg: cfg, connector: tracker, now: func() time.Time { return now }}
			state := newState(cfg)
			state.Claimed[issue.ID] = Claimed{Issue: issue, Owner: "alpha"}
			running := Running{Issue: issue, mergeControl: true}
			state.Running[issue.ID] = running
			if operation == "merge" {
				event := runpkg.Completion{IssueID: issue.ID, Request: runpkg.RunRequest{Issue: issue}, CompletedAt: now,
					Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted}}
				if !o.completeLatestTerminalMergeWorkerResult(t.Context(), &state, event, running) {
					t.Fatal("stale completion was not consumed")
				}
			} else if err := o.abandonClaim(t.Context(), issue.ID); err != nil {
				t.Fatal(err)
			}
			handoff()
			if len(tracker.merges) != 0 || len(tracker.updates) != 0 || len(tracker.setFields) != 0 {
				t.Fatalf("unfenced write reached the tracker: merges=%v lanes=%v fields=%v", tracker.merges, tracker.updates, tracker.setFields)
			}
			if got := tracker.stateIssues[0].Fields[cfg.Claiming.LeaseField]; got != successorLease {
				t.Fatalf("successor lease = %q, want %q", got, successorLease)
			}
		})
	}
}

type mergeControlClaimConnector struct {
	*autoPromoteTickMergeConnector
	mu                  sync.Mutex
	hydrate             func(context.Context)
	beforeRead          func()
	beforeWrite         func()
	mergeResponseError  error
	hideMergedInTracker bool
}

func (c *mergeControlClaimConnector) HydratePullRequest(ctx context.Context, issue connector.Issue) (connector.Issue, error) {
	c.mu.Lock()
	refreshed, err := c.autoPromoteTickMergeConnector.HydratePullRequest(ctx, issue)
	c.mu.Unlock()
	c.hydrate(ctx)
	return refreshed, err
}

func (c *mergeControlClaimConnector) FetchIssueStatesByIDs(ctx context.Context, ids []string) ([]connector.Issue, error) {
	if c.beforeRead != nil {
		c.beforeRead()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	issues, err := c.autoPromoteTickMergeConnector.FetchIssueStatesByIDs(ctx, ids)
	if c.hideMergedInTracker {
		for index := range issues {
			if pullRequestMerged(issues[index].PullRequest) {
				issues[index].PullRequest.State = "open"
			}
		}
	}
	return issues, err
}

func (c *mergeControlClaimConnector) SetField(ctx context.Context, id, field, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == "" && c.beforeWrite != nil {
		c.beforeWrite()
	}
	return c.autoPromoteTickMergeConnector.SetField(ctx, id, field, value)
}

func (c *mergeControlClaimConnector) MergePullRequestToBase(ctx context.Context, target connector.PullRequestMergeTarget, method string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.beforeWrite != nil {
		c.beforeWrite()
	}
	if err := c.autoPromoteTickMergeConnector.MergePullRequestToBase(ctx, target, method); err != nil {
		return err
	}
	return c.mergeResponseError
}

func (c *mergeControlClaimConnector) UpdateIssueState(ctx context.Context, id, state string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.autoPromoteTickMergeConnector.UpdateIssueState(ctx, id, state)
}

func TestCheckedMergeUnderForgeCondition(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 24, 17, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{MergeFastPathEnabled: true, ForgeHost: "github.test", ActiveStates: []string{"Merging"}})
	for _, tt := range []struct {
		name, operation, class string
		wantBlocked            bool
	}{
		{name: "Git read transport", operation: "git ls-remote", class: forgeavailability.ClassTransport},
		{name: "Git fetch server", operation: "git fetch", class: forgeavailability.ClassServer},
		{name: "Git write transport", operation: "git push", class: forgeavailability.ClassTransport, wantBlocked: true},
		{name: "credential", operation: "git fetch", class: forgeavailability.ClassWorkerGitHubCredentialUnavailable, wantBlocked: true},
	} {
		for _, shape := range []string{"checked", "dirty", "pending", "red"} {
			t.Run(tt.name+"/"+shape, func(t *testing.T) {
				t.Parallel()
				state := newState(cfg)
				state.ForgeUnavailable["github.test"] = ForgeCondition{Host: "github.test", Operation: tt.operation, ErrorClass: tt.class, NextProbeAt: now.Add(time.Hour)}
				issue := readyMergeCapacityIssue("ready", 2371)
				switch shape {
				case "dirty":
					issue.PullRequest.MergeableState = "dirty"
				case "pending":
					issue.PullRequest.CIStatus = "pending"
				case "red":
					issue.PullRequest.CIStatus = "failure"
				}
				planner := newDispatchPlanner(cfg)
				if got := planner.forgeAvailabilityBlocks(&state, issue, Retry{}, now); got != tt.wantBlocked {
					t.Fatalf("forge availability blocks merge = %v, want %v", got, tt.wantBlocked)
				}
				if shape != "checked" && planner.readyMergeControlCandidate(&state, issue) {
					t.Fatal("unprepared merge became ready for merge control")
				}
				if got := planner.forgeAvailabilityBlocks(&state, issue, Retry{ForgeUnavailable: true, ForgeHost: "github.test"}, now); !got {
					t.Fatal("failed operation lost its forge retry backoff")
				}
			})
		}
	}
}

func TestSixCleanHeadsMergeWithinTenMinutesAfterTransientBehind(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	cfg := normalizeConfig(Config{MaxConcurrentAgents: 3, MaxConcurrentAgentsByState: map[string]int{"Merging": 3},
		ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}, MergeFastPathEnabled: true,
		ContinuationRetryDelay: time.Second})
	issues := make([]connector.Issue, 6)
	for index := range issues {
		issues[index] = readyMergeCapacityIssue(fmt.Sprintf("issue-%d", index), 3045+index)
		issues[index].PullRequest.HeadSHA = fmt.Sprintf("green-head-%d", index)
	}
	tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: cloneIssues(issues)}}
	workspaceBackend := &mergeFastPathWorkspace{info: workspace.Info{Path: t.TempDir(), Branch: "detent/test"}, result: workspace.MergePrepareResult{Status: workspace.MergePrepareStatusClean, HeadChanged: true}}
	runner, err := runpkg.NewRunner(runpkg.Dependencies{Workflow: workflowconfig.Workflow{}, Workspace: workspaceBackend, AgentBackend: &mergeFastPathAgentBackend{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	orch := &Orchestrator{cfg: cfg, connector: tracker, supervisor: newTestSupervisor(t, runner, cfg), runResults: make(chan runpkg.Completion, 6), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	state := newState(cfg)
	for _, issue := range issues {
		behind := cloneIssue(issue)
		behind.PullRequest.MergeableState = "behind"
		orch.refreshMergeWorkerBase(t.Context(), &state,
			runpkg.Completion{IssueID: issue.ID, CompletedAt: now, Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}},
			Running{Issue: behind, Attempt: 1, Mode: runpkg.RunModeMerge}, behind, "pull_request_base_behind")
	}
	for _, issue := range issues {
		if !orch.dispatchPlanner().readyMergeControlCandidate(&state, issue) {
			t.Fatalf("clean green PR %d still requires a base sync after a transient behind observation", issue.PullRequest.Number)
		}
	}
	for minute := range 10 {
		mergedBefore := len(tracker.merges)
		orch.dispatchReadyIssues(t.Context(), &state, issues, now.Add(time.Duration(minute+1)*time.Minute))
		if len(tracker.merges) == mergedBefore {
			orch.handleRunResult(t.Context(), &state, receiveMergeFastPathCompletion(t, orch.runResults))
		}
		if len(tracker.merges) == len(issues) {
			break
		}
	}
	if len(tracker.merges) != len(issues) {
		t.Fatalf("merged %d of %d clean heads within 10 minutes", len(tracker.merges), len(issues))
	}
	if workspaceBackend.prepareCalls.Load() != 0 {
		t.Fatalf("PrepareMerge called %d times for six clean checked heads", workspaceBackend.prepareCalls.Load())
	}
	wantedHeads := make(map[int]string, len(issues))
	for _, issue := range issues {
		wantedHeads[issue.PullRequest.Number] = issue.PullRequest.HeadSHA
	}
	for _, merge := range tracker.merges {
		if want := wantedHeads[merge.number]; merge.headSHA != want || want == "" {
			t.Fatalf("PR %d merged head %q, want %q", merge.number, merge.headSHA, want)
		}
		delete(wantedHeads, merge.number)
	}
	if len(wantedHeads) != 0 {
		t.Fatalf("unmerged PRs: %v", wantedHeads)
	}
}

func readyMergeCapacityIssue(id string, number int) connector.Issue {
	issue := dispatchTestIssue(id, "Merging")
	issue.Identifier = fmt.Sprintf("digitaldrywood/detent#%d", number)
	issue.PRRepository = "digitaldrywood/detent"
	issue.PullRequest = &connector.PullRequest{
		Number: number, URL: fmt.Sprintf("https://github.test/digitaldrywood/detent/pull/%d", number),
		State: "open", MergeableState: "clean", CIStatus: "success", HeadSHA: "checked-head", BaseRef: "main", BaseSHA: "checked-base",
	}
	return issue
}

func TestReadyMergeCapacitySafety(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*connector.Issue)
		setup  func(*State, connector.Issue)
		fresh  bool
		leased bool
	}{
		{name: "stale head", fresh: true, mutate: func(i *connector.Issue) { i.PullRequest.HeadSHA = "new-head" }},
		{name: "strict base enabled", fresh: true, mutate: func(i *connector.Issue) {
			i.PullRequest.BaseSHA = "new-base"
			i.PullRequest.BaseBranchStrict = true
		}},
		{name: "fresh CI pending", fresh: true, mutate: func(i *connector.Issue) { i.PullRequest.CIStatus = "pending" }},
		{name: "fresh review thread", fresh: true, mutate: func(i *connector.Issue) {
			i.PullRequest.UnresolvedReviewThreads = []connector.PullRequestReviewThread{{}}
		}},
		{name: "human withdrew merging", fresh: true, mutate: func(i *connector.Issue) { i.State = "Human Review" }},
		{name: "draft", mutate: func(i *connector.Issue) { i.PullRequest.Draft = true }},
		{name: "unknown base", mutate: func(i *connector.Issue) { i.PullRequest.BaseSHA = "" }},
		{name: "leased work attempts", leased: true},
		{name: "CI failed", mutate: func(i *connector.Issue) { i.PullRequest.CIStatus = "failure" }},
		{name: "strict base", mutate: func(i *connector.Issue) { i.PullRequest.BaseBranchStrict = true }},
		{name: "behind", mutate: func(i *connector.Issue) { i.PullRequest.MergeableState = "behind" }},
		{name: "merging lane full", setup: func(s *State, _ connector.Issue) {
			running := s.Running["running-0"]
			running.Issue = readyMergeCapacityIssue("running-0", 2372)
			running.Issue.PRRepository = "digitaldrywood/other"
			running.Issue.PullRequest.URL = "https://github.test/digitaldrywood/other/pull/2372"
			s.Running["running-0"] = running
		}},
		{name: "provider hold", setup: func(s *State, _ connector.Issue) {
			scope := backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}
			s.BackendOutages[scope.Key()] = BackendOutage{Scope: scope, Kind: "http_503", ResumeAt: time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)}
		}},
		{name: "already claimed", setup: func(s *State, i connector.Issue) { s.Claimed[i.ID] = Claimed{Issue: i} }},
		{name: "human hold", setup: func(s *State, i connector.Issue) {
			s.Blocked[i.ID] = Blocked{Issue: i, Source: BlockedSourceOperatorStop, Reason: "human hold"}
		}},
		{name: "fallback retry", setup: func(s *State, i connector.Issue) {
			s.Retry[i.ID] = Retry{Issue: i, DueAt: time.Time{}, MergePrecheck: &runpkg.MergePrecheck{Status: "conflict"}}
		}},
		{name: "base refresh required", setup: func(s *State, i connector.Issue) {
			r := reserveMergeCandidate(s, i, time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC))
			r.RefreshHeadSHA = i.PullRequest.HeadSHA
			s.mergeReservations[r.IssueID] = r
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, MergeFastPathEnabled: true, ActiveStates: []string{"Todo", "In Progress", "Merging", "Rework"}, TerminalStates: []string{"Done"}, AutoPromote: AutoPromoteConfig{Gate: gate.Config{Kind: gate.KindCommand}}})
			state := providerWindowState(cfg, 1)
			issue := readyMergeCapacityIssue("ready", 2371)
			fresh := cloneIssue(issue)
			if tt.mutate != nil {
				if tt.fresh {
					tt.mutate(&fresh)
				} else {
					tt.mutate(&issue)
					fresh = cloneIssue(issue)
				}
			}
			if tt.setup != nil {
				tt.setup(&state, issue)
			}
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}, hydratedIssues: []connector.Issue{fresh}}
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if tt.leased {
				orch.workAttempts = &completionAttemptRecorder{}
			}
			orch.capacityController = backendCapacityTestController{scope: backendcapacity.Scope{BackendID: "codex", BackendKind: "codex", Provider: "openai"}}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, now)
			if len(tracker.merges) != 0 {
				t.Fatalf("unsafe merge: %v", tracker.merges)
			}
			if len(state.Running) != 1 {
				t.Fatalf("workers=%d, want unchanged active worker", len(state.Running))
			}
			if tt.name == "stale head" {
				if retry := state.Retry[issue.ID]; retry.Wait.Kind != retryWaitCurrentHeadCI || !sameMergeRevision(retry.Issue, fresh) {
					t.Fatalf("retry=%+v, want CI wait for the fresh revision", retry)
				}
				tracker.stateIssues = []connector.Issue{fresh}
				orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{fresh}, now.Add(time.Minute))
				if len(tracker.merges) != 1 || tracker.merges[0].headSHA != fresh.PullRequest.HeadSHA {
					t.Fatalf("merges=%v, want freshly validated head after retry", tracker.merges)
				}
			}
		})
	}
}

func TestReadyMergeAllowsNonStrictBaseAdvancement(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name           string
		observedBase   string
		retargetOnSend bool
	}{
		{name: "same base ref", observedBase: "main"},
		{name: "receipt reports another base", observedBase: "release"},
		{name: "retarget during merge", observedBase: "release", retargetOnSend: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 9, 30, 15, 0, 0, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, MergeFastPathEnabled: true,
				ActiveStates: []string{"Merging"}, TerminalStates: []string{"Done"}})
			state := newState(cfg)
			issue := readyMergeCapacityIssue("ready", 2371)
			fresh := cloneIssue(issue)
			fresh.PullRequest.BaseSHA = "advanced-base"
			tracker := &mergeControlClaimConnector{
				autoPromoteTickMergeConnector: &autoPromoteTickMergeConnector{
					autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{cloneIssue(issue)}},
					hydratedIssues:           []connector.Issue{fresh},
				},
				hydrate: func(context.Context) {},
			}
			if tt.retargetOnSend {
				tracker.beforeWrite = func() { tracker.stateIssues[0].PullRequest.BaseRef = tt.observedBase }
			}
			tracker.afterMerge = func() {
				tracker.hydratedIssues[0].PullRequest.State = "merged"
				tracker.hydratedIssues[0].PullRequest.BaseRef = tt.observedBase
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker,
				supervisor: newTestSupervisor(t, instantMergeRunner{}, cfg), runResults: make(chan runpkg.Completion, 1),
				logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, now)
			if tt.retargetOnSend {
				if len(tracker.merges) != 0 || len(tracker.updates) != 0 ||
					tracker.stateIssues[0].PullRequest.BaseRef != tt.observedBase || pullRequestMerged(tracker.stateIssues[0].PullRequest) {
					t.Fatalf("retargeted merge changed the forge or lane: merges=%v updates=%v", tracker.merges, tracker.updates)
				}
				return
			}
			if len(tracker.merges) != 1 || tracker.merges[0].headSHA != issue.PullRequest.HeadSHA || len(state.Running) != 0 {
				t.Fatalf("merges=%v running=%d, want one merge of the checked head and no workspace worker", tracker.merges, len(state.Running))
			}
			if tt.observedBase == "main" {
				if len(state.Retry) != 0 || tracker.stateIssues[0].State != "Done" {
					t.Fatalf("retries=%d lane=%s, want immediate completion at the original target", len(state.Retry), tracker.stateIssues[0].State)
				}
			} else if tracker.stateIssues[0].State != "Merging" || len(state.Completed) != 0 || state.Retry[issue.ID].Wait.Kind != retryWaitCurrentHeadCI {
				t.Fatalf("retargeted merge settled: lane=%s completed=%d", tracker.stateIssues[0].State, len(state.Completed))
			}
		})
	}
}

func TestReadyMergeCapacityOrdering(t *testing.T) {
	t.Parallel()
	for _, reserved := range []bool{false, true} {
		t.Run(fmt.Sprintf("reservation_%t", reserved), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, MergeFastPathEnabled: true, MergeFairnessAge: time.Hour, ActiveStates: []string{"Todo", "In Progress", "Merging"}, TerminalStates: []string{"Done"}})
			state := providerWindowState(cfg, 1)
			oldest := readyMergeCapacityIssue("oldest", 2371)
			oldest.StageUpdatedAt = timePointer(now.Add(-2 * time.Hour))
			newer := readyMergeCapacityIssue("newer", 2372)
			newer.StageUpdatedAt = timePointer(now.Add(-time.Minute))
			first, second := oldest, newer
			if reserved {
				reserveMergeCandidate(&state, newer, now)
			}
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{newer, oldest}}}
			orch := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{newer, oldest, first}, now)
			if len(tracker.merges) != 1 || tracker.merges[0].number != first.PullRequest.Number {
				t.Fatalf("first pass merges=%v, want only PR %d", tracker.merges, first.PullRequest.Number)
			}
			tracker.stateIssues = []connector.Issue{second}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{second}, now.Add(time.Minute))
			if len(tracker.merges) != 2 || tracker.merges[1].number != second.PullRequest.Number {
				t.Fatalf("second pass merges=%v, want PR %d next", tracker.merges, second.PullRequest.Number)
			}
		})
	}
}

func TestReadyMergeRespectsGlobalPause(t *testing.T) {
	t.Parallel()
	cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, MergeFastPathEnabled: true, ActiveStates: []string{"In Progress", "Merging"}, TerminalStates: []string{"Done"}, Project: scheduler.ProjectCandidate{ID: "detent"}})
	state := providerWindowState(cfg, 1)
	issue := readyMergeCapacityIssue("ready", 2371)
	tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}}
	global := scheduler.NewGlobalDispatchGate(scheduler.NewStrictPriority(scheduler.Config{Capacity: 1}))
	resume := global.PauseDispatch()
	defer resume()
	orch := &Orchestrator{cfg: cfg, connector: tracker, globalDispatchGate: global, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, time.Now())
	if len(tracker.merges) != 0 {
		t.Fatalf("merges=%v during global pause", tracker.merges)
	}
}

type contextCheckedMergeConnector struct {
	workerLimit *controlledMergeDurationLimit
	*autoPromoteTickMergeConnector
}

func (c *contextCheckedMergeConnector) MergePullRequestToBase(ctx context.Context, target connector.PullRequestMergeTarget, method string) error {
	c.workerLimit.Expire()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(40 * time.Second):
	}
	return c.autoPromoteTickMergeConnector.MergePullRequestToBase(ctx, target, method)
}

func TestReadyMergeControlBoundsIndependentRepositories(t *testing.T) {
	t.Parallel()
	for _, workers := range []int{0, 1} {
		t.Run(fmt.Sprintf("project_workers_%d", workers), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, MergeFastPathEnabled: true, ActiveStates: []string{"In Progress", "Merging"}, TerminalStates: []string{"Done"}, Project: scheduler.ProjectCandidate{ID: "detent"}})
			state := providerWindowState(cfg, workers)
			first := readyMergeCapacityIssue("first", 2371)
			second := readyMergeCapacityIssue("second", 2372)
			second.PRRepository = "digitaldrywood/other"
			second.PullRequest.URL = "https://github.test/digitaldrywood/other/pull/2372"
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: []connector.Issue{first, second}}}
			global := scheduler.NewGlobalDispatchGate(scheduler.NewStrictPriority(scheduler.Config{Capacity: 1}))
			if _, ok, err := global.TryAcquire(t.Context(), cfg.Project, scheduler.SlotRequest{State: "In Progress"}, now); !ok || err != nil {
				t.Fatalf("fill global capacity: ok=%t err=%v", ok, err)
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker, globalDispatchGate: global, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{first, second}, now)
			if len(tracker.merges) != 1 {
				t.Fatalf("merges=%v, want one control operation across repositories", tracker.merges)
			}
			if len(state.Running) != workers || global.PoolSnapshot().Used != 1 {
				t.Fatal("control operation changed worker capacity")
			}
		})
	}
}

func TestCapacityWaitReasonsMatchDispatchStatus(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		workers int
		want    string
	}{
		{name: "project", workers: 1, want: scheduler.DecisionReasonProjectCapacityFull},
		{name: "global", workers: 0, want: scheduler.DispatchGateReasonGlobalCapacityFull},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 1, ActiveStates: []string{"Todo", "In Progress"}, TerminalStates: []string{"Done"}, Project: scheduler.ProjectCandidate{ID: "detent"}})
			state := providerWindowState(cfg, tt.workers)
			issue := dispatchTestIssue("queued", "Todo")
			tracker := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			global := scheduler.NewGlobalDispatchGate(scheduler.NewStrictPriority(scheduler.Config{Capacity: 1}))
			if _, ok, err := global.TryAcquire(t.Context(), cfg.Project, scheduler.SlotRequest{State: "In Progress"}, now); !ok || err != nil {
				t.Fatalf("fill global capacity: ok=%t err=%v", ok, err)
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker, globalDispatchGate: global, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			orch.dispatchReadyIssues(t.Context(), &state, []connector.Issue{issue}, now)
			if status := state.DispatchStatus; status.WaitReasonCode != tt.want || status.WaitReason != tt.want {
				t.Fatalf("dispatch status=%+v, want matching %s code and reason", status, tt.want)
			}
		})
	}
}

func TestReadyMergeNeverReservesFreedCapacity(t *testing.T) {
	t.Parallel()
	for _, remaining := range []bool{false, true} {
		t.Run(fmt.Sprintf("remaining_%t", remaining), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 9, 2, 19, 35, 0, time.UTC)
			cfg := normalizeConfig(Config{MaxConcurrentAgents: 2, MergeFastPathEnabled: true, ActiveStates: []string{"Todo", "In Progress", "Merging"}, TerminalStates: []string{"Done"}, Project: scheduler.ProjectCandidate{ID: "detent"}})
			state := providerWindowState(cfg, 0)
			issue := readyMergeCapacityIssue("ready", 2371)
			issues := []connector.Issue{issue}
			if remaining {
				issues = append(issues, dispatchTestIssue("queued", "Todo"))
			}
			tracker := &autoPromoteTickMergeConnector{autoPromoteTickConnector: &autoPromoteTickConnector{stateIssues: issues}}
			global := scheduler.NewGlobalDispatchGate(scheduler.NewStrictPriority(scheduler.Config{Capacity: 1}))
			slot, ok, err := global.TryAcquire(t.Context(), cfg.Project, scheduler.SlotRequest{State: "In Progress"}, now)
			if !ok || err != nil {
				t.Fatalf("fill capacity: ok=%t err=%v", ok, err)
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker, globalDispatchGate: global, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			orch.dispatchReadyIssues(t.Context(), &state, issues, now)
			if len(tracker.merges) != 1 {
				t.Fatalf("merges=%v, want one", tracker.merges)
			}
			if err := global.Release(slot); err != nil {
				t.Fatal(err)
			}
			otherSlot, acquired, decision, err := global.TryAcquireWithDecision(t.Context(), scheduler.ProjectCandidate{ID: "other"}, scheduler.SlotRequest{State: "In Progress"}, now)
			if err != nil || !acquired {
				t.Fatalf("other acquired=%t decision=%+v err=%v, remaining=%t", acquired, decision, err, remaining)
			}
			if err := global.Release(otherSlot); err != nil {
				t.Fatal(err)
			}
		})
	}
}
