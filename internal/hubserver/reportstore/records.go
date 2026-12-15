package reportstore

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrPopulationExceeded = errors.New("report population exceeds its bounded read limit")

type Filter struct {
	Labels     []string
	Priorities []int
	Types      []string
	FiledBy    []string
	Runners    []string
	Models     []string
	Stages     []string
}

type OverviewQuery struct {
	Projects          []tracker.ProjectID
	Principal         string
	ActivityWorkItems []tracker.NativeWorkItemID
	AttemptIDs        []string
	AttemptIDsKnown   bool
	TransitionsOnly   bool
	ToState           string
	From              time.Time
	Split             time.Time
	To                time.Time
	Filter            Filter
	Limit             int
}

type OverviewFact struct {
	ProjectID                   tracker.ProjectID
	WorkItemID                  tracker.NativeWorkItemID
	Title                       string
	CreatedAt                   time.Time
	State                       string
	FilerOriginKnown            bool
	FilerEventID                string
	FilerKnown                  bool
	FilerKind                   string
	FilerID                     string
	CompletedAt                 *time.Time
	CompletedEventID            string
	CompletedActorKnown         bool
	CompletedState              string
	CompletedKind               string
	CompletedID                 string
	CompletedName               string
	PreviousCompletedAt         *time.Time
	PreviousCompletedEventID    string
	PreviousCompletedActorKnown bool
	PreviousCompletedState      string
	PreviousCompletedKind       string
	PreviousCompletedName       string
	PreviousCompletedID         string
	PreviousCycleSeconds        *float64
	CycleSeconds                *float64
	Worked                      bool
	PreviousWorked              bool
	Reworked                    bool
	PreviousReworked            bool
	ChangesLanded               bool
	PreviousChangesLanded       bool
	ActivityObserved            bool
}

type Facets struct {
	Labels      []string
	FiledBy     []Facet
	Runners     []Facet
	Models      []string
	Stages      []string
	Unavailable []string
}

type Facet struct {
	ID   string
	Name string
}

type AttemptQuery struct {
	Projects  []tracker.ProjectID
	Principal string
	From      time.Time
	To        time.Time
	Filter    Filter
	Limit     int
}

type AttemptFact struct {
	EventID         string
	OutcomeAt       time.Time
	ProjectID       tracker.ProjectID
	WorkItemID      tracker.NativeWorkItemID
	AttemptID       string
	RunnerID        string
	RunnerName      string
	Status          string
	StartedAt       time.Time
	UpdatedAt       time.Time
	Role            string
	Model           string
	Effort          string
	DurationSeconds float64
	ProjectionKnown bool
	Failed          bool
	FailureClass    string
	FailureKind     string
	LandingReceipt  bool
	Landed          bool
	LandingChangeID string
}

type WorkflowEvent struct {
	ID        string
	VersionID string
	At        time.Time
	Type      string
	FromState string
	ToState   string
	Class     Class
}

type HistoryIssue struct {
	WorkItemID   tracker.NativeWorkItemID
	CreatedAt    time.Time
	InitialState string
	Events       []WorkflowEvent
}

type ProjectHistory struct {
	ProjectID tracker.ProjectID
	States    []tracker.NativeState
	Issues    []HistoryIssue
}

type HistoryReader interface {
	ReadHistory(context.Context, OverviewQuery) ([]ProjectHistory, error)
}

type HistoryEventCursor struct {
	After   int64
	Through int64
}

type HistoryEventPage struct {
	Events    []WorkflowEvent
	After     int64
	Examined  int
	Exhausted bool
}

type HistoryIssuePageReader interface {
	ReadHistoryIssueEvents(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, HistoryEventCursor, int) (HistoryEventPage, error)
}

type LandingFact struct {
	ProjectID  tracker.ProjectID
	WorkItemID tracker.NativeWorkItemID
	ChangeID   string
	At         time.Time
	Attempts   int
	Complete   bool
	VersionID  string
	HeadSHA    string
	MergeSHA   string
	BaseRef    string
}

