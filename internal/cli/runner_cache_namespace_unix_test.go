//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"testing"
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
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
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
