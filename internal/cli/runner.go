package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/activehours"
	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/boardsnapshot"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/hub"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/observability"
	"github.com/digitaldrywood/detent/internal/opencode"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/piagent"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/projectcolor"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/statuspage"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/toolcache"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const (
	defaultSnapshotInterval      = time.Second
	defaultTelemetryReadTimeout  = 500 * time.Millisecond
	defaultBoardSnapshotInterval = 30 * time.Second
	defaultTokenTrendWindowSize  = 60
	defaultTokenThroughputWindow = time.Minute
)

type lifetimeTotalsSource interface {
	LifetimeTotals(context.Context) (store.LifetimeTotals, error)
}

type autoUpdateStatusSource interface {
	Status() detentupdate.AutoStatus
}

type runnerHeartbeatSource interface {
	Heartbeat(context.Context) error
}

type agentPoolSnapshotSource interface {
	PoolSnapshots() []scheduler.PoolSnapshot
}

type providerStatusEnricher interface {
	Enrich(telemetry.Snapshot, []statuspage.Source) telemetry.Snapshot
}

type telemetrySnapshotPublisher interface {
	Publish(telemetry.Snapshot) error
	Latest() (telemetry.Snapshot, bool)
}

// withRunnerFactory returns a project.Factory that constructs a
// per-project agent Runner from the project's own workflow (so each project's
// codex command and workspace root are honored), injects it into the project's
// dependencies, and then delegates to load.
//
// If load is nil, the default project.Load is used.
func withRunnerFactory(
	ctx context.Context,
	deps project.Dependencies,
	sessionStore runnerpkg.SessionStore,
	load func(project.Dependencies) (*project.Project, error),
	serviceConnection serviceapi.Connection,
	serviceTokenSource func(string) string,
	githubTokenSource ...func() string,
) project.Factory {
	return withRunnerFactoryWithIsolation(ctx, deps, sessionStore, load, serviceConnection, serviceTokenSource, nil, githubTokenSource...)
}

func withRunnerFactoryWithIsolation(
	ctx context.Context,
	deps project.Dependencies,
	sessionStore runnerpkg.SessionStore,
	load func(project.Dependencies) (*project.Project, error),
	serviceConnection serviceapi.Connection,
	serviceTokenSource func(string) string,
	isolationPolicy func() (isolation.Policy, error),
	githubTokenSource ...func() string,
) project.Factory {
	return withRunnerFactoryWithProjectTokens(ctx, deps, sessionStore, load, serviceConnection, serviceTokenSource, isolationPolicy, func(_ context.Context, _ globalconfig.Project, _ workflowconfig.Config) (string, error) {
		token := deps.GitHubToken
		if len(githubTokenSource) > 0 && githubTokenSource[0] != nil {
			token = githubTokenSource[0]()
		}
		return strings.TrimSpace(token), nil
	}, nil, nil)
}

func withRunnerFactoryWithProjectTokens(
	ctx context.Context,
	deps project.Dependencies,
	sessionStore runnerpkg.SessionStore,
	load func(project.Dependencies) (*project.Project, error),
	serviceConnection serviceapi.Connection,
	serviceTokenSource func(string) string,
	isolationPolicy func() (isolation.Policy, error),
	tokenSource func(context.Context, globalconfig.Project, workflowconfig.Config) (string, error),
	resolveBuildCache func(context.Context, *api.NativeClient) (*runnerBuildCache, error),
	artifacts *detentupdate.WorkerArtifacts,
	usage ...*runnerpkg.ProviderUsage,
) project.Factory {
	var providerUsage *runnerpkg.ProviderUsage
	if len(usage) > 0 {
		providerUsage = usage[0]
	}
	var hostCache atomic.Pointer[toolcache.Report]
	activeCheckouts := remotecheck.NewActiveTracker()
	return func(cfg globalconfig.Project) (*project.Project, error) {
		projectSessionStore := sessionStore
		var native *api.NativeClient
		if projectSessionStore == nil || resolveBuildCache != nil {
			if source, ok := deps.Scheduling.(interface {
				NativeClient(string) (*api.NativeClient, bool)
			}); ok {
				client, found := source.NativeClient(cfg.ID)
				if !found {
					return nil, errors.New("runner project has no Hub session owner")
				}
				native = client
				if projectSessionStore == nil {
					projectSessionStore = newHubBudgetSessionStore(client, cfg.ID)
				}
			}
		}
		if preparation, ok := deps.Scheduling.(interface {
			PrepareProject(context.Context, string) error
		}); ok {
			if err := preparation.PrepareProject(ctx, cfg.ID); err != nil {
				message := err.Error()
				if errors.Is(err, providercapacity.ErrCatalogUnavailable) {
					message = project.ProviderStartupFailed + ": " + message
				}
				return nil, errors.Join(project.ErrProjectDefinition, connector.NewRetryableError(message))
			}
		}
		workflow, err := project.LoadWorkflowForScheduling(ctx, cfg, deps.Scheduling)
		if err != nil {
			return nil, fmt.Errorf("load project workflow %s: %w", cfg.ID, err)
		}
		if cfg.Identity.Configured() {
			workflow.Config.Identity = cfg.Identity
			workflow.Config.Identity.Normalize()
		}
		workflow.Config = project.WithMappedNativeTracker(workflow.Config, deps.Scheduling, project.ID(cfg.ID))
		credentialConfig := workflow.Config
		token, err := tokenSource(ctx, cfg, credentialConfig)
		if err != nil {
			return nil, fmt.Errorf("%w: project %s: %w", project.ErrConnectorCreation, cfg.ID, connector.NewRetryableError(err.Error()))
		}
		workflow.Config = workflow.Config.WithRuntimeGitHubToken(token)
		workflow.Config = project.EffectivePolicyConfig(cfg, workflow.Config)

		projectDeps := deps
		run := projectDeps.Runner
		if run == nil {
			var buildCache *runnerBuildCache
			if resolveBuildCache != nil {
				cache, err := resolveBuildCache(ctx, native)
				if err != nil && !errors.Is(err, errNativeBuildCache) {
					return nil, fmt.Errorf("configure project Go build cache: %w", err)
				}
				if cache != nil {
					buildCache = cache
					projectDeps.HostCacheReport = cache.observe
					projectDeps.TrimHostCache = cache.maintain
				}
			}
			projectServiceConnection := serviceConnectionForProject(serviceConnection, cfg.ID, serviceTokenSource)
			var err error
			identity := workspace.CommitIdentity{}
			if reporter, ok := deps.Scheduling.(interface {
				CommitIdentity() workspace.CommitIdentity
			}); ok {
				identity = reporter.CommitIdentity()
			}
			run, err = buildRunnerWithIdentity(ctx, workflow, cfg.ID, cfg.Workdir, cfg.ManagedWorkspaceRoot, cfg.EffectiveMemory(), cfg.GlobalHooks, hostGoBudget(cfg.GlobalCPU.GoBuildBudget, cfg.GlobalJobSlots), projectSessionStore, deps.Logger, projectServiceConnection, identity, buildCache, providerUsage, gotestreceipt.Config{}, projectRemoteCheckClient(deps.Scheduling, cfg.ID, isolationPolicy), projectCheckoutRetentionSource(deps.Scheduling), isolationPolicy)
			if local, ok := run.(*sshRunner); ok {
				local.artifacts = artifacts
			}
			if err == nil {
				if reporter, ok := deps.Scheduling.(interface {
					ReportCommitPolicy(string, workspace.CommitReport)
				}); ok {
					projectID := cfg.ID
					if committed, ok := run.(interface{ CommitReport() workspace.CommitReport }); ok {
						reporter.ReportCommitPolicy(projectID, committed.CommitReport())
					}
					if observable, ok := run.(interface {
						SetCommitPolicyObserver(func(workspace.CommitReport))
					}); ok {
						observable.SetCommitPolicyObserver(func(report workspace.CommitReport) {
							reporter.ReportCommitPolicy(projectID, report)
						})
					}
				}
			}
			if err != nil {
				return nil, fmt.Errorf("build project runner %s: %w", cfg.ID, err)
			}
		}

		projectDeps.Runner = run
		if projectDeps.HostCacheReport == nil {
			projectDeps.HostCacheReport = func() *toolcache.Report {
				report := hostCache.Load()
				if report == nil {
					return nil
				}
				copy := *report
				return &copy
			}
		}
		if projectDeps.TrimHostCache == nil {
			projectDeps.TrimHostCache = func(ctx context.Context, policy toolcache.Policy, now time.Time) error {
				paths, err := toolcache.Resolve(ctx)
				if err != nil {
					hostCache.Store(&toolcache.Report{Error: err.Error()})
					return err
				}
				report, err := toolcache.TrimWithReport(ctx, paths.Build, policy, now)
				hostCache.Store(&report)
				if lintRoot := toolcache.ResolveLintCache(); lintRoot != "" && lintRoot != paths.Build {
					_, lintErr := toolcache.TrimLintCache(ctx, lintRoot, policy, now)
					err = errors.Join(err, lintErr)
				}
				return err
			}
		}
		projectDeps.GitHubToken = token
		if projectDeps.RefreshGitHubToken == nil {
			projectDeps.RefreshGitHubToken = func(ctx context.Context) (string, error) {
				return tokenSource(ctx, cfg, credentialConfig)
			}
		}
		if projectDeps.CheckWorkerLoop == nil {
			projectDeps.CheckWorkerLoop, projectDeps.CheckWorkerBeginDrain = projectCheckWorkerLoop(deps.Scheduling, cfg.ID, workflow.Config.Tracker.Repository, cfg.Workdir, gate.Effective(workflow.Config.Gate).Run, isolationPolicy, activeCheckouts, deps.Logger)
		}

		if load != nil {
			return load(projectDeps)
		}
		return project.NewContext(ctx, project.Config{Project: cfg, Workflow: workflow}, projectDeps)
	}
}

func serviceConnectionForProject(connection serviceapi.Connection, projectID string, tokenSource func(string) string) serviceapi.Connection {
	if tokenSource != nil {
		connection.DispositionToken = tokenSource(projectID)
	}
	return connection
}

// buildRunner constructs the agent Runner for a single project's workflow,
// wiring its workspace backend, codex app-server client, and session store.
func buildRunner(
	workflow workflowconfig.Workflow,
	projectID string,
	projectWorkdir string,
	memory globalconfig.Memory,
	goBudget gobudget.Budget,
	sessionStore runnerpkg.SessionStore,
	logger *slog.Logger,
	serviceConnection serviceapi.Connection,
	isolationPolicies ...func() (isolation.Policy, error),
) (orchestrator.Runner, error) {
	return buildRunnerWithIdentity(context.Background(), workflow, projectID, projectWorkdir, "", memory, globalconfig.Hooks{}, goBudget, sessionStore, logger, serviceConnection, workspace.CommitIdentity{}, nil, nil, gotestreceipt.Config{}, nil, nil, isolationPolicies...)
}

func buildRunnerWithIdentity(
	ctx context.Context,
	workflow workflowconfig.Workflow,
	projectID string,
	projectWorkdir string,
	managedWorkspaceRoot string,
	memory globalconfig.Memory,
	hostHooks globalconfig.Hooks,
	goBudget gobudget.Budget,
	sessionStore runnerpkg.SessionStore,
	logger *slog.Logger,
	serviceConnection serviceapi.Connection,
	commitIdentity workspace.CommitIdentity,
	buildCache *runnerBuildCache,
	providerUsage *runnerpkg.ProviderUsage,
	goTestReceipts gotestreceipt.Config,
	remoteCheckClient remotecheck.Client,
	checkoutRetention func() *workspace.ProjectCheckoutRetention,
	isolationPolicies ...func() (isolation.Policy, error),
) (orchestrator.Runner, error) {
	deps, err := buildRunnerDependenciesWithIdentity(ctx, workflow, projectID, projectWorkdir, managedWorkspaceRoot, memory, hostHooks, sessionStore, logger, serviceConnection, commitIdentity, isolationPolicies...)
	if err != nil {
		return nil, err
	}
	deps.GoBudget = goBudget
	if buildCache != nil {
		deps.BuildCache = buildCache.current()
		deps.BuildCacheSource = buildCache.current
	}
	deps.ProviderUsage = providerUsage
	deps.GoTestReceipts = goTestReceipts
	deps.RemoteCheckClient = remoteCheckClient
	deps.ProjectCheckoutRetention = checkoutRetention
	run, err := runnerpkg.NewRunner(deps)
	if err != nil {
		return nil, fmt.Errorf("create runner: %w", err)
	}
	built := &sshRunner{Runner: run, commitIdentity: commitIdentity, hostHooks: hostHooks, buildCache: buildCache.current(), managedCache: buildCache, workdir: projectWorkdir, projectID: projectID, memory: memory, goBuildSlots: goBudget.Slots, connection: serviceConnection, logger: logger, command: sshCommand}
	built.goJobSlots.Store(int64(goBudget.Jobs))
	return built, nil
}

func projectCheckoutRetentionSource(scheduling any) func() *workspace.ProjectCheckoutRetention {
	source, ok := scheduling.(interface {
		ProjectCheckoutRetention() *workspace.ProjectCheckoutRetention
	})
	if !ok {
		return nil
	}
	return source.ProjectCheckoutRetention
}

func allowsNativeTrustedRemoteChecks(scheduling any, isolationPolicy func() (isolation.Policy, error)) bool {
	if isolationPolicy != nil {
		if policy, err := isolationPolicy(); err == nil {
			return policy.Tier == isolation.NativeTrusted
		}
	}
	if tiered, ok := scheduling.(interface{ IsolationTier() string }); ok {
		return strings.TrimSpace(tiered.IsolationTier()) == isolation.NativeTrusted
	}
	return false
}

func projectRemoteCheckClient(scheduling any, projectID string, isolationPolicy func() (isolation.Policy, error)) remotecheck.Client {
	if strings.TrimSpace(os.Getenv("DETENT_CHECK_WORKER")) == "1" {
		return nil
	}
	if strings.TrimSpace(os.Getenv("DETENT_REMOTE_CHECKS")) != "1" {
		return nil
	}
	if !allowsNativeTrustedRemoteChecks(scheduling, isolationPolicy) {
		return nil
	}
	source, ok := scheduling.(interface {
		RemoteCheckClient(string) remotecheck.Client
	})
	if !ok {
		return nil
	}
	return source.RemoteCheckClient(projectID)
}

