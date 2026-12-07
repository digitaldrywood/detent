package runner

import (
	"context"
	"errors"
	"log/slog"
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

var ErrInvalidModelCatalog = errors.New("provider model catalog invalid")

type ProviderUsage struct {
	mu                sync.Mutex
	windows           map[string][]providercapacity.UsageWindow
	availability      map[string]providerAvailabilityState
	modelCatalogs     map[modelCatalogKey]providerModelCatalog
	billing           map[string]string
	accountLabels     map[string]string
	accountIDs        map[string]string
	accountObserved   map[string]bool
	accountObservedAt map[string]time.Time
	capacityMu        sync.Mutex
	capacity          map[capacityReadKey]*capacityRead
	capacityAccounts  map[capacityReadKey]capacityReadKey
	accountReads      map[capacityReadKey]*accountRead
	asyncWG           sync.WaitGroup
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
	hasCatalog bool
	errClass   string
}

type ProviderUsageSnapshot struct {
	Billing          string
	AccountLabel     string
	AccountObserved  bool
	Availability     string
	ResetAt          time.Time
	StatusObservedAt time.Time
	Windows          []providercapacity.UsageWindow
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
	waiters     []string
}

type accountRead struct {
	done    chan struct{}
	at      time.Time
	info    AgentAccountInfo
	err     error
	waiters []string
}

func (u *ProviderUsage) RefreshCapacity(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) (CapacityObservation, error) {
	reader, ok := backend.(AgentCapacityReader)
	if cfg.Disabled {
		return CapacityObservation{}, nil
	}
	if !ok {
		return CapacityObservation{}, ErrCapacityReadUnsupported
	}
	provider := configuredCapacityScope(agentselect.RouteSelection{BackendID: cfg.ID}, cfg, agentidentity.Identity{}).Provider
	if cfg.Kind == config.AgentBackendCodex && provider != "" && provider != "openai" {
		return CapacityObservation{}, ErrCapacityReadUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	account := strings.TrimSpace(reader.CapacityAccount())
	if u == nil || account == "" {
		observation, err := reader.ReadCapacity(ctx)
		u.observeCapacity(cfg.ID, observation, now, err)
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
		u.observeCapacity(cfg.ID, read.observation, read.at, read.err)
		return read.observation, read.err
	}
	read = &capacityRead{done: make(chan struct{}), at: now, waiters: []string{cfg.ID}}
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
	for _, id := range waiters {
		u.observeCapacity(id, read.observation, read.at, read.err)
	}
	return read.observation, read.err
}

func (u *ProviderUsage) RefreshCapacityAsync(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) bool {
	if u == nil || cfg.Disabled || backend == nil {
		return false
	}
	reader, ok := backend.(AgentCapacityReader)
	if !ok {
		return false
	}
	provider := configuredCapacityScope(agentselect.RouteSelection{BackendID: cfg.ID}, cfg, agentidentity.Identity{}).Provider
	if cfg.Kind == config.AgentBackendCodex && provider != "" && provider != "openai" {
		return false
	}
	if provider == "" && cfg.Kind == config.AgentBackendCodex {
		provider = "openai"
	}
	account := strings.TrimSpace(reader.CapacityAccount())
	if account == "" {
		account = "backend:" + cfg.ID
	}
	owner := capacityReadKey{backendKind: cfg.Kind, provider: provider, account: "profile:" + account}
	key := owner
	u.capacityMu.Lock()
	if err := ctx.Err(); err != nil {
		u.capacityMu.Unlock()
		return false
	}
	if resolved, ok := u.capacityAccounts[owner]; ok {
		key = resolved
	}
	if read := u.capacity[key]; read != nil {
		select {
		case <-read.done:
			if now.Before(read.at.Add(time.Minute)) {
				obs, readErr := read.observation, read.err
				u.capacityMu.Unlock()
				u.observeCapacity(cfg.ID, obs, read.at, readErr)
				return false
			}
		default:
			if !slices.Contains(read.waiters, cfg.ID) {
				read.waiters = append(read.waiters, cfg.ID)
			}
			u.capacityMu.Unlock()
			return false
		}
	}
	read := &capacityRead{done: make(chan struct{}), at: now, waiters: []string{cfg.ID}}
	if u.capacity == nil {
		u.capacity = make(map[capacityReadKey]*capacityRead)
	}
	u.capacity[key] = read
	u.asyncWG.Add(1)
	u.capacityMu.Unlock()
	go func() {
		defer u.asyncWG.Done()
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		observation, err := reader.ReadCapacity(readCtx)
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
		for _, id := range waiters {
			u.observeCapacity(id, observation, now, err)
		}
		if err != nil && !errors.Is(err, ErrCapacityReadUnsupported) && ctx.Err() == nil {
			slog.Warn("provider capacity refresh failed", "backend", cfg.ID, "error", SafeProviderErrorClass(err))
		}
	}()
	return true
}

func (u *ProviderUsage) PollProvider(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) error {
	if u == nil || cfg.Disabled || backend == nil {
		return nil
	}
	var catalogErr error
	if catalogProvider, ok := backend.(AgentModelCatalogProvider); ok {
		identity := config.ProviderIdentity(cfg)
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
	u.observeAccountAndBilling(cfg.ID, "", info.AccountLabel, info.AccountKnown, info.Billing, now)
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
	if _, exists := u.modelCatalogs[key]; !exists && len(u.modelCatalogs) >= 64 {
		return nil
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	u.modelCatalogs[key] = providerModelCatalog{
		models:     slices.Clone(models),
		observedAt: observedAt,
		hasCatalog: true,
	}
	return nil
}

func (u *ProviderUsage) ObserveModelCatalogError(backend, identity string, err error, observedAt time.Time) {
	if u == nil || backend == "" || err == nil {
		return
	}
	errClass := SafeProviderErrorClass(err)
	if errClass == "" {
		errClass = "provider_error"
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.modelCatalogs == nil {
		u.modelCatalogs = make(map[modelCatalogKey]providerModelCatalog)
	}
	key := modelCatalogKey{backend: backend, identity: identity}
	entry, exists := u.modelCatalogs[key]
	if !exists && len(u.modelCatalogs) >= 64 {
		return
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	entry.errClass = errClass
	if !entry.hasCatalog {
		entry.observedAt = observedAt
	}
	u.modelCatalogs[key] = entry
}

func (u *ProviderUsage) ModelCatalog(backend, identity string) ([]AgentModel, bool) {
	models, ok, _ := u.ModelCatalogStatus(backend, identity)
	return models, ok
}

func (u *ProviderUsage) ModelCatalogStatus(backend, identity string) ([]AgentModel, bool, string) {
	if u == nil || backend == "" {
		return nil, false, ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	entry, ok := u.modelCatalogs[modelCatalogKey{backend: backend, identity: identity}]
	if !ok {
		return nil, false, ""
	}
	if !entry.hasCatalog {
		return nil, false, entry.errClass
	}
	return slices.Clone(entry.models), true, entry.errClass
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

func (u *ProviderUsage) RefreshProviderAsync(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) bool {
	if u == nil || cfg.Disabled || backend == nil {
		return false
	}
	if supportsCapacityRead(cfg, backend) {
		return u.RefreshCapacityAsync(ctx, cfg, backend, now)
	}
	return u.RefreshAccountAsync(ctx, cfg, backend, now)
}

func (u *ProviderUsage) RefreshAccountAsync(ctx context.Context, cfg config.AgentBackend, backend AgentBackend, now time.Time) bool {
	if u == nil || cfg.Disabled || backend == nil {
		return false
	}
	accountProvider, hasAccount := backend.(AgentAccountProvider)
	billingProvider, hasBilling := backend.(AgentBillingProvider)
	if !hasAccount && !hasBilling {
		return false
	}
	provider := configuredCapacityScope(agentselect.RouteSelection{BackendID: cfg.ID}, cfg, agentidentity.Identity{}).Provider
	key := capacityReadKey{backendKind: cfg.Kind, provider: provider, account: "backend:" + cfg.ID}
	u.capacityMu.Lock()
	if err := ctx.Err(); err != nil {
		u.capacityMu.Unlock()
		return false
	}
	if read := u.accountReads[key]; read != nil {
		select {
		case <-read.done:
			if now.Before(read.at.Add(time.Minute)) {
				info, readErr := read.info, read.err
				u.capacityMu.Unlock()
				if readErr == nil {
					u.observeAccountAndBilling(cfg.ID, "", info.AccountLabel, info.AccountKnown, info.Billing, read.at)
				}
				return false
			}
		default:
			if !slices.Contains(read.waiters, cfg.ID) {
				read.waiters = append(read.waiters, cfg.ID)
			}
			u.capacityMu.Unlock()
			return false
		}
	}
	read := &accountRead{done: make(chan struct{}), at: now, waiters: []string{cfg.ID}}
	if u.accountReads == nil {
		u.accountReads = make(map[capacityReadKey]*accountRead)
	}
	u.accountReads[key] = read
	u.asyncWG.Add(1)
	u.capacityMu.Unlock()
	go func() {
		defer u.asyncWG.Done()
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
		u.capacityMu.Lock()
		read.info, read.err = info, err
		waiters := slices.Clone(read.waiters)
		close(read.done)
		u.capacityMu.Unlock()
		if err == nil {
			for _, id := range waiters {
				u.observeAccountAndBilling(id, "", info.AccountLabel, info.AccountKnown, info.Billing, now)
			}
		} else if ctx.Err() == nil {
			slog.Warn("provider account refresh failed", "backend", cfg.ID, "error", SafeProviderErrorClass(err))
		}
	}()
	return true
}

func (u *ProviderUsage) Wait() {
	if u == nil {
		return
	}
	u.asyncWG.Wait()
}

func (u *ProviderUsage) latestObservedAtLocked(backend string) time.Time {
	var latest time.Time
	if avail, ok := u.availability[backend]; ok && avail.observedAt.After(latest) {
		latest = avail.observedAt
	}
	for _, window := range u.windows[backend] {
		if window.ObservedAt.After(latest) {
			latest = window.ObservedAt
		}
	}
	if at, ok := u.accountObservedAt[backend]; ok && at.After(latest) {
		latest = at
	}
	return latest
}

func (u *ProviderUsage) recordAccountObservedAtLocked(backend string, at time.Time) {
	if backend == "" || at.IsZero() {
		return
	}
	at = at.UTC()
	if u.accountObservedAt == nil {
		u.accountObservedAt = make(map[string]time.Time)
	}
	if prev, exists := u.accountObservedAt[backend]; exists {
		if at.After(prev) {
			u.accountObservedAt[backend] = at
		}
		return
	}
	if len(u.accountObservedAt) < 32 {
		u.accountObservedAt[backend] = at
	}
}

func (u *ProviderUsage) wouldSwitchAccountLocked(backend, accountID, label string) bool {
	accountID = strings.TrimSpace(accountID)
	label = strings.TrimSpace(label)
	if !providercapacity.ValidAccountLabel(label) {
		label = ""
	}
	prevID := u.accountIDs[backend]
	prevLabel := u.accountLabels[backend]
	return (prevID != "" && accountID != "" && prevID != accountID) ||
		(prevLabel != "" && label != prevLabel) ||
		(accountID == "" && label == "")
}

func (u *ProviderUsage) observeCapacity(backend string, observation CapacityObservation, observedAt time.Time, err error) {
	if u == nil || backend == "" {
		return
	}
	if err != nil && !errors.Is(err, ErrCapacityReadUnsupported) {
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
	latest := u.latestObservedAtLocked(backend)
	stale := !obsAt.IsZero() && !latest.IsZero() && obsAt.Before(latest)
	hasAccount := observation.AccountKnown || observation.AccountID != "" || strings.TrimSpace(observation.AccountLabel) != ""
	if stale {
		if hasAccount && u.wouldSwitchAccountLocked(backend, observation.AccountID, observation.AccountLabel) {
			return
		}
	} else {
		if hasAccount {
			u.observeAccountLocked(backend, observation.AccountID, observation.AccountLabel)
			u.recordAccountObservedAtLocked(backend, obsAt)
		}
		u.observeBillingLocked(backend, observation.Billing)
	}
	if err == nil {
		u.observeWindowsLocked(backend, observation.RateLimits)
		availability, resetAt, at := u.availabilityFromCapacityLocked(backend, observation, observedAt)
		if availability != "" {
			u.observeAvailabilityLocked(backend, availability, resetAt, at)
		}
	}
}

func (u *ProviderUsage) observeAccountAndBilling(backend, accountID, label string, accountKnown bool, billing string, observedAt time.Time) {
	if u == nil || backend == "" {
		return
	}
	if !observedAt.IsZero() {
		observedAt = observedAt.UTC()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	latest := u.latestObservedAtLocked(backend)
	if !observedAt.IsZero() && !latest.IsZero() && observedAt.Before(latest) {
		return
	}
	if accountKnown || accountID != "" || strings.TrimSpace(label) != "" {
		u.observeAccountLocked(backend, accountID, label)
		u.recordAccountObservedAtLocked(backend, observedAt)
	}
	u.observeBillingLocked(backend, billing)
}

func (u *ProviderUsage) Observe(backend string, limits *telemetry.RateLimits) {
	if u == nil || limits == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeWindowsLocked(backend, limits)
	if availability, resetAt, at := u.availabilityFromRateLimitsLocked(backend, limits); availability != "" {
		u.observeAvailabilityLocked(backend, availability, resetAt, at)
	}
}

func (u *ProviderUsage) observeWindowsLocked(backend string, limits *telemetry.RateLimits) {
	if limits == nil || backend == "" {
		return
	}
	if u.windows == nil {
		u.windows = make(map[string][]providercapacity.UsageWindow)
	}
	if _, exists := u.windows[backend]; !exists && len(u.windows) >= 32 {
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
		windows := u.windows[backend]
		found := false
		for index, prior := range windows {
			if prior.Kind != window.Kind {
				continue
			}
			found = true
			if !prior.ObservedAt.After(window.ObservedAt) {
				windows[index] = window
			}
			break
		}
		if !found && len(windows) < providercapacity.MaxUsageWindows {
			windows = append(windows, window)
		}
		u.windows[backend] = windows
	}
}

func (u *ProviderUsage) Windows(backend string) []providercapacity.UsageWindow {
	return u.Snapshot(backend).Windows
}

func (u *ProviderUsage) Snapshot(backend string) ProviderUsageSnapshot {
	if u == nil {
		return ProviderUsageSnapshot{Billing: "unknown"}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	windows := slices.Clone(u.windows[backend])
	for i, window := range windows {
		if window.PercentUsed != nil {
			percent := *window.PercentUsed
			windows[i].PercentUsed = &percent
		}
	}
	avail := u.availability[backend]
	return ProviderUsageSnapshot{
		Billing:          (providercapacity.Report{Billing: u.billing[backend]}).BillingBasis(),
		AccountLabel:     u.accountLabels[backend],
		AccountObserved:  u.accountObserved[backend],
		Availability:     avail.availability,
		ResetAt:          avail.resetAt,
		StatusObservedAt: avail.observedAt,
		Windows:          windows,
	}
}

func (u *ProviderUsage) ObserveUpdate(backend string, update AgentUpdate) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeWindowsLocked(backend, update.RateLimits)
	if availability, resetAt, at := u.availabilityFromRateLimitsLocked(backend, update.RateLimits); availability != "" {
		u.observeAvailabilityLocked(backend, availability, resetAt, at)
	}
	u.observeBillingLocked(backend, update.Billing)
}

func (u *ProviderUsage) observeAvailabilityLocked(backend, availability string, resetAt, observedAt time.Time) {
	if backend == "" || availability == "" || observedAt.IsZero() {
		return
	}
	if availability != "available" && availability != "exhausted" && availability != "unknown" {
		return
	}
	if u.availability == nil {
		u.availability = make(map[string]providerAvailabilityState)
	}
	prior, exists := u.availability[backend]
	if !exists && len(u.availability) >= 32 {
		return
	}
	observedAt = observedAt.UTC()
	if exists && prior.observedAt.After(observedAt) {
		return
	}
	if !resetAt.IsZero() {
		resetAt = resetAt.UTC()
		if !resetAt.After(observedAt) {
			resetAt = time.Time{}
		}
	}
	u.availability[backend] = providerAvailabilityState{
		availability: availability,
		resetAt:      resetAt,
		observedAt:   observedAt,
	}
}

func (u *ProviderUsage) availabilityFromCapacityLocked(backend string, observation CapacityObservation, observedAt time.Time) (string, time.Time, time.Time) {
	limitAvail, limitReset, limitObserved := u.availabilityFromRateLimitsLocked(backend, observation.RateLimits)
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
	} else if availability == "" {
		availability = "unknown"
	}
	resetAt := limitReset
	if observation.Status.Details.ResetAt != nil && observation.Status.Details.ResetAt.After(at) {
		resetAt = observation.Status.Details.ResetAt.UTC()
	}
	if availability != "exhausted" && observation.Status.Details.ResetAt == nil {
		resetAt = time.Time{}
	}
	return availability, resetAt, at
}

func (u *ProviderUsage) availabilityFromRateLimitsLocked(backend string, limits *telemetry.RateLimits) (string, time.Time, time.Time) {
	incomingAvail, incomingReset, incomingAt := availabilityFromRateLimits(limits)
	if incomingAt.IsZero() {
		return "", time.Time{}, time.Time{}
	}
	mergedAvail, mergedReset, _ := availabilityFromWindows(u.windows[backend], incomingAt)
	if incomingAvail == "exhausted" && mergedAvail != "exhausted" {
		return incomingAvail, incomingReset, incomingAt
	}
	if mergedAvail != "" {
		return mergedAvail, mergedReset, incomingAt
	}
	return incomingAvail, incomingReset, incomingAt
}

func availabilityFromWindows(windows []providercapacity.UsageWindow, at time.Time) (string, time.Time, time.Time) {
	var newestObserved time.Time
	var hasUsage bool
	var exhausted bool
	var exhaustedReset time.Time
	var fallbackReset time.Time
	for _, window := range windows {
		if window.ObservedAt.IsZero() {
			continue
		}
		obs := window.ObservedAt.UTC()
		if obs.After(newestObserved) {
			newestObserved = obs
		}
		if window.PercentUsed == nil {
			continue
		}
		hasUsage = true
		resetActive := window.ResetAt.IsZero() || window.ResetAt.After(at)
		if *window.PercentUsed >= 100 && resetActive {
			exhausted = true
			if !window.ResetAt.IsZero() && window.ResetAt.After(exhaustedReset) {
				exhaustedReset = window.ResetAt.UTC()
			}
		}
		if !window.ResetAt.IsZero() && window.ResetAt.After(at) && window.ResetAt.After(fallbackReset) {
			fallbackReset = window.ResetAt.UTC()
		}
	}
	if newestObserved.IsZero() || !hasUsage {
		return "", time.Time{}, time.Time{}
	}
	if exhausted {
		resetAt := exhaustedReset
		if resetAt.IsZero() {
			resetAt = fallbackReset
		}
		return "exhausted", resetAt, newestObserved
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
	var fallbackReset time.Time
	for _, bucket := range []*telemetry.RateLimitBucket{limits.Primary, limits.Secondary} {
		if bucket == nil || !providercapacity.ValidUsageKind(bucket.WindowKind) || bucket.ObservedAt == nil || bucket.ObservedAt.IsZero() {
			continue
		}
		obs := bucket.ObservedAt.UTC()
		if obs.After(newestObserved) {
			newestObserved = obs
		}
		bucketExhausted := bucket.Status == telemetry.RateLimitStatusExhausted || (bucket.PercentUsed != nil && *bucket.PercentUsed >= 100)
		if bucketExhausted {
			exhausted = true
			hasUsage = true
			if bucket.ResetAt != nil && bucket.ResetAt.After(obs) && bucket.ResetAt.After(exhaustedReset) {
				exhaustedReset = bucket.ResetAt.UTC()
			}
		} else if bucket.PercentUsed != nil {
			hasUsage = true
		}
		if bucket.ResetAt != nil && bucket.ResetAt.After(obs) && bucket.ResetAt.After(fallbackReset) {
			fallbackReset = bucket.ResetAt.UTC()
		}
	}
	if newestObserved.IsZero() || !hasUsage {
		return "", time.Time{}, time.Time{}
	}
	if exhausted {
		resetAt := exhaustedReset
		if resetAt.IsZero() {
			resetAt = fallbackReset
		}
		return "exhausted", resetAt, newestObserved
	}
	return "available", time.Time{}, newestObserved
}

func (u *ProviderUsage) ObserveBilling(backend, billing string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeBillingLocked(backend, billing)
}

func (u *ProviderUsage) observeBillingLocked(backend, billing string) {
	if backend == "" || billing == "" || !providercapacity.ValidBilling(billing) {
		return
	}
	if u.billing == nil {
		u.billing = make(map[string]string)
	}
	if _, exists := u.billing[backend]; !exists && len(u.billing) >= 32 {
		return
	}
	u.billing[backend] = billing
}

func (u *ProviderUsage) Billing(backend string) string {
	return u.Snapshot(backend).Billing
}

func (u *ProviderUsage) ObserveAccount(backend, accountID, label string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeAccountLocked(backend, accountID, label)
}

func (u *ProviderUsage) observeAccountLocked(backend, accountID, label string) {
	accountID = strings.TrimSpace(accountID)
	label = strings.TrimSpace(label)
	if !providercapacity.ValidAccountLabel(label) {
		label = ""
	}
	if u.accountObserved == nil {
		u.accountObserved = make(map[string]bool)
	}
	if _, exists := u.accountObserved[backend]; exists || len(u.accountObserved) < 32 {
		u.accountObserved[backend] = true
	}
	prevID := u.accountIDs[backend]
	prevLabel := u.accountLabels[backend]
	switched := (prevID != "" && accountID != "" && prevID != accountID) ||
		(prevLabel != "" && label != prevLabel) ||
		(accountID == "" && label == "")
	if switched {
		delete(u.windows, backend)
		delete(u.availability, backend)
	}
	if label == "" {
		delete(u.accountLabels, backend)
		if accountID == "" {
			delete(u.accountIDs, backend)
		}
	} else {
		if u.accountLabels == nil {
			u.accountLabels = make(map[string]string)
		}
		if _, exists := u.accountLabels[backend]; exists || len(u.accountLabels) < 32 {
			u.accountLabels[backend] = label
		}
	}
	if accountID != "" {
		if u.accountIDs == nil {
			u.accountIDs = make(map[string]string)
		}
		if _, exists := u.accountIDs[backend]; exists || len(u.accountIDs) < 32 {
			u.accountIDs[backend] = accountID
		}
	}
}

func (u *ProviderUsage) ObserveAccountLabel(backend, label string) {
	u.ObserveAccount(backend, "", label)
}

func (u *ProviderUsage) AccountLabel(backend string) string {
	if u == nil {
		return ""
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.accountLabels[backend]
}
