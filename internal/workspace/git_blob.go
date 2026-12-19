package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

const blobRecoveryTimeout = 90 * time.Second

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
		if err := recoverGitBlobsUsing(ctx, []string{oid}, prepare, func(fetchCtx context.Context, missing []string) error {
			return restore(fetchCtx, missing[0])
		}); err != nil {
			return "", err
		}
		output, err = git(ctx, args...)
		if err != nil {
			return "", fmt.Errorf("required Git blob %s remains unreadable after object recovery: %w", oid, err)
		}
		return output, nil
	}
}

func prepareBlobRecovery(dir string) func(context.Context) (func(), error) {
	return func(ctx context.Context) (func(), error) {
		common, err := gitCommonDir(ctx, dir)
		if err != nil {
			return nil, fmt.Errorf("locate object store: %w", err)
		}
		release, err := sourceOperationLockFor(common).Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("lock object store: %w", err)
		}
		return release, nil
	}
}

func blobRecoveryFor(dir string) func(context.Context, []string) error {
	prepare := prepareBlobRecovery(dir)
	return func(ctx context.Context, oids []string) error {
		return recoverGitBlobs(ctx, dir, oids, nil, prepare)
	}
}

func recoverGitBlobs(ctx context.Context, dir string, oids []string, env []string, prepare func(context.Context) (func(), error)) error {
	return recoverGitBlobsUsing(ctx, oids, prepare, func(fetchCtx context.Context, missing []string) error {
		return restoreGitBlobs(fetchCtx, dir, missing, env)
	})
}

func recoverGitBlobsUsing(ctx context.Context, oids []string, prepare func(context.Context) (func(), error), restore func(context.Context, []string) error) error {
	if len(oids) == 0 {
		return nil
	}
	label := oids[0]
	release, err := prepare(ctx)
	if err != nil {
		return fmt.Errorf("prepare recovery for required Git blob %s: %w", label, err)
	}
	restoreErr := func() error {
		defer release()
		fetchCtx, cancel := ctx, func() {}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			fetchCtx, cancel = context.WithTimeout(ctx, blobRecoveryTimeout)
		}
		defer cancel()
		return restore(fetchCtx, oids)
	}()
	if restoreErr != nil {
		return fmt.Errorf("restore required Git blob %s: %w", label, restoreErr)
	}
	return nil
}

func restoreGitBlob(ctx context.Context, dir, oid string, env []string) error {
	return restoreGitBlobs(ctx, dir, []string{oid}, env)
}

func restoreGitBlobs(ctx context.Context, dir string, oids []string, env []string) error {
	if len(oids) == 0 {
		return nil
	}
	unique := make([]string, 0, len(oids))
	seen := make(map[string]struct{}, len(oids))
	for _, oid := range oids {
		if !gitexec.ValidHead(oid) {
			return errors.New("blob recovery requires full object IDs")
		}
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
	}
	var missing []string
	if len(unique) == 1 {
		kind, err := gitexec.ReadPublicationSource(ctx, dir, "cat-file", "-t", unique[0])
		if err == nil {
			if kind = strings.TrimSpace(kind); kind != "blob" {
				return fmt.Errorf("object is a %s, expected blob", kind)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		missing = unique
	} else {
		var output string
		err := gitexec.WithDiffInspection(ctx, dir, "", "", func(inspectionCtx context.Context) error {
			var err error
			output, err = gitexec.WithInput(inspectionCtx, dir, []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="}, false,
				strings.Join(unique, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
		if len(lines) != len(unique) {
			return errors.New("unexpected result count inspecting Git blobs")
		}
		for i, oid := range unique {
			switch lines[i] {
			case oid + " blob":
			case oid + " missing":
				missing = append(missing, oid)
			default:
				_, kind, _ := strings.Cut(lines[i], " ")
				return fmt.Errorf("object is a %s, expected blob", strings.TrimSpace(kind))
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := gitexec.FetchBlobs(ctx, dir, defaultGitRemote, missing, env); err != nil {
		return fmt.Errorf("configured origin could not supply the exact object; verify it is reachable from a published ref: %w", err)
	}
	return nil
}
