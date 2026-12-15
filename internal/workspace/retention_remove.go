package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

// Completed work is published to the Hub before its item reaches a terminal
// state, so an expired workspace is removed without a local copy.
func (l *LocalGit) removeExpiredWorkspace(ctx context.Context, root *os.Root, sourceCommonDir string, record cleanupOwnershipRecord, request RetentionRequest, scratchBudget *int, total, attempts, ownership *RemovalTotal) (bool, bool, bool, error) {
	release, ok := l.uses.TryCleanup(record.Path)
	if !ok {
		return false, false, false, nil
	}
	defer release()
	return l.removeExpiredWorkspaceLocked(ctx, root, sourceCommonDir, record.Path, &record, request, scratchBudget, total, attempts, ownership)
}

func (l *LocalGit) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, sourceCommonDir, fullPath string, record *cleanupOwnershipRecord, request RetentionRequest, scratchBudget *int, total, attempts, ownership *RemovalTotal) (bool, bool, bool, error) {
	if record == nil {
		return false, false, false, fmt.Errorf("retire owned worktree %s: missing ownership record", fullPath)
	}
	if !takeCleanupSlot(ctx) {
		return false, false, false, nil
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return false, false, false, err
	}
	_, statErr := root.Lstat(relativePath)
	if errors.Is(statErr, fs.ErrNotExist) {
		if record.WorktreeGitDir != "" {
			if err := l.retireMissingCheckoutRegistration(ctx, sourceCommonDir, *record); err != nil {
				return false, false, false, err
			}
		}
	} else if statErr != nil {
		return false, false, false, statErr
	} else {
		if record.WorktreeGitDir == "" {
			return false, false, false, fmt.Errorf("retire owned worktree %s: %w: ownership record missing worktree registration identity", fullPath, ErrWorkspacePreserved)
		}
		pending, budgetExhausted, err := l.removeRecordedWorktreeCheckout(ctx, root, relativePath, fullPath, sourceCommonDir, *record, request, scratchBudget, total, attempts)
		if err != nil {
			return false, false, budgetExhausted, err
		}
		if pending {
			return false, true, budgetExhausted, nil
		}
	}
	jobTmpPending, jobTmpBudget, jobTmpErr := l.removeOwnedWorkspaceJobTmp(ctx, fullPath, request, attempts, scratchBudget)
	if jobTmpErr != nil {
		return false, false, jobTmpBudget, jobTmpErr
	}
	if jobTmpPending {
		return false, true, jobTmpBudget, nil
	}
	l.uses.SetSetupFailed(fullPath, false)
	return true, false, false, errors.Join(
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

func (l *LocalGit) cleanupOwnedCheckoutScratch(
	ctx context.Context,
	root *os.Root,
	relativePath, fullPath string,
	request RetentionRequest,
	scratchBudget *int,
	attempts *RemovalTotal,
	protectedChildren map[string]struct{},
) (bool, bool, error) {
	legacyRel := filepath.Join(relativePath, filepath.FromSlash(workerScratchRelativePath))
	if dirErr := retentionDirectory(root, legacyRel); dirErr == nil {
		legacyFull := filepath.Join(fullPath, filepath.FromSlash(workerScratchRelativePath))
		legacyPending, legacyBudget, legacyErr := l.removeOwnedWorkspaceScratchRootWithState(ctx, root, legacyRel, legacyFull, request, attempts, scratchBudget, protectedChildren)
		if legacyErr != nil {
			return false, legacyBudget, legacyErr
		}
		if legacyPending {
			return true, legacyBudget, nil
		}
	} else if !errors.Is(dirErr, fs.ErrNotExist) {
		return false, false, dirErr
	}
	if err := cleanupRetentionScratchVolumes(ctx, root, relativePath, fullPath); err != nil {
		return false, false, err
	}
	return false, false, nil
}

func (l *LocalGit) removeRecordedWorktreeCheckout(
	ctx context.Context,
	root *os.Root,
	relativePath, fullPath, sourceCommonDir string,
	record cleanupOwnershipRecord,
	request RetentionRequest,
	scratchBudget *int,
	total, attempts *RemovalTotal,
) (pendingOut, budgetOut bool, returnErr error) {
	cleanFullPath := filepath.Clean(fullPath)
	if filepath.Clean(record.Path) != cleanFullPath {
		return false, false, fmt.Errorf("retire owned worktree %s: ownership path mismatch", cleanFullPath)
	}
	if sourceCommonDir == "" {
		var err error
		sourceCommonDir, err = gitCommonDir(ctx, l.sourceRoot)
		if err != nil {
			return false, false, fmt.Errorf("retire owned worktree %s: resolve source common dir: %w", cleanFullPath, err)
		}
	}
	if filepath.Clean(record.SourceCommonDir) != sourceCommonDir || !validWorktreeGitDirPath(sourceCommonDir, record.WorktreeGitDir) || !validWorktreeIdentity(record.WorktreeIdentity) {
		return false, false, fmt.Errorf("retire owned worktree %s: ownership registration mismatch", cleanFullPath)
	}
	wsInfo, err := root.Lstat(relativePath)
	if err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: inspect checkout: %w", cleanFullPath, err)
	}
	if !wsInfo.IsDir() {
		return false, false, fmt.Errorf("retire owned worktree %s: checkout is not a directory", cleanFullPath)
	}
	if _, err := verifyCheckoutIdentityForRetention(root, relativePath, cleanFullPath, wsInfo, record); err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanFullPath, record.WorktreeIdentity)
	if err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	if !regExists {
		return false, false, fmt.Errorf("retire owned worktree %s: worktree registration missing", cleanFullPath)
	}
	refCommit, treeEntries, err := l.verifyOwnedWorktreePublished(ctx, root, relativePath, cleanFullPath, sourceCommonDir, record, record.CleanupStarted)
	if err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	protectedScratch := trackedScratchChildrenFromTree(treeEntries)
	pending, budgetExhausted, err := l.cleanupOwnedCheckoutScratch(ctx, root, relativePath, cleanFullPath, request, scratchBudget, attempts, protectedScratch)
	if err != nil || pending {
		return pending, budgetExhausted, err
	}
	if err := l.uses.Stop(ctx, cleanFullPath); err != nil {
		return false, false, err
	}
	size, err := retentionBytesWritable(root, relativePath)
	if err != nil {
		return false, false, err
	}
	if !record.CleanupStarted {
		record.CleanupStarted = true
		if err := l.writeOwnershipRecord(record); err != nil {
			return false, false, fmt.Errorf("retire owned worktree %s: mark cleanup started: %w", cleanFullPath, err)
		}
	}
	if l.beforeRetentionGitRemove != nil {
		l.beforeRetentionGitRemove(cleanFullPath)
	}
	release, lockErr := l.acquireSourceOperation(ctx)
	if lockErr != nil {
		return false, false, lockErr
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	regExists, err = verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanFullPath, record.WorktreeIdentity)
	if err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	if !regExists {
		return false, false, fmt.Errorf("retire owned worktree %s: %w: worktree registration missing", cleanFullPath, ErrWorkspacePreserved)
	}
	currentInfo, statErr := root.Lstat(relativePath)
	if statErr != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: inspect checkout: %w", cleanFullPath, statErr)
	}
	if !os.SameFile(wsInfo, currentInfo) {
		return false, false, fmt.Errorf("retire owned worktree %s: %w: checkout directory was replaced", cleanFullPath, ErrWorkspacePreserved)
	}
	gitFileExists, err := verifyCheckoutIdentityForRetention(root, relativePath, cleanFullPath, currentInfo, record)
	if err != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, err)
	}
	if !gitFileExists {
		releaseOnce()
		return false, false, l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, wsInfo, refCommit, size, nil, total)
	}
	unpinCheckout, pinErr := pinCheckoutDirForGitRemove(root, relativePath, wsInfo)
	if pinErr != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, pinErr)
	}
	defer func() {
		returnErr = errors.Join(returnErr, unpinCheckout())
	}()
	_, initialGitErr := l.runGit(ctx, "worktree", "remove", "--force", cleanFullPath)
	releaseOnce()
	if initialGitErr != nil {
		l.logger.Warn("git worktree remove failed during retention", "path", cleanFullPath, "error", initialGitErr)
		if l.afterRetentionGitRemoveFailure != nil {
			l.afterRetentionGitRemoveFailure(cleanFullPath)
		}
		return false, false, l.retireOwnedWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, wsInfo, refCommit, size, initialGitErr, total)
	}
	var reclaimedBytes int64
	checkoutMissing := false
	beforeBytes := total.Bytes
	removed, removeErr := l.removeVerifiedRetentionDirPath(root, relativePath, wsInfo, total)
	if removeErr != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, removeErr)
	}
	if removed {
		reclaimedBytes = total.Bytes - beforeBytes
	} else {
		checkoutMissing = true
		reclaimedBytes = size
	}
	regExists, regErr := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, cleanFullPath, record.WorktreeIdentity)
	if regErr != nil {
		return false, false, fmt.Errorf("retire owned worktree %s: %w", cleanFullPath, regErr)
	}
	if regExists {
		if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record); err != nil {
			return false, false, err
		}
	}
	if checkoutMissing {
		total.Count++
		total.Bytes += size
	}
	if regExists {
		l.logger.Info(
			"retired owned worktree after git removal failure",
			"path", cleanFullPath,
			"worktree_git_dir", record.WorktreeGitDir,
			"bytes", reclaimedBytes,
			"registration_removed", true,
		)
	}
	return false, false, nil
}

