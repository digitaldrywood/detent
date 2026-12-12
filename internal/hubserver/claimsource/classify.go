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

func ClassifyLegacyCheckpoints(ctx context.Context, deps Deps, organization tracker.OrganizationID, project tracker.ProjectID, item corestore.WorkItem, limit int) (int, bool, error) {
	if limit < 1 {
		return 0, false, nil
	}
	var snapshots []hubrecords.TenantAttemptSnapshot
	more := false
	err := deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		snapshots, more = nil, false
		reader, ok := r.(leasestore.CheckpointAttemptReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		attempts, err := reader.SourceCheckpointAttempts(ctx, item.ID, limit+1)
		if err != nil {
			return err
		}
		for _, attempt := range attempts {
			if attempt.CheckpointPreservesSource != nil {
				break
			}
			if len(snapshots) == limit {
				more = true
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
		return 0, false, err
	}
	if len(snapshots) == 0 {
		return 0, more, nil
	}
	facts := make([]leasestore.CheckpointSourceFact, 0, len(snapshots))
	for _, snapshot := range snapshots {
		checkpoint, err := deps.Checkpoint(ctx, snapshot)
		if err == nil && checkpoint == nil {
			err = artifact.ErrIntegrity
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, true, ctxErr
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
			return 0, true, err
		}
		facts = append(facts, leasestore.CheckpointSourceFact{
			AttemptID:           snapshot.Attempt.ID,
			IssueID:             snapshot.Attempt.IssueID,
			Sequence:            snapshot.Attempt.Sequence,
			CheckpointObjectKey: *snapshot.Attempt.CheckpointObjectKey,
			PreservesSource:     checkpoint.PreservesSource(),
		})
	}
	if len(facts) == 0 {
		return 0, more, nil
	}
	if err := deps.Repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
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
	}); err != nil {
		return 0, true, err
	}
	return len(facts), more, nil
}
