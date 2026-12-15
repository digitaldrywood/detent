package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type inventoryCleanupReaper struct {
	cleanupSweepReaper
	inventory  []connector.Issue
	cursors    []string
	reconciles int
}

func (r *inventoryCleanupReaper) ReconcileWorkspaces(context.Context, []connector.Issue) (WorkspaceReconcileResult, error) {
	r.reconciles++
	return WorkspaceReconcileResult{}, nil
}

func (r *inventoryCleanupReaper) WorkspaceCleanupIssues(_ context.Context, cursor string, _ int) ([]connector.Issue, string, error) {
	r.cursors = append(r.cursors, cursor)
	return r.inventory, "next", nil
}

func TestWorkspaceCleanupRetriesLocalInventory(t *testing.T) {
	cfg := normalizeConfig(Config{TerminalStates: []string{"Done"}, WorkspaceCleanupSweepInterval: time.Hour})
	issue := connector.Issue{ID: "wi_closed", Identifier: "prj_example#1", State: "Done", Closed: true}
	tracker := &runningStateConnector{issues: []connector.Issue{issue}, err: errors.New("Hub request failed with status 502")}
	reaper := &inventoryCleanupReaper{inventory: []connector.Issue{issue, issue}}
	o := &Orchestrator{cfg: cfg, connector: tracker, reaper: reaper, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	state := newState(cfg)
	now := time.Now()
	state.LastWorkspaceCleanupAt = now
	state.ReapedWorkspaces[issue.ID] = now.Add(-time.Hour)
	o.startWorkspaceCleanup(t.Context(), &state, now)
	finishTestWorkspaceCleanup(t, o, &state)
	if len(reaper.issues) != 0 || state.workspaceCleanupInventoryCursor != "" {
		t.Fatalf("failed fetch advanced cleanup: issues=%v cursor=%q", reaper.issues, state.workspaceCleanupInventoryCursor)
	}
	tracker.err = nil
	o.startWorkspaceCleanup(t.Context(), &state, now.Add(time.Second))
	finishTestWorkspaceCleanup(t, o, &state)
	if len(reaper.issues) != 1 || reaper.issues[0].ID != issue.ID || !slices.Equal(tracker.requestedIDs, []string{issue.ID}) {
		t.Fatalf("later tick did not clean the local backlog: reaped=%v requested=%v", reaper.issues, tracker.requestedIDs)
	}
	if !slices.Equal(reaper.cursors, []string{"", ""}) || state.workspaceCleanupInventoryCursor != "next" {
		t.Fatalf("inventory did not retry the same page: cursors=%v next=%q", reaper.cursors, state.workspaceCleanupInventoryCursor)
	}
	if reaper.reconciles != 2 {
		t.Fatalf("local inventory reconciliation skipped a tick: %d", reaper.reconciles)
	}
}

type storageCleanupScheduling struct {
	*hubSchedulingSource
	check      func()
	constraint func() string
}

func (s *storageCleanupScheduling) WorkspaceStorageConstraint(context.Context) string {
	return s.constraint()
}

func (s *storageCleanupScheduling) FetchCandidateIssues(context.Context, SchedulingRequest) ([]connector.Issue, error) {
	s.check()
	return nil, nil
}

func TestStoragePressureReclaimsBeforeClaim(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		for _, freed := range []bool{false, true} {
			t.Run(fmt.Sprintf("in_flight=%v/freed=%v", inFlight, freed), func(t *testing.T) {
				cfg := normalizeConfig(Config{ActiveStates: []string{"Todo"}, TerminalStates: []string{"Done"}, WorkspaceCleanupSweepInterval: time.Hour})
				issue := connector.Issue{ID: "closed", Identifier: "owner/repository#1", State: "Done", Closed: true}
				tracker := &runningStateConnector{issuesByState: []connector.Issue{issue}}
				reaper := &cleanupSweepReaper{}
				var logs bytes.Buffer
				projections := &retentionProjectionStore{}
				o := &Orchestrator{cfg: cfg, connector: tracker, reaper: reaper, workAttempts: projections, logger: slog.New(slog.NewTextHandler(&logs, nil))}
				state := newState(cfg)
				now := time.Now()
				state.LastWorkspaceCleanupAt = now
				if inFlight {
					o.startWorkspaceCleanupPass(t.Context(), &state, now, true)
				}
				checked := false
				observations := 0
				o.scheduling = &storageCleanupScheduling{constraint: func() string {
					observations++
					if observations > 1 && freed {
						return ""
					}
					return "below reserve"
				}, check: func() {
					checked = true
					if len(reaper.issues) != 1 || reaper.issues[0].ID != issue.ID || o.workspaceCleanupCancel != nil {
						t.Fatalf("claim checked capacity before reclamation: reaped=%v active=%v", reaper.issues, o.workspaceCleanupCancel != nil)
					}
					if strings.Contains(logs.String(), "runner host storage limits capacity") == freed {
						t.Fatalf("capacity log did not use storage after cleanup: %s", logs.String())
					}
				}}
				if _, err := o.fetchCandidateIssuesForTick(t.Context(), &state, now); err != nil {
					t.Fatal(err)
				}
				o.stopWorkspaceCleanup()
				if !checked {
					t.Fatal("claim path was not reached")
				}
				if projections.calls == 0 {
					t.Fatal("cleanup pass skipped the store projection backfill")
				}
			})
		}
	}
}

