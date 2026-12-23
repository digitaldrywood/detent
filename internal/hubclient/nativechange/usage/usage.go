package usage

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const MaxOutboundEntries = 32

func CloneChunks(chunks [][]tracker.NativeUsage) [][]tracker.NativeUsage {
	if len(chunks) == 0 {
		return nil
	}
	cloned := make([][]tracker.NativeUsage, len(chunks))
	for i, chunk := range chunks {
		cloned[i] = slices.Clone(chunk)
	}
	return cloned
}

func SourceKey(provider, model, sourceID string) string {
	return strings.TrimSpace(provider) + "\x00" + strings.TrimSpace(model) + "\x00" + strings.TrimSpace(sourceID)
}

func CompatibleCurrency(a, b string) bool {
	return a == "" || b == "" || a == b
}

func Merge(existing []tracker.NativeUsage, entry tracker.NativeUsage) []tracker.NativeUsage {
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

func CorrectUnsourced(entries []tracker.NativeUsage, revision int64) []tracker.NativeUsage {
	corrected := slices.Clone(entries)
	folded := make([]bool, len(corrected))
	for i, entry := range entries {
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
		total = Merge([]tracker.NativeUsage{total}, entry)[0]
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
	return FoldOverlappingSourced(result, revision)
}

func FoldOverlappingSourced(entries []tracker.NativeUsage, revision int64) []tracker.NativeUsage {
	if len(entries) < 2 {
		return entries
	}
	folded := make([]bool, len(entries))
	for i := range entries {
		if folded[i] || entries[i].SourceID == "" || entries[i].From.IsZero() || entries[i].To.IsZero() {
			continue
		}
		for j := i + 1; j < len(entries); j++ {
			if folded[j] || entries[j].SourceID == "" || entries[j].From.IsZero() || entries[j].To.IsZero() {
				continue
			}
			a, b := entries[i], entries[j]
			if a.Provider != b.Provider || a.Model != b.Model || a.Currency != "" && b.Currency != "" && a.Currency != b.Currency {
				continue
			}
			if !a.From.Before(b.To) || !b.From.Before(a.To) {
				continue
			}
			entries[i] = foldEntryInto(a, b, revision)
			folded[j] = true
		}
	}
	result := entries[:0]
	for i, entry := range entries {
		if !folded[i] {
			result = append(result, entry)
		}
	}
	return result
}

func foldEntryInto(target, other tracker.NativeUsage, revision int64) tracker.NativeUsage {
	merged := target
	merged.SourceID, merged.UsageKind = "", ""
	addition := other
	addition.SourceID, addition.UsageKind = "", ""
	merged = Merge([]tracker.NativeUsage{merged}, addition)[0]
	merged.SourceID, merged.UsageKind = target.SourceID, target.UsageKind
	merged.Revision = max(target.Revision, other.Revision) + revision
	merged.From, merged.To, merged.ReportedAt = target.From, target.To, target.ReportedAt
	return merged
}

func FoldSameBillingMode(entries []tracker.NativeUsage, revision int64, limit int) []tracker.NativeUsage {
	folded, _ := FoldSameBillingModeWithMap(entries, revision, limit)
	return folded
}

func FoldSameBillingModeWithMap(entries []tracker.NativeUsage, revision int64, limit int) ([]tracker.NativeUsage, map[string]string) {
	targets := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.SourceID != "" {
			targets[SourceKey(entry.Provider, entry.Model, entry.SourceID)] = entry.SourceID
		}
	}
	if limit <= 0 || len(entries) <= limit {
		return entries, targets
	}
	result := slices.Clone(entries)
	for i := len(result) - 1; i >= 0 && len(result) > limit; i-- {
		entry := result[i]
		target := -1
		for j := range i {
			candidate := result[j]
			if candidate.Provider != entry.Provider || candidate.Model != entry.Model || candidate.BillingMode != entry.BillingMode || !CompatibleCurrency(candidate.Currency, entry.Currency) {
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
		result[target] = foldEntryInto(result[target], entry, revision)
		result = slices.Delete(result, i, i+1)
		if foldedSource != "" && targetSource != "" {
			targets[SourceKey(entry.Provider, entry.Model, foldedSource)] = targetSource
			for k, mapped := range targets {
				if mapped == foldedSource && strings.HasPrefix(k, SourceKey(entry.Provider, entry.Model, "")) {
					targets[k] = targetSource
				}
			}
		}
	}
	return result, targets
}

func ChunkOutbound(entries []tracker.NativeUsage, limit int) [][]tracker.NativeUsage {
	if len(entries) == 0 {
		return nil
	}
	if limit <= 0 || len(entries) <= limit {
		return [][]tracker.NativeUsage{entries}
	}
	chunks := make([][]tracker.NativeUsage, 0, (len(entries)+limit-1)/limit)
	for start := 0; start < len(entries); start += limit {
		end := min(start+limit, len(entries))
		chunks = append(chunks, entries[start:end])
	}
	return chunks
}

func AddedRawEntries(before, after []tracker.NativeUsage) []tracker.NativeUsage {
	var added []tracker.NativeUsage
	for _, entry := range after {
		matched := false
		for _, prev := range before {
			if prev.Provider != entry.Provider || prev.Model != entry.Model || prev.SourceID != entry.SourceID {
				continue
			}
			if entry.SourceID == "" && !CompatibleCurrency(prev.Currency, entry.Currency) {
				continue
			}
			matched = true
			delta := subtractEntry(entry, prev)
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

func subtractEntry(after, before tracker.NativeUsage) tracker.NativeUsage {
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

func BuildReasonCorrectionChunks(accepted []tracker.NativeUsage, acceptedTargets map[string]string, added []tracker.NativeUsage, startedAt, at time.Time, sequence int64) [][]tracker.NativeUsage {
	base := slices.Clone(accepted)
	dirty := make([]bool, len(base))
	var appended []tracker.NativeUsage

	for _, entry := range added {
		if entry.SourceID == "" {
			target := -1
			for j, candidate := range base {
				if candidate.SourceID == "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || !CompatibleCurrency(candidate.Currency, entry.Currency) {
					continue
				}
				if target < 0 || base[target].To.Before(candidate.To) {
					target = j
				}
			}
			if target >= 0 {
				base[target] = foldEntryInto(base[target], entry, sequence)
				dirty[target] = true
				continue
			}
			mergedIdx := -1
			for j, candidate := range base {
				if candidate.SourceID != "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || !CompatibleCurrency(candidate.Currency, entry.Currency) {
					continue
				}
				mergedIdx = j
				break
			}
			if mergedIdx >= 0 {
				updated := Merge([]tracker.NativeUsage{base[mergedIdx]}, entry)[0]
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
			if len(base) < MaxOutboundEntries {
				base = append(base, entry)
				dirty = append(dirty, true)
			} else {
				appended = append(appended, entry)
			}
			continue
		}

		targetSourceID := entry.SourceID
		if mapped, ok := acceptedTargets[SourceKey(entry.Provider, entry.Model, entry.SourceID)]; ok && mapped != "" {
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
			base[matchedIdx] = foldEntryInto(base[matchedIdx], entry, sequence)
			dirty[matchedIdx] = true
			continue
		}
		if len(base) < MaxOutboundEntries {
			base = append(base, entry)
			dirty = append(dirty, true)
			continue
		}
		foldIdx := -1
		for j, candidate := range base {
			if candidate.SourceID == "" || candidate.Provider != entry.Provider || candidate.Model != entry.Model || candidate.BillingMode != entry.BillingMode || !CompatibleCurrency(candidate.Currency, entry.Currency) {
				continue
			}
			foldIdx = j
			break
		}
		if foldIdx >= 0 {
			base[foldIdx] = foldEntryInto(base[foldIdx], entry, sequence)
			dirty[foldIdx] = true
			continue
		}
		appended = append(appended, entry)
	}

	if len(base) <= MaxOutboundEntries && len(appended) == 0 {
		return [][]tracker.NativeUsage{base}
	}
	var delta []tracker.NativeUsage
	for i, entry := range base {
		if dirty[i] {
			delta = append(delta, entry)
		}
	}
	delta = append(delta, appended...)
	folded := FoldSameBillingMode(delta, sequence, MaxOutboundEntries)
	return ChunkOutbound(folded, MaxOutboundEntries)
}

func removeOverlapping(entries []tracker.NativeUsage, overlap *tracker.UsageOverlap) ([]tracker.NativeUsage, bool) {
	if overlap == nil || len(entries) == 0 {
		return entries, false
	}
	kept := slices.DeleteFunc(slices.Clone(entries), func(entry tracker.NativeUsage) bool {
		return tracker.UsageProviderID(entry.Provider) == overlap.Provider && strings.TrimSpace(entry.Model) == overlap.Model
	})
	if len(kept) == len(entries) {
		return entries, false
	}
	return kept, true
}

func StripRejectedBatch(event *tracker.NativeRunEvent, rejection *tracker.PublicationRejection) bool {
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
			if after, removed := removeOverlapping(event.PriorEvents[i].Data.Usage, overlap); removed {
				event.PriorEvents[i].Data.Usage = after
				event.PriorEvents[i].IdempotencyKey = event.PriorEvents[i].Data.AttemptID + ":" + strconv.FormatInt(event.PriorEvents[i].Data.Sequence, 10) + ":usage" + strconv.Itoa(len(after))
				changed = true
			}
		}
		if after, removed := removeOverlapping(event.Data.Usage, overlap); removed {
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

func BatchCount(event *tracker.NativeRunEvent) (int, int) {
	if event == nil {
		return 0, 0
	}
	priorCount := 0
	for i := range event.PriorEvents {
		priorCount += len(event.PriorEvents[i].Data.Usage)
	}
	return len(event.Data.Usage), priorCount
}
