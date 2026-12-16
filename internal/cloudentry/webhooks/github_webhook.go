package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

const (
	maxPendingRepositoriesPerOrg  = 64
	deferredReplayPageSize        = 64
	maxDeferredReplayPagesPerPass = 4
	deferredPruneBatchSize        = 256
	maxDeferredPruneBatches       = 16
	maxInlineUnresolvedEnsure     = 64
	deferredStoreTimeout          = 5 * time.Second
	deferredPruneInterval         = time.Minute
)

type UnresolvedOrg struct {
	OrganizationID string
	SinceSeq       int64
	EventSeq       int64
}

type DeferredDelivery struct {
	Seq        int64
	DeliveryID string
	Repository string
	Path       string
	Payload    []byte
	ReceivedAt time.Time
}

type UnresolvedEnsure struct {
	OrganizationID string
	HasSinceSeq    bool
	SinceSeq       int64
}

type PruneCursor struct {
	AfterDeliverySeq int64
	AfterOrgID       string
}

type PruneResult struct {
	Deleted    int64
	NextCursor PruneCursor
	HasMore    bool
}

type DeferredStore interface {
	ListUnresolved(ctx context.Context) ([]UnresolvedOrg, error)
	GetUnresolved(ctx context.Context, orgID string) (UnresolvedOrg, bool, error)
	MarkUnresolved(ctx context.Context, orgID string, sinceSeq int64) (UnresolvedOrg, error)
	DeleteUnresolved(ctx context.Context, orgID string) error
	MaxDeferredSeq(ctx context.Context) (int64, error)
	RecordDeferred(ctx context.Context, delivery DeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []UnresolvedEnsure) (int64, error)
	ListDeferredForOrg(ctx context.Context, orgID string, afterSeq, throughSeq int64, repositories []string, limit int) ([]DeferredDelivery, error)
	MarkDeferredDelivered(ctx context.Context, deliverySeq int64, orgID string) error
	CompleteUnresolved(ctx context.Context, orgID string, expectedEventSeq, advanceSinceSeq int64) (bool, error)
	PruneDeferred(ctx context.Context, cursor PruneCursor, limit int) (PruneResult, error)
}

type unresolvedMark struct {
	done    chan struct{}
	waiters int
}

type refreshBatch struct {
	done           chan struct{}
	started        bool
	waiters        int
	replayDeferred bool
	maxReplayPages int
	hasMore        bool
	err            error
}

type orgRefresh struct {
	current *refreshBatch
	next    *refreshBatch
}

type githubRoutes struct {
	mu                       sync.Mutex
	orgRefreshes             map[string]*orgRefresh
	byRepository             map[string]map[string]struct{}
	byOrganization           map[string][]string
	pendingByRepository      map[string]map[string]struct{}
	pendingByOrganization    map[string]map[string]uint64
	pendingSeq               uint64
	unavailable              map[string]bool
	unresolved               map[string]bool
	unresolvedPending        map[string]*unresolvedMark
	unresolvedDirty          map[string]bool
	unresolvedFailed         map[string]int64
	unresolvedGen            map[string]uint64
	minConcurrentDeferredSeq int64
	activeDeferred           map[chan struct{}]struct{}
	lastPruneAt              time.Time
	pruneCursor              PruneCursor
	discoveryPending         bool
}

func (r *githubRoutes) recordPendingLocked(orgID string, pending []string) bool {
	if r.pendingByRepository == nil {
		r.pendingByRepository = make(map[string]map[string]struct{})
		r.pendingByOrganization = make(map[string]map[string]uint64)
	}
	orgPending := r.pendingByOrganization[orgID]
	if orgPending == nil {
		orgPending = make(map[string]uint64)
		r.pendingByOrganization[orgID] = orgPending
	}
	overflowed := false
	for _, repository := range pending {
		r.pendingSeq++
		seq := r.pendingSeq
		if r.pendingByRepository[repository] == nil {
			r.pendingByRepository[repository] = make(map[string]struct{})
		}
		r.pendingByRepository[repository][orgID] = struct{}{}
		orgPending[repository] = seq
		for len(orgPending) > maxPendingRepositoriesPerOrg {
			var oldestRepo string
			var oldestSeq uint64
			for repo, repoSeq := range orgPending {
				if oldestRepo == "" || repoSeq < oldestSeq {
					oldestRepo = repo
					oldestSeq = repoSeq
				}
			}
			delete(orgPending, oldestRepo)
			delete(r.pendingByRepository[oldestRepo], orgID)
			if len(r.pendingByRepository[oldestRepo]) == 0 {
				delete(r.pendingByRepository, oldestRepo)
			}
			overflowed = true
		}
	}
	return overflowed
}