func TestActiveWorkspaceIssuesRetainsRunningOwnership(t *testing.T) {
	cfg := normalizeConfig(Config{TerminalStates: []string{"Done"}})
	state := newState(cfg)
	issue := connector.Issue{ID: "wi_running", Identifier: "prj_example#1", State: "Done", Closed: true}
	state.BoardIssues = []connector.Issue{issue}
	state.Running[issue.ID] = Running{Issue: issue}
	active := activeWorkspaceIssues(&state, cfg.TerminalStates)
	if len(active) != 1 || active[0].Metadata["workspace_cleanup_running"] != "true" {
		t.Fatalf("running lease not preserved for workspace cleanup: %+v", active)
	}
	if state.Running[issue.ID].Issue.Metadata["workspace_cleanup_running"] != "" {
		t.Fatal("cleanup mutated the running issue")
	}
}

func TestCleanupIssueOrder(t *testing.T) {
	t.Parallel()
	unordered := []connector.Issue{{ID: "c"}, {ID: "a"}, {ID: "b"}}
	tests := []struct {
		name   string
		issues []connector.Issue
		cursor string
		want   []string
	}{
		{name: "nil issues"},
		{name: "empty issues", issues: []connector.Issue{}, cursor: "b"},
		{name: "single issue", issues: []connector.Issue{{ID: "b"}}, cursor: "b", want: []string{"b"}},
		{name: "before first", issues: unordered, cursor: "", want: []string{"a", "b", "c"}},
		{name: "at first", issues: unordered, cursor: "a", want: []string{"b", "c", "a"}},
		{name: "between issues", issues: unordered, cursor: "bb", want: []string{"c", "a", "b"}},
		{name: "at last", issues: unordered, cursor: "c", want: []string{"a", "b", "c"}},
		{name: "after last", issues: unordered, cursor: "z", want: []string{"a", "b", "c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := slices.Clone(tt.issues)
			before := slices.Clone(issues)
			ordered := cleanupIssueOrder(issues, tt.cursor)
			var ids []string
			for _, issue := range ordered {
				ids = append(ids, issue.ID)
			}
			if !slices.Equal(ids, tt.want) {
				t.Fatalf("cleanupIssueOrder() IDs = %v, want %v", ids, tt.want)
			}
			if !reflect.DeepEqual(issues, before) {
				t.Fatal("cleanupIssueOrder() changed the input")
			}
			if len(ordered) > 0 {
				ordered[0].ID = "changed"
				if !reflect.DeepEqual(issues, before) {
					t.Fatal("cleanupIssueOrder() result aliases the input")
				}
			}
		})
	}
}

func finishTestWorkspaceCleanup(t *testing.T, o *Orchestrator, state *State) {
	t.Helper()
	if o.workspaceCleanupCancel == nil {
		return
	}
	select {
	case result := <-o.workspaceCleanupResults:
		o.finishWorkspaceCleanup(state, result)
	case <-t.Context().Done():
		t.Fatal("cleanup did not finish")
	}
	o.workspaceCleanupWG.Wait()
}

