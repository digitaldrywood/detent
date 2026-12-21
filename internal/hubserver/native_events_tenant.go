package hubserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func nativeLandingClaim(event tracker.NativeRunEvent) *tracker.NativeLandingReceipt {
	if event.Data.Runtime == nil || event.Data.Runtime.Landing == nil || event.Data.Runtime.Landing.ChangeID == "" {
		return nil
	}
	return event.Data.Runtime.Landing
}

func validateNativeLandingAuthority(ctx context.Context, reader tenantstore.Reader, authority *NativeRunEventAuthority, item corestore.WorkItem, l *tracker.NativeLandingReceipt) error {
	change, err := reader.Change(ctx, l.ChangeID)
	if err != nil {
		return err
	}
	if change.ProjectID != authority.ProjectID || change.WorkItemID != item.NativeID {
		return corestore.ErrNotFound
	}
	if l.VersionID != "" {
		version, err := reader.Version(ctx, change.ID, l.VersionID)
		if err != nil {
			return err
		}
		if version.HeadSHA != l.HeadSHA {
			return nativeRejection(hubapi.NativeInvalid("Landing evidence must name its immutable version head"), "owner_validation", "data.runtime.landing")
		}
	}
	if !l.Landed {
		return nil
	}
	unrecorded := nativeRejection(hubapi.NativeInvalid("Landing evidence requires the recorded Change landing authority"), "owner_validation", "data.runtime.landing")
	if change.LandedVersionID == nil || change.LandedHeadSHA == nil || change.LandedMergeSHA == nil || change.LandedBaseRef == nil || *change.LandedVersionID != l.VersionID || *change.LandedHeadSHA != l.HeadSHA || *change.LandedMergeSHA != l.MergeSHA || *change.LandedBaseRef != l.BaseRef {
		return unrecorded
	}
	proof := authority.Landing
	if proof == nil || proof.Change.ID != change.ID || proof.Change.PayloadObjectKey != change.PayloadObjectKey || proof.Change.PayloadSHA256 != change.PayloadSHA256 || proof.Change.PayloadBytes != change.PayloadBytes || proof.Change.PayloadContentBytes != change.PayloadContentBytes {
		return corestore.ErrSerializationFailure
	}
	if proof.Method != l.Method {
		return unrecorded
	}
	return nil
}

func attemptVerifiedChangedSource(ctx context.Context, reader tenantstore.Reader, f *tracker.NativeFinalization, attemptID string) (bool, error) {
	if f == nil || !f.Changed || f.ChangeID == "" || f.VersionID == "" || attemptID == "" {
		return false, nil
	}
	version, err := reader.Version(ctx, f.ChangeID, f.VersionID)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if version.AttemptID != attemptID {
		return false, nil
	}
	if version.Number > 1 {
		previous, err := reader.Versions(ctx, f.ChangeID, version.Number-2, 2)
		if err != nil {
			return false, err
		}
		for _, prev := range previous {
			if prev.ID != version.ID && prev.Number < version.Number && prev.BaseSHA == version.BaseSHA && prev.HeadSHA == version.HeadSHA {
				return false, nil
			}
		}
	}
	return true, nil
}

func validateNativeFinalizationAuthority(ctx context.Context, reader tenantstore.Reader, project tracker.ProjectID, item corestore.WorkItem, f *tracker.NativeFinalization) error {
	change, err := reader.Change(ctx, f.ChangeID)
	if err != nil {
		return err
	}
	if change.ProjectID != project || change.WorkItemID != item.NativeID {
		return corestore.ErrNotFound
	}
	if f.VersionID != "" {
		version, err := reader.Version(ctx, change.ID, f.VersionID)
		if err != nil {
			return err
		}
		if version.HeadSHA != f.HeadSHA {
			return nativeRejection(hubapi.NativeInvalid("Finalizer version must name its recorded head"), "owner_validation", "data.finalization")
		}
	}
	source := f.SourceVersion
	if source == nil {
		return nil
	}
	if source.ChangeID != f.ChangeID {
		return nativeRejection(hubapi.NativeInvalid("Finalizer source must belong to the reported Change"), "owner_validation", "data.finalization")
	}
	version, err := reader.Version(ctx, source.ChangeID, source.VersionID)
	if err != nil {
		return err
	}
	if version.HeadSHA != source.HeadSHA || version.AttemptID != f.SourceAttemptID {
		return nativeRejection(hubapi.NativeInvalid("Finalizer source must match its recorded version and attempt"), "owner_validation", "data.finalization")
	}
	return nil
}

func (s *Service) prepareNativeLandingAuthority(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, content *eventstore.Content, changeID string) (hubrecords.NativeLandingAuthority, bool, error) {
	var change eventstore.Change
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		change, err = r.Change(ctx, changeID)
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return hubrecords.NativeLandingAuthority{}, false, nil
	}
	if err != nil {
		return hubrecords.NativeLandingAuthority{}, false, err
	}
	if change.ProjectID != scope.Project || change.WorkItemID != item || change.LandedVersionID == nil {
		return hubrecords.NativeLandingAuthority{}, false, nil
	}
	value, err := content.Change(ctx, change)
	if err != nil {
		return hubrecords.NativeLandingAuthority{}, false, err
	}
	landed := value.Landed
	if landed == nil || change.LandedHeadSHA == nil || change.LandedMergeSHA == nil || change.LandedBaseRef == nil || landed.VersionID != *change.LandedVersionID || landed.HeadSHA != *change.LandedHeadSHA || landed.MergeSHA != *change.LandedMergeSHA || landed.BaseRef != *change.LandedBaseRef {
		return hubrecords.NativeLandingAuthority{}, false, artifact.ErrIntegrity
	}
	return hubrecords.NativeLandingAuthority{Change: change, Method: landed.Method}, true, nil
}

type preparedNativeRunEvent struct {
	dependencies     *preparedRunnerDependencies
	independent      *preparedIndependentRepairs
	claimDisposition string
	completion       *hubrecords.AttachmentEvidencePublication
	authority        NativeRunEventAuthority
	attempt          leasestore.AttemptEvent
	history          eventstore.Event
	artifactList     attachment.ArchiveReference
	previousAttempt  leasestore.Attempt
	previousEvent    eventstore.Event
	knownDuplicate   bool
}

