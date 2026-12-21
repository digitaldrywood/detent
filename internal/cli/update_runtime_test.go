package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/testutil/projectfixture"
	detentupdate "github.com/digitaldrywood/detent/internal/update"
)

type urgentRuntimeUpdater struct {
	apply func(context.Context, detentupdate.ApplyOptions) (detentupdate.Status, error)
}

func TestUpdateRestartCancellationPreservesShutdownOwner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		request   func(*ShutdownController)
		kind      ShutdownRequest
		committed bool
	}{
		{name: "runtime cancellation"},
		{name: "operator drain cancels startup", request: (*ShutdownController).RequestDrain, kind: ShutdownRequestDrain},
		{name: "operator force cancels startup", request: (*ShutdownController).RequestForce, kind: ShutdownRequestForce},
		{name: "interrupt cancels startup", request: func(c *ShutdownController) { c.RequestInterrupt() }, kind: ShutdownRequestDrain},
		{name: "committed replacement retains operator drain", request: (*ShutdownController).RequestDrain, kind: ShutdownRequestDrain, committed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				controller := NewShutdownController()
				defer controller.activate()()
				gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				finish := make(chan struct{})
				var finished sync.Once
				defer finished.Do(func() { close(finish) })
				canceled := make(chan struct{})
				restart := &RestartRequest{control: &controllerConnection{}, reserve: gate.PauseDispatch, execute: func(ctx context.Context, _ string) error {
					select {
					case <-ctx.Done():
						close(canceled)
					case <-finish:
					}
					<-finish
					if test.committed {
						return nil
					}
					return context.Canceled
				}}
				done := make(chan struct{})
				var accepted bool
				var restartErr error
				go func() {
					accepted, restartErr = requestRuntimeUpdateRestart(ctx, controller, restart, "verified-controller", nil)
					close(done)
				}()
				synctest.Wait()
				requested := make(chan struct{})
				go func() {
					if test.request != nil {
						test.request(controller)
					} else {
						cancel()
					}
					close(requested)
				}()
				synctest.Wait()
				select {
				case <-requested:
				default:
					t.Fatal("pending adoption blocked the operator shutdown request")
				}
				select {
				case <-canceled:
				default:
					t.Fatal("shutdown did not cancel the pending adoption")
				}
				if release, admitted := gate.ReserveDispatch(); admitted {
					release()
					t.Fatal("admission resumed before replacement rejection")
				}
				finished.Do(func() { close(finish) })
				<-done
				if accepted != test.committed || !test.committed && !errors.Is(restartErr, context.Canceled) || test.committed && restartErr != nil {
					t.Fatalf("restart accepted=%t error=%v, committed=%t", accepted, restartErr, test.committed)
				}
				if controller.updateRestart.Load() || controller.shutdownRequested.Load() != (test.kind != 0) || restart.control.retired.Load() != test.committed {
					t.Fatal("adoption overwrote the operator shutdown owner")
				}
				if test.kind != 0 {
					if got := <-controller.Requests(); got != test.kind {
						t.Fatalf("shutdown request = %v, want %v", got, test.kind)
					}
				}
				release, admitted := gate.ReserveDispatch()
				if admitted {
					release()
				}
				if admitted == test.committed {
					t.Fatalf("admission after restart = %t, committed=%t", admitted, test.committed)
				}
			})
		})
	}
}

func TestUpdateRestartHandsOffWhileAttemptRemainsActive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		var finish sync.Once
		runner := &shutdownBlockingRunner{started: make(chan struct{}, 1), canceled: make(chan struct{}, 1), release: release}
		tracked := newShutdownRuntimeProject(t, "fixture", []connector.Issue{{ID: "active-issue", Identifier: "owner/repository#1", Title: "Active implementation", State: "Todo", AssignedToWorker: true}}, runner)
		if err := tracked.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer tracked.Close()
		defer finish.Do(func() { close(release) })
		synctest.Wait()
		select {
		case <-runner.started:
		default:
			t.Fatal("fixture did not start the active attempt")
		}
		registry := project.NewRegistry()
		mustSetProject(t, registry, tracked)
		oldGate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		newGate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		controller := NewShutdownController()
		replaced := false
		restart := &RestartRequest{control: &controllerConnection{}, reserve: oldGate.PauseDispatch, execute: func(context.Context, string) error {
			if runtimeUpdateIdle(ctx, registry) {
				t.Error("replacement waited for the active attempt")
			}
			replaced = true
			return nil
		}}
		done := make(chan error, 1)
		go func() {
			done <- runWithShutdown(ctx, runningShutdownConfig{Controller: controller, Registry: registry, DrainTimeout: time.Minute, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		}()
		synctest.Wait()
		if accepted, err := requestRuntimeUpdateRestart(ctx, controller, restart, "verified-controller", nil); !accepted || err != nil {
			t.Fatalf("applied update was not adopted: %t %v", accepted, err)
		}
		synctest.Wait()
		if !replaced || restart.Binary() != "" {
			t.Fatal("supervisor did not replace the controller independently of attempt retirement")
		}
		if releaseClaim, admitted := oldGate.ReserveDispatch(); admitted {
			releaseClaim()
			t.Error("retired controller still claims work")
		}
		if releaseClaim, admitted := newGate.ReserveDispatch(); !admitted {
			t.Fatal("new controller did not resume claiming while the old attempt runs")
		} else {
			releaseClaim()
		}
		select {
		case <-done:
			t.Error("old attempt owner exited before its attempt completed")
		case <-runner.canceled:
			t.Error("controller adoption canceled the active attempt")
		default:
		}
		finish.Do(func() { close(release) })
		if err := <-done; err != nil {
			t.Fatalf("retiring attempt owner: %v", err)
		}
	})
}

func TestBusyProcessUpdateRestartDrainsBeforeReplacing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		var finish sync.Once
		runner := &shutdownBlockingRunner{started: make(chan struct{}, 2), canceled: make(chan struct{}, 1), release: release}
		tracked := newShutdownRuntimeProject(t, "fixture", []connector.Issue{
			{ID: "active-issue", Identifier: "owner/repository#1", Title: "Active implementation", State: "Todo", AssignedToWorker: true},
			{ID: "queued-issue", Identifier: "owner/repository#2", Title: "Queued implementation", State: "Todo", AssignedToWorker: true},
		}, runner)
		if err := tracked.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer tracked.Close()
		defer finish.Do(func() { close(release) })
		synctest.Wait()
		select {
		case <-runner.started:
		default:
			t.Fatal("fixture did not start the active attempt")
		}
		registry := project.NewRegistry()
		mustSetProject(t, registry, tracked)
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		controller := NewShutdownController()
		executed := false
		restart := NewProcessRestartRequest(func(string) error {
			executed = true
			return nil
		})
		done := make(chan error, 1)
		go func() {
			done <- runWithShutdown(ctx, runningShutdownConfig{
				Controller:   controller,
				Registry:     registry,
				DrainTimeout: time.Minute,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				Output:       io.Discard,
			}, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		}()
		synctest.Wait()
		accepted, err := requestRuntimeUpdateRestart(ctx, controller, restart, "verified-controller", func(ctx context.Context) (func(), bool) {
			return runtimeUpdateIdleReservation(ctx, registry, gate)
		})
		if err != nil || !accepted {
			t.Fatalf("busy process update restart = (%t, %v), want (true, nil)", accepted, err)
		}
		if executed {
			t.Fatal("busy process executed in-place replacement before draining active work")
		}
		if restart.Binary() != "verified-controller" {
			t.Fatalf("restart.Binary() = %q, want %q", restart.Binary(), "verified-controller")
		}
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("controller exited before active attempt finished: %v", err)
		case <-runner.canceled:
			t.Fatal("update drain canceled the active attempt")
		default:
		}
		finish.Do(func() { close(release) })
		synctest.Wait()
		time.Sleep(shutdownDrainPollInterval)
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("draining controller exited with error: %v", err)
		}
		select {
		case <-runner.started:
			t.Fatal("draining controller claimed queued work after update restart was requested")
		default:
		}
		if executed {
			t.Fatal("busy process called immediate exec instead of handing off restart binary on exit")
		}
		if restart.Binary() != "verified-controller" {
			t.Fatalf("restart.Binary() after drain = %q, want %q", restart.Binary(), "verified-controller")
		}
	})
}

