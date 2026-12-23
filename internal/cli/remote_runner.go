package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/codexprofile"
	"github.com/digitaldrywood/detent/internal/cli/providerprobe"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hub"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/dispatch"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspacerunner"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

func startRemoteRunner(ctx context.Context, cfg BootConfig, newScheduling func(context.Context, globalconfig.Config, string, ...hubSchedulingOptions) (orchestrator.SchedulingSource, error)) (result error) {
	startedAt := time.Now().UTC()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	usage := &runner.ProviderUsage{}
	defer cancel()
	if !cfg.serviceLogRetentionStarted {
		stopLogRetention := startBootServiceLogRetention(ctx, cfg)
		defer stopLogRetention()
	}
	logger := slog.Default()
	var gate *scheduler.PoolRegistry
	var err error
	logLevel := runtimeLogLevelForReload(cfg)
	selected := remoterunner.NewConfigOwner(cfg.Global, func(next globalconfig.Config) error { return applyGlobalRuntimeConfig(gate, logLevel, next) })
	var manager *project.Manager
	var scheduling orchestrator.SchedulingSource
	var releasedScratch releasedScratchReclaimers
	defer func() {
		if err := releasedScratch.close(); err != nil {
			logger.Warn("close released scratch scans", "error", err)
		}
	}()
	lifecycle := cfg.lifecycle
	if lifecycle == nil && cfg.Global.Client.IdentityFile != "" {
		lifecycle, err = remoterunner.StartLifecycle(ctx, cfg.Global.Client, cfg.Build, cfg.Version)
		if err != nil {
			return err
		}
	}
	ready := false
	defer func() {
		if lifecycle == nil {
			return
		}
		if !ready {
			lifecycle.ReportStartupFailure(ctx)
			return
		}
		reportCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		reason := cfg.Shutdown.shutdownReason()
		if err := lifecycle.Shutdown(reportCtx, reason); err != nil {
			logger.Warn("report runner shutdown", "error", err)
		}
	}()
	gate, err = buildGlobalDispatchPools(cfg.Global)
	if err != nil {
		return err
	}
	workspaceSupport := cfg.remoteWorkspaceSupport
	if workspaceSupport == nil {
		workspaceSupport = workspacerunner.DefaultSupport
	}
	support := workspaceSupport()
	var serving atomic.Int64
	var advertised atomic.Pointer[workspacesession.Capabilities]
	var workspaceCapabilities func() workspacesession.Capabilities
	if cfg.Global.Client.IdentityFile != "" {
		workspaceCapabilities = func() workspacesession.Capabilities {
			if serving.Load() == 0 {
				return workspacesession.Capabilities{}
			}
			if capabilities := advertised.Load(); capabilities != nil {
				return *capabilities
			}
			return workspacesession.Capabilities{}
		}
	}
	var providerConfigs atomic.Pointer[providerprobe.ConfigurationSnapshot]
	loadPollerProviderWorkflow := func(loadCtx context.Context, selected globalconfig.Project) (workflowconfig.Workflow, error) {
		return project.LoadWorkflowForScheduling(loadCtx, selected, scheduling)
	}
	scheduling, err = newScheduling(ctx, cfg.Global, cfg.Version, hubSchedulingOptions{
		hubProcessReceipts:    true,
		lifecycle:             lifecycle,
		workspaceSupport:      func() workspacerunner.Support { return support },
		workspaceCapabilities: workspaceCapabilities,
		applyProjectConfiguration: func(ctx context.Context, id string, desired runnerauth.ProjectConfiguration) runnerauth.ProjectConfiguration {
			return selected.ApplyHubConfiguration(ctx, id, desired)
		},
		providerUsage:   usage,
		logger:          logger,
		applyProjects:   selected.ApplyProjects,
		runtimeConfig:   selected.Current,
		providerConfigs: providerConfigs.Load,
		releasedStopped: func(ctx context.Context, item tracker.NativeWorkItemID, attempt tracker.NativeAttempt) (bool, error) {
			return remoteReleasedStopped(ctx, item, attempt)
		},
		retireReleasedScratch: func(ctx context.Context, owner workspace.AttemptWorkspace, root string) (bool, error) {
			if runtime.GOOS == "darwin" {
				transport, ok := scheduling.(interface{ Transport() *api.Client })
				if !ok {
					return false, errors.New("released cache project transport is unavailable")
				}
				native, err := transport.Transport().Native(tracker.OrganizationID(owner.Organization), tracker.ProjectID(owner.Project))
				if err != nil {
					return false, err
				}
				namespace, err := toolcache.ProjectBuildCacheNamespace()
				if err != nil {
					return false, err
				}
				ctx = toolcache.WithReleasedProjectCache(ctx, projectBuildCachePath(namespace, cfg.Global.Client.URL, native.Scope()))
			}
			if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
				return releasedScratch.reclaim(ctx, owner, root)
			}
			return owner.RetireReleasedScratch(ctx, root)
		},
	})
	if err != nil {
		return fmt.Errorf("configure Hub runner: %w", err)
	}
	if admission, ok := scheduling.(interface{ SetClaimAdmission(func() (func(), bool)) }); ok {
		admission.SetClaimAdmission(gate.ReserveDispatch)
	}
	var receipts detentupdate.ReceiptStore
	var cacheStartup *cacheStartupVerifier
	managedCache := managedBuildCacheRequested(cfg)
	if cfg.Global.Client.IdentityFile != "" {
		transport, ok := scheduling.(interface{ Transport() *api.Client })
		if !ok {
			return errors.New("hub runner receipt transport is unavailable")
		}
		receipts = remoterunner.NewUpdateReceipts(ctx, transport.Transport(), runnerRunningBuild(ctx, cfg.Build, cfg.Version))
		if managedCache {
			cacheStartup = newCacheStartupVerifier(transport.Transport(), schedulingActiveLeases(scheduling), logger)
			cacheStartup.tryVerify(ctx, true)
		}
	}
	update, err := newRuntimeUpdateScheduler(ctx, cfg, logger,
		func(ctx context.Context) (func(), bool) {
			if manager == nil {
				return nil, false
			}
			return runtimeUpdateIdleReservation(ctx, manager.Registry(), gate)
		}, func(ctx context.Context) (func(), error) {
			if manager == nil {
				return nil, errors.New("runner project manager is unavailable")
			}
			return runtimeUpdateDrainReservation(ctx, manager.Registry(), gate)
		}, receipts)
	if err != nil {
		return fmt.Errorf("configure runner worker artifacts: %w", err)
	}
	if lifecycle != nil {
		update.SetLifecycleReporter(lifecycle.ReportTransition)
	}
	var inactiveCaches inactiveBuildCaches
	inactiveCaches.workerArtifacts = update.WorkerArtifacts()
	if runtime.GOOS != "windows" {
		inactiveCaches.retiredRoot = workspace.ExistingExecutionScratchRoot
	}
	defer func() {
		if err := inactiveCaches.close(); err != nil {
			logger.Warn("close inactive Go cache scan", "error", err)
		}
	}()
	if err := update.PrepareWorkers(ctx); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("prepare runner worker artifacts: %w", err)
		}
		logger.Warn("prepare runner worker artifacts failed; continuing startup", "error", err)
	}
	updateCoordinator := newEnrolledUpdateCoordinator(update, gate)
	if owner, ok := scheduling.(interface {
		SetUpdateOwner(func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation, bool)
	}); ok {
		owner.SetUpdateOwner(updateCoordinator.Handle, lifecycle != nil)
	}
	projectEvents := hub.New[project.Event](hub.WithBuffer(16))
	provider := project.Dependencies{
		Scheduling: scheduling, Logger: logger, GlobalDispatchGate: gate, Events: projectEvents,
		GitHubToken:      runtimeGlobalGitHubToken(cfg.Runtime.GitHubToken),
		ConnectorFactory: cfg.ConnectorFactory, Runner: cfg.Runner,
		OrchestratorFactory: cfg.remoteOrchestratorFactory,
	}
	factory := withRunnerFactoryWithProjectTokens(ctx, provider, nil, nil, serviceapi.Connection{}, nil,
		runnerIsolationPolicy(cfg.Global.Client.IdentityFile),
		func(ctx context.Context, projectConfig globalconfig.Project, workflow workflowconfig.Config) (string, error) {
			return resolveRunnerProjectGitHubToken(ctx, selected.Current(), projectConfig, workflow, runtimeDeps{})
		}, func(ctx context.Context, native *api.NativeClient) (*runnerBuildCache, error) {
			if !managedCache {
				return nil, errNativeBuildCache
			}
			activate := func(ctx context.Context) (*toolcache.Managed, string, error) {
				if cacheStartup != nil && !cacheStartup.tryVerify(ctx, false) {
					return nil, "", errNativeBuildCache
				}
				cache, err := resolveRunnerBuildCache(ctx, cfg, native, runnerCacheTemporaryRoots(), toolcache.Resolve)
				if err != nil {
					return nil, "", err
				}
				return cache.current(), cache.root, nil
			}
			return newRemoteProjectBuildCache(ctx, cacheStartup, &inactiveCaches, activate)
		}, update.WorkerArtifacts(), usage)
	manager, err = project.NewManager(project.ManagerConfigFromGlobal(cfg.Global), project.ManagerDependencies{
		ProjectFactory: factory, Events: projectEvents, Logger: logger,
	})
	if err != nil {
		return fmt.Errorf("create runner project manager: %w", err)
	}
	defer func() {
		cancel()
		manager.Wait()
		for _, runtimeProject := range manager.Registry().List() {
			if err := runtimeProject.Close(); err != nil {
				logger.Warn("close runner project failed", "project_id", runtimeProject.ID(), "error", err)
			}
		}
	}()
	syncDispatch := func(projects []globalconfig.Project) { syncGlobalDispatchProjects(gate, projects, manager.Registry()) }
	selected.Attach(manager, syncDispatch)
	syncDispatch(cfg.Global.Projects)
	reloadDone := startGlobalConfigWatcher(ctx, cfg.Global, manager, logger, nil, nil, nil, func(r *globalConfigReloader) {
		r.applyConfiguration = selected.ApplyFile
	})
	defer func() {
		cancel()
		waitGlobalConfigWatcher(reloadDone)
	}()
	if err := startRunnerProjects(ctx, manager, scheduling); err != nil {
		return err
	}
	if lifecycle != nil {
		if err := lifecycle.Report(ctx, runnerauth.LifecycleReady, "", ""); err != nil {
			return err
		}
	}
	ready = true
	credentialWatchDone := codexprofile.StartBackendCredentialWatchers(ctx, manager.Registry(), projectEvents, logger)
	defer func() {
		cancel()
		<-credentialWatchDone
	}()
	workspaceDone := make(chan struct{})
	defer func() {
		cancel()
		<-workspaceDone
	}()
	var onDrain func(context.Context)
	if lifecycle != nil {
		onDrain = func(ctx context.Context) {
			reportCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer done()
			if err := lifecycle.Drain(reportCtx); err != nil {
				logger.Warn("report runner draining", "error", err)
			}
		}
	}
	return runWithShutdown(ctx, runningShutdownConfig{
		Controller: cfg.Shutdown, Registry: manager.Registry(), Logger: logger, OnDrain: onDrain,
	}, func(parent context.Context) error {
		runCtx, stop := context.WithCancel(parent)
		var workers sync.WaitGroup
		var workspaceWorkers sync.WaitGroup
		defer func() {
			stop()
			workspaceWorkers.Wait()
			close(workspaceDone)
			workers.Wait()
		}()
		if owner, ok := scheduling.(interface {
			SetUpdateOwner(func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation)
		}); ok {
			owner.SetUpdateOwner(updateCoordinator.Handle)
		}
		workers.Go(func() { update.Run(runCtx) })
		workers.Go(func() { updateCoordinator.Run(runCtx) })
		current := selected.Current()
		if lanes := newWorkspaceLanes(runCtx, current, scheduling, logger, support); len(lanes) > 0 {
			capabilities := workspaceLaneCapabilities(runCtx, current, support)
			advertised.Store(&capabilities)
			for _, lane := range lanes {
				workspaceWorkers.Go(func() {
					serving.Add(1)
					defer serving.Add(-1)
					runWorkspaceLane(runCtx, lane, logger)
				})
			}
		}
		if observer, ok := scheduling.(interface {
			RunHostMetrics(context.Context, string, time.Time)
		}); ok {
			root := ""
			for _, runtimeProject := range manager.Registry().List() {
				root = runtimeProject.Workflow().Config.Workspace.Root
				if root != "" {
					break
				}
			}
			workers.Go(func() { observer.RunHostMetrics(runCtx, root, startedAt) })
		}
		if heartbeat, ok := scheduling.(remoterunner.Heartbeater); ok {
			workers.Go(func() { remoterunner.RunHeartbeats(runCtx, heartbeat, cfg.remoteHeartbeatTicker, logger) })
		}
		if providerprobe.PublishesReports(cfg.Global) {
			buildBackend := cfg.providerPollBackend
			if buildBackend == nil {
				buildBackend = buildAgentBackendContext
			}
			workers.Go(func() {
				providerprobe.RunPoller(runCtx, providerprobe.Poller{
					Configuration: selected.Current,
					Usage:         usage,
					LoadWorkflow:  loadPollerProviderWorkflow,
					PublishConfigs: func(snapshot *providerprobe.ConfigurationSnapshot) {
						if providerConfigs.Swap(snapshot) == nil {
							for _, runtimeProject := range manager.Registry().List() {
								if orch := runtimeProject.Orchestrator(); orch != nil {
									if _, err := orch.RequestRefresh(runCtx); err != nil && !errors.Is(err, orchestrator.ErrStopped) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
										logger.Warn("request project refresh after provider configuration snapshot", "project_id", string(runtimeProject.ID()), "error", err)
									}
								}
							}
						}
					},
					BuildBackend: buildBackend,
					Logger:       logger,
				})
			})
		}
		<-runCtx.Done()
		return context.Cause(runCtx)
	})
}

