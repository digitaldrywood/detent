package toolcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInactiveReclamationReclaimsFlaggedOutput(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		flag        int
		aliases     int
		moduleAlias bool
		unreadable  bool
		aliasPrefix string
	}{
		{name: "immutable", flag: unix.UF_IMMUTABLE, aliases: 1},
		{name: "build and module cache links", flag: unix.UF_IMMUTABLE, aliases: 1, moduleAlias: true},
		{name: "append-only across passes", flag: unix.UF_APPEND, aliases: inactiveReclaimBudget + 1},
		{name: "many links", flag: unix.UF_APPEND, aliases: 2 * inactiveReclaimBudget},
		{name: "long link paths", flag: unix.UF_APPEND, aliases: 200, aliasPrefix: strings.Repeat("x", 200)},
		{name: "unreadable immutable", flag: unix.UF_IMMUTABLE, aliases: 1, unreadable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			nested := filepath.Join(root, "nested")
			if err := os.Mkdir(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			shared := filepath.Join(nested, "shared")
			saved := filepath.Join(parent, "export")
			sharedAlias := filepath.Join(root, "shared-alias")
			const savedBody = "export still in use"
			if err := os.WriteFile(shared, []byte(savedBody), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{saved, sharedAlias} {
				if err := os.Link(shared, path); err != nil {
					t.Fatal(err)
				}
			}
			entry := filepath.Join(nested, "output")
			other := filepath.Join(root, "output")
			const body = "cached output"
			for _, path := range []string{entry, other} {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			outputs := []string{entry, other}
			aliasRoot := root
			if tt.moduleAlias {
				aliasRoot = ManagedEnvironment(cache.WithContext(t.Context()))["GOMODCACHE"]
				if filepath.Dir(aliasRoot) != root {
					t.Fatalf("managed module cache is outside the project cache: %q", aliasRoot)
				}
				if err := os.Mkdir(aliasRoot, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for i := range tt.aliases {
				path := filepath.Join(aliasRoot, fmt.Sprintf("output-alias-%s%d", tt.aliasPrefix, i))
				if err := os.Link(entry, path); err != nil {
					t.Fatal(err)
				}
				outputs = append(outputs, path)
			}
			flagged := []string{entry, shared}
			if tt.unreadable {
				flagged = append(flagged, other)
				for _, path := range []string{entry, other, shared} {
					if err := os.Chmod(path, 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			_, release, err := cache.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = release() })
			for _, path := range append(flagged, nested, root) {
				if err := unix.Chflags(path, tt.flag); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := unix.Chflags(path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Error(err)
					}
				})
			}
			var reclaimer InactiveReclaimer
			t.Cleanup(func() { _ = reclaimer.Close() })
			if reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, 1); err != nil || !done || reclaimed != 0 {
				t.Fatalf("reclaim with live consumer = %d bytes, done %t, %v", reclaimed, done, err)
			}
			assertFlagged := func(path string) {
				t.Helper()
				var stat unix.Stat_t
				if err := unix.Lstat(path, &stat); err != nil || stat.Flags&uint32(tt.flag) == 0 {
					t.Fatalf("cache entry lost its flag: %v", err)
				}
			}
			assertFlagged(entry)
			assertFlagged(nested)
			assertFlagged(root)
			if err := release(); err != nil {
				t.Fatal(err)
			}
			want := int64(2 * len(body))
			var reclaimed int64
			var done bool
			for pass := 0; pass < 16 && !done; pass++ {
				var n int64
				n, done, err = reclaimer.Reclaim(t.Context(), root, want+1)
				if err != nil {
					t.Fatalf("reclaim after consumer release: %v", err)
				}
				reclaimed += n
			}
			if !done || reclaimed != want {
				t.Fatalf("reclaim after consumer release = %d bytes, done %t, want %d bytes", reclaimed, done, want)
			}
			for _, path := range outputs {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unshared cache output remains: %v", err)
				}
			}
			assertFlagged(saved)
			assertFlagged(shared)
			assertFlagged(sharedAlias)
			if tt.unreadable {
				info, err := os.Lstat(saved)
				if err != nil || info.Mode().Perm() != 0 {
					t.Fatalf("shared export permissions changed: %v, %v", info, err)
				}
			} else if data, err := os.ReadFile(saved); err != nil || string(data) != savedBody {
				t.Fatalf("saved export read %q: %v", data, err)
			}
		})
	}
}

func TestInactiveReclamationVisitsFlaggedPairsInBoundedBatches(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "build")
	if _, err := NewManaged(t.Context(), root, filepath.Join(filepath.Dir(root), "owner")); err != nil {
		t.Fatal(err)
	}
	const pairs = 320
	for i := range pairs {
		path := filepath.Join(root, fmt.Sprintf("output-%04d", i))
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		alias := path + "-alias"
		if err := os.Link(path, alias); err != nil {
			t.Fatal(err)
		}
		if err := unix.Chflags(path, unix.UF_IMMUTABLE); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, name := range []string{path, alias} {
				if err := unix.Chflags(name, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
				}
			}
		})
	}
	var scan InactiveReclaimer
	t.Cleanup(func() { _ = scan.Close() })
	var total int64
	for range 2*(2*pairs/inactiveReclaimBudget+1) + 1 {
		reclaimed, done, err := scan.Reclaim(t.Context(), root, pairs+1)
		if err != nil {
			t.Fatal(err)
		}
		total += reclaimed
		if done {
			if total != pairs {
				t.Fatalf("reclaimed %d bytes, want %d", total, pairs)
			}
			return
		}
	}
	t.Fatal("cleanup exceeded two directory traversals")
}

