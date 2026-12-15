package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

const retentionRetirePrefix = "retire-"

// Completed work is published to the Hub before its item reaches a terminal
// state, so an expired workspace is removed without a local copy.
func (l *LocalGit) removeExpiredWorkspace(ctx context.Context, root *os.Root, record cleanupOwnershipRecord, request RetentionRequest, total, attempts, ownership *RemovalTotal) (bool, error) {
	release, ok := l.uses.TryCleanup(record.Path)
	if !ok {
		return false, nil
	}
	defer release()
	return l.removeExpiredWorkspaceLocked(ctx, root, record.Path, &record, false, request, total, attempts, ownership)
}

func (l *LocalGit) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, fullPath string, record *cleanupOwnershipRecord, attempt bool, request RetentionRequest, total, attempts, ownership *RemovalTotal) (bool, error) {
	if !takeCleanupSlot(ctx) {
		return false, nil
	}
	recordFailure := func(removed bool, err error) (bool, error) {
		if err != nil && record != nil {
			err = errors.Join(err, l.recordRetentionFailure(*record, request.Now))
		}
		return removed, err
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return recordFailure(false, err)
	}
	info, err := root.Lstat(relativePath)
	if errors.Is(err, fs.ErrNotExist) && record != nil && (record.CleanupStarted || record.StagedRetirePath != "") {
		if err := l.finishPendingCheckoutRetirement(ctx, root, record, total); err != nil {
			return recordFailure(false, err)
		}
		if err := l.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts); err != nil {
			return recordFailure(true, err)
		}
		l.uses.SetSetupFailed(fullPath, false)
		return true, errors.Join(
			removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
			hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
		)
	}
	if err != nil {
		return recordFailure(false, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return recordFailure(false, fmt.Errorf("retention workspace is not a directory: %s", fullPath))
	}
	identityMatched := false
	if record != nil && record.CheckoutIdentity != "" {
		identityMatched = checkoutRootIdentity(root, relativePath) == record.CheckoutIdentity
		if !identityMatched {
			residue, residueErr := isDetentOnlyResidue(root, relativePath)
			if residueErr != nil {
				return recordFailure(false, residueErr)
			}
			if !residue || l.isGitWorkspace(ctx, fullPath) {
				l.logger.Warn("workspace retention checkout identity mismatch", "path", fullPath)
				return recordFailure(false, fmt.Errorf("checkout identity mismatch for %s", fullPath))
			}
		}
	}
	if err := cleanupRetentionScratchVolumes(ctx, root, relativePath, fullPath); err != nil {
		return recordFailure(false, err)
	}
	sourceWorktree := l.isSourceWorktree(ctx, fullPath)
	canFallback := record != nil && record.canRetireAfterGitFailure() && identityMatched
	if attempt && !sourceWorktree && !canFallback {
		if err := l.uses.Stop(ctx, fullPath); err != nil {
			return recordFailure(false, err)
		}
		if err := removeRetentionPath(root, relativePath, total); err != nil {
			return recordFailure(false, err)
		}
	} else {
		size, err := retentionBytesWritable(root, relativePath)
		if err != nil {
			return recordFailure(false, err)
		}
		if !sourceWorktree && !canFallback {
			residue, residueErr := isDetentOnlyResidue(root, relativePath)
			if residueErr != nil {
				return recordFailure(false, residueErr)
			}
			if l.isGitWorkspace(ctx, fullPath) || !residue {
				return recordFailure(false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath))
			}
			if err := l.uses.Stop(ctx, fullPath); err != nil {
				return recordFailure(false, err)
			}
			if err := removeRetentionTree(root, relativePath); err != nil {
				return recordFailure(false, err)
			}
			total.Count++
			total.Bytes += size
		} else {
			if err := l.uses.Stop(ctx, fullPath); err != nil {
				return recordFailure(false, err)
			}
			gitErr := l.removeWorktreeWithGit(ctx, fullPath, sourceWorktree)
			if gitErr != nil {
				l.logger.Warn("git worktree remove failed; attempting owned checkout retirement", "path", fullPath, "error", gitErr)
				if !canFallback {
					return recordFailure(false, gitErr)
				}
				retired, retireErr := l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, record, size, gitErr, total)
				if retireErr != nil {
					return recordFailure(retired, retireErr)
				}
			} else {
				if _, statErr := root.Lstat(relativePath); statErr == nil {
					if record != nil && record.CheckoutIdentity != "" && checkoutRootIdentity(root, relativePath) != record.CheckoutIdentity {
						return recordFailure(false, fmt.Errorf("residual checkout identity mismatch for %s", fullPath))
					}
					if err := removeRetentionTree(root, relativePath); err != nil {
						return recordFailure(false, err)
					}
				} else if !errors.Is(statErr, fs.ErrNotExist) {
					return recordFailure(false, statErr)
				}
				total.Count++
				total.Bytes += size
			}
		}
	}
	if err := l.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts); err != nil {
		return recordFailure(true, err)
	}
	l.uses.SetSetupFailed(fullPath, false)
	return true, errors.Join(
		removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
		hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
	)
}

