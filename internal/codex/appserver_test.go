package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestAppServerEarlyTurnRejection(t *testing.T) {
	for _, tt := range []struct {
		name, method, params, code string
		ignored                    bool
		wantCapacity               bool
		wantCapacityType           backendcapacity.ErrorType
	}{
		{"completed", "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"failed","error":{"codexErrorInfo":"usageLimitExceeded","message":"private-prompt"}}}`, "usage_limit_exceeded", false, true, backendcapacity.ErrorTypeUsageLimit},
		{"error", "error", `{"threadId":"thread-1","error":{"codexErrorInfo":"unauthorized","message":"private-prompt"},"willRetry":false}`, "unauthorized", false, false, ""},
		{"legacy", "codex/event/task_complete", `{"id":"turn-1","msg":{"type":"task_complete","codex_error_info":"usage_limit_exceeded","message":"private-prompt"}}`, "usage_limit_exceeded", false, true, backendcapacity.ErrorTypeUsageLimit},
		{"object code", "error", `{"error":{"codexErrorInfo":{"httpConnectionFailed":{"httpStatusCode":503,"body":"private-prompt"}},"message":"private-prompt"}}`, "http_connection_failed", false, true, backendcapacity.ErrorTypeTransientOverload},
		{"untyped terminal", "turn/completed", `{"turn":{"status":"failed","error":{"message":"private-prompt"}}}`, "", false, false, ""},
		{"legacy direct", "task_complete", `{"codex_error_info":"usage_limit_exceeded","message":"private-prompt"}`, "usage_limit_exceeded", false, true, backendcapacity.ErrorTypeUsageLimit},
		{"unknown code", "error", `{"error":{"codexErrorInfo":"private-prompt","message":"private-prompt"}}`, "other", false, false, ""},
		{"retry", "error", `{"error":{"codexErrorInfo":"usageLimitExceeded"},"willRetry":true}`, "", true, false, ""},
		{"other turn", "turn/completed", `{"threadId":"thread-1","turn":{"id":"stale-turn","status":"failed","error":{"codexErrorInfo":"usageLimitExceeded"}}}`, "", true, false, ""},
		{"other thread", "turn/completed", `{"threadId":"other","turn":{"status":"failed","error":{"codexErrorInfo":"usageLimitExceeded"}}}`, "", true, false, ""},
	} {
		for _, streaming := range []bool{false, true} {
			if streaming && (tt.ignored || tt.code == "other" || tt.code == "") {
				continue
			}
			t.Run(tt.name+"/stream="+strconv.FormatBool(streaming), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					transport := newBlockingAppServerTransport([]Message{{Method: tt.method, Params: json.RawMessage(tt.params)}})
					if tt.name == "other turn" {
						transport.received = append([]Message{{Method: "turn/started", Params: json.RawMessage(`{"threadId":"thread-1","turn":{"id":"turn-1"}}`)}}, transport.received...)
					}
					if tt.ignored {
						transport.received = append(transport.received, Message{ID: requestID(turnStartRequestID), Result: json.RawMessage(`{"turn":{"id":"turn-1"}}`)})
					}
					server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Minute))
					if err != nil {
						t.Fatal(err)
					}
					started := time.Now()
					observe := func(update Update) error {
						if strings.Contains(string(update.Payload), "private-prompt") {
							t.Error("private rejection emitted")
						}
						return nil
					}
					if streaming {
						lifetime := sessiontimeout.Start(t.Context(), 0, time.Minute, nil)
						defer lifetime.Close()
						_, err = server.streamTurn(t.Context(), lifetime, transport, "thread-1", "turn-1", nil, nil, observe)
					} else {
						_, err = server.startTurn(t.Context(), transport, turnStartRequestID, RunTurnRequest{}, "thread-1", nil, observe)
					}
					if tt.ignored {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					var failed *TurnFailedError
					if !errors.As(err, &failed) || time.Since(started) != 0 {
						t.Fatalf("rejection = %v after %s; want prompt typed failure", err, time.Since(started))
					}
					failure := failed.NativeTerminalFailure()
					if tt.code == "" {
						if failure.ProviderCode != "" || failure.ErrorClass == "provider_refusal" {
							t.Fatalf("untyped failure wrongly marked provider_refusal = %+v", failure)
						}
					} else if failure.ProviderCode != tt.code || failure.ErrorClass != "provider_refusal" || failure.Attribution != "instance" {
						t.Fatalf("failure = %+v", failure)
					}
					details, ok := ClassifyCapacityError(err, nil, time.Now())
					if ok != tt.wantCapacity {
						t.Fatalf("capacity = %+v, %v; want %v", details, ok, tt.wantCapacity)
					}
					if tt.wantCapacity && (details.Kind != tt.code || details.Type != tt.wantCapacityType) {
						t.Fatalf("capacity = %+v, want kind=%q type=%q", details, tt.code, tt.wantCapacityType)
					}
					raw, _ := json.Marshal(failure)
					if strings.Contains(err.Error()+details.Trigger+string(raw)+failed.BackendErrorMessage()+failed.BackendErrorBody(), "private-prompt") {
						t.Fatal("private rejection retained")
					}
				})
			})
		}
	}
}

func TestAppServerTurnStartedAcknowledgesStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newBlockingAppServerTransport([]Message{
			notificationMessage(t, "turn/started", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"inProgress"}}`),
		})
		server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		turn, err := server.startTurn(t.Context(), transport, turnStartRequestID, RunTurnRequest{}, "thread-1", nil, nil)
		if err != nil || turn.ID != "turn-1" || !turn.StartedEmitted || time.Since(started) != 0 {
			t.Fatalf("start = %+v, %v after %s", turn, err, time.Since(started))
		}
	})
}

func TestAppServerLateStartResponseDoesNotAcknowledgeNextTurn(t *testing.T) {
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/test"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
		notificationMessage(t, "turn/started", `{"threadId":"thread-1","turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		responseMessage(t, 10, `{"turn":{"id":"turn-2"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-2","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	result, err := server.RunTurn(t.Context(), RunTurnRequest{Model: "example-model", FinalPrompt: func() string { return "Finish" }}, nil)
	if err != nil || result.TurnID != "turn-2" {
		t.Fatalf("final turn = %+v, %v", result, err)
	}
}

func TestAppServerResponseDeadlineSurvivesNotifications(t *testing.T) {
	t.Parallel()
	for _, requestID := range []int{initializeRequestID, threadStartRequestID, threadResumeRequestID, turnStartRequestID} {
		t.Run(requestName(requestID), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				transport := &notifyingStartupTransport{requestID: requestID}
				server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(3*time.Second))
				if err != nil {
					t.Fatal(err)
				}
				startedAt := time.Now()
				_, err = server.awaitResponse(t.Context(), transport, requestID, "", nil, nil, nil)
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(startedAt) != 3*time.Second {
					t.Fatalf("response wait = %v after %s, want deadline after 3s", err, time.Since(startedAt))
				}
			})
		})
	}
}

type notifyingStartupTransport struct {
	fakeAppServerTransport
	requestID int
	messages  int
}

func (t *notifyingStartupTransport) Receive(ctx context.Context) (Message, error) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Message{}, ctx.Err()
	case <-timer.C:
		t.messages++
		if t.messages == 10 {
			return Message{ID: requestID(t.requestID), Result: json.RawMessage(`{}`)}, nil
		}
		return Message{Method: "private/notification", Params: json.RawMessage(`{"private":"payload"}`)}, nil
	}
}

func TestAppServerStartupFailuresIdentifyStageAndDeadline(t *testing.T) {
	t.Parallel()

	const deadline = 5 * time.Millisecond
	tests := []struct {
		name  string
		stage string
		run   func(*AppServer, Transport) error
	}{
		{name: "initialize", stage: "initialize", run: func(server *AppServer, transport Transport) error {
			return server.initialize(t.Context(), transport, nil)
		}},
		{name: "thread start", stage: "thread/start", run: func(server *AppServer, transport Transport) error {
			_, _, err := server.startThread(t.Context(), transport, RunTurnRequest{}, nil)
			return err
		}},
		{name: "thread resume", stage: "thread/resume", run: func(server *AppServer, transport Transport) error {
			_, _, err := server.resumeThread(t.Context(), transport, RunTurnRequest{}, "thread-1", nil)
			return err
		}},
		{name: "turn start", stage: "turn/start", run: func(server *AppServer, transport Transport) error {
			_, err := server.startTurn(t.Context(), transport, turnStartRequestID, RunTurnRequest{}, "thread-1", nil, nil)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport := newBlockingAppServerTransport(nil)
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(deadline))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			factory := newControlledTimeoutFactory()
			server.timeoutContext = factory.context
			now := time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)
			server.now = func() time.Time {
				current := now
				now = now.Add(deadline)
				return current
			}
			err = runWithTimeoutExpiration(t, factory, deadline, nil, func() error {
				return tt.run(server, transport)
			})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("startup error = %v, want deadline exceeded", err)
			}
			evidence, ok := startupEvidence(err)
			if !ok {
				t.Fatalf("startup evidence missing from %v", err)
			}
			if evidence.Stage != tt.stage || evidence.DeadlineMS != deadline.Milliseconds() || evidence.ElapsedMS < 1 {
				t.Fatalf("startup evidence = %#v, want stage %q and deadline %s", evidence, tt.stage, deadline)
			}
			details, ok := ClassifyCapacityError(err, nil, time.Now())
			if !ok || details.Kind != backendcapacity.StartupTimeoutKind || details.Startup == nil || details.Startup.Stage != tt.stage {
				t.Fatalf("capacity details = %#v, want exact startup stage", details)
			}
		})
	}
}

func TestAppServerUpdateHandlerFailureIsNotStartupFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		response Message
		run      func(*AppServer, Transport, UpdateHandler) error
	}{
		{
			name:     "thread start",
			response: responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-1"}}`),
			run: func(server *AppServer, transport Transport, onUpdate UpdateHandler) error {
				_, _, err := server.startThread(t.Context(), transport, RunTurnRequest{}, onUpdate)
				return err
			},
		},
		{
			name:     "thread resume",
			response: rolloutResponseMessage(t, threadResumeRequestID, `{"thread":{"id":"thread-1"}}`, nil),
			run: func(server *AppServer, transport Transport, onUpdate UpdateHandler) error {
				_, _, err := server.resumeThread(t.Context(), transport, RunTurnRequest{}, "thread-1", onUpdate)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport := newFakeAppServerTransport([]Message{tt.response})
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			err = tt.run(server, transport, func(Update) error { return context.DeadlineExceeded })
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("startup call error = %v, want update handler deadline", err)
			}
			if _, ok := startupEvidence(err); ok {
				t.Fatalf("startup evidence present on update handler error %v", err)
			}
			if details, ok := ClassifyCapacityError(err, nil, time.Now()); ok && details.Kind == backendcapacity.StartupTimeoutKind {
				t.Fatalf("update handler error classified as startup timeout: %#v", details)
			}
		})
	}
}

func TestAppServerStartupFailureRetainsProcessReadinessAndExit(t *testing.T) {
	t.Parallel()

	startedAt := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	transport := &startupEvidenceTransport{
		blockingAppServerTransport: newBlockingAppServerTransport([]Message{
			responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
		}),
		evidence: backendcapacity.StartupProcessEvidence{StartedAt: &startedAt},
	}
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(5*time.Millisecond))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}
	factory := newControlledTimeoutFactory()
	server.timeoutContext = factory.context
	now := startedAt
	server.now = func() time.Time {
		current := now
		now = now.Add(5 * time.Millisecond)
		return current
	}

	err = runWithTimeoutExpiration(t, factory, 5*time.Millisecond, nil, func() error {
		_, runErr := server.RunTurn(t.Context(), RunTurnRequest{}, nil)
		return runErr
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunTurn() error = %v, want deadline exceeded", err)
	}
	evidence, ok := startupEvidence(err)
	if !ok || evidence.Stage != "thread/start" {
		t.Fatalf("startup evidence = %#v, %v", evidence, ok)
	}
	if !evidence.Process.Ready || evidence.Process.ReadyAt == nil || !evidence.Process.ExitObserved || evidence.Process.ExitedAt == nil || evidence.Process.ExitStatus != "closed after startup failure" {
		t.Fatalf("process evidence = %#v, want ready and exit observations", evidence.Process)
	}
	if evidence.BeforeCleanup == nil || !evidence.BeforeCleanup.Ready || evidence.BeforeCleanup.ExitObserved {
		t.Fatalf("before cleanup = %+v, want initialized process without an observed exit", evidence.BeforeCleanup)
	}
}

func TestAppServerRunTurnStartsLifecycleAndStreamsUpdates(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1"},"model":"gpt-5-codex-resolved","modelProvider":"openai","reasoningEffort":"xhigh","serviceTier":"priority"}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "item/agentMessage/delta", `{
			"threadId":"thread-1",
			"turnId":"turn-1",
			"itemId":"item-1",
			"delta":"hello"
		}`),
		notificationMessage(t, "thread/tokenUsage/updated", `{
			"threadId":"thread-1",
			"turnId":"turn-1",
			"tokenUsage":{
				"total":{
					"inputTokens":20,
					"cachedInputTokens":5,
					"outputTokens":7,
					"reasoningOutputTokens":3,
					"totalTokens":27
				},
				"last":{
					"inputTokens":2,
					"cachedInputTokens":1,
					"outputTokens":3,
					"reasoningOutputTokens":1,
					"totalTokens":5
				},
				"modelContextWindow":200000
			}
		}`),
		notificationMessage(t, "account/rateLimits/updated", `{
			"rateLimits":{
				"limitId":"codex-primary",
				"limitName":"Codex primary",
				"primary":{
					"usedPercent":12.5,
					"windowDurationMins":300,
					"resetsAt":1780000000
				},
				"secondary":null,
				"credits":{
					"hasCredits":true,
					"unlimited":false,
					"balance":"7.25"
				},
				"planType":null,
				"rateLimitReachedType":null
			}
		}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	transport.processIdentity = "4242"
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithClientInfo(ClientInfo{
			Name:    "detent-test",
			Title:   "Detent Test",
			Version: "0.1.0",
		}),
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	result, err := server.RunTurn(context.Background(), RunTurnRequest{
		Workspace:         "/tmp/detent-workspace",
		Prompt:            "Ship issue #18",
		ApprovalPolicy:    json.RawMessage(`"never"`),
		ThreadSandbox:     "workspace-write",
		TurnSandboxPolicy: json.RawMessage(`{"type":"workspaceWrite","networkAccess":true}`),
		ModelProvider:     "local_ollama",
		ServiceTier:       "priority",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}

	if result.ThreadID != "thread-1" || result.TurnID != "turn-1" || result.SessionID != "thread-1-turn-1" {
		t.Fatalf("RunTurn() result = %#v", result)
	}

	sent := transport.sentMessages()
	if len(sent) != 4 {
		t.Fatalf("sent messages = %d, want 4", len(sent))
	}

	assertRequest(t, sent[0], 1, "initialize")
	assertJSONContains(t, sent[0].Params, "clientInfo.name", "detent-test")
	assertJSONContains(t, sent[0].Params, "capabilities.experimentalApi", true)

	if sent[1].Method != "initialized" || len(sent[1].ID) != 0 {
		t.Fatalf("sent[1] = %#v, want initialized notification", sent[1])
	}

	assertRequest(t, sent[2], 2, "thread/start")
	assertJSONContains(t, sent[2].Params, "cwd", "/tmp/detent-workspace")
	assertJSONContains(t, sent[2].Params, "approvalPolicy", "never")
	assertJSONContains(t, sent[2].Params, "sandbox", "workspace-write")
	assertJSONContains(t, sent[2].Params, "modelProvider", "local_ollama")
	assertJSONContains(t, sent[2].Params, "serviceTier", "priority")

	assertRequest(t, sent[3], 3, "turn/start")
	assertJSONContains(t, sent[3].Params, "threadId", "thread-1")
	assertJSONContains(t, sent[3].Params, "input.0.type", "text")
	assertJSONContains(t, sent[3].Params, "input.0.text", "Ship issue #18")
	assertJSONContains(t, sent[3].Params, "cwd", "/tmp/detent-workspace")
	assertJSONContains(t, sent[3].Params, "approvalPolicy", "never")
	assertJSONContains(t, sent[3].Params, "sandboxPolicy.type", "workspaceWrite")
	assertJSONContains(t, sent[3].Params, "serviceTier", "priority")

	if len(updates) != 7 {
		t.Fatalf("updates = %d, want 7: %#v", len(updates), updates)
	}
	if updates[0].Type != UpdateProcessStarted || updates[0].ProcessIdentity != "4242" {
		t.Fatalf("updates[0] = %#v, want process identity", updates[0])
	}
	if updates[1].Type != UpdateRuntimeIdentity || updates[1].RuntimeIdentity.Provider.Value != "openai" || updates[1].RuntimeIdentity.ReasoningEffort.Value != "xhigh" || updates[1].RuntimeIdentity.ServiceTier.Value != "priority" {
		t.Fatalf("updates[1] = %#v, want runtime identity", updates[1])
	}
	if updates[2].Type != UpdateTurnStarted || updates[2].ThreadID != "thread-1" || updates[2].TurnID != "turn-1" || updates[2].Model != "gpt-5-codex-resolved" {
		t.Fatalf("updates[2] = %#v, want turn started", updates[2])
	}
	if updates[3].Type != UpdateAgentMessageDelta || updates[3].Delta != "hello" {
		t.Fatalf("updates[3] = %#v, want agent message delta", updates[3])
	}
	if updates[4].Type != UpdateTokenUsage || updates[4].Tokens.TotalTokens != 27 {
		t.Fatalf("updates[4] = %#v, want cumulative token usage total 27", updates[4])
	}
	if updates[4].Tokens.CachedInputTokens != 5 || updates[4].Tokens.ReasoningOutputTokens != 3 {
		t.Fatalf("updates[4].Tokens = %#v", updates[4].Tokens)
	}
	if updates[4].Tokens.Last == nil || updates[4].Tokens.Last.TotalTokens != 5 || updates[4].Tokens.Last.CachedInputTokens != 1 {
		t.Fatalf("updates[4].Tokens.Last = %#v, want last-call token usage", updates[4].Tokens.Last)
	}
	if updates[4].Tokens.ModelContextWindow == nil || *updates[4].Tokens.ModelContextWindow != 200000 {
		t.Fatalf("updates[4].Tokens.ModelContextWindow = %#v", updates[4].Tokens.ModelContextWindow)
	}
	if updates[5].Type != UpdateRateLimits || updates[5].RateLimits == nil {
		t.Fatalf("updates[5] = %#v, want rate limits", updates[5])
	}
	if updates[5].RateLimits.LimitID != "codex-primary" || updates[5].RateLimits.Primary == nil {
		t.Fatalf("updates[5].RateLimits = %#v", updates[5].RateLimits)
	}
	if updates[5].RateLimits.Primary.UsedPercent != 12.5 {
		t.Fatalf("Primary.UsedPercent = %f, want 12.5", updates[5].RateLimits.Primary.UsedPercent)
	}
	if updates[6].Type != UpdateTurnCompleted || updates[6].TurnID != "turn-1" {
		t.Fatalf("updates[6] = %#v, want turn completed", updates[6])
	}
}

