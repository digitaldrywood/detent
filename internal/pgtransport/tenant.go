package pgtransport

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrTenantRequired = errors.New("authenticated organization is required")
var ErrStaleGeneration = errors.New("hosted organization generation is no longer authorized")
var ErrUnbound = errors.New("protected PostgreSQL query requires a bound tenant")
var ErrOpenResults = errors.New("PostgreSQL transaction has open results")

type Scope struct{ Organization tracker.OrganizationID }
type Options struct {
	Isolation  pgx.TxIsoLevel
	ReadOnly   bool
	LeaseClock *time.Time
}

type Reader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}
type Executor interface {
	Reader
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	SendBatch(context.Context, *pgx.Batch) pgx.BatchResults
}

type Transaction struct {
	conn             *pgxpool.Conn
	generation       int64
	readOnly         bool
	transactionLimit time.Duration
	leaseClock       *time.Time
	initialRead      bool
	beginSQL         string
	scope            Scope
	bound, done      bool
	rows             *transactionRows
	batch            *transactionBatch
}

func (p *Pools) Begin(ctx context.Context, scope Scope, options Options) (*Transaction, error) {
	tx, results, err := p.BeginBatch(ctx, scope, options, nil)
	if err != nil {
		return nil, err
	}
	if err := results.Close(); err != nil {
		return nil, errors.Join(err, tx.Rollback(ctx))
	}
	return tx, nil
}

func (p *Pools) BeginBatch(ctx context.Context, scope Scope, options Options, work *pgx.Batch) (*Transaction, pgx.BatchResults, error) {
	if strings.TrimSpace(string(scope.Organization)) == "" {
		return nil, nil, ErrTenantRequired
	}
	if p.closed.Load() || (p.organization != "" && p.organization != scope.Organization) {
		return nil, nil, ErrUnbound
	}
	isolation := options.Isolation
	if options.ReadOnly && p.generation != 0 && (isolation == "" || isolation == pgx.ReadCommitted) {
		isolation = pgx.RepeatableRead
	}
	if isolation == "" {
		isolation = pgx.ReadCommitted
	}
	switch isolation {
	case pgx.ReadCommitted, pgx.RepeatableRead, pgx.Serializable:
	default:
		return nil, nil, errors.New("unsupported PostgreSQL isolation")
	}
	pool := p.writer
	mode := " READ WRITE"
	if options.ReadOnly {
		pool = p.reader
		mode = " READ ONLY"
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	acquireCtx := ctx
	var cancelAcquire context.CancelFunc
	if p.transactionLimit > 0 {
		acquireCtx, cancelAcquire = context.WithTimeout(ctx, p.transactionLimit)
	}
	conn, err := pool.Acquire(acquireCtx)
	if cancelAcquire != nil {
		cancelAcquire()
	}
	if err != nil {
		return nil, nil, fmt.Errorf("acquire PostgreSQL tenant connection: %w", err)
	}
	tx := &Transaction{
		conn:             conn,
		generation:       p.generation,
		readOnly:         options.ReadOnly,
		transactionLimit: p.transactionLimit,
		leaseClock:       options.LeaseClock,
		scope:            scope,
		beginSQL:         "BEGIN ISOLATION LEVEL " + string(isolation) + mode,
		initialRead:      options.ReadOnly && work == nil,
	}
	results, err := tx.bind(ctx, work)
	if err != nil {
		return nil, nil, errors.Join(err, tx.Rollback(ctx))
	}
	return tx, results, nil
}

func (tx *Transaction) bind(ctx context.Context, work *pgx.Batch) (pgx.BatchResults, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	batch := new(pgx.Batch)
	batch.Queue(tx.beginSQL)
	const baseBind = `SELECT set_config('search_path', 'public, pg_catalog', true), set_config('detent.organization_id', $1, true), set_config('jit', 'off', true)`
	bindSQL := baseBind
	bindArgs := []any{string(tx.scope.Organization)}
	if tx.transactionLimit > 0 {
		limit := tx.transactionLimit
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return nil, context.DeadlineExceeded
			}
			if remaining < limit {
				limit = remaining
			}
		}
		millis := max(int64(1), limit.Milliseconds())
		bindArgs = append(bindArgs, strconv.FormatInt(millis, 10))
		bindSQL += `, set_config('statement_timeout', $2, true), set_config('lock_timeout', $2, true), set_config('transaction_timeout', $2, true)`
	}
	if tx.leaseClock != nil {
		bindArgs = append(bindArgs, tx.leaseClock.UTC().Format(time.RFC3339Nano))
		bindSQL += `, set_config('detent.lease_clock', $` + strconv.Itoa(len(bindArgs)) + `, true)`
	}
	batch.Queue(bindSQL, bindArgs...)
	checkRead := tx.readOnly && tx.generation != 0
	if checkRead {
		batch.Queue("SELECT public.hosted_write_authorized($1)", tx.generation)
	} else if work != nil {
		batch.QueuedQueries = append(batch.QueuedQueries, guardedBatch(work).QueuedQueries...)
	}
	results := tx.conn.SendBatch(ctx, batch)
	_, beginErr := results.Exec()
	_, bindErr := results.Exec()
	if checkRead && beginErr == nil && bindErr == nil {
		var allowed bool
		bindErr = results.QueryRow().Scan(&allowed)
		if bindErr == nil && !allowed {
			bindErr = ErrStaleGeneration
		}
	}
	if err := errors.Join(beginErr, bindErr); err != nil {
		closeErr := results.Close()
		return nil, errors.Join(fmt.Errorf("bind PostgreSQL tenant transaction: %w", err), closeErr)
	}
	if checkRead && work != nil {
		if err := results.Close(); err != nil {
			return nil, err
		}
		results = tx.conn.SendBatch(ctx, guardedBatch(work))
	}
	tx.bound = true
	tracked := &transactionBatch{BatchResults: results, tx: tx}
	tx.batch = tracked
	return tracked, nil
}

