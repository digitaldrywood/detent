package changesource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/procgroup"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

type Source struct {
	VerifiedGit   bool                        `json:"-"`
	Version       tracker.ChangeVersion       `json:"version"`
	Bundle        []byte                      `json:"bundle,omitempty"`
	PreviousHeads []string                    `json:"previous_heads,omitempty"`
	Transferred   bool                        `json:"transferred,omitempty"`
	PushedPhase   *tracker.NativePhaseReceipt `json:"pushed_phase,omitempty"`
}

func Diff(ctx context.Context, directory, base, head string) (string, error) {
	diff, err := rawDiff(ctx, directory, base, head)
	return tracker.ChangeSourceDigest([]byte(diff)), err
}

func rawDiff(ctx context.Context, directory, base, head string) (string, error) {
	return gitexec.Run(ctx, directory, "diff", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", base, head, "--")
}

func Capture(ctx context.Context, directory, base, head string) (tracker.ChangeSourceCapture, error) {
	return CaptureWithGit(ctx, directory, base, head, func(ctx context.Context, args ...string) (string, error) {
		return gitexec.Run(ctx, directory, args...)
	})
}

func CaptureWithGit(ctx context.Context, directory, base, head string, git checkpoint.GitRunner) (capture tracker.ChangeSourceCapture, err error) {
	return CaptureWithBlobRecovery(ctx, directory, base, head, git, nil)
}

func CaptureWithBlobRecovery(ctx context.Context, directory, base, head string, git checkpoint.GitRunner, restoreBlobs func(context.Context, []string) error) (capture tracker.ChangeSourceCapture, err error) {
	if !gitexec.ValidHead(base) || !gitexec.ValidHead(head) || base == head {
		return capture, errors.New("change source capture requires immutable base and head")
	}
	observed, err := gitexec.Run(ctx, directory, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(observed) != head {
		return capture, errors.Join(errors.New("change source capture differs from the finalized head"), err)
	}
	if _, err := git(ctx, "merge-base", "--is-ancestor", base, head); err != nil {
		return capture, fmt.Errorf("%w: checkpoint base changed", checkpoint.ErrUnsafe)
	}
	commits, err := checkpoint.HistoryCommits(ctx, git, base, head)
	if err != nil {
		return capture, err
	}
	var paths []string
	for _, commit := range commits {
		args, err := checkpoint.CommitDiffTreeArgs(ctx, git, base, commit, "--name-only")
		if err != nil {
			return capture, err
		}
		changed, err := git(ctx, args...)
		if err != nil {
			return capture, err
		}
		for _, path := range strings.Split(strings.TrimSuffix(changed, "\x00"), "\x00") {
			if path != "" {
				paths = append(paths, path)
			}
		}
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	for _, path := range paths {
		if !checkpoint.PathAllowed(path) {
			return capture, fmt.Errorf("%w: excluded source path %q", checkpoint.ErrUnsafe, path)
		}
	}
	if err := checkpoint.HistoryWithBlobRestore(ctx, git, base, head, paths, func(restoreCtx context.Context, oids []string) error {
		if restoreBlobs == nil || len(oids) == 0 {
			return nil
		}
		var missing []string
		if err := gitexec.WithDiffInspection(restoreCtx, directory, "", head, func(inspectionCtx context.Context) error {
			var err error
			missing, err = missingBlobs(inspectionCtx, directory, oids)
			return err
		}); err != nil || len(missing) == 0 {
			return err
		}
		return restoreBlobs(restoreCtx, missing)
	}); err != nil {
		return capture, err
	}
	var diff, patch, objectsList, packHash string
	var truncated bool
	scratch, err := gitexec.Scratch()
	if err != nil {
		return capture, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	prefix := filepath.Join(scratch, "source")
	if err := gitexec.WithDiffInspection(ctx, directory, "", head, func(inspectionCtx context.Context) error {
		var err error
		diff, err = rawDiff(inspectionCtx, directory, base, head)
		if err != nil {
			return err
		}
		if err := checkPatchBaseBlobs(inspectionCtx, ctx, directory, diff, git, restoreBlobs); err != nil {
			return err
		}
		objectsList, err = objects(inspectionCtx, directory, base, head, git)
		if err != nil {
			return err
		}
		packHash, err = gitexec.WithInput(inspectionCtx, directory, nil, false, objectsList,
			"pack-objects", "--delta-base-offset", "--max-pack-size=0", prefix)
		if err != nil {
			return err
		}
		patch, truncated, err = gitexec.WithinLimit(inspectionCtx, directory, nil, tracker.MaxChangeDiffBytes,
			"diff", "--no-ext-diff", "--no-textconv", "--find-renames", base, head, "--")
		return err
	}); err != nil {
		return capture, err
	}
	packPath := prefix + "-" + strings.TrimSpace(packHash) + ".pack"
	header := fmt.Sprintf("# v2 git bundle\n-%s base\n%s HEAD\n\n", base, head)
	info, err := os.Stat(packPath)
	if err != nil {
		return capture, err
	}
	if info.Size()+int64(len(header)) > tracker.MaxChangeSourceBytes {
		return capture, errors.New("change source bundle exceeds the native publication limit")
	}
	pack, err := os.ReadFile(packPath)
	if err != nil {
		return capture, err
	}
	capture.Bundle = append([]byte(header), pack...)
	path := filepath.Join(scratch, "source.bundle")
	if err := os.WriteFile(path, capture.Bundle, 0o600); err != nil {
		return capture, err
	}
	if !truncated {
		capture.Patch = patch
	}
	digest := tracker.ChangeSourceDigest([]byte(diff))
	capture.Source = tracker.ChangeSource{Format: "git-bundle", BaseSHA: base, HeadSHA: head, BundleSHA256: tracker.ChangeSourceDigest(capture.Bundle), DiffSHA256: digest, Bytes: int64(len(capture.Bundle))}
	if err := gitexec.WithDiffInspection(ctx, directory, "", head, func(inspectionCtx context.Context) error {
		return VerifyBundle(inspectionCtx, directory, path)
	}); err != nil {
		return capture, err
	}
	return capture, capture.Source.Validate(base, head, capture.Bundle)
}

func missingBlobs(ctx context.Context, directory string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	output, err := gitexec.WithInput(ctx, directory, []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="}, false,
		strings.Join(ids, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, fmt.Errorf("inspect Git blobs: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != len(ids) {
		return nil, errors.New("unexpected result count inspecting Git blobs")
	}
	var missing []string
	for i, oid := range ids {
		switch lines[i] {
		case oid + " blob":
		case oid + " missing":
			missing = append(missing, oid)
		default:
			return nil, fmt.Errorf("git object %s is not a blob", oid)
		}
	}
	return missing, nil
}

func checkPatchBaseBlobs(ctx, recoverCtx context.Context, directory, diff string, git checkpoint.GitRunner, restoreBlobs func(context.Context, []string) error) error {
	seen := make(map[string]struct{})
	var ids []string
	for diff != "" {
		header, rest, hasHeader := strings.Cut(diff, "\x00")
		_, remaining, hasPath := strings.Cut(rest, "\x00")
		fields := strings.Fields(header)
		if !hasHeader || !hasPath || len(fields) != 5 || !strings.HasPrefix(fields[0], ":") {
			return errors.New("invalid raw Git diff record")
		}
		diff = remaining
		switch fields[0] {
		case ":100644", ":100755", ":120000":
			oid := fields[2]
			if !gitexec.ValidHead(oid) {
				return errors.New("invalid base-side blob object ID in raw Git diff")
			}
			if _, exists := seen[oid]; !exists {
				seen[oid] = struct{}{}
				ids = append(ids, oid)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	output, err := gitexec.WithInput(ctx, directory, []string{"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL="}, false,
		strings.Join(ids, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return fmt.Errorf("inspect base-side diff blobs: %w", err)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != len(ids) {
		return errors.New("unexpected result count inspecting base-side diff blobs")
	}
	var missing []string
	for i, oid := range ids {
		switch lines[i] {
		case oid + " blob":
		case oid + " missing":
			missing = append(missing, oid)
		default:
			return fmt.Errorf("base-side diff object %s is not a blob", oid)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if restoreBlobs != nil {
		if err := restoreBlobs(recoverCtx, missing); err != nil {
			return fmt.Errorf("read base-side diff blob %s: %w", missing[0], err)
		}
	}
	for _, oid := range missing {
		if _, err := git(recoverCtx, "cat-file", "blob", oid); err != nil {
			return fmt.Errorf("read base-side diff blob %s: %w", oid, err)
		}
	}
	return nil
}

func objects(ctx context.Context, directory, base, head string, git checkpoint.GitRunner) (string, error) {
	objects, err := gitexec.Run(ctx, directory, "rev-list", "--objects", "--no-object-names", head, "^"+base)
	if err != nil {
		return "", err
	}
	types, err := gitexec.WithInput(ctx, directory, nil, false, objects, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return "", err
	}
	var retained strings.Builder
	retained.WriteString(objects)
	for line := range strings.SplitSeq(strings.TrimSpace(types), "\n") {
		tree, kind, ok := strings.Cut(line, " ")
		if !ok || kind != "tree" {
			continue
		}
		attributes, err := git(ctx, "ls-tree", "--format=%(objectname)", tree, "--", ".gitattributes")
		if err != nil {
			return "", err
		}
		if attributes == "" {
			continue
		}
		if err := checkpoint.Blob(ctx, git, tree+":", ".gitattributes"); err != nil {
			return "", err
		}
		retained.WriteString(attributes)
	}
	return retained.String(), nil
}

func VerifyBundle(ctx context.Context, directory, path string) error {
	_, err := gitexec.Run(ctx, directory, "bundle", "verify", path)
	return err
}

type verifyInitFunc func(ctx context.Context, dir string, args ...string) error

type verifyGitFunc func(ctx context.Context, dir string, input []byte, args ...string) error

func runVerifyGit(ctx context.Context, dir string, input []byte, args ...string) error {
	command := exec.CommandContext(ctx, "git")
	command.Args = append([]string{"git"}, args...)
	command.Dir = dir
	command.Env = append(gitexec.IsolatedEnvironment(), "LC_ALL=C", "LANGUAGE=C")
	command.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	command.WaitDelay = gitexec.WaitDelay
	procgroup.Configure(ctx, command)
	err := commandshell.RunCommand(ctx, command)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &gitexec.CommandError{
				Command:  "git",
				Args:     slices.Clone(args),
				ExitCode: exitErr.ExitCode(),
				Output:   stderr.String(),
				Err:      err,
			}
		}
	}
	return err
}

func Verify(ctx context.Context, source tracker.ChangeSource, bundle []byte) error {
	return verifyWith(ctx, source, bundle, gitexec.InitScratch, runVerifyGit)
}

func verifyWith(ctx context.Context, source tracker.ChangeSource, bundle []byte, initScratch verifyInitFunc, runGit verifyGitFunc) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !gitexec.ValidHead(source.BaseSHA) || !gitexec.ValidHead(source.HeadSHA) {
		return fmt.Errorf("%w: change source verification requires immutable base and head", ErrInvalidSource)
	}
	if err := source.Validate(source.BaseSHA, source.HeadSHA, bundle); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSource, err)
	}
	_, pack, _ := bytes.Cut(bundle, []byte("\n\n"))
	if err := PackBudget(ctx, pack); err != nil {
		return err
	}
	scratch, err := gitexec.Scratch()
	if err != nil {
		return fmt.Errorf("create change source verification scratch: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	if err := initScratch(ctx, scratch, "--bare", "--object-format=sha1"); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("initialize change source verification repository: %w", err)
	}
	if err := runGit(ctx, scratch, pack, "-c", "pack.threads=1", "-c", "core.deltaBaseCacheLimit=16m", "index-pack", "--stdin", "--fsck-objects"); err != nil {
		if gitexec.IsObjectRejection(ctx, err, false) {
			return fmt.Errorf("%w: source bundle pack is invalid; recreate it with git bundle create <path> HEAD ^<base>", ErrInvalidSource)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("verify source bundle pack: %w", err)
	}
	if err := runGit(ctx, scratch, nil, "cat-file", "-e", source.HeadSHA+"^{commit}"); err != nil {
		if gitexec.IsObjectRejection(ctx, err, true) {
			return fmt.Errorf("%w: source bundle pack lacks the reviewed commit; recreate it with git bundle create <path> HEAD ^<base>", ErrInvalidSource)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("verify source bundle commit: %w", err)
	}
	return nil
}
