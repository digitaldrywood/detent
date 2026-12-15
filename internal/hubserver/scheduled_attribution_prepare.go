package hubserver

import (
	"context"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/operatorcommands"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type scheduledAttributionRecord struct {
	plan    hubrecords.WorkItemRecordPlan
	fields  hubrecords.WorkItemRecordFields
	version eventstore.CollaborationVersion
	event   eventstore.Event
}

func (s *Service) prepareScheduledAttributionRecord(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan, data tracker.CollaborationData) (scheduledAttributionRecord, error) {
	return s.prepareScheduledAttributionRecordWithDetails(ctx, scope, nil, plan, data)
}

func (s *Service) prepareScheduledAttributionRecordWithDetails(ctx context.Context, scope hubscope.NativeScope, details attachment.DetailStore, plan hubrecords.WorkItemRecordPlan, data tracker.CollaborationData) (scheduledAttributionRecord, error) {
	detailStore := s.RunDetailStore
	prepareFields := s.PrepareWorkItemFields
	if details != nil {
		detailStore = func() attachment.DetailStore { return details }
		prepareFields = func(ctx context.Context, organization tracker.OrganizationID, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemRecordFields, error) {
			return s.PrepareWorkItemFieldsWithDetails(ctx, details, organization, plan)
		}
	}
	deps := operatorcommands.ScheduledAttributionDeps{PrepareFields: prepareFields, Details: detailStore}
	record, err := deps.PrepareRecord(ctx, scope, plan, data)
	return scheduledAttributionRecord{plan: record.Plan, fields: record.Fields, version: record.Version, event: record.Event}, err
}
