package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	initializeRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0.0"}}}`
	initializedNotice = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

func TestInitializeNegotiatesProtocolVersions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		requested string
		want      string
	}{
		{name: "current", requested: "2025-11-25", want: "2025-11-25"},
		{name: "June 2025", requested: "2025-06-18", want: "2025-06-18"},
		{name: "March 2025", requested: "2025-03-26", want: "2025-03-26"},
		{name: "November 2024", requested: "2024-11-05", want: "2024-11-05"},
		{name: "modern version requires metadata, not handshake", requested: ProtocolVersion, want: LegacyProtocolVersion},
		{name: "unsupported", requested: "2099-01-01", want: LegacyProtocolVersion},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			request := strings.Replace(initializeRequest, LegacyProtocolVersion, test.requested, 1)
			responses := exchange(t, nil, request)
			if len(responses) != 1 {
				t.Fatalf("responses = %d, want 1", len(responses))
			}
			var result struct {
				ProtocolVersion string `json:"protocolVersion"`
				Capabilities    struct {
					Tools map[string]any `json:"tools"`
				} `json:"capabilities"`
				ServerInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"serverInfo"`
			}
			decodeResult(t, responses[0], &result)
			if result.ProtocolVersion != test.want || result.ServerInfo.Name != serverName || result.ServerInfo.Version != "test-version" || result.Capabilities.Tools == nil {
				t.Fatalf("initialize result = %#v, want protocol %q and tool capability", result, test.want)
			}
		})
	}
}

func TestListToolsUsesSharedCatalog(t *testing.T) {
	t.Parallel()

	responses := exchange(t, nil,
		initializeRequest,
		initializedNotice,
		`{"jsonrpc":"2.0","id":"list","method":"tools/list","params":{}}`,
	)
	if len(responses) != 2 {
		t.Fatalf("responses = %d, want 2", len(responses))
	}
	var result struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	decodeResult(t, responses[1], &result)
	definitions := operatortool.Catalog()
	if len(result.Tools) != len(definitions) {
		t.Fatalf("tools = %d, want %d", len(result.Tools), len(definitions))
	}
	for index, definition := range definitions {
		tool := result.Tools[index]
		if tool.Name != definition.Name || tool.Description != definition.Description || !jsonEqual(tool.InputSchema, definition.InputSchema) {
			t.Fatalf("tool[%d] = %#v, want %#v", index, tool, definition)
		}
	}
}

func TestProtocolErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		messages []string
		wantCode int
		wantID   string
	}{
		{name: "malformed JSON", messages: []string{`{"jsonrpc":`}, wantCode: codeParseError, wantID: "null"},
		{name: "non-object request", messages: []string{`[]`}, wantCode: codeInvalidRequest, wantID: "null"},
		{name: "fractional request ID", messages: []string{`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`}, wantCode: codeInvalidRequest, wantID: "null"},
		{name: "invalid request ID", messages: []string{`{"jsonrpc":"2.0","id":{},"method":"ping"}`}, wantCode: codeInvalidRequest, wantID: "null"},
		{name: "operation before initialized", messages: []string{`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`}, wantCode: codeNotInitialized, wantID: "2"},
		{name: "unknown method", messages: []string{initializeRequest, initializedNotice, `{"jsonrpc":"2.0","id":2,"method":"resources/list"}`}, wantCode: codeMethodNotFound, wantID: "2"},
		{name: "malformed list parameters", messages: []string{initializeRequest, initializedNotice, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"cursor":"next"}}`}, wantCode: codeInvalidParams, wantID: "2"},
		{name: "arguments are not object", messages: []string{initializeRequest, initializedNotice, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"board_state","arguments":[]}}`}, wantCode: codeInvalidParams, wantID: "2"},
		{name: "unknown tool", messages: []string{initializeRequest, initializedNotice, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"missing","arguments":{}}}`}, wantCode: codeInvalidParams, wantID: "2"},
		{name: "mutation tool", messages: []string{initializeRequest, initializedNotice, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"propose_move_item","arguments":{}}}`}, wantCode: codeInvalidParams, wantID: "2"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			executor := &countingExecutor{}
			responses := exchange(t, executor, test.messages...)
			response := responses[len(responses)-1]
			if response.Error == nil || response.Error.Code != test.wantCode || string(response.ID) != test.wantID {
				t.Fatalf("response = %#v, want code %d and ID %s", response, test.wantCode, test.wantID)
			}
			if (test.name == "unknown tool" || test.name == "mutation tool") && executor.calls.Load() != 0 {
				t.Fatalf("executor calls = %d, want 0", executor.calls.Load())
			}
		})
	}
}

func TestToolCallReturnsStructuredAndTextContent(t *testing.T) {
	t.Parallel()

	observedAt := time.Date(2026, 8, 8, 2, 30, 0, 0, time.UTC)
	stored := &tracker.AttemptDiff{ID: "diff_a", AttemptID: "attempt_a", Producer: tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: "attempt_a"}, Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 2}, CreatedAt: observedAt.Add(-time.Hour), Files: []tracker.AttemptDiffFile{}}
	for _, test := range []struct {
		name string
		diff *tracker.AttemptDiff
	}{
		{"absent stored generation", nil},
		{"stored generation", stored},
	} {
		t.Run(test.name, func(t *testing.T) {
			content, err := operatortool.BoundedChangeResult(operatortool.ChangeResult{ProjectID: "prj_p", WorkItemID: "wi_i", GeneratedAt: observedAt, Freshness: "live", Diff: test.diff})
			if err != nil {
				t.Fatal(err)
			}
			client := startLiveServer(t, &staticExecutor{result: content})
			client.write(initializeRequest)
			client.read()
			client.write(initializedNotice)
			client.write(`{"jsonrpc":"2.0","id":"call-1","method":"tools/call","params":{"name":"get_work_item_diff","arguments":{"project_id":"prj_p","work_item_id":"wi_i"}}}`)
			response := client.read()
			client.close()

			var result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent map[string]json.RawMessage `json:"structuredContent"`
				IsError           bool                       `json:"isError"`
			}
			decodeResult(t, response, &result)
			if result.IsError || len(result.Content) != 1 || string(result.StructuredContent["freshness"]) != `"live"` {
				t.Fatalf("tool result = %#v", result)
			}
			if _, wrapped := result.StructuredContent["content"]; wrapped {
				t.Fatalf("structured result was wrapped: %#v", result.StructuredContent)
			}
			if result.Content[0].Type != "text" || result.Content[0].Text != string(content.Content) {
				t.Fatalf("text result = %#v", result.Content)
			}
			raw, present := result.StructuredContent["diff"]
			if !present {
				t.Fatal("nullable diff field omitted")
			}
			if test.diff == nil {
				if string(raw) != "null" {
					t.Fatalf("absent diff = %s, want null", raw)
				}
			} else {
				var diff tracker.AttemptDiff
				if err := json.Unmarshal(raw, &diff); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(diff, *test.diff) {
					t.Fatalf("stored diff = %#v, want %#v", diff, *test.diff)
				}
			}
		})
	}
}

func TestToolCallReturnsTextContentForLegacyVersions(t *testing.T) {
	t.Parallel()

	content := json.RawMessage(`{"generated_at":"2026-08-08T02:30:00Z","freshness":"live","items":[]}`)
	tests := []struct {
		name    string
		version string
	}{
		{name: "March 2025", version: "2025-03-26"},
		{name: "November 2024", version: "2024-11-05"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			executor := &staticExecutor{result: operatortool.Result{Content: content}}
			client := startLiveServer(t, executor)
			client.write(strings.Replace(initializeRequest, LegacyProtocolVersion, test.version, 1))
			client.read()
			client.write(initializedNotice)
			client.write(`{"jsonrpc":"2.0","id":"call-1","method":"tools/call","params":{"name":"board_state","arguments":{"limit":1}}}`)
			response := client.read()
			client.close()

			var result struct {
				Content           []textContent   `json:"content"`
				StructuredContent json.RawMessage `json:"structuredContent"`
			}
			decodeResult(t, response, &result)
			if len(result.Content) != 1 || result.Content[0].Type != "text" || result.Content[0].Text != string(content) || len(result.StructuredContent) != 0 {
				t.Fatalf("tool result = %#v, want one JSON text content block", result)
			}
		})
	}
}

func TestToolExecutionErrorIsDistinctFromEmptyResult(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"internal", errors.New("credential-sensitive-value invitation-secret prompt-body support-token billing-secret sentinel"), "Operator tool is unavailable"},
		{"missing", explain.ErrNotFound, "work item not found in this project"},
		{"unauthorized project", operatortool.ErrProjectScopeRequired, operatortool.ErrProjectScopeRequired.Error()},
		{"access denied", operatortool.ErrAccessDenied, operatortool.ErrAccessDenied.Error()},
		{"provider unavailable", operatortool.ErrProviderUnavailable, `{"code":"provider_unavailable","message":"identity provider is unavailable"}`},
		{"uncertain mutation", mutation.ErrUncertain, mutation.ErrUncertain.Error()},
		{"mutation conflict", mutation.ErrConflict, mutation.ErrConflict.Error()},
		{"hosted allowance", &operatortool.AllowanceError{Code: "allowance_exhausted", HTTPStatus: 429, Message: "Hosted collaboration_bytes allowance reached", Resource: "collaboration_bytes", Allowance: 1073741824, Consumption: 1074232321, Recovery: "Inspect billing_usage.hosted_plan_page with owner/admin authority"}, `{"code":"allowance_exhausted","http_status":429,"message":"Hosted collaboration_bytes allowance reached","resource":"collaboration_bytes","allowance":1073741824,"consumption":1074232321,"recovery":"Inspect billing_usage.hosted_plan_page with owner/admin authority"}`},
		{"read fault", &operatortool.ReadUnavailableError{Err: errors.New("database fault sentinel")}, "Operator tool is unavailable"},
		{"oversized result", &operatortool.ResultTooLargeError{SizeBytes: 300000, LimitBytes: operatortool.MaxResultBytes}, `{"code":"result_too_large","size_bytes":300000,"limit_bytes":262144}`},
		{"argument validation", nativeMoveArgumentError(), `{"code":"invalid_request","message":"expected_revision: is required"}`},
		{"runner selection", &operatortool.RequestError{Code: "invalid_request", Message: "Multiple runners report this project; select runner_id"}, `{"code":"invalid_request","message":"Multiple runners report this project; select runner_id"}`},
		{"oversized Change record", operatortool.ChangeRecordTooLarge(), `{"code":"change_record_too_large","message":"A Change record with its required evidence envelope exceeds the 262144-byte result budget. Inspect the exact version or artifact through its scoped read; the record requires an operator repair. No evidence was reported as passing."}`},
		{"revision", &operatortool.ConflictError{Code: "revision_conflict", CurrentRevision: 4}, `{"code":"revision_conflict","current_revision":"4"}`},
		{"policy mismatch", &operatortool.ConflictError{Code: "policy_mismatch", Message: "Approved policy changed; inspect the current policy and supply its expected_policy_id"}, `{"code":"policy_mismatch","message":"Approved policy changed; inspect the current policy and supply its expected_policy_id"}`},
		{"stale", &operatortool.ConflictError{Code: "stale_execution", Details: &operatortool.ConflictDetails{}}, `{"code":"stale_execution","details":{"expected_attempt_id":null,"current_attempt_id":null}}`},
	} {
		for _, version := range []string{"2024-11-05", "2025-11-25"} {
			t.Run(test.name+"/"+version, func(t *testing.T) {
				executor := &staticExecutor{err: fmt.Errorf("internal secret: %w", test.err)}
				var logs bytes.Buffer
				client := startLiveServerContext(t, executor, t.Context(), WithLogger(slog.New(slog.NewJSONHandler(&logs, nil))))
				client.write(strings.Replace(initializeRequest, "2025-11-25", version, 1))
				client.read()
				client.write(initializedNotice)
				client.write(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`)
				response := client.read()
				client.close()

				var result struct {
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
					StructuredContent json.RawMessage `json:"structuredContent"`
					IsError           bool            `json:"isError"`
				}
				decodeResult(t, response, &result)
				if !result.IsError || len(result.Content) != 1 {
					t.Fatalf("tool error result = %#v", result)
				}
				if test.want == "Operator tool is unavailable" {
					var entry struct {
						Tool          string `json:"tool"`
						CorrelationID string `json:"correlation_id"`
						ErrorClass    string `json:"error_class"`
						RequestID     string `json:"request_id"`
						Error         string `json:"error"`
					}
					if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
						t.Fatalf("fault log=%s: %v", logs.Bytes(), err)
					}
					cause := test.err
					var unavailable *operatortool.ReadUnavailableError
					if errors.As(cause, &unavailable) {
						cause = unavailable.Err
					}
					if entry.Tool != "fleet_health" || entry.CorrelationID == "" || entry.ErrorClass != "*errors.errorString" || entry.RequestID != "2" || !strings.Contains(entry.Error, cause.Error()) {
						t.Fatalf("fault log=%s", logs.Bytes())
					}
					if want := test.want + " (reason_code service_unavailable, correlation_id " + entry.CorrelationID + ")"; result.Content[0].Text != want {
						t.Fatalf("tool error text = %q, want %q", result.Content[0].Text, want)
					}
				} else if result.Content[0].Text != test.want {
					t.Fatalf("tool error result = %#v", result)
				} else if logs.Len() != 0 {
					t.Fatalf("expected tool error logged as a fault: %s", logs.Bytes())
				}
				var conflict *operatortool.ConflictError
				var request *operatortool.RequestError
				var allowance *operatortool.AllowanceError
				if !errors.Is(test.err, operatortool.ErrResultTooLarge) && !errors.Is(test.err, operatortool.ErrProviderUnavailable) && !errors.As(test.err, &conflict) && !errors.As(test.err, &request) && !errors.As(test.err, &allowance) || version == "2024-11-05" {
					if len(result.StructuredContent) != 0 {
						t.Fatalf("unexpected structured error=%s", result.StructuredContent)
					}
				} else if string(result.StructuredContent) != test.want {
					t.Fatalf("structured error=%s", result.StructuredContent)
				}
			})
		}
	}
}