func TestCachePinRetiresWhenCacheOutputIsImmutable(t *testing.T) {
	t.Parallel()
	parent, scratch := t.TempDir(), t.TempDir()
	root := filepath.Join(parent, "cache")
	cache, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := cache.Use(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = release() })
	program, err := newCacheProgram(root, scratch)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("cache output with an independent pin")
	pin, cachePath := putBuildPin(t, program, body)
	old := time.Now().Add(-4 * time.Hour)
	if err := os.Chtimes(cachePath, old, old); err != nil {
		t.Fatal(err)
	}
	action := sha256.Sum256(body)
	if hit := program.get(action[:]); hit.Miss || hit.DiskPath != pin.DiskPath {
		t.Fatalf("managed cache did not reuse the independent pin: %#v", hit)
	}
	if info, err := os.Stat(cachePath); err != nil || !info.ModTime().After(old) {
		t.Fatalf("cache hit did not refresh the independently pinned archive: %v", err)
	}
	if err := program.close(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(cachePath, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Chflags(cachePath, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	if data, err := os.ReadFile(pin.DiskPath); err != nil || string(data) != string(body) {
		t.Fatalf("live consumer lost its export: %q, %v", data, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(pin.DiskPath, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Chflags(pin.DiskPath, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	scratchRoot, err := os.OpenRoot(filepath.Dir(filepath.Dir(pin.DiskPath)))
	if err != nil {
		t.Fatal(err)
	}
	defer scratchRoot.Close()
	pinDir := filepath.Base(filepath.Dir(pin.DiskPath))
	if _, err := (pinRemovalCursors{}).remove(scratchRoot, pinDir, pinUnlinkBudget); err != nil {
		t.Fatalf("retire immutable released pin: %v", err)
	}
	if _, err := os.Stat(pin.DiskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("immutable pin remains after release: %v", err)
	}
	var reclaimer InactiveReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	count, done, err := reclaimer.Reclaim(t.Context(), root, 1<<20)
	if err != nil || !done || count < int64(len(body)) {
		t.Fatalf("reclaim flagged output after release: %d, %t, %v", count, done, err)
	}
	if _, err := os.Stat(cachePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("flagged cache output remains: %v", err)
	}
}

func TestInactiveReclamationRestoresDirectoryAccess(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		nested bool
		acl    bool
		flag   int
	}{
		{name: "root ACL", acl: true},
		{name: "nested ACL", nested: true, acl: true},
		{name: "unreadable immutable root", flag: unix.UF_IMMUTABLE},
		{name: "unreadable immutable nested", nested: true, flag: unix.UF_IMMUTABLE},
		{name: "unreadable append-only nested with ACL", nested: true, acl: true, flag: unix.UF_APPEND},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			dir := root
			if tt.nested {
				dir = filepath.Join(root, "shard", "nested")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			entry := filepath.Join(dir, "output")
			const body = "cached output"
			if err := os.WriteFile(entry, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, release, err := cache.Use(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = release() })
			t.Cleanup(func() {
				if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
					return
				}
				if tt.flag != 0 {
					if err := errors.Join(unix.Chflags(dir, 0), os.Chmod(dir, 0o700)); err != nil {
						t.Error(err)
					}
				}
				if tt.acl {
					ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
					defer cancel()
					if output, err := exec.CommandContext(ctx, "/bin/chmod", "-N", dir).CombinedOutput(); err != nil {
						t.Errorf("clear fixture ACL: %v\n%s", err, output)
					}
				}
			})
			if tt.acl {
				if output, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "everyone deny list,search", dir).CombinedOutput(); err != nil {
					t.Fatalf("set fixture ACL: %v\n%s", err, output)
				}
			}
			if tt.flag != 0 {
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatal(err)
				}
				if err := unix.Chflags(dir, tt.flag); err != nil {
					t.Fatal(err)
				}
			}
			var reclaimer InactiveReclaimer
			t.Cleanup(func() { _ = reclaimer.Close() })
			if reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, 1); err != nil || !done || reclaimed != 0 {
				t.Fatalf("reclaim with live consumer = %d bytes, done %t, %v", reclaimed, done, err)
			}
			if _, err := os.ReadDir(dir); (tt.acl || os.Geteuid() != 0) && !errors.Is(err, os.ErrPermission) {
				t.Fatalf("live directory access changed: %v", err)
			}
			if tt.flag != 0 {
				var stat unix.Stat_t
				if err := unix.Lstat(dir, &stat); err != nil || stat.Flags&uint32(tt.flag) == 0 || stat.Mode&0o777 != 0 {
					t.Fatalf("live directory flags or mode changed: flags=%#x mode=%#o err=%v", stat.Flags, stat.Mode, err)
				}
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
			if reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, int64(len(body)+1)); err != nil || !done || reclaimed != int64(len(body)) {
				t.Fatalf("reclaim after consumer release = %d bytes, done %t, %v", reclaimed, done, err)
			}
			if _, err := os.Stat(entry); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cached output remains after reclamation: %v", err)
			}
		})
	}
}

