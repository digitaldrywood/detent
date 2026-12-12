package postgres

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/testenv"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/testenv/pgtest"
)

func TestMigrateAppliesOlderPendingVersions(t *testing.T) {
	t.Parallel()
	const first = "20261104090048_current_change_review_lookups.sql"
	const second = "20261104114549_current_machine_review_heads.sql"
	source := os.DirFS("migrations")
	files, err := fs.Glob(source, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	recovery := fstest.MapFS{}
	for _, name := range files {
		if name == first || name == second || name[:14] > "20261104214056" {
			continue
		}
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		recovery[name] = &fstest.MapFile{Data: data}
	}
	if len(recovery) != 112 {
		t.Fatalf("Recovery66 migrations = %d, want 112", len(recovery))
	}
	fixture := migratedTemplate(t, recovery, nil)
	for _, interrupted := range []bool{false, true} {
		name := "upgrade"
		if interrupted {
			name = "resume partial nontransactional migration"
		}
		t.Run(name, func(t *testing.T) {
			db := fixture.Database(t)
			config := migrationTestLogin(t, db, MigrationRoleName)
			var count int
			var version int64
			if err := db.QueryRowContext(t.Context(), "SELECT count(*), max(version_id) FROM goose_db_version WHERE version_id > 0 AND is_applied").Scan(&count, &version); err != nil {
				t.Fatal(err)
			}
			if count != 112 || version != 20261104214056 {
				t.Fatalf("Recovery66 ledger = %d/%d", count, version)
			}
			if err := validateSchema(t.Context(), db, source); !errors.Is(err, ErrSchema) {
				t.Fatalf("incomplete schema validation = %v", err)
			}
			if interrupted {
				partial := fstest.MapFS{}
				for _, file := range files {
					data, err := fs.ReadFile(source, file)
					if err != nil {
						t.Fatal(err)
					}
					if file == first {
						data = []byte(strings.Replace(string(data), "ALTER TABLE change_requests ADD COLUMN", "SELECT 1/0;\nALTER TABLE change_requests ADD COLUMN", 1))
					}
					partial[file] = &fstest.MapFile{Data: data}
				}
				err := Migrate(t.Context(), config, partial)
				var pgerr *pgconn.PgError
				if !errors.As(err, &pgerr) || pgerr.Code != "22012" {
					t.Fatalf("partial migration error = %v, want division by zero", err)
				}
				if err := validateSchema(t.Context(), db, source); !errors.Is(err, ErrSchema) {
					t.Fatalf("partial schema validation = %v", err)
				}
			}
			if err := Migrate(t.Context(), config, source); err != nil {
				t.Fatalf("upgrade Recovery66: %v", err)
			}
			if err := validateSchema(t.Context(), db, source); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(t.Context(), "SELECT version_id FROM goose_db_version WHERE version_id IN (20261104090048,20261104114549) AND is_applied ORDER BY id")
			if err != nil {
				t.Fatal(err)
			}
			var applied []int64
			for rows.Next() {
				var version int64
				if err := rows.Scan(&version); err != nil {
					t.Fatal(err)
				}
				applied = append(applied, version)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(applied, []int64{20261104090048, 20261104114549}) {
				t.Fatalf("older migration application order = %v", applied)
			}
			for _, check := range []struct{ name, query string }{
				{"rewritten owner and forced RLS", `SELECT pg_get_userbyid(relowner)='detent_migration_v2' AND relrowsecurity AND relforcerowsecurity FROM pg_class WHERE oid='current_change_reviews'::regclass`},
				{"rewritten grants", `SELECT bool_and(has_table_privilege('detent_runtime_v2','current_change_reviews',privilege)) AND NOT has_table_privilege('detent_platform_v2','current_change_reviews','SELECT') FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE']) AS privilege`},
				{"rewritten policy", `SELECT polroles=ARRAY['detent_runtime_v2'::regrole::oid,'detent_migration_v2'::regrole::oid] OR polroles=ARRAY['detent_migration_v2'::regrole::oid,'detent_runtime_v2'::regrole::oid] FROM pg_policy WHERE polrelid='current_change_reviews'::regclass AND polname='tenant_isolation'`},
				{"review constraints", `SELECT count(*)=5 AND bool_and(convalidated) FROM pg_constraint WHERE conrelid='current_change_reviews'::regclass AND contype IN ('p','f','c')`},
				{"replacement uniqueness", `SELECT NOT EXISTS(SELECT 1 FROM pg_constraint WHERE conrelid='change_evidence'::regclass AND conname='change_evidence_organization_id_change_id_kind_source_key_key') AND EXISTS(SELECT 1 FROM pg_index WHERE indexrelid='change_evidence_source_identity_idx'::regclass AND indisunique AND indpred IS NOT NULL)`},
				{"concurrent indexes valid", `SELECT count(*)=5 AND bool_and(indisvalid AND indisready) FROM pg_index WHERE indexrelid IN ('change_evidence_source_identity_idx'::regclass,'current_change_human_decisions_idx'::regclass,'current_change_prior_approval_idx'::regclass,'current_change_review_pending_idx'::regclass,'change_current_machine_reviews_idx'::regclass)`},
			} {
				var valid bool
				if err := db.QueryRowContext(t.Context(), check.query).Scan(&valid); err != nil {
					t.Fatalf("%s: %v", check.name, err)
				}
				if !valid {
					t.Error(check.name)
				}
			}
			var before, after int
			if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM goose_db_version").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(t.Context(), config, source); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM goose_db_version").Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("idempotent migration changed ledger: %d -> %d", before, after)
			}
			runtime := migrationTestLogin(t, db, RuntimeRoleName)
			repository, err := Open(t.Context(), Config{Connection: runtime, Pool: PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1}}, source)
			if err != nil {
				t.Fatalf("open upgraded schema: %v", err)
			}
			if err := repository.Close(); err != nil {
				t.Fatal(err)
			}
			missing := fstest.MapFS{}
			for _, file := range files {
				if file == first {
					continue
				}
				data, err := fs.ReadFile(source, file)
				if err != nil {
					t.Fatal(err)
				}
				missing[file] = &fstest.MapFile{Data: data}
			}
			if err := validateSchema(t.Context(), db, missing); !errors.Is(err, ErrSchema) {
				t.Fatalf("missing source validation = %v", err)
			}
			repository, err = Open(t.Context(), Config{Connection: runtime, Pool: PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1}}, missing)
			if repository != nil {
				if err := repository.Close(); err != nil {
					t.Error(err)
				}
				t.Fatal("startup accepted applied older version absent from source")
			}
			if !errors.Is(err, ErrSchema) {
				t.Fatalf("missing source startup = %v", err)
			}
		})
	}
}

