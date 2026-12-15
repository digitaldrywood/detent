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
	defaultProviderCatalogRetryInterval = 30 * time.Second
	defaultProviderCapacityFileInterval = 15 * time.Second
	defaultProviderUsagePollTimeout     = 15 * time.Second
	providerAvailabilityMaxAge          = runner.ProviderAvailabilityMaxAge
)

type providerPollWaitAction int

const (
	pollWaitFull providerPollWaitAction = iota
	pollWaitCapacityFile
	pollWaitCatalogRetry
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
	publishConfigs          func(*providerConfigurationSnapshot)
	workflows               map[string]providerWorkflowObservation
	backends                []workflowconfig.AgentBackend
	routes                  []runnerProviderRoute
	capacityFile            providerCapacityFileObservation
	configuration           func() globalconfig.Config
	usage                   *runner.ProviderUsage
	loadWorkflow            func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	buildBackend            func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)
	interval                time.Duration
	catalogRetryInterval    time.Duration
	catalogRetryAttempts    int
	workflowDiscoveryFailed bool
	capacityFileInterval    time.Duration
	timeout                 time.Duration
	now                     func() time.Time
	jitter                  func(time.Duration) time.Duration
	newTimer                func(time.Duration) (<-chan time.Time, func())
	logger                  *slog.Logger
}

func runProviderUsagePoller(ctx context.Context, p providerUsagePoller) {
	if p.usage == nil || p.configuration == nil {
		return
	}
	if p.interval <= 0 {
		p.interval = defaultProviderUsagePollInterval
	}
	if p.catalogRetryInterval <= 0 {
		p.catalogRetryInterval = defaultProviderCatalogRetryInterval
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
	nextCatalogRetryAt := p.scheduleCatalogRetry()
	for {
		delay, action := p.nextWait(nextPollAt, nextCatalogRetryAt)
		tick, stopTimer := p.newTimer(delay)
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-tick:
			stopTimer()
		}
		if action == pollWaitCapacityFile && p.now().Before(nextPollAt) {
			p.refreshCapacityFile(ctx)
			continue
		}
		if action == pollWaitCatalogRetry && p.now().Before(nextPollAt) {
			p.pollPendingCatalogs(ctx)
			nextCatalogRetryAt = p.scheduleCatalogRetry()
			continue
		}
		p.pollOnce(ctx)
		nextPollAt = p.nextPollTime()
		nextCatalogRetryAt = p.scheduleCatalogRetry()
	}
}

func (p providerUsagePoller) nextPollTime() time.Time {
	delay := p.jitter(p.interval)
	if delay <= 0 {
		delay = p.interval
	}
	return p.now().Add(delay)
}

func (p *providerUsagePoller) scheduleCatalogRetry() time.Time {
	if !p.hasPendingCatalogRetry() {
		p.catalogRetryAttempts = 0
		return time.Time{}
	}
	p.catalogRetryAttempts++
	delay := p.catalogRetryInterval
	for i := 1; i < p.catalogRetryAttempts && delay < p.interval; i++ {
		if delay > p.interval/2 {
			delay = p.interval
			break
		}
		delay *= 2
	}
	if delay > p.interval {
		delay = p.interval
	}
	if jittered := p.jitter(delay); jittered > 0 {
		delay = jittered
	}
	return p.now().Add(delay)
}

func (p providerUsagePoller) hasPendingCatalogRetry() bool {
	if p.workflowDiscoveryFailed {
		return true
	}
	for _, backendCfg := range p.backends {
		if p.backendNeedsCatalogRetry(backendCfg) {
			return true
		}
	}
	return false
}

func (p providerUsagePoller) backendNeedsCatalogRetry(backendCfg workflowconfig.AgentBackend) bool {
	if !backendSupportsModelCatalog(backendCfg) {
		return false
	}
	_, ok, err := p.usage.ModelCatalogStatus(backendCfg.ID, workflowconfig.ProviderIdentity(backendCfg))
	if ok || err == nil {
		return false
	}
	return !errors.Is(err, runner.ErrSubscriptionAuthRequired)
}

func (p *providerUsagePoller) pollPendingCatalogs(ctx context.Context) {
	if p.workflowDiscoveryFailed {
		p.pollOnce(ctx)
		return
	}
	for _, backendCfg := range p.backends {
		if ctx.Err() != nil {
			return
		}
		if !p.backendNeedsCatalogRetry(backendCfg) {
			continue
		}
		p.pollBackend(ctx, backendCfg)
	}
}

func (p providerUsagePoller) nextWait(nextPollAt, nextCatalogRetryAt time.Time) (time.Duration, providerPollWaitAction) {
	now := p.now()
	remaining := nextPollAt.Sub(now)
	if remaining <= 0 {
		return 0, pollWaitFull
	}
	delay := remaining
	action := pollWaitFull
	if !nextCatalogRetryAt.IsZero() {
		retryRemaining := nextCatalogRetryAt.Sub(now)
		if retryRemaining <= 0 {
			return 0, pollWaitCatalogRetry
		}
		if retryRemaining < delay {
			delay = retryRemaining
			action = pollWaitCatalogRetry
		}
	}
	if p.configuration().Client.ProviderCapacityFile != "" && p.capacityFileInterval < delay {
		return p.capacityFileInterval, pollWaitCapacityFile
	}
	return delay, action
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
	workflowDiscoveryFailed := false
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
		if !errors.Is(err, context.Canceled) && !errors.Is(err, workflowconfig.ErrNoProjectDefinition) {
			workflowDiscoveryFailed = true
		}
		return workflowconfig.Config{}, false
	})
	if ctx.Err() != nil {
		return
	}
	p.workflows = workflows
	p.workflowDiscoveryFailed = workflowDiscoveryFailed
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
		if backendSupportsModelCatalog(backendCfg) {
			p.usage.ObserveModelCatalogError(backendCfg.ID, workflowconfig.ProviderIdentity(backendCfg), err, p.now().UTC())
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
