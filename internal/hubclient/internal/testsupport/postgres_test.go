package testsupport

import (
	"errors"
	"os/exec"
	"testing"
)

func TestIsolatedPostgresBinariesMissingOnPath(t *testing.T) {
	t.Setenv("DETENT_TEST_POSTGRES", "binary")
	t.Setenv("PATH", t.TempDir())

	err := isolatedPostgresBinaries(t.TempDir())
	if testing.Short() {
		if err != nil {
			t.Fatalf("isolatedPostgresBinaries in -short mode = %v, want nil", err)
		}
		return
	}
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("isolatedPostgresBinaries in full mode = %v, want %v", err, exec.ErrNotFound)
	}
}
