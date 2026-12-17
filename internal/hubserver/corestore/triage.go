package corestore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	TriageSourceLocalAI = "local_ai"
	TriageSourceLuna    = "luna"
	TriageSourceManual  = "manual"

	TriageStatusWaiting   = "waiting"
	TriageStatusActive    = "active"
	TriageStatusCompleted = "completed"
	TriageStatusArchived  = "archived"

	TriageActionNone     = "none"
	TriageActionTodo     = "todo"
	TriageActionBacklog  = "backlog"
	TriageActionCancel   = "cancel"
	TriageActionTransfer = "transfer"

	TriageOriginNone       = "none"
	TriageOriginAIProposed = "ai_proposed"
	TriageOriginUserEdited = "user_edited"

	TriageSessionListLimit = 50
	TriageSessionMaxItems  = 500
	TriageUpsertBatchMax   = 50
	TriageLunaSliceMax     = 50
	TriageApplyBatchMax    = 25
)

type TriageSession struct {
	OrganizationID       tracker.OrganizationID `json:"organization_id"`
	ProjectID            tracker.ProjectID      `json:"project_id"`
	ID                   string                 `json:"id"`
	Title                string                 `json:"title"`
	SourceKind           string                 `json:"source_kind"`
	Status               string                 `json:"status"`
	CreatedByPrincipalID string                 `json:"created_by_principal_id,omitempty"`
	CreatedAt            time.Time              `json:"created_at"`
	UpdatedAt            time.Time              `json:"updated_at"`
	TotalItems           int                    `json:"total_items"`
	PendingItems         int                    `json:"pending_items"`
	AppliedItems         int                    `json:"applied_items"`
	DecidedItems         int                    `json:"decided_items"`
	EditedItems          int                    `json:"edited_items"`
	FailedItems          int                    `json:"failed_items"`
	MovedItems           int                    `json:"moved_items"`
}

type TriageSessionItem struct {
	OrganizationID        tracker.OrganizationID   `json:"organization_id"`
	ProjectID             tracker.ProjectID        `json:"project_id"`
	SessionID             string                   `json:"session_id"`
	WorkItemID            tracker.NativeWorkItemID `json:"work_item_id"`
	BucketKey             string                   `json:"bucket_key"`
	BucketLabel           string                   `json:"bucket_label"`
	BucketOrder           int                      `json:"bucket_order"`
	ItemOrder             int                      `json:"item_order"`
	AISummary             string                   `json:"ai_summary,omitempty"`
	AIRecommendation      string                   `json:"ai_recommendation"`
	AIRationale           string                   `json:"ai_rationale,omitempty"`
	AITargetProjectID     string                   `json:"ai_target_project_id,omitempty"`
	StagedAction          string                   `json:"staged_action"`
	StagedTargetProjectID string                   `json:"staged_target_project_id,omitempty"`
	StagedPriority        *int                     `json:"staged_priority,omitempty"`
	StagedNote            string                   `json:"staged_note,omitempty"`
	DecisionOrigin        string                   `json:"decision_origin"`
	AppliedAt             *time.Time               `json:"applied_at,omitempty"`
	LastErrorCode         string                   `json:"last_error_code,omitempty"`
	LastErrorMessage      string                   `json:"last_error_message,omitempty"`
	UpdatedAt             time.Time                `json:"updated_at"`
}

type TriageSessionItemCursor struct {
	BucketOrder int                      `json:"bucket_order"`
	BucketKey   string                   `json:"bucket_key"`
	ItemOrder   int                      `json:"item_order"`
	WorkItemID  tracker.NativeWorkItemID `json:"work_item_id"`
}

type TriageSessionItemPageFilter struct {
	BucketKey string
	After     *TriageSessionItemCursor
	Limit     int
}

type TriageApplyCandidateFilter struct {
	BucketKey       string
	WorkItemIDs     []string
	RetryFailedOnly bool
	Limit           int
}

type TriageApplyCandidate struct {
	Item          TriageSessionItem
	HasIssue      bool
	IssueNumber   int
	IssueState    string
	IssueRevision tracker.Revision
}

type TriageSessionReader interface {
	GetTriageSession(ctx context.Context, project tracker.ProjectID, sessionID string) (TriageSession, error)
	GetTriageSessionSummary(ctx context.Context, project tracker.ProjectID, sessionID string) (TriageSession, error)
	ListTriageSessions(ctx context.Context, project tracker.ProjectID, status string, limit int) ([]TriageSession, error)
	ListTriageSessionItems(ctx context.Context, project tracker.ProjectID, sessionID string, limit int) ([]TriageSessionItem, error)
	ListTriageSessionItemsPage(ctx context.Context, project tracker.ProjectID, sessionID string, filter TriageSessionItemPageFilter) ([]TriageSessionItem, error)
	ListTriageApplyCandidates(ctx context.Context, project tracker.ProjectID, sessionID string, filter TriageApplyCandidateFilter) ([]TriageApplyCandidate, int, error)
	CountTriageSessionItems(ctx context.Context, project tracker.ProjectID, sessionID string) (int, error)
	ListBacklogWorkItemIDsForTriage(ctx context.Context, project tracker.ProjectID, onlyHighPriority bool, sortMode string, limit int) ([]tracker.NativeWorkItemID, error)
}

type TriageSessionWriter interface {
	TriageSessionReader
	LockTriageSession(ctx context.Context, project tracker.ProjectID, sessionID string) error
	CreateTriageSession(ctx context.Context, session TriageSession) (TriageSession, error)
	UpdateTriageSession(ctx context.Context, project tracker.ProjectID, sessionID, title, status string, updatedAt time.Time) (TriageSession, error)
	TouchTriageSessionOnUpsert(ctx context.Context, project tracker.ProjectID, sessionID string, updatedAt time.Time) error
	UpsertTriageSessionItemAI(ctx context.Context, item TriageSessionItem) (TriageSessionItem, error)
	UpdateTriageSessionItemStage(ctx context.Context, item TriageSessionItem) (TriageSessionItem, error)
	ClearTriageBucketMarks(ctx context.Context, project tracker.ProjectID, sessionID, bucketKey string, updatedAt time.Time) error
	MarkTriageSessionItemApplied(ctx context.Context, project tracker.ProjectID, sessionID string, workItemID tracker.NativeWorkItemID, appliedAt time.Time) error
	MarkTriageSessionItemError(ctx context.Context, project tracker.ProjectID, sessionID string, workItemID tracker.NativeWorkItemID, code, message string, updatedAt time.Time) error
}
