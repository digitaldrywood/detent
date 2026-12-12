package claimsource

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	Repository       tenantstore.Repository
	Details          attachment.DetailStore
	Checkpoint       func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error)
	ScheduleClassify func(organization tracker.OrganizationID, project tracker.ProjectID, item corestore.WorkItem)
}

type VersionSourceInvalidationReader interface {
	IsVersionSourceInvalidated(ctx context.Context, changeID, versionID string) (bool, error)
}

type VersionSourceInvalidationWriter interface {
	SetVersionSourceInvalidated(ctx context.Context, changeID, versionID string, invalidated bool, now time.Time) error
}

func VerifyAndReconcileVersionSource(ctx context.Context, deps Deps, organization tracker.OrganizationID, row eventstore.Version, now time.Time) (bool, error) {
	stored, err := VersionStored(ctx, deps.Details, organization, row)
	if err != nil {
		return false, err
	}
	if deps.Repository == nil || row.ChangeID == "" || row.ID == "" {
		return stored, nil
	}
	if !stored && versionHasDurableSource(organization, row) {
		if err := deps.Repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
			writer, ok := w.(VersionSourceInvalidationWriter)
			if !ok {
				return nil
			}
			return writer.SetVersionSourceInvalidated(ctx, row.ChangeID, row.ID, true, now)
		}); err != nil {
			return false, err
		}
	} else if stored && versionHasDurableSource(organization, row) {
		var invalidated bool
		if err := deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
			reader, ok := r.(VersionSourceInvalidationReader)
			if !ok {
				return nil
			}
			var err error
			invalidated, err = reader.IsVersionSourceInvalidated(ctx, row.ChangeID, row.ID)
			return err
		}); err != nil {
			return false, err
		}
		if invalidated {
			if err := deps.Repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
				writer, ok := w.(VersionSourceInvalidationWriter)
				if !ok {
					return nil
				}
				return writer.SetVersionSourceInvalidated(ctx, row.ChangeID, row.ID, false, now)
			}); err != nil {
				return false, err
			}
		}
	}
	return stored, nil
}

func VersionStored(ctx context.Context, details attachment.DetailStore, organization tracker.OrganizationID, row eventstore.Version) (bool, error) {
	if row.OrganizationID != organization {
		return false, artifact.ErrIntegrity
	}
	content := eventstore.NewContent(details)
	version, err := content.Version(ctx, row)
	if err != nil {
		return false, err
	}
	if version.Source == nil {
		return false, nil
	}
	_, err = content.SourceBundle(ctx, organization, row, *version.Source)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if !hubcontent.ExplanationRead(ctx) && (errors.Is(err, artifact.ErrIntegrity) || errors.Is(err, artifact.ErrMissing)) {
		return false, nil
	}
	return err == nil, err
}

func versionHasDurableSource(organization tracker.OrganizationID, row eventstore.Version) bool {
	return row.OrganizationID == organization && row.SourceObjectKey != "" && row.SourceSHA256 != "" && row.SourceBytes > 0 && row.SourceContentBytes > 0
}

