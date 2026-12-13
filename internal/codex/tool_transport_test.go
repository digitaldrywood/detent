package codex

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

func TestReviewUnretiredToolAfterProtocolFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary error
		joined  bool
	}{
		{name: "protocol", primary: ErrInvalidResponse},
		{name: "handler", primary: errors.New("update handler failed")},
		{name: "operator stop", primary: runner.ErrOperatorStopped},
		{name: "review deadline", primary: runner.ErrTurnDurationExceeded},
		{name: "completed stream"},
		{name: "retired after protocol failure", primary: ErrInvalidResponse, joined: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, cancel := context.WithCancelCause(t.Context())
				done := make(chan struct{})
				if tc.joined {
					close(done)
				}
				transport := &toolTransport{cancel: cancel, done: done, unresolved: true}
				err := transport.finish(tc.primary)
				if tc.primary != nil && !errors.Is(err, tc.primary) {
					t.Fatalf("finish error = %v, want primary error %v", err, tc.primary)
				}
				if got := errors.Is(err, runner.ErrWorkerProcessReap); got == tc.joined {
					t.Fatalf("finish error = %v, joined = %v", err, tc.joined)
				}
				if runner.UnretiredProviderSession(err) == tc.joined {
					t.Fatalf("unexpected supervision fence for finish error %v, joined = %v", err, tc.joined)
				}
				wireErr := runner.NewSSHRunResponse(runner.RunResult{}, err).Err()
				if runner.UnretiredProviderSession(wireErr) == tc.joined {
					t.Fatalf("unexpected supervision fence over worker transport for %v, joined = %v", wireErr, tc.joined)
				}
			})
		})
	}
}

type interruptedOnCancelTransport struct {
	messages   []Message
	index      int
	emitStatus string
	emitAfter  time.Duration
	emitted    bool
	sendCalls  atomic.Int32
}

func (t *interruptedOnCancelTransport) Send(_ context.Context, _ Message) error {
	t.sendCalls.Add(1)
	return nil
}

func (t *interruptedOnCancelTransport) Receive(ctx context.Context) (Message, error) {
	if t.index < len(t.messages) {
		msg := t.messages[t.index]
		t.index++
		return msg, nil
	}
	if t.emitStatus != "" && !t.emitted {
		if t.emitAfter > 0 {
			select {
			case <-time.After(t.emitAfter):
			case <-ctx.Done():
			}
		} else {
			<-ctx.Done()
		}
		t.emitted = true
		return Message{
			Method: "turn/completed",
			Params: json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1","status":"` + t.emitStatus + `","error":null}}`),
		}, nil
	}
	<-ctx.Done()
	return Message{}, ctx.Err()
}

func (*interruptedOnCancelTransport) Close(context.Context) error { return nil }

func TestToolRetirementAndInterruptedTurnDeadline(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cleanupDelay     time.Duration
		emitStatus       string
		emitAfter        time.Duration
		immediateStatus  string
		wantDeadline     bool
		wantUnretired    bool
		wantNoPostCancel bool
	}{
		{
			name:             "interrupted at turn deadline with 60s tool cleanup retires cleanly",
			cleanupDelay:     time.Minute,
			emitStatus:       "interrupted",
			wantDeadline:     true,
			wantUnretired:    false,
			wantNoPostCancel: true,
		},
		{
			name:            "interrupted before deadline preserves provider error without timeout",
			immediateStatus: "interrupted",
			wantDeadline:    false,
			wantUnretired:   false,
		},
		{
			name:          "interrupted just before deadline does not become timeout during cleanup",
			cleanupDelay:  5 * time.Second,
			emitStatus:    "interrupted",
			emitAfter:     24*time.Minute + 59*time.Second,
			wantDeadline:  false,
			wantUnretired: false,
		},
		{
			name:          "cleanup exceeding retirement bound stays fenced",
			cleanupDelay:  2 * time.Minute,
			emitStatus:    "interrupted",
			wantDeadline:  true,
			wantUnretired: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := []Message{
					responseMessage(t, 1, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
					responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
					serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-1","turnId":"turn-1","tool":"detent_run_validation","arguments":{}}`),
				}
				if tc.immediateStatus != "" {
					messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"`+tc.immediateStatus+`","error":null}}`))
				}
				transport := &interruptedOnCancelTransport{messages: messages, emitStatus: tc.emitStatus, emitAfter: tc.emitAfter}
				server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(25*time.Minute))
				if err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				defer func() {
					close(release)
					synctest.Wait()
				}()
				var sendsBeforeCancel int32
				_, err = server.RunTurn(t.Context(), RunTurnRequest{
					Model: "example-model",
					ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
						if tc.immediateStatus != "" {
							<-ctx.Done()
							return DynamicToolResult{}, ctx.Err()
						}
						<-ctx.Done()
						sendsBeforeCancel = transport.sendCalls.Load()
						if tc.cleanupDelay > 0 {
							select {
							case <-release:
							case <-time.After(tc.cleanupDelay):
							}
						}
						return DynamicToolResult{}, ctx.Err()
					},
				}, nil)
				if err == nil {
					t.Fatal("RunTurn() error = nil, want failure")
				}
				var timeoutErr *sessiontimeout.Error
				if got := errors.As(err, &timeoutErr); got != tc.wantDeadline {
					t.Fatalf("sessiontimeout.Error present = %v, want %v (err=%v)", got, tc.wantDeadline, err)
				}
				if got := runner.UnretiredProviderSession(err); got != tc.wantUnretired {
					t.Fatalf("UnretiredProviderSession = %v, want %v (err=%v)", got, tc.wantUnretired, err)
				}
				if tc.wantNoPostCancel && transport.sendCalls.Load() != sendsBeforeCancel {
					t.Fatalf("transport.Send called after cancellation: before=%d after=%d", sendsBeforeCancel, transport.sendCalls.Load())
				}
			})
		})
	}
}
