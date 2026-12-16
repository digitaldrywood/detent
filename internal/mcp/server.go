package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/logging"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

const (
	maxFrameBytes      = operatortool.ProjectIconArgumentBytes + 64*1024
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeNotInitialized = -32002
	serverName         = "detent"
	serverTitle        = "Detent"
)

type Executor interface {
	Execute(context.Context, operatortool.Call) (operatortool.Result, error)
}

type Server struct {
	executor Executor
	version  string
	logger   *slog.Logger
}

type ServerOption func(*Server)

func WithLogger(logger *slog.Logger) ServerOption {
	return func(s *Server) {
		if logger != nil {
			s.logger = logger
		}
	}
}

func NewServer(executor Executor, version string, options ...ServerOption) *Server {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	server := &Server{executor: executor, version: version, logger: slog.Default()}
	for _, option := range options {
		option(server)
	}
	return server
}

func (s *Server) Serve(ctx context.Context, input io.Reader, output io.Writer) error {
	if input == nil {
		return errors.New("mcp stdin is not configured")
	}
	if output == nil {
		return errors.New("mcp stdout is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	runContext, cancel := context.WithCancel(ctx)
	defer cancel()
	session := &session{
		done:     runContext.Done(),
		cancel:   cancel,
		executor: s.executor,
		logger:   s.logger,
		version:  s.version,
		output:   output,
		state:    stateNew,
		active:   make(map[string]*activeRequest),
	}

	readerDone := make(chan struct{})
	var closeWatcher sync.WaitGroup
	if closer, ok := input.(io.ReadCloser); ok {
		closeWatcher.Add(1)
		go func() {
			defer closeWatcher.Done()
			select {
			case <-runContext.Done():
				_ = closer.Close()
			case <-readerDone:
			}
		}()
	}

	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4*1024), maxFrameBytes)
	for scanner.Scan() {
		if err := session.handle(runContext, scanner.Bytes()); err != nil {
			cancel()
			break
		}
		if session.writeFailure() != nil {
			break
		}
	}
	close(readerDone)
	closeWatcher.Wait()

	scanErr := scanner.Err()
	session.cancelActive()
	session.calls.Wait()
	if err := session.writeFailure(); err != nil {
		return err
	}
	if scanErr != nil && ctx.Err() == nil {
		return fmt.Errorf("read MCP stdio: %w", scanErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

type lifecycleState uint8

const (
	stateNew lifecycleState = iota
	stateInitialized
	stateReady
)

type session struct {
	done     <-chan struct{}
	cancel   context.CancelFunc
	executor Executor
	logger   *slog.Logger
	version  string
	output   io.Writer

	mu              sync.Mutex
	state           lifecycleState
	protocolVersion string
	clientName      string
	bridgeOpened    bool
	active          map[string]*activeRequest
	calls           sync.WaitGroup
	activeCalls     atomic.Int64
	writeMu         sync.Mutex
	writeErr        error
}

type activeRequest struct {
	cancel     context.CancelFunc
	suppressed bool
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (s *session) handle(ctx context.Context, line []byte) error {
	trimmed := bytes.TrimSpace(line)
	if !json.Valid(trimmed) {
		return s.writeError(nil, codeParseError, "Parse error", nil)
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return s.writeError(nil, codeInvalidRequest, "Invalid Request", nil)
	}

	var message request
	if err := json.Unmarshal(trimmed, &message); err != nil {
		return s.writeError(nil, codeInvalidRequest, "Invalid Request", nil)
	}
	isNotification := len(message.ID) == 0
	if message.JSONRPC != "2.0" || strings.TrimSpace(message.Method) == "" {
		if isNotification {
			return nil
		}
		return s.writeError(nil, codeInvalidRequest, "Invalid Request", nil)
	}
	if isNotification {
		s.handleNotification(message)
		return nil
	}

	key, ok := requestIDKey(message.ID)
	if !ok {
		return s.writeError(nil, codeInvalidRequest, "Invalid Request", nil)
	}
	meta, problem := metadata(message)
	if problem != nil {
		return s.writeError(message.ID, problem.Code, problem.Message, problem.Data)
	}
	version := s.requestVersion()
	if meta.Modern {
		version = meta.Version
	}
	switch message.Method {
	case "server/discover":
		if !meta.Modern {
			return s.writeError(message.ID, codeInvalidParams, "Protocol metadata is required", nil)
		}
		var params struct {
			Meta json.RawMessage `json:"_meta"`
		}
		if decodeObject(message.Params, &params, true) != nil {
			return s.writeError(message.ID, codeInvalidParams, "Invalid discovery parameters", nil)
		}
		return s.writeVersionResult(message.ID, version, message.Method, map[string]any{"supportedVersions": supportedVersions(), "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": operatorInstructions})
	case "initialize":
		if meta.Modern {
			return s.writeError(message.ID, codeMethodNotFound, "Method not found", nil)
		}
		return s.initialize(ctx, message)
	case "ping":
		return s.writeVersionResult(message.ID, version, message.Method, map[string]any{})
	case "tools/list", "tools/call":
		client := meta.Client
		if !meta.Modern {
			s.mu.Lock()
			client = s.clientName
			s.mu.Unlock()
		}
		connection := operatortool.CurrentConnection(ctx)
		ctx = operatortool.BindConnection(ctx, connection.ID, client)
		if meta.Modern {
			if err := s.ensureBridge(ctx, meta.Client); err != nil {
				if message.Method == "tools/call" {
					return s.writeVersionResult(message.ID, version, message.Method, s.toolFailure(ctx, version, "tools/call", message.ID, err))
				}
				return s.writeError(message.ID, codeInvalidParams, operatortool.ErrAccessDenied.Error(), nil)
			}
		}
		if !meta.Modern && !s.ready() {
			return s.writeError(message.ID, codeNotInitialized, "Server not initialized", nil)
		}
		if message.Method == "tools/list" {
			return s.listTools(ctx, message, version)
		}
		return s.startToolCall(ctx, key, message, version)
	default:
		return s.writeError(message.ID, codeMethodNotFound, "Method not found", nil)
	}
}

const operatorInstructions = "tools/list returns the current authorized catalog. Optionally select toolsets with _meta.detent/toolsets, an array of toolset names from tool metadata. Authorized calls execute directly after checking key scope, project access and current grants through the application owner. Clients own confirmation."

func (s *session) requestVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.protocolVersion
}

func (s *session) ensureBridge(ctx context.Context, client string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bridgeOpened {
		return nil
	}
	if err := s.openConnection(ctx, client); err != nil {
		return err
	}
	s.bridgeOpened = true
	return nil
}

func (s *session) initialize(ctx context.Context, message request) error {
	var params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if err := decodeObject(message.Params, &params, false); err != nil || strings.TrimSpace(params.ProtocolVersion) == "" || !isJSONObject(params.Capabilities) || strings.TrimSpace(params.ClientInfo.Name) == "" || strings.TrimSpace(params.ClientInfo.Version) == "" {
		return s.writeError(message.ID, codeInvalidParams, "Invalid initialize parameters", nil)
	}

	if len(params.ClientInfo.Name) > 256 || len(params.ClientInfo.Version) > 256 {
		return s.writeError(message.ID, codeInvalidParams, "Invalid initialize parameters", nil)
	}
	negotiated := negotiateVersion(params.ProtocolVersion)
	s.mu.Lock()
	if s.state != stateNew {
		s.mu.Unlock()
		return s.writeError(message.ID, codeInvalidRequest, "Server is already initialized", nil)
	}
	if !s.bridgeOpened {
		if err := s.openConnection(ctx, params.ClientInfo.Name); err != nil {
			s.mu.Unlock()
			return s.writeError(message.ID, codeInvalidParams, operatortool.ErrAccessDenied.Error(), nil)
		}
		s.bridgeOpened = true
	}
	s.state = stateInitialized
	s.protocolVersion = negotiated
	s.clientName = params.ClientInfo.Name
	s.mu.Unlock()

	return s.writeResult(message.ID, map[string]any{
		"protocolVersion": negotiated,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    serverName,
			"title":   serverTitle,
			"version": s.version,
		},
		"instructions": operatorInstructions,
	})
}

func negotiateVersion(requested string) string {
	switch requested {
	case LegacyProtocolVersion, "2025-06-18", "2025-03-26", "2024-11-05":
		return requested
	default:
		return LegacyProtocolVersion
	}
}

func (s *session) handleNotification(message request) {
	switch message.Method {
	case "notifications/initialized":
		s.mu.Lock()
		if s.state == stateInitialized {
			s.state = stateReady
		}
		s.mu.Unlock()
	case "notifications/cancelled":
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
			Reason    string          `json:"reason,omitempty"`
			Meta      json.RawMessage `json:"_meta,omitempty"`
		}
		if err := decodeObject(message.Params, &params, true); err != nil {
			return
		}
		key, ok := requestIDKey(params.RequestID)
		if !ok {
			return
		}
		s.cancelRequest(key)
	}
}

func (s *session) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == stateReady
}

