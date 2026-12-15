package hubserver

import (
	"container/list"
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/boardops"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type dashboardCredentialWriter struct{ header http.Header }

func (w *dashboardCredentialWriter) Header() http.Header         { return w.header }
func (w *dashboardCredentialWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *dashboardCredentialWriter) WriteHeader(int)             {}

type dashboardFrame struct {
	sequence int64
	event    string
	data     string
	terminal bool
}

type dashboardSubscription struct {
	request        *http.Request
	claims         any
	scope          hubscope.NativeScope
	params         url.Values
	workspace      string
	item           string
	board          bool
	initial        bool
	sequence       int64
	grantVersion   string
	epoch          uint64
	access         viewstore.BoardDeliveryAccess
	authAt         time.Time
	more           bool
	terminal       bool
	frames         chan dashboardFrame
	done           chan struct{}
	abort          func()
	closed         atomic.Bool
	closeOnce      sync.Once
	element        *list.Element
	waiter         *boardops.Waiter
	runnerWaiter   *boardops.RunnerWaiter
	nextTransition time.Time
}

func (s *dashboardSubscription) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.done)
		if s.abort != nil {
			s.abort()
		}
	})
}

func (s *dashboardSubscription) enqueue(frame dashboardFrame) bool {
	if s.closed.Load() {
		return false
	}
	select {
	case s.frames <- frame:
		return true
	default:
		s.close()
		return false
	}
}

func (s *dashboardSubscription) reset(sequence int64) {
	for {
		select {
		case <-s.frames:
		default:
			s.terminal = true
			s.enqueue(dashboardFrame{sequence: sequence, event: "reset", data: "{}", terminal: true})
			return
		}
	}
}

type dashboardProjectKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
}

func (s *dashboardSubscription) projectKey() dashboardProjectKey {
	return dashboardProjectKey{s.scope.Organization, s.scope.Project}
}

type dashboardProjectState struct {
	head   viewstore.BoardSequence
	live   bool
	access map[*dashboardSubscription]viewstore.BoardDeliveryAccess
	err    error
}

type dashboardRunnerOrgState struct {
	head   runnerstore.ChangeSequence
	access map[*dashboardSubscription]viewstore.BoardDeliveryAccess
	err    error
}

type dashboardDelivery struct {
	service      *Service
	config       hubdeps.DashboardDelivery
	mu           sync.Mutex
	subs         list.List
	tenants      map[tracker.OrganizationID]int
	projects     map[dashboardProjectKey]map[*dashboardSubscription]struct{}
	runnerOrgs   map[tracker.OrganizationID]map[*dashboardSubscription]struct{}
	closed       bool
	lazy         bool
	wake         chan struct{}
	cancel       context.CancelFunc
	done         chan struct{}
	epoch        uint64
	remaining    int
	states       map[dashboardProjectKey]dashboardProjectState
	runnerStates map[tracker.OrganizationID]dashboardRunnerOrgState
}

func newDashboardDelivery(s *Service) *dashboardDelivery {
	return &dashboardDelivery{
		service: s, config: boardops.DeliveryConfig(s.config.Deps().DashboardDelivery),
		tenants:      make(map[tracker.OrganizationID]int),
		projects:     make(map[dashboardProjectKey]map[*dashboardSubscription]struct{}),
		runnerOrgs:   make(map[tracker.OrganizationID]map[*dashboardSubscription]struct{}),
		states:       make(map[dashboardProjectKey]dashboardProjectState),
		runnerStates: make(map[tracker.OrganizationID]dashboardRunnerOrgState),
		wake:         make(chan struct{}, 1),
	}
}

func (d *dashboardDelivery) startLocked() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.cancel = cancel
	d.done = done
	go d.run(ctx, done)
}

func (d *dashboardDelivery) start() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.done != nil {
		return
	}
	d.startLocked()
}

