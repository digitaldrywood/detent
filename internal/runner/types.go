package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/compute"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/dispatchctl"
	"github.com/digitaldrywood/detent/internal/runner/internal/runobserve"
	"github.com/digitaldrywood/detent/internal/runner/prompt"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/runner/workergithub"
	sessionmodel "github.com/digitaldrywood/detent/internal/runnersession/model"
	"github.com/digitaldrywood/detent/internal/runtimeoutput"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/sessiontimeout"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

const (
	FinalStateCompleted                = "completed"
	FinalStateFailed                   = "failed"
	FinalStateTokenCeilingExceeded     = "token_ceiling_exceeded"
	FinalStateBudgetProjectionExceeded = "budget_projection_exceeded"
	FinalStateMemoryCeilingExceeded    = "memory_ceiling_exceeded"
	FinalStateOperatorStopped          = "operator_stopped"
	FinalStateMergeRevoked             = "merge_revoked"
	FinalStateLaneRevoked              = "lane_revoked"
	FinalStateCIUnavailable            = "ci_unavailable"
	FinalStateSessionDurationExceeded  = "session_duration_exceeded"
	FinalStateTurnLimitExceeded        = "turn_limit_exceeded"
	FinalStateNoProgress               = "no_progress"
	FinalStateMergeDurationExceeded    = "merge_duration_exceeded"
	FinalStateNeedsHumanAttention      = "needs_human_attention"
	TokenCeilingSourceAbsolute         = "max_session_tokens"
	TokenCeilingSourceContextWindow    = "max_session_context_multiplier"

	RunModeImplement = runworkspace.RunModeImplement
	RunModePlan      = runworkspace.RunModePlan
	RunModeMerge     = runworkspace.RunModeMerge
	RunModeRoutine   = runworkspace.RunModeRoutine
	RunModeTriage    = runworkspace.RunModeTriage

	RunOutputMergeFastPathClean       = "merge_fast_path_clean"
	RunOutputMergeFastPathCheckedHead = "merge_fast_path_checked_head"
	RunOutputMergeFallbackDeferred    = "merge_fallback_deferred"
	RunOutputMergeFallbackResolved    = "merge_fallback_resolved"
	RunOutputMergeFallbackRework      = "merge_fallback_rework"
	RunOutputPlanApprovalWait         = "plan_approval_wait"
	RunOutputNativeLanded             = "native_landed"
	RunOutputNativeLandingRefused     = "native_landing_refused"
)

var (
	ErrSessionTokenCeilingExceeded     = errors.New("session token ceiling exceeded")
	ErrSessionBudgetProjectionExceeded = errors.New("session budget projection exceeded")
	ErrSessionMemoryCeilingExceeded    = errors.New("session memory ceiling exceeded")
	ErrTurnDurationExceeded            = errors.New("agent turn duration exceeded")
	ErrSessionTurnLimitExceeded        = errors.New("agent session turn limit exceeded")
	ErrSessionDurationExceeded         = errors.New("agent session duration exceeded")
	ErrOperatorStopped                 = errors.New("operator stopped run")
	ErrMergeRevoked                    = errors.New("merge eligibility revoked")
	ErrLaneRevoked                     = errors.New("worker-owned lane revoked")
	ErrCIUnavailable                   = errors.New("CI unavailable")
	ErrMergeWorkerStartupTimeout       = errors.New("merge worker startup timed out")
	ErrMergeWorkerDurationExceeded     = errors.New("merge worker duration exceeded")
	ErrModelPermitUnavailable          = errors.New("provider model permit unavailable")
	ErrAgentTurnCleanup                = errors.New("agent turn cleanup failed")
	ErrWorkerProcessReap               = runworkspace.ErrWorkerProcessReap
	ErrProviderSessionUnretired        = fmt.Errorf("provider session still retiring: %w", ErrWorkerProcessReap)
	ErrWorkspacePreparation            = errors.New("workspace preparation failed")
	ErrWorkspaceBranchHeld             = errors.New("workspace branch held by worktree")
	ErrAgentResumeUnsupported          = errors.New("agent backend does not support resume verification")
	ErrReadOnlyUnsupported             = errors.New("backend cannot enforce read-only execution")
	ErrDeliverableRecoveryExhausted    = errors.New("deliverable recovery exhausted")
	ErrSubscriptionAuthRequired        = errors.New("ChatGPT subscription authentication is required")
	ErrSecurityAuditToolUse            = errors.New("security audit attempted to use a tool")
)

type WorkspaceBranchHeldError struct {
	Branch       string
	WorktreePath string
	PRNumber     int
}

func (e *WorkspaceBranchHeldError) Error() string {
	if e == nil {
		return ErrWorkspaceBranchHeld.Error()
	}
	detail := fmt.Sprintf("branch held by worktree at %q", strings.TrimSpace(e.WorktreePath))
	if e.PRNumber > 0 {
		detail += fmt.Sprintf(" (PR #%d checkout)", e.PRNumber)
	}
	return detail + " — will resume when released"
}

