package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/orchestrator/runtimehealth"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestFetchTickIssuesOwnsScan(t *testing.T) {
	for _, tt := range []struct {
		name               string
		beginErr, fetchErr error
	}{
		{name: "success"}, {name: "fetch failure", fetchErr: errors.New("fetch failed")}, {name: "cancelled wait", beginErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tracker := &scanLifecycleConnector{beginErr: tt.beginErr, fetchErr: tt.fetchErr, t: t}
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo"}})
			o := &Orchestrator{cfg: cfg, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			state := newState(cfg)
			_, ok := o.fetchTickIssues(t.Context(), &state, time.Now(), githubBudgetReserveDecision{}, nil)
			if want := tt.beginErr == nil && tt.fetchErr == nil; ok != want {
				t.Errorf("success = %v, want %v", ok, want)
			}
			if tracker.held {
				t.Error("scan not released")
			}
			if want := tt.beginErr == nil; tracker.fetched != want || tracker.released != want {
				t.Errorf("fetched=%v released=%v, want %v", tracker.fetched, tracker.released, want)
			}
		})
	}
}

type scanLifecycleConnector struct {
	connector.Connector
	t                       *testing.T
	onBegin, onFetch        func()
	beginErr, fetchErr      error
	held, fetched, released bool
}

func (c *scanLifecycleConnector) BeginRefreshScan(context.Context) (func(), error) {
	if c.onBegin != nil {
		c.onBegin()
	}
	if c.beginErr != nil {
		return nil, c.beginErr
	}
	c.held = true
	return func() { c.held = false; c.released = true }, nil
}
func (c *scanLifecycleConnector) CombinedRefreshEnabled() bool { return true }
func (c *scanLifecycleConnector) FetchRefreshIssues(context.Context, []string, []string, connector.IssueFilterHint) connector.RefreshIssueResult {
	if !c.held {
		c.t.Error("fetch without scan ownership")
	}
	if c.onFetch != nil {
		c.onFetch()
	}
	c.fetched = true
	return connector.RefreshIssueResult{CandidateError: c.fetchErr}
}

func TestRefreshScanWaitExcludedFromWatchdog(t *testing.T) {
	for _, tt := range []struct {
		name               string
		beginErr, fetchErr error
	}{
		{name: "success"}, {name: "cancelled", beginErr: context.Canceled}, {name: "fetch failure", fetchErr: errors.New("fetch failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const interval = time.Minute
				const wait = 3 * time.Minute
				var logs bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logs, nil))
				watchdog := runtimehealth.NewTickWatchdog("project", interval, logger)
				cfg := normalizeConfig(Config{ActiveStates: []string{"Todo"}})
				tracker := &scanLifecycleConnector{t: t, beginErr: tt.beginErr, fetchErr: tt.fetchErr}
				o := &Orchestrator{cfg: cfg, connector: tracker, logger: logger, tickWatchdog: watchdog}
				state := newState(cfg)
				state.PollInterval = interval
				started := time.Now()
				o.startTick(&state, started)
				// Preserve time already spent doing real work before entering the queue.
				time.Sleep(10 * time.Second)
				tracker.onBegin = func() {
					time.Sleep(wait)
					if got := watchdog.Evaluate(time.Now()); got.Status != telemetry.TickLivenessStatusReady || got.FrozenAt != nil {
						t.Errorf("queued scan liveness = %+v", got)
					}
				}
				tracker.onFetch = func() {
					if got := watchdog.Evaluate(time.Now()); got.Status != telemetry.TickLivenessStatusReady || got.MissedIntervals != 0 {
						t.Errorf("acquired scan liveness = %+v", got)
					}
				}
				timing := runtimehealth.NewRefreshTiming(logger, "project", false)
				timing.Next("tracker_fetch")
				o.fetchTickIssues(t.Context(), &state, started, githubBudgetReserveDecision{}, timing)
				logRefreshTiming(t.Context(), timing, true, &state)
				if !strings.Contains(logs.String(), "tracker_scan_wait_duration=3m0s") {
					t.Errorf("missing queue duration: %s", logs.String())
				}
				if strings.Contains(logs.String(), "tick loop frozen") {
					t.Error("healthy queue wait logged a frozen tick")
				}
				time.Sleep(2*interval - 10*time.Second - time.Nanosecond)
				if got := watchdog.Evaluate(time.Now()); got.Status != telemetry.TickLivenessStatusReady {
					t.Errorf("before threshold = %+v", got)
				}
				time.Sleep(time.Nanosecond)
				if got := watchdog.Evaluate(time.Now()); got.Status != telemetry.TickLivenessStatusNeedsAttention {
					t.Errorf("stalled work after wait = %+v", got)
				}
				o.finishTick(t.Context(), &state)
				next := state.NextRefreshAt
				// Completing the refresh restores the ordinary cadence; the old
				// queue wait must not postpone detection of a missed next tick.
				if got := watchdog.Evaluate(next.Add(interval)); got.Status != telemetry.TickLivenessStatusNeedsAttention {
					t.Errorf("missed next tick = %+v", got)
				}
				o.startTick(&state, time.Now())
				if got := watchdog.Evaluate(time.Now().Add(2 * interval)); got.Status != telemetry.TickLivenessStatusNeedsAttention {
					t.Errorf("next active tick = %+v", got)
				}
			})
		})
	}
}

