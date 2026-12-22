package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/activehours"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/instancelock"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/web"
)

const (
	defaultWorkflowFile = "WORKFLOW.md"
	defaultProjectID    = "default"
	defaultWebHost      = "127.0.0.1"
	defaultWebPort      = 4000
	dashboardHost       = "localhost"
	projectURL          = "https://github.com/digitaldrywood/detent"
)

func resolveBootConfig(ctx context.Context, configPath string, host string, flags runtimeFlags, opts options) (BootConfig, error) {
	return resolveBootConfigWithRuntimeDeps(ctx, configPath, host, flags, opts, runtimeDepsFromOptions(opts))
}

func resolveBootConfigWithRuntimeDeps(ctx context.Context, configPath string, host string, flags runtimeFlags, opts options, deps runtimeDeps, deferProjectValidation ...bool) (BootConfig, error) {
	resolution, err := resolveConfigPathResolution(configPath, opts)
	if err != nil {
		return BootConfig{}, err
	}
	path := resolution.Path

	cfg, err := opts.read(path)
	if err == nil {
		if opts.resolveProjects != nil {
			cfg, err = opts.resolveProjects(ctx, cfg)
		} else {
			cfg, err = resolveRunnerProjects(ctx, cfg)
		}
		if err != nil {
			return BootConfig{}, err
		}
		workflowPath := firstGlobalWorkflowPath(cfg)
		runtime, err := resolveRuntimeSettings(ctx, runtimeInput{
			Config:                 &cfg,
			ConfigPath:             resolution,
			Workflow:               workflowPath,
			Flags:                  flags,
			DeferProjectValidation: len(deferProjectValidation) > 0 && deferProjectValidation[0],
		}, deps)
		if err != nil {
			return BootConfig{}, err
		}
		resolvedPort := runtime.Port.Value
		return BootConfig{
			Mode:           BootModeRunning,
			Global:         cfg,
			ConfigPathRule: resolution.Rule,
			Runtime:        runtime,
			Host:           bootHost(ctx, host, firstGlobalProject(cfg)),
			Port:           &resolvedPort,
			Version:        opts.version,
			Build:          opts.build,
		}, nil
	}
	if !missingGlobalConfig(err) {
		return BootConfig{}, err
	}

	workflowPath := filepath.Join(mustGetwd(), defaultWorkflowFile)
	if validWorkflowFile(workflowPath) {
		cfg, err := globalConfigFromWorkflow(path, workflowPath)
		if err != nil {
			return BootConfig{}, err
		}
		runtime, err := resolveRuntimeSettings(ctx, runtimeInput{
			Config:     &cfg,
			ConfigPath: resolution,
			Workflow:   workflowPath,
			Flags:      flags,
		}, deps)
		if err != nil {
			return BootConfig{}, err
		}
		resolvedPort := runtime.Port.Value
		return BootConfig{
			Mode:           BootModeRunning,
			Global:         cfg,
			ConfigPathRule: resolution.Rule,
			Runtime:        runtime,
			WorkflowPath:   workflowPath,
			Host:           bootHost(ctx, host, firstGlobalProject(cfg)),
			Port:           &resolvedPort,
			Version:        opts.version,
			Build:          opts.build,
		}, nil
	}

	cfg, err = globalconfig.DefaultAt(path)
	if err != nil {
		return BootConfig{}, err
	}
	runtime, err := resolveRuntimeSettings(ctx, runtimeInput{
		Config:     &cfg,
		ConfigPath: resolution,
		Workflow:   workflowPath,
		Flags:      flags,
	}, deps)
	if err != nil {
		return BootConfig{}, err
	}
	resolvedPort := runtime.Port.Value
	return BootConfig{
		Mode:           BootModeOnboarding,
		Global:         cfg,
		ConfigPathRule: resolution.Rule,
		Runtime:        runtime,
		WorkflowPath:   workflowPath,
		Host:           strings.TrimSpace(host),
		Port:           &resolvedPort,
		Version:        opts.version,
		Build:          opts.build,
	}, nil
}

