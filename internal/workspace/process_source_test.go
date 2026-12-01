package workspace

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestReapingUsesInjectedProcessSource(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		reap func(context.Context, string, string, time.Duration) (int, error)
	}{
		{"workspace", func(ctx context.Context, root, _ string, grace time.Duration) (int, error) {
			return ReapProcesses(ctx, root, grace)
		}},
		{"worker artifacts", ReapWorkerArtifactProcesses},
		{"artifact path", ReapWorkerArtifactPathProcesses},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratch, err := PrepareWorkerScratch(t.Context(), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := CleanupWorkerScratch(t.Context(), root, scratch); err != nil {
					t.Error(err)
				}
			})
			want := errors.New("process source unavailable")
			calls := 0
			ctx := WithProcessSource(t.Context(), func(_ context.Context, path string) ([]int, error) {
				calls++
				if path != root && path != scratch {
					t.Errorf("scan path = %q", path)
				}
				return nil, want
			})
			_, err = test.reap(context.WithoutCancel(ctx), root, scratch, time.Millisecond)
			if !errors.Is(err, want) || calls == 0 {
				t.Fatalf("reap error = %v, source calls = %d", err, calls)
			}
		})
	}
}
