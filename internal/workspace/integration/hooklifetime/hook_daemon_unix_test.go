//go:build darwin || linux

package hooklifetime_test

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procstart"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() && os.Getenv("TEST_HOOK_CONTROL") == "" {
		os.Exit(0)
	}
	os.Exit(gitfixture.RunTests(m))
}

func TestDetachedHookHelper(t *testing.T) { runDetachedHook(t) }

func TestHookDaemonWorkspaceTeardown(t *testing.T) {
	for _, mode := range []string{
		"remove",
		"failed removal hook",
		"failed creation quarantine",
		"fresh checkout quarantine",
		"stale empty directory",
		"stale non-directory",
		"missing workspace path",
		"stale dirty worktree quarantine",
		"stale clean worktree removal",
		"retained worktree retry",
		"cleanup after failed setup",
	} {
		t.Run(mode, func(t *testing.T) {
			daemon := detachedHook(t)
			retained := detachedHook(t)
			useDaemonCandidates(t, daemon, retained)
			source := gitfixture.SourceRepo(t)
			hook := daemon.Command
			if mode == "failed creation quarantine" {
				hook += "; echo evidence > evidence; exit 19"
			}
			if mode == "cleanup after failed setup" {
				hook += `; git worktree lock "$PWD" && exit 19`
			}
			opts := workspace.LocalGitOptions{Root: t.TempDir(), SourceRoot: source, AutoBranch: true, Hooks: workspace.Hooks{AfterCreate: hook}}
			if mode == "failed removal hook" {
				opts.Hooks.BeforeRemove = "exit 21"
			}
			backend, err := workspace.NewLocalGit(opts)
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			issue := workspace.Issue{Identifier: "EXAMPLE-1"}
			info, err := backend.Create(ctx, issue)
			switch mode {
			case "failed creation quarantine":
				var failure *workspace.HookError
				if !errors.As(err, &failure) || failure.ExitCode != 19 {
					t.Fatalf("create error = %v", err)
				}
				entries, _ := filepath.Glob(filepath.Join(opts.Root, ".detent", "quarantine", "*", "evidence"))
				if len(entries) != 1 || gitfixture.ReadFile(t, entries[0]) != "evidence\n" {
					t.Fatalf("quarantine evidence %v after %v", entries, err)
				}
			case "cleanup after failed setup":
				var failure *workspace.HookError
				if !errors.As(err, &failure) || failure.ExitCode != 19 || !strings.Contains(err.Error(), "quarantine failed") {
					t.Fatalf("locked failed workspace = %v", err)
				}
				if daemon.Alive(t) {
					t.Fatal("detached service survived failed creation")
				}
				path := filepath.Join(opts.Root, "EXAMPLE-1")
				gitfixture.Git(t, source, "worktree", "unlock", path)
				issue.Terminal = true
				issue.LandedHeadSHA = strings.TrimSpace(gitfixture.Git(t, path, "rev-parse", "HEAD"))
				if _, err := backend.CleanupIssue(ctx, issue); err != nil {
					t.Fatalf("cleanup after failed setup = %v", err)
				}
				opts.Hooks.AfterCreate = "echo ready > hook-ready"
				reconfigured, err := workspace.ReconfigureBackend(backend, workspace.KindLocalGit, opts)
				if err != nil {
					t.Fatal(err)
				}
				fresh, err := reconfigured.Create(ctx, workspace.Issue{Identifier: "EXAMPLE-1"})
				if err != nil {
					t.Fatalf("retry after cleanup = %v", err)
				}
				if !fresh.Created || gitfixture.ReadFile(t, filepath.Join(fresh.Path, "hook-ready")) != "ready\n" {
					t.Fatalf("retry did not recreate workspace: %+v", fresh)
				}
				return
			case "retained worktree retry":
				if err != nil || !daemon.Alive(t) {
					t.Fatalf("service failed to start: %v", err)
				}
				retry, err := backend.Create(ctx, issue)
				if err != nil {
					t.Fatalf("retained retry create = %v", err)
				}
				if retry.Created || !daemon.Alive(t) {
					t.Fatalf("retained retry created=%t alive=%t, want false and true", retry.Created, daemon.Alive(t))
				}
				daemon.Request(t)
				issue.Terminal = true
				issue.LandedHeadSHA = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
				if _, err := backend.CleanupIssue(ctx, issue); err != nil {
					t.Fatalf("cleanup retained worktree = %v", err)
				}
			case "stale empty directory", "stale non-directory", "missing workspace path", "stale dirty worktree quarantine", "stale clean worktree removal":
				if err != nil || !daemon.Alive(t) {
					t.Fatalf("service failed to start: %v", err)
				}
				opts.Hooks.AfterCreate = retained.Command
				withRetained, err := workspace.ReconfigureBackend(backend, workspace.KindLocalGit, opts)
				if err != nil {
					t.Fatal(err)
				}
				retainedIssue := workspace.Issue{Identifier: "EXAMPLE-2"}
				retainedInfo, err := withRetained.Create(ctx, retainedIssue)
				if err != nil || !retained.Alive(t) {
					t.Fatalf("retained sibling service failed to start: %v", err)
				}
				retainedIssue.Terminal = true
				retainedIssue.LandedHeadSHA = strings.TrimSpace(gitfixture.Git(t, retainedInfo.Path, "rev-parse", "HEAD"))
				t.Cleanup(func() {
					if _, err := backend.CleanupIssue(context.Background(), retainedIssue); err != nil {
						t.Errorf("cleanup retained sibling: %v", err)
					}
				})
				shellDir := info.Path
				if mode == "stale empty directory" || mode == "stale non-directory" || mode == "missing workspace path" {
					shellDir = opts.Root
				}
				shell := exec.Command("sh", "-c", `read -r reply && test "$reply" = alive`)
				shell.Dir = shellDir
				shell.Env = []string{"PATH=/usr/bin:/bin"}
				input, err := shell.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := shell.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					input.Close()
					if shell.ProcessState == nil {
						_ = shell.Wait()
					}
				})
				switch mode {
				case "stale empty directory":
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(info.Path, 0o700); err != nil {
						t.Fatal(err)
					}
				case "stale non-directory":
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(info.Path, []byte("stale-file"), 0o600); err != nil {
						t.Fatal(err)
					}
				case "missing workspace path":
					if err := os.RemoveAll(info.Path); err != nil {
						t.Fatal(err)
					}
				default:
					gitfixture.Git(t, info.Path, "checkout", "-b", "stale-other")
					if mode == "stale dirty worktree quarantine" {
						if err := os.WriteFile(filepath.Join(info.Path, "evidence"), []byte("stale\n"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				opts.Hooks.AfterCreate = ""
				next, err := workspace.ReconfigureBackend(backend, workspace.KindLocalGit, opts)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := next.Create(ctx, issue); err != nil {
					t.Fatalf("recover stale worktree = %v", err)
				}
				if mode == "stale dirty worktree quarantine" {
					entries, _ := filepath.Glob(filepath.Join(opts.Root, ".detent", "quarantine", "*", "evidence"))
					if len(entries) != 1 || gitfixture.ReadFile(t, entries[0]) != "stale\n" {
						t.Fatalf("quarantine evidence %v", entries)
					}
				}
				if !retained.Alive(t) {
					t.Fatal("retained sibling service stopped during stale worktree recovery")
				}
				retained.Request(t)
				_, writeErr := io.WriteString(input, "alive\n")
				if err := errors.Join(writeErr, shell.Wait()); err != nil {
					t.Fatalf("unrelated process in stale worktree: %v", err)
				}
			default:
				if err != nil || !daemon.Alive(t) {
					t.Fatalf("service failed to start: %v", err)
				}
				if mode == "remove" || mode == "failed removal hook" {
					issue.Terminal = true
					issue.LandedHeadSHA = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
					_, err = backend.CleanupIssue(ctx, issue)
				} else {
					opts.Hooks.AfterCreate = ""
					var next workspace.Backend
					next, err = workspace.ReconfigureBackend(backend, workspace.KindLocalGit, opts)
					if err != nil {
						t.Fatal(err)
					}
					issue.FreshCheckout = true
					_, err = next.Create(ctx, issue)
				}
				if mode == "failed removal hook" {
					var failure *workspace.HookError
					if !errors.As(err, &failure) || failure.ExitCode != 21 {
						t.Fatalf("removal failure = %v", err)
					}
					if _, err := os.Stat(info.Path); err != nil {
						t.Fatalf("retained checkout: %v", err)
					}
				} else if err != nil {
					t.Fatalf("teardown %s: %v", info.Path, err)
				}
			}
			if daemon.Alive(t) {
				t.Fatal("detached service still holds its lock after teardown")
			}
		})
	}
}

func TestCheckoutRemovalPreservesForeignProcesses(t *testing.T) {
	for _, kind := range []string{"filesystem", "local git"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()

			service := detachedHook(t)
			hooks := workspace.Hooks{AfterCreate: service.Command}
			var backend interface {
				workspace.IssueCleaner
				Create(context.Context, workspace.Issue) (workspace.Info, error)
			}
			var err error
			if kind == "filesystem" {
				backend, err = workspace.NewFilesystem(workspace.FilesystemOptions{Root: root, Hooks: hooks})
			} else {
				backend, err = workspace.NewLocalGit(workspace.LocalGitOptions{Root: root, SourceRoot: gitfixture.SourceRepo(t), AutoBranch: true, Hooks: hooks})
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, finish := workspace.WithHookProcesses(t.Context())
			t.Cleanup(func() {
				if err := finish(); err != nil {
					t.Error(err)
				}
			})
			issue := workspace.Issue{Identifier: "EXAMPLE-1"}
			info, err := backend.Create(ctx, issue)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "local git" {
				issue.Terminal = true
				issue.LandedHeadSHA = strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
			}
			other := detachedHook(t)
			scratch, err := workspace.PrepareWorkerScratch(t.Context(), info.Path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := workspace.CleanupWorkerScratch(t.Context(), info.Path, scratch); err != nil {
					t.Error(err)
				}
			})
			otherCommand := "unset DETENT_HOOK_OWNER DETENT_WORKSPACE; TEST_HOOK_CWD=" + shellQuote(info.Path) + " DETENT_WORKER_SCRATCH=" + shellQuote(scratch) + " " + other.Command
			otherBackend, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: root, Hooks: workspace.Hooks{AfterCreate: otherCommand}})
			if err != nil {
				t.Fatal(err)
			}
			otherCtx, stopOther := workspace.WithHookProcesses(t.Context())
			t.Cleanup(func() {
				if err := stopOther(); err != nil {
					t.Error(err)
				}
			})
			if _, err := otherBackend.Create(otherCtx, workspace.Issue{Identifier: "EXAMPLE-2"}); err != nil {
				t.Fatal(err)
			}
			shell := exec.Command("sh", "-c", `read -r reply && test "$reply" = alive`)
			shell.Dir = info.Path
			shell.Env = []string{"PATH=/usr/bin:/bin"}
			input, err := shell.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := shell.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				input.Close()
				if shell.ProcessState == nil {
					_ = shell.Wait()
				}
			})
			result, err := backend.CleanupIssue(ctx, issue)
			if err != nil {
				t.Fatal(err)
			}
			if result.Worktrees != 1 || service.Alive(t) {
				t.Fatalf("retirement = %+v, service alive = %t", result, service.Alive(t))
			}
			if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("workspace after removal: %v", err)
			}
			other.Request(t)
			_, writeErr := io.WriteString(input, "alive\n")
			if err := errors.Join(writeErr, shell.Wait()); err != nil {
				t.Fatalf("unmarked shell in retired checkout: %v", err)
			}
		})
	}
}

