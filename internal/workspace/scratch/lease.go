package scratch

import (
	"context"
	"path/filepath"
	"sync"
)

type LeaseRegistry struct {
	mu       sync.Mutex
	holders  map[string]int
	cleaning map[string]chan struct{}
	onWait   func(string)
}

var ExecutionUses LeaseRegistry

func (r *LeaseRegistry) SetOnWait(fn func(string)) {
	r.mu.Lock()
	r.onWait = fn
	r.mu.Unlock()
}

func (r *LeaseRegistry) Use(ctx context.Context, path string) (func(), error) {
	clean := filepath.Clean(path)
	for {
		r.mu.Lock()
		ch := r.cleaning[clean]
		if ch == nil {
			if r.holders == nil {
				r.holders = make(map[string]int)
			}
			r.holders[clean]++
			r.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					r.mu.Lock()
					if r.holders[clean] <= 1 {
						delete(r.holders, clean)
					} else {
						r.holders[clean]--
					}
					r.mu.Unlock()
				})
			}, nil
		}
		onWait := r.onWait
		r.mu.Unlock()
		if onWait != nil {
			onWait(clean)
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *LeaseRegistry) Held(path string) bool {
	clean := filepath.Clean(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holders[clean] > 0
}

func (r *LeaseRegistry) TryCleanup(path string) (func(), bool) {
	clean := filepath.Clean(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holders[clean] > 0 || r.cleaning[clean] != nil {
		return nil, false
	}
	if r.cleaning == nil {
		r.cleaning = make(map[string]chan struct{})
	}
	ch := make(chan struct{})
	r.cleaning[clean] = ch
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.cleaning, clean)
			close(ch)
			r.mu.Unlock()
		})
	}, true
}