func verifyCheckoutIdentityForRetention(root *os.Root, relativePath, fullPath string, wsInfo fs.FileInfo, record cleanupOwnershipRecord) (bool, error) {
	if record.CheckoutIdentity != "" {
		currentID, err := checkoutDirIdentityFromRoot(root, relativePath, wsInfo)
		if err != nil {
			return false, fmt.Errorf("%w: inspect checkout identity: %w", ErrWorkspacePreserved, err)
		}
		if currentID != record.CheckoutIdentity {
			return false, fmt.Errorf("%w: checkout directory identity mismatch", ErrWorkspacePreserved)
		}
	}
	gitFileExists, err := verifyCheckoutGitFile(root, relativePath, fullPath, record.WorktreeGitDir)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrWorkspacePreserved, err)
	}
	if !gitFileExists {
		if record.CleanupStarted && record.CheckoutIdentity != "" {
			return false, nil
		}
		return false, fmt.Errorf("%w: checkout missing verified .git identity", ErrWorkspacePreserved)
	}
	return true, nil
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
	regExists, err := verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir, record)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, err)
	}
	if !regExists {
		return nil
	}
	if !record.RegistrationCleanupStarted || record.RegistrationIdentity == "" {
		if _, err := l.verifyOwnedWorktreeIndexPublished(ctx, sourceCommonDir, record); err != nil {
			return fmt.Errorf("retire owned worktree %s: %w", fullPath, err)
		}
	}
	if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record); err != nil {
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

func (l *LocalGit) retireOwnedWorktreeAfterGitFailure(ctx context.Context, root *os.Root, relativePath, sourceCommonDir string, record cleanupOwnershipRecord, originalInfo fs.FileInfo, refCommit string, preRemoveSize int64, gitErr error, total *RemovalTotal) (returnErr error) {
	fullPath := filepath.Clean(filepath.Join(l.root, relativePath))
	dirRoot, dirInfo, openErr := openVerifiedRetentionDir(root, relativePath, originalInfo)
	checkoutMissing := errors.Is(openErr, fs.ErrNotExist)
	if openErr != nil && !checkoutMissing {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, openErr))
	}
	var closeDir func() error
	if !checkoutMissing {
		dirClosed := false
		closeDir = func() error {
			if dirClosed {
				return nil
			}
			dirClosed = true
			return dirRoot.Close()
		}
		defer func() {
			returnErr = errors.Join(returnErr, closeDir())
		}()
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
	}
	var reclaimedBytes int64
	if checkoutMissing {
		if regExists {
			if _, err := l.verifyOwnedWorktreeIndexPublished(ctx, sourceCommonDir, record); err != nil {
				return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		}
		total.Count++
		total.Bytes += preRemoveSize
		reclaimedBytes = preRemoveSize
	} else {
		if _, err := verifyCheckoutGitFile(dirRoot, ".", fullPath, record.WorktreeGitDir); err != nil {
			return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
		}
		if regExists {
			if _, _, err := l.verifyOwnedWorktreePublished(ctx, dirRoot, ".", fullPath, sourceCommonDir, record, true); err != nil {
				return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		} else {
			if err := l.verifyOwnedWorktreeFilesMatchPublishedCommit(ctx, dirRoot, ".", fullPath, sourceCommonDir, refCommit, true); err != nil {
				return fmt.Errorf("retire owned worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		}
		if l.beforeRetentionFallbackRemove != nil {
			l.beforeRetentionFallbackRemove(fullPath)
		}
		beforeBytes := total.Bytes
		if err := l.removeVerifiedRetentionDir(root, relativePath, dirRoot, dirInfo, closeDir, total); err != nil {
			return errors.Join(gitErr, err)
		}
		reclaimedBytes = total.Bytes - beforeBytes
	}
	if regExists {
		if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record); err != nil {
			return errors.Join(gitErr, err)
		}
	}
	l.logger.Info(
		"retired owned worktree after git removal failure",
		"path", fullPath,
		"worktree_git_dir", record.WorktreeGitDir,
		"bytes", reclaimedBytes,
		"registration_removed", true,
	)
	return nil
}

type fallbackTreeEntry struct {
	mode    string
	objType string
	sha     string
	size    int64
}

func (l *LocalGit) verifyOwnedWorktreeIndexPublished(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) (map[string]fallbackTreeEntry, error) {
	if err := l.verifyOwnedWorktreeHeadPublished(ctx, sourceCommonDir, record); err != nil {
		return nil, err
	}
	refCommit, err := l.verifiedPublishedCommitForFallback(ctx, record)
	if err != nil {
		return nil, err
	}
	treeOutput, err := l.runGit(ctx, "ls-tree", "-r", "-l", "-z", refCommit)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect published tree %s: %w", ErrWorkspacePreserved, refCommit, err)
	}
	treeEntries, err := parseGitTreeEntries(treeOutput)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkspacePreserved, err)
	}
	if err := l.verifyWorktreeIndexMatchesPublishedTree(ctx, sourceCommonDir, record.WorktreeGitDir, treeEntries); err != nil {
		return nil, err
	}
	return treeEntries, nil
}

func (l *LocalGit) verifyOwnedWorktreeHeadPublished(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) (returnErr error) {
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if err != nil {
		return fmt.Errorf("%w: open worktrees admin dir for HEAD: %w", ErrWorkspacePreserved, err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	adminName := filepath.Base(filepath.Clean(record.WorktreeGitDir))
	headRel := filepath.Join(adminName, "HEAD")
	info, err := adminRoot.Lstat(headRel)
	if errors.Is(err, fs.ErrNotExist) {
		return l.verifyOwnedWorktreeHeadReflogPublished(ctx, adminRoot, adminName, record)
	}
	if err != nil {
		return fmt.Errorf("%w: inspect worktree HEAD: %w", ErrWorkspacePreserved, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: worktree HEAD is not a regular file", ErrWorkspacePreserved)
	}
	data, err := adminRoot.ReadFile(headRel)
	if err != nil {
		return fmt.Errorf("%w: read worktree HEAD: %w", ErrWorkspacePreserved, err)
	}
	rawHead := strings.TrimSpace(string(data))
	if rawHead == "" {
		return l.verifyOwnedWorktreeHeadReflogPublished(ctx, adminRoot, adminName, record)
	}
	if strings.HasPrefix(rawHead, "ref:") {
		return nil
	}
	return l.verifyOwnedWorktreeCommitPublished(ctx, rawHead, "detached worktree HEAD", record)
}

func (l *LocalGit) verifyOwnedWorktreeHeadReflogPublished(ctx context.Context, adminRoot *os.Root, adminName string, record cleanupOwnershipRecord) error {
	logsDirRel := filepath.Join(adminName, "logs")
	logsDirInfo, err := adminRoot.Lstat(logsDirRel)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: worktree HEAD reflog dir missing", ErrWorkspacePreserved)
	}
	if err != nil {
		return fmt.Errorf("%w: inspect worktree HEAD reflog dir: %w", ErrWorkspacePreserved, err)
	}
	if !logsDirInfo.IsDir() {
		return fmt.Errorf("%w: worktree HEAD reflog dir is not a directory", ErrWorkspacePreserved)
	}
	logRel := filepath.Join(logsDirRel, "HEAD")
	logInfo, err := adminRoot.Lstat(logRel)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: worktree HEAD reflog missing", ErrWorkspacePreserved)
	}
	if err != nil {
		return fmt.Errorf("%w: inspect worktree HEAD reflog: %w", ErrWorkspacePreserved, err)
	}
	if !logInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: worktree HEAD reflog is not a regular file", ErrWorkspacePreserved)
	}
	data, err := adminRoot.ReadFile(logRel)
	if err != nil {
		return fmt.Errorf("%w: read worktree HEAD reflog: %w", ErrWorkspacePreserved, err)
	}
	lastLine := lastNonEmptyReflogLine(string(data))
	if lastLine == "" {
		return fmt.Errorf("%w: worktree HEAD reflog is empty", ErrWorkspacePreserved)
	}
	fields := strings.Fields(lastLine)
	if len(fields) < 2 {
		return fmt.Errorf("%w: malformed worktree HEAD reflog entry", ErrWorkspacePreserved)
	}
	return l.verifyOwnedWorktreeCommitPublished(ctx, fields[1], "worktree HEAD reflog tip", record)
}

func lastNonEmptyReflogLine(content string) string {
	trimmed := strings.TrimRight(content, "\r\n")
	for trimmed != "" {
		idx := strings.LastIndexByte(trimmed, '\n')
		line := strings.TrimSpace(trimmed[idx+1:])
		if line != "" {
			return line
		}
		if idx < 0 {
			break
		}
		trimmed = strings.TrimRight(trimmed[:idx], "\r\n")
	}
	return ""
}

func (l *LocalGit) verifyOwnedWorktreeCommitPublished(ctx context.Context, revision, label string, record cleanupOwnershipRecord) error {
	shaOut, err := l.runGit(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return fmt.Errorf("%w: resolve %s: %w", ErrWorkspacePreserved, label, err)
	}
	commitSHA := strings.TrimSpace(shaOut)
	if record.WorkspaceSession {
		return checkRevisionReachableFromRefs(ctx, l.sourceRoot, commitSHA, record.Path)
	}
	count, err := retainedGitCommitCount(ctx, l.sourceRoot, commitSHA, record.Branch)
	if err != nil {
		return fmt.Errorf("%w: inspect %s %s: %w", ErrWorkspacePreserved, label, commitSHA, err)
	}
	if count != 0 {
		return fmt.Errorf("%w: %s %s contains commits absent from remote refs", ErrWorkspacePreserved, label, commitSHA)
	}
	return nil
}