func TestOperatorShutdownAfterUpdateDrainClearsRestartBinary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		trigger func(*ShutdownController)
		wantErr error
	}{
		{name: "operator drain overrides update restart", trigger: (*ShutdownController).RequestDrain},
		{name: "operator force overrides update restart", trigger: (*ShutdownController).RequestForce, wantErr: ErrShutdownForced},
		{name: "operator interrupt overrides update restart", trigger: func(c *ShutdownController) { c.RequestInterrupt() }, wantErr: ErrShutdownForced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				var finish sync.Once
				runner := &shutdownBlockingRunner{started: make(chan struct{}, 1), canceled: make(chan struct{}, 1), release: release}
				tracked := newShutdownRuntimeProject(t, "fixture", []connector.Issue{
					{ID: "active-issue", Identifier: "owner/repository#1", Title: "Active implementation", State: "Todo", AssignedToWorker: true},
				}, runner)
				if err := tracked.Start(ctx); err != nil {
					t.Fatal(err)
				}
				defer tracked.Close()
				defer finish.Do(func() { close(release) })
				synctest.Wait()
				select {
				case <-runner.started:
				default:
					t.Fatal("fixture did not start the active attempt")
				}
				registry := project.NewRegistry()
				mustSetProject(t, registry, tracked)
				gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
				if err != nil {
					t.Fatal(err)
				}
				controller := NewShutdownController()
				restart := NewProcessRestartRequest(func(string) error { return nil })
				done := make(chan error, 1)
				go func() {
					done <- runWithShutdown(ctx, runningShutdownConfig{
						Controller:   controller,
						Registry:     registry,
						DrainTimeout: time.Minute,
						HardTimeout:  time.Second,
						Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
						Output:       io.Discard,
					}, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
				}()
				synctest.Wait()
				accepted, err := requestRuntimeUpdateRestart(ctx, controller, restart, "verified-controller", func(ctx context.Context) (func(), bool) {
					return runtimeUpdateIdleReservation(ctx, registry, gate)
				})
				if err != nil || !accepted || restart.Binary() != "verified-controller" {
					t.Fatalf("update restart = (%t, %v) binary=%q, want accepted with binary", accepted, err, restart.Binary())
				}
				synctest.Wait()
				tc.trigger(controller)
				if controller.updateRestart.Load() || restart.Binary() != "" {
					t.Fatalf("operator shutdown did not clear update restart: updateRestart=%t binary=%q", controller.updateRestart.Load(), restart.Binary())
				}
				finish.Do(func() { close(release) })
				synctest.Wait()
				time.Sleep(shutdownDrainPollInterval)
				synctest.Wait()
				err = <-done
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("runWithShutdown() error = %v, want %v", err, tc.wantErr)
				}
				if restart.Binary() != "" {
					t.Fatalf("restart.Binary() after operator shutdown = %q, want empty", restart.Binary())
				}
			})
		})
	}
	for _, tc := range []struct {
		name    string
		trigger func(*ShutdownController)
	}{
		{name: "operator drain after deactivate clears restart binary", trigger: (*ShutdownController).RequestDrain},
		{name: "operator force after deactivate clears restart binary", trigger: (*ShutdownController).RequestForce},
		{name: "operator interrupt after deactivate clears restart binary", trigger: func(c *ShutdownController) { c.RequestInterrupt() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			controller := NewShutdownController()
			deactivate := controller.activate()
			restart := NewRestartRequest()
			if !requestUpdateRestart(controller, restart, "verified-controller") || restart.Binary() != "verified-controller" {
				t.Fatalf("requestUpdateRestart did not queue restart binary: %q", restart.Binary())
			}
			deactivate()
			tc.trigger(controller)
			if controller.updateRestart.Load() || restart.Binary() != "" {
				t.Fatalf("operator signal after deactivate left restart queued: updateRestart=%t binary=%q", controller.updateRestart.Load(), restart.Binary())
			}
		})
	}
}

func TestBusyCheckWorkerUpdateRestartDrainsBeforeReplacing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		jobStarted := make(chan struct{})
		jobRelease := make(chan struct{})
		jobCanceled := make(chan struct{}, 1)
		drainRequested := make(chan struct{})
		var drainOnce sync.Once
		var jobsStarted atomic.Int32
		cfg := workflowconfig.Default()
		cfg.Tracker.Kind = workflowconfig.TrackerHubNative
		tracked, err := projectfixture.New(project.Config{
			Project:  globalconfig.Project{ID: "check-worker", Workdir: t.TempDir(), Weight: 1},
			Workflow: workflowconfig.Workflow{Config: cfg, Prompt: "Test workflow prompt."},
		}, project.Dependencies{
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			CheckWorkerBeginDrain: func() {
				drainOnce.Do(func() { close(drainRequested) })
			},
			CheckWorkerLoop: func(loopCtx context.Context) error {
				for {
					select {
					case <-drainRequested:
						return nil
					case <-loopCtx.Done():
						return loopCtx.Err()
					default:
					}
					if jobsStarted.Add(1) == 1 {
						close(jobStarted)
						select {
						case <-jobRelease:
						case <-loopCtx.Done():
							jobCanceled <- struct{}{}
							return loopCtx.Err()
						}
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tracked.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer tracked.Close()
		defer func() {
			select {
			case <-jobRelease:
			default:
				close(jobRelease)
			}
		}()
		<-jobStarted
		registry := project.NewRegistry()
		mustSetProject(t, registry, tracked)
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "check-worker"}})
		if err != nil {
			t.Fatal(err)
		}
		controller := NewShutdownController()
		executed := false
		restart := NewProcessRestartRequest(func(string) error {
			executed = true
			return nil
		})
		done := make(chan error, 1)
		go func() {
			done <- runWithShutdown(ctx, runningShutdownConfig{
				Controller:   controller,
				Registry:     registry,
				DrainTimeout: time.Minute,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				Output:       io.Discard,
			}, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		}()
		synctest.Wait()
		accepted, err := requestRuntimeUpdateRestart(ctx, controller, restart, "verified-controller", func(ctx context.Context) (func(), bool) {
			return runtimeUpdateIdleReservation(ctx, registry, gate)
		})
		if err != nil || !accepted || executed || restart.Binary() != "verified-controller" {
			t.Fatalf("check-worker update restart = (%t, %v) executed=%t binary=%q", accepted, err, executed, restart.Binary())
		}
		synctest.Wait()
		select {
		case <-drainRequested:
		default:
			t.Fatal("update drain did not signal check worker to stop claiming new jobs")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("controller exited before in-flight check job finished: %v", err)
		case <-jobCanceled:
			t.Fatal("update drain canceled the in-flight check job")
		default:
		}
		close(jobRelease)
		synctest.Wait()
		time.Sleep(shutdownDrainPollInterval)
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("draining check-worker controller exited with error: %v", err)
		}
		if got := jobsStarted.Load(); got != 1 {
			t.Fatalf("check jobs started = %d, want 1", got)
		}
		if restart.Binary() != "verified-controller" {
			t.Fatalf("restart.Binary() after check-worker drain = %q, want %q", restart.Binary(), "verified-controller")
		}
	})
}

func (u urgentRuntimeUpdater) Check(context.Context) (detentupdate.Status, error) {
	return detentupdate.Status{Critical: true, LatestVersion: "1.2.4"}, nil
}

func (u urgentRuntimeUpdater) Apply(ctx context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
	return u.apply(ctx, opts)
}

func TestEnrolledUpdateOwnerKeepsHeartbeatsAvailable(t *testing.T) {
	for _, test := range []struct {
		name   string
		follow bool
		active int
		repair bool
	}{
		{name: "critical urgent finishes active leases", active: 2},
		{name: "critical heartbeat target finishes active leases", follow: true, active: 2},
		{name: "critical heartbeat target updates idle runner", follow: true},
		{name: "critical same version repair finishes active leases", follow: true, repair: true, active: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			follow := test.follow
			runtimeCtx, cancelRuntime := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelRuntime()
			requestCtx, cancelRequest := context.WithCancel(t.Context())
			defer cancelRequest()
			completed := make(chan struct{})
			restarted := make(chan struct{})
			waiting := make(chan int)
			drains, applies, restarts := 0, 0, 0
			running := runnerauth.BuildEvidence{Version: "1.2.3", Commit: "none", Source: "unknown", OS: "linux", Architecture: "amd64", ObservedAt: time.Now()}
			if test.repair {
				running.Version = "1.2.4"
				running.Source = "release"
			}
			scheduler, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
				Enabled: true, CheckInterval: time.Hour, StatePath: filepath.Join(t.TempDir(), "update.json"), RunningBuild: running,
				Updater: urgentRuntimeUpdater{apply: func(ctx context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
					applies++
					if ctx.Err() != nil || opts.Urgent != !follow || opts.FollowHub != follow || opts.ExpectedVersion != "1.2.4" {
						t.Errorf("invalid update context/options: %v %+v", ctx.Err(), opts)
					}
					return detentupdate.Status{Action: detentupdate.ActionUpdated, LatestVersion: "1.2.4", LatestCommit: strings.Repeat("c", 40), BinarySHA256: strings.Repeat("d", 64), VerifiedRelease: true}, nil
				}},
				ReserveDrain: func(ctx context.Context) (func(), error) {
					drains++
					for remaining := test.active; remaining > 0; remaining-- {
						waiting <- remaining
						select {
						case <-completed:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return func() {}, nil
				},
				RequestRestart: func(string) bool { restarts++; close(restarted); return true },
			})
			if err != nil {
				t.Fatal(err)
			}
			owner := enrolledUpdateOwner(runtimeCtx, scheduler, running)
			request := &runnerauth.UpdateRequest{RequestedAt: time.Now(), ID: "urgent-test", Service: "detent", Version: "1.2.4", Release: true, Urgent: !follow, FollowHub: follow}
			if follow {
				request.ExpectedBuildRevision = owner(t.Context(), nil).Revision
			}
			owner(requestCtx, request)
			cancelRequest()
			for range test.active {
				select {
				case <-waiting:
				case <-runtimeCtx.Done():
					t.Fatal("urgent delivery did not wait for both sessions")
				}
				observed := owner(t.Context(), request)
				if observed.Receipt == nil || observed.Receipt.Status != "draining" || drains != 1 || applies != 0 || restarts != 0 {
					t.Fatalf("heartbeat during active sessions: %+v drains/applies/restarts=%d/%d/%d", observed, drains, applies, restarts)
				}
				completed <- struct{}{}
			}
			select {
			case <-restarted:
			case <-runtimeCtx.Done():
				t.Fatal("heartbeat update did not restart")
			}
			if _, err := scheduler.ApplyPending(t.Context()); !errors.Is(err, detentupdate.ErrNoPendingUpdate) {
				t.Fatalf("pending apply after completed urgent update: %v", err)
			}
			observed := owner(t.Context(), nil)
			if drains != 1 || applies != 1 || restarts != 1 || observed.Receipt.Status != "restart_requested" {
				t.Fatalf("finished drain: %+v drains/applies/restarts=%d/%d/%d", observed, drains, applies, restarts)
			}
		})
	}
}

