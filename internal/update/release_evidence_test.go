package update

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPruneReleaseEvidence(t *testing.T) {
	t.Parallel()

	lockPath := filepath.Join(t.TempDir(), "install.lock")
	dir := lockPath + ".releases"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	keepKey := strings.Repeat("a", 64)
	previousKey := strings.Repeat("b", 64)
	staleOldKey := strings.Repeat("c", 64)
	staleOlderKey := strings.Repeat("d", 64)
	tempFile := ".evidence-12345"

	entries := []struct {
		name    string
		modTime time.Time
		want    bool
	}{
		{name: keepKey, modTime: now.Add(-4 * time.Hour), want: true},
		{name: previousKey, modTime: now.Add(-1 * time.Hour), want: true},
		{name: staleOldKey, modTime: now.Add(-2 * time.Hour), want: false},
		{name: staleOlderKey, modTime: now.Add(-3 * time.Hour), want: false},
		{name: tempFile, modTime: now.Add(-5 * time.Hour), want: true},
	}

	for _, tc := range entries {
		path := filepath.Join(dir, tc.name)
		if err := os.WriteFile(path, []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, tc.modTime, tc.modTime); err != nil {
			t.Fatal(err)
		}
	}

	pruneReleaseEvidence(lockPath, keepKey)

	for _, tc := range entries {
		t.Run(tc.name, func(t *testing.T) {
			_, err := os.Lstat(filepath.Join(dir, tc.name))
			exists := err == nil
			if exists != tc.want {
				t.Fatalf("exists = %t, want %t (err = %v)", exists, tc.want, err)
			}
			if !tc.want && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stat error = %v, want os.ErrNotExist", err)
			}
		})
	}
}