func (e *WorkspaceBranchHeldError) Unwrap() error {
	return ErrWorkspaceBranchHeld
}

type WorkspaceBranchHold struct {
	Branch       string
	WorktreePath string
	PRNumber     int
	Held         bool
}

type WorkspaceBranchHoldInspector interface {
	InspectWorkspaceBranchHold(context.Context, connector.Issue) (WorkspaceBranchHold, error)
}

type DeliverableCommandError struct {
	OperationClass string
	Operation      string
	Arguments      string
	ItemID         string
	Command        string
	Status         string
	ExitCode       *int
	Message        string
	Body           string
	ApprovalDenied bool
	TargetRef      *DeliverableTargetRefEvidence
}

type DeliverableTargetRefEvidence struct {
	Remote                     string `json:"remote"`
	Ref                        string `json:"ref"`
	InitialRemoteHeadSHA       string `json:"initial_remote_head_sha,omitempty"`
	PostCommandLocalHeadSHA    string `json:"post_command_local_head_sha,omitempty"`
	PostCommandRemoteHeadSHA   string `json:"post_command_remote_head_sha,omitempty"`
	FinalLocalHeadSHA          string `json:"final_local_head_sha,omitempty"`
	FinalRemoteHeadSHA         string `json:"final_remote_head_sha,omitempty"`
	InitialRemoteRefExists     bool   `json:"initial_remote_ref_exists"`
	PostCommandRemoteRefExists bool   `json:"post_command_remote_ref_exists"`
	FinalRemoteRefExists       bool   `json:"final_remote_ref_exists"`
	InitialObserved            bool   `json:"initial_observed"`
	PostCommandObserved        bool   `json:"post_command_observed"`
	FinalObserved              bool   `json:"final_observed"`
	AdvancedToLocalHead        bool   `json:"advanced_to_local_head"`
	CheckError                 string `json:"check_error,omitempty"`
}

type DeliverableCommandEvidence struct {
	ItemID         string                        `json:"item_id,omitempty"`
	OperationClass string                        `json:"operation_class"`
	Operation      string                        `json:"operation"`
	Command        string                        `json:"command,omitempty"`
	Status         string                        `json:"status,omitempty"`
	ExitCode       *int                          `json:"exit_code,omitempty"`
	Outcome        string                        `json:"outcome"`
	ApprovalDenied bool                          `json:"approval_denied,omitempty"`
	TargetRef      *DeliverableTargetRefEvidence `json:"target_ref,omitempty"`
}

func (e *DeliverableCommandError) Error() string {
	if e == nil {
		return "deliverable command failed: no error detail returned"
	}
	operation := strings.TrimSpace(e.Operation)
	if operation == "" {
		operation = "unknown"
	}
	parts := []string{"deliverable command failed (" + operation + ")"}
	if status := strings.TrimSpace(e.Status); status != "" {
		parts = append(parts, "status="+status)
	}
	if arguments := strings.TrimSpace(e.Arguments); arguments != "" && !strings.EqualFold(arguments, "null") {
		parts = append(parts, "arguments="+arguments)
	}
	if e.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit_code=%d", *e.ExitCode))
	}
	if message := strings.TrimSpace(e.Message); message != "" && !strings.EqualFold(message, "null") {
		parts = append(parts, "message="+message)
	}
	if body := strings.TrimSpace(e.Body); body != "" && !strings.EqualFold(body, "null") && body != strings.TrimSpace(e.Message) {
		parts = append(parts, "response="+body)
	}
	if len(parts) == 1 {
		parts = append(parts, "detail=no error detail returned")
	}
	return strings.Join(parts, ": ")
}

func (e *DeliverableCommandError) BackendErrorBody() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Body)
}

func (e *DeliverableCommandError) BackendErrorMessage() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Message)
}

type DeliverableRecoveryError struct {
	Branch string
	Err    error
}

