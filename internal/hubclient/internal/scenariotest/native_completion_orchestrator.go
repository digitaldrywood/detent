package scenariotest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariohooks"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type NativeCompletionRunner struct {
	*runner.Runner
	RetryStarted         chan NativeCompletionRun
	Prepared             *runner.RunResult
	Prepare              func(context.Context, runner.RunRequest) error
	Completed            chan NativeCompletionRun
	Landed               chan NativeCompletionRun
	Calls                atomic.Int32
	Gate                 gate.Config
	ExpectPendingLanding bool
	ExpectSourceRefusal  bool
	ExpectedRecoverySite string
	AfterSourceRefusal   func()
}

func RunNativeCompletionOrchestrator(t *testing.T, h *NativeChangeHub, agent *runner.Runner, request runner.RunRequest, targets ...string) (runner.RunResult, error) {
	t.Helper()
	target := "Done"
	if len(targets) > 0 {
		target = targets[0]
	}
	result, _, err := RunNativeCompletionBackend(t, h, &NativeCompletionRunner{Runner: agent, Completed: make(chan NativeCompletionRun, 1)}, request, target)
	return result, err
}

type NativeCompletionScheduling struct {
	*Scheduler
	Issue                  connector.Issue
	fetched                atomic.Bool
	Released               chan error
	Wake                   <-chan struct{}
	ResumeCandidates       atomic.Bool
	retryCandidatesChecked atomic.Bool
	RetryCandidates        chan error
	IdleFetchHold          *scenariohooks.Hold
}

type NativeCompletionRun struct {
	Request runner.RunRequest
	result  runner.RunResult
	Err     error
}

