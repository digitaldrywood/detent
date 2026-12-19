package runner

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

const (
	ProviderAvailabilityMaxAge = 2 * time.Hour
	maxModelCatalogEntries     = 64
	maxProviderUsageEntries    = 64
)

var ErrInvalidModelCatalog = errors.New("provider model catalog invalid")

type ProviderUsage struct {
	mu               sync.Mutex
	entries          map[providerUsageKey]*providerUsageEntry
	usageEntrySeq    uint64
	modelCatalogs    map[modelCatalogKey]providerModelCatalog
	modelCatalogSeq  uint64
	capacityMu       sync.Mutex
	capacity         map[capacityReadKey]*capacityRead
	capacityAccounts map[capacityReadKey]capacityReadKey
}

type providerUsageKey struct {
	backend  string
	identity string
}

type providerUsageEntry struct {
	windows           []providercapacity.UsageWindow
	windowExhausted   map[string]bool
	availability      providerAvailabilityState
	billing           string
	accountLabel      string
	accountState      string
	accountID         string
	accountObserved   bool
	accountObservedAt time.Time
	seq               uint64
}

type providerAvailabilityState struct {
	availability string
	resetAt      time.Time
	observedAt   time.Time
}

type modelCatalogKey struct {
	backend  string
	identity string
}

type providerModelCatalog struct {
	models     []AgentModel
	observedAt time.Time
	seq        uint64
	discovered bool
	err        error
}

type ProviderUsageSnapshot struct {
	Billing           string
	AccountLabel      string
	AccountState      string
	AccountObserved   bool
	AccountObservedAt time.Time
	Availability      string
	ResetAt           time.Time
	StatusObservedAt  time.Time
	Windows           []providercapacity.UsageWindow
}

type capacityReadKey struct {
	backendKind string
	provider    string
	account     string
}

type capacityRead struct {
	done        chan struct{}
	at          time.Time
	observation CapacityObservation
	err         error
	waiters     []providerUsageKey
}