func newRemoteProjectBuildCache(
	ctx context.Context,
	startup *cacheStartupVerifier,
	inactive *inactiveBuildCaches,
	activate func(context.Context) (*toolcache.Managed, string, error),
) (*runnerBuildCache, error) {
	if startup == nil || startup.verified.Load() {
		managed, root, err := activate(ctx)
		if err != nil {
			return nil, err
		}
		cache := newRunnerBuildCache(managed, root, inactive)
		cache.startup = startup
		cache.lintRoot = toolcache.ResolveLintCache
		return cache, nil
	}
	cache := newRunnerBuildCache(nil, "", inactive)
	cache.startup = startup
	cache.activate = activate
	cache.lintRoot = toolcache.ResolveLintCache
	return cache, nil
}

type releasedScratchReclaimers struct {
	mu      sync.Mutex
	entries map[workspace.AttemptWorkspace]*releasedScratchReclaim
}

type releasedScratchReclaim struct {
	mu   sync.Mutex
	scan toolcache.ReleasedScratchReclaimer
}

func (r *releasedScratchReclaimers) reclaim(ctx context.Context, owner workspace.AttemptWorkspace, root string) (bool, error) {
	r.mu.Lock()
	state := r.entries[owner]
	if state == nil {
		if r.entries == nil {
			r.entries = make(map[workspace.AttemptWorkspace]*releasedScratchReclaim)
		}
		state = &releasedScratchReclaim{}
		r.entries[owner] = state
	}
	acquired := state.mu.TryLock()
	r.mu.Unlock()
	if !acquired {
		return false, nil
	}
	defer state.mu.Unlock()
	done, err := owner.RetireReleasedScratchBatch(ctx, root, &state.scan)
	if done || errors.Is(err, syscall.ENOTEMPTY) {
		r.mu.Lock()
		if r.entries[owner] == state {
			delete(r.entries, owner)
		}
		r.mu.Unlock()
		err = errors.Join(err, state.scan.Close())
	}
	return done, err
}

