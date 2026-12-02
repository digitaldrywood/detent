package billingrecords

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
)

func BillingPrice(ctx context.Context, tx pgcore.Transaction, priceID string) (billingstore.Price, error) {
	var row billingstore.Price
	row.OrganizationID = tx.Organization
	err := tx.DB.QueryRow(ctx, `SELECT price_id,plan_id,plan_version FROM hosted_billing_prices WHERE organization_id=$1 AND price_id=$2`, tx.Organization, priceID).Scan(&row.PriceID, &row.Plan.ID, &row.Plan.Version)
	return row, pgcore.MapError(ctx, err)
}

func CreateBillingPrice(ctx context.Context, tx pgcore.Transaction, row billingstore.Price) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_billing_prices(organization_id,price_id,plan_id,plan_version) VALUES($1,$2,$3,$4)`, tx.Organization, row.PriceID, row.Plan.ID, row.Plan.Version)
	return pgcore.MapError(ctx, err)
}

func CreditPack(ctx context.Context, tx pgcore.Transaction, priceID, mode string) (billingstore.CreditPack, error) {
	var row billingstore.CreditPack
	row.OrganizationID = tx.Organization
	err := tx.DB.QueryRow(ctx, `SELECT price_id,mode,usd_cents FROM ai_credit_packs WHERE organization_id=$1 AND price_id=$2 AND mode=$3`, tx.Organization, priceID, mode).Scan(&row.PriceID, &row.Mode, &row.USDCents)
	return row, pgcore.MapError(ctx, err)
}

func CreateCreditPack(ctx context.Context, tx pgcore.Transaction, row billingstore.CreditPack) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO ai_credit_packs(organization_id,price_id,mode,usd_cents) VALUES($1,$2,$3,$4)`, tx.Organization, row.PriceID, row.Mode, row.USDCents)
	return pgcore.MapError(ctx, err)
}

func BillingCustomerIntent(ctx context.Context, tx pgcore.Transaction) (billingstore.CustomerIntent, error) {
	var row billingstore.CustomerIntent
	row.OrganizationID = tx.Organization
	err := tx.DB.QueryRow(ctx, `SELECT account_id,mode,idempotency_key,state,customer_id,created_at,updated_at FROM hosted_billing_customer_intents WHERE organization_id=$1`, tx.Organization).Scan(&row.AccountID, &row.Mode, &row.IdempotencyKey, &row.State, &row.CustomerID, &row.CreatedAt, &row.UpdatedAt)
	return row, pgcore.MapError(ctx, err)
}

func CreateBillingCustomerIntent(ctx context.Context, tx pgcore.Transaction, row billingstore.CustomerIntent) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_billing_customer_intents(organization_id,account_id,mode,idempotency_key,state,customer_id,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT(organization_id) DO NOTHING`, tx.Organization, row.AccountID, row.Mode, row.IdempotencyKey, row.State, row.CustomerID, row.CreatedAt, row.UpdatedAt)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	stored, err := BillingCustomerIntent(ctx, tx)
	if err != nil {
		return err
	}
	if stored.AccountID != row.AccountID || stored.Mode != row.Mode || stored.IdempotencyKey != row.IdempotencyKey {
		return corestore.ErrRevisionConflict
	}
	return nil
}

func SetBillingCustomerIntent(ctx context.Context, tx pgcore.Transaction, row billingstore.CustomerIntent) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_billing_customer_intents SET state=$1,customer_id=$2,updated_at=$3 WHERE organization_id=$4 AND account_id=$5 AND mode=$6 AND idempotency_key=$7`, row.State, row.CustomerID, row.UpdatedAt, tx.Organization, row.AccountID, row.Mode, row.IdempotencyKey)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	return pgcore.Affected(ctx, count, err)
}

func DeleteBillingCustomerIntent(ctx context.Context, tx pgcore.Transaction, mode string) error {
	_, err := tx.DB.Exec(ctx, `DELETE FROM hosted_billing_customer_intents WHERE organization_id=$1 AND mode=$2`, tx.Organization, mode)
	return pgcore.MapError(ctx, err)
}

func BillingEvents(ctx context.Context, tx pgcore.Transaction, after, through int64, limit int) ([]billingstore.Event, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	return billingEvents(ctx, tx, limit, `SELECT sequence,event_id,event_type,received_at,processed_at,credit_processed FROM hosted_billing_events WHERE organization_id=$1 AND sequence>$2 AND sequence<=$3 AND (processed_at IS NULL OR NOT credit_processed) ORDER BY sequence LIMIT $4`, tx.Organization, after, through, limit)
}

func PendingBillingEvents(ctx context.Context, tx pgcore.Transaction, limit int) ([]billingstore.Event, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	return billingEvents(ctx, tx, limit, `SELECT sequence,event_id,event_type,received_at,processed_at,credit_processed FROM hosted_billing_events WHERE organization_id=$1 AND NOT credit_processed ORDER BY sequence LIMIT $2`, tx.Organization, limit)
}

