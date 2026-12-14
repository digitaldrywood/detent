package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io/fs"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/conversationrecords"
	"github.com/digitaldrywood/detent/internal/pgtransport"

	"github.com/pressly/goose/v3"
)

type Config struct {
	Connection              pgtransport.Connection
	Pool                    PoolConfig
	LeaseClock              func() time.Time
	ObserveSchemaValidation func(bool)
}

var ErrConnectionConfig = errors.New("PostgreSQL requires an explicit host, port, database, user and TLS mode without session overrides or credential discovery")
var ErrMigrationRole = errors.New("PostgreSQL migration role must have separate unprivileged authority")
var ErrSchema = errors.New("PostgreSQL schema does not match this Detent version")
var errMigrationSessionLost = errors.New("PostgreSQL migration session lost")

func Open(ctx context.Context, cfg Config, migrations fs.FS) (*Repository, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config, err := nativeConfig(cfg.Connection, "")
	if err != nil {
		return nil, err
	}
	config.MaxConns = int32(cfg.Pool.MaxConnections)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	repository, err := NewRepository(ctx, pool, cfg.Pool, cfg.LeaseClock)
	if err == nil {
		err = func() error {
			if observe := cfg.ObserveSchemaValidation; observe != nil {
				observe(true)
				defer observe(false)
			}
			return validateNativeSchema(ctx, pool, migrations)
		}()
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		pool.Close()
		return nil, mapError(ctx, err)
	}
	return repository, nil
}

func nativeConfig(connection pgtransport.Connection, role string) (*pgxpool.Config, error) {
	config, err := connection.PoolConfig()
	if err != nil {
		return nil, ErrConnectionConfig
	}
	if role != "" {
		config.ConnConfig.RuntimeParams["search_path"] = "public, pg_catalog"
		config.ConnConfig.RuntimeParams["role"] = role
	}
	return config, nil
}

type singleSessionConnector struct {
	base      driver.Connector
	connected atomic.Bool
}

func (c *singleSessionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if !c.connected.CompareAndSwap(false, true) {
		return nil, errMigrationSessionLost
	}
	return c.base.Connect(ctx)
}

func (c *singleSessionConnector) Driver() driver.Driver {
	return c.base.Driver()
}

func openMigrationPool(connection pgtransport.Connection, role string) (*sql.DB, error) {
	config, err := nativeConfig(connection, role)
	if err != nil {
		return nil, err
	}
	pool := sql.OpenDB(&singleSessionConnector{base: stdlib.GetConnector(*config.ConnConfig)})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	pool.SetConnMaxLifetime(0)
	pool.SetConnMaxIdleTime(0)
	return pool, nil
}

func ValidateSchema(ctx context.Context, pool *pgxpool.Pool, migrations fs.FS) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pool == nil {
		return ErrSchema
	}
	return mapError(ctx, validateNativeSchema(ctx, pool, migrations))
}

