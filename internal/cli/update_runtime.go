package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/buildinfo"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"

	"github.com/digitaldrywood/detent/internal/project"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
)

const (
	runtimeUpdateDrainPollInterval = 500 * time.Millisecond
	runtimeUpdateInterruptGrace    = time.Minute
)

var ErrRuntimeUpdateDrainTimeout = errors.New("automatic update runtime drain timed out")

type RestartRequest struct {
	mu           sync.RWMutex
	binary       string
	execute      func(context.Context, string) error
	control      *controllerConnection
	reserve      func() func()
	retire       func()
	artifactRoot string
}

func NewRestartRequest() *RestartRequest {
	return &RestartRequest{}
}

func NewProcessRestartRequest(execute func(string) error) *RestartRequest {
	if execute == nil {
		return &RestartRequest{}
	}
	return &RestartRequest{execute: func(_ context.Context, binary string) error { return execute(binary) }}
}

func (r *RestartRequest) Binary() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.binary
}

func (r *RestartRequest) set(binary string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.binary = strings.TrimSpace(binary)
}

func newRuntimeUpdateScheduler(
	ctx context.Context,
	cfg BootConfig,
	logger *slog.Logger,
	reserveIdle func(context.Context) (func(), bool),
	reserveDrain func(context.Context) (func(), error),
	receiptStores ...detentupdate.ReceiptStore,
) (*detentupdate.Scheduler, error) {
	interval := time.Duration(cfg.Global.Update.NormalizedCheckIntervalHours()) * time.Hour
	if cfg.Global.Client.IdentityFile != "" {
		interval = cfg.Global.Client.HeartbeatInterval()
	}
	schedulerConfig := detentupdate.SchedulerConfig{
		Enabled:          cfg.Global.Update.AutoCheckEnabled,
		AutoApplyEnabled: cfg.Global.Update.AutoApplyEnabled,
		CheckInterval:    interval,
		MaxDeferral:      time.Duration(cfg.Global.Update.NormalizedMaxDeferralHours()) * time.Hour,
		ReserveIdle:      reserveIdle,
		ReserveDrain:     reserveDrain,
		Logger:           logger,
		Wait:             cfg.updateWait,
		StatePath:        runtimeUpdateStatePath(cfg),
		RunningBuild:     runnerRunningBuild(ctx, cfg.Build, cfg.Version),
		ApplyOptions: detentupdate.ApplyOptions{
			Preflight:         candidateStartupPreflight(cfg),
			RecoveryStatePath: detentupdate.RecoveryStatePath(cfg.Global.Path),
		},
	}
	if cfg.Global.Client.Configured() {
		schedulerConfig.StatePath = ""
		schedulerConfig.ApplyOptions.RecoveryStatePath = ""
		if len(receiptStores) > 0 {
			schedulerConfig.ReceiptStore = receiptStores[0]
		}
	}
	if cfg.Isolated != nil {
		schedulerConfig.Enabled = false
		schedulerConfig.AutoApplyEnabled = false
		return detentupdate.NewScheduler(schedulerConfig)
	}
	if cfg.Global.Client.IdentityFile != "" {
		schedulerConfig.Enabled = false
		schedulerConfig.AutoApplyEnabled = false
	}
	executable, err := os.Executable()
	if err != nil {
		if !schedulerConfig.Enabled {
			return detentupdate.NewScheduler(schedulerConfig)
		}
		return nil, fmt.Errorf("resolve executable for automatic update checks: %w", err)
	}
	schedulerConfig.LastAppliedVersion = detentupdate.InstalledReleaseVersion(detentupdate.DetectionOptions{
		ExecutablePath: executable,
		GOOS:           runtime.GOOS,
	})
	version := runtimeUpdateVersion(cfg)
	schedulerConfig.Updater, err = newRuntimeUpdater(cfg, executable, version)
	if err != nil {
		return nil, err
	}
	if !detentupdate.IsDevelopmentVersion(version) {
		service, ok := schedulerConfig.Updater.(*detentupdate.Service)
		if !ok {
			return nil, errors.New("worker release service is unavailable")
		}
		workersRoot := filepath.Join(filepath.Dir(runtimeUpdateStatePath(cfg)), "workers")
		artifactRoot := workersRoot
		if cfg.Restart != nil && cfg.Restart.control != nil {
			artifactRoot = filepath.Join(workersRoot, fmt.Sprintf("controller-%d", os.Getpid()))
			schedulerConfig.WorkerArtifacts, err = detentupdate.NewControllerWorkerArtifacts(service, workersRoot, artifactRoot)
		} else {
			schedulerConfig.WorkerArtifacts, err = detentupdate.NewWorkerArtifacts(service, artifactRoot)
		}
		if err != nil {
			return nil, err
		}
		if cfg.Restart != nil && cfg.Restart.control != nil {
			cfg.Restart.artifactRoot = artifactRoot
		}
		schedulerConfig.WorkerPreflight = workerProtocolPreflight
	}
	if cfg.Shutdown != nil && cfg.Restart != nil {
		schedulerConfig.RequestRestart = func(binary string) bool {
			if strings.TrimSpace(binary) == "" {
				binary = executable
			}
			accepted, err := requestRuntimeUpdateRestart(ctx, cfg.Shutdown, cfg.Restart, binary, reserveIdle)
			if err != nil {
				restartLogger := logger
				if restartLogger == nil {
					restartLogger = slog.Default()
				}
				restartLogger.Error("restart applied controller update failed", "error", err)
			}
			return accepted
		}
	}
	return detentupdate.NewScheduler(schedulerConfig)
}

