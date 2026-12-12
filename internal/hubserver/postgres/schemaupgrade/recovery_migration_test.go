package schemaupgrade_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testenv/pgtest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRecoveryInterruptedMigration(t *testing.T) {
	t.Parallel()
	fixture := hubPostgresMigrationFixture(t)
	restoration := pgtest.NewTemplate(func(context.Context, *sql.DB) error { return nil })
	t.Cleanup(func() {
		deadline, ok := t.Deadline()
		if !ok {
			t.Error("PostgreSQL recovery tests require a process deadline")
			return
		}
		ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
		defer cancel()
		if err := restoration.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	files := fstest.MapFS{}
	entries, err := os.ReadDir("../migrations")
	if err != nil {
		t.Fatal(err)
	}
	var target, currentVersion, previousVersion int64
	var targetName string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		data, err := os.ReadFile(filepath.Join("../migrations", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		version, err := strconv.ParseInt(strings.SplitN(entry.Name(), "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = &fstest.MapFile{Data: data}
		currentVersion = max(currentVersion, version)
		if !bytes.Contains(data, []byte("-- +goose NO TRANSACTION")) && version > target {
			target, targetName = version, entry.Name()
		}
	}
	before := fstest.MapFS{}
	for name, file := range files {
		version, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if version < target {
			before[name] = file
			previousVersion = max(previousVersion, version)
		}
	}
	if previousVersion == 0 || targetName == "" {
		t.Fatal("PostgreSQL recovery needs an earlier migration boundary")
	}
	for _, stage := range []string{"schema", "version"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			admin := fixture.Database(t)
			migration := roleConnection(t, fixture, admin, "detent_migration_v2")
			if err := postgres.Migrate(t.Context(), migration, before); err != nil {
				t.Fatal(err)
			}
			for _, organization := range []string{"org_recovery_first", "org_recovery_second"} {
				for _, statement := range []string{
					`INSERT INTO organizations(organization_id,name,slug,local,created_at) VALUES($1,$1,$1,false,clock_timestamp())`,
					`INSERT INTO projects(organization_id,id,name,profile) VALUES($1,'prj_recovery','Recovered project','native')`,
				} {
					if _, err := admin.ExecContext(t.Context(), statement, organization); err != nil {
						t.Fatal(err)
					}
				}
			}
			ledger := hubPostgresMigrationLedger(t, admin)
			interrupted := fstest.MapFS{}
			for name, file := range before {
				interrupted[name] = file
			}
			raw := string(files[targetName].Data)
			up, down, _ := strings.Cut(raw, "-- +goose Down")
			fault := "\nCREATE TABLE recovery_interruption_probe(id integer PRIMARY KEY);\n"
			if stage == "schema" {
				fault += "SELECT recovery_interrupt_session();\n"
			} else {
				fault += fmt.Sprintf("-- +goose StatementBegin\nCREATE FUNCTION recovery_interrupt_version() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM recovery_interrupt_session(); RETURN NEW; END $$;\n-- +goose StatementEnd\nCREATE TRIGGER recovery_interrupt_version AFTER INSERT ON goose_db_version FOR EACH ROW WHEN (NEW.version_id=%d AND NEW.is_applied) EXECUTE FUNCTION recovery_interrupt_version();\n", target)
			}
			interrupted[targetName] = &fstest.MapFile{Data: []byte(up + fault + "-- +goose Down" + down)}
			if _, err := admin.ExecContext(t.Context(), `CREATE FUNCTION recovery_interrupt_session() RETURNS boolean LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS 'SELECT pg_terminate_backend(pg_backend_pid())'`); err != nil {
				t.Fatal(err)
			}
			err := postgres.Migrate(t.Context(), migration, interrupted)
			var terminated *pgconn.PgError
			if !errors.As(err, &terminated) || terminated.Code != "57P01" {
				t.Fatalf("interruption helper: expected terminated PostgreSQL session: %v", err)
			}
			if _, err := admin.ExecContext(t.Context(), `DROP FUNCTION recovery_interrupt_session()`); err != nil {
				t.Fatal(err)
			}
			var probe bool
			if err := admin.QueryRowContext(t.Context(), "SELECT to_regclass('public.recovery_interruption_probe') IS NOT NULL").Scan(&probe); err != nil {
				t.Fatal(err)
			}
			if got := hubPostgresMigrationLedger(t, admin); probe || !reflect.DeepEqual(got, ledger) || recoveryPostgresVersion(t, admin) != previousVersion {
				t.Fatalf("interrupted migration did not roll back: probe=%t ledger=%+v", probe, got)
			}
			tools := recoveryPostgresTools(t, admin)
			sourceAdmin := fixture.Connection(t, admin, "", "")
			sourceBefore := recoveryPostgresCanonicalDump(recoveryPostgresTool(t, tools, sourceAdmin, "pg_dump", "--format=plain", "--no-owner"))
			backup := filepath.Join(t.TempDir(), "pre-upgrade.dump")
			recoveryPostgresTool(t, tools, sourceAdmin, "pg_dump", "--format=custom", "--file="+backup)
			backupBefore, err := os.ReadFile(backup)
			if err != nil || len(backupBefore) == 0 {
				t.Fatalf("backup is unavailable: %v", err)
			}
			recoveryPostgresTool(t, tools, sourceAdmin, "pg_restore", "--no-owner", "--file="+os.DevNull, backup)
			if recoveryPostgresVersion(t, admin) != previousVersion {
				t.Fatal("backup migrated the source")
			}
			sourceAfter := recoveryPostgresCanonicalDump(recoveryPostgresTool(t, tools, sourceAdmin, "pg_dump", "--format=plain", "--no-owner"))
			if !bytes.Equal(sourceBefore, sourceAfter) {
				t.Fatal("verify or backup changed legacy source")
			}
			restored := restoration.Database(t)
			restoreAdmin := restoration.Connection(t, restored, "", "")
			recoveryPostgresTool(t, tools, restoreAdmin, "pg_restore", "--exit-on-error", "--dbname="+restoreAdmin.Database, backup)
			restoreConnection := roleConnection(t, restoration, restored, "detent_migration_v2")
			if recoveryPostgresVersion(t, restored) != previousVersion || !reflect.DeepEqual(hubPostgresMigrationLedger(t, restored), ledger) {
				t.Fatal("backup did not restore the preserved migration state")
			}
			if err := postgres.Migrate(t.Context(), restoreConnection, files); err != nil {
				t.Fatal(err)
			}
			backupAfter, err := os.ReadFile(backup)
			if err != nil || !bytes.Equal(backupBefore, backupAfter) {
				t.Fatalf("restore changed source: %v", err)
			}
			if got := recoveryPostgresVersion(t, restored); got != currentVersion {
				t.Fatalf("migration retry: got=%d want=%d", got, currentVersion)
			}
			runtime := roleConnection(t, restoration, restored, "detent_runtime_v2")
			repository, err := postgres.Open(t.Context(), postgres.Config{Connection: runtime, Pool: postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1}}, files)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := repository.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, organization := range []string{"org_recovery_first", "org_recovery_second"} {
				if err := repository.ReadTenant(t.Context(), tracker.OrganizationID(organization), corestore.Serving, func(r tenantstore.Reader) error {
					project, err := r.Project(t.Context(), "prj_recovery")
					if err == nil && project.Name != "Recovered project" {
						return errors.New("recovered project differs")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRecoveryInterruptedConcurrentIndexMigration(t *testing.T) {
	t.Parallel()
	const earliestTarget int64 = 20261105191146
	allFiles := hubMigrationFiles(t)
	base := migrationsBeforeVersion(t, allFiles, earliestTarget)
	template := pgtest.NewTemplate(func(ctx context.Context, db *sql.DB) error {
		if _, err := db.ExecContext(ctx, postgres.RolesSQL()); err != nil {
			return err
		}
		return nil
	})
	t.Cleanup(func() {
		deadline, ok := t.Deadline()
		if !ok {
			t.Error("PostgreSQL recovery tests require a process deadline")
			return
		}
		ctx, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
		defer cancel()
		if err := template.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name    string
		version int64
		index   string
		overlap bool
	}{
		{
			name:    "20261106233046 claim audit snapshot lookup",
			version: 20261106233046,
			index:   "runner_audit_dispositions_review_lookup",
		},
		{
			name:    "20261106233046 overlapping recovery reruns",
			version: 20261106233046,
			index:   "runner_audit_dispositions_review_lookup",
			overlap: true,
		},
		{
			name:    "20261105191146 audit disposition session lookup",
			version: 20261105191146,
			index:   "runner_audit_dispositions_session_idx",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			admin := template.Database(t)
			migration := roleConnection(t, template, admin, postgres.MigrationRoleName)
			before := base
			if tc.version > earliestTarget {
				before = migrationsBeforeVersion(t, allFiles, tc.version)
			}
			through := migrationsThroughVersion(t, allFiles, tc.version)
			if err := postgres.Migrate(t.Context(), migration, before); err != nil {
				t.Fatal(err)
			}

			admin.SetMaxOpenConns(3)
			const unrelatedIndex = "unrelated_invalid_migration_idx"
			interruptConcurrentIndexBuild(t, admin, unrelatedIndex, func(ctx context.Context) error {
				conn, err := admin.Conn(ctx)
				if err != nil {
					return err
				}
				defer func() { _ = conn.Close() }()
				if _, err := conn.ExecContext(ctx, "SET ROLE "+postgres.MigrationRoleName); err != nil {
					return err
				}
				_, err = conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY "+unrelatedIndex+" ON public.runner_audit_dispositions (id)")
				return err
			})
			assertInvalidMigrationIndex(t, admin, unrelatedIndex)

			interruptConcurrentIndexBuild(t, admin, tc.index, func(ctx context.Context) error {
				return postgres.Migrate(ctx, migration, through)
			})
			assertInvalidMigrationIndex(t, admin, tc.index)

			var applied bool
			if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)", tc.version).Scan(&applied); err != nil {
				t.Fatal(err)
			}
			if applied {
				t.Fatalf("interrupted migration %d should not be recorded as applied", tc.version)
			}

			if tc.overlap {
				runOverlappingMigrate(t, admin, migration, through)
			} else if err := postgres.Migrate(t.Context(), migration, through); err != nil {
				t.Fatalf("rerun after interrupted concurrent index build failed: %v", err)
			}

			var valid, ready bool
			if err := admin.QueryRowContext(t.Context(), `SELECT i.indisvalid, i.indisready
				FROM pg_index i
				JOIN pg_class c ON c.oid = i.indexrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'public' AND c.relname = $1`, tc.index).Scan(&valid, &ready); err != nil {
				t.Fatalf("inspect recovered index %s: %v", tc.index, err)
			}
			if !valid || !ready {
				t.Fatalf("recovered index %s: valid=%t ready=%t, want valid=true ready=true", tc.index, valid, ready)
			}
			assertInvalidMigrationIndex(t, admin, unrelatedIndex)
			if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)", tc.version).Scan(&applied); err != nil {
				t.Fatal(err)
			}
			if !applied {
				t.Fatalf("recovered migration %d not recorded as applied", tc.version)
			}

			ledger := hubPostgresMigrationLedger(t, admin)
			if err := postgres.Migrate(t.Context(), migration, through); err != nil {
				t.Fatalf("subsequent idempotent rerun failed: %v", err)
			}
			if got := hubPostgresMigrationLedger(t, admin); !reflect.DeepEqual(got, ledger) {
				t.Fatalf("subsequent rerun changed migration ledger: got=%+v want=%+v", got, ledger)
			}
			if err := admin.QueryRowContext(t.Context(), `SELECT i.indisvalid, i.indisready
				FROM pg_index i
				JOIN pg_class c ON c.oid = i.indexrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'public' AND c.relname = $1`, tc.index).Scan(&valid, &ready); err != nil {
				t.Fatalf("inspect index %s after second rerun: %v", tc.index, err)
			}
			if !valid || !ready {
				t.Fatalf("index %s after second rerun: valid=%t ready=%t, want valid=true ready=true", tc.index, valid, ready)
			}
			assertInvalidMigrationIndex(t, admin, unrelatedIndex)

			runtime := roleConnection(t, template, admin, postgres.RuntimeRoleName)
			repository, err := postgres.Open(t.Context(), postgres.Config{
				Connection: runtime,
				Pool:       postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1},
			}, through)
			if err != nil {
				t.Fatalf("open schema after recovery: %v", err)
			}
			if err := repository.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("20261106233046 same name invalid index on another table", func(t *testing.T) {
		t.Parallel()
		const targetVersion int64 = 20261106233046
		const targetIndex = "runner_audit_dispositions_review_lookup"
		admin := template.Database(t)
		migration := roleConnection(t, template, admin, postgres.MigrationRoleName)
		before := migrationsBeforeVersion(t, allFiles, targetVersion)
		through := migrationsThroughVersion(t, allFiles, targetVersion)
		if err := postgres.Migrate(t.Context(), migration, before); err != nil {
			t.Fatal(err)
		}

		admin.SetMaxOpenConns(3)
		interruptConcurrentIndexBuild(t, admin, targetIndex, func(ctx context.Context) error {
			conn, err := admin.Conn(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.ExecContext(ctx, "SET ROLE "+postgres.MigrationRoleName); err != nil {
				return err
			}
			_, err = conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY "+targetIndex+" ON public.organizations (organization_id)")
			return err
		})
		assertInvalidMigrationIndex(t, admin, targetIndex)

		err := postgres.Migrate(t.Context(), migration, through)
		var pgerr *pgconn.PgError
		if !errors.As(err, &pgerr) || pgerr.Code != "42P07" {
			t.Fatalf("migrate with same-name invalid index on another table = %v, want duplicate_table (42P07)", err)
		}

		var tableName string
		var valid bool
		if err := admin.QueryRowContext(t.Context(), `SELECT t.relname, i.indisvalid
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_class t ON t.oid = i.indrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1`, targetIndex).Scan(&tableName, &valid); err != nil {
			t.Fatalf("inspect surviving same-name index %s: %v", targetIndex, err)
		}
		if tableName != "organizations" || valid {
			t.Fatalf("same-name index %s: table=%q valid=%t, want table=organizations valid=false", targetIndex, tableName, valid)
		}

		var applied bool
		if err := admin.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)", targetVersion).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		if applied {
			t.Fatalf("migration %d should not be recorded as applied when another table owns the colliding index", targetVersion)
		}
	})
}

func interruptConcurrentIndexBuild(t *testing.T, admin *sql.DB, index string, run func(context.Context) error) {
	t.Helper()
	blocker, err := admin.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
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
		done <- run(runCtx)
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
		err := admin.QueryRowContext(t.Context(), `SELECT pid, phase
			FROM pg_stat_progress_create_index
			WHERE datname = current_database()
			  AND index_relid = to_regclass('public.' || $1)
			  AND phase LIKE 'waiting for%'`, index).Scan(&pid, &phase)
		if err != nil {
			return err
		}
		buildPID = pid
		return nil
	})

	if _, err := admin.ExecContext(t.Context(), "SELECT pg_terminate_backend($1)", buildPID); err != nil {
		t.Fatal(err)
	}
	releaseBlocker()
	err = <-done
	joined = true
	cancelRun()
	var terminated *pgconn.PgError
	if !errors.As(err, &terminated) || terminated.Code != "57P01" {
		t.Fatalf("interrupted concurrent index build %s: expected terminated session (57P01), got %v", index, err)
	}
}

func runOverlappingMigrate(t *testing.T, admin *sql.DB, migration pgtransport.Connection, files fstest.MapFS) {
	t.Helper()
	blocker, err := admin.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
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
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	started2 := false
	joined1 := false
	joined2 := false
	t.Cleanup(func() {
		releaseBlocker()
		cancelRun()
		if !joined1 {
			<-done1
		}
		if started2 && !joined2 {
			<-done2
		}
	})

	go func() {
		done1 <- postgres.Migrate(runCtx, migration, files)
	}()

	var holderPID int
	testenv.WaitUntil(t, t.Context(), func() error {
		var pid int
		err := admin.QueryRowContext(t.Context(), `SELECT pid
			FROM pg_catalog.pg_locks
			WHERE locktype = 'advisory'
			  AND granted
			  AND database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
			LIMIT 1`).Scan(&pid)
		if err != nil {
			return err
		}
		holderPID = pid
		return nil
	})

	started2 = true
	go func() {
		done2 <- postgres.Migrate(runCtx, migration, files)
	}()

	testenv.WaitUntil(t, t.Context(), func() error {
		var waiting bool
		err := admin.QueryRowContext(t.Context(), `SELECT EXISTS(
			SELECT 1 FROM pg_catalog.pg_stat_activity
			WHERE datname = current_database()
			  AND usename = $1
			  AND pid <> $2
			  AND query LIKE '%pg_try_advisory_lock%'
		)`, migration.User, holderPID).Scan(&waiting)
		if err != nil {
			return err
		}
		if !waiting {
			return errors.New("waiting for second migration to contend on advisory lock")
		}
		return nil
	})

	releaseBlocker()
	err1 := <-done1
	joined1 = true
	err2 := <-done2
	joined2 = true
	cancelRun()
	if err1 != nil {
		t.Fatalf("first overlapping migrate failed: %v", err1)
	}
	if err2 != nil {
		t.Fatalf("second overlapping migrate failed: %v", err2)
	}
}

func assertInvalidMigrationIndex(t *testing.T, admin *sql.DB, index string) {
	t.Helper()
	var valid, ready bool
	var owner string
	if err := admin.QueryRowContext(t.Context(), `SELECT i.indisvalid, i.indisready, pg_get_userbyid(c.relowner)
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = $1`, index).Scan(&valid, &ready, &owner); err != nil {
		t.Fatalf("expected invalid index %s: %v", index, err)
	}
	if valid || owner != postgres.MigrationRoleName {
		t.Fatalf("index %s: valid=%t ready=%t owner=%q, want valid=false owner=%q", index, valid, ready, owner, postgres.MigrationRoleName)
	}
}

func migrationsBeforeVersion(t *testing.T, all fstest.MapFS, limit int64) fstest.MapFS {
	t.Helper()
	subset := fstest.MapFS{}
	for name, file := range all {
		version, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if version < limit {
			subset[name] = file
		}
	}
	return subset
}

func migrationsThroughVersion(t *testing.T, all fstest.MapFS, limit int64) fstest.MapFS {
	t.Helper()
	subset := fstest.MapFS{}
	for name, file := range all {
		version, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if version <= limit {
			subset[name] = file
		}
	}
	return subset
}

func recoveryPostgresVersion(t *testing.T, admin *sql.DB) int64 {
	t.Helper()
	var version int64
	if err := admin.QueryRowContext(t.Context(), "SELECT coalesce(max(version_id),0) FROM goose_db_version WHERE is_applied").Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func recoveryPostgresTools(t *testing.T, admin *sql.DB) string {
	t.Helper()
	init, err := exec.LookPath("initdb")
	if err != nil {
		t.Fatal("PostgreSQL fixture tool directory is unavailable")
	}
	init, err = filepath.EvalSymlinks(init)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(init)
	var server int
	if err := admin.QueryRowContext(t.Context(), "SELECT current_setting('server_version_num')::integer / 10000").Scan(&server); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"initdb", "pg_dump", "pg_restore"} {
		path, err := exec.LookPath(filepath.Join(directory, tool))
		if err != nil {
			t.Fatalf("PostgreSQL fixture tool %s is unavailable", tool)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || filepath.Dir(resolved) != directory {
			t.Fatalf("PostgreSQL fixture tool %s is outside its declared directory", tool)
		}
		output, err := exec.CommandContext(t.Context(), resolved, "--version").Output()
		if err != nil || !strings.Contains(string(output), fmt.Sprintf("(PostgreSQL) %d.", server)) {
			t.Fatalf("PostgreSQL fixture tool %s does not match server major %d", tool, server)
		}
	}
	return directory
}

func recoveryPostgresTool(t *testing.T, directory string, connection pgtransport.Connection, tool string, args ...string) []byte {
	t.Helper()
	command := exec.CommandContext(t.Context(), filepath.Join(directory, tool), args...)
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "PG") })
	command.Env = append(environment, "PGHOST="+connection.Host, "PGPORT="+strconv.Itoa(int(connection.Port)), "PGDATABASE="+connection.Database, "PGUSER="+connection.User, "PGPASSWORD="+connection.Password, "PGSSLMODE="+connection.SSLMode)
	var output, diagnostic bytes.Buffer
	command.Stdout, command.Stderr = &output, &diagnostic
	if err := command.Run(); err != nil {
		t.Fatalf("PostgreSQL fixture tool %s failed: %v: %s", tool, err, diagnostic.String())
	}
	return output.Bytes()
}

func recoveryPostgresCanonicalDump(raw []byte) []byte {
	var canonical bytes.Buffer
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("\\restrict ")) || bytes.HasPrefix(line, []byte("\\unrestrict ")) {
			continue
		}
		canonical.Write(line)
		canonical.WriteByte('\n')
	}
	return canonical.Bytes()
}
