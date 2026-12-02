package reportrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/accountstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func DueSummaries(ctx context.Context, tx pgcore.Transaction, now time.Time) ([]accountstore.SummaryRecipient, error) {
	rows, err := tx.Queries.DueSummaries(ctx, pgquery.DueSummariesParams{OrganizationID: tx.Organization, DueAt: now, NowAt: now})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	out := make([]accountstore.SummaryRecipient, 0, len(rows))
	for _, row := range rows {
		out = append(out, accountstore.SummaryRecipient{User: row.UserID, Organization: string(row.OrganizationID), Email: row.Email, Principal: row.PrincipalID, Role: row.Role, Token: row.Token, TimeZone: row.TimeZone, Eligible: row.Eligible, Weekdays: row.Weekdays, Minute: int(row.SendMinute), End: row.WindowEnd.UTC()})
	}
	return out, nil
}

func SummaryStatus(ctx context.Context, tx pgcore.Transaction, user string, end time.Time) (string, error) {
	status, err := tx.Queries.SummaryStatus(ctx, pgquery.SummaryStatusParams{OrganizationID: tx.Organization, UserID: user, WindowEnd: end})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return status, pgcore.MapError(ctx, err)
}

func ClaimSummary(ctx context.Context, tx pgcore.Transaction, receipt accountstore.SummaryReceipt) (bool, error) {
	if receipt.Status != "uncertain" && receipt.Status != "quiet" {
		return false, errors.New("invalid summary receipt status")
	}
	count, err := tx.Queries.ClaimSummary(ctx, pgquery.ClaimSummaryParams{OrganizationID: tx.Organization, UserID: receipt.User, WindowEnd: receipt.End, Status: receipt.Status, RecordedAt: receipt.RecordedAt})
	return count == 1, pgcore.MapError(ctx, err)
}

func FinishSummary(ctx context.Context, tx pgcore.Transaction, receipt accountstore.SummaryReceipt) error {
	if receipt.Status != "sent" && receipt.Status != "rejected" && receipt.Status != "uncertain" {
		return errors.New("invalid summary receipt status")
	}
	if err := tx.Queries.FinishSummary(ctx, pgquery.FinishSummaryParams{OrganizationID: tx.Organization, UserID: receipt.User, WindowEnd: receipt.End, Status: receipt.Status, RecordedAt: receipt.RecordedAt}); err != nil {
		return pgcore.MapError(ctx, err)
	}
	if receipt.Status == "rejected" {
		return pgcore.MapError(ctx, tx.Queries.RetrySummary(ctx, pgquery.RetrySummaryParams{OrganizationID: tx.Organization, UserID: receipt.User, WindowEnd: receipt.End, NowAt: receipt.RecordedAt, Jitter: int64(receipt.RetryJitter / time.Second)}))
	}
	return AdvanceSummary(ctx, tx, receipt)
}

func AdvanceSummary(ctx context.Context, tx pgcore.Transaction, receipt accountstore.SummaryReceipt) error {
	return pgcore.MapError(ctx, tx.Queries.AdvanceSummary(ctx, pgquery.AdvanceSummaryParams{OrganizationID: tx.Organization, UserID: receipt.User, WindowEnd: receipt.End, WindowEnd_2: receipt.NextEnd, DueAt: receipt.NextDue}))
}
