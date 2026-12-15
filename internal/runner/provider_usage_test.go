package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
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
	for _, test := range []struct {
		name    string
		forward bool
		scoped  bool
	}{
		{name: "forwarded to the run", forward: true},
		{name: "run does not consume usage"},
		{name: "active SSH usage updates only the selected profile", scoped: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := &Runner{providerUsage: &ProviderUsage{}}
			observed := update
			if test.scoped {
				observed.ProviderIdentity = "profile-a"
				at := now.Add(-time.Minute)
				pct := 30.0
				prior := AgentUpdate{RateLimits: &telemetry.RateLimits{Primary: &telemetry.RateLimitBucket{WindowKind: "weekly", PercentUsed: &pct, ObservedAt: &at}}}
				r.providerUsage.ObserveUpdateForIdentity("codex", "profile-a", prior)
				r.providerUsage.ObserveUpdateForIdentity("codex", "profile-b", prior)
			}
			raw, err := json.Marshal(observed)
			if err != nil {
				t.Fatal(err)
			}
			var forwarded int
			request := RunRequest{}
			if test.forward {
				request.OnUsageUpdate = func(UsageUpdate) error { forwarded++; return nil }
			}
			if _, err := r.SSHCallbackHandler(request)(t.Context(), "usage", []json.RawMessage{raw}); err != nil {
				t.Fatal(err)
			}
			windows := r.providerUsage.SnapshotForIdentity("codex", observed.ProviderIdentity).Windows
			if test.scoped {
				peer := r.providerUsage.SnapshotForIdentity("codex", "profile-b")
				if len(peer.Windows) != 1 || peer.Windows[0].PercentUsed == nil || *peer.Windows[0].PercentUsed != 30 {
					t.Fatalf("peer snapshot = %+v, want 30%%", peer)
				}
			}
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

type capacityAndAccountBackend struct {
	capacityReadBackend
	info func(context.Context, AgentProcessRequest) (AgentAccountInfo, error)
}

func (b capacityAndAccountBackend) AccountInfo(ctx context.Context, req AgentProcessRequest) (AgentAccountInfo, error) {
	return b.info(ctx, req)
}

func TestProviderUsageNonOpenAICodexFallsBackToAccountProbe(t *testing.T) {
	t.Parallel()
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
			return AgentAccountInfo{Billing: "api_key", AccountLabel: "local@example.com", AccountKnown: true}, nil
		},
	}
	if err := usage.PollProvider(t.Context(), cfg, backend, now); err != nil {
		t.Fatalf("PollProvider() = %v", err)
	}
	if capacityCalls.Load() != 0 || accountCalls.Load() != 1 {
		t.Fatalf("capacityCalls=%d accountCalls=%d, want 0, 1", capacityCalls.Load(), accountCalls.Load())
	}
	snap := usage.Snapshot("codex-local")
	if !snap.AccountObserved || snap.Billing != "api_key" || snap.AccountLabel != "local@example.com" || snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(now) {
		t.Fatalf("snapshot = %+v", snap)
	}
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
		name                 string
		cfg                  config.AgentBackend
		backend              AgentBackend
		wantErr              bool
		wantAvailability     string
		wantStatusObservedAt time.Time
		wantResetAt          time.Time
		wantBilling          string
		wantLabel            string
		wantWindows          int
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
			wantAvailability:     "available",
			wantStatusObservedAt: base,
			wantBilling:          "subscription",
			wantWindows:          1,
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
			wantAvailability:     "exhausted",
			wantStatusObservedAt: base,
			wantResetAt:          resetAt,
			wantBilling:          "subscription",
			wantLabel:            "user@example.com",
			wantWindows:          1,
		},
		{
			name: "authenticated account-only claude records unknown availability and observation time",
			cfg:  config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode},
			backend: accountOnlyBackend{
				info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
					return AgentAccountInfo{Billing: "subscription", AccountLabel: "claude@example.com", AccountKnown: true}, nil
				},
			},
			wantAvailability:     "unknown",
			wantStatusObservedAt: base,
			wantBilling:          "subscription",
			wantLabel:            "claude@example.com",
		},
		{
			name: "authenticated account-only opencode records unknown availability and observation time",
			cfg:  config.AgentBackend{ID: "opencode", Kind: config.AgentBackendOpenCode},
			backend: accountOnlyBackend{
				info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
					return AgentAccountInfo{Billing: "subscription", AccountLabel: "opencode@example.com", AccountKnown: true}, nil
				},
			},
			wantAvailability:     "unknown",
			wantStatusObservedAt: base,
			wantBilling:          "subscription",
			wantLabel:            "opencode@example.com",
		},
		{
			name: "unauthenticated opencode skips availability recording",
			cfg:  config.AgentBackend{ID: "opencode-unauth", Kind: config.AgentBackendOpenCode},
			backend: accountOnlyBackend{
				info: func(context.Context, AgentProcessRequest) (AgentAccountInfo, error) {
					return AgentAccountInfo{Billing: "unknown", AccountKnown: true}, nil
				},
			},
			wantAvailability: "",
			wantBilling:      "unknown",
		},
		{
			name: "unsupported capacity read with api key records unknown availability",
			cfg:  config.AgentBackend{ID: "codex-api", Kind: config.AgentBackendCodex},
			backend: capacityReadBackend{
				account: "codex-api",
				read: func(context.Context) (CapacityObservation, error) {
					return CapacityObservation{Billing: "api_key", AccountLabel: "api@example.com", AccountKnown: true}, ErrCapacityReadUnsupported
				},
			},
			wantAvailability:     "unknown",
			wantStatusObservedAt: base,
			wantBilling:          "api_key",
			wantLabel:            "api@example.com",
		},
		{
			name:        "backend without capacity or account probes is skipped cleanly",
			cfg:         config.AgentBackend{ID: "custom", Kind: config.AgentBackendPiAgent},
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
			wantAvailability:     "unknown",
			wantStatusObservedAt: base,
			wantBilling:          "subscription",
			wantWindows:          0,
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
			if snap.Availability != tt.wantAvailability || !snap.StatusObservedAt.Equal(tt.wantStatusObservedAt) || !snap.ResetAt.Equal(tt.wantResetAt) || snap.Billing != tt.wantBilling || snap.AccountLabel != tt.wantLabel || len(snap.Windows) != tt.wantWindows {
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

		// Older poll result arriving later (even with a status-level ResetAt hint after the active turn)
		// must not overwrite the newer active turn's availability, window reset, or top-level reset.
		stalePollAt := base.Add(5 * time.Minute)
		staleResetHint := newer.Add(time.Hour)
		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "agy-late",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status: CapacityStatus{
						Available: true,
						Details:   backendcapacity.Details{ResetAt: &staleResetHint},
					},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &p40, ObservedAt: &stalePollAt},
					},
				}, nil
			},
		}, stalePollAt); err != nil {
			t.Fatal(err)
		}
		snap = usage.Snapshot(cfg.ID)
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(exhaustedReset) || len(snap.Windows) != 1 || *snap.Windows[0].PercentUsed != 100 || !snap.Windows[0].ResetAt.Equal(exhaustedReset) {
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
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(weeklyReset) || !snap.StatusObservedAt.Equal(base) || len(snap.Windows) != 2 {
			t.Fatalf("partial five_hour update altered weekly exhaustion or refreshed its timestamp: %+v", snap)
		}

		staleCheckAt := base.Add(ProviderAvailabilityMaxAge + time.Hour)
		staleFiveHourReset := staleCheckAt.Add(5 * time.Hour)
		usage.ObserveUpdate(cfg.ID, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &p25,
					ResetAt:     &staleFiveHourReset,
					ObservedAt:  &staleCheckAt,
				},
			},
		})
		snap = usage.Snapshot(cfg.ID)
		if snap.Availability != "exhausted" || !snap.StatusObservedAt.Equal(base) {
			t.Fatalf("five_hour update past max age refreshed stale weekly exhaustion timestamp: %+v", snap)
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

		delayedBeforeResetAt := weeklyReset.Add(-time.Second)
		delayedFiveHourReset := delayedBeforeResetAt.Add(5 * time.Hour)
		p60 := 60.0
		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "codex-home",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &p60,
							ResetAt:     &delayedFiveHourReset,
							ObservedAt:  &delayedBeforeResetAt,
						},
					},
				}, nil
			},
		}, delayedBeforeResetAt); err != nil {
			t.Fatal(err)
		}
		snap = usage.Snapshot(cfg.ID)
		if snap.Availability != "available" || !snap.ResetAt.IsZero() {
			t.Fatalf("delayed pre-reset five_hour poll restored expired weekly exhaustion: %+v", snap)
		}
		for _, w := range snap.Windows {
			if w.Kind == "five_hour" && (w.PercentUsed == nil || *w.PercentUsed != p25) {
				t.Fatalf("delayed pre-reset poll overwrote five_hour window: %+v", w)
			}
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
				case 4:
					return nil, transientErr
				default:
					return nil, ErrSubscriptionAuthRequired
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
		if _, ok, err := usage.ModelCatalogStatus(cfg.ID, identity); ok || !errors.Is(err, ErrSubscriptionAuthRequired) {
			t.Fatalf("ModelCatalogStatus after auth error = (ok=%t, err=%v), want ErrSubscriptionAuthRequired", ok, err)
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
		if _, ok, err := usage.ModelCatalogStatus(cfg.ID, identity); ok || err == nil {
			t.Fatalf("ModelCatalogStatus after transient error = (ok=%t, err=%v), want recorded error", ok, err)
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
		if models, ok, err := usage.ModelCatalogStatus(cfg.ID, identity); !ok || err != nil || len(models) != 1 || models[0].ID != "gpt-test" {
			t.Fatalf("ModelCatalogStatus after later transient failure = (%+v, %t, %v), want prior valid catalog with nil error", models, ok, err)
		}

		readsBeforeSignOut := readCalls.Load()
		if err := usage.PollProvider(t.Context(), cfg, backend, base.Add(4*time.Minute)); !errors.Is(err, ErrSubscriptionAuthRequired) {
			t.Fatalf("sign-out PollProvider() err = %v, want ErrSubscriptionAuthRequired", err)
		}
		if got := readCalls.Load(); got != readsBeforeSignOut {
			t.Fatalf("ReadCapacity calls after sign-out = %d, want %d", got, readsBeforeSignOut)
		}
		if models, ok := usage.ModelCatalog(cfg.ID, identity); ok || len(models) != 0 {
			t.Fatalf("ModelCatalog after sign-out = (%+v, %t), want evicted", models, ok)
		}
		if _, ok, err := usage.ModelCatalogStatus(cfg.ID, identity); ok || !errors.Is(err, ErrSubscriptionAuthRequired) {
			t.Fatalf("ModelCatalogStatus after sign-out = (ok=%t, err=%v), want ErrSubscriptionAuthRequired", ok, err)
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

	t.Run("model catalog evicts oldest obsolete identity on configuration turnover at the limit", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		for i := range maxModelCatalogEntries {
			id := fmt.Sprintf("identity-%02d", i)
			modelID := fmt.Sprintf("model-%02d", i)
			if err := usage.ObserveModels("codex", id, []AgentModel{{ID: modelID, Model: modelID}}, base.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatalf("ObserveModels(%s) = %v", id, err)
			}
		}
		// Refresh identity-00 so identity-01 is now the oldest obsolete configuration.
		if err := usage.ObserveModels("codex", "identity-00", []AgentModel{{ID: "model-00-refreshed", Model: "model-00-refreshed"}}, base.Add(time.Hour)); err != nil {
			t.Fatalf("refresh ObserveModels(identity-00) = %v", err)
		}
		// Introduce a newly configured 65th identity past the cap.
		if err := usage.ObserveModels("codex", "identity-64", []AgentModel{{ID: "model-64", Model: "model-64"}}, base.Add(time.Hour+time.Second)); err != nil {
			t.Fatalf("ObserveModels(identity-64) = %v", err)
		}
		if models, ok := usage.ModelCatalog("codex", "identity-64"); !ok || len(models) != 1 || models[0].ID != "model-64" {
			t.Fatalf("identity-64 catalog = (%+v, %t), want newly configured model-64", models, ok)
		}
		if models, ok := usage.ModelCatalog("codex", "identity-00"); !ok || len(models) != 1 || models[0].ID != "model-00-refreshed" {
			t.Fatalf("identity-00 catalog = (%+v, %t), want refreshed active identity preserved", models, ok)
		}
		if _, ok := usage.ModelCatalog("codex", "identity-01"); ok {
			t.Fatal("identity-01 catalog still present, want oldest obsolete identity evicted")
		}
		if len(usage.modelCatalogs) != maxModelCatalogEntries {
			t.Fatalf("len(modelCatalogs) = %d, want %d", len(usage.modelCatalogs), maxModelCatalogEntries)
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

		if err := usage.PollProvider(t.Context(), cfg, accountOnlyBackend{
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

	t.Run("rounded 100 percent with available status stays available while zero balance reports exhausted", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		t1 := base
		t2 := base.Add(2 * time.Minute)
		t3 := base.Add(4 * time.Minute)
		reset5h := base.Add(30 * time.Minute)
		resetWeekly := base.Add(48 * time.Hour)
		full := 100.0
		half := 50.0
		cfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity}

		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "agy-home",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &full,
							Status:      telemetry.RateLimitStatusAvailable,
							ResetAt:     &reset5h,
							ObservedAt:  &t1,
						},
						Secondary: &telemetry.RateLimitBucket{
							WindowKind:  "weekly",
							PercentUsed: &half,
							Status:      telemetry.RateLimitStatusAvailable,
							ResetAt:     &resetWeekly,
							ObservedAt:  &t1,
						},
					},
				}, nil
			},
		}, t1); err != nil {
			t.Fatalf("small positive balance PollProvider() = %v", err)
		}
		snap := usage.Snapshot("antigravity")
		if snap.Availability != "available" || !snap.ResetAt.IsZero() {
			t.Fatalf("small positive balance snapshot = %+v, want available with empty ResetAt", snap)
		}

		usage.Observe("antigravity", &telemetry.RateLimits{
			Secondary: &telemetry.RateLimitBucket{
				WindowKind:  "weekly",
				PercentUsed: &half,
				Status:      telemetry.RateLimitStatusAvailable,
				ResetAt:     &resetWeekly,
				ObservedAt:  &t2,
			},
		})
		snap = usage.Snapshot("antigravity")
		if snap.Availability != "available" || !snap.ResetAt.IsZero() {
			t.Fatalf("after weekly-only merge snapshot = %+v, want available preserved", snap)
		}

		if err := usage.PollProvider(t.Context(), cfg, capacityReadBackend{
			account: "agy-home",
			read: func(context.Context) (CapacityObservation, error) {
				return CapacityObservation{
					Billing: "subscription",
					Status:  CapacityStatus{Available: false, Exhausted: true},
					RateLimits: &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &full,
							Status:      telemetry.RateLimitStatusExhausted,
							ResetAt:     &reset5h,
							ObservedAt:  &t3,
						},
					},
				}, nil
			},
		}, t3); err != nil {
			t.Fatalf("zero balance PollProvider() = %v", err)
		}
		snap = usage.Snapshot("antigravity")
		if snap.Availability != "exhausted" || !snap.ResetAt.Equal(reset5h) {
			t.Fatalf("zero balance snapshot = %+v, want exhausted with ResetAt=%v", snap, reset5h)
		}
	})

	t.Run("exhausted weekly window without reset preserves unknown reset and expires once stale during five-hour updates", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		t0 := base
		t1 := base.Add(time.Hour)
		t2 := base.Add(ProviderAvailabilityMaxAge + time.Minute)
		reset5h1 := t1.Add(4 * time.Hour)
		reset5h2 := t2.Add(4 * time.Hour)
		full := 100.0
		low := 20.0
		next := 25.0

		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &low,
				Status:      telemetry.RateLimitStatusAvailable,
				ResetAt:     &reset5h1,
				ObservedAt:  &t0,
			},
			Secondary: &telemetry.RateLimitBucket{
				WindowKind:  "weekly",
				PercentUsed: &full,
				Status:      telemetry.RateLimitStatusExhausted,
				ObservedAt:  &t0,
			},
		})
		snap := usage.Snapshot("codex")
		if snap.Availability != "exhausted" || !snap.ResetAt.IsZero() || !snap.StatusObservedAt.Equal(t0) {
			t.Fatalf("initial exhausted weekly snapshot = %+v, want exhausted with zero ResetAt at %v", snap, t0)
		}

		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &low,
				Status:      telemetry.RateLimitStatusAvailable,
				ResetAt:     &reset5h1,
				ObservedAt:  &t1,
			},
		})
		snap = usage.Snapshot("codex")
		if snap.Availability != "exhausted" || !snap.ResetAt.IsZero() || !snap.StatusObservedAt.Equal(t0) {
			t.Fatalf("after fresh five_hour update snapshot = %+v, want exhausted with zero ResetAt (not five_hour reset %v) and StatusObservedAt=%v", snap, reset5h1, t0)
		}

		usage.Observe("codex", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{
				WindowKind:  "five_hour",
				PercentUsed: &next,
				Status:      telemetry.RateLimitStatusAvailable,
				ResetAt:     &reset5h2,
				ObservedAt:  &t2,
			},
		})
		snap = usage.Snapshot("codex")
		if snap.Availability != "available" || !snap.ResetAt.IsZero() || !snap.StatusObservedAt.Equal(t2) {
			t.Fatalf("after stale weekly exhaustion snapshot = %+v, want available with zero ResetAt at %v", snap, t2)
		}
	})

	t.Run("evicts oldest entry once capacity reaches limit so new identities record readings", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		for i := range maxProviderUsageEntries {
			at := base.Add(time.Duration(i) * time.Minute)
			pct := float64(i % 90)
			usage.ObserveUpdateForIdentity("codex", fmt.Sprintf("id-%02d", i), AgentUpdate{
				Billing: "subscription",
				RateLimits: &telemetry.RateLimits{
					Primary: &telemetry.RateLimitBucket{
						WindowKind:  "five_hour",
						PercentUsed: &pct,
						ObservedAt:  &at,
					},
				},
			})
		}
		newestAt := base.Add(2 * time.Hour)
		newestPct := 42.0
		usage.ObserveUpdateForIdentity("codex", "id-new", AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{
					WindowKind:  "five_hour",
					PercentUsed: &newestPct,
					ObservedAt:  &newestAt,
				},
			},
		})
		gotNew := usage.SnapshotForIdentity("codex", "id-new")
		if gotNew.Availability != "available" || len(gotNew.Windows) != 1 || gotNew.Windows[0].PercentUsed == nil || *gotNew.Windows[0].PercentUsed != 42 {
			t.Fatalf("new identity snapshot after eviction = %+v, want available 42%%", gotNew)
		}
		if evicted := usage.SnapshotForIdentity("codex", "id-00"); evicted.Availability != "" || len(evicted.Windows) != 0 {
			t.Fatalf("oldest identity id-00 was not evicted: %+v", evicted)
		}
		if len(usage.entries) != maxProviderUsageEntries {
			t.Fatalf("entries len = %d, want %d", len(usage.entries), maxProviderUsageEntries)
		}
	})

	t.Run("active turn update for one identity supersedes its polled reading without clobbering sibling identity", func(t *testing.T) {
		t.Parallel()
		usage := &ProviderUsage{}
		cfgA := config.AgentBackend{ID: "shared-codex", Kind: config.AgentBackendCodex, Provider: "provider-a"}
		cfgB := config.AgentBackend{ID: "shared-codex", Kind: config.AgentBackendCodex, Provider: "provider-b"}
		idA := config.ProviderIdentity(cfgA)
		idB := config.ProviderIdentity(cfgB)

		pollAt := base
		pctA := 15.0
		pctB := 80.0
		usage.ObserveUpdateForIdentity(cfgA.ID, idA, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pctA, ObservedAt: &pollAt},
			},
		})
		usage.ObserveUpdateForIdentity(cfgB.ID, idB, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pctB, ObservedAt: &pollAt},
			},
		})

		turnAt := base.Add(10 * time.Minute)
		turnPctA := 65.0
		usage.ObserveUpdateForIdentity(cfgA.ID, idA, AgentUpdate{
			Billing: "subscription",
			RateLimits: &telemetry.RateLimits{
				Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &turnPctA, ObservedAt: &turnAt},
			},
		})

		snapA := usage.SnapshotForIdentity(cfgA.ID, idA)
		snapB := usage.SnapshotForIdentity(cfgB.ID, idB)
		if len(snapA.Windows) != 1 || snapA.Windows[0].PercentUsed == nil || *snapA.Windows[0].PercentUsed != 65 || !snapA.StatusObservedAt.Equal(turnAt) {
			t.Fatalf("identity A snapshot = %+v, want 65%% at %v", snapA, turnAt)
		}
		if len(snapB.Windows) != 1 || snapB.Windows[0].PercentUsed == nil || *snapB.Windows[0].PercentUsed != 80 || !snapB.StatusObservedAt.Equal(pollAt) {
			t.Fatalf("identity B snapshot = %+v, want 80%% at %v", snapB, pollAt)
		}
	})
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
