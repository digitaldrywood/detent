package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

const blobRecoveryTimeout = 15 * time.Second

func withBlobRecovery(git checkpointGitRunner, dir string, env []string, prepare func(context.Context) (func(), error)) checkpointGitRunner {
	return withBlobRecoveryUsing(git, prepare, func(ctx context.Context, oid string) error {
		return restoreGitBlob(ctx, dir, oid, env)
	})
}

func withBlobRecoveryUsing(git checkpointGitRunner, prepare func(context.Context) (func(), error), restore func(context.Context, string) error) checkpointGitRunner {
	return func(ctx context.Context, args ...string) (string, error) {
		output, err := git(ctx, args...)
		var failure *gitexec.CommandError
		if err == nil || ctx.Err() != nil || len(args) != 3 || args[0] != "cat-file" || args[1] != "blob" ||
			!gitexec.ValidHead(args[2]) || !errors.As(err, &failure) || failure.ExitCode != 128 {
			return output, err
		}
		oid := args[2]
		release, err := prepare(ctx)
		if err != nil {
			return "", fmt.Errorf("prepare recovery for required Git blob %s: %w", oid, err)
		}
		restoreErr := func() error {
			defer release()
			fetchCtx, cancel := context.WithTimeout(ctx, blobRecoveryTimeout)
			defer cancel()
			return restore(fetchCtx, oid)
		}()
		if restoreErr != nil {
			return "", fmt.Errorf("restore required Git blob %s: %w", oid, restoreErr)
		}
		output, err = git(ctx, args...)
		if err != nil {
			return "", fmt.Errorf("required Git blob %s remains unreadable after object recovery: %w", oid, err)
		}
		return output, nil
	}
}

func restoreGitBlob(ctx context.Context, dir, oid string, env []string) error {
	kind, err := gitexec.ReadPublicationSource(ctx, dir, "cat-file", "-t", oid)
	if err == nil {
		if kind = strings.TrimSpace(kind); kind != "blob" {
			return fmt.Errorf("object is a %s, expected blob", kind)
		}
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := gitexec.FetchBlob(ctx, dir, defaultGitRemote, oid, env); err != nil {
		return fmt.Errorf("configured origin could not supply the exact object; verify it is reachable from a published ref: %w", err)
	}
	return nil
}
