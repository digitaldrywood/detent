package codex

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

func TestReconcileScopedTerminalAfterTenCalls(t *testing.T) {
	for _, test := range []struct {
		name, result, method string
		notification         bool
	}{
		{name: "matching notification", result: `{"thread":{"id":"thread","turns":[{"id":"other","status":"completed"}]}}`, method: "turn/completed", notification: true},
		{name: "missing notification", result: `{"thread":{"id":"thread","turns":[{"id":"turn","status":"completed"}]}}`, method: "thread/read"},
		{name: "stale thread snapshot", result: `{"thread":{"id":"other","turns":[{"id":"turn","status":"completed"}]}}`, method: "turn/completed", notification: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var messages []Message
			for ordinal := 1; ordinal <= 10; ordinal++ {
				marker := fmt.Sprintf(`{"threadId":"thread","turnId":"turn","item":{"type":"reasoning","id":"reason-%d"}}`, ordinal)
				messages = append(messages, notificationMessage(t, "item/started", marker))
				command := fmt.Sprintf("exec %d", ordinal)
				if ordinal == 3 || ordinal == 6 || ordinal == 9 {
					command = "wait"
				}
				item := fmt.Sprintf(`{"threadId":"thread","turnId":"turn","item":{"id":"tool-%d","type":"commandExecution","command":%q,"cwd":"/workspace","status":"completed","exitCode":0,"aggregatedOutput":"checked"}}`, ordinal, command)
				messages = append(messages, notificationMessage(t, "item/started", item), notificationMessage(t, "item/completed", item))
			}
			messages = append(messages, notificationMessage(t, "item/completed", `{"threadId":"thread","turnId":"turn","item":{"id":"final","type":"agentMessage","phase":"final_answer","text":"Done"}}`))
			messages = append(messages, responseMessage(t, threadReadRequestID, test.result))
			messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread","turn":{"id":"other","status":"completed"}}`))
			if test.notification {
				messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread","turn":{"id":"turn","status":"completed"}}`))
			}
			transport := &fakeAppServerTransport{received: messages}
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			lifetime := sessiontimeout.Start(t.Context(), 0, time.Minute, nil)
			defer lifetime.Close()
			var calls, completions int
			confirmed, err := server.streamTurn(t.Context(), lifetime, transport, "thread", "turn", nil, nil, func(update Update) error {
				if update.Type == UpdateToolCompleted {
					calls++
				}
				if update.Type == UpdateTurnCompleted && !update.AuxiliaryTurn {
					completions++
					if update.Method != test.method || update.TurnID != "turn" {
						t.Fatalf("unexpected completion: %+v", update)
					}
				}
				return nil
			})
			if err != nil || !confirmed || calls != 10 || completions != 1 {
				t.Fatalf("completed after %d calls and %d terminal events: %v", calls, completions, err)
			}
			if sent := transport.sentMessages(); len(sent) != 1 || sent[0].Method != "thread/read" {
				t.Fatalf("control requests = %+v", sent)
			}
		})
	}
}

type terminalTransportPair struct {
	transports []Transport
}

func (p *terminalTransportPair) NewTransport(context.Context) (Transport, error) {
	if len(p.transports) == 0 {
		return nil, errors.New("unexpected additional provider transport")
	}
	transport := p.transports[0]
	p.transports = p.transports[1:]
	return transport, nil
}

func TestRunTurnPreservesCompletionConfirmedAtProviderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := newBlockingAppServerTransport([]Message{
			responseMessage(t, initializeRequestID, `{}`),
			responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread"}}`),
			responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn"}}`),
			notificationMessage(t, "item/completed", `{"threadId":"thread","turnId":"turn","item":{"id":"final","type":"agentMessage","phase":"final_answer","text":"Done"}}`),
			responseMessage(t, threadReadRequestID, `{"thread":{"id":"thread","turns":[{"id":"turn","status":"inProgress"}]}}`),
		})
		reconcile := &fakeAppServerTransport{received: []Message{
			responseMessage(t, initializeRequestID, `{}`),
			responseMessage(t, threadReadRequestID, `{"thread":{"id":"thread","turns":[{"id":"turn","status":"completed"}]}}`),
		}}
		factory := &terminalTransportPair{transports: []Transport{first, reconcile}}
		server, err := NewAppServer(factory)
		if err != nil {
			t.Fatal(err)
		}
		completions := 0
		result, err := server.RunTurn(t.Context(), RunTurnRequest{Model: "example-model", TurnTimeout: time.Second}, func(update Update) error {
			if update.Type == UpdateTurnCompleted && !update.AuxiliaryTurn {
				completions++
			}
			return nil
		})
		if err != nil || result.ThreadID != "thread" || result.TurnID != "turn" || completions != 1 || len(factory.transports) != 0 {
			t.Fatalf("result=%+v error=%v completions=%d unused transports=%d", result, err, completions, len(factory.transports))
		}
	})
}