func (e *DeliverableRecoveryError) Error() string {
	if e == nil {
		return ErrDeliverableRecoveryExhausted.Error()
	}
	message := ErrDeliverableRecoveryExhausted.Error()
	if branch := strings.TrimSpace(e.Branch); branch != "" {
		message += " for pushed branch " + branch
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *DeliverableRecoveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *DeliverableRecoveryError) Is(target error) bool {
	return target == ErrDeliverableRecoveryExhausted
}

type Backend interface {
	Run(context.Context, RunRequest) (RunResult, error)
}

type WorkerHostChecker interface {
	WorkerHostAvailable(context.Context, string) bool
}

type BlockedRecoveryInspector interface {
	BlockedRecoveryWorkspace(context.Context, RunRequest) (present, changed bool)
	BlockedRecoveryConfigFingerprint() string
}

type GitHubRESTBudgetProber interface {
	ProbeGitHubRESTBudget(context.Context, connector.Issue) (telemetry.RESTBudget, bool, error)
}

type Validator interface {
	Validate(context.Context, ValidatorRequest) (gate.ValidatorResult, error)
}

type SecurityAuditor interface {
	Audit(context.Context, SecurityAuditRequest) (SecurityAuditExecution, error)
}

// WorkspaceReaper runs concurrently with workers. Implementations must serialize
// removal with workspace use, and honor cancellation when possible.
type WorkspaceReaper interface {
	ReapWorkspace(context.Context, connector.Issue) (WorkspaceReapResult, error)
}

type WorkspaceReconciler interface {
	ReconcileWorkspaces(context.Context, []connector.Issue) (WorkspaceReconcileResult, error)
}

type DailyBudgetStatusProvider interface {
	DailyBudgetStatus(context.Context, time.Time) (DailyBudgetStatus, bool, error)
}

type IssueBudgetStatusProvider interface {
	IssueBudgetStatus(context.Context, connector.Issue) (IssueBudgetStatus, bool, error)
}

type DailyBudgetStatus struct {
	Active          bool
	CurrentSpendUSD float64
	MaxUSD          float64
}

type IssueBudgetStatus struct {
	Active          bool
	CurrentSpendUSD float64
	MaxUSD          float64
}

type WorkspaceReapResult struct {
	Path      string
	Worktrees int
	Branches  int
	Processes int
}

type WorkspaceCleanupFailure struct {
	Path  string
	Error string
}

type WorkspaceReconcileResult struct {
	Removed           int
	ActiveSkipped     int
	PreservedSkipped  int
	RegisteredSkipped int
	UnownedSkipped    int
	CompletedPaths    []string
	Failures          []WorkspaceCleanupFailure
}

type AgentBackend interface {
	RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error)
}

type AgentToolBackend interface {
	RunTurnWithTools(context.Context, AgentTurnRequest, []AgentTool, AgentToolHandler, AgentUpdateHandler) (AgentTurnResult, error)
}

type AgentTool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

type AgentToolCall struct {
	Name      string
	Arguments json.RawMessage
}

type AgentToolResult struct {
	Content  string
	Success  bool
	ImageURL string
}

type AgentToolHandler func(context.Context, AgentToolCall) (AgentToolResult, error)

type AgentResumeVerifier interface {
	VerifyResume(context.Context, AgentProcessRequest, AgentResume) error
}

type AgentModelCatalogProvider = agentselect.ModelCatalogProvider[AgentProcessRequest]

type AgentBillingProvider interface {
	BillingBasis(context.Context, AgentProcessRequest) (string, error)
}

type AgentProviderStatus struct {
	Billing         string
	AccountIdentity string
	RateLimits      *telemetry.RateLimits
}

type AgentStatusProvider interface {
	ProviderStatus(context.Context, AgentProcessRequest) (AgentProviderStatus, error)
}

type AgentDefaultModelProvider = agentselect.DefaultModelProvider[AgentProcessRequest]

type AgentProcessRequest struct {
	Workspace   string
	TempDir     string
	Environment procgroup.Environment
}

type AgentModel = agentselect.AgentModel

type AgentTurnRequest struct {
	acknowledgeProcess  func(context.Context, procgroup.Identity, string) error
	ExtraNetworkDomains []string
	AllowLocalBinding   bool
	// ConversationControl, when set, connects a live conversation to the turn on
	// backends that implement AgentLiveBackend.
	ConversationControl *AgentConversationControl
	Workspace           string
	TempDir             string
	Prompt              string
	// Attachments are the files the user attached to the message that starts
	// this turn. Images become provider image input;
	// text files are appended to Prompt as a delimited data block.
	Attachments             []AgentAttachment
	ToolInstructions        string
	SupplementalTools       bool
	ReadOnly                bool
	TextOnly                bool
	IsolatedTools           bool
	ToolBudget              *AgentToolBudget
	RequireSubscriptionAuth bool
	Model                   string
	ModelProvider           string
	ServiceTier             string
	ReasoningEffort         string
	Resume                  AgentResume
	MaxTurns                int
	TurnTimeout             time.Duration
	MaxDuration             time.Duration
	ExtraWritableRoots      []string
	DeliverableKind         string
	DeliverableRepository   string
	IssueRepository         string
	Environment             procgroup.Environment
	MaxRSSBytes             uint64
	RSSPollInterval         time.Duration
	workerGitHub            workergithub.Policy
	processRSS              func(context.Context, procgroup.Identity) (uint64, error)
	reserveScratch          func(context.Context, string) error
}

type AgentResume struct {
	ThreadID  string
	SessionID string
}