func TestHookOwnershipSurvivesMissingWorkspace(t *testing.T) {
	first := detachedHook(t)
	second := detachedHook(t)
	useDaemonCandidates(t, first, second)
	fs, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir(), Hooks: workspace.Hooks{AfterCreate: "TEST_HOOK_IGNORE_TERM=1 " + first.Command, BeforeRun: second.Command}})
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "EXAMPLE-1"}
	firstCtx, stopFirst := workspace.WithHookProcesses(t.Context())
	secondCtx, stopSecond := workspace.WithHookProcesses(t.Context())
	info, err := fs.Create(firstCtx, issue)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.BeforeRun(secondCtx, info, issue); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(info.Path, filepath.Join(t.TempDir(), "retained")); err != nil {
		t.Fatal(err)
	}
	if err := stopFirst(); err != nil {
		t.Fatal(err)
	}
	if first.Alive(t) || !second.Alive(t) {
		t.Fatal("first teardown did not stop just its own daemon")
	}
	if err := stopSecond(); err != nil {
		t.Fatal(err)
	}
	if second.Alive(t) {
		t.Fatal("second daemon survived its own teardown")
	}
}

func TestHookCleanupRetainsOwnerAfterInspectionFailure(t *testing.T) {
	daemon := detachedHook(t)
	useDaemonCandidates(t, daemon)
	ctx, cancel := context.WithCancel(t.Context())
	attempt, finish := workspace.WithHookProcesses(ctx)
	fs, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir(), Hooks: workspace.Hooks{AfterCreate: "echo setup > evidence; " + daemon.Command, BeforeRemove: "echo stopping > removed"}})
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "EXAMPLE-1"}
	scan := hookproc.ReapProcessScanner
	t.Cleanup(func() { hookproc.ReapProcessScanner = scan })
	hookproc.ReapProcessScanner = func(context.Context, string) ([]int, error) { return nil, nil }
	info, err := fs.Create(attempt, issue)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.CleanupIssue(t.Context(), issue); !errors.Is(err, workspace.ErrWorkspacePreserved) {
		t.Fatalf("cleanup while hooks are in use = %v", err)
	}
	if _, err := os.Stat(filepath.Join(info.Path, "removed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign attempt ran before_remove: %v", err)
	}
	cancel()
	unavailable := errors.New("process inventory unavailable")
	hookproc.ReapProcessScanner = func(ctx context.Context, path string) ([]int, error) {
		if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil || path != info.Path {
			t.Fatalf("invalid cleanup context or path %q: %v", path, ctx.Err())
		}
		return nil, unavailable
	}
	if err := finish(); !errors.Is(err, unavailable) {
		t.Fatalf("attempt cleanup error = %v", err)
	}
	hookproc.ReapProcessScanner = func(context.Context, string) ([]int, error) { return nil, nil }
	if _, err := fs.CleanupIssue(t.Context(), issue); err == nil {
		t.Fatalf("removal discarded failed hook ownership: %v", err)
	}
	if got := gitfixture.ReadFile(t, filepath.Join(info.Path, "evidence")); got != "setup\n" {
		t.Fatalf("retained evidence = %q", got)
	}
	hookproc.ReapProcessScanner = scan
	if _, err := fs.CleanupIssue(t.Context(), issue); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace still present: %v", err)
	}
}

