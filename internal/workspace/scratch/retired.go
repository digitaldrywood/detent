package scratch

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/digitaldrywood/detent/internal/toolcache"
)

const RetiredExecutionSuffix = "-execution-retired"

type RetiredReclaimer struct {
	entries *os.File
	current string
	scan    toolcache.ReleasedScratchReclaimer
}

func (r *RetiredReclaimer) Reclaim(ctx context.Context, root string, scanProcesses func(context.Context, string) ([]int, error)) error {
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
			if entry := entries[0]; entry.IsDir() && retiredScratchName(entry.Name()) {
				r.current = entry.Name()
				break
			}
		}
		if r.current == "" {
			return nil
		}
	}
	path := filepath.Join(root, r.current)
	release, ok := ExecutionUses.TryCleanup(path)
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
	pids, err := scanProcesses(ctx, path)
	if err != nil || len(pids) != 0 {
		return errors.Join(err, r.next())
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

func (r *RetiredReclaimer) next() error {
	r.current = ""
	return r.scan.Close()
}

func (r *RetiredReclaimer) Close() error {
	err := r.next()
	if r.entries != nil {
		err = errors.Join(err, r.entries.Close())
		r.entries = nil
	}
	return err
}

func retiredScratchName(name string) bool {
	key, ok := strings.CutPrefix(name, "attempt-")
	if !ok {
		return false
	}
	key, ok = strings.CutSuffix(key, RetiredExecutionSuffix)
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