func TestRuntimeUpdateScheduleAndDrain(t *testing.T) {
	t.Parallel()
	t.Run("hub schedule", testHubRuntimeUpdateSchedule)
	t.Run("idle is conservative", testRuntimeUpdateIdleIsConservative)
	t.Run("idle reservation blocks dispatch", testRuntimeUpdateIdleReservationBlocksDispatch)
	t.Run("request update restart uses shutdown drain state", testRequestUpdateRestartUsesShutdownDrainState)
	t.Run("exec failure preserves claiming", testUpdateRestartExecFailurePreservesClaiming)
	t.Run("wait for idle honors ceiling", testWaitForRuntimeUpdateIdleHonorsCeiling)
	t.Run("races manual drain without overwriting owner", testRequestUpdateRestartRacesManualDrainWithoutOverwritingOwner)
	t.Run("drain ceiling includes configured session duration", testDrainCeilingIncludesConfiguredSessionDuration)
}

func testHubRuntimeUpdateSchedule(t *testing.T) {
	t.Parallel()
	identityPath := filepath.Join(t.TempDir(), "private", "runner.json")
	identity, err := runnerauth.Initialize(identityPath, "https://hub.example.test")
	if err != nil {
		t.Fatal(err)
	}
	identity.Identity.OrganizationID = "org_example"
	if err := runnerauth.Save(identityPath, identity); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		client   globalconfig.HubClient
		hours    int
		interval time.Duration
		enrolled bool
		isolated bool
	}{
		{name: "Hub heartbeat default", client: globalconfig.HubClient{URL: "https://hub.example.test"}, interval: 6 * time.Hour},
		{name: "Hub configured heartbeat", client: globalconfig.HubClient{URL: "https://hub.example.test", HeartbeatIntervalSeconds: 45}, interval: 6 * time.Hour},
		{name: "Hub explicit check interval", client: globalconfig.HubClient{URL: "https://hub.example.test"}, hours: 2, interval: 2 * time.Hour},
		{name: "enrolled follows Hub through heartbeat owner", client: globalconfig.HubClient{URL: "https://hub.example.test", IdentityFile: identityPath}, interval: 30 * time.Second, enrolled: true},
		{name: "standalone default", interval: 6 * time.Hour},
		{name: "isolated demo never prepares released workers", isolated: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := BootConfig{Version: "0.117.35", Global: globalconfig.Config{
				Path:   filepath.Join(t.TempDir(), "config.yaml"),
				Client: test.client,
				Update: globalconfig.Update{AutoCheckEnabled: true, AutoApplyEnabled: true, CheckIntervalHours: test.hours},
			}}
			if test.isolated {
				cfg.Isolated = &IsolatedRuntimeInfo{}
			}
			scheduler, err := newRuntimeUpdateScheduler(t.Context(), cfg, nil,
				func(context.Context) (func(), bool) { return func() {}, true },
				func(context.Context) (func(), error) { return func() {}, nil },
			)
			if err != nil {
				t.Fatal(err)
			}
			if test.isolated {
				if status := scheduler.Status(); status.Enabled || status.AutoApplyEnabled || scheduler.WorkerArtifacts() != nil {
					t.Fatalf("isolated runtime has an update owner: %#v", status)
				}
				if err := scheduler.PrepareWorkers(t.Context()); err != nil {
					t.Fatal(err)
				}
				return
			}
			if status := scheduler.Status(); status.Enabled == test.enrolled || status.AutoApplyEnabled == test.enrolled || status.CheckInterval != test.interval {
				t.Fatalf("Status() = %#v, want automatic update interval %s", status, test.interval)
			}
		})
	}
}

func testRuntimeUpdateIdleIsConservative(t *testing.T) {
	t.Parallel()

	if runtimeUpdateIdle(context.Background(), nil) {
		t.Fatal("runtimeUpdateIdle() with nil registry = true, want false")
	}
	if !runtimeUpdateIdle(context.Background(), project.NewRegistry()) {
		t.Fatal("runtimeUpdateIdle() with empty registry = false, want true")
	}
	t.Run("idle adoption requests restart without draining", func(t *testing.T) {
		cfg := workflowconfig.Default()
		cfg.Tracker.Kind = workflowconfig.TrackerHubNative
		tracked, err := projectfixture.New(project.Config{
			Project:  globalconfig.Project{ID: "fixture", Workdir: t.TempDir(), Weight: 1},
			Workflow: workflowconfig.Workflow{Config: cfg, Prompt: "Test workflow prompt."},
		}, project.Dependencies{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tracked.Close() })
		if err := tracked.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		registry := project.NewRegistry()
		mustSetProject(t, registry, tracked)
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		controller := NewShutdownController()
		executed := false
		restart := NewProcessRestartRequest(func(binary string) error {
			if binary != "verified-controller" {
				t.Errorf("replacement binary = %q", binary)
			}
			executed = true
			return nil
		})
		t.Cleanup(controller.activate())
		updater, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Minute,
			RunningBuild:  runnerauth.BuildEvidence{Version: "1.0.0"},
			Updater: urgentRuntimeUpdater{apply: func(context.Context, detentupdate.ApplyOptions) (detentupdate.Status, error) {
				return detentupdate.Status{Action: detentupdate.ActionUpdated, LatestVersion: "1.0.1", Binary: "verified-controller"}, nil
			}},
			ReserveIdle: func(ctx context.Context) (func(), bool) { return runtimeUpdateIdleReservation(ctx, registry, gate) },
			ReserveDrain: func(context.Context) (func(), error) {
				t.Error("idle adoption waited for a drain")
				return nil, errors.New("unexpected drain")
			},
			RequestRestart: func(binary string) bool {
				accepted, err := requestRuntimeUpdateRestart(t.Context(), controller, restart, binary, func(ctx context.Context) (func(), bool) {
					return runtimeUpdateIdleReservation(ctx, registry, gate)
				})
				if err != nil {
					t.Error(err)
				}
				return accepted
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := updater.ApplyRelease(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		if !executed || updater.Status().State != "restart_requested" {
			t.Fatalf("idle adoption did not request restart: executed=%t status=%+v", executed, updater.Status())
		}
	})
}

func testRuntimeUpdateIdleReservationBlocksDispatch(t *testing.T) {
	t.Parallel()

	candidates := []scheduler.ProjectCandidate{{ID: "detent"}, {ID: "video", Pool: "video"}}
	gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{
		{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}},
		{Name: "video", Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}},
	}, candidates)
	if err != nil {
		t.Fatalf("NewPoolRegistry() error = %v", err)
	}
	if release, ok := runtimeUpdateIdleReservation(context.Background(), nil, gate); ok || release != nil {
		t.Fatalf("runtimeUpdateIdleReservation() with nil registry ok = %t release nil = %t, want false/true", ok, release == nil)
	}
	release, ok := runtimeUpdateIdleReservation(context.Background(), project.NewRegistry(), gate)
	if !ok || release == nil {
		t.Fatal("runtimeUpdateIdleReservation() did not reserve an idle runtime")
	}
	request := scheduler.SlotRequest{State: "Todo"}
	for _, candidate := range candidates {
		if _, acquired, decision, err := gate.TryAcquireWithDecision(context.Background(), candidate, request, time.Now()); err != nil {
			t.Fatalf("TryAcquireWithDecision(%s) while reserved error = %v", candidate.ID, err)
		} else if acquired || decision.Reason != scheduler.DispatchGateReasonPaused {
			t.Fatalf("TryAcquireWithDecision(%s) while reserved acquired = %t decision = %#v", candidate.ID, acquired, decision)
		}
	}

	release()
	for _, candidate := range candidates {
		slot, acquired, err := gate.TryAcquire(context.Background(), candidate, request, time.Now())
		if err != nil {
			t.Fatalf("TryAcquire(%s) after release error = %v", candidate.ID, err)
		}
		if !acquired {
			t.Fatalf("TryAcquire(%s) after release acquired = false, want true", candidate.ID)
		}
		if err := gate.Release(slot); err != nil {
			t.Fatalf("Release(%s) error = %v", candidate.ID, err)
		}
	}
}

