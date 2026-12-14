package remoterunner

import (
	"context"
	"crypto/rand"
	"log/slog"
	"math/big"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type Heartbeater interface {
	Heartbeat(context.Context) error
	HeartbeatInterval() time.Duration
}

type heartbeatBackoffObserver interface {
	SetHeartbeatBackoff(time.Duration)
}

type heartbeatLivenessRefresher interface {
	HeartbeatLivenessPending() bool
	RefreshHeartbeatLiveness(context.Context) error
}

type Ticker func(time.Duration) (<-chan time.Time, func())

func RunHeartbeats(ctx context.Context, source Heartbeater, newTicker Ticker, logger *slog.Logger) {
	runHeartbeats(ctx, source, newTicker, nil, nil, logger)
}

func runHeartbeats(
	ctx context.Context,
	source Heartbeater,
	newTicker Ticker,
	jitter func(time.Duration) time.Duration,
	wait func(context.Context, time.Duration) bool,
	logger *slog.Logger,
) {
	if wait == nil {
		wait = waitContextTimer
	}
	if newTicker != nil {
		ticks, stop := newTicker(source.HeartbeatInterval())
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				if !runHeartbeatWithBackoff(ctx, source, jitter, wait, logger) {
					return
				}
				select {
				case <-ticks:
				default:
				}
			}
		}
	}
	for ctx.Err() == nil {
		if !wait(ctx, jitteredHeartbeatInterval(source.HeartbeatInterval(), jitter)) {
			return
		}
		if !runHeartbeatWithBackoff(ctx, source, jitter, wait, logger) {
			return
		}
	}
}

func runHeartbeatWithBackoff(
	ctx context.Context,
	source Heartbeater,
	jitter func(time.Duration) time.Duration,
	wait func(context.Context, time.Duration) bool,
	logger *slog.Logger,
) bool {
	if err := source.Heartbeat(ctx); err == nil {
		if observer, ok := source.(heartbeatBackoffObserver); ok {
			observer.SetHeartbeatBackoff(0)
		}
		return true
	} else if ctx.Err() != nil {
		return false
	} else if logger != nil {
		logger.Warn("Hub runner heartbeat failed", "error", err)
	}
	for attempt := 1; ; attempt++ {
		base := source.HeartbeatInterval()
		if base <= 0 {
			base = tracker.DefaultFailureRetryBaseDelay
		}
		ceiling := max(base, tracker.DefaultMaxRetryBackoff)
		delay := tracker.JitteredFailureRetryDelay(tracker.FailureRetryDelay(attempt, base, ceiling), jitter)
		if observer, ok := source.(heartbeatBackoffObserver); ok {
			observer.SetHeartbeatBackoff(delay)
		}
		if !waitHeartbeatBackoff(ctx, source, delay, base, wait, logger) {
			return false
		}
		err := source.Heartbeat(ctx)
		if err == nil {
			if observer, ok := source.(heartbeatBackoffObserver); ok {
				observer.SetHeartbeatBackoff(0)
			}
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if logger != nil {
			logger.Warn("Hub runner heartbeat failed", "error", err, "attempt", attempt+1)
		}
	}
}

func jitteredHeartbeatInterval(interval time.Duration, jitter func(time.Duration) time.Duration) time.Duration {
	if interval <= 0 {
		return tracker.DefaultFailureRetryBaseDelay
	}
	maxOffset := interval / 10
	if maxOffset <= 0 {
		return interval
	}
	if jitter != nil {
		offset := jitter(maxOffset)
		if offset < 0 {
			offset = 0
		}
		if offset > maxOffset {
			offset = maxOffset
		}
		return interval - offset
	}
	offset, err := rand.Int(rand.Reader, big.NewInt(int64(maxOffset)+1))
	if err == nil {
		return interval - time.Duration(offset.Int64())
	}
	return interval
}

func waitHeartbeatBackoff(
	ctx context.Context,
	source Heartbeater,
	delay time.Duration,
	interval time.Duration,
	wait func(context.Context, time.Duration) bool,
	logger *slog.Logger,
) bool {
	refresher, ok := source.(heartbeatLivenessRefresher)
	if !ok || interval <= 0 || delay <= interval || !refresher.HeartbeatLivenessPending() {
		return wait(ctx, delay)
	}
	remaining := delay
	for remaining > interval {
		if !wait(ctx, interval) {
			return false
		}
		remaining -= interval
		if !refresher.HeartbeatLivenessPending() {
			break
		}
		if err := refresher.RefreshHeartbeatLiveness(ctx); err != nil {
			if ctx.Err() != nil {
				return false
			}
			if logger != nil {
				logger.Warn("Hub runner liveness heartbeat failed during backoff", "error", err)
			}
			if !refresher.HeartbeatLivenessPending() {
				break
			}
		}
	}
	if remaining > 0 {
		return wait(ctx, remaining)
	}
	return true
}

func waitContextTimer(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