func UnprocessedBillingEvents(ctx context.Context, tx pgcore.Transaction, limit int) ([]billingstore.Event, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	return billingEvents(ctx, tx, limit, `SELECT sequence,event_id,event_type,received_at,processed_at,credit_processed FROM hosted_billing_events WHERE organization_id=$1 AND processed_at IS NULL ORDER BY sequence LIMIT $2`, tx.Organization, limit)
}

func billingEvents(ctx context.Context, tx pgcore.Transaction, limit int, query string, args ...any) ([]billingstore.Event, error) {
	rows, err := tx.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]billingstore.Event, 0, limit)
	for rows.Next() {
		var row billingstore.Event
		var processed pgtype.Timestamptz
		row.OrganizationID = tx.Organization
		if err := rows.Scan(&row.Sequence, &row.ID, &row.Type, &row.ReceivedAt, &processed, &row.CreditProcessed); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		if processed.Valid {
			row.ProcessedAt = &processed.Time
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func BillingEvent(ctx context.Context, tx pgcore.Transaction, eventID string) (billingstore.Event, error) {
	var row billingstore.Event
	var processed pgtype.Timestamptz
	row.OrganizationID = tx.Organization
	err := tx.DB.QueryRow(ctx, `SELECT sequence,event_id,event_type,received_at,processed_at,credit_processed FROM hosted_billing_events WHERE organization_id=$1 AND event_id=$2`, tx.Organization, eventID).Scan(&row.Sequence, &row.ID, &row.Type, &row.ReceivedAt, &processed, &row.CreditProcessed)
	if processed.Valid {
		row.ProcessedAt = &processed.Time
	}
	return row, pgcore.MapError(ctx, err)
}

func CreateBillingEvent(ctx context.Context, tx pgcore.Transaction, row billingstore.Event) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	result, err := tx.DB.Exec(ctx, `INSERT INTO hosted_billing_events(organization_id,event_id,event_type,received_at,credit_processed) VALUES($1,$2,$3,$4,$5) ON CONFLICT(organization_id,event_id) DO NOTHING`, tx.Organization, row.ID, row.Type, row.ReceivedAt, row.CreditProcessed)
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	return count == 1, pgcore.MapError(ctx, err)
}

func SetBillingEventProcessed(ctx context.Context, tx pgcore.Transaction, eventID string, at time.Time) error {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_billing_events SET processed_at=$1 WHERE organization_id=$2 AND event_id=$3 AND processed_at IS NULL`, at, tx.Organization, eventID)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count == 0 {
		var exists bool
		err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hosted_billing_events WHERE organization_id=$1 AND event_id=$2 AND processed_at IS NOT NULL)`, tx.Organization, eventID).Scan(&exists)
		if err == nil && !exists {
			return pgx.ErrNoRows
		}
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func SetBillingEventCreditProcessed(ctx context.Context, tx pgcore.Transaction, eventID string) error {
	result, err := tx.DB.Exec(ctx, `UPDATE hosted_billing_events SET credit_processed=true WHERE organization_id=$1 AND event_id=$2 AND NOT credit_processed`, tx.Organization, eventID)
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count == 0 {
		var exists bool
		err = tx.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM hosted_billing_events WHERE organization_id=$1 AND event_id=$2 AND credit_processed)`, tx.Organization, eventID).Scan(&exists)
		if err == nil && !exists {
			return pgx.ErrNoRows
		}
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return nil
}

func BillingPlanAudit(ctx context.Context, tx pgcore.Transaction, commandID string) (billingstore.PlanAudit, error) {
	var row billingstore.PlanAudit
	row.OrganizationID = tx.Organization
	err := tx.DB.QueryRow(ctx, `SELECT id,command_id,request_hash,actor_id,action,recorded_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention FROM hosted_plan_audit WHERE organization_id=$1 AND command_id=$2`, tx.Organization, commandID).Scan(&row.ID, &row.CommandID, &row.RequestHash, &row.ActorID, &row.Action, &row.RecordedAt, &row.Reference.BindingID, &row.Reference.CustomerOwned, &row.Reference.Key, &row.Reference.SHA256, &row.Reference.CompressedBytes, &row.Reference.ContentBytes, &row.Reference.Codec, &row.Reference.FormatVersion, &row.Reference.Kind, &row.Reference.Retention)
	return row, pgcore.MapError(ctx, err)
}

func BillingPlanAudits(ctx context.Context, tx pgcore.Transaction, after int64, limit int) ([]billingstore.PlanAudit, error) {
	return billingPlanAudits(ctx, tx, "", after, limit)
}

func BillingPlanGrantAudits(ctx context.Context, tx pgcore.Transaction, after int64, limit int) ([]billingstore.PlanAudit, error) {
	return billingPlanAudits(ctx, tx, "grant", after, limit)
}

func billingPlanAudits(ctx context.Context, tx pgcore.Transaction, action string, after int64, limit int) ([]billingstore.PlanAudit, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT id,command_id,request_hash,actor_id,action,recorded_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention FROM hosted_plan_audit WHERE organization_id=$1 AND id>$2 AND ($4='' OR action=$4) ORDER BY id LIMIT $3`, tx.Organization, after, limit, action)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]billingstore.PlanAudit, 0, limit)
	for rows.Next() {
		var row billingstore.PlanAudit
		row.OrganizationID = tx.Organization
		if err := rows.Scan(&row.ID, &row.CommandID, &row.RequestHash, &row.ActorID, &row.Action, &row.RecordedAt, &row.Reference.BindingID, &row.Reference.CustomerOwned, &row.Reference.Key, &row.Reference.SHA256, &row.Reference.CompressedBytes, &row.Reference.ContentBytes, &row.Reference.Codec, &row.Reference.FormatVersion, &row.Reference.Kind, &row.Reference.Retention); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func CreateBillingPlanAudit(ctx context.Context, tx pgcore.Transaction, row billingstore.PlanAudit) (bool, error) {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return false, err
	}
	result, err := tx.DB.Exec(ctx, `INSERT INTO hosted_plan_audit(organization_id,command_id,request_hash,actor_id,action,recorded_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT(organization_id,command_id) DO NOTHING`, tx.Organization, row.CommandID, row.RequestHash, row.ActorID, row.Action, row.RecordedAt, row.Reference.BindingID, row.Reference.CustomerOwned, row.Reference.Key, row.Reference.SHA256, row.Reference.CompressedBytes, row.Reference.ContentBytes, row.Reference.Codec, row.Reference.FormatVersion, row.Reference.Kind, row.Reference.Retention)
	if err != nil {
		return false, pgcore.MapError(ctx, err)
	}
	count := result.RowsAffected()
	if count != 0 {
		return count == 1, pgcore.MapError(ctx, err)
	}
	previous, err := BillingPlanAudit(ctx, tx, row.CommandID)
	if err != nil {
		return false, err
	}
	if previous.RequestHash != row.RequestHash || previous.ActorID != row.ActorID || previous.Action != row.Action || previous.Reference != row.Reference {
		return false, corestore.ErrRevisionConflict
	}
	return false, nil
}