func (r *githubRoutes) finishBatchLocked(orgID string, state *orgRefresh, batch *refreshBatch, hasMore bool, err error) {
	batch.hasMore = hasMore
	batch.err = err
	close(batch.done)
	if state.current == batch {
		if state.next == nil {
			delete(r.orgRefreshes, orgID)
		} else {
			state.current = state.next
			state.next = nil
		}
	}
}

func (r *githubRoutes) abandonBatchLocked(orgID string, state *orgRefresh, batch *refreshBatch) {
	batch.waiters--
	if batch.waiters != 0 || batch.started {
		return
	}
	if state.next == batch {
		state.next = nil
		return
	}
	if state.current == batch {
		r.finishBatchLocked(orgID, state, batch, false, context.Canceled)
	}
}

func (s *Service) BeginDiscovery() {
	s.githubRoutes.mu.Lock()
	s.githubRoutes.discoveryPending = true
	s.githubRoutes.mu.Unlock()
}

func (s *Service) FinishDiscovery() {
	s.githubRoutes.mu.Lock()
	s.githubRoutes.discoveryPending = false
	s.githubRoutes.mu.Unlock()
}

func (s *Service) LoadUnresolved(ctx context.Context) error {
	if len(s.deps.Secret) == 0 || s.deps.DeferredStore == nil {
		return nil
	}
	items, err := s.deps.DeferredStore.ListUnresolved(ctx)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	s.githubRoutes.mu.Lock()
	if s.githubRoutes.unresolved == nil {
		s.githubRoutes.unresolved = make(map[string]bool, len(items))
	}
	if s.githubRoutes.unavailable == nil {
		s.githubRoutes.unavailable = make(map[string]bool, len(items))
	}
	for _, item := range items {
		s.githubRoutes.unresolved[item.OrganizationID] = true
		if _, loaded := s.githubRoutes.byOrganization[item.OrganizationID]; !loaded {
			s.githubRoutes.unavailable[item.OrganizationID] = true
		}
	}
	s.githubRoutes.mu.Unlock()
	return nil
}

func (s *Service) DiscoverOrganizations(ctx context.Context, organizations []tenant.Organization) []tenant.Organization {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	var pendingReplay []tenant.Organization
	for _, organization := range organizations {
		if ctx.Err() != nil {
			return pendingReplay
		}
		if organization.State != "ready" {
			continue
		}
		var err error
		if organization.Managed && s.deps.StartManaged {
			s.githubRoutes.mu.Lock()
			if s.githubRoutes.unavailable == nil {
				s.githubRoutes.unavailable = make(map[string]bool)
			}
			s.githubRoutes.unavailable[organization.ID] = true
			_, loaded := s.githubRoutes.byOrganization[organization.ID]
			s.githubRoutes.mu.Unlock()
			if !loaded {
				s.MarkUnresolved(ctx, organization.ID)
			}
			err = s.deps.StartTenant(ctx, &organization)
			if err == nil {
				s.githubRoutes.mu.Lock()
				needReplay := s.githubRoutes.unresolved[organization.ID] || s.githubRoutes.unavailable[organization.ID]
				s.githubRoutes.mu.Unlock()
				if needReplay {
					pendingReplay = append(pendingReplay, organization)
				}
			}
		} else {
			var needReplay bool
			needReplay, err = s.refresh(ctx, organization, false, nil, false, 0)
			if err == nil && needReplay {
				pendingReplay = append(pendingReplay, organization)
			}
		}
		if err != nil && ctx.Err() == nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("read tenant GitHub repository bindings", "organization", organization.ID, "error", err)
		}
	}
	return pendingReplay
}

func (s *Service) RecoverDeferred(ctx context.Context, organizations []tenant.Organization) {
	if len(s.deps.Secret) == 0 || len(organizations) == 0 {
		return
	}
	queue := make([]tenant.Organization, len(organizations))
	copy(queue, organizations)
	for len(queue) != 0 {
		if ctx.Err() != nil {
			return
		}
		organization := queue[0]
		queue[0] = tenant.Organization{}
		queue = queue[1:]
		hasMore, err := s.refresh(ctx, organization, false, nil, true, maxDeferredReplayPagesPerPass)
		if err != nil {
			if ctx.Err() == nil && s.deps.Logger != nil {
				s.deps.Logger.Warn("replay deferred GitHub webhook deliveries", "organization", organization.ID, "error", err)
			}
			continue
		}
		if hasMore {
			queue = append(queue, organization)
		}
	}
}

func (s *Service) Initialize(ctx context.Context) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	if err := s.LoadUnresolved(ctx); err != nil {
		return err
	}
	organizations, err := s.deps.List(ctx)
	if err != nil {
		return err
	}
	pendingReplay := s.DiscoverOrganizations(ctx, organizations)
	s.RecoverDeferred(ctx, pendingReplay)
	return nil
}

func markUnresolvedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(deferredStoreTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctx.Err() == nil && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

func (s *Service) MarkUnresolved(ctx context.Context, orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	routes := &s.githubRoutes
	if s.deps.DeferredStore == nil {
		routes.mu.Lock()
		if routes.unresolved == nil {
			routes.unresolved = make(map[string]bool)
		}
		if routes.unresolvedFailed == nil {
			routes.unresolvedFailed = make(map[string]int64)
		}
		if routes.unresolvedGen == nil {
			routes.unresolvedGen = make(map[string]uint64)
		}
		if routes.unavailable == nil {
			routes.unavailable = make(map[string]bool)
		}
		routes.unresolved[orgID] = true
		routes.unresolvedFailed[orgID] = 0
		routes.unresolvedGen[orgID]++
		routes.unavailable[orgID] = true
		routes.mu.Unlock()
		return
	}

	routes.mu.Lock()
	if routes.unresolved == nil {
		routes.unresolved = make(map[string]bool)
	}
	if routes.unresolvedGen == nil {
		routes.unresolvedGen = make(map[string]uint64)
	}
	routes.unresolved[orgID] = true
	routes.unresolvedGen[orgID]++
	if pending := routes.unresolvedPending[orgID]; pending != nil {
		if routes.unresolvedDirty == nil {
			routes.unresolvedDirty = make(map[string]bool)
		}
		routes.unresolvedDirty[orgID] = true
		pending.waiters++
		done := pending.done
		routes.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return
	}
	if routes.unresolvedPending == nil {
		routes.unresolvedPending = make(map[string]*unresolvedMark)
	}
	pending := &unresolvedMark{done: make(chan struct{})}
	routes.unresolvedPending[orgID] = pending
	routes.mu.Unlock()

	opCtx, cancelOp := markUnresolvedContext(ctx)
	defer cancelOp()
	opDeadline, _ := opCtx.Deadline()
	opExpired := func() error {
		if err := opCtx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(opDeadline) {
			return context.DeadlineExceeded
		}
		return nil
	}

	baseSeq, maxErr := s.deps.DeferredStore.MaxDeferredSeq(opCtx)
	if maxErr != nil {
		baseSeq = 0
		if s.deps.Logger != nil {
			s.deps.Logger.Warn("read deferred GitHub webhook sequence before marking unresolved", "organization", orgID, "error", maxErr)
		}
	} else {
		routes.mu.Lock()
		var waitDeferred []chan struct{}
		if len(routes.activeDeferred) != 0 {
			waitDeferred = make([]chan struct{}, 0, len(routes.activeDeferred))
			for done := range routes.activeDeferred {
				waitDeferred = append(waitDeferred, done)
			}
		}
		routes.mu.Unlock()
		timedOut := false
		for _, done := range waitDeferred {
			select {
			case <-done:
			case <-opCtx.Done():
				timedOut = true
			}
			if timedOut {
				break
			}
		}
		if timedOut {
			baseSeq = 0
		} else {
			routes.mu.Lock()
			if routes.minConcurrentDeferredSeq > 0 && routes.minConcurrentDeferredSeq-1 < baseSeq {
				baseSeq = routes.minConcurrentDeferredSeq - 1
			}
			if existing, ok := routes.unresolvedFailed[orgID]; ok && existing < baseSeq {
				baseSeq = existing
			}
			routes.mu.Unlock()
		}
	}

	for {
		err := opExpired()
		if err == nil {
			_, err = s.deps.DeferredStore.MarkUnresolved(opCtx, orgID, baseSeq)
		}
		if err != nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("persist unresolved GitHub webhook organization", "organization", orgID, "error", err)
		}

		routes.mu.Lock()
		stillUnresolved := routes.unresolved[orgID]
		var budgetErr error
		if routes.unresolvedDirty[orgID] && stillUnresolved {
			if expiredErr := opExpired(); expiredErr == nil {
				delete(routes.unresolvedDirty, orgID)
				routes.mu.Unlock()
				continue
			} else if err == nil {
				err = expiredErr
				budgetErr = expiredErr
			}
		}
		delete(routes.unresolvedDirty, orgID)
		delete(routes.unresolvedPending, orgID)
		if len(routes.unresolvedPending) == 0 {
			routes.minConcurrentDeferredSeq = 0
		}
		if stillUnresolved {
			if err != nil {
				if routes.unresolvedFailed == nil {
					routes.unresolvedFailed = make(map[string]int64)
				}
				if routes.unavailable == nil {
					routes.unavailable = make(map[string]bool)
				}
				if existing, ok := routes.unresolvedFailed[orgID]; !ok || baseSeq < existing {
					routes.unresolvedFailed[orgID] = baseSeq
				}
				routes.unavailable[orgID] = true
			} else {
				delete(routes.unresolvedFailed, orgID)
			}
		}
		close(pending.done)
		routes.mu.Unlock()

		if budgetErr != nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("persist unresolved GitHub webhook organization", "organization", orgID, "error", budgetErr)
		}
		if !stillUnresolved && err == nil {
			if delErr := s.deps.DeferredStore.DeleteUnresolved(opCtx, orgID); delErr != nil && s.deps.Logger != nil {
				s.deps.Logger.Warn("delete stale unresolved GitHub webhook organization", "organization", orgID, "error", delErr)
			}
		}
		return
	}
}

