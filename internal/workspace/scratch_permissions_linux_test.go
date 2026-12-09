package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/toolcache"
)

func hasDACBypassCapability() bool {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || key != "CapEff" {
			continue
		}
		capEff, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
		if err != nil {
			return false
		}
		const dacMask = (1 << unix.CAP_DAC_OVERRIDE) | (1 << unix.CAP_DAC_READ_SEARCH)
		return capEff&dacMask != 0
	}
	return false
}

func TestReleasedScratchRemovesInaccessibleGoCache(t *testing.T) {
	if os.Geteuid() == 0 || hasDACBypassCapability() {
		t.Skip("requires an unprivileged runner")
	}
	for _, mode := range []string{"worker exit", "recovery batch"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0o700); err != nil {
				t.Fatal(err)
			}
			owner := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
			scratch, release, err := owner.AcquireScratch(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
			cache := filepath.Join(scratch, "go-build")
			t.Cleanup(func() {
				if err := os.Chmod(cache, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
				}
			})
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", `
				mkdir -p go-build/shard
				for i in $(seq 160); do
					printf 'cache data' > "go-build/shard/archive-$i"
				done
				chmod 000 go-build
			`)
			cmd.Dir = scratch
			if runErr, cleanupErr := procgroup.RunOwned(t.Context(), cmd); runErr != nil || cleanupErr != nil {
				t.Fatal(errors.Join(runErr, cleanupErr))
			}
			if _, err := os.ReadDir(cache); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("cache can be read with its permissions removed: %v", err)
			}
			release()
			switch mode {
			case "worker exit":
				if err := CleanupOwnedPath(t.Context(), root, scratch); err != nil {
					t.Fatal(err)
				}
			case "recovery batch":
				ctx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
				var reclaimer toolcache.ReleasedScratchReclaimer
				t.Cleanup(func() {
					if err := reclaimer.Close(); err != nil {
						t.Error(err)
					}
				})
				done, err := owner.RetireReleasedScratchBatch(ctx, root, &reclaimer)
				if err != nil || done {
					t.Fatalf("first batch = %t, %v, want more work", done, err)
				}
				done, err = owner.RetireReleasedScratchBatch(ctx, root, &reclaimer)
				if err != nil || !done {
					t.Fatalf("retire released execution scratch = %t, %v", done, err)
				}
			}
			if _, err := os.Lstat(scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("released scratch still exists: %v", err)
			}
		})
	}
}