func validateNativeSchema(ctx context.Context, pool *pgxpool.Pool, migrations fs.FS) error {
	if migrations == nil {
		return ErrSchema
	}
	var expected []int64
	entries, err := fs.ReadDir(RoleMigrations(migrations), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if len(name) < 15 || !strings.HasSuffix(name, ".sql") {
			continue
		}
		version, err := strconv.ParseInt(strings.SplitN(name, "_", 2)[0], 10, 64)
		if err != nil {
			return ErrSchema
		}
		expected = append(expected, version)
	}
	if len(expected) == 0 {
		return ErrSchema
	}
	for _, migration := range ConversationMigrations(migrations) {
		expected = append(expected, migration.Version)
	}
	slices.Sort(expected)
	var owned bool
	if err := pool.QueryRow(ctx, `SELECT pg_get_userbyid(relowner) = 'detent_migration_v2' FROM pg_class WHERE oid = 'public.goose_db_version'::regclass`).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return ErrSchema
	}
	rows, err := pool.Query(ctx, `SELECT version_id FROM (SELECT version_id,is_applied,ROW_NUMBER() OVER(PARTITION BY version_id ORDER BY id DESC) AS state_rank FROM public.goose_db_version WHERE version_id>0) AS migration_state WHERE state_rank=1 AND is_applied ORDER BY version_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	actual, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	if !slices.Equal(actual, expected) {
		return ErrSchema
	}
	return nil
}

func migrationProvider(pool *sql.DB, migrations fs.FS) (*goose.Provider, error) {
	if migrations == nil {
		return nil, ErrSchema
	}
	return goose.NewProvider(goose.DialectPostgres, pool, RoleMigrations(migrations),
		goose.WithGoMigrations(ConversationMigrations(migrations)...), goose.WithDisableGlobalRegistry(true), goose.WithAllowOutofOrder(true), goose.WithSlog(slog.New(slog.DiscardHandler)))
}

func validateSchema(ctx context.Context, pool *sql.DB, migrations fs.FS) error {
	provider, err := migrationProvider(pool, migrations)
	if err != nil {
		return err
	}
	sources := provider.ListSources()
	if len(sources) == 0 {
		return ErrSchema
	}
	var owned bool
	if err := pool.QueryRowContext(ctx, `SELECT pg_get_userbyid(relowner) = 'detent_migration_v2'
		FROM pg_class WHERE oid = 'public.goose_db_version'::regclass`).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return ErrSchema
	}
	rows, err := pool.QueryContext(ctx, `SELECT version_id FROM (
		SELECT version_id, is_applied, ROW_NUMBER() OVER (PARTITION BY version_id ORDER BY id DESC) AS state_rank
		FROM public.goose_db_version WHERE version_id > 0
	) AS migration_state WHERE state_rank = 1 AND is_applied ORDER BY version_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var actual []int64
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return err
		}
		actual = append(actual, version)
		if len(actual) > len(sources) {
			return ErrSchema
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	expected := make([]int64, len(sources))
	for i, source := range sources {
		expected[i] = source.Version
	}
	if !slices.Equal(actual, expected) {
		return ErrSchema
	}
	return nil
}

func Migrate(ctx context.Context, connection pgtransport.Connection, migrations fs.FS, sources ...ConversationHistoryImportSource) error {
	return migrate(ctx, connection, migrations, nil, sources...)
}