type AgentTurnResult struct {
	workerScratchPath  string
	ReportedCostMicros *int64
	CostSource         string
	ThreadID           string
	TurnID             string
	SessionID          string
	AuthenticationMode string
}

type AgentTurnCleanupError struct {
	Err error
}

func NewAgentTurnCleanupError(err error) error {
	if err == nil {
		return nil
	}
	return &AgentTurnCleanupError{Err: err}
}

func NewAgentProcessCleanupError(err error) error {
	if err == nil {
		return nil
	}
	return NewAgentTurnCleanupError(errors.Join(ErrWorkerProcessReap, err))
}

func (e *AgentTurnCleanupError) Error() string {
	if e == nil || e.Err == nil {
		return ErrAgentTurnCleanup.Error()
	}
	return fmt.Sprintf("%s: %v", ErrAgentTurnCleanup, e.Err)
}

func (e *AgentTurnCleanupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *AgentTurnCleanupError) Is(target error) bool {
	return target == ErrAgentTurnCleanup
}

type AgentUpdateHandler func(AgentUpdate) error

type AgentUpdateType string

const (
	AgentUpdateProcessStarted   AgentUpdateType = "process_started"
	AgentUpdateProviderIdentity AgentUpdateType = "provider_identity"
	AgentUpdateMessageDelta     AgentUpdateType = "agent_message_delta"
	AgentUpdateTokenUsage       AgentUpdateType = "token_usage"
	AgentUpdateRateLimits       AgentUpdateType = "rate_limits"
	AgentUpdateTurnStarted      AgentUpdateType = "turn_started"
	AgentUpdateTurnCompleted    AgentUpdateType = "turn_completed"
	AgentUpdateModelUpdated     AgentUpdateType = "model_updated"
	AgentUpdateRuntimeIdentity  AgentUpdateType = "runtime_identity"
	AgentUpdateToolStarted      AgentUpdateType = "tool_started"
	AgentUpdateToolOutput       AgentUpdateType = "tool_output"
	AgentUpdateToolCompleted    AgentUpdateType = "tool_completed"
	AgentUpdateMCPElicitation   AgentUpdateType = "mcp_elicitation"
	AgentUpdateResourceUsage    AgentUpdateType = "resource_usage"
)

// NativeCommandAction retains provider metadata transiently; activity profiles
// persist only fixed categories, fingerprints and instruction references.
type NativeCommandAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Name    string `json:"name"`
	Path    string `json:"path"`
}

type AgentUpdate struct {
	Billing             string
	workerScratchPath   string
	Type                AgentUpdateType
	Method              string
	ProcessIdentity     string
	WorkerProcess       procgroup.Identity
	ThreadID            string
	TurnID              string
	AuxiliaryTurn       bool
	NonActivity         bool
	ProviderSessionID   string
	ItemID              string
	Tool                string
	Command             string
	NativeActions       []NativeCommandAction
	CWD                 string
	Delta               string
	Status              string
	ExitCode            *int
	Model               string
	RuntimeIdentity     agentidentity.Identity
	BackendErrorBody    string
	BackendErrorMessage string
	Tokens              AgentTokenUsage
	RateLimits          *telemetry.RateLimits
	RSSBytes            uint64
	RSSCeilingBytes     uint64
}

type AgentTokenUsage = runobserve.AgentTokenUsage
type AgentTokenCounts = runobserve.AgentTokenCounts

type SessionTokenCeilingError struct {
	TotalTokens        int64
	CeilingTokens      int64
	Source             string
	ModelContextWindow int64
	ContextMultiplier  float64
}

type SessionBudgetProjectionError struct {
	ObservedCostUSD  float64
	ProjectedCostUSD float64
	Model            string
	EstimateSource   budget.EstimateSource
}

type SessionMemoryCeilingError struct {
	RSSBytes     uint64
	CeilingBytes uint64
}

func (e *SessionMemoryCeilingError) Error() string {
	if e == nil {
		return ErrSessionMemoryCeilingExceeded.Error()
	}
	return fmt.Sprintf("%s: rss_bytes=%d ceiling_bytes=%d", ErrSessionMemoryCeilingExceeded, e.RSSBytes, e.CeilingBytes)
}

func (e *SessionMemoryCeilingError) Unwrap() error {
	return ErrSessionMemoryCeilingExceeded
}

func (e *SessionTokenCeilingError) Error() string {
	source := e.Source
	if source == "" {
		source = "unknown"
	}
	message := fmt.Sprintf("%s: total_tokens=%d ceiling_tokens=%d source=%s", ErrSessionTokenCeilingExceeded, e.TotalTokens, e.CeilingTokens, source)
	if e.ModelContextWindow > 0 {
		message += fmt.Sprintf(" model_context_window=%d", e.ModelContextWindow)
	}
	if e.ContextMultiplier > 0 {
		message += fmt.Sprintf(" context_multiplier=%g", e.ContextMultiplier)
	}
	return message
}

