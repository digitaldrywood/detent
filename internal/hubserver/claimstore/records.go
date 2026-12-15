package claimstore

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var ErrInvalidWorkspaceItem = errors.New("workspace item association is invalid")
var ErrInvalidCandidateFact = errors.New("claim candidate fact is invalid")
var ErrInvalidCandidateQuery = errors.New("claim candidate query is invalid")

type WorkspaceItem struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	WorkItemID     tracker.NativeWorkItemID
	WorkspaceID    string
	CreatedAt      time.Time
	ClosedAt       *time.Time
}

type CandidateQuery struct {
	LegacyPlanStop            string
	ProjectID                 tracker.ProjectID
	Scope                     string
	WorkItemID                tracker.NativeWorkItemID
	WorkItemIDs               []tracker.NativeWorkItemID
	States                    []string
	Authors                   []string
	Repositories              []string
	Assignees                 []string
	IncludeLabels             []string
	ExcludeLabels             []string
	WorkspaceLane             bool
	RunnerSelection           bool
	IncludeAssigned           bool
	RunnerID                  string
	PrioritizeUnblockers      bool
	StatePriority             []string
	LabelPriority             []string
	AvailableAt               time.Time
	After                     CandidateCursor
	AfterWorkItemID           tracker.NativeWorkItemID
	IncludeLeasedAnchor       bool
	ExcludeSatisfiedAnchor    bool
	IncludeUnclassifiedSource bool
	IncludeRecordedRecovery   bool
	Limit                     int
}

type CandidateCursor struct {
	Priority       int64
	StateRank      int64
	LabelRank      int64
	AgingBoost     int64
	LandingRank    int64
	LaneRank       int64
	UnblockerRank  int64
	Rank           string
	Created        time.Time
	WorkItemID     tracker.NativeWorkItemID
	SourceRevision int64
}

type SelectionCursor struct {
	OrganizationID tracker.OrganizationID
	RunnerID       string
	ProjectID      tracker.ProjectID
	SourceRevision string
	Position       CandidateCursor
	Revision       int64
}

type Candidate struct {
	OrganizationID     tracker.OrganizationID
	ProjectID          tracker.ProjectID
	WorkItemID         tracker.NativeWorkItemID
	ID                 int64
	Revision           int64
	Number             int64
	State              string
	Author             string
	Repository         string
	Assignees          []string
	Labels             []string
	Rank               string
	Priority           int64
	StateRank          int64
	LabelRank          int64
	AgingBoost         int64
	LandingRank        int64
	LaneRank           int64
	CreatedAt          time.Time
	DispatchWaitSince  *time.Time
	Unblockers         int64
	UnblockerRank      int64
	SourceUnclassified bool
}

type CandidatePage struct {
	Items []Candidate
	Next  CandidateCursor
}

type RankedShortlistCursor struct {
	PreferredRank int64
	ProjectRank   int64
	LaneRank      int64
	Priority      int64
	AgingBoost    int64
	Created       time.Time
	StateRank     int64
	LabelRank     int64
	UnblockerRank int64
	Rank          string
	ProjectID     tracker.ProjectID
	WorkItemID    tracker.NativeWorkItemID
}

type RankedShortlistQuery struct {
	RunnerID                string
	TargetCandidate         *Candidate
	ExcludeTargetProject    bool
	RankCutoffOnly          bool
	States                  []string
	Authors                 []string
	Repositories            []string
	Assignees               []string
	IncludeLabels           []string
	ExcludeLabels           []string
	IncludeAssigned         bool
	PrioritizeUnblockers    bool
	StatePriority           []string
	LabelPriority           []string
	AvailableAt             time.Time
	IncludeRecordedRecovery bool
	After                   RankedShortlistCursor
	Limit                   int
}

type RankedCandidate struct {
	Candidate
	ProjectRank int
	Preferred   bool
}

