package cloudentry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func createPostgresRoleConnection(t *testing.T, admin *sql.DB, group string) pgtransport.Connection {
	t.Helper()
	name := "example_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := admin.ExecContext(t.Context(), "CREATE ROLE "+quoted+" LOGIN PASSWORD "+pgtransport.QuoteLiteral(password)+" IN ROLE "+group); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := testenv.WaitContext(t, context.WithoutCancel(t.Context()))
		if _, err := admin.ExecContext(ctx, "DROP OWNED BY "+quoted); err != nil {
			t.Error(err)
		}
		if _, err := admin.ExecContext(ctx, "DROP ROLE "+quoted); err != nil {
			t.Error(err)
		}
	})
	return entryPostgresTemplate.Connection(t, admin, name, password)
}

func cloneEmbeddedMigrations(t *testing.T) fstest.MapFS {
	t.Helper()
	embedded, err := postgres.MigrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{}
	if err := fs.WalkDir(embedded, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		data, err := fs.ReadFile(embedded, path)
		if err != nil {
			return err
		}
		files[path] = &fstest.MapFile{Data: data}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func requiredSharedPostgresDatabase(t *testing.T) *sql.DB {
	t.Helper()
	admin := entryPostgresTemplate.Database(t)
	var name string
	if err := admin.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(t.Context(), "ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+" CONNECTION LIMIT 32"); err != nil {
		t.Fatal(err)
	}
	return admin
}

func TestHostedStartupRejectsPendingMigrationsWithoutCrashLoopAndUpgradesCleanly(t *testing.T) {
	t.Parallel()
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	migrationConn := createPostgresRoleConnection(t, admin, postgres.MigrationRoleName)

	platformPoolConfig, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	buildConfig := func(launcher Launcher, migrations fs.FS) Config {
		var logs lockedBuffer
		cfg := secretEntryConfig(t, &logs)
		cfg.Now = time.Now
		cfg.Storage = StorageConfig{
			Backend:     "postgres",
			PostgresDSN: platformPoolConfig.ConnString(),
			Pool:        platformstore.PoolConfig{MaxConnections: 5, ServingConnections: 3, BackgroundConnections: 1},
			migrations:  migrations,
		}
		attachments := objects.Config()
		attachments.Endpoint = "https://storage.example.test"
		cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
		if launcher != nil {
			cfg.Allocation = &AllocationConfig{
				TenantRoot:    t.TempDir(),
				SocketRoot:    t.TempDir(),
				MaxTenants:    4,
				MaxConcurrent: 1,
				RetryLimit:    5,
				Launcher:      launcher,
			}
		}
		return cfg
	}

	seedService, err := Open(t.Context(), buildConfig(nil, nil))
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	if _, err := seedService.registry.Register(t.Context(), Organization{
		ID:         "org_alpha",
		ProviderID: "provider_alpha",
		Name:       "Alpha",
		State:      "ready",
		Endpoint:   testSocketEndpoint("alpha.sock"),
		Generation: 1,
	}); err != nil {
		t.Fatalf("seed register: %v", err)
	}
	if _, err := admin.ExecContext(t.Context(), `UPDATE platform.organizations SET managed = true WHERE id = 'org_alpha'`); err != nil {
		t.Fatalf("seed managed: %v", err)
	}
	if err := seedService.CloseContext(t.Context()); err != nil {
		t.Fatalf("seed close: %v", err)
	}

	latestVersion, err := postgres.LatestSchemaVersion()
	if err != nil {
		t.Fatalf("latest schema version: %v", err)
	}
	pendingVersion := latestVersion + 1
	upgraded := cloneEmbeddedMigrations(t)
	upgraded[fmt.Sprintf("%d_hosted_upgrade_probe.sql", pendingVersion)] = &fstest.MapFile{
		Data: []byte("-- +goose Up\nCREATE TABLE hosted_upgrade_probe(id integer PRIMARY KEY);\n-- +goose Down\nDROP TABLE hosted_upgrade_probe;\n"),
	}

	unmigratedLauncher := &silentLauncher{running: map[string]bool{}}
	if svc, err := Open(t.Context(), buildConfig(unmigratedLauncher, upgraded)); !errors.Is(err, postgres.ErrSchema) {
		if svc != nil {
			_ = svc.CloseContext(t.Context())
		}
		t.Fatalf("unmigrated entry open error = %v, want ErrSchema", err)
	}
	if launches, _, _ := unmigratedLauncher.counts(); launches != 0 {
		t.Fatalf("unmigrated entry launched %d tenant Hubs, want 0", launches)
	}

	runtimeConfig := postgres.Config{
		Connection: runtimeConn,
		Pool:       postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1},
	}
	if repo, err := postgres.Open(t.Context(), runtimeConfig, upgraded); !errors.Is(err, postgres.ErrSchema) {
		if repo != nil {
			_ = repo.Close()
		}
		t.Fatalf("unmigrated tenant open error = %v, want ErrSchema", err)
	}

	combinedConn := createPostgresRoleConnection(t, admin, postgres.MigrationRoleName+","+postgres.RuntimeRoleName)
	for _, tc := range []struct {
		name string
		conn pgtransport.Connection
		want error
	}{
		{name: "runtime login", conn: runtimeConn},
		{name: "platform login", conn: platformConn},
		{name: "combined runtime+migration login", conn: combinedConn, want: postgres.ErrMigrationRole},
	} {
		err := postgres.Migrate(t.Context(), tc.conn, upgraded)
		if err == nil {
			t.Fatalf("%s migrate unexpectedly succeeded", tc.name)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Fatalf("%s migrate error = %v, want %v", tc.name, err, tc.want)
		}
	}

	if err := postgres.Migrate(t.Context(), migrationConn, upgraded); err != nil {
		t.Fatalf("separate migration login migrate: %v", err)
	}

	upgradedLauncher := &silentLauncher{running: map[string]bool{}}
	upgradedService, err := Open(t.Context(), buildConfig(upgradedLauncher, upgraded))
	if err != nil {
		t.Fatalf("upgraded entry open: %v", err)
	}
	defer func() {
		if err := upgradedService.CloseContext(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	testenv.WaitUntil(t, t.Context(), func() error {
		launches, _, _ := upgradedLauncher.counts()
		if launches != 1 {
			return errors.New("waiting for upgraded ready tenant Hub to start")
		}
		return nil
	})

	upgradedTenantRepo, err := postgres.Open(t.Context(), runtimeConfig, upgraded)
	if err != nil {
		t.Fatalf("upgraded tenant open: %v", err)
	}
	if err := upgradedTenantRepo.Close(); err != nil {
		t.Fatalf("upgraded tenant close: %v", err)
	}

	version, err := upgradedService.registry.store.schemaVersion(t.Context())
	if err != nil || version != pendingVersion {
		t.Fatalf("upgraded platform schema version = %d, err = %v, want %d", version, err, pendingVersion)
	}

	if _, err := admin.ExecContext(t.Context(), `INSERT INTO public.goose_db_version(version_id,is_applied) VALUES($1,true)`, pendingVersion+1); err != nil {
		t.Fatal(err)
	}
	corruptLauncher := &silentLauncher{running: map[string]bool{}}
	if svc, err := Open(t.Context(), buildConfig(corruptLauncher, upgraded)); !errors.Is(err, postgres.ErrSchema) {
		if svc != nil {
			_ = svc.CloseContext(t.Context())
		}
		t.Fatalf("corrupt schema entry open error = %v, want ErrSchema", err)
	}
	if launches, _, _ := corruptLauncher.counts(); launches != 0 {
		t.Fatalf("corrupt schema entry launched %d tenant Hubs, want 0", launches)
	}
	if repo, err := postgres.Open(t.Context(), runtimeConfig, upgraded); !errors.Is(err, postgres.ErrSchema) {
		if repo != nil {
			_ = repo.Close()
		}
		t.Fatalf("corrupt schema tenant open error = %v, want ErrSchema", err)
	}
}
