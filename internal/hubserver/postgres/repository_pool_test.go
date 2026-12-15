package postgres_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type admissionContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *admissionContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func poolPIDs(t *testing.T, admin *sql.DB, pool *pgxpool.Pool) []int {
	t.Helper()
	var login string
	if err := pool.QueryRow(t.Context(), `SELECT session_user`).Scan(&login); err != nil {
		t.Fatal(err)
	}
	rows, err := admin.QueryContext(t.Context(), `SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND usename=$1 ORDER BY pid`, login)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var pids []int
	for rows.Next() {
		var pid int
		if err := rows.Scan(&pid); err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return pids
}

func TestRepositoryPoolBudgetsAndReuse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		config  postgres.PoolConfig
		serving int
	}{
		{pgstoretest.SmallPool(), 1},
		{postgres.PoolConfig{MaxConnections: 4, ServingConnections: 3, BackgroundConnections: 1}, 2},
		{postgres.PoolConfig{MaxConnections: 4, ServingConnections: 1, BackgroundConnections: 2}, 1},
		{postgres.PoolConfig{MaxConnections: 3, ServingConnections: 2, BackgroundConnections: 1}, 1},
		{postgres.PoolConfig{MaxConnections: 5, ServingConnections: 4, BackgroundConnections: 1}, 3},
	} {
		config := test.config
		t.Run(fmt.Sprintf("serving=%d/background=%d", config.ServingConnections, config.BackgroundConnections), func(t *testing.T) {
			admin := pgstoretest.Template.Database(t)
			repository, pool := pgstoretest.RepositoryFor(t, admin, config)
			pgstoretest.SeedTenantAccess(t, repository, "org_first")
			pgstoretest.SeedTenantAccess(t, repository, "org_second")
			pgstoretest.SeedRepository(t, repository, "org_first")
			pgstoretest.SeedRepository(t, repository, "org_second")
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			hold := func(workload corestore.Workload, organization tracker.OrganizationID) *pgstoretest.RepositoryTask {
				ready := make(chan struct{})
				task := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
					return repository.ReadTenant(ctx, organization, workload, func(r tenantstore.Reader) error {
						projects, err := r.Projects(ctx, "", 2)
						if err != nil {
							return err
						}
						if len(projects) != 2 || projects[0].OrganizationID != organization || projects[1].OrganizationID != organization {
							return errors.New("pooled transaction escaped tenant")
						}
						close(ready)
						select {
						case <-release:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					})
				})
				select {
				case <-ready:
				case <-task.Done:
					t.Fatalf("held transaction exited before readiness: %v", task.Err)
				case <-testenv.WaitContext(t, t.Context()).Done():
					t.Fatal("held transaction did not start")
				}
				return task
			}
			var held []*pgstoretest.RepositoryTask
			for range config.BackgroundConnections {
				held = append(held, hold(corestore.Background, "org_first"))
			}
			serving := test.serving
			for range serving {
				held = append(held, hold(corestore.Serving, "org_second"))
			}
			if stats := pool.Stat(); stats.MaxConns() != int32(config.MaxConnections) || stats.AcquiredConns() != int32(serving+config.BackgroundConnections) {
				t.Fatalf("pool stats = %+v", stats)
			}
			if err := repository.Ping(t.Context()); err != nil {
				t.Fatalf("reserved health connection: %v", err)
			}
			for _, workload := range []corestore.Workload{corestore.Serving, corestore.Background} {
				waiting := make(chan struct{})
				blocked := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
					observed := &admissionContext{Context: ctx, waiting: waiting}
					return repository.Read(observed, "org_first", workload, func(corestore.Reader) error { return errors.New("exceeded configured workload budget") })
				})
				pgstoretest.WaitRepositorySignal(t, waiting)
				blocked.Cancel()
				if err := blocked.Wait(t); !errors.Is(err, context.Canceled) {
					t.Fatalf("saturated admission error = %v", err)
				}
			}
			releaseOnce.Do(func() { close(release) })
			for _, task := range held {
				if err := task.Wait(t); err != nil {
					t.Fatal(err)
				}
			}
			before := poolPIDs(t, admin, pool)
			for index := range 100 {
				organization := tracker.OrganizationID(fmt.Sprintf("org_example_%d", index))
				if err := repository.Read(t.Context(), organization, corestore.Serving, func(r corestore.Reader) error {
					projects, err := r.Projects(t.Context(), "", 1)
					if len(projects) != 0 {
						t.Error("new tenant inherited pooled scope")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if after := poolPIDs(t, admin, pool); !reflect.DeepEqual(after, before) {
				t.Errorf("tenant reads replaced shared connections: before=%v after=%v", before, after)
			}
			if stats := pool.Stat(); stats.AcquiredConns() != 0 || stats.TotalConns() > int32(config.MaxConnections) {
				t.Errorf("pool leaked connections: %+v", stats)
			}
		})
	}
}

