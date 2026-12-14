package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

const (
	retiredExecutionScratchSuffix = "-execution-retired"
	defaultOrphanScratchMaxAge    = 2 * time.Hour
	orphanScratchScanBudget       = 64
	orphanScratchScanDepth        = 4
)

type RetiredScratchReclaimer struct {
	Now            func() time.Time
	OrphanMaxAge   time.Duration
	HasMounted     func(string) (bool, error)
	entries        *os.File
	current        string
	volumesCleaned bool
	scan           toolcache.ReleasedScratchReclaimer
}

func (r *RetiredScratchReclaimer) Reclaim(ctx context.Context, root string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.entries != nil && r.entries.Name() != root {
		if err := r.Close(); err != nil {
			return err
		}
	}
	if root == "" {
		return nil
	}
	if r.entries == nil {
		entries, err := os.Open(root)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		r.entries = entries
	}
	if r.current == "" {
		for range 8 {
			entries, err := r.entries.ReadDir(1)
			if errors.Is(err, io.EOF) {
				return r.Close()
			}
			if err != nil {
				return errors.Join(err, r.Close())
			}
			if entry := entries[0]; entry.IsDir() && (retiredScratchName(entry.Name()) || orphanScratchGroupName(entry.Name()) || orphanExecutionScratchName(entry.Name())) {
				r.current = entry.Name()
				break
			}
		}
		if r.current == "" {
			return nil
		}
	}
	path := filepath.Join(root, r.current)
	release, ok := executionUses.TryCleanup(path)
	if !ok {
		return r.next()
	}
	defer release()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return r.next()
	}
	if err != nil {
		return errors.Join(err, r.next())
	}
	hasMounted := r.HasMounted
	if hasMounted == nil {
		hasMounted = hasMountedScratchVolume
	}
	mounted, err := hasMounted(path)
	if err != nil || mounted {
		return errors.Join(err, r.next())
	}
	if orphanScratchGroupName(r.current) || orphanExecutionScratchName(r.current) {
		idle, err := r.orphanGroupIdle(path, info)
		if err != nil || !idle {
			return errors.Join(err, r.next())
		}
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, path, workspaceProcessIDs)
		if err != nil || len(pids) != 0 {
			return errors.Join(err, r.next())
		}
		retiredName := strings.TrimSuffix(r.current, "-execution") + retiredExecutionScratchSuffix
		retiredPath := filepath.Join(root, retiredName)
		if err := os.Rename(path, retiredPath); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
				return r.next()
			}
			return errors.Join(err, r.next())
		}
		r.current = retiredName
		path = retiredPath
		info, err = os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return r.next()
		}
		if err != nil {
			return errors.Join(err, r.next())
		}
	} else {
		pids, err := scanOwnedWorkspaceProcessIDs(ctx, path, workspaceProcessIDs)
		if err != nil || len(pids) != 0 {
			return errors.Join(err, r.next())
		}
	}
	if !r.volumesCleaned && retiredOrphanGroupName(r.current) {
		dirRoot, openErr := os.OpenRoot(root)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				return r.next()
			}
			return errors.Join(openErr, r.next())
		}
		cleanErr := cleanupRetentionScratchVolumes(ctx, dirRoot, r.current, path)
		closeErr := dirRoot.Close()
		if err := errors.Join(cleanErr, closeErr); err != nil {
			return errors.Join(err, r.next())
		}
		r.volumesCleaned = true
	}
	done, err := r.scan.Reclaim(toolcache.WithReleasedProjectCache(ctx, ""), path)
	if err != nil {
		return errors.Join(err, r.next())
	}
	if !done {
		return nil
	}
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && !os.SameFile(info, current) {
		return r.next()
	}
	if err != nil {
		return errors.Join(err, r.next())
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) {
		err = nil
	}
	return errors.Join(err, r.next())
}

func (r *RetiredScratchReclaimer) orphanGroupIdle(path string, info os.FileInfo) (bool, error) {
	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxAge := r.OrphanMaxAge
	if maxAge <= 0 {
		maxAge = defaultOrphanScratchMaxAge
	}
	cutoff := nowFn().Add(-maxAge)
	if info.ModTime().After(cutoff) {
		return false, nil
	}
	root, err := os.OpenRoot(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	remaining := orphanScratchScanBudget
	idle, scanErr := scratchTreeIdleBefore(root, ".", cutoff, orphanScratchScanDepth, &remaining)
	return idle, errors.Join(scanErr, root.Close())
}

func scratchTreeIdleBefore(root *os.Root, rel string, cutoff time.Time, depth int, remaining *int) (bool, error) {
	if *remaining <= 0 {
		return false, nil
	}
	f, err := root.Open(rel)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	entries, readErr := f.ReadDir(*remaining + 1)
	closeErr := f.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, errors.Join(readErr, closeErr)
	}
	if closeErr != nil {
		return false, closeErr
	}
	if len(entries) > *remaining {
		return false, nil
	}
	*remaining -= len(entries)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return false, nil
		}
		childRel := entry.Name()
		if rel != "." {
			childRel = rel + "/" + entry.Name()
		}
		entryInfo, err := root.Lstat(childRel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			return false, nil
		}
		if entryInfo.ModTime().After(cutoff) {
			return false, nil
		}
		if entryInfo.IsDir() && depth > 1 {
			idle, err := scratchTreeIdleBefore(root, childRel, cutoff, depth-1, remaining)
			if err != nil || !idle {
				return false, err
			}
		}
	}
	return true, nil
}

func (r *RetiredScratchReclaimer) next() error {
	r.current = ""
	r.volumesCleaned = false
	return r.scan.Close()
}

func (r *RetiredScratchReclaimer) Close() error {
	err := r.next()
	if r.entries != nil {
		err = errors.Join(err, r.entries.Close())
		r.entries = nil
	}
	return err
}

func retiredScratchName(name string) bool {
	if retiredOrphanGroupName(name) {
		return true
	}
	key, ok := strings.CutPrefix(name, "attempt-")
	if !ok {
		return false
	}
	key, ok = strings.CutSuffix(key, retiredExecutionScratchSuffix)
	if !ok {
		return false
	}
	scope, attempt, ok := strings.Cut(key, "-")
	if !ok || len(scope) != 32 || len(attempt) != 32 {
		return false
	}
	_, scopeErr := hex.DecodeString(scope)
	_, attemptErr := hex.DecodeString(attempt)
	return scopeErr == nil && attemptErr == nil
}

func retiredOrphanGroupName(name string) bool {
	group, ok := strings.CutSuffix(name, retiredExecutionScratchSuffix)
	return ok && orphanScratchGroupName(group)
}

func orphanScratchGroupName(name string) bool {
	if len(name) != 16 || strings.ToLower(name) != name {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}