func TestWorkspaceCleanupBatch(t *testing.T) {
	for _, count := range []int{0, 1, 10, 11, 50, 135} {
		for _, preserved := range []bool{false, true} {
			t.Run(fmt.Sprintf("count=%d/preserved=%v", count, preserved), func(t *testing.T) {
				cfg := normalizeConfig(Config{TerminalStates: []string{"Done"}, WorkspaceCleanupSweepInterval: time.Hour})
				tracker := &runningStateConnector{}
				for i := range count {
					tracker.issuesByState = append(tracker.issuesByState, connector.Issue{ID: fmt.Sprintf("%03d", i), Identifier: fmt.Sprintf("repo#%d", i), State: "Done"})
				}
				reaper := &cleanupSweepReaper{}
				if preserved {
					reaper.err = workspace.ErrWorkspacePreserved
				}
				o := &Orchestrator{cfg: cfg, connector: tracker, reaper: reaper, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				state := newState(cfg)
				now := time.Now()
				for pass := range 2 {
					start := len(reaper.issues)
					o.startWorkspaceCleanup(t.Context(), &state, now.Add(time.Duration(pass)*time.Hour))
					finishTestWorkspaceCleanup(t, o, &state)
					want := min(count, workspaceCleanupBatchSize)
					if !preserved {
						want = min(max(0, count-pass*workspaceCleanupBatchSize), workspaceCleanupBatchSize)
					}
					if got := len(reaper.issues) - start; got != want {
						t.Fatalf("pass %d calls=%d want=%d", pass, got, want)
					}
				}
				if count > workspaceCleanupBatchSize && len(reaper.issues) > workspaceCleanupBatchSize && reaper.issues[0].ID == reaper.issues[workspaceCleanupBatchSize].ID {
					t.Fatal("retained candidates starved the next batch")
				}
			})
		}
	}
}

func TestWorkspaceCleanupResultPreservesNewOwner(t *testing.T) {
	cfg := Config{}
	before := newState(cfg)
	after := before.clone()
	after.ReapedWorkspaces["issue"] = time.Now()
	current := before.clone()
	current.Running["issue"] = Running{}
	current.CleanupFailures["new"] = "new failure"
	o := &Orchestrator{workspaceCleanupCancel: func() {}}
	o.finishWorkspaceCleanup(&current, workspaceCleanupResult{before: before, after: after})
	if _, ok := current.ReapedWorkspaces["issue"]; ok {
		t.Fatal("old sweep marked a replacement worker as reaped")
	}
	if current.CleanupFailures["new"] != "new failure" {
		t.Fatal("sweep lost concurrent failure")
	}
}

func TestWorkspaceCleanupNeverAppliesTrackerObservations(t *testing.T) {
	for _, newerRefresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer_refresh=%v", newerRefresh), func(t *testing.T) {
			before := newState(Config{})
			before.LastRefreshAt = time.Now()
			before.Running["issue"] = Running{Issue: connector.Issue{ID: "issue", State: "In Progress"}, Generation: 1}
			after := before.clone()
			terminal := after.Running["issue"]
			terminal.Issue.State = "Done"
			terminal.CompletionLane = "Done"
			after.Running["issue"] = terminal
			current := before.clone()
			if newerRefresh {
				// A newer refresh saw the terminal lane and then its reversal. State
				// equality cannot distinguish this from the original active snapshot.
				current.Running["issue"] = terminal
				current.LastRefreshAt = before.LastRefreshAt.Add(time.Minute)
				active := current.Running["issue"]
				active.Issue.State = "In Progress"
				active.CompletionLane = ""
				current.Running["issue"] = active
				current.LastRefreshAt = before.LastRefreshAt.Add(2 * time.Minute)
			}
			o := &Orchestrator{workspaceCleanupCancel: func() {}}
			o.finishWorkspaceCleanup(&current, workspaceCleanupResult{before: before, after: after})
			if got := current.Running["issue"]; got.Issue.State != "In Progress" || got.CompletionLane != "" {
				t.Fatalf("cleanup replaced authoritative running observation: %+v", got)
			}
		})
	}
}

type historyRetentionAttempts struct {
	store.WorkAttemptStore
	calls chan time.Time
}

func (s *historyRetentionAttempts) PruneRuntimeHistory(_ context.Context, now time.Time) error {
	s.calls <- now
	return nil
}

