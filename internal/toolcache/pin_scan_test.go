//go:build darwin || linux

package toolcache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestBuildPinScanResumesAcrossMaintenancePasses(t *testing.T) {
	path := t.TempDir()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	scratch := trackedPinScratch{root: root}
	t.Cleanup(func() { _ = scratch.closeScan(); _ = root.Close() })
	if err := root.Mkdir(buildPinDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	const total = 3*pinScanEntries + 1
	for i := range total {
		name := fmt.Sprintf("%04d-%s", i, strings.Repeat("a", 90))
		if err := root.Mkdir(filepath.Join(buildPinDirectory, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[string]struct{}, total)
	for _, want := range []int{pinScanEntries, pinScanEntries, pinScanEntries, 1} {
		builds, batch, err := scratch.nextBatch()
		if err != nil {
			t.Fatal(err)
		}
		if builds == nil {
			t.Fatal("scan did not return the build pin directory")
		}
		if err := builds.Close(); err != nil {
			t.Fatal(err)
		}
		if len(batch) != want {
			t.Fatalf("scan returned %d entries, want %d", len(batch), want)
		}
		for _, name := range batch {
			seen[name] = struct{}{}
		}
	}
	if len(seen) != total {
		t.Fatalf("scan reached %d of %d retained entries", len(seen), total)
	}
}

func TestBuildPinBatchSharesProcessSnapshot(t *testing.T) {
	identity, stop, _ := startPinReader(t, 0)
	stop(false)
	path := t.TempDir()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	var names []string
	for i := range 4 {
		owner := buildPinOwner{Identity: identity, caller: os.Getpid()}
		owner.GroupID += i
		names = append(names, owner.directory())
		if err := root.Mkdir(names[i], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	if err := retireBuildPinBatch(root, buildPinOwner{}, names, nil, func(groups map[int]struct{}) (map[int][]procgroup.GroupMember, error) {
		calls++
		if len(groups) != len(names) {
			t.Fatalf("snapshot has %d groups, want %d", len(groups), len(names))
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("used %d process snapshots, want one", calls)
	}
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(path, name)); !os.IsNotExist(err) {
			t.Fatalf("released pin still exists: %v", err)
		}
	}
}

func TestReleasedBuildPinRemovalRespectsBudget(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const name = "released"
	if err := root.Mkdir(name, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if err := root.WriteFile(filepath.Join(name, fmt.Sprint(i)), []byte("export"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if used, err := pinRemovalCursors(nil).remove(root, name, 2); err != nil || used != 2 {
		t.Fatalf("first removal used %d entries: %v", used, err)
	}
	entries, err := fs.ReadDir(root.FS(), name)
	if err != nil || len(entries) != 2 {
		t.Fatalf("first removal left %d exports: %v", len(entries), err)
	}
	if _, err := pinRemovalCursors(nil).remove(root, name, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("released directory remained after final removal: %v", err)
	}
	if err := root.Mkdir(name, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		child := filepath.Join(name, fmt.Sprint(i))
		if err := root.Mkdir(child, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile(filepath.Join(child, "unrelated"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.WriteFile(filepath.Join(name, "export"), []byte("export"), 0o600); err != nil {
		t.Fatal(err)
	}
	cursors := make(pinRemovalCursors)
	t.Cleanup(func() { _ = cursors.closeAll() })
	for range 3 {
		if _, err := cursors.remove(root, name, 2); err != nil {
			t.Fatal(err)
		}
	}
	if len(cursors) != 0 {
		t.Fatal("retirement never reached the end of the directory")
	}
	if _, err := root.Stat(filepath.Join(name, "export")); !os.IsNotExist(err) {
		t.Fatalf("retirement did not reach the export after skipped directories: %v", err)
	}
}

func TestPressureTrimReclaimsPinsAfterMalformedOwner(t *testing.T) {
	root, scratch := t.TempDir(), t.TempDir()
	cache, err := NewManaged(t.Context(), root, filepath.Join(root, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	release, err := cache.TrackPinScratch(scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	identity, stop, _ := startPinReader(t, 0)
	stop(false)
	builds := filepath.Join(scratch, buildPinDirectory)
	owner := buildPinOwner{Identity: identity, caller: os.Getpid()}
	for range 2 {
		if err := os.MkdirAll(filepath.Join(builds, owner.directory()), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file, err := os.Open(builds)
	if err != nil {
		t.Fatal(err)
	}
	names, err := file.Readdirnames(-1)
	if closeErr := file.Close(); err != nil || closeErr != nil || len(names) != 2 {
		t.Fatalf("pin root entries = %v, read error = %v, close error = %v", names, err, closeErr)
	}
	for i := range pinUnlinkBudget {
		if err := os.Mkdir(filepath.Join(builds, names[0], fmt.Sprint(i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const body = "released export"
	archive := filepath.Join(root, "00", strings.Repeat("a", 64)+"-d")
	if err := os.Mkdir(filepath.Dir(archive), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	pin := filepath.Join(builds, names[1], "export")
	if err := os.Link(archive, pin); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-4 * time.Hour)
	if err := os.Chtimes(archive, old, old); err != nil {
		t.Fatal(err)
	}
	policy := Policy{MaxBytes: 1}.WithReclaimBytes(int64(len(body)))
	var reclaimed int64
	for range 2 {
		report, err := cache.Maintain(t.Context(), policy, now)
		if err != nil {
			t.Fatal(err)
		}
		reclaimed += report.SizeEvictedBytes
	}
	if reclaimed != int64(len(body)) {
		t.Fatalf("malformed owner starved pressure trim: reclaimed %d bytes, want %d", reclaimed, len(body))
	}
	for _, path := range []string{pin, archive} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("pressure trim retained the released pin or its archive: %v", err)
		}
	}
}