func (d *dashboardDelivery) stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.closed = true
	cancel := d.cancel
	d.cancel = nil
	done := d.done
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (d *dashboardDelivery) add(sub *dashboardSubscription) bool {
	d.mu.Lock()
	for d.lazy && !d.closed && d.cancel == nil && d.done != nil {
		done := d.done
		d.mu.Unlock()
		<-done
		d.mu.Lock()
	}
	defer d.mu.Unlock()
	if d.closed || d.tenants[sub.scope.Organization] >= d.config.TenantLimit {
		return false
	}
	if d.lazy && d.done == nil {
		d.startLocked()
	}
	sub.frames = make(chan dashboardFrame, d.config.QueueSize)
	sub.done = make(chan struct{})
	if sub.waiter == nil && sub.runnerWaiter == nil {
		sub.more = true
	}
	sub.element = d.subs.PushBack(sub)
	if sub.runnerWaiter != nil {
		org := sub.scope.Organization
		if d.runnerOrgs[org] == nil {
			d.runnerOrgs[org] = make(map[*dashboardSubscription]struct{})
		}
		d.runnerOrgs[org][sub] = struct{}{}
	} else {
		key := sub.projectKey()
		if d.projects[key] == nil {
			d.projects[key] = make(map[*dashboardSubscription]struct{})
		}
		d.projects[key][sub] = struct{}{}
	}
	d.tenants[sub.scope.Organization]++
	select {
	case d.wake <- struct{}{}:
	default:
	}
	return true
}

func (d *dashboardDelivery) registerBoardWaiter(reg boardops.WaitRegistration) (<-chan struct{}, func(), bool) {
	sub := &dashboardSubscription{scope: reg.Scope, sequence: reg.Sequence, grantVersion: reg.GrantVersion, access: reg.Access, waiter: reg.Waiter}
	if !d.add(sub) {
		return nil, nil, false
	}
	return sub.done, func() { d.remove(sub) }, true
}

func (d *dashboardDelivery) registerRunnerWaiter(reg boardops.RunnerWaitRegistration) (<-chan struct{}, func(), bool) {
	sub := &dashboardSubscription{scope: reg.Scope, sequence: reg.Sequence, grantVersion: reg.GrantVersion, access: reg.Access, runnerWaiter: reg.Waiter, nextTransition: reg.NextTransition}
	if !d.add(sub) {
		return nil, nil, false
	}
	return sub.done, func() { d.remove(sub) }, true
}

func (d *dashboardDelivery) detachLocked(sub *dashboardSubscription) {
	if sub.element != nil {
		d.subs.Remove(sub.element)
		sub.element = nil
		if sub.runnerWaiter != nil {
			org := sub.scope.Organization
			delete(d.runnerOrgs[org], sub)
			if len(d.runnerOrgs[org]) == 0 {
				delete(d.runnerOrgs, org)
			}
		} else {
			key := sub.projectKey()
			delete(d.projects[key], sub)
			if len(d.projects[key]) == 0 {
				delete(d.projects, key)
			}
		}
		d.tenants[sub.scope.Organization]--
		if d.tenants[sub.scope.Organization] == 0 {
			delete(d.tenants, sub.scope.Organization)
		}
	}
}

func (d *dashboardDelivery) detach(sub *dashboardSubscription) {
	sub.close()
	d.mu.Lock()
	d.detachLocked(sub)
	d.mu.Unlock()
}