func (s *session) listTools(ctx context.Context, message request, version string) error {
	var params struct {
		Cursor string                     `json:"cursor,omitempty"`
		Meta   map[string]json.RawMessage `json:"_meta,omitempty"`
	}
	if err := decodeObject(message.Params, &params, true); err != nil {
		return s.writeError(message.ID, codeInvalidParams, "Invalid tools/list parameters", nil)
	}
	var toolsets []string
	if raw, ok := params.Meta["detent/toolsets"]; ok {
		if string(raw) == "null" || json.Unmarshal(raw, &toolsets) != nil {
			return s.writeError(message.ID, codeInvalidParams, "Invalid toolset selection", nil)
		}
	}
	page, err := s.catalog(ctx, params.Cursor, toolsets)
	if err != nil {
		if errors.Is(err, operatortool.ErrAccessDenied) {
			return s.writeError(message.ID, codeInvalidParams, operatortool.ErrAccessDenied.Error(), nil)
		}
		return s.writeError(message.ID, codeInvalidParams, "Invalid or unavailable catalog page", nil)
	}
	return s.writeVersionResult(message.ID, version, message.Method, page)
}

func (s *session) startToolCall(parent context.Context, key string, message request, protocolVersion string) error {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments,omitempty"`
		Meta      json.RawMessage `json:"_meta,omitempty"`
	}
	if err := decodeObject(message.Params, &params, true); err != nil {
		return s.writeError(message.ID, codeInvalidParams, "Invalid tools/call parameters", nil)
	}
	params.Name = strings.TrimSpace(params.Name)
	_, known := operatortool.Lookup(params.Name)
	if scoped, ok := s.executor.(*ConnectionExecutor); ok {
		known = scoped.hasTool(params.Name)
	}
	if !known {
		return s.writeError(message.ID, codeInvalidParams, "Unknown tool", nil)
	}
	if len(params.Arguments) == 0 {
		params.Arguments = json.RawMessage(`{}`)
	}
	if !isJSONObject(params.Arguments) || len(params.Arguments) > operatortool.ArgumentByteLimit(params.Name) {
		return s.writeError(message.ID, codeInvalidParams, "Tool arguments must be a JSON object within the size limit", nil)
	}

	callContext, cancel := context.WithCancel(parent)
	active := &activeRequest{cancel: cancel}
	s.mu.Lock()
	if existing := s.active[key]; existing != nil {
		existing.suppressed = true
		existing.cancel()
		s.mu.Unlock()
		cancel()
		return s.writeError(message.ID, codeInvalidRequest, "Duplicate request ID", nil)
	}
	s.active[key] = active
	s.calls.Add(1)
	s.activeCalls.Add(1)
	s.mu.Unlock()

	call := operatortool.Call{Name: params.Name, Arguments: params.Arguments}
	go func() {
		defer s.activeCalls.Add(-1)
		defer s.calls.Done()
		defer cancel()
		result, err := s.execute(callContext, call)
		if !s.completeRequest(key, active) {
			return
		}
		if err != nil {
			if writeErr := s.writeVersionResult(message.ID, protocolVersion, message.Method, s.toolFailure(callContext, protocolVersion, call.Name, message.ID, err)); writeErr != nil {
				return
			}
			return
		}
		responseLimit := 3*operatortool.ResultByteLimit(call.Name) + 64*1024
		for _, image := range result.Images {
			responseLimit += len(image.Data) + 4*1024
		}
		if writeErr := s.writeVersionResult(message.ID, protocolVersion, message.Method, NewToolCallResult(protocolVersion, result.Content, false, result.Images...), responseLimit); writeErr != nil {
			return
		}
	}()
	return nil
}