func TestToolCallReturnsArgumentValidationError(t *testing.T) {
	t.Parallel()

	client := startLiveServer(t, operatortool.NewExecutor(operatortool.Dependencies{}))
	client.write(initializeRequest)
	client.read()
	client.write(initializedNotice)
	client.write(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"board_state","arguments":{"limit":"many"}}}`)
	response := client.read()
	client.close()

	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	decodeResult(t, response, &result)
	if !result.IsError || len(result.Content) != 1 || result.Content[0].Text != `{"code":"invalid_request","message":"limit: must have type int"}` {
		t.Fatalf("tool argument result = %#v", result)
	}
}

func TestDuplicateRequestIDCancelsOriginal(t *testing.T) {
	t.Parallel()

	executor := newBlockingExecutor()
	client := startLiveServer(t, executor)
	client.write(initializeRequest)
	client.read()
	client.write(initializedNotice)
	call := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"board_state","arguments":{}}}`
	client.write(call)
	executor.waitStarted(t)
	client.write(call)
	response := client.read()
	if response.Error == nil || response.Error.Code != codeInvalidRequest || response.Error.Message != "Duplicate request ID" {
		t.Fatalf("duplicate response = %#v", response)
	}
	executor.waitCancelled(t)
	client.close()
	if executor.calls.Load() != 1 {
		t.Fatalf("executor calls = %d, want 1", executor.calls.Load())
	}
	client.requireNoFrames()
}