func TestUpdateFromMessagePreservesCumulativeAndLastTokenUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		tokenUsage string
		want       TokenUsage
		wantLast   *TokenUsageBreakdown
	}{
		{
			name: "last turn available",
			tokenUsage: `{
				"total":{"inputTokens":20,"cachedInputTokens":5,"outputTokens":7,"reasoningOutputTokens":3,"totalTokens":27},
				"last":{"inputTokens":2,"cachedInputTokens":1,"outputTokens":3,"reasoningOutputTokens":1,"totalTokens":5},
				"modelContextWindow":200000
			}`,
			want: TokenUsage{
				InputTokens:           20,
				CachedInputTokens:     5,
				OutputTokens:          7,
				ReasoningOutputTokens: 3,
				TotalTokens:           27,
			},
			wantLast: &TokenUsageBreakdown{
				InputTokens:           2,
				CachedInputTokens:     1,
				OutputTokens:          3,
				ReasoningOutputTokens: 1,
				TotalTokens:           5,
			},
		},
		{
			name: "legacy total fallback",
			tokenUsage: `{
				"total":{"inputTokens":20,"cachedInputTokens":5,"outputTokens":7,"reasoningOutputTokens":3,"totalTokens":27},
				"modelContextWindow":200000
			}`,
			want: TokenUsage{
				InputTokens:           20,
				CachedInputTokens:     5,
				OutputTokens:          7,
				ReasoningOutputTokens: 3,
				TotalTokens:           27,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			message := notificationMessage(t, "thread/tokenUsage/updated", `{
				"threadId":"thread-resumed",
				"turnId":"turn-new",
				"tokenUsage":`+tt.tokenUsage+`
			}`)
			update, ok, err := updateFromMessage(message)
			if err != nil {
				t.Fatalf("updateFromMessage() error = %v", err)
			}
			if !ok {
				t.Fatal("updateFromMessage() ok = false, want true")
			}
			if update.Tokens.InputTokens != tt.want.InputTokens ||
				update.Tokens.CachedInputTokens != tt.want.CachedInputTokens ||
				update.Tokens.OutputTokens != tt.want.OutputTokens ||
				update.Tokens.ReasoningOutputTokens != tt.want.ReasoningOutputTokens ||
				update.Tokens.TotalTokens != tt.want.TotalTokens {
				t.Fatalf("Tokens = %#v, want %#v", update.Tokens, tt.want)
			}
			if !reflect.DeepEqual(update.Tokens.Last, tt.wantLast) {
				t.Fatalf("Tokens.Last = %#v, want %#v", update.Tokens.Last, tt.wantLast)
			}
			if update.Tokens.ModelContextWindow == nil || *update.Tokens.ModelContextWindow != 200000 {
				t.Fatalf("ModelContextWindow = %#v, want 200000", update.Tokens.ModelContextWindow)
			}
		})
	}
}

func TestAppServerCheckHealthCompletesInitializeHandshake(t *testing.T) {
	t.Parallel()
	for _, slow := range []bool{false, true} {
		t.Run(strconv.FormatBool(slow), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &notifyingStartupTransport{requestID: initializeRequestID}
				var connection Transport = transport
				if !slow {
					transport.fakeAppServerTransport = *newFakeAppServerTransport([]Message{responseMessage(t, initializeRequestID, `{}`)})
					connection = &transport.fakeAppServerTransport
				}
				server, err := NewAppServer(staticTransportFactory{transport: connection})
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				if err := server.CheckHealth(t.Context()); err != nil {
					t.Fatalf("CheckHealth() error = %v", err)
				}
				if !slow && !time.Now().Equal(started) {
					t.Fatal("fast initialization was delayed")
				}
				sent := transport.sentMessages()
				if len(sent) != 2 || sent[0].Method != "initialize" || sent[1].Method != "initialized" {
					t.Fatalf("sent messages = %#v, want initialize handshake", sent)
				}
			})
		})
	}
}

func TestAppServerAccountReadsResolvedAuthentication(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		response         string
		want             Account
		wantSubscription bool
	}{
		{
			name:             "flat ChatGPT plan is subscription based",
			response:         `{"account":{"type":"chatgpt","email":"operator@example.com","planType":"pro"},"requiresOpenaiAuth":true}`,
			want:             Account{Type: "chatgpt", PlanType: "pro", Email: "operator@example.com", RequiresOpenAIAuth: true},
			wantSubscription: true,
		},
		{
			name:     "API key is metered",
			response: `{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}`,
			want:     Account{Type: "apiKey", RequiresOpenAIAuth: true},
		},
		{
			name:     "usage based ChatGPT plan is metered",
			response: `{"account":{"type":"chatgpt","email":"operator@example.com","planType":"self_serve_business_usage_based"},"requiresOpenaiAuth":true}`,
			want:     Account{Type: "chatgpt", PlanType: "self_serve_business_usage_based", Email: "operator@example.com", RequiresOpenAIAuth: true},
		},
		{
			name:             "token shaped email is redacted from account label",
			response:         `{"account":{"type":"chatgpt","email":"sk-proj-synthetic-credential-marker","planType":"pro"},"requiresOpenaiAuth":true}`,
			want:             Account{Type: "chatgpt", PlanType: "pro", Email: "", RequiresOpenAIAuth: true},
			wantSubscription: true,
		},
		{
			name:             "bearer token email is redacted from account label",
			response:         `{"account":{"type":"chatgpt","email":"Bearer sk-proj-synthetic-credential-marker","planType":"pro"},"requiresOpenaiAuth":true}`,
			want:             Account{Type: "chatgpt", PlanType: "pro", Email: "", RequiresOpenAIAuth: true},
			wantSubscription: true,
		},
		{
			name:             "display name email is redacted from account label",
			response:         `{"account":{"type":"chatgpt","email":"Operator <operator@example.com>","planType":"pro"},"requiresOpenaiAuth":true}`,
			want:             Account{Type: "chatgpt", PlanType: "pro", Email: "", RequiresOpenAIAuth: true},
			wantSubscription: true,
		},
	}

	const syntheticSecret = "sk-proj-synthetic-credential-marker"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			transport := newFakeAppServerTransport([]Message{
				responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
				responseMessage(t, accountReadRequestID, tt.response),
			})
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			account, err := server.Account(t.Context())
			if err != nil {
				t.Fatalf("Account() error = %v", err)
			}
			if account != tt.want || account.SubscriptionBased() != tt.wantSubscription {
				t.Fatalf("Account() = %#v, subscription=%t; want %#v, subscription=%t", account, account.SubscriptionBased(), tt.want, tt.wantSubscription)
			}
			report := providercapacity.Report{
				Provider:     "openai",
				Backend:      "codex",
				AccountAlias: "runner",
				AccountLabel: account.Email,
				AccountState: account.AccountState(),
				Billing:      account.BillingBasis(),
				Models:       []string{"gpt-6"},
				Availability: "unknown",
				ObservedAt:   time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC),
			}
			if err := providercapacity.Validate([]providercapacity.Report{report}); err != nil {
				t.Fatalf("Validate(report) = %v", err)
			}
			payload, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(payload), syntheticSecret) {
				t.Fatalf("serialized report leaked credential marker: %s", payload)
			}
			if tt.want.Email != "" && !strings.Contains(string(payload), tt.want.Email) {
				t.Fatalf("serialized report omitted valid email %q: %s", tt.want.Email, payload)
			}
			sent := transport.sentMessages()
			if len(sent) != 3 || sent[2].Method != "account/read" {
				t.Fatalf("sent messages = %#v, want initialize, initialized, account/read", sent)
			}
		})
	}
}

func TestAppServerReadsCapacityWithoutStartingTurn(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		response    string
		account     string
		available   bool
		exhausted   bool
		failed      bool
		code        int
		accountID   string
		unsupported bool
	}{
		{name: "legacy available", response: `{"rateLimits":{"limitId":"codex","primary":{"usedPercent":20}}}`, available: true},
		{name: "resolved account", response: `{"accountId":"account-one","ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","primary":{"usedPercent":20}}}`, available: true, accountID: "account-one"},
		{name: "exhausted until next week", response: `{"rateLimits":{"limitId":"codex","rateLimitReachedType":"primary","primary":{"usedPercent":100,"resetsAt":2000000000}}}`, available: true},
		{name: "explicit permission restored", response: `{"ordinaryUsageAllowed":true,"rateLimits":{"primary":{"usedPercent":100}}}`, available: true},
		{name: "provider restricts usage", response: `{"ordinaryUsageAllowed":false,"rateLimits":{"primary":{"usedPercent":0}}}`, available: true},
		{name: "permission unknown", response: `{"ordinaryUsageAllowed":null,"rateLimits":{"primary":{"usedPercent":0}}}`, available: true},
		{name: "missing status", response: `{}`},
		{name: "other metered bucket", response: `{"rateLimits":{"limitId":"codex_other","primary":{"usedPercent":0}}}`},
		{name: "multi bucket selects codex", response: `{"rateLimits":{"limitId":"codex_other","primary":{"usedPercent":0}},"rateLimitsByLimitId":{"codex":{"rateLimitReachedType":"primary","primary":{"usedPercent":100}}}}`, available: true},
		{name: "invalid permission", response: `{"ordinaryUsageAllowed":"yes"}`},
		{name: "malformed response", response: `[]`, failed: true},
		{name: "status unsupported", code: methodNotFoundCode, failed: true, unsupported: true},
		{name: "status request fails", code: -32000, failed: true},
		{name: "API key account", account: `{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}`, failed: true, unsupported: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			account := tt.account
			if account == "" {
				account = `{"account":{"type":"chatgpt","email":"operator@example.com","planType":"pro"},"requiresOpenaiAuth":true}`
			}
			responses := []Message{
				responseMessage(t, initializeRequestID, `{}`),
				responseMessage(t, accountReadRequestID, account),
			}
			if tt.response != "" {
				responses = append(responses, responseMessage(t, rateLimitsReadRequestID, tt.response))
			}
			if tt.code != 0 {
				responses = append(responses, errorResponseMessage(t, rateLimitsReadRequestID, tt.code, "status unavailable"))
			}
			transport := newFakeAppServerTransport(responses)
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			observation, err := server.ReadCapacity(t.Context())
			if errors.Is(err, runner.ErrCapacityReadUnsupported) != tt.unsupported {
				t.Fatalf("unsupported read = %v, want %v", err, tt.unsupported)
			}
			if observation.AccountID != tt.accountID {
				t.Fatalf("account ID = %q, want %q", observation.AccountID, tt.accountID)
			}
			wantLabel := "operator@example.com"
			wantBilling := "subscription"
			if tt.account != "" {
				wantLabel = ""
				wantBilling = "api_key"
			}
			if observation.AccountLabel != wantLabel || observation.Billing != wantBilling {
				t.Fatalf("account label/billing = (%q, %q), want (%q, %q)", observation.AccountLabel, observation.Billing, wantLabel, wantBilling)
			}
			if (err != nil) != tt.failed || observation.Status.Available != tt.available || observation.Status.Exhausted != tt.exhausted {
				t.Fatalf("ReadCapacity() = %#v, %v", observation, err)
			}
			wantMethods := []string{"initialize", "initialized", "account/read"}
			if tt.account == "" {
				wantMethods = append(wantMethods, "account/rateLimits/read")
			}
			sent := transport.sentMessages()
			if len(sent) != len(wantMethods) {
				t.Fatalf("sent messages = %#v", sent)
			}
			for i, method := range wantMethods {
				if sent[i].Method != method {
					t.Fatalf("method = %q, want %q", sent[i].Method, method)
				}
			}
		})
	}
}

func TestAppServerRunTurnRequiresSubscriptionAuthenticationInSameTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		account      string
		responses    []Message
		wantErr      error
		wantAuthMode string
		wantMethods  []string
	}{
		{
			name:    "ChatGPT subscription continues to review",
			account: `{"account":{"type":"chatgpt","planType":"pro"},"requiresOpenaiAuth":true}`,
			responses: []Message{
				responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-audit"}}`),
				responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-audit"}}`),
				notificationMessage(t, "turn/completed", `{"threadId":"thread-audit","turn":{"id":"turn-audit","status":"completed"}}`),
			},
			wantAuthMode: AuthenticationModeChatGPTSubscription,
			wantMethods:  []string{"initialize", "initialized", "account/read", "thread/start", "turn/start"},
		},
		{
			name:        "API key stops before thread start",
			account:     `{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}`,
			wantErr:     ErrSubscriptionAuthRequired,
			wantMethods: []string{"initialize", "initialized", "account/read"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			messages := []Message{
				responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
				responseMessage(t, accountReadRequestID, tt.account),
			}
			messages = append(messages, tt.responses...)
			transport := newFakeAppServerTransport(messages)
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			result, err := server.RunTurn(t.Context(), RunTurnRequest{
				Workspace:               t.TempDir(),
				Prompt:                  "Audit the supplied diff.",
				Model:                   "gpt-test",
				RequireSubscriptionAuth: true,
			}, nil)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("RunTurn() error = %v, want %v", err, tt.wantErr)
			}
			if result.AuthenticationMode != tt.wantAuthMode {
				t.Fatalf("AuthenticationMode = %q, want %q", result.AuthenticationMode, tt.wantAuthMode)
			}
			sent := transport.sentMessages()
			methods := make([]string, 0, len(sent))
			for _, message := range sent {
				methods = append(methods, message.Method)
			}
			if !reflect.DeepEqual(methods, tt.wantMethods) {
				t.Fatalf("sent methods = %#v, want %#v", methods, tt.wantMethods)
			}
		})
	}
}

