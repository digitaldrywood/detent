package searchrecords_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/multitracer"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type principalSearchGateKey struct{}

type principalSearchGate struct {
	ready, release chan struct{}
	once           sync.Once
}

type principalSearchTracer struct{}

func (principalSearchTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if gate, ok := ctx.Value(principalSearchGateKey{}).(*principalSearchGate); ok && strings.Contains(query.SQL, "terms @@") {
		gate.once.Do(func() {
			close(gate.ready)
			<-gate.release
			<-ctx.Done()
		})
	}
	return ctx
}

func (principalSearchTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type firedDeadline struct {
	context.Context
	done chan struct{}
}

func (d *firedDeadline) Done() <-chan struct{} { return d.done }

func (d *firedDeadline) Err() error {
	select {
	case <-d.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestBoardSearchPrincipalAdmission(t *testing.T) {
	poolConfig := postgres.PoolConfig{MaxConnections: 6, ServingConnections: 4, BackgroundConnections: 1}
	f := newBoardSearchFixtureWithPool(t, poolConfig)
	ctx := t.Context()
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		seedBoardSearchProject(t, f, org, "prj_second", "another", []tracker.NativeWorkItemID{"wi_second_1"})
	}
	config := f.pool.Config()
	config.ConnConfig.Tracer = multitracer.New(config.ConnConfig.Tracer, principalSearchTracer{})
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	poolConfig.SearchBudget = time.Hour
	repository, err := postgres.NewRepository(ctx, pool, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := repository.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		for iteration := range 3 {
			t.Run(fmt.Sprintf("%s/%d", org, iteration), func(t *testing.T) {
				if _, err := f.admin.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf("board-search:%q:%q", org, "example")); err != nil {
					t.Fatal(err)
				}
				gate := &principalSearchGate{ready: make(chan struct{}), release: make(chan struct{})}
				deadline := &firedDeadline{Context: context.WithValue(ctx, principalSearchGateKey{}, gate), done: make(chan struct{})}
				finished := make(chan struct{})
				var hostileErr error
				t.Cleanup(func() {
					close(deadline.done)
					close(gate.release)
					<-finished
					var pgErr *pgconn.PgError
					timedOut := errors.Is(hostileErr, context.DeadlineExceeded) || (errors.As(hostileErr, &pgErr) && pgErr.Code == "57014")
					if !timedOut || errors.Is(hostileErr, searchstore.ErrBusy) {
						t.Errorf("hostile search escaped its caller's deadline or was reported as a busy search: %v", hostileErr)
					}
				})
				go func() {
					defer close(finished)
					hostile := viewstore.BoardSelection{ProjectID: "prj_first", SearchText: "cabcab", Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
					hostileErr = repository.ReadTenant(deadline, org, corestore.Serving, func(r tenantstore.Reader) error {
						_, err := r.BoardPage(deadline, hostile)
						return err
					})
				}()
				select {
				case <-gate.ready:
				case <-finished:
					t.Fatalf("hostile search failed before acquiring admission: %v", hostileErr)
				}
				for _, model := range []bool{false, true} {
					read := func(tenant tracker.OrganizationID, selection viewstore.BoardSelection) error {
						return repository.ReadTenant(ctx, tenant, corestore.Serving, func(r tenantstore.Reader) error {
							var rows []viewstore.BoardRecord
							var err error
							if model {
								page, readErr := r.(interface {
									BoardModelPages(context.Context, viewstore.BoardSelection, *viewstore.BoardSelection, accessstore.Authority) (viewstore.BoardModelPage, error)
								}).BoardModelPages(ctx, selection, nil, accessstore.Authority{})
								rows, err = page.Records, readErr
							} else {
								rows, err = r.BoardPage(ctx, selection)
							}
							if err == nil && (len(rows) != 1 || rows[0].OrganizationID != tenant || rows[0].ProjectID != selection.ProjectID || rows[0].PageIssue.Actor.PrincipalID != selection.ReporterPrincipalID) {
								return fmt.Errorf("search returned unexpected reporter rows: %+v", rows)
							}
							return err
						})
					}
					same := viewstore.BoardSelection{ProjectID: "prj_first", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
					if err := read(org, same); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
						t.Fatalf("model=%t same principal escaped concurrency bound: %v", model, err)
					}
					other := same
					other.ProjectID, other.ReporterPrincipalID = "prj_second", "another"
					if err := read(org, other); err != nil {
						t.Fatalf("model=%t second principal in same tenant starved: %v", model, err)
					}
					otherTenant := tracker.OrganizationID("org_first")
					if org == otherTenant {
						otherTenant = "org_second"
					}
					if err := read(otherTenant, same); err != nil {
						t.Fatalf("model=%t same principal in other tenant starved: %v", model, err)
					}
				}
			})
		}
	}
}

func TestBoardSearchBoundsAggregateOccupancyAcrossTenants(t *testing.T) {
	startHostileSearch := func(t *testing.T, repository *postgres.Repository, org tracker.OrganizationID, project tracker.ProjectID, principal string) func() {
		t.Helper()
		ctx := t.Context()
		gate := &principalSearchGate{ready: make(chan struct{}), release: make(chan struct{})}
		deadline := &firedDeadline{Context: context.WithValue(ctx, principalSearchGateKey{}, gate), done: make(chan struct{})}
		finished := make(chan struct{})
		var hostileErr error
		var stopOnce sync.Once
		stop := func() {
			stopOnce.Do(func() {
				close(deadline.done)
				close(gate.release)
				<-finished
			})
		}
		t.Cleanup(func() {
			stop()
			var pgErr *pgconn.PgError
			timedOut := errors.Is(hostileErr, context.DeadlineExceeded) || (errors.As(hostileErr, &pgErr) && pgErr.Code == "57014")
			if !timedOut || errors.Is(hostileErr, searchstore.ErrBusy) {
				t.Errorf("hostile search for %s/%s escaped deadline or returned busy: %v", org, principal, hostileErr)
			}
		})
		go func() {
			defer close(finished)
			selection := viewstore.BoardSelection{ProjectID: project, SearchText: "cabcab", Limit: 1, Reporter: true, ReporterPrincipalID: principal}
			hostileErr = repository.ReadTenant(deadline, org, corestore.Serving, func(r tenantstore.Reader) error {
				_, err := r.BoardPage(deadline, selection)
				return err
			})
		}()
		select {
		case <-gate.ready:
		case <-finished:
			t.Fatalf("hostile search for %s/%s failed before acquiring admission: %v", org, principal, hostileErr)
		}
		return stop
	}

	readSearch := func(ctx context.Context, repository *postgres.Repository, org tracker.OrganizationID, selection viewstore.BoardSelection, model bool) error {
		return repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			if model {
				_, err := r.(interface {
					BoardModelPages(context.Context, viewstore.BoardSelection, *viewstore.BoardSelection, accessstore.Authority) (viewstore.BoardModelPage, error)
				}).BoardModelPages(ctx, selection, nil, accessstore.Authority{})
				return err
			}
			_, err := r.BoardPage(ctx, selection)
			return err
		})
	}

	verifyOrdinaryServingReadWrite := func(t *testing.T, repository *postgres.Repository, org tracker.OrganizationID, id tracker.NativeWorkItemID, number int64) {
		t.Helper()
		ctx := t.Context()
		if err := repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			rows, err := r.BoardPage(ctx, viewstore.BoardSelection{ProjectID: "prj_first", Limit: 1})
			if err == nil && len(rows) != 1 {
				return fmt.Errorf("ordinary read returned %d rows, want 1", len(rows))
			}
			return err
		}); err != nil {
			t.Fatalf("ordinary serving read in %s starved: %v", org, err)
		}
		if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
			_, err := w.CreateWorkItem(ctx, corestore.WorkItem{
				OrganizationID:    org,
				ProjectID:         "prj_first",
				NativeID:          id,
				Number:            number,
				Title:             "Ordinary serving write",
				ActorKind:         new("human"),
				ActorPrincipalID:  new("member_writer"),
				WorkflowStateName: new("Todo"),
			})
			return err
		}); err != nil {
			t.Fatalf("ordinary serving write in %s starved: %v", org, err)
		}
	}

	t.Run("serving_4_bounds_service_principals_and_preserves_serving_reads_writes", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 6, ServingConnections: 4, BackgroundConnections: 1}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			seedBoardSearchProject(t, f, org, "prj_svc_1", "svc_1", []tracker.NativeWorkItemID{"wi_svc_1"})
			seedBoardSearchProject(t, f, org, "prj_svc_2", "svc_2", []tracker.NativeWorkItemID{"wi_svc_2"})
			seedBoardSearchProject(t, f, org, "prj_svc_3", "svc_3", []tracker.NativeWorkItemID{"wi_svc_3"})
		}
		config := f.pool.Config()
		config.ConnConfig.Tracer = multitracer.New(config.ConnConfig.Tracer, principalSearchTracer{})
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		poolConfig.SearchBudget = time.Hour
		repository, err := postgres.NewRepository(ctx, pool, poolConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := repository.Close(); err != nil {
				t.Error(err)
			}
		})

		stop1 := startHostileSearch(t, repository, "org_first", "prj_svc_1", "svc_1")
		stop2 := startHostileSearch(t, repository, "org_first", "prj_svc_2", "svc_2")

		third := viewstore.BoardSelection{ProjectID: "prj_svc_3", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: "svc_3"}
		for _, model := range []bool{false, true} {
			if err := readSearch(ctx, repository, "org_first", third, model); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
				t.Fatalf("model=%t third distinct service principal escaped org aggregate cap: %v", model, err)
			}
		}

		verifyOrdinaryServingReadWrite(t, repository, "org_first", "wi_serving_write_1", 100)
		verifyOrdinaryServingReadWrite(t, repository, "org_second", "wi_serving_write_2", 100)

		for _, model := range []bool{false, true} {
			if err := readSearch(ctx, repository, "org_second", third, model); err != nil {
				t.Fatalf("model=%t second tenant search starved by org_first cap: %v", model, err)
			}
		}

		stop1()
		stop2()

		for slot := range 2 {
			var admitted bool
			if err := f.admin.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, fmt.Sprintf(`board-search-org:"org_first":%d`, slot)).Scan(&admitted); err != nil || !admitted {
				t.Fatalf("org search slot %d was not released: admitted=%t err=%v", slot, admitted, err)
			}
		}
		if err := readSearch(ctx, repository, "org_first", third, false); err != nil {
			t.Fatalf("third principal could not search after slots were released: %v", err)
		}
	})

	t.Run("serving_2_bounds_org_to_one_slot_below_serving_capacity", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			seedBoardSearchProject(t, f, org, "prj_svc_1", "svc_1", []tracker.NativeWorkItemID{"wi_svc_1"})
			seedBoardSearchProject(t, f, org, "prj_svc_2", "svc_2", []tracker.NativeWorkItemID{"wi_svc_2"})
		}
		config := f.pool.Config()
		config.ConnConfig.Tracer = multitracer.New(config.ConnConfig.Tracer, principalSearchTracer{})
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		poolConfig.SearchBudget = time.Hour
		repository, err := postgres.NewRepository(ctx, pool, poolConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := repository.Close(); err != nil {
				t.Error(err)
			}
		})

		stop1 := startHostileSearch(t, repository, "org_first", "prj_svc_1", "svc_1")

		second := viewstore.BoardSelection{ProjectID: "prj_svc_2", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: "svc_2"}
		for _, model := range []bool{false, true} {
			if err := readSearch(ctx, repository, "org_first", second, model); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
				t.Fatalf("model=%t second service principal escaped serving=2 org cap: %v", model, err)
			}
		}

		verifyOrdinaryServingReadWrite(t, repository, "org_first", "wi_serving_write_small_1", 101)
		if err := readSearch(ctx, repository, "org_second", second, false); err != nil {
			t.Fatalf("second tenant search starved on serving=2 pool: %v", err)
		}
		stop1()
	})

	t.Run("smallest_supported_pool_serving_1_still_admits_search", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		selection := viewstore.BoardSelection{ProjectID: "prj_first", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			if err := readSearch(ctx, f.repository, org, selection, false); err != nil {
				t.Fatalf("smallest supported pool failed search for %s: %v", org, err)
			}
		}
	})
}
