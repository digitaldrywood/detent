//go:build unix

package toolcache

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestReleaseCacheLockUnlocksWithDuplicatedDescriptor(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "cache")
	cache, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	held, err := cache.tryLock(t.Context(), "admission", false)
	if err != nil || held == nil {
		t.Fatalf("acquire admission lock: %v, %v", held, err)
	}
	dupFD, err := syscall.Dup(int(held.Fd()))
	if err != nil {
		_ = held.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(dupFD) })

	if err := releaseCacheLock(held); err != nil {
		t.Fatalf("release admission lock: %v", err)
	}
	reacquired, err := cache.tryLock(t.Context(), "admission", false)
	if err != nil || reacquired == nil {
		t.Fatalf("reacquire admission lock while duplicated descriptor is open: %v, %v", reacquired, err)
	}
	if err := releaseCacheLock(reacquired); err != nil {
		t.Fatalf("release reacquired admission lock: %v", err)
	}
}
