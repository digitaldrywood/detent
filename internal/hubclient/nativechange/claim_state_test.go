package nativechange

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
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
			name:        "silent live worker with zero children past 5m stays renewable",
			now:         base.Add(30 * time.Minute),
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
			name:        "reused PID marked stale stops renewal and cancels",
			now:         base.Add(30 * time.Second),
			phase:       "implementation",
			heartbeatAt: base,
			observed: procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				Stale:         true,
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

	validationFinished := t0.Add(8 * time.Minute)
	if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
		Validation: &gate.CommandResult{
			Command:    "make check-landing",
			FinishedAt: validationFinished,
		},
	}); err != nil {
		t.Fatalf("validation ObserveRuntime() error = %v", err)
	}
	if e.data.Runtime.Phase != "validation" {
		t.Fatalf("Runtime.Phase = %q, want %q", e.data.Runtime.Phase, "validation")
	}
	if !e.data.Runtime.HeartbeatAt.Equal(validationFinished) {
		t.Fatalf("Runtime.HeartbeatAt = %v, want %v", e.data.Runtime.HeartbeatAt, validationFinished)
	}
}

func TestClaimStateGhostLeaseRenewalBounds(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	worker := tracker.NativeAttemptWorker{
		PID:       5150,
		PGID:      5150,
		StartedAt: base,
		StartKey:  "start-5150",
	}

	cases := []struct {
		name             string
		leaseTTL         time.Duration
		now              time.Time
		controller       bool
		withWorker       bool
		workerExited     bool
		callWorkerExited bool
		preparedOutcome  string
		outageDeadline   time.Time
		phase            string
		heartbeatAt      time.Time
		opPending        bool
		opStartedAt      time.Time
		observed         *procgroup.Observation
		wantOverride     int
		wantCanceled     bool
		wantErr          error
	}{
		{
			name:            "prepared outcome without controller does not extend the lease",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(9*time.Minute + 59*time.Second),
			preparedOutcome: "succeeded",
			phase:           "implementation",
			heartbeatAt:     base,
			wantOverride:    -1,
			wantErr:         orchestrator.ErrSchedulingClaimAwaitingDelivery,
		},
		{
			name:            "prepared outcome without controller and zero outage deadline past leaseTTL stops renewal",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(10 * time.Minute),
			preparedOutcome: "succeeded",
			phase:           "implementation",
			heartbeatAt:     base,
			wantOverride:    -1,
		},
		{
			name:            "prepared outcome with controller past finalization deadline stops renewal and cancels",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(10 * time.Minute),
			controller:      true,
			preparedOutcome: "succeeded",
			phase:           "implementation",
			heartbeatAt:     base,
			wantOverride:    -1,
			wantCanceled:    true,
		},
		{
			name:            "prepared outcome with controller and hung worker children past leaseTTL stops renewal and cancels",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(10 * time.Minute),
			controller:      true,
			withWorker:      true,
			preparedOutcome: "succeeded",
			phase:           "validation",
			heartbeatAt:     base,
			observed: &procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    1,
			},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:            "prepared outcome with controller and zero worker children past leaseTTL stops renewal and cancels",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(10 * time.Minute),
			controller:      true,
			withWorker:      true,
			preparedOutcome: "succeeded",
			phase:           "validation",
			heartbeatAt:     base,
			observed: &procgroup.Observation{
				GroupObserved: true,
				Alive:         true,
				ProcessCount:  1,
				ChildCount:    0,
			},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:            "prepared outcome with controller within outage deadline stays renewable",
			leaseTTL:        10 * time.Minute,
			now:             base.Add(15 * time.Minute),
			controller:      true,
			preparedOutcome: "succeeded",
			outageDeadline:  base.Add(20 * time.Minute),
			phase:           "implementation",
			heartbeatAt:     base,
			wantOverride:    1,
		},
		{
			name:         "workerExited within exit grace stays renewable",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(29 * time.Second),
			controller:   true,
			withWorker:   true,
			workerExited: true,
			phase:        "implementation",
			heartbeatAt:  base,
			wantOverride: 1,
		},
		{
			name:         "workerExited past exit grace stops renewal and cancels",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(30 * time.Second),
			controller:   true,
			withWorker:   true,
			workerExited: true,
			phase:        "implementation",
			heartbeatAt:  base,
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:         "nil worker with zero heartbeat stays renewable pre-start",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(10 * time.Minute),
			controller:   true,
			phase:        "implementation",
			wantOverride: 1,
		},
		{
			name:         "nil worker with fresh heartbeat stays renewable",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(4*time.Minute + 59*time.Second),
			controller:   true,
			phase:        "implementation",
			heartbeatAt:  base,
			wantOverride: 1,
		},
		{
			name:         "nil worker with stale heartbeat past silent window stops renewal and cancels",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(5 * time.Minute),
			controller:   true,
			phase:        "implementation",
			heartbeatAt:  base,
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:         "fresh OperationPending stays renewable",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(4*time.Minute + 59*time.Second),
			controller:   true,
			phase:        "implementation",
			heartbeatAt:  base.Add(-10 * time.Minute),
			opPending:    true,
			opStartedAt:  base,
			wantOverride: 1,
		},
		{
			name:             "OperationPending cleared by AttemptWorkerExited does not override",
			leaseTTL:         90 * time.Minute,
			now:              base.Add(30 * time.Second),
			controller:       true,
			withWorker:       true,
			callWorkerExited: true,
			phase:            "implementation",
			heartbeatAt:      base,
			opPending:        true,
			opStartedAt:      base,
			wantOverride:     -1,
			wantCanceled:     true,
		},
		{
			name:         "OperationPending past silent window does not override",
			leaseTTL:     90 * time.Minute,
			now:          base.Add(5 * time.Minute),
			controller:   true,
			phase:        "implementation",
			heartbeatAt:  base,
			opPending:    true,
			opStartedAt:  base,
			wantOverride: -1,
			wantCanceled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.observed != nil {
				origObserve := observeAttemptWorkers
				t.Cleanup(func() { observeAttemptWorkers = origObserve })
				obs := *tc.observed
				observeAttemptWorkers = func(ids []procgroup.Identity) ([]procgroup.Observation, error) {
					if len(ids) != 1 || ids[0].PID != int(worker.PID) || ids[0].GroupID != int(worker.PGID) {
						t.Fatalf("unexpected worker identity %+v", ids)
					}
					return []procgroup.Observation{obs}, nil
				}
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: tc.leaseTTL,
					now:      func() time.Time { return tc.now },
				},
				completionOutageDeadline: tc.outageDeadline,
				preparedOutcome:          tc.preparedOutcome,
				workerExited:             tc.workerExited,
				diagnostic: runnerauth.DiagnosticAttempt{
					OperationPending:   tc.opPending,
					OperationStartedAt: tc.opStartedAt,
				},
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       tc.phase,
						HeartbeatAt: tc.heartbeatAt,
					},
				},
			}
			if tc.withWorker {
				workerCopy := worker
				e.worker = &workerCopy
			}
			if tc.controller {
				e.cancel = cancel
				e.supervisorCause = func() error { return context.Cause(ctx) }
			}
			if tc.callWorkerExited {
				e.AttemptWorkerExited(worker)
				e.diagnosticMu.Lock()
				stillPending := e.diagnostic.OperationPending
				e.diagnosticMu.Unlock()
				if stillPending {
					t.Fatal("AttemptWorkerExited() did not clear OperationPending")
				}
			}

			state, err := e.ClaimState(t.Context())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ClaimState() error = %v, want %v", err, tc.wantErr)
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

func TestClaimStateLiveReviewHonorsExitAndDeadline(t *testing.T) {
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	worker := tracker.NativeAttemptWorker{
		PID:       6161,
		PGID:      6161,
		StartedAt: base,
		StartKey:  "start-6161",
	}
	cases := []struct {
		name         string
		now          time.Time
		workerExited bool
		opPending    bool
		opStartedAt  time.Time
		observed     procgroup.Observation
		wantOverride int
		wantCanceled bool
	}{
		{
			name:         "live review owner within deadline stays renewable",
			now:          base.Add(5 * time.Minute),
			observed:     procgroup.Observation{GroupObserved: true, Alive: true, ProcessCount: 1},
			wantOverride: 1,
		},
		{
			name:         "exited review owner before reviewDone closes stops renewal and cancels",
			now:          base.Add(30 * time.Second),
			workerExited: true,
			observed:     procgroup.Observation{GroupObserved: true, Alive: true, ProcessCount: 1},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:         "live review past finalization deadline stops renewal and cancels",
			now:          base.Add(10 * time.Minute),
			observed:     procgroup.Observation{GroupObserved: true, Alive: true, ProcessCount: 1},
			wantOverride: -1,
			wantCanceled: true,
		},
		{
			name:         "live review past finalization deadline with pending operation stops renewal and cancels",
			now:          base.Add(10 * time.Minute),
			opPending:    true,
			opStartedAt:  base.Add(9 * time.Minute),
			observed:     procgroup.Observation{GroupObserved: true, Alive: true, ProcessCount: 1},
			wantOverride: -1,
			wantCanceled: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origObserve := observeAttemptWorkers
			t.Cleanup(func() { observeAttemptWorkers = origObserve })
			observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
				return []procgroup.Observation{tc.observed}, nil
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			reviewDone := make(chan struct{})
			workerCopy := worker
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: 10 * time.Minute,
					now:      func() time.Time { return tc.now },
				},
				worker:          &workerCopy,
				workerExited:    tc.workerExited,
				cancel:          cancel,
				supervisorCause: func() error { return context.Cause(ctx) },
				reviewDone:      reviewDone,
				settled:         true,
				change:          &runner.NativeChange{ChangeID: "chg_1", VersionID: "ver_1"},
				diagnostic: runnerauth.DiagnosticAttempt{
					OperationPending:   tc.opPending,
					OperationStartedAt: tc.opStartedAt,
				},
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       "review",
						HeartbeatAt: base,
					},
				},
			}
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() error = %v", err)
			}
			if state.Override != tc.wantOverride {
				t.Fatalf("ClaimState().Override = %d, want %d", state.Override, tc.wantOverride)
			}
			if canceled := ctx.Err() != nil; canceled != tc.wantCanceled {
				t.Fatalf("canceled = %v (cause=%v), want %v", canceled, context.Cause(ctx), tc.wantCanceled)
			}
		})
	}

	t.Run("live review past finalization deadline with busy execution mutex stops renewal and cancels", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		reviewDone := make(chan struct{})
		workerCopy := worker
		e := &nativeExecution{
			scheduler: &executionAuthority{
				leaseTTL: 10 * time.Minute,
				now:      func() time.Time { return base.Add(10 * time.Minute) },
			},
			worker:          &workerCopy,
			cancel:          cancel,
			supervisorCause: func() error { return context.Cause(ctx) },
			reviewDone:      reviewDone,
			settled:         true,
			change:          &runner.NativeChange{ChangeID: "chg_1", VersionID: "ver_1"},
			diagnostic: runnerauth.DiagnosticAttempt{
				OperationPending:   true,
				OperationStartedAt: base.Add(9 * time.Minute),
			},
			data: tracker.NativeRunData{
				Runtime: &tracker.NativeRuntimeObservation{
					Phase:       "review",
					HeartbeatAt: base,
				},
			},
		}
		e.mu.Lock()
		e.syncDeadlineSnapshotLocked()
		defer e.mu.Unlock()
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() error = %v", err)
		}
		if state.Override != -1 {
			t.Fatalf("ClaimState().Override = %d, want -1", state.Override)
		}
		if ctx.Err() == nil {
			t.Fatal("expected execution to be canceled when finalization deadline expired under busy mutex")
		}
	})

	t.Run("live review with expired outage deadline and review-phase runtime stops renewal and cancels", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		reviewDone := make(chan struct{})
		workerCopy := worker
		e := &nativeExecution{
			scheduler: &executionAuthority{
				leaseTTL: 10 * time.Minute,
				now:      func() time.Time { return base.Add(12 * time.Minute) },
			},
			worker:                   &workerCopy,
			cancel:                   cancel,
			supervisorCause:          func() error { return context.Cause(ctx) },
			reviewDone:               reviewDone,
			settled:                  true,
			change:                   &runner.NativeChange{ChangeID: "chg_1", VersionID: "ver_1"},
			completionOutageDeadline: base.Add(10 * time.Minute),
			data: tracker.NativeRunData{
				Runtime: &tracker.NativeRuntimeObservation{
					Phase:       "review",
					HeartbeatAt: base.Add(11 * time.Minute),
				},
			},
		}
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() error = %v", err)
		}
		if state.Override != -1 {
			t.Fatalf("ClaimState().Override = %d, want -1", state.Override)
		}
		if ctx.Err() == nil {
			t.Fatal("expected execution to be canceled when outage deadline expired during live review")
		}
	})

	t.Run("recovered execution busy first poll stops renewal and cancels when expired", func(t *testing.T) {
		h := newNativeChangeHub(t)
		issue := h.createInProgress(t, "Recovered busy first poll")
		h.claim(t, issue.ID)
		e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		now := time.Now().UTC()
		fixtureSetNow(h.scheduler, now)
		e1.mu.Lock()
		e1.settled = true
		e1.change = &runner.NativeChange{ChangeID: "chg_1", VersionID: "ver_1"}
		e1.preparedOutcome = "succeeded"
		e1.data.Runtime = &tracker.NativeRuntimeObservation{
			Phase:       "completed",
			HeartbeatAt: now.Add(-10 * time.Minute),
		}
		view := executioncontract.ExecutionClaim{
			Source:   e1.claim.source,
			Lease:    e1.claim.lease,
			Recovery: e1.claim.recovery,
			Deadline: e1.claim.deadline,
		}
		e1.mu.Unlock()
		state := e1.CompletionSnapshot()
		recovered, err := NewRecoveredExecution(h.scheduler, t.Context(), view, state)
		if err != nil {
			t.Fatalf("NewRecoveredExecution failed: %v", err)
		}
		e2 := recovered.(*nativeExecution)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		e2.cancelMu.Lock()
		e2.cancel = cancel
		e2.supervisorCause = func() error { return context.Cause(ctx) }
		e2.cancelMu.Unlock()
		e2.HostOperation("workspace.finalize_native_work", now.Add(-10*time.Second), nil, true)
		e2.mu.Lock()
		defer e2.mu.Unlock()
		got, err := e2.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() error = %v", err)
		}
		if got.Override != -1 {
			t.Fatalf("ClaimState().Override = %d, want -1", got.Override)
		}
		if ctx.Err() == nil {
			t.Fatal("expected recovered execution to be canceled on busy first poll past finalization deadline")
		}
	})

	t.Run("prepared outcome with completed heartbeat and pending operation past deadline stops renewal and cancels", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		workerCopy := worker
		e := &nativeExecution{
			scheduler: &executionAuthority{
				leaseTTL: 10 * time.Minute,
				now:      func() time.Time { return base.Add(10 * time.Minute) },
			},
			worker:          &workerCopy,
			cancel:          cancel,
			supervisorCause: func() error { return context.Cause(ctx) },
			preparedOutcome: "succeeded",
			pending:         &tracker.NativeRunEvent{Type: "run.finished"},
			diagnostic: runnerauth.DiagnosticAttempt{
				OperationPending:   true,
				OperationStartedAt: base.Add(9 * time.Minute),
			},
			data: tracker.NativeRunData{
				Runtime: &tracker.NativeRuntimeObservation{
					Phase:       "completed",
					HeartbeatAt: base,
				},
			},
		}
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() error = %v", err)
		}
		if state.Override != -1 {
			t.Fatalf("ClaimState().Override = %d, want -1", state.Override)
		}
		if ctx.Err() == nil {
			t.Fatal("expected execution to be canceled when ordinary finalization deadline expired despite pending operation")
		}
	})

	t.Run("recovered execution without runtime heartbeat preserves expired outage deadline despite valid lease", func(t *testing.T) {
		h := newNativeChangeHub(t)
		issue := h.createInProgress(t, "Recovered outage deadline without heartbeat")
		h.claim(t, issue.ID)
		e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		now := time.Now().UTC()
		fixtureSetNow(h.scheduler, now)
		e1.mu.Lock()
		e1.preparedOutcome = "succeeded"
		e1.preparedAt = now.Add(-5 * time.Minute)
		e1.completionOutageDeadline = now.Add(-time.Minute)
		e1.data.Runtime = nil
		view := executioncontract.ExecutionClaim{
			Source:   e1.claim.source,
			Lease:    e1.claim.lease,
			Recovery: e1.claim.recovery,
			Deadline: now.Add(90 * time.Second),
		}
		view.Lease.ExpiresAt = now.Add(90 * time.Second)
		e1.mu.Unlock()
		state := e1.CompletionSnapshot()
		recovered, err := NewRecoveredExecution(h.scheduler, t.Context(), view, state)
		if err != nil {
			t.Fatalf("NewRecoveredExecution failed: %v", err)
		}
		e2 := recovered.(*nativeExecution)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		e2.cancelMu.Lock()
		e2.cancel = cancel
		e2.supervisorCause = func() error { return context.Cause(ctx) }
		e2.cancelMu.Unlock()
		e2.mu.Lock()
		defer e2.mu.Unlock()
		got, err := e2.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() error = %v", err)
		}
		if got.Override != -1 {
			t.Fatalf("ClaimState().Override = %d, want -1", got.Override)
		}
		if ctx.Err() == nil {
			t.Fatal("expected recovered execution to cancel against persisted outage deadline despite valid lease")
		}
	})
}