func (u *ProviderUsage) RefreshCapacity(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) (CapacityObservation, error) {
	reader, ok := backend.(AgentCapacityReader)
	if cfg.Disabled {
		return CapacityObservation{}, nil
	}
	if !ok {
		return CapacityObservation{}, ErrCapacityReadUnsupported
	}
	identity := config.ProviderIdentity(cfg)
	provider := configuredCapacityScope(agentselect.RouteSelection{BackendID: cfg.ID}, cfg, agentidentity.Identity{}).Provider
	if cfg.Kind == config.AgentBackendCodex && provider != "" && provider != "openai" {
		return CapacityObservation{}, ErrCapacityReadUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	account := reader.CapacityAccount()
	if strings.TrimSpace(account) == "" {
		account = ""
	}
	if u == nil || account == "" {
		observation, err := reader.ReadCapacity(ctx)
		u.observeCapacity(cfg.ID, identity, observation, now, err)
		return observation, err
	}
	if provider == "" && cfg.Kind == config.AgentBackendCodex {
		provider = "openai"
	}
	owner := capacityReadKey{backendKind: cfg.Kind, provider: provider, account: "profile:" + account}
	key := owner
	u.capacityMu.Lock()
	if err := ctx.Err(); err != nil {
		u.capacityMu.Unlock()
		return CapacityObservation{}, err
	}
	if resolved, ok := u.capacityAccounts[owner]; ok {
		key = resolved
	}
	read := u.capacity[key]
	if read != nil {
		select {
		case <-read.done:
			if !now.Before(read.at.Add(time.Minute)) {
				read = nil
			}
		default:
		}
	}
	if read != nil {
		u.capacityMu.Unlock()
		select {
		case <-ctx.Done():
			return CapacityObservation{}, ctx.Err()
		case <-read.done:
		}
		u.observeCapacity(cfg.ID, identity, read.observation, read.at, read.err)
		return read.observation, read.err
	}
	read = &capacityRead{done: make(chan struct{}), at: now, waiters: []providerUsageKey{{backend: cfg.ID, identity: identity}}}
	if u.capacity == nil {
		u.capacity = make(map[capacityReadKey]*capacityRead)
	}
	u.capacity[key] = read
	u.capacityMu.Unlock()
	observation, err := reader.ReadCapacity(ctx)
	u.capacityMu.Lock()
	read.observation, read.err = observation, err
	if read.err == nil && read.observation.AccountID != "" {
		delete(u.capacity, key)
		key.account = "account:" + read.observation.AccountID
		if u.capacityAccounts == nil {
			u.capacityAccounts = make(map[capacityReadKey]capacityReadKey)
		}
		u.capacityAccounts[owner] = key
	}
	u.capacity[key] = read
	waiters := slices.Clone(read.waiters)
	close(read.done)
	u.capacityMu.Unlock()
	for _, waiter := range waiters {
		u.observeCapacity(waiter.backend, waiter.identity, read.observation, read.at, read.err)
	}
	return read.observation, read.err
}

func (u *ProviderUsage) PollProvider(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) error {
	if u == nil || cfg.Disabled || backend == nil {
		return nil
	}
	identity := config.ProviderIdentity(cfg)
	var catalogErr error
	if catalogProvider, ok := backend.(AgentModelCatalogProvider); ok {
		models, err := catalogProvider.ListModels(ctx, AgentProcessRequest{})
		if err != nil {
			u.ObserveModelCatalogError(cfg.ID, identity, err, now)
			if isProviderAuthRequiredError(err) {
				return err
			}
			catalogErr = err
		} else if err := u.ObserveModels(cfg.ID, identity, models, now); err != nil {
			u.ObserveModelCatalogError(cfg.ID, identity, err, now)
			catalogErr = err
		}
	}
	if supportsCapacityRead(cfg, backend) {
		_, err := u.RefreshCapacity(ctx, cfg, backend, now)
		if errors.Is(err, ErrCapacityReadUnsupported) {
			return catalogErr
		}
		if err != nil {
			return err
		}
		return catalogErr
	}
	accountProvider, hasAccount := backend.(AgentAccountProvider)
	billingProvider, hasBilling := backend.(AgentBillingProvider)
	if !hasAccount && !hasBilling {
		return catalogErr
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var info AgentAccountInfo
	var err error
	if hasAccount {
		info, err = accountProvider.AccountInfo(readCtx, AgentProcessRequest{})
	} else {
		billing, billingErr := billingProvider.BillingBasis(readCtx, AgentProcessRequest{})
		info, err = AgentAccountInfo{Billing: billing}, billingErr
	}
	if err != nil {
		return err
	}
	u.observeAccountAndBilling(cfg.ID, identity, "", info.AccountLabel, info.AccountState, info.AccountKnown, info.Authenticated, info.Billing, now)
	return catalogErr
}

func validateModelCatalog(models []AgentModel) error {
	seen := make(map[string]struct{}, len(models)+1)
	seen["provider_default"] = struct{}{}
	for _, model := range models {
		for _, id := range []string{model.ID, model.Model} {
			if id == "" {
				continue
			}
			if !providercapacity.ValidModelID(id) {
				return ErrInvalidModelCatalog
			}
			seen[id] = struct{}{}
			if len(seen) > providercapacity.MaxModels {
				return ErrInvalidModelCatalog
			}
		}
	}
	return nil
}

func (u *ProviderUsage) ObserveModels(backend, identity string, models []AgentModel, observedAt time.Time) error {
	if u == nil || backend == "" {
		return nil
	}
	if err := validateModelCatalog(models); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.modelCatalogs == nil {
		u.modelCatalogs = make(map[modelCatalogKey]providerModelCatalog)
	}
	key := modelCatalogKey{backend: backend, identity: identity}
	if _, exists := u.modelCatalogs[key]; !exists && len(u.modelCatalogs) >= maxModelCatalogEntries {
		u.evictOldestModelCatalogLocked()
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	u.modelCatalogSeq++
	u.modelCatalogs[key] = providerModelCatalog{
		models:     slices.Clone(models),
		observedAt: observedAt,
		seq:        u.modelCatalogSeq,
		discovered: true,
	}
	return nil
}

func (u *ProviderUsage) evictOldestModelCatalogLocked() {
	var oldestKey modelCatalogKey
	var oldest providerModelCatalog
	hasOldest := false
	for k, v := range u.modelCatalogs {
		if !hasOldest ||
			v.observedAt.Before(oldest.observedAt) ||
			(v.observedAt.Equal(oldest.observedAt) && v.seq < oldest.seq) {
			oldestKey = k
			oldest = v
			hasOldest = true
		}
	}
	if hasOldest {
		delete(u.modelCatalogs, oldestKey)
	}
}

func (u *ProviderUsage) ObserveModelCatalogError(backend, identity string, err error, observedAt time.Time) {
	if u == nil || backend == "" || err == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.modelCatalogs == nil {
		u.modelCatalogs = make(map[modelCatalogKey]providerModelCatalog)
	}
	key := modelCatalogKey{backend: backend, identity: identity}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	if existing, exists := u.modelCatalogs[key]; exists {
		if existing.discovered {
			if !isProviderAuthRequiredError(err) {
				return
			}
			if !observedAt.IsZero() && existing.observedAt.After(observedAt) {
				return
			}
		}
	} else if len(u.modelCatalogs) >= maxModelCatalogEntries {
		u.evictOldestModelCatalogLocked()
	}
	u.modelCatalogSeq++
	u.modelCatalogs[key] = providerModelCatalog{
		observedAt: observedAt,
		seq:        u.modelCatalogSeq,
		err:        safeCatalogError(err),
	}
}

func safeCatalogError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case isProviderAuthRequiredError(err):
		return ErrSubscriptionAuthRequired
	case errors.Is(err, ErrInvalidModelCatalog):
		return ErrInvalidModelCatalog
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return context.Canceled
	default:
		return errors.New(SafeProviderErrorClass(err))
	}
}

func (u *ProviderUsage) ModelCatalog(backend, identity string) ([]AgentModel, bool) {
	models, ok, err := u.ModelCatalogStatus(backend, identity)
	if err != nil {
		return nil, false
	}
	return models, ok
}

func (u *ProviderUsage) ModelCatalogStatus(backend, identity string) ([]AgentModel, bool, error) {
	if u == nil || backend == "" {
		return nil, false, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	entry, ok := u.modelCatalogs[modelCatalogKey{backend: backend, identity: identity}]
	if !ok {
		return nil, false, nil
	}
	if entry.discovered {
		return slices.Clone(entry.models), true, nil
	}
	return nil, false, entry.err
}

func isProviderAuthRequiredError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSubscriptionAuthRequired) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "authentication is required") ||
		strings.Contains(lower, "auth required") ||
		strings.Contains(lower, "not authenticated") ||
		strings.Contains(lower, "login required") ||
		strings.Contains(lower, "sign in required")
}