func (e *SessionTokenCeilingError) Unwrap() error {
	return ErrSessionTokenCeilingExceeded
}

func (e *SessionBudgetProjectionError) Error() string {
	if e == nil {
		return ErrSessionBudgetProjectionExceeded.Error()
	}
	return fmt.Sprintf(
		"%s: observed_cost_usd=%.6f projected_cost_usd=%.6f model=%s estimate_source=%s",
		ErrSessionBudgetProjectionExceeded,
		e.ObservedCostUSD,
		e.ProjectedCostUSD,
		strings.TrimSpace(e.Model),
		e.EstimateSource,
	)
}

func (e *SessionBudgetProjectionError) Unwrap() error {
	return ErrSessionBudgetProjectionExceeded
}

type agentDurationLimitError struct {
	limit    error
	duration time.Duration
}

func (e *agentDurationLimitError) Error() string {
	return fmt.Sprintf("%s after %s", e.limit, e.duration)
}

func (e *agentDurationLimitError) Is(target error) bool {
	return target == e.limit || target == context.DeadlineExceeded
}

func (e *agentDurationLimitError) Unwrap() error {
	if errors.Is(e.limit, ErrTurnDurationExceeded) {
		return &sessiontimeout.Error{Kind: sessiontimeout.TurnDeadline, Limit: e.duration}
	}
	return nil
}

type sourceArtifactSpool struct {
	chunks    int
	directory string
}

type RunRequest struct {
	activeWorkspacePath *atomic.Pointer[string]
	AttemptWorkspace    workspace.AttemptWorkspace               `json:",omitzero"`
	PrepareRun          func(context.Context, *RunRequest) error `json:"-"`
	workspaceBackend    workspace.Backend
	RetainItemWorkspace bool
	// DeferExecutionFinish leaves terminal publication with the claim owner so
	// native collaboration and lane writes finish under the execution lease.
	DeferExecutionFinish     bool
	NativeReviewContinuation *NativeReviewContinuation
	NativeLandingRework      *tracker.NativeChangeReference
	TriageContext            string

	// ProviderReports supplies the scheduling snapshot; dispatch never starts an agent.
	ProviderReports           []providercapacity.Report
	Execution                 Execution `json:"-"`
	Policy                    policy.Descriptor
	ProjectID                 string
	Issue                     connector.Issue
	Attempt                   int
	WorkAttemptID             int64
	Generation                uint64
	Mode                      string
	DispatchSourceState       string
	DispatchTargetState       string
	PriorAttempt              PriorAttempt
	StartedAt                 time.Time
	WorkerHost                string
	RetryMode                 RetryMode
	RecoveryAttemptID         int64 // Existing operator retry intent; automatic host spillover has none.
	ResumeState               store.AgentResumeState
	SelectorContext           selector.Context
	OnUsageUpdate             UsageUpdateHandler         `json:"-"`
	OnActivityUpdate          AgentActivityUpdateHandler `json:"-"`
	observationPeer           *SSHPeer
	turnUsageUpdate           func(UsageUpdate, bool) error
	artifactSpool             *sourceArtifactSpool
	OnOverrideRejected        AgentOverrideRejectionHandler `json:"-"`
	ProgressProbe             SessionProgressProbe          `json:"-"`
	CheckpointValidate        func(context.Context) error   `json:"-"`
	Routine                   *RoutineRequest
	Admission                 *AdmissionRequest
	AgentTools                []AgentTool
	AgentToolHandler          AgentToolHandler    `json:"-"`
	AcquireModelPermit        ModelPermitAcquirer `json:"-"`
	MergePrecheck             *MergePrecheck
	MergeRefreshHeadSHA       string
	ForgeRetry                *ForgeRetry
	activityProfile           *activityRecorder
	workerGitHubActor         connector.IssueActor
	deliverableRecoveryBranch string
	sessionTurnOffset         int
	sessionTokenOffset        int64
	retainCheckpoint          bool
	finalizeNativeWork        bool
	reviewOnly                bool
	repairResume              bool
	executionCancellation     func() error
	attemptDiffBase           string
	validationEvidenceSource  AttemptDiffSource
	reviewSource              func(context.Context, *RunResult, *retainedReviewWorkspace) (string, error)
	retainedReview            *retainedReviewWorkspace
	phaseReceipts             bool
	phaseContinuation         *tracker.NativePhaseContinuation
	publishedPhaseSource      *workspace.PhaseSource
}

type NativeReviewContinuation struct {
	Source       tracker.NativeChangeReference
	FinalMessage string
}

type ForgeRetry struct {
	Host              string
	Operation         string
	Arguments         string
	Branch            string
	WorkProductPushed bool
}

