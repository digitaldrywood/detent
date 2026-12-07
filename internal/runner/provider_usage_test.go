package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestProviderUsageCoalescesCapacityReads(t *testing.T) {
	t.Parallel()
	for _, resolved := range []bool{false, true} {
		t.Run(map[bool]string{false: "concurrent profile", true: "concurrent resolved account"}[resolved], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				usage := &ProviderUsage{}
				cfg := config.CodexAgentBackend(config.Codex{Command: "codex app-server"})
				now := time.Now()
				backend := capacityReadBackend{account: "profile-one", read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{AccountID: "account-one", Status: CapacityStatus{Available: true}}, nil
				}}
				alias := backend
				if resolved {
					alias.account = "profile-alias"
					for _, owner := range []capacityReadBackend{backend, alias} {
						if _, err := usage.RefreshCapacity(t.Context(), cfg, owner, now); err != nil {
							t.Fatal(err)
						}
					}
					now = now.Add(time.Minute)
				}
				started := make(chan struct{})
				release := make(chan struct{})
				var calls atomic.Int32
				backend.read = func(ctx context.Context) (CapacityObservation, error) {
					if calls.Add(1) == 1 {
						close(started)
					}
					select {
					case <-release:
						return CapacityObservation{AccountID: "account-one", Status: CapacityStatus{Available: true}}, nil
					case <-ctx.Done():
						return CapacityObservation{}, ctx.Err()
					}
				}
				alias.read = backend.read
				type result struct {
					observation CapacityObservation
					err         error
				}
				first := make(chan result, 1)
				go func() {
					observation, err := usage.RefreshCapacity(t.Context(), cfg, backend, now)
					first <- result{observation, err}
				}()
				<-started
				second := make(chan result, 1)
				go func() {
					observation, err := usage.RefreshCapacity(t.Context(), cfg, alias, now)
					second <- result{observation, err}
				}()
				synctest.Wait()
				other := capacityReadBackend{account: "profile-two", read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{AccountID: "account-two", Status: CapacityStatus{Exhausted: true}}, nil
				}}
				if got, err := usage.RefreshCapacity(t.Context(), cfg, other, now); err != nil || !got.Status.Exhausted || got.AccountID != "account-two" {
					t.Fatalf("unrelated account blocked or reused evidence: %#v, %v", got, err)
				}
				canceled, cancel := context.WithCancel(t.Context())
				waiting := make(chan error, 1)
				go func() { _, err := usage.RefreshCapacity(canceled, cfg, alias, now); waiting <- err }()
				synctest.Wait()
				cancel()
				if err := <-waiting; !errors.Is(err, context.Canceled) {
					t.Fatalf("waiting cancellation = %v", err)
				}
				close(release)
				for _, finished := range []result{<-first, <-second} {
					if finished.err != nil || !finished.observation.Status.Available || finished.observation.AccountID != "account-one" {
						t.Fatalf("shared read = %#v", finished)
					}
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("concurrent reads = %d, want 1", got)
				}
			})
		})
	}
	t.Run("unsupported backend", func(t *testing.T) {
		for _, kind := range []string{config.AgentBackendClaudeCode, config.AgentBackendPiAgent} {
			cfg := config.AgentBackend{ID: kind, Kind: kind}
			if _, err := (&ProviderUsage{}).RefreshCapacity(t.Context(), cfg, nil, time.Now()); !errors.Is(err, ErrCapacityReadUnsupported) {
				t.Fatalf("%s unsupported read = %v", kind, err)
			}
		}
	})
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "unknown after failure"}[failed], func(t *testing.T) {
			now := time.Date(2026, 10, 15, 20, 0, 0, 0, time.UTC)
			usage := &ProviderUsage{}
			calls := 0
			accountID := "account-one"
			backend := capacityReadBackend{account: "profile-one", read: func(ctx context.Context) (CapacityObservation, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("status read has no deadline")
				}
				calls++
				if failed {
					return CapacityObservation{}, errors.New("unavailable")
				}
				return CapacityObservation{AccountID: accountID, Status: CapacityStatus{Available: true}}, nil
			}}
			cfg := config.CodexAgentBackend(config.Codex{Command: "codex app-server"})
			for index, variant := range []config.Codex{
				{Command: "codex app-server", ReadTimeoutMS: 1000, ThreadSandbox: "read-only", ApprovalPolicy: config.StringOrMap{IsString: true, String: "never"}},
				{Command: "codex app-server", ReadTimeoutMS: 9000, ThreadSandbox: "workspace-write", ApprovalPolicy: config.StringOrMap{IsString: true, String: "on-request"}},
				{Command: "codex app-server", ReadTimeoutMS: 5000},
			} {
				cfg = config.CodexAgentBackend(variant)
				cfg.ID = "backend-" + strconv.Itoa(index)
				got, err := usage.RefreshCapacity(t.Context(), cfg, backend, now)
				if (err != nil) != failed || got.Status.Available == failed {
					t.Fatalf("read=%#v, %v", got, err)
				}
			}
			if calls != 1 {
				t.Fatalf("coalesced reads=%d", calls)
			}
			other := backend
			other.account = "profile-two"
			accountID = "account-two"
			if _, err := usage.RefreshCapacity(t.Context(), cfg, other, now); (err != nil) != failed {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Fatal("separate account reused capacity evidence")
			}
			accountID = "account-one"
			if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(time.Minute)); (err != nil) != failed {
				t.Fatal(err)
			}
			if calls != 3 {
				t.Fatal("capacity was not refreshed")
			}
			for _, provider := range []string{"local_ollama", "anthropic"} {
				cfg.Provider = provider
				if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now); !errors.Is(err, ErrCapacityReadUnsupported) {
					t.Fatalf("%s unsupported quota read = %v", provider, err)
				}
				if calls != 3 {
					t.Fatalf("%s backend read ChatGPT quota", provider)
				}
			}
			if !failed {
				cfg.Provider = "openai"
				alias := backend
				alias.account = "profile-alias"
				if got, err := usage.RefreshCapacity(t.Context(), cfg, alias, now.Add(time.Minute)); err != nil || got.AccountID != "account-one" {
					t.Fatalf("account discovery = %#v, %v", got, err)
				}
				if calls != 4 {
					t.Fatalf("account discovery reads = %d", calls)
				}
				for _, owner := range []capacityReadBackend{alias, backend} {
					if _, err := usage.RefreshCapacity(t.Context(), cfg, owner, now.Add(2*time.Minute)); err != nil {
						t.Fatal(err)
					}
				}
				if calls != 5 {
					t.Fatalf("resolved account was polled separately across profiles: %d", calls)
				}
				unresolved := backend
				unresolved.account = ""
				for _, id := range []string{"account-one", "account-two"} {
					accountID = id
					if got, err := usage.RefreshCapacity(t.Context(), cfg, unresolved, now.Add(2*time.Minute)); err != nil || got.AccountID != id {
						t.Fatalf("unresolved ownership reused another account: %#v, %v", got, err)
					}
				}
				if calls != 7 {
					t.Fatalf("unresolved owners shared capacity: %d", calls)
				}
			}
		})
	}
}

