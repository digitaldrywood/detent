package claimsource

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const LegacyCheckpointBatch = 50

func ClassifyLegacyCheckpoints(ctx context.Context, deps Deps, organization tracker.OrganizationID, project tracker.ProjectID, item corestore.WorkItem) error {
	var snapshots []hubrecords.TenantAttemptSnapshot
	err := deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		snapshots = nil
		reader, ok := r.(leasestore.CheckpointAttemptReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		attempts, err := reader.SourceCheckpointAttempts(ctx, item.ID, LegacyCheckpointBatch)
		if err != nil {
			return err
		}
		for _, attempt := range attempts {
			if attempt.CheckpointPreservesSource != nil {
				break
			}
			snapshot := hubrecords.TenantAttemptSnapshot{
				Attempt: attempt,
				Event:   eventstore.Event{OrganizationID: organization, ProjectID: project, WorkItemID: item.NativeID},
			}
			if err := hubrecords.ReadTenantAttemptCheckpointPayload(ctx, r, &snapshot); err != nil {
				return err
			}
			snapshots = append(snapshots, snapshot)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(snapshots) == 0 {
		return nil
	}
	facts := make([]leasestore.CheckpointSourceFact, 0, len(snapshots))
	for _, snapshot := range snapshots {
		checkpoint, err := deps.Checkpoint(ctx, snapshot)
		if err == nil && checkpoint == nil {
			err = artifact.ErrIntegrity
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if hubrecords.IsPermanentArtifactCorruption(err) {
				facts = append(facts, leasestore.CheckpointSourceFact{
					AttemptID:           snapshot.Attempt.ID,
					IssueID:             snapshot.Attempt.IssueID,
					Sequence:            snapshot.Attempt.Sequence,
					CheckpointObjectKey: *snapshot.Attempt.CheckpointObjectKey,
					PreservesSource:     false,
				})
				continue
			}
			return err
		}
		facts = append(facts, leasestore.CheckpointSourceFact{
			AttemptID:           snapshot.Attempt.ID,
			IssueID:             snapshot.Attempt.IssueID,
			Sequence:            snapshot.Attempt.Sequence,
			CheckpointObjectKey: *snapshot.Attempt.CheckpointObjectKey,
			PreservesSource:     checkpoint.PreservesSource(),
		})
	}
	return SaveCheckpointSources(ctx, deps.Repository, organization, facts)
}

func SaveCheckpointSources(ctx context.Context, repository tenantstore.Repository, organization tracker.OrganizationID, facts []leasestore.CheckpointSourceFact) error {
	return repository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
		owner, ok := w.(leasestore.CheckpointSourceWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		for _, fact := range facts {
			if err := owner.SetCheckpointSource(ctx, fact); err != nil && !errors.Is(err, corestore.ErrRevisionConflict) {
				return err
			}
		}
		return nil
	})
}
