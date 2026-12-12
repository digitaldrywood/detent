package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"reflect"
	"time"

	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
)

const (
	defaultProviderUsagePollInterval    = time.Hour
	defaultProviderCapacityFileInterval = 15 * time.Second
	defaultProviderUsagePollTimeout     = 15 * time.Second
	providerAvailabilityMaxAge          = runner.ProviderAvailabilityMaxAge
)

type providerWorkflowObservation struct {
	project globalconfig.Project
	config  workflowconfig.Config
}

type providerCapacityFileObservation struct {
	path      string
	reports   []providercapacity.Report
	lastError string
}

type providerUsagePoller struct {
	publishConfigs       func(*providerConfigurationSnapshot)
	workflows            map[string]providerWorkflowObservation
	backends             []workflowconfig.AgentBackend
	routes               []runnerProviderRoute
	capacityFile         providerCapacityFileObservation
	configuration        func() globalconfig.Config
	usage                *runner.ProviderUsage
	loadWorkflow         func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	buildBackend         func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)
	interval             time.Duration
	capacityFileInterval time.Duration
	timeout              time.Duration
	now                  func() time.Time
	jitter               func(time.Duration) time.Duration
	newTimer             func(time.Duration) (<-chan time.Time, func())
	logger               *slog.Logger
}

func runProviderUsagePoller(ctx context.Context, p providerUsagePoller) {
	if p.usage == nil || p.configuration == nil {
		return
	}
	if p.interval <= 0 {
		p.interval = defaultProviderUsagePollInterval
	}
	if p.capacityFileInterval <= 0 {
		p.capacityFileInterval = defaultProviderCapacityFileInterval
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
	if p.newTimer == nil {
		p.newTimer = func(delay time.Duration) (<-chan time.Time, func()) {
			timer := time.NewTimer(delay)
			return timer.C, func() { timer.Stop() }
		}
	}
	if p.buildBackend == nil {
		p.buildBackend = buildAgentBackendContext
	}
	if p.logger == nil {
		p.logger = slog.Default()
	}
	if ctx.Err() != nil {
		return
	}
	p.pollOnce(ctx)
	nextPollAt := p.nextPollTime()
	for {
		delay, capacityFileOnly := p.nextWait(nextPollAt)
		tick, stopTimer := p.newTimer(delay)
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-tick:
			stopTimer()
		}
		if capacityFileOnly && p.now().Before(nextPollAt) {
			p.refreshCapacityFile(ctx)
			continue
		}
		p.pollOnce(ctx)
		nextPollAt = p.nextPollTime()
	}
}

func (p providerUsagePoller) nextPollTime() time.Time {
	delay := p.jitter(p.interval)
	if delay <= 0 {
		delay = p.interval
	}
	return p.now().Add(delay)
}

func (p providerUsagePoller) nextWait(nextPollAt time.Time) (time.Duration, bool) {
	remaining := nextPollAt.Sub(p.now())
	if remaining <= 0 {
		return 0, false
	}
	if p.configuration().Client.ProviderCapacityFile != "" && p.capacityFileInterval < remaining {
		return p.capacityFileInterval, true
	}
	return remaining, false
}

func (p *providerUsagePoller) loadCapacityFile(path string) []providercapacity.Report {
	if path == "" {
		p.capacityFile = providerCapacityFileObservation{}
		return nil
	}
	reports, err := providercapacity.Load(path)
	switch {
	case err == nil:
		p.capacityFile = providerCapacityFileObservation{path: path, reports: reports}
		return reports
	case errors.Is(err, os.ErrNotExist):
		p.capacityFile = providerCapacityFileObservation{}
		return nil
	default:
		errClass := safeProviderPollError(err)
		if p.capacityFile.path != path {
			p.capacityFile = providerCapacityFileObservation{path: path, lastError: errClass}
			p.logger.Warn("provider capacity file load failed", "error", errClass)
			return nil
		}
		if p.capacityFile.lastError != errClass {
			p.capacityFile.lastError = errClass
			p.logger.Warn("provider capacity file load failed", "error", errClass)
		}
		if len(p.capacityFile.reports) > 0 {
			return p.capacityFile.reports
		}
		return nil
	}
}

func (p *providerUsagePoller) refreshCapacityFile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	cfg := p.configuration()
	snapshot := &providerConfigurationSnapshot{
		backends:         p.backends,
		routes:           p.routes,
		capacityFilePath: cfg.Client.ProviderCapacityFile,
		capacityReports:  p.loadCapacityFile(cfg.Client.ProviderCapacityFile),
	}
	if p.publishConfigs != nil {
		p.publishConfigs(snapshot)
	}
}

func (p *providerUsagePoller) pollOnce(ctx context.Context) {
	cfg := p.configuration()
	loader := p.loadWorkflow
	if loader == nil {
		loader = project.LoadWorkflowContext
	}
	workflows := make(map[string]providerWorkflowObservation)
	backends, routes := collectRunnerProviderConfigs(cfg, func(selected globalconfig.Project) (workflowconfig.Config, bool) {
		if ctx.Err() != nil {
			return workflowconfig.Config{}, false
		}
		loadCtx, cancel := context.WithTimeout(ctx, p.timeout)
		defer cancel()
		workflow, err := loader(loadCtx, selected)
		if err == nil {
			err = loadCtx.Err()
		}
		if err == nil {
			workflows[selected.ID] = providerWorkflowObservation{selected, workflow.Config}
			return workflow.Config, true
		}
		if !errors.Is(err, context.Canceled) {
			p.logger.Warn("provider workflow discovery failed", "project", selected.ID, "error", safeProviderPollError(err))
		}
		if cached, ok := p.workflows[selected.ID]; ok && !errors.Is(err, workflowconfig.ErrNoProjectDefinition) && reflect.DeepEqual(cached.project, selected) {
			workflows[selected.ID] = cached
			return cached.config, true
		}
		return workflowconfig.Config{}, false
	})
	if ctx.Err() != nil {
		return
	}
	p.workflows = workflows
	p.backends = backends
	p.routes = routes
	snapshot := &providerConfigurationSnapshot{
		backends:         backends,
		routes:           routes,
		capacityFilePath: cfg.Client.ProviderCapacityFile,
		capacityReports:  p.loadCapacityFile(cfg.Client.ProviderCapacityFile),
	}
	if p.publishConfigs != nil {
		p.publishConfigs(snapshot)
	}
	for _, backendCfg := range backends {
		if ctx.Err() != nil {
			return
		}
		p.pollBackend(ctx, backendCfg)
	}
}

func (p providerUsagePoller) pollBackend(ctx context.Context, backendCfg workflowconfig.AgentBackend) {
	pollCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if pollCtx.Err() != nil {
		return
	}
	backend, err := p.buildBackend(pollCtx, backendCfg)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		p.logger.Warn("provider status poll skipped", "backend", backendCfg.ID, "error", safeProviderPollError(err))
		return
	}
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
