package nativechange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange/usage"
	"github.com/digitaldrywood/detent/internal/hubclient/publication"
	"github.com/digitaldrywood/detent/internal/hubclient/runtimeevidence"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nativeExecution struct {
	phaseSource           *tracker.NativePhaseReceipt
	phasePlanDigest       string
	phaseReservation      atomic.Pointer[providercapacity.Reservation]
	phaseCapacityProbe    atomic.Pointer[providercapacity.Outage]
	phaseCapacityProbeSet atomic.Bool
	preStartRefusal       atomic.Pointer[tracker.NativePreStartRefusal]
	completionOwner       atomic.Bool
	preparedPublisher     atomic.Bool
	recovery              atomic.Pointer[tracker.NativeRecovery]
	stepIssue             *tracker.NativeIssue
	stepReviews           *tracker.ChangeDetail
	stepDiscussion        []tracker.NativeComment
	workerMu              sync.Mutex
	workerCloseMu         sync.Mutex
	cancelMu              sync.Mutex
	reviewDone            <-chan struct{}
	supervisorDone        <-chan struct{}
	supervisorCause       func() error
	supervisionLost       bool
	authorityLoss         error
	unretiredProvider     bool
	workers               []func(context.Context) error
	retainedClosers       []func(context.Context) error
	workerLauncher        func(context.Context, runner.RunRequest) (runner.RunResult, error)
	reasonGenerator       runner.DependencyReasonGenerator
	reasonRefreshWG       sync.WaitGroup
	diagnostic            runnerauth.DiagnosticAttempt
	diagnosticMu          sync.Mutex
	reconnecting          bool
	activeStartIdentity   *tracker.NativeExecutionIdentity
	validation            *gate.CommandResult
	usageStartedAt        time.Time
	usageSources          []tracker.NativeUsage
	acceptedUsage         []tracker.NativeUsage
	acceptedSourceTargets map[string]string
	pendingSourceTargets  map[string]string
	pendingUsageChunks    [][]tracker.NativeUsage
	artifacts             nativeArtifacts
	scheduler             *executionAuthority
	claim                 nativeClaim
	mu                    sync.Mutex
	data                  tracker.NativeRunData
	evidenceSource        func(context.Context, string) (runner.ValidationEvidence, error)
	integrationSource     func(context.Context, tracker.ChangeVersion, string) (workspace.LandResult, error)
	publicationSource     func(context.Context, tracker.ChangeVersion, workspace.LandOptions) (workspace.GitHubPublication, error)
	publication           *tracker.NativePRPublication
	rejected              *tracker.NativeRunEvent
	pending               *tracker.NativeRunEvent
	observations          []tracker.NativeRunEvent
	cancel                context.CancelCauseFunc
	// diffSource computes the stored attempt diff the execution posts before
	// every checkpoint and before the finish. It is
	// nil for a run with no worktree to describe.
	diffSource runner.AttemptDiffSource
	// lastDiff is the most recent diff the source produced.
	lastDiff              *tracker.AttemptDiffRequest
	pendingCheckpointDiff *tracker.AttemptDiffRequest
	deferredCheckpoint    *checkpoint.DeferredRunCheckpoint
	// storedSeq is the run event sequence whose diff the hub last stored, so
	// the finish can tell its final diff was received.
	storedSeq int64
	// worktreeState is the last checkpoint's worktree state. Only a clean or
	// unpushed worktree is settled; dirty work takes the ordinary path.
	worktreeState            string
	worktreeHead             string
	landing                  bool
	conversationContinuation bool
	conversationReady        chan struct{}
	settled                  bool
	landed                   bool
	change                   *runner.NativeChange
	finalizationSource       *tracker.NativeChangeReference
	finalizationAttempt      string
	completionOutageDeadline time.Time
	preparedAt               time.Time
	preparedOutcome          string
	preparedMessage          string
	preparedDisposition      *tracker.NativeDisposition
	preparedFailure          *tracker.NativeTerminalFailure
	preparedRoundVerdict     *progresscheck.RoundInput
	retryReceipt             *tracker.NativeRetryReceipt
	preProviderRefusal       error
	runtimeDirty             bool
	runtimeSupported         *bool
	runtimePublishedAt       time.Time
	// repository is the https URL of the checkout's origin, which a published
	// version names; empty when the remote cannot be named that way.
	repository            string
	changeSource          func(context.Context, string, string) (tracker.ChangeSourceCapture, error)
	retainedSource        *tracker.ChangeSourceCapture
	sourceRequired        bool
	recoveredSource       *tracker.NativeChangeReference
	pendingVersionPublish *checkpoint.PendingVersionPublish
	lastVersionPublish    *checkpoint.PendingVersionPublish
	publicationGeneration int64
	mergeResolution       bool
	releaseDelivery       *tracker.ReleaseDeliveryStatus
	deadlineSnapshot      atomic.Pointer[finalizationDeadlineSnapshot]
	liveHeartbeatAt       atomic.Int64
	activeNonWaitPhase    string

	workerLaunchMu      sync.Mutex
	worker              *tracker.NativeAttemptWorker
	workerExited        bool
	workerExitedAt      time.Time
	workerDeadAt        time.Time
	workerFromRecovery  bool
	workerBootstrapping bool
}

func (e *nativeExecution) BindReviewHandoff(done <-chan struct{}) {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	e.reviewDone = done
}

func (e *nativeExecution) RetainCompletion() {
	e.completionOwner.Store(true)
}

func (e *nativeExecution) KeepWorker(closeWorker func(context.Context) error, launch func(context.Context, runner.RunRequest) (runner.RunResult, error)) error {
	if closeWorker == nil {
		return errors.New("execution worker cleanup is required")
	}
	e.workerMu.Lock()
	defer e.workerMu.Unlock()
	e.workers = append(e.workers, closeWorker)
	if e.workerLauncher == nil {
		e.workerLauncher = launch
	}
	return nil
}

func (e *nativeExecution) WorkerLauncher() func(context.Context, runner.RunRequest) (runner.RunResult, error) {
	e.workerMu.Lock()
	defer e.workerMu.Unlock()
	return e.workerLauncher
}

func (e *nativeExecution) hasWorkers() bool {
	e.workerMu.Lock()
	defer e.workerMu.Unlock()
	return len(e.workers) > 0 || len(e.retainedClosers) > 0
}

func (e *nativeExecution) CloseWorkers(ctx context.Context) error {
	if e.scheduler != nil {
		defer e.scheduler.cleanupNativeClaim(context.WithoutCancel(ctx), string(e.claim.lease.WorkItemID), e.claim.lease.FencingToken)
	}
	err := e.closeWorkersOnly(ctx)
	e.mu.Lock()
	waitReason := e.reasonGenerator != nil
	e.mu.Unlock()
	if waitReason {
		e.reasonRefreshWG.Wait()
	}
	return err
}

func (e *nativeExecution) closeWorkersOnly(ctx context.Context) error {
	e.workerCloseMu.Lock()
	defer e.workerCloseMu.Unlock()
	e.workerMu.Lock()
	retainedCount := len(e.retainedClosers)
	activeCount := len(e.workers)
	workers := make([]func(context.Context) error, 0, retainedCount+activeCount)
	workers = append(workers, e.retainedClosers...)
	workers = append(workers, e.workers...)
	e.workerMu.Unlock()
	if len(workers) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, terminalWorkerCloseTimeout)
	defer cancel()
	recorded := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(recorded)
		e.cancelMu.Lock()
		e.supervisionLost = true
		e.cancelMu.Unlock()
		e.cancelExecution(errors.Join(runner.ErrWorkerProcessReap, context.Cause(ctx)))
	})
	defer func() {
		if !stop() {
			<-recorded
		}
	}()
	var pending []func(context.Context) error
	var failures []error
	for _, closeWorker := range workers {
		if err := closeWorker(ctx); err != nil {
			pending = append(pending, closeWorker)
			failures = append(failures, err)
		}
	}
	e.workerMu.Lock()
	e.retainedClosers = append(pending, e.retainedClosers[retainedCount:]...)
	if len(e.workers) > activeCount {
		e.workers = append([]func(context.Context) error(nil), e.workers[activeCount:]...)
	} else {
		e.workers = nil
	}
	e.cancelMu.Lock()
	if len(e.workers) == 0 && len(e.retainedClosers) == 0 {
		e.workerLauncher = nil
		e.unretiredProvider = false
	}
	if len(failures) > 0 {
		e.supervisionLost = true
	}
	e.cancelMu.Unlock()
	e.workerMu.Unlock()
	return errors.Join(failures...)
}