func (s *Service) appendNativeRunEventTenant(ctx context.Context, scope hubscope.NativeScope, item string, request tracker.NativeRunEvent) (result json.RawMessage, resultErr error) {
	defer func() {
		if errors.Is(resultErr, billingstore.ErrCostOverlap) {
			rejection := tracker.PublicationRejection{Category: "usage_validation", Field: "data.usage"}
			var overlap *billingstore.CostOverlapError
			if errors.As(resultErr, &overlap) {
				rejection.Overlap = &overlap.Overlap
			}
			resultErr = &hubapi.NativeError{Code: "invalid_request", Message: "Overlapping usage must correct the original source period instead of adding another source", Status: http.StatusUnprocessableEntity, PublicMessage: true, Details: map[string]any{"rejection": rejection}}
		}
		if errors.Is(resultErr, leasestore.ErrAttemptConflict) {
			conflictErr := nativeExecutionConflict("Run event sequence conflicts with the persisted attempt")
			var attemptConflict *leasestore.AttemptConflictError
			var nativeErr *hubapi.NativeError
			if errors.As(resultErr, &attemptConflict) && attemptConflict.Check != "" && errors.As(conflictErr, &nativeErr) {
				nativeErr.LogAttributes = append(nativeErr.LogAttributes, "conflict_check", attemptConflict.Check)
			}
			resultErr = conflictErr
		}
		if errors.Is(resultErr, mutation.ErrConflict) {
			resultErr = &hubapi.NativeError{Code: "idempotency_conflict", Message: "Idempotency key has different content", Status: http.StatusConflict, PublicMessage: true}
		}

	}()
	if request.Data.Sequence <= 0 {
		return nil, nativeRejection(hubapi.NativePublicInvalid("Current run events require a positive sequence"), "owner_validation", "data.sequence")
	}
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > 128 {
		return nil, nativeRejection(hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required"), "event_validation", "")
	}
	if s.config.NativeRunEvents == nil || s.config.TenantRepository == nil || scope.Project == "" || item == "" {
		return nil, hubapi.NativeRunEventStorageUnavailable()
	}
	rawStore := s.RunDetailStore()
	if rawStore == nil {
		return nil, hubcontent.ErrContentStorageUnconfigured
	}
	store := attachment.DetailStore(hubrecords.RunEventDetailStore{DetailStore: rawStore})
	protector := newRunEventArchiveProtector(store, rawStore, s.config.TenantRepository, scope.Organization, s.config.Clock, s.config.Logger)
	protector.inFlight = &s.runEventInFlight
	protector.stageExternal = !protector.stageLocal
	defer protector.Release(ctx)
	store = protector
	requestHash, err := hubapi.CommandHash(request)
	if err != nil {
		return nil, err
	}
	operation := http.MethodPost + " /api/v2/organizations/" + string(scope.Organization) + "/projects/" + string(scope.Project) + "/work-items/" + item + "/events"
	actorID := scope.Credential.ID
	if actorID == "" {
		actorID = scope.Actor().PrincipalID
	}
	content := eventstore.NewContent(store)
	contentRefs := map[string]attachment.ArchiveReference{}

	events := append(append([]tracker.NativeRunEvent{}, request.PriorEvents...), request)
	events[len(events)-1].PriorEvents = nil
	hasPriorEvents := len(request.PriorEvents) > 0
	batchStartIndex := -1
	if request.Type == "run.finished" && len(request.Data.Usage) > 0 {
		for i := range events[:len(events)-1] {
			event := events[i]
			if event.Type == "run.started" && event.Data.Sequence == 1 && event.Data.AttemptID == request.Data.AttemptID && event.Data.RunID == request.Data.RunID {
				batchStartIndex = i
				if events[i].OccurredAt.IsZero() {
					events[i].OccurredAt = s.config.Clock().UTC()
				}
				break
			}
		}
	}
	if len(events) > 8 {
		return nil, hubapi.NativePublicInvalid("Run detail batches are limited to eight events")
	}
	prepared := make([]preparedNativeRunEvent, 0, len(events))
	var workItem corestore.WorkItem
	var lease leasestore.Lease
	var previousAttempt leasestore.Attempt
	var previousRunEvent eventstore.Event
	var previousRunEventFound bool
	var cleanupPredecessor *tenantRunCleanupPredecessor
	var checkpointSnapshot *hubrecords.TenantAttemptSnapshot
	var usageFacts runnerUsageFacts
	var usageFactsFound bool
	var replay eventstore.Receipt
	var completionVersion eventstore.CollaborationVersion
	var completionEvidence, completionSnapshot bool
	var replayed bool
	var replaySnapshot *nativeRunReplaySnapshot
	var legacySelector, legacySelectorChecked bool
	allowanceLimit := int64(math.MaxInt64)
	var allowanceUsed int64
	var preProviderRetry leasestore.PreProviderRetryRecord
	var preProviderRetryFound, preProviderRetryChecked, preProviderRetryChangedSource bool
	command := eventstore.RunCommand{Project: scope.Project, WorkItem: tracker.NativeWorkItemID(item), LeaseID: string(request.Data.LeaseID), AttemptID: request.Data.AttemptID, ActorID: actorID, Operation: operation, Key: request.IdempotencyKey, Completion: request.Type == "run.finished" && request.Data.CompletionBody != ""}
	for _, event := range events {
		command.EventIDs = append(command.EventIDs, nativeAttemptHistoryID(event.Type, event.Data))
		command.Sequences = append(command.Sequences, event.Data.Sequence)
	}
	var recordedSequences map[int64]struct{}
	if err := s.readNativeRunCommand(ctx, scope, command, func(ctx context.Context, r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
			return err
		}
		if command.Completion {
			if reader, ok := r.(interface {
				RunnerCompletionFacts() (eventstore.CollaborationVersion, bool, error)
			}); ok {
				var err error
				completionVersion, completionEvidence, err = reader.RunnerCompletionFacts()
				if err != nil {
					return err
				}
				completionSnapshot = true
			}
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		workItem, err = r.WorkItem(ctx, scope.Project, tracker.NativeWorkItemID(item))
		if err != nil {
			return err
		}
		lease, err = r.Lease(ctx, string(request.Data.LeaseID))
		if err != nil {
			return err
		}
		if lease.IssueID != workItem.ID || lease.FencingToken != int64(request.Data.FencingToken) || lease.MachineID == "" || lease.SessionID == "" {
			return &leasestore.FenceError{Check: "snapshot_identity"}
		}
		replay, err = r.Receipt(ctx, actorID, operation, request.IdempotencyKey)
		if err == nil {
			if replay.RequestHash != requestHash {
				return mutation.ErrConflict
			}
			replayed = true
			replaySnapshot, err = readNativeRunReplaySnapshot(ctx, r, scope, item, events)
			return err
		}
		if !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		pinned, err := r.LeasePolicy(ctx, tracker.LeaseID(lease.LeaseID))
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		legacySelector = err == nil && pinned.Selector == nil
		previous, present, err := readTenantRunCleanupPredecessor(ctx, r, scope, request)
		if err != nil {
			return err
		}
		if present {
			cleanupPredecessor = previous
			if (lease.ReleasedAt != nil || !lease.ExpiresAt.After(s.config.Clock().UTC())) && request.Type == "run.finished" && request.Data.Outcome == "cancelled" && len(request.PriorEvents) == 0 {
				if err := readTenantRunCleanupPayload(ctx, r, cleanupPredecessor); err != nil {
					return err
				}
			}
		}
		if err := admitNativeRunEventBatch(ctx, r, scope.Project, workItem.NativeID, lease, events, s.config.Clock().UTC()); err != nil {
			return err
		}
		recordedSequences, err = admitNativeAttemptSequences(ctx, r, request.Data.AttemptID, events)
		if err != nil {
			return err
		}
		if request.Type != "run.finished" && request.Type != "run.checkpointed" {
			var err error
			allowanceLimit, err = s.attachmentQuotaLimit(ctx, r)
			if err != nil {
				return err
			}
			if allowanceLimit < math.MaxInt64 {
				allowanceUsed, err = r.CollaborationBytes(ctx)
				if errors.Is(err, corestore.ErrNotFound) {
					return hubapi.AttachmentAccountingUnavailable()
				}
				if err != nil {
					return err
				}
			}
		}
		if request.Type == "run.finished" && request.Data.Outcome == "failed" && scope.Credential.Runner.RunnerID != "" {
			if sig, retryRunnerID := tracker.MachineFailureRetryTarget(request.Data.TerminalFailure, scope.Credential.Runner.RunnerID); sig != "" && retryRunnerID != "" {
				if retryReader, ok := r.(leasestore.PreProviderRetryReader); ok {
					var err error
					preProviderRetry, preProviderRetryFound, err = retryReader.PreProviderRetry(ctx, scope.Project, workItem.ID, retryRunnerID)
					if err != nil {
						return err
					}
					preProviderRetryChangedSource, err = attemptVerifiedChangedSource(ctx, r, request.Data.Finalization, request.Data.AttemptID)
					if err != nil {
						return err
					}
					preProviderRetryChecked = true
				}
			}
		}
		if cleanupPredecessor != nil && cleanupPredecessor.attempt.CheckpointObjectKey != nil {
			snapshot := hubrecords.TenantAttemptSnapshot{Attempt: cleanupPredecessor.attempt, Lease: cleanupPredecessor.lease, Event: cleanupPredecessor.event}
			if err := hubrecords.ReadTenantAttemptCheckpointPayload(ctx, r, &snapshot); err != nil {
				return err
			}
			checkpointSnapshot = &snapshot
		}
		if request.Type == "run.finished" && request.Data.Sequence > 1 {
			attempt, attemptErr := r.Attempt(ctx, request.Data.AttemptID)
			if attemptErr == nil {
				if attempt.LeaseID != lease.LeaseID || attempt.FencingToken != lease.FencingToken || attempt.IssueID != workItem.ID || attempt.RunID != request.Data.RunID {
					return &leasestore.AttemptConflictError{Check: "tenant_finish_attempt_identity"}
				}
				if attempt.Status != "running" {
					previousAttempt = attempt
					previousRunEvent, attemptErr = r.LatestRunEvent(ctx, scope.Project, attempt.ID)
					if attemptErr != nil {
						return attemptErr
					}
					previousRunEventFound = true
				}
			} else if !errors.Is(attemptErr, corestore.ErrNotFound) && !errors.Is(attemptErr, sql.ErrNoRows) {
				return attemptErr
			}
		}
		if request.Type == "run.finished" && len(request.Data.Usage) > 0 {
			attempt, attemptErr := r.Attempt(ctx, request.Data.AttemptID)
			if attemptErr == nil {
				identity, err := r.RunnerForLease(ctx, lease.LeaseID)
				if err != nil {
					return err
				}
				machine, err := r.Machine(ctx, lease.MachineID)
				if err != nil {
					return err
				}
				placement := "local"
				if machine.SpriteName != "" {
					placement = "sprite"
				}
				usageFacts = runnerUsageFacts{WorkItemID: string(workItem.NativeID), RunnerID: identity.RunnerID, MachineID: lease.MachineID, Placement: placement, StartedAt: attempt.StartedAt, EndedAt: s.config.Clock().UTC()}
				usageFactsFound = true
			} else if errors.Is(attemptErr, corestore.ErrNotFound) || errors.Is(attemptErr, sql.ErrNoRows) {
				identity, err := r.RunnerForLease(ctx, lease.LeaseID)
				if err != nil {
					return err
				}
				machine, err := r.Machine(ctx, lease.MachineID)
				if err != nil {
					return err
				}
				placement := "local"
				if machine.SpriteName != "" {
					placement = "sprite"
				}
				startedAt := lease.AcquiredAt
				if batchStartIndex >= 0 {
					startedAt = events[batchStartIndex].OccurredAt
				}
				usageFacts = runnerUsageFacts{WorkItemID: string(workItem.NativeID), RunnerID: identity.RunnerID, MachineID: lease.MachineID, Placement: placement, StartedAt: startedAt, EndedAt: s.config.Clock().UTC()}
				usageFactsFound = true
			} else if !errors.Is(attemptErr, corestore.ErrNotFound) && !errors.Is(attemptErr, sql.ErrNoRows) {
				return attemptErr
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if replayed {
		if err := s.reconcileNativeRunEventReplay(ctx, scope, item, events, replay, replaySnapshot); err != nil {
			return nil, err
		}
		return content.Receipt(ctx, replay)
	}
	termination := (lease.ReleasedAt != nil || !lease.ExpiresAt.After(s.config.Clock().UTC())) && request.Type == "run.finished" && request.Data.Outcome == "cancelled" && request.Data.Sequence > 1 && len(request.PriorEvents) == 0
	if termination && !nativeTerminationData(request.Data) {
		return nil, nativeExecutionConflict("Released execution may acknowledge termination only")
	}
	if legacySelector && !termination {
		if err := s.checkLegacyLeaseSelector(ctx, scope, tracker.LeaseID(lease.LeaseID)); err != nil {
			return nil, err
		}
		legacySelectorChecked = true
	}
	var cleanupData *tracker.NativeRunData
	var committedCleanupData map[int64]*tracker.NativeRunData
	if termination && cleanupPredecessor != nil {
		cleanupData, err = s.readTenantTerminationCleanupData(ctx, *cleanupPredecessor)
	} else if !termination {
		cleanupData, committedCleanupData, err = readTenantRunCleanupData(ctx, content, cleanupPredecessor)
	}
	if err != nil {
		return nil, err
	}
	if termination {
		if request.Worker != nil || previousAttempt.CleanupAcknowledgedAt != nil || cleanupData == nil || !nativeCleanupOwnerMatches(request.Data, *cleanupData) {
			return nil, &leasestore.AttemptConflictError{Check: "tenant_termination_owner"}
		}
		next := request.Data.Sequence
		request.Data = *cleanupData
		request.Data.Sequence, request.Data.Outcome = next, "cancelled"
		events = []tracker.NativeRunEvent{request}
		previousRunEventFound = false
	}
	var effectiveCheckpoint *tracker.NativeCheckpoint
	recordedDisposition := termination && cleanupPredecessor != nil && cleanupPredecessor.attempt.ClaimDisposition != nil
	if checkpointSnapshot != nil && !recordedDisposition {
		effectiveCheckpoint, err = s.readNativeAttemptCheckpointTenant(ctx, *checkpointSnapshot)
		if err != nil {
			return nil, err
		}
	}
	var previousRunData *tracker.NativeRunData
	if previousRunEventFound {
		previous, err := content.Event(ctx, previousRunEvent)
		if err != nil {
			return nil, err
		}
		if previous.Data.Run == nil {
			return nil, &leasestore.AttemptConflictError{Check: "tenant_previous_run_missing"}
		}
		previousData := *previous.Data.Run
		previousRunData = &previousData
		if request.Data.Runtime != nil && previousData.Runtime != nil {
			copy := *request.Data.Runtime
			copy.RepairDependencies = append([]tracker.NativeWorkItemID(nil), previousData.Runtime.RepairDependencies...)
			request.Data.Runtime = &copy
		}
		if request.OccurredAt.IsZero() {
			request.OccurredAt = nativeUsageIntervalEnd(previousData.Usage)
			if request.OccurredAt.IsZero() {
				request.OccurredAt = previousAttempt.UpdatedAt
			}
		}
		preserveNativeUsageIntervals(previousData.Usage, request.Data.Usage)
	}
	if request.Type == "run.finished" && len(request.Data.Usage) > 0 && !termination {
		if request.OccurredAt.IsZero() {
			request.OccurredAt = s.config.Clock().UTC()
		}
		if usageFactsFound {
			for i := range request.Data.Usage {
				if request.Data.Usage[i].From.IsZero() {
					request.Data.Usage[i].From = usageFacts.StartedAt
				}
				if request.Data.Usage[i].To.IsZero() {
					request.Data.Usage[i].To = request.OccurredAt
				}
			}
		}
		if usageFactsFound {
			usageFacts.EndedAt = request.OccurredAt
		}
	}
	if request.Data.MachineID != "" && string(request.Data.MachineID) != lease.MachineID || request.Data.SessionID != "" && request.Data.SessionID != lease.SessionID || request.Data.RunnerID != "" && request.Data.RunnerID != scope.Credential.Runner.RunnerID {
		return nil, nativeRejection(hubapi.NativePublicInvalid("Execution identity must match the authenticated lease owner"), "owner_validation", "data")
	}
	request.Data.MachineID = tracker.MachineID(lease.MachineID)
	request.Data.SessionID = lease.SessionID
	request.Data.RunnerID = scope.Credential.Runner.RunnerID
	if previousRunEventFound {
		s.recordWorkerHubVersion(previousRunData, &request.Data)
	}
	if disposition := request.Data.Disposition; !termination && request.Type == "run.finished" && request.Data.Outcome == "succeeded" && disposition != nil && disposition.Status == "blocked" && !disposition.HumanAction && disposition.ReasonCode == "" && len(disposition.BlockerEvidence) > 0 && (previousRunData == nil || !nativeUsageCorrection(*previousRunData, request.Data)) {
		project, err := s.ReadProjectMetadata(ctx, scope)
		if err != nil {
			return nil, err
		}
		normalizeRunnerDependencyDisposition(&request.Data, project)
	}
	request.PriorEvents = nil
	events[len(events)-1] = request
	usageCorrection := false
	if previousRunEventFound && !termination && (hasPriorEvents || request.Data.Sequence != previousAttempt.Sequence || previousRunEvent.Type == "run.finished" && previousRunEvent.HistoryHidden) {
		if hasPriorEvents || request.Type != "run.finished" || request.Data.Outcome != previousAttempt.Status || request.Data.Sequence < previousAttempt.Sequence || request.Data.Sequence > previousAttempt.Sequence+1 {
			return nil, &leasestore.AttemptConflictError{Check: "tenant_usage_correction_seq"}
		}
		if previousRunData == nil || previousRunEvent.Type != "run.finished" || previousRunData.AttemptID != previousAttempt.ID || previousRunData.Sequence != previousAttempt.Sequence || !nativeUsageCorrection(*previousRunData, request.Data) {
			return nil, &leasestore.AttemptConflictError{Check: "tenant_usage_correction_diff"}
		}
		usageCorrection = true
	}
	requestKnownDuplicate := !termination && !usageCorrection && len(recordedSequences) > 0
	if requestKnownDuplicate {
		_, requestKnownDuplicate = recordedSequences[request.Data.Sequence]
	}
	if requestKnownDuplicate {
		usageFactsFound = false
	}
	var usageHistorical, usageCosts []billingstore.CostObservation
	if !termination && len(request.Data.Usage) > 0 && cleanupPredecessor != nil && cleanupPredecessor.attempt.Status != "running" {
		usageHistorical, err = s.prepareAttemptUsageHistory(ctx, scope, workItem.NativeID, request, cleanupPredecessor.attempt)
		if err != nil {
			return nil, err
		}
	}
	if usageFactsFound && !termination {
		usageCosts, err = s.prepareRunnerCostRecords(ctx, scope, store, request, usageFacts, s.config.Clock().UTC(), usageHistorical...)
		if err != nil {
			return nil, err
		}
	}
	landingState := ""
	if cleanupPredecessor != nil {
		landingState = cleanupPredecessor.event.FromState
	}
	for i, event := range events {
		predecessor := cleanupData
		if committed := committedCleanupData[event.Data.Sequence]; committed != nil {
			predecessor = committed
		}
		if err := preserveTenantRunCleanup(predecessor, &event.Data); err != nil {
			return nil, err
		}
		s.recordWorkerHubVersion(predecessor, &event.Data)
		if cleanupData == nil || event.Data.Sequence > cleanupData.Sequence {
			value := event.Data
			cleanupData = &value
		}
		if !termination {
			if err := validateNativeRunEvent(event); err != nil {
				return nil, err
			}
		}
		if event.Data.AttemptID != request.Data.AttemptID || event.Data.RunID != request.Data.RunID || event.Data.LeaseID != request.Data.LeaseID || event.Data.FencingToken != request.Data.FencingToken || len(event.PriorEvents) != 0 || event.WorkerCleanup != nil {
			return nil, hubapi.NativePublicInvalid("Run detail batch must contain ordered observations for one execution")
		}
		prefixAllowed := event.Type == "run.observed"
		if i == 0 && event.Type == "run.started" && event.Data.Sequence == 1 && request.Type == "run.finished" {
			prefixAllowed = true
		}
		if i < len(events)-1 && !prefixAllowed {
			return nil, hubapi.NativePublicInvalid("Run detail batch must contain ordered observations for one execution")
		}
		if event.Worker != nil && scope.Credential.Runner.RunnerID == "" {
			return nil, hubscope.RunnerUnauthorized()
		}
		if event.Data.MachineID != "" && string(event.Data.MachineID) != lease.MachineID || event.Data.SessionID != "" && event.Data.SessionID != lease.SessionID || event.Data.RunnerID != "" && event.Data.RunnerID != scope.Credential.Runner.RunnerID {
			return nil, nativeRejection(hubapi.NativePublicInvalid("Execution identity must match the authenticated lease owner"), "owner_validation", "data")
		}
		event.Data.MachineID, event.Data.SessionID, event.Data.RunnerID = tracker.MachineID(lease.MachineID), lease.SessionID, scope.Credential.Runner.RunnerID
		var landingProof *hubrecords.NativeLandingAuthority
		if l := nativeLandingClaim(event); !termination && l != nil && l.Landed {
			for _, previous := range prepared {
				if proof := previous.authority.Landing; proof != nil && proof.Change.ID == l.ChangeID {
					landingProof = proof
					break
				}
			}
			if landingProof == nil {
				proof, found, err := s.prepareNativeLandingAuthority(ctx, scope, tracker.NativeWorkItemID(item), content, l.ChangeID)
				if err != nil {
					return nil, err
				}
				if found {
					landingProof = &proof
				}
			}
		}
		_, knownDuplicate := recordedSequences[event.Data.Sequence]
		knownDuplicate = knownDuplicate && !termination && (i != len(events)-1 || !usageCorrection)
		var dependencies *preparedRunnerDependencies
		if !termination && !knownDuplicate && (i != len(events)-1 || !usageCorrection) {
			prepared, present, err := s.prepareRunnerDependencies(ctx, scope, store, workItem, event)
			if err != nil {
				return nil, err
			}
			if present {
				dependencies = prepared
			}
		}
		var independent *preparedIndependentRepairs
		if event.Data.Runtime != nil {
			copy := *event.Data.Runtime
			copy.RepairDependencies = nil
			if (usageCorrection || knownDuplicate) && i == len(events)-1 && previousRunData != nil && previousRunData.Runtime != nil {
				copy.RepairDependencies = append([]tracker.NativeWorkItemID(nil), previousRunData.Runtime.RepairDependencies...)
			} else if knownDuplicate && committedCleanupData[event.Data.Sequence] != nil && committedCleanupData[event.Data.Sequence].Runtime != nil {
				copy.RepairDependencies = append([]tracker.NativeWorkItemID(nil), committedCleanupData[event.Data.Sequence].Runtime.RepairDependencies...)
			}
			event.Data.Runtime = &copy
		}
		if !termination && !knownDuplicate && !usageCorrection && event.Type == "run.finished" && event.Data.Outcome == "failed" && event.Data.Runtime != nil && event.Data.Runtime.Validation != nil && event.Data.Runtime.Validation.ExitCode != 0 && event.Data.Runtime.Validation.BaseReproduction != nil && event.Data.Runtime.Landing == nil {
			issue, err := s.readWorkItem(ctx, scope, item)
			if err != nil {
				return nil, err
			}
			failures := independentRunFailures(issue, event.Data, effectiveCheckpoint)
			independent, _, err = s.prepareIndependentRepairsWithDetails(ctx, scope, store, issue.WorkItemID, failures, event.Data.AttemptID, s.config.Clock().UTC())
			if err != nil {
				return nil, err
			}
			if independent != nil && event.Data.Runtime != nil {
				event.Data.Runtime.RepairDependencies = independent.dependencies
			}
		}
		data, err := json.Marshal(event.Data)
		if err != nil {
			return nil, err
		}
		if committed := committedCleanupData[event.Data.Sequence]; committed != nil {
			expected, err := json.Marshal(committed)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(data, expected) {
				return nil, &leasestore.AttemptConflictError{Check: "tenant_committed_cleanup_diff"}
			}
		}
		if !knownDuplicate && allowanceLimit < math.MaxInt64 {
			expected, _, err := attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(data))
			if err != nil {
				return nil, err
			}
			if expected.CompressedSize > allowanceLimit-allowanceUsed {
				charged := false
				if protector.publisher == nil {
					if err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						object, err := r.ArchiveObjectByReference(ctx, expected)
						if errors.Is(err, corestore.ErrNotFound) {
							return nil
						}
						if err != nil {
							return err
						}
						charged = object.CollaborationBytes != 0
						return nil
					}); err != nil {
						return nil, err
					}
				}
				if !charged {
					return nil, &hostedplans.LimitError{Resource: "collaboration_bytes", Allowance: allowanceLimit, Consumption: allowanceUsed}
				}
			}
		}
		var ref attachment.ArchiveReference
		if knownDuplicate {
			ref, _, err = attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(data))
			if err != nil {
				return nil, err
			}
		} else {
			ref, err = protector.StoreAttemptDetail(ctx, string(scope.Organization), fmt.Sprintf("attempt:%s:%d:payload", event.Data.AttemptID, event.Data.Sequence), data)
			if err != nil {
				return nil, err
			}
			if err := validateNativeDetailReference(ctx, store, scope.Organization, ref, data); err != nil {
				return nil, err
			}
			contentRefs[ref.Key] = ref
		}
		status, err := nativeRunAttemptStatus(event)
		if err != nil {
			return nil, err
		}
		attemptEvent := leasestore.AttemptEvent{
			Worker:                event.Worker,
			Usage:                 event.Data.Usage,
			WorkerCleanupRequired: new(nativeRunCleanupRequired(event.Data)),
			ID:                    event.Data.AttemptID,
			Fence:                 leasestore.Fence{LeaseID: string(event.Data.LeaseID), FencingToken: int64(event.Data.FencingToken)},
			RunID:                 event.Data.RunID, Sequence: event.Data.Sequence, Status: status,
			DispatchGeneration: 0, PayloadObjectKey: ref.Key, PayloadReference: ref, UsageCorrection: i == len(events)-1 && usageCorrection, Termination: termination, RuntimeOrdered: true,
			Failure:  attemptFailureSummary(event.Data, status),
			Identity: leasestore.NewAttemptIdentity(event.Data),
		}
		if knownDuplicate {
			attemptEvent.PayloadReference = attachment.ArchiveReference{}
		}
		if !attemptEvent.UsageCorrection {
			if disposition := event.Data.Disposition; disposition != nil && disposition.HumanAction {
				attemptEvent.HumanActionStatus = new(disposition.Status)
			} else if predecessor != nil && predecessor.Disposition != nil && predecessor.Disposition.HumanAction {
				attemptEvent.HumanActionStatus = new("")
			}
		}
		if event.Data.Runtime != nil {
			attemptEvent.LocalAttemptID = event.Data.Runtime.LocalAttemptID
			heartbeat := event.Data.Runtime.HeartbeatAt
			attemptEvent.RuntimeHeartbeatAt = &heartbeat
		}
		if event.Data.Sequence == 1 && event.Type == "run.started" && batchStartIndex == i {
			attemptEvent.StartedAt = event.OccurredAt
		}
		var artifactList attachment.ArchiveReference
		if event.Data.Handoff != nil && !termination {
			checkpoint, err := json.Marshal(checkpointPayload{Checkpoint: event.Data.Handoff, ArtifactIDs: event.Data.ArtifactIDs})
			if err != nil {
				return nil, err
			}
			var checkpointRef attachment.ArchiveReference
			if knownDuplicate {
				checkpointRef, _, err = attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(checkpoint))
				if err != nil {
					return nil, err
				}
			} else {
				checkpointRef, err = protector.StoreAttemptDetail(ctx, string(scope.Organization), fmt.Sprintf("attempt:%s:%d:checkpoint", event.Data.AttemptID, event.Data.Sequence), checkpoint)
				if err != nil {
					return nil, err
				}
				if err := validateNativeDetailReference(ctx, store, scope.Organization, checkpointRef, checkpoint); err != nil {
					return nil, err
				}
				contentRefs[checkpointRef.Key] = checkpointRef
				attemptEvent.CheckpointReference = checkpointRef
			}
			attemptEvent.CheckpointPreservesSource = new(event.Data.Handoff.PreservesSource())
			attemptEvent.CheckpointObjectKey = &checkpointRef.Key
		}
		if len(event.Data.ArtifactIDs) > 0 && !termination {
			artifacts, err := json.Marshal(event.Data.ArtifactIDs)
			if err != nil {
				return nil, err
			}
			var artifactRef attachment.ArchiveReference
			if knownDuplicate {
				artifactRef, _, err = attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(artifacts))
				if err != nil {
					return nil, err
				}
			} else {
				artifactRef, err = protector.StoreAttemptDetail(ctx, string(scope.Organization), fmt.Sprintf("attempt:%s:%d:artifacts", event.Data.AttemptID, event.Data.Sequence), artifacts)
				if err != nil {
					return nil, err
				}
				if err := validateNativeDetailReference(ctx, store, scope.Organization, artifactRef, artifacts); err != nil {
					return nil, err
				}
				contentRefs[artifactRef.Key] = artifactRef
				artifactList = artifactRef
			}
			attemptEvent.ArtifactsObjectKey = &artifactRef.Key
		}
		dataRecord := tracker.CollaborationData{Run: &event.Data}
		if landing := event.Data.Runtime; landing != nil && landing.Landing != nil {
			dataRecord.FromState = hubapi.ValueOrEmpty(workItem.WorkflowStateName)
			if cleanupPredecessor != nil && predecessor != nil && predecessor.Runtime != nil && sameNativeLandingObservation(predecessor.Runtime.Landing, landing.Landing) {
				dataRecord.FromState = landingState
			}
			landingState = dataRecord.FromState
		}

		if event.Type == "run.finished" && !termination {
			dataRecord.Revision = tracker.Revision(workItem.Revision)
			if dependencies != nil {
				dataRecord.Revision = tracker.Revision(dependencies.final.Revision)
			}
		}
		collaboration := tracker.CollaborationEvent{
			ID: nativeAttemptHistoryID(event.Type, event.Data), OrganizationID: scope.Organization, ProjectID: scope.Project,
			AggregateType: "issue", AggregateID: tracker.NativeWorkItemID(item), Type: event.Type,
			SchemaVersion: 1, RecordedAt: s.config.Clock().UTC().Truncate(time.Microsecond), Actor: scope.Actor(), Data: dataRecord,
		}
		var usageReport *reportstore.AttemptUsage
		if termination || len(event.Data.Usage) > 0 {
			prepared := prepareAttemptUsage(scope, workItem.NativeID, event, s.usagePrices(), collaboration.RecordedAt)
			if termination {
				prepared.Termination, prepared.Totals = true, nil
			}
			usageReport = &prepared
		}
		var history eventstore.Event
		if !knownDuplicate {
			raw, err := json.Marshal(collaboration)
			if err != nil {
				return nil, err
			}
			history, err = eventstore.NewContent(store).PrepareEvent(ctx, scope.Organization, raw, usageReport)
			if err != nil {
				return nil, err
			}
			history.HistoryHidden = i == len(events)-1 && usageCorrection || event.Type == "run.observed" && predecessor != nil && !nativeRuntimeHistoryChanged(predecessor.Runtime, event.Data.Runtime)
		}
		authority := NativeRunEventAuthority{BatchThrough: events[len(events)-1].Data.Sequence, Termination: termination, Scope: scope, OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItem: workItem, Lease: lease, UsageCorrection: attemptEvent.UsageCorrection, Event: event, RequireSelector: !termination, LegacySelectorChecked: legacySelectorChecked}
		if history.PayloadObjectKey != "" {
			contentRefs[history.PayloadObjectKey] = eventstore.Reference(history.PayloadObjectKey, history.PayloadSHA256, history.PayloadBytes, history.PayloadContentBytes)
		}
		authority.Landing = landingProof
		if !termination && len(event.Data.Usage) > 0 {
			authority.UsageReport = *usageReport
			authority.UsageReport.Historical = usageHistorical
		}
		if i == len(events)-1 && usageFactsFound && !termination {
			facts := usageFacts
			authority.UsageFacts = &facts
			authority.UsageCosts = usageCosts
		}
		if !termination && !knownDuplicate && tenantRunPRPublication(event.Data) != nil {
			publication, err := s.prepareTenantPRPublication(ctx, &authority, predecessor)
			if err != nil {
				return nil, err
			}
			authority.Publication = &publication
		}
		if event.Data.Handoff != nil && !termination && (cleanupPredecessor == nil || event.Data.Sequence > cleanupPredecessor.attempt.Sequence) {
			effectiveCheckpoint = event.Data.Handoff
		}
		preparedEvent := preparedNativeRunEvent{artifactList: artifactList, independent: independent, dependencies: dependencies, authority: authority, attempt: attemptEvent, history: history, claimDisposition: nativeAttemptClaimDisposition(event.Data, effectiveCheckpoint, scope.Project), knownDuplicate: knownDuplicate}
		if recordedDisposition {
			preparedEvent.claimDisposition = *cleanupPredecessor.attempt.ClaimDisposition
		}
		if i == len(events)-1 && usageCorrection {
			preparedEvent.previousAttempt, preparedEvent.previousEvent = previousAttempt, previousRunEvent
		}
		if event.Type == "run.finished" && !knownDuplicate && !attemptEvent.UsageCorrection && !termination && event.Data.CompletionBody != "" {
			hasEvidence := completionEvidence
			if !completionSnapshot {
				err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
					rows, err := r.AttachmentEvidence(ctx, scope.Project, tracker.NativeWorkItemID(item), event.Data.AttemptID, 1)
					hasEvidence = len(rows) != 0
					return err
				})
				if err != nil {
					return nil, err
				}
			}
			if hasEvidence {
				var offset int64
				for _, earlier := range prepared {
					if earlier.attempt.Sequence > previousAttempt.Sequence {
						offset++
					}
				}
				var publication hubrecords.AttachmentEvidencePublication
				var err error
				completionItem := workItem
				if dependencies != nil {
					completionItem = dependencies.final
					publication, err = s.prepareEvidenceCommentRecord(ctx, scope, store, completionItem, dependencies.version, event.Data.CompletionBody, offset)
				} else if completionSnapshot {
					publication, err = s.prepareEvidenceCommentRecord(ctx, scope, store, workItem, completionVersion, event.Data.CompletionBody, offset)
				} else {
					publication, err = s.prepareEvidenceCommentWithDetails(ctx, scope, store, tracker.NativeWorkItemID(item), event.Data.CompletionBody, offset)
				}
				if err != nil {
					return nil, err
				}
				if publication.Plan.Current.EventSequence-offset != completionItem.EventSequence || publication.Plan.Current.Revision != completionItem.Revision {
					return nil, corestore.ErrSerializationFailure
				}
				preparedEvent.completion = &publication
			}
		}
		preparedEvent.authority.Termination = termination
		preparedEvent.attempt.Termination = termination
		prepared = append(prepared, preparedEvent)
	}

	response := json.RawMessage(`{"accepted":true}`)
	var preparedRetry *leasestore.PreProviderRetryRecord
	if preProviderRetryChecked && !termination && !usageCorrection && request.Type == "run.finished" && request.Data.Outcome == "failed" {
		if sig, retryRunnerID := tracker.MachineFailureRetryTarget(request.Data.TerminalFailure, scope.Credential.Runner.RunnerID); sig != "" && retryRunnerID != "" {
			var streak int
			var eligibleAt time.Time
			now := s.config.Clock().UTC().Truncate(time.Microsecond)
			if preProviderRetryFound && preProviderRetry.AttemptID == request.Data.AttemptID {
				streak = preProviderRetry.Streak
				eligibleAt = preProviderRetry.RetryEligibleAt.UTC()
			} else {
				streak = 1
				if preProviderRetryFound && !preProviderRetryChangedSource {
					streak = preProviderRetry.Streak + 1
				}
				delay := tracker.JitteredFailureRetryDelay(
					tracker.FailureRetryDelay(streak, s.config.FailureRetryBaseDelay, s.config.MaxRetryBackoff),
					s.config.RetryJitter,
				)
				eligibleAt = now.Add(delay).Truncate(time.Microsecond)
			}
			record := leasestore.PreProviderRetryRecord{
				OrganizationID:   scope.Organization,
				ProjectID:        scope.Project,
				IssueID:          workItem.ID,
				RunnerID:         retryRunnerID,
				FailureSignature: sig,
				Streak:           streak,
				RetryEligibleAt:  eligibleAt,
				AttemptID:        request.Data.AttemptID,
				FencingToken:     int64(request.Data.FencingToken),
				UpdatedAt:        now,
			}
			preparedRetry = &record
			encoded, err := json.Marshal(tracker.NativeRunEventResponse{
				Accepted: true,
				Retry: &tracker.NativeRetryReceipt{
					Attempt:         streak,
					RetryEligibleAt: eligibleAt,
					Signature:       sig,
				},
			})
			if err != nil {
				return nil, err
			}
			response = encoded
		}
	}
	receipt, err := content.PrepareReceipt(ctx, eventstore.Receipt{
		OrganizationID: scope.Organization, ActorID: actorID, Operation: operation,
		CommandKey: request.IdempotencyKey, RequestHash: requestHash, CreatedAt: s.config.Clock().UTC(),
	}, response)
	if err != nil {
		return nil, err
	}
	contentRefs[receipt.PayloadObjectKey] = eventstore.Reference(receipt.PayloadObjectKey, receipt.PayloadSHA256, receipt.PayloadBytes, receipt.PayloadContentBytes)
	if err := protector.FlushExternalUploads(ctx); err != nil {
		return nil, err
	}
	writeCommand := s.writeNativeRunCommand
	for _, event := range prepared {
		if event.dependencies != nil {
			dependencies := event.dependencies
			writeCommand = func(ctx context.Context, scope hubscope.NativeScope, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
				return s.writeRunnerDependenciesCommand(ctx, scope, command, dependencies, write)
			}
		}
	}
	for _, event := range prepared {
		if event.independent != nil {
			writeCommand = func(ctx context.Context, scope hubscope.NativeScope, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
				return s.writeNativeClaimCommand(ctx, scope, write)
			}
		}
	}
	if termination {
		writeCommand = func(ctx context.Context, scope hubscope.NativeScope, command eventstore.RunCommand, write func(context.Context, tenantstore.Writer) error) error {
			return s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error { return write(ctx, w) })
		}
	}
	protector.active = false
	var unpublished map[string]struct{}
	err = writeCommand(ctx, scope, command, func(ctx context.Context, w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		old, err := w.Receipt(ctx, actorID, operation, request.IdempotencyKey)
		if err == nil {
			if old.RequestHash != requestHash {
				return mutation.ErrConflict
			}
			replay, replayed = old, true
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		limit := int64(math.MaxInt64)
		if request.Type != "run.finished" && request.Type != "run.checkpointed" {
			var err error
			limit, err = s.attachmentQuotaLimit(ctx, w)
			if err != nil {
				return err
			}
		}
		for _, event := range prepared {
			if event.independent != nil {
				refusal, err := s.checkIndependentRepairs(ctx, w, scope, event.independent)
				if err != nil {
					return err
				}
				if refusal != event.independent.refusal {
					return corestore.ErrSerializationFailure
				}
			}
		}
		if err := w.LockWorkItemProject(ctx, scope.Project); err != nil {
			return err
		}
		workItem, err := w.LockWorkItem(ctx, scope.Project, tracker.NativeWorkItemID(item))
		if err != nil {
			return err
		}
		lease, err := w.Lease(ctx, string(request.Data.LeaseID))
		if err != nil {
			return err
		}
		if workItem.ID != prepared[0].authority.WorkItem.ID || lease.IssueID != workItem.ID || lease.MachineID != prepared[0].authority.Lease.MachineID || lease.SessionID != prepared[0].authority.Lease.SessionID {
			return &leasestore.FenceError{Check: "mutation_identity"}
		}
		if err := w.LockArchiveAccounting(ctx); err != nil {
			return err
		}
		if err := protector.RequireStaged(ctx, w); err != nil {
			return err
		}
		for _, event := range prepared {
			if event.completion != nil {
				if err := w.LockArchiveAccounting(ctx); err != nil {
					return err
				}
				break
			}
		}
		growth, err := s.prepareRunEventGrowth(ctx, w, request.Type == "run.finished" || request.Type == "run.checkpointed")
		if err != nil {
			return err
		}
		unpublished = map[string]struct{}{}
		var appended int64
		for _, event := range prepared {
			authority := event.authority
			authority.WorkItem, authority.Lease = workItem, lease
			authority.ReplayPrefix = committedCleanupData[event.attempt.Sequence] != nil
			if event.attempt.UsageCorrection {
				currentAttempt, err := w.Attempt(ctx, event.attempt.ID)
				if err != nil {
					return err
				}
				if currentAttempt.ID != event.previousAttempt.ID || currentAttempt.LeaseID != event.previousAttempt.LeaseID || currentAttempt.FencingToken != event.previousAttempt.FencingToken || currentAttempt.RunID != event.previousAttempt.RunID || currentAttempt.Sequence != event.previousAttempt.Sequence || currentAttempt.Status != event.previousAttempt.Status || currentAttempt.UpdatedAt != event.previousAttempt.UpdatedAt {
					return &leasestore.AttemptConflictError{Check: "tenant_usage_correction_current_attempt"}
				}
				currentEvent, err := w.LatestRunEvent(ctx, scope.Project, event.attempt.ID)
				if err != nil {
					return err
				}
				if currentEvent.ID != event.previousEvent.ID || currentEvent.Sequence != event.previousEvent.Sequence || currentEvent.PayloadSHA256 != event.previousEvent.PayloadSHA256 {
					return &leasestore.AttemptConflictError{Check: "tenant_usage_correction_current_event"}
				}
			}
			if f := authority.Event.Data.Finalization; !authority.Termination && f != nil && f.ChangeID != "" {
				if err := validateNativeFinalizationAuthority(ctx, w, authority.ProjectID, workItem, f); err != nil {
					return err
				}
			}
			if err := s.config.NativeRunEvents.ValidateNativeRunEvent(ctx, w, &authority); err != nil {
				return err
			}
			if l := nativeLandingClaim(authority.Event); !authority.Termination && l != nil {
				if err := validateNativeLandingAuthority(ctx, w, &authority, workItem, l); err != nil {
					return err
				}
			}
			attemptEvent := event.attempt
			if l := nativeLandingClaim(authority.Event); !authority.Termination && !attemptEvent.UsageCorrection && authority.Landing != nil && l != nil && l.Landed && l.WorkspaceRetired && authority.Event.Type == "run.finished" && attemptEvent.Status == "succeeded" {
				attemptEvent.WorkspaceRetired = true
			}
			attemptEvent.DispatchGeneration = authority.DispatchGeneration
			attempt, duplicate, err := w.RecordAttemptEvent(ctx, attemptEvent)
			if err != nil {
				return err
			}
			if attempt.ID != attemptEvent.ID || attempt.RunID != attemptEvent.RunID || attempt.FencingToken != attemptEvent.Fence.FencingToken ||
				duplicate && attempt.Sequence < attemptEvent.Sequence || !duplicate && attempt.Sequence != attemptEvent.Sequence {
				return &leasestore.AttemptConflictError{Check: "tenant_recorded_attempt_mismatch"}
			}
			if event.knownDuplicate && !duplicate {
				return &leasestore.AttemptConflictError{Check: "tenant_known_duplicate_not_duplicate"}
			}
			if duplicate {
				if preparedRetry != nil && event.attempt.Sequence == request.Data.Sequence {
					return corestore.ErrSerializationFailure
				}
				if event.history.PayloadObjectKey != "" {
					unpublished[event.history.PayloadObjectKey] = struct{}{}
				}
				if !event.knownDuplicate {
					if event.attempt.PayloadObjectKey != "" && event.attempt.PayloadObjectKey != attempt.PayloadObjectKey {
						unpublished[event.attempt.PayloadObjectKey] = struct{}{}
					}
					if event.attempt.CheckpointObjectKey != nil && (attempt.CheckpointObjectKey == nil || *event.attempt.CheckpointObjectKey != *attempt.CheckpointObjectKey) {
						unpublished[*event.attempt.CheckpointObjectKey] = struct{}{}
					}
					if event.attempt.ArtifactsObjectKey != nil && (attempt.ArtifactsObjectKey == nil || *event.attempt.ArtifactsObjectKey != *attempt.ArtifactsObjectKey) {
						unpublished[*event.attempt.ArtifactsObjectKey] = struct{}{}
					}
				}
				addUsageCostUnpublishedKeys(unpublished, event.authority.UsageCosts)
				addEvidenceCompletionUnpublishedKeys(unpublished, event.completion)
				addRunnerDependenciesUnpublishedKeys(unpublished, event.dependencies)
				addIndependentRepairsUnpublishedKeys(unpublished, event.independent)
				continue
			}
			if ref := event.artifactList; ref.Key != "" {
				archiveID := "archive_" + ref.SHA256
				if ref.ExecutionScoped(string(scope.Organization)) {
					archiveID = contentArchiveID(string(scope.Organization), ref)
				}
				if _, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: scope.Organization, ID: archiveID, Reference: ref, CreatedAt: s.config.Clock().UTC()}); err != nil {
					return err
				}
			}
			if err := w.SetAttemptClaimFacts(ctx, attemptClaimFacts(attempt, event.claimDisposition, false)); err != nil {
				return err
			}
			if event.dependencies != nil {
				if err := applyRunnerDependencies(ctx, w, event.dependencies); err != nil {
					return err
				}
			}
			if event.completion != nil {
				apply := func(writer tenantstore.Writer) error {
					return s.publishEvidenceCompletion(ctx, writer, *event.completion)
				}
				if participant, ok := w.(interface {
					WithRunEventParticipant(context.Context, func(tenantstore.Writer) error) error
				}); ok {
					if err := participant.WithRunEventParticipant(ctx, apply); err != nil {
						return err
					}
				} else if err := apply(w); err != nil {
					return err
				}
			}

			if err := s.applyIndependentRepairs(ctx, w, scope, event.independent); err != nil {
				return err
			}
			if event.independent != nil && event.independent.refusal != "" {
				addIndependentRepairsUnpublishedKeys(unpublished, event.independent)
			}
			ref := eventstore.Reference(event.history.PayloadObjectKey, event.history.PayloadSHA256, event.history.PayloadBytes, event.history.PayloadContentBytes)
			archiveID := "archive_" + ref.SHA256
			if ref.ExecutionScoped(string(scope.Organization)) {
				archiveID = contentArchiveID(string(scope.Organization), ref)
			}
			if _, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: scope.Organization, ID: archiveID, Reference: ref, CreatedAt: s.config.Clock().UTC()}); err != nil {
				return err
			}
			writtenHistory, err := w.AppendEvent(ctx, event.history)
			if err != nil {
				return err
			}
			appended++
			authority.UsageReport.EventSequence = writtenHistory.Sequence
			authority.UnpublishedContent = unpublished
			if err := s.config.NativeRunEvents.ApplyNativeRunEvent(ctx, w, authority); err != nil {
				return err
			}
			if authority.Event.Type == "run.finished" && !authority.Termination && !attemptEvent.UsageCorrection {
				if retryStore, ok := w.(leasestore.PreProviderRetryWriter); ok {
					sig, retryRunnerID := tracker.MachineFailureRetryTarget(authority.Event.Data.TerminalFailure, scope.Credential.Runner.RunnerID)
					changedSource, err := attemptVerifiedChangedSource(ctx, w, authority.Event.Data.Finalization, authority.Event.Data.AttemptID)
					if err != nil {
						return err
					}
					switch {
					case authority.Event.Data.Outcome == "failed" && sig != "" && retryRunnerID != "":
						existing, found, err := retryStore.PreProviderRetry(ctx, scope.Project, workItem.ID, retryRunnerID)
						if err != nil {
							return err
						}
						if preparedRetry == nil || found != preProviderRetryFound || (found && existing != preProviderRetry) || changedSource != preProviderRetryChangedSource {
							return corestore.ErrSerializationFailure
						}
						if changedSource {
							if err := retryStore.ClearPreProviderRetries(ctx, scope.Project, workItem.ID); err != nil {
								return err
							}
						}
						if err := retryStore.RecordPreProviderRetry(ctx, *preparedRetry); err != nil {
							return err
						}
					case authority.Event.Data.Outcome == "succeeded", changedSource:
						if err := retryStore.ClearPreProviderRetries(ctx, scope.Project, workItem.ID); err != nil {
							return err
						}
					}
				}
			}
		}
		if _, err := w.PutReceipt(ctx, receipt); err != nil {
			return err
		}
		if err := growth.apply(ctx, w, scope.Organization, "run-event/"+actorID+"/"+operation+"/"+request.IdempotencyKey, appended); err != nil {
			return err
		}
		keys := make([]string, 0, len(contentRefs))
		for key := range contentRefs {
			if _, skipped := unpublished[key]; !skipped {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		if owner, ok := w.(interface {
			ChargeRunEventArchives(context.Context, []attachment.ArchiveReference, int64) (billingstore.UsageResult, error)
		}); ok {
			refs := make([]attachment.ArchiveReference, 0, len(keys))
			for _, key := range keys {
				refs = append(refs, contentRefs[key])
			}
			usage, err := owner.ChargeRunEventArchives(ctx, refs, limit)
			if errors.Is(err, corestore.ErrNotFound) {
				return hubapi.AttachmentAccountingUnavailable()
			}
			if err != nil {
				return err
			}
			if !usage.Allowed {
				return &hostedplans.LimitError{Resource: "collaboration_bytes", Allowance: limit, Consumption: usage.Used}
			}
			if err := protector.FlushStagedDetails(ctx, w, unpublished); err != nil {
				return err
			}
			return protector.ReleaseCommitted(ctx, w, unpublished)
		}
		for _, key := range keys {
			object, err := w.ArchiveObjectByReference(ctx, contentRefs[key])
			if err != nil {
				return err
			}
			usage, err := w.ChargeArchiveObject(ctx, object.ID, limit)
			if errors.Is(err, corestore.ErrNotFound) {
				return hubapi.AttachmentAccountingUnavailable()
			}
			if err != nil {
				return err
			}
			if !usage.Allowed {
				return &hostedplans.LimitError{Resource: "collaboration_bytes", Allowance: limit, Consumption: usage.Used}
			}
		}
		if err := protector.FlushStagedDetails(ctx, w, unpublished); err != nil {
			return err
		}
		return protector.ReleaseCommitted(ctx, w, unpublished)
	})
	if err != nil {
		if errors.Is(err, corestore.ErrCommitUncertain) {
			protector.MarkCommitUncertain()
		}
		return nil, err
	}
	if replayed {
		if err := s.reconcileNativeRunEventReplay(ctx, scope, item, events, replay); err != nil {
			return nil, err
		}
		return content.Receipt(ctx, replay)
	}
	protector.MarkCommitted(unpublished)
	s.signalNativeDispatch(scope)
	return response, nil
}

