package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/codex"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestCodexSecurityAuditTypedRefusalClassification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		mode             string
		codexErrorInfo   string
		wantProviderCode string
		wantOperation    string
		wantCapacity     bool
		wantCapacityType backendcapacity.ErrorType
	}{
		{
			name:             "usage limit classifies as usage limit outage",
			mode:             "early_error",
			codexErrorInfo:   "usageLimitExceeded",
			wantProviderCode: "usage_limit_exceeded",
			wantOperation:    "turn/start",
			wantCapacity:     true,
			wantCapacityType: backendcapacity.ErrorTypeUsageLimit,
		},
		{
			name:             "server overloaded classifies as transient overload",
			mode:             "early_error",
			codexErrorInfo:   "serverOverloaded",
			wantProviderCode: "server_overloaded",
			wantOperation:    "turn/start",
			wantCapacity:     true,
			wantCapacityType: backendcapacity.ErrorTypeTransientOverload,
		},
		{
			name:             "rate limit exceeded classifies as transient overload",
			mode:             "early_error",
			codexErrorInfo:   "rate_limit_exceeded",
			wantProviderCode: "rate_limit_exceeded",
			wantOperation:    "turn/start",
			wantCapacity:     true,
			wantCapacityType: backendcapacity.ErrorTypeTransientOverload,
		},
		{
			name:             "overloaded error classifies as transient overload",
			mode:             "early_error",
			codexErrorInfo:   "overloaded_error",
			wantProviderCode: "overloaded_error",
			wantOperation:    "turn/start",
			wantCapacity:     true,
			wantCapacityType: backendcapacity.ErrorTypeTransientOverload,
		},
		{
			name:             "model at capacity classifies as transient overload",
			mode:             "early_error",
			codexErrorInfo:   "model_at_capacity",
			wantProviderCode: "model_at_capacity",
			wantOperation:    "turn/start",
			wantCapacity:     true,
			wantCapacityType: backendcapacity.ErrorTypeTransientOverload,
		},
		{
			name:             "unauthorized refusal does not trigger capacity outage",
			mode:             "early_error",
			codexErrorInfo:   "unauthorized",
			wantProviderCode: "unauthorized",
			wantOperation:    "turn/start",
			wantCapacity:     false,
		},
		{
			name:             "early unknown policy refusal maps to other without capacity outage",
			mode:             "early_error",
			codexErrorInfo:   "policy_violation",
			wantProviderCode: "other",
			wantOperation:    "turn/start",
			wantCapacity:     false,
		},
		{
			name:             "turn completed unknown policy refusal preserves other without capacity outage",
			mode:             "turn_completed",
			codexErrorInfo:   "policy_violation",
			wantProviderCode: "other",
			wantOperation:    "turn/completed",
			wantCapacity:     false,
		},
		{
			name:             "turn completed unauthorized refusal preserves turn/completed operation without capacity outage",
			mode:             "turn_completed",
			codexErrorInfo:   "unauthorized",
			wantProviderCode: "unauthorized",
			wantOperation:    "turn/completed",
			wantCapacity:     false,
		},
		{
			name:             "early error with blank codexErrorInfo does not synthesize provider refusal code",
			mode:             "early_error_blank",
			codexErrorInfo:   "",
			wantProviderCode: "",
			wantOperation:    "",
			wantCapacity:     false,
		},
		{
			name:             "legacy task_complete untyped failure does not synthesize provider refusal code",
			mode:             "legacy_task_complete",
			codexErrorInfo:   "",
			wantProviderCode: "",
			wantOperation:    "",
			wantCapacity:     false,
		},
		{
			name:             "turn completed untyped failure does not synthesize provider refusal code",
			mode:             "turn_completed",
			codexErrorInfo:   "",
			wantProviderCode: "",
			wantOperation:    "",
			wantCapacity:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server, err := codex.NewAppServer(&codexRefusalTransportFactory{
				mode:           tt.mode,
				codexErrorInfo: tt.codexErrorInfo,
			})
			if err != nil {
				t.Fatalf("codex.NewAppServer() error = %v", err)
			}
			codexBackend, err := codex.NewAgentBackend(server, codex.Options{ThreadSandbox: "read-only"})
			if err != nil {
				t.Fatalf("codex.NewAgentBackend() error = %v", err)
			}

			cfg := config.Default()
			cfg.Agents.ModelSelection.Enabled = new(false)
			cfg.Agents.Backends = []config.AgentBackend{
				{ID: "codex", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"},
			}
			cfg.Agents.Routes = []config.AgentRoute{
				{Name: "audit", Role: runner.RoleSecurityAudit, Backend: "codex", Model: "audit-model", Default: true},
			}

			r, err := runner.NewRunner(runner.Dependencies{
				Workflow:          config.Workflow{Config: cfg},
				Workspace:         &codexValidatorWorkspace{info: workspace.Info{Path: t.TempDir(), Key: "codex-audit-refusal"}},
				AgentBackends:     map[string]runner.AgentBackend{"codex": codexBackend},
				SecurityAuditRoot: t.TempDir(),
				Store:             &codexValidatorSessionStore{},
				Now:               func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
			})
			if err != nil {
				t.Fatalf("runner.NewRunner() error = %v", err)
			}

			_, err = r.Audit(t.Context(), runner.SecurityAuditRequest{
				Issue: connector.Issue{
					ID:         "wi_example",
					Identifier: "owner/repository#1",
					Title:      "Security audit refusal preservation",
				},
				Snapshot: securityaudit.Snapshot{
					ProjectID:  "prj_example",
					IssueID:    "wi_example",
					Identifier: "owner/repository#1",
					Repository: "owner/repository",
					BaseSHA:    "base",
					HeadSHA:    "head",
					Diff:       "diff --git a/internal/auth/handler.go b/internal/auth/handler.go\n@@ -1 +1 @@\n+prod\n",
				},
			})
			if err == nil {
				t.Fatal("Audit() succeeded, want typed provider refusal error")
			}

			var turnErr *codex.TurnFailedError
			if !errors.As(err, &turnErr) {
				t.Fatalf("Audit() error = %v (%T), want *codex.TurnFailedError", err, err)
			}
			if turnErr.ProviderCode != tt.wantProviderCode {
				t.Fatalf("TurnFailedError.ProviderCode = %q, want %q", turnErr.ProviderCode, tt.wantProviderCode)
			}
			if turnErr.Operation != tt.wantOperation {
				t.Fatalf("TurnFailedError.Operation = %q, want %q", turnErr.Operation, tt.wantOperation)
			}

			capacityErr, isCapacity := backendcapacity.As(err)
			if isCapacity != tt.wantCapacity {
				t.Fatalf("backendcapacity.As() = %+v, %v; want %v", capacityErr, isCapacity, tt.wantCapacity)
			}
			if tt.wantCapacity && (capacityErr.Details.Type != tt.wantCapacityType || capacityErr.Details.Kind != tt.wantProviderCode) {
				t.Fatalf("capacity details = %+v, want type=%q kind=%q", capacityErr.Details, tt.wantCapacityType, tt.wantProviderCode)
			}
			if tt.wantProviderCode != "" && !tt.wantCapacity {
				var carrier interface {
					NativeTerminalFailure() tracker.NativeTerminalFailure
				}
				if !errors.As(err, &carrier) {
					t.Fatalf("Audit() error = %v (%T), want NativeTerminalFailure carrier", err, err)
				}
				failure := carrier.NativeTerminalFailure()
				if failure.ErrorClass != "provider_refusal" {
					t.Fatalf("ErrorClass = %q, want provider_refusal", failure.ErrorClass)
				}
				if failure.ProviderCode != tt.wantProviderCode || failure.Operation != tt.wantOperation {
					t.Fatalf("terminal failure = %+v, want code=%q op=%q", failure, tt.wantProviderCode, tt.wantOperation)
				}
				if failure.Error == "" || failure.Provider != "codex" {
					t.Fatalf("terminal failure = %+v, want non-empty sanitized error and provider=codex", failure)
				}
				if strings.Contains(err.Error()+failure.Error+turnErr.BackendErrorMessage()+turnErr.BackendErrorBody(), "private refusal text") {
					t.Fatalf("private refusal text leaked in error=%q failure=%+v", err.Error(), failure)
				}
				decision, ok := runner.FailureDecision(err)
				if !ok || decision.Outcome != "instance" || decision.Reason != "provider account refused turn" {
					t.Fatalf("FailureDecision() = %+v, %v, want instance / provider account refused turn", decision, ok)
				}
			}
			if tt.wantProviderCode == "" {
				var carrier interface {
					NativeTerminalFailure() tracker.NativeTerminalFailure
				}
				if errors.As(err, &carrier) && carrier.NativeTerminalFailure().ErrorClass == "provider_refusal" {
					t.Fatalf("untyped failure wrongly marked provider_refusal: %+v", carrier.NativeTerminalFailure())
				}
			}
		})
	}
}