func migratedTemplate(t *testing.T, migrations fs.FS, seed func(context.Context, *sql.DB) error) *pgtest.Template {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Postgres lifecycle migration test in -short mode")
	}
	fixture := pgtest.NewTemplate(func(ctx context.Context, db *sql.DB) error {
		roles, err := os.ReadFile("roles.sql")
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, string(roles)); err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, "SET ROLE detent_migration_v2"); err != nil {
			return err
		}
		provider, err := migrationProvider(db, migrations)
		if err != nil {
			return err
		}
		if _, err := provider.Up(ctx); err != nil {
			return err
		}
		if seed == nil {
			return nil
		}
		if _, err := db.ExecContext(ctx, "RESET ROLE"); err != nil {
			return err
		}
		return seed(ctx, db)
	})
	t.Cleanup(func() {
		deadline, _ := t.Deadline()
		ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
		defer cancel()
		if err := fixture.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return fixture
}

func migrationTestLogin(t *testing.T, db *sql.DB, group string) pgtransport.Connection {
	t.Helper()
	var config pgtransport.Connection
	if os.Getenv(pgtest.Environment) == "binary" {
		var directory string
		if err := db.QueryRowContext(t.Context(), "SELECT current_setting('data_directory'), current_setting('unix_socket_directories'), current_setting('port')::integer").Scan(&directory, &config.Host, &config.Port); err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(config.Host) {
			config.Host = filepath.Join(directory, config.Host)
		}
	} else {
		var err error
		config, err = pgtransport.ParseConnection(os.Getenv(pgtest.Environment))
		if err != nil {
			t.Fatal("parse isolated PostgreSQL connection")
		}
	}
	config.SSLMode = "disable"
	config.User = "example_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	config.Password = uuid.NewString()
	if err := db.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&config.Database); err != nil {
		t.Fatal(err)
	}
	quoted := pgx.Identifier{config.User}.Sanitize()
	if _, err := db.ExecContext(t.Context(), "ALTER DATABASE "+pgx.Identifier{config.Database}.Sanitize()+" CONNECTION LIMIT 8"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE ROLE "+quoted+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(config.Password)+" IN ROLE "+pgx.Identifier{group}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline, _ := t.Deadline()
		ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
		defer cancel()
		if _, err := db.ExecContext(ctx, "DROP OWNED BY "+quoted); err != nil {
			t.Error(err)
		}
		if _, err := db.ExecContext(ctx, "DROP ROLE "+quoted); err != nil {
			t.Error(err)
		}
	})
	return config
}

