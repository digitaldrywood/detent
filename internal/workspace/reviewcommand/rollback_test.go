package reviewcommand

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

func TestRollbackNoChangeReviewWorktree(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	addSentinel := errors.New("worktree add interrupted")
	rmSentinel := errors.New("worktree remove refused")
	for _, tc := range []struct {
		name           string
		failRemove     bool
		wantScratchDir bool
	}{
		{name: "successful rollback removes registration and scratch"},
		{name: "failed remove preserves scratch and joins both errors", failRemove: true, wantScratchDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := gitfixture.SourceRepo(t)
			scratch, err := os.MkdirTemp(t.TempDir(), "nochange-review-*")
			if err != nil {
				t.Fatal(err)
			}
			basePath := filepath.Join(scratch, "worktree")
			gitfixture.Git(t, source, "worktree", "add", "--detach", basePath, "HEAD")
			removeWorktree := func(ctx context.Context, path string) error {
				_, err := gitexec.Run(ctx, source, "worktree", "remove", "--force", path)
				return err
			}
			rmFn := func(ctx context.Context, path string) error {
				if tc.failRemove {
					return rmSentinel
				}
				return removeWorktree(ctx, path)
			}
			gotErr := rollbackNoChangeReviewWorktree(t.Context(), basePath, scratch, addSentinel, rmFn)
			if !errors.Is(gotErr, addSentinel) {
				t.Fatalf("error = %v, want addSentinel", gotErr)
			}
			if tc.failRemove && !errors.Is(gotErr, rmSentinel) {
				t.Fatalf("error = %v, want rmSentinel", gotErr)
			}
			_, statErr := os.Stat(scratch)
			if tc.wantScratchDir {
				if statErr != nil {
					t.Fatalf("scratch should be preserved on remove failure: %v", statErr)
				}
				_ = removeWorktree(t.Context(), basePath)
				_ = os.Remove(scratch)
				return
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("scratch should be removed after rollback: %v", statErr)
			}
			if list := gitfixture.Git(t, source, "worktree", "list", "--porcelain"); strings.Contains(list, basePath) {
				t.Fatalf("worktree registration survived rollback: %s", list)
			}
		})
	}
}
