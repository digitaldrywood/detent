package gitdiff

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/internal/model"
)

type FileDiff struct {
	Path      string
	OldPath   string
	Status    string
	Additions int
	Deletions int
	Binary    bool
	Patch     string
}

type FileDiffs struct {
	BaseSHA       string
	HeadSHA       string
	WorkspacePath string
	Files         []FileDiff
	Truncated     bool
}

const (
	FileDiffAdded    = "added"
	FileDiffModified = "modified"
	FileDiffDeleted  = "deleted"
	FileDiffRenamed  = "renamed"
)

func FileDiffsFrom(ctx context.Context, workspacePath string, baseRef string, maxBytes int) (FileDiffs, error) {
	if strings.TrimSpace(workspacePath) == "" {
		return FileDiffs{}, errors.New("workspace path is required")
	}
	if maxBytes < 0 {
		return FileDiffs{}, errors.New("max bytes must be greater than or equal to 0")
	}
	if _, err := os.Stat(workspacePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileDiffs{}, fmt.Errorf("%w: %s: %w", model.ErrMissingWorkspace, workspacePath, err)
		}
		return FileDiffs{}, fmt.Errorf("stat workspace path: %w", err)
	}
	if paused, err := gitexec.RebaseInProgress(ctx, workspacePath); err != nil {
		return FileDiffs{}, err
	} else if paused {
		return FileDiffs{}, fmt.Errorf("%w: attempt diff has a paused rebase", model.ErrMergeResolutionInvalid)
	}
	indexPath, err := gitIndexPath(ctx, workspacePath)
	if err != nil {
		return FileDiffs{}, err
	}
	tempIndex, cleanup, err := copyGitIndex(indexPath)
	if err != nil {
		return FileDiffs{}, err
	}
	defer cleanup()

	diffBase := gitDiffBase(ctx, workspacePath, baseRef)
	result := FileDiffs{BaseSHA: gitResolve(ctx, workspacePath, diffBase), HeadSHA: gitResolve(ctx, workspacePath, "HEAD")}
	diffTarget := result.BaseSHA
	if diffTarget == "" {
		diffTarget = diffBase
	}
	env := []string{"GIT_INDEX_FILE=" + tempIndex}
	var diffs FileDiffs
	if err := gitexec.WithDiffInspection(ctx, workspacePath, tempIndex, result.HeadSHA, func(inspectionCtx context.Context) error {
		if _, err := gitexec.WithEnv(inspectionCtx, workspacePath, env, "add", "--intent-to-add", "--", "."); err != nil {
			return fmt.Errorf("git add intent to add: %w", err)
		}
		var err error
		diffs, err = gitFileDiffs(inspectionCtx, workspacePath, env, result, maxBytes, diffTarget)
		return err
	}); err != nil {
		return FileDiffs{}, err
	}
	return diffs, nil
}

func CommitFileDiffs(ctx context.Context, workspacePath, baseRef, head string, maxBytes int) (FileDiffs, error) {
	if strings.TrimSpace(workspacePath) == "" {
		return FileDiffs{}, errors.New("workspace path is required")
	}
	if maxBytes < 0 {
		return FileDiffs{}, errors.New("max bytes must be greater than or equal to 0")
	}
	if !gitexec.ValidHead(head) {
		return FileDiffs{}, errors.New("finalized diff requires an immutable commit")
	}
	observed, err := gitexec.WithEnvStdout(ctx, workspacePath, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return FileDiffs{}, fmt.Errorf("read finalized worktree head: %w", err)
	}
	if strings.TrimSpace(observed) != head {
		return FileDiffs{}, errors.New("worktree HEAD differs from the finalized commit")
	}
	base := gitResolve(ctx, workspacePath, gitDiffBaseAt(ctx, workspacePath, baseRef, head))
	if base == "" {
		return FileDiffs{}, errors.New("finalized diff base is unavailable")
	}
	var diffs FileDiffs
	if err := gitexec.WithDiffInspection(ctx, workspacePath, "", head, func(inspectionCtx context.Context) error {
		var err error
		diffs, err = gitFileDiffs(inspectionCtx, workspacePath, nil, FileDiffs{BaseSHA: base, HeadSHA: head}, maxBytes, base, head)
		return err
	}); err != nil {
		return FileDiffs{}, err
	}
	return diffs, nil
}