func TestAppServerPreservesToolFailure(t *testing.T) {
	for _, test := range []struct {
		name                                                      string
		failed, followup, blocking, hang, stall, parent, stubborn bool
		capacity                                                  string
	}{
		{name: "recovered refusal then success"},
		{name: "recovered refusal then failed completion", failed: true},
		{name: "recovered refusal then startup EOF", followup: true, capacity: backendcapacity.StartupFailureKind},
		{name: "recovered refusal then startup deadline", followup: true, blocking: true, capacity: backendcapacity.StartupTimeoutKind},
		{name: "unresolved tool at deadline", blocking: true, hang: true},
		{name: "unresolved tool at parent deadline", blocking: true, hang: true, parent: true},
		{name: "recovered refusal then stream stall", blocking: true, stall: true},
		{name: "unresolved tool at turn deadline", blocking: true, stall: true, hang: true},
		{name: "tool exceeds retirement bound", blocking: true, stall: true, hang: true, stubborn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := []Message{
					responseMessage(t, 1, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
					responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
					serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-1","turnId":"turn-1","tool":"get_change","arguments":{}}`),
				}
				if !test.hang && !test.stall {
					status := "completed"
					if test.failed {
						status = "failed"
					}
					messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"`+status+`"}}`))
				}
				var transport Transport = newFakeAppServerTransport(messages)
				if test.blocking {
					transport = newBlockingAppServerTransport(messages)
				}
				turnTimeout := time.Minute
				if test.hang && test.stall {
					turnTimeout = time.Hour
				}
				server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(turnTimeout))
				if err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				defer func() {
					close(release)
					synctest.Wait()
				}()
				request := RunTurnRequest{Model: "example-model", ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
					if test.hang {
						<-ctx.Done()
						if test.stubborn {
							select {
							case <-release:
							case <-time.After(toolRetirementTimeout + time.Second):
							}
						}
						return DynamicToolResult{}, ctx.Err()
					}
					return DynamicToolResult{}, &operatortool.RequestError{Code: "invalid_request", Message: "private refusal"}
				}}
				if test.stall {
					request.StallTimeout = time.Second
				}
				if test.followup {
					request.FinalPrompt = func() string { return "Finish" }
				}
				callCtx := t.Context()
				if test.parent {
					var cancel context.CancelFunc
					callCtx, cancel = context.WithTimeout(callCtx, time.Second)
					defer cancel()
				}
				_, err = server.RunTurn(callCtx, request, nil)
				if test.hang && test.stall {
					var deadline *sessiontimeout.Error
					if !errors.As(err, &deadline) || deadline.Kind != sessiontimeout.CommandDeadline || deadline.Limit != turnTimeout {
						t.Fatalf("tool deadline = %v, want command deadline after %s", err, turnTimeout)
					}
				}
				if test.stubborn {
					if !errors.Is(err, runner.ErrWorkerProcessReap) {
						t.Fatalf("unretired tool error = %v", err)
					}
					return
				}
				var tool *ToolError
				if errors.As(err, &tool) != test.hang {
					t.Fatalf("tool cause = %v, want %t: %v", tool, test.hang, err)
				}
				details, capacity := ClassifyCapacityError(err, nil, time.Now())
				if capacity != (test.capacity != "") || details.Kind != test.capacity {
					t.Fatalf("capacity = %+v, %v; want %s", details, capacity, test.capacity)
				}
				if test.hang {
					failure := tool.NativeTerminalFailure().Public()
					if !errors.Is(err, context.DeadlineExceeded) || failure.ErrorClass != "tool_error" || failure.Attribution != "instance" {
						t.Fatalf("unresolved failure = %+v, %v", failure, err)
					}
				} else if test.stall {
					if !errors.Is(err, ErrStreamStalled) {
						t.Fatalf("lost stream stall: %v", err)
					}
				} else if test.followup {
					cause := error(io.EOF)
					if test.blocking {
						cause = context.DeadlineExceeded
					}
					if !errors.Is(err, cause) {
						t.Fatalf("lost primary cause: %v", err)
					}
				} else if test.failed {
					var provider *TurnFailedError
					if !errors.As(err, &provider) {
						t.Fatalf("lost provider cause: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if err != nil && strings.Contains(err.Error(), "private") {
					t.Fatalf("private refusal retained: %v", err)
				}
			})
		})
	}
}

func TestAppServerDynamicToolIdleLifetime(t *testing.T) {
	const idle = 5 * time.Minute
	for _, test := range []struct {
		name        string
		completes   bool
		followup    bool
		turnTimeout time.Duration
	}{
		{name: "provider completes after tool returns", completes: true, turnTimeout: time.Hour},
		{name: "idle timer resumes after tool returns", turnTimeout: time.Hour},
		{name: "a new turn can reuse an earlier RPC ID", completes: true, followup: true, turnTimeout: time.Hour},
		{name: "unbounded turn completes after tool exceeds idle", completes: true, turnTimeout: 0},
		{name: "unbounded turn resumes idle after tool returns", turnTimeout: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := []Message{
					responseMessage(t, 1, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
					responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
					serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-1","turnId":"turn-1","tool":"detent_run_validation","arguments":{}}`),
				}
				activeTurnID := "turn-1"
				if test.followup {
					activeTurnID = "turn-2"
					messages = append(messages,
						notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
						responseMessage(t, finalTurnStartRequestID, `{"turn":{"id":"turn-2"}}`),
						serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-1","turnId":"turn-2","tool":"detent_run_validation","arguments":{}}`))
				}
				if test.completes {
					messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"`+activeTurnID+`","status":"completed"}}`))
				}
				transport := newBlockingAppServerTransport(messages)
				server, err := NewAppServer(&terminalTransportPair{transports: []Transport{transport}}, WithTurnTimeout(test.turnTimeout))
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				toolDuration := idle + time.Minute
				handled := 0
				request := RunTurnRequest{
					Model:        "example-model",
					StallTimeout: idle,
					ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
						handled++
						if test.followup && handled == 1 {
							return DynamicToolResult{Success: true}, nil
						}
						timer := time.NewTimer(toolDuration)
						defer timer.Stop()
						select {
						case <-ctx.Done():
							return DynamicToolResult{}, ctx.Err()
						case <-timer.C:
							return DynamicToolResult{Content: "passed", Success: true}, nil
						}
					},
				}
				if test.followup {
					request.FinalPrompt = func() string { return "Finish" }
				}
				result, err := server.RunTurn(t.Context(), request, nil)
				if test.completes {
					if err != nil || result.TurnID != activeTurnID || time.Since(started) != toolDuration {
						t.Fatalf("turn = %q, %v after %s, want %q to complete after %s", result.TurnID, err, time.Since(started), activeTurnID, toolDuration)
					}
				} else if !errors.Is(err, ErrStreamStalled) || time.Since(started) != toolDuration+idle {
					t.Fatalf("turn ended after %s with %v, want idle after %s", time.Since(started), err, toolDuration+idle)
				}
			})
		})
	}
}

func TestAppServerUnownedToolDoesNotAffectActiveTurn(t *testing.T) {
	const idle = 5 * time.Minute
	for _, test := range []struct {
		name      string
		threadID  string
		turnID    string
		followup  bool
		crosses   bool
		replay    bool
		beforeAck bool
	}{
		{name: "previous turn cannot stop idle", threadID: "thread-1", turnID: "turn-1", followup: true},
		{name: "tool still running from the previous turn cannot stop idle", threadID: "thread-1", turnID: "turn-1", followup: true, crosses: true},
		{name: "another thread cannot stop idle", threadID: "thread-2", turnID: "turn-1"},
		{name: "replay cannot stop idle", threadID: "thread-1", turnID: "turn-1", replay: true},
		{name: "replay of a call answered before startup cannot stop idle", threadID: "thread-1", turnID: "turn-1", replay: true, beforeAck: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := []Message{
					responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-1"}}`),
				}
				ack := responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-1"}}`)
				if !test.beforeAck {
					messages = append(messages, ack)
				}
				call := serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"`+test.threadID+`","turnId":"`+test.turnID+`","tool":"detent_run_validation","arguments":{}}`)
				if test.crosses {
					messages = append(messages, call)
				}
				if test.followup {
					messages = append(messages,
						notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
						responseMessage(t, finalTurnStartRequestID, `{"turn":{"id":"turn-2"}}`))
				}
				if test.replay {
					call.ID = json.RawMessage(`"review-call"`)
					messages = append(messages, call, notificationMessage(t, "item/agentMessage/delta", `{"threadId":"thread-1","turnId":"turn-1","itemId":"answer","delta":"ready"}`))
					call.ID = json.RawMessage(`"review-\u0063all"`)
					if test.beforeAck {
						messages = append(messages, ack)
					}
				}
				if !test.crosses {
					messages = append(messages, call)
				}
				transport := newBlockingAppServerTransport(messages)
				transport.allowPendingTools = test.crosses
				server, err := NewAppServer(&terminalTransportPair{transports: []Transport{transport}}, WithTurnTimeout(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				handled := 0
				request := RunTurnRequest{Model: "example-model", StallTimeout: idle, ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
					handled++
					if test.replay && handled == 1 {
						return DynamicToolResult{Success: true}, nil
					}
					complete := sessiontimeout.ObserveOwnedCommand(ctx, "example-child-process")
					defer complete()
					<-ctx.Done()
					return DynamicToolResult{}, ctx.Err()
				}}
				if test.followup {
					request.FinalPrompt = func() string { return "Finish" }
				}
				started := time.Now()
				_, err = server.RunTurn(t.Context(), request, func(update Update) error {
					if test.replay && update.Type == UpdateAgentMessageDelta {
						synctest.Wait()
						if test.beforeAck && !slices.ContainsFunc(transport.sentMessages(), func(msg Message) bool {
							return msg.Method == "" && string(msg.ID) == `"review-call"`
						}) {
							return errors.New("tool response was not sent before turn/start acknowledgement")
						}
						if !test.beforeAck {
							<-time.After(idle / 2)
						}
					}
					if test.crosses && update.Type == UpdateTurnCompleted {
						synctest.Wait()
					}
					return nil
				})
				elapsed := time.Since(started)
				var toolFailure *ToolError
				if !errors.Is(err, ErrStreamStalled) || errors.As(err, &toolFailure) || elapsed != idle {
					t.Fatalf("turn ended with %v after %s, want idle after %s", err, elapsed, idle)
				}
			})
		})
	}
}

func TestAppServerToolDoesNotBlockProtocol(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := newFakeAppServerTransport([]Message{
			responseMessage(t, 1, `{"userAgent":"codex-cli/test"}`),
			responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
			serverRequestMessage(t, 99, "item/tool/call", `{"tool":"get_change","arguments":{}}`),
			notificationMessage(t, "turn/started", `{"threadId":"thread-1","turn":{"id":"turn-1"}}`),
			notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
		})
		transport.allowPendingTools = true
		server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		toolStopped := make(chan struct{})
		started := time.Now()
		_, err = server.RunTurn(t.Context(), RunTurnRequest{Model: "example-model", ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
			defer close(toolStopped)
			<-ctx.Done()
			return DynamicToolResult{}, ctx.Err()
		}}, nil)
		if err != nil || time.Since(started) != 0 {
			t.Fatalf("turn = %v after %s", err, time.Since(started))
		}
		select {
		case <-toolStopped:
		default:
			t.Fatal("tool not joined")
		}
	})
}

func TestAppServerDynamicToolRunsPastThirtyMinutes(t *testing.T) {
	const (
		idle       = 5 * time.Minute
		turnLimit  = time.Hour
		runLong    = 45 * time.Minute
		cancelLong = 35 * time.Minute
	)
	for _, test := range []struct {
		name         string
		cancelParent bool
	}{
		{name: "succeeds past 30 minutes under active turn context"},
		{name: "parent context cancellation stops and retires tool", cancelParent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				messages := []Message{
					responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-1"}}`),
					responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-1"}}`),
					serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-1","turnId":"turn-1","tool":"detent_run_validation","arguments":{}}`),
				}
				if !test.cancelParent {
					messages = append(messages, notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`))
				}
				transport := newBlockingAppServerTransport(messages)
				server, err := NewAppServer(&terminalTransportPair{transports: []Transport{transport}}, WithTurnTimeout(turnLimit))
				if err != nil {
					t.Fatal(err)
				}
				runCtx, cancelParent := context.WithCancel(t.Context())
				defer cancelParent()
				toolStarted := make(chan struct{})
				toolRetired := make(chan struct{})
				var toolErr error
				if test.cancelParent {
					go func() {
						select {
						case <-runCtx.Done():
							return
						case <-toolStarted:
						}
						timer := time.NewTimer(cancelLong)
						defer timer.Stop()
						select {
						case <-runCtx.Done():
						case <-timer.C:
							cancelParent()
						}
					}()
				}
				started := time.Now()
				result, err := server.RunTurn(runCtx, RunTurnRequest{
					Model:        "example-model",
					StallTimeout: idle,
					ToolHandler: func(ctx context.Context, _ DynamicToolCall) (DynamicToolResult, error) {
						close(toolStarted)
						defer close(toolRetired)
						timer := time.NewTimer(runLong)
						defer timer.Stop()
						select {
						case <-ctx.Done():
							toolErr = ctx.Err()
							return DynamicToolResult{}, ctx.Err()
						case <-timer.C:
							return DynamicToolResult{Content: "passed", Success: true}, nil
						}
					},
				}, nil)
				elapsed := time.Since(started)
				select {
				case <-toolRetired:
				default:
					t.Fatal("tool handler was not retired before RunTurn returned")
				}
				if test.cancelParent {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("RunTurn() error = %v, want context.Canceled", err)
					}
					if errors.Is(err, runner.ErrProviderSessionUnretired) {
						t.Fatalf("RunTurn() unexpectedly reported unretired session: %v", err)
					}
					if !errors.Is(toolErr, context.Canceled) {
						t.Fatalf("tool handler error = %v, want context.Canceled", toolErr)
					}
					if elapsed != cancelLong {
						t.Fatalf("elapsed = %s, want %s", elapsed, cancelLong)
					}
					return
				}
				if err != nil {
					t.Fatalf("RunTurn() error = %v after %s, want nil", err, elapsed)
				}
				if toolErr != nil {
					t.Fatalf("tool handler error = %v, want nil", toolErr)
				}
				if result.TurnID != "turn-1" || elapsed != runLong {
					t.Fatalf("RunTurn() = %q after %s, want turn-1 after %s", result.TurnID, elapsed, runLong)
				}
			})
		})
	}
}

func TestCodexTurnCompletionSurvivesSlowRuntimeObservation(t *testing.T) {
	ctx := testenv.WaitContext(t, t.Context())
	artifactStarted, toolStarted := make(chan struct{}), make(chan struct{})
	stream := &artifactBlockedStream{
		fakeAppServerTransport: newFakeAppServerTransport([]Message{
			responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
			responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-1"},"model":"example-model"}`),
			responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-1"}}`),
			serverRequestMessage(t, 99, "item/tool/call", `{"tool":"get_change","arguments":{}}`),
			notificationMessage(t, "item/agentMessage/delta", `{"threadId":"thread-1","turnId":"turn-1","itemId":"final","delta":"complete"}`),
			notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
		}),
		artifactStarted: artifactStarted, toolStarted: toolStarted,
	}
	stream.allowPendingTools = true
	server, err := NewAppServer(staticTransportFactory{transport: stream}, WithReadTimeout(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	backend, err := NewAgentBackend(server, Options{})
	if err != nil {
		t.Fatal(err)
	}
	source := &artifactBlockedWorkspace{path: t.TempDir()}
	execution := &artifactBlockedExecution{started: artifactStarted}
	r, err := runner.NewRunner(runner.Dependencies{
		ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
		Workflow:      config.Workflow{Prompt: "Complete the issue"}, Workspace: source, AgentBackend: backend,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Run(ctx, runner.RunRequest{
		Issue: connector.Issue{ID: "example", Identifier: "example#1", ModelOverride: "example-model"},
		Mode:  runner.RunModeImplement, Execution: execution,
		AgentTools: []runner.AgentTool{{Name: "get_change"}},
		AgentToolHandler: func(ctx context.Context, _ runner.AgentToolCall) (runner.AgentToolResult, error) {
			close(toolStarted)
			<-ctx.Done()
			return runner.AgentToolResult{}, ctx.Err()
		},
	})
	if err != nil || result.FinalMessage != "complete" || source.finalizations != 1 || execution.outcome != "succeeded" {
		t.Fatalf("error=%v final=%q source finalizations=%d outcome=%q", err, result.FinalMessage, source.finalizations, execution.outcome)
	}
}

func TestCodexStreamContinuesAfterHubActivityOutage(t *testing.T) {
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
		responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-1"},"model":"example-model"}`),
		responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "item/agentMessage/delta", `{"threadId":"thread-1","turnId":"turn-1","itemId":"final","delta":"still "}`),
		notificationMessage(t, "item/agentMessage/delta", `{"threadId":"thread-1","turnId":"turn-1","itemId":"final","delta":"working"}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := NewAgentBackend(server, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := runner.NewRunner(runner.Dependencies{
		ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
		Workflow:      config.Workflow{Prompt: "Complete the issue"},
		Workspace:     &artifactBlockedWorkspace{path: t.TempDir()},
		AgentBackend:  backend,
	})
	if err != nil {
		t.Fatal(err)
	}
	deltas, completed := 0, 0
	result, err := r.Run(t.Context(), runner.RunRequest{
		Issue: connector.Issue{ID: "example", Identifier: "example#1", ModelOverride: "example-model"},
		Mode:  runner.RunModeImplement,
		OnActivityUpdate: func(update runner.AgentActivityUpdate) error {
			switch update.Type {
			case runner.AgentUpdateMessageDelta:
				deltas++
				if deltas == 1 {
					return runner.ErrHubUnavailable
				}
			case runner.AgentUpdateTurnCompleted:
				completed++
			}
			return nil
		},
	})
	if err != nil || result.FinalMessage != "still working" || deltas != 2 || completed != 1 {
		t.Fatalf("stream did not finish after activity outage: final=%q deltas=%d completed=%d error=%v", result.FinalMessage, deltas, completed, err)
	}
}

type artifactBlockedStream struct {
	*fakeAppServerTransport
	artifactStarted, toolStarted <-chan struct{}
}

func (s *artifactBlockedStream) Receive(ctx context.Context) (Message, error) {
	msg, err := s.fakeAppServerTransport.Receive(ctx)
	if err != nil || msg.Method != "turn/completed" {
		return msg, err
	}
	for _, started := range []<-chan struct{}{s.artifactStarted, s.toolStarted} {
		select {
		case <-started:
		case <-ctx.Done():
			return Message{}, ctx.Err()
		}
	}
	return msg, nil
}

type artifactBlockedExecution struct {
	started chan struct{}
	outcome string
}

func (*artifactBlockedExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (*artifactBlockedExecution) Validate(ctx context.Context) error { return ctx.Err() }
func (*artifactBlockedExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}
func (*artifactBlockedExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}
func (e *artifactBlockedExecution) Finish(_ context.Context, outcome string) error {
	e.outcome = outcome
	return nil
}

func (*artifactBlockedExecution) Recovery() tracker.NativeRecovery                { return tracker.NativeRecovery{} }
func (*artifactBlockedExecution) PrepareArtifacts(context.Context, string) error  { return nil }
func (*artifactBlockedExecution) FinalizeArtifacts(context.Context, string) error { return nil }
func (e *artifactBlockedExecution) FinalizeArtifactsWithSpoolCount(ctx context.Context, directory string, expected int) error {
	if expected != 1 {
		return errors.New("finalization lost the expected artifact chunk count")
	}
	return e.FinalizeArtifacts(ctx, directory)
}

func (e *artifactBlockedExecution) SpoolArtifactLog(ctx context.Context, delta string) error {
	return e.ArtifactLog(ctx, delta)
}

func (e *artifactBlockedExecution) ArtifactLog(ctx context.Context, _ string) error {
	close(e.started)
	<-ctx.Done()
	return ctx.Err()
}

type artifactBlockedWorkspace struct {
	path          string
	finalizations int
}

func (w *artifactBlockedWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return workspace.Info{Path: w.path, Branch: "example"}, nil
}

func (*artifactBlockedWorkspace) Cleanup(context.Context, string) error { return nil }
func (*artifactBlockedWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}
func (*artifactBlockedWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}
func (*artifactBlockedWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}

func (*artifactBlockedWorkspace) PreserveIssue(context.Context, workspace.Issue) (workspace.Preservation, error) {
	return workspace.Preservation{Preserved: true}, nil
}

func (w *artifactBlockedWorkspace) FinalizeNativeWork(ctx context.Context, _ workspace.Info, _ workspace.Issue, validate func(context.Context) error) (string, error) {
	w.finalizations++
	return "", validate(ctx)
}

func TestAppServerRunTurnExecutesDynamicToolRequest(t *testing.T) {
	t.Parallel()
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.5"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-chat"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-chat"}}`),
		serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-chat","turnId":"turn-chat","callId":"call-1","tool":"board_state","arguments":{"state":"Blocked"}}`),
		notificationMessage(t, "item/agentMessage/delta", `{"threadId":"thread-chat","turnId":"turn-chat","itemId":"item-1","delta":"Two items are blocked."}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-chat","turn":{"id":"turn-chat","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var call DynamicToolCall
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace:             "/tmp/detent-chat",
		Prompt:                "What is blocked?",
		Model:                 "gpt-test",
		DeveloperInstructions: "Use Detent tools only.",
		DynamicTools: []DynamicTool{{
			Type:        "function",
			Name:        "board_state",
			Description: "Read the board.",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
		ToolHandler: func(_ context.Context, candidate DynamicToolCall) (DynamicToolResult, error) {
			call = candidate
			return DynamicToolResult{Content: `{"blocked":2}`, Success: true}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}
	if call.Name != "board_state" || string(call.Arguments) != `{"state":"Blocked"}` {
		t.Fatalf("tool call = %#v", call)
	}

	sent := transport.sentMessages()
	if len(sent) != 5 {
		t.Fatalf("sent messages = %d, want 5", len(sent))
	}
	assertJSONContains(t, sent[2].Params, "developerInstructions", "Use Detent tools only.")
	assertJSONContains(t, sent[2].Params, "dynamicTools.0.name", "board_state")
	assertResponseResultContains(t, sent[4], 99, "success", true)
	assertResponseResultContains(t, sent[4], 99, "contentItems.0.text", `{"blocked":2}`)
}

func TestAppServerRunTurnRepliesToMalformedDynamicToolRequest(t *testing.T) {
	t.Parallel()
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.5"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-chat"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-chat"}}`),
		serverRequestMessage(t, 99, "item/tool/call", `{"threadId":"thread-chat","turnId":"turn-chat","callId":"call-1","tool":42,"arguments":{}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-chat","turn":{"id":"turn-chat","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-chat",
		Prompt:    "What is blocked?",
		Model:     "gpt-test",
		DynamicTools: []DynamicTool{{
			Type:        "function",
			Name:        "board_state",
			Description: "Read the board.",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
		ToolHandler: func(context.Context, DynamicToolCall) (DynamicToolResult, error) {
			t.Fatal("ToolHandler() called for malformed request")
			return DynamicToolResult{}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}

	sent := transport.sentMessages()
	if len(sent) != 5 {
		t.Fatalf("sent messages = %d, want 5", len(sent))
	}
	assertResponseResultContains(t, sent[4], 99, "success", false)
	var response struct {
		ContentItems []struct {
			Text string `json:"text"`
		} `json:"contentItems"`
	}
	if err := json.Unmarshal(sent[4].Result, &response); err != nil {
		t.Fatalf("unmarshal malformed tool response: %v", err)
	}
	if len(response.ContentItems) != 1 || !strings.Contains(response.ContentItems[0].Text, "decode dynamic tool call") {
		t.Fatalf("malformed tool response = %#v", response)
	}
}

func TestAppServerListModelsPaginatesCatalog(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
		responseMessage(t, 6, `{"data":[{"id":"gpt-default","model":"gpt-default","isDefault":true,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}]}],"nextCursor":"page-2"}`),
		responseMessage(t, 6, `{"data":[{"id":"gpt-5.5","model":"gpt-5.5","isDefault":false,"upgrade":"gpt-5.6","supportedReasoningEfforts":[{"reasoningEffort":"medium"}]}],"nextCursor":null}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	models, err := server.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("models = %#v, want two entries", models)
	}
	if models[0].ID != "gpt-default" || !models[0].Default || !reflect.DeepEqual(models[0].SupportedReasoningEfforts, []string{"low", "high"}) {
		t.Fatalf("models[0] = %#v", models[0])
	}
	if models[1].Model != "gpt-5.5" || models[1].Upgrade != "gpt-5.6" || !reflect.DeepEqual(models[1].SupportedReasoningEfforts, []string{"medium"}) {
		t.Fatalf("models[1] = %#v", models[1])
	}

	sent := transport.sentMessages()
	if len(sent) != 4 {
		t.Fatalf("sent messages = %d, want 4", len(sent))
	}
	assertRequest(t, sent[2], 6, "model/list")
	assertJSONContains(t, sent[2].Params, "includeHidden", true)
	assertJSONContains(t, sent[2].Params, "limit", float64(100))
	assertRequest(t, sent[3], 6, "model/list")
	assertJSONContains(t, sent[3].Params, "cursor", "page-2")
}

