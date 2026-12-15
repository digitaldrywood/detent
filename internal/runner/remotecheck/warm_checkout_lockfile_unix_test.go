//go:build unix

package remotecheck

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWarmCheckoutComputeLockfileDigestRejectsUnixSpecialFiles(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{
			name: "symlink to /dev/zero",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink("/dev/zero", filepath.Join(dir, "go.sum")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "fifo named pipe",
			setup: func(t *testing.T, dir string) {
				if err := syscall.Mkfifo(filepath.Join(dir, "go.sum"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tc.setup(t, dir)

			wc := &WarmCheckout{
				Dir:       dir,
				Lockfiles: []string{"go.sum"},
			}
			_, err := wc.computeLockfileDigest(t.Context())
			if err == nil {
				t.Fatalf("computeLockfileDigest() succeeded for %s, want error", tc.name)
			}
			if !strings.Contains(err.Error(), "non-regular file") {
				t.Fatalf("computeLockfileDigest() error = %q, want substring %q", err.Error(), "non-regular file")
			}
		})
	}
}
