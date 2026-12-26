package toolcache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestInactiveReclamationBoundsDirectoryHandles(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "cache")
	if _, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner")); err != nil {
		t.Fatal(err)
	}
	cacheRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cacheRoot.Close()
	dir := "."
	for range inactiveReclaimBudget + 8 {
		dir = filepath.Join(dir, "deep-cache-directory-component-for-a-long-path")
		if err := cacheRoot.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const body = "deep cache output"
	entry := filepath.Join(dir, "output")
	if err := cacheRoot.WriteFile(entry, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var reclaimer InactiveReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	var total int64
	for range 12 {
		reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, int64(len(body)+1))
		if err != nil {
			t.Fatal(err)
		}
		handles := 0
		if reclaimer.scan != nil {
			handles++
		}
		for _, parent := range reclaimer.parents {
			if parent.file != nil {
				handles++
			}
		}
		if handles > 8 {
			t.Fatalf("retained %d directory handles, want at most 8", handles)
		}
		total += reclaimed
		if done {
			if total != int64(len(body)) {
				t.Fatalf("reclaimed %d bytes, want %d", total, len(body))
			}
			return
		}
	}
	t.Fatal("reclamation did not finish the deep cache")
}

func TestInactiveReclamationResumesWithinShard(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "projects")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "cache")
	cache, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(root, "00")
	if err := os.Mkdir(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	const count = 2*inactiveReclaimBudget + 1
	for number := range count {
		if err := os.WriteFile(filepath.Join(shard, fmt.Sprintf("%064x-d", number)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(shard, fmt.Sprintf("%064x-d", count))
	const body = "cached archive"
	if err := os.WriteFile(entry, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(entry, filepath.Join(shard, fmt.Sprintf("%064x-d", count+1))); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(shard, fmt.Sprintf("%064x-d", count+2))
	const exportBody = "saved export"
	if err := os.WriteFile(export, []byte(exportBody), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(parent, "export")
	if err := os.Link(export, saved); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "extra", "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	const rootBody, extraBody = "cache metadata", "nested output"
	if err := os.WriteFile(filepath.Join(root, "metadata"), []byte(rootBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "output"), []byte(extraBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nested, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(nested, 0o700); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})
	if runtime.GOOS != "windows" {
		if err := os.Symlink(parent, filepath.Join(root, "reference")); err != nil {
			t.Fatal(err)
		}
	}
	entryCount := func() int {
		t.Helper()
		count := 0
		if err := fs.WalkDir(os.DirFS(root), ".", func(name string, _ fs.DirEntry, err error) error {
			if name != "." {
				count++
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return count
	}
	var reclaimer InactiveReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	remaining := entryCount()
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		_, release, err := cache.Use(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if release != nil {
				_ = release()
			}
		}()
		if err := os.Chmod(root, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
		if reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, 1); err != nil || !done || reclaimed != 0 {
			t.Fatalf("reclaim while cache is in use = %d bytes, done %t, %v", reclaimed, done, err)
		}
		if info, err := os.Lstat(root); err != nil || info.Mode().Perm() != 0 {
			t.Fatalf("reclaim changed mode while cache is in use: %v, %v", info, err)
		}
		err = release()
		release = nil
		if err != nil {
			t.Fatal(err)
		}
	}
	const wantBytes = int64(len(body) + len(rootBody) + len(extraBody))
	var total int64
	for pass := range 8 {
		reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, wantBytes+1)
		if err != nil {
			t.Fatalf("pass %d reclaimed %d bytes: %v", pass, reclaimed, err)
		}
		total += reclaimed
		entries := entryCount()
		removed := remaining - entries
		if removed > inactiveReclaimBudget || pass == 0 && removed == 0 {
			t.Fatalf("pass %d removed %d entries with budget %d", pass, removed, inactiveReclaimBudget)
		}
		remaining = entries
		if done {
			if remaining != 0 || total != wantBytes {
				t.Fatalf("inactive cache retained %d entries and reclaimed %d bytes, want 0 entries and %d bytes", remaining, total, wantBytes)
			}
			if data, err := os.ReadFile(saved); err != nil || string(data) != exportBody {
				t.Fatalf("saved export read %q: %v", data, err)
			}
			return
		}
	}
	t.Fatalf("scan failed to reach the rest of the shard: %d entries remain", remaining)
}