func testRequestUpdateRestartUsesShutdownDrainState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		prepare        func(*ShutdownController)
		wantAccepted   bool
		wantBinary     string
		wantDrainEvent bool
	}{
		{
			name:           "idle controller accepts update restart",
			wantAccepted:   true,
			wantBinary:     "/opt/detent/bin/detent",
			wantDrainEvent: true,
		},
		{
			name: "manual drain already in progress",
			prepare: func(controller *ShutdownController) {
				controller.RequestDrain()
			},
			wantDrainEvent: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			controller := NewShutdownController()
			deactivate := controller.activate()
			t.Cleanup(deactivate)
			if tt.prepare != nil {
				tt.prepare(controller)
			}
			restart := NewRestartRequest()
			accepted := requestUpdateRestart(controller, restart, "/opt/detent/bin/detent")
			if accepted != tt.wantAccepted {
				t.Fatalf("requestUpdateRestart() = %t, want %t", accepted, tt.wantAccepted)
			}
			if got := restart.Binary(); got != tt.wantBinary {
				t.Fatalf("Binary() = %q, want %q", got, tt.wantBinary)
			}
			select {
			case request := <-controller.Requests():
				if !tt.wantDrainEvent || request != ShutdownRequestDrain {
					t.Fatalf("shutdown request = %v, want drain=%t", request, tt.wantDrainEvent)
				}
			default:
				if tt.wantDrainEvent {
					t.Fatal("shutdown request missing, want drain")
				}
			}
		})
	}
}

func testUpdateRestartExecFailurePreservesClaiming(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		busy          bool
		operatorDrain bool
		supervised    bool
	}{
		{name: "failed process replacement resumes claims"},
		{name: "busy process initiates drain instead of replacing in place", busy: true},
		{name: "operator drain retains ownership", operatorDrain: true},
		{name: "busy process preserves operator drain", busy: true, operatorDrain: true},
		{name: "failed busy controller startup resumes claims", busy: true, supervised: true},
		{name: "supervised adoption preserves operator drain", busy: true, supervised: true, operatorDrain: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, []scheduler.ProjectCandidate{{ID: "fixture"}})
			if err != nil {
				t.Fatal(err)
			}
			controller := NewShutdownController()
			t.Cleanup(controller.activate())
			if test.operatorDrain {
				controller.RequestDrain()
			}
			native, _, _, workflow, create, _ := localWorkerHub(t)
			native.SetClaimAdmission(gate.ReserveDispatch)
			next := create("Next independent work")
			claimRequest := orchestrator.SchedulingRequest{ProjectID: "local", Policy: workflow.Config.Policy, WorkflowStates: []string{"Todo"}, CandidateLimit: 1}
			execErr := errors.New("process replacement failed")
			calls := 0
			restart := NewProcessRestartRequest(func(binary string) error {
				calls++
				if binary != "verified-controller" {
					t.Errorf("replacement binary = %q", binary)
				}
				if release, admitted := gate.ReserveDispatch(); admitted {
					release()
					t.Error("new claim admitted during process replacement")
				}
				if issues, err := native.FetchCandidateIssues(t.Context(), claimRequest); err != nil || len(issues) != 0 {
					t.Errorf("native claiming during process replacement: %+v %v", issues, err)
				}
				return execErr
			})
			if test.supervised {
				restart.control = &controllerConnection{}
				restart.reserve = gate.PauseDispatch
			}
			accepted, err := requestRuntimeUpdateRestart(t.Context(), controller, restart, "verified-controller", func(context.Context) (func(), bool) {
				return gate.PauseDispatch(), !test.busy
			})
			wantExec := (!test.busy || test.supervised) && !test.operatorDrain
			wantDrain := test.busy && !test.supervised && !test.operatorDrain
			if accepted != wantDrain || errors.Is(err, execErr) != wantExec || (calls == 1) != wantExec {
				t.Fatalf("replacement accepted=%t err=%v calls=%d, want accepted=%t exec=%t", accepted, err, calls, wantDrain, wantExec)
			}
			wantBinary := ""
			if wantDrain {
				wantBinary = "verified-controller"
			}
			if !controller.Active() || controller.updateRestart.Load() != wantDrain || controller.shutdownRequested.Load() != (test.operatorDrain || wantDrain) || restart.Binary() != wantBinary {
				t.Fatalf("controller lifecycle active=%t updateRestart=%t shutdownRequested=%t binary=%q, want drain=%t operatorDrain=%t", controller.Active(), controller.updateRestart.Load(), controller.shutdownRequested.Load(), restart.Binary(), wantDrain, test.operatorDrain)
			}
			release, admitted := gate.ReserveDispatch()
			if !admitted {
				t.Fatal("failed replacement left native claiming paused")
			}
			release()
			if !test.operatorDrain && !wantDrain {
				issues, err := native.FetchCandidateIssues(t.Context(), claimRequest)
				if err != nil || len(issues) != 1 || issues[0].ID != next.ID {
					t.Fatalf("old controller did not resume native claiming after exec failure: %+v %v", issues, err)
				}
			}
			wantShutdownRequest := test.operatorDrain || wantDrain
			select {
			case request := <-controller.Requests():
				if !wantShutdownRequest || request != ShutdownRequestDrain {
					t.Fatalf("unexpected shutdown after restart attempt: %v", request)
				}
			default:
				if wantShutdownRequest {
					t.Fatal("missing expected drain request")
				}
			}
		})
	}
}

func testWaitForRuntimeUpdateIdleHonorsCeiling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		idleAfter time.Duration
		wantWait  time.Duration
		wantErr   error
	}{
		{name: "in-flight attempts finish before ceiling", idleAfter: time.Second, wantWait: time.Second},
		{name: "in-flight attempts consume full ceiling", idleAfter: 4 * time.Second, wantWait: 3 * time.Second, wantErr: ErrRuntimeUpdateDrainTimeout},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			startedAt := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
			now := startedAt
			waited := time.Duration(0)
			err := waitForRuntimeUpdateIdle(
				context.Background(),
				func(context.Context) bool { return now.Sub(startedAt) >= tt.idleAfter },
				3*time.Second,
				func() time.Time { return now },
				func(_ context.Context, delay time.Duration) bool {
					now = now.Add(delay)
					waited += delay
					return true
				},
			)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("waitForRuntimeUpdateIdle() error = %v, want %v", err, tt.wantErr)
			}
			if waited != tt.wantWait {
				t.Fatalf("waited = %s, want %s", waited, tt.wantWait)
			}
		})
	}
}

func TestDrainRuntimeForUpdateInterruptsAfterGrace(t *testing.T) {
	t.Parallel()

	interruptFailure := errors.New("interrupt failed")

	tests := []struct {
		name               string
		idleBeforeInt      time.Duration
		idleAfterInt       time.Duration
		cancelAt           time.Duration
		interruptErr       error
		wantInterruptCalls int
		wantErr            error
	}{
		{
			name:               "finishes naturally before drain ceiling",
			idleBeforeInt:      time.Second,
			wantInterruptCalls: 0,
		},
		{
			name:               "interrupts after ceiling and settles within grace",
			idleBeforeInt:      time.Hour,
			idleAfterInt:       time.Second,
			wantInterruptCalls: 1,
		},
		{
			name:               "returns timeout if still busy after interrupt grace",
			idleBeforeInt:      time.Hour,
			idleAfterInt:       time.Hour,
			wantInterruptCalls: 1,
			wantErr:            ErrRuntimeUpdateDrainTimeout,
		},
		{
			name:               "wraps interrupt failure with drain timeout",
			idleBeforeInt:      time.Hour,
			interruptErr:       interruptFailure,
			wantInterruptCalls: 1,
			wantErr:            interruptFailure,
		},
		{
			name:               "context cancel stops without interrupting",
			idleBeforeInt:      time.Hour,
			cancelAt:           time.Second,
			wantInterruptCalls: 0,
			wantErr:            context.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			startedAt := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
			now := startedAt
			var interruptedAt time.Time
			interruptCalls := 0

			err := drainRuntimeForUpdate(
				ctx,
				func(context.Context) bool {
					if !interruptedAt.IsZero() {
						return now.Sub(interruptedAt) >= tt.idleAfterInt
					}
					return now.Sub(startedAt) >= tt.idleBeforeInt
				},
				func(interruptCtx context.Context) error {
					interruptCalls++
					if _, hasDeadline := interruptCtx.Deadline(); !hasDeadline {
						t.Error("interrupt context missing bounded deadline")
					}
					interruptedAt = now
					return tt.interruptErr
				},
				3*time.Second,
				2*time.Second,
				func() time.Time { return now },
				func(waitCtx context.Context, delay time.Duration) bool {
					now = now.Add(delay)
					if tt.cancelAt > 0 && now.Sub(startedAt) >= tt.cancelAt {
						cancel()
						return false
					}
					return waitCtx.Err() == nil
				},
			)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("drainRuntimeForUpdate() error = %v, want %v", err, tt.wantErr)
			}
			if interruptCalls != tt.wantInterruptCalls {
				t.Fatalf("interruptCalls = %d, want %d", interruptCalls, tt.wantInterruptCalls)
			}
		})
	}
}