func (l *LocalGit) verifyOwnedWorktreePublished(ctx context.Context, root *os.Root, relativePath, checkoutPath, sourceCommonDir string, record cleanupOwnershipRecord, allowMissing bool) (string, map[string]fallbackTreeEntry, error) {
	if err := l.verifyOwnedWorktreeHeadPublished(ctx, sourceCommonDir, record); err != nil {
		return "", nil, err
	}
	refCommit, err := l.verifiedPublishedCommitForFallback(ctx, record)
	if err != nil {
		return "", nil, err
	}
	treeEntries, err := l.verifyOwnedWorktreeMatchesPublishedCommit(ctx, root, relativePath, checkoutPath, sourceCommonDir, record.WorktreeGitDir, refCommit, allowMissing)
	if err != nil {
		return "", nil, err
	}
	return refCommit, treeEntries, nil
}

func (l *LocalGit) verifyOwnedLandingWorktreePublished(ctx context.Context, root *os.Root, relativePath, checkoutPath, sourceCommonDir string, record cleanupOwnershipRecord, allowMissing bool) (string, map[string]fallbackTreeEntry, error) {
	refCommit, err := l.resolveOwnedLandingWorktreePublishedCommit(ctx, sourceCommonDir, record)
	if err != nil {
		return "", nil, err
	}
	treeEntries, err := l.verifyOwnedWorktreeMatchesPublishedCommit(ctx, root, relativePath, checkoutPath, sourceCommonDir, record.WorktreeGitDir, refCommit, allowMissing)
	if err != nil {
		return "", nil, err
	}
	return refCommit, treeEntries, nil
}

func (l *LocalGit) verifyOwnedLandingWorktreeIndexPublished(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) error {
	refCommit, err := l.resolveOwnedLandingWorktreePublishedCommit(ctx, sourceCommonDir, record)
	if err != nil {
		return err
	}
	_, err = l.verifyOwnedWorktreeIndexForCommit(ctx, sourceCommonDir, record.WorktreeGitDir, refCommit)
	return err
}

func (l *LocalGit) resolveOwnedLandingWorktreePublishedCommit(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) (commitSHA string, returnErr error) {
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if err != nil {
		return "", fmt.Errorf("%w: open worktrees admin dir for landing HEAD: %w", ErrWorkspacePreserved, err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	adminName := filepath.Base(filepath.Clean(record.WorktreeGitDir))
	headRel := filepath.Join(adminName, "HEAD")
	info, err := adminRoot.Lstat(headRel)
	if errors.Is(err, fs.ErrNotExist) {
		return l.resolveOwnedLandingWorktreeReflogCommit(ctx, adminRoot, adminName, record)
	}
	if err != nil {
		return "", fmt.Errorf("%w: inspect landing worktree HEAD: %w", ErrWorkspacePreserved, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: landing worktree HEAD is not a regular file", ErrWorkspacePreserved)
	}
	data, err := adminRoot.ReadFile(headRel)
	if err != nil {
		return "", fmt.Errorf("%w: read landing worktree HEAD: %w", ErrWorkspacePreserved, err)
	}
	rawHead := strings.TrimSpace(string(data))
	if rawHead == "" {
		return l.resolveOwnedLandingWorktreeReflogCommit(ctx, adminRoot, adminName, record)
	}
	if refName, ok := strings.CutPrefix(rawHead, "ref:"); ok {
		refName = strings.TrimSpace(refName)
		if refName == "" {
			return "", fmt.Errorf("%w: malformed landing worktree HEAD ref", ErrWorkspacePreserved)
		}
		shaOut, err := l.runGit(ctx, "rev-parse", "--verify", refName+"^{commit}")
		if err != nil {
			return "", fmt.Errorf("%w: resolve landing worktree ref %s: %w", ErrWorkspacePreserved, refName, err)
		}
		commitSHA := strings.TrimSpace(shaOut)
		if landingRefMatchesReviewedHead(record.Path, refName, commitSHA) {
			return commitSHA, nil
		}
		output, err := l.runGit(ctx, "rev-list", "--count", "--single-worktree", refName, "--not", "--exclude="+refName, "--all")
		if err != nil {
			return "", fmt.Errorf("%w: inspect landing worktree ref %s: %w", ErrWorkspacePreserved, refName, err)
		}
		if strings.TrimSpace(output) != "0" {
			return "", fmt.Errorf("%w: landing worktree ref %s contains commits held by no other ref", ErrWorkspacePreserved, refName)
		}
		return commitSHA, nil
	}
	return l.verifyLandingDetachedCommitPublished(ctx, rawHead, "landing worktree HEAD", record)
}

func (l *LocalGit) resolveOwnedLandingWorktreeReflogCommit(ctx context.Context, adminRoot *os.Root, adminName string, record cleanupOwnershipRecord) (string, error) {
	logRel := filepath.Join(adminName, "logs", "HEAD")
	logInfo, err := adminRoot.Lstat(logRel)
	if err != nil {
		return "", fmt.Errorf("%w: inspect landing worktree HEAD reflog: %w", ErrWorkspacePreserved, err)
	}
	if !logInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: landing worktree HEAD reflog is not a regular file", ErrWorkspacePreserved)
	}
	data, err := adminRoot.ReadFile(logRel)
	if err != nil {
		return "", fmt.Errorf("%w: read landing worktree HEAD reflog: %w", ErrWorkspacePreserved, err)
	}
	lastLine := lastNonEmptyReflogLine(string(data))
	if lastLine == "" {
		return "", fmt.Errorf("%w: landing worktree HEAD reflog is empty", ErrWorkspacePreserved)
	}
	fields := strings.Fields(lastLine)
	if len(fields) < 2 {
		return "", fmt.Errorf("%w: malformed landing worktree HEAD reflog entry", ErrWorkspacePreserved)
	}
	return l.verifyLandingDetachedCommitPublished(ctx, fields[1], "landing worktree HEAD reflog tip", record)
}

func (l *LocalGit) verifyLandingDetachedCommitPublished(ctx context.Context, revision, label string, record cleanupOwnershipRecord) (string, error) {
	shaOut, err := l.runGit(ctx, "rev-parse", "--verify", revision+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %w", ErrWorkspacePreserved, label, err)
	}
	commitSHA := strings.TrimSpace(shaOut)
	if err := checkRevisionReachableFromRefs(ctx, l.sourceRoot, commitSHA, record.Path); err != nil {
		return "", err
	}
	return commitSHA, nil
}

func (l *LocalGit) verifyOwnedWorktreeIndexForCommit(ctx context.Context, sourceCommonDir, worktreeGitDir, refCommit string) (map[string]fallbackTreeEntry, error) {
	treeOutput, err := l.runGit(ctx, "ls-tree", "-r", "-l", "-z", refCommit)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect published tree %s: %w", ErrWorkspacePreserved, refCommit, err)
	}
	treeEntries, err := parseGitTreeEntries(treeOutput)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWorkspacePreserved, err)
	}
	if err := l.verifyWorktreeIndexMatchesPublishedTree(ctx, sourceCommonDir, worktreeGitDir, treeEntries); err != nil {
		return nil, err
	}
	return treeEntries, nil
}

func (l *LocalGit) verifyOwnedWorktreeMatchesPublishedCommit(ctx context.Context, root *os.Root, relativePath, checkoutPath, sourceCommonDir, worktreeGitDir, refCommit string, allowMissing bool) (map[string]fallbackTreeEntry, error) {
	treeEntries, err := l.verifyOwnedWorktreeIndexForCommit(ctx, sourceCommonDir, worktreeGitDir, refCommit)
	if err != nil {
		return nil, err
	}
	if err := l.verifyOwnedWorktreeFilesAgainstTree(ctx, root, relativePath, checkoutPath, sourceCommonDir, treeEntries, allowMissing); err != nil {
		return nil, err
	}
	return treeEntries, nil
}

func (l *LocalGit) verifyOwnedWorktreeFilesMatchPublishedCommit(ctx context.Context, root *os.Root, relativePath, checkoutPath, sourceCommonDir, refCommit string, allowMissing bool) error {
	treeOutput, err := l.runGit(ctx, "ls-tree", "-r", "-l", "-z", refCommit)
	if err != nil {
		return fmt.Errorf("%w: inspect published tree %s: %w", ErrWorkspacePreserved, refCommit, err)
	}
	treeEntries, err := parseGitTreeEntries(treeOutput)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWorkspacePreserved, err)
	}
	return l.verifyOwnedWorktreeFilesAgainstTree(ctx, root, relativePath, checkoutPath, sourceCommonDir, treeEntries, allowMissing)
}

