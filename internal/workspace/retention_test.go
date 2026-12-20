package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/testenv"
)

func retentionBackend(t *testing.T) *LocalGit {
	t.Helper()
	backend, err := NewLocalGit(LocalGitOptions{Root: filepath.Join(t.TempDir(), "workspaces"), SourceRoot: initSourceRepo(t), AutoBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
	return backend
}

func retentionFixture(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("retained content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestLandingRetention(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		age    time.Duration
		remove bool
	}{
		{name: "stale", age: 2 * time.Hour, remove: true},
		{name: "boundary", age: time.Hour, remove: true},
		{name: "recent", age: time.Hour - time.Second},
		{name: "active", age: 2 * time.Hour},
		{name: "busy", age: 2 * time.Hour},
		{name: "locked", age: 2 * time.Hour},
		{name: "missing", age: 2 * time.Hour, remove: true},
		{name: "unregistered", age: 2 * time.Hour},
		{name: "staging", age: 2 * time.Hour, remove: true},
		{name: "legacy receipt", age: 2 * time.Hour, remove: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			head := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "HEAD"))
			issue := Issue{Identifier: "DD-LAND", Landing: &LandOptions{HeadSHA: head}}
			info, err := backend.infoForIssue(issue)
			if err != nil {
				t.Fatal(err)
			}
			path := info.Path
			if test.name == "staging" {
				path = filepath.Join(backend.root, "landing-"+info.Key)
			}
			if test.name == "unregistered" {
				retentionFixture(t, filepath.Join(path, "keep"), time.Now())
			} else {
				runGit(t, backend.sourceRoot, "worktree", "add", "--detach", path, head)
			}
			now := time.Now()
			at := now.Add(-test.age)
			stamp := path
			request := RetentionRequest{Now: now}
			switch test.name {
			case "active":
				request.Active = []Issue{issue}
			case "busy":
				backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return []int{123}, nil }
			case "locked":
				runGit(t, backend.sourceRoot, "worktree", "lock", path)
			case "missing":
				dir := strings.TrimSpace(runGit(t, path, "rev-parse", "--absolute-git-dir"))
				stamp = filepath.Join(dir, "gitdir")
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			case "legacy receipt":
				dir := strings.TrimSpace(runGit(t, path, "rev-parse", "--absolute-git-dir"))
				if err := os.WriteFile(filepath.Join(dir, "detent-landing.json"), []byte(`{"head_sha":"`+head+`","result":{"MergeSHA":"`+head+`"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(stamp, at, at); err != nil {
				t.Fatal(err)
			}
			totals, err := backend.SweepRetention(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if test.remove {
				want = 1
			}
			if totals.Landing.Count != want {
				t.Fatalf("landing removed = %+v, want %d", totals.Landing, want)
			}
			registered := strings.Contains(runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"), filepath.ToSlash(path))
			if test.name != "unregistered" && registered == test.remove {
				t.Fatalf("landing registration remains = %v, remove = %v", registered, test.remove)
			}
			_, statErr := os.Stat(path)
			if test.remove && !errors.Is(statErr, os.ErrNotExist) || !test.remove && statErr != nil {
				t.Fatalf("landing directory: %v", statErr)
			}
			if test.name == "legacy receipt" {
				commonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
				if err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256([]byte(filepath.Clean(path)))
				raw, err := os.ReadFile(filepath.Join(commonDir, fmt.Sprintf("detent-landing-%x.json", digest)))
				if err != nil {
					t.Fatalf("legacy receipt lost: %v", err)
				}
				var record struct {
					HeadSHA string     `json:"head_sha"`
					Result  LandResult `json:"result"`
				}
				if err := json.Unmarshal(raw, &record); err != nil || record.HeadSHA != head || record.Result.MergeSHA != head {
					t.Fatalf("legacy receipt invalid: %+v, %v", record, err)
				}
			}
		})
	}
}

func TestRetentionHookLogs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name   string
		age    time.Duration
		remove bool
	}{
		{"recent", 13 * 24 * time.Hour, false}, {"boundary", 14 * 24 * time.Hour, true}, {"expired", 15 * 24 * time.Hour, true}, {"future", -time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			}()
			path := ".detent/hook-logs/key/run.log"
			retentionFixture(t, filepath.Join(root.Name(), path), now.Add(-test.age))
			var total RemovalTotal
			if err := sweepHookLogs(root, now, &total); err != nil {
				t.Fatal(err)
			}
			_, err = root.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) != test.remove {
				t.Fatalf("removed=%v error=%v", test.remove, err)
			}
			if test.remove && (total.Count != 1 || total.Bytes != 16) {
				t.Fatalf("total=%+v", total)
			}
		})
	}
}

func TestRetentionQuarantine(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name  string
		count int
		age   time.Duration
		want  int
	}{
		{"young", 3, time.Hour, 0}, {"count", 7, time.Hour, 2}, {"age", 3, 4 * 24 * time.Hour, 3}, {"boundary", 1, 3 * 24 * time.Hour, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := retentionBackend(t)
			for i := range test.count {
				name := "workspace-" + now.Add(-test.age-time.Duration(i)*time.Second).Format(quarantineTimestampFormat)
				retentionFixture(t, filepath.Join(backend.root, ".detent/quarantine", name, "file"), now)
			}
			totals, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if totals.Quarantine.Count != test.want || totals.Quarantine.Bytes != int64(test.want*16) {
				t.Fatalf("totals=%+v", totals)
			}
		})
	}
}

func TestRetentionQuarantineReadOnlyDirectory(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name     string
		readOnly string
	}{
		{name: "writable"},
		{name: "read-only nested directory", readOnly: "cache"},
		{name: "read-only quarantine directory", readOnly: "."},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := retentionBackend(t)
			quarantine := filepath.Join(backend.root, ".detent/quarantine", "workspace-"+now.Add(-4*24*time.Hour).Format(quarantineTimestampFormat))
			retentionFixture(t, filepath.Join(quarantine, "cache", "file"), now)
			if test.readOnly != "" {
				readOnly := filepath.Join(quarantine, test.readOnly)
				if err := os.Chmod(readOnly, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(readOnly, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Error(err)
					}
				})
			}
			totals, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if totals.Quarantine.Count != 1 || totals.Quarantine.Bytes != 16 {
				t.Fatalf("totals=%+v", totals)
			}
			if _, err := os.Stat(quarantine); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("quarantine remains: %v", err)
			}
		})
	}
}

func TestRetentionQuarantineDoesNotChmodSymlinkTarget(t *testing.T) {
	t.Parallel()
	backend := retentionBackend(t)
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	quarantine := filepath.Join(backend.root, ".detent/quarantine", "workspace-"+now.Add(-4*24*time.Hour).Format(quarantineTimestampFormat))
	retentionFixture(t, filepath.Join(quarantine, "file"), now)
	target := t.TempDir()
	retentionFixture(t, filepath.Join(target, "keep"), now)
	if err := os.Chmod(target, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(target, 0o700); err != nil {
			t.Error(err)
		}
	})
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(quarantine, "link")); err != nil {
		t.Fatalf("create symlink fixture: %v", err)
	}
	if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("symlink target mode changed: info=%v err=%v", info, err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("symlink target content removed: %v", err)
	}
}

func TestRetentionAttempts(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name                             string
		registered, terminal, live, fail bool
		age                              time.Duration
		remove                           bool
	}{
		{name: "orphan old", age: 2 * time.Hour, remove: true}, {name: "orphan boundary", age: time.Hour, remove: true},
		{name: "orphan recent", age: time.Minute}, {name: "registered active", registered: true, age: 24 * time.Hour},
		{name: "terminal", registered: true, terminal: true, remove: true}, {name: "live", terminal: true, live: true},
		{name: "lookup failed", fail: true, age: 24 * time.Hour},
	} {
		for _, location := range []struct {
			name                      string
			external, removed, shared bool
		}{{name: "legacy"}, {name: "external", external: true}, {name: "external removed workspace", external: true, removed: true}, {name: "shared external", external: true, shared: true}} {
			t.Run(test.name+"/"+location.name, func(t *testing.T) {
				backend := retentionBackend(t)
				workspacePath := filepath.Join(backend.root, "workspace")
				path := filepath.Join(workspacePath, workerScratchRelativePath, "attempt-test")
				if location.external {
					t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })
					if !location.removed {
						if err := os.MkdirAll(workspacePath, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					if err := ensurePrivateDirectories(workerScratchBase(), WorkerScratchRoot(workspacePath)); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(WorkerScratchRoot(workspacePath), "attempt-test")
					if location.shared {
						group := workerScratchGroupIn(sharedWorkerScratchBase(), backend.root)
						t.Cleanup(func() { _ = os.RemoveAll(group) })
						if err := ensurePrivateDirectories(sharedWorkerScratchBase(), filepath.Join(group, "workspace")); err != nil {
							t.Fatal(err)
						}
						path = filepath.Join(group, "workspace", "attempt-test")
					}
				}
				retentionFixture(t, filepath.Join(path, "file"), now)
				if err := os.Chtimes(path, now.Add(-test.age), now.Add(-test.age)); err != nil {
					t.Fatal(err)
				}
				if test.live {
					backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return []int{999999}, nil }
				}
				var queried []string
				request := RetentionRequest{Now: now, ScratchState: func(_ context.Context, scratch string) (bool, bool, error) {
					queried = append(queried, scratch)
					if test.fail {
						return false, false, errors.New("unavailable")
					}
					return test.registered, test.terminal, nil
				}}
				total, err := backend.SweepRetention(t.Context(), request)
				if (err != nil) != test.fail {
					t.Fatalf("err=%v", err)
				}
				if len(queried) != 1 || queried[0] != path {
					t.Fatalf("scratch state queried for %q, want %q", queried, path)
				}
				_, err = os.Stat(path)
				if errors.Is(err, fs.ErrNotExist) != test.remove {
					t.Fatalf("remove=%v stat=%v total=%+v", test.remove, err, total)
				}
				_, err = os.Stat(filepath.Dir(path))
				if wantParentRemoved := location.removed && test.remove; errors.Is(err, fs.ErrNotExist) != wantParentRemoved {
					t.Fatalf("scratch parent removed=%v, want %v", err, wantParentRemoved)
				}
			})
		}
	}
}

func TestRetentionCompletedWorkspace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name                      string
		age                       time.Duration
		active, live, lookupError bool
		landing                   bool
		alias                     bool
		remove                    bool
	}{
		{name: "expired unpushed", age: 2 * time.Hour, remove: true}, {name: "boundary", age: time.Hour, remove: true},
		{name: "recent", age: 30 * time.Minute}, {name: "active", age: 2 * time.Hour, active: true},
		{name: "live", age: 2 * time.Hour, live: true}, {name: "lookup failure", age: 2 * time.Hour, lookupError: true},
		{name: "expired completion removes Code and landing", age: 2 * time.Hour, landing: true, remove: true},
		{name: "active issue protects landing", age: 2 * time.Hour, landing: true, active: true},
		{name: "active native alias protects work", age: 2 * time.Hour, active: true, alias: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := retentionBackend(t)
			issue := Issue{ID: "2681", Identifier: "repo#2681"}
			if test.alias {
				issue = Issue{ID: "wi_retention", ProjectID: "old-alias", Identifier: "prj_example#1"}
				key := legacyIssueKey(issue)
				runGit(t, backend.sourceRoot, "worktree", "add", "-b", autoBranchPrefix+strings.ToLower(key), filepath.Join(backend.root, key), "HEAD")
			}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			codePath := info.Path
			var codeUnchanged func()
			if test.landing {
				remote := initBareRemote(t)
				runGit(t, backend.sourceRoot, "config", "url.file://"+remote+".insteadOf", "https://github.com/example/repo.git")
				runGit(t, backend.sourceRoot, "remote", "add", "origin", "https://github.com/example/repo.git")
				runGit(t, backend.sourceRoot, "push", "-u", "origin", "main")
				codeUnchanged = preserveLandingOwner(t, info.Path)
				head := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
				issue.Landing = &LandOptions{Repository: RepositoryURL(t.Context(), backend.sourceRoot), HeadSHA: head}
				info, err = backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(info.Path, "unique.txt"), now)
			runGit(t, info.Path, "add", "unique.txt")
			runGit(t, info.Path, "commit", "-m", "unpushed work")
			if err := os.WriteFile(filepath.Join(info.Path, "unique.txt"), []byte("staged version\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, info.Path, "add", "unique.txt")
			if err := os.WriteFile(filepath.Join(info.Path, "unique.txt"), []byte("working version\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(info.Path, "README.md")); err != nil {
				t.Fatal(err)
			}

			retentionFixture(t, filepath.Join(info.Path, "dirty.txt"), now)
			if _, err := backend.CleanupIssue(t.Context(), issue); test.alias && err != nil || !test.alias && !errors.Is(err, ErrWorkspacePreserved) {
				t.Fatalf("baseline cleanup=%v", err)
			}
			request := RetentionRequest{Now: now, Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				if test.lookupError {
					return nil, errors.New("tracker unavailable")
				}
				return map[string]time.Time{issue.ID: now.Add(-test.age)}, nil
			}}
			if test.active {
				activeIssue := issue
				activeIssue.Landing = nil
				if test.alias {
					activeIssue.ProjectID = "new-alias"
				}
				request.Active = []Issue{activeIssue}
			}
			if test.live {
				backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return []int{999999}, nil }
			}
			total, err := backend.SweepRetention(t.Context(), request)
			if codeUnchanged != nil && !test.remove {
				codeUnchanged()
			}
			if (err != nil) != test.lookupError {
				t.Fatalf("sweep error=%v", err)
			}
			_, err = os.Stat(info.Path)
			if errors.Is(err, fs.ErrNotExist) != test.remove {
				t.Fatalf("remove=%v stat=%v total=%+v", test.remove, err, total)
			}
			if !test.remove {
				return
			}
			wantRemoved := 1
			if test.landing {
				wantRemoved = 2
				if _, err := os.Stat(codePath); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("completed Code workspace remains: %v", err)
				}
			}
			if total.Workspaces.Count != wantRemoved || total.Workspaces.Bytes == 0 {
				t.Fatalf("workspace removals = %+v, want %d", total.Workspaces, wantRemoved)
			}
			if total.Ownership.Count != wantRemoved || total.Ownership.Bytes == 0 {
				t.Fatalf("ownership removals = %+v", total.Ownership)
			}
			if _, err := os.Stat(filepath.Join(backend.root, ".detent/retained")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expired workspace left a local copy: %v", err)
			}
		})
	}
}

func TestRetentionOwnership(t *testing.T) {
	t.Parallel()
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "exists", true: "missing"}[missing], func(t *testing.T) {
			backend := retentionBackend(t)
			issue := Issue{ID: "2681", Identifier: "repo#2681"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			if missing {
				if err := os.RemoveAll(info.Path); err != nil {
					t.Fatal(err)
				}
			}
			totals, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if missing {
				want = 1
			}
			if totals.Ownership.Count != want {
				t.Fatalf("totals=%+v", totals)
			}
		})
	}
}

func TestRetentionRejectsRedirectedArtifacts(t *testing.T) {
	t.Parallel()
	for _, artifact := range []string{".detent/hook-logs", ".detent/quarantine", "workspace/.detent/worker-tmp"} {
		t.Run(artifact, func(t *testing.T) {
			backend := retentionBackend(t)
			now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
			target := filepath.Join(backend.root, "user-files")
			retentionFixture(t, filepath.Join(target, "important.log"), now.Add(-30*24*time.Hour))
			link := filepath.Join(backend.root, artifact)
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("create symlink fixture: %v", err)
			}
			_, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now, ScratchState: func(context.Context, string) (bool, bool, error) { return false, false, nil }})
			if err == nil {
				t.Fatal("expected symlink rejection")
			}
			if _, err := os.Stat(filepath.Join(target, "important.log")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetentionCompletedResidue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name     string
		foreign  bool
		checkout bool
		age      time.Duration
		remove   bool
		wantErr  bool
	}{
		{name: "expired residue", age: 8 * 24 * time.Hour, remove: true},
		{name: "recent residue", age: 30 * time.Minute},
		{name: "foreign git workspace", foreign: true, age: 8 * 24 * time.Hour, wantErr: true},
		{name: "checkout files remain", checkout: true, age: 8 * 24 * time.Hour, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			issue := Issue{ID: "2459", Identifier: "repo#2459"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
			retentionFixture(t, filepath.Join(info.Path, ".detent", "notes.md"), now)
			if test.foreign {
				runGit(t, info.Path, "init")
			}
			if test.checkout {
				retentionFixture(t, filepath.Join(info.Path, "untracked.txt"), now)
			}
			request := RetentionRequest{Now: now, Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{issue.ID: now.Add(-test.age)}, nil
			}}
			total, err := backend.SweepRetention(t.Context(), request)
			if (err != nil) != test.wantErr {
				t.Fatalf("sweep error=%v", err)
			}
			_, err = os.Stat(info.Path)
			if errors.Is(err, fs.ErrNotExist) != test.remove {
				t.Fatalf("remove=%v stat=%v total=%+v", test.remove, err, total)
			}
			if !test.remove {
				return
			}
			if total.Workspaces.Count != 1 || total.Workspaces.Bytes != 16 || total.Ownership.Count != 1 {
				t.Fatalf("totals=%+v", total)
			}
		})
	}
}

func TestIndependentScopeForRetention(t *testing.T) {
	backend := retentionBackend(t)
	now := time.Now().UTC()
	issue := Issue{ID: "wi_example", Identifier: "prj_example#1", AttemptWorkspace: AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}}
	for _, org := range []string{"org_first", "org_second"} {
		issue.AttemptWorkspace.Organization = org
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
			t.Fatal(err)
		}
	}
	second, err := backend.infoForIssue(issue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second.Path, "unpublished.txt"), []byte("second organization"), 0600); err != nil {
		t.Fatal(err)
	}
	request := RetentionRequest{Now: now, Completed: func(ctx context.Context, issues []Issue) (map[string]time.Time, error) {
		return map[string]time.Time{"wi_example": now.Add(-2 * time.Hour)}, nil
	}}
	if _, err := backend.SweepRetention(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(second.Path, "unpublished.txt")); err != nil {
		t.Errorf("issue-only completion removed the other organization's unpublished file: %v", err)
	}
}

func attachBareOrigin(t *testing.T, sourceRoot string) {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	if err := os.Mkdir(bare, 0o700); err != nil {
		t.Fatal(err)
	}
	branch := strings.TrimSpace(runGit(t, sourceRoot, "rev-parse", "--abbrev-ref", "HEAD"))
	runGit(t, bare, "init", "--bare", "-b", branch)
	runGit(t, sourceRoot, "remote", "add", "origin", bare)
	runGit(t, sourceRoot, "push", "-u", "origin", branch)
	runGit(t, sourceRoot, "remote", "set-head", "origin", "-a")
}

func TestAttemptWorkspaceRetention(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name           string
		age            time.Duration
		activeIssue    bool
		activeForeign  bool
		activePath     bool
		liveCheckout   bool
		liveExec       bool
		heldCheckout   bool
		heldScratch    bool
		heldSession    bool
		dirtyCheckout  bool
		unpushedCommit bool
		readOnlyFiles  bool
		unrecorded     bool
		completed      bool
		scanErrExec    bool
		otherOrg       bool
		unscoped       bool
		malformedExec  bool
		wantRemoved    bool
		wantExecRemove bool
		wantErr        bool
	}{
		{name: "expired attempt removed with execution dir", age: 2 * time.Hour, wantRemoved: true, wantExecRemove: true},
		{name: "recent attempt removed immediately", age: time.Second, wantRemoved: true, wantExecRemove: true},
		{name: "dirty open attempt removed", age: time.Second, dirtyCheckout: true, wantRemoved: true, wantExecRemove: true},
		{name: "unpushed open attempt removed", age: time.Second, unpushedCommit: true, wantRemoved: true, wantExecRemove: true},
		{name: "dirty terminal attempt removed", age: time.Second, dirtyCheckout: true, completed: true, wantRemoved: true, wantExecRemove: true},
		{name: "read-only files in attempt and execution dir removed", age: time.Second, readOnlyFiles: true, wantRemoved: true, wantExecRemove: true},
		{name: "unrecorded attempt removed with execution dir", age: time.Second, unrecorded: true, wantRemoved: true, wantExecRemove: true},
		{name: "active attempt workspace preserved", age: 2 * time.Hour, activeIssue: true},
		{name: "active foreign issue preserved", age: 2 * time.Hour, activeForeign: true},
		{name: "active running path preserved", age: 2 * time.Hour, activePath: true},
		{name: "live process in checkout preserves both", age: 2 * time.Hour, liveCheckout: true},
		{name: "live process in execution dir preserves both", age: 2 * time.Hour, liveExec: true},
		{name: "held checkout protects execution dir", age: 2 * time.Hour, heldCheckout: true},
		{name: "acquired scratch protects checkout and execution dir", age: 2 * time.Hour, heldScratch: true},
		{name: "held session protects checkout and execution dir", age: 2 * time.Hour, heldSession: true},
		{name: "scan error in execution dir preserves both", age: 2 * time.Hour, scanErrExec: true, wantErr: true},
		{name: "other organization preserved", age: 2 * time.Hour, otherOrg: true},
		{name: "unscoped request preserved", age: 2 * time.Hour, unscoped: true},
		{name: "malformed execution dir preserved", age: 2 * time.Hour, malformedExec: true, wantRemoved: true, wantExecRemove: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			org := "org_first"
			if test.otherOrg {
				org = "org_second"
			}
			attempt := AttemptWorkspace{Organization: org, Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
			issue := Issue{ID: "wi_example", Identifier: "prj_example#1", AttemptWorkspace: attempt}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if test.unrecorded {
				if err := backend.removeOwnershipRecord(info.Path); err != nil {
					t.Fatal(err)
				}
			} else if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
			if test.malformedExec {
				execDir = filepath.Join(backend.root, strings.TrimSuffix(attempt.Key(), "11111111111111111111111111111111")+"not-hex-execution")
			}
			retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-test.age))
			if test.readOnlyFiles {
				for _, base := range []string{info.Path, execDir} {
					roDir := filepath.Join(base, "ro-dir")
					zeroDir := filepath.Join(base, "zero-dir")
					if err := os.MkdirAll(roDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(zeroDir, 0o700); err != nil {
						t.Fatal(err)
					}
					file := filepath.Join(roDir, "locked.txt")
					if err := os.WriteFile(file, []byte("ro"), 0o400); err != nil {
						t.Fatal(err)
					}
					dmg := filepath.Join(roDir, ".detent-scratch.dmg")
					if err := os.WriteFile(dmg, []byte("dmg"), 0o400); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(roDir, 0o500); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(zeroDir, 0o000); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						_ = os.Chmod(roDir, 0o700)
						_ = os.Chmod(zeroDir, 0o700)
						_ = os.Chmod(file, 0o600)
						_ = os.Chmod(dmg, 0o600)
					})
				}
			}
			if test.dirtyCheckout {
				if err := os.WriteFile(filepath.Join(info.Path, "unpublished.txt"), []byte("wip"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.unpushedCommit {
				if err := os.WriteFile(filepath.Join(info.Path, "local.txt"), []byte("local commit"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, info.Path, "add", "local.txt")
				runGit(t, info.Path, "commit", "-m", "local unpushed commit")
			}
			if err := os.Chtimes(info.Path, now.Add(-test.age), now.Add(-test.age)); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(execDir, now.Add(-test.age), now.Add(-test.age)); err != nil {
				t.Fatal(err)
			}
			backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
				if test.liveCheckout && path == info.Path {
					return []int{4242}, nil
				}
				if test.liveExec && path == execDir {
					return []int{4243}, nil
				}
				if test.scanErrExec && path == execDir {
					return nil, errors.New("scan failed")
				}
				return nil, nil
			}
			request := RetentionRequest{Now: now}
			if test.completed {
				request.Completed = func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-test.age)}, nil
				}
			}
			if !test.unscoped {
				request.Organization = "org_first"
				request.Project = "prj_example"
			}
			if test.activeIssue {
				request.Active = []Issue{issue}
			}
			if test.activeForeign {
				request.Active = []Issue{{ProjectID: "prj_example", ID: "wi_example", Identifier: "prj_example#1", CleanupInUse: true}}
			}
			if test.activePath {
				request.ActivePaths = []string{info.Path}
			}
			if test.heldCheckout {
				release, err := backend.Use(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			if test.heldScratch {
				_, release, err := attempt.AcquireScratch(t.Context(), backend.root)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				if err := os.Chtimes(execDir, now.Add(-test.age), now.Add(-test.age)); err != nil {
					t.Fatal(err)
				}
			}
			if test.heldSession {
				release, err := HoldSession(t.Context(), info.Path)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			totals, err := backend.SweepRetention(t.Context(), request)
			if (err != nil) != test.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, test.wantErr)
			}
			_, wsErr := os.Stat(info.Path)
			if errors.Is(wsErr, fs.ErrNotExist) != test.wantRemoved {
				t.Fatalf("workspace removed=%v err=%v totals=%+v", !errors.Is(wsErr, fs.ErrNotExist), wsErr, totals)
			}
			_, execErr := os.Stat(execDir)
			if errors.Is(execErr, fs.ErrNotExist) != test.wantExecRemove {
				t.Fatalf("execution dir removed=%v err=%v totals=%+v", !errors.Is(execErr, fs.ErrNotExist), execErr, totals)
			}
			wantOwnership := 1
			if test.unrecorded {
				wantOwnership = 0
			}
			if test.wantRemoved && test.wantExecRemove && (totals.Workspaces.Count != 1 || totals.Ownership.Count != wantOwnership || totals.Attempts.Count != 1) {
				t.Fatalf("unexpected totals: %+v", totals)
			}
		})
	}
	t.Run("overlapping scratch leases exclude cleanup until last releases", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
		execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
		_, release1, err := attempt.AcquireScratch(t.Context(), backend.root)
		if err != nil {
			t.Fatal(err)
		}
		_, release2, err := attempt.AcquireScratch(t.Context(), backend.root)
		if err != nil {
			release1()
			t.Fatal(err)
		}
		if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			release2()
			release1()
			t.Fatal(err)
		}
		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		if _, err := backend.SweepRetention(t.Context(), req); err != nil {
			release2()
			release1()
			t.Fatal(err)
		}
		if _, err := os.Stat(execDir); err != nil {
			release2()
			release1()
			t.Fatalf("execDir removed while both leases held: %v", err)
		}
		release1()
		if _, err := backend.SweepRetention(t.Context(), req); err != nil {
			release2()
			t.Fatal(err)
		}
		if _, err := os.Stat(execDir); err != nil {
			release2()
			t.Fatalf("execDir removed while second lease still held: %v", err)
		}
		release2()
		totals, err := backend.SweepRetention(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(execDir); !errors.Is(err, fs.ErrNotExist) || totals.Attempts.Count != 1 {
			t.Fatalf("execDir not removed after last lease released: err=%v totals=%+v", err, totals)
		}
	})
	t.Run("busy candidate scans are bounded per sweep without starving later dirs", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		var scans int
		idleAttempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", maxAttemptRetentionScans+1)}
		idleExecDir := filepath.Join(backend.root, idleAttempt.Key()+"-execution")
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			scans++
			if path == idleExecDir {
				return nil, nil
			}
			return []int{4242}, nil
		}
		for i := range maxAttemptRetentionScans + 1 {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", i+1)}
			execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
			retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
			if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		if _, err := backend.SweepRetention(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if scans != maxAttemptRetentionScans {
			t.Fatalf("first sweep scans = %d, want %d", scans, maxAttemptRetentionScans)
		}
		if _, err := os.Stat(idleExecDir); err != nil {
			t.Fatalf("idle dir unexpectedly removed on first sweep: %v", err)
		}
		scans = 0
		totals, err := backend.SweepRetention(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if scans > maxAttemptRetentionScans {
			t.Fatalf("second sweep scans = %d, exceeds %d", scans, maxAttemptRetentionScans)
		}
		if _, err := os.Stat(idleExecDir); !errors.Is(err, fs.ErrNotExist) || totals.Attempts.Count != 1 {
			t.Fatalf("idle dir starved on second sweep: err=%v totals=%+v", err, totals)
		}
	})
	t.Run("busy checkouts do not starve execution-only dirs within scan budget", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		var scans int
		idleAttempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: "attempt_ffffffffffffffffffffffffffffffff"}
		idleExecDir := filepath.Join(backend.root, idleAttempt.Key()+"-execution")
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			scans++
			if path == idleExecDir {
				return nil, nil
			}
			return []int{4242}, nil
		}
		for i := range maxAttemptRetentionScans {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", i+1)}
			issue := Issue{ID: fmt.Sprintf("wi_%d", i), Identifier: fmt.Sprintf("prj_example#%d", i+1), AttemptWorkspace: attempt}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(info.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		retentionFixture(t, filepath.Join(idleExecDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
		if err := os.Chtimes(idleExecDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		totals, err := backend.SweepRetention(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if scans > maxAttemptRetentionScans {
			t.Fatalf("scans = %d, exceeds %d", scans, maxAttemptRetentionScans)
		}
		if _, err := os.Stat(idleExecDir); !errors.Is(err, fs.ErrNotExist) || totals.Attempts.Count != 1 {
			t.Fatalf("execution-only dir starved by busy checkouts: err=%v totals=%+v", err, totals)
		}
	})
	t.Run("busy execution-only dirs do not starve later idle checkout", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		var scans int
		idleAttempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", maxAttemptRetentionScans/2)}
		idleIssue := Issue{ID: "wi_idle", Identifier: "prj_example#999", AttemptWorkspace: idleAttempt}
		idleInfo, err := backend.Create(t.Context(), idleIssue)
		if err != nil {
			t.Fatal(err)
		}
		if err := backend.recordCleanupOwnership(t.Context(), idleInfo, idleIssue, true); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(idleInfo.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		idlePairedExec := filepath.Join(backend.root, idleAttempt.Key()+"-execution")
		retentionFixture(t, filepath.Join(idlePairedExec, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
		if err := os.Chtimes(idlePairedExec, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		for i := range maxAttemptRetentionScans/2 - 1 {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", i+1)}
			issue := Issue{ID: fmt.Sprintf("wi_%d", i), Identifier: fmt.Sprintf("prj_example#%d", i+1), AttemptWorkspace: attempt}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(info.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range maxAttemptRetentionScans/2 + 1 {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", 1000+i)}
			execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
			retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
			if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			scans++
			if path == idleInfo.Path || path == idlePairedExec {
				return nil, nil
			}
			return []int{4242}, nil
		}
		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		if _, err := backend.SweepRetention(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if scans > maxAttemptRetentionScans {
			t.Fatalf("first sweep scans = %d, exceeds %d", scans, maxAttemptRetentionScans)
		}
		scans = 0
		totals, err := backend.SweepRetention(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if scans > maxAttemptRetentionScans {
			t.Fatalf("second sweep scans = %d, exceeds %d", scans, maxAttemptRetentionScans)
		}
		if _, err := os.Stat(idleInfo.Path); !errors.Is(err, fs.ErrNotExist) || totals.Workspaces.Count != 1 {
			t.Fatalf("idle checkout starved by busy execution dirs: err=%v totals=%+v", err, totals)
		}
	})
	t.Run("deferred dirty checkout preserves sibling execution dir and bounds completion lookup", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		var completedBatchSize int
		for i := range maxAttemptRetentionScans/2 + 2 {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", i+1)}
			issue := Issue{ID: fmt.Sprintf("wi_%d", i), Identifier: fmt.Sprintf("prj_example#%d", i+1), AttemptWorkspace: attempt}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
				t.Fatal(err)
			}
			if i >= maxAttemptRetentionScans/2 {
				if err := os.WriteFile(filepath.Join(info.Path, "unpublished.txt"), []byte("wip"), 0o600); err != nil {
					t.Fatal(err)
				}
				execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
				retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
				if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(info.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		deferredAttempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", maxAttemptRetentionScans/2+1)}
		deferredExecDir := filepath.Join(backend.root, deferredAttempt.Key()+"-execution")
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			if strings.Contains(path, deferredAttempt.Key()) {
				return nil, nil
			}
			return []int{4242}, nil
		}
		req := RetentionRequest{
			Now:          now,
			Organization: "org_first",
			Project:      "prj_example",
			Completed: func(_ context.Context, issues []Issue) (map[string]time.Time, error) {
				completedBatchSize = len(issues)
				return map[string]time.Time{}, nil
			},
		}
		if _, err := backend.SweepRetention(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		if completedBatchSize != 0 {
			t.Fatalf("attempt retention unexpectedly called Completed with %d issues", completedBatchSize)
		}
		if _, err := os.Stat(deferredExecDir); err != nil {
			t.Fatalf("deferred dirty checkout lost sibling execution dir: %v", err)
		}
	})
	t.Run("session admission blocks while attempt cleanup is in flight", func(t *testing.T) {
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: "attempt_33333333333333333333333333333333"}
		issue := Issue{ID: "wi_sync", Identifier: "prj_example#333", AttemptWorkspace: attempt}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		if err := backend.recordCleanupOwnership(t.Context(), info, issue, true); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(info.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		inCleanup := make(chan struct{})
		proceed := make(chan struct{})
		sessionWaiting := make(chan struct{}, 1)
		targetPath := filepath.Clean(info.Path)
		openSessions.mu.Lock()
		openSessions.onWait = func(path string) {
			if path == targetPath {
				select {
				case sessionWaiting <- struct{}{}:
				default:
				}
			}
		}
		openSessions.mu.Unlock()
		t.Cleanup(func() {
			openSessions.mu.Lock()
			openSessions.onWait = nil
			openSessions.mu.Unlock()
			select {
			case <-proceed:
			default:
				close(proceed)
			}
		})
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			if path == info.Path {
				close(inCleanup)
				<-proceed
			}
			return nil, nil
		}
		sweepDone := make(chan error, 1)
		go func() {
			_, sweepErr := backend.SweepRetention(t.Context(), RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"})
			sweepDone <- sweepErr
		}()
		<-inCleanup
		type admissionResult struct {
			release func()
			statErr error
		}
		sessionAcquired := make(chan admissionResult, 1)
		go func() {
			rel, err := HoldSession(t.Context(), info.Path)
			if err != nil {
				sessionAcquired <- admissionResult{release: func() {}, statErr: err}
				return
			}
			_, statErr := os.Stat(info.Path)
			sessionAcquired <- admissionResult{release: rel, statErr: statErr}
		}()
		select {
		case <-sessionWaiting:
		case res := <-sessionAcquired:
			res.release()
			close(proceed)
			<-sweepDone
			t.Fatal("HoldSession returned while attempt cleanup was in flight")
		}
		select {
		case res := <-sessionAcquired:
			res.release()
			close(proceed)
			<-sweepDone
			t.Fatal("HoldSession returned while attempt cleanup was in flight")
		default:
		}
		close(proceed)
		res := <-sessionAcquired
		res.release()
		if err := <-sweepDone; err != nil {
			t.Fatal(err)
		}
		if !errors.Is(res.statErr, fs.ErrNotExist) {
			t.Fatalf("HoldSession unblocked before checkout removal completed: statErr=%v", res.statErr)
		}
	})
	t.Run("prunes stale git worktree registrations on sweep", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: "attempt_44444444444444444444444444444444"}
		issue := Issue{ID: "wi_prune", Identifier: "prj_example#444", AttemptWorkspace: attempt}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(info.Path); err != nil {
			t.Fatal(err)
		}
		before := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain")
		if !strings.Contains(before, filepath.Base(info.Path)) {
			t.Fatalf("expected stale worktree before sweep: %s", before)
		}
		if _, err := backend.SweepRetention(t.Context(), RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}); err != nil {
			t.Fatal(err)
		}
		after := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain")
		if strings.Contains(after, filepath.Base(info.Path)) {
			t.Fatalf("stale worktree was not pruned by SweepRetention: %s", after)
		}
	})
	t.Run("attempt-scoped landing worktrees and orphan dirs", func(t *testing.T) {
		t.Parallel()
		for _, test := range []struct {
			name        string
			kind        string
			age         time.Duration
			activeIssue bool
			activePath  bool
			liveProcess bool
			otherOrg    bool
			unscoped    bool
			wantRemoved bool
		}{
			{name: "abandoned staging landing worktree removed", kind: "staging", age: 2 * time.Hour, wantRemoved: true},
			{name: "abandoned audit landing worktree removed", kind: "audit", age: 2 * time.Hour, wantRemoved: true},
			{name: "abandoned detached landing worktree removed", kind: "detached", age: 2 * time.Hour, wantRemoved: true},
			{name: "abandoned orphan staging landing dir removed", kind: "orphan", age: 2 * time.Hour, wantRemoved: true},
			{name: "orphan dir belonging to foreign git repo preserved", kind: "foreign-repo", age: 2 * time.Hour},
			{name: "orphan dir belonging to foreign bare git repo preserved", kind: "foreign-bare", age: 2 * time.Hour},
			{name: "orphan dir belonging to foreign git worktree preserved", kind: "foreign-worktree", age: 2 * time.Hour},
			{name: "recent staging landing worktree preserved", kind: "staging", age: 30 * time.Minute},
			{name: "active attempt issue preserves staging landing worktree", kind: "staging", age: 2 * time.Hour, activeIssue: true},
			{name: "active attempt path preserves audit landing worktree", kind: "audit", age: 2 * time.Hour, activePath: true},
			{name: "live process preserves staging landing worktree and permissions", kind: "staging", age: 2 * time.Hour, liveProcess: true},
			{name: "other organization staging landing worktree preserved", kind: "staging", age: 2 * time.Hour, otherOrg: true},
			{name: "unscoped request preserves staging landing worktree", kind: "staging", age: 2 * time.Hour, unscoped: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				org := "org_first"
				if test.otherOrg {
					org = "org_second"
				}
				attempt := AttemptWorkspace{Organization: org, Project: "prj_example", Attempt: "attempt_55555555555555555555555555555555"}
				issue := Issue{ProjectID: "prj_example", ID: "wi_land", Identifier: "prj_example#55", AttemptWorkspace: attempt}
				key := workspaceIssueKey(issue)
				var path string
				switch test.kind {
				case "staging":
					path = filepath.Join(backend.root, "landing-"+key)
				case "audit":
					path = filepath.Join(backend.root, "landing-audit-"+key)
				case "detached":
					head := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "HEAD"))
					path = filepath.Join(backend.root, ".detent", "landing", head, key)
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
				case "orphan", "foreign-repo", "foreign-bare", "foreign-worktree":
					path = filepath.Join(backend.root, "landing-"+key)
				default:
					t.Fatalf("unknown kind %q", test.kind)
				}
				switch test.kind {
				case "orphan":
					retentionFixture(t, filepath.Join(path, "residual.txt"), now.Add(-test.age))
				case "foreign-repo":
					if err := os.MkdirAll(path, 0o700); err != nil {
						t.Fatal(err)
					}
					runGit(t, path, "init")
					retentionFixture(t, filepath.Join(path, "foreign.txt"), now.Add(-test.age))
				case "foreign-bare":
					if err := os.MkdirAll(path, 0o700); err != nil {
						t.Fatal(err)
					}
					runGit(t, path, "init", "--bare")
				case "foreign-worktree":
					foreignSource := initSourceRepo(t)
					runGit(t, foreignSource, "worktree", "add", "--detach", path, "HEAD")
				default:
					runGit(t, backend.sourceRoot, "worktree", "add", "--detach", path, "HEAD")
				}
				var roDir, roFile string
				if test.liveProcess {
					roDir = filepath.Join(path, "ro-dir")
					roFile = filepath.Join(roDir, "locked.txt")
					if err := os.MkdirAll(roDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(roFile, []byte("keep"), 0o400); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(roDir, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						_ = os.Chmod(roDir, 0o700)
						_ = os.Chmod(roFile, 0o600)
					})
				}
				if err := os.Chtimes(path, now.Add(-test.age), now.Add(-test.age)); err != nil {
					t.Fatal(err)
				}
				backend.scanWorkspacePaths = func(_ context.Context, scanned string) ([]int, error) {
					if test.liveProcess && scanned == path {
						return []int{4242}, nil
					}
					return nil, nil
				}
				request := RetentionRequest{Now: now}
				if !test.unscoped {
					request.Organization = "org_first"
					request.Project = "prj_example"
				}
				if test.activeIssue {
					request.Active = []Issue{issue}
				}
				if test.activePath {
					request.ActivePaths = []string{path}
				}
				totals, err := backend.SweepRetention(t.Context(), request)
				if err != nil {
					t.Fatalf("SweepRetention() error = %v", err)
				}
				_, statErr := os.Stat(path)
				if errors.Is(statErr, fs.ErrNotExist) != test.wantRemoved {
					t.Fatalf("removed=%v statErr=%v wantRemoved=%v totals=%+v", errors.Is(statErr, fs.ErrNotExist), statErr, test.wantRemoved, totals)
				}
				if test.liveProcess {
					dirInfo, err := os.Stat(roDir)
					if err != nil {
						t.Fatalf("stat roDir: %v", err)
					}
					if perm := dirInfo.Mode().Perm(); perm != 0o500 {
						t.Fatalf("live worktree dir permissions mutated before process check: got %o, want 500", perm)
					}
					fileInfo, err := os.Stat(roFile)
					if err != nil {
						t.Fatalf("stat roFile: %v", err)
					}
					if perm := fileInfo.Mode().Perm(); perm != 0o400 {
						t.Fatalf("live worktree file permissions mutated before process check: got %o, want 400", perm)
					}
				}
				wantCount := 0
				if test.wantRemoved {
					wantCount = 1
				}
				if totals.Landing.Count != wantCount {
					t.Fatalf("totals.Landing.Count = %d, want %d", totals.Landing.Count, wantCount)
				}
			})
		}
	})
	t.Run("landing sweep bounds work per batch and advances cursor", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		var paths []string
		for i := range 2 {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: fmt.Sprintf("attempt_%032x", 6000+i)}
			issue := Issue{ProjectID: "prj_example", ID: fmt.Sprintf("wi_batch_%d", i), Identifier: fmt.Sprintf("prj_example#%d", 600+i), AttemptWorkspace: attempt}
			path := filepath.Join(backend.root, "landing-"+workspaceIssueKey(issue))
			runGit(t, backend.sourceRoot, "worktree", "add", "--detach", path, "HEAD")
			if err := os.Chtimes(path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, path)
		}
		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		totals1, err := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), req)
		if err != nil {
			t.Fatal(err)
		}
		if totals1.Landing.Count != 1 {
			t.Fatalf("first sweep Landing.Count = %d, want 1", totals1.Landing.Count)
		}
		totals2, err := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), req)
		if err != nil {
			t.Fatal(err)
		}
		if totals2.Landing.Count != 1 {
			t.Fatalf("second sweep Landing.Count = %d, want 1", totals2.Landing.Count)
		}
		for _, path := range paths {
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("landing worktree %s remained after two bounded sweeps: %v", path, err)
			}
		}
	})
}
func TestExecutionScratchSharesBoundaryAcrossProjects(t *testing.T) {
	if os.Geteuid() < 0 {
		t.Skip("runner scratch ownership requires Unix")
	}
	temporary, home := t.TempDir(), privateTempDir(t)
	t.Setenv("TMPDIR", temporary)
	t.Setenv("HOME", home)
	legacy := workerScratchBase() + "-execution"
	if err := os.Mkdir(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if existing, err := ExistingExecutionScratchRoot(); err != nil || existing != "" {
		t.Fatalf("scratch discovery used a temporary directory or created state: %q, %v", existing, err)
	}
	root, err := PrepareExecutionScratchRoot()
	if err != nil {
		t.Fatal(err)
	}
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil || !pathWithin(canonicalHome, root) {
		t.Fatalf("scratch is outside the runner home: %q, %v", root, err)
	}
	if existing, err := ExistingExecutionScratchRoot(); err != nil || existing != root {
		t.Fatalf("scratch could not reopen its verified root: %q, %v", existing, err)
	}
	for _, project := range []string{"prj_first", "prj_second"} {
		attempt := AttemptWorkspace{Organization: "org_example", Project: project, Attempt: "attempt_11111111111111111111111111111111"}
		scratch, release, err := attempt.AcquireScratch(t.Context(), root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		parent := filepath.Dir(scratch)
		if parent != filepath.Join(root, attempt.Key()+"-execution") {
			t.Fatalf("scratch escaped its project scope: %q", scratch)
		}
		if err := CleanupOwnedPath(t.Context(), root, scratch); err != nil {
			t.Fatal(err)
		}
		if err := attempt.RemoveEmptyExecutionScratch(root); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(parent); err != nil {
			t.Fatalf("cleanup touched a leased parent: %v", err)
		}
		release()
		if err := attempt.RemoveEmptyExecutionScratch(root); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(parent); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("empty execution scratch remained: %v", err)
		}
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("cleanup touched the runner scratch boundary: %v", err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ExistingExecutionScratchRoot(); err == nil {
		t.Fatal("reopened execution scratch without private permissions")
	}
}

func TestIndependentFilesystemKeyOmitted(t *testing.T) {
	backend, err := NewFilesystem(FilesystemOptions{Root: t.TempDir(), OutputRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	issue := Issue{ID: "wi_example", Identifier: "prj_example#1"}
	legacy, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backend.outputRoot, legacy.Key, "legacy-only"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	issue.AttemptWorkspace = AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
	current, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range []Info{{}, {Path: current.Path}, current} {
		evidence, err := backend.ArtifactEvidence(t.Context(), info, issue)
		if err != nil {
			t.Fatal(err)
		}
		if evidence.Files != 0 {
			t.Errorf("current attempt reports %d legacy files with info key %q", evidence.Files, info.Key)
		}
	}
	issue.AttemptWorkspace = AttemptWorkspace{}
	for _, info := range []Info{{Key: current.Key}, {Path: current.Path}, current} {
		if _, err := backend.ArtifactEvidence(t.Context(), info, issue); !errors.Is(err, ErrMissingWorkspace) {
			t.Fatalf("unscoped request accepted a private checkout: %v", err)
		}
	}
	if _, err := backend.CleanupIssue(t.Context(), Issue{Identifier: current.Key}); !errors.Is(err, ErrMissingWorkspace) {
		t.Fatalf("raw private key authorized cleanup: %v", err)
	}
	if _, err := os.Stat(current.Path); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionRetireOwnedWorktreeAfterGitFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	source := initSourceRepo(t)
	root := filepath.Join(t.TempDir(), "workspaces")
	newBackend := func(logBuf *bytes.Buffer) *LocalGit {
		logger := slog.New(slog.NewTextHandler(logBuf, nil))
		backend, err := NewLocalGit(LocalGitOptions{Root: root, SourceRoot: source, AutoBranch: true, Logger: logger})
		if err != nil {
			t.Fatal(err)
		}
		backend.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		return backend
	}

	var setupLogs bytes.Buffer
	backend := newBackend(&setupLogs)
	t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

	job1 := Issue{ID: "wi_2296_a", Identifier: "repo#2296-a"}
	info1, err := backend.Create(t.Context(), job1)
	if err != nil {
		t.Fatal(err)
	}
	scratch1, err := PrepareWorkerScratch(t.Context(), info1.Path)
	if err != nil {
		t.Fatal(err)
	}
	retentionFixture(t, filepath.Join(scratch1, "job1.tmp"), now.Add(-2*time.Hour))
	if err := os.Chtimes(scratch1, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	job2 := Issue{ID: "wi_2296_b", Identifier: "repo#2296-b"}
	info2, err := backend.Create(t.Context(), job2)
	if err != nil {
		t.Fatal(err)
	}
	scratch2, err := PrepareWorkerScratch(t.Context(), info2.Path)
	if err != nil {
		t.Fatal(err)
	}
	retentionFixture(t, filepath.Join(scratch2, "job2.tmp"), now.Add(-2*time.Hour))
	if err := os.Chtimes(scratch2, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	foreignPath := filepath.Join(backend.root, "operator-checkout")
	runGit(t, source, "worktree", "add", "-b", "operator/manual", foreignPath, "HEAD")
	retentionFixture(t, filepath.Join(foreignPath, "operator.txt"), now)

	rec1, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
	if err != nil {
		t.Fatal(err)
	}
	rec2, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info2.Path))
	if err != nil {
		t.Fatal(err)
	}
	if rec1.CheckoutIdentity == "" || rec1.WorktreeGitDir == "" || rec1.RegistrationIdentity == "" {
		t.Fatalf("job1 ownership record missing identity proof: %+v", rec1)
	}
	if rec2.CheckoutIdentity == "" || rec2.WorktreeGitDir == "" || rec2.RegistrationIdentity == "" {
		t.Fatalf("job2 ownership record missing identity proof: %+v", rec2)
	}
	if rec1.CheckoutIdentity == rec2.CheckoutIdentity || rec1.RegistrationIdentity == rec2.RegistrationIdentity {
		t.Fatalf("distinct jobs share identity: rec1=%+v rec2=%+v", rec1, rec2)
	}

	runGit(t, source, "worktree", "lock", info1.Path)
	gitdirFile := filepath.Join(rec1.WorktreeGitDir, "gitdir")
	originalGitdir, err := os.ReadFile(gitdirFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitdirFile, []byte(filepath.Join(foreignPath, ".git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	completedCalls := 0
	completedLookup := func(_ context.Context, issues []Issue) (map[string]time.Time, error) {
		completedCalls++
		result := make(map[string]time.Time, len(issues))
		for _, issue := range issues {
			result[issue.ID] = now.Add(-2 * time.Hour)
		}
		return result, nil
	}

	var pass1Logs bytes.Buffer
	restarted := newBackend(&pass1Logs)
	totals1, err := restarted.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{
		Now:       now,
		Completed: completedLookup,
	})
	if err == nil {
		t.Fatal("expected failure on pass 1 when git worktree remove fails and registration gitdir mismatches")
	}
	if totals1.Workspaces.Count != 0 || totals1.Attempts.Count != 0 {
		t.Fatalf("pass 1 unexpectedly removed work: %+v", totals1)
	}
	if !strings.Contains(pass1Logs.String(), "git worktree remove failed") {
		t.Fatalf("pass 1 logs did not record git worktree remove failure: %s", pass1Logs.String())
	}
	if _, err := os.Stat(info1.Path); err != nil {
		t.Fatalf("job1 should remain after unremovable pass 1: %v", err)
	}
	if _, err := os.Stat(info2.Path); err != nil {
		t.Fatalf("job2 should wait due to batch=1 bound: %v", err)
	}
	rec1AfterFail, err := restarted.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
	if err != nil {
		t.Fatal(err)
	}
	if rec1AfterFail.FailureCount != 1 || !rec1AfterFail.NextRetryAt.Equal(now.Add(retentionFailureBaseBackoff)) {
		t.Fatalf("job1 failure backoff not recorded: %+v", rec1AfterFail)
	}

	totals2, err := restarted.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{
		Now:       now.Add(time.Minute),
		Completed: completedLookup,
	})
	if err != nil {
		t.Fatalf("pass 2 error = %v", err)
	}
	if totals2.Workspaces.Count != 1 || totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
		t.Fatalf("pass 2 totals = %+v, want job2 workspace+tmp+ownership reclaimed", totals2)
	}
	if _, err := os.Stat(info2.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("job2 checkout still exists: %v", err)
	}
	if _, err := os.Stat(WorkerScratchRoot(info2.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("job2 job tmp still exists: %v", err)
	}

	callsBeforePass3 := completedCalls
	totals3, err := restarted.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{
		Now:       now.Add(2 * time.Minute),
		Completed: completedLookup,
	})
	if err != nil {
		t.Fatalf("pass 3 error = %v", err)
	}
	if completedCalls != callsBeforePass3 || totals3.Workspaces.Count != 0 || totals3.Attempts.Count != 1 || totals3.Attempts.Bytes == 0 {
		t.Fatalf("unremovable job1 pass 3 mismatch: calls %d->%d totals=%+v", callsBeforePass3, completedCalls, totals3)
	}

	if err := os.WriteFile(gitdirFile, originalGitdir, 0o600); err != nil {
		t.Fatal(err)
	}
	var pass4Logs bytes.Buffer
	afterRestart := newBackend(&pass4Logs)
	totals4, err := afterRestart.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{
		Now:       now.Add(6 * time.Minute),
		Completed: completedLookup,
	})
	if err != nil {
		t.Fatalf("pass 4 after restart error = %v", err)
	}
	if totals4.Workspaces.Count != 1 || totals4.Workspaces.Bytes == 0 || totals4.Attempts.Count != 1 || totals4.Ownership.Count != 1 {
		t.Fatalf("pass 4 totals = %+v, want job1 workspace+tmp+ownership reclaimed", totals4)
	}
	if !strings.Contains(pass4Logs.String(), "git worktree remove failed") || !strings.Contains(pass4Logs.String(), "retired owned worktree after git removal failure") {
		t.Fatalf("pass 4 logs missing failure then reclamation entries: %s", pass4Logs.String())
	}
	if _, err := os.Stat(info1.Path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("job1 checkout still exists after retirement: %v", err)
	}
	if _, err := os.Stat(WorkerScratchRoot(info1.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("job1 job tmp still exists after retirement: %v", err)
	}
	if _, err := os.Stat(rec1.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("job1 git registration still exists after retirement: %v", err)
	}
	if _, err := os.Stat(filepath.Join(foreignPath, "operator.txt")); err != nil {
		t.Fatalf("foreign checkout was damaged: %v", err)
	}
	worktrees := runGit(t, source, "worktree", "list", "--porcelain")
	if strings.Contains(worktrees, info1.Path) || strings.Contains(worktrees, info2.Path) {
		t.Fatalf("retired worktrees still registered:\n%s", worktrees)
	}
	if !strings.Contains(worktrees, foreignPath) {
		t.Fatalf("foreign worktree registration was removed:\n%s", worktrees)
	}
}

func TestRetentionOwnedWorktreeIdentityGuards(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name              string
		scratchAge        time.Duration
		mutate            func(t *testing.T, backend *LocalGit, info Info, rec cleanupOwnershipRecord)
		wantRemoved       bool
		wantScratchRemain bool
		wantErr           bool
	}{
		{
			name:       "corrupt git file on owned checkout retires cleanly",
			scratchAge: 2 * time.Hour,
			mutate: func(t *testing.T, backend *LocalGit, info Info, _ cleanupOwnershipRecord) {
				if err := os.WriteFile(filepath.Join(info.Path, ".git"), []byte("corrupt\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantRemoved: true,
		},
		{
			name:       "recent unregistered attempt scratch is preserved when checkout retires",
			scratchAge: 15 * time.Minute,
			mutate: func(t *testing.T, backend *LocalGit, info Info, _ cleanupOwnershipRecord) {
				runGit(t, backend.sourceRoot, "worktree", "lock", info.Path)
			},
			wantRemoved:       true,
			wantScratchRemain: true,
		},
		{
			name:       "foreign checkout replacing owned path is preserved",
			scratchAge: 2 * time.Hour,
			mutate: func(t *testing.T, backend *LocalGit, info Info, _ cleanupOwnershipRecord) {
				runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
				runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/replacement", info.Path, "HEAD")
			},
			wantErr: true,
		},
		{
			name:       "legacy record without identity refuses fallback after git 128",
			scratchAge: 2 * time.Hour,
			mutate: func(t *testing.T, backend *LocalGit, info Info, rec cleanupOwnershipRecord) {
				runGit(t, backend.sourceRoot, "worktree", "lock", info.Path)
				rec.CheckoutIdentity = ""
				rec.WorktreeGitDir = ""
				rec.RegistrationIdentity = ""
				if err := backend.writeOwnershipRecord(rec); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name:       "replaced registration identity is preserved",
			scratchAge: 2 * time.Hour,
			mutate: func(t *testing.T, backend *LocalGit, info Info, rec cleanupOwnershipRecord) {
				runGit(t, backend.sourceRoot, "worktree", "lock", info.Path)
				rec.RegistrationIdentity = "unix:0:0"
				if err := backend.writeOwnershipRecord(rec); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })
			issue := Issue{ID: "wi_guard", Identifier: "repo#guard"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			scratch, err := PrepareWorkerScratch(t.Context(), info.Path)
			if err != nil {
				t.Fatal(err)
			}
			scratchTime := now.Add(-tc.scratchAge)
			retentionFixture(t, filepath.Join(scratch, "tmp.txt"), scratchTime)
			if err := os.Chtimes(scratch, scratchTime, scratchTime); err != nil {
				t.Fatal(err)
			}
			rec, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(t, backend, info, rec)

			totals, err := backend.SweepRetention(t.Context(), RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("SweepRetention() error = %v, wantErr=%v totals=%+v", err, tc.wantErr, totals)
			}
			_, statErr := os.Stat(info.Path)
			if errors.Is(statErr, fs.ErrNotExist) != tc.wantRemoved {
				t.Fatalf("checkout exists=%v, wantRemoved=%v", statErr == nil, tc.wantRemoved)
			}
			if tc.wantRemoved {
				if _, err := os.Stat(rec.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("registration still exists: %v", err)
				}
				_, scratchErr := os.Stat(WorkerScratchRoot(info.Path))
				if tc.wantScratchRemain {
					if scratchErr != nil {
						t.Fatalf("recent job tmp was removed: %v", scratchErr)
					}
					if totals.Workspaces.Count != 1 || totals.Attempts.Count != 0 || totals.Ownership.Count != 1 {
						t.Fatalf("totals = %+v", totals)
					}
				} else {
					if !errors.Is(scratchErr, fs.ErrNotExist) {
						t.Fatalf("job tmp still exists: %v", scratchErr)
					}
					if totals.Workspaces.Count != 1 || totals.Attempts.Count != 1 || totals.Ownership.Count != 1 {
						t.Fatalf("totals = %+v", totals)
					}
				}
			}
		})
	}
}

func TestSweepProjectCheckoutsSharesSourceCommonDirLockWithWorkspace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin, err := filepath.EvalSymlinks(initSourceRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := filepath.Join(base, "workspaces")
	cloneDir := filepath.Join(workspaceRoot, "prj_lock_shared")
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitAt(t.Context(), workspaceRoot, "clone", "-q", origin, cloneDir); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitAt(t.Context(), cloneDir, "remote", "set-url", "origin", "https://github.com/example-org/example-project.git"); err != nil {
		t.Fatal(err)
	}
	if err := WriteCheckoutIdentity(t.Context(), cloneDir, cloneDir, "prj_lock_shared", "example-org/example-project"); err != nil {
		t.Fatalf("WriteCheckoutIdentity() error = %v", err)
	}

	commonDir, release, err := AcquireSourceCommonDirLock(t.Context(), cloneDir)
	if err != nil {
		t.Fatalf("AcquireSourceCommonDirLock() error = %v", err)
	}
	released := false
	unlock := func() {
		if !released {
			released = true
			release()
		}
	}
	t.Cleanup(unlock)

	lock := sourceOperationLockFor(commonDir)
	type sweepResult struct {
		totals RetentionTotals
		err    error
	}
	done := make(chan sweepResult, 1)
	go func() {
		noProcs := ProcessSource(func(context.Context, string) ([]int, error) { return nil, nil })
		totals, sweepErr := SweepProjectCheckouts(WithProcessSource(t.Context(), noProcs), RetentionRequest{
			ProjectCheckouts: &ProjectCheckoutRetention{
				WorkspaceRoot: workspaceRoot,
			},
		}, nil)
		done <- sweepResult{totals: totals, err: sweepErr}
	}()

	testenv.WaitUntil(t, t.Context(), func() error {
		if lock.Waiters() == 0 {
			return errors.New("waiting for SweepProjectCheckouts to block on workspace AcquireSourceCommonDirLock")
		}
		return nil
	})

	unlock()
	res := <-done
	if res.err != nil {
		t.Fatalf("SweepProjectCheckouts() error = %v", res.err)
	}
	if res.totals.Clones.Count != 1 {
		t.Fatalf("SweepProjectCheckouts() clones = %d, want 1", res.totals.Clones.Count)
	}
}
