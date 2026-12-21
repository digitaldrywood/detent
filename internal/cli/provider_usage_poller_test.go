package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/digitaldrywood/detent/internal/claudecode"
	"github.com/digitaldrywood/detent/internal/cli/remoterunner"
	"github.com/digitaldrywood/detent/internal/codex"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	hubprovider "github.com/digitaldrywood/detent/internal/hubclient/provider"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/piagent"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/testutil/fakehub"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type fakePollerAccountBackend struct {
	info func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error)
}

func (fakePollerAccountBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (b fakePollerAccountBackend) AccountInfo(ctx context.Context, req runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
	return b.info(ctx, req)
}

type fakePollerCapacityBackend struct {
	account string
	read    func(context.Context) (runner.CapacityObservation, error)
}

func (fakePollerCapacityBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (b fakePollerCapacityBackend) CapacityAccount() string { return b.account }

func (b fakePollerCapacityBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.read(ctx)
}

func TestProviderUsagePoller(t *testing.T) {
	t.Parallel()

	t.Run("startup and jittered hourly refresh for multiple distinct agents", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 4,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "antigravity", Kind: workflowconfig.AgentBackendAntigravity},
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
							{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
							{ID: "opencode", Kind: workflowconfig.AgentBackendOpenCode},
							{ID: "pi", Kind: workflowconfig.AgentBackendPiAgent, Provider: "anthropic"},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var agyCalls, codexCalls, claudeCalls, opencodeCalls, piCalls atomic.Int32
			jitterDelay := 57 * time.Minute

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(time.Duration) time.Duration { return jitterDelay },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						switch backend.ID {
						case "antigravity":
							return fakePollerCapacityBackend{
								account: "agy-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									n := agyCalls.Add(1)
									now := time.Now().UTC()
									pct := float64(10 * n)
									reset := now.Add(4 * time.Hour)
									return runner.CapacityObservation{
										Billing: "subscription",
										Status:  runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ResetAt: &reset, ObservedAt: &now},
										},
									}, nil
								},
							}, nil
						case "codex":
							return fakePollerCapacityBackend{
								account: "codex-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									n := codexCalls.Add(1)
									now := time.Now().UTC()
									pct := 30.0
									status := runner.CapacityStatus{Available: true}
									bucketStatus := ""
									if n >= 2 {
										pct = 100.0
										bucketStatus = telemetry.RateLimitStatusExhausted
									}
									reset := now.Add(3 * time.Hour)
									return runner.CapacityObservation{
										AccountID:    "acct-codex",
										AccountLabel: "codex@example.com",
										AccountKnown: true,
										Billing:      "subscription",
										Status:       status,
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{
												WindowKind:  "five_hour",
												PercentUsed: &pct,
												Status:      bucketStatus,
												ResetAt:     &reset,
												ObservedAt:  &now,
											},
										},
									}, nil
								},
							}, nil
						case "claude":
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									claudeCalls.Add(1)
									return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "claude@example.com", AccountKnown: true}, nil
								},
							}, nil
						case "opencode":
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									opencodeCalls.Add(1)
									return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "opencode@example.com", AccountKnown: true}, nil
								},
							}, nil
						case "pi":
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									piCalls.Add(1)
									return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "pi@example.com", AccountKnown: true}, nil
								},
							}, nil
						default:
							return nil, errors.New("unexpected backend")
						}
					},
				})
			}()

			synctest.Wait()
			if agyCalls.Load() != 1 || codexCalls.Load() != 1 || claudeCalls.Load() != 1 || opencodeCalls.Load() != 1 || piCalls.Load() != 1 {
				t.Fatalf("startup calls = agy:%d codex:%d claude:%d opencode:%d pi:%d, want 1 each", agyCalls.Load(), codexCalls.Load(), claudeCalls.Load(), opencodeCalls.Load(), piCalls.Load())
			}
			for _, id := range []string{"claude", "opencode", "pi"} {
				if snap := usage.Snapshot(id); snap.Availability != "unknown" || snap.StatusObservedAt.IsZero() {
					t.Fatalf("%s startup snapshot = %+v, want unknown availability with non-zero StatusObservedAt", id, snap)
				}
			}
			piStartupObservedAt := usage.Snapshot("pi").StatusObservedAt

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					return []runner.AgentModel{{ID: backend.ID + "-model", Model: backend.ID + "-model"}}, nil
				},
			}, usage)

			reports, err := source(t.Context())
			if err != nil || len(reports) != 5 {
				t.Fatalf("startup reports = (%+v, %v), want 5 reports", reports, err)
			}
			byID := make(map[string]providercapacityReportView, len(reports))
			for _, r := range reports {
				byID[r.Backend] = providercapacityReportView{
					availability: r.Availability,
					billing:      r.Billing,
					label:        r.AccountLabel,
					resetAt:      r.ResetAt,
					windows:      len(r.UsageWindows),
					percent:      firstPercent(r.UsageWindows),
				}
			}
			if byID["antigravity"].availability != "available" || byID["antigravity"].percent != 10 {
				t.Fatalf("antigravity startup report = %+v", byID["antigravity"])
			}
			if byID["codex"].availability != "available" || byID["codex"].percent != 30 || byID["codex"].label != "codex@example.com" {
				t.Fatalf("codex startup report = %+v", byID["codex"])
			}
			if byID["claude"].availability != "unknown" || byID["claude"].billing != "subscription" || byID["claude"].label != "claude@example.com" {
				t.Fatalf("claude startup report = %+v", byID["claude"])
			}
			if byID["opencode"].availability != "unknown" || byID["opencode"].billing != "subscription" || byID["opencode"].label != "opencode@example.com" {
				t.Fatalf("opencode startup report = %+v", byID["opencode"])
			}
			if byID["pi"].availability != "unknown" || byID["pi"].billing != "subscription" || byID["pi"].label != "pi@example.com" {
				t.Fatalf("pi startup report = %+v", byID["pi"])
			}

			// Active turn supersedes startup poll immediately.
			activeAt := time.Now().UTC().Add(10 * time.Minute)
			activePct := 65.0
			usage.ObserveUpdate("antigravity", runner.AgentUpdate{
				Billing: "subscription",
				RateLimits: &telemetry.RateLimits{
					Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &activePct, ObservedAt: &activeAt},
				},
			})
			reports, err = source(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range reports {
				if r.Backend == "antigravity" && firstPercent(r.UsageWindows) != 65 {
					t.Fatalf("active turn did not supersede startup poll: %+v", r)
				}
			}

			// Advance past jittered hourly delay to trigger second poll.
			time.Sleep(jitterDelay)
			synctest.Wait()
			if agyCalls.Load() != 2 || codexCalls.Load() != 2 || claudeCalls.Load() != 2 || opencodeCalls.Load() != 2 || piCalls.Load() != 2 {
				t.Fatalf("hourly calls = agy:%d codex:%d claude:%d opencode:%d pi:%d, want 2 each", agyCalls.Load(), codexCalls.Load(), claudeCalls.Load(), opencodeCalls.Load(), piCalls.Load())
			}
			if piSnap := usage.Snapshot("pi"); piSnap.Availability != "unknown" || !piSnap.StatusObservedAt.After(piStartupObservedAt) {
				t.Fatalf("pi hourly snapshot = %+v, want refreshed unknown observation after %v", piSnap, piStartupObservedAt)
			}
			reports, err = source(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range reports {
				switch r.Backend {
				case "antigravity":
					if r.Availability != "available" || firstPercent(r.UsageWindows) != 20 {
						t.Fatalf("antigravity hourly report = %+v", r)
					}
				case "codex":
					if r.Availability != "exhausted" || r.ResetAt.IsZero() || firstPercent(r.UsageWindows) != 100 {
						t.Fatalf("codex hourly report = %+v", r)
					}
				}
			}

			cancel()
			<-done
		})
	})

	t.Run("unauthenticated and missing CLIs skipped cleanly without affecting other agents", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 2,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "missing-cli", Kind: workflowconfig.AgentBackendAntigravity},
							{ID: "unauth-claude", Kind: workflowconfig.AgentBackendClaudeCode},
							{ID: "unauth-opencode", Kind: workflowconfig.AgentBackendOpenCode},
							{ID: "unauth-codex", Kind: workflowconfig.AgentBackendCodex},
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var unauthCodexReadCalls atomic.Int32
			var logMu sync.Mutex
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logs}, nil))

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					logger:        logger,
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						switch backend.ID {
						case "missing-cli":
							return nil, errors.New("binary not found")
						case "unauth-claude", "unauth-opencode":
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, nil
								},
							}, nil
						case "unauth-codex":
							return fakePollerCatalogAndCapacityBackend{
								account: "unauth-codex-home",
								list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
									return nil, codex.ErrSubscriptionAuthRequired
								},
								read: func(context.Context) (runner.CapacityObservation, error) {
									unauthCodexReadCalls.Add(1)
									return runner.CapacityObservation{}, nil
								},
							}, nil
						case "codex":
							return fakePollerCapacityBackend{
								account: "codex-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									now := time.Now().UTC()
									pct := 12.0
									return runner.CapacityObservation{
										AccountID:    "acct-1",
										AccountLabel: "ok@example.com",
										AccountKnown: true,
										Billing:      "subscription",
										Status:       runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
										},
									}, nil
								},
							}, nil
						default:
							return nil, errors.New("unexpected")
						}
					},
				})
			}()

			synctest.Wait()
			snap := usage.Snapshot("codex")
			if snap.Availability != "available" || snap.AccountLabel != "ok@example.com" || len(snap.Windows) != 1 {
				t.Fatalf("codex snapshot = %+v, want available", snap)
			}
			for _, id := range []string{"unauth-claude", "unauth-opencode"} {
				if unauth := usage.Snapshot(id); unauth.Availability != "" || !unauth.StatusObservedAt.IsZero() || unauth.AccountLabel != "" {
					t.Fatalf("%s snapshot = %+v", id, unauth)
				}
			}
			if got := unauthCodexReadCalls.Load(); got != 0 {
				t.Fatalf("unauth-codex ReadCapacity calls = %d, want 0", got)
			}
			logMu.Lock()
			logged := logs.String()
			logMu.Unlock()
			if !strings.Contains(logged, "missing-cli") {
				t.Fatalf("expected warning log for missing-cli, got %q", logged)
			}
			if !strings.Contains(logged, "backend=unauth-codex") || !strings.Contains(logged, "error=auth_required") {
				t.Fatalf("expected auth_required warning for unauth-codex, got %q", logged)
			}

			cancel()
			<-done
		})
	})

	t.Run("timeout leaves heartbeats responsive and preserves prior valid observation until stale", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 2,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "antigravity", Kind: workflowconfig.AgentBackendAntigravity},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var calls atomic.Int32
			var logMu sync.Mutex
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, nil))

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					timeout:       5 * time.Second,
					jitter:        func(d time.Duration) time.Duration { return d },
					logger:        logger,
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						if backend.ID != "antigravity" {
							return fakePollerNoopBackend{}, nil
						}
						return fakePollerCapacityBackend{
							account: "agy",
							read: func(ctx context.Context) (runner.CapacityObservation, error) {
								if calls.Add(1) == 1 {
									now := time.Now().UTC()
									pct := 22.0
									return runner.CapacityObservation{
										Billing: "subscription",
										Status:  runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
										},
									}, nil
								}
								<-ctx.Done()
								return runner.CapacityObservation{}, ctx.Err()
							},
						}, nil
					},
				})
			}()

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "runner", time.Now, providerReportProbes{
				models: func(context.Context, workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					return []runner.AgentModel{{ID: "gemini", Model: "gemini"}}, nil
				},
			}, usage)

			synctest.Wait()
			reports, err := source(t.Context())
			if err != nil {
				t.Fatalf("startup source() err = %v", err)
			}
			if got := findReportByBackend(t, reports, "antigravity"); got.Availability != "available" {
				t.Fatalf("startup report = %+v, want available", got)
			}

			// Trigger second poll which hangs until its 5s timeout.
			time.Sleep(time.Hour)
			synctest.Wait()

			// While the poll is hanging, heartbeat source() must remain immediately responsive and keep prior valid state.
			reports, err = source(t.Context())
			if err != nil {
				t.Fatalf("during-timeout source() err = %v", err)
			}
			if got := findReportByBackend(t, reports, "antigravity"); got.Availability != "available" {
				t.Fatalf("during-timeout report = %+v, want available", got)
			}

			// Let the 5s timeout fire.
			time.Sleep(5 * time.Second)
			synctest.Wait()
			reports, err = source(t.Context())
			if err != nil {
				t.Fatalf("post-timeout source() err = %v", err)
			}
			if got := findReportByBackend(t, reports, "antigravity"); got.Availability != "available" {
				t.Fatalf("post-timeout report = %+v, want prior available preserved", got)
			}

			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if !strings.Contains(logged, "backend=antigravity") || !strings.Contains(logged, "error=timeout") {
				t.Fatalf("expected timeout warning with backend ID and safe error class, got %q", logged)
			}

			// Advance past providerAvailabilityMaxAge (2h) with another failing poll; stale status falls back to unknown.
			time.Sleep(time.Hour + 5*time.Second)
			synctest.Wait()
			reports, err = source(t.Context())
			if err != nil {
				t.Fatalf("stale source() err = %v", err)
			}
			if got := findReportByBackend(t, reports, "antigravity"); got.Availability != "unknown" {
				t.Fatalf("stale report = %+v, want unknown after max age", got)
			}

			cancel()
			<-done
		})
	})

	t.Run("provider rpc error logs safe classification without leaking response body secrets", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const secret = "sentinel-codex-rpc-secret-554433"
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 2,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var logMu sync.Mutex
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, nil))

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					logger:        logger,
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: "codex-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								return nil, &codex.ResponseError{
									Request: "model/list",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								return runner.CapacityObservation{}, &codex.ResponseError{
									Request: "account/rateLimits/read",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							},
						}, nil
					},
				})
			}()

			synctest.Wait()

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage),
			}, usage)
			reports, err := source(t.Context())
			if !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(reports) != 0 {
				t.Fatalf("source() after ListModels ResponseError = (%+v, %v), want ErrCatalogUnavailable with no reports", reports, err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "Bearer") {
				t.Fatalf("ErrCatalogUnavailable leaked provider error payload: %q", err.Error())
			}

			cancel()
			<-done

			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if strings.Contains(logged, secret) || strings.Contains(logged, "Bearer") {
				t.Fatalf("poller warning leaked provider error payload: %q", logged)
			}
			if !strings.Contains(logged, "backend=codex") || !strings.Contains(logged, "error=provider_rpc_error") {
				t.Fatalf("poller warning missing safe error classification: %q", logged)
			}
		})
	})

	t.Run("cached catalog keeps heartbeat non-blocking and preserves live capacity when ListModels fails", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 2,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			catalogStarted := make(chan struct{})
			releaseCatalog := make(chan struct{})
			var failCatalog atomic.Bool
			failCatalog.Store(true)

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: "codex-home",
							list: func(ctx context.Context, _ runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								select {
								case <-catalogStarted:
								default:
									close(catalogStarted)
								}
								select {
								case <-releaseCatalog:
								case <-ctx.Done():
									return nil, ctx.Err()
								}
								if failCatalog.Load() {
									return nil, errors.New("temporary catalog rpc error")
								}
								return []runner.AgentModel{{ID: "gpt-discovered", Model: "gpt-discovered"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								now := time.Now().UTC()
								pct := 18.0
								return runner.CapacityObservation{
									Billing: "subscription",
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
									},
								}, nil
							},
						}, nil
					},
				})
			}()

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage),
			}, usage)

			<-catalogStarted
			// While ListModels is blocked (pending first discovery), heartbeat report generation must return
			// immediately without blocking and must NOT advertise unverified configured routes or provider_default.
			reports, err := source(t.Context())
			if !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(reports) != 0 {
				t.Fatalf("while catalog probe held open, source() = (%+v, %v), want ErrCatalogUnavailable with no reports", reports, err)
			}

			// Release the first probe (ListModels fails transiently, ReadCapacity succeeds at 18%):
			// catalog discovery must stay independent of usage history and return ErrCatalogUnavailable,
			// while retaining the valid 18% idle capacity observation for when discovery recovers.
			close(releaseCatalog)
			synctest.Wait()
			reports, err = source(t.Context())
			if !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(reports) != 0 {
				t.Fatalf("after failed catalog probe with valid capacity, source() = (%+v, %v), want ErrCatalogUnavailable with no reports", reports, err)
			}
			snap := usage.Snapshot("codex")
			if snap.Availability != "available" || firstPercent(snap.Windows) != 18 {
				t.Fatalf("after failed catalog probe, usage snapshot = %+v, want available with 18%% usage", snap)
			}

			// Next hourly poll succeeds: discovered model and live availability flow into heartbeats.
			failCatalog.Store(false)
			time.Sleep(time.Hour)
			synctest.Wait()
			reports, err = source(t.Context())
			if err != nil || len(reports) != 1 {
				t.Fatalf("after recovered catalog probe, source() = (%+v, %v)", reports, err)
			}
			if !slices.Contains(reports[0].Models, "gpt-discovered") || reports[0].Availability != "available" {
				t.Fatalf("recovered report = %+v, want gpt-discovered and available", reports[0])
			}

			cancel()
			<-done
		})
	})

	t.Run("distinct provider identities sharing one backend ID preserve both discovery catalogs and isolate account usage across a poll round", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			writeWorkflow := func(name, provider, routeModel string) globalconfig.Project {
				t.Helper()
				path := filepath.Join(t.TempDir(), "WORKFLOW.md")
				raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-shared\n      kind: codex\n      provider: %s\n    - id: shared-usage\n      kind: antigravity\n      provider: %s\n  routes:\n    - name: default\n      default: true\n      backend: codex-shared\n      model: %s\n---\nWork on the issue.\n", provider, provider, routeModel)
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				return globalconfig.Project{ID: name, Workflow: path}
			}
			cfg := globalconfig.Config{
				Client: globalconfig.HubClient{IdentityFile: "enrolled"},
				Projects: []globalconfig.Project{
					writeWorkflow("proj-a", "provider-a", "route-a"),
					writeWorkflow("proj-b", "provider-b", "route-b"),
				},
			}
			usage := &runner.ProviderUsage{}
			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						if backend.ID == "shared-usage" {
							return fakePollerCapacityBackend{
								account: backend.Provider + "-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									now := time.Now().UTC()
									pct := 25.0
									label := "acct-a@example.com"
									acctID := "acct-a"
									if backend.Provider == "provider-b" {
										pct = 80.0
										label = "acct-b@example.com"
										acctID = "acct-b"
									}
									return runner.CapacityObservation{
										Billing:       "subscription",
										AccountID:     acctID,
										AccountLabel:  label,
										AccountKnown:  true,
										Authenticated: true,
										Status:        runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{
												WindowKind:  "five_hour",
												PercentUsed: &pct,
												ObservedAt:  &now,
											},
										},
									}, nil
								},
							}, nil
						}
						return fakePollerCatalogAndCapacityBackend{
							account: backend.Provider + "-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								if backend.Provider == "provider-a" {
									return []runner.AgentModel{{ID: "discovered-a", Model: "discovered-a"}}, nil
								}
								return []runner.AgentModel{{ID: "discovered-b", Model: "discovered-b"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								return runner.CapacityObservation{}, runner.ErrCapacityReadUnsupported
							},
						}, nil
					},
				})
			}()

			synctest.Wait()

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage),
			}, usage)
			reports, err := source(t.Context())
			if err != nil || len(reports) != 2 {
				t.Fatalf("source() = (%+v, %v), want 2 merged backend reports", reports, err)
			}
			if err := providercapacity.Validate(reports); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			codexIdx := slices.IndexFunc(reports, func(r providercapacity.Report) bool { return r.Backend == "codex-shared" })
			usageIdx := slices.IndexFunc(reports, func(r providercapacity.Report) bool { return r.Backend == "shared-usage" })
			if codexIdx < 0 || usageIdx < 0 {
				t.Fatalf("missing expected reports: %+v", reports)
			}
			codexReport := reports[codexIdx]
			if len(codexReport.LocalBackends) != 2 {
				t.Fatalf("LocalBackends = %+v, want 2 distinct identities", codexReport.LocalBackends)
			}
			if !slices.Contains(codexReport.LocalBackends[0].Models, "discovered-a") || !slices.Contains(codexReport.LocalBackends[1].Models, "discovered-b") {
				t.Fatalf("distinct identity discovery models lost: %+v", codexReport.LocalBackends)
			}
			if !slices.Contains(codexReport.Models, "discovered-a") || !slices.Contains(codexReport.Models, "discovered-b") {
				t.Fatalf("merged report models missing discovery models: %+v", codexReport.Models)
			}
			usageReport := reports[usageIdx]
			if len(usageReport.LocalBackends) != 2 {
				t.Fatalf("shared-usage LocalBackends = %+v, want 2 distinct identities", usageReport.LocalBackends)
			}
			if usageReport.Provider != "provider-a" || usageReport.AccountLabel != "acct-a@example.com" || usageReport.Availability != "available" || firstPercent(usageReport.UsageWindows) != 25 {
				t.Fatalf("shared-usage report = %+v, want provider-a / acct-a@example.com / 25%%", usageReport)
			}
			snapA := usage.SnapshotForIdentity("shared-usage", usageReport.LocalBackends[0].Identity)
			snapB := usage.SnapshotForIdentity("shared-usage", usageReport.LocalBackends[1].Identity)
			if snapA.AccountLabel != "acct-a@example.com" || firstPercent(snapA.Windows) != 25 {
				t.Fatalf("identity A snapshot = %+v, want acct-a@example.com / 25%%", snapA)
			}
			if snapB.AccountLabel != "acct-b@example.com" || firstPercent(snapB.Windows) != 80 {
				t.Fatalf("identity B snapshot = %+v, want acct-b@example.com / 80%%", snapB)
			}
			if ambiguous := usage.Snapshot("shared-usage"); ambiguous.AccountLabel != "" || len(ambiguous.Windows) != 0 {
				t.Fatalf("unscoped Snapshot(shared-usage) = %+v, want empty for ambiguous multi-identity backend", ambiguous)
			}

			reservation := &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "shared-usage", Model: "provider_default"},
				Report:      usageReport,
			}
			activeAt := time.Now().UTC().Add(5 * time.Minute)
			activePct := 95.0
			usage.ObserveUpdateForIdentity("shared-usage", usageReport.LocalBackends[0].Identity, runner.AgentUpdate{
				Billing: "subscription",
				RateLimits: &telemetry.RateLimits{
					Primary: &telemetry.RateLimitBucket{
						WindowKind:  "five_hour",
						PercentUsed: &activePct,
						ObservedAt:  &activeAt,
					},
				},
			})
			reports, err = source(t.Context())
			if err != nil {
				t.Fatalf("source() after active turn = %v", err)
			}
			usageIdx = slices.IndexFunc(reports, func(r providercapacity.Report) bool { return r.Backend == "shared-usage" })
			if usageIdx < 0 {
				t.Fatalf("missing shared-usage report after active turn: %+v", reports)
			}
			updatedReport := reports[usageIdx]
			if updatedReport.Provider != "provider-a" || updatedReport.AccountLabel != "acct-a@example.com" || firstPercent(updatedReport.UsageWindows) != 95 {
				t.Fatalf("shared-usage report after identity A turn = %+v, want provider-a / acct-a@example.com / 95%%", updatedReport)
			}

			err = hubprovider.ValidateStart(t.Context(), reservation, tracker.NativeExecutionIdentity{Role: "code", Backend: "shared-usage", Model: "provider_default"}, source, func(err error) error { return err })
			if err != nil {
				t.Fatalf("usage update invalidated existing reservation: %v", err)
			}

			cancel()
			<-done

			// Boundary: first identity's catalog fills 126 discovered IDs while a second identity sharing
			// the same backend ID requires a distinct route; both routes and a healthy peer must survive
			// within MaxModels without failing heartbeat validation.
			peerPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
			peerRaw := "---\nagents:\n  backends:\n    - id: claude-peer\n      kind: claude_code\n  routes:\n    - name: default\n      default: true\n      backend: claude-peer\n      model: claude-sonnet-4-5\n---\nWork on the issue.\n"
			if err := os.WriteFile(peerPath, []byte(peerRaw), 0o600); err != nil {
				t.Fatal(err)
			}
			boundaryCfg := globalconfig.Config{
				Client: globalconfig.HubClient{IdentityFile: "enrolled"},
				Projects: []globalconfig.Project{
					writeWorkflow("proj-a-max", "provider-a", "route-a"),
					writeWorkflow("proj-b-max", "provider-b", "route-b"),
					{ID: "proj-peer", Workflow: peerPath},
				},
			}
			firstCatalog := make([]runner.AgentModel, providercapacity.MaxModels-2)
			for i := range firstCatalog {
				id := fmt.Sprintf("discovered-a-%03d", i)
				firstCatalog[i] = runner.AgentModel{ID: id, Model: id}
			}
			boundaryUsage := &runner.ProviderUsage{}
			boundaryCtx, boundaryCancel := context.WithCancel(t.Context())
			boundaryDone := make(chan struct{})
			go func() {
				defer close(boundaryDone)
				runProviderUsagePoller(boundaryCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return boundaryCfg },
					usage:         boundaryUsage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						if backend.ID == "claude-peer" {
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									return runner.AgentAccountInfo{Billing: "subscription", AccountLabel: "peer@example.com", AccountKnown: true}, nil
								},
							}, nil
						}
						return fakePollerCatalogAndCapacityBackend{
							account: backend.Provider + "-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								if backend.Provider == "provider-a" {
									return firstCatalog, nil
								}
								return []runner.AgentModel{{ID: "discovered-b-000", Model: "discovered-b-000"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								return runner.CapacityObservation{}, runner.ErrCapacityReadUnsupported
							},
						}, nil
					},
				})
			}()

			synctest.Wait()

			boundarySource := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return boundaryCfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(boundaryUsage),
			}, boundaryUsage)
			boundaryReports, err := boundarySource(t.Context())
			if err != nil {
				t.Fatalf("boundary source() error = %v", err)
			}
			if len(boundaryReports) != 3 {
				t.Fatalf("boundaryReports = %d, want 3 (codex-shared + shared-usage + claude-peer)", len(boundaryReports))
			}
			if err := providercapacity.Validate(boundaryReports); err != nil {
				t.Fatalf("boundary Validate() = %v", err)
			}
			sharedIdx := slices.IndexFunc(boundaryReports, func(r providercapacity.Report) bool { return r.Backend == "codex-shared" })
			if sharedIdx < 0 {
				t.Fatalf("codex-shared report missing: %+v", boundaryReports)
			}
			sharedReport := boundaryReports[sharedIdx]
			if len(sharedReport.Models) > providercapacity.MaxModels {
				t.Fatalf("codex-shared models len = %d, want <= %d", len(sharedReport.Models), providercapacity.MaxModels)
			}
			if !slices.Contains(sharedReport.Models, "route-a") || !slices.Contains(sharedReport.Models, "route-b") || !slices.Contains(sharedReport.Models, "provider_default") {
				t.Fatalf("codex-shared models missing required routes: %+v", sharedReport.Models)
			}
			if len(sharedReport.LocalBackends) != 2 || !slices.Contains(sharedReport.LocalBackends[0].Models, "route-a") || !slices.Contains(sharedReport.LocalBackends[1].Models, "route-b") {
				t.Fatalf("codex-shared LocalBackends missing identity routes: %+v", sharedReport.LocalBackends)
			}
			peerIdx := slices.IndexFunc(boundaryReports, func(r providercapacity.Report) bool { return r.Backend == "claude-peer" })
			if peerIdx < 0 || boundaryReports[peerIdx].AccountLabel != "peer@example.com" {
				t.Fatalf("healthy peer report lost or corrupted: %+v", boundaryReports)
			}

			boundaryCancel()
			<-boundaryDone
		})
	})

	t.Run("oversized or failed catalog preserves prior valid catalog and isolates healthy peers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 2,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
							{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
						},
					},
				},
			}
			oversized := make([]runner.AgentModel, providercapacity.MaxModels)
			for i := range oversized {
				id := fmt.Sprintf("oversized-%03d", i)
				oversized[i] = runner.AgentModel{ID: id, Model: id}
			}

			// Case 1: valid catalog followed by oversized 128-model catalog keeps prior valid catalog and peer report.
			usage := &runner.ProviderUsage{}
			var returnOversized atomic.Bool
			var logMu sync.Mutex
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, nil))

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					logger:        logger,
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: backend.ID + "-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								if backend.ID == "codex" && returnOversized.Load() {
									return oversized, nil
								}
								return []runner.AgentModel{{ID: backend.ID + "-valid", Model: backend.ID + "-valid"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								now := time.Now().UTC()
								pct := 10.0
								return runner.CapacityObservation{
									Billing: "subscription",
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
									},
								}, nil
							},
						}, nil
					},
				})
			}()

			synctest.Wait()
			returnOversized.Store(true)
			time.Sleep(time.Hour)
			synctest.Wait()

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage),
			}, usage)
			reports, err := source(t.Context())
			if err != nil || len(reports) != 2 {
				t.Fatalf("after oversized catalog with prior valid catalog, source() = (%+v, %v), want 2 valid reports", reports, err)
			}
			if err := providercapacity.Validate(reports); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			codexIdx := slices.IndexFunc(reports, func(r providercapacity.Report) bool { return r.Backend == "codex" })
			if codexIdx < 0 || !slices.Contains(reports[codexIdx].Models, "codex-valid") {
				t.Fatalf("codex prior valid catalog not preserved: %+v", reports)
			}
			cancel()
			<-done

			logMu.Lock()
			logged := logBuf.String()
			logMu.Unlock()
			if !strings.Contains(logged, "backend=codex") || !strings.Contains(logged, "error=invalid_catalog") {
				t.Fatalf("expected invalid_catalog warning for codex, got %q", logged)
			}

			// Case 2: failed backend without prior catalog or live usage is omitted while healthy peer still reports.
			usage2 := &runner.ProviderUsage{}
			pollerCtx2, cancel2 := context.WithCancel(t.Context())
			done2 := make(chan struct{})
			go func() {
				defer close(done2)
				runProviderUsagePoller(pollerCtx2, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage2,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: backend.ID + "-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								if backend.ID == "codex" {
									return oversized, nil
								}
								return []runner.AgentModel{{ID: "claude-valid", Model: "claude-valid"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								if backend.ID == "codex" {
									return runner.CapacityObservation{}, runner.ErrCapacityReadUnsupported
								}
								now := time.Now().UTC()
								pct := 22.0
								return runner.CapacityObservation{
									Billing: "subscription",
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
									},
								}, nil
							},
						}, nil
					},
				})
			}()

			synctest.Wait()
			source2 := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage2),
			}, usage2)
			reports2, err := source2(t.Context())
			var partial *providercapacity.PartialCatalogError
			if !errors.As(err, &partial) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(reports2) != 1 {
				t.Fatalf("with one oversized backend and one healthy peer, source() = (%+v, %v), want 1 healthy peer report with PartialCatalogError", reports2, err)
			}
			claudeReport := findReportByBackend(t, reports2, "claude")
			if claudeReport.Availability != "available" || !slices.Contains(claudeReport.Models, "claude-valid") {
				t.Fatalf("healthy claude peer report = %+v, want available with claude-valid", claudeReport)
			}
			if err := providercapacity.Validate(reports2); err != nil {
				t.Fatalf("Validate(reports2) = %v", err)
			}
			cancel2()
			<-done2

			// Case 3: successful discovery followed by sign-out excludes the signed-out backend and yields ErrCatalogUnavailable when sole backend.
			usage3 := &runner.ProviderUsage{}
			var signedOut atomic.Bool
			pollerCtx3, cancel3 := context.WithCancel(t.Context())
			done3 := make(chan struct{})
			go func() {
				defer close(done3)
				runProviderUsagePoller(pollerCtx3, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage3,
					interval:      time.Hour,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: backend.ID + "-home",
							list: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								if backend.ID == "codex" && signedOut.Load() {
									return nil, runner.ErrSubscriptionAuthRequired
								}
								return []runner.AgentModel{{ID: backend.ID + "-valid", Model: backend.ID + "-valid"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								now := time.Now().UTC()
								pct := 15.0
								return runner.CapacityObservation{
									Billing: "subscription",
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
									},
								}, nil
							},
						}, nil
					},
				})
			}()

			synctest.Wait()
			source3 := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage3),
			}, usage3)
			initialReports, err := source3(t.Context())
			if err != nil || len(initialReports) != 2 {
				t.Fatalf("before sign-out, source3() = (%+v, %v), want 2 reports", initialReports, err)
			}

			signedOut.Store(true)
			time.Sleep(time.Hour)
			synctest.Wait()

			peerReports, err := source3(t.Context())
			var partial3 *providercapacity.PartialCatalogError
			if !errors.As(err, &partial3) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) || !errors.Is(err, runner.ErrSubscriptionAuthRequired) || len(peerReports) != 1 || peerReports[0].Backend != "claude" {
				t.Fatalf("after codex sign-out with healthy peer, source3() = (%+v, %v), want only claude with PartialCatalogError wrapping ErrSubscriptionAuthRequired", peerReports, err)
			}

			soleCfg := globalconfig.Config{
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 1,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			soleSource := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return soleCfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage3),
			}, usage3)
			soleReports, soleErr := soleSource(t.Context())
			if len(soleReports) != 0 || !errors.Is(soleErr, providercapacity.ErrCatalogUnavailable) || !errors.Is(soleErr, runner.ErrSubscriptionAuthRequired) {
				t.Fatalf("sole backend after sign-out = (%+v, %v), want ErrCatalogUnavailable wrapping ErrSubscriptionAuthRequired", soleReports, soleErr)
			}
			cancel3()
			<-done3
		})
	})

	t.Run("provider capacity file updates between hourly ticks propagate to next heartbeat", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			overridePath := filepath.Join(t.TempDir(), "provider-capacity.json")
			writeOverride := func(accountLabel, availability string, observedAt, resetAt time.Time) {
				t.Helper()
				raw, err := json.Marshal([]providercapacity.Report{{
					Billing:       "subscription",
					Provider:      "openai",
					Backend:       "codex",
					AccountAlias:  "example-runner",
					AccountLabel:  accountLabel,
					Models:        []string{"gpt-5"},
					MaxConcurrent: 4,
					Availability:  availability,
					ResetAt:       resetAt,
					ObservedAt:    observedAt,
				}})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(overridePath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			start := time.Now().UTC()
			writeOverride("ops@example.com", "available", start, time.Time{})

			cfg := globalconfig.Config{
				Client: globalconfig.HubClient{ProviderCapacityFile: overridePath},
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 4,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			configuration := func() globalconfig.Config { return cfg }
			usage := &runner.ProviderUsage{}
			var snapshot atomic.Pointer[providerConfigurationSnapshot]
			var cliPolls atomic.Int32

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration:  configuration,
					usage:          usage,
					publishConfigs: snapshot.Store,
					interval:       time.Hour,
					jitter:         func(d time.Duration) time.Duration { return d },
					buildBackend: func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCapacityBackend{
							account: "codex-home",
							read: func(context.Context) (runner.CapacityObservation, error) {
								cliPolls.Add(1)
								pollAt := time.Now().UTC()
								pct := 25.0
								return runner.CapacityObservation{
									AccountID:    "acct-1",
									AccountLabel: "ops@example.com",
									AccountKnown: true,
									Billing:      "subscription",
									Status:       runner.CapacityStatus{Available: true},
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &pollAt},
									},
								}, nil
							},
						}, nil
					},
				})
			}()
			defer func() {
				cancel()
				<-done
			}()

			synctest.Wait()
			source := runnerProviderReportsWithProbes(t.Context(), configuration, "example-runner", time.Now, providerReportProbes{
				configs: snapshot.Load,
				models:  cachedProviderModels(usage),
			}, usage)

			initialReports, err := source(t.Context())
			if err != nil {
				t.Fatalf("initial heartbeat error = %v", err)
			}
			initialCodex := findReportByBackend(t, initialReports, "codex")
			if initialCodex.AccountLabel != "ops@example.com" || initialCodex.Availability != "available" || initialCodex.State(time.Now().UTC()) != "available" || len(initialCodex.UsageWindows) != 1 || firstPercent(initialCodex.UsageWindows) != 25 {
				t.Fatalf("initial codex report = %+v, want ops@example.com available with 25%% window", initialCodex)
			}
			if got := cliPolls.Load(); got != 1 {
				t.Fatalf("initial CLI poll count = %d, want 1", got)
			}

			time.Sleep(time.Minute)
			synctest.Wait()
			exhaustedAt := time.Now().UTC()
			resetAt := exhaustedAt.Add(30 * time.Minute)
			writeOverride("backup@example.com", "exhausted", exhaustedAt, resetAt)

			time.Sleep(defaultProviderCapacityFileInterval)
			synctest.Wait()

			updatedReports, err := source(t.Context())
			if err != nil {
				t.Fatalf("updated heartbeat error = %v", err)
			}
			updatedCodex := findReportByBackend(t, updatedReports, "codex")
			if updatedCodex.AccountLabel != "backup@example.com" || updatedCodex.Availability != "exhausted" || updatedCodex.State(time.Now().UTC()) != "exhausted" || !updatedCodex.ResetAt.Equal(resetAt) || len(updatedCodex.UsageWindows) != 0 {
				t.Fatalf("updated codex report = %+v (state=%q), want backup@example.com exhausted with reset_at=%v and no windows from prior account", updatedCodex, updatedCodex.State(time.Now().UTC()), resetAt)
			}
			if got := cliPolls.Load(); got != 1 {
				t.Fatalf("CLI poll count between hourly ticks = %d, want 1", got)
			}

			time.Sleep(2 * time.Minute)
			synctest.Wait()
			refreshedAt := time.Now().UTC()
			writeOverride("backup@example.com", "exhausted", refreshedAt, resetAt)

			time.Sleep(defaultProviderCapacityFileInterval)
			synctest.Wait()

			pastMaxAgeReports, err := source(t.Context())
			if err != nil {
				t.Fatalf("post-MaxAge heartbeat error = %v", err)
			}
			pastMaxAgeCodex := findReportByBackend(t, pastMaxAgeReports, "codex")
			if pastMaxAgeCodex.AccountLabel != "backup@example.com" || pastMaxAgeCodex.Availability != "exhausted" || pastMaxAgeCodex.State(time.Now().UTC()) != "exhausted" || !pastMaxAgeCodex.ResetAt.Equal(resetAt) || len(pastMaxAgeCodex.UsageWindows) != 0 {
				t.Fatalf("post-MaxAge codex report = %+v (state=%q), want backup@example.com fresh exhausted past 2m boundary with no windows from prior account", pastMaxAgeCodex, pastMaxAgeCodex.State(time.Now().UTC()))
			}
			if got := cliPolls.Load(); got != 1 {
				t.Fatalf("CLI poll count past 2m boundary = %d, want 1", got)
			}

			time.Sleep(time.Hour)
			synctest.Wait()
			if got := cliPolls.Load(); got != 2 {
				t.Fatalf("CLI poll count after hourly interval = %d, want 2", got)
			}
		})
	})

	t.Run("partial provider capacity file preserves listed backend and reports unlisted polled backend", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			overridePath := filepath.Join(t.TempDir(), "provider-capacity.json")
			writeOverride := func(accountLabel, availability string, observedAt, resetAt time.Time) {
				t.Helper()
				raw, err := json.Marshal([]providercapacity.Report{{
					Billing:       "subscription",
					Provider:      "openai",
					Backend:       "codex",
					AccountAlias:  "example-runner",
					AccountLabel:  accountLabel,
					Models:        []string{"gpt-5"},
					MaxConcurrent: 4,
					Availability:  availability,
					ResetAt:       resetAt,
					ObservedAt:    observedAt,
				}})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(overridePath, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			start := time.Now().UTC()
			writeOverride("ops@example.com", "available", start, time.Time{})

			cfg := globalconfig.Config{
				Client: globalconfig.HubClient{ProviderCapacityFile: overridePath},
				Global: globalconfig.Settings{
					MaxConcurrentAgents: 4,
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
							{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
						},
					},
				},
			}
			configuration := func() globalconfig.Config { return cfg }
			usage := &runner.ProviderUsage{}
			var snapshot atomic.Pointer[providerConfigurationSnapshot]
			var codexPolls, claudePolls atomic.Int32
			claudeReset := start.Add(2 * time.Hour)

			pollerCtx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(pollerCtx, providerUsagePoller{
					configuration:  configuration,
					usage:          usage,
					publishConfigs: snapshot.Store,
					interval:       time.Hour,
					jitter:         func(d time.Duration) time.Duration { return d },
					buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						switch backend.ID {
						case "codex":
							return fakePollerCapacityBackend{
								account: "codex-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									codexPolls.Add(1)
									pollAt := time.Now().UTC()
									pct := 25.0
									return runner.CapacityObservation{
										AccountID:    "acct-codex",
										AccountLabel: "ops@example.com",
										AccountKnown: true,
										Billing:      "subscription",
										Status:       runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &pollAt},
										},
									}, nil
								},
							}, nil
						case "claude":
							return fakePollerCapacityBackend{
								account: "claude-home",
								read: func(context.Context) (runner.CapacityObservation, error) {
									claudePolls.Add(1)
									pollAt := time.Now().UTC()
									pct := 62.0
									return runner.CapacityObservation{
										AccountID:    "acct-claude",
										AccountLabel: "claude@example.com",
										AccountKnown: true,
										Billing:      "subscription",
										Status:       runner.CapacityStatus{Available: true},
										RateLimits: &telemetry.RateLimits{
											Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ResetAt: &claudeReset, ObservedAt: &pollAt},
										},
									}, nil
								},
							}, nil
						default:
							return nil, fmt.Errorf("unexpected backend %q", backend.ID)
						}
					},
				})
			}()
			defer func() {
				cancel()
				<-done
			}()

			synctest.Wait()
			source := runnerProviderReportsWithProbes(t.Context(), configuration, "example-runner", time.Now, providerReportProbes{
				configs: snapshot.Load,
				models:  cachedProviderModels(usage),
			}, usage)

			initialReports, err := source(t.Context())
			if err != nil {
				t.Fatalf("initial heartbeat error = %v", err)
			}
			if len(initialReports) != 2 {
				t.Fatalf("initial heartbeat reports len = %d, want 2: %+v", len(initialReports), initialReports)
			}
			initialCodex := findReportByBackend(t, initialReports, "codex")
			if initialCodex.AccountLabel != "ops@example.com" || initialCodex.Availability != "available" || initialCodex.MaxConcurrent != 4 || !slices.Equal(initialCodex.Models, []string{"gpt-5"}) || len(initialCodex.UsageWindows) != 1 || firstPercent(initialCodex.UsageWindows) != 25 {
				t.Fatalf("initial codex report = %+v, want explicit override declaration merged with 25%% poll", initialCodex)
			}
			initialClaude := findReportByBackend(t, initialReports, "claude")
			if initialClaude.AccountLabel != "claude@example.com" || initialClaude.Billing != "subscription" || initialClaude.Availability != "available" || len(initialClaude.UsageWindows) != 1 || firstPercent(initialClaude.UsageWindows) != 62 || !initialClaude.UsageWindows[0].ResetAt.Equal(claudeReset) {
				t.Fatalf("initial claude report = %+v, want unlisted configured backend with live 62%% poll", initialClaude)
			}
			if codexPolls.Load() != 1 || claudePolls.Load() != 1 {
				t.Fatalf("initial poll counts = (codex=%d, claude=%d), want (1, 1)", codexPolls.Load(), claudePolls.Load())
			}

			time.Sleep(time.Minute)
			synctest.Wait()
			exhaustedAt := time.Now().UTC()
			codexReset := exhaustedAt.Add(30 * time.Minute)
			writeOverride("backup@example.com", "exhausted", exhaustedAt, codexReset)

			time.Sleep(defaultProviderCapacityFileInterval)
			synctest.Wait()

			updatedReports, err := source(t.Context())
			if err != nil {
				t.Fatalf("updated heartbeat error = %v", err)
			}
			if len(updatedReports) != 2 {
				t.Fatalf("updated heartbeat reports len = %d, want 2: %+v", len(updatedReports), updatedReports)
			}
			updatedCodex := findReportByBackend(t, updatedReports, "codex")
			if updatedCodex.AccountLabel != "backup@example.com" || updatedCodex.Availability != "exhausted" || !updatedCodex.ResetAt.Equal(codexReset) || len(updatedCodex.UsageWindows) != 0 {
				t.Fatalf("updated codex report = %+v, want backup@example.com exhausted with no prior windows", updatedCodex)
			}
			updatedClaude := findReportByBackend(t, updatedReports, "claude")
			if updatedClaude.AccountLabel != "claude@example.com" || updatedClaude.Availability != "available" || len(updatedClaude.UsageWindows) != 1 || firstPercent(updatedClaude.UsageWindows) != 62 {
				t.Fatalf("updated claude report = %+v, want unlisted claude observation preserved across override refresh", updatedClaude)
			}
		})
	})
}

