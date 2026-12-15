//go:build !windows

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type triggerableTurnDeadlineContext struct {
	parent context.Context
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
}

func newTriggerableTurnDeadlineContext(parent context.Context) (*triggerableTurnDeadlineContext, func(error), func()) {
	c := &triggerableTurnDeadlineContext{
		parent: parent,
		done:   make(chan struct{}),
	}
	stop := context.AfterFunc(parent, func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = parent.Err()
			c.mu.Unlock()
			close(c.done)
		})
	})
	expire := func(cause error) {
		stop()
		c.once.Do(func() {
			c.mu.Lock()
			c.err = errors.Join(cause, context.DeadlineExceeded)
			c.mu.Unlock()
			close(c.done)
		})
	}
	cleanup := func() {
		stop()
		c.once.Do(func() {
			c.mu.Lock()
			c.err = context.Canceled
			c.mu.Unlock()
			close(c.done)
		})
	}
	return c, expire, cleanup
}

func (c *triggerableTurnDeadlineContext) Deadline() (time.Time, bool) {
	return c.parent.Deadline()
}

func (c *triggerableTurnDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggerableTurnDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *triggerableTurnDeadlineContext) Value(key any) any {
	return c.parent.Value(key)
}

func TestNativeImplementStalledClaudeHandshakeTurnDeadlineRoutesToInstanceOwner(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		waitForInitialize bool
		commandFactory    func(*atomic.Int32, string, chan struct{}) func(context.Context, []string) *exec.Cmd
		wantErrContain    string
	}{
		{
			name:              "stalled sandbox handshake",
			waitForInitialize: true,
			commandFactory: func(starts *atomic.Int32, readyFile string, _ chan struct{}) func(context.Context, []string) *exec.Cmd {
				return func(ctx context.Context, _ []string) *exec.Cmd {
					starts.Add(1)
					return exec.CommandContext(ctx, "sh", "-c", fmt.Sprintf("IFS= read -r _ && : > %q && exec sleep 60", readyFile))
				}
			},
			wantErrContain: "claude isolation handshake",
		},
		{
			name: "provider deadline before launch acknowledgment",
			commandFactory: func(starts *atomic.Int32, _ string, started chan struct{}) func(context.Context, []string) *exec.Cmd {
				return func(ctx context.Context, _ []string) *exec.Cmd {
					starts.Add(1)
					close(started)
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
			readyFile := filepath.Join(t.TempDir(), "initialize.ready")
			factoryStarted := make(chan struct{})
			timeoutInstalled := make(chan func(), 1)
			var installOnce sync.Once
			backend, err := claudecode.NewAgentBackend(claudecode.Options{
				StallTimeout: 30 * time.Second,
				TurnTimeout:  4 * time.Minute,
				TimeoutContext: func(parent context.Context, _ time.Duration, cause error) (context.Context, context.CancelFunc) {
					wrapped, expire, cleanup := newTriggerableTurnDeadlineContext(parent)
					installOnce.Do(func() {
						timeoutInstalled <- func() { expire(cause) }
					})
					return wrapped, cleanup
				},
				IsolationPolicy: func() (isolation.Policy, error) {
					return isolation.Policy{Tier: isolation.Sandbox}, nil
				},
				CommandFactoryWithArgs: tc.commandFactory(&starts, readyFile, factoryStarted),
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
			runDone := make(chan error, 1)
			go func() {
				_, runErr := localRunner.Run(t.Context(), runner.RunRequest{
					ProjectID: "local",
					Mode:      runner.RunModeImplement,
					Execution: execution,
					Issue:     connector.Issue{ID: "wi_stalled_claude", Identifier: "PRJ#1957", State: "Rework"},
				})
				runDone <- runErr
			}()
			triggerTimeout := <-timeoutInstalled
			if tc.waitForInitialize {
				testenv.WaitUntil(t, t.Context(), func() error {
					_, statErr := os.Stat(readyFile)
					return statErr
				})
			} else {
				<-factoryStarted
			}
			triggerTimeout()
			err = <-runDone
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
