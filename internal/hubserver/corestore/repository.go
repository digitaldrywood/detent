package corestore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var (
	ErrUniqueViolation      = fmt.Errorf("resource already exists: %w", mutation.ErrConflict)
	ErrSerializationFailure = errors.New("transaction must be retried")
	ErrStorageUnavailable   = errors.New("database storage is temporarily unavailable")
	ErrCommitUncertain      = fmt.Errorf("database commit outcome is uncertain: %w", mutation.ErrUncertain)
	ErrRevisionConflict     = fmt.Errorf("resource has changed: %w", mutation.ErrConflict)
	ErrNotFound             = errors.New("resource was not found")
	ErrTenantMismatch       = errors.New("resource organization does not match transaction")
	ErrInvalidPage          = errors.New("page limit must be between 1 and 200")
	ErrInvalidCursor        = errors.New("cursor scope or version is invalid; restart the query")
	ErrInvalidRelationship  = errors.New("work item relationship is invalid")
	ErrDependencyCycle      = errors.New("work item dependency would form a cycle")
)

const MaxPageSize = 200
const MaxRelationshipBatch = 2000
const MaxDuplicateChallengePruneBatch = 5000

type Workload uint8

const (
	Serving Workload = iota
	Background
)

type workloadContextKey struct{}

func WithWorkload(ctx context.Context, workload Workload) context.Context {
	return context.WithValue(ctx, workloadContextKey{}, workload)
}

func WorkloadOr(ctx context.Context, fallback Workload) Workload {
	if ctx != nil {
		if workload, ok := ctx.Value(workloadContextKey{}).(Workload); ok {
			return workload
		}
	}
	return fallback
}

type Repository interface {
	Read(context.Context, tracker.OrganizationID, Workload, func(Reader) error) error
	Write(context.Context, tracker.OrganizationID, Workload, func(Writer) error) error
}

type Reader interface {
	LookupDoctorProposalIdentity(context.Context, DoctorProposalIdentitySelection) (DoctorProposalIdentityResult, error)
	ExportWorkItems(context.Context, WorkItemExportSelection, int64, int) ([]WorkItem, int64, error)
	WorkItemHasActiveLease(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, time.Time) (bool, error)
	NextWorkItemNumber(context.Context, tracker.ProjectID) (int64, error)
	WorkItemBySource(context.Context, tracker.ProjectID, string) (WorkItem, error)
	WorkItemByProvenance(context.Context, tracker.ProjectID, string, string) (WorkItem, error)
	CommentBySource(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string) (Comment, error)
	SelectComments(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, int64, bool, int) ([]Comment, error)
	Project(context.Context, tracker.ProjectID) (Project, error)
	WorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (WorkItem, error)
	WorkItemByID(context.Context, tracker.ProjectID, int64) (WorkItem, error)
	WorkItemByNativeID(context.Context, tracker.NativeWorkItemID) (WorkItem, error)
	WorkItemByNumber(context.Context, tracker.ProjectID, int64) (WorkItem, error)
	Comment(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string) (Comment, error)
	Projects(context.Context, tracker.ProjectID, int) ([]Project, error)
	WorkItems(context.Context, tracker.ProjectID, int64, int) ([]WorkItem, error)
	Comments(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, int64, int) ([]Comment, error)
	WorkItemPage(context.Context, tracker.ProjectID, Cursor, int) (Page[WorkItem], error)
	CommentPage(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, Cursor, int) (Page[Comment], error)
	RelationshipExists(context.Context, Relationship) (bool, error)
	Relationships(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, RelationshipCursor, int) (RelationshipPage, error)
	RelatedProjects(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) ([]tracker.ProjectID, error)
	VisibleRelationships(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, RelationshipCursor, int, RelationshipVisibility) (RelationshipPage, error)
	ProgressDependencies(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, WorkItemBlockerCursor, int) ([]ProgressDependency, error)
	WorkItemBlockers(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, WorkItemBlockerCursor, int) ([]WorkItemBlocker, error)
	LabelCatalog(context.Context, tracker.ProjectID, bool, string) ([]LabelCount, error)
	LabelNames(context.Context, tracker.ProjectID, LabelCursor, int) (LabelPage, error)
	WorkItemLabels(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, LabelCursor, int) (LabelPage, error)
	ScanWorkItems(context.Context, tracker.ProjectID, ScanCursor, int) (Scan[WorkItem], error)
	ScanComments(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, ScanCursor, int) (Scan[Comment], error)
}

