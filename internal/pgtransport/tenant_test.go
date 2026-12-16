package pgtransport_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/testenv/pgtest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var template = pgtest.NewTemplate(func(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE protected (tenant text,id text,PRIMARY KEY(tenant,id)); ALTER TABLE protected ENABLE ROW LEVEL SECURITY; ALTER TABLE protected FORCE ROW LEVEL SECURITY; CREATE POLICY tenant ON protected USING(tenant=current_setting('detent.organization_id',true)); GRANT SELECT,INSERT ON protected TO PUBLIC; INSERT INTO protected VALUES ('first','same'),('second','same')`)
	return err
})

func TestMain(m *testing.M) {
	code := m.Run()
	if err := template.Close(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	if err := goleak.Find(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}
func fixture(t *testing.T) (*sql.DB, *pgxpool.Config) {
	t.Helper()
	admin := template.Database(t)
	role := "example_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), `CREATE ROLE `+role+` LOGIN PASSWORD 'fixture-only'`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), `DROP ROLE `+role); err != nil {
			t.Error(err)
		}
	})
	var database string
	if err := admin.QueryRowContext(t.Context(), `SELECT current_database()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), `ALTER DATABASE "`+database+`" CONNECTION LIMIT 4`); err != nil {
		t.Fatal(err)
	}
	return admin, template.NativeConfig(t, admin, role, "fixture-only")
}
func openPools(t *testing.T, config *pgxpool.Config, writer *pgxpool.Config) *pgtransport.Pools {
	t.Helper()
	pools, err := pgtransport.Open(t.Context(), config, writer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pools.Close)
	return pools
}
func begin(t *testing.T, pools *pgtransport.Pools, options pgtransport.Options) *pgtransport.Transaction {
	t.Helper()
	tx, err := pools.Begin(t.Context(), pgtransport.Scope{Organization: "first"}, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return tx
}
func reuse(t *testing.T, pools *pgtransport.Pools) {
	t.Helper()
	for _, tenant := range []string{"first", "second", "first"} {
		tx, err := pools.Begin(t.Context(), pgtransport.Scope{Organization: tracker.OrganizationID(tenant)}, pgtransport.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		var got string
		if err := tx.QueryRow(t.Context(), `SELECT tenant FROM protected WHERE id=$1`, "same").Scan(&got); err != nil || got != tenant {
			t.Fatalf("tenant=%s result=%s err=%v", tenant, got, err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}
func TestTenantBinding(t *testing.T) {
	_, config := fixture(t)
	config.MaxConns = 1
	config.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	pools := openPools(t, config, nil)
	reuse(t, pools)
	txStats := begin(t, pools, pgtransport.Options{ReadOnly: true})
	var uses int
	if err := txStats.QueryRow(t.Context(), `SELECT generic_plans FROM pg_prepared_statements WHERE statement=$1`, `SELECT tenant FROM protected WHERE id=$1`).Scan(&uses); err != nil || uses != 3 {
		t.Fatalf("tenant query generic plan executions = %d, err = %v", uses, err)
	}
	if err := txStats.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := pools.Begin(t.Context(), pgtransport.Scope{}, pgtransport.Options{}); !errors.Is(err, pgtransport.ErrTenantRequired) {
		t.Fatalf("missing tenant: %v", err)
	}
	if _, err := pools.Begin(t.Context(), pgtransport.Scope{Organization: "first"}, pgtransport.Options{Isolation: "unsupported"}); err == nil {
		t.Fatal("unsupported isolation accepted")
	}
	tx := new(pgtransport.Transaction)
	if _, err := tx.Query(t.Context(), `SELECT * FROM protected`); !errors.Is(err, pgtransport.ErrUnbound) {
		t.Fatalf("guard: %v", err)
	}
	conn, err := pgx.ConnectConfig(t.Context(), config.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	var count int
	if err := conn.QueryRow(pgtest.UnboundProbe(t.Context()), `SELECT count(*) FROM protected`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unbound rows=%d err=%v", count, err)
	}
}
func TestInitialReadRecoversAfterColumnTypeChange(t *testing.T) {
	admin, config := fixture(t)
	config.MaxConns = 1
	pools := openPools(t, config, nil)
	for _, tenant := range []string{"first", "second"} {
		if tenant == "second" {
			if _, err := admin.ExecContext(t.Context(), `ALTER TABLE protected ALTER COLUMN id TYPE varchar(40)`); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := pools.Begin(t.Context(), pgtransport.Scope{Organization: tracker.OrganizationID(tenant)}, pgtransport.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		var id, got string
		if err := tx.QueryRow(t.Context(), `SELECT id,tenant FROM protected WHERE id=$1`, "same").Scan(&id, &got); err != nil || id != "same" || got != tenant {
			t.Fatalf("read=%q/%q err=%v", id, got, err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.ExecContext(t.Context(), `ALTER TABLE protected ALTER COLUMN id TYPE text`); err != nil {
		t.Fatal(err)
	}
	tx := begin(t, pools, pgtransport.Options{})
	if _, err := tx.Exec(t.Context(), `INSERT INTO protected VALUES('first','pending')`); err != nil {
		t.Fatal(err)
	}
	var id, tenant string
	err := tx.QueryRow(t.Context(), `SELECT id,tenant FROM protected WHERE id=$1`, "same").Scan(&id, &tenant)
	if pgtransport.SQLState(err) != "0A000" {
		t.Fatalf("read after write = %v, want invalidated plan", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	var persisted bool
	if err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM protected WHERE id='pending')`).Scan(&persisted); err != nil || persisted {
		t.Fatalf("pending write persisted=%t, err=%v", persisted, err)
	}

}

func TestReadAfterStorageUnavailableUsesFreshConnection(t *testing.T) {
	admin, config := fixture(t)
	config.MaxConns = 1
	if _, err := admin.ExecContext(t.Context(), `
		CREATE FUNCTION test_read_outage(failed_pid integer) RETURNS integer
		LANGUAGE plpgsql AS $$
		BEGIN
			IF pg_backend_pid() = failed_pid THEN
				RAISE EXCEPTION USING ERRCODE = '53200', MESSAGE = 'fixture read outage';
			END IF;
			RETURN pg_backend_pid();
		END;
		$$
	`); err != nil {
		t.Fatal(err)
	}
	pools := openPools(t, config, nil)
	ctx := t.Context()
	options := pgtransport.Options{ReadOnly: true}
	tx := begin(t, pools, options)
	var failedPID, retryPID int
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&failedPID); err != nil {
		t.Fatal(err)
	}
	const query = "SELECT test_read_outage($1)"
	err := tx.QueryRow(ctx, query, failedPID).Scan(&retryPID)
	var outage *pgconn.PgError
	if !errors.As(err, &outage) || outage.Code != "53200" || outage.Severity != "ERROR" {
		t.Fatalf("initial read = %v, want statement-level 53200", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	retry := begin(t, pools, options)
	if err := retry.QueryRow(ctx, query, failedPID).Scan(&retryPID); err != nil || retryPID == failedPID || retryPID == 0 {
		t.Fatalf("read retry after backend %d: pid=%d err=%v", failedPID, retryPID, err)
	}
	if err := retry.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCommitRejectsAbortedTransaction(t *testing.T) {
	_, config := fixture(t)
	pools := openPools(t, config, nil)
	tx := begin(t, pools, pgtransport.Options{})
	if _, err := tx.Exec(t.Context(), `INSERT INTO protected VALUES ('first','discarded')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT 1/0`); pgtransport.SQLState(err) != "22012" {
		t.Fatalf("division: %v", err)
	}
	if err := tx.Commit(t.Context()); !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Fatalf("aborted COMMIT=%v", err)
	}
	tx = begin(t, pools, pgtransport.Options{ReadOnly: true})
	var count int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM protected WHERE id='discarded'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("discarded rows=%d err=%v", count, err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	reuse(t, pools)
}
func TestTransactionCleanup(t *testing.T) {
	for _, name := range []string{"bind failure", "rollback", "cancelled rollback", "failed batch", "failed callback batch", "failed initial batch", "open batch", "open rows", "commit open rows", "reader rejects writes", "cancelled query"} {
		t.Run(name, func(t *testing.T) {
			_, config := fixture(t)
			pools := openPools(t, config, nil)
			if name == "bind failure" || name == "failed initial batch" {
				work := &pgx.Batch{}
				work.Queue(`INSERT INTO protected VALUES ('first','must-not-run')`)
				scope := pgtransport.Scope{Organization: "first\x00"}
				if name == "failed initial batch" {
					scope.Organization = "first"
					work = &pgx.Batch{}
					work.Queue(`SELECT 1/0`)
				}
				tx, results, err := pools.BeginBatch(t.Context(), scope, pgtransport.Options{}, work)
				if name == "bind failure" {
					if pgtransport.SQLState(err) != "22021" {
						t.Fatalf("bind failure=%v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if err := results.Close(); pgtransport.SQLState(err) != "22012" {
						t.Fatalf("initial batch=%v", err)
					}
					if err := tx.Commit(t.Context()); !errors.Is(err, pgx.ErrTxCommitRollback) {
						t.Fatalf("initial batch commit=%v", err)
					}
				}
			} else {
				tx := begin(t, pools, pgtransport.Options{ReadOnly: name == "reader rejects writes"})
				switch name {
				case "rollback", "cancelled rollback":
					if _, err := tx.Exec(t.Context(), `INSERT INTO protected VALUES ('first','discarded')`); err != nil {
						t.Fatal(err)
					}
					ctx := t.Context()
					if name == "cancelled rollback" {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						cancel()
					}
					if err := tx.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
				case "failed batch", "failed callback batch":
					batch := &pgx.Batch{}
					queued := batch.Queue(`SELECT 1/0`)
					if name == "failed callback batch" {
						queued.Query(func(rows pgx.Rows) error {
							if rows.Conn() != nil {
								return errors.New("callback exposes connection")
							}
							for rows.Next() {
							}
							return rows.Err()
						})
					}
					batch.Queue(`SELECT * FROM protected`)
					results := tx.SendBatch(t.Context(), batch)
					batchErr := func() (result error) {
						defer func() {
							if recovered := recover(); recovered != nil {
								result = fmt.Errorf("batch callback panic: %v", recovered)
							}
						}()
						return results.Close()
					}()
					if pgtransport.SQLState(batchErr) != "22012" {
						t.Fatalf("failed batch=%v", batchErr)
					}
					if err := tx.Commit(t.Context()); !errors.Is(err, pgx.ErrTxCommitRollback) {
						t.Fatalf("commit=%v", err)
					}
				case "open batch":
					batch := &pgx.Batch{}
					batch.Queue(`SELECT * FROM protected`)
					results := tx.SendBatch(t.Context(), batch)
					if err := tx.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
					if err := results.Close(); err == nil {
						t.Fatal("open batch survived rollback")
					}
				case "open rows", "commit open rows":
					rows, err := tx.Query(t.Context(), `SELECT * FROM protected`)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					if name == "commit open rows" {
						if err := tx.Commit(t.Context()); !errors.Is(err, pgtransport.ErrOpenResults) {
							t.Fatalf("commit=%v", err)
						}
					} else if err := tx.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
				case "reader rejects writes":
					if _, err := tx.Exec(t.Context(), `INSERT INTO protected VALUES ('first','forbidden')`); pgtransport.SQLState(err) != "25006" {
						t.Fatalf("read-only write=%v", err)
					}
					if err := tx.Rollback(t.Context()); err != nil {
						t.Fatal(err)
					}
				case "cancelled query":
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					_, err := tx.Exec(ctx, `SELECT * FROM protected`)
					if pgtransport.Classify(err) != pgtransport.Cancel {
						t.Fatalf("cancelled query=%v", err)
					}
					if err := tx.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			reuse(t, pools)
			tx := begin(t, pools, pgtransport.Options{ReadOnly: true})
			var count int
			if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM protected WHERE id<>'same'`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("unexpected writes=%d err=%v", count, err)
			}
		})
	}
}
func TestPoolRoutingAndIsolation(t *testing.T) {
	_, read := fixture(t)
	write := read.Copy()
	read.ConnConfig.RuntimeParams["application_name"] = "example-reader"
	write.ConnConfig.RuntimeParams["application_name"] = "example-writer"
	read.ConnConfig.RuntimeParams["default_transaction_isolation"] = "serializable"
	write.ConnConfig.RuntimeParams["default_transaction_isolation"] = "serializable"
	read.ConnConfig.RuntimeParams["jit"] = "on"
	write.ConnConfig.RuntimeParams["jit"] = "on"
	read.MaxConns, write.MaxConns = 1, 1
	reader, err := pgxpool.NewWithConfig(t.Context(), read)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	writer, err := pgxpool.NewWithConfig(t.Context(), write)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writer.Close)
	pools, err := pgtransport.Adopt(reader, writer)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name             string
		readOnly, commit bool
	}{
		{"reader commit", true, true}, {"reader rollback", true, false},
		{"writer commit", false, true}, {"writer rollback", false, false},
	} {
		for _, tenant := range []tracker.OrganizationID{"first", "second"} {
			for _, batched := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/batch=%t", test.name, tenant, batched), func(t *testing.T) {
					pool, want := writer, "example-writer"
					if test.readOnly {
						pool, want = reader, "example-reader"
					}
					var ambient string
					if err := pool.QueryRow(t.Context(), "SHOW jit").Scan(&ambient); err != nil || ambient != "on" {
						t.Fatalf("ambient jit=%s error=%v", ambient, err)
					}
					var app, isolation, jit, actualTenant string
					query := `SELECT current_setting('application_name'),current_setting('transaction_isolation'),current_setting('jit'),tenant FROM protected WHERE id=$1`
					result := func(row pgx.Row) error { return row.Scan(&app, &isolation, &jit, &actualTenant) }
					var tx *pgtransport.Transaction
					var results pgx.BatchResults
					var err error
					if batched {
						batch := &pgx.Batch{}
						batch.Queue(query, "same").QueryRow(result)
						tx, results, err = pools.BeginBatch(t.Context(), pgtransport.Scope{Organization: tenant}, pgtransport.Options{ReadOnly: test.readOnly}, batch)
					} else {
						tx, err = pools.Begin(t.Context(), pgtransport.Scope{Organization: tenant}, pgtransport.Options{ReadOnly: test.readOnly})
					}
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := tx.Rollback(t.Context()); err != nil {
							t.Error(err)
						}
					})
					if results != nil {
						err = results.Close()
					} else {
						err = result(tx.QueryRow(t.Context(), query, "same"))
					}
					if err != nil {
						t.Fatal(err)
					}
					if app != want || isolation != "read committed" || jit != "off" || actualTenant != string(tenant) {
						t.Fatalf("route=%s isolation=%s jit=%s tenant=%s", app, isolation, jit, actualTenant)
					}
					if test.commit {
						err = tx.Commit(t.Context())
					} else {
						err = tx.Rollback(t.Context())
					}
					if err != nil {
						t.Fatal(err)
					}
					if err := pool.QueryRow(t.Context(), "SHOW jit").Scan(&ambient); err != nil || ambient != "on" {
						t.Fatalf("released connection jit=%s error=%v", ambient, err)
					}
				})
			}
		}
	}
}

func TestGuardDetectsBypass(t *testing.T) {
	_, config := fixture(t)
	violations := 0
	config.ConnConfig.Tracer = pgtest.NewTenantGuard([]string{"protected"}, func(string) { violations++ })
	conn, err := pgx.ConnectConfig(t.Context(), config.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	var count int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM protected`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if violations != 1 || count != 0 {
		t.Fatalf("violations=%d rows=%d", violations, count)
	}
	batch := &pgx.Batch{}
	batch.Queue(`SELECT * FROM protected`)
	if err := conn.SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), `INSERT INTO protected VALUES ('first','unguarded')`); pgtransport.SQLState(err) != "42501" {
		t.Fatalf("unguarded insert=%v", err)
	}
	if violations != 3 {
		t.Fatalf("batch violations=%d", violations)
	}
}

func TestGuardExpiresLocalBindings(t *testing.T) {
	_, config := fixture(t)
	violations := 0
	config.ConnConfig.Tracer = pgtest.NewTenantGuard([]string{"protected"}, func(string) { violations++ })
	conn, err := pgx.ConnectConfig(t.Context(), config.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	bind := `SELECT set_config('search_path', 'public, pg_catalog', true), set_config('detent.organization_id', $1, true)`
	for _, statement := range []string{"BEGIN", bind, "COMMIT;"} {
		var err error
		if statement == bind {
			_, err = conn.Exec(t.Context(), statement, "first")
		} else {
			_, err = conn.Exec(t.Context(), statement)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM protected`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if violations != 1 || count != 0 {
		t.Errorf("semicolon commit: violations=%d rows=%d", violations, count)
	}
	if _, err := conn.Exec(t.Context(), bind, "first"); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM protected`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if violations != 2 || count != 0 {
		t.Errorf("autocommit binding: violations=%d rows=%d", violations, count)
	}
	batch := &pgx.Batch{}
	batch.Queue("BEGIN")
	batch.Queue(bind, "first")
	batch.Queue("COMMIT;")
	batch.Queue(`SELECT * FROM protected`)
	if err := conn.SendBatch(t.Context(), batch).Close(); err != nil {
		t.Fatal(err)
	}
	if violations != 3 {
		t.Errorf("batch semicolon commit: violations=%d", violations)
	}
}

func TestBeginRejectsCanceledOrExpiredContextWithoutTransactionTimeout(t *testing.T) {
	_, config := fixture(t)
	pools := openPools(t, config, config)
	scoped, err := pools.ForOrganization("org-alpha", 1, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	scope := pgtransport.Scope{Organization: "org-alpha"}
	opts := pgtransport.Options{ReadOnly: true}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if tx, err := scoped.Begin(canceledCtx, scope, opts); !errors.Is(err, context.Canceled) {
		if tx != nil {
			_ = tx.Rollback(t.Context())
		}
		t.Fatalf("Begin(canceled) err = %v, want context.Canceled", err)
	} else if state := pgtransport.SQLState(err); state != "" {
		t.Fatalf("Begin(canceled) returned SQLSTATE %q, want fast context error", state)
	}

	expiredCtx, expire := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer expire()
	if tx, err := scoped.Begin(expiredCtx, scope, opts); !errors.Is(err, context.DeadlineExceeded) {
		if tx != nil {
			_ = tx.Rollback(t.Context())
		}
		t.Fatalf("Begin(expired) err = %v, want context.DeadlineExceeded", err)
	} else if state := pgtransport.SQLState(err); state != "" {
		t.Fatalf("Begin(expired) returned SQLSTATE %q, want fast context error", state)
	}
}
