package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	"github.com/digitaldrywood/detent/internal/store"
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
	toolResult      runner.AgentToolResult
	toolErr         error
	followUpRan     bool
	toolCtxCanceled bool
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
	b.toolCtxCanceled = ctx.Err() != nil
	if !b.toolCtxCanceled {
		b.followUpRan = true
	}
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
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					runner.RoleReview: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra"), Effort: new("medium")},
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

			if _, runClassified := backendcapacity.As(runErr); runClassified {
				t.Fatalf("Run() error = %v, must not propagate nested reviewer startup failure", runErr)
			}
			if primary.toolErr != nil {
				t.Fatalf("request_review tool error = %v (result=%+v), want nil", primary.toolErr, primary.toolResult)
			}
			if primary.toolResult.Success {
				t.Fatalf("request_review toolResult.Success = true, want false")
			}
			if primary.toolCtxCanceled || !primary.followUpRan {
				t.Fatalf("toolCtxCanceled=%v followUpRan=%v, want live caller context and follow-up action", primary.toolCtxCanceled, primary.followUpRan)
			}
			if !strings.Contains(primary.toolResult.Content, "initialize") || factory.calls.Load() != tc.wantTransportCalls {
				t.Fatalf("toolResult.Content=%q transportCalls=%d want=%d",
					primary.toolResult.Content, factory.calls.Load(), tc.wantTransportCalls)
			}
		})
	}
}

type resumeStaticWorkspace struct {
	info     workspace.Info
	recovery workspace.RecoveryState
}

func (w *resumeStaticWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}

func (w *resumeStaticWorkspace) Cleanup(context.Context, string) error {
	return nil
}

func (w *resumeStaticWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}

func (w *resumeStaticWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}

