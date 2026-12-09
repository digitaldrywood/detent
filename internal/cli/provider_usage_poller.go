package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"math/big"
	"time"

	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/runner"
)

const (
	defaultProviderUsagePollInterval = time.Hour
	defaultProviderUsagePollTimeout  = 15 * time.Second
	providerAvailabilityMaxAge       = runner.ProviderAvailabilityMaxAge
)

type providerUsagePoller struct {
	configuration func() globalconfig.Config
	usage         *runner.ProviderUsage
	loadWorkflow  func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	buildBackend  func(workflowconfig.AgentBackend) (runner.AgentBackend, error)
	interval      time.Duration
	timeout       time.Duration
	now           func() time.Time
	jitter        func(time.Duration) time.Duration
	logger        *slog.Logger
}

func runProviderUsagePoller(ctx context.Context, p providerUsagePoller) {
	if p.usage == nil || p.configuration == nil {
		return
	}
	if p.interval <= 0 {
		p.interval = defaultProviderUsagePollInterval
	}
	if p.timeout <= 0 {
		p.timeout = defaultProviderUsagePollTimeout
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.jitter == nil {
		p.jitter = jitterProviderPollInterval
	}
	if p.buildBackend == nil {
		p.buildBackend = buildAgentBackend
	}
	if p.logger == nil {
		p.logger = slog.Default()
	}
	if ctx.Err() != nil {
		return
	}
	p.pollOnce(ctx)
	for {
		delay := p.jitter(p.interval)
		if delay <= 0 {
			delay = p.interval
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		p.pollOnce(ctx)
	}
}

func (p providerUsagePoller) pollOnce(ctx context.Context) {
	cfg := p.configuration()
	loadCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	backends, _ := runnerProviderConfigs(loadCtx, cfg, p.loadWorkflow)
	for _, backendCfg := range backends {
		if ctx.Err() != nil {
			return
		}
		if backendCfg.Disabled {
			continue
		}
		p.pollBackend(ctx, backendCfg)
	}
}

func (p providerUsagePoller) pollBackend(ctx context.Context, backendCfg workflowconfig.AgentBackend) {
	backend, err := p.buildBackend(backendCfg)
	if err != nil {
		p.logger.Warn("provider status poll skipped", "backend", backendCfg.ID, "error", safeProviderPollError(err))
		return
	}
	pollCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if err := p.usage.PollProvider(pollCtx, backendCfg, backend, p.now().UTC()); err != nil {
		if ctx.Err() != nil {
			return
		}
		p.logger.Warn("provider status poll failed", "backend", backendCfg.ID, "error", safeProviderPollError(err))
	}
}

func safeProviderPollError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, codex.ErrSubscriptionAuthRequired):
		return "auth_required"
	case errors.Is(err, codex.ErrResponseError):
		return "provider_rpc_error"
	case errors.Is(err, codex.ErrTransportClose):
		return "transport_closed"
	default:
		return runner.SafeProviderErrorClass(err)
	}
}

func jitterProviderPollInterval(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	spread := base / 10
	if spread <= 0 {
		return base
	}
	offset, err := rand.Int(rand.Reader, big.NewInt(int64(2*spread)))
	if err != nil {
		return base
	}
	return base - spread + time.Duration(offset.Int64())
}