type DependencyCycleReader interface {
	DependencyCreatesCycle(context.Context, Relationship) (bool, error)
}

type Writer interface {
	Reader
	LockRelationshipGraph(context.Context) error
	CheckDependency(context.Context, Relationship) error
	BindDoctorProposalIdentities(context.Context, DoctorProposalIdentityBinding) error
	ValidateDoctorProposalIdentitySelection(context.Context, DoctorProposalIdentityResult) error
	LockWorkItems(context.Context, []WorkItemReference) ([]WorkItem, error)
	RemoveOwnedDependencies(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string, []WorkItemReference) error
	LockWorkItemProject(context.Context, tracker.ProjectID) error
	LockWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) (WorkItem, error)
	CreateProject(context.Context, Project) (Project, error)
	CreateWorkItem(context.Context, WorkItem) (WorkItem, error)
	CreateComment(context.Context, Comment) (Comment, error)
	UpdateProject(context.Context, Project) (Project, error)
	UpdateWorkItem(context.Context, WorkItem) (WorkItem, error)
	UpdateComment(context.Context, Comment) (Comment, error)
	SetRelationship(context.Context, Relationship, string, time.Time) error
	SetWorkItemLabels(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, []string) error
	DeleteProject(context.Context, tracker.ProjectID) error
	DeleteWorkItem(context.Context, tracker.ProjectID, tracker.NativeWorkItemID) error
	DeleteComment(context.Context, tracker.ProjectID, tracker.NativeWorkItemID, string) error
}

type Project struct {
	OrganizationID          tracker.OrganizationID
	ID                      tracker.ProjectID
	Name                    string
	Slug                    string
	Profile                 string
	RequireDependencies     bool
	SchedulingRank          int64
	ContentSettingsRevision int64
	WorkflowSource          string
	WorkflowSourceRevision  string
	WorkflowObjectKey       *string
	StatesObjectKey         *string
	ModelSelectionObjectKey *string
	CreatedAt               time.Time
	DeletedAt               *time.Time
}

type WorkItem struct {
	OrganizationID         tracker.OrganizationID
	ID                     int64
	NativeID               tracker.NativeWorkItemID
	ProjectID              tracker.ProjectID
	Number                 int64
	Revision               int64
	EventSequence          int64
	NativeSourceKey        *string
	Title                  string
	BodyObjectKey          *string
	IssueContractObjectKey *string
	ReportContextObjectKey *string
	ActorKind              *string
	ActorPrincipalID       *string
	ProvenanceProvider     *string
	ProvenanceExternalID   *string
	Archived               bool
	CreatedAt              time.Time
	UpdatedAt              time.Time
	NativeCreatedAt        time.Time
	NativeUpdatedAt        time.Time
	WorkflowStateName      *string
	LastActivityAt         time.Time
	IssueType              string
	Priority               *int
	DispatchGeneration     int64
	DispatchRequestedAt    *time.Time
	RecoveryRunnerID       string
	RecoveryVersionID      string
	DoctorIdentityRevision *int64     `json:"-"`
	TerminalEnteredAt      *time.Time `json:"-"`
	ArchiveRestoredAt      *time.Time `json:"-"`
	ArchiveRestoreKnown    bool       `json:"-"`
	SourceRevision         int64      `json:"-"`
	SourceScheduled        bool       `json:"-"`
	SourceObservedAt       *time.Time `json:"-"`
}

type Comment struct {
	OrganizationID       tracker.OrganizationID
	ID                   string
	ProjectID            tracker.ProjectID
	WorkItemID           tracker.NativeWorkItemID
	Revision             int64
	Sequence             int64
	BodyObjectKey        string
	ActorKind            string
	ActorPrincipalID     string
	EditedByKind         *string
	EditedByPrincipalID  *string
	ProvenanceProvider   *string
	ProvenanceExternalID *string
	SourceKey            *string
	Deleted              bool
	CreatedAt            time.Time
	UpdatedAt            time.Time
	RecordID             int64
	SourceRevision       int64      `json:"-"`
	SourceScheduled      bool       `json:"-"`
	SourceObservedAt     *time.Time `json:"-"`
}

