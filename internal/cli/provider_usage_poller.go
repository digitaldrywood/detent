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
	defaultProviderUsagePollInterval = time.Hour
	defaultProviderUsagePollTimeout  = 15 * time.Second
	providerAvailabilityMaxAge       = runner.ProviderAvailabilityMaxAge
)

type providerWorkflowObservation struct {
	project globalconfig.Project
	config  workflowconfig.Config
}

type providerCapacityFileObservation struct {
	path    string
	reports []providercapacity.Report
}

type providerUsagePoller struct {
	publishConfigs func(*providerConfigurationSnapshot)
	workflows      map[string]providerWorkflowObservation
	capacityFile   providerCapacityFileObservation
	configuration  func() globalconfig.Config
	usage          *runner.ProviderUsage
	loadWorkflow   func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	buildBackend   func(workflowconfig.AgentBackend) (runner.AgentBackend, error)
	interval       time.Duration
	timeout        time.Duration
	now            func() time.Time
	jitter         func(time.Duration) time.Duration
	newTimer       func(time.Duration) (<-chan time.Time, func())
	logger         *slog.Logger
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
	if p.newTimer == nil {
		p.newTimer = func(delay time.Duration) (<-chan time.Time, func()) {
			timer := time.NewTimer(delay)
			return timer.C, func() { timer.Stop() }
		}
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
		tick, stopTimer := p.newTimer(delay)
		select {
		case <-ctx.Done():
			stopTimer()
			return
		case <-tick:
			stopTimer()
		}
		p.pollOnce(ctx)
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
	snapshot := &providerConfigurationSnapshot{
		backends:         backends,
		routes:           routes,
		capacityFilePath: cfg.Client.ProviderCapacityFile,
	}
	if cfg.Client.ProviderCapacityFile != "" {
		reports, err := providercapacity.Load(cfg.Client.ProviderCapacityFile)
		switch {
		case err == nil:
			p.capacityFile = providerCapacityFileObservation{path: cfg.Client.ProviderCapacityFile, reports: reports}
			snapshot.capacityReports = reports
		case errors.Is(err, os.ErrNotExist):
			p.capacityFile = providerCapacityFileObservation{}
		default:
			p.logger.Warn("provider capacity file load failed", "error", safeProviderPollError(err))
			if p.capacityFile.path == cfg.Client.ProviderCapacityFile && len(p.capacityFile.reports) > 0 {
				snapshot.capacityReports = p.capacityFile.reports
			} else {
				snapshot.capacityErr = err
			}
		}
	} else {
		p.capacityFile = providerCapacityFileObservation{}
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
	backend, err := p.buildBackend(backendCfg)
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