type pollerCloudWorkflow struct {
	orchestrator.SchedulingSource
	read func(context.Context) (string, error)
}

func (s pollerCloudWorkflow) ProjectWorkflowMarkdown(ctx context.Context, _ string) (string, error) {
	return s.read(ctx)
}

func TestProviderDiscoverySnapshotRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const secret = "sentinel-private-discovery-error"
		invalidCapacityPath := filepath.Join(t.TempDir(), "invalid-provider-capacity.json")
		if err := os.WriteFile(invalidCapacityPath, []byte("not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := globalconfig.Config{
			Client:   globalconfig.HubClient{ProviderCapacityFile: invalidCapacityPath},
			Projects: []globalconfig.Project{{ID: "example", Workflow: filepath.Join(t.TempDir(), "WORKFLOW.md")}},
		}
		var published atomic.Pointer[providerConfigurationSnapshot]
		var logs bytes.Buffer
		usage := &runner.ProviderUsage{}
		discoveryStarted := make(chan struct{})
		resumeDiscovery := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var reads int
		hub := pollerCloudWorkflow{read: func(ctx context.Context) (string, error) {
			reads++
			id := "cloud-new"
			switch reads {
			case 1:
				close(discoveryStarted)
				select {
				case <-resumeDiscovery:
				case <-ctx.Done():
					return "", ctx.Err()
				}
				id = "cloud-old"
			case 2:
				return "", errors.New(secret)
			}
			return "---\nagents:\n  backends:\n    - id: " + id + "\n      kind: claude_code\n---\nExample workflow.\n", nil
		}}
		var polled []string
		p := providerUsagePoller{
			configuration:  func() globalconfig.Config { return cfg },
			usage:          usage,
			publishConfigs: published.Store,
			loadWorkflow: func(ctx context.Context, selected globalconfig.Project) (workflowconfig.Workflow, error) {
				return project.LoadWorkflowForScheduling(ctx, selected, hub)
			},
			buildBackend: func(_ context.Context, b workflowconfig.AgentBackend) (runner.AgentBackend, error) {
				polled = append(polled, b.ID)
				return fakePollerNoopBackend{}, nil
			},
			logger:  slog.New(slog.NewTextHandler(&logs, nil)),
			timeout: time.Minute,
			now:     time.Now,
		}
		reports := runnerProviderReportsWithProbes(ctx, p.configuration, "example", time.Now, providerReportProbes{
			configs: published.Load,
			models:  cachedProviderModels(usage),
		}, usage)

		done := make(chan struct{})
		go func() {
			defer close(done)
			p.pollOnce(ctx)
		}()
		<-discoveryStarted
		if got, err := reports(t.Context()); len(got) != 0 || !errors.Is(err, providercapacity.ErrCatalogUnavailable) {
			t.Fatalf("reports during cold discovery = (%+v, %v), want ErrCatalogUnavailable with no reports", got, err)
		}
		close(resumeDiscovery)
		<-done

		assertReport := func(want string) {
			t.Helper()
			got, err := reports(t.Context())
			if err != nil || len(got) != 1 || got[0].Backend != want {
				t.Fatalf("reports = (%+v, %v), want only %s", got, err, want)
			}
		}
		assertReport("cloud-old")
		p.pollOnce(ctx)
		assertReport("cloud-old")
		assertReport("cloud-old")
		if logged := logs.String(); strings.Contains(logged, secret) || strings.Count(logged, "provider workflow discovery failed") != 1 || !strings.Contains(logged, "error=provider_error") {
			t.Fatalf("discovery warnings = %q, want one classified warning", logged)
		}
		p.pollOnce(ctx)
		assertReport("cloud-new")
		if !slices.Equal(polled, []string{"cloud-old", "cloud-old", "cloud-new"}) {
			t.Fatalf("polled backends = %v", polled)
		}
	})
}

