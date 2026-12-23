package providerprobe

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
)

type ReportProbes struct {
	Configs    func() *ConfigurationSnapshot
	Models     func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error)
	Account    func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error)
	Workflow   func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)
	OnBackends func([]workflowconfig.AgentBackend)
}

func Reports(ctx context.Context, configuration func() globalconfig.Config, account string, now func() time.Time, models func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error), billing func(context.Context, workflowconfig.AgentBackend) (string, error), usage ...*runner.ProviderUsage) func(context.Context) ([]providercapacity.Report, error) {
	probes := ReportProbes{Models: models}
	if billing != nil {
		probes.Account = func(ctx context.Context, cfg workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
			observed, err := billing(ctx, cfg)
			return runner.AgentAccountInfo{Billing: observed}, err
		}
	}
	return ReportsWithProbes(ctx, configuration, account, now, probes, usage...)
}

func ReportsWithProbes(setupCtx context.Context, configuration func() globalconfig.Config, account string, now func() time.Time, probes ReportProbes, usage ...*runner.ProviderUsage) func(context.Context) ([]providercapacity.Report, error) {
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
	return func(callCtx context.Context) ([]providercapacity.Report, error) {
		observeCtx := callCtx
		if observeCtx == nil {
			observeCtx = setupCtx
		}
		if observeCtx == nil {
			observeCtx = context.Background()
		}
		if setupCtx != nil && observeCtx != setupCtx {
			var cancel context.CancelCauseFunc
			observeCtx, cancel = context.WithCancelCause(observeCtx)
			if setupCtx.Err() != nil {
				cancel(context.Cause(setupCtx))
				defer cancel(nil)
			} else {
				stop := context.AfterFunc(setupCtx, func() {
					cancel(context.Cause(setupCtx))
				})
				defer func() {
					stop()
					cancel(nil)
				}()
			}
		}
		cfg := configuration()
		var backends []workflowconfig.AgentBackend
		var routes []Route
		var snapshot *ConfigurationSnapshot
		if probes.Configs == nil {
			backends, routes = Configs(observeCtx, cfg, probes.Workflow)
		} else {
			snapshot = probes.Configs()
			if snapshot == nil {
				return nil, &providercapacity.PartialCatalogError{
					Failures: []providercapacity.BackendCatalogFailure{{Err: ErrConfigPending}},
				}
			}
			backends, routes = snapshot.Backends, snapshot.Routes
		}
		if probes.OnBackends != nil {
			probes.OnBackends(backends)
		}
		var reports []providercapacity.Report
		fileBackends := make(map[string]struct{})
		if cfg.Client.ProviderCapacityFile != "" {
			var fileReports []providercapacity.Report
			var err error
			if probes.Configs == nil {
				fileReports, err = providercapacity.Load(cfg.Client.ProviderCapacityFile)
			} else if snapshot.CapacityFilePath == cfg.Client.ProviderCapacityFile {
				fileReports = CloneCapacityReports(snapshot.CapacityReports)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			if len(fileReports) > 0 {
				for i := range fileReports {
					fileBackends[fileReports[i].Backend] = struct{}{}
					for _, backend := range backends {
						if backend.ID != fileReports[i].Backend {
							continue
						}
						identity := workflowconfig.ProviderIdentity(backend)
						if slices.ContainsFunc(fileReports[i].LocalBackends, func(existing providercapacity.LocalBackend) bool { return existing.Identity == identity }) {
							continue
						}
						fileReports[i].LocalBackends = append(fileReports[i].LocalBackends, providercapacity.LocalBackend{
							Identity: identity,
							Provider: runnerProviderName(backend),
							Models:   slices.Clone(fileReports[i].Models),
						})
					}
				}
				reports = append(reports, fileReports...)
			}
		}
		var failures []providercapacity.BackendCatalogFailure
		for _, backend := range backends {
			if _, declaredInFile := fileBackends[backend.ID]; declaredInFile {
				continue
			}
			catalog, err := probes.Models(observeCtx, backend)
			if err != nil {
				if idx := slices.IndexFunc(failures, func(existing providercapacity.BackendCatalogFailure) bool { return existing.Backend == backend.ID }); idx >= 0 {
					failures[idx].Err = errors.Join(failures[idx].Err, err)
				} else {
					failures = append(failures, providercapacity.BackendCatalogFailure{Backend: backend.ID, Err: err})
				}
				continue
			}
			identity := workflowconfig.ProviderIdentity(backend)
			report := providercapacity.Report{Provider: runnerProviderName(backend), Backend: backend.ID, AccountAlias: account, Availability: "unknown"}
			index := slices.IndexFunc(reports, func(existing providercapacity.Report) bool { return existing.Backend == backend.ID })
			if index >= 0 {
				report = reports[index]
			}
			localIndex := slices.IndexFunc(report.LocalBackends, func(existing providercapacity.LocalBackend) bool { return existing.Identity == identity })
			local := providercapacity.LocalBackend{Identity: identity, Provider: runnerProviderName(backend)}
			if localIndex >= 0 {
				local = report.LocalBackends[localIndex]
				if local.Provider == "" {
					local.Provider = runnerProviderName(backend)
				}
			}
			required := make(map[string]struct{}, len(report.Models)+len(routes)+1)
			for _, id := range report.Models {
				required[id] = struct{}{}
			}
			for _, route := range routes {
				if route.BackendID == backend.ID {
					required[route.Model] = struct{}{}
				}
			}
			required["provider_default"] = struct{}{}
			discoveredBudget := providercapacity.MaxModels - len(required)
			for _, model := range catalog {
				for _, id := range []string{model.ID, model.Model} {
					if id == "" || !providercapacity.ValidModelID(id) || slices.Contains(local.Models, id) {
						continue
					}
					if _, isRequired := required[id]; !isRequired {
						if discoveredBudget <= 0 {
							continue
						}
						required[id] = struct{}{}
						discoveredBudget--
					}
					local.Models = append(local.Models, id)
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
		if len(reports) == 0 && len(failures) > 0 {
			return nil, &providercapacity.PartialCatalogError{Failures: failures}
		}
		observedAt := now().UTC()
		var accountFailures []providercapacity.BackendCatalogFailure
		reports, accountFailures = WithAccount(observeCtx, reports, backends, probes.Account, usage)
		for _, failure := range accountFailures {
			if idx := slices.IndexFunc(failures, func(existing providercapacity.BackendCatalogFailure) bool { return existing.Backend == failure.Backend }); idx >= 0 {
				failures[idx].Err = errors.Join(failures[idx].Err, failure.Err)
			} else {
				failures = append(failures, failure)
			}
		}
		reports = WithUsageAt(reports, usage, observedAt)
		if err := providercapacity.Validate(reports); err != nil {
			return nil, err
		}
		if len(failures) > 0 {
			return reports, &providercapacity.PartialCatalogError{Failures: failures}
		}
		return reports, nil
	}
}

func runnerProviderName(backend workflowconfig.AgentBackend) string {
	return workflowconfig.ProviderName(backend)
}

type ConfigurationSnapshot struct {
	Backends         []workflowconfig.AgentBackend
	Routes           []Route
	CapacityFilePath string
	CapacityReports  []providercapacity.Report
}

func CloneCapacityReports(reports []providercapacity.Report) []providercapacity.Report {
	if len(reports) == 0 {
		return nil
	}
	cloned := slices.Clone(reports)
	for i := range cloned {
		cloned[i].Models = slices.Clone(cloned[i].Models)
		cloned[i].ModelDetails = slices.Clone(cloned[i].ModelDetails)
		cloned[i].UsageWindows = slices.Clone(cloned[i].UsageWindows)
		if len(cloned[i].LocalBackends) > 0 {
			cloned[i].LocalBackends = slices.Clone(cloned[i].LocalBackends)
			for j := range cloned[i].LocalBackends {
				cloned[i].LocalBackends[j].Models = slices.Clone(cloned[i].LocalBackends[j].Models)
			}
		}
	}
	return cloned
}

type Route struct {
	BackendID string
	Identity  string
	Model     string
}

func Configs(ctx context.Context, cfg globalconfig.Config, loadWorkflow ...func(context.Context, globalconfig.Project) (workflowconfig.Workflow, error)) ([]workflowconfig.AgentBackend, []Route) {
	loader := project.LoadWorkflowContext
	if len(loadWorkflow) > 0 && loadWorkflow[0] != nil {
		loader = loadWorkflow[0]
	}
	return collectRunnerProviderConfigs(cfg, func(selected globalconfig.Project) (workflowconfig.Config, bool) {
		workflow, err := loader(ctx, selected)
		if err != nil {
			slog.Warn("Runner provider project definition unavailable", "project", selected.ID, "error", safeProviderPollError(err))
		}
		return workflow.Config, err == nil
	})
}

func collectRunnerProviderConfigs(cfg globalconfig.Config, load func(globalconfig.Project) (workflowconfig.Config, bool)) ([]workflowconfig.AgentBackend, []Route) {
	var workflows []workflowconfig.Config
	if len(cfg.Projects) == 0 {
		workflows = append(workflows, workflowconfig.Default().WithAgentDefaults(cfg.Global.Agents, cfg.Global.Budget))
	}
	for _, selected := range project.ManagerConfigFromGlobal(cfg).Projects {
		if workflow, ok := load(selected); ok {
			workflows = append(workflows, workflow)
		}
	}
	var backends []workflowconfig.AgentBackend
	var routes []Route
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
				routes = append(routes, Route{
					BackendID: route.Backend,
					Identity:  workflowconfig.ProviderIdentity(configured[local]),
					Model:     route.Model,
				})
			}
		}
	}
	return backends, routes
}

func PublishesReports(cfg globalconfig.Config) bool {
	if cfg.Client.ProviderCapacityFile != "" || cfg.Client.IdentityFile != "" {
		return true
	}
	return len(cfg.Client.NativeProjects) > 0 && len(project.ManagerConfigFromGlobal(cfg).Projects) > 0
}

var (
	ErrModelCatalogPending = errors.New("provider model catalog discovery pending")
	ErrConfigPending       = errors.New("provider configuration discovery pending")
)

func backendSupportsModelCatalog(cfg workflowconfig.AgentBackend) bool {
	return cfg.Kind == workflowconfig.AgentBackendCodex
}

func CachedModels(usage *runner.ProviderUsage) func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
	return func(_ context.Context, cfg workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
		models, ok, err := usage.ModelCatalogStatus(cfg.ID, workflowconfig.ProviderIdentity(cfg))
		if ok {
			return models, nil
		}
		if err != nil {
			return nil, err
		}
		if backendSupportsModelCatalog(cfg) {
			return nil, ErrModelCatalogPending
		}
		return nil, nil
	}
}