func (s *Service) ForgetOrganization(ctx context.Context, orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	routes := &s.githubRoutes
	routes.mu.Lock()
	for _, repository := range routes.byOrganization[orgID] {
		delete(routes.byRepository[repository], orgID)
		if len(routes.byRepository[repository]) == 0 {
			delete(routes.byRepository, repository)
		}
	}
	delete(routes.byOrganization, orgID)
	for repository := range routes.pendingByOrganization[orgID] {
		delete(routes.pendingByRepository[repository], orgID)
		if len(routes.pendingByRepository[repository]) == 0 {
			delete(routes.pendingByRepository, repository)
		}
	}
	delete(routes.pendingByOrganization, orgID)
	delete(routes.unavailable, orgID)
	delete(routes.unresolved, orgID)
	delete(routes.unresolvedFailed, orgID)
	routes.mu.Unlock()

	if s.deps.DeferredStore != nil {
		storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredStoreTimeout)
		if err := s.deps.DeferredStore.DeleteUnresolved(storeCtx, orgID); err != nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("delete unresolved GitHub webhook organization", "organization", orgID, "error", err)
		}
		cancel()
		s.PruneDeferred(ctx)
	}
}

func (s *Service) MarkUnavailable(orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	s.githubRoutes.mu.Lock()
	if s.githubRoutes.unavailable == nil {
		s.githubRoutes.unavailable = make(map[string]bool)
	}
	s.githubRoutes.unavailable[orgID] = true
	s.githubRoutes.mu.Unlock()
}

func (s *Service) Refresh(ctx context.Context, organization tenant.Organization, pendingRepositories ...string) error {
	_, err := s.refresh(ctx, organization, false, pendingRepositories, true, 0)
	return err
}

func (s *Service) RefreshUncertain(ctx context.Context, organization tenant.Organization) error {
	_, err := s.refresh(ctx, organization, true, nil, true, 0)
	return err
}

func (s *Service) refresh(ctx context.Context, organization tenant.Organization, uncertain bool, pendingRepositories []string, replayDeferred bool, maxReplayPages int) (bool, error) {
	if len(s.deps.Secret) == 0 {
		return false, nil
	}
	routes := &s.githubRoutes
	pending := make([]string, 0, len(pendingRepositories))
	for _, repository := range pendingRepositories {
		if normalized := strings.ToLower(strings.TrimSpace(repository)); normalized != "" {
			pending = append(pending, normalized)
		}
	}
	routes.mu.Lock()
	needPersistUnresolved := len(pending) != 0 && routes.recordPendingLocked(organization.ID, pending)
	if uncertain {
		needPersistUnresolved = true
	}
	routes.mu.Unlock()
	if needPersistUnresolved {
		s.MarkUnresolved(ctx, organization.ID)
		refreshErr := ctx.Err()
		if refreshErr == nil {
			if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
				refreshErr = context.DeadlineExceeded
			}
		}
		if refreshErr != nil {
			routes.mu.Lock()
			if routes.unavailable == nil {
				routes.unavailable = make(map[string]bool)
			}
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, refreshErr
		}
	}

	routes.mu.Lock()
	if routes.orgRefreshes == nil {
		routes.orgRefreshes = make(map[string]*orgRefresh)
	}
	state := routes.orgRefreshes[organization.ID]
	if state == nil {
		batch := &refreshBatch{
			done:           make(chan struct{}),
			started:        true,
			replayDeferred: replayDeferred,
			maxReplayPages: maxReplayPages,
		}
		state = &orgRefresh{current: batch}
		routes.orgRefreshes[organization.ID] = state
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	prev := state.current
	batch := state.next
	if batch == nil {
		batch = &refreshBatch{
			done:           make(chan struct{}),
			replayDeferred: replayDeferred,
			maxReplayPages: maxReplayPages,
		}
		state.next = batch
	} else {
		if replayDeferred {
			if !batch.replayDeferred || maxReplayPages == 0 {
				batch.maxReplayPages = maxReplayPages
			} else if batch.maxReplayPages > 0 && maxReplayPages > batch.maxReplayPages {
				batch.maxReplayPages = maxReplayPages
			}
			batch.replayDeferred = true
		}
	}
	batch.waiters++
	routes.mu.Unlock()

	select {
	case <-prev.done:
	case <-ctx.Done():
		routes.mu.Lock()
		routes.abandonBatchLocked(organization.ID, state, batch)
		routes.mu.Unlock()
		return false, ctx.Err()
	}

	routes.mu.Lock()
	if !batch.started {
		if ctx.Err() != nil {
			routes.abandonBatchLocked(organization.ID, state, batch)
			routes.mu.Unlock()
			return false, ctx.Err()
		}
		batch.started = true
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	routes.mu.Unlock()

	select {
	case <-batch.done:
		return batch.hasMore, batch.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (s *Service) executeRefreshBatch(ctx context.Context, organization tenant.Organization, state *orgRefresh, batch *refreshBatch) (bool, error) {
	var hasMore bool
	var err error
	defer func() {
		s.githubRoutes.mu.Lock()
		s.githubRoutes.finishBatchLocked(organization.ID, state, batch, hasMore, err)
		s.githubRoutes.mu.Unlock()
	}()
	hasMore, err = s.runRefresh(ctx, organization, batch.replayDeferred, batch.maxReplayPages)
	return hasMore, err
}

func (s *Service) PruneDeferred(ctx context.Context) {
	if s.deps.DeferredStore == nil {
		return
	}
	routes := &s.githubRoutes
	routes.mu.Lock()
	skipPrune := len(routes.unresolvedPending) != 0 || len(routes.unresolvedFailed) != 0
	cursor := routes.pruneCursor
	routes.mu.Unlock()
	if skipPrune {
		return
	}
	pruneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deferredStoreTimeout)
	defer cancel()
	for range maxDeferredPruneBatches {
		result, err := s.deps.DeferredStore.PruneDeferred(pruneCtx, cursor, deferredPruneBatchSize)
		if err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("prune deferred GitHub webhook deliveries", "error", err)
			}
			break
		}
		cursor = result.NextCursor
		if !result.HasMore {
			break
		}
	}
	routes.mu.Lock()
	routes.pruneCursor = cursor
	routes.mu.Unlock()
}