func TestTokenAuthenticatedRemoteRunnerPollsAndDeliversNonBlockingHeartbeat(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping remote runner poller integration test in -short mode")
	}
	t.Setenv("DETENT_TEST_TOKEN_POLL_TOKEN", "worker-token")
	const secret = "sentinel-token-runner-catalog-secret-778899"

	for _, tc := range []struct {
		name                string
		cloudWorkflow       bool
		failCatalog         bool
		failCapacity        bool
		invalidCapacityFile bool
	}{
		{name: "catalog succeeds", failCatalog: false},
		{name: "cloud workflow only polls and reports backend", cloudWorkflow: true},
		{name: "catalog response error keeps heartbeat healthy and redacted", failCatalog: true},
		{name: "both catalog and capacity fail on only backend keeps heartbeat healthy and logs once", failCatalog: true, failCapacity: true},
		{name: "invalid capacity file while initial workflow discovery pending preserves heartbeat and claim semantics", invalidCapacityFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignore := goleak.IgnoreCurrent()
			t.Cleanup(func() {
				if transport, ok := http.DefaultTransport.(*http.Transport); ok {
					transport.CloseIdleConnections()
				}
				goleak.VerifyNone(t, ignore)
			})
			var logMu sync.Mutex
			var logBuf bytes.Buffer
			prevLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, w: &logBuf}, nil)))
			t.Cleanup(func() { slog.SetDefault(prevLogger) })

			root := t.TempDir()
			invalidCapacityPath := ""
			if tc.invalidCapacityFile {
				invalidCapacityPath = filepath.Join(root, "invalid-provider-capacity.json")
				if err := os.WriteFile(invalidCapacityPath, []byte("not-json"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			workflowPath := filepath.Join(t.TempDir(), "WORKFLOW.md")
			projectWorkdir := ""
			wantBackend := "codex"
			var cloudMarkdown string
			if tc.cloudWorkflow {
				wantBackend = "codex-cloud"
				cloudMarkdown = "---\nagents:\n  backends:\n    - id: codex-cloud\n      kind: codex\n  routes:\n    - name: default\n      default: true\n      backend: codex-cloud\n      model: gpt-cloud-route\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\nCloud instructions.\n"
			} else {
				projectWorkdir = filepath.Join(root, "repo")
				if err := os.MkdirAll(filepath.Join(projectWorkdir, ".git"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(workflowPath, []byte("---\nagent:\n  backends:\n    - id: codex\n      kind: codex\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var hbMu sync.Mutex
			var received [][]providercapacity.Report
			var heartbeater remoterunner.Heartbeater
			var schedulingSource orchestrator.SchedulingSource
			var projectFetches atomic.Int32
			var holdAfterProjectFetch atomic.Int32
			holdAfterProjectFetch.Store(math.MaxInt32)
			releaseProject := make(chan struct{})
			var releaseProjectOnce sync.Once
			t.Cleanup(func() { releaseProjectOnce.Do(func() { close(releaseProject) }) })
			hbReceived := make(chan struct{}, 8)
			hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v2/capabilities":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"protocol_majors":       []int{2},
						"event_schema_versions": []int{1},
						"features":              []string{"native_issues", "scoped_collaboration", "repository_policy", tracker.NativeProviderCapacityCapability},
					})
				case r.URL.Path == "/api/v2/organizations/org_test/projects/prj_test":
					n := projectFetches.Add(1)
					if tc.cloudWorkflow && n > holdAfterProjectFetch.Load() {
						select {
						case <-releaseProject:
						case <-r.Context().Done():
							return
						}
					}
					_ = json.NewEncoder(w).Encode(tracker.NativeProject{Profile: "native", WorkflowMarkdown: cloudMarkdown})
				case strings.HasSuffix(r.URL.Path, "/policy"), strings.HasSuffix(r.URL.Path, "/policy/observed"):
					_ = json.NewEncoder(w).Encode(map[string]any{})
				case strings.HasSuffix(r.URL.Path, "/work-items"):
					_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
				case strings.HasSuffix(r.URL.Path, "/claims"):
					_ = json.NewEncoder(w).Encode(map[string]any{"claims": []any{}})
				case strings.HasSuffix(r.URL.Path, "/heartbeat"), strings.HasSuffix(r.URL.Path, "/machines/register"):
					var body struct {
						ProviderReports []providercapacity.Report `json:"provider_reports"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode heartbeat: %v", err)
					}
					hbMu.Lock()
					received = append(received, body.ProviderReports)
					hbMu.Unlock()
					select {
					case hbReceived <- struct{}{}:
					default:
					}
					_ = json.NewEncoder(w).Encode(map[string]any{})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(hubServer.Close)

			catalogStarted := make(chan struct{})
			releaseCatalog := make(chan struct{})
			pollDone := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(releaseCatalog) }) })

			ticks := make(chan time.Time, 4)
			controller := NewShutdownController()

			cfg := BootConfig{
				Mode:                  BootModeRunning,
				Headless:              true,
				Version:               "test",
				Shutdown:              controller,
				Runner:                &workflowStartupRunner{started: make(chan struct{}, 1)},
				ConnectorFactory:      func(workflowconfig.Config) (connector.Connector, error) { return fakehub.New(fakehub.Config{}), nil },
				remoteHeartbeatTicker: func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} },
				providerPollBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
					return fakePollerCatalogAndCapacityBackend{
						account: "codex-home",
						list: func(ctx context.Context, _ runner.AgentProcessRequest) ([]runner.AgentModel, error) {
							select {
							case <-catalogStarted:
							default:
								close(catalogStarted)
							}
							select {
							case <-releaseCatalog:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							if tc.failCatalog {
								return nil, &codex.ResponseError{
									Request: "model/list",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							}
							return []runner.AgentModel{{ID: "gpt-token-runner", Model: "gpt-token-runner"}}, nil
						},
						read: func(context.Context) (runner.CapacityObservation, error) {
							defer func() {
								select {
								case <-pollDone:
								default:
									close(pollDone)
								}
							}()
							if tc.failCapacity {
								return runner.CapacityObservation{}, &codex.ResponseError{
									Request: "account/rateLimits/read",
									Code:    -32000,
									Message: "unauthorized: " + secret,
									Body:    `{"authorization":"Bearer ` + secret + `"}`,
								}
							}
							now := time.Now().UTC()
							pct := 15.0
							return runner.CapacityObservation{
								Billing: "subscription",
								RateLimits: &telemetry.RateLimits{
									Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
								},
							}, nil
						},
					}, nil
				},
				Global: globalconfig.Config{
					Path:   filepath.Join(root, "global.yaml"),
					Global: globalconfig.Settings{MaxConcurrentAgents: 2},
					Client: globalconfig.HubClient{
						URL:                      hubServer.URL,
						TokenEnvironment:         "DETENT_TEST_TOKEN_POLL_TOKEN",
						OrganizationID:           "org_test",
						NativeProjects:           map[string]string{"native": "prj_test"},
						HeartbeatIntervalSeconds: 1,
						ProviderCapacityFile:     invalidCapacityPath,
					},
					Projects: []globalconfig.Project{{ID: "native", Workflow: workflowPath, Workdir: projectWorkdir, Weight: 1}},
				},
			}

			claimReq := orchestrator.SchedulingRequest{
				ProjectID:      "native",
				CandidateLimit: 1,
				Policy: policy.Descriptor{
					SourceRevision: strings.Repeat("a", 40),
					SourceDigest:   policy.Digest([]byte("source")),
					ConfigDigest:   policy.Digest([]byte("config")),
					Gates: policy.Gates{
						Kind:           "human_review",
						PlanReview:     "human",
						PlanStopDigest: policy.Digest([]byte("stop")),
						MergeMethod:    "squash",
					},
				}.WithID(),
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- startRemoteRunner(ctx, cfg, func(ctx context.Context, g globalconfig.Config, version string, opts ...hubSchedulingOptions) (orchestrator.SchedulingSource, error) {
					if len(opts) > 0 {
						opts[0].workspaceSupport = testWorkspaceSupport
					}
					src, err := newHubScheduling(ctx, g, version, opts...)
					if err == nil {
						hbMu.Lock()
						schedulingSource = src
						if hb, ok := src.(remoterunner.Heartbeater); ok {
							heartbeater = hb
						}
						hbMu.Unlock()
						if tc.cloudWorkflow {
							// On a Cloud-only workflow registry miss (manager is not yet populated),
							// heartbeat construction must not block on ProjectWorkflowMarkdown.
							// Allow Negotiate's single project check on the initial heartbeat, and hold
							// any additional project fetch (such as ProjectWorkflowMarkdown).
							beforeHB := projectFetches.Load()
							holdAfterProjectFetch.Store(beforeHB + 1)
							if hb, ok := src.(remoterunner.Heartbeater); ok {
								if hbErr := hb.Heartbeat(ctx); hbErr != nil {
									t.Errorf("Heartbeat() on Cloud-only registry miss while project response held = %v, want nil", hbErr)
								}
								if got := projectFetches.Load(); got != beforeHB+1 {
									t.Errorf("Heartbeat() triggered %d Hub project fetches on registry miss, want %d (Negotiate only, 0 from provider reports)", got-beforeHB, 1)
								}
							}
							releaseProjectOnce.Do(func() { close(releaseProject) })
						} else if hb, ok := src.(remoterunner.Heartbeater); ok {
							if hbErr := hb.Heartbeat(ctx); hbErr != nil {
								t.Errorf("Heartbeat() before first configuration snapshot = %v, want nil", hbErr)
							}
							if _, claimErr := src.FetchCandidateIssues(ctx, claimReq); !errors.Is(claimErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
								t.Errorf("FetchCandidateIssues() before first configuration snapshot = %v, want ErrSchedulingUnavailable wrapping ErrCatalogUnavailable", claimErr)
							}
						}
					}
					return src, err
				})
			}()
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(releaseCatalog) })
				cancel()
				<-done
			})

			select {
			case <-catalogStarted:
			case err := <-done:
				t.Fatalf("startRemoteRunner exited before startup poll began: %v", err)
			case <-ctx.Done():
				t.Fatal("timed out waiting for startup catalog poll")
			}

			ticks <- time.Now()
			select {
			case <-hbReceived:
			case err := <-done:
				t.Fatalf("startRemoteRunner exited before initial heartbeat: %v", err)
			case <-ctx.Done():
				t.Fatal("timed out waiting for non-blocking heartbeat")
			}

			// While first Codex catalog discovery is still pending, periodic heartbeats succeed with no
			// advertised codex report, while a claim requiring the catalog sees ErrCatalogUnavailable.
			hbMu.Lock()
			pendingBatches := slices.Clone(received)
			hb := heartbeater
			sched := schedulingSource
			hbMu.Unlock()
			for _, batch := range pendingBatches {
				if len(batch) != 0 {
					t.Fatalf("pending discovery advertised provider reports = %+v, want none until discovery succeeds", batch)
				}
			}
			if hb == nil || sched == nil {
				t.Fatal("heartbeater or scheduling source not captured")
			}
			if err := hb.Heartbeat(ctx); err != nil {
				t.Fatalf("periodic Heartbeat() while catalog discovery pending = %v, want nil", err)
			}
			if !tc.cloudWorkflow {
				if _, claimErr := sched.FetchCandidateIssues(ctx, claimReq); !errors.Is(claimErr, orchestrator.ErrSchedulingUnavailable) || !errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
					t.Fatalf("FetchCandidateIssues() while catalog discovery pending = %v, want ErrSchedulingUnavailable wrapping ErrCatalogUnavailable", claimErr)
				}
			}

			releaseOnce.Do(func() { close(releaseCatalog) })
			select {
			case <-pollDone:
			case <-ctx.Done():
				t.Fatal("timed out waiting for startup poll completion")
			}

			hbMu.Lock()
			beforePostPoll := len(received)
			hbMu.Unlock()

			testenv.WaitUntil(t, ctx, func() error {
				select {
				case ticks <- time.Now():
				default:
				}
				hbMu.Lock()
				defer hbMu.Unlock()
				if tc.failCatalog {
					if len(received) < beforePostPoll+2 {
						return errors.New("waiting for multiple post-poll heartbeats after catalog failure")
					}
					for _, batch := range received[beforePostPoll:] {
						if len(batch) != 0 {
							return errors.New("waiting for post-poll heartbeat without advertised provider_default after catalog failure")
						}
					}
					return nil
				}
				for _, batch := range received {
					for _, report := range batch {
						if report.Backend != wantBackend || report.Availability != "available" || len(report.UsageWindows) != 1 || firstPercent(report.UsageWindows) != 15 {
							continue
						}
						if !slices.Contains(report.Models, "gpt-token-runner") {
							continue
						}
						if tc.cloudWorkflow && !slices.Contains(report.Models, "gpt-cloud-route") {
							continue
						}
						return nil
					}
				}
				return errors.New("waiting for token-authenticated runner heartbeat with polled availability")
			})

			if !tc.failCatalog && !tc.cloudWorkflow {
				if _, claimErr := sched.FetchCandidateIssues(ctx, claimReq); errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
					t.Fatalf("FetchCandidateIssues() after catalog discovery succeeded still returned ErrCatalogUnavailable: %v", claimErr)
				}
			}

			if tc.failCatalog {
				for tick := range 2 {
					if err := hb.Heartbeat(ctx); err != nil {
						t.Fatalf("post-poll Heartbeat() tick %d = %v, want nil", tick+1, err)
					}
				}
			}

			cancel()
			<-done

			if tc.failCatalog || tc.failCapacity {
				logMu.Lock()
				logged := logBuf.String()
				logMu.Unlock()
				if got := strings.Count(logged, "Hub runner heartbeat failed"); got != 0 {
					t.Fatalf("probe failure caused %d heartbeat failure logs, want 0: %q", got, logged)
				}
				if strings.Contains(logged, secret) || strings.Contains(logged, "Bearer") {
					t.Fatalf("logs leaked ResponseError payload: %q", logged)
				}
				if !strings.Contains(logged, "backend=codex") || !strings.Contains(logged, "error=provider_rpc_error") {
					t.Fatalf("logs missing safe poller classification: %q", logged)
				}
				if got := strings.Count(logged, "provider status poll failed"); got != 1 {
					t.Fatalf("provider status poll failed log count = %d, want 1: %q", got, logged)
				}
			}
			if tc.invalidCapacityFile {
				logMu.Lock()
				logged := logBuf.String()
				logMu.Unlock()
				if got := strings.Count(logged, "Hub runner heartbeat failed"); got != 0 {
					t.Fatalf("invalid capacity file caused %d heartbeat failure logs, want 0: %q", got, logged)
				}
				if got := strings.Count(logged, "provider capacity file load failed"); got != 1 {
					t.Fatalf("provider capacity file load failed log count = %d, want 1: %q", got, logged)
				}
			}
		})
	}
}

func TestCachedProviderModelsDistinguishesPendingCatalogFromNonCatalogBackend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "WORKFLOW.md")
	raw := `---
agents:
  backends:
    - id: codex
      kind: codex
    - id: claude
      kind: claude_code
  routes:
    - name: default
      default: true
      backend: codex
      model: gpt-route
    - name: review
      backend: claude
      model: claude-sonnet
---
Work on the issue.
`
	if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := globalconfig.Config{
		Client:   globalconfig.HubClient{IdentityFile: "enrolled"},
		Projects: []globalconfig.Project{{ID: "p1", Workflow: workflowPath}},
	}
	usage := &runner.ProviderUsage{}
	source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
		models: cachedProviderModels(usage),
	}, usage)

	reports, err := source(t.Context())
	var partial *providercapacity.PartialCatalogError
	if !errors.As(err, &partial) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) {
		t.Fatalf("cold catalog source() err = %v, want PartialCatalogError wrapping ErrCatalogUnavailable", err)
	}
	if len(partial.Failures) != 1 || partial.Failures[0].Backend != "codex" {
		t.Fatalf("partial.Failures = %+v, want single codex pending failure", partial.Failures)
	}
	if len(reports) != 1 || reports[0].Backend != "claude" {
		t.Fatalf("cold catalog reports = %+v, want only non-catalog claude report", reports)
	}
	if !slices.Contains(reports[0].Models, "claude-sonnet") || !slices.Contains(reports[0].Models, "provider_default") {
		t.Fatalf("claude report models = %v, want claude-sonnet and provider_default", reports[0].Models)
	}
}

func TestProviderUsagePollerPiAuthDirFailurePreservesObservationAndLogsOnce(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("HOME", "")

	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "WORKFLOW.md")
	raw := `---
agents:
  backends:
    - id: pi
      kind: pi_agent
      provider: anthropic
---
Work on the issue.
`
	if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := globalconfig.Config{
		Client:   globalconfig.HubClient{IdentityFile: "enrolled"},
		Projects: []globalconfig.Project{{ID: "p1", Workflow: workflowPath}},
	}

	usage := &runner.ProviderUsage{}
	priorAt := time.Date(2026, time.December, 7, 18, 0, 0, 0, time.UTC)
	pct := 25.0
	usage.ObserveAccountLabel("pi", "pi@example.com")
	usage.ObserveBilling("pi", "subscription")
	usage.Observe("pi", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &priorAt},
	})

	var logBuf bytes.Buffer
	poller := providerUsagePoller{
		configuration: func() globalconfig.Config { return cfg },
		usage:         usage,
		timeout:       defaultProviderUsagePollTimeout,
		now:           func() time.Time { return priorAt.Add(30 * time.Minute) },
		logger:        slog.New(slog.NewTextHandler(&logBuf, nil)),
		buildBackend: func(_ context.Context, backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
			return piagent.NewAgentBackend(piagent.Options{
				BackendID: backend.ID,
				Provider:  backend.Provider,
			})
		},
	}

	poller.pollOnce(t.Context())

	snap := usage.Snapshot("pi")
	if snap.AccountLabel != "pi@example.com" || snap.Billing != "subscription" || snap.Availability != "available" || !snap.StatusObservedAt.Equal(priorAt) {
		t.Fatalf("Snapshot after Pi auth-dir error = %+v, want prior valid observation preserved", snap)
	}
	logged := logBuf.String()
	if got := strings.Count(logged, "provider status poll failed"); got != 1 {
		t.Fatalf("warning log count = %d, want 1: %q", got, logged)
	}
	if !strings.Contains(logged, "backend=pi") || !strings.Contains(logged, "error=provider_error") {
		t.Fatalf("warning log missing classified error: %q", logged)
	}
}

func TestProviderUsagePollerClaudeUsageErrorPreservesExhaustedHeartbeatAndLogsOnce(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 8, 17, 0, 0, 0, time.UTC)
	priorAt := now.Add(-15 * time.Minute)
	priorReset := now.Add(2 * time.Hour)
	validExpiry := now.Add(time.Hour).UnixMilli()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	workflowPath := filepath.Join(dir, "WORKFLOW.md")
	raw := `---
agents:
  backends:
    - id: claude
      kind: claude_code
---
Work on the issue.
`
	if err := os.WriteFile(workflowPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()
	creds := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":%d}}`, validExpiry)
	if err := os.WriteFile(filepath.Join(configDir, ".credentials.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := globalconfig.Config{
		Client:   globalconfig.HubClient{IdentityFile: "enrolled"},
		Projects: []globalconfig.Project{{ID: "p1", Workflow: workflowPath}},
	}
	usage := &runner.ProviderUsage{}
	full := 100.0
	usage.ObserveAccount("claude", "acct-claude", "user@example.com")
	usage.ObserveBilling("claude", "subscription")
	usage.Observe("claude", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{
			WindowKind:  "five_hour",
			PercentUsed: &full,
			Status:      telemetry.RateLimitStatusExhausted,
			ObservedAt:  &priorAt,
			ResetAt:     &priorReset,
		},
	})

	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)

	var logBuf bytes.Buffer
	poller := providerUsagePoller{
		configuration: func() globalconfig.Config { return cfg },
		usage:         usage,
		timeout:       5 * time.Second,
		now:           func() time.Time { return now },
		logger:        slog.New(slog.NewTextHandler(&logBuf, nil)),
		buildBackend: func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error) {
			return claudecode.NewAgentBackend(claudecode.Options{
				CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
					return exec.CommandContext(ctx, "sh", "-c", "printf '%s' \"$1\"", "sh", `{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}`)
				},
				ConfigDir:    configDir,
				UsageURL:     server.URL,
				HTTPClient:   client,
				ReadKeychain: func(context.Context, string) ([]byte, error) { return nil, errors.New("disabled") },
				Now:          func() time.Time { return now },
			})
		},
	}

	poller.pollOnce(t.Context())

	source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", func() time.Time { return now }, providerReportProbes{
		models: cachedProviderModels(usage),
	}, usage)
	reports, err := source(t.Context())
	if err != nil || len(reports) != 1 {
		t.Fatalf("source() = (%+v, %v), want 1 claude report", reports, err)
	}
	got := reports[0]
	if got.Availability != "exhausted" || !got.ResetAt.Equal(priorReset) || got.AccountLabel != "user@example.com" || firstPercent(got.UsageWindows) != 100 {
		t.Fatalf("heartbeat report after Claude 429 = %+v, want prior exhausted status and reset preserved", got)
	}
	logged := logBuf.String()
	if count := strings.Count(logged, "provider status poll failed"); count != 1 {
		t.Fatalf("warning log count = %d, want 1: %q", count, logged)
	}
	if !strings.Contains(logged, "backend=claude") || !strings.Contains(logged, "error=provider_error") {
		t.Fatalf("warning log missing classified error: %q", logged)
	}
}

