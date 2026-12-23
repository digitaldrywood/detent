package reports

import (
	"cmp"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

type reportsRatio struct{ part, total int }

func (r reportsRatio) percent() *float64 {
	if r.total == 0 {
		return nil
	}
	return new(100 * float64(r.part) / float64(r.total))
}

// mergeReportsUnavailable keeps a source unavailable when no project
// recorded it, and a population incomplete when any project's was.
func mergeReportsUnavailable[T any](items []T, keys func(T) []string) []string {
	counts := map[string]int{}
	for _, item := range items {
		seen := map[string]bool{}
		for _, key := range keys(item) {
			if !seen[key] {
				seen[key] = true
				counts[key]++
			}
		}
	}
	out := []string{}
	for key, count := range counts {
		if count == len(items) || strings.Contains(key, "complete") || strings.Contains(key, "partial") {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

func mergeDurations(durations ...operatortool.AnalyticsDuration) operatortool.AnalyticsDuration {
	var samples []float64
	for _, d := range durations {
		if len(d.Histogram) > 0 {
			return mergeHistogramDurations(durations...)
		}
		samples = append(samples, d.Samples...)
	}
	return reportdata.SampledDuration(samples)
}

func mergeLaneDurations(groups ...[]operatortool.AnalyticsLaneDuration) []operatortool.AnalyticsLaneDuration {
	byLane := map[string][]operatortool.AnalyticsDuration{}
	group := map[string]string{}
	for _, lanes := range groups {
		for _, lane := range lanes {
			byLane[lane.Lane] = append(byLane[lane.Lane], lane.AnalyticsDuration)
			group[lane.Lane] = lane.Group
		}
	}
	out := []operatortool.AnalyticsLaneDuration{}
	for lane, durations := range byLane {
		out = append(out, operatortool.AnalyticsLaneDuration{Lane: lane, Group: group[lane], AnalyticsDuration: mergeDurations(durations...)})
	}
	slices.SortFunc(out, func(a, b operatortool.AnalyticsLaneDuration) int { return strings.Compare(a.Lane, b.Lane) })
	return out
}

func mergeReportsCompletion(items []reportsCompletion) reportsCompletion {
	out := reportsCompletion{}
	var lanes [][]operatortool.AnalyticsLaneDuration
	var system, lead, working []operatortool.AnalyticsDuration
	for _, c := range items {
		out.Done += c.Done
		out.Shipped += c.Shipped
		out.Cancelled += c.Cancelled
		out.Cost += c.Cost
		out.Partial = out.Partial || c.Partial
		out.perIssue = append(out.perIssue, c.perIssue...)
		lanes = append(lanes, c.Lanes)
		system, lead, working = append(system, c.System), append(lead, c.Lead), append(working, c.Working)
	}
	out.Lanes = mergeLaneDurations(lanes...)
	out.System, out.Lead, out.Working = mergeDurations(system...), mergeDurations(lead...), mergeDurations(working...)
	if len(out.perIssue) > 0 {
		spread := reportdata.Duration(slices.Clone(out.perIssue))
		out.CostP50, out.CostP90 = &spread.P50Seconds, &spread.P90Seconds
	}
	return out
}

func mergeReportsOpenWork(reports []HostedReportsReport) ReportsOpenWork {
	out := ReportsOpenWork{Items: []operatortool.AnalyticsAging{}}
	previous, complete := 0, true
	for _, r := range reports {
		out.Count += r.OpenWork.Count
		out.Held += r.OpenWork.Held
		out.Stuck += r.OpenWork.Stuck
		out.Items = append(out.Items, r.OpenWork.Items...)
		if r.OpenWork.PreviousStuck == nil {
			complete = false
		} else {
			previous += *r.OpenWork.PreviousStuck
		}
	}
	if complete {
		out.PreviousStuck = &previous
	}
	out.Items = reportsAgingTop(out.Items, reportsOpenWorkRows)
	return out
}

func reportsAgingTop(items []operatortool.AnalyticsAging, limit int) []operatortool.AnalyticsAging {
	slices.SortFunc(items, func(a, b operatortool.AnalyticsAging) int {
		return cmp.Or(cmp.Compare(b.Hours, a.Hours), strings.Compare(a.WorkItemID, b.WorkItemID))
	})
	return items[:min(len(items), limit)]
}

func mergeReportsAnalytics(projects []NativeAnalyticsProject, w operatortool.AnalyticsWindow) NativeAnalyticsProject {
	out := NativeAnalyticsProject{
		ProjectID:   ReportsAllProjects,
		Source:      projects[0].Source,
		Window:      w,
		Digest:      []NativeAnalyticsBucket{},
		Efficiency:  []NativeAnalyticsPhase{},
		SkipReasons: []NativeAnalyticsSkip{},
		Unavailable: mergeReportsUnavailable(projects, func(p NativeAnalyticsProject) []string { return p.Unavailable }),
		Pipeline:    PipelineReport{Stages: []pipelineStage{}},
		Quality:     mergeReportsQuality(projects),
		LaneResidence: operatortool.AnalyticsResidence{
			Source:   projects[0].LaneResidence.Source,
			Coverage: projects[0].LaneResidence.Coverage,
		},
	}
	residence := &out.LaneResidence
	var lanes [][]operatortool.AnalyticsLaneDuration
	var system, held, lead, queue []operatortool.AnalyticsDuration
	causes := map[[2]string]int{}
	signatures := []NativeFailureSignature{}
	for _, p := range projects {
		out.Partial = out.Partial || p.Partial
		r := p.LaneResidence
		residence.Partial = residence.Partial || r.Partial
		residence.IssuesObserved += r.IssuesObserved
		residence.EventsObserved += r.EventsObserved
		residence.Aging.Items = append(residence.Aging.Items, r.Aging.Items...)
		lanes = append(lanes, r.Lanes)
		system, held, lead, queue = append(system, r.SystemTotal), append(held, r.HeldTotal), append(lead, r.LeadTotal), append(queue, r.QueueTotal)
		for _, cause := range r.ReworkCauses {
			causes[[2]string{cause.FromState, cause.ReasonDetail}] += cause.Count
		}
		signatures = append(signatures, p.FailureSignatures.Items...)
	}
	residence.Lanes = mergeLaneDurations(lanes...)
	residence.SystemTotal, residence.HeldTotal, residence.LeadTotal, residence.QueueTotal = mergeDurations(system...), mergeDurations(held...), mergeDurations(lead...), mergeDurations(queue...)
	residence.Aging.Items = reportsAgingTop(residence.Aging.Items, MaxAnalyticsPopulation)
	residence.Issues.Items = []operatortool.AnalyticsIssueResidence{}
	residence.ReworkCauses = []operatortool.AnalyticsReworkCause{}
	for key, count := range causes {
		residence.ReworkCauses = append(residence.ReworkCauses, operatortool.AnalyticsReworkCause{FromState: key[0], ReasonDetail: key[1], Count: count})
	}
	slices.SortFunc(residence.ReworkCauses, func(a, b operatortool.AnalyticsReworkCause) int {
		return cmp.Or(strings.Compare(a.FromState, b.FromState), strings.Compare(a.ReasonDetail, b.ReasonDetail))
	})
	slices.SortStableFunc(signatures, func(a, b NativeFailureSignature) int { return cmp.Compare(b.Count, a.Count) })
	out.FailureSignatures.Items = signatures
	out.Landings.Items = []NativeAnalyticsLanding{}
	out.Attempts.Items = []NativeAnalyticsAttempt{}
	return out
}

func mergeReportsQuality(projects []NativeAnalyticsProject) AnalyticsQuality {
	out := AnalyticsQuality{Source: projects[0].Quality.Source, Coverage: projects[0].Quality.Coverage, Unavailable: mergeReportsUnavailable(projects, func(p NativeAnalyticsProject) []string { return p.Quality.Unavailable })}
	out.AnalyticsQualityCounts = mergeQualityCounts(func(yield func(AnalyticsQualityCounts) bool) {
		for _, p := range projects {
			if !yield(p.Quality.AnalyticsQualityCounts) {
				return
			}
		}
	})
	for _, p := range projects {
		out.Partial = out.Partial || p.Quality.Partial
		out.Occurrences.Items = append(out.Occurrences.Items, p.Quality.Occurrences.Items...)
	}
	buckets := projects[0].Quality.Buckets
	out.Buckets = make([]analyticsQualityBucket, 0, len(buckets))
	for i, bucket := range buckets {
		merged := analyticsQualityBucket{From: bucket.From, To: bucket.To}
		merged.AnalyticsQualityCounts = mergeQualityCounts(func(yield func(AnalyticsQualityCounts) bool) {
			for _, p := range projects {
				if i < len(p.Quality.Buckets) && !yield(p.Quality.Buckets[i].AnalyticsQualityCounts) {
					return
				}
			}
		})
		out.Buckets = append(out.Buckets, merged)
	}
	if out.Partial {
		out.ReworkPercent, out.EscapePercent = nil, nil
		for i := range out.Buckets {
			out.Buckets[i].ReworkPercent, out.Buckets[i].EscapePercent = nil, nil
		}
	}
	if out.Occurrences.Items == nil {
		out.Occurrences.Items = []AnalyticsQualityEscape{}
	}
	return out
}

func mergeQualityCounts(counts func(func(AnalyticsQualityCounts) bool)) AnalyticsQualityCounts {
	out := AnalyticsQualityCounts{Causes: map[string]int{}}
	for c := range counts {
		out.WorkedItems += c.WorkedItems
		out.ReworkedItems += c.ReworkedItems
		out.LandedVersions += c.LandedVersions
		out.EscapedVersions += c.EscapedVersions
		out.Escapes += c.Escapes
		out.Infrastructure += c.Infrastructure
		out.InfraReturns += c.InfraReturns
		out.Pending += c.Pending
		for cause, count := range c.Causes {
			out.Causes[cause] += count
		}
	}
	out.ReworkPercent = reportsRatio{out.ReworkedItems, out.WorkedItems}.percent()
	out.EscapePercent = reportsRatio{out.EscapedVersions, out.LandedVersions}.percent()
	return out
}

// WithoutPriorPeriod drops the window before the report's, for a read that
// asked for no comparison.
func WithoutPriorPeriod(report HostedReportsReport) HostedReportsReport {
	report.Previous = reportsCompletion{Lanes: []operatortool.AnalyticsLaneDuration{}}
	report.Prior = reportsPrior{LaneSeconds: map[string]float64{}}
	report.PriorCost, report.PriorFirst, report.PriorFailed, report.OpenWork.PreviousStuck = nil, nil, nil, nil
	report.PriorRecorded = false
	for i := range report.Series {
		report.Series[i].PriorDone = 0
		report.Series[i].PriorShipped = 0
	}
	return report
}
