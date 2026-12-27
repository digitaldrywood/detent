package nativechange

import (
	"context"
	"errors"
	"time"

	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	deadWorkerSilentWindow = 5 * time.Minute
	deadWorkerExitGrace    = 30 * time.Second
)

var observeAttemptWorkers = procgroup.Observe

func (e *nativeExecution) silentWindow() time.Duration {
	window := deadWorkerSilentWindow
	if e.scheduler.leaseTTL > 0 && e.scheduler.leaseTTL < window {
		window = e.scheduler.leaseTTL
	}
	return window
}

func (e *nativeExecution) exitGrace() time.Duration {
	grace := deadWorkerExitGrace
	if e.scheduler.leaseTTL > 0 && e.scheduler.leaseTTL < grace {
		grace = e.scheduler.leaseTTL
	}
	return grace
}

type finalizationDeadlineSnapshot struct {
	deadline   time.Time
	outage     bool
	liveReview bool
	finalizing bool
	terminal   bool
}

func isFinalizationPhaseName(phase string) bool {
	switch phase {
	case "finalizing", "review", "security_audit", "validation":
		return true
	default:
		return false
	}
}

func isCacheWaitPhase(phase string) bool {
	return phase == "waiting_cache_admission" || phase == "waiting_cache_consumers"
}

func isFinalizationPhase(observation *tracker.NativeRuntimeObservation, lastNonWaitPhase string) bool {
	if observation == nil {
		return false
	}
	if isFinalizationPhaseName(observation.Phase) {
		return true
	}
	if !isCacheWaitPhase(observation.Phase) {
		return false
	}
	if lastNonWaitPhase != "" {
		return isFinalizationPhaseName(lastNonWaitPhase)
	}
	for i := len(observation.Phases) - 1; i >= 0; i-- {
		if name := observation.Phases[i].Name; name != "" && !isCacheWaitPhase(name) {
			return isFinalizationPhaseName(name)
		}
	}
	return false
}

func (e *nativeExecution) syncDeadlineSnapshotLocked() {
	var observation *tracker.NativeRuntimeObservation
	if e.data.Runtime != nil {
		runtime := *e.data.Runtime
		observation = &runtime
		if runtime.Phase != "" && !isCacheWaitPhase(runtime.Phase) {
			e.activeNonWaitPhase = runtime.Phase
		}
	}
	outage := !e.completionOutageDeadline.IsZero()
	pending := e.pending != nil || e.data.Outcome != ""
	pendingTerminal := e.pending != nil && (e.pending.Type == "run.finished" || e.pending.Data.Outcome != "")
	prepared := e.preparedOutcome != ""
	liveReview := e.settled && e.change != nil && e.change.VersionID != "" && e.data.Outcome == ""
	completed := observation != nil && observation.Phase == "completed"
	terminal := pendingTerminal || e.data.Outcome != "" || completed
	if !terminal && !outage && e.data.Runtime != nil {
		if liveNanos := e.liveHeartbeatAt.Load(); liveNanos > 0 {
			live := time.Unix(0, liveNanos).UTC()
			if live.After(e.data.Runtime.HeartbeatAt) {
				e.data.Runtime.HeartbeatAt = live
				observation.HeartbeatAt = live
				e.runtimeDirty = true
			}
		}
	}
	finalizingPhase := isFinalizationPhase(observation, e.activeNonWaitPhase)
	finalizing := pending || prepared || liveReview || completed || finalizingPhase || outage
	deadline := e.completionDeadline(observation)
	e.deadlineSnapshot.Store(&finalizationDeadlineSnapshot{
		deadline:   deadline,
		outage:     outage,
		liveReview: liveReview,
		finalizing: finalizing,
		terminal:   terminal,
	})
}

func (e *nativeExecution) markTerminalDeadlineSnapshotLocked() {
	for {
		cur := e.deadlineSnapshot.Load()
		if cur != nil && cur.terminal {
			return
		}
		var next finalizationDeadlineSnapshot
		if cur != nil {
			next = *cur
		}
		next.terminal = true
		if e.deadlineSnapshot.CompareAndSwap(cur, &next) {
			return
		}
	}
}

func (e *nativeExecution) recordLiveHeartbeatAt(at time.Time) {
	nanos := at.UTC().UnixNano()
	if nanos <= 0 {
		return
	}
	for {
		current := e.liveHeartbeatAt.Load()
		if nanos <= current {
			return
		}
		if e.liveHeartbeatAt.CompareAndSwap(current, nanos) {
			return
		}
	}
}

