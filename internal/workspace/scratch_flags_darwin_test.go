package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestCleanupWorkerScratchRemovesImmutablePins(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scratch, err := PrepareWorkerScratch(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	pins := filepath.Join(scratch, "go-cache-pins")
	if err := os.Mkdir(pins, 0o700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(pins, "output")
	if err := os.WriteFile(output, []byte("released export"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(output, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Chflags(output, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		if err := os.RemoveAll(scratch); err != nil {
			t.Error(err)
		}
	})
	if err := CleanupWorkerScratch(t.Context(), root, scratch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released scratch remains: %v", err)
	}
}

func TestRetireReleasedScratchRepairsVerifiedCacheLinks(t *testing.T) {
	for _, test := range []struct {
		name                    string
		cacheLink, externalLink bool
		batched                 bool
		mode                    os.FileMode
	}{
		{name: "scratch only"},
		{name: "scratch FIFO", mode: os.ModeNamedPipe},
		{name: "scratch symlink", mode: os.ModeSymlink},
		{name: "same project cache", cacheLink: true},
		{name: "same project cache across reconciliation calls", cacheLink: true, batched: true},
		{name: "external name", cacheLink: true, externalLink: true, batched: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			scratchRoot := filepath.Join(parent, "scratch")
			if err := os.Mkdir(scratchRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			owner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
			scratch, release, err := owner.AcquireScratch(t.Context(), scratchRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
			const body = "interrupted export"
			output := filepath.Join(scratch, "export")
			setFlags := unix.Chflags
			switch test.mode {
			case os.ModeNamedPipe:
				if err := unix.Mkfifo(output, 0o600); err != nil {
					t.Fatal(err)
				}
			case os.ModeSymlink:
				if err := os.Symlink("missing", output); err != nil {
					t.Fatal(err)
				}
				setFlags = func(path string, flags int) error {
					fd, err := unix.Open(path, unix.O_SYMLINK|unix.O_CLOEXEC, 0)
					if err != nil {
						return err
					}
					return errors.Join(unix.Fchflags(fd, flags), unix.Close(fd))
				}
			default:
				if err := os.WriteFile(output, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cacheRoot := filepath.Join(parent, "cache")
			cache, err := toolcache.NewManaged(t.Context(), cacheRoot, filepath.Join(parent, "owner"))
			if err != nil {
				t.Fatal(err)
			}
			cachePath, external := filepath.Join(cacheRoot, "output"), filepath.Join(parent, "external")
			retiredRoot := filepath.Join(scratchRoot, owner.Key()+"-execution-retired")
			retiredOutput := filepath.Join(retiredRoot, filepath.Base(scratch), "export")
			for _, link := range []struct {
				path    string
				enabled bool
			}{{cachePath, test.cacheLink}, {external, test.externalLink}} {
				if link.enabled {
					if err := os.Link(output, link.path); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := setFlags(output, unix.UF_IMMUTABLE); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, path := range []string{output, cachePath, external, retiredOutput} {
					if err := setFlags(path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Error(err)
					}
				}
			})
			release()
			ctx := t.Context()
			if test.cacheLink {
				ctx = toolcache.WithReleasedProjectCache(ctx, cacheRoot)
				_, releaseCache, err := cache.Use(ctx)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := releaseCache(); err != nil {
						t.Error(err)
					}
				})
				if retired, err := owner.RetireReleasedScratch(ctx, scratchRoot); retired || err == nil {
					t.Fatalf("retirement while cache is active = %t, %v", retired, err)
				}
				if err := releaseCache(); err != nil {
					t.Fatal(err)
				}
			}
			var retired bool
			if test.batched {
				var reclaimer toolcache.ReleasedScratchReclaimer
				t.Cleanup(func() {
					if err := reclaimer.Close(); err != nil {
						t.Error(err)
					}
				})
				retired, err = owner.RetireReleasedScratchBatch(ctx, scratchRoot, &reclaimer)
				if retired || err != nil {
					t.Fatalf("first reconciliation = %t, %v", retired, err)
				}
				for range 5 {
					retired, err = owner.RetireReleasedScratchBatch(ctx, scratchRoot, &reclaimer)
					if retired || err != nil {
						break
					}
				}
			} else {
				retired, err = owner.RetireReleasedScratch(ctx, scratchRoot)
			}
			if test.externalLink {
				if !retired || err != nil {
					t.Fatalf("retirement with external link = %t, %v", retired, err)
				}
				var stat unix.Stat_t
				if err := unix.Lstat(external, &stat); err != nil || stat.Flags&unix.UF_IMMUTABLE == 0 {
					t.Fatalf("external link lost its protection: %v", err)
				}
				var residual unix.Stat_t
				if err := unix.Lstat(retiredOutput, &residual); err != nil || residual.Dev != stat.Dev || residual.Ino != stat.Ino || residual.Flags != stat.Flags {
					t.Fatalf("retired scratch does not retain the protected link: %v", err)
				}
				if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("original scratch remains: %v", err)
				}
				var restarted toolcache.ReleasedScratchReclaimer
				t.Cleanup(func() { _ = restarted.Close() })
				if done, err := owner.RetireReleasedScratchBatch(ctx, scratchRoot, &restarted); !done || err != nil {
					t.Fatalf("retirement after restart = %t, %v", done, err)
				}
				ctx = WithProcessSource(ctx, func(context.Context, string) ([]int, error) { return nil, nil })
				var maintenance RetiredScratchReclaimer
				t.Cleanup(func() { _ = maintenance.Close() })
				if err := maintenance.Reclaim(ctx, scratchRoot); err != nil {
					t.Fatal(err)
				}
				if err := unix.Lstat(external, &stat); err != nil || stat.Flags&unix.UF_IMMUTABLE == 0 {
					t.Fatalf("maintenance changed external protections: %v", err)
				}
				if err := setFlags(external, 0); err != nil {
					t.Fatal(err)
				}
				for range 4 {
					if err := maintenance.Reclaim(ctx, scratchRoot); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := os.Lstat(retiredRoot); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("maintenance retained reclaimable scratch: %v", err)
				}
				if data, err := os.ReadFile(external); err != nil || string(data) != body {
					t.Fatalf("maintenance changed the external output: %q, %v", data, err)
				}
				return
			}
			if !retired || err != nil {
				t.Fatalf("retire released scratch = %t, %v", retired, err)
			}
			if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("released scratch remains: %v", err)
			}
			if test.cacheLink {
				if data, err := os.ReadFile(cachePath); err != nil || string(data) != body {
					t.Fatalf("cache output changed: %q, %v", data, err)
				}
				var reclaimer toolcache.InactiveReclaimer
				if size, done, err := reclaimer.Reclaim(ctx, cacheRoot, 1<<20); size != int64(len(body)) || !done || err != nil {
					t.Fatalf("reclaim cache output after scratch release = %d bytes, %t, %v", size, done, err)
				}
			}
		})
	}
}