func Read(ctx context.Context, deps Deps, organization tracker.OrganizationID, project tracker.ProjectID, item corestore.WorkItem) (hubrecords.ClaimSourceFacts, error) {
	facts := hubrecords.ClaimSourceFacts{Loaded: true}
	var snapshot hubrecords.TenantAttemptSnapshot
	var needsOffPathClassify bool
	var invalidatedVersion *eventstore.Version
	err := deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		if workspace, err := r.IsWorkspaceWorkItem(ctx, project, item.NativeID); err != nil || workspace {
			return err
		}
		runner := func(leaseID string) (string, error) {
			identity, err := r.RunnerForLease(ctx, leaseID)
			if errors.Is(err, corestore.ErrNotFound) {
				return "", nil
			}
			return identity.RunnerID, err
		}
		owner := func(leaseID string) (string, string, error) {
			lease, err := r.Lease(ctx, leaseID)
			if err != nil {
				return "", "", err
			}
			runnerID, err := runner(leaseID)
			return lease.MachineID, runnerID, err
		}
		change, err := r.LatestChange(ctx, project, item.NativeID)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err == nil && change.CurrentVersionID != nil && *change.CurrentVersionID != "" {
			row, err := r.Version(ctx, change.ID, *change.CurrentVersionID)
			if err != nil {
				return err
			}
			facts.ChangeID, facts.VersionID = change.ID, row.ID
			if versionHasDurableSource(organization, row) {
				invalidated := false
				if invReader, ok := r.(VersionSourceInvalidationReader); ok {
					var invErr error
					invalidated, invErr = invReader.IsVersionSourceInvalidated(ctx, change.ID, row.ID)
					if invErr != nil {
						return invErr
					}
				}
				if !invalidated {
					facts.VersionStored = true
					return nil
				}
				v := row
				invalidatedVersion = &v
			}
			if row.AttemptID != "" {
				attempt, err := r.Attempt(ctx, row.AttemptID)
				if err == nil && attempt.IssueID == item.ID {
					facts.VersionMachine, facts.VersionRunner, err = owner(attempt.LeaseID)
				}
				if err != nil && !errors.Is(err, corestore.ErrNotFound) {
					return err
				}
			}
		}
		reader, ok := r.(leasestore.CheckpointAttemptReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		attempt, err := reader.SourceCheckpointAttempt(ctx, item.ID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if attempt.CheckpointObjectKey == nil || attempt.OrganizationID != organization || attempt.IssueID != item.ID {
			return artifact.ErrIntegrity
		}
		facts.AttemptID, facts.CheckpointObjectKey = attempt.ID, *attempt.CheckpointObjectKey
		snapshot.Attempt = attempt
		if snapshot.Lease, err = r.Lease(ctx, attempt.LeaseID); err == nil {
			facts.CheckpointMachine = snapshot.Lease.MachineID
			if facts.CheckpointRunner, err = runner(attempt.LeaseID); err != nil {
				return err
			}
			snapshot.Event, err = r.LatestRunEvent(ctx, project, attempt.ID)
		}
		if attempt.CheckpointPreservesSource == nil {
			needsOffPathClassify = true
			facts.Checkpoint = &tracker.NativeCheckpoint{Storage: "local_only", Availability: "unclassified"}
			return nil
		}
		if err == nil {
			err = hubrecords.ReadTenantAttemptPayload(ctx, r, &snapshot)
		}
		if errors.Is(err, corestore.ErrNotFound) || candidateLocal(err) {
			facts.CheckpointUnreadable = true
			return nil
		}
		return err
	})
	if err != nil {
		return facts, err
	}
	if needsOffPathClassify && deps.ScheduleClassify != nil {
		deps.ScheduleClassify(organization, project, item)
	}
	if facts.VersionStored {
		return facts, nil
	}
	if invalidatedVersion != nil && deps.Details != nil {
		stored, err := VerifyAndReconcileVersionSource(ctx, deps, organization, *invalidatedVersion, time.Now().UTC())
		if err != nil {
			return facts, err
		}
		if stored {
			facts.VersionStored = true
			return facts, nil
		}
	}
	if facts.AttemptID != "" && !facts.CheckpointUnreadable && !needsOffPathClassify {
		checkpoint, err := deps.Checkpoint(ctx, snapshot)
		if candidateLocal(err) {
			facts.CheckpointUnreadable, checkpoint, err = true, nil, nil
		}
		if err != nil {
			return facts, err
		}
		if checkpoint.PreservesSource() {
			facts.Checkpoint = checkpoint
		}
	}
	return facts, nil
}

func candidateLocal(err error) bool {
	if err == nil || errors.Is(err, artifact.ErrStorage) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, artifact.ErrMissing) || errors.Is(err, artifact.ErrIntegrity) || errors.Is(err, attachment.ErrInvalid)
}