type codexRefusalTransportFactory struct {
	mode           string
	codexErrorInfo string
}

func (f *codexRefusalTransportFactory) NewTransport(context.Context) (codex.Transport, error) {
	return &codexRefusalTransport{mode: f.mode, codexErrorInfo: f.codexErrorInfo}, nil
}

type codexRefusalTransport struct {
	mode           string
	codexErrorInfo string
	mu             sync.Mutex
	queue          []codex.Message
	closed         bool
}

func (t *codexRefusalTransport) Send(_ context.Context, msg codex.Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return io.EOF
	}
	switch msg.Method {
	case "initialize":
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"userAgent":"codex-cli/test"}`)})
	case "config/read":
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"config":{}}`)})
	case "thread/start":
		t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"thread":{"id":"thread-1"},"model":"audit-model"}`)})
	case "turn/start":
		switch t.mode {
		case "turn_completed":
			t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"turn":{"id":"turn-1"}}`)})
			errPayload := map[string]any{"message": "private refusal text"}
			if t.codexErrorInfo != "" {
				errPayload["codexErrorInfo"] = t.codexErrorInfo
			}
			params, _ := json.Marshal(map[string]any{
				"threadId": "thread-1",
				"turn": map[string]any{
					"id":     "turn-1",
					"status": "failed",
					"error":  errPayload,
				},
			})
			t.queue = append(t.queue, codex.Message{Method: "turn/completed", Params: params})
			return nil
		case "legacy_task_complete":
			t.queue = append(t.queue, codex.Message{ID: msg.ID, Result: json.RawMessage(`{"turn":{"id":"turn-1"}}`)})
			params, _ := json.Marshal(map[string]any{
				"id": "turn-1",
				"msg": map[string]any{
					"type":   "task_complete",
					"status": "failed",
					"error":  map[string]any{"message": "private refusal text"},
				},
			})
			t.queue = append(t.queue, codex.Message{Method: "codex/event/task_complete", Params: params})
			return nil
		case "early_error_blank":
			params, _ := json.Marshal(map[string]any{
				"threadId": "thread-1",
				"error": map[string]any{
					"codexErrorInfo": "",
					"message":        "private refusal text",
				},
				"willRetry": false,
			})
			t.queue = append(t.queue, codex.Message{Method: "error", Params: params})
			return nil
		}
		params, _ := json.Marshal(map[string]any{
			"threadId": "thread-1",
			"error": map[string]any{
				"codexErrorInfo": t.codexErrorInfo,
				"message":        "private refusal text",
			},
			"willRetry": false,
		})
		t.queue = append(t.queue, codex.Message{Method: "error", Params: params})
	}
	return nil
}

func (t *codexRefusalTransport) Receive(context.Context) (codex.Message, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.queue) == 0 {
		return codex.Message{}, io.EOF
	}
	msg := t.queue[0]
	t.queue = t.queue[1:]
	return msg, nil
}

func (t *codexRefusalTransport) Close(context.Context) error {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	return nil
}
