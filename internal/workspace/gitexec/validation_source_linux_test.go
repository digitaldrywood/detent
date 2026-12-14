package gitexec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidationGitInheritsHardAddressSpaceLimit(t *testing.T) {
	bin := t.TempDir()
	const probe = "#!/bin/sh\nexec awk '/^Max address space/ {print $4, $5}' /proc/self/limits\n"
	if err := os.WriteFile(filepath.Join(bin, "git-detent-test-address-space"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := t.TempDir()
	if err := InitScratch(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	output, err := readValidationGit(t.Context(), path, "", "detent-test-address-space")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(output); got != "1073741824 1073741824" {
		t.Fatalf("soft and hard Git address-space limits = %q, want 1 GiB each", got)
	}
}