type capacityReadBackend struct {
	AgentBackend
	account string
	read    func(context.Context) (CapacityObservation, error)
}

func (b capacityReadBackend) CapacityAccount() string { return b.account }

func (b capacityReadBackend) ReadCapacity(ctx context.Context) (CapacityObservation, error) {
	return b.read(ctx)
}

func TestProviderUsageRetainsWindowObservations(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	usage := &ProviderUsage{}
	percent := 85.0
	for _, backend := range []string{"claude", "codex"} {
		usage.Observe(backend, &telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now}})
	}
	old := now.Add(-time.Hour)
	usage.Observe("claude", &telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", ObservedAt: &old}})
	usage.Observe("claude", &telemetry.RateLimits{Secondary: &telemetry.RateLimitBucket{WindowKind: "weekly", ObservedAt: &old}})
	percent = 10
	for _, backend := range []string{"claude", "codex"} {
		windows := usage.Windows(backend)
		if len(windows) == 0 || windows[0].PercentUsed == nil || *windows[0].PercentUsed != 85 || !windows[0].ObservedAt.Equal(now) {
			t.Fatalf("%s windows = %+v", backend, windows)
		}
		*windows[0].PercentUsed = 0
		cached := usage.Windows(backend)
		if len(cached) == 0 || cached[0].PercentUsed == nil || *cached[0].PercentUsed != 85 {
			t.Fatal("reader mutated cached usage")
		}
	}
	windows := usage.Windows("claude")
	if len(windows) != 2 || windows[1].PercentUsed != nil || !windows[1].ObservedAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("stale unknown window was lost or refreshed: %+v", windows)
	}
	if now.Sub(windows[1].ObservedAt) <= providercapacity.MaxAge || len(usage.Windows("unknown")) != 0 {
		t.Fatal("observation age or backend isolation changed")
	}
}

func TestWorkerUsageCallbackObservesProviderWindows(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	percent := 72.0
	update := UsageUpdate{RuntimeIdentity: agentidentity.Identity{BackendID: "codex"}, RateLimits: &telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{WindowKind: "weekly", PercentUsed: &percent, ObservedAt: &now}}}
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		forward bool
	}{
		{name: "forwarded to the run", forward: true},
		{name: "run does not consume usage"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := &Runner{providerUsage: &ProviderUsage{}}
			var forwarded int
			request := RunRequest{}
			if test.forward {
				request.OnUsageUpdate = func(UsageUpdate) error { forwarded++; return nil }
			}
			if _, err := r.SSHCallbackHandler(request)(t.Context(), "usage", []json.RawMessage{raw}); err != nil {
				t.Fatal(err)
			}
			windows := r.providerUsage.Windows("codex")
			if len(windows) != 1 || windows[0].Kind != "weekly" || windows[0].PercentUsed == nil || *windows[0].PercentUsed != 72 {
				t.Fatalf("windows = %+v", windows)
			}
			if test.forward && forwarded != 1 {
				t.Fatalf("forwarded %d updates", forwarded)
			}
		})
	}
}

