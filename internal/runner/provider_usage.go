package runner

import (
	"context"
	"errors"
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

type ProviderUsage struct {
	mu               sync.Mutex
	windows          map[string][]providercapacity.UsageWindow
	billing          map[string]string
	accountLabels    map[string]string
	accountStates    map[string]string
	accountIDs       map[string]string
	accountObserved  map[string]bool
	capacityMu       sync.Mutex
	capacity         map[capacityReadKey]*capacityRead
	capacityAccounts map[capacityReadKey]capacityReadKey
	accountReads     map[capacityReadKey]*accountRead
	asyncWG          sync.WaitGroup
}

type ProviderUsageSnapshot struct {
	Billing         string
	AccountLabel    string
	AccountState    string
	AccountObserved bool
	Windows         []providercapacity.UsageWindow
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
	account := reader.CapacityAccount()
	if strings.TrimSpace(account) == "" {
		account = ""
	}
	if u == nil || account == "" {
		observation, err := reader.ReadCapacity(ctx)
		u.observeCapacity(cfg.ID, observation, err)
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
		u.observeCapacity(cfg.ID, read.observation, read.err)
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
		u.observeCapacity(id, read.observation, read.err)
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
	account := reader.CapacityAccount()
	if strings.TrimSpace(account) == "" {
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
				u.observeCapacity(cfg.ID, obs, readErr)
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
			u.observeCapacity(id, observation, err)
		}
	}()
	return true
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
					u.observeAccountAndBilling(cfg.ID, "", info.AccountLabel, info.AccountState, info.AccountKnown, info.Billing)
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
				u.observeAccountAndBilling(id, "", info.AccountLabel, info.AccountState, info.AccountKnown, info.Billing)
			}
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

func (u *ProviderUsage) observeCapacity(backend string, observation CapacityObservation, err error) {
	if u == nil || backend == "" {
		return
	}
	if err != nil && !errors.Is(err, ErrCapacityReadUnsupported) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if observation.AccountKnown || observation.AccountID != "" || strings.TrimSpace(observation.AccountLabel) != "" ||
		(observation.AccountState != "" && (observation.AccountState != "unknown" || err == nil)) {
		u.observeAccountLocked(backend, observation.AccountID, observation.AccountLabel, observation.AccountState)
	}
	u.observeBillingLocked(backend, observation.Billing)
	if err == nil {
		u.observeWindowsLocked(backend, observation.RateLimits)
	}
}

func (u *ProviderUsage) observeAccountAndBilling(backend, accountID, label, state string, accountKnown bool, billing string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if accountKnown || accountID != "" || strings.TrimSpace(label) != "" || state != "" {
		u.observeAccountLocked(backend, accountID, label, state)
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
		return ProviderUsageSnapshot{Billing: "unknown", AccountState: "unknown"}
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
	accountState := u.accountStates[backend]
	if accountState == "" {
		if u.accountLabels[backend] != "" {
			accountState = "signed_in"
		} else {
			accountState = "unknown"
		}
	}
	return ProviderUsageSnapshot{
		Billing:         (providercapacity.Report{Billing: u.billing[backend]}).BillingBasis(),
		AccountLabel:    u.accountLabels[backend],
		AccountState:    accountState,
		AccountObserved: u.accountObserved[backend],
		Windows:         windows,
	}
}

func (u *ProviderUsage) ObserveUpdate(backend string, update AgentUpdate) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeWindowsLocked(backend, update.RateLimits)
	u.observeBillingLocked(backend, update.Billing)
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
	u.ObserveAccountState(backend, accountID, label, "")
}

func (u *ProviderUsage) ObserveAccountState(backend, accountID, label, state string) {
	if u == nil || backend == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.observeAccountLocked(backend, accountID, label, state)
}

func (u *ProviderUsage) observeAccountLocked(backend, accountID, label, state string) {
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
	if u.accountObserved == nil {
		u.accountObserved = make(map[string]bool)
	}
	if _, exists := u.accountObserved[backend]; exists || len(u.accountObserved) < 32 {
		u.accountObserved[backend] = true
	}
	if u.accountStates == nil {
		u.accountStates = make(map[string]string)
	}
	if _, exists := u.accountStates[backend]; exists || len(u.accountStates) < 32 {
		u.accountStates[backend] = state
	}
	prevID := u.accountIDs[backend]
	prevLabel := u.accountLabels[backend]
	sameID := prevID != "" && accountID != "" && prevID == accountID
	sameLabel := prevLabel != "" && label != "" && prevLabel == label
	sameKnownAccount := state == "signed_in" &&
		(sameID || sameLabel) &&
		(prevID == "" || accountID == "" || prevID == accountID) &&
		(prevLabel == "" || label == "" || prevLabel == label)
	if !sameKnownAccount {
		delete(u.windows, backend)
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
