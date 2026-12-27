package nativechange

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/runtimeevidence"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func (e *nativeExecution) NoteAttemptWorkerPreparation(observation tracker.NativeRuntimeObservation) {
	e.noteRuntimeDiagnostic(observation)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.data.Sequence == 0 && e.data.Identity == nil {
		preparation := runtimeevidence.Merge(e.data.Runtime, observation)
		e.data.Runtime = &preparation
		e.runtimeDirty = true
	}
}

func (e *nativeExecution) noteRuntimeDiagnostic(observation tracker.NativeRuntimeObservation) {
	e.diagnosticMu.Lock()
	if observation.LocalAttemptID > 0 {
		e.diagnostic.LocalAttemptID = observation.LocalAttemptID
	}
	if observation.Generation > 0 {
		e.diagnostic.Generation = observation.Generation
	}
	if observation.Phase != "" {
		e.diagnostic.Stage = observation.Phase
	}
	e.diagnosticMu.Unlock()
}

func (e *nativeExecution) ObserveRuntime(ctx context.Context, observation tracker.NativeRuntimeObservation) (err error) {
	e.noteRuntimeDiagnostic(observation)
	defer func() {
		if err != nil {
			err = e.executionError(ctx, err)
			if nativeTransportUnavailable(err) {
				slog.Default().Warn("native runtime observation unavailable", "work_item", e.claim.lease.WorkItemID, "error", err)
				err = nil
			}
		}
	}()
	e.workerLaunchMu.Lock()
	workerExited := e.workerExited || !e.workerDeadAt.IsZero()
	e.workerLaunchMu.Unlock()
	if isHeartbeatOnlyRuntimeObservation(observation) {
		if workerExited {
			return nil
		}
		if !e.mu.TryLock() {
			e.advanceLockedOutHeartbeat(observation.HeartbeatAt)
			return nil
		}
		if e.reconnecting && e.data.Identity != nil {
			identity := *e.data.Identity
			e.mu.Unlock()
			if err := e.Start(ctx, identity); err != nil {
				return err
			}
			e.workerLaunchMu.Lock()
			workerExited = e.workerExited || !e.workerDeadAt.IsZero()
			e.workerLaunchMu.Unlock()
			if workerExited {
				return nil
			}
			if !e.mu.TryLock() {
				e.advanceLockedOutHeartbeat(observation.HeartbeatAt)
				return nil
			}
		}
	} else {
		e.mu.Lock()
		reconnecting, identity := e.reconnecting, e.data.Identity
		e.mu.Unlock()
		if reconnecting && identity != nil {
			if err := e.Start(ctx, *identity); err != nil {
				return err
			}
		}
		e.workerLaunchMu.Lock()
		workerExited = e.workerExited || !e.workerDeadAt.IsZero()
		e.workerLaunchMu.Unlock()
		e.mu.Lock()
	}
	defer e.mu.Unlock()
	if e.runtimeSupported == nil {
		if e.claim.source == nil || e.claim.source.NativeClient() == nil {
			return runner.ErrExecutionAuthorityUnavailable
		}
		supported, err := e.claim.source.NativeClient().HubFeature(ctx, tracker.NativeRuntimeEvidenceCapability)
		if err != nil {
			return err
		}
		e.runtimeSupported = &supported
	}
	if !*e.runtimeSupported {
		return nil
	}
	pendingTerminal := e.pending != nil && (e.pending.Type == "run.finished" || e.pending.Data.Outcome != "")
	terminalCompletion := pendingTerminal || e.data.Outcome != "" || (e.data.Runtime != nil && e.data.Runtime.Phase == "completed")
	if (workerExited || terminalCompletion) && isHeartbeatOnlyRuntimeObservation(observation) {
		return nil
	}
	if err := e.flush(ctx); err != nil {
		return err
	}
	if e.data.Outcome != "" && nativeCompletionObservationDuplicate(observation, e.data.Runtime) {
		return nil
	}
	if observation.Activity != nil {
		profile := *observation.Activity
		profile.StartEarlier(e.usageStartedAt)
		profile = workflowmetrics.PublicActivityProfile(profile)
		observation.Activity = &profile
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	previous := e.data.Runtime
	if observation.Validation != nil {
		if observation.Phase == "" && (previous == nil || previous.Phase == "") {
			observation.Phase = "validation"
		}
		if observation.HeartbeatAt.IsZero() {
			observation.HeartbeatAt = observation.Validation.FinishedAt
			if observation.HeartbeatAt.IsZero() {
				observation.HeartbeatAt = e.scheduler.now().UTC()
			}
		}
	}
	observation = runtimeevidence.Merge(previous, observation)
	current := runtimeevidence.Normalize(observation)
	var before tracker.NativeRuntimeObservation
	if previous != nil {
		before = runtimeevidence.Normalize(*previous)
	}
	heartbeatDue := e.runtimeHeartbeatDue(&observation)
	publish := heartbeatDue || previous == nil || len(before.Phases) == 0 && len(current.Phases) > 0 || current.Phase != before.Phase || !reflect.DeepEqual(current.WorkerLaunch, before.WorkerLaunch) || !reflect.DeepEqual(current.Identity, before.Identity) || !reflect.DeepEqual(current.Landing, before.Landing)
	changed := heartbeatDue || previous == nil || !reflect.DeepEqual(current, before)
	if !changed {
		if previous != nil && observation.HeartbeatAt.After(previous.HeartbeatAt) {
			e.data.Runtime = &observation
			e.syncDeadlineSnapshotLocked()
		}
		return nil
	}
	e.data.Runtime = &observation
	e.syncDeadlineSnapshotLocked()
	e.runtimeDirty = true
	if e.data.Identity == nil || e.workerBootstrapping || !publish {
		return nil
	}
	if coalesced, err := e.coalesceBufferedObservation(); err != nil {
		return err
	} else if coalesced {
		if heartbeatDue {
			return e.flushObservations(ctx)
		}
		return nil
	}
	return e.append(ctx, "run.observed", "", nil)
}

func (e *nativeExecution) coalesceBufferedObservation() (bool, error) {
	if e.pending != nil || len(e.observations) == 0 {
		return false, nil
	}
	last := &e.observations[len(e.observations)-1]
	if last.Type != "run.observed" || last.Worker != nil || last.Data.Handoff != nil || last.Data.Outcome != "" {
		return false, nil
	}
	outboundUsage := e.outboundUsageLocked(false, time.Time{}, last.Data.Sequence)
	if !reflect.DeepEqual(last.Data.Usage, outboundUsage) {
		return false, nil
	}
	data := e.data
	data.Usage = outboundUsage
	data.Sequence = last.Data.Sequence
	data.Outcome = ""
	data.Handoff = nil
	event := tracker.NativeRunEvent{
		Mutation:      last.Mutation,
		Type:          "run.observed",
		SchemaVersion: 1,
		Data:          data,
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	var cloned tracker.NativeRunEvent
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return false, err
	}
	e.observations[len(e.observations)-1] = cloned
	e.runtimeDirty = false
	return true, nil
}

func (e *nativeExecution) runtimeHeartbeatDue(observation *tracker.NativeRuntimeObservation) bool {
	if observation == nil || !observation.HeartbeatAt.After(e.runtimePublishedAt) {
		return false
	}
	interval := e.scheduler.leaseTTL / 3
	if observation.HeartbeatAt.Sub(e.runtimePublishedAt) >= interval {
		return true
	}
	return e.scheduler.now != nil && e.scheduler.now().Sub(e.runtimePublishedAt) >= interval
}

func (e *nativeExecution) activityBoundary(at time.Time, outcome string) {
	observation := runtimeevidence.ActivityBoundary(e.data.Runtime, e.executionRole(), e.usageStartedAt, at, outcome)
	e.data.Runtime = &observation
}

func (e *nativeExecution) StartLanding(ctx context.Context, localAttempt int64, generation uint64) error {
	e.mu.Lock()
	e.landing = true
	e.mu.Unlock()
	if e.claim.landingCapacity > 0 {
		if err := e.renew(ctx, e.claim.landingCapacity); err != nil {
			if nativeAdmissionCapacityFull(err) {
				return &workspace.LandRefusal{Reason: err.Error()}
			}
			var failure *APIError
			if errors.As(err, &failure) && failure.Code == "no_claimable_work" {
				return &workspace.LandRefusal{Kind: workspace.LandRefusalNothing, Reason: "Current Change version is not ready for native landing"}
			}
			return err
		}
	}
	identity := tracker.NativeExecutionIdentity{Role: "merge", Backend: "git", Model: "none"}
	reservation := e.ProviderCapacity()
	if reservation != nil {
		identity = tracker.NativeExecutionIdentity{Role: reservation.Role, Backend: reservation.Backend, Model: reservation.Model}
	}
	e.mu.Lock()
	if e.data.Identity != nil && !e.workerBootstrapping {
		identity = *e.data.Identity
	}
	e.mu.Unlock()
	at := e.scheduler.now().UTC()
	runtimeIdentity := runner.NativeLandingIdentity(at)
	observation := tracker.NativeRuntimeObservation{LocalAttemptID: localAttempt, Generation: generation, Phase: "merging", HeartbeatAt: at, Identity: runtimeIdentity}
	if current := e.claim.recovery.Issue.ListChange; current != nil && current.LandingPending {
		target, err := e.LandingTarget(ctx)
		if err == nil {
			observation.Landing = &tracker.NativeLandingReceipt{Waiting: true, ChangeID: target.ChangeID, VersionID: target.VersionID, HeadSHA: target.HeadSHA, CI: target.CI, ObservedAt: at}
		} else if !errors.Is(err, runner.ErrLandingNotReviewed) || !target.ReviewPending {
			return err
		}
	}
	if err := e.ObserveRuntime(ctx, observation); err != nil {
		return err
	}
	if reservation != nil {
		return e.Start(ctx, identity)
	}
	return e.StartPhased(ctx, identity)
}

func (e *nativeExecution) ObserveLanding(ctx context.Context, landing runner.NativeLanding) error {
	e.mu.Lock()
	delivery := e.releaseDelivery
	e.mu.Unlock()
	if delivery != nil && delivery.DeliveredSHA != "" && landing.Landed && landing.ChangeID == "" && landing.MergeSHA == delivery.DeliveredSHA && landing.HeadSHA == delivery.SourceMergeSHA && landing.BaseRef == delivery.BaseRef {
		return nil
	}
	return e.ObserveRuntime(ctx, tracker.NativeRuntimeObservation{HeartbeatAt: time.Now().UTC(), Landing: &tracker.NativeLandingReceipt{Incorporation: landing.Incorporation, ConflictFiles: landing.ConflictFiles, SecurityAudit: landing.SecurityAudit, Pipeline: landing.Pipeline, PipelineDropped: landing.PipelineDropped, Waiting: landing.Waiting, Path: landing.Path, Packages: landing.Packages, CI: landing.CI, Gate: landing.Gate, ChangeID: landing.ChangeID, VersionID: landing.VersionID, HeadSHA: landing.HeadSHA, BaseSHA: landing.BaseSHA, Landed: landing.Landed, WorkspaceRetired: landing.WorkspaceRetired, MergeSHA: landing.MergeSHA, BaseRef: landing.BaseRef, Method: landing.Method, Rebased: landing.Rebased, RefusalKind: landing.RefusalKind, Refusal: landing.RefusalKind, GateFailed: landing.GateFailed, ObservedAt: time.Now().UTC()}})
}

func (e *nativeExecution) FlushRuntime(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runtimeDirty && e.data.Identity != nil && !e.workerBootstrapping {
		if _, err := e.coalesceBufferedObservation(); err != nil {
			return err
		}
	}
	if err := e.flushObservations(ctx); err != nil {
		return err
	}
	if !e.runtimeDirty || e.data.Identity == nil || e.workerBootstrapping {
		return nil
	}
	return e.append(ctx, "run.observed", "", nil, true)
}

func (e *nativeExecution) RecordPipelineTiming(timing gate.PipelineTiming) {
	if !timing.Valid() {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	observation := tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: e.scheduler.now().UTC()}
	if e.data.Runtime != nil {
		observation = *e.data.Runtime
	}
	for _, previous := range observation.Pipeline {
		if previous.ReceiptID == timing.ReceiptID {
			return
		}
	}
	if len(observation.Pipeline) < 1024 {
		observation.Pipeline = append(slices.Clone(observation.Pipeline), timing.Public())
	} else {
		observation.PipelineDropped++
	}
	e.data.Runtime = &observation
	e.runtimeDirty = true
}

func isHeartbeatOnlyRuntimeObservation(observation tracker.NativeRuntimeObservation) bool {
	return observation.Phase == "" &&
		observation.Activity == nil &&
		observation.Validation == nil &&
		observation.WorkerLaunch == nil &&
		observation.Identity.IsZero() &&
		observation.Landing == nil &&
		observation.Completion == nil &&
		observation.Recovery == nil &&
		len(observation.Phases) == 0 &&
		len(observation.Pipeline) == 0
}

func nativeCompletionObservationDuplicate(observation tracker.NativeRuntimeObservation, current *tracker.NativeRuntimeObservation) bool {
	if observation.Completion == nil || current == nil || current.Completion == nil {
		return false
	}
	completion := *observation.Completion
	completion.ObservedAt = time.Time{}
	observation.Completion = &completion
	observation.HeartbeatAt = time.Time{}
	expected := tracker.NativeRuntimeObservation{Phase: current.Phase, Completion: &tracker.NativeCompletionObservation{AcceptanceRecorded: current.Completion.AcceptanceRecorded}}
	return reflect.DeepEqual(observation, expected)
}