func (e *nativeExecution) drainRetainedClosers(ctx context.Context) error {
	if !e.workerCloseMu.TryLock() {
		return runner.ErrProviderSessionUnretired
	}
	defer e.workerCloseMu.Unlock()
	e.workerMu.Lock()
	retained := append([]func(context.Context) error(nil), e.retainedClosers...)
	retainedCount := len(retained)
	activeCount := len(e.workers)
	e.workerMu.Unlock()
	if retainedCount > 0 {
		closeCtx, cancel := context.WithTimeout(ctx, terminalWorkerCloseTimeout)
		defer cancel()
		var pending []func(context.Context) error
		var failures []error
		for _, closeWorker := range retained {
			if err := closeWorker(closeCtx); err != nil {
				pending = append(pending, closeWorker)
				failures = append(failures, err)
			}
		}
		e.workerMu.Lock()
		e.retainedClosers = append(pending, e.retainedClosers[retainedCount:]...)
		activeCount = len(e.workers)
		remainingRetained := len(e.retainedClosers)
		e.cancelMu.Lock()
		if activeCount == 0 && remainingRetained == 0 {
			e.workerLauncher = nil
		}
		if len(failures) > 0 {
			e.supervisionLost = true
		}
		e.cancelMu.Unlock()
		e.workerMu.Unlock()
		if len(failures) > 0 {
			return fmt.Errorf("%w: %w", runner.ErrProviderSessionUnretired, errors.Join(failures...))
		}
		if remainingRetained > 0 {
			return runner.ErrProviderSessionUnretired
		}
	}
	if activeCount > 0 {
		return runner.ErrProviderSessionUnretired
	}
	return nil
}

func (e *nativeExecution) Recovery() tracker.NativeRecovery {
	recovery := e.claim.recovery
	if current := e.recovery.Load(); current != nil {
		recovery = *current
	}
	recovery.Lease = e.claim.lease
	return recovery
}

func (e *nativeExecution) claimSnapshot() (time.Time, <-chan struct{}, bool) {
	claim, ok := e.scheduler.host.ExecutionClaim(string(e.claim.lease.WorkItemID))
	if !ok || claim.Lost || claim.Lease.ID != e.claim.lease.ID || claim.Lease.FencingToken != e.claim.lease.FencingToken {
		return time.Time{}, nil, false
	}
	return claim.Deadline, claim.LeaseChanged, true
}

func (e *nativeExecution) claimActive() bool {
	deadline, _, ok := e.claimSnapshot()
	return ok && e.scheduler.now().Before(deadline)
}

func (e *nativeExecution) localAuthorityLoss() error {
	e.cancelMu.Lock()
	loss, cause := e.authorityLoss, e.supervisorCause
	e.cancelMu.Unlock()
	if loss != nil {
		return loss
	}
	if cause != nil {
		if err := cause(); errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			return err
		}
	}
	return nil
}

func (e *nativeExecution) ExecutionAuthorityError() error {
	if err := e.localAuthorityLoss(); err != nil {
		return err
	}
	if !e.claimActive() {
		return runner.ErrExecutionAuthorityUnavailable
	}
	return nil
}

func (e *nativeExecution) RejectMutationAuthority(ctx context.Context, err error) error {
	return e.unavailable(e.scheduler.nativeClaimError(ctx, string(e.claim.lease.WorkItemID), e.claim.lease.FencingToken, err))
}

func (e *nativeExecution) recordPreProviderRefusal(err error) {
	if err == nil {
		return
	}
	e.cancelMu.Lock()
	if e.preProviderRefusal == nil {
		e.preProviderRefusal = err
	}
	e.cancelMu.Unlock()
}

func (e *nativeExecution) preProviderRefusalError() error {
	e.cancelMu.Lock()
	err := e.preProviderRefusal
	e.cancelMu.Unlock()
	return err
}

func (e *nativeExecution) PreProviderRefusal() bool {
	if e.preProviderRefusalError() == nil {
		return false
	}
	e.mu.Lock()
	preProvider := e.data.Identity == nil
	e.mu.Unlock()
	return preProvider
}

func (e *nativeExecution) RetryReceipt() *tracker.NativeRetryReceipt {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.retryReceipt == nil {
		return nil
	}
	receipt := *e.retryReceipt
	return &receipt
}

func preProviderRefusalErrorClass(err error) string {
	code := diagnosticErrorCode(err)
	if code != "" && code != "unavailable" {
		return code
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "provider reservation is missing"):
		return "provider_reservation_missing"
	case strings.Contains(msg, "provider capacity decreased"):
		return "provider_capacity_decreased"
	case strings.Contains(msg, "local provider account or backend capability changed"), strings.Contains(msg, "local provider account or model capability changed"):
		return "provider_capability_changed"
	case strings.Contains(msg, "hub returned a different phase provider reservation"):
		return "provider_phase_reservation_mismatch"
	default:
		return "provider_reservation_refused"
	}
}

func (e *nativeExecution) fencePreProviderPublication(ctx context.Context) context.Context {
	return api.WithRequestFence(ctx, nil, func() error {
		if !e.claimActive() {
			return runner.ErrExecutionAuthorityUnavailable
		}
		return nil
	})
}

func (e *nativeExecution) fenceRunPublication(ctx context.Context) context.Context {
	e.cancelMu.Lock()
	done := e.supervisorDone
	e.cancelMu.Unlock()
	return api.WithRequestFence(ctx, done, func() error {
		if err := e.ExecutionAuthorityError(); err != nil {
			return err
		}
		if err := api.MutationEffectError(ctx); errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			return err
		}
		return nil
	})
}

func (e *nativeExecution) Guard(ctx context.Context) (context.Context, func(), error) {
	if err := e.Validate(ctx); err != nil {
		return ctx, func() {}, err
	}
	live, cancelLive := context.WithCancelCause(ctx)
	cancel := func(cause error) {
		e.cancelMu.Lock()
		cause = e.retainAuthorityLossLocked(cause)
		e.cancelMu.Unlock()
		cancelLive(cause)
	}
	guarded := api.WithExecutionMutationAuthority(live, e.claim.source.NativeClient().Scope(), e.claim.lease, e)
	e.cancelMu.Lock()
	if e.unretiredProvider {
		e.cancelMu.Unlock()
		cancel(runner.ErrProviderSessionUnretired)
		return guarded, func() {}, runner.ErrProviderSessionUnretired
	}
	if e.supervisionLost || e.authorityLoss != nil {
		cause := e.authorityLoss
		e.cancelMu.Unlock()
		if cause == nil {
			cause = errors.Join(runner.NewCancellationCause(runner.ErrExecutionAuthorityUnavailable, "runner.execution_lease"), runner.ErrExecutionAuthorityUnavailable)
		}
		cancelLive(cause)
		return guarded, func() {}, cause
	}
	e.cancel = cancelLive
	e.supervisorDone = guarded.Done()
	e.supervisorCause = func() error { return context.Cause(guarded) }
	e.cancelMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var routingChanged <-chan struct{}
		for {
			if e.scheduler.client.Enrolled() {
				availability, changed, err := e.scheduler.client.AvailabilityState()
				if err != nil {
					cancel(errors.Join(runner.ErrExecutionAuthorityUnavailable, err))
					return
				}
				if changed != routingChanged {
					deadline, err := availability.Deadline(e.scheduler.now())
					if err != nil {
						cancel(errors.Join(runner.ErrExecutionAuthorityUnavailable, err))
						return
					}
					e.scheduler.host.SetExecutionAvailability(e.claim.lease, deadline)
					routingChanged = changed
				}
			}
			leaseDeadline, leaseChanged, ok := e.claimSnapshot()
			if !ok {
				cancel(runner.ErrExecutionAuthorityUnavailable)
				return
			}
			now := e.scheduler.now()
			wait := leaseDeadline.Sub(now)
			if wait <= 0 {
				cancel(runner.ErrExecutionAuthorityUnavailable)
				return
			}
			if deadline := e.AvailabilityDeadline(); !deadline.IsZero() {
				untilDeadline := deadline.Sub(now)
				if untilDeadline <= 0 {
					cancel(runner.NewCancellationCause(context.Canceled, "runner.availability"))
					return
				}
				wait = min(wait, untilDeadline)
			}
			timer := time.NewTimer(wait)
			select {
			case <-guarded.Done():
				timer.Stop()
				return
			case <-leaseChanged:
				timer.Stop()
			case <-routingChanged:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
	return guarded, func() {
		e.cancelMu.Lock()
		if e.supervisorDone == guarded.Done() {
			cause := e.retainAuthorityLossLocked(context.Cause(guarded))
			e.supervisionLost = e.supervisionLost || supervisorLost(cause)
			e.supervisorDone = nil
			e.supervisorCause = nil
			e.cancel = nil
		}
		cancelLive(context.Canceled)
		e.cancelMu.Unlock()
		<-done
		e.scheduler.cleanupNativeClaim(context.WithoutCancel(ctx), string(e.claim.lease.WorkItemID), e.claim.lease.FencingToken)
	}, nil
}

func supervisorLost(cause error) bool {
	return cause != nil && !errors.Is(cause, runner.ErrOperatorStopped) && !runner.IsAvailabilityInterruption(cause) && !runner.UnretiredProviderSession(cause)
}

func (e *nativeExecution) unavailable(err error) error {
	cause := errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
	e.cancelExecution(cause)
	return cause
}

func (e *nativeExecution) cancelExecution(cause error) {
	e.cancelMu.Lock()
	cause = e.retainAuthorityLossLocked(cause)
	cancel := e.cancel
	e.cancelMu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func (e *nativeExecution) retainAuthorityLossLocked(cause error) error {
	if !errors.Is(cause, runner.ErrExecutionAuthorityUnavailable) {
		return cause
	}
	if e.authorityLoss == nil {
		e.authorityLoss = errors.Join(runner.NewCancellationCause(cause, "runner.execution_lease"), cause)
	}
	return e.authorityLoss
}

func (e *nativeExecution) executionError(ctx context.Context, err error) error {
	if nativeAuthorityLost(err) {
		err = e.scheduler.nativeClaimError(ctx, string(e.claim.lease.WorkItemID), e.claim.lease.FencingToken, err)
	}
	if errors.Is(err, orchestrator.ErrSchedulingClaimLost) {
		return errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
	}
	return err
}

func (e *nativeExecution) Validate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return e.validationError(ctx, errors.Join(err, context.Cause(ctx)))
	}
	if err := e.localAuthorityLoss(); err != nil {
		return err
	}
	if !e.claimActive() {
		return e.validationError(ctx, runner.ErrExecutionAuthorityUnavailable)
	}
	if err := e.scheduler.checkClaimPolicy(ctx, string(e.claim.lease.WorkItemID), e.claim.lease.PolicyID); err != nil {
		return e.validationError(ctx, err)
	}
	return nil
}

func (e *nativeExecution) renew(ctx context.Context, capacity int) error {
	return e.scheduler.host.RenewExecution(ctx, e.claim.lease, capacity)
}

func (e *nativeExecution) validationError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	err = e.scheduler.nativeClaimError(ctx, string(e.claim.lease.WorkItemID), e.claim.lease.FencingToken, err)
	err = e.executionError(ctx, err)
	if errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
		return e.unavailable(err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, runner.ErrProviderSessionUnretired) {
		return err
	}
	if !nativeTransportUnavailable(err) {
		return e.unavailable(err)
	}
	slog.Default().Warn("native validation unavailable", "work_item", e.claim.lease.WorkItemID, "error", err)
	return nil
}

