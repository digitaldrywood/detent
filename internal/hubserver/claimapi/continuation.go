package claimapi

import (
	"container/list"
	"slices"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	maxContinuationEntries = 16384
	continuationTTL        = 2 * time.Minute
)

type localContinuationKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
	runnerID     string
	policyID     string
	selectorHash string
}

type localContinuationValue struct {
	cursor       claimstore.CandidateCursor
	orgWatermark int64
	expiresAt    time.Time
}

type shortlistContinuationKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
	runnerID     string
	selectorHash string
}

type shortlistContinuationValue struct {
	cursor       claimstore.RankedShortlistCursor
	orgWatermark int64
	expiresAt    time.Time
}

type lruEntry[K comparable, V any] struct {
	key   K
	value V
}

type lruCache[K comparable, V any] struct {
	mu      sync.Mutex
	limit   int
	entries map[K]*list.Element
	order   *list.List
}

func newLRUCache[K comparable, V any](limit int) *lruCache[K, V] {
	return &lruCache[K, V]{
		limit:   limit,
		entries: make(map[K]*list.Element),
		order:   list.New(),
	}
}

func (c *lruCache[K, V]) get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		if entry, ok := elem.Value.(lruEntry[K, V]); ok {
			return entry.value, true
		}
	}
	var zero V
	return zero, false
}

func (c *lruCache[K, V]) set(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value = lruEntry[K, V]{key: key, value: value}
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(lruEntry[K, V]{key: key, value: value})
	c.entries[key] = elem
	for c.order.Len() > c.limit {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		if entry, ok := oldest.Value.(lruEntry[K, V]); ok {
			delete(c.entries, entry.key)
		}
	}
}

func (c *lruCache[K, V]) delete(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.Remove(elem)
		delete(c.entries, key)
	}
}

type CheckpointSearch struct {
	Organization tracker.OrganizationID
	Project      tracker.ProjectID
	Item         tracker.NativeWorkItemID
	AttemptID    string
	Fence        int64
	Sequence     int64
}

type checkpointContinuation struct {
	cursor    leasestore.AttemptCursor
	expiresAt time.Time
}

func (key CheckpointSearch) Resume(now time.Time) leasestore.AttemptCursor {
	if saved, ok := claimContinuations.checkpoints.get(key); ok && now.Before(saved.expiresAt) {
		return saved.cursor
	}
	return leasestore.AttemptCursor{}
}

func (key CheckpointSearch) Advance(cursor leasestore.AttemptCursor, now time.Time) {
	claimContinuations.checkpoints.set(key, checkpointContinuation{cursor: cursor, expiresAt: now.Add(continuationTTL)})
}

type continuationCache struct {
	checkpoints *lruCache[CheckpointSearch, checkpointContinuation]
	local       *lruCache[localContinuationKey, localContinuationValue]
	shortlist   *lruCache[shortlistContinuationKey, shortlistContinuationValue]
}

var claimContinuations = &continuationCache{
	checkpoints: newLRUCache[CheckpointSearch, checkpointContinuation](maxContinuationEntries),
	local:       newLRUCache[localContinuationKey, localContinuationValue](maxContinuationEntries),
	shortlist:   newLRUCache[shortlistContinuationKey, shortlistContinuationValue](maxContinuationEntries),
}

func claimSelectorFingerprint(request tracker.NativeClaim) string {
	hash, err := hubapi.CommandHash(struct {
		States               []string
		Authors              []string
		Assignees            []string
		IncludeLabels        []string
		ExcludeLabels        []string
		PrioritizeUnblockers bool
		StatePriority        []string
		LabelPriority        []string
		LegacyPlanStop       string
		LandingCapacity      int
		Capabilities         []string
	}{
		States:               request.WorkflowStates,
		Authors:              request.Authors,
		Assignees:            request.Assignees,
		IncludeLabels:        request.LabelInclude,
		ExcludeLabels:        request.LabelExclude,
		PrioritizeUnblockers: request.PrioritizeUnblockers,
		StatePriority:        request.DispatchPriorityByState,
		LabelPriority:        request.DispatchPriorityByLabel,
		LegacyPlanStop:       request.LegacyPlanStop,
		LandingCapacity:      request.LandingCapacity,
		Capabilities:         slices.Clone(request.Capabilities),
	})
	if err != nil {
		return ""
	}
	return hash
}

func (c *continuationCache) getLocal(key localContinuationKey) (localContinuationValue, bool) {
	return c.local.get(key)
}

func (c *continuationCache) setLocal(key localContinuationKey, value localContinuationValue) {
	c.local.set(key, value)
}

func (c *continuationCache) clearLocal(key localContinuationKey) {
	c.local.delete(key)
}

func (c *continuationCache) getShortlist(key shortlistContinuationKey) (shortlistContinuationValue, bool) {
	return c.shortlist.get(key)
}

func (c *continuationCache) setShortlist(key shortlistContinuationKey, value shortlistContinuationValue) {
	c.shortlist.set(key, value)
}

func (c *continuationCache) clearShortlist(key shortlistContinuationKey) {
	c.shortlist.delete(key)
}