func (e *nativeExecution) advanceLockedOutHeartbeat(at time.Time) {
	if e.scheduler == nil || e.scheduler.leaseTTL <= 0 || at.IsZero() {
		return
	}
	for {
		snap := e.deadlineSnapshot.Load()
		if snap == nil || !snap.finalizing || snap.terminal || snap.outage {
			return
		}
		nextDeadline := at.Add(e.scheduler.leaseTTL)
		if !nextDeadline.After(snap.deadline) {
			return
		}
		updated := *snap
		updated.deadline = nextDeadline
		if e.deadlineSnapshot.CompareAndSwap(snap, &updated) {
			e.recordLiveHeartbeatAt(at)
			return
		}
	}
}

func (e *nativeExecution) completionDeadline(observation *tracker.NativeRuntimeObservation) time.Time {
	if !e.completionOutageDeadline.IsZero() {
		return e.completionOutageDeadline
	}
	if observation != nil && !observation.HeartbeatAt.IsZero() {
		return observation.HeartbeatAt.Add(e.scheduler.leaseTTL)
	}
	if !e.preparedAt.IsZero() {
		return e.preparedAt.Add(e.scheduler.leaseTTL)
	}
	if !e.claim.lease.ExpiresAt.IsZero() {
		return e.claim.lease.ExpiresAt
	}
	return time.Time{}
}

func (e *nativeExecution) expireCompletedRuntimeLocked(ctx context.Context, outage bool) (error, bool) {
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
	return err, e.data.Outcome != ""
}

type executionLifecycle int

const (
	executionLifecycleRunning executionLifecycle = iota
	executionLifecycleExited
	executionLifecycleFinalizing
)

func (e *nativeExecution) classifyLifecycle(lost, pending, prepared, liveReview, completedOwner bool) executionLifecycle {
	if lost {
		return executionLifecycleExited
	}
	if pending || prepared || liveReview || completedOwner {
		return executionLifecycleFinalizing
	}
	return executionLifecycleRunning
}

func (e *nativeExecution) activeWorkerDead(now time.Time, observation *tracker.NativeRuntimeObservation, localWorker bool) (*tracker.NativeAttemptWorker, bool, error) {
	e.workerLaunchMu.Lock()
	var worker *tracker.NativeAttemptWorker
	workerExited := e.workerExited
	workerExitedAt := e.workerExitedAt
	workerDeadAt := e.workerDeadAt
	if e.worker != nil {
		copyWorker := *e.worker
		worker = &copyWorker
	}
	e.workerLaunchMu.Unlock()
	if worker == nil {
		if localWorker {
			return nil, false, nil
		}
		if observation != nil && !observation.HeartbeatAt.IsZero() && !now.Before(observation.HeartbeatAt.Add(e.silentWindow())) {
			return nil, true, errors.New("attempt execution silent with no active worker")
		}
		return nil, false, nil
	}
	lastHeartbeat := worker.StartedAt
	if observation != nil && !observation.HeartbeatAt.IsZero() {
		lastHeartbeat = observation.HeartbeatAt
	}
	exitReference := func(recorded time.Time) time.Time {
		ref := lastHeartbeat
		if !recorded.IsZero() && (ref.IsZero() || recorded.Before(ref)) {
			ref = recorded
		}
		return ref
	}
	if workerExited {
		ref := exitReference(workerExitedAt)
		if ref.IsZero() || !now.Before(ref.Add(e.exitGrace())) {
			return worker, true, errors.New("attempt worker process exited")
		}
		return nil, false, nil
	}
	observed, err := observeAttemptWorkers([]procgroup.Identity{{
		PID:       int(worker.PID),
		GroupID:   int(worker.PGID),
		StartedAt: worker.StartedAt,
	}})
	if err != nil || len(observed) != 1 {
		return nil, false, nil
	}
	o := observed[0]
	if o.Stale || !o.Alive {
		if workerDeadAt.IsZero() {
			e.workerLaunchMu.Lock()
			if e.worker != nil && *e.worker == *worker && e.workerDeadAt.IsZero() {
				e.workerDeadAt = now
			}
			workerDeadAt = e.workerDeadAt
			e.workerLaunchMu.Unlock()
		}
		ref := exitReference(workerDeadAt)
		if ref.IsZero() || !now.Before(ref.Add(e.exitGrace())) {
			return worker, true, errors.New("attempt worker process exited")
		}
		return nil, false, nil
	}
	return nil, false, nil
}