func TestInactiveReclamationRepairsExclusiveFileACL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, link string
	}{
		{name: "cache-owned"},
		{name: "cache-owned hard links", link: "internal"},
		{name: "external hard link", link: "external"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "cache")
			if _, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner")); err != nil {
				t.Fatal(err)
			}
			entry, sibling := filepath.Join(root, "output"), filepath.Join(root, "other")
			const output, other = "cache output", "other output"
			if err := os.WriteFile(entry, []byte(output), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sibling, []byte(other), 0o600); err != nil {
				t.Fatal(err)
			}
			external := filepath.Join(parent, "export")
			alias := filepath.Join(root, "alias")
			switch test.link {
			case "internal":
				if err := os.Link(entry, alias); err != nil {
					t.Fatal(err)
				}
			case "external":
				if err := os.Link(entry, external); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", "everyone deny delete", entry).CombinedOutput(); err != nil {
				t.Fatalf("set fixture ACL: %v\n%s", err, out)
			}
			t.Cleanup(func() {
				for _, path := range []string{entry, alias, external} {
					if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
						continue
					}
					ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
					out, err := exec.CommandContext(ctx, "/bin/chmod", "-N", path).CombinedOutput()
					cancel()
					if err != nil {
						t.Errorf("clear fixture ACL: %v\n%s", err, out)
					}
				}
			})
			want := int64(len(other))
			if test.link != "external" {
				want += int64(len(output))
			}
			var reclaimer InactiveReclaimer
			t.Cleanup(func() { _ = reclaimer.Close() })
			reclaimed, done, err := reclaimer.Reclaim(t.Context(), root, want+1)
			if err != nil || !done || reclaimed != want {
				t.Fatalf("reclaim = %d bytes, done %t, %v, want %d bytes", reclaimed, done, err, want)
			}
			if _, err := os.Stat(sibling); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("ordinary sibling still present: %v", err)
			}
			if test.link != "external" {
				for _, path := range []string{entry, alias} {
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("cache-owned output still present: %v", err)
					}
				}
				return
			}
			if err := CheckCacheDirectoryACL(external, CacheACLNone); !errors.Is(err, ErrUnsafeCacheACL) {
				t.Fatalf("external export ACL changed: %v", err)
			}
			if body, err := os.ReadFile(external); err != nil || string(body) != output {
				t.Fatalf("external export changed: %q, %v", body, err)
			}
		})
	}
}

func TestReleasedScratchReclamationResumesAcrossBatches(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "cache")
	cache, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 * inactiveReclaimBudget {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("entry-%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	scratch := filepath.Join(parent, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(scratch, "export")
	companion := filepath.Join(root, "export")
	if err := os.WriteFile(output, []byte("export"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(output, companion); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(output, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Chflags(companion, 0); err != nil {
			t.Error(err)
		}
	})

	ctx := WithReleasedProjectCache(t.Context(), root)
	var reclaimer ReleasedScratchReclaimer
	t.Cleanup(func() { _ = reclaimer.Close() })
	for range 2 {
		if done, err := reclaimer.Reclaim(ctx, scratch); done || err != nil {
			t.Fatalf("first batches completed the companion scan: done=%t err=%v", done, err)
		}
	}
	admission, err := cache.tryLock(ctx, "admission", false)
	if err != nil || admission == nil {
		t.Fatalf("admission is locked between cleanup batches: %v", err)
	}
	if err := admission.Close(); err != nil {
		t.Fatal(err)
	}
	consumer, err := cache.tryLock(ctx, "consumers", true)
	if err != nil || consumer == nil {
		t.Fatalf("consumer is locked between cleanup batches: %v", err)
	}
	t.Cleanup(func() { _ = consumer.Close() })
	if done, err := reclaimer.Reclaim(ctx, scratch); done || !errors.Is(err, errCacheInUse) {
		t.Fatalf("cleanup while consumer is active: done=%t err=%v", done, err)
	}
	if _, err := consumer.WriteAt([]byte("new-cache-epoch!"), 0); err != nil {
		t.Fatal(err)
	}
	if err := consumer.Close(); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		done, err := reclaimer.Reclaim(ctx, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch export remains: %v", err)
			}
			if data, err := os.ReadFile(companion); err != nil || string(data) != "export" {
				t.Fatalf("project cache export = %q, %v", data, err)
			}
			return
		}
	}
	t.Fatal("scratch cleanup did not complete across bounded batches")
}