func (e *nativeExecution) Start(ctx context.Context, identity tracker.NativeExecutionIdentity) error {
	return e.start(ctx, identity, false)
}

func (e *nativeExecution) StartPhased(ctx context.Context, identity tracker.NativeExecutionIdentity) error {
	return e.start(ctx, identity, true)
}

func (e *nativeExecution) start(ctx context.Context, identity tracker.NativeExecutionIdentity, phased bool) (startErr error) {
	if !phased {
		if err := e.validateProviderStart(ctx, identity); err != nil {
			return err
		}
	}
	defer func() {
		if startErr == nil {
			e.mu.Lock()
			if e.conversationReady != nil {
				close(e.conversationReady)
				e.conversationReady = nil
			}
			e.mu.Unlock()
			e.refreshReasons(ctx, false)
		}
	}()
	e.mu.Lock()
	if e.workerBootstrapping {
		e.data.Identity = &identity
		e.workerBootstrapping = false
		if e.data.Runtime != nil && e.data.Runtime.WorkerLaunch != nil {
			runtime, launch := *e.data.Runtime, *e.data.Runtime.WorkerLaunch
			launch.Bootstrap = false
			runtime.WorkerLaunch = &launch
			e.data.Runtime = &runtime
		}
		e.mu.Unlock()
		return nil
	}
	if e.data.Identity != nil && e.data.Sequence > 0 {
		if e.reconnecting {
			e.mu.Unlock()
			if err := e.Validate(ctx); err != nil {
				return err
			}
			e.mu.Lock()
		}
		defer e.mu.Unlock()
		currentIdentity := *e.data.Identity
		if e.activeStartIdentity != nil {
			currentIdentity = *e.activeStartIdentity
		}
		if currentIdentity != identity {
			if !e.matchesReservedPhaseTransition(currentIdentity, identity) {
				return errors.New("native execution identity changed during an attempt")
			}
			accepted := identity
			e.activeStartIdentity = &accepted
		}
		if e.reconnecting {
			e.data.Outcome = ""
			observation := &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: e.scheduler.now().UTC()}
			if e.data.Runtime != nil && e.data.Runtime.Landing != nil && e.data.Runtime.Landing.Waiting {
				landing := *e.data.Runtime.Landing
				landing.FromState, landing.TargetState = "", ""
				observation.Landing = &landing
			}
			e.data.Runtime = observation
			e.data.Finalization = nil
			e.data.TerminalFailure = nil
			e.data.Disposition = nil
			e.data.CompletionBody = ""
			if err := e.append(ctx, "run.observed", "", nil); err != nil {
				return err
			}
			e.reconnecting = false
		}
		return e.flush(ctx)
	}
	e.mu.Unlock()
	if err := e.Validate(ctx); err != nil {
		return err
	}
	issue, err := e.claim.source.NativeClient().Issue(ctx, e.claim.lease.WorkItemID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.data.Identity != nil {
		if *e.data.Identity != identity {
			return errors.New("native execution identity changed during an attempt")
		}
		return e.flush(ctx)
	}
	e.data.Identity = &identity
	if reservation := e.ProviderCapacity(); phased && reservation != nil && reservation.Role == runner.RolePlan {
		observation := tracker.NativeRuntimeObservation{HeartbeatAt: e.scheduler.now().UTC()}
		if e.data.Runtime != nil {
			observation = *e.data.Runtime
		}
		observation.Phase = "planning"
		e.data.Runtime = &observation
	}
	recovery := e.Recovery()
	recovery.Issue.State = issue.State
	e.recovery.Store(&recovery)
	return e.append(ctx, "run.started", "", nil)
}

func (e *nativeExecution) matchesReservedPhaseTransition(current, identity tracker.NativeExecutionIdentity) bool {
	reservation := e.ProviderCapacity()
	if reservation == nil || reservation.Role == "" || reservation.Role == current.Role {
		return false
	}
	if identity.Role != reservation.Role || identity.Backend != reservation.Backend {
		return false
	}
	if reservation.Model != "" && identity.Model != reservation.Model && (reservation.Model != "provider_default" || identity.Model != "") {
		return false
	}
	return true
}

func (e *nativeExecution) Checkpoint(ctx context.Context, checkpoint tracker.NativeCheckpoint) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	checkpoint.Publication = nil
	if e.data.Identity == nil {
		e.invalidateCommitDiff()
		e.captureCheckpointDiff(ctx)
		return nil
	}
	flushErr := e.flush(ctx)
	if flushErr != nil && !nativeTransportUnavailable(flushErr) {
		return flushErr
	}
	previous := e.data.Handoff
	if e.pending != nil && e.pending.Data.Handoff != nil {
		previous = e.pending.Data.Handoff
	}
	if e.deferredCheckpoint != nil {
		previous = &e.deferredCheckpoint.Handoff
	}
	checkpoint = preservePublicationCheckpoint(previous, e.publication, checkpoint)
	e.invalidateCommitDiff()
	e.worktreeState = checkpoint.WorktreeState
	e.worktreeHead = checkpoint.HeadSHA
	if flushErr != nil {
		e.deferCheckpoint(ctx, checkpoint)
		slog.Default().Warn("native checkpoint publication unavailable", "work_item", e.claim.lease.WorkItemID, "error", flushErr)
		return nil
	}
	prior, err := json.Marshal(e.data.Handoff)
	if err != nil {
		return err
	}
	current, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	if string(prior) == string(current) {
		e.captureCheckpointDiff(ctx)
		return nil
	}
	if err := e.appendFlushedEvent(ctx, "run.checkpointed", "", &checkpoint, nil, false, nil); err != nil {
		if nativeTransportUnavailable(err) {
			slog.Default().Warn("native checkpoint publication unavailable", "work_item", e.claim.lease.WorkItemID, "error", err)
			return nil
		}
		return err
	}
	return nil
}

func (e *nativeExecution) deferCheckpoint(ctx context.Context, handoff tracker.NativeCheckpoint) {
	if handoff.Change != nil {
		handoff.Change = new(*handoff.Change)
	}
	diff := e.captureCheckpointDiff(ctx)
	if diff != nil && diff.HeadSHA != handoff.HeadSHA {
		diff = nil
	}
	e.deferredCheckpoint = &checkpoint.DeferredRunCheckpoint{Handoff: handoff, Diff: diff}
}

func preservePublicationCheckpoint(previous *tracker.NativeCheckpoint, pub *tracker.NativePRPublication, checkpoint tracker.NativeCheckpoint) tracker.NativeCheckpoint {
	if previous.UncertainForgeEffect() && (checkpoint.EffectState == "" || checkpoint.EffectState == "none") {
		return *previous
	}
	if (checkpoint.EffectState == "" || checkpoint.EffectState == "none") &&
		confirmedPublicationCheckpointMatches(previous, pub, checkpoint.HeadSHA) {
		checkpoint.ExternalEffect = previous.ExternalEffect
		checkpoint.EffectState = previous.EffectState
		checkpoint.EffectID = previous.EffectID
		checkpoint.Change = new(*previous.Change)
		if previous.Publication != nil {
			pubCopy := *previous.Publication
			checkpoint.Publication = &pubCopy
		}
	}
	return checkpoint
}

func confirmedPublicationCheckpointMatches(previous *tracker.NativeCheckpoint, pub *tracker.NativePRPublication, headSHA string) bool {
	if previous == nil || pub == nil || headSHA == "" {
		return false
	}
	if previous.ExternalEffect != "pr_create" || previous.EffectState != "confirmed" {
		return false
	}
	if previous.HeadSHA != pub.HeadSHA || headSHA != pub.HeadSHA || previous.EffectID != pub.EffectID("pr_create") {
		return false
	}
	source := tracker.NativeChangeReference{ChangeID: pub.ChangeID, VersionID: pub.VersionID, HeadSHA: pub.HeadSHA}
	return previous.Change != nil && *previous.Change == source
}

