package corestore

import (
	"context"
	"sync/atomic"
)

type readReplayKey struct{}

func WithReadReplay(ctx context.Context) context.Context {
	allowed := new(atomic.Bool)
	allowed.Store(true)
	return context.WithValue(ctx, readReplayKey{}, allowed)
}

func ReadReplayAllowed(ctx context.Context) bool {
	allowed, ok := ctx.Value(readReplayKey{}).(*atomic.Bool)
	return ok && allowed.Load() && ctx.Err() == nil
}

func TakeReadReplay(ctx context.Context) bool {
	allowed, ok := ctx.Value(readReplayKey{}).(*atomic.Bool)
	return ok && ctx.Err() == nil && allowed.Swap(false)
}

func StopReadReplay(ctx context.Context) {
	if allowed, ok := ctx.Value(readReplayKey{}).(*atomic.Bool); ok {
		allowed.Store(false)
	}
}
