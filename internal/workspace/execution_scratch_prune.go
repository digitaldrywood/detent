package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/internal/scratchvol"
)

type executionScratchPruneCursors struct {
	root   dirStreamCursor
	parent dirStreamCursor
}

func (c *executionScratchPruneCursors) close() error {
	if c == nil {
		return nil
	}
	return errors.Join(c.root.close(), c.parent.close())
}

type dirStreamCursor struct {
	mu   sync.Mutex
	path string
	file *os.File
}

func (c *dirStreamCursor) readChunk(dir string, limit int) ([]os.DirEntry, error) {
	if limit <= 0 {
		limit = orphanScratchScanBudget
	}
	if c == nil {
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		entries, readErr := f.ReadDir(limit)
		closeErr := f.Close()
		if errors.Is(readErr, io.EOF) {
			readErr = nil
		}
		return entries, errors.Join(readErr, closeErr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil && c.path != dir {
		if err := c.closeLocked(); err != nil {
			return nil, err
		}
	}
	if c.file == nil {
		f, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		c.file = f
		c.path = dir
	}
	entries, err := c.file.ReadDir(limit)
	if errors.Is(err, io.EOF) {
		return entries, c.closeLocked()
	}
	if err != nil {
		return entries, errors.Join(err, c.closeLocked())
	}
	if len(entries) < limit {
		return entries, c.closeLocked()
	}
	return entries, nil
}

func (c *dirStreamCursor) close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLocked()
}

func (c *dirStreamCursor) closeLocked() error {
	if c.file == nil {
		return nil
	}
	err := c.file.Close()
	c.file = nil
	c.path = ""
	return err
}

type executionScratchPruneOptions struct {
	now             time.Time
	maxAge          time.Duration
	budget          int
	cursors         *executionScratchPruneCursors
	activeAttempts  map[string]struct{}
	activePaths     []string
	skipGroupPath   string
	scratchState    func(context.Context, string) (registered, terminal bool, err error)
	hasMounted      func(string) (bool, error)
	scanProcessPath workspaceProcessScanner
}

func orphanExecutionScratchName(name string) bool {
	key, ok := strings.CutPrefix(name, "attempt-")
	if !ok {
		return false
	}
	key, ok = strings.CutSuffix(key, "-execution")
	if !ok {
		return false
	}
	scope, attempt, ok := strings.Cut(key, "-")
	if !ok || len(scope) != 32 || len(attempt) != 32 || strings.ToLower(scope) != scope || strings.ToLower(attempt) != attempt {
		return false
	}
	_, scopeErr := hex.DecodeString(scope)
	_, attemptErr := hex.DecodeString(attempt)
	return scopeErr == nil && attemptErr == nil
}

func (l *LocalGit) pruneOrphanedExecutionScratch(ctx context.Context, request RetentionRequest, total *RemovalTotal) error {
	base, err := ExistingExecutionScratchRoot()
	if err != nil || base == "" {
		return err
	}
	activeAttempts := make(map[string]struct{}, len(request.Active))
	for _, issue := range request.Active {
		if key := issue.AttemptWorkspace.Key(); key != "" {
			activeAttempts[key] = struct{}{}
		}
	}
	activePaths := make([]string, 0, len(request.ActivePaths))
	for _, path := range request.ActivePaths {
		if trimmed := strings.TrimSpace(path); trimmed != "" {
			activePaths = append(activePaths, bestEffortCanonicalPath(trimmed))
		}
	}
	skipGroup := ""
	if l.root != "" && request.ScratchState != nil {
		skipGroup = workerScratchGroupIn(base, l.root)
	}
	opts := executionScratchPruneOptions{
		now:             request.Now,
		maxAge:          defaultOrphanScratchMaxAge,
		budget:          orphanScratchScanBudget,
		cursors:         &l.executionScratchCursors,
		activeAttempts:  activeAttempts,
		activePaths:     activePaths,
		skipGroupPath:   skipGroup,
		scratchState:    request.ScratchState,
		hasMounted:      hasMountedScratchVolume,
		scanProcessPath: l.scanWorkspacePaths,
	}
	return errors.Join(
		pruneExecutionScratchRoot(ctx, base, opts, total),
		pruneExecutionScratchParent(ctx, filepath.Dir(base), filepath.Base(base), opts, total),
	)
}

func pruneExecutionScratchRoot(ctx context.Context, base string, opts executionScratchPruneOptions, total *RemovalTotal) (retErr error) {
	if base == "" {
		return nil
	}
	var cursor *dirStreamCursor
	if opts.cursors != nil {
		cursor = &opts.cursors.root
	}
	entries, err := cursor.readChunk(base, opts.budget)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	dirRoot, err := os.OpenRoot(base)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, dirRoot.Close()) }()
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		isExec := orphanExecutionScratchName(name)
		isRetired := retiredScratchName(name)
		isGroup := orphanScratchGroupName(name)
		if !isExec && !isRetired && !isGroup {
			continue
		}
		if isExec {
			if _, active := opts.activeAttempts[strings.TrimSuffix(name, "-execution")]; active {
				continue
			}
		}
		fullPath := filepath.Join(base, name)
		if opts.skipGroupPath != "" && fullPath == opts.skipGroupPath {
			continue
		}
		if err := pruneOrphanScratchEntry(ctx, dirRoot, name, fullPath, isRetired, opts, total); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func pruneExecutionScratchParent(ctx context.Context, parent, executionName string, opts executionScratchPruneOptions, total *RemovalTotal) (retErr error) {
	if parent == "" {
		return nil
	}
	var cursor *dirStreamCursor
	if opts.cursors != nil {
		cursor = &opts.cursors.parent
	}
	entries, err := cursor.readChunk(parent, opts.budget)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	dirRoot, err := os.OpenRoot(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, dirRoot.Close()) }()
	var failures []error
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		name := entry.Name()
		if name == executionName || name == ".detent-volume-allocation" {
			continue
		}
		fullPath := filepath.Join(parent, name)
		if entry.IsDir() {
			isExec := orphanExecutionScratchName(name)
			isRetired := retiredScratchName(name)
			isGroup := orphanScratchGroupName(name)
			if !isExec && !isRetired && !isGroup {
				continue
			}
			if isExec {
				if _, active := opts.activeAttempts[strings.TrimSuffix(name, "-execution")]; active {
					continue
				}
			}
			if err := pruneOrphanScratchEntry(ctx, dirRoot, name, fullPath, isRetired, opts, total); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if name == scratchvol.ImageName {
			if err := pruneOrphanScratchImage(ctx, dirRoot, name, parent, fullPath, opts, total); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func pruneOrphanScratchEntry(ctx context.Context, dirRoot *os.Root, name, fullPath string, retired bool, opts executionScratchPruneOptions, total *RemovalTotal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scratchPathOverlapsActive(fullPath, opts.activePaths) {
		return nil
	}
	release, ok := executionUses.TryCleanup(fullPath)
	if !ok {
		return nil
	}
	defer release()
	info, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if opts.scratchState != nil {
		registered, terminal, err := opts.scratchState(ctx, fullPath)
		if err != nil {
			return err
		}
		if !terminal && registered {
			return nil
		}
		if terminal {
			retired = true
		}
	}
	if !retired {
		idle, err := scratchDirIdle(fullPath, info, opts.now, opts.maxAge)
		if err != nil || !idle {
			return err
		}
	}
	hasMounted := opts.hasMounted
	if hasMounted == nil {
		hasMounted = hasMountedScratchVolume
	}
	mounted, err := hasMounted(fullPath)
	if err != nil || mounted {
		return err
	}
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, fullPath, opts.scanProcessPath)
	if err != nil || len(pids) > 0 {
		return err
	}
	return removeRetentionPath(dirRoot, name, total)
}

func pruneOrphanScratchImage(ctx context.Context, dirRoot *os.Root, name, parent, fullPath string, opts executionScratchPruneOptions, total *RemovalTotal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if scratchPathOverlapsActive(fullPath, opts.activePaths) {
		return nil
	}
	info, err := dirRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	now := opts.now
	if now.IsZero() {
		now = time.Now()
	}
	maxAge := opts.maxAge
	if maxAge <= 0 {
		maxAge = defaultOrphanScratchMaxAge
	}
	if info.ModTime().After(now.Add(-maxAge)) {
		return nil
	}
	hasMounted := opts.hasMounted
	if hasMounted == nil {
		hasMounted = hasMountedScratchVolume
	}
	mounted, err := hasMounted(parent)
	if err != nil || mounted {
		return err
	}
	pids, err := scanOwnedWorkspaceProcessIDs(ctx, fullPath, opts.scanProcessPath)
	if err != nil || len(pids) > 0 {
		return err
	}
	return removeRetentionPath(dirRoot, name, total)
}

func scratchPathOverlapsActive(path string, activePaths []string) bool {
	if len(activePaths) == 0 {
		return false
	}
	canonical := bestEffortCanonicalPath(path)
	for _, active := range activePaths {
		if pathWithin(active, canonical) || pathWithin(canonical, active) {
			return true
		}
	}
	return false
}

func scratchDirIdle(path string, info os.FileInfo, now time.Time, maxAge time.Duration) (bool, error) {
	if now.IsZero() {
		now = time.Now()
	}
	if maxAge <= 0 {
		maxAge = defaultOrphanScratchMaxAge
	}
	cutoff := now.Add(-maxAge)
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