func TestProviderUsagePollerCancellationNoGoroutineLeak(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	cfg := globalconfig.Config{
		Global: globalconfig.Settings{
			MaxConcurrentAgents: 2,
			Agents: workflowconfig.Agents{
				Backends: []workflowconfig.AgentBackend{
					{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
				},
			},
		},
	}

	for _, tc := range []struct {
		name         string
		blockInProbe bool
	}{
		{name: "cancel while blocked in probe", blockInProbe: true},
		{name: "cancel while waiting for next hourly tick", blockInProbe: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &runner.ProviderUsage{}
			probeEntered := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				runProviderUsagePoller(ctx, providerUsagePoller{
					configuration: func() globalconfig.Config { return cfg },
					usage:         usage,
					interval:      time.Hour,
					timeout:       5 * time.Second,
					jitter:        func(d time.Duration) time.Duration { return d },
					buildBackend: func(context.Context, workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						return fakePollerCatalogAndCapacityBackend{
							account: "codex-home",
							list: func(probeCtx context.Context, _ runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								select {
								case <-probeEntered:
								default:
									close(probeEntered)
								}
								if tc.blockInProbe {
									<-probeCtx.Done()
									return nil, probeCtx.Err()
								}
								return []runner.AgentModel{{ID: "gpt-test", Model: "gpt-test"}}, nil
							},
							read: func(context.Context) (runner.CapacityObservation, error) {
								now := time.Now().UTC()
								pct := 20.0
								return runner.CapacityObservation{
									Billing: "subscription",
									RateLimits: &telemetry.RateLimits{
										Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &now},
									},
								}, nil
							},
						}, nil
					},
				})
			}()

			<-probeEntered
			cancel()
			<-done
		})
	}
}

