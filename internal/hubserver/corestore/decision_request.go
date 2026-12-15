package corestore

import (
	"context"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type DecisionRequestReader interface {
	WorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) (*tracker.DecisionRequest, error)
}

type DecisionRequestWriter interface {
	DecisionRequestReader
	UpsertWorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID, request tracker.DecisionRequest) error
	DeleteWorkItemDecisionRequest(ctx context.Context, project tracker.ProjectID, item tracker.NativeWorkItemID) error
}
