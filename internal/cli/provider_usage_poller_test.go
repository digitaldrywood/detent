package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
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
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var agyCalls, codexCalls, claudeCalls atomic.Int32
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
						default:
							return nil, errors.New("unexpected backend")
						}
					},
				})
			}()

			synctest.Wait()
			if agyCalls.Load() != 1 || codexCalls.Load() != 1 || claudeCalls.Load() != 1 {
				t.Fatalf("startup calls = agy:%d codex:%d claude:%d, want 1 each", agyCalls.Load(), codexCalls.Load(), claudeCalls.Load())
			}

			source := runnerProviderReportsWithProbes(t.Context(), func() globalconfig.Config { return cfg }, "example-runner", time.Now, providerReportProbes{
				models: func(_ context.Context, backend workflowconfig.AgentBackend) ([]runner.AgentModel, error) {
					return []runner.AgentModel{{ID: backend.ID + "-model", Model: backend.ID + "-model"}}, nil
				},
			}, usage)

			reports, err := source()
			if err != nil || len(reports) != 3 {
				t.Fatalf("startup reports = (%+v, %v), want 3 reports", reports, err)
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
			if agyCalls.Load() != 2 || codexCalls.Load() != 2 || claudeCalls.Load() != 2 {
				t.Fatalf("hourly calls = agy:%d codex:%d claude:%d, want 2 each", agyCalls.Load(), codexCalls.Load(), claudeCalls.Load())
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
							{ID: "codex", Kind: workflowconfig.AgentBackendCodex},
						},
					},
				},
			}
			usage := &runner.ProviderUsage{}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))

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
						case "unauth-claude":
							return fakePollerAccountBackend{
								info: func(context.Context, runner.AgentProcessRequest) (runner.AgentAccountInfo, error) {
									return runner.AgentAccountInfo{Billing: "unknown", AccountKnown: true}, nil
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
			if unauth := usage.Snapshot("unauth-claude"); unauth.Availability != "" || unauth.AccountLabel != "" {
				t.Fatalf("unauth-claude snapshot = %+v", unauth)
			}
			if !strings.Contains(logs.String(), "missing-cli") {
				t.Fatalf("expected warning log for missing-cli, got %q", logs.String())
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
			if !strings.Contains(logged, "backend=antigravity") || !strings.Contains(logged, "deadline exceeded") {
				t.Fatalf("expected timeout warning with backend ID, got %q", logged)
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