func projectCheckWorkerLoop(scheduling any, projectID, repository, projectWorkdir, approvedGateCommand string, isolationPolicy func() (isolation.Policy, error), activeCheckouts *remotecheck.ActiveTracker, logger *slog.Logger) (func(context.Context) error, func()) {
	if strings.TrimSpace(os.Getenv("DETENT_CHECK_WORKER")) != "1" {
		return nil, nil
	}
	approvedGateCommand = strings.TrimSpace(approvedGateCommand)
	if approvedGateCommand == "" {
		return nil, nil
	}
	if !allowsNativeTrustedRemoteChecks(scheduling, isolationPolicy) {
		if logger != nil {
			logger.Warn("refusing remote check-worker loop outside native-trusted isolation tier", "project_id", projectID)
		}
		return nil, nil
	}
	source, ok := scheduling.(interface {
		RemoteCheckClient(string) remotecheck.Client
	})
	if !ok {
		return nil, nil
	}
	client := source.RemoteCheckClient(projectID)
	if client == nil {
		return nil, nil
	}
	remoteURL := remoteCheckRepoURL(repository)
	if remoteURL == "" {
		return nil, nil
	}
	runnerID := ""
	if ident, ok := scheduling.(interface{ RunnerID() string }); ok {
		runnerID = strings.TrimSpace(ident.RunnerID())
	}
	baseRoot := strings.TrimSpace(projectWorkdir)
	if baseRoot == "" {
		return nil, nil
	}
	detentRoot := filepath.Join(baseRoot, ".detent")
	checkRoot := filepath.Join(detentRoot, "remote-check")
	if err := os.MkdirAll(checkRoot, 0o700); err != nil {
		if logger != nil {
			logger.Warn("failed to prepare private remote check root", "project_id", projectID, "error", err)
		}
		return nil, nil
	}
	if err := tightenPrivateDetentTree(detentRoot, "remote-check"); err != nil {
		if logger != nil {
			logger.Warn("failed to tighten private remote check root", "project_id", projectID, "error", err)
		}
		return nil, nil
	}
	workspaceRoot := filepath.Dir(filepath.Clean(baseRoot))
	checkout := &remotecheck.WarmCheckout{
		Dir:            filepath.Join(checkRoot, "checkout", projectID),
		RemoteURL:      remoteURL,
		CacheBaseDir:   filepath.Join(checkRoot, "cache", projectID),
		WorkspaceRoot:  workspaceRoot,
		SharedCacheDir: sharedRunnerCacheDir(workspaceRoot),
		Active:         activeCheckouts,
		GoMemLimit:     strings.TrimSpace(os.Getenv("DETENT_CHECK_GOMEMLIMIT")),
		GoGC:           "30",
	}
	worker := &remotecheck.Worker{
		Client:          client,
		Checkout:        checkout,
		RunnerID:        runnerID,
		Capabilities:    []string{"gate", "sprite"},
		AllowedCommands: []string{approvedGateCommand},
	}
	return func(ctx context.Context) error {
		if logger != nil {
			logger.Info("starting remote check-worker loop", "project_id", projectID, "checkout_dir", checkout.Dir)
		}
		return worker.RunLoop(ctx, 2*time.Second)
	}, worker.BeginDrain
}

func sharedRunnerCacheDir(workspaceRoot string) string {
	cleaned := filepath.Clean(strings.TrimSpace(workspaceRoot))
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return ""
	}
	if filepath.Base(cleaned) != "work" {
		return ""
	}
	parent := filepath.Dir(cleaned)
	if parent == "" || parent == "." || parent == string(filepath.Separator) || parent == cleaned {
		return ""
	}
	return filepath.Join(parent, "cache")
}

func remoteCheckRepoURL(repository string) string {
	trimmed := strings.TrimSpace(repository)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "git@") {
		return trimmed
	}
	if strings.Count(trimmed, "/") == 1 && !strings.ContainsAny(trimmed, " \t\r\n") {
		return "https://github.com/" + trimmed + ".git"
	}
	return ""
}

func goTestReceiptConfig(store gotestreceipt.Store, projectID string, logger *slog.Logger) gotestreceipt.Config {
	wrapper, err := installGoTestWrapper()
	if err == nil {
		return gotestreceipt.Config{Store: store, Wrapper: wrapper}
	}
	if logger != nil {
		logger.Warn("go test receipts unavailable; validation tests execute", "project", projectID, "error", err)
	}
	return gotestreceipt.Config{}
}

func installGoTestWrapper() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve go test wrapper executable: %w", err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve go test wrapper directory: %w", err)
	}
	return gotestreceipt.Install(filepath.Join(cache, "detent", gotestreceipt.WrapperName), executable)
}

func hostGoBudget(slots int, jobs int) gobudget.Budget {
	executable, err := os.Executable()
	if err != nil {
		executable = ""
	}
	return gobudget.New(slots, gobudget.HostDir(), executable).WithJobs(jobs)
}

// buildRunnerDependencies assembles production wiring independently of runner
// construction so integration tests can substitute host process discovery.
func buildRunnerDependencies(
	workflow workflowconfig.Workflow,
	projectID string,
	projectWorkdir string,
	memory globalconfig.Memory,
	sessionStore runnerpkg.SessionStore,
	logger *slog.Logger,
	serviceConnection serviceapi.Connection,
	isolationPolicies ...func() (isolation.Policy, error),
) (runnerpkg.Dependencies, error) {
	return buildRunnerDependenciesWithIdentity(context.Background(), workflow, projectID, projectWorkdir, "", memory, globalconfig.Hooks{}, sessionStore, logger, serviceConnection, workspace.CommitIdentity{}, isolationPolicies...)
}

func buildRunnerDependenciesWithIdentity(
	ctx context.Context,
	workflow workflowconfig.Workflow,
	projectID string,
	projectWorkdir string,
	managedWorkspaceRoot string,
	memory globalconfig.Memory,
	hostHooks globalconfig.Hooks,
	sessionStore runnerpkg.SessionStore,
	logger *slog.Logger,
	serviceConnection serviceapi.Connection,
	commitIdentity workspace.CommitIdentity,
	isolationPolicies ...func() (isolation.Policy, error),
) (runnerpkg.Dependencies, error) {
	root, sourceRoot, err := project.ResolveManagedWorkspacePaths(
		workflow.Config.Workspace.Root,
		workflow.Config.Workspace.SourceRoot,
		projectWorkdir,
		managedWorkspaceRoot,
	)
	if err != nil {
		return runnerpkg.Dependencies{}, err
	}
	workflow.Config.Workspace.Root = root
	workflow.Config.Workspace.SourceRoot = sourceRoot
	cfg := workflow.Config

	backend, err := buildWorkspaceBackendWithCurrentContext(ctx, cfg, projectWorkdir, managedWorkspaceRoot, logger, nil, commitIdentity, hostHooks)
	if err != nil {
		return runnerpkg.Dependencies{}, err
	}

	pricing, err := resolveStartupPricing(cfg)
	if err != nil {
		return runnerpkg.Dependencies{}, fmt.Errorf("load pricing: %w", err)
	}
	budgetGuardBuilder := func(cfg workflowconfig.Budget) (runnerpkg.BudgetChecker, runnerpkg.DispatchEstimator, error) {
		return buildBudgetDispatchGuards(projectID, cfg, sessionStore, pricing)
	}

	return runnerpkg.Dependencies{
		ProjectID: projectID,
		Workflow:  workflow,
		Workspace: backend,
		WorkspaceFactory: func(cfg workflowconfig.Config, current workspace.Backend) (workspace.Backend, error) {
			return buildWorkspaceBackendWithCurrentContext(ctx, cfg, projectWorkdir, managedWorkspaceRoot, logger, current, commitIdentity, hostHooks)
		},
		AgentBackendFactory: runnerpkg.AgentBackendFactoryFunc(func(backend workflowconfig.AgentBackend) (runnerpkg.AgentBackend, error) {
			return buildAgentBackendWithIsolationContext(ctx, backend, isolationPolicies...)
		}),
		Store:              sessionStore,
		Pricing:            pricing,
		BudgetGuardBuilder: budgetGuardBuilder,
		MaxAgentRSSBytes:   uint64(memory.MaxAgentRSSBytes),
		RSSPollInterval:    time.Duration(memory.PollIntervalMS) * time.Millisecond,
		Logger:             logger,
		ServiceConnection:  serviceConnection,
	}, nil
}

func resolveStartupPricing(cfg workflowconfig.Config) (budget.PricingTable, error) {
	if cfg.Tracker.Kind == workflowconfig.TrackerHubNative {
		return budget.DefaultPricingTable(), nil
	}
	return budget.PricingForConfig(budget.Config{PricingPath: cfg.Budget.PricingPath})
}

func buildBudgetDispatchGuards(
	projectID string,
	cfg workflowconfig.Budget,
	sessionStore runnerpkg.SessionStore,
	pricing budget.PricingTable,
) (runnerpkg.BudgetChecker, runnerpkg.DispatchEstimator, error) {
	if !cfg.Enabled {
		return nil, nil, nil
	}
	checkerConfig := budget.Config{
		ProjectID:       projectID,
		BillingMode:     cfg.EffectiveBillingMode(),
		Enabled:         cfg.Enabled,
		PerDayMaxUSD:    cfg.PerDayMaxUSD,
		PerIssueMaxUSD:  cfg.PerIssueMaxUSD,
		RefusalCooldown: time.Duration(cfg.RefusalCooldownSeconds) * time.Second,
		PricingPath:     cfg.PricingPath,
		Overrides:       budgetOverrideStore(sessionStore),
	}
	if cfg.EffectiveBillingMode() == workflowconfig.BillingModeSubscription {
		return budget.NewChecker(checkerConfig, nil, pricing), nil, nil
	}

	spendStore, ok := sessionStore.(budget.SpendStore)
	if !ok {
		return nil, nil, budget.ErrMissingSpendStore
	}
	checker := budget.NewChecker(checkerConfig, spendStore, pricing)

	estimateStore, ok := sessionStore.(budget.DispatchEstimateStore)
	if !ok {
		return checker, nil, nil
	}
	return checker, budget.NewDispatchEstimator(estimateStore), nil
}

func budgetOverrideStore(value any) budget.OverrideStore {
	store, ok := value.(budget.OverrideStore)
	if !ok {
		return nil
	}
	return store
}

func buildWorkspaceBackend(cfg workflowconfig.Config, sourceRootFallback string, logger *slog.Logger, previous ...workspace.Backend) (workspace.Backend, error) {
	var current workspace.Backend
	if len(previous) != 0 {
		current = previous[0]
	}
	return buildWorkspaceBackendWithCurrentContext(context.Background(), cfg, sourceRootFallback, "", logger, current, workspace.CommitIdentity{}, globalconfig.Hooks{})
}

func buildWorkspaceBackendWithCurrentContext(ctx context.Context, cfg workflowconfig.Config, sourceRootFallback string, managedWorkspaceRoot string, logger *slog.Logger, current workspace.Backend, identity workspace.CommitIdentity, hostHooks globalconfig.Hooks) (workspace.Backend, error) {
	root, sourceRoot, err := project.ResolveManagedWorkspacePaths(cfg.Workspace.Root, cfg.Workspace.SourceRoot, sourceRootFallback, managedWorkspaceRoot)
	if err != nil {
		return nil, err
	}
	if sourceRoot == "" {
		sourceRoot = strings.TrimSpace(sourceRootFallback)
	}
	if sourceRoot == "" {
		sourceRoot = root
	}
	workspaceKind := strings.TrimSpace(cfg.Workspace.Kind)
	if workspaceKind == "" {
		workspaceKind = workspace.KindLocalGit
	}
	outputRoot := strings.TrimSpace(cfg.Workspace.OutputRoot)
	if outputRoot == "" {
		outputRoot = strings.TrimSpace(cfg.Deliverable.OutputRoot)
	}
	backend, err := workspace.ReconfigureBackendContext(ctx, current, workspaceKind, workspace.LocalGitOptions{
		CommitIdentity: identity,
		Root:           root,
		SourceRoot:     sourceRoot,
		OutputRoot:     outputRoot,
		AutoBranch:     cfg.Workspace.AutoBranch,
		Hooks: workspace.Hooks{
			Shell:             cfg.Hooks.Shell,
			AfterCreate:       cfg.Hooks.AfterCreate,
			BeforeRun:         cfg.Hooks.BeforeRun,
			AfterRun:          cfg.Hooks.AfterRun,
			HostAfterRun:      hostHooks.AfterRun,
			BeforeRemove:      cfg.Hooks.BeforeRemove,
			Timeout:           durationFromMillis(cfg.Hooks.TimeoutMS),
			StripGitHubTokens: cfg.Tracker.Kind == workflowconfig.TrackerHubNative,
		},
		Logger: logger,
	})
	if err != nil {
		context := fmt.Sprintf("create workspace backend for workspace root %q and source root %q", root, sourceRoot)
		return nil, classifyWorkspaceBackendError(context, err, managedWorkspaceRoot, sourceRootFallback)
	}
	return backend, nil
}

func classifyWorkspaceBackendError(context string, err error, ownedRoots ...string) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && (errors.Is(err, os.ErrNotExist) ||
		isInvalidConfiguredPath(err) ||
		(errors.Is(err, os.ErrPermission) && !isOwnedWorkspacePath(pathErr.Path, ownedRoots))) {
		return fmt.Errorf("%w: %s: %w", project.ErrProjectDefinition, context, err)
	}
	return fmt.Errorf("%s: %w", context, err)
}

func isOwnedWorkspacePath(path string, ownedRoots []string) bool {
	path = strings.TrimSpace(path)
	if path == "" {
		return false
	}
	for _, root := range ownedRoots {
		if project.PathWithinBase(root, path) || project.PathWithinBase(path, root) {
			return true
		}
	}
	return false
}

func isInvalidConfiguredPath(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.ENOTSUP)
}

func buildAgentBackend(backend workflowconfig.AgentBackend) (runnerpkg.AgentBackend, error) {
	return buildAgentBackendContext(context.Background(), backend)
}

func buildAgentBackendContext(ctx context.Context, backend workflowconfig.AgentBackend) (runnerpkg.AgentBackend, error) {
	return buildAgentBackendWithIsolationContext(ctx, backend)
}

func buildAgentBackendWithIsolationContext(ctx context.Context, backend workflowconfig.AgentBackend, policies ...func() (isolation.Policy, error)) (runnerpkg.AgentBackend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch backend.Kind {
	case workflowconfig.AgentBackendOpenCode:
		cfg := backend.OpenCodeOptions()
		return opencode.NewAgentBackend(opencode.Options{
			BackendID:       backend.ID,
			Provider:        backend.Provider,
			IsolationPolicy: firstIsolationPolicy(policies),
			CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
				return buildClaudeCommandFromConfig(ctx, backend.Command, cfg.Shell, args)
			},
			TurnTimeout: durationFromMillis(cfg.TurnTimeoutMS), StallTimeout: durationFromMillis(cfg.StallTimeoutMS),
		})
	case workflowconfig.AgentBackendAntigravity:
		cfg := backend.AntigravityOptions()
		return antigravity.NewAgentBackend(antigravity.Options{
			BackendID:       backend.ID,
			CapacityProfile: workflowconfig.ProviderIdentity(backend),
			IsolationPolicy: firstIsolationPolicy(policies),
			CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
				return buildClaudeCommandFromConfig(ctx, backend.Command, cfg.Shell, args)
			},
			Home: cfg.Home, Provider: backend.Provider, Effort: cfg.Effort,
			TurnTimeout: durationFromMillis(cfg.TurnTimeoutMS), StallTimeout: durationFromMillis(cfg.StallTimeoutMS),
		})
	case workflowconfig.AgentBackendCodex:
		return buildCodexAgentBackendContext(ctx, backend.Command, backend.CodexOptions(), policies...)
	case workflowconfig.AgentBackendPiAgent:
		cfg := backend.PiAgentOptions()
		authDir, known := piAuthDirFromCommand(strings.TrimSpace(backend.Command))
		return piagent.NewAgentBackend(piagent.Options{
			BackendID:       backend.ID,
			IsolationPolicy: firstIsolationPolicy(policies),
			CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
				return buildClaudeCommandFromConfig(ctx, backend.Command, cfg.Shell, args)
			},
			Provider: backend.Provider, ThinkingLevel: cfg.ThinkingLevel, Tools: cfg.Tools, SessionDir: cfg.SessionDir,
			AuthDir: authDir, UnknownAuthDir: !known,
			TurnTimeout: durationFromMillis(cfg.TurnTimeoutMS), StallTimeout: durationFromMillis(cfg.StallTimeoutMS),
		})
	case workflowconfig.AgentBackendClaudeCode:
		return buildClaudeAgentBackend(ctx, backend.Command, backend.ClaudeCodeOptions(), policies...)
	default:
		return nil, fmt.Errorf("unsupported agent backend kind %q; supported kinds: %s, %s, %s, %s, %s",
			backend.Kind,
			workflowconfig.AgentBackendCodex,
			workflowconfig.AgentBackendClaudeCode,
			workflowconfig.AgentBackendPiAgent,
			workflowconfig.AgentBackendOpenCode,
			workflowconfig.AgentBackendAntigravity,
		)
	}
}

