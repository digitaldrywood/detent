package billingrecords

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/billing"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
)

func BillingCreditPurchase(ctx context.Context, tx pgcore.Transaction, key string) (billingstore.CreditPurchase, error) {
	row, err := tx.Queries.BillingCreditPurchase(ctx, pgquery.BillingCreditPurchaseParams{OrganizationID: tx.Organization, PurchaseKey: key})
	result := billingstore.CreditPurchase{OrganizationID: row.OrganizationID, Key: row.PurchaseKey, Mode: row.Mode, PriceID: row.PriceID, USDCents: row.UsdCents, Automatic: row.Automatic, PaymentMethod: row.PaymentMethod, State: row.State, PaymentID: row.PaymentID, CreatedAt: row.CreatedAt, Session: billing.Session{ID: row.SessionID, URL: row.SessionUrl}, ReversedMicros: row.ReversedMicros}
	if row.SessionExpiresAt != nil {
		result.Session.ExpiresAt = *row.SessionExpiresAt
	}
	if row.PurchaseSeq.Valid {
		v := row.PurchaseSeq.Int64
		result.PurchaseSeq = &v
	}
	if row.BalanceAfterMicros.Valid {
		v := row.BalanceAfterMicros.Int64
		result.BalanceAfterMicros = &v
	}
	if row.DebitedAtCreditMicros.Valid {
		v := row.DebitedAtCreditMicros.Int64
		result.DebitedAtCreditMicros = &v
	}
	if row.ReversedAtCreditMicros.Valid {
		v := row.ReversedAtCreditMicros.Int64
		result.ReversedAtCreditMicros = &v
	}
	return result, pgcore.MapError(ctx, err)
}

const creditReversalTreeMaxIndex int64 = 1 << 30

func creditReversalPrefixIndices(purchaseSeq int64) ([]int64, error) {
	if purchaseSeq <= 0 || purchaseSeq > creditReversalTreeMaxIndex {
		return nil, billingstore.ErrInvalidAmount
	}
	indices := make([]int64, 0, 30)
	for idx := purchaseSeq - 1; idx > 0; idx -= idx & -idx {
		indices = append(indices, idx)
	}
	return indices, nil
}

func creditReversalUpdateIndices(purchaseSeq int64) ([]int64, error) {
	if purchaseSeq <= 0 || purchaseSeq > creditReversalTreeMaxIndex {
		return nil, billingstore.ErrInvalidAmount
	}
	indices := make([]int64, 0, 31)
	for idx := purchaseSeq; idx <= creditReversalTreeMaxIndex; idx += idx & -idx {
		indices = append(indices, idx)
	}
	return indices, nil
}

func BillingCreditEarlierReversedMicros(ctx context.Context, tx pgcore.Transaction, mode string, purchaseSeq int64) (int64, error) {
	indices, err := creditReversalPrefixIndices(purchaseSeq)
	if err != nil {
		return 0, err
	}
	if len(indices) == 0 {
		return 0, nil
	}
	total, err := tx.Queries.BillingCreditReversalNodeSum(ctx, pgquery.BillingCreditReversalNodeSumParams{
		OrganizationID: tx.Organization,
		Mode:           mode,
		NodeIndices:    indices,
	})
	return total, pgcore.MapError(ctx, err)
}

func BillingPendingCreditPurchase(ctx context.Context, tx pgcore.Transaction, mode string, automatic bool) (billingstore.CreditPurchase, error) {
	row := tx.DB.QueryRow(ctx, `SELECT organization_id,purchase_key,mode,price_id,usd_cents,automatic,payment_method,state,payment_id,session_id,session_url,session_expires_at,created_at FROM ai_credit_purchases WHERE organization_id=$1 AND mode=$2 AND automatic=$3 AND state='pending' ORDER BY created_at LIMIT 1`, tx.Organization, mode, automatic)
	var result billingstore.CreditPurchase
	var sessionExpires *time.Time
	err := row.Scan(&result.OrganizationID, &result.Key, &result.Mode, &result.PriceID, &result.USDCents, &result.Automatic, &result.PaymentMethod, &result.State, &result.PaymentID, &result.Session.ID, &result.Session.URL, &sessionExpires, &result.CreatedAt)
	if sessionExpires != nil {
		result.Session.ExpiresAt = *sessionExpires
	}
	return result, pgcore.MapError(ctx, err)
}