func TestAppServerDefaultModelReadsWorkspaceConfig(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.0"}`),
		responseMessage(t, 5, `{"config":{"model":"gpt-5.5"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	model, err := server.DefaultModel(context.Background(), "/tmp/detent-workspace")
	if err != nil {
		t.Fatalf("DefaultModel() error = %v", err)
	}
	if model != "gpt-5.5" {
		t.Fatalf("DefaultModel() = %q, want gpt-5.5", model)
	}

	sent := transport.sentMessages()
	if len(sent) != 3 {
		t.Fatalf("sent messages = %d, want 3", len(sent))
	}
	assertRequest(t, sent[2], 5, "config/read")
	assertJSONContains(t, sent[2].Params, "cwd", "/tmp/detent-workspace")
}

func TestAppServerRunTurnResumesThreadBeforeStartingTurn(t *testing.T) {
	t.Parallel()
	readTool := DynamicTool{Type: "function", Name: "work_item", Description: "Read the issue", InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)}
	evidenceTool := DynamicTool{Type: "function", Name: "attach_evidence", Description: "Attach evidence", InputSchema: json.RawMessage(`{"type":"object"}`)}
	changedDescription := readTool
	changedDescription.Description = "Read current issue details"
	changedSchema := readTool
	changedSchema.InputSchema = json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}`)
	reorderedSchema := readTool
	reorderedSchema.InputSchema = json.RawMessage(`{ "properties": { "id": { "type": "string" } }, "type": "object" }`)
	for _, tt := range []struct {
		name                string
		saved, current      []DynamicTool
		localBinding, fresh bool
		metadata            string
		prompt              string
		fileBacked          bool
	}{
		{name: "unchanged no tools"},
		{name: "inline input at encoded budget", prompt: strings.Repeat("x", maxTurnInputBytes/2-2)},
		{name: "input above encoded budget", prompt: strings.Repeat("x", maxTurnInputBytes/2-1), fileBacked: true},
		{name: "oversized resumed input", prompt: strings.Repeat("rework context\n", maxTurnInputBytes/10), fileBacked: true},
		{name: "JSON escaping exceeds input budget", prompt: strings.Repeat("\x00", maxTurnInputBytes/4), fileBacked: true},
		{name: "unchanged tools", saved: []DynamicTool{readTool}, current: []DynamicTool{readTool}},
		{name: "catalog and schema order", saved: []DynamicTool{readTool, evidenceTool}, current: []DynamicTool{evidenceTool, reorderedSchema}},
		{name: "current policy on resume", saved: []DynamicTool{readTool}, current: []DynamicTool{readTool}, localBinding: true},
		{name: "local binding and evidence tool added", saved: []DynamicTool{readTool}, current: []DynamicTool{readTool, evidenceTool}, localBinding: true, fresh: true},
		{name: "tools removed", saved: []DynamicTool{readTool}, fresh: true},
		{name: "description changed", saved: []DynamicTool{readTool}, current: []DynamicTool{changedDescription}, fresh: true},
		{name: "schema changed", saved: []DynamicTool{readTool}, current: []DynamicTool{changedSchema}, fresh: true},
		{name: "metadata missing", current: []DynamicTool{readTool}, metadata: "missing", fresh: true},
		{name: "metadata corrupt", metadata: "corrupt", fresh: true},
		{name: "metadata wrong thread", metadata: "wrong thread", fresh: true},
		{name: "legacy without tools", metadata: "legacy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resumeResponse := rolloutResponseMessage(t, threadResumeRequestID, `{"thread":{"id":"thread-existing","model":"gpt-5-codex-resumed"}}`, tt.saved)
			var response threadRuntimeResponse
			if err := json.Unmarshal(resumeResponse.Result, &response); err != nil {
				t.Fatal(err)
			}
			switch tt.metadata {
			case "missing":
				if err := os.Remove(response.Thread.Path); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(response.Thread.Path, []byte(`{"type":`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "wrong thread":
				if err := os.WriteFile(response.Thread.Path, []byte(`{"type":"session_meta","payload":{"id":"other-thread"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				if err := os.WriteFile(response.Thread.Path, []byte(`{"type":"session_meta","payload":{"id":"thread-existing"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			threadID, model := "thread-existing", "gpt-5-codex-resumed"
			messages := []Message{responseMessage(t, 1, `{"userAgent":"codex-cli/0.159.2"}`), resumeResponse}
			if tt.fresh {
				threadID, model = "thread-fresh", "gpt-5-codex-fresh"
				messages = append(messages, responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-fresh","model":"gpt-5-codex-fresh"}}`))
			}
			messages = append(messages,
				responseMessage(t, 3, `{"turn":{"id":"turn-2"}}`),
				notificationMessage(t, "turn/completed", `{"threadId":"`+threadID+`","turn":{"id":"turn-2","status":"completed"}}`))
			transport := newFakeAppServerTransport(messages)
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			workspace := t.TempDir()
			scratch := t.TempDir()
			prompt := tt.prompt
			if prompt == "" {
				prompt = "Continue issue #18"
			}
			var promptPath string
			checkpointPath := filepath.Join(workspace, "unfinished.txt")
			if err := os.WriteFile(checkpointPath, []byte("preserved work"), 0o600); err != nil {
				t.Fatal(err)
			}
			network := map[string]any{"enabled": true, "allow_local_binding": tt.localBinding, "domains": map[string]any{"example.com": "allow"}}
			settings := map[string]any{"permissions": map[string]any{"detent-runner": map[string]any{"network": network}}}
			var updates []Update
			result, err := server.RunTurn(t.Context(), RunTurnRequest{
				Workspace: workspace, Prompt: prompt, TempDir: scratch, ResumeThreadID: "thread-existing",
				DeveloperInstructions: "Use current Detent tools.", Model: "gpt-5-codex",
				Permissions: "detent-runner", RuntimeWorkspaceRoots: []string{workspace}, Config: settings, DynamicTools: tt.current,
			}, func(update Update) error {
				updates = append(updates, update)
				if tt.fileBacked && (update.Type == UpdateTurnStarted || update.Type == UpdateTurnCompleted) {
					paths, err := filepath.Glob(filepath.Join(scratch, "detent-turn-prompt-*.txt"))
					if err != nil || len(paths) != 1 {
						t.Fatalf("prompt files during %s = %v, error = %v", update.Type, paths, err)
					}
					promptPath = paths[0]
					data, err := os.ReadFile(promptPath)
					if err != nil || string(data) != prompt {
						t.Fatalf("file-backed prompt lost context: bytes = %d, error = %v", len(data), err)
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.ThreadID != threadID || result.TurnID != "turn-2" || result.SessionID != threadID+"-turn-2" {
				t.Fatalf("result = %#v, want thread %s", result, threadID)
			}
			sent := transport.sentMessages()
			turnIndex := 3
			if tt.fresh {
				turnIndex++
			}
			if len(sent) != turnIndex+1 {
				t.Fatalf("sent messages = %d, want %d", len(sent), turnIndex+1)
			}
			assertRequest(t, sent[2], threadResumeRequestID, "thread/resume")
			assertJSONContains(t, sent[2].Params, "threadId", "thread-existing")
			for _, index := range []int{2, turnIndex - 1} {
				assertJSONContains(t, sent[index].Params, "cwd", workspace)
				assertJSONContains(t, sent[index].Params, "config.permissions.detent-runner.network.allow_local_binding", tt.localBinding)
				assertJSONContains(t, sent[index].Params, "config.permissions.detent-runner.network.domains", map[string]any{"example.com": "allow"})
				assertJSONContains(t, sent[index].Params, "permissions", "detent-runner")
				assertJSONContains(t, sent[index].Params, "developerInstructions", "Use current Detent tools.")
			}
			if tt.fresh {
				assertRequest(t, sent[3], threadStartRequestID, "thread/start")
				if len(tt.current) > 0 {
					assertJSONContains(t, sent[3].Params, "dynamicTools.0.name", tt.current[0].Name)
				}
				if len(tt.current) > 1 {
					assertJSONContains(t, sent[3].Params, "dynamicTools.1.name", "attach_evidence")
				}
			}
			assertRequest(t, sent[turnIndex], turnStartRequestID, "turn/start")
			assertJSONContains(t, sent[turnIndex].Params, "threadId", threadID)
			assertJSONContains(t, sent[turnIndex].Params, "permissions", "detent-runner")
			assertJSONContains(t, sent[turnIndex].Params, "runtimeWorkspaceRoots", []any{workspace})
			if len(sent[turnIndex].Params) >= maxTurnInputBytes {
				t.Fatalf("turn/start input = %d bytes, exceeds backend limit %d", len(sent[turnIndex].Params), maxTurnInputBytes)
			}
			if tt.fileBacked {
				var params struct {
					Input []struct{ Text string } `json:"input"`
				}
				if err := json.Unmarshal(sent[turnIndex].Params, &params); err != nil {
					t.Fatal(err)
				}
				if len(params.Input) != 1 || !strings.Contains(params.Input[0].Text, strconv.Quote(promptPath)) {
					t.Fatal("bounded turn input omitted prompt file")
				}
				if _, err := os.Stat(promptPath); !os.IsNotExist(err) {
					t.Fatalf("prompt file retained after turn: %v", err)
				}
			} else {
				assertJSONContains(t, sent[turnIndex].Params, "input.0.text", prompt)
			}
			if len(updates) != 3 || updates[0].Model != model || updates[1].Type != UpdateTurnStarted || updates[1].ThreadID != threadID || updates[1].Model != model {
				t.Fatalf("updates = %#v, want current thread identity and turn", updates)
			}
			if content, err := os.ReadFile(checkpointPath); err != nil || string(content) != "preserved work" {
				t.Fatalf("checkpoint work = %q, error = %v", content, err)
			}
		})
	}
}

func TestAppServerRunTurnPublishesFreshThreadIdentityBeforeTurnStart(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.1"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-fresh"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-fresh","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Implement issue #1155",
		Model:     "gpt-5.6-codex",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}
	if len(updates) < 2 || updates[0].Type != UpdateRuntimeIdentity || updates[0].ThreadID != "thread-fresh" || updates[0].Model != "gpt-5.6-codex" {
		t.Fatalf("updates = %#v, want provider thread identity before turn start", updates)
	}
	if updates[1].Type != UpdateTurnStarted {
		t.Fatalf("updates[1] = %#v, want turn started after identity", updates[1])
	}
}

func TestAppServerVerifyThreadReadsPersistedTurns(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.1"}`),
		responseMessage(t, 7, `{"thread":{"id":"thread-existing","turns":[{"id":"turn-1"}]}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	if err := server.VerifyThread(context.Background(), "thread-existing"); err != nil {
		t.Fatalf("VerifyThread() error = %v", err)
	}
	sent := transport.sentMessages()
	if len(sent) != 3 {
		t.Fatalf("sent messages = %d, want initialize, initialized, and thread/read", len(sent))
	}
	assertRequest(t, sent[2], 7, "thread/read")
	assertJSONContains(t, sent[2].Params, "threadId", "thread-existing")
	assertJSONContains(t, sent[2].Params, "includeTurns", true)
}

func TestAppServerVerifyThreadReturnsMissingRolloutError(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.144.1"}`),
		errorResponseMessage(t, 7, -32602, "rollout file not found"),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second))
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	err = server.VerifyThread(context.Background(), "thread-missing")
	if err == nil {
		t.Fatal("VerifyThread() error = nil, want missing rollout response error")
	}
	if !errors.Is(err, ErrResponseError) || !strings.Contains(err.Error(), "rollout file not found") {
		t.Fatalf("VerifyThread() error = %v, want missing rollout response error", err)
	}
}

func TestAppServerRunTurnUsesConfigReadModelWhenThreadResponseOmitsModel(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.143.0"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
		responseMessage(t, 5, `{"config":{"model":"gpt-5.6"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #1103",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}

	sent := transport.sentMessages()
	if len(sent) != 5 {
		t.Fatalf("sent messages = %d, want 5", len(sent))
	}
	assertRequest(t, sent[2], 2, "thread/start")
	assertRequest(t, sent[3], 5, "config/read")
	assertJSONContains(t, sent[3].Params, "cwd", "/tmp/detent-workspace")
	assertRequest(t, sent[4], 3, "turn/start")

	if len(updates) != 4 {
		t.Fatalf("updates = %d, want provider identity, configured identity, turn started, and completed: %#v", len(updates), updates)
	}
	if updates[0].Type != UpdateProviderIdentity || updates[0].ThreadID != "thread-1" {
		t.Fatalf("updates[0] = %#v, want provider identity", updates[0])
	}
	if updates[1].Type != UpdateRuntimeIdentity || updates[1].Model != "gpt-5.6" || updates[1].RuntimeIdentity.ResolvedModel.Provenance != "configured" {
		t.Fatalf("updates[1] = %#v, want configured fallback identity", updates[1])
	}
	if updates[2].Type != UpdateTurnStarted || updates[2].Model != "gpt-5.6" {
		t.Fatalf("updates[2] = %#v, want config-read fallback model", updates[2])
	}
}

func TestAppServerRunTurnContinuesWhenConfigReadFails(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.143.0"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
		errorResponseMessage(t, 5, -32602, "invalid config/read params"),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #1103",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn() error = %v, want config/read failure to be non-fatal", err)
	}

	if len(updates) != 3 {
		t.Fatalf("updates = %d, want provider identity, turn started, and completed: %#v", len(updates), updates)
	}
	if updates[0].Type != UpdateProviderIdentity || updates[0].ThreadID != "thread-1" {
		t.Fatalf("updates[0] = %#v, want provider identity", updates[0])
	}
	if updates[1].Type != UpdateTurnStarted || updates[1].Model != "" {
		t.Fatalf("updates[1] = %#v, want unpriced fallback turn started", updates[1])
	}
}

func TestAppServerRunTurnPreservesTurnStartedRuntimeModel(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.143.0"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1","model":"gpt-5.5"}}`),
		notificationMessage(t, "turn/started", `{"threadId":"thread-1","turn":{"id":"turn-1","model":"gpt-5.6"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #1103",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}

	var started []Update
	for _, update := range updates {
		if update.Type == UpdateTurnStarted {
			started = append(started, update)
		}
	}
	if len(started) != 1 {
		t.Fatalf("started updates = %d, want only app-server turn/started event: %#v", len(started), started)
	}
	if started[0].Model != "gpt-5.6" {
		t.Fatalf("started[0].Model = %q, want runtime model", started[0].Model)
	}
}

func TestAppServerRunTurnPreservesLatestSettingsIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		effort        string
		settings      string
		settingsModel string
		started       bool
		threadEffort  string
		wantEffort    agentidentity.Value
		wantProvider  string
		wantTier      agentidentity.Value
	}{
		{name: "low override", effort: "low", settings: `"effort":"low","serviceTier":"priority"`, threadEffort: "medium", wantEffort: agentidentity.NewValue("low", agentidentity.ProvenanceRuntime), wantProvider: "azure", wantTier: agentidentity.NewValue("priority", agentidentity.ProvenanceRuntime)},
		{name: "high override", effort: "high", settings: `"effort":"high","serviceTier":"priority"`, threadEffort: "medium", wantEffort: agentidentity.NewValue("high", agentidentity.ProvenanceRuntime), wantProvider: "azure", wantTier: agentidentity.NewValue("priority", agentidentity.ProvenanceRuntime)},
		{name: "xhigh override", effort: "xhigh", settings: `"effort":"xhigh","serviceTier":"priority"`, threadEffort: "medium", wantEffort: agentidentity.NewValue("xhigh", agentidentity.ProvenanceRuntime), wantProvider: "azure", wantTier: agentidentity.NewValue("priority", agentidentity.ProvenanceRuntime)},
		{name: "real turn started", effort: "xhigh", settings: `"effort":"xhigh","serviceTier":"priority"`, started: true, threadEffort: "medium", wantEffort: agentidentity.NewValue("xhigh", agentidentity.ProvenanceRuntime), wantProvider: "azure", wantTier: agentidentity.NewValue("priority", agentidentity.ProvenanceRuntime)},
		{name: "settings unavailable", effort: "xhigh", settings: `"effort":null,"serviceTier":null`, threadEffort: "medium", wantEffort: agentidentity.UnknownValue(), wantProvider: "azure", wantTier: agentidentity.UnknownValue()},
		{name: "no runtime effort evidence", effort: "xhigh", wantProvider: "openai", wantTier: agentidentity.NewValue("default", agentidentity.ProvenanceRuntime)},
		{name: "thread evidence only", effort: "medium", threadEffort: "medium", wantEffort: agentidentity.NewValue("medium", agentidentity.ProvenanceRuntime), wantProvider: "openai", wantTier: agentidentity.NewValue("default", agentidentity.ProvenanceRuntime)},
		{name: "runtime model update", effort: "high", settings: `"effort":"high","serviceTier":"priority"`, settingsModel: "gpt-5.6-sol", threadEffort: "medium", wantEffort: agentidentity.NewValue("high", agentidentity.ProvenanceRuntime), wantProvider: "azure", wantTier: agentidentity.NewValue("priority", agentidentity.ProvenanceRuntime)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			messages := []Message{
				responseMessage(t, 1, `{"userAgent":"codex-cli/0.143.0"}`),
				rolloutResponseMessage(t, threadResumeRequestID, `{"thread":{"id":"thread-1"},"model":"gpt-6-astra","modelProvider":"openai","reasoningEffort":"`+tt.threadEffort+`","serviceTier":"default"}`, nil),
			}
			wantModel := "gpt-6-astra"
			if tt.settingsModel != "" {
				wantModel = tt.settingsModel
			}
			if tt.settings != "" {
				messages = append(messages, notificationMessage(t, "thread/settings/updated", `{"threadId":"thread-1","threadSettings":{"model":"`+wantModel+`","modelProvider":"azure",`+tt.settings+`}}`))
			}
			if tt.started {
				messages = append(messages, notificationMessage(t, "turn/started", `{"threadId":"thread-1","turn":{"id":"turn-1","model":"gpt-6-astra"}}`))
			}
			messages = append(messages,
				responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
				notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
			)
			transport := newFakeAppServerTransport(messages)
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			var identity agentidentity.Identity
			var started []Update
			_, err = server.RunTurn(t.Context(), RunTurnRequest{
				Workspace: t.TempDir(), ResumeThreadID: "thread-1", Model: "gpt-6-astra", ReasoningEffort: tt.effort,
			}, func(update Update) error {
				identity = identity.Merge(update.RuntimeIdentity)
				if update.Type == UpdateTurnStarted {
					started = append(started, update)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("RunTurn() error = %v", err)
			}
			if len(started) != 1 {
				t.Fatalf("turn started updates = %d, want 1", len(started))
			}
			wantMethod := "turn/start"
			if tt.started {
				wantMethod = "turn/started"
			}
			if started[0].Method != wantMethod {
				t.Fatalf("turn started method = %q, want %q", started[0].Method, wantMethod)
			}
			if identity.Model() != wantModel || started[0].Model != wantModel {
				t.Fatalf("final model = %q, turn started model = %q, want %q", identity.Model(), started[0].Model, wantModel)
			}
			if identity.ReasoningEffort != tt.wantEffort || identity.Provider != agentidentity.NewValue(tt.wantProvider, agentidentity.ProvenanceRuntime) || identity.ServiceTier != tt.wantTier {
				t.Fatalf("final identity = %+v, want effort=%+v provider=%s tier=%+v", identity, tt.wantEffort, tt.wantProvider, tt.wantTier)
			}
			for _, message := range transport.sent {
				if message.Method != "turn/start" {
					continue
				}
				var params struct {
					Effort string `json:"effort"`
				}
				if err := json.Unmarshal(message.Params, &params); err != nil {
					t.Fatal(err)
				}
				if params.Effort != tt.effort {
					t.Fatalf("requested effort = %q, want %q", params.Effort, tt.effort)
				}
			}
		})
	}
}

func TestUpdateFromMessageCapturesModelReroute(t *testing.T) {
	t.Parallel()

	update, ok, err := updateFromMessage(notificationMessage(t, "model/rerouted", `{
		"threadId":"thread-1",
		"turnId":"turn-1",
		"fromModel":"gpt-5.5",
		"toModel":"gpt-5.6",
		"reason":"highRiskCyberActivity"
	}`))
	if err != nil {
		t.Fatalf("updateFromMessage() error = %v", err)
	}
	if !ok {
		t.Fatal("updateFromMessage() ok = false, want true")
	}
	if update.Type != UpdateModelUpdated || update.ThreadID != "thread-1" || update.TurnID != "turn-1" || update.Model != "gpt-5.6" {
		t.Fatalf("update = %#v, want model reroute update", update)
	}
	if got := update.RuntimeIdentity.ResolvedModel; got != (agentidentity.Value{Value: "gpt-5.6", Provenance: agentidentity.ProvenanceRuntime}) {
		t.Fatalf("runtime resolved model = %#v, want gpt-5.6 runtime", got)
	}
}

func TestUpdateFromMessageCapturesThreadSettingsIdentity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		payload      string
		wantModel    agentidentity.Value
		wantProvider agentidentity.Value
		wantEffort   agentidentity.Value
		wantTier     agentidentity.Value
	}{
		{
			name:         "known runtime settings",
			payload:      `{"threadId":"thread-1","threadSettings":{"model":"gpt-5.6-sol","modelProvider":"local_ollama","effort":"xhigh","serviceTier":"priority"}}`,
			wantModel:    agentidentity.Value{Value: "gpt-5.6-sol", Provenance: agentidentity.ProvenanceRuntime},
			wantProvider: agentidentity.Value{Value: "local_ollama", Provenance: agentidentity.ProvenanceRuntime},
			wantEffort:   agentidentity.Value{Value: "xhigh", Provenance: agentidentity.ProvenanceRuntime},
			wantTier:     agentidentity.Value{Value: "priority", Provenance: agentidentity.ProvenanceRuntime},
		},
		{
			name:         "optional settings unavailable",
			payload:      `{"threadId":"thread-1","threadSettings":{"model":"gpt-5.6-sol","modelProvider":"openai"}}`,
			wantModel:    agentidentity.Value{Value: "gpt-5.6-sol", Provenance: agentidentity.ProvenanceRuntime},
			wantProvider: agentidentity.Value{Value: "openai", Provenance: agentidentity.ProvenanceRuntime},
			wantEffort:   agentidentity.UnknownValue(),
			wantTier:     agentidentity.UnknownValue(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			update, ok, err := updateFromMessage(notificationMessage(t, "thread/settings/updated", tt.payload))
			if err != nil {
				t.Fatalf("updateFromMessage() error = %v", err)
			}
			if !ok || update.Type != UpdateRuntimeIdentity || update.ThreadID != "thread-1" {
				t.Fatalf("update = %#v, want runtime identity update", update)
			}
			identity := update.RuntimeIdentity
			if identity.ResolvedModel != tt.wantModel || identity.Provider != tt.wantProvider || identity.ReasoningEffort != tt.wantEffort || identity.ServiceTier != tt.wantTier {
				t.Fatalf("runtime identity = %#v, want model=%#v provider=%#v effort=%#v tier=%#v", identity, tt.wantModel, tt.wantProvider, tt.wantEffort, tt.wantTier)
			}
		})
	}
}

func TestAppServerRunTurnRequestTurnTimeoutOverridesDefault(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {

		transport := newBlockingAppServerTransport([]Message{
			responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
			responseMessage(t, 2, `{"thread":{"id":"thread-timeout"}}`),
			responseMessage(t, 5, `{"config":{"model":"gpt-5.6"}}`),
			responseMessage(t, 3, `{"turn":{"id":"turn-timeout"}}`),
		})
		server, err := NewAppServer(&terminalTransportPair{transports: []Transport{transport}},
			WithReadTimeout(time.Second),
			WithTurnTimeout(time.Hour),
		)
		if err != nil {
			t.Fatalf("NewAppServer() error = %v", err)
		}

		started := time.Now()
		_, err = server.RunTurn(t.Context(), RunTurnRequest{
			Workspace:   "/tmp/detent-workspace",
			Prompt:      "timeout",
			TurnTimeout: 10 * time.Millisecond,
		}, nil)
		if elapsed := time.Since(started); elapsed != 10*time.Millisecond {
			t.Fatalf("turn elapsed %s, want 10ms", elapsed)
		}
		if err == nil {
			t.Fatal("RunTurn() error = nil, want request timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunTurn() error = %v, want context deadline exceeded", err)
		}
		if errors.Is(err, ErrStreamStalled) {
			t.Fatalf("RunTurn() error = %v, want disabled stall timeout", err)
		}
	})
}

func TestAppServerRunTurnEnforcesStallTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {

		transport := newBlockingAppServerTransport([]Message{
			responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
			responseMessage(t, 2, `{"thread":{"id":"thread-stall"}}`),
			responseMessage(t, 5, `{"config":{"model":"gpt-5.6"}}`),
			responseMessage(t, 3, `{"turn":{"id":"turn-stall"}}`),
		})
		server, err := NewAppServer(staticTransportFactory{transport: transport},
			WithReadTimeout(time.Second),
			WithTurnTimeout(time.Hour),
		)
		if err != nil {
			t.Fatalf("NewAppServer() error = %v", err)
		}

		_, err = server.RunTurn(t.Context(), RunTurnRequest{
			Workspace:    "/tmp/detent-workspace",
			Prompt:       "stall",
			StallTimeout: 10 * time.Millisecond,
		}, nil)
		if !errors.Is(err, ErrStreamStalled) {
			t.Fatalf("RunTurn() error = %v, want ErrStreamStalled", err)
		}
		if !strings.Contains(err.Error(), "after 10ms") {
			t.Fatalf("RunTurn() error = %v, want configured stall duration", err)
		}
	})
}

func TestAppServerRunTurnRespondsToServerRequests(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1"}}`),
		responseMessage(t, 5, `{"config":{"model":"gpt-5.6"}}`),
		serverRequestMessage(t, 40, "item/tool/requestUserInput", `{"threadId":"thread-1","turnId":"turn-1"}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		serverRequestMessage(t, 41, "item/commandExecution/requestApproval", `{"threadId":"thread-1","turnId":"turn-1"}`),
		serverRequestMessage(t, 42, "item/fileChange/requestApproval", `{"threadId":"thread-1","turnId":"turn-1"}`),
		serverRequestMessage(t, 43, "item/permissions/requestApproval", `{"threadId":"thread-1","turnId":"turn-1"}`),
		serverRequestMessage(t, 44, "mcpServer/elicitation/request", `{
			"threadId":"thread-1",
			"turnId":"turn-1",
			"serverName":"chrome-devtools",
			"mode":"form",
			"message":"Allow the chrome-devtools MCP server to run tool \"navigate_page\"?",
			"requestedSchema":{"type":"object","properties":{}},
			"_meta":{"codex_approval_kind":"mcp_tool_call"}
		}`),
		serverRequestMessage(t, 45, "mcpServer/elicitation/request", `{
			"threadId":"thread-1",
			"turnId":"turn-1",
			"serverName":"codex_apps",
			"mode":"form",
			"message":"Allow the GitHub connector to create a pull request?",
			"requestedSchema":{"type":"object","properties":{}},
			"_meta":{"codex_approval_kind":"mcp_tool_call"}
		}`),
		serverRequestMessage(t, 46, "custom/request", `{"threadId":"thread-1","turnId":"turn-1"}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace:      "/tmp/detent-workspace",
		Prompt:         "Ship issue #18",
		ApprovalPolicy: "never",
	}, nil)
	if err != nil {
		t.Fatalf("RunTurn() error = %v", err)
	}

	sent := transport.sentMessages()
	if len(sent) != 12 {
		t.Fatalf("sent messages = %d, want 12: %#v", len(sent), sent)
	}

	assertRequest(t, sent[3], 5, "config/read")
	assertResponseResultContains(t, sent[5], 40, "answers", map[string]any{})
	assertResponseResultContains(t, sent[6], 41, "decision", "decline")
	assertResponseResultContains(t, sent[7], 42, "decision", "decline")
	assertResponseResultContains(t, sent[8], 43, "permissions", map[string]any{})
	assertResponseResultContains(t, sent[9], 44, "action", "accept")
	assertResponseResultContains(t, sent[9], 44, "content", map[string]any{})
	assertResponseResultContains(t, sent[10], 45, "action", "decline")
	assertResponseResultContains(t, sent[10], 45, "content", nil)
	assertErrorResponse(t, sent[11], 46, methodNotFoundCode, "unsupported server request: custom/request")

	for _, want := range []string{
		"method=mcpServer/elicitation/request server=chrome-devtools tool=\"\" repository=\"\" mode=form approval_kind=mcp_tool_call action=accept reason=supported_browser_tool_approval",
		"method=mcpServer/elicitation/request server=codex_apps tool=\"\" repository=\"\" mode=form approval_kind=\"\" action=decline reason=unsupported_server",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs = %q, missing %q", logs.String(), want)
		}
	}
}

func TestMCPElicitationResponse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		params         string
		policy         MCPElicitationPolicy
		pending        []string
		wantAction     string
		wantReason     string
		wantTool       string
		wantRepository string
	}{
		{
			name: "browser tool approval",
			params: `{
				"serverName":"chrome-devtools",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{}},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			wantAction: "accept",
			wantReason: "supported_browser_tool_approval",
		},
		{
			name: "approval policy never with empty allowlist preserves decline",
			params: `{
				"threadId":"thread-1",
				"turnId":"turn-1",
				"serverName":"codex_apps",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{}},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{DeliverableKind: "pull_request", IssueRepository: "acme/widgets"},
			pending: []string{`{
				"threadId":"thread-1","turnId":"turn-1",
				"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_issue","arguments":{"repository_full_name":"acme/widgets","title":"Follow-up"}}
			}`},
			wantAction: "decline",
			wantReason: "unsupported_server",
			wantTool:   "github.create_issue",
		},
		{
			name: "allowlisted deliverable tuple",
			params: `{
				"threadId":"thread-1",
				"turnId":"turn-1",
				"serverName":"codex_apps",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{}},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist: []MCPElicitationRule{{
					Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets",
				}},
			},
			pending: []string{`{
				"threadId":"thread-1","turnId":"turn-1",
				"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/widgets"}}
			}`},
			wantAction:     "accept",
			wantReason:     "allowlisted_deliverable_tool",
			wantTool:       "github.create_pull_request",
			wantRepository: "acme/widgets",
		},
		{
			name: "whole server rule without tool match",
			params: `{
				"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
				"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist:       []MCPElicitationRule{{Server: "codex_apps"}},
			},
			pending: []string{`{
				"threadId":"thread-1","turnId":"turn-1",
				"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/widgets"}}
			}`},
			wantAction: "decline",
			wantReason: "tool_not_allowlisted",
			wantTool:   "github.create_pull_request",
		},
		{
			name: "mismatched repository",
			params: `{
				"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
				"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist: []MCPElicitationRule{{
					Server: "codex_apps", Tool: "github.update_pull_request", Repository: "acme/widgets",
				}},
			},
			pending: []string{`{
				"threadId":"thread-1","turnId":"turn-1",
				"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.update_pull_request","arguments":{"repository_full_name":"acme/other","pr_number":18}}
			}`},
			wantAction:     "decline",
			wantReason:     "repository_mismatch",
			wantTool:       "github.update_pull_request",
			wantRepository: "acme/other",
		},
		{
			name: "non-deliverable mutation",
			params: `{
				"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
				"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist: []MCPElicitationRule{{
					Server: "codex_apps", Tool: "github.delete_issue", Repository: "acme/widgets",
				}},
			},
			pending: []string{`{
				"threadId":"thread-1","turnId":"turn-1",
				"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.delete_issue","arguments":{"repository_full_name":"acme/widgets","issue_number":18}}
			}`},
			wantAction: "decline",
			wantReason: "non_deliverable_mutation",
			wantTool:   "github.delete_issue",
		},
		{
			name: "missing correlation",
			params: `{
				"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
				"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist: []MCPElicitationRule{{
					Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets",
				}},
			},
			wantAction: "decline",
			wantReason: "missing_correlation",
		},
		{
			name: "ambiguous correlation",
			params: `{
				"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
				"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			policy: MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      "acme/widgets",
				Allowlist: []MCPElicitationRule{
					{Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets"},
					{Server: "codex_apps", Tool: "github.update_pull_request", Repository: "acme/widgets"},
				},
			},
			pending: []string{
				`{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/widgets"}}}`,
				`{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-2","type":"mcpToolCall","server":"codex_apps","tool":"github.update_pull_request","arguments":{"repository_full_name":"acme/widgets","pr_number":18}}}`,
			},
			wantAction: "decline",
			wantReason: "ambiguous_correlation",
		},
		{
			name: "unsupported server",
			params: `{
				"serverName":"filesystem",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{}},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			wantAction: "decline",
			wantReason: "unsupported_server",
		},
		{
			name: "browser URL elicitation",
			params: `{
				"serverName":"chrome-devtools",
				"mode":"url",
				"url":"https://example.com/authorize",
				"elicitationId":"elicitation-1"
			}`,
			wantAction: "decline",
			wantReason: "unsupported_mode",
		},
		{
			name: "browser input form",
			params: `{
				"serverName":"chrome-devtools",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{"value":{"type":"string"}}},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			wantAction: "decline",
			wantReason: "unsupported_schema",
		},
		{
			name: "browser constrained empty form",
			params: `{
				"serverName":"chrome-devtools",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{},"required":["confirmation"]},
				"_meta":{"codex_approval_kind":"mcp_tool_call"}
			}`,
			wantAction: "decline",
			wantReason: "unsupported_schema",
		},
		{
			name: "unsupported browser form",
			params: `{
				"serverName":"chrome-devtools",
				"mode":"form",
				"requestedSchema":{"type":"object","properties":{}},
				"_meta":{"codex_approval_kind":"tool_suggestion"}
			}`,
			wantAction: "decline",
			wantReason: "unsupported_approval_kind",
		},
		{
			name:   "malformed request",
			params: `{`,
			policy: MCPElicitationPolicy{Allowlist: []MCPElicitationRule{{
				Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets",
			}}},
			wantAction: "decline",
			wantReason: "invalid_request",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			state := newMCPElicitationState(tt.policy, nil)
			for _, params := range tt.pending {
				if err := state.observe(notificationMessage(t, "item/started", params)); err != nil {
					t.Fatalf("observe() error = %v", err)
				}
			}
			response, decision := mcpElicitationResponse(json.RawMessage(tt.params), state)
			if got := response["action"]; got != tt.wantAction {
				t.Errorf("action = %v, want %q", got, tt.wantAction)
			}
			if decision.Action != tt.wantAction {
				t.Errorf("decision action = %q, want %q", decision.Action, tt.wantAction)
			}
			if decision.Reason != tt.wantReason {
				t.Errorf("decision reason = %q, want %q", decision.Reason, tt.wantReason)
			}
			if decision.Tool != tt.wantTool {
				t.Errorf("decision tool = %q, want %q", decision.Tool, tt.wantTool)
			}
			if decision.Repository != tt.wantRepository {
				t.Errorf("decision repository = %q, want %q", decision.Repository, tt.wantRepository)
			}
			if tt.wantAction == "accept" {
				if got, ok := response["content"].(map[string]any); !ok || len(got) != 0 {
					t.Errorf("content = %#v, want empty object", response["content"])
				}
			} else if response["content"] != nil {
				t.Errorf("content = %#v, want nil", response["content"])
			}
		})
	}
}

