//go:build !windows

package dispatch

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestNativeImplementStalledClaudeHandshakeTurnDeadlineRoutesToInstanceOwner(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		turnTimeout    time.Duration
		commandFactory func(*atomic.Int32) func(context.Context, []string) *exec.Cmd
		wantErrContain string
	}{
		{
			name:        "stalled sandbox handshake",
			turnTimeout: 250 * time.Millisecond,
			commandFactory: func(starts *atomic.Int32) func(context.Context, []string) *exec.Cmd {
				return func(ctx context.Context, _ []string) *exec.Cmd {
					starts.Add(1)
					return exec.CommandContext(ctx, "sh", "-c", "exec sleep 30")
				}
			},
			wantErrContain: "claude isolation handshake",
		},
		{
			name:        "provider deadline before launch acknowledgment",
			turnTimeout: 25 * time.Millisecond,
			commandFactory: func(starts *atomic.Int32) func(context.Context, []string) *exec.Cmd {
				return func(ctx context.Context, _ []string) *exec.Cmd {
					starts.Add(1)
					<-ctx.Done()
					return exec.CommandContext(ctx, "sh", "-c", "exit 0")
				}
			},
			wantErrContain: "start claude command",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var starts atomic.Int32
			backend, err := claudecode.NewAgentBackend(claudecode.Options{
				StallTimeout: 30 * time.Second,
				TurnTimeout:  tc.turnTimeout,
				IsolationPolicy: func() (isolation.Policy, error) {
					return isolation.Policy{Tier: isolation.Sandbox}, nil
				},
				CommandFactoryWithArgs: tc.commandFactory(&starts),
			})
			if err != nil {
				t.Fatalf("claudecode.NewAgentBackend() error = %v", err)
			}
			workspaces, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir()})
			if err != nil {
				t.Fatalf("workspace.NewFilesystem() error = %v", err)
			}
			cfg := config.Default()
			cfg.Tracker.Kind = config.TrackerHubNative
			cfg.Agent.MaxTurnDurationMS = int((5 * time.Minute) / time.Millisecond)
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "claude", Kind: config.AgentBackendClaudeCode, Provider: "anthropic"},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Backend: "claude"},
			}
			localRunner, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow:      config.Workflow{Config: cfg, Prompt: "Complete the native issue"},
				Workspace:     workspaces,
				AgentBackendFactory: runner.AgentBackendFactoryFunc(func(config.AgentBackend) (runner.AgentBackend, error) {
					return backend, nil
				}),
			})
			if err != nil {
				t.Fatalf("runner.NewRunner() error = %v", err)
			}

			execution := &startupRoundTestExecution{}
			_, err = localRunner.Run(t.Context(), runner.RunRequest{
				ProjectID: "local",
				Mode:      runner.RunModeImplement,
				Execution: execution,
				Issue:     connector.Issue{ID: "wi_stalled_claude", Identifier: "PRJ#1957", State: "Rework"},
			})
			if err == nil {
				t.Fatal("Run() error = nil, want classified Claude startup timeout")
			}
			if !strings.Contains(err.Error(), tc.wantErrContain) {
				t.Fatalf("Run() error = %v, want %q", err, tc.wantErrContain)
			}
			var providerTimeout *sessiontimeout.Error
			if !errors.As(err, &providerTimeout) || providerTimeout.Kind != sessiontimeout.TurnDeadline {
				t.Fatalf("Run() error = %v (providerTimeout=%+v), want sessiontimeout.TurnDeadline", err, providerTimeout)
			}
			capacityErr, ok := backendcapacity.As(err)
			if !ok || capacityErr.Details.Type != backendcapacity.ErrorTypeTransientOverload || capacityErr.Details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("Run() error = %v (capacity=%+v, %v), want transient startup timeout", err, capacityErr, ok)
			}
			decision, attributed := runner.FailureDecision(err)
			if !attributed || decision.Outcome != "instance" {
				t.Fatalf("FailureDecision() = %+v, %v, want instance", decision, attributed)
			}
			if len(execution.verdicts) != 0 {
				t.Fatalf("round verdicts recorded on Claude startup expiry: %+v", execution.verdicts)
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("claude command starts = %d, want 1 (no round loop continuation)", got)
			}
		})
	}
}
