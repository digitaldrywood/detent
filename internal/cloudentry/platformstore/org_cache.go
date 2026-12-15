package platformstore

import (
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	organizationCacheTTL        = 2 * time.Second
	maxOrganizationCacheEntries = 4096
)

type organizationCacheEntry struct {
	id        tracker.OrganizationID
	org       Organization
	expiresAt time.Time
	prev      *organizationCacheEntry
	next      *organizationCacheEntry
}

type organizationCache struct {
	mu         sync.RWMutex
	entries    map[tracker.OrganizationID]*organizationCacheEntry
	head       *organizationCacheEntry
	tail       *organizationCacheEntry
	epoch      uint64
	ttl        time.Duration
	maxEntries int
}

func newOrganizationCache(ttl time.Duration, maxEntries int) *organizationCache {
	return &organizationCache{
		ttl:        ttl,
		maxEntries: maxEntries,
	}
}

func (c *organizationCache) get(id tracker.OrganizationID, now time.Time) (Organization, bool) {
	if c == nil || c.ttl <= 0 || c.maxEntries <= 0 {
		return Organization{}, false
	}
	c.mu.RLock()
	entry, ok := c.entries[id]
	if !ok || !now.Before(entry.expiresAt) {
		c.mu.RUnlock()
		return Organization{}, false
	}
	org := cloneOrganization(entry.org)
	c.mu.RUnlock()
	return org, true
}

func (c *organizationCache) currentEpoch() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	epoch := c.epoch
	c.mu.RUnlock()
	return epoch
}

func (c *organizationCache) putIfEpoch(org Organization, now time.Time, epoch uint64) {
	if c == nil || org.State != "ready" || c.maxEntries <= 0 || c.ttl <= 0 {
		return
	}
	cloned := cloneOrganization(org)
	expiresAt := now.Add(c.ttl)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return
	}
	if c.entries == nil {
		c.entries = make(map[tracker.OrganizationID]*organizationCacheEntry)
	}
	if entry, ok := c.entries[org.ID]; ok {
		entry.org = cloned
		entry.expiresAt = expiresAt
		c.moveToBack(entry)
		return
	}
	for len(c.entries) >= c.maxEntries && c.head != nil {
		oldest := c.head
		c.unlink(oldest)
		delete(c.entries, oldest.id)
	}
	entry := &organizationCacheEntry{
		id:        org.ID,
		org:       cloned,
		expiresAt: expiresAt,
	}
	c.pushBack(entry)
	c.entries[org.ID] = entry
}

func (c *organizationCache) delete(id tracker.OrganizationID) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.epoch++
	if entry, ok := c.entries[id]; ok {
		c.unlink(entry)
		delete(c.entries, id)
	}
	c.mu.Unlock()
}

func (c *organizationCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.epoch++
	c.entries = nil
	c.head = nil
	c.tail = nil
	c.mu.Unlock()
}

func (c *organizationCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

func (c *organizationCache) pushBack(entry *organizationCacheEntry) {
	entry.prev = c.tail
	entry.next = nil
	if c.tail != nil {
		c.tail.next = entry
	} else {
		c.head = entry
	}
	c.tail = entry
}

func (c *organizationCache) unlink(entry *organizationCacheEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		c.head = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		c.tail = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

func (c *organizationCache) moveToBack(entry *organizationCacheEntry) {
	if c.tail == entry {
		return
	}
	c.unlink(entry)
	c.pushBack(entry)
}

func cloneOrganization(o Organization) Organization {
	if o.NextAttemptAt != nil {
		t := *o.NextAttemptAt
		o.NextAttemptAt = &t
	}
	return o
}

func mutatesOrganizationsTable(query string) bool {
	normalized := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	for _, prefix := range []string{
		"update platform.organizations",
		"update only platform.organizations",
		"insert into platform.organizations",
		"delete from platform.organizations",
		"delete from only platform.organizations",
		"truncate platform.organizations",
		"truncate table platform.organizations",
	} {
		idx := strings.Index(normalized, prefix)
		if idx < 0 {
			continue
		}
		end := idx + len(prefix)
		if end == len(normalized) || !isSQLIdentChar(normalized[end]) {
			return true
		}
	}
	return false
}

func isSQLIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}
