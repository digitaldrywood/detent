package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
)

const validationGitRSSBytes = 1 << 30

var errValidationGitMemory = errors.New("private validation Git exceeds its memory budget")

func runObservedValidationGit(ctx context.Context, cancel context.CancelCauseFunc, cmd *exec.Cmd) error {
	procgroup.Configure(ctx, cmd)
	var identity procgroup.Identity
	launch := procgroup.WithStartAcknowledgement(ctx, func(observed procgroup.Identity) error {
		identity = observed
		return nil
	})
	if err := procgroup.StartAuthorized(launch, cmd); err != nil {
		return err
	}
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		if err := observeValidationGitMemory(watch, identity, tick.C, procgroup.RSS); err != nil {
			cancel(err)
		}
	}()
	runErr, cleanupErr := procgroup.WaitOwned(ctx, cmd, identity)
	stop()
	<-done
	if errors.Is(runErr, exec.ErrWaitDelay) && ctx.Err() == nil {
		runErr = nil
	}
	if usage := procgroup.UsageFromState(cmd.ProcessState, 0); usage != nil && usage.PeakMemoryBytes > validationGitRSSBytes {
		return errors.Join(errValidationGitMemory, runErr, cleanupErr)
	}
	return errors.Join(context.Cause(ctx), runErr, cleanupErr)
}

func observeValidationGitMemory(ctx context.Context, identity procgroup.Identity, ticks <-chan time.Time, sample func(context.Context, procgroup.Identity) (uint64, error)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticks:
			rss, err := sample(ctx, identity)
			if ctx.Err() != nil || errors.Is(err, procgroup.ErrProcessNotRunning) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("inspect private validation Git memory: %w", err)
			}
			if rss > validationGitRSSBytes {
				return errValidationGitMemory
			}
		}
	}
}
