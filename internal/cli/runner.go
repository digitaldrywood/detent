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
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/antigravity"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	"github.com/digitaldrywood/detent/internal/cli/runnercache"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/opencode"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/piagent"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/toolcache"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type runnerHeartbeatSource interface {
	Heartbeat(context.Context) error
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
	resolveBuildCache func(context.Context, *api.NativeClient) (*runnercache.BuildCache, error),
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
			var buildCache *runnercache.BuildCache
			if resolveBuildCache != nil {
				cache, err := resolveBuildCache(ctx, native)
				if err != nil && !errors.Is(err, runnercache.ErrNative) {
					return nil, fmt.Errorf("configure project Go build cache: %w", err)
				}
				if cache != nil {
					buildCache = cache
					projectDeps.HostCacheReport = cache.Observe
					projectDeps.TrimHostCache = cache.Maintain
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
	buildCache *runnercache.BuildCache,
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
		deps.BuildCache = buildCache.Current()
		deps.BuildCacheSource = buildCache.Current
	}
	deps.ProviderUsage = providerUsage
	deps.GoTestReceipts = goTestReceipts
	deps.RemoteCheckClient = remoteCheckClient
	deps.ProjectCheckoutRetention = checkoutRetention
	run, err := runnerpkg.NewRunner(deps)
	if err != nil {
		return nil, fmt.Errorf("create runner: %w", err)
	}
	built := &sshRunner{Runner: run, commitIdentity: commitIdentity, hostHooks: hostHooks, buildCache: buildCache.Current(), managedCache: buildCache, workdir: projectWorkdir, projectID: projectID, memory: memory, goBuildSlots: goBudget.Slots, connection: serviceConnection, logger: logger, command: sshCommand}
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

func durationFromMillis(ms int) time.Duration {
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}
