package nativechange

import (
	"context"
	"errors"
	"time"

	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	deadWorkerSilentWindow = 5 * time.Minute
	deadWorkerExitGrace    = 30 * time.Second
)

var observeAttemptWorkers = procgroup.Observe

func (e *nativeExecution) workerObservationDead(now time.Time, worker tracker.NativeAttemptWorker, observed procgroup.Observation, observation *tracker.NativeRuntimeObservation) (bool, error) {
	lastHeartbeat := worker.StartedAt
	if observation != nil && !observation.HeartbeatAt.IsZero() {
		lastHeartbeat = observation.HeartbeatAt
	}
	if observed.Stale || !observed.Alive {
		grace := deadWorkerExitGrace
		if e.scheduler.leaseTTL > 0 && e.scheduler.leaseTTL < grace {
			grace = e.scheduler.leaseTTL
		}
		if lastHeartbeat.IsZero() || !now.Before(lastHeartbeat.Add(grace)) {
			return true, errors.New("attempt worker process exited")
		}
		return false, nil
	}
	if observed.GroupObserved && observed.ChildCount == 0 {
		window := deadWorkerSilentWindow
		if e.scheduler.leaseTTL > 0 && e.scheduler.leaseTTL < window {
			window = e.scheduler.leaseTTL
		}
		if !lastHeartbeat.IsZero() && !now.Before(lastHeartbeat.Add(window)) {
			return true, errors.New("attempt worker silent with no active child processes")
		}
	}
	return false, nil
}

func (e *nativeExecution) activeWorkerDead(now time.Time, observation *tracker.NativeRuntimeObservation) (tracker.NativeAttemptWorker, procgroup.Observation, bool, error) {
	e.workerLaunchMu.Lock()
	var worker *tracker.NativeAttemptWorker
	if e.worker != nil && !e.workerExited {
		copyWorker := *e.worker
		worker = &copyWorker
	}
	e.workerLaunchMu.Unlock()
	if worker == nil {
		return tracker.NativeAttemptWorker{}, procgroup.Observation{}, false, nil
	}
	observed, err := observeAttemptWorkers([]procgroup.Identity{{
		PID:       int(worker.PID),
		GroupID:   int(worker.PGID),
		StartedAt: worker.StartedAt,
	}})
	if err != nil || len(observed) != 1 {
		return tracker.NativeAttemptWorker{}, procgroup.Observation{}, false, nil
	}
	dead, reason := e.workerObservationDead(now, *worker, observed[0], observation)
	if !dead {
		return tracker.NativeAttemptWorker{}, procgroup.Observation{}, false, nil
	}
	return *worker, observed[0], true, reason
}

func isActivePostImplementationPhase(phase string) bool {
	switch phase {
	case "finalizing", "security_audit", "review", "validation":
		return true
	default:
		return false
	}
}

