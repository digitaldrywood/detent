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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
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
		{name: "unowned staging", age: 2 * time.Hour},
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
			if test.name == "unowned staging" {
				path = filepath.Join(backend.root, "landing-manual")
			}
			if test.name == "unregistered" {
				retentionFixture(t, filepath.Join(path, "keep"), time.Now())
			} else {
				runGit(t, backend.sourceRoot, "worktree", "add", "--detach", path, head)
				if test.name != "unowned staging" {
					if err := backend.recordLandingOwnership(t.Context(), path); err != nil {
						t.Fatalf("recordLandingOwnership() error = %v", err)
					}
				}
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
				if !location.external {
					info, err := backend.Create(t.Context(), Issue{ID: "wi_attempt_legacy", Identifier: "repo#9001"})
					if err != nil {
						t.Fatal(err)
					}
					workspacePath = info.Path
				}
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
		unpublished               bool
		remove                    bool
	}{
		{name: "expired published", age: 2 * time.Hour, remove: true}, {name: "boundary", age: time.Hour, remove: true},
		{name: "expired unpublished preserved", age: 2 * time.Hour, unpublished: true},
		{name: "recent", age: 30 * time.Minute}, {name: "active", age: 2 * time.Hour, active: true},
		{name: "live", age: 2 * time.Hour, live: true}, {name: "lookup failure", age: 2 * time.Hour, lookupError: true},
		{name: "expired completion removes Code and landing", age: 2 * time.Hour, landing: true, remove: true},
		{name: "active issue protects landing", age: 2 * time.Hour, landing: true, active: true},
		{name: "active native alias protects work", age: 2 * time.Hour, active: true, alias: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := retentionBackend(t)
			if !test.landing {
				attachBareOrigin(t, backend.sourceRoot)
			}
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
			if test.unpublished {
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
				if _, err := backend.CleanupIssue(t.Context(), issue); !errors.Is(err, ErrWorkspacePreserved) {
					t.Fatalf("baseline cleanup=%v", err)
				}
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
			if test.unpublished {
				if !errors.Is(err, ErrWorkspacePreserved) {
					t.Fatalf("sweep error=%v, want ErrWorkspacePreserved", err)
				}
			} else if (err != nil) != test.lookupError {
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
				runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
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
			if artifact == "workspace/.detent/worker-tmp" {
				info, err := backend.Create(t.Context(), Issue{ID: "wi_redirect_artifact", Identifier: "repo#9002"})
				if err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(info.Path, filepath.FromSlash(workerScratchRelativePath))
			}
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
		name          string
		foreign       bool
		checkout      bool
		age           time.Duration
		wantErr       bool
		wantPreserved bool
	}{
		{name: "expired replacement residue preserved", age: 8 * 24 * time.Hour, wantErr: true, wantPreserved: true},
		{name: "recent residue", age: 30 * time.Minute},
		{name: "foreign git workspace", foreign: true, age: 8 * 24 * time.Hour, wantErr: true},
		{name: "checkout files remain", checkout: true, age: 8 * 24 * time.Hour, wantErr: true, wantPreserved: true},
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
			residuePath := filepath.Join(info.Path, ".detent", "tmp", "residue.tmp")
			retentionFixture(t, residuePath, now)
			wantBytes, err := os.ReadFile(residuePath)
			if err != nil {
				t.Fatal(err)
			}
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
				t.Fatalf("sweep error=%v wantErr=%v", err, test.wantErr)
			}
			if test.wantPreserved && !errors.Is(err, ErrWorkspacePreserved) {
				t.Fatalf("sweep error=%v, want ErrWorkspacePreserved", err)
			}
			gotBytes, readErr := os.ReadFile(residuePath)
			if readErr != nil || !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("replacement residue lost or changed: content=%q err=%v total=%+v", string(gotBytes), readErr, total)
			}
			if total.Workspaces.Count != 0 || total.Ownership.Count != 0 {
				t.Fatalf("unexpected removal totals=%+v", total)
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
		{name: "dirty open attempt preserved", age: time.Second, dirtyCheckout: true, wantErr: true},
		{name: "unpushed open attempt preserved", age: time.Second, unpushedCommit: true, wantErr: true},
		{name: "dirty terminal attempt preserved", age: time.Second, dirtyCheckout: true, completed: true, wantErr: true},
		{name: "read-only files in attempt and execution dir removed", age: time.Second, readOnlyFiles: true, wantRemoved: true, wantExecRemove: true},
		{name: "unrecorded attempt preserved without ownership record", age: time.Second, unrecorded: true, wantErr: true},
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
				for _, base := range []string{filepath.Join(info.Path, filepath.FromSlash(workerScratchRelativePath)), execDir} {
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
			wantAttempts := 1
			if test.readOnlyFiles {
				wantAttempts = 3
			}
			if test.wantRemoved && test.wantExecRemove && (totals.Workspaces.Count != 1 || totals.Ownership.Count != wantOwnership || totals.Attempts.Count != wantAttempts) {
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
		attachBareOrigin(t, backend.sourceRoot)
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
					if err := backend.recordLandingOwnership(t.Context(), path); err != nil {
						t.Fatalf("recordLandingOwnership() error = %v", err)
					}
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
			if err := backend.recordLandingOwnership(t.Context(), path); err != nil {
				t.Fatalf("recordLandingOwnership() error = %v", err)
			}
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

func assertGitFailurePrecedesReclamation(t *testing.T, logText string) {
	t.Helper()
	var failLine, reclaimLine int
	failLine, reclaimLine = -1, -1
	for idx, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "git worktree remove failed during retention") && strings.Contains(line, "exit status 128") {
			if failLine == -1 {
				failLine = idx
			}
		}
		if strings.Contains(line, "retired owned worktree after git removal failure") {
			if reclaimLine == -1 {
				reclaimLine = idx
			}
		}
	}
	if failLine == -1 {
		t.Fatalf("expected retention log with real git exit status 128, got:\n%s", logText)
	}
	if reclaimLine == -1 {
		t.Fatalf("expected actual reclamation log, got:\n%s", logText)
	}
	if failLine >= reclaimLine {
		t.Fatalf("expected git failure log (line %d) to precede reclamation log (line %d):\n%s", failLine, reclaimLine, logText)
	}
}

func breakWorktreeAdminHead(t *testing.T, worktreeGitDir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(worktreeGitDir, "HEAD")); err != nil {
		t.Fatalf("remove worktree admin HEAD: %v", err)
	}
}

func TestRetentionRetiresOwnedWorktreeAfterGitRemovalFailure(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)

	t.Run("reproduces git worktree remove exit 128 and retires after restart", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		const (
			publishedTmpInput        = "published tmp input\n"
			publishedWorkerTmpInput  = "published worker-tmp input\n"
			publishedAttemptOldInput = "published attempt-old input\n"
			editedTmpInput           = "unpublished tmp edit\n"
			editedWorkerTmpInput     = "unpublished worker-tmp edit\n"
			editedAttemptOldInput    = "unpublished attempt-old edit\n"
		)
		trackedDetentFiles := map[string]string{
			filepath.Join(".detent", "notes.md"):                               "published human note\n",
			filepath.Join(".detent", "tmp", "input.txt"):                       publishedTmpInput,
			filepath.Join(".detent", "worker-tmp", "input.txt"):                publishedWorkerTmpInput,
			filepath.Join(".detent", "worker-tmp", "attempt-old", "input.txt"): publishedAttemptOldInput,
		}
		for rel, content := range trackedDetentFiles {
			full := filepath.Join(backend.sourceRoot, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		runGit(t, backend.sourceRoot, "add", "-f", ".detent/notes.md", ".detent/tmp/input.txt", ".detent/worker-tmp/input.txt", ".detent/worker-tmp/attempt-old/input.txt")
		runGit(t, backend.sourceRoot, "commit", "-m", "add published detent files")
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		issue := Issue{ID: "wi_sub_1", Identifier: "repo#101"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(info.Path, ".detent", "notes.md")); err != nil {
			t.Fatalf("published .detent/notes.md missing from checkout: %v", err)
		}
		checkoutTmpInput := filepath.Join(info.Path, ".detent", "tmp", "input.txt")
		checkoutWorkerTmpInput := filepath.Join(info.Path, ".detent", "worker-tmp", "input.txt")
		checkoutAttemptOldInput := filepath.Join(info.Path, ".detent", "worker-tmp", "attempt-old", "input.txt")
		checkoutWorkerTmpScratch := filepath.Join(info.Path, ".detent", "worker-tmp", "scratch.txt")
		retentionFixture(t, filepath.Join(info.Path, ".detent", "tmp", "scratch.txt"), now.Add(-2*time.Hour))
		retentionFixture(t, checkoutWorkerTmpScratch, now.Add(-2*time.Hour))
		record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
		if err != nil {
			t.Fatalf("readOwnershipRecord() error = %v", err)
		}
		if record.WorktreeGitDir == "" {
			t.Fatalf("expected WorktreeGitDir recorded by Create, got %+v", record)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("recorded WorktreeGitDir missing: %v", err)
		}

		scratchPath, err := PrepareWorkerScratch(t.Context(), info.Path)
		if err != nil {
			t.Fatalf("PrepareWorkerScratch() error = %v", err)
		}
		retentionFixture(t, filepath.Join(scratchPath, "job.tmp"), now.Add(-2*time.Hour))
		breakWorktreeAdminHead(t, record.WorktreeGitDir)

		staleIssue := Issue{ID: "wi_sub_stale", Identifier: "repo#102"}
		staleInfo, err := backend.Create(t.Context(), staleIssue)
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, backend.sourceRoot, "worktree", "remove", "--force", staleInfo.Path)
		staleNotePath := filepath.Join(staleInfo.Path, ".detent", "notes.md")
		const staleNoteContent = "unpublished replacement note\n"
		if err := os.MkdirAll(filepath.Dir(staleNotePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staleNotePath, []byte(staleNoteContent), 0o600); err != nil {
			t.Fatal(err)
		}

		staleTmpIssue := Issue{ID: "wi_sub_stale_tmp", Identifier: "repo#103"}
		staleTmpInfo, err := backend.Create(t.Context(), staleTmpIssue)
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, backend.sourceRoot, "worktree", "remove", "--force", staleTmpInfo.Path)
		staleTmpKeepPath := filepath.Join(staleTmpInfo.Path, ".detent", "tmp", "keep.txt")
		const staleTmpKeepContent = "operator replacement file under .detent/tmp\n"
		if err := os.MkdirAll(filepath.Dir(staleTmpKeepPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staleTmpKeepPath, []byte(staleTmpKeepContent), 0o600); err != nil {
			t.Fatal(err)
		}

		operatorPath := filepath.Join(backend.root, "operator-manual")
		runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/manual", operatorPath, "HEAD")
		foreignPath := filepath.Join(backend.root, "foreign-repo")
		if err := os.MkdirAll(foreignPath, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(t, foreignPath, "init")
		retentionFixture(t, filepath.Join(foreignPath, "keep.txt"), now.Add(-2*time.Hour))

		newRestarted := func() (*LocalGit, *bytes.Buffer) {
			var buf bytes.Buffer
			instance, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
				Logger:     slog.New(slog.NewTextHandler(&buf, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			instance.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			return instance, &buf
		}

		request := RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{
					issue.ID:         now.Add(-2 * time.Hour),
					staleIssue.ID:    now.Add(-2 * time.Hour),
					staleTmpIssue.ID: now.Add(-2 * time.Hour),
				}, nil
			},
			ScratchState: func(context.Context, string) (bool, bool, error) { return true, true, nil },
		}

		if err := os.WriteFile(checkoutTmpInput, []byte(editedTmpInput), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(checkoutWorkerTmpInput, []byte(editedWorkerTmpInput), 0o600); err != nil {
			t.Fatal(err)
		}
		restarted, _ := newRestarted()
		totals, err := restarted.SweepRetention(t.Context(), request)
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("SweepRetention() with edited tracked scratch files error = %v, want ErrWorkspacePreserved", err)
		}
		if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
			t.Fatalf("expected zero workspace/ownership reclamation while tracked scratch files are edited, got %+v", totals)
		}
		if got, readErr := os.ReadFile(checkoutTmpInput); readErr != nil || string(got) != editedTmpInput {
			t.Fatalf("edited .detent/tmp/input.txt lost or changed: content=%q err=%v", string(got), readErr)
		}
		if got, readErr := os.ReadFile(checkoutWorkerTmpInput); readErr != nil || string(got) != editedWorkerTmpInput {
			t.Fatalf("edited .detent/worker-tmp/input.txt lost or changed: content=%q err=%v", string(got), readErr)
		}
		if _, err := os.Stat(checkoutWorkerTmpScratch); err != nil {
			t.Fatalf("expected .detent/worker-tmp scratch to remain untouched before verification succeeds: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("matching git registration removed despite edited tracked scratch files: %v", err)
		}

		if err := os.WriteFile(checkoutTmpInput, []byte(publishedTmpInput), 0o600); err != nil {
			t.Fatal(err)
		}
		restarted, _ = newRestarted()
		totals, err = restarted.SweepRetention(t.Context(), request)
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("SweepRetention() with edited .detent/worker-tmp/input.txt error = %v, want ErrWorkspacePreserved", err)
		}
		if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
			t.Fatalf("expected zero workspace/ownership reclamation while .detent/worker-tmp/input.txt is edited, got %+v", totals)
		}
		if got, readErr := os.ReadFile(checkoutWorkerTmpInput); readErr != nil || string(got) != editedWorkerTmpInput {
			t.Fatalf("edited .detent/worker-tmp/input.txt lost or changed: content=%q err=%v", string(got), readErr)
		}
		if _, err := os.Stat(checkoutWorkerTmpScratch); err != nil {
			t.Fatalf("expected .detent/worker-tmp scratch to remain untouched while tracked worker-tmp file is edited: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("matching git registration removed despite edited .detent/worker-tmp/input.txt: %v", err)
		}

		if err := os.WriteFile(checkoutWorkerTmpInput, []byte(publishedWorkerTmpInput), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(checkoutAttemptOldInput, []byte(editedAttemptOldInput), 0o600); err != nil {
			t.Fatal(err)
		}
		restarted, _ = newRestarted()
		totals, err = restarted.SweepRetention(t.Context(), request)
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("SweepRetention() with edited .detent/worker-tmp/attempt-old/input.txt error = %v, want ErrWorkspacePreserved", err)
		}
		if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
			t.Fatalf("expected zero workspace/ownership reclamation while .detent/worker-tmp/attempt-old/input.txt is edited, got %+v", totals)
		}
		if got, readErr := os.ReadFile(checkoutAttemptOldInput); readErr != nil || string(got) != editedAttemptOldInput {
			t.Fatalf("edited .detent/worker-tmp/attempt-old/input.txt lost or changed during sweep: content=%q err=%v", string(got), readErr)
		}
		if _, err := os.Stat(checkoutWorkerTmpScratch); err != nil {
			t.Fatalf("expected .detent/worker-tmp scratch to remain untouched while tracked attempt file is edited: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("matching git registration removed despite edited .detent/worker-tmp/attempt-old/input.txt: %v", err)
		}

		if err := os.WriteFile(checkoutAttemptOldInput, []byte(publishedAttemptOldInput), 0o600); err != nil {
			t.Fatal(err)
		}
		liveAttemptDir := filepath.Join(info.Path, ".detent", "worker-tmp", "attempt-live")
		retentionFixture(t, filepath.Join(liveAttemptDir, "live.tmp"), now.Add(-2*time.Hour))
		liveRequest := request
		liveRequest.ScratchState = func(_ context.Context, path string) (bool, bool, error) {
			if filepath.Clean(path) == filepath.Clean(liveAttemptDir) {
				return true, false, nil
			}
			return true, true, nil
		}
		restarted, _ = newRestarted()
		totals, err = restarted.SweepRetention(t.Context(), liveRequest)
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("SweepRetention() during partial cleanup with live attempt error = %v, want ErrWorkspacePreserved for replacement directories", err)
		}
		if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
			t.Fatalf("expected checkout and ownership preserved while attempt-live is nonterminal, got %+v", totals)
		}
		if got, readErr := os.ReadFile(checkoutWorkerTmpInput); readErr != nil || string(got) != publishedWorkerTmpInput {
			t.Fatalf("tracked .detent/worker-tmp/input.txt lost or changed during partial scratch cleanup: content=%q err=%v", string(got), readErr)
		}
		if got, readErr := os.ReadFile(checkoutAttemptOldInput); readErr != nil || string(got) != publishedAttemptOldInput {
			t.Fatalf("tracked .detent/worker-tmp/attempt-old/input.txt lost or changed during partial scratch cleanup: content=%q err=%v", string(got), readErr)
		}
		if _, err := os.Stat(liveAttemptDir); err != nil {
			t.Fatalf("nonterminal attempt-live removed during partial scratch cleanup: %v", err)
		}
		if _, err := os.Stat(checkoutWorkerTmpScratch); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected untracked .detent/worker-tmp/scratch.txt to be removed during partial cleanup: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("matching git registration removed while attempt-live is nonterminal: %v", err)
		}

		scratchPath, err = PrepareWorkerScratch(t.Context(), info.Path)
		if err != nil {
			t.Fatalf("PrepareWorkerScratch() error = %v", err)
		}
		retentionFixture(t, filepath.Join(scratchPath, "job.tmp"), now.Add(-2*time.Hour))

		restarted, logs := newRestarted()
		totals, err = restarted.SweepRetention(t.Context(), request)
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("restarted SweepRetention() error = %v, want ErrWorkspacePreserved for replacement directories", err)
		}
		if _, err := os.Stat(info.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("owned checkout still exists: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("job tmp still exists: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("matching git registration still exists: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.Base(info.Path)) {
			t.Fatalf("git worktree list still contains retired checkout: %s", list)
		}
		if got, readErr := os.ReadFile(staleNotePath); readErr != nil || string(got) != staleNoteContent {
			t.Fatalf("replacement .detent/notes.md lost or changed: content=%q err=%v", string(got), readErr)
		}
		if got, readErr := os.ReadFile(staleTmpKeepPath); readErr != nil || string(got) != staleTmpKeepContent {
			t.Fatalf("replacement .detent/tmp/keep.txt lost or changed: content=%q err=%v", string(got), readErr)
		}
		if totals.Workspaces.Count != 1 || totals.Workspaces.Bytes == 0 || totals.Attempts.Count != 2 || totals.Attempts.Bytes == 0 || totals.Ownership.Count != 1 {
			t.Fatalf("unexpected local cleanup reporting totals: %+v", totals)
		}
		assertGitFailurePrecedesReclamation(t, logs.String())
		if _, err := os.Stat(operatorPath); err != nil {
			t.Fatalf("operator worktree was not preserved: %v", err)
		}
		if _, err := os.Stat(filepath.Join(foreignPath, "keep.txt")); err != nil {
			t.Fatalf("foreign checkout was not preserved: %v", err)
		}
	})

	t.Run("retires after restart with full page of clean tracked worker-tmp children", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		addPaths := make([]string, 0, maxScratchChildScans)
		for i := range maxScratchChildScans {
			rel := filepath.Join(".detent", "worker-tmp", fmt.Sprintf("tracked-%02d.txt", i))
			full := filepath.Join(backend.sourceRoot, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(fmt.Sprintf("published child %02d\n", i)), 0o600); err != nil {
				t.Fatal(err)
			}
			addPaths = append(addPaths, filepath.ToSlash(rel))
		}
		runGit(t, backend.sourceRoot, append([]string{"add", "-f"}, addPaths...)...)
		runGit(t, backend.sourceRoot, "commit", "-m", "add full page of published worker-tmp children")
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		issue := Issue{ID: "wi_full_page_tracked", Identifier: "repo#104"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
		if err != nil {
			t.Fatalf("readOwnershipRecord() error = %v", err)
		}
		scratchPath, err := PrepareWorkerScratch(t.Context(), info.Path)
		if err != nil {
			t.Fatalf("PrepareWorkerScratch() error = %v", err)
		}
		retentionFixture(t, filepath.Join(scratchPath, "job.tmp"), now.Add(-2*time.Hour))
		breakWorktreeAdminHead(t, record.WorktreeGitDir)

		workerTmpDir := filepath.Clean(filepath.Join(info.Path, ".detent", "worker-tmp"))
		liveAttemptDir := filepath.Join(workerTmpDir, "attempt-live")
		retentionFixture(t, filepath.Join(liveAttemptDir, "live.tmp"), now.Add(-2*time.Hour))

		var logs bytes.Buffer
		restarted, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
			Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		var pages []int
		restarted.onRetentionDirPage = func(dir string, count int) {
			if filepath.Clean(dir) == workerTmpDir {
				pages = append(pages, count)
			}
		}

		var liveTerminal bool
		makeReq := func(at time.Time) RetentionRequest {
			return RetentionRequest{
				Now: at,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
				ScratchState: func(_ context.Context, path string) (bool, bool, error) {
					if filepath.Clean(path) == filepath.Clean(liveAttemptDir) {
						return true, liveTerminal, nil
					}
					return true, true, nil
				},
			}
		}

		// While attempt-live is nonterminal, bounded passes must preserve the checkout across full pages.
		for pass := 1; pass <= 2; pass++ {
			totals, sweepErr := restarted.SweepRetention(t.Context(), makeReq(now))
			if sweepErr != nil {
				t.Fatalf("live pass %d error = %v", pass, sweepErr)
			}
			if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
				t.Fatalf("live pass %d unexpectedly retired checkout: %+v", pass, totals)
			}
		}
		if _, err := os.Stat(info.Path); err != nil {
			t.Fatalf("checkout removed while attempt-live was nonterminal: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); err != nil {
			t.Fatalf("git registration removed while attempt-live was nonterminal: %v", err)
		}

		// Clear the nonterminal attempt and restart with exactly maxScratchChildScans clean tracked children.
		if err := os.RemoveAll(liveAttemptDir); err != nil {
			t.Fatal(err)
		}
		scratchPath, err = PrepareWorkerScratch(t.Context(), info.Path)
		if err != nil {
			t.Fatalf("PrepareWorkerScratch() error = %v", err)
		}
		retentionFixture(t, filepath.Join(scratchPath, "job.tmp"), now.Add(-2*time.Hour))
		liveTerminal = true
		logs.Reset()
		pages = nil
		restarted, err = NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
			Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		restarted.onRetentionDirPage = func(dir string, count int) {
			if filepath.Clean(dir) == workerTmpDir {
				pages = append(pages, count)
			}
		}

		var totalWorkspaces, totalAttempts, totalOwnership int
		var totalWorkspaceBytes, totalAttemptBytes int64
		for pass := 1; pass <= 3; pass++ {
			totals, sweepErr := restarted.SweepRetention(t.Context(), makeReq(now))
			if sweepErr != nil {
				t.Fatalf("clean pass %d error = %v", pass, sweepErr)
			}
			totalWorkspaces += totals.Workspaces.Count
			totalWorkspaceBytes += totals.Workspaces.Bytes
			totalAttempts += totals.Attempts.Count
			totalAttemptBytes += totals.Attempts.Bytes
			totalOwnership += totals.Ownership.Count
			if pass == 1 {
				if _, err := os.Stat(info.Path); err != nil {
					t.Fatalf("pass 1 should stay bounded to one page before retiring checkout: %v", err)
				}
			}
			if _, err := os.Stat(info.Path); errors.Is(err, fs.ErrNotExist) {
				break
			}
		}
		if len(pages) < 2 {
			t.Fatalf("expected multiple bounded pages for full-page tracked worker-tmp, got %v", pages)
		}
		for idx, count := range pages {
			if count > maxScratchChildScans {
				t.Fatalf("page %d scanned %d children, exceeds bound %d (pages=%v)", idx+1, count, maxScratchChildScans, pages)
			}
		}
		if _, err := os.Stat(info.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("owned checkout with full page of tracked worker-tmp children still exists: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("job tmp still exists: %v", err)
		}
		if _, err := os.Stat(record.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("matching git registration still exists: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.Base(info.Path)) {
			t.Fatalf("git worktree list still contains retired checkout: %s", list)
		}
		if totalWorkspaces != 1 || totalWorkspaceBytes == 0 || totalAttempts != 1 || totalAttemptBytes == 0 || totalOwnership != 1 {
			t.Fatalf("unexpected local cleanup totals: workspaces=%d (%dB) attempts=%d (%dB) ownership=%d",
				totalWorkspaces, totalWorkspaceBytes, totalAttempts, totalAttemptBytes, totalOwnership)
		}
		assertGitFailurePrecedesReclamation(t, logs.String())
	})

	t.Run("two-job fixture bounds work per pass, skips unremovable item, preserves foreign checkout, and progresses after condition clears", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		backend, err := NewLocalGit(LocalGitOptions{
			Root:       filepath.Join(t.TempDir(), "workspaces"),
			SourceRoot: initSourceRepo(t),
			AutoBranch: true,
			Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		// Deterministic lexicographical ordering: job1 sorts before job2.
		issue1 := Issue{ID: "wi_job_1", Identifier: "repo#1001"}
		issue2 := Issue{ID: "wi_job_2", Identifier: "repo#1002"}
		info1, err := backend.Create(t.Context(), issue1)
		if err != nil {
			t.Fatal(err)
		}
		info2, err := backend.Create(t.Context(), issue2)
		if err != nil {
			t.Fatal(err)
		}
		rec1, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
		if err != nil {
			t.Fatal(err)
		}
		rec2, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info2.Path))
		if err != nil {
			t.Fatal(err)
		}
		if rec1.WorktreeGitDir == "" || rec2.WorktreeGitDir == "" || rec1.WorktreeGitDir == rec2.WorktreeGitDir {
			t.Fatalf("expected distinct WorktreeGitDir identities: rec1=%+v rec2=%+v", rec1, rec2)
		}

		scratch1, err := PrepareWorkerScratch(t.Context(), info1.Path)
		if err != nil {
			t.Fatal(err)
		}
		retentionFixture(t, filepath.Join(scratch1, "job1.tmp"), now.Add(-2*time.Hour))
		scratch2, err := PrepareWorkerScratch(t.Context(), info2.Path)
		if err != nil {
			t.Fatal(err)
		}
		retentionFixture(t, filepath.Join(scratch2, "job2.tmp"), now.Add(-2*time.Hour))

		// Job 1 has a broken admin HEAD (exit 128) AND is locked (unremovable until unlocked).
		runGit(t, backend.sourceRoot, "worktree", "lock", info1.Path)
		breakWorktreeAdminHead(t, rec1.WorktreeGitDir)

		// Foreign checkout in the same root must never be touched, including an old
		// unregistered attempt directory under .detent/worker-tmp when ScratchState is supplied.
		foreignPath := filepath.Join(backend.root, "foreign-checkout")
		if err := os.MkdirAll(foreignPath, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(t, foreignPath, "init")
		retentionFixture(t, filepath.Join(foreignPath, "foreign.txt"), now.Add(-2*time.Hour))
		foreignAttemptDir := filepath.Join(foreignPath, filepath.FromSlash(workerScratchRelativePath), "attempt-foreign-old")
		foreignAttemptFile := filepath.Join(foreignAttemptDir, "keep.tmp")
		const foreignAttemptContent = "foreign checkout attempt scratch must survive\n"
		if err := os.MkdirAll(foreignAttemptDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(foreignAttemptFile, []byte(foreignAttemptContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(foreignAttemptDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		var scannedPaths []string
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			scannedPaths = append(scannedPaths, path)
			return nil, nil
		}

		var scratch1Terminal, scratch2Terminal bool
		makeReq := func(at time.Time) RetentionRequest {
			return RetentionRequest{
				Now: at,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{
						issue1.ID: now.Add(-2 * time.Hour),
						issue2.ID: now.Add(-2 * time.Hour),
					}, nil
				},
				ScratchState: func(_ context.Context, path string) (bool, bool, error) {
					switch filepath.Clean(path) {
					case filepath.Clean(scratch1):
						return true, scratch1Terminal, nil
					case filepath.Clean(scratch2):
						return true, scratch2Terminal, nil
					default:
						return false, false, nil
					}
				},
			}
		}

		// Pass 1: bounded to 1 removal attempt; job 1 fails (locked) and enters cooldown.
		totals1, err1 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now))
		if err1 == nil {
			t.Fatalf("pass 1 expected error for locked worktree, got nil (totals=%+v)", totals1)
		}
		if totals1.Workspaces.Count != 0 || totals1.Attempts.Count != 0 || totals1.Ownership.Count != 0 {
			t.Fatalf("pass 1 unexpected removals: %+v", totals1)
		}
		if _, err := os.Stat(info1.Path); err != nil {
			t.Fatalf("pass 1 removed locked job 1 checkout: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info1.Path)); err != nil {
			t.Fatalf("pass 1 removed locked job 1 job tmp: %v", err)
		}
		if _, err := os.Stat(rec1.WorktreeGitDir); err != nil {
			t.Fatalf("pass 1 removed locked job 1 git registration: %v", err)
		}
		if _, err := os.Stat(info2.Path); err != nil {
			t.Fatalf("pass 1 exceeded batch bound of 1 and removed job 2: %v", err)
		}

		// Pass 2 (10m later, before cooldown expires): job 1 is skipped; job 2 is retired.
		scratch2Terminal = true
		scannedPaths = nil
		totals2, err2 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(10*time.Minute)))
		if err2 != nil {
			t.Fatalf("pass 2 expected nil error while job 1 is in cooldown, got %v", err2)
		}
		for _, scanned := range scannedPaths {
			if scanned == info1.Path {
				t.Fatalf("pass 2 consumed scan budget on unremovable job 1: %v", scannedPaths)
			}
		}
		if _, err := os.Stat(info2.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire independent eligible job 2: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info2.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire job 2 job tmp: %v", err)
		}
		if _, err := os.Stat(rec2.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire job 2 git registration: %v", err)
		}
		if totals2.Workspaces.Count != 1 || totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
			t.Fatalf("pass 2 unexpected totals: %+v", totals2)
		}
		if _, err := os.Stat(info1.Path); err != nil {
			t.Fatalf("pass 2 unexpectedly removed locked job 1: %v", err)
		}

		// Condition clears: remove the lock file (broken admin HEAD still forces git worktree remove exit 128).
		if err := os.Remove(filepath.Join(rec1.WorktreeGitDir, "locked")); err != nil {
			t.Fatalf("remove worktree lock: %v", err)
		}

		// Pass 3 (after cooldown expires): job 1 is retired with its job tmp and Git registration.
		scratch1Terminal = true
		totals3, err3 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(initialRetentionFailureBackoff+time.Minute)))
		if err3 != nil {
			t.Fatalf("pass 3 expected job 1 retirement to succeed after unlock, got %v", err3)
		}
		if _, err := os.Stat(info1.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 3 did not retire job 1 checkout: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info1.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 3 did not retire job 1 job tmp: %v", err)
		}
		if _, err := os.Stat(rec1.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 3 did not retire job 1 git registration: %v", err)
		}
		if totals3.Workspaces.Count != 1 || totals3.Attempts.Count != 1 || totals3.Ownership.Count != 1 {
			t.Fatalf("pass 3 unexpected totals: %+v", totals3)
		}
		if _, err := os.Stat(filepath.Join(foreignPath, "foreign.txt")); err != nil {
			t.Fatalf("foreign checkout was not preserved: %v", err)
		}
		if got, err := os.ReadFile(foreignAttemptFile); err != nil || string(got) != foreignAttemptContent {
			t.Fatalf("foreign checkout old attempt scratch was not preserved: content=%q err=%v", string(got), err)
		}
		assertGitFailurePrecedesReclamation(t, logs.String())
	})

	t.Run("unlock fixture preserves healthy-HEAD checkout and index with staged-only edit until accounted for", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name          string
			attemptScoped bool
		}{
			{name: "completed-workspace retention", attemptScoped: false},
			{name: "attempt-scoped retention", attemptScoped: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				attachBareOrigin(t, backend.sourceRoot)
				t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

				issue1 := Issue{ID: "wi_unlock_staged_1", Identifier: "repo#1006"}
				issue2 := Issue{ID: "wi_unlock_staged_2", Identifier: "repo#1007"}
				if tc.attemptScoped {
					issue1 = Issue{
						ID:         "wi_unlock_staged_1",
						Identifier: "prj_example#1006",
						AttemptWorkspace: AttemptWorkspace{
							Organization: "org_first",
							Project:      "prj_example",
							Attempt:      "attempt_00000000000000000000000000000001",
						},
					}
					issue2 = Issue{
						ID:         "wi_unlock_staged_2",
						Identifier: "prj_example#1007",
						AttemptWorkspace: AttemptWorkspace{
							Organization: "org_first",
							Project:      "prj_example",
							Attempt:      "attempt_00000000000000000000000000000002",
						},
					}
				}
				info1, err := backend.Create(t.Context(), issue1)
				if err != nil {
					t.Fatal(err)
				}
				info2, err := backend.Create(t.Context(), issue2)
				if err != nil {
					t.Fatal(err)
				}
				rec1, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
				if err != nil {
					t.Fatal(err)
				}
				rec2, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info2.Path))
				if err != nil {
					t.Fatal(err)
				}

				readmePath := filepath.Join(info1.Path, "README.md")
				original, err := os.ReadFile(readmePath)
				if err != nil {
					t.Fatal(err)
				}
				const stagedContent = "staged only edit on healthy HEAD\n"
				if err := os.WriteFile(readmePath, []byte(stagedContent), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, info1.Path, "add", "README.md")
				if err := os.WriteFile(readmePath, original, 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, backend.sourceRoot, "worktree", "lock", info1.Path)

				makeReq := func(at time.Time) RetentionRequest {
					if tc.attemptScoped {
						return RetentionRequest{
							Now:          at,
							Organization: "org_first",
							Project:      "prj_example",
						}
					}
					return RetentionRequest{
						Now: at,
						Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
							return map[string]time.Time{
								issue1.ID: now.Add(-2 * time.Hour),
								issue2.ID: now.Add(-2 * time.Hour),
							}, nil
						},
					}
				}

				// Pass 1: locked checkout survives and enters cooldown.
				totals1, err1 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now))
				if err1 == nil {
					t.Fatalf("pass 1 expected locked error, got nil (totals=%+v)", totals1)
				}
				if totals1.Workspaces.Count != 0 || totals1.Ownership.Count != 0 {
					t.Fatalf("pass 1 unexpected removals: %+v", totals1)
				}

				// Pass 2: independent checkout retires while locked checkout is in cooldown.
				totals2, err2 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(10*time.Minute)))
				if err2 != nil {
					t.Fatalf("pass 2 error = %v", err2)
				}
				if totals2.Workspaces.Count != 1 || totals2.Ownership.Count != 1 {
					t.Fatalf("pass 2 unexpected totals: %+v", totals2)
				}
				if _, err := os.Stat(rec2.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 2 did not retire independent job 2 registration: %v", err)
				}

				// Unlock healthy-HEAD checkout with staged-only edit still present.
				if err := os.Remove(filepath.Join(rec1.WorktreeGitDir, "locked")); err != nil {
					t.Fatalf("remove worktree lock: %v", err)
				}

				// Pass 3: even with healthy HEAD and no lock, staged-only edit preserves both checkout and index.
				totals3, err3 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(initialRetentionFailureBackoff+time.Minute)))
				if !errors.Is(err3, ErrWorkspacePreserved) {
					t.Fatalf("pass 3 expected ErrWorkspacePreserved after unlock, got %v (totals=%+v)", err3, totals3)
				}
				if totals3.Workspaces.Count != 0 || totals3.Ownership.Count != 0 {
					t.Fatalf("pass 3 unexpectedly removed checkout with staged-only edit: %+v", totals3)
				}
				if _, err := os.Stat(readmePath); err != nil {
					t.Fatalf("pass 3 did not preserve checkout: %v", err)
				}
				indexPath := filepath.Join(rec1.WorktreeGitDir, "index")
				stageOut, err := gitexec.WithEnv(t.Context(), backend.sourceRoot, []string{"GIT_INDEX_FILE=" + indexPath}, "ls-files", "--stage", "README.md")
				if err != nil {
					t.Fatalf("inspect preserved worktree index: %v", err)
				}
				fields := strings.Fields(stageOut)
				if len(fields) < 2 {
					t.Fatalf("unexpected ls-files --stage output: %q", stageOut)
				}
				if got := runGit(t, backend.sourceRoot, "cat-file", "blob", fields[1]); got != stagedContent {
					t.Fatalf("staged README.md content = %q, want %q", got, stagedContent)
				}

				// Account for the staged edit by committing, matching working tree, and pushing to origin.
				runGit(t, info1.Path, "commit", "-m", "publish staged edit")
				runGit(t, info1.Path, "checkout", "--", "README.md")
				runGit(t, info1.Path, "push", "origin", info1.Branch)

				// Pass 4: after work is accounted for and cooldown expires, checkout and registration retire.
				totals4, err4 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(4*initialRetentionFailureBackoff)))
				if err4 != nil {
					t.Fatalf("pass 4 expected retirement after work accounted for, got %v", err4)
				}
				if totals4.Workspaces.Count != 1 || totals4.Ownership.Count != 1 {
					t.Fatalf("pass 4 unexpected totals: %+v", totals4)
				}
				if _, err := os.Stat(info1.Path); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 4 did not retire checkout: %v", err)
				}
				if _, err := os.Stat(rec1.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 4 did not retire registration: %v", err)
				}
			})
		}
	})

	t.Run("two-job fixture skips live job tmp across consecutive passes so second checkout retires", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		issue1 := Issue{ID: "wi_live_tmp_1", Identifier: "repo#1011"}
		issue2 := Issue{ID: "wi_live_tmp_2", Identifier: "repo#1012"}
		info1, err := backend.Create(t.Context(), issue1)
		if err != nil {
			t.Fatal(err)
		}
		info2, err := backend.Create(t.Context(), issue2)
		if err != nil {
			t.Fatal(err)
		}
		rec1, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
		if err != nil {
			t.Fatal(err)
		}
		rec2, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info2.Path))
		if err != nil {
			t.Fatal(err)
		}
		scratch1, err := PrepareWorkerScratch(t.Context(), info1.Path)
		if err != nil {
			t.Fatal(err)
		}
		retentionFixture(t, filepath.Join(scratch1, "job1.tmp"), now.Add(-2*time.Hour))
		scratch2, err := PrepareWorkerScratch(t.Context(), info2.Path)
		if err != nil {
			t.Fatal(err)
		}
		retentionFixture(t, filepath.Join(scratch2, "job2.tmp"), now.Add(-2*time.Hour))

		liveTmp := true
		job1ScratchRoot := filepath.Clean(WorkerScratchRoot(info1.Path))
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			cleanPath := filepath.Clean(path)
			if liveTmp && (cleanPath == job1ScratchRoot || cleanPath == filepath.Clean(scratch1)) {
				return []int{4242}, nil
			}
			return nil, nil
		}

		job2ScratchTerminal := false
		makeReq := func(at time.Time) RetentionRequest {
			return RetentionRequest{
				Now: at,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{
						issue1.ID: now.Add(-2 * time.Hour),
						issue2.ID: now.Add(-2 * time.Hour),
					}, nil
				},
				ScratchState: func(_ context.Context, path string) (bool, bool, error) {
					if filepath.Clean(path) == filepath.Clean(scratch2) {
						return true, job2ScratchTerminal, nil
					}
					return true, true, nil
				},
			}
		}

		// Pass 1: bounded to 1 slot; job 1 retires its checkout but its live job-tmp stays pending and enters cooldown.
		totals1, err1 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now))
		if err1 != nil {
			t.Fatalf("pass 1 error = %v", err1)
		}
		if totals1.Workspaces.Count != 1 || totals1.Attempts.Count != 0 || totals1.Ownership.Count != 0 {
			t.Fatalf("pass 1 unexpected totals: %+v", totals1)
		}
		if _, err := os.Stat(job1ScratchRoot); err != nil {
			t.Fatalf("pass 1 removed live job 1 tmp: %v", err)
		}
		if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info1.Path))); err != nil {
			t.Fatalf("pass 1 dropped ownership record while job 1 tmp was live: %v", err)
		}
		if _, err := os.Stat(info2.Path); err != nil {
			t.Fatalf("pass 1 exceeded batch bound of 1 and removed job 2: %v", err)
		}

		// Pass 2 (10m later, live PID still active): job 1 is in cooldown; job 2 retires while job 1 live tmp survives.
		job2ScratchTerminal = true
		totals2, err2 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(10*time.Minute)))
		if err2 != nil {
			t.Fatalf("pass 2 error = %v", err2)
		}
		if totals2.Workspaces.Count != 1 || totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
			t.Fatalf("pass 2 unexpected totals: %+v", totals2)
		}
		if _, err := os.Stat(info2.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire independent eligible job 2 checkout: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info2.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire job 2 tmp: %v", err)
		}
		if _, err := os.Stat(rec2.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire job 2 registration: %v", err)
		}
		if _, err := os.Stat(job1ScratchRoot); err != nil {
			t.Fatalf("pass 2 removed live job 1 tmp: %v", err)
		}
		if _, err := os.Stat(rec1.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("job 1 registration unexpectedly survived: %v", err)
		}

		// Pass 3 (PID exits and cooldown expires): job 1 tmp and ownership record retire.
		liveTmp = false
		totals3, err3 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), makeReq(now.Add(initialRetentionFailureBackoff+time.Minute)))
		if err3 != nil {
			t.Fatalf("pass 3 error = %v", err3)
		}
		if totals3.Attempts.Count != 1 || totals3.Ownership.Count != 1 {
			t.Fatalf("pass 3 unexpected totals: %+v", totals3)
		}
		if _, err := os.Stat(job1ScratchRoot); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 3 did not retire job 1 tmp after PID exit: %v", err)
		}
	})

	t.Run("fails closed on ownership mismatch without inferring permission from name or git discovery", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			replace     func(t *testing.T, backend *LocalGit, info Info) string
			verifyAfter func(t *testing.T, backend *LocalGit, info Info)
		}{
			{
				name: "foreign git checkout",
				replace: func(t *testing.T, _ *LocalGit, info Info) string {
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(info.Path, 0o700); err != nil {
						t.Fatal(err)
					}
					runGit(t, info.Path, "init")
					keep := filepath.Join(info.Path, "foreign.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name: "plain replacement directory without .git",
				replace: func(t *testing.T, _ *LocalGit, info Info) string {
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
					keep := filepath.Join(info.Path, "unpublished.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name: "same-repository operator worktree with distinct registration",
				replace: func(t *testing.T, backend *LocalGit, info Info) string {
					record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
					if err != nil {
						t.Fatal(err)
					}
					operatorTmp := filepath.Join(t.TempDir(), "operator-distinct")
					runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/distinct-reg", operatorTmp, "HEAD")
					runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
					runGit(t, backend.sourceRoot, "worktree", "move", operatorTmp, info.Path)
					newGitDir, ok, err := readLinkedWorktreeGitDir(info.Path)
					if err != nil || !ok {
						t.Fatalf("read replacement worktree gitdir: ok=%v err=%v", ok, err)
					}
					if filepath.Clean(newGitDir) == filepath.Clean(record.WorktreeGitDir) {
						t.Fatalf("expected distinct registration for operator worktree, got same %s", newGitDir)
					}
					keep := filepath.Join(info.Path, "operator.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name: "same-repository operator worktree reusing registration path",
				replace: func(t *testing.T, backend *LocalGit, info Info) string {
					record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
					if err != nil {
						t.Fatal(err)
					}
					runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
					runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/reused-reg", info.Path, "HEAD")
					newGitDir, ok, err := readLinkedWorktreeGitDir(info.Path)
					if err != nil || !ok {
						t.Fatalf("read replacement worktree gitdir: ok=%v err=%v", ok, err)
					}
					if filepath.Clean(newGitDir) != filepath.Clean(record.WorktreeGitDir) {
						t.Fatalf("expected reused registration path %s, got %s", record.WorktreeGitDir, newGitDir)
					}
					keep := filepath.Join(info.Path, "unpublished.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					if _, err := backend.PreserveIssue(t.Context(), Issue{ID: "wi_mismatch", Identifier: "repo#1003"}); err != nil {
						t.Fatalf("PreserveIssue() error = %v", err)
					}
					return keep
				},
			},
			{
				name: "restored directory with dangling .git pointer after registration removal",
				replace: func(t *testing.T, backend *LocalGit, info Info) string {
					record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
					if err != nil {
						t.Fatal(err)
					}
					gitPointer, err := os.ReadFile(filepath.Join(info.Path, ".git"))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(record.WorktreeGitDir); err != nil {
						t.Fatal(err)
					}
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(info.Path, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(info.Path, ".git"), gitPointer, 0o600); err != nil {
						t.Fatal(err)
					}
					keep := filepath.Join(info.Path, "unpublished.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name: "legacy ownership record replaced by same-repository operator worktree",
				replace: func(t *testing.T, backend *LocalGit, info Info) string {
					record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
					if err != nil {
						t.Fatal(err)
					}
					runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
					runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/legacy-replacement", info.Path, "HEAD")
					record.WorktreeGitDir = ""
					record.WorktreeIdentity = ""
					if err := backend.writeOwnershipRecord(record); err != nil {
						t.Fatal(err)
					}
					keep := filepath.Join(info.Path, "operator.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
				verifyAfter: func(t *testing.T, backend *LocalGit, info Info) {
					gitDir, ok, err := readLinkedWorktreeGitDir(info.Path)
					if err != nil || !ok {
						t.Fatalf("operator worktree .git missing after sweep: ok=%v err=%v", ok, err)
					}
					if _, err := os.Stat(gitDir); err != nil {
						t.Fatalf("operator worktree registration was removed: %v", err)
					}
					if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.Base(info.Path)) {
						t.Fatalf("operator worktree missing from git worktree list: %s", list)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				issue := Issue{ID: "wi_mismatch", Identifier: "repo#1003"}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				keep := tc.replace(t, backend, info)
				legacyScratchFile := filepath.Join(info.Path, filepath.FromSlash(workerScratchRelativePath), "idle.tmp")
				retentionFixture(t, legacyScratchFile, now.Add(-2*time.Hour))

				restarted, err := NewLocalGit(LocalGitOptions{
					Root:       backend.root,
					SourceRoot: backend.sourceRoot,
					AutoBranch: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

				request := RetentionRequest{
					Now: now,
					Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
						return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
					},
					ScratchState: func(context.Context, string) (bool, bool, error) {
						return false, true, nil
					},
				}
				totals, err := restarted.SweepRetention(t.Context(), request)
				if err == nil {
					t.Fatalf("expected ownership mismatch error, got nil (totals=%+v)", totals)
				}
				if totals.Workspaces.Count != 0 || totals.Attempts.Count != 0 || totals.Ownership.Count != 0 {
					t.Fatalf("unexpected removals on ownership mismatch: %+v", totals)
				}
				if _, err := os.Stat(keep); err != nil {
					t.Fatalf("replacement content at owned path was removed: %v", err)
				}
				if _, err := os.Stat(legacyScratchFile); err != nil {
					t.Fatalf("replacement legacy scratch file was removed before ownership verification: %v", err)
				}
				if tc.verifyAfter != nil {
					tc.verifyAfter(t, backend, info)
				}
			})
		}
	})

	t.Run("retains ownership evidence and finishes cleanup after restart following partial failure", func(t *testing.T) {
		t.Parallel()

		t.Run("after registration removal fails post-checkout deletion", func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

			issue := Issue{ID: "wi_partial_reg", Identifier: "repo#1004"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
			if err != nil {
				t.Fatal(err)
			}
			scratchPath, err := PrepareWorkerScratch(t.Context(), info.Path)
			if err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(scratchPath, "partial.tmp"), now.Add(-2*time.Hour))

			// Simulate a crash or failure after checkout deletion while registration is locked.
			runGit(t, backend.sourceRoot, "worktree", "lock", info.Path)
			if err := os.RemoveAll(info.Path); err != nil {
				t.Fatal(err)
			}

			request := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			totals1, err1 := backend.SweepRetention(t.Context(), request)
			if err1 == nil {
				t.Fatalf("expected error while registration is locked, got nil (totals=%+v)", totals1)
			}
			if totals1.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record while registration and job tmp remained: %+v", totals1)
			}
			if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
				t.Fatalf("ownership record missing after failed registration removal: %v", err)
			}
			if _, err := os.Stat(record.WorktreeGitDir); err != nil {
				t.Fatalf("locked registration unexpectedly removed: %v", err)
			}

			// Intervening sweep without Completed callback must preserve ownership record while registration remains.
			interveningTotals, interveningErr := backend.SweepRetention(t.Context(), RetentionRequest{Now: now.Add(5 * time.Minute)})
			if interveningErr != nil {
				t.Fatalf("intervening SweepRetention() without Completed error = %v", interveningErr)
			}
			if interveningTotals.Ownership.Count != 0 {
				t.Fatalf("intervening sweep without Completed dropped ownership record: %+v", interveningTotals)
			}
			if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
				t.Fatalf("ownership record missing after intervening sweep without Completed: %v", err)
			}
			if _, err := os.Stat(record.WorktreeGitDir); err != nil {
				t.Fatalf("locked registration missing after intervening sweep: %v", err)
			}

			// Unlock registration and restart with a fresh LocalGit instance.
			if err := os.Remove(filepath.Join(record.WorktreeGitDir, "locked")); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			restarted, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
				Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

			request.ScratchState = func(context.Context, string) (bool, bool, error) { return true, true, nil }
			totals2, err2 := restarted.SweepRetention(t.Context(), request)
			if err2 != nil {
				t.Fatalf("restarted SweepRetention() error = %v", err2)
			}
			if _, err := os.Stat(record.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("matching git registration still exists after restart: %v", err)
			}
			if _, err := os.Stat(WorkerScratchRoot(info.Path)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("job tmp still exists after restart: %v", err)
			}
			if totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
				t.Fatalf("unexpected restart recovery totals: %+v", totals2)
			}
			if !strings.Contains(logs.String(), "retired owned worktree after git removal failure") {
				t.Fatalf("expected reclamation log after restart, got:\n%s", logs.String())
			}
		})

		t.Run("preserves registration index after checkout disappears with staged edit", func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

			issue := Issue{ID: "wi_partial_staged", Identifier: "repo#1008"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
			if err != nil {
				t.Fatal(err)
			}
			const stagedContent = "staged edit before checkout disappeared\n"
			if err := os.WriteFile(filepath.Join(info.Path, "README.md"), []byte(stagedContent), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, info.Path, "add", "README.md")
			if err := os.RemoveAll(info.Path); err != nil {
				t.Fatal(err)
			}

			restarted, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

			totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
			})
			if !errors.Is(err, ErrWorkspacePreserved) {
				t.Fatalf("expected ErrWorkspacePreserved when index has staged edit, got %v (totals=%+v)", err, totals)
			}
			if totals.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record while staged index remained: %+v", totals)
			}
			if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
				t.Fatalf("ownership record missing after preserving index: %v", err)
			}
			indexPath := filepath.Join(record.WorktreeGitDir, "index")
			if _, err := os.Stat(indexPath); err != nil {
				t.Fatalf("worktree index was removed: %v", err)
			}
			stageOut, err := gitexec.WithEnv(t.Context(), backend.sourceRoot, []string{"GIT_INDEX_FILE=" + indexPath}, "ls-files", "--stage", "README.md")
			if err != nil {
				t.Fatalf("inspect preserved worktree index: %v", err)
			}
			fields := strings.Fields(stageOut)
			if len(fields) < 2 {
				t.Fatalf("unexpected ls-files --stage output: %q", stageOut)
			}
			if got := runGit(t, backend.sourceRoot, "cat-file", "blob", fields[1]); got != stagedContent {
				t.Fatalf("staged README.md content = %q, want %q", got, stagedContent)
			}
		})

		t.Run("after job tmp cleanup fails post-checkout deletion", func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

			issue := Issue{ID: "wi_partial_tmp", Identifier: "repo#1005"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			scratchPath, err := PrepareWorkerScratch(t.Context(), info.Path)
			if err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(scratchPath, "job.tmp"), now.Add(-2*time.Hour))

			scratchRoot := filepath.Clean(WorkerScratchRoot(info.Path))
			backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
				cleanPath := filepath.Clean(path)
				if cleanPath == scratchRoot || cleanPath == filepath.Clean(scratchPath) {
					return nil, errors.New("injected job tmp scan failure")
				}
				return nil, nil
			}

			request := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
				ScratchState: func(context.Context, string) (bool, bool, error) { return true, true, nil },
			}
			totals1, err1 := backend.SweepRetention(t.Context(), request)
			if err1 == nil {
				t.Fatalf("expected job tmp scan error, got nil (totals=%+v)", totals1)
			}
			if totals1.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record when job tmp cleanup failed: %+v", totals1)
			}
			if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
				t.Fatalf("ownership record missing after job tmp failure: %v", err)
			}
			if _, err := os.Stat(scratchRoot); err != nil {
				t.Fatalf("job tmp unexpectedly missing: %v", err)
			}

			// Intervening sweep without Completed callback must preserve ownership record while job tmp remains.
			interveningTotals, interveningErr := backend.SweepRetention(t.Context(), RetentionRequest{Now: now.Add(5 * time.Minute)})
			if interveningErr != nil {
				t.Fatalf("intervening SweepRetention() without Completed error = %v", interveningErr)
			}
			if interveningTotals.Ownership.Count != 0 {
				t.Fatalf("intervening sweep without Completed dropped ownership record: %+v", interveningTotals)
			}
			if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
				t.Fatalf("ownership record missing after intervening sweep without Completed: %v", err)
			}
			if _, err := os.Stat(scratchRoot); err != nil {
				t.Fatalf("job tmp missing after intervening sweep: %v", err)
			}

			restarted, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

			request.ScratchState = func(context.Context, string) (bool, bool, error) { return true, true, nil }
			totals2, err2 := restarted.SweepRetention(t.Context(), request)
			if err2 != nil {
				t.Fatalf("restarted SweepRetention() error = %v", err2)
			}
			if _, err := os.Stat(scratchRoot); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("job tmp still exists after restart: %v", err)
			}
			if totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
				t.Fatalf("unexpected restart recovery totals: %+v", totals2)
			}
		})

		t.Run("after fallback deletion is interrupted mid-checkout and on replacement at the same path", func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			if err := os.WriteFile(filepath.Join(backend.sourceRoot, "a-first.txt"), []byte("first tracked file\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(backend.sourceRoot, "z-second.txt"), []byte("second tracked file\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, backend.sourceRoot, "add", "a-first.txt", "z-second.txt")
			runGit(t, backend.sourceRoot, "commit", "-m", "add ordered tracked files")
			runGit(t, backend.sourceRoot, "push", "origin", "HEAD")
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

			// 1) Interrupt fallback deletion before a later tracked entry.
			midIssue := Issue{ID: "wi_partial_mid_checkout", Identifier: "repo#1006"}
			midInfo, err := backend.Create(t.Context(), midIssue)
			if err != nil {
				t.Fatal(err)
			}
			midRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(midInfo.Path))
			if err != nil {
				t.Fatal(err)
			}
			midScratch, err := PrepareWorkerScratch(t.Context(), midInfo.Path)
			if err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(midScratch, "mid.tmp"), now.Add(-2*time.Hour))
			breakWorktreeAdminHead(t, midRecord.WorktreeGitDir)

			var removedOrder []string
			interruptedMid := false
			backend.beforeRetentionRemoveEntry = func(path, name string) error {
				if filepath.Clean(path) != filepath.Clean(midInfo.Path) {
					return nil
				}
				removedOrder = append(removedOrder, name)
				if name == "z-second.txt" {
					interruptedMid = true
					return errors.New("simulated stop before z-second.txt")
				}
				return nil
			}
			midReq := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{midIssue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			midTotals1, midErr1 := backend.SweepRetention(t.Context(), midReq)
			if midErr1 == nil || !interruptedMid {
				t.Fatalf("expected interrupted fallback deletion, got err=%v interrupted=%v totals=%+v", midErr1, interruptedMid, midTotals1)
			}
			for _, name := range removedOrder {
				if name == ".git" {
					t.Fatalf("expected .git removal to be deferred until after other entries, got order %v", removedOrder)
				}
			}
			if _, err := os.Stat(filepath.Join(midInfo.Path, ".git")); err != nil {
				t.Fatalf("expected .git to remain intact when interrupted before z-second.txt: %v", err)
			}
			if midTotals1.Workspaces.Count != 0 || midTotals1.Ownership.Count != 0 {
				t.Fatalf("interrupted deletion must not report reclamation: %+v", midTotals1)
			}
			if _, err := os.Stat(midInfo.Path); err != nil {
				t.Fatalf("checkout dir missing after interrupted deletion: %v", err)
			}
			if _, err := os.Stat(midRecord.WorktreeGitDir); err != nil {
				t.Fatalf("registration missing after interrupted deletion: %v", err)
			}

			var midLogs bytes.Buffer
			restartedMid, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
				Logger:     slog.New(slog.NewTextHandler(&midLogs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedMid.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			midReq.ScratchState = func(context.Context, string) (bool, bool, error) { return true, true, nil }
			midTotals2, midErr2 := restartedMid.SweepRetention(t.Context(), midReq)
			if midErr2 != nil {
				t.Fatalf("restarted SweepRetention() after mid-checkout interrupt error = %v (removedOrder=%v)", midErr2, removedOrder)
			}
			if midTotals2.Workspaces.Count != 1 || midTotals2.Attempts.Count != 1 || midTotals2.Ownership.Count != 1 {
				t.Fatalf("unexpected restart reclamation totals: %+v", midTotals2)
			}
			if _, err := os.Stat(midInfo.Path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("checkout dir still exists after restart: %v", err)
			}
			if _, err := os.Stat(midRecord.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("registration still exists after restart: %v", err)
			}
			if _, err := os.Stat(WorkerScratchRoot(midInfo.Path)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("job tmp still exists after restart: %v", err)
			}
			if !strings.Contains(midLogs.String(), "retired owned worktree after git removal failure") {
				t.Fatalf("expected reclamation log after restart, got:\n%s", midLogs.String())
			}

			// 2) Interrupt after .git was already removed (e.g., partial git removal before exit 128),
			// then verify restart reclaims the original directory.
			noGitIssue := Issue{ID: "wi_partial_missing_git", Identifier: "repo#1007"}
			noGitInfo, err := backend.Create(t.Context(), noGitIssue)
			if err != nil {
				t.Fatal(err)
			}
			noGitRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(noGitInfo.Path))
			if err != nil {
				t.Fatal(err)
			}
			noGitScratch, err := PrepareWorkerScratch(t.Context(), noGitInfo.Path)
			if err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(noGitScratch, "nogit.tmp"), now.Add(-2*time.Hour))
			breakWorktreeAdminHead(t, noGitRecord.WorktreeGitDir)

			backend.afterRetentionGitRemoveFailure = func(path string) {
				if filepath.Clean(path) == filepath.Clean(noGitInfo.Path) {
					_ = os.Remove(filepath.Join(noGitInfo.Path, ".git"))
				}
			}
			backend.beforeRetentionRemoveEntry = func(path, name string) error {
				if filepath.Clean(path) == filepath.Clean(noGitInfo.Path) && name == "z-second.txt" {
					return errors.New("simulated stop after .git removed")
				}
				return nil
			}
			noGitReq := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{noGitIssue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			if _, err := backend.SweepRetention(t.Context(), noGitReq); err == nil {
				t.Fatalf("expected error on interrupted deletion after .git removal")
			}
			if _, err := os.Stat(filepath.Join(noGitInfo.Path, ".git")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expected .git to be missing before restart, got %v", err)
			}

			var noGitLogs bytes.Buffer
			restartedNoGit, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
				Logger:     slog.New(slog.NewTextHandler(&noGitLogs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedNoGit.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			noGitReq.ScratchState = func(context.Context, string) (bool, bool, error) { return true, true, nil }
			noGitTotals, noGitErr := restartedNoGit.SweepRetention(t.Context(), noGitReq)
			if noGitErr != nil {
				t.Fatalf("restarted SweepRetention() with missing .git error = %v", noGitErr)
			}
			if noGitTotals.Workspaces.Count != 1 || noGitTotals.Attempts.Count != 1 || noGitTotals.Ownership.Count != 1 {
				t.Fatalf("unexpected restart reclamation totals after .git removal: %+v", noGitTotals)
			}
			if _, err := os.Stat(noGitInfo.Path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("original checkout dir still exists after restart: %v", err)
			}
			if _, err := os.Stat(noGitRecord.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("original registration still exists after restart: %v", err)
			}
			if !strings.Contains(noGitLogs.String(), "retired owned worktree after git removal failure") {
				t.Fatalf("expected reclamation log after restart with missing .git, got:\n%s", noGitLogs.String())
			}

			// 3) Same interrupted boundary, but a replacement directory is placed at the same path:
			// restart must fail closed and preserve the replacement directory.
			repIssue := Issue{ID: "wi_partial_missing_git_replaced", Identifier: "repo#1008"}
			repInfo, err := backend.Create(t.Context(), repIssue)
			if err != nil {
				t.Fatal(err)
			}
			repRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(repInfo.Path))
			if err != nil {
				t.Fatal(err)
			}
			breakWorktreeAdminHead(t, repRecord.WorktreeGitDir)
			backend.afterRetentionGitRemoveFailure = func(path string) {
				if filepath.Clean(path) == filepath.Clean(repInfo.Path) {
					_ = os.Remove(filepath.Join(repInfo.Path, ".git"))
				}
			}
			backend.beforeRetentionRemoveEntry = func(path, name string) error {
				if filepath.Clean(path) == filepath.Clean(repInfo.Path) && name == "z-second.txt" {
					return errors.New("simulated stop before replacement")
				}
				return nil
			}
			repReq := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{repIssue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			if _, err := backend.SweepRetention(t.Context(), repReq); err == nil {
				t.Fatalf("expected error on interrupted deletion before replacement")
			}

			movedAside := filepath.Join(t.TempDir(), "moved-aside")
			if err := os.Rename(repInfo.Path, movedAside); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(repInfo.Path, 0o755); err != nil {
				t.Fatal(err)
			}
			// First verify an empty replacement directory at the same path is preserved
			// by creator-bound directory identity alone (no unpublished files to trigger content preservation).
			restartedRepEmpty, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedRepEmpty.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			emptyTotals, emptyErr := restartedRepEmpty.SweepRetention(t.Context(), repReq)
			if !errors.Is(emptyErr, ErrWorkspacePreserved) {
				t.Fatalf("expected ErrWorkspacePreserved for empty replacement dir at same path, got %v (totals=%+v)", emptyErr, emptyTotals)
			}
			if emptyTotals.Workspaces.Count != 0 {
				t.Fatalf("empty replacement directory must not be counted as reclaimed: %+v", emptyTotals)
			}
			if _, err := os.Stat(repInfo.Path); err != nil {
				t.Fatalf("empty replacement directory disappeared: %v", err)
			}

			const replacementNote = "operator replacement directory\n"
			replacementFile := filepath.Join(repInfo.Path, "operator-note.txt")
			if err := os.WriteFile(replacementFile, []byte(replacementNote), 0o600); err != nil {
				t.Fatal(err)
			}

			restartedRep, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedRep.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			repTotals, repErr := restartedRep.SweepRetention(t.Context(), repReq)
			if !errors.Is(repErr, ErrWorkspacePreserved) {
				t.Fatalf("expected ErrWorkspacePreserved for replacement dir at same path, got %v (totals=%+v)", repErr, repTotals)
			}
			if repTotals.Workspaces.Count != 0 {
				t.Fatalf("replacement directory must not be counted as reclaimed: %+v", repTotals)
			}
			gotNote, err := os.ReadFile(replacementFile)
			if err != nil || string(gotNote) != replacementNote {
				t.Fatalf("replacement directory content lost: content=%q err=%v", string(gotNote), err)
			}
		})

		t.Run("after registration deletion is interrupted mid-admin-dir and on replacement at the same path", func(t *testing.T) {
			t.Parallel()
			backend := retentionBackend(t)
			attachBareOrigin(t, backend.sourceRoot)
			t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

			// Create an unrelated operator worktree registration that must survive untouched.
			unrelatedPath := filepath.Join(t.TempDir(), "operator-worktree")
			runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/keep-reg", unrelatedPath, "HEAD")
			unrelatedGitDir := strings.TrimSpace(runGit(t, unrelatedPath, "rev-parse", "--git-dir"))
			if !filepath.IsAbs(unrelatedGitDir) {
				unrelatedGitDir = filepath.Join(unrelatedPath, unrelatedGitDir)
			}
			unrelatedGitDir = filepath.Clean(unrelatedGitDir)

			// 1) Interrupt registration deletion after non-deferred entries and gitdir are actually removed.
			issue := Issue{ID: "wi_partial_reg_mid", Identifier: "repo#1009"}
			info, err := backend.Create(t.Context(), issue)
			if err != nil {
				t.Fatal(err)
			}
			record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
			if err != nil {
				t.Fatal(err)
			}
			if record.RegistrationIdentity == "" {
				t.Fatalf("expected creator-bound RegistrationIdentity on ownership record, got empty")
			}
			scratchPath, err := PrepareWorkerScratch(t.Context(), info.Path)
			if err != nil {
				t.Fatal(err)
			}
			retentionFixture(t, filepath.Join(scratchPath, "reg-mid.tmp"), now.Add(-2*time.Hour))
			breakWorktreeAdminHead(t, record.WorktreeGitDir)

			var removedOrder []string
			interrupted := false
			backend.beforeRetentionRemoveEntry = func(path, name string) error {
				if filepath.Clean(path) != filepath.Clean(record.WorktreeGitDir) {
					return nil
				}
				removedOrder = append(removedOrder, name)
				if name == worktreeIdentityFileName {
					interrupted = true
					return errors.New("simulated stop before detent-worktree-identity")
				}
				return nil
			}
			req := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			totals1, err1 := backend.SweepRetention(t.Context(), req)
			if err1 == nil || !interrupted {
				t.Fatalf("expected interrupted registration deletion, got err=%v interrupted=%v totals=%+v", err1, interrupted, totals1)
			}
			if totals1.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record after interrupted registration deletion: %+v", totals1)
			}
			// Verify non-deferred entries (commondir) were removed before deferred gitdir and identity.
			commondirIdx, gitdirIdx, identityIdx := -1, -1, -1
			for i, name := range removedOrder {
				switch name {
				case "commondir":
					commondirIdx = i
				case "gitdir":
					gitdirIdx = i
				case worktreeIdentityFileName:
					identityIdx = i
				}
			}
			if commondirIdx < 0 || gitdirIdx < 0 || identityIdx < 0 || commondirIdx >= gitdirIdx || gitdirIdx >= identityIdx {
				t.Fatalf("expected commondir before gitdir before %s, got order %v", worktreeIdentityFileName, removedOrder)
			}
			if _, err := os.Stat(filepath.Join(record.WorktreeGitDir, "commondir")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expected commondir to be removed before interruption, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(record.WorktreeGitDir, "gitdir")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("expected gitdir to be removed before interruption, got %v", err)
			}
			if _, err := os.Stat(record.WorktreeGitDir); err != nil {
				t.Fatalf("expected partially deleted registration dir to survive interruption: %v", err)
			}
			persisted, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
			if err != nil {
				t.Fatalf("read persisted ownership record: %v", err)
			}
			if !persisted.RegistrationCleanupStarted {
				t.Fatalf("expected RegistrationCleanupStarted to be persisted before registration deletion")
			}

			// Restart LocalGit with condition cleared and assert full reclamation.
			var logs bytes.Buffer
			restarted, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
				Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			req.ScratchState = func(context.Context, string) (bool, bool, error) { return true, true, nil }
			totals2, err2 := restarted.SweepRetention(t.Context(), req)
			if err2 != nil {
				t.Fatalf("restarted SweepRetention() error = %v", err2)
			}
			if totals2.Attempts.Count != 1 || totals2.Ownership.Count != 1 {
				t.Fatalf("unexpected restart reclamation totals: %+v", totals2)
			}
			if _, err := os.Stat(record.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("registration dir still exists after restart: %v", err)
			}
			if _, err := os.Stat(WorkerScratchRoot(info.Path)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("job tmp still exists after restart: %v", err)
			}
			if !strings.Contains(logs.String(), "retired owned worktree after git removal failure") {
				t.Fatalf("expected reclamation log after restart, got:\n%s", logs.String())
			}
			if _, err := os.Stat(unrelatedGitDir); err != nil {
				t.Fatalf("unrelated operator registration was removed: %v", err)
			}

			// 2) Same interrupted registration boundary, but a replacement registration is installed at the same path:
			// restart must fail closed with ErrWorkspacePreserved and preserve the replacement and unrelated registrations.
			repIssue := Issue{ID: "wi_partial_reg_replaced", Identifier: "repo#1010"}
			repInfo, err := backend.Create(t.Context(), repIssue)
			if err != nil {
				t.Fatal(err)
			}
			repRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(repInfo.Path))
			if err != nil {
				t.Fatal(err)
			}
			breakWorktreeAdminHead(t, repRecord.WorktreeGitDir)
			backend.beforeRetentionRemoveEntry = func(path, name string) error {
				if filepath.Clean(path) == filepath.Clean(repRecord.WorktreeGitDir) && name == worktreeIdentityFileName {
					return errors.New("simulated stop before replacement registration")
				}
				return nil
			}
			repReq := RetentionRequest{
				Now: now,
				Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
					return map[string]time.Time{repIssue.ID: now.Add(-2 * time.Hour)}, nil
				},
			}
			if _, err := backend.SweepRetention(t.Context(), repReq); err == nil {
				t.Fatalf("expected interrupted registration deletion before replacement")
			}

			movedAside := filepath.Join(t.TempDir(), "moved-reg")
			if err := os.Rename(repRecord.WorktreeGitDir, movedAside); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(repRecord.WorktreeGitDir, 0o755); err != nil {
				t.Fatal(err)
			}

			restartedRepEmpty, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedRepEmpty.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			emptyTotals, emptyErr := restartedRepEmpty.SweepRetention(t.Context(), repReq)
			if !errors.Is(emptyErr, ErrWorkspacePreserved) {
				t.Fatalf("expected ErrWorkspacePreserved for empty replacement registration, got %v (totals=%+v)", emptyErr, emptyTotals)
			}
			if emptyTotals.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record on empty replacement registration: %+v", emptyTotals)
			}
			if _, err := os.Stat(repRecord.WorktreeGitDir); err != nil {
				t.Fatalf("empty replacement registration disappeared: %v", err)
			}

			foreignGitdir := filepath.Join(unrelatedPath, ".git") + "\n"
			if err := os.WriteFile(filepath.Join(repRecord.WorktreeGitDir, "gitdir"), []byte(foreignGitdir), 0o600); err != nil {
				t.Fatal(err)
			}
			restartedRep, err := NewLocalGit(LocalGitOptions{
				Root:       backend.root,
				SourceRoot: backend.sourceRoot,
				AutoBranch: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			restartedRep.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
			repTotals, repErr := restartedRep.SweepRetention(t.Context(), repReq)
			if !errors.Is(repErr, ErrWorkspacePreserved) {
				t.Fatalf("expected ErrWorkspacePreserved for replacement registration, got %v (totals=%+v)", repErr, repTotals)
			}
			if repTotals.Ownership.Count != 0 {
				t.Fatalf("dropped ownership record on replacement registration: %+v", repTotals)
			}
			gotGitdir, err := os.ReadFile(filepath.Join(repRecord.WorktreeGitDir, "gitdir"))
			if err != nil || string(gotGitdir) != foreignGitdir {
				t.Fatalf("replacement registration gitdir lost: got=%q err=%v", string(gotGitdir), err)
			}
			if _, err := os.Stat(unrelatedGitDir); err != nil {
				t.Fatalf("unrelated operator registration was removed during replacement check: %v", err)
			}
			if _, err := os.Stat(filepath.Join(unrelatedPath, "README.md")); err != nil {
				t.Fatalf("unrelated operator worktree content was removed: %v", err)
			}
		})
	})

	t.Run("bounds ownership registry discovery and validation per pass and reaches remaining records on later passes", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		sourceCommonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
		if err != nil {
			t.Fatal(err)
		}
		totalRecords := maxOwnershipRegistryScans + 5
		completedAt := make(map[string]time.Time, totalRecords)
		for i := range totalRecords {
			issue := Issue{ID: fmt.Sprintf("wi_bounded_%03d", i), Identifier: fmt.Sprintf("repo#%d", 2000+i)}
			key := issueKey(issue)
			wsPath := filepath.Join(backend.root, key)
			retentionFixture(t, filepath.Join(WorkerScratchRoot(wsPath), "job.tmp"), now.Add(-2*time.Hour))
			record := cleanupOwnershipRecord{
				Schema:          cleanupOwnershipSchema,
				Path:            wsPath,
				Key:             key,
				IssueID:         issue.ID,
				Identifier:      issue.Identifier,
				SourceCommonDir: sourceCommonDir,
			}
			if err := backend.writeOwnershipRecord(record); err != nil {
				t.Fatal(err)
			}
			completedAt[issue.ID] = now.Add(-2 * time.Hour)
		}

		var registryPages []int
		backend.onRetentionDirPage = func(dir string, count int) {
			if dir == cleanupOwnershipRegistryDir {
				registryPages = append(registryPages, count)
			}
		}

		var pass1Issues, pass2Issues []Issue
		makeReq := func(dst *[]Issue) RetentionRequest {
			return RetentionRequest{
				Now: now,
				Completed: func(_ context.Context, issues []Issue) (map[string]time.Time, error) {
					*dst = append(*dst, issues...)
					return completedAt, nil
				},
			}
		}

		totals1, err := backend.SweepRetention(t.Context(), makeReq(&pass1Issues))
		if err != nil {
			t.Fatalf("pass 1 error = %v", err)
		}
		if len(registryPages) != 1 || registryPages[0] != maxOwnershipRegistryScans {
			t.Fatalf("pass 1 enumerated %v registry entries, want [%d]", registryPages, maxOwnershipRegistryScans)
		}
		if len(pass1Issues) != maxOwnershipRegistryScans {
			t.Fatalf("pass 1 discovered %d ownership records, want bounded %d", len(pass1Issues), maxOwnershipRegistryScans)
		}
		if totals1.Attempts.Count != maxOwnershipRegistryScans || totals1.Ownership.Count != maxOwnershipRegistryScans {
			t.Fatalf("pass 1 unexpected totals: %+v", totals1)
		}

		totals2, err := backend.SweepRetention(t.Context(), makeReq(&pass2Issues))
		if err != nil {
			t.Fatalf("pass 2 error = %v", err)
		}
		wantRemaining := totalRecords - maxOwnershipRegistryScans
		if len(registryPages) != 2 || registryPages[1] > maxOwnershipRegistryScans {
			t.Fatalf("pass 2 enumerated %v registry entries, want <= %d", registryPages, maxOwnershipRegistryScans)
		}
		if len(pass2Issues) != wantRemaining {
			t.Fatalf("pass 2 discovered %d remaining records, want %d", len(pass2Issues), wantRemaining)
		}
		if totals2.Attempts.Count != wantRemaining || totals2.Ownership.Count != wantRemaining {
			t.Fatalf("pass 2 unexpected totals: %+v", totals2)
		}

		seen := make(map[string]bool, totalRecords)
		for _, issue := range append(pass1Issues, pass2Issues...) {
			seen[issue.ID] = true
		}
		if len(seen) != totalRecords {
			t.Fatalf("across two passes reached %d unique records, want %d", len(seen), totalRecords)
		}
	})

	t.Run("attempt discovery fails closed on unreadable or mismatched ownership record", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			corrupt     func(t *testing.T, backend *LocalGit, info Info) string
			verifyAfter func(t *testing.T, backend *LocalGit, info Info)
		}{
			{
				name: "mismatched source common dir",
				corrupt: func(t *testing.T, backend *LocalGit, info Info) string {
					otherSource := initSourceRepo(t)
					otherCommon, err := gitCommonDir(t.Context(), otherSource)
					if err != nil {
						t.Fatal(err)
					}
					record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
					if err != nil {
						t.Fatal(err)
					}
					record.SourceCommonDir = otherCommon
					if err := backend.writeOwnershipRecord(record); err != nil {
						t.Fatal(err)
					}
					return filepath.Join(info.Path, "unpublished.txt")
				},
			},
			{
				name: "unreadable corrupt ownership record",
				corrupt: func(t *testing.T, backend *LocalGit, info Info) string {
					recPath := filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))
					if err := os.WriteFile(recPath, []byte("{corrupt-json"), 0o600); err != nil {
						t.Fatal(err)
					}
					return filepath.Join(info.Path, "unpublished.txt")
				},
			},
			{
				name: "absent ownership record on same-repository operator worktree",
				corrupt: func(t *testing.T, backend *LocalGit, info Info) string {
					runGit(t, backend.sourceRoot, "worktree", "remove", "--force", info.Path)
					if err := backend.removeOwnershipRecord(info.Path); err != nil {
						t.Fatal(err)
					}
					runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator/attempt-shaped", info.Path, "HEAD")
					operatorFile := filepath.Join(info.Path, "operator.txt")
					retentionFixture(t, operatorFile, now.Add(-2*time.Hour))
					return operatorFile
				},
				verifyAfter: func(t *testing.T, backend *LocalGit, info Info) {
					gitDir, ok, err := readLinkedWorktreeGitDir(info.Path)
					if err != nil || !ok {
						t.Fatalf("operator worktree .git missing after sweep: ok=%v err=%v", ok, err)
					}
					if _, err := os.Stat(gitDir); err != nil {
						t.Fatalf("operator worktree registration was removed: %v", err)
					}
					if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.Base(info.Path)) {
						t.Fatalf("operator worktree missing from git worktree list: %s", list)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				attempt := AttemptWorkspace{
					Organization: "org_first",
					Project:      "prj_example",
					Attempt:      "attempt_55555555555555555555555555555555",
				}
				issue := Issue{ID: "wi_attempt_mismatch", Identifier: "prj_example#555", AttemptWorkspace: attempt}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				keep := filepath.Join(info.Path, "unpublished.txt")
				retentionFixture(t, keep, now.Add(-2*time.Hour))
				execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
				execFile := filepath.Join(execDir, "worker-1", "scratch.txt")
				retentionFixture(t, execFile, now.Add(-2*time.Hour))
				if err := os.Chtimes(info.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
					t.Fatal(err)
				}
				keep = tc.corrupt(t, backend, info)

				totals, err := backend.SweepRetention(t.Context(), RetentionRequest{
					Now:          now,
					Organization: "org_first",
					Project:      "prj_example",
				})
				if err == nil {
					t.Fatalf("expected ownership verification error, got nil (totals=%+v)", totals)
				}
				if totals.Workspaces.Count != 0 || totals.Attempts.Count != 0 || totals.Ownership.Count != 0 {
					t.Fatalf("unexpected removals on invalid attempt ownership record: %+v", totals)
				}
				if _, err := os.Stat(keep); err != nil {
					t.Fatalf("checkout content was removed despite invalid ownership record: %v", err)
				}
				if _, err := os.Stat(execFile); err != nil {
					t.Fatalf("sibling execution dir was removed despite invalid ownership record: %v", err)
				}
				if tc.verifyAfter != nil {
					tc.verifyAfter(t, backend, info)
				}
			})
		}
	})

	t.Run("preserves sibling execution dir across root page boundaries while checkout is held", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		heldAttempt := AttemptWorkspace{
			Organization: "org_first",
			Project:      "prj_example",
			Attempt:      "attempt_66666666666666666666666666666666",
		}
		heldIssue := Issue{ID: "wi_held_paged", Identifier: "prj_example#666", AttemptWorkspace: heldAttempt}
		heldInfo, err := backend.Create(t.Context(), heldIssue)
		if err != nil {
			t.Fatal(err)
		}
		heldExecDir := filepath.Join(backend.root, heldAttempt.Key()+"-execution")
		heldExecFile := filepath.Join(heldExecDir, "worker-1", "state.txt")
		retentionFixture(t, heldExecFile, now.Add(-2*time.Hour))
		if err := os.Chtimes(heldInfo.Path, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(heldExecDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		releaseSession, err := HoldSession(t.Context(), heldInfo.Path)
		if err != nil {
			t.Fatal(err)
		}
		sessionReleased := false
		t.Cleanup(func() {
			if !sessionReleased {
				releaseSession()
			}
		})

		otherCount := maxAttemptRootScans + 20
		otherExecDirs := make([]string, 0, otherCount)
		for i := range otherCount {
			attempt := AttemptWorkspace{
				Organization: "org_first",
				Project:      "prj_example",
				Attempt:      fmt.Sprintf("attempt_%032x", 0x7000+i),
			}
			execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
			retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
			if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			otherExecDirs = append(otherExecDirs, execDir)
		}

		req := RetentionRequest{Now: now, Organization: "org_first", Project: "prj_example"}
		for pass := 1; pass <= 8; pass++ {
			if _, err := backend.SweepRetention(t.Context(), req); err != nil {
				t.Fatalf("held pass %d error = %v", pass, err)
			}
			if _, err := os.Stat(heldExecFile); err != nil {
				t.Fatalf("pass %d removed held sibling execution dir across page boundary: %v", pass, err)
			}
		}
		for _, execDir := range otherExecDirs {
			if _, err := os.Stat(execDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unrelated orphan execution dir still exists after bounded passes: %s (%v)", execDir, err)
			}
		}

		releaseSession()
		sessionReleased = true
		for pass := 1; pass <= 4; pass++ {
			if _, err := backend.SweepRetention(t.Context(), req); err != nil {
				t.Fatalf("post-release pass %d error = %v", pass, err)
			}
			_, wsErr := os.Stat(heldInfo.Path)
			_, execErr := os.Stat(heldExecDir)
			if errors.Is(wsErr, fs.ErrNotExist) && errors.Is(execErr, fs.ErrNotExist) {
				break
			}
		}
		if _, err := os.Stat(heldInfo.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("released checkout still exists: %v", err)
		}
		if _, err := os.Stat(heldExecDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("released sibling execution dir still exists: %v", err)
		}
	})

	t.Run("preserves broken-HEAD checkout when unpublished content or missing publication evidence prevents safe fallback", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			attachOrigin     bool
			skipWindows      bool
			withEligiblePeer bool
			prepareRepo      func(t *testing.T, backend *LocalGit)
			mutate           func(t *testing.T, backend *LocalGit, info Info) string
			verifyAfter      func(t *testing.T, backend *LocalGit, info Info, record cleanupOwnershipRecord)
		}{
			{
				name:         "untracked unpublished file",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "unpublished.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name:             "ignored file outside runtime scratch",
				attachOrigin:     true,
				withEligiblePeer: true,
				prepareRepo: func(t *testing.T, backend *LocalGit) {
					gitignorePath := filepath.Join(backend.sourceRoot, ".gitignore")
					existing, err := os.ReadFile(gitignorePath)
					if err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
					if err := os.WriteFile(gitignorePath, append(existing, []byte("notes.local\n")...), 0o600); err != nil {
						t.Fatal(err)
					}
					runGit(t, backend.sourceRoot, "add", ".gitignore")
					runGit(t, backend.sourceRoot, "commit", "-m", "ignore notes.local")
				},
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "notes.local")
					if err := os.WriteFile(keep, []byte("operator local notes\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return keep
				},
				verifyAfter: func(t *testing.T, backend *LocalGit, info Info, _ cleanupOwnershipRecord) {
					got, err := os.ReadFile(filepath.Join(info.Path, "notes.local"))
					if err != nil || string(got) != "operator local notes\n" {
						t.Fatalf("ignored file outside runtime scratch lost or changed: content=%q err=%v", string(got), err)
					}
					if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(info.Path)) {
						t.Fatalf("worktree registration missing after preserving ignored file:\n%s", list)
					}
				},
			},
			{
				name:         "untracked .detent/lessons.md",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, ".detent", "lessons.md")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					return keep
				},
			},
			{
				name:         "modified tracked file",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "README.md")
					if err := os.WriteFile(keep, []byte("unpublished local edit\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return keep
				},
			},
			{
				name:         "staged-only edit with working tree restored",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "README.md")
					original, err := os.ReadFile(keep)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(keep, []byte("staged only edit\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					runGit(t, info.Path, "add", "README.md")
					if err := os.WriteFile(keep, original, 0o600); err != nil {
						t.Fatal(err)
					}
					return keep
				},
				verifyAfter: func(t *testing.T, backend *LocalGit, _ Info, record cleanupOwnershipRecord) {
					indexPath := filepath.Join(record.WorktreeGitDir, "index")
					stageOut, err := gitexec.WithEnv(t.Context(), backend.sourceRoot, []string{"GIT_INDEX_FILE=" + indexPath}, "ls-files", "--stage", "README.md")
					if err != nil {
						t.Fatalf("inspect preserved worktree index: %v", err)
					}
					fields := strings.Fields(stageOut)
					if len(fields) < 2 {
						t.Fatalf("unexpected ls-files --stage output: %q", stageOut)
					}
					got := runGit(t, backend.sourceRoot, "cat-file", "blob", fields[1])
					if got != "staged only edit\n" {
						t.Fatalf("staged README.md content = %q, want %q", got, "staged only edit\n")
					}
				},
			},
			{
				name:         "deleted tracked file",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					if err := os.Remove(filepath.Join(info.Path, "README.md")); err != nil {
						t.Fatal(err)
					}
					return info.Path
				},
			},
			{
				name:         "executable bit changed",
				attachOrigin: true,
				skipWindows:  true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "README.md")
					if err := os.Chmod(keep, 0o755); err != nil {
						t.Fatal(err)
					}
					return keep
				},
			},
			{
				name:         "unpushed commit on branch",
				attachOrigin: true,
				mutate: func(t *testing.T, _ *LocalGit, info Info) string {
					keep := filepath.Join(info.Path, "committed.txt")
					retentionFixture(t, keep, now.Add(-2*time.Hour))
					runGit(t, info.Path, "add", "committed.txt")
					runGit(t, info.Path, "commit", "-m", "unpushed commit")
					return keep
				},
			},
			{
				name:         "no remote publication evidence",
				attachOrigin: false,
				mutate: func(_ *testing.T, _ *LocalGit, info Info) string {
					return filepath.Join(info.Path, "README.md")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if tc.skipWindows && runtime.GOOS == "windows" {
					t.Skip("POSIX executable bit check is Unix-only")
				}
				backend := retentionBackend(t)
				if tc.prepareRepo != nil {
					tc.prepareRepo(t, backend)
				}
				if tc.attachOrigin {
					attachBareOrigin(t, backend.sourceRoot)
				}
				issue := Issue{ID: "wi_unpub_fallback", Identifier: "repo#1009"}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
				if err != nil {
					t.Fatal(err)
				}
				keep := tc.mutate(t, backend, info)
				breakWorktreeAdminHead(t, record.WorktreeGitDir)

				completed := map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}
				var peerInfo Info
				wantRemoved := 0
				if tc.withEligiblePeer {
					peerIssue := Issue{ID: "wi_unpub_fallback_peer", Identifier: "repo#1010"}
					peerInfo, err = backend.Create(t.Context(), peerIssue)
					if err != nil {
						t.Fatal(err)
					}
					completed[peerIssue.ID] = now.Add(-2 * time.Hour)
					wantRemoved = 1
				}

				restarted, err := NewLocalGit(LocalGitOptions{
					Root:       backend.root,
					SourceRoot: backend.sourceRoot,
					AutoBranch: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

				totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
					Now: now,
					Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
						return completed, nil
					},
				})
				if !errors.Is(err, ErrWorkspacePreserved) {
					t.Fatalf("expected ErrWorkspacePreserved, got %v (totals=%+v)", err, totals)
				}
				if totals.Workspaces.Count != wantRemoved || totals.Ownership.Count != wantRemoved {
					t.Fatalf("unexpected removals when publication evidence unavailable: got %+v, want %d", totals, wantRemoved)
				}
				if tc.withEligiblePeer {
					if _, err := os.Stat(peerInfo.Path); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("independent eligible checkout was not retired: %v", err)
					}
				}
				if _, err := os.Stat(keep); err != nil {
					t.Fatalf("unpublished content was not preserved: %v", err)
				}
				if _, err := os.Stat(record.WorktreeGitDir); err != nil {
					t.Fatalf("worktree registration was removed despite preserving checkout: %v", err)
				}
				if tc.verifyAfter != nil {
					tc.verifyAfter(t, backend, info, record)
				}
			})
		}
	})

	t.Run("preserves large-blob early mismatch without blocking independent job", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		const blobSize = 2 * 1024 * 1024
		published := bytes.Repeat([]byte("A"), blobSize)
		if err := os.WriteFile(filepath.Join(backend.sourceRoot, "large.bin"), published, 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, backend.sourceRoot, "add", "large.bin")
		runGit(t, backend.sourceRoot, "commit", "-m", "add large blob")
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		issue1 := Issue{ID: "wi_large_1", Identifier: "repo#1031"}
		issue2 := Issue{ID: "wi_large_2", Identifier: "repo#1032"}
		info1, err := backend.Create(t.Context(), issue1)
		if err != nil {
			t.Fatal(err)
		}
		info2, err := backend.Create(t.Context(), issue2)
		if err != nil {
			t.Fatal(err)
		}
		rec1, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info1.Path))
		if err != nil {
			t.Fatal(err)
		}
		rec2, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info2.Path))
		if err != nil {
			t.Fatal(err)
		}
		scratch2, err := PrepareWorkerScratch(t.Context(), info2.Path)
		if err != nil {
			t.Fatal(err)
		}
		retentionFixture(t, filepath.Join(scratch2, "job2.tmp"), now.Add(-2*time.Hour))

		modified := append([]byte{'B'}, published[1:]...)
		largePath := filepath.Join(info1.Path, "large.bin")
		if err := os.WriteFile(largePath, modified, 0o600); err != nil {
			t.Fatal(err)
		}
		breakWorktreeAdminHead(t, rec1.WorktreeGitDir)

		restarted, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

		totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{
					issue1.ID: now.Add(-2 * time.Hour),
					issue2.ID: now.Add(-2 * time.Hour),
				}, nil
			},
			ScratchState: func(context.Context, string) (bool, bool, error) { return true, true, nil },
		})
		if !errors.Is(err, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for large-blob mismatch, got %v (totals=%+v)", err, totals)
		}
		got, readErr := os.ReadFile(largePath)
		if readErr != nil {
			t.Fatalf("modified large blob was not preserved: %v", readErr)
		}
		if len(got) != blobSize || got[0] != 'B' {
			t.Fatalf("preserved large blob was altered: len=%d first=%q", len(got), got[:1])
		}
		if _, err := os.Stat(rec1.WorktreeGitDir); err != nil {
			t.Fatalf("job 1 worktree registration was removed despite large-blob mismatch: %v", err)
		}
		if _, err := os.Stat(info2.Path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("independent job 2 checkout was not retired: %v", err)
		}
		if _, err := os.Stat(WorkerScratchRoot(info2.Path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("independent job 2 scratch was not retired: %v", err)
		}
		if _, err := os.Stat(rec2.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("independent job 2 registration was not retired: %v", err)
		}
		if totals.Workspaces.Count != 1 || totals.Attempts.Count != 1 || totals.Ownership.Count != 1 {
			t.Fatalf("unexpected totals after large-blob mismatch and job 2 retirement: %+v", totals)
		}
	})

	t.Run("preserves registered nonterminal and lookup-failed attempt scratch beneath expired checkout", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			inCheckout bool
		}{
			{name: "external scratch", inCheckout: false},
			{name: "in-checkout legacy scratch", inCheckout: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				attachBareOrigin(t, backend.sourceRoot)
				t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

				issue := Issue{ID: "wi_scratch_state", Identifier: "repo#1015"}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				var scratchPath, scratchRoot string
				if tc.inCheckout {
					scratchRoot = filepath.Join(info.Path, filepath.FromSlash(workerScratchRelativePath))
					scratchPath = filepath.Join(scratchRoot, "attempt-legacy-active")
				} else {
					scratchRoot = WorkerScratchRoot(info.Path)
					scratchPath, err = PrepareWorkerScratch(t.Context(), info.Path)
					if err != nil {
						t.Fatal(err)
					}
				}
				scratchFile := filepath.Join(scratchPath, "job.tmp")
				retentionFixture(t, scratchFile, now.Add(-2*time.Hour))
				if err := os.Chtimes(scratchPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
					t.Fatal(err)
				}

				var stateRegistered, stateTerminal bool
				var stateErr error
				makeReq := func(at time.Time) RetentionRequest {
					return RetentionRequest{
						Now: at,
						Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
							return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
						},
						ScratchState: func(_ context.Context, path string) (bool, bool, error) {
							if filepath.Clean(path) == filepath.Clean(scratchPath) {
								return stateRegistered, stateTerminal, stateErr
							}
							return false, true, nil
						},
					}
				}

				// Pass 1: registered nonterminal attempt with no live PID.
				stateRegistered, stateTerminal, stateErr = true, false, nil
				totals1, err1 := backend.SweepRetention(t.Context(), makeReq(now))
				if err1 != nil {
					t.Fatalf("pass 1 error = %v", err1)
				}
				wantWorkspacesPass1 := 1
				if tc.inCheckout {
					wantWorkspacesPass1 = 0
				}
				if totals1.Workspaces.Count != wantWorkspacesPass1 || totals1.Attempts.Count != 0 || totals1.Ownership.Count != 0 {
					t.Fatalf("pass 1 unexpected totals: %+v", totals1)
				}
				if tc.inCheckout {
					if _, err := os.Stat(info.Path); err != nil {
						t.Fatalf("pass 1 removed containing checkout while in-checkout attempt was nonterminal: %v", err)
					}
				}
				if _, err := os.Stat(scratchFile); err != nil {
					t.Fatalf("pass 1 removed registered nonterminal attempt scratch: %v", err)
				}
				if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
					t.Fatalf("pass 1 dropped ownership record while attempt scratch was nonterminal: %v", err)
				}

				// Pass 2: ScratchState lookup fails; attempt scratch, ownership record, and (for in-checkout) containing checkout still survive.
				stateRegistered, stateTerminal, stateErr = false, false, errors.New("scratch state unavailable")
				totals2, err2 := backend.SweepRetention(t.Context(), makeReq(now.Add(initialRetentionFailureBackoff+time.Minute)))
				if err2 == nil {
					t.Fatalf("pass 2 expected ScratchState error, got nil (totals=%+v)", totals2)
				}
				if totals2.Workspaces.Count != 0 || totals2.Attempts.Count != 0 || totals2.Ownership.Count != 0 {
					t.Fatalf("pass 2 unexpected removals on ScratchState error: %+v", totals2)
				}
				if tc.inCheckout {
					if _, err := os.Stat(info.Path); err != nil {
						t.Fatalf("pass 2 removed containing checkout when ScratchState failed: %v", err)
					}
				}
				if _, err := os.Stat(scratchFile); err != nil {
					t.Fatalf("pass 2 removed attempt scratch when ScratchState failed: %v", err)
				}
				if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
					t.Fatalf("pass 2 dropped ownership record when ScratchState failed: %v", err)
				}

				// Pass 3: ScratchState lookup is absent; attempt scratch, ownership record, and (for in-checkout) containing checkout still survive.
				missingLookupReq := makeReq(now.Add(4 * initialRetentionFailureBackoff))
				missingLookupReq.ScratchState = nil
				totals3Missing, err3Missing := backend.SweepRetention(t.Context(), missingLookupReq)
				if err3Missing != nil {
					t.Fatalf("pass 3 (missing ScratchState) error = %v", err3Missing)
				}
				if totals3Missing.Workspaces.Count != 0 || totals3Missing.Attempts.Count != 0 || totals3Missing.Ownership.Count != 0 {
					t.Fatalf("pass 3 (missing ScratchState) unexpected removals: %+v", totals3Missing)
				}
				if tc.inCheckout {
					if _, err := os.Stat(info.Path); err != nil {
						t.Fatalf("pass 3 removed containing checkout when ScratchState was absent: %v", err)
					}
				}
				if _, err := os.Stat(scratchFile); err != nil {
					t.Fatalf("pass 3 removed attempt scratch when ScratchState was absent: %v", err)
				}
				if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); err != nil {
					t.Fatalf("pass 3 dropped ownership record when ScratchState was absent: %v", err)
				}

				// Pass 4: ScratchState authorizes terminal cleanup; attempt scratch, parent, checkout (if remaining), and ownership record retire.
				stateRegistered, stateTerminal, stateErr = true, true, nil
				totals3, err3 := backend.SweepRetention(t.Context(), makeReq(now.Add(12*initialRetentionFailureBackoff)))
				if err3 != nil {
					t.Fatalf("pass 3 error = %v", err3)
				}
				wantWorkspacesPass3 := 0
				if tc.inCheckout {
					wantWorkspacesPass3 = 1
				}
				if totals3.Workspaces.Count != wantWorkspacesPass3 || totals3.Attempts.Count != 1 || totals3.Ownership.Count != 1 {
					t.Fatalf("pass 3 unexpected totals: %+v", totals3)
				}
				if _, err := os.Stat(info.Path); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 3 did not retire checkout after terminal authorization: %v", err)
				}
				if _, err := os.Stat(scratchRoot); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 3 did not retire scratch root after terminal authorization: %v", err)
				}
				if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("pass 3 did not retire ownership record after scratch cleanup: %v", err)
				}
			})
		}
	})

	t.Run("bounds attempt root directory enumeration per pass and reaches remaining entries on later passes", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })
		totalDirs := maxAttemptRootScans + 10
		execDirs := make([]string, 0, totalDirs)
		scratchDirs := make([]string, 0, totalDirs)
		scratchGroup := workerScratchGroup(backend.root)
		for i := range totalDirs {
			attempt := AttemptWorkspace{
				Organization: "org_first",
				Project:      "prj_example",
				Attempt:      fmt.Sprintf("attempt_%032x", i+1),
			}
			execDir := filepath.Join(backend.root, attempt.Key()+"-execution")
			retentionFixture(t, filepath.Join(execDir, "worker-1", "scratch.txt"), now.Add(-2*time.Hour))
			if err := os.Chtimes(execDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			execDirs = append(execDirs, execDir)

			scratchParent := filepath.Join(scratchGroup, fmt.Sprintf("orphan-ws-%03d", i))
			scratchAttempt := filepath.Join(scratchParent, fmt.Sprintf("attempt-orphan-%03d", i))
			retentionFixture(t, filepath.Join(scratchAttempt, "job.tmp"), now.Add(-2*time.Hour))
			if err := os.Chtimes(scratchAttempt, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			scratchDirs = append(scratchDirs, scratchAttempt)
		}

		var rootPages []int
		var scratchGroupPages []int
		var passRootCalls int
		backend.onRetentionDirPage = func(dir string, count int) {
			switch dir {
			case ".":
				passRootCalls++
				rootPages = append(rootPages, count)
			case scratchGroup:
				scratchGroupPages = append(scratchGroupPages, count)
			}
		}

		req := RetentionRequest{
			Now:          now,
			Organization: "org_first",
			Project:      "prj_example",
			ScratchState: func(context.Context, string) (bool, bool, error) {
				return false, true, nil
			},
		}
		for pass := 1; pass <= 8; pass++ {
			passRootCalls = 0
			if _, err := backend.SweepRetention(t.Context(), req); err != nil {
				t.Fatalf("pass %d error = %v", pass, err)
			}
			if passRootCalls != 1 {
				t.Fatalf("pass %d enumerated root %d times, want 1", pass, passRootCalls)
			}
			remaining := 0
			for _, d := range execDirs {
				if _, err := os.Stat(d); err == nil {
					remaining++
				}
			}
			for _, d := range scratchDirs {
				if _, err := os.Stat(d); err == nil {
					remaining++
				}
			}
			if remaining == 0 {
				break
			}
		}
		if len(rootPages) < 2 {
			t.Fatalf("expected multiple bounded root enumeration passes, got %v", rootPages)
		}
		for idx, pageSize := range rootPages {
			if pageSize > maxAttemptRootScans {
				t.Fatalf("pass %d enumerated %d root entries, exceeds bound %d (pages=%v)", idx+1, pageSize, maxAttemptRootScans, rootPages)
			}
		}
		if len(scratchGroupPages) < 2 {
			t.Fatalf("expected multiple bounded scratch group enumeration passes, got %v", scratchGroupPages)
		}
		for idx, pageSize := range scratchGroupPages {
			if pageSize > maxAttemptRootScans {
				t.Fatalf("pass %d enumerated %d scratch group entries, exceeds bound %d (pages=%v)", idx+1, pageSize, maxAttemptRootScans, scratchGroupPages)
			}
		}
		for _, execDir := range execDirs {
			if _, err := os.Stat(execDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("attempt execution dir still exists after bounded passes: %s (%v)", execDir, err)
			}
		}
		for _, scratchDir := range scratchDirs {
			if _, err := os.Stat(scratchDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("external scratch attempt dir still exists after bounded passes: %s (%v)", scratchDir, err)
			}
		}
	})

	t.Run("bounds scratch child enumeration and lookups per pass under a single parent with many retries", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		t.Cleanup(func() { _ = os.RemoveAll(workerScratchGroup(backend.root)) })

		issue := Issue{ID: "wi_many_retries", Identifier: "repo#1020"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		scratchRoot := filepath.Clean(WorkerScratchRoot(info.Path))
		totalAttempts := maxScratchChildScans + 10
		attemptDirs := make([]string, 0, totalAttempts)
		for i := range totalAttempts {
			attemptDir := filepath.Join(scratchRoot, fmt.Sprintf("attempt-retry-%03d", i))
			retentionFixture(t, filepath.Join(attemptDir, "job.tmp"), now.Add(-2*time.Hour))
			if err := os.Chtimes(attemptDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			attemptDirs = append(attemptDirs, attemptDir)
		}

		var childPages []int
		backend.onRetentionDirPage = func(dir string, count int) {
			if filepath.Clean(dir) == scratchRoot {
				childPages = append(childPages, count)
			}
		}

		var passStateLookups int
		var passScratchScans int
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			if strings.HasPrefix(filepath.Clean(path), scratchRoot+string(filepath.Separator)) {
				passScratchScans++
			}
			return nil, nil
		}

		req := RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
			},
			ScratchState: func(context.Context, string) (bool, bool, error) {
				passStateLookups++
				return true, true, nil
			},
		}

		for pass := 1; pass <= 4; pass++ {
			passStateLookups = 0
			passScratchScans = 0
			if _, err := backend.SweepRetention(t.Context(), req); err != nil {
				t.Fatalf("pass %d error = %v", pass, err)
			}
			if passStateLookups > maxScratchChildScans {
				t.Fatalf("pass %d performed %d ScratchState lookups, exceeds bound %d", pass, passStateLookups, maxScratchChildScans)
			}
			if passScratchScans > maxScratchChildScans {
				t.Fatalf("pass %d performed %d scratch process scans, exceeds bound %d", pass, passScratchScans, maxScratchChildScans)
			}
			if _, err := os.Stat(scratchRoot); errors.Is(err, fs.ErrNotExist) {
				break
			}
		}
		if len(childPages) < 2 {
			t.Fatalf("expected multiple bounded child pages for single parent, got %v", childPages)
		}
		for idx, pageSize := range childPages {
			if pageSize > maxScratchChildScans {
				t.Fatalf("child page %d enumerated %d attempts, exceeds bound %d (pages=%v)", idx+1, pageSize, maxScratchChildScans, childPages)
			}
		}
		for _, attemptDir := range attemptDirs {
			if _, err := os.Stat(attemptDir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("attempt scratch dir still exists after bounded passes: %s (%v)", attemptDir, err)
			}
		}
		if _, err := os.Stat(scratchRoot); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("scratch parent still exists after bounded passes: %v", err)
		}
		if _, err := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ownership record still exists after bounded passes: %v", err)
		}
	})

	t.Run("preserves detached HEAD checkout with unpublished commit and revert after restart", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name             string
			workspaceSession bool
			removeAdminHead  bool
			reflogMode       string
		}{
			{name: "workspace session", workspaceSession: true},
			{name: "issue checkout", workspaceSession: false},
			{name: "workspace session with missing admin HEAD", workspaceSession: true, removeAdminHead: true},
			{name: "issue checkout with missing admin HEAD", workspaceSession: false, removeAdminHead: true},
			{name: "workspace session with missing admin HEAD and missing logs dir", workspaceSession: true, removeAdminHead: true, reflogMode: "missing-logs-dir"},
			{name: "issue checkout with missing admin HEAD and missing reflog", workspaceSession: false, removeAdminHead: true, reflogMode: "missing-reflog"},
			{name: "issue checkout with missing admin HEAD and empty reflog", workspaceSession: false, removeAdminHead: true, reflogMode: "empty-reflog"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				attachBareOrigin(t, backend.sourceRoot)

				issue := Issue{
					ID:               "wi_detached_revert",
					Identifier:       "repo#1041",
					WorkspaceSession: tc.workspaceSession,
				}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
				if err != nil {
					t.Fatal(err)
				}
				runGit(t, info.Path, "checkout", "--detach", "HEAD")
				tempFile := filepath.Join(info.Path, "detached-note.txt")
				if err := os.WriteFile(tempFile, []byte("unpublished detached commit\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, info.Path, "add", "detached-note.txt")
				runGit(t, info.Path, "commit", "-m", "unpublished detached commit")
				firstCommit := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
				runGit(t, info.Path, "revert", "--no-edit", "HEAD")
				detachedTip := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD"))
				if detachedTip == firstCommit {
					t.Fatalf("expected revert commit to advance detached HEAD past %s", firstCommit)
				}
				if tc.removeAdminHead {
					breakWorktreeAdminHead(t, record.WorktreeGitDir)
				}
				switch tc.reflogMode {
				case "missing-logs-dir":
					if err := os.RemoveAll(filepath.Join(record.WorktreeGitDir, "logs")); err != nil {
						t.Fatal(err)
					}
				case "missing-reflog":
					if err := os.Remove(filepath.Join(record.WorktreeGitDir, "logs", "HEAD")); err != nil {
						t.Fatal(err)
					}
				case "empty-reflog":
					if err := os.WriteFile(filepath.Join(record.WorktreeGitDir, "logs", "HEAD"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				restarted, err := NewLocalGit(LocalGitOptions{
					Root:       backend.root,
					SourceRoot: backend.sourceRoot,
					AutoBranch: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

				totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
					Now: now,
					Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
						return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
					},
				})
				if !errors.Is(err, ErrWorkspacePreserved) {
					t.Fatalf("expected ErrWorkspacePreserved for unpublished detached HEAD, got %v (totals=%+v)", err, totals)
				}
				if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
					t.Fatalf("unexpected removals for unpublished detached HEAD: %+v", totals)
				}
				if _, err := os.Stat(info.Path); err != nil {
					t.Fatalf("detached checkout was not preserved: %v", err)
				}
				if _, err := os.Stat(record.WorktreeGitDir); err != nil {
					t.Fatalf("detached worktree registration was removed: %v", err)
				}
				if tc.reflogMode == "" {
					reflogData, err := os.ReadFile(filepath.Join(record.WorktreeGitDir, "logs", "HEAD"))
					if err != nil {
						t.Fatalf("detached worktree reflog was not preserved: %v", err)
					}
					if !strings.Contains(string(reflogData), firstCommit) || !strings.Contains(string(reflogData), detachedTip) {
						t.Fatalf("detached worktree reflog missing commits %s / %s:\n%s", firstCommit, detachedTip, string(reflogData))
					}
				}
				if !tc.removeAdminHead {
					if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD")); got != detachedTip {
						t.Fatalf("detached HEAD = %s, want %s", got, detachedTip)
					}
					if got := strings.TrimSpace(runGit(t, info.Path, "rev-parse", "HEAD~1")); got != firstCommit {
						t.Fatalf("detached HEAD~1 = %s, want %s", got, firstCommit)
					}
				}
			})
		}
	})

	t.Run("honors git path conversion rules for eol=crlf checkouts", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			editContent string
			wantRemoved bool
		}{
			{name: "clean CRLF checkout retires", wantRemoved: true},
			{name: "edited CRLF checkout is preserved", editContent: "line1\r\nline2 edited\r\n", wantRemoved: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := retentionBackend(t)
				if err := os.WriteFile(filepath.Join(backend.sourceRoot, ".gitattributes"), []byte("*.txt text eol=crlf\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(backend.sourceRoot, "notes.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runGit(t, backend.sourceRoot, "add", ".gitattributes", "notes.txt")
				runGit(t, backend.sourceRoot, "commit", "-m", "add crlf attributes and multiline file")
				attachBareOrigin(t, backend.sourceRoot)

				issue := Issue{ID: "wi_crlf_conversion", Identifier: "repo#1042"}
				info, err := backend.Create(t.Context(), issue)
				if err != nil {
					t.Fatal(err)
				}
				record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
				if err != nil {
					t.Fatal(err)
				}
				notesPath := filepath.Join(info.Path, "notes.txt")
				checkedOut, err := os.ReadFile(notesPath)
				if err != nil {
					t.Fatal(err)
				}
				if string(checkedOut) != "line1\r\nline2\r\n" {
					t.Fatalf("checked out notes.txt = %q, want CRLF content", string(checkedOut))
				}
				if tc.editContent != "" {
					if err := os.WriteFile(notesPath, []byte(tc.editContent), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				breakWorktreeAdminHead(t, record.WorktreeGitDir)

				restarted, err := NewLocalGit(LocalGitOptions{
					Root:       backend.root,
					SourceRoot: backend.sourceRoot,
					AutoBranch: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

				totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
					Now: now,
					Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
						return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
					},
				})
				if tc.wantRemoved {
					if err != nil {
						t.Fatalf("clean CRLF SweepRetention() error = %v", err)
					}
					if totals.Workspaces.Count != 1 || totals.Ownership.Count != 1 {
						t.Fatalf("unexpected totals for clean CRLF checkout: %+v", totals)
					}
					if _, statErr := os.Stat(info.Path); !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("clean CRLF checkout still exists: %v", statErr)
					}
					if _, statErr := os.Stat(record.WorktreeGitDir); !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("clean CRLF registration still exists: %v", statErr)
					}
					return
				}
				if !errors.Is(err, ErrWorkspacePreserved) {
					t.Fatalf("edited CRLF SweepRetention() error = %v, want ErrWorkspacePreserved", err)
				}
				if totals.Workspaces.Count != 0 || totals.Ownership.Count != 0 {
					t.Fatalf("unexpected removals for edited CRLF checkout: %+v", totals)
				}
				got, readErr := os.ReadFile(notesPath)
				if readErr != nil {
					t.Fatalf("edited CRLF file was not preserved: %v", readErr)
				}
				if string(got) != tc.editContent {
					t.Fatalf("preserved notes.txt = %q, want %q", string(got), tc.editContent)
				}
				if _, statErr := os.Stat(record.WorktreeGitDir); statErr != nil {
					t.Fatalf("edited CRLF registration was removed: %v", statErr)
				}
			})
		}
	})

	t.Run("logs failure and removes remaining registration after permission remediation on partial removal", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("unix directory permissions")
		}
		backend := retentionBackend(t)
		lockedRel := filepath.Join("locked", "tracked.txt")
		if err := os.MkdirAll(filepath.Join(backend.sourceRoot, "locked"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(backend.sourceRoot, lockedRel), []byte("tracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, backend.sourceRoot, "add", lockedRel)
		runGit(t, backend.sourceRoot, "commit", "-m", "add tracked dir for partial removal")
		attachBareOrigin(t, backend.sourceRoot)

		issue := Issue{ID: "wi_partial_perm_remove", Identifier: "repo#1043"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		record, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(info.Path))
		if err != nil {
			t.Fatal(err)
		}
		lockedDir := filepath.Join(info.Path, "locked")
		if err := os.Chmod(lockedDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { restoreWritableTree(t, info.Path) })

		var logs bytes.Buffer
		restarted, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
			Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

		totals, err := restarted.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{issue.ID: now.Add(-2 * time.Hour)}, nil
			},
		})
		if err != nil {
			t.Fatalf("SweepRetention() error = %v", err)
		}
		if totals.Workspaces.Count != 1 || totals.Ownership.Count != 1 {
			t.Fatalf("unexpected totals after permission remediation: %+v", totals)
		}
		if _, statErr := os.Stat(info.Path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("checkout still exists after permission remediation: %v", statErr)
		}
		if _, statErr := os.Stat(record.WorktreeGitDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("worktree registration still exists after permission remediation: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(info.Path))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("ownership record still exists after permission remediation: %v", statErr)
		}
		logText := logs.String()
		failIdx := strings.Index(logText, "git worktree remove failed during retention")
		retireIdx := strings.Index(logText, "retired owned worktree after git removal failure")
		if failIdx < 0 || retireIdx < 0 || failIdx >= retireIdx {
			t.Fatalf("expected failure log before retirement log, got:\n%s", logText)
		}

		// Replacement directory installed between Git removal failure and remediation must be preserved untouched.
		replacedIssue := Issue{ID: "wi_partial_perm_replaced", Identifier: "repo#1044"}
		replacedInfo, err := backend.Create(t.Context(), replacedIssue)
		if err != nil {
			t.Fatal(err)
		}
		replacedLockedDir := filepath.Join(replacedInfo.Path, "locked")
		if err := os.Chmod(replacedLockedDir, 0o500); err != nil {
			t.Fatal(err)
		}
		movedAside := filepath.Join(t.TempDir(), "moved-aside")
		t.Cleanup(func() {
			restoreWritableTree(t, replacedInfo.Path)
			restoreWritableTree(t, movedAside)
		})

		const replacementContent = "unpublished replacement bytes\n"
		replacementFile := filepath.Join(replacedInfo.Path, "unpublished.txt")
		replacementProtectedDir := filepath.Join(replacedInfo.Path, "protected")
		restartedReplaced, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restartedReplaced.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		replaced := false
		restartedReplaced.afterRetentionGitRemoveFailure = func(path string) {
			if filepath.Clean(path) != filepath.Clean(replacedInfo.Path) {
				return
			}
			if err := os.Rename(replacedInfo.Path, movedAside); err != nil {
				t.Errorf("move partial checkout aside: %v", err)
				return
			}
			if err := os.MkdirAll(replacementProtectedDir, 0o700); err != nil {
				t.Errorf("create replacement directory: %v", err)
				return
			}
			if err := os.WriteFile(replacementFile, []byte(replacementContent), 0o600); err != nil {
				t.Errorf("write replacement file: %v", err)
				return
			}
			if err := os.Chmod(replacementProtectedDir, 0o500); err != nil {
				t.Errorf("chmod replacement dir: %v", err)
				return
			}
			replaced = true
		}

		replacedTotals, replacedErr := restartedReplaced.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{replacedIssue.ID: now.Add(-2 * time.Hour)}, nil
			},
		})
		if !replaced {
			t.Fatalf("expected afterRetentionGitRemoveFailure hook to fire")
		}
		if !errors.Is(replacedErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for post-failure replacement, got %v (totals=%+v)", replacedErr, replacedTotals)
		}
		if replacedTotals.Workspaces.Count != 0 {
			t.Fatalf("expected zero workspace removals for replacement directory, got %+v", replacedTotals)
		}
		gotBytes, err := os.ReadFile(replacementFile)
		if err != nil {
			t.Fatalf("replacement unpublished file lost after git failure: %v", err)
		}
		if string(gotBytes) != replacementContent {
			t.Fatalf("replacement unpublished file bytes = %q, want %q", string(gotBytes), replacementContent)
		}
		dirInfo, err := os.Stat(replacementProtectedDir)
		if err != nil {
			t.Fatalf("replacement protected dir missing: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o500 {
			t.Fatalf("replacement protected dir permissions mutated to %o, want 500", dirInfo.Mode().Perm())
		}

		// Operator worktree moved into place after content verification and before git worktree remove
		// must be rejected under the source-operation lock, preserving its unpublished file and registration.
		preReplaceIssue := Issue{ID: "wi_pre_remove_operator_replaced", Identifier: "repo#1045"}
		preReplaceInfo, err := backend.Create(t.Context(), preReplaceIssue)
		if err != nil {
			t.Fatal(err)
		}
		operatorWorktree := filepath.Join(t.TempDir(), "operator-worktree")
		runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator-replacement", operatorWorktree, "HEAD")
		operatorAdminDir := strings.TrimSpace(runGit(t, operatorWorktree, "rev-parse", "--absolute-git-dir"))
		const operatorUnpublishedContent = "operator unpublished work in moved checkout\n"
		if err := os.WriteFile(filepath.Join(operatorWorktree, "operator-unpublished.txt"), []byte(operatorUnpublishedContent), 0o600); err != nil {
			t.Fatal(err)
		}
		preMovedAside := filepath.Join(t.TempDir(), "pre-moved-aside")
		t.Cleanup(func() {
			restoreWritableTree(t, preMovedAside)
			restoreWritableTree(t, preReplaceInfo.Path)
		})

		restartedPreReplaced, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restartedPreReplaced.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		preReplaced := false
		restartedPreReplaced.beforeRetentionGitRemove = func(path string) {
			if filepath.Clean(path) != filepath.Clean(preReplaceInfo.Path) {
				return
			}
			if err := os.Rename(preReplaceInfo.Path, preMovedAside); err != nil {
				t.Errorf("move owned checkout aside before git remove: %v", err)
				return
			}
			runGit(t, backend.sourceRoot, "worktree", "move", "-f", operatorWorktree, preReplaceInfo.Path)
			preReplaced = true
		}

		preTotals, preErr := restartedPreReplaced.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{preReplaceIssue.ID: now.Add(-2 * time.Hour)}, nil
			},
		})
		if !preReplaced {
			t.Fatalf("expected beforeRetentionGitRemove hook to fire")
		}
		if !errors.Is(preErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for pre-removal operator replacement, got %v (totals=%+v)", preErr, preTotals)
		}
		if preTotals.Workspaces.Count != 0 {
			t.Fatalf("expected zero workspace removals for pre-removal operator replacement, got %+v", preTotals)
		}
		operatorReplacementFile := filepath.Join(preReplaceInfo.Path, "operator-unpublished.txt")
		gotOpBytes, err := os.ReadFile(operatorReplacementFile)
		if err != nil || string(gotOpBytes) != operatorUnpublishedContent {
			t.Fatalf("operator unpublished file lost or changed: content=%q err=%v", string(gotOpBytes), err)
		}
		if _, err := os.Stat(operatorAdminDir); err != nil {
			t.Fatalf("operator worktree registration admin dir missing: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(preReplaceInfo.Path)) || !strings.Contains(list, "branch refs/heads/operator-replacement") {
			t.Fatalf("operator worktree registration lost from git worktree list:\n%s", list)
		}

		postVerifyIssue := Issue{ID: "wi_post_fallback_verify_replaced", Identifier: "repo#1046"}
		postVerifyInfo, err := backend.Create(t.Context(), postVerifyIssue)
		if err != nil {
			t.Fatal(err)
		}
		postVerifyAdminDir := strings.TrimSpace(runGit(t, postVerifyInfo.Path, "rev-parse", "--absolute-git-dir"))
		breakWorktreeAdminHead(t, postVerifyAdminDir)

		postOperatorWorktree := filepath.Join(t.TempDir(), "operator-post-fallback-verify")
		runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator-post-fallback-replacement", postOperatorWorktree, "HEAD")
		postOperatorAdminDir := strings.TrimSpace(runGit(t, postOperatorWorktree, "rev-parse", "--absolute-git-dir"))
		const postOperatorContent = "operator unpublished work after fallback content verification\n"
		if err := os.WriteFile(filepath.Join(postOperatorWorktree, "operator-post-verify.txt"), []byte(postOperatorContent), 0o600); err != nil {
			t.Fatal(err)
		}
		postMovedAside := filepath.Join(t.TempDir(), "post-verify-moved-aside")
		t.Cleanup(func() {
			restoreWritableTree(t, postMovedAside)
			restoreWritableTree(t, postVerifyInfo.Path)
		})

		restartedPostVerify, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restartedPostVerify.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		postVerifyReplaced := false
		restartedPostVerify.beforeRetentionFallbackRemove = func(path string) {
			if filepath.Clean(path) != filepath.Clean(postVerifyInfo.Path) {
				return
			}
			if err := os.Rename(postVerifyInfo.Path, postMovedAside); err != nil {
				t.Errorf("move owned checkout aside after fallback verify: %v", err)
				return
			}
			runGit(t, backend.sourceRoot, "worktree", "move", "-f", postOperatorWorktree, postVerifyInfo.Path)
			postVerifyReplaced = true
		}

		postTotals, postErr := restartedPostVerify.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{postVerifyIssue.ID: now.Add(-2 * time.Hour)}, nil
			},
		})
		if !postVerifyReplaced {
			t.Fatalf("expected beforeRetentionFallbackRemove hook to fire")
		}
		if !errors.Is(postErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for post-fallback-verify operator replacement, got %v (totals=%+v)", postErr, postTotals)
		}
		if postTotals.Workspaces.Count != 0 || postTotals.Workspaces.Bytes != 0 {
			t.Fatalf("expected zero workspace reclamation for post-fallback-verify replacement, got %+v", postTotals.Workspaces)
		}
		postOpFile := filepath.Join(postVerifyInfo.Path, "operator-post-verify.txt")
		gotPostOpBytes, err := os.ReadFile(postOpFile)
		if err != nil || string(gotPostOpBytes) != postOperatorContent {
			t.Fatalf("post-fallback-verify operator unpublished file lost or changed: content=%q err=%v", string(gotPostOpBytes), err)
		}
		if _, err := os.Stat(postOperatorAdminDir); err != nil {
			t.Fatalf("post-fallback-verify operator worktree registration admin dir missing: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(postVerifyInfo.Path)) || !strings.Contains(list, "branch refs/heads/operator-post-fallback-replacement") {
			t.Fatalf("post-fallback-verify operator worktree registration lost from git worktree list:\n%s", list)
		}
	})

	t.Run("retires clean checkout with uninitialized submodule while preserving initialized submodule with unverified work", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		subRepo := initSourceRepo(t)
		if err := os.WriteFile(filepath.Join(subRepo, "lib.txt"), []byte("submodule v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, subRepo, "add", "lib.txt")
		runGit(t, subRepo, "commit", "-m", "add submodule content")

		runGit(t, backend.sourceRoot, "-c", "protocol.file.allow=always", "submodule", "add", subRepo, "deps/sub")
		runGit(t, backend.sourceRoot, "commit", "-m", "add submodule gitlink")
		attachBareOrigin(t, backend.sourceRoot)

		cleanIssue := Issue{ID: "wi_sub_clean", Identifier: "repo#1045"}
		cleanInfo, err := backend.Create(t.Context(), cleanIssue)
		if err != nil {
			t.Fatal(err)
		}
		cleanRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(cleanInfo.Path))
		if err != nil {
			t.Fatal(err)
		}
		cleanSubEntries, err := os.ReadDir(filepath.Join(cleanInfo.Path, "deps", "sub"))
		if err != nil {
			t.Fatalf("read uninitialized submodule dir: %v", err)
		}
		if len(cleanSubEntries) != 0 {
			t.Fatalf("expected uninitialized submodule dir to be empty, got %d entries", len(cleanSubEntries))
		}

		dirtyIssue := Issue{ID: "wi_sub_dirty", Identifier: "repo#1046"}
		dirtyInfo, err := backend.Create(t.Context(), dirtyIssue)
		if err != nil {
			t.Fatal(err)
		}
		dirtyRecord, err := backend.readOwnershipRecord(cleanupOwnershipRecordRelativePath(dirtyInfo.Path))
		if err != nil {
			t.Fatal(err)
		}
		runGit(t, dirtyInfo.Path, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "deps/sub")
		const unverifiedSubContent = "unverified submodule work\n"
		unverifiedSubFile := filepath.Join(dirtyInfo.Path, "deps", "sub", "unverified.txt")
		if err := os.WriteFile(unverifiedSubFile, []byte(unverifiedSubContent), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }

		totals, sweepErr := restarted.SweepRetention(t.Context(), RetentionRequest{
			Now: now,
			Completed: func(context.Context, []Issue) (map[string]time.Time, error) {
				return map[string]time.Time{
					cleanIssue.ID: now.Add(-2 * time.Hour),
					dirtyIssue.ID: now.Add(-2 * time.Hour),
				}, nil
			},
		})
		if !errors.Is(sweepErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for initialized submodule, got %v (totals=%+v)", sweepErr, totals)
		}
		if totals.Workspaces.Count != 1 || totals.Ownership.Count != 1 {
			t.Fatalf("expected only clean uninitialized-submodule checkout to retire, got totals=%+v", totals)
		}
		if _, statErr := os.Stat(cleanInfo.Path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean checkout with uninitialized submodule was not retired: %v", statErr)
		}
		if _, statErr := os.Stat(cleanRecord.WorktreeGitDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean checkout registration still exists: %v", statErr)
		}
		gotSubBytes, err := os.ReadFile(unverifiedSubFile)
		if err != nil {
			t.Fatalf("initialized submodule unverified file was removed: %v", err)
		}
		if string(gotSubBytes) != unverifiedSubContent {
			t.Fatalf("initialized submodule unverified file = %q, want %q", string(gotSubBytes), unverifiedSubContent)
		}
		if _, statErr := os.Stat(dirtyRecord.WorktreeGitDir); statErr != nil {
			t.Fatalf("initialized submodule registration was removed: %v", statErr)
		}
	})

	t.Run("bounds landing worktree registration discovery across passes", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)

		sourceCommonDir, err := gitCommonDir(t.Context(), backend.sourceRoot)
		if err != nil {
			t.Fatal(err)
		}
		adminParent := filepath.Join(sourceCommonDir, "worktrees")
		operatorRoot := t.TempDir()
		operatorCount := maxLandingRegistrationScans + 6
		operatorPaths := make([]string, 0, operatorCount)
		for i := range operatorCount {
			opPath := filepath.Join(operatorRoot, fmt.Sprintf("operator-%03d", i))
			runGit(t, backend.sourceRoot, "worktree", "add", "--detach", opPath, "HEAD")
			operatorPaths = append(operatorPaths, opPath)
		}

		staleOpPath := filepath.Join(operatorRoot, "operator-stale")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", staleOpPath, "HEAD")
		staleOpAdminDir := strings.TrimSpace(runGit(t, staleOpPath, "rev-parse", "--absolute-git-dir"))
		if err := os.RemoveAll(staleOpPath); err != nil {
			t.Fatalf("remove stale operator checkout: %v", err)
		}

		manualPath := filepath.Join(backend.root, "landing-manual")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", manualPath, "HEAD")
		manualAdminDir := strings.TrimSpace(runGit(t, manualPath, "rev-parse", "--absolute-git-dir"))
		manualFile := filepath.Join(manualPath, "unpublished.txt")
		const manualContent = "operator unpublished work\n"
		if err := os.WriteFile(manualFile, []byte(manualContent), 0o600); err != nil {
			t.Fatalf("write manual unpublished file: %v", err)
		}
		if err := os.Chtimes(manualPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		landingCount := 4
		landingPaths := make([]string, 0, landingCount)
		landingAdminDirs := make([]string, 0, landingCount)
		for i := range landingCount {
			landingPath := filepath.Join(backend.root, fmt.Sprintf("landing-example-%02d", i))
			runGit(t, backend.sourceRoot, "worktree", "add", "--detach", landingPath, "HEAD")
			if err := backend.recordLandingOwnership(t.Context(), landingPath); err != nil {
				t.Fatalf("recordLandingOwnership(%s) error = %v", landingPath, err)
			}
			adminDir := strings.TrimSpace(runGit(t, landingPath, "rev-parse", "--absolute-git-dir"))
			if i == 0 {
				breakWorktreeAdminHead(t, adminDir)
			}
			if err := os.Chtimes(landingPath, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			landingPaths = append(landingPaths, landingPath)
			landingAdminDirs = append(landingAdminDirs, adminDir)
		}

		var landingPages []int
		backend.onRetentionDirPage = func(dir string, count int) {
			if filepath.Clean(dir) == filepath.Clean(adminParent) {
				landingPages = append(landingPages, count)
			}
		}
		var gitOps [][]string
		backend.onRetentionGit = func(args ...string) {
			copied := append([]string(nil), args...)
			gitOps = append(gitOps, copied)
		}

		req := RetentionRequest{Now: now}
		removedTotal := 0
		for pass := 1; pass <= 16; pass++ {
			totals, err := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), req)
			if err != nil {
				t.Fatalf("pass %d SweepRetention() error = %v", pass, err)
			}
			if totals.Landing.Count > 1 {
				t.Fatalf("pass %d removed %d landing worktrees, exceeds 1-removal budget", pass, totals.Landing.Count)
			}
			removedTotal += totals.Landing.Count
			if removedTotal == landingCount {
				break
			}
		}
		if removedTotal != landingCount {
			t.Fatalf("removed %d landing worktrees across bounded passes, want %d", removedTotal, landingCount)
		}
		if len(landingPages) < 2 {
			t.Fatalf("expected multiple bounded landing registration pages, got %v", landingPages)
		}
		for idx, pageSize := range landingPages {
			if pageSize > maxLandingRegistrationScans {
				t.Fatalf("landing page %d enumerated %d registrations, exceeds bound %d (pages=%v)", idx+1, pageSize, maxLandingRegistrationScans, landingPages)
			}
		}
		sawWorktreeRemove := false
		for _, args := range gitOps {
			if len(args) >= 2 && args[0] == "worktree" {
				if args[1] == "list" || args[1] == "prune" {
					t.Fatalf("unexpected repository-wide git worktree operation during landing retention: %v", args)
				}
				if args[1] == "remove" {
					sawWorktreeRemove = true
				}
			}
		}
		if !sawWorktreeRemove {
			t.Fatalf("expected git worktree remove observation during landing retention, got %v", gitOps)
		}
		for i, landingPath := range landingPaths {
			if _, statErr := os.Stat(landingPath); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expired landing worktree still exists: %s (%v)", landingPath, statErr)
			}
			if _, statErr := os.Stat(landingAdminDirs[i]); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("expired landing registration still exists: %s (%v)", landingAdminDirs[i], statErr)
			}
		}
		gotManual, err := os.ReadFile(manualFile)
		if err != nil {
			t.Fatalf("unowned landing-manual unpublished file was lost: %v", err)
		}
		if string(gotManual) != manualContent {
			t.Fatalf("unowned landing-manual content = %q, want %q", string(gotManual), manualContent)
		}
		if _, statErr := os.Stat(manualAdminDir); statErr != nil {
			t.Fatalf("unowned landing-manual registration was lost: %s (%v)", manualAdminDir, statErr)
		}
		if _, statErr := os.Stat(staleOpAdminDir); statErr != nil {
			t.Fatalf("unrelated stale operator registration was pruned: %s (%v)", staleOpAdminDir, statErr)
		}
		for _, opPath := range operatorPaths {
			if _, statErr := os.Stat(opPath); statErr != nil {
				t.Fatalf("operator worktree was disturbed: %s (%v)", opPath, statErr)
			}
		}
	})

	t.Run("landing removal failure enters cooldown and does not starve next eligible landing checkout", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		head := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "HEAD"))

		info1, err := backend.infoForIssue(Issue{Identifier: "DD-LAND-01", Landing: &LandOptions{HeadSHA: head}})
		if err != nil {
			t.Fatal(err)
		}
		info2, err := backend.infoForIssue(Issue{Identifier: "DD-LAND-02", Landing: &LandOptions{HeadSHA: head}})
		if err != nil {
			t.Fatal(err)
		}
		landing1 := info1.Path
		landing2 := info2.Path
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", landing1, head)
		if err := backend.recordLandingOwnership(t.Context(), landing1); err != nil {
			t.Fatalf("recordLandingOwnership(landing1) error = %v", err)
		}
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", landing2, head)
		if err := backend.recordLandingOwnership(t.Context(), landing2); err != nil {
			t.Fatalf("recordLandingOwnership(landing2) error = %v", err)
		}

		adminDir1 := strings.TrimSpace(runGit(t, landing1, "rev-parse", "--absolute-git-dir"))
		savedHead1, err := os.ReadFile(filepath.Join(adminDir1, "HEAD"))
		if err != nil {
			t.Fatalf("read landing1 admin HEAD: %v", err)
		}
		breakWorktreeAdminHead(t, adminDir1)

		expiredAt := now.Add(-2 * time.Hour)
		if err := os.Chtimes(landing1, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(landing2, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		var scannedPaths []string
		backend.scanWorkspacePaths = func(_ context.Context, path string) ([]int, error) {
			scannedPaths = append(scannedPaths, path)
			return nil, nil
		}

		// Pass 1: bounded to 1 removal slot; landing1 fails after taking the slot and enters cooldown.
		totals1, err1 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now})
		if err1 == nil {
			t.Fatalf("pass 1 expected error for broken landing1 worktree, got nil (totals=%+v)", totals1)
		}
		if totals1.Landing.Count != 0 {
			t.Fatalf("pass 1 unexpected landing removals: %+v", totals1.Landing)
		}
		if _, err := os.Stat(landing1); err != nil {
			t.Fatalf("pass 1 unexpectedly removed landing1: %v", err)
		}
		if _, err := os.Stat(landing2); err != nil {
			t.Fatalf("pass 1 exceeded batch bound of 1 and removed landing2: %v", err)
		}

		// Pass 2 (10m later, before cooldown expires): landing1 is skipped; landing2 is retired.
		scannedPaths = nil
		totals2, err2 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(10 * time.Minute)})
		if err2 != nil {
			t.Fatalf("pass 2 expected nil error while landing1 is in cooldown, got %v", err2)
		}
		for _, scanned := range scannedPaths {
			if scanned == landing1 {
				t.Fatalf("pass 2 consumed scan budget on cooling-down landing1: %v", scannedPaths)
			}
		}
		if totals2.Landing.Count != 1 || totals2.Landing.Bytes == 0 {
			t.Fatalf("pass 2 unexpected landing totals: %+v", totals2.Landing)
		}
		if _, err := os.Stat(landing2); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 2 did not retire eligible landing2: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.ToSlash(landing2)) {
			t.Fatalf("pass 2 left landing2 registered: %s", list)
		}
		if _, err := os.Stat(landing1); err != nil {
			t.Fatalf("pass 2 unexpectedly removed landing1: %v", err)
		}

		// Condition clears: restore landing1 admin HEAD.
		if err := os.WriteFile(filepath.Join(adminDir1, "HEAD"), savedHead1, 0o600); err != nil {
			t.Fatalf("restore landing1 admin HEAD: %v", err)
		}

		// Pass 3 (after cooldown expires): landing1 is retried and retired.
		totals3, err3 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(initialRetentionFailureBackoff + time.Minute)})
		if err3 != nil {
			t.Fatalf("pass 3 expected landing1 retirement to succeed after cooldown, got %v", err3)
		}
		if totals3.Landing.Count != 1 || totals3.Landing.Bytes == 0 {
			t.Fatalf("pass 3 unexpected landing totals: %+v", totals3.Landing)
		}
		if _, err := os.Stat(landing1); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass 3 did not retire landing1: %v", err)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.ToSlash(landing1)) {
			t.Fatalf("pass 3 left landing1 registered: %s", list)
		}
	})

	t.Run("preserves creator-recorded landing checkout with unpublished file while retiring independent clean landing checkout", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		head := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "HEAD"))
		expiredAt := now.Add(-2 * time.Hour)

		dirtyIntact := filepath.Join(backend.root, "landing-01-dirty-intact")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", dirtyIntact, head)
		if err := backend.recordLandingOwnership(t.Context(), dirtyIntact); err != nil {
			t.Fatalf("recordLandingOwnership(dirtyIntact) error = %v", err)
		}
		dirtyIntactAdminDir := strings.TrimSpace(runGit(t, dirtyIntact, "rev-parse", "--absolute-git-dir"))
		dirtyIntactFile := filepath.Join(dirtyIntact, "unpublished.txt")
		const dirtyIntactContent = "creator-recorded landing unpublished work\n"
		if err := os.WriteFile(dirtyIntactFile, []byte(dirtyIntactContent), 0o600); err != nil {
			t.Fatalf("write dirtyIntact unpublished file: %v", err)
		}
		if err := os.Chtimes(dirtyIntact, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		dirtyBroken := filepath.Join(backend.root, "landing-02-dirty-broken")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", dirtyBroken, head)
		if err := backend.recordLandingOwnership(t.Context(), dirtyBroken); err != nil {
			t.Fatalf("recordLandingOwnership(dirtyBroken) error = %v", err)
		}
		dirtyBrokenAdminDir := strings.TrimSpace(runGit(t, dirtyBroken, "rev-parse", "--absolute-git-dir"))
		dirtyBrokenFile := filepath.Join(dirtyBroken, ".detent", "lessons.md")
		const dirtyBrokenContent = "creator-recorded broken-HEAD unpublished note\n"
		if err := os.MkdirAll(filepath.Dir(dirtyBrokenFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dirtyBrokenFile, []byte(dirtyBrokenContent), 0o600); err != nil {
			t.Fatalf("write dirtyBroken unpublished note: %v", err)
		}
		breakWorktreeAdminHead(t, dirtyBrokenAdminDir)
		if err := os.Chtimes(dirtyBroken, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		activeScratchLanding := filepath.Join(backend.root, "landing-03-active-scratch")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", activeScratchLanding, head)
		if err := backend.recordLandingOwnership(t.Context(), activeScratchLanding); err != nil {
			t.Fatalf("recordLandingOwnership(activeScratchLanding) error = %v", err)
		}
		activeScratchAdminDir := strings.TrimSpace(runGit(t, activeScratchLanding, "rev-parse", "--absolute-git-dir"))
		activeScratchAttemptDir := filepath.Join(activeScratchLanding, ".detent", "worker-tmp", "attempt-landing-nonterminal")
		activeScratchFile := filepath.Join(activeScratchAttemptDir, "scratch.txt")
		const activeScratchContent = "registered nonterminal landing scratch\n"
		if err := os.MkdirAll(activeScratchAttemptDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(activeScratchFile, []byte(activeScratchContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(activeScratchAttemptDir, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(activeScratchLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		cleanLanding := filepath.Join(backend.root, "landing-04-clean")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", cleanLanding, head)
		if err := backend.recordLandingOwnership(t.Context(), cleanLanding); err != nil {
			t.Fatalf("recordLandingOwnership(cleanLanding) error = %v", err)
		}
		cleanAdminDir := strings.TrimSpace(runGit(t, cleanLanding, "rev-parse", "--absolute-git-dir"))
		if err := os.Chtimes(cleanLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		scratchState := func(_ context.Context, path string) (bool, bool, error) {
			if filepath.Clean(path) == filepath.Clean(activeScratchAttemptDir) {
				return true, false, nil
			}
			return false, false, nil
		}

		// Pass 1: intact-HEAD dirty landing checkout fails closed with ErrWorkspacePreserved and enters cooldown,
		// performing the tree/index/checkout walk outside the shared source-operation lock (INV-21).
		verifyCalled := false
		var verifyLockErr error
		backend.beforeLandingContentVerify = func(_ string) {
			verifyCalled = true
			lockCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rel, lockErr := backend.acquireSourceOperation(lockCtx)
			if lockErr != nil {
				verifyLockErr = lockErr
				return
			}
			rel()
		}
		totals1, err1 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now, ScratchState: scratchState})
		backend.beforeLandingContentVerify = nil
		if !verifyCalled {
			t.Fatalf("pass 1 did not invoke landing content verification")
		}
		if verifyLockErr != nil {
			t.Fatalf("pass 1 held shared source-operation lock during landing content verification: %v", verifyLockErr)
		}
		if !errors.Is(err1, ErrWorkspacePreserved) {
			t.Fatalf("pass 1 expected ErrWorkspacePreserved for dirty intact landing, got %v (totals=%+v)", err1, totals1)
		}
		if totals1.Landing.Count != 0 {
			t.Fatalf("pass 1 unexpected landing removals: %+v", totals1.Landing)
		}

		// Pass 2: broken-HEAD dirty landing checkout fails closed with ErrWorkspacePreserved and enters cooldown.
		totals2, err2 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(time.Minute), ScratchState: scratchState})
		if !errors.Is(err2, ErrWorkspacePreserved) {
			t.Fatalf("pass 2 expected ErrWorkspacePreserved for dirty broken-HEAD landing, got %v (totals=%+v)", err2, totals2)
		}
		if totals2.Landing.Count != 0 {
			t.Fatalf("pass 2 unexpected landing removals: %+v", totals2.Landing)
		}

		// Pass 3: landing checkout with registered nonterminal scratch (and no live PID) is preserved and enters cooldown.
		totals3, err3 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(2 * time.Minute), ScratchState: scratchState})
		if err3 != nil {
			t.Fatalf("pass 3 expected nil error when preserving nonterminal landing scratch, got %v (totals=%+v)", err3, totals3)
		}
		if totals3.Landing.Count != 0 {
			t.Fatalf("pass 3 unexpected landing removals while scratch is nonterminal: %+v", totals3.Landing)
		}
		if got, readErr := os.ReadFile(activeScratchFile); readErr != nil || string(got) != activeScratchContent {
			t.Fatalf("pass 3 nonterminal landing scratch lost or changed: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(activeScratchAdminDir); statErr != nil {
			t.Fatalf("pass 3 nonterminal landing registration was lost: %v", statErr)
		}

		// Pass 4: all three preserved checkouts are skipped in cooldown and the independent clean landing checkout retires.
		totals4, err4 := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(3 * time.Minute), ScratchState: scratchState})
		if err4 != nil {
			t.Fatalf("pass 4 expected nil error while preserved checkouts are in cooldown, got %v", err4)
		}
		if totals4.Landing.Count != 1 || totals4.Landing.Bytes == 0 {
			t.Fatalf("pass 4 unexpected landing totals: %+v", totals4.Landing)
		}
		if _, statErr := os.Stat(cleanLanding); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean landing checkout still exists: %v", statErr)
		}
		if _, statErr := os.Stat(cleanAdminDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean landing registration still exists: %v", statErr)
		}

		if got, readErr := os.ReadFile(dirtyIntactFile); readErr != nil || string(got) != dirtyIntactContent {
			t.Fatalf("dirty intact unpublished file lost or changed: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(dirtyIntactAdminDir); statErr != nil {
			t.Fatalf("dirty intact registration was lost: %v", statErr)
		}
		if got, readErr := os.ReadFile(dirtyBrokenFile); readErr != nil || string(got) != dirtyBrokenContent {
			t.Fatalf("dirty broken-HEAD unpublished note lost or changed: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(dirtyBrokenAdminDir); statErr != nil {
			t.Fatalf("dirty broken-HEAD registration was lost: %v", statErr)
		}
		if got, readErr := os.ReadFile(activeScratchFile); readErr != nil || string(got) != activeScratchContent {
			t.Fatalf("nonterminal landing scratch lost or changed after pass 4: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(activeScratchAdminDir); statErr != nil {
			t.Fatalf("nonterminal landing registration was lost after pass 4: %v", statErr)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(activeScratchLanding)) {
			t.Fatalf("nonterminal landing worktree missing from git worktree list:\n%s", list)
		}
	})

	t.Run("preserves replacement directory installed after landing git removal failure or success", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)
		head := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "HEAD"))
		expiredAt := now.Add(-2 * time.Hour)

		failLanding := filepath.Join(backend.root, "landing-replace-after-failure")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", failLanding, head)
		if err := backend.recordLandingOwnership(t.Context(), failLanding); err != nil {
			t.Fatalf("recordLandingOwnership(failLanding) error = %v", err)
		}
		failAdminDir := strings.TrimSpace(runGit(t, failLanding, "rev-parse", "--absolute-git-dir"))
		breakWorktreeAdminHead(t, failAdminDir)
		if err := os.Chtimes(failLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		movedAside := filepath.Join(t.TempDir(), "landing-moved-aside")
		t.Cleanup(func() {
			restoreWritableTree(t, failLanding)
			restoreWritableTree(t, movedAside)
		})

		const failReplacementContent = "unpublished landing replacement after failure\n"
		failReplacementFile := filepath.Join(failLanding, "unpublished.txt")
		failReplacementProtectedDir := filepath.Join(failLanding, "protected")
		failHookFired := false
		backend.afterRetentionGitRemoveFailure = func(path string) {
			if filepath.Clean(path) != filepath.Clean(failLanding) {
				return
			}
			if err := os.Rename(failLanding, movedAside); err != nil {
				t.Errorf("move landing checkout aside: %v", err)
				return
			}
			if err := os.MkdirAll(failReplacementProtectedDir, 0o700); err != nil {
				t.Errorf("create landing replacement directory: %v", err)
				return
			}
			if err := os.WriteFile(failReplacementFile, []byte(failReplacementContent), 0o600); err != nil {
				t.Errorf("write landing replacement file: %v", err)
				return
			}
			if err := os.Chmod(failReplacementProtectedDir, 0o500); err != nil {
				t.Errorf("chmod landing replacement dir: %v", err)
				return
			}
			failHookFired = true
		}

		failTotals, failErr := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now})
		if !failHookFired {
			t.Fatalf("expected afterRetentionGitRemoveFailure hook to fire for landing checkout")
		}
		if !errors.Is(failErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for post-failure landing replacement, got %v (totals=%+v)", failErr, failTotals)
		}
		if failTotals.Landing.Count != 0 {
			t.Fatalf("expected zero landing removals for post-failure replacement, got %+v", failTotals.Landing)
		}
		if got, err := os.ReadFile(failReplacementFile); err != nil || string(got) != failReplacementContent {
			t.Fatalf("post-failure landing replacement file lost or changed: content=%q err=%v", string(got), err)
		}
		if dirInfo, err := os.Stat(failReplacementProtectedDir); err != nil {
			t.Fatalf("post-failure landing replacement protected dir missing: %v", err)
		} else if dirInfo.Mode().Perm() != 0o500 {
			t.Fatalf("post-failure landing replacement protected dir permissions = %o, want 500", dirInfo.Mode().Perm())
		}
		if _, statErr := os.Stat(failAdminDir); statErr != nil {
			t.Fatalf("post-failure landing registration was removed despite replacement: %v", statErr)
		}

		postVerifyLanding := filepath.Join(backend.root, "landing-replace-after-fallback-verify")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", postVerifyLanding, head)
		if err := backend.recordLandingOwnership(t.Context(), postVerifyLanding); err != nil {
			t.Fatalf("recordLandingOwnership(postVerifyLanding) error = %v", err)
		}
		postVerifyLandingAdminDir := strings.TrimSpace(runGit(t, postVerifyLanding, "rev-parse", "--absolute-git-dir"))
		breakWorktreeAdminHead(t, postVerifyLandingAdminDir)
		if err := os.Chtimes(postVerifyLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		landingOperatorWorktree := filepath.Join(t.TempDir(), "operator-landing-post-verify")
		runGit(t, backend.sourceRoot, "worktree", "add", "-b", "operator-landing-post-verify", landingOperatorWorktree, "HEAD")
		landingOperatorAdminDir := strings.TrimSpace(runGit(t, landingOperatorWorktree, "rev-parse", "--absolute-git-dir"))
		const landingOpContent = "operator unpublished work in landing post-verify replacement\n"
		if err := os.WriteFile(filepath.Join(landingOperatorWorktree, "operator-landing.txt"), []byte(landingOpContent), 0o600); err != nil {
			t.Fatal(err)
		}
		landingPostMovedAside := filepath.Join(t.TempDir(), "landing-post-verify-moved-aside")
		t.Cleanup(func() {
			restoreWritableTree(t, postVerifyLanding)
			restoreWritableTree(t, landingPostMovedAside)
		})

		restartedLandingPostVerify, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restartedLandingPostVerify.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		landingPostHookFired := false
		restartedLandingPostVerify.beforeRetentionFallbackRemove = func(path string) {
			if filepath.Clean(path) != filepath.Clean(postVerifyLanding) {
				return
			}
			if err := os.Rename(postVerifyLanding, landingPostMovedAside); err != nil {
				t.Errorf("move landing checkout aside after fallback verify: %v", err)
				return
			}
			runGit(t, backend.sourceRoot, "worktree", "move", "-f", landingOperatorWorktree, postVerifyLanding)
			landingPostHookFired = true
		}

		landingPostTotals, landingPostErr := restartedLandingPostVerify.SweepRetention(t.Context(), RetentionRequest{Now: now})
		if !landingPostHookFired {
			t.Fatalf("expected beforeRetentionFallbackRemove hook to fire for landing checkout")
		}
		if !errors.Is(landingPostErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for post-fallback-verify landing replacement, got %v (totals=%+v)", landingPostErr, landingPostTotals)
		}
		if landingPostTotals.Landing.Count != 0 || landingPostTotals.Landing.Bytes != 0 {
			t.Fatalf("expected zero landing reclamation for post-fallback-verify replacement, got %+v", landingPostTotals.Landing)
		}
		if got, err := os.ReadFile(filepath.Join(postVerifyLanding, "operator-landing.txt")); err != nil || string(got) != landingOpContent {
			t.Fatalf("post-fallback-verify landing operator file lost or changed: content=%q err=%v", string(got), err)
		}
		if _, statErr := os.Stat(landingOperatorAdminDir); statErr != nil {
			t.Fatalf("post-fallback-verify landing operator admin dir missing: %v", statErr)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(postVerifyLanding)) || !strings.Contains(list, "branch refs/heads/operator-landing-post-verify") {
			t.Fatalf("post-fallback-verify landing operator worktree registration lost:\n%s", list)
		}

		successLanding := filepath.Join(backend.root, "landing-replace-after-success")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", successLanding, head)
		if err := backend.recordLandingOwnership(t.Context(), successLanding); err != nil {
			t.Fatalf("recordLandingOwnership(successLanding) error = %v", err)
		}
		if err := os.Chtimes(successLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}

		const successReplacementContent = "unpublished landing replacement after success\n"
		successReplacementFile := filepath.Join(successLanding, "unpublished.txt")
		successHookFired := false
		backend.afterRetentionGitRemoveSuccess = func(path string) {
			if filepath.Clean(path) != filepath.Clean(successLanding) {
				return
			}
			if err := os.MkdirAll(successLanding, 0o700); err != nil {
				t.Errorf("create post-success landing replacement directory: %v", err)
				return
			}
			if err := os.WriteFile(successReplacementFile, []byte(successReplacementContent), 0o600); err != nil {
				t.Errorf("write post-success landing replacement file: %v", err)
				return
			}
			successHookFired = true
		}

		successTotals, successErr := backend.SweepRetention(WithCleanupBatch(t.Context(), 1), RetentionRequest{Now: now.Add(time.Minute)})
		if !successHookFired {
			t.Fatalf("expected afterRetentionGitRemoveSuccess hook to fire for landing checkout")
		}
		if !errors.Is(successErr, ErrWorkspacePreserved) {
			t.Fatalf("expected ErrWorkspacePreserved for post-success landing replacement, got %v (totals=%+v)", successErr, successTotals)
		}
		if successTotals.Landing.Count != 0 {
			t.Fatalf("expected zero landing removals for post-success replacement, got %+v", successTotals.Landing)
		}
		if got, err := os.ReadFile(successReplacementFile); err != nil || string(got) != successReplacementContent {
			t.Fatalf("post-success landing replacement file lost or changed: content=%q err=%v", string(got), err)
		}

		if err := os.Chtimes(failLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(successLanding, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}
		restarted, err := NewLocalGit(LocalGitOptions{
			Root:       backend.root,
			SourceRoot: backend.sourceRoot,
			AutoBranch: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		restarted.scanWorkspacePaths = func(context.Context, string) ([]int, error) { return nil, nil }
		restartedTotals, restartedErr := restarted.SweepRetention(t.Context(), RetentionRequest{Now: now.Add(2 * time.Minute)})
		if restartedErr != nil {
			t.Fatalf("restarted SweepRetention() error = %v, want nil while preserving replacement landing checkouts (totals=%+v)", restartedErr, restartedTotals)
		}
		if restartedTotals.Landing.Count != 0 {
			t.Fatalf("expected zero landing removals after restart for replacement checkouts, got %+v", restartedTotals.Landing)
		}
		if got, err := os.ReadFile(failReplacementFile); err != nil || string(got) != failReplacementContent {
			t.Fatalf("post-restart failure landing replacement file lost or changed: content=%q err=%v", string(got), err)
		}
		if dirInfo, err := os.Stat(failReplacementProtectedDir); err != nil {
			t.Fatalf("post-restart failure landing replacement protected dir missing: %v", err)
		} else if dirInfo.Mode().Perm() != 0o500 {
			t.Fatalf("post-restart failure landing replacement protected dir permissions = %o, want 500", dirInfo.Mode().Perm())
		}
		if _, statErr := os.Stat(failAdminDir); statErr != nil {
			t.Fatalf("post-restart failure landing registration was removed despite replacement: %v", statErr)
		}
		if got, err := os.ReadFile(successReplacementFile); err != nil || string(got) != successReplacementContent {
			t.Fatalf("post-restart success landing replacement file lost or changed: content=%q err=%v", string(got), err)
		}

		// Extend through native landing retry: create issue worktrees first, then add an
		// unrelated prunable operator worktree registration so any repository-wide
		// git worktree prune during native landing retry would remove it.
		targetBranch := strings.TrimSpace(runGit(t, backend.sourceRoot, "rev-parse", "--abbrev-ref", "HEAD"))
		retryIssue := Issue{ID: "wi_landing_retry_replace", Identifier: "repo#1050"}
		retryInfo, err := restarted.Create(t.Context(), retryIssue)
		if err != nil {
			t.Fatalf("Create(retryIssue) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(retryInfo.Path, "retry-feature.txt"), []byte("retry feature\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, retryInfo.Path, "add", "retry-feature.txt")
		runGit(t, retryInfo.Path, "commit", "-m", "Add retry feature")
		retryHead := strings.TrimSpace(runGit(t, retryInfo.Path, "rev-parse", "HEAD"))

		brokenIssue := Issue{ID: "wi_landing_retry_broken", Identifier: "repo#1051"}
		brokenInfo, err := restarted.Create(t.Context(), brokenIssue)
		if err != nil {
			t.Fatalf("Create(brokenIssue) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(brokenInfo.Path, "broken-retry.txt"), []byte("broken retry feature\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, brokenInfo.Path, "add", "broken-retry.txt")
		runGit(t, brokenInfo.Path, "commit", "-m", "Add broken retry feature")
		brokenHead := strings.TrimSpace(runGit(t, brokenInfo.Path, "rev-parse", "HEAD"))

		retryStaging := filepath.Join(restarted.root, "landing-"+retryInfo.Key)
		runGit(t, restarted.sourceRoot, "worktree", "add", "--detach", retryStaging, head)
		if err := restarted.recordLandingOwnership(t.Context(), retryStaging); err != nil {
			t.Fatalf("recordLandingOwnership(retryStaging) error = %v", err)
		}
		runGit(t, restarted.sourceRoot, "worktree", "remove", "--force", retryStaging)
		if err := os.MkdirAll(retryStaging, 0o700); err != nil {
			t.Fatal(err)
		}
		const retryReplacementContent = "operator replacement preserved across native landing retry\n"
		retryReplacementFile := filepath.Join(retryStaging, "operator-keep.txt")
		if err := os.WriteFile(retryReplacementFile, []byte(retryReplacementContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(retryStaging, expiredAt, expiredAt); err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.SweepRetention(t.Context(), RetentionRequest{Now: now.Add(3 * time.Minute)}); err != nil {
			t.Fatalf("SweepRetention before native landing retry error = %v", err)
		}

		brokenStaging := filepath.Join(restarted.root, "landing-"+brokenInfo.Key)
		runGit(t, restarted.sourceRoot, "worktree", "add", "--detach", brokenStaging, head)
		if err := restarted.recordLandingOwnership(t.Context(), brokenStaging); err != nil {
			t.Fatalf("recordLandingOwnership(brokenStaging) error = %v", err)
		}
		brokenStagingAdminDir := strings.TrimSpace(runGit(t, brokenStaging, "rev-parse", "--absolute-git-dir"))
		breakWorktreeAdminHead(t, brokenStagingAdminDir)

		unrelatedOpPath := filepath.Join(t.TempDir(), "operator-prunable")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", unrelatedOpPath, head)
		unrelatedOpAdminDir := strings.TrimSpace(runGit(t, unrelatedOpPath, "rev-parse", "--absolute-git-dir"))
		if err := os.RemoveAll(unrelatedOpPath); err != nil {
			t.Fatal(err)
		}

		if _, landErr := restarted.LandChange(t.Context(), retryInfo, retryIssue, LandOptions{
			HeadSHA:      retryHead,
			Method:       "squash",
			Message:      "Retry landing with replacement staging",
			TargetBranch: targetBranch,
		}); !errors.Is(landErr, ErrWorkspacePreserved) {
			t.Fatalf("LandChange() with replacement staging error = %v, want ErrWorkspacePreserved", landErr)
		}
		if got, err := os.ReadFile(retryReplacementFile); err != nil || string(got) != retryReplacementContent {
			t.Fatalf("native landing retry lost or modified replacement file: content=%q err=%v", string(got), err)
		}
		if _, statErr := os.Stat(unrelatedOpAdminDir); statErr != nil {
			t.Fatalf("unrelated operator worktree registration was removed during native landing retry: %v", statErr)
		}

		// Native landing retry on an owned broken-HEAD staging worktree retires only
		// the matching staging checkout and registration without pruning unrelated ones.
		landed, landErr := restarted.LandChange(t.Context(), brokenInfo, brokenIssue, LandOptions{
			HeadSHA:      brokenHead,
			Method:       "squash",
			Message:      "Retry landing after broken staging HEAD",
			TargetBranch: targetBranch,
		})
		if landErr != nil {
			t.Fatalf("LandChange() after broken owned staging worktree error = %v", landErr)
		}
		if landed.MergeSHA == "" {
			t.Fatalf("LandChange() returned empty MergeSHA: %+v", landed)
		}
		if _, statErr := os.Stat(brokenStagingAdminDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("broken owned staging registration still exists: %v", statErr)
		}
		if _, statErr := os.Stat(unrelatedOpAdminDir); statErr != nil {
			t.Fatalf("unrelated operator worktree registration was pruned during broken staging cleanup: %v", statErr)
		}

		// Native landing retry preserves a correctly identified previous staging checkout
		// that holds unpublished staged edits or untracked files, both with an intact HEAD
		// and with a broken admin HEAD.
		for _, tc := range []struct {
			name       string
			issueID    string
			identifier string
			breakHead  bool
		}{
			{name: "intact HEAD dirty staging", issueID: "wi_landing_retry_dirty_intact", identifier: "repo#1052"},
			{name: "broken HEAD dirty staging", issueID: "wi_landing_retry_dirty_broken", identifier: "repo#1053", breakHead: true},
		} {
			dirtyIssue := Issue{ID: tc.issueID, Identifier: tc.identifier}
			dirtyInfo, err := restarted.Create(t.Context(), dirtyIssue)
			if err != nil {
				t.Fatalf("%s: Create() error = %v", tc.name, err)
			}
			if err := os.WriteFile(filepath.Join(dirtyInfo.Path, tc.issueID+".txt"), []byte(tc.name+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, dirtyInfo.Path, "add", tc.issueID+".txt")
			runGit(t, dirtyInfo.Path, "commit", "-m", "Add "+tc.name)
			dirtyHead := strings.TrimSpace(runGit(t, dirtyInfo.Path, "rev-parse", "HEAD"))

			dirtyStaging := filepath.Join(restarted.root, "landing-"+dirtyInfo.Key)
			runGit(t, restarted.sourceRoot, "worktree", "add", "--detach", dirtyStaging, head)
			if err := restarted.recordLandingOwnership(t.Context(), dirtyStaging); err != nil {
				t.Fatalf("%s: recordLandingOwnership() error = %v", tc.name, err)
			}
			dirtyStagingAdminDir := strings.TrimSpace(runGit(t, dirtyStaging, "rev-parse", "--absolute-git-dir"))
			const stagedContent = "staged unpublished landing edit\n"
			stagedFile := filepath.Join(dirtyStaging, "staged-unpublished.txt")
			if err := os.WriteFile(stagedFile, []byte(stagedContent), 0o600); err != nil {
				t.Fatal(err)
			}
			runGit(t, dirtyStaging, "add", "staged-unpublished.txt")
			const untrackedContent = "untracked unpublished landing note\n"
			untrackedFile := filepath.Join(dirtyStaging, "untracked-unpublished.txt")
			if err := os.WriteFile(untrackedFile, []byte(untrackedContent), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.breakHead {
				breakWorktreeAdminHead(t, dirtyStagingAdminDir)
			}

			if _, landErr := restarted.LandChange(t.Context(), dirtyInfo, dirtyIssue, LandOptions{
				HeadSHA:      dirtyHead,
				Method:       "squash",
				Message:      "Retry landing with " + tc.name,
				TargetBranch: targetBranch,
			}); !errors.Is(landErr, ErrWorkspacePreserved) {
				t.Fatalf("%s: LandChange() error = %v, want ErrWorkspacePreserved", tc.name, landErr)
			}
			if got, err := os.ReadFile(stagedFile); err != nil || string(got) != stagedContent {
				t.Fatalf("%s: staged file lost or modified: content=%q err=%v", tc.name, string(got), err)
			}
			if got, err := os.ReadFile(untrackedFile); err != nil || string(got) != untrackedContent {
				t.Fatalf("%s: untracked file lost or modified: content=%q err=%v", tc.name, string(got), err)
			}
			if _, statErr := os.Stat(filepath.Join(dirtyStagingAdminDir, "index")); statErr != nil {
				t.Fatalf("%s: staging index was lost: %v", tc.name, statErr)
			}
			if !tc.breakHead {
				if stagedNames := strings.TrimSpace(runGit(t, dirtyStaging, "diff", "--cached", "--name-only")); stagedNames != "staged-unpublished.txt" {
					t.Fatalf("%s: staged index entry lost: got %q, want staged-unpublished.txt", tc.name, stagedNames)
				}
			}
		}

		// Deferred landing cleanup must not detach HEAD to base or delete the staging
		// worktree when a validation command leaves an unexpected detached commit with
		// a clean index and working tree.
		unexpectedIssue := Issue{ID: "wi_landing_unexpected_commit", Identifier: "repo#1054"}
		unexpectedInfo, err := restarted.Create(t.Context(), unexpectedIssue)
		if err != nil {
			t.Fatalf("Create(unexpectedIssue) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(unexpectedInfo.Path, "unexpected-feature.txt"), []byte("unexpected feature\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, unexpectedInfo.Path, "add", "unexpected-feature.txt")
		runGit(t, unexpectedInfo.Path, "commit", "-m", "Add unexpected feature")
		unexpectedHead := strings.TrimSpace(runGit(t, unexpectedInfo.Path, "rev-parse", "HEAD"))
		unexpectedStaging := filepath.Join(restarted.root, "landing-"+unexpectedInfo.Key)

		unexpectedCmd := `printf 'unexpected validation commit\n' > unexpected-validation.txt && git add unexpected-validation.txt && git -c user.name=Test -c user.email=test@example.com commit --no-verify -m 'Unexpected validation commit'`
		landedUnexpected, landErr := restarted.LandChange(t.Context(), unexpectedInfo, unexpectedIssue, LandOptions{
			HeadSHA:           unexpectedHead,
			Method:            "squash",
			Message:           "Land with unexpected validation commit",
			TargetBranch:      targetBranch,
			ValidationCommand: unexpectedCmd,
		})
		var headMovedRefusal *LandRefusal
		if !errors.As(landErr, &headMovedRefusal) || headMovedRefusal.Kind != LandRefusalHeadMoved {
			t.Fatalf("LandChange() with unexpected validation commit error = %v, want %s refusal", landErr, LandRefusalHeadMoved)
		}
		if _, statErr := os.Stat(unexpectedStaging); statErr != nil {
			t.Fatalf("deferred landing cleanup removed staging worktree with unexpected detached commit: %v", statErr)
		}
		if got, err := os.ReadFile(filepath.Join(unexpectedStaging, "unexpected-validation.txt")); err != nil || string(got) != "unexpected validation commit\n" {
			t.Fatalf("unexpected validation commit file lost or changed: content=%q err=%v", string(got), err)
		}
		preservedHead := strings.TrimSpace(runGit(t, unexpectedStaging, "rev-parse", "HEAD"))
		if preservedHead == landedUnexpected.BaseBefore || preservedHead == head {
			t.Fatalf("deferred landing cleanup moved HEAD away from unexpected commit: got %s (base=%s)", preservedHead, landedUnexpected.BaseBefore)
		}
		if gotMsg := strings.TrimSpace(runGit(t, unexpectedStaging, "log", "-1", "--format=%s", "HEAD")); gotMsg != "Unexpected validation commit" {
			t.Fatalf("preserved staging HEAD subject = %q, want %q", gotMsg, "Unexpected validation commit")
		}
		if _, statErr := os.Stat(filepath.Join(restarted.root, cleanupOwnershipRecordRelativePath(unexpectedStaging))); statErr != nil {
			t.Fatalf("deferred landing cleanup removed ownership record for preserved staging worktree: %v", statErr)
		}

		// Deferred landing detach must refuse ignored-file collisions when base tracks a
		// file that the integrated head removed and ignored, preserving the unpublished bytes.
		const (
			baseCollisionContent        = "base tracked collision content\n"
			unpublishedCollisionContent = "unpublished ignored collision bytes\n"
		)
		runGit(t, backend.sourceRoot, "fetch", "origin", targetBranch)
		runGit(t, backend.sourceRoot, "reset", "--hard", "FETCH_HEAD")
		baseCollisionFile := filepath.Join(backend.sourceRoot, "ignored-collision.txt")
		if err := os.WriteFile(baseCollisionFile, []byte(baseCollisionContent), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, backend.sourceRoot, "add", "ignored-collision.txt")
		runGit(t, backend.sourceRoot, "commit", "-m", "Track ignored-collision.txt on base")
		runGit(t, backend.sourceRoot, "push", "origin", "HEAD:"+targetBranch)

		collisionIssue := Issue{ID: "wi_landing_ignored_collision", Identifier: "repo#1055"}
		collisionInfo, err := restarted.Create(t.Context(), collisionIssue)
		if err != nil {
			t.Fatalf("Create(collisionIssue) error = %v", err)
		}
		runGit(t, collisionInfo.Path, "rm", "ignored-collision.txt")
		gitignorePath := filepath.Join(collisionInfo.Path, ".gitignore")
		existingIgnore, readIgnoreErr := os.ReadFile(gitignorePath)
		if readIgnoreErr != nil && !errors.Is(readIgnoreErr, fs.ErrNotExist) {
			t.Fatal(readIgnoreErr)
		}
		if err := os.WriteFile(gitignorePath, append(existingIgnore, []byte("ignored-collision.txt\n")...), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, collisionInfo.Path, "add", ".gitignore")
		runGit(t, collisionInfo.Path, "commit", "-m", "Remove and ignore ignored-collision.txt")
		collisionHead := strings.TrimSpace(runGit(t, collisionInfo.Path, "rev-parse", "HEAD"))
		collisionStaging := filepath.Join(restarted.root, "landing-"+collisionInfo.Key)

		collisionCmd := `printf 'unpublished ignored collision bytes\n' > ignored-collision.txt && exit 1`
		if _, landErr := restarted.LandChange(t.Context(), collisionInfo, collisionIssue, LandOptions{
			HeadSHA:           collisionHead,
			Method:            "squash",
			Message:           "Land with ignored-file collision",
			TargetBranch:      targetBranch,
			ValidationCommand: collisionCmd,
		}); landErr == nil {
			t.Fatal("LandChange() with failing validation command succeeded, want error")
		}
		if _, statErr := os.Stat(collisionStaging); statErr != nil {
			t.Fatalf("deferred landing cleanup removed staging worktree with unpublished ignored-file collision: %v", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(collisionStaging, "ignored-collision.txt")); readErr != nil || string(got) != unpublishedCollisionContent {
			t.Fatalf("unpublished ignored-file collision bytes lost or overwritten: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(filepath.Join(restarted.root, cleanupOwnershipRecordRelativePath(collisionStaging))); statErr != nil {
			t.Fatalf("deferred landing cleanup removed ownership record for preserved collision staging worktree: %v", statErr)
		}
		if list := runGit(t, backend.sourceRoot, "worktree", "list", "--porcelain"); !strings.Contains(list, filepath.ToSlash(collisionStaging)) {
			t.Fatalf("deferred landing cleanup removed Git registration for preserved collision staging worktree:\n%s", list)
		}

		// Production native landing cleanup verifies staging contents outside the shared
		// source-operation lock (INV-21) while still retiring the staging checkout and registration.
		nativeIssue := Issue{ID: "wi_landing_native_lock", Identifier: "repo#1056"}
		nativeInfo, err := restarted.Create(t.Context(), nativeIssue)
		if err != nil {
			t.Fatalf("Create(nativeIssue) error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(nativeInfo.Path, "native-lock.txt"), []byte("native landing lock test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit(t, nativeInfo.Path, "add", "native-lock.txt")
		runGit(t, nativeInfo.Path, "commit", "-m", "Add native landing lock test")
		nativeHead := strings.TrimSpace(runGit(t, nativeInfo.Path, "rev-parse", "HEAD"))
		nativeStaging := filepath.Join(restarted.root, "landing-"+nativeInfo.Key)

		var verifyPaths []string
		var lockErrors []error
		restarted.beforeLandingContentVerify = func(path string) {
			verifyPaths = append(verifyPaths, path)
			lockCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rel, lockErr := restarted.acquireSourceOperation(lockCtx)
			if lockErr != nil {
				lockErrors = append(lockErrors, lockErr)
				return
			}
			rel()
		}
		nativeLanded, nativeErr := restarted.LandChange(t.Context(), nativeInfo, nativeIssue, LandOptions{
			Native:       true,
			HeadSHA:      nativeHead,
			Method:       "squash",
			Message:      "Native land verifies staging outside shared lock",
			TargetBranch: targetBranch,
		})
		restarted.beforeLandingContentVerify = nil
		if nativeErr != nil {
			t.Fatalf("native LandChange() error = %v", nativeErr)
		}
		if nativeLanded.MergeSHA == "" {
			t.Fatalf("native LandChange() returned empty MergeSHA: %+v", nativeLanded)
		}
		if len(lockErrors) > 0 {
			t.Fatalf("shared source-operation lock was held during native landing content verification: %v", lockErrors)
		}
		verifiedStaging := false
		for _, path := range verifyPaths {
			if filepath.Clean(path) == filepath.Clean(nativeStaging) {
				verifiedStaging = true
				break
			}
		}
		if !verifiedStaging {
			t.Fatalf("expected beforeLandingContentVerify for %s, got %v", nativeStaging, verifyPaths)
		}
		if _, statErr := os.Stat(nativeStaging); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("native landing staging checkout was not retired: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(restarted.root, cleanupOwnershipRecordRelativePath(nativeStaging))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("native landing staging ownership record was not retired: %v", statErr)
		}
	})

	t.Run("preserves registered paginated and replaced landing directories from orphan sweep", func(t *testing.T) {
		t.Parallel()
		backend := retentionBackend(t)
		attachBareOrigin(t, backend.sourceRoot)

		operatorRoot := t.TempDir()
		operatorCount := maxLandingRegistrationScans + 6
		for i := range operatorCount {
			opPath := filepath.Join(operatorRoot, fmt.Sprintf("operator-%03d", i))
			runGit(t, backend.sourceRoot, "worktree", "add", "--detach", opPath, "HEAD")
		}

		makeAttemptLandingPath := func(attemptID, issueNum string) string {
			attempt := AttemptWorkspace{Organization: "org_first", Project: "prj_example", Attempt: attemptID}
			issue := Issue{ProjectID: "prj_example", ID: "wi_" + issueNum, Identifier: "prj_example#" + issueNum, AttemptWorkspace: attempt}
			return filepath.Join(backend.root, "landing-"+workspaceIssueKey(issue))
		}

		lockedLanding := makeAttemptLandingPath("attempt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2001")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", lockedLanding, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), lockedLanding); err != nil {
			t.Fatalf("recordLandingOwnership(lockedLanding) error = %v", err)
		}
		lockedAdminDir := strings.TrimSpace(runGit(t, lockedLanding, "rev-parse", "--absolute-git-dir"))
		runGit(t, backend.sourceRoot, "worktree", "lock", lockedLanding)
		if err := os.Chtimes(lockedLanding, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		dirtyLanding := makeAttemptLandingPath("attempt_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "2002")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", dirtyLanding, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), dirtyLanding); err != nil {
			t.Fatalf("recordLandingOwnership(dirtyLanding) error = %v", err)
		}
		dirtyAdminDir := strings.TrimSpace(runGit(t, dirtyLanding, "rev-parse", "--absolute-git-dir"))
		const dirtyContent = "unpublished landing work\n"
		if err := os.WriteFile(filepath.Join(dirtyLanding, "unpublished.txt"), []byte(dirtyContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dirtyLanding, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		cleanLanding := makeAttemptLandingPath("attempt_cccccccccccccccccccccccccccccccc", "2003")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", cleanLanding, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), cleanLanding); err != nil {
			t.Fatalf("recordLandingOwnership(cleanLanding) error = %v", err)
		}
		cleanAdminDir := strings.TrimSpace(runGit(t, cleanLanding, "rev-parse", "--absolute-git-dir"))
		if err := os.Chtimes(cleanLanding, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		replacedForeignRepo := makeAttemptLandingPath("attempt_dddddddddddddddddddddddddddddddd", "2004")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", replacedForeignRepo, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), replacedForeignRepo); err != nil {
			t.Fatalf("recordLandingOwnership(replacedForeignRepo) error = %v", err)
		}
		replacedForeignAdmin := strings.TrimSpace(runGit(t, replacedForeignRepo, "rev-parse", "--absolute-git-dir"))
		if err := os.RemoveAll(replacedForeignAdmin); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacedForeignRepo, filepath.Join(t.TempDir(), "old-foreign-repo")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(replacedForeignRepo, 0o700); err != nil {
			t.Fatal(err)
		}
		runGit(t, replacedForeignRepo, "init")
		const foreignContent = "foreign operator repo\n"
		if err := os.WriteFile(filepath.Join(replacedForeignRepo, "foreign.txt"), []byte(foreignContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(replacedForeignRepo, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		replacedPlainDir := makeAttemptLandingPath("attempt_eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "2005")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", replacedPlainDir, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), replacedPlainDir); err != nil {
			t.Fatalf("recordLandingOwnership(replacedPlainDir) error = %v", err)
		}
		replacedPlainAdmin := strings.TrimSpace(runGit(t, replacedPlainDir, "rev-parse", "--absolute-git-dir"))
		if err := os.RemoveAll(replacedPlainAdmin); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacedPlainDir, filepath.Join(t.TempDir(), "old-plain-dir")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(replacedPlainDir, 0o700); err != nil {
			t.Fatal(err)
		}
		const plainContent = "operator replacement dir\n"
		if err := os.WriteFile(filepath.Join(replacedPlainDir, "operator-note.txt"), []byte(plainContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(replacedPlainDir, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		genuineOrphan := makeAttemptLandingPath("attempt_ffffffffffffffffffffffffffffffff", "2006")
		runGit(t, backend.sourceRoot, "worktree", "add", "--detach", genuineOrphan, "HEAD")
		if err := backend.recordLandingOwnership(t.Context(), genuineOrphan); err != nil {
			t.Fatalf("recordLandingOwnership(genuineOrphan) error = %v", err)
		}
		genuineOrphanAdmin := strings.TrimSpace(runGit(t, genuineOrphan, "rev-parse", "--absolute-git-dir"))
		if err := os.RemoveAll(genuineOrphanAdmin); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(genuineOrphan, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}

		req := RetentionRequest{
			Now:          now,
			Organization: "org_first",
			Project:      "prj_example",
		}
		for pass := 1; pass <= 6; pass++ {
			_, _ = backend.SweepRetention(WithCleanupBatch(t.Context(), 8), req)
		}

		if _, statErr := os.Stat(lockedLanding); statErr != nil {
			t.Fatalf("locked paginated landing worktree was removed: %v", statErr)
		}
		if _, statErr := os.Stat(lockedAdminDir); statErr != nil {
			t.Fatalf("locked paginated landing registration was removed: %v", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(dirtyLanding, "unpublished.txt")); readErr != nil || string(got) != dirtyContent {
			t.Fatalf("dirty paginated landing worktree was removed or altered: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(dirtyAdminDir); statErr != nil {
			t.Fatalf("dirty paginated landing registration was removed: %v", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(replacedForeignRepo, "foreign.txt")); readErr != nil || string(got) != foreignContent {
			t.Fatalf("replaced foreign git repo at landing path was removed or altered: content=%q err=%v", string(got), readErr)
		}
		if gitInfo, statErr := os.Lstat(filepath.Join(replacedForeignRepo, ".git")); statErr != nil || !gitInfo.IsDir() {
			t.Fatalf("replaced foreign git repo .git directory missing: info=%v err=%v", gitInfo, statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(replacedPlainDir, "operator-note.txt")); readErr != nil || string(got) != plainContent {
			t.Fatalf("replaced plain directory at landing path was removed or altered: content=%q err=%v", string(got), readErr)
		}
		if _, statErr := os.Stat(cleanLanding); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean expired paginated landing checkout was not retired: %v", statErr)
		}
		if _, statErr := os.Stat(cleanAdminDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("clean expired paginated landing registration was not retired: %v", statErr)
		}
		if _, statErr := os.Stat(genuineOrphan); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("genuine orphan landing checkout was not retired: %v", statErr)
		}
		if _, statErr := os.Stat(filepath.Join(backend.root, cleanupOwnershipRecordRelativePath(genuineOrphan))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("genuine orphan landing ownership record was not retired: %v", statErr)
		}
	})
}
