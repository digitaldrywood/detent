package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/codex"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type stalledCodexTransportFactory struct {
	stallAtCall int
	calls       atomic.Int32
}

func (f *stalledCodexTransportFactory) NewTransport(context.Context) (codex.Transport, error) {
	call := int(f.calls.Add(1))
	return &stalledCodexTransport{
		stall:  call >= f.stallAtCall,
		inbox:  make(chan codex.Message, 8),
		closed: make(chan struct{}),
	}, nil
}

type stalledCodexTransport struct {
	stall     bool
	inbox     chan codex.Message
	closed    chan struct{}
	closeOnce sync.Once
}

func (t *stalledCodexTransport) Send(_ context.Context, msg codex.Message) error {
	if t.stall {
		return nil
	}
	switch msg.Method {
	case "initialize":
		t.inbox <- codex.Message{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  json.RawMessage(`{"userAgent":"codex-cli/0.144.0"}`),
		}
	case "model/list":
		t.inbox <- codex.Message{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  json.RawMessage(`{"data":[{"id":"gpt-6-astra","model":"gpt-6-astra","isDefault":true,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"},{"reasoningEffort":"high"}]}],"nextCursor":null}`),
		}
	}
	return nil
}

func (t *stalledCodexTransport) Receive(ctx context.Context) (codex.Message, error) {
	select {
	case <-ctx.Done():
		return codex.Message{}, ctx.Err()
	case <-t.closed:
		return codex.Message{}, io.EOF
	case msg := <-t.inbox:
		return msg, nil
	}
}

func (t *stalledCodexTransport) Close(context.Context) error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

type reviewToolCallerBackend struct {
	toolResult runner.AgentToolResult
	toolErr    error
}

func (b *reviewToolCallerBackend) RunTurn(ctx context.Context, _ runner.AgentTurnRequest, _ runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, errors.New("unexpected RunTurn without tools")
}

func (b *reviewToolCallerBackend) RunTurnWithTools(ctx context.Context, _ runner.AgentTurnRequest, tools []runner.AgentTool, handler runner.AgentToolHandler, _ runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if len(tools) != 1 || tools[0].Name != "request_review" || handler == nil {
		return runner.AgentTurnResult{}, errors.New("request_review tool not registered")
	}
	b.toolResult, b.toolErr = handler(ctx, runner.AgentToolCall{
		Name:      "request_review",
		Arguments: json.RawMessage(`{"summary":"check"}`),
	})
	if ctx.Err() != nil {
		return runner.AgentTurnResult{}, ctx.Err()
	}
	return runner.AgentTurnResult{}, nil
}

type reviewStaticWorkspace struct {
	info workspace.Info
}

func (w *reviewStaticWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}

func (w *reviewStaticWorkspace) Cleanup(context.Context, string) error {
	return nil
}

func (w *reviewStaticWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (w *reviewStaticWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}

func (w *reviewStaticWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

type reviewRoundRecordingExecution struct {
	verdicts []progresscheck.RoundInput
}

func (e *reviewRoundRecordingExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (e *reviewRoundRecordingExecution) Validate(context.Context) error { return nil }
func (e *reviewRoundRecordingExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}
func (e *reviewRoundRecordingExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}
func (e *reviewRoundRecordingExecution) Finish(context.Context, string) error { return nil }
func (e *reviewRoundRecordingExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{}
}
func (e *reviewRoundRecordingExecution) RecordRoundVerdict(_ context.Context, verdict progresscheck.RoundInput) error {
	e.verdicts = append(e.verdicts, verdict)
	return nil
}

func TestInSessionRequestReviewClassifiesStalledCodexTransport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		stallAtCall        int
		wantTransportCalls int32
	}{
		{
			name:               "model resolution initialize stall classifies real codex StartupError",
			stallAtCall:        1,
			wantTransportCalls: 1,
		},
		{
			name:               "review turn initialize stall classifies real codex StartupError",
			stallAtCall:        2,
			wantTransportCalls: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			for _, args := range [][]string{
				{"init"},
				{"config", "user.name", "Test"},
				{"config", "user.email", "test@example.com"},
			} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
			}
			if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", "hello.txt"}, {"commit", "-m", "init"}} {
				cmd := exec.CommandContext(t.Context(), "git", args...)
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
				}
			}

			factory := &stalledCodexTransportFactory{stallAtCall: tc.stallAtCall}
			server, err := codex.NewAppServer(factory, codex.WithReadTimeout(25*time.Millisecond))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			reviewer, err := codex.NewAgentBackend(server, codex.Options{ThreadSandbox: "read-only"})
			if err != nil {
				t.Fatalf("NewAgentBackend() error = %v", err)
			}

			cfg := config.Default()
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "primary", Kind: config.AgentBackendAntigravity},
				{ID: "review-codex", Kind: config.AgentBackendCodex},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: runner.RoleCode, Backend: "primary", Default: true},
				{Name: "review", Role: runner.RoleReview, Backend: "review-codex"},
			}
			cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
				Preset: new("sol_first"),
				Stages: map[string]config.ModelSelectionStage{
					runner.RoleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra")},
				},
			}, config.ModelSelection{})

			primary := &reviewToolCallerBackend{}
			r, err := runner.NewRunner(runner.Dependencies{
				Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace: &reviewStaticWorkspace{info: workspace.Info{Path: repo}},
				AgentBackends: map[string]runner.AgentBackend{
					"primary":      primary,
					"review-codex": reviewer,
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			execution := &reviewRoundRecordingExecution{}
			_, runErr := r.Run(t.Context(), runner.RunRequest{
				Execution: execution,
				Mode:      runner.RunModeImplement,
				Issue:     connector.Issue{ID: "wi_review_codex_stall", Identifier: "example#1", Title: "Review stall", State: "Rework"},
			})

			toolCap, toolClassified := backendcapacity.As(primary.toolErr)
			if !toolClassified || toolCap.Details.Type != backendcapacity.ErrorTypeTransientOverload || toolCap.Details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("request_review tool error = %v (result=%+v), want classified StartupTimeoutKind", primary.toolErr, primary.toolResult)
			}
			runCap, runClassified := backendcapacity.As(runErr)
			decision, ok := runner.FailureDecision(runErr)
			if !runClassified || runCap.Details.Type != backendcapacity.ErrorTypeTransientOverload || runCap.Details.Kind != backendcapacity.StartupTimeoutKind ||
				!ok || decision.Outcome != "instance" || len(execution.verdicts) != 0 || factory.calls.Load() != tc.wantTransportCalls {
				t.Fatalf("runErr=%v classified=%v capacity=%+v decision=%+v verdicts=%+v transportCalls=%d",
					runErr, runClassified, runCap, decision, execution.verdicts, factory.calls.Load())
			}
		})
	}
}