func TestTerminalTurnSnapshotPreservesTypedProviderCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		raw           string
		wantCode      string
		wantOperation string
	}{
		{
			name:          "explicit unknown typed code preserved as other",
			raw:           `{"thread":{"id":"thread","turns":[{"id":"turn","status":"failed","error":{"codexErrorInfo":"policy_violation","message":"private"}}]}}`,
			wantCode:      "other",
			wantOperation: "thread/read",
		},
		{
			name:          "untyped failure leaves provider code empty",
			raw:           `{"thread":{"id":"thread","turns":[{"id":"turn","status":"failed","error":{"message":"plain error"}}]}}`,
			wantCode:      "",
			wantOperation: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			update, ok := terminalTurnSnapshot([]byte(tc.raw), "thread", "turn")
			if !ok {
				t.Fatal("terminalTurnSnapshot() = false, want true")
			}
			err := finishProviderTurn(update)
			var turnErr *TurnFailedError
			if !errors.As(err, &turnErr) {
				t.Fatalf("finishProviderTurn() = %v, want *TurnFailedError", err)
			}
			if turnErr.ProviderCode != tc.wantCode || turnErr.Operation != tc.wantOperation {
				t.Fatalf("TurnFailedError = code:%q op:%q, want code:%q op:%q", turnErr.ProviderCode, turnErr.Operation, tc.wantCode, tc.wantOperation)
			}
		})
	}
}

func TestStreamTurnTerminalDeliverySanitizesAndRejectsContradictoryErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		messages      []Message
		wantCode      string
		wantOperation string
	}{
		{
			name: "contradictory completed status with typed unauthorized error fails",
			messages: []Message{
				notificationMessage(t, "turn/completed", `{"threadId":"thread","turn":{"id":"turn","status":"completed","error":{"codexErrorInfo":"unauthorized","message":"private-sentinel"}}}`),
			},
			wantCode:      "unauthorized",
			wantOperation: "turn/completed",
		},
		{
			name: "thread read snapshot with policy violation suppresses raw callback and error text",
			messages: []Message{
				notificationMessage(t, "item/completed", `{"threadId":"thread","turnId":"turn","item":{"id":"final","type":"agentMessage","phase":"final_answer","text":"Done"}}`),
				responseMessage(t, threadReadRequestID, `{"thread":{"id":"thread","turns":[{"id":"turn","status":"failed","error":{"codexErrorInfo":"policy_violation","message":"private-sentinel"}}]}}`),
			},
			wantCode:      "other",
			wantOperation: "thread/read",
		},
		{
			name: "thread read snapshot with contradictory completed status and typed error fails",
			messages: []Message{
				notificationMessage(t, "item/completed", `{"threadId":"thread","turnId":"turn","item":{"id":"final","type":"agentMessage","phase":"final_answer","text":"Done"}}`),
				responseMessage(t, threadReadRequestID, `{"thread":{"id":"thread","turns":[{"id":"turn","status":"completed","error":{"codexErrorInfo":"unauthorized","message":"private-sentinel"}}]}}`),
			},
			wantCode:      "unauthorized",
			wantOperation: "thread/read",
		},
		{
			name: "post-ack legacy task_complete untyped failure stays untyped and sanitized",
			messages: []Message{
				notificationMessage(t, "codex/event/task_complete", `{"id":"turn","msg":{"type":"task_complete","status":"failed","error":{"message":"private-sentinel"}}}`),
			},
			wantCode:      "",
			wantOperation: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			transport := &fakeAppServerTransport{received: tc.messages}
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			lifetime := sessiontimeout.Start(t.Context(), 0, time.Minute, nil)
			defer lifetime.Close()
			var leaked bool
			var completions int
			_, err = server.streamTurn(t.Context(), lifetime, transport, "thread", "turn", nil, nil, func(update Update) error {
				if update.Type == UpdateTurnCompleted {
					completions++
				}
				if strings.Contains(string(update.Payload)+update.BackendErrorBody+update.BackendErrorMessage, "private-sentinel") {
					leaked = true
				}
				return nil
			})
			if leaked {
				t.Fatal("callback received private-sentinel text")
			}
			if completions != 0 {
				t.Fatalf("completions emitted = %d, want 0", completions)
			}
			var turnErr *TurnFailedError
			if !errors.As(err, &turnErr) {
				t.Fatalf("streamTurn() error = %v, want *TurnFailedError", err)
			}
			if turnErr.ProviderCode != tc.wantCode || turnErr.Operation != tc.wantOperation {
				t.Fatalf("TurnFailedError = code:%q op:%q, want code:%q op:%q", turnErr.ProviderCode, turnErr.Operation, tc.wantCode, tc.wantOperation)
			}
			if strings.Contains(err.Error()+turnErr.BackendErrorBody()+turnErr.BackendErrorMessage(), "private-sentinel") {
				t.Fatalf("error leaked private-sentinel: %q", err.Error())
			}
		})
	}
}