func TestCancellationSuppressesResponse(t *testing.T) {
	t.Parallel()

	for _, version := range []string{LegacyProtocolVersion, ProtocolVersion} {
		t.Run(version, func(t *testing.T) {
			executor := newBlockingExecutor()
			client := startLiveServer(t, executor)
			if version == LegacyProtocolVersion {
				client.write(initializeRequest)
				client.read()
				client.write(initializedNotice)
			}
			meta := ""
			if version == ProtocolVersion {
				meta = `,"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`
			}
			client.write(`{"jsonrpc":"2.0","id":"slow","method":"tools/call","params":{"name":"recent_activity","arguments":{}` + meta + `}}`)
			executor.waitStarted(t)
			client.write(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"slow","reason":"test"}}`)
			executor.waitCancelled(t)
			client.close()
			client.requireNoFrames()
		})
	}
}

func TestConcurrentCallsAreRaceSafe(t *testing.T) {
	t.Parallel()

	const callCount = 12
	executor := newConcurrentExecutor(callCount)
	client := startLiveServer(t, executor)
	client.write(initializeRequest)
	client.read()
	client.write(initializedNotice)
	for id := 1; id <= callCount; id++ {
		client.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`, id))
	}
	executor.waitAllStarted(t)
	if executor.maximum.Load() < 2 {
		t.Fatalf("maximum concurrency = %d, want at least 2", executor.maximum.Load())
	}
	close(executor.release)
	ids := make([]int, 0, callCount)
	for range callCount {
		response := client.read()
		var id int
		if err := json.Unmarshal(response.ID, &id); err != nil {
			t.Fatalf("decode response ID: %v", err)
		}
		ids = append(ids, id)
	}
	client.close()
	sort.Ints(ids)
	want := make([]int, callCount)
	for index := range want {
		want[index] = index + 1
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("response IDs = %v, want %v", ids, want)
	}
}

