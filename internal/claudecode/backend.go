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

type resumeUnavailableError struct{}

func (resumeUnavailableError) Error() string { return "claude resume session unavailable" }

func (resumeUnavailableError) Unwrap() error { return runner.ErrAgentResumeUnavailable }

var (
	ErrNilCommand              = errors.New("claude command factory returned nil command")
	ErrMissingResult           = errors.New("claude result event missing")
	ErrResumeUnavailable error = resumeUnavailableError{}
	ErrStreamStalled           = sessiontimeout.ErrIdle
	ErrTurnFailed              = errors.New("claude turn failed")
	ErrUpdateRejected          = errors.New("claude update rejected")
)

type CommandFactory func(context.Context) *exec.Cmd

type CommandFactoryWithArgs func(context.Context, []string) *exec.Cmd

type Profile struct {
	ConfigDir               string
	HomeDir                 string
	DisableDefaultConfigDir bool
	IgnoreAmbientConfigDir  bool
}

type Options struct {
	IsolationPolicy         func() (isolation.Policy, error)
	CommandFactory          CommandFactory
	CommandFactoryWithArgs  CommandFactoryWithArgs
	PermissionMode          string
	Effort                  string
	AllowedTools            []string
	DisallowedTools         []string
	IncludePartialMessages  bool
	ExtraArgs               []string
	TurnTimeout             time.Duration
	StallTimeout            time.Duration
	TimeoutContext          func(context.Context, time.Duration, error) (context.Context, context.CancelFunc)
	MaxScanTokenSize        int
	StderrTailBytes         int
	ConfigDir               string
	HomeDir                 string
	DisableDefaultConfigDir bool
	IgnoreAmbientConfigDir  bool
	ResolveProfile          func(context.Context) Profile
	CapacityAccount         string
	UnknownCredentialSource bool
	UsageURL                string
	HTTPClient              *http.Client
	ReadKeychain            func(ctx context.Context, service string) ([]byte, error)
	Now                     func() time.Time
}

type AgentBackend struct {
	options        Options
	toolConfig     string
	toolAddress    string
	toolNames      []string
	waitAndCleanup func(context.Context, *exec.Cmd, int, time.Time) error
}

var _ runner.AgentBackend = (*AgentBackend)(nil)
var _ runner.AgentToolBackend = (*AgentBackend)(nil)
var _ runner.AgentResumeVerifier = (*AgentBackend)(nil)
var _ runner.AgentCapacityReader = (*AgentBackend)(nil)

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

func (b *AgentBackend) VerifyResume(ctx context.Context, process runner.AgentProcessRequest, resume runner.AgentResume) error {
	return b.verifyResume(ctx, process, resume)
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
