package billingrecords

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func BillingCreditAccount(ctx context.Context, tx pgcore.Transaction, readOnly bool, mode string) (billingstore.CreditAccount, error) {
	var row pgquery.AiCreditAccount
	var err error
	params := pgquery.BillingCreditAccountParams{OrganizationID: tx.Organization, Mode: mode}
	if readOnly {
		row, err = tx.Queries.BillingCreditAccount(ctx, params)
	} else {
		row, err = tx.Queries.LockBillingCreditAccount(ctx, pgquery.LockBillingCreditAccountParams{OrganizationID: tx.Organization, Mode: mode})
	}
	return billingstore.CreditAccount(row), pgcore.MapError(ctx, err)
}

func CreateBillingCreditAccount(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditAccount) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	return pgcore.MapError(ctx, tx.Queries.CreateBillingCreditAccount(ctx, pgquery.CreateBillingCreditAccountParams(row)))
}

func NextBillingCreditPurchaseSeq(ctx context.Context, tx pgcore.Transaction, mode string) (billingstore.CreditAccount, error) {
	row, err := tx.Queries.NextBillingCreditPurchaseSeq(ctx, pgquery.NextBillingCreditPurchaseSeqParams{OrganizationID: tx.Organization, Mode: mode})
	return billingstore.CreditAccount(row), pgcore.MapError(ctx, err)
}

func SetBillingCreditFunding(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditAccount) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	n, err := tx.Queries.SetBillingCreditFunding(ctx, pgquery.SetBillingCreditFundingParams{OrganizationID: tx.Organization, Mode: row.Mode, AutoEnabled: row.AutoEnabled, ThresholdCents: row.ThresholdCents, PriceID: row.PriceID, PaymentMethod: row.PaymentMethod, Failure: row.Failure})
	return pgcore.Affected(ctx, n, err)
}

func PostBillingCredit(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditTransaction) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	if row.Reason != "" || row.ReasonReference != (billingstore.AuditReference{}) && row.ReasonReference.ArchiveReference().Validate(string(tx.Organization)) != nil {
		return false, billingstore.ErrInvalidAmount
	}
	if _, err := tx.Queries.LockBillingCreditAccount(ctx, pgquery.LockBillingCreditAccountParams{OrganizationID: tx.Organization, Mode: row.Mode}); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	previous, err := tx.Queries.BillingCreditTransactionBySource(ctx, pgquery.BillingCreditTransactionBySourceParams{OrganizationID: tx.Organization, Mode: row.Mode, Source: row.Source})
	if err == nil {
		stored := creditTransaction(previous.OrganizationID, previous.ID, previous.Mode, previous.Source, previous.AmountMicros, previous.IncludedAmountMicros, previous.Kind, previous.Actor, previous.RecordedAt, previous.BindingID, previous.CustomerOwned, previous.ObjectKey, previous.Sha256, previous.CompressedBytes, previous.ContentBytes, previous.Codec, previous.FormatVersion, previous.ReferenceKind, previous.Retention)
		if stored.AmountMicros != row.AmountMicros || stored.IncludedAmountMicros != row.IncludedAmountMicros || stored.Kind != row.Kind || stored.Actor != row.Actor || stored.ReasonReference != row.ReasonReference {
			return false, mutation.ErrConflict
		}
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, pgcore.MapError(ctx, err)
	}
	err = tx.Queries.CreateBillingCreditTransaction(ctx, pgquery.CreateBillingCreditTransactionParams{OrganizationID: tx.Organization, Mode: row.Mode, Source: row.Source, AmountMicros: row.AmountMicros, IncludedAmountMicros: row.IncludedAmountMicros, Kind: row.Kind, Actor: row.Actor, RecordedAt: row.RecordedAt})
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if row.ReasonReference.Key != "" {
		ref := row.ReasonReference
		if err := tx.Queries.CreateBillingCreditReasonReference(ctx, pgquery.CreateBillingCreditReasonReferenceParams{OrganizationID: tx.Organization, Mode: row.Mode, Source: row.Source, BindingID: ref.BindingID, CustomerOwned: ref.CustomerOwned, ObjectKey: ref.Key, Sha256: ref.SHA256, CompressedBytes: ref.CompressedBytes, ContentBytes: ref.ContentBytes, Codec: ref.Codec, FormatVersion: int32(ref.FormatVersion), Kind: ref.Kind, Retention: ref.Retention}); err != nil {
			return false, pgcore.MapError(ctx, err)
		}
	}
	balanceDelta := row.AmountMicros
	if row.Kind == "usage" {
		if row.AmountMicros > 0 || row.IncludedAmountMicros < 0 || row.IncludedAmountMicros > -row.AmountMicros {
			return false, billingstore.ErrInvalidAmount
		}
		balanceDelta += row.IncludedAmountMicros
	}
	var debitDelta, reversedDelta int64
	if balanceDelta < 0 {
		if balanceDelta == math.MinInt64 {
			return false, billingstore.ErrInvalidAmount
		}
		if strings.HasPrefix(row.Source, "refund:") {
			reversedDelta = -balanceDelta
		} else {
			debitDelta = -balanceDelta
		}
	}
	n, err := tx.Queries.AddBillingCreditBalance(ctx, pgquery.AddBillingCreditBalanceParams{OrganizationID: tx.Organization, Mode: row.Mode, BalanceMicros: balanceDelta, DebitedMicros: debitDelta, ReversedMicros: reversedDelta})
	if err := pgcore.Affected(ctx, n, err); err != nil {
		return false, err
	}
	return true, nil
}

