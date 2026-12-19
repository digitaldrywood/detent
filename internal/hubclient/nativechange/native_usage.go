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

func (e *nativeExecution) outboundUsageLocked(finished bool, at time.Time, sequence int64) []tracker.NativeUsage {
	raw := e.usageSourcesLocked()
	if len(raw) == 0 {
		return nil
	}
	if !finished {
		return foldOverlappingSourcedUsage(slices.Clone(raw), sequence)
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
	return usage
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
	if reflect.DeepEqual(before, e.usageSourcesLocked()) {
		return nil
	}
	at := time.Now().UTC()
	if e.scheduler != nil {
		at = e.scheduler.now().UTC()
	}
	data := e.data
	data.Sequence++
	data.Usage = e.outboundUsageLocked(true, at, data.Sequence)
	e.pending = &tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: data.AttemptID + ":" + strconv.FormatInt(data.Sequence, 10)}, Type: "run.finished", SchemaVersion: 1, Data: data}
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
			merged := a
			merged.SourceID, merged.UsageKind = "", ""
			other := b
			other.SourceID, other.UsageKind = "", ""
			merged = mergeNativeUsage([]tracker.NativeUsage{merged}, other)[0]
			merged.SourceID, merged.UsageKind = a.SourceID, a.UsageKind
			merged.Revision = max(a.Revision, b.Revision) + revision
			merged.From, merged.To, merged.ReportedAt = a.From, a.To, a.ReportedAt
			usage[i] = merged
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

// usageWithoutRejection drops the usage rows the Hub refused so the rest of
// the report, including gate and validator evidence, is still recorded.
func usageWithoutRejection(usage []tracker.NativeUsage, overlap *tracker.UsageOverlap) []tracker.NativeUsage {
	if overlap == nil {
		return nil
	}
	kept := slices.DeleteFunc(slices.Clone(usage), func(entry tracker.NativeUsage) bool {
		return tracker.UsageProviderID(entry.Provider) == overlap.Provider && strings.TrimSpace(entry.Model) == overlap.Model
	})
	if len(kept) == len(usage) {
		return nil
	}
	return kept
}
