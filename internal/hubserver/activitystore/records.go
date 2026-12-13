package activitystore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const PopulationLimit = 10000
const IssuePopulationLimit = 1000
const HistoryLimit = 50
const ObjectLimit = 32
const TypicalWindowDays = 7
const TypicalRollupMaxAge = time.Hour

type Issue struct {
	ID                        int64
	ProjectID                 tracker.ProjectID
	WorkItemID                tracker.NativeWorkItemID
	Number                    int64
	Title, ProjectName, State string
	CreatedAt, UpdatedAt      time.Time
	Partial                   bool
	WorkspaceIDs              []string
	ChangeID, PublicationURL  string
}

type Attempt struct {
	ID                                                    string
	IssueID                                               int64
	ProjectID                                             tracker.ProjectID
	WorkItemID                                            tracker.NativeWorkItemID
	Number                                                int64
	Title, ProjectName, RunnerID, SessionID, Role, Status string
	StartedAt, FinishedAt                                 time.Time
	Live, Selected                                        bool
	DurationRole                                          string
	DurationSeconds                                       float64
	DurationComplete                                      bool
	RuntimePhase                                          string
	PhaseStartedAt                                        time.Time
	PhasesDropped                                         int
	LiveTimingStatus                                      string
	SkippedForObjectBudget                                bool
	Event                                                 *eventstore.Event
}

type Transition struct {
	IssueID  int64
	Sequence int64
	From, To string
	At       time.Time
}

type Duration struct {
	ProjectID tracker.ProjectID
	AttemptID string
	Role      string
	Status    string
	Seconds   float64
	Partial   bool
}

type IssueTypicalRow struct {
	ProjectID   tracker.ProjectID
	LaneName    string
	SampleCount int
	SecondsSum  float64
	P50Seconds  float64
	P90Seconds  float64
	Partial     bool
	RefreshedAt time.Time
}

type Snapshot struct {
	Durations          []Duration
	DurationsPartial   bool
	IssuesPartial      bool
	Issues             []Issue
	Attempts           []Attempt
	Transitions        []Transition
	States             map[tracker.ProjectID][]tracker.NativeState
	Sequences          map[string]int64
	Created            map[int64]bool
	TypicalRollups     []IssueTypicalRow
	TypicalRollupsUsed bool
	Partial            bool
}

type Filter struct {
	Projects            []tracker.ProjectID
	Principal, RunnerID string
	From, To, Now       time.Time
	Limit               int
	DisplayLimit        int
	IssuesOnly          bool
	TypicalOnly         bool
	UseTypicalRollups   bool
}

type Reader interface {
	ActivitySnapshot(context.Context, Filter) (Snapshot, error)
}

type TypicalRollupReader interface {
	ListActivityTypicalRollups(context.Context, []tracker.ProjectID, int) ([]IssueTypicalRow, error)
}

type TypicalRollupWriter interface {
	ReplaceActivityTypicalRollups(context.Context, tracker.ProjectID, int, []IssueTypicalRow, time.Time) error
}