func TestClaudeProfileConfigDirAndCapacityAccount(t *testing.T) {
	t.Run("extracts CLAUDE_CONFIG_DIR from configured command", func(t *testing.T) {
		lookup := func(key string) (string, bool) {
			if key == "HOME" {
				return "/users/example", true
			}
			return "", false
		}
		home := func() (string, error) { return "/users/example", nil }
		for _, tc := range []struct {
			name    string
			command string
			want    string
		}{
			{"plain command", "claude", ""},
			{"direct assignment", "CLAUDE_CONFIG_DIR=/opt/claude-work claude", "/opt/claude-work"},
			{"env prefix", "env CLAUDE_CONFIG_DIR=/opt/claude-work claude", "/opt/claude-work"},
			{"double quoted with env expansion", `CLAUDE_CONFIG_DIR="$HOME/claude work" claude`, "/users/example/claude work"},
			{"single quoted literal", `CLAUDE_CONFIG_DIR='$HOME/literal' claude`, "$HOME/literal"},
			{"tilde expansion", "CLAUDE_CONFIG_DIR=~/.claude-alt claude", "/users/example/.claude-alt"},
			{"last assignment wins", "CLAUDE_CONFIG_DIR=/opt/a CLAUDE_CONFIG_DIR=/opt/b claude", "/opt/b"},
			{"unrelated suffix ignored", "MY_CLAUDE_CONFIG_DIR=/opt/wrong claude", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := claudeConfigDirFromCommand(tc.command, lookup, home); got != tc.want {
					t.Fatalf("claudeConfigDirFromCommand(%q) = %q, want %q", tc.command, got, tc.want)
				}
			})
		}
	})

	t.Run("distinct Claude commands produce distinct CapacityAccount and isolate credentials from parent env", func(t *testing.T) {
		parentDir := t.TempDir()
		profileADir := t.TempDir()
		profileBDir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", parentDir)

		now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
		validExpiry := now.Add(time.Hour).UnixMilli()
		writeCreds := func(dir, token string) {
			t.Helper()
			raw := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"expiresAt":%d}}`, token, validExpiry)
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeCreds(parentDir, "tok-parent")
		writeCreds(profileADir, "tok-profile-a")
		writeCreds(profileBDir, "tok-profile-b")

		backendACfg := workflowconfig.AgentBackend{
			ID:      "claude-a",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("env CLAUDE_CONFIG_DIR=%q claude", profileADir),
		}
		backendBCfg := workflowconfig.AgentBackend{
			ID:      "claude-b",
			Kind:    workflowconfig.AgentBackendClaudeCode,
			Command: fmt.Sprintf("CLAUDE_CONFIG_DIR=%q claude", profileBDir),
		}
		builtA, err := buildClaudeAgentBackend(t.Context(), backendACfg.Command, backendACfg.ClaudeCodeOptions())
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(A): %v", err)
		}
		builtB, err := buildClaudeAgentBackend(t.Context(), backendBCfg.Command, backendBCfg.ClaudeCodeOptions())
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(B): %v", err)
		}
		readerA, ok := builtA.(runner.AgentCapacityReader)
		if !ok {
			t.Fatalf("builtA does not implement AgentCapacityReader")
		}
		readerB, ok := builtB.(runner.AgentCapacityReader)
		if !ok {
			t.Fatalf("builtB does not implement AgentCapacityReader")
		}
		if got := readerA.CapacityAccount(); got != profileADir {
			t.Fatalf("readerA.CapacityAccount() = %q, want %q", got, profileADir)
		}
		if got := readerB.CapacityAccount(); got != profileBDir {
			t.Fatalf("readerB.CapacityAccount() = %q, want %q", got, profileBDir)
		}

		// Wrapper commands without CLAUDE_CONFIG_DIR= also get distinct cache keys.
		wrapA, err := buildClaudeAgentBackend(t.Context(), "/usr/local/bin/claude-profile-a", workflowconfig.ClaudeCodeOptions{})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(wrapA): %v", err)
		}
		wrapB, err := buildClaudeAgentBackend(t.Context(), "/usr/local/bin/claude-profile-b", workflowconfig.ClaudeCodeOptions{})
		if err != nil {
			t.Fatalf("buildClaudeAgentBackend(wrapB): %v", err)
		}
		wrapKeyA := wrapA.(runner.AgentCapacityReader).CapacityAccount()
		wrapKeyB := wrapB.(runner.AgentCapacityReader).CapacityAccount()
		if wrapKeyA == "" || wrapKeyB == "" || wrapKeyA == wrapKeyB {
			t.Fatalf("wrapper CapacityAccount keys = (%q, %q), want distinct non-empty keys", wrapKeyA, wrapKeyB)
		}

		// End-to-end consecutive poll of both profiles hits the usage server once per profile
		// with each profile's own token rather than parentDir's token or a shared cache entry.
		resetA := now.Add(3 * time.Hour)
		resetB := now.Add(4 * time.Hour)
		var tokenCalls sync.Mutex
		seenTokens := make(map[string]int)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			tokenCalls.Lock()
			seenTokens[auth]++
			tokenCalls.Unlock()
			switch auth {
			case "Bearer tok-profile-a":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":25,"resets_at":"` + resetA.Format(time.RFC3339) + `"}}`))
			case "Bearer tok-profile-b":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":80,"resets_at":"` + resetB.Format(time.RFC3339) + `"}}`))
			case "Bearer tok-parent":
				_, _ = w.Write([]byte(`{"five_hour":{"utilization":55,"resets_at":"` + now.Add(time.Hour).Format(time.RFC3339) + `"}}`))
			default:
				http.Error(w, "unexpected token", http.StatusUnauthorized)
			}
		}))
		defer server.Close()

		httpClient := &http.Client{Transport: &http.Transport{}}
		t.Cleanup(httpClient.CloseIdleConnections)

		makeClaude := func(cfg workflowconfig.AgentBackend, email string) runner.AgentBackend {
			t.Helper()
			dir, known := claudeUsageConfigDir(cfg.Command)
			acc := dir
			if acc == "" {
				acc = workflowconfig.ProviderIdentity(cfg)
			}
			b, err := claudecode.NewAgentBackend(claudecode.Options{
				CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
					payload := fmt.Sprintf(`{"loggedIn":true,"authMethod":"claude.ai","email":%q}`, email)
					return exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$1"`, "sh", payload)
				},
				ConfigDir:               dir,
				CapacityAccount:         acc,
				UnknownCredentialSource: !known,
				UsageURL:                server.URL,
				HTTPClient:              httpClient,
				ReadKeychain:            func(context.Context, string) ([]byte, error) { return nil, errors.New("keychain disabled") },
				Now:                     func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}

		usage := &runner.ProviderUsage{}
		for _, profile := range []struct{ command, label string }{
			{"/usr/local/bin/claude-profile-a", "a@example.com"},
			{"/usr/local/bin/claude-profile-b", "b@example.com"},
		} {
			cfg := workflowconfig.AgentBackend{ID: filepath.Base(profile.command), Kind: workflowconfig.AgentBackendClaudeCode, Command: profile.command}
			if err := usage.PollProvider(t.Context(), cfg, makeClaude(cfg, profile.label), now); err != nil {
				t.Fatalf("PollProvider(%s): %v", cfg.ID, err)
			}
			snap := usage.Snapshot(cfg.ID)
			if snap.AccountLabel != profile.label || snap.Availability != "unknown" || len(snap.Windows) != 0 || !snap.ResetAt.IsZero() {
				t.Fatalf("unresolved wrapper %s snapshot = %+v", cfg.ID, snap)
			}
		}
		if err := usage.PollProvider(t.Context(), backendACfg, makeClaude(backendACfg, "a@example.com"), now); err != nil {
			t.Fatalf("PollProvider(A): %v", err)
		}
		if err := usage.PollProvider(t.Context(), backendBCfg, makeClaude(backendBCfg, "b@example.com"), now.Add(time.Second)); err != nil {
			t.Fatalf("PollProvider(B): %v", err)
		}

		tokenCalls.Lock()
		gotA := seenTokens["Bearer tok-profile-a"]
		gotB := seenTokens["Bearer tok-profile-b"]
		gotParent := seenTokens["Bearer tok-parent"]
		tokenCalls.Unlock()
		if gotA != 1 || gotB != 1 || gotParent != 0 {
			t.Fatalf("usage server token calls = (a:%d, b:%d, parent:%d), want (1, 1, 0)", gotA, gotB, gotParent)
		}

		snapA := usage.SnapshotForIdentity(backendACfg.ID, workflowconfig.ProviderIdentity(backendACfg))
		snapB := usage.SnapshotForIdentity(backendBCfg.ID, workflowconfig.ProviderIdentity(backendBCfg))
		if snapA.AccountLabel != "a@example.com" || firstPercent(snapA.Windows) != 25 || !snapA.Windows[0].ResetAt.Equal(resetA) {
			t.Fatalf("snapA = %+v, want a@example.com at 25%%", snapA)
		}
		if snapB.AccountLabel != "b@example.com" || firstPercent(snapB.Windows) != 80 || !snapB.Windows[0].ResetAt.Equal(resetB) {
			t.Fatalf("snapB = %+v, want b@example.com at 80%%", snapB)
		}
	})
}

