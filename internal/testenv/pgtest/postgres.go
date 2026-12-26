package pgtest

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/pgtransport"

	"github.com/google/uuid"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

const Environment = "DETENT_TEST_POSTGRES"
const connectionLimit = 2
const preparedClones = 2
const adminConnectionLimit = preparedClones + 2
const fixtureConnectionBudget = 10
const fixturesPerProcessor = 4
const binaryConnectionHeadroom = 64
const minimumBinaryConnections = 320
const maximumBinaryConnections = 2000

func binaryFixtureBudget() int {
	return runtime.GOMAXPROCS(0) * fixturesPerProcessor
}

func binaryConnectionLimit() int {
	return min(maximumBinaryConnections, max(minimumBinaryConnections, adminConnectionLimit+binaryConnectionHeadroom+binaryFixtureBudget()*fixtureConnectionBudget))
}

var errNotConfigured = errors.New("PostgreSQL 17 or 18 fixtures require DETENT_TEST_POSTGRES=binary or a disposable local postgres:// URL")

var processCluster binaryCluster

type binaryCluster struct {
	mu      sync.Mutex
	owner   *Template
	tempDir string
	once    sync.Once
	server  *server
	err     error
	closed  bool
}

type schemaFingerprint struct {
	classes     int
	attributes  int
	constraints int
	triggers    int
	rls         int
	forceRLS    int
	policies    int
	procs       int
	classACLs   string
	procACLs    string
	schemaACLs  string
	databaseACL string
	gooseLedger string
}

