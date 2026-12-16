package webhooks

import (
	"container/heap"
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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

const (
	maxPendingRepositoriesPerOrg = 64
	maxDeferredDeliveries        = 64
	maxDeferredBytes             = 4 << 20
	maxEvictedDeliveries         = 1024
)

type refreshBatch struct {
	done    chan struct{}
	started bool
	waiters int
	err     error
}

type orgRefresh struct {
	current *refreshBatch
	next    *refreshBatch
}

type unresolvedState struct {
	orgID            string
	sinceDeliverySeq uint64
	eventSeq         uint64
	heapIndex        int
}

type unresolvedHeap []*unresolvedState

func (h unresolvedHeap) Len() int           { return len(h) }
func (h unresolvedHeap) Less(i, j int) bool { return h[i].sinceDeliverySeq < h[j].sinceDeliverySeq }
func (h unresolvedHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIndex = i
	h[j].heapIndex = j
}

func (h *unresolvedHeap) Push(x any) {
	state, ok := x.(*unresolvedState)
	if !ok {
		return
	}
	state.heapIndex = len(*h)
	*h = append(*h, state)
}

func (h *unresolvedHeap) Pop() any {
	old := *h
	n := len(old)
	state := old[n-1]
	old[n-1] = nil
	state.heapIndex = -1
	*h = old[:n-1]
	return state
}

type deferredDelivery struct {
	seq        uint64
	deliveryID string
	repository string
	path       string
	payload    []byte
	delivered  []string
	receivedAt time.Time
}

type evictedDelivery struct {
	seq        uint64
	deliveryID string
	repository string
	delivered  []string
	receivedAt time.Time
}

type githubRoutes struct {
	mu                    sync.Mutex
	orgRefreshes          map[string]*orgRefresh
	byRepository          map[string]map[string]struct{}
	byOrganization        map[string][]string
	pendingByRepository   map[string]map[string]struct{}
	pendingByOrganization map[string]map[string]uint64
	pendingSeq            uint64
	unavailable           map[string]bool
	unresolved            map[string]*unresolvedState
	unresolvedHeap        unresolvedHeap
	deferred              []deferredDelivery
	deferredBytes         int
	evicted               []evictedDelivery
	deliverySeq           uint64
	evictedThroughSeq     uint64
	droppedThroughSeq     uint64
	droppedSince          time.Time
	droppedBefore         time.Time
	discoveryPending      bool
}

func (r *githubRoutes) markUnresolvedLocked(orgID string) {
	r.pendingSeq++
	if r.unresolved == nil {
		r.unresolved = make(map[string]*unresolvedState)
	}
	if state, ok := r.unresolved[orgID]; ok {
		state.eventSeq = r.pendingSeq
		return
	}
	state := &unresolvedState{
		orgID:            orgID,
		sinceDeliverySeq: r.deliverySeq,
		eventSeq:         r.pendingSeq,
	}
	r.unresolved[orgID] = state
	heap.Push(&r.unresolvedHeap, state)
}

func (r *githubRoutes) deleteUnresolvedLocked(orgID string) {
	state, ok := r.unresolved[orgID]
	if !ok {
		return
	}
	delete(r.unresolved, orgID)
	heap.Remove(&r.unresolvedHeap, state.heapIndex)
	if len(r.unresolvedHeap) == 0 {
		r.unresolvedHeap = nil
	}
}

func (r *githubRoutes) advanceUnresolvedLocked(state *unresolvedState, seq uint64) {
	if state == nil || seq <= state.sinceDeliverySeq {
		return
	}
	state.sinceDeliverySeq = seq
	heap.Fix(&r.unresolvedHeap, state.heapIndex)
}

func (r *githubRoutes) markDeferredDeliveredLocked(orgID string, replayed []deferredDelivery, throughSeq uint64) {
	if throughSeq == 0 || len(replayed) == 0 || len(r.deferred) == 0 {
		return
	}
	j := 0
	for i := range r.deferred {
		seq := r.deferred[i].seq
		if seq > throughSeq {
			break
		}
		for j < len(replayed) && replayed[j].seq < seq {
			j++
		}
		if j < len(replayed) && replayed[j].seq == seq && !slices.Contains(r.deferred[i].delivered, orgID) {
			r.deferred[i].delivered = append(r.deferred[i].delivered, orgID)
		}
	}
}

func (r *githubRoutes) markEvictedDeliveredLocked(orgID string, replayed []evictedDelivery, throughSeq uint64) {
	if throughSeq == 0 || len(replayed) == 0 || len(r.evicted) == 0 {
		return
	}
	j := 0
	for i := range r.evicted {
		seq := r.evicted[i].seq
		if seq > throughSeq {
			break
		}
		for j < len(replayed) && replayed[j].seq < seq {
			j++
		}
		if j < len(replayed) && replayed[j].seq == seq && !slices.Contains(r.evicted[i].delivered, orgID) {
			r.evicted[i].delivered = append(r.evicted[i].delivered, orgID)
		}
	}
}

func (r *githubRoutes) recordDroppedLocked(seq uint64, receivedAt time.Time) {
	if seq > r.droppedThroughSeq {
		r.droppedThroughSeq = seq
	}
	if !receivedAt.IsZero() {
		if r.droppedSince.IsZero() || receivedAt.Before(r.droppedSince) {
			r.droppedSince = receivedAt
		}
		if receivedAt.After(r.droppedBefore) {
			r.droppedBefore = receivedAt
		}
	}
}

func (r *githubRoutes) recordEvictedLocked(entry evictedDelivery) {
	if entry.seq > r.evictedThroughSeq {
		r.evictedThroughSeq = entry.seq
	}
	if entry.deliveryID == "" {
		r.recordDroppedLocked(entry.seq, entry.receivedAt)
		return
	}
	if len(r.evicted) >= maxEvictedDeliveries {
		r.recordDroppedLocked(r.evicted[0].seq, r.evicted[0].receivedAt)
		copy(r.evicted, r.evicted[1:])
		r.evicted[len(r.evicted)-1] = entry
		return
	}
	r.evicted = append(r.evicted, entry)
}

func (r *githubRoutes) recordDeferredLocked(deliveryID, repository, path string, payload []byte, delivered []string, receivedAt time.Time) (evictedCount int) {
	r.deliverySeq++
	seq := r.deliverySeq
	if len(payload) > maxDeferredBytes {
		r.recordEvictedLocked(evictedDelivery{
			seq:        seq,
			deliveryID: deliveryID,
			repository: repository,
			delivered:  slices.Clone(delivered),
			receivedAt: receivedAt,
		})
		return 1
	}
	drop := 0
	for drop < len(r.deferred) && (len(r.deferred)-drop >= maxDeferredDeliveries || len(payload) > maxDeferredBytes-r.deferredBytes) {
		evicted := r.deferred[drop]
		r.deferredBytes -= len(evicted.payload)
		r.recordEvictedLocked(evictedDelivery{
			seq:        evicted.seq,
			deliveryID: evicted.deliveryID,
			repository: evicted.repository,
			delivered:  evicted.delivered,
			receivedAt: evicted.receivedAt,
		})
		drop++
	}
	if drop > 0 {
		remaining := make([]deferredDelivery, len(r.deferred)-drop, len(r.deferred)-drop+1)
		copy(remaining, r.deferred[drop:])
		r.deferred = remaining
		evictedCount = drop
	}
	r.deferred = append(r.deferred, deferredDelivery{
		seq:        seq,
		deliveryID: deliveryID,
		repository: repository,
		path:       path,
		payload:    payload,
		delivered:  slices.Clone(delivered),
		receivedAt: receivedAt,
	})
	r.deferredBytes += len(payload)
	return evictedCount
}

func (r *githubRoutes) pruneDeferredLocked() {
	if len(r.unresolvedHeap) == 0 {
		r.deferred = nil
		r.deferredBytes = 0
		r.evicted = nil
		r.droppedThroughSeq = 0
		r.droppedSince = time.Time{}
		r.droppedBefore = time.Time{}
		return
	}
	minSeq := r.unresolvedHeap[0].sinceDeliverySeq
	if r.droppedThroughSeq != 0 && minSeq >= r.droppedThroughSeq {
		r.droppedThroughSeq = 0
		r.droppedSince = time.Time{}
		r.droppedBefore = time.Time{}
	}
	if len(r.deferred) != 0 {
		drop := 0
		for drop < len(r.deferred) && r.deferred[drop].seq <= minSeq {
			r.deferredBytes -= len(r.deferred[drop].payload)
			drop++
		}
		if drop == len(r.deferred) {
			r.deferred = nil
			r.deferredBytes = 0
		} else if drop > 0 {
			remaining := make([]deferredDelivery, len(r.deferred)-drop)
			copy(remaining, r.deferred[drop:])
			r.deferred = remaining
		}
	}
	if len(r.evicted) != 0 {
		drop := 0
		for drop < len(r.evicted) && r.evicted[drop].seq <= minSeq {
			drop++
		}
		if drop == len(r.evicted) {
			r.evicted = nil
		} else if drop > 0 {
			remaining := make([]evictedDelivery, len(r.evicted)-drop)
			copy(remaining, r.evicted[drop:])
			r.evicted = remaining
		}
	}
}

func (r *githubRoutes) recordPendingLocked(orgID string, pending []string) {
	if r.pendingByRepository == nil {
		r.pendingByRepository = make(map[string]map[string]struct{})
		r.pendingByOrganization = make(map[string]map[string]uint64)
	}
	orgPending := r.pendingByOrganization[orgID]
	if orgPending == nil {
		orgPending = make(map[string]uint64)
		r.pendingByOrganization[orgID] = orgPending
	}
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
			r.markUnresolvedLocked(orgID)
		}
	}
}

