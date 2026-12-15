package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/runner"
)

func TestRunTurnWithToolsAttachEvidenceErrorPropagation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		result      runner.AgentToolResult
		err         error
		wantIsError bool
		wantCode    string
		wantMessage string
		wantBody    string
	}{
		{
			name:        "valid attachment metadata succeeds",
			result:      runner.AgentToolResult{Success: true, Content: `{"id":"att_0123456789abcdef0123456789abcdef","name":"page.png","content_type":"image/png"}`},
			wantIsError: false,
			wantBody:    `"id":"att_0123456789abcdef0123456789abcdef"`,
		},
		{
			name:        "empty content with error surfaces underlying error",
			result:      runner.AgentToolResult{},
			err:         errors.New("evidence path must be relative to the attempt workspace"),
			wantIsError: true,
			wantCode:    "worker_tool_refused",
			wantMessage: "evidence path must be relative to the attempt workspace",
		},
		{
			name:        "whitespace content with error surfaces underlying error",
			result:      runner.AgentToolResult{Content: "   \n\t  "},
			err:         errors.New("Hub request failed with status 422 (invalid_request): Invalid attempt evidence"),
			wantIsError: true,
			wantCode:    "worker_tool_refused",
			wantMessage: "Hub request failed with status 422 (invalid_request): Invalid attempt evidence",
		},
		{
			name:        "populated content with error preserves content message",
			result:      runner.AgentToolResult{Content: "Native execution authority is unavailable"},
			err:         runner.ErrExecutionAuthorityUnavailable,
			wantIsError: true,
			wantCode:    "worker_tool_refused",
			wantMessage: "Native execution authority is unavailable",
		},
		{
			name:        "empty content without error falls back to generic refusal",
			result:      runner.AgentToolResult{Success: false},
			wantIsError: true,
			wantCode:    "worker_tool_refused",
			wantMessage: "Worker tool refused the request",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var replyBody string
			var callErr error
			backend, err := NewAgentBackend(Options{
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					toolDir := addDirArg(args)
					if toolDir == "" {
						callErr = errors.New("missing --add-dir tool directory")
						return nil
					}
					replyBody, callErr = invokeMCPTool(ctx, toolDir, "attach_evidence", `{"path":"tmp/page.png","caption":"Rendered screen"}`)
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			tools := []runner.AgentTool{{
				Name:        "attach_evidence",
				Description: "Attach evidence",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"caption":{"type":"string"}},"required":["path","caption"],"additionalProperties":false}`),
			}}
			_, _ = backend.RunTurnWithTools(t.Context(), runner.AgentTurnRequest{
				Workspace: t.TempDir(),
				TempDir:   t.TempDir(),
				Prompt:    "Attach evidence",
			}, tools, func(context.Context, runner.AgentToolCall) (runner.AgentToolResult, error) {
				return tc.result, tc.err
			}, nil)
			if callErr != nil {
				t.Fatalf("MCP tool call failed: %v", callErr)
			}
			var envelope struct {
				Result struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(replyBody), &envelope); err != nil {
				t.Fatalf("decode MCP reply %s: %v", replyBody, err)
			}
			if envelope.Result.IsError != tc.wantIsError || len(envelope.Result.Content) != 1 {
				t.Fatalf("MCP reply = %s, want isError=%v with 1 content block", replyBody, tc.wantIsError)
			}
			text := envelope.Result.Content[0].Text
			if !tc.wantIsError {
				if !strings.Contains(text, tc.wantBody) {
					t.Fatalf("MCP tool result = %s, want substring %q", text, tc.wantBody)
				}
				return
			}
			var refusal struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(text), &refusal); err != nil {
				t.Fatalf("decode refusal %q: %v", text, err)
			}
			if refusal.Code != tc.wantCode || refusal.Message != tc.wantMessage {
				t.Fatalf("refusal = %+v, want code=%q message=%q", refusal, tc.wantCode, tc.wantMessage)
			}
		})
	}
}

func addDirArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--add-dir" {
			return args[i+1]
		}
	}
	return ""
}

func invokeMCPTool(ctx context.Context, toolDir, name, arguments string) (string, error) {
	data, err := os.ReadFile(filepath.Join(toolDir, ".agents", "mcp_config.json"))
	if err != nil {
		return "", err
	}
	var config struct {
		Servers map[string]struct {
			URL     string            `json:"serverUrl"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return "", err
	}
	server, ok := config.Servers["detent"]
	if !ok || server.URL == "" {
		return "", errors.New("missing detent MCP server config")
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	session := ""
	post := func(body string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		for key, value := range server.Headers {
			req.Header.Set(key, value)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", err
		}
		if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
			session = id
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
			return "", errors.New(string(raw))
		}
		return string(raw), nil
	}
	if _, err := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"antigravity-test","version":"1"}}}`); err != nil {
		return "", err
	}
	if _, err := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		return "", err
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": json.RawMessage(arguments),
		},
	})
	if err != nil {
		return "", err
	}
	return post(string(payload))
}
