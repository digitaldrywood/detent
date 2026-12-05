package readtools_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubclient/internal/scenariotest"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
	"github.com/digitaldrywood/detent/internal/hubclient/readtools"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
)

func TestMain(m *testing.M) { os.Exit(testsupport.RunMain(m)) }
func TestNativeCommentReadFallback(t *testing.T) {
	runNativeCommentReadFallback(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
func TestNativeExecutionReadToolsKeepHostAuthority(t *testing.T) {
	runNativeExecutionReadToolsKeepHostAuthority(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}
func TestNativeChangeOversizedReviewRecovery(t *testing.T) {
	runNativeChangeOversizedReviewRecovery(t, scenariotest.Constructors{New: nativechange.NewExecution, Recovered: nativechange.NewRecoveredExecution})
}

type stubReadToolReader struct{ calls int }

func (s *stubReadToolReader) ReadAgentTool(context.Context, runner.AgentToolCall, time.Time) (operatortool.Result, error) {
	s.calls++
	return operatortool.Result{Content: json.RawMessage(`{"ok":true}`)}, nil
}

type stubReadToolAuthority struct{ err error }

func (s stubReadToolAuthority) Validate(context.Context) error { return s.err }

func TestToolsScopedToolRegistrationAndAuthority(t *testing.T) {
	t.Parallel()
	reader := &stubReadToolReader{}
	authority := &stubReadToolAuthority{}
	var handledArgs []string
	tools, handler := readtools.Tools(
		reader,
		authority,
		time.Now,
		readtools.ScopedTool{Tool: runner.AgentTool{Name: ""}, Handle: func(context.Context, json.RawMessage) (runner.AgentToolResult, error) {
			t.Fatal("empty-name scoped tool must not be called")
			return runner.AgentToolResult{}, nil
		}},
		readtools.ScopedTool{Tool: runner.AgentTool{Name: "ignored_nil_handler"}},
		readtools.ScopedTool{
			Tool: runner.AgentTool{
				Name:        operatortool.AddComment,
				Description: "Scoped comment tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"body":{"type":"string"}},"required":["body"],"additionalProperties":false}`),
			},
			Handle: func(_ context.Context, raw json.RawMessage) (runner.AgentToolResult, error) {
				handledArgs = append(handledArgs, string(raw))
				return runner.AgentToolResult{Content: `{"id":"cmt_1"}`, Success: true}, nil
			},
		},
	)

	var foundComment, foundNilHandler bool
	for _, tool := range tools {
		if tool.Name == operatortool.AddComment {
			foundComment = true
		}
		if tool.Name == "ignored_nil_handler" || tool.Name == "" {
			foundNilHandler = true
		}
	}
	if !foundComment {
		t.Fatal("readtools.Tools omitted valid ScopedTool")
	}
	if foundNilHandler {
		t.Fatal("readtools.Tools registered invalid ScopedTool")
	}

	result, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: json.RawMessage(`{"body":"evidence"}`)})
	if err != nil || !result.Success || result.Content != `{"id":"cmt_1"}` {
		t.Fatalf("scoped tool dispatch = (%+v, %v), want success", result, err)
	}
	if len(handledArgs) != 1 || handledArgs[0] != `{"body":"evidence"}` || reader.calls != 0 {
		t.Fatalf("unexpected dispatch state: handled=%v readerCalls=%d", handledArgs, reader.calls)
	}

	authority.err = runner.ErrExecutionAuthorityUnavailable
	refused, err := handler(t.Context(), runner.AgentToolCall{Name: operatortool.AddComment, Arguments: json.RawMessage(`{"body":"after loss"}`)})
	if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || refused.Success {
		t.Fatalf("scoped tool without authority = (%+v, %v), want ErrExecutionAuthorityUnavailable", refused, err)
	}
	if len(handledArgs) != 1 {
		t.Fatalf("scoped tool handler ran without authority: handled=%v", handledArgs)
	}
}
