package providerprobe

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
	DefaultPollInterval         = time.Hour
	DefaultCatalogRetryInterval = 30 * time.Second
	DefaultCapacityFileInterval = 15 * time.Second
	DefaultPollTimeout          = 15 * time.Second
	providerAvailabilityMaxAge  = runner.ProviderAvailabilityMaxAge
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

type Poller struct {
	PublishConfigs          func(*ConfigurationSnapshot)
	workflows               map[string]providerWorkflowObservation
	backends                []workflowconfig.AgentBackend
	routes                  []Route
	capacityFile            providerCapacityFileObservation
	Configuration           func() globalconfig.Config
	Usage                   *runner.ProviderUsage
	LoadWorkflow            func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	BuildBackend            func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)
	Interval                time.Duration
	CatalogRetryInterval    time.Duration
	catalogRetryAttempts    int
	workflowDiscoveryFailed bool
	CapacityFileInterval    time.Duration
	Timeout                 time.Duration
	Now                     func() time.Time
	Jitter                  func(time.Duration) time.Duration
	NewTimer                func(time.Duration) (<-chan time.Time, func())
	Logger                  *slog.Logger
}

func RunPoller(ctx context.Context, p Poller) {
	if p.Usage == nil || p.Configuration == nil {
		return
	}
	if p.Interval <= 0 {
		p.Interval = DefaultPollInterval
	}
	if p.CatalogRetryInterval <= 0 {
		p.CatalogRetryInterval = DefaultCatalogRetryInterval
	}
	if p.CapacityFileInterval <= 0 {
		p.CapacityFileInterval = DefaultCapacityFileInterval
	}
	if p.Timeout <= 0 {
		p.Timeout = DefaultPollTimeout
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.Jitter == nil {
		p.Jitter = jitterProviderPollInterval
	}
	if p.NewTimer == nil {
		p.NewTimer = func(delay time.Duration) (<-chan time.Time, func()) {
			timer := time.NewTimer(delay)
			return timer.C, func() { timer.Stop() }
		}
	}
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	if ctx.Err() != nil {
		return
	}
	p.PollOnce(ctx)
	nextPollAt := p.nextPollTime()
	nextCatalogRetryAt := p.scheduleCatalogRetry()
	for {
		delay, action := p.nextWait(nextPollAt, nextCatalogRetryAt)
		tick, stopTimer := p.NewTimer(delay)
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-tick:
			stopTimer()
		}
		if action == pollWaitCapacityFile && p.Now().Before(nextPollAt) {
			p.refreshCapacityFile(ctx)
			continue
		}
		if action == pollWaitCatalogRetry && p.Now().Before(nextPollAt) {
			p.pollPendingCatalogs(ctx)
			nextCatalogRetryAt = p.scheduleCatalogRetry()
			continue
		}
		p.PollOnce(ctx)
		nextPollAt = p.nextPollTime()
		nextCatalogRetryAt = p.scheduleCatalogRetry()
	}
}

func (p Poller) nextPollTime() time.Time {
	delay := p.Jitter(p.Interval)
	if delay <= 0 {
		delay = p.Interval
	}
	return p.Now().Add(delay)
}

func (p *Poller) scheduleCatalogRetry() time.Time {
	if !p.hasPendingCatalogRetry() {
		p.catalogRetryAttempts = 0
		return time.Time{}
	}
	p.catalogRetryAttempts++
	delay := p.CatalogRetryInterval
	for i := 1; i < p.catalogRetryAttempts && delay < p.Interval; i++ {
		if delay > p.Interval/2 {
			delay = p.Interval
			break
		}
		delay *= 2
	}
	if delay > p.Interval {
		delay = p.Interval
	}
	if jittered := p.Jitter(delay); jittered > 0 {
		delay = jittered
	}
	return p.Now().Add(delay)
}