type SessionProgressProbe func(context.Context) (string, error)

type ModelPermitAcquirer func(context.Context) error

type MergePrecheck struct {
	TargetCommitSubjects []string
	ConflictPaths        []string
	HeadSHA              string
	Status               string
	Message              string
	DiffStats            DiffStats
	HeadChanged          bool
}

type RoutineRequest = prompt.RoutineRequest

type AdmissionRequest = prompt.AdmissionRequest

type AdmissionDimension = prompt.AdmissionDimension

type AdmissionCandidate = prompt.AdmissionCandidate

type AdmissionDependencies = prompt.AdmissionDependencies

type AdmissionDependency = prompt.AdmissionDependency

type AgentOverrideRejectionHandler func([]AgentOverrideRejection) error

type AgentOverrideRejection = agentselect.AgentOverrideRejection

type IssueConfigurationError = agentselect.IssueConfigurationError

func (req RunRequest) selectionRequest() agentselect.SelectionRequest {
	return agentselect.SelectionRequest{
		Issue:       req.Issue,
		Execution:   req.Execution,
		Resume:      req.RetryMode == RetryModeResume,
		ResumeState: req.ResumeState,
	}
}

type RetryMode string

const (
	RetryModeFresh  RetryMode = "fresh"
	RetryModeResume RetryMode = "resume"
)

type retainedReviewWorkspace struct {
	backend    workspace.Backend
	info       workspace.Info
	issue      workspace.Issue
	validation *gate.CommandResult
	message    string
}

type ValidatorRequest struct {
	retainedReview       *retainedReviewWorkspace
	usageExecution       Execution
	observationPeer      *SSHPeer
	complete             func(context.Context, gate.ValidatorResult, *sessionmodel.Finalization) (gate.ValidatorResult, error)
	SecurityAudit        *NativeSecurityAuditEvidence
	Discussion           NativeReviewDiscussion
	EvidenceContinuation *tracker.NativeAttemptEvidenceCursor
	Evidence             []tracker.NativeEvidence
	Commands             []gate.CommandResult
	implementationReview bool
	EvidenceTools        []AgentTool
	EvidenceHandler      AgentToolHandler
	NativeVersion        *tracker.ChangeVersion
	Issue                connector.Issue
	Diff                 *connector.ValidationDiff
	StartedAt            time.Time
	SelectorContext      selector.Context
	OnUsageUpdate        UsageUpdateHandler
	OnActivityUpdate     AgentActivityUpdateHandler
}

type SecurityAuditRequest struct {
	landing         bool
	usageExecution  Execution
	complete        func(context.Context, SecurityAuditExecution) error
	evidence        ValidationEvidenceExecution
	OnUsageUpdate   UsageUpdateHandler
	Issue           connector.Issue
	Snapshot        securityaudit.Snapshot
	WorkspacePath   string
	StartedAt       time.Time
	SelectorContext selector.Context
}

type SecurityAuditExecution struct {
	Verification       *securityaudit.Verification
	RuntimeIdentity    agentidentity.Identity
	SessionID          int64
	InvocationID       string
	AuthenticationMode string
	WorkerProcess      procgroup.Identity
	ProviderThreadID   string
	ProviderSessionID  string
	Output             string
	Result             securityaudit.Result
	StartedAt          time.Time
	CompletedAt        time.Time
}

type RunResult struct {
	retainedReview             *retainedReviewWorkspace
	sourceReviewed             bool
	planApprovalWait           bool
	BillingMode                string
	ReportedCostMicros         *int64
	CostSource                 string
	GitHubScope                *tracker.NativeGitHubScope
	GitHubRESTUsage            *connector.RESTRateLimitUsage
	GitHubRESTConsumer         string
	Compute                    *compute.Usage
	TokenUSD                   float64
	Checkpoint                 *workspace.CheckpointRecord
	FinalState                 string
	Output                     string
	FinalMessage               string
	Model                      string
	TurnStarted                bool
	TurnStartRefused           bool
	TurnCount                  int
	ReviewConversationsCleared bool
	RuntimeIdentity            agentidentity.Identity
	Tokens                     TokenTotals
	DiffStats                  DiffStats
	ArtifactEvidence           ArtifactProgressEvidence
	RateLimits                 *telemetry.RateLimits
	BudgetRefusal              *BudgetRefusal
	PullRequestUpdated         bool
	PullRequestHeadPushed      bool
	ForgeWriteCompleted        bool
	DeliverableCommands        []DeliverableCommandEvidence
	WorkspaceBranch            string
	MergePrecheck              *MergePrecheck
	// GateValidatedHead is the pull request head on which Detent itself ran
	// the configured command gate and saw it pass. Empty when it did not.
	GateValidatedHead string
	// GateValidatedRun is the gate command that passed on GateValidatedHead.
	GateValidatedRun      string
	MergeFallbackFindings string
	// NativeChange is what a successful hub-native work run left for review.
	// It is nil for every other run, and for a native run whose lease was
	// lost or whose worktree could not be read.
	NativeChange *NativeChange
	// NativeLanding is what a hub-native landing run did with the reviewed
	// version: landed it, or refused with a reason a person acts on. It is
	// nil for every other run.
	NativeLanding              *NativeLanding
	budgetProjection           *dispatchBudgetProjection
	terminalFailure            *tracker.NativeTerminalFailure
	reusedDispositionAttemptID string
}

