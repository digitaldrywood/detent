package cli

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/providerprobe"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	githubconnector "github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspacerunner"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type hubSchedulingOptions struct {
	lifecycle                 *remoterunner.Lifecycle
	applyProjectConfiguration func(context.Context, string, runnerauth.ProjectConfiguration) runnerauth.ProjectConfiguration
	hubProcessReceipts        bool
	workspaceSupport          func() workspacerunner.Support
	workspaceCapabilities     func() workspacesession.Capabilities
	processStore              releasedExecutionProcessStore
	releasedStopped           func(context.Context, tracker.NativeWorkItemID, tracker.NativeAttempt) (bool, error)
	retireReleasedScratch     func(context.Context, workspace.AttemptWorkspace, string) (bool, error)
	providerUsage             *runner.ProviderUsage
	applyProjects             func(context.Context, globalconfig.Config) error
	setupStore                store.ProjectRunnerSetupStore
	logger                    *slog.Logger
	runtimeConfig             func() globalconfig.Config
	providerConfigs           func() *providerprobe.ConfigurationSnapshot
	intakeToken               githubconnector.TokenSource
	problems                  func() []runnerauth.Problem
	isolationReport           func(context.Context, globalconfig.Config) (isolation.Report, []runnerauth.Problem)
	now                       func() time.Time
}