func (e *nativeExecution) PrepareFinish(ctx context.Context, outcome, finalMessage string, failure *tracker.NativeTerminalFailure) (err error) {
	if failure != nil {
		switch kind := sessiontimeout.Kind(failure.ErrorClass); kind {
		case sessiontimeout.Idle, sessiontimeout.CommandDeadline, sessiontimeout.TurnDeadline:
			e.recordSessionTimeout(kind, failure.ObservedAt)
		}
	}
	e.mu.Lock()
	defer func() {
		if err == nil && e.preparedOutcome != "" {
			e.preparedPublisher.Store(true)
		}
		e.mu.Unlock()
	}()
	done := e.diagnosticOperation("native.prepare_finish")
	defer func() { done(err) }()
	if failure != nil {
		public := failure.Public()
		e.preparedFailure = &public
	}
	if e.preparedAt.IsZero() {
		e.preparedAt = e.scheduler.now()
	}
	e.preparedOutcome = outcome
	e.syncDeadlineSnapshotLocked()
	e.preparedMessage = finalMessage
	if len(e.preparedMessage) > 64<<10 {
		e.preparedMessage = e.preparedMessage[:64<<10]
		for !utf8.ValidString(e.preparedMessage) {
			e.preparedMessage = e.preparedMessage[:len(e.preparedMessage)-1]
		}
	}
	e.preparedDisposition = nil
	if e.ownsIssueCompletion() || e.change != nil && e.change.NoChange != nil {
		e.preparedDisposition = runner.NativeDispositionFromMessage(finalMessage)
	}
	if e.executionRole() == runner.RoleMerge {
		if disposition := runner.NativeDispositionFromMessage(finalMessage); disposition != nil && disposition.Status == "blocked" && disposition.HumanAction {
			e.preparedDisposition = disposition
		}
	}
	if outcome == "succeeded" && e.data.Runtime != nil && e.data.Runtime.Landing != nil && e.data.Runtime.Landing.Waiting {
		e.preparedDisposition = &tracker.NativeDisposition{Status: "in_progress"}
	}
	if err := e.prepareFinish(ctx, outcome); err != nil {
		err = e.executionError(ctx, err)
		err = errors.Join(err, api.MutationEffectError(ctx))
		e.observeCompletionOutage(err)
		if outcome == "succeeded" && api.NativePublicationUnavailable(err) && api.MutationEffectError(ctx) == nil {
			if e.ownsChangeCompletion() && !e.verifiedSettledLandingChange() {
				if e.change == nil {
					e.change = &runner.NativeChange{}
				}
				e.change.Error = err.Error()
			}
			return nil
		}
		e.preparedOutcome = "failed"
		if errors.Is(err, runner.ErrOperatorStopped) {
			e.preparedOutcome = "interrupted"
		}
		if e.preparedFailure == nil && e.data.Identity != nil {
			e.preparedFailure = e.finalizationFailure(err)
		}
		return err
	}
	return nil
}

func (e *nativeExecution) prepareFinish(ctx context.Context, outcome string) error {
	preProviderRefusal := e.data.Identity == nil && e.preProviderRefusalError() != nil && outcome != "succeeded"
	if e.data.Outcome == "" {
		if preProviderRefusal {
			if !e.claimActive() {
				return runner.ErrExecutionAuthorityUnavailable
			}
			ctx = e.fencePreProviderPublication(ctx)
		} else {
			if err := e.ExecutionAuthorityError(); err != nil {
				return err
			}
			ctx = e.fenceRunPublication(ctx)
		}
	}
	if err := e.flush(ctx); err != nil {
		return err
	}
	if e.data.Identity == nil {
		return nil
	}
	if e.data.Outcome != "" {
		return nil
	}
	// A succeeded run is settled before run.finished is published, while the
	// lease still fences it: the finish diff is stored and the Change Request
	// opened first, so a runner that dies in between leaves the attempt
	// running and the lease's expiry re-offers the item. Opening the change
	// again is safe, because it reuses the item's change.
	finish := e.data.Sequence + 1
	if outcome == "succeeded" {
		if err := api.MutationEffectError(ctx); err != nil {
			return err
		}
		if err := e.finalizeRestoredArtifactsLocked(ctx); err != nil {
			return err
		}
		settledLanding := e.verifiedSettledLandingChange()
		if settledLanding {
			if err := e.ExecutionAuthorityError(); err != nil {
				return err
			}
		}
		if !settledLanding && e.storedSeq == finish && e.lastDiff != nil && e.worktreeHead != "" && e.lastDiff.HeadSHA != e.worktreeHead {
			if err := e.append(ctx, "run.observed", "", nil, true); err != nil {
				return err
			}
			finish = e.data.Sequence + 1
		}
		var diffErr error
		if e.releaseDelivery == nil {
			switch {
			case settledLanding:
				if e.storedSeq != finish {
					if cached := e.verifiedLandedCachedDiff(); cached != nil {
						diffErr = e.postCapturedDiff(ctx, finish, *cached)
					}
				}
			case e.storedSeq != finish:
				diffErr = e.postDiff(ctx, finish)
			case !e.settled && e.ownsChangeCompletion() && e.diffSource != nil:
				stored := e.lastDiff
				diffErr = e.captureDiff(ctx)
				if diffErr == nil && stored != nil && (stored.HeadSHA != e.lastDiff.HeadSHA || stored.BaseSHA != e.lastDiff.BaseSHA) {
					e.lastDiff = nil
					diffErr = errors.New("the stored attempt diff no longer matches the live source")
				}
			}
		}
		if diffErr != nil {
			err := e.executionError(ctx, diffErr)
			if effectErr := api.MutationEffectError(ctx); effectErr != nil {
				return errors.Join(err, effectErr)
			}
			if errors.Is(err, runner.ErrExecutionAuthorityUnavailable) || api.NativePublicationUnavailable(err) {
				return err
			}
			if e.ownsChangeCompletion() && !settledLanding {
				e.change = &runner.NativeChange{VersionError: err.Error(), VersionCode: hubErrorCode(err)}
				e.settled = true
				return nil
			}
			if settledLanding {
				return err
			}
		}
		if err := e.settle(ctx, outcome, finish); err != nil {
			err = e.executionError(ctx, err)
			if api.MutationEffectError(ctx) != nil {
				return err
			}
			if errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
				return errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
			}
			if e.change == nil {
				e.change = &runner.NativeChange{}
			}
			if nativeTransportUnavailable(err) {
				e.change.VersionID, e.change.VersionError, e.change.VersionCode, e.change.Reviewed = "", "", "", false
				e.change.Error = err.Error()
			} else {
				e.change.Error = ""
				e.change.VersionError, e.change.VersionCode = err.Error(), publicationErrorCode(err)
				e.settled = true
			}
		}
		if e.publication != nil {
			if settledLanding {
				if err := publication.ValidateLandedReceipt(e.change, e.publication, e.data.Handoff); err != nil {
					return err
				}
			} else {
				diff, err := e.finalPublicationDiff(ctx)
				if err != nil {
					return err
				}
				if err := publication.ValidateReceipt(e.change, e.publication, diff, e.data.Handoff); err != nil {
					return err
				}
			}
		}
		return api.MutationEffectError(ctx)
	}
	return nil
}

func (e *nativeExecution) verifiedSettledLandingChange() bool {
	if !e.settled || e.change == nil || !e.change.Changed || e.change.Error != "" || e.change.VersionError != "" {
		return false
	}
	if e.change.ChangeID == "" || e.change.VersionID == "" || e.change.HeadSHA == "" {
		return false
	}
	if e.publication != nil && (e.publication.ChangeID != e.change.ChangeID || e.publication.VersionID != e.change.VersionID || e.publication.HeadSHA != e.change.HeadSHA) {
		return false
	}
	var runtimeLanding *tracker.NativeLandingReceipt
	if e.data.Runtime != nil {
		runtimeLanding = e.data.Runtime.Landing
	}
	changeLanding := e.change.Landing
	if changeLanding == nil && runtimeLanding == nil {
		return false
	}
	if changeLanding != nil && !settledLandingReceiptMatches(changeLanding.ChangeID, changeLanding.VersionID, changeLanding.HeadSHA, changeLanding.Landed, changeLanding.Waiting, changeLanding.RefusalKind, changeLanding.Refusal, changeLanding.GateFailed, e.change) {
		return false
	}
	if runtimeLanding != nil && !settledLandingReceiptMatches(runtimeLanding.ChangeID, runtimeLanding.VersionID, runtimeLanding.HeadSHA, runtimeLanding.Landed, runtimeLanding.Waiting, runtimeLanding.RefusalKind, runtimeLanding.Refusal, runtimeLanding.GateFailed, e.change) {
		return false
	}
	if changeLanding != nil && runtimeLanding != nil {
		if changeLanding.Landed != runtimeLanding.Landed || changeLanding.Waiting != runtimeLanding.Waiting ||
			changeLanding.RefusalKind != runtimeLanding.RefusalKind || changeLanding.GateFailed != runtimeLanding.GateFailed {
			return false
		}
		if changeLanding.MergeSHA != "" && runtimeLanding.MergeSHA != "" && changeLanding.MergeSHA != runtimeLanding.MergeSHA {
			return false
		}
	}
	return true
}

