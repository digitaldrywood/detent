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

func (e *nativeExecution) scheduleReasonRefresh(ctx context.Context, finished bool) {
	e.mu.Lock()
	generate := e.reasonGenerator
	e.mu.Unlock()
	if generate == nil {
		return
	}
	e.reasonRefreshWG.Add(1)
	go func() {
		defer e.reasonRefreshWG.Done()
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dependencyReasonRefreshTimeout)
		defer cancel()
		e.refreshReasons(refreshCtx, finished)
	}()
}

func (e *nativeExecution) refreshReasons(ctx context.Context, finished bool) {
	e.mu.Lock()
	generate := e.reasonGenerator
	before := slices.Clone(e.data.Usage)
	e.mu.Unlock()
	if generate == nil {
		return
	}
	if err := e.claim.source.NativeClient().RefreshDependencyReasons(ctx, e.claim.lease.WorkItemID, generate); err != nil {
		slog.Warn("Dependency reason refresh unavailable", "error", err)
	}
	if finished {
		if err := e.flushReasonUsage(ctx, before); err != nil {
			slog.Warn("Dependency reason usage unavailable", "error", err)
		}
	}
}