func newHubScheduling(ctx context.Context, cfg globalconfig.Config, version string, options ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
	clientConfig := cfg.Client
	if !clientConfig.Configured() {
		return nil, errors.New("hub client is not configured")
	}
	clientConfig = clientConfig.Normalized()
	token := strings.TrimSpace(os.Getenv(clientConfig.TokenEnvironment))
	if token == "" && clientConfig.IdentityFile == "" {
		return nil, errors.New("hub worker token environment variable " + clientConfig.TokenEnvironment + " is empty")
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}
	machineID := firstNonBlankString(clientConfig.MachineID, cfg.Global.Identity.Name, cfg.InstanceName, hostname)
	runnerID := machineID
	if clientConfig.IdentityFile != "" {
		file, err := runnerauth.Load(clientConfig.IdentityFile)
		if err != nil {
			return nil, err
		}
		if clientConfig.TokenEnvironment != "" || string(file.Identity.OrganizationID) != clientConfig.OrganizationID || clientConfig.MachineID != "" && clientConfig.MachineID != string(file.Identity.MachineID) {
			return nil, errors.New("hub runner configuration does not match the enrolled identity")
		}
		for _, id := range clientConfig.NativeProjects {
			if !(runnerauth.Routing{Scope: file.Identity.Scope, ProjectIDs: file.Identity.ProjectIDs}).AllowsProject(tracker.ProjectID(id)) {
				return nil, errors.New("hub project is outside runner enrollment")
			}
		}
		machineID = string(file.Identity.MachineID)
		runnerID = file.Identity.RunnerID
	}
	displayName := firstNonBlankString(clientConfig.DisplayName, cfg.Global.Identity.Name, cfg.InstanceName, machineID)
	capacity := clientConfig.Capacity
	if capacity <= 0 {
		capacity = cfg.Global.MaxConcurrentAgents
	}
	version = firstNonBlankString(version, "dev")
	client, err := hubclient.New(hubclient.Config{
		ArtifactServiceID: clientConfig.ArtifactServiceID,
		ArtifactBytes:     clientConfig.ArtifactBytes,
		URL:               clientConfig.URL,
		IdentityFile:      clientConfig.IdentityFile,
		TokenSource:       func() string { return os.Getenv(clientConfig.TokenEnvironment) },
		HTTPClient:        &http.Client{Timeout: clientConfig.RequestTimeout()},
		ConnectivityProbe: runnerConnectivityProbeConfig(os.Getenv),
	})
	if err != nil {
		return nil, err
	}
	nativeProjects := make(map[string]tracker.ProjectID, len(clientConfig.NativeProjects))
	for name, id := range clientConfig.NativeProjects {
		nativeProjects[name] = tracker.ProjectID(id)
	}
	checkouts := make(map[string]globalconfig.Project, len(nativeProjects))
	for _, selected := range project.ManagerConfigFromGlobal(cfg).Projects {
		checkouts[selected.ID] = selected
	}
	var usage *runner.ProviderUsage
	if len(options) > 0 {
		usage = options[0].providerUsage
	}
	var setupOptions hubSchedulingOptions
	if len(options) > 0 {
		setupOptions = options[0]
		if setupOptions.lifecycle != nil {
			client.SetRunnerRoutingObserver(setupOptions.lifecycle.ObserveRouting)
		}
	}
	supportSource := setupOptions.workspaceSupport
	if supportSource == nil {
		supportSource = workspacerunner.DefaultSupport
	}
	support := supportSource()
	setup := project.NewRunnerSetup(runnerID, setupOptions.setupStore, setupOptions.logger)
	projects := &runnerProjects{client: client, cfg: cfg, setup: setup, logger: setupOptions.logger, checks: make(map[string]runnerauth.LocalChecks), apply: setupOptions.applyProjects, runtime: setupOptions.runtimeConfig}
	if projects.logger == nil {
		projects.logger = slog.Default()
	}
	var antigravityHome atomic.Value
	antigravityHome.Store(globalAntigravityHome(cfg))
	updateAntigravityHome := func(backends []workflowconfig.AgentBackend) {
		antigravityHome.Store(selectAntigravityHome(backends))
	}
	var scheduler *hubclient.Scheduler
	var providerReports func(context.Context) ([]providercapacity.Report, error)
	account := firstNonBlankString(cfg.InstanceName, cfg.Global.Identity.Name, machineID)
	reportNow := setupOptions.now
	if reportNow == nil {
		reportNow = time.Now
	}
	if providerprobe.PublishesReports(cfg) {
		probes := providerprobe.ReportProbes{
			Models:     providerprobe.ModelsFunc(buildAgentBackendContext),
			Configs:    setupOptions.providerConfigs,
			OnBackends: updateAntigravityHome,
			Workflow: func(loadCtx context.Context, selected globalconfig.Project) (workflowconfig.Workflow, error) {
				return project.LoadWorkflowForScheduling(loadCtx, selected, scheduler)
			},
		}
		if usage != nil {
			probes.Models = providerprobe.CachedModels(usage)
		} else if clientConfig.ProviderCapacityFile != "" || clientConfig.IdentityFile != "" {
			probes.Account = providerprobe.AccountInfoFunc(buildAgentBackendContext)
		}
		providerReports = providerprobe.ReportsWithProbes(ctx, projects.providerConfiguration, account, reportNow, probes, usage)
	}
	prepareProject := projects.prepare
	setupResults := make(map[string]string, len(checkouts))
	for name := range checkouts {
		setupResults[name] = "passed"
		if err := prepareProject(ctx, name); err != nil {
			setupResults[name] = "failed"
		}
	}
	localChecks, err := collectRunnerSetupReports(ctx, cfg, client, projects.recordSetupProblem)
	if err != nil {
		return nil, err
	}
	for name, checks := range localChecks {
		checks.Setup = firstNonBlankString(setupResults[name], "failed")
		localChecks[name] = checks
		projects.checks[name] = checks
	}
	projects.evaluateRequirements(ctx, projects.providerConfiguration())
	tokenSource := githubconnector.StaticTokenSource("")
	if len(options) > 0 && options[0].intakeToken != nil {
		tokenSource = options[0].intakeToken
	}
	github, err := githubconnector.NewClient(githubconnector.ClientConfig{TokenSource: tokenSource, HTTPClient: &http.Client{Timeout: clientConfig.RequestTimeout()}})
	if err != nil {
		return nil, err
	}
	var capacityConfiguration func(context.Context, *runnerauth.CapacityRequest) *runnerauth.CapacityConfig
	if len(options) > 0 {
		capacityConfiguration = runnerCapacityOwner(cfg, options[0].runtimeConfig)
	}
	var reportProblems func() []runnerauth.Problem
	if len(options) > 0 {
		reportProblems = options[0].problems
	}
	releasedStopped := setupOptions.releasedStopped
	if releasedStopped == nil && setupOptions.processStore != nil {
		releasedStopped = func(ctx context.Context, item tracker.NativeWorkItemID, attempt tracker.NativeAttempt) (bool, error) {
			return releasedExecutionWorkersStopped(ctx, setupOptions.processStore, item, attempt)
		}
	}
	scheduler, err = hubclient.NewScheduler(client, hubclient.SchedulerConfig{
		HubProcessReceipts:         setupOptions.hubProcessReceipts,
		ReleasedStopped:            releasedStopped,
		RetireReleasedScratch:      setupOptions.retireReleasedScratch,
		PrepareProject:             prepareProject,
		ProjectRequirementsBlocked: projects.projectRequirementsBlocked,
		RefreshProjects:            projects.refresh,
		ProjectCheckoutRetention:   func() *workspace.ProjectCheckoutRetention { return projects.checkoutRetentionScope(scheduler) },
		RunnerSetupDeclared:        projects.runnerSetupDeclared,
		Skills: func(name string) []skills.ProviderSkill {
			projects.mu.Lock()
			projects.syncRuntimeLocked()
			selectedProjects := project.ManagerConfigFromGlobal(projects.cfg).Projects
			projects.mu.Unlock()
			var workdir string
			for _, selected := range selectedProjects {
				if selected.ID == name {
					workdir = selected.Workdir
					break
				}
			}
			home, err := os.UserHomeDir()
			var report []skills.ProviderSkill
			if err == nil {
				report, err = skills.DiscoverProviderSkills(workdir, home)
			}
			if err != nil {
				projects.logger.Warn("Runner skill discovery failed", "project", name, "error", err)
			}
			return report
		},
		CapacityConfiguration: capacityConfiguration,
		StorageConstraint: func(ctx context.Context) string {
			current := cfg
			if setupOptions.runtimeConfig != nil {
				current = setupOptions.runtimeConfig()
			}
			return runnerStorageConstraint(ctx, current)
		},
		AvailableCapacity: func(ctx context.Context, capacity int) int {
			current := cfg
			if setupOptions.runtimeConfig != nil {
				current = setupOptions.runtimeConfig()
			}
			if constraint := runnerStorageConstraint(ctx, current); constraint != "" {
				return 0
			}
			return capacity
		},
		LocalChecks:     localChecks,
		GitHubIntake:    github.FetchIssueSnapshot,
		GitHubDiscovery: github.DiscoverIssues,
		Problems: func() []runnerauth.Problem {
			problems := projects.reportedProblems()
			if reportProblems != nil {
				problems = append(problems, reportProblems()...)
			}
			return problems
		},
		IsolationReport: func(ctx context.Context) (isolation.Report, []runnerauth.Problem) {
			current := cfg
			if setupOptions.runtimeConfig != nil {
				current = setupOptions.runtimeConfig()
			}
			if setupOptions.isolationReport != nil {
				return setupOptions.isolationReport(ctx, current)
			}
			return probeRunnerIsolation(ctx, current)
		},
		ProviderReports: providerReports,
		OrganizationID:  tracker.OrganizationID(clientConfig.OrganizationID), NativeProjects: nativeProjects,
		CheckoutRepository: func(name string) string { return projects.repository(ctx, name) },
		Machine: hubclient.Machine{
			ID: tracker.MachineID(machineID), Hostname: hostname, DisplayName: displayName,
			Capabilities: hubMachineCapabilities(cfg), Capacity: capacity, Version: strings.TrimSpace(version),
			CurrentWorkspaceCapabilities: setupOptions.workspaceCapabilities,
			WorkspaceIsolation:           support.TerminalIsolation(),
			CurrentAntigravityHome: func() string {
				if v, ok := antigravityHome.Load().(string); ok {
					return v
				}
				return ""
			},
		},
		HeartbeatInterval: min(clientConfig.HeartbeatInterval(), providercapacity.MaxAge/2),
		LeaseTTL:          clientConfig.LeaseTTL(),
		Now:               setupOptions.now,
	})
	if err != nil {
		return nil, err
	}
	scheduler.SetProjectConfigurationOwner(func(ctx context.Context, id string, request *runnerauth.ProjectConfigurationRequest) runnerauth.ProjectConfiguration {
		view := project.MissingConfigurationOwner(id)
		view.Authority = "hub_configuration"
		desired := client.CurrentProjectConfiguration(tracker.ProjectID(id))
		if request != nil {
			if request.ProjectID != id || request.Desired == nil {
				return view
			}
			desired = request.Desired
		}
		if desired == nil || setupOptions.applyProjectConfiguration == nil {
			return view
		}
		projects.mu.Lock()
		projects.syncRuntimeLocked()
		local := ""
		for name, native := range projects.cfg.Client.NativeProjects {
			if native == id {
				if local != "" {
					projects.mu.Unlock()
					return view
				}
				local = name
			}
		}
		projects.mu.Unlock()
		if local == "" {
			return view
		}
		view = setupOptions.applyProjectConfiguration(ctx, local, *desired)
		projects.invalidateRetentionMembership()
		if !view.Applied && view.Constraint != "" {
			if previous := client.CurrentProjectConfiguration(tracker.ProjectID(id)); previous != nil && view.EffectivePolicy != nil && previous.EffectivePolicy != nil && view.EffectivePolicy.ID == previous.EffectivePolicy.ID && view.Registered == previous.Registered && view.RuntimeRegistered == previous.Registered && view.Paused == previous.Paused && view.Draining == previous.Draining && view.AllowLocalBinding == previous.AllowLocalBinding {
				view.ConfigRevision = previous.ConfigRevision
			}
		}
		view.ProjectID = id
		if request != nil {
			view.RequestID = request.RequestID
		}
		return view
	})
	return scheduler, nil
}

