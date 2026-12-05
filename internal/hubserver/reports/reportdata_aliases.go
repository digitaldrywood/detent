package reports

import (
	"time"

	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/diagnosticstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

const (
	MaxAnalyticsPopulation  = reportdata.MaxAnalyticsPopulation
	MaxFailureExampleLength = reportdata.MaxFailureExampleLength
)

type (
	NativeAnalyticsBucket         = reportdata.NativeAnalyticsBucket
	NativeAnalyticsLanding        = reportdata.NativeAnalyticsLanding
	NativeAnalyticsPhase          = reportdata.NativeAnalyticsPhase
	NativeAnalyticsAttempt        = reportdata.NativeAnalyticsAttempt
	NativeAnalyticsSkip           = reportdata.NativeAnalyticsSkip
	NativeAnalyticsCapacityWait   = reportdata.NativeAnalyticsCapacityWait
	NativeAnalyticsProject        = reportdata.NativeAnalyticsProject
	nativeAnalyticsActivityTiming = reportdata.NativeAnalyticsActivityTiming
	PipelineReport                = reportdata.PipelineReport
	pipelineStage                 = reportdata.PipelineStage
	AnalyticsQualityCounts        = reportdata.AnalyticsQualityCounts
	analyticsQualityBucket        = reportdata.AnalyticsQualityBucket
	AnalyticsQualityEscape        = reportdata.AnalyticsQualityEscape
	AnalyticsQuality              = reportdata.AnalyticsQuality
	qualityReturn                 = reportdata.QualityReturn
	QualityHistoryEvent           = reportdata.QualityHistoryEvent
	QualityDiscussion             = reportdata.QualityDiscussion
	AnalyticsQualityInputs        = reportdata.AnalyticsQualityInputs
	AnalyticsResidenceIssue       = reportdata.AnalyticsResidenceIssue
	AnalyticsResidenceEvent       = reportdata.AnalyticsResidenceEvent
	analyticsResidenceSpan        = reportdata.AnalyticsResidenceSpan
	AnalyticsResidenceTimeline    = reportdata.AnalyticsResidenceTimeline
	NativeFailureSignature        = reportdata.NativeFailureSignature
	NativeFailure                 = reportdata.NativeFailure
)

func NativeAnalyticsBucketIndex(at time.Time, w operatortool.AnalyticsWindow) int {
	return reportdata.NativeAnalyticsBucketIndex(at, w)
}

func SummarizePipelineTimings(timings []gate.PipelineTiming, w operatortool.AnalyticsWindow) PipelineReport {
	return reportdata.SummarizePipelineTimings(timings, w)
}

func UniquePipelineTimings(timings []gate.PipelineTiming, w operatortool.AnalyticsWindow) []gate.PipelineTiming {
	return reportdata.UniquePipelineTimings(timings, w)
}

func residencePipelineTimings(timeline AnalyticsResidenceTimeline, attempts []NativeAnalyticsAttempt) []gate.PipelineTiming {
	return reportdata.ResidencePipelineTimings(timeline, attempts)
}

func PipelineTimingPage(timings []gate.PipelineTiming, offset, limit int) operatortool.ReadPage[gate.PipelineTiming] {
	return reportdata.PipelineTimingPage(timings, offset, limit)
}

func SummarizeAnalyticsQuality(landings []NativeAnalyticsLanding, events []QualityHistoryEvent, discussions []QualityDiscussion, w operatortool.AnalyticsWindow) AnalyticsQuality {
	return reportdata.SummarizeAnalyticsQuality(landings, events, discussions, w)
}

func QualityCounts(landings []NativeAnalyticsLanding, events []QualityHistoryEvent, escapes []AnalyticsQualityEscape, from, to, observedTo time.Time) AnalyticsQualityCounts {
	return reportdata.QualityCounts(landings, events, escapes, from, to, observedTo)
}

func BuildAnalyticsResidenceTimeline(issue AnalyticsResidenceIssue, states map[string]tracker.NativeState, to time.Time) AnalyticsResidenceTimeline {
	return reportdata.BuildAnalyticsResidenceTimeline(issue, states, to)
}

func analyticsResidenceGroup(lane string, states map[string]tracker.NativeState) string {
	return reportdata.AnalyticsResidenceGroup(lane, states)
}

func summarizeAnalyticsResidence(timelines []AnalyticsResidenceTimeline, states map[string]tracker.NativeState, from, to time.Time) (operatortool.AnalyticsResidenceSummary, []operatortool.AnalyticsIssueResidence) {
	return reportdata.SummarizeAnalyticsResidence(timelines, states, from, to)
}

func FailureFirstLine(raw string) string {
	return reportdata.FailureFirstLine(raw)
}

func NormalizeFailureSignature(raw string) string {
	return reportdata.NormalizeFailureSignature(raw)
}

func FailureFromAttempt(run tracker.NativeRunData, status string) (string, string) {
	return reportdata.FailureFromAttempt(run, status)
}

func GroupNativeFailures(failures []NativeFailure) []NativeFailureSignature {
	return reportdata.GroupNativeFailures(failures)
}

func LatestNativeFailureSignature(failures []NativeFailure, partial bool) *explain.FailureSignature {
	return reportdata.LatestNativeFailureSignature(failures, partial)
}

func NativeFailureSignaturePage(signatures []NativeFailureSignature, offset, limit int) operatortool.ReadPage[NativeFailureSignature] {
	return reportdata.NativeFailureSignaturePage(signatures, offset, limit)
}

func DiagnosticNativeFailures(snapshot diagnosticstore.Snapshot, values map[string]tracker.NativeRunData, w operatortool.AnalyticsWindow) []NativeFailure {
	return reportdata.DiagnosticNativeFailures(snapshot, values, w)
}

func validAnalyticsActivity(p workflowmetrics.ActivityProfile) bool {
	return reportdata.ValidAnalyticsActivity(p)
}

func addNativeAnalyticsActivity(out *nativeAnalyticsActivityTiming, p workflowmetrics.ActivityProfile, from, to time.Time) {
	reportdata.AddNativeAnalyticsActivity(out, p, from, to)
}

func newAnalyticsResidenceFold(issue AnalyticsResidenceIssue, states map[string]tracker.NativeState, to time.Time) reportdata.AnalyticsResidenceFold {
	return reportdata.NewAnalyticsResidenceFold(issue, states, to)
}