// NativeLandingTarget is the reviewed version a landing run puts on the
// base branch: the Change Request, the version, its head, and the merge
// method the approved policy names.
type NativeLandingTarget struct {
	PublicationRepository string
	ConflictFiles         []string
	ReviewDispositions    []tracker.ReviewDisposition
	ReviewPending         bool
	SourceMergeSHA        string
	BaseRef               string
	BaseSHA               string
	SecurityAudit         bool
	Validation            *gate.CommandResult
	RebaseRequired        bool
	MergeResolution       bool
	CI                    *tracker.NativeLandingCIReceipt
	SourceIssues          []tracker.ExternalReference
	External              *tracker.ChangeExternalReference
	ChangeID              string
	VersionID             string
	HeadSHA               string
	Method                string
	Repository            string
	GitHubPullRequest     bool
	Title                 string
	Number                int64
}

// NativeLanding reports a landing run's outcome. A landed version names the
// commit the base branch advanced to; a refused one carries the refusal kind
// and the reason, and the base branch is unchanged.
type NativeLanding struct {
	Incorporation   *tracker.LandingIncorporation
	ConflictFiles   []string
	SecurityAudit   *tracker.SecurityAuditReview
	Pipeline        []gate.PipelineTiming `json:"pipeline,omitempty"`
	PipelineDropped int                   `json:"pipeline_dropped,omitempty"`
	Path            string
	Packages        []string
	Waiting         bool
	CI              *tracker.NativeLandingCIReceipt
	Gate            *gate.CommandResult
	Rebased         bool
	GateFailed      bool
	ChangeID        string
	VersionID       string
	HeadSHA         string
	Landed          bool
	MergeSHA        string
	BaseRef         string
	BaseSHA         string
	Method          string
	RefusalKind     string
	Refusal         string

	WorkspaceRetired bool
}

func (l NativeLanding) RequiresRework() bool {
	return !l.Landed && (l.CI != nil && l.CI.State == "failure" || l.GateFailed || l.RefusalKind == workspace.LandRefusalConflict || l.RefusalKind == workspace.LandRefusalHeadMoved || l.RefusalKind == workspace.LandRefusalProtected && workspace.ReviewConversationsRefusal(l.Refusal))
}

// NativeChange describes a successful hub-native work run's change. A hub
// native item has no pull request; the runner opens the Change Request under
// the run's lease and reports it here, and the orchestrator moves the item.
type NativeChange struct {
	NoChange                   *tracker.NativeNoChangeCompletion
	MergeResolution            bool
	ReusedDispositionAttemptID string
	SecurityAudit              *tracker.SecurityAuditReview
	ImplementationReview       *gate.ValidatorResult
	ImplementationReviewError  string
	Landing                    *NativeLanding
	Validator                  *gate.ValidatorResult
	// Changed reports that the run's final attempt diff has commits ahead of
	// its base. A run that committed nothing has nothing to review.
	Changed bool
	// ChangeID is the Change Request that carries the commits, empty when
	// the run changed nothing or the Change Request could not be opened.
	ChangeID string
	// Error says why a changed run has no Change Request.
	Error string
	// VersionID is the immutable version that carries this run's head on
	// the Change Request, published under the run's lease so a reviewer has
	// something to decide on. It is empty when the version could not be
	// published; VersionError then says why.
	VersionID    string
	VersionError string
	// VersionCode is the hub's error code for an unpublished version, such
	// as policy_mismatch, so the item's comment can say who has to act.
	VersionCode string
	// Reviewed reports that the project's review policy already accepts the
	// published version: no person has to review it, so the item goes
	// straight to the landing lane.
	Reviewed bool
	BaseSHA  string
	HeadSHA  string
	Files    int
}

type ArtifactProgressEvidence struct {
	Available          bool
	InitialFiles       int
	CurrentFiles       int
	InitialFingerprint string
	CurrentFingerprint string
	Warning            string
}

type dispatchBudgetProjection struct {
	CostUSD        float64
	EstimateSource budget.EstimateSource
}

type UsageUpdateHandler func(UsageUpdate) error

type AgentActivityUpdateHandler func(AgentActivityUpdate) error