func settledLandingReceiptMatches(changeID, versionID, headSHA string, landed, waiting bool, refusalKind, refusal string, gateFailed bool, change *runner.NativeChange) bool {
	if waiting || changeID != change.ChangeID || versionID != change.VersionID || headSHA != change.HeadSHA {
		return false
	}
	if landed {
		return refusalKind == "" && refusal == "" && !gateFailed
	}
	if refusalKind == workspace.LandRefusalHeadMoved || refusalKind == workspace.LandRefusalMissingHead {
		return false
	}
	return gateFailed || refusalKind != ""
}

func (e *nativeExecution) verifiedLandedCachedDiff() *tracker.AttemptDiffRequest {
	if e.lastDiff == nil || e.change == nil || e.lastDiff.HeadSHA == "" || e.lastDiff.HeadSHA != e.change.HeadSHA {
		return nil
	}
	if e.change.BaseSHA != "" && e.lastDiff.BaseSHA != e.change.BaseSHA {
		return nil
	}
	return e.lastDiff
}

func (e *nativeExecution) settledPublication() *tracker.NativePRPublication {
	if e.change == nil || !e.settled || !e.change.Changed || e.change.Error != "" || e.change.VersionError != "" {
		return nil
	}
	return e.publication
}

func (e *nativeExecution) preparedFinalization() *tracker.NativeFinalization {
	change := e.change
	if change == nil {
		return nil
	}
	finalization := (tracker.NativeFinalization{
		NoChange: change.NoChange, Publication: e.settledPublication(),
		ObservedAt: e.scheduler.now().UTC(), Settled: e.settled,
		Changed: change.Changed, Files: change.Files, ChangeID: change.ChangeID,
		VersionID: change.VersionID, BaseSHA: change.BaseSHA, HeadSHA: change.HeadSHA,
		Reviewed: change.Reviewed, VersionError: change.VersionError, VersionCode: change.VersionCode,
		Error: change.Error, SourceVersion: e.finalizationSource, SourceAttemptID: e.finalizationAttempt,
	}).Public()
	return &finalization
}

func (e *nativeExecution) Finish(ctx context.Context, outcome string) error {
	e.mu.Lock()
	previous := e.data.Outcome
	err := e.finish(ctx, outcome)
	e.observeCompletionOutage(err)
	e.syncDeadlineSnapshotLocked()
	var generate runner.DependencyReasonGenerator
	if previous == "" && e.data.Outcome != "" && e.reasonGenerator != nil {
		generate = e.reasonGenerator
		e.reasonRefreshWG.Add(1)
	}
	e.mu.Unlock()
	if generate != nil {
		e.startReasonRefresh(ctx, generate, true)
	}
	return err
}

func (e *nativeExecution) finish(ctx context.Context, outcome string) (err error) {
	done := e.diagnosticOperation("native.finish")
	defer func() { done(err) }()
	preparationErr := e.prepareFinish(ctx, outcome)
	if nativeTransportUnavailable(preparationErr) || errors.Is(preparationErr, runner.ErrExecutionAuthorityUnavailable) {
		return preparationErr
	}
	if outcome == "succeeded" && preparationErr != nil && e.publication != nil {
		return preparationErr
	}
	if outcome == "succeeded" && e.change != nil && e.change.Error != "" {
		return fmt.Errorf("%w: %s", ErrUnavailable, e.change.Error)
	}
	if preparationErr != nil || e.change != nil && e.change.VersionError != "" {
		outcome = "failed"
	}
	if e.pending != nil && e.pending.Type == "run.finished" || len(e.pendingUsageChunks) > 0 {
		return errors.Join(preparationErr, e.flush(ctx))
	}
	if e.data.Outcome != "" {
		return preparationErr
	}
	if e.data.Identity == nil {
		if e.preparedFailure == nil && outcome != "succeeded" {
			if refusal := e.preProviderRefusalError(); refusal != nil {
				failure := (tracker.NativeTerminalFailure{
					Stage:       "pre_provider",
					ErrorClass:  preProviderRefusalErrorClass(refusal),
					Error:       refusal.Error(),
					Attribution: "instance",
					ObservedAt:  e.scheduler.now().UTC(),
				}).Public()
				e.preparedFailure = &failure
			}
		}
		if e.preparedFailure == nil || outcome == "succeeded" {
			return preparationErr
		}
		if e.data.Runtime == nil && (outcome != "cancelled" || e.preparedFailure.ErrorClass != "lease_released") {
			e.diagnosticMu.Lock()
			localID, gen := e.diagnostic.LocalAttemptID, e.diagnostic.Generation
			e.diagnosticMu.Unlock()
			if gen == 0 {
				gen = 1
			}
			e.data.Runtime = &tracker.NativeRuntimeObservation{
				LocalAttemptID: localID,
				Generation:     gen,
				Phase:          "completed",
				HeartbeatAt:    e.scheduler.now().UTC(),
			}
		}
		supported, err := e.claim.source.NativeClient().HubFeature(ctx, tracker.NativePreProviderFailureCapability)
		if err != nil || !supported {
			return errors.Join(preparationErr, err)
		}
		e.preparedFailure.Stage = "pre_provider"
		public := e.preparedFailure.Public()
		e.preparedFailure = &public
	}
	e.data.Disposition = e.preparedDisposition
	e.data.TerminalFailure = nil
	if outcome != "succeeded" {
		if e.preparedFailure == nil {
			e.preparedFailure = e.finalizationFailure(preparationErr)
		}
		e.data.TerminalFailure = e.preparedFailure
	}
	if finalization := e.preparedFinalization(); finalization != nil {
		e.data.Finalization = finalization
	}
	finishErr := e.append(ctx, "run.finished", outcome, nil)
	return errors.Join(preparationErr, finishErr)
}

func (e *nativeExecution) observeCompletionOutage(err error) {
	if nativeTransportUnavailable(err) && e.completionOutageDeadline.IsZero() {
		e.completionOutageDeadline = e.scheduler.now().Add(e.scheduler.leaseTTL)
	}
	e.syncDeadlineSnapshotLocked()
}

func (e *nativeExecution) finalizationFailure(err error) *tracker.NativeTerminalFailure {
	stage := "finalization"
	if e.change != nil && (e.change.VersionError != "" || e.change.Error != "") {
		stage = "publication"
	}
	if e.executionRole() == runner.RoleMerge {
		stage = "landing"
	}
	failure := tracker.NativeTerminalFailure{ErrorClass: stage, Stage: stage, ObservedAt: e.scheduler.now().UTC()}
	var provider interface {
		NativeTerminalFailure() tracker.NativeTerminalFailure
	}
	if errors.As(err, &provider) {
		recorded := provider.NativeTerminalFailure()
		if recorded.Stage != "" {
			failure = recorded
			failure.ObservedAt = e.scheduler.now().UTC()
		}
	}
	switch change := e.change; {
	case change != nil && change.VersionError != "":
		failure.Error = strings.TrimPrefix(change.VersionCode+": "+change.VersionError, ": ")
	case err != nil:
		failure.Error = err.Error()
	case change != nil && change.Error != "":
		failure.Error = change.Error
	default:
		failure.ErrorClass, failure.Stage = "", ""
		failure.Error = "attempt ended without a recorded runner error"
	}
	public := failure.Public()
	return &public
}

const terminalWorkerCloseTimeout = 30 * time.Second