func PostBillingUsageCredit(ctx context.Context, tx pgcore.Transaction, period billingstore.CreditPeriod, row billingstore.CreditTransaction, amount int64) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	if err := tx.CheckOrganization(period.OrganizationID); err != nil {
		return false, err
	}
	if row.Kind != "usage" || row.AmountMicros >= 0 || amount < 0 || amount != -row.AmountMicros || row.IncludedAmountMicros != 0 || period.Mode != row.Mode || period.StartsAt.IsZero() || !period.EndsAt.After(period.StartsAt) || row.RecordedAt.Before(period.StartsAt) || !row.RecordedAt.Before(period.EndsAt) || period.AllowanceMicros < 0 {
		return false, billingstore.ErrInvalidAmount
	}
	if _, err := tx.Queries.LockBillingCreditAccount(ctx, pgquery.LockBillingCreditAccountParams{OrganizationID: tx.Organization, Mode: row.Mode}); err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	previous, err := BillingCreditTransactionBySource(ctx, tx, row.Mode, row.Source)
	if err == nil {
		if previous.AmountMicros != row.AmountMicros || previous.Kind != row.Kind || previous.Actor != row.Actor || previous.ReasonReference != row.ReasonReference || previous.IncludedAmountMicros < 0 || previous.IncludedAmountMicros > -row.AmountMicros {
			return false, mutation.ErrConflict
		}
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, corestore.ErrNotFound) {
		return false, err
	}
	if period.AllowanceMicros > 0 {
		row.IncludedAmountMicros, err = SpendBillingIncludedCredit(ctx, tx, period, amount)
		if err != nil {
			return false, err
		}
	}
	return PostBillingCredit(ctx, tx, row)
}

func BillingCreditTransactionBySource(ctx context.Context, tx pgcore.Transaction, mode, source string) (billingstore.CreditTransaction, error) {
	row, err := tx.Queries.BillingCreditTransactionBySource(ctx, pgquery.BillingCreditTransactionBySourceParams{OrganizationID: tx.Organization, Mode: mode, Source: source})
	if err != nil {
		return billingstore.CreditTransaction{}, pgcore.MapError(ctx, err)
	}
	return creditTransaction(row.OrganizationID, row.ID, row.Mode, row.Source, row.AmountMicros, row.IncludedAmountMicros, row.Kind, row.Actor, row.RecordedAt, row.BindingID, row.CustomerOwned, row.ObjectKey, row.Sha256, row.CompressedBytes, row.ContentBytes, row.Codec, row.FormatVersion, row.ReferenceKind, row.Retention), nil
}

