package eventbroker

import (
	"errors"
	"fmt"
	"sync"
)

var ErrSubscriptionLimit = errors.New("subscription limit exceeded")

type Scope struct {
	Organization string
	Principal    string
}

type Limits struct {
	MaxPerPrincipal    int
	MaxPerKey          int
	MaxPerOrganization int
}

type Broker struct {
	mu          sync.Mutex
	closed      bool
	epoch       string
	revisions   map[string]uint64
	subscribers map[string]map[*Subscription]struct{}
	byPrincipal map[Scope]int
	byOrg       map[string]int
}

type Subscription struct {
	key     string
	scope   Scope
	bounded bool
	wake    chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func New(epoch string) *Broker {
	return &Broker{
		epoch:       epoch,
		revisions:   make(map[string]uint64),
		subscribers: map[string]map[*Subscription]struct{}{},
		byPrincipal: map[Scope]int{},
		byOrg:       map[string]int{},
	}
}

func (b *Broker) Subscribe(key string) (subscription *Subscription, cancel func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.registerLocked(key, Scope{}, false)
}

func (b *Broker) SubscribeBounded(key string, scope Scope, limits Limits) (subscription *Subscription, cancel func(), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		subscription = &Subscription{key: key, scope: scope, bounded: true, wake: make(chan struct{}, 1), closed: make(chan struct{})}
		subscription.close()
		return subscription, func() {}, nil
	}
	if limits.MaxPerKey > 0 && len(b.subscribers[key]) >= limits.MaxPerKey {
		return nil, nil, ErrSubscriptionLimit
	}
	if limits.MaxPerPrincipal > 0 && b.byPrincipal[scope] >= limits.MaxPerPrincipal {
		return nil, nil, ErrSubscriptionLimit
	}
	if limits.MaxPerOrganization > 0 && b.byOrg[scope.Organization] >= limits.MaxPerOrganization {
		return nil, nil, ErrSubscriptionLimit
	}
	subscription, cancel = b.registerLocked(key, scope, true)
	return subscription, cancel, nil
}

func (b *Broker) registerLocked(key string, scope Scope, bounded bool) (subscription *Subscription, cancel func()) {
	subscription = &Subscription{
		key:     key,
		scope:   scope,
		bounded: bounded,
		wake:    make(chan struct{}, 1),
		closed:  make(chan struct{}),
	}
	if b.closed {
		subscription.close()
		return subscription, func() {}
	}
	set, ok := b.subscribers[key]
	if !ok {
		set = map[*Subscription]struct{}{}
		b.subscribers[key] = set
	}
	set[subscription] = struct{}{}
	if bounded {
		if b.byPrincipal == nil {
			b.byPrincipal = map[Scope]int{}
		}
		if b.byOrg == nil {
			b.byOrg = map[string]int{}
		}
		b.byPrincipal[scope]++
		b.byOrg[scope.Organization]++
	}
	return subscription, func() {
		b.unsubscribe(subscription)
	}
}

func (b *Broker) unsubscribe(subscription *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if set, ok := b.subscribers[subscription.key]; ok {
		if _, present := set[subscription]; present {
			delete(set, subscription)
			if len(set) == 0 {
				delete(b.subscribers, subscription.key)
			}
			if subscription.bounded {
				if count := b.byPrincipal[subscription.scope] - 1; count <= 0 {
					delete(b.byPrincipal, subscription.scope)
				} else {
					b.byPrincipal[subscription.scope] = count
				}
				if count := b.byOrg[subscription.scope.Organization] - 1; count <= 0 {
					delete(b.byOrg, subscription.scope.Organization)
				} else {
					b.byOrg[subscription.scope.Organization] = count
				}
			}
		}
	}
	subscription.close()
}

func (s *Subscription) Wake() <-chan struct{} { return s.wake }

func (s *Subscription) Closed() <-chan struct{} { return s.closed }

func (s *Subscription) close() {
	s.once.Do(func() { close(s.closed) })
}

func (b *Broker) Notify(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, tracked := b.revisions[key]; tracked {
		b.revisions[key]++
	}
	for subscription := range b.subscribers[key] {
		select {
		case subscription.wake <- struct{}{}:
		default:
		}
	}
}

func (b *Broker) CloseAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for _, set := range b.subscribers {
		for subscription := range set {
			subscription.close()
		}
	}
	b.subscribers = map[string]map[*Subscription]struct{}{}
	b.byPrincipal = map[Scope]int{}
	b.byOrg = map[string]int{}
}

func (b *Broker) Cursor(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	revision := b.revisions[key]
	b.revisions[key] = revision
	return fmt.Sprintf("%s:%d", b.epoch, revision)
}

func (b *Broker) Subscribers(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subscribers[key])
}
