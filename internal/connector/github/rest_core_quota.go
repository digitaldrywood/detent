package github

import (
	"context"
	"net/http"
	"time"
)

const restCoreQuotaCapacity = 16384
const restCoreQuotaEvictionScan = 16

type restCoreReserveKey struct{}

func WithRESTCoreReserve(ctx context.Context, reserve int64) context.Context {
	return context.WithValue(ctx, restCoreReserveKey{}, RESTResourceReserve("core", reserve))
}

type restCoreQuota struct {
	remaining  int64
	inFlight   int64
	resetAt    time.Time
	probeAfter time.Time
}

func (c *Client) admitRESTBudget(
	ctx context.Context,
	backoffKey string,
	credentialIdentity string,
	method string,
	path string,
	conditional bool,
	now time.Time,
) (func(status int, observedCore bool), error) {
	noop := func(int, bool) {}
	rollbackFanout, err := c.admitRESTBudgetPolicy(ctx, credentialIdentity, method, path, conditional, now)
	if err != nil {
		return noop, err
	}
	family := restEndpointFamily(method, path)
	if restEndpointRateLimitResource(family) != "core" {
		return noop, nil
	}
	releaseCore, err := c.admitRESTCoreQuota(ctx, backoffKey, family, now)
	if err != nil {
		rollbackFanout()
		return noop, err
	}
	return releaseCore, nil
}

func (c *Client) admitRESTCoreQuota(ctx context.Context, key, family string, now time.Time) (func(int, bool), error) {
	noop := func(int, bool) {}
	var reserve int64
	if requested, ok := ctx.Value(restCoreReserveKey{}).(int64); ok {
		reserve = requested
	}
	window, probe, err := c.restBackoffs.beginCoreQuota(key, now, reserve, true)
	if err != nil {
		c.restScope(ctx).Record(family, "reserve-refused")
		return noop, err
	}
	if probe {
		result, err := c.restProbe(ctx, http.MethodGet, "/rate_limit", nil)
		if err != nil || result.backoffKey != key || result.StatusCode != http.StatusOK {
			c.restScope(ctx).Record(family, "reserve-refused")
			return noop, restCoreBudgetReserved(time.Minute)
		}
		window, _, err = c.restBackoffs.beginCoreQuota(key, time.Now(), reserve, false)
		if err != nil {
			c.restScope(ctx).Record(family, "reserve-refused")
			return noop, err
		}
	}
	if window.IsZero() {
		return noop, nil
	}
	released := false
	return func(status int, observedCore bool) {
		if released {
			return
		}
		released = true
		c.restBackoffs.finishCoreQuota(key, window, status, observedCore)
	}, nil
}

func (r *restBackoffRegistry) beginCoreQuota(key string, now time.Time, reserve int64, allowProbe bool) (time.Time, bool, error) {
	if r == nil || key == "" {
		if reserve > 0 {
			return time.Time{}, false, restCoreBudgetReserved(time.Minute)
		}
		return time.Time{}, false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	quota, tracked := r.core[key]
	if quota.resetAt.After(now) {
		if reserve > 0 && quota.remaining-quota.inFlight <= reserve {
			return time.Time{}, false, restCoreBudgetReserved(quota.resetAt.Sub(now))
		}
		quota.inFlight++
		r.core[key] = quota
		return quota.resetAt, false, nil
	}
	if reserve == 0 {
		return time.Time{}, false, nil
	}
	if !allowProbe || quota.probeAfter.After(now) {
		return time.Time{}, false, restCoreBudgetReserved(quota.probeAfter.Sub(now))
	}
	if !tracked && len(r.core) >= restCoreQuotaCapacity {
		scanned := 0
		for credential, entry := range r.core {
			if !entry.resetAt.After(now) && !entry.probeAfter.After(now) {
				delete(r.core, credential)
				break
			}
			scanned++
			if scanned == restCoreQuotaEvictionScan {
				return time.Time{}, false, restCoreBudgetReserved(time.Minute)
			}
		}
	}
	quota.inFlight = 0
	quota.probeAfter = now.Add(time.Minute)
	r.core[key] = quota
	return time.Time{}, true, nil
}

func (r *restBackoffRegistry) finishCoreQuota(key string, window time.Time, status int, observed bool) {
	if r == nil || key == "" || window.IsZero() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	quota, active := r.core[key]
	if !active || !quota.resetAt.Equal(window) {
		return
	}
	if quota.inFlight > 0 {
		quota.inFlight--
	}
	if !observed && status > 0 && status != http.StatusNotModified {
		quota.remaining = max(0, quota.remaining-1)
	}
	r.core[key] = quota
}

func (r *restBackoffRegistry) observeCoreQuota(key string, remaining int64, resetAt time.Time) {
	if r == nil || key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	quota, active := r.core[key]
	if !active || resetAt.Before(quota.resetAt) {
		return
	}
	if resetAt.After(quota.resetAt) {
		r.core[key] = restCoreQuota{remaining: remaining, resetAt: resetAt}
		return
	}
	quota.remaining = min(remaining, quota.remaining)
	quota.probeAfter = time.Time{}
	r.core[key] = quota
}

func restCoreBudgetReserved(retryAfter time.Duration) error {
	return &StatusError{StatusCode: http.StatusTooManyRequests, Err: ErrRESTBudgetReserved, RetryAfter: max(time.Second, retryAfter)}
}
