package hubserver

import (
	"context"
	"errors"
	"reflect"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type tenantRunCleanupPredecessor struct {
	attempt        leasestore.Attempt
	lease          leasestore.Lease
	event          eventstore.Event
	committed      map[int64]eventstore.Event
	payload        *attachment.ArchiveReference
	recoverPayload bool
}

func readTenantRunCleanupPredecessor(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, request tracker.NativeRunEvent) (*tenantRunCleanupPredecessor, bool, error) {
	if request.Data.Sequence <= 1 {
		return nil, false, nil
	}
	attempt, err := r.Attempt(ctx, request.Data.AttemptID)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if attempt.LeaseID != string(request.Data.LeaseID) || attempt.FencingToken != int64(request.Data.FencingToken) || attempt.RunID != request.Data.RunID {
		return nil, false, &leasestore.AttemptConflictError{Check: "cleanup_predecessor_identity"}
	}
	event, err := r.LatestRunEvent(ctx, scope.Project, attempt.ID)
	if err != nil {
		return nil, false, err
	}
	lease, err := r.Lease(ctx, attempt.LeaseID)
	if err != nil {
		return nil, false, err
	}
	previous := &tenantRunCleanupPredecessor{attempt: attempt, lease: lease, event: event, committed: map[int64]eventstore.Event{}}
	reader, ok := r.(hubrecords.NativeRunEventReader)
	if !ok {
		return nil, false, hubapi.NativeRunEventStorageUnavailable()
	}
	for _, prefix := range request.PriorEvents {
		if prefix.Data.Sequence > attempt.Sequence {
			continue
		}
		row, err := reader.RunEvent(ctx, scope.Project, event.WorkItemID, nativeAttemptHistoryID(prefix.Type, prefix.Data))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil, false, &leasestore.AttemptConflictError{Check: "cleanup_prior_event_missing"}
		}
		if err != nil {
			return nil, false, err
		}
		if row.OrganizationID != scope.Organization || row.ProjectID != scope.Project || row.WorkItemID != event.WorkItemID || row.Type != prefix.Type {
			return nil, false, artifact.ErrIntegrity
		}
		previous.committed[prefix.Data.Sequence] = row
	}
	return previous, true, nil
}

func readTenantRunCleanupData(ctx context.Context, content *eventstore.Content, previous *tenantRunCleanupPredecessor) (*tracker.NativeRunData, map[int64]*tracker.NativeRunData, error) {
	if previous == nil {
		return nil, nil, nil
	}
	rows := map[int64]eventstore.Event{}
	for sequence, row := range previous.committed {
		rows[sequence] = row
	}
	rows[previous.attempt.Sequence] = previous.event
	runs := map[int64]*tracker.NativeRunData{}
	for sequence, row := range rows {
		event, err := content.Event(ctx, row)
		if err != nil {
			return nil, nil, err
		}
		run := event.Data.Run
		if run == nil || run.AttemptID != previous.attempt.ID || run.RunID != previous.attempt.RunID || run.LeaseID != tracker.LeaseID(previous.attempt.LeaseID) || run.FencingToken != tracker.FencingToken(previous.attempt.FencingToken) {
			return nil, nil, artifact.ErrIntegrity
		}
		if sequence == previous.attempt.Sequence {
			if !nativeAttemptRunMatches(hubrecords.TenantAttemptSnapshot{Attempt: previous.attempt, Lease: previous.lease, Event: row}, *run) {
				return nil, nil, artifact.ErrIntegrity
			}
			copy := *run
			copy.Sequence = sequence
			run = &copy
		} else if run.Sequence != sequence {
			return nil, nil, artifact.ErrIntegrity
		}
		runs[sequence] = run
	}
	committed := map[int64]*tracker.NativeRunData{}
	for sequence := range previous.committed {
		committed[sequence] = runs[sequence]
	}
	return runs[previous.attempt.Sequence], committed, nil
}

func readTenantRunCleanupPayload(ctx context.Context, r tenantstore.Reader, previous *tenantRunCleanupPredecessor) error {
	snapshot := hubrecords.TenantAttemptSnapshot{Attempt: previous.attempt, Lease: previous.lease, Event: previous.event}
	if err := hubrecords.ReadTenantAttemptRunPayload(ctx, r, &snapshot); err != nil {
		return err
	}
	previous.payload, previous.recoverPayload = snapshot.Payload, snapshot.RecoverPayload
	return nil
}

