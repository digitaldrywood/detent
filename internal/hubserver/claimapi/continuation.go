package claimapi

import (
	"sync"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const maxContinuationEntries = 4096

type localContinuationKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
	runnerID     string
	policyID     string
}

type shortlistContinuationKey struct {
	organization tracker.OrganizationID
	project      tracker.ProjectID
	runnerID     string
	targetItem   tracker.NativeWorkItemID
}

type continuationCache struct {
	mu        sync.Mutex
	local     map[localContinuationKey]claimstore.CandidateCursor
	shortlist map[shortlistContinuationKey]claimstore.RankedShortlistCursor
}

var claimContinuations = &continuationCache{
	local:     make(map[localContinuationKey]claimstore.CandidateCursor),
	shortlist: make(map[shortlistContinuationKey]claimstore.RankedShortlistCursor),
}

func (c *continuationCache) getLocal(key localContinuationKey) (claimstore.CandidateCursor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cursor, ok := c.local[key]
	return cursor, ok
}

func (c *continuationCache) setLocal(key localContinuationKey, cursor claimstore.CandidateCursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.local) >= maxContinuationEntries {
		clear(c.local)
	}
	c.local[key] = cursor
}

func (c *continuationCache) clearLocal(key localContinuationKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.local, key)
}

func (c *continuationCache) getShortlist(key shortlistContinuationKey) (claimstore.RankedShortlistCursor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cursor, ok := c.shortlist[key]
	return cursor, ok
}

func (c *continuationCache) setShortlist(key shortlistContinuationKey, cursor claimstore.RankedShortlistCursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.shortlist) >= maxContinuationEntries {
		clear(c.shortlist)
	}
	c.shortlist[key] = cursor
}

func (c *continuationCache) clearShortlist(key shortlistContinuationKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.shortlist, key)
}
