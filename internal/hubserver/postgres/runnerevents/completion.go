package runnerevents

import (
	"context"
	"math"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
)

func (f *Session) AdjustCollaborationBytes(_ context.Context, delta, limit int64) (billingstore.UsageResult, error) {
	if delta < 0 || limit != math.MaxInt64 {
		return billingstore.UsageResult{}, billingstore.ErrInvalidCollaborationBytes
	}
	f.host.ClearCollaborationLocked()
	f.pending.Queue(`UPDATE hosted_usage_counters SET value=value+$2::bigint WHERE organization_id=$1 AND name='collaboration_bytes' AND value>=0 AND value<=$3::bigint-$2::bigint RETURNING value`, f.host.Organization(), delta, limit).QueryRow(func(row pgx.Row) error {
		var value int64
		return row.Scan(&value)
	})
	return billingstore.UsageResult{Allowed: true}, nil
}

func (f *Session) CreateComment(ctx context.Context, record corestore.Comment) (corestore.Comment, error) {
	if record.OrganizationID != f.host.Organization() || record.ProjectID != f.command.Project || record.WorkItemID != f.command.WorkItem {
		return corestore.Comment{}, corestore.ErrTenantMismatch
	}
	if err := f.host.QueueCreateComment(ctx, f.pending, record); err != nil {
		return corestore.Comment{}, err
	}
	return record, nil
}

func (f *Session) CreateCollaborationVersion(ctx context.Context, record eventstore.CollaborationVersion) (eventstore.CollaborationVersion, error) {
	if record.OrganizationID != f.host.Organization() || record.ProjectID != f.command.Project || record.WorkItemID != f.command.WorkItem {
		return eventstore.CollaborationVersion{}, corestore.ErrTenantMismatch
	}
	if record.RecordID == "" || record.Revision != 1 {
		return eventstore.CollaborationVersion{}, eventstore.ErrInvalidRecord
	}
	if err := validRecordPayload(record.OrganizationID, record.PayloadObjectKey, record.PayloadSHA256, record.PayloadBytes, record.PayloadContentBytes); err != nil {
		return eventstore.CollaborationVersion{}, err
	}
	if err := f.host.QueueCollaborationVersion(ctx, f.pending, record); err != nil {
		return eventstore.CollaborationVersion{}, err
	}
	return record, nil
}