func (e *nativeExecution) finishPrepared(ctx context.Context, reason string) (err error) {
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.observeCompletionOutage(err)
	}()
	e.mu.Lock()
	localAttemptStarted := e.data.Runtime != nil && e.data.Runtime.LocalAttemptID > 0 && e.data.Runtime.Generation > 0
	if e.data.Runtime == nil {
		e.diagnosticMu.Lock()
		localAttemptStarted = e.diagnostic.LocalAttemptID > 0 && e.diagnostic.Generation > 0
		e.diagnosticMu.Unlock()
	}
	preProviderRelease := e.data.Identity == nil && localAttemptStarted || e.data.Identity != nil && (reason == "dispatch_deferred" || reason == "provider_capacity_unavailable")
	terminalReleaseWithoutOutcome := e.data.Identity != nil && (reason == "orchestrator_release" || reason == runner.FinalStateOperatorStopped) && e.claimActive()
	if e.preparedOutcome == "" && e.data.Outcome == "" && (preProviderRelease || terminalReleaseWithoutOutcome) {
		e.preparedOutcome = "cancelled"
		if e.data.Runtime != nil {
			observation := *e.data.Runtime
			observation.Phase, observation.HeartbeatAt = "completed", e.scheduler.now().UTC()
			observation.Phases = slices.DeleteFunc(slices.Clone(observation.Phases), func(phase tracker.NativePhase) bool { return phase.Name == "" })
			observation.PhasesDropped += len(e.data.Runtime.Phases) - len(observation.Phases)
			e.data.Runtime = &observation
		}
		if e.preparedFailure == nil {
			stage, msg := "pre_provider", "attempt cancelled before provider start; release reason: "+reason
			if !preProviderRelease {
				stage, msg = "lease_release", "attempt cancelled on lease release without terminal outcome; release reason: "+reason
			}
			failure := (tracker.NativeTerminalFailure{ErrorClass: "lease_released", Stage: stage, ObservedAt: e.scheduler.now().UTC(), Error: msg}).Public()
			e.preparedFailure = &failure
		}
	}
	outcome := e.preparedOutcome
	finished := e.data.Outcome != ""
	pendingUsageDrain := finished && (e.pending != nil || len(e.pendingUsageChunks) > 0)
	closeBeforeFinish := e.landed && !finished && outcome == "succeeded"
	interrupted := e.data.Outcome == "interrupted"
	expectedState := e.Recovery().Issue.State
	publicationUnavailable := outcome == "succeeded" && !e.settled && e.change != nil && e.change.Error != ""
	e.mu.Unlock()
	finishCtx := ctx
	if deadline, _, active := e.claimSnapshot(); active {
		var cancel context.CancelFunc
		finishCtx, cancel = context.WithTimeout(ctx, deadline.Sub(e.scheduler.now()))
		defer cancel()
	}
	closeWorkers := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), terminalWorkerCloseTimeout)
		defer cancel()
		return e.CloseWorkers(cleanup)
	}
	if closeBeforeFinish {
		if err := closeWorkers(); err != nil {
			return err
		}
	}
	var finishErr error
	var rejection *nativeCompletionRejection
	var releasedAttempt *tracker.NativeAttempt
	if outcome != "" && !finished || pendingUsageDrain {
		switch {
		case !e.claimActive():
			finishErr = runner.ErrExecutionAuthorityUnavailable
		case finishCtx.Err() != nil:
			finishErr = context.Cause(finishCtx)
		case publicationUnavailable && expectedState != "":
			issue, err := e.claim.source.NativeClient().Issue(finishCtx, e.claim.lease.WorkItemID)
			if err != nil {
				finishErr = e.executionError(finishCtx, err)
			} else if !strings.EqualFold(expectedState, issue.State) {
				outcome = "cancelled"
			}
		}
		if finishErr == nil {
			finishErr = e.Finish(finishCtx, outcome)
		}
		if finishErr != nil {
			if errors.As(finishErr, &rejection) {
				finishErr = nil
			} else {
				if claimLost(finishErr) || errors.Is(finishErr, orchestrator.ErrSchedulingClaimLost) {
					finishErr = errors.Join(runner.ErrExecutionAuthorityUnavailable, finishErr)
				}
			}
		}
	}
	if err := func() error {
		e.mu.Lock()
		defer e.mu.Unlock()
		if failure := e.data.TerminalFailure; failure != nil && failure.Stage == "event_publication" {
			rejection = &nativeCompletionRejection{failure: *failure}
		}
		if (finishErr != nil || interrupted) && rejection == nil {
			if e.data.AttemptID == "" {
				if errors.Is(finishErr, runner.ErrExecutionAuthorityUnavailable) && e.pending == nil {
					return nil
				}
				return finishErr
			}
			path, err := nativeItemPath(e.claim.lease.WorkItemID)
			if err != nil {
				return errors.Join(finishErr, err)
			}
			var attempt tracker.NativeAttempt
			if err := e.claim.source.NativeClient().Transport().Request(ctx, http.MethodGet, e.claim.source.NativeClient().Scope()+path+"/attempts/"+e.data.AttemptID, nil, &attempt); err != nil {
				return errors.Join(finishErr, err)
			}
			identityMatches := attempt.Identity == nil && e.data.Identity == nil
			if attempt.Identity != nil && e.data.Identity != nil {
				identityMatches = *attempt.Identity == *e.data.Identity
			}
			if attempt.LeaseID != e.claim.lease.ID || attempt.FencingToken != e.claim.lease.FencingToken || attempt.RunID != e.data.RunID || attempt.PolicyID != e.data.PolicyID || attempt.AttemptID != e.data.AttemptID || !identityMatches {
				return errors.Join(finishErr, runner.ErrExecutionAuthorityUnavailable)
			}
			claim, hasClaim := e.scheduler.host.ExecutionClaim(string(e.claim.lease.WorkItemID))
			locallyLost := !hasClaim || claim.Lost && claim.Lease.ID == e.claim.lease.ID && claim.Lease.FencingToken == e.claim.lease.FencingToken
			if attempt.ClaimReleasedAt != nil || locallyLost && e.pending == nil && errors.Is(finishErr, runner.ErrExecutionAuthorityUnavailable) {
				releasedAttempt = &attempt
				return nil
			}
		}
		return finishErr
	}(); err != nil {
		return err
	}
	if rejection == nil && releasedAttempt == nil {
		if err := e.publishAcceptedNoChangeVerdict(finishCtx); err != nil {
			if errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
				return err
			}
			slog.Default().Warn("no-change round evidence publication unavailable", "work_item", e.claim.lease.WorkItemID, "error", err)
		}
	}
	if !closeBeforeFinish {
		if err := closeWorkers(); err != nil {
			return err
		}
	} else {
		e.reasonRefreshWG.Wait()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if releasedAttempt != nil {
		attempt := *releasedAttempt
		if attempt.CleanupAcknowledgedAt == nil && (attempt.Outcome == "" || attempt.Outcome == "interrupted" || attempt.Outcome == "cancelled") {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := cancelNativeReleasedAttempt(cleanup, e.claim.source.NativeClient(), e.claim.lease.WorkItemID, attempt); err != nil {
				return errors.Join(finishErr, err)
			}
			attempt.Sequence++
			attempt.Outcome = "cancelled"
		}
		attempt.Identity = e.data.Identity
		if attempt.Handoff == nil {
			attempt.Handoff = attempt.Checkpoint
		}
		e.data, e.pending = attempt.NativeRunData, nil
		e.preparedOutcome = attempt.Outcome
		finishErr = nil
	}
	data := e.data
	finalization := data.Finalization
	completedSource := data.Disposition != nil && data.Disposition.Status == "complete" && finalization != nil &&
		finalization.Settled && finalization.Changed && finalization.ChangeID != "" && finalization.VersionID != "" && finalization.HeadSHA != "" &&
		finalization.VersionError == "" && finalization.Error == ""
	retain := reason == "interrupted" && data.Identity != nil && rejection == nil && e.scheduler.client.Enrolled() && (data.Outcome == "" || data.Outcome == "interrupted" && !completedSource)
	if !retain {
		var refusal *tracker.NativePreStartRefusal
		if data.Sequence == 0 && data.Identity == nil && releasedAttempt == nil {
			if recorded := e.preStartRefusal.Load(); recorded != nil {
				copied := *recorded
				refusal = &copied
			} else {
				refusal = api.PreStartRefusalForReason(reason, e.scheduler.now())
			}
		}
		if err := e.claim.source.NativeClient().ReleaseTerminalWithRefusal(ctx, e.claim.lease, "released", refusal); err != nil && !claimLost(err) {
			return errors.Join(finishErr, err)
		}
	}
	if finishErr == nil && rejection != nil {
		return rejection
	}
	return finishErr
}

// NativeChange reports what the finished run left for review.
func (e *nativeExecution) NativeChange() *runner.NativeChange {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.change == nil {
		return nil
	}
	change := *e.change
	return &change
}

func (e *nativeExecution) TerminalFinished() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.data.Outcome != ""
}

// SetDiffSource installs the source the execution calls before every run event
// that references a stored diff.
func (e *nativeExecution) SetDiffSource(source runner.AttemptDiffSource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.invalidateCommitDiff()
	e.diffSource = source
}

func (e *nativeExecution) invalidateCommitDiff() {
	if e.lastDiff != nil && e.lastDiff.CommitBound {
		diff := *e.lastDiff
		diff.CommitBound = false
		e.lastDiff = &diff
	}
}

func (e *nativeExecution) canReuseFinalDiff() bool {
	finalized := e.worktreeState == "clean" || e.worktreeState == "unpushed"
	if !finalized || e.worktreeHead == "" || e.lastDiff == nil || e.lastDiff.BaseSHA == "" || e.lastDiff.HeadSHA != e.worktreeHead {
		return false
	}
	checkpoint := e.data.Handoff
	return checkpoint != nil && checkpoint.HeadSHA == e.worktreeHead && checkpoint.WorktreeState == e.worktreeState
}

func (e *nativeExecution) finalPublicationDiff(ctx context.Context) (*tracker.AttemptDiffRequest, error) {
	if e.diffSource == nil {
		return e.lastDiff, nil
	}
	captured, ok := e.diffSource(ctx)
	if !ok && captured.HeadSHA == "" && ctx.Err() == nil {
		captured, ok = e.diffSource(ctx)
	}
	switch {
	case ok:
		return &captured, nil
	case captured.HeadSHA != "":
		return nil, errors.New("worktree HEAD moved after the attempt diff was captured")
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case e.canReuseFinalDiff() && e.lastDiff.CommitBound:
		return e.lastDiff, nil
	default:
		return nil, errors.New("the final publication source is unavailable")
	}
}

func (e *nativeExecution) captureDiff(ctx context.Context) error {
	finalized := e.worktreeState == "clean" || e.worktreeState == "unpushed"
	var request tracker.AttemptDiffRequest
	var ok bool
	if e.diffSource != nil {
		request, ok = e.diffSource(ctx)
	}
	switch {
	case ok:
		e.lastDiff = &request
	case request.HeadSHA != "":
		e.lastDiff = nil
		return errors.New("worktree HEAD moved after the attempt diff was captured")
	case ctx.Err() != nil:
		return ctx.Err()
	case e.diffSource == nil && e.lastDiff == nil:
		return errors.New("the run's final attempt diff source is unavailable")
	case !finalized || e.worktreeHead == "" || e.lastDiff == nil || !e.lastDiff.CommitBound || e.lastDiff.BaseSHA == "":
		return errors.New("the run's final attempt diff is unavailable")
	case e.lastDiff.HeadSHA != e.worktreeHead:
		return errors.New("the attempt diff does not match the final checkpoint head")
	case !e.canReuseFinalDiff():
		return errors.New("the run's final attempt diff is unavailable")
	}
	if finalized {
		return e.retainChangeSource(ctx, *e.lastDiff)
	}
	return nil
}