func TestMCPElicitationResponseAllowsWorkflowDeliverableMutations(t *testing.T) {
	t.Parallel()

	const request = `{
		"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
		"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
	}`
	tests := []struct {
		name             string
		tool             string
		arguments        string
		sourceRepository string
		wantAction       string
		wantReason       string
		wantRepository   string
	}{
		{
			name:           "create same project issue",
			tool:           "github.create_issue",
			arguments:      `{"repository_full_name":"acme/widgets","title":"Follow-up"}`,
			wantAction:     "accept",
			wantReason:     "allowlisted_deliverable_tool",
			wantRepository: "acme/widgets",
		},
		{
			name:           "add same project issue comment",
			tool:           "github.add_comment_to_issue",
			arguments:      `{"repo_full_name":"acme/widgets","pr_number":18,"comment":"workpad"}`,
			wantAction:     "accept",
			wantReason:     "allowlisted_deliverable_tool",
			wantRepository: "acme/widgets",
		},
		{
			name:           "update same project issue comment",
			tool:           "github.update_issue_comment",
			arguments:      `{"repo_full_name":"acme/widgets","comment_id":42,"comment":"updated workpad"}`,
			wantAction:     "accept",
			wantReason:     "allowlisted_deliverable_tool",
			wantRepository: "acme/widgets",
		},
		{
			name:           "update same project issue",
			tool:           "github.update_issue",
			arguments:      `{"repository_full_name":"acme/widgets","issue_number":18,"labels":["detent:in-progress"]}`,
			wantAction:     "accept",
			wantReason:     "allowlisted_deliverable_tool",
			wantRepository: "acme/widgets",
		},
		{
			name:             "create cross project issue fails closed",
			tool:             "github.create_issue",
			arguments:        `{"repository_full_name":"acme/widgets","title":"Follow-up"}`,
			sourceRepository: "acme/delivery",
			wantAction:       "decline",
			wantReason:       "cross_project_issue_publication_unsupported",
			wantRepository:   "acme/widgets",
		},
		{
			name:             "add cross project issue comment fails closed",
			tool:             "github.add_comment_to_issue",
			arguments:        `{"repo_full_name":"acme/widgets","pr_number":18,"comment":"workpad"}`,
			sourceRepository: "acme/delivery",
			wantAction:       "decline",
			wantReason:       "cross_project_issue_publication_unsupported",
			wantRepository:   "acme/widgets",
		},
		{
			name:             "update cross project issue comment fails closed",
			tool:             "github.update_issue_comment",
			arguments:        `{"repo_full_name":"acme/widgets","comment_id":42,"comment":"updated workpad"}`,
			sourceRepository: "acme/delivery",
			wantAction:       "decline",
			wantReason:       "cross_project_issue_publication_unsupported",
			wantRepository:   "acme/widgets",
		},
		{
			name:             "update cross project issue fails closed",
			tool:             "github.update_issue",
			arguments:        `{"repository_full_name":"acme/widgets","issue_number":18,"labels":["detent:in-progress"]}`,
			sourceRepository: "acme/delivery",
			wantAction:       "decline",
			wantReason:       "cross_project_issue_publication_unsupported",
			wantRepository:   "acme/widgets",
		},
		{
			name:           "create issue mismatched repository",
			tool:           "github.create_issue",
			arguments:      `{"repository_full_name":"acme/other","title":"Follow-up"}`,
			wantAction:     "decline",
			wantReason:     "repository_mismatch",
			wantRepository: "acme/other",
		},
		{
			name:           "add issue comment mismatched repository",
			tool:           "github.add_comment_to_issue",
			arguments:      `{"repo_full_name":"acme/other","pr_number":18,"comment":"workpad"}`,
			wantAction:     "decline",
			wantReason:     "repository_mismatch",
			wantRepository: "acme/other",
		},
		{
			name:           "update issue comment mismatched repository",
			tool:           "github.update_issue_comment",
			arguments:      `{"repo_full_name":"acme/other","comment_id":42,"comment":"updated workpad"}`,
			wantAction:     "decline",
			wantReason:     "repository_mismatch",
			wantRepository: "acme/other",
		},
		{
			name:           "update issue mismatched repository",
			tool:           "github.update_issue",
			arguments:      `{"repository_full_name":"acme/other","issue_number":18,"labels":["detent:in-progress"]}`,
			wantAction:     "decline",
			wantReason:     "repository_mismatch",
			wantRepository: "acme/other",
		},
		{
			name:       "create issue wrong repository argument",
			tool:       "github.create_issue",
			arguments:  `{"repo_full_name":"acme/widgets","title":"Follow-up"}`,
			wantAction: "decline",
			wantReason: "invalid_tool_arguments",
		},
		{
			name:       "add issue comment wrong repository argument",
			tool:       "github.add_comment_to_issue",
			arguments:  `{"repository_full_name":"acme/widgets","pr_number":18,"comment":"workpad"}`,
			wantAction: "decline",
			wantReason: "invalid_tool_arguments",
		},
		{
			name:       "update issue comment wrong repository argument",
			tool:       "github.update_issue_comment",
			arguments:  `{"repository_full_name":"acme/widgets","comment_id":42,"comment":"updated workpad"}`,
			wantAction: "decline",
			wantReason: "invalid_tool_arguments",
		},
		{
			name:       "update issue wrong repository argument",
			tool:       "github.update_issue",
			arguments:  `{"repo_full_name":"acme/widgets","issue_number":18,"labels":["detent:in-progress"]}`,
			wantAction: "decline",
			wantReason: "invalid_tool_arguments",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sourceRepository := tt.sourceRepository
			if sourceRepository == "" {
				sourceRepository = "acme/widgets"
			}
			state := newMCPElicitationState(MCPElicitationPolicy{
				DeliverableKind: "pull_request",
				Repository:      sourceRepository,
				IssueRepository: "acme/widgets",
				Allowlist: []MCPElicitationRule{{
					Server: "codex_apps", Tool: tt.tool, Repository: "acme/widgets",
				}},
			}, nil)
			pending := `{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"` + tt.tool + `","arguments":` + tt.arguments + `}}`
			if err := state.observe(notificationMessage(t, "item/started", pending)); err != nil {
				t.Fatalf("observe() error = %v", err)
			}

			response, decision := mcpElicitationResponse(json.RawMessage(request), state)
			if got := response["action"]; got != tt.wantAction {
				t.Errorf("action = %v, want %q", got, tt.wantAction)
			}
			if decision.Action != tt.wantAction {
				t.Errorf("decision action = %q, want %q", decision.Action, tt.wantAction)
			}
			if decision.Reason != tt.wantReason {
				t.Errorf("decision reason = %q, want %q", decision.Reason, tt.wantReason)
			}
			if decision.Tool != tt.tool {
				t.Errorf("decision tool = %q, want %q", decision.Tool, tt.tool)
			}
			if decision.Repository != tt.wantRepository {
				t.Errorf("decision repository = %q, want %q", decision.Repository, tt.wantRepository)
			}
		})
	}
}

