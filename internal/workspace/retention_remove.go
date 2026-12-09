package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

// Completed work is published to the Hub before its item reaches a terminal
// state, so an expired workspace is removed without a local copy.
func (l *LocalGit) removeExpiredWorkspace(ctx context.Context, root *os.Root, sourceCommonDir string, record cleanupOwnershipRecord, request RetentionRequest, total, attempts, ownership *RemovalTotal) (bool, bool, error) {
	release, ok := l.uses.TryCleanup(record.Path)
	if !ok {
		return false, false, nil
	}
	defer release()
	return l.removeExpiredWorkspaceLocked(ctx, root, sourceCommonDir, record.Path, &record, false, request, total, attempts, ownership)
}

func (l *LocalGit) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, sourceCommonDir, fullPath string, record *cleanupOwnershipRecord, attempt bool, request RetentionRequest, total, attempts, ownership *RemovalTotal) (bool, bool, error) {
	if !takeCleanupSlot(ctx) {
		return false, false, nil
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return false, false, err
	}
	_, statErr := root.Lstat(relativePath)
	if errors.Is(statErr, fs.ErrNotExist) {
		if record != nil && record.WorktreeGitDir != "" {
			if err := l.retireMissingCheckoutRegistration(ctx, sourceCommonDir, *record); err != nil {
				return false, false, err
			}
		}
	} else if statErr != nil {
		return false, false, statErr
	} else {
		if err := cleanupRetentionScratchVolumes(ctx, root, relativePath, fullPath); err != nil {
			return false, false, err
		}
		if record != nil && record.WorktreeGitDir != "" {
			if err := l.removeRecordedWorktreeCheckout(ctx, root, relativePath, fullPath, sourceCommonDir, *record, total); err != nil {
				return false, false, err
			}
		} else {
			sourceWorktree := l.isSourceWorktree(ctx, fullPath)
			if attempt && !sourceWorktree {
				if l.isGitWorkspace(ctx, fullPath) {
					return false, false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
				}
				if err := l.uses.Stop(ctx, fullPath); err != nil {
					return false, false, err
				}
				if err := removeRetentionPath(root, relativePath, total); err != nil {
					return false, false, err
				}
			} else {
				size, err := retentionBytesWritable(root, relativePath)
				if err != nil {
					return false, false, err
				}
				if !sourceWorktree {
					entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
					if err != nil {
						return false, false, err
					}
					if l.isGitWorkspace(ctx, fullPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
						return false, false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
					}
				}
				if err := l.removePath(ctx, fullPath); err != nil {
					return false, false, err
				}
				total.Count++
				total.Bytes += size
			}
		}
	}
	jobTmpPending, jobTmpErr := l.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts)
	if jobTmpErr != nil {
		return false, false, jobTmpErr
	}
	if jobTmpPending {
		return false, true, nil
	}
	l.uses.SetSetupFailed(fullPath, false)
	return true, false, errors.Join(
		removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
		hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
	)
}