func creditTransaction(organization tracker.OrganizationID, id int64, mode, source string, amount, included int64, kind, actor string, recordedAt time.Time, bindingID *string, customerOwned pgtype.Bool, key, digest *string, compressed, content pgtype.Int8, codec *string, version pgtype.Int4, referenceKind, retention *string) billingstore.CreditTransaction {
	result := billingstore.CreditTransaction{OrganizationID: organization, ID: id, Mode: mode, Source: source, AmountMicros: amount, IncludedAmountMicros: included, Kind: kind, Actor: actor, RecordedAt: recordedAt}
	result.ReasonReference = creditReference(bindingID, customerOwned, key, digest, compressed, content, codec, version, referenceKind, retention)
	return result
}

func creditReference(bindingID *string, customerOwned pgtype.Bool, key, digest *string, compressed, content pgtype.Int8, codec *string, version pgtype.Int4, referenceKind, retention *string) billingstore.AuditReference {
	if key == nil {
		return billingstore.AuditReference{}
	}
	return billingstore.AuditReference{BindingID: stringValue(bindingID), CustomerOwned: customerOwned.Bool, Key: *key, SHA256: stringValue(digest), CompressedBytes: compressed.Int64, ContentBytes: content.Int64, Codec: stringValue(codec), FormatVersion: int(version.Int32), Kind: stringValue(referenceKind), Retention: stringValue(retention)}
}

func BillingCreditUsage(ctx context.Context, tx pgcore.Transaction, mode string, start, end time.Time) (int64, error) {
	var amount int64
	err := tx.DB.QueryRow(ctx, `SELECT coalesce(-sum(amount_micros),0) FROM ai_credit_transactions WHERE organization_id=$1 AND mode=$2 AND kind='usage' AND recorded_at >= $3 AND recorded_at < $4`, tx.Organization, mode, start, end).Scan(&amount)
	return amount, pgcore.MapError(ctx, err)
}

func BillingCreditTransactions(ctx context.Context, tx pgcore.Transaction, mode string, after int64, limit int) ([]billingstore.CreditTransaction, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.BillingCreditTransactions(ctx, pgquery.BillingCreditTransactionsParams{OrganizationID: tx.Organization, Mode: mode, AfterID: after, PageSize: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]billingstore.CreditTransaction, len(rows))
	for i, row := range rows {
		result[i] = creditTransaction(row.OrganizationID, row.ID, row.Mode, row.Source, row.AmountMicros, row.IncludedAmountMicros, row.Kind, row.Actor, row.RecordedAt, row.BindingID, row.CustomerOwned, row.ObjectKey, row.Sha256, row.CompressedBytes, row.ContentBytes, row.Codec, row.FormatVersion, row.ReferenceKind, row.Retention)
	}
	return result, nil
}

func BillingRecentCreditTransactions(ctx context.Context, tx pgcore.Transaction, mode string, limit int) ([]billingstore.CreditTransaction, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.Queries.BillingRecentCreditTransactions(ctx, pgquery.BillingRecentCreditTransactionsParams{OrganizationID: tx.Organization, Mode: mode, Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]billingstore.CreditTransaction, len(rows))
	for i, row := range rows {
		result[i] = creditTransaction(row.OrganizationID, row.ID, row.Mode, row.Source, row.AmountMicros, row.IncludedAmountMicros, row.Kind, row.Actor, row.RecordedAt, row.BindingID, row.CustomerOwned, row.ObjectKey, row.Sha256, row.CompressedBytes, row.ContentBytes, row.Codec, row.FormatVersion, row.ReferenceKind, row.Retention)
	}
	return result, nil
}