func (s *Service) readTenantTerminationCleanupData(ctx context.Context, previous tenantRunCleanupPredecessor) (*tracker.NativeRunData, error) {
	snapshot := hubrecords.TenantAttemptSnapshot{Attempt: previous.attempt, Lease: previous.lease, Event: previous.event, Payload: previous.payload, RecoverPayload: previous.recoverPayload}
	run, err := s.readNativeAttemptRunTenant(ctx, snapshot)
	if err != nil {
		return nil, err
	}
	if run.AttemptID != previous.attempt.ID || run.RunID != previous.attempt.RunID || run.LeaseID != tracker.LeaseID(previous.attempt.LeaseID) || run.FencingToken != tracker.FencingToken(previous.attempt.FencingToken) || !nativeAttemptRunMatches(snapshot, run) {
		return nil, artifact.ErrIntegrity
	}
	run.Sequence = previous.attempt.Sequence
	return &run, nil
}

func preserveTenantRunCleanup(previous *tracker.NativeRunData, current *tracker.NativeRunData) error {
	if previous == nil || current.Sequence < previous.Sequence {
		return nil
	}
	identityMatches := current.Identity == nil && previous.Identity == nil
	if current.Identity != nil && previous.Identity != nil {
		identityMatches = *current.Identity == *previous.Identity
	}
	bootstrapping := previous.Runtime != nil && previous.Runtime.WorkerLaunch != nil && previous.Runtime.WorkerLaunch.Bootstrap
	if current.Runtime != nil && current.Runtime.WorkerLaunch != nil {
		if current.Runtime.WorkerLaunch.Bootstrap && !bootstrapping {
			return &leasestore.AttemptConflictError{Check: "cleanup_unexpected_bootstrap"}
		}
		if bootstrapping && !current.Runtime.WorkerLaunch.Bootstrap && current.Sequence == previous.Sequence+1 {
			identityMatches = workerBootstrapIdentityMatches(previous.Identity, current.Identity)
		}
	}
	if current.AttemptID != previous.AttemptID || current.RunID != previous.RunID || current.LeaseID != previous.LeaseID || current.FencingToken != previous.FencingToken {
		return &leasestore.AttemptConflictError{Check: "cleanup_attempt_identity"}
	}
	if current.Sequence != previous.Sequence && current.Sequence != previous.Sequence+1 {
		return &leasestore.AttemptConflictError{Check: "cleanup_sequence_gap"}
	}
	if !identityMatches {
		return &leasestore.AttemptConflictError{Check: "cleanup_execution_identity"}
	}
	if previous.Runtime != nil && current.Runtime != nil && previous.Runtime.LocalAttemptID > 0 && current.Runtime.LocalAttemptID > 0 && previous.Runtime.LocalAttemptID != current.Runtime.LocalAttemptID {
		return &leasestore.AttemptConflictError{Check: "cleanup_local_attempt_mismatch"}
	}
	if previous.Runtime == nil || previous.Runtime.WorkerLaunch == nil || previous.Runtime.WorkerLaunch.PID <= 0 || previous.Runtime.WorkerLaunch.ProcessStart.IsZero() {
		return nil
	}
	if current.Runtime == nil {
		return &leasestore.AttemptConflictError{Check: "cleanup_runtime_missing"}
	}
	if current.Runtime.WorkerLaunch != nil {
		if current.Runtime.WorkerLaunch.PID <= 0 || current.Runtime.WorkerLaunch.ProcessStart.IsZero() {
			return &leasestore.AttemptConflictError{Check: "cleanup_worker_launch_invalid"}
		}
		return nil
	}
	runtime := *current.Runtime
	launch := *previous.Runtime.WorkerLaunch
	runtime.WorkerLaunch = &launch
	current.Runtime = &runtime
	return nil
}

func workerBootstrapIdentityMatches(expected, actual *tracker.NativeExecutionIdentity) bool {
	if expected == nil || actual == nil {
		return false
	}
	if *expected == tracker.WorkerBootstrapIdentity() {
		return true
	}
	return expected.Role == actual.Role && expected.Backend == actual.Backend && expected.Model == actual.Model
}

func nativeTerminationData(data tracker.NativeRunData) bool {
	identity := tracker.NativeRunData{AttemptID: data.AttemptID, RunID: data.RunID, LeaseID: data.LeaseID, FencingToken: data.FencingToken, PolicyID: data.PolicyID, Identity: data.Identity, MachineID: data.MachineID, SessionID: data.SessionID, RunnerID: data.RunnerID, Sequence: data.Sequence, Outcome: "cancelled"}
	return reflect.DeepEqual(data, identity)
}

func nativeCleanupOwnerMatches(current, previous tracker.NativeRunData) bool {
	return current.AttemptID == previous.AttemptID && current.RunID == previous.RunID && current.LeaseID == previous.LeaseID && current.FencingToken == previous.FencingToken && current.PolicyID == previous.PolicyID && reflect.DeepEqual(current.Identity, previous.Identity)
}
