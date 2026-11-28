//go:build darwin || linux

package toolcache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestBuildPinScanResumesAcrossInvocations(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const total = 1600
	for i := range total {
		name := fmt.Sprintf("%04d-%s", i, strings.Repeat("a", 90))
		if err := root.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seen := make(map[string]struct{}, total)
	for pass := range 16 {
		err := scanBuildPinBatch(root, func(batch []string) error {
			if pass == 0 {
				if err := scanBuildPinBatch(root, func([]string) error {
					t.Fatal("a concurrent scan ran while the first pass held the scratch lock")
					return nil
				}); err != nil {
					return err
				}
			}
			for _, name := range batch {
				if !strings.HasPrefix(name, ".scan") {
					seen[name] = struct{}{}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(seen) == total {
			if pass == 0 {
				t.Fatal("scan exceeded its directory read budget")
			}
			return
		}
	}
	t.Fatalf("scan reached %d of %d retained entries", len(seen), total)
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
	if err := retireBuildPinBatch(root, buildPinOwner{}, names, func(groups map[int]struct{}) (map[int][]procgroup.GroupMember, error) {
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
	if used, err := removeReleasedBuildPins(root, name, 2); err != nil || used != 2 {
		t.Fatalf("first removal used %d entries: %v", used, err)
	}
	entries, err := fs.ReadDir(root.FS(), name)
	if err != nil || len(entries) != 2 {
		t.Fatalf("first removal left %d exports: %v", len(entries), err)
	}
	if _, err := removeReleasedBuildPins(root, name, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat(name); !os.IsNotExist(err) {
		t.Fatalf("released directory remained after final removal: %v", err)
	}
}