func (e *nativeExecution) confirmActiveWorkerStillLive(worker *tracker.NativeAttemptWorker, now time.Time) bool {
	e.workerLaunchMu.Lock()
	var sameWorker bool
	if worker == nil {
		sameWorker = e.worker == nil
	} else {
		sameWorker = e.worker != nil && *e.worker == *worker
	}
	e.workerLaunchMu.Unlock()
	if !sameWorker {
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
	if worker == nil && (e.data.Runtime == nil || e.data.Runtime.HeartbeatAt.IsZero() || now.Before(e.data.Runtime.HeartbeatAt.Add(e.silentWindow()))) {
		return false
	}
	return true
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
	if e.classifyLifecycle(lost, false, false, false, false) == executionLifecycleExited {
		return executioncontract.ExecutionState{Override: -1}, nil
	}
	now := e.scheduler.now()
	e.diagnosticMu.Lock()
	opPending := e.diagnostic.OperationPending
	opStartedAt := e.diagnostic.OperationStartedAt
	if opStartedAt.IsZero() {
		opStartedAt = e.diagnostic.OperationObservedAt
	}
	e.diagnosticMu.Unlock()
	e.workerLaunchMu.Lock()
	workerExited := e.workerExited
	e.workerLaunchMu.Unlock()
	opActive := opPending && !workerExited && !opStartedAt.IsZero() && now.Before(opStartedAt.Add(e.silentWindow()))
	if !e.mu.TryLock() {
		if !controller && !localWorker && !reviewing && !opActive {
			if e.completionOwner.Load() || e.preparedPublisher.Load() {
				return executioncontract.ExecutionState{Override: -1}, orchestrator.ErrSchedulingClaimAwaitingDelivery
			}
			return executioncontract.ExecutionState{Override: -1}, nil
		}
		snap := e.deadlineSnapshot.Load()
		if snap != nil && snap.finalizing && !snap.deadline.IsZero() && !now.Before(snap.deadline) {
			if controller {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, errors.New("finalization deadline expired")))
			}
			return executioncontract.ExecutionState{Override: -1}, nil
		}
		if controller && (snap == nil || (!snap.outage && !snap.terminal)) {
			var lockedObs *tracker.NativeRuntimeObservation
			if snap != nil && !snap.deadline.IsZero() && e.scheduler != nil && e.scheduler.leaseTTL > 0 {
				lockedObs = &tracker.NativeRuntimeObservation{HeartbeatAt: snap.deadline.Add(-e.scheduler.leaseTTL)}
			}
			if _, dead, reason := e.activeWorkerDead(now, lockedObs, localWorker); dead {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
				return executioncontract.ExecutionState{Override: -1}, nil
			}
		}
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	e.syncDeadlineSnapshotLocked()
	pending := e.pending != nil || e.data.Outcome != ""
	prepared := e.preparedOutcome != ""
	landed := e.landed
	if e.data.Runtime != nil {
		runtime := *e.data.Runtime
		observation = &runtime
	}
	outage := !e.completionOutageDeadline.IsZero()
	liveReview := reviewing && e.settled && e.change != nil && e.change.VersionID != "" && e.data.Outcome == ""
	completedOwner := (controller || localWorker) && observation != nil && observation.Phase == "completed"
	finalizingOwner := (controller || localWorker) && isFinalizationPhase(observation, e.activeNonWaitPhase)
	lifecycle := e.classifyLifecycle(lost, pending, prepared, liveReview, completedOwner || finalizingOwner)
	if lifecycle == executionLifecycleRunning {
		if opActive {
			e.mu.Unlock()
			return executioncontract.ExecutionState{Override: 1}, nil
		}
		if controller {
			e.mu.Unlock()
			if worker, dead, reason := e.activeWorkerDead(now, observation, localWorker); dead && e.confirmActiveWorkerStillLive(worker, now) {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
				return executioncontract.ExecutionState{Override: -1}, nil
			}
			return executioncontract.ExecutionState{Override: 1}, nil
		}
	}
	if liveReview {
		deadline := e.completionDeadline(observation)
		if !deadline.IsZero() && !now.Before(deadline) {
			var err error
			if !pending && prepared && observation != nil && observation.Phase == "completed" {
				err, _ = e.expireCompletedRuntimeLocked(ctx, outage)
			}
			e.mu.Unlock()
			if controller {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, errors.New("review finalization deadline expired")))
			}
			return executioncontract.ExecutionState{Override: -1}, err
		}
		e.mu.Unlock()
		if !outage && controller {
			if _, dead, reason := e.activeWorkerDead(now, observation, localWorker); dead {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
				return executioncontract.ExecutionState{Override: -1}, nil
			}
		}
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	if pending || prepared {
		deadline := e.completionDeadline(observation)
		if (controller || localWorker) && !deadline.IsZero() && now.Before(deadline) {
			e.mu.Unlock()
			if !pending && !outage && !opActive && controller && (observation == nil || observation.Phase != "completed") {
				if worker, dead, reason := e.activeWorkerDead(now, observation, localWorker); dead && e.confirmActiveWorkerStillLive(worker, now) {
					e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
					return executioncontract.ExecutionState{Override: -1}, nil
				}
			}
			return executioncontract.ExecutionState{Override: 1}, nil
		}
		if !controller && !localWorker && (e.completionOwner.Load() || pending || !deadline.IsZero() && now.Before(deadline)) {
			e.mu.Unlock()
			return executioncontract.ExecutionState{Override: -1}, orchestrator.ErrSchedulingClaimAwaitingDelivery
		}
		var err error
		if !pending && observation != nil && observation.Phase == "completed" {
			err, _ = e.expireCompletedRuntimeLocked(ctx, outage)
		}
		e.mu.Unlock()
		if controller {
			e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, errors.New("completion finalization deadline expired")))
		}
		return executioncontract.ExecutionState{Override: -1}, err
	}
	if finalizingOwner {
		deadline := e.completionDeadline(observation)
		if !deadline.IsZero() && !now.Before(deadline) {
			e.mu.Unlock()
			if controller {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, errors.New("finalization deadline expired")))
			}
			return executioncontract.ExecutionState{Override: -1}, nil
		}
		e.mu.Unlock()
		if !opActive && controller {
			if worker, dead, reason := e.activeWorkerDead(now, observation, localWorker); dead && e.confirmActiveWorkerStillLive(worker, now) {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, reason))
				return executioncontract.ExecutionState{Override: -1}, nil
			}
		}
		return executioncontract.ExecutionState{Override: 1}, nil
	}
	if completedOwner {
		deadline := e.completionDeadline(observation)
		if !outage && !deadline.IsZero() && now.Before(deadline) {
			e.mu.Unlock()
			return executioncontract.ExecutionState{Override: 1}, nil
		}
	}
	if observation != nil && observation.Phase == "completed" {
		deadline := e.completionDeadline(observation)
		if deadline.IsZero() || !now.Before(deadline) {
			err, _ := e.expireCompletedRuntimeLocked(ctx, outage)
			e.mu.Unlock()
			if controller {
				e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, errors.New("completed worker runtime expired before finalization")))
			}
			return executioncontract.ExecutionState{Override: -1}, err
		}
	}
	e.mu.Unlock()

	return executioncontract.ExecutionState{LocalWorker: localWorker, Landed: landed, Observation: observation}, nil
}
func (e *nativeExecution) CompletionData() tracker.NativeRunData {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.data
}
func (e *nativeExecution) FinishPrepared(ctx context.Context, reason string) error {
	if err := e.ensureProviderRetired(ctx); err != nil {
		return err
	}
	if e.claim.source == nil || e.claim.lease.ID == "" || e.claim.lease.FencingToken == 0 {
		return nil
	}
	return e.finishPrepared(ctx, reason)
}

