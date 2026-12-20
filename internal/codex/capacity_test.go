package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestAgentBackendClassifyCapacityError(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 10, 1, 55, 0, 0, time.UTC)
	resetAt := now.Add(44 * time.Minute)
	tests := []struct {
		name     string
		err      error
		limits   *telemetry.RateLimits
		want     bool
		wantType backendcapacity.ErrorType
		wantKind string
	}{
		{
			name: "usage limit payload",
			err:  &TurnFailedError{Status: "failed", Body: `{"error":{"type":"usageLimitExceeded"}}`},
			limits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{ResetAt: &resetAt},
			},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
		},
		{
			name: "recorded subscription exhaustion payload",
			err: &TurnFailedError{
				Status: "failed",
				Body:   `{"message":"You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Aug 20th, 2026 10:27 AM.","codexErrorInfo":"usageLimitExceeded","additionalDetails":null}`,
			},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
		},
		{
			name: "google resource exhausted without reset",
			err:  &TurnFailedError{Status: "failed", Body: `{"error":{"status":"RESOURCE_EXHAUSTED"}}`},
		},
		{
			name:     "server overloaded payload",
			err:      &TurnFailedError{Status: "failed", Body: `{"message":"Selected model is at capacity","codexErrorInfo":"serverOverloaded"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
		},
		{
			name:     "provider responses endpoint http 404",
			err:      &TurnFailedError{Status: "failed", Body: `{"message":"unexpected status 404 Not Found from responses endpoint"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_404",
		},
		{
			name:     "provider http 529",
			err:      &TurnFailedError{Status: "failed", Body: `{"status_code":529,"message":"retry later"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_529",
		},
		{
			name:     "responses URL http 404",
			err:      &TurnFailedError{Status: "failed", Body: `{"message":"unexpected status 404 Not Found, url: https://chatgpt.com/backend-api/codex/responses"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_404",
		},
		{
			name: "model not found http 404",
			err:  &TurnFailedError{Status: "failed", Body: `{"status":404,"message":"model not found"}`},
		},
		{
			name:     "responses endpoint missing route",
			err:      &TurnFailedError{Status: "failed", Body: `{"status":404,"message":"responses endpoint does not exist"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_404",
		},
		{
			name:     "responses URL followed by diagnostic metadata",
			err:      &TurnFailedError{Status: "failed", Body: `{"message":"unexpected status 404 Not Found, url: https://chatgpt.com/backend-api/codex/responses, request id: example"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_404",
		},
		{
			name: "model not found at responses endpoint",
			err:  &TurnFailedError{Status: "failed", Body: `{"status":404,"message":"model not found at responses endpoint","code":"model_not_found"}`},
		},
		{
			name: "missing model at responses URL",
			err:  &TurnFailedError{Status: "failed", Body: `{"message":"unexpected status 404 Not Found: the model does not exist, url: https://api.openai.com/v1/responses"}`},
		},
		{
			name: "unknown resource http 404",
			err:  &TurnFailedError{Status: "failed", Body: `{"status":404,"message":"not found"}`},
		},
		{
			name: "missing stored response http 404",
			err:  &TurnFailedError{Status: "failed", Body: `{"message":"unexpected status 404 Not Found, url: https://api.openai.com/v1/responses/resp_missing"}`},
		},
		{
			name:     "provider http 503",
			err:      &TurnFailedError{Status: "failed", Body: `{"status":503,"message":"retry later"}`},
			want:     true,
			wantType: backendcapacity.ErrorTypeProviderOutage,
			wantKind: "http_503",
		},
		{
			name:     "thread start handshake timeout",
			err:      fmt.Errorf("run agent turn: wait for thread/start response: %w", context.DeadlineExceeded),
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: backendcapacity.StartupTimeoutKind,
		},
		{
			name:     "initialize process exit",
			err:      fmt.Errorf("run agent turn: wait for initialize response: %w: codex app-server process exited (exit status 23): stderr: broken environment", io.EOF),
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: backendcapacity.StartupFailureKind,
		},
		{
			name:     "transport spawn failure",
			err:      errors.New("run agent turn: start codex app-server transport: start command: executable file not found"),
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: backendcapacity.StartupFailureKind,
		},
		{
			name: "canceled transport spawn",
			err:  fmt.Errorf("run agent turn: start codex app-server transport: start command: %w", context.Canceled),
		},
		{
			name: "unrelated deadline",
			err:  fmt.Errorf("run agent turn: wait for output: %w", context.DeadlineExceeded),
		},
		{
			name: "startup rejection with cleanup deadline",
			err: errors.Join(&StartupError{
				Evidence: backendcapacity.StartupEvidence{Stage: "thread/start"},
				Err:      &ResponseError{Request: "thread/start", Code: -32602, Message: "invalid model"},
			}, &TransportCloseError{Err: context.DeadlineExceeded}),
		},
		{
			name: "startup EOF with cleanup deadline",
			err: errors.Join(&StartupError{
				Evidence: backendcapacity.StartupEvidence{Stage: "thread/start"},
				Err:      io.EOF,
			}, &TransportCloseError{Err: context.DeadlineExceeded}),
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: backendcapacity.StartupFailureKind,
		},
		{
			name: "invalid request",
			err:  &TurnFailedError{Status: "failed", Body: `{"error":{"type":"invalid_request_error"}}`},
		},
		{
			name: "recorded turn input limit refusal is not startup overload",
			err:  startupStageError(&ResponseError{Request: "turn/start", Code: -32602, Message: "Input exceeds the maximum length of 1048576"}, "turn/start", now, now, time.Second),
		},
		{
			name: "structured turn input limit refusal is not startup overload",
			err:  &ResponseError{Request: "turn/start", Code: -32602, Message: "input_too_large", Body: `{"error":{"data":{"code":"input_too_large","max_chars":1048576,"actual_chars":2927066}}}`},
		},
		{
			name: "unrelated invalid turn parameter",
			err:  &ResponseError{Request: "turn/start", Code: -32602, Message: "invalid model"},
		},
		{
			name: "provider http 400",
			err:  &TurnFailedError{Status: "failed", Body: `{"status":400,"message":"invalid request"}`},
		},
		{
			name: "untyped quota prose with rate telemetry",
			err:  errors.New("workspace instructions mention quota exceeded while describing an incident"),
			limits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{ResetAt: &resetAt},
			},
		},
		{
			name: "untyped overload prose",
			err:  errors.New("workspace instructions mention that the selected model is at capacity"),
		},
		{
			name: "typed provider http 429",
			err:  &TurnFailedError{Status: "failed", Body: `{"status_code":429,"message":"retry later"}`},
			limits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{ResetAt: &resetAt},
			},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
			wantKind: "http_429",
		},
		{
			name: "typed provider code usage_limit_exceeded",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "usage_limit_exceeded", Operation: "turn/start", Message: "usage_limit_exceeded"},
			limits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{ResetAt: &resetAt},
			},
			want:     true,
			wantType: backendcapacity.ErrorTypeUsageLimit,
			wantKind: "usage_limit_exceeded",
		},
		{
			name:     "typed provider code server_overloaded",
			err:      &TurnFailedError{Status: "failed", ProviderCode: "server_overloaded", Operation: "turn/start", Message: "server_overloaded"},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: "server_overloaded",
		},
		{
			name:     "typed provider code rate_limit_exceeded",
			err:      &TurnFailedError{Status: "failed", ProviderCode: "rate_limit_exceeded", Operation: "turn/start", Message: "rate_limit_exceeded"},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: "rate_limit_exceeded",
		},
		{
			name:     "typed provider code http_connection_failed",
			err:      &TurnFailedError{Status: "failed", ProviderCode: "http_connection_failed", Operation: "turn/start", Message: "http_connection_failed"},
			want:     true,
			wantType: backendcapacity.ErrorTypeTransientOverload,
			wantKind: "http_connection_failed",
		},
		{
			name: "typed provider code other is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "other", Operation: "turn/start", Message: "other"},
		},
		{
			name: "typed provider code unauthorized is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "unauthorized", Operation: "turn/start", Message: "unauthorized"},
		},
		{
			name: "typed provider code bad_request is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "bad_request", Operation: "turn/start", Message: "bad_request"},
		},
		{
			name: "typed provider code context_window_exceeded is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "context_window_exceeded", Operation: "turn/start", Message: "context_window_exceeded"},
		},
		{
			name: "typed provider code sandbox_error is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "sandbox_error", Operation: "turn/start", Message: "sandbox_error"},
		},
		{
			name: "typed provider policy refusal is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "policy_violation", Operation: "turn/start", Message: "policy_violation"},
		},
		{
			name: "typed provider safety refusal is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "safety_refusal", Operation: "turn/start", Message: "safety_refusal"},
		},
		{
			name: "typed provider access refusal is not a capacity outage",
			err:  &TurnFailedError{Status: "failed", ProviderCode: "access_denied", Operation: "turn/start", Message: "access_denied"},
		},
	}

	backend := &AgentBackend{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			details, ok := backend.ClassifyCapacityError(tt.err, tt.limits, now)
			if ok != tt.want {
				t.Fatalf("ClassifyCapacityError() ok = %v, want %v", ok, tt.want)
			}
			if tt.want && tt.limits != nil && (details.ResetAt == nil || !details.ResetAt.Equal(resetAt)) {
				t.Fatalf("ClassifyCapacityError() ResetAt = %v, want %v", details.ResetAt, resetAt)
			}
			if tt.want && details.Type != tt.wantType {
				t.Fatalf("ClassifyCapacityError() Type = %q, want %q", details.Type, tt.wantType)
			}
			if tt.wantKind != "" && details.Kind != tt.wantKind {
				t.Fatalf("ClassifyCapacityError() Kind = %q, want %q", details.Kind, tt.wantKind)
			}
		})
	}
}