func nativeRunAttemptStatus(event tracker.NativeRunEvent) (string, error) {
	if event.Type != "run.finished" {
		return "running", nil
	}
	switch event.Data.Outcome {
	case "succeeded", "failed", "cancelled", "interrupted":
		return event.Data.Outcome, nil
	default:
		return "", hubapi.NativePublicInvalid("Run outcome is invalid")
	}
}

func nativeUsageIntervalEnd(usage []tracker.NativeUsage) time.Time {
	var end time.Time
	for _, entry := range usage {
		if entry.To.After(end) {
			end = entry.To
		}
	}
	return end
}

func preserveNativeUsageIntervals(previous, next []tracker.NativeUsage) {
	used := make([]bool, len(previous))
	for i := range next {
		for j, prior := range previous {
			if used[j] || prior.Provider != next[i].Provider || prior.Model != next[i].Model || prior.SourceID != next[i].SourceID || prior.UsageKind != next[i].UsageKind {
				continue
			}
			if next[i].From.IsZero() {
				next[i].From = prior.From
			}
			if next[i].To.IsZero() {
				next[i].To = prior.To
			}
			used[j] = true
			break
		}
	}
}

func validateNativeDetailReference(ctx context.Context, store attachment.DetailStore, organization tracker.OrganizationID, ref attachment.ArchiveReference, expected []byte) error {
	if ref.Validate(string(organization)) != nil || ref.BindingID != "" || ref.CustomerOwned || ref.SchemaVersion != 1 || ref.UncompressedSize != int64(len(expected)) {
		return artifact.ErrIntegrity
	}
	actual, err := store.ReadDetail(ctx, string(organization), ref)
	if err != nil {
		return errors.Join(artifact.ErrIntegrity, err)
	}
	if !bytes.Equal(actual, expected) {
		return artifact.ErrIntegrity
	}
	return nil
}

