package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestRunnerBuildCacheMaintainTrimsHostLintCache(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	buildRoot := filepath.Join(base, "go-build")
	ownerRoot := filepath.Join(base, "owner")
	managed, err := toolcache.NewManaged(t.Context(), buildRoot, ownerRoot)
	if err != nil {
		t.Fatal(err)
	}

	lintRoot := filepath.Join(base, "golangci-lint")
	shard := filepath.Join(lintRoot, "00")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lintRoot, "README"), []byte("cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(shard, strings.Repeat("f", 64)+"-d")
	freshFile := filepath.Join(shard, strings.Repeat("e", 64)+"-d")
	if err := os.WriteFile(staleFile, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshFile, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTime := now.Add(-72 * time.Hour)
	freshTime := now.Add(-2 * time.Hour)
	if err := os.Chtimes(staleFile, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(freshFile, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}

	cache := newRunnerBuildCache(managed, buildRoot, nil)
	lockFreeDuringLint := false
	cache.lintRoot = func() string {
		if cache.mu.TryLock() {
			lockFreeDuringLint = true
			cache.mu.Unlock()
		}
		return lintRoot
	}

	err = cache.trimForVolume(t.Context(), toolcache.Policy{MaxAge: 48 * time.Hour, MaxBytes: 1 << 20}, now, func(string) (uint64, uint64, error) {
		return 100 << 30, 200 << 30, nil
	})
	if err != nil {
		t.Fatalf("trimForVolume() error = %v", err)
	}
	if !lockFreeDuringLint {
		t.Fatal("runnerBuildCache.mu was held during host lint cache trim")
	}
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("stale lint cache entry still exists: %v", err)
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatalf("fresh lint cache entry missing: %v", err)
	}
}

func TestRemoteProjectBuildCachePopulatesAndTrimsHostLintCache(t *testing.T) {
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		deferred bool
	}{
		{name: "managed cache", deferred: false},
		{name: "deferred cache", deferred: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			lintRoot := filepath.Join(base, "golangci-lint")
			shard := filepath.Join(lintRoot, "00")
			if err := os.MkdirAll(shard, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(lintRoot, "README"), []byte("cache"), 0o600); err != nil {
				t.Fatal(err)
			}
			staleFile := filepath.Join(shard, strings.Repeat("a", 64)+"-d")
			freshFile := filepath.Join(shard, strings.Repeat("b", 64)+"-d")
			if err := os.WriteFile(staleFile, make([]byte, 256), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(freshFile, make([]byte, 128), 0o600); err != nil {
				t.Fatal(err)
			}
			staleTime := now.Add(-72 * time.Hour)
			freshTime := now.Add(-2 * time.Hour)
			if err := os.Chtimes(staleFile, staleTime, staleTime); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(freshFile, freshTime, freshTime); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOLANGCI_LINT_CACHE", lintRoot)

			buildRoot := filepath.Join(base, "go-build")
			ownerRoot := filepath.Join(base, "owner")
			var startup *cacheStartupVerifier
			if tc.deferred {
				startup = &cacheStartupVerifier{}
			}
			activate := func(ctx context.Context) (*toolcache.Managed, string, error) {
				if tc.deferred {
					return nil, "", errNativeBuildCache
				}
				managed, err := toolcache.NewManaged(ctx, buildRoot, ownerRoot)
				return managed, buildRoot, err
			}

			cache, err := newRemoteProjectBuildCache(t.Context(), startup, nil, activate)
			if err != nil {
				t.Fatalf("newRemoteProjectBuildCache() error = %v", err)
			}
			if tc.deferred {
				nativeRoot := filepath.Join(base, "native-go-build")
				if err := os.MkdirAll(nativeRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(nativeRoot, "README"), []byte("cache"), 0o600); err != nil {
					t.Fatal(err)
				}
				cache.resolveNative = func(context.Context) (toolcache.Paths, error) {
					return toolcache.Paths{Build: nativeRoot}, nil
				}
			}

			err = cache.trimForVolume(t.Context(), toolcache.Policy{MaxAge: 48 * time.Hour, MaxBytes: 1 << 20}, now, func(string) (uint64, uint64, error) {
				return 100 << 30, 200 << 30, nil
			})
			if err != nil {
				t.Fatalf("trimForVolume() error = %v", err)
			}
			if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
				t.Fatalf("stale lint cache entry still exists: %v", err)
			}
			if _, err := os.Stat(freshFile); err != nil {
				t.Fatalf("fresh lint cache entry missing: %v", err)
			}
		})
	}
}