type EscapeProjection struct {
	OccurrenceID  string
	Kind          string
	Cause         string
	ObservedAt    time.Time
	InstanceID    string
	HumanOverride bool
}

type EscapeFact struct {
	EscapeProjection
	ProjectID  tracker.ProjectID
	WorkItemID tracker.NativeWorkItemID
	ChangeID   string
	VersionID  string
	CreatedAt  time.Time
	ActorKind  string
	ActorID    string
}

type QualityReader interface {
	ReadEscapeFacts(context.Context, OverviewQuery) ([]EscapeFact, error)
}

type LandingReader interface {
	ReadLandingFacts(context.Context, OverviewQuery) ([]LandingFact, error)
}

type OpenQuery struct {
	Projects  []tracker.ProjectID
	Principal string
	At        time.Time
	Filter    Filter
	Limit     int
}

type OpenFact struct {
	ProjectID     tracker.ProjectID
	WorkItemID    tracker.NativeWorkItemID
	Title         string
	State         string
	Terminal      bool
	EnteredAt     *time.Time
	FirstWorkedAt *time.Time
}

type OpenReader interface {
	ReadOpenFacts(context.Context, OpenQuery) ([]OpenFact, error)
}

type AttemptReader interface {
	ReadAttemptFacts(context.Context, AttemptQuery) ([]AttemptFact, error)
}

type CostKey struct {
	ProjectID  tracker.ProjectID
	WorkItemID tracker.NativeWorkItemID
	From       time.Time
	To         time.Time
}

type CostReader interface {
	ReadIssueCosts(context.Context, []CostKey) (map[CostKey]float64, error)
}

type UsageFact struct {
	ProjectID   tracker.ProjectID
	WorkItemID  tracker.NativeWorkItemID
	AttemptID   string
	Period      time.Time
	Provider    string
	Model       string
	Input       int64
	CachedInput int64
	Output      int64
	Cost        float64
	Currency    string
	RunnerID    string
	RunnerName  string
}

type UsageRecord struct {
	OrganizationID tracker.OrganizationID
	UsageFact
	UpdatedAt time.Time
}

type UsageReader interface {
	ReadReportUsage(context.Context, OverviewQuery) ([]UsageFact, error)
}

type Reader interface {
	ReadOverviewFacts(context.Context, OverviewQuery) ([]OverviewFact, error)
	ReadFacets(context.Context, []tracker.ProjectID, time.Time, time.Time, string, int) (Facets, error)
	HasPriorData(context.Context, []tracker.ProjectID, time.Time, string) (bool, error)
}

type PriorProjectReader interface {
	HasPriorProjects(context.Context, []tracker.ProjectID, time.Time) (bool, error)
}

type UsageCoverageReader interface {
	ReadReportUsageCoverage(context.Context, OverviewQuery) (bool, error)
}

type AttemptUsageTotal struct {
	Provider, Model                           string
	Input, CachedInput, Output                int64
	ReportedCost                              *float64
	InputPrice, CachedInputPrice, OutputPrice float64
}

type AttemptUsage struct {
	PricingUnavailable               bool `json:"-"`
	EventSequence                    int64
	Termination                      bool
	ReplayEventID, ReplayEventSHA256 string
	OrganizationID                   tracker.OrganizationID
	ProjectID                        tracker.ProjectID
	WorkItemID                       tracker.NativeWorkItemID
	AttemptID, LeaseID               string
	FencingToken, Sequence           int64
	ReceivedAt                       time.Time
	Currency                         string
	Totals                           []AttemptUsageTotal
	Historical                       []billingstore.CostObservation
}

type UsageWriter interface {
	RecordAttemptUsage(context.Context, AttemptUsage) error
	RefreshReportUsage(context.Context, []billingstore.CostObservation) error
}

const AnalyticsAttemptLimit = 1000

type AnalyticsAttemptCursor struct {
	StartedAt time.Time `json:"started_at"`
	Submicro  int16     `json:"submicro"`
	ID        string    `json:"id"`
}