func (l *LocalGit) verifyOwnedWorktreeFilesAgainstTree(ctx context.Context, root *os.Root, relativePath, checkoutPath, sourceCommonDir string, treeEntries map[string]fallbackTreeEntry, allowMissing bool) (returnErr error) {
	checkoutPath = filepath.Clean(checkoutPath)
	verifier, err := newGitBatchHashVerifier(ctx, sourceCommonDir, checkoutPath)
	if err != nil {
		return fmt.Errorf("%w: start git blob verifier: %w", ErrWorkspacePreserved, err)
	}
	defer func() {
		if closeErr := verifier.close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
	seenFiles := make(map[string]struct{}, len(treeEntries))
	rootSlash := filepath.ToSlash(relativePath)
	if err := fs.WalkDir(root.FS(), rootSlash, func(walkPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		var rel string
		if rootSlash == "." {
			if walkPath == "." {
				return nil
			}
			rel = walkPath
		} else {
			rel = strings.TrimPrefix(strings.TrimPrefix(walkPath, rootSlash), "/")
		}
		if rel == "" || rel == ".git" {
			return nil
		}
		if d.IsDir() && d.Type()&fs.ModeSymlink == 0 {
			if expected, ok := treeEntries[rel]; ok {
				if err := verifyOwnedWorktreeTrackedEntry(ctx, root, walkPath, rel, sourceCommonDir, checkoutPath, expected, fs.ModeDir, verifier); err != nil {
					return err
				}
				seenFiles[rel] = struct{}{}
				return fs.SkipDir
			}
			if isDisposableRuntimeDir(rel) {
				return fs.SkipDir
			}
			return nil
		}
		expected, ok := treeEntries[rel]
		if !ok {
			return fmt.Errorf("%w: checkout contains unpublished file %s", ErrWorkspacePreserved, rel)
		}
		if err := verifyOwnedWorktreeTrackedEntry(ctx, root, walkPath, rel, sourceCommonDir, checkoutPath, expected, d.Type(), verifier); err != nil {
			return err
		}
		seenFiles[rel] = struct{}{}
		return nil
	}); err != nil {
		return err
	}
	for rel, expected := range treeEntries {
		if !isDisposableRuntimePath(rel) {
			continue
		}
		if err := verifyOwnedWorktreeDisposableTrackedEntry(ctx, root, relativePath, rel, sourceCommonDir, checkoutPath, expected, allowMissing, verifier, seenFiles); err != nil {
			return err
		}
	}
	if !allowMissing {
		for rel := range treeEntries {
			if _, ok := seenFiles[rel]; !ok {
				return fmt.Errorf("%w: checkout is missing published file %s", ErrWorkspacePreserved, rel)
			}
		}
	}
	return nil
}

func landingRefMatchesReviewedHead(path, refName, commitSHA string) bool {
	if !isLandingWorkspacePath(path) || len(commitSHA) != 40 {
		return false
	}
	clean := filepath.Clean(path)
	key := filepath.Base(clean)
	headSHA := filepath.Base(filepath.Dir(clean))
	if key == "" || headSHA != commitSHA {
		return false
	}
	return refName == "refs/heads/"+autoBranchPrefix+"landing/"+strings.ToLower(key)+"/"+headSHA
}

func verifyOwnedWorktreeDisposableTrackedEntry(
	ctx context.Context,
	root *os.Root,
	relativePath, rel, sourceCommonDir, checkoutPath string,
	expected fallbackTreeEntry,
	allowMissing bool,
	verifier *gitBatchHashVerifier,
	seenFiles map[string]struct{},
) error {
	dir := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rel)))
	if dir != "." && dir != "" {
		parentRel := filepath.Join(relativePath, filepath.FromSlash(dir))
		if err := retentionDirectory(root, parentRel); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				if allowMissing {
					return nil
				}
				return fmt.Errorf("%w: checkout is missing published file %s", ErrWorkspacePreserved, rel)
			}
			return fmt.Errorf("%w: inspect checkout parent for %s: %w", ErrWorkspacePreserved, rel, err)
		}
	}
	localPath := filepath.Join(relativePath, filepath.FromSlash(rel))
	info, err := root.Lstat(localPath)
	if errors.Is(err, fs.ErrNotExist) {
		if allowMissing {
			return nil
		}
		return fmt.Errorf("%w: checkout is missing published file %s", ErrWorkspacePreserved, rel)
	}
	if err != nil {
		return fmt.Errorf("%w: inspect checkout file %s: %w", ErrWorkspacePreserved, rel, err)
	}
	walkPath := filepath.ToSlash(localPath)
	if err := verifyOwnedWorktreeTrackedEntry(ctx, root, walkPath, rel, sourceCommonDir, checkoutPath, expected, info.Mode(), verifier); err != nil {
		return err
	}
	seenFiles[rel] = struct{}{}
	return nil
}

func verifyOwnedWorktreeTrackedEntry(
	ctx context.Context,
	root *os.Root,
	walkPath, rel, sourceCommonDir, checkoutPath string,
	expected fallbackTreeEntry,
	mode fs.FileMode,
	verifier *gitBatchHashVerifier,
) error {
	if mode.IsDir() {
		if expected.mode == "160000" && expected.objType == "commit" {
			subEntries, err := fs.ReadDir(root.FS(), walkPath)
			if err != nil {
				return fmt.Errorf("%w: inspect submodule directory %s: %w", ErrWorkspacePreserved, rel, err)
			}
			if len(subEntries) > 0 {
				return fmt.Errorf("%w: checkout contains initialized or non-empty submodule %s", ErrWorkspacePreserved, rel)
			}
			return nil
		}
		return fmt.Errorf("%w: checkout entry %s does not match published file type", ErrWorkspacePreserved, rel)
	}
	if expected.objType != "blob" {
		return fmt.Errorf("%w: checkout entry %s has non-blob git object %s", ErrWorkspacePreserved, rel, expected.objType)
	}
	localPath := filepath.FromSlash(walkPath)
	if mode&fs.ModeSymlink != 0 {
		if expected.mode != "120000" {
			return fmt.Errorf("%w: checkout symlink %s does not match published tree", ErrWorkspacePreserved, rel)
		}
		target, err := root.Readlink(localPath)
		if err != nil {
			return fmt.Errorf("%w: read symlink %s: %w", ErrWorkspacePreserved, rel, err)
		}
		if int64(len(target)) != expected.size {
			return fmt.Errorf("%w: checkout symlink %s has unpublished target", ErrWorkspacePreserved, rel)
		}
		if err := verifySymlinkTargetBlob(ctx, sourceCommonDir, target, expected.sha); err != nil {
			return fmt.Errorf("%w: checkout symlink %s has unpublished target: %w", ErrWorkspacePreserved, rel, err)
		}
		return nil
	}
	if !mode.IsRegular() || (expected.mode != "100644" && expected.mode != "100755") {
		return fmt.Errorf("%w: checkout entry %s does not match published file type", ErrWorkspacePreserved, rel)
	}
	if err := verifyRegularFileBlob(ctx, root, localPath, rel, expected.mode, expected.sha, sourceCommonDir, checkoutPath, verifier); err != nil {
		return fmt.Errorf("%w: checkout file %s has unpublished modifications: %w", ErrWorkspacePreserved, rel, err)
	}
	return nil
}

func isDisposableRuntimeDir(rel string) bool {
	for _, exclude := range gitexec.HandoffDiffExcludes {
		if rel == strings.TrimSuffix(exclude, "/") {
			return true
		}
	}
	return false
}

func isDisposableRuntimePath(rel string) bool {
	for _, exclude := range gitexec.HandoffDiffExcludes {
		if strings.HasPrefix(rel, exclude) {
			return true
		}
	}
	return false
}