func TestProviderBillingObservations(t *testing.T) {
	t.Parallel()
	usage := &ProviderUsage{}
	for _, test := range []struct{ backend, billing, want string }{
		{"claude", "subscription", "subscription"}, {"codex", "api_key", "api_key"},
		{"claude", "", "subscription"}, {"claude", "invalid", "subscription"}, {"codex", "unknown", "unknown"},
	} {
		usage.ObserveUpdate(test.backend, AgentUpdate{Billing: test.billing})
		if got := usage.Billing(test.backend); got != test.want {
			t.Fatalf("%s billing = %q, want %q", test.backend, got, test.want)
		}
	}
	if got := usage.Billing("claude"); got != "subscription" {
		t.Fatalf("other backend overwrote Claude billing: %q", got)
	}
}

func TestProviderUsageRefreshCapacityAsync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := &ProviderUsage{}
		now := time.Date(2026, 12, 6, 17, 45, 0, 0, time.UTC)
		cfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		percent := 25.0
		backend := capacityReadBackend{
			account: "agy-home",
			read: func(ctx context.Context) (CapacityObservation, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					return CapacityObservation{
						AccountLabel: "operator@example.com",
						Billing:      "subscription",
						Status:       CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now},
						},
					}, nil
				case <-ctx.Done():
					return CapacityObservation{}, ctx.Err()
				}
			},
		}
		if !usage.RefreshCapacityAsync(t.Context(), cfg, backend, now) {
			t.Fatal("first RefreshCapacityAsync() = false, want true")
		}
		<-started
		if usage.RefreshCapacityAsync(t.Context(), cfg, backend, now) {
			t.Fatal("in-flight RefreshCapacityAsync() = true, want false")
		}
		close(release)
		usage.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		if got := usage.Billing("antigravity"); got != "subscription" {
			t.Fatalf("Billing = %q, want subscription", got)
		}
		if got := usage.AccountLabel("antigravity"); got != "operator@example.com" {
			t.Fatalf("AccountLabel = %q, want operator@example.com", got)
		}
		windows := usage.Windows("antigravity")
		if len(windows) != 1 || windows[0].Kind != "five_hour" || windows[0].PercentUsed == nil || *windows[0].PercentUsed != 25 {
			t.Fatalf("Windows = %+v, want five_hour 25%%", windows)
		}
		if usage.RefreshCapacityAsync(t.Context(), cfg, backend, now.Add(30*time.Second)) {
			t.Fatal("fresh cache RefreshCapacityAsync() = true, want false")
		}
		if !usage.RefreshCapacityAsync(t.Context(), cfg, backend, now.Add(time.Minute)) {
			t.Fatal("expired cache RefreshCapacityAsync() = false, want true")
		}
		usage.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls after expiry = %d, want 2", got)
		}

		apiCfg := config.CodexAgentBackend(config.Codex{Command: "codex app-server"})
		apiBackend := capacityReadBackend{
			account: "codex-api",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{AccountLabel: "api-user@example.com", Billing: "api_key"}, ErrCapacityReadUnsupported
			},
		}
		if !usage.RefreshCapacityAsync(t.Context(), apiCfg, apiBackend, now) {
			t.Fatal("api RefreshCapacityAsync() = false, want true")
		}
		usage.Wait()
		if usage.Billing(apiCfg.ID) != "api_key" || usage.AccountLabel(apiCfg.ID) != "api-user@example.com" {
			t.Fatalf("api observation = (%q, %q), want (api_key, api-user@example.com)", usage.Billing(apiCfg.ID), usage.AccountLabel(apiCfg.ID))
		}
	})
}

