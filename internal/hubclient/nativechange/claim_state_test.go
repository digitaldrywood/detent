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
