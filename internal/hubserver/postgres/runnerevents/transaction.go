package runnerevents

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
)

func WithFacts(ctx context.Context, host Host, command eventstore.RunCommand, use func(tenantstore.Writer) error) error {
	f, facts := NewSession(host, command)
	b := new(pgx.Batch)
	if !host.ReadOnly() {
		b.Queue(`SELECT r.runner_id FROM runner_identities r
JOIN runner_lease_assignments a ON a.organization_id=r.organization_id AND a.runner_id=r.runner_id
WHERE a.organization_id=$1 AND a.lease_id=$2 FOR UPDATE OF r`, host.Organization(), command.LeaseID)
	}
	b.QueuedQueries = append(b.QueuedQueries, facts.QueuedQueries...)
	db, ok := host.DB().(pgcore.TimedQueries)
	if !ok {
		return corestore.ErrInvalidPage
	}
	executor, ok := db.DBTX.(pgtransport.Executor)
	if !ok {
		return corestore.ErrInvalidPage
	}
	started := time.Now()
	batchErr := executor.SendBatch(ctx, b).Close()
	for _, q := range b.QueuedQueries {
		pgcore.ObserveStatement(ctx, started, q.SQL)
	}
	if err := batchErr; err != nil {
		return pgcore.MapError(ctx, err)
	}

	f.BindWorkItemAndAttempt()
	if err := use(f); err != nil {
		return err
	}
	return f.Flush(ctx)
}

func (f *Session) queueRunFence(cleanup bool) {
	var clock *time.Time
	if leaseClock := f.host.LeaseClock(); leaseClock != nil {
		clock = new(leaseClock().UTC())
	}
	f.pending.Queue(`SELECT EXISTS(SELECT 1 FROM leases WHERE organization_id=$1 AND lease_id=$2 AND fencing_token=$3 AND (($4 AND (released_at IS NOT NULL OR expires_at<=coalesce($5::timestamptz,clock_timestamp()))) OR (NOT $4 AND released_at IS NULL AND expires_at>coalesce($5::timestamptz,clock_timestamp()))))`, f.host.Organization(), f.command.LeaseID, f.lease.value.FencingToken, cleanup, clock).QueryRow(func(row pgx.Row) error {
		var valid bool
		if err := row.Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return &leasestore.FenceError{Check: "attempt_live_lease"}
		}
		return nil
	})
}
