package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
)

func runnerProviderReports(ctx context.Context, configuration func() globalconfig.Config, account string, now func() time.Time, models func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error), status func(context.Context, workflowconfig.AgentBackend) (runner.AgentProviderStatus, error), usage ...*runner.ProviderUsage) func() ([]providercapacity.Report, error) {
	account = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(account)))
	account = strings.Trim(account, "_.-")
	if len(account) > 64 {
		account = account[:64]
	}
	if account == "" {
		account = "runner"
	}
	return func() ([]providercapacity.Report, error) {
		cfg := configuration()
		backends, routes := runnerProviderConfigs(ctx, cfg)
		if cfg.Client.ProviderCapacityFile != "" {
			reports, err := providercapacity.Load(cfg.Client.ProviderCapacityFile)
			if err != nil {
				return nil, err
			}
			for i := range reports {
				for _, backend := range backends {
					if backend.ID != reports[i].Backend {
						continue
					}
					identity := workflowconfig.ProviderIdentity(backend)
					if slices.ContainsFunc(reports[i].LocalBackends, func(existing providercapacity.LocalBackend) bool { return existing.Identity == identity }) {
						continue
					}
					reports[i].LocalBackends = append(reports[i].LocalBackends, providercapacity.LocalBackend{
						Identity: identity,
						Models:   slices.Clone(reports[i].Models),
					})
				}
			}
			reports = withProviderStatus(ctx, reports, backends, now().UTC(), status, usage)
			reports = withProviderUsage(reports, usage)
			return reports, providercapacity.Validate(reports)
		}
		var reports []providercapacity.Report
		var catalogErrors []error
		for _, backend := range backends {
			catalog, err := models(ctx, backend)
			if err != nil {
				catalogErrors = append(catalogErrors, fmt.Errorf("provider models for backend %s: %w", backend.ID, err))
				continue
			}
			identity := workflowconfig.ProviderIdentity(backend)
			report := providercapacity.Report{Provider: runnerProviderName(backend), Backend: backend.ID, AccountAlias: account, Availability: "unknown"}
			index := slices.IndexFunc(reports, func(existing providercapacity.Report) bool { return existing.Backend == backend.ID })
			if index >= 0 {
				report = reports[index]
			}
			localIndex := slices.IndexFunc(report.LocalBackends, func(existing providercapacity.LocalBackend) bool { return existing.Identity == identity })
			local := providercapacity.LocalBackend{Identity: identity}
			if localIndex >= 0 {
				local = report.LocalBackends[localIndex]
			}
			for _, model := range catalog {
				for _, id := range []string{model.ID, model.Model} {
					if id != "" && !slices.Contains(local.Models, id) {
						local.Models = append(local.Models, id)
					}
				}
			}
			for _, route := range routes {
				if route.BackendID == backend.ID && route.Identity == identity && !slices.Contains(local.Models, route.Model) {
					local.Models = append(local.Models, route.Model)
				}
			}
			if !slices.Contains(local.Models, "provider_default") {
				local.Models = append(local.Models, "provider_default")
			}
			for _, id := range local.Models {
				if !slices.Contains(report.Models, id) {
					report.Models = append(report.Models, id)
				}
			}
			if localIndex >= 0 {
				report.LocalBackends[localIndex] = local
			} else {
				report.LocalBackends = append(report.LocalBackends, local)
			}
			report.ObservedAt = now().UTC()
			if index >= 0 {
				reports[index] = report
			} else {
				reports = append(reports, report)
			}
		}
		if len(reports) == 0 && len(catalogErrors) > 0 {
			return nil, fmt.Errorf("%w: %w", providercapacity.ErrCatalogUnavailable, errors.Join(catalogErrors...))
		}
		reports = withProviderStatus(ctx, reports, backends, now().UTC(), status, usage)
		reports = withProviderUsage(reports, usage)
		return reports, providercapacity.Validate(reports)
	}
}

func runnerProviderName(backend workflowconfig.AgentBackend) string {
	return workflowconfig.ProviderName(backend)
}
func runnerProviderCompatible(a, b workflowconfig.AgentBackend) bool {
	return workflowconfig.ProviderCompatible(a, b)
}
func runnerProviderCommandIdentity(backend workflowconfig.AgentBackend) string {
	return workflowconfig.ProviderCommandIdentity(backend)
}

type runnerProviderRoute struct {
	BackendID string
	Identity  string
	Model     string
}

func runnerProviderConfigs(ctx context.Context, cfg globalconfig.Config) ([]workflowconfig.AgentBackend, []runnerProviderRoute) {
	var workflows []workflowconfig.Config
	if len(cfg.Projects) == 0 {
		workflows = append(workflows, workflowconfig.Default().WithAgentDefaults(cfg.Global.Agents, cfg.Global.Budget))
	}
	for _, selected := range project.ManagerConfigFromGlobal(cfg).Projects {
		workflow, err := project.LoadWorkflowContext(ctx, selected)
		if err != nil {
			slog.Warn("Runner provider project definition unavailable", "project", selected.ID, "error", err)
			continue
		}
		workflows = append(workflows, workflow.Config)
	}
	var backends []workflowconfig.AgentBackend
	var routes []runnerProviderRoute
	for _, workflow := range workflows {
		configured := workflow.AgentBackendConfigs()
		for _, backend := range configured {
			if backend.Disabled {
				continue
			}
			if !slices.ContainsFunc(backends, func(existing workflowconfig.AgentBackend) bool { return reflect.DeepEqual(existing, backend) }) {
				backends = append(backends, backend)
			}
		}
		for _, route := range workflow.AgentRouteConfigs() {
			if route.Disabled || route.Model == "" {
				continue
			}
			local := slices.IndexFunc(configured, func(backend workflowconfig.AgentBackend) bool {
				return backend.ID == route.Backend && !backend.Disabled
			})
			if local >= 0 {
				routes = append(routes, runnerProviderRoute{
					BackendID: route.Backend,
					Identity:  workflowconfig.ProviderIdentity(configured[local]),
					Model:     route.Model,
				})
			}
		}
	}
	return backends, routes
}

