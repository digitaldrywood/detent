//go:build unix

package runnercache

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestPrepareProjectCacheDirectoriesRestoresWritableRoot(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode os.FileMode
	}{
		{name: "permissive cache", mode: 0o755},
		{name: "inaccessible cache", mode: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := privateTempDir(t)
			namespace := filepath.Join(base, "projects")
			root := filepath.Join(namespace, "cache")
			if err := prepareProjectCacheDirectories(namespace, root); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(root, "cached-output")
			if err := os.WriteFile(entry, []byte("warm output"), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(root, tt.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
			if err := prepareProjectCacheDirectories(namespace, root); err != nil {
				t.Fatalf("reopen project cache: %v", err)
			}
			after, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode().Perm() != 0o700 || !os.SameFile(before, after) {
				t.Fatalf("reopened cache mode = %o, same directory = %t", after.Mode().Perm(), os.SameFile(before, after))
			}
			if data, err := os.ReadFile(entry); err != nil || string(data) != "warm output" {
				t.Fatalf("reopened cache output = %q, %v", data, err)
			}
		})
	}
}

func TestPrepareProjectCacheDirectoriesUnderRunnerDetentRoot(t *testing.T) {
	t.Run("runner prepared detent root succeeds under 0002 umask and 0775 preexisting detent", func(t *testing.T) {
		oldUmask := syscall.Umask(0o002)
		t.Cleanup(func() { syscall.Umask(oldUmask) })

		checkout := privateTempDir(t)
		detentDir := filepath.Join(checkout, ".detent")
		if err := os.Mkdir(detentDir, 0o777); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(detentDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o775 {
			t.Fatalf("preexisting .detent mode = %04o, want 0775 under 0002 umask", info.Mode().Perm())
		}
		workspaceRoot := filepath.Join(detentDir, "workspaces")
		if _, err := workspace.NewFilesystem(workspace.FilesystemOptions{Root: workspaceRoot}); err != nil {
			t.Fatalf("prepare runner workspace root: %v", err)
		}
		info, err = os.Lstat(detentDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf(".detent mode = %04o, want 0700", info.Mode().Perm())
		}
		tmpRoot := filepath.Join(workspaceRoot, "worker-tmp")
		if err := os.Mkdir(tmpRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		namespace := filepath.Join(tmpRoot, "projects")
		root := filepath.Join(namespace, "cache")
		if err := prepareProjectCacheDirectories(namespace, root); err != nil {
			t.Fatalf("prepare cache under runner-prepared .detent root: %v", err)
		}
	})

	t.Run("untightened 0775 non-sticky ancestor is still rejected", func(t *testing.T) {
		base := privateTempDir(t)
		unsafeAncestor := filepath.Join(base, "group-writable")
		if err := os.Mkdir(unsafeAncestor, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unsafeAncestor, 0o775); err != nil {
			t.Fatal(err)
		}
		namespace := filepath.Join(unsafeAncestor, "projects")
		root := filepath.Join(namespace, "cache")
		err := prepareProjectCacheDirectories(namespace, root)
		if err == nil || !strings.Contains(err.Error(), "project cache ancestor can be replaced by another account") {
			t.Fatalf("err = %v, want replaceable ancestor error", err)
		}
	})
}
