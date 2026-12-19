package runner

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type completionFormatRepairBackend struct {
	mu        sync.Mutex
	turns     int
	requests  []AgentTurnRequest
	threadID  string
	verifyErr error
	responses func(turn int, req AgentTurnRequest) string
}

func (b *completionFormatRepairBackend) VerifyResume(_ context.Context, _ AgentProcessRequest, resume AgentResume) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.verifyErr != nil {
		return b.verifyErr
	}
	if resume.ThreadID != b.threadID {
		return ErrAgentResumeUnavailable
	}
	return nil
}

func (b *completionFormatRepairBackend) RunTurn(_ context.Context, req AgentTurnRequest, update AgentUpdateHandler) (AgentTurnResult, error) {
	b.mu.Lock()
	b.turns++
	turn := b.turns
	b.requests = append(b.requests, req)
	b.mu.Unlock()

	delta := b.responses(turn, req)
	if err := update(AgentUpdate{Type: AgentUpdateTurnStarted, ThreadID: b.threadID, TurnID: fmt.Sprintf("turn-%d", turn)}); err != nil {
		return AgentTurnResult{}, err
	}
	if err := update(AgentUpdate{Type: AgentUpdateMessageDelta, Delta: delta}); err != nil {
		return AgentTurnResult{}, err
	}
	if err := update(AgentUpdate{Type: AgentUpdateTurnCompleted, Status: "completed"}); err != nil {
		return AgentTurnResult{}, err
	}
	return AgentTurnResult{ThreadID: b.threadID, TurnID: fmt.Sprintf("turn-%d", turn)}, nil
}

func TestRunnerRunRepairsMalformedHumanActionInSameSession(t *testing.T) {
	t.Parallel()

	validBlocked := "Need a decision before proceeding.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Which storage backend should we use?\"\ndecision_request:\n  summary: \"Storage choice is unspecified.\"\n  question: \"Which storage backend should we use?\"\n  custom_allowed: true\n  options:\n    - label: \"Use PostgreSQL\"\n      consequence: \"Resumes implementation with PostgreSQL.\"\n      target_state: Rework\n      recommended: true\n    - label: \"Use Redis\"\n      consequence: \"Returns to Todo to scope Redis.\"\n      target_state: Todo\n```"

	tests := []struct {
		name           string
		verifyErr      error
		firstMessage   string
		wantTurns      int
		wantPromptHas  string
		wantValidBlock bool
	}{
		{
			name:           "missing decision_request repaired in same session",
			firstMessage:   "Need a decision before proceeding.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Which storage backend should we use?\"\n```",
			wantTurns:      2,
			wantPromptHas:  "blocked completion with human_action requires a decision_request",
			wantValidBlock: true,
		},
		{
			name:           "malformed decision_request repaired in same session",
			firstMessage:   "Need a decision before proceeding.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Which storage backend should we use?\"\ndecision_request:\n  summary: \"Storage choice.\"\n  question: \"\"\n  options:\n    - label: \"Only one\"\n      consequence: \"Not enough options.\"\n      target_state: Rework\n```",
			wantTurns:      2,
			wantPromptHas:  "decision_request.question is required",
			wantValidBlock: true,
		},
		{
			name:           "non-resumable session keeps malformed signal uninferred",
			verifyErr:      ErrAgentResumeUnsupported,
			firstMessage:   "Need a decision.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Which storage backend should we use?\"\n```",
			wantTurns:      1,
			wantValidBlock: false,
		},
		{
			name:           "more than two malformed responses repaired in same session",
			firstMessage:   "Need a decision before proceeding.\n\n```detent-status\nschema: 1\nstatus: blocked\nblockers: []\nhuman_action: \"Which storage backend should we use?\"\n```",
			wantTurns:      4,
			wantPromptHas:  "blocked completion with human_action requires a decision_request",
			wantValidBlock: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ws := &fakeWorkspaceBackend{
				info: workspace.Info{Path: t.TempDir(), Key: "issue-human-repair", Branch: "detent/issue-human-repair"},
			}
			backend := &completionFormatRepairBackend{
				threadID:  "code-thread-1",
				verifyErr: tt.verifyErr,
				responses: func(turn int, _ AgentTurnRequest) string {
					if !tt.wantValidBlock || turn < tt.wantTurns {
						return tt.firstMessage
					}
					return validBlocked
				},
			}
			r, err := NewRunner(Dependencies{
				ProcessSource: emptyProcessSource,
				Workflow: config.Workflow{
					Config: config.Config{
						Agents: config.Agents{
							Backends: []config.AgentBackend{{ID: "codex", Kind: "codex", Protocol: "app-server", Command: "codex app-server"}},
							Routes:   []config.AgentRoute{{Backend: "codex", Default: true}},
						},
					},
					Prompt: "Implement {{ issue.identifier }}",
				},
				Workspace:    ws,
				AgentBackend: backend,
			})
			if err != nil {
				t.Fatal(err)
			}

			result, err := r.Run(t.Context(), RunRequest{
				Issue: connector.Issue{ID: "issue-1", Identifier: "owner/repo#1", Title: "Choose storage"},
				Mode:  RunModeImplement,
			})
			if err != nil {
				t.Fatalf("Run() unexpected error = %v", err)
			}
			if backend.turns != tt.wantTurns {
				t.Fatalf("coding turns = %d, want %d", backend.turns, tt.wantTurns)
			}
			if tt.wantTurns > 1 {
				if backend.requests[1].Resume.ThreadID != "code-thread-1" {
					t.Fatalf("repair turn resume thread = %q, want code-thread-1", backend.requests[1].Resume.ThreadID)
				}
				if !strings.Contains(backend.requests[1].Prompt, tt.wantPromptHas) {
					t.Fatalf("repair prompt = %q, want containing %q", backend.requests[1].Prompt, tt.wantPromptHas)
				}
			}
			signal, reported := workpad.SignalFromComment(result.FinalMessage, "", "")
			if !reported || signal == nil {
				t.Fatalf("expected detent-status signal in final message: %q", result.FinalMessage)
			}
			compErr := workpad.ValidateCompletionDecision(signal)
			if tt.wantValidBlock {
				if compErr != nil {
					t.Fatalf("ValidateCompletionDecision() error = %v, want nil", compErr)
				}
				if signal.DecisionRequest == nil {
					t.Fatal("expected populated DecisionRequest after same-session repair")
				}
			} else if compErr == nil {
				t.Fatal("expected malformed human_action to remain rejected when session is non-resumable")
			}
		})
	}
}