func gitFileDiffs(ctx context.Context, workspacePath string, env []string, result FileDiffs, maxBytes int, revisions ...string) (FileDiffs, error) {
	diffArgs := func(flags ...string) []string {
		args := append([]string{"diff", "--no-ext-diff", "--find-renames"}, flags...)
		return DiagnosticArgs(append(args, revisions...)...)
	}
	numstat, err := gitexec.WithEnvStdout(ctx, workspacePath, env, diffArgs("--numstat", "-z")...)
	if err != nil {
		return FileDiffs{}, fmt.Errorf("git diff numstat: %w", err)
	}
	files, err := parseGitNumstat(numstat)
	if err != nil {
		return FileDiffs{}, err
	}
	statuses, err := gitexec.WithEnvStdout(ctx, workspacePath, env, diffArgs("--name-status", "-z")...)
	if err != nil {
		return FileDiffs{}, fmt.Errorf("git diff name-status: %w", err)
	}
	applyGitNameStatus(files, statuses)
	result.Files = files
	if maxBytes == 0 || len(files) == 0 {
		result.Truncated = maxBytes == 0 && len(files) != 0
		return result, nil
	}
	patch, truncated, err := gitexec.WithinLimit(ctx, workspacePath, env, maxBytes, diffArgs("--no-textconv")...)
	if err != nil {
		return FileDiffs{}, err
	}
	if truncated {
		result.Truncated = true
		return result, nil
	}
	attachGitPatches(result.Files, splitGitPatch(patch))
	return result, nil
}

