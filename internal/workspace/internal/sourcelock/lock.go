package sourcelock

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
)

type Lock struct {
	permit  chan struct{}
	waiters atomic.Int32
}

var locks = struct {
	sync.Mutex
	bySource map[string]*Lock
}{bySource: map[string]*Lock{}}

func newLock() *Lock {
	permit := make(chan struct{}, 1)
	permit <- struct{}{}
	return &Lock{permit: permit}
}

func For(sourceRoot string) *Lock {
	key := filepath.Clean(sourceRoot)
	locks.Lock()
	defer locks.Unlock()
	lock, ok := locks.bySource[key]
	if !ok {
		lock = newLock()
		locks.bySource[key] = lock
	}
	return lock
}

func (l *Lock) Acquire(ctx context.Context) (func(), error) {
	select {
	case <-l.permit:
		return func() {
			l.permit <- struct{}{}
		}, nil
	default:
	}
	l.waiters.Add(1)
	defer l.waiters.Add(-1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.permit:
		return func() {
			l.permit <- struct{}{}
		}, nil
	}
}

func (l *Lock) TryAcquire() (func(), bool) {
	select {
	case <-l.permit:
		return func() {
			l.permit <- struct{}{}
		}, true
	default:
		return nil, false
	}
}

func (l *Lock) Waiters() int32 {
	return l.waiters.Load()
}