func TestObservedHookDropsDescriptor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		captured bool
		other    bool
	}{
		{"captured PID and start time", true, false},
		{"observed writer only", false, false},
		{"another writer captured", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, finish := workspace.WithHookProcesses(t.Context())
			t.Cleanup(func() {
				if err := finish(); err != nil {
					t.Errorf("cleanup after fixture exit: %v", err)
				}
			})
			daemon := detachedHook(t)
			useDaemonCandidates(t, daemon)
			if !tc.captured {
				hookproc.ReapProcessScanner = func(context.Context, string) ([]int, error) { return nil, nil }
			}
			hook := "unset DETENT_HOOK_OWNER DETENT_WORKSPACE; TEST_HOOK_DROP_DESCRIPTOR=1 " + daemon.Command
			if tc.other {
				other := detachedHook(t)
				useDaemonCandidates(t, other)
				hook += " && " + other.Command
			}
			fs, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir(), Hooks: workspace.Hooks{
				AfterCreate: hook,
			}})
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "EXAMPLE-1"}
			info, err := fs.Create(attempt, issue)
			if err != nil {
				t.Fatal(err)
			}
			daemon.Request(t)
			err = finish()
			if tc.captured {
				if err != nil || daemon.Alive(t) {
					t.Fatalf("recorded service exit: cleanup = %v, alive = %t", err, daemon.Alive(t))
				}
				return
			}
			var unverified *workspace.HookExitUnverifiedError
			if !errors.As(err, &unverified) || !daemon.Alive(t) {
				t.Fatalf("unverified service exit: cleanup = %v, alive = %t", err, daemon.Alive(t))
			}
			if _, err := fs.CleanupIssue(attempt, issue); !errors.As(err, &unverified) {
				t.Fatalf("cleanup retry lost unverified exit: %v", err)
			}
			if _, err := os.Stat(info.Path); err != nil {
				t.Fatalf("retained workspace: %v", err)
			}
		})
	}
}

