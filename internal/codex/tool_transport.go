package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	dynamicToolTimeout        = 30 * time.Minute
	toolRetirementTimeout     = 75 * time.Second
	maxConcurrentDynamicTools = 8
)

type ToolError struct{ Err error }

func (e *ToolError) Error() string { return "dynamic tool call failed" }
func (e *ToolError) Unwrap() error { return e.Err }
func (e *ToolError) NativeTerminalFailure() tracker.NativeTerminalFailure {
	return tracker.NativeTerminalFailure{Provider: "codex", Operation: "item/tool/call", ErrorClass: "tool_error", Attribution: "instance"}
}

type toolTransport struct {
	Transport
	receive           func(context.Context) (Message, error)
	cancel            context.CancelCauseFunc
	handler           DynamicToolHandler
	logger            *slog.Logger
	done              chan struct{}
	serialWake        chan struct{}
	concurrentWake    chan struct{}
	sem               chan struct{}
	wg                sync.WaitGroup
	sendMu            sync.Mutex
	mu                sync.Mutex
	serialPending     []Message
	concurrentPending []Message
	concurrentTools   map[string]bool
	unresolved        bool
	drain             bool
	lifetime          *sessiontimeout.Session
	turn              dynamicToolScope
	calls             map[*runningDynamicTool]struct{}
}

type dynamicToolScope struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

type runningDynamicTool struct {
	scope             dynamicToolScope
	id                string
	beginObservation  func(string) (func(), context.CancelFunc, bool)
	finishObservation func()
	cancelObservation context.CancelFunc
}

func concurrentDynamicTools(tools []DynamicTool) map[string]bool {
	var allowed map[string]bool
	for _, tool := range tools {
		if tool.Concurrent && tool.Name != "" {
			if allowed == nil {
				allowed = make(map[string]bool)
			}
			allowed[tool.Name] = true
		}
	}
	return allowed
}

func newToolTransport(ctx context.Context, transport Transport, handler DynamicToolHandler, logger *slog.Logger, lifetime *sessiontimeout.Session, concurrentTools map[string]bool) *toolTransport {
	ctx, cancel := context.WithCancelCause(ctx)
	t := &toolTransport{
		Transport:       transport,
		cancel:          cancel,
		handler:         handler,
		logger:          logger,
		done:            make(chan struct{}),
		serialWake:      make(chan struct{}, 1),
		concurrentWake:  make(chan struct{}, 1),
		sem:             make(chan struct{}, maxConcurrentDynamicTools),
		concurrentTools: concurrentTools,
		lifetime:        lifetime,
		calls:           make(map[*runningDynamicTool]struct{}),
	}
	t.receive = func(readCtx context.Context) (Message, error) { return t.receiveMessage(ctx, readCtx) }
	t.wg.Add(1)
	go t.runSerial(ctx)
	if len(concurrentTools) > 0 {
		t.wg.Add(1)
		go t.runConcurrent(ctx)
	}
	go func() {
		t.wg.Wait()
		close(t.done)
	}()
	return t
}

func (t *toolTransport) Send(ctx context.Context, msg Message) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	return t.Transport.Send(ctx, msg)
}

func (t *toolTransport) Receive(ctx context.Context) (Message, error) { return t.receive(ctx) }

func (t *toolTransport) isConcurrentTool(msg Message) bool {
	if len(t.concurrentTools) == 0 {
		return false
	}
	var params struct {
		Tool string `json:"tool"`
	}
	return json.Unmarshal(msg.Params, &params) == nil && t.concurrentTools[params.Tool]
}