func TestAppServerRunTurnRecordsDeclinedMCPElicitations(t *testing.T) {
	t.Parallel()

	const request = `{
		"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
		"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
	}`
	tests := []struct {
		name       string
		started    []string
		repository string
		wantReason string
		wantTool   string
	}{
		{
			name:       "missing correlation",
			repository: "acme/widgets",
			wantReason: "missing_correlation",
		},
		{
			name: "ambiguous correlation",
			started: []string{
				`{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/widgets"}}}`,
				`{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-2","type":"mcpToolCall","server":"codex_apps","tool":"github.update_pull_request","arguments":{"repository_full_name":"acme/widgets","pr_number":18}}}`,
			},
			repository: "acme/widgets",
			wantReason: "ambiguous_correlation",
		},
		{
			name: "correlated repository mismatch",
			started: []string{
				`{"threadId":"thread-1","turnId":"turn-1","item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/other"}}}`,
			},
			repository: "acme/widgets",
			wantReason: "repository_mismatch",
			wantTool:   "codex_apps/github.create_pull_request",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			received := []Message{
				responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
				responseMessage(t, 2, `{"thread":{"id":"thread-1","model":"gpt-5.6"}}`),
				responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
			}
			for _, params := range tt.started {
				received = append(received, notificationMessage(t, "item/started", params))
			}
			received = append(received,
				serverRequestMessage(t, 44, "mcpServer/elicitation/request", request),
				notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
			)
			transport := newFakeAppServerTransport(received)
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}

			var decisions []Update
			_, err = server.RunTurn(context.Background(), RunTurnRequest{
				Workspace:      "/tmp/detent-workspace",
				Prompt:         "Ship issue #18",
				ApprovalPolicy: "never",
				MCPElicitationPolicy: MCPElicitationPolicy{
					DeliverableKind: "pull_request",
					Repository:      tt.repository,
					Allowlist: []MCPElicitationRule{
						{Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets"},
						{Server: "codex_apps", Tool: "github.update_pull_request", Repository: "acme/widgets"},
					},
				},
			}, func(update Update) error {
				if update.Type == UpdateMCPElicitation {
					decisions = append(decisions, update)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("RunTurn() error = %v", err)
			}

			sent := transport.sentMessages()
			if len(sent) != 5 {
				t.Fatalf("sent messages = %d, want 5: %#v", len(sent), sent)
			}
			assertResponseResultContains(t, sent[4], 44, "action", "decline")
			if len(decisions) != 1 {
				t.Fatalf("elicitation updates = %#v, want one", decisions)
			}
			decision := decisions[0]
			if decision.Status != "decline" || decision.Tool != tt.wantTool {
				t.Errorf("elicitation update = %#v, want declined tool %q", decision, tt.wantTool)
			}
			for _, fragment := range []string{"server=codex_apps", "reason=" + tt.wantReason} {
				if !strings.Contains(decision.Delta, fragment) {
					t.Errorf("elicitation content = %q, want containing %q", decision.Delta, fragment)
				}
			}
			if tt.wantTool != "" && !strings.Contains(decision.Delta, "tool=github.create_pull_request") {
				t.Errorf("elicitation content = %q, want correlated tool", decision.Delta)
			}
		})
	}
}

func TestAppServerRunTurnAllowsConfiguredDeliverableElicitationAcrossApprovalPolicies(t *testing.T) {
	t.Parallel()

	for _, approvalPolicy := range []string{"never", "on-request"} {
		t.Run(approvalPolicy, func(t *testing.T) {
			t.Parallel()

			transport := newFakeAppServerTransport([]Message{
				responseMessage(t, 1, `{"userAgent":"codex-cli/0.135.0"}`),
				responseMessage(t, 2, `{"thread":{"id":"thread-1","model":"gpt-5.6"}}`),
				responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
				notificationMessage(t, "item/started", `{
					"threadId":"thread-1","turnId":"turn-1",
					"item":{"id":"item-1","type":"mcpToolCall","server":"codex_apps","tool":"github.create_pull_request","arguments":{"repository_full_name":"acme/widgets"}}
				}`),
				serverRequestMessage(t, 44, "mcpServer/elicitation/request", `{
					"threadId":"thread-1","turnId":"turn-1","serverName":"codex_apps","mode":"form",
					"requestedSchema":{"type":"object","properties":{}},"_meta":{"codex_approval_kind":"mcp_tool_call"}
				}`),
				notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}`),
			})
			server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(time.Second), WithTurnTimeout(time.Second))
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}

			_, err = server.RunTurn(context.Background(), RunTurnRequest{
				Workspace:      "/tmp/detent-workspace",
				Prompt:         "Ship issue #18",
				ApprovalPolicy: approvalPolicy,
				MCPElicitationPolicy: MCPElicitationPolicy{
					DeliverableKind: "pull_request",
					Repository:      "acme/widgets",
					Allowlist: []MCPElicitationRule{{
						Server: "codex_apps", Tool: "github.create_pull_request", Repository: "acme/widgets",
					}},
				},
			}, nil)
			if err != nil {
				t.Fatalf("RunTurn() error = %v", err)
			}

			sent := transport.sentMessages()
			if len(sent) != 5 {
				t.Fatalf("sent messages = %d, want 5: %#v", len(sent), sent)
			}
			assertJSONContains(t, sent[2].Params, "approvalPolicy", approvalPolicy)
			assertJSONContains(t, sent[3].Params, "approvalPolicy", approvalPolicy)
			assertResponseResultContains(t, sent[4], 44, "action", "accept")
		})
	}
}

func TestAppServerRunTurnReportsResponseErrors(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		errorResponseMessage(t, 1, -32000, "initialize failed"),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport})
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #18",
	}, nil)
	if err == nil {
		t.Fatal("RunTurn() error = nil, want response error")
	}
	if !errors.Is(err, ErrResponseError) {
		t.Fatalf("RunTurn() error = %v, want ErrResponseError", err)
	}
}

func TestAppServerRunTurnReportsTurnErrorBody(t *testing.T) {
	t.Parallel()

	backendError := `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"The 'gpt-5-codex' model is not supported when using Codex with a ChatGPT account."}}`
	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.142.5"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1","model":"gpt-5-codex"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "error", `{"threadId":"thread-1","error":{"codexErrorInfo":"unknownErrorCode","message":"private refusal"},"willRetry":false}`),
		notificationMessage(t, "turn/completed", backendError),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	var updates []Update
	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #927",
		Model:     "gpt-5-codex",
	}, func(update Update) error {
		updates = append(updates, update)
		return nil
	})
	if !errors.Is(err, ErrTurnFailed) {
		t.Fatalf("RunTurn() error = %v, want ErrTurnFailed", err)
	}
	var turnErr *TurnFailedError
	if !errors.As(err, &turnErr) {
		t.Fatalf("RunTurn() error = %T, want TurnFailedError", err)
	}
	if turnErr.BackendErrorBody() != backendError {
		t.Fatalf("BackendErrorBody = %q, want %q", turnErr.BackendErrorBody(), backendError)
	}
	if !strings.Contains(err.Error(), backendError) {
		t.Fatalf("RunTurn() error = %v, want backend body", err)
	}
	if len(updates) != 3 {
		t.Fatalf("updates = %#v, want identity, turn started, and failed turn completed", updates)
	}
	if updates[2].Status != "failed" || updates[2].BackendErrorBody != backendError {
		t.Fatalf("failed update = %#v, want status failed with backend error", updates[2])
	}
}

func TestAppServerRunTurnWaitsForRootCompletion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		childCompletion string
	}{
		{
			name:            "completed child",
			childCompletion: `{"threadId":"thread-child","turn":{"id":"turn-child","status":"completed"}}`,
		},
		{
			name:            "interrupted child",
			childCompletion: `{"threadId":"thread-child","turn":{"id":"turn-child","status":"interrupted","error":null}}`,
		},
		{
			name:            "failed child",
			childCompletion: `{"threadId":"thread-child","turn":{"id":"turn-child","status":"failed","error":{"message":"child failed"}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport := newFakeAppServerTransport([]Message{
				responseMessage(t, 1, `{"userAgent":"codex-cli/0.151.0"}`),
				responseMessage(t, 2, `{"thread":{"id":"thread-root","model":"gpt-5.6-sol"}}`),
				responseMessage(t, 3, `{"turn":{"id":"turn-root"}}`),
				notificationMessage(t, "turn/completed", tt.childCompletion),
				notificationMessage(t, "turn/completed", `{"threadId":"thread-root","turn":{"id":"turn-root","status":"completed"}}`),
			})
			server, err := NewAppServer(staticTransportFactory{transport: transport},
				WithReadTimeout(time.Second),
				WithTurnTimeout(time.Second),
			)
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}

			var completions []Update
			result, err := server.RunTurn(context.Background(), RunTurnRequest{
				Workspace: "/tmp/detent-workspace",
				Prompt:    "Ship issue #2059",
			}, func(update Update) error {
				if update.Type == UpdateTurnCompleted {
					completions = append(completions, update)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("RunTurn() error = %v", err)
			}
			if result.ThreadID != "thread-root" || result.TurnID != "turn-root" {
				t.Fatalf("RunTurn() result = %#v", result)
			}
			if len(transport.received) != 0 {
				t.Fatalf("unread transport messages = %d, want root completion consumed", len(transport.received))
			}
			if len(completions) != 2 {
				t.Fatalf("completion updates = %#v, want child and root completions", completions)
			}
			if completions[0].ThreadID != "thread-child" || completions[0].TurnID != "turn-child" || !completions[0].AuxiliaryTurn {
				t.Fatalf("child completion = %#v", completions[0])
			}
			if completions[1].ThreadID != "thread-root" || completions[1].TurnID != "turn-root" || completions[1].AuxiliaryTurn {
				t.Fatalf("root completion = %#v", completions[1])
			}
		})
	}
}

func TestAppServerRunTurnReportsInterruptedTurnWithoutNullDetail(t *testing.T) {
	t.Parallel()

	transport := newFakeAppServerTransport([]Message{
		responseMessage(t, 1, `{"userAgent":"codex-cli/0.142.5"}`),
		responseMessage(t, 2, `{"thread":{"id":"thread-1","model":"gpt-5-codex"}}`),
		responseMessage(t, 3, `{"turn":{"id":"turn-1"}}`),
		notificationMessage(t, "turn/completed", `{"threadId":"thread-1","turn":{"id":"turn-1","status":"interrupted","error":null}}`),
	})
	server, err := NewAppServer(staticTransportFactory{transport: transport},
		WithReadTimeout(time.Second),
		WithTurnTimeout(time.Second),
	)
	if err != nil {
		t.Fatalf("NewAppServer() error = %v", err)
	}

	_, err = server.RunTurn(context.Background(), RunTurnRequest{
		Workspace: "/tmp/detent-workspace",
		Prompt:    "Ship issue #1928",
	}, nil)
	if !errors.Is(err, ErrTurnFailed) {
		t.Fatalf("RunTurn() error = %v, want ErrTurnFailed", err)
	}
	var turnErr *TurnFailedError
	if !errors.As(err, &turnErr) {
		t.Fatalf("RunTurn() error = %T, want TurnFailedError", err)
	}
	if got := turnErr.BackendErrorBody(); got != `{"status":"interrupted","detail":"backend supplied no error"}` {
		t.Fatalf("BackendErrorBody = %q", got)
	}
	if got := turnErr.BackendErrorMessage(); got != "codex reported an interrupted turn without error detail" {
		t.Fatalf("BackendErrorMessage = %q", got)
	}
	if strings.HasSuffix(err.Error(), ": null") {
		t.Fatalf("RunTurn() error = %q, want actionable interruption detail", err)
	}
}

type staticTransportFactory struct {
	transport Transport
}

func (f staticTransportFactory) NewTransport(context.Context) (Transport, error) {
	return f.transport, nil
}

type fakeAppServerTransport struct {
	mu                sync.Mutex
	pending           map[string]chan struct{}
	allowPendingTools bool
	received          []Message
	sent              []Message
	processIdentity   string
}

func newFakeAppServerTransport(received []Message) *fakeAppServerTransport {
	return &fakeAppServerTransport{received: append([]Message(nil), received...)}
}

func (t *fakeAppServerTransport) Send(_ context.Context, msg Message) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if done := t.pending[string(msg.ID)]; done != nil && msg.Method == "" {
		close(done)
		delete(t.pending, string(msg.ID))
	}
	t.sent = append(t.sent, msg)
	return nil
}

func (t *fakeAppServerTransport) Receive(ctx context.Context) (Message, error) {
	t.mu.Lock()
	if len(t.received) == 0 {
		t.mu.Unlock()
		return Message{}, io.EOF
	}
	msg := t.received[0]
	t.received = t.received[1:]
	if msg.Method == "item/tool/call" && len(msg.ID) > 0 {
		if t.pending == nil {
			t.pending = make(map[string]chan struct{})
		}
		t.pending[string(msg.ID)] = make(chan struct{})
	}
	var pending []chan struct{}
	if msg.Method == "turn/completed" && !t.allowPendingTools {
		for _, done := range t.pending {
			pending = append(pending, done)
		}
	}
	t.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return Message{}, ctx.Err()
		}
	}
	return msg, nil
}