type RankedShortlistPage struct {
	Items []RankedCandidate
	Next  RankedShortlistCursor
}

type WorkItemFacts struct {
	OrganizationID    tracker.OrganizationID
	ProjectID         tracker.ProjectID
	WorkItemID        tracker.NativeWorkItemID
	Author            string
	Repository        string
	Assignees         []string
	DispatchWaitSince *time.Time
}

type QueueListCursor struct {
	Stage       int
	Priority    int64
	RankMissing int
	Rank        string
	Created     time.Time
	Number      int64
	WorkItemID  tracker.NativeWorkItemID
}

type QueueListQuery struct {
	Unqueued                                bool
	ProjectID                               tracker.ProjectID
	Scope                                   string
	IdentifierOrder                         bool
	After                                   QueueListCursor
	Principal                               string
	States, Labels, Assignees, Repositories []string
	Priorities                              []int64
	Limit                                   int
}

type QueueListRow struct {
	ID, Revision int64
	Entry        QueueEntry
	Position     QueueListCursor
	Matches      bool
}

type QueueEntry struct {
	OrganizationID    tracker.OrganizationID
	ProjectID         tracker.ProjectID
	WorkItemID        tracker.NativeWorkItemID
	Scope             string
	State             string
	Rank              string
	Priority          *int64
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DispatchWaitSince *time.Time
}

func (e *QueueEntry) Touch(at time.Time) {
	for _, floor := range []time.Time{e.CreatedAt, e.UpdatedAt} {
		if at.Before(floor) {
			at = floor
		}
	}
	e.UpdatedAt = at
}

type ProviderReservation struct {
	OrganizationID tracker.OrganizationID
	LeaseID        tracker.LeaseID
	Reservation    providercapacity.Reservation
}

type LandingCapacityUsage struct {
	Active  int64
	Limit   int64
	Unknown bool
}

type CapacityUsage struct {
	Host    int64
	Runner  int64
	Project int64
}

type Reader interface {
	ProviderOutageReader
	QueueListPage(context.Context, QueueListQuery) ([]QueueListRow, error)
	CandidatePage(context.Context, CandidateQuery) (CandidatePage, error)
	RankedCandidateShortlist(context.Context, RankedShortlistQuery) (RankedShortlistPage, error)
	OrganizationBoardWatermark(context.Context) (int64, error)
	SelectionCursor(context.Context, string, tracker.ProjectID) (SelectionCursor, error)
	WorkItemFacts(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (WorkItemFacts, error)
	QueueEntry(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string) (QueueEntry, error)
	IsWorkspaceWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (bool, error)
	ProviderReservation(context.Context, tracker.LeaseID) (ProviderReservation, error)
	ProviderReservationUsage(context.Context, providercapacity.Report, string, string, time.Time) (int, error)
	LandingCapacityUsage(context.Context, tracker.ProjectID, time.Time) (LandingCapacityUsage, error)
	LandingCapacityUsageExcludingLease(context.Context, tracker.ProjectID, time.Time, string) (LandingCapacityUsage, error)
	ClaimCapacityUsage(context.Context, string, string, tracker.ProjectID, time.Time) (CapacityUsage, error)
}

type Writer interface {
	Reader
	ProviderOutageWriter
	PutSelectionCursor(context.Context, SelectionCursor, int64) (bool, error)
	CreateWorkItemWithClaimFacts(context.Context, corestore.WorkItem, []string, WorkItemFacts, QueueEntry) (corestore.WorkItem, error)
	PutWorkItemFacts(context.Context, WorkItemFacts) error
	PutQueueEntry(context.Context, QueueEntry) error
	DeleteQueueEntry(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string) error
	PutWorkspaceItem(context.Context, WorkspaceItem) error
	CloseWorkspaceItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, time.Time) error
	CreateProviderReservation(context.Context, ProviderReservation) error
	DropProviderReservation(context.Context, tracker.LeaseID) error
}