func (l *LocalGit) removeWorktreeWithGit(ctx context.Context, fullPath string, sourceWorktree bool) error {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, gitErr := l.runGit(ctx, "worktree", "remove", "--force", fullPath)
	if gitErr == nil || !sourceWorktree {
		return gitErr
	}
	remediatedPath, chmodErr := remediateWorkspacePathPermissions(l.root, fullPath)
	if chmodErr != nil {
		return &workspaceRemovalError{
			path:        fullPath,
			remediation: workspaceRemovalRemediation,
			err:         errors.Join(gitErr, fmt.Errorf("remediate workspace permissions: %w", chmodErr)),
		}
	}
	if !l.isSourceWorktree(ctx, remediatedPath) {
		return gitErr
	}
	if _, retryErr := l.runGit(ctx, "worktree", "remove", "--force", remediatedPath); retryErr != nil {
		return &workspaceRemovalError{
			path:        remediatedPath,
			remediation: workspaceRemovalRemediation,
			err:         retryErr,
		}
	}
	return nil
}

func (l *LocalGit) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath string, record *cleanupOwnershipRecord, size int64, gitErr error, total *RemovalTotal) (bool, error) {
	preInfo, err := root.Lstat(relativePath)
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	if !preInfo.IsDir() || preInfo.Mode()&os.ModeSymlink != 0 || checkoutRootIdentity(root, relativePath) != record.CheckoutIdentity {
		return false, errors.Join(gitErr, fmt.Errorf("checkout identity mismatch before retirement: %s", record.Path))
	}
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	verifyErr := verifyOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
	release()
	if verifyErr != nil {
		return false, errors.Join(gitErr, verifyErr)
	}
	if err := root.MkdirAll(".detent", 0o700); err != nil {
		return false, errors.Join(gitErr, err)
	}
	retireRel, err := retentionRetireRelativePath()
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	record.CleanupStarted = true
	record.StagedRetirePath = retireRel
	if err := l.writeOwnershipRecord(*record); err != nil {
		record.StagedRetirePath = ""
		return false, errors.Join(gitErr, err)
	}
	if err := root.Rename(relativePath, retireRel); err != nil {
		record.StagedRetirePath = ""
		return false, errors.Join(gitErr, fmt.Errorf("stage owned checkout for retirement: %w", err))
	}
	stagedInfo, statErr := root.Lstat(retireRel)
	if statErr != nil || !os.SameFile(preInfo, stagedInfo) || checkoutRootIdentity(root, retireRel) != record.CheckoutIdentity {
		restoreErr := root.Rename(retireRel, relativePath)
		if restoreErr == nil {
			record.StagedRetirePath = ""
		}
		return false, errors.Join(gitErr, statErr, fmt.Errorf("staged checkout identity mismatch for %s", record.Path), restoreErr)
	}
	if err := removeRetentionTree(root, retireRel); err != nil {
		restoreErr := root.Rename(retireRel, relativePath)
		if restoreErr == nil || errors.Is(restoreErr, fs.ErrNotExist) {
			record.StagedRetirePath = ""
			restoreErr = nil
		}
		return false, errors.Join(gitErr, fmt.Errorf("remove owned checkout %s: %w", record.Path, err), restoreErr)
	}
	record.StagedRetirePath = ""
	total.Count++
	total.Bytes += size
	release, err = l.acquireSourceOperation(ctx)
	if err != nil {
		return true, err
	}
	regErr := retireOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
	release()
	if regErr != nil {
		return true, regErr
	}
	l.logger.Info("retired owned worktree after git removal failure", "path", record.Path, "bytes", size)
	return true, nil
}

