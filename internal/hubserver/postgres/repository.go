package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/pgtransport"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/projectreads"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type PoolConfig struct {
	MaxConnections        int
	ServingConnections    int
	BackgroundConnections int
	SearchBudget          time.Duration
}

const (
	defaultBoardSearchBudget = 750 * time.Millisecond
	maxBoardSearchOrgSlots   = 4
)

func boardSearchOrgSlots(serving int) int {
	if serving <= 2 {
		return 1
	}
	return min(serving-1, max(2, min(serving/2, maxBoardSearchOrgSlots)))
}

func servingTenantSlots(serving int) int {
	if serving <= 1 {
		return 1
	}
	return max(1, serving/2)
}

type tenantServingLimiter struct {
	limit   int
	mu      sync.Mutex
	tenants map[tracker.OrganizationID]*tenantServingSlot
}

type tenantServingSlot struct {
	sem  chan struct{}
	refs int
}

func newTenantServingLimiter(limit int) *tenantServingLimiter {
	if limit <= 0 {
		return nil
	}
	return &tenantServingLimiter{limit: limit, tenants: make(map[tracker.OrganizationID]*tenantServingSlot)}
}

func (l *tenantServingLimiter) acquire(ctx context.Context, organization tracker.OrganizationID) (func(), error) {
	if l == nil || l.limit <= 0 {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	slot := l.tenants[organization]
	if slot == nil {
		slot = &tenantServingSlot{sem: make(chan struct{}, l.limit)}
		l.tenants[organization] = slot
	}
	slot.refs++
	l.mu.Unlock()
	dropRef := func() {
		l.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(l.tenants, organization)
		}
		l.mu.Unlock()
	}
	select {
	case slot.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-slot.sem
				dropRef()
			})
		}, nil
	case <-ctx.Done():
		dropRef()
		return nil, ctx.Err()
	}
}

type Repository struct {
	bound          bool
	organization   tracker.OrganizationID
	leaseClock     func() time.Time
	searchBudget   time.Duration
	pool           *pgxpool.Pool
	runtime        *Runtime
	serving        chan struct{}
	servingTenants *tenantServingLimiter
	background     chan struct{}
	boardCommitMu  sync.RWMutex
	boardCommitted func()
}

var ErrPoolConfig = errors.New("PostgreSQL pool requires positive serving and background budgets plus one reserved health connection within its connection limit")
var ErrWorkload = errors.New("unknown PostgreSQL workload")

var _ corestore.Repository = (*Repository)(nil)

func NewRepository(ctx context.Context, pool *pgxpool.Pool, config PoolConfig, leaseClock ...func() time.Time) (*Repository, error) {
	if len(leaseClock) > 1 {
		return nil, ErrPoolConfig
	}
	if pool == nil || config.MaxConnections < 3 || config.ServingConnections < 1 || config.BackgroundConnections < 1 || config.ServingConnections >= config.MaxConnections || config.BackgroundConnections > config.MaxConnections-config.ServingConnections || config.BackgroundConnections > config.MaxConnections-2 || int(pool.Config().MaxConns) != config.MaxConnections {
		return nil, ErrPoolConfig
	}
	serving := min(config.ServingConnections, config.MaxConnections-config.BackgroundConnections-1)
	runtime, err := NewRuntime(ctx, pool, pool)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	var clock func() time.Time
	if len(leaseClock) == 1 {
		clock = leaseClock[0]
	}
	searchBudget := config.SearchBudget
	if searchBudget <= 0 {
		searchBudget = defaultBoardSearchBudget
	}
	return &Repository{leaseClock: clock, searchBudget: searchBudget, pool: pool, runtime: runtime, serving: make(chan struct{}, serving), servingTenants: newTenantServingLimiter(servingTenantSlots(serving)), background: make(chan struct{}, config.BackgroundConnections)}, nil
}

func (r *Repository) ForOrganization(organization tracker.OrganizationID, generation int64, transactionLimit time.Duration) (*Repository, error) {
	if transactionLimit <= 0 {
		transactionLimit = 30 * time.Second
	}
	pools, err := r.runtime.pools.ForOrganization(organization, generation, transactionLimit)
	if err != nil {
		return nil, err
	}
	return &Repository{
		bound:          true,
		organization:   organization,
		leaseClock:     r.leaseClock,
		searchBudget:   r.searchBudget,
		pool:           r.pool,
		runtime:        &Runtime{reader: r.pool, writer: r.pool, pools: pools},
		serving:        r.serving,
		servingTenants: r.servingTenants,
		background:     r.background,
	}, nil
}