func requestRuntimeUpdateRestart(ctx context.Context, controller *ShutdownController, restart *RestartRequest, binary string, reserveIdle func(context.Context) (func(), bool)) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if restart == nil || strings.TrimSpace(binary) == "" {
		return false, nil
	}
	if restart.execute == nil {
		return requestUpdateRestart(controller, restart, binary), nil
	}
	if restart.control != nil {
		if restart.reserve == nil {
			return false, errors.New("controller handoff reservation is unavailable")
		}
		release := restart.reserve()
		accepted, err := controller.executeUpdateRestart(ctx, func(ctx context.Context) error {
			return restart.execute(ctx, binary)
		}, func() {
			restart.control.retired.Store(true)
			if restart.retire != nil {
				restart.retire()
			}
			if !controller.shutdownRequested.Load() {
				controller.updateRestart.Store(true)
				controller.shutdownRequested.Store(true)
				controller.request(ShutdownRequestDrain)
			}
		})
		if !accepted {
			release()
		}
		return accepted, err
	}
	if reserveIdle != nil {
		release, idle := reserveIdle(ctx)
		if idle {
			if release != nil {
				defer release()
			}
			return controller.executeUpdateRestart(ctx, func(ctx context.Context) error { return restart.execute(ctx, binary) }, nil)
		}
		if release != nil {
			release()
		}
	}
	return requestUpdateRestart(controller, restart, binary), nil
}

func runtimeUpdateIdle(ctx context.Context, registry *project.Registry) bool {
	if registry == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, trackedProject := range registry.List() {
		if !trackedProject.Running() {
			continue
		}
		orchestrator := trackedProject.Orchestrator()
		if orchestrator == nil {
			return false
		}
		state, err := orchestrator.State(ctx)
		if err != nil || state.UnsettledWork() > 0 {
			return false
		}
	}
	return true
}

type dispatchPauser interface {
	PauseDispatch() func()
}

func runtimeUpdateIdleReservation(ctx context.Context, registry *project.Registry, gate dispatchPauser) (func(), bool) {
	if gate == nil {
		return nil, false
	}
	release := gate.PauseDispatch()
	if !runtimeUpdateIdle(ctx, registry) {
		release()
		return nil, false
	}
	return release, true
}

