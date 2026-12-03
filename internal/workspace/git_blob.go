package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func withBlobRecovery(git checkpointGitRunner, dir string, env []string, prepare func(context.Context) (func(), error)) checkpointGitRunner {
	return func(ctx context.Context, args ...string) (string, error) {
		output, err := git(ctx, args...)
		var failure *gitexec.CommandError
		if err == nil || ctx.Err() != nil || len(args) != 3 || args[0] != "cat-file" || args[1] != "blob" ||
			!gitexec.ValidHead(args[2]) || !errors.As(err, &failure) || failure.ExitCode != 128 {
			return output, err
		}
		oid := args[2]
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		release, err := prepare(ctx)
		if err != nil {
			return "", fmt.Errorf("prepare recovery for required Git blob %s: %w", oid, err)
		}
		if release != nil {
			defer release()
		}
		if err := restoreGitBlob(ctx, dir, oid, env); err != nil {
			return "", fmt.Errorf("restore required Git blob %s: %w", oid, err)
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
			return fmt.Errorf("Git object is a %s, expected blob", kind)
		}
		return nil
	}
	if err := gitexec.FetchBlob(ctx, dir, defaultGitRemote, oid, env); err != nil {
		return fmt.Errorf("configured origin could not supply the exact object; verify it is reachable from a published ref: %w", err)
	}
	return nil
}
