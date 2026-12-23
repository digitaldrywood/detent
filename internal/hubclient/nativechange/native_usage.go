package nativechange

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubclient/nativechange/usage"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) usageSourcesLocked() []tracker.NativeUsage {
	if e.usageSources == nil && len(e.data.Usage) > 0 {
		e.usageSources = slices.Clone(e.data.Usage)
	}
	return e.usageSources
}

func (e *nativeExecution) outboundUsageLocked(finished bool, at time.Time, sequence int64) []tracker.NativeUsage {
	if !finished {
		raw := e.usageSourcesLocked()
		if len(raw) == 0 {
			return nil
		}
		folded := usage.FoldSameBillingMode(usage.FoldOverlappingSourced(slices.Clone(raw), sequence), sequence, usage.MaxOutboundEntries)
		if len(folded) > usage.MaxOutboundEntries {
			folded = folded[:usage.MaxOutboundEntries]
		}
		return folded
	}
	chunks, _ := e.finishedUsageChunksLocked(at, sequence)
	if len(chunks) == 0 {
		return nil
	}
	return chunks[0]
}

func (e *nativeExecution) finishedUsageChunksLocked(at time.Time, sequence int64) ([][]tracker.NativeUsage, map[string]string) {
	raw := e.usageSourcesLocked()
	if len(raw) == 0 {
		return nil, nil
	}
	entries := usage.CorrectUnsourced(raw, sequence)
	for i := range entries {
		if entries[i].SourceID != "" {
			continue
		}
		entries[i].From = e.usageStartedAt
		entries[i].To, entries[i].ReportedAt = at, at
		entries[i].Revision = sequence
	}
	folded, targets := usage.FoldSameBillingModeWithMap(entries, sequence, usage.MaxOutboundEntries)
	return usage.ChunkOutbound(folded, usage.MaxOutboundEntries), targets
}

func (e *nativeExecution) recordAcceptedUsageLocked(committed []tracker.NativeUsage) {
	for _, entry := range committed {
		replaced := false
		for i := range e.acceptedUsage {
			existing := e.acceptedUsage[i]
			if existing.Provider != entry.Provider || existing.Model != entry.Model || existing.SourceID != entry.SourceID {
				continue
			}
			if entry.SourceID == "" && !usage.CompatibleCurrency(existing.Currency, entry.Currency) {
				continue
			}
			e.acceptedUsage[i] = entry
			replaced = true
			break
		}
		if !replaced {
			e.acceptedUsage = append(e.acceptedUsage, entry)
		}
		if entry.SourceID != "" {
			if e.acceptedSourceTargets == nil {
				e.acceptedSourceTargets = make(map[string]string)
			}
			e.acceptedSourceTargets[usage.SourceKey(entry.Provider, entry.Model, entry.SourceID)] = entry.SourceID
		}
	}
	if len(e.pendingSourceTargets) > 0 {
		if e.acceptedSourceTargets == nil {
			e.acceptedSourceTargets = make(map[string]string, len(e.pendingSourceTargets))
		}
		for k, v := range e.pendingSourceTargets {
			e.acceptedSourceTargets[k] = v
		}
		e.pendingSourceTargets = nil
	}
}

func (e *nativeExecution) RecordUsage(ctx context.Context, entry tracker.NativeUsage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if entry.SourceID != "" && e.scheduler != nil {
		entry.To, entry.ReportedAt = e.scheduler.now().UTC(), e.scheduler.now().UTC()
	}
	sources := e.usageSourcesLocked()
	for _, existing := range sources {
		if existing.Provider == strings.TrimSpace(entry.Provider) && existing.Model == strings.TrimSpace(entry.Model) && existing.Currency != "" && entry.Currency != "" && existing.Currency != entry.Currency {
			return errors.New("attempt usage cannot combine currencies for the same provider and model")
		}
	}
	if entry.SourceID != "" {
		e.usageSources = usage.Merge(sources, entry)
		return nil
	}
	if e.scheduler != nil {
		if err := e.flush(ctx); err != nil {
			return err
		}
	}
	e.usageSources = usage.Merge(e.usageSourcesLocked(), entry)
	if e.data.Identity != nil && e.data.Outcome == "" {
		if err := e.append(ctx, "run.observed", "", nil); err != nil {
			return err
		}
	}
	return nil
}

func (e *nativeExecution) RecordProcessUsage(u procgroup.Usage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if previous := e.data.ProcessUsage; previous != nil {
		u.PeakMemoryBytes = max(u.PeakMemoryBytes, previous.PeakMemoryBytes)
		u.UserCPUSeconds += previous.UserCPUSeconds
		u.SystemCPUSeconds += previous.SystemCPUSeconds
		u.WallSeconds += previous.WallSeconds
	}
	e.data.ProcessUsage = &u
}

func (e *nativeExecution) flushReasonUsage(ctx context.Context, before []tracker.NativeUsage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	after := e.usageSourcesLocked()
	if reflect.DeepEqual(before, after) {
		return nil
	}
	at := time.Now().UTC()
	if e.scheduler != nil {
		at = e.scheduler.now().UTC()
	}
	added := usage.AddedRawEntries(before, after)
	if len(added) == 0 {
		return nil
	}
	base := e.acceptedUsage
	if len(base) == 0 {
		base = e.data.Usage
	}
	chunks := usage.BuildReasonCorrectionChunks(base, e.acceptedSourceTargets, added, e.usageStartedAt, at, e.data.Sequence+1)
	if len(chunks) == 0 {
		return nil
	}
	e.pendingUsageChunks = append(e.pendingUsageChunks, chunks...)
	return e.flush(ctx)
}
