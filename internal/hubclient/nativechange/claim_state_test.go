package nativechange

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestClaimStateDeadWorkerStopsLeaseRenewal(t *testing.T) {
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	worker := tracker.NativeAttemptWorker{
		PID:       4242,
		PGID:      4242,
		StartedAt: base,
		StartKey:  "start-4242",
	}

	cases := []struct {
		name         string
		now          time.Time
		phase        string
		heartbeatAt  time.Time
		observed     procgroup.Observation
		wantOverride int
		wantCanceled bool
	}{
		{
			name:        "fresh heartbeat with zero children stays renewable",
			now:         base.Add(4*time.Minute + 59*time.Second),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    0,
			},
			wantOverride: 1,
			wantCanceled: false,
		},
		{
			name:        "stale heartbeat with active child stays renewable",
			now:         base.Add(30 * time.Minute),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    1,
			},
			wantOverride: 1,
			wantCanceled: false,
		},
		{
			name:        "stale heartbeat with zero children stops renewal and cancels",
			now:         base.Add(5 * time.Minute),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    0,
			},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:        "exited worker within handoff grace stays renewable",
			now:         base.Add(10 * time.Second),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         false,
				ProcessCount:  0,
				ChildCount:    0,
			},
			wantOverride: 1,
			wantCanceled: false,
		},
		{
			name:        "exited worker past handoff grace stops renewal and cancels",
			now:         base.Add(30 * time.Second),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         false,
				ProcessCount:  0,
				ChildCount:    0,
			},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:        "completed phase finalization stays renewable",
			now:         base.Add(10 * time.Minute),
			phase:       "completed",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    0,
			},
			wantOverride: 1,
			wantCanceled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origObserve := observeAttemptWorkers
			t.Cleanup(func() { observeAttemptWorkers = origObserve })
			observeAttemptWorkers = func(ids []procgroup.Identity) ([]procgroup.Observation, error) {
				if len(ids) != 1 || ids[0].PID != int(worker.PID) || ids[0].GroupID != int(worker.PGID) {
					t.Fatalf("unexpected worker identity %+v", ids)
				}
				return []procgroup.Observation{tc.observed}, nil
			}

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			workerCopy := worker
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: 90 * time.Minute,
					now:      func() time.Time { return tc.now },
				},
				worker:          &workerCopy,
				cancel:          cancel,
				supervisorCause: func() error { return context.Cause(ctx) },
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       tc.phase,
						HeartbeatAt: tc.heartbeatAt,
					},
				},
			}
			if tc.phase == "completed" {
				e.workers = []func(context.Context) error{func(context.Context) error { return nil }}
			}

			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() error = %v", err)
			}
			if state.Override != tc.wantOverride {
				t.Fatalf("ClaimState().Override = %d, want %d", state.Override, tc.wantOverride)
			}
			canceled := ctx.Err() != nil
			if canceled != tc.wantCanceled {
				t.Fatalf("canceled = %v (cause=%v), want %v", canceled, context.Cause(ctx), tc.wantCanceled)
			}
			if tc.wantCanceled && !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
				t.Fatalf("cancel cause = %v, want ErrWorkerProcessReap", context.Cause(ctx))
			}
		})
	}
}