func TestAgentBackendClassifyCapacityErrorUsesReachedWindowReset(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 10, 1, 55, 0, 0, time.UTC)
	primaryReset := now.Add(44 * time.Minute)
	secondaryReset := now.Add(24 * time.Hour)
	limits := &telemetry.RateLimits{
		ReachedType: "secondary",
		Primary: &telemetry.RateLimitBucket{
			Status:  telemetry.RateLimitStatusUnknown,
			ResetAt: &primaryReset,
		},
		Secondary: &telemetry.RateLimitBucket{
			Status:  telemetry.RateLimitStatusExhausted,
			ResetAt: &secondaryReset,
		},
	}

	details, ok := (&AgentBackend{}).ClassifyCapacityError(
		&TurnFailedError{Status: "failed", Body: `{"error":{"type":"usageLimitExceeded"}}`},
		limits,
		now,
	)
	if !ok {
		t.Fatal("ClassifyCapacityError() ok = false, want true")
	}
	if details.ResetAt == nil || !details.ResetAt.Equal(secondaryReset) {
		t.Fatalf("ResetAt = %v, want secondary reset %s", details.ResetAt, secondaryReset)
	}
}

func TestAgentBackendClassifyCapacityErrorKeepsOverloadTransientWithRateLimitTelemetry(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 12, 20, 34, 0, 0, time.UTC)
	resetAt := now.Add(12 * time.Hour)
	details, ok := (&AgentBackend{}).ClassifyCapacityError(
		&TurnFailedError{Status: "failed", Body: `{"message":"Selected model is at capacity","codexErrorInfo":"serverOverloaded"}`},
		&telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{
			Status:  telemetry.RateLimitStatusExhausted,
			ResetAt: &resetAt,
		}},
		now,
	)
	if !ok || details.Type != backendcapacity.ErrorTypeTransientOverload || details.ResetAt != nil {
		t.Fatalf("ClassifyCapacityError() = %#v, %v, want reset-free transient overload", details, ok)
	}
}

func TestCapacityStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		limits        *telemetry.RateLimits
		wantReported  bool
		wantAvailable bool
		wantExhausted bool
	}{
		{name: "missing status"},
		{
			name: "both windows recovered",
			limits: &telemetry.RateLimits{
				Primary:   &telemetry.RateLimitBucket{Limit: 100, Remaining: 20},
				Secondary: &telemetry.RateLimitBucket{Limit: 100, Remaining: 50},
			},
			wantReported:  true,
			wantAvailable: true,
		},
		{
			name: "rolling window below threshold",
			limits: &telemetry.RateLimits{
				Primary:   &telemetry.RateLimitBucket{Limit: 100, Remaining: 4},
				Secondary: &telemetry.RateLimitBucket{Limit: 100, Remaining: 50},
			},
			wantReported:  true,
			wantAvailable: true,
		},
		{
			name: "provider still reports reached window",
			limits: &telemetry.RateLimits{
				ReachedType: "primary",
				Primary:     &telemetry.RateLimitBucket{Limit: 100, Remaining: 20},
			},
			wantReported:  true,
			wantAvailable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			status, reported := CapacityStatus(tt.limits)
			if reported != tt.wantReported || status.Available != tt.wantAvailable || status.Exhausted != tt.wantExhausted {
				t.Fatalf("CapacityStatus() = %#v, %v, want available %v exhausted %v reported %v", status, reported, tt.wantAvailable, tt.wantExhausted, tt.wantReported)
			}
		})
	}
}

