package retention

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	MaxAttemptRetentionScans    = 32
	FailureBaseBackoff          = 5 * time.Minute
	FailureMaxBackoff           = time.Hour
	QuarantineTimestampFormat   = "20060102T150405.000000000Z"
	CleanupOwnershipRegistryDir = ".detent/cleanup-ownership"
)

type RemovalTotal struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

type RetentionTotals struct {
	Workdir    string       `json:"workdir"`
	At         time.Time    `json:"at"`
	Workspaces RemovalTotal `json:"workspaces"`
	Quarantine RemovalTotal `json:"quarantine"`
	HookLogs   RemovalTotal `json:"hook_logs"`
	Attempts   RemovalTotal `json:"attempts"`
	Ownership  RemovalTotal `json:"ownership"`
	Landing    RemovalTotal `json:"landing"`
	Clones     RemovalTotal `json:"clones,omitempty"`
	Staging    RemovalTotal `json:"staging,omitempty"`
	Scanned    int          `json:"scanned,omitempty"`
}

type OwnershipRecord struct {
	Schema               int       `json:"schema"`
	Path                 string    `json:"path"`
	Key                  string    `json:"key"`
	ProjectID            string    `json:"project_id,omitempty"`
	IssueID              string    `json:"issue_id,omitempty"`
	Identifier           string    `json:"identifier,omitempty"`
	Branch               string    `json:"branch,omitempty"`
	SourceCommonDir      string    `json:"source_common_dir"`
	CheckoutIdentity     string    `json:"checkout_identity,omitempty"`
	WorktreeGitDir       string    `json:"worktree_git_dir,omitempty"`
	RegistrationIdentity string    `json:"registration_identity,omitempty"`
	StagedRetirePath     string    `json:"staged_retire_path,omitempty"`
	CleanupStarted       bool      `json:"cleanup_started,omitempty"`
	FailureCount         int       `json:"failure_count,omitempty"`
	NextRetryAt          time.Time `json:"next_retry_at,omitempty"`
	WorkspaceSession     bool      `json:"workspace_session,omitempty"`
	ReviewHeadSHA        string    `json:"review_head_sha,omitempty"`
}

func (record OwnershipRecord) CanRetireAfterGitFailure() bool {
	return record.CheckoutIdentity != "" && record.WorktreeGitDir != "" && record.RegistrationIdentity != ""
}

func (record OwnershipRecord) InRetryBackoff(now time.Time) bool {
	return !record.NextRetryAt.IsZero() && now.Before(record.NextRetryAt)
}

type Issue struct {
	ProjectID    string
	ID           string
	Identifier   string
	Key          string
	LegacyKey    string
	AttemptScope string
	CleanupInUse bool
}

type Request struct {
	Now              time.Time
	Organization     string
	Project          string
	Active           []Issue
	ActivePaths      []string
	Completed        func(context.Context, []Issue) (map[string]time.Time, error)
	ScratchState     func(context.Context, string) (registered, terminal bool, err error)
	ProjectCheckouts *ProjectCheckoutRetention
}

type ProcessScanner func(ctx context.Context, path string) ([]int, error)

type Cursors struct {
	mu                       sync.Mutex
	attemptCheckoutCursor    string
	attemptExecCursor        string
	attemptLandingCursor     string
	completedWorkspaceCursor string
}

func (c *Cursors) getAttempt() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attemptCheckoutCursor, c.attemptExecCursor
}

func (c *Cursors) setAttempt(checkoutCursor, execCursor string) {
	c.mu.Lock()
	c.attemptCheckoutCursor = checkoutCursor
	c.attemptExecCursor = execCursor
	c.mu.Unlock()
}

func (c *Cursors) getLanding() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attemptLandingCursor
}

func (c *Cursors) setLanding(cursor string) {
	c.mu.Lock()
	c.attemptLandingCursor = cursor
	c.mu.Unlock()
}

func (c *Cursors) getCompleted() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.completedWorkspaceCursor
}

func (c *Cursors) setCompleted(cursor string) {
	c.mu.Lock()
	c.completedWorkspaceCursor = cursor
	c.mu.Unlock()
}

type Host struct {
	Root                      string
	SourceRoot                string
	Logger                    *slog.Logger
	Cursors                   *Cursors
	WorkerScratchRelativePath string

	AcquireSourceOperation            func(ctx context.Context) (func(), error)
	AcquireSourceCommonDirLock        func(ctx context.Context, dir string) (string, func(), error)
	TryAcquireWorktreeOperation       func(path string) (func(), bool)
	TryCleanupUse                     func(path string) (func(), bool)
	TryCleanupExecutionUse            func(path string) (func(), bool)
	TryCleanupOpenSession             func(path string) (func(), bool)
	StopUse                           func(ctx context.Context, path string) error
	SetSetupFailed                    func(path string, failed bool)
	ClearWorkspaceSetupPending        func(root, path string) error
	SessionHeld                       func(path string) bool
	ScanOwnedWorkspaceProcessIDs      ProcessScanner
	CleanupBatchExhausted             func(ctx context.Context) bool
	TakeCleanupSlot                   func(ctx context.Context) bool
	ReadOwnershipRecord               func(relativePath string) (OwnershipRecord, error)
	ValidOwnershipRecord              func(ctx context.Context, relativePath string, record OwnershipRecord) bool
	WriteOwnershipRecord              func(record OwnershipRecord) error
	RemoveOwnershipRecord             func(path string) error
	RecordRetentionFailure            func(record OwnershipRecord, now time.Time) error
	CleanupOwnershipRecorded          func(ctx context.Context, path string) (bool, error)
	CleanupOwnershipRecordRelPath     func(path string) string
	RequiresAttemptOwner              func(record OwnershipRecord) bool
	NativeOwnershipActive             func(record OwnershipRecord) bool
	MatchesNativeWorkspaceKey         func(key string) bool
	SplitCheckoutIssueKey             func(key string) (string, string)
	IsLandingWorkspacePath            func(path string) bool
	IsGitWorkspace                    func(ctx context.Context, path string) bool
	IsSourceWorktree                  func(ctx context.Context, path string) bool
	RunGit                            func(ctx context.Context, args ...string) (string, error)
	ReadGitAt                         func(ctx context.Context, dir string, args ...string) (string, error)
	GitCommonDir                      func(ctx context.Context, dir string) (string, error)
	RemediateWorkspacePathPermissions func(root, path string) (string, error)
	WrapWorkspaceRemovalError         func(path string, err error) error
	RemoveLandingWorktree             func(ctx context.Context, sourceRoot, path string) error
	PreserveLandingRecord             func(ctx context.Context, path string) error
	MaintainSourceRepo                func(ctx context.Context, now time.Time) error
	PruneOrphanedExecutionScratch     func(ctx context.Context, now time.Time, total *RemovalTotal) error
	CleanupScratchVolumes             func(ctx context.Context, path string) error
	ExistingExecutionScratchRoot      func() (string, error)
	EnsurePrivateDirectories          func(base, path string) error
	WorkerScratchBase                 func() string
	SharedWorkerScratchBase           func() string
	WorkerScratchRoots                func(path string) []string
	WorkerScratchGroupIn              func(base, root string) string
	PathWithin                        func(root, target string) bool
	BestEffortCanonicalPath           func(path string) string
}