func (t *fakeAppServerTransport) Close(context.Context) error {
	return nil
}

func (t *fakeAppServerTransport) ProcessIdentity() string {
	return t.processIdentity
}

func (t *fakeAppServerTransport) sentMessages() []Message {
	return append([]Message(nil), t.sent...)
}

type blockingAppServerTransport struct {
	*fakeAppServerTransport
}

type controlledTimeoutFactory struct {
	active chan *controlledTimeoutContext
}

type controlledTimeoutContext struct {
	duration        time.Duration
	configuredCause error
	deadline        time.Time
	done            chan struct{}
	factory         *controlledTimeoutFactory
	activeOnce      sync.Once
	once            sync.Once
	mu              sync.Mutex
	err             error
}

type startupEvidenceTransport struct {
	*blockingAppServerTransport
	evidence backendcapacity.StartupProcessEvidence
}

func (t *startupEvidenceTransport) MarkStartupReady(readyAt time.Time) {
	t.evidence.Ready = true
	t.evidence.ReadyAt = &readyAt
}

func (t *startupEvidenceTransport) Close(context.Context) error {
	exitedAt := time.Now().UTC()
	t.evidence.ExitObserved = true
	t.evidence.ExitedAt = &exitedAt
	t.evidence.ExitStatus = "closed after startup failure"
	return nil
}