func readSchemaFingerprint(ctx context.Context, db *sql.DB) (schemaFingerprint, error) {
	var fp schemaFingerprint
	var hasGoose bool
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE a.attnum > 0 AND NOT a.attisdropped AND n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_constraint con JOIN pg_namespace n ON n.oid = con.connamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE NOT tg.tgisinternal AND n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relrowsecurity AND n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relforcerowsecurity AND n.nspname NOT IN ('pg_catalog', 'information_schema')),
		(SELECT count(*) FROM pg_policy),
		(SELECT count(*) FROM pg_proc pr JOIN pg_namespace n ON n.oid = pr.pronamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')),
		COALESCE((SELECT md5(string_agg(n.nspname || ':' || c.relname || ':' || c.relowner::text || ':' || COALESCE(c.relacl::text, ''), E'\n' ORDER BY n.nspname, c.relname)) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'), ''),
		COALESCE((SELECT md5(string_agg(n.nspname || ':' || pr.proname || ':' || oidvectortypes(pr.proargtypes) || ':' || pr.proowner::text || ':' || COALESCE(pr.proacl::text, ''), E'\n' ORDER BY n.nspname, pr.proname, oidvectortypes(pr.proargtypes))) FROM pg_proc pr JOIN pg_namespace n ON n.oid = pr.pronamespace WHERE n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'), ''),
		COALESCE((SELECT md5(string_agg(n.nspname || ':' || n.nspowner::text || ':' || COALESCE(n.nspacl::text, ''), E'\n' ORDER BY n.nspname)) FROM pg_namespace n WHERE n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%'), ''),
		(SELECT d.datdba::text || ':' || COALESCE(d.datacl::text, '') FROM pg_database d WHERE d.datname = current_database()),
		to_regclass('public.goose_db_version') IS NOT NULL`).Scan(
		&fp.classes, &fp.attributes, &fp.constraints, &fp.triggers, &fp.rls, &fp.forceRLS, &fp.policies, &fp.procs,
		&fp.classACLs, &fp.procACLs, &fp.schemaACLs, &fp.databaseACL, &hasGoose)
	if err != nil || !hasGoose {
		return fp, err
	}
	err = db.QueryRowContext(ctx, `SELECT COALESCE(md5(string_agg(id::text || ':' || version_id::text || ':' || is_applied::text, E'\n' ORDER BY id)), '') FROM public.goose_db_version`).Scan(&fp.gooseLedger)
	return fp, err
}

type Template struct {
	cluster            *binaryCluster
	once               sync.Once
	migrate            func(context.Context, *sql.DB) error
	reuse              bool
	sharedKey          string
	sharedTemplate     bool
	inspectMu          sync.Mutex
	inspected          atomic.Bool
	reusable           atomic.Bool
	onOwnerBackendWait func()
	truncateSQL        string
	fingerprint        schemaFingerprint
	server             *server
	name               string
	err                error
	prepareMu          sync.Mutex
	prepared           []string
	idle               []string
	preparing          int
	requests           int
	closing            bool
	prepares           sync.WaitGroup
}

type server struct {
	shared bool
	config *pgtransport.Connection
	admin  *sql.DB
	stop   func(context.Context) error
	mu     sync.Mutex
	owned  map[string]struct{}
}

func NewTemplate(migrate func(context.Context, *sql.DB) error) *Template {
	p := &Template{migrate: migrate, cluster: &processCluster}
	processCluster.mu.Lock()
	if processCluster.owner == nil {
		processCluster.owner = p
		processCluster.tempDir = os.TempDir()
	}
	processCluster.mu.Unlock()
	return p
}

func NewPooledTemplate(migrate func(context.Context, *sql.DB) error) *Template {
	p := NewTemplate(migrate)
	p.reuse = true
	return p
}

func NewSharedPooledTemplate(key string, migrate func(context.Context, *sql.DB) error) *Template {
	p := NewPooledTemplate(migrate)
	p.sharedKey = key
	return p
}

func (p *Template) Database(t *testing.T) *sql.DB {
	t.Helper()
	ctx, cancel := testContext(t)
	defer cancel()
	return p.DatabaseContext(ctx, t)
}

func (p *Template) DatabaseContext(ctx context.Context, t testing.TB) *sql.DB {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping PostgreSQL fixture test in -short mode")
	}
	if ctx == nil {
		t.Fatal("PostgreSQL fixtures require an explicit context deadline")
	}
	deadline, ok := ctx.Deadline()
	if !ok || deadline.IsZero() {
		t.Fatal("PostgreSQL fixtures require an explicit context deadline")
	}
	p.once.Do(func() { p.err = p.initialize(ctx, os.Getenv(Environment)) })
	if p.err != nil {
		t.Fatalf("initialize PostgreSQL fixture: %v", p.err)
	}
	db, cleanup, err := p.cloneFor(ctx, t.Failed, func(context.Context, *sql.DB) error { return nil })
	if err != nil {
		t.Fatalf("clone PostgreSQL fixture: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer cancel()
		if err := cleanup(cleanupCtx); err != nil {
			t.Errorf("clean PostgreSQL fixture: %v", err)
		}
	})
	return db
}

func (p *Template) OpenRole(t *testing.T, fixture *sql.DB, role, password string) *sql.DB {
	t.Helper()
	ctx, cancel := testContext(t)
	defer cancel()
	var name string
	if err := fixture.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if p.server == nil {
		t.Fatal("PostgreSQL template is not initialized")
	}
	p.server.mu.Lock()
	_, owned := p.server.owned[name]
	p.server.mu.Unlock()
	if !owned || name == p.name {
		t.Fatal("PostgreSQL role connection requires an owned fixture")
	}
	fixture.SetMaxIdleConns(0)
	fixture.SetMaxOpenConns(1)
	for {
		var connected bool
		if err := p.server.admin.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE datname = $1 AND usename = $2
		)`, name, p.server.config.User).Scan(&connected); err != nil {
			t.Fatalf("wait for PostgreSQL fixture owner backends: %v", err)
		}
		if !connected {
			break
		}
		if p.onOwnerBackendWait != nil {
			p.onOwnerBackendWait()
		}
	}
	config := p.server.config.Clone()
	config.Database, config.User, config.Password = name, role, password
	connector, err := fixtureConnector(config)
	if err != nil {
		t.Fatal("configure PostgreSQL fixture role connector")
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close PostgreSQL fixture role connection: %v", err)
		}
	})
	if err := db.PingContext(ctx); err != nil {
		var pgerr *pgconn.PgError
		if errors.As(err, &pgerr) {
			t.Fatalf("connect PostgreSQL fixture role: SQLSTATE %s", pgerr.Code)
		}
		t.Fatal("connect PostgreSQL fixture role")
	}
	return db
}

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	deadline, ok := t.Deadline()
	if !ok {
		t.Fatal("PostgreSQL fixtures require a nonzero go test -timeout")
	}
	return context.WithDeadline(context.WithoutCancel(t.Context()), deadline)
}

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(context.WithoutCancel(ctx), deadline)
	}
	return context.WithCancel(context.WithoutCancel(ctx))
}

