package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type failingRetentionReaper struct {
	cleanupSweepReaper
	err error
}

type localRetentionReaper struct {
	cleanupSweepReaper
	*workspace.LocalGit
}

func (r *failingRetentionReaper) SweepRetention(_ context.Context, request workspace.RetentionRequest) (workspace.RetentionTotals, error) {
	return workspace.RetentionTotals{Workdir: "test", At: request.Now}, r.err
}

type retentionProjectionStore struct {
	store.WorkAttemptStore
	calls int
}

func (s *retentionProjectionStore) BackfillTypedProjections(context.Context) (int, error) {
	s.calls++
	return 0, nil
}

func TestRetentionQuarantineWarningOncePerPath(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		paths []string
	}{
		{name: "one unremovable path", paths: []string{".detent/quarantine/old-a"}},
		{name: "two unremovable paths", paths: []string{".detent/quarantine/old-a", ".detent/quarantine/old-b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var failures []error
			for _, path := range test.paths {
				failures = append(failures, &os.PathError{Op: "RemoveAll", Path: path, Err: fs.ErrPermission})
			}
			var logs bytes.Buffer
			projections := &retentionProjectionStore{}
			o := &Orchestrator{
				reaper:       &failingRetentionReaper{err: errors.Join(failures...)},
				workAttempts: projections,
				logger:       slog.New(slog.NewTextHandler(&logs, nil)),
			}
			for range 3 {
				o.sweepRetention(t.Context(), &State{}, time.Now())
			}
			if projections.calls != 3 {
				t.Fatalf("retention projection ticks=%d", projections.calls)
			}
			if got := strings.Count(logs.String(), "workspace retention failed"); got != len(test.paths) {
				t.Fatalf("warnings=%d want=%d: %s", got, len(test.paths), logs.String())
			}
			for _, path := range test.paths {
				if got := strings.Count(logs.String(), path); got != 1 {
					t.Fatalf("warnings for %s=%d: %s", path, got, logs.String())
				}
			}
		})
	}
}

type retentionTestReaper struct {
	cleanupSweepReaper
	completed map[string]time.Time
	owned     []workspace.Issue
	request   workspace.RetentionRequest
}

func (r *retentionTestReaper) SweepRetention(ctx context.Context, request workspace.RetentionRequest) (workspace.RetentionTotals, error) {
	r.request = request
	owned := r.owned
	if owned == nil {
		owned = []workspace.Issue{{ID: "issue"}}
	}
	completed, err := request.Completed(ctx, owned)
	r.completed = completed
	return workspace.RetentionTotals{Workdir: "test", At: request.Now, HookLogs: workspace.RemovalTotal{Count: 2, Bytes: 32}}, err
}

func TestRetentionCompletionClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	done := now.Add(-8 * 24 * time.Hour)
	closed := now.Add(-7 * 24 * time.Hour)
	for _, test := range []struct {
		name, state              string
		closed, stage, closeTime bool
		want                     time.Time
		missing                  bool
		readErr                  error
	}{
		{name: "missing identity", missing: true},
		{name: "metadata read failed", readErr: errors.New("fresh issue metadata unavailable")},
		{name: "done", state: "Done", stage: true, want: done},
		{name: "cancelled", state: "Cancelled", stage: true, want: done},
		{name: "closed lane", state: "Closed", stage: true, want: done},
		{name: "duplicate lane", state: "Duplicate", stage: true, want: done},
		{name: "custom terminal", state: "Archived", stage: true, want: done},
		{name: "custom terminal unknown time", state: "Archived"},
		{name: "closed later comment", state: "Backlog", closed: true, closeTime: true, want: closed},
		{name: "done then closed", state: "Done", stage: true, closed: true, closeTime: true, want: done},
		{name: "unknown time", state: "Done"},
		{name: "active", state: "In Progress", stage: true},
		{name: "human review", state: "Human Review", stage: true},
	} {
		for _, useProbe := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/probe=%t", test.name, useProbe), func(t *testing.T) {
				issue := connector.Issue{ID: "issue", Identifier: "repo#1", State: test.state, Closed: test.closed, UpdatedAt: &now}
				if test.stage {
					issue.StageUpdatedAt = &done
				}
				if test.closeTime {
					issue.ClosedAt = &closed
				}
				reaper := &retentionTestReaper{}
				full := &rateLimitConnector{issuesByID: []connector.Issue{issue}, fetchByIDErr: test.readErr}
				if test.missing {
					full.issuesByID = nil
				}
				var tracker connector.Connector = full
				probe := &cleanupIDProbeConnector{rateLimitConnector: full}
				if useProbe {
					tracker = probe
				}
				o := &Orchestrator{cfg: Config{TerminalStates: normalizedStates([]string{"Done", "Cancelled", "Canceled", "Closed", "Duplicate", "Archived"})}, reaper: reaper, connector: tracker, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				state := State{}
				o.sweepRetention(t.Context(), &state, now)
				if useProbe {
					if probe.probeCalls != 1 || full.fetchByIDCalls != 0 || !slices.Equal(probe.requestedIDs, []string{issue.ID}) {
						t.Fatalf("probe=%d full=%d IDs=%v", probe.probeCalls, full.fetchByIDCalls, probe.requestedIDs)
					}
				} else if full.fetchByIDCalls != 1 {
					t.Fatalf("fallback reads=%d, want 1", full.fetchByIDCalls)
				}
				if got := reaper.completed[issue.ID]; !got.Equal(test.want) {
					t.Fatalf("completed=%v want=%v", got, test.want)
				}
				if len(state.WorkspaceRetention) != 1 || state.WorkspaceRetention[0].HookLogs.Count != 2 {
					t.Fatalf("totals=%+v", state.WorkspaceRetention)
				}
			})
		}
	}
}

type cleanupLookupConnector struct {
	*rateLimitConnector
	batches int
}

func (c *cleanupLookupConnector) FetchIssueStatesByIDs(_ context.Context, ids []string) ([]connector.Issue, error) {
	c.batches++
	var found []connector.Issue
	for _, issue := range c.issuesByID {
		if slices.Contains(ids, issue.ID) {
			found = append(found, issue)
		}
	}
	return found, c.fetchByIDErr
}

func TestCleanupConsumersPreserveUnverifiedReferences(t *testing.T) {
	for _, consumer := range []string{"reaper", "retention"} {
		for _, failure := range []error{nil, errors.New("pagination invalidated twice"), context.Canceled} {
			t.Run(fmt.Sprintf("%s/%v", consumer, failure), func(t *testing.T) {
				now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				ids := []string{"wi_terminal", "I_kwDO_example", "wi_active"}
				cfg := normalizeConfig(Config{ActiveStates: []string{"Todo"}, TerminalStates: []string{"Done"}})
				terminal := connector.Issue{ID: ids[0], Identifier: "prj_example#7", State: "Done", StageUpdatedAt: &now}
				active := connector.Issue{ID: ids[2], Identifier: "prj_example#8", State: "Todo"}
				tracker := &cleanupLookupConnector{rateLimitConnector: &rateLimitConnector{issuesByID: []connector.Issue{terminal, active}, fetchByIDErr: failure}}
				ids = append(slices.Repeat([]string{"I_kwDO_example"}, 100), ids...)
				reaper := &retentionTestReaper{}
				for _, id := range ids {
					reaper.owned = append(reaper.owned, workspace.Issue{ID: id})
				}
				o := newRateLimitTestOrchestrator(cfg, tracker)
				o.reaper = reaper
				state := newState(cfg)
				if consumer == "reaper" {
					o.reapWorkspaceIssueIDs(t.Context(), &state, ids, now)
					want := 0
					if failure == nil {
						want = 1
					}
					if len(reaper.issues) != want || want == 1 && reaper.issues[0].ID != terminal.ID {
						t.Fatalf("reaped=%+v", reaper.issues)
					}
				} else {
					o.sweepRetention(t.Context(), &state, now)
					want := 0
					if failure == nil {
						want = 1
						if tracker.batches != 2 {
							t.Fatalf("invalid first batch starved completion: %d reads", tracker.batches)
						}
					}
					if len(reaper.completed) != want || want == 1 && !reaper.completed[terminal.ID].Equal(now) {
						t.Fatalf("completion authority=%v", reaper.completed)
					}
				}
			})
		}
	}
}