func runnerProviderModels(ctx context.Context, cfg workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
	backend, err := buildAgentBackend(cfg)
	if err != nil {
		return nil, err
	}
	if provider, ok := backend.(runner.AgentModelCatalogProvider); ok {
		return provider.ListModels(ctx, runner.AgentProcessRequest{})
	}
	return nil, nil
}

func withProviderUsage(reports []providercapacity.Report, usage []*runner.ProviderUsage) []providercapacity.Report {
	for i := range reports {
		if len(usage) > 0 && usage[0] != nil {
			reports[i].Billing = usage[0].Billing(reports[i].Backend)
			if identity := usage[0].AccountIdentity(reports[i].Backend); identity != "" {
				if reports[i].AccountIdentity != "" && reports[i].AccountIdentity != identity {
					reports[i].UsageWindows = nil
				}
				reports[i].AccountIdentity = identity
			}
			if windows := usage[0].Windows(reports[i].Backend); len(windows) > 0 {
				reports[i].UsageWindows = windows
			}
		}
		reports[i].Billing = reports[i].BillingBasis()
		if reports[i].Billing == "api_key" || reports[i].AccountIdentity == providercapacity.AccountIdentityUnauthenticated {
			reports[i].UsageWindows = nil
		}
	}
	return reports
}

func runnerProviderStatus(ctx context.Context, cfg workflowconfig.AgentBackend) (runner.AgentProviderStatus, error) {
	backend, err := buildAgentBackend(cfg)
	if err != nil {
		return runner.AgentProviderStatus{Billing: "unknown"}, err
	}
	if provider, ok := backend.(runner.AgentStatusProvider); ok {
		return provider.ProviderStatus(ctx, runner.AgentProcessRequest{})
	}
	if provider, ok := backend.(runner.AgentBillingProvider); ok {
		billing, err := provider.BillingBasis(ctx, runner.AgentProcessRequest{})
		return runner.AgentProviderStatus{Billing: billing}, err
	}
	return runner.AgentProviderStatus{Billing: "unknown"}, nil
}

const providerStatusProbeTimeout = 10 * time.Second

func withProviderStatus(ctx context.Context, reports []providercapacity.Report, backends []workflowconfig.AgentBackend, now time.Time, probe func(context.Context, workflowconfig.AgentBackend) (runner.AgentProviderStatus, error), usage []*runner.ProviderUsage) []providercapacity.Report {
	if probe == nil {
		return reports
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, providerStatusProbeTimeout)
	defer cancel()
	var tracker *runner.ProviderUsage
	if len(usage) > 0 {
		tracker = usage[0]
	}
	type probeResult struct {
		status runner.AgentProviderStatus
		probed bool
		ok     bool
	}
	results := make([]probeResult, len(reports))
	var wg sync.WaitGroup
	for i := range reports {
		if tracker != nil && tracker.StatusProbeFresh(reports[i].Backend, now) {
			continue
		}
		var matched *workflowconfig.AgentBackend
		for j := range backends {
			if backends[j].ID == reports[i].Backend && !backends[j].Disabled {
				matched = &backends[j]
				break
			}
		}
		if matched == nil {
			continue
		}
		wg.Add(1)
		go func(index int, backend workflowconfig.AgentBackend) {
			defer wg.Done()
			observed, err := probe(probeCtx, backend)
			if err == nil {
				results[index] = probeResult{status: observed, probed: true, ok: true}
			} else if ctx.Err() == nil {
				results[index] = probeResult{probed: true}
			}
		}(i, *matched)
	}
	wg.Wait()
	for i := range reports {
		if results[i].probed && tracker != nil {
			tracker.MarkStatusProbed(reports[i].Backend, now)
		}
		if !results[i].ok {
			if results[i].probed {
				if tracker != nil {
					tracker.ObserveStatus(reports[i].Backend, runner.AgentProviderStatus{Billing: "unknown"})
				} else {
					reports[i].Billing = "unknown"
					reports[i].AccountIdentity = ""
				}
			} else if tracker == nil {
				reports[i].Billing = reports[i].BillingBasis()
			}
			continue
		}
		observed := results[i].status
		if !providercapacity.ValidBilling(observed.Billing) || observed.Billing == "" {
			observed.Billing = "unknown"
		}
		observed.AccountIdentity = providercapacity.SanitizeAccountIdentity(observed.AccountIdentity)
		if tracker != nil {
			tracker.ObserveStatus(reports[i].Backend, observed)
			continue
		}
		prevIdentity := reports[i].AccountIdentity
		reports[i].Billing = observed.Billing
		reports[i].AccountIdentity = observed.AccountIdentity
		if observed.AccountIdentity == providercapacity.AccountIdentityUnauthenticated || (prevIdentity != "" && prevIdentity != observed.AccountIdentity) {
			reports[i].UsageWindows = nil
		}
		if observed.RateLimits != nil && observed.AccountIdentity != providercapacity.AccountIdentityUnauthenticated {
			tmp := &runner.ProviderUsage{}
			tmp.Observe(reports[i].Backend, observed.RateLimits)
			reports[i].UsageWindows = tmp.Windows(reports[i].Backend)
		}
	}
	return reports
}
