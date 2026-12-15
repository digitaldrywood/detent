package reportdata

import (
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

const MaxAnalyticsPopulation = 1000

type NativeAnalyticsBucket struct {
	LaneResidence               operatortool.AnalyticsResidenceSummary `json:"lane_residence"`
	ProviderCapacityWaitSeconds float64                                `json:"provider_capacity_wait_seconds"`
	From                        time.Time                              `json:"from"`
	To                          time.Time                              `json:"to"`
	Shipped                     int                                    `json:"shipped"`
	Sessions                    int                                    `json:"sessions"`
	Tokens                      int64                                  `json:"tokens"`
	Cost                        float64                                `json:"cost_usd"`
	Activity                    NativeAnalyticsActivityTiming          `json:"activity"`
	QueueSeconds                float64                                `json:"queue_seconds"`
}

type NativeAnalyticsLanding struct {
	ChangeID   string                   `json:"change_id"`
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	Landing    tracker.ChangeLanding    `json:"landing"`
}

type NativeAnalyticsPhase struct {
	Name           string  `json:"name"`
	Count          int     `json:"count"`
	Seconds        float64 `json:"seconds"`
	AverageSeconds float64 `json:"average_seconds"`
}

type NativeAnalyticsAttempt struct {
	Pipeline            []gate.PipelineTiming `json:"pipeline,omitempty"`
	PipelineDropped     int                   `json:"pipeline_dropped,omitempty"`
	ActivityRaw         string                `json:"-"`
	publicActivity      bool
	UsageRowsObserved   int                              `json:"usage_rows_observed"`
	Identity            agentidentity.Identity           `json:"identity,omitzero"`
	Landing             *tracker.NativeLandingReceipt    `json:"landing,omitempty"`
	AttemptID           string                           `json:"attempt_id"`
	WorkItemID          string                           `json:"work_item_id"`
	Status              string                           `json:"status"`
	StartedAt           time.Time                        `json:"started_at"`
	ObservedAt          time.Time                        `json:"observed_at"`
	Phases              []tracker.NativePhase            `json:"phases"`
	Activity            *workflowmetrics.ActivityProfile `json:"activity,omitempty"`
	ActivityUnavailable string                           `json:"activity_unavailable,omitempty"`
}

type NativeAnalyticsSkip struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

type NativeAnalyticsOutcome struct {
	Shipped            int      `json:"shipped"`
	CostPerShipped     *float64 `json:"cost_per_shipped_usd,omitempty"`
	TokensPerShipped   *float64 `json:"tokens_per_shipped,omitempty"`
	PopulationObserved int      `json:"population_observed"`
	PopulationTotal    *int     `json:"population_total,omitempty"`
	Clipped            bool     `json:"clipped"`
}

type NativeAnalyticsCapacityWait struct {
	Source               string    `json:"source"`
	Coverage             string    `json:"coverage"`
	ClaimsObserved       int       `json:"claims_observed"`
	IntervalsObserved    int       `json:"intervals_observed"`
	IntervalsUnavailable int       `json:"intervals_unavailable"`
	Seconds              float64   `json:"seconds"`
	SourceAt             time.Time `json:"source_at"`
	Partial              bool      `json:"partial"`
}

type NativeAnalyticsProject struct {
	PopulationCursors    map[string]string                             `json:"population_cursors,omitempty"`
	PipelineTimings      []gate.PipelineTiming                         `json:"-"`
	AllAttempts          []NativeAnalyticsAttempt                      `json:"-"`
	AllLandings          []NativeAnalyticsLanding                      `json:"-"`
	Failures             []NativeFailure                               `json:"-"`
	Pipeline             PipelineReport                                `json:"pipeline"`
	PipelineReceipts     operatortool.ReadPage[gate.PipelineTiming]    `json:"pipeline_receipts"`
	Quality              AnalyticsQuality                              `json:"quality"`
	FailureSignatures    operatortool.ReadPage[NativeFailureSignature] `json:"failure_signatures"`
	LaneResidence        operatortool.AnalyticsResidence               `json:"lane_residence"`
	BlockedNights        []operatortool.AnalyticsBlockedNight          `json:"blocked_nights"`
	ProviderCapacityWait NativeAnalyticsCapacityWait                   `json:"provider_capacity_wait"`
	ProjectID            string                                        `json:"project_id"`
	Source               string                                        `json:"source"`
	SourceAt             time.Time                                     `json:"source_at"`
	Window               operatortool.AnalyticsWindow                  `json:"window"`
	Digest               []NativeAnalyticsBucket                       `json:"digest"`
	Efficiency           []NativeAnalyticsPhase                        `json:"efficiency"`
	CostPerOutcome       NativeAnalyticsOutcome                        `json:"cost_per_outcome"`
	Landings             operatortool.ReadPage[NativeAnalyticsLanding] `json:"landings"`
	Attempts             operatortool.ReadPage[NativeAnalyticsAttempt] `json:"attempts"`
	Activity             NativeAnalyticsActivity                       `json:"activity"`
	QueueTime            operatortool.AnalyticsQueue                   `json:"queue_time"`
	SkipReasons          []NativeAnalyticsSkip                         `json:"skip_reasons"`
	PopulationLimit      int                                           `json:"population_limit"`
	AttemptsObserved     int                                           `json:"attempts_observed"`
	DecisionsObserved    int                                           `json:"decisions_observed"`
	UsageRowsObserved    int                                           `json:"usage_rows_observed"`
	Partial              bool                                          `json:"partial"`
	Unavailable          []string                                      `json:"unavailable"`
}

func NativeAnalyticsBucketIndex(at time.Time, w operatortool.AnalyticsWindow) int {
	if at.Before(w.From) || !at.Before(w.To) {
		return -1
	}
	return int(at.Sub(w.From) / w.Bucket)
}

func CapacityInterval(prior, claim *tracker.NativeSchedulerDecision, start, finish time.Time) bool {
	return prior != nil && claim != nil && prior.Source == "native_provider_capacity" && prior.Outcome == "skipped" && claim.Source == "native_claim" && claim.Outcome == "claimed" && prior.RunnerID == claim.RunnerID && prior.WorkItemRevision > 0 && prior.WorkItemRevision == claim.WorkItemRevision && prior.At.Equal(start) && claim.At.Equal(finish) && finish.After(start)
}