type AnalyticsAttemptQuery struct {
	RunnerIDs       []string
	StartedInWindow bool
	OldestFirst     bool
	ProjectID       tracker.ProjectID
	Principal       string
	RunnerID        string
	From            time.Time
	To              time.Time
	After           AnalyticsAttemptCursor
	Limit           int
}

type AnalyticsAttemptRow struct {
	Role       *string
	ProjectID  tracker.ProjectID
	WorkItemID tracker.NativeWorkItemID
	AttemptID  string
	Status     string
	StartedAt  time.Time
	UpdatedAt  time.Time
}

type AnalyticsAttemptPage struct {
	Items    []AnalyticsAttemptRow
	Examined int
	Next     AnalyticsAttemptCursor
	Partial  bool
}

type AnalyticsAttemptReader interface {
	ReadAnalyticsAttemptPage(context.Context, AnalyticsAttemptQuery) (AnalyticsAttemptPage, error)
}

type AnalyticsUsageCursor struct {
	Period    time.Time `json:"period"`
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	AttemptID string    `json:"attempt_id"`
	Source    int16     `json:"source"`
	SourceKey string    `json:"source_key"`
	Origin    string    `json:"origin,omitempty"`
}

type AnalyticsUsageQuery struct {
	ProjectID tracker.ProjectID
	Principal string
	From      time.Time
	To        time.Time
	After     AnalyticsUsageCursor
	Limit     int
}

type AnalyticsUsagePage struct {
	Items                   []UsageFact
	Examined                int
	Next                    AnalyticsUsageCursor
	Partial                 bool
	ContinuationUnavailable bool
}

type AnalyticsUsageReader interface {
	ReadAnalyticsUsagePage(context.Context, AnalyticsUsageQuery) (AnalyticsUsagePage, error)
}

type CohortReader interface {
	ReadCohortWorkItems(context.Context, OverviewQuery) ([]tracker.NativeWorkItemID, error)
}

type UsageReplay struct {
	Usage      AttemptUsage
	Projection EventProjection
}

type UsageReplayWriter interface {
	ReplayAttemptUsage(context.Context, UsageReplay) (bool, error)
}

type PendingUsageAttempt struct {
	ProjectID          tracker.ProjectID
	WorkItemID         tracker.NativeWorkItemID
	AttemptID          string
	AfterEventSequence int64
}

type UsageReplayReader interface {
	NextPendingUsageAttempt(context.Context, tracker.ProjectID, string) (PendingUsageAttempt, error)
}

type ShippedRollup struct {
	ProjectID   tracker.ProjectID
	Shipped1h   int
	Shipped4h   int
	Shipped24h  int
	RefreshedAt time.Time
}

type ReportProjectMeta struct {
	ProjectID tracker.ProjectID
	CreatedAt time.Time
}

type RollupCoverage struct {
	ProjectID   tracker.ProjectID
	CoveredFrom time.Time
	CoveredTo   time.Time
	RefreshedAt time.Time
}

const CycleHistogramBuckets = 16

var CycleHistogramUpperBounds = [CycleHistogramBuckets]float64{
	60, 180, 600, 1200, 1800, 3600, 7200, 14400,
	28800, 43200, 86400, 172800, 259200, 604800, 1209600, 2592000,
}

func CycleHistogramIndex(seconds float64) int {
	if seconds < 0 {
		seconds = 0
	}
	for i, bound := range CycleHistogramUpperBounds {
		if seconds <= bound {
			return i
		}
	}
	return CycleHistogramBuckets - 1
}

func CycleHistogramQuantile(counts [CycleHistogramBuckets]int, q float64) float64 {
	total := 0
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	target := q * float64(total)
	cum := 0
	prevBound := 0.0
	for i, c := range counts {
		cum += c
		bound := CycleHistogramUpperBounds[i]
		if float64(cum) >= target && c > 0 {
			frac := (target - float64(cum-c)) / float64(c)
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			return prevBound + frac*(bound-prevBound)
		}
		prevBound = bound
	}
	return CycleHistogramUpperBounds[CycleHistogramBuckets-1]
}