func SafeProviderErrorClass(err error) string {
	switch {
	case err == nil:
		return ""
	case isProviderAuthRequiredError(err):
		return "auth_required"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "cli_not_found"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, ErrCapacityReadUnsupported):
		return "unsupported"
	case errors.Is(err, ErrInvalidModelCatalog):
		return "invalid_catalog"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "process_exit_error"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "network_timeout"
		}
		return "network_error"
	}
	return "provider_error"
}

func supportsCapacityRead(cfg config.AgentBackend, backend AgentBackend) bool {
	if _, ok := backend.(AgentCapacityReader); !ok {
		return false
	}
	provider := configuredCapacityScope(agentselect.RouteSelection{BackendID: cfg.ID}, cfg, agentidentity.Identity{}).Provider
	return cfg.Kind != config.AgentBackendCodex || provider == "" || provider == "openai"
}

func isAuthenticatedAccount(accountID, label, billing string) bool {
	if strings.TrimSpace(accountID) != "" || strings.TrimSpace(label) != "" {
		return true
	}
	normalized := (providercapacity.Report{Billing: billing}).BillingBasis()
	return normalized != "unknown"
}

func (u *ProviderUsage) soleNamedIdentityLocked(backend string) (providerUsageKey, *providerUsageEntry, int) {
	var soleKey providerUsageKey
	var soleEntry *providerUsageEntry
	count := 0
	for k, e := range u.entries {
		if k.backend != backend || k.identity == "" {
			continue
		}
		count++
		if count == 1 {
			soleKey = k
			soleEntry = e
		}
	}
	return soleKey, soleEntry, count
}

func (u *ProviderUsage) resolveKeyLocked(backend, identity string) providerUsageKey {
	if identity != "" {
		target := providerUsageKey{backend: backend, identity: identity}
		if _, exists := u.entries[target]; exists {
			return target
		}
		_, _, namedCount := u.soleNamedIdentityLocked(backend)
		if namedCount == 0 {
			unscoped := providerUsageKey{backend: backend}
			if existing, exists := u.entries[unscoped]; exists {
				delete(u.entries, unscoped)
				u.entries[target] = existing
			}
		}
		return target
	}
	if soleKey, _, namedCount := u.soleNamedIdentityLocked(backend); namedCount == 1 {
		return soleKey
	}
	return providerUsageKey{backend: backend}
}

