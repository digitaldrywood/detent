package cloudentry

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/digitaldrywood/detent/internal/cloudentry/internal/keylock"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var errSharedHubCapacity = errors.New("shared Hub active tenant capacity reached")

var _ RuntimeAdopter = (*sharedHub)(nil)

type SharedHubConfig struct {
	runMaintenance func(*hubmaintenance.Scheduler, context.Context, func(error)) error
	Postgres       postgres.Config
	Configure      func(TenantSpec) ([]byte, error)
	TenantConfig   func([]byte, TenantSpec) (hubserver.Config, error)
}

type sharedHub struct {
	idleLimit     int
	opening       int
	idle          list.List
	closing       map[string]chan struct{}
	entry         *Service
	runtime       *hubserver.HostedRuntime
	transport     *http.Transport
	server        *http.Server
	listener      *hubListener
	done          chan struct{}
	lifecycle     keylock.Mutex
	mu            sync.Mutex
	tenants       map[string]*servedTenant
	draining      bool
	closed        bool
	starting      sync.WaitGroup
	cancel        context.CancelFunc
	scheduler     *hubmaintenance.Scheduler
	schedulerWork sync.WaitGroup
}

type servedTenant struct {
	id         string
	idle       *list.Element
	users      int
	service    *hubserver.Service
	provider   string
	generation int64
	cancel     context.CancelFunc
	afterStop  func(func()) func() bool
	work       sync.WaitGroup
	features   map[string]hubmaintenance.Feature
}

func newSharedHub(entry *Service, runtime *hubserver.HostedRuntime) *sharedHub {
	h := &sharedHub{
		idleLimit: hubmaintenance.TenantLimit,
		entry:     entry,
		runtime:   runtime,
		tenants:   make(map[string]*servedTenant),
		closing:   make(map[string]chan struct{}),
		listener:  &hubListener{incoming: make(chan net.Conn), done: make(chan struct{})},
		done:      make(chan struct{}),
	}
	h.server = &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	h.transport = &http.Transport{
		DialContext:           h.listener.dial,
		DisableCompression:    true,
		IdleConnTimeout:       time.Minute,
		ResponseHeaderTimeout: entry.proxyResponseHeaderTimeout(),
		MaxIdleConns:          16,
	}
	return h
}

func openSharedHub(ctx context.Context, entry *Service, config *SharedHubConfig) (*sharedHub, error) {
	if config == nil || config.Configure == nil || config.TenantConfig == nil {
		return nil, errors.New("shared Hub requires tenant configuration builders")
	}
	rt, err := hubserver.OpenHostedRuntime(ctx, config.Postgres)
	if err != nil {
		return nil, err
	}
	h := newSharedHub(entry, rt)
	go func() {
		defer close(h.done)
		if err := h.server.Serve(h.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			entry.config.Logger.Error("serve shared Hub", "error", err)
		}
	}()
	return h, nil
}

func (h *sharedHub) PoolStats() *pgxpool.Stat {
	if h == nil || h.runtime == nil {
		return nil
	}
	return h.runtime.Stats()
}

func (h *sharedHub) Scheduler() *hubmaintenance.Scheduler {
	if h == nil {
		return nil
	}
	return h.scheduler
}

func (h *sharedHub) Start(ctx context.Context, spec TenantSpec) error {
	return h.ensureTenant(ctx, spec.Organization)
}

func (h *sharedHub) ProvisionTenant(ctx context.Context, org Organization) error {
	cfg, err := h.tenantConfig(ctx, org)
	if err != nil {
		return err
	}
	return h.runtime.ProvisionTenant(ctx, tracker.OrganizationID(org.ID), org.Name, org.Slug, cfg)
}

func (h *sharedHub) ensureTenant(ctx context.Context, org Organization) error {
	t, err := h.acquireTenant(ctx, org)
	if err == nil {
		h.release(ctx, t)
	}
	return err
}

func (h *sharedHub) pin(t *servedTenant) {
	if t.idle != nil {
		h.idle.Remove(t.idle)
		t.idle = nil
	}
	t.users++
	t.work.Add(1)
}

