package runnerevents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/mutation"
)

const costPeriodLayout = "2006-01-02T15:04:05.000000000Z"

func costIdentity(values ...string) string {
	var raw []byte
	for _, value := range values {
		raw = strconv.AppendInt(raw, int64(len(value)), 10)
		raw = append(raw, ':')
		raw = append(raw, value...)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func (f *Session) RecordBillingCosts(ctx context.Context, records []billingstore.CostObservation) ([]bool, error) {
	if len(records) < 1 || len(records) > 128 {
		return nil, billingstore.ErrInvalidUsage
	}
	org := f.host.Organization()
	batch := new(pgx.Batch)
	keys := make([]string, 0, len(records)*2)
	for _, record := range records {
		if err := f.host.ValidateBillingCost(record); err != nil {
			return nil, err
		}
		o := record.Observation
		key := costIdentity(o.Provider, o.ProviderAccount, o.SourceID, o.From.UTC().Format(costPeriodLayout), o.To.UTC().Format(costPeriodLayout))
		keys = append(keys, costIdentity(string(org), "source", key), costIdentity(string(org), "resource", o.Provider, o.ProviderAccount, o.ResourceID, o.Bucket, o.Metric))
		for _, prior := range records {
			p := prior.Observation
			other := costIdentity(p.Provider, p.ProviderAccount, p.SourceID, p.From.UTC().Format(costPeriodLayout), p.To.UTC().Format(costPeriodLayout))
			if key != other && o.Provider == p.Provider && o.ProviderAccount == p.ProviderAccount && o.ResourceID == p.ResourceID && o.Bucket == p.Bucket && o.Metric == p.Metric && !o.Voided && !p.Voided && o.From.Before(p.To) && p.From.Before(o.To) {
				return nil, mutation.ErrConflict
			}
		}
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		batch.Queue(`SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key)
	}
	states := map[string]*CostState{}
	for _, record := range records {
		o := record.Observation
		key := costIdentity(o.Provider, o.ProviderAccount, o.SourceID, o.From.UTC().Format(costPeriodLayout), o.To.UTC().Format(costPeriodLayout))
		state := new(CostState)
		states[key] = state
		batch.Queue(`SELECT revision,payload_hash,attribution_hash,amount_micros,voided FROM cost_sources WHERE organization_id=$1 AND source_key=$2 FOR UPDATE`, org, key).Query(func(rows pgx.Rows) error {
			if rows.Next() {
				state.Found = true
				if err := rows.Scan(&state.Revision, &state.Hash, &state.Attribution, &state.Amount, &state.Voided); err != nil {
					return err
				}
			}
			return rows.Err()
		})
		batch.Queue(`SELECT EXISTS(SELECT 1 FROM cost_sources WHERE organization_id=$1 AND provider=$2 AND provider_account=$3 AND resource_id=$4 AND bucket=$5 AND metric=$6 AND NOT voided AND source_key<>$7 AND period_start<$8 AND period_end>$9)`, org, o.Provider, o.ProviderAccount, o.ResourceID, o.Bucket, o.Metric, key, o.To.UTC().Format(costPeriodLayout), o.From.UTC().Format(costPeriodLayout)).QueryRow(func(row pgx.Row) error { return row.Scan(&state.Overlap) })
	}
	db, ok := f.host.DB().(pgcore.TimedQueries)
	if !ok {
		return nil, corestore.ErrInvalidPage
	}
	executor, ok := db.DBTX.(interface {
		SendBatch(context.Context, *pgx.Batch) pgx.BatchResults
	})
	if !ok {
		return nil, corestore.ErrInvalidPage
	}
	started := time.Now()
	err := executor.SendBatch(ctx, batch).Close()
	for _, query := range batch.QueuedQueries {
		pgcore.ObserveStatement(ctx, started, query.SQL)
	}
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	return f.host.QueueRecordBillingCosts(ctx, f.pending, records, states)
}

func (f *Session) RefreshReportUsage(ctx context.Context, records []billingstore.CostObservation) error {
	return f.host.QueueRefreshReportUsage(ctx, f.pending, records)
}

func (f *Session) RecordAttemptUsage(ctx context.Context, report reportstore.AttemptUsage) error {
	if report.OrganizationID != f.host.Organization() || report.ProjectID != f.command.Project || report.WorkItemID != f.command.WorkItem || report.LeaseID != f.command.LeaseID {
		return corestore.ErrTenantMismatch
	}
	return f.host.QueueRecordAttemptUsage(ctx, f.pending, report)
}