func testRequestUpdateRestartRacesManualDrainWithoutOverwritingOwner(t *testing.T) {
	t.Parallel()

	for range 100 {
		controller := NewShutdownController()
		deactivate := controller.activate()
		restart := NewRestartRequest()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			controller.RequestDrain()
		}()
		go func() {
			defer wg.Done()
			<-start
			requestUpdateRestart(controller, restart, "/opt/detent/bin/detent")
		}()
		close(start)
		wg.Wait()
		if restart.Binary() != "" && restart.Binary() != "/opt/detent/bin/detent" {
			t.Fatalf("Binary() = %q, want empty or update binary", restart.Binary())
		}
		deactivate()
	}
}

func testDrainCeilingIncludesConfiguredSessionDuration(t *testing.T) {
	t.Parallel()
	for _, hours := range []int{12, 24} {
		t.Run((time.Duration(hours) * time.Hour).String(), func(t *testing.T) {
			cfg := workflowconfig.Default()
			cfg.Tracker.Kind = workflowconfig.TrackerHubNative
			duration := hours * 60 * 60 * 1000
			cfg.Agent.MaxSessionDurationMS = duration
			tracked := newShutdownRuntimeProjectWithConfig(t, "fixture", cfg, orchestrator.FakeRunner{})
			registry := project.NewRegistry()
			if err := registry.Set(tracked); err != nil {
				t.Fatal(err)
			}
			if got := shutdownDrainTimeout(registry); got != remoterunner.DefaultUpdateDrainTimeout {
				t.Fatalf("ceiling = %s, want %s", got, remoterunner.DefaultUpdateDrainTimeout)
			}
		})
	}
}

