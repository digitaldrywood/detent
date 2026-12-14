package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const (
	BackendKind      = "antigravity"
	readOnlySettings = `{"permissions":{"deny":["command(*)","write_file(*)"]}}`
)

type Options struct {
	BackendID       string
	CapacityProfile string
	CommandFactory  func(context.Context, []string) *exec.Cmd
	IsolationPolicy func() (isolation.Policy, error)
	Home            string
	Provider        string
	Effort          string
	TurnTimeout     time.Duration
	StallTimeout    time.Duration
	Now             func() time.Time
}

type AgentBackend struct {
	options                     Options
	toolDirectory               string
	emptyConversationIDAttempts int
	retryWait                   func(context.Context, time.Duration) error
}

var _ runner.AgentBackend = (*AgentBackend)(nil)
var _ runner.AgentResumeVerifier = (*AgentBackend)(nil)
var _ runner.AgentToolBackend = (*AgentBackend)(nil)
var _ runner.AgentCapacityReader = (*AgentBackend)(nil)
var _ runner.AgentBillingProvider = (*AgentBackend)(nil)
var _ runner.AgentAccountProvider = (*AgentBackend)(nil)

func NewAgentBackend(options Options) (*AgentBackend, error) {
	if options.CommandFactory == nil {
		return nil, errors.New("antigravity command factory is required")
	}
	if options.Home != "" && !filepath.IsAbs(options.Home) {
		return nil, errors.New("antigravity home must be an absolute path")
	}
	return &AgentBackend{options: options}, nil
}

func (*AgentBackend) VerifyResume(context.Context, runner.AgentProcessRequest, runner.AgentResume) error {
	return runner.ErrAgentResumeUnsupported
}

type infrastructureError struct {
	err                 error
	startup             bool
	provider            bool
	emptyConversationID bool
}

func (e *infrastructureError) Error() string { return e.err.Error() }
func (e *infrastructureError) Unwrap() error { return e.err }

var antigravityCapacityRules = backendcapacity.Rules{
	Kinds: []string{
		"usage_limit_exceeded",
		"rate_limit_exceeded",
		"rateLimitExceeded",
		"RESOURCE_EXHAUSTED",
		"dailyLimitExceeded",
	},
	Phrases: []string{
		"individual quota reached",
		"usage limit reached",
	},
}

func (b *AgentBackend) ClassifyCapacityError(err error, limits *telemetry.RateLimits, now time.Time) (backendcapacity.Details, bool) {
	if b == nil || err == nil {
		return backendcapacity.Details{}, false
	}
	return ClassifyCapacityError(err, limits, now)
}

func ClassifyCapacityError(err error, _ *telemetry.RateLimits, now time.Time) (backendcapacity.Details, bool) {
	if err == nil || errors.Is(err, context.Canceled) {
		return backendcapacity.Details{}, false
	}
	var failure *infrastructureError
	if !errors.As(err, &failure) {
		return backendcapacity.Details{}, false
	}
	if failure.provider {
		if details, ok := backendcapacity.Classify(err.Error(), nil, now, antigravityCapacityRules); ok {
			return details, true
		}
	}
	if errors.Is(err, context.DeadlineExceeded) && !failure.startup {
		return backendcapacity.Details{}, false
	}
	details := backendcapacity.Details{Type: backendcapacity.ErrorTypeTransientOverload, Reason: "Antigravity backend transport or stream unavailable"}
	if failure.startup {
		details.Kind = backendcapacity.StartupFailureKind
		if errors.Is(err, context.DeadlineExceeded) {
			details.Kind = backendcapacity.StartupTimeoutKind
		}
	}
	return details, true
}

func (b *AgentBackend) now() time.Time {
	if b != nil && b.options.Now != nil {
		return b.options.Now().UTC()
	}
	return time.Now().UTC()
}

func (b *AgentBackend) argv(ctx context.Context, req runner.AgentTurnRequest) ([]string, error) {
	if req.Resume.SessionID != "" || req.Resume.ThreadID != "" {
		return nil, runner.ErrAgentResumeUnsupported
	}
	policy, pinned := isolation.FromContext(ctx)
	if !pinned && b.options.IsolationPolicy != nil {
		var err error
		policy, err = b.options.IsolationPolicy()
		if err != nil {
			return nil, &infrastructureError{err: err}
		}
		pinned = true
	}
	if pinned && policy.Tier != isolation.NativeTrusted {
		return nil, &infrastructureError{err: fmt.Errorf("antigravity backend requires native-trusted isolation: %w", isolation.ErrSandboxUnavailable)}
	}
	if req.RequireSubscriptionAuth {
		return nil, runner.ErrSubscriptionAuthRequired
	}
	if req.SupplementalTools && b.toolDirectory == "" {
		return nil, &infrastructureError{err: errors.New("antigravity dynamic tools require RunTurnWithTools")}
	}
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--dangerously-skip-permissions", "--disable-slash-commands"}
	if req.ReadOnly || req.TextOnly {
		args = append(args, "--settings", readOnlySettings)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if effort := b.effort(req); effort != "" && modelEffortSuffix(req.Model) == "" {
		args = append(args, "--effort", effort)
	}
	if b.toolDirectory != "" {
		args = append(args, "--add-dir", b.toolDirectory)
	}
	return append(args, "--print="), nil
}

func modelEffortSuffix(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	for _, tier := range []string{"minimal", "low", "medium", "high", "max"} {
		if strings.HasSuffix(lower, "-"+tier) {
			return tier
		}
	}
	return ""
}

func (b *AgentBackend) effort(req runner.AgentTurnRequest) string {
	if suffix := modelEffortSuffix(req.Model); suffix != "" {
		return suffix
	}
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return b.options.Effort
}

func (b *AgentBackend) provider(req runner.AgentTurnRequest) string {
	if req.ModelProvider != "" {
		return req.ModelProvider
	}
	return b.options.Provider
}
