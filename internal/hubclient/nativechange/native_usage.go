package nativechange

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) usageSourcesLocked() []tracker.NativeUsage {
	if e.usageSources == nil && len(e.data.Usage) > 0 {
		e.usageSources = slices.Clone(e.data.Usage)
	}
	return e.usageSources
}

const maxOutboundUsageEntries = 32

func (e *nativeExecution) outboundUsageLocked(finished bool, at time.Time, sequence int64) []tracker.NativeUsage {
	if !finished {
		raw := e.usageSourcesLocked()
		if len(raw) == 0 {
			return nil
		}
		folded := foldSameBillingModeUsage(foldOverlappingSourcedUsage(slices.Clone(raw), sequence), sequence, maxOutboundUsageEntries)
		if len(folded) > maxOutboundUsageEntries {
			folded = folded[:maxOutboundUsageEntries]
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
	usage := correctUnsourcedUsage(raw, sequence)
	for i := range usage {
		if usage[i].SourceID != "" {
			continue
		}
		usage[i].From = e.usageStartedAt
		usage[i].To, usage[i].ReportedAt = at, at
		usage[i].Revision = sequence
	}
	folded, targets := foldSameBillingModeUsageWithMap(usage, sequence, maxOutboundUsageEntries)
	return chunkOutboundUsage(folded, maxOutboundUsageEntries), targets
}

func (e *nativeExecution) recordAcceptedUsageLocked(committed []tracker.NativeUsage) {
	for _, entry := range committed {
		replaced := false
		for i := range e.acceptedUsage {
			existing := e.acceptedUsage[i]
			if existing.Provider != entry.Provider || existing.Model != entry.Model || existing.SourceID != entry.SourceID {
				continue
			}
			if entry.SourceID == "" && !compatibleUsageCurrency(existing.Currency, entry.Currency) {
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
			e.acceptedSourceTargets[usageSourceKey(entry.Provider, entry.Model, entry.SourceID)] = entry.SourceID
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

func cloneUsageChunks(chunks [][]tracker.NativeUsage) [][]tracker.NativeUsage {
	if len(chunks) == 0 {
		return nil
	}
	cloned := make([][]tracker.NativeUsage, len(chunks))
	for i, chunk := range chunks {
		cloned[i] = slices.Clone(chunk)
	}
	return cloned
}

func usageSourceKey(provider, model, sourceID string) string {
	return strings.TrimSpace(provider) + "\x00" + strings.TrimSpace(model) + "\x00" + strings.TrimSpace(sourceID)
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
		e.usageSources = mergeNativeUsage(sources, entry)
		return nil
	}
	if e.scheduler != nil {
		if err := e.flush(ctx); err != nil {
			return err
		}
	}
	e.usageSources = mergeNativeUsage(e.usageSourcesLocked(), entry)
	if e.data.Identity != nil && e.data.Outcome == "" {
		if err := e.append(ctx, "run.observed", "", nil); err != nil {
			return err
		}
	}
	return nil
}

func (e *nativeExecution) RecordProcessUsage(usage procgroup.Usage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if previous := e.data.ProcessUsage; previous != nil {
		usage.PeakMemoryBytes = max(usage.PeakMemoryBytes, previous.PeakMemoryBytes)
		usage.UserCPUSeconds += previous.UserCPUSeconds
		usage.SystemCPUSeconds += previous.SystemCPUSeconds
		usage.WallSeconds += previous.WallSeconds
	}
	e.data.ProcessUsage = &usage
}

// mergeNativeUsage returns the total with entry added to the row for its
// provider and model. The result never shares its backing array with
// existing: an event already built from the earlier total must not change
// underneath it.
func mergeNativeUsage(existing []tracker.NativeUsage, entry tracker.NativeUsage) []tracker.NativeUsage {
	entry.Provider = strings.TrimSpace(entry.Provider)
	entry.Model = strings.TrimSpace(entry.Model)
	if entry.Provider == "" || entry.Model == "" {
		return existing
	}
	if entry.Input <= 0 && entry.CachedInput <= 0 && entry.Output <= 0 && entry.CostEstimate <= 0 && entry.ReportedCostMicros == nil && strings.TrimSpace(entry.SourceID) == "" {
		return existing
	}
	merged := slices.Clone(existing)
	for i := range merged {
		if merged[i].Provider != entry.Provider || merged[i].Model != entry.Model {
			continue
		}

		if merged[i].SourceID != entry.SourceID {
			continue
		}
		if entry.SourceID != "" {
			entry.Input = max(entry.Input, merged[i].Input)
			entry.CachedInput = max(entry.CachedInput, merged[i].CachedInput)
			entry.Output = max(entry.Output, merged[i].Output)
			entry.CostEstimate = max(entry.CostEstimate, merged[i].CostEstimate)
			entry.Revision = max(entry.Revision, merged[i].Revision)
			if !merged[i].From.IsZero() {
				entry.From = merged[i].From
			}
			if entry.To.Before(merged[i].To) {
				entry.To = merged[i].To
			}
			if merged[i].ReportedCostMicros != nil && (entry.ReportedCostMicros == nil || *entry.ReportedCostMicros < *merged[i].ReportedCostMicros) {
				value := *merged[i].ReportedCostMicros
				entry.ReportedCostMicros = &value
			}
			merged[i] = entry
			return merged
		}
		if merged[i].BillingMode != entry.BillingMode {
			merged[i].BillingMode = "unknown"
		}
		if merged[i].Currency != "" && entry.Currency != "" && merged[i].Currency != entry.Currency {
			return existing
		}
		if (merged[i].ReportedCostMicros != nil || entry.ReportedCostMicros != nil) && (merged[i].ReportedCostMicros == nil || entry.ReportedCostMicros == nil || entry.CostCoverage == "partial") {
			merged[i].CostCoverage = "partial"
		}
		if entry.ReportedCostMicros != nil {
			total := *entry.ReportedCostMicros
			if merged[i].ReportedCostMicros != nil {
				total += *merged[i].ReportedCostMicros
			}
			merged[i].ReportedCostMicros = &total
			if merged[i].CostSource == "" {
				merged[i].CostSource = entry.CostSource
			} else if merged[i].CostSource != entry.CostSource {
				merged[i].CostSource = "runner_report"
			}
		}
		merged[i].Input += entry.Input
		merged[i].CachedInput += entry.CachedInput
		merged[i].Output += entry.Output
		merged[i].CostEstimate += entry.CostEstimate
		if merged[i].Currency == "" {
			merged[i].Currency = entry.Currency
		}
		return merged
	}
	return append(merged, entry)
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
	added := addedRawUsageEntries(before, after)
	if len(added) == 0 {
		return nil
	}
	base := e.acceptedUsage
	if len(base) == 0 {
		base = e.data.Usage
	}
	chunks := buildReasonUsageCorrectionChunks(base, e.acceptedSourceTargets, added, e.usageStartedAt, at, e.data.Sequence+1)
	if len(chunks) == 0 {
		return nil
	}
	e.pendingUsageChunks = append(e.pendingUsageChunks, chunks...)
	return e.flush(ctx)
}

// correctUnsourcedUsage folds usage reported without a source into the latest
// sourced row of the same provider and model. The Hub accepts one source per
// model over a period, so a correction keeps that source's identity and
// period and raises its revision by the event revision.
func correctUnsourcedUsage(usage []tracker.NativeUsage, revision int64) []tracker.NativeUsage {
	corrected := slices.Clone(usage)
	folded := make([]bool, len(corrected))
	for i, entry := range usage {
		if entry.SourceID != "" {
			continue
		}
		original := -1
		for j, candidate := range corrected {
			if candidate.SourceID == "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || candidate.Currency != "" && entry.Currency != "" && candidate.Currency != entry.Currency {
				continue
			}
			if original < 0 || corrected[original].To.Before(candidate.To) {
				original = j
			}
		}
		if original < 0 {
			continue
		}
		source := corrected[original]
		total := source
		total.SourceID, total.UsageKind = "", ""
		total = mergeNativeUsage([]tracker.NativeUsage{total}, entry)[0]
		total.SourceID, total.UsageKind, total.Revision = source.SourceID, source.UsageKind, source.Revision+revision
		total.From, total.To, total.ReportedAt = source.From, source.To, source.ReportedAt
		corrected[original] = total
		folded[i] = true
	}
	result := corrected[:0]
	for i, entry := range corrected {
		if !folded[i] {
			result = append(result, entry)
		}
	}
	return foldOverlappingSourcedUsage(result, revision)
}

func foldOverlappingSourcedUsage(usage []tracker.NativeUsage, revision int64) []tracker.NativeUsage {
	if len(usage) < 2 {
		return usage
	}
	folded := make([]bool, len(usage))
	for i := range usage {
		if folded[i] || usage[i].SourceID == "" || usage[i].From.IsZero() || usage[i].To.IsZero() {
			continue
		}
		for j := i + 1; j < len(usage); j++ {
			if folded[j] || usage[j].SourceID == "" || usage[j].From.IsZero() || usage[j].To.IsZero() {
				continue
			}
			a, b := usage[i], usage[j]
			if a.Provider != b.Provider || a.Model != b.Model || a.Currency != "" && b.Currency != "" && a.Currency != b.Currency {
				continue
			}
			if !a.From.Before(b.To) || !b.From.Before(a.To) {
				continue
			}
			usage[i] = foldUsageEntryInto(a, b, revision)
			folded[j] = true
		}
	}
	result := usage[:0]
	for i, entry := range usage {
		if !folded[i] {
			result = append(result, entry)
		}
	}
	return result
}

func foldUsageEntryInto(target, other tracker.NativeUsage, revision int64) tracker.NativeUsage {
	merged := target
	merged.SourceID, merged.UsageKind = "", ""
	addition := other
	addition.SourceID, addition.UsageKind = "", ""
	merged = mergeNativeUsage([]tracker.NativeUsage{merged}, addition)[0]
	merged.SourceID, merged.UsageKind = target.SourceID, target.UsageKind
	merged.Revision = max(target.Revision, other.Revision) + revision
	merged.From, merged.To, merged.ReportedAt = target.From, target.To, target.ReportedAt
	return merged
}

func compatibleUsageCurrency(a, b string) bool {
	return a == "" || b == "" || a == b
}

func foldSameBillingModeUsage(usage []tracker.NativeUsage, revision int64, limit int) []tracker.NativeUsage {
	folded, _ := foldSameBillingModeUsageWithMap(usage, revision, limit)
	return folded
}

func foldSameBillingModeUsageWithMap(usage []tracker.NativeUsage, revision int64, limit int) ([]tracker.NativeUsage, map[string]string) {
	targets := make(map[string]string, len(usage))
	for _, entry := range usage {
		if entry.SourceID != "" {
			targets[usageSourceKey(entry.Provider, entry.Model, entry.SourceID)] = entry.SourceID
		}
	}
	if limit <= 0 || len(usage) <= limit {
		return usage, targets
	}
	result := slices.Clone(usage)
	for i := len(result) - 1; i >= 0 && len(result) > limit; i-- {
		entry := result[i]
		target := -1
		for j := range i {
			candidate := result[j]
			if candidate.Provider != entry.Provider || candidate.Model != entry.Model || candidate.BillingMode != entry.BillingMode || !compatibleUsageCurrency(candidate.Currency, entry.Currency) {
				continue
			}
			if (candidate.SourceID == "") != (entry.SourceID == "") {
				continue
			}
			target = j
			break
		}
		if target < 0 {
			continue
		}
		targetSource := result[target].SourceID
		foldedSource := entry.SourceID
		result[target] = foldUsageEntryInto(result[target], entry, revision)
		result = slices.Delete(result, i, i+1)
		if foldedSource != "" && targetSource != "" {
			targets[usageSourceKey(entry.Provider, entry.Model, foldedSource)] = targetSource
			for k, mapped := range targets {
				if mapped == foldedSource && strings.HasPrefix(k, usageSourceKey(entry.Provider, entry.Model, "")) {
					targets[k] = targetSource
				}
			}
		}
	}
	return result, targets
}

func chunkOutboundUsage(usage []tracker.NativeUsage, limit int) [][]tracker.NativeUsage {
	if len(usage) == 0 {
		return nil
	}
	if limit <= 0 || len(usage) <= limit {
		return [][]tracker.NativeUsage{usage}
	}
	chunks := make([][]tracker.NativeUsage, 0, (len(usage)+limit-1)/limit)
	for start := 0; start < len(usage); start += limit {
		end := min(start+limit, len(usage))
		chunks = append(chunks, usage[start:end])
	}
	return chunks
}

func addedRawUsageEntries(before, after []tracker.NativeUsage) []tracker.NativeUsage {
	var added []tracker.NativeUsage
	for _, entry := range after {
		matched := false
		for _, prev := range before {
			if prev.Provider != entry.Provider || prev.Model != entry.Model || prev.SourceID != entry.SourceID {
				continue
			}
			if entry.SourceID == "" && !compatibleUsageCurrency(prev.Currency, entry.Currency) {
				continue
			}
			matched = true
			delta := subtractUsageEntry(entry, prev)
			if delta.Input > 0 || delta.CachedInput > 0 || delta.Output > 0 || delta.CostEstimate > 0 || delta.ReportedCostMicros != nil {
				added = append(added, delta)
			}
			break
		}
		if !matched {
			added = append(added, entry)
		}
	}
	return added
}

func subtractUsageEntry(after, before tracker.NativeUsage) tracker.NativeUsage {
	delta := after
	delta.Input = max(0, after.Input-before.Input)
	delta.CachedInput = max(0, after.CachedInput-before.CachedInput)
	delta.Output = max(0, after.Output-before.Output)
	delta.CostEstimate = max(0, after.CostEstimate-before.CostEstimate)
	if after.ReportedCostMicros != nil {
		prevCost := int64(0)
		if before.ReportedCostMicros != nil {
			prevCost = *before.ReportedCostMicros
		}
		if diff := *after.ReportedCostMicros - prevCost; diff > 0 {
			delta.ReportedCostMicros = &diff
		} else {
			delta.ReportedCostMicros = nil
			delta.CostCoverage, delta.CostSource = "", ""
		}
	}
	return delta
}

func buildReasonUsageCorrectionChunks(accepted []tracker.NativeUsage, acceptedTargets map[string]string, added []tracker.NativeUsage, startedAt, at time.Time, sequence int64) [][]tracker.NativeUsage {
	base := slices.Clone(accepted)
	dirty := make([]bool, len(base))
	var appended []tracker.NativeUsage

	for _, entry := range added {
		if entry.SourceID == "" {
			target := -1
			for j, candidate := range base {
				if candidate.SourceID == "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || !compatibleUsageCurrency(candidate.Currency, entry.Currency) {
					continue
				}
				if target < 0 || base[target].To.Before(candidate.To) {
					target = j
				}
			}
			if target >= 0 {
				base[target] = foldUsageEntryInto(base[target], entry, sequence)
				dirty[target] = true
				continue
			}
			mergedIdx := -1
			for j, candidate := range base {
				if candidate.SourceID != "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || !compatibleUsageCurrency(candidate.Currency, entry.Currency) {
					continue
				}
				mergedIdx = j
				break
			}
			if mergedIdx >= 0 {
				updated := mergeNativeUsage([]tracker.NativeUsage{base[mergedIdx]}, entry)[0]
				updated.From = base[mergedIdx].From
				if updated.From.IsZero() {
					updated.From = startedAt
				}
				updated.To, updated.ReportedAt = base[mergedIdx].To, base[mergedIdx].ReportedAt
				if updated.To.IsZero() {
					updated.To, updated.ReportedAt = at, at
				}
				updated.Revision = max(base[mergedIdx].Revision, sequence) + sequence
				base[mergedIdx] = updated
				dirty[mergedIdx] = true
				continue
			}
			entry.From = startedAt
			entry.To, entry.ReportedAt = at, at
			entry.Revision = sequence
			if len(base) < maxOutboundUsageEntries {
				base = append(base, entry)
				dirty = append(dirty, true)
			} else {
				appended = append(appended, entry)
			}
			continue
		}

		targetSourceID := entry.SourceID
		if mapped, ok := acceptedTargets[usageSourceKey(entry.Provider, entry.Model, entry.SourceID)]; ok && mapped != "" {
			targetSourceID = mapped
		}
		matchedIdx := -1
		for j, candidate := range base {
			if candidate.Provider == entry.Provider && candidate.Model == entry.Model && candidate.SourceID == targetSourceID {
				matchedIdx = j
				break
			}
		}
		if matchedIdx >= 0 {
			base[matchedIdx] = foldUsageEntryInto(base[matchedIdx], entry, sequence)
			dirty[matchedIdx] = true
			continue
		}
		if len(base) < maxOutboundUsageEntries {
			base = append(base, entry)
			dirty = append(dirty, true)
			continue
		}
		foldIdx := -1
		for j, candidate := range base {
			if candidate.SourceID == "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || candidate.BillingMode != entry.BillingMode || !compatibleUsageCurrency(candidate.Currency, entry.Currency) {
				continue
			}
			foldIdx = j
			break
		}
		if foldIdx >= 0 {
			base[foldIdx] = foldUsageEntryInto(base[foldIdx], entry, sequence)
			dirty[foldIdx] = true
			continue
		}
		appended = append(appended, entry)
	}

	if len(base) <= maxOutboundUsageEntries && len(appended) == 0 {
		return [][]tracker.NativeUsage{base}
	}
	var delta []tracker.NativeUsage
	for i, entry := range base {
		if dirty[i] {
			delta = append(delta, entry)
		}
	}
	delta = append(delta, appended...)
	folded := foldSameBillingModeUsage(delta, sequence, maxOutboundUsageEntries)
	return chunkOutboundUsage(folded, maxOutboundUsageEntries)
}

func removeOverlappingUsage(usage []tracker.NativeUsage, overlap *tracker.UsageOverlap) ([]tracker.NativeUsage, bool) {
	if overlap == nil || len(usage) == 0 {
		return usage, false
	}
	kept := slices.DeleteFunc(slices.Clone(usage), func(entry tracker.NativeUsage) bool {
		return tracker.UsageProviderID(entry.Provider) == overlap.Provider && strings.TrimSpace(entry.Model) == overlap.Model
	})
	if len(kept) == len(usage) {
		return usage, false
	}
	return kept, true
}

func stripRejectedBatchUsage(event *tracker.NativeRunEvent, rejection *tracker.PublicationRejection) bool {
	if event == nil {
		return false
	}
	var overlap *tracker.UsageOverlap
	dropAll := false
	if rejection != nil {
		overlap = rejection.Overlap
		dropAll = rejection.Category == "event_validation" && rejection.Field == ""
	}
	if overlap != nil {
		changed := false
		for i := range event.PriorEvents {
			if after, removed := removeOverlappingUsage(event.PriorEvents[i].Data.Usage, overlap); removed {
				event.PriorEvents[i].Data.Usage = after
				event.PriorEvents[i].IdempotencyKey = event.PriorEvents[i].Data.AttemptID + ":" + strconv.FormatInt(event.PriorEvents[i].Data.Sequence, 10) + ":usage" + strconv.Itoa(len(after))
				changed = true
			}
		}
		if after, removed := removeOverlappingUsage(event.Data.Usage, overlap); removed {
			event.Data.Usage = after
			changed = true
		}
		return changed
	}
	changed := false
	for i := range event.PriorEvents {
		if len(event.PriorEvents[i].Data.Usage) == 0 {
			continue
		}
		event.PriorEvents[i].Data.Usage = nil
		event.PriorEvents[i].IdempotencyKey = event.PriorEvents[i].Data.AttemptID + ":" + strconv.FormatInt(event.PriorEvents[i].Data.Sequence, 10) + ":usage0"
		changed = true
	}
	if changed && !dropAll {
		return true
	}
	if len(event.Data.Usage) > 0 {
		event.Data.Usage = nil
		return true
	}
	return changed
}

func batchUsageCount(event *tracker.NativeRunEvent) (int, int) {
	if event == nil {
		return 0, 0
	}
	priorCount := 0
	for i := range event.PriorEvents {
		priorCount += len(event.PriorEvents[i].Data.Usage)
	}
	return len(event.Data.Usage), priorCount
}
