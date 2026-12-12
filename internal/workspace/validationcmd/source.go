package validationcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

func RunReview(ctx context.Context, path, expected, command string, run func(context.Context, string) (gate.CommandResult, error)) (gate.CommandResult, error) {
	head, err := gitexec.Run(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return gate.CommandResult{}, err
	}
	if strings.TrimSpace(head) != expected {
		return gate.CommandResult{}, errors.New("review command head differs from the reviewed version")
	}
	if err := VerifyCleanReview(ctx, path); err != nil {
		return gate.CommandResult{}, err
	}
	tree, err := gitexec.Run(ctx, path, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return gate.CommandResult{}, err
	}
	result, err := run(ctx, command)
	result.HeadSHA = strings.TrimSpace(head)
	result.TreeSHA = strings.TrimSpace(tree)
	result.ReceiptID = result.PipelineTiming("").ReceiptID
	const maxOutputBytes = 64 * 1024
	output, truncated := runtimeoutput.Diagnostic(result.Output, maxOutputBytes)
	result.Output = output
	result.OutputTruncated = result.OutputTruncated || truncated
	if err != nil {
		return result, err
	}
	current, err := gitexec.Run(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return result, err
	}
	if strings.TrimSpace(current) != result.HeadSHA {
		return result, errors.New("review command changed the reviewed head")
	}
	return result, VerifyCleanReview(ctx, path)
}

func RunBase(ctx context.Context, source, base string, prepare func() (string, error), run func(string) (gate.CommandResult, error)) (_ gate.CommandResult, err error) {
	if !changerequest.ValidHash(base, 40) && !changerequest.ValidHash(base, 64) {
		return gate.CommandResult{}, errors.New("base reproduction requires an exact commit")
	}
	scratch, err := prepare()
	if err != nil {
		return gate.CommandResult{}, err
	}
	removeScratch := true
	defer func() {
		if removeScratch {
			if cleanupErr := os.RemoveAll(scratch); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove base reproduction scratch: %w", cleanupErr))
			}
		}
	}()
	path := filepath.Join(scratch, "base")
	if _, err := gitexec.Run(ctx, source, "-c", "core.hooksPath="+os.DevNull, "clone", "--shared", "--no-checkout", "--no-hardlinks", "--", source, path); err != nil {
		return gate.CommandResult{}, fmt.Errorf("clone base reproduction source: %w", err)
	}
	if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "checkout", "--detach", base); err != nil {
		return gate.CommandResult{}, fmt.Errorf("checkout reproduction base: %w", err)
	}
	result, err := run(path)
	removeScratch = err == nil
	result.HeadSHA = base
	if err == nil {
		current, headErr := gitexec.Run(ctx, path, "rev-parse", "HEAD")
		status, treeErr := gitexec.Run(ctx, path, "status", "--porcelain")
		if headErr != nil || treeErr != nil || strings.TrimSpace(current) != base || strings.TrimSpace(status) != "" {
			err = errors.New("base reproduction changed source")
		}
	}
	output, truncated := runtimeoutput.Diagnostic(result.Output, 64*1024)
	result.Output, result.OutputTruncated = output, truncated
	return result, err
}

