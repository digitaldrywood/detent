package nativechange

import (
	"context"
	"slices"

	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"
	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange/usage"
	"github.com/digitaldrywood/detent/internal/hubclient/recovery"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func NewExecution(host executioncontract.ExecutionHost, view executioncontract.ExecutionClaim) executioncontract.Execution {
	s := authority(host)
	claim := nativeClaim{source: view.Source, lease: view.Lease, recovery: view.Recovery, landingCapacity: view.LandingCapacity, deadline: view.Deadline}
	execution := &nativeExecution{scheduler: s, claim: claim, data: tracker.NativeRunData{
		RunID: executionID("run", string(claim.lease.WorkItemID)), AttemptID: executionID("attempt", string(claim.lease.ID)),
		PolicyID: claim.lease.PolicyID, LeaseID: claim.lease.ID, FencingToken: claim.lease.FencingToken,
	}}
	if attempt, ok := recovery.ActiveAttempt(claim.recovery.Attempts, claim.lease); ok {
		execution.data = attempt.NativeRunData
		execution.usageSources = slices.Clone(execution.data.Usage)
		if attempt.Runtime != nil {
			execution.runtimePublishedAt = attempt.Runtime.HeartbeatAt
		}
		execution.usageStartedAt = attempt.StartedAt
		execution.workerBootstrapping = attempt.Runtime != nil && attempt.Runtime.WorkerLaunch != nil && attempt.Runtime.WorkerLaunch.Bootstrap
		execution.reconnecting = true
		execution.workerFromRecovery = true
		execution.artifacts.reconnected = true
		if attempt.Checkpoint != nil {
			execution.worktreeState = attempt.Checkpoint.WorktreeState
			execution.worktreeHead = attempt.Checkpoint.HeadSHA
		}
	}
	execution.syncDeadlineSnapshotLocked()
	return execution
}

func NewRecoveredExecution(host executioncontract.ExecutionHost, ctx context.Context, view executioncontract.ExecutionClaim, state checkpoint.State) (executioncontract.Execution, error) {
	s := authority(host)
	claim := nativeClaim{source: view.Source, lease: view.Lease, recovery: view.Recovery, deadline: view.Deadline}
	execution := &nativeExecution{
		publication: state.Publication, pendingVersionPublish: state.PendingVersionPublish, publicationGeneration: state.PublicationGeneration, observations: state.Observations,
		scheduler: s, claim: claim, data: state.Data, usageSources: slices.Clone(state.Data.Usage), pending: state.Pending, pendingUsageChunks: usage.CloneChunks(state.PendingUsageChunks), rejected: state.Rejected,
		lastDiff: state.RestoredDiff(view.Lease), storedSeq: state.StoredSeq, pendingCheckpointDiff: state.PendingCheckpointDiff,
		deferredCheckpoint: state.DeferredCheckpoint,
		worktreeState:      state.WorktreeState, worktreeHead: state.WorktreeHead,
		sourceRequired: state.SourceRequired, retainedSource: state.RetainedSource,
		recoveredSource: state.RecoveredSource, mergeResolution: state.MergeResolution,
		repository: state.Repository, conversationContinuation: state.ConversationContinuation,
		preparedAt: state.PreparedAt, completionOutageDeadline: state.CompletionOutageDeadline,
		preparedOutcome: state.PreparedOutcome,
		preparedMessage: state.PreparedMessage, preparedDisposition: state.PreparedDisposition,
		preparedFailure: state.Data.TerminalFailure, preparedRoundVerdict: state.PreparedRoundVerdict,
	}
	if state.PreparedFailure != nil {
		execution.preparedFailure = state.PreparedFailure
	}
	if finalization := state.PreparedFinalization; finalization != nil {
		execution.change = &runner.NativeChange{
			NoChange: finalization.NoChange, Landing: state.PreparedLanding,
			Changed: finalization.Changed, Files: finalization.Files,
			ChangeID: finalization.ChangeID, VersionID: finalization.VersionID,
			BaseSHA: finalization.BaseSHA, HeadSHA: finalization.HeadSHA,
			Reviewed: finalization.Reviewed, VersionError: finalization.VersionError,
			VersionCode: finalization.VersionCode, Error: finalization.Error,
		}
		execution.settled = finalization.Settled
		execution.finalizationSource = finalization.SourceVersion
		execution.finalizationAttempt = finalization.SourceAttemptID
	}
	if execution.change != nil && execution.change.NoChange != nil {
		for _, receipt := range execution.data.Steps {
			restored, err := execution.restoreStep(ctx, receipt)
			if err != nil {
				return nil, err
			}
			switch restored.Step {
			case "review":
				execution.change.ImplementationReview = restored.Validator
			case "validator":
				execution.change.Validator = restored.Validator
			case "security_audit":
				execution.change.SecurityAudit = restored.SecurityAudit
			}
		}
	}
	if err := execution.reconcileArtifacts(ctx); err != nil {
		return nil, err
	}
	execution.syncDeadlineSnapshotLocked()
	return execution, nil
}