func hasPendingCleanupArtifacts(record cleanupOwnershipRecord) bool {
	if record.WorktreeGitDir != "" {
		if _, err := os.Lstat(record.WorktreeGitDir); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	for _, scratchRoot := range workerScratchRoots(record.Path) {
		if _, err := os.Lstat(filepath.Clean(scratchRoot)); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func (l *LocalGit) removeRecordedWorktreeCheckout(
	ctx context.Context,
	root *os.Root,
	relativePath, fullPath, sourceCommonDir string,
	record cleanupOwnershipRecord,
	total *RemovalTotal,
) error {
	cleanFullPath := filepath.Clean(fullPath)
	if filepath.Clean(record.Path) != cleanFullPath {
		return fmt.Errorf("retire owned worktree %s: ownership path mismatch", cleanFullPath)
	}
	if sourceCommonDir == "" {
		var err error
		sourceCommonDir, err = gitCommonDir(ctx, l.sourceRoot)
		if err != nil {
			return fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", cleanFullPath, err)
		}
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) || !validWorktreeIdentity(record.WorktreeIdentity) {
		return fmt.Errorf("retire owned worktree %s: ownership registration mismatch", cleanFullPath)
	}
	wsInfo, err := root.Lstat(relativePath)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: inspect checkout: %w", cleanFullPath, err)
	}
	if !wsInfo.IsDir() {
		return fmt.Errorf("retire owned worktree %s: checkout is not a directory", cleanFullPath)
	}
	gitFileExists, err := verifyCheckoutGitFile(root, relativePath, cleanFullPath, record.WorktreeGitDir)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	if !gitFileExists {
		return l.removeDotDetentResidueOnly(ctx, root, relativePath, cleanFullPath, record, total)
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanFullPath, record.WorktreeIdentity)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	if !regExists {
		return fmt.Errorf("retire owned worktree %s: worktree registration missing", cleanFullPath)
	}
	if err := l.uses.Stop(ctx, cleanFullPath); err != nil {
		return err
	}
	size, err := retentionBytesWritable(root, relativePath)
	if err != nil {
		return err
	}
	sourceWorktree := l.isSourceWorktree(ctx, cleanFullPath)
	_, gitErr := l.runGit(ctx, "worktree", "remove", "--force", cleanFullPath)
	if gitErr != nil && sourceWorktree {
		gitErr = l.retrySourceWorktreeRemoveAfterPermissionRemediation(ctx, cleanFullPath, gitErr)
	}
	if gitErr == nil {
		if _, statErr := root.Lstat(relativePath); statErr == nil {
			if err := removeRetentionPath(root, relativePath, total); err != nil {
				return err
			}
			return nil
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return statErr
		}
		total.Count++
		total.Bytes += size
		return nil
	}
	l.logger.Warn("git worktree remove failed during retention", "path", cleanFullPath, "error", gitErr)
	return l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, gitErr, total)
}

func (l *LocalGit) removeDotDetentResidueOnly(
	ctx context.Context,
	root *os.Root,
	relativePath, fullPath string,
	record cleanupOwnershipRecord,
	total *RemovalTotal,
) error {
	if _, err := os.Lstat(record.WorktreeGitDir); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot remove workspace %s without .git identity while registration exists", fullPath)
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
	if err != nil {
		return err
	}
	if l.isGitWorkspace(ctx, fullPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
		return fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
	}
	if err := l.uses.Stop(ctx, fullPath); err != nil {
		return err
	}
	return removeRetentionPath(root, relativePath, total)
}

func (l *LocalGit) retireMissingCheckoutRegistration(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) error {
	fullPath := filepath.Clean(record.Path)
	if sourceCommonDir == "" {
		var err error
		sourceCommonDir, err = gitCommonDir(ctx, l.sourceRoot)
		if err != nil {
			return fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", fullPath, err)
		}
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) || !validWorktreeIdentity(record.WorktreeIdentity) {
		return fmt.Errorf("retire owned worktree %s: ownership registration mismatch", fullPath)
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, err)
	}
	if !regExists {
		return nil
	}
	if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity); err != nil {
		return err
	}
	l.logger.Info(
		"retired owned worktree after git removal failure",
		"path", fullPath,
		"worktree_git_dir", record.WorktreeGitDir,
		"bytes", int64(0),
		"registration_removed", true,
	)
	return nil
}

func (l *LocalGit) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath, sourceCommonDir string, record cleanupOwnershipRecord, gitErr error, total *RemovalTotal) error {
	fullPath := filepath.Clean(filepath.Join(l.root, relativePath))
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
	}
	if !regExists {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, errors.New("worktree registration missing")))
	}
	beforeBytes := total.Bytes
	if err := removeRetentionPath(root, relativePath, total); err != nil {
		return errors.Join(gitErr, err)
	}
	if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity); err != nil {
		return errors.Join(gitErr, err)
	}
	l.logger.Info(
		"retired owned worktree after git removal failure",
		"path", fullPath,
		"worktree_git_dir", record.WorktreeGitDir,
		"bytes", total.Bytes-beforeBytes,
		"registration_removed", true,
	)
	return nil
}

func verifyCheckoutGitFile(root *os.Root, relativePath, fullPath, expectedGitDir string) (bool, error) {
	gitFile := filepath.Join(relativePath, ".git")
	info, err := root.Lstat(gitFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect checkout .git: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("checkout .git is not a linked worktree file")
	}
	data, err := root.ReadFile(gitFile)
	if err != nil {
		return false, fmt.Errorf("read checkout .git: %w", err)
	}
	value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || strings.TrimSpace(value) == "" {
		return false, errors.New("checkout .git has invalid gitdir pointer")
	}
	target := strings.TrimSpace(value)
	if !filepath.IsAbs(target) {
		target = filepath.Join(fullPath, target)
	}
	canonicalTarget := filepath.Join(bestEffortCanonicalPath(filepath.Dir(target)), filepath.Base(target))
	if filepath.Clean(canonicalTarget) != filepath.Clean(expectedGitDir) {
		return false, fmt.Errorf("checkout .git points to %s, want %s", canonicalTarget, expectedGitDir)
	}
	return true, nil
}

func verifyOwnedWorktreeRegistration(sourceCommonDir, worktreeGitDir, expectedWorkspacePath, expectedIdentity string) (matched bool, returnErr error) {
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open worktrees admin dir: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	return verifyOwnedWorktreeRegistrationInRoot(adminRoot, filepath.Base(worktreeGitDir), expectedWorkspacePath, expectedIdentity)
}

