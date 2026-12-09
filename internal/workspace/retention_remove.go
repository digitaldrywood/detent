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
	wsInfo, wsErr := root.Lstat(relativePath)
	if errors.Is(wsErr, fs.ErrNotExist) {
		if record != nil && record.WorktreeGitDir != "" {
			if err := l.retireMissingCheckoutRegistration(ctx, fullPath, *record); err != nil {
				return false, err
			}
		}
	} else if wsErr != nil {
		return false, wsErr
	} else {
		if err := cleanupRetentionScratchVolumes(ctx, root, relativePath, fullPath); err != nil {
			return false, err
		}
		if record != nil && record.WorktreeGitDir != "" {
			if err := l.removeRecordedWorktreeCheckout(ctx, root, relativePath, fullPath, wsInfo, *record, total); err != nil {
				return false, err
			}
		} else {
			if err := l.removeUnrecordedOrLegacyCheckout(ctx, root, relativePath, fullPath, attempt, total); err != nil {
				return false, err
			}
		}
	}
	l.uses.SetSetupFailed(fullPath, false)
	jobTmpPending, jobTmpErr := l.removeOwnedWorkspaceJobTmp(ctx, fullPath, attempts)
	if jobTmpErr != nil {
		return false, jobTmpErr
	}
	if jobTmpPending {
		return false, nil
	}
	return true, errors.Join(
		removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
		hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
	)
}

func (l *LocalGit) retireMissingCheckoutRegistration(ctx context.Context, fullPath string, record cleanupOwnershipRecord) error {
	cleanPath := filepath.Clean(fullPath)
	if filepath.Clean(record.Path) != cleanPath {
		return fmt.Errorf("retire owned worktree %s: ownership path mismatch", cleanPath)
	}
	sourceCommonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", cleanPath, err)
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) {
		return fmt.Errorf("retire owned worktree %s: ownership registration mismatch", cleanPath)
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanPath)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", cleanPath, err)
	}
	if !regExists {
		return nil
	}
	if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record.WorktreeGitDir, cleanPath); err != nil {
		return err
	}
	l.logger.Info(
		"retired owned worktree after git removal failure",
		"path", cleanPath,
		"worktree_git_dir", record.WorktreeGitDir,
		"bytes", int64(0),
		"registration_removed", true,
	)
	return nil
}

func (l *LocalGit) removeRecordedWorktreeCheckout(ctx context.Context, root *os.Root, relativePath, fullPath string, wsInfo fs.FileInfo, record cleanupOwnershipRecord, total *RemovalTotal) error {
	cleanPath := filepath.Clean(fullPath)
	if filepath.Clean(record.Path) != cleanPath {
		return fmt.Errorf("retire owned worktree %s: ownership path mismatch", cleanPath)
	}
	sourceCommonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", cleanPath, err)
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) {
		return fmt.Errorf("retire owned worktree %s: ownership registration mismatch", cleanPath)
	}
	if !wsInfo.IsDir() {
		return fmt.Errorf("retire owned worktree %s: checkout is not a directory", cleanPath)
	}
	gitFileExists, err := verifyCheckoutGitFile(root, relativePath, cleanPath, record.WorktreeGitDir)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", cleanPath, err)
	}
	if !gitFileExists {
		regExists, regErr := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanPath)
		if regErr != nil {
			return fmt.Errorf("retire owned worktree %s: %w", cleanPath, regErr)
		}
		if regExists {
			return fmt.Errorf("retire owned worktree %s: checkout missing linked .git file", cleanPath)
		}
		entries, readErr := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
		if readErr != nil {
			return readErr
		}
		if l.isGitWorkspace(ctx, cleanPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
			return fmt.Errorf("retire owned worktree %s: checkout missing linked .git file", cleanPath)
		}
		size, sizeErr := retentionBytesWritable(root, relativePath)
		if sizeErr != nil {
			return sizeErr
		}
		if err := l.removePath(ctx, cleanPath); err != nil {
			return err
		}
		total.Count++
		total.Bytes += size
		return nil
	}
	size, err := retentionBytesWritable(root, relativePath)
	if err != nil {
		return err
	}
	if err := l.uses.Stop(ctx, cleanPath); err != nil {
		return err
	}
	if _, gitErr := l.runGit(ctx, "worktree", "remove", "--force", cleanPath); gitErr != nil {
		l.logger.Warn("git worktree remove failed during retention", "path", cleanPath, "error", gitErr)
		return l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, gitErr, total)
	}
	if _, statErr := root.Lstat(relativePath); statErr == nil {
		if err := removeRetentionPath(root, relativePath, total); err != nil {
			return err
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	} else {
		total.Count++
		total.Bytes += size
	}
	regExists, regErr := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanPath)
	if regErr != nil {
		return fmt.Errorf("retire owned worktree %s: %w", cleanPath, regErr)
	}
	if regExists {
		if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record.WorktreeGitDir, cleanPath); err != nil {
			return err
		}
	}
	return nil
}

func (l *LocalGit) removeUnrecordedOrLegacyCheckout(ctx context.Context, root *os.Root, relativePath, fullPath string, attempt bool, total *RemovalTotal) error {
	sourceWorktree := l.isSourceWorktree(ctx, fullPath)
	if attempt && !sourceWorktree {
		if l.isGitWorkspace(ctx, fullPath) {
			return fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
		}
		if err := l.uses.Stop(ctx, fullPath); err != nil {
			return err
		}
		return removeRetentionPath(root, relativePath, total)
	}
	size, err := retentionBytesWritable(root, relativePath)
	if err != nil {
		return err
	}
	if !sourceWorktree {
		entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
		if err != nil {
			return err
		}
		if l.isGitWorkspace(ctx, fullPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
			return fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
		}
		if err := l.removePath(ctx, fullPath); err != nil {
			return err
		}
		total.Count++
		total.Bytes += size
		return nil
	}
	if err := l.removePath(ctx, fullPath); err != nil {
		l.logger.Warn("git worktree remove failed during retention", "path", fullPath, "error", err)
		return err
	}
	total.Count++
	total.Bytes += size
	return nil
}

func (l *LocalGit) hasPendingCleanupArtifacts(record cleanupOwnershipRecord) bool {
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

func (l *LocalGit) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath, sourceCommonDir string, record cleanupOwnershipRecord, gitErr error, total *RemovalTotal) error {
	fullPath := filepath.Clean(filepath.Join(l.root, relativePath))
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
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

func (l *LocalGit) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, attempts *RemovalTotal) (bool, error) {
	if attempts == nil {
		return false, nil
	}
	var failures []error
	var pending bool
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
			pending = true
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
	return pending, errors.Join(failures...)
}
