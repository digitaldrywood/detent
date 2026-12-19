package nativechange

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/runner"
)

const dependencyReasonRefreshTimeout = 30 * time.Second

func (e *nativeExecution) SetDependencyReasonGenerator(generate runner.DependencyReasonGenerator) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reasonGenerator = generate
}

func (e *nativeExecution) startReasonRefresh(ctx context.Context, generate runner.DependencyReasonGenerator, finished bool) {
	go func() {
		defer e.reasonRefreshWG.Done()
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dependencyReasonRefreshTimeout)
		defer cancel()
		e.refreshReasonsWithGenerator(refreshCtx, generate, finished)
	}()
}

func (e *nativeExecution) refreshReasons(ctx context.Context, finished bool) {
	e.mu.Lock()
	generate := e.reasonGenerator
	e.mu.Unlock()
	if generate == nil {
		return
	}
	e.refreshReasonsWithGenerator(ctx, generate, finished)
}

func (e *nativeExecution) refreshReasonsWithGenerator(ctx context.Context, generate runner.DependencyReasonGenerator, finished bool) {
	e.mu.Lock()
	before := slices.Clone(e.usageSourcesLocked())
	e.mu.Unlock()
	if err := e.claim.source.NativeClient().RefreshDependencyReasons(ctx, e.claim.lease.WorkItemID, generate); err != nil {
		slog.Warn("Dependency reason refresh unavailable", "error", err)
	}
	if finished {
		if err := e.flushReasonUsage(ctx, before); err != nil {
			slog.Warn("Dependency reason usage unavailable", "error", err)
		}
	}
}
