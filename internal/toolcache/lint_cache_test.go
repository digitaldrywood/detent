package toolcache

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveLintCache(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		envVal       string
		userCacheDir string
		userCacheErr error
		want         string
	}{
		{
			name:         "prefers explicit GOLANGCI_LINT_CACHE",
			envVal:       "/custom/lint-cache/",
			userCacheDir: "/default/cache",
			want:         "/custom/lint-cache",
		},
		{
			name:         "disables when GOLANGCI_LINT_CACHE is off",
			envVal:       "off",
			userCacheDir: "/default/cache",
			want:         "",
		},
		{
			name:         "falls back to user cache dir golangci-lint subdir",
			userCacheDir: "/default/cache",
			want:         filepath.Join("/default/cache", "golangci-lint"),
		},
		{
			name:         "returns empty when user cache dir unavailable",
			userCacheErr: errors.New("no cache dir"),
			want:         "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolveLintCache(
				func(key string) string {
					if key == "GOLANGCI_LINT_CACHE" {
						return tc.envVal
					}
					return ""
				},
				func() (string, error) { return tc.userCacheDir, tc.userCacheErr },
			)
			if got != tc.want {
				t.Fatalf("resolveLintCache() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTrimLintCache(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	type seedEntry struct {
		rel      string
		size     int
		age      time.Duration
		dir      bool
		wantKept bool
	}

	tests := []struct {
		name          string
		missingRoot   bool
		offRoot       bool
		relativeRoot  bool
		symlinkRoot   bool
		symlinkParent bool
		omitMarker    bool
		policy        Policy
		entries       []seedEntry
		wantReclaimed int64
		wantErr       bool
	}{
		{
			name:        "missing directory is a no-op",
			missingRoot: true,
			policy:      Policy{MaxAge: 48 * time.Hour, MaxBytes: 100},
		},
		{
			name:    "off path is a no-op",
			offRoot: true,
			policy:  Policy{MaxAge: 48 * time.Hour, MaxBytes: 100},
		},
		{
			name:         "rejects relative cache root",
			relativeRoot: true,
			policy:       Policy{MaxAge: 48 * time.Hour, MaxBytes: 100},
			wantErr:      true,
		},
		{
			name:        "rejects symlinked cache root without deleting target entries",
			symlinkRoot: true,
			policy:      Policy{MaxAge: 48 * time.Hour, MaxBytes: 50},
			entries: []seedEntry{
				{rel: filepath.Join("00", strings.Repeat("1", 64)+"-d"), size: 120, age: 72 * time.Hour, wantKept: true},
			},
			wantErr: true,
		},
		{
			name:          "rejects cache root beneath symlinked parent",
			symlinkParent: true,
			policy:        Policy{MaxAge: 48 * time.Hour, MaxBytes: 50},
			entries: []seedEntry{
				{rel: filepath.Join("00", strings.Repeat("1", 64)+"-d"), size: 120, age: 72 * time.Hour, wantKept: true},
			},
			wantErr: true,
		},
		{
			name:   "evicts age-expired entries and keeps fresh ones",
			policy: Policy{MaxAge: 48 * time.Hour, MaxBytes: 1 << 20},
			entries: []seedEntry{
				{rel: filepath.Join("00", strings.Repeat("1", 64)+"-d"), size: 120, age: 72 * time.Hour, wantKept: false},
				{rel: filepath.Join("00", strings.Repeat("2", 64)+"-d"), size: 120, age: 2 * time.Hour, wantKept: true},
			},
			wantReclaimed: 120,
		},
		{
			name:   "evicts oversized entries older than eviction window oldest-first",
			policy: Policy{MaxAge: 72 * time.Hour, MaxBytes: 250},
			entries: []seedEntry{
				{rel: filepath.Join("01", strings.Repeat("a", 64)+"-d"), size: 200, age: 40 * time.Hour, wantKept: false},
				{rel: filepath.Join("01", strings.Repeat("b", 64)+"-d"), size: 100, age: 30 * time.Hour, wantKept: true},
				{rel: filepath.Join("01", strings.Repeat("c", 64)+"-d"), size: 100, age: 1 * time.Hour, wantKept: true},
			},
			wantReclaimed: 200,
		},
		{
			name:   "preserves unrelated files and directories inside buckets and root",
			policy: Policy{MaxAge: 48 * time.Hour, MaxBytes: 50},
			entries: []seedEntry{
				{rel: filepath.Join("00", strings.Repeat("3", 64)+"-d"), size: 120, age: 72 * time.Hour, wantKept: false},
				{rel: filepath.Join("00", strings.Repeat("4", 64)+"-d"), age: 72 * time.Hour, dir: true, wantKept: true},
				{rel: filepath.Join("00", "unrelated.txt"), size: 120, age: 72 * time.Hour, wantKept: true},
				{rel: filepath.Join("unrelated-dir", "keep.txt"), size: 120, age: 72 * time.Hour, wantKept: true},
			},
			wantReclaimed: 120,
		},
		{
			name:       "skips directory without cache marker",
			omitMarker: true,
			policy:     Policy{MaxAge: 48 * time.Hour, MaxBytes: 50},
			entries: []seedEntry{
				{rel: filepath.Join("02", strings.Repeat("d", 64)+"-d"), size: 200, age: 72 * time.Hour, wantKept: true},
			},
			wantReclaimed: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var root string
			var dataRoot string
			switch {
			case tc.offRoot:
				root = "off"
			case tc.relativeRoot:
				root = filepath.Join("relative", "golangci-lint")
			case tc.missingRoot:
				root = filepath.Join(base, "does-not-exist")
			case tc.symlinkRoot:
				dataRoot = filepath.Join(base, "real-cache")
				if err := os.MkdirAll(dataRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				root = filepath.Join(base, "symlink-cache")
				if err := os.Symlink(dataRoot, root); err != nil {
					t.Fatal(err)
				}
			case tc.symlinkParent:
				realParent := filepath.Join(base, "real-parent")
				dataRoot = filepath.Join(realParent, "golangci-lint")
				if err := os.MkdirAll(dataRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				linkParent := filepath.Join(base, "link-parent")
				if err := os.Symlink(realParent, linkParent); err != nil {
					t.Fatal(err)
				}
				root = filepath.Join(linkParent, "golangci-lint")
			default:
				dataRoot = filepath.Join(base, "golangci-lint")
				if err := os.MkdirAll(dataRoot, 0o700); err != nil {
					t.Fatal(err)
				}
				root = dataRoot
			}

			if dataRoot != "" {
				if !tc.omitMarker {
					if err := os.WriteFile(filepath.Join(dataRoot, "README"), []byte("cache"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				for _, entry := range tc.entries {
					full := filepath.Join(dataRoot, entry.rel)
					ts := now.Add(-entry.age)
					if entry.dir {
						if err := os.MkdirAll(full, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(full, "nested"), []byte("x"), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := os.Chtimes(full, ts, ts); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, make([]byte, entry.size), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(full, ts, ts); err != nil {
						t.Fatal(err)
					}
				}
			}

			reclaimed, err := TrimLintCache(t.Context(), root, tc.policy, now)
			if (err != nil) != tc.wantErr {
				t.Fatalf("TrimLintCache() error = %v, wantErr %t", err, tc.wantErr)
			}
			if reclaimed != tc.wantReclaimed {
				t.Fatalf("reclaimed = %d, want %d", reclaimed, tc.wantReclaimed)
			}
			for _, entry := range tc.entries {
				_, statErr := os.Stat(filepath.Join(dataRoot, entry.rel))
				kept := statErr == nil
				if kept != entry.wantKept {
					t.Fatalf("entry %s kept = %t, want %t (err=%v)", entry.rel, kept, entry.wantKept, statErr)
				}
			}
		})
	}
}
