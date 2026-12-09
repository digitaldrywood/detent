package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

// Completed work is published to the Hub before its item reaches a terminal
// state, so an expired workspace is removed without a local copy.
func (l *LocalGit) removeExpiredWorkspace(ctx context.Context, root *os.Root, record cleanupOwnershipRecord, total, attempts, ownership *RemovalTotal) (bool, error) {
	release, ok := l.uses.TryCleanup(record.Path)
	if !ok {
		return false, nil
	}
	defer release()
	return l.removeExpiredWorkspaceLocked(ctx, root, record.Path, &record, false, total, attempts, ownership)
}

func (l *LocalGit) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, fullPath string, record *cleanupOwnershipRecord, attempt bool, total, attempts, ownership *RemovalTotal) (bool, error) {
	if !takeCleanupSlot(ctx) {
		return false, nil
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return false, err
	}
	if err := cleanupRetentionScratchVolumes(ctx, root, relativePath, fullPath); err != nil {
		return false, err
	}
	sourceWorktree := l.isSourceWorktree(ctx, fullPath)
	if attempt && !sourceWorktree {
		if record != nil && record.WorktreeGitDir != "" {
			linkErr := fmt.Errorf("worktree %s is no longer linked to source", fullPath)
			l.logger.Warn("git worktree remove failed during retention", "path", fullPath, "error", linkErr)
			if err := l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, *record, linkErr, total); err != nil {
				return false, err
			}
		} else {
			if l.isGitWorkspace(ctx, fullPath) {
				return false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
			}
			if err := l.uses.Stop(ctx, fullPath); err != nil {
				return false, err
			}
			if err := removeRetentionPath(root, relativePath, total); err != nil {
				return false, err
			}
		}
	} else {
		size, err := retentionBytesWritable(root, relativePath)
		if err != nil {
			return false, err
		}
		if !sourceWorktree {
			if record != nil && record.WorktreeGitDir != "" && l.hasOwnedWorktreeEvidence(root, relativePath, *record) {
				linkErr := fmt.Errorf("worktree %s is no longer linked to source", fullPath)
				l.logger.Warn("git worktree remove failed during retention", "path", fullPath, "error", linkErr)
				if err := l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, *record, linkErr, total); err != nil {
					return false, err
				}
			} else {
				entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
				if err != nil {
					return false, err
				}
				if l.isGitWorkspace(ctx, fullPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
					return false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
				}
				if err := l.removePath(ctx, fullPath); err != nil {
					return false, err
				}
				total.Count++
				total.Bytes += size
			}
		} else {
			if err := l.removePath(ctx, fullPath); err != nil {
				l.logger.Warn("git worktree remove failed during retention", "path", fullPath, "error", err)
				if record == nil || record.WorktreeGitDir == "" {
					return false, err
				}
				if retireErr := l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, *record, err, total); retireErr != nil {
					return false, retireErr
				}
			} else {
				total.Count++
				total.Bytes += size
			}
		}
	}
	l.uses.SetSetupFailed(fullPath, false)
	return true, errors.Join(
		l.removeOwnedWorkspaceJobTmp(ctx, fullPath, attempts),
		removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
		hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
	)
}

func (l *LocalGit) hasOwnedWorktreeEvidence(root *os.Root, relativePath string, record cleanupOwnershipRecord) bool {
	if _, err := root.Lstat(filepath.Join(relativePath, ".git")); err == nil {
		return true
	}
	if record.WorktreeGitDir != "" {
		if _, err := os.Lstat(record.WorktreeGitDir); err == nil {
			return true
		}
	}
	return false
}

func (l *LocalGit) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath string, record cleanupOwnershipRecord, gitErr error, total *RemovalTotal) error {
	fullPath := filepath.Clean(filepath.Join(l.root, relativePath))
	if filepath.Clean(record.Path) != fullPath {
		return fmt.Errorf("retire owned worktree %s: ownership path mismatch: %w", fullPath, gitErr)
	}
	sourceCommonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", fullPath, errors.Join(gitErr, err))
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) {
		return fmt.Errorf("retire owned worktree %s: ownership registration mismatch: %w", fullPath, gitErr)
	}
	wsInfo, err := root.Lstat(relativePath)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: inspect checkout: %w", fullPath, errors.Join(gitErr, err))
	}
	if !wsInfo.IsDir() {
		return fmt.Errorf("retire owned worktree %s: checkout is not a directory: %w", fullPath, gitErr)
	}
	gitFileExists, err := verifyCheckoutGitFile(root, relativePath, fullPath, record.WorktreeGitDir)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
	}
	if !gitFileExists && !regExists {
		return fmt.Errorf("retire owned worktree %s: missing worktree identity evidence: %w", fullPath, gitErr)
	}
	if !gitFileExists && l.isGitWorkspace(ctx, fullPath) {
		return fmt.Errorf("retire owned worktree %s: refusing to remove unmanaged git workspace: %w", fullPath, gitErr)
	}
	if err := l.uses.Stop(ctx, fullPath); err != nil {
		return errors.Join(gitErr, err)
	}
	beforeBytes := total.Bytes
	if err := removeRetentionPath(root, relativePath, total); err != nil {
		return errors.Join(gitErr, err)
	}
	if regExists {
		if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record.WorktreeGitDir, fullPath); err != nil {
			return errors.Join(gitErr, err)
		}
	}
	l.logger.Info(
		"retired owned worktree after git removal failure",
		"path", fullPath,
		"worktree_git_dir", record.WorktreeGitDir,
		"bytes", total.Bytes-beforeBytes,
		"registration_removed", regExists,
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

func verifyOwnedWorktreeRegistration(sourceCommonDir, worktreeGitDir, expectedWorkspacePath string) (matched bool, returnErr error) {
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
	return verifyOwnedWorktreeRegistrationInRoot(adminRoot, filepath.Base(worktreeGitDir), expectedWorkspacePath)
}

func verifyOwnedWorktreeRegistrationInRoot(adminRoot *os.Root, adminName, expectedWorkspacePath string) (bool, error) {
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
	return true, nil
}

func (l *LocalGit) removeOwnedWorktreeRegistration(ctx context.Context, sourceCommonDir, worktreeGitDir, expectedWorkspacePath string) (returnErr error) {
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
	exists, err := verifyOwnedWorktreeRegistrationInRoot(adminRoot, adminName, expectedWorkspacePath)
	if err != nil || !exists {
		return err
	}
	var discarded RemovalTotal
	if err := removeRetentionPath(adminRoot, adminName, &discarded); err != nil {
		return fmt.Errorf("remove worktree registration %s: %w", adminName, err)
	}
	return nil
}

func (l *LocalGit) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, attempts *RemovalTotal) error {
	if attempts == nil {
		return nil
	}
	var failures []error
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
			failures = append(failures, err)
			continue
		}
		if !info.IsDir() {
			failures = append(failures, fmt.Errorf("job tmp is not a directory: %s", clean))
			continue
		}
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, clean, l.scanWorkspacePaths)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			continue
		}
		parentRoot, err := os.OpenRoot(filepath.Dir(clean))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		removeErr := removeRetentionPath(parentRoot, filepath.Base(clean), attempts)
		closeErr := parentRoot.Close()
		if err := errors.Join(removeErr, closeErr); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