func Refusal(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item corestore.WorkItem, facts hubrecords.ClaimSourceFacts, machine, runner string) (string, error) {
	if !facts.Loaded {
		return "", corestore.ErrRevisionConflict
	}
	change, err := r.LatestChange(ctx, project, item.NativeID)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return "", err
	}
	current := ""
	if err == nil && change.CurrentVersionID != nil {
		current = *change.CurrentVersionID
	}
	if current != facts.VersionID {
		return "", corestore.ErrRevisionConflict
	}
	if facts.VersionID != "" && facts.VersionStored {
		if invReader, ok := r.(VersionSourceInvalidationReader); ok {
			invalidated, invErr := invReader.IsVersionSourceInvalidated(ctx, facts.ChangeID, facts.VersionID)
			if invErr != nil {
				return "", invErr
			}
			if invalidated {
				return "", corestore.ErrRevisionConflict
			}
		}
		return "", nil
	}
	reader, ok := r.(leasestore.CheckpointAttemptReader)
	if !ok {
		return "", hubapi.NativeRunEventStorageUnavailable()
	}
	attempt, err := reader.SourceCheckpointAttempt(ctx, item.ID)
	switch {
	case errors.Is(err, corestore.ErrNotFound):
		if facts.AttemptID != "" {
			return "", corestore.ErrRevisionConflict
		}
	case err != nil:
		return "", err
	case attempt.ID != facts.AttemptID || attempt.CheckpointObjectKey == nil || *attempt.CheckpointObjectKey != facts.CheckpointObjectKey:
		return "", corestore.ErrRevisionConflict
	}
	if allowed, reason := Allowed(facts, machine, runner); !allowed {
		return reason, nil
	}
	return "", nil
}

func Allowed(facts hubrecords.ClaimSourceFacts, machine, runner string) (bool, string) {
	checkpoint := facts.Checkpoint
	if checkpoint.GitRef() {
		return true, "Checkpoint " + checkpoint.Ref + " is in the project repository; any eligible runner restores it"
	}
	if facts.VersionID != "" && facts.VersionStored {
		return true, "Verified Change source is stored on the Hub; any eligible runner restores it"
	}
	if facts.CheckpointUnreadable {
		return true, "No usable local checkpoint; any eligible runner resumes from durable source"
	}
	if checkpoint != nil && (checkpoint.Availability == "missing" || checkpoint.Availability == "inaccessible") {
		return true, "No usable local checkpoint; any eligible runner resumes from durable source"
	}
	if checkpoint != nil && (checkpoint.Availability == "unclassified" || checkpoint.Storage == "customer_store") {
		return false, fmt.Sprintf("Checkpoint %s on source runner %s is %s; restore and verify source before recovery", facts.AttemptID, facts.CheckpointMachine, checkpoint.Availability)
	}
	if facts.VersionID != "" {
		owner, ownerRunner := facts.CheckpointMachine, facts.CheckpointRunner
		if checkpoint == nil {
			owner, ownerRunner = facts.VersionMachine, facts.VersionRunner
		}
		reason := fmt.Sprintf("Change %s version %s has no verified Hub source; recapture the exact head on source runner %s", facts.ChangeID, facts.VersionID, owner)
		return owner != "" && machine == owner && (ownerRunner == "" || ownerRunner == runner), reason
	}
	if checkpoint.PreservesSource() && !checkpoint.UncertainForgeEffect() {
		owner, ownerRunner := facts.CheckpointMachine, facts.CheckpointRunner
		reason := fmt.Sprintf("Checkpoint %s on source runner %s preserves local source; recover on source runner %s", facts.AttemptID, owner, owner)
		return owner != "" && machine == owner && (ownerRunner == "" || ownerRunner == runner), reason
	}
	return true, "No source is pinned to a runner"
}