func TestExceptionalUpdateDrainStopsNativeClaims(t *testing.T) {
	for _, outcome := range []string{"replacement", "preparation failure", "refused", "restart declined", "operator drain", "drain canceled"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			updateCtx, cancelUpdate := context.WithCancel(ctx)
			defer cancelUpdate()
			var claims atomic.Int64
			native, hub, connection, workflow, create, _ := localWorkerHub(t, func(r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/claims") {
					claims.Add(1)
				}
			})
			activeIssue := create("Preserve active source")
			request := orchestrator.SchedulingRequest{ProjectID: "local", Policy: workflow.Config.Policy, WorkflowStates: []string{"Todo"}, CandidateLimit: 1}
			issues, err := native.FetchCandidateIssues(ctx, request)
			if err != nil || len(issues) != 1 || issues[0].ID != activeIssue.ID {
				t.Fatalf("initial fenced claim: %+v %v", issues, err)
			}
			nextIssue := create("Next independent work")
			candidates := []scheduler.ProjectCandidate{{ID: "local"}}
			pools := []scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 2}}}
			gate, err := scheduler.NewPoolRegistry(pools, candidates)
			if err != nil {
				t.Fatal(err)
			}
			native.SetClaimAdmission(gate.ReserveDispatch)
			slot, acquired, err := gate.TryAcquire(ctx, candidates[0], scheduler.SlotRequest{State: "Todo"}, time.Now())
			if err != nil || !acquired {
				t.Fatalf("active slot: %t %v", acquired, err)
			}
			artifacts, publish, _ := localWorkerArtifacts(t)
			publish("1.0.0")
			active, err := artifacts.Acquire(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := active.Release(); err != nil {
					t.Error(err)
				}
			}()
			source := filepath.Join(t.TempDir(), "source.go")
			if err := os.WriteFile(source, []byte("package example\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			publish("1.0.1")
			waiting := make(chan func(), 1)
			completed := make(chan struct{})
			finished := make(chan *runnerauth.UpdateObservation, 1)
			done := make(chan struct{})
			var applies, restarts int
			running := runnerauth.BuildEvidence{Version: "1.0.0", Commit: "none", Source: "unknown", OS: "linux", Architecture: "amd64", ObservedAt: time.Now()}
			updater, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
				WorkerArtifacts: artifacts, WorkerPreflight: func(context.Context, string) error { return detentupdate.ErrWorkerProtocolIncompatible },
				Enabled: true, CheckInterval: time.Hour, StatePath: filepath.Join(t.TempDir(), "update.json"), RunningBuild: running,
				Updater: urgentRuntimeUpdater{apply: func(context.Context, detentupdate.ApplyOptions) (detentupdate.Status, error) {
					applies++
					if outcome == "preparation failure" || outcome == "operator drain" {
						return detentupdate.Status{FailureReason: "preflight failed"}, errors.New("preflight failed")
					}
					if outcome == "refused" {
						return detentupdate.Status{Action: detentupdate.ActionRefused}, detentupdate.ErrRefused
					}
					return detentupdate.Status{Action: detentupdate.ActionUpdated, LatestVersion: "1.0.1", Binary: "verified-controller"}, nil
				}},
				ReserveDrain: func(ctx context.Context) (func(), error) {
					release := gate.PauseDispatch()
					waiting <- release
					select {
					case <-completed:
						return release, nil
					case <-ctx.Done():
						release()
						return nil, ctx.Err()
					}
				},
				RequestRestart: func(string) bool { restarts++; return outcome != "restart declined" },
			})
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer close(done)
				finished <- updater.EnrolledUpdate(updateCtx, running, &runnerauth.UpdateRequest{RequestedAt: time.Now(), ID: "incompatible", Service: "detent", Version: "1.0.1", Release: true, Urgent: true})
			}()
			defer func() { cancel(); <-done }()
			releaseUpdate := <-waiting
			defer releaseUpdate()
			observation := updater.EnrolledUpdate(ctx, running, nil)
			if observation.Receipt == nil || observation.Receipt.Status != "draining" || observation.Receipt.DrainReason != detentupdate.ErrWorkerProtocolIncompatible.Error() {
				t.Fatalf("active drain receipt: %+v", observation)
			}
			before := claims.Load()
			checkPaused := func() {
				t.Helper()
				issues, err := native.FetchCandidateIssues(ctx, request)
				if err != nil || len(issues) != 0 || claims.Load() != before {
					t.Fatalf("drain requested new fenced work: claims=%d want=%d issues=%+v err=%v", claims.Load(), before, issues, err)
				}
			}
			checkPaused()
			pools = append(pools, scheduler.PoolConfig{Name: "other", Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}})
			candidates = append(candidates, scheduler.ProjectCandidate{ID: "other", Pool: "other"})
			if err := gate.Reconfigure(pools, candidates); err != nil {
				t.Fatal(err)
			}
			gate.SetProjects(candidates)
			checkPaused()
			hub.projectPages()
			if _, err := native.RenewClaim(ctx, activeIssue.ID, time.Now()); err != nil {
				t.Fatalf("drain lost active lease: %v", err)
			}
			if _, err := os.Stat(active.Status.Binary); err != nil {
				t.Fatalf("drain lost active artifact: %v", err)
			}
			if data, err := os.ReadFile(source); err != nil || string(data) != "package example\n" {
				t.Fatalf("drain lost source: %q %v", data, err)
			}
			if outcome == "drain canceled" {
				cancelUpdate()
				observation = <-finished
				if observation.Receipt.Status != "refused" || updater.Status().State != "pending_idle" || applies != 0 || restarts != 0 {
					t.Fatalf("canceled drain did not release active work: %+v applies/restarts=%d/%d", observation, applies, restarts)
				}
				if _, err := native.RenewClaim(ctx, activeIssue.ID, time.Now()); err != nil {
					t.Fatalf("failed drain lost active lease: %v", err)
				}
			}
			if err := connection.UpdateIssueState(ctx, activeIssue.ID, "Done"); err != nil {
				t.Fatal(err)
			}
			if err := native.ReleaseClaim(ctx, activeIssue.ID, "completed"); err != nil {
				t.Fatal(err)
			}
			if err := gate.Release(slot); err != nil {
				t.Fatal(err)
			}
			releaseOperator := func() {}
			if outcome == "operator drain" {
				releaseOperator = gate.PauseDispatch()
			}
			defer releaseOperator()
			wantApplies := 0
			if outcome != "drain canceled" {
				close(completed)
				observation = <-finished
				wantApplies = 1
			}
			if applies != wantApplies {
				t.Fatalf("apply calls=%d", applies)
			}
			if outcome == "replacement" {
				if restarts != 1 || observation.Receipt.Status != "restart_requested" {
					t.Fatalf("replacement: %+v restarts=%d", observation, restarts)
				}
				checkPaused()
				replacementGate, err := scheduler.NewPoolRegistry(pools, candidates)
				if err != nil {
					t.Fatal(err)
				}
				native.SetClaimAdmission(replacementGate.ReserveDispatch)
			} else if observation.Receipt.Status == "draining" || observation.Receipt.Status == "restart_requested" {
				t.Fatalf("failed update retained drain receipt: %+v", observation)
			}
			if outcome == "operator drain" {
				checkPaused()
				releaseOperator()
			}
			issues, err = native.FetchCandidateIssues(ctx, request)
			if err != nil || len(issues) != 1 || issues[0].ID != nextIssue.ID || claims.Load() != before+1 {
				t.Fatalf("admission did not resume exactly once: %+v claims=%d %v", issues, claims.Load(), err)
			}
			if err := native.ReleaseClaim(ctx, issues[0].ID, "completed"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnrolledUpdateCoordinatorCoalescesWithoutBlockingHeartbeats(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 12, 16, 30, 0, 0, time.UTC)
	running := runnerauth.BuildEvidence{
		Version:         "1.2.1",
		Commit:          strings.Repeat("a", 40),
		Source:          "release",
		SHA256:          strings.Repeat("b", 64),
		OS:              "linux",
		Architecture:    "amd64",
		VerifiedRelease: true,
		ObservedAt:      now,
	}
	gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	drainStarted := make(chan struct{})
	appliedCh := make(chan struct{}, 2)
	var appliedVersions []string
	var appliedMu sync.Mutex
	var lifecycleMu sync.Mutex
	var lifecycleStates []runnerauth.LifecycleState
	var gateOpenedDuringHandoff atomic.Bool
	var drainCount atomic.Int32
	var restartCalls atomic.Int32
	firstRestartDeclined := make(chan struct{})
	secondRestartSucceeded := make(chan struct{})

	updater := urgentRuntimeUpdater{
		apply: func(_ context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
			appliedMu.Lock()
			appliedVersions = append(appliedVersions, opts.ExpectedVersion)
			appliedMu.Unlock()
			appliedCh <- struct{}{}
			return detentupdate.Status{
				Action:          detentupdate.ActionUpdated,
				LatestVersion:   opts.ExpectedVersion,
				LatestCommit:    strings.Repeat("c", 40),
				BinarySHA256:    strings.Repeat("d", 64),
				VerifiedRelease: true,
				Binary:          "installed-runner",
			}, nil
		},
	}
	schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
		CheckInterval: time.Hour,
		Updater:       updater,
		RunningBuild:  running,
		StatePath:     filepath.Join(t.TempDir(), "state.json"),
		Now:           func() time.Time { return now },
		ReserveIdle:   func(context.Context) (func(), bool) { return gate.PauseDispatch(), true },
		ReserveDrain: func(ctx context.Context) (func(), error) {
			release := gate.PauseDispatch()
			if !detentupdate.DrainInterruptAllowed(ctx) {
				if drainCount.Add(1) == 1 {
					close(drainStarted)
				}
				<-ctx.Done()
				release()
				if r, ok := gate.ReserveDispatch(); ok {
					r()
					gateOpenedDuringHandoff.Store(true)
				}
				return nil, context.Cause(ctx)
			}
			return release, nil
		},
		RequestRestart: func(string) bool {
			if restartCalls.Add(1) == 1 {
				close(firstRestartDeclined)
				return false
			}
			close(secondRestartSucceeded)
			return true
		},
	})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	schedulerInst.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, _ string) error {
		lifecycleMu.Lock()
		lifecycleStates = append(lifecycleStates, state)
		lifecycleMu.Unlock()
		return nil
	})

	coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
	runCtx, cancelRun := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		coordinator.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancelRun()
		<-done
	})

	obs := coordinator.Handle(t.Context(), nil)
	if obs == nil {
		t.Fatal("initial Handle(nil) = nil")
	}
	firstReq := runnerauth.UpdateRequest{
		ID:                    "update_ordinary_1",
		Service:               "detent",
		Version:               "1.2.2",
		ExpectedBuildRevision: obs.Revision,
		Release:               true,
		RequestedAt:           now,
	}
	if got := coordinator.Handle(t.Context(), &firstReq); got == nil {
		t.Fatal("Handle(firstReq) = nil")
	}
	<-drainStarted

	secondReq := firstReq
	secondReq.ID = "update_ordinary_2"
	secondReq.Version = "1.2.3"
	secondReq.RequestedAt = now.Add(time.Second)
	thirdReq := secondReq
	thirdReq.ID = "update_urgent_3"
	thirdReq.Version = "1.2.4"
	thirdReq.Urgent = true
	thirdReq.ExpectedBuildRevision = ""
	thirdReq.RequestedAt = now.Add(2 * time.Second)

	if got := coordinator.Handle(t.Context(), &secondReq); got == nil {
		t.Fatal("Handle(secondReq) blocked or returned nil")
	}
	if got := coordinator.Handle(t.Context(), &thirdReq); got == nil {
		t.Fatal("Handle(thirdReq) blocked or returned nil")
	}
	if got := coordinator.Handle(t.Context(), &firstReq); got == nil {
		t.Fatal("Handle(stale firstReq) blocked or returned nil")
	}
	if got := coordinator.Handle(t.Context(), nil); got == nil {
		t.Fatal("Handle(nil) during drain blocked or returned nil")
	}

	<-appliedCh
	<-firstRestartDeclined
	<-secondRestartSucceeded

	cancelRun()
	<-done

	appliedMu.Lock()
	gotVersions := append([]string(nil), appliedVersions...)
	appliedMu.Unlock()
	if len(gotVersions) != 1 || gotVersions[0] != "1.2.4" {
		t.Fatalf("appliedVersions = %v, want [1.2.4]", gotVersions)
	}
	if got := restartCalls.Load(); got != 2 {
		t.Fatalf("restartCalls = %d, want 2", got)
	}
	lifecycleMu.Lock()
	gotStates := append([]runnerauth.LifecycleState(nil), lifecycleStates...)
	lifecycleMu.Unlock()
	if len(gotStates) < 2 || gotStates[0] != runnerauth.LifecycleDraining || gotStates[1] != runnerauth.LifecycleDraining {
		t.Fatalf("lifecycleStates = %v, want consecutive draining handoff without ready gap", gotStates)
	}
	if gateOpenedDuringHandoff.Load() {
		t.Fatal("dispatch gate opened during supersession handoff")
	}
}

func TestRoutineUpdateDrainWaitsPastFiveMinutesWithoutInterrupt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		startedAt := time.Now()
		var blockedLogs atomic.Int32
		var interruptCalls atomic.Int32
		var pendingReleases atomic.Int32
		pendingReleases.Store(1)

		done := make(chan error, 1)
		go func() {
			done <- waitForRuntimeUpdateIdleNaturally(
				ctx,
				func(context.Context) bool {
					return time.Since(startedAt) >= 12*time.Minute && pendingReleases.Load() == 0
				},
				remoterunner.DefaultUpdateDrainTimeout,
				time.Now,
				remoterunner.WaitForUpdateDrain,
				func(error) { blockedLogs.Add(1) },
			)
		}()

		time.Sleep(11 * time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("natural drain returned early at 11m: %v", err)
		default:
		}
		if got := blockedLogs.Load(); got != 2 {
			t.Fatalf("periodic blocker logs at 11m = %d, want 2", got)
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("natural drain returned while pendingReleases > 0: %v", err)
		default:
		}

		pendingReleases.Store(0)
		time.Sleep(runtimeUpdateDrainPollInterval)
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("natural drain error = %v, want nil", err)
		}

		urgentDone := make(chan error, 1)
		urgentStart := time.Now()
		go func() {
			urgentDone <- drainRuntimeForUpdate(
				ctx,
				func(context.Context) bool { return interruptCalls.Load() > 0 },
				func(context.Context) error {
					interruptCalls.Add(1)
					return nil
				},
				remoterunner.DefaultUpdateDrainTimeout,
				runtimeUpdateInterruptGrace,
				time.Now,
				remoterunner.WaitForUpdateDrain,
			)
		}()
		time.Sleep(remoterunner.DefaultUpdateDrainTimeout + runtimeUpdateDrainPollInterval)
		synctest.Wait()
		if err := <-urgentDone; err != nil {
			t.Fatalf("urgent drain error = %v, want nil", err)
		}
		if got := interruptCalls.Load(); got != 1 {
			t.Fatalf("urgent interruptCalls = %d, want 1", got)
		}
		if elapsed := time.Since(urgentStart); elapsed < remoterunner.DefaultUpdateDrainTimeout {
			t.Fatalf("urgent drain elapsed = %s, want >= %s", elapsed, remoterunner.DefaultUpdateDrainTimeout)
		}
	})
}

