package claudecode

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

var claudeCapacityRules = backendcapacity.Rules{
	Kinds: []string{
		"rate_limit_error",
		"usage_limit_exceeded",
		"quota_exceeded",
		"rateLimitExceeded",
		"RESOURCE_EXHAUSTED",
		"dailyLimitExceeded",
	},
	Phrases: []string{
		"usage limit reached",
		"rate limit reached",
		"you've hit your limit",
		"you've hit your session limit",
		"quota exceeded",
	},
	RequireReset: true,
}

var claudeOverloadRules = backendcapacity.Rules{
	Kinds: []string{
		"overloaded_error",
		"serverOverloaded",
	},
	Phrases: []string{
		"model is at capacity",
		"model at capacity",
		"server overloaded",
		"temporarily overloaded",
	},
	HTTP5xx: true,
}

func (b *AgentBackend) ClassifyCapacityError(err error, limits *telemetry.RateLimits, now time.Time) (backendcapacity.Details, bool) {
	if b == nil || err == nil {
		return backendcapacity.Details{}, false
	}
	return ClassifyCapacityError(err, limits, now)
}

func ClassifyCapacityError(err error, limits *telemetry.RateLimits, now time.Time) (backendcapacity.Details, bool) {
	if err == nil {
		return backendcapacity.Details{}, false
	}
	if errors.Is(err, context.Canceled) && !errors.Is(err, sessiontimeout.ErrIdle) {
		return backendcapacity.Details{}, false
	}
	var handshakeErr *sandboxHandshakeError
	if errors.As(err, &handshakeErr) && (errors.Is(handshakeErr.err, context.DeadlineExceeded) || errors.Is(err, sessiontimeout.ErrIdle)) {
		return backendcapacity.Details{
			Type:    backendcapacity.ErrorTypeTransientOverload,
			Kind:    backendcapacity.StartupTimeoutKind,
			Reason:  "claude isolation handshake timed out",
			Trigger: strings.TrimSpace(err.Error()),
		}, true
	}
	var startErr *startupError
	if errors.As(err, &startErr) && !isDefinitiveHandshakeError(err) && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sessiontimeout.ErrIdle)) {
		return backendcapacity.Details{
			Type:    backendcapacity.ErrorTypeTransientOverload,
			Kind:    backendcapacity.StartupTimeoutKind,
			Reason:  "claude startup timed out",
			Trigger: strings.TrimSpace(err.Error()),
		}, true
	}
	if details, ok := backendcapacity.ClassifyTransientOverload(err.Error(), claudeOverloadRules); ok {
		return details, true
	}
	details, ok := backendcapacity.Classify(err.Error(), claudeCapacityResetAt(limits), now, claudeCapacityRules)
	if ok && strings.Contains(strings.ToLower(err.Error()), "session limit") {
		details.Reason = "subscription window exhausted"
	}
	return details, ok
}

func (b *AgentBackend) CapacityStatus(limits *telemetry.RateLimits) (runner.CapacityStatus, bool) {
	if b == nil {
		return runner.CapacityStatus{}, false
	}
	return CapacityStatus(limits)
}

func CapacityStatus(limits *telemetry.RateLimits) (runner.CapacityStatus, bool) {
	if limits == nil {
		return runner.CapacityStatus{}, false
	}
	return runner.CapacityStatus{Available: true, Detail: "Provider usage is diagnostic only"}, true
}

func claudeCapacityResetAt(limits *telemetry.RateLimits) *time.Time {
	if limits == nil {
		return nil
	}
	buckets := []*telemetry.RateLimitBucket{limits.Primary, limits.Secondary}
	reachedType := strings.TrimSpace(limits.ReachedType)
	if reachedType != "" && !strings.EqualFold(reachedType, "five_hour") {
		buckets[0], buckets[1] = buckets[1], buckets[0]
	}
	for _, bucket := range buckets {
		if bucket == nil || bucket.ResetAt == nil || bucket.Status != telemetry.RateLimitStatusExhausted {
			continue
		}
		resetAt := bucket.ResetAt.UTC()
		return &resetAt
	}
	for _, bucket := range buckets {
		if bucket == nil || bucket.ResetAt == nil {
			continue
		}
		resetAt := bucket.ResetAt.UTC()
		return &resetAt
	}
	return nil
}
