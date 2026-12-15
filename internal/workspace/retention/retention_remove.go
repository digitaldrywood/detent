package retention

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
)

const retentionRetirePrefix = "retire-"

func (h *Host) removeExpiredWorkspace(ctx context.Context, root *os.Root, record OwnershipRecord, request Request, total, attempts, ownership *RemovalTotal) (bool, error) {
	release, ok := h.TryCleanupUse(record.Path)
	if !ok {
		return false, nil
	}
	defer release()
	return h.removeExpiredWorkspaceLocked(ctx, root, record.Path, &record, false, request, total, attempts, ownership)
}

func (h *Host) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, fullPath string, record *OwnershipRecord, attempt bool, request Request, total, attempts, ownership *RemovalTotal) (bool, error) {
	if !h.TakeCleanupSlot(ctx) {
		return false, nil
	}
	recordFailure := func(removed bool, err error) (bool, error) {
		if err != nil && record != nil {
			err = errors.Join(err, h.RecordRetentionFailure(*record, request.Now))
		}
		return removed, err
	}
	relativePath, err := filepath.Rel(h.Root, fullPath)
	if err != nil {
		return recordFailure(false, err)
	}
	info, err := root.Lstat(relativePath)
	if errors.Is(err, fs.ErrNotExist) && record != nil && (record.CleanupStarted || record.StagedRetirePath != "") {
		if err := h.finishPendingCheckoutRetirement(ctx, root, record, total); err != nil {
			return recordFailure(false, err)
		}
		if err := h.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts); err != nil {
			return recordFailure(true, err)
		}
		h.SetSetupFailed(fullPath, false)
		return true, errors.Join(
			RemovePath(root, h.CleanupOwnershipRecordRelPath(fullPath), ownership),
			h.ClearWorkspaceSetupPending(h.Root, fullPath),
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
		identityMatched = CheckoutRootIdentity(root, relativePath) == record.CheckoutIdentity
		if !identityMatched {
			residue, residueErr := isDetentOnlyResidue(root, relativePath)
			if residueErr != nil {
				return recordFailure(false, residueErr)
			}
			if !residue || h.IsGitWorkspace(ctx, fullPath) {
				h.Logger.Warn("workspace retention checkout identity mismatch", "path", fullPath)
				return recordFailure(false, fmt.Errorf("checkout identity mismatch for %s", fullPath))
			}
		}
	}
	if err := CleanupScratchVolumes(ctx, root, relativePath, fullPath, h.CleanupScratchVolumes); err != nil {
		return recordFailure(false, err)
	}
	sourceWorktree := h.IsSourceWorktree(ctx, fullPath)
	canFallback := record != nil && record.CanRetireAfterGitFailure() && identityMatched
	if attempt && !sourceWorktree && !canFallback {
		if err := h.StopUse(ctx, fullPath); err != nil {
			return recordFailure(false, err)
		}
		if err := RemovePath(root, relativePath, total); err != nil {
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
			if h.IsGitWorkspace(ctx, fullPath) || !residue {
				return recordFailure(false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath))
			}
			if err := h.StopUse(ctx, fullPath); err != nil {
				return recordFailure(false, err)
			}
			if err := removeRetentionTree(root, relativePath); err != nil {
				return recordFailure(false, err)
			}
			total.Count++
			total.Bytes += size
		} else {
			if err := h.StopUse(ctx, fullPath); err != nil {
				return recordFailure(false, err)
			}
			gitErr := h.removeWorktreeWithGit(ctx, fullPath, sourceWorktree)
			if gitErr != nil {
				h.Logger.Warn("git worktree remove failed; attempting owned checkout retirement", "path", fullPath, "error", gitErr)
				if !canFallback {
					return recordFailure(false, gitErr)
				}
				retired, retireErr := h.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, record, size, gitErr, total)
				if retireErr != nil {
					return recordFailure(retired, retireErr)
				}
			} else {
				if _, statErr := root.Lstat(relativePath); statErr == nil {
					if record != nil && record.CheckoutIdentity != "" && CheckoutRootIdentity(root, relativePath) != record.CheckoutIdentity {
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
	if err := h.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts); err != nil {
		return recordFailure(true, err)
	}
	h.SetSetupFailed(fullPath, false)
	return true, errors.Join(
		RemovePath(root, h.CleanupOwnershipRecordRelPath(fullPath), ownership),
		h.ClearWorkspaceSetupPending(h.Root, fullPath),
	)
}

func (h *Host) removeWorktreeWithGit(ctx context.Context, fullPath string, sourceWorktree bool) error {
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, gitErr := h.RunGit(ctx, "worktree", "remove", "--force", fullPath)
	if gitErr == nil || !sourceWorktree {
		return gitErr
	}
	remediatedPath, chmodErr := h.RemediateWorkspacePathPermissions(h.Root, fullPath)
	if chmodErr != nil {
		return h.WrapWorkspaceRemovalError(fullPath, errors.Join(gitErr, fmt.Errorf("remediate workspace permissions: %w", chmodErr)))
	}
	if !h.IsSourceWorktree(ctx, remediatedPath) {
		return gitErr
	}
	if _, retryErr := h.RunGit(ctx, "worktree", "remove", "--force", remediatedPath); retryErr != nil {
		return h.WrapWorkspaceRemovalError(remediatedPath, retryErr)
	}
	return nil
}

func (h *Host) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath string, record *OwnershipRecord, size int64, gitErr error, total *RemovalTotal) (bool, error) {
	preInfo, err := root.Lstat(relativePath)
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	if !preInfo.IsDir() || preInfo.Mode()&os.ModeSymlink != 0 || CheckoutRootIdentity(root, relativePath) != record.CheckoutIdentity {
		return false, errors.Join(gitErr, fmt.Errorf("checkout identity mismatch before retirement: %s", record.Path))
	}
	release, err := h.AcquireSourceOperation(ctx)
	if err != nil {
		return false, errors.Join(gitErr, err)
	}
	verifyErr := h.verifyOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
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
	if err := h.WriteOwnershipRecord(*record); err != nil {
		record.StagedRetirePath = ""
		return false, errors.Join(gitErr, err)
	}
	if err := root.Rename(relativePath, retireRel); err != nil {
		record.StagedRetirePath = ""
		return false, errors.Join(gitErr, fmt.Errorf("stage owned checkout for retirement: %w", err))
	}
	stagedInfo, statErr := root.Lstat(retireRel)
	if statErr != nil || !os.SameFile(preInfo, stagedInfo) || CheckoutRootIdentity(root, retireRel) != record.CheckoutIdentity {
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
	release, err = h.AcquireSourceOperation(ctx)
	if err != nil {
		return true, err
	}
	regErr := h.retireOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
	release()
	if regErr != nil {
		return true, regErr
	}
	h.Logger.Info("retired owned worktree after git removal failure", "path", record.Path, "bytes", size)
	return true, nil
}

func (h *Host) finishPendingCheckoutRetirement(ctx context.Context, root *os.Root, record *OwnershipRecord, total *RemovalTotal) error {
	if record.StagedRetirePath != "" {
		cleanStaged := filepath.Clean(record.StagedRetirePath)
		if filepath.Dir(cleanStaged) != ".detent" || !strings.HasPrefix(filepath.Base(cleanStaged), retentionRetirePrefix) {
			return fmt.Errorf("invalid staged retirement path: %s", record.StagedRetirePath)
		}
		if _, err := root.Lstat(cleanStaged); err == nil {
			if record.CheckoutIdentity == "" || CheckoutRootIdentity(root, cleanStaged) != record.CheckoutIdentity {
				return fmt.Errorf("staged checkout identity mismatch for %s", record.Path)
			}
			stagedFull := filepath.Join(h.Root, cleanStaged)
			pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, stagedFull)
			if err != nil {
				return err
			}
			if len(pids) > 0 {
				return fmt.Errorf("staged checkout still has active processes: %s", record.Path)
			}
			if err := CleanupScratchVolumes(ctx, root, cleanStaged, stagedFull, h.CleanupScratchVolumes); err != nil {
				return err
			}
			if err := RemovePath(root, cleanStaged, total); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		record.StagedRetirePath = ""
	}
	if record.WorktreeGitDir != "" && record.RegistrationIdentity != "" {
		release, err := h.AcquireSourceOperation(ctx)
		if err != nil {
			return err
		}
		regErr := h.retireOwnedWorktreeRegistrationLocked(record.SourceCommonDir, *record)
		release()
		if regErr != nil {
			return regErr
		}
	}
	return nil
}

func (h *Host) verifyOwnedWorktreeRegistrationLocked(sourceCommonDir string, record OwnershipRecord) (returnErr error) {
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
	return h.verifyOwnedWorktreeRegistrationInRoot(worktreesRoot, adminName, record)
}

func (h *Host) retireOwnedWorktreeRegistrationLocked(sourceCommonDir string, record OwnershipRecord) (returnErr error) {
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
	if err := h.verifyOwnedWorktreeRegistrationInRoot(worktreesRoot, adminName, record); err != nil {
		return err
	}
	if _, err := worktreesRoot.Lstat(adminName); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return removeRetentionTree(worktreesRoot, adminName)
}

func openOwnedWorktreeRegistrationRoot(sourceCommonDir string, record OwnershipRecord) (*os.Root, string, error) {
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

func (h *Host) verifyOwnedWorktreeRegistrationInRoot(worktreesRoot *os.Root, adminName string, record OwnershipRecord) error {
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
	if CheckoutRootIdentity(worktreesRoot, adminName) != record.RegistrationIdentity {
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
	if filepath.Clean(target) != filepath.Clean(expected) && h.BestEffortCanonicalPath(target) != h.BestEffortCanonicalPath(expected) {
		return fmt.Errorf("worktree registration gitdir points to another checkout: %s", record.WorktreeGitDir)
	}
	return nil
}

func (h *Host) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, request Request, attempts *RemovalTotal) error {
	sharedBase := h.SharedWorkerScratchBase()
	currentBase := h.WorkerScratchBase()
	var failures []error
	for _, scratchDir := range h.WorkerScratchRoots(fullPath) {
		info, err := os.Lstat(scratchDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if errors.Is(err, fs.ErrPermission) && sharedBase != currentBase && h.PathWithin(sharedBase, scratchDir) {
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
		if err := h.EnsurePrivateDirectories(base, group); err != nil {
			failures = append(failures, err)
			continue
		}
		pids, err := h.ScanOwnedWorkspaceProcessIDs(ctx, scratchDir)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if len(pids) > 0 {
			failures = append(failures, fmt.Errorf("worker scratch still has active processes: %s", scratchDir))
			continue
		}
		if err := h.removeScratchRootDir(ctx, group, filepath.Base(scratchDir), scratchDir, request, attempts); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (h *Host) removeScratchRootDir(ctx context.Context, group, rel, scratchDir string, request Request, attempts *RemovalTotal) (returnErr error) {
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
		if checks >= MaxAttemptRetentionScans {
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
	if err := CleanupScratchVolumes(ctx, groupRoot, rel, scratchDir, h.CleanupScratchVolumes); err != nil {
		return fmt.Errorf("detach scratch volumes %s: %w", scratchDir, err)
	}
	return RemovePath(groupRoot, rel, attempts)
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
