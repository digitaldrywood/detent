package workspacehub

import (
	"context"
	"crypto/rand"
	"log/slog"
	"math/big"
	"time"
)

type SweepDeps struct {
	Now             func() time.Time
	Due             func(context.Context, time.Time) ([]Record, error)
	ApplyDeadline   func(context.Context, Record, time.Time) (Record, bool, error)
	Committed       func(context.Context, Record)
	SweepActions    func(context.Context)
	DispatchActions func(context.Context)
	SweepRelay      func(context.Context, time.Time)
	SweepTickets    func(context.Context, time.Time) error
	Logger          *slog.Logger
}

func Maintain(ctx context.Context, stop <-chan struct{}, stopped chan<- struct{}, interval func() time.Duration, newTimer func(time.Duration) *time.Timer, sweep func(context.Context)) {
	defer close(stopped)
	next := func() time.Duration {
		cadence := interval()
		spread := cadence / 2
		if spread <= 0 {
			return cadence
		}
		offset, err := rand.Int(rand.Reader, big.NewInt(int64(spread)))
		if err != nil {
			return cadence
		}
		return cadence - spread/2 + time.Duration(offset.Int64())
	}
	timer := newTimer(next())
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			tickCtx, cancel := context.WithTimeout(ctx, interval())
			sweep(tickCtx)
			cancel()
			timer.Reset(next())
		}
	}
}

type SweepBudgetDeps struct {
	Now             func() time.Time
	Due             func(context.Context, time.Time, int) ([]Record, error)
	ApplyDeadline   func(context.Context, Record, time.Time) (Record, bool, error)
	Committed       func(context.Context, Record)
	SweepActions    func(context.Context, int) int
	DispatchActions func(context.Context, int) int
	SweepRelay      func(context.Context, time.Time, int) int
	SweepTickets    func(context.Context, time.Time, int) (int, error)
	Logger          *slog.Logger
}

func SweepBudget(ctx context.Context, deps SweepBudgetDeps, limit int) int {
	if limit <= 0 {
		return 0
	}
	now := deps.Now()
	remaining := limit
	items := 0
	records, err := deps.Due(ctx, now, remaining)
	if err != nil {
		deps.Logger.Warn("workspace.sweep_failed", "error", err)
		return 0
	}
	for _, record := range records {
		if remaining <= 0 {
			break
		}
		moved, changed, err := deps.ApplyDeadline(ctx, record, now)
		if err != nil {
			deps.Logger.Warn("workspace.sweep_transition_failed", "workspace_id", record.ID, "error", err)
			continue
		}
		if changed {
			deps.Committed(ctx, moved)
			items++
			remaining--
		}
	}
	if remaining > 0 && deps.SweepActions != nil {
		swept := deps.SweepActions(ctx, remaining)
		items += swept
		remaining = max(0, remaining-swept)
	}
	if remaining > 0 && deps.DispatchActions != nil {
		dispatched := deps.DispatchActions(ctx, remaining)
		items += dispatched
		remaining = max(0, remaining-dispatched)
	}
	if remaining > 0 && deps.SweepRelay != nil {
		swept := deps.SweepRelay(ctx, now, remaining)
		items += swept
		remaining = max(0, remaining-swept)
	}
	if remaining > 0 && deps.SweepTickets != nil {
		deleted, err := deps.SweepTickets(ctx, now, remaining)
		if err != nil {
			deps.Logger.Warn("workspace.ticket_sweep_failed", "error", err)
		}
		items += deleted
	}
	return min(items, limit)
}

func Sweep(ctx context.Context, deps SweepDeps) {
	now := deps.Now()
	records, err := deps.Due(ctx, now)
	if err != nil {
		deps.Logger.Warn("workspace.sweep_failed", "error", err)
		return
	}
	for _, record := range records {
		moved, changed, err := deps.ApplyDeadline(ctx, record, now)
		if err != nil {
			deps.Logger.Warn("workspace.sweep_transition_failed", "workspace_id", record.ID, "error", err)
			continue
		}
		if changed {
			deps.Committed(ctx, moved)
		}
	}
	deps.SweepActions(ctx)
	deps.DispatchActions(ctx)
	deps.SweepRelay(ctx, now)
	if err := deps.SweepTickets(ctx, now); err != nil {
		deps.Logger.Warn("workspace.ticket_sweep_failed", "error", err)
	}
}
