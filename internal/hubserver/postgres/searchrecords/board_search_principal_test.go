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

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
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

type searchQueryLogKey struct{}

type searchQueryLog struct {
	mu      sync.Mutex
	queries []string
}

func (l *searchQueryLog) record(sql string) {
	l.mu.Lock()
	l.queries = append(l.queries, sql)
	l.mu.Unlock()
}

func (l *searchQueryLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.queries...)
}

type principalSearchTracer struct{}

var (
	_ pgx.QueryTracer = principalSearchTracer{}
	_ pgx.BatchTracer = principalSearchTracer{}
)

func (principalSearchTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if log, ok := ctx.Value(searchQueryLogKey{}).(*searchQueryLog); ok {
		log.record(query.SQL)
	}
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

func (principalSearchTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	if log, ok := ctx.Value(searchQueryLogKey{}).(*searchQueryLog); ok && data.Batch != nil {
		for _, q := range data.Batch.QueuedQueries {
			if q != nil {
				log.record(q.SQL)
			}
		}
	}
	return ctx
}

func (principalSearchTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (principalSearchTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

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

func forbiddenSearchScan(queries []string) (string, string, bool) {
	for _, sql := range queries {
		for _, forbidden := range []string{"native_work_item_search", "native_work_item_fingerprints", "native_board_sequences"} {
			if strings.Contains(sql, forbidden) {
				return forbidden, sql, true
			}
		}
	}
	return "", "", false
}

func assertNoSearchScanExecuted(t *testing.T, queries []string) {
	t.Helper()
	if forbidden, sql, found := forbiddenSearchScan(queries); found {
		t.Fatalf("refused search executed %s query: %s", forbidden, sql)
	}
}

func seedMemberServiceCredentials(t *testing.T, f searchFixture, org tracker.OrganizationID, count int) []tracker.Actor {
	t.Helper()
	ctx := t.Context()
	now := pgstoretest.HistoryAt()
	actors := make([]tracker.Actor, 0, count)
	if err := f.repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
		for i := range count {
			id := fmt.Sprintf("key_svc_%s_%d", org, i+1)
			cred := accessstore.Credential{
				OrganizationID: org,
				ID:             id,
				Name:           fmt.Sprintf("service-%d", i+1),
				Hash:           fmt.Sprintf("hash_%s_%d", org, i+1),
				Fingerprint:    fmt.Sprintf("fp_%s_%d", org, i+1),
				Scope:          "operator",
				NativeOnly:     true,
				CreatedAt:      now,
				UpdatedAt:      now,
				UserID:         "first",
				MembershipID:   "membership_first",
				KeyScope:       string(apikey.ScopeRead),
				ProjectAccess:  "selected",
				Kind:           "service",
			}
			if err := w.CreateAccessCredential(ctx, cred); err != nil {
				return err
			}
			actor := hubauth.Actor(hubauth.Credential{
				ID:               cred.ID,
				HostedMembership: cred.MembershipID,
				HostedPrincipal:  "first",
				HostedKeyScope:   apikey.Scope(cred.KeyScope),
				HostedKeyKind:    cred.Kind,
			}, org)
			if actor.Kind != "integration" || actor.PrincipalID != cred.ID || actor.ViaKey != cred.ID {
				return fmt.Errorf("unexpected service actor for %s: %+v", cred.ID, actor)
			}
			actors = append(actors, actor)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var ownedCount int
	if err := f.admin.QueryRowContext(ctx, `SELECT count(*) FROM api_tokens WHERE organization_id=$1 AND hosted_user_id='first' AND hosted_membership_id='membership_first' AND key_kind='service'`, org).Scan(&ownedCount); err != nil {
		t.Fatal(err)
	}
	if ownedCount != count {
		t.Fatalf("tenant %s service credentials owned by member first = %d, want %d", org, ownedCount, count)
	}
	return actors
}

func seedBoardSearchProjectActor(t *testing.T, f searchFixture, org tracker.OrganizationID, project tracker.ProjectID, actor tracker.Actor, ids []tracker.NativeWorkItemID) {
	t.Helper()
	ctx := t.Context()
	if err := f.repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.CreateProjectRecord(ctx, projectstore.Record{Core: corestore.Project{OrganizationID: org, ID: project, Name: "Example " + string(project), Profile: "native"}, States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}}})
		if err != nil {
			return err
		}
		for index, id := range ids {
			if _, err := w.CreateWorkItem(ctx, corestore.WorkItem{OrganizationID: org, ProjectID: project, NativeID: id, Number: int64(index + 1), Title: "Example", ActorKind: new(actor.Kind), ActorPrincipalID: new(actor.PrincipalID), WorkflowStateName: new("Todo")}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for index, id := range ids {
		ref, err := f.objects.StoreDetail(ctx, string(org), []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		err = f.repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
			issue := &tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: project, WorkItemID: id, Revision: 1, Number: index + 1}, Title: "Example", State: "Todo", CreatedAt: pgstoretest.HistoryAt(), UpdatedAt: pgstoretest.HistoryAt(), Actor: actor}
			row := viewstore.BoardRecord{OrganizationID: org, ProjectID: project, WorkItemID: id, SourceRevision: 1, ActorPrincipalID: actor.PrincipalID, Position: viewstore.BoardPosition{State: "Todo", Identifier: string(id)}, CreatedAt: pgstoretest.HistoryAt(), UpdatedAt: pgstoretest.HistoryAt(), Payload: ref, PageIssue: issue, ListIssue: issue, ReporterRelations: &viewstore.BoardReporterRelations{}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Actor: issue.Actor}}
			if err := w.ReplaceBoardItem(ctx, viewstore.BoardUpdate{ProjectID: project, WorkItemID: id, ExpectedRevision: 1, Current: &row}); err != nil {
				return err
			}
			full := *issue
			full.Body = "abcabcabcabcabc"
			return publishSearchBody(ctx, f, w, full)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestBoardSearchPrincipalAdmission(t *testing.T) {
	poolConfig := postgres.PoolConfig{MaxConnections: 5, ServingConnections: 3, BackgroundConnections: 1}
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
					read := func(readCtx context.Context, tenant tracker.OrganizationID, selection viewstore.BoardSelection) error {
						return repository.ReadTenant(readCtx, tenant, corestore.Serving, func(r tenantstore.Reader) error {
							var rows []viewstore.BoardRecord
							var err error
							if model {
								page, readErr := r.(interface {
									BoardModelPages(context.Context, viewstore.BoardSelection, *viewstore.BoardSelection, accessstore.Authority) (viewstore.BoardModelPage, error)
								}).BoardModelPages(readCtx, selection, nil, accessstore.Authority{})
								rows, err = page.Records, readErr
							} else {
								rows, err = r.BoardPage(readCtx, selection)
							}
							if err == nil && (len(rows) != 1 || rows[0].OrganizationID != tenant || rows[0].ProjectID != selection.ProjectID || rows[0].PageIssue.Actor.PrincipalID != selection.ReporterPrincipalID) {
								return fmt.Errorf("search returned unexpected reporter rows: %+v", rows)
							}
							return err
						})
					}
					same := viewstore.BoardSelection{ProjectID: "prj_first", SearchText: "example", SearchRanked: model, Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
					log := &searchQueryLog{}
					if err := read(context.WithValue(ctx, searchQueryLogKey{}, log), org, same); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
						t.Fatalf("model=%t same principal escaped concurrency bound: %v", model, err)
					}
					assertNoSearchScanExecuted(t, log.snapshot())
					if model {
						fpLog := &searchQueryLog{}
						fp := viewstore.BoardSelection{ProjectID: "prj_first", Fingerprint: "example-key", SearchRanked: true, Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
						if err := read(context.WithValue(ctx, searchQueryLogKey{}, fpLog), org, fp); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
							t.Fatalf("ranked fingerprint same principal escaped concurrency bound: %v", err)
						}
						assertNoSearchScanExecuted(t, fpLog.snapshot())
					}
					other := same
					other.ProjectID, other.ReporterPrincipalID = "prj_second", "another"
					admittedLog := &searchQueryLog{}
					if err := read(context.WithValue(ctx, searchQueryLogKey{}, admittedLog), org, other); err != nil {
						t.Fatalf("model=%t second principal in same tenant starved: %v", model, err)
					}
					if _, _, found := forbiddenSearchScan(admittedLog.snapshot()); !found {
						t.Fatalf("model=%t admitted search did not record scan SQL (batch/query tracer missed scan)", model)
					}
					otherTenant := tracker.OrganizationID("org_first")
					if org == otherTenant {
						otherTenant = "org_second"
					}
					if err := read(ctx, otherTenant, same); err != nil {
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

	t.Run("serving_4_bounds_one_members_service_principals_and_preserves_serving_reads_writes", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 6, ServingConnections: 4, BackgroundConnections: 1}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		actorsByOrg := map[tracker.OrganizationID][]tracker.Actor{}
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			actors := seedMemberServiceCredentials(t, f, org, 3)
			actorsByOrg[org] = actors
			for i, actor := range actors {
				project := tracker.ProjectID(fmt.Sprintf("prj_svc_%d", i+1))
				item := tracker.NativeWorkItemID(fmt.Sprintf("wi_svc_%d", i+1))
				seedBoardSearchProjectActor(t, f, org, project, actor, []tracker.NativeWorkItemID{item})
			}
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

		orgFirstActors := actorsByOrg["org_first"]
		orgSecondActors := actorsByOrg["org_second"]

		stop1 := startHostileSearch(t, repository, "org_first", "prj_svc_1", orgFirstActors[0].PrincipalID)
		stop2 := startHostileSearch(t, repository, "org_first", "prj_svc_2", orgFirstActors[1].PrincipalID)

		third := viewstore.BoardSelection{ProjectID: "prj_svc_3", SearchText: "example", SearchRanked: true, Limit: 1, Reporter: true, ReporterPrincipalID: orgFirstActors[2].PrincipalID}
		for _, model := range []bool{false, true} {
			log := &searchQueryLog{}
			if err := readSearch(context.WithValue(ctx, searchQueryLogKey{}, log), repository, "org_first", third, model); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
				t.Fatalf("model=%t third service principal of same member escaped org aggregate cap: %v", model, err)
			}
			assertNoSearchScanExecuted(t, log.snapshot())
		}
		fpLog := &searchQueryLog{}
		thirdFP := viewstore.BoardSelection{ProjectID: "prj_svc_3", Fingerprint: "example-key", SearchRanked: true, Limit: 1, Reporter: true, ReporterPrincipalID: orgFirstActors[2].PrincipalID}
		if err := readSearch(context.WithValue(ctx, searchQueryLogKey{}, fpLog), repository, "org_first", thirdFP, true); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
			t.Fatalf("ranked fingerprint third service principal escaped org aggregate cap: %v", err)
		}
		assertNoSearchScanExecuted(t, fpLog.snapshot())

		verifyOrdinaryServingReadWrite(t, repository, "org_first", "wi_serving_write_1", 100)
		verifyOrdinaryServingReadWrite(t, repository, "org_second", "wi_serving_write_2", 100)

		secondTenantThird := viewstore.BoardSelection{ProjectID: "prj_svc_3", SearchText: "example", SearchRanked: true, Limit: 1, Reporter: true, ReporterPrincipalID: orgSecondActors[2].PrincipalID}
		for _, model := range []bool{false, true} {
			if err := readSearch(ctx, repository, "org_second", secondTenantThird, model); err != nil {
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
			t.Fatalf("third service principal could not search after slots were released: %v", err)
		}
	})

	t.Run("serving_2_bounds_org_below_serving_capacity_and_recovers_after_release", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		actorsByOrg := map[tracker.OrganizationID][]tracker.Actor{}
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			actors := seedMemberServiceCredentials(t, f, org, 2)
			actorsByOrg[org] = actors
			for i, actor := range actors {
				project := tracker.ProjectID(fmt.Sprintf("prj_svc_%d", i+1))
				item := tracker.NativeWorkItemID(fmt.Sprintf("wi_svc_%d", i+1))
				seedBoardSearchProjectActor(t, f, org, project, actor, []tracker.NativeWorkItemID{item})
			}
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

		orgFirstActors := actorsByOrg["org_first"]
		orgSecondActors := actorsByOrg["org_second"]

		stop1 := startHostileSearch(t, repository, "org_first", "prj_svc_1", orgFirstActors[0].PrincipalID)

		second := viewstore.BoardSelection{ProjectID: "prj_svc_2", SearchText: "example", SearchRanked: true, Limit: 1, Reporter: true, ReporterPrincipalID: orgFirstActors[1].PrincipalID}
		for _, model := range []bool{false, true} {
			log := &searchQueryLog{}
			if err := readSearch(context.WithValue(ctx, searchQueryLogKey{}, log), repository, "org_first", second, model); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, searchstore.ErrBusy) {
				t.Fatalf("model=%t second service principal escaped serving=2 org cap: %v", model, err)
			}
			assertNoSearchScanExecuted(t, log.snapshot())
		}

		verifyOrdinaryServingReadWrite(t, repository, "org_first", "wi_serving_write_small_1", 101)
		secondTenant := viewstore.BoardSelection{ProjectID: "prj_svc_2", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: orgSecondActors[1].PrincipalID}
		if err := readSearch(ctx, repository, "org_second", secondTenant, false); err != nil {
			t.Fatalf("second tenant search starved on serving=2 pool: %v", err)
		}
		stop1()
		if err := readSearch(ctx, repository, "org_first", second, true); err != nil {
			t.Fatalf("second principal could not search after serving=2 slot released: %v", err)
		}
	})

	t.Run("smallest_supported_pool_serving_1_bounds_search_and_preserves_serving_recovery", func(t *testing.T) {
		poolConfig := postgres.PoolConfig{MaxConnections: 3, ServingConnections: 1, BackgroundConnections: 1, SearchBudget: 150 * time.Millisecond}
		f := newBoardSearchFixtureWithPool(t, poolConfig)
		ctx := t.Context()
		selection := viewstore.BoardSelection{ProjectID: "prj_first", SearchText: "example", Limit: 1, Reporter: true, ReporterPrincipalID: "example"}
		for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
			if err := readSearch(ctx, f.repository, org, selection, false); err != nil {
				t.Fatalf("smallest supported pool failed search for %s: %v", org, err)
			}
		}

		blocker, err := f.admin.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := blocker.Rollback(); err != nil {
				t.Error(err)
			}
		}()
		if _, err := blocker.ExecContext(ctx, "LOCK TABLE native_work_item_search IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		err = readSearch(bounded, f.repository, "org_first", selection, true)
		var pgErr *pgconn.PgError
		timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "57014")
		if !timedOut || !errors.Is(err, searchstore.ErrBusy) {
			t.Fatalf("smallest supported pool hostile search did not fail closed within budget: %v", err)
		}
		verifyOrdinaryServingReadWrite(t, f.repository, "org_first", "wi_serving_write_smallest_1", 102)
	})
}