// postDiff stores the worktree's diff for the event about to be appended. The
// producer tuple is this execution's own lease, because the attempt is still
// running and its lease is therefore the producer; the generation is the run
// event sequence the diff belongs to, which is why the post happens before the
// event and not after it.
func (e *nativeExecution) postDiff(ctx context.Context, sequence int64) error {
	_, err := e.captureAndPostDiff(ctx, sequence, false)
	return err
}

func (e *nativeExecution) captureAndPostDiff(ctx context.Context, sequence int64, bounded bool) (_ *tracker.AttemptDiffRequest, diagnosticErr error) {
	done := e.diagnosticOperation("native.postDiff")
	defer func() { done(diagnosticErr) }()
	captureCtx, cancelCapture := ctx, func() {}
	if bounded {
		captureCtx, cancelCapture = checkpointDiffContext(ctx)
	}
	err := e.captureDiff(captureCtx)
	cancelCapture()
	if err != nil {
		return nil, err
	}
	diff := e.lastDiff
	postCtx, cancelPost := ctx, func() {}
	if bounded {
		postCtx, cancelPost = checkpointDiffContext(ctx)
	}
	defer cancelPost()
	return diff, e.postCapturedDiff(postCtx, sequence, *diff)
}

func (e *nativeExecution) postCapturedDiff(ctx context.Context, sequence int64, request tracker.AttemptDiffRequest) error {
	request.Producer = tracker.DiffProducer{
		Kind: tracker.DiffSourceAttempt, ID: e.data.AttemptID,
		LeaseID: e.claim.lease.ID, FencingToken: e.claim.lease.FencingToken,
	}
	request.Generation = tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: sequence}
	if _, err := e.claim.source.NativeClient().PostAttemptDiff(e.fenceRunPublication(ctx), e.data.AttemptID, request); err != nil {
		return err
	}
	e.storedSeq = sequence
	return nil
}

func (e *nativeExecution) append(ctx context.Context, kind, outcome string, checkpoint *tracker.NativeCheckpoint, immediate ...bool) error {
	return e.appendEvent(ctx, kind, outcome, checkpoint, nil, len(immediate) != 0)
}

const checkpointDiffTimeout = 10 * time.Second

func checkpointDiffContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := checkpointDiffTimeout
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, budget)
}

func (e *nativeExecution) appendEvent(ctx context.Context, kind, outcome string, checkpoint *tracker.NativeCheckpoint, worker *tracker.NativeAttemptWorker, immediate bool) error {
	if err := e.flush(ctx); err != nil {
		return err
	}
	return e.appendFlushedEvent(ctx, kind, outcome, checkpoint, worker, immediate, nil)
}

func (e *nativeExecution) appendFlushedEvent(ctx context.Context, kind, outcome string, handoff *tracker.NativeCheckpoint, worker *tracker.NativeAttemptWorker, immediate bool, deferred *checkpoint.DeferredRunCheckpoint) error {
	at := e.scheduler.now().UTC()
	if kind == "run.started" {
		e.usageStartedAt = at
		e.activityBoundary(at, "")
	}
	if kind == "run.finished" && e.data.Identity != nil {
		e.activityBoundary(at, outcome)
	}
	data := e.data
	var stagedUsageChunks [][]tracker.NativeUsage
	var stagedSourceTargets map[string]string
	if kind == "run.finished" {
		chunks, targets := e.finishedUsageChunksLocked(at, data.Sequence+1)
		if len(chunks) > 0 {
			data.Usage = chunks[0]
			stagedUsageChunks = chunks[1:]
			stagedSourceTargets = targets
		}
	} else {
		data.Usage = e.outboundUsageLocked(false, at, data.Sequence+1)
	}
	data.Sequence++
	data.Outcome = outcome
	if kind == "run.finished" {
		data.CompletionBody = e.preparedMessage
	}
	var pendingDiff *tracker.AttemptDiffRequest
	var pendingDiffErr error
	settledLandingFinish := kind == "run.finished" && outcome == "succeeded" && e.verifiedSettledLandingChange()
	if (kind == "run.checkpointed" || kind == "run.finished") && data.Identity != nil && e.storedSeq != data.Sequence && e.releaseDelivery == nil {
		var diff *tracker.AttemptDiffRequest
		var diffErr error
		if settledLandingFinish {
			if cached := e.verifiedLandedCachedDiff(); cached != nil {
				diff = cached
				diffErr = e.postCapturedDiff(ctx, data.Sequence, *diff)
			}
		} else if deferred == nil {
			diff, diffErr = e.captureAndPostDiff(ctx, data.Sequence, kind == "run.checkpointed")
		} else if deferred.Diff != nil {
			diff = deferred.Diff
			diffCtx, cancelDiff := ctx, func() {}
			if kind == "run.checkpointed" {
				diffCtx, cancelDiff = checkpointDiffContext(ctx)
			}
			diffErr = e.postCapturedDiff(diffCtx, data.Sequence, *diff)
			cancelDiff()
		}
		if diffErr != nil {
			diffErr = e.executionError(ctx, diffErr)
			if errors.Is(diffErr, runner.ErrExecutionAuthorityUnavailable) || kind == "run.finished" && api.NativePublicationUnavailable(diffErr) {
				return diffErr
			}
			if kind == "run.checkpointed" && diff != nil && api.NativePublicationUnavailable(diffErr) {
				pendingDiff, pendingDiffErr = diff, diffErr
			} else {
				slog.Default().Warn("attempt diff not stored", "work_item", e.claim.lease.WorkItemID, "attempt", e.data.AttemptID, "seq", data.Sequence, "error", diffErr)
			}
		}
	}
	data.Handoff = handoff
	event := tracker.NativeRunEvent{Worker: worker, Mutation: tracker.Mutation{IdempotencyKey: data.AttemptID + ":" + strconv.FormatInt(data.Sequence, 10)}, Type: kind, SchemaVersion: 1, Data: data}
	if !immediate && e.claim.lease.RunDetailBatching && kind == "run.observed" && len(e.observations) < 7 && !e.runtimeHeartbeatDue(data.Runtime) {
		encoded, err := json.Marshal(event)
		if err != nil {
			return err
		}
		var observation tracker.NativeRunEvent
		if err := json.Unmarshal(encoded, &observation); err != nil {
			return err
		}
		e.observations = append(e.observations, observation)
		checkpoint := e.data.Handoff
		e.data = data
		e.data.Handoff = checkpoint
		e.runtimeDirty = false
		return nil
	}
	event.PriorEvents = append([]tracker.NativeRunEvent(nil), e.observations...)
	encoded, err := json.Marshal(event)
	if err != nil {
		return err
	}
	event = tracker.NativeRunEvent{}
	if err := json.Unmarshal(encoded, &event); err != nil {
		return err
	}
	e.pending = &event
	if event.Type == "run.finished" || event.Data.Outcome != "" {
		e.markTerminalDeadlineSnapshotLocked()
	}
	if len(stagedUsageChunks) > 0 {
		e.pendingUsageChunks = stagedUsageChunks
	}
	if len(stagedSourceTargets) > 0 {
		e.pendingSourceTargets = stagedSourceTargets
	}
	if pendingDiff != nil {
		e.pendingCheckpointDiff = pendingDiff
		return pendingDiffErr
	}
	return e.flushPendingAndUsageChunks(ctx)
}

