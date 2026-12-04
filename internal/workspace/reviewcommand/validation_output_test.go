package reviewcommand_test

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
	"github.com/digitaldrywood/detent/internal/workspace/reviewcommand"
)

func TestMain(m *testing.M) {
	os.Exit(gitfixture.RunTests(m))
}

func initSourceRepo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Git subprocess integration test in -short mode")
	}
	return gitfixture.SourceRepo(t)
}

func runGit(t *testing.T, path string, args ...string) string {
	t.Helper()
	return gitfixture.Git(t, path, args...)
}

func newTestRunner(t *testing.T, shell string, reserve func(context.Context, model.Info, string) (reviewcommand.Process, error)) *reviewcommand.Runner {
	t.Helper()
	scratchRoot := t.TempDir()
	return &reviewcommand.Runner{
		Root:                t.TempDir(),
		Shell:               shell,
		Logger:              slog.New(slog.DiscardHandler),
		PreservationTimeout: time.Minute,
		NormalizeInfo:       func(info model.Info) (model.Info, error) { return info, nil },
		Head: func(ctx context.Context, info model.Info) (string, error) {
			out, err := gitexec.Run(ctx, info.Path, "rev-parse", "HEAD")
			return strings.TrimSpace(out), err
		},
		HookEnv: func(model.Info) []string {
			return os.Environ()
		},
		CommandEnv: func(inherited []string, _ model.Info) []string {
			return inherited
		},
		ReserveProcess: reserve,
		PrepareWorkerScratch: func(_ context.Context, _ string, _ string) (string, error) {
			return os.MkdirTemp(scratchRoot, "scratch-*")
		},
		CleanupWorkerScratch: func(_ context.Context, _ string, scratch string) error {
			return os.RemoveAll(scratch)
		},
		ReapScratchProcesses: func(context.Context, string, string, time.Duration) (int, error) {
			return 0, nil
		},
	}
}

type validationProcessFixture struct {
	started  func(procgroup.Identity) error
	finished func(gate.CommandResult, error) error
}

func (p validationProcessFixture) Started(_ context.Context, identity procgroup.Identity) error {
	return p.started(identity)
}

func (p validationProcessFixture) Finished(_ context.Context, result gate.CommandResult, err error) error {
	return p.finished(result, err)
}