func (d *dashboardDelivery) remove(sub *dashboardSubscription) {
	sub.close()
	d.mu.Lock()
	d.detachLocked(sub)
	var cancel context.CancelFunc
	var done chan struct{}
	if d.lazy && d.subs.Len() == 0 && d.done != nil {
		cancel = d.cancel
		d.cancel = nil
		done = d.done
	}
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (d *dashboardDelivery) changed() {
	d.epoch++
	d.states = make(map[dashboardProjectKey]dashboardProjectState)
	d.runnerStates = make(map[tracker.OrganizationID]dashboardRunnerOrgState)
	d.mu.Lock()
	d.remaining = d.subs.Len()
	d.mu.Unlock()
}

func (d *dashboardDelivery) runnerOrgState(ctx context.Context, org tracker.OrganizationID, now time.Time) dashboardRunnerOrgState {
	if state, ok := d.runnerStates[org]; ok {
		return state
	}
	d.mu.Lock()
	members := d.runnerOrgs[org]
	subs := make([]*dashboardSubscription, 0, len(members))
	subjects := make([]viewstore.BoardDeliverySubject, 0, len(members))
	for sub := range members {
		authority := d.service.accessAuthority(sub.scope, false)
		subs = append(subs, sub)
		subjects = append(subjects, viewstore.BoardDeliverySubject{
			CredentialID: authority.CredentialID, CredentialHash: authority.Hash, UserID: authority.UserID,
			MembershipID: authority.MembershipID, SessionHash: authority.SessionHash,
		})
	}
	d.mu.Unlock()
	if len(subjects) == 0 {
		return dashboardRunnerOrgState{}
	}
	state := dashboardRunnerOrgState{}
	repository := d.service.config.TenantRepository
	if repository == nil {
		state.err = hubapi.NativeWorkItemStorageUnavailable()
	} else {
		state.err = repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
			reader, ok := r.(runnerstore.RunnerChangeReader)
			if !ok {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			current, err := reader.RunnerChangeDeliveryState(ctx, subjects, now)
			if err != nil {
				return err
			}
			if len(current.Access) != len(subs) {
				return viewstore.ErrInvalidView
			}
			state.head = current.Head
			state.access = make(map[*dashboardSubscription]viewstore.BoardDeliveryAccess, len(subs))
			for i, sub := range subs {
				state.access[sub] = current.Access[i]
			}
			return nil
		})
	}
	if ctx.Err() == nil {
		d.runnerStates[org] = state
	}
	return state
}