func (t *startupEvidenceTransport) StartupProcessEvidence() backendcapacity.StartupProcessEvidence {
	return t.evidence
}

func newBlockingAppServerTransport(received []Message) *blockingAppServerTransport {
	return &blockingAppServerTransport{fakeAppServerTransport: newFakeAppServerTransport(received)}
}

func newControlledTimeoutFactory() *controlledTimeoutFactory {
	return &controlledTimeoutFactory{active: make(chan *controlledTimeoutContext, 64)}
}

func (f *controlledTimeoutFactory) context(parent context.Context, duration time.Duration, cause error) (context.Context, context.CancelFunc) {
	controlled := &controlledTimeoutContext{
		duration:        duration,
		configuredCause: cause,
		deadline:        time.Now().Add(duration),
		done:            make(chan struct{}),
		factory:         f,
	}
	go func() {
		select {
		case <-parent.Done():
			controlled.expire(parent.Err())
		case <-controlled.Done():
		}
	}()
	return controlled, func() { controlled.expire(context.Canceled) }
}

func (c *controlledTimeoutContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c *controlledTimeoutContext) Done() <-chan struct{} {
	return c.done
}

func (c *controlledTimeoutContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *controlledTimeoutContext) Value(any) any {
	return nil
}

func (c *controlledTimeoutContext) expire(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *controlledTimeoutContext) activate() {
	c.activeOnce.Do(func() { c.factory.active <- c })
}

func runWithTimeoutExpiration(
	t *testing.T,
	factory *controlledTimeoutFactory,
	duration time.Duration,
	cause error,
	run func() error,
) error {
	t.Helper()

	done := make(chan error, 1)
	go func() { done <- run() }()
	controlled := waitForControlledTimeout(t, factory, duration, cause)
	if controlled.configuredCause != nil {
		controlled.expire(controlled.configuredCause)
	} else {
		controlled.expire(context.DeadlineExceeded)
	}

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		t.Fatal("timed out waiting for operation after controlled timeout")
		return nil
	}
}

func waitForControlledTimeout(
	t *testing.T,
	factory *controlledTimeoutFactory,
	duration time.Duration,
	cause error,
) *controlledTimeoutContext {
	t.Helper()

	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case controlled := <-factory.active:
			if controlled.duration != duration {
				continue
			}
			if cause == nil && controlled.configuredCause == nil || cause != nil && errors.Is(controlled.configuredCause, cause) {
				return controlled
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for controlled timeout %s", duration)
			return nil
		}
	}
}

func (t *blockingAppServerTransport) Receive(ctx context.Context) (Message, error) {
	if len(t.received) > 0 {
		return t.fakeAppServerTransport.Receive(ctx)
	}
	if controlled, ok := ctx.(*controlledTimeoutContext); ok {
		controlled.activate()
	}
	<-ctx.Done()
	return Message{}, ctx.Err()
}

func rolloutResponseMessage(t *testing.T, id int, result string, tools []DynamicTool) Message {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(result), &body); err != nil {
		t.Fatal(err)
	}
	thread := body["thread"].(map[string]any)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	metadata, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": thread["id"], "dynamic_tools": tools}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	thread["path"] = path
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return responseMessage(t, id, string(encoded))
}

func responseMessage(t *testing.T, id int, result string) Message {
	t.Helper()

	return Message{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage(mustMarshalJSON(t, id)),
		Result:  json.RawMessage(result),
	}
}

func errorResponseMessage(t *testing.T, id int, code int, message string) Message {
	t.Helper()

	return Message{
		JSONRPC: JSONRPCVersion,
		ID:      json.RawMessage(mustMarshalJSON(t, id)),
		Error: &RPCError{
			Code:    code,
			Message: message,
		},
	}
}

func notificationMessage(t *testing.T, method string, params string) Message {
	t.Helper()

	return Message{
		JSONRPC: JSONRPCVersion,
		Method:  method,
		Params:  json.RawMessage(params),
	}
}

func serverRequestMessage(t *testing.T, id int, method string, params string) Message {
	t.Helper()

	msg := notificationMessage(t, method, params)
	msg.ID = json.RawMessage(mustMarshalJSON(t, id))
	return msg
}

func assertRequest(t *testing.T, msg Message, id int, method string) {
	t.Helper()

	if msg.Method != method {
		t.Fatalf("Method = %q, want %q", msg.Method, method)
	}
	if string(msg.ID) != mustMarshalJSON(t, id) {
		t.Fatalf("ID = %s, want %d", msg.ID, id)
	}
	if len(msg.Params) == 0 {
		t.Fatalf("Params empty for %s", method)
	}
}

func assertResponseResultContains(t *testing.T, msg Message, id int, path string, want any) {
	t.Helper()

	assertResponseID(t, msg, id)
	if msg.Error != nil {
		t.Fatalf("Error = %#v, want result", msg.Error)
	}
	if len(msg.Result) == 0 {
		t.Fatalf("Result empty for response %d", id)
	}
	assertJSONContains(t, msg.Result, path, want)
}

func assertErrorResponse(t *testing.T, msg Message, id int, code int, message string) {
	t.Helper()

	assertResponseID(t, msg, id)
	if msg.Error == nil {
		t.Fatalf("Error = nil, want code %d", code)
	}
	if msg.Error.Code != code || msg.Error.Message != message {
		t.Fatalf("Error = %#v, want code %d message %q", msg.Error, code, message)
	}
}

func assertResponseID(t *testing.T, msg Message, id int) {
	t.Helper()

	if msg.Method != "" {
		t.Fatalf("Method = %q, want response", msg.Method)
	}
	if string(msg.ID) != mustMarshalJSON(t, id) {
		t.Fatalf("ID = %s, want %d", msg.ID, id)
	}
}

func assertJSONContains(t *testing.T, data json.RawMessage, path string, want any) {
	t.Helper()

	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}

	got := lookupJSONPath(t, decoded, path)
	if !jsonValuesEqual(got, want) {
		t.Fatalf("%s = %#v, want %#v in %s", path, got, want, string(data))
	}
}

func assertJSONOmits(t *testing.T, data json.RawMessage, key string) {
	t.Helper()

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}
	if _, ok := decoded[key]; ok {
		t.Fatalf("key %q unexpectedly present in %s", key, string(data))
	}
}

func lookupJSONPath(t *testing.T, value any, path string) any {
	t.Helper()

	parts := strings.Split(path, ".")
	current := value
	for _, part := range parts {
		switch node := current.(type) {
		case map[string]any:
			var ok bool
			current, ok = node[part]
			if !ok {
				t.Fatalf("path %q missing key %q in %#v", path, part, value)
			}
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(node) {
				t.Fatalf("path %q invalid index %q in %#v", path, part, value)
			}
			current = node[index]
		default:
			t.Fatalf("path %q hit non-container %#v", path, current)
		}
	}

	return current
}

func jsonValuesEqual(got any, want any) bool {
	gotData, err := json.Marshal(got)
	if err != nil {
		return false
	}
	wantData, err := json.Marshal(want)
	if err != nil {
		return false
	}
	var gotCanonical any
	if err := json.Unmarshal(gotData, &gotCanonical); err != nil {
		return false
	}
	var wantCanonical any
	if err := json.Unmarshal(wantData, &wantCanonical); err != nil {
		return false
	}
	return reflect.DeepEqual(gotCanonical, wantCanonical)
}

func mustMarshalJSON(t *testing.T, value any) string {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(data)
}

func TestAccountBillingBasis(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		account Account
		want    string
	}{
		{Account{Type: "chatgpt", PlanType: "pro"}, "subscription"},
		{Account{Type: "chatgpt", PlanType: "plus"}, "subscription"},
		{Account{Type: "apiKey"}, "api_key"},
		{Account{Type: "chatgpt", PlanType: "self_serve_business_usage_based"}, "api_key"},
		{Account{Type: "chatgpt", PlanType: "enterprise_cbp_usage_based"}, "api_key"},
		{Account{}, "unknown"},
		{Account{Type: "future"}, "unknown"},
	} {
		t.Run(test.account.Type+"/"+test.account.PlanType, func(t *testing.T) {
			if got := test.account.BillingBasis(); got != test.want {
				t.Fatalf("billing = %q, want %q", got, test.want)
			}
		})
	}
}

type delayedAppServerTransport struct {
	delay     time.Duration
	responses []Message
	index     int
}

func (t *delayedAppServerTransport) Send(ctx context.Context, _ Message) error {
	return ctx.Err()
}

func (t *delayedAppServerTransport) Receive(ctx context.Context) (Message, error) {
	if t.index >= len(t.responses) {
		<-ctx.Done()
		return Message{}, ctx.Err()
	}
	if t.delay > 0 {
		timer := time.NewTimer(t.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-timer.C:
		}
	}
	msg := t.responses[t.index]
	t.index++
	return msg, nil
}

func (t *delayedAppServerTransport) Close(context.Context) error { return nil }

func TestAppServerStartupDerivesDeadlineFromCallerContext(t *testing.T) {
	t.Parallel()

	t.Run("slow startup beyond one minute succeeds under caller context", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			transport := &delayedAppServerTransport{
				delay: 90 * time.Second,
				responses: []Message{
					responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, threadStartRequestID, `{"thread":{"id":"thread-slow"}}`),
					responseMessage(t, turnStartRequestID, `{"turn":{"id":"turn-slow"}}`),
					{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"thread-slow","turn":{"id":"turn-slow","status":"completed"}}`)},
				},
			}
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()

			result, err := server.RunTurn(ctx, RunTurnRequest{
				Workspace:    "/worktree",
				Model:        "gpt-test",
				Prompt:       "complete task",
				StallTimeout: 5 * time.Minute,
			}, nil)
			if err != nil {
				t.Fatalf("RunTurn() error = %v, want slow startup to succeed under caller context", err)
			}
			if result.ThreadID != "thread-slow" || result.TurnID != "turn-slow" {
				t.Fatalf("result = %+v, want thread-slow/turn-slow", result)
			}
		})
	})

	t.Run("slow model list beyond one minute succeeds under caller context", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			transport := &delayedAppServerTransport{
				delay: 90 * time.Second,
				responses: []Message{
					responseMessage(t, initializeRequestID, `{"userAgent":"codex-cli/test"}`),
					responseMessage(t, modelListRequestID, `{"data":[{"id":"m1","model":"gpt-test","isDefault":true}]}`),
				},
			}
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			defer cancel()

			models, err := server.ListModels(ctx)
			if err != nil {
				t.Fatalf("ListModels() error = %v, want slow catalog read to succeed under caller context", err)
			}
			if len(models) != 1 || models[0].Model != "gpt-test" {
				t.Fatalf("models = %+v, want gpt-test", models)
			}
		})
	})

	t.Run("caller deadline expiry records caller deadline and classifies as startup timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			transport := &delayedAppServerTransport{}
			server, err := NewAppServer(staticTransportFactory{transport: transport})
			if err != nil {
				t.Fatalf("NewAppServer() error = %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()

			_, err = server.RunTurn(ctx, RunTurnRequest{
				Workspace: "/worktree",
				Prompt:    "complete task",
			}, nil)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("RunTurn() error = %v, want context.DeadlineExceeded", err)
			}
			evidence, ok := startupEvidence(err)
			if !ok || evidence.Stage != "initialize" {
				t.Fatalf("startup evidence = %+v, %v", evidence, ok)
			}
			if evidence.DeadlineMS != (90 * time.Second).Milliseconds() {
				t.Fatalf("startup evidence DeadlineMS = %d, want %d", evidence.DeadlineMS, (90 * time.Second).Milliseconds())
			}
			details, ok := ClassifyCapacityError(err, nil, time.Now())
			if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
				t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
			}
		})
	})

	t.Run("configured read timeout with caller deadline records shorter effective budget", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name           string
			readTimeout    time.Duration
			callerDeadline time.Duration
			wantDeadline   time.Duration
		}{
			{
				name:           "earlier caller deadline wins over read timeout",
				readTimeout:    time.Minute,
				callerDeadline: 10 * time.Second,
				wantDeadline:   10 * time.Second,
			},
			{
				name:           "shorter read timeout wins over longer caller deadline",
				readTimeout:    10 * time.Second,
				callerDeadline: time.Minute,
				wantDeadline:   10 * time.Second,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					transport := &delayedAppServerTransport{}
					server, err := NewAppServer(staticTransportFactory{transport: transport}, WithReadTimeout(tc.readTimeout))
					if err != nil {
						t.Fatalf("NewAppServer() error = %v", err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), tc.callerDeadline)
					defer cancel()

					_, err = server.RunTurn(ctx, RunTurnRequest{
						Workspace: "/worktree",
						Prompt:    "complete task",
					}, nil)
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("RunTurn() error = %v, want context.DeadlineExceeded", err)
					}
					evidence, ok := startupEvidence(err)
					if !ok || evidence.Stage != "initialize" {
						t.Fatalf("startup evidence = %+v, %v", evidence, ok)
					}
					if evidence.DeadlineMS != tc.wantDeadline.Milliseconds() {
						t.Fatalf("startup evidence DeadlineMS = %d, want %d", evidence.DeadlineMS, tc.wantDeadline.Milliseconds())
					}
				})
			})
		}
	})

	t.Run("pre-turn RPC send deadline preserves startup attribution", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			req       RunTurnRequest
			failOn    string
			wantStage string
		}{
			{
				name:      "config/read send deadline in disableTextOnlyMCP",
				req:       RunTurnRequest{Workspace: "/worktree", Prompt: "complete task", DisableMCP: true},
				failOn:    "config/read",
				wantStage: "config/read",
			},
			{
				name:      "account/read send deadline in subscription verification",
				req:       RunTurnRequest{Workspace: "/worktree", Prompt: "complete task", RequireSubscriptionAuth: true},
				failOn:    "account/read",
				wantStage: "account/read",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					transport := &sendExpireAfterInitializeTransport{
						failMethod: tc.failOn,
						inbox:      make(chan Message, 4),
						closed:     make(chan struct{}),
					}
					server, err := NewAppServer(staticTransportFactory{transport: transport})
					if err != nil {
						t.Fatalf("NewAppServer() error = %v", err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()

					_, err = server.RunTurn(ctx, tc.req, nil)
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("RunTurn() error = %v, want context.DeadlineExceeded", err)
					}
					evidence, ok := startupEvidence(err)
					if !ok || evidence.Stage != tc.wantStage {
						t.Fatalf("startup evidence = %+v, %v, want stage %q", evidence, ok, tc.wantStage)
					}
					details, ok := ClassifyCapacityError(err, nil, time.Now())
					if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.Kind != backendcapacity.StartupTimeoutKind {
						t.Fatalf("ClassifyCapacityError() = %+v, %v, want transient startup timeout", details, ok)
					}
				})
			})
		}
	})
}

type sendExpireAfterInitializeTransport struct {
	failMethod string
	inbox      chan Message
	closed     chan struct{}
	closeOnce  sync.Once
}

func (t *sendExpireAfterInitializeTransport) Send(ctx context.Context, msg Message) error {
	if msg.Method == "initialize" {
		t.inbox <- Message{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  json.RawMessage(`{"userAgent":"codex-cli/0.144.0"}`),
		}
		return nil
	}
	if msg.Method == t.failMethod {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (t *sendExpireAfterInitializeTransport) Receive(ctx context.Context) (Message, error) {
	select {
	case <-ctx.Done():
		return Message{}, ctx.Err()
	case <-t.closed:
		return Message{}, io.EOF
	case msg := <-t.inbox:
		return msg, nil
	}
}

func (t *sendExpireAfterInitializeTransport) Close(context.Context) error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}