func TestSchemaRequiresMigrationSourcesBeforeDatabase(t *testing.T) {
	t.Parallel()
	for _, source := range []fs.FS{nil, fstest.MapFS{}} {
		if err := validateNativeSchema(t.Context(), nil, source); !errors.Is(err, ErrSchema) {
			t.Fatalf("missing migration sources=%v", err)
		}
	}
}

func TestConcurrentIndexesInMigrationUp(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		sql  string
		want []invalidMigrationIndex
	}{
		{
			name: "plain and unique concurrent indexes",
			sql: `-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY runner_audit_dispositions_review_lookup
ON runner_audit_dispositions(organization_id, id);
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS Some_Unique_Idx ON public.items (id);
-- +goose Down
DROP INDEX CONCURRENTLY runner_audit_dispositions_review_lookup;
CREATE INDEX CONCURRENTLY down_only_idx ON items (id);
`,
			want: []invalidMigrationIndex{
				{schema: "public", table: "runner_audit_dispositions", name: "runner_audit_dispositions_review_lookup"},
				{schema: "public", table: "items", name: "some_unique_idx"},
			},
		},
		{
			name: "schema qualified and quoted identifiers",
			sql: `-- +goose Up
CREATE INDEX CONCURRENTLY "MixedCase_Idx" ON ONLY platform."Items" (id);
`,
			want: []invalidMigrationIndex{
				{schema: "platform", table: "Items", name: "MixedCase_Idx"},
			},
		},
		{
			name: "ignores comments strings escape strings dollar quotes non-concurrent and unnamed",
			sql: `-- +goose Up
-- CREATE INDEX CONCURRENTLY line_comment_idx ON items (id);
/* CREATE INDEX CONCURRENTLY /* nested */ block_comment_idx ON items (id); */
SELECT 'CREATE INDEX CONCURRENTLY single_quoted_idx ON items (id)';
SELECT E'escaped quote \' CREATE INDEX CONCURRENTLY escape_upper_idx ON items (id)';
SELECT e'escaped quote \' CREATE INDEX CONCURRENTLY escape_lower_idx ON items (id)';
SELECT E'escaped backslash \\'; CREATE INDEX CONCURRENTLY after_escape_backslash_idx ON items (id);
DO $$ BEGIN PERFORM 'CREATE INDEX CONCURRENTLY dollar_quoted_idx ON items (id)'; END $$;
SELECT $msg$ CREATE INDEX CONCURRENTLY named_dollar_quoted_idx ON items (id) $msg$;
CREATE INDEX non_concurrent_idx ON items (id);
CREATE INDEX CONCURRENTLY ON items (id);
`,
			want: []invalidMigrationIndex{
				{schema: "public", table: "items", name: "after_escape_backslash_idx"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := concurrentIndexesInMigrationUp(tc.sql)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("concurrentIndexesInMigrationUp() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMigrateAbortsRecoveryWhenLockSessionIsLostBeforeCleanup(t *testing.T) {
	t.Parallel()
	const targetVersion int64 = 20261106233046
	const targetIndex = "runner_audit_dispositions_review_lookup"

	source := os.DirFS("migrations")
	files, err := fs.Glob(source, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	before := fstest.MapFS{}
	through := fstest.MapFS{}
	for _, name := range files {
		version, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if version > targetVersion {
			continue
		}
		data, err := fs.ReadFile(source, name)
		if err != nil {
			t.Fatal(err)
		}
		file := &fstest.MapFile{Data: data}
		through[name] = file
		if version < targetVersion {
			before[name] = file
		}
	}

	fixture := migratedTemplate(t, before, nil)
	db := fixture.Database(t)
	db.SetMaxOpenConns(3)
	config := migrationTestLogin(t, db, MigrationRoleName)

	blocker, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	released := false
	releaseBlocker := func() {
		if released {
			return
		}
		released = true
		_ = blocker.Rollback()
	}
	var rowCount int
	if err := blocker.QueryRowContext(t.Context(), "SELECT count(*) FROM runner_audit_dispositions").Scan(&rowCount); err != nil {
		releaseBlocker()
		t.Fatal(err)
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Migrate(runCtx, config, through)
	}()
	joined := false
	t.Cleanup(func() {
		releaseBlocker()
		cancelRun()
		if !joined {
			<-done
		}
	})

	var buildPID int
	testenv.WaitUntil(t, t.Context(), func() error {
		var pid int
		var phase string
		err := db.QueryRowContext(t.Context(), `SELECT pid, phase
			FROM pg_stat_progress_create_index
			WHERE datname = current_database()
			  AND index_relid = to_regclass('public.' || $1)
			  AND phase LIKE 'waiting for%'`, targetIndex).Scan(&pid, &phase)
		if err != nil {
			return err
		}
		buildPID = pid
		return nil
	})
	if _, err := db.ExecContext(t.Context(), "SELECT pg_terminate_backend($1)", buildPID); err != nil {
		t.Fatal(err)
	}
	releaseBlocker()
	err = <-done
	joined = true
	cancelRun()
	var terminated *pgconn.PgError
	if !errors.As(err, &terminated) || terminated.Code != "57P01" {
		t.Fatalf("interrupted migration error = %v, want 57P01", err)
	}

	hookRan := false
	err = migrate(t.Context(), config, through, func(ctx context.Context) error {
		hookRan = true
		var holderPID int
		if err := db.QueryRowContext(ctx, `SELECT pid
			FROM pg_catalog.pg_locks
			WHERE locktype = 'advisory'
			  AND granted
			  AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
			LIMIT 1`).Scan(&holderPID); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, "SELECT pg_terminate_backend($1)", holderPID); err != nil {
			return err
		}
		testenv.WaitUntil(t, ctx, func() error {
			var alive bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_stat_activity WHERE pid = $1)`, holderPID).Scan(&alive); err != nil {
				return err
			}
			if alive {
				return errors.New("waiting for terminated migration session to exit")
			}
			return nil
		})
		return Migrate(ctx, config, through)
	})
	if !hookRan {
		t.Fatal("beforeDrop hook did not execute")
	}
	if err == nil {
		t.Fatal("migrate succeeded after losing lock-owning session before cleanup")
	}

	var valid, ready bool
	if err := db.QueryRowContext(t.Context(), `SELECT i.indisvalid, i.indisready
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = $1`, targetIndex).Scan(&valid, &ready); err != nil {
		t.Fatalf("finished index %s missing after lost-session abort: %v", targetIndex, err)
	}
	if !valid || !ready {
		t.Fatalf("finished index %s: valid=%t ready=%t, want valid=true ready=true", targetIndex, valid, ready)
	}
	var applied bool
	if err := db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)", targetVersion).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if !applied {
		t.Fatalf("migration %d not recorded as applied", targetVersion)
	}
}