var claudeConfigDirAssignmentPattern = regexp.MustCompile(`(?:^|[[:space:];])CLAUDE_CONFIG_DIR=(?:"([^"]*)"|'([^']*)'|([^[:space:];|&]+))`)

func claudeConfigDirFromCommand(command string, lookupEnv func(string) (string, bool), userHomeDir func() (string, error)) string {
	return configDirFromCommand(claudeConfigDirAssignmentPattern, command, lookupEnv, userHomeDir)
}

func configDirFromCommand(pattern *regexp.Regexp, command string, lookupEnv func(string) (string, bool), userHomeDir func() (string, error)) string {
	matches := pattern.FindAllStringSubmatch(command, -1)
	if len(matches) == 0 {
		return ""
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if userHomeDir == nil {
		userHomeDir = os.UserHomeDir
	}
	last := matches[len(matches)-1]
	var value string
	expandEnv := false
	expandTilde := false
	switch {
	case last[2] != "":
		value = last[2]
	case last[1] != "":
		value = last[1]
		expandEnv = true
	case last[3] != "":
		value = last[3]
		expandEnv = true
		expandTilde = true
	default:
		return ""
	}
	if expandEnv {
		value = os.Expand(value, func(name string) string {
			v, _ := lookupEnv(name)
			return v
		})
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if expandTilde && (value == "~" || strings.HasPrefix(value, "~/")) {
		home, err := userHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return ""
		}
		value = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(value, "~"), "/"))
	}
	return filepath.Clean(value)
}

var claudeDirectCommandPattern = regexp.MustCompile(`^(?:env[ \t]+)?(?:CLAUDE_CONFIG_DIR=(?:"[a-zA-Z0-9_/.$~{} -]+"|'[^']+'|[a-zA-Z0-9_/.~\${}-]+)[ \t]+)?(?:/(?:[a-zA-Z0-9_.-]+/)*)?claude$`)

func claudeUsageConfigDir(command string) (string, bool) {
	if !claudeDirectCommandPattern.MatchString(command) {
		return "", false
	}
	dir := claudeConfigDirFromCommand(command, os.LookupEnv, os.UserHomeDir)
	return dir, !strings.Contains(command, "CLAUDE_CONFIG_DIR=") || filepath.IsAbs(dir)
}

var piDirectCommandPattern = regexp.MustCompile(`^(?:(?:/usr/bin/)?env[ \t]+)?(?:PI_CODING_AGENT_DIR=(?:"((?:\$HOME|\$\{HOME\})?/[a-zA-Z0-9_./ -]*)"|'(/[^']*)'|((?:\$HOME|\$\{HOME\}|~)?/[a-zA-Z0-9_./-]*))[ \t]+)?(?:/(?:[a-zA-Z0-9_.-]+/)*)?pi$`)

func piAuthDirFromCommand(command string) (string, bool) {
	if !piDirectCommandPattern.MatchString(command) {
		return "", false
	}
	dir := configDirFromCommand(piDirectCommandPattern, command, os.LookupEnv, os.UserHomeDir)
	return dir, !strings.Contains(command, "PI_CODING_AGENT_DIR=") || filepath.IsAbs(dir)
}

type shellWord struct {
	text         string
	leadingTilde bool
}

type claudeCommandProfile struct {
	configDir               string
	homeDir                 string
	disableDefaultConfigDir bool
	ignoreAmbientConfigDir  bool
}

type leadingEnvResolver func(prefix string) (configDir string, hasConfigDir bool, homeDir string, hasHome bool, ok bool)

type parsedShellCommand struct {
	words                      []shellWord
	leadingAssignmentEnd       int
	dependentLeadingAssignment bool
}

func parseClaudeCommandProfileWithResolver(command string, lookupEnv func(string) (string, bool), userHomeDir func() (string, error), resolveLeading leadingEnvResolver) claudeCommandProfile {
	profile, _ := parseClaudeCommandProfile(command, lookupEnv, userHomeDir, resolveLeading)
	return profile
}

func parseClaudeCommandProfile(command string, lookupEnv func(string) (string, bool), userHomeDir func() (string, error), resolveLeading leadingEnvResolver) (claudeCommandProfile, bool) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	parsed, ok := splitSimpleShellWordsWithEnv(command, lookupEnv)
	if !ok || len(parsed.words) == 0 {
		return claudeCommandProfile{disableDefaultConfigDir: true}, false
	}
	words := parsed.words
	var (
		hasExplicitDir           bool
		effectiveDir             string
		expandDirTilde           bool
		clearedConfigDir         bool
		hasExplicitHome          bool
		effectiveHome            string
		expandHomeTilde          bool
		clearedHome              bool
		leadingAssignedConfigDir bool
		leadingAssignedHome      bool
		postTouchedConfigDir     bool
		postTouchedHome          bool
	)
	recordAssignment := func(word shellWord, leading bool) {
		name, value, found := strings.Cut(word.text, "=")
		if !found {
			return
		}
		switch name {
		case "CLAUDE_CONFIG_DIR":
			if leading {
				leadingAssignedConfigDir = true
			} else {
				postTouchedConfigDir = true
			}
			hasExplicitDir = true
			clearedConfigDir = false
			effectiveDir = value
			expandDirTilde = word.leadingTilde
		case "HOME":
			if leading {
				leadingAssignedHome = true
			} else {
				postTouchedHome = true
			}
			hasExplicitHome = true
			clearedHome = false
			effectiveHome = value
			expandHomeTilde = word.leadingTilde
		}
	}
	clearVar := func(name string) {
		switch name {
		case "CLAUDE_CONFIG_DIR":
			postTouchedConfigDir = true
			clearedConfigDir = true
			hasExplicitDir = false
			effectiveDir = ""
			expandDirTilde = false
		case "HOME":
			postTouchedHome = true
			clearedHome = true
			hasExplicitHome = false
			effectiveHome = ""
			expandHomeTilde = false
		}
	}
	i := 0
	for i < len(words) && isShellEnvAssignment(words[i].text) {
		recordAssignment(words[i], true)
		i++
	}
	if i < len(words) && words[i].text == "exec" {
		i++
		for i < len(words) {
			tok := words[i].text
			if tok == "--" {
				i++
				break
			}
			if !strings.HasPrefix(tok, "-") || len(tok) == 1 {
				break
			}
			flagOK := true
			consumedArg := false
			for j := 1; j < len(tok); j++ {
				switch tok[j] {
				case 'c':
					clearVar("CLAUDE_CONFIG_DIR")
					clearVar("HOME")
				case 'l':
				case 'a':
					if j+1 < len(tok) {
						consumedArg = true
						break
					}
					if i+1 >= len(words) {
						return claudeCommandProfile{disableDefaultConfigDir: true}, false
					}
					i++
					consumedArg = true
				default:
					flagOK = false
				}
				if !flagOK || consumedArg {
					break
				}
			}
			if !flagOK {
				return claudeCommandProfile{disableDefaultConfigDir: true}, false
			}
			i++
		}
	}
	for i < len(words) && isEnvCommand(words[i].text) {
		i++
		optionsEnded := false
		for i < len(words) {
			tok := words[i].text
			if !optionsEnded {
				if tok == "--" {
					optionsEnded = true
					i++
					continue
				}
				if tok == "-i" || tok == "-" {
					clearVar("CLAUDE_CONFIG_DIR")
					clearVar("HOME")
					i++
					continue
				}
				if tok == "-u" {
					if i+1 >= len(words) {
						return claudeCommandProfile{disableDefaultConfigDir: true}, false
					}
					clearVar(words[i+1].text)
					i += 2
					continue
				}
				if strings.HasPrefix(tok, "-u") && len(tok) > 2 {
					clearVar(strings.TrimPrefix(tok, "-u"))
					i++
					continue
				}
				if strings.HasPrefix(tok, "-") {
					return claudeCommandProfile{disableDefaultConfigDir: true}, false
				}
			}
			if isShellEnvAssignment(tok) {
				recordAssignment(words[i], false)
				i++
				continue
			}
			break
		}
	}
	if i >= len(words) {
		return claudeCommandProfile{disableDefaultConfigDir: true}, false
	}
	executable := words[i].text
	if !isDefaultClaudeExecutable(executable) {
		return claudeCommandProfile{disableDefaultConfigDir: true}, false
	}
	if parsed.dependentLeadingAssignment &&
		((leadingAssignedConfigDir && !postTouchedConfigDir) || (leadingAssignedHome && !postTouchedHome)) {
		if resolveLeading == nil {
			return claudeCommandProfile{disableDefaultConfigDir: true}, true
		}
		resolvedDir, hasResolvedDir, resolvedHome, hasResolvedHome, ok := resolveLeading(strings.TrimSpace(command[:parsed.leadingAssignmentEnd]))
		if !ok {
			return claudeCommandProfile{disableDefaultConfigDir: true}, false
		}
		if leadingAssignedConfigDir && !postTouchedConfigDir {
			hasExplicitDir = hasResolvedDir
			clearedConfigDir = !hasResolvedDir
			effectiveDir = resolvedDir
			expandDirTilde = false
		}
		if leadingAssignedHome && !postTouchedHome {
			hasExplicitHome = hasResolvedHome
			clearedHome = !hasResolvedHome
			effectiveHome = resolvedHome
			expandHomeTilde = false
		}
	}
	resolveDir := func(raw string, expandTilde bool) (string, bool) {
		dir := raw
		if dir == "" {
			return "", false
		}
		if expandTilde && (dir == "~" || strings.HasPrefix(dir, "~/")) {
			home, ok := lookupEnv("HOME")
			if !ok || home == "" {
				if userHomeDir == nil {
					userHomeDir = os.UserHomeDir
				}
				var err error
				home, err = userHomeDir()
				if err != nil || home == "" {
					return "", false
				}
			}
			dir = home + strings.TrimPrefix(dir, "~")
		}
		if abs, err := filepath.Abs(dir); err == nil {
			return filepath.Clean(abs), true
		}
		return filepath.Clean(dir), true
	}
	if hasExplicitDir {
		if effectiveDir != "" {
			dir, ok := resolveDir(effectiveDir, expandDirTilde)
			if !ok {
				return claudeCommandProfile{disableDefaultConfigDir: true}, false
			}
			return claudeCommandProfile{configDir: dir}, false
		}
		clearedConfigDir = true
	}
	if !clearedConfigDir {
		if ambientDir, ok := lookupEnv("CLAUDE_CONFIG_DIR"); ok && ambientDir != "" {
			return claudeCommandProfile{}, false
		}
	}
	if hasExplicitHome {
		homeDir, ok := resolveDir(effectiveHome, expandHomeTilde)
		if !ok {
			return claudeCommandProfile{disableDefaultConfigDir: true}, false
		}
		return claudeCommandProfile{
			homeDir:                homeDir,
			ignoreAmbientConfigDir: clearedConfigDir,
		}, false
	}
	if clearedHome {
		return claudeCommandProfile{disableDefaultConfigDir: true}, false
	}
	if clearedConfigDir {
		return claudeCommandProfile{ignoreAmbientConfigDir: true}, false
	}
	return claudeCommandProfile{}, false
}

func isEnvCommand(word string) bool {
	base := strings.ToLower(filepath.Base(word))
	return base == "env" || base == "env.exe"
}

func isDefaultClaudeExecutable(word string) bool {
	base := strings.ToLower(filepath.Base(word))
	return base == "claude" || base == "claude.exe"
}

func isShellEnvAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	for i := range eq {
		ch := word[i]
		if i == 0 {
			if (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && ch != '_' {
				return false
			}
			continue
		}
		if (ch < 'A' || ch > 'Z') && (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}

func resolveLeadingAssignmentsWithShell(ctx context.Context, shellName string) leadingEnvResolver {
	return func(prefix string) (string, bool, string, bool, bool) {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			return "", false, "", false, false
		}
		normalized := commandshell.NormalizeForOS(shellName, runtime.GOOS)
		base := strings.ToLower(strings.TrimSuffix(filepath.Base(normalized), ".exe"))
		switch base {
		case "sh", "bash", "dash", "zsh", "ksh", "ash":
		default:
			return "", false, "", false, false
		}
		shCmd := "sh"
		if shPath, err := exec.LookPath("sh"); err == nil && shPath != "" && !strings.Contains(shPath, "'") {
			shCmd = "'" + shPath + "'"
		}
		if ctx == nil {
			ctx = context.Background()
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		probe := prefix + " " + shCmd + ` -c 'printf "%s\000%s\000%s\000%s" "${CLAUDE_CONFIG_DIR+1}" "$CLAUDE_CONFIG_DIR" "${HOME+1}" "$HOME"'`
		cmd := commandshell.Command(probeCtx, probe, shellName)
		procgroup.Configure(probeCtx, cmd)
		out, err := commandshell.CommandOutput(probeCtx, cmd, false)
		if err != nil {
			return "", false, "", false, false
		}
		parts := strings.Split(string(out), "\x00")
		if len(parts) != 4 {
			return "", false, "", false, false
		}
		return parts[1], parts[0] == "1", parts[3], parts[2] == "1", true
	}
}

func splitSimpleShellWordsWithEnv(command string, lookupEnv func(string) (string, bool)) (parsedShellCommand, bool) {
	var parsed parsedShellCommand
	var current strings.Builder
	inToken := false
	leadingTilde := false
	afterEquals := false
	sawEquals := false
	inLeadingAssignments := true
	canBeAssignment := true
	seenAssignmentEq := false
	leadingAssignmentNames := make(map[string]struct{})
	var quote byte
	flush := func(endIdx int) {
		if !inToken {
			return
		}
		text := current.String()
		if inLeadingAssignments && seenAssignmentEq {
			name, value, _ := strings.Cut(text, "=")
			if leadingTilde && (value == "~" || strings.HasPrefix(value, "~/")) {
				if _, ok := leadingAssignmentNames["HOME"]; ok {
					parsed.dependentLeadingAssignment = true
				}
			}
			leadingAssignmentNames[name] = struct{}{}
			parsed.leadingAssignmentEnd = endIdx
		} else {
			inLeadingAssignments = false
		}
		parsed.words = append(parsed.words, shellWord{text: text, leadingTilde: leadingTilde})
		current.Reset()
		inToken = false
		leadingTilde = false
		afterEquals = false
		sawEquals = false
		canBeAssignment = inLeadingAssignments
		seenAssignmentEq = false
	}
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '`' {
				return parsedShellCommand{}, false
			}
			if quote == '"' && ch == '\\' && i+1 < len(command) {
				next := command[i+1]
				switch next {
				case '$', '`', '"', '\\':
					i++
					current.WriteByte(next)
				case '\n':
					i++
				default:
					current.WriteByte(ch)
				}
				continue
			}
			if quote == '"' && ch == '$' {
				expanded, name, next, ok := expandShellVar(command, i, lookupEnv)
				if !ok {
					return parsedShellCommand{}, false
				}
				if inLeadingAssignments && seenAssignmentEq && name != "" {
					if _, ok := leadingAssignmentNames[name]; ok {
						parsed.dependentLeadingAssignment = true
					}
				}
				current.WriteString(expanded)
				i = next
				continue
			}
			current.WriteByte(ch)
			continue
		}
		switch ch {
		case ';', '|', '&', '`', '\n', '\r':
			return parsedShellCommand{}, false
		case '\'', '"':
			if !seenAssignmentEq {
				canBeAssignment = false
			}
			quote = ch
			inToken = true
			afterEquals = false
		case '\\':
			if !seenAssignmentEq {
				canBeAssignment = false
			}
			if i+1 >= len(command) {
				return parsedShellCommand{}, false
			}
			i++
			current.WriteByte(command[i])
			inToken = true
			afterEquals = false
		case '$':
			if !seenAssignmentEq {
				canBeAssignment = false
			}
			expanded, name, next, ok := expandShellVar(command, i, lookupEnv)
			if !ok {
				return parsedShellCommand{}, false
			}
			if inLeadingAssignments && seenAssignmentEq && name != "" {
				if _, ok := leadingAssignmentNames[name]; ok {
					parsed.dependentLeadingAssignment = true
				}
			}
			current.WriteString(expanded)
			i = next
			inToken = true
			afterEquals = false
		case ' ', '\t':
			flush(i)
		default:
			if afterEquals && ch == '~' {
				leadingTilde = true
			}
			if !inToken && ch == '~' {
				leadingTilde = true
			}
			afterEquals = false
			if ch == '=' && !sawEquals && isShellEnvAssignment(current.String()+"=") {
				sawEquals = true
				afterEquals = true
				if canBeAssignment {
					seenAssignmentEq = true
				}
			}
			current.WriteByte(ch)
			inToken = true
		}
	}
	if quote != 0 {
		return parsedShellCommand{}, false
	}
	flush(len(command))
	return parsed, true
}