func (e *nativeExecution) ensureProviderRetired(ctx context.Context) error {
	e.cancelMu.Lock()
	unretired := e.unretiredProvider
	e.cancelMu.Unlock()
	if !unretired {
		return nil
	}
	if err := e.drainRetainedClosers(ctx); err != nil {
		return err
	}
	verified := false
	e.workerLaunchMu.Lock()
	var worker *tracker.NativeAttemptWorker
	workerExited := e.workerExited
	if e.worker != nil {
		copyWorker := *e.worker
		worker = &copyWorker
	}
	e.workerLaunchMu.Unlock()
	if worker != nil {
		if !workerExited {
			observed, err := observeAttemptWorkers([]procgroup.Identity{{
				PID:       int(worker.PID),
				GroupID:   int(worker.PGID),
				StartedAt: worker.StartedAt,
			}})
			if err != nil {
				return err
			}
			if len(observed) != 1 || !observed[0].GroupObserved || observed[0].Alive || observed[0].Stale {
				return runner.ErrProviderSessionUnretired
			}
			e.workerLaunchMu.Lock()
			if e.worker != nil && *e.worker == *worker {
				e.workerExited = true
			}
			e.workerLaunchMu.Unlock()
		}
		verified = true
	}
	if e.claim.source != nil {
		e.mu.Lock()
		attemptID := e.data.AttemptID
		e.mu.Unlock()
		if attemptID != "" {
			stopped, err := e.claim.source.NativeClient().ReleasedProvidersStopped(ctx, attemptID)
			if err != nil {
				return err
			}
			if !stopped {
				return runner.ErrProviderSessionUnretired
			}
			verified = true
		}
	}
	if !verified {
		return runner.ErrProviderSessionUnretired
	}
	e.workerMu.Lock()
	hasWorkers := len(e.workers) > 0 || len(e.retainedClosers) > 0
	e.cancelMu.Lock()
	if hasWorkers {
		e.cancelMu.Unlock()
		e.workerMu.Unlock()
		return runner.ErrProviderSessionUnretired
	}
	e.unretiredProvider = false
	e.cancelMu.Unlock()
	e.workerMu.Unlock()
	return nil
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