func TestWorkspaceCleanupMaintainsHistoryBetweenWorkspaceSweeps(t *testing.T) {
	for _, withReaper := range []bool{false, true} {
		t.Run(strconv.FormatBool(withReaper), func(t *testing.T) {
			cfg := normalizeConfig(Config{WorkspaceCleanupSweepInterval: time.Hour})
			attempts := &historyRetentionAttempts{calls: make(chan time.Time, 2)}
			o := &Orchestrator{cfg: cfg, connector: &runningStateConnector{}, workAttempts: attempts, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if withReaper {
				o.reaper = &cleanupSweepReaper{}
			}
			state := newState(cfg)
			now := time.Now()
			state.LastWorkspaceCleanupAt = now
			for _, at := range []time.Time{now, now.Add(time.Second)} {
				o.startWorkspaceCleanup(t.Context(), &state, at)
				finishTestWorkspaceCleanup(t, o, &state)
				select {
				case got := <-attempts.calls:
					if !got.Equal(at) {
						t.Fatalf("retention clock=%v want %v", got, at)
					}
				default:
					t.Fatal("cleanup owner skipped store retention")
				}
			}
		})
	}
}

type testCleanupClock struct {
	mu       sync.Mutex
	now      time.Time
	contexts []*testClockedDeadlineContext
}

func newTestCleanupClock(start time.Time) *testCleanupClock {
	return &testCleanupClock{now: start}
}

func (c *testCleanupClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testCleanupClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var expired []*testClockedDeadlineContext
	for _, ctx := range c.contexts {
		if !now.Before(ctx.deadline) {
			expired = append(expired, ctx)
		}
	}
	c.mu.Unlock()
	for _, ctx := range expired {
		ctx.finish(context.DeadlineExceeded)
	}
}

func (c *testCleanupClock) WithTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	c.mu.Lock()
	deadline := c.now.Add(timeout)
	alreadyExpired := !c.now.Before(deadline)
	ctx := &testClockedDeadlineContext{
		Context:  parent,
		deadline: deadline,
		done:     make(chan struct{}),
	}
	c.contexts = append(c.contexts, ctx)
	c.mu.Unlock()

	if err := parent.Err(); err != nil {
		ctx.finish(err)
	} else if alreadyExpired {
		ctx.finish(context.DeadlineExceeded)
	}
	stopParent := context.AfterFunc(parent, func() {
		ctx.finish(parent.Err())
	})
	cancel := func() {
		stopParent()
		ctx.finish(context.Canceled)
	}
	return ctx, cancel
}

type testClockedDeadlineContext struct {
	context.Context
	deadline time.Time
	mu       sync.Mutex
	done     chan struct{}
	closed   bool
	err      error
}

func (c *testClockedDeadlineContext) Deadline() (time.Time, bool) {
	if parentDeadline, ok := c.Context.Deadline(); ok && parentDeadline.Before(c.deadline) {
		return parentDeadline, true
	}
	return c.deadline, true
}

func (c *testClockedDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *testClockedDeadlineContext) Err() error {
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if parentErr := c.Context.Err(); parentErr != nil {
		c.finish(parentErr)
		c.mu.Lock()
		err = c.err
		c.mu.Unlock()
		return err
	}
	return nil
}

func (c *testClockedDeadlineContext) finish(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.err = err
	c.closed = true
	close(c.done)
}

type testCleanupDiagnosticError struct {
	path string
	err  error
}

func (e testCleanupDiagnosticError) Error() string         { return e.err.Error() }
func (e testCleanupDiagnosticError) Unwrap() error         { return e.err }
func (e testCleanupDiagnosticError) WorkspacePath() string { return e.path }
func (e testCleanupDiagnosticError) Remediation() string   { return "retry cleanup" }

type stageBudgetTestReaper struct {
	reap      func(context.Context, connector.Issue) (WorkspaceReapResult, error)
	reconcile func(context.Context, []connector.Issue) (WorkspaceReconcileResult, error)
}

func (r *stageBudgetTestReaper) ReapWorkspace(ctx context.Context, issue connector.Issue) (WorkspaceReapResult, error) {
	if r.reap != nil {
		return r.reap(ctx, issue)
	}
	return WorkspaceReapResult{}, nil
}