func TestProviderUsageAsyncCoalescesAcrossBackendIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := &ProviderUsage{}
		now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
		cfgA := config.AgentBackend{ID: "codex-a", Kind: config.AgentBackendCodex}
		cfgB := config.AgentBackend{ID: "codex-b", Kind: config.AgentBackendCodex}
		cfgC := config.AgentBackend{ID: "codex-c", Kind: config.AgentBackendCodex}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		percent := 33.0
		backend := capacityReadBackend{
			account: "shared-profile",
			read: func(ctx context.Context) (CapacityObservation, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					return CapacityObservation{
						AccountID:    "acct-1",
						AccountLabel: "shared@example.com",
						Billing:      "subscription",
						Status:       CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now},
						},
					}, nil
				case <-ctx.Done():
					return CapacityObservation{}, ctx.Err()
				}
			},
		}
		if !usage.RefreshCapacityAsync(t.Context(), cfgA, backend, now) {
			t.Fatal("cfgA RefreshCapacityAsync() = false, want true")
		}
		<-started
		if usage.RefreshCapacityAsync(t.Context(), cfgB, backend, now) {
			t.Fatal("in-flight cfgB RefreshCapacityAsync() = true, want false")
		}
		close(release)
		usage.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		// Cache hit for a third backend ID sharing the same profile.
		if usage.RefreshCapacityAsync(t.Context(), cfgC, backend, now.Add(10*time.Second)) {
			t.Fatal("cache-hit cfgC RefreshCapacityAsync() = true, want false")
		}
		for _, id := range []string{"codex-a", "codex-b", "codex-c"} {
			if usage.AccountLabel(id) != "shared@example.com" || usage.Billing(id) != "subscription" {
				t.Fatalf("%s label/billing = (%q, %q)", id, usage.AccountLabel(id), usage.Billing(id))
			}
			windows := usage.Windows(id)
			if len(windows) != 1 || windows[0].Kind != "five_hour" || windows[0].PercentUsed == nil || *windows[0].PercentUsed != 33 {
				t.Fatalf("%s windows = %+v, want five_hour 33%%", id, windows)
			}
		}
	})
}

func TestProviderUsageSignOutAndAccountSwitchClearStaleState(t *testing.T) {
	t.Parallel()
	usage := &ProviderUsage{}
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	p1 := 60.0
	p2 := 10.0

	usage.ObserveAccount("codex", "acct-1", "first@example.com")
	usage.Observe("codex", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &p1, ObservedAt: &now},
	})
	if usage.AccountLabel("codex") != "first@example.com" || len(usage.Windows("codex")) != 1 {
		t.Fatalf("initial state = label:%q windows:%+v", usage.AccountLabel("codex"), usage.Windows("codex"))
	}

	// Switch to a different account clears stale usage windows.
	usage.ObserveAccount("codex", "acct-2", "second@example.com")
	if usage.AccountLabel("codex") != "second@example.com" {
		t.Fatalf("switched label = %q, want second@example.com", usage.AccountLabel("codex"))
	}
	if len(usage.Windows("codex")) != 0 {
		t.Fatalf("stale windows survived account switch: %+v", usage.Windows("codex"))
	}

	// Record windows for second account, then sign out (empty label).
	usage.Observe("codex", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "weekly", PercentUsed: &p2, ObservedAt: &now},
	})
	usage.ObserveAccount("codex", "", "")
	if usage.AccountLabel("codex") != "" {
		t.Fatalf("sign-out label = %q, want empty", usage.AccountLabel("codex"))
	}
	if len(usage.Windows("codex")) != 0 {
		t.Fatalf("stale windows survived sign-out: %+v", usage.Windows("codex"))
	}

	// Account with accountID and cached weekly window (no label) signs out.
	usage.ObserveAccount("codex", "acct-unlabeled", "")
	usage.Observe("codex", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "weekly", PercentUsed: &p2, ObservedAt: &now},
	})
	usage.ObserveAccount("codex", "", "")
	if snap := usage.Snapshot("codex"); !snap.AccountObserved || snap.AccountLabel != "" || len(snap.Windows) != 0 {
		t.Fatalf("unlabeled accountID sign-out snapshot = %+v, want empty windows", snap)
	}
}

type accountOnlyBackend struct {
	info func(context.Context, AgentProcessRequest) (AgentAccountInfo, error)
}

func (accountOnlyBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b accountOnlyBackend) AccountInfo(ctx context.Context, req AgentProcessRequest) (AgentAccountInfo, error) {
	return b.info(ctx, req)
}

func TestProviderUsageRefreshProviderAsyncAccountOnly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := &ProviderUsage{}
		now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
		cfg := config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}
		var calls atomic.Int32
		backend := accountOnlyBackend{
			info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
				calls.Add(1)
				return AgentAccountInfo{Billing: "subscription", AccountLabel: "claude-user@example.com"}, nil
			},
		}
		if !usage.RefreshProviderAsync(t.Context(), cfg, backend, now) {
			t.Fatal("first RefreshProviderAsync() = false, want true")
		}
		usage.Wait()
		if usage.Billing("claude") != "subscription" || usage.AccountLabel("claude") != "claude-user@example.com" {
			t.Fatalf("claude account = (%q, %q)", usage.Billing("claude"), usage.AccountLabel("claude"))
		}
		if usage.RefreshProviderAsync(t.Context(), cfg, backend, now.Add(30*time.Second)) {
			t.Fatal("cached RefreshProviderAsync() = true, want false")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	})
}

