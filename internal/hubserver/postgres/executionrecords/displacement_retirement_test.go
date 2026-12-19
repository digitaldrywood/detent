package executionrecords_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRetirementKeepsCandidateDisplacedDuringCleanup(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedLeaseFamily(t, repository, org)
		lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
		event := pgstoretest.AttemptEvent(lease)
		pgstoretest.RecordLeaseAttempt(t, repository, org, event)
		now := time.Now().UTC().Truncate(time.Microsecond)
		queued := now.Add(-2 * time.Hour)
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO archive_retirement_candidates(organization_id,object_key,recorded_at) VALUES($1,$2,$3)`, org, event.PayloadObjectKey, queued); err != nil {
			t.Fatal(err)
		}
		displaced := event.PayloadObjectKey
		event.Sequence, event.LocalAttemptID, event.PayloadObjectKey = 2, 42, "example/observed"
		event.RuntimeHeartbeatAt, event.RuntimeOrdered = new(lease.RenewedAt.Truncate(time.Microsecond).Add(900*time.Nanosecond)), true
		if err := repository.WriteLeases(t.Context(), org, corestore.Serving, func(w leasestore.Writer) error {
			if _, _, err := w.RecordAttemptEvent(t.Context(), event); err != nil {
				return err
			}
			return repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				page, err := w.(interface {
					RetireArchiveCandidates(context.Context, time.Time, time.Time, int) (artifactstore.ArchiveRetirement, error)
				}).RetireArchiveCandidates(t.Context(), now, now, 32)
				if err == nil && (page.Examined != 1 || page.Retired != 0) {
					err = fmt.Errorf("retirement examined=%d retired=%d, want one examined candidate", page.Examined, page.Retired)
				}
				return err
			})
		}); err != nil {
			t.Fatal(err)
		}
		var recorded time.Time
		if err := admin.QueryRowContext(t.Context(), `SELECT recorded_at FROM archive_retirement_candidates WHERE organization_id=$1 AND object_key=$2`, org, displaced).Scan(&recorded); err != nil {
			t.Fatalf("%s lost the candidate displaced during cleanup: %v", org, err)
		}
		if !recorded.After(queued) {
			t.Fatalf("%s displaced candidate recorded_at=%s, want later than %s", org, recorded, queued)
		}
	}
}