func runtimeUpdateDrainReservation(ctx context.Context, registry *project.Registry, gate dispatchPauser) (func(), error) {
	if gate == nil {
		return nil, errors.New("runtime dispatch pauser is unavailable")
	}
	release := gate.PauseDispatch()
	var err error
	if detentupdate.DrainInterruptAllowed(ctx) {
		err = drainRuntimeForUpdate(
			ctx,
			func(waitCtx context.Context) bool { return runtimeUpdateIdle(waitCtx, registry) },
			func(interruptCtx context.Context) error {
				return interruptProjectsForUpdateDrain(interruptCtx, registry)
			},
			runtimeUpdateDrainTimeout(registry),
			runtimeUpdateInterruptGrace,
			time.Now,
			remoterunner.WaitForUpdateDrain,
		)
	} else {
		err = waitForRuntimeUpdateIdleNaturally(
			ctx,
			func(waitCtx context.Context) bool { return runtimeUpdateIdle(waitCtx, registry) },
			runtimeUpdateDrainTimeout(registry),
			time.Now,
			remoterunner.WaitForUpdateDrain,
			func(blockedErr error) {
				if ctx == nil || ctx.Err() == nil {
					logRuntimeUpdateDrainBlockers(ctx, registry, blockedErr)
				}
			},
		)
	}
	if err != nil {
		release()
		if errors.Is(context.Cause(ctx), detentupdate.ErrDrainSuperseded) {
			return nil, detentupdate.ErrDrainSuperseded
		}
		if ctx == nil || ctx.Err() == nil {
			logRuntimeUpdateDrainBlockers(ctx, registry, err)
		}
		return nil, err
	}
	return release, nil
}

func logRuntimeUpdateDrainBlockers(ctx context.Context, registry *project.Registry, drainErr error) {
	if registry == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	diagCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var running, claimed, deferred, pendingReleases, stateErrors int
	for _, trackedProject := range registry.List() {
		if !trackedProject.Running() {
			continue
		}
		orch := trackedProject.Orchestrator()
		if orch == nil {
			stateErrors++
			continue
		}
		state, err := orch.State(diagCtx)
		if err != nil {
			stateErrors++
			continue
		}
		running += len(state.Running)
		claimed += len(state.Claimed)
		deferred += state.DeferredCompletionsCount()
		pendingReleases += state.PendingClaimReleasesCount()
	}
	slog.Warn("automatic update runtime drain blocked",
		"error", drainErr,
		"running", running,
		"claimed", claimed,
		"deferred_or_unsettled", deferred,
		"pending_releases_or_extra", pendingReleases,
		"state_errors", stateErrors,
	)
}

func drainRuntimeForUpdate(
	ctx context.Context,
	idle func(context.Context) bool,
	interrupt func(context.Context) error,
	timeout time.Duration,
	interruptGrace time.Duration,
	now func() time.Time,
	wait func(context.Context, time.Duration) bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if now == nil {
		now = time.Now
	}
	err := waitForRuntimeUpdateIdle(ctx, idle, timeout, now, wait)
	if err == nil || !errors.Is(err, ErrRuntimeUpdateDrainTimeout) || interrupt == nil || interruptGrace <= 0 {
		return err
	}
	interruptDeadline := now().Add(interruptGrace)
	interruptCtx, cancelInterrupt := context.WithTimeout(ctx, interruptGrace)
	interruptErr := interrupt(interruptCtx)
	cancelInterrupt()
	if interruptErr != nil {
		return fmt.Errorf("%w: interrupt active runs: %w", err, interruptErr)
	}
	remaining := interruptDeadline.Sub(now())
	if remaining <= 0 {
		if idle != nil && idle(ctx) {
			return nil
		}
		return fmt.Errorf("%w after %s", ErrRuntimeUpdateDrainTimeout, interruptGrace)
	}
	return waitForRuntimeUpdateIdle(ctx, idle, remaining, now, wait)
}

func interruptProjectsForUpdateDrain(ctx context.Context, registry *project.Registry) error {
	if registry == nil {
		return nil
	}
	var err error
	for _, trackedProject := range registry.List() {
		if !trackedProject.Running() {
			continue
		}
		orch := trackedProject.Orchestrator()
		if orch == nil {
			continue
		}
		if interruptErr := orch.InterruptRunning(ctx, "runner.update_drain"); interruptErr != nil && !errors.Is(interruptErr, orchestrator.ErrStopped) {
			err = errors.Join(err, interruptErr)
		}
	}
	return err
}

func waitForRuntimeUpdateIdleNaturally(
	ctx context.Context,
	idle func(context.Context) bool,
	logInterval time.Duration,
	now func() time.Time,
	wait func(context.Context, time.Duration) bool,
	onBlocked func(error),
) error {
	for {
		err := waitForRuntimeUpdateIdle(ctx, idle, logInterval, now, wait)
		if err == nil || !errors.Is(err, ErrRuntimeUpdateDrainTimeout) {
			return err
		}
		if onBlocked != nil {
			onBlocked(err)
		}
	}
}