func TestProviderUsageSyncInitiatorPublishesToAsyncWaiter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := &ProviderUsage{}
		now := time.Date(2026, 12, 6, 18, 5, 0, 0, time.UTC)
		cfgSync := config.AgentBackend{ID: "codex-sync", Kind: config.AgentBackendCodex}
		cfgAsync := config.AgentBackend{ID: "codex-async", Kind: config.AgentBackendCodex}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		percent := 48.0
		backend := capacityReadBackend{
			account: "shared-profile",
			read: func(ctx context.Context) (CapacityObservation, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				select {
				case <-release:
					return CapacityObservation{
						AccountID:    "acct-sync",
						AccountLabel: "sync@example.com",
						Billing:      "subscription",
						Status:       CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &percent, ObservedAt: &now},
						},
					}, nil
				case <-ctx.Done():
					return CapacityObservation{}, ctx.Err()
				}
			},
		}
		done := make(chan error, 1)
		go func() {
			_, err := usage.RefreshCapacity(t.Context(), cfgSync, backend, now)
			done <- err
		}()
		<-started
		if usage.RefreshCapacityAsync(t.Context(), cfgAsync, backend, now) {
			t.Fatal("async waiter started duplicate read")
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		for _, id := range []string{"codex-sync", "codex-async"} {
			snap := usage.Snapshot(id)
			if !snap.AccountObserved || snap.AccountLabel != "sync@example.com" || snap.Billing != "subscription" || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 48 {
				t.Fatalf("%s snapshot = %+v", id, snap)
			}
		}
	})
}

type capacityAndAccountBackend struct {
	capacityReadBackend
	info func(context.Context, AgentProcessRequest) (AgentAccountInfo, error)
}

func (b capacityAndAccountBackend) AccountInfo(ctx context.Context, req AgentProcessRequest) (AgentAccountInfo, error) {
	return b.info(ctx, req)
}

func TestProviderUsageNonOpenAICodexFallsBackToAccountProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := &ProviderUsage{}
		now := time.Date(2026, 12, 6, 18, 5, 0, 0, time.UTC)
		cfg := config.AgentBackend{ID: "codex-local", Kind: config.AgentBackendCodex, Provider: "local_ollama"}
		var capacityCalls, accountCalls atomic.Int32
		backend := capacityAndAccountBackend{
			capacityReadBackend: capacityReadBackend{
				account: "local-profile",
				read: func(context.Context) (CapacityObservation, error) {
					capacityCalls.Add(1)
					return CapacityObservation{}, nil
				},
			},
			info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
				accountCalls.Add(1)
				return AgentAccountInfo{Billing: "api_key", AccountLabel: "local@example.com"}, nil
			},
		}
		if !usage.RefreshProviderAsync(t.Context(), cfg, backend, now) {
			t.Fatal("RefreshProviderAsync() = false, want true")
		}
		usage.Wait()
		if capacityCalls.Load() != 0 || accountCalls.Load() != 1 {
			t.Fatalf("capacityCalls=%d accountCalls=%d, want 0, 1", capacityCalls.Load(), accountCalls.Load())
		}
		snap := usage.Snapshot("codex-local")
		if !snap.AccountObserved || snap.Billing != "api_key" || snap.AccountLabel != "local@example.com" {
			t.Fatalf("snapshot = %+v", snap)
		}
	})
}

type noopPollBackend struct{}