type fakePollerCatalogAndCapacityBackend struct {
	account string
	list    func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error)
	read    func(context.Context) (runner.CapacityObservation, error)
}

func (fakePollerCatalogAndCapacityBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func (b fakePollerCatalogAndCapacityBackend) ListModels(ctx context.Context, req runner.AgentProcessRequest) ([]runner.AgentModel, error) {
	return b.list(ctx, req)
}

func (b fakePollerCatalogAndCapacityBackend) CapacityAccount() string { return b.account }

func (b fakePollerCatalogAndCapacityBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.read(ctx)
}

type providercapacityReportView struct {
	availability string
	billing      string
	label        string
	resetAt      time.Time
	windows      int
	percent      float64
}

type fakePollerNoopBackend struct{}

func (fakePollerNoopBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, nil
}

func findReportByBackend(t *testing.T, reports []providercapacity.Report, backend string) providercapacity.Report {
	t.Helper()
	for _, r := range reports {
		if r.Backend == backend {
			return r
		}
	}
	t.Fatalf("backend %q not found in reports %+v", backend, reports)
	return providercapacity.Report{}
}

func firstPercent(windows []providercapacity.UsageWindow) float64 {
	if len(windows) == 0 || windows[0].PercentUsed == nil {
		return -1
	}
	return *windows[0].PercentUsed
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestProviderUsagePollerRetriesTransientStartupCatalogFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		usage := &runner.ProviderUsage{}
		codexBackend := workflowconfig.AgentBackend{ID: "codex", Kind: workflowconfig.AgentBackendCodex, Command: "codex app-server"}
		cfg := globalconfig.Config{
			Global: globalconfig.Settings{
				Agents: workflowconfig.Agents{
					Backends: []workflowconfig.AgentBackend{codexBackend},
				},
			},
		}

		var codexCalls atomic.Int32
		var observedDelays []time.Duration
		var delayMu sync.Mutex
		var polledBackend workflowconfig.AgentBackend
		var logBuf bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			runProviderUsagePoller(ctx, providerUsagePoller{
				configuration:        func() globalconfig.Config { return cfg },
				usage:                usage,
				interval:             time.Hour,
				catalogRetryInterval: 30 * time.Second,
				timeout:              5 * time.Second,
				now:                  func() time.Time { return now },
				jitter:               func(d time.Duration) time.Duration { return d },
				newTimer: func(d time.Duration) (<-chan time.Time, func()) {
					delayMu.Lock()
					observedDelays = append(observedDelays, d)
					count := len(observedDelays)
					delayMu.Unlock()
					ch := make(chan time.Time, 1)
					if count <= 2 {
						now = now.Add(d)
						ch <- now
					}
					return ch, func() {}
				},
				buildBackend: func(_ context.Context, backendCfg workflowconfig.AgentBackend) (runner.AgentBackend, error) {
					polledBackend = backendCfg
					return fakeCatalogCapacityPollerBackend{
						listModels: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
							call := codexCalls.Add(1)
							if call <= 2 {
								return nil, errors.New("transient startup rpc error")
							}
							return []runner.AgentModel{{ID: "gpt-5.4", Model: "gpt-5.4"}}, nil
						},
						readCapacity: func(context.Context) (runner.CapacityObservation, error) {
							return runner.CapacityObservation{
								Billing:       "subscription",
								AccountLabel:  "dev@example.com",
								AccountState:  "signed_in",
								AccountKnown:  true,
								Authenticated: true,
							}, nil
						},
					}, nil
				},
				logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
			})
		}()

		synctest.Wait()
		cancel()
		wg.Wait()

		models, ok, err := usage.ModelCatalogStatus("codex", workflowconfig.ProviderIdentity(polledBackend))
		if err != nil || !ok || len(models) != 1 || models[0].ID != "gpt-5.4" {
			t.Fatalf("ModelCatalogStatus() = (%+v, %v, %v), want recovered gpt-5.4 catalog", models, ok, err)
		}
		if got := codexCalls.Load(); got != 3 {
			t.Fatalf("codex ListModels calls = %d, want 3 (startup + 2 retries)", got)
		}
		delayMu.Lock()
		defer delayMu.Unlock()
		wantDelays := []time.Duration{30 * time.Second, time.Minute, time.Hour - 90*time.Second}
		if len(observedDelays) != len(wantDelays) {
			t.Fatalf("observed timer delays = %v, want %v", observedDelays, wantDelays)
		}
		for i, want := range wantDelays {
			if observedDelays[i] != want {
				t.Fatalf("delay[%d] = %v, want %v (all=%v)", i, observedDelays[i], want, observedDelays)
			}
		}
	})

	t.Run("transient buildBackend failure on codex retries and recovers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
			usage := &runner.ProviderUsage{}
			codexBackend := workflowconfig.AgentBackend{ID: "codex", Kind: workflowconfig.AgentBackendCodex, Command: "codex app-server"}
			cfg := globalconfig.Config{
				Global: globalconfig.Settings{
					Agents: workflowconfig.Agents{
						Backends: []workflowconfig.AgentBackend{codexBackend},
					},
				},
			}
			var buildCalls atomic.Int32
			var polledBackend workflowconfig.AgentBackend
			var logBuf bytes.Buffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				runProviderUsagePoller(ctx, providerUsagePoller{
					configuration:        func() globalconfig.Config { return cfg },
					usage:                usage,
					interval:             time.Hour,
					catalogRetryInterval: 30 * time.Second,
					timeout:              5 * time.Second,
					now:                  func() time.Time { return now },
					jitter:               func(d time.Duration) time.Duration { return d },
					newTimer: func(d time.Duration) (<-chan time.Time, func()) {
						ch := make(chan time.Time, 1)
						if buildCalls.Load() == 1 {
							now = now.Add(d)
							ch <- now
						}
						return ch, func() {}
					},
					buildBackend: func(_ context.Context, backendCfg workflowconfig.AgentBackend) (runner.AgentBackend, error) {
						polledBackend = backendCfg
						if buildCalls.Add(1) == 1 {
							return nil, errors.New("temporary profile lock timeout")
						}
						return fakeCatalogCapacityPollerBackend{
							listModels: func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error) {
								return []runner.AgentModel{{ID: "gpt-5.4", Model: "gpt-5.4"}}, nil
							},
							readCapacity: func(context.Context) (runner.CapacityObservation, error) {
								return runner.CapacityObservation{Billing: "subscription", AccountKnown: true, Authenticated: true}, nil
							},
						}, nil
					},
					logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
				})
			}()

			synctest.Wait()
			cancel()
			wg.Wait()

			models, ok, err := usage.ModelCatalogStatus("codex", workflowconfig.ProviderIdentity(polledBackend))
			if err != nil || !ok || len(models) != 1 || models[0].ID != "gpt-5.4" {
				t.Fatalf("ModelCatalogStatus() after buildBackend retry = (%+v, %v, %v), want recovered gpt-5.4", models, ok, err)
			}
		})
	})

	t.Run("single local backend with mismatched provider does not inherit usage", func(t *testing.T) {
		t.Parallel()
		usage := &runner.ProviderUsage{}
		usage.ObserveAccountForIdentity("shared", "id-openai", "acct-1", "dev@example.com")
		usage.ObserveBillingForIdentity("shared", "id-openai", "subscription")
		snap := selectProviderUsageSnapshot(usage, providercapacity.Report{
			Backend:  "shared",
			Provider: "anthropic",
			LocalBackends: []providercapacity.LocalBackend{
				{Identity: "id-openai", Provider: "openai"},
			},
		}, time.Now().UTC())
		if snap.AccountLabel != "" || snap.Billing != "" {
			t.Fatalf("mismatched provider inherited usage snapshot: %+v", snap)
		}
	})
}

type fakeCatalogCapacityPollerBackend struct {
	fakePollerNoopBackend
	listModels   func(context.Context, runner.AgentProcessRequest) ([]runner.AgentModel, error)
	readCapacity func(context.Context) (runner.CapacityObservation, error)
}

func (b fakeCatalogCapacityPollerBackend) ListModels(ctx context.Context, req runner.AgentProcessRequest) ([]runner.AgentModel, error) {
	return b.listModels(ctx, req)
}

func (b fakeCatalogCapacityPollerBackend) CapacityAccount() string { return "codex-retry-test" }

func (b fakeCatalogCapacityPollerBackend) ReadCapacity(ctx context.Context) (runner.CapacityObservation, error) {
	return b.readCapacity(ctx)
}
