package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/operatortool"
)

func TestHTTPConnectionToolScope(t *testing.T) {
	var calls atomic.Int64
	executor, err := NewConnectionExecutor([]operatortool.Definition{{Name: "attach_evidence", InputSchema: json.RawMessage(`{"type":"object"}`)}}, func(_ context.Context, call operatortool.Call) (operatortool.Result, error) {
		calls.Add(1)
		return operatortool.Result{Content: json.RawMessage(`{"reference":"durable-evidence"}`)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(executor)
	t.Cleanup(func() {
		if err := handler.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "worker", nil)
	session := initialize.Header().Get(httpSessionHeader)
	performMCPRequest(t, handler, http.MethodPost, initializedNotice, session, "worker", nil)
	list := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, session, "worker", nil)
	var catalog struct {
		Result struct {
			Tools []operatortool.Definition `json:"tools"`
		} `json:"result"`
	}
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &catalog) != nil || len(catalog.Result.Tools) != 1 || catalog.Result.Tools[0].Name != "attach_evidence" {
		t.Fatalf("connection catalog: %d %s", list.Code, list.Body.String())
	}
	for _, test := range []struct {
		name    string
		refused bool
	}{{"work_item", true}, {"unregistered", true}, {"attach_evidence", false}} {
		t.Run(test.name, func(t *testing.T) {
			before := calls.Load()
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": test.name, "arguments": map[string]any{}}})
			if err != nil {
				t.Fatal(err)
			}
			response := performMCPRequest(t, handler, http.MethodPost, string(body), session, "worker", nil)
			var result struct {
				Error  json.RawMessage `json:"error"`
				Result json.RawMessage `json:"result"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || (len(result.Error) > 0) != test.refused {
				t.Fatalf("call: %d %s", response.Code, response.Body.String())
			}
			if test.refused && calls.Load() != before || !test.refused && (calls.Load() != before+1 || !bytes.Contains(result.Result, []byte("durable-evidence"))) {
				t.Fatal("connection dispatched outside its tool scope or lost its result")
			}
		})
	}
}

func TestHTTPTransportUsesSharedProtocolCatalog(t *testing.T) {
	t.Parallel()

	handler := newTestHTTPHandler(nil)
	initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
	if initialize.Code != http.StatusOK {
		t.Fatalf("initialize status = %d, want %d; body = %s", initialize.Code, http.StatusOK, initialize.Body.String())
	}
	sessionID := initialize.Header().Get(httpSessionHeader)
	if sessionID != "test-session" {
		t.Fatalf("session ID = %q, want test-session", sessionID)
	}

	initialized := performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, "read-key", nil)
	if initialized.Code != http.StatusAccepted || initialized.Body.Len() != 0 {
		t.Fatalf("initialized response = %d %q, want 202 with empty body", initialized.Code, initialized.Body.String())
	}
	list := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":"list","method":"tools/list","params":{}}`, sessionID, "read-key", nil)
	if list.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d, want %d; body = %s", list.Code, http.StatusOK, list.Body.String())
	}
	var response rpcResponse
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode tools/list response: %v", err)
	}
	var result struct {
		Tools []operatortool.Definition `json:"tools"`
	}
	decodeResult(t, response, &result)
	want := operatortool.Catalog()
	if len(result.Tools) != len(want) {
		t.Fatalf("HTTP tools = %d, want %d", len(result.Tools), len(want))
	}
	for index, definition := range want {
		got := result.Tools[index]
		if got.Name != definition.Name || got.Description != definition.Description || !jsonEqual(got.InputSchema, definition.InputSchema) {
			t.Fatalf("HTTP tool[%d] = %#v, want %#v", index, got, definition)
		}
	}

	deleted := performMCPRequest(t, handler, http.MethodDelete, "", sessionID, "read-key", nil)
	if deleted.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want %d; body = %s", deleted.Code, http.StatusNoContent, deleted.Body.String())
	}
}

func TestHTTPTransportRequestBoundaries(t *testing.T) {
	t.Parallel()

	handler := newTestHTTPHandler(nil)
	initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
	sessionID := initialize.Header().Get(httpSessionHeader)
	tests := []struct {
		name       string
		method     string
		body       string
		sessionID  string
		principal  string
		headers    map[string]string
		wantStatus int
	}{
		{name: "GET streaming unsupported", method: http.MethodGet, sessionID: sessionID, principal: "read-key", wantStatus: http.StatusMethodNotAllowed},
		{name: "wrong content type", method: http.MethodPost, body: initializeRequest, principal: "read-key", headers: map[string]string{"Content-Type": "text/plain"}, wantStatus: http.StatusUnsupportedMediaType},
		{name: "request too large", method: http.MethodPost, body: strings.Repeat(" ", MaxHTTPRequestBytes+1), principal: "read-key", wantStatus: http.StatusRequestEntityTooLarge},
		{name: "cross origin", method: http.MethodPost, body: initializeRequest, principal: "read-key", headers: map[string]string{"Origin": "https://attacker.example"}, wantStatus: http.StatusForbidden},
		{name: "missing session", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, principal: "read-key", wantStatus: http.StatusBadRequest},
		{name: "unknown session", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: "missing", principal: "read-key", wantStatus: http.StatusNotFound},
		{name: "session bound to principal", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: sessionID, principal: "different-key", wantStatus: http.StatusNotFound},
		{name: "session bound to organization", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: sessionID, principal: "read-key", headers: map[string]string{"X-Test-Organization": "other"}, wantStatus: http.StatusNotFound},
		{name: "session bound to credential", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: sessionID, principal: "read-key", headers: map[string]string{"X-Test-Credential": "other"}, wantStatus: http.StatusNotFound},
		{name: "session bound to browser session", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: sessionID, principal: "read-key", headers: map[string]string{"X-Test-Session": "other"}, wantStatus: http.StatusNotFound},
		{name: "protocol mismatch", method: http.MethodPost, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID: sessionID, principal: "read-key", headers: map[string]string{httpProtocolHeader: "2024-11-05"}, wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := performMCPRequest(t, handler, test.method, test.body, test.sessionID, test.principal, test.headers)
			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, test.wantStatus, recorder.Body.String())
			}
		})
	}
}