func runnerCheckoutRepository(ctx context.Context, selected globalconfig.Project) string {
	if selected.Workdir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(selected.Workdir, ".git")); err != nil {
		return ""
	}
	commandCtx, cancel := context.WithTimeout(ctx, doctorCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, "git", "config", "--get", "remote.origin.url")
	cmd.Dir = selected.Workdir
	remote, err := commandshell.CommandOutput(commandCtx, cmd, false)
	if err != nil {
		return ""
	}
	repository, _ := doctorGitHubRepositoryFromRemoteURL(string(remote))
	return repository
}

func newHubRunnerFleet(cfg globalconfig.Config) (*hubclient.FleetClient, error) {
	settings := cfg.Client.Normalized()
	client, err := hubclient.New(hubclient.Config{URL: settings.URL, IdentityFile: settings.IdentityFile,
		TokenSource: func() string { return os.Getenv(settings.TokenEnvironment) }, HTTPClient: &http.Client{Timeout: settings.RequestTimeout()}})
	if err != nil {
		return nil, err
	}
	projects := make(map[string]tracker.ProjectID, len(settings.NativeProjects))
	for name, id := range settings.NativeProjects {
		projects[name] = tracker.ProjectID(id)
	}
	return hubclient.NewFleetClient(client, tracker.OrganizationID(settings.OrganizationID), projects)
}

