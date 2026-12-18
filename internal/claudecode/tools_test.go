package claudecode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
)

type toolConnectionCase struct {
	name               string
	readOnly, textOnly bool
	tier               string
}

func TestAgentBackendToolConnection(t *testing.T) {
	for _, test := range []toolConnectionCase{{"native", false, false, isolation.NativeTrusted}, {"read-only", true, false, isolation.NativeTrusted}, {"text-only", true, true, isolation.NativeTrusted}} {
		t.Run(test.name, func(t *testing.T) { testAgentBackendToolConnection(t, test) })
	}
}

func testAgentBackendToolConnection(t *testing.T, test toolConnectionCase) {
	t.Helper()

	var configPath, endpoint string
	backend := newTestBackend(t, Options{AllowedTools: []string{"Read"}, IsolationPolicy: func() (isolation.Policy, error) { return isolation.Policy{Tier: test.tier}, nil }, CommandFactoryWithArgs: func(_ context.Context, args []string) *exec.Cmd {
		configs := 0
		var settings struct {
			Sandbox struct {
				Enabled bool `json:"enabled"`
				Network struct {
					AllowedDomains    []string `json:"allowedDomains"`
					AllowLocalBinding bool     `json:"allowLocalBinding"`
					StrictAllowlist   bool     `json:"strictAllowlist"`
				} `json:"network"`
			} `json:"sandbox"`
		}
		for i, arg := range args {
			if arg == "--mcp-config" && i+1 < len(args) {
				configs++
				configPath = args[i+1]
			}
			if arg == "--settings" && i+1 < len(args) {
				if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
					t.Fatal(err)
				}
			}
		}
		if configs != 1 || !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "mcp__detent__attach_evidence") {
			t.Fatal("worker MCP configuration was omitted or overridden")
		}
		if slices.Contains(args, "--safe-mode") {
			t.Fatalf("--safe-mode disables worker MCP servers: %v", args)
		}
		if !test.readOnly && !slices.Contains(args, "Read") {
			t.Fatal("worker MCP configuration replaced allowed built-in tools")
		}
		raw, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Servers map[string]struct {
				URL string `json:"url"`
			} `json:"mcpServers"`
		}
		if json.Unmarshal(raw, &config) != nil || len(config.Servers) != 1 {
			t.Fatal("invalid worker connection configuration")
		}
		endpoint = config.Servers["detent"].URL
		if test.tier == isolation.Sandbox {
			address, err := url.Parse(endpoint)
			if err != nil {
				t.Fatal(err)
			}
			network := settings.Sandbox.Network
			if !settings.Sandbox.Enabled || !network.StrictAllowlist || network.AllowLocalBinding || !slices.Contains(network.AllowedDomains, address.Host) {
				t.Fatal("sandbox cannot reach its worker MCP endpoint without local binding")
			}
			if len(network.AllowedDomains) != len(isolation.Domains())+1 || slices.Contains(network.AllowedDomains, "127.0.0.1") || slices.Contains(network.AllowedDomains, "localhost") || slices.Contains(network.AllowedDomains, "::1") {
				t.Fatal("worker MCP connection broadened sandbox network access")
			}
		}
		info, err := os.Stat(configPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("connection configuration permissions: %v", err)
		}
		client := &http.Client{Timeout: time.Second}
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatal("worker connection accepted an unauthenticated request")
		}
		return nil
	}})
	tools := []runner.AgentTool{{Name: "attach_evidence", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	_, err := backend.RunTurnWithTools(t.Context(), runner.AgentTurnRequest{Workspace: t.TempDir(), TempDir: t.TempDir(), ReadOnly: test.readOnly, TextOnly: test.textOnly, AllowLocalBinding: test.readOnly}, tools, func(context.Context, runner.AgentToolCall) (runner.AgentToolResult, error) {
		t.Error("unexpected dispatch")
		return runner.AgentToolResult{}, nil
	}, nil)
	if !errors.Is(err, ErrNilCommand) {
		t.Fatalf("startup failure: %v", err)
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("worker connection configuration survived turn cleanup")
	}
	client := &http.Client{Timeout: time.Second}
	if response, err := client.Get(endpoint); err == nil {
		if err := response.Body.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("worker connection survived turn cleanup")
	}
}

func TestAgentBackendToolImageContent(t *testing.T) {
	t.Parallel()
	pngBase64 := base64.StdEncoding.EncodeToString([]byte("png-image-bytes"))
	jpgBase64 := base64.StdEncoding.EncodeToString([]byte("jpg-image-bytes"))
	for _, test := range []struct {
		name     string
		imageURL string
		wantMIME string
		wantData string
		wantErr  bool
	}{
		{name: "png image content block", imageURL: "data:image/png;base64," + pngBase64, wantMIME: "image/png", wantData: pngBase64},
		{name: "jpeg image content block", imageURL: "data:image/jpeg;base64," + jpgBase64, wantMIME: "image/jpeg", wantData: jpgBase64},
		{name: "unsupported svg rejected", imageURL: "data:image/svg+xml;base64,AAAA", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := newTestBackend(t, Options{CommandFactoryWithArgs: func(_ context.Context, args []string) *exec.Cmd {
				idx := slices.Index(args, "--mcp-config")
				if idx < 0 || idx+1 >= len(args) {
					t.Fatalf("missing --mcp-config in %v", args)
				}
				raw, err := os.ReadFile(args[idx+1])
				if err != nil {
					t.Fatal(err)
				}
				var cfg struct {
					Servers map[string]struct {
						URL     string            `json:"url"`
						Headers map[string]string `json:"headers"`
					} `json:"mcpServers"`
				}
				if err := json.Unmarshal(raw, &cfg); err != nil {
					t.Fatal(err)
				}
				srv := cfg.Servers["detent"]
				client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
				defer client.CloseIdleConnections()
				post := func(sessionID, payload string) (*http.Response, []byte) {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(payload))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json")
					for k, v := range srv.Headers {
						req.Header.Set(k, v)
					}
					if sessionID != "" {
						req.Header.Set("MCP-Session-Id", sessionID)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					return resp, body
				}
				initResp, initBody := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
				if initResp.StatusCode != http.StatusOK {
					t.Fatalf("initialize status=%d body=%s", initResp.StatusCode, initBody)
				}
				sessionID := initResp.Header.Get("MCP-Session-Id")
				post(sessionID, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				_, callBody := post(sessionID, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_attachment","arguments":{"project_id":"prj_example","attachment_id":"att_example"}}}`)
				var envelope struct {
					Result struct {
						IsError bool `json:"isError"`
						Content []struct {
							Type     string `json:"type"`
							Text     string `json:"text"`
							Data     string `json:"data"`
							MIMEType string `json:"mimeType"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal(callBody, &envelope); err != nil {
					t.Fatalf("decode tools/call reply: %v (%s)", err, callBody)
				}
				if test.wantErr {
					if !envelope.Result.IsError {
						t.Fatalf("expected MCP tool error for invalid image, got %s", callBody)
					}
					return nil
				}
				if envelope.Result.IsError || len(envelope.Result.Content) != 2 {
					t.Fatalf("unexpected tools/call result: %s", callBody)
				}
				imageBlock := envelope.Result.Content[1]
				if imageBlock.Type != "image" || imageBlock.MIMEType != test.wantMIME || imageBlock.Data != test.wantData {
					t.Fatalf("image block = %+v, want mime=%s data=%s", imageBlock, test.wantMIME, test.wantData)
				}
				return nil
			}})
			tools := []runner.AgentTool{{Name: "read_attachment", InputSchema: json.RawMessage(`{"type":"object"}`)}}
			_, err := backend.RunTurnWithTools(t.Context(), runner.AgentTurnRequest{Workspace: t.TempDir(), TempDir: t.TempDir()}, tools, func(context.Context, runner.AgentToolCall) (runner.AgentToolResult, error) {
				return runner.AgentToolResult{Success: true, Content: `{"read_receipt":{"receipt_id":"attachment:att_example:sha"}}`, ImageURL: test.imageURL}, nil
			}, nil)
			if !errors.Is(err, ErrNilCommand) {
				t.Fatalf("startup failure: %v", err)
			}
		})
	}
}

func TestAgentBackendTurnImageAttachments(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		attachments []runner.AgentAttachment
		wantStream  bool
		wantImages  int
	}{
		{name: "no image attachments uses plain stdin"},
		{name: "single png enables stream-json multimodal input", attachments: []runner.AgentAttachment{{Name: "screen.png", MIME: "image/png", Content: []byte("png")}}, wantStream: true, wantImages: 1},
		{name: "multiple images include all base64 blocks", attachments: []runner.AgentAttachment{{Name: "a.png", MIME: "image/png", Content: []byte("png")}, {Name: "b.jpg", MIME: "image/jpeg", Content: []byte("jpg")}}, wantStream: true, wantImages: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var gotArgs []string
			var gotStdin bytes.Buffer
			backend := newTestBackend(t, Options{CommandFactoryWithArgs: func(_ context.Context, args []string) *exec.Cmd {
				gotArgs = slices.Clone(args)
				return nil
			}})
			_, err := backend.RunTurn(t.Context(), runner.AgentTurnRequest{Workspace: t.TempDir(), TempDir: t.TempDir(), Prompt: "inspect ui", Attachments: test.attachments}, nil)
			if !errors.Is(err, ErrNilCommand) {
				t.Fatalf("err = %v, want %v", err, ErrNilCommand)
			}
			idx := slices.Index(gotArgs, "--input-format")
			hasStream := idx >= 0 && idx+1 < len(gotArgs) && gotArgs[idx+1] == "stream-json"
			if hasStream != test.wantStream {
				t.Fatalf("--input-format stream-json present=%v, want %v (args=%v)", hasStream, test.wantStream, gotArgs)
			}
			payload := userMessagePayload("inspect ui", test.attachments)
			if err := json.NewEncoder(&gotStdin).Encode(payload); err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Type    string `json:"type"`
				Message struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if err := json.Unmarshal(gotStdin.Bytes(), &decoded); err != nil {
				t.Fatal(err)
			}
			if test.wantImages == 0 {
				var text string
				if err := json.Unmarshal(decoded.Message.Content, &text); err != nil || text != "inspect ui" {
					t.Fatalf("plain content = %s, err=%v", decoded.Message.Content, err)
				}
				return
			}
			var blocks []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			}
			if err := json.Unmarshal(decoded.Message.Content, &blocks); err != nil {
				t.Fatal(err)
			}
			if len(blocks) != 1+test.wantImages || blocks[0].Type != "text" || blocks[0].Text != "inspect ui" {
				t.Fatalf("multimodal blocks = %+v", blocks)
			}
			for i, img := range test.attachments {
				block := blocks[i+1]
				wantData := base64.StdEncoding.EncodeToString(img.Content)
				if block.Type != "image" || block.Source.Type != "base64" || block.Source.MediaType != img.MIME || block.Source.Data != wantData {
					t.Fatalf("block[%d] = %+v", i+1, block)
				}
			}
		})
	}
}

func TestAgentBackendReadOnlyToolIsolationFlags(t *testing.T) {
	t.Parallel()

	tools := []runner.AgentTool{{Name: "detent_read_source", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	nativePolicy := func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.NativeTrusted}, nil }
	sandboxPolicy := func() (isolation.Policy, error) { return isolation.Policy{Tier: isolation.Sandbox}, nil }

	for _, tt := range []struct {
		name               string
		policy             func() (isolation.Policy, error)
		req                runner.AgentTurnRequest
		withTools          bool
		wantSafeMode       bool
		wantSettingSources int
	}{
		{
			name:               "read-only turn with tools and native-trusted isolation policy omits safe-mode without duplicating setting-sources",
			policy:             nativePolicy,
			req:                runner.AgentTurnRequest{ReadOnly: true},
			withTools:          true,
			wantSafeMode:       false,
			wantSettingSources: 1,
		},
		{
			name:               "read-only turn with tools and sandbox isolation policy omits safe-mode without duplicating setting-sources",
			policy:             sandboxPolicy,
			req:                runner.AgentTurnRequest{ReadOnly: true},
			withTools:          true,
			wantSafeMode:       false,
			wantSettingSources: 1,
		},
		{
			name:               "read-only turn with tools without isolation policy replaces safe-mode with empty setting-sources",
			req:                runner.AgentTurnRequest{ReadOnly: true},
			withTools:          true,
			wantSafeMode:       false,
			wantSettingSources: 1,
		},
		{
			name:               "text-only turn with tools without isolation policy replaces safe-mode with empty setting-sources",
			req:                runner.AgentTurnRequest{ReadOnly: true, TextOnly: true},
			withTools:          true,
			wantSafeMode:       false,
			wantSettingSources: 1,
		},
		{
			name:               "plain read-only turn without tools keeps safe-mode and isolation policy setting-sources",
			policy:             nativePolicy,
			req:                runner.AgentTurnRequest{ReadOnly: true},
			withTools:          false,
			wantSafeMode:       true,
			wantSettingSources: 1,
		},
		{
			name:               "plain read-only turn without tools or isolation policy keeps safe-mode",
			req:                runner.AgentTurnRequest{ReadOnly: true},
			withTools:          false,
			wantSafeMode:       true,
			wantSettingSources: 0,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotArgs []string
			backend := newTestBackend(t, Options{
				IsolationPolicy: tt.policy,
				CommandFactoryWithArgs: func(_ context.Context, args []string) *exec.Cmd {
					gotArgs = slices.Clone(args)
					return nil
				},
			})

			req := tt.req
			req.Workspace = t.TempDir()
			req.TempDir = t.TempDir()

			var err error
			if tt.withTools {
				_, err = backend.RunTurnWithTools(t.Context(), req, tools, func(context.Context, runner.AgentToolCall) (runner.AgentToolResult, error) {
					return runner.AgentToolResult{}, nil
				}, nil)
			} else {
				_, err = backend.RunTurn(t.Context(), req, nil)
			}
			if !errors.Is(err, ErrNilCommand) {
				t.Fatalf("err = %v, want %v", err, ErrNilCommand)
			}

			if got := slices.Contains(gotArgs, "--safe-mode"); got != tt.wantSafeMode {
				t.Fatalf("--safe-mode present=%v, want %v (args=%v)", got, tt.wantSafeMode, gotArgs)
			}
			for _, flag := range []string{"--strict-mcp-config", "--disable-slash-commands", "--no-chrome"} {
				if !slices.Contains(gotArgs, flag) {
					t.Fatalf("missing %s in args=%v", flag, gotArgs)
				}
			}

			settingSourcesCount := 0
			for i := 0; i < len(gotArgs); i++ {
				if gotArgs[i] == "--setting-sources" {
					settingSourcesCount++
					if i+1 >= len(gotArgs) || gotArgs[i+1] != "" {
						t.Fatalf("--setting-sources must be empty, args=%v", gotArgs)
					}
				}
			}
			if settingSourcesCount != tt.wantSettingSources {
				t.Fatalf("--setting-sources count=%d, want %d (args=%v)", settingSourcesCount, tt.wantSettingSources, gotArgs)
			}

			if tt.withTools {
				mcpIdx := slices.Index(gotArgs, "--mcp-config")
				if mcpIdx < 0 || mcpIdx+1 >= len(gotArgs) || gotArgs[mcpIdx+1] == "" {
					t.Fatalf("missing --mcp-config path in args=%v", gotArgs)
				}
				allowedIdx := slices.Index(gotArgs, "--allowedTools")
				if allowedIdx < 0 || !slices.Contains(gotArgs[allowedIdx+1:], "mcp__detent__detent_read_source") {
					t.Fatalf("missing mcp__detent__detent_read_source in --allowedTools, args=%v", gotArgs)
				}
			}
		})
	}
}

func TestAgentBackendToolReadOnlyAnnotations(t *testing.T) {
	t.Parallel()

	tools := []runner.AgentTool{
		{Name: "detent_read_source", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "detent_run_validation", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}

	for _, tt := range []struct {
		name             string
		req              runner.AgentTurnRequest
		wantReadOnlyHint bool
	}{
		{
			name:             "read-only turn advertises readOnlyHint",
			req:              runner.AgentTurnRequest{ReadOnly: true},
			wantReadOnlyHint: true,
		},
		{
			name:             "text-only turn advertises readOnlyHint",
			req:              runner.AgentTurnRequest{TextOnly: true},
			wantReadOnlyHint: true,
		},
		{
			name:             "writable turn keeps readOnlyHint false",
			req:              runner.AgentTurnRequest{},
			wantReadOnlyHint: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend := newTestBackend(t, Options{CommandFactoryWithArgs: func(_ context.Context, args []string) *exec.Cmd {
				idx := slices.Index(args, "--mcp-config")
				if idx < 0 || idx+1 >= len(args) {
					t.Fatalf("missing --mcp-config in %v", args)
				}
				raw, err := os.ReadFile(args[idx+1])
				if err != nil {
					t.Fatal(err)
				}
				var cfg struct {
					Servers map[string]struct {
						URL     string            `json:"url"`
						Headers map[string]string `json:"headers"`
					} `json:"mcpServers"`
				}
				if err := json.Unmarshal(raw, &cfg); err != nil {
					t.Fatal(err)
				}
				srv := cfg.Servers["detent"]
				client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
				defer client.CloseIdleConnections()
				post := func(sessionID, payload string) (*http.Response, []byte) {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, strings.NewReader(payload))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json")
					for k, v := range srv.Headers {
						req.Header.Set(k, v)
					}
					if sessionID != "" {
						req.Header.Set("MCP-Session-Id", sessionID)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						t.Fatal(err)
					}
					return resp, body
				}
				initResp, initBody := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
				if initResp.StatusCode != http.StatusOK {
					t.Fatalf("initialize status=%d body=%s", initResp.StatusCode, initBody)
				}
				sessionID := initResp.Header.Get("MCP-Session-Id")
				post(sessionID, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				listResp, listBody := post(sessionID, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
				if listResp.StatusCode != http.StatusOK {
					t.Fatalf("tools/list status=%d body=%s", listResp.StatusCode, listBody)
				}
				var envelope struct {
					Result struct {
						Tools []struct {
							Name        string `json:"name"`
							Annotations struct {
								ReadOnlyHint    bool `json:"readOnlyHint"`
								DestructiveHint bool `json:"destructiveHint"`
								OpenWorldHint   bool `json:"openWorldHint"`
							} `json:"annotations"`
						} `json:"tools"`
					} `json:"result"`
				}
				if err := json.Unmarshal(listBody, &envelope); err != nil {
					t.Fatalf("decode tools/list reply: %v (%s)", err, listBody)
				}
				if len(envelope.Result.Tools) != len(tools) {
					t.Fatalf("tools/list count=%d, want %d (%s)", len(envelope.Result.Tools), len(tools), listBody)
				}
				for _, tool := range envelope.Result.Tools {
					if tool.Annotations.ReadOnlyHint != tt.wantReadOnlyHint {
						t.Fatalf("tool %s readOnlyHint=%v, want %v (%s)", tool.Name, tool.Annotations.ReadOnlyHint, tt.wantReadOnlyHint, listBody)
					}
					if tool.Annotations.DestructiveHint || tool.Annotations.OpenWorldHint {
						t.Fatalf("tool %s unexpected destructive/openWorld annotations=%+v", tool.Name, tool.Annotations)
					}
				}
				return nil
			}})

			req := tt.req
			req.Workspace = t.TempDir()
			req.TempDir = t.TempDir()
			_, err := backend.RunTurnWithTools(t.Context(), req, tools, func(context.Context, runner.AgentToolCall) (runner.AgentToolResult, error) {
				return runner.AgentToolResult{}, nil
			}, nil)
			if !errors.Is(err, ErrNilCommand) {
				t.Fatalf("startup failure: %v", err)
			}
		})
	}
}