func TestHTTPTransportEscapesHTMLInJSONResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		value     string
		forbidden string
		want      string
	}{
		{name: "HTML tag", value: `<script>alert("xss")</script>`, forbidden: "<", want: `\u003cscript\u003ealert(\"xss\")\u003c/script\u003e`},
		{name: "ampersand", value: "left&right", forbidden: "&", want: `left\u0026right`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			content, err := json.Marshal(map[string]string{"value": test.value})
			if err != nil {
				t.Fatalf("marshal tool result: %v", err)
			}
			handler := newTestHTTPHandler(&staticExecutor{result: operatortool.Result{Content: content}})
			t.Cleanup(func() {
				if err := handler.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown() error = %v", err)
				}
			})

			initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
			sessionID := initialize.Header().Get(httpSessionHeader)
			performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, "read-key", nil)
			response := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`, sessionID, "read-key", nil)

			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			body := response.Body.String()
			if strings.Contains(body, test.forbidden) {
				t.Errorf("response contains unescaped %q: %s", test.forbidden, body)
			}
			if !strings.Contains(body, test.want) {
				t.Errorf("response = %s, want escaped value %q", body, test.want)
			}
		})
	}
}

func TestHTTPTransportResultLimits(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		executor      Executor
		wantRPCError  bool
		wantToolError bool
	}{
		{
			name:     "valid result with text and structured copies",
			executor: &staticExecutor{result: operatortool.Result{Content: json.RawMessage(`{"value":"` + strings.Repeat(`\"`, operatortool.MaxResultBytes/2-16) + `"}`)}},
		},
		{
			name:          "tool result limit",
			executor:      &staticExecutor{result: operatortool.Result{Content: json.RawMessage(`{"value":"` + strings.Repeat("x", operatortool.MaxResultBytes) + `"}`)}},
			wantToolError: true,
		},
		{
			name:         "HTTP envelope limit",
			executor:     &staticExecutor{result: operatortool.Result{Content: json.RawMessage(`{"value":"` + strings.Repeat("<", operatortool.MaxResultBytes/2) + `"}`)}},
			wantRPCError: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			handler := newTestHTTPHandler(test.executor)
			initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
			sessionID := initialize.Header().Get(httpSessionHeader)
			performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, "read-key", nil)
			call := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`, sessionID, "read-key", nil)
			if call.Code != http.StatusOK || call.Body.Len() > MaxHTTPResponseBytes {
				t.Fatalf("call response = %d bytes=%d; body prefix = %.120s", call.Code, call.Body.Len(), call.Body.String())
			}
			var response rpcResponse
			if err := json.Unmarshal(call.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode call response: %v", err)
			}
			if test.wantRPCError {
				if response.Error == nil || response.Error.Code != codeInternalError {
					t.Fatalf("response error = %#v, want code %d", response.Error, codeInternalError)
				}
				data, ok := response.Error.Data.(map[string]any)
				if !ok || data["code"] != "result_too_large" || data["limit_bytes"] != float64(MaxHTTPResponseBytes) {
					t.Fatalf("response size error = %#v", response.Error.Data)
				}
				size, ok := data["size_bytes"].(float64)
				if !ok || size <= float64(MaxHTTPResponseBytes) {
					t.Fatalf("response size = %#v", data["size_bytes"])
				}
				return
			}
			var result toolCallResult
			decodeResult(t, response, &result)
			if test.wantToolError != result.IsError {
				t.Fatalf("tool result IsError = %t, want %t", result.IsError, test.wantToolError)
			}
			if test.wantToolError {
				var detail struct {
					Code       string `json:"code"`
					SizeBytes  int    `json:"size_bytes"`
					LimitBytes int    `json:"limit_bytes"`
				}
				if len(result.Content) != 1 || json.Unmarshal([]byte(result.Content[0].Text), &detail) != nil || detail.Code != "result_too_large" || detail.SizeBytes != operatortool.MaxResultBytes+12 || detail.LimitBytes != operatortool.MaxResultBytes {
					t.Fatalf("oversized result = %#v", result)
				}
			}
		})
	}
}

