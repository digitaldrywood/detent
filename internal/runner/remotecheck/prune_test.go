package remotecheck

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestActiveTrackerOverlapAndRefcount(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	alphaChild := filepath.Join(alpha, "sub")
	alphaSibling := filepath.Join(root, "alpha-two")

	tracker := NewActiveTracker()
	release1 := tracker.Acquire(alpha)
	release2 := tracker.Acquire(alpha)

	cases := []struct {
		name string
		path string
		want bool
	}{
		{name: "exact", path: alpha, want: true},
		{name: "child", path: alphaChild, want: true},
		{name: "parent", path: root, want: true},
		{name: "prefix-sibling", path: alphaSibling, want: false},
		{name: "empty", path: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tracker.IsActive(tc.path); got != tc.want {
				t.Fatalf("IsActive(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}

	release1()
	release1()
	if !tracker.IsActive(alpha) {
		t.Fatal("expected path to remain active while second lease is held")
	}
	if tracker.HasOtherActive(alpha) {
		t.Fatal("expected HasOtherActive(alpha) to be false when only alpha is active")
	}
	if !tracker.HasOtherActive(alphaSibling) {
		t.Fatal("expected HasOtherActive(alphaSibling) to be true while alpha is active")
	}

	release2()
	if tracker.IsActive(alpha) {
		t.Fatal("expected path to become inactive after all leases released")
	}
	if tracker.HasOtherActive(alphaSibling) {
		t.Fatal("expected HasOtherActive to be false after all leases released")
	}
}

func TestWarmCheckoutPruneDiskScenarios(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	staleTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-5 * time.Minute)

	writeSized := func(t *testing.T, path string, size int, modTime time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if !modTime.IsZero() {
			_ = os.Chtimes(path, modTime, modTime)
			_ = os.Chtimes(filepath.Dir(path), modTime, modTime)
		}
	}

	t.Run("aggregate cache budget removes read-only go mod cache and temp files", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		homeCache := filepath.Join(base, "home", ".cache", "blob")
		goModDir := filepath.Join(base, "home", "go", "pkg", "mod", "example.com", "pkg@v1.0.0")
		goModFile := filepath.Join(goModDir, "mod.go")
		tmpArtifact := filepath.Join(base, ".tmp-leftover", "data")

		writeSized(t, homeCache, 512, freshTime)
		writeSized(t, goModFile, 512, freshTime)
		writeSized(t, tmpArtifact, 64, freshTime)
		if err := os.Chmod(goModFile, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(goModDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(goModDir, 0o700)
			_ = os.Chmod(goModFile, 0o600)
		})

		wc := &WarmCheckout{
			CacheBaseDir:  base,
			MaxCacheBytes: 256,
			MinFreeBytes:  1024,
			Now:           func() time.Time { return now },
			FreeBytes:     func(string) (uint64, error) { return 8192, nil },
		}
		wc.pruneDisk(t.Context())

		for _, removed := range []string{
			filepath.Join(base, ".tmp-leftover"),
			filepath.Join(base, "home", ".cache"),
			filepath.Join(base, "home", "go", "pkg", "mod"),
		} {
			if _, err := os.Stat(removed); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be pruned, stat err = %v", removed, err)
			}
		}
	})

	t.Run("shared cache budget clears contents but preserves symlink target dirs", func(t *testing.T) {
		t.Parallel()
		shared := t.TempDir()
		goBuild := filepath.Join(shared, "go-build")
		detentCache := filepath.Join(shared, "detent")
		goMod := filepath.Join(shared, "go-mod")
		tmpDir := filepath.Join(shared, ".tmp-download")

		writeSized(t, filepath.Join(detentCache, "a.bin"), 400, freshTime)
		writeSized(t, filepath.Join(goBuild, "b.bin"), 400, freshTime)
		writeSized(t, filepath.Join(goMod, "c.bin"), 400, freshTime)
		writeSized(t, filepath.Join(tmpDir, "d.bin"), 64, freshTime)

		wc := &WarmCheckout{
			SharedCacheDir:      shared,
			MaxSharedCacheBytes: 500,
			MinFreeBytes:        1024,
			Now:                 func() time.Time { return now },
			FreeBytes:           func(string) (uint64, error) { return 8192, nil },
		}
		wc.pruneDisk(t.Context())

		if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", tmpDir, err)
		}
		for _, keptDir := range []string{detentCache, goBuild, goMod} {
			info, err := os.Stat(keptDir)
			if err != nil || !info.IsDir() {
				t.Fatalf("expected shared cache subdir %s to remain a directory, err=%v", keptDir, err)
			}
		}
		if _, err := os.Stat(filepath.Join(detentCache, "a.bin")); !os.IsNotExist(err) {
			t.Fatalf("expected detent cache entry to be cleared, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(goBuild, "b.bin")); !os.IsNotExist(err) {
			t.Fatalf("expected go-build cache entry to be cleared, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(goMod, "c.bin")); err != nil {
			t.Fatalf("expected go-mod to be preserved once within budget, err=%v", err)
		}
	})

	t.Run("stale workspace artifacts pruned while active checkouts and fresh siblings preserved", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		workRoot := filepath.Join(root, "work")
		sharedCache := filepath.Join(root, "cache")

		ownProject := filepath.Join(workRoot, "prj_own")
		ownCheckout := filepath.Join(ownProject, ".detent", "remote-check", "checkout", "prj_own")
		ownCache := filepath.Join(ownProject, ".detent", "remote-check", "cache", "prj_own")

		activeProject := filepath.Join(workRoot, "prj_active")
		activeCheckout := filepath.Join(activeProject, ".detent", "remote-check", "checkout", "prj_active")
		activeCache := filepath.Join(activeProject, ".detent", "remote-check", "cache", "prj_active")

		staleProject := filepath.Join(workRoot, "prj_stale")
		staleCheckout := filepath.Join(staleProject, ".detent", "remote-check", "checkout", "prj_stale")
		staleCache := filepath.Join(staleProject, ".detent", "remote-check", "cache", "prj_stale")
		agentWorktree := filepath.Join(staleProject, ".detent", "workspaces", "wt-agent")
		staleTmp := filepath.Join(workRoot, ".tmp-orphan")

		freshProject := filepath.Join(workRoot, "prj_fresh")
		freshCheckout := filepath.Join(freshProject, ".detent", "remote-check", "checkout", "prj_fresh")

		for _, dir := range []string{ownCheckout, ownCache, sharedCache} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		writeSized(t, filepath.Join(ownCheckout, "tracked.txt"), 16, staleTime)
		writeSized(t, filepath.Join(activeCheckout, "in-flight.txt"), 16, staleTime)
		writeSized(t, filepath.Join(activeCache, "gocache", "obj"), 16, staleTime)
		writeSized(t, filepath.Join(staleCheckout, "old.txt"), 16, staleTime)
		writeSized(t, filepath.Join(staleCache, "old.bin"), 16, staleTime)
		writeSized(t, filepath.Join(agentWorktree, "wt.txt"), 16, staleTime)
		writeSized(t, filepath.Join(staleTmp, "junk"), 16, staleTime)
		writeSized(t, filepath.Join(freshCheckout, "recent.txt"), 16, freshTime)
		writeSized(t, filepath.Join(staleProject, "README.md"), 16, staleTime)

		for _, dir := range []string{activeCheckout, activeCache, staleCheckout, staleCache, agentWorktree, staleTmp} {
			_ = os.Chtimes(dir, staleTime, staleTime)
		}
		_ = os.Chtimes(freshCheckout, freshTime, freshTime)

		active := NewActiveTracker()
		release := active.Acquire(activeCheckout, activeCache)
		defer release()

		wc := &WarmCheckout{
			Dir:            ownCheckout,
			CacheBaseDir:   ownCache,
			WorkspaceRoot:  workRoot,
			SharedCacheDir: sharedCache,
			Active:         active,
			StaleAge:       30 * time.Minute,
			MinFreeBytes:   1024,
			Now:            func() time.Time { return now },
			FreeBytes:      func(string) (uint64, error) { return 8192, nil },
		}
		wc.pruneDisk(t.Context())

		for _, removed := range []string{staleCheckout, staleCache, staleTmp} {
			if _, err := os.Stat(removed); !os.IsNotExist(err) {
				t.Fatalf("expected stale path %s to be pruned, err=%v", removed, err)
			}
		}
		for _, kept := range []string{
			filepath.Join(ownCheckout, "tracked.txt"),
			filepath.Join(activeCheckout, "in-flight.txt"),
			filepath.Join(activeCache, "gocache", "obj"),
			filepath.Join(agentWorktree, "wt.txt"),
			filepath.Join(freshCheckout, "recent.txt"),
			filepath.Join(staleProject, "README.md"),
		} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("expected path %s to be preserved, err=%v", kept, err)
			}
		}
	})

	t.Run("low disk escalates to fresh non-active siblings and dot-cache without touching active checkouts", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		workRoot := filepath.Join(root, "work")
		sharedCache := filepath.Join(root, "cache")

		ownProject := filepath.Join(workRoot, "prj_own")
		ownCheckout := filepath.Join(ownProject, ".detent", "remote-check", "checkout", "prj_own")
		ownCache := filepath.Join(ownProject, ".detent", "remote-check", "cache", "prj_own")

		activeCheckout := filepath.Join(workRoot, "prj_active", ".detent", "remote-check", "checkout", "prj_active")
		freshSibling := filepath.Join(workRoot, "prj_other", ".detent", "remote-check", "checkout", "prj_other")

		writeSized(t, filepath.Join(ownCheckout, ".cache", "tool.db"), 64, freshTime)
		writeSized(t, filepath.Join(ownCheckout, "keep.txt"), 16, freshTime)
		writeSized(t, filepath.Join(ownCheckout, ".git", "objects", "pack", "tmp_pack_abc"), 64, freshTime)
		writeSized(t, filepath.Join(ownCheckout, ".git", "objects", "tmp_obj_def"), 64, freshTime)
		writeSized(t, filepath.Join(ownCache, "home", ".cache", "x"), 64, freshTime)
		writeSized(t, filepath.Join(sharedCache, "go-build", "y"), 64, freshTime)
		writeSized(t, filepath.Join(activeCheckout, "running.txt"), 16, freshTime)
		writeSized(t, filepath.Join(freshSibling, "idle.txt"), 16, freshTime)

		active := NewActiveTracker()
		releaseOwn := active.Acquire(ownCheckout, ownCache)
		defer releaseOwn()
		releaseOther := active.Acquire(activeCheckout)

		wc := &WarmCheckout{
			Dir:            ownCheckout,
			CacheBaseDir:   ownCache,
			WorkspaceRoot:  workRoot,
			SharedCacheDir: sharedCache,
			Active:         active,
			MinFreeBytes:   4096,
			Now:            func() time.Time { return now },
			FreeBytes:      func(string) (uint64, error) { return 512, nil },
		}
		wc.CleanScratch(t.Context())

		for _, removed := range []string{
			filepath.Join(ownCheckout, ".cache"),
			filepath.Join(ownCheckout, ".git", "objects", "pack", "tmp_pack_abc"),
			filepath.Join(ownCheckout, ".git", "objects", "tmp_obj_def"),
			filepath.Join(ownCache, "home", ".cache"),
			freshSibling,
		} {
			if _, err := os.Stat(removed); !os.IsNotExist(err) {
				t.Fatalf("expected low-disk path %s to be pruned, err=%v", removed, err)
			}
		}
		for _, kept := range []string{
			filepath.Join(ownCheckout, "keep.txt"),
			filepath.Join(activeCheckout, "running.txt"),
			filepath.Join(sharedCache, "go-build", "y"),
		} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("expected protected path %s to remain while other checkout is active, err=%v", kept, err)
			}
		}

		releaseOther()
		wc.CleanScratch(t.Context())
		if _, err := os.Stat(filepath.Join(sharedCache, "go-build", "y")); !os.IsNotExist(err) {
			t.Fatalf("expected shared cache entry to be cleared once no other checkout is active, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(sharedCache, "go-build")); err != nil {
			t.Fatalf("expected shared cache subdir to remain after clearing, err=%v", err)
		}
	})

	t.Run("symlinks under workspace remote-check paths never delete outside checkout", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		workRoot := filepath.Join(root, "work")

		ownProject := filepath.Join(workRoot, "prj_own")
		ownCheckout := filepath.Join(ownProject, ".detent", "remote-check", "checkout", "prj_own")
		ownCache := filepath.Join(ownProject, ".detent", "remote-check", "cache", "prj_own")
		for _, dir := range []string{ownCheckout, ownCache} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}

		cases := []struct {
			name        string
			projectDir  string
			linkRel     string
			outsideFile string
		}{
			{
				name:        "cache symlink",
				projectDir:  filepath.Join(workRoot, "prj_link_cache"),
				linkRel:     filepath.Join(".detent", "remote-check", "cache"),
				outsideFile: filepath.Join("stale_entry", "victim.txt"),
			},
			{
				name:        "checkout symlink",
				projectDir:  filepath.Join(workRoot, "prj_link_checkout"),
				linkRel:     filepath.Join(".detent", "remote-check", "checkout"),
				outsideFile: filepath.Join("stale_entry", "victim.txt"),
			},
			{
				name:        "remote-check symlink",
				projectDir:  filepath.Join(workRoot, "prj_link_remotecheck"),
				linkRel:     filepath.Join(".detent", "remote-check"),
				outsideFile: filepath.Join(".tmp-victim", "victim.txt"),
			},
			{
				name:        "dot-detent symlink",
				projectDir:  filepath.Join(workRoot, "prj_link_dotdetent"),
				linkRel:     ".detent",
				outsideFile: filepath.Join("remote-check", "cache", "stale_entry", "victim.txt"),
			},
		}

		outsideVictims := make([]string, 0, len(cases))
		cacheSymlinkPath := ""
		remoteCheckSymlinkPath := ""
		for _, tc := range cases {
			outsideDir := filepath.Join(root, "outside-"+tc.name)
			victimPath := filepath.Join(outsideDir, tc.outsideFile)
			writeSized(t, victimPath, 32, staleTime)
			_ = os.Chtimes(filepath.Dir(victimPath), staleTime, staleTime)

			linkPath := filepath.Join(tc.projectDir, tc.linkRel)
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideDir, linkPath); err != nil {
				t.Fatal(err)
			}
			outsideVictims = append(outsideVictims, victimPath)
			if tc.name == "cache symlink" {
				cacheSymlinkPath = linkPath
			}
			if tc.name == "remote-check symlink" {
				remoteCheckSymlinkPath = linkPath
			}
		}

		realStaleCache := filepath.Join(workRoot, "prj_real", ".detent", "remote-check", "cache", "stale_real")
		writeSized(t, filepath.Join(realStaleCache, "old.bin"), 16, staleTime)
		_ = os.Chtimes(realStaleCache, staleTime, staleTime)

		wc := &WarmCheckout{
			Dir:           ownCheckout,
			CacheBaseDir:  ownCache,
			WorkspaceRoot: workRoot,
			StaleAge:      30 * time.Minute,
			MinFreeBytes:  1024,
			Now:           func() time.Time { return now },
			FreeBytes:     func(string) (uint64, error) { return 8192, nil },
		}

		wc.pruneDisk(t.Context())
		wc.pruneUnprotectedChildren(cacheSymlinkPath, true, time.Time{})
		wc.pruneUnprotectedChildren(filepath.Join(workRoot, "prj_link_dotdetent", ".detent", "remote-check", "cache"), true, time.Time{})
		wc.pruneUnprotectedChildren(filepath.Join(workRoot, "prj_link_remotecheck", ".detent", "remote-check", "cache"), true, time.Time{})
		wc.pruneTempEntriesInDir(remoteCheckSymlinkPath, true, time.Time{})
		wc.pruneTempEntriesInDir(filepath.Join(workRoot, "prj_link_dotdetent", ".detent", "remote-check"), true, time.Time{})

		standalone := &WarmCheckout{}
		standalone.pruneUnprotectedChildren(filepath.Join(workRoot, "prj_link_dotdetent", ".detent", "remote-check", "cache"), true, time.Time{})
		standalone.pruneTempEntriesInDir(filepath.Join(workRoot, "prj_link_dotdetent", ".detent", "remote-check"), true, time.Time{})

		for _, victim := range outsideVictims {
			if _, err := os.Stat(victim); err != nil {
				t.Fatalf("expected outside target file %s to remain untouched, err=%v", victim, err)
			}
		}
		if _, err := os.Stat(realStaleCache); !os.IsNotExist(err) {
			t.Fatalf("expected real stale cache dir %s to be pruned, stat err=%v", realStaleCache, err)
		}
	})

	t.Run("intermediate symlinks on current checkout and cache paths never delete outside", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			link func(t *testing.T, projectDir, outsideDir string) []string
		}{
			{
				name: "dot-detent symlink",
				link: func(t *testing.T, projectDir, outsideDir string) []string {
					t.Helper()
					victims := []string{
						filepath.Join(outsideDir, "remote-check", ".tmp-rc", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "cache", "prj_own", "gotmp", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "cache", "prj_own", ".tmp-cache", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "cache", "prj_own", "gocache", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "cache", "prj_own", "home", ".cache", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "checkout", "prj_own", ".cache", "victim.txt"),
						filepath.Join(outsideDir, "remote-check", "checkout", "prj_own", ".git", "objects", "tmp_obj_victim"),
						filepath.Join(outsideDir, "remote-check", "checkout", "prj_own", ".git", "objects", "pack", "tmp_pack_victim"),
					}
					for _, v := range victims {
						writeSized(t, v, 64, staleTime)
					}
					if err := os.MkdirAll(projectDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideDir, filepath.Join(projectDir, ".detent")); err != nil {
						t.Fatal(err)
					}
					return victims
				},
			},
			{
				name: "remote-check symlink",
				link: func(t *testing.T, projectDir, outsideDir string) []string {
					t.Helper()
					victims := []string{
						filepath.Join(outsideDir, ".tmp-rc", "victim.txt"),
						filepath.Join(outsideDir, "cache", "prj_own", "gotmp", "victim.txt"),
						filepath.Join(outsideDir, "cache", "prj_own", "gocache", "victim.txt"),
						filepath.Join(outsideDir, "cache", "prj_own", "home", ".cache", "victim.txt"),
						filepath.Join(outsideDir, "checkout", "prj_own", ".cache", "victim.txt"),
						filepath.Join(outsideDir, "checkout", "prj_own", ".git", "objects", "tmp_obj_victim"),
					}
					for _, v := range victims {
						writeSized(t, v, 64, staleTime)
					}
					if err := os.MkdirAll(filepath.Join(projectDir, ".detent"), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideDir, filepath.Join(projectDir, ".detent", "remote-check")); err != nil {
						t.Fatal(err)
					}
					return victims
				},
			},
			{
				name: "cache and checkout symlinks",
				link: func(t *testing.T, projectDir, outsideDir string) []string {
					t.Helper()
					outsideCache := filepath.Join(outsideDir, "ext-cache")
					outsideCheckout := filepath.Join(outsideDir, "ext-checkout")
					victims := []string{
						filepath.Join(outsideCache, "prj_own", "gotmp", "victim.txt"),
						filepath.Join(outsideCache, "prj_own", "gocache", "victim.txt"),
						filepath.Join(outsideCache, "prj_own", "home", "go", "pkg", "mod", "victim.txt"),
						filepath.Join(outsideCheckout, "prj_own", ".cache", "victim.txt"),
						filepath.Join(outsideCheckout, "prj_own", ".git", "objects", "pack", "tmp_pack_victim"),
					}
					for _, v := range victims {
						writeSized(t, v, 64, staleTime)
					}
					rcDir := filepath.Join(projectDir, ".detent", "remote-check")
					if err := os.MkdirAll(rcDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideCache, filepath.Join(rcDir, "cache")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideCheckout, filepath.Join(rcDir, "checkout")); err != nil {
						t.Fatal(err)
					}
					return victims
				},
			},
			{
				name: "nested home and dot-git symlinks",
				link: func(t *testing.T, projectDir, outsideDir string) []string {
					t.Helper()
					outsideHome := filepath.Join(outsideDir, "ext-home")
					outsideGit := filepath.Join(outsideDir, "ext-git")
					victims := []string{
						filepath.Join(outsideHome, ".cache", "victim.txt"),
						filepath.Join(outsideHome, ".local", "share", "victim.txt"),
						filepath.Join(outsideHome, "go", "pkg", "mod", "victim.txt"),
						filepath.Join(outsideGit, "objects", "tmp_obj_victim"),
						filepath.Join(outsideGit, "objects", "pack", "tmp_pack_victim"),
					}
					for _, v := range victims {
						writeSized(t, v, 64, staleTime)
					}
					ownCache := filepath.Join(projectDir, ".detent", "remote-check", "cache", "prj_own")
					ownCheckout := filepath.Join(projectDir, ".detent", "remote-check", "checkout", "prj_own")
					for _, dir := range []string{ownCache, ownCheckout} {
						if err := os.MkdirAll(dir, 0o700); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink(outsideHome, filepath.Join(ownCache, "home")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideGit, filepath.Join(ownCheckout, ".git")); err != nil {
						t.Fatal(err)
					}
					return victims
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				workRoot := filepath.Join(root, "work")
				projectDir := filepath.Join(workRoot, "prj_own")
				outsideDir := filepath.Join(root, "outside")
				victims := tc.link(t, projectDir, outsideDir)

				wc := &WarmCheckout{
					Dir:             filepath.Join(projectDir, ".detent", "remote-check", "checkout", "prj_own"),
					CacheBaseDir:    filepath.Join(projectDir, ".detent", "remote-check", "cache", "prj_own"),
					WorkspaceRoot:   workRoot,
					MaxGoCacheBytes: 1,
					MaxCacheBytes:   1,
					MinFreeBytes:    4096,
					StaleAge:        30 * time.Minute,
					Now:             func() time.Time { return now },
					FreeBytes:       func(string) (uint64, error) { return 512, nil },
				}
				wc.CleanScratch(t.Context())

				for _, victim := range victims {
					if _, err := os.Stat(victim); err != nil {
						t.Fatalf("expected outside target file %s to remain untouched, err=%v", victim, err)
					}
				}
			})
		}
	})
}