func (r *releasedScratchReclaimers) close() (err error) {
	r.mu.Lock()
	entries := r.entries
	r.entries = nil
	r.mu.Unlock()
	for _, state := range entries {
		state.mu.Lock()
		err = errors.Join(err, state.scan.Close())
		state.mu.Unlock()
	}
	return err
}

func remoteReleasedStopped(_ context.Context, _ tracker.NativeWorkItemID, attempt tracker.NativeAttempt) (bool, error) {
	if attempt.Runtime == nil || attempt.Runtime.WorkerLaunch == nil {
		return false, nil
	}
	launch := attempt.Runtime.WorkerLaunch
	if launch.PID <= 0 || launch.GroupID <= 0 || launch.ProcessStart.IsZero() {
		return false, nil
	}
	observations, err := procgroup.Observe([]procgroup.Identity{{PID: launch.PID, GroupID: launch.GroupID, StartedAt: launch.ProcessStart}})
	if err != nil {
		return false, fmt.Errorf("observe released execution process: %w", err)
	}
	return len(observations) == 1 && observations[0].GroupObserved && !observations[0].Alive && !observations[0].Stale, nil
}

func schedulingActiveLeases(scheduling orchestrator.SchedulingSource) func() map[tracker.LeaseID]struct{} {
	source, ok := scheduling.(interface {
		ActiveExecutions() []dispatch.ExecutionClaim
	})
	if !ok {
		return nil
	}
	return func() map[tracker.LeaseID]struct{} {
		claims := source.ActiveExecutions()
		if len(claims) == 0 {
			return nil
		}
		leases := make(map[tracker.LeaseID]struct{}, len(claims))
		for _, claim := range claims {
			if claim.Lease.ID != "" {
				leases[claim.Lease.ID] = struct{}{}
			}
		}
		return leases
	}
}