func (noopPollBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func TestProviderUsagePollProviderAndAvailabilityPrecedence(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	resetAt := base.Add(3 * time.Hour)
	p25 := 25.0
	p100 := 100.0
	p40 := 40.0

	tests := []struct {
		name             string
		cfg              config.AgentBackend
		backend          AgentBackend
		wantErr          bool
		wantAvailability string
		wantResetAt      time.Time
		wantBilling      string
		wantLabel        string
		wantWindows      int
	}{
		{
			name: "available capacity backend",
			cfg:  config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity},
			backend: capacityReadBackend{
				account: "agy",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{
						Billing: "subscription",
						Status:  CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &p25, ResetAt: &resetAt, ObservedAt: &base},
						},
					}, nil
				},
			},
			wantAvailability: "available",
			wantBilling:      "subscription",
			wantWindows:      1,
		},
		{
			name: "exhausted capacity backend with reset hint",
			cfg:  config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex},
			backend: capacityReadBackend{
				account: "codex-home",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{
						AccountID:    "acct-1",
						AccountLabel: "user@example.com",
						AccountKnown: true,
						Billing:      "subscription",
						Status:       CapacityStatus{Available: true},
						RateLimits: &telemetry.RateLimits{
							Primary: &telemetry.RateLimitBucket{
								WindowKind:  "five_hour",
								PercentUsed: &p100,
								Status:      telemetry.RateLimitStatusExhausted,
								ResetAt:     &resetAt,
								ObservedAt:  &base,
							},
						},
					}, nil
				},
			},
			wantAvailability: "exhausted",
			wantResetAt:      resetAt,
			wantBilling:      "subscription",
			wantLabel:        "user@example.com",
			wantWindows:      1,
		},
		{
			name: "account-only backend records billing without usage availability",
			cfg:  config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode},
			backend: accountOnlyBackend{
				info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
					return AgentAccountInfo{Billing: "subscription", AccountLabel: "claude@example.com", AccountKnown: true}, nil
				},
			},
			wantAvailability: "",
			wantBilling:      "subscription",
			wantLabel:        "claude@example.com",
		},
		{
			name: "unsupported capacity read is skipped cleanly",
			cfg:  config.AgentBackend{ID: "codex-api", Kind: config.AgentBackendCodex},
			backend: capacityReadBackend{
				account: "codex-api",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{Billing: "api_key", AccountLabel: "api@example.com", AccountKnown: true}, ErrCapacityReadUnsupported
				},
			},
			wantAvailability: "",
			wantBilling:      "api_key",
			wantLabel:        "api@example.com",
		},
		{
			name:        "backend without capacity or account probes is skipped cleanly",
			cfg:         config.AgentBackend{ID: "opencode", Kind: config.AgentBackendOpenCode},
			backend:     noopPollBackend{},
			wantBilling: "unknown",
		},
		{
			name: "antigravity diagnostic-only available with no usage group stays unknown",
			cfg:  config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity},
			backend: capacityReadBackend{
				account: "agy",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{
						Billing: "subscription",
						Status:  CapacityStatus{Available: true, Detail: "Provider usage is diagnostic only"},
					}, nil
				},
			},
			wantAvailability: "unknown",
			wantBilling:      "subscription",
			wantWindows:      0,
		},
		{
			name: "failing probe returns error",
			cfg:  config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity},
			backend: capacityReadBackend{
				account: "agy",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{}, errors.New("cli failed")
				},
			},
			wantErr:     true,
			wantBilling: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			usage := &ProviderUsage{}
			err := usage.PollProvider(t.Context(), tt.cfg, tt.backend, base)
			if (err != nil) != tt.wantErr {
				t.Fatalf("PollProvider() err = %v, wantErr = %v", err, tt.wantErr)
			}
			snap := usage.Snapshot(tt.cfg.ID)
			if snap.Availability != tt.wantAvailability || !snap.ResetAt.Equal(tt.wantResetAt) || snap.Billing != tt.wantBilling || snap.AccountLabel != tt.wantLabel || len(snap.Windows) != tt.wantWindows {
				t.Fatalf("Snapshot(%q) = %+v", tt.cfg.ID, snap)
			}
		})
	}

	t.Run("newer active turn supersedes older poll and older poll does not overwrite newer active turn", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		cfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity}
		older := base
		newer := base.Add(15 * time.Minute)
		exhaustedReset := newer.Add(2 * time.Hour)

		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "agy",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &p25, ObservedAt: &older},
					},
				}, nil
			},
		}, older); err != nil {
			t.Fatal(err)
		}

		usage.ObserveUpdate(cfg.ID, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &p100,
					Status:      telemetry.RateLimitStatusExhausted,
					ResetAt:     &exhaustedReset,
					ObservedAt:  &newer,
				},
			},
		})
		snap := usage.Snapshot(cfg.ID)
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(exhaustedReset) || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 100 {
			t.Fatalf("after active turn snapshot = %+v", snap)
		}

		// Older poll result arriving later must not overwrite the newer active turn.
		stalePollAt := base.Add(5 * time.Minute)
		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "agy-late",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &p40, ObservedAt: &stalePollAt},
					},
				}, nil
			},
		}, stalePollAt); err != nil {
			t.Fatal(err)
		}
		snap = usage.Snapshot(cfg.ID)
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(exhaustedReset) || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 100 {
			t.Fatalf("older poll overwrote active turn: %+v", snap)
		}
	})

	t.Run("partial five-hour update does not clear exhausted weekly window until reset passes", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		cfg := config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}
		weeklyReset := base.Add(24 * time.Hour)
		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "codex-home",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: false, Exhausted: true},
					RateLimits: &telemetry.RateLimits{
						Secondary: &telemetry.RateLimitBucket{
							WindowKind:  "weekly",
							PercentUsed: &p100,
							Status:      telemetry.RateLimitStatusExhausted,
							ResetAt:     &weeklyReset,
							ObservedAt:  &base,
						},
					},
				}, nil
			},
		}, base); err != nil {
			t.Fatal(err)
		}

		partialAt := base.Add(5 * time.Minute)
		fiveHourReset := partialAt.Add(5 * time.Hour)
		usage.ObserveUpdate(cfg.ID, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &p25,
					ResetAt:     &fiveHourReset,
					ObservedAt:  &partialAt,
				},
			},
		})
		snap := usage.Snapshot(cfg.ID)
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(weeklyReset) || len(snap.Windows) != 2 {
			t.Fatalf("partial five_hour update cleared weekly exhaustion: %+v", snap)
		}

		afterResetAt := weeklyReset.Add(time.Minute)
		nextFiveHourReset := afterResetAt.Add(5 * time.Hour)
		usage.ObserveUpdate(cfg.ID, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &p25,
					ResetAt:     &nextFiveHourReset,
					ObservedAt:  &afterResetAt,
				},
			},
		})
		snap = usage.Snapshot(cfg.ID)
		if snap.Availability != "available" || !snap.ResetAt.IsZero() {
			t.Fatalf("after weekly reset passed, snapshot = %+v, want available with zero reset", snap)
		}
	})

	t.Run("model catalog caching preserves discovery and skips capacity probe when auth is required", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		cfg := config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}
		identity := config.ProviderIdentity(cfg)

		var listCalls, readCalls atomic.Int32
		transientErr := errors.New("transient catalog failure")
		pct := 24.0
		backend := pollCatalogCapacityBackend{
			account: "codex-home",
			list: func(context.Context, AgentProcessRequest) ([]AgentModel, error) {
				switch listCalls.Add(1) {
				case 1:
					return nil, ErrSubscriptionAuthRequired
				case 2:
					return nil, transientErr
				case 3:
					return []AgentModel{{ID: "gpt-test", Model: "gpt-test"}}, nil
				default:
					return nil, transientErr
				}
			},
			read: func(context.Context) (CapacityObservation, error) {
				readCalls.Add(1)
				at := base.Add(time.Minute)
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &at},
					},
				}, nil
			},
		}

		if err := usage.PollProvider(t.Context(), cfg, backend, base); !errors.Is(err, ErrSubscriptionAuthRequired) {
			t.Fatalf("auth-required PollProvider() err = %v, want ErrSubscriptionAuthRequired", err)
		}
		if got := readCalls.Load(); got != 0 {
			t.Fatalf("ReadCapacity calls after auth-required ListModels = %d, want 0", got)
		}
		if models, ok := usage.ModelCatalog(cfg.ID, identity); ok || len(models) != 0 {
			t.Fatalf("ModelCatalog after auth error = (%+v, %t), want uncached", models, ok)
		}

		if err := usage.PollProvider(t.Context(), cfg, backend, base.Add(time.Minute)); !errors.Is(err, transientErr) {
			t.Fatalf("transient PollProvider() err = %v, want %v", err, transientErr)
		}
		if got := readCalls.Load(); got != 1 {
			t.Fatalf("ReadCapacity calls after transient ListModels error = %d, want 1", got)
		}
		if snap := usage.Snapshot(cfg.ID); snap.Availability != "available" || len(snap.Windows) != 1 {
			t.Fatalf("capacity observation after transient ListModels error = %+v, want available with 1 window", snap)
		}
		if models, ok := usage.ModelCatalog(cfg.ID, identity); ok || len(models) != 0 {
			t.Fatalf("ModelCatalog after transient error = (%+v, %t), want uncached", models, ok)
		}

		if err := usage.PollProvider(t.Context(), cfg, backend, base.Add(2*time.Minute)); err != nil {
			t.Fatalf("recovery PollProvider() err = %v", err)
		}
		if models, ok := usage.ModelCatalog(cfg.ID, identity); !ok || len(models) != 1 || models[0].ID != "gpt-test" {
			t.Fatalf("ModelCatalog after success = (%+v, %t)", models, ok)
		}

		if err := usage.PollProvider(t.Context(), cfg, backend, base.Add(3*time.Minute)); !errors.Is(err, transientErr) {
			t.Fatalf("later transient PollProvider() err = %v, want %v", err, transientErr)
		}
		if models, ok := usage.ModelCatalog(cfg.ID, identity); !ok || len(models) != 1 || models[0].ID != "gpt-test" {
			t.Fatalf("ModelCatalog after later transient failure = (%+v, %t), want prior valid catalog preserved", models, ok)
		}
	})

	t.Run("model catalog keys by backend and identity and rejects invalid catalogs without evicting valid ones", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		if err := usage.ObserveModels("codex", "identity-a", []AgentModel{{ID: "model-a", Model: "model-a"}}, base); err != nil {
			t.Fatalf("ObserveModels(identity-a) = %v", err)
		}
		if err := usage.ObserveModels("codex", "identity-b", []AgentModel{{ID: "model-b", Model: "model-b"}}, base); err != nil {
			t.Fatalf("ObserveModels(identity-b) = %v", err)
		}
		modelsA, okA := usage.ModelCatalog("codex", "identity-a")
		modelsB, okB := usage.ModelCatalog("codex", "identity-b")
		if !okA || len(modelsA) != 1 || modelsA[0].ID != "model-a" {
			t.Fatalf("identity-a catalog = (%+v, %t), want model-a", modelsA, okA)
		}
		if !okB || len(modelsB) != 1 || modelsB[0].ID != "model-b" {
			t.Fatalf("identity-b catalog = (%+v, %t), want model-b", modelsB, okB)
		}

		if err := usage.ObserveModels("codex", "identity-a", []AgentModel{{ID: "bad model id"}}, base.Add(time.Minute)); !errors.Is(err, ErrInvalidModelCatalog) {
			t.Fatalf("malformed model ID err = %v, want ErrInvalidModelCatalog", err)
		}
		if got := SafeProviderErrorClass(ErrInvalidModelCatalog); got != "invalid_catalog" {
			t.Fatalf("SafeProviderErrorClass(ErrInvalidModelCatalog) = %q, want invalid_catalog", got)
		}

		oversized := make([]AgentModel, providercapacity.MaxModels)
		for i := range oversized {
			id := fmt.Sprintf("model-%03d", i)
			oversized[i] = AgentModel{ID: id, Model: id}
		}
		if err := usage.ObserveModels("codex", "identity-a", oversized, base.Add(2*time.Minute)); !errors.Is(err, ErrInvalidModelCatalog) {
			t.Fatalf("oversized catalog err = %v, want ErrInvalidModelCatalog", err)
		}
		modelsA, okA = usage.ModelCatalog("codex", "identity-a")
		if !okA || len(modelsA) != 1 || modelsA[0].ID != "model-a" {
			t.Fatalf("identity-a catalog after invalid updates = (%+v, %t), want prior valid model-a preserved", modelsA, okA)
		}
	})

	t.Run("late cross-account poll preserves newer active-turn account, billing, windows, and availability", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		older := base
		newer := base.Add(5 * time.Minute)
		resetB := newer.Add(time.Hour)
		full := 100.0
		low := 20.0

		usage.ObserveAccount("codex", "acct-b", "b@example.com")
		usage.ObserveBilling("codex", "subscription")
		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &full,
				Status:      telemetry.RateLimitStatusExhausted,
				ResetAt:     &resetB,
				ObservedAt:  &newer,
			},
		})

		cfg := config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}
		err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "acct-a-home",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					AccountKnown: true,
					AccountID:    "acct-a",
					AccountLabel: "a@example.com",
					Billing:      "api_key",
					Status:       CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &low,
							ObservedAt:  &older,
						},
					},
				}, nil
			},
		}, older)
		if err != nil {
			t.Fatalf("stale cross-account PollProvider() = %v", err)
		}

		snap := usage.Snapshot("codex")
		if snap.AccountLabel != "b@example.com" || snap.Billing != "subscription" || snap.Availability != "exhausted" || !snap.ResetAt.Equal(resetB) {
			t.Fatalf("snapshot after stale cross-account capacity poll = %+v, want acct-b exhausted state preserved", snap)
		}
		if len(snap.Windows) != 1 || snap.Windows[0].PercentUsed == nil || *snap.Windows[0].PercentUsed != 100 {
			t.Fatalf("windows after stale cross-account capacity poll = %+v, want 100%% preserved", snap.Windows)
		}

		if err := usage.PollProvider(t.Context(), config.AgentBackend{ID: "codex", Kind: config.AgentBackendClaudeCode}, accountOnlyBackend{
			info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
				return AgentAccountInfo{AccountKnown: true, AccountLabel: "a@example.com", Billing: "api_key"}, nil
			},
		}, older); err != nil {
			t.Fatalf("stale cross-account AccountInfo poll = %v", err)
		}
		snap = usage.Snapshot("codex")
		if snap.AccountLabel != "b@example.com" || snap.Billing != "subscription" || snap.Availability != "exhausted" {
			t.Fatalf("snapshot after stale cross-account account poll = %+v, want acct-b preserved", snap)
		}
	})
}

