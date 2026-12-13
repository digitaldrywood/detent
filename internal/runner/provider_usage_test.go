package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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

func TestProviderUsageUnlabeledReadClearsStaleIdentityAndPreservesFailureFallback(t *testing.T) {
	t.Parallel()
	usage := &ProviderUsage{}
	now := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
	cfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity}
	pct1 := 25.0
	pct2 := 67.0
	pct3 := 51.0
	obs1At := now
	obs2At := now.Add(2 * time.Minute)
	obs3At := now.Add(8 * time.Minute)
	resetAt := now.Add(4 * time.Hour)

	var step atomic.Int32
	backend := capacityReadBackend{
		account: "agy-default",
		read: func(context.Context) (CapacityObservation, error) {
			switch step.Load() {
			case 0:
				return CapacityObservation{
					Billing:      "subscription",
					AccountLabel: "old@example.com",
					AccountState: "signed_in",
					AccountKnown: true,
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &pct1,
							ObservedAt:  &obs1At,
							ResetAt:     &resetAt,
						},
					},
				}, nil
			case 1:
				return CapacityObservation{}, errors.New("probe failed")
			case 2:
				return CapacityObservation{
					Billing:      "subscription",
					AccountLabel: "",
					AccountState: "unknown",
					AccountKnown: false,
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &pct2,
							ObservedAt:  &obs2At,
							ResetAt:     &resetAt,
						},
					},
				}, nil
			case 3:
				return CapacityObservation{
					Billing:      "subscription",
					AccountLabel: "new@example.com",
					AccountState: "signed_in",
					AccountKnown: true,
				}, nil
			case 4:
				return CapacityObservation{
					Billing:      "subscription",
					AccountLabel: "new@example.com",
					AccountState: "signed_in",
					AccountKnown: true,
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &pct3,
							ObservedAt:  &obs3At,
							ResetAt:     &resetAt,
						},
					},
				}, nil
			default:
				return CapacityObservation{
					Billing:      "subscription",
					AccountLabel: "new@example.com",
					AccountState: "signed_in",
					AccountKnown: true,
				}, nil
			}
		},
	}

	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now); err != nil {
		t.Fatalf("initial RefreshCapacity() error = %v", err)
	}
	snap := usage.Snapshot("antigravity")
	if snap.AccountState != "signed_in" || snap.AccountLabel != "old@example.com" || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 25 {
		t.Fatalf("initial snapshot = %+v, want signed_in old@example.com 25%%", snap)
	}

	step.Store(1)
	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(2*time.Minute)); err == nil {
		t.Fatal("failed RefreshCapacity() error = nil, want error")
	}
	snap = usage.Snapshot("antigravity")
	if snap.AccountState != "signed_in" || snap.AccountLabel != "old@example.com" || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 25 {
		t.Fatalf("after failed probe snapshot = %+v, want preserved fallback old@example.com 25%%", snap)
	}

	step.Store(2)
	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("unlabeled RefreshCapacity() error = %v", err)
	}
	snap = usage.Snapshot("antigravity")
	if !snap.AccountObserved || snap.AccountState != "unknown" || snap.AccountLabel != "" {
		t.Fatalf("after unlabeled read snapshot identity = (observed=%t, state=%q, label=%q), want (true, unknown, \"\")",
			snap.AccountObserved, snap.AccountState, snap.AccountLabel)
	}
	if len(snap.Windows) != 1 || snap.Windows[0].PercentUsed == nil || *snap.Windows[0].PercentUsed != 67 {
		t.Fatalf("after unlabeled read snapshot windows = %+v, want single 67%% window", snap.Windows)
	}

	step.Store(3)
	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(6*time.Minute)); err != nil {
		t.Fatalf("identified-without-usage RefreshCapacity() error = %v", err)
	}
	snap = usage.Snapshot("antigravity")
	if snap.AccountState != "signed_in" || snap.AccountLabel != "new@example.com" {
		t.Fatalf("after newly identified account snapshot identity = (state=%q, label=%q), want (signed_in, new@example.com)",
			snap.AccountState, snap.AccountLabel)
	}
	if len(snap.Windows) != 0 {
		t.Fatalf("newly identified account inherited unidentified windows: %+v", snap.Windows)
	}

	step.Store(4)
	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(8*time.Minute)); err != nil {
		t.Fatalf("identified-with-usage RefreshCapacity() error = %v", err)
	}
	step.Store(5)
	if _, err := usage.RefreshCapacity(t.Context(), cfg, backend, now.Add(10*time.Minute)); err != nil {
		t.Fatalf("same-account-without-usage RefreshCapacity() error = %v", err)
	}
	snap = usage.Snapshot("antigravity")
	if snap.AccountState != "signed_in" || snap.AccountLabel != "new@example.com" || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 51 {
		t.Fatalf("same-account fallback snapshot = %+v, want signed_in new@example.com with preserved 51%%", snap)
	}
}
