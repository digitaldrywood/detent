package workspace

import (
	"context"
	"path/filepath"
	"sync/atomic"

	"github.com/digitaldrywood/detent/internal/workspace/hookproc"
)

// Usage serializes a worker's workspace lifetime with background removal.
// Workers wait for a removal already in progress; cleanup never waits for workers.
type Usage interface {
	Use(context.Context, Issue) (func(), error)
}

type ContextUsage interface {
	UseContext(context.Context, Issue) (context.Context, func(), error)
}

type workspaceUseHold struct {
	path     string
	released atomic.Bool
	parent   *workspaceUseHold
}

type workspaceUseHoldKey struct{}

func withWorkspaceUseHold(ctx context.Context, path string) (context.Context, func()) {
	var parent *workspaceUseHold
	if existing, ok := ctx.Value(workspaceUseHoldKey{}).(*workspaceUseHold); ok {
		parent = existing
	}
	hold := &workspaceUseHold{path: filepath.Clean(path), parent: parent}
	return context.WithValue(ctx, workspaceUseHoldKey{}, hold), func() {
		hold.released.Store(true)
	}
}

func contextHoldsWorkspaceUse(ctx context.Context, path string) bool {
	if ctx == nil {
		return false
	}
	target := filepath.Clean(path)
	hold, ok := ctx.Value(workspaceUseHoldKey{}).(*workspaceUseHold)
	if !ok {
		return false
	}
	for ; hold != nil; hold = hold.parent {
		if !hold.released.Load() && hold.path == target {
			return true
		}
	}
	return false
}

func AcquireWorkspaceUse(ctx context.Context, backend any, issue Issue) (context.Context, func(), error) {
	if usage, ok := backend.(ContextUsage); ok {
		return usage.UseContext(ctx, issue)
	}
	if usage, ok := backend.(Usage); ok {
		release, err := usage.Use(ctx, issue)
		return ctx, release, err
	}
	return ctx, func() {}, nil
}

type workspaceUses = hookproc.Registry
type HookExitUnverifiedError = hookproc.HookExitUnverifiedError

func WithHookProcesses(ctx context.Context) (context.Context, func() error) {
	return hookproc.WithHookProcesses(ctx)
}

func (l *LocalGit) Use(ctx context.Context, issue Issue) (func(), error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return nil, err
	}
	return l.uses.Use(ctx, info.Path)
}

func (l *LocalGit) UseContext(ctx context.Context, issue Issue) (context.Context, func(), error) {
	info, err := l.infoForIssue(issue)
	if err != nil {
		return ctx, nil, err
	}
	release, err := l.uses.Use(ctx, info.Path)
	if err != nil {
		return ctx, nil, err
	}
	heldCtx, releaseHold := withWorkspaceUseHold(ctx, info.Path)
	return heldCtx, func() {
		releaseHold()
		release()
	}, nil
}

func (f *Filesystem) Use(ctx context.Context, issue Issue) (func(), error) {
	info, err := f.infoForIssue(issue)
	if err != nil {
		return nil, err
	}
	return f.uses.Use(ctx, info.Path)
}

func (f *Filesystem) UseContext(ctx context.Context, issue Issue) (context.Context, func(), error) {
	info, err := f.infoForIssue(issue)
	if err != nil {
		return ctx, nil, err
	}
	release, err := f.uses.Use(ctx, info.Path)
	if err != nil {
		return ctx, nil, err
	}
	heldCtx, releaseHold := withWorkspaceUseHold(ctx, info.Path)
	return heldCtx, func() {
		releaseHold()
		release()
	}, nil
}