func admitNativeRunEventBatch(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID, lease leasestore.Lease, events []tracker.NativeRunEvent, now time.Time) error {
	request := events[len(events)-1]
	terminating := len(events) == 1 && request.Type == "run.finished" && request.Data.Outcome == "cancelled" && request.Data.Sequence > 1
	if !terminating && (lease.ReleasedAt != nil || !lease.ExpiresAt.After(now)) {
		return &leasestore.FenceError{Check: "lease_current"}
	}
	var stored int64
	attempt, err := r.Attempt(ctx, request.Data.AttemptID)
	switch {
	case errors.Is(err, corestore.ErrNotFound) || errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		stored = attempt.Sequence
	}
	next := stored + 1
	for i, event := range events {
		if i > 0 && event.Data.Sequence <= events[i-1].Data.Sequence {
			return &leasestore.AttemptConflictError{Check: "tenant_batch_seq_order"}
		}
		if event.Data.Sequence > stored {
			if event.Data.Sequence != next {
				return &leasestore.AttemptConflictError{Check: "tenant_batch_seq_gap"}
			}
			next++
			continue
		}
		reader, ok := r.(hubrecords.NativeRunEventReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		if _, err := reader.RunEvent(ctx, project, item, nativeAttemptHistoryID(event.Type, event.Data)); errors.Is(err, corestore.ErrNotFound) {
			return &leasestore.AttemptConflictError{Check: "tenant_batch_history_missing"}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func admitNativeAttemptSequences(ctx context.Context, r tenantstore.Reader, attemptID string, events []tracker.NativeRunEvent) (map[int64]struct{}, error) {
	recorded := map[int64]struct{}{}
	reader, ok := r.(leasestore.AttemptReceiptReader)
	if !ok {
		return recorded, nil
	}
	sequences := make([]int64, 0, len(events))
	for _, event := range events {
		sequences = append(sequences, event.Data.Sequence)
	}
	receipts, err := reader.AttemptReceiptSequences(ctx, attemptID, sequences)
	if err != nil || len(receipts) == 0 {
		return recorded, err
	}
	var persisted int64
	attempt, err := r.Attempt(ctx, attemptID)
	if err == nil {
		persisted = attempt.Sequence
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return nil, err
	}
	if receipts[len(receipts)-1] > persisted {
		return nil, &leasestore.AttemptConflictError{Check: "tenant_receipt_ahead_of_attempt"}
	}
	for _, seq := range receipts {
		recorded[seq] = struct{}{}
	}
	return recorded, nil
}

func nativeAttemptHistoryID(kind string, data tracker.NativeRunData) string {
	digest := sha256.Sum256([]byte(kind + "\n" + data.AttemptID + "\n" + strconv.FormatInt(data.Sequence, 10)))
	return "evt_" + hex.EncodeToString(digest[:16])
}

func (s *Service) reconcileNativeRunEventReplay(ctx context.Context, scope hubscope.NativeScope, item string, events []tracker.NativeRunEvent, receipt eventstore.Receipt, snapshots ...*nativeRunReplaySnapshot) error {
	var snapshot *nativeRunReplaySnapshot
	if len(snapshots) > 0 {
		snapshot = snapshots[0]
	}
	command := eventstore.RunCommand{Project: scope.Project, WorkItem: tracker.NativeWorkItemID(item), ActorID: receipt.ActorID, Operation: receipt.Operation, Key: receipt.CommandKey}
	if len(events) > 0 {
		command.LeaseID = string(events[0].Data.LeaseID)
		command.AttemptID = events[0].Data.AttemptID
	}
	for _, event := range events {
		command.EventIDs = append(command.EventIDs, nativeAttemptHistoryID(event.Type, event.Data))
		command.Sequences = append(command.Sequences, event.Data.Sequence)
	}
	if snapshot == nil {
		if err := s.readNativeRunCommand(ctx, scope, command, func(ctx context.Context, r tenantstore.Reader) error {
			if err := s.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
				return err
			}
			var err error
			snapshot, err = readNativeRunReplaySnapshot(ctx, r, scope, item, events)
			return err
		}); err != nil {
			return err
		}
	}
	rows, attempts := snapshot.rows, snapshot.attempts

	rawStore := s.RunDetailStore()
	store := hubrecords.RunEventDetailStore{DetailStore: rawStore}
	publisher := resolveDetailReferencePublisher(rawStore)
	refs := make([]attachment.ArchiveReference, 0, len(rows))
	for i, row := range rows {
		value, err := eventstore.NewContent(store).Event(ctx, row)
		if err != nil {
			return err
		}
		run, expected := value.Data.Run, events[i].Data
		if run == nil || run.AttemptID != expected.AttemptID || run.RunID != expected.RunID || run.LeaseID != expected.LeaseID || run.FencingToken != expected.FencingToken || run.Sequence != expected.Sequence {
			return artifact.ErrIntegrity
		}
		if attempts[i].Sequence != run.Sequence {
			continue
		}
		raw, err := json.Marshal(run)
		if err != nil {
			return err
		}
		var ref attachment.ArchiveReference
		if attempts[i].PayloadObjectKey != "" {
			prepared, _, err := attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(raw))
			if err != nil {
				return err
			}
			target := prepared
			target.Key = attempts[i].PayloadObjectKey
			if target.Validate(string(scope.Organization)) != nil {
				return artifact.ErrIntegrity
			}
			if target.ExecutionScoped(string(scope.Organization)) {
				published, readErr := store.ReadDetail(ctx, string(scope.Organization), target)
				if readErr == nil {
					if !bytes.Equal(published, raw) {
						return artifact.ErrIntegrity
					}
					ref = target
				} else if (errors.Is(readErr, artifact.ErrMissing) || errors.Is(readErr, fs.ErrNotExist)) && publisher != nil {
					if err := publisher.PublishContentReference(ctx, string(scope.Organization), target, raw); err != nil {
						return hubcontent.ImmutableContentStorageError(err)
					}
					ref = target
				} else {
					return readErr
				}
			}
		}
		if ref == (attachment.ArchiveReference{}) {
			prepared, _, prepErr := attachment.PrepareArchive(string(scope.Organization), 1, bytes.NewReader(raw))
			if prepErr == nil {
				if scoped, scopeErr := attachment.ScopedArchiveReference(string(scope.Organization), prepared, fmt.Sprintf("attempt:%s:%d:payload", run.AttemptID, run.Sequence)); scopeErr == nil {
					if published, readErr := store.ReadDetail(ctx, string(scope.Organization), scoped); readErr == nil && bytes.Equal(published, raw) {
						ref = scoped
					}
				}
				if ref == (attachment.ArchiveReference{}) {
					if published, readErr := store.ReadDetail(ctx, string(scope.Organization), prepared); readErr == nil && bytes.Equal(published, raw) {
						ref = prepared
					}
				}
			}
		}
		if ref == (attachment.ArchiveReference{}) {
			ref, err = store.Restore(ctx, string(scope.Organization), raw)
			if err != nil {
				return err
			}
		}
		if err := validateNativeDetailReference(ctx, store, scope.Organization, ref, raw); err != nil {
			return err
		}
		if attempts[i].PayloadObjectKey != ref.Key {
			return artifact.ErrIntegrity
		}
		refs = append(refs, ref)
	}
	return s.writeNativeRunCommand(ctx, scope, command, func(ctx context.Context, w tenantstore.Writer) error {
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		current, err := w.Receipt(ctx, receipt.ActorID, receipt.Operation, receipt.CommandKey)
		if err != nil {
			return err
		}
		if current.RequestHash != receipt.RequestHash {
			return corestore.ErrRevisionConflict
		}
		for _, ref := range refs {
			archiveID := "archive_" + ref.SHA256
			if ref.ExecutionScoped(string(scope.Organization)) {
				archiveID = contentArchiveID(string(scope.Organization), ref)
			}
			if _, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{OrganizationID: scope.Organization, ID: archiveID, Reference: ref, CreatedAt: receipt.CreatedAt}); err != nil {
				return err
			}
		}
		return nil
	})
}

type runEventContentFlightKey struct {
	org tracker.OrganizationID
	key string
}

type runEventContentFlightEntry struct {
	active         int
	waiters        int
	deleting       bool
	needsReconcile bool
	done           chan struct{}
}

type runEventContentFlight struct {
	mu             sync.Mutex
	entries        map[runEventContentFlightKey]*runEventContentFlightEntry
	uncertain      map[tracker.OrganizationID]map[string]attachment.ArchiveReference
	durableCursors map[tracker.OrganizationID]string
}

func addWorkItemRecordFieldUnpublishedKeys(unpublished map[string]struct{}, fields hubrecords.WorkItemRecordFields) {
	if fields.Body != "" {
		unpublished[fields.Body] = struct{}{}
	}
	if fields.Contract != nil && *fields.Contract != "" {
		unpublished[*fields.Contract] = struct{}{}
	}
	if fields.Report != nil && *fields.Report != "" {
		unpublished[*fields.Report] = struct{}{}
	}
}

func addScheduledAttributionUnpublishedKeys(unpublished map[string]struct{}, rec scheduledAttributionRecord) {
	if rec.version.PayloadObjectKey != "" {
		unpublished[rec.version.PayloadObjectKey] = struct{}{}
	}
	if rec.event.PayloadObjectKey != "" {
		unpublished[rec.event.PayloadObjectKey] = struct{}{}
	}
	addWorkItemRecordFieldUnpublishedKeys(unpublished, rec.fields)
}

func addUsageCostUnpublishedKeys(unpublished map[string]struct{}, costs []billingstore.CostObservation) {
	for _, record := range costs {
		if record.Reference.Key != "" {
			unpublished[record.Reference.Key] = struct{}{}
		}
	}
}

func addEvidenceCompletionUnpublishedKeys(unpublished map[string]struct{}, completion *hubrecords.AttachmentEvidencePublication) {
	if completion == nil {
		return
	}
	if completion.Version.PayloadObjectKey != "" {
		unpublished[completion.Version.PayloadObjectKey] = struct{}{}
	}
	if completion.Event.PayloadObjectKey != "" {
		unpublished[completion.Event.PayloadObjectKey] = struct{}{}
	}
	addWorkItemRecordFieldUnpublishedKeys(unpublished, completion.Fields)
}

func addRunnerDependenciesUnpublishedKeys(unpublished map[string]struct{}, dependencies *preparedRunnerDependencies) {
	if dependencies == nil || dependencies.state == nil {
		return
	}
	dependencies.state.AddUnpublishedKeys(unpublished)
}

func addIndependentRepairsUnpublishedKeys(unpublished map[string]struct{}, independent *preparedIndependentRepairs) {
	if independent == nil {
		return
	}
	for _, repair := range independent.repairs {
		if repair.priority != nil {
			addScheduledAttributionUnpublishedKeys(unpublished, *repair.priority)
		}
		addScheduledAttributionUnpublishedKeys(unpublished, repair.record)
	}
	if independent.update != nil {
		addScheduledAttributionUnpublishedKeys(unpublished, *independent.update)
	}
}

func (f *runEventContentFlight) acquire(ctx context.Context, org tracker.OrganizationID, key string) error {
	if f == nil || key == "" {
		return nil
	}
	k := runEventContentFlightKey{org: org, key: key}
	for {
		f.mu.Lock()
		if f.entries == nil {
			f.entries = make(map[runEventContentFlightKey]*runEventContentFlightEntry)
		}
		entry := f.entries[k]
		if entry != nil && entry.deleting {
			wait := entry.done
			entry.waiters++
			f.mu.Unlock()
			select {
			case <-wait:
				f.mu.Lock()
				entry.waiters--
				f.mu.Unlock()
				continue
			case <-ctx.Done():
				f.mu.Lock()
				entry.waiters--
				f.mu.Unlock()
				return ctx.Err()
			}
		}
		if entry == nil {
			entry = &runEventContentFlightEntry{}
			f.entries[k] = entry
		}
		entry.active++
		f.mu.Unlock()
		return nil
	}
}

func (f *runEventContentFlight) release(org tracker.OrganizationID, key string) {
	if f == nil || key == "" {
		return
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := f.entries[k]
	if entry == nil {
		return
	}
	entry.active--
	if entry.active <= 0 && !entry.deleting {
		delete(f.entries, k)
	}
}

func (f *runEventContentFlight) hasUncertainLocked(org tracker.OrganizationID, key string) bool {
	orgMap := f.uncertain[org]
	if orgMap == nil {
		return false
	}
	_, ok := orgMap[key]
	return ok
}

func (f *runEventContentFlight) deleteUncertainLocked(org tracker.OrganizationID, key string) {
	orgMap := f.uncertain[org]
	if orgMap == nil {
		return
	}
	delete(orgMap, key)
	if len(orgMap) == 0 {
		delete(f.uncertain, org)
	}
}

func (f *runEventContentFlight) releaseCommitted(org tracker.OrganizationID, key string) {
	if f == nil || key == "" {
		return
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteUncertainLocked(org, key)
	entry := f.entries[k]
	if entry == nil {
		return
	}
	entry.active--
	if entry.active <= 0 && !entry.deleting {
		delete(f.entries, k)
	}
}

func (f *runEventContentFlight) beginDelete(org tracker.OrganizationID, key string) bool {
	if f == nil || key == "" {
		return true
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := f.entries[k]
	if entry == nil {
		return false
	}
	entry.active--
	if entry.active > 0 || entry.deleting {
		entry.needsReconcile = true
		return false
	}
	entry.deleting = true
	entry.done = make(chan struct{})
	return true
}

func (f *runEventContentFlight) beginDeleteUnattempted(org tracker.OrganizationID, key string) bool {
	if f == nil || key == "" {
		return true
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := f.entries[k]
	if entry == nil {
		return false
	}
	entry.active--
	if entry.active > 0 || entry.deleting {
		return false
	}
	if entry.needsReconcile || f.hasUncertainLocked(org, key) {
		delete(f.entries, k)
		return false
	}
	entry.deleting = true
	entry.done = make(chan struct{})
	return true
}

func (f *runEventContentFlight) endDelete(org tracker.OrganizationID, key string, uncertain *attachment.ArchiveReference) {
	if f == nil || key == "" {
		return
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	if uncertain != nil {
		if f.uncertain == nil {
			f.uncertain = make(map[tracker.OrganizationID]map[string]attachment.ArchiveReference)
		}
		if f.uncertain[org] == nil {
			f.uncertain[org] = make(map[string]attachment.ArchiveReference)
		}
		f.uncertain[org][key] = *uncertain
	} else {
		f.deleteUncertainLocked(org, key)
	}
	entry := f.entries[k]
	delete(f.entries, k)
	f.mu.Unlock()
	if entry != nil && entry.done != nil {
		close(entry.done)
	}
}

func (f *runEventContentFlight) endDeletePreservingUncertain(org tracker.OrganizationID, key string) {
	if f == nil || key == "" {
		return
	}
	k := runEventContentFlightKey{org: org, key: key}
	f.mu.Lock()
	entry := f.entries[k]
	delete(f.entries, k)
	f.mu.Unlock()
	if entry != nil && entry.done != nil {
		close(entry.done)
	}
}

func (f *runEventContentFlight) recordUncertain(org tracker.OrganizationID, ref attachment.ArchiveReference) {
	if f == nil || ref.Key == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain == nil {
		f.uncertain = make(map[tracker.OrganizationID]map[string]attachment.ArchiveReference)
	}
	if f.uncertain[org] == nil {
		f.uncertain[org] = make(map[string]attachment.ArchiveReference)
	}
	f.uncertain[org][ref.Key] = ref
}

func (f *runEventContentFlight) claimUncertain(org tracker.OrganizationID, limit int) []attachment.ArchiveReference {
	claimed, _ := f.claimUncertainBounded(org, limit)
	return claimed
}

func (f *runEventContentFlight) claimUncertainBounded(org tracker.OrganizationID, limit int) ([]attachment.ArchiveReference, int) {
	if f == nil || limit <= 0 {
		return nil, 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	orgMap := f.uncertain[org]
	if len(orgMap) == 0 {
		return nil, 0
	}
	if f.entries == nil {
		f.entries = make(map[runEventContentFlightKey]*runEventContentFlightEntry)
	}
	claimed := make([]attachment.ArchiveReference, 0, min(len(orgMap), limit))
	inspected := 0
	for key, ref := range orgMap {
		if inspected >= limit {
			break
		}
		inspected++
		k := runEventContentFlightKey{org: org, key: key}
		if entry := f.entries[k]; entry != nil && (entry.active > 0 || entry.deleting) {
			continue
		}
		f.entries[k] = &runEventContentFlightEntry{deleting: true, done: make(chan struct{})}
		claimed = append(claimed, ref)
		if len(claimed) >= limit {
			break
		}
	}
	return claimed, inspected
}

func (f *runEventContentFlight) claimDurable(org tracker.OrganizationID, refs []attachment.ArchiveReference, limit int) []attachment.ArchiveReference {
	if f == nil || limit <= 0 || len(refs) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entries == nil {
		f.entries = make(map[runEventContentFlightKey]*runEventContentFlightEntry)
	}
	claimed := make([]attachment.ArchiveReference, 0, min(len(refs), limit))
	for _, ref := range refs {
		if ref.Key == "" {
			continue
		}
		k := runEventContentFlightKey{org: org, key: ref.Key}
		if entry := f.entries[k]; entry != nil && (entry.active > 0 || entry.deleting) {
			continue
		}
		f.entries[k] = &runEventContentFlightEntry{deleting: true, done: make(chan struct{})}
		claimed = append(claimed, ref)
		if len(claimed) >= limit {
			break
		}
	}
	return claimed
}

func (f *runEventContentFlight) durableCursor(org tracker.OrganizationID) string {
	if f == nil {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.durableCursors[org]
}

func (f *runEventContentFlight) setDurableCursor(org tracker.OrganizationID, after string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if after == "" {
		delete(f.durableCursors, org)
		if len(f.durableCursors) == 0 {
			f.durableCursors = nil
		}
		return
	}
	if f.durableCursors == nil {
		f.durableCursors = make(map[tracker.OrganizationID]string)
	}
	f.durableCursors[org] = after
}

type stagedRunDetailObject struct {
	ref        attachment.ArchiveReference
	compressed []byte
}

type stagedExternalUpload struct {
	organization string
	ref          attachment.ArchiveReference
	data         []byte
	compressed   []byte
	scoped       bool
	publishRef   bool
	verify       bool
}

type detailObjectBatchWriter interface {
	PutDetailObjects(ctx context.Context, refs []attachment.ArchiveReference, compressed [][]byte, now time.Time) error
}

type uncertainContentReader interface {
	ListUncertainContentObjects(ctx context.Context, after string, limit int) ([]attachment.ArchiveReference, error)
}

type uncertainContentConsumer interface {
	ConsumeUncertainContentObjects(ctx context.Context, keys []string) error
}

type uncertainPreexistingContentConsumer interface {
	ConsumePreexistingUncertainContentObjects(ctx context.Context, keys []string) error
}

type uncertainContentDeleter interface {
	DeleteUncertainContentObjects(ctx context.Context, keys []string) error
}

type uncertainContentLocker interface {
	LockUncertainContentObjects(ctx context.Context, keys []string) ([]string, error)
	MarkUncertainContentObjectsReclaiming(ctx context.Context, keys []string) error
}

type uncertainContentWriter interface {
	RecordUncertainContentObjects(ctx context.Context, refs []attachment.ArchiveReference, ownerToken string, now time.Time) error
	DeleteReclaimingUncertainContentObjects(ctx context.Context, keys []string, ownerToken string) error
	DeleteOwnedUncertainContentObjects(ctx context.Context, keys []string, ownerToken string) error
	uncertainContentDeleter
}

type runEventArchiveProtector struct {
	attachment.DetailStore
	publisher           attachment.ArchiveContentReferencePublisher
	deleter             attachment.ArchiveContentDeleter
	inFlight            *runEventContentFlight
	repo                tenantstore.Repository
	org                 tracker.OrganizationID
	now                 func() time.Time
	logger              *slog.Logger
	stageID             string
	ownerToken          string
	checked             map[string]struct{}
	held                map[string]struct{}
	ambiguous           map[string]struct{}
	durable             map[string]struct{}
	preexisting         map[string]struct{}
	unattempted         map[string]struct{}
	stagedDetails       map[string]stagedRunDetailObject
	stagedExternal      []stagedExternalUpload
	stagedExternalIndex map[string]int
	staged              []artifactstore.ArchiveOwner
	uploaded            []attachment.ArchiveReference
	stageLocal          bool
	stageExternal       bool
	active              bool
	committed           bool
	commitUncertain     bool
}

func resolveDetailSharesRepository(store attachment.DetailStore, repo tenantstore.Repository) bool {
	if store == nil || repo == nil {
		return false
	}
	owner, ok := store.(interface{ SharesRepository(any) bool })
	return ok && owner.SharesRepository(repo)
}

func resolveDetailReferencePublisher(store attachment.DetailStore) attachment.ArchiveContentReferencePublisher {
	if owner, ok := store.(attachment.ArchiveContentReferencePublisher); ok {
		return owner
	}
	if limited, ok := store.(interface {
		ReferencePublisher() attachment.ArchiveContentReferencePublisher
	}); ok {
		return limited.ReferencePublisher()
	}
	return nil
}

func resolveDetailContentDeleter(store attachment.DetailStore) attachment.ArchiveContentDeleter {
	if owner, ok := store.(attachment.ArchiveContentDeleter); ok {
		return owner
	}
	if limited, ok := store.(interface {
		ContentDeleter() attachment.ArchiveContentDeleter
	}); ok {
		return limited.ContentDeleter()
	}
	return nil
}

func newRunEventArchiveProtector(base attachment.DetailStore, raw attachment.DetailStore, repo tenantstore.Repository, org tracker.OrganizationID, now func() time.Time, logger *slog.Logger) *runEventArchiveProtector {
	if now == nil {
		now = time.Now
	}
	publisher := resolveDetailReferencePublisher(raw)
	deleter := resolveDetailContentDeleter(raw)
	stageLocal := resolveDetailSharesRepository(raw, repo)
	return &runEventArchiveProtector{
		DetailStore:         base,
		publisher:           publisher,
		deleter:             deleter,
		repo:                repo,
		org:                 org,
		now:                 now,
		logger:              logger,
		checked:             map[string]struct{}{},
		held:                map[string]struct{}{},
		ambiguous:           map[string]struct{}{},
		durable:             map[string]struct{}{},
		unattempted:         map[string]struct{}{},
		stagedDetails:       map[string]stagedRunDetailObject{},
		stagedExternalIndex: map[string]int{},
		stageLocal:          stageLocal,
		active:              true,
	}
}

type runEventArchivePublisher struct {
	protector *runEventArchiveProtector
}

func (p runEventArchivePublisher) PublishContentReference(ctx context.Context, organization string, ref attachment.ArchiveReference, content []byte) error {
	if p.protector.stageLocal {
		return p.protector.stageDetail(organization, ref, content)
	}
	if p.protector.stageExternal {
		if ref.Validate(organization) != nil {
			return attachment.ErrInvalid
		}
		prepared, compressed, err := attachment.PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(content))
		if err != nil {
			return err
		}
		if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
			return attachment.ErrInvalid
		}
		return p.protector.stageExternalUpload(organization, ref, content, compressed, false, true)
	}
	if err := p.protector.trackUpload(ctx, ref); err != nil {
		return err
	}
	err := p.protector.publisher.PublishContentReference(ctx, organization, ref, content)
	if err != nil {
		if errors.Is(err, artifact.ErrWriteRejected) {
			p.protector.unattempted[ref.Key] = struct{}{}
		} else {
			p.protector.markAmbiguous(ref.Key)
		}
	}
	return err
}

func (p *runEventArchiveProtector) ReferencePublisher() attachment.ArchiveContentReferencePublisher {
	if p.publisher == nil {
		return nil
	}
	return runEventArchivePublisher{protector: p}
}

func (p *runEventArchiveProtector) ContentDeleter() attachment.ArchiveContentDeleter {
	return p.deleter
}

func (p *runEventArchiveProtector) markAmbiguous(key string) {
	if key == "" {
		return
	}
	if p.ambiguous == nil {
		p.ambiguous = map[string]struct{}{}
	}
	p.ambiguous[key] = struct{}{}
}

func (p *runEventArchiveProtector) stageDetail(organization string, ref attachment.ArchiveReference, data []byte) error {
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	prepared, compressed, err := attachment.PrepareArchive(organization, ref.SchemaVersion, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if prepared.SHA256 != ref.SHA256 || prepared.CompressedSize != ref.CompressedSize || prepared.UncompressedSize != ref.UncompressedSize || prepared.Codec != ref.Codec || prepared.Kind != ref.Kind || prepared.Retention != ref.Retention {
		return attachment.ErrInvalid
	}
	if prev, exists := p.stagedDetails[ref.Key]; exists {
		if prev.ref.SHA256 != ref.SHA256 || !bytes.Equal(prev.compressed, compressed) {
			return artifact.ErrIntegrity
		}
		return nil
	}
	p.stagedDetails[ref.Key] = stagedRunDetailObject{ref: ref, compressed: compressed}
	return nil
}

func (p *runEventArchiveProtector) stageExternalUpload(organization string, ref attachment.ArchiveReference, data, compressed []byte, scoped, publishRef bool) error {
	if ref.Validate(organization) != nil {
		return attachment.ErrInvalid
	}
	if p.stagedExternalIndex == nil {
		p.stagedExternalIndex = map[string]int{}
	}
	if idx, exists := p.stagedExternalIndex[ref.Key]; exists {
		prev := p.stagedExternal[idx]
		if prev.ref.SHA256 != ref.SHA256 || !bytes.Equal(prev.compressed, compressed) {
			return artifact.ErrIntegrity
		}
		return nil
	}
	p.stagedExternalIndex[ref.Key] = len(p.stagedExternal)
	p.stagedExternal = append(p.stagedExternal, stagedExternalUpload{
		organization: organization,
		ref:          ref,
		data:         bytes.Clone(data),
		compressed:   compressed,
		scoped:       scoped,
		publishRef:   publishRef,
	})
	return nil
}

func (p *runEventArchiveProtector) FlushExternalUploads(ctx context.Context) error {
	pending := p.stagedExternal
	p.stagedExternal = nil
	p.stagedExternalIndex = nil
	if len(pending) == 0 {
		return nil
	}
	newRefs := make([]attachment.ArchiveReference, 0, len(pending))
	for _, item := range pending {
		if item.ref.Key == "" {
			continue
		}
		if _, already := p.held[item.ref.Key]; !already {
			if err := p.inFlight.acquire(ctx, p.org, item.ref.Key); err != nil {
				return err
			}
			p.held[item.ref.Key] = struct{}{}
			p.uploaded = append(p.uploaded, item.ref)
			p.unattempted[item.ref.Key] = struct{}{}
			newRefs = append(newRefs, item.ref)
		}
	}
	if p.repo != nil && len(newRefs) > 0 {
		if p.ownerToken == "" {
			p.ownerToken = hubapi.NewID("unc")
		}
		persisted, err := recordUncertainRunEventContent(ctx, p.repo, corestore.Serving, p.org, newRefs, p.ownerToken, p.now().UTC())
		if err != nil {
			return err
		}
		if persisted {
			for _, ref := range newRefs {
				p.durable[ref.Key] = struct{}{}
			}
		}
	}
	for _, item := range pending {
		delete(p.unattempted, item.ref.Key)
		if item.publishRef {
			writeErr := p.publisher.PublishContentReference(ctx, item.organization, item.ref, item.data)
			if writeErr != nil {
				if errors.Is(writeErr, artifact.ErrWriteRejected) {
					p.unattempted[item.ref.Key] = struct{}{}
					if item.scoped {
						return hubcontent.ImmutableContentStorageError(fmt.Errorf("reconcile run content upload: %w", writeErr))
					}
					return writeErr
				}
				if item.scoped {
					published, readErr := p.DetailStore.ReadDetail(ctx, item.organization, item.ref)
					if readErr != nil {
						p.markAmbiguous(item.ref.Key)
						return hubcontent.ImmutableContentStorageError(fmt.Errorf("reconcile run content upload: %w", errors.Join(writeErr, readErr)))
					}
					if !bytes.Equal(published, item.data) {
						p.markAmbiguous(item.ref.Key)
						return artifact.ErrIntegrity
					}
					continue
				}
				p.markAmbiguous(item.ref.Key)
				return writeErr
			}
			if item.verify {
				if err := validateNativeDetailReference(ctx, p.DetailStore, tracker.OrganizationID(item.organization), item.ref, item.data); err != nil {
					return err
				}
			}
			continue
		}
		if _, storeErr := p.DetailStore.StoreDetail(ctx, item.organization, item.data); storeErr != nil {
			if errors.Is(storeErr, artifact.ErrWriteRejected) {
				p.unattempted[item.ref.Key] = struct{}{}
				return storeErr
			}
			p.markAmbiguous(item.ref.Key)
			return storeErr
		}
		if item.verify {
			if err := validateNativeDetailReference(ctx, p.DetailStore, tracker.OrganizationID(item.organization), item.ref, item.data); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *runEventArchiveProtector) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if p.stageLocal {
		if staged, ok := p.stagedDetails[ref.Key]; ok {
			if ref.Validate(organization) != nil {
				return nil, attachment.ErrInvalid
			}
			return attachment.DecodeArchive(organization, ref, staged.compressed)
		}
	}
	if p.stageExternal {
		if idx, ok := p.stagedExternalIndex[ref.Key]; ok {
			if ref.Validate(organization) != nil {
				return nil, attachment.ErrInvalid
			}
			p.stagedExternal[idx].verify = true
			return attachment.DecodeArchive(organization, ref, p.stagedExternal[idx].compressed)
		}
	}
	return p.DetailStore.ReadDetail(ctx, organization, ref)
}

func (p *runEventArchiveProtector) FlushStagedDetails(ctx context.Context, w tenantstore.Writer, unpublished map[string]struct{}) error {
	if len(p.stagedDetails) == 0 {
		return nil
	}
	writer, ok := w.(detailObjectBatchWriter)
	if !ok {
		return hubapi.NativeRunEventStorageUnavailable()
	}
	refs := make([]attachment.ArchiveReference, 0, len(p.stagedDetails))
	blobs := make([][]byte, 0, len(p.stagedDetails))
	for key, item := range p.stagedDetails {
		if _, skip := unpublished[key]; skip {
			continue
		}
		refs = append(refs, item.ref)
		blobs = append(blobs, item.compressed)
	}
	if len(refs) == 0 {
		return nil
	}
	return writer.PutDetailObjects(ctx, refs, blobs, p.now().UTC())
}

func (p *runEventArchiveProtector) trackUpload(ctx context.Context, ref attachment.ArchiveReference) error {
	if ref.Key == "" {
		return nil
	}
	if _, already := p.held[ref.Key]; !already {
		if err := p.inFlight.acquire(ctx, p.org, ref.Key); err != nil {
			return err
		}
		p.held[ref.Key] = struct{}{}
		p.uploaded = append(p.uploaded, ref)
		if p.repo != nil {
			if p.ownerToken == "" {
				p.ownerToken = hubapi.NewID("unc")
			}
			persisted, err := recordUncertainRunEventContent(ctx, p.repo, corestore.Serving, p.org, []attachment.ArchiveReference{ref}, p.ownerToken, p.now().UTC())
			if err != nil {
				p.unattempted[ref.Key] = struct{}{}
				return err
			}
			if persisted {
				p.durable[ref.Key] = struct{}{}
			}
		}
	}
	return nil
}

func (p *runEventArchiveProtector) publishScoped(ctx context.Context, organization, nonce string, data []byte) (attachment.ArchiveReference, error) {
	expected, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	uniqueNonce := hubapi.NewID("blob")
	if nonce != "" {
		uniqueNonce = nonce + ":" + uniqueNonce
	}
	scoped, err := attachment.ScopedArchiveReference(organization, expected, uniqueNonce)
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	if p.stageLocal {
		p.stagedDetails[scoped.Key] = stagedRunDetailObject{ref: scoped, compressed: compressed}
		return scoped, nil
	}
	if p.stageExternal {
		if err := p.stageExternalUpload(organization, scoped, data, compressed, true, true); err != nil {
			return attachment.ArchiveReference{}, err
		}
		return scoped, nil
	}
	if err := p.trackUpload(ctx, scoped); err != nil {
		return attachment.ArchiveReference{}, err
	}
	writeErr := p.publisher.PublishContentReference(ctx, organization, scoped, data)
	if writeErr == nil {
		return scoped, nil
	}
	if errors.Is(writeErr, artifact.ErrWriteRejected) {
		p.unattempted[scoped.Key] = struct{}{}
		return attachment.ArchiveReference{}, hubcontent.ImmutableContentStorageError(fmt.Errorf("reconcile run content upload: %w", writeErr))
	}
	published, readErr := p.ReadDetail(ctx, organization, scoped)
	if readErr != nil {
		p.markAmbiguous(scoped.Key)
		return attachment.ArchiveReference{}, hubcontent.ImmutableContentStorageError(fmt.Errorf("reconcile run content upload: %w", errors.Join(writeErr, readErr)))
	}
	if !bytes.Equal(published, data) {
		p.markAmbiguous(scoped.Key)
		return attachment.ArchiveReference{}, artifact.ErrIntegrity
	}
	return scoped, nil
}

func (p *runEventArchiveProtector) StoreAttemptDetail(ctx context.Context, organization, nonce string, data []byte) (attachment.ArchiveReference, error) {
	if p.publisher != nil {
		return p.publishScoped(ctx, organization, nonce, data)
	}
	return p.StoreDetail(ctx, organization, data)
}

func (p *runEventArchiveProtector) StoreDetail(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	if p.active {
		if err := p.protect(ctx, organization, data); err != nil {
			return attachment.ArchiveReference{}, err
		}
	}
	expected, compressed, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if p.stageLocal {
		if err != nil {
			return attachment.ArchiveReference{}, err
		}
		if prev, exists := p.stagedDetails[expected.Key]; exists {
			if prev.ref.SHA256 != expected.SHA256 || !bytes.Equal(prev.compressed, compressed) {
				return attachment.ArchiveReference{}, artifact.ErrIntegrity
			}
			return expected, nil
		}
		p.stagedDetails[expected.Key] = stagedRunDetailObject{ref: expected, compressed: compressed}
		return expected, nil
	}
	if p.stageExternal {
		if err != nil {
			return attachment.ArchiveReference{}, err
		}
		if p.publisher != nil {
			scoped, scopeErr := attachment.ScopedArchiveReference(organization, expected, hubapi.NewID("blob"))
			if scopeErr != nil {
				return attachment.ArchiveReference{}, scopeErr
			}
			if err := p.stageExternalUpload(organization, scoped, data, compressed, true, true); err != nil {
				return attachment.ArchiveReference{}, err
			}
			return scoped, nil
		}
		if err := p.stageExternalUpload(organization, expected, data, compressed, false, false); err != nil {
			return attachment.ArchiveReference{}, err
		}
		return expected, nil
	}
	if p.publisher != nil && err == nil {
		return p.publishScoped(ctx, organization, "", data)
	}
	if err == nil {
		if trackErr := p.trackUpload(ctx, expected); trackErr != nil {
			return attachment.ArchiveReference{}, trackErr
		}
	}
	ref, storeErr := p.DetailStore.StoreDetail(ctx, organization, data)
	if storeErr != nil && expected.Key != "" {
		if errors.Is(storeErr, artifact.ErrWriteRejected) {
			p.unattempted[expected.Key] = struct{}{}
		} else {
			p.markAmbiguous(expected.Key)
		}
	}
	return ref, storeErr
}

func (p *runEventArchiveProtector) protect(ctx context.Context, organization string, data []byte) error {
	if p.repo == nil || organization == "" || len(data) == 0 {
		return nil
	}
	expected, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return nil
	}
	if _, seen := p.checked[expected.Key]; seen {
		return nil
	}
	p.checked[expected.Key] = struct{}{}
	contentID := contentArchiveID(organization, expected)
	var hasConversationContent bool
	if err := p.repo.ReadTenant(ctx, p.org, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.ConversationContent(ctx, contentID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		hasConversationContent = true
		return nil
	}); err != nil {
		return err
	}
	if !hasConversationContent {
		return nil
	}
	if p.stageID == "" {
		p.stageID = hubapi.NewID("pub")
	}
	at := p.now().UTC().Truncate(time.Microsecond)
	var stage artifactstore.ArchiveOwner
	if err := p.repo.WriteTenant(ctx, p.org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockArchiveAccounting(ctx); err != nil {
			return err
		}
		obj, err := w.ConversationContent(ctx, contentID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		archive, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{
			OrganizationID: p.org,
			ID:             obj.ArchiveID,
			Reference:      obj.Reference,
			CreatedAt:      at,
		})
		if err != nil {
			return err
		}
		candidate := artifactstore.ArchiveOwner{
			OrganizationID: p.org,
			ArchiveID:      archive.ID,
			Kind:           "conversation-publication",
			ID:             p.stageID + "/" + archive.ID,
			CreatedAt:      at,
		}
		if err := w.AddArchiveOwner(ctx, candidate); err != nil {
			return err
		}
		stage = candidate
		return nil
	}); err != nil {
		return err
	}
	if stage.ArchiveID != "" {
		p.staged = append(p.staged, stage)
	}
	return nil
}

func (p *runEventArchiveProtector) sortedStaged() []artifactstore.ArchiveOwner {
	stages := slices.Clone(p.staged)
	slices.SortFunc(stages, func(a, b artifactstore.ArchiveOwner) int {
		if a.ArchiveID != b.ArchiveID {
			return strings.Compare(a.ArchiveID, b.ArchiveID)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return stages
}

func (p *runEventArchiveProtector) RequireStaged(ctx context.Context, w tenantstore.Writer) error {
	for _, stage := range p.sortedStaged() {
		if err := w.RequireConversationStagingOwner(ctx, stage); err != nil {
			return err
		}
	}
	p.preexisting = nil
	if len(p.durable) == 0 {
		return nil
	}
	keys := make([]string, 0, len(p.durable))
	for key := range p.durable {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for start := 0; start < len(keys); start += attachment.ReferenceBatchSize {
		batch := keys[start:min(start+attachment.ReferenceBatchSize, len(keys))]
		referenced, err := w.ReferencedAttachmentObjects(ctx, batch)
		if err != nil {
			return err
		}
		if len(referenced) != len(batch) {
			return errors.New("incomplete archive reference lookup")
		}
		for i, isReferenced := range referenced {
			if !isReferenced {
				continue
			}
			if p.preexisting == nil {
				p.preexisting = map[string]struct{}{}
			}
			p.preexisting[batch[i]] = struct{}{}
		}
	}
	return nil
}

func (p *runEventArchiveProtector) ReleaseCommitted(ctx context.Context, w tenantstore.Writer, unpublished ...map[string]struct{}) error {
	for _, stage := range p.sortedStaged() {
		if err := w.ReleaseConversationPublicationOwner(ctx, stage); err != nil {
			return err
		}
	}
	if len(p.durable) == 0 {
		return nil
	}
	var skipped map[string]struct{}
	if len(unpublished) > 0 {
		skipped = unpublished[0]
	}
	var requiredKeys []string
	var preexistingKeys []string
	for key := range p.durable {
		if _, isSkipped := skipped[key]; isSkipped {
			continue
		}
		if _, existed := p.preexisting[key]; existed {
			preexistingKeys = append(preexistingKeys, key)
			continue
		}
		requiredKeys = append(requiredKeys, key)
	}
	slices.Sort(requiredKeys)
	slices.Sort(preexistingKeys)
	if len(requiredKeys) > 0 {
		if consumer, ok := w.(uncertainContentConsumer); ok {
			if err := consumer.ConsumeUncertainContentObjects(ctx, requiredKeys); err != nil {
				return err
			}
		} else if writer, ok := w.(uncertainContentDeleter); ok {
			if err := writer.DeleteUncertainContentObjects(ctx, requiredKeys); err != nil {
				return err
			}
		}
	}
	if len(preexistingKeys) > 0 {
		if consumer, ok := w.(uncertainPreexistingContentConsumer); ok {
			return consumer.ConsumePreexistingUncertainContentObjects(ctx, preexistingKeys)
		}
		if writer, ok := w.(uncertainContentDeleter); ok {
			return writer.DeleteUncertainContentObjects(ctx, preexistingKeys)
		}
	}
	return nil
}

func (p *runEventArchiveProtector) MarkCommitUncertain() {
	if p == nil {
		return
	}
	p.commitUncertain = true
}

func (p *runEventArchiveProtector) MarkCommitted(unpublished ...map[string]struct{}) {
	p.committed = true
	p.staged = nil
	p.stagedDetails = nil
	p.stagedExternal = nil
	p.stagedExternalIndex = nil
	p.unattempted = nil
	var skipped map[string]struct{}
	if len(unpublished) > 0 {
		skipped = unpublished[0]
	}
	if len(skipped) == 0 {
		for _, ref := range p.uploaded {
			delete(p.held, ref.Key)
			delete(p.ambiguous, ref.Key)
			delete(p.durable, ref.Key)
			p.inFlight.releaseCommitted(p.org, ref.Key)
		}
		p.uploaded = nil
		return
	}
	remaining := p.uploaded[:0]
	for _, ref := range p.uploaded {
		if _, isSkipped := skipped[ref.Key]; isSkipped {
			remaining = append(remaining, ref)
			continue
		}
		delete(p.held, ref.Key)
		delete(p.ambiguous, ref.Key)
		delete(p.durable, ref.Key)
		p.inFlight.releaseCommitted(p.org, ref.Key)
	}
	p.uploaded = remaining
}

func (p *runEventArchiveProtector) releaseAllHeld(candidates []attachment.ArchiveReference) {
	for _, ref := range candidates {
		if _, ok := p.held[ref.Key]; ok {
			delete(p.held, ref.Key)
			p.inFlight.release(p.org, ref.Key)
		}
	}
}

func (p *runEventArchiveProtector) Release(ctx context.Context) {
	if p == nil {
		return
	}
	p.stagedDetails = nil
	p.stagedExternal = nil
	p.stagedExternalIndex = nil
	var stages []artifactstore.ArchiveOwner
	if !p.committed {
		stages = p.staged
		p.staged = nil
	}
	unreferenced := p.uploaded
	p.uploaded = nil
	if p.repo == nil {
		p.releaseAllHeld(unreferenced)
		return
	}
	if len(stages) == 0 && len(unreferenced) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	if len(stages) > 0 {
		if err := p.repo.WriteTenant(cleanupCtx, p.org, corestore.Serving, func(w tenantstore.Writer) error {
			for _, stage := range stages {
				if err := w.ReleaseConversationPublicationOwner(cleanupCtx, stage); err != nil {
					return err
				}
			}
			return nil
		}); err != nil && p.logger != nil {
			p.logger.WarnContext(cleanupCtx, "release run event publication stage", "organization_id", p.org, "count", len(stages), "error", err)
		}
	}
	p.releaseUnreferenced(cleanupCtx, unreferenced)
}

func (p *runEventArchiveProtector) releaseUnreferenced(ctx context.Context, candidates []attachment.ArchiveReference) {
	if len(candidates) == 0 {
		return
	}
	var clearUnattempted []string
	var activeCandidates []attachment.ArchiveReference
	for _, ref := range candidates {
		if _, isUnattempted := p.unattempted[ref.Key]; isUnattempted {
			delete(p.unattempted, ref.Key)
			delete(p.ambiguous, ref.Key)
			_, isDurable := p.durable[ref.Key]
			delete(p.durable, ref.Key)
			if _, ok := p.held[ref.Key]; ok {
				delete(p.held, ref.Key)
				if isDurable && p.ownerToken != "" {
					if p.inFlight.beginDeleteUnattempted(p.org, ref.Key) {
						clearUnattempted = append(clearUnattempted, ref.Key)
					}
				} else {
					p.inFlight.release(p.org, ref.Key)
				}
			}
			continue
		}
		activeCandidates = append(activeCandidates, ref)
	}
	if len(clearUnattempted) > 0 {
		if err := deleteOwnedUncertainRunEventContent(ctx, p.repo, corestore.Serving, p.org, clearUnattempted, p.ownerToken); err != nil && p.logger != nil {
			p.logger.WarnContext(ctx, "delete unattempted run event content", "organization_id", p.org, "count", len(clearUnattempted), "error", err)
		}
		for _, key := range clearUnattempted {
			p.inFlight.endDelete(p.org, key, nil)
		}
	}
	if len(activeCandidates) == 0 {
		return
	}
	if p.deleter == nil {
		p.releaseAllHeld(activeCandidates)
		return
	}
	durableOwned := make([]attachment.ArchiveReference, 0, len(activeCandidates))
	ephemeralOwned := make([]attachment.ArchiveReference, 0, len(activeCandidates))
	type ambiguousCandidate struct {
		ref     attachment.ArchiveReference
		durable bool
	}
	var ambiguousOwned []ambiguousCandidate
	var ambiguousShared []ambiguousCandidate
	var missingDurableAmbiguous []attachment.ArchiveReference
	for _, ref := range activeCandidates {
		delete(p.held, ref.Key)
		if _, isAmbiguous := p.ambiguous[ref.Key]; isAmbiguous {
			delete(p.ambiguous, ref.Key)
			_, isDurable := p.durable[ref.Key]
			delete(p.durable, ref.Key)
			if !isDurable {
				missingDurableAmbiguous = append(missingDurableAmbiguous, ref)
			}
			if p.inFlight.beginDelete(p.org, ref.Key) {
				ambiguousOwned = append(ambiguousOwned, ambiguousCandidate{ref: ref, durable: isDurable})
			} else {
				ambiguousShared = append(ambiguousShared, ambiguousCandidate{ref: ref, durable: isDurable})
			}
			continue
		}
		_, isDurable := p.durable[ref.Key]
		delete(p.durable, ref.Key)
		if p.inFlight.beginDelete(p.org, ref.Key) {
			if isDurable {
				durableOwned = append(durableOwned, ref)
			} else {
				ephemeralOwned = append(ephemeralOwned, ref)
			}
		}
	}
	missingPersisted := false
	if len(missingDurableAmbiguous) > 0 {
		var err error
		missingPersisted, err = recordUncertainRunEventContent(ctx, p.repo, corestore.Serving, p.org, missingDurableAmbiguous, "", p.now().UTC())
		if err != nil && p.logger != nil {
			p.logger.WarnContext(ctx, "record ambiguous run event content", "organization_id", p.org, "count", len(missingDurableAmbiguous), "error", err)
		}
	}
	for _, item := range ambiguousOwned {
		if item.durable || missingPersisted {
			p.inFlight.endDelete(p.org, item.ref.Key, nil)
		} else {
			refCopy := item.ref
			p.inFlight.endDelete(p.org, item.ref.Key, &refCopy)
		}
	}
	for _, item := range ambiguousShared {
		if !item.durable && !missingPersisted {
			p.inFlight.recordUncertain(p.org, item.ref)
		}
	}
	if len(durableOwned) > 0 {
		if err := reconcileOwnedRunEventContent(ctx, p.repo, corestore.Serving, p.deleter, p.inFlight, p.org, durableOwned, p.now().UTC(), true, p.ownerToken, p.commitUncertain); err != nil && p.logger != nil {
			p.logger.WarnContext(ctx, "reconcile rejected run event content", "organization_id", p.org, "count", len(durableOwned), "error", err)
		}
	}
	if len(ephemeralOwned) > 0 {
		if err := reconcileOwnedRunEventContent(ctx, p.repo, corestore.Serving, p.deleter, p.inFlight, p.org, ephemeralOwned, p.now().UTC(), false, "", p.commitUncertain); err != nil && p.logger != nil {
			p.logger.WarnContext(ctx, "reconcile rejected run event content", "organization_id", p.org, "count", len(ephemeralOwned), "error", err)
		}
	}
}

func recordUncertainRunEventContent(ctx context.Context, repo tenantstore.Repository, workload corestore.Workload, org tracker.OrganizationID, refs []attachment.ArchiveReference, ownerToken string, now time.Time) (bool, error) {
	if repo == nil || len(refs) == 0 {
		return false, nil
	}
	persisted := false
	err := repo.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
		writer, ok := w.(uncertainContentWriter)
		if !ok {
			return nil
		}
		if err := writer.RecordUncertainContentObjects(ctx, refs, ownerToken, now); err != nil {
			return err
		}
		persisted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return persisted, nil
}

func deleteUncertainRunEventContent(ctx context.Context, repo tenantstore.Repository, workload corestore.Workload, org tracker.OrganizationID, keys []string) error {
	if repo == nil || len(keys) == 0 {
		return nil
	}
	return repo.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
		writer, ok := w.(uncertainContentWriter)
		if !ok {
			return nil
		}
		return writer.DeleteUncertainContentObjects(ctx, keys)
	})
}

func deleteReclaimingUncertainRunEventContent(ctx context.Context, repo tenantstore.Repository, workload corestore.Workload, org tracker.OrganizationID, keys []string, ownerToken string) error {
	if repo == nil || len(keys) == 0 {
		return nil
	}
	return repo.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
		writer, ok := w.(uncertainContentWriter)
		if !ok {
			return nil
		}
		return writer.DeleteReclaimingUncertainContentObjects(ctx, keys, ownerToken)
	})
}

func deleteOwnedUncertainRunEventContent(ctx context.Context, repo tenantstore.Repository, workload corestore.Workload, org tracker.OrganizationID, keys []string, ownerToken string) error {
	if repo == nil || len(keys) == 0 || ownerToken == "" {
		return nil
	}
	return repo.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
		writer, ok := w.(uncertainContentWriter)
		if !ok {
			return nil
		}
		return writer.DeleteOwnedUncertainContentObjects(ctx, keys, ownerToken)
	})
}

func (s *Service) reconcileUncertainRunEventContent(ctx context.Context, org tracker.OrganizationID) error {
	if s.config.TenantRepository == nil {
		return nil
	}
	deleter := resolveDetailContentDeleter(s.RunDetailStore())
	if deleter == nil {
		return nil
	}
	inMemoryClaimed := s.runEventInFlight.claimUncertain(org, attachment.ReferenceBatchSize)
	var durableClaimed []attachment.ArchiveReference
	if remaining := attachment.ReferenceBatchSize - len(inMemoryClaimed); remaining > 0 {
		after := s.runEventInFlight.durableCursor(org)
		var durable []attachment.ArchiveReference
		var nextCursor string
		if err := s.config.TenantRepository.ReadTenant(ctx, org, corestore.Background, func(r tenantstore.Reader) error {
			reader, ok := r.(uncertainContentReader)
			if !ok {
				return nil
			}
			var err error
			durable, err = reader.ListUncertainContentObjects(ctx, after, remaining)
			if err != nil {
				return err
			}
			if len(durable) == 0 && after != "" {
				durable, err = reader.ListUncertainContentObjects(ctx, "", remaining)
				if err != nil {
					return err
				}
			}
			if len(durable) == remaining {
				nextCursor = durable[len(durable)-1].Key
			}
			return nil
		}); err != nil {
			if len(inMemoryClaimed) == 0 {
				return fmt.Errorf("list uncertain run event content: %w", err)
			}
			reconcileErr := reconcileOwnedRunEventContent(ctx, s.config.TenantRepository, corestore.Background, deleter, &s.runEventInFlight, org, inMemoryClaimed, s.config.Clock().UTC(), false, "", false)
			return errors.Join(fmt.Errorf("list uncertain run event content: %w", err), reconcileErr)
		}
		s.runEventInFlight.setDurableCursor(org, nextCursor)
		if len(durable) > 0 {
			durableClaimed = s.runEventInFlight.claimDurable(org, durable, remaining)
		}
	}
	var reconcileErr error
	if len(inMemoryClaimed) > 0 {
		reconcileErr = errors.Join(reconcileErr, reconcileOwnedRunEventContent(ctx, s.config.TenantRepository, corestore.Background, deleter, &s.runEventInFlight, org, inMemoryClaimed, s.config.Clock().UTC(), false, "", false))
	}
	if len(durableClaimed) > 0 {
		reconcileErr = errors.Join(reconcileErr, reconcileOwnedRunEventContent(ctx, s.config.TenantRepository, corestore.Background, deleter, &s.runEventInFlight, org, durableClaimed, s.config.Clock().UTC(), true, "", false))
	}
	return reconcileErr
}

func reconcileOwnedRunEventContent(ctx context.Context, repo tenantstore.Repository, workload corestore.Workload, deleter attachment.ArchiveContentDeleter, flight *runEventContentFlight, org tracker.OrganizationID, owned []attachment.ArchiveReference, now time.Time, clearDurable bool, ownerToken string, commitUncertain bool) error {
	if len(owned) == 0 {
		return nil
	}
	var reconcileErr error
	var failedRefs []attachment.ArchiveReference
	var releasedKeys []string
	var referencedKeys []string
	var deletedKeys []string
	allSerialized := clearDurable
	for start := 0; start < len(owned); start += attachment.ReferenceBatchSize {
		batch := owned[start:min(start+attachment.ReferenceBatchSize, len(owned))]
		keys := make([]string, len(batch))
		for i, ref := range batch {
			keys[i] = ref.Key
		}
		var referenced []bool
		var ownedKeys map[string]struct{}
		serialized := false
		if clearDurable {
			if err := repo.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
				if locker, ok := w.(uncertainContentLocker); ok {
					locked, err := locker.LockUncertainContentObjects(ctx, keys)
					if err != nil {
						return err
					}
					serialized = true
					ownedKeys = make(map[string]struct{}, len(locked))
					for _, key := range locked {
						ownedKeys[key] = struct{}{}
					}
					if len(locked) == 0 {
						return nil
					}
					lockedRefs, err := w.ReferencedAttachmentObjects(ctx, locked)
					if err != nil {
						return err
					}
					if len(lockedRefs) != len(locked) {
						return errors.New("incomplete archive reference lookup")
					}
					referenced = make([]bool, len(batch))
					refByKey := make(map[string]bool, len(locked))
					var referencedNow []string
					var unreferencedNow []string
					for i, key := range locked {
						refByKey[key] = lockedRefs[i]
						if lockedRefs[i] {
							referencedNow = append(referencedNow, key)
						} else {
							unreferencedNow = append(unreferencedNow, key)
						}
					}
					if len(referencedNow) > 0 {
						if deleter, ok := w.(uncertainContentDeleter); ok {
							if err := deleter.DeleteUncertainContentObjects(ctx, referencedNow); err != nil {
								return err
							}
						}
					}
					if len(unreferencedNow) > 0 {
						if err := locker.MarkUncertainContentObjectsReclaiming(ctx, unreferencedNow); err != nil {
							return err
						}
					}
					for i, key := range keys {
						referenced[i] = refByKey[key]
					}
					return nil
				}
				allSerialized = false
				if commitUncertain {
					return corestore.ErrCommitUncertain
				}
				var err error
				referenced, err = w.ReferencedAttachmentObjects(ctx, keys)
				return err
			}); err != nil {
				failedRefs = append(failedRefs, owned[start:]...)
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("lookup run event content references: %w", err))
				break
			}
		} else {
			if commitUncertain {
				failedRefs = append(failedRefs, owned[start:]...)
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("lookup run event content references: %w", corestore.ErrCommitUncertain))
				break
			}
			if err := repo.ReadTenant(ctx, org, workload, func(r tenantstore.Reader) error {
				var err error
				referenced, err = r.ReferencedAttachmentObjects(ctx, keys)
				return err
			}); err != nil {
				failedRefs = append(failedRefs, owned[start:]...)
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("lookup run event content references: %w", err))
				break
			}
		}
		if !serialized && len(referenced) != len(batch) {
			failedRefs = append(failedRefs, owned[start:]...)
			reconcileErr = errors.Join(reconcileErr, errors.New("incomplete archive reference lookup"))
			break
		}
		for i, ref := range batch {
			if serialized {
				if _, stillOwned := ownedKeys[ref.Key]; !stillOwned {
					releasedKeys = append(releasedKeys, ref.Key)
					continue
				}
			}
			if referenced[i] {
				if serialized {
					releasedKeys = append(releasedKeys, ref.Key)
				} else {
					referencedKeys = append(referencedKeys, ref.Key)
				}
				continue
			}
			var resolved bool
			var err error
			if reclaimer, ok := deleter.(attachment.ArchiveContentReclaimer); ok {
				resolved, err = reclaimer.DeleteContentIfPresent(ctx, string(org), ref)
			} else {
				err = deleter.DeleteContent(ctx, string(org), ref)
				resolved = err == nil
			}
			if err != nil {
				failedRefs = append(failedRefs, ref)
				reconcileErr = errors.Join(reconcileErr, fmt.Errorf("delete unreferenced run event content %s: %w", ref.Key, err))
				continue
			}
			if !resolved {
				failedRefs = append(failedRefs, ref)
				continue
			}
			deletedKeys = append(deletedKeys, ref.Key)
		}
	}
	persistedFailed := clearDurable
	if len(failedRefs) > 0 && !clearDurable {
		var recordErr error
		persistedFailed, recordErr = recordUncertainRunEventContent(ctx, repo, workload, org, failedRefs, "", now)
		if recordErr != nil {
			reconcileErr = errors.Join(reconcileErr, fmt.Errorf("record uncertain run event content: %w", recordErr))
		}
	}
	if clearDurable {
		if allSerialized {
			if len(deletedKeys) > 0 {
				if delErr := deleteReclaimingUncertainRunEventContent(ctx, repo, workload, org, deletedKeys, ownerToken); delErr != nil {
					reconcileErr = errors.Join(reconcileErr, fmt.Errorf("delete reclaimed uncertain run event content: %w", delErr))
				}
			}
		} else if ownerToken == "" {
			resolvedKeys := make([]string, 0, len(referencedKeys)+len(deletedKeys))
			resolvedKeys = append(resolvedKeys, referencedKeys...)
			resolvedKeys = append(resolvedKeys, deletedKeys...)
			if len(resolvedKeys) > 0 {
				if delErr := deleteUncertainRunEventContent(ctx, repo, workload, org, resolvedKeys); delErr != nil {
					reconcileErr = errors.Join(reconcileErr, fmt.Errorf("delete reconciled uncertain run event content: %w", delErr))
				}
			}
		} else {
			if len(referencedKeys) > 0 {
				if delErr := deleteUncertainRunEventContent(ctx, repo, workload, org, referencedKeys); delErr != nil {
					reconcileErr = errors.Join(reconcileErr, fmt.Errorf("delete referenced uncertain run event content: %w", delErr))
				}
			}
			if len(deletedKeys) > 0 {
				if delErr := deleteOwnedUncertainRunEventContent(ctx, repo, workload, org, deletedKeys, ownerToken); delErr != nil {
					reconcileErr = errors.Join(reconcileErr, fmt.Errorf("delete owned uncertain run event content: %w", delErr))
				}
			}
		}
	}
	for _, ref := range failedRefs {
		if persistedFailed {
			flight.endDelete(org, ref.Key, nil)
		} else {
			refCopy := ref
			flight.endDelete(org, ref.Key, &refCopy)
		}
	}
	for _, key := range releasedKeys {
		flight.endDelete(org, key, nil)
	}
	for _, key := range referencedKeys {
		flight.endDelete(org, key, nil)
	}
	for _, key := range deletedKeys {
		if ownerToken == "" {
			flight.endDelete(org, key, nil)
		} else {
			flight.endDeletePreservingUncertain(org, key)
		}
	}
	return reconcileErr
}