func ModelsFunc(buildBackend func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)) func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
	return func(ctx context.Context, cfg workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
		return Models(ctx, cfg, buildBackend)
	}
}

func Models(ctx context.Context, cfg workflowconfig.AgentBackend, buildBackend func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)) ([]runner.AgentModel, error) {
	backend, err := buildBackend(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if provider, ok := backend.(runner.AgentModelCatalogProvider); ok {
		return provider.ListModels(ctx, runner.AgentProcessRequest{})
	}
	return nil, nil
}

func WithUsage(reports []providercapacity.Report, usage []*runner.ProviderUsage) []providercapacity.Report {
	return WithUsageAt(reports, usage, time.Time{})
}

func selectProviderUsageSnapshot(store *runner.ProviderUsage, report providercapacity.Report, observedAt time.Time) runner.ProviderUsageSnapshot {
	if len(report.LocalBackends) == 0 {
		return store.SnapshotForIdentity(report.Backend, "")
	}
	if len(report.LocalBackends) == 1 {
		local := report.LocalBackends[0]
		if local.Provider != "" && local.Provider != report.Provider {
			return runner.ProviderUsageSnapshot{}
		}
		return store.SnapshotForIdentity(report.Backend, local.Identity)
	}
	refTime := observedAt
	if refTime.IsZero() {
		refTime = report.ObservedAt
	}
	var bestSnap runner.ProviderUsageSnapshot
	bestRank, bestPct := -1, -1.0
	for _, local := range report.LocalBackends {
		if local.Provider != "" && local.Provider != report.Provider {
			continue
		}
		cand := store.SnapshotForIdentity(report.Backend, local.Identity)
		candRank, candPct := rankProviderUsageSnapshot(cand, observedAt, refTime)
		if providerUsageSnapshotBetter(cand, candRank, candPct, bestSnap, bestRank, bestPct) {
			bestSnap = cand
			bestRank = candRank
			bestPct = candPct
		}
	}
	return bestSnap
}

func rankProviderUsageSnapshot(snap runner.ProviderUsageSnapshot, observedAt, refTime time.Time) (int, float64) {
	maxPct := -1.0
	for _, w := range snap.Windows {
		if w.PercentUsed != nil && *w.PercentUsed > maxPct {
			maxPct = *w.PercentUsed
		}
	}
	stale := !observedAt.IsZero() && !snap.StatusObservedAt.IsZero() && observedAt.Sub(snap.StatusObservedAt) > providerAvailabilityMaxAge
	expiredReset := snap.Availability == "exhausted" && !snap.ResetAt.IsZero() && !snap.ResetAt.After(refTime)
	if !stale && !expiredReset {
		switch snap.Availability {
		case "exhausted":
			return 4, maxPct
		case "available":
			if maxPct >= 0 {
				return 3, maxPct
			}
			return 2, maxPct
		}
	}
	if !snap.StatusObservedAt.IsZero() || snap.AccountObserved || snap.AccountLabel != "" || (snap.Billing != "" && snap.Billing != "unknown") || len(snap.Windows) > 0 {
		return 1, maxPct
	}
	return 0, maxPct
}

func providerUsageSnapshotBetter(cand runner.ProviderUsageSnapshot, candRank int, candPct float64, best runner.ProviderUsageSnapshot, bestRank int, bestPct float64) bool {
	if candRank != bestRank {
		return candRank > bestRank
	}
	switch candRank {
	case 4:
		if !cand.ResetAt.Equal(best.ResetAt) {
			return cand.ResetAt.After(best.ResetAt)
		}
		if candPct != bestPct {
			return candPct > bestPct
		}
	case 3:
		if candPct != bestPct {
			return candPct > bestPct
		}
	}
	return cand.StatusObservedAt.After(best.StatusObservedAt)
}

func snapshotObservedAt(snap runner.ProviderUsageSnapshot) time.Time {
	latest := snap.StatusObservedAt
	if snap.AccountObservedAt.After(latest) {
		latest = snap.AccountObservedAt
	}
	for _, window := range snap.Windows {
		if window.ObservedAt.After(latest) {
			latest = window.ObservedAt
		}
	}
	return latest
}

func WithUsageAt(reports []providercapacity.Report, usage []*runner.ProviderUsage, observedAt time.Time) []providercapacity.Report {
	for i := range reports {
		if len(usage) > 0 && usage[0] != nil {
			snap := selectProviderUsageSnapshot(usage[0], reports[i], observedAt)
			snapObservedAt := snapshotObservedAt(snap)
			fileTimestampNewer := !reports[i].ObservedAt.IsZero() && !snapObservedAt.IsZero() && reports[i].ObservedAt.After(snapObservedAt)
			accountDiffers := reports[i].AccountLabel != "" &&
				((snap.AccountObserved && reports[i].AccountLabel != snap.AccountLabel) ||
					(!snap.AccountObserved && snap.AccountLabel != "" && reports[i].AccountLabel != snap.AccountLabel))
			if !accountDiffers || !fileTimestampNewer {
				reports[i].Billing = snap.Billing
				if snap.AccountObserved {
					reports[i].AccountState = snap.AccountState
					if snap.AccountState == "signed_out" || snap.AccountLabel == "" {
						reports[i].AccountLabel = ""
						reports[i].UsageWindows = nil
						reports[i].Availability = "unknown"
						reports[i].ResetAt = time.Time{}
					} else {
						if reports[i].AccountLabel != snap.AccountLabel && !fileTimestampNewer {
							reports[i].UsageWindows = nil
							reports[i].Availability = "unknown"
							reports[i].ResetAt = time.Time{}
						}
						reports[i].AccountLabel = snap.AccountLabel
					}
				} else if snap.AccountLabel != "" {
					if reports[i].AccountLabel != snap.AccountLabel {
						reports[i].UsageWindows = nil
					}
					reports[i].AccountLabel = snap.AccountLabel
					reports[i].AccountState = "signed_in"
				}
				if len(snap.Windows) > 0 {
					reports[i].UsageWindows = mergeUsageWindows(reports[i].UsageWindows, snap.Windows)
				}
				if snap.Availability != "" && (snap.Availability != "unknown" || reports[i].Availability == "" || reports[i].Availability == "unknown") {
					fileNewer := reports[i].Availability != "" && reports[i].Availability != "unknown" &&
						!reports[i].ObservedAt.IsZero() &&
						(snap.StatusObservedAt.IsZero() || reports[i].ObservedAt.After(snap.StatusObservedAt))
					if !fileNewer {
						refTime := observedAt
						if refTime.IsZero() {
							refTime = reports[i].ObservedAt
						}
						stale := !observedAt.IsZero() && !snap.StatusObservedAt.IsZero() && observedAt.Sub(snap.StatusObservedAt) > providerAvailabilityMaxAge
						expiredReset := snap.Availability == "exhausted" && !snap.ResetAt.IsZero() && !snap.ResetAt.After(refTime)
						if stale || expiredReset {
							reports[i].Availability = "unknown"
							reports[i].ResetAt = time.Time{}
						} else {
							reports[i].Availability = snap.Availability
							if !observedAt.IsZero() && snap.StatusObservedAt.After(reports[i].ObservedAt) && observedAt.After(reports[i].ObservedAt) {
								reports[i].ObservedAt = observedAt
							}
							if !snap.ResetAt.IsZero() && snap.ResetAt.After(reports[i].ObservedAt) {
								reports[i].ResetAt = snap.ResetAt
							} else {
								reports[i].ResetAt = time.Time{}
							}
						}
					}
				}
			}
		}
		reports[i].Billing = reports[i].BillingBasis()
		reports[i].AccountState = reports[i].AccountStateValue()
		if reports[i].Billing == "api_key" {
			reports[i].UsageWindows = nil
		}
	}
	return reports
}

func mergeUsageWindows(existing, observed []providercapacity.UsageWindow) []providercapacity.UsageWindow {
	merged := slices.Clone(existing)
	for _, window := range observed {
		idx := slices.IndexFunc(merged, func(prior providercapacity.UsageWindow) bool { return prior.Kind == window.Kind })
		if idx >= 0 {
			if !merged[idx].ObservedAt.After(window.ObservedAt) {
				merged[idx] = window
			}
			continue
		}
		if len(merged) < providercapacity.MaxUsageWindows {
			merged = append(merged, window)
		}
	}
	return merged
}

func AccountInfoFunc(buildBackend func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)) func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
	return func(ctx context.Context, cfg workflowconfig.AgentBackend) (runner.AgentAccountInfo, error) {
		return AccountInfo(ctx, cfg, buildBackend)
	}
}