func (e *nativeExecution) flushPendingAndUsageChunks(ctx context.Context) error {
	if err := e.flushPending(ctx); err != nil {
		return err
	}
	for len(e.pendingUsageChunks) > 0 && e.data.Outcome != "" {
		chunk := e.pendingUsageChunks[0]
		data := e.data
		data.Sequence++
		data.Usage = slices.Clone(chunk)
		e.pending = &tracker.NativeRunEvent{
			Mutation:      tracker.Mutation{IdempotencyKey: data.AttemptID + ":" + strconv.FormatInt(data.Sequence, 10)},
			Type:          "run.finished",
			SchemaVersion: 1,
			Data:          data,
		}
		e.pendingUsageChunks = e.pendingUsageChunks[1:]
		if err := e.flushPending(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (e *nativeExecution) flush(ctx context.Context) error {
	if err := e.flushPendingAndUsageChunks(ctx); err != nil {
		return err
	}
	deferred := e.deferredCheckpoint
	if deferred == nil || e.data.Outcome != "" {
		return nil
	}
	err := e.appendFlushedEvent(ctx, "run.checkpointed", "", &deferred.Handoff, nil, false, deferred)
	if err == nil || e.pending != nil || e.data.Outcome != "" {
		e.deferredCheckpoint = nil
	}
	return err
}

func (e *nativeExecution) flushPending(ctx context.Context) (err error) {
	if e.pending == nil {
		return nil
	}
	done := e.diagnosticOperation("append." + e.pending.Type)
	defer func() { done(err) }()
	if diff := e.pendingCheckpointDiff; diff != nil {
		diffCtx, cancel := checkpointDiffContext(ctx)
		diffErr := e.postCapturedDiff(diffCtx, e.pending.Data.Sequence, *diff)
		cancel()
		if diffErr != nil {
			diffErr = e.executionError(ctx, diffErr)
			if errors.Is(diffErr, runner.ErrExecutionAuthorityUnavailable) || api.NativePublicationUnavailable(diffErr) {
				return diffErr
			}
			slog.Default().Warn("attempt diff not stored", "work_item", e.claim.lease.WorkItemID, "attempt", e.data.AttemptID, "seq", e.pending.Data.Sequence, "error", diffErr)
		}
		e.pendingCheckpointDiff = nil
	}
	if failure := e.pending.Data.TerminalFailure; failure != nil && failure.Stage == "event_publication" && e.pending.Data.Runtime == nil && e.data.Sequence > 0 {
		path, err := nativeItemPath(e.claim.lease.WorkItemID)
		if err != nil {
			return err
		}
		var attempt tracker.NativeAttempt
		if err := e.claim.source.NativeClient().Transport().Request(ctx, http.MethodGet, e.claim.source.NativeClient().Scope()+path+"/attempts/"+e.data.AttemptID, nil, &attempt); err != nil {
			return e.executionError(ctx, err)
		}
		if attempt.LeaseID != e.claim.lease.ID || attempt.FencingToken != e.claim.lease.FencingToken || attempt.RunID != e.data.RunID || attempt.PolicyID != e.data.PolicyID || attempt.Sequence != e.data.Sequence {
			return e.unavailable(runner.ErrExecutionAuthorityUnavailable)
		}
		e.pending.Data.Identity = attempt.Identity
		e.pending.Data.Steps = slices.Clone(attempt.Steps)
		e.pending.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "completed", HeartbeatAt: e.scheduler.now().UTC()}
		if r := attempt.Runtime; r != nil {
			e.pending.Data.Runtime.LocalAttemptID, e.pending.Data.Runtime.Generation, e.pending.Data.Runtime.WorkerLaunch = r.LocalAttemptID, r.Generation, r.WorkerLaunch
		}
	}
	events := append([]tracker.NativeRunEvent{*e.pending}, e.pending.PriorEvents...)
	for i := range events {
		for j, receipt := range events[i].Data.Steps {
			bounded, err := e.retainStep(ctx, receipt)
			if err != nil {
				return err
			}
			events[i].Data.Steps[j] = bounded
		}
	}
	e.pending.Data.Steps = events[0].Data.Steps
	e.pending.PriorEvents = events[1:]
	previousRuntime, err := json.Marshal(e.data.Runtime)
	if err != nil {
		return fmt.Errorf("encode current runtime: %w", err)
	}
	publishedRuntime, err := json.Marshal(e.pending.Data.Runtime)
	if err != nil {
		return fmt.Errorf("encode pending runtime: %w", err)
	}
	publishCtx := e.fenceRunPublication(ctx)
	if e.data.Identity == nil && e.preProviderRefusalError() != nil && e.pending.Type == "run.finished" {
		publishCtx = e.fencePreProviderPublication(ctx)
	}
	eventResp, err := e.claim.source.NativeClient().AppendEventReceipt(publishCtx, e.claim.lease.WorkItemID, *e.pending)
	if err != nil {
		var refusal *APIError
		if e.preparedOutcome != "" && errors.As(err, &refusal) && refusal.Status == http.StatusConflict && (refusal.Code == "run_sequence_conflict" || refusal.Code == "idempotency_conflict") {
			path, pathErr := nativeItemPath(e.claim.lease.WorkItemID)
			if pathErr != nil {
				return pathErr
			}
			var attempt tracker.NativeAttempt
			if lookupErr := e.claim.source.NativeClient().Transport().Request(ctx, http.MethodGet, e.claim.source.NativeClient().Scope()+path+"/attempts/"+e.data.AttemptID, nil, &attempt); lookupErr != nil {
				return e.executionError(ctx, lookupErr)
			}
			sameLeaseRun := attempt.RunID == e.data.RunID && attempt.AttemptID == e.data.AttemptID && attempt.LeaseID == e.claim.lease.ID && attempt.FencingToken == e.claim.lease.FencingToken && attempt.PolicyID == e.data.PolicyID
			if !sameLeaseRun {
				return errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
			}
			if attempt.ClaimReleasedAt != nil {
				return e.executionError(ctx, err)
			}
			failure := tracker.NativeTerminalFailure{Stage: "event_publication", ErrorClass: "event_publication", Error: "Hub rejected the run event sequence; retained event requires reconciliation", ObservedAt: e.scheduler.now().UTC()}
			return &nativeCompletionRejection{failure: failure}
		}
		if (e.pending.Type == "run.finished" || e.pending.Type == "run.checkpointed" || e.preparedOutcome != "") && errors.As(err, &refusal) && refusal.PermanentInvalidRequest() {
			if refusal.Rejection != nil && (refusal.Rejection.Category == "usage_validation" || refusal.Rejection.Category == "event_validation" && refusal.Rejection.Field == "") && usage.StripRejectedBatch(e.pending, refusal.Rejection) {
				pendingUsage, priorUsage := usage.BatchCount(e.pending)
				e.pending.IdempotencyKey = e.pending.Data.AttemptID + ":" + strconv.FormatInt(e.pending.Data.Sequence, 10) + ":usage" + strconv.Itoa(pendingUsage) + ":prior" + strconv.Itoa(priorUsage)
				return e.flushPending(ctx)
			}
			if e.rejected == nil {
				e.rejected = e.pending
			}
			if len(e.pending.PriorEvents) > 0 {
				e.data.Sequence = e.pending.PriorEvents[0].Data.Sequence - 1
				e.observations = nil
			}
			failure := refusal.NativeTerminalFailure()
			failure.Stage, failure.ErrorClass = "event_publication", "event_publication"
			failure.Error = refusal.Error()
			failure.ObservedAt = e.scheduler.now().UTC()
			failure = failure.Public()
			data := tracker.NativeRunData{
				RunID: e.data.RunID, AttemptID: e.data.AttemptID, PolicyID: e.claim.lease.PolicyID,
				LeaseID: e.claim.lease.ID, FencingToken: e.claim.lease.FencingToken,
				Identity: e.data.Identity, Sequence: e.data.Sequence + 1, Outcome: "failed", TerminalFailure: &failure,
			}
			if data.Identity == nil && e.data.Runtime != nil {
				data.Runtime = &tracker.NativeRuntimeObservation{Phase: "completed", LocalAttemptID: e.data.Runtime.LocalAttemptID, Generation: e.data.Runtime.Generation}
			}
			key := data.AttemptID + ":" + strconv.FormatInt(data.Sequence, 10) + ":rejected"
			if e.pending.IdempotencyKey == key {
				failure = *e.pending.Data.TerminalFailure
				e.data.TerminalFailure, e.pending = &failure, nil
				e.preparedOutcome = ""
				e.preparedPublisher.Store(false)
				return &nativeCompletionRejection{failure: failure}
			}
			e.preparedOutcome, e.preparedFailure = "failed", &failure
			e.pending = &tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: key}, Type: "run.finished", SchemaVersion: 1, Data: data}
			if err := e.flushPending(ctx); err != nil {
				return err
			}
			return &nativeCompletionRejection{failure: failure}
		}
		return e.executionError(ctx, err)
	}
	if eventResp.Retry != nil {
		receipt := *eventResp.Retry
		e.retryReceipt = &receipt
	}
	checkpoint := e.data.Handoff
	runtime := e.data.Runtime
	e.usageSourcesLocked()
	if e.pending.Type == "run.finished" && len(e.pending.Data.Usage) > 0 {
		e.recordAcceptedUsageLocked(e.pending.Data.Usage)
	}
	e.data = e.pending.Data
	if e.data.Runtime != nil {
		e.runtimePublishedAt = e.data.Runtime.HeartbeatAt
	}
	if e.data.Handoff == nil {
		e.data.Handoff = checkpoint
	}
	e.pending = nil
	e.observations = nil
	e.runtimeDirty = false
	if runtime != nil && !bytes.Equal(previousRuntime, publishedRuntime) {
		if e.data.Runtime == nil {
			e.data.Runtime = runtime
		} else {
			observation := runtimeevidence.Merge(e.data.Runtime, *runtime)
			e.data.Runtime = &observation
		}
		e.runtimeDirty = true
	}
	return nil
}

type nativeCompletionRejection struct {
	failure tracker.NativeTerminalFailure
}

func (e *nativeCompletionRejection) Error() string {
	return e.failure.Error
}

func (e *nativeCompletionRejection) NativeTerminalFailure() tracker.NativeTerminalFailure {
	return e.failure
}

func (e *nativeExecution) AvailabilityDeadline() time.Time {
	return e.scheduler.host.ExecutionAvailability(e.claim.lease)
}

func (e *nativeCompletionRejection) CompletionRejected() {}

func (e *nativeExecution) captureCheckpointDiff(ctx context.Context) *tracker.AttemptDiffRequest {
	if e.diffSource == nil {
		return nil
	}
	ctx, cancel := checkpointDiffContext(ctx)
	defer cancel()
	if err := e.captureDiff(ctx); err != nil {
		slog.Default().Debug("checkpoint diff not yet available", "work_item", e.claim.lease.WorkItemID, "error", err)
		return nil
	}
	return e.lastDiff
}