func (w *resumeStaticWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

func (w *resumeStaticWorkspace) RecoveryState(context.Context, workspace.Info, workspace.Issue) (workspace.RecoveryState, error) {
	return w.recovery, nil
}

type resumeRecordingExecution struct {
	recovery          tracker.NativeRecovery
	startCalls        int
	startedIdentity   tracker.NativeExecutionIdentity
	checkpointCalls   int
	recoveryDecisions []tracker.NativeRecoveryDecision
}

func (e *resumeRecordingExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (e *resumeRecordingExecution) Validate(context.Context) error { return nil }

func (e *resumeRecordingExecution) Start(_ context.Context, identity tracker.NativeExecutionIdentity) error {
	e.startCalls++
	e.startedIdentity = identity
	return nil
}

func (e *resumeRecordingExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	e.checkpointCalls++
	return nil
}

func (e *resumeRecordingExecution) Finish(context.Context, string) error { return nil }

func (e *resumeRecordingExecution) Recovery() tracker.NativeRecovery {
	return e.recovery
}

func (e *resumeRecordingExecution) ObserveRuntime(_ context.Context, observation tracker.NativeRuntimeObservation) error {
	if observation.Recovery != nil {
		e.recoveryDecisions = append(e.recoveryDecisions, *observation.Recovery)
	}
	return nil
}

type verifyCountingCodexBackend struct {
	*codex.AgentBackend
	verifyCalls atomic.Int32
}

func (b *verifyCountingCodexBackend) VerifyResume(ctx context.Context, process runner.AgentProcessRequest, resume runner.AgentResume) error {
	b.verifyCalls.Add(1)
	return b.AgentBackend.VerifyResume(ctx, process, resume)
}

type resumeSessionStore struct {
	state store.AgentResumeState
}

func (*resumeSessionStore) StartSession(context.Context, store.SessionStart) (int64, error) {
	return 100, nil
}

func (*resumeSessionStore) FinishSession(context.Context, int64, store.SessionFinish) error {
	return nil
}

func (*resumeSessionStore) RecordUsageEvent(context.Context, store.UsageEvent) (int64, error) {
	return 1, nil
}

func (s *resumeSessionStore) LatestAgentResumeState(context.Context, store.AgentResumeLookup) (store.AgentResumeState, error) {
	return s.state, nil
}

func (s *resumeSessionStore) LatestIssueAgentResumeState(context.Context, store.IssueIdentity) (store.AgentResumeState, error) {
	return s.state, nil
}

func TestNativeResumeVerifyClassifiesStalledCodexInitialize(t *testing.T) {
	t.Parallel()

	factory := &stalledCodexTransportFactory{stallAtCall: 2}
	server, err := codex.NewAppServer(factory, codex.WithReadTimeout(25*time.Millisecond))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}
	codexBackend, err := codex.NewAgentBackend(server, codex.Options{})
	if err != nil {
		t.Fatalf("NewAgentBackend() error = %v", err)
	}
	backend := &verifyCountingCodexBackend{AgentBackend: codexBackend}

	cfg := config.Default()
	cfg.Agent.ExperimentalThreadResume = true
	cfg.Agent.Effort.Code = "high"
	cfg.Agents.Backends = []config.AgentBackend{
		{ID: "codex", Kind: config.AgentBackendCodex},
	}
	cfg.Agents.Routes = []config.AgentRoute{
		{Name: "default", Role: runner.RoleCode, Backend: "codex", Model: "gpt-6-astra", Default: true},
	}
	cfg.Agents.ModelSelection = config.ResolveModelSelection(config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			runner.RoleCode: {Backend: new(config.AgentBackendCodex), Model: new("gpt-6-astra"), Effort: new("medium")},
		},
	}, config.ModelSelection{})

	const (
		headSHA         = "1111111111111111111111111111111111111111"
		workspaceDigest = "digest-resumable-checkpoint"
	)
	ws := &resumeStaticWorkspace{
		info: workspace.Info{Path: t.TempDir(), StartHeadSHA: headSHA},
		recovery: workspace.RecoveryState{
			HeadSHA:              headSHA,
			WorkspaceFingerprint: workspaceDigest,
		},
	}

	resumeState := store.AgentResumeState{
		DetentSessionID:  42,
		ProviderThreadID: "thread-existing",
		AgentBackendID:   "codex",
		AgentBackendKind: config.AgentBackendCodex,
		AgentRole:        runner.RoleCode,
		RequestedModel:   "gpt-6-astra",
	}

	r, err := runner.NewRunner(runner.Dependencies{
		Workflow:  config.Workflow{Config: cfg, Prompt: "Continue the issue"},
		Store:     &resumeSessionStore{state: resumeState},
		Workspace: ws,
		AgentBackends: map[string]runner.AgentBackend{
			"codex": backend,
		},
	})
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}

	priorCheckpoint := tracker.NativeCheckpoint{
		Resume:          "resume_session",
		Storage:         "local_only",
		Availability:    "available",
		WorktreeState:   "clean",
		HeadSHA:         headSHA,
		WorkspaceDigest: workspaceDigest,
		ExternalEffect:  "none",
		EffectState:     "none",
	}
	execution := &resumeRecordingExecution{
		recovery: tracker.NativeRecovery{
			Lease: tracker.NativeLease{
				ID:           "lease-current",
				MachineID:    "machine-1",
				FencingToken: 2,
			},
			Attempts: []tracker.NativeAttempt{
				{
					Status:     "interrupted",
					Checkpoint: &priorCheckpoint,
					NativeRunData: tracker.NativeRunData{
						AttemptID:    "attempt-prior",
						MachineID:    "machine-1",
						LeaseID:      "lease-prior",
						FencingToken: 1,
						Identity: &tracker.NativeExecutionIdentity{
							Role:            runner.RoleCode,
							Backend:         "codex",
							Model:           "gpt-6-astra",
							ReasoningEffort: "medium",
						},
					},
				},
			},
		},
	}

	ctx := t.Context()
	_, runErr := r.Run(ctx, runner.RunRequest{
		Execution: execution,
		Mode:      runner.RunModeImplement,
		Issue:     connector.Issue{ID: "wi_resume_codex_stall", Identifier: "example#2", Title: "Resume stall", State: "In Progress"},
	})

	if ctx.Err() != nil {
		t.Fatalf("parent context unexpectedly cancelled: %v", ctx.Err())
	}
	runCap, classified := backendcapacity.As(runErr)
	decision, ok := runner.FailureDecision(runErr)
	if !classified || runCap.Details.Type != backendcapacity.ErrorTypeTransientOverload || runCap.Details.Kind != backendcapacity.StartupTimeoutKind ||
		!runner.IsTransientOverload(runErr) || !ok || decision.Outcome != "instance" {
		t.Fatalf("runErr=%v classified=%v capacity=%+v transientOverload=%v decision=%+v, want instance StartupTimeoutKind",
			runErr, classified, runCap, runner.IsTransientOverload(runErr), decision)
	}
	if execution.startCalls != 0 || execution.checkpointCalls != 0 || len(execution.recoveryDecisions) != 0 {
		t.Fatalf("checkpoint not preserved: startCalls=%d startedIdentity=%+v checkpointCalls=%d recoveryDecisions=%+v",
			execution.startCalls, execution.startedIdentity, execution.checkpointCalls, execution.recoveryDecisions)
	}
	if backend.verifyCalls.Load() != 1 || factory.calls.Load() != 2 {
		t.Fatalf("verifyCalls=%d transportCalls=%d, want 1 and 2 (model/list + VerifyResume)",
			backend.verifyCalls.Load(), factory.calls.Load())
	}
}

type sendExpireCodexTransportFactory struct {
	failMethod string
	calls      atomic.Int32
}