func (h *sharedHub) acquireTenant(ctx context.Context, org Organization) (*servedTenant, error) {
	id := org.ID
	h.mu.Lock()
	t := h.tenants[id]
	if !h.closed && !h.draining && t != nil && t.generation == org.Generation && t.provider == org.ProviderID {
		h.pin(t)
		h.mu.Unlock()
		return t, nil
	}
	h.mu.Unlock()
	if t != nil && org.Generation <= t.generation {
		return nil, ErrOrganizationConflict
	}
	ctx, cancelStartup := context.WithTimeout(ctx, h.entry.config.tenantStartTimeout)
	defer cancelStartup()
	unlock, err := h.lifecycle.LockContext(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var existing *servedTenant
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h.mu.Lock()
		for done := h.closing[id]; done != nil; done = h.closing[id] {
			h.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			h.mu.Lock()
		}
		if h.closed || h.draining {
			h.mu.Unlock()
			return nil, net.ErrClosed
		}
		existing = h.tenants[id]
		if existing != nil && org.Generation <= existing.generation {
			defer h.mu.Unlock()
			if org.Generation != existing.generation || org.ProviderID != existing.provider {
				return nil, ErrOrganizationConflict
			}
			h.pin(existing)
			return existing, nil
		}
		if existing == nil && len(h.tenants)+len(h.closing)+h.opening >= h.idleLimit+hubmaintenance.TenantLimit {
			victims := h.popIdleLocked(1)
			h.mu.Unlock()
			if len(victims) == 0 {
				return nil, errSharedHubCapacity
			}
			h.closeEvicted(ctx, victims)
			continue
		}
		h.opening++
		h.starting.Add(1)
		h.mu.Unlock()
		break
	}
	defer func() {
		h.mu.Lock()
		h.opening--
		h.mu.Unlock()
		h.starting.Done()
	}()
	current, err := h.entry.registry.Organization(ctx, id)
	if err != nil {
		return nil, err
	}
	if !servesGeneration(current, org.ProviderID, org.Generation) {
		return nil, ErrOrganizationConflict
	}
	if existing != nil {
		if err := h.stopTenantContext(ctx, id); err != nil {
			return nil, err
		}
	}
	cfg, err := h.tenantConfig(ctx, current)
	if err != nil {
		return nil, err
	}
	organizationID := tracker.OrganizationID(id)
	if current.Managed && current.State == "allocating" && current.Step == "tenant_files" {
		if err := h.runtime.ProvisionTenant(ctx, organizationID, current.Name, current.Slug, cfg); err != nil {
			return nil, err
		}
	}
	service, err := h.runtime.OpenTenant(ctx, organizationID, cfg)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	features := service.SharedMaintenanceFeatures()
	tenant := &servedTenant{
		id:         id,
		service:    service,
		provider:   current.ProviderID,
		generation: current.Generation,
		cancel:     cancel,
		afterStop:  func(fn func()) func() bool { return context.AfterFunc(lifetime, fn) },
		features:   make(map[string]hubmaintenance.Feature, len(features)),
	}
	for _, feature := range features {
		tenant.features[feature.Name] = feature
	}
	h.mu.Lock()
	if h.closed || h.draining {
		h.mu.Unlock()
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		closeErr := closeServedTenantContext(cleanup, tenant)
		cancelCleanup()
		return nil, errors.Join(net.ErrClosed, closeErr)
	}
	h.pin(tenant)
	h.tenants[id] = tenant
	h.mu.Unlock()
	return tenant, nil
}

func (h *sharedHub) tenantConfig(ctx context.Context, current Organization) (hubserver.Config, error) {
	spec := h.entry.tenantSpec(current)
	config := h.entry.config.SharedHub
	configure := config.Configure
	state, err := h.entry.loadRuntime(ctx)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return hubserver.Config{}, err
	}
	if state != nil && state.Configure != nil {
		configure = state.Configure
	}
	raw, err := configure(spec)
	if err != nil {
		return hubserver.Config{}, err
	}
	cfg, err := config.TenantConfig(raw, spec)
	if err != nil {
		return hubserver.Config{}, err
	}
	cfg.Version, cfg.Commit = h.entry.config.Build.Version, h.entry.config.Build.Commit
	return cfg, nil
}

func (h *sharedHub) Page(ctx context.Context, after string, limit int) ([]hubmaintenance.Tenant, error) {
	pageCtx, cancel := context.WithTimeout(entryBackground(ctx), 30*time.Second)
	defer cancel()
	return h.entry.registry.ReadyPage(pageCtx, after, limit)
}

