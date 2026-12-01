package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

func TestReleasedScratchVolumePreservesIndependentAllocation(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProcessSource(t.Context(), func(context.Context, string) ([]int, error) { return nil, nil })
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := detachScratchVolumes(cleanup, root); err != nil {
			t.Error(err)
		}
	})
	const budget = 64 << 20
	volumes := make(map[AttemptWorkspace]string)
	first := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_11111111111111111111111111111111"}
	second := AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_22222222222222222222222222222222"}
	for _, owner := range []AttemptWorkspace{first, second} {
		outer, err := owner.PrepareScratch(root)
		if err != nil {
			t.Fatal(err)
		}
		mount, err := prepareIsolatedScratchVolume(ctx, root, outer, budget)
		if err != nil {
			t.Fatal(err)
		}
		volumes[owner] = mount
		for _, name := range []string{"checkout", "temp"} {
			path := filepath.Join(mount, name)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if size, err := toolcache.CapacityBytes(path); err != nil || size == 0 || size > budget {
				t.Fatalf("%s disk capacity = %d, %v", name, size, err)
			}
		}
	}
	const body = "export fixture"
	file := filepath.Join(volumes[first], "temp", "export")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(root, "host-alias")); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("link out of the scratch volume = %v, want EXDEV", err)
	}
	version := filepath.Join(volumes[second], "temp", "export")
	if err := os.WriteFile(version, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var reclaimer toolcache.ReleasedScratchReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	if done, err := first.RetireReleasedScratchBatch(ctx, root, &reclaimer); err != nil || !done {
		t.Fatalf("retire released scratch volume = %t, %v", done, err)
	}
	if _, err := os.Lstat(volumes[first]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("released volume remains: %v", err)
	}
	if data, err := os.ReadFile(version); err != nil || string(data) != body {
		t.Fatalf("other scratch volume lost its export: %q, %v", data, err)
	}
}