func RunNativeCompletionBackend(t *testing.T, h *NativeChangeHub, backend *NativeCompletionRunner, request runner.RunRequest, target string) (runner.RunResult, connector.Issue, error) {
	t.Helper()
	if state := h.State(t, request.Issue.ID); state != "Rework" && state != "In Progress" && state != "Merging" {
		t.Fatalf("no-change settlement must start from active work: %s", state)
	}
	for _, change := range h.Changes(t, request.Issue.ID) {
		detail, err := h.Admin.Change(t.Context(), request.Execution.Recovery().Issue.WorkItemID, change.ID)
		if err != nil || detail.Change.CurrentLanding() != nil {
			t.Fatalf("no-change settlement started with a landing: %+v, %v", detail.Change, err)
		}
	}
	source := &NativeCompletionScheduling{Scheduler: h.Scheduler, Issue: request.Issue, Released: make(chan error, 1)}
	orch, err := orchestrator.New(orchestrator.Config{
		Project: scheduler.ProjectCandidate{ID: "local"}, Policy: h.Descriptor,
		PollInterval: time.Hour, FailureRetryBaseDelay: time.Hour, ContinuationRetryDelay: time.Hour, MaxConcurrentAgents: 1,
		ActiveStates: []string{"Rework", "In Progress", "Merging"}, TerminalStates: []string{"Done"},
		AutoPromote: orchestrator.AutoPromoteConfig{HumanReview: new(false), Gate: backend.Gate},
	}, orchestrator.Dependencies{Connector: h.Connector, Scheduling: source, Runner: backend, Now: h.Clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- orch.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	var completed NativeCompletionRun
	select {
	case completed = <-backend.Completed:
		if completed.Err != nil && !backend.ExpectSourceRefusal {
			t.Fatalf("native completion runner failed: result=%+v error=%v", completed.result, completed.Err)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		state, _ := orch.State(t.Context())
		itemID := request.Execution.Recovery().Issue.WorkItemID
		receipts, _ := h.Admin.ItemPhaseReceipts(t.Context(), itemID)
		recovery, _ := h.Admin.Recovery(t.Context(), itemID)
		lastPhase := "none"
		if len(receipts) > 0 {
			lastPhase = receipts[len(receipts)-1].Phase
		}
		lastAttempt := "none"
		if len(recovery.Attempts) > 0 {
			a := recovery.Attempts[len(recovery.Attempts)-1]
			lastAttempt = fmt.Sprintf("id=%s status=%s failure=%+v", a.AttemptID, a.Status, a.TerminalFailure)
		}
		t.Fatalf("native completion runner did not return: running=%v retry=%v blocked=%v lane=%s last_phase=%s last_attempt=(%s) events=%+v", len(state.Running), state.Retry, state.Blocked, recovery.Issue.State, lastPhase, lastAttempt, state.RecentEvents)
	}
	select {
	case err := <-source.Released:
		if err != nil {
			t.Fatal(err)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("no-change completion did not release its claim")
	}
	if err := orch.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectedRecoverySite := backend.ExpectedRecoverySite
	if expectedRecoverySite == "" {
		expectedRecoverySite = "recover native Change source"
	}
	if backend.ExpectSourceRefusal {
		if backend.AfterSourceRefusal != nil {
			backend.AfterSourceRefusal()
		}
		assertInstanceRecoveryRetry(t, h, orch, request.Issue.ID)
		if err := h.Scheduler.ReleaseClaim(t.Context(), request.Issue.ID, "released"); err != nil {
			t.Fatal(err)
		}
	}
	state, err := orch.State(t.Context())
	if backend.ExpectSourceRefusal {
		if err != nil || !errors.Is(completed.Err, runner.ErrNativeRecoveryRequired) || completed.result.TurnStarted || backend.Calls.Load() != 1 || h.State(t, request.Issue.ID) != target || len(state.Retry) != 1 || len(state.Blocked) != 0 || len(state.Claimed) != 0 || len(state.Running) != 0 {
			t.Fatalf("source refusal lost its instance retry: result=%+v completion=%v state=%+v error=%v", completed.result, completed.Err, state, err)
		}
		if retry, ok := state.Retry[request.Issue.ID]; !ok || !strings.Contains(retry.Error, expectedRecoverySite) {
			t.Fatalf("source refusal retry=%+v", state.Retry)
		}
		recovery, err := h.Admin.Recovery(t.Context(), request.Execution.Recovery().Issue.WorkItemID)
		if err != nil {
			t.Fatal(err)
		}
		assertSetupRefusalReceipt(t, recovery.Attempts)
		if failure := recovery.Attempts[len(recovery.Attempts)-1].TerminalFailure; failure == nil || !strings.Contains(failure.Error, expectedRecoverySite) {
			t.Fatalf("source refusal came from another recovery stage: %+v", failure)
		}
		candidates := h.CandidatesIn(t, target)
		if len(candidates) != 1 || candidates[0].ID != request.Issue.ID {
			t.Fatalf("source refusal is not reclaimable: %+v", candidates)
		}
		return completed.result, candidates[0], completed.Err
	}
	landed := false
	wantRetries := 0
	if target == "Rework" || backend.ExpectPendingLanding {
		wantRetries = 1
	}
	for _, event := range state.RecentEvents {
		landed = landed || event.Event == "completed_native_landing"
	}
	noChange := completed.result.NativeChange.NoChangeAccepted(backend.Gate)
	if err != nil || target == "Done" && !landed && !noChange || h.State(t, request.Issue.ID) != target || len(state.Retry) != wantRetries || len(state.Claimed) != 0 || len(state.Running) != 0 {
		t.Fatalf("delivery did not complete through the orchestrator: retry=%+v blocked=%+v running=%+v events=%+v error=%v", state.Retry, state.Blocked, state.Running, state.RecentEvents, err)
	}
	landing := completed.result.NativeLanding
	if change := completed.result.NativeChange; change != nil && change.Landing != nil {
		landing = change.Landing
	}
	wantCalls := int32(1)
	select {
	case turn := <-backend.Landed:
		wantCalls = 2
		landing = turn.result.NativeLanding
		if turn.Err != nil {
			t.Fatalf("native landing turn failed: result=%+v error=%v", turn.result, turn.Err)
		}
		initial, continued := request.Execution.Recovery().Lease, turn.Request.Execution.Recovery().Lease
		if continued.ID != initial.ID || continued.FencingToken != initial.FencingToken {
			t.Fatalf("continued landing changed the original claim: initial=%+v continued=%+v", initial, continued)
		}
		completed.result.NativeLanding = landing
	default:
	}
	if completed.Err != nil || target == "Done" && ((!noChange && (landing == nil || !landing.Landed)) || len(state.Blocked) != 0) || backend.Calls.Load() != wantCalls {
		t.Fatalf("no-change settlement did not reconcile delivery: landing=%+v calls=%d error=%v", landing, backend.Calls.Load(), completed.Err)
	}
	if backend.ExpectPendingLanding {
		waiting := false
		for _, event := range state.RecentEvents {
			waiting = waiting || event.Event == "merge_worker_waiting"
		}
		recovery, recoveryErr := h.Admin.Recovery(t.Context(), request.Execution.Recovery().Issue.WorkItemID)
		if target != "Merging" || landing == nil || landing.Landed || landing.Path != "merge_resolution_pending" || landing.RefusalKind != workspace.LandRefusalConflict || len(landing.ConflictFiles) == 0 || !waiting || noChange || len(state.Blocked) != 0 || state.Retry[request.Issue.ID].Issue.State != "Merging" || recoveryErr != nil || recovery.Change == nil || recovery.ChangeDetail == nil || recovery.ChangeDetail.Change.CurrentLanding() != nil || recovery.Change.ChangeID != landing.ChangeID || recovery.Change.VersionID != landing.VersionID || recovery.Change.HeadSHA != landing.HeadSHA {
			t.Fatalf("pending landing lost its automatic retry/source authority: landing=%+v recovery=%+v error=%v", landing, recovery, recoveryErr)
		}
		found := false
		for _, version := range recovery.ChangeDetail.Versions {
			if version.ID == landing.VersionID {
				receipt := version.Landing
				found = receipt != nil && !receipt.Landed && receipt.Path == landing.Path && receipt.RefusalKind == landing.RefusalKind && receipt.ChangeID == landing.ChangeID && receipt.VersionID == landing.VersionID && receipt.HeadSHA == landing.HeadSHA
			}
		}
		if !found {
			t.Fatal("pending landing did not retain its matching conflict receipt")
		}
		for _, attempt := range recovery.Attempts {
			if attempt.Runtime != nil && attempt.Runtime.Completion != nil && attempt.Runtime.Completion.AcceptanceRecorded {
				t.Fatalf("pending landing recorded acceptance: %+v", attempt)
			}
		}
	}
	return completed.result, state.Retry[request.Issue.ID].Issue, completed.Err
}

func (r *NativeCompletionRunner) Run(ctx context.Context, request runner.RunRequest) (runner.RunResult, error) {
	if r.Calls.Add(1) != 1 {
		if r.RetryStarted != nil {
			err := request.Execution.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "example-model"})
			select {
			case r.RetryStarted <- NativeCompletionRun{Request: request, Err: err}:
			case <-ctx.Done():
				return runner.RunResult{}, ctx.Err()
			}
			if err != nil {
				return runner.RunResult{}, err
			}
			<-ctx.Done()
			return runner.RunResult{}, ctx.Err()
		}
		if r.Landed != nil && request.Mode == runner.RunModeMerge && r.Calls.Load() == 2 {
			result, err := r.Runner.Run(ctx, request)
			r.Landed <- NativeCompletionRun{Request: request, result: result, Err: err}
			return result, err
		}
		return runner.RunResult{}, errors.New("no-change settlement dispatched another runner turn")
	}
	var result runner.RunResult
	var err error
	if r.Prepared != nil {
		result = *r.Prepared
		if r.Prepare != nil {
			err = r.Prepare(ctx, request)
		}
	} else {
		result, err = r.Runner.Run(ctx, request)
	}
	r.Completed <- NativeCompletionRun{result: result, Err: err}
	return result, err
}

func (s *NativeCompletionScheduling) FetchCandidateIssues(ctx context.Context, request orchestrator.SchedulingRequest) ([]connector.Issue, error) {
	if !s.fetched.Swap(true) {
		return []connector.Issue{s.Issue}, nil
	}
	if !s.ResumeCandidates.Load() {
		s.IdleFetchHold.Wait(ctx)
		return nil, nil
	}
	firstResumedFetch := !s.retryCandidatesChecked.Swap(true)
	issues, err := s.Scheduler.FetchCandidateIssues(ctx, request)
	if !firstResumedFetch {
		return issues, err
	}
	progressErr := err
	if err == nil {
		found := false
		for _, issue := range issues {
			found = found || issue.ID == s.Issue.ID
		}
		if !found {
			progressErr = errors.New("due native retry missing from canonical candidate page")
		}
	}
	if progressErr != nil {
		select {
		case s.RetryCandidates <- progressErr:
		default:
		}
	}
	return issues, err
}

func (s *NativeCompletionScheduling) WaitCandidateChanges(ctx context.Context, _ string, changes chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Wake:
			select {
			case changes <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (s *NativeCompletionScheduling) ReleaseClaim(ctx context.Context, id, reason string) error {
	err := s.Scheduler.ReleaseClaim(ctx, id, reason)
	select {
	case s.Released <- err:
	default:
	}
	return err
}

func TestDeadlineFinalizationContext(t *testing.T) func(context.Context, time.Duration, error) (context.Context, context.CancelFunc) {
	t.Helper()
	return func(ctx context.Context, _ time.Duration, cause error) (context.Context, context.CancelFunc) {
		if deadline, ok := t.Deadline(); ok {
			return context.WithDeadlineCause(ctx, deadline, cause)
		}
		return context.WithCancel(ctx)
	}
}