func (f *sendExpireCodexTransportFactory) NewTransport(context.Context) (codex.Transport, error) {
	f.calls.Add(1)
	return &sendExpireCodexTransport{
		failMethod: f.failMethod,
		inbox:      make(chan codex.Message, 8),
		closed:     make(chan struct{}),
	}, nil
}

type sendExpireCodexTransport struct {
	failMethod string
	inbox      chan codex.Message
	closed     chan struct{}
	closeOnce  sync.Once
}

func (t *sendExpireCodexTransport) Send(ctx context.Context, msg codex.Message) error {
	if msg.Method == "initialize" {
		t.inbox <- codex.Message{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  json.RawMessage(`{"userAgent":"codex-cli/0.144.0"}`),
		}
		return nil
	}
	if msg.Method == t.failMethod {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (t *sendExpireCodexTransport) Receive(ctx context.Context) (codex.Message, error) {
	select {
	case <-ctx.Done():
		return codex.Message{}, ctx.Err()
	case <-t.closed:
		return codex.Message{}, io.EOF
	case msg := <-t.inbox:
		return msg, nil
	}
}

func (t *sendExpireCodexTransport) Close(context.Context) error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

type preTurnFlagCodexBackend struct {
	*codex.AgentBackend
	disableMCP              bool
	requireSubscriptionAuth bool
}

func (b *preTurnFlagCodexBackend) RunTurn(ctx context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	req.DisableMCP = req.DisableMCP || b.disableMCP
	req.RequireSubscriptionAuth = req.RequireSubscriptionAuth || b.requireSubscriptionAuth
	return b.AgentBackend.RunTurn(ctx, req, onUpdate)
}

func (b *preTurnFlagCodexBackend) RunTurnWithTools(ctx context.Context, req runner.AgentTurnRequest, tools []runner.AgentTool, handler runner.AgentToolHandler, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	req.DisableMCP = req.DisableMCP || b.disableMCP
	req.RequireSubscriptionAuth = req.RequireSubscriptionAuth || b.requireSubscriptionAuth
	return b.AgentBackend.RunTurnWithTools(ctx, req, tools, handler, onUpdate)
}

func TestNativeImplementationClassifiesPreTurnCodexSendDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		failMethod              string
		disableMCP              bool
		requireSubscriptionAuth bool
	}{
		{
			name:       "config/read send expires after initialize",
			failMethod: "config/read",
			disableMCP: true,
		},
		{
			name:                    "account/read send expires after initialize",
			failMethod:              "account/read",
			requireSubscriptionAuth: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			factory := &sendExpireCodexTransportFactory{failMethod: tc.failMethod}
			server, err := codex.NewAppServer(factory)
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			codexBackend, err := codex.NewAgentBackend(server, codex.Options{})
			if err != nil {
				t.Fatalf("NewAgentBackend() error = %v", err)
			}
			backend := &preTurnFlagCodexBackend{
				AgentBackend:            codexBackend,
				disableMCP:              tc.disableMCP,
				requireSubscriptionAuth: tc.requireSubscriptionAuth,
			}

			cfg := config.Default()
			cfg.Agent.MaxTurnDurationMS = 10
			cfg.Agent.MaxSessionDurationMS = 5000
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "codex", Kind: config.AgentBackendCodex},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: runner.RoleCode, Backend: "codex", Default: true},
			}

			r, err := runner.NewRunner(runner.Dependencies{
				Workflow:  config.Workflow{Config: cfg, Prompt: "Complete the issue"},
				Workspace: &reviewStaticWorkspace{info: workspace.Info{Path: t.TempDir()}},
				AgentBackends: map[string]runner.AgentBackend{
					"codex": backend,
				},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			execution := &reviewRoundRecordingExecution{}
			_, runErr := r.Run(t.Context(), runner.RunRequest{
				Execution: execution,
				Mode:      runner.RunModeImplement,
				Issue:     connector.Issue{ID: "wi_codex_pre_turn_send", Identifier: "example#3", Title: "Pre-turn send deadline", State: "Rework"},
			})

			runCap, classified := backendcapacity.As(runErr)
			decision, ok := runner.FailureDecision(runErr)
			if !classified || runCap.Details.Type != backendcapacity.ErrorTypeTransientOverload || runCap.Details.Kind != backendcapacity.StartupTimeoutKind ||
				!ok || decision.Outcome != "instance" || factory.calls.Load() != 1 || len(execution.verdicts) != 0 {
				t.Fatalf("runErr=%v classified=%v capacity=%+v decision=%+v launches=%d verdicts=%+v, want instance StartupTimeoutKind with 1 launch and 0 round verdicts",
					runErr, classified, runCap, decision, factory.calls.Load(), execution.verdicts)
			}
		})
	}
}