func (s *session) execute(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	if s.executor == nil {
		return operatortool.Result{}, errors.New("detent daemon bridge is unavailable")
	}
	result, err := s.executor.Execute(ctx, call)
	if err != nil {
		return operatortool.Result{}, err
	}
	limit := operatortool.ResultByteLimit(call.Name)
	if len(result.Content) > limit {
		return operatortool.Result{}, &operatortool.ResultTooLargeError{SizeBytes: len(result.Content), LimitBytes: limit}
	}
	if !isJSONObject(result.Content) {
		return operatortool.Result{}, errors.New("operator tool result is not a JSON object")
	}
	if len(result.Images) > 0 {
		if err := validateResultImages(result.Images); err != nil {
			return operatortool.Result{}, err
		}
	}
	return result, nil
}

func validateResultImages(images []operatortool.ImageContent) error {
	total := 0
	for _, image := range images {
		if image.Data == "" || (image.MIMEType != "image/png" && image.MIMEType != "image/jpeg") {
			return errors.New("operator tool image result is invalid")
		}
		if len(image.Data) > operatortool.MaxImageResultBytes-total {
			return &operatortool.ResultTooLargeError{SizeBytes: total + len(image.Data), LimitBytes: operatortool.MaxImageResultBytes}
		}
		total += len(image.Data)
	}
	return nil
}