func verifyOwnedWorktreeRegistrationInRoot(adminRoot *os.Root, adminName, expectedWorkspacePath, expectedIdentity string) (bool, error) {
	info, err := adminRoot.Lstat(adminName)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect worktree registration %s: %w", adminName, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("worktree registration %s is not a directory", adminName)
	}
	if _, lockErr := adminRoot.Lstat(filepath.Join(adminName, "locked")); lockErr == nil {
		return false, fmt.Errorf("worktree registration %s is locked", adminName)
	} else if !errors.Is(lockErr, fs.ErrNotExist) {
		return false, fmt.Errorf("inspect worktree lock %s: %w", adminName, lockErr)
	}
	if !worktreeRegistrationMatchesPath(adminRoot, adminName, expectedWorkspacePath) {
		return false, fmt.Errorf("worktree registration %s does not match %s", adminName, expectedWorkspacePath)
	}
	if !worktreeRegistrationMatchesIdentity(adminRoot, adminName, expectedIdentity) {
		return false, fmt.Errorf("worktree registration %s identity mismatch", adminName)
	}
	return true, nil
}

func (l *LocalGit) removeOwnedWorktreeRegistration(ctx context.Context, sourceCommonDir, worktreeGitDir, expectedWorkspacePath, expectedIdentity string) (returnErr error) {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open worktrees admin dir: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	adminName := filepath.Base(worktreeGitDir)
	exists, err := verifyOwnedWorktreeRegistrationInRoot(adminRoot, adminName, expectedWorkspacePath, expectedIdentity)
	if err != nil || !exists {
		return err
	}
	var discarded RemovalTotal
	if err := removeRetentionPath(adminRoot, adminName, &discarded); err != nil {
		return fmt.Errorf("remove worktree registration %s: %w", adminName, err)
	}
	return nil
}

func (l *LocalGit) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, request RetentionRequest, attempts *RemovalTotal) (bool, error) {
	if attempts == nil {
		return false, nil
	}
	var failures []error
	pending := false
	seen := make(map[string]struct{})
	for _, scratchRoot := range workerScratchRoots(fullPath) {
		clean := filepath.Clean(scratchRoot)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		info, err := os.Lstat(clean)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			pending = true
			failures = append(failures, err)
			continue
		}
		if !info.IsDir() {
			pending = true
			failures = append(failures, fmt.Errorf("job tmp is not a directory: %s", clean))
			continue
		}
		if request.ScratchState != nil {
			rootPending, rootErr := l.removeOwnedWorkspaceScratchRootWithState(ctx, clean, request, attempts)
			if rootPending {
				pending = true
			}
			if rootErr != nil {
				failures = append(failures, rootErr)
			}
			continue
		}
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, clean, l.scanWorkspacePaths)
		if err != nil {
			pending = true
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			pending = true
			continue
		}
		parentRoot, err := os.OpenRoot(filepath.Dir(clean))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			pending = true
			failures = append(failures, err)
			continue
		}
		removeErr := removeRetentionPath(parentRoot, filepath.Base(clean), attempts)
		closeErr := parentRoot.Close()
		if err := errors.Join(removeErr, closeErr); err != nil {
			pending = true
			failures = append(failures, err)
		}
	}
	return pending, errors.Join(failures...)
}

func (l *LocalGit) removeOwnedWorkspaceScratchRootWithState(ctx context.Context, clean string, request RetentionRequest, attempts *RemovalTotal) (pending bool, returnErr error) {
	parentRoot, err := os.OpenRoot(filepath.Dir(clean))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, parentRoot.Close())
	}()
	baseName := filepath.Base(clean)
	entries, err := fs.ReadDir(parentRoot.FS(), baseName)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	var failures []error
	rootPending := false
	for _, entry := range entries {
		entryRel := filepath.Join(baseName, entry.Name())
		entryFull := filepath.Join(clean, entry.Name())
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "attempt-") {
			registered, terminal, stateErr := request.ScratchState(ctx, entryFull)
			if stateErr != nil {
				rootPending = true
				failures = append(failures, stateErr)
				continue
			}
			entryInfo, infoErr := entry.Info()
			if infoErr != nil {
				rootPending = true
				failures = append(failures, infoErr)
				continue
			}
			if !terminal && (registered || (!request.Now.IsZero() && request.Now.Before(entryInfo.ModTime().Add(time.Hour)))) {
				rootPending = true
				continue
			}
		}
		pids, scanErr := scanOwnedWorkspaceProcessIDs(ctx, entryFull, l.scanWorkspacePaths)
		if scanErr != nil {
			rootPending = true
			failures = append(failures, scanErr)
			continue
		}
		if len(pids) > 0 {
			rootPending = true
			continue
		}
		if removeErr := removeRetentionPath(parentRoot, entryRel, attempts); removeErr != nil {
			rootPending = true
			failures = append(failures, removeErr)
		}
	}
	if rootPending {
		return true, errors.Join(failures...)
	}
	pids, scanErr := scanOwnedWorkspaceProcessIDs(ctx, clean, l.scanWorkspacePaths)
	if scanErr != nil {
		return true, errors.Join(append(failures, scanErr)...)
	}
	if len(pids) > 0 {
		return true, errors.Join(failures...)
	}
	if removeErr := parentRoot.Remove(baseName); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
		return true, errors.Join(append(failures, removeErr)...)
	}
	return false, errors.Join(failures...)
}