func waitForRuntimeUpdateIdle(
	ctx context.Context,
	idle func(context.Context) bool,
	timeout time.Duration,
	now func() time.Time,
	wait func(context.Context, time.Duration) bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if idle == nil {
		return errors.New("runtime idle check is unavailable")
	}
	if timeout <= 0 {
		return fmt.Errorf("%w: invalid ceiling %s", ErrRuntimeUpdateDrainTimeout, timeout)
	}
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = remoterunner.WaitForUpdateDrain
	}
	deadline := now().Add(timeout)
	for !idle(ctx) {
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			return fmt.Errorf("%w after %s", ErrRuntimeUpdateDrainTimeout, timeout)
		}
		if !wait(ctx, min(runtimeUpdateDrainPollInterval, remaining)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("%w after %s", ErrRuntimeUpdateDrainTimeout, timeout)
		}
	}
	return nil
}

func runtimeUpdateDrainTimeout(registry *project.Registry) time.Duration {
	return remoterunner.UpdateDrainTimeout(registry)
}

func requestUpdateRestart(controller *ShutdownController, restart *RestartRequest, binary string) bool {
	if controller == nil || restart == nil || strings.TrimSpace(binary) == "" {
		return false
	}
	return controller.RequestDrainIfIdle(func() {
		restart.set(binary)
		controller.updateRestart.Store(true)
		controller.clearUpdateRestart = func() { restart.set("") }
	})
}

func runnerRunningBuild(ctx context.Context, info buildinfo.Info, version string) runnerauth.BuildEvidence {
	return remoterunner.RunningBuild(ctx, info, version)
}

type enrolledUpdateCoordinator struct {
	scheduler          *detentupdate.Scheduler
	gate               dispatchPauser
	mu                 sync.Mutex
	active             *runnerauth.UpdateRequest
	pending            *runnerauth.UpdateRequest
	maintenance        bool
	routineDrainCancel context.CancelCauseFunc
	handoffRelease     func()
	notify             chan struct{}
}

func newEnrolledUpdateCoordinator(scheduler *detentupdate.Scheduler, gates ...dispatchPauser) *enrolledUpdateCoordinator {
	var gate dispatchPauser
	if len(gates) > 0 {
		gate = gates[0]
	}
	return &enrolledUpdateCoordinator{
		scheduler: scheduler,
		gate:      gate,
		notify:    make(chan struct{}, 1),
	}
}

func (c *enrolledUpdateCoordinator) ensureHandoffPauseLocked() {
	if c.gate != nil && c.handoffRelease == nil {
		c.handoffRelease = c.gate.PauseDispatch()
	}
}

func (c *enrolledUpdateCoordinator) releaseHandoff(ctx context.Context) {
	c.mu.Lock()
	release := c.handoffRelease
	c.handoffRelease = nil
	c.mu.Unlock()
	if release != nil {
		release()
	}
	if c.scheduler != nil {
		c.scheduler.RestoreReadyIfDraining(ctx)
	}
}

func (c *enrolledUpdateCoordinator) beginRoutineDrain(ctx context.Context) (context.Context, func(error) error, error) {
	c.mu.Lock()
	if c.pending != nil && (c.active == nil || !c.active.Matches(*c.pending)) {
		c.ensureHandoffPauseLocked()
		c.mu.Unlock()
		return ctx, nil, detentupdate.ErrDrainSuperseded
	}
	drainCtx, cancel := context.WithCancelCause(ctx)
	c.routineDrainCancel = cancel
	c.mu.Unlock()
	finish := func(drainErr error) error {
		c.mu.Lock()
		c.routineDrainCancel = nil
		superseded := errors.Is(drainErr, detentupdate.ErrDrainSuperseded) || errors.Is(context.Cause(drainCtx), detentupdate.ErrDrainSuperseded)
		if !superseded && drainErr == nil && ctx.Err() != nil {
			drainErr = ctx.Err()
		}
		if !superseded && drainErr == nil && c.pending != nil && (c.active == nil || !c.active.Matches(*c.pending)) {
			c.ensureHandoffPauseLocked()
			superseded = true
		}
		c.mu.Unlock()
		cancel(nil)
		if superseded {
			return detentupdate.ErrDrainSuperseded
		}
		return drainErr
	}
	return drainCtx, finish, nil
}