func TestWarmCheckoutRunGitGCBoundary(t *testing.T) {
	t.Parallel()

	initRepoWithLooseBlob := func(t *testing.T, dir string) (string, string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(t.Context(), dir, nil, "init", "-q"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(t.Context(), dir, nil, "config", "user.name", "Test User"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(t.Context(), dir, nil, "config", "user.email", "test@example.com"); err != nil {
			t.Fatal(err)
		}
		tracked := filepath.Join(dir, "tracked.txt")
		if err := os.WriteFile(tracked, []byte("tracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(t.Context(), dir, nil, "add", "tracked.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(t.Context(), dir, nil, "commit", "-q", "-m", "initial"); err != nil {
			t.Fatal(err)
		}
		scratch := filepath.Join(t.TempDir(), "unreachable.txt")
		if err := os.WriteFile(scratch, []byte("unreachable-loose-blob\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		oid, err := runGit(t.Context(), dir, nil, "hash-object", "-w", scratch)
		if err != nil {
			t.Fatal(err)
		}
		loosePath := filepath.Join(dir, ".git", "objects", oid[:2], oid[2:])
		if _, err := os.Stat(loosePath); err != nil {
			t.Fatalf("expected loose object %s to exist before gc: %v", loosePath, err)
		}
		return oid, loosePath
	}

	t.Run("incomplete dot-git inside parent repo does not walk up or mutate parent", func(t *testing.T) {
		t.Parallel()
		parentDir := filepath.Join(t.TempDir(), "parent")
		parentOID, parentLoosePath := initRepoWithLooseBlob(t, parentDir)

		nestedCheckout := filepath.Join(parentDir, "nested", "checkout")
		if err := os.MkdirAll(filepath.Join(nestedCheckout, ".git", "objects", "pack"), 0o700); err != nil {
			t.Fatal(err)
		}

		wc := &WarmCheckout{
			Dir:          nestedCheckout,
			MinFreeBytes: 4096,
			FreeBytes:    func(string) (uint64, error) { return 512, nil },
		}
		wc.pruneDisk(t.Context())

		if _, err := os.Stat(parentLoosePath); err != nil {
			t.Fatalf("expected parent unreachable loose object %s to remain untouched, err=%v", parentLoosePath, err)
		}
		if _, err := runGit(t.Context(), parentDir, nil, "cat-file", "-e", parentOID); err != nil {
			t.Fatalf("expected parent loose object %s to remain readable: %v", parentOID, err)
		}
		packEntries, err := os.ReadDir(filepath.Join(parentDir, ".git", "objects", "pack"))
		if err != nil {
			t.Fatal(err)
		}
		if len(packEntries) != 0 {
			t.Fatalf("expected parent pack dir to remain empty, found %d entries", len(packEntries))
		}
	})

	t.Run("real warm checkout still runs git gc under low disk", func(t *testing.T) {
		t.Parallel()
		checkoutDir := filepath.Join(t.TempDir(), "warm")
		oid, loosePath := initRepoWithLooseBlob(t, checkoutDir)

		wc := &WarmCheckout{
			Dir:          checkoutDir,
			MinFreeBytes: 4096,
			FreeBytes:    func(string) (uint64, error) { return 512, nil },
		}
		wc.pruneDisk(t.Context())

		if _, err := os.Stat(loosePath); !os.IsNotExist(err) {
			t.Fatalf("expected unreachable loose object %s to be pruned by git gc, stat err=%v", loosePath, err)
		}
		if _, err := runGit(t.Context(), checkoutDir, nil, "cat-file", "-e", oid); err == nil {
			t.Fatalf("expected unreachable object %s to be removed by git gc", oid)
		}
		if _, err := runGit(t.Context(), checkoutDir, nil, "rev-parse", "HEAD"); err != nil {
			t.Fatalf("expected warm checkout HEAD to remain valid after git gc: %v", err)
		}
	})
}

func TestClassifyCheckFailureDiskSpace(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "no space left on device",
			output: "fatal: write error: No space left on device",
			want:   tracker.RemoteCheckFailureInstance,
		},
		{
			name:   "enospc",
			output: "open /tmp/foo: ENOSPC",
			want:   tracker.RemoteCheckFailureInstance,
		},
		{
			name:   "normal test failure",
			output: "FAIL github.com/example/repo/pkg 0.12s",
			want:   tracker.RemoteCheckFailureSource,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyCheckFailure(tc.output, nil); got != tc.want {
				t.Fatalf("classifyCheckFailure(%q) = %q, want %q", tc.output, got, tc.want)
			}
		})
	}
}