func TestObserveRuntimeUpdatesLocalHeartbeatBeforeHubPublishWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC)
	now := t0
	worker := tracker.NativeAttemptWorker{PID: 4242, PGID: 4242, StartedAt: t0}

	origObserve := observeAttemptWorkers
	t.Cleanup(func() { observeAttemptWorkers = origObserve })
	observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
		return []procgroup.Observation{{Alive: true, GroupObserved: true, ChildCount: 0}}, nil
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	supported := true
	workerCopy := worker
	e := &nativeExecution{
		scheduler: &executionAuthority{
			leaseTTL: 90 * time.Minute,
			now:      func() time.Time { return now },
		},
		worker:             &workerCopy,
		cancel:             cancel,
		supervisorCause:    func() error { return context.Cause(ctx) },
		runtimeSupported:   &supported,
		runtimePublishedAt: t0,
		data: tracker.NativeRunData{
			Runtime: &tracker.NativeRuntimeObservation{
				Phase:       "validation",
				HeartbeatAt: t0,
				Phases:      []tracker.NativePhase{{Name: "validation", StartedAt: t0}},
			},
		},
	}

	if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
		Phase:       "validation",
		HeartbeatAt: t0,
	}); err != nil {
		t.Fatalf("initial ObserveRuntime() error = %v", err)
	}
	e.runtimeDirty = false

	now = t0.Add(4 * time.Minute)
	if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
		Phase:       "validation",
		HeartbeatAt: now,
	}); err != nil {
		t.Fatalf("ObserveRuntime() error = %v", err)
	}
	if e.runtimeDirty {
		t.Fatal("expected heartbeat inside leaseTTL/3 window not to mark runtimeDirty for Hub publish")
	}
	if !e.data.Runtime.HeartbeatAt.Equal(now) {
		t.Fatalf("Runtime.HeartbeatAt = %v, want %v", e.data.Runtime.HeartbeatAt, now)
	}

	now = t0.Add(6 * time.Minute)
	state, err := e.ClaimState(t.Context())
	if err != nil {
		t.Fatalf("ClaimState() error = %v", err)
	}
	if state.Override != 1 || ctx.Err() != nil {
		t.Fatalf("live worker waiting on remote check was reaped: override=%d cause=%v", state.Override, context.Cause(ctx))
	}
}

func TestClaimStatePostImplementationFinalizationActivityAndStaleDetection(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	worker := tracker.NativeAttemptWorker{
		PID:       4242,
		PGID:      4242,
		StartedAt: t0,
		StartKey:  "start-4242",
	}

	for _, phase := range []string{"finalizing", "security_audit", "review", "validation"} {
		t.Run(phase, func(t *testing.T) {
			now := t0
			var onObserve func()
			origObserve := observeAttemptWorkers
			t.Cleanup(func() { observeAttemptWorkers = origObserve })
			observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
				if onObserve != nil {
					onObserve()
				}
				return []procgroup.Observation{{Alive: true, GroupObserved: true, ChildCount: 0}}, nil
			}

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			workerCopy := worker
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: 90 * time.Minute,
					now:      func() time.Time { return now },
				},
				worker:             &workerCopy,
				cancel:             cancel,
				supervisorCause:    func() error { return context.Cause(ctx) },
				runtimeSupported:   &supported,
				runtimePublishedAt: t0,
				preparedOutcome:    "succeeded",
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			now = t0.Add(4 * time.Minute)
			if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
				Phase:       phase,
				HeartbeatAt: now,
			}); err != nil {
				t.Fatalf("ObserveRuntime(%q) error = %v", phase, err)
			}
			if e.data.Runtime.Phase != phase || !e.data.Runtime.HeartbeatAt.Equal(now) {
				t.Fatalf("runtime = %+v, want phase=%q heartbeat=%v", e.data.Runtime, phase, now)
			}

			// Active phase observation keeps the worker renewable past the original start window.
			now = t0.Add(8 * time.Minute)
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() during active %s error = %v", phase, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("active %s worker was reaped: override=%d cause=%v", phase, state.Override, context.Cause(ctx))
			}

			now = t0.Add(9 * time.Minute)
			onObserve = func() {
				if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
					Phase:       phase,
					HeartbeatAt: now,
				}); err != nil {
					t.Errorf("ObserveRuntime(%q) during process inspection error = %v", phase, err)
				}
			}
			state, err = e.ClaimState(t.Context())
			onObserve = nil
			if err != nil {
				t.Fatalf("ClaimState() with fresh %s activity during inspection error = %v", phase, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("worker with fresh %s activity during inspection was reaped: override=%d cause=%v", phase, state.Override, context.Cause(ctx))
			}

			// Lease renewal checks alone do not count as activity; silence reaches stale detection.
			now = t0.Add(13 * time.Minute)
			state, err = e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() during pre-expiry %s error = %v", phase, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("active %s worker before expiry was reaped: override=%d cause=%v", phase, state.Override, context.Cause(ctx))
			}

			now = t0.Add(14 * time.Minute)
			state, err = e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() during silent %s error = %v", phase, err)
			}
			if state.Override != -1 {
				t.Fatalf("silent %s worker override = %d, want -1", phase, state.Override)
			}
			if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
				t.Fatalf("silent %s worker cancel cause = %v, want ErrWorkerProcessReap", phase, context.Cause(ctx))
			}
		})
	}
}