type scopedRetentionConnector struct {
	*rateLimitConnector
	org     string
	project string
}

func (c *scopedRetentionConnector) NativeWorkspaceScope() (string, string) {
	return c.org, c.project
}

func TestRetentionNativeScopeAndActivePaths(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	reaper := &retentionTestReaper{}
	tracker := &scopedRetentionConnector{rateLimitConnector: &rateLimitConnector{}, org: "org_example", project: "prj_example"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"In Progress"}, TerminalStates: []string{"Done"}})
	o := newRateLimitTestOrchestrator(cfg, tracker)
	o.reaper = reaper
	state := newState(cfg)
	activePath := "/tmp/workspaces/attempt-abc-def--prj_example-1"
	state.Running["wi_1"] = Running{Issue: connector.Issue{ID: "wi_1", Identifier: "prj_example#1"}, WorkspacePath: activePath}
	o.sweepRetention(t.Context(), &state, now)
	if reaper.request.Organization != "org_example" || reaper.request.Project != "prj_example" {
		t.Fatalf("scope=(%q,%q), want (org_example,prj_example)", reaper.request.Organization, reaper.request.Project)
	}
	if !slices.Contains(reaper.request.ActivePaths, activePath) {
		t.Fatalf("ActivePaths=%v, want %q", reaper.request.ActivePaths, activePath)
	}
}

func TestRetentionSweepsSupersededAttemptForOpenIssue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	root := t.TempDir()
	source := e2eInitSourceRepo(t)
	remote := t.TempDir()
	e2eRunCommand(t, remote, "git", "init", "--bare")
	e2eRunGit(t, source, "remote", "add", "origin", remote)
	e2eRunGit(t, source, "push", "-u", "origin", "main")
	backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: root, SourceRoot: source, AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	superseded := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
	active := workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
	oldInfo, err := backend.Create(t.Context(), workspace.Issue{ProjectID: "prj_example", ID: "wi_open", Identifier: "prj_example#1", AttemptWorkspace: superseded})
	if err != nil {
		t.Fatal(err)
	}
	oldExec := filepath.Join(root, superseded.Key()+"-execution")
	if err := os.MkdirAll(oldExec, 0o700); err != nil {
		t.Fatal(err)
	}
	activeInfo, err := backend.Create(t.Context(), workspace.Issue{ProjectID: "prj_example", ID: "wi_open", Identifier: "prj_example#1", AttemptWorkspace: active})
	if err != nil {
		t.Fatal(err)
	}
	tracker := &scopedRetentionConnector{rateLimitConnector: &rateLimitConnector{}, org: "org_example", project: "prj_example"}
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "Rework", "In Progress"}, TerminalStates: []string{"Done"}})
	cfg.Project.ID = "prj_example"
	o := newRateLimitTestOrchestrator(cfg, tracker)
	o.reaper = &localRetentionReaper{LocalGit: backend}
	state := newState(cfg)
	state.Running["wi_open"] = Running{Issue: connector.Issue{ID: "wi_open", Identifier: "prj_example#1", State: "Rework"}, WorkspacePath: activeInfo.Path}

	o.sweepRetention(t.Context(), &state, now)

	if _, err := os.Stat(oldInfo.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("superseded attempt workspace still exists: %v", err)
	}
	if _, err := os.Stat(oldExec); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("superseded execution dir still exists: %v", err)
	}
	if _, err := os.Stat(activeInfo.Path); err != nil {
		t.Fatalf("active attempt workspace was removed: %v", err)
	}
}