func (u *ProviderUsage) entryLocked(key providerUsageKey, create bool) *providerUsageEntry {
	if key.backend == "" {
		return nil
	}
	if existing, ok := u.entries[key]; ok {
		if create {
			u.usageEntrySeq++
			existing.seq = u.usageEntrySeq
		}
		return existing
	}
	if !create {
		return nil
	}
	if u.entries == nil {
		u.entries = make(map[providerUsageKey]*providerUsageEntry)
	}
	if len(u.entries) >= maxProviderUsageEntries {
		u.evictOldestEntryLocked()
	}
	u.usageEntrySeq++
	entry := &providerUsageEntry{seq: u.usageEntrySeq}
	u.entries[key] = entry
	return entry
}

func (u *ProviderUsage) evictOldestEntryLocked() {
	var oldestKey providerUsageKey
	var oldestAt time.Time
	var oldestSeq uint64
	hasOldest := false
	for k, e := range u.entries {
		obsAt := u.latestObservedAtLocked(k)
		if !hasOldest ||
			obsAt.Before(oldestAt) ||
			(obsAt.Equal(oldestAt) && e.seq < oldestSeq) {
			oldestKey = k
			oldestAt = obsAt
			oldestSeq = e.seq
			hasOldest = true
		}
	}
	if hasOldest {
		delete(u.entries, oldestKey)
	}
}

func (u *ProviderUsage) latestObservedAtLocked(key providerUsageKey) time.Time {
	entry := u.entryLocked(key, false)
	if entry == nil {
		return time.Time{}
	}
	var latest time.Time
	if entry.availability.observedAt.After(latest) {
		latest = entry.availability.observedAt
	}
	for _, window := range entry.windows {
		if window.ObservedAt.After(latest) {
			latest = window.ObservedAt
		}
	}
	if entry.accountObservedAt.After(latest) {
		latest = entry.accountObservedAt
	}
	return latest
}

func (u *ProviderUsage) recordAccountObservedAtLocked(key providerUsageKey, at time.Time) {
	if key.backend == "" || at.IsZero() {
		return
	}
	entry := u.entryLocked(key, true)
	if entry == nil {
		return
	}
	at = at.UTC()
	if at.After(entry.accountObservedAt) {
		entry.accountObservedAt = at
	}
}

func (u *ProviderUsage) wouldSwitchAccountLocked(key providerUsageKey, accountID, label string) bool {
	accountID = strings.TrimSpace(accountID)
	label = strings.TrimSpace(label)
	if !providercapacity.ValidAccountLabel(label) {
		label = ""
	}
	entry := u.entryLocked(key, false)
	var prevID, prevLabel string
	if entry != nil {
		prevID = entry.accountID
		prevLabel = entry.accountLabel
	}
	return (prevID != "" && accountID != "" && prevID != accountID) ||
		(prevLabel != "" && label != prevLabel) ||
		(accountID == "" && label == "")
}