func TestHTTPTransportShutdownCancelsCallsAndRejectsSessions(t *testing.T) {
	t.Parallel()

	executor := newBlockingExecutor()
	handler := newTestHTTPHandler(executor)
	initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
	sessionID := initialize.Header().Get(httpSessionHeader)
	performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, "read-key", nil)

	callDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		callDone <- performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`, sessionID, "read-key", nil)
	}()
	executor.waitStarted(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := handler.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	executor.waitCancelled(t)
	select {
	case response := <-callDone:
		if response.Code != http.StatusNotFound && response.Code != http.StatusServiceUnavailable {
			t.Fatalf("in-flight response status = %d, want 404 or 503", response.Code)
		}
	case <-ctx.Done():
		t.Fatal("in-flight HTTP call did not return during shutdown")
	}
	newSession := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
	if newSession.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-shutdown initialize status = %d, want %d", newSession.Code, http.StatusServiceUnavailable)
	}
}

func TestHTTPTransportImageContentBlocks(t *testing.T) {
	t.Parallel()

	pngImg := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	for y := range 512 {
		for x := range 512 {
			pngImg.SetNRGBA(x, y, color.NRGBA{R: uint8((x*7 + y) % 256), G: uint8((y*13 + x) % 256), B: uint8((x ^ y) % 256), A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&pngBuf, pngImg); err != nil {
		t.Fatalf("encode large test PNG: %v", err)
	}
	largeBase64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())
	if len(largeBase64) <= MaxHTTPResponseBytes {
		t.Fatalf("large PNG base64 size = %d, want > %d", len(largeBase64), MaxHTTPResponseBytes)
	}
	jpegImg := image.NewRGBA(image.Rect(0, 0, 16, 16))
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, jpegImg, nil); err != nil {
		t.Fatalf("encode test JPEG: %v", err)
	}
	jpegBase64 := base64.StdEncoding.EncodeToString(jpegBuf.Bytes())
	receiptJSON := json.RawMessage(`{"metadata":{"id":"att_0123456789abcdef0123456789abcdef"},"read_receipt":{"receipt_id":"attachment:att_0123456789abcdef0123456789abcdef:sha"}}`)
	tests := []struct {
		name          string
		images        []operatortool.ImageContent
		wantToolError bool
		wantMIME      string
		wantData      string
		wantWidth     int
		wantHeight    int
	}{
		{
			name:       "large png image exceeds default text HTTP envelope",
			images:     []operatortool.ImageContent{{Data: largeBase64, MIMEType: "image/png"}},
			wantMIME:   "image/png",
			wantData:   largeBase64,
			wantWidth:  512,
			wantHeight: 512,
		},
		{
			name:       "jpeg image content block",
			images:     []operatortool.ImageContent{{Data: jpegBase64, MIMEType: "image/jpeg"}},
			wantMIME:   "image/jpeg",
			wantData:   jpegBase64,
			wantWidth:  16,
			wantHeight: 16,
		},
		{
			name:          "unsupported svg mime rejected",
			images:        []operatortool.ImageContent{{Data: "AAAA", MIMEType: "image/svg+xml"}},
			wantToolError: true,
		},
		{
			name:          "oversized image rejected",
			images:        []operatortool.ImageContent{{Data: strings.Repeat("A", operatortool.MaxImageResultBytes+1), MIMEType: "image/png"}},
			wantToolError: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			executor, err := NewConnectionExecutor([]operatortool.Definition{{Name: operatortool.ReadAttachment, Description: "Read attachment", InputSchema: json.RawMessage(`{"type":"object"}`)}}, func(context.Context, operatortool.Call) (operatortool.Result, error) {
				return operatortool.Result{Content: receiptJSON, Images: test.images}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			handler := newTestHTTPHandler(executor)
			initialize := performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", "read-key", nil)
			sessionID := initialize.Header().Get(httpSessionHeader)
			performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, "read-key", nil)
			call := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_attachment","arguments":{"project_id":"prj_example","attachment_id":"att_0123456789abcdef0123456789abcdef"}}}`, sessionID, "read-key", nil)
			if call.Code != http.StatusOK {
				t.Fatalf("call status = %d, want 200", call.Code)
			}
			var response rpcResponse
			if err := json.Unmarshal(call.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode call response: %v", err)
			}
			var result toolCallResult
			decodeResult(t, response, &result)
			if result.IsError != test.wantToolError {
				t.Fatalf("IsError = %v, want %v: %#v", result.IsError, test.wantToolError, result)
			}
			if test.wantToolError {
				return
			}
			if len(result.Content) != 2 {
				t.Fatalf("content blocks = %d, want 2", len(result.Content))
			}
			if result.Content[0].Type != "text" || result.Content[0].Text != string(receiptJSON) {
				t.Fatalf("text block = %#v", result.Content[0])
			}
			if result.Content[1].Type != "image" || result.Content[1].MIMEType != test.wantMIME || result.Content[1].Data != test.wantData {
				t.Fatalf("image block type=%q mime=%q data_len=%d, want mime=%q data_len=%d", result.Content[1].Type, result.Content[1].MIMEType, len(result.Content[1].Data), test.wantMIME, len(test.wantData))
			}
			rawImage, err := base64.StdEncoding.DecodeString(result.Content[1].Data)
			if err != nil {
				t.Fatalf("decode image block base64: %v", err)
			}
			var decoded image.Image
			switch test.wantMIME {
			case "image/png":
				decoded, err = png.Decode(bytes.NewReader(rawImage))
			case "image/jpeg":
				decoded, err = jpeg.Decode(bytes.NewReader(rawImage))
			}
			if err != nil {
				t.Fatalf("decode %s image block: %v", test.wantMIME, err)
			}
			if decoded.Bounds().Dx() != test.wantWidth || decoded.Bounds().Dy() != test.wantHeight {
				t.Fatalf("decoded %s bounds = %v, want %dx%d", test.wantMIME, decoded.Bounds(), test.wantWidth, test.wantHeight)
			}
			if string(result.StructuredContent) != string(receiptJSON) {
				t.Fatalf("structuredContent = %s, want %s", result.StructuredContent, receiptJSON)
			}
		})
	}
}