func hubMachineCapabilities(cfg globalconfig.Config) map[string]any {
	projects := make([]map[string]string, 0, len(cfg.Projects))
	for _, project := range cfg.Projects {
		projects = append(projects, map[string]string{"id": project.ID, "pool": project.Pool})
	}
	pools := make([]map[string]any, 0, len(cfg.Global.AgentPools)+1)
	pools = append(pools, map[string]any{"name": "default", "capacity": cfg.Global.MaxConcurrentAgents})
	for _, pool := range cfg.Global.AgentPools {
		pools = append(pools, map[string]any{"name": pool.Name, "capacity": pool.MaxConcurrentAgents, "burst_to": pool.BurstTo})
	}
	return map[string]any{
		"projects": projects,
		"pools":    pools,
		"os":       runtime.GOOS,
		"arch":     runtime.GOARCH,
	}
}

func firstNonBlankString(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func nativeProjectsFromConfig(projects map[string]string) map[string]tracker.ProjectID {
	ids := make(map[string]tracker.ProjectID, len(projects))
	for name, id := range projects {
		ids[name] = tracker.ProjectID(id)
	}
	return ids
}

func globalAntigravityHome(cfg globalconfig.Config) string {
	return selectAntigravityHome(workflowconfig.Default().WithAgentDefaults(cfg.Global.Agents, cfg.Global.Budget).AgentBackendConfigs())
}

func selectAntigravityHome(backends []workflowconfig.AgentBackend) string {
	resolved := ""
	for _, backend := range backends {
		if backend.Disabled || backend.Kind != workflowconfig.AgentBackendAntigravity {
			continue
		}
		home := strings.TrimSpace(backend.AntigravityOptions().Home)
		if home == "" {
			continue
		}
		if resolved != "" && resolved != home {
			return ""
		}
		resolved = home
	}
	return resolved
}