func (d *dashboardDelivery) projectState(ctx context.Context, key dashboardProjectKey, now time.Time) dashboardProjectState {
	if state, ok := d.states[key]; ok {
		return state
	}
	d.mu.Lock()
	members := d.projects[key]
	subs := make([]*dashboardSubscription, 0, len(members))
	subjects := make([]viewstore.BoardDeliverySubject, 0, len(members))
	for sub := range members {
		authority := d.service.accessAuthority(sub.scope, false)
		subs = append(subs, sub)
		subjects = append(subjects, viewstore.BoardDeliverySubject{
			CredentialID: authority.CredentialID, CredentialHash: authority.Hash, UserID: authority.UserID,
			MembershipID: authority.MembershipID, SessionHash: authority.SessionHash,
		})
	}
	d.mu.Unlock()
	if len(subjects) == 0 {
		return dashboardProjectState{}
	}
	state := dashboardProjectState{}
	repository := d.service.config.TenantRepository
	if repository == nil {
		state.err = hubapi.NativeWorkItemStorageUnavailable()
	} else {
		state.err = repository.ReadTenant(ctx, key.organization, corestore.Serving, func(r tenantstore.Reader) error {
			reader, ok := r.(viewstore.BoardDeliveryReader)
			if !ok {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			current, err := reader.BoardDeliveryState(ctx, key.project, subjects, now)
			if err != nil {
				return err
			}
			if len(current.Access) != len(subs) {
				return viewstore.ErrInvalidView
			}
			state.head, state.live = current.Head, current.ProjectLive
			state.access = make(map[*dashboardSubscription]viewstore.BoardDeliveryAccess, len(subs))
			for i, sub := range subs {
				state.access[sub] = current.Access[i]
			}
			return nil
		})
	}
	if ctx.Err() == nil {
		d.states[key] = state
	}
	return state
}

func (d *dashboardDelivery) run(ctx context.Context, done chan struct{}) {
	defer func() {
		d.mu.Lock()
		if !d.lazy {
			d.closed = true
		}
		closing := d.closed
		if d.done == done {
			d.done = nil
			d.cancel = nil
		}
		var leftover []*dashboardSubscription
		if closing {
			for e := d.subs.Front(); e != nil; e = d.subs.Front() {
				sub, ok := e.Value.(*dashboardSubscription)
				if !ok {
					d.mu.Unlock()
					panic("invalid dashboard subscription")
				}
				d.detachLocked(sub)
				leftover = append(leftover, sub)
			}
		}
		d.mu.Unlock()
		for _, sub := range leftover {
			sub.close()
		}
		close(done)
	}()
	d.states = make(map[dashboardProjectKey]dashboardProjectState)
	timer := d.config.NewTimer(boardops.DeliveryJitter(time.Second))
	timer.Stop()
	var recoveryTicks <-chan time.Time
	defer timer.Stop()
	continuation := d.config.NewTimer(boardops.DeliveryJitter(10 * time.Millisecond))
	continuation.Stop()
	var continuationTicks <-chan time.Time
	defer continuation.Stop()
	for {
		recoverTick := false
		select {
		case <-ctx.Done():
			return
		case <-d.service.database.dashboardCommitted:
			recoverTick = true
		case <-d.wake:
			d.mu.Lock()
			d.remaining = d.subs.Len()
			d.mu.Unlock()
		case <-continuationTicks:
		case <-recoveryTicks:
			recoverTick = true
			timer.Reset(boardops.DeliveryJitter(time.Second))
		}
		d.mu.Lock()
		active := d.subs.Len() > 0
		if !active && d.lazy {
			d.cancel = nil
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		if !active {
			timer.Stop()
			continuation.Stop()
			recoveryTicks, continuationTicks = nil, nil
			continue
		}
		if recoveryTicks == nil {
			recoveryTicks = timer.C
			timer.Reset(boardops.DeliveryJitter(time.Second))
			recoverTick = true
		}
		if recoverTick {
			d.changed()
		}

		tick, cancel := context.WithTimeout(ctx, d.service.config.RequestBudget)
		d.deliver(tick)
		cancel()
		if d.lazy {
			d.mu.Lock()
			empty := d.subs.Len() == 0
			if empty {
				d.cancel = nil
			}
			d.mu.Unlock()
			if empty {
				return
			}
		}
		if d.remaining > 0 {
			continuation.Reset(boardops.DeliveryJitter(10 * time.Millisecond))
			continuationTicks = continuation.C
		} else {
			continuation.Stop()
			continuationTicks = nil
		}
	}
}

func (d *dashboardDelivery) deliver(ctx context.Context) {
	for range d.config.Budget {
		if d.remaining <= 0 || ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		e := d.subs.Front()
		if e == nil {
			d.remaining = 0
			d.mu.Unlock()
			return
		}
		sub, ok := e.Value.(*dashboardSubscription)
		if !ok {
			panic("invalid dashboard subscription")
		}
		d.subs.MoveToBack(e)
		d.remaining--
		d.mu.Unlock()
		if sub.closed.Load() {
			d.detach(sub)
			continue
		}
		if sub.terminal || !sub.more && sub.epoch == d.epoch {
			continue
		}
		now := d.service.config.Clock()
		if sub.runnerWaiter != nil {
			if d.deliverRunnerSub(ctx, sub, now) {
				return
			}
			continue
		}
		state := d.projectState(ctx, sub.projectKey(), now)
		access, observed := state.access[sub]
		if !observed && state.err == nil && sub.waiter != nil {
			delete(d.states, sub.projectKey())
			state = d.projectState(ctx, sub.projectKey(), now)
			access, observed = state.access[sub]
		}
		if state.err == nil && observed && !sub.more && !sub.initial && state.live &&
			sub.sequence == state.head.Sequence && sub.sequence >= state.head.ReplayFloor &&
			access.Live && access == sub.access && (access.ExpiresAt.IsZero() || now.Before(access.ExpiresAt)) &&
			(sub.waiter != nil || now.Before(sub.authAt)) {
			sub.epoch = d.epoch
			continue
		}
		more, err := false, state.err
		if err == nil {
			if sub.waiter != nil {
				more, err = d.service.deliverBoardWaiter(ctx, d, sub)
			} else {
				more, err = d.service.dashboardPage(ctx, d, sub)
			}
			if err == nil && observed {
				if sub.waiter == nil && (!now.Before(sub.authAt) || access != sub.access) {
					sub.authAt = now.Add(20 * time.Second)
				}
				sub.access = access
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				d.mu.Lock()
				d.remaining = max(d.remaining, d.subs.Len())
				d.mu.Unlock()
				return
			}
			if sub.waiter != nil {
				sub.terminal = true
				sub.waiter.Deliver(boardops.WaitOutcome{Err: err})
			} else {
				if !errors.Is(err, context.Canceled) {
					d.service.config.Logger.ErrorContext(ctx, "deliver dashboard page", "error", err)
				}
				sub.reset(sub.sequence)
			}
			more = false
		}
		sub.epoch, sub.more = d.epoch, more
		if more {
			d.mu.Lock()
			d.remaining = max(d.remaining, d.subs.Len())
			d.mu.Unlock()
		}
	}
}

func (d *dashboardDelivery) deliverRunnerSub(ctx context.Context, sub *dashboardSubscription, now time.Time) bool {
	state := d.runnerOrgState(ctx, sub.scope.Organization, now)
	access, observed := state.access[sub]
	if !observed && state.err == nil {
		delete(d.runnerStates, sub.scope.Organization)
		state = d.runnerOrgState(ctx, sub.scope.Organization, now)
		access, observed = state.access[sub]
	}
	if state.err == nil && observed && !sub.more &&
		sub.sequence == state.head.Sequence && sub.sequence >= state.head.ReplayFloor &&
		access.Live && access == sub.access && (access.ExpiresAt.IsZero() || now.Before(access.ExpiresAt)) &&
		(sub.nextTransition.IsZero() || now.Before(sub.nextTransition)) {
		sub.epoch = d.epoch
		return false
	}
	more, err := false, state.err
	if err == nil {
		more, err = d.service.deliverRunnerWaiter(ctx, d, sub)
		if err == nil && observed {
			sub.access = access
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			d.mu.Lock()
			d.remaining = max(d.remaining, d.subs.Len())
			d.mu.Unlock()
			return true
		}
		sub.terminal = true
		sub.runnerWaiter.Deliver(boardops.RunnerWaitOutcome{Err: err})
		more = false
	}
	sub.epoch, sub.more = d.epoch, more
	if more {
		d.mu.Lock()
		d.remaining = max(d.remaining, d.subs.Len())
		d.mu.Unlock()
	}
	return false
}

func (s *Service) serveDashboardEvents(c echo.Context, scope hubscope.NativeScope, sequence int64, initial, board bool, workspace, item string) error {
	d := s.dashboard
	if d == nil {
		return c.NoContent(http.StatusServiceUnavailable)
	}
	sub := &dashboardSubscription{request: c.Request().Clone(c.Request().Context()), claims: c.Get(hostedSharedClaimsKey), scope: scope, params: c.QueryParams(), workspace: workspace, item: item, board: board, initial: initial, sequence: sequence}
	sub.params.Del("board")
	sub.params.Del("since")
	setDeadline := boardops.NewSSEDeadline(c, s.config.Logger)
	sub.abort = func() { setDeadline(time.Now()) }
	if !d.add(sub) {
		return c.NoContent(http.StatusTooManyRequests)
	}
	return boardops.ServeSSE(c, boardops.SSEStream[dashboardFrame]{
		Frames:      sub.frames,
		Decode:      func(f dashboardFrame) (int64, string, string, bool) { return f.sequence, f.event, f.data, f.terminal },
		Done:        sub.done,
		Closed:      sub.closed.Load,
		Remove:      func() { d.remove(sub) },
		SetDeadline: setDeadline,
		NewTimer: func(dur time.Duration) (<-chan time.Time, func(time.Duration), func()) {
			t := d.config.NewTimer(dur)
			return t.C, t.Reset, t.Stop
		},
		HeartbeatDur: func() time.Duration { return boardops.DeliveryJitter(20 * time.Second) },
	})
}

func (s *Service) dashboardPage(ctx context.Context, d *dashboardDelivery, sub *dashboardSubscription) (bool, error) {
	ctx = s.runDetailContext(ctx)
	c := s.echo.NewContext(sub.request.WithContext(ctx), &dashboardCredentialWriter{header: make(http.Header)})
	c.Set(hostedSharedClaimsKey, sub.claims)
	credential, _, err := s.appCredentialContext(ctx, c)
	if err != nil {
		return false, err
	}
	if credential.HostedRole != sub.scope.Credential.HostedRole {
		return false, hubapi.NativeNotFound()
	}
	scope := sub.scope
	scope.Credential = credential
	if s.config.TenantRepository == nil {
		return false, hubapi.NativeWorkItemStorageUnavailable()
	}
	if sub.board {
		return s.dashboardBoardRecordPage(ctx, d, sub, scope)
	}
	return s.dashboardProjectRecordPage(ctx, d, sub, scope)
}