func (l *LocalGit) verifyWorktreeIndexMatchesPublishedTree(
	ctx context.Context,
	sourceCommonDir, worktreeGitDir string,
	treeEntries map[string]fallbackTreeEntry,
) (returnErr error) {
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if err != nil {
		return fmt.Errorf("%w: open worktrees admin dir for index: %w", ErrWorkspacePreserved, err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	adminName := filepath.Base(filepath.Clean(worktreeGitDir))
	info, err := adminRoot.Lstat(filepath.Join(adminName, "index"))
	if err != nil {
		return fmt.Errorf("%w: inspect worktree index: %w", ErrWorkspacePreserved, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: worktree index is not a regular file", ErrWorkspacePreserved)
	}
	indexPath := filepath.Join(filepath.Clean(worktreeGitDir), "index")
	output, err := gitexec.WithEnv(ctx, l.sourceRoot, []string{"GIT_INDEX_FILE=" + indexPath}, "ls-files", "--stage", "-z")
	if err != nil {
		return fmt.Errorf("%w: inspect worktree index entries: %w", ErrWorkspacePreserved, err)
	}
	seenIndex := make(map[string]struct{}, len(treeEntries))
	for _, raw := range strings.Split(output, "\x00") {
		if raw == "" {
			continue
		}
		header, relPath, ok := strings.Cut(raw, "\t")
		if !ok || relPath == "" {
			return fmt.Errorf("%w: malformed worktree index entry", ErrWorkspacePreserved)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return fmt.Errorf("%w: malformed worktree index header for %s", ErrWorkspacePreserved, relPath)
		}
		mode, sha, stage := fields[0], fields[1], fields[2]
		if stage != "0" {
			return fmt.Errorf("%w: worktree index has unmerged entry %s", ErrWorkspacePreserved, relPath)
		}
		if _, dup := seenIndex[relPath]; dup {
			return fmt.Errorf("%w: worktree index has duplicate entry %s", ErrWorkspacePreserved, relPath)
		}
		expected, ok := treeEntries[relPath]
		if !ok {
			return fmt.Errorf("%w: worktree index contains unpublished entry %s", ErrWorkspacePreserved, relPath)
		}
		if expected.objType != "blob" && (expected.objType != "commit" || expected.mode != "160000") {
			return fmt.Errorf("%w: worktree index entry %s has unsupported git object %s", ErrWorkspacePreserved, relPath, expected.objType)
		}
		if mode != expected.mode || sha != expected.sha {
			return fmt.Errorf("%w: worktree index entry %s differs from published tree", ErrWorkspacePreserved, relPath)
		}
		seenIndex[relPath] = struct{}{}
	}
	if len(seenIndex) != len(treeEntries) {
		for rel := range treeEntries {
			if _, ok := seenIndex[rel]; !ok {
				return fmt.Errorf("%w: worktree index is missing published entry %s", ErrWorkspacePreserved, rel)
			}
		}
	}
	return nil
}

func (l *LocalGit) verifiedPublishedCommitForFallback(ctx context.Context, record cleanupOwnershipRecord) (string, error) {
	if record.Branch != "" {
		ref := "refs/heads/" + record.Branch
		shaOut, err := l.runGit(ctx, "rev-parse", "--verify", ref+"^{commit}")
		if err != nil {
			return "", fmt.Errorf("%w: resolve recorded branch %s: %w", ErrWorkspacePreserved, record.Branch, err)
		}
		commitSHA := strings.TrimSpace(shaOut)
		if record.WorkspaceSession {
			output, err := l.runGit(ctx, "rev-list", "--count", "--single-worktree", ref, "--not", "--exclude="+ref, "--all")
			if err != nil {
				return "", fmt.Errorf("%w: inspect workspace session branch %s: %w", ErrWorkspacePreserved, record.Branch, err)
			}
			if strings.TrimSpace(output) != "0" {
				return "", fmt.Errorf("%w: workspace session branch %s contains commits held by no other ref", ErrWorkspacePreserved, record.Branch)
			}
			return commitSHA, nil
		}
		count, err := retainedGitCommitCount(ctx, l.sourceRoot, ref, record.Branch)
		if err != nil {
			return "", fmt.Errorf("%w: inspect published commits for branch %s: %w", ErrWorkspacePreserved, record.Branch, err)
		}
		if count != 0 {
			return "", fmt.Errorf("%w: branch %s contains commits absent from remote refs", ErrWorkspacePreserved, record.Branch)
		}
		return commitSHA, nil
	}
	if record.ReviewHeadSHA != "" {
		shaOut, err := l.runGit(ctx, "rev-parse", "--verify", record.ReviewHeadSHA+"^{commit}")
		if err != nil {
			return "", fmt.Errorf("%w: resolve recorded review head %s: %w", ErrWorkspacePreserved, record.ReviewHeadSHA, err)
		}
		commitSHA := strings.TrimSpace(shaOut)
		count, err := retainedGitCommitCount(ctx, l.sourceRoot, commitSHA, "")
		if err != nil {
			return "", fmt.Errorf("%w: inspect published review head: %w", ErrWorkspacePreserved, err)
		}
		if count != 0 {
			return "", fmt.Errorf("%w: review head contains commits absent from remote refs", ErrWorkspacePreserved)
		}
		return commitSHA, nil
	}
	return "", fmt.Errorf("%w: no recorded branch or published commit to verify checkout contents", ErrWorkspacePreserved)
}

func parseGitTreeEntries(output string) (map[string]fallbackTreeEntry, error) {
	entries := make(map[string]fallbackTreeEntry)
	for _, raw := range strings.Split(output, "\x00") {
		if raw == "" {
			continue
		}
		header, relPath, ok := strings.Cut(raw, "\t")
		if !ok || relPath == "" {
			return nil, errors.New("malformed git tree entry")
		}
		fields := strings.Fields(header)
		if len(fields) != 4 {
			return nil, fmt.Errorf("malformed git tree header for %s", relPath)
		}
		var size int64
		if fields[1] == "blob" {
			parsedSize, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil || parsedSize < 0 {
				return nil, fmt.Errorf("invalid git blob size for %s", relPath)
			}
			size = parsedSize
		}
		entries[relPath] = fallbackTreeEntry{
			mode:    fields[0],
			objType: fields[1],
			sha:     fields[2],
			size:    size,
		}
	}
	return entries, nil
}

func verifyRegularFileBlob(
	ctx context.Context,
	root *os.Root,
	localPath, relPath, expectedMode, expectedSHA, sourceCommonDir, checkoutPath string,
	verifier *gitBatchHashVerifier,
) (returnErr error) {
	file, err := root.Open(localPath)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, file.Close())
	}()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if runtime.GOOS != "windows" {
		wantExec := expectedMode == "100755"
		gotExec := info.Mode()&0o100 != 0
		if gotExec != wantExec {
			return errors.New("file executable mode differs from published tree")
		}
	}
	if strings.HasPrefix(relPath, "\"") || strings.ContainsAny(relPath, "\r\n") {
		gotSHA, err := hashGitBlobReader(ctx, sourceCommonDir, checkoutPath, relPath, file, false)
		if err != nil {
			return err
		}
		if gotSHA != expectedSHA {
			return errors.New("file content differs from published blob")
		}
		return nil
	}
	return verifier.verify(relPath, expectedSHA)
}

func verifySymlinkTargetBlob(ctx context.Context, sourceCommonDir, target, expectedSHA string) error {
	gotSHA, err := hashGitBlobReader(ctx, sourceCommonDir, "", "", strings.NewReader(target), true)
	if err != nil {
		return err
	}
	if gotSHA != expectedSHA {
		return errors.New("symlink target differs from published blob")
	}
	return nil
}

func hashGitBlobReader(ctx context.Context, sourceCommonDir, checkoutPath, relPath string, input io.Reader, noFilters bool) (string, error) {
	args := []string{"git", "--git-dir", filepath.Clean(sourceCommonDir)}
	if checkoutPath != "" {
		args = append(args, "--work-tree", checkoutPath)
	}
	args = append(args, "hash-object", "--stdin")
	if noFilters {
		args = append(args, "--no-filters")
	} else {
		args = append(args, "--path="+relPath)
	}
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = args
	if checkoutPath != "" {
		cmd.Dir = checkoutPath
	}
	cmd.Stdin = input
	cmd.WaitDelay = gitexec.WaitDelay
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

type gitBatchHashVerifier struct {
	cmd          *exec.Cmd
	cancel       context.CancelFunc
	stdin        io.WriteCloser
	stdoutCloser io.Closer
	stdout       *bufio.Reader
	aborted      bool
	closed       bool
}

func newGitBatchHashVerifier(ctx context.Context, sourceCommonDir, checkoutPath string) (*gitBatchHashVerifier, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cmdCtx, "git", "hash-object", "--stdin-paths")
	cmd.Dir = checkoutPath
	cmd.Env = append(os.Environ(), "GIT_DIR="+filepath.Clean(sourceCommonDir), "GIT_WORK_TREE="+checkoutPath)
	cmd.WaitDelay = gitexec.WaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, errors.Join(err, stdin.Close())
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, errors.Join(err, stdin.Close(), stdout.Close())
	}
	return &gitBatchHashVerifier{
		cmd:          cmd,
		cancel:       cancel,
		stdin:        stdin,
		stdoutCloser: stdout,
		stdout:       bufio.NewReader(stdout),
	}, nil
}

func (v *gitBatchHashVerifier) verify(relPath, expectedSHA string) (returnErr error) {
	defer func() {
		if returnErr != nil {
			v.aborted = true
		}
	}()
	if _, err := io.WriteString(v.stdin, relPath+"\n"); err != nil {
		return err
	}
	line, err := v.stdout.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(line) != expectedSHA {
		return errors.New("file content differs from published blob")
	}
	return nil
}

func (v *gitBatchHashVerifier) close() error {
	if v == nil || v.closed {
		return nil
	}
	v.closed = true
	defer v.cancel()
	closeErr := v.stdin.Close()
	if v.aborted {
		v.cancel()
		stdoutErr := v.stdoutCloser.Close()
		waitErr := v.cmd.Wait()
		return errors.Join(closeErr, stdoutErr, waitErr)
	}
	waitErr := v.cmd.Wait()
	return errors.Join(closeErr, waitErr)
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

var registrationDeferredEntries = []string{"HEAD", "index", "logs", "gitdir", worktreeIdentityFileName}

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

func verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir string, record cleanupOwnershipRecord) (matched bool, returnErr error) {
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
	return verifyOwnedWorktreeRegistrationInRootForCleanup(adminRoot, filepath.Base(record.WorktreeGitDir), record)
}

func verifyOwnedWorktreeRegistrationInRoot(adminRoot *os.Root, adminName, expectedWorkspacePath, expectedIdentity string) (bool, error) {
	return verifyOwnedWorktreeRegistrationInRootForCleanup(adminRoot, adminName, cleanupOwnershipRecord{
		Path:             expectedWorkspacePath,
		WorktreeIdentity: expectedIdentity,
	})
}

func verifyOwnedWorktreeRegistrationInRootForCleanup(adminRoot *os.Root, adminName string, record cleanupOwnershipRecord) (bool, error) {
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
	if record.RegistrationIdentity != "" {
		currentID, idErr := checkoutDirIdentityFromRoot(adminRoot, adminName, info)
		if idErr != nil {
			return false, fmt.Errorf("%w: inspect worktree registration identity %s: %w", ErrWorkspacePreserved, adminName, idErr)
		}
		if currentID != record.RegistrationIdentity {
			return false, fmt.Errorf("%w: worktree registration %s directory identity mismatch", ErrWorkspacePreserved, adminName)
		}
	}
	allowMissingEvidence := record.RegistrationCleanupStarted && record.RegistrationIdentity != ""
	if err := verifyWorktreeRegistrationPath(adminRoot, adminName, filepath.Clean(record.Path), allowMissingEvidence); err != nil {
		return false, err
	}
	if err := verifyWorktreeRegistrationIdentity(adminRoot, adminName, record.WorktreeIdentity, allowMissingEvidence); err != nil {
		return false, err
	}
	return true, nil
}

func verifyWorktreeRegistrationPath(adminRoot *os.Root, adminName, expectedWorkspacePath string, allowMissing bool) error {
	gitdirFile := filepath.Join(adminName, "gitdir")
	_, err := adminRoot.Lstat(gitdirFile)
	if errors.Is(err, fs.ErrNotExist) {
		if allowMissing {
			return nil
		}
		return fmt.Errorf("worktree registration %s does not match %s", adminName, expectedWorkspacePath)
	}
	if !worktreeRegistrationMatchesPath(adminRoot, adminName, expectedWorkspacePath) {
		return fmt.Errorf("worktree registration %s does not match %s", adminName, expectedWorkspacePath)
	}
	return nil
}