func (r *githubRoutes) finishBatchLocked(orgID string, state *orgRefresh, batch *refreshBatch, err error) {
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
		r.finishBatchLocked(orgID, state, batch, context.Canceled)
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

func (s *Service) DiscoverOrganizations(ctx context.Context, organizations []tenant.Organization) {
	if len(s.deps.Secret) == 0 {
		return
	}
	for _, organization := range organizations {
		if ctx.Err() != nil {
			return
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
			if _, loaded := s.githubRoutes.byOrganization[organization.ID]; !loaded {
				s.githubRoutes.markUnresolvedLocked(organization.ID)
			}
			s.githubRoutes.mu.Unlock()
			err = s.deps.StartTenant(ctx, &organization)
		} else {
			err = s.Refresh(ctx, organization)
		}
		if err != nil && ctx.Err() == nil {
			s.deps.Logger.Warn("read tenant GitHub repository bindings", "organization", organization.ID, "error", err)
		}
	}
}

func (s *Service) Initialize(ctx context.Context) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	organizations, err := s.deps.List(ctx)
	if err != nil {
		return err
	}
	s.DiscoverOrganizations(ctx, organizations)
	return nil
}

func (s *Service) MarkUnresolved(orgID string) {
	if len(s.deps.Secret) == 0 || orgID == "" {
		return
	}
	s.githubRoutes.mu.Lock()
	s.githubRoutes.markUnresolvedLocked(orgID)
	s.githubRoutes.mu.Unlock()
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
	return s.refresh(ctx, organization, false, pendingRepositories)
}