func (c *enrolledUpdateCoordinator) Handle(ctx context.Context, request *runnerauth.UpdateRequest) *runnerauth.UpdateObservation {
	if c == nil || c.scheduler == nil {
		return nil
	}
	var cancelDrain context.CancelCauseFunc
	shouldNotify := false
	c.mu.Lock()
	if request != nil {
		duplicateActive := c.active != nil && c.active.Matches(*request)
		duplicatePending := c.pending != nil && c.pending.Matches(*request)
		staleOverUrgent := (c.pending != nil && c.pending.Urgent && !request.Urgent) || (c.active != nil && c.active.Urgent && !request.Urgent)
		if !duplicateActive && !duplicatePending && !staleOverUrgent {
			copyReq := *request
			c.pending = &copyReq
			shouldNotify = true
			if c.routineDrainCancel != nil {
				c.ensureHandoffPauseLocked()
				cancelDrain = c.routineDrainCancel
				c.routineDrainCancel = nil
			}
		}
	} else {
		c.maintenance = true
		if c.active == nil {
			shouldNotify = true
		}
	}
	c.mu.Unlock()
	if cancelDrain != nil {
		cancelDrain(detentupdate.ErrDrainSuperseded)
	}
	if shouldNotify {
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}
	return c.scheduler.EnrolledObservation(c.scheduler.RunningBuild())
}

func (c *enrolledUpdateCoordinator) Run(ctx context.Context) {
	if c == nil || c.scheduler == nil {
		return
	}
	defer c.releaseHandoff(ctx)
	for {
		c.mu.Lock()
		req := c.pending
		c.pending = nil
		maint := c.maintenance
		c.maintenance = false
		handoff := c.handoffRelease
		c.handoffRelease = nil
		if req != nil {
			activeCopy := *req
			c.active = &activeCopy
		} else {
			c.active = nil
		}
		c.mu.Unlock()
		if req != nil {
			reqCtx := detentupdate.WithRoutineDrainScope(ctx, c.beginRoutineDrain)
			c.scheduler.EnrolledUpdate(reqCtx, c.scheduler.RunningBuild(), req)
			c.mu.Lock()
			c.active = nil
			c.routineDrainCancel = nil
			c.mu.Unlock()
			if handoff != nil {
				handoff()
			}
			if ctx.Err() != nil {
				return
			}
		} else if handoff != nil {
			handoff()
		}
		if maint {
			c.scheduler.EnrolledUpdate(ctx, c.scheduler.RunningBuild(), nil)
			if ctx.Err() != nil {
				return
			}
		}
		if req != nil || maint {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-c.notify:
		}
	}
}

func enrolledUpdateOwner(runtimeCtx context.Context, scheduler *detentupdate.Scheduler, running runnerauth.BuildEvidence) func(context.Context, *runnerauth.UpdateRequest) *runnerauth.UpdateObservation {
	return func(ctx context.Context, request *runnerauth.UpdateRequest) *runnerauth.UpdateObservation {
		if request != nil && (request.Urgent || request.FollowHub) {
			copy := *request
			go scheduler.EnrolledUpdate(runtimeCtx, running, &copy)
			return scheduler.EnrolledUpdate(ctx, running, nil)
		}
		return scheduler.EnrolledUpdate(ctx, running, request)
	}
}

func controllerProcessAlive(pid int) (bool, error) {
	_, err := procgroup.InspectPID(pid)
	if errors.Is(err, procgroup.ErrProcessNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func pruneStaleControllerArtifactRoots(workersRoot string, currentPID int, processAlive func(int) (bool, error)) error {
	entries, err := os.ReadDir(workersRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "controller-") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "controller-"))
		if err != nil || pid <= 0 || pid == currentPID {
			continue
		}
		alive, err := processAlive(pid)
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect controller %d: %w", pid, err))
			continue
		}
		if alive {
			continue
		}
		errs = append(errs, os.RemoveAll(filepath.Join(workersRoot, entry.Name())))
	}
	return errors.Join(errs...)
}