func (r *Repository) SetBoardCommitNotifier(notify func()) {
	r.boardCommitMu.Lock()
	r.boardCommitted = notify
	r.boardCommitMu.Unlock()
}

func (r *Repository) notifyBoardCommit() {
	r.boardCommitMu.RLock()
	notify := r.boardCommitted
	r.boardCommitMu.RUnlock()
	if notify != nil {
		notify()
	}
}

func (r *Repository) Close() error {
	r.runtime.pools.Close()
	return nil
}

func (r *Repository) Ping(ctx context.Context) error {
	return r.pool.Ping(ctx)
}

func (r *Repository) Stats() *pgxpool.Stat {
	return r.pool.Stat()
}

func (r *Repository) WorkloadCapacities() (serving, background int) {
	return cap(r.serving), cap(r.background)
}

func (r *Repository) Read(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(corestore.Reader) error) error {
	return r.transaction(ctx, organization, workload, true, func(session *session) error { return read(session) })
}

func (r *Repository) Write(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, write func(corestore.Writer) error) error {
	return r.transaction(ctx, organization, workload, false, func(session *session) error { return write(session) })
}

func (r *Repository) transaction(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, readOnly bool, run func(*session) error) error {
	return r.transactionIsolation(ctx, organization, workload, readOnly, pgx.ReadCommitted, run)
}

const internalWriteAttempts = 4

func (r *Repository) internalWrite(ctx context.Context, organization tracker.OrganizationID, run func(*session) error) error {
	for attempt := 1; ; attempt++ {
		err := r.transaction(ctx, organization, corestore.Background, false, run)
		if attempt == internalWriteAttempts || !pgcore.RetryableConflict(err) {
			return err
		}
		delay := time.Duration(10<<(attempt-1)) * time.Millisecond
		if offset, err := rand.Int(rand.Reader, big.NewInt(int64(delay/2)+1)); err == nil {
			delay = delay/2 + time.Duration(offset.Int64())
		}
		wait, cancel := context.WithTimeout(ctx, delay)
		<-wait.Done()
		cancel()
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
	}
}

func WithTransactionTiming(ctx context.Context, observe func(string, time.Time), statements ...func(time.Time, string)) context.Context {
	return pgcore.WithTransactionTiming(ctx, observe, statements...)
}

func transactionSpan(ctx context.Context, name string) func() {
	return pgcore.TransactionSpan(ctx, name)
}

func (r *Repository) transactionIsolation(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, readOnly bool, isolation pgx.TxIsoLevel, run func(*session) error) error {
	if r.bound && r.organization != organization {
		return corestore.ErrTenantMismatch
	}
	if request, ok := ctx.Value(readRequestKey{}).(*readRequest); ok {
		if request.repository != r || request.session.organization != organization || workload != corestore.Serving || !readOnly {
			return corestore.ErrTenantMismatch
		}
		return run(request.session)
	}
	if workload == corestore.Serving {
		workload = corestore.WorkloadOr(ctx, workload)
	}
	finishAdmission := transactionSpan(ctx, "pg_admission")
	release, err := r.acquire(ctx, organization, workload)
	finishAdmission()
	if err != nil {
		return err
	}
	defer release()
	return r.begin(ctx, organization, readOnly, isolation, run)
}

func (r *Repository) leafTransaction(ctx context.Context, organization tracker.OrganizationID, readOnly bool, run func(*session) error) error {
	if r.bound && r.organization != organization {
		return corestore.ErrTenantMismatch
	}
	if request, ok := ctx.Value(readRequestKey{}).(*readRequest); ok && readOnly {
		if request.repository != r || request.session.organization != organization {
			return corestore.ErrTenantMismatch
		}
		return run(request.session)
	}
	return r.begin(ctx, organization, readOnly, pgx.ReadCommitted, run)
}

func (r *Repository) transportOptions(options pgtransport.Options) pgtransport.Options {
	if r.leaseClock != nil {
		now := r.leaseClock().UTC()
		options.LeaseClock = &now
	}
	return options
}