type blockingToolExecutor struct {
	started chan struct{}
	release chan struct{}
}

func (e *blockingToolExecutor) Catalog(context.Context) []operatortool.Definition {
	return []operatortool.Definition{{Name: "fleet_health", InputSchema: json.RawMessage(`{"type":"object"}`)}}
}

func (e *blockingToolExecutor) Execute(ctx context.Context, _ operatortool.Call) (operatortool.Result, error) {
	e.started <- struct{}{}
	select {
	case <-e.release:
		return operatortool.Result{Content: json.RawMessage(`{"ok":true}`)}, nil
	case <-ctx.Done():
		return operatortool.Result{}, ctx.Err()
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestHTTPMCPSessionCapsAndIsolation(t *testing.T) {
	t.Parallel()

	newIsolatedHandlerWithExecutor := func(t *testing.T, executor Executor, cfg HTTPConfig) (*HTTPHandler, *atomic.Int64) {
		t.Helper()
		var seq atomic.Int64
		cfg.Principal = func(req *http.Request) operatortool.Identity {
			return operatortool.Identity{
				PrincipalID:    req.Header.Get("X-Test-Principal"),
				OrganizationID: req.Header.Get("X-Test-Organization"),
				CredentialID:   req.Header.Get("X-Test-Credential"),
				SessionID:      req.Header.Get("X-Test-Session"),
			}
		}
		cfg.GenerateSessionID = func() (string, error) {
			return fmt.Sprintf("session-%d", seq.Add(1)), nil
		}
		handler := NewHTTPHandler(executor, "test-version", cfg)
		t.Cleanup(func() {
			if err := handler.Shutdown(context.Background()); err != nil {
				t.Errorf("Shutdown() error = %v", err)
			}
		})
		return handler, &seq
	}

	newIsolatedHandler := func(t *testing.T, cfg HTTPConfig) (*HTTPHandler, *atomic.Int64) {
		t.Helper()
		return newIsolatedHandlerWithExecutor(t, &staticExecutor{result: operatortool.Result{Content: json.RawMessage(`{"ok":true}`)}}, cfg)
	}

	initSession := func(t *testing.T, handler http.Handler, principal, org, cred string) *httptest.ResponseRecorder {
		t.Helper()
		return performMCPRequest(t, handler, http.MethodPost, initializeRequest, "", principal, map[string]string{
			"X-Test-Organization": org,
			"X-Test-Credential":   cred,
		})
	}

	verifySessionUsable := func(t *testing.T, handler http.Handler, sessionID, principal, org, cred string) {
		t.Helper()
		headers := map[string]string{
			"X-Test-Organization": org,
			"X-Test-Credential":   cred,
		}
		notice := performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, principal, headers)
		if notice.Code != http.StatusAccepted {
			t.Fatalf("initialized status = %d, want %d; body = %s", notice.Code, http.StatusAccepted, notice.Body.String())
		}
		list := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, sessionID, principal, headers)
		if list.Code != http.StatusOK {
			t.Fatalf("tools/list status = %d, want %d; body = %s", list.Code, http.StatusOK, list.Body.String())
		}
	}

	startInflightCall := func(t *testing.T, handler http.Handler, exec *blockingToolExecutor, wg *sync.WaitGroup, sessionID, principal, org, cred string) <-chan *httptest.ResponseRecorder {
		t.Helper()
		headers := map[string]string{
			"X-Test-Organization": org,
			"X-Test-Credential":   cred,
		}
		notice := performMCPRequest(t, handler, http.MethodPost, initializedNotice, sessionID, principal, headers)
		if notice.Code != http.StatusAccepted {
			t.Fatalf("initialized status = %d, want %d; body = %s", notice.Code, http.StatusAccepted, notice.Body.String())
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			done <- performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"fleet_health","arguments":{}}}`, sessionID, principal, headers)
		}()
		select {
		case <-exec.started:
			return done
		case resp := <-done:
			t.Fatalf("in-flight call finished before reaching Execute: status = %d; body = %s", resp.Code, resp.Body.String())
			return nil
		}
	}

	t.Run("abandoned idle sessions are evicted oldest-first while active in-flight sessions survive", func(t *testing.T) {
		t.Parallel()
		var clockMu sync.Mutex
		currentTime := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
		now := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentTime
		}
		advance := func(d time.Duration) {
			clockMu.Lock()
			currentTime = currentTime.Add(d)
			clockMu.Unlock()
		}

		exec := &blockingToolExecutor{
			started: make(chan struct{}, 8),
			release: make(chan struct{}),
		}
		handler, _ := newIsolatedHandlerWithExecutor(t, exec, HTTPConfig{
			MaxSessions:             6,
			MaxSessionsPerPrincipal: 2,
			MaxSessionsPerOrg:       3,
			SessionIdleTimeout:      30 * time.Minute,
			Now:                     now,
		})
		var wg sync.WaitGroup
		releaseOnce := sync.OnceFunc(func() { close(exec.release) })
		t.Cleanup(func() {
			releaseOnce()
			wg.Wait()
		})

		alice1 := initSession(t, handler, "alice", "org-a", "cred-a1")
		if alice1.Code != http.StatusOK {
			t.Fatalf("alice1 status = %d, want 200", alice1.Code)
		}
		alice1ID := alice1.Header().Get(httpSessionHeader)

		advance(time.Minute)
		alice2 := initSession(t, handler, "alice", "org-a", "cred-a2")
		if alice2.Code != http.StatusOK {
			t.Fatalf("alice2 status = %d, want 200", alice2.Code)
		}
		alice2ID := alice2.Header().Get(httpSessionHeader)
		verifySessionUsable(t, handler, alice2ID, "alice", "org-a", "cred-a2")

		// Put the older session (alice1) in flight so eviction must skip it and evict alice2.
		alice1Done := startInflightCall(t, handler, exec, &wg, alice1ID, "alice", "org-a", "cred-a1")

		advance(time.Minute)
		alice3 := initSession(t, handler, "alice", "org-a", "cred-a3")
		if alice3.Code != http.StatusOK {
			t.Fatalf("alice3 status = %d, want 200 (evict oldest idle); body = %s", alice3.Code, alice3.Body.String())
		}
		alice3ID := alice3.Header().Get(httpSessionHeader)
		verifySessionUsable(t, handler, alice3ID, "alice", "org-a", "cred-a3")

		evictedCheck := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`, alice2ID, "alice", map[string]string{
			"X-Test-Organization": "org-a",
			"X-Test-Credential":   "cred-a2",
		})
		if evictedCheck.Code != http.StatusNotFound {
			t.Fatalf("evicted alice2 status = %d, want %d", evictedCheck.Code, http.StatusNotFound)
		}

		// Open and abandon several more sessions while alice1 remains in flight.
		var latestAliceID string
		for i := range 4 {
			advance(time.Minute)
			resp := initSession(t, handler, "alice", "org-a", fmt.Sprintf("cred-abandoned-%d", i))
			if resp.Code != http.StatusOK {
				t.Fatalf("abandoned init %d status = %d, want 200; body = %s", i, resp.Code, resp.Body.String())
			}
			latestAliceID = resp.Header().Get(httpSessionHeader)
		}

		releaseOnce()
		alice1Resp := <-alice1Done
		if alice1Resp.Code != http.StatusOK {
			t.Fatalf("in-flight alice1 response status = %d, want 200; body = %s", alice1Resp.Code, alice1Resp.Body.String())
		}
		if !strings.Contains(alice1Resp.Body.String(), `"ok":true`) {
			t.Fatalf("in-flight alice1 response body = %s, want ok:true", alice1Resp.Body.String())
		}
		verifySessionUsable(t, handler, latestAliceID, "alice", "org-a", "cred-abandoned-3")

		// Org cap (3): alice holds 2 idle sessions (alice1 and latestAliceID), bob opens 2; bob2 evicts org-a's oldest idle session (alice1).
		advance(time.Minute)
		bob1 := initSession(t, handler, "bob", "org-a", "cred-b1")
		if bob1.Code != http.StatusOK {
			t.Fatalf("bob1 status = %d, want 200; body = %s", bob1.Code, bob1.Body.String())
		}
		advance(time.Minute)
		bob2 := initSession(t, handler, "bob", "org-a", "cred-b2")
		if bob2.Code != http.StatusOK {
			t.Fatalf("bob2 status = %d, want 200 (org oldest-idle eviction); body = %s", bob2.Code, bob2.Body.String())
		}
		verifySessionUsable(t, handler, bob2.Header().Get(httpSessionHeader), "bob", "org-a", "cred-b2")
		evictedOrgOldest := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}`, alice1ID, "alice", map[string]string{
			"X-Test-Organization": "org-a",
			"X-Test-Credential":   "cred-a1",
		})
		if evictedOrgOldest.Code != http.StatusNotFound {
			t.Fatalf("org oldest idle alice1 status = %d, want %d", evictedOrgOldest.Code, http.StatusNotFound)
		}

		// Other tenant remains completely isolated.
		carol1 := initSession(t, handler, "carol", "org-b", "cred-c1")
		if carol1.Code != http.StatusOK {
			t.Fatalf("carol1 status = %d, want 200; body = %s", carol1.Code, carol1.Body.String())
		}
		verifySessionUsable(t, handler, carol1.Header().Get(httpSessionHeader), "carol", "org-b", "cred-c1")

		// Explicit DELETE still frees a slot cleanly.
		deleted := performMCPRequest(t, handler, http.MethodDelete, "", bob1.Header().Get(httpSessionHeader), "bob", map[string]string{
			"X-Test-Organization": "org-a",
			"X-Test-Credential":   "cred-b1",
		})
		if deleted.Code != http.StatusNoContent {
			t.Fatalf("DELETE bob1 status = %d, want 204", deleted.Code)
		}

		// Idle timeout still reaps expired sessions.
		advance(31 * time.Minute)
		expiredCheck := performMCPRequest(t, handler, http.MethodPost, `{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{}}`, bob2.Header().Get(httpSessionHeader), "bob", map[string]string{
			"X-Test-Organization": "org-a",
			"X-Test-Credential":   "cred-b2",
		})
		if expiredCheck.Code != http.StatusNotFound {
			t.Fatalf("idle-expired bob2 status = %d, want %d", expiredCheck.Code, http.StatusNotFound)
		}
		bobAfterIdle := initSession(t, handler, "bob", "org-a", "cred-b3")
		if bobAfterIdle.Code != http.StatusOK {
			t.Fatalf("bob after idle expiration status = %d, want 200; body = %s", bobAfterIdle.Code, bobAfterIdle.Body.String())
		}
	})

	t.Run("in-flight sessions at cap return 429 with Retry-After and structured logs without evicting", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name            string
			maxPerPrincipal int
			maxPerOrg       int
			inflight        []struct{ principal, org, cred string }
			trigger         struct{ principal, org, cred string }
			wantScope       string
			wantPrincipalCt int
			wantOrgCt       int
		}{
			{
				name:            "principal cap saturated by in-flight requests",
				maxPerPrincipal: 2,
				maxPerOrg:       4,
				inflight: []struct{ principal, org, cred string }{
					{"alice", "org-a", "cred-a1"},
					{"alice", "org-a", "cred-a2"},
				},
				trigger:         struct{ principal, org, cred string }{"alice", "org-a", "cred-a3"},
				wantScope:       "principal",
				wantPrincipalCt: 2,
				wantOrgCt:       2,
			},
			{
				name:            "organization cap saturated by in-flight requests",
				maxPerPrincipal: 2,
				maxPerOrg:       3,
				inflight: []struct{ principal, org, cred string }{
					{"alice", "org-a", "cred-a1"},
					{"alice", "org-a", "cred-a2"},
					{"bob", "org-a", "cred-b1"},
				},
				trigger:         struct{ principal, org, cred string }{"bob", "org-a", "cred-b2"},
				wantScope:       "organization",
				wantPrincipalCt: 1,
				wantOrgCt:       3,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var logs lockedBuffer
				exec := &blockingToolExecutor{
					started: make(chan struct{}, len(tc.inflight)+1),
					release: make(chan struct{}),
				}
				handler, _ := newIsolatedHandlerWithExecutor(t, exec, HTTPConfig{
					Logger:                  slog.New(slog.NewJSONHandler(&logs, nil)),
					MaxSessions:             8,
					MaxSessionsPerPrincipal: tc.maxPerPrincipal,
					MaxSessionsPerOrg:       tc.maxPerOrg,
				})
				var wg sync.WaitGroup
				releaseOnce := sync.OnceFunc(func() { close(exec.release) })
				t.Cleanup(func() {
					releaseOnce()
					wg.Wait()
				})

				inflightChs := make([]<-chan *httptest.ResponseRecorder, 0, len(tc.inflight))
				for i, entry := range tc.inflight {
					resp := initSession(t, handler, entry.principal, entry.org, entry.cred)
					if resp.Code != http.StatusOK {
						t.Fatalf("inflight init %d status = %d, want 200", i, resp.Code)
					}
					sessionID := resp.Header().Get(httpSessionHeader)
					inflightChs = append(inflightChs, startInflightCall(t, handler, exec, &wg, sessionID, entry.principal, entry.org, entry.cred))
				}

				overCap := initSession(t, handler, tc.trigger.principal, tc.trigger.org, tc.trigger.cred)
				if overCap.Code != http.StatusTooManyRequests {
					t.Fatalf("over-cap status = %d, want %d; body = %s", overCap.Code, http.StatusTooManyRequests, overCap.Body.String())
				}
				if got := overCap.Header().Get("Retry-After"); got != defaultSessionLimitRetryAfter {
					t.Fatalf("Retry-After = %q, want %q", got, defaultSessionLimitRetryAfter)
				}

				var logEntry map[string]any
				if err := json.Unmarshal([]byte(strings.TrimSpace(logs.String())), &logEntry); err != nil {
					t.Fatalf("unmarshal structured log %q: %v", logs.String(), err)
				}
				if logEntry["scope"] != tc.wantScope {
					t.Fatalf("log scope = %v, want %q", logEntry["scope"], tc.wantScope)
				}
				if logEntry["principal_id"] != tc.trigger.principal {
					t.Fatalf("log principal_id = %v, want %q", logEntry["principal_id"], tc.trigger.principal)
				}
				if logEntry["organization_id"] != tc.trigger.org {
					t.Fatalf("log organization_id = %v, want %q", logEntry["organization_id"], tc.trigger.org)
				}
				if int(logEntry["principal_sessions"].(float64)) != tc.wantPrincipalCt {
					t.Fatalf("log principal_sessions = %v, want %d", logEntry["principal_sessions"], tc.wantPrincipalCt)
				}
				if int(logEntry["org_sessions"].(float64)) != tc.wantOrgCt {
					t.Fatalf("log org_sessions = %v, want %d", logEntry["org_sessions"], tc.wantOrgCt)
				}

				releaseOnce()
				for i, ch := range inflightChs {
					resp := <-ch
					if resp.Code != http.StatusOK {
						t.Fatalf("in-flight session %d interrupted: status = %d, want 200; body = %s", i, resp.Code, resp.Body.String())
					}
				}
			})
		}
	})

	t.Run("stateless modern requests are not blocked when stateful session pool is full", func(t *testing.T) {
		t.Parallel()
		handler, _ := newIsolatedHandler(t, HTTPConfig{
			MaxSessions:             2,
			MaxSessionsPerPrincipal: 2,
			MaxSessionsPerOrg:       2,
		})

		for i := range 2 {
			resp := initSession(t, handler, "alice", "org-a", fmt.Sprintf("cred-a%d", i))
			if resp.Code != http.StatusOK {
				t.Fatalf("stateful init %d status = %d, want 200", i, resp.Code)
			}
		}

		// Alice's abandoned idle session is evicted rather than returning 429, keeping total pool at 2.
		overCapIdle := initSession(t, handler, "alice", "org-a", "cred-a-over")
		if overCapIdle.Code != http.StatusOK {
			t.Fatalf("over-cap principal with idle sessions status = %d, want 200; body = %s", overCapIdle.Code, overCapIdle.Body.String())
		}

		// Another org cannot evict org-a's non-expired sessions when the global pool is full.
		blockedStateful := initSession(t, handler, "carol", "org-b", "cred-c1")
		if blockedStateful.Code != http.StatusServiceUnavailable {
			t.Fatalf("global pool full stateful init status = %d, want %d", blockedStateful.Code, http.StatusServiceUnavailable)
		}

		modernBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"%s":"%s","%s":{}},"name":"fleet_health","arguments":{}}}`, protocolMetaKey, ProtocolVersion, capabilitiesMetaKey)
		modern := performMCPRequest(t, handler, http.MethodPost, modernBody, "", "carol", map[string]string{
			"X-Test-Organization": "org-b",
			"X-Test-Credential":   "cred-c1",
			httpProtocolHeader:    ProtocolVersion,
			"Mcp-Method":          "tools/call",
			"Mcp-Name":            "fleet_health",
		})
		if modern.Code != http.StatusOK {
			t.Fatalf("modern request while stateful pool full status = %d, want 200; body = %s", modern.Code, modern.Body.String())
		}
	})

	t.Run("default config caps one principal before global pool exhaustion", func(t *testing.T) {
		t.Parallel()
		handler, _ := newIsolatedHandler(t, HTTPConfig{})

		for i := range defaultMaxHTTPSessionsPerPrincipal + 5 {
			resp := initSession(t, handler, "alice", "org-a", fmt.Sprintf("cred-a%d", i))
			if resp.Code != http.StatusOK {
				t.Fatalf("alice default init %d status = %d, want 200", i, resp.Code)
			}
		}
		handler.mu.Lock()
		aliceCount := len(handler.principalSessions[principalSessionKey{orgID: "org-a", principalID: "alice"}])
		totalCount := len(handler.sessions)
		handler.mu.Unlock()
		if aliceCount != defaultMaxHTTPSessionsPerPrincipal || totalCount != defaultMaxHTTPSessionsPerPrincipal {
			t.Fatalf("counts = (alice=%d, total=%d), want (%d, %d)", aliceCount, totalCount, defaultMaxHTTPSessionsPerPrincipal, defaultMaxHTTPSessionsPerPrincipal)
		}
		otherTenant := initSession(t, handler, "carol", "org-b", "cred-c1")
		if otherTenant.Code != http.StatusOK {
			t.Fatalf("other tenant status = %d, want 200; body = %s", otherTenant.Code, otherTenant.Body.String())
		}
	})

	t.Run("empty principal or organization identity cannot bypass caps", func(t *testing.T) {
		t.Parallel()
		exec := &blockingToolExecutor{
			started: make(chan struct{}, 8),
			release: make(chan struct{}),
		}
		handler, _ := newIsolatedHandlerWithExecutor(t, exec, HTTPConfig{
			MaxSessions:             8,
			MaxSessionsPerPrincipal: 2,
			MaxSessionsPerOrg:       3,
		})
		var wg sync.WaitGroup
		releaseOnce := sync.OnceFunc(func() { close(exec.release) })
		t.Cleanup(func() {
			releaseOnce()
			wg.Wait()
		})

		inflightChs := make([]<-chan *httptest.ResponseRecorder, 0, 5)
		for i := range 2 {
			resp := initSession(t, handler, "", "org-a", fmt.Sprintf("cred-empty-p%d", i))
			if resp.Code != http.StatusOK {
				t.Fatalf("empty principal init %d status = %d, want 200; body = %s", i, resp.Code, resp.Body.String())
			}
			inflightChs = append(inflightChs, startInflightCall(t, handler, exec, &wg, resp.Header().Get(httpSessionHeader), "", "org-a", fmt.Sprintf("cred-empty-p%d", i)))
		}
		if resp := initSession(t, handler, "", "org-a", "cred-empty-p-over"); resp.Code != http.StatusTooManyRequests || resp.Header().Get("Retry-After") != defaultSessionLimitRetryAfter {
			t.Fatalf("empty principal over cap status = %d retry-after = %q, want %d %q; body = %s", resp.Code, resp.Header().Get("Retry-After"), http.StatusTooManyRequests, defaultSessionLimitRetryAfter, resp.Body.String())
		}

		if resp := initSession(t, handler, "alice", "org-a", "cred-a1"); resp.Code != http.StatusOK {
			t.Fatalf("alice in org-a status = %d, want 200; body = %s", resp.Code, resp.Body.String())
		}

		for i := range 2 {
			resp := initSession(t, handler, "bob", "", fmt.Sprintf("cred-empty-org-b%d", i))
			if resp.Code != http.StatusOK {
				t.Fatalf("bob empty org init %d status = %d, want 200; body = %s", i, resp.Code, resp.Body.String())
			}
			inflightChs = append(inflightChs, startInflightCall(t, handler, exec, &wg, resp.Header().Get(httpSessionHeader), "bob", "", fmt.Sprintf("cred-empty-org-b%d", i)))
		}
		carol1 := initSession(t, handler, "carol", "", "cred-empty-org-c1")
		if carol1.Code != http.StatusOK {
			t.Fatalf("carol empty org init status = %d, want 200; body = %s", carol1.Code, carol1.Body.String())
		}
		inflightChs = append(inflightChs, startInflightCall(t, handler, exec, &wg, carol1.Header().Get(httpSessionHeader), "carol", "", "cred-empty-org-c1"))
		if resp := initSession(t, handler, "carol", "", "cred-empty-org-c2"); resp.Code != http.StatusTooManyRequests || resp.Header().Get("Retry-After") != defaultSessionLimitRetryAfter {
			t.Fatalf("empty org over cap status = %d retry-after = %q, want %d %q; body = %s", resp.Code, resp.Header().Get("Retry-After"), http.StatusTooManyRequests, defaultSessionLimitRetryAfter, resp.Body.String())
		}

		otherTenant := initSession(t, handler, "dave", "org-b", "cred-d1")
		if otherTenant.Code != http.StatusOK {
			t.Fatalf("other tenant status = %d, want 200; body = %s", otherTenant.Code, otherTenant.Body.String())
		}
		verifySessionUsable(t, handler, otherTenant.Header().Get(httpSessionHeader), "dave", "org-b", "cred-d1")

		releaseOnce()
		for i, ch := range inflightChs {
			if resp := <-ch; resp.Code != http.StatusOK {
				t.Fatalf("in-flight session %d status = %d, want 200", i, resp.Code)
			}
		}
	})
}

func newTestHTTPHandler(executor Executor) *HTTPHandler {
	return NewHTTPHandler(executor, "test-version", HTTPConfig{
		Principal: func(req *http.Request) operatortool.Identity {
			return operatortool.Identity{PrincipalID: req.Header.Get("X-Test-Principal"), OrganizationID: req.Header.Get("X-Test-Organization"), CredentialID: req.Header.Get("X-Test-Credential"), SessionID: req.Header.Get("X-Test-Session")}
		},
		GenerateSessionID: func() (string, error) {
			return "test-session", nil
		},
	})
}

func performMCPRequest(t *testing.T, handler http.Handler, method string, body string, sessionID string, principal string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, "http://detent.example/mcp", bytes.NewBufferString(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Test-Principal", principal)
	if sessionID != "" {
		request.Header.Set(httpSessionHeader, sessionID)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	handler.ServeHTTP(recorder, request)
	return recorder
}