func (h *sharedHub) AdoptRuntime(ctx context.Context, org Organization, expected string, update hostedplans.HostedRuntimeUpdate) error {
	if h == nil || h.runtime == nil {
		return errors.New("shared runtime adoption is unavailable")
	}
	current, err := h.entry.registry.Organization(ctx, org.ID)
	if err != nil {
		return err
	}
	if current.Generation != org.Generation {
		return corestore.ErrRevisionConflict
	}
	spec := h.entry.tenantSpec(current)
	return h.runtime.AdoptRuntime(ctx, hubmaintenance.Tenant{Organization: current.ID, Generation: current.Generation}, expected, update, spec.RunDetails)
}

func (h *sharedHub) adoptRuntimeStep(ctx context.Context, selected hubmaintenance.Tenant, _ hubmaintenance.Budget) (outcome hubmaintenance.Outcome, err error) {
	defer func() {
		if recover() != nil {
			err = &tenantStepPanicError{organization: selected.Organization, frames: callerFrames(3)}
		}
	}()
	if err := hubmaintenance.RequireTenant(ctx, selected); err != nil {
		return outcome, err
	}
	stepCtx, cancel := context.WithTimeout(corestore.WithWorkload(entryBackground(ctx), corestore.Background), 30*time.Second)
	defer cancel()
	err = h.entry.AdoptPublishedRuntime(stepCtx, selected)
	if errors.Is(err, corestore.ErrNotFound) {
		return outcome, nil
	}
	if err != nil {
		return outcome, err
	}
	return hubmaintenance.Outcome{Items: 1}, nil
}

func (h *sharedHub) startScheduler(ctx context.Context) error {
	features := append(hubserver.HostedMaintenanceSchedule(h.step), hubmaintenance.Feature{
		Name:  "runtime-adoption",
		Bytes: 4 << 20,
		Step:  h.adoptRuntimeStep,
	})
	scheduler, err := hubmaintenance.New(h, features)
	if err != nil {
		return err
	}
	h.scheduler = scheduler
	run := h.entry.config.SharedHub.runMaintenance
	if run == nil {
		run = (*hubmaintenance.Scheduler).Run
	}
	schedCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	h.cancel = cancel
	h.schedulerWork.Go(func() {
		if err := run(scheduler, schedCtx, func(err error) {
			h.entry.config.Logger.Warn("maintain hosted organizations", "error", err)
		}); err != nil && !errors.Is(err, context.Canceled) {
			h.entry.config.Logger.Error("stop shared Hub scheduler", "error", err)
		}
	})
	return nil
}

type tenantStepPanicError struct {
	organization string
	frames       []string
}

func (e *tenantStepPanicError) Error() string { return "tenant maintenance step panicked" }

func callerFrames(skip int) []string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(skip, pcs)])
	var out []string
	for frame, more := frames.Next(); ; frame, more = frames.Next() {
		out = append(out, fmt.Sprintf("%s:%d", frame.Function, frame.Line))
		if !more {
			return out
		}
	}
}

func (h *sharedHub) step(ctx context.Context, selected hubmaintenance.Tenant, budget hubmaintenance.Budget, name string) (outcome hubmaintenance.Outcome, err error) {
	defer func() {
		if recover() != nil {
			err = &tenantStepPanicError{organization: selected.Organization, frames: callerFrames(3)}
		}
	}()
	if err := hubmaintenance.RequireTenant(ctx, selected); err != nil {
		return outcome, err
	}
	stepCtx, cancel := context.WithTimeout(corestore.WithWorkload(entryBackground(ctx), corestore.Background), 30*time.Second)
	defer cancel()
	org, err := h.entry.registry.Organization(stepCtx, selected.Organization)
	if err != nil || org.State != "ready" || org.Generation != selected.Generation {
		return outcome, err
	}
	tenant, err := h.acquireTenant(stepCtx, org)
	if err != nil {
		return outcome, err
	}
	defer h.release(stepCtx, tenant)
	stop := tenant.afterStop(cancel)
	defer stop()
	feature, ok := tenant.features[name]
	if !ok {
		return outcome, nil
	}
	return tenant.service.RunSharedMaintenanceStep(stepCtx, selected, budget, feature)
}