func TestEOFAndGracefulShutdown(t *testing.T) {
	t.Parallel()

	t.Run("empty EOF", func(t *testing.T) {
		t.Parallel()
		var output strings.Builder
		if err := NewServer(nil, "test-version").Serve(t.Context(), strings.NewReader(""), &output); err != nil {
			t.Fatalf("Serve() error = %v", err)
		}
		if output.Len() != 0 {
			t.Fatalf("output = %q, want empty", output.String())
		}
	})

	t.Run("EOF cancels active call", func(t *testing.T) {
		t.Parallel()
		executor := newBlockingExecutor()
		client := startLiveServer(t, executor)
		client.write(initializeRequest)
		client.read()
		client.write(initializedNotice)
		client.write(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"telemetry_usage","arguments":{}}}`)
		executor.waitStarted(t)
		client.closeInput()
		executor.waitCancelled(t)
		client.wait()
		client.requireNoFrames()
	})
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func exchange(t *testing.T, executor Executor, messages ...string) []rpcResponse {
	t.Helper()
	var output strings.Builder
	input := strings.Join(messages, "\n")
	if len(messages) > 0 {
		input += "\n"
	}
	if err := NewServer(executor, "test-version").Serve(t.Context(), strings.NewReader(input), &output); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if output.Len() == 0 {
		return nil
	}
	responses := make([]rpcResponse, 0, len(lines))
	for _, line := range lines {
		var response rpcResponse
		if err := json.Unmarshal([]byte(line), &response); err != nil {
			t.Fatalf("decode response %q: %v", line, err)
		}
		responses = append(responses, response)
	}
	return responses
}

func decodeResult(t *testing.T, response rpcResponse, target any) {
	t.Helper()
	if response.Error != nil {
		t.Fatalf("response error = %#v", response.Error)
	}
	if err := json.Unmarshal(response.Result, target); err != nil {
		t.Fatalf("decode result: %v; result = %s", err, response.Result)
	}
}

func jsonEqual(left json.RawMessage, right json.RawMessage) bool {
	var leftValue any
	var rightValue any
	return json.Unmarshal(left, &leftValue) == nil && json.Unmarshal(right, &rightValue) == nil && reflect.DeepEqual(leftValue, rightValue)
}

type countingExecutor struct {
	calls atomic.Int64
}

func (e *countingExecutor) Execute(context.Context, operatortool.Call) (operatortool.Result, error) {
	e.calls.Add(1)
	return operatortool.Result{Content: json.RawMessage(`{}`)}, nil
}

type staticExecutor struct {
	result operatortool.Result
	err    error
}

func (e *staticExecutor) Execute(context.Context, operatortool.Call) (operatortool.Result, error) {
	return e.result, e.err
}

type blockingExecutor struct {
	started    chan struct{}
	cancelled  chan struct{}
	calls      atomic.Int64
	startOnce  sync.Once
	cancelOnce sync.Once
}

func newBlockingExecutor() *blockingExecutor {
	return &blockingExecutor{started: make(chan struct{}), cancelled: make(chan struct{})}
}

func (e *blockingExecutor) Execute(ctx context.Context, _ operatortool.Call) (operatortool.Result, error) {
	e.calls.Add(1)
	e.startOnce.Do(func() { close(e.started) })
	<-ctx.Done()
	e.cancelOnce.Do(func() { close(e.cancelled) })
	return operatortool.Result{}, ctx.Err()
}

func (e *blockingExecutor) waitStarted(t *testing.T) {
	t.Helper()
	waitChannel(t, e.started, "executor start")
}

func (e *blockingExecutor) waitCancelled(t *testing.T) {
	t.Helper()
	waitChannel(t, e.cancelled, "executor cancellation")
}

type concurrentExecutor struct {
	started chan struct{}
	release chan struct{}
	current atomic.Int64
	maximum atomic.Int64
}

func newConcurrentExecutor(calls int) *concurrentExecutor {
	return &concurrentExecutor{started: make(chan struct{}, calls), release: make(chan struct{})}
}

func (e *concurrentExecutor) Execute(ctx context.Context, _ operatortool.Call) (operatortool.Result, error) {
	current := e.current.Add(1)
	defer e.current.Add(-1)
	for {
		maximum := e.maximum.Load()
		if current <= maximum || e.maximum.CompareAndSwap(maximum, current) {
			break
		}
	}
	e.started <- struct{}{}
	select {
	case <-e.release:
		return operatortool.Result{Content: json.RawMessage(`{"generated_at":"2026-08-08T02:30:00Z"}`)}, nil
	case <-ctx.Done():
		return operatortool.Result{}, ctx.Err()
	}
}

func (e *concurrentExecutor) waitAllStarted(t *testing.T) {
	t.Helper()
	for range cap(e.started) {
		waitChannel(t, e.started, "concurrent executor start")
	}
}

type liveClient struct {
	t      *testing.T
	input  *io.PipeWriter
	frames chan []byte
	done   chan error
}

func startLiveServer(t *testing.T, executor Executor) *liveClient {
	t.Helper()
	return startLiveServerContext(t, executor, t.Context())
}

func startLiveServerContext(t *testing.T, executor Executor, ctx context.Context, options ...ServerOption) *liveClient {
	t.Helper()
	reader, writer := io.Pipe()
	frames := make(chan []byte, 64)
	done := make(chan error, 1)
	go func() {
		done <- NewServer(executor, "test-version", options...).Serve(ctx, reader, frameWriter{frames: frames})
	}()
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})
	return &liveClient{t: t, input: writer, frames: frames, done: done}
}

func (c *liveClient) write(message string) {
	c.t.Helper()
	if _, err := io.WriteString(c.input, message+"\n"); err != nil {
		c.t.Fatalf("write request: %v", err)
	}
}

func (c *liveClient) read() rpcResponse {
	c.t.Helper()
	select {
	case frame := <-c.frames:
		var response rpcResponse
		if err := json.Unmarshal(bytesTrimSpace(frame), &response); err != nil {
			c.t.Fatalf("decode response %q: %v", frame, err)
		}
		return response
	case <-time.After(5 * time.Second):
		c.t.Fatal("timed out waiting for MCP response")
		return rpcResponse{}
	}
}

func (c *liveClient) closeInput() {
	c.t.Helper()
	if err := c.input.Close(); err != nil {
		c.t.Fatalf("close input: %v", err)
	}
}

func (c *liveClient) wait() {
	c.t.Helper()
	select {
	case err := <-c.done:
		if err != nil {
			c.t.Fatalf("Serve() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		c.t.Fatal("timed out waiting for MCP shutdown")
	}
}

func (c *liveClient) close() {
	c.t.Helper()
	c.closeInput()
	c.wait()
}

func (c *liveClient) requireNoFrames() {
	c.t.Helper()
	select {
	case frame := <-c.frames:
		c.t.Fatalf("unexpected MCP frame: %s", frame)
	default:
	}
}

type frameWriter struct {
	frames chan<- []byte
}

func (w frameWriter) Write(frame []byte) (int, error) {
	w.frames <- append([]byte(nil), frame...)
	return len(frame), nil
}

func waitChannel(t *testing.T, channel <-chan struct{}, operation string) {
	t.Helper()
	select {
	case <-channel:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", operation)
	}
}

func bytesTrimSpace(value []byte) []byte {
	return []byte(strings.TrimSpace(string(value)))
}

func nativeMoveArgumentError() error {
	_, err := operatortool.DecodeNativeMoveItem(json.RawMessage(`{"project_id":"detent","request_id":"move","identifier":"295","target_state":"Done"}`))
	return err
}

func TestErrorClass(t *testing.T) {
	sentinel := errors.New("sentinel")
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"plain", errors.New("tenant text"), "*errors.errorString"},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), "deadline_exceeded"},
		{"canceled", fmt.Errorf("query: %w", context.Canceled), "canceled"},
		{"postgres error", fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23505", Message: "tenant text"}), "*pgconn.PgError"},
		{"multi wrap reaches the cause", fmt.Errorf("%w: %w", sentinel, &json.SyntaxError{}), "*json.SyntaxError"},
	} {
		if got := ErrorClass(tt.err); got != tt.want {
			t.Errorf("%s: ErrorClass = %q, want %q", tt.name, got, tt.want)
		}
	}
}

type organizationSelectorExecutor struct {
	tools []operatortool.Definition
}

func (e organizationSelectorExecutor) OrganizationSelectors() bool { return true }

func (e organizationSelectorExecutor) ListTools(context.Context) ([]operatortool.Definition, error) {
	return e.tools, nil
}

func (e organizationSelectorExecutor) Execute(context.Context, operatortool.Call) (operatortool.Result, error) {
	return operatortool.Result{}, operatortool.ErrUnknownTool
}

func TestCatalogOrganizationSelectorContract(t *testing.T) {
	wanted := []string{
		operatortool.OrganizationList,
		operatortool.ConnectionInfo,
		operatortool.OAuthGrantList,
		operatortool.OAuthGrantRevoke,
		operatortool.OrganizationSession,
		operatortool.WorkList,
		operatortool.WorkItem,
		operatortool.WorkComments,
		operatortool.WorkRuns,
		operatortool.ListChanges,
		operatortool.GetChange,
		operatortool.ReadAttachment,
	}
	tools := make([]operatortool.Definition, 0, len(wanted))
	for _, name := range wanted {
		def, ok := operatortool.Lookup(name)
		if !ok {
			t.Fatalf("missing tool %s in registry", name)
		}
		tools = append(tools, def)
	}
	client := startLiveServer(t, organizationSelectorExecutor{tools: tools})
	defer client.close()

	client.write(initializeRequest)
	client.read()
	client.write(initializedNotice)
	client.write(`{"jsonrpc":"2.0","id":"list","method":"tools/list","params":{}}`)

	reply := client.read()
	if reply.Error != nil {
		t.Fatalf("tools/list error = %+v", reply.Error)
	}
	var listed struct {
		Tools []operatortool.Definition `json:"tools"`
	}
	if err := json.Unmarshal(reply.Result, &listed); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listed.Tools) != len(wanted) {
		t.Fatalf("tools/list count = %d, want %d", len(listed.Tools), len(wanted))
	}
	accountScoped := map[string]bool{
		operatortool.OrganizationList: true,
		operatortool.ConnectionInfo:   true,
		operatortool.OAuthGrantList:   true,
		operatortool.OAuthGrantRevoke: true,
	}
	for _, tool := range listed.Tools {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("decode schema for %s: %v", tool.Name, err)
		}
		_, hasProp := schema.Properties["organization_id"]
		hasReq := slices.Contains(schema.Required, "organization_id")
		if accountScoped[tool.Name] {
			if hasProp || hasReq {
				t.Errorf("%s unexpectedly advertised organization_id (prop=%v req=%v)", tool.Name, hasProp, hasReq)
			}
			continue
		}
		if !hasProp || !hasReq {
			t.Errorf("%s missing organization_id selector (prop=%v req=%v)", tool.Name, hasProp, hasReq)
		}
		if tool.Name == operatortool.OrganizationSession && !strings.Contains(tool.Description, "requires organization_id") {
			t.Errorf("organization_session description = %q, want stateless per-call organization_id guidance", tool.Description)
		}
	}
}
