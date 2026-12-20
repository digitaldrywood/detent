package remotecheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWarmCheckoutComputeLockfileDigestRegularFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	goSum := []byte("example.com/mod v1.0.0 h1:abc=\n")
	pkgLock := []byte(`{"name":"example","lockfileVersion":3}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), goSum, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), pkgLock, 0o600); err != nil {
		t.Fatal(err)
	}

	wantHash := sha256.New()
	_, _ = wantHash.Write([]byte("go.sum\x00"))
	_, _ = wantHash.Write(goSum)
	_, _ = wantHash.Write([]byte{0})
	_, _ = wantHash.Write([]byte("package-lock.json\x00"))
	_, _ = wantHash.Write(pkgLock)
	_, _ = wantHash.Write([]byte{0})
	want := hex.EncodeToString(wantHash.Sum(nil))

	wc := &WarmCheckout{
		Dir:              dir,
		MaxLockfileBytes: int64(len(pkgLock)),
	}
	got, err := wc.computeLockfileDigest(t.Context())
	if err != nil {
		t.Fatalf("computeLockfileDigest() error = %v", err)
	}
	if got != want {
		t.Fatalf("computeLockfileDigest() = %s, want %s", got, want)
	}
}

func TestWarmCheckoutComputeLockfileDigestRejectsUnsafeOrOversized(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name             string
		lockfiles        []string
		maxLockfileBytes int64
		setup            func(t *testing.T, dir, outside string)
		wantErrSubstr    string
	}{
		{
			name:          "symlink to outside file",
			lockfiles:     []string{"go.sum"},
			wantErrSubstr: "non-regular file",
			setup: func(t *testing.T, dir, outside string) {
				target := filepath.Join(outside, "secret.txt")
				if err := os.WriteFile(target, []byte("outside-secret\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(dir, "go.sum")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "symlink to inside file",
			lockfiles:     []string{"go.sum"},
			wantErrSubstr: "non-regular file",
			setup: func(t *testing.T, dir, _ string) {
				target := filepath.Join(dir, "real.sum")
				if err := os.WriteFile(target, []byte("inside\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(dir, "go.sum")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "symlink parent directory escaping checkout",
			lockfiles:     []string{filepath.Join("sub", "go.sum")},
			wantErrSubstr: "hash lockfile",
			setup: func(t *testing.T, dir, outside string) {
				if err := os.WriteFile(filepath.Join(outside, "go.sum"), []byte("outside\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "directory at lockfile path",
			lockfiles:     []string{"go.sum"},
			wantErrSubstr: "non-regular file",
			setup: func(t *testing.T, dir, _ string) {
				if err := os.Mkdir(filepath.Join(dir, "go.sum"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:             "oversized lockfile exceeds configured byte limit",
			lockfiles:        []string{"go.sum"},
			maxLockfileBytes: 64,
			wantErrSubstr:    "exceeds max 64 bytes",
			setup: func(t *testing.T, dir, _ string) {
				if err := os.WriteFile(filepath.Join(dir, "go.sum"), bytes.Repeat([]byte("a"), 65), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:          "parent traversal lockfile path",
			lockfiles:     []string{"../outside.sum"},
			wantErrSubstr: "path must be relative to checkout",
			setup:         func(*testing.T, string, string) {},
		},
		{
			name:          "empty lockfile path",
			lockfiles:     []string{""},
			wantErrSubstr: "path must be relative to checkout",
			setup:         func(*testing.T, string, string) {},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if runtime.GOOS == "windows" && strings.Contains(tc.name, "symlink") {
				t.Skip("symlink creation requires elevated privileges on Windows")
			}
			dir := t.TempDir()
			outside := t.TempDir()
			tc.setup(t, dir, outside)

			wc := &WarmCheckout{
				Dir:              dir,
				Lockfiles:        tc.lockfiles,
				MaxLockfileBytes: tc.maxLockfileBytes,
			}
			_, err := wc.computeLockfileDigest(t.Context())
			if err == nil {
				t.Fatalf("computeLockfileDigest() succeeded, want error containing %q", tc.wantErrSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("computeLockfileDigest() error = %q, want substring %q", err.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestWarmCheckoutComputeLockfileDigestHonorsContextCancel(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), []byte("example v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	wc := &WarmCheckout{Dir: dir}
	_, err := wc.computeLockfileDigest(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("computeLockfileDigest() error = %v, want context.Canceled", err)
	}
}

func TestWarmCheckoutComputeLockfileDigestStreamsPastSixteenMiB(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	const size = (16 << 20) + 1024
	data := bytes.Repeat([]byte("lockfile-line\n"), size/len("lockfile-line\n")+1)[:size]
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	wc := &WarmCheckout{Dir: dir, Lockfiles: []string{"go.sum"}}
	got, err := wc.computeLockfileDigest(t.Context())
	if err != nil {
		t.Fatalf("computeLockfileDigest(>16MiB) error = %v, want nil", err)
	}
	if len(got) != 64 {
		t.Fatalf("digest = %q, want 64-char sha256 hex", got)
	}
}
