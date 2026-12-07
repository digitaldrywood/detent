package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

// Completed work is published to the Hub before its item reaches a terminal
// state, so an expired workspace is removed without a local copy.
func (l *LocalGit) removeExpiredWorkspace(ctx context.Context, root *os.Root, record cleanupOwnershipRecord, total, ownership *RemovalTotal) (bool, error) {
	release, ok := l.uses.TryCleanup(record.Path)
	if !ok {
		return false, nil
	}
	defer release()
	return l.removeExpiredWorkspaceLocked(ctx, root, record.Path, false, total, ownership)
}

func (l *LocalGit) removeExpiredWorkspaceLocked(ctx context.Context, root *os.Root, fullPath string, attempt bool, total, ownership *RemovalTotal) (bool, error) {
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
	if attempt && !l.isSourceWorktree(ctx, fullPath) {
		if err := l.uses.Stop(ctx, fullPath); err != nil {
			return false, err
		}
		if err := removeRetentionPath(root, relativePath, total); err != nil {
			return false, err
		}
	} else {
		size, err := retentionBytesWritable(root, relativePath)
		if err != nil {
			return false, err
		}
		if !l.isSourceWorktree(ctx, fullPath) {
			entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(relativePath))
			if err != nil {
				return false, err
			}
			if l.isGitWorkspace(ctx, fullPath) || len(entries) != 1 || entries[0].Name() != ".detent" || !entries[0].IsDir() {
				return false, fmt.Errorf("cannot remove unmanaged workspace %s", fullPath)
			}
		}
		if err := l.removePath(ctx, fullPath); err != nil {
			return false, err
		}
		total.Count++
		total.Bytes += size
	}
	l.uses.SetSetupFailed(fullPath, false)
	return true, errors.Join(
		removeRetentionPath(root, cleanupOwnershipRecordRelativePath(fullPath), ownership),
		hookproc.ClearWorkspaceSetupPending(l.root, fullPath),
	)
}