func CreateBillingAudit(ctx context.Context, tx pgcore.Transaction, row billingstore.Audit) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_billing_audit(organization_id,actor_id,action,recorded_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, tx.Organization, row.ActorID, row.Action, row.RecordedAt, row.Reference.BindingID, row.Reference.CustomerOwned, row.Reference.Key, row.Reference.SHA256, row.Reference.CompressedBytes, row.Reference.ContentBytes, row.Reference.Codec, row.Reference.FormatVersion, row.Reference.Kind, row.Reference.Retention)
	return pgcore.MapError(ctx, err)
}

func BillingAudits(ctx context.Context, tx pgcore.Transaction, after int64, limit int) ([]billingstore.Audit, error) {
	if err := checkPage(limit); err != nil {
		return nil, err
	}
	rows, err := tx.DB.Query(ctx, `SELECT id,actor_id,action,recorded_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention FROM hosted_billing_audit WHERE organization_id=$1 AND id<$2 ORDER BY id DESC LIMIT $3`, tx.Organization, after, limit)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	result := make([]billingstore.Audit, 0, limit)
	for rows.Next() {
		var row billingstore.Audit
		row.OrganizationID = tx.Organization
		if err := rows.Scan(&row.ID, &row.ActorID, &row.Action, &row.RecordedAt, &row.Reference.BindingID, &row.Reference.CustomerOwned, &row.Reference.Key, &row.Reference.SHA256, &row.Reference.CompressedBytes, &row.Reference.ContentBytes, &row.Reference.Codec, &row.Reference.FormatVersion, &row.Reference.Kind, &row.Reference.Retention); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		result = append(result, row)
	}
	return result, pgcore.MapError(ctx, rows.Err())
}

func CreateRetiredBillingAccount(ctx context.Context, tx pgcore.Transaction, row billingstore.RetiredAccount) error {
	if err := tx.CheckOrganization(row.OrganizationID); err != nil {
		return err
	}
	_, err := tx.DB.Exec(ctx, `INSERT INTO hosted_billing_retired(organization_id,account_id,customer_id,mode,retired_at,binding_id,customer_owned,object_key,sha256,compressed_bytes,content_bytes,codec,format_version,kind,retention) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, tx.Organization, row.AccountID, row.CustomerID, row.Mode, row.RetiredAt, row.Reference.BindingID, row.Reference.CustomerOwned, row.Reference.Key, row.Reference.SHA256, row.Reference.CompressedBytes, row.Reference.ContentBytes, row.Reference.Codec, row.Reference.FormatVersion, row.Reference.Kind, row.Reference.Retention)
	return pgcore.MapError(ctx, err)
}