func TestClaimStatePostImplementationFinalizationActivityAndStaleDetection(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	worker := tracker.NativeAttemptWorker{
		PID:       4242,
		PGID:      4242,
		StartedAt: t0,
		StartKey:  "start-4242",
	}

	for _, tc := range []struct {
		name            string
		phase           string
		cacheWaitPhase  string
		openHandoff     bool
		preparedOutcome string
		hostOperation   bool
		holdLock        bool
	}{
		{name: "finalizing", phase: "finalizing", preparedOutcome: "succeeded"},
		{name: "finalizing_before_prepare_finish", phase: "finalizing", hostOperation: true},
		{name: "finalizing_before_prepare_finish_contended", phase: "finalizing", hostOperation: true, holdLock: true},
		{name: "security_audit", phase: "security_audit", preparedOutcome: "succeeded"},
		{name: "security_audit_landing", phase: "security_audit"},
		{name: "security_audit_landing_contended", phase: "security_audit", holdLock: true},
		{name: "security_audit_landing_cache_wait", phase: "security_audit", cacheWaitPhase: "waiting_cache_consumers"},
		{name: "security_audit_landing_cache_wait_contended", phase: "security_audit", cacheWaitPhase: "waiting_cache_consumers", holdLock: true},
		{name: "security_audit_landing_cache_admission", phase: "security_audit", cacheWaitPhase: "waiting_cache_admission"},
		{name: "review", phase: "review", preparedOutcome: "succeeded"},
		{name: "review_standalone", phase: "review"},
		{name: "review_open_handoff", phase: "review", openHandoff: true},
		{name: "validation", phase: "validation", preparedOutcome: "succeeded"},
		{name: "validation_standalone", phase: "validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := tc.phase
			now := t0
			origObserve := observeAttemptWorkers
			t.Cleanup(func() { observeAttemptWorkers = origObserve })
			observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
				return []procgroup.Observation{{Alive: true, GroupObserved: true, ProcessCount: 1, ChildCount: 0}}, nil
			}

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			workerCopy := worker
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: 10 * time.Minute,
					now:      func() time.Time { return now },
				},
				worker:             &workerCopy,
				cancel:             cancel,
				supervisorCause:    func() error { return context.Cause(ctx) },
				runtimeSupported:   &supported,
				runtimePublishedAt: t0,
				preparedOutcome:    tc.preparedOutcome,
				data: tracker.NativeRunData{
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}
			if tc.openHandoff {
				reviewDone := make(chan struct{})
				t.Cleanup(func() { close(reviewDone) })
				e.settled = true
				e.change = &runner.NativeChange{VersionID: "version_1"}
				e.BindReviewHandoff(reviewDone)
			}

			now = t0.Add(4 * time.Minute)
			if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
				Phase:       phase,
				HeartbeatAt: now,
			}); err != nil {
				t.Fatalf("ObserveRuntime(%q) error = %v", phase, err)
			}
			wantPhase := phase
			if tc.cacheWaitPhase != "" {
				if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{
					Phase:       tc.cacheWaitPhase,
					HeartbeatAt: now,
				}); err != nil {
					t.Fatalf("ObserveRuntime(%q) error = %v", tc.cacheWaitPhase, err)
				}
				wantPhase = tc.cacheWaitPhase
			}
			if e.data.Runtime.Phase != wantPhase || !e.data.Runtime.HeartbeatAt.Equal(now) {
				t.Fatalf("runtime = %+v, want phase=%q heartbeat=%v", e.data.Runtime, wantPhase, now)
			}
			if tc.hostOperation {
				e.HostOperation("workspace.finalize_native_work", now, nil, true)
			}
			if tc.holdLock {
				e.mu.Lock()
				t.Cleanup(func() { e.mu.Unlock() })
			}

			// Active phase observation keeps the worker renewable past the original implementation deadline.
			now = t0.Add(11 * time.Minute)
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() during active %s error = %v", phase, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("active %s worker was reaped: override=%d cause=%v", phase, state.Override, context.Cause(ctx))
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

type silentReviewWorkspace struct {
	info               workspace.Info
	headSHA            string
	onRunReviewCommand func(ctx context.Context, command string) (gate.CommandResult, error)
	onRunBaseCommand   func(ctx context.Context, base, command string) (gate.CommandResult, error)
}

func (w *silentReviewWorkspace) Create(context.Context, workspace.Issue) (workspace.Info, error) {
	return w.info, nil
}
func (*silentReviewWorkspace) Cleanup(context.Context, string) error { return nil }
func (*silentReviewWorkspace) BeforeRun(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}
func (*silentReviewWorkspace) AfterRun(context.Context, workspace.Info, workspace.Issue) {}
func (*silentReviewWorkspace) DiffStat(context.Context, workspace.Info, workspace.Issue) (workspace.DiffStat, error) {
	return workspace.DiffStat{}, nil
}
func (*silentReviewWorkspace) PreserveIssue(context.Context, workspace.Issue) (workspace.Preservation, error) {
	return workspace.Preservation{Preserved: true}, nil
}
func (w *silentReviewWorkspace) Head(context.Context, workspace.Info, workspace.Issue) (string, error) {
	return w.headSHA, nil
}
func (*silentReviewWorkspace) VerifyReviewTree(context.Context, workspace.Info, workspace.Issue) error {
	return nil
}
func (w *silentReviewWorkspace) FinalizeNativeWork(context.Context, workspace.Info, workspace.Issue, string) (string, error) {
	return strings.Repeat("a", 40), nil
}
func (w *silentReviewWorkspace) RunReviewCommand(ctx context.Context, _ workspace.Info, _ workspace.Issue, command string) (gate.CommandResult, error) {
	if w.onRunReviewCommand != nil {
		return w.onRunReviewCommand(ctx, command)
	}
	return gate.CommandResult{Command: command, HeadSHA: w.headSHA, TreeSHA: strings.Repeat("c", 40)}, nil
}
func (w *silentReviewWorkspace) RunBaseCommand(ctx context.Context, _ workspace.Info, _ workspace.Issue, base, command string) (gate.CommandResult, error) {
	if w.onRunBaseCommand != nil {
		return w.onRunBaseCommand(ctx, base, command)
	}
	return gate.CommandResult{Command: command, HeadSHA: base, ExitCode: 1}, nil
}

type silentReviewExecution struct {
	exec            *nativeExecution
	headSHA         string
	validator       bool
	securityAudit   bool
	onPrepareFinish func(context.Context, string) error
}

func (e *silentReviewExecution) ObserveRuntime(ctx context.Context, observation tracker.NativeRuntimeObservation) error {
	return e.exec.ObserveRuntime(ctx, observation)
}
func (*silentReviewExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	return ctx, func() {}, nil
}
func (*silentReviewExecution) Validate(context.Context) error { return nil }
func (*silentReviewExecution) Start(context.Context, tracker.NativeExecutionIdentity) error {
	return nil
}
func (*silentReviewExecution) Checkpoint(context.Context, tracker.NativeCheckpoint) error {
	return nil
}
func (*silentReviewExecution) Finish(context.Context, string) error { return nil }
func (*silentReviewExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{
		Issue: tracker.NativeIssue{
			NativeReference: tracker.NativeReference{ProjectID: "prj_example"},
		},
	}
}
func (e *silentReviewExecution) PrepareFinish(ctx context.Context, outcome, _ string, _ *tracker.NativeTerminalFailure) error {
	if e.onPrepareFinish != nil {
		if err := e.onPrepareFinish(ctx, outcome); err != nil {
			return err
		}
	}
	e.exec.mu.Lock()
	e.exec.preparedOutcome = outcome
	if e.exec.scheduler != nil && e.exec.scheduler.now != nil {
		e.exec.preparedAt = e.exec.scheduler.now()
	}
	e.exec.syncDeadlineSnapshotLocked()
	e.exec.mu.Unlock()
	return nil
}
func (*silentReviewExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}
func (e *silentReviewExecution) ReviewVersion(context.Context) (runner.NativeValidation, error) {
	patch := "diff --git a/example.go b/example.go\n"
	sum := sha256.Sum256([]byte(patch))
	digest := hex.EncodeToString(sum[:])
	return runner.NativeValidation{
		Version: &tracker.ChangeVersion{
			ChangeVersionInput: tracker.ChangeVersionInput{
				HeadSHA:    e.headSHA,
				BaseSHA:    strings.Repeat("a", 40),
				Repository: "owner/repository",
				Source: &tracker.ChangeSource{
					DiffSHA256: digest,
				},
			},
			ID:       "version_1",
			ChangeID: "change_1",
			Policy: policy.Descriptor{
				Gates: policy.Gates{
					AutomatedReview: gate.AutomatedReviewRequired,
					Validator:       e.validator,
					SecurityAudit:   e.securityAudit,
				},
			},
		},
		Diff: &connector.ValidationDiff{
			HeadSHA:    e.headSHA,
			BaseSHA:    strings.Repeat("a", 40),
			Repository: "owner/repository",
			Files:      []string{"example.go"},
			Patch:      patch,
			Digest:     digest,
		},
	}, nil
}
func (e *silentReviewExecution) ValidatorVersion(ctx context.Context) (runner.NativeValidation, error) {
	return e.ReviewVersion(ctx)
}
func (e *silentReviewExecution) SecurityAuditVersion(ctx context.Context) (runner.NativeValidation, error) {
	return e.ReviewVersion(ctx)
}
func (*silentReviewExecution) RecordReview(context.Context, gate.ValidatorResult) error { return nil }
func (*silentReviewExecution) RecordValidator(context.Context, gate.ValidatorResult) error {
	return nil
}
func (*silentReviewExecution) RecordSecurityAudit(context.Context, tracker.SecurityAuditReview) error {
	return nil
}
func (*silentReviewExecution) RecordSourceValidation(context.Context, gate.CommandResult) error {
	return nil
}

type silentReviewAgent struct {
	turns              int
	started            chan struct{}
	activityDelay      time.Duration
	activitySent       chan struct{}
	completeWith       string
	holdImplementation bool
}

func (a *silentReviewAgent) RunTurn(ctx context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	a.turns++
	if !req.ReadOnly && !a.holdImplementation {
		if onUpdate != nil {
			_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"})
			_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"})
		}
		return runner.AgentTurnResult{ThreadID: "impl-thread", SessionID: "impl-session", TurnID: "impl-turn"}, nil
	}
	close(a.started)
	if a.activityDelay > 0 {
		timer := time.NewTimer(a.activityDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return runner.AgentTurnResult{}, ctx.Err()
		case <-timer.C:
			if onUpdate != nil {
				if a.completeWith != "" {
					if err := onUpdate(runner.AgentUpdate{
						Type:          runner.AgentUpdateProcessStarted,
						WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: time.Now().UTC()},
					}); err != nil {
						return runner.AgentTurnResult{}, err
					}
					if err := onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: a.completeWith}); err != nil {
						return runner.AgentTurnResult{}, err
					}
					if err := onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"}); err != nil {
						return runner.AgentTurnResult{}, err
					}
				} else if err := onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "reviewing"}); err != nil {
					return runner.AgentTurnResult{}, err
				}
			}
			close(a.activitySent)
		}
	}
	if a.completeWith != "" {
		return runner.AgentTurnResult{ThreadID: "review-thread", SessionID: "review-session", TurnID: "review-turn"}, nil
	}
	<-ctx.Done()
	return runner.AgentTurnResult{}, ctx.Err()
}

