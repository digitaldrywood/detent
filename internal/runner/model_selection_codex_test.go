package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/codex"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestCodexValidatorRequiresRuntimeObservedModelProvenance(t *testing.T) {
	t.Parallel()

	const targetModel = "gpt-6.2-astra"

	tests := []struct {
		name           string
		reportedModel  string
		wantErr        bool
		wantErrContain string
	}{
		{
			name:           "codex thread response omitting model fails closed instead of publishing pass",
			reportedModel:  "",
			wantErr:        true,
			wantErrContain: `did not report a runtime-observed resolved model for configured model "gpt-6.2-astra"`,
		},
		{
			name:          "codex thread response reporting configured model succeeds",
			reportedModel: targetModel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, err := codex.NewAppServer(&codexModelSelectionTransportFactory{
				catalogModel:  targetModel,
				reportedModel: tt.reportedModel,
			})
			if err != nil {
				t.Fatalf("codex.NewAppServer() error = %v", err)
			}
			codexBackend, err := codex.NewAgentBackend(server, codex.Options{ThreadSandbox: "read-only"})
			if err != nil {
				t.Fatalf("codex.NewAgentBackend() error = %v", err)
			}

			cfg := config.Default()
			cfg.Gate.Validator.Enabled = true
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "default", Role: runner.RoleCode, Backend: "codex", Default: true},
			}
			cfg.Agents.ModelSelection = config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					runner.RoleValidator: {Backend: new(config.AgentBackendCodex), Model: new(targetModel), Effort: new("medium")},
				},
			}

			sessions := &codexValidatorSessionStore{}
			r, err := runner.NewRunner(runner.Dependencies{
				Workflow: config.Workflow{Config: cfg, Prompt: "Complete the issue."},
				Workspace: &codexValidatorWorkspace{
					info: workspace.Info{Path: t.TempDir(), Key: "codex-validator-provenance"},
				},
				AgentBackends: map[string]runner.AgentBackend{"codex": codexBackend},
				Store:         sessions,
			})
			if err != nil {
				t.Fatalf("runner.NewRunner() error = %v", err)
			}

			result, err := r.Validate(t.Context(), runner.ValidatorRequest{
				Issue: connector.Issue{
					ID:           "wi_example",
					Identifier:   "owner/repository#1",
					Title:        "Verify model provenance",
					PRRepository: "owner/repository",
					PullRequest:  &connector.PullRequest{Number: 1, BaseSHA: "base", HeadSHA: "head"},
				},
				Diff: &connector.ValidationDiff{
					Repository: "owner/repository",
					PRNumber:   1,
					BaseSHA:    "base",
					HeadSHA:    "head",
					Files:      []string{"a.go"},
					Digest:     "sha256:diff",
					Patch:      "diff --git a/a.go b/a.go\n@@ -0,0 +1 @@\n+package a\n",
				},
			})
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Validate() succeeded with verdict=%q, want error containing %q", result.Verdict, tt.wantErrContain)
				}
				if !errors.Is(err, runner.ErrValidatorInfrastructure) {
					t.Fatalf("Validate() error = %v, want ErrValidatorInfrastructure", err)
				}
				if !strings.Contains(err.Error(), tt.wantErrContain) {
					t.Fatalf("Validate() error = %v, want substring %q", err, tt.wantErrContain)
				}
				if sessions.finished.FinalState != runner.FinalStateFailed {
					t.Fatalf("session final state = %q, want %q", sessions.finished.FinalState, runner.FinalStateFailed)
				}
				if sessions.finished.RuntimeIdentity.ResolvedModel.Provenance != agentidentity.ProvenanceConfigured {
					t.Fatalf("session resolved model provenance = %q, want %q", sessions.finished.RuntimeIdentity.ResolvedModel.Provenance, agentidentity.ProvenanceConfigured)
				}
				return
			}

			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if result.Verdict != gate.ValidatorVerdictPass {
				t.Fatalf("Validate() verdict = %q, want %q", result.Verdict, gate.ValidatorVerdictPass)
			}
			if sessions.finished.RuntimeIdentity.ResolvedModel.Value != targetModel || sessions.finished.RuntimeIdentity.ResolvedModel.Provenance != agentidentity.ProvenanceRuntime {
				t.Fatalf("session resolved model = %+v, want %q with %q provenance", sessions.finished.RuntimeIdentity.ResolvedModel, targetModel, agentidentity.ProvenanceRuntime)
			}
		})
	}
}

type codexModelSelectionTransportFactory struct {
	catalogModel  string
	reportedModel string
}

func (f *codexModelSelectionTransportFactory) NewTransport(context.Context) (codex.Transport, error) {
	return &codexModelSelectionTransport{
		catalogModel:  f.catalogModel,
		reportedModel: f.reportedModel,
	}, nil
}

type codexModelSelectionTransport struct {
	mu            sync.Mutex
	catalogModel  string
	reportedModel string
	queue         []codex.Message
}

func (t *codexModelSelectionTransport) Send(_ context.Context, msg codex.Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch msg.Method {
	case "initialize":
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{}`)})
	case "config/read":
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"config":{}}`)})
	case "model/list":
		payload, err := json.Marshal(map[string]any{
			"data": []map[string]any{
				{
					"id":                        t.catalogModel,
					"model":                     t.catalogModel,
					"supportedReasoningEfforts": []map[string]string{{"reasoningEffort": "medium"}},
				},
			},
		})
		if err != nil {
			return err
		}
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: payload})
	case "thread/start":
		resp := map[string]any{"thread": map[string]any{"id": "thread-1"}}
		if t.reportedModel != "" {
			resp["model"] = t.reportedModel
		}
		payload, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: payload})
	case "turn/start":
		t.queue = append(t.queue,
			codex.Message{ID: msg.ID, Result: json.RawMessage(`{"turn":{"id":"turn-1"}}`)},
			codex.Message{
				Method: "item/agentMessage/delta",
				Params: json.RawMessage(`{"threadId":"thread-1","turnId":"turn-1","delta":"{\"verdict\":\"pass\",\"score\":1,\"summary\":\"verified\"}"}`),
			},
			codex.Message{
				Method: "turn/completed",
				Params: json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
			},
		)
	}
	return nil
}

func (t *codexModelSelectionTransport) Receive(context.Context) (codex.Message, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.queue) == 0 {
		return codex.Message{}, io.EOF
	}
	msg := t.queue[0]
	t.queue = t.queue[1:]
	return msg, nil
}

func (*codexModelSelectionTransport) Close(context.Context) error { return nil }

type codexValidatorWorkspace struct {
	info workspace.Info
}

func (w *codexValidatorWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}

func (*codexValidatorWorkspace) Cleanup(context.Context, string) error { return nil }
func (*codexValidatorWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}
func (*codexValidatorWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}
func (*codexValidatorWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

type codexValidatorSessionStore struct {
	finished store.SessionFinish
}

func (*codexValidatorSessionStore) StartSession(context.Context, store.SessionStart) (int64, error) {
	return 71, nil
}

func (s *codexValidatorSessionStore) FinishSession(_ context.Context, _ int64, finish store.SessionFinish) error {
	s.finished = finish
	return nil
}

func (*codexValidatorSessionStore) RecordUsageEvent(context.Context, store.UsageEvent) (int64, error) {
	return 1, nil
}
