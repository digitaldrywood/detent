package claudecode

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"time"

	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
)

const (
	defaultMaxScanTokenSize = 10 * 1024 * 1024
	defaultStderrTailBytes  = 64 * 1024
)

var (
	ErrNilCommand     = errors.New("claude command factory returned nil command")
	ErrMissingResult  = errors.New("claude result event missing")
	ErrStreamStalled  = sessiontimeout.ErrIdle
	ErrTurnFailed     = errors.New("claude turn failed")
	ErrUpdateRejected = errors.New("claude update rejected")
)

type CommandFactory func(context.Context) *exec.Cmd

type CommandFactoryWithArgs func(context.Context, []string) *exec.Cmd

type Options struct {
	IsolationPolicy        func() (isolation.Policy, error)
	CommandFactory         CommandFactory
	CommandFactoryWithArgs CommandFactoryWithArgs
	PermissionMode         string
	Effort                 string
	AllowedTools           []string
	DisallowedTools        []string
	IncludePartialMessages bool
	ExtraArgs              []string
	TurnTimeout            time.Duration
	StallTimeout           time.Duration
	MaxScanTokenSize       int
	StderrTailBytes        int
	Command                string
	ConfigDir              string
	UsageEndpoint          string
	HTTPClient             *http.Client
	KeychainLookup         func(context.Context, string) string
}

type AgentBackend struct {
	options     Options
	toolConfig  string
	toolAddress string
	toolNames   []string
}

var _ runner.AgentBackend = (*AgentBackend)(nil)
var _ runner.AgentToolBackend = (*AgentBackend)(nil)
var _ runner.AgentResumeVerifier = (*AgentBackend)(nil)

func NewAgentBackend(options Options) (*AgentBackend, error) {
	if options.CommandFactory == nil && options.CommandFactoryWithArgs == nil {
		options.CommandFactory = defaultCommandFactory
	}
	if options.MaxScanTokenSize <= 0 {
		options.MaxScanTokenSize = defaultMaxScanTokenSize
	}
	if options.StderrTailBytes <= 0 {
		options.StderrTailBytes = defaultStderrTailBytes
	}
	return &AgentBackend{options: options}, nil
}

func defaultCommandFactory(ctx context.Context) *exec.Cmd {
	return exec.CommandContext(contextOrBackground(ctx), "claude")
}

func (*AgentBackend) VerifyResume(_ context.Context, _ runner.AgentProcessRequest, resume runner.AgentResume) error {
	if resume.SessionID == "" {
		return runner.ErrAgentResumeUnsupported
	}
	return nil
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