func VerifyCleanReview(ctx context.Context, path string) error {
	head, err := gitexec.Run(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	indexPath, err := gitexec.PathFor(ctx, path, "index")
	if err != nil {
		return err
	}
	return gitexec.WithDiffInspection(ctx, path, indexPath, strings.TrimSpace(head), func(inspectionCtx context.Context) error {
		return verifyCleanReview(func(args ...string) (string, error) {
			return gitexec.Run(inspectionCtx, path, args...)
		})
	})
}

func VerifyPublicationTree(ctx context.Context, path string, read func(...string) (string, error)) error {
	return verifyPublicationTree(ctx, path, read, false)
}

func VerifyPublicationTreeFromHead(ctx context.Context, path string, read func(...string) (string, error)) error {
	return verifyPublicationTree(ctx, path, read, true)
}

func verifyPublicationTree(ctx context.Context, path string, read func(...string) (string, error), fromHead bool) error {
	if err := verifyCleanReview(read, "--ignore-submodules=dirty"); err != nil {
		return err
	}
	entries, err := read("ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		_, name, _ := strings.Cut(entry, "\t")
		child, err := filepath.Localize(name)
		if err != nil {
			return fmt.Errorf("read publication submodule path: %w", err)
		}
		submodule := filepath.Join(path, child)
		dir, err := os.Lstat(submodule)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !dir.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(submodule, ".git")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		verifySubmodule := func(read func(...string) (string, error)) error {
			return verifyPublicationTree(ctx, submodule, read, fromHead)
		}
		if fromHead {
			err = gitexec.WithPublicationCheckoutFromHead(ctx, submodule, "", verifySubmodule)
		} else {
			err = gitexec.WithPublicationCheckout(ctx, submodule, "", func(read func(...string) (string, error), _ func(string, string, ...string) error) error {
				return verifySubmodule(read)
			})
		}
		if err != nil {
			return fmt.Errorf("verify publication submodule: %w", err)
		}
	}
	return nil
}

func verifyCleanReview(read func(...string) (string, error), options ...string) error {
	args := []string{"status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all"}
	changes, err := read(append(args, options...)...)
	if err != nil {
		return err
	}
	if changes != "" {
		var paths []string
		for entry := range strings.SplitSeq(changes, "\x00") {
			if len(entry) > 3 {
				paths = append(paths, entry[3:])
			}
		}
		slices.Sort(paths)
		return fmt.Errorf("review workspace has local changes: %q", paths)
	}
	return nil
}

func PrepareIsolatedSource(ctx context.Context, source, scratch, head string) (string, error) {
	path := filepath.Join(scratch, "source")
	if _, err := gitexec.Run(ctx, source, "clone", "--shared", "--no-checkout", "--", source, path); err != nil {
		return "", fmt.Errorf("prepare validation source: %w", err)
	}
	if _, err := gitexec.Run(ctx, path, "remote", "remove", "origin"); err != nil {
		return "", fmt.Errorf("remove validation source remote: %w", err)
	}
	refs, err := gitexec.Run(ctx, source, "for-each-ref", "--format=update %(refname) %(objectname)", "refs/remotes/")
	if err != nil {
		return "", fmt.Errorf("read validation base refs: %w", err)
	}
	if refs != "" {
		if _, err := gitexec.WithInput(ctx, path, nil, true, refs, "update-ref", "--stdin"); err != nil {
			return "", fmt.Errorf("copy validation base refs: %w", err)
		}
	}
	if _, err := gitexec.Run(ctx, path, "checkout", "--detach", head); err != nil {
		return "", fmt.Errorf("checkout validation source: %w", err)
	}
	return path, nil
}

const validationScratchBytes = 4 << 30

func PreparePrivateSource(ctx context.Context, source, scratch, head, base, baseBranch string) (string, error) {
	if head == "" {
		resolved, err := gitexec.ReadPublicationSource(ctx, source, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return "", fmt.Errorf("resolve validation head: %w", err)
		}
		head = strings.TrimSpace(resolved)
	}
	if !changerequest.ValidHash(head, 40) && !changerequest.ValidHash(head, 64) {
		return "", errors.New("private validation source requires an exact commit")
	}
	free, err := toolcache.FreeBytes(scratch)
	if err != nil {
		return "", fmt.Errorf("inspect private validation scratch capacity: %w", err)
	}
	limit, err := stagingSourceLimit(ctx, scratch, min(free/8, validationScratchBytes))
	if err != nil {
		return "", fmt.Errorf("inspect private validation scratch inodes: %w", err)
	}
	path := filepath.Join(scratch, "source")
	if err := preparePrivateSource(ctx, source, path, head, base, baseBranch, limit); err != nil {
		return "", err
	}
	return path, nil
}

func preparePrivateSource(ctx context.Context, source, path, head, base, baseBranch string, limit gitexec.ValidationSourceLimit) error {
	var ref string
	if baseBranch != "" {
		ref = "refs/remotes/origin/" + baseBranch
		if _, err := gitexec.ReadPublicationSource(ctx, source, "check-ref-format", ref); err != nil {
			return fmt.Errorf("validate comparison ref: %w", err)
		}
		if base == "" {
			base = ref
		}
	} else {
		output, err := gitexec.ReadPublicationSource(ctx, source, "for-each-ref", "--format=%(symref)", "refs/remotes/origin/HEAD")
		if err != nil {
			return fmt.Errorf("read tracked validation comparison ref: %w", err)
		}
		if target := strings.TrimSpace(output); strings.HasPrefix(target, "refs/remotes/origin/") {
			ref = target
			if base == "" {
				base = target
			}
		}
	}
	if base != "" && !changerequest.ValidHash(base, len(head)) {
		output, err := gitexec.ReadPublicationSource(ctx, source, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve validation comparison commit: %w", err)
		}
		base = strings.TrimSpace(output)
	}
	return gitexec.CopyValidationSource(ctx, source, path, head, base, ref, limit)
}

func IsolatedSourceUnchanged(ctx context.Context, path, expected string) (bool, error) {
	head, headErr := gitexec.ReadPublicationSource(ctx, path, "rev-parse", "HEAD")
	status, statusErr := gitexec.ReadPublicationSource(ctx, path,
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath="+os.DevNull,
		"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
	if inspectionErr := errors.Join(headErr, statusErr); inspectionErr != nil {
		return false, fmt.Errorf("inspect validation source: %w", inspectionErr)
	}
	return strings.TrimSpace(head) == expected && status == "", nil
}
func AttributeCommandFailure(result *gate.CommandResult, base string, reproduction gate.CommandResult, err error) {
	if result.ExitCode == 0 {
		return
	}
	observation := gate.CommandObservation(reproduction)
	observation.Complete = observation.Complete && err == nil
	result.BaseReproduction = nil
	if reproduction.Command != "" {
		result.BaseReproduction = &observation
	}
	gate.NormalizeCommandAttribution(base, result.HeadSHA, result)
}