func (s *Service) runRefresh(ctx context.Context, organization tenant.Organization, replayDeferred bool, maxReplayPages int) (bool, error) {
	routes := &s.githubRoutes
	for {
		routes.mu.Lock()
		pending := routes.unresolvedPending[organization.ID]
		routes.mu.Unlock()
		if pending == nil {
			break
		}
		select {
		case <-pending.done:
		case <-ctx.Done():
			routes.mu.Lock()
			if routes.unavailable == nil {
				routes.unavailable = make(map[string]bool)
			}
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, ctx.Err()
		}
	}
	routes.mu.Lock()
	if routes.byRepository == nil {
		routes.byRepository = make(map[string]map[string]struct{})
		routes.byOrganization = make(map[string][]string)
	}
	if routes.unavailable == nil {
		routes.unavailable = make(map[string]bool)
	}
	if routes.unresolved == nil {
		routes.unresolved = make(map[string]bool)
	}
	_, loaded := routes.byOrganization[organization.ID]
	if !loaded {
		routes.unavailable[organization.ID] = true
	}
	wasUnresolved := routes.unresolved[organization.ID]
	failedSinceSeq, wasUnresolvedFailed := routes.unresolvedFailed[organization.ID]
	startGen := routes.unresolvedGen[organization.ID]
	refreshSeq := routes.pendingSeq
	discoveryPending := routes.discoveryPending
	routes.mu.Unlock()

	var unresolved UnresolvedOrg
	var isUnresolved bool
	var startSeq int64
	if wasUnresolved {
		if s.deps.DeferredStore == nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, errors.New("GitHub webhook deferred delivery store is not configured")
		}
		var err error
		unresolved, isUnresolved, err = s.deps.DeferredStore.GetUnresolved(ctx, organization.ID)
		if err != nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, err
		}
		if isUnresolved {
			if wasUnresolvedFailed && failedSinceSeq < unresolved.SinceSeq {
				unresolved.SinceSeq = failedSinceSeq
			}
			if replayDeferred && !discoveryPending {
				startSeq, err = s.deps.DeferredStore.MaxDeferredSeq(ctx)
				if err != nil {
					routes.mu.Lock()
					routes.unavailable[organization.ID] = true
					routes.mu.Unlock()
					return false, err
				}
			}
		} else if !wasUnresolvedFailed {
			routes.mu.Lock()
			if _, stillFailed := routes.unresolvedFailed[organization.ID]; !stillFailed && routes.unresolvedPending[organization.ID] == nil && routes.unresolvedGen[organization.ID] == startGen {
				delete(routes.unresolved, organization.ID)
			}
			routes.mu.Unlock()
		}
	}

	status, raw, err := s.deps.ServiceCall(ctx, organization, "/internal/v1/github/repositories", struct{}{}, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("tenant GitHub repository bindings returned %d", status)
	}
	var repositories []string
	if err == nil {
		err = json.Unmarshal(raw, &repositories)
	}
	if err != nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		_, stillLoaded := routes.byOrganization[organization.ID]
		_, stillFailed := routes.unresolvedFailed[organization.ID]
		needPersistUnresolved := !stillLoaded || stillFailed
		routes.mu.Unlock()
		if needPersistUnresolved {
			s.MarkUnresolved(ctx, organization.ID)
		}
		return false, err
	}

	routes.mu.Lock()
	for _, repository := range routes.byOrganization[organization.ID] {
		delete(routes.byRepository[repository], organization.ID)
		if len(routes.byRepository[repository]) == 0 {
			delete(routes.byRepository, repository)
		}
	}
	for _, repository := range repositories {
		if routes.byRepository[repository] == nil {
			routes.byRepository[repository] = make(map[string]struct{})
		}
		routes.byRepository[repository][organization.ID] = struct{}{}
	}
	routes.byOrganization[organization.ID] = repositories
	if orgPending := routes.pendingByOrganization[organization.ID]; len(orgPending) != 0 {
		for repository, seq := range orgPending {
			if seq > refreshSeq {
				continue
			}
			delete(orgPending, repository)
			delete(routes.pendingByRepository[repository], organization.ID)
			if len(routes.pendingByRepository[repository]) == 0 {
				delete(routes.pendingByRepository, repository)
			}
		}
		if len(orgPending) == 0 {
			delete(routes.pendingByOrganization, organization.ID)
		}
	}
	needReplay := isUnresolved || wasUnresolvedFailed
	if !needReplay {
		delete(routes.unavailable, organization.ID)
		routes.mu.Unlock()
		return false, nil
	}
	if !replayDeferred || routes.discoveryPending {
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return true, nil
	}
	var waitDeferred []chan struct{}
	if len(routes.activeDeferred) != 0 {
		waitDeferred = make([]chan struct{}, 0, len(routes.activeDeferred))
		for done := range routes.activeDeferred {
			waitDeferred = append(waitDeferred, done)
		}
	}
	routes.mu.Unlock()

	if s.deps.DeferredStore == nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return false, errors.New("GitHub webhook deferred delivery store is not configured")
	}
	for _, done := range waitDeferred {
		select {
		case <-done:
		case <-ctx.Done():
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, ctx.Err()
		}
	}
	endSeq, err := s.deps.DeferredStore.MaxDeferredSeq(ctx)
	if err != nil {
		routes.mu.Lock()
		routes.unavailable[organization.ID] = true
		routes.mu.Unlock()
		return false, err
	}

	afterSeq := unresolved.SinceSeq
	if !isUnresolved {
		afterSeq = failedSinceSeq
	}
	pages := 0
	for afterSeq < endSeq && len(repositories) > 0 {
		if maxReplayPages > 0 && pages >= maxReplayPages {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return true, nil
		}
		page, err := s.deps.DeferredStore.ListDeferredForOrg(ctx, organization.ID, afterSeq, endSeq, repositories, deferredReplayPageSize)
		if err != nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, err
		}
		if len(page) == 0 {
			break
		}
		pages++
		for _, delivery := range page {
			if _, err := s.deliverToOrganization(ctx, organization, delivery.Path, delivery.Payload); err != nil {
				routes.mu.Lock()
				routes.unavailable[organization.ID] = true
				routes.mu.Unlock()
				return false, err
			}
			if err := s.deps.DeferredStore.MarkDeferredDelivered(ctx, delivery.Seq, organization.ID); err != nil {
				routes.mu.Lock()
				routes.unavailable[organization.ID] = true
				routes.mu.Unlock()
				return false, err
			}
			afterSeq = delivery.Seq
		}
		if len(page) < deferredReplayPageSize {
			break
		}
	}

	resolved := true
	if isUnresolved {
		resolved, err = s.deps.DeferredStore.CompleteUnresolved(ctx, organization.ID, unresolved.EventSeq, startSeq)
		if err != nil {
			routes.mu.Lock()
			routes.unavailable[organization.ID] = true
			routes.mu.Unlock()
			return false, err
		}
	}

	routes.mu.Lock()
	if resolved && routes.unresolvedPending[organization.ID] == nil && routes.unresolvedGen[organization.ID] == startGen {
		delete(routes.unresolved, organization.ID)
		delete(routes.unresolvedFailed, organization.ID)
	}
	delete(routes.unavailable, organization.ID)
	routes.mu.Unlock()
	s.PruneDeferred(ctx)
	return false, nil
}