type HourlyRollup struct {
	ProjectID              tracker.ProjectID
	BucketStart            time.Time
	FiledCount             int
	FiledPeople            int
	FiledAgents            int
	FiledAutomation        int
	FiledUnknown           int
	CompletedCount         int
	CancelledCount         int
	ChangesLanded          int
	WorkedCount            int
	ReworkedCount          int
	FailedAttempts         int
	FailedInfra            int
	FailedIssue            int
	Tokens                 int64
	InputTokens            int64
	CachedTokens           int64
	CostMicros             int64
	UsageComplete          bool
	CompletionCostMicros   int64
	CompletionCostComplete bool
	CycleSecondsSum        float64
	CycleSecondsCount      int
	CycleHistogram         [CycleHistogramBuckets]int
}

type HourlyActor struct {
	ProjectID      tracker.ProjectID
	BucketStart    time.Time
	ActorKind      string
	ActorID        string
	ActorName      string
	CompletedCount int
}

type ActorSummary struct {
	ActorKind     string
	ActorID       string
	ActorName     string
	CurrentCount  int
	PreviousCount int
}

type RollupReader interface {
	ListReportShippedRollups(context.Context, []tracker.ProjectID) ([]ShippedRollup, error)
	ListActiveReportProjects(context.Context, int) ([]tracker.ProjectID, error)
	ListActiveReportProjectMeta(context.Context, int) ([]ReportProjectMeta, error)
	ListReportRollupCoverage(context.Context, []tracker.ProjectID) ([]RollupCoverage, error)
	QueryReportRollups(context.Context, []tracker.ProjectID, time.Time, time.Time, time.Time, time.Duration) ([]HourlyRollup, error)
	QueryReportActorsSummary(context.Context, []tracker.ProjectID, time.Time, time.Time, time.Time) ([]ActorSummary, error)
}

type RollupWriter interface {
	RefreshReportShippedRollup(context.Context, tracker.ProjectID, time.Time) error
	ReplaceReportHourlyRollups(context.Context, tracker.ProjectID, time.Time, time.Time, []HourlyRollup, []HourlyActor, time.Time, time.Time, time.Time) (bool, error)
}

const (
	EventFactCompactionAge          = time.Hour
	EventFactCompactionAttemptBatch = 64
	EventFactCompactionEventBatch   = 500
)

type EventFactCompactionWriter interface {
	PruneSupersededReportEventFacts(ctx context.Context, cutoff time.Time, attemptLimit, eventLimit int) (int64, error)
}

const MaxBlockedDaysIssueLimit = 5000

type BlockedDaysQuery struct {
	Projects  []tracker.ProjectID
	Principal string
	From      time.Time
	To        time.Time
	Filter    Filter
	Limit     int
}

type BlockedDayCount struct {
	Date   string
	Issues int
}

type ProjectBlockedDays struct {
	ProjectID tracker.ProjectID
	Days      []BlockedDayCount
}

type BlockedDaysReader interface {
	ReadBlockedDays(ctx context.Context, query BlockedDaysQuery) ([]ProjectBlockedDays, error)
}

func PruneSupersededEvents(ctx context.Context, writer any, now time.Time) error {
	_, err := PruneSupersededEventsBudget(ctx, writer, now, EventFactCompactionEventBatch)
	return err
}

func PruneSupersededEventsBudget(ctx context.Context, writer any, now time.Time, limit int) (int64, error) {
	compactor, ok := writer.(EventFactCompactionWriter)
	if !ok || limit <= 0 {
		return 0, nil
	}
	eventLimit := min(limit, EventFactCompactionEventBatch)
	attemptLimit := min(limit, EventFactCompactionAttemptBatch)
	return compactor.PruneSupersededReportEventFacts(ctx, now.Add(-EventFactCompactionAge), attemptLimit, eventLimit)
}
