package runnerevents

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (f *Session) WorkItemByID(ctx context.Context, project tracker.ProjectID, id int64) (corestore.WorkItem, error) {
	if project == f.command.Project && id == f.item.value.ID {
		return corestore.WorkItem(f.item.value), f.item.err
	}
	return f.Writer.WorkItemByID(ctx, project, id)
}

func (f *Session) LeaseMutationFacts(ctx context.Context, project tracker.ProjectID, id string) (leasestore.Lease, corestore.WorkItem, error) {
	if project != f.command.Project || id != f.command.LeaseID {
		return leasestore.Lease{}, corestore.WorkItem{}, corestore.ErrTenantMismatch
	}
	lease, err := f.Lease(ctx, id)
	if err != nil {
		return leasestore.Lease{}, corestore.WorkItem{}, err
	}
	return lease, corestore.WorkItem(f.item.value), f.item.err
}

func (f *Session) LeaseMutationIdentity(ctx context.Context, id string) (runnerstore.Identity, error) {
	return f.RunnerForLease(ctx, id)
}

func (f *Session) Release(ctx context.Context, fence leasestore.Fence, reason string) (leasestore.Lease, error) {
	queue := releaseQueue{Queue{f.pending}, f}
	var clock *time.Time
	if leaseClock := f.host.LeaseClock(); leaseClock != nil {
		clock = new(leaseClock().UTC())
	}
	_, err := pgquery.New(queue).MutateLeaseCommand(ctx, pgquery.MutateLeaseCommandParams{OrganizationID: f.host.Organization(), LeaseID: fence.LeaseID, FencingToken: fence.FencingToken, Operation: "release", Reason: reason, LeaseClock: clock})
	if err != nil {
		return leasestore.Lease{}, err
	}
	lease := leasestore.Lease(f.lease.value)
	lease.ReleasedAt, lease.ReleaseReason = &f.now, reason
	f.lease.value = pgquery.Lease(lease)
	return lease, nil
}

type releaseQueue struct {
	Queue
	facts *Session
}

type releaseRow struct {
	query *pgx.QueuedQuery
	facts *Session
}

func (q releaseQueue) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return releaseRow{q.Batch.Queue(sql, args...), q.facts}
}

func (r releaseRow) Scan(_ ...any) error {
	r.query.QueryRow(func(row pgx.Row) error {
		var lease pgquery.Lease
		var applied, wasExpired bool
		var prevLandingCapacity int64
		if err := row.Scan(&lease.OrganizationID, &lease.LeaseID, &lease.FencingToken, &lease.IssueID, &lease.MachineID, &lease.SessionID, &lease.WorkItemRevision, &lease.LandingCapacity, &lease.AcquiredAt, &lease.RenewedAt, &lease.ExpiresAt, &lease.ReleasedAt, &lease.ReleaseReason, &lease.ProjectID, &lease.RunnerID, &lease.IsolationTier, &applied, &wasExpired, &prevLandingCapacity); err != nil {
			return err
		}
		if !applied {
			return tracker.ErrStaleFencingToken
		}
		r.facts.lease = runFact[pgquery.Lease]{value: lease}
		if lease.RunnerID != nil && *lease.RunnerID != "" {
			r.facts.host.MarkRunnerOccupiedSlots(*lease.RunnerID)
		} else if r.facts.owner != "" {
			r.facts.host.MarkRunnerOccupiedSlots(r.facts.owner)
		}
		return nil
	})
	return nil
}

func (f *Session) HasAttemptForLease(ctx context.Context, leaseID string) (bool, error) {
	reader, ok := f.Writer.(leasestore.StartRefusalReader)
	if !ok {
		return false, corestore.ErrNotFound
	}
	return reader.HasAttemptForLease(ctx, leaseID)
}

func (f *Session) LeaseStartRefusal(ctx context.Context, leaseID string) (leasestore.StartRefusalReceipt, error) {
	reader, ok := f.Writer.(leasestore.StartRefusalReader)
	if !ok {
		return leasestore.StartRefusalReceipt{}, corestore.ErrNotFound
	}
	return reader.LeaseStartRefusal(ctx, leaseID)
}

func (f *Session) ListWorkItemStartRefusals(ctx context.Context, project tracker.ProjectID, issueID int64, limit int) ([]leasestore.StartRefusalReceipt, error) {
	reader, ok := f.Writer.(leasestore.StartRefusalReader)
	if !ok {
		return nil, nil
	}
	return reader.ListWorkItemStartRefusals(ctx, project, issueID, limit)
}

func (f *Session) RecordLeaseStartRefusal(ctx context.Context, receipt leasestore.StartRefusalReceipt) (leasestore.StartRefusalReceipt, bool, error) {
	writer, ok := f.Writer.(leasestore.StartRefusalWriter)
	if !ok {
		return leasestore.StartRefusalReceipt{}, false, corestore.ErrNotFound
	}
	return writer.RecordLeaseStartRefusal(ctx, receipt)
}

func (f *Session) ConversationByExecutionLease(ctx context.Context, leaseID string) (conversationstore.Conversation, error) {
	record, err := f.Writer.ConversationByExecutionLease(ctx, leaseID)
	if err != nil {
		return conversationstore.Conversation{}, err
	}
	if err := f.Flush(ctx); err != nil {
		return conversationstore.Conversation{}, err
	}
	return record, nil
}
