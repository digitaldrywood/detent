package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/piagent"
	"github.com/digitaldrywood/detent/internal/policy"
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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

			reports, err := source()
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
			reports, err = source()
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
			reports, err = source()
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			reports, err := source()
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
			reports, err = source()
			if err != nil {
				t.Fatalf("during-timeout source() err = %v", err)
			}
			if got := findReportByBackend(t, reports, "antigravity"); got.Availability != "available" {
				t.Fatalf("during-timeout report = %+v, want available", got)
			}

			// Let the 5s timeout fire.
			time.Sleep(5 * time.Second)
			synctest.Wait()
			reports, err = source()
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
			reports, err = source()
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			reports, err := source()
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			// While ListModels is blocked (pending discovery), heartbeat report generation must return
			// immediately with ErrCatalogUnavailable rather than advertising unverified routes or provider_default.
			reports, err := source()
			if !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(reports) != 0 {
				t.Fatalf("while catalog probe held open, source() = (%+v, %v), want ErrCatalogUnavailable with no reports", reports, err)
			}

			// A backend without model catalog support (claude) is still reported while codex discovery is pending,
			// without advertising codex.
			mixedCfg := cfg
			mixedCfg.Global.Agents.Backends = append(slices.Clone(cfg.Global.Agents.Backends), workflowconfig.AgentBackend{
				ID:   "claude",
				Kind: workflowconfig.AgentBackendClaudeCode,
			})
			mixedSource := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return mixedCfg }, "example-runner", time.Now, providerReportProbes{
				models: cachedProviderModels(usage),
			}, usage)
			mixedReports, mixedErr := mixedSource()
			var mixedPartial *providercapacity.PartialCatalogError
			if !errors.As(mixedErr, &mixedPartial) || !errors.Is(mixedErr, providercapacity.ErrCatalogUnavailable) || len(mixedPartial.Failures) != 1 || mixedPartial.Failures[0].Backend != "codex" || len(mixedReports) != 1 || mixedReports[0].Backend != "claude" {
				t.Fatalf("mixed backends while codex catalog pending = (%+v, %v), want claude report with codex PartialCatalogError", mixedReports, mixedErr)
			}

			// Release the first probe (ListModels fails transiently, ReadCapacity succeeds at 18%):
			// catalog discovery must stay independent of usage history and return ErrCatalogUnavailable,
			// while retaining the valid 18% idle capacity observation for when discovery recovers.
			close(releaseCatalog)
			synctest.Wait()
			reports, err = source()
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
			reports, err = source()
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

	t.Run("distinct provider identities sharing one backend ID preserve both discovery catalogs across a poll round", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			writeWorkflow := func(name, provider, routeModel string) globalconfig.Project {
				t.Helper()
				path := filepath.Join(t.TempDir(), "WORKFLOW.md")
				raw := fmt.Sprintf("---\nagents:\n  backends:\n    - id: codex-shared\n      kind: codex\n      provider: %s\n  routes:\n    - name: default\n      default: true\n      backend: codex-shared\n      model: %s\n---\nWork on the issue.\n", provider, routeModel)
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			reports, err := source()
			if err != nil || len(reports) != 1 {
				t.Fatalf("source() = (%+v, %v), want 1 merged backend report", reports, err)
			}
			if err := providercapacity.Validate(reports); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			if len(reports[0].LocalBackends) != 2 {
				t.Fatalf("LocalBackends = %+v, want 2 distinct identities", reports[0].LocalBackends)
			}
			if !slices.Contains(reports[0].LocalBackends[0].Models, "discovered-a") || !slices.Contains(reports[0].LocalBackends[1].Models, "discovered-b") {
				t.Fatalf("distinct identity discovery models lost: %+v", reports[0].LocalBackends)
			}
			if !slices.Contains(reports[0].Models, "discovered-a") || !slices.Contains(reports[0].Models, "discovered-b") {
				t.Fatalf("merged report models missing discovery models: %+v", reports[0].Models)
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			boundaryReports, err := boundarySource()
			if err != nil {
				t.Fatalf("boundary source() error = %v", err)
			}
			if len(boundaryReports) != 2 {
				t.Fatalf("boundaryReports = %d, want 2 (codex-shared + claude-peer)", len(boundaryReports))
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			reports, err := source()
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			reports2, err := source2()
			var partial2 *providercapacity.PartialCatalogError
			if !errors.As(err, &partial2) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(partial2.Failures) != 1 || partial2.Failures[0].Backend != "codex" || len(reports2) != 1 {
				t.Fatalf("with one oversized backend and one healthy peer, source() = (%+v, %v), want 1 healthy peer report with codex PartialCatalogError", reports2, err)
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
					buildBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
			initialReports, err := source3()
			if err != nil || len(initialReports) != 2 {
				t.Fatalf("before sign-out, source3() = (%+v, %v), want 2 reports", initialReports, err)
			}

			signedOut.Store(true)
			time.Sleep(time.Hour)
			synctest.Wait()

			peerReports, err := source3()
			var partial3 *providercapacity.PartialCatalogError
			if !errors.As(err, &partial3) || !errors.Is(err, providercapacity.ErrCatalogUnavailable) || len(partial3.Failures) != 1 || partial3.Failures[0].Backend != "codex" || len(peerReports) != 1 || peerReports[0].Backend != "claude" {
				t.Fatalf("after codex sign-out with healthy peer, source3() = (%+v, %v), want claude with codex PartialCatalogError", peerReports, err)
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
			soleReports, soleErr := soleSource()
			if len(soleReports) != 0 || !errors.Is(soleErr, providercapacity.ErrCatalogUnavailable) || !errors.Is(soleErr, runner.ErrSubscriptionAuthRequired) {
				t.Fatalf("sole backend after sign-out = (%+v, %v), want ErrCatalogUnavailable wrapping ErrSubscriptionAuthRequired", soleReports, soleErr)
			}
			cancel3()
			<-done3
		})
	})
}

func TestTokenAuthenticatedRemoteRunnerPollsAndDeliversNonBlockingHeartbeat(t *testing.T) {
	t.Setenv("DETENT_TEST_TOKEN_POLL_TOKEN", "worker-token")
	const secret = "sentinel-token-runner-catalog-secret-778899"

	for _, tc := range []struct {
		name          string
		cloudWorkflow bool
		failCatalog   bool
		failCapacity  bool
	}{
		{name: "catalog succeeds", failCatalog: false},
		{name: "cloud workflow only polls and reports backend", cloudWorkflow: true},
		{name: "catalog response error keeps heartbeat healthy and redacted", failCatalog: true},
		{name: "both catalog and capacity fail on only backend keeps heartbeat healthy and logs once", failCatalog: true, failCapacity: true},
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
			workflowPath := filepath.Join(root, "WORKFLOW.md")
			wantBackend := "codex"
			var cloudMarkdown string
			if tc.cloudWorkflow {
				wantBackend = "codex-cloud"
				cloudMarkdown = "---\nagents:\n  backends:\n    - id: codex-cloud\n      kind: codex\n      command: codex app-server\n  routes:\n    - name: default\n      default: true\n      backend: codex-cloud\n      model: gpt-cloud-route\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\nCloud instructions.\n"
				if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(workflowPath, []byte("---\nagent:\n  backends:\n    - id: codex\n      kind: codex\ntracker:\n  kind: hub_native\n  repository: owner/repository\n---\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			descriptor := policy.Descriptor{
				SourceRevision: strings.Repeat("a", 40),
				SourceDigest:   policy.Digest([]byte("source")),
				ConfigDigest:   policy.Digest([]byte("config")),
				Gates:          policy.Gates{Kind: "human_review", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("stop")), MergeMethod: "squash"},
			}.WithID()
			var hbMu sync.Mutex
			var received [][]providercapacity.Report
			var heartbeater remoterunner.Heartbeater
			var sched orchestrator.SchedulingSource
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
					_ = json.NewEncoder(w).Encode(tracker.NativeProject{Profile: "native", Repository: "owner/repository", WorkflowMarkdown: cloudMarkdown})
				case strings.HasSuffix(r.URL.Path, "/policy/observed"):
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/policy"):
					_ = json.NewEncoder(w).Encode(policy.Approval{Policy: descriptor})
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
				providerPollBackend: func(backend workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
					},
					Projects: []globalconfig.Project{{ID: "native", Workflow: workflowPath, Workdir: root, Weight: 1}},
				},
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
						sched = src
						if hb, ok := src.(remoterunner.Heartbeater); ok {
							heartbeater = hb
						}
						hbMu.Unlock()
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

			hbMu.Lock()
			pendingHB := heartbeater
			pendingSched := sched
			pendingBatches := slices.Clone(received)
			hbMu.Unlock()
			if pendingHB == nil || pendingSched == nil {
				t.Fatal("heartbeater or scheduler not captured while catalog probe held open")
			}
			for i, batch := range pendingBatches {
				if len(batch) != 0 {
					t.Fatalf("pending heartbeat %d advertised %+v while catalog discovery was still in flight, want empty", i, batch)
				}
			}
			if err := pendingHB.Heartbeat(ctx); err != nil {
				t.Fatalf("periodic Heartbeat() while catalog discovery pending = %v, want nil", err)
			}
			if _, claimErr := pendingSched.FetchCandidateIssues(ctx, orchestrator.SchedulingRequest{ProjectID: "native", Policy: descriptor}); !errors.Is(claimErr, providercapacity.ErrCatalogUnavailable) {
				t.Fatalf("claim while catalog discovery pending = %v, want ErrCatalogUnavailable", claimErr)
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

			if tc.failCatalog {
				hbMu.Lock()
				hb := heartbeater
				hbMu.Unlock()
				if hb == nil {
					t.Fatal("heartbeater not captured")
				}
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
		})
	}
}

func TestProviderUsagePollerClaudeAndPiEdgeCases(t *testing.T) {
	t.Run("claude loggedIn without email or known billing records unknown with poll timestamp", func(t *testing.T) {
		usage := &runner.ProviderUsage{}
		pollAt := time.Date(2026, time.December, 7, 20, 0, 0, 0, time.UTC)
		cfg := globalconfig.Config{
			Global: globalconfig.Settings{
				MaxConcurrentAgents: 2,
				Agents: workflowconfig.Agents{
					Backends: []workflowconfig.AgentBackend{
						{ID: "claude", Kind: workflowconfig.AgentBackendClaudeCode},
					},
				},
			},
		}
		var logBuf bytes.Buffer
		poller := providerUsagePoller{
			configuration: func() globalconfig.Config { return cfg },
			usage:         usage,
			now:           func() time.Time { return pollAt },
			timeout:       5 * time.Second,
			logger:        slog.New(slog.NewTextHandler(&logBuf, nil)),
			buildBackend: func(workflowconfig.AgentBackend) (runner.AgentBackend, error) {
				return claudecode.NewAgentBackend(claudecode.Options{
					CommandFactoryWithArgs: func(ctx context.Context, _ []string) *exec.Cmd {
						return exec.CommandContext(ctx, "sh", "-c", `printf '{"loggedIn":true}\n'`)
					},
				})
			},
		}

		poller.pollOnce(t.Context())

		snap := usage.Snapshot("claude")
		if snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(pollAt) || snap.Billing != "unknown" || snap.AccountLabel != "" {
			t.Fatalf("claude snapshot after pollOnce = %+v, want availability=unknown at %v with unknown billing and empty label", snap, pollAt)
		}
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected warning logs for logged-in claude: %q", logBuf.String())
		}
	})

	t.Run("pi auth directory error preserves prior observation and logs one classified warning", func(t *testing.T) {
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("HOME", "")
		t.Setenv("USERPROFILE", "")

		usage := &runner.ProviderUsage{}
		seedAt := time.Date(2026, time.December, 7, 18, 0, 0, 0, time.UTC)
		pct := 25.0
		usage.ObserveAccount("pi", "", "prior@example.com")
		usage.ObserveBilling("pi", "subscription")
		usage.Observe("pi", &telemetry.RateLimits{
			Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &seedAt},
		})

		cfg := globalconfig.Config{
			Global: globalconfig.Settings{
				MaxConcurrentAgents: 2,
				Agents: workflowconfig.Agents{
					Backends: []workflowconfig.AgentBackend{
						{ID: "codex", Kind: workflowconfig.AgentBackendCodex, Disabled: true},
						{ID: "pi", Kind: workflowconfig.AgentBackendPiAgent, Provider: "anthropic"},
					},
				},
			},
		}
		var logBuf bytes.Buffer
		poller := providerUsagePoller{
			configuration: func() globalconfig.Config { return cfg },
			usage:         usage,
			now:           func() time.Time { return seedAt.Add(time.Hour) },
			timeout:       5 * time.Second,
			logger:        slog.New(slog.NewTextHandler(&logBuf, nil)),
			buildBackend: func(b workflowconfig.AgentBackend) (runner.AgentBackend, error) {
				return piagent.NewAgentBackend(piagent.Options{
					BackendID: b.ID,
					Provider:  b.Provider,
					CommandFactory: func(ctx context.Context, _ []string) *exec.Cmd {
						t.Fatal("CLI should not run when Pi auth directory is unavailable")
						return nil
					},
				})
			},
		}

		poller.pollOnce(t.Context())

		snap := usage.Snapshot("pi")
		if snap.AccountLabel != "prior@example.com" || snap.Billing != "subscription" || snap.Availability != "available" || !snap.StatusObservedAt.Equal(seedAt) {
			t.Fatalf("pi snapshot after auth-dir error = %+v, want prior observation preserved", snap)
		}
		logged := logBuf.String()
		if got := strings.Count(logged, "provider status poll failed"); got != 1 {
			t.Fatalf("warning count = %d, want 1; logs: %q", got, logged)
		}
		if !strings.Contains(logged, "backend=pi") || !strings.Contains(logged, "error=provider_error") {
			t.Fatalf("warning missing backend or safe error class: %q", logged)
		}
	})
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
					buildBackend: func(workflowconfig.AgentBackend) (runner.AgentBackend, error) {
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