func BillingCreditHistory(ctx context.Context, tx pgcore.Transaction, mode string, snapshot, from, to, beforeAt, beforeID int64, limit int) (int64, int64, []billingstore.CreditHistoryEntry, error) {
	if err := checkPage(limit); err != nil {
		return snapshot, 0, nil, err
	}
	if snapshot == 0 {
		if err := tx.DB.QueryRow(ctx, `SELECT coalesce(max(id),0) FROM ai_credit_transactions WHERE organization_id=$1 AND mode=$2`, tx.Organization, mode).Scan(&snapshot); err != nil {
			return 0, 0, nil, pgcore.MapError(ctx, err)
		}
	}
	var total int64
	if err := tx.DB.QueryRow(ctx, `SELECT count(*) FROM (
 SELECT CASE WHEN kind='usage' THEN date_trunc('day',recorded_at AT TIME ZONE 'UTC')::text ELSE 'id:'||id::text END AS group_key,kind
 FROM ai_credit_transactions WHERE organization_id=$1 AND mode=$2 AND id<=$3 AND recorded_at >= to_timestamp($4::double precision/1000000) AND recorded_at < to_timestamp($5::double precision/1000000)
 GROUP BY group_key,kind
) grouped`, tx.Organization, mode, snapshot, from, to).Scan(&total); err != nil {
		return snapshot, 0, nil, pgcore.MapError(ctx, err)
	}
	query := `WITH grouped AS (
 SELECT max(id) AS row_id,max(source) AS source,sum(amount_micros) AS amount,sum(included_amount_micros) AS included,kind,max(actor) AS actor,max(recorded_at) AS recorded_at,CASE WHEN kind='usage' THEN count(*) ELSE 0 END AS turns
 FROM ai_credit_transactions
 WHERE organization_id=$1 AND mode=$2 AND id<=$3 AND recorded_at >= to_timestamp($4::double precision/1000000) AND recorded_at < to_timestamp($5::double precision/1000000)
 GROUP BY CASE WHEN kind='usage' THEN date_trunc('day',recorded_at AT TIME ZONE 'UTC')::text ELSE 'id:'||id::text END,kind
)
	SELECT g.row_id,g.amount,g.included,g.kind,g.actor,r.binding_id,r.customer_owned,r.object_key,r.sha256,r.compressed_bytes,r.content_bytes,r.codec,r.format_version,r.kind,r.retention,g.recorded_at,g.turns FROM grouped g
	LEFT JOIN ai_credit_reason_references r ON r.organization_id=$1 AND r.mode=$2 AND r.source=g.source
	WHERE g.recorded_at < to_timestamp($6::double precision/1000000) OR (g.recorded_at = to_timestamp($6::double precision/1000000) AND g.row_id < $7)
	ORDER BY g.recorded_at DESC,g.row_id DESC LIMIT $8`
	rows, err := tx.DB.Query(ctx, query, tx.Organization, mode, snapshot, from, to, beforeAt, beforeID, limit)
	if err != nil {
		return snapshot, total, nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]billingstore.CreditHistoryEntry, 0, limit)
	for rows.Next() {
		var row billingstore.CreditHistoryEntry
		var bindingID, objectKey, digest, codec, referenceKind, retention pgtype.Text
		var customerOwned pgtype.Bool
		var compressed, content pgtype.Int8
		var version pgtype.Int4
		if err := rows.Scan(&row.ID, &row.AmountMicros, &row.IncludedAmountMicros, &row.Kind, &row.Actor, &bindingID, &customerOwned, &objectKey, &digest, &compressed, &content, &codec, &version, &referenceKind, &retention, &row.RecordedAt, &row.Turns); err != nil {
			return snapshot, total, nil, pgcore.MapError(ctx, err)
		}
		var bindingValue, keyValue, digestValue, codecValue, kindValue, retentionValue *string
		if bindingID.Valid {
			bindingValue = &bindingID.String
		}
		if objectKey.Valid {
			keyValue = &objectKey.String
		}
		if digest.Valid {
			digestValue = &digest.String
		}
		if codec.Valid {
			codecValue = &codec.String
		}
		if referenceKind.Valid {
			kindValue = &referenceKind.String
		}
		if retention.Valid {
			retentionValue = &retention.String
		}
		row.ReasonReference = creditReference(bindingValue, customerOwned, keyValue, digestValue, compressed, content, codecValue, version, kindValue, retentionValue)
		result = append(result, row)
	}
	return snapshot, total, result, pgcore.MapError(ctx, rows.Err())
}