func (p *Template) initialize(ctx context.Context, selection string) (resultErr error) {
	var s *server
	var err error
	if selection == "binary" && p.sharedKey != "" {
		if snapServer, snapName, ok, snapErr := p.tryOpenSnapshot(ctx); snapErr == nil && ok {
			p.server = snapServer
			p.name = snapName
			p.sharedTemplate = true
			return nil
		}
	}
	if selection == "binary" {
		s, err = p.cluster.open(ctx)
	} else {
		s, err = openServer(ctx, selection)
	}
	if err != nil {
		return err
	}
	p.server = s
	complete := false
	defer func() {
		if !complete {
			cleanupCtx, cancel := cleanupContext(ctx)
			defer cancel()
			resultErr = errors.Join(resultErr, p.closeDatabases(cleanupCtx))
		}
	}()
	if selection != "binary" && p.sharedKey != "" {
		name, err := s.ensureSharedTemplate(ctx, p.sharedKey, p.migrate)
		if err != nil {
			return err
		}
		p.name = name
		p.sharedTemplate = true
		complete = true
		return nil
	}
	name, err := s.create(ctx, "template0")
	if err != nil {
		return err
	}
	p.name = name
	db, err := s.database(name)
	if err != nil {
		return err
	}
	defer db.Close()
	err = db.PingContext(ctx)
	if err == nil {
		err = p.migrate(ctx, db)
	}
	if err == nil && p.reuse {
		err = p.inspectReusableTables(ctx, db)
	}
	if err = errors.Join(err, db.Close()); err != nil {
		return fmt.Errorf("migrate PostgreSQL template: %w", err)
	}
	_, err = s.admin.ExecContext(ctx, "ALTER DATABASE "+identifier(name)+" ALLOW_CONNECTIONS false")
	complete = err == nil
	return err
}

func sharedTemplateLockID(name string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("detent:pgtest:shared:" + name))
	return int64(h.Sum64())
}

func (s *server) ensureSharedTemplate(ctx context.Context, key string, migrate func(context.Context, *sql.DB) error) (_ string, resultErr error) {
	name := "detent_tpl_" + key
	lockID := sharedTemplateLockID(name)
	conn, err := s.admin.Conn(ctx)
	if err != nil {
		return "", fmt.Errorf("acquire shared template admin connection: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, conn.Close())
	}()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		return "", fmt.Errorf("lock shared PostgreSQL template: %w", err)
	}
	defer func() {
		unlockCtx, cancel := cleanupContext(ctx)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", lockID); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return "", fmt.Errorf("check shared PostgreSQL template: %w", err)
	}
	if exists {
		return name, nil
	}
	if _, err := conn.ExecContext(ctx, "CREATE DATABASE "+identifier(name)+" TEMPLATE template0 STRATEGY FILE_COPY"+fmt.Sprintf(" CONNECTION LIMIT %d", connectionLimit)); err != nil {
		return "", fmt.Errorf("create shared PostgreSQL template: %w", err)
	}
	dropOnFailure := func(cause error) error {
		cleanupCtx, cancel := cleanupContext(ctx)
		defer cancel()
		_, dropErr := conn.ExecContext(cleanupCtx, "DROP DATABASE IF EXISTS "+identifier(name)+" WITH (FORCE)")
		return errors.Join(cause, dropErr)
	}
	db, err := s.database(name)
	if err != nil {
		return "", dropOnFailure(err)
	}
	err = db.PingContext(ctx)
	if err == nil {
		err = migrate(ctx, db)
	}
	if err = errors.Join(err, db.Close()); err != nil {
		return "", dropOnFailure(fmt.Errorf("migrate shared PostgreSQL template: %w", err))
	}
	if _, err := conn.ExecContext(ctx, "ALTER DATABASE "+identifier(name)+" ALLOW_CONNECTIONS false"); err != nil {
		return "", dropOnFailure(fmt.Errorf("seal shared PostgreSQL template: %w", err))
	}
	return name, nil
}