func TestClaimStateSilentReviewerExpiresAfterLastActivity(t *testing.T) {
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
			started:       make(chan struct{}),
			activityDelay: 2 * time.Minute,
			activitySent:  make(chan struct{}),
		}
		ws := &silentReviewWorkspace{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}, headSHA: headSHA}
		r, err := runner.NewRunner(runner.Dependencies{
			ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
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
					Description: "## Acceptance criteria\n- Verify silent review expiration",
				},
				NativeReviewContinuation: &runner.NativeReviewContinuation{
					Source:       tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
					FinalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
				},
			})
			runDone <- runErr
		}()

		t.Cleanup(func() {
			cancel(errors.New("test cleanup"))
		})

		select {
		case <-agent.started:
		case err := <-runDone:
			t.Fatalf("r.Run exited before reviewer turn started: %v", err)
		}
		select {
		case <-agent.activitySent:
		case err := <-runDone:
			t.Fatalf("r.Run exited before reviewer activity was emitted: %v", err)
		}
		synctest.Wait()

		e.mu.Lock()
		lastActivity := e.data.Runtime.HeartbeatAt
		phase := e.data.Runtime.Phase
		e.mu.Unlock()
		if phase != "review" {
			t.Fatalf("phase after activity = %q, want %q", phase, "review")
		}
		if !lastActivity.Equal(t0.Add(2 * time.Minute)) {
			t.Fatalf("lastActivity = %v, want %v", lastActivity, t0.Add(2*time.Minute))
		}

		for minute := 1; minute < int(leaseTTL/time.Minute); minute++ {
			time.Sleep(time.Minute)
			synctest.Wait()
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() at +%dm error = %v", minute, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("ClaimState() at +%dm reaped early: override=%d cause=%v", minute, state.Override, context.Cause(ctx))
			}
			e.mu.Lock()
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if !gotHeartbeat.Equal(lastActivity) {
				t.Fatalf("timer tick at +%dm moved HeartbeatAt to %v, want preserved %v", minute, gotHeartbeat, lastActivity)
			}
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() at TTL expiry error = %v", err)
		}
		if state.Override != -1 {
			t.Fatalf("silent reviewer override at TTL expiry = %d, want -1", state.Override)
		}
		if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
			t.Fatalf("silent reviewer cancel cause = %v, want ErrWorkerProcessReap", context.Cause(ctx))
		}

		<-runDone
	})

	t.Run("blocked_cleanup_reports_finalizing_and_stays_alive_while_worker_lives", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			automatedReview string
			validatorOn     bool
			securityAuditOn bool
			implementation  bool
			completeWith    string
		}{
			{
				name:            "review_cleanup",
				automatedReview: gate.AutomatedReviewRequired,
				completeWith:    `{"verdict":"pass","score":1.0,"summary":"passed","criteria_evidence":[]}`,
			},
			{
				name:            "validation_cleanup",
				automatedReview: gate.AutomatedReviewOff,
				validatorOn:     true,
				completeWith:    `{"verdict":"pass","score":1.0,"summary":"passed","criteria_evidence":[]}`,
			},
			{
				name:            "security_audit_cleanup",
				automatedReview: gate.AutomatedReviewOff,
				securityAuditOn: true,
				completeWith:    `{"verdict":"pass","summary":"No findings","findings":[]}`,
			},
			{
				name:            "implementation_cleanup",
				automatedReview: gate.AutomatedReviewOff,
				implementation:  true,
				completeWith:    "Implementation complete.",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					t0 := time.Now().UTC()
					const leaseTTL = 10 * time.Minute
					headSHA := strings.Repeat("b", 40)

					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)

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
						settled:            !tc.implementation,
						change:             &runner.NativeChange{VersionID: "version_1"},
						data: tracker.NativeRunData{
							Runtime: &tracker.NativeRuntimeObservation{
								Phase:       "implementation",
								HeartbeatAt: t0,
								Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
							},
						},
					}
					if !tc.implementation {
						e.BindReviewHandoff(reviewDone)
					}

					reapStarted := make(chan struct{})
					var reapStartOnce sync.Once
					markReapStarted := func() {
						reapStartOnce.Do(func() { close(reapStarted) })
					}
					releaseReap := make(chan struct{})
					var releaseOnce sync.Once
					unblockReap := func() {
						releaseOnce.Do(func() { close(releaseReap) })
					}

					agent := &silentReviewAgent{
						started:            make(chan struct{}),
						activityDelay:      2 * time.Minute,
						activitySent:       make(chan struct{}),
						completeWith:       tc.completeWith,
						holdImplementation: tc.implementation,
					}
					ws := &silentReviewWorkspace{info: workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"}, headSHA: headSHA}
					deps := runner.Dependencies{
						ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
						ReapWorkspaceProcesses: func(context.Context, string, time.Duration) (int, error) {
							markReapStarted()
							<-releaseReap
							return 0, nil
						},
						Workflow: config.Workflow{
							Config: config.Config{
								Agent: config.Agent{
									MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
								},
								Gate: gate.Config{
									AutomatedReview: tc.automatedReview,
									Validator:       gate.ValidatorConfig{Enabled: tc.validatorOn},
									SecurityAudit:   gate.SecurityAuditConfig{Enabled: tc.securityAuditOn},
								},
							},
							Prompt: "Review the native change",
						},
						Workspace:    ws,
						AgentBackend: agent,
					}
					if tc.securityAuditOn {
						deps.Store = &workerProcessSessionStore{}
						deps.SecurityAuditRoot = t.TempDir()
						deps.ReapWorkerProcess = func(context.Context, procgroup.Identity, time.Duration) (procgroup.TerminationOutcome, error) {
							markReapStarted()
							<-releaseReap
							return procgroup.TerminationOutcomeAlreadyExited, nil
						}
					}
					r, err := runner.NewRunner(deps)
					if err != nil {
						t.Fatalf("NewRunner() error = %v", err)
					}

					exec := &silentReviewExecution{
						exec:          e,
						headSHA:       headSHA,
						validator:     tc.validatorOn,
						securityAudit: tc.securityAuditOn,
					}
					runReq := runner.RunRequest{
						Execution: exec,
						Mode:      runner.RunModeImplement,
						Issue: connector.Issue{
							ID:          "wi_example",
							Identifier:  "prj_example#1",
							State:       "In Progress",
							Description: "## Acceptance criteria\n- Verify blocked cleanup phase and expiry",
						},
					}
					if !tc.implementation {
						runReq.NativeReviewContinuation = &runner.NativeReviewContinuation{
							Source:       tracker.NativeChangeReference{ChangeID: "change_1", VersionID: "version_1", HeadSHA: headSHA},
							FinalMessage: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```",
						}
					}
					runDone := make(chan error, 1)
					runExited := false
					go func() {
						_, runErr := r.Run(ctx, runReq)
						runDone <- runErr
					}()

					defer func() {
						unblockReap()
						cancel(errors.New("test cleanup"))
						if !runExited {
							<-runDone
						}
					}()

					select {
					case <-reapStarted:
					case err := <-runDone:
						runExited = true
						t.Fatalf("r.Run exited before worker reap started: %v", err)
					}
					synctest.Wait()

					e.mu.Lock()
					handoffAt := e.data.Runtime.HeartbeatAt
					phase := e.data.Runtime.Phase
					e.mu.Unlock()
					if phase != "finalizing" {
						t.Fatalf("phase during blocked %s = %q, want %q", tc.name, phase, "finalizing")
					}
					if !handoffAt.Equal(t0.Add(2 * time.Minute)) {
						t.Fatalf("handoff HeartbeatAt = %v, want %v", handoffAt, t0.Add(2*time.Minute))
					}

					for minute := 1; minute <= int(leaseTTL/time.Minute)+2; minute++ {
						time.Sleep(time.Minute)
						synctest.Wait()
						state, err := e.ClaimState(t.Context())
						if err != nil {
							t.Fatalf("ClaimState() at +%dm error = %v", minute, err)
						}
						if state.Override != 1 || ctx.Err() != nil {
							t.Fatalf("ClaimState() at +%dm canceled live blocked %s: override=%d cause=%v", minute, tc.name, state.Override, context.Cause(ctx))
						}
						e.mu.Lock()
						gotPhase := e.data.Runtime.Phase
						gotHeartbeat := e.data.Runtime.HeartbeatAt
						e.mu.Unlock()
						if gotPhase != "finalizing" {
							t.Fatalf("phase at +%dm = %q, want %q", minute, gotPhase, "finalizing")
						}
						if !gotHeartbeat.After(handoffAt) {
							t.Fatalf("timer tick at +%dm did not advance HeartbeatAt past %v: got %v", minute, handoffAt, gotHeartbeat)
						}
					}

					unblockReap()
				})
			})
		}
	})
}

type activitySessionStore struct{}

func (*activitySessionStore) StartSession(context.Context, store.SessionStart) (int64, error) {
	return 1, nil
}
func (*activitySessionStore) FinishSession(context.Context, int64, store.SessionFinish) error {
	return nil
}

type workerProcessSessionStore struct {
	activitySessionStore
	mu        sync.Mutex
	processes []store.WorkerProcess
}

func (s *workerProcessSessionStore) UpdateSessionWorkerProcess(_ context.Context, sessionID int64, reg store.WorkerProcessRegistration) error {
	if reg.PID <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.processes = append(s.processes, store.WorkerProcess{
		SessionID:             sessionID,
		WorkerProcessIdentity: reg.WorkerProcessIdentity,
	})
	return nil
}

func (s *workerProcessSessionStore) ListActiveWorkerProcesses(context.Context) ([]store.WorkerProcess, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.WorkerProcess(nil), s.processes...), nil
}

func (s *workerProcessSessionStore) MarkSessionWorkerProcessReaped(context.Context, int64, store.WorkerProcessReap) error {
	return nil
}
func (*activitySessionStore) RecordUsageEvent(context.Context, store.UsageEvent) (int64, error) {
	return 1, nil
}
func (*activitySessionStore) SaveWorkflowActivityProfile(context.Context, int64, store.WorkflowPhaseEvent, workflowmetrics.ActivityProfile) (int64, error) {
	return 1, nil
}

func TestClaimStateFinalizationLocalGateOutputAndSilence(t *testing.T) {
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	origObserve := observeAttemptWorkers
	t.Cleanup(func() { observeAttemptWorkers = origObserve })
	observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
		return []procgroup.Observation{{Alive: true, GroupObserved: true, ProcessCount: 1, ChildCount: 1}}, nil
	}

	t.Run("output_across_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			emit := make(chan struct{}, 1)
			finishGate := make(chan struct{})
			ws := &silentReviewWorkspace{
				info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
				headSHA: headSHA,
				onRunReviewCommand: func(cmdCtx context.Context, command string) (gate.CommandResult, error) {
					observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
					if observe == nil {
						return gate.CommandResult{}, errors.New("missing command output activity observer")
					}
					close(gateStarted)
					for {
						select {
						case <-cmdCtx.Done():
							return gate.CommandResult{}, cmdCtx.Err()
						case <-emit:
							for range 20 {
								observe()
							}
						case <-finishGate:
							return gate.CommandResult{Command: command, HeadSHA: headSHA, TreeSHA: strings.Repeat("c", 40)}, nil
						}
					}
				},
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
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
						Description: "## Acceptance criteria\n- Verify local gate output activity",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			for _, step := range []time.Duration{4 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
				time.Sleep(step)
				synctest.Wait()
				emit <- struct{}{}
				synctest.Wait()
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState() error = %v", err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("active local gate with output expired at %v: override=%d cause=%v", time.Now().UTC().Sub(t0), state.Override, context.Cause(ctx))
				}
				e.mu.Lock()
				gotPhase := e.data.Runtime.Phase
				gotHeartbeat := e.data.Runtime.HeartbeatAt
				e.mu.Unlock()
				if gotPhase != "finalizing" {
					t.Fatalf("phase during active local gate = %q, want %q", gotPhase, "finalizing")
				}
				if !gotHeartbeat.Equal(time.Now().UTC()) {
					t.Fatalf("HeartbeatAt after output = %v, want %v", gotHeartbeat, time.Now().UTC())
				}
			}

			close(finishGate)
			synctest.Wait()
			if err := <-runDone; err != nil {
				t.Fatalf("r.Run() error after active local gate = %v", err)
			}
		})
	})

	t.Run("silent_local_gate_survives_multiple_lease_ttls", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			emit := make(chan struct{}, 1)
			ws := &silentReviewWorkspace{
				info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
				headSHA: headSHA,
				onRunReviewCommand: func(cmdCtx context.Context, _ string) (gate.CommandResult, error) {
					observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
					if observe == nil {
						return gate.CommandResult{}, errors.New("missing command output activity observer")
					}
					close(gateStarted)
					select {
					case <-cmdCtx.Done():
						return gate.CommandResult{}, cmdCtx.Err()
					case <-emit:
						observe()
					}
					<-cmdCtx.Done()
					return gate.CommandResult{}, cmdCtx.Err()
				},
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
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
						Description: "## Acceptance criteria\n- Verify silent local gate expires",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			time.Sleep(2 * time.Minute)
			synctest.Wait()
			emit <- struct{}{}
			synctest.Wait()
			lastActivity := t0.Add(2 * time.Minute)

			for minute := 1; minute <= 2*int(leaseTTL/time.Minute)+2; minute++ {
				time.Sleep(time.Minute)
				synctest.Wait()
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState() at +%dm error = %v", minute, err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("ClaimState() at +%dm canceled live silent local gate: override=%d cause=%v", minute, state.Override, context.Cause(ctx))
				}
				e.mu.Lock()
				gotPhase := e.data.Runtime.Phase
				gotHeartbeat := e.data.Runtime.HeartbeatAt
				e.mu.Unlock()
				if gotPhase != "finalizing" {
					t.Fatalf("phase at +%dm = %q, want %q", minute, gotPhase, "finalizing")
				}
				if !gotHeartbeat.After(lastActivity) {
					t.Fatalf("timer tick at +%dm did not advance HeartbeatAt past %v: got %v", minute, lastActivity, gotHeartbeat)
				}
			}

			cancel(errors.New("test complete"))
			<-runDone
		})
	})

	t.Run("silent_prepare_finish_source_capture_renews_past_lease_ttl", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			baseSHA := strings.Repeat("a", 40)
			headSHA := strings.Repeat("b", 40)
			bundle := []byte("# v2 git bundle\n" + headSHA + " HEAD\n\nPACK\x00\x00\x00\x02\x00\x00\x00\x00")
			diffDigest := tracker.ChangeSourceDigest([]byte("diff --git a/a.go b/a.go\n"))
			validCapture := tracker.ChangeSourceCapture{
				Source: tracker.ChangeSource{
					Format:       "git-bundle",
					BaseSHA:      baseSHA,
					HeadSHA:      headSHA,
					Bytes:        int64(len(bundle)),
					BundleSHA256: tracker.ChangeSourceDigest(bundle),
					DiffSHA256:   diffDigest,
				},
				Bundle: bundle,
			}
			validDiff := tracker.AttemptDiffRequest{
				CommitBound: true,
				BaseSHA:     baseSHA,
				HeadSHA:     headSHA,
				Files:       []tracker.AttemptDiffFile{{Path: "a.go", Status: "modified"}},
			}

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
			}
			e := &nativeExecution{
				scheduler: &executionAuthority{
					leaseTTL: leaseTTL,
					now:      func() time.Time { return time.Now().UTC() },
				},
				claim:              nativeClaim{lease: tracker.NativeLease{ID: "lease_1", WorkItemID: "wi_example", ExpiresAt: t0.Add(leaseTTL)}},
				worker:             &worker,
				cancel:             cancel,
				supervisorCause:    func() error { return context.Cause(ctx) },
				runtimeSupported:   &supported,
				runtimePublishedAt: t0,
				sourceRequired:     true,
				worktreeState:      "clean",
				worktreeHead:       headSHA,
				data: tracker.NativeRunData{
					AttemptID: "attempt_1",
					Sequence:  20,
					Runtime: &tracker.NativeRuntimeObservation{
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}
			captureStarted := make(chan struct{})
			releaseCapture := make(chan struct{})
			var releaseOnce sync.Once
			unblockCapture := func() { releaseOnce.Do(func() { close(releaseCapture) }) }
			t.Cleanup(unblockCapture)
			e.diffSource = func(context.Context) (tracker.AttemptDiffRequest, bool) {
				return validDiff, true
			}
			e.changeSource = func(captureCtx context.Context, _, _ string) (tracker.ChangeSourceCapture, error) {
				close(captureStarted)
				select {
				case <-captureCtx.Done():
					return tracker.ChangeSourceCapture{}, captureCtx.Err()
				case <-releaseCapture:
					return validCapture, nil
				}
			}

			ws := &silentReviewWorkspace{
				info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
				headSHA: headSHA,
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			exec := &silentReviewExecution{
				exec:    e,
				headSHA: headSHA,
				onPrepareFinish: func(prepareCtx context.Context, _ string) error {
					e.mu.Lock()
					defer e.mu.Unlock()
					return e.captureDiff(prepareCtx)
				},
			}
			runDone := make(chan error, 1)
			go func() {
				_, runErr := r.Run(ctx, runner.RunRequest{
					Execution: exec,
					Mode:      runner.RunModeImplement,
					Issue: connector.Issue{
						ID:          "wi_example",
						Identifier:  "prj_example#1",
						State:       "In Progress",
						Description: "## Acceptance criteria\n- Verify silent PrepareFinish source capture keeps lease alive",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-captureStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before PrepareFinish source capture started: %v", err)
			}
			synctest.Wait()

			for minute := 1; minute <= int(leaseTTL/time.Minute)+1; minute++ {
				time.Sleep(time.Minute)
				synctest.Wait()
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState() at +%dm error = %v", minute, err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("ClaimState() at +%dm canceled live PrepareFinish capture: override=%d cause=%v", minute, state.Override, context.Cause(ctx))
				}
				snap := e.deadlineSnapshot.Load()
				if snap == nil || !snap.deadline.After(t0.Add(leaseTTL)) {
					t.Fatalf("PrepareFinish heartbeat at +%dm did not advance deadline past %v: got %+v", minute, t0.Add(leaseTTL), snap)
				}
			}

			unblockCapture()
			synctest.Wait()
			if err := <-runDone; err != nil {
				t.Fatalf("r.Run() error after live PrepareFinish capture = %v", err)
			}
			e.mu.Lock()
			retained := e.retainedSource
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if retained == nil || retained.Source.HeadSHA != headSHA {
				t.Fatalf("retainedSource = %+v, want head %s", retained, headSHA)
			}
			if !gotHeartbeat.After(t0) {
				t.Fatalf("HeartbeatAt after PrepareFinish capture = %v, want > %v", gotHeartbeat, t0)
			}
		})
	})

	t.Run("queued_turn_completion_flush_preserves_finalizing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			emit := make(chan struct{}, 1)
			ws := &silentReviewWorkspace{
				info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
				headSHA: headSHA,
				onRunReviewCommand: func(cmdCtx context.Context, _ string) (gate.CommandResult, error) {
					observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
					if observe == nil {
						return gate.CommandResult{}, errors.New("missing command output activity observer")
					}
					close(gateStarted)
					select {
					case <-cmdCtx.Done():
						return gate.CommandResult{}, cmdCtx.Err()
					case <-emit:
						observe()
					}
					<-cmdCtx.Done()
					return gate.CommandResult{}, cmdCtx.Err()
				},
			}
			r, err := runner.NewRunner(runner.Dependencies{
				Store:         &activitySessionStore{},
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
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
						Description: "## Acceptance criteria\n- Verify queued turn completion flush preserves finalizing",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			time.Sleep(5 * time.Second)
			synctest.Wait()

			e.mu.Lock()
			gotPhase := e.data.Runtime.Phase
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			gotActivity := e.data.Runtime.Activity
			e.mu.Unlock()
			if gotActivity == nil || gotActivity.Status != "completed" {
				t.Fatalf("activity after recorder flush = %+v, want flushed completed turn", gotActivity)
			}
			if gotPhase != "finalizing" {
				t.Fatalf("phase after queued turn completion flush = %q, want %q", gotPhase, "finalizing")
			}
			if !gotHeartbeat.Equal(t0) {
				t.Fatalf("HeartbeatAt after queued turn completion flush = %v, want %v", gotHeartbeat, t0)
			}

			time.Sleep(2*time.Minute - 5*time.Second)
			synctest.Wait()
			emit <- struct{}{}
			synctest.Wait()
			lastActivity := t0.Add(2 * time.Minute)

			e.mu.Lock()
			gotPhase = e.data.Runtime.Phase
			gotHeartbeat = e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if gotPhase != "finalizing" {
				t.Fatalf("phase after gate output = %q, want %q", gotPhase, "finalizing")
			}
			if !gotHeartbeat.Equal(lastActivity) {
				t.Fatalf("HeartbeatAt after gate output = %v, want %v", gotHeartbeat, lastActivity)
			}

			time.Sleep(leaseTTL + time.Minute)
			synctest.Wait()
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() past TTL error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("silent local gate canceled while worker alive: override=%d cause=%v", state.Override, context.Cause(ctx))
			}
			e.mu.Lock()
			gotPhase = e.data.Runtime.Phase
			gotHeartbeat = e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if gotPhase != "finalizing" {
				t.Fatalf("phase after silent gate = %q, want %q", gotPhase, "finalizing")
			}
			if !gotHeartbeat.After(lastActivity) {
				t.Fatalf("HeartbeatAt after silent gate = %v, want after %v", gotHeartbeat, lastActivity)
			}

			cancel(errors.New("test complete"))
			<-runDone
		})
	})

	t.Run("base_reproduction_output_keeps_claim_alive", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			emitCandidate := make(chan struct{}, 1)
			baseStarted := make(chan struct{})
			emitBase := make(chan struct{}, 1)
			finishBase := make(chan struct{})
			var candidateCalls int
			ws := &silentReviewWorkspace{
				info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
				headSHA: headSHA,
				onRunReviewCommand: func(cmdCtx context.Context, command string) (gate.CommandResult, error) {
					observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
					if observe == nil {
						return gate.CommandResult{}, errors.New("missing command output activity observer")
					}
					candidateCalls++
					if candidateCalls > 1 {
						return gate.CommandResult{
							Command: command,
							HeadSHA: headSHA,
							TreeSHA: strings.Repeat("c", 40),
						}, nil
					}
					close(gateStarted)
					select {
					case <-cmdCtx.Done():
						return gate.CommandResult{}, cmdCtx.Err()
					case <-emitCandidate:
						observe()
					}
					return gate.CommandResult{
						Command:  command,
						HeadSHA:  headSHA,
						TreeSHA:  strings.Repeat("c", 40),
						ExitCode: 1,
						Output:   "candidate gate failed",
					}, nil
				},
				onRunBaseCommand: func(baseCtx context.Context, base, command string) (gate.CommandResult, error) {
					observe := reviewcommand.OutputActivityObserverFromContext(baseCtx)
					close(baseStarted)
					for {
						select {
						case <-baseCtx.Done():
							return gate.CommandResult{}, baseCtx.Err()
						case <-emitBase:
							if observe != nil {
								observe()
							}
						case <-finishBase:
							return gate.CommandResult{
								Command:  command,
								HeadSHA:  base,
								ExitCode: 1,
								Output:   "base gate failed",
							}, nil
						}
					}
				},
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			exec := &silentReviewExecution{exec: e, headSHA: headSHA}
			runDone := make(chan error, 1)
			go func() {
				_, runErr := r.Run(ctx, runner.RunRequest{
					Execution: exec,
					Attempt:   2,
					Mode:      runner.RunModeImplement,
					Issue: connector.Issue{
						ID:          "wi_example",
						Identifier:  "prj_example#1",
						State:       "In Progress",
						Description: "## Acceptance criteria\n- Verify base reproduction output keeps finalizing alive",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			time.Sleep(2 * time.Minute)
			synctest.Wait()
			emitCandidate <- struct{}{}
			synctest.Wait()

			select {
			case <-baseStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before base reproduction started: %v", err)
			}
			synctest.Wait()

			for range 4 {
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				emitBase <- struct{}{}
				synctest.Wait()
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState() error = %v", err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("active base reproduction with output expired at %v: override=%d cause=%v", time.Now().UTC().Sub(t0), state.Override, context.Cause(ctx))
				}
				e.mu.Lock()
				gotPhase := e.data.Runtime.Phase
				gotHeartbeat := e.data.Runtime.HeartbeatAt
				e.mu.Unlock()
				if gotPhase != "finalizing" {
					t.Fatalf("phase during base reproduction = %q, want %q", gotPhase, "finalizing")
				}
				if !gotHeartbeat.Equal(time.Now().UTC()) {
					t.Fatalf("HeartbeatAt after base output = %v, want %v", gotHeartbeat, time.Now().UTC())
				}
			}

			close(finishBase)
			synctest.Wait()
			var validationErr *workspace.ValidationError
			if runErr := <-runDone; !errors.As(runErr, &validationErr) {
				t.Fatalf("r.Run() error after base reproduction = %v, want ValidationError", runErr)
			}
		})
	})

	t.Run("gate_exit_refreshes_deadline_before_delayed_record_step", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			finishGate := make(chan struct{})
			stepPaused := make(chan struct{})
			ws := &phasePublishingWorkspace{
				silentReviewWorkspace: &silentReviewWorkspace{
					info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
					headSHA: headSHA,
					onRunReviewCommand: func(cmdCtx context.Context, command string) (gate.CommandResult, error) {
						observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
						if observe == nil {
							return gate.CommandResult{}, errors.New("missing command output activity observer")
						}
						observe()
						close(gateStarted)
						select {
						case <-cmdCtx.Done():
							return gate.CommandResult{}, cmdCtx.Err()
						case <-finishGate:
							finishedAt := time.Now().UTC()
							return gate.CommandResult{
								Command:    command,
								HeadSHA:    headSHA,
								TreeSHA:    strings.Repeat("c", 40),
								StartedAt:  t0,
								FinishedAt: finishedAt,
								DurationNS: finishedAt.Sub(t0).Nanoseconds(),
							}, nil
						}
					},
				},
				treeSHA: strings.Repeat("c", 40),
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			exec := &phasePublishingExecution{
				silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
				onRecordStep: func(stepCtx context.Context, receipt tracker.NativeStepReceipt) error {
					if receipt.Step != "validation" {
						return nil
					}
					close(stepPaused)
					<-stepCtx.Done()
					return stepCtx.Err()
				},
			}
			runDone := make(chan error, 1)
			go func() {
				_, runErr := r.Run(ctx, runner.RunRequest{
					Execution: exec,
					Mode:      runner.RunModeImplement,
					Issue: connector.Issue{
						ID:          "wi_example",
						Identifier:  "prj_example#1",
						State:       "In Progress",
						Description: "## Acceptance criteria\n- Verify gate exit refreshes deadline before delayed RecordStep",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			time.Sleep(leaseTTL - time.Second)
			synctest.Wait()
			exitAt := time.Now().UTC()
			close(finishGate)

			select {
			case <-stepPaused:
			case err := <-runDone:
				t.Fatalf("r.Run exited before validation RecordStep paused: %v", err)
			}
			synctest.Wait()

			time.Sleep(2 * time.Second)
			synctest.Wait()
			e.mu.Lock()
			state, err := e.ClaimState(t.Context())
			e.mu.Unlock()
			if err != nil {
				t.Fatalf("ClaimState() across original deadline error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("gate exit before delayed RecordStep expired against pre-exit deadline: override=%d cause=%v", state.Override, context.Cause(ctx))
			}

			time.Sleep(leaseTTL - 3*time.Second)
			synctest.Wait()
			e.mu.Lock()
			state, err = e.ClaimState(t.Context())
			e.mu.Unlock()
			if err != nil {
				t.Fatalf("ClaimState() before post-exit deadline error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("delayed RecordStep expired early at %v after exit: override=%d cause=%v", time.Now().UTC().Sub(exitAt), state.Override, context.Cause(ctx))
			}

			time.Sleep(time.Minute)
			synctest.Wait()
			e.mu.Lock()
			state, err = e.ClaimState(t.Context())
			e.mu.Unlock()
			if err != nil {
				t.Fatalf("ClaimState() past post-exit TTL error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("live delayed RecordStep canceled past exitAt+leaseTTL: override=%d cause=%v", state.Override, context.Cause(ctx))
			}

			cancel(errors.New("test complete"))
			<-runDone
		})
	})

	t.Run("gate_exit_refreshes_deadline_before_cleanup", func(t *testing.T) {
		t.Setenv("PATH", origPath)

		for _, tc := range []struct {
			name            string
			pauseRetirement bool
			recentStdout    bool
		}{
			{name: "paused_process_group_retirement", pauseRetirement: true},
			{name: "recent_stdout_before_retirement", pauseRetirement: true, recentStdout: true},
			{name: "paused_scratch_cleanup"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t0 := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
				const leaseTTL = 10 * time.Minute

				var clockMu sync.Mutex
				now := t0
				nowClock := func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					return now
				}
				advanceClock := func(d time.Duration) time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					now = now.Add(d)
					return now
				}

				runGit := func(dir string, args ...string) string {
					t.Helper()
					cmd := exec.CommandContext(t.Context(), "git", args...)
					cmd.Dir = dir
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
					return strings.TrimSpace(string(out))
				}

				repo := t.TempDir()
				runGit(repo, "init", "-b", "develop")
				runGit(repo, "config", "user.name", "Detent Test")
				runGit(repo, "config", "user.email", "detent-test@example.invalid")
				runGit(repo, "config", "commit.gpgsign", "false")
				if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(repo, "add", "README.md")
				runGit(repo, "commit", "-m", "initial")
				headSHA := runGit(repo, "rev-parse", "HEAD")
				treeSHA := runGit(repo, "rev-parse", "HEAD^{tree}")

				pauseCh := make(chan struct{})
				releaseCh := make(chan struct{})
				var releaseOnce sync.Once
				unblockPause := func() {
					releaseOnce.Do(func() { close(releaseCh) })
				}

				localGitOpts := workspace.LocalGitOptions{
					ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
					Root:          filepath.Dir(repo),
					SourceRoot:    repo,
				}
				if tc.pauseRetirement {
					localGitOpts.RetireProcess = func(retireCtx context.Context, cmd *exec.Cmd, identity procgroup.Identity) error {
						close(pauseCh)
						<-releaseCh
						return procgroup.RetireOwned(retireCtx, cmd, identity)
					}
				}
				localGit, err := workspace.NewLocalGit(localGitOpts)
				if err != nil {
					t.Fatalf("NewLocalGit() error = %v", err)
				}

				ctx, cancel := context.WithCancelCause(isolation.WithPolicy(t.Context(), isolation.Policy{Tier: isolation.NativeTrusted}))
				defer cancel(nil)
				t.Cleanup(func() {
					unblockPause()
					cancel(errors.New("test cleanup"))
				})

				supported := true
				worker := tracker.NativeAttemptWorker{
					PID:       4242,
					PGID:      4242,
					StartedAt: t0,
					StartKey:  "start-4242",
				}
				e := &nativeExecution{
					scheduler: &executionAuthority{
						leaseTTL: leaseTTL,
						now:      nowClock,
					},
					claim: nativeClaim{
						lease: tracker.NativeLease{
							ExpiresAt: t0.Add(leaseTTL),
						},
					},
					worker:             &worker,
					cancel:             cancel,
					supervisorCause:    func() error { return context.Cause(ctx) },
					runtimeSupported:   &supported,
					runtimePublishedAt: t0,
					data: tracker.NativeRunData{
						Runtime: &tracker.NativeRuntimeObservation{
							Phase:       "implementation",
							HeartbeatAt: t0,
							Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
						},
					},
				}

				var exitAtNanos atomic.Int64
				var commandStarted atomic.Bool
				gateCommand := "true"
				if runtime.GOOS == "windows" {
					gateCommand = "rem"
				}
				var stdoutOnce sync.Once
				if tc.recentStdout {
					gateCommand = "printf 'tick\\n'"
					if runtime.GOOS == "windows" {
						gateCommand = "echo tick"
					}
				}

				ws := &phasePublishingWorkspace{
					silentReviewWorkspace: &silentReviewWorkspace{
						info:    workspace.Info{Path: repo, Key: "native", Branch: "develop"},
						headSHA: headSHA,
						onRunReviewCommand: func(cmdCtx context.Context, command string) (gate.CommandResult, error) {
							if tc.recentStdout {
								origOutput := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
								cmdCtx = reviewcommand.WithOutputActivityObserver(cmdCtx, func() {
									if origOutput != nil {
										origOutput()
									}
									stdoutOnce.Do(func() {
										exitAtNanos.Store(advanceClock(2 * time.Second).UnixNano())
									})
								})
							}
							procCtx := workspace.WithValidationProcessOwner(cmdCtx, func(context.Context, workspace.Info, workspace.Issue, string) (workspace.ValidationProcess, error) {
								return &gateCleanupBlockingProcess{
									onStarted: func() {
										commandStarted.Store(true)
										if tc.recentStdout {
											advanceClock(leaseTTL - 3*time.Second)
										} else {
											exitAtNanos.Store(advanceClock(leaseTTL - time.Second).UnixNano())
										}
									},
									onFinished: func() {
										if !tc.pauseRetirement && commandStarted.Load() {
											close(pauseCh)
											<-releaseCh
										}
									},
								}, nil
							})
							return localGit.RunReviewCommand(procCtx, workspace.Info{Path: repo, Key: "native", Branch: "develop"}, workspace.Issue{
								ID:                 "wi_example",
								Identifier:         "prj_example#1",
								PullRequestHeadSHA: headSHA,
							}, command)
						},
					},
					treeSHA: treeSHA,
				}
				r, err := runner.NewRunner(runner.Dependencies{
					ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
					Now:           nowClock,
					Workflow: config.Workflow{
						Config: config.Config{
							Agent: config.Agent{
								MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
							},
							Gate: gate.Config{
								Run:             gateCommand,
								AutomatedReview: gate.AutomatedReviewOff,
								Validator:       gate.ValidatorConfig{Enabled: false},
							},
						},
						Prompt: "Implement the change",
					},
					Workspace:    ws,
					AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
				})
				if err != nil {
					t.Fatalf("NewRunner() error = %v", err)
				}

				exec := &phasePublishingExecution{
					silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
				}
				runDone := make(chan error, 1)
				go func() {
					_, runErr := r.Run(ctx, runner.RunRequest{
						Execution: exec,
						Mode:      runner.RunModeImplement,
						Issue: connector.Issue{
							ID:          "wi_example",
							Identifier:  "prj_example#1",
							State:       "In Progress",
							Description: "## Acceptance criteria\n- Verify gate exit refreshes deadline before retirement and cleanup",
						},
					})
					runDone <- runErr
				}()

				select {
				case <-pauseCh:
				case err := <-runDone:
					t.Fatalf("r.Run exited before gate post-exit work paused: %v", err)
				}

				exitAt := time.Unix(0, exitAtNanos.Load()).UTC()

				advanceClock(2 * time.Second)
				e.mu.Lock()
				state, err := e.ClaimState(t.Context())
				gotPhase := e.data.Runtime.Phase
				gotHeartbeat := e.data.Runtime.HeartbeatAt
				e.mu.Unlock()
				if err != nil {
					t.Fatalf("ClaimState() across original deadline error = %v", err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("gate exit before %s expired against pre-exit deadline: override=%d cause=%v", tc.name, state.Override, context.Cause(ctx))
				}
				if gotPhase != "finalizing" || !gotHeartbeat.Equal(exitAt) {
					t.Fatalf("runtime during %s = (phase=%q heartbeat=%v), want (finalizing, %v)", tc.name, gotPhase, gotHeartbeat, exitAt)
				}

				advanceClock(leaseTTL - 3*time.Second)
				e.mu.Lock()
				state, err = e.ClaimState(t.Context())
				e.mu.Unlock()
				if err != nil {
					t.Fatalf("ClaimState() before post-exit deadline error = %v", err)
				}
				if state.Override != 1 || ctx.Err() != nil {
					t.Fatalf("%s expired early at %v after exit: override=%d cause=%v", tc.name, nowClock().Sub(exitAt), state.Override, context.Cause(ctx))
				}

				e.mu.Lock()
				e.claim.lease.ExpiresAt = nowClock().Add(leaseTTL)
				e.mu.Unlock()

				advanceClock(time.Second)
				e.mu.Lock()
				state, err = e.ClaimState(t.Context())
				e.mu.Unlock()
				if err != nil {
					t.Fatalf("ClaimState() at post-exit deadline error = %v", err)
				}
				if state.Override != -1 {
					t.Fatalf("silent %s override at exitAt+leaseTTL despite lease renewal = %d, want -1", tc.name, state.Override)
				}
				if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
					t.Fatalf("silent %s cancel cause = %v, want ErrWorkerProcessReap", tc.name, context.Cause(ctx))
				}

				unblockPause()
				<-runDone
			})
		}
	})

	t.Run("reused_validation_receipt_preserves_original_activity_time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			stepLoaded := make(chan struct{})
			releaseLoad := make(chan struct{})
			stepPaused := make(chan struct{})
			ws := &phasePublishingWorkspace{
				silentReviewWorkspace: &silentReviewWorkspace{
					info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
					headSHA: headSHA,
					onRunReviewCommand: func(context.Context, string) (gate.CommandResult, error) {
						return gate.CommandResult{}, errors.New("reused validation receipt must not rerun gate command")
					},
				},
				treeSHA: strings.Repeat("c", 40),
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			oldFinishedAt := t0.Add(-15 * time.Minute)
			exec := &phasePublishingExecution{
				silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
				onStep: func(stepCtx context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
					if binding.Step != "validation" {
						return tracker.NativeStepReceipt{}, nil
					}
					close(stepLoaded)
					select {
					case <-stepCtx.Done():
						return tracker.NativeStepReceipt{}, stepCtx.Err()
					case <-releaseLoad:
					}
					return tracker.NativeStepReceipt{
						Step: "validation",
						Validation: &gate.CommandResult{
							Command:    "make check-landing",
							HeadSHA:    headSHA,
							TreeSHA:    strings.Repeat("c", 40),
							ExitCode:   0,
							StartedAt:  oldFinishedAt.Add(-time.Minute),
							FinishedAt: oldFinishedAt,
							DurationNS: time.Minute.Nanoseconds(),
						},
					}, nil
				},
				onRecordStep: func(stepCtx context.Context, receipt tracker.NativeStepReceipt) error {
					if receipt.Step != "validation" {
						return nil
					}
					close(stepPaused)
					<-stepCtx.Done()
					return stepCtx.Err()
				},
			}
			runDone := make(chan error, 1)
			go func() {
				_, runErr := r.Run(ctx, runner.RunRequest{
					Execution: exec,
					Mode:      runner.RunModeImplement,
					Issue: connector.Issue{
						ID:          "wi_example",
						Identifier:  "prj_example#1",
						State:       "In Progress",
						Description: "## Acceptance criteria\n- Verify reused validation receipt preserves original activity time",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-stepLoaded:
			case err := <-runDone:
				t.Fatalf("r.Run exited before validation step load: %v", err)
			}
			synctest.Wait()

			time.Sleep(6 * time.Minute)
			synctest.Wait()
			close(releaseLoad)

			select {
			case <-stepPaused:
			case err := <-runDone:
				t.Fatalf("r.Run exited before reused validation RecordStep paused: %v", err)
			}
			synctest.Wait()

			snap := e.deadlineSnapshot.Load()
			if snap == nil || !snap.finalizing || !snap.deadline.After(t0.Add(leaseTTL)) {
				t.Fatalf("reused validation receipt deadline = %+v, want finalizing after %v", snap, t0.Add(leaseTTL))
			}

			time.Sleep(leaseTTL)
			synctest.Wait()
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() past original deadline error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("live reused validation receipt canceled: override=%d cause=%v", state.Override, context.Cause(ctx))
			}

			cancel(errors.New("test complete"))
			<-runDone
		})
	})

	t.Run("commit_exit_refreshes_deadline_before_post_commit_work", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			pauseRecovery   bool
			pauseRecordStep bool
		}{
			{name: "delayed_recovery_state", pauseRecovery: true},
			{name: "delayed_record_step", pauseRecordStep: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					t0 := time.Now().UTC()
					const leaseTTL = 10 * time.Minute
					headSHA := strings.Repeat("b", 40)
					treeSHA := strings.Repeat("c", 40)

					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)

					supported := true
					worker := tracker.NativeAttemptWorker{
						PID:       4242,
						PGID:      4242,
						StartedAt: t0,
						StartKey:  "start-4242",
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
								Phase:       "implementation",
								HeartbeatAt: t0,
								Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
							},
						},
					}

					commitStarted := make(chan struct{})
					finishCommit := make(chan struct{})
					postCommitPaused := make(chan struct{})
					var commitFinished atomic.Bool
					ws := &phasePublishingWorkspace{
						silentReviewWorkspace: &silentReviewWorkspace{
							info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							headSHA: headSHA,
						},
						treeSHA: treeSHA,
						onFinalizeNativeWork: func(commitCtx context.Context) (string, error) {
							close(commitStarted)
							select {
							case <-commitCtx.Done():
								return "", commitCtx.Err()
							case <-finishCommit:
								commitFinished.Store(true)
								return strings.Repeat("a", 40), nil
							}
						},
						onRecoveryState: func(recCtx context.Context) (workspace.RecoveryState, error) {
							if tc.pauseRecovery && commitFinished.CompareAndSwap(true, false) {
								close(postCommitPaused)
								<-recCtx.Done()
								return workspace.RecoveryState{}, recCtx.Err()
							}
							return workspace.RecoveryState{
								HeadSHA:              headSHA,
								WorkspaceFingerprint: treeSHA,
							}, nil
						},
					}
					r, err := runner.NewRunner(runner.Dependencies{
						ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
						Workflow: config.Workflow{
							Config: config.Config{
								Agent: config.Agent{
									MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
								},
								Gate: gate.Config{
									AutomatedReview: gate.AutomatedReviewOff,
									Validator:       gate.ValidatorConfig{Enabled: false},
								},
							},
							Prompt: "Implement the change",
						},
						Workspace:    ws,
						AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
					})
					if err != nil {
						t.Fatalf("NewRunner() error = %v", err)
					}

					exec := &phasePublishingExecution{
						silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
						onRecordStep: func(stepCtx context.Context, receipt tracker.NativeStepReceipt) error {
							if !tc.pauseRecordStep || receipt.Step != "commit" {
								return nil
							}
							close(postCommitPaused)
							<-stepCtx.Done()
							return stepCtx.Err()
						},
					}
					runDone := make(chan error, 1)
					go func() {
						_, runErr := r.Run(ctx, runner.RunRequest{
							Execution: exec,
							Mode:      runner.RunModeImplement,
							Issue: connector.Issue{
								ID:          "wi_example",
								Identifier:  "prj_example#1",
								State:       "In Progress",
								Description: "## Acceptance criteria\n- Verify commit exit refreshes deadline before post-commit work",
							},
						})
						runDone <- runErr
					}()
					t.Cleanup(func() {
						cancel(errors.New("test cleanup"))
					})

					select {
					case <-commitStarted:
					case err := <-runDone:
						t.Fatalf("r.Run exited before commit started: %v", err)
					}
					synctest.Wait()

					time.Sleep(leaseTTL - time.Second)
					synctest.Wait()
					commitAt := time.Now().UTC()
					close(finishCommit)

					select {
					case <-postCommitPaused:
					case err := <-runDone:
						t.Fatalf("r.Run exited before post-commit work paused: %v", err)
					}
					synctest.Wait()

					time.Sleep(2 * time.Second)
					synctest.Wait()
					e.mu.Lock()
					state, err := e.ClaimState(t.Context())
					gotPhase := e.data.Runtime.Phase
					gotHeartbeat := e.data.Runtime.HeartbeatAt
					e.mu.Unlock()
					if err != nil {
						t.Fatalf("ClaimState() across original deadline error = %v", err)
					}
					if state.Override != 1 || ctx.Err() != nil {
						t.Fatalf("commit exit before %s expired against pre-commit deadline: override=%d cause=%v", tc.name, state.Override, context.Cause(ctx))
					}
					if gotPhase != "finalizing" || gotHeartbeat.Before(commitAt) {
						t.Fatalf("runtime during %s = (phase=%q heartbeat=%v), want (finalizing, >=%v)", tc.name, gotPhase, gotHeartbeat, commitAt)
					}

					time.Sleep(leaseTTL + time.Minute)
					synctest.Wait()
					e.mu.Lock()
					state, err = e.ClaimState(t.Context())
					e.mu.Unlock()
					if err != nil {
						t.Fatalf("ClaimState() past post-commit TTL error = %v", err)
					}
					if state.Override != 1 || ctx.Err() != nil {
						t.Fatalf("live %s canceled past commitAt+leaseTTL: override=%d cause=%v", tc.name, state.Override, context.Cause(ctx))
					}

					cancel(errors.New("test complete"))
					<-runDone
				})
			})
		}
	})

	t.Run("failed_gate_exit_refreshes_deadline_before_silent_base_reproduction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			t0 := time.Now().UTC()
			const leaseTTL = 10 * time.Minute
			headSHA := strings.Repeat("b", 40)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)

			supported := true
			worker := tracker.NativeAttemptWorker{
				PID:       4242,
				PGID:      4242,
				StartedAt: t0,
				StartKey:  "start-4242",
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
						Phase:       "implementation",
						HeartbeatAt: t0,
						Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
					},
				},
			}

			gateStarted := make(chan struct{})
			finishGate := make(chan struct{})
			baseStarted := make(chan struct{})
			ws := &phasePublishingWorkspace{
				silentReviewWorkspace: &silentReviewWorkspace{
					info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
					headSHA: headSHA,
					onRunReviewCommand: func(cmdCtx context.Context, command string) (gate.CommandResult, error) {
						observe := reviewcommand.OutputActivityObserverFromContext(cmdCtx)
						if observe == nil {
							return gate.CommandResult{}, errors.New("missing command output activity observer")
						}
						observe()
						close(gateStarted)
						select {
						case <-cmdCtx.Done():
							return gate.CommandResult{}, cmdCtx.Err()
						case <-finishGate:
							finishedAt := time.Now().UTC()
							return gate.CommandResult{
								Command:    command,
								HeadSHA:    headSHA,
								TreeSHA:    strings.Repeat("c", 40),
								ExitCode:   1,
								StartedAt:  t0,
								FinishedAt: finishedAt,
								DurationNS: finishedAt.Sub(t0).Nanoseconds(),
							}, nil
						}
					},
					onRunBaseCommand: func(baseCtx context.Context, base, command string) (gate.CommandResult, error) {
						close(baseStarted)
						<-baseCtx.Done()
						return gate.CommandResult{Command: command, HeadSHA: base, ExitCode: 1}, baseCtx.Err()
					},
				},
				treeSHA: strings.Repeat("c", 40),
			}
			r, err := runner.NewRunner(runner.Dependencies{
				ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
				Workflow: config.Workflow{
					Config: config.Config{
						Agent: config.Agent{
							MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
						},
						Gate: gate.Config{
							Run:             "make check-landing",
							AutomatedReview: gate.AutomatedReviewOff,
							Validator:       gate.ValidatorConfig{Enabled: false},
						},
					},
					Prompt: "Implement the change",
				},
				Workspace:    ws,
				AgentBackend: &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			})
			if err != nil {
				t.Fatalf("NewRunner() error = %v", err)
			}

			exec := &phasePublishingExecution{
				silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
			}
			runDone := make(chan error, 1)
			go func() {
				_, runErr := r.Run(ctx, runner.RunRequest{
					Execution: exec,
					Attempt:   2,
					Mode:      runner.RunModeImplement,
					Issue: connector.Issue{
						ID:          "wi_example",
						Identifier:  "prj_example#1",
						State:       "In Progress",
						Description: "## Acceptance criteria\n- Verify failed gate exit refreshes deadline before silent base reproduction",
					},
				})
				runDone <- runErr
			}()
			t.Cleanup(func() {
				cancel(errors.New("test cleanup"))
			})

			select {
			case <-gateStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before gate started: %v", err)
			}
			synctest.Wait()

			time.Sleep(leaseTTL - time.Second)
			synctest.Wait()
			exitAt := time.Now().UTC()
			close(finishGate)

			select {
			case <-baseStarted:
			case err := <-runDone:
				t.Fatalf("r.Run exited before base reproduction started: %v", err)
			}
			synctest.Wait()

			time.Sleep(2 * time.Second)
			synctest.Wait()
			e.mu.Lock()
			state, err := e.ClaimState(t.Context())
			gotPhase := e.data.Runtime.Phase
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if err != nil {
				t.Fatalf("ClaimState() across original deadline error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("failed gate exit before silent base reproduction expired against pre-exit deadline: override=%d cause=%v", state.Override, context.Cause(ctx))
			}
			if gotPhase != "finalizing" || gotHeartbeat.Before(exitAt) {
				t.Fatalf("runtime during silent base reproduction = (phase=%q heartbeat=%v), want (finalizing, >=%v)", gotPhase, gotHeartbeat, exitAt)
			}

			time.Sleep(leaseTTL + time.Minute)
			synctest.Wait()
			e.mu.Lock()
			state, err = e.ClaimState(t.Context())
			e.mu.Unlock()
			if err != nil {
				t.Fatalf("ClaimState() past post-exit TTL error = %v", err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("live silent base reproduction canceled past exitAt+leaseTTL: override=%d cause=%v", state.Override, context.Cause(ctx))
			}

			cancel(errors.New("test complete"))
			<-runDone
		})
	})

	t.Run("reviewed_phase_publication_reports_finalizing_and_expires_on_silence", func(t *testing.T) {
		for _, tc := range []struct {
			name              string
			pauseAfterStage   string
			pauseInStep       string
			pauseInVerdict    string
			pauseInReceipt    bool
			pushDuration      time.Duration
			pauseReceiptPhase string
		}{
			{name: "security_audit", pauseAfterStage: "security_audit"},
			{name: "implementation_review", pauseAfterStage: "review"},
			{name: "acceptance", pauseAfterStage: "validation"},
			{name: "security_audit_delayed_step", pauseInStep: "security_audit"},
			{name: "implementation_review_delayed_step", pauseInStep: "review"},
			{name: "acceptance_delayed_step", pauseInStep: "validator"},
			{name: "security_audit_delayed_verdict", pauseInVerdict: "security_audit"},
			{name: "implementation_review_delayed_verdict", pauseInVerdict: "review"},
			{name: "acceptance_delayed_verdict", pauseInVerdict: "validation"},
			{name: "security_audit_delayed_receipt", pauseAfterStage: "security_audit", pauseInReceipt: true, pushDuration: 6 * time.Minute, pauseReceiptPhase: "security_audit"},
			{name: "implementation_review_delayed_receipt", pauseAfterStage: "review", pauseInReceipt: true, pushDuration: 6 * time.Minute, pauseReceiptPhase: "implementation_review"},
			{name: "acceptance_delayed_receipt", pauseAfterStage: "validation", pauseInReceipt: true, pushDuration: 6 * time.Minute, pauseReceiptPhase: "acceptance"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					t0 := time.Now().UTC()
					const leaseTTL = 10 * time.Minute
					headSHA := strings.Repeat("b", 40)
					treeSHA := strings.Repeat("c", 40)

					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)

					supported := true
					worker := tracker.NativeAttemptWorker{
						PID:       4242,
						PGID:      4242,
						StartedAt: t0,
						StartKey:  "start-4242",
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
								Phase:       "implementation",
								HeartbeatAt: t0,
								Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
							},
						},
					}

					var pushMu sync.Mutex
					pushCount := 0
					var prePushHeartbeat time.Time
					var verdictHandoffAt time.Time
					paused := make(chan struct{})
					ws := &phasePublishingWorkspace{
						silentReviewWorkspace: &silentReviewWorkspace{
							info:    workspace.Info{Path: t.TempDir(), Key: "native", Branch: "native"},
							headSHA: headSHA,
						},
						treeSHA: treeSHA,
						onPushItemPhase: func(pushCtx context.Context) (string, string, string, error) {
							pushMu.Lock()
							pushCount++
							call := pushCount
							pushMu.Unlock()
							pushStage := ""
							switch call {
							case 1:
								pushStage = "implement"
							case 2:
								pushStage = "security_audit"
							case 3:
								pushStage = "review"
							case 4:
								pushStage = "validation"
							}
							if pushStage == tc.pauseAfterStage {
								if tc.pauseInReceipt {
									e.mu.Lock()
									prePushHeartbeat = e.data.Runtime.HeartbeatAt
									e.mu.Unlock()
									time.Sleep(tc.pushDuration)
									return "native", headSHA, treeSHA, nil
								}
								close(paused)
								<-pushCtx.Done()
								return "", "", "", pushCtx.Err()
							}
							return "native", headSHA, treeSHA, nil
						},
					}
					agent := &reviewedPhasePublicationAgent{
						onTurn: func(turnReq runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) error {
							time.Sleep(1 * time.Minute)
							stage := "implement"
							switch {
							case strings.Contains(turnReq.Prompt, "independent security auditor"):
								stage = "security_audit"
								if onUpdate != nil {
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateProcessStarted, WorkerProcess: procgroup.Identity{PID: 4242, GroupID: 4242, StartedAt: time.Now().UTC()}})
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: `{"verdict":"pass","summary":"No findings","findings":[]}`})
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"})
								}
							case strings.Contains(turnReq.Prompt, "independent Detent implementation reviewer"):
								stage = "review"
								if onUpdate != nil {
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Review passed","criteria_evidence":[]}`})
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"})
								}
							case strings.Contains(turnReq.Prompt, "Detent validator-agent"):
								stage = "validation"
								if onUpdate != nil {
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: `{"verdict":"pass","score":1.0,"summary":"Acceptance passed","criteria_evidence":[]}`})
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"})
								}
							default:
								if onUpdate != nil {
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"})
									_ = onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateTurnCompleted, Status: "completed"})
								}
							}
							stepPauseStage := tc.pauseInStep
							if stepPauseStage == "validator" {
								stepPauseStage = "validation"
							}
							if (tc.pauseInVerdict != "" && stage == tc.pauseInVerdict) || (stepPauseStage != "" && stage == stepPauseStage) {
								time.Sleep(2 * time.Minute)
							}
							return nil
						},
					}
					r, err := runner.NewRunner(runner.Dependencies{
						ProcessSource:     func(context.Context, string) ([]int, error) { return nil, nil },
						Now:               func() time.Time { return time.Now().UTC() },
						SecurityAuditRoot: t.TempDir(),
						Store:             &phasePublishingSessionStore{},
						Workflow: config.Workflow{
							Config: config.Config{
								Agent: config.Agent{
									MaxSessionDurationMS: int((30 * time.Minute).Milliseconds()),
								},
								Gate: gate.Config{
									AutomatedReview: gate.AutomatedReviewRequired,
									SecurityAudit:   gate.SecurityAuditConfig{Enabled: true},
									Validator:       gate.ValidatorConfig{Enabled: true},
								},
							},
							Prompt: "Implement the change",
						},
						Workspace:    ws,
						AgentBackend: agent,
					})
					if err != nil {
						t.Fatalf("NewRunner() error = %v", err)
					}

					pauseVerdict := func(stage string, verdictCtx context.Context) error {
						if tc.pauseInVerdict == stage {
							verdictHandoffAt = time.Now().UTC()
							close(paused)
							<-verdictCtx.Done()
							return verdictCtx.Err()
						}
						return nil
					}
					exec := &phasePublishingExecution{
						silentReviewExecution: &silentReviewExecution{exec: e, headSHA: headSHA},
						onRecordStep: func(stepCtx context.Context, receipt tracker.NativeStepReceipt) error {
							if tc.pauseInStep != "" && receipt.Step == tc.pauseInStep {
								verdictHandoffAt = time.Now().UTC()
								close(paused)
								<-stepCtx.Done()
								return stepCtx.Err()
							}
							return nil
						},
						onRecordSecurityAudit: func(verdictCtx context.Context) error {
							return pauseVerdict("security_audit", verdictCtx)
						},
						onRecordReview: func(verdictCtx context.Context) error {
							return pauseVerdict("review", verdictCtx)
						},
						onRecordValidator: func(verdictCtx context.Context) error {
							return pauseVerdict("validation", verdictCtx)
						},
						onRecordPhaseReceipt: func(receiptCtx context.Context, phase string) error {
							if tc.pauseInReceipt && phase == tc.pauseReceiptPhase {
								close(paused)
								<-receiptCtx.Done()
								return receiptCtx.Err()
							}
							return nil
						},
					}
					runDone := make(chan error, 1)
					go func() {
						_, runErr := r.Run(ctx, runner.RunRequest{
							Execution: exec,
							Mode:      runner.RunModeImplement,
							Issue: connector.Issue{
								ID:         "wi_example",
								Identifier: "prj_example#1",
								State:      "In Progress",
							},
						})
						runDone <- runErr
					}()
					t.Cleanup(func() {
						cancel(errors.New("test cleanup"))
					})

					select {
					case <-paused:
					case err := <-runDone:
						t.Fatalf("r.Run exited before %s publication paused: %v", tc.name, err)
					}
					synctest.Wait()

					e.mu.Lock()
					gotPhase := e.data.Runtime.Phase
					publishHeartbeat := e.data.Runtime.HeartbeatAt
					e.mu.Unlock()
					if gotPhase != "finalizing" {
						t.Fatalf("phase during paused %s publication = %q, want %q", tc.name, gotPhase, "finalizing")
					}
					if publishHeartbeat.IsZero() {
						t.Fatalf("HeartbeatAt during paused %s publication is zero", tc.name)
					}
					if tc.pauseInReceipt && !publishHeartbeat.Equal(prePushHeartbeat.Add(tc.pushDuration)) {
						t.Fatalf("HeartbeatAt after %s push = %v, want %v (pre-push %v + %v)", tc.name, publishHeartbeat, prePushHeartbeat.Add(tc.pushDuration), prePushHeartbeat, tc.pushDuration)
					}
					if (tc.pauseInVerdict != "" || tc.pauseInStep != "") && !publishHeartbeat.Equal(verdictHandoffAt) {
						t.Fatalf("HeartbeatAt during paused %s verdict = %v, want handoff %v", tc.name, publishHeartbeat, verdictHandoffAt)
					}

					if tc.pauseInReceipt {
						pastPrePushDeadline := leaseTTL - tc.pushDuration + 1*time.Minute
						time.Sleep(pastPrePushDeadline)
						synctest.Wait()
						e.mu.Lock()
						e.claim.lease.RenewedAt = time.Now().UTC()
						e.claim.lease.ExpiresAt = time.Now().UTC().Add(leaseTTL)
						e.syncDeadlineSnapshotLocked()
						e.mu.Unlock()

						state, err := e.ClaimState(t.Context())
						if err != nil {
							t.Fatalf("ClaimState() after push past pre-push deadline error = %v", err)
						}
						if state.Override != 1 || ctx.Err() != nil {
							t.Fatalf("delayed %s receipt expired against pre-push deadline: override=%d cause=%v", tc.name, state.Override, context.Cause(ctx))
						}
						time.Sleep(leaseTTL - 1*time.Minute - pastPrePushDeadline)
					} else {
						time.Sleep(leaseTTL - 1*time.Minute)
						if tc.pauseInVerdict != "" || tc.pauseInStep != "" {
							synctest.Wait()
							e.mu.Lock()
							e.claim.lease.RenewedAt = time.Now().UTC()
							e.claim.lease.ExpiresAt = time.Now().UTC().Add(leaseTTL)
							e.syncDeadlineSnapshotLocked()
							e.mu.Unlock()
						}
					}
					synctest.Wait()

					state, err := e.ClaimState(t.Context())
					if err != nil {
						t.Fatalf("ClaimState() before expiry error = %v", err)
					}
					if state.Override != 1 || ctx.Err() != nil {
						t.Fatalf("paused %s publication expired early: override=%d cause=%v", tc.name, state.Override, context.Cause(ctx))
					}
					e.mu.Lock()
					gotPhase = e.data.Runtime.Phase
					gotHeartbeat := e.data.Runtime.HeartbeatAt
					e.mu.Unlock()
					if gotPhase != "finalizing" {
						t.Fatalf("phase after silent interval during %s publication = %q, want %q", tc.name, gotPhase, "finalizing")
					}
					if !gotHeartbeat.Equal(publishHeartbeat) {
						t.Fatalf("HeartbeatAt drifted during silent %s publication = %v, want fixed %v", tc.name, gotHeartbeat, publishHeartbeat)
					}

					time.Sleep(1 * time.Minute)
					synctest.Wait()

					state, err = e.ClaimState(t.Context())
					if err != nil {
						t.Fatalf("ClaimState() at expiry error = %v", err)
					}
					if state.Override != -1 {
						t.Fatalf("silent %s publication override at expiry = %d, want -1", tc.name, state.Override)
					}
					if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
						t.Fatalf("silent %s publication cancel cause = %v, want ErrWorkerProcessReap", tc.name, context.Cause(ctx))
					}

					<-runDone
				})
			})
		}
	})

	t.Run("worker_exit_and_terminal_completion_expire_despite_periodic_heartbeat", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			workerExited    bool
			deadPID         bool
			phase           string
			preparedOutcome string
			outcome         string
			pendingFinish   bool
			advance         time.Duration
		}{
			{name: "worker_exited", workerExited: true, phase: "finalizing", advance: 30 * time.Second},
			{name: "dead_worker_pid", deadPID: true, phase: "finalizing", advance: 30 * time.Second},
			{name: "dead_worker_pid_with_prepared_outcome", deadPID: true, phase: "finalizing", preparedOutcome: "succeeded", advance: 30 * time.Second},
			{name: "completed_outcome", phase: "completed", preparedOutcome: "succeeded", outcome: "succeeded", advance: 10 * time.Minute},
			{name: "pending_finish_delivery", phase: "finalizing", pendingFinish: true, advance: 10 * time.Minute},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
				now := t0
				const leaseTTL = 10 * time.Minute

				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)

				supported := true
				worker := tracker.NativeAttemptWorker{
					PID:       4242,
					PGID:      4242,
					StartedAt: t0,
					StartKey:  "start-4242",
				}
				e := &nativeExecution{
					scheduler: &executionAuthority{
						leaseTTL: leaseTTL,
						now:      func() time.Time { return now },
					},
					worker:           &worker,
					cancel:           cancel,
					supervisorCause:  func() error { return context.Cause(ctx) },
					runtimeSupported: &supported,
					preparedOutcome:  tc.preparedOutcome,
					preparedAt:       t0,
					data: tracker.NativeRunData{
						Outcome: tc.outcome,
						Runtime: &tracker.NativeRuntimeObservation{
							Phase:       tc.phase,
							HeartbeatAt: t0,
						},
					},
				}
				if tc.pendingFinish {
					e.pending = &tracker.NativeRunEvent{Type: "run.finished"}
				}
				e.syncDeadlineSnapshotLocked()

				origObserve := observeAttemptWorkers
				t.Cleanup(func() { observeAttemptWorkers = origObserve })
				observeAttemptWorkers = func([]procgroup.Identity) ([]procgroup.Observation, error) {
					return []procgroup.Observation{{GroupObserved: true, Alive: !tc.deadPID, ProcessCount: 1}}, nil
				}

				if tc.workerExited {
					e.AttemptWorkerExited(worker)
				}
				if tc.deadPID {
					if _, err := e.ClaimState(t.Context()); err != nil {
						t.Fatalf("initial ClaimState() error = %v", err)
					}
				}

				for step := 1; step <= 3; step++ {
					now = t0.Add(time.Duration(step) * (tc.advance / 3))
					_ = e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{HeartbeatAt: now})
				}

				if !tc.deadPID && !e.data.Runtime.HeartbeatAt.Equal(t0) {
					t.Fatalf("%s heartbeat advanced to %v, want preserved %v", tc.name, e.data.Runtime.HeartbeatAt, t0)
				}
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState() at expiry error = %v", err)
				}
				if state.Override != -1 {
					t.Fatalf("%s override at expiry = %d, want -1", tc.name, state.Override)
				}
				if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
					t.Fatalf("%s cancel cause = %v, want ErrWorkerProcessReap", tc.name, context.Cause(ctx))
				}
			})
		}

		t.Run("nonterminal_pending_event_does_not_suppress_heartbeat", func(t *testing.T) {
			t0 := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
			now := t0.Add(time.Minute)
			var requests []tracker.NativeRunEvent
			transport := executionRoundTrip(func(request *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(request.Body)
				if err != nil {
					return nil, err
				}
				var event tracker.NativeRunEvent
				if err := json.Unmarshal(raw, &event); err != nil {
					return nil, err
				}
				requests = append(requests, event)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"accepted":true}`)), Request: request}, nil
			})
			client, err := newTestClient(t, Config{URL: "http://hub.example.test", TokenSource: func() string { return "worker" }, HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native("org_example", "prj_example")
			if err != nil {
				t.Fatal(err)
			}
			lease := tracker.NativeLease{RunDetailBatching: true, WorkItemID: "wi_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ID: "lease", FencingToken: 1}
			claim := nativeClaim{source: fixtureConnector(native), lease: lease, deadline: now.Add(10 * time.Minute)}
			scheduler, err := newTestScheduler(client, SchedulerConfig{Now: func() time.Time { return now }, HeartbeatInterval: time.Second, LeaseTTL: 10 * time.Minute, Machine: Machine{ID: "machine", Hostname: "host", Version: "test", Capacity: 1}})
			if err != nil {
				t.Fatal(err)
			}
			fixtureInstallClaim(t, scheduler, claim, policy.Descriptor{}, "project")
			supported := true
			data := tracker.NativeRunData{
				AttemptID:    "attempt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				RunID:        "run_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				LeaseID:      lease.ID,
				FencingToken: lease.FencingToken,
				Sequence:     2,
				Identity:     &tracker.NativeExecutionIdentity{Role: "code", Backend: "codex", Model: "test"},
				Runtime:      &tracker.NativeRuntimeObservation{Phase: "finalizing", HeartbeatAt: t0},
			}
			e := &nativeExecution{
				scheduler:          authority(scheduler),
				claim:              claim,
				runtimeSupported:   &supported,
				runtimePublishedAt: t0,
				data:               data,
				pending: &tracker.NativeRunEvent{
					Mutation:      tracker.Mutation{IdempotencyKey: "pending-nonterminal-obs"},
					Type:          "run.observed",
					SchemaVersion: 1,
					Data:          data,
				},
			}
			if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{HeartbeatAt: now}); err != nil {
				t.Fatalf("ObserveRuntime() error = %v", err)
			}
			if e.pending != nil {
				t.Fatalf("pending nonterminal event was not flushed: %+v", e.pending)
			}
			if len(requests) == 0 {
				t.Fatal("expected pending nonterminal event to be delivered")
			}
			if !e.data.Runtime.HeartbeatAt.Equal(now) {
				t.Fatalf("HeartbeatAt = %v, want %v", e.data.Runtime.HeartbeatAt, now)
			}
		})
	})
}

type phasePublishingWorkspace struct {
	*silentReviewWorkspace
	treeSHA              string
	onFinalizeNativeWork func(ctx context.Context) (string, error)
	onPushItemPhase      func(ctx context.Context) (string, string, string, error)
	onRecoveryState      func(ctx context.Context) (workspace.RecoveryState, error)
}

func (w *phasePublishingWorkspace) FinalizeNativeWork(ctx context.Context, _ workspace.Info, _ workspace.Issue, _ func(context.Context) error) (string, error) {
	if w.onFinalizeNativeWork != nil {
		return w.onFinalizeNativeWork(ctx)
	}
	return strings.Repeat("a", 40), nil
}

func (w *phasePublishingWorkspace) PushItemPhase(ctx context.Context, _ workspace.Info, _ workspace.Issue, _ func(context.Context) error) (string, string, string, error) {
	if w.onPushItemPhase != nil {
		return w.onPushItemPhase(ctx)
	}
	return "native", w.headSHA, w.treeSHA, nil
}

func (w *phasePublishingWorkspace) ItemPhaseHead(context.Context, workspace.Info, workspace.Issue) (string, string, error) {
	return w.headSHA, w.treeSHA, nil
}

func (w *phasePublishingWorkspace) RecoveryState(ctx context.Context, _ workspace.Info, _ workspace.Issue) (workspace.RecoveryState, error) {
	if w.onRecoveryState != nil {
		return w.onRecoveryState(ctx)
	}
	return workspace.RecoveryState{
		HeadSHA:              w.headSHA,
		WorkspaceFingerprint: w.treeSHA,
		DiffStat:             workspace.DiffStat{TreeSHA: w.treeSHA},
	}, nil
}

type phasePublishingExecution struct {
	*silentReviewExecution
	onStep                func(ctx context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error)
	onRecordStep          func(ctx context.Context, receipt tracker.NativeStepReceipt) error
	onRecordSecurityAudit func(ctx context.Context) error
	onRecordReview        func(ctx context.Context) error
	onRecordValidator     func(ctx context.Context) error
	onRecordPhaseReceipt  func(ctx context.Context, phase string) error
}

func (e *phasePublishingExecution) RecordPipelineTiming(timing gate.PipelineTiming) {
	e.exec.RecordPipelineTiming(timing)
}

func (e *phasePublishingExecution) RecordStep(ctx context.Context, receipt tracker.NativeStepReceipt) error {
	if e.onRecordStep != nil {
		return e.onRecordStep(ctx, receipt)
	}
	return nil
}

func (e *phasePublishingExecution) Step(ctx context.Context, binding tracker.NativeStepReceipt) (tracker.NativeStepReceipt, error) {
	if e.onStep != nil {
		return e.onStep(ctx, binding)
	}
	return tracker.NativeStepReceipt{}, nil
}

func (*phasePublishingExecution) Recovery() tracker.NativeRecovery {
	return tracker.NativeRecovery{
		Issue: tracker.NativeIssue{NativeReference: tracker.NativeReference{ProjectID: "prj_example"}},
	}
}

func (*phasePublishingExecution) PhaseReceipts(context.Context, string) (*tracker.NativePhaseContinuation, error) {
	return &tracker.NativePhaseContinuation{}, nil
}

func (*phasePublishingExecution) VerifyPhaseAuthority(context.Context) error {
	return nil
}

func (e *phasePublishingExecution) RecordPhaseReceipt(ctx context.Context, phase, _, _, _, _ string) error {
	if e.onRecordPhaseReceipt != nil {
		return e.onRecordPhaseReceipt(ctx, phase)
	}
	return nil
}

func (e *phasePublishingExecution) SecurityAuditVersion(ctx context.Context) (runner.NativeValidation, error) {
	v, err := e.ReviewVersion(ctx)
	if err != nil {
		return v, err
	}
	v.Version.Repository = "owner/repository"
	v.Diff.Repository = "owner/repository"
	return v, nil
}

func (e *phasePublishingExecution) RecordSecurityAudit(ctx context.Context, _ tracker.SecurityAuditReview) error {
	if e.onRecordSecurityAudit != nil {
		return e.onRecordSecurityAudit(ctx)
	}
	return nil
}

func (e *phasePublishingExecution) RecordReview(ctx context.Context, _ gate.ValidatorResult) error {
	if e.onRecordReview != nil {
		return e.onRecordReview(ctx)
	}
	return nil
}

func (e *phasePublishingExecution) ValidatorVersion(ctx context.Context) (runner.NativeValidation, error) {
	v, err := e.SecurityAuditVersion(ctx)
	if err != nil {
		return v, err
	}
	v.Version.Policy.Gates.Validator = true
	return v, nil
}

func (e *phasePublishingExecution) RecordValidator(ctx context.Context, _ gate.ValidatorResult) error {
	if e.onRecordValidator != nil {
		return e.onRecordValidator(ctx)
	}
	return nil
}

type reviewedPhasePublicationAgent struct {
	onTurn func(req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) error
}

func (a *reviewedPhasePublicationAgent) RunTurn(_ context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if err := a.onTurn(req, onUpdate); err != nil {
		return runner.AgentTurnResult{}, err
	}
	return runner.AgentTurnResult{ThreadID: "thread", SessionID: "session", TurnID: "turn"}, nil
}

type phasePublishingSessionStore struct {
	nextID atomic.Int64
}

func (s *phasePublishingSessionStore) StartSession(context.Context, store.SessionStart) (int64, error) {
	return s.nextID.Add(1), nil
}

func (*phasePublishingSessionStore) FinishSession(context.Context, int64, store.SessionFinish) error {
	return nil
}

func (*phasePublishingSessionStore) RecordUsageEvent(context.Context, store.UsageEvent) (int64, error) {
	return 1, nil
}

func (*phasePublishingSessionStore) ReconcileSessionFinalization(context.Context, int64, *sessionmodel.Finalization) error {
	return nil
}

type remoteGateHubClient struct {
	mu          sync.Mutex
	job         tracker.RemoteCheckJob
	submitted   chan struct{}
	claimed     bool
	renewCount  int
	lastRenewAt time.Time
}

func (h *remoteGateHubClient) SubmitRemoteCheckJob(_ context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UTC()
	h.job = tracker.RemoteCheckJob{
		JobID:               "chk_remote_gate",
		IdempotencyKey:      req.IdempotencyKey,
		WorkItemID:          req.WorkItemID,
		HeadSHA:             req.HeadSHA,
		BaseSHA:             req.BaseSHA,
		GitRef:              req.GitRef,
		Command:             req.Command,
		RequestedByRunnerID: "runner_req_1",
		Status:              tracker.RemoteCheckJobStatusQueued,
		MaxAttempts:         2,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	select {
	case <-h.submitted:
	default:
		close(h.submitted)
	}
	return h.job, nil
}

func (h *remoteGateHubClient) GetRemoteCheckJob(_ context.Context, _ string) (tracker.RemoteCheckJob, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.job, nil
}

func (h *remoteGateHubClient) ClaimNextRemoteCheckJob(_ context.Context, req tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.claimed || h.job.JobID == "" || h.job.Status != tracker.RemoteCheckJobStatusQueued {
		return tracker.RemoteCheckJob{}, false, nil
	}
	now := time.Now().UTC()
	expires := now.Add(time.Duration(req.LeaseDurationSecond) * time.Second)
	h.claimed = true
	h.job.Status = tracker.RemoteCheckJobStatusRunning
	h.job.Attempt++
	h.job.ClaimedByRunnerID = req.RunnerID
	h.job.LeaseToken = "tok_remote_1"
	h.job.LeaseExpiresAt = &expires
	h.job.OutputSummary = ""
	h.job.OutputTruncated = false
	h.job.OutputBytes = 0
	h.job.StartedAt = &now
	h.job.UpdatedAt = now
	return h.job, true, nil
}

func (h *remoteGateHubClient) RenewRemoteCheckJobLease(_ context.Context, _ string, req tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.job.Status == tracker.RemoteCheckJobStatusCancelled {
		jobCopy := h.job
		return tracker.RemoteCheckJobRenewResponse{Job: &jobCopy, Cancelled: true}, nil
	}
	now := time.Now().UTC()
	expires := now.Add(time.Duration(req.LeaseDurationSecond) * time.Second)
	h.renewCount++
	h.lastRenewAt = now
	h.job.LeaseExpiresAt = &expires
	h.job.UpdatedAt = now
	if req.OutputSummary != "" {
		h.job.OutputSummary = req.OutputSummary
		h.job.OutputTruncated = req.OutputTruncated
	}
	if req.OutputBytes > h.job.OutputBytes {
		h.job.OutputBytes = req.OutputBytes
	}
	jobCopy := h.job
	return tracker.RemoteCheckJobRenewResponse{Job: &jobCopy}, nil
}

func (h *remoteGateHubClient) CompleteRemoteCheckJob(_ context.Context, _ string, req tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UTC()
	code := req.ExitCode
	h.job.ExitCode = &code
	h.job.OutputSummary = req.OutputSummary
	h.job.OutputTruncated = req.OutputTruncated
	h.job.RunnerOS = req.RunnerOS
	h.job.RunnerArch = req.RunnerArch
	h.job.GoVersion = req.GoVersion
	h.job.FailureAttribution = req.FailureAttribution
	h.job.FinishedAt = &now
	h.job.UpdatedAt = now
	if req.ExitCode == 0 && req.FailureAttribution == "" {
		h.job.Status = tracker.RemoteCheckJobStatusCompleted
	} else {
		h.job.Status = tracker.RemoteCheckJobStatusFailed
	}
	return h.job, nil
}

func (h *remoteGateHubClient) CancelRemoteCheckJob(_ context.Context, _ string) (tracker.RemoteCheckJob, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UTC()
	h.job.Status = tracker.RemoteCheckJobStatusCancelled
	h.job.UpdatedAt = now
	return h.job, nil
}

func TestClaimStateFinalizationRemoteGateOutputAndSilence(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath(git): %v", err)
	}
	binDir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatalf("symlink git: %v", err)
	}
	t.Setenv("PATH", binDir)
	origObserve := observeAttemptWorkers
	t.Cleanup(func() { observeAttemptWorkers = origObserve })
	observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
		return []procgroup.Observation{{Alive: true, GroupObserved: true, ProcessCount: 1, ChildCount: 1}}, nil
	}

	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	sprite := filepath.Join(root, "sprite")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(root, "init", "--bare", bare)
	runGit(root, "clone", bare, work)
	runGit(work, "config", "user.name", "Test")
	runGit(work, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(work, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", ".")
	runGit(work, "commit", "-m", "init")
	runGit(work, "push", "origin", "HEAD:refs/heads/main")
	headSHA := runGit(work, "rev-parse", "HEAD")
	runGit(root, "clone", bare, sprite)

	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now().UTC()
		const leaseTTL = 10 * time.Minute

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)

		supported := true
		workerProc := tracker.NativeAttemptWorker{
			PID:       4242,
			PGID:      4242,
			StartedAt: t0,
			StartKey:  "start-4242",
		}
		e := &nativeExecution{
			scheduler: &executionAuthority{
				leaseTTL: leaseTTL,
				now:      func() time.Time { return time.Now().UTC() },
			},
			worker:             &workerProc,
			cancel:             cancel,
			supervisorCause:    func() error { return context.Cause(ctx) },
			runtimeSupported:   &supported,
			runtimePublishedAt: t0,
			data: tracker.NativeRunData{
				Runtime: &tracker.NativeRuntimeObservation{
					Phase:       "implementation",
					HeartbeatAt: t0,
					Phases:      []tracker.NativePhase{{Name: "implementation", StartedAt: t0}},
				},
			},
		}

		hub := &remoteGateHubClient{submitted: make(chan struct{})}
		cmdStarted := make(chan struct{})
		emit := make(chan string, 1)

		remoteWorker := &remotecheck.Worker{
			Client:          hub,
			Checkout:        &remotecheck.WarmCheckout{Dir: sprite, CacheBaseDir: filepath.Join(root, "sprite-cache")},
			RunnerID:        "runner_sprite_1",
			RunnerOS:        "linux",
			RunnerArch:      "amd64",
			Capabilities:    []string{"gate"},
			AllowedCommands: []string{"make check-landing"},
			LeaseSeconds:    120,
			RenewInterval:   30 * time.Second,
			RunCommand: func(cmdCtx context.Context, _ string, _ []string, _ string) (int, string, error) {
				observe := remotecheck.OutputObserverFromContext(cmdCtx)
				if observe == nil {
					return 1, "", errors.New("missing remote output observer")
				}
				close(cmdStarted)
				var all strings.Builder
				for {
					select {
					case <-cmdCtx.Done():
						return 1, all.String(), cmdCtx.Err()
					case chunk := <-emit:
						all.WriteString(chunk)
						observe([]byte(chunk))
					}
				}
			},
		}

		workerDone := make(chan error, 1)
		go func() {
			select {
			case <-ctx.Done():
				workerDone <- nil
				return
			case <-hub.submitted:
			}
			_, wErr := remoteWorker.RunOnce(t.Context())
			workerDone <- wErr
		}()

		ws := &silentReviewWorkspace{
			info:    workspace.Info{Path: work, Key: "native", Branch: "native"},
			headSHA: headSHA,
		}
		r, err := runner.NewRunner(runner.Dependencies{
			ProcessSource: func(context.Context, string) ([]int, error) { return nil, nil },
			Workflow: config.Workflow{
				Config: config.Config{
					Agent: config.Agent{
						MaxSessionDurationMS: int((40 * time.Minute).Milliseconds()),
					},
					Gate: gate.Config{
						Run:             "make check-landing",
						AutomatedReview: gate.AutomatedReviewOff,
						Validator:       gate.ValidatorConfig{Enabled: false},
					},
				},
				Prompt: "Implement the change",
			},
			Workspace:         ws,
			AgentBackend:      &silentReviewAgent{started: make(chan struct{}), activitySent: make(chan struct{})},
			RemoteCheckClient: hub,
		})
		if err != nil {
			t.Fatalf("NewRunner() error = %v", err)
		}

		execStub := &silentReviewExecution{exec: e, headSHA: headSHA}
		runDone := make(chan error, 1)
		go func() {
			_, runErr := r.Run(ctx, runner.RunRequest{
				Execution: execStub,
				Mode:      runner.RunModeImplement,
				Issue: connector.Issue{
					ID:          "wi_example",
					Identifier:  "prj_example#1",
					State:       "In Progress",
					Description: "## Acceptance criteria\n- Verify remote gate output activity and silence expiry",
				},
			})
			runDone <- runErr
		}()
		t.Cleanup(func() {
			cancel(errors.New("test cleanup"))
		})

		select {
		case <-cmdStarted:
		case err := <-runDone:
			t.Fatalf("r.Run exited before remote gate started: %v", err)
		}
		synctest.Wait()

		repeatedBlock := strings.Repeat("still-running-check-output-line\n", 256)
		var (
			lastHeartbeat time.Time
			prevBytes     int64
		)
		for _, step := range []struct {
			wait  time.Duration
			chunk string
			label string
		}{
			{4 * time.Minute, repeatedBlock, "block-1"},
			{4 * time.Minute, repeatedBlock, "block-2"},
			{4 * time.Minute, repeatedBlock, "block-3"},
		} {
			time.Sleep(step.wait)
			synctest.Wait()
			emit <- step.chunk
			synctest.Wait()
			time.Sleep(40 * time.Second)
			synctest.Wait()

			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() after %s error = %v", step.label, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("active remote gate with output expired at %v: override=%d cause=%v", time.Now().UTC().Sub(t0), state.Override, context.Cause(ctx))
			}
			hub.mu.Lock()
			gotSummary := hub.job.OutputSummary
			gotTruncated := hub.job.OutputTruncated
			gotBytes := hub.job.OutputBytes
			hub.mu.Unlock()
			if gotSummary != "" || gotTruncated || gotBytes <= prevBytes {
				t.Fatalf("remote gate renewal after %s must advance OutputBytes without live text: prev=%d got=%d summary=%q truncated=%t", step.label, prevBytes, gotBytes, gotSummary, gotTruncated)
			}
			prevBytes = gotBytes

			e.mu.Lock()
			gotPhase := e.data.Runtime.Phase
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if gotPhase != "finalizing" {
				t.Fatalf("phase during active remote gate = %q, want %q", gotPhase, "finalizing")
			}
			if !gotHeartbeat.After(lastHeartbeat) {
				t.Fatalf("HeartbeatAt after %s did not advance: prev=%v got=%v", step.label, lastHeartbeat, gotHeartbeat)
			}
			lastHeartbeat = gotHeartbeat
		}

		hub.mu.Lock()
		renewsBeforeSilence := hub.renewCount
		hub.mu.Unlock()

		for minute := 1; minute < int(leaseTTL/time.Minute); minute++ {
			time.Sleep(time.Minute)
			synctest.Wait()
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() during silence +%dm error = %v", minute, err)
			}
			if state.Override != 1 || ctx.Err() != nil {
				t.Fatalf("ClaimState() during silence +%dm reaped early: override=%d cause=%v", minute, state.Override, context.Cause(ctx))
			}
			e.mu.Lock()
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			e.mu.Unlock()
			if !gotHeartbeat.Equal(lastHeartbeat) {
				t.Fatalf("silent lease renewal at +%dm moved HeartbeatAt to %v, want preserved %v", minute, gotHeartbeat, lastHeartbeat)
			}
		}

		hub.mu.Lock()
		renewsAfterSilence := hub.renewCount
		hub.mu.Unlock()
		if renewsAfterSilence <= renewsBeforeSilence {
			t.Fatalf("expected remote check lease renewals during silence: before=%d after=%d", renewsBeforeSilence, renewsAfterSilence)
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() at TTL expiry error = %v", err)
		}
		if state.Override != -1 {
			t.Fatalf("silent remote gate override at TTL expiry = %d, want -1", state.Override)
		}
		if !errors.Is(context.Cause(ctx), runner.ErrWorkerProcessReap) {
			t.Fatalf("silent remote gate cancel cause = %v, want ErrWorkerProcessReap", context.Cause(ctx))
		}

		<-runDone
		<-workerDone
	})
}

type gateCleanupBlockingProcess struct {
	onStarted  func()
	onFinished func()
}

func (p *gateCleanupBlockingProcess) Started(context.Context, procgroup.Identity) error {
	if p.onStarted != nil {
		p.onStarted()
	}
	return nil
}

func (p *gateCleanupBlockingProcess) Finished(context.Context, gate.CommandResult, error) error {
	if p.onFinished != nil {
		p.onFinished()
	}
	return nil
}

func TestNativeExecutionStaleEvictedAndUnretiredRelease(t *testing.T) {
	newReplacement := func(t *testing.T, h *nativeChangeHub) *Scheduler {
		t.Helper()
		replacement, err := newTestScheduler(h.native.Transport(), SchedulerConfig{
			OrganizationID:    h.organization,
			NativeProjects:    map[string]tracker.ProjectID{"local": h.project},
			Machine:           fixtureSchedulerMachine(h.scheduler),
			HeartbeatInterval: time.Second,
			LeaseTTL:          90 * time.Second,
			LeaseHold:         h.leaseHold,
		})
		if err != nil {
			t.Fatal(err)
		}
		return replacement
	}

	claimWith := func(t *testing.T, s *Scheduler, h *nativeChangeHub, issueID string) {
		t.Helper()
		candidates, err := s.FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			Policy:         h.descriptor,
			ProjectID:      "local",
			WorkflowStates: []string{"Todo", "In Progress"},
		})
		if err != nil {
			t.Fatalf("FetchCandidateIssues() error = %v", err)
		}
		if len(candidates) != 1 || candidates[0].ID != issueID {
			t.Fatalf("candidates = %#v, want %s", candidates, issueID)
		}
		if _, err := s.AdoptClaim(t.Context(), candidates[0], time.Now()); err != nil {
			t.Fatalf("AdoptClaim() error = %v", err)
		}
	}

	t.Run("evicted local claim releases exact Hub lease and allows subsequent claim", func(t *testing.T) {
		h := newNativeChangeHub(t)
		issue := h.createInProgress(t, "Evicted stale lease release")
		h.claim(t, issue.ID)
		e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)

		evictedScheduler := newReplacement(t, h)
		if got := evictedScheduler.ActiveRunExecution(issue.ID); got != nil {
			t.Fatalf("ActiveRunExecution(%s) = %v, want nil on scheduler without local claim", issue.ID, got)
		}
		stale := &nativeExecution{
			scheduler: authority(evictedScheduler),
			claim:     e1.claim,
			data:      e1.data,
		}

		if err := stale.FinishPrepared(t.Context(), "orchestrator_release"); err != nil {
			t.Fatalf("FinishPrepared() error = %v", err)
		}

		claimWith(t, evictedScheduler, h, issue.ID)
		e2 := evictedScheduler.RunExecution(issue.ID)
		if e2 == nil || e2 == e1 {
			t.Fatalf("subsequent claim did not acquire fresh execution: e2=%v", e2)
		}

		if err := stale.FinishPrepared(t.Context(), "orchestrator_release"); err != nil {
			t.Fatalf("replayed stale FinishPrepared() error = %v", err)
		}
		if got := evictedScheduler.ActiveRunExecution(issue.ID); got != e2 {
			t.Fatalf("stale release disturbed successor execution: got=%v want=%v", got, e2)
		}
	})

	t.Run("unretired stale completion holds lease while live and releases once exited", func(t *testing.T) {
		origObserve := observeAttemptWorkers
		t.Cleanup(func() { observeAttemptWorkers = origObserve })
		alive := true
		observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
			return []procgroup.Observation{{Alive: alive, GroupObserved: true}}, nil
		}

		h := newNativeChangeHub(t)
		issue := h.createInProgress(t, "Unretired stale lease release")
		h.claim(t, issue.ID)
		e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		e1.workerLaunchMu.Lock()
		e1.worker = &tracker.NativeAttemptWorker{PID: 54321, PGID: 54321, StartedAt: time.Now().UTC()}
		e1.workerLaunchMu.Unlock()
		e1.Cancel(runner.ErrProviderSessionUnretired)

		if err := e1.FinishPrepared(t.Context(), "orchestrator_release"); !errors.Is(err, runner.ErrProviderSessionUnretired) {
			t.Fatalf("FinishPrepared() while unretired = %v, want ErrProviderSessionUnretired", err)
		}

		alive = false
		if err := e1.FinishPrepared(t.Context(), "orchestrator_release"); err != nil {
			t.Fatalf("FinishPrepared() after retirement = %v", err)
		}

		nextScheduler := newReplacement(t, h)
		claimWith(t, nextScheduler, h, issue.ID)
		if got := nextScheduler.RunExecution(issue.ID); got == nil || got == e1 {
			t.Fatalf("subsequent claim after retirement did not acquire fresh execution: %v", got)
		}
	})

	t.Run("retained failed closer retries on FinishPrepared while live then releases on verified exit", func(t *testing.T) {
		origObserve := observeAttemptWorkers
		t.Cleanup(func() { observeAttemptWorkers = origObserve })
		alive := true
		observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
			return []procgroup.Observation{{Alive: alive, GroupObserved: true}}, nil
		}

		h := newNativeChangeHub(t)
		issue := h.createInProgress(t, "Retained closer retry lease release")
		h.claim(t, issue.ID)
		e1 := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
		e1.workerLaunchMu.Lock()
		e1.worker = &tracker.NativeAttemptWorker{PID: 54323, PGID: 54323, StartedAt: time.Now().UTC()}
		e1.workerLaunchMu.Unlock()

		var closeCalls atomic.Int32
		if err := e1.KeepWorker(func(context.Context) error {
			if closeCalls.Add(1) == 1 {
				return errors.New("transient worker close failure")
			}
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		e1.Cancel(runner.ErrProviderSessionUnretired)

		if err := e1.CloseWorkers(t.Context()); err == nil {
			t.Fatal("initial CloseWorkers() = nil, want transient close failure")
		}
		if got := closeCalls.Load(); got != 1 {
			t.Fatalf("close calls after initial failure = %d, want 1", got)
		}

		if err := e1.FinishPrepared(t.Context(), "orchestrator_release"); !errors.Is(err, runner.ErrProviderSessionUnretired) {
			t.Fatalf("FinishPrepared() while live after closer retry = %v, want ErrProviderSessionUnretired", err)
		}
		if got := closeCalls.Load(); got != 2 {
			t.Fatalf("close calls after FinishPrepared retry = %d, want 2", got)
		}
		e1.cancelMu.Lock()
		stillUnretired := e1.unretiredProvider
		e1.cancelMu.Unlock()
		if !stillUnretired {
			t.Fatal("FinishPrepared() cleared unretiredProvider while worker was still live")
		}
		if candidates, err := newReplacement(t, h).FetchCandidateIssues(t.Context(), orchestrator.SchedulingRequest{
			Policy:         h.descriptor,
			ProjectID:      "local",
			WorkflowStates: []string{"Todo", "In Progress"},
		}); err != nil {
			t.Fatalf("FetchCandidateIssues() while live error = %v", err)
		} else if len(candidates) != 0 {
			t.Fatalf("lease was released while worker was still live: candidates = %#v", candidates)
		}

		alive = false
		if err := e1.FinishPrepared(t.Context(), "orchestrator_release"); err != nil {
			t.Fatalf("FinishPrepared() after verified exit = %v", err)
		}
		if got := closeCalls.Load(); got != 2 {
			t.Fatalf("close calls after verified exit = %d, want 2", got)
		}

		nextScheduler := newReplacement(t, h)
		claimWith(t, nextScheduler, h, issue.ID)
		if got := nextScheduler.RunExecution(issue.ID); got == nil || got == e1 {
			t.Fatalf("subsequent claim after verified exit did not acquire fresh execution: %v", got)
		}
	})

	t.Run("FinishPrepared fails closed and preserves unretiredProvider flag", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			withWorker  bool
			withCloser  bool
			withAttempt bool
			observation procgroup.Observation
		}{
			{
				name:        "closer succeeds while worker still live",
				withWorker:  true,
				withCloser:  true,
				observation: procgroup.Observation{Alive: true, GroupObserved: true},
			},
			{
				name:        "stale observation fails closed",
				withWorker:  true,
				observation: procgroup.Observation{Alive: false, Stale: true, GroupObserved: true},
			},
			{
				name:        "unobserved group fails closed",
				withWorker:  true,
				observation: procgroup.Observation{Alive: false, GroupObserved: false},
			},
			{
				name: "no worker and no attempt fails closed",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				origObserve := observeAttemptWorkers
				t.Cleanup(func() { observeAttemptWorkers = origObserve })
				observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
					return []procgroup.Observation{tc.observation}, nil
				}

				e := &nativeExecution{unretiredProvider: true}
				if tc.withWorker {
					e.worker = &tracker.NativeAttemptWorker{PID: 54322, PGID: 54322, StartedAt: time.Now().UTC()}
				}
				var closeCalls atomic.Int32
				if tc.withCloser {
					if err := e.KeepWorker(func(context.Context) error {
						if closeCalls.Add(1) == 1 {
							return errors.New("initial close failed")
						}
						return nil
					}, nil); err != nil {
						t.Fatal(err)
					}
					if err := e.CloseWorkers(t.Context()); err == nil {
						t.Fatal("initial CloseWorkers() = nil, want error")
					}
				}

				if err := e.FinishPrepared(t.Context(), "orchestrator_release"); !errors.Is(err, runner.ErrProviderSessionUnretired) {
					t.Fatalf("FinishPrepared() = %v, want ErrProviderSessionUnretired", err)
				}
				if tc.withCloser && closeCalls.Load() != 2 {
					t.Fatalf("FinishPrepared() closeCalls = %d, want 2", closeCalls.Load())
				}
				e.cancelMu.Lock()
				stillUnretired := e.unretiredProvider
				e.cancelMu.Unlock()
				if !stillUnretired {
					t.Fatal("FinishPrepared() cleared unretiredProvider before retirement was verified")
				}
			})
		}
	})
}

func TestFinalizationSourceCaptureUnlocksRuntimeHeartbeats(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	bundle := []byte("# v2 git bundle\n" + headSHA + " HEAD\n\nPACK\x00\x00\x00\x02\x00\x00\x00\x00")
	diffDigest := tracker.ChangeSourceDigest([]byte("diff --git a/a.go b/a.go\n"))
	validCapture := tracker.ChangeSourceCapture{
		Source: tracker.ChangeSource{
			Format:       "git-bundle",
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Bytes:        int64(len(bundle)),
			BundleSHA256: tracker.ChangeSourceDigest(bundle),
			DiffSHA256:   diffDigest,
		},
		Bundle: bundle,
	}
	validDiff := tracker.AttemptDiffRequest{
		CommitBound: true,
		BaseSHA:     baseSHA,
		HeadSHA:     headSHA,
		Files:       []tracker.AttemptDiffFile{{Path: "a.go", Status: "modified"}},
	}

	for _, tc := range []struct {
		name            string
		blockDiffSource bool
	}{
		{name: "slow_change_source_allows_heartbeat_and_keeps_lease"},
		{name: "slow_diff_source_allows_heartbeat_and_keeps_lease", blockDiffSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseNow := time.Date(2026, 12, 27, 20, 14, 54, 0, time.UTC)
			now := baseNow
			var clockMu sync.Mutex
			getNow := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			setNow := func(at time.Time) {
				clockMu.Lock()
				now = at
				clockMu.Unlock()
			}

			supported := true
			e := &nativeExecution{
				scheduler:        &executionAuthority{leaseTTL: 10 * time.Minute, now: getNow},
				claim:            nativeClaim{lease: tracker.NativeLease{ID: "lease_1", WorkItemID: "wi_1", ExpiresAt: baseNow.Add(10 * time.Minute)}},
				runtimeSupported: &supported,
				sourceRequired:   true,
				worktreeState:    "clean",
				worktreeHead:     headSHA,
				data: tracker.NativeRunData{
					AttemptID: "attempt_1",
					Sequence:  20,
					Identity:  &tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
					Runtime:   &tracker.NativeRuntimeObservation{Phase: "finalizing", HeartbeatAt: baseNow},
				},
			}
			var canceled atomic.Bool
			e.supervisorCause = func() error { return nil }
			e.cancel = func(error) { canceled.Store(true) }
			e.syncDeadlineSnapshotLocked()

			entered := make(chan struct{})
			release := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})

			if tc.blockDiffSource {
				e.diffSource = func(context.Context) (tracker.AttemptDiffRequest, bool) {
					close(entered)
					<-release
					return validDiff, true
				}
				e.changeSource = func(context.Context, string, string) (tracker.ChangeSourceCapture, error) {
					return validCapture, nil
				}
			} else {
				e.diffSource = func(context.Context) (tracker.AttemptDiffRequest, bool) {
					return validDiff, true
				}
				e.changeSource = func(context.Context, string, string) (tracker.ChangeSourceCapture, error) {
					close(entered)
					<-release
					return validCapture, nil
				}
			}

			done := make(chan error, 1)
			go func() {
				e.mu.Lock()
				defer e.mu.Unlock()
				done <- e.captureDiff(t.Context())
			}()

			<-entered

			// Advance past leaseTTL (10m) in steps while source capture is blocked,
			// emitting live heartbeats from startRuntimeHeartbeat.
			for _, offset := range []time.Duration{5 * time.Minute, 10*time.Minute + 30*time.Second, 15 * time.Minute} {
				tickAt := baseNow.Add(offset)
				setNow(tickAt)
				if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{HeartbeatAt: tickAt}); err != nil {
					t.Fatalf("ObserveRuntime(+%v) error = %v", offset, err)
				}
				state, err := e.ClaimState(t.Context())
				if err != nil {
					t.Fatalf("ClaimState(+%v) error = %v", offset, err)
				}
				if state.Override != 1 {
					t.Fatalf("ClaimState(+%v) Override = %d, want 1", offset, state.Override)
				}
				if canceled.Load() {
					t.Fatalf("execution canceled during live source capture at +%v", offset)
				}
			}

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("captureDiff() error = %v", err)
			}
			e.mu.Lock()
			e.syncDeadlineSnapshotLocked()
			seqAfterCapture := e.data.Sequence
			gotHeartbeat := e.data.Runtime.HeartbeatAt
			retained := e.retainedSource
			e.mu.Unlock()
			if seqAfterCapture != 20 {
				t.Fatalf("Sequence advanced during source capture: got %d, want 20", seqAfterCapture)
			}
			if !gotHeartbeat.Equal(baseNow.Add(15 * time.Minute)) {
				t.Fatalf("HeartbeatAt after capture = %v, want %v", gotHeartbeat, baseNow.Add(15*time.Minute))
			}
			if retained == nil || retained.Source.HeadSHA != headSHA {
				t.Fatalf("retainedSource = %+v, want head %s", retained, headSHA)
			}
		})
	}

	for _, guard := range []struct {
		name         string
		terminal     bool
		workerExited bool
	}{
		{name: "terminal_snapshot_blocks_locked_out_heartbeat", terminal: true},
		{name: "dead_worker_blocks_locked_out_heartbeat", workerExited: true},
	} {
		t.Run(guard.name, func(t *testing.T) {
			baseNow := time.Date(2026, 12, 27, 20, 14, 54, 0, time.UTC)
			now := baseNow
			var clockMu sync.Mutex
			getNow := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			setNow := func(at time.Time) {
				clockMu.Lock()
				now = at
				clockMu.Unlock()
			}
			supported := true
			phase := "finalizing"
			if guard.terminal {
				phase = "completed"
			}
			e := &nativeExecution{
				scheduler:        &executionAuthority{leaseTTL: 10 * time.Minute, now: getNow},
				claim:            nativeClaim{lease: tracker.NativeLease{ID: "lease_1", WorkItemID: "wi_1", ExpiresAt: baseNow.Add(10 * time.Minute)}},
				runtimeSupported: &supported,
				workerExited:     guard.workerExited,
				data: tracker.NativeRunData{
					AttemptID: "attempt_1",
					Sequence:  20,
					Runtime:   &tracker.NativeRuntimeObservation{Phase: phase, HeartbeatAt: baseNow},
				},
			}
			var canceled atomic.Bool
			e.supervisorCause = func() error { return nil }
			e.cancel = func(error) { canceled.Store(true) }
			e.syncDeadlineSnapshotLocked()

			e.mu.Lock()
			defer e.mu.Unlock()

			tickAt := baseNow.Add(10*time.Minute + 30*time.Second)
			setNow(tickAt)
			if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{HeartbeatAt: tickAt}); err != nil {
				t.Fatalf("ObserveRuntime() error = %v", err)
			}
			state, err := e.ClaimState(t.Context())
			if err != nil {
				t.Fatalf("ClaimState() error = %v", err)
			}
			if state.Override != -1 || !canceled.Load() {
				t.Fatalf("expected locked-out heartbeat to be blocked for %s: override=%d canceled=%v", guard.name, state.Override, canceled.Load())
			}
		})
	}

	t.Run("dead_worker_pid_during_locked_capture_expires_after_grace", func(t *testing.T) {
		origObserve := observeAttemptWorkers
		t.Cleanup(func() { observeAttemptWorkers = origObserve })
		observeAttemptWorkers = func(_ []procgroup.Identity) ([]procgroup.Observation, error) {
			return []procgroup.Observation{{Alive: false, GroupObserved: true}}, nil
		}

		baseNow := time.Date(2026, 12, 27, 20, 14, 54, 0, time.UTC)
		now := baseNow
		var clockMu sync.Mutex
		getNow := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		setNow := func(at time.Time) {
			clockMu.Lock()
			now = at
			clockMu.Unlock()
		}

		supported := true
		worker := tracker.NativeAttemptWorker{PID: 4242, PGID: 4242, StartedAt: baseNow}
		e := &nativeExecution{
			scheduler:        &executionAuthority{leaseTTL: 10 * time.Minute, now: getNow},
			claim:            nativeClaim{lease: tracker.NativeLease{ID: "lease_1", WorkItemID: "wi_1", ExpiresAt: baseNow.Add(10 * time.Minute)}},
			runtimeSupported: &supported,
			worker:           &worker,
			data: tracker.NativeRunData{
				AttemptID: "attempt_1",
				Sequence:  20,
				Runtime:   &tracker.NativeRuntimeObservation{Phase: "finalizing", HeartbeatAt: baseNow},
			},
		}
		var canceled atomic.Bool
		e.supervisorCause = func() error { return nil }
		e.cancel = func(error) { canceled.Store(true) }
		e.syncDeadlineSnapshotLocked()

		e.mu.Lock()
		defer e.mu.Unlock()

		// First observation records workerDeadAt while last heartbeat is recent (within exitGrace).
		t1 := baseNow.Add(10 * time.Second)
		setNow(t1)
		state, err := e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("initial ClaimState() error = %v", err)
		}
		if state.Override != 1 || canceled.Load() {
			t.Fatalf("ClaimState() during initial exitGrace = (%d, canceled=%v), want (1, false)", state.Override, canceled.Load())
		}

		// Periodic heartbeat after workerDeadAt must not keep lease alive past exitGrace.
		t2 := t1.Add(deadWorkerExitGrace + time.Second)
		setNow(t2)
		if err := e.ObserveRuntime(t.Context(), tracker.NativeRuntimeObservation{HeartbeatAt: t2}); err != nil {
			t.Fatalf("ObserveRuntime() after workerDeadAt error = %v", err)
		}
		state, err = e.ClaimState(t.Context())
		if err != nil {
			t.Fatalf("ClaimState() after exitGrace error = %v", err)
		}
		if state.Override != -1 || !canceled.Load() {
			t.Fatalf("ClaimState() after dead worker exitGrace = (%d, canceled=%v), want (-1, true)", state.Override, canceled.Load())
		}
	})
}