func (t *toolTransport) receiveMessage(toolCtx, ctx context.Context) (Message, error) {
	receiveCtx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(toolCtx, func() { cancel(context.Cause(toolCtx)) })
	defer stop()
	defer cancel(nil)
	for {
		if toolCtx.Err() != nil {
			return Message{}, context.Cause(toolCtx)
		}
		msg, err := t.Transport.Receive(receiveCtx)
		if err != nil {
			return Message{}, errors.Join(err, context.Cause(receiveCtx))
		}
		if msg.Method != "item/tool/call" || len(msg.ID) == 0 {
			return msg, nil
		}
		concurrent := t.isConcurrentTool(msg)
		t.mu.Lock()
		if concurrent {
			t.concurrentPending = append(t.concurrentPending, msg)
		} else {
			t.serialPending = append(t.serialPending, msg)
		}
		t.mu.Unlock()
		wake := t.serialWake
		if concurrent {
			wake = t.concurrentWake
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (t *toolTransport) observeTurn(threadID, turnID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	scope := dynamicToolScope{ThreadID: threadID, TurnID: turnID}
	if t.turn == scope {
		return
	}
	for call := range t.calls {
		if call.cancelObservation != nil {
			call.cancelObservation()
			call.finishObservation()
			call.cancelObservation, call.finishObservation = nil, nil
		}
	}
	t.unresolved = false
	t.turn = scope
	for call := range t.calls {
		t.observeCallLocked(call)
	}
}

func (t *toolTransport) observeCallLocked(call *runningDynamicTool) {
	if call == nil || call.id == "" || call.scope != t.turn || call.beginObservation == nil || call.finishObservation != nil {
		return
	}
	finish, cancel, owned := call.beginObservation(call.id)
	if !owned {
		return
	}
	call.cancelObservation = cancel
	call.finishObservation = finish
	t.unresolved = true
}

func (t *toolTransport) hasObservedCallLocked() bool {
	for call := range t.calls {
		if call.finishObservation != nil {
			return true
		}
	}
	return false
}

func (t *toolTransport) runSerial(ctx context.Context) {
	defer t.wg.Done()
	for {
		t.mu.Lock()
		if ctx.Err() != nil && (!t.drain || len(t.serialPending) == 0) {
			t.mu.Unlock()
			return
		}
		if len(t.serialPending) == 0 {
			t.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-t.serialWake:
			}
			continue
		}
		msg := t.serialPending[0]
		t.serialPending[0] = Message{}
		t.serialPending = t.serialPending[1:]
		t.mu.Unlock()
		if err := t.handleCall(ctx, msg); err != nil && ctx.Err() == nil {
			t.cancel(err)
		}
	}
}

func (t *toolTransport) runConcurrent(ctx context.Context) {
	defer t.wg.Done()
	for {
		t.mu.Lock()
		if ctx.Err() != nil && (!t.drain || len(t.concurrentPending) == 0) {
			t.mu.Unlock()
			return
		}
		if len(t.concurrentPending) == 0 {
			t.mu.Unlock()
			select {
			case <-ctx.Done():
			case <-t.concurrentWake:
			}
			continue
		}
		drain := t.drain
		t.mu.Unlock()

		if drain {
			t.sem <- struct{}{}
		} else {
			select {
			case t.sem <- struct{}{}:
			case <-ctx.Done():
				continue
			}
		}

		t.mu.Lock()
		if (ctx.Err() != nil && !t.drain) || len(t.concurrentPending) == 0 {
			t.mu.Unlock()
			<-t.sem
			continue
		}
		msg := t.concurrentPending[0]
		t.concurrentPending[0] = Message{}
		t.concurrentPending = t.concurrentPending[1:]
		t.mu.Unlock()

		t.wg.Add(1)
		go func(msg Message) {
			defer t.wg.Done()
			defer func() { <-t.sem }()
			if err := t.handleCall(ctx, msg); err != nil && ctx.Err() == nil {
				t.cancel(err)
			}
		}(msg)
	}
}

func (t *toolTransport) handleCall(ctx context.Context, msg Message) error {
	callCtx, cancel := context.WithTimeout(ctx, dynamicToolTimeout)
	defer cancel()
	call := &runningDynamicTool{
		beginObservation: func(id string) (func(), context.CancelFunc, bool) {
			obsCtx, obsCancel := context.WithCancel(callCtx)
			finish, owned := t.lifetime.BeginOwnedCommand(obsCtx, id)
			if !owned {
				obsCancel()
				return nil, nil, false
			}
			return finish, obsCancel, true
		},
	}
	if json.Unmarshal(msg.Params, &call.scope) == nil && call.scope.ThreadID != "" && call.scope.TurnID != "" {
		if requestID := dynamicToolRequestID(msg.ID); requestID != "" {
			call.id = fmt.Sprintf("dynamic/%q/%q/%s", call.scope.ThreadID, call.scope.TurnID, requestID)
		}
	}
	t.mu.Lock()
	t.calls[call] = struct{}{}
	t.observeCallLocked(call)
	t.mu.Unlock()
	handlerCtx := sessiontimeout.WithoutCommandObservation(callCtx)
	_, err := handleServerRequest(ctx, t, msg, func(_ context.Context, request DynamicToolCall) (DynamicToolResult, error) {
		return t.handler(handlerCtx, request)
	}, nil, t.logger)
	t.mu.Lock()
	if call.finishObservation != nil {
		call.finishObservation()
		call.cancelObservation()
		call.finishObservation, call.cancelObservation = nil, nil
	} else if err == nil && call.id != "" {
		t.lifetime.RememberOwnedCommandCompletion(call.id)
	}
	delete(t.calls, call)
	if err == nil && ctx.Err() == nil && !t.hasObservedCallLocked() {
		t.unresolved = false
	}
	t.mu.Unlock()
	return err
}

func dynamicToolRequestID(raw json.RawMessage) string {
	if strings.HasPrefix(strings.TrimSpace(string(raw)), `"`) {
		var id string
		if json.Unmarshal(raw, &id) == nil {
			return strconv.Quote(id)
		}
		return ""
	}
	var id *int64
	if json.Unmarshal(raw, &id) != nil || id == nil {
		return ""
	}
	return strconv.FormatInt(*id, 10)
}

func (t *toolTransport) finish(err error) error {
	t.mu.Lock()
	unresolved := t.unresolved
	t.drain = err == nil
	t.mu.Unlock()
	t.cancel(nil)
	timer := time.NewTimer(toolRetirementTimeout)
	defer timer.Stop()
	select {
	case <-t.done:
	case <-timer.C:
		return errors.Join(err, runner.ErrProviderSessionUnretired)
	}
	if unresolved && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStreamStalled)) {
		var startup *StartupError
		var primary interface {
			NativeTerminalFailure() tracker.NativeTerminalFailure
		}
		if !errors.As(err, &startup) && !errors.As(err, &primary) {
			return &ToolError{Err: err}
		}
	}
	return err
}