func TestCandidatesMissingFromBoard(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name              string
		candidates, board []connector.Issue
		want              int
	}{
		{name: "empty"},
		{name: "missing", candidates: []connector.Issue{{ID: "a"}, {ID: "b"}, {ID: "c"}}, want: 3},
		{name: "retained and transitioned", candidates: []connector.Issue{{ID: "a", State: "Rework"}, {ID: "b", State: "Todo"}}, board: []connector.Issue{{ID: "a", State: "Rework"}, {ID: "b", State: "In Progress"}}},
		{name: "duplicates and empty identities", candidates: []connector.Issue{{ID: "a"}, {ID: "a"}, {}}, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := candidatesMissingFromBoard(tt.candidates, tt.board); got != tt.want {
				t.Fatalf("missing=%d want %d", got, tt.want)
			}
		})
	}
}

func TestTickWatchdogCompletedSlowRefresh(t *testing.T) {
	t.Parallel()
	for _, duration := range []time.Duration{560 * time.Second, 700 * time.Second} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				interval := 300 * time.Second
				var logs bytes.Buffer
				watchdog := runtimehealth.NewTickWatchdog("example-project", interval, slog.New(slog.NewTextHandler(&logs, nil)))
				orch := &Orchestrator{tickWatchdog: watchdog}
				started := time.Now()
				state := State{PollInterval: interval, LastRefreshAt: started, NextRefreshAt: started.Add(interval)}
				recordRefreshSourceSuccess(&state, telemetry.RefreshSourceCandidates, started)
				orch.startTick(&state, started)
				time.Sleep(duration)
				active := watchdog.Evaluate(time.Now())
				wantActive := telemetry.TickLivenessStatusReady
				if duration >= 2*interval {
					wantActive = telemetry.TickLivenessStatusNeedsAttention
				}
				if active.Status != wantActive {
					t.Fatalf("active refresh status = %s", active.Status)
				}
				orch.finishTick(t.Context(), &state)
				completed := time.Now()
				wantNext := completed.Add(interval)
				if !state.NextRefreshAt.Equal(wantNext) {
					t.Fatalf("NextRefreshAt = %v, want completion plus interval %v", state.NextRefreshAt, wantNext)
				}
				if duration < 2*interval && strings.Contains(logs.String(), "tick loop") {
					t.Fatalf("slow refresh caused liveness churn: %s", logs.String())
				}
				logs.Reset()
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				resetTicker(ticker, interval)
				time.Sleep(interval - time.Second)
				got := watchdog.Evaluate(time.Now())
				if got.Status != telemetry.TickLivenessStatusReady || got.NextRefreshOverdue || got.MissedIntervals != 0 || got.FrozenAt != nil {
					t.Fatalf("legitimate polling wait = %+v", got)
				}
				if got.LastTickAt == nil || !got.LastTickAt.Equal(started) || !state.LastRefreshAt.Equal(started) {
					t.Fatal("completion changed start-time evidence")
				}
				source := state.RefreshSources[telemetry.RefreshSourceCandidates]
				if source.LastSuccessAt == nil || !source.LastSuccessAt.Equal(started) {
					t.Fatal("completion changed source freshness evidence")
				}
				next := <-ticker.C
				if !next.Equal(wantNext) {
					t.Fatalf("timer fired at %v, want %v", next, wantNext)
				}
				orch.startTick(&state, next)
				if strings.Contains(logs.String(), "tick loop") {
					t.Fatalf("completed refresh caused liveness churn: %s", logs.String())
				}
			})
		})
	}
}
