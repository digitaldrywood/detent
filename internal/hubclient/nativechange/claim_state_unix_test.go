//go:build unix

package nativechange

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestClaimStateCacheWaitPreservesPhaseAcrossHeartbeatTick(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	origObserve := observeAttemptWorkers
	t.Cleanup(func() { observeAttemptWorkers = origObserve })
	observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
		return []procgroup.Observation{{Alive: true, GroupObserved: true, ProcessCount: 1, ChildCount: 1}}, nil
	}

	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now().UTC()
		const leaseTTL = 10 * time.Minute
		headSHA := strings.Repeat("b", 40)

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)

		cacheRoot := filepath.Join(t.TempDir(), "build-cache")
		ownerDir := t.TempDir()
		managedCache, err := toolcache.NewManaged(t.Context(), cacheRoot, ownerDir)
		if err != nil {
			t.Fatalf("NewManaged() error = %v", err)
		}
		lockPath := filepath.Join(cacheRoot+".maintenance", ".detent-consumers.lock")
		lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("open consumers lock: %v", err)
		}
		defer func() { _ = lockFile.Close() }()
		if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("acquire exclusive consumers lock: %v", err)
		}
		locked := true
		releaseLock := func() {
			if locked {
				locked = false
				_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
				_ = lockFile.Close()
			}
		}
		defer releaseLock()

		supported := true
		worker := tracker.NativeAttemptWorker{
			PID:       4242,
			PGID:      4242,
			StartedAt: t0,
			StartKey:  "start-4242",
		}
		reviewDone := make(chan struct{})
		defer close(reviewDone)

		e := &nativeExecution{
			scheduler: &executionAuthority{
				leaseTTL: leaseTTL,
				now:      func() time.Time { return time.Now().UTC() },
			},
			worker:             &worker,
			cancel:             cancel,
			supervisorCause:    func() error { return context.Cause(ctx) },
			runtimeSupported:   &supported,
			runtimePublishedAt: t0,
			settled:            true,
			change:             &runner.NativeChange{VersionID: "version_1"},
			data: tracker.NativeRunData{
				Runtime: &tracker.NativeRuntimeObservation{
					Phase:       "implementation",
					HeartbeatAt: t0,
					Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
				},
			},
		}
		e.BindReviewHandoff(reviewDone)

		agent := &silentReviewAgent{
			started:      make(chan struct{}),
			activitySent: make(chan struct{}),
		}
		ws := &silentReviewWorkspace{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}, headSHA: headSHA}
		r, err := runner.NewRunner(runner.Dependencies{
			ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
			BuildCache:    managedCache,
			Workflow: config.Workflow{
				Config: config.Config{
					Agent: config.Agent{
						MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
					},
					Gate: gate.Config{
						AutomatedReview: gate.AutomatedReviewRequired,
						Validator:       gate.ValidatorConfig{Enabled: false},
					},
				},
				Prompt: "Review the native change",
			},
			Workspace:    ws,
			AgentBackend: agent,
		})
		if err != nil {
			t.Fatalf("NewRunner() error = %v", err)
		}

		exec := &silentReviewExecution{exec: e, headSHA: headSHA}
		runDone := make(chan error, 1)
		go func() {
			_, runErr := r.Run(ctx, runner.RunRequest{
				Execution: exec,
				Mode:      runner.RunModeImplement,
				Issue: connector.Issue{
					ID:          "wi_example",
					Identifier:  "prj_example#1",
					State:       "In Progress",
					Description: "## Acceptance criteria\n- Preserve cache wait phase across heartbeat ticks",
				},
				NativeReviewContinuation: &runner.NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
					FinalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
				},
			})
			runDone <- runErr
		}()
		t.Cleanup(func() {
			releaseLock()
			cancel(errors.New("test cleanup"))
		})

		synctest.Wait()
		e.mu.Lock()
		gotPhase := e.data.Runtime.Phase
		e.mu.Unlock()
		if gotPhase != "waiting_cache_consumers" {
			t.Fatalf("phase while holding cache lock = %q, want %q", gotPhase, "waiting_cache_consumers")
		}

		for tick := 1; tick <= 2; tick++ {
			time.Sleep(time.Minute)
			synctest.Wait()
			e.mu.Lock()
			gotPhase = e.data.Runtime.Phase
			e.mu.Unlock()
			if gotPhase != "waiting_cache_consumers" {
				t.Fatalf("phase after heartbeat tick %d while holding cache lock = %q, want %q", tick, gotPhase, "waiting_cache_consumers")
			}
		}

		releaseLock()
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		select {
		case <-agent.started:
		case err := <-runDone:
			t.Fatalf("r.Run exited before review started after lock release: %v", err)
		}
		e.mu.Lock()
		gotPhase = e.data.Runtime.Phase
		e.mu.Unlock()
		if gotPhase != "review" {
			t.Fatalf("phase after releasing cache lock = %q, want %q", gotPhase, "review")
		}

		cancel(errors.New("done"))
		<-runDone
	})

	t.Run("silent_landing_audit_without_handoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			cacheRoot := filepath.Join(t.TempDir(), "build-cache")
			ownerDir := t.TempDir()
			managedCache, err := toolcache.NewManaged(t.Context(), cacheRoot, ownerDir)
			if err != nil {
				t.Fatalf("NewManaged() error = %v", err)
			}
			lockPath := filepath.Join(cacheRoot+".maintenance", ".detent-consumers.lock")
			lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("open consumers lock: %v", err)
			}
			defer func() { _ = lockFile.Close() }()
			if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("acquire exclusive consumers lock: %v", err)
			}
			locked := true
			releaseLock := func() {
				if locked {
					locked = false
					_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
					_ = lockFile.Close()
				}
			}
			defer releaseLock()

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4243,
				PGID:      4243,
				StartedAt: t0,
				StartKey:  "start-4243",
			}
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: leaseTTL,
					now:      func() time.Time { return time.Now().UTC() },
				},
				worker:             &worker,
				cancel:             cancel,
				supervisorCause:    func() error { return context.Cause(ctx) },
				runtimeSupported:   &supported,
				runtimePublishedAt: t0,
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       "merging",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "merging", StartedAt: t0}},
					},
				},
			}
			if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
				Phase:       "security_audit",
				HeartbeatAt: t0,
			}); err != nil {
				t.Fatalf("ObserveRuntime(security_audit) error = %v", err)
			}

			waitCtx := managedCache.WithContext(ctx)
			waitCtx = toolcache.WithWaitObserver(waitCtx, func(lock string, waiting bool) {
				phase := "security_audit"
				if waiting {
					phase = "waiting_cache_" + lock
				}
				_ = e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
					Phase:       phase,
					HeartbeatAt: time.Now().UTC(),
				})
			})
			waitDone := make(chan error, 1)
			go func() {
				_, release, err := toolcache.UseFromContext(waitCtx)
				if release != nil {
					_ = release()
				}
				waitDone <- err
			}()
			t.Cleanup(func() {
				releaseLock()
				cancel(errors.New("test cleanup"))
			})

			synctest.Wait()
			e.mu.Lock()
			gotPhase := e.data.Runtime.Phase
			e.mu.Unlock()
			if gotPhase != "waiting_cache_consumers" {
				t.Fatalf("phase while holding cache lock = %q, want %q", gotPhase, "waiting_cache_consumers")
			}

			time.Sleep(leaseTTL - time.Minute)
			synctest.Wait()
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() before expiry error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("before expiry override=%d cause=%v, want override=1 active", state.Override, context.Cause(ctx))
			}

			time.Sleep(time.Minute)
			synctest.Wait()
			state, err = e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() at expiry error = %v", err)
			}
			if state.Override != -1 {
				t.Fatalf("silent landing audit in cache wait override = %d, want -1", state.Override)
			}
			if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
				t.Fatalf("silent landing audit cancel cause = %v, want ErrWorkerProcessReap", context.Cause(ctx))
			}
			releaseLock()
			<-waitDone
		})
	})
}