func (p *Template) inspectReusableTables(ctx context.Context, db *sql.DB) error {
	if !p.reuse || p.inspected.Load() {
		return nil
	}
	p.inspectMu.Lock()
	defer p.inspectMu.Unlock()
	if p.inspected.Load() {
		return nil
	}
	if _, err := db.ExecContext(ctx, "RESET ROLE"); err != nil {
		return err
	}
	var tableCount int
	var hasRows bool
	err := db.QueryRowContext(ctx, `SELECT count(*), bool_or(pg_relation_size(c.oid) > 0)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r'
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND c.relname <> 'goose_db_version'`).Scan(&tableCount, &hasRows)
	if err != nil {
		return err
	}
	if tableCount == 0 {
		p.reusable.Store(false)
		p.inspected.Store(true)
		return nil
	}
	if hasRows {
		rows, err := db.QueryContext(ctx, `SELECT n.nspname, c.relname
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind = 'r'
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND c.relname <> 'goose_db_version'
			  AND pg_relation_size(c.oid) > 0`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var nonEmptyTables []string
		for rows.Next() {
			var schema, table string
			if err := rows.Scan(&schema, &table); err != nil {
				return err
			}
			nonEmptyTables = append(nonEmptyTables, pgx.Identifier{schema, table}.Sanitize())
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, table := range nonEmptyTables {
			var nonEmpty bool
			if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+")").Scan(&nonEmpty); err != nil {
				return err
			}
			if nonEmpty {
				p.reusable.Store(false)
				p.inspected.Store(true)
				return nil
			}
		}
	}
	fp, err := readSchemaFingerprint(ctx, db)
	if err != nil {
		return err
	}
	p.fingerprint = fp
	p.truncateSQL = `DO $$
DECLARE
	r record;
BEGIN
	SET LOCAL session_replication_role = replica;
	FOR r IN
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r'
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND c.relname <> 'goose_db_version'
		  AND pg_relation_size(c.oid) > 0
	LOOP
		EXECUTE format('DELETE FROM %I.%I', r.nspname, r.relname);
	END LOOP;
	FOR r IN
		SELECT schemaname, sequencename, start_value
		FROM pg_sequences
		WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
		  AND sequencename <> 'goose_db_version_id_seq'
		  AND last_value IS NOT NULL
	LOOP
		PERFORM setval(format('%I.%I', r.schemaname, r.sequencename), r.start_value, false);
	END LOOP;
END
$$`
	p.reusable.Store(true)
	p.inspected.Store(true)
	return nil
}

func (p *Template) clone(ctx context.Context, setup func(context.Context, *sql.DB) error) (*sql.DB, func(context.Context) error, error) {
	return p.cloneFor(ctx, nil, setup)
}

func (p *Template) cloneFor(ctx context.Context, failed func() bool, setup func(context.Context, *sql.DB) error) (_ *sql.DB, _ func(context.Context) error, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var name string
	var ok bool
	var err error
	if p.reuse {
		name, ok = p.takeIdle()
	}
	if !ok {
		name, ok = p.takePrepared()
	}
	if !ok {
		name, err = p.server.create(ctx, p.name)
	}
	if !p.reuse {
		p.prepare(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	db, err := p.server.database(name)
	if err != nil {
		cleanupCtx, cancel := cleanupContext(ctx)
		defer cancel()
		return nil, nil, errors.Join(err, p.server.drop(cleanupCtx, name))
	}
	cleanup := func(ctx context.Context) error {
		closeErr := db.Close()
		if p.reuse && closeErr == nil && (failed == nil || !failed()) {
			if p.resetAndReturn(ctx, name) {
				return nil
			}
		}
		return errors.Join(closeErr, p.server.drop(ctx, name))
	}
	complete := false
	defer func() {
		if !complete {
			cleanupCtx, cancel := cleanupContext(ctx)
			defer cancel()
			resultErr = errors.Join(resultErr, db.Close(), p.server.drop(cleanupCtx, name))
		}
	}()
	err = db.PingContext(ctx)
	if err == nil && p.reuse {
		err = p.inspectReusableTables(ctx, db)
	}
	if err == nil {
		err = setup(ctx, db)
	}
	if err != nil {
		return nil, nil, err
	}
	complete = true
	return db, cleanup, nil
}

func (p *Template) takePrepared() (string, bool) {
	p.prepareMu.Lock()
	defer p.prepareMu.Unlock()
	if len(p.prepared) == 0 {
		return "", false
	}
	name := p.prepared[0]
	p.prepared = p.prepared[1:]
	return name, true
}

func (p *Template) prepare(ctx context.Context) {
	p.prepareMu.Lock()
	defer p.prepareMu.Unlock()
	server, template := p.server, p.name
	p.requests++
	for p.requests > 1 && !p.closing && len(p.prepared)+p.preparing < preparedClones {
		p.preparing++
		p.prepares.Go(func() {
			createCtx, cancel := cleanupContext(ctx)
			defer cancel()
			name, err := server.create(createCtx, template)
			p.prepareMu.Lock()
			defer p.prepareMu.Unlock()
			p.preparing--
			if err == nil {
				p.prepared = append(p.prepared, name)
			}
		})
	}
}

func (p *Template) takeIdle() (string, bool) {
	p.prepareMu.Lock()
	defer p.prepareMu.Unlock()
	if len(p.idle) == 0 {
		return "", false
	}
	last := len(p.idle) - 1
	name := p.idle[last]
	p.idle = p.idle[:last]
	return name, true
}

func (p *Template) resetAndReturn(ctx context.Context, name string) bool {
	p.prepareMu.Lock()
	closing := p.closing
	p.prepareMu.Unlock()
	if closing || !p.reusable.Load() || p.server == nil {
		return false
	}
	if _, err := p.server.admin.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name); err != nil {
		return false
	}
	if _, err := p.server.admin.ExecContext(ctx, "ALTER DATABASE "+identifier(name)+fmt.Sprintf(" CONNECTION LIMIT %d", connectionLimit)); err != nil {
		return false
	}
	if _, err := p.server.admin.ExecContext(ctx, "ALTER DATABASE "+identifier(name)+" RESET ALL"); err != nil {
		return false
	}
	db, err := p.server.database(name)
	if err != nil {
		return false
	}
	fp, err := readSchemaFingerprint(ctx, db)
	if err != nil || fp != p.fingerprint {
		_ = db.Close()
		return false
	}
	_, err = db.ExecContext(ctx, p.truncateSQL)
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		return false
	}
	p.prepareMu.Lock()
	defer p.prepareMu.Unlock()
	if p.closing {
		return false
	}
	p.idle = append(p.idle, name)
	return true
}

func (p *Template) stopPreparing() {
	p.prepareMu.Lock()
	p.closing = true
	p.prepared = nil
	p.idle = nil
	p.prepareMu.Unlock()
	p.prepares.Wait()
}

func (p *Template) Close(ctx context.Context) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	return errors.Join(p.closeDatabases(ctx), p.cluster.close(ctx, p))
}