func (s *Service) RefreshUncertain(ctx context.Context, organization tenant.Organization) error {
	return s.refresh(ctx, organization, true, nil)
}

func (s *Service) refresh(ctx context.Context, organization tenant.Organization, uncertain bool, pendingRepositories []string) error {
	if len(s.deps.Secret) == 0 {
		return nil
	}
	routes := &s.githubRoutes
	pending := make([]string, 0, len(pendingRepositories))
	for _, repository := range pendingRepositories {
		if normalized := strings.ToLower(strings.TrimSpace(repository)); normalized != "" {
			pending = append(pending, normalized)
		}
	}
	routes.mu.Lock()
	if len(pending) != 0 {
		routes.recordPendingLocked(organization.ID, pending)
	}
	if uncertain {
		routes.markUnresolvedLocked(organization.ID)
	}
	if routes.orgRefreshes == nil {
		routes.orgRefreshes = make(map[string]*orgRefresh)
	}
	state := routes.orgRefreshes[organization.ID]
	if state == nil {
		batch := &refreshBatch{done: make(chan struct{}), started: true}
		state = &orgRefresh{current: batch}
		routes.orgRefreshes[organization.ID] = state
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	prev := state.current
	batch := state.next
	if batch == nil {
		batch = &refreshBatch{done: make(chan struct{})}
		state.next = batch
	}
	batch.waiters++
	routes.mu.Unlock()

	select {
	case <-prev.done:
	case <-ctx.Done():
		routes.mu.Lock()
		routes.abandonBatchLocked(organization.ID, state, batch)
		routes.mu.Unlock()
		return ctx.Err()
	}

	routes.mu.Lock()
	if !batch.started {
		if ctx.Err() != nil {
			routes.abandonBatchLocked(organization.ID, state, batch)
			routes.mu.Unlock()
			return ctx.Err()
		}
		batch.started = true
		routes.mu.Unlock()
		return s.executeRefreshBatch(ctx, organization, state, batch)
	}
	routes.mu.Unlock()

	select {
	case <-batch.done:
		return batch.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) executeRefreshBatch(ctx context.Context, organization tenant.Organization, state *orgRefresh, batch *refreshBatch) error {
	var err error
	defer func() {
		s.githubRoutes.mu.Lock()
		s.githubRoutes.finishBatchLocked(organization.ID, state, batch, err)
		s.githubRoutes.mu.Unlock()
	}()
	err = s.runRefresh(ctx, organization)
	return err
}

func (s *Service) runRefresh(ctx context.Context, organization tenant.Organization) error {
	routes := &s.githubRoutes
	routes.mu.Lock()
	if routes.byRepository == nil {
		routes.byRepository = make(map[string]map[string]struct{})
		routes.byOrganization = make(map[string][]string)
	}
	if routes.unavailable == nil {
		routes.unavailable = make(map[string]bool)
	}
	if _, loaded := routes.byOrganization[organization.ID]; !loaded {
		routes.unavailable[organization.ID] = true
		routes.markUnresolvedLocked(organization.ID)
	}
	refreshSeq := routes.pendingSeq
	routes.mu.Unlock()
	status, raw, err := s.deps.ServiceCall(ctx, organization, "/internal/v1/github/repositories", struct{}{}, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("tenant GitHub repository bindings returned %d", status)
	}
	var repositories []string
	if err == nil {
		err = json.Unmarshal(raw, &repositories)
	}
	routes.mu.Lock()
	if err != nil {
		routes.unavailable[organization.ID] = true
		if _, loaded := routes.byOrganization[organization.ID]; !loaded {
			routes.markUnresolvedLocked(organization.ID)
		}
		routes.mu.Unlock()
		return err
	}
	for _, repository := range routes.byOrganization[organization.ID] {
		delete(routes.byRepository[repository], organization.ID)
		if len(routes.byRepository[repository]) == 0 {
			delete(routes.byRepository, repository)
		}
	}
	repoSet := make(map[string]struct{}, len(repositories))
	for _, repository := range repositories {
		if routes.byRepository[repository] == nil {
			routes.byRepository[repository] = make(map[string]struct{})
		}
		routes.byRepository[repository][organization.ID] = struct{}{}
		repoSet[strings.ToLower(strings.TrimSpace(repository))] = struct{}{}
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
	var toReplay []deferredDelivery
	var overflowEvicted []evictedDelivery
	var overflowGUIDs []string
	var overflowSince, overflowBefore time.Time
	var evictedSeqSnapshot uint64
	var hasDroppedGap bool
	var droppedSeqSnapshot uint64
	var droppedSince, droppedBefore time.Time
	if unresolved := routes.unresolved[organization.ID]; unresolved != nil {
		for _, delivery := range routes.deferred {
			if delivery.seq <= unresolved.sinceDeliverySeq || slices.Contains(delivery.delivered, organization.ID) {
				continue
			}
			if _, ok := repoSet[delivery.repository]; ok {
				toReplay = append(toReplay, delivery)
			}
		}
		if len(repoSet) != 0 {
			if routes.droppedThroughSeq > unresolved.sinceDeliverySeq {
				hasDroppedGap = true
				droppedSeqSnapshot = routes.droppedThroughSeq
				droppedSince = routes.droppedSince
				droppedBefore = routes.droppedBefore
				if !droppedBefore.IsZero() {
					droppedBefore = droppedBefore.Add(time.Nanosecond)
				}
			}
			if len(routes.evicted) != 0 {
				var seenGUIDs map[string]struct{}
				for _, evicted := range routes.evicted {
					if evicted.seq <= unresolved.sinceDeliverySeq || slices.Contains(evicted.delivered, organization.ID) {
						continue
					}
					if _, ok := repoSet[evicted.repository]; !ok {
						continue
					}
					overflowEvicted = append(overflowEvicted, evicted)
					if evicted.seq > evictedSeqSnapshot {
						evictedSeqSnapshot = evicted.seq
					}
					if overflowSince.IsZero() || evicted.receivedAt.Before(overflowSince) {
						overflowSince = evicted.receivedAt
					}
					if evicted.receivedAt.After(overflowBefore) {
						overflowBefore = evicted.receivedAt
					}
					if evicted.deliveryID != "" {
						if seenGUIDs == nil {
							seenGUIDs = make(map[string]struct{})
						}
						if _, exists := seenGUIDs[evicted.deliveryID]; !exists {
							seenGUIDs[evicted.deliveryID] = struct{}{}
							overflowGUIDs = append(overflowGUIDs, evicted.deliveryID)
						}
					}
				}
				if !overflowBefore.IsZero() {
					overflowBefore = overflowBefore.Add(time.Nanosecond)
				}
			}
		}
		if !hasDroppedGap && len(toReplay) == 0 && len(overflowGUIDs) == 0 && unresolved.eventSeq <= refreshSeq {
			routes.deleteUnresolvedLocked(organization.ID)
			routes.pruneDeferredLocked()
		}
	}
	delete(routes.unavailable, organization.ID)
	if !hasDroppedGap && len(toReplay) == 0 && len(overflowGUIDs) == 0 {
		routes.mu.Unlock()
		return nil
	}
	routes.mu.Unlock()

	var replayErr error
	droppedReplayed := false
	overflowReplayed := false
	if hasDroppedGap {
		if s.deps.ReplayOverflow == nil {
			replayErr = errors.New("GitHub webhook overflow replay is not configured")
		} else {
			replayErr = s.deps.ReplayOverflow(ctx, organization, OverflowReplayRequest{
				Since:      droppedSince,
				Before:     droppedBefore,
				FullWindow: true,
			})
			if replayErr == nil {
				droppedReplayed = true
			}
		}
	}
	if replayErr == nil && len(overflowGUIDs) != 0 {
		if s.deps.ReplayOverflow == nil {
			replayErr = errors.New("GitHub webhook overflow replay is not configured")
		} else {
			replayErr = s.deps.ReplayOverflow(ctx, organization, OverflowReplayRequest{
				Since:         overflowSince,
				Before:        overflowBefore,
				DeliveryGUIDs: overflowGUIDs,
			})
			if replayErr == nil {
				overflowReplayed = true
			}
		}
	}
	var lastDeliveredSeq uint64
	if replayErr == nil {
		for _, delivery := range toReplay {
			if _, err := s.deliverToOrganization(ctx, organization, delivery.path, delivery.payload); err != nil {
				replayErr = err
				break
			}
			lastDeliveredSeq = delivery.seq
		}
	}

	routes.mu.Lock()
	defer routes.mu.Unlock()
	if replayErr != nil {
		routes.unavailable[organization.ID] = true
		if cur := routes.unresolved[organization.ID]; cur != nil {
			if overflowReplayed {
				routes.markEvictedDeliveredLocked(organization.ID, overflowEvicted, evictedSeqSnapshot)
			}
			routes.markDeferredDeliveredLocked(organization.ID, toReplay, lastDeliveredSeq)
			if cur.eventSeq <= refreshSeq {
				advanceSeq := lastDeliveredSeq
				if droppedReplayed && droppedSeqSnapshot > advanceSeq {
					advanceSeq = droppedSeqSnapshot
				}
				if overflowReplayed && evictedSeqSnapshot > advanceSeq {
					advanceSeq = evictedSeqSnapshot
				}
				routes.advanceUnresolvedLocked(cur, advanceSeq)
				routes.pruneDeferredLocked()
			}
		}
		return replayErr
	}
	if cur := routes.unresolved[organization.ID]; cur != nil {
		if overflowReplayed {
			routes.markEvictedDeliveredLocked(organization.ID, overflowEvicted, evictedSeqSnapshot)
		}
		routes.markDeferredDeliveredLocked(organization.ID, toReplay, lastDeliveredSeq)
		if cur.eventSeq <= refreshSeq {
			routes.deleteUnresolvedLocked(organization.ID)
			routes.pruneDeferredLocked()
		}
	}
	delete(routes.unavailable, organization.ID)
	return nil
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
	s.githubRoutes.mu.Lock()
	ids := make([]string, 0, len(s.githubRoutes.byRepository[repository]))
	targetUnavailable := len(s.githubRoutes.pendingByRepository[repository]) != 0
	for id := range s.githubRoutes.byRepository[repository] {
		ids = append(ids, id)
		if s.githubRoutes.unavailable[id] {
			targetUnavailable = true
		}
	}
	unavailable := s.githubRoutes.discoveryPending || targetUnavailable || (len(ids) == 0 && (len(s.githubRoutes.unavailable) != 0 || len(s.githubRoutes.unresolved) != 0))
	var evictedCount int
	if !unavailable && len(ids) != 0 && len(s.githubRoutes.unresolved) != 0 {
		evictedCount = s.githubRoutes.recordDeferredLocked(deliveryID, repository, path, payload, ids, s.now())
	}
	s.githubRoutes.mu.Unlock()
	if evictedCount > 0 && s.deps.Logger != nil {
		s.deps.Logger.Warn("evicted oldest deliveries from GitHub webhook deferred replay buffer", "evicted_count", evictedCount)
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
		s.deps.Logger.Warn("deliver hosted GitHub webhook", "delivery_id", deliveryID, "error", deliveryErr)
		return fail(http.StatusServiceUnavailable, "tenant_unavailable", "GitHub webhook delivery could not reach every matching organization")
	}
	return c.JSON(http.StatusAccepted, struct {
		DeliveryID string `json:"delivery_id"`
		Duplicate  bool   `json:"duplicate"`
	}{deliveryID, duplicate})
}

const defaultBodyReadTimeout = 10 * time.Second

type OverflowReplayRequest struct {
	Since         time.Time
	Before        time.Time
	DeliveryGUIDs []string
	FullWindow    bool
}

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
	ReplayOverflow       func(context.Context, tenant.Organization, OverflowReplayRequest) error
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