func TestHookDaemonHostDiscovery(t *testing.T) {
	for _, tc := range []struct{ name, hookPrefix string }{
		{"inherited descriptor", ""},
		{"closed descriptor", "exec 4>&-; "},
		{"cleared environment", "unset DETENT_HOOK_OWNER DETENT_WORKSPACE; "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, finish := workspace.WithHookProcesses(t.Context())
			t.Cleanup(func() {
				if err := finish(); err != nil {
					t.Error(err)
				}
			})
			daemon := detachedHook(t)
			fs, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: t.TempDir(), Hooks: workspace.Hooks{AfterCreate: tc.hookPrefix + daemon.Command}})
			if err != nil {
				t.Fatal(err)
			}
			prior := hookproc.ReapProcessScanner
			hookproc.ReapProcessScanner = hookproc.ProcessIDs
			t.Cleanup(func() { hookproc.ReapProcessScanner = prior })
			info, err := fs.Create(attempt, workspace.Issue{Identifier: "EXAMPLE-1"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(info.Path, filepath.Join(t.TempDir(), "retired")); err != nil {
				t.Fatal(err)
			}
			daemon.Request(t)
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			if daemon.Alive(t) {
				t.Fatal("native process inventory missed the detached hook")
			}
		})
	}
}

func TestManagedHookServiceLivesThroughWork(t *testing.T) {
	for _, tc := range []struct{ name, hookPrefix string }{
		{"detached", ""},
		{"hook process group", "TEST_HOOK_KEEP_GROUP=1 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			pinRoot, err := workspace.PrepareExecutionScratchRoot()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
				defer cancel()
				if err := workspace.CleanupScratchVolumes(cleanup, pinRoot); err != nil {
					t.Error(err)
				}
			})
			daemon := detachedHook(t)
			useDaemonCandidates(t, daemon)
			cacheRoot := t.TempDir()
			cache, err := toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(cacheRoot, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, finish := workspace.WithHookProcesses(cache.WithContext(t.Context()))
			t.Cleanup(func() {
				if err := finish(); err != nil {
					t.Error(err)
				}
			})
			hook := "printf ready > setup-result && " + tc.hookPrefix + daemon.Command
			backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{Root: t.TempDir(), SourceRoot: gitfixture.SourceRepo(t), AutoBranch: true, Hooks: workspace.Hooks{AfterCreate: hook}})
			if err != nil {
				t.Fatal(err)
			}
			info, err := backend.Create(ctx, workspace.Issue{Identifier: "EXAMPLE-1"})
			if err != nil {
				var failure *workspace.HookError
				if errors.As(err, &failure) {
					t.Logf("managed hook cause: %v", failure.Unwrap())
				}
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(info.Path, "setup-result")); err != nil || string(data) != "ready" {
				t.Fatalf("managed hook setup file: %q, %v", data, err)
			}
			scratch := daemon.Request(t)
			if _, err := os.Stat(scratch); err != nil {
				t.Fatalf("managed scratch during work: %v", err)
			}
			if err := finish(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("managed scratch after teardown: %v", err)
			}
			if daemon.Alive(t) {
				t.Fatal("managed hook service survived work")
			}
		})
	}
}