func (p *Template) closeDatabases(ctx context.Context) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	p.stopPreparing()
	if p.server == nil {
		return nil
	}
	var err error
	p.server.mu.Lock()
	names := make([]string, 0, len(p.server.owned))
	for name := range p.server.owned {
		if name != p.name {
			names = append(names, name)
		}
	}
	p.server.mu.Unlock()
	if len(names) > 0 {
		workers := min(adminConnectionLimit, len(names))
		work := make(chan string, len(names))
		for _, name := range names {
			work <- name
		}
		close(work)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				var workerErr error
				for name := range work {
					workerErr = errors.Join(workerErr, p.server.drop(ctx, name))
				}
				errs[i] = workerErr
			})
		}
		wg.Wait()
		err = errors.Join(errs...)
	}
	if p.name != "" {
		if !p.sharedTemplate {
			err = errors.Join(err, p.server.drop(ctx, p.name))
		}
		p.name = ""
	}
	if !p.server.shared {
		err = errors.Join(err, p.server.admin.Close(), p.server.stop(ctx))
	}
	p.server = nil
	return err
}

func (s *server) database(name string) (*sql.DB, error) {
	config := s.config.Clone()
	config.Database = name
	connector, err := fixtureConnector(config)
	if err != nil {
		return nil, fmt.Errorf("configure PostgreSQL fixture connector: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(connectionLimit)
	db.SetMaxIdleConns(connectionLimit)
	return db, nil
}

func identifier(name string) string {
	var quoted bytes.Buffer
	quoted.WriteString(pgx.Identifier{name}.Sanitize())
	return quoted.String()
}

func (s *server) create(ctx context.Context, template string) (string, error) {
	name := "detent_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.mu.Lock()
	s.owned[name] = struct{}{}
	s.mu.Unlock()
	_, err := s.admin.ExecContext(ctx, "CREATE DATABASE "+identifier(name)+" TEMPLATE "+identifier(template)+fmt.Sprintf(" STRATEGY FILE_COPY CONNECTION LIMIT %d", connectionLimit))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			s.mu.Lock()
			delete(s.owned, name)
			s.mu.Unlock()
			return "", fmt.Errorf("create PostgreSQL fixture: %w", err)
		}
		cleanupCtx, cancel := cleanupContext(ctx)
		defer cancel()
		return "", errors.Join(err, s.drop(cleanupCtx, name))
	}
	return name, nil
}