func (h *sharedHub) popIdleLocked(maxCount int) []*servedTenant {
	victims := make([]*servedTenant, 0, maxCount)
	for range maxCount {
		head := h.idle.Front()
		if head == nil {
			break
		}
		victim, ok := head.Value.(*servedTenant)
		if !ok {
			break
		}
		victims = append(victims, victim)
		h.idle.Remove(victim.idle)
		victim.idle = nil
		delete(h.tenants, victim.id)
		h.closing[victim.id] = make(chan struct{})
		h.starting.Add(1)
	}
	return victims
}

func (h *sharedHub) unpin(t *servedTenant) []*servedTenant {
	h.mu.Lock()
	defer h.mu.Unlock()
	t.users--
	t.work.Done()
	if t.users != 0 || h.closed || h.tenants[t.id] != t {
		return nil
	}
	t.idle = h.idle.PushBack(t)
	excess := h.idle.Len() - h.idleLimit
	if excess <= 0 {
		return nil
	}
	return h.popIdleLocked(min(excess, 2))
}

func (h *sharedHub) closeEvicted(ctx context.Context, victims []*servedTenant) {
	for _, victim := range victims {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		err := closeServedTenantContext(cleanup, victim)
		cancel()
		h.mu.Lock()
		close(h.closing[victim.id])
		delete(h.closing, victim.id)
		h.mu.Unlock()
		h.starting.Done()
		if err != nil {
			h.entry.config.Logger.Error("evict idle hosted service", "organization", victim.id, "error", err)
		}
	}
}

func (h *sharedHub) release(ctx context.Context, t *servedTenant) {
	h.closeEvicted(ctx, h.unpin(t))
}

func (h *sharedHub) WaitReady(ctx context.Context, id string) error {
	org, err := h.entry.registry.Organization(ctx, id)
	if err != nil {
		return err
	}
	return h.ensureTenant(ctx, org)
}

func (*sharedHub) Failure(string) error { return nil }

func (h *sharedHub) Stop(id string) error {
	unlock := h.lifecycle.Lock(id)
	defer unlock()
	return h.stopTenant(id)
}

func (h *sharedHub) stopTenant(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return h.stopTenantContext(ctx, id)
}

func (h *sharedHub) stopTenantContext(ctx context.Context, id string) error {
	h.mu.Lock()
	for done := h.closing[id]; done != nil; done = h.closing[id] {
		h.mu.Unlock()
		<-done
		h.mu.Lock()
	}
	t := h.tenants[id]
	if t != nil && t.idle != nil {
		h.idle.Remove(t.idle)
		t.idle = nil
	}
	delete(h.tenants, id)
	h.mu.Unlock()
	if t == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return closeServedTenantContext(cleanup, t)
}

func closeServedTenantContext(ctx context.Context, t *servedTenant) error {
	t.cancel()
	err := t.service.Shutdown(ctx)
	t.work.Wait()
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, t.service.CloseContext(closeCtx))
}