func defaultBoot(ctx context.Context, cfg BootConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stopLogRetention := startBootServiceLogRetention(ctx, cfg)
	defer stopLogRetention()
	cfg.serviceLogRetentionStarted = true
	if cfg.Mode == BootModeRunning {
		return startRunning(ctx, cfg)
	}
	if supervisesControllers(cfg) {
		return superviseControllers(ctx, cfg)
	}
	if cfg.Restart != nil && cfg.Restart.control != nil {
		cfg.Restart.control.controller.Store(cfg.Shutdown)
		port := 0
		cfg.Host, cfg.Port, cfg.Headless, cfg.Output = defaultWebHost, &port, true, io.Discard
		controlCtx, cancel := context.WithCancel(ctx)
		ctx = controlCtx
		defer cancel()
		defer func() {
			if err := cfg.Restart.control.close(); err != nil {
				slog.Warn("close controller supervisor channel", "error", err)
			}
		}()
		if cfg.Restart.control.initErr != nil {
			return fmt.Errorf("initialize controller channel: %w", cfg.Restart.control.initErr)
		}
		defer func() {
			if cfg.Restart.artifactRoot != "" {
				if err := os.RemoveAll(cfg.Restart.artifactRoot); err != nil {
					slog.Warn("remove controller execution cache", "error", err)
				}
			}
		}()
		joined := make(chan struct{})
		defer func() { cancel(); <-joined }()
		go func() {
			defer close(joined)
			select {
			case <-cfg.Restart.control.peer.Context().Done():
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	if cfg.Isolated == nil {
		if err := validateHubStartup(ctx, cfg.Global, runtimeDeps{}); err != nil {
			return err
		}
	}

	switch cfg.Mode {
	case BootModeOnboarding:
		return startOnboarding(ctx, cfg)
	default:
		return startRunning(ctx, cfg)
	}
}

type startRunningDependencies struct {
	startupMaintenance func(context.Context, globalconfig.Config, store.Store) func()
}

func startRunning(ctx context.Context, cfg BootConfig) error {
	if err := validateRunnerHubStartup(cfg); err != nil {
		return err
	}
	if cfg.Global.Client.Configured() {
		return startRemoteRunner(ctx, cfg, newHubScheduling)
	}
	return startRunningWithDependencies(ctx, cfg, startRunningDependencies{})
}

func startRunningWithDependencies(ctx context.Context, cfg BootConfig, deps startRunningDependencies) error {
	if err := validateRunnerHubStartup(cfg); err != nil {
		return err
	}
	return startRemoteRunner(ctx, cfg, newHubScheduling)
}

func globalProjectCandidates(projects []globalconfig.Project) []scheduler.ProjectCandidate {
	return globalProjectCandidatesWithDefault(projects, nil)
}

func globalProjectCandidatesWithDefault(projects []globalconfig.Project, defaultActiveHours *activehours.Config) []scheduler.ProjectCandidate {
	candidates := make([]scheduler.ProjectCandidate, 0, len(projects))
	for _, projectConfig := range projects {
		activeHours := activehours.Config{}
		if projectConfig.ActiveHours != nil {
			activeHours = projectConfig.ActiveHours.Normalize()
		} else if defaultActiveHours != nil {
			activeHours = defaultActiveHours.Normalize()
		}
		overrideUntil := activehours.ParsePersistedOverride(projectConfig.ActiveHoursOverrideUntil)
		candidates = append(candidates, scheduler.ProjectCandidate{
			ID:                       projectConfig.ID,
			Rank:                     projectConfig.Priority,
			Pool:                     projectConfig.Pool,
			ActiveHours:              activeHours,
			ActiveHoursOverrideUntil: overrideUntil,
		})
	}
	return candidates
}

func syncGlobalDispatchProjects(
	gate *scheduler.PoolRegistry,
	projects []globalconfig.Project,
	registry *project.Registry,
) {
	candidates := globalProjectCandidates(projects)
	for index, candidate := range candidates {
		if runtimeProject, ok := registry.Get(project.ID(candidate.ID)); ok {
			candidates[index] = runtimeProject.DispatchCandidate()
		}
	}
	gate.SetProjects(candidates)
	for _, candidate := range candidates {
		if candidate.Paused {
			continue
		}
		runtimeProject, ok := registry.Get(project.ID(candidate.ID))
		if ok && runtimeProject.Running() {
			continue
		}
		gate.MarkIdle(candidate)
	}
}

func startOnboarding(ctx context.Context, cfg BootConfig) error {
	logger := slog.Default()
	listener, displayURL, err := listenForBoot(ctx, cfg)
	if err != nil {
		return err
	}
	listenerOwned := true
	defer func() {
		if listenerOwned {
			if err := listener.Close(); err != nil {
				logger.Warn("close web listener failed", "error", err)
			}
		}
	}()

	//nolint:contextcheck // Echo middleware receives request contexts at serve time.
	server, err := web.NewServer(web.Config{
		Build:        cfg.Build,
		GlobalConfig: cfg.Global,
	}, web.Dependencies{})
	if err != nil {
		return err
	}

	if err := printBootBanner(cfg, displayURL); err != nil {
		return err
	}
	listenerOwned = false
	if cfg.Shutdown != nil {
		return runWithShutdown(ctx, runningShutdownConfig{
			Controller:  cfg.Shutdown,
			Output:      cfg.Output,
			Logger:      logger,
			HardTimeout: defaultShutdownHardTimeout,
		}, func(ctx context.Context) error {
			return serve(ctx, server, listener)
		})
	}
	return serve(ctx, server, listener)
}

func serve(ctx context.Context, server *web.Server, listener net.Listener) error {
	logger := slog.Default()
	errs := make(chan error, 1)
	go func() {
		errs <- server.StartListener(listener)
	}()

	select {
	case <-ctx.Done():
		contextStarted := logShutdownBoundaryBegin(logger, "serve_context_done", "component", "serve")
		logShutdownBoundaryEnd(logger, "serve_context_done", contextStarted, nil, "component", "serve")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownStarted := logShutdownBoundaryBegin(logger, "web_server_shutdown", "component", "web_server", "timeout", 5*time.Second)
		if err := server.Shutdown(shutdownCtx); err != nil {
			logShutdownBoundaryEnd(logger, "web_server_shutdown", shutdownStarted, err, "component", "web_server", "timeout", 5*time.Second)
			return err
		}
		logShutdownBoundaryEnd(logger, "web_server_shutdown", shutdownStarted, nil, "component", "web_server", "timeout", 5*time.Second)
		waitStarted := logShutdownBoundaryBegin(logger, "web_server_listener_wait", "component", "web_server")
		err := <-errs
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logShutdownBoundaryEnd(logger, "web_server_listener_wait", waitStarted, err, "component", "web_server")
			return err
		}
		logShutdownBoundaryEnd(logger, "web_server_listener_wait", waitStarted, nil, "component", "web_server")
		return ctx.Err()
	case err := <-errs:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

type logRotation struct {
	MaxSizeBytes int64
	MaxBackups   int
}

func runtimeLogRotation(settings RuntimeSettings) logRotation {
	return logRotation{
		MaxSizeBytes: int64(settings.LogMaxSizeBytes.Value),
		MaxBackups:   settings.LogMaxBackups.Value,
	}
}

func rotatedLogPath(path string, index int) string {
	return fmt.Sprintf("%s.%d", path, index)
}

func missingGlobalConfig(err error) bool {
	var missing globalconfig.MissingFileError
	return errors.As(err, &missing) && errors.Is(missing.Err, os.ErrNotExist)
}

func validWorkflowFile(path string) bool {
	workflow, err := workflowconfig.LoadWorkflow(path)
	if err != nil {
		return false
	}
	return workflow.Config.Validate() == nil
}

func globalConfigFromWorkflow(globalPath string, workflowPath string) (globalconfig.Config, error) {
	cfg, err := globalconfig.DefaultAt(globalPath)
	if err != nil {
		return globalconfig.Config{}, err
	}
	workflow, err := workflowconfig.LoadWorkflow(workflowPath)
	if err != nil {
		return globalconfig.Config{}, err
	}

	cfg.Global.Identity = workflow.Config.Identity
	workdir := filepath.Dir(workflowPath)
	cfg.Projects = []globalconfig.Project{
		{
			ID:       defaultProjectID,
			Workflow: workflowPath,
			Workdir:  workdir,
		},
	}
	return cfg, nil
}

func buildGlobalDispatchPools(cfg globalconfig.Config) (*scheduler.PoolRegistry, error) {
	pools, err := globalPoolConfigs(cfg.Global)
	if err != nil {
		return nil, err
	}
	registry, err := scheduler.NewPoolRegistry(pools, globalProjectCandidatesWithDefault(cfg.Projects, cfg.Global.ActiveHours))
	if err != nil {
		return nil, fmt.Errorf("create agent pools: %w", err)
	}
	return registry, nil
}

func globalPoolConfigs(settings globalconfig.Settings) ([]scheduler.PoolConfig, error) {
	defaultConfig, err := globalSchedulerConfig(settings)
	if err != nil {
		return nil, err
	}
	pools := make([]scheduler.PoolConfig, 0, len(settings.AgentPools)+1)
	pools = append(pools, scheduler.PoolConfig{
		Name:      scheduler.DefaultPoolName,
		Scheduler: defaultConfig,
	})
	for _, pool := range settings.AgentPools {
		poolSettings := settings
		poolSettings.MaxConcurrentAgents = pool.MaxConcurrentAgents
		poolConfig, err := globalSchedulerConfig(poolSettings)
		if err != nil {
			return nil, err
		}
		pools = append(pools, scheduler.PoolConfig{
			Name:      pool.Name,
			BurstTo:   pool.BurstTo,
			Scheduler: poolConfig,
		})
	}
	return pools, nil
}

func globalSchedulerConfig(settings globalconfig.Settings) (scheduler.Config, error) {
	return scheduler.Config{Kind: "strict", Capacity: settings.MaxConcurrentAgents}, nil
}

func applyGlobalRuntimeConfig(
	gate *scheduler.PoolRegistry,
	logLevel *slog.LevelVar,
	cfg globalconfig.Config,
) error {
	pools, err := globalPoolConfigs(cfg.Global)
	if err != nil {
		return err
	}
	if err := gate.Reconfigure(pools, globalProjectCandidatesWithDefault(cfg.Projects, cfg.Global.ActiveHours)); err != nil {
		return fmt.Errorf("reconfigure agent pools: %w", err)
	}
	if logLevel != nil {
		logLevel.Set(parseSlogLevel(cfg.LogLevel))
	}
	return nil
}

func runtimeLogLevelForReload(cfg BootConfig) *slog.LevelVar {
	switch cfg.Runtime.LogLevel.Source {
	case runtimeSourceConfig, runtimeSourceDefault:
		return cfg.LogLevel
	default:
		return nil
	}
}

func acquireRuntimeInstanceLock(lockPath string) (*instancelock.Lock, error) {
	lock, err := instancelock.Acquire(lockPath)
	if errors.Is(err, instancelock.ErrHeld) {
		var heldErr *instancelock.HeldError
		if errors.As(err, &heldErr) && heldErr.Owner.PID > 0 && !heldErr.Owner.StartedAt.IsZero() {
			return nil, fmt.Errorf("another detent (pid %d, started %s) holds %s", heldErr.Owner.PID, heldErr.Owner.StartedAt.Format(time.RFC3339), lockPath)
		}
		return nil, fmt.Errorf("another detent holds %s, but its owner metadata is unreadable; stop the other instance or remove the stale lock", lockPath)
	}
	if err != nil {
		return nil, fmt.Errorf("protect runtime database with %q: %w", lockPath, err)
	}
	return lock, nil
}

func runtimeStoreIsMemory(path string) bool {
	if path == ":memory:" {
		return true
	}
	uri, ok := runtimeStoreURI(path)
	if !ok {
		return false
	}
	if uri.Query().Get("mode") == "memory" {
		return true
	}
	uriPath, ok := runtimeStoreURIPath(uri)
	return ok && uriPath == ":memory:"
}

func runtimeStoreLockPath(path string) string {
	uri, ok := runtimeStoreURI(path)
	if ok {
		if uriPath, pathOK := runtimeStoreURIPath(uri); pathOK {
			path = uriPath
		}
	}
	return path + ".lock"
}

func runtimeStoreURI(path string) (*url.URL, bool) {
	if !strings.HasPrefix(path, "file:") {
		return nil, false
	}
	uri, err := url.Parse(path)
	if err != nil || uri.Scheme != "file" {
		return nil, false
	}
	return uri, true
}

func runtimeStoreURIPath(uri *url.URL) (string, bool) {
	if uri == nil {
		return "", false
	}
	path := uri.Path
	if uri.Opaque != "" {
		decoded, err := url.PathUnescape(uri.Opaque)
		if err != nil {
			return "", false
		}
		path = decoded
	}
	if path == "" {
		return "", false
	}
	if uri.Host != "" && !strings.EqualFold(uri.Host, "localhost") {
		path = "//" + uri.Host + "/" + strings.TrimPrefix(path, "/")
	}
	if runtime.GOOS == "windows" && len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	return filepath.FromSlash(path), true
}

func runtimeStorePath(cfg BootConfig) string {
	if path := strings.TrimSpace(cfg.RuntimeDBPath); path != "" {
		return path
	}
	path := filepath.Join(filepath.Dir(cfg.Global.Path), "detent.db")
	if strings.TrimSpace(cfg.Global.Path) == "" {
		path = filepath.Join(mustGetwd(), ".detent", "detent.db")
	}
	return path
}

func runtimeUpdateStatePath(cfg BootConfig) string {
	databasePath := runtimeStorePath(cfg)
	if runtimeStoreIsMemory(databasePath) {
		root := filepath.Dir(strings.TrimSpace(cfg.Global.Path))
		if root == "." || root == "" {
			root = filepath.Join(mustGetwd(), ".detent")
		}
		return filepath.Join(root, "detent-update-state.json")
	}
	if uri, ok := runtimeStoreURI(databasePath); ok {
		if uriPath, pathOK := runtimeStoreURIPath(uri); pathOK {
			databasePath = uriPath
		}
	}
	extension := filepath.Ext(databasePath)
	base := strings.TrimSuffix(databasePath, extension)
	return base + "-update-state.json"
}

func runtimeLogPath(cfg BootConfig) string {
	if path := strings.TrimSpace(cfg.RuntimeLogPath); path != "" {
		return path
	}
	return filepath.Join(filepath.Dir(runtimeStorePath(cfg)), "detent.log")
}

func parseSlogLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func firstGlobalWorkflowPath(cfg globalconfig.Config) string {
	return firstGlobalProject(cfg).Workflow
}

func firstGlobalProject(cfg globalconfig.Config) globalconfig.Project {
	if len(cfg.Projects) == 0 {
		return globalconfig.Project{}
	}
	return cfg.Projects[0]
}

func bootHost(ctx context.Context, host string, cfg globalconfig.Project) string {
	resolvedHost := strings.TrimSpace(host)
	if resolvedHost != "" {
		return resolvedHost
	}

	if strings.TrimSpace(cfg.Workflow) == "" {
		return ""
	}
	workflow, err := project.LoadWorkflowContext(ctx, cfg)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(workflow.Config.Server.Host)
}

func bootPort(port int) *int {
	if port < 0 {
		return nil
	}
	value := port
	return &value
}

func serverAddr(cfg BootConfig) string {
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		host = defaultWebHost
	}
	host = unbracketIPv6Host(host)
	port := defaultWebPort
	if cfg.Port != nil {
		port = *cfg.Port
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func unbracketIPv6Host(host string) string {
	if len(host) < 2 || host[0] != '[' || host[len(host)-1] != ']' {
		return host
	}
	unbracketed := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if net.ParseIP(unbracketed) == nil {
		return host
	}
	return unbracketed
}

func listenForBoot(ctx context.Context, cfg BootConfig) (net.Listener, string, error) {
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", serverAddr(cfg))
	if err != nil {
		return nil, "", err
	}
	return listener, dashboardURL(listener.Addr()), nil
}

func dashboardURL(addr net.Addr) string {
	port := dashboardPort(addr)
	return "http://" + net.JoinHostPort(dashboardHost, strconv.Itoa(port))
}

func dashboardServiceAddress(addr net.Addr) (string, error) {
	if addr == nil {
		return "", errors.New("listener address is nil")
	}
	host, portText, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "", fmt.Errorf("parse listener address %q: %w", addr.String(), err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return "", fmt.Errorf("invalid listener port %q", portText)
	}
	return dashboardServerAddr(BootConfig{Host: host, Port: &port}), nil
}

func dashboardPort(addr net.Addr) int {
	if tcpAddr, ok := addr.(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		return tcpAddr.Port
	}
	if addr == nil {
		return defaultWebPort
	}
	_, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return defaultWebPort
	}
	value, err := strconv.Atoi(port)
	if err != nil || value <= 0 {
		return defaultWebPort
	}
	return value
}

func printBootBanner(cfg BootConfig, displayURL string) error {
	out := cfg.Output
	if out == nil {
		out = os.Stdout
	}
	_, err := io.WriteString(out, bootBanner(cfg.Version, displayURL, cfg.Isolated))
	return err
}

func bootBanner(version string, displayURL string, isolated *IsolatedRuntimeInfo) string {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	displayURL = strings.TrimSpace(displayURL)
	if displayURL == "" {
		displayURL = "http://" + net.JoinHostPort(dashboardHost, strconv.Itoa(defaultWebPort))
	}

	var out strings.Builder
	out.WriteString("Detent ")
	out.WriteString(version)
	out.WriteByte('\n')
	out.WriteString("Project: ")
	out.WriteString(projectURL)
	out.WriteByte('\n')
	out.WriteString("Dashboard: ")
	out.WriteString(displayURL)
	out.WriteByte('\n')
	if isolated != nil {
		out.WriteString("Mode: isolated dev runtime\n")
		writeBootBannerLine(&out, "Home", isolated.Home)
		writeBootBannerLine(&out, "Config", isolated.ConfigPath)
		writeBootBannerLine(&out, "Workflow", isolated.WorkflowPath)
		writeBootBannerLine(&out, "Workspace root", isolated.WorkspaceRoot)
		writeBootBannerLine(&out, "DB", isolated.DBPath)
		writeBootBannerLine(&out, "DB mode", isolated.DBMode)
		writeBootBannerLine(&out, "Tracker", isolated.TrackerMode)
		writeBootBannerLine(&out, "Demo", isolated.Demo)
		writeBootBannerLine(&out, "Demo clock", isolated.DemoClock)
		writeBootBannerLine(&out, "Fixture", isolated.FixturePath)
	}
	return out.String()
}

func writeBootBannerLine(out *strings.Builder, label string, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	out.WriteString(label)
	out.WriteString(": ")
	out.WriteString(value)
	out.WriteByte('\n')
}

func mustGetwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}
