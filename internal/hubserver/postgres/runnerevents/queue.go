package runnerevents

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
)

type Queue struct{ Batch *pgx.Batch }
type queueRow struct{ query *pgx.QueuedQuery }

func (q Queue) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return queueRow{q.Batch.Queue(sql, args...)}
}

func (r queueRow) Scan(dest ...any) error {
	r.query.QueryRow(func(row pgx.Row) error { return row.Scan(dest...) })
	return nil
}

func (q Queue) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.Batch.Queue(sql, args...)
	return pgconn.NewCommandTag(""), nil
}

func (q Queue) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, corestore.ErrInvalidPage
}

type AffectedQueue struct{ Queue }

func (q AffectedQueue) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.Batch.Queue(sql, args...).Exec(func(tag pgconn.CommandTag) error {
		if tag.RowsAffected() != 1 {
			return corestore.ErrNotFound
		}
		return nil
	})
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

type advanceQueue struct{ Queue }

func (q advanceQueue) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return advanceRow{q.Batch.Queue(sql, args...)}
}

type advanceRow struct{ query *pgx.QueuedQuery }

func (r advanceRow) Scan(dest ...any) error {
	r.query.QueryRow(func(row pgx.Row) error {
		err := row.Scan(dest...)
		if errors.Is(err, pgx.ErrNoRows) {
			return &leasestore.AttemptConflictError{Check: "publication_advance_no_rows"}
		}
		return err
	})
	return nil
}

func (f *Session) Flush(ctx context.Context) error {
	trim := func(context.Context) error { return nil }
	if f.ownsBoardDeltas {
		if delivered, fn := f.host.QueueBoardDeltas(f.pending); delivered {
			f.boardDelivery = true
			trim = fn
		}
	}
	if f.pending.Len() == 0 {
		return nil
	}
	db, ok := f.host.DB().(pgcore.TimedQueries)
	if !ok {
		return corestore.ErrInvalidPage
	}
	executor, ok := db.DBTX.(pgtransport.Executor)
	if !ok {
		return corestore.ErrInvalidPage
	}
	batch := f.pending
	f.pending = new(pgx.Batch)
	started := time.Now()
	err := executor.SendBatch(ctx, batch).Close()
	for _, q := range batch.QueuedQueries {
		pgcore.ObserveStatement(ctx, started, q.SQL)
	}
	if err != nil {
		return pgcore.MapError(ctx, err)
	}
	return trim(ctx)
}