func (s *server) drop(ctx context.Context, name string) error {
	s.mu.Lock()
	_, owned := s.owned[name]
	s.mu.Unlock()
	if !owned {
		return errors.New("refuse to drop a PostgreSQL database not owned by this fixture")
	}
	_, err := s.admin.ExecContext(ctx, "DROP DATABASE IF EXISTS "+identifier(name)+" WITH (FORCE)")
	if err == nil {
		s.mu.Lock()
		delete(s.owned, name)
		s.mu.Unlock()
	}
	return err
}

func connectionConfig(selection string) (*pgtransport.Connection, error) {
	u, err := url.Parse(selection)
	if err != nil || u == nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.User == nil || u.User.Username() == "" || u.Fragment != "" {
		return nil, errors.New("PostgreSQL fixture requires a local postgres://user:password@127.0.0.1:port/postgres URL")
	}
	host := u.Hostname()
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL fixture URL parameters")
	}
	socket := query.Get("host")
	if u.RawQuery != "" && (len(query) != 1 || len(query["host"]) != 1 || !filepath.IsAbs(socket)) {
		return nil, errors.New("PostgreSQL fixture URL permits only an absolute Unix socket host parameter")
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("PostgreSQL fixtures refuse non-loopback hosts")
	}
	if u.Port() == "" {
		return nil, errors.New("PostgreSQL fixture URL requires an explicit port")
	}
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PG") && value != "" {
			return nil, fmt.Errorf("unset ambient PostgreSQL setting %s for isolated fixtures", key)
		}
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL fixture port")
	}
	password, present := u.User.Password()
	if !present || password == "" {
		password = "detent-test-only"
	}
	if socket != "" {
		host = socket
	}
	return &pgtransport.Connection{
		Host:     host,
		Port:     uint16(port),
		Database: "postgres",
		User:     u.User.Username(),
		Password: password,
		SSLMode:  "disable",
	}, nil
}