func verifyWorktreeRegistrationIdentity(adminRoot *os.Root, adminName, expectedIdentity string, allowMissing bool) error {
	if !validWorktreeIdentity(expectedIdentity) {
		return fmt.Errorf("worktree registration %s identity mismatch", adminName)
	}
	identityFile := filepath.Join(adminName, worktreeIdentityFileName)
	_, err := adminRoot.Lstat(identityFile)
	if errors.Is(err, fs.ErrNotExist) {
		if allowMissing {
			return nil
		}
		return fmt.Errorf("worktree registration %s identity mismatch", adminName)
	}
	if !worktreeRegistrationMatchesIdentity(adminRoot, adminName, expectedIdentity) {
		return fmt.Errorf("worktree registration %s identity mismatch", adminName)
	}
	return nil
}

func (l *LocalGit) removeOwnedWorktreeRegistration(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) (returnErr error) {
	release, err := l.acquireSourceOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return l.removeOwnedWorktreeRegistrationLocked(sourceCommonDir, record)
}

func (l *LocalGit) removeOwnedWorktreeRegistrationLocked(sourceCommonDir string, record cleanupOwnershipRecord) (returnErr error) {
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
	adminName := filepath.Base(record.WorktreeGitDir)
	exists, err := verifyOwnedWorktreeRegistrationInRootForCleanup(adminRoot, adminName, record)
	if err != nil || !exists {
		return err
	}
	regInfo, err := adminRoot.Lstat(adminName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect worktree registration %s: %w", adminName, err)
	}
	if !record.RegistrationCleanupStarted {
		record.RegistrationCleanupStarted = true
		if err := l.writeOwnershipRecord(record); err != nil {
			return fmt.Errorf("mark registration cleanup started %s: %w", adminName, err)
		}
	}
	dirRoot, dirInfo, openErr := openVerifiedRetentionDir(adminRoot, adminName, regInfo)
	if errors.Is(openErr, fs.ErrNotExist) {
		return nil
	}
	if openErr != nil {
		return fmt.Errorf("remove worktree registration %s: %w", adminName, openErr)
	}
	dirClosed := false
	closeDir := func() error {
		if dirClosed {
			return nil
		}
		dirClosed = true
		return dirRoot.Close()
	}
	defer func() {
		returnErr = errors.Join(returnErr, closeDir())
	}()
	fullRegPath := filepath.Clean(filepath.Join(adminParent, adminName))
	if err := l.removeVerifiedRetentionDirWithDeferred(adminRoot, adminName, fullRegPath, dirRoot, dirInfo, closeDir, nil, registrationDeferredEntries); err != nil {
		return fmt.Errorf("remove worktree registration %s: %w", adminName, err)
	}
	return nil
}

func (l *LocalGit) removeOwnedLandingWorktree(ctx context.Context, root *os.Root, relativePath, sourceCommonDir string, record cleanupOwnershipRecord, checkoutExists bool, request RetentionRequest, scratchBudget *int, attempts *RemovalTotal) (pendingOut, budgetOut bool, returnErr error) {
	fullPath := filepath.Clean(record.Path)
	if err := l.uses.CheckWorkspaceSetupRemoval(l.root, fullPath); err != nil {
		return false, false, err
	}
	regExists, err := verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir, record)
	if err != nil {
		return false, false, err
	}
	if !regExists {
		if !checkoutExists {
			return false, false, nil
		}
		return false, false, fmt.Errorf("landing worktree registration missing: %s", fullPath)
	}
	var wsInfo fs.FileInfo
	var refCommit string
	if !checkoutExists {
		if !record.RegistrationCleanupStarted || record.RegistrationIdentity == "" {
			if err := l.verifyOwnedLandingWorktreeIndexPublished(ctx, sourceCommonDir, record); err != nil {
				return false, false, err
			}
		}
	} else {
		wsInfo, err = root.Lstat(relativePath)
		if err != nil {
			return false, false, fmt.Errorf("inspect landing workspace %s: %w", fullPath, err)
		}
		if !wsInfo.IsDir() {
			return false, false, fmt.Errorf("landing workspace is not a directory: %s", fullPath)
		}
		if _, err := verifyCheckoutIdentityForRetention(root, relativePath, fullPath, wsInfo, record); err != nil {
			return false, false, fmt.Errorf("retire owned landing worktree %s: %w", fullPath, err)
		}
		if l.beforeLandingContentVerify != nil {
			l.beforeLandingContentVerify(fullPath)
		}
		var treeEntries map[string]fallbackTreeEntry
		refCommit, treeEntries, err = l.verifyOwnedLandingWorktreePublished(ctx, root, relativePath, fullPath, sourceCommonDir, record, record.CleanupStarted)
		if err != nil {
			return false, false, err
		}
		protectedScratch := trackedScratchChildrenFromTree(treeEntries)
		pending, budgetExhausted, err := l.cleanupOwnedCheckoutScratch(ctx, root, relativePath, fullPath, request, scratchBudget, attempts, protectedScratch)
		if err != nil || pending {
			return pending, budgetExhausted, err
		}
	}
	if err := l.uses.Stop(ctx, fullPath); err != nil {
		return false, false, err
	}
	if checkoutExists && !record.CleanupStarted {
		record.CleanupStarted = true
		if err := l.writeOwnershipRecord(record); err != nil {
			return false, false, fmt.Errorf("retire owned landing worktree %s: mark cleanup started: %w", fullPath, err)
		}
	}
	release, lockErr := l.acquireSourceOperation(ctx)
	if lockErr != nil {
		return false, false, lockErr
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	regExists, err = verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir, record)
	if err != nil {
		return false, false, err
	}
	if !regExists {
		if !checkoutExists {
			return false, false, nil
		}
		return false, false, fmt.Errorf("landing worktree registration missing: %s", fullPath)
	}
	if !checkoutExists {
		if _, statErr := root.Lstat(relativePath); statErr == nil {
			return false, false, fmt.Errorf("landing workspace reappeared before registration removal: %s", fullPath)
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return false, false, statErr
		}
		return false, false, l.removeOwnedWorktreeRegistrationLocked(sourceCommonDir, record)
	}
	currentInfo, statErr := root.Lstat(relativePath)
	if statErr != nil {
		return false, false, fmt.Errorf("inspect landing workspace %s: %w", fullPath, statErr)
	}
	if !os.SameFile(wsInfo, currentInfo) {
		return false, false, fmt.Errorf("retire owned landing worktree %s: %w: checkout directory was replaced", fullPath, ErrWorkspacePreserved)
	}
	gitFileExists, err := verifyCheckoutIdentityForRetention(root, relativePath, fullPath, currentInfo, record)
	if err != nil {
		return false, false, fmt.Errorf("retire owned landing worktree %s: %w", fullPath, err)
	}
	if !gitFileExists {
		releaseOnce()
		return false, false, l.retireOwnedLandingWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, wsInfo, refCommit, nil)
	}
	unpinCheckout, pinErr := pinCheckoutDirForGitRemove(root, relativePath, wsInfo)
	if pinErr != nil {
		return false, false, fmt.Errorf("retire owned landing worktree %s: %w", fullPath, pinErr)
	}
	defer func() {
		returnErr = errors.Join(returnErr, unpinCheckout())
	}()
	if _, gitErr := l.runGit(ctx, "worktree", "remove", "--force", fullPath); gitErr != nil {
		releaseOnce()
		l.logger.Warn("landing worktree not removed by git", "path", fullPath, "error", gitErr)
		if l.afterRetentionGitRemoveFailure != nil {
			l.afterRetentionGitRemoveFailure(fullPath)
		}
		return false, false, l.retireOwnedLandingWorktreeAfterGitFailure(ctx, root, relativePath, sourceCommonDir, record, wsInfo, refCommit, gitErr)
	}
	releaseOnce()
	if l.afterRetentionGitRemoveSuccess != nil {
		l.afterRetentionGitRemoveSuccess(fullPath)
	}
	if _, removeErr := l.removeVerifiedRetentionDirPath(root, relativePath, wsInfo, nil); removeErr != nil {
		return false, false, fmt.Errorf("retire owned landing worktree %s: %w", fullPath, removeErr)
	}
	regExists, err = verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return false, false, err
	}
	if regExists {
		return false, false, fmt.Errorf("landing worktree registration remains: %s", fullPath)
	}
	return false, false, nil
}

func (l *LocalGit) retireOwnedLandingWorktreeAfterGitFailure(
	ctx context.Context,
	root *os.Root,
	relativePath, sourceCommonDir string,
	record cleanupOwnershipRecord,
	originalInfo fs.FileInfo,
	refCommit string,
	gitErr error,
) (returnErr error) {
	fullPath := filepath.Clean(record.Path)
	dirRoot, dirInfo, openErr := openVerifiedRetentionDir(root, relativePath, originalInfo)
	checkoutMissing := errors.Is(openErr, fs.ErrNotExist)
	if openErr != nil && !checkoutMissing {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, openErr))
	}
	var closeDir func() error
	if !checkoutMissing {
		dirClosed := false
		closeDir = func() error {
			if dirClosed {
				return nil
			}
			dirClosed = true
			return dirRoot.Close()
		}
		defer func() {
			returnErr = errors.Join(returnErr, closeDir())
		}()
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, err))
	}
	if checkoutMissing {
		if regExists {
			if err := l.verifyOwnedLandingWorktreeIndexPublished(ctx, sourceCommonDir, record); err != nil {
				return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		}
	} else {
		if _, err := verifyCheckoutGitFile(dirRoot, ".", fullPath, record.WorktreeGitDir); err != nil {
			return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, ErrWorkspacePreserved, err))
		}
		if regExists {
			if _, _, err := l.verifyOwnedLandingWorktreePublished(ctx, dirRoot, ".", fullPath, sourceCommonDir, record, true); err != nil {
				return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		} else {
			if err := l.verifyOwnedWorktreeFilesMatchPublishedCommit(ctx, dirRoot, ".", fullPath, sourceCommonDir, refCommit, true); err != nil {
				return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, errors.Join(gitErr, err))
			}
		}
		if l.beforeRetentionFallbackRemove != nil {
			l.beforeRetentionFallbackRemove(fullPath)
		}
		if cleanupErr := l.removeVerifiedRetentionDir(root, relativePath, dirRoot, dirInfo, closeDir, nil); cleanupErr != nil {
			return errors.Join(gitErr, cleanupErr)
		}
	}
	if regExists {
		if _, statErr := root.Lstat(relativePath); statErr == nil {
			return fmt.Errorf("landing workspace reappeared before registration removal: %w: %s", ErrWorkspacePreserved, fullPath)
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return errors.Join(gitErr, statErr)
		}
		if regErr := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record); regErr != nil {
			return errors.Join(gitErr, regErr)
		}
	}
	regExists, err = verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return err
	}
	if regExists {
		return fmt.Errorf("landing worktree registration remains: %s", fullPath)
	}
	return nil
}