func (r *Repository) begin(ctx context.Context, organization tracker.OrganizationID, readOnly bool, isolation pgx.TxIsoLevel, run func(*session) error) (resultErr error) {
	if !readOnly {
		corestore.StopReadReplay(ctx)
	}
	finishBegin := transactionSpan(ctx, "pg_begin")
	tx, err := r.runtime.Begin(ctx, organization, r.transportOptions(pgtransport.Options{Isolation: isolation, ReadOnly: readOnly}))
	finishBegin()
	if err != nil {
		return mapError(ctx, err)
	}
	defer func() {
		if cleanupErr := tx.Rollback(ctx); cleanupErr != nil {
			cleanupErr = mapError(ctx, cleanupErr)
			if resultErr == nil {
				resultErr = fmt.Errorf("rollback PostgreSQL transaction: %w", cleanupErr)
			} else {
				resultErr = fmt.Errorf("%w (rollback also failed: %s)", resultErr, cleanupErr.Error())
			}
		}
	}()
	finishCallback := transactionSpan(ctx, "pg_callback")
	db := timedQueries{DBTX: tx}
	owner := &session{projectReads: projectreads.New(ctx, r.pool, readOnly), organization: organization, queries: pgquery.New(db), db: db, readOnly: readOnly, leaseClock: r.leaseClock, searchBudget: r.searchBudget, searchOrgSlots: boardSearchOrgSlots(cap(r.serving)), flushesBoardDeltas: !readOnly}
	err = func() error {
		defer finishCallback()
		return run(owner)
	}()
	if err != nil {
		return mapError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	hasDelivery := len(owner.boardDeltas) != 0
	if !readOnly {
		if err := owner.flushBoardDeltas(ctx); err != nil {
			return err
		}
		runnerWrote, err := owner.flushRunnerDeltas(ctx)
		if err != nil {
			return err
		}
		hasDelivery = hasDelivery || runnerWrote
	}
	finishCommit := transactionSpan(ctx, "pg_commit")
	started := time.Now()
	err = tx.Commit(ctx)
	observeStatement(ctx, started, "COMMIT")
	finishCommit()
	if err == nil && hasDelivery {
		r.notifyBoardCommit()
	}
	if !readOnly {
		if errors.Is(err, pgtransport.ErrStaleGeneration) {
			return errors.Join(corestore.ErrRevisionConflict, err)
		}
		return pgcore.MapCommitError(ctx, err)
	}
	return mapError(ctx, err)
}

func (r *Repository) acquire(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload) (func(), error) {
	slots := r.serving
	switch workload {
	case corestore.Serving:
	case corestore.Background:
		slots = r.background
	default:
		return nil, ErrWorkload
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var releaseTenant func()
	if workload == corestore.Serving && r.bound && r.servingTenants != nil {
		var err error
		releaseTenant, err = r.servingTenants.acquire(ctx, organization)
		if err != nil {
			return nil, err
		}
	}
	select {
	case slots <- struct{}{}:
		return func() {
			<-slots
			if releaseTenant != nil {
				releaseTenant()
			}
		}, nil
	case <-ctx.Done():
		if releaseTenant != nil {
			releaseTenant()
		}
		return nil, ctx.Err()
	}
}

type projectAccessKey struct {
	principal string
	project   tracker.ProjectID
	role      string
}

type session struct {
	boardDeltas             []boardAppend
	runnerChanges           runnerfleet.ChangeTracker
	flushesBoardDeltas      bool
	archiveAccountingLocked bool
	archiveBillingPresent   bool
	archiveCounterLocked    bool
	insertedArchive         *artifactstore.ArchiveObject
	collaborationLocked     bool
	collaborationUsed       int64

	leaseClock         func() time.Time
	searchBudget       time.Duration
	searchOrgSlots     int
	searchDeadline     time.Time
	searchBudgetLimits bool
	searchAdmitted     bool
	cacheMu            sync.Mutex
	projectGrants      map[projectAccessKey]accessstore.ProjectGrant
	tokenGrants        map[projectAccessKey]accessstore.TokenGrant
	projectReads       projectreads.Reader
	credentials        map[string]accessstore.Credential
	members            map[string]accessstore.Member
	organizationRecord *accessstore.Organization
	db                 pgquery.DBTX
	readOnly           bool
	organization       tracker.OrganizationID
	queries            *pgquery.Queries
}

func (s *session) transactionHandle() pgcore.Transaction {
	return pgcore.Transaction{Organization: s.organization, DB: s.db, Queries: s.queries}
}

func (s *session) checkOrganization(organization tracker.OrganizationID) error {
	return s.transactionHandle().CheckOrganization(organization)
}

func checkPage(limit int) error {
	if limit < 1 || limit > corestore.MaxPageSize {
		return corestore.ErrInvalidPage
	}
	return nil
}

func affected(ctx context.Context, rows int64, err error) error {
	return pgcore.Affected(ctx, rows, err)
}

func updated(ctx context.Context, err error) error {
	return pgcore.Updated(ctx, err)
}

func mapError(ctx context.Context, err error) error {
	if errors.Is(err, pgtransport.ErrStaleGeneration) {
		return errors.Join(corestore.ErrRevisionConflict, err)
	}
	return pgcore.MapError(ctx, err)
}
