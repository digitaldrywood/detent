package claimsource

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type Deps struct {
	Repository tenantstore.Repository
	Details    attachment.DetailStore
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
	return stored, ReconcileVersionSourceAvailability(ctx, deps.Repository, organization, row, stored, now)
}

func ReconcileVersionSourceAvailability(ctx context.Context, repository tenantstore.Repository, organization tracker.OrganizationID, row eventstore.Version, stored bool, now time.Time) error {
	if repository == nil || row.ChangeID == "" || row.ID == "" || !versionHasDurableSource(organization, row) {
		return nil
	}
	var invalidated bool
	if err := repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(VersionSourceInvalidationReader)
		if !ok {
			return nil
		}
		var err error
		invalidated, err = reader.IsVersionSourceInvalidated(ctx, row.ChangeID, row.ID)
		return err
	}); err != nil {
		return err
	}
	if invalidated == !stored {
		return nil
	}
	return repository.WriteTenant(ctx, organization, corestore.Serving, func(w tenantstore.Writer) error {
		writer, ok := w.(VersionSourceInvalidationWriter)
		if !ok {
			return nil
		}
		return writer.SetVersionSourceInvalidated(ctx, row.ChangeID, row.ID, !stored, now)
	})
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
	if !hubcontent.ExplanationRead(ctx) && hubrecords.IsPermanentArtifactCorruption(err) {
		return false, nil
	}
	return err == nil, err
}

func versionHasDurableSource(organization tracker.OrganizationID, row eventstore.Version) bool {
	return row.OrganizationID == organization && row.SourceObjectKey != "" && row.SourceSHA256 != "" && row.SourceBytes > 0 && row.SourceContentBytes > 0
}

func Read(ctx context.Context, deps Deps, organization tracker.OrganizationID, project tracker.ProjectID, item corestore.WorkItem) (hubrecords.ClaimSourceFacts, error) {
	facts := hubrecords.ClaimSourceFacts{Loaded: true}
	err := deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		if workspace, err := r.IsWorkspaceWorkItem(ctx, project, item.NativeID); err != nil || workspace {
			return err
		}
		change, err := r.LatestChange(ctx, project, item.NativeID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if change.CurrentVersionID == nil || *change.CurrentVersionID == "" {
			return nil
		}
		row, err := r.Version(ctx, change.ID, *change.CurrentVersionID)
		if err != nil {
			return err
		}
		facts.ChangeID, facts.VersionID = change.ID, row.ID
		if !versionHasDurableSource(organization, row) {
			return nil
		}
		facts.VersionStored = true
		if reader, ok := r.(VersionSourceInvalidationReader); ok {
			invalidated, err := reader.IsVersionSourceInvalidated(ctx, change.ID, row.ID)
			facts.VersionStored = !invalidated
			return err
		}
		return nil
	})
	return facts, err
}

func Refusal(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item corestore.WorkItem, facts hubrecords.ClaimSourceFacts, _, _ string) (string, error) {
	if !facts.Loaded {
		return "", corestore.ErrRevisionConflict
	}
	change, err := r.LatestChange(ctx, project, item.NativeID)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return "", err
	}
	if err == nil && change.CurrentVersionID != nil && *change.CurrentVersionID != "" {
		if change.ID == facts.ChangeID && *change.CurrentVersionID == facts.VersionID {
			return "", nil
		}
		return "", corestore.ErrRevisionConflict
	}
	if facts.VersionID != "" {
		return "", corestore.ErrRevisionConflict
	}
	return "", nil
}