func TestRepositoryPoolConfiguration(t *testing.T) {
	t.Parallel()
	pool := pgstoretest.RolePool(t, pgstoretest.Template.Database(t), "detent_runtime_v2", "")
	for _, tc := range []struct {
		name   string
		config postgres.PoolConfig
		pool   *pgxpool.Pool
	}{
		{"nil pool", pgstoretest.SmallPool(), nil},
		{"no health reserve", postgres.PoolConfig{MaxConnections: 2, ServingConnections: 1, BackgroundConnections: 1}, pool},
		{"background leaves no serving reserve", postgres.PoolConfig{MaxConnections: 4, ServingConnections: 1, BackgroundConnections: 3}, pool},
		{"unbounded pool", postgres.PoolConfig{ServingConnections: 1, BackgroundConnections: 1}, pool},
		{"negative serving", postgres.PoolConfig{MaxConnections: 2, ServingConnections: -1, BackgroundConnections: 1}, pool},
		{"no background", postgres.PoolConfig{MaxConnections: 2, ServingConnections: 1}, pool},
		{"overcommitted", postgres.PoolConfig{MaxConnections: 2, ServingConnections: 2, BackgroundConnections: 1}, pool},
		{"background exceeds remainder", postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 3}, pool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository, err := postgres.NewRepository(t.Context(), tc.pool, tc.config)
			if repository != nil || !errors.Is(err, postgres.ErrPoolConfig) {
				t.Fatalf("repository=%v error=%v", repository, err)
			}
		})
	}
	repository, err := postgres.NewRepository(t.Context(), pool, pgstoretest.SmallPool())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		organization tracker.OrganizationID
		workload     corestore.Workload
		want         error
	}{
		{"missing tenant", "", corestore.Serving, postgres.ErrTenantRequired},
		{"blank tenant", " \t", corestore.Serving, postgres.ErrTenantRequired},
		{"unknown workload", "org_first", corestore.Workload(42), postgres.ErrWorkload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := repository.Read(t.Context(), tc.organization, tc.workload, func(corestore.Reader) error { t.Error("invalid input invoked callback"); return nil })
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRepositoryReadCommittedAndReadOnly(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, pool := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	pgstoretest.SeedRepository(t, repository, "org_first")
	if _, err := pool.Exec(t.Context(), `SET default_transaction_isolation='serializable'`); err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnly=%v", readOnly), func(t *testing.T) {
			read := func(r corestore.Reader) error {
				first, err := r.Project(t.Context(), "prj_first")
				if err != nil {
					return err
				}
				if _, err := admin.ExecContext(t.Context(), `UPDATE projects SET workflow_source_revision=workflow_source_revision || '_changed' WHERE organization_id='org_first' AND id='prj_first'`); err != nil {
					return err
				}
				second, err := r.Project(t.Context(), "prj_first")
				if err != nil {
					return err
				}
				if second.WorkflowSourceRevision != first.WorkflowSourceRevision+"_changed" {
					t.Error("transaction did not take a fresh READ COMMITTED snapshot")
				}
				return nil
			}
			var err error
			if readOnly {
				err = repository.Read(t.Context(), "org_first", corestore.Serving, read)
			} else {
				err = repository.Write(t.Context(), "org_first", corestore.Serving, func(w corestore.Writer) error { return read(w) })
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	var writerAvailable bool
	err := repository.Read(t.Context(), "org_first", corestore.Serving, func(r corestore.Reader) error {
		w, ok := r.(corestore.Writer)
		writerAvailable = ok
		if !ok {
			return nil
		}
		p, err := r.Project(t.Context(), "prj_first")
		if err != nil {
			return err
		}
		_, err = w.UpdateProject(t.Context(), p)
		return err
	})
	if writerAvailable {
		pgstoretest.RequireSQLState(t, err, "25006")
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryForOrganizationPreservesPerTenantServingShare(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		pool  postgres.PoolConfig
		share int
	}{
		{"serving=2", postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1}, 1},
		{"serving=4", postgres.PoolConfig{MaxConnections: 6, ServingConnections: 4, BackgroundConnections: 1}, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			admin := pgstoretest.Template.Database(t)
			repository, pool := pgstoretest.RepositoryFor(t, admin, test.pool)
			for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
				if _, err := admin.ExecContext(t.Context(), `INSERT INTO platform.organizations(id,provider_id,slug,name,endpoint,state,managed,generation,created_at,updated_at) VALUES($1,$2,$1,$1,'','ready',true,1,now(),now())`, string(org), "provider_"+string(org)); err != nil {
					t.Fatal(err)
				}
				if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: org, ProviderID: "provider_" + string(org), Deployment: "shared", AllocationGeneration: 1})
				}); err != nil {
					t.Fatal(err)
				}
				pgstoretest.SeedRepository(t, repository, org)
			}
			viewA, err := repository.ForOrganization("org_first", 1, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer viewA.Close()
			viewB, err := repository.ForOrganization("org_second", 1, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer viewB.Close()
			release := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			held := make([]*pgstoretest.RepositoryTask, 0, test.share)
			for range test.share {
				ready := make(chan struct{})
				task := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
					return viewA.ReadTenant(ctx, "org_first", corestore.Serving, func(r tenantstore.Reader) error {
						projects, err := r.Projects(ctx, "", 2)
						if err != nil {
							return err
						}
						if len(projects) != 2 || projects[0].OrganizationID != "org_first" {
							return errors.New("viewA read wrong tenant")
						}
						close(ready)
						select {
						case <-release:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					})
				})
				select {
				case <-ready:
				case <-task.Done:
					t.Fatalf("viewA held transaction exited early: %v", task.Err)
				case <-testenv.WaitContext(t, t.Context()).Done():
					t.Fatal("viewA held transaction did not start")
				}
				held = append(held, task)
			}
			waiting := make(chan struct{})
			blockedA := pgstoretest.StartRepositoryTask(t, func(ctx context.Context) error {
				observed := &admissionContext{Context: ctx, waiting: waiting}
				return viewA.ReadTenant(observed, "org_first", corestore.Serving, func(tenantstore.Reader) error {
					return errors.New("viewA exceeded per-tenant serving share")
				})
			})
			pgstoretest.WaitRepositorySignal(t, waiting)
			if err := viewB.ReadTenant(t.Context(), "org_second", corestore.Serving, func(r tenantstore.Reader) error {
				projects, err := r.Projects(t.Context(), "", 2)
				if err != nil {
					return err
				}
				if len(projects) != 2 || projects[0].OrganizationID != "org_second" || projects[1].OrganizationID != "org_second" {
					return errors.New("viewB read wrong tenant")
				}
				return nil
			}); err != nil {
				t.Fatalf("viewB blocked while viewA held its share: %v", err)
			}
			blockedA.Cancel()
			if err := blockedA.Wait(t); !errors.Is(err, context.Canceled) {
				t.Fatalf("viewA saturated share error = %v, want context.Canceled", err)
			}
			releaseOnce.Do(func() { close(release) })
			for _, task := range held {
				if err := task.Wait(t); err != nil {
					t.Fatal(err)
				}
			}
			if stats := pool.Stat(); stats.AcquiredConns() != 0 {
				t.Fatalf("pool leaked connections: %+v", stats)
			}
		})
	}
}