func TestProviderUsageAsyncRefreshRedactsProviderErrors(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedLogWriter{mu: &mu, buf: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const secret = "sentinel-provider-secret-998877"
	usage := &ProviderUsage{}
	defer usage.Wait()

	usage.RefreshCapacityAsync(t.Context(), config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex}, capacityReadBackend{
		account: "codex-home",
		read: func(context.Context) (CapacityObservation, error) {
			return CapacityObservation{}, errors.New("rpc body: Bearer " + secret)
		},
	}, time.Now().UTC())
	usage.RefreshAccountAsync(t.Context(), config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}, accountOnlyBackend{
		info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
			return AgentAccountInfo{}, errors.New("account body: Bearer " + secret)
		},
	}, time.Now().UTC())
	usage.Wait()

	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	if strings.Contains(logged, secret) {
		t.Fatalf("async refresh warning leaked secret: %q", logged)
	}
	if !strings.Contains(logged, "backend=codex") || !strings.Contains(logged, "backend=claude") || !strings.Contains(logged, "error=provider_error") {
		t.Fatalf("async refresh warnings missing safe classification: %q", logged)
	}
}

type pollCatalogCapacityBackend struct {
	account string
	list    func(context.Context, AgentProcessRequest) ([]AgentModel, error)
	read    func(context.Context) (CapacityObservation, error)
}

func (pollCatalogCapacityBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b pollCatalogCapacityBackend) ListModels(ctx context.Context, req AgentProcessRequest) ([]AgentModel, error) {
	return b.list(ctx, req)
}

func (b pollCatalogCapacityBackend) CapacityAccount() string { return b.account }

func (b pollCatalogCapacityBackend) ReadCapacity(ctx context.Context) (CapacityObservation, error) {
	return b.read(ctx)
}

type lockedLogWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