func expandShellVar(command string, start int, lookupEnv func(string) (string, bool)) (string, string, int, bool) {
	if start+1 >= len(command) {
		return "$", "", start, true
	}
	next := command[start+1]
	if next == '(' {
		return "", "", start, false
	}
	if next == '{' {
		end := strings.IndexByte(command[start+2:], '}')
		if end < 0 {
			return "", "", start, false
		}
		name := command[start+2 : start+2+end]
		if !isShellVarName(name) {
			return "", "", start, false
		}
		value, _ := lookupEnv(name)
		return value, name, start + 2 + end, true
	}
	if (next < 'A' || next > 'Z') && (next < 'a' || next > 'z') && next != '_' {
		return "$", "", start, true
	}
	end := start + 2
	for end < len(command) {
		c := command[end]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			break
		}
		end++
	}
	name := command[start+1 : end]
	value, _ := lookupEnv(name)
	return value, name, end - 1, true
}

func isShellVarName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if i == 0 {
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && c != '_' {
				return false
			}
			continue
		}
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func buildClaudeAgentBackend(ctx context.Context, command string, cfg workflowconfig.ClaudeCodeOptions, policies ...func() (isolation.Policy, error)) (runnerpkg.AgentBackend, error) {
	return buildClaudeAgentBackendWithOptionsContext(ctx, command, cfg, claudecode.Options{}, policies...)
}

func buildClaudeAgentBackendWithOptions(command string, cfg workflowconfig.ClaudeCodeOptions, overrides claudecode.Options, policies ...func() (isolation.Policy, error)) (runnerpkg.AgentBackend, error) {
	return buildClaudeAgentBackendWithOptionsContext(context.Background(), command, cfg, overrides, policies...)
}

func buildClaudeAgentBackendWithOptionsContext(ctx context.Context, command string, cfg workflowconfig.ClaudeCodeOptions, overrides claudecode.Options, policies ...func() (isolation.Policy, error)) (runnerpkg.AgentBackend, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("claude command is required")
	}
	profile, needsLeadingResolution := parseClaudeCommandProfile(command, os.LookupEnv, os.UserHomeDir, nil)
	resolveProfile := overrides.ResolveProfile
	if resolveProfile == nil && needsLeadingResolution {
		shellName := cfg.Shell
		resolveProfile = func(resolveCtx context.Context) claudecode.Profile {
			if resolveCtx == nil {
				resolveCtx = ctx
			}
			resolved := parseClaudeCommandProfileWithResolver(command, os.LookupEnv, os.UserHomeDir, resolveLeadingAssignmentsWithShell(resolveCtx, shellName))
			return claudecode.Profile{
				ConfigDir:               resolved.configDir,
				HomeDir:                 resolved.homeDir,
				DisableDefaultConfigDir: resolved.disableDefaultConfigDir,
				IgnoreAmbientConfigDir:  resolved.ignoreAmbientConfigDir,
			}
		}
	}
	capacityAccount := profile.configDir
	if capacityAccount == "" && profile.homeDir != "" {
		capacityAccount = filepath.Join(profile.homeDir, ".claude")
	}
	if capacityAccount == "" {
		capacityAccount = command
	}

	agentBackend, err := claudecode.NewAgentBackend(claudecode.Options{
		IsolationPolicy: firstIsolationPolicy(policies),
		CommandFactoryWithArgs: func(ctx context.Context, args []string) *exec.Cmd {
			return buildClaudeCommandFromConfig(ctx, command, cfg.Shell, args)
		},
		PermissionMode:          cfg.PermissionMode,
		Effort:                  cfg.Effort,
		AllowedTools:            cfg.AllowedTools,
		DisallowedTools:         cfg.DisallowedTools,
		IncludePartialMessages:  cfg.IncludePartialMessages,
		ExtraArgs:               cfg.ExtraArgs,
		TurnTimeout:             durationFromMillis(cfg.TurnTimeoutMS),
		StallTimeout:            durationFromMillis(cfg.StallTimeoutMS),
		ConfigDir:               profile.configDir,
		HomeDir:                 profile.homeDir,
		DisableDefaultConfigDir: profile.disableDefaultConfigDir,
		IgnoreAmbientConfigDir:  profile.ignoreAmbientConfigDir,
		ResolveProfile:          resolveProfile,
		CapacityAccount:         capacityAccount,
		UsageURL:                overrides.UsageURL,
		HTTPClient:              overrides.HTTPClient,
		ReadKeychain:            overrides.ReadKeychain,
		Now:                     overrides.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("create claude backend: %w", err)
	}
	return agentBackend, nil
}

func buildCodexAgentBackendContext(ctx context.Context, command string, cfg workflowconfig.CodexOptions, policies ...func() (isolation.Policy, error)) (runnerpkg.AgentBackend, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("codex command is required")
	}
	factory, serviceCommand, err := codexprofile.NewTransportFactoryContext(ctx, command, cfg.Shell, buildCodexCommandFromConfig, codexprofile.PrepareCommandForRuntimeContext)
	if err != nil {
		return nil, err
	}

	opts := []codex.AppServerOption{codex.WithThreadPreparation(func(ctx context.Context, threadID string) error {
		return codexprofile.PrepareLegacyRollout(ctx, serviceCommand.Environment["CODEX_HOME"], threadID)
	}), codex.WithCapacityAccount(serviceCommand.Environment["CODEX_HOME"])}
	if timeout := durationFromMillis(cfg.ReadTimeoutMS); timeout > 0 {
		opts = append(opts, codex.WithReadTimeout(timeout))
	}
	if timeout := durationFromMillis(cfg.TurnTimeoutMS); timeout > 0 {
		opts = append(opts, codex.WithTurnTimeout(timeout))
	}

	client, err := codex.NewAppServer(factory, opts...)
	if err != nil {
		return nil, fmt.Errorf("create codex app-server: %w", err)
	}
	backendOptions := codex.OptionsFromConfig(cfg)
	backendOptions.IsolationPolicy = firstIsolationPolicy(policies)
	backend, err := codex.NewAgentBackend(client, backendOptions)
	if err != nil {
		return nil, fmt.Errorf("create codex backend: %w", err)
	}
	return backend, nil
}

func newCodexTransportFactory(command string, shell string, prepare func(string) (codexprofile.ServiceCommand, error)) (*codex.LocalTransportFactory, codexprofile.ServiceCommand, error) {
	return codexprofile.NewTransportFactory(command, shell, buildCodexCommandFromConfig, prepare)
}

func buildCodexCommand(ctx context.Context, cfg workflowconfig.Config) *exec.Cmd {
	return buildCodexCommandFromConfig(ctx, cfg.Codex.Command, cfg.Codex.Shell)
}

func buildCodexCommandFromConfig(ctx context.Context, command string, shell string) *exec.Cmd {
	command = strings.TrimSpace(command)
	if codex.ConversationTurn(ctx) {
		command = withCodexQuestionFeature(command)
	}
	return commandshell.Command(ctx, command, shell)
}

// codexQuestionFeature is the Codex feature that lists request_user_input
// among the tools of an ordinary turn. Codex 0.154 offers the tool in its
// default collaboration mode only behind this flag, and a model that is told
// to ask a question without the tool answers "I'll wait for your answer"
// instead. Only a turn bound to a live conversation has a human to answer, so
// only its app-server process gets the feature.
const codexQuestionFeature = "default_mode_request_user_input"

// withCodexQuestionFeature appends the feature to an app-server command that
// does not already name it. Other commands and commands that already set the
// feature are returned unchanged.
func withCodexQuestionFeature(command string) string {
	fields := strings.Fields(command)
	if !slices.Contains(fields, "app-server") || strings.Contains(command, codexQuestionFeature) {
		return command
	}
	return command + " --enable " + codexQuestionFeature
}

func buildClaudeCommandFromConfig(ctx context.Context, command string, shell string, args []string) *exec.Cmd {
	return commandshell.CommandWithArgs(ctx, strings.TrimSpace(command), shell, args)
}

// publishSnapshots ticks at interval, building a merged telemetry snapshot
// across every running project's orchestrator and publishing it to hub until
// ctx is cancelled.
func publishSnapshots(
	ctx context.Context,
	registry *project.Registry,
	poolSource agentPoolSnapshotSource,
	snapshotPublisher telemetrySnapshotPublisher,
	seq *atomic.Uint64,
	shutdown *ShutdownController,
	lifetimeSource lifetimeTotalsSource,
	dashboardURL string,
	providerStatus providerStatusEnricher,
	interval time.Duration,
	now func() time.Time,
	runnerHeartbeat runnerHeartbeatSource,
	updateSources ...autoUpdateStatusSource,
) {
	if registry == nil || snapshotPublisher == nil {
		return
	}
	if interval <= 0 {
		interval = defaultSnapshotInterval
	}
	if now == nil {
		now = time.Now
	}
	if seq == nil {
		seq = &atomic.Uint64{}
	}

	trend := newTokenTrendRecorder(defaultTokenTrendWindowSize)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var heartbeatDone chan error
	defer func() {
		if heartbeatDone != nil {
			<-heartbeatDone
		}
	}()

	for {
		if err := publishSnapshotOnce(ctx, registry, poolSource, snapshotPublisher, seq, shutdown, now(), trend, lifetimeSource, dashboardURL, providerStatus, updateSources...); err != nil {
			slog.Default().Warn("publish telemetry snapshot failed", "error", err)
		}
		if heartbeatDone != nil {
			select {
			case err := <-heartbeatDone:
				if err != nil && ctx.Err() == nil {
					slog.Default().Warn("report runner heartbeat failed", "error", err)
				}
				heartbeatDone = nil
			default:
			}
		}
		if runnerHeartbeat != nil && heartbeatDone == nil && ctx.Err() == nil {
			heartbeatDone = make(chan error, 1)
			go func(result chan<- error) {
				result <- runnerHeartbeat.Heartbeat(ctx)
			}(heartbeatDone)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func republishSnapshotsOnProjectEvents(
	ctx context.Context,
	events *hub.Hub[project.Event],
	snapshotHub *hub.Hub[telemetry.Snapshot],
	logger *slog.Logger,
) {
	if events == nil || snapshotHub == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}
	sub, err := events.Subscribe(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("subscribe project events for snapshot republish failed", "error", err)
		}
		return
	}
	defer sub.Close()

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-sub.C():
			if !ok {
				return
			}
			switch event.Kind {
			case project.EventPaused:
				logger.Info("project paused", "project_id", event.ProjectID)
			case project.EventUnpaused:
				logger.Info("project unpaused", "project_id", event.ProjectID)
			}
			republishLatestSnapshot(snapshotHub, logger)
		}
	}
}

func republishLatestSnapshot(snapshotHub *hub.Hub[telemetry.Snapshot], logger *slog.Logger) {
	if snapshotHub == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	if err := snapshotHub.Republish(); err != nil {
		logger.Warn("republish telemetry snapshot failed", "error", err)
	}
}

func persistBoardSnapshots(
	ctx context.Context,
	snapshotHub *hub.Hub[telemetry.Snapshot],
	cache boardsnapshot.Store,
	interval time.Duration,
	logger *slog.Logger,
) {
	if snapshotHub == nil || cache == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = defaultBoardSnapshotInterval
	}
	if logger == nil {
		logger = slog.Default()
	}
	subscription, err := snapshotHub.Subscribe(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("subscribe board snapshot cache failed", "error", err)
		}
		return
	}
	defer subscription.Close()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var pending telemetry.Snapshot
	dirty := false
	for {
		select {
		case <-ctx.Done():
			return
		case snapshot, ok := <-subscription.C():
			if !ok {
				return
			}
			if boardsnapshot.Eligible(snapshot) {
				pending = snapshot
				dirty = true
			}
		case <-ticker.C:
			if !dirty {
				continue
			}
			if err := cache.Save(ctx, pending); err != nil {
				logger.Warn("persist board snapshot failed", "error", err)
				continue
			}
			dirty = false
		}
	}
}

func publishStartupSnapshotOnce(
	ctx context.Context,
	cfg globalconfig.Config,
	snapshotPublisher telemetrySnapshotPublisher,
	lifetimeSource lifetimeTotalsSource,
	dashboardURL string,
	now time.Time,
	updateSources ...autoUpdateStatusSource,
) error {
	if snapshotPublisher == nil {
		return nil
	}
	snapshot := startupSnapshot(ctx, cfg, lifetimeSource, dashboardURL, now, updateSources...)
	if err := snapshotPublisher.Publish(snapshot); err != nil {
		return fmt.Errorf("publish startup snapshot: %w", err)
	}
	return nil
}

func startupSnapshot(
	ctx context.Context,
	cfg globalconfig.Config,
	lifetimeSource lifetimeTotalsSource,
	dashboardURL string,
	now time.Time,
	updateSources ...autoUpdateStatusSource,
) telemetry.Snapshot {
	refresh := telemetry.Refresh{Status: telemetry.RefreshStatusInitializing}
	unknown := telemetry.SnapshotSection{Source: telemetry.SnapshotSourceUnknown}
	snapshot := telemetry.Snapshot{
		GeneratedAt:    now,
		Tracker:        unknown,
		Runtime:        unknown,
		Instance:       startupSnapshotInstance(cfg),
		Projects:       startupProjectSnapshots(cfg, refresh, now),
		DashboardURL:   cleanDashboardURL(dashboardURL),
		Shutdown:       telemetry.Shutdown{Status: "running"},
		Refresh:        refresh,
		LifetimeTotals: lifetimeTotals(ctx, lifetimeSource, telemetry.LifetimeTotals{}),
		Update:         telemetryUpdateStatus(updateSources),
	}
	switch len(snapshot.Projects) {
	case 0:
	case 1:
		snapshot.Project = snapshot.Projects[0].Project
	default:
		snapshot.Project = telemetry.Project{DisplayName: "multiple projects"}
	}
	return snapshot
}

func startupSnapshotInstance(cfg globalconfig.Config) telemetry.Instance {
	identity := cfg.Global.Identity
	identity.Normalize()
	return telemetry.Instance{
		Name:        identity.Name,
		GitHubLogin: identity.GitHubLogin,
	}
}

