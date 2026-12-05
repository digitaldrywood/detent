package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type sessionLimitsBackend struct {
	fakeCodexClient
	duringTurn func(AgentTurnRequest, AgentUpdateHandler) error
}

func (b *sessionLimitsBackend) RunTurn(ctx context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	if strings.HasPrefix(req.Prompt, progresscheck.FailureInstructions) {
		return b.fakeCodexClient.RunTurn(ctx, req, update)
	}
	return AgentTurnResult{}, b.duringTurn(req, update)
}

func TestRunnerSelectedSessionLimits(t *testing.T) {
	for _, mode := range []string{"worker", "validator", "triage"} {
		for _, stop := range []string{"duration", "tokens"} {
			t.Run(mode+"/"+stop, func(t *testing.T) {
				wantDuration, wantTokens := 60000, int64(100)
				cfg := config.Config{Agent: config.Agent{MaxSessionDurationMS: wantDuration, MaxSessionTokens: wantTokens, MaxTurnDurationMS: 30000, MaxTurns: 7}}
				cfg.Agents.ModelSelection = defaultRunnerStageSelection()
				issue := connector.Issue{ID: "limits", Identifier: "detent#2597"}
				duration := &controlledDurationLimit{}
				backend := &sessionLimitsBackend{fakeCodexClient: fakeCodexClient{models: selectionCatalog()}}
				sessions := &fakeSessionStore{sessionID: 2597}
				runner, err := NewRunner(Dependencies{ProcessSource: emptyProcessSource, Workflow: config.Workflow{Config: cfg, Prompt: "Work"}, Workspace: &fakeWorkspaceBackend{info: workspace.Info{Path: t.TempDir()}}, AgentBackend: backend, Store: sessions, sessionLimit: duration.Context, SecurityAuditRoot: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				backend.duringTurn = func(req AgentTurnRequest, update AgentUpdateHandler) error {
					wantTurnDuration, wantTurns := 30*time.Second, 0
					if mode == "triage" {
						wantTurnDuration, wantTurns = 2*time.Minute, 1
					}
					if req.MaxDuration != wantTurnDuration || req.MaxTurns != wantTurns {
						t.Fatalf("turn guards changed: %+v", req)
					}
					if duration.duration != time.Duration(wantDuration)*time.Millisecond {
						t.Fatalf("duration = %s", duration.duration)
					}
					if err := update(AgentUpdate{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: 10}}); err != nil {
						t.Fatal(err)
					}
					cfg.Agent.MaxSessionTokens = 9999
					cfg.Agent.MaxSessionDurationMS = 999999
					if err := runner.UpdateWorkflowChecked(config.Workflow{Config: cfg}); err != nil {
						t.Fatal(err)
					}
					if duration.duration != time.Duration(wantDuration)*time.Millisecond {
						t.Fatal("running duration changed")
					}
					if stop == "duration" {
						duration.Expire()
						return context.Canceled
					}
					return update(AgentUpdate{Type: AgentUpdateTokenUsage, Tokens: AgentTokenUsage{TotalTokens: wantTokens + 1}})
				}
				if mode != "validator" {
					runMode := RunModeImplement
					if mode == "triage" {
						runMode = RunModeTriage
					}
					_, err = runner.Run(t.Context(), RunRequest{Issue: issue, Mode: runMode, Attempt: 4, WorkAttemptID: 5602})
					if sessions.started.WorkAttemptID != 5602 {
						t.Fatalf("attempt changed: %+v", sessions.started)
					}
				} else {
					_, err = runner.Validate(t.Context(), testValidatorRequest(issue))
				}
				if stop == "duration" {
					if !errors.Is(err, ErrSessionDurationExceeded) {
						t.Fatalf("error = %v", err)
					}
				} else {
					var ceiling *SessionTokenCeilingError
					if !errors.As(err, &ceiling) || ceiling.CeilingTokens != wantTokens || ceiling.TotalTokens != wantTokens+1 {
						t.Fatalf("token limit error = %v", err)
					}
					if sessions.finished.TotalTokens != wantTokens+1 {
						t.Fatalf("usage reset: %+v", sessions.finished)
					}
				}
			})
		}
	}
}