func (p Poller) hasPendingCatalogRetry() bool {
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

func (p Poller) backendNeedsCatalogRetry(backendCfg workflowconfig.AgentBackend) bool {
	if !backendSupportsModelCatalog(backendCfg) {
		return false
	}
	_, ok, err := p.Usage.ModelCatalogStatus(backendCfg.ID, workflowconfig.ProviderIdentity(backendCfg))
	if ok || err == nil {
		return false
	}
	return !errors.Is(err, runner.ErrSubscriptionAuthRequired)
}

func (p *Poller) pollPendingCatalogs(ctx context.Context) {
	if p.workflowDiscoveryFailed {
		p.PollOnce(ctx)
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

func (p Poller) nextWait(nextPollAt, nextCatalogRetryAt time.Time) (time.Duration, providerPollWaitAction) {
	now := p.Now()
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
	if p.Configuration().Client.ProviderCapacityFile != "" && p.CapacityFileInterval < delay {
		return p.CapacityFileInterval, pollWaitCapacityFile
	}
	return delay, action
}

func (p *Poller) loadCapacityFile(path string) []providercapacity.Report {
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
			p.Logger.Warn("provider capacity file load failed", "error", errClass)
			return nil
		}
		if p.capacityFile.lastError != errClass {
			p.capacityFile.lastError = errClass
			p.Logger.Warn("provider capacity file load failed", "error", errClass)
		}
		if len(p.capacityFile.reports) > 0 {
			return p.capacityFile.reports
		}
		return nil
	}
}

func (p *Poller) refreshCapacityFile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	cfg := p.Configuration()
	snapshot := &ConfigurationSnapshot{
		Backends:         p.backends,
		Routes:           p.routes,
		CapacityFilePath: cfg.Client.ProviderCapacityFile,
		CapacityReports:  p.loadCapacityFile(cfg.Client.ProviderCapacityFile),
	}
	if p.PublishConfigs != nil {
		p.PublishConfigs(snapshot)
	}
}

func (p *Poller) PollOnce(ctx context.Context) {
	cfg := p.Configuration()
	loader := p.LoadWorkflow
	if loader == nil {
		loader = project.LoadWorkflowContext
	}
	workflows := make(map[string]providerWorkflowObservation)
	workflowDiscoveryFailed := false
	backends, routes := collectRunnerProviderConfigs(cfg, func(selected globalconfig.Project) (workflowconfig.Config, bool) {
		if ctx.Err() != nil {
			return workflowconfig.Config{}, false
		}
		loadCtx, cancel := context.WithTimeout(ctx, p.Timeout)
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
			p.Logger.Warn("provider workflow discovery failed", "project", selected.ID, "error", safeProviderPollError(err))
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
	snapshot := &ConfigurationSnapshot{
		Backends:         backends,
		Routes:           routes,
		CapacityFilePath: cfg.Client.ProviderCapacityFile,
		CapacityReports:  p.loadCapacityFile(cfg.Client.ProviderCapacityFile),
	}
	if p.PublishConfigs != nil {
		p.PublishConfigs(snapshot)
	}
	for _, backendCfg := range backends {
		if ctx.Err() != nil {
			return
		}
		p.pollBackend(ctx, backendCfg)
	}
}

func (p Poller) pollBackend(ctx context.Context, backendCfg workflowconfig.AgentBackend) {
	pollCtx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	if pollCtx.Err() != nil {
		return
	}
	if p.BuildBackend == nil {
		return
	}
	backend, err := p.BuildBackend(pollCtx, backendCfg)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if backendSupportsModelCatalog(backendCfg) {
			p.Usage.ObserveModelCatalogError(backendCfg.ID, workflowconfig.ProviderIdentity(backendCfg), err, p.Now().UTC())
		}
		p.Logger.Warn("provider status poll skipped", "backend", backendCfg.ID, "error", safeProviderPollError(err))
		return
	}
	if err := p.Usage.PollProvider(pollCtx, backendCfg, backend, p.Now().UTC()); err != nil {
		if ctx.Err() != nil {
			return
		}
		p.Logger.Warn("provider status poll failed", "backend", backendCfg.ID, "error", safeProviderPollError(err))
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
