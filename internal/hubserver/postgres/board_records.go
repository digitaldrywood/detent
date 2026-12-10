package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/boardrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var _ tenantstore.BoardChangeRowsReader = (*session)(nil)

func (s *session) BoardAuthorizedItems(ctx context.Context, authority accessstore.Authority, ids []tracker.NativeWorkItemID, changes []string, reporter string) (viewstore.BoardReadAuthority, error) {
	return boardrecords.AuthorizedItems(ctx, s.transactionHandle(), s.credentials, s.members, authority, ids, changes, reporter)
}

func (s *session) BoardChangeRows(ctx context.Context, project tracker.ProjectID, requests []tenantstore.BoardChangeRequest) ([]tenantstore.BoardChangeRows, error) {
	return boardrecords.ChangeRows(ctx, s.transactionHandle(), project, requests, func(ctx context.Context, changeIDs, versionIDs []string) (map[string]*eventstore.Version, error) {
		rows, err := s.claimPreviewChangeVersions(ctx, changeIDs, versionIDs)
		if err != nil {
			return nil, err
		}
		versions := make(map[string]*eventstore.Version, len(rows))
		for _, row := range rows {
			version := versionRecord(row)
			versions[row.ChangeID] = &version
		}
		return versions, nil
	})
}

func (s *session) BoardSummaryModel(ctx context.Context, selection viewstore.BoardSelection) ([]viewstore.BoardSummaryRecord, error) {
	return boardrecords.SummaryModel(ctx, s.transactionHandle(), selection)
}

func (s *session) BoardStatusModel(ctx context.Context, selection viewstore.BoardSelection) ([]viewstore.BoardStatusRecord, error) {
	return boardrecords.StatusModel(ctx, s.transactionHandle(), selection)
}

func (s *session) BoardModelPages(ctx context.Context, selection viewstore.BoardSelection, work *viewstore.BoardSelection, authority accessstore.Authority) (viewstore.BoardModelPage, error) {
	reader := boardrecords.ModelReader{
		Where:         boardWhere,
		Page:          s.boardPage,
		SearchFailure: s.boardSearchFailure,
		Search:        s.boardSearchTargets(),
	}
	return reader.ModelPages(ctx, s.transactionHandle(), selection, work, authority)
}

func (s *session) beginBoardSearch(ctx context.Context, selection viewstore.BoardSelection, batches ...*pgx.Batch) (context.Context, context.CancelFunc, error) {
	return boardrecords.BeginSearch(ctx, s.transactionHandle(), s.boardSearchTargets(), selection, batches...)
}

func (s *session) boardSearchTargets() boardrecords.SearchTargets {
	return boardrecords.SearchTargets{
		Budget:        s.searchBudget,
		DefaultBudget: defaultBoardSearchBudget,
		OrgSlots:      s.searchOrgSlots,
		Deadline:      &s.searchDeadline,
		BudgetLimits:  &s.searchBudgetLimits,
		Admitted:      &s.searchAdmitted,
	}
}