func AccountInfo(ctx context.Context, cfg workflowconfig.AgentBackend, buildBackend func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error)) (runner.AgentAccountInfo, error) {
	backend, err := buildBackend(ctx, cfg)
	if err != nil {
		return runner.AgentAccountInfo{Billing: "unknown"}, err
	}
	if provider, ok := backend.(runner.AgentAccountProvider); ok {
		return provider.AccountInfo(ctx, runner.AgentProcessRequest{})
	}
	if provider, ok := backend.(runner.AgentBillingProvider); ok {
		billing, err := provider.BillingBasis(ctx, runner.AgentProcessRequest{})
		return runner.AgentAccountInfo{Billing: billing}, err
	}
	return runner.AgentAccountInfo{Billing: "unknown"}, nil
}

func WithAccount(ctx context.Context, reports []providercapacity.Report, backends []workflowconfig.AgentBackend, account func(context.Context, workflowconfig.AgentBackend) (runner.AgentAccountInfo, error), usage []*runner.ProviderUsage) ([]providercapacity.Report, []providercapacity.BackendCatalogFailure) {
	if account == nil {
		return reports, nil
	}
	var failures []providercapacity.BackendCatalogFailure
	for i := range reports {
		reports[i].Billing = "unknown"
		identity := ""
		if len(reports[i].LocalBackends) > 0 {
			identity = reports[i].LocalBackends[0].Identity
		}
		for _, backend := range backends {
			if backend.ID != reports[i].Backend || backend.Disabled {
				continue
			}
			if identity != "" && workflowconfig.ProviderIdentity(backend) != identity {
				continue
			}
			observed, err := account(ctx, backend)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					failures = append(failures, providercapacity.BackendCatalogFailure{Backend: backend.ID, Err: err})
				}
			} else {
				if providercapacity.ValidBilling(observed.Billing) && observed.Billing != "" {
					reports[i].Billing = observed.Billing
				}
				if observed.AccountKnown || observed.AccountLabel != "" || (observed.AccountState != "" && observed.AccountState != "unknown") {
					priorLabel := reports[i].AccountLabel
					label := strings.TrimSpace(observed.AccountLabel)
					if label != "" && providercapacity.ValidAccountLabel(label) {
						reports[i].AccountLabel = label
					} else {
						reports[i].AccountLabel = ""
					}
					state := strings.TrimSpace(observed.AccountState)
					if !providercapacity.ValidAccountState(state) || state == "" {
						if reports[i].AccountLabel != "" {
							state = "signed_in"
						} else {
							state = "signed_out"
						}
					}
					if state == "signed_out" {
						reports[i].AccountLabel = ""
					}
					if state == "signed_out" || reports[i].AccountLabel == "" || priorLabel != reports[i].AccountLabel {
						reports[i].UsageWindows = nil
					}
					reports[i].AccountState = state
					if len(usage) > 0 && usage[0] != nil {
						usage[0].ObserveAccountStateForIdentity(reports[i].Backend, identity, "", reports[i].AccountLabel, reports[i].AccountState)
					}
				}
			}
			break
		}
		if len(usage) > 0 && usage[0] != nil {
			usage[0].ObserveBillingForIdentity(reports[i].Backend, identity, reports[i].Billing)
		}
	}
	return reports, failures
}
