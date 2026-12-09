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
