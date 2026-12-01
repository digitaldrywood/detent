//go:build darwin || linux

package toolcache

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCacheHitRejectsUnusableOutputs(t *testing.T) {
	for _, name := range []string{"symlink", "fifo"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			program, err := newCacheProgram(root, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = program.close() })
			const body = "cached output"
			action, output := sha256.Sum256([]byte("action")), sha256.Sum256([]byte(body))
			index, archive := cacheName(action[:], "a"), cacheName(output[:], "d")
			for _, entry := range []string{index, archive} {
				if err := program.cache.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			record := fmt.Sprintf("v1 %x %x %20d %20d\n", action, output, len(body), 1)
			if err := program.cache.WriteFile(index, []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, archive)
			if name == "fifo" {
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
				guard, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = guard.Close() })
			} else {
				if err := program.cache.WriteFile("regular", []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../regular", path); err != nil {
					t.Fatal(err)
				}
			}
			if response := program.get(action[:]); !response.Miss || response.DiskPath != "" {
				t.Fatalf("unusable cache output returned %#v", response)
			}
		})
	}
}