func (r *stageBudgetTestReaper) ReconcileWorkspaces(ctx context.Context, active []connector.Issue) (WorkspaceReconcileResult, error) {
	if r.reconcile != nil {
		return r.reconcile(ctx, active)
	}
	return WorkspaceReconcileResult{}, nil
}

func TestWorkspaceCleanupScanStageBudget(t *testing.T) {
	const (
		pollBudget = 10 * time.Second
		stalled    = "/workspaces/stalled"
	)
	tests := []struct {
		name               string
		stage              string
		priorElapsed       time.Duration
		scanStageDurations []time.Duration
		cancelParentInScan bool
		wantScanCalls      int
		wantScanErr        error
		wantFailureCount   int
		wantLastCleanupSet bool
	}{
		{
			name:               "reconcile multi-stage scans succeed after earlier step consumes most of pass budget",
			stage:              "reconcile",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{20 * time.Second, 20 * time.Second},
			wantScanCalls:      2,
			wantFailureCount:   0,
			wantLastCleanupSet: true,
		},
		{
			name:               "reap multi-stage scans succeed after earlier step consumes most of pass budget",
			stage:              "reap",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{20 * time.Second, 20 * time.Second},
			wantScanCalls:      2,
			wantFailureCount:   0,
			wantLastCleanupSet: false,
		},
		{
			name:               "exhausted pass defers reconcile without recording failure",
			stage:              "reconcile",
			priorElapsed:       pollBudget,
			wantScanCalls:      0,
			wantFailureCount:   0,
			wantLastCleanupSet: false,
		},
		{
			name:               "exhausted pass defers reap without recording failure",
			stage:              "reap",
			priorElapsed:       pollBudget,
			wantScanCalls:      0,
			wantFailureCount:   0,
			wantLastCleanupSet: false,
		},
		{
			name:               "reconcile exceeding its own stage budget records failure",
			stage:              "reconcile",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{workspace.MinimumProcessScanTimeout},
			wantScanCalls:      1,
			wantScanErr:        context.DeadlineExceeded,
			wantFailureCount:   1,
			wantLastCleanupSet: false,
		},
		{
			name:               "reap exceeding its own stage budget records failure",
			stage:              "reap",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{workspace.MinimumProcessScanTimeout},
			wantScanCalls:      1,
			wantScanErr:        context.DeadlineExceeded,
			wantFailureCount:   1,
			wantLastCleanupSet: false,
		},
		{
			name:               "parent cancellation stops reconcile scan without failure",
			stage:              "reconcile",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{time.Second},
			cancelParentInScan: true,
			wantScanCalls:      1,
			wantScanErr:        context.Canceled,
			wantFailureCount:   0,
			wantLastCleanupSet: false,
		},
		{
			name:               "parent cancellation stops reap scan without failure",
			stage:              "reap",
			priorElapsed:       9500 * time.Millisecond,
			scanStageDurations: []time.Duration{time.Second},
			cancelParentInScan: true,
			wantScanCalls:      1,
			wantScanErr:        context.Canceled,
			wantFailureCount:   0,
			wantLastCleanupSet: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)
			clock := newTestCleanupClock(start)
			cfg := normalizeConfig(Config{
				PollInterval:                  pollBudget,
				TerminalStates:                []string{"Done"},
				WorkspaceCleanupSweepInterval: time.Hour,
			})
			issue := connector.Issue{ID: "wi_done", Identifier: "owner/repository#1", State: "Done", Closed: true}
			tracker := &runningStateConnector{}
			if tt.stage == "reap" {
				tracker.issuesByState = []connector.Issue{issue}
			}

			parentCtx, cancelParent := context.WithCancel(t.Context())
			defer cancelParent()

			scanStarted := make(chan struct{}, 1)
			var (
				scanMu    sync.Mutex
				scanCalls int
				scanErr   error
			)
			runScan := func(ctx context.Context) error {
				stageStart := clock.Now()
				stageDeadline, hasStageDeadline := ctx.Deadline()
				if !hasStageDeadline {
					t.Errorf("cleanup stage context missing outer deadline")
				} else if got := stageDeadline.Sub(stageStart); got < workspaceCleanupStageTimeoutMultiplier*workspace.MinimumProcessScanTimeout {
					t.Errorf("cleanup stage outer budget = %v, want at least %v", got, workspaceCleanupStageTimeoutMultiplier*workspace.MinimumProcessScanTimeout)
				}
				for _, stageDuration := range tt.scanStageDurations {
					scanStart := clock.Now()
					scanCtx, cancelScan := workspace.ProcessScanTimeoutContext(ctx, workspace.MinimumProcessScanTimeout)
					deadline, ok := scanCtx.Deadline()
					if !ok {
						t.Errorf("scan context missing deadline")
					} else if got := deadline.Sub(scanStart); got < workspace.MinimumProcessScanTimeout {
						t.Errorf("scan stage budget = %v, want at least %v", got, workspace.MinimumProcessScanTimeout)
					}
					if err := scanCtx.Err(); err != nil {
						t.Errorf("scan started with already-cancelled context: %v", err)
					}
					scanMu.Lock()
					scanCalls++
					scanMu.Unlock()

					if tt.cancelParentInScan {
						scanStarted <- struct{}{}
						<-scanCtx.Done()
						err := scanCtx.Err()
						cancelScan()
						scanMu.Lock()
						scanErr = err
						scanMu.Unlock()
						return err
					}
					clock.Advance(stageDuration)
					err := scanCtx.Err()
					cancelScan()
					if err != nil {
						scanMu.Lock()
						scanErr = err
						scanMu.Unlock()
						return err
					}
				}
				return nil
			}

			reaper := &stageBudgetTestReaper{}
			if tt.stage == "reap" {
				reaper.reap = func(ctx context.Context, _ connector.Issue) (WorkspaceReapResult, error) {
					if err := runScan(ctx); err != nil {
						return WorkspaceReapResult{}, testCleanupDiagnosticError{path: stalled, err: err}
					}
					return WorkspaceReapResult{Path: stalled}, nil
				}
			} else {
				reaper.reconcile = func(ctx context.Context, _ []connector.Issue) (WorkspaceReconcileResult, error) {
					if err := runScan(ctx); err != nil {
						return WorkspaceReconcileResult{
							Failures: []runpkg.WorkspaceCleanupFailure{{Path: stalled, Error: err.Error()}},
						}, err
					}
					return WorkspaceReconcileResult{Removed: 1, CompletedPaths: []string{stalled}}, nil
				}
			}

			o := &Orchestrator{
				cfg:       cfg,
				connector: tracker,
				reaper:    reaper,
				logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
				now:       clock.Now,
				trimHostCache: func(ctx context.Context, _ toolcache.Policy, _ time.Time) error {
					clock.Advance(tt.priorElapsed)
					return ctx.Err()
				},
				workspaceCleanupWithTimeout: clock.WithTimeout,
			}
			state := newState(cfg)
			o.startWorkspaceCleanup(parentCtx, &state, start)
			if tt.cancelParentInScan {
				<-scanStarted
				cancelParent()
			}
			finishTestWorkspaceCleanup(t, o, &state)

			scanMu.Lock()
			gotCalls := scanCalls
			gotErr := scanErr
			scanMu.Unlock()

			if gotCalls != tt.wantScanCalls {
				t.Fatalf("scan calls = %d, want %d", gotCalls, tt.wantScanCalls)
			}
			if !errors.Is(gotErr, tt.wantScanErr) {
				t.Fatalf("scan err = %v, want %v", gotErr, tt.wantScanErr)
			}
			if len(state.CleanupFailures) != tt.wantFailureCount {
				t.Fatalf("CleanupFailures = %+v, want count %d", state.CleanupFailures, tt.wantFailureCount)
			}
			if tt.wantFailureCount > 0 {
				if state.CleanupFailureAt.IsZero() {
					t.Fatal("CleanupFailureAt is zero, want recorded timestamp")
				}
				if !strings.Contains(state.CleanupFailures[stalled], context.DeadlineExceeded.Error()) {
					t.Fatalf("CleanupFailures[%q] = %q, want deadline exceeded", stalled, state.CleanupFailures[stalled])
				}
			} else if !state.CleanupFailureAt.IsZero() {
				t.Fatalf("CleanupFailureAt = %v, want zero", state.CleanupFailureAt)
			}
			if gotSet := !state.LastWorkspaceCleanupAt.IsZero(); gotSet != tt.wantLastCleanupSet {
				t.Fatalf("LastWorkspaceCleanupAt set = %v, want %v", gotSet, tt.wantLastCleanupSet)
			}
		})
	}
}