func startupProjectSnapshots(cfg globalconfig.Config, refresh telemetry.Refresh, now time.Time) []telemetry.ProjectSnapshot {
	out := make([]telemetry.ProjectSnapshot, 0, len(cfg.Projects))
	unknown := telemetry.SnapshotSection{Source: telemetry.SnapshotSourceUnknown}
	for _, projectConfig := range cfg.Projects {
		id := strings.TrimSpace(projectConfig.ID)
		if id == "" {
			continue
		}
		projectConfig.GlobalActiveHours = cfg.Global.ActiveHours
		out = append(out, telemetry.ProjectSnapshot{
			Project: projectSnapshotMetadataFromConfig(projectConfig, now),
			Tracker: unknown,
			Runtime: unknown,
			Refresh: refresh,
		})
	}
	return out
}

func publishSnapshotOnce(
	ctx context.Context,
	registry *project.Registry,
	poolSource agentPoolSnapshotSource,
	snapshotPublisher telemetrySnapshotPublisher,
	seq *atomic.Uint64,
	shutdown *ShutdownController,
	now time.Time,
	trend *tokenTrendRecorder,
	lifetimeSource lifetimeTotalsSource,
	dashboardURL string,
	providerStatus providerStatusEnricher,
	updateSources ...autoUpdateStatusSource,
) error {
	merged := telemetry.Snapshot{GeneratedAt: now}
	trackedProjects := registry.List()
	projectHealth := registry.Health()
	if len(projectHealth) == 0 {
		return nil
	}
	tracked := make(map[project.ID]struct{}, len(trackedProjects))
	for _, trackedProject := range trackedProjects {
		tracked[trackedProject.ID()] = struct{}{}
		if host := trackedProject.HostCache(); host != nil {
			merged.HostCache = host
		}
		projectMetadata := projectSnapshotMetadata(trackedProject, now)
		if !trackedProject.Running() {
			if trackedProject.Paused() {
				merged = mergeSnapshot(merged, telemetry.Snapshot{
					Project:      projectMetadata,
					Runtime:      liveSnapshotSection(now),
					DashboardURL: cleanDashboardURL(dashboardURL),
					Shutdown:     telemetry.Shutdown{Status: "running"},
				})
				continue
			}
			if runtimeErr := trackedProject.RuntimeError(); runtimeErr.Message != "" {
				merged = mergeSnapshot(merged, telemetry.Snapshot{
					Project:      projectMetadata,
					Tracker:      unknownSnapshotSection(),
					Runtime:      unknownSnapshotSection(),
					DashboardURL: cleanDashboardURL(dashboardURL),
					Shutdown:     telemetry.Shutdown{Status: "running"},
					Refresh:      runtimeErrorRefresh(runtimeErr),
				})
				continue
			}
			nextRefreshAt := now
			refresh := telemetry.Refresh{Status: telemetry.RefreshStatusInitializing, NextRefreshAt: &nextRefreshAt}
			merged = mergeSnapshot(merged, telemetry.Snapshot{
				Project:      projectMetadata,
				Tracker:      unknownSnapshotSection(),
				Runtime:      unknownSnapshotSection(),
				DashboardURL: cleanDashboardURL(dashboardURL),
				Shutdown:     telemetry.Shutdown{Status: "running"},
				Refresh:      refresh,
			})
			continue
		}
		orch := trackedProject.Orchestrator()
		if orch == nil {
			continue
		}
		state, err := readTelemetrySource(ctx, "project_state", string(trackedProject.ID()), orch.State)
		if err != nil {
			lastErrorAt := now
			merged = mergeSnapshot(merged, telemetry.Snapshot{
				Project:      projectMetadata,
				Tracker:      unknownSnapshotSection(),
				Runtime:      unknownSnapshotSection(),
				DashboardURL: cleanDashboardURL(dashboardURL),
				Shutdown:     telemetry.Shutdown{Status: "running"},
				Refresh: telemetry.Refresh{
					Status:      telemetry.RefreshStatusDegraded,
					LastError:   err.Error(),
					LastErrorAt: &lastErrorAt,
				},
			})
			continue
		}
		snapshot := state.Snapshot(now)
		snapshot.Project = projectMetadata
		snapshot.Tracker = unknownSnapshotSection()
		if !state.LastRefreshAt.IsZero() {
			snapshot.Tracker = liveSnapshotSection(state.LastRefreshAt)
		}
		if snapshot.Runtime.IsZero() {
			snapshot.Runtime = liveSnapshotSection(now)
		}
		snapshot.DashboardURL = cleanDashboardURL(dashboardURL)
		merged = mergeSnapshot(merged, snapshot)
	}
	for _, health := range projectHealth {
		id := project.ID(health.Project.ID)
		if _, ok := tracked[id]; ok {
			continue
		}
		merged = mergeSnapshot(merged, telemetry.Snapshot{
			Project:      projectSnapshotMetadataFromConfig(health.Project, now),
			Tracker:      unknownSnapshotSection(),
			Runtime:      unknownSnapshotSection(),
			DashboardURL: cleanDashboardURL(dashboardURL),
			Shutdown:     telemetry.Shutdown{Status: "running"},
			Refresh: runtimeErrorRefresh(project.RuntimeError{
				Message:     health.LastError,
				At:          health.LastErrorAt,
				NextRetryAt: health.NextRetryAt,
				Terminal:    health.RetryStopped,
			}),
		})
	}
	merged = dedupeSnapshotIssues(merged)
	if providerStatus != nil {
		merged = providerStatus.Enrich(merged, providerStatusSources(registry))
	}
	merged.AgentPools = telemetryAgentPools(poolSource)
	if trend != nil {
		merged = trend.apply(merged)
	}
	previous, _ := snapshotPublisher.Latest()
	merged.LifetimeTotals = lifetimeTotals(ctx, lifetimeSource, previous.LifetimeTotals)
	merged.Update = telemetryUpdateStatus(updateSources)
	if merged.Update.State == "draining" {
		merged.Update.ActiveAttempts = len(merged.Running)
	}
	if status, ok := shutdown.currentShutdownStatus(); ok {
		merged.Shutdown = status
	}
	merged.Seq = seq.Add(1)
	summarizeSnapshotSections(&merged)
	if current, ok := snapshotPublisher.Latest(); ok {
		merged = composeLastKnownTrackerState(current, merged, now)
	}
	if err := snapshotPublisher.Publish(merged); err != nil {
		return fmt.Errorf("publish snapshot: %w", err)
	}
	return nil
}

func providerStatusSources(registry *project.Registry) []statuspage.Source {
	if registry == nil {
		return nil
	}
	projects := registry.List()
	sources := make([]statuspage.Source, 0, len(projects))
	for _, trackedProject := range projects {
		if trackedProject == nil {
			continue
		}
		tracker := trackedProject.Workflow().Config.Tracker
		if strings.TrimSpace(tracker.StatusPageURL) == "" {
			continue
		}
		sources = append(sources, statuspage.SourceForTracker(string(trackedProject.ID()), tracker.Kind, tracker.StatusPageURL))
	}
	return sources
}

func telemetryUpdateStatus(sources []autoUpdateStatusSource) telemetry.Update {
	if len(sources) == 0 || sources[0] == nil {
		return telemetry.Update{}
	}
	status := sources[0].Status()
	return telemetry.Update{
		Enabled:            status.Enabled,
		AutoApplyEnabled:   status.AutoApplyEnabled,
		CheckIntervalHours: int(status.CheckInterval / time.Hour),
		State:              status.State,
		LastCheckAt:        status.LastCheckAt,
		LastAppliedVersion: status.LastAppliedVersion,
		NextCheckAt:        status.NextCheckAt,
		AvailableVersion:   status.AvailableVersion,
		PendingSince:       status.PendingSince,
		MaxDeferralHours:   int(status.MaxDeferral / time.Hour),
		Critical:           status.Critical,
		LastError:          status.LastError,
	}
}

func projectSnapshotMetadata(trackedProject *project.Project, now time.Time) telemetry.Project {
	if trackedProject == nil {
		return telemetry.Project{}
	}

	cfg := trackedProject.Config()
	workflow := trackedProject.Workflow()
	metadata := projectSnapshotMetadataFromConfig(cfg, now)
	metadata.URL = projectURLFromWorkflow(workflow.Config)
	metadata.ActiveHours = telemetryActiveHours(project.EffectiveActiveHours(cfg, workflow.Config.ActiveHours), cfg.ActiveHoursOverrideUntil, now)
	return metadata
}

func projectSnapshotMetadataFromConfig(cfg globalconfig.Project, now time.Time) telemetry.Project {
	id := strings.TrimSpace(cfg.ID)
	pool := strings.TrimSpace(cfg.Pool)
	if pool == "" {
		pool = scheduler.DefaultPoolName
	}
	return telemetry.Project{
		ID:          id,
		DisplayName: id,
		Color:       projectcolor.ColorFor(id, cfg.Color),
		Pool:        pool,
		ActiveHours: telemetryActiveHours(project.EffectiveActiveHours(cfg, activehours.Config{}), cfg.ActiveHoursOverrideUntil, now),
	}
}

func telemetryActiveHours(config activehours.Config, overrideValue string, now time.Time) telemetry.ActiveHours {
	if !config.Configured() {
		return telemetry.ActiveHours{}
	}
	overrideUntil := activehours.ParsePersistedOverride(overrideValue)
	status, err := activehours.Evaluate(config, now, overrideUntil)
	if err != nil {
		return telemetry.ActiveHours{Configured: true, Timezone: config.Timezone}
	}
	return telemetry.ActiveHoursFromStatus(status)
}

func telemetryAgentPools(source agentPoolSnapshotSource) []telemetry.AgentPool {
	if source == nil {
		return nil
	}
	snapshots := source.PoolSnapshots()
	pools := make([]telemetry.AgentPool, 0, len(snapshots))
	for _, snapshot := range snapshots {
		name := strings.TrimSpace(snapshot.Name)
		if name == "" || snapshot.Capacity <= 0 {
			continue
		}
		pools = append(pools, telemetry.AgentPool{
			Name:       name,
			Used:       snapshot.Used,
			Capacity:   snapshot.Capacity,
			Guaranteed: snapshot.Guaranteed,
			BurstTo:    snapshot.BurstTo,
			Borrowed:   snapshot.Borrowed,
			Available:  snapshot.Available,
			Draining:   snapshot.Draining,
			Reclaiming: snapshot.Reclaiming,
			Generation: snapshot.Generation,
		})
	}
	if len(pools) == 0 {
		return nil
	}
	return pools
}

func runtimeErrorRefresh(runtimeErr project.RuntimeError) telemetry.Refresh {
	lastErrorAt := runtimeErr.At
	refresh := telemetry.Refresh{
		Status:      telemetry.RefreshStatusDegraded,
		LastError:   runtimeErr.Message,
		LastErrorAt: &lastErrorAt,
	}
	if !runtimeErr.NextRetryAt.IsZero() {
		nextRetryAt := runtimeErr.NextRetryAt
		refresh.NextRefreshAt = &nextRetryAt
	}
	return refresh
}

func projectURLFromWorkflow(cfg workflowconfig.Config) string {
	slug := strings.TrimSpace(cfg.Tracker.ProjectSlug)
	if strings.HasPrefix(slug, "http://") || strings.HasPrefix(slug, "https://") {
		return slug
	}
	return ""
}

func cleanDashboardURL(value string) string {
	return strings.TrimSpace(value)
}

type tokenTrendRecorder struct {
	limit  int
	window time.Duration
	points []telemetry.TokenTrendPoint
}

func newTokenTrendRecorder(limit int) *tokenTrendRecorder {
	if limit <= 0 {
		limit = defaultTokenTrendWindowSize
	}
	return &tokenTrendRecorder{limit: limit, window: defaultTokenThroughputWindow}
}

func (r *tokenTrendRecorder) apply(snapshot telemetry.Snapshot) telemetry.Snapshot {
	if snapshot.Tokens.Input > 0 || snapshot.Tokens.Output > 0 || snapshot.Tokens.Total > 0 {
		total := snapshot.Tokens.Total
		if total <= 0 {
			total = snapshot.Tokens.Input + snapshot.Tokens.Output
		}
		point := telemetry.TokenTrendPoint{
			At:     snapshot.GeneratedAt,
			Input:  snapshot.Tokens.Input,
			Output: snapshot.Tokens.Output,
			Total:  total,
		}
		if r.shouldReset(point) {
			r.points = nil
		}
		r.points = append(r.points, point)
		if len(r.points) > r.limit {
			r.points = append([]telemetry.TokenTrendPoint(nil), r.points[len(r.points)-r.limit:]...)
		}
	} else {
		r.points = nil
	}
	snapshot.TokenTrend = append([]telemetry.TokenTrendPoint(nil), r.points...)
	snapshot.Throughput = r.throughput()
	return snapshot
}

func (r *tokenTrendRecorder) shouldReset(point telemetry.TokenTrendPoint) bool {
	if len(r.points) == 0 {
		return false
	}
	latest := r.points[len(r.points)-1]
	return point.Total < latest.Total || !point.At.After(latest.At)
}

func (r *tokenTrendRecorder) throughput() telemetry.TokenThroughput {
	window := r.window
	if window <= 0 {
		window = defaultTokenThroughputWindow
	}

	throughput := telemetry.TokenThroughput{WindowSeconds: int64(window / time.Second)}
	if len(r.points) < 2 {
		return throughput
	}

	latest := r.points[len(r.points)-1]
	windowStart := latest.At.Add(-window)
	base := latest
	for _, point := range r.points[:len(r.points)-1] {
		if point.At.Before(windowStart) {
			continue
		}
		base = point
		break
	}

	elapsed := latest.At.Sub(base.At).Seconds()
	if elapsed <= 0 {
		return throughput
	}

	tokens := latest.Total - base.Total
	if tokens <= 0 {
		return throughput
	}

	throughput.Tokens = tokens
	throughput.TokensPerSecond = float64(tokens) / elapsed
	return throughput
}

func lifetimeTotals(ctx context.Context, source lifetimeTotalsSource, cached telemetry.LifetimeTotals) telemetry.LifetimeTotals {
	if source == nil {
		cached.Stale = cached.Available
		cached.DegradedReason = "runtime store unavailable"
		return cached
	}
	totals, err := readTelemetrySource(ctx, "lifetime_totals", "", source.LifetimeTotals)
	if err != nil {
		cached.Stale = cached.Available
		cached.ReadFailures++
		cached.DegradedReason = "read runtime store lifetime totals: " + err.Error()
		return cached
	}
	return telemetry.LifetimeTotals{
		Available:             true,
		ReadFailures:          cached.ReadFailures,
		InputTokens:           totals.InputTokens,
		CachedInputTokens:     totals.CachedInputTokens,
		OutputTokens:          totals.OutputTokens,
		ReasoningOutputTokens: totals.ReasoningOutputTokens,
		TotalTokens:           totals.TotalTokens,
		RuntimeSeconds:        totals.RuntimeSeconds,
		Sessions:              totals.Sessions,
		Runs:                  totals.Runs,
		OrphanResumed:         totals.OrphanResumed,
		OrphanFresh:           totals.OrphanFresh,
		ResumedInputTokens:    totals.ResumedInputTokens,
		ResumedCachedTokens:   totals.ResumedCachedTokens,
	}
}