func openServer(ctx context.Context, selection string) (_ *server, resultErr error) {
	return openServerAt(ctx, selection, os.TempDir())
}

func openServerAt(ctx context.Context, selection, tempDir string) (_ *server, resultErr error) {
	if selection == "" {
		return nil, errNotConfigured
	}
	stop := func(context.Context) error { return nil }
	disposable := selection == "binary"
	if disposable {
		var err error
		selection, stop, err = startBinary(ctx, tempDir, checkBinaryIPC)
		if err != nil {
			return nil, err
		}
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, stop(ctx))
		}
	}()
	config, err := connectionConfig(selection)
	if err != nil {
		return nil, err
	}
	s := &server{config: config, stop: stop, owned: make(map[string]struct{})}
	s.admin, err = s.database("postgres")
	if err != nil {
		return nil, err
	}
	s.admin.SetMaxOpenConns(adminConnectionLimit)
	s.admin.SetMaxIdleConns(adminConnectionLimit)
	var version int
	if err := s.admin.QueryRowContext(ctx, "SHOW server_version_num").Scan(&version); err != nil {
		s.admin.Close()
		return nil, errors.New("connect to configured local PostgreSQL fixture server failed")
	}
	major := version / 10000
	if major != 17 && major != 18 {
		s.admin.Close()
		return nil, fmt.Errorf("PostgreSQL fixture requires version 17 or 18, got %d", major)
	}
	if disposable && major >= 18 {
		if _, err := s.admin.ExecContext(ctx, "ALTER DATABASE postgres SET file_copy_method = 'clone'"); err == nil {
			if err := s.admin.Close(); err != nil {
				return nil, err
			}
			if s.admin, err = s.database("postgres"); err != nil {
				return nil, err
			}
			s.admin.SetMaxOpenConns(adminConnectionLimit)
			s.admin.SetMaxIdleConns(adminConnectionLimit)
		}
	}
	return s, nil
}

const maxSocketDirectoryLength = 64

func socketParent(dir string) string {
	if len(dir) <= maxSocketDirectoryLength {
		return dir
	}
	return "/tmp"
}