func (e *nativeExecution) confirmActiveWorkerStillLive(worker tracker.NativeAttemptWorker, observed procgroup.Observation) bool {
	e.workerLaunchMu.Lock()
	sameActive := e.worker != nil && *e.worker == worker && !e.workerExited
	e.workerLaunchMu.Unlock()
	if !sameActive {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pending != nil || e.data.Outcome != "" {
		return false
	}
	if e.data.Runtime != nil && e.data.Runtime.Phase == "completed" {
		return false
	}
	if e.preparedOutcome != "" && (e.data.Runtime == nil || !isActivePostImplementationPhase(e.data.Runtime.Phase)) {
		return false
	}
	dead, _ := e.workerObservationDead(e.scheduler.now(), worker, observed, e.data.Runtime)
	return dead
}

func (e *nativeExecution) ClaimState(ctx context.Context) (executioncontract.ExecutionState, error) {
	var observation *tracker.NativeRuntimeObservation
	localWorker := e.hasWorkers()
	e.cancelMu.Lock()
	if e.unretiredProvider {
		e.cancelMu.Unlock()
		return executioncontract.ExecutionState{}, runner.ErrProviderSessionUnretired
	}
	controller := e.supervisorCause != nil
	lost := e.authorityLoss != nil || e.supervisionLost || controller && supervisorLost(e.supervisorCause())
	select {
	case <-e.reviewDone:
		e.reviewDone = nil
	default:
	}
	reviewing := e.reviewDone != nil
	e.cancelMu.Unlock()
	if lost {
		return executioncontract.ExecutionState{Override: -1}, nil
	}
	e.diagnosticMu.Lock()
	pending := e.diagnostic.OperationPending
	e.diagnosticMu.Unlock()
	if pending || !e.mu.TryLock() {
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	pending = e.pending != nil || e.data.Outcome != ""
	landed := e.landed
	if e.data.Runtime != nil {
		runtime := *e.data.Runtime
		observation = &runtime
	}
	// The controller owns bounded finalization after the turn ends. Its
	// turn-end heartbeat cannot expire a live publication or review.
	outage := !e.completionOutageDeadline.IsZero()
	liveReview := reviewing && e.settled && e.change != nil && e.change.VersionID != "" && e.data.Outcome == ""
	activePostImpl := observation != nil && isActivePostImplementationPhase(observation.Phase)
	finalizing := pending || (e.preparedOutcome != "" && !activePostImpl) || liveReview || (localWorker && observation != nil && observation.Phase == "completed")
	if controller && !finalizing && !outage {
		now := e.scheduler.now()
		e.mu.Unlock()
		if worker, observed, dead, reason := e.activeWorkerDead(now, observation); dead && e.confirmActiveWorkerStillLive(worker, observed) {
			e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
			return executioncontract.ExecutionState{Override: -1}, nil
		}
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	if (controller || liveReview || localWorker && observation != nil && observation.Phase == "completed") && !outage {
		e.mu.Unlock()
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	if outage && e.scheduler.now().Before(e.completionOutageDeadline) && e.preparedOutcome != "" {
		e.mu.Unlock()
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	if outage && !e.scheduler.now().Before(e.completionOutageDeadline) && pending {
		e.mu.Unlock()
		return executioncontract.ExecutionState{Override: -1}, nil
	}
	if !pending && observation != nil && observation.Phase == "completed" &&
		(observation.HeartbeatAt.IsZero() || !e.scheduler.now().Before(observation.HeartbeatAt.Add(e.scheduler.leaseTTL))) {
		e.RetainCompletion()
		e.preparedOutcome = "failed"
		e.preparedDisposition = nil
		e.preparedFailure = e.finalizationFailure(errors.New("completed worker runtime expired before finalization"))
		if outage {
			e.preparedFailure.ErrorClass = "publication"
			e.preparedFailure.Error = "Hub unavailable during completion finalization"
			e.preparedFailure.Decision = &tracker.FailureAttribution{Outcome: "instance", Reason: "Hub transport outage observed during completion finalization"}
			failure := e.preparedFailure.Public()
			e.preparedFailure = &failure
		}
		err := e.finish(ctx, "failed")
		finished := e.data.Outcome != ""
		e.mu.Unlock()
		if finished {
			e.refreshReasons(ctx, true)
		}
		return executioncontract.ExecutionState{Override: -1}, err
	}
	prepared := e.preparedOutcome != ""
	e.mu.Unlock()
	if pending || prepared {
		return executioncontract.ExecutionState{Override: 1}, nil
	}

	return executioncontract.ExecutionState{LocalWorker: localWorker, Landed: landed, Observation: observation}, nil
}
func (e *nativeExecution) CompletionData() tracker.NativeRunData {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.data
}
func (e *nativeExecution) FinishPrepared(ctx context.Context, reason string) error {
	e.cancelMu.Lock()
	unretired := e.unretiredProvider
	e.cancelMu.Unlock()
	if unretired {
		return runner.ErrProviderSessionUnretired
	}
	return e.finishPrepared(ctx, reason)
}
func (e *nativeExecution) Cancel(cause error) {
	if runner.UnretiredProviderSession(cause) {
		e.cancelMu.Lock()
		defer e.cancelMu.Unlock()
		e.unretiredProvider = true
		if e.cancel != nil {
			e.cancel(cause)
		}
		return
	}
	e.cancelExecution(cause)
}
func (e *nativeExecution) OwnsWork() bool {
	pending := e.hasWorkers() || e.completionOwner.Load() || e.preparedPublisher.Load()
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	return pending || e.cancel != nil || e.unretiredProvider
}
func (e *nativeExecution) LandedStatus() (bool, bool) {
	if !e.mu.TryLock() {
		return false, false
	}
	defer e.mu.Unlock()
	return e.landed, true
}
