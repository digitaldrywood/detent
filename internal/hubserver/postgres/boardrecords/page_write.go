package boardrecords

import (
	"context"
	"fmt"
	"strings"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func PutPage(ctx context.Context, tx pgcore.Transaction, b viewstore.BoardRecord) error {
	if err := putBoardModel(ctx, tx, b, b.ListIssue, ListColumns); err != nil {
		return err
	}
	return putBoardModel(ctx, tx, b, b.PageIssue, PageColumns)
}

func putBoardModel(ctx context.Context, tx pgcore.Transaction, b viewstore.BoardRecord, issue *tracker.NativeIssue, columns string) error {
	if issue != nil && (issue.OrganizationID != b.OrganizationID || issue.ProjectID != b.ProjectID || issue.WorkItemID != b.WorkItemID || int64(issue.Revision) != b.SourceRevision) {
		return viewstore.ErrInvalidView
	}
	m := newBoardPageModel(issue, b.ReporterRelations)
	m.projectedAt = b.ProjectedAt
	args := append([]any{tx.Organization, b.ProjectID, b.WorkItemID}, m.values()...)
	names := strings.Split(strings.ReplaceAll(columns, "b.", ""), ",")
	for i, name := range names {
		names[i] = fmt.Sprintf("%s=$%d", strings.TrimSpace(name), i+4)
	}
	_, err := tx.DB.Exec(ctx, "UPDATE native_board_items SET "+strings.Join(names, ",")+" WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", args...)
	return pgcore.MapError(ctx, err)
}