func TestLandingHookRetainsVerifiedService(t *testing.T) {
	t.Run("retained item after verified landing", func(t *testing.T) {
		daemon := detachedHook(t)
		useDaemonCandidates(t, daemon)
		source, remote := gitfixture.SourceRepo(t), gitfixture.BareRemote(t)
		gitfixture.Git(t, source, "remote", "add", "origin", remote)
		gitfixture.Git(t, source, "push", "-u", "origin", "main")
		backend, err := workspace.NewLocalGit(workspace.LocalGitOptions{
			Root: t.TempDir(), SourceRoot: source, AutoBranch: true, Hooks: workspace.Hooks{AfterCreate: daemon.Command},
		})
		if err != nil {
			t.Fatal(err)
		}
		issue := workspace.Issue{Identifier: "EXAMPLE-1"}
		info, err := backend.Create(t.Context(), issue)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.Path, "feature.txt"), []byte("feature\n"), 0600); err != nil {
			t.Fatal(err)
		}
		gitfixture.Git(t, info.Path, "add", "feature.txt")
		gitfixture.Git(t, info.Path, "commit", "-m", "Add feature")
		head := strings.TrimSpace(gitfixture.Git(t, info.Path, "rev-parse", "HEAD"))
		issue.RetainedLanding, issue.Landing = true, &workspace.LandOptions{HeadSHA: head, Method: "squash"}
		if err := backend.CleanupLanding(t.Context(), info, issue); err != nil || !daemon.Alive(t) {
			t.Fatalf("service did not survive before landing: %v", err)
		}
		if _, err := os.Stat(info.Path); err != nil {
			t.Fatalf("worktree did not survive before landing: %v", err)
		}
		landed, err := backend.LandChange(t.Context(), info, issue, *issue.Landing)
		if err != nil || landed.MergeSHA != strings.TrimSpace(gitfixture.Git(t, remote, "rev-parse", "refs/heads/main")) {
			t.Fatalf("landing was not verified on the target: %+v, %v", landed, err)
		}
		issue.Terminal, issue.LandedHeadSHA = true, head
		if err := backend.CleanupLanding(t.Context(), info, issue); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(info.Path); !errors.Is(err, os.ErrNotExist) || daemon.Alive(t) {
			t.Fatalf("retained worktree or service survived landing cleanup: %v", err)
		}
	})
	for _, foreign := range []bool{false, true} {
		name := "retained service"
		if foreign {
			name = "unowned writer"
		}
		t.Run(name, func(t *testing.T) {
			daemon := detachedHook(t)
			source := gitfixture.SourceRepo(t)
			const repository = "https://github.com/example/landing-hook"
			gitfixture.Git(t, source, "config", "remote.origin.url", repository)
			head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
			tools := t.TempDir()
			lsof, err := exec.LookPath("lsof")
			if err == nil {
				wrapper := "#!/bin/sh\nfor arg do\n  if [ \"$arg\" = -u ]; then echo 'injected UID-wide scan timeout' >&2; exit 2; fi\ndone\nexec " + shellQuote(lsof) + " \"$@\"\n"
				if err := os.WriteFile(filepath.Join(tools, "lsof"), []byte(wrapper), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			hook := "TEST_HOOK_KEEP_DESCRIPTOR=1 "
			if foreign {
				hook += hookproc.HookOwnerKey + "=foreign "
			}
			hook += daemon.Command + " && echo workspace-ready | tee ready"
			root := t.TempDir()
			opts := workspace.LocalGitOptions{Root: root, SourceRoot: source, Hooks: workspace.Hooks{AfterCreate: hook}}
			backend, err := workspace.NewLocalGit(opts)
			if err != nil {
				t.Fatal(err)
			}
			issue := workspace.Issue{Identifier: "EXAMPLE-1", Landing: &workspace.LandOptions{HeadSHA: head, Repository: repository}}
			info, err := backend.Create(t.Context(), issue)
			if foreign {
				var hookErr *workspace.HookError
				var unverified *workspace.HookExitUnverifiedError
				if !errors.As(err, &hookErr) || !errors.As(err, &unverified) || !strings.Contains(hookErr.Output, "workspace-ready") || !daemon.Alive(t) {
					t.Fatalf("unowned writer was accepted or signaled: %v", err)
				}
				_, retryErr := backend.Create(t.Context(), issue)
				if retryErr == nil {
					t.Fatal("reused a workspace with an unverified hook exit")
				}
				pid, start, err := daemonIdentity(daemon.control)
				if err != nil {
					t.Fatal(err)
				}
				if err := daemon.quit.Close(); err != nil {
					t.Fatal(err)
				}
				testenv.WaitUntil(t, t.Context(), func() error {
					alive, err := procstart.Matches(pid, start)
					if alive {
						return errors.New("waiting for unowned fixture to exit")
					}
					return err
				})
				_, retryErr = backend.Create(t.Context(), issue)
				if retryErr == nil || !strings.Contains(retryErr.Error(), "workspace quarantined at") {
					t.Fatalf("failed landing was not quarantined after process exit: %v", retryErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("after_create failed after service startup: %v", err)
			}
			if !daemon.Alive(t) || !strings.Contains(info.Path, string(filepath.Separator)+".detent"+string(filepath.Separator)+"landing"+string(filepath.Separator)) ||
				gitfixture.ReadFile(t, filepath.Join(info.Path, "ready")) != "workspace-ready\n" {
				t.Fatalf("landing workspace was not prepared with its live service: %s", info.Path)
			}
			restarted, err := workspace.NewLocalGit(opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.CleanupLanding(t.Context(), info, issue); !errors.Is(err, workspace.ErrWorkspacePreserved) || !daemon.Alive(t) {
				t.Fatalf("retiring verified service without its recorded owner: %v", err)
			}
			if err := backend.CleanupLanding(t.Context(), info, issue); err != nil {
				t.Fatal(err)
			}
			if daemon.Alive(t) {
				t.Fatal("service survived landing workspace retirement")
			}
		})
	}
}

func TestFailedLandingHookCannotBeReusedBeforeQuarantine(t *testing.T) {
	source := gitfixture.SourceRepo(t)
	const repository = "https://github.com/example/landing-hook"
	gitfixture.Git(t, source, "config", "remote.origin.url", repository)
	head := strings.TrimSpace(gitfixture.Git(t, source, "rev-parse", "HEAD"))
	root := t.TempDir()
	opts := workspace.LocalGitOptions{Root: root, SourceRoot: source, Hooks: workspace.Hooks{
		AfterCreate: `git worktree lock "$PWD" && exit 19`,
	}}
	backend, err := workspace.NewLocalGit(opts)
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "EXAMPLE-1", Landing: &workspace.LandOptions{HeadSHA: head, Repository: repository}}
	_, err = backend.Create(t.Context(), issue)
	var hook *workspace.HookError
	if !errors.As(err, &hook) || hook.ExitCode != 19 || !strings.Contains(err.Error(), "quarantine failed") {
		t.Fatalf("locked failed workspace: %v", err)
	}
	if _, err := backend.Create(t.Context(), issue); !errors.Is(err, workspace.ErrWorkspacePreserved) {
		t.Fatalf("reusing locked failed workspace: %v", err)
	}
	restarted, err := workspace.NewLocalGit(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Create(t.Context(), issue); !errors.Is(err, workspace.ErrWorkspacePreserved) {
		t.Fatalf("reusing failed workspace after restart: %v", err)
	}
	path := filepath.Join(root, ".detent", "landing", head, "EXAMPLE-1")
	gitfixture.Git(t, source, "worktree", "unlock", path)
	if _, err := restarted.Create(t.Context(), issue); err == nil || !strings.Contains(err.Error(), "workspace quarantined at") {
		t.Fatalf("retiring unlocked failed workspace: %v", err)
	}
	opts.Hooks.AfterCreate = "echo ready > hook-ready"
	reconfigured, err := workspace.ReconfigureBackend(restarted, workspace.KindLocalGit, opts)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := reconfigured.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.Created || gitfixture.ReadFile(t, filepath.Join(fresh.Path, "hook-ready")) != "ready\n" {
		t.Fatalf("failed hook setup skipped on retry: %+v", fresh)
	}
}

func TestFailedFilesystemHookCannotBeReusedAfterRestart(t *testing.T) {
	daemon := detachedHook(t)
	opts := workspace.FilesystemOptions{Root: t.TempDir(), Hooks: workspace.Hooks{
		AfterCreate: "TEST_HOOK_KEEP_DESCRIPTOR=1 " + hookproc.HookOwnerKey + "=foreign " + daemon.Command,
	}}
	backend, err := workspace.NewFilesystem(opts)
	if err != nil {
		t.Fatal(err)
	}
	issue := workspace.Issue{Identifier: "EXAMPLE-1"}
	if _, err := backend.Create(t.Context(), issue); err == nil || !daemon.Alive(t) {
		t.Fatalf("filesystem accepted an unowned hook writer: %v", err)
	}
	restarted, err := workspace.NewFilesystem(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Create(t.Context(), issue); !errors.Is(err, workspace.ErrWorkspacePreserved) {
		t.Fatalf("reusing failed filesystem workspace after restart: %v", err)
	}
	if _, err := restarted.CleanupIssue(t.Context(), issue); !errors.Is(err, workspace.ErrWorkspacePreserved) || !daemon.Alive(t) {
		t.Fatalf("retiring unverified filesystem hook after restart: %v", err)
	}
}

func TestFilesystemOutputFailureAllowsSetupRetry(t *testing.T) {
	opts := workspace.FilesystemOptions{Root: t.TempDir(), OutputRoot: t.TempDir(), Hooks: workspace.Hooks{AfterCreate: "echo ready > hook-ready"}}
	issue := workspace.Issue{Identifier: "EXAMPLE-1"}
	blocker := filepath.Join(opts.OutputRoot, issue.Identifier)
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	backend, err := workspace.NewFilesystem(opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Create(t.Context(), issue); err == nil {
		t.Fatal("setup proceeded without its output directory")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	fresh, err := backend.Create(t.Context(), issue)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.Created || gitfixture.ReadFile(t, filepath.Join(fresh.Path, "hook-ready")) != "ready\n" {
		t.Fatalf("hook did not run after output directory recovery: %+v", fresh)
	}
}