func (t *Transaction) Scope() Scope { return t.scope }
func (t *Transaction) ready() error {
	if !t.bound {
		return ErrUnbound
	}
	if t.rows != nil || t.batch != nil {
		return ErrOpenResults
	}
	return nil
}
func (t *Transaction) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if err := t.ready(); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.initialRead = false
	return t.conn.Exec(ctx, query, args...)
}
func (t *Transaction) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	if err := t.ready(); err != nil {
		return nil, err
	}
	first := t.initialRead
	t.initialRead = false
	rows, err := t.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	tracked := &transactionRows{Rows: rows, tx: t}
	if first {
		tracked.retry = func() (pgx.Rows, error) {
			t.bound = false
			if err := t.rollbackConnection(ctx); err != nil {
				return nil, err
			}
			results, err := t.bind(ctx, nil)
			if err != nil {
				return nil, err
			}
			if err := results.Close(); err != nil {
				return nil, err
			}
			rows, err := t.conn.Query(ctx, query, args...)
			if err == nil {
				t.rows = tracked
			}
			return rows, err
		}
	}
	t.rows = tracked
	return tracked, nil
}
func (t *Transaction) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	rows, err := t.Query(ctx, query, args...)
	if err != nil {
		return failedRow{err}
	}
	return transactionRow{rows}
}
func (t *Transaction) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	if err := t.ready(); err != nil {
		return failedBatch{err}
	}
	t.initialRead = false
	tracked := &transactionBatch{BatchResults: t.conn.SendBatch(ctx, guardedBatch(batch)), tx: t}
	t.batch = tracked
	return tracked
}
func (t *Transaction) Commit(ctx context.Context) error {
	if err := t.ready(); err != nil {
		if errors.Is(err, ErrOpenResults) {
			return errors.Join(err, t.Rollback(ctx))
		}
		return err
	}
	if !t.readOnly && t.generation != 0 {
		var allowed bool
		if err := t.conn.QueryRow(ctx, "SELECT public.hosted_write_authorized($1)", t.generation).Scan(&allowed); err != nil {
			return errors.Join(err, t.Rollback(ctx))
		}
		if !allowed {
			if err := t.Rollback(ctx); err != nil {
				return fmt.Errorf("roll back revoked organization write: %w", err)
			}
			return ErrStaleGeneration
		}
	}
	t.bound = false
	t.done = true
	defer t.conn.Release()
	tag, err := t.conn.Exec(ctx, "COMMIT")
	if err == nil && tag.String() == "ROLLBACK" {
		return pgx.ErrTxCommitRollback
	}
	return err
}
func (t *Transaction) Rollback(ctx context.Context) error {
	if t.done || t.conn == nil {
		return nil
	}
	t.done = true
	t.bound = false
	defer t.conn.Release()
	return t.rollbackConnection(ctx)
}

func (t *Transaction) rollbackConnection(ctx context.Context) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if t.rows != nil || t.batch != nil {
		return t.conn.Conn().Close(cleanup)
	}
	if t.conn.Conn().IsClosed() {
		return nil
	}
	_, err := t.conn.Exec(cleanup, "ROLLBACK")
	if err != nil && t.conn.Conn().IsClosed() {
		return nil
	}
	return err
}
