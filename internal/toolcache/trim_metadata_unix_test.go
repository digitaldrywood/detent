//go:build darwin || linux

package toolcache

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestManagedTrimReplacesFIFO(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "build")
	cache, err := NewManaged(t.Context(), root, filepath.Join(parent, "owner"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, trimMarkerName)
	if err := syscall.Mkfifo(marker, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.OpenFile(marker, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	if report, err := cache.Maintain(t.Context(), Policy{}, now); err != nil || report.LastTrim != now.Format(time.RFC3339Nano) {
		t.Fatalf("trim report = %+v, %v", report, err)
	}
	if info, err := os.Lstat(marker); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("trim did not replace the FIFO with a regular marker: %v", err)
	}
	if report := ReadTrimReport(root); report.Error != "" || report.LastTrim != now.Format(time.RFC3339Nano) {
		t.Fatalf("replacement marker report = %+v", report)
	}
}