func readTelemetrySource[T any](ctx context.Context, source, projectID string, read func(context.Context) (T, error)) (T, error) {
	readCtx, cancel := context.WithTimeout(ctx, defaultTelemetryReadTimeout)
	defer cancel()
	started := time.Now()
	value, err := read(readCtx)
	if err != nil {
		err = fmt.Errorf("telemetry source %s: %w", source, err)
		if ctx.Err() == nil {
			level := slog.LevelWarn
			if source == "lifetime_totals" {
				level = slog.LevelDebug
			}
			slog.Default().Log(ctx, level, "telemetry source read failed",
				"source", source,
				"project_id", projectID,
				"elapsed", time.Since(started),
				"timeout", defaultTelemetryReadTimeout,
				"error", err,
			)
		}
	}
	return value, err
}

func mergeSnapshot(current, next telemetry.Snapshot) telemetry.Snapshot {
	next = stampSnapshotProjectID(next)
	current.Project = mergeProject(current.Project, next.Project)
	current.Instance = mergeInstance(current.Instance, next.Instance)
	if project := projectSnapshot(next); project.Project != (telemetry.Project{}) {
		current.Projects = append(current.Projects, project)
	}
	if strings.TrimSpace(current.DashboardURL) == "" {
		current.DashboardURL = next.DashboardURL
	}
	current.Refresh = mergeRefresh(current.Refresh, next.Refresh)
	current.Shutdown = mergeShutdown(current.Shutdown, next.Shutdown)

	current.Running = append(current.Running, next.Running...)
	current.WorkAttempts = append(current.WorkAttempts, next.WorkAttempts...)
	current.SchedulerDecisions = append(current.SchedulerDecisions, next.SchedulerDecisions...)
	current.Dispatch = mergeFleetDispatchStatus(current.Dispatch, next.Dispatch, next.GeneratedAt)
	current.DispatchStalls = append(current.DispatchStalls, next.DispatchStalls...)
	current.CleanupFaults = append(current.CleanupFaults, next.CleanupFaults...)
	current.WorkspaceRetention = append(current.WorkspaceRetention, next.WorkspaceRetention...)
	if !next.Release.IsZero() {
		current.Releases = append(current.Releases, next.Release)
		if current.Release.IsZero() {
			current.Release = next.Release
		}
	}
	current.Queue = append(current.Queue, next.Queue...)
	current.Blocked = append(current.Blocked, next.Blocked...)
	current.Completed = append(current.Completed, next.Completed...)
	current.BoardIssues = append(current.BoardIssues, next.BoardIssues...)
	current.Pipeline = append(current.Pipeline, next.Pipeline...)
	current.TrackerDrift.UntrackedOpen = append(current.TrackerDrift.UntrackedOpen, next.TrackerDrift.UntrackedOpen...)
	current.TrackerDrift.OpenTerminal = append(current.TrackerDrift.OpenTerminal, next.TrackerDrift.OpenTerminal...)
	current.TrackerDrift.ClosedActive = append(current.TrackerDrift.ClosedActive, next.TrackerDrift.ClosedActive...)
	current.Budget.Refusals = append(current.Budget.Refusals, next.Budget.Refusals...)
	current.TrackerUnavailable = append(current.TrackerUnavailable, next.TrackerUnavailable...)
	current.ForgeUnavailable = append(current.ForgeUnavailable, next.ForgeUnavailable...)
	current.CIUnavailable = append(current.CIUnavailable, next.CIUnavailable...)
	current.BackendOutages = append(current.BackendOutages, next.BackendOutages...)
	current.DispatchRecoveries = append(current.DispatchRecoveries, next.DispatchRecoveries...)
	current.LaneSignalWarnings = append(current.LaneSignalWarnings, next.LaneSignalWarnings...)
	current.StalenessWarnings = append(current.StalenessWarnings, next.StalenessWarnings...)
	current.StrandedActiveIssues = append(current.StrandedActiveIssues, next.StrandedActiveIssues...)
	current.AgentPools = append(current.AgentPools, next.AgentPools...)
	current.OverloadRetriesLastHour += next.OverloadRetriesLastHour

	current.Counts.Running += next.Counts.Running
	current.Counts.Queue += next.Counts.Queue
	current.Counts.Blocked += next.Counts.Blocked
	current.Counts.Completed += next.Counts.Completed

	current.Tokens.Input += next.Tokens.Input
	current.Tokens.Output += next.Tokens.Output
	current.Tokens.Total += next.Tokens.Total
	current.Tokens.RuntimeSeconds += next.Tokens.RuntimeSeconds

	current.RateLimits = mergeFleetRateLimits(current.RateLimits, next.RateLimits)
	if current.MemoryPressure.ObservedAt.IsZero() || next.MemoryPressure.ObservedAt.After(current.MemoryPressure.ObservedAt) {
		current.MemoryPressure = next.MemoryPressure
	}
	if current.IOPressure.ObservedAt.IsZero() || next.IOPressure.ObservedAt.After(current.IOPressure.ObservedAt) {
		current.IOPressure = next.IOPressure
	}
	if current.CPUPressure.ObservedAt.IsZero() || next.CPUPressure.ObservedAt.After(current.CPUPressure.ObservedAt) {
		current.CPUPressure = next.CPUPressure
	}
	return current
}

func mergeFleetRateLimits(current *telemetry.RateLimits, incoming *telemetry.RateLimits) *telemetry.RateLimits {
	if incoming == nil {
		return current
	}
	if current == nil {
		cloned := *incoming
		cloned.GitHubREST = cloneFleetRateLimitBucket(incoming.GitHubREST)
		cloned.GitHubRESTBudgets = mergeFleetRESTBudgets(nil, incoming.GitHubRESTBudgets)
		cloned.RESTUsage = mergeFleetRESTUsage(nil, incoming.RESTUsage)
		return &cloned
	}

	merged := *current
	merged.GitHubRESTBudgets = mergeFleetRESTBudgets(current.GitHubRESTBudgets, incoming.GitHubRESTBudgets)
	merged.GitHubREST = mergeFleetRESTBucket(current.GitHubREST, incoming.GitHubREST)
	if bucket := fleetRESTBucketFromBudgets(merged.GitHubRESTBudgets); bucket != nil {
		bucket.Cost = rateLimitBucketCost(current.GitHubREST) + rateLimitBucketCost(incoming.GitHubREST)
		merged.GitHubREST = bucket
	}
	merged.RESTUsage = mergeFleetRESTUsage(current.RESTUsage, incoming.RESTUsage)
	if merged.GitHubGraphQL == nil {
		merged.GitHubGraphQL = incoming.GitHubGraphQL
	}
	if merged.GraphQLCost == nil {
		merged.GraphQLCost = incoming.GraphQLCost
	}
	return &merged
}

func rateLimitBucketCost(bucket *telemetry.RateLimitBucket) int64 {
	if bucket == nil {
		return 0
	}
	return bucket.Cost
}

func mergeFleetRESTBucket(current *telemetry.RateLimitBucket, incoming *telemetry.RateLimitBucket) *telemetry.RateLimitBucket {
	if current == nil {
		return cloneFleetRateLimitBucket(incoming)
	}
	if incoming == nil {
		return cloneFleetRateLimitBucket(current)
	}
	chosen := current
	if rateLimitRemainingRatio(incoming) < rateLimitRemainingRatio(current) {
		chosen = incoming
	} else if rateLimitRemainingRatio(incoming) == rateLimitRemainingRatio(current) && rateLimitObservedAfter(incoming, current) {
		chosen = incoming
	}
	merged := cloneFleetRateLimitBucket(chosen)
	merged.Cost = current.Cost + incoming.Cost
	return merged
}

func rateLimitRemainingRatio(bucket *telemetry.RateLimitBucket) float64 {
	if bucket == nil || bucket.Limit <= 0 {
		return 2
	}
	return float64(bucket.Remaining) / float64(bucket.Limit)
}

func rateLimitObservedAfter(left *telemetry.RateLimitBucket, right *telemetry.RateLimitBucket) bool {
	return left != nil && left.ObservedAt != nil && (right == nil || right.ObservedAt == nil || left.ObservedAt.After(*right.ObservedAt))
}

func cloneFleetRateLimitBucket(bucket *telemetry.RateLimitBucket) *telemetry.RateLimitBucket {
	if bucket == nil {
		return nil
	}
	cloned := *bucket
	if bucket.ResetAt != nil {
		resetAt := *bucket.ResetAt
		cloned.ResetAt = &resetAt
	}
	if bucket.ObservedAt != nil {
		observedAt := *bucket.ObservedAt
		cloned.ObservedAt = &observedAt
	}
	return &cloned
}