func startBinary(ctx context.Context, tempDir string, checkIPC func() error) (_ string, _ func(context.Context) error, resultErr error) {
	if err := checkIPC(); err != nil {
		return "", nil, fmt.Errorf("native PostgreSQL requires System V shared memory (set %s to a disposable loopback PostgreSQL URL): %w", Environment, err)
	}
	dir, err := os.MkdirTemp(tempDir, "pg-")
	if err != nil {
		return "", nil, err
	}
	socketDir, err := os.MkdirTemp(socketParent(tempDir), "pgs-")
	if err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, os.RemoveAll(dir), os.RemoveAll(socketDir))
		}
	}()
	init := exec.CommandContext(ctx, "initdb", "-D", "data", "-U", "detent_test", "--auth=trust", "--no-locale", "--encoding=UTF8")
	init.Dir = dir
	init.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "TMPDIR=" + tempDir}
	procgroup.Configure(ctx, init)
	if output, err := init.CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("initialize disposable PostgreSQL: %w: %s", err, output)
	}
	lifetime, owner, err := os.Pipe()
	if err != nil {
		return "", nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, lifetime.Close()) }()
	processCtx, cancel := cleanupContext(ctx)
	const supervise = `
exec 3<&0
"$@" < /dev/null 3<&- &
postmaster=$!
(
	while IFS= read -r mode; do
		if [ "$mode" = fast ]; then
			kill -INT "$postmaster" 2>/dev/null
		fi
	done
	kill -TERM "$postmaster" 2>/dev/null
	kill -QUIT "$postmaster" 2>/dev/null
) <&3 3<&- &
watchdog=$!
exec 3<&-
wait "$postmaster"
status=$?
kill -TERM "$watchdog" 2>/dev/null
wait "$watchdog" 2>/dev/null
exit "$status"
`
	cmd := exec.CommandContext(processCtx, "/bin/sh")
	cmd.Args = []string{"/bin/sh", "-c", supervise, "pgtest", "postgres", "-D", "data", "-h", "", "-k", socketDir, "-c", "lc_messages=C", "-c", "logging_collector=off", "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "autovacuum=off", "-c", "wal_level=minimal", "-c", "max_wal_senders=0", "-c", "max_locks_per_transaction=256", "-c", "checkpoint_timeout=1h", "-c", "max_wal_size=4GB", "-c", "max_connections=" + strconv.Itoa(binaryConnectionLimit())}
	cmd.Dir = dir
	cmd.Env = init.Env
	cmd.Stdin = lifetime
	procgroup.Configure(processCtx, cmd)
	cmd.Cancel = func() error {
		if err := owner.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			return err
		}
		return nil
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return "", nil, errors.Join(err, owner.Close())
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, errors.Join(err, owner.Close())
	}
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(drainStderr(stderr, ready), cmd.Wait())
	}()
	stop := func(ctx context.Context) error {
		ctx, finish := cleanupContext(ctx)
		defer finish()
		defer cancel()
		_, writeErr := io.WriteString(owner, "fast\n")
		select {
		case err := <-done:
			return errors.Join(writeErr, owner.Close(), err, os.RemoveAll(dir), os.RemoveAll(socketDir))
		case <-ctx.Done():
			cancel()
			<-done
			return errors.Join(ctx.Err(), os.RemoveAll(dir), os.RemoveAll(socketDir))
		}
	}
	select {
	case <-ready:
		return "postgres://detent_test@127.0.0.1:5432/postgres?host=" + url.QueryEscape(socketDir), stop, nil
	case err := <-done:
		cancel()
		return "", nil, errors.Join(fmt.Errorf("disposable PostgreSQL exited before readiness: %w", err), owner.Close())
	case <-ctx.Done():
		return "", nil, errors.Join(ctx.Err(), stop(ctx))
	}
}

func drainStderr(stderr io.Reader, ready chan struct{}) error {
	reader := bufio.NewReader(stderr)
	var startupFailure string
	for {
		line, err := reader.ReadSlice('\n')
		if startupFailure == "" && (bytes.Contains(line, []byte("FATAL:")) || bytes.Contains(line, []byte("PANIC:"))) {
			startupFailure = strings.TrimSpace(string(line[:min(len(line), 4096)]))
		}
		if bytes.Contains(line, []byte("database system is ready to accept connections")) {
			close(ready)
			_, err := io.Copy(io.Discard, reader)
			return err
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if startupFailure != "" {
				return errors.New(startupFailure)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func fixtureConnector(connection pgtransport.Connection) (driver.Connector, error) {
	config, err := connection.PoolConfig()
	if err != nil {
		return nil, err
	}
	return stdlib.GetConnector(*config.ConnConfig), nil
}

func (c *binaryCluster) open(ctx context.Context) (*server, error) {
	c.once.Do(func() {
		tempDir := c.tempDir
		if tempDir == "" {
			tempDir = os.TempDir()
		}
		c.server, c.err = openServerAt(ctx, "binary", tempDir)
	})
	if c.err != nil {
		return nil, c.err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("disposable PostgreSQL cluster is closed")
	}
	return &server{config: c.server.config, admin: c.server.admin, shared: true, owned: make(map[string]struct{})}, nil
}

func (c *binaryCluster) close(ctx context.Context, owner *Template) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owner != owner {
		return nil
	}
	c.once.Do(func() { c.err = errors.New("disposable PostgreSQL cluster is closed") })
	if c.server == nil || c.closed {
		return nil
	}
	c.closed = true
	return errors.Join(c.server.admin.Close(), c.server.stop(ctx))
}