func (s *Service) deliverToOrganization(ctx context.Context, organization tenant.Organization, path string, payload []byte) (bool, error) {
	claims, err := s.deps.Claims(organization, cloudassert.KindService, http.MethodPost, path, payload)
	if err != nil {
		return false, err
	}
	status, raw, err := s.deps.SignedCall(ctx, organization, claims, payload, "")
	if err != nil || status != http.StatusAccepted {
		return false, errors.Join(fmt.Errorf("tenant %s GitHub webhook returned %d", organization.ID, status), err)
	}
	var result struct {
		Duplicate bool `json:"duplicate"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return false, err
	}
	return result.Duplicate, nil
}

func (s *Service) Webhook(c echo.Context) error {
	fail := func(status int, code, message string) error {
		return c.JSON(status, map[string]string{"code": code, "message": message})
	}
	if len(s.deps.Secret) == 0 {
		return fail(http.StatusServiceUnavailable, "webhook_unavailable", "GitHub webhook verification is not configured")
	}
	request := c.Request()
	clearDeadline := s.setBodyReadDeadline(c)
	request.Body = http.MaxBytesReader(c.Response(), request.Body, cloudassert.MaxBodyBytes)
	payload, err := io.ReadAll(request.Body)
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			return fail(http.StatusRequestEntityTooLarge, "payload_too_large", "GitHub webhook payload is too large")
		}
		if isBodyReadTimeout(err) {
			c.Response().Header().Set("Connection", "close")
			return fail(http.StatusRequestTimeout, "request_timeout", "GitHub webhook payload read timed out")
		}
		return fail(http.StatusBadRequest, "invalid_payload", "GitHub webhook payload is invalid")
	}
	clearDeadline()
	if !github.ValidWebhookSignature(s.deps.Secret, payload, request.Header.Get("X-Hub-Signature-256")) {
		return fail(http.StatusUnauthorized, "invalid_signature", "GitHub webhook signature is invalid")
	}
	deliveryID := strings.TrimSpace(request.Header.Get("X-GitHub-Delivery"))
	eventType := strings.TrimSpace(request.Header.Get("X-GitHub-Event"))
	if deliveryID == "" || eventType == "" {
		return fail(http.StatusBadRequest, "invalid_headers", "GitHub webhook delivery and event headers are required")
	}
	var metadata struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(payload, &metadata); err != nil {
		return fail(http.StatusBadRequest, "invalid_payload", "GitHub webhook payload is invalid")
	}
	repository := strings.ToLower(metadata.Repository.FullName)
	query := url.Values{
		"delivery_id": {deliveryID}, "event_type": {eventType},
		"hook_id":             {request.Header.Get("X-GitHub-Hook-ID")},
		"installation_target": {request.Header.Get("X-GitHub-Hook-Installation-Target-ID")},
		"user_agent":          {request.Header.Get("User-Agent")},
	}
	path := "/internal/v1/github/webhook?" + query.Encode()

	routes := &s.githubRoutes
	routes.mu.Lock()
	ids := make([]string, 0, len(routes.byRepository[repository]))
	targetUnavailable := len(routes.pendingByRepository[repository]) != 0
	for id := range routes.byRepository[repository] {
		ids = append(ids, id)
		if routes.unavailable[id] {
			targetUnavailable = true
		}
	}
	unavailable := routes.discoveryPending ||
		targetUnavailable ||
		(len(ids) == 0 && (len(routes.unavailable) != 0 || len(routes.unresolved) != 0))
	var deferredDone chan struct{}
	var ensureUnresolved []UnresolvedEnsure
	if !unavailable && len(ids) != 0 && len(routes.unresolved) != 0 {
		if s.deps.DeferredStore == nil || len(routes.unresolvedPending) > maxInlineUnresolvedEnsure || len(routes.unresolvedFailed) > maxInlineUnresolvedEnsure {
			unavailable = true
		} else {
			capHint := min(len(routes.unresolvedPending)+len(routes.unresolvedFailed), maxInlineUnresolvedEnsure)
			ensured := make(map[string]UnresolvedEnsure, capHint)
			for orgID := range routes.unresolvedPending {
				ensured[orgID] = UnresolvedEnsure{OrganizationID: orgID}
			}
			for orgID, sinceSeq := range routes.unresolvedFailed {
				if _, exists := ensured[orgID]; !exists && len(ensured) >= maxInlineUnresolvedEnsure {
					unavailable = true
					break
				}
				ensured[orgID] = UnresolvedEnsure{
					OrganizationID: orgID,
					HasSinceSeq:    true,
					SinceSeq:       sinceSeq,
				}
			}
			if !unavailable {
				ensureUnresolved = make([]UnresolvedEnsure, 0, len(ensured))
				for _, item := range ensured {
					ensureUnresolved = append(ensureUnresolved, item)
				}
				if routes.activeDeferred == nil {
					routes.activeDeferred = make(map[chan struct{}]struct{})
				}
				deferredDone = make(chan struct{})
				routes.activeDeferred[deferredDone] = struct{}{}
			}
		}
	}
	routes.mu.Unlock()

	if deferredDone != nil {
		seq, recordErr := s.deps.DeferredStore.RecordDeferred(request.Context(), DeferredDelivery{
			DeliveryID: deliveryID,
			Repository: repository,
			Path:       path,
			Payload:    payload,
			ReceivedAt: s.now(),
		}, ids, ensureUnresolved)
		routes.mu.Lock()
		var staleUnresolved []string
		if recordErr == nil {
			if seq > 0 && len(routes.unresolvedPending) != 0 && (routes.minConcurrentDeferredSeq == 0 || seq < routes.minConcurrentDeferredSeq) {
				routes.minConcurrentDeferredSeq = seq
			}
			for _, item := range ensureUnresolved {
				if !routes.unresolved[item.OrganizationID] {
					staleUnresolved = append(staleUnresolved, item.OrganizationID)
					continue
				}
				if item.HasSinceSeq && routes.unresolvedPending[item.OrganizationID] == nil {
					if existing, ok := routes.unresolvedFailed[item.OrganizationID]; ok && existing >= item.SinceSeq {
						delete(routes.unresolvedFailed, item.OrganizationID)
					}
				}
			}
		}
		delete(routes.activeDeferred, deferredDone)
		close(deferredDone)
		schedulePrune := false
		if recordErr == nil && s.deps.OnDeferredRecorded != nil {
			now := s.now()
			if routes.lastPruneAt.IsZero() || now.Sub(routes.lastPruneAt) >= deferredPruneInterval {
				routes.lastPruneAt = now
				schedulePrune = true
			}
		}
		routes.mu.Unlock()
		for _, orgID := range staleUnresolved {
			delCtx, cancelDel := context.WithTimeout(context.WithoutCancel(request.Context()), deferredStoreTimeout)
			if delErr := s.deps.DeferredStore.DeleteUnresolved(delCtx, orgID); delErr != nil && s.deps.Logger != nil {
				s.deps.Logger.Warn("delete stale unresolved GitHub webhook organization", "organization", orgID, "error", delErr)
			}
			cancelDel()
		}
		if schedulePrune {
			s.deps.OnDeferredRecorded()
		}
		if recordErr != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Warn("record deferred GitHub webhook delivery", "delivery_id", deliveryID, "error", recordErr)
			}
			return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery durability storage is temporarily unavailable")
		}
	}

	if unavailable {
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub repository routing is temporarily unavailable")
	}
	duplicate := len(ids) != 0
	var deliveryErr error
	for _, id := range ids {
		organization, err := s.deps.ReadyOrganization(request.Context(), id)
		if errors.Is(err, s.deps.OrganizationNotFound) {
			continue
		}
		if err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		orgDuplicate, err := s.deliverToOrganization(request.Context(), organization, path, payload)
		if err != nil {
			deliveryErr = errors.Join(deliveryErr, err)
			continue
		}
		duplicate = duplicate && orgDuplicate
	}
	if deliveryErr != nil {
		if s.deps.Logger != nil {
			s.deps.Logger.Warn("deliver hosted GitHub webhook", "delivery_id", deliveryID, "error", deliveryErr)
		}
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery could not reach every matching organization")
	}
	return c.JSON(http.StatusAccepted, struct {
		DeliveryID string `json:"delivery_id"`
		Duplicate  bool   `json:"duplicate"`
	}{deliveryID, duplicate})
}

const defaultBodyReadTimeout = 10 * time.Second

type Deps struct {
	Secret               []byte
	Logger               *slog.Logger
	BodyReadTimeout      time.Duration
	Now                  func() time.Time
	List                 func(context.Context) ([]tenant.Organization, error)
	ReadyOrganization    func(context.Context, string) (tenant.Organization, error)
	StartManaged         bool
	StartTenant          func(context.Context, *tenant.Organization) error
	ServiceCall          func(context.Context, tenant.Organization, string, any, func(*cloudassert.Claims)) (int, []byte, error)
	Claims               func(tenant.Organization, string, string, string, []byte) (cloudassert.Claims, error)
	SignedCall           func(context.Context, tenant.Organization, cloudassert.Claims, []byte, string) (int, []byte, error)
	DeferredStore        DeferredStore
	OnDeferredRecorded   func()
	OrganizationNotFound error
}

type Service struct {
	deps         Deps
	githubRoutes githubRoutes
}

func New(deps Deps) *Service { return &Service{deps: deps} }

func (s *Service) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) bodyReadTimeout() time.Duration {
	if s.deps.BodyReadTimeout > 0 {
		return s.deps.BodyReadTimeout
	}
	return defaultBodyReadTimeout
}

func (s *Service) setBodyReadDeadline(c echo.Context) func() {
	timeout := s.bodyReadTimeout()
	if timeout <= 0 {
		return func() {}
	}
	controller := http.NewResponseController(c.Response().Writer)
	if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return func() {}
	}
	return func() {
		if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) && s.deps.Logger != nil {
			s.deps.Logger.WarnContext(c.Request().Context(), "clear GitHub webhook body read deadline", "error", err)
		}
	}
}

func isBodyReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