func gitResolve(ctx context.Context, workspacePath, revision string) string {
	output, err := gitexec.WithEnvStdout(ctx, workspacePath, nil, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(output)
}

func parseGitNumstat(output string) ([]FileDiff, error) {
	fields := strings.Split(output, "\x00")
	files := []FileDiff{}
	for index := 0; index < len(fields); index++ {
		record := fields[index]
		if record == "" {
			continue
		}
		parts := strings.SplitN(record, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("git diff numstat record %q is malformed", record)
		}
		file := FileDiff{Status: FileDiffModified}
		if parts[0] == "-" && parts[1] == "-" {
			file.Binary = true
		} else {
			added, err := strconv.Atoi(parts[0])
			if err != nil {
				return nil, fmt.Errorf("git diff numstat additions %q: %w", parts[0], err)
			}
			removed, err := strconv.Atoi(parts[1])
			if err != nil {
				return nil, fmt.Errorf("git diff numstat deletions %q: %w", parts[1], err)
			}
			file.Additions, file.Deletions = added, removed
		}
		if parts[2] != "" {
			file.Path = parts[2]
			files = append(files, file)
			continue
		}
		if index+2 >= len(fields) || fields[index+1] == "" || fields[index+2] == "" {
			return nil, fmt.Errorf("git diff numstat rename record %q is truncated", record)
		}
		file.OldPath, file.Path = fields[index+1], fields[index+2]
		file.Status = FileDiffRenamed
		index += 2
		files = append(files, file)
	}
	return files, nil
}

func applyGitNameStatus(files []FileDiff, output string) {
	fields := strings.Split(output, "\x00")
	position := 0
	for index := 0; index < len(fields) && position < len(files); index++ {
		letter := fields[index]
		if letter == "" {
			continue
		}
		paths := 1
		if letter[0] == 'R' || letter[0] == 'C' {
			paths = 2
		}
		if index+paths >= len(fields) {
			return
		}
		path := fields[index+paths]
		index += paths
		if path != files[position].Path {
			continue
		}
		switch letter[0] {
		case 'A':
			files[position].Status = FileDiffAdded
		case 'D':
			files[position].Status = FileDiffDeleted
		case 'R':
			files[position].Status = FileDiffRenamed
			files[position].OldPath = fields[index-1]
		case 'C':
			files[position].Status = FileDiffAdded
		default:
			files[position].Status = FileDiffModified
		}
		position++
	}
}

func splitGitPatch(patch string) []string {
	const marker = "diff --git "
	if patch == "" {
		return nil
	}
	var sections []string
	start := -1
	offset := 0
	for offset < len(patch) {
		end := strings.IndexByte(patch[offset:], '\n')
		lineEnd := len(patch)
		if end >= 0 {
			lineEnd = offset + end + 1
		}
		if strings.HasPrefix(patch[offset:lineEnd], marker) {
			if start >= 0 {
				sections = append(sections, patch[start:offset])
			}
			start = offset
		}
		offset = lineEnd
	}
	if start >= 0 {
		sections = append(sections, patch[start:])
	}
	return sections
}

func attachGitPatches(files []FileDiff, sections []string) {
	if len(files) != len(sections) {
		return
	}
	for index := range files {
		files[index].Patch = sections[index]
	}
}

func AttemptBase(ctx context.Context, workspacePath string) string {
	if branch := attemptDefaultBranch(ctx, workspacePath); branch != "" {
		if output, err := gitexec.WithEnvStdout(ctx, workspacePath, nil, "merge-base", "HEAD", "refs/remotes/"+gitexec.DefaultRemote+"/"+branch); err == nil && strings.TrimSpace(output) != "" {
			return strings.TrimSpace(output)
		}
	}
	return gitResolve(ctx, workspacePath, "HEAD")
}

const attemptRemoteTimeout = 5 * time.Second

func attemptDefaultBranch(ctx context.Context, workspacePath string) string {
	if output, err := gitexec.WithEnvStdout(ctx, workspacePath, nil, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+gitexec.DefaultRemote+"/HEAD"); err == nil {
		if branch := strings.TrimPrefix(strings.TrimSpace(output), gitexec.DefaultRemote+"/"); branch != "" {
			return branch
		}
	}
	remoteCtx, cancel := context.WithTimeout(ctx, attemptRemoteTimeout)
	defer cancel()
	branch, err := gitexec.RemoteDefaultBranch(remoteCtx, workspacePath, gitexec.DefaultRemote)
	if err != nil {
		return ""
	}
	return branch
}

func AdvanceDiffBase(ctx context.Context, workspacePath, baseRef, targetBranch, head string) string {
	return AdvanceDiffBaseWithFetch(ctx, workspacePath, baseRef, targetBranch, head, nil)
}

func AdvanceDiffBaseWithFetch(ctx context.Context, workspacePath, baseRef, targetBranch, head string, fetchRemote func(context.Context, string) error) string {
	if strings.TrimSpace(workspacePath) == "" || !gitexec.ValidHead(head) {
		return baseRef
	}
	resolvedBase := gitResolve(ctx, workspacePath, gitDiffBaseAt(ctx, workspacePath, baseRef, head))
	if !gitexec.ValidHead(resolvedBase) {
		return baseRef
	}
	remoteCtx, cancel := context.WithTimeout(ctx, attemptRemoteTimeout)
	defer cancel()
	remoteHead, ok := authoritativeRemoteTargetHead(remoteCtx, workspacePath, targetBranch)
	if !ok {
		return baseRef
	}
	if _, err := gitexec.Run(remoteCtx, workspacePath, "cat-file", "-e", remoteHead+"^{commit}"); err != nil {
		if fetchRemote == nil || fetchRemote(remoteCtx, remoteHead) != nil {
			return baseRef
		}
		if _, err := gitexec.Run(remoteCtx, workspacePath, "cat-file", "-e", remoteHead+"^{commit}"); err != nil {
			return baseRef
		}
	}
	output, err := gitexec.WithEnvStdout(ctx, workspacePath, nil, "merge-base", head, remoteHead)
	if err != nil {
		return baseRef
	}
	candidate := strings.TrimSpace(output)
	if !gitexec.ValidHead(candidate) || candidate == resolvedBase {
		return baseRef
	}
	if _, err := gitexec.Run(ctx, workspacePath, "merge-base", "--is-ancestor", resolvedBase, candidate); err != nil {
		return baseRef
	}
	return candidate
}

func authoritativeRemoteTargetHead(ctx context.Context, workspacePath, targetBranch string) (string, bool) {
	targetBranch = strings.TrimSpace(targetBranch)
	if targetBranch != "" {
		head, exists, err := gitexec.RemoteBranchHead(ctx, workspacePath, gitexec.DefaultRemote, targetBranch)
		if err != nil || !exists || !gitexec.ValidHead(head) {
			return "", false
		}
		return head, true
	}
	_, head, err := gitexec.RemoteDefaultBranchHead(ctx, workspacePath, gitexec.DefaultRemote)
	if err != nil || !gitexec.ValidHead(head) {
		return "", false
	}
	return head, true
}
