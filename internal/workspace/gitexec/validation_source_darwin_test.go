package gitexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

func TestValidationGitUsesAnAllocationBudget(t *testing.T) {
	bin := t.TempDir()
	const probe = "#!/bin/sh\nprintf '%s\\n' \"$GIT_ALLOC_LIMIT\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git-detent-test-allocation"), []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := t.TempDir()
	if err := InitScratch(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	output, err := readValidationGit(t.Context(), path, "", "detent-test-allocation")
	if err != nil || strings.TrimSpace(output) != "67108864" {
		t.Fatalf("validation Git allocation budget = %q, %v", strings.TrimSpace(output), err)
	}
}

func TestValidationGitMemoryObservation(t *testing.T) {
	for _, test := range []struct {
		name string
		rss  uint64
		err  error
		want error
	}{
		{name: "process exited", err: procgroup.ErrProcessNotRunning},
		{name: "over budget", rss: (1 << 30) + 1, want: errValidationGitMemory},
	} {
		t.Run(test.name, func(t *testing.T) {
			ticks := make(chan time.Time, 1)
			ticks <- time.Time{}
			err := observeValidationGitMemory(t.Context(), procgroup.Identity{}, ticks,
				func(context.Context, procgroup.Identity) (uint64, error) { return test.rss, test.err })
			if !errors.Is(err, test.want) {
				t.Fatalf("validation memory observation = %v, want %v", err, test.want)
			}
		})
	}
}
