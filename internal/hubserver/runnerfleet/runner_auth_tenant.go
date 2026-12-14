package runnerfleet

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (d IdentityDeps) ReadRunnerIdentityTenant(ctx context.Context, organization tracker.OrganizationID, runnerID string) (runnerauth.Identity, error) {
	if d.Repository == nil {
		return runnerauth.Identity{}, hubapi.NativeRunEventStorageUnavailable()
	}
	var identity runnerauth.Identity
	err := d.Repository.ReadTenant(ctx, organization, corestore.Serving, func(reader tenantstore.Reader) error {
		record, err := reader.RunnerIdentity(ctx, runnerID)
		if err != nil {
			return err
		}
		if record.OrganizationID != organization {
			return corestore.ErrNotFound
		}
		identity, err = hubauth.RunnerIdentityRecord(ctx, reader, record)
		if err != nil {
			return err
		}
		if record.RemovedAt != nil && (identity.SigningKey == nil || (identity.SigningKey.State != "cleanup_pending" && identity.SigningKey.State != "cleanup_uncertain")) {
			return corestore.ErrNotFound
		}
		return nil
	})
	return identity, err
}