func CreateBillingCreditPurchase(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditPurchase) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO ai_credit_purchases(organization_id,purchase_key,mode,price_id,usd_cents,automatic,payment_method,state,payment_id,session_id,session_url,session_expires_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT(organization_id,purchase_key) DO NOTHING`, tx.Organization, row.Key, row.Mode, row.PriceID, row.USDCents, row.Automatic, row.PaymentMethod, row.State, row.PaymentID, row.Session.ID, row.Session.URL, optionalTime(row.Session.ExpiresAt), row.CreatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	stored, err := BillingCreditPurchase(ctx, tx, row.Key)
	if err != nil {
		return err
	}
	if stored.Mode != row.Mode || stored.PriceID != row.PriceID || stored.USDCents != row.USDCents || stored.Automatic != row.Automatic {
		return errors.Join(corestore.ErrUniqueViolation, errors.New("credit purchase key has conflicting terms"))
	}
	return nil
}

func SetBillingCreditPurchaseSession(ctx context.Context, tx pgcore.Transaction, key string, session billing.Session) (billing.Session, error) {
	n, err := tx.Queries.SetBillingCreditPurchaseSession(ctx, pgquery.SetBillingCreditPurchaseSessionParams{OrganizationID: tx.Organization, PurchaseKey: key, SessionID: session.ID, SessionUrl: session.URL, SessionExpiresAt: optionalTime(session.ExpiresAt)})
	if err != nil {
		return billing.Session{}, pgcore.MapError(ctx, err)
	}
	if n == 1 {
		return session, nil
	}
	stored, err := BillingCreditPurchase(ctx, tx, key)
	if err != nil {
		return billing.Session{}, err
	}
	if stored.Session.URL != "" {
		return stored.Session, nil
	}
	if stored.State != "pending" {
		return session, nil
	}
	return billing.Session{}, corestore.ErrRevisionConflict
}

func MarkBillingCreditPurchasePaid(ctx context.Context, tx pgcore.Transaction, key, paymentID string, purchaseSeq, balanceAfterMicros, debitedAtCreditMicros, reversedAtCreditMicros int64) error {
	if purchaseSeq <= 0 || purchaseSeq > creditReversalTreeMaxIndex || debitedAtCreditMicros < 0 || reversedAtCreditMicros < 0 {
		return billingstore.ErrInvalidAmount
	}
	n, err := tx.Queries.MarkBillingCreditPurchasePaid(ctx, pgquery.MarkBillingCreditPurchasePaidParams{
		OrganizationID:         tx.Organization,
		PurchaseKey:            key,
		PaymentID:              paymentID,
		PurchaseSeq:            pgtype.Int8{Int64: purchaseSeq, Valid: true},
		BalanceAfterMicros:     pgtype.Int8{Int64: balanceAfterMicros, Valid: true},
		DebitedAtCreditMicros:  pgtype.Int8{Int64: debitedAtCreditMicros, Valid: true},
		ReversedAtCreditMicros: pgtype.Int8{Int64: reversedAtCreditMicros, Valid: true},
	})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if n == 1 {
		return nil
	}
	stored, err := BillingCreditPurchase(ctx, tx, key)
	if err != nil {
		return err
	}
	if stored.State == "paid" && stored.PaymentID == paymentID {
		return nil
	}
	return corestore.ErrRevisionConflict
}

func AddBillingCreditPurchaseReversed(ctx context.Context, tx pgcore.Transaction, key string, reversedMicros int64) error {
	if reversedMicros < 0 {
		return billingstore.ErrInvalidAmount
	}
	row, err := tx.Queries.AddBillingCreditPurchaseReversed(ctx, pgquery.AddBillingCreditPurchaseReversedParams{
		OrganizationID: tx.Organization,
		PurchaseKey:    key,
		ReversedMicros: reversedMicros,
	})
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	if reversedMicros == 0 || !row.PurchaseSeq.Valid {
		return nil
	}
	indices, err := creditReversalUpdateIndices(row.PurchaseSeq.Int64)
	if err != nil {
		return err
	}
	err = tx.Queries.AddBillingCreditReversalNodes(ctx, pgquery.AddBillingCreditReversalNodesParams{
		OrganizationID: tx.Organization,
		Mode:           row.Mode,
		ReversedMicros: reversedMicros,
		NodeIndices:    indices,
	})
	return pgcore.MapError(ctx, err)
}

func MarkBillingCreditPurchaseFailed(ctx context.Context, tx pgcore.Transaction, key string) (bool, error) {
	n, err := tx.Queries.MarkBillingCreditPurchaseFailed(ctx, pgquery.MarkBillingCreditPurchaseFailedParams{OrganizationID: tx.Organization, PurchaseKey: key})
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	if n == 1 {
		return true, nil
	}
	stored, err := BillingCreditPurchase(ctx, tx, key)
	if err != nil {
		return false, err
	}
	if stored.State == "paid" || stored.State == "failed" {
		return false, nil
	}
	return false, corestore.ErrRevisionConflict
}

func BillingUsage(ctx context.Context, tx pgcore.Transaction, start time.Time, metric string) (int64, error) {
	amount, err := tx.Queries.BillingUsage(ctx, pgquery.BillingUsageParams{OrganizationID: tx.Organization, WindowStart: start, Metric: metric})
	return amount, pgcore.MapError(ctx, err)
}

func BillingUsages(ctx context.Context, tx pgcore.Transaction, start time.Time, limit int) ([]billingstore.Usage, error) {
	rows, err := tx.Queries.BillingUsages(ctx, pgquery.BillingUsagesParams{OrganizationID: tx.Organization, WindowStart: start.UTC(), Limit: int32(limit)})
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	result := make([]billingstore.Usage, 0, len(rows))
	for _, row := range rows {
		result = append(result, billingstore.Usage{OrganizationID: row.OrganizationID, WindowStart: row.WindowStart, Metric: row.Metric, Amount: row.Amount})
	}
	return result, nil
}

func AddBillingUsage(ctx context.Context, tx pgcore.Transaction, row billingstore.Usage) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	if row.Amount < 0 {
		return billingstore.ErrInvalidAmount
	}
	err := tx.Queries.AddBillingUsage(ctx, pgquery.AddBillingUsageParams{OrganizationID: tx.Organization, WindowStart: row.WindowStart, Metric: row.Metric, Amount: row.Amount})
	return pgcore.MapError(ctx, err)
}