func (u *ProviderUsage) observeCapacity(backend, identity string, observation CapacityObservation, observedAt time.Time, err error) {
	if u == nil || backend == "" {
		return
	}
	obsAt := observedAt
	if _, _, limitAt := availabilityFromRateLimits(observation.RateLimits); !limitAt.IsZero() {
		obsAt = limitAt
	}
	if !obsAt.IsZero() {
		obsAt = obsAt.UTC()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	key := u.resolveKeyLocked(backend, identity)
	latest := u.latestObservedAtLocked(key)
	stale := !obsAt.IsZero() && !latest.IsZero() && obsAt.Before(latest)
	hasAccount := observation.AccountKnown || observation.AccountID != "" || strings.TrimSpace(observation.AccountLabel) != "" ||
		(observation.AccountState != "" && (observation.AccountState != "unknown" || err == nil))
	if stale {
		if hasAccount && u.wouldSwitchAccountLocked(key, observation.AccountID, observation.AccountLabel) {
			return
		}
	} else {
		if hasAccount {
			u.observeAccountLocked(key, observation.AccountID, observation.AccountLabel, observation.AccountState)
			u.recordAccountObservedAtLocked(key, obsAt)
		}
		u.observeBillingLocked(key, observation.Billing)
	}
	if err == nil {
		u.observeWindowsLocked(key, observation.RateLimits)
		availability, resetAt, at := u.availabilityFromCapacityLocked(key, observation, observedAt)
		if availability != "" {
			u.observeAvailabilityLocked(key, availability, resetAt, at)
		}
	} else if errors.Is(err, ErrCapacityReadUnsupported) && !stale && (observation.Authenticated || isAuthenticatedAccount(observation.AccountID, observation.AccountLabel, observation.Billing)) {
		u.observeAvailabilityLocked(key, "unknown", time.Time{}, obsAt)
	}
}

func (u *ProviderUsage) observeAccountAndBilling(backend, identity, accountID, label, state string, accountKnown, authenticated bool, billing string, observedAt time.Time) {
	if u == nil || backend == "" {
		return
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	key := u.resolveKeyLocked(backend, identity)
	latest := u.latestObservedAtLocked(key)
	if !observedAt.IsZero() && !latest.IsZero() && observedAt.Before(latest) {
		return
	}
	if accountKnown || accountID != "" || strings.TrimSpace(label) != "" || state != "" {
		u.observeAccountLocked(key, accountID, label, state)
		u.recordAccountObservedAtLocked(key, observedAt)
	}
	u.observeBillingLocked(key, billing)
	if authenticated || isAuthenticatedAccount(accountID, label, billing) {
		u.observeAvailabilityLocked(key, "unknown", time.Time{}, observedAt)
	}
}

func (u *ProviderUsage) Observe(backend string, limits *telemetry.RateLimits) {
	if u == nil || limits == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	key := u.resolveKeyLocked(backend, "")
	u.observeWindowsLocked(key, limits)
	if availability, resetAt, at := u.availabilityFromRateLimitsLocked(key, limits); availability != "" {
		u.observeAvailabilityLocked(key, availability, resetAt, at)
	}
}

func (u *ProviderUsage) observeWindowsLocked(key providerUsageKey, limits *telemetry.RateLimits) {
	if limits == nil || key.backend == "" {
		return
	}
	entry := u.entryLocked(key, true)
	if entry == nil {
		return
	}
	for _, bucket := range []*telemetry.RateLimitBucket{limits.Primary, limits.Secondary} {
		if bucket == nil || !providercapacity.ValidUsageKind(bucket.WindowKind) || bucket.ObservedAt == nil || bucket.ObservedAt.IsZero() {
			continue
		}
		window := providercapacity.UsageWindow{Kind: bucket.WindowKind, ObservedAt: bucket.ObservedAt.UTC()}
		if bucket.PercentUsed != nil {
			percent := *bucket.PercentUsed
			window.PercentUsed = &percent
		}
		if bucket.ResetAt != nil && bucket.ResetAt.After(window.ObservedAt) {
			window.ResetAt = bucket.ResetAt.UTC()
		}
		windows := entry.windows
		found := false
		updated := false
		for index, prior := range windows {
			if prior.Kind != window.Kind {
				continue
			}
			found = true
			if !prior.ObservedAt.After(window.ObservedAt) {
				windows[index] = window
				updated = true
			}
			break
		}
		if !found && len(windows) < providercapacity.MaxUsageWindows {
			windows = append(windows, window)
			updated = true
		}
		entry.windows = windows
		if updated {
			if entry.windowExhausted == nil {
				entry.windowExhausted = make(map[string]bool)
			}
			entry.windowExhausted[window.Kind] = rateLimitBucketExhausted(bucket)
		}
	}
}

func (u *ProviderUsage) Windows(backend string) []providercapacity.UsageWindow {
	return u.Snapshot(backend).Windows
}

func snapshotEntry(entry *providerUsageEntry) ProviderUsageSnapshot {
	if entry == nil {
		return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
	}
	windows := slices.Clone(entry.windows)
	for i, window := range windows {
		if window.PercentUsed != nil {
			percent := *window.PercentUsed
			windows[i].PercentUsed = &percent
		}
	}
	accountState := entry.accountState
	if accountState == "" {
		if entry.accountLabel != "" {
			accountState = "signed_in"
		} else {
			accountState = "unknown"
		}
	}
	return ProviderUsageSnapshot{
		Billing:           (providercapacity.Report{Billing: entry.billing}).BillingBasis(),
		AccountLabel:      entry.accountLabel,
		AccountState:      accountState,
		AccountObserved:   entry.accountObserved,
		AccountObservedAt: entry.accountObservedAt,
		Availability:      entry.availability.availability,
		ResetAt:           entry.availability.resetAt,
		StatusObservedAt:  entry.availability.observedAt,
		Windows:           windows,
	}
}

func (u *ProviderUsage) Snapshot(backend string) ProviderUsageSnapshot {
	if u == nil || backend == "" {
		return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if entry, ok := u.entries[providerUsageKey{backend: backend}]; ok {
		return snapshotEntry(entry)
	}
	if _, soleEntry, namedCount := u.soleNamedIdentityLocked(backend); namedCount == 1 {
		return snapshotEntry(soleEntry)
	}
	return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
}

func (u *ProviderUsage) SnapshotForIdentity(backend, identity string) ProviderUsageSnapshot {
	if u == nil || backend == "" {
		return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
	}
	if identity == "" {
		return u.Snapshot(backend)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if entry, ok := u.entries[providerUsageKey{backend: backend, identity: identity}]; ok {
		return snapshotEntry(entry)
	}
	if _, _, namedCount := u.soleNamedIdentityLocked(backend); namedCount == 0 {
		if entry, ok := u.entries[providerUsageKey{backend: backend}]; ok {
			return snapshotEntry(entry)
		}
	}
	return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
}

func (u *ProviderUsage) ObserveUpdate(backend string, update AgentUpdate) {
	u.ObserveUpdateForIdentity(backend, "", update)
}

func (u *ProviderUsage) ObserveUpdateForIdentity(backend, identity string, update AgentUpdate) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	key := u.resolveKeyLocked(backend, identity)
	u.observeWindowsLocked(key, update.RateLimits)
	if availability, resetAt, at := u.availabilityFromRateLimitsLocked(key, update.RateLimits); availability != "" {
		u.observeAvailabilityLocked(key, availability, resetAt, at)
	}
	u.observeBillingLocked(key, update.Billing)
}

func (u *ProviderUsage) ObserveUsageLimitForIdentity(backend, identity string, resetAt, observedAt time.Time) {
	if u == nil || backend == "" {
		return
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	key := u.resolveKeyLocked(backend, identity)
	u.observeAvailabilityLocked(key, "exhausted", resetAt, observedAt)
}

func (u *ProviderUsage) observeAvailabilityLocked(key providerUsageKey, availability string, resetAt, observedAt time.Time) {
	if key.backend == "" || availability == "" || observedAt.IsZero() {
		return
	}
	if availability != "available" && availability != "exhausted" && availability != "unknown" {
		return
	}
	entry := u.entryLocked(key, true)
	if entry == nil {
		return
	}
	observedAt = observedAt.UTC()
	if entry.availability.availability != "" && entry.availability.observedAt.After(observedAt) {
		return
	}
	if !resetAt.IsZero() {
		resetAt = resetAt.UTC()
		if !resetAt.After(observedAt) {
			resetAt = time.Time{}
		}
	}
	entry.availability = providerAvailabilityState{
		availability: availability,
		resetAt:      resetAt,
		observedAt:   observedAt,
	}
}

func (u *ProviderUsage) availabilityFromCapacityLocked(key providerUsageKey, observation CapacityObservation, observedAt time.Time) (string, time.Time, time.Time) {
	_, _, incomingAt := availabilityFromRateLimits(observation.RateLimits)
	limitAvail, limitReset, limitObserved := u.availabilityFromRateLimitsLocked(key, observation.RateLimits)
	at := limitObserved
	if at.IsZero() && !observedAt.IsZero() {
		at = observedAt.UTC()
	}
	if at.IsZero() {
		return "", time.Time{}, time.Time{}
	}
	availability := limitAvail
	if observation.Status.Exhausted {
		availability = "exhausted"
		if limitAvail != "exhausted" {
			if !incomingAt.IsZero() {
				at = incomingAt
			} else if !observedAt.IsZero() {
				at = observedAt.UTC()
			}
		}
	} else if availability == "" {
		if (observation.AccountKnown || observation.AccountState == "unknown" || observation.AccountState == "signed_out") && !observation.Authenticated && !isAuthenticatedAccount(observation.AccountID, observation.AccountLabel, observation.Billing) {
			return "", time.Time{}, time.Time{}
		}
		availability = "unknown"
	}
	hintAt := incomingAt
	if hintAt.IsZero() && !observedAt.IsZero() {
		hintAt = observedAt.UTC()
	}
	resetAt := limitReset
	appliedHint := false
	if observation.Status.Details.ResetAt != nil && !hintAt.Before(at) && observation.Status.Details.ResetAt.After(at) {
		resetAt = observation.Status.Details.ResetAt.UTC()
		appliedHint = true
	}
	if availability != "exhausted" && !appliedHint {
		resetAt = time.Time{}
	}
	return availability, resetAt, at
}

func (u *ProviderUsage) availabilityFromRateLimitsLocked(key providerUsageKey, limits *telemetry.RateLimits) (string, time.Time, time.Time) {
	incomingAvail, incomingReset, incomingAt := availabilityFromRateLimits(limits)
	if incomingAt.IsZero() {
		return "", time.Time{}, time.Time{}
	}
	var windows []providercapacity.UsageWindow
	var exhaustedByKind map[string]bool
	if entry := u.entryLocked(key, false); entry != nil {
		windows = entry.windows
		exhaustedByKind = entry.windowExhausted
	}
	mergedAvail, mergedReset, mergedAt := availabilityFromWindows(windows, exhaustedByKind, incomingAt)
	if incomingAvail == "exhausted" && mergedAvail != "exhausted" {
		return incomingAvail, incomingReset, incomingAt
	}
	if mergedAvail != "" {
		if mergedAt.IsZero() {
			mergedAt = incomingAt
		}
		return mergedAvail, mergedReset, mergedAt
	}
	return incomingAvail, incomingReset, incomingAt
}

func rateLimitBucketExhausted(bucket *telemetry.RateLimitBucket) bool {
	if bucket == nil {
		return false
	}
	switch bucket.Status {
	case telemetry.RateLimitStatusExhausted:
		return true
	case telemetry.RateLimitStatusAvailable:
		return false
	default:
		return bucket.PercentUsed != nil && *bucket.PercentUsed >= 100
	}
}

func availabilityFromWindows(windows []providercapacity.UsageWindow, exhaustedByKind map[string]bool, at time.Time) (string, time.Time, time.Time) {
	var newestObserved time.Time
	for _, window := range windows {
		if window.ObservedAt.IsZero() {
			continue
		}
		if obs := window.ObservedAt.UTC(); obs.After(newestObserved) {
			newestObserved = obs
		}
	}
	evalAt := at.UTC()
	if newestObserved.After(evalAt) {
		evalAt = newestObserved
	}
	var hasUsage bool
	var exhausted bool
	var exhaustedReset time.Time
	var exhaustedObserved time.Time
	for _, window := range windows {
		if window.ObservedAt.IsZero() {
			continue
		}
		obs := window.ObservedAt.UTC()
		windowExhausted, hasExplicit := exhaustedByKind[window.Kind]
		if !hasExplicit && window.PercentUsed != nil {
			windowExhausted = *window.PercentUsed >= 100
		}
		if window.PercentUsed == nil && !windowExhausted {
			continue
		}
		hasUsage = true
		var resetActive bool
		if window.ResetAt.IsZero() {
			resetActive = evalAt.Sub(obs) <= ProviderAvailabilityMaxAge
		} else {
			resetActive = window.ResetAt.After(evalAt)
		}
		if windowExhausted && resetActive {
			exhausted = true
			if obs.After(exhaustedObserved) {
				exhaustedObserved = obs
			}
			if !window.ResetAt.IsZero() && window.ResetAt.After(exhaustedReset) {
				exhaustedReset = window.ResetAt.UTC()
			}
		}
	}
	if newestObserved.IsZero() || !hasUsage {
		return "", time.Time{}, time.Time{}
	}
	if exhausted {
		statusObserved := exhaustedObserved
		if statusObserved.IsZero() {
			statusObserved = newestObserved
		}
		return "exhausted", exhaustedReset, statusObserved
	}
	return "available", time.Time{}, newestObserved
}

func availabilityFromRateLimits(limits *telemetry.RateLimits) (string, time.Time, time.Time) {
	if limits == nil {
		return "", time.Time{}, time.Time{}
	}
	var newestObserved time.Time
	var hasUsage bool
	var exhausted bool
	var exhaustedReset time.Time
	for _, bucket := range []*telemetry.RateLimitBucket{limits.Primary, limits.Secondary} {
		if bucket == nil || !providercapacity.ValidUsageKind(bucket.WindowKind) || bucket.ObservedAt == nil || bucket.ObservedAt.IsZero() {
			continue
		}
		obs := bucket.ObservedAt.UTC()
		if obs.After(newestObserved) {
			newestObserved = obs
		}
		bucketExhausted := rateLimitBucketExhausted(bucket)
		if bucketExhausted {
			exhausted = true
			hasUsage = true
			if bucket.ResetAt != nil && bucket.ResetAt.After(obs) && bucket.ResetAt.After(exhaustedReset) {
				exhaustedReset = bucket.ResetAt.UTC()
			}
		} else if bucket.PercentUsed != nil {
			hasUsage = true
		}
	}
	if newestObserved.IsZero() || !hasUsage {
		return "", time.Time{}, time.Time{}
	}
	if exhausted {
		return "exhausted", exhaustedReset, newestObserved
	}
	return "available", time.Time{}, newestObserved
}

func (u *ProviderUsage) ObserveBilling(backend, billing string) {
	u.ObserveBillingForIdentity(backend, "", billing)
}

func (u *ProviderUsage) ObserveBillingForIdentity(backend, identity, billing string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeBillingLocked(u.resolveKeyLocked(backend, identity), billing)
}

func (u *ProviderUsage) observeBillingLocked(key providerUsageKey, billing string) {
	if key.backend == "" || billing == "" || !providercapacity.ValidBilling(billing) {
		return
	}
	entry := u.entryLocked(key, true)
	if entry == nil {
		return
	}
	entry.billing = billing
}

func (u *ProviderUsage) Billing(backend string) string {
	return u.Snapshot(backend).Billing
}

func (u *ProviderUsage) ObserveAccount(backend, accountID, label string) {
	u.ObserveAccountStateForIdentity(backend, "", accountID, label, "")
}

func (u *ProviderUsage) ObserveAccountState(backend, accountID, label, state string) {
	u.ObserveAccountStateForIdentity(backend, "", accountID, label, state)
}

func (u *ProviderUsage) ObserveAccountForIdentity(backend, identity, accountID, label string) {
	u.ObserveAccountStateForIdentity(backend, identity, accountID, label, "")
}

func (u *ProviderUsage) ObserveAccountStateForIdentity(backend, identity, accountID, label, state string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeAccountLocked(u.resolveKeyLocked(backend, identity), accountID, label, state)
}

func (u *ProviderUsage) observeAccountLocked(key providerUsageKey, accountID, label, state string) {
	accountID = strings.TrimSpace(accountID)
	label = strings.TrimSpace(label)
	if !providercapacity.ValidAccountLabel(label) {
		label = ""
	}
	state = strings.TrimSpace(state)
	if !providercapacity.ValidAccountState(state) {
		state = ""
	}
	if state == "" {
		if label != "" || accountID != "" {
			state = "signed_in"
		} else {
			state = "signed_out"
		}
	}
	if state == "signed_out" {
		label = ""
		accountID = ""
	}
	entry := u.entryLocked(key, true)
	if entry == nil {
		return
	}
	entry.accountObserved = true
	entry.accountState = state
	prevID := entry.accountID
	prevLabel := entry.accountLabel
	sameID := prevID != "" && accountID != "" && prevID == accountID
	sameLabel := prevLabel != "" && label != "" && prevLabel == label
	sameKnownAccount := state == "signed_in" &&
		(sameID || sameLabel) &&
		(prevID == "" || accountID == "" || prevID == accountID) &&
		(prevLabel == "" || label == "" || prevLabel == label)
	if !sameKnownAccount {
		entry.windows = nil
		entry.windowExhausted = nil
		entry.availability = providerAvailabilityState{}
	}
	if label == "" {
		entry.accountLabel = ""
		if accountID == "" {
			entry.accountID = ""
		}
	} else {
		entry.accountLabel = label
	}
	if accountID != "" {
		entry.accountID = accountID
	}
}

func (u *ProviderUsage) ObserveAccountLabel(backend, label string) {
	u.ObserveAccount(backend, "", label)
}

func (u *ProviderUsage) AccountLabel(backend string) string {
	return u.Snapshot(backend).AccountLabel
}