func (l *LocalGit) finishPendingCheckoutRetirement(ctx context.Context, root *os.Root, record *cleanupOwnershipRecord, total *RemovalTotal) error {
	if record.StagedRetirePath != "" {
		cleanStaged := filepath.Clean(record.StagedRetirePath)
		if filepath.Dir(cleanStaged) != ".detent" || !strings.HasPrefix(filepath.Base(cleanStaged), retentionRetirePrefix) {
			return fmt.Errorf("invalid staged retirement path: %s", record.StagedRetirePath)
		}
		if _, err := root.Lstat(cleanStaged); err == nil {
			if record.CheckoutIdentity == "" || checkoutRootIdentity(root, cleanStaged) != record.CheckoutIdentity {
				return fmt.Errorf("staged checkout identity mismatch for %s", record.Path)
			}
			stagedFull := filepath.Join(l.root, cleanStaged)
			pids, err := scanOwnedWorkspaceProcessIDs(ctx, stagedFull, l.scanWorkspacePaths)
			if err != nil {
				return err
			}
			if len(pids) > 0 {
				return fmt.Errorf("staged checkout still has active processes: %s", record.Path)
			}
			if err := cleanupRetentionScratchVolumes(ctx, root, cleanStaged, stagedFull); err != nil {
				return err
			}
			if err := removeRetentionPath(root, cleanStaged, total); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		record.StagedRetirePath = ""
	}
	if record.WorktreeGitDir != "" && record.RegistrationIdentity != "" {
		release, err := l.acquireSourceOperation(ctx)
		if err != nil {
			return err
		}
		regErr := retireOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
		release()
		if regErr != nil {
			return regErr
		}
	}
	return nil
}

func verifyOwnedWorktreeRegistrationLocked(sourceCommonDir string, record cleanupOwnershipRecord) (returnErr error) {
	worktreesRoot, adminName, err := openOwnedWorktreeRegistrationRoot(sourceCommonDir, record)
	if err != nil {
		return err
	}
	if worktreesRoot == nil {
		return nil
	}
	defer func() {
		returnErr = errors.Join(returnErr, worktreesRoot.Close())
	}()
	return verifyOwnedWorktreeRegistrationInRoot(worktreesRoot, adminName, record)
}

func retireOwnedWorktreeRegistrationLocked(sourceCommonDir string, record cleanupOwnershipRecord) (returnErr error) {
	worktreesRoot, adminName, err := openOwnedWorktreeRegistrationRoot(sourceCommonDir, record)
	if err != nil {
		return err
	}
	if worktreesRoot == nil {
		return nil
	}
	defer func() {
		returnErr = errors.Join(returnErr, worktreesRoot.Close())
	}()
	if err := verifyOwnedWorktreeRegistrationInRoot(worktreesRoot, adminName, record); err != nil {
		return err
	}
	if _, err := worktreesRoot.Lstat(adminName); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return removeRetentionTree(worktreesRoot, adminName)
}

func openOwnedWorktreeRegistrationRoot(sourceCommonDir string, record cleanupOwnershipRecord) (*os.Root, string, error) {
	if record.WorktreeGitDir == "" || record.RegistrationIdentity == "" {
		return nil, "", fmt.Errorf("missing worktree registration identity for %s", record.Path)
	}
	worktreesParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	cleanGitDir := filepath.Clean(record.WorktreeGitDir)
	adminName := filepath.Base(cleanGitDir)
	if adminName == "" || adminName == "." || adminName == ".." || filepath.Join(worktreesParent, adminName) != cleanGitDir {
		return nil, "", fmt.Errorf("invalid worktree registration path %s", record.WorktreeGitDir)
	}
	parentInfo, err := os.Lstat(worktreesParent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("worktrees directory is not a directory: %s", worktreesParent)
	}
	worktreesRoot, err := os.OpenRoot(worktreesParent)
	if err != nil {
		return nil, "", err
	}
	return worktreesRoot, adminName, nil
}

func verifyOwnedWorktreeRegistrationInRoot(worktreesRoot *os.Root, adminName string, record cleanupOwnershipRecord) error {
	info, err := worktreesRoot.Lstat(adminName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree registration is not a directory: %s", record.WorktreeGitDir)
	}
	if checkoutRootIdentity(worktreesRoot, adminName) != record.RegistrationIdentity {
		return fmt.Errorf("worktree registration identity mismatch for %s", record.WorktreeGitDir)
	}
	gitdirRel := filepath.Join(adminName, "gitdir")
	gitdirInfo, err := worktreesRoot.Lstat(gitdirRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !gitdirInfo.Mode().IsRegular() {
		return fmt.Errorf("worktree registration gitdir is not a regular file: %s", record.WorktreeGitDir)
	}
	data, err := worktreesRoot.ReadFile(gitdirRel)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(string(data))
	if target == "" {
		return nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(record.WorktreeGitDir, target)
	}
	expected := filepath.Join(record.Path, ".git")
	if filepath.Clean(target) != filepath.Clean(expected) && bestEffortCanonicalPath(target) != bestEffortCanonicalPath(expected) {
		return fmt.Errorf("worktree registration gitdir points to another checkout: %s", record.WorktreeGitDir)
	}
	return nil
}

func (l *LocalGit) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, request RetentionRequest, attempts *RemovalTotal) error {
	sharedBase := sharedWorkerScratchBase()
	currentBase := workerScratchBase()
	var failures []error
	for _, scratchDir := range workerScratchRoots(fullPath) {
		info, err := os.Lstat(scratchDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if errors.Is(err, fs.ErrPermission) && sharedBase != currentBase && pathWithin(sharedBase, scratchDir) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			failures = append(failures, fmt.Errorf("worker scratch is not a directory: %s", scratchDir))
			continue
		}
		group := filepath.Dir(scratchDir)
		base := filepath.Dir(group)
		if err := ensurePrivateDirectories(base, group); err != nil {
			failures = append(failures, err)
			continue
		}
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, scratchDir, l.scanWorkspacePaths)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			failures = append(failures, fmt.Errorf("worker scratch still has active processes: %s", scratchDir))
			continue
		}
		if err := l.removeScratchRootDir(ctx, group, filepath.Base(scratchDir), scratchDir, request, attempts); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (l *LocalGit) removeScratchRootDir(ctx context.Context, group, rel, scratchDir string, request RetentionRequest, attempts *RemovalTotal) (returnErr error) {
	groupRoot, err := os.OpenRoot(group)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, groupRoot.Close())
	}()
	if err := retentionDirectory(groupRoot, rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := fs.ReadDir(groupRoot.FS(), filepath.ToSlash(rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	checks := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "attempt-") {
			continue
		}
		if checks >= maxAttemptRetentionScans {
			return nil
		}
		checks++
		var registered, terminal bool
		if request.ScratchState != nil {
			registered, terminal, err = request.ScratchState(ctx, filepath.Join(scratchDir, entry.Name()))
			if err != nil {
				return err
			}
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !terminal && (registered || request.Now.Before(info.ModTime().Add(time.Hour))) {
			return nil
		}
	}
	if err := cleanupRetentionScratchVolumes(ctx, groupRoot, rel, scratchDir); err != nil {
		return fmt.Errorf("detach scratch volumes %s: %w", scratchDir, err)
	}
	return removeRetentionPath(groupRoot, rel, attempts)
}

func isDetentOnlyResidue(root *os.Root, relativePath string) (bool, error) {
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
	if err != nil {
		return false, err
	}
	return len(entries) == 1 && entries[0].Name() == ".detent" && entries[0].IsDir(), nil
}

func removeRetentionTree(root *os.Root, path string) error {
	if err := root.RemoveAll(path); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if chmodErr := makeRetentionTreeWritable(root, path); chmodErr != nil {
			return errors.Join(err, chmodErr)
		}
		if retryErr := root.RemoveAll(path); retryErr != nil {
			return retryErr
		}
	}
	return nil
}

func retentionRetireRelativePath() (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", err
	}
	return filepath.Join(".detent", retentionRetirePrefix+hex.EncodeToString(suffix[:])), nil
}