func BillingCreditPeriod(ctx context.Context, tx pgcore.Transaction, mode string, start, end time.Time) (billingstore.CreditPeriod, error) {
	row, err := tx.Queries.BillingCreditPeriod(ctx, pgquery.BillingCreditPeriodParams{OrganizationID: tx.Organization, Mode: mode, PeriodStart: start, PeriodEnd: end})
	return billingstore.CreditPeriod{OrganizationID: row.OrganizationID, Mode: row.Mode, StartsAt: row.PeriodStart, EndsAt: row.PeriodEnd, AllowanceMicros: row.AllowanceMicros, UsedMicros: row.UsedMicros}, pgcore.MapError(ctx, err)
}

func SpendBillingIncludedCredit(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditPeriod, amount int64) (int64, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return 0, err
	}
	if amount < 0 {
		return 0, billingstore.ErrInvalidAmount
	}
	if err := tx.Queries.EnsureBillingCreditPeriod(ctx, pgquery.EnsureBillingCreditPeriodParams{OrganizationID: tx.Organization, Mode: row.Mode, PeriodStart: row.StartsAt, PeriodEnd: row.EndsAt, AllowanceMicros: row.AllowanceMicros}); err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	current, err := tx.Queries.LockBillingCreditPeriod(ctx, pgquery.LockBillingCreditPeriodParams{OrganizationID: tx.Organization, Mode: row.Mode, PeriodStart: row.StartsAt, PeriodEnd: row.EndsAt})
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	used := min(amount, max(0, current.AllowanceMicros-current.UsedMicros))
	err = tx.Queries.SpendBillingCreditPeriod(ctx, pgquery.SpendBillingCreditPeriodParams{OrganizationID: tx.Organization, Mode: row.Mode, PeriodStart: row.StartsAt, PeriodEnd: row.EndsAt, UsedMicros: used})
	return used, pgcore.MapError(ctx, err)
}

func BillingCreditExport(ctx context.Context, tx pgcore.Transaction, mode string, snapshot, from, to int64, beforeAt time.Time, beforeID int64, limit int) (int64, []billingstore.CreditExportEntry, error) {
	if err := checkPage(limit); err != nil {
		return snapshot, nil, err
	}
	if snapshot == 0 {
		if err := tx.DB.QueryRow(ctx, `SELECT coalesce(max(id),0) FROM ai_credit_transactions WHERE organization_id=$1 AND mode=$2`, tx.Organization, mode).Scan(&snapshot); err != nil {
			return 0, nil, pgcore.MapError(ctx, err)
		}
	}
	rows, err := tx.DB.Query(ctx, `SELECT t.id,t.recorded_at,t.kind,
 CASE WHEN t.kind='usage' THEN substr(t.source,7) ELSE '' END,
 CASE WHEN t.kind='usage' THEN u.input+u.output ELSE NULL END,t.amount_micros,t.included_amount_micros
 FROM ai_credit_transactions t LEFT JOIN conversation_usage u ON t.kind='usage' AND left(t.source,6)='usage:' AND u.organization_id=t.organization_id AND u.turn_id=substr(t.source,7)
 WHERE t.organization_id=$1 AND t.mode=$2 AND t.id<=$3
 AND t.recorded_at >= $4 AND t.recorded_at < $5
 AND (t.recorded_at,t.id)<($6,$7) ORDER BY t.recorded_at DESC,t.id DESC LIMIT $8`, tx.Organization, mode, snapshot, time.UnixMicro(from), time.UnixMicro(to), beforeAt, beforeID, limit)
	if err != nil {
		return snapshot, nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]billingstore.CreditExportEntry, 0, limit)
	for rows.Next() {
		var row billingstore.CreditExportEntry
		if err := rows.Scan(&row.ID, &row.RecordedAt, &row.Kind, &row.TurnID, &row.Tokens, &row.AmountMicros, &row.IncludedAmountMicros); err != nil {
			return snapshot, nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	return snapshot, result, pgcore.MapError(ctx, rows.Err())
}