func (l *LocalGit) verifyOwnedLandingWorktreeForHost(ctx context.Context, staging string) (returnErr error) {
	fullPath, err := validateWorkspacePath(l.root, staging)
	if err != nil {
		return err
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, root.Close())
	}()
	checkoutInfo, err := root.Lstat(relativePath)
	if err != nil {
		return fmt.Errorf("inspect landing workspace %s: %w", fullPath, err)
	}
	if !checkoutInfo.IsDir() {
		return fmt.Errorf("landing workspace is not a directory: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	sourceCommonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return err
	}
	recordRel := cleanupOwnershipRecordRelativePath(fullPath)
	record, err := l.readOwnershipRecord(recordRel)
	if err != nil {
		return err
	}
	if !l.validOwnershipRecordWithSource(recordRel, record, sourceCommonDir) || record.WorktreeGitDir == "" || record.WorktreeIdentity == "" {
		return fmt.Errorf("landing workspace missing verified ownership identity: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	regExists, err := verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return err
	}
	if !regExists {
		return fmt.Errorf("landing workspace missing registration: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	gitFileExists, err := verifyCheckoutGitFile(root, relativePath, fullPath, record.WorktreeGitDir)
	if err != nil {
		return fmt.Errorf("verify landing worktree %s: %w: %w", fullPath, ErrWorkspacePreserved, err)
	}
	if !gitFileExists {
		return fmt.Errorf("landing workspace missing verified .git identity: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	return nil
}

func (l *LocalGit) removeOwnedLandingWorktreeForHost(ctx context.Context, workspacePath, staging string) (returnErr error) {
	fullPath, err := validateWorkspacePath(l.root, staging)
	if err != nil {
		return err
	}
	relativePath, err := filepath.Rel(l.root, fullPath)
	if err != nil {
		return err
	}
	if err := l.uses.CheckWorkspaceSetupRemoval(l.root, fullPath); err != nil {
		return err
	}
	if err := l.uses.Stop(ctx, fullPath); err != nil {
		return err
	}
	root, err := os.OpenRoot(l.root)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, root.Close())
	}()
	checkoutInfo, statErr := root.Lstat(relativePath)
	checkoutExists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("inspect landing workspace %s: %w", fullPath, statErr)
	}
	sourceCommonDir, err := gitCommonDir(ctx, l.sourceRoot)
	if err != nil {
		return err
	}
	recordRel := cleanupOwnershipRecordRelativePath(fullPath)
	record, recErr := l.readOwnershipRecord(recordRel)
	if errors.Is(recErr, fs.ErrNotExist) {
		if !checkoutExists {
			return nil
		}
		return fmt.Errorf("refusing to remove landing workspace without recorded ownership: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	if recErr != nil {
		return recErr
	}
	if !l.validOwnershipRecordWithSource(recordRel, record, sourceCommonDir) || record.WorktreeGitDir == "" || record.WorktreeIdentity == "" {
		if !checkoutExists {
			return l.removeOwnershipRecord(fullPath)
		}
		return fmt.Errorf("refusing to remove landing workspace without verified ownership identity: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	regExists, err := verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir, record)
	if err != nil {
		return err
	}
	if !regExists {
		if !checkoutExists {
			return l.removeOwnershipRecord(fullPath)
		}
		return fmt.Errorf("refusing to remove landing workspace with missing registration: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	if !checkoutExists {
		if l.beforeLandingContentVerify != nil {
			l.beforeLandingContentVerify(fullPath)
		}
		if !record.RegistrationCleanupStarted || record.RegistrationIdentity == "" {
			if err := l.verifyOwnedLandingWorktreeIndexPublished(ctx, sourceCommonDir, record); err != nil {
				return err
			}
		}
		release, lockErr := l.acquireSourceOperation(ctx)
		if lockErr != nil {
			return lockErr
		}
		regExists, err = verifyOwnedWorktreeRegistrationForCleanup(sourceCommonDir, record)
		if err != nil {
			release()
			return err
		}
		if regExists {
			if _, statErr := root.Lstat(relativePath); statErr == nil {
				release()
				return fmt.Errorf("landing workspace reappeared before registration removal: %w: %s", ErrWorkspacePreserved, fullPath)
			} else if !errors.Is(statErr, fs.ErrNotExist) {
				release()
				return statErr
			}
			if err := l.removeOwnedWorktreeRegistrationLocked(sourceCommonDir, record); err != nil {
				release()
				return err
			}
		}
		release()
		return l.removeOwnershipRecord(fullPath)
	}
	if !checkoutInfo.IsDir() {
		return fmt.Errorf("landing workspace is not a directory: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	if _, err := verifyCheckoutIdentityForRetention(root, relativePath, fullPath, checkoutInfo, record); err != nil {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, err)
	}
	if l.beforeLandingContentVerify != nil {
		l.beforeLandingContentVerify(fullPath)
	}
	refCommit, _, err := l.verifyOwnedLandingWorktreePublished(ctx, root, relativePath, fullPath, sourceCommonDir, record, record.CleanupStarted)
	if err != nil {
		return err
	}
	if !record.CleanupStarted {
		record.CleanupStarted = true
		if err := l.writeOwnershipRecord(record); err != nil {
			return fmt.Errorf("retire owned landing worktree %s: mark cleanup started: %w", fullPath, err)
		}
	}
	release, lockErr := l.acquireSourceOperation(ctx)
	if lockErr != nil {
		return lockErr
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	defer releaseOnce()
	regExists, err = verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return err
	}
	if !regExists {
		return fmt.Errorf("refusing to remove landing workspace with missing registration: %w: %s", ErrWorkspacePreserved, fullPath)
	}
	currentInfo, statErr := root.Lstat(relativePath)
	if statErr != nil {
		return fmt.Errorf("inspect landing workspace %s: %w", fullPath, statErr)
	}
	if !os.SameFile(checkoutInfo, currentInfo) {
		return fmt.Errorf("retire owned landing worktree %s: %w: checkout directory was replaced", fullPath, ErrWorkspacePreserved)
	}
	gitFileExists, err := verifyCheckoutIdentityForRetention(root, relativePath, fullPath, currentInfo, record)
	if err != nil {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, err)
	}
	if !gitFileExists {
		releaseOnce()
		if err := l.retireOwnedLandingWorktreeAfterGitFailure(
			ctx,
			root,
			relativePath,
			sourceCommonDir,
			record,
			checkoutInfo,
			refCommit,
			nil,
		); err != nil {
			return err
		}
		return l.removeOwnershipRecord(fullPath)
	}
	gitRoot := workspacePath
	if strings.TrimSpace(gitRoot) == "" {
		gitRoot = l.sourceRoot
	}
	unpinCheckout, pinErr := pinCheckoutDirForGitRemove(root, relativePath, checkoutInfo)
	if pinErr != nil {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, pinErr)
	}
	defer func() {
		returnErr = errors.Join(returnErr, unpinCheckout())
	}()
	if _, gitErr := gitexec.Run(ctx, gitRoot, "worktree", "remove", "--force", fullPath); gitErr != nil {
		releaseOnce()
		l.logger.Warn("landing worktree not removed by git", "path", fullPath, "error", gitErr)
		if l.afterRetentionGitRemoveFailure != nil {
			l.afterRetentionGitRemoveFailure(fullPath)
		}
		if err := l.retireOwnedLandingWorktreeAfterGitFailure(
			ctx,
			root,
			relativePath,
			sourceCommonDir,
			record,
			checkoutInfo,
			refCommit,
			gitErr,
		); err != nil {
			return err
		}
		return l.removeOwnershipRecord(fullPath)
	}
	releaseOnce()
	if l.afterRetentionGitRemoveSuccess != nil {
		l.afterRetentionGitRemoveSuccess(fullPath)
	}
	if _, removeErr := l.removeVerifiedRetentionDirPath(root, relativePath, checkoutInfo, nil); removeErr != nil {
		return fmt.Errorf("retire owned landing worktree %s: %w", fullPath, removeErr)
	}
	regExists, err = verifyOwnedWorktreeRegistration(sourceCommonDir, record.WorktreeGitDir, fullPath, record.WorktreeIdentity)
	if err != nil {
		return err
	}
	if regExists {
		if err := l.removeOwnedWorktreeRegistration(ctx, sourceCommonDir, record); err != nil {
			return err
		}
	}
	return l.removeOwnershipRecord(fullPath)
}

func (l *LocalGit) removeOwnedWorkspaceJobTmp(ctx context.Context, fullPath string, request RetentionRequest, attempts *RemovalTotal, scratchBudget *int) (bool, bool, error) {
	if attempts == nil {
		return false, false, nil
	}
	var failures []error
	pending := false
	budgetExhausted := false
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
		parentRoot, openErr := os.OpenRoot(filepath.Dir(clean))
		if errors.Is(openErr, fs.ErrNotExist) {
			continue
		}
		if openErr != nil {
			pending = true
			failures = append(failures, openErr)
			continue
		}
		rootPending, rootBudget, rootErr := l.removeOwnedWorkspaceScratchRootWithState(ctx, parentRoot, filepath.Base(clean), clean, request, attempts, scratchBudget, nil)
		closeErr := parentRoot.Close()
		if rootPending {
			pending = true
		}
		if rootBudget {
			budgetExhausted = true
		}
		if err := errors.Join(rootErr, closeErr); err != nil {
			pending = true
			failures = append(failures, err)
		}
	}
	return pending, budgetExhausted, errors.Join(failures...)
}

func (l *LocalGit) removeOwnedWorkspaceScratchRootWithState(ctx context.Context, parentRoot *os.Root, relDir, fullDir string, request RetentionRequest, attempts *RemovalTotal, scratchBudget *int, protectedChildren map[string]struct{}) (pending bool, budgetExhausted bool, returnErr error) {
	if scratchBudget != nil && *scratchBudget <= 0 {
		return true, true, nil
	}
	limit := maxScratchChildScans
	if scratchBudget != nil && *scratchBudget < limit {
		limit = *scratchBudget
	}
	pager := l.scratchBasePager(fullDir)
	entries, reused, eof, err := pager.nextPage(parentRoot, filepath.ToSlash(relDir), limit, false)
	if l.onRetentionDirPage != nil {
		l.onRetentionDirPage(fullDir, len(entries))
	}
	prevClean, prevProtected := pager.scratchState()
	if eof || err != nil {
		l.releaseScratchPager(fullDir)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if scratchBudget != nil {
		*scratchBudget = max(0, *scratchBudget-len(entries))
	}
	var failures []error
	entryPending := false
	preservedTracked := false
	for _, entry := range entries {
		entryRel := filepath.Join(relDir, entry.Name())
		entryFull := filepath.Join(fullDir, entry.Name())
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "attempt-") {
			if request.ScratchState == nil {
				entryPending = true
				continue
			}
			registered, terminal, stateErr := request.ScratchState(ctx, entryFull)
			if stateErr != nil {
				entryPending = true
				failures = append(failures, stateErr)
				continue
			}
			entryInfo, infoErr := entry.Info()
			if infoErr != nil {
				entryPending = true
				failures = append(failures, infoErr)
				continue
			}
			if !terminal && (registered || (!request.Now.IsZero() && request.Now.Before(entryInfo.ModTime().Add(time.Hour)))) {
				entryPending = true
				continue
			}
		}
		pids, scanErr := scanOwnedWorkspaceProcessIDs(ctx, entryFull, l.scanWorkspacePaths)
		if scanErr != nil {
			entryPending = true
			failures = append(failures, scanErr)
			continue
		}
		if len(pids) > 0 {
			entryPending = true
			continue
		}
		if _, protected := protectedChildren[entry.Name()]; protected {
			preservedTracked = true
			continue
		}
		if removeErr := removeRetentionPath(parentRoot, entryRel, attempts); removeErr != nil {
			entryPending = true
			failures = append(failures, removeErr)
		}
	}
	cycleClean := !entryPending && (!reused || prevClean)
	cycleProtected := preservedTracked || (reused && prevProtected)
	if !eof {
		pager.setScratchState(cycleClean, cycleProtected)
	}
	if entryPending {
		return true, false, errors.Join(failures...)
	}
	if !eof {
		if len(protectedChildren) > 0 {
			return true, true, errors.Join(failures...)
		}
		empty, emptyErr := dirEmpty(parentRoot, relDir)
		if emptyErr != nil {
			return true, false, errors.Join(append(failures, emptyErr)...)
		}
		if !empty {
			return true, true, errors.Join(failures...)
		}
		l.releaseScratchPager(fullDir)
	} else if reused {
		if cycleProtected {
			if !cycleClean {
				return true, false, errors.Join(failures...)
			}
		} else {
			empty, emptyErr := dirEmpty(parentRoot, relDir)
			if emptyErr != nil {
				return true, false, errors.Join(append(failures, emptyErr)...)
			}
			if !empty {
				return true, false, errors.Join(failures...)
			}
		}
	}
	pids, scanErr := scanOwnedWorkspaceProcessIDs(ctx, fullDir, l.scanWorkspacePaths)
	if scanErr != nil {
		return true, false, errors.Join(append(failures, scanErr)...)
	}
	if len(pids) > 0 {
		return true, false, errors.Join(failures...)
	}
	if cycleProtected {
		return false, false, errors.Join(failures...)
	}
	if removeErr := parentRoot.Remove(relDir); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
		return true, false, errors.Join(append(failures, removeErr)...)
	}
	return false, false, errors.Join(failures...)
}

func trackedScratchChildrenFromTree(treeEntries map[string]fallbackTreeEntry) map[string]struct{} {
	var protected map[string]struct{}
	prefix := workerScratchRelativePath + "/"
	for rel := range treeEntries {
		rest, ok := strings.CutPrefix(rel, prefix)
		if !ok || rest == "" {
			continue
		}
		child, _, _ := strings.Cut(rest, "/")
		if child == "" {
			continue
		}
		if protected == nil {
			protected = make(map[string]struct{})
		}
		protected[child] = struct{}{}
	}
	return protected
}

func addTrackedScratchChildrenFromNULList(protected map[string]struct{}, output string) map[string]struct{} {
	prefix := workerScratchRelativePath + "/"
	for _, raw := range strings.Split(output, "\x00") {
		if raw == "" {
			continue
		}
		rest, ok := strings.CutPrefix(raw, prefix)
		if !ok || rest == "" {
			continue
		}
		child, _, _ := strings.Cut(rest, "/")
		if child == "" {
			continue
		}
		if protected == nil {
			protected = make(map[string]struct{})
		}
		protected[child] = struct{}{}
	}
	return protected
}

func (l *LocalGit) trackedInCheckoutScratchChildren(ctx context.Context, sourceCommonDir string, record cleanupOwnershipRecord) (protected map[string]struct{}, returnErr error) {
	adminParent := filepath.Join(filepath.Clean(sourceCommonDir), "worktrees")
	adminRoot, err := os.OpenRoot(adminParent)
	if err != nil {
		return nil, fmt.Errorf("open worktrees admin dir for scratch check: %w", err)
	}
	defer func() {
		returnErr = errors.Join(returnErr, adminRoot.Close())
	}()
	adminName := filepath.Base(filepath.Clean(record.WorktreeGitDir))
	indexInfo, err := adminRoot.Lstat(filepath.Join(adminName, "index"))
	if err != nil {
		return nil, fmt.Errorf("inspect worktree index for scratch check: %w", err)
	}
	if !indexInfo.Mode().IsRegular() {
		return nil, errors.New("worktree index for scratch check is not a regular file")
	}
	indexPath := filepath.Join(filepath.Clean(record.WorktreeGitDir), "index")
	indexOut, err := gitexec.WithEnv(ctx, l.sourceRoot, []string{"GIT_INDEX_FILE=" + indexPath}, "ls-files", "-z", "--", workerScratchRelativePath)
	if err != nil {
		return nil, fmt.Errorf("inspect worktree index scratch entries: %w", err)
	}
	protected = addTrackedScratchChildrenFromNULList(protected, indexOut)

	commits := make([]string, 0, 2)
	seenCommits := make(map[string]struct{}, 2)
	addCommit := func(rev string) {
		shaOut, revErr := l.runGit(ctx, "rev-parse", "--verify", rev+"^{commit}")
		if revErr != nil {
			return
		}
		sha := strings.TrimSpace(shaOut)
		if sha == "" {
			return
		}
		if _, dup := seenCommits[sha]; dup {
			return
		}
		seenCommits[sha] = struct{}{}
		commits = append(commits, sha)
	}
	headRel := filepath.Join(adminName, "HEAD")
	if headInfo, headErr := adminRoot.Lstat(headRel); headErr == nil && headInfo.Mode().IsRegular() {
		if data, readErr := adminRoot.ReadFile(headRel); readErr == nil {
			rawHead := strings.TrimSpace(string(data))
			if refName, ok := strings.CutPrefix(rawHead, "ref:"); ok {
				refName = strings.TrimSpace(refName)
				if refName != "" {
					addCommit(refName)
				}
			} else if rawHead != "" {
				addCommit(rawHead)
			}
		}
	}
	if len(commits) == 0 {
		logRel := filepath.Join(adminName, "logs", "HEAD")
		if logInfo, logErr := adminRoot.Lstat(logRel); logErr == nil && logInfo.Mode().IsRegular() {
			if data, readErr := adminRoot.ReadFile(logRel); readErr == nil {
				if lastLine := lastNonEmptyReflogLine(string(data)); lastLine != "" {
					if fields := strings.Fields(lastLine); len(fields) >= 2 {
						addCommit(fields[1])
					}
				}
			}
		}
	}
	if record.Branch != "" {
		branchRef := record.Branch
		if !strings.HasPrefix(branchRef, "refs/") {
			branchRef = "refs/heads/" + branchRef
		}
		addCommit(branchRef)
	}
	if len(commits) == 0 {
		return nil, errors.New("resolve worktree commit for scratch check: no valid HEAD, reflog, or branch commit")
	}
	for _, sha := range commits {
		treeOut, treeErr := l.runGit(ctx, "ls-tree", "-r", "--name-only", "-z", sha, "--", workerScratchRelativePath)
		if treeErr != nil {
			return nil, fmt.Errorf("inspect worktree tree %s scratch entries: %w", sha, treeErr)
		}
		protected = addTrackedScratchChildrenFromNULList(protected, treeOut)
	}
	return protected, nil
}
