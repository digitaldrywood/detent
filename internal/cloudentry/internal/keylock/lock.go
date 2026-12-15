package keylock

import (
	"context"
	"sync"
)

type Mutex struct {
	mu    sync.Mutex
	locks map[string]*entryLock
}

type entryLock struct {
	tokens chan struct{}
	users  int
}

func (r *Mutex) acquire(key string) *entryLock {
	r.mu.Lock()
	if r.locks == nil {
		r.locks = make(map[string]*entryLock)
	}
	entry := r.locks[key]
	if entry == nil {
		entry = &entryLock{tokens: make(chan struct{}, 1)}
		r.locks[key] = entry
	}
	entry.users++
	r.mu.Unlock()
	return entry
}

func (r *Mutex) Lock(key string) func() {
	entry := r.acquire(key)
	entry.tokens <- struct{}{}
	return func() {
		<-entry.tokens
		r.release(key, entry)
	}
}

func (r *Mutex) LockContext(ctx context.Context, key string) (func(), error) {
	entry := r.acquire(key)
	select {
	case entry.tokens <- struct{}{}:
		return func() {
			<-entry.tokens
			r.release(key, entry)
		}, nil
	case <-ctx.Done():
		r.release(key, entry)
		return nil, ctx.Err()
	}
}

func (r *Mutex) release(key string, entry *entryLock) {
	r.mu.Lock()
	entry.users--
	if entry.users == 0 {
		delete(r.locks, key)
	}
	r.mu.Unlock()
}