func TestEnrolledUpdateCoordinatorRoutineDrainHandoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	running := runnerauth.BuildEvidence{
		Version:         "1.2.1",
		Commit:          strings.Repeat("a", 40),
		Source:          "release",
		SHA256:          strings.Repeat("b", 64),
		OS:              "linux",
		Architecture:    "amd64",
		VerifiedRelease: true,
		ObservedAt:      now,
	}

	t.Run("same-version urgent takeover has no ready or dispatch gap and ignores stale duplicates", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		drainStarted := make(chan struct{})
		appliedCh := make(chan detentupdate.ApplyOptions, 1)
		var lifecycleMu sync.Mutex
		var lifecycleStates []runnerauth.LifecycleState
		var gateOpenedDuringHandoff atomic.Bool

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater: urgentRuntimeUpdater{
				apply: func(_ context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
					appliedCh <- opts
					return detentupdate.Status{
						Action:          detentupdate.ActionUpdated,
						LatestVersion:   opts.ExpectedVersion,
						LatestCommit:    strings.Repeat("c", 40),
						BinarySHA256:    strings.Repeat("d", 64),
						VerifiedRelease: true,
						Binary:          "installed-runner",
					}, nil
				},
			},
			RunningBuild: running,
			StatePath:    filepath.Join(t.TempDir(), "state.json"),
			Now:          func() time.Time { return now },
			ReserveIdle:  func(context.Context) (func(), bool) { return func() {}, true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				release := gate.PauseDispatch()
				if !detentupdate.DrainInterruptAllowed(ctx) {
					close(drainStarted)
					<-ctx.Done()
					release()
					if r, ok := gate.ReserveDispatch(); ok {
						r()
						gateOpenedDuringHandoff.Store(true)
					}
					return nil, context.Cause(ctx)
				}
				return release, nil
			},
			RequestRestart: func(string) bool { return true },
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, _ string) error {
			lifecycleMu.Lock()
			lifecycleStates = append(lifecycleStates, state)
			lifecycleMu.Unlock()
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		runCtx, cancelRun := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()
		t.Cleanup(func() {
			cancelRun()
			<-done
		})

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_routine_same",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-drainStarted

		coordinator.Handle(t.Context(), &routineReq)
		coordinator.Handle(t.Context(), nil)
		select {
		case got := <-appliedCh:
			t.Fatalf("unexpected apply after duplicate/nil: %+v", got)
		default:
		}

		urgentSameVersion := runnerauth.UpdateRequest{
			ID:          "update_urgent_same",
			Service:     "detent",
			Version:     "1.2.2",
			Release:     true,
			Urgent:      true,
			RequestedAt: now.Add(time.Second),
		}
		coordinator.Handle(t.Context(), &urgentSameVersion)
		coordinator.Handle(t.Context(), &routineReq)

		gotApply := <-appliedCh
		if gotApply.ExpectedVersion != "1.2.2" || !gotApply.Urgent {
			t.Fatalf("applied opts = %+v, want version 1.2.2 urgent=true", gotApply)
		}
		cancelRun()
		<-done

		if gateOpenedDuringHandoff.Load() {
			t.Fatal("dispatch gate opened during routine->urgent supersession handoff")
		}
		if status := schedulerInst.Status(); status.LastError != "" {
			t.Fatalf("LastError = %q, want empty", status.LastError)
		}
		lifecycleMu.Lock()
		gotStates := append([]runnerauth.LifecycleState(nil), lifecycleStates...)
		lifecycleMu.Unlock()
		for _, state := range gotStates {
			if state == runnerauth.LifecycleReady {
				t.Fatalf("unexpected LifecycleReady during takeover: %v", gotStates)
			}
		}
	})

	t.Run("supersession does not cancel binary swap or restart", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		applyStarted := make(chan struct{})
		releaseApply := make(chan struct{})
		restartRequested := make(chan struct{})
		appliedCh := make(chan string, 2)
		var applyCtxErr atomic.Value
		var applyCalls atomic.Int32
		var applyStartedOnce sync.Once
		var restartOnce sync.Once

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater: urgentRuntimeUpdater{
				apply: func(ctx context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
					applyCalls.Add(1)
					applyStartedOnce.Do(func() { close(applyStarted) })
					<-releaseApply
					if ctx.Err() != nil {
						applyCtxErr.Store(ctx.Err())
					}
					appliedCh <- opts.ExpectedVersion
					return detentupdate.Status{
						Action:          detentupdate.ActionUpdated,
						LatestVersion:   opts.ExpectedVersion,
						LatestCommit:    strings.Repeat("c", 40),
						BinarySHA256:    strings.Repeat("d", 64),
						VerifiedRelease: true,
						Binary:          "installed-runner",
					}, nil
				},
			},
			RunningBuild: running,
			StatePath:    filepath.Join(t.TempDir(), "state.json"),
			Now:          func() time.Time { return now },
			ReserveIdle:  func(context.Context) (func(), bool) { return func() {}, true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				return gate.PauseDispatch(), nil
			},
			RequestRestart: func(string) bool {
				restartOnce.Do(func() { close(restartRequested) })
				return true
			},
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(context.Context, runnerauth.LifecycleState, string, string, string) error {
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		runCtx, cancelRun := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()
		t.Cleanup(func() {
			cancelRun()
			<-done
		})

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_routine_swap",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-applyStarted

		urgentReq := runnerauth.UpdateRequest{
			ID:          "update_urgent_during_swap",
			Service:     "detent",
			Version:     "1.2.3",
			Release:     true,
			Urgent:      true,
			RequestedAt: now.Add(time.Second),
		}
		coordinator.Handle(t.Context(), &urgentReq)
		close(releaseApply)

		if got := <-appliedCh; got != "1.2.2" {
			t.Fatalf("applied version = %q, want 1.2.2", got)
		}
		<-restartRequested
		cancelRun()
		<-done
		if got := schedulerInst.Status().State; got != "restart_requested" {
			t.Fatalf("scheduler state = %q, want restart_requested", got)
		}
		schedulerInst.EnrolledUpdate(t.Context(), running, &urgentReq)
		if got := applyCalls.Load(); got != 1 {
			t.Fatalf("applyCalls = %d, want 1 after restart already requested", got)
		}
		if got := applyCtxErr.Load(); got != nil {
			t.Fatalf("apply ctx canceled during binary swap: %v", got)
		}
	})

	t.Run("offer withdrawal at activation releases gate and reports ready", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		readyReported := make(chan struct{})

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater: urgentRuntimeUpdater{
				apply: func(ctx context.Context, opts detentupdate.ApplyOptions) (detentupdate.Status, error) {
					return detentupdate.Status{Action: detentupdate.ActionRefused, FailureReason: "withdrawn"}, errors.New("withdrawn")
				},
			},
			RunningBuild: running,
			StatePath:    filepath.Join(t.TempDir(), "state.json"),
			Now:          func() time.Time { return now },
			ReserveIdle:  func(context.Context) (func(), bool) { return func() {}, true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				return gate.PauseDispatch(), nil
			},
			RequestRestart: func(string) bool { return true },
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, _ string) error {
			if state == runnerauth.LifecycleUpdating {
				return errors.New("update offer withdrawn")
			}
			if state == runnerauth.LifecycleReady {
				close(readyReported)
			}
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		runCtx, cancelRun := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()
		t.Cleanup(func() {
			cancelRun()
			<-done
		})

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_withdrawn",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-readyReported

		cancelRun()
		<-done

		release, ok := gate.ReserveDispatch()
		if !ok {
			t.Fatal("dispatch gate remained paused after offer withdrawal")
		}
		release()
	})

	t.Run("shutdown cancels routine drain cleanly with exact gate balance", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		drainStarted := make(chan struct{})

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater:       urgentRuntimeUpdater{},
			RunningBuild:  running,
			StatePath:     filepath.Join(t.TempDir(), "state.json"),
			Now:           func() time.Time { return now },
			ReserveIdle:   func(context.Context) (func(), bool) { return gate.PauseDispatch(), true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				release := gate.PauseDispatch()
				close(drainStarted)
				<-ctx.Done()
				release()
				return nil, ctx.Err()
			},
			RequestRestart: func(string) bool { return true },
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(context.Context, runnerauth.LifecycleState, string, string, string) error {
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		runCtx, cancelRun := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_shutdown",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-drainStarted

		cancelRun()
		<-done

		release, ok := gate.ReserveDispatch()
		if !ok {
			t.Fatal("dispatch gate leaked after shutdown during routine drain")
		}
		release()
	})

	t.Run("abandoned handoff when replacement drain report is withdrawn restores ready and scheduler state", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		drainStarted := make(chan struct{})
		readyReported := make(chan struct{})
		var lifecycleMu sync.Mutex
		var lifecycleStates []runnerauth.LifecycleState

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater:       urgentRuntimeUpdater{},
			RunningBuild:  running,
			StatePath:     filepath.Join(t.TempDir(), "state.json"),
			Now:           func() time.Time { return now },
			ReserveIdle:   func(context.Context) (func(), bool) { return gate.PauseDispatch(), true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				release := gate.PauseDispatch()
				if !detentupdate.DrainInterruptAllowed(ctx) {
					close(drainStarted)
					<-ctx.Done()
					release()
					return nil, context.Cause(ctx)
				}
				return release, nil
			},
			RequestRestart: func(string) bool { return true },
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(_ context.Context, state runnerauth.LifecycleState, _, _, requestID string) error {
			if state == runnerauth.LifecycleDraining && requestID == "update_urgent_withdrawn" {
				return errors.New("withdrawn")
			}
			lifecycleMu.Lock()
			lifecycleStates = append(lifecycleStates, state)
			lifecycleMu.Unlock()
			if state == runnerauth.LifecycleReady {
				close(readyReported)
			}
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		runCtx, cancelRun := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()
		t.Cleanup(func() {
			cancelRun()
			<-done
		})

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_routine_abandoned",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-drainStarted

		urgentWithdrawn := runnerauth.UpdateRequest{
			ID:          "update_urgent_withdrawn",
			Service:     "detent",
			Version:     "1.2.3",
			Release:     true,
			Urgent:      true,
			RequestedAt: now.Add(time.Second),
		}
		coordinator.Handle(t.Context(), &urgentWithdrawn)
		<-readyReported

		cancelRun()
		<-done

		if status := schedulerInst.Status(); status.State == "draining" {
			t.Fatalf("scheduler state = %q after abandoned handoff, want non-draining", status.State)
		}
		lifecycleMu.Lock()
		gotStates := append([]runnerauth.LifecycleState(nil), lifecycleStates...)
		lifecycleMu.Unlock()
		if len(gotStates) != 2 || gotStates[0] != runnerauth.LifecycleDraining || gotStates[1] != runnerauth.LifecycleReady {
			t.Fatalf("lifecycleStates = %v, want [draining ready]", gotStates)
		}
		release, ok := gate.ReserveDispatch()
		if !ok {
			t.Fatal("dispatch gate remained paused after abandoned handoff")
		}
		release()
	})

	t.Run("shutdown coinciding with final idle check skips apply and receipts with exact gate balance", func(t *testing.T) {
		t.Parallel()
		gate, err := scheduler.NewPoolRegistry([]scheduler.PoolConfig{{Name: scheduler.DefaultPoolName, Scheduler: scheduler.Config{Kind: "round_robin", Capacity: 1}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var applyCalls atomic.Int32
		var releaseCalls atomic.Int32
		var cancelRun context.CancelFunc

		schedulerInst, err := detentupdate.NewScheduler(detentupdate.SchedulerConfig{
			CheckInterval: time.Hour,
			Updater: urgentRuntimeUpdater{
				apply: func(context.Context, detentupdate.ApplyOptions) (detentupdate.Status, error) {
					applyCalls.Add(1)
					return detentupdate.Status{Action: detentupdate.ActionRefused, FailureReason: "unexpected apply"}, errors.New("unexpected apply")
				},
			},
			RunningBuild: running,
			StatePath:    filepath.Join(t.TempDir(), "state.json"),
			Now:          func() time.Time { return now },
			ReserveIdle:  func(context.Context) (func(), bool) { return gate.PauseDispatch(), true },
			ReserveDrain: func(ctx context.Context) (func(), error) {
				rawRelease := gate.PauseDispatch()
				cancelRun()
				return func() {
					releaseCalls.Add(1)
					rawRelease()
				}, nil
			},
			RequestRestart: func(string) bool { return true },
		})
		if err != nil {
			t.Fatalf("NewScheduler() error = %v", err)
		}
		schedulerInst.SetLifecycleReporter(func(context.Context, runnerauth.LifecycleState, string, string, string) error {
			return nil
		})

		coordinator := newEnrolledUpdateCoordinator(schedulerInst, gate)
		var runCtx context.Context
		runCtx, cancelRun = context.WithCancel(t.Context())
		defer cancelRun()
		done := make(chan struct{})
		go func() {
			defer close(done)
			coordinator.Run(runCtx)
		}()

		obs := coordinator.Handle(t.Context(), nil)
		routineReq := runnerauth.UpdateRequest{
			ID:                    "update_shutdown_race",
			Service:               "detent",
			Version:               "1.2.2",
			ExpectedBuildRevision: obs.Revision,
			Release:               true,
			RequestedAt:           now,
		}
		coordinator.Handle(t.Context(), &routineReq)
		<-done

		if got := applyCalls.Load(); got != 0 {
			t.Fatalf("applyCalls = %d, want 0 when shutdown coincides with final idle check", got)
		}
		if got := releaseCalls.Load(); got != 1 {
			t.Fatalf("releaseCalls = %d, want 1", got)
		}
		if gotObs := schedulerInst.EnrolledObservation(running); gotObs != nil && gotObs.Receipt != nil {
			t.Fatalf("unexpected receipt written on shutdown race: %+v", gotObs.Receipt)
		}
		release, ok := gate.ReserveDispatch()
		if !ok {
			t.Fatal("dispatch gate leaked when shutdown coincided with final idle check")
		}
		release()
	})
}

func TestPruneStaleControllerArtifactRoots(t *testing.T) {
	t.Parallel()
	type seededEntry struct {
		name      string
		dir       bool
		wantExist bool
	}
	for _, test := range []struct {
		name         string
		missingRoot  bool
		currentPID   int
		entries      []seededEntry
		processAlive func(int) (bool, error)
		wantErr      string
	}{
		{
			name:        "missing workers root is a no-op",
			missingRoot: true,
			currentPID:  100,
			processAlive: func(int) (bool, error) {
				t.Error("unexpected liveness check")
				return false, nil
			},
		},
		{
			name:       "reaps dead controller roots and preserves live current and unrelated entries",
			currentPID: 100,
			entries: []seededEntry{
				{name: "controller-200", dir: true, wantExist: false},
				{name: "controller-100", dir: true, wantExist: true},
				{name: "controller-300", dir: true, wantExist: true},
				{name: "controller-abc", dir: true, wantExist: true},
				{name: "controller-0", dir: true, wantExist: true},
				{name: "controller-201", dir: false, wantExist: true},
				{name: "worker-keep", dir: true, wantExist: true},
			},
			processAlive: func(pid int) (bool, error) {
				return pid == 300, nil
			},
		},
		{
			name:       "inspection error preserves directory and returns error",
			currentPID: 100,
			entries: []seededEntry{
				{name: "controller-200", dir: true, wantExist: false},
				{name: "controller-400", dir: true, wantExist: true},
			},
			processAlive: func(pid int) (bool, error) {
				if pid == 400 {
					return false, errors.New("permission denied")
				}
				return false, nil
			},
			wantErr: "inspect controller 400",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			workersRoot := filepath.Join(t.TempDir(), "workers")
			if !test.missingRoot {
				if err := os.MkdirAll(workersRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, entry := range test.entries {
					path := filepath.Join(workersRoot, entry.name)
					if entry.dir {
						staging := filepath.Join(path, ".install-abandoned")
						if err := os.MkdirAll(staging, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(staging, "detent"), []byte("payload"), 0o700); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if err := os.WriteFile(path, []byte("payload"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := pruneStaleControllerArtifactRoots(workersRoot, test.currentPID, test.processAlive)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("pruneStaleControllerArtifactRoots() error = %v, want %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatalf("pruneStaleControllerArtifactRoots() unexpected error: %v", err)
			}
			for _, entry := range test.entries {
				_, statErr := os.Stat(filepath.Join(workersRoot, entry.name))
				if entry.wantExist && statErr != nil {
					t.Fatalf("entry %s removed unexpectedly: %v", entry.name, statErr)
				}
				if !entry.wantExist && !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("stale controller root %s remained: %v", entry.name, statErr)
				}
			}
		})
	}
}
