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
	var refreshMu sync.Mutex
	inFlight := make(map[string]bool)
	return func() ([]providercapacity.Report, error) {
		cfg := configuration()
		backends, routes := runnerProviderConfigs(ctx, cfg)
		var tracker *runner.ProviderUsage
		if len(usage) > 0 {
			tracker = usage[0]
		}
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
			if tracker != nil {
				triggerProviderStatusRefresh(ctx, reports, backends, now, status, tracker, &refreshMu, inFlight)
			} else {
				reports = withProviderStatus(ctx, reports, backends, now().UTC(), status, usage)
			}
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
		if tracker != nil {
			triggerProviderStatusRefresh(ctx, reports, backends, now, status, tracker, &refreshMu, inFlight)
		} else {
			reports = withProviderStatus(ctx, reports, backends, now().UTC(), status, usage)
		}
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

func providerStatusKey(backendID, identity string, multiProfile bool) string {
	if !multiProfile || identity == "" {
		return backendID
	}
	return backendID + "\x00" + identity
}

func withProviderUsage(reports []providercapacity.Report, usage []*runner.ProviderUsage) []providercapacity.Report {
	var tracker *runner.ProviderUsage
	if len(usage) > 0 {
		tracker = usage[0]
	}
	for i := range reports {
		if len(reports[i].LocalBackends) > 1 {
			for k := range reports[i].LocalBackends {
				local := &reports[i].LocalBackends[k]
				if tracker != nil {
					key := providerStatusKey(reports[i].Backend, local.Identity, true)
					applyTrackerToLocal(local, tracker, key)
				}
				normalizeLocalBackend(local)
			}
			projectReportProfiles(&reports[i])
			continue
		}
		if tracker != nil {
			reports[i].Billing = tracker.Billing(reports[i].Backend)
			if identity := tracker.AccountIdentity(reports[i].Backend); identity != "" {
				if reports[i].AccountIdentity != "" && reports[i].AccountIdentity != identity {
					reports[i].UsageWindows = nil
				}
				reports[i].AccountIdentity = identity
			}
			if windows := tracker.Windows(reports[i].Backend); len(windows) > 0 {
				reports[i].UsageWindows = windows
			}
		}
		reports[i].Billing = reports[i].BillingBasis()
		if reports[i].Billing == "api_key" || reports[i].AccountIdentity == providercapacity.AccountIdentityUnauthenticated {
			reports[i].UsageWindows = nil
		}
		if len(reports[i].LocalBackends) == 1 {
			reports[i].LocalBackends[0].Billing = reports[i].Billing
			reports[i].LocalBackends[0].AccountIdentity = reports[i].AccountIdentity
			reports[i].LocalBackends[0].UsageWindows = slices.Clone(reports[i].UsageWindows)
		}
		reports[i].Profiles = nil
	}
	return reports
}

func applyTrackerToLocal(local *providercapacity.LocalBackend, tracker *runner.ProviderUsage, key string) {
	local.Billing = tracker.Billing(key)
	if identity := tracker.AccountIdentity(key); identity != "" {
		if local.AccountIdentity != "" && local.AccountIdentity != identity {
			local.UsageWindows = nil
		}
		local.AccountIdentity = identity
	}
	if windows := tracker.Windows(key); len(windows) > 0 {
		local.UsageWindows = windows
	}
}

func normalizeLocalBackend(local *providercapacity.LocalBackend) {
	if !providercapacity.ValidBilling(local.Billing) || local.Billing == "" {
		local.Billing = "unknown"
	}
	local.AccountIdentity = providercapacity.SanitizeAccountIdentity(local.AccountIdentity)
	if local.Billing == "api_key" || local.AccountIdentity == providercapacity.AccountIdentityUnauthenticated {
		local.UsageWindows = nil
	}
}

func projectReportProfiles(report *providercapacity.Report) {
	if len(report.LocalBackends) <= 1 {
		report.Profiles = nil
		report.Billing = report.BillingBasis()
		if report.Billing == "api_key" || report.AccountIdentity == providercapacity.AccountIdentityUnauthenticated {
			report.UsageWindows = nil
		}
		return
	}
	profiles := make([]providercapacity.ProfileStatus, len(report.LocalBackends))
	for i, local := range report.LocalBackends {
		normalizeLocalBackend(&local)
		report.LocalBackends[i] = local
		profiles[i] = providercapacity.ProfileStatus{
			Billing:         local.Billing,
			AccountIdentity: local.AccountIdentity,
			UsageWindows:    slices.Clone(local.UsageWindows),
		}
	}
	allSameIdentity := true
	allSameBilling := true
	allSameWindows := true
	for i := 1; i < len(profiles); i++ {
		if profiles[i].AccountIdentity != profiles[0].AccountIdentity {
			allSameIdentity = false
		}
		if profiles[i].Billing != profiles[0].Billing {
			allSameBilling = false
		}
		if !reflect.DeepEqual(profiles[i].UsageWindows, profiles[0].UsageWindows) {
			allSameWindows = false
		}
	}
	if allSameIdentity && allSameBilling && allSameWindows {
		report.Billing = profiles[0].Billing
		report.AccountIdentity = profiles[0].AccountIdentity
		report.UsageWindows = profiles[0].UsageWindows
		report.Profiles = nil
		return
	}
	if allSameBilling {
		report.Billing = profiles[0].Billing
	} else {
		report.Billing = "unknown"
	}
	report.AccountIdentity = ""
	report.UsageWindows = nil
	report.Profiles = profiles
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

type providerProbeTarget struct {
	reportIndex int
	localIndex  int
	key         string
	backend     workflowconfig.AgentBackend
}

func collectProviderProbeTargets(reports []providercapacity.Report, backends []workflowconfig.AgentBackend) []providerProbeTarget {
	var targets []providerProbeTarget
	for i := range reports {
		if len(reports[i].LocalBackends) > 0 {
			multi := len(reports[i].LocalBackends) > 1
			for k, local := range reports[i].LocalBackends {
				for j := range backends {
					if backends[j].ID == reports[i].Backend && !backends[j].Disabled && workflowconfig.ProviderIdentity(backends[j]) == local.Identity {
						targets = append(targets, providerProbeTarget{
							reportIndex: i,
							localIndex:  k,
							key:         providerStatusKey(reports[i].Backend, local.Identity, multi),
							backend:     backends[j],
						})
						break
					}
				}
			}
			continue
		}
		for j := range backends {
			if backends[j].ID == reports[i].Backend && !backends[j].Disabled {
				targets = append(targets, providerProbeTarget{
					reportIndex: i,
					localIndex:  -1,
					key:         reports[i].Backend,
					backend:     backends[j],
				})
				break
			}
		}
	}
	return targets
}

func triggerProviderStatusRefresh(
	ctx context.Context,
	reports []providercapacity.Report,
	backends []workflowconfig.AgentBackend,
	nowFn func() time.Time,
	probe func(context.Context, workflowconfig.AgentBackend) (runner.AgentProviderStatus, error),
	tracker *runner.ProviderUsage,
	mu *sync.Mutex,
	inFlight map[string]bool,
) {
	if probe == nil || tracker == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	for _, target := range collectProviderProbeTargets(reports, backends) {
		if tracker.StatusProbeFresh(target.key, now) {
			continue
		}
		mu.Lock()
		if inFlight[target.key] {
			mu.Unlock()
			continue
		}
		inFlight[target.key] = true
		mu.Unlock()
		go func(target providerProbeTarget) {
			defer func() {
				mu.Lock()
				delete(inFlight, target.key)
				mu.Unlock()
			}()
			probeCtx, cancel := context.WithTimeout(ctx, providerStatusProbeTimeout)
			defer cancel()
			observed, err := probe(probeCtx, target.backend)
			probeTime := nowFn().UTC()
			if err == nil {
				if !providercapacity.ValidBilling(observed.Billing) || observed.Billing == "" {
					observed.Billing = "unknown"
				}
				observed.AccountIdentity = providercapacity.SanitizeAccountIdentity(observed.AccountIdentity)
				tracker.MarkStatusProbed(target.key, probeTime)
				tracker.ObserveStatus(target.key, observed)
			} else if ctx.Err() == nil {
				tracker.MarkStatusProbed(target.key, probeTime)
				tracker.ObserveStatus(target.key, runner.AgentProviderStatus{Billing: "unknown"})
			}
		}(target)
	}
}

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
	targets := collectProviderProbeTargets(reports, backends)
	type probeResult struct {
		status runner.AgentProviderStatus
		probed bool
		ok     bool
	}
	results := make([]probeResult, len(targets))
	var wg sync.WaitGroup
	for idx, target := range targets {
		if tracker != nil && tracker.StatusProbeFresh(target.key, now) {
			continue
		}
		wg.Add(1)
		go func(resultIndex int, backend workflowconfig.AgentBackend) {
			defer wg.Done()
			observed, err := probe(probeCtx, backend)
			if err == nil {
				results[resultIndex] = probeResult{status: observed, probed: true, ok: true}
			} else if ctx.Err() == nil {
				results[resultIndex] = probeResult{probed: true}
			}
		}(idx, target.backend)
	}
	wg.Wait()
	touchedReports := make(map[int]bool)
	for idx, target := range targets {
		res := results[idx]
		if res.probed && tracker != nil {
			tracker.MarkStatusProbed(target.key, now)
		}
		if !res.ok {
			if res.probed {
				if tracker != nil {
					tracker.ObserveStatus(target.key, runner.AgentProviderStatus{Billing: "unknown"})
				} else if target.localIndex >= 0 && len(reports[target.reportIndex].LocalBackends) > 1 {
					local := &reports[target.reportIndex].LocalBackends[target.localIndex]
					local.Billing = "unknown"
					local.AccountIdentity = ""
					touchedReports[target.reportIndex] = true
				} else {
					reports[target.reportIndex].Billing = "unknown"
					reports[target.reportIndex].AccountIdentity = ""
				}
			} else if tracker == nil && target.localIndex < 0 {
				reports[target.reportIndex].Billing = reports[target.reportIndex].BillingBasis()
			}
			continue
		}
		observed := res.status
		if !providercapacity.ValidBilling(observed.Billing) || observed.Billing == "" {
			observed.Billing = "unknown"
		}
		observed.AccountIdentity = providercapacity.SanitizeAccountIdentity(observed.AccountIdentity)
		if tracker != nil {
			tracker.ObserveStatus(target.key, observed)
			continue
		}
		if target.localIndex >= 0 && len(reports[target.reportIndex].LocalBackends) > 1 {
			local := &reports[target.reportIndex].LocalBackends[target.localIndex]
			prevIdentity := local.AccountIdentity
			local.Billing = observed.Billing
			local.AccountIdentity = observed.AccountIdentity
			if observed.AccountIdentity == providercapacity.AccountIdentityUnauthenticated || (prevIdentity != "" && prevIdentity != observed.AccountIdentity) {
				local.UsageWindows = nil
			}
			if observed.RateLimits != nil && observed.AccountIdentity != providercapacity.AccountIdentityUnauthenticated {
				tmp := &runner.ProviderUsage{}
				tmp.Observe(target.key, observed.RateLimits)
				local.UsageWindows = tmp.Windows(target.key)
			}
			touchedReports[target.reportIndex] = true
			continue
		}
		prevIdentity := reports[target.reportIndex].AccountIdentity
		reports[target.reportIndex].Billing = observed.Billing
		reports[target.reportIndex].AccountIdentity = observed.AccountIdentity
		if observed.AccountIdentity == providercapacity.AccountIdentityUnauthenticated || (prevIdentity != "" && prevIdentity != observed.AccountIdentity) {
			reports[target.reportIndex].UsageWindows = nil
		}
		if observed.RateLimits != nil && observed.AccountIdentity != providercapacity.AccountIdentityUnauthenticated {
			tmp := &runner.ProviderUsage{}
			tmp.Observe(reports[target.reportIndex].Backend, observed.RateLimits)
			reports[target.reportIndex].UsageWindows = tmp.Windows(reports[target.reportIndex].Backend)
		}
	}
	for reportIndex := range touchedReports {
		projectReportProfiles(&reports[reportIndex])
	}
	return reports
}