type Cursor struct {
	Version        int
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	WorkItemID     tracker.NativeWorkItemID
	CreatedAt      time.Time
	ID             int64
}

type Page[T any] struct {
	Items []T
	Next  Cursor
}

type RunnerWorkItemKey struct {
	ID       int64
	NativeID tracker.NativeWorkItemID
}

type RunnerWorkItemReader interface {
	RunnerWorkItemKeys(context.Context, tracker.ProjectID, string, ScanCursor, int) (Scan[RunnerWorkItemKey], error)
}

type Scan[T any] struct {
	Items []T
	Next  ScanCursor
}

const MaxRelationshipPreparationPages = 100

type Relationship struct {
	OrganizationID    tracker.OrganizationID
	ProjectID         tracker.ProjectID
	WorkItemID        tracker.NativeWorkItemID
	RelatedProjectID  tracker.ProjectID
	RelatedWorkItemID tracker.NativeWorkItemID
	Type              string
	Provenance        string
	CompatibilityEdge bool
	Direction         string
	CreatedAt         time.Time
	Number            int
	Title             string
	State             string
	Terminal          bool
	Dispatchable      bool
	ActorPrincipalID  *string
	OrganizationSlug  string
	ProjectSlug       string
	ClosedAt          *time.Time
	StartedAt         *time.Time
}

type WorkItemReference struct {
	ProjectID  tracker.ProjectID
	WorkItemID tracker.NativeWorkItemID
}

type WorkItemBlockerCursor struct {
	ProjectID tracker.ProjectID
	IssueID   int64
}

type ProgressDependency struct {
	WorkItemReference
	IssueID           int64
	CreatedAt         time.Time
	NativeSourceKey   *string
	WorkflowStateName *string
}

type WorkItemBlocker struct {
	WorkItemReference
	IssueID         int64
	NativeSourceKey *string
}

type RelationshipCursor struct {
	Type              string
	Direction         string
	RelatedProjectID  tracker.ProjectID
	RelatedWorkItemID tracker.NativeWorkItemID
}

type RelationshipPage struct {
	Items []Relationship
	Next  RelationshipCursor
}

type RelationshipVisibility struct {
	Projects []tracker.ProjectID
	Reporter *string
}

type LabelCount struct {
	Name  string
	Count int64
}

type LabelCursor struct {
	After string
}

type LabelPage struct {
	Items []string
	Next  LabelCursor
}

type ScanCursor struct {
	After   int64
	Through int64
}

type DuplicateCandidate struct {
	WorkItemID tracker.NativeWorkItemID
	Number     int64
	Revision   int64
}

type DuplicateChallenge struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	Token          string
	PrincipalID    string
	RequestID      string
	ContentHash    string
	PolicyHash     string
	SourceSequence int64
	Candidates     []DuplicateCandidate
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

type DuplicateChallengeReader interface {
	DuplicateChallenge(context.Context, tracker.ProjectID, string) (DuplicateChallenge, error)
}

type DuplicateChallengeWriter interface {
	DuplicateChallengeReader
	CreateDuplicateChallenge(context.Context, DuplicateChallenge) error
	ConsumeDuplicateChallenge(context.Context, DuplicateChallenge, time.Time) (DuplicateChallenge, error)
	PruneDuplicateChallenges(context.Context, time.Time, int) (int64, error)
}

type SourceRecoveryWriter interface {
	CompareAndSwapSourceRecovery(context.Context, WorkItem, string, string) error
}

type DoctorProposalIdentity struct {
	Kind  string
	Value string
}

type DoctorProposalIdentityBinding struct {
	OrganizationID tracker.OrganizationID
	ProjectID      tracker.ProjectID
	WorkItemID     tracker.NativeWorkItemID
	Revision       int64
	VersionSHA256  string
	Identities     []DoctorProposalIdentity
}

type DoctorProposalIdentitySelection struct {
	Earliest  bool
	ProjectID tracker.ProjectID
	Identity  DoctorProposalIdentity
	OpenOnly  bool
}

type DoctorProposalIdentityResult struct {
	ProjectID      tracker.ProjectID
	SourceSequence int64
	WorkItemID     tracker.NativeWorkItemID
	Number         int64
	Revision       int64
	VersionSHA256  string
	Terminal       bool
}