func mergeFleetRESTBudgets(current []telemetry.RESTBudget, incoming []telemetry.RESTBudget) []telemetry.RESTBudget {
	byKey := make(map[string]telemetry.RESTBudget, len(current)+len(incoming))
	for _, budget := range append(append([]telemetry.RESTBudget(nil), current...), incoming...) {
		key := restBudgetConsumer(budget.Consumer) + "\x00" + strings.TrimSpace(budget.CredentialIdentity) + "\x00" + strings.TrimSpace(budget.EndpointFamily) + "\x00" + strings.TrimSpace(budget.Resource)
		existing, ok := byKey[key]
		if !ok || restBudgetObservedAfter(budget, existing) {
			byKey[key] = cloneFleetRESTBudget(budget)
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	budgets := make([]telemetry.RESTBudget, 0, len(byKey))
	for _, budget := range byKey {
		budgets = append(budgets, budget)
	}
	sort.Slice(budgets, func(i, j int) bool {
		if restBudgetConsumer(budgets[i].Consumer) != restBudgetConsumer(budgets[j].Consumer) {
			return restBudgetConsumer(budgets[i].Consumer) < restBudgetConsumer(budgets[j].Consumer)
		}
		if budgets[i].CredentialIdentity != budgets[j].CredentialIdentity {
			return budgets[i].CredentialIdentity < budgets[j].CredentialIdentity
		}
		if budgets[i].EndpointFamily != budgets[j].EndpointFamily {
			return budgets[i].EndpointFamily < budgets[j].EndpointFamily
		}
		return budgets[i].Resource < budgets[j].Resource
	})
	return budgets
}

func restBudgetObservedAfter(left telemetry.RESTBudget, right telemetry.RESTBudget) bool {
	return left.ObservedAt != nil && (right.ObservedAt == nil || left.ObservedAt.After(*right.ObservedAt))
}

func cloneFleetRESTBudget(budget telemetry.RESTBudget) telemetry.RESTBudget {
	if budget.ResetAt != nil {
		resetAt := *budget.ResetAt
		budget.ResetAt = &resetAt
	}
	if budget.ObservedAt != nil {
		observedAt := *budget.ObservedAt
		budget.ObservedAt = &observedAt
	}
	return budget
}

func fleetRESTBucketFromBudgets(budgets []telemetry.RESTBudget) *telemetry.RateLimitBucket {
	currentByCredentialResource := make(map[string]telemetry.RESTBudget, len(budgets))
	for _, budget := range budgets {
		if restBudgetConsumer(budget.Consumer) != telemetry.RESTConsumerOrchestrator {
			continue
		}
		key := strings.TrimSpace(budget.CredentialIdentity) + "\x00" + strings.TrimSpace(budget.Resource)
		existing, ok := currentByCredentialResource[key]
		if !ok || restBudgetObservedAfter(budget, existing) || (restBudgetObservedTogether(budget, existing) && restBudgetRemainingRatio(budget) < restBudgetRemainingRatio(existing)) {
			currentByCredentialResource[key] = budget
		}
	}
	candidates := make([]telemetry.RESTBudget, 0, len(currentByCredentialResource))
	hasCore := false
	for _, budget := range currentByCredentialResource {
		if strings.EqualFold(strings.TrimSpace(budget.Resource), "core") {
			hasCore = true
		}
		candidates = append(candidates, budget)
	}
	var selected *telemetry.RESTBudget
	for index := range candidates {
		candidate := &candidates[index]
		if hasCore && !strings.EqualFold(strings.TrimSpace(candidate.Resource), "core") {
			continue
		}
		if selected == nil || restBudgetRemainingRatio(*candidate) < restBudgetRemainingRatio(*selected) {
			selected = candidate
		}
	}
	if selected == nil {
		return nil
	}
	return &telemetry.RateLimitBucket{
		Remaining:  selected.Remaining,
		Used:       selected.Used,
		Limit:      selected.Limit,
		ResetAt:    cloneTimePointer(selected.ResetAt),
		ObservedAt: cloneTimePointer(selected.ObservedAt),
	}
}

func restBudgetConsumer(consumer string) string {
	consumer = strings.TrimSpace(consumer)
	if consumer == "" {
		return telemetry.RESTConsumerOrchestrator
	}
	return consumer
}

func restBudgetObservedTogether(left telemetry.RESTBudget, right telemetry.RESTBudget) bool {
	if left.ObservedAt == nil || right.ObservedAt == nil {
		return left.ObservedAt == nil && right.ObservedAt == nil
	}
	return left.ObservedAt.Equal(*right.ObservedAt)
}

func restBudgetRemainingRatio(budget telemetry.RESTBudget) float64 {
	if budget.Limit <= 0 {
		return 2
	}
	return float64(budget.Remaining) / float64(budget.Limit)
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func mergeFleetRESTUsage(current *telemetry.RESTUsage, incoming *telemetry.RESTUsage) *telemetry.RESTUsage {
	if current == nil && incoming == nil {
		return nil
	}
	merged := &telemetry.RESTUsage{}
	contributors := make(map[string]telemetry.RESTUsageContributor)
	divergences := make(map[string]telemetry.RESTUsageDivergence)
	for _, usage := range []*telemetry.RESTUsage{current, incoming} {
		if usage == nil {
			continue
		}
		merged.TotalRequests += usage.TotalRequests
		merged.ConditionalRequests += usage.ConditionalRequests
		merged.NotModifiedRequests += usage.NotModifiedRequests
		merged.BillableRequests += usage.BillableRequests
		merged.RateLimited = merged.RateLimited || usage.RateLimited
		if usage.BackoffUntil != nil && (merged.BackoffUntil == nil || usage.BackoffUntil.After(*merged.BackoffUntil)) {
			backoffUntil := *usage.BackoffUntil
			merged.BackoffUntil = &backoffUntil
		}
		for _, contributor := range usage.Contributors {
			key := restBudgetConsumer(contributor.Consumer) + "\x00" + contributor.CredentialIdentity + "\x00" + contributor.EndpointFamily + "\x00" + contributor.Resource
			existing := contributors[key]
			existing.Consumer = restBudgetConsumer(contributor.Consumer)
			existing.CredentialIdentity = contributor.CredentialIdentity
			existing.EndpointFamily = contributor.EndpointFamily
			existing.Resource = contributor.Resource
			existing.Count += contributor.Count
			existing.Conditional += contributor.Conditional
			existing.NotModified += contributor.NotModified
			existing.Billable += contributor.Billable
			existing.RateLimited = existing.RateLimited || contributor.RateLimited
			if contributor.LastStatus != 0 {
				existing.LastStatus = contributor.LastStatus
			}
			if contributor.Limit > 0 || contributor.Remaining > 0 {
				existing.Limit = contributor.Limit
				existing.Remaining = contributor.Remaining
			}
			if contributor.ResetAt != nil {
				resetAt := *contributor.ResetAt
				existing.ResetAt = &resetAt
			}
			if contributor.RetryAfterMS > existing.RetryAfterMS {
				existing.RetryAfterMS = contributor.RetryAfterMS
			}
			contributors[key] = existing
		}
		for _, divergence := range usage.Divergences {
			resetAt := ""
			if divergence.ResetAt != nil {
				resetAt = divergence.ResetAt.UTC().Format(time.RFC3339Nano)
			}
			key := divergence.CredentialIdentity + "\x00" + divergence.Resource + "\x00" + resetAt
			existing, ok := divergences[key]
			if !ok || divergence.ObservedRequests > existing.ObservedRequests ||
				divergence.ObservedRequests == existing.ObservedRequests && divergence.LastObservedAt != nil &&
					(existing.LastObservedAt == nil || divergence.LastObservedAt.After(*existing.LastObservedAt)) {
				divergences[key] = cloneRESTUsageDivergence(divergence)
			}
		}
	}
	for _, contributor := range contributors {
		merged.Contributors = append(merged.Contributors, contributor)
	}
	for _, divergence := range divergences {
		merged.Divergences = append(merged.Divergences, divergence)
	}
	sort.Slice(merged.Contributors, func(i, j int) bool {
		if restBudgetConsumer(merged.Contributors[i].Consumer) != restBudgetConsumer(merged.Contributors[j].Consumer) {
			return restBudgetConsumer(merged.Contributors[i].Consumer) < restBudgetConsumer(merged.Contributors[j].Consumer)
		}
		if merged.Contributors[i].CredentialIdentity != merged.Contributors[j].CredentialIdentity {
			return merged.Contributors[i].CredentialIdentity < merged.Contributors[j].CredentialIdentity
		}
		return merged.Contributors[i].EndpointFamily < merged.Contributors[j].EndpointFamily
	})
	sort.Slice(merged.Divergences, func(i, j int) bool {
		if merged.Divergences[i].CredentialIdentity != merged.Divergences[j].CredentialIdentity {
			return merged.Divergences[i].CredentialIdentity < merged.Divergences[j].CredentialIdentity
		}
		if merged.Divergences[i].Resource != merged.Divergences[j].Resource {
			return merged.Divergences[i].Resource < merged.Divergences[j].Resource
		}
		return timePointerBefore(merged.Divergences[i].ResetAt, merged.Divergences[j].ResetAt)
	})
	return merged
}

func cloneRESTUsageDivergence(divergence telemetry.RESTUsageDivergence) telemetry.RESTUsageDivergence {
	divergence.WindowStartedAt = cloneTimePointer(divergence.WindowStartedAt)
	divergence.LastObservedAt = cloneTimePointer(divergence.LastObservedAt)
	divergence.ResetAt = cloneTimePointer(divergence.ResetAt)
	return divergence
}

func timePointerBefore(left *time.Time, right *time.Time) bool {
	if left == nil || right == nil {
		return left != nil
	}
	return left.Before(*right)
}

func issueKey(issue telemetry.Issue) string {
	for _, value := range []string{issue.URL, issue.Identifier, issue.ID} {
		if key := strings.TrimSpace(value); key != "" {
			return key
		}
	}
	return ""
}

func dedupeSnapshotIssues(snapshot telemetry.Snapshot) telemetry.Snapshot {
	var removed int
	snapshot.Running, removed = dedupeIssueRows(snapshot.Running, func(row telemetry.Running) telemetry.Issue { return row.Issue })
	snapshot.Counts.Running = dedupedCount(snapshot.Counts.Running, removed, len(snapshot.Running))
	snapshot.Queue, removed = dedupeIssueRows(snapshot.Queue, func(row telemetry.Queued) telemetry.Issue { return row.Issue })
	snapshot.Counts.Queue = dedupedCount(snapshot.Counts.Queue, removed, len(snapshot.Queue))
	snapshot.Blocked, removed = dedupeIssueRows(snapshot.Blocked, func(row telemetry.Blocked) telemetry.Issue { return row.Issue })
	snapshot.Counts.Blocked = dedupedCount(snapshot.Counts.Blocked, removed, len(snapshot.Blocked))
	snapshot.Completed, removed = dedupeCompleted(snapshot.Completed)
	snapshot.Counts.Completed = dedupedCount(snapshot.Counts.Completed, removed, len(snapshot.Completed))
	return snapshot
}

func dedupeIssueRows[T any](rows []T, issue func(T) telemetry.Issue) ([]T, int) {
	seen := make(map[string]int, len(rows))
	deduped := make([]T, 0, len(rows))
	for _, row := range rows {
		key := issueKey(issue(row))
		if key == "" {
			deduped = append(deduped, row)
			continue
		}
		_, ok := seen[key]
		if !ok {
			seen[key] = len(deduped)
			deduped = append(deduped, row)
			continue
		}
	}
	return deduped, len(rows) - len(deduped)
}

func dedupeCompleted(rows []telemetry.Completed) ([]telemetry.Completed, int) {
	latest := make(map[string]int, len(rows))
	for i, row := range rows {
		key := issueKey(row.Issue)
		if key == "" {
			continue
		}
		current, ok := latest[key]
		if !ok || row.CompletedAt.After(rows[current].CompletedAt) {
			latest[key] = i
		}
	}

	deduped := make([]telemetry.Completed, 0, len(latest))
	for i, row := range rows {
		key := issueKey(row.Issue)
		if key == "" || latest[key] == i {
			deduped = append(deduped, row)
		}
	}
	return deduped, len(rows) - len(deduped)
}

func dedupedCount(count, removed, length int) int {
	count -= removed
	if count < length {
		return length
	}
	return count
}

func stampSnapshotProjectID(snapshot telemetry.Snapshot) telemetry.Snapshot {
	projectID := strings.TrimSpace(snapshot.Project.ID)
	if projectID == "" {
		return snapshot
	}
	if !snapshot.Release.IsZero() && strings.TrimSpace(snapshot.Release.ProjectID) == "" {
		snapshot.Release.ProjectID = projectID
	}
	for i := range snapshot.Refresh.Sources {
		if strings.TrimSpace(snapshot.Refresh.Sources[i].ProjectID) == "" {
			snapshot.Refresh.Sources[i].ProjectID = projectID
		}
	}
	if len(snapshot.Refresh.Sources) == 0 && snapshot.Refresh.Degraded() {
		snapshot.Refresh.Sources = []telemetry.RefreshSource{{
			ProjectID:     projectID,
			Name:          telemetry.RefreshSourceProject,
			LastSuccessAt: cloneTime(snapshot.Refresh.LastRefreshAt),
			Degraded:      true,
			LastError:     snapshot.Refresh.LastError,
			LastErrorAt:   cloneTime(snapshot.Refresh.LastErrorAt),
		}}
	}

	for i := range snapshot.Pipeline {
		snapshot.Pipeline[i] = stampIssueProjectID(snapshot.Pipeline[i], projectID)
	}
	for i := range snapshot.BoardIssues {
		snapshot.BoardIssues[i] = stampIssueProjectID(snapshot.BoardIssues[i], projectID)
	}
	for i := range snapshot.TrackerDrift.UntrackedOpen {
		snapshot.TrackerDrift.UntrackedOpen[i] = stampIssueProjectID(snapshot.TrackerDrift.UntrackedOpen[i], projectID)
	}
	for i := range snapshot.TrackerDrift.OpenTerminal {
		snapshot.TrackerDrift.OpenTerminal[i] = stampIssueProjectID(snapshot.TrackerDrift.OpenTerminal[i], projectID)
	}
	for i := range snapshot.TrackerDrift.ClosedActive {
		snapshot.TrackerDrift.ClosedActive[i] = stampIssueProjectID(snapshot.TrackerDrift.ClosedActive[i], projectID)
	}
	for i := range snapshot.Running {
		snapshot.Running[i].Issue = stampIssueProjectID(snapshot.Running[i].Issue, projectID)
	}
	for i := range snapshot.Queue {
		snapshot.Queue[i].Issue = stampIssueProjectID(snapshot.Queue[i].Issue, projectID)
	}
	for i := range snapshot.Blocked {
		snapshot.Blocked[i].Issue = stampIssueProjectID(snapshot.Blocked[i].Issue, projectID)
	}
	for i := range snapshot.Completed {
		snapshot.Completed[i].Issue = stampIssueProjectID(snapshot.Completed[i].Issue, projectID)
	}
	for i := range snapshot.WorkAttempts {
		if strings.TrimSpace(snapshot.WorkAttempts[i].ProjectID) == "" {
			snapshot.WorkAttempts[i].ProjectID = projectID
		}
	}
	for i := range snapshot.SchedulerDecisions {
		if strings.TrimSpace(snapshot.SchedulerDecisions[i].ProjectID) == "" {
			snapshot.SchedulerDecisions[i].ProjectID = projectID
		}
	}
	if strings.TrimSpace(snapshot.Dispatch.ProjectID) == "" {
		snapshot.Dispatch.ProjectID = projectID
	}
	for i := range snapshot.DispatchStalls {
		if strings.TrimSpace(snapshot.DispatchStalls[i].ProjectID) == "" {
			snapshot.DispatchStalls[i].ProjectID = projectID
		}
	}
	for i := range snapshot.BackendOutages {
		if strings.TrimSpace(snapshot.BackendOutages[i].ProjectID) == "" {
			snapshot.BackendOutages[i].ProjectID = projectID
		}
	}
	for i := range snapshot.CIUnavailable {
		if strings.TrimSpace(snapshot.CIUnavailable[i].ProjectID) == "" {
			snapshot.CIUnavailable[i].ProjectID = projectID
		}
	}
	for i := range snapshot.TrackerUnavailable {
		if strings.TrimSpace(snapshot.TrackerUnavailable[i].ProjectID) == "" {
			snapshot.TrackerUnavailable[i].ProjectID = projectID
		}
	}
	for i := range snapshot.ForgeUnavailable {
		if strings.TrimSpace(snapshot.ForgeUnavailable[i].ProjectID) == "" {
			snapshot.ForgeUnavailable[i].ProjectID = projectID
		}
	}
	for i := range snapshot.DispatchRecoveries {
		if strings.TrimSpace(snapshot.DispatchRecoveries[i].ProjectID) == "" {
			snapshot.DispatchRecoveries[i].ProjectID = projectID
		}
	}
	for i := range snapshot.StalenessWarnings {
		if strings.TrimSpace(snapshot.StalenessWarnings[i].ProjectID) == "" {
			snapshot.StalenessWarnings[i].ProjectID = projectID
		}
	}
	for i := range snapshot.LaneSignalWarnings {
		if strings.TrimSpace(snapshot.LaneSignalWarnings[i].ProjectID) == "" {
			snapshot.LaneSignalWarnings[i].ProjectID = projectID
		}
	}
	for i := range snapshot.StrandedActiveIssues {
		if strings.TrimSpace(snapshot.StrandedActiveIssues[i].ProjectID) == "" {
			snapshot.StrandedActiveIssues[i].ProjectID = projectID
		}
	}
	for i := range snapshot.CleanupFaults {
		if strings.TrimSpace(snapshot.CleanupFaults[i].ProjectID) == "" {
			snapshot.CleanupFaults[i].ProjectID = projectID
		}
	}
	return snapshot
}

func stampIssueProjectID(issue telemetry.Issue, projectID string) telemetry.Issue {
	if strings.TrimSpace(issue.ProjectID) == "" {
		issue.ProjectID = projectID
	}
	return issue
}

func mergeShutdown(current, next telemetry.Shutdown) telemetry.Shutdown {
	if next == (telemetry.Shutdown{}) {
		if current == (telemetry.Shutdown{}) {
			return telemetry.Shutdown{Status: "running"}
		}
		return current
	}
	if current == (telemetry.Shutdown{}) {
		current = telemetry.Shutdown{Status: "running"}
	}
	if strings.TrimSpace(next.Status) == "" {
		next.Status = "running"
	}
	if !current.Draining && !next.Draining {
		if current.Status == "" || current.Status == "running" {
			current.Status = next.Status
		}
		return current
	}

	current.Status = "draining"
	current.Draining = current.Draining || next.Draining
	current.SessionsRemaining += next.SessionsRemaining
	current.RequestedAt = earliestTime(current.RequestedAt, next.RequestedAt)
	current.CompletedAt = latestTime(current.CompletedAt, next.CompletedAt)
	if strings.TrimSpace(next.Result) != "" {
		current.Result = next.Result
	}
	return current
}

func projectSnapshot(snapshot telemetry.Snapshot) telemetry.ProjectSnapshot {
	return telemetry.ProjectSnapshot{
		LocalIntake: snapshot.LocalIntake,
		Project:     snapshot.Project,
		Tracker:     snapshot.Tracker,
		Runtime:     snapshot.Runtime,
		Counts:      snapshot.Counts,
		Tokens:      snapshot.Tokens,
		Throughput:  snapshot.Throughput,
		Auth:        snapshot.Auth,
		Refresh:     snapshot.Refresh,
		Dispatch:    snapshot.Dispatch,
	}
}

func liveSnapshotSection(observedAt time.Time) telemetry.SnapshotSection {
	return telemetry.SnapshotSection{
		Source:     telemetry.SnapshotSourceLive,
		ObservedAt: observedAt,
		Complete:   true,
	}
}

func unknownSnapshotSection() telemetry.SnapshotSection {
	return telemetry.SnapshotSection{Source: telemetry.SnapshotSourceUnknown}
}

func summarizeSnapshotSections(snapshot *telemetry.Snapshot) {
	if snapshot == nil {
		return
	}
	snapshot.Tracker = summarizeProjectSections(snapshot.Projects, func(project telemetry.ProjectSnapshot) telemetry.SnapshotSection {
		return project.Tracker
	})
	snapshot.Runtime = summarizeProjectSections(snapshot.Projects, func(project telemetry.ProjectSnapshot) telemetry.SnapshotSection {
		return project.Runtime
	})
}

func summarizeProjectSections(
	projects []telemetry.ProjectSnapshot,
	section func(telemetry.ProjectSnapshot) telemetry.SnapshotSection,
) telemetry.SnapshotSection {
	if len(projects) == 0 {
		return unknownSnapshotSection()
	}
	result := telemetry.SnapshotSection{Complete: true}
	var source telemetry.SnapshotSource
	considered := 0
	for _, project := range projects {
		item := section(project)
		if item.IsZero() {
			continue
		}
		considered++
		if !item.Available() || !item.Complete {
			result.Complete = false
		}
		if item.Available() && (result.ObservedAt.IsZero() || item.ObservedAt.Before(result.ObservedAt)) {
			result.ObservedAt = item.ObservedAt
		}
		if source == "" {
			source = item.Source
		} else if source != item.Source {
			source = telemetry.SnapshotSourceMixed
		}
	}
	if considered == 0 {
		return telemetry.SnapshotSection{}
	}
	result.Source = source
	if !result.Available() {
		result.ObservedAt = time.Time{}
	}
	return result
}

func composeLastKnownTrackerState(current, live telemetry.Snapshot, now time.Time) telemetry.Snapshot {
	if current.LastKnownUntil.IsZero() || !now.Before(current.LastKnownUntil) {
		return live
	}
	cachedProjects := make(map[string]telemetry.ProjectSnapshot, len(current.Projects))
	for _, project := range current.Projects {
		projectID := strings.TrimSpace(project.Project.ID)
		if projectID != "" {
			cachedProjects[projectID] = project
		}
	}
	cachedFallbackProjectID := strings.TrimSpace(current.Project.ID)
	if cachedFallbackProjectID == "" && len(current.Projects) == 1 {
		cachedFallbackProjectID = strings.TrimSpace(current.Projects[0].Project.ID)
	}
	if cachedFallbackProjectID == "" && len(live.Projects) == 1 {
		cachedFallbackProjectID = strings.TrimSpace(live.Projects[0].Project.ID)
	}

	useCached := make(map[string]struct{})
	for index := range live.Projects {
		project := &live.Projects[index]
		projectID := strings.TrimSpace(project.Project.ID)
		if projectID == "" || project.Tracker.Available() || !snapshotRefreshHasSignal(project.Refresh) {
			continue
		}
		cachedProject, hasCachedProject := cachedProjects[projectID]
		if !hasCachedProject && !snapshotHasCachedTrackerData(current, projectID, cachedFallbackProjectID) {
			continue
		}
		observedAt := cachedProject.Tracker.ObservedAt
		if observedAt.IsZero() {
			observedAt = current.GeneratedAt
		}
		project.Tracker = telemetry.SnapshotSection{
			Source:     telemetry.SnapshotSourceCached,
			ObservedAt: observedAt,
			Complete:   true,
		}
		useCached[projectID] = struct{}{}
	}
	if len(useCached) == 0 {
		return live
	}

	live.BoardIssues = appendCachedTrackerIssues(live.BoardIssues, current.BoardIssues, useCached, cachedFallbackProjectID)
	live.Pipeline = appendCachedTrackerIssues(live.Pipeline, current.Pipeline, useCached, cachedFallbackProjectID)
	live.TrackerDrift.UntrackedOpen = appendCachedTrackerIssues(live.TrackerDrift.UntrackedOpen, current.TrackerDrift.UntrackedOpen, useCached, cachedFallbackProjectID)
	live.TrackerDrift.OpenTerminal = appendCachedTrackerIssues(live.TrackerDrift.OpenTerminal, current.TrackerDrift.OpenTerminal, useCached, cachedFallbackProjectID)
	live.LaneSignalWarnings = appendCachedLaneSignalWarnings(live.LaneSignalWarnings, current.LaneSignalWarnings, useCached, cachedFallbackProjectID)
	live.LastKnown = false
	live.LastKnownUntil = current.LastKnownUntil
	summarizeSnapshotSections(&live)
	return live
}

func snapshotRefreshHasSignal(refresh telemetry.Refresh) bool {
	return refresh.PollIntervalSeconds != 0 ||
		refresh.StaleAfterSeconds != 0 ||
		refresh.FailureThreshold != 0 ||
		refresh.Status != "" ||
		refresh.LastRefreshAt != nil ||
		refresh.NextRefreshAt != nil ||
		strings.TrimSpace(refresh.LastError) != "" ||
		refresh.LastErrorAt != nil ||
		len(refresh.Sources) > 0
}

func snapshotHasCachedTrackerData(snapshot telemetry.Snapshot, projectID, fallbackProjectID string) bool {
	for _, issue := range snapshot.BoardIssues {
		if snapshotIssueProjectID(issue, fallbackProjectID) == projectID {
			return true
		}
	}
	for _, issue := range snapshot.Pipeline {
		if snapshotIssueProjectID(issue, fallbackProjectID) == projectID {
			return true
		}
	}
	return false
}

func appendCachedTrackerIssues(
	live []telemetry.Issue,
	cached []telemetry.Issue,
	projectIDs map[string]struct{},
	fallbackProjectID string,
) []telemetry.Issue {
	for _, issue := range cached {
		if _, ok := projectIDs[snapshotIssueProjectID(issue, fallbackProjectID)]; ok {
			live = append(live, issue)
		}
	}
	return live
}

func appendCachedLaneSignalWarnings(
	live []telemetry.LaneSignalWarning,
	cached []telemetry.LaneSignalWarning,
	projectIDs map[string]struct{},
	fallbackProjectID string,
) []telemetry.LaneSignalWarning {
	for _, warning := range cached {
		projectID := strings.TrimSpace(warning.ProjectID)
		if projectID == "" {
			projectID = fallbackProjectID
		}
		if _, ok := projectIDs[projectID]; ok {
			live = append(live, warning)
		}
	}
	return live
}

func snapshotIssueProjectID(issue telemetry.Issue, fallbackProjectID string) string {
	if projectID := strings.TrimSpace(issue.ProjectID); projectID != "" {
		return projectID
	}
	return strings.TrimSpace(fallbackProjectID)
}

func mergeFleetDispatchStatus(current telemetry.DispatchStatus, next telemetry.DispatchStatus, now time.Time) telemetry.DispatchStatus {
	currentClass := observability.Normalize(current.Class, observability.Dispatch(current.Stalled, current.WaitReasonCode))
	nextClass := observability.Normalize(next.Class, observability.Dispatch(next.Stalled, next.WaitReasonCode))
	merged := telemetry.DispatchStatus{
		CandidateCount:         current.CandidateCount + next.CandidateCount,
		EligibleCandidateCount: current.EligibleCandidateCount + next.EligibleCandidateCount,
		SelectedCount:          current.SelectedCount + next.SelectedCount,
		SkippedCount:           current.SkippedCount + next.SkippedCount,
		Stalled:                current.Stalled || next.Stalled,
		Class:                  observability.Merge(currentClass, nextClass),
		RateWindowPacing:       mergeFleetRateWindowPacing(current.RateWindowPacing, next.RateWindowPacing),
	}
	merged.NeedsHumanAttention = merged.Class == observability.ClassFault
	merged.LastSelectedAt = latestTime(current.LastSelectedAt, next.LastSelectedAt)
	merged.ObservedAt = current.ObservedAt
	if next.ObservedAt.After(merged.ObservedAt) {
		merged.ObservedAt = next.ObservedAt
	}
	if merged.LastSelectedAt != nil && !now.IsZero() {
		seconds := max(int64(now.Sub(*merged.LastSelectedAt)/time.Second), 0)
		merged.SecondsSinceLastSelected = &seconds
	}
	if current.Stalled && next.Stalled && (strings.TrimSpace(current.WaitReason) != strings.TrimSpace(next.WaitReason) || strings.TrimSpace(current.WaitReasonCode) != strings.TrimSpace(next.WaitReasonCode)) {
		return merged
	}
	if next.Stalled {
		merged.WaitReason = next.WaitReason
		merged.WaitReasonCode = next.WaitReasonCode
	} else if current.Stalled {
		merged.WaitReason = current.WaitReason
		merged.WaitReasonCode = current.WaitReasonCode
	}
	return merged
}

func mergeFleetRateWindowPacing(current telemetry.RateWindowPacing, next telemetry.RateWindowPacing) telemetry.RateWindowPacing {
	if strings.TrimSpace(current.Mode) == "" {
		return next
	}
	if strings.TrimSpace(next.Mode) == "" {
		return current
	}
	merged := telemetry.RateWindowPacing{
		Mode:              current.Mode,
		FloorPercent:      current.FloorPercent,
		StaleAfterSeconds: current.StaleAfterSeconds,
		Applicable:        current.Applicable || next.Applicable,
		BucketStatus:      current.BucketStatus,
		PermitCeiling:     current.PermitCeiling + next.PermitCeiling,
		ScalingApplied:    current.ScalingApplied || next.ScalingApplied,
	}
	if current.Mode != next.Mode {
		merged.Mode = "mixed"
	}
	if current.FloorPercent != next.FloorPercent {
		merged.FloorPercent = 0
	}
	if current.StaleAfterSeconds != next.StaleAfterSeconds {
		merged.StaleAfterSeconds = 0
	}
	if current.BucketStatus != next.BucketStatus {
		merged.BucketStatus = "mixed"
	}
	merged.ObservedRemainingPercent = current.ObservedRemainingPercent
	merged.ObservedAt = current.ObservedAt
	if next.ObservedRemainingPercent != nil && (merged.ObservedRemainingPercent == nil || *next.ObservedRemainingPercent < *merged.ObservedRemainingPercent) {
		remaining := *next.ObservedRemainingPercent
		merged.ObservedRemainingPercent = &remaining
		merged.ObservedAt = next.ObservedAt
	}
	return merged
}

func mergeProject(current, next telemetry.Project) telemetry.Project {
	if current == (telemetry.Project{}) {
		return next
	}
	if next == (telemetry.Project{}) || current == next {
		return current
	}
	return telemetry.Project{DisplayName: "multiple projects"}
}

func mergeInstance(current, next telemetry.Instance) telemetry.Instance {
	if current == (telemetry.Instance{}) {
		return next
	}
	if next == (telemetry.Instance{}) || current == next {
		return current
	}
	return telemetry.Instance{
		Name:                    mergeInstanceValue(current.Name, next.Name, "multiple instances"),
		GitHubLogin:             mergeInstanceValue(current.GitHubLogin, next.GitHubLogin, "multiple logins"),
		AuthorizationScope:      mergeInstanceValue(current.AuthorizationScope, next.AuthorizationScope, "Multiple authorization scopes"),
		AuthorizationConfigured: current.AuthorizationConfigured || next.AuthorizationConfigured,
	}
}

func mergeInstanceValue(current, next string, mixed string) string {
	current = strings.TrimSpace(current)
	next = strings.TrimSpace(next)
	switch {
	case current == "":
		return next
	case next == "" || current == next:
		return current
	default:
		return mixed
	}
}

func mergeRefresh(current, next telemetry.Refresh) telemetry.Refresh {
	currentHadSignal := refreshHasSignal(current)
	nextHadSignal := refreshHasSignal(next)
	currentStatus := current.ReadinessStatus()
	nextStatus := next.ReadinessStatus()
	if current.PollIntervalSeconds == 0 ||
		(next.PollIntervalSeconds > 0 && next.PollIntervalSeconds < current.PollIntervalSeconds) {
		current.PollIntervalSeconds = next.PollIntervalSeconds
	}
	if current.StaleAfterSeconds == 0 ||
		(next.StaleAfterSeconds > 0 && next.StaleAfterSeconds < current.StaleAfterSeconds) {
		current.StaleAfterSeconds = next.StaleAfterSeconds
	}
	if current.FailureThreshold == 0 ||
		(next.FailureThreshold > 0 && next.FailureThreshold < current.FailureThreshold) {
		current.FailureThreshold = next.FailureThreshold
	}
	if next.DataSeq > current.DataSeq {
		current.DataSeq = next.DataSeq
	}
	current.ObservedSweepSeconds += next.LastDurationSeconds
	if next.BehindBySeconds > current.BehindBySeconds {
		current.BehindBySeconds = next.BehindBySeconds
	}
	current.StalenessWindowExceeded = current.StalenessWindowExceeded || next.StalenessWindowExceeded
	current.LastRefreshAt = latestTime(current.LastRefreshAt, next.LastRefreshAt)
	current.NextRefreshAt = earliestTime(current.NextRefreshAt, next.NextRefreshAt)
	if strings.TrimSpace(next.LastError) != "" {
		if strings.TrimSpace(current.LastError) == "" ||
			current.LastErrorAt == nil ||
			next.LastErrorAt == nil ||
			current.LastErrorAt.Before(*next.LastErrorAt) {
			current.LastError = next.LastError
		}
	}
	current.LastErrorAt = latestTime(current.LastErrorAt, next.LastErrorAt)
	current.Sources = mergeRefreshSources(current.Sources, next.Sources)
	current.Manual = mergeRefreshAttempt(current.Manual, next.Manual)
	switch {
	case !currentHadSignal && nextHadSignal:
		current.Status = nextStatus
	case currentHadSignal && !nextHadSignal:
		current.Status = currentStatus
	case currentStatus == telemetry.RefreshStatusPartial || nextStatus == telemetry.RefreshStatusPartial:
		current.Status = telemetry.RefreshStatusPartial
	case currentStatus == telemetry.RefreshStatusDegraded && nextStatus == telemetry.RefreshStatusDegraded:
		current.Status = telemetry.RefreshStatusDegraded
	case currentStatus == telemetry.RefreshStatusDegraded || nextStatus == telemetry.RefreshStatusDegraded:
		current.Status = telemetry.RefreshStatusPartial
	case currentStatus == telemetry.RefreshStatusInitializing || nextStatus == telemetry.RefreshStatusInitializing:
		current.Status = telemetry.RefreshStatusInitializing
	case currentStatus == telemetry.RefreshStatusBehind || nextStatus == telemetry.RefreshStatusBehind:
		current.Status = telemetry.RefreshStatusBehind
	case currentHadSignal || nextHadSignal:
		current.Status = telemetry.RefreshStatusReady
	default:
		current.Status = ""
	}
	return current
}

func refreshHasSignal(refresh telemetry.Refresh) bool {
	return refresh.PollIntervalSeconds != 0 ||
		refresh.StaleAfterSeconds != 0 ||
		refresh.FailureThreshold != 0 ||
		refresh.Status != "" ||
		refresh.LastRefreshAt != nil ||
		refresh.NextRefreshAt != nil ||
		strings.TrimSpace(refresh.LastError) != "" ||
		refresh.LastErrorAt != nil ||
		len(refresh.Sources) > 0 ||
		refresh.Manual != nil
}

func mergeRefreshSources(current []telemetry.RefreshSource, next []telemetry.RefreshSource) []telemetry.RefreshSource {
	merged := make([]telemetry.RefreshSource, 0, len(current)+len(next))
	index := make(map[string]int, len(current)+len(next))
	appendSource := func(source telemetry.RefreshSource) {
		key := strings.TrimSpace(source.ProjectID) + "\x00" + string(source.Name)
		if existing, ok := index[key]; ok {
			if refreshSourceObservedAt(source).After(refreshSourceObservedAt(merged[existing])) {
				merged[existing] = cloneRefreshSource(source)
			}
			return
		}
		index[key] = len(merged)
		merged = append(merged, cloneRefreshSource(source))
	}
	for _, source := range current {
		appendSource(source)
	}
	for _, source := range next {
		appendSource(source)
	}
	return merged
}

func refreshSourceObservedAt(source telemetry.RefreshSource) time.Time {
	if source.LastErrorAt != nil && (source.LastSuccessAt == nil || source.LastErrorAt.After(*source.LastSuccessAt)) {
		return source.LastErrorAt.UTC()
	}
	if source.LastSuccessAt != nil {
		return source.LastSuccessAt.UTC()
	}
	return time.Time{}
}

func cloneRefreshSource(source telemetry.RefreshSource) telemetry.RefreshSource {
	source.LastSuccessAt = cloneTime(source.LastSuccessAt)
	source.LastErrorAt = cloneTime(source.LastErrorAt)
	return source
}

func mergeRefreshAttempt(current *telemetry.RefreshAttempt, next *telemetry.RefreshAttempt) *telemetry.RefreshAttempt {
	if current == nil {
		return cloneRefreshAttemptPtr(next)
	}
	if next == nil {
		return cloneRefreshAttemptPtr(current)
	}
	if refreshAttemptRequestedAt(next).After(refreshAttemptRequestedAt(current)) {
		return cloneRefreshAttemptPtr(next)
	}
	return cloneRefreshAttemptPtr(current)
}

func refreshAttemptRequestedAt(attempt *telemetry.RefreshAttempt) time.Time {
	if attempt == nil || attempt.RequestedAt == nil {
		return time.Time{}
	}
	return attempt.RequestedAt.UTC()
}

func cloneRefreshAttemptPtr(attempt *telemetry.RefreshAttempt) *telemetry.RefreshAttempt {
	if attempt == nil {
		return nil
	}
	cloned := *attempt
	cloned.RequestedAt = cloneTime(attempt.RequestedAt)
	cloned.StartedAt = cloneTime(attempt.StartedAt)
	cloned.CompletedAt = cloneTime(attempt.CompletedAt)
	cloned.LastErrorAt = cloneTime(attempt.LastErrorAt)
	cloned.Operations = append([]string(nil), attempt.Operations...)
	return &cloned
}

func latestTime(current *time.Time, next *time.Time) *time.Time {
	switch {
	case current == nil:
		return cloneTime(next)
	case next == nil || current.After(*next):
		return cloneTime(current)
	default:
		return cloneTime(next)
	}
}

func earliestTime(current *time.Time, next *time.Time) *time.Time {
	switch {
	case current == nil:
		return cloneTime(next)
	case next == nil || current.Before(*next):
		return cloneTime(current)
	default:
		return cloneTime(next)
	}
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func durationFromMillis(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}
