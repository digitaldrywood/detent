package nativechange

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/evidence"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestAntigravityAttachEvidenceBridge(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t, true)
	issue := h.createInProgress(t, "Antigravity attach_evidence")
	h.claim(t, issue.ID)
	e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	ctx, stop, err := e.Guard(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := e.Start(ctx, tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "antigravity", Model: "test"}); err != nil {
		t.Fatal(err)
	}

	workspace := t.TempDir()
	outside := t.TempDir()
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "tmp", "screen.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "root.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "verify.log"), []byte("playwright passed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.png"), pngBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	var refuseHub atomic.Bool
	baseTransport := fixtureClient(h.native.Transport()).requests.Load()
	fixtureClient(h.native.Transport()).requests.Store(executionRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost || !strings.HasSuffix(request.URL.Path, "/attempts/"+e.data.AttemptID+"/evidence") {
			return baseTransport.RoundTrip(request)
		}
		if refuseHub.Load() {
			return &http.Response{
				StatusCode: http.StatusUnprocessableEntity,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":"invalid_request","message":"Hub rejected evidence upload"}`)),
			}, nil
		}
		rawHeader, err := base64.RawURLEncoding.DecodeString(request.Header.Get("X-Detent-Evidence"))
		if err != nil {
			return nil, err
		}
		var req attachment.EvidenceRequest
		if err := json.Unmarshal(rawHeader, &req); err != nil {
			return nil, err
		}
		if req.LeaseID != e.claim.lease.ID || req.FencingToken != e.claim.lease.FencingToken || req.AttemptID != e.data.AttemptID || req.WorkItemID != e.claim.lease.WorkItemID {
			return &http.Response{
				StatusCode: http.StatusConflict,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":"stale_execution","message":"Evidence lease mismatch"}`)),
			}, nil
		}
		content, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		metadata := attachment.Metadata{
			ID:          "att_" + policy.Digest(content)[:32],
			ProjectID:   string(h.native.ProjectID()),
			Name:        request.Header.Get("X-Attachment-Name"),
			ContentType: request.Header.Get("Content-Type"),
			Size:        int64(len(content)),
			SHA256:      policy.Digest(content),
		}
		if metadata.ContentType == "image/png" {
			metadata.Width, metadata.Height = 4, 4
		}
		metadata.Reference = metadata.Markdown(string(h.native.OrganizationID()))
		encoded, err := json.Marshal(metadata)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusCreated,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(encoded))),
		}, nil
	}))
	t.Cleanup(func() { fixtureClient(h.native.Transport()).requests.Store(baseTransport) })

	remote, closePeers := nativeSSHExecution(t, t.Context(), e, workspace)
	defer closePeers()
	remote.(runner.EvidenceSourceExecution).SetEvidenceSource(evidence.WorkspaceEvidenceSource(workspace))
	tools, handler := remote.(runner.ToolExecution).AgentTools()

	callThroughAntigravity := func(t *testing.T, args string) (bool, string) {
		t.Helper()
		var reply string
		var callErr error
		backend, err := antigravity.NewAgentBackend(antigravity.Options{
			CommandFactory: func(cmdCtx context.Context, argv []string) *exec.Cmd {
				var toolDir string
				for i := 0; i+1 < len(argv); i++ {
					if argv[i] == "--add-dir" {
						toolDir = argv[i+1]
						break
					}
				}
				if toolDir == "" {
					callErr = errors.New("missing --add-dir tool directory")
					return nil
				}
				reply, callErr = callAntigravityMCP(cmdCtx, toolDir, "attach_evidence", args)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = backend.RunTurnWithTools(t.Context(), runner.AgentTurnRequest{
			Workspace: workspace,
			TempDir:   t.TempDir(),
			Prompt:    "Attach evidence",
		}, tools, handler, nil)
		if callErr != nil {
			t.Fatalf("MCP bridge call failed: %v", callErr)
		}
		var envelope struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(reply), &envelope); err != nil {
			t.Fatalf("decode MCP reply %s: %v", reply, err)
		}
		if len(envelope.Result.Content) != 1 {
			t.Fatalf("MCP reply = %s, want 1 content block", reply)
		}
		return envelope.Result.IsError, envelope.Result.Content[0].Text
	}

	for _, tc := range []struct {
		name            string
		args            string
		wantContentType string
		wantName        string
	}{
		{name: "tmp png", args: `{"path":"tmp/screen.png","caption":"Nested screenshot"}`, wantContentType: "image/png", wantName: "screen.png"},
		{name: "root png", args: `{"path":"root.png","caption":"Root screenshot"}`, wantContentType: "image/png", wantName: "root.png"},
		{name: "text log", args: `{"path":"verify.log","caption":"Verification log"}`, wantContentType: "text/plain", wantName: "verify.log"},
	} {
		t.Run("success_"+tc.name, func(t *testing.T) {
			isErr, text := callThroughAntigravity(t, tc.args)
			if isErr {
				t.Fatalf("attach_evidence(%s) unexpectedly refused: %s", tc.name, text)
			}
			var meta attachment.Metadata
			if err := json.Unmarshal([]byte(text), &meta); err != nil {
				t.Fatalf("decode metadata %q: %v", text, err)
			}
			if meta.ID == "" || meta.Name != tc.wantName || meta.ContentType != tc.wantContentType || !strings.Contains(meta.Reference, "/attachments/"+meta.ID) {
				t.Fatalf("metadata = %+v, want name=%q type=%q", meta, tc.wantName, tc.wantContentType)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		args      string
		refuseHub bool
		wantSub   string
	}{
		{name: "path traversal", args: `{"path":"../outside.png","caption":"Escape"}`, wantSub: "evidence path must be relative to the attempt workspace"},
		{name: "missing file", args: `{"path":"missing.png","caption":"Missing"}`, wantSub: "no such file"},
		{name: "hub refusal", args: `{"path":"tmp/screen.png","caption":"Hub refused"}`, refuseHub: true, wantSub: "Hub rejected evidence upload"},
	} {
		t.Run("failure_"+tc.name, func(t *testing.T) {
			refuseHub.Store(tc.refuseHub)
			defer refuseHub.Store(false)
			isErr, text := callThroughAntigravity(t, tc.args)
			if !isErr {
				t.Fatalf("attach_evidence(%s) succeeded unexpectedly: %s", tc.name, text)
			}
			var refusal struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(text), &refusal); err != nil {
				t.Fatalf("decode refusal %q: %v", text, err)
			}
			if refusal.Code != "worker_tool_refused" || refusal.Message == "Worker tool refused the request" || !strings.Contains(refusal.Message, tc.wantSub) {
				t.Fatalf("refusal = %+v, want substring %q (not generic fallback)", refusal, tc.wantSub)
			}
		})
	}

	if err := h.scheduler.ReleaseClaim(t.Context(), issue.ID, "completed"); err != nil {
		t.Fatal(err)
	}
	t.Run("failure_stale_lease", func(t *testing.T) {
		isErr, text := callThroughAntigravity(t, `{"path":"tmp/screen.png","caption":"Stale lease"}`)
		if !isErr {
			t.Fatalf("attach_evidence with stale lease succeeded unexpectedly: %s", text)
		}
		var refusal struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(text), &refusal); err != nil {
			t.Fatalf("decode refusal %q: %v", text, err)
		}
		if refusal.Code != "worker_tool_refused" || refusal.Message == "Worker tool refused the request" {
			t.Fatalf("stale lease refusal = %+v, want underlying authority error", refusal)
		}
	})
}

func callAntigravityMCP(ctx context.Context, toolDir, name, arguments string) (string, error) {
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
	server := config.Servers["detent"]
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