func TestAgentBackendClassifyCapacityErrorParsesResetFromBackendBody(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 7, 10, 1, 55, 0, 0, time.UTC)
	resetAt := now.Add(44 * time.Minute)
	details, ok := (&AgentBackend{}).ClassifyCapacityError(
		&TurnFailedError{
			Status: "failed",
			Body:   `{"error":{"type":"usageLimitExceeded"},"resetAt":1783651140}`,
		},
		nil,
		now,
	)
	if !ok {
		t.Fatal("ClassifyCapacityError() ok = false, want true")
	}
	if details.ResetAt == nil || !details.ResetAt.Equal(resetAt) {
		t.Fatalf("ResetAt = %v, want %s", details.ResetAt, resetAt)
	}
}

func TestCodexCapacityErrorTextDoesNotDuplicateCarrierBody(t *testing.T) {
	t.Parallel()

	body := `{"error":{"type":"usageLimitExceeded"},"resetAt":1783651140}`
	text := codexCapacityErrorText(&TurnFailedError{Status: "failed", Body: body})
	if count := strings.Count(text, body); count != 1 {
		t.Fatalf("backend body appears %d times in %q, want once", count, text)
	}
}

func TestRateLimitsFromCodexPreservesReachedType(t *testing.T) {
	t.Parallel()

	resetAt := time.Date(2026, 7, 10, 2, 39, 0, 0, time.UTC).Unix()
	limits := rateLimitsFromCodex(&RateLimitSnapshot{
		RateLimitReachedType: "primary",
		Primary:              &RateLimitWindow{UsedPercent: 100, ResetsAt: &resetAt},
	})
	if limits == nil || limits.ReachedType != "primary" {
		t.Fatalf("RateLimits = %#v, want reached type", limits)
	}
	if limits.Primary == nil || limits.Primary.Status != telemetry.RateLimitStatusExhausted {
		t.Fatalf("Primary = %#v, want exhausted", limits.Primary)
	}
	if limits.Primary.ObservedAt == nil {
		t.Fatalf("Primary.ObservedAt = nil, want observation timestamp")
	}
}

func TestClassifyCapacityErrorTransportAndProtocol(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"transport closed during turn", fmt.Errorf("read turn notification: %w", io.EOF), true},
		{"partial response", io.ErrUnexpectedEOF, true},
		{"closed pipe", io.ErrClosedPipe, true},
		{"invalid frame", fmt.Errorf("decode notification: %w", ErrInvalidFrame), true},
		{"invalid request", &ResponseError{Request: "turn/start", Code: -32600, Message: "invalid request"}, true},
		{"internal RPC failure", &ResponseError{Request: "turn/start", Code: -32603, Message: "internal error"}, true},
		{"domain rejection", &ResponseError{Request: "turn/start", Code: -32000, Message: "invalid model"}, false},
		{"invalid model parameter", &ResponseError{Request: "turn/start", Code: -32602, Message: "invalid model"}, false},
		{"ordinary failure", errors.New("agent did not produce a diagnosis"), false},
		{"operator cancellation", errors.Join(context.Canceled, io.EOF), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			details, got := ClassifyCapacityError(tt.err, nil, time.Now())
			if got != tt.want || got && details.Type != backendcapacity.ErrorTypeTransientOverload {
				t.Fatalf("classification = %+v, %v", details, got)
			}
		})
	}
}

func TestCodexUsageWindows(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, raw, kind string
		want            *float64
	}{
		{"weekly", `{"secondary":{"usedPercent":40,"windowDurationMins":10080,"resetsAt":1999999999}}`, "weekly", usagePercent(40)},
		{"five hour", `{"primary":{"usedPercent":85.5,"windowDurationMins":300}}`, "five_hour", usagePercent(85.5)},
		{"zero", `{"primary":{"usedPercent":0}}`, "primary", usagePercent(0)},
		{"unknown", `{"secondary":{}}`, "secondary", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var payload rateLimitSnapshotPayload
			if err := json.Unmarshal([]byte(test.raw), &payload); err != nil {
				t.Fatal(err)
			}
			usage := &runner.ProviderUsage{}
			usage.Observe("codex", rateLimitsFromCodex(payload.snapshot()))
			windows := usage.Windows("codex")
			if len(windows) != 1 || windows[0].Kind != test.kind || windows[0].ObservedAt.IsZero() {
				t.Fatalf("windows = %+v", windows)
			}
			if (test.want == nil) != (windows[0].PercentUsed == nil) || test.want != nil && *windows[0].PercentUsed != *test.want {
				t.Fatalf("percent = %v, want %v", windows[0].PercentUsed, test.want)
			}
			if test.kind == "weekly" && windows[0].ResetAt.Unix() != 1999999999 {
				t.Fatalf("reset = %v", windows[0].ResetAt)
			}
		})
	}
}

func usagePercent(value float64) *float64 { return &value }