type AgentActivityUpdate struct {
	At                time.Time
	DetentSessionID   int64
	ProviderSessionID string
	TurnID            string
	ItemID            string
	Type              AgentUpdateType
	Tool              string
	Content           string
	Status            string
	Model             string
	TotalTokens       int64
}

type UsageUpdate struct {
	ProviderThreadID      string `json:",omitempty"`
	LastCommand           string
	DetentSessionID       int64
	SessionID             string
	ProcessIdentity       string
	WorkerProcess         procgroup.Identity
	WorkspacePath         string
	TurnCount             int
	LastEventAt           time.Time
	LastEvent             string
	LastMessage           string
	LastMessageTruncation *runtimeoutput.Truncation
	RecentEvents          []telemetry.ActivityEvent
	RuntimeIdentity       agentidentity.Identity
	WorkerGitHubActor     connector.IssueActor
	WorkProductPushed     bool
	Tokens                TokenTotals
	DiffStats             DiffStats
	RateLimits            *telemetry.RateLimits
	RSSBytes              uint64
	RSSCeilingBytes       uint64
	RSSObservedAt         time.Time
	CompletionSourceStart *CompletionSourceStartSnapshot
}

type CompletionSourceStartSnapshot struct {
	WorkspaceDiffAvailable bool
	WorkspaceHeadAvailable bool
	DiffStats              DiffStats
}

type BudgetRefusal struct {
	Issue            connector.Issue
	Code             string
	Message          string
	Comment          string
	CurrentSpendUSD  float64
	ProjectedCostUSD float64
	MaxUSD           *float64
	ResetAt          *time.Time
	RefusedAt        time.Time
}

type DiffStats = runobserve.DiffStats

type TokenTotals struct {
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	TotalTokens           int64
	Last                  *AgentTokenCounts
	ModelContextWindow    *int64
	RuntimeSeconds        float64
}

type PriorAttempt = prompt.PriorAttempt

type FakeRunner struct{}

func (FakeRunner) Run(context.Context, RunRequest) (RunResult, error) {
	return RunResult{FinalState: FinalStateCompleted}, nil
}

type (
	DispatchPacer                 = dispatchctl.DispatchPacer
	StartupDispatchPacerConfig    = dispatchctl.StartupDispatchPacerConfig
	StartupDispatchPacer          = dispatchctl.StartupDispatchPacer
	Route                         = dispatchctl.Route
	RouteSelection                = dispatchctl.RouteSelection
	Router                        = dispatchctl.Router
	admissionWorkspaceLeakTracker = dispatchctl.AdmissionWorkspaceLeakTracker
	startupObservation            = dispatchctl.StartupObservation
	startupCensus                 = dispatchctl.StartupCensus
)

const (
	RoleCode          = dispatchctl.RoleCode
	RolePlan          = dispatchctl.RolePlan
	RoleRework        = dispatchctl.RoleRework
	RoleMerge         = dispatchctl.RoleMerge
	RoleRoutine       = dispatchctl.RoleRoutine
	RoleReview        = dispatchctl.RoleReview
	RoleValidator     = dispatchctl.RoleValidator
	RoleSecurityAudit = dispatchctl.RoleSecurityAudit
)

var (
	ErrMissingAgentRoutes   = dispatchctl.ErrMissingAgentRoutes
	ErrNoMatchingRoute      = dispatchctl.ErrNoMatchingRoute
	CatalogErrorDiagnostic  = agentselect.CatalogErrorDiagnostic
	NewStartupDispatchPacer = dispatchctl.NewStartupDispatchPacer
	NewRouter               = dispatchctl.NewRouter
	SpriteSocketPresent     = dispatchctl.SpriteSocketPresent
	HoldSpriteTask          = dispatchctl.HoldSpriteTask
	spriteSocketPresent     = dispatchctl.SpriteSocketPresent
	holdSpriteTask          = dispatchctl.HoldSpriteTask
	issueFieldValue         = dispatchctl.IssueFieldValue
	removePathWithRetry     = dispatchctl.RemovePathWithRetry
	waitForPathRemovalRetry = dispatchctl.WaitForPathRemovalRetry

	ErrWorkerGitHubSharedReserve       = workergithub.ErrSharedReserve
	ErrWorkerGitHubRESTReserved        = workergithub.ErrRESTReserved
	ErrWorkerGitHubBudgetMonitor       = workergithub.ErrBudgetMonitor
	ErrWorkerGitHubTokenResolution     = workergithub.ErrTokenResolution
	AsWorkerGitHubTokenResolutionError = workergithub.AsTokenResolutionError
	AsWorkerGitHubBudgetMonitorError   = workergithub.AsBudgetMonitorError
	PrepareSSHSource                   = workergithub.PrepareSSHSource
)

type (
	WorkerGitHubTokenResolutionError = workergithub.TokenResolutionError
	WorkerGitHubBudgetMonitorError   = workergithub.BudgetMonitorError
)
