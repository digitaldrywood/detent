package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestRunnerGateWaitOutlivesFormerNoProgressLimit(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		startedAt := time.Now()
		timeout := time.Second
		releaseGate := make(chan struct{})
		gateStarted := make(chan struct{})
		backend := &sessionBlockingAgentBackend{
			started:     make(chan struct{}),
			stopped:     make(chan struct{}),
			release:     releaseGate,
			gateStarted: gateStarted,
		}
		sessionStore := &fakeSessionStore{sessionID: 1573}
		workspaceBackend := &fakeWorkspaceBackend{
			info:           workspace.Info{Path: t.TempDir(), Key: "issue-no-progress"},
			recoveryStates: []workspace.RecoveryState{{HeadSHA: "f834f32450227c1b693eadcf92bdccccb6066e4a"}},
		}
		runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
			Workflow: config.Workflow{
				Config: config.Config{Agent: config.Agent{
					MaxTurns: 20,
				}},
				Prompt: "Work",
			},
			Workspace:    workspaceBackend,
			AgentBackend: backend,
			Store:        sessionStore,
			Now:          time.Now,
		})
		if err != nil {
			t.Fatalf("NewRunner() error = %v", err)
		}
		runner.sleepInhibitor = func(context.Context, func()) (func(), error) { return func() {}, nil }

		completionCh := make(chan sessionRunCompletion, 1)
		go func() {
			result, runErr := runner.Run(t.Context(), RunRequest{
				Issue: connector.Issue{
					ID:          "issue-no-progress",
					Identifier:  "digitaldrywood/detent#2976",
					PullRequest: &connector.PullRequest{Number: 3052, HeadSHA: "f834f32450227c1b693eadcf92bdccccb6066e4a"},
				},
				StartedAt:     startedAt,
				ProgressProbe: func(context.Context) (string, error) { return "unchanged-workpad", nil },
			})
			completionCh <- sessionRunCompletion{result: result, err: runErr}
		}()

		waitSettledSessionSignal(t, backend.started, "agent backend start")
		// The gate holder keeps this committed-head worker first in line beyond the
		// former inactivity threshold. It may start validation when the holder exits.
		time.Sleep(3 * timeout)
		synctest.Wait()
		select {
		case <-backend.stopped:
			t.Fatal("live gate wait was canceled")
		default:
		}
		close(releaseGate)
		waitSettledSessionSignal(t, gateStarted, "validation gate start")

		synctest.Wait()
		var completion sessionRunCompletion
		select {
		case completion = <-completionCh:
		default:
			t.Fatal("timed out waiting for gate completion")
		}
		result, runErr := completion.result, completion.err
		if runErr != nil || result.FinalState != FinalStateCompleted {
			t.Fatalf("gate completion = (%q, %v), want completed without error", result.FinalState, runErr)
		}
		if sessionStore.finishCalls != 1 {
			t.Fatalf("FinishSession() calls = %d, want 1", sessionStore.finishCalls)
		}
		if !workspaceBackend.afterRun {
			t.Fatal("AfterRun() was not called")
		}
	})
}

func TestRunnerGateFailureReportsCommand(t *testing.T) {
	t.Parallel()
	releaseGate := make(chan struct{})
	backend := &sessionBlockingAgentBackend{
		started:   make(chan struct{}),
		stopped:   make(chan struct{}),
		release:   releaseGate,
		resultErr: errors.New("make check-fast: exit status 17"),
	}
	runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource,
		Workflow:     config.Workflow{Config: config.Config{Agent: config.Agent{MaxTurns: 20}}, Prompt: "Work"},
		Workspace:    &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir(), Key: "gate-failure"}},
		AgentBackend: backend,
		Store:        &fakeSessionStore{sessionID: 1574},
	})
	if err != nil {
		t.Fatal(err)
	}
	completion := make(chan error, 1)
	go func() {
		_, runErr := runner.Run(t.Context(), RunRequest{Issue: connector.Issue{ID: "gate-failure", Identifier: "digitaldrywood/detent#2976"}})
		completion <- runErr
	}()
	waitSessionSignal(t, backend.started, "gate queue entry")
	close(releaseGate)
	select {
	case runErr := <-completion:
		if runErr == nil || !strings.Contains(runErr.Error(), "make check-fast: exit status 17") {
			t.Fatalf("gate failure = %v, want failing command", runErr)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("timed out waiting for gate failure")
	}
}

type sessionRunCompletion struct {
	result RunResult
	err    error
}

type turnCountingAgentBackend struct {
	updates        []AgentUpdate
	updatesHandled int
}

func (b *turnCountingAgentBackend) RunTurn(_ context.Context, _ AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	for _, update := range b.updates {
		err := onUpdate(update)
		b.updatesHandled++
		if err != nil {
			return AgentTurnResult{}, err
		}
	}
	return AgentTurnResult{ThreadID: "thread-1572", TurnID: "turn-4", SessionID: "thread-1572-turn-4"}, nil
}

type sessionBlockingAgentBackend struct {
	started     chan struct{}
	stopped     chan struct{}
	release     <-chan struct{}
	gateStarted chan struct{}
	resultErr   error
}

func (b *sessionBlockingAgentBackend) RunTurn(ctx context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if req.TextOnly {
		return AgentTurnResult{}, onUpdate(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: `{"outcome":"unknown","reason":"fake decision"}`})
	}

	if err := onUpdate(AgentUpdate{
		Type:     AgentUpdateTurnStarted,
		ThreadID: "thread-1572",
		TurnID:   "turn-1",
	}); err != nil {
		return AgentTurnResult{}, err
	}
	close(b.started)
	if err := onUpdate(AgentUpdate{Type: AgentUpdateToolOutput, ItemID: "gate", Delta: "validation gate waiting: position=1\n"}); err != nil {
		return AgentTurnResult{}, err
	}
	if b.release != nil {
		select {
		case <-ctx.Done():
			close(b.stopped)
			return AgentTurnResult{}, ctx.Err()
		case <-b.release:
			if b.gateStarted != nil {
				close(b.gateStarted)
			}
			if err := onUpdate(AgentUpdate{Type: AgentUpdateToolOutput, ItemID: "gate", Delta: "validation gate running: owner_pid=10\n"}); err != nil {
				return AgentTurnResult{}, err
			}
			return AgentTurnResult{ThreadID: "thread-1572", TurnID: "turn-1", SessionID: "thread-1572-turn-1"}, b.resultErr
		}
	}
	<-ctx.Done()
	close(b.stopped)
	return AgentTurnResult{}, ctx.Err()
}

type providerTurnLimitAgentBackend struct{}

func (providerTurnLimitAgentBackend) RunTurn(_ context.Context, req AgentTurnRequest, onUpdate AgentUpdateHandler) (AgentTurnResult, error) {
	if req.MaxTurns != 0 {
		return AgentTurnResult{}, errors.New("max turns not propagated")
	}
	if err := onUpdate(AgentUpdate{
		Type:     AgentUpdateTurnStarted,
		ThreadID: "thread-provider-limit",
		TurnID:   "turn-provider-limit",
	}); err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{
		ThreadID:  "thread-provider-limit",
		TurnID:    "turn-provider-limit",
		SessionID: "thread-provider-limit-turn-provider-limit",
	}, ErrSessionTurnLimitExceeded
}

func waitSessionSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatalf("timed out waiting for %s", name)
	}
}

func waitSettledSessionSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-signal:
	default:
		t.Fatalf("timed out waiting for %s", name)
	}
}