func migrate(ctx context.Context, connection pgtransport.Connection, migrations fs.FS, beforeDrop func(context.Context) error, sources ...ConversationHistoryImportSource) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	pool, err := openMigrationPool(connection, MigrationRoleName)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, pool.Close()) }()
	var allowed bool
	err = pool.QueryRowContext(ctx, `SELECT pg_has_role(session_user, $1, 'MEMBER')
		AND NOT pg_has_role(session_user, $2, 'MEMBER')
		AND NOT pg_has_role(session_user, $3, 'MEMBER')
		AND NOT EXISTS (SELECT 1 FROM pg_roles r
			WHERE (r.rolname = session_user OR pg_has_role(session_user, r.oid, 'MEMBER'))
			AND (r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication))`, MigrationRoleName, RuntimeRoleName, PlatformRoleName).Scan(&allowed)
	if err != nil {
		return mapError(ctx, err)
	}
	if !allowed {
		return ErrMigrationRole
	}
	if err := acquireMigrationLock(ctx, pool); err != nil {
		return mapError(ctx, err)
	}
	defer func() {
		if result != nil {
			return
		}
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, unlockErr := pool.ExecContext(unlockCtx, `SELECT pg_catalog.pg_advisory_unlock(pg_catalog.hashtextextended($1, 0))`, migrateAdvisoryLockKey)
		result = errors.Join(result, unlockErr)
	}()
	provider, err := migrationProvider(pool, migrations)
	if err != nil {
		return err
	}
	if err := dropInvalidMigrationIndexes(ctx, pool, provider, migrations, beforeDrop); err != nil {
		return mapError(ctx, err)
	}
	if len(sources) > 0 {
		if len(ConversationMigrations(migrations)) == 0 {
			return ErrSchema
		}
		if _, err := provider.UpTo(ctx, conversationrecords.ContinuationBackfillVersion-1); err != nil {
			return mapError(ctx, err)
		}
		var recovered bool
		if err := pool.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=$1 AND is_applied)`, conversationrecords.ContinuationBackfillVersion).Scan(&recovered); err != nil {
			return mapError(ctx, err)
		}
		if !recovered {
			if err := conversationrecords.PrepareContinuationSources(ctx, pool, sources); err != nil {
				return mapError(ctx, err)
			}
		}
	}
	_, err = provider.Up(ctx)
	return mapError(ctx, err)
}

const migrateAdvisoryLockKey = "detent.hubserver.postgres.migrate"

func acquireMigrationLock(ctx context.Context, pool *sql.DB) error {
	const retryInterval = 50 * time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		var acquired bool
		if err := pool.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_lock(pg_catalog.hashtextextended($1, 0))`, migrateAdvisoryLockKey).Scan(&acquired); err != nil {
			return err
		}
		if acquired {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(retryInterval)
		} else {
			timer.Reset(retryInterval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

type invalidMigrationIndex struct {
	schema string
	table  string
	name   string
}

func dropInvalidMigrationIndexes(ctx context.Context, pool *sql.DB, provider *goose.Provider, migrations fs.FS, beforeDrop func(context.Context) error) error {
	indexes, err := invalidMigrationIndexes(ctx, pool)
	if err != nil || len(indexes) == 0 {
		return err
	}
	pending, err := pendingConcurrentMigrationIndexes(ctx, provider, migrations)
	if err != nil || len(pending) == 0 {
		return err
	}
	var targets []invalidMigrationIndex
	for _, index := range indexes {
		if _, ok := pending[index]; ok {
			targets = append(targets, index)
		}
	}
	if len(targets) == 0 {
		return nil
	}
	if beforeDrop != nil {
		if err := beforeDrop(ctx); err != nil {
			return err
		}
	}
	for _, index := range targets {
		var statement strings.Builder
		statement.WriteString("DROP INDEX CONCURRENTLY IF EXISTS ")
		statement.WriteString(pgx.Identifier{index.schema, index.name}.Sanitize())
		if _, err := pool.ExecContext(ctx, statement.String()); err != nil {
			return err
		}
	}
	return nil
}

func pendingConcurrentMigrationIndexes(ctx context.Context, provider *goose.Provider, migrations fs.FS) (map[invalidMigrationIndex]struct{}, error) {
	statuses, err := provider.Status(ctx)
	if err != nil {
		return nil, err
	}
	pending := make(map[invalidMigrationIndex]struct{})
	for _, status := range statuses {
		if status.State != goose.StatePending || status.Source == nil || status.Source.Type != goose.TypeSQL || status.Source.Path == "" {
			continue
		}
		contents, err := fs.ReadFile(migrations, status.Source.Path)
		if err != nil {
			return nil, err
		}
		for _, index := range concurrentIndexesInMigrationUp(string(contents)) {
			pending[index] = struct{}{}
		}
	}
	return pending, nil
}

type sqlToken struct {
	value  string
	quoted bool
}

func concurrentIndexesInMigrationUp(migrationSQL string) []invalidMigrationIndex {
	upSQL := migrationUpSection(migrationSQL)
	tokens := scanSQLTokens(upSQL)
	var indexes []invalidMigrationIndex
	for i := range tokens {
		if !isSQLKeyword(tokens[i], "create") {
			continue
		}
		j := i + 1
		if j < len(tokens) && isSQLKeyword(tokens[j], "unique") {
			j++
		}
		if j+1 >= len(tokens) || !isSQLKeyword(tokens[j], "index") || !isSQLKeyword(tokens[j+1], "concurrently") {
			continue
		}
		j += 2
		if j+2 < len(tokens) && isSQLKeyword(tokens[j], "if") && isSQLKeyword(tokens[j+1], "not") && isSQLKeyword(tokens[j+2], "exists") {
			j += 3
		}
		if j >= len(tokens) || isSQLKeyword(tokens[j], "on") || !isSQLIdentifier(tokens[j]) {
			continue
		}
		name := tokens[j].value
		j++
		if j >= len(tokens) || !isSQLKeyword(tokens[j], "on") {
			continue
		}
		j++
		if j < len(tokens) && isSQLKeyword(tokens[j], "only") {
			j++
		}
		if j >= len(tokens) || !isSQLIdentifier(tokens[j]) {
			continue
		}
		schema := "public"
		table := tokens[j].value
		if j+2 < len(tokens) && !tokens[j+1].quoted && tokens[j+1].value == "." {
			if !isSQLIdentifier(tokens[j+2]) {
				continue
			}
			schema = tokens[j].value
			table = tokens[j+2].value
		}
		indexes = append(indexes, invalidMigrationIndex{schema: schema, table: table, name: name})
	}
	return indexes
}

func migrationUpSection(migrationSQL string) string {
	var up strings.Builder
	inUp := false
	for line := range strings.SplitSeq(migrationSQL, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "-- +goose Up") {
			inUp = true
			continue
		}
		if strings.HasPrefix(trimmed, "-- +goose Down") {
			break
		}
		if inUp {
			up.WriteString(line)
			up.WriteByte('\n')
		}
	}
	return up.String()
}

func isSQLKeyword(token sqlToken, keyword string) bool {
	return !token.quoted && token.value == keyword
}

func isSQLIdentifier(token sqlToken) bool {
	return token.quoted || (len(token.value) > 0 && isSQLIdentStart(token.value[0]))
}

func scanSQLTokens(input string) []sqlToken {
	var tokens []sqlToken
	for i := 0; i < len(input); {
		ch := input[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '\f' {
			i++
			continue
		}
		if ch == '-' && i+1 < len(input) && input[i+1] == '-' {
			i += 2
			for i < len(input) && input[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(input) && input[i+1] == '*' {
			i += 2
			depth := 1
			for i < len(input) && depth > 0 {
				if input[i] == '/' && i+1 < len(input) && input[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if input[i] == '*' && i+1 < len(input) && input[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			continue
		}
		if (ch == 'e' || ch == 'E') && i+1 < len(input) && input[i+1] == '\'' {
			i += 2
			for i < len(input) {
				if input[i] == '\\' {
					if i+1 < len(input) {
						i += 2
						continue
					}
					i++
					break
				}
				if input[i] == '\'' {
					if i+1 < len(input) && input[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '\'' {
			i++
			for i < len(input) {
				if input[i] == '\'' {
					if i+1 < len(input) && input[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '$' {
			if tag, end, ok := scanDollarQuoteTag(input, i); ok {
				i = end
				if closeIdx := strings.Index(input[i:], tag); closeIdx >= 0 {
					i += closeIdx + len(tag)
				} else {
					i = len(input)
				}
				continue
			}
		}
		if ch == '"' {
			i++
			var ident strings.Builder
			for i < len(input) {
				if input[i] == '"' {
					if i+1 < len(input) && input[i+1] == '"' {
						ident.WriteByte('"')
						i += 2
						continue
					}
					i++
					break
				}
				ident.WriteByte(input[i])
				i++
			}
			tokens = append(tokens, sqlToken{value: ident.String(), quoted: true})
			continue
		}
		if isSQLIdentStart(ch) {
			start := i
			i++
			for i < len(input) && isSQLIdentPart(input[i]) {
				i++
			}
			tokens = append(tokens, sqlToken{value: strings.ToLower(input[start:i])})
			continue
		}
		tokens = append(tokens, sqlToken{value: input[i : i+1]})
		i++
	}
	return tokens
}

func scanDollarQuoteTag(input string, start int) (string, int, bool) {
	if start >= len(input) || input[start] != '$' {
		return "", start, false
	}
	i := start + 1
	if i < len(input) && input[i] == '$' {
		return "$$", i + 1, true
	}
	if i >= len(input) || !isSQLIdentStart(input[i]) {
		return "", start, false
	}
	i++
	for i < len(input) && input[i] != '$' && isSQLIdentPart(input[i]) {
		i++
	}
	if i >= len(input) || input[i] != '$' {
		return "", start, false
	}
	return input[start : i+1], i + 1, true
}

func isSQLIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
}

func isSQLIdentPart(ch byte) bool {
	return isSQLIdentStart(ch) || (ch >= '0' && ch <= '9') || ch == '$'
}

func invalidMigrationIndexes(ctx context.Context, pool *sql.DB) (indexes []invalidMigrationIndex, err error) {
	rows, err := pool.QueryContext(ctx, `SELECT n.nspname, t.relname, c.relname
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
		JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT i.indisvalid
		  AND c.relkind = 'i'
		  AND n.nspname IN ('public', 'platform')
		  AND pg_catalog.pg_get_userbyid(c.relowner) = $1
		  AND NOT EXISTS (
			  SELECT 1 FROM pg_catalog.pg_constraint con
			  WHERE con.conindid = i.indexrelid
		  )
		  AND NOT EXISTS (
			  SELECT 1 FROM pg_catalog.pg_stat_progress_create_index p
			  WHERE p.datname = current_database()
			    AND p.index_relid = i.indexrelid
		  )
		ORDER BY n.nspname, t.relname, c.relname`, MigrationRoleName)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()
	for rows.Next() {
		var index invalidMigrationIndex
		if err := rows.Scan(&index.schema, &index.table, &index.name); err != nil {
			return nil, err
		}
		indexes = append(indexes, index)
	}
	return indexes, rows.Err()
}
