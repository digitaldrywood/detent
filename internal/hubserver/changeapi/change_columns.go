package changeapi

import (
	"context"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ColumnCursor struct {
	Review         string
	Checkpoint     string
	CheckpointTurn bool
}

type ColumnDeps struct {
	Repository               tenantstore.Repository
	Organization             func() tracker.OrganizationID
	RunDetailStore           func() attachment.DetailStore
	PopulateCheckpointSource func(context.Context, tracker.OrganizationID, string) (string, error)
}

func PopulateChangeReviews(ctx context.Context, cursor *ColumnCursor, deps ColumnDeps) (bool, error) {
	_, progressed, err := PopulateChangeReviewsBudget(ctx, cursor, deps, corestore.MaxPageSize)
	return progressed, err
}

func PopulateChangeReviewsBudget(ctx context.Context, cursor *ColumnCursor, deps ColumnDeps, limit int) (int, bool, error) {
	if limit <= 0 {
		return 0, false, nil
	}
	owner, ok := deps.Repository.(interface {
		BackfillCurrentChangeReviewsAfter(context.Context, tracker.OrganizationID, *eventstore.Content, int, string) (int, string, error)
	})
	if !ok {
		return 0, false, hubapi.NativeWorkItemStorageUnavailable()
	}
	pageLimit := min(limit, corestore.MaxPageSize)
	count, next, err := owner.BackfillCurrentChangeReviewsAfter(ctx, deps.Organization(), eventstore.NewContent(deps.RunDetailStore()), pageLimit, cursor.Review)
	if next != "" || err == nil {
		cursor.Review = next
	}
	return count, count > 0 || next != "", err
}

func PopulateCheckpointSource(ctx context.Context, cursor *ColumnCursor, deps ColumnDeps) (bool, error) {
	next, err := deps.PopulateCheckpointSource(ctx, deps.Organization(), cursor.Checkpoint)
	if next != "" || err == nil {
		cursor.Checkpoint = next
	}
	return next != "", err
}

func PopulateChangeColumns(ctx context.Context, cursor *ColumnCursor, deps ColumnDeps) error {
	checkpointTurn := cursor.CheckpointTurn
	cursor.CheckpointTurn = !cursor.CheckpointTurn
	if checkpointTurn {
		_, err := PopulateCheckpointSource(ctx, cursor, deps)
		return err
	}
	_, err := PopulateChangeReviews(ctx, cursor, deps)
	return err
}