func (h *sharedHub) DrainStreams(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if h.cancel != nil {
		h.cancel()
	}
	h.mu.Lock()
	h.draining = true
	services := make([]*hubserver.Service, 0, len(h.tenants))
	for _, t := range h.tenants {
		services = append(services, t.service)
	}
	h.mu.Unlock()
	if len(services) == 0 {
		return nil
	}
	const maxConcurrent = 16
	sem := make(chan struct{}, min(len(services), maxConcurrent))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, svc := range services {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := svc.DrainStreams(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (h *sharedHub) Close() error {
	return h.CloseContext(context.Background())
}

func (h *sharedHub) CloseContext(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	h.starting.Wait()
	h.schedulerWork.Wait()
	h.transport.CloseIdleConnections()
	err := h.server.Close()
	<-h.done
	h.mu.Lock()
	ids := make([]string, 0, len(h.tenants))
	for id := range h.tenants {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	const maxConcurrent = 16
	if len(ids) > 0 {
		sem := make(chan struct{}, min(len(ids), maxConcurrent))
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		for _, id := range ids {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				unlock := h.lifecycle.Lock(id)
				stopErr := h.stopTenantContext(ctx, id)
				unlock()
				if stopErr != nil {
					mu.Lock()
					errs = append(errs, stopErr)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		err = errors.Join(append([]error{err}, errs...)...)
	}
	return errors.Join(err, h.runtime.Close())
}

func servesGeneration(current Organization, provider string, generation int64) bool {
	return current.ProviderID == provider && current.Generation == generation && (current.State == "ready" || current.Managed && current.State == "allocating")
}

type committedResponseWriter struct {
	http.ResponseWriter
	committed bool
}

func (w *committedResponseWriter) WriteHeader(code int) {
	w.committed = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *committedResponseWriter) Write(p []byte) (int, error) {
	w.committed = true
	return w.ResponseWriter.Write(p)
}

func (w *committedResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		w.committed = true
		flusher.Flush()
	}
}

func (w *committedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

const (
	sharedHubWorkloadHeader     = "X-Detent-Internal-Workload"
	sharedHubWorkloadBackground = "background"
)

func (h *sharedHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqCtx := r.Context()
	if r.Header.Get(sharedHubWorkloadHeader) == sharedHubWorkloadBackground {
		reqCtx = corestore.WithWorkload(entryBackground(reqCtx), corestore.Background)
	}
	r.Header.Del(sharedHubWorkloadHeader)
	id, generation, ok := strings.Cut(r.Host, ".")
	tracked := &committedResponseWriter{ResponseWriter: w}
	defer func() {
		value := recover()
		if value == nil {
			return
		}
		errVal, isErr := value.(error)
		aborted := isErr && errors.Is(errVal, http.ErrAbortHandler)
		if !aborted {
			h.entry.config.Logger.ErrorContext(reqCtx, "shared Hub request panicked", "organization", id, "frames", callerFrames(3))
		}
		if aborted || tracked.committed {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
	}()
	h.mu.Lock()
	t := h.tenants[id]
	if !ok || h.closed || t == nil || generation != strconv.FormatInt(t.generation, 10) {
		h.mu.Unlock()
		tracked.Header().Set("Retry-After", "1")
		http.Error(tracked, "tenant unavailable", http.StatusServiceUnavailable)
		return
	}
	h.pin(t)
	h.mu.Unlock()
	defer h.release(reqCtx, t)
	ctx, cancel := context.WithCancel(reqCtx)
	stop := t.afterStop(cancel)
	defer func() { stop(); cancel() }()
	current, err := h.entry.registry.Organization(ctx, id)
	if err != nil || !servesGeneration(current, t.provider, t.generation) {
		http.Error(tracked, "tenant unavailable", http.StatusServiceUnavailable)
		return
	}
	r.Host = "tenant"
	t.service.Handler().ServeHTTP(tracked, r.WithContext(ctx))
}

type hubRoute struct {
	host         *sharedHub
	organization Organization
}

func (s *Service) sharedTransport(organization Organization) (http.RoundTripper, error) {
	return hubRoute{host: s.sharedHub, organization: organization}, nil
}

func (route hubRoute) RoundTrip(r *http.Request) (*http.Response, error) {
	h := route.host
	ctx := r.Context()
	background := entryWorkload(ctx) == corestore.Background || corestore.WorkloadOr(ctx, corestore.Serving) == corestore.Background
	if background {
		ctx = corestore.WithWorkload(entryBackground(ctx), corestore.Background)
	}
	t, err := h.acquireTenant(ctx, route.organization)
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	defer h.release(ctx, t)
	request := r.Clone(ctx)
	request.Host = route.organization.ID + "." + strconv.FormatInt(route.organization.Generation, 10)
	request.Header.Del(sharedHubWorkloadHeader)
	if background {
		request.Header.Set(sharedHubWorkloadHeader, sharedHubWorkloadBackground)
	}
	return h.transport.RoundTrip(request)
}

type hubListener struct {
	incoming chan net.Conn
	done     chan struct{}
	once     sync.Once
}

func (l *hubListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	return nil, errors.Join(net.ErrClosed, ctx.Err(), client.Close(), server.Close())
}

func (l *hubListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *hubListener) Close() error { l.once.Do(func() { close(l.done) }); return nil }
func (*hubListener) Addr() net.Addr { return &net.UnixAddr{Name: "shared-hub", Net: "pipe"} }
