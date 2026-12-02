package reportrecords

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/hubserver/accountstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func SummaryProjects(ctx context.Context, tx pgcore.Transaction, user string, limit int) ([]accountstore.SummaryProject, error) {
	if user == "" || limit < 1 || limit > 101 {
		return nil, errors.New("invalid daily summary project query")
	}
	rows, err := tx.Queries.ListSummaryProjects(ctx, pgquery.ListSummaryProjectsParams{OrganizationID: tx.Organization, UserID: user, PageLimit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]accountstore.SummaryProject, len(rows))
	for i, row := range rows {
		result[i] = accountstore.SummaryProject{ID: row.ID, Name: row.Name, Slug: row.Slug}
	}
	return result, nil
}