type toolCallResult struct {
	ResultType        string          `json:"resultType,omitempty"`
	Meta              json.RawMessage `json:"_meta,omitempty"`
	Content           []textContent   `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

type textContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

func NewToolCallResult(protocolVersion string, content json.RawMessage, isError bool, images ...operatortool.ImageContent) toolCallResult {
	blocks := make([]textContent, 0, 1+len(images))
	blocks = append(blocks, textContent{Type: "text", Text: string(content)})
	if !isError {
		for _, image := range images {
			if image.Data != "" && image.MIMEType != "" {
				blocks = append(blocks, textContent{Type: "image", Data: image.Data, MIMEType: image.MIMEType})
			}
		}
	}
	result := toolCallResult{Content: blocks, IsError: isError}
	if protocolVersion == ProtocolVersion {
		result.ResultType = "complete"
	}
	if !isError && protocolVersion != "2024-11-05" && protocolVersion != "2025-03-26" {
		result.StructuredContent = content
	}
	return result
}

func (s *session) completeRequest(key string, active *activeRequest) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[key] != active {
		return false
	}
	delete(s.active, key)
	if active.suppressed {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *session) cancelRequest(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if active := s.active[key]; active != nil {
		active.suppressed = true
		active.cancel()
	}
}

func (s *session) cancelActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, active := range s.active {
		active.suppressed = true
		active.cancel()
	}
}

func (s *session) writeResult(id json.RawMessage, result any, limits ...int) error {
	return s.write(response{JSONRPC: "2.0", ID: responseID(id), Result: result}, limits...)
}

func (s *session) writeError(id json.RawMessage, code int, message string, data any) error {
	return s.write(response{
		JSONRPC: "2.0",
		ID:      responseID(id),
		Error:   &rpcError{Code: code, Message: message, Data: data},
	})
}

func responseID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage(`null`)
	}
	return id
}

func (s *session) write(message response, limits ...int) error {
	frame, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode MCP response: %w", err)
	}
	limit := MaxHTTPResponseBytes
	if len(limits) > 0 {
		limit = limits[0]
	}
	if len(frame) > limit {
		frame = marshalHTTPResponse(oversizedResponse(message.ID, len(frame)))
	}
	frame = append(frame, '\n')

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if _, err := s.output.Write(frame); err != nil {
		s.writeErr = fmt.Errorf("write MCP stdout: %w", err)
		s.cancel()
		return s.writeErr
	}
	return nil
}

func (s *session) writeFailure() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeErr
}

func decodeObject(raw json.RawMessage, target any, strict bool) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	if !isJSONObject(raw) {
		return errors.New("parameters must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if strict {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' && json.Valid(trimmed)
}

func requestIDKey(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", false
	}
	switch value := value.(type) {
	case string:
		return "string:" + value, true
	case json.Number:
		if _, err := strconv.ParseInt(value.String(), 10, 64); err != nil {
			return "", false
		}
		return "number:" + value.String(), true
	default:
		return "", false
	}
}

func safeToolError(err error) string {
	if errors.Is(err, explain.ErrNotFound) {
		return "work item not found in this project"
	}
	for _, safe := range []error{operatortool.ErrProjectScopeRequired, operatortool.ErrAccessDenied, operatortool.ErrProviderUnavailable, operatortool.ErrInvalidArguments, mutation.ErrConflict, mutation.ErrUncertain} {
		if errors.Is(err, safe) {
			return safe.Error()
		}
	}
	return "Operator tool is unavailable"
}

func (s *session) toolFailure(ctx context.Context, version, name string, id json.RawMessage, err error) toolCallResult {
	var export *operatortool.WorkBulkExportItemError
	if errors.Is(err, operatortool.ErrResultTooLarge) && !errors.As(err, &export) {
		return failedToolCallResult(version, err)
	}
	var refusal *apikey.Refusal
	if errors.As(err, &refusal) {
		payload, encodeErr := json.Marshal(refusal)
		if encodeErr == nil {
			return NewToolCallResult(version, payload, true)
		}
	}
	var conflict *operatortool.ConflictError
	var request *operatortool.RequestError
	var allowance *operatortool.AllowanceError
	if safeToolError(err) == "Operator tool is unavailable" && !errors.As(err, &conflict) && !errors.As(err, &request) && !errors.As(err, &allowance) {
		correlation := uuid.NewString()
		identity := operatortool.ConnectionIdentity(ctx)
		s.logger.ErrorContext(ctx, "operator tool failed", "tool", name, "correlation_id", correlation, "organization_id", identity.OrganizationID, "principal_id", identity.PrincipalID, "request_id", string(id), "error", fmt.Errorf("%s: %w", strings.ReplaceAll(name, "_", " "), err), "error_class", ErrorClass(err))
		if errors.As(err, &export) {
			return failedToolCallResult(version, err)
		}
		return NewToolCallResult(version, json.RawMessage("Operator tool is unavailable (reason_code service_unavailable, correlation_id "+correlation+")"), true)
	}
	return failedToolCallResult(version, err)
}

func ErrorClass(err error) string { return logging.ErrorClass(err) }

func failedToolCallResult(protocolVersion string, err error) toolCallResult {
	var conflict *operatortool.ConflictError
	var request *operatortool.RequestError
	var allowance *operatortool.AllowanceError
	var export *operatortool.WorkBulkExportItemError
	var detail any
	switch {
	case errors.Is(err, operatortool.ErrProviderUnavailable):
		detail = &operatortool.RequestError{Code: "provider_unavailable", Message: operatortool.ErrProviderUnavailable.Error()}
	case errors.As(err, &export):
		detail = export
	case errors.Is(err, operatortool.ErrResultTooLarge):
		tooLarge := &operatortool.ResultTooLargeError{LimitBytes: operatortool.MaxResultBytes}
		errors.As(err, &tooLarge)
		detail = struct {
			Code string `json:"code"`
			*operatortool.ResultTooLargeError
		}{"result_too_large", tooLarge}
	case errors.As(err, &conflict):
		detail = conflict
	case errors.As(err, &request):
		detail = request
	case errors.As(err, &allowance):
		detail = allowance
	}
	if detail != nil {
		if result, encodeErr := operatortool.EncodeResult(detail); encodeErr == nil {
			failure := NewToolCallResult(protocolVersion, result.Content, false)
			failure.IsError = true
			return failure
		}
	}
	return NewToolCallResult(protocolVersion, json.RawMessage(safeToolError(err)), true)
}
