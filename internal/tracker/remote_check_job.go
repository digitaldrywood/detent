package tracker

import "time"

const (
	RemoteCheckJobStatusQueued    = "queued"
	RemoteCheckJobStatusRunning   = "running"
	RemoteCheckJobStatusCompleted = "completed"
	RemoteCheckJobStatusFailed    = "failed"
	RemoteCheckJobStatusCancelled = "cancelled"

	RemoteCheckFailureNone     = ""
	RemoteCheckFailureSource   = "source"
	RemoteCheckFailureInstance = "instance"
)

type RemoteCheckJob struct {
	OrganizationID      OrganizationID `json:"organization_id"`
	ProjectID           ProjectID      `json:"project_id"`
	JobID               string         `json:"job_id"`
	IdempotencyKey      string         `json:"idempotency_key"`
	WorkItemID          string         `json:"work_item_id,omitempty"`
	HeadSHA             string         `json:"head_sha"`
	BaseSHA             string         `json:"base_sha,omitempty"`
	GitRef              string         `json:"git_ref,omitempty"`
	Command             string         `json:"command"`
	RequiredCapability  string         `json:"required_capability,omitempty"`
	RequiredOS          string         `json:"required_os,omitempty"`
	RequiredArch        string         `json:"required_arch,omitempty"`
	Status              string         `json:"status"`
	RequestedByRunnerID string         `json:"requested_by_runner_id,omitempty"`
	ClaimedByRunnerID   string         `json:"claimed_by_runner_id,omitempty"`
	LeaseToken          string         `json:"lease_token,omitempty"`
	LeaseExpiresAt      *time.Time     `json:"lease_expires_at,omitempty"`
	Attempt             int            `json:"attempt"`
	MaxAttempts         int            `json:"max_attempts"`
	ExitCode            *int           `json:"exit_code,omitempty"`
	OutputSummary       string         `json:"output_summary,omitempty"`
	OutputTruncated     bool           `json:"output_truncated,omitempty"`
	OutputBytes         int64          `json:"output_bytes,omitempty"`
	ArtifactID          string         `json:"artifact_id,omitempty"`
	RunnerOS            string         `json:"runner_os,omitempty"`
	RunnerArch          string         `json:"runner_arch,omitempty"`
	GoVersion           string         `json:"go_version,omitempty"`
	FailureAttribution  string         `json:"failure_attribution,omitempty"`
	ReusedReceipt       bool           `json:"reused_receipt,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	StartedAt           *time.Time     `json:"started_at,omitempty"`
	FinishedAt          *time.Time     `json:"finished_at,omitempty"`
	UpdatedAt           time.Time      `json:"updated_at"`
}

type RemoteCheckJobSubmitRequest struct {
	IdempotencyKey      string `json:"idempotency_key"`
	WorkItemID          string `json:"work_item_id,omitempty"`
	HeadSHA             string `json:"head_sha"`
	BaseSHA             string `json:"base_sha,omitempty"`
	GitRef              string `json:"git_ref,omitempty"`
	Command             string `json:"command"`
	RequiredCapability  string `json:"required_capability,omitempty"`
	RequiredOS          string `json:"required_os,omitempty"`
	RequiredArch        string `json:"required_arch,omitempty"`
	RequiredGoVersion   string `json:"required_go_version,omitempty"`
	RequestedByRunnerID string `json:"requested_by_runner_id,omitempty"`
	MaxAttempts         int    `json:"max_attempts,omitempty"`
	AllowReceiptReuse   bool   `json:"allow_receipt_reuse,omitempty"`
}

type RemoteCheckJobClaimRequest struct {
	RunnerID            string   `json:"runner_id"`
	RunnerOS            string   `json:"runner_os"`
	RunnerArch          string   `json:"runner_arch"`
	Capabilities        []string `json:"capabilities,omitempty"`
	LeaseDurationSecond int      `json:"lease_duration_seconds,omitempty"`
	MaxOrgRunning       int      `json:"max_org_running,omitempty"`
}

type RemoteCheckJobRenewRequest struct {
	RunnerID            string `json:"runner_id"`
	LeaseToken          string `json:"lease_token"`
	LeaseDurationSecond int    `json:"lease_duration_seconds,omitempty"`
	OutputSummary       string `json:"output_summary,omitempty"`
	OutputTruncated     bool   `json:"output_truncated,omitempty"`
	OutputBytes         int64  `json:"output_bytes,omitempty"`
}

type RemoteCheckJobRenewResponse struct {
	Job       *RemoteCheckJob `json:"job,omitempty"`
	Cancelled bool            `json:"cancelled"`
}

type RemoteCheckJobCompleteRequest struct {
	RunnerID           string `json:"runner_id"`
	LeaseToken         string `json:"lease_token"`
	ExitCode           int    `json:"exit_code"`
	OutputSummary      string `json:"output_summary,omitempty"`
	OutputTruncated    bool   `json:"output_truncated,omitempty"`
	ArtifactID         string `json:"artifact_id,omitempty"`
	RunnerOS           string `json:"runner_os"`
	RunnerArch         string `json:"runner_arch"`
	GoVersion          string `json:"go_version,omitempty"`
	FailureAttribution string `json:"failure_attribution,omitempty"`
}

type RemoteCheckJobSummary struct {
	TotalJobs             int64
	QueuedJobs            int64
	RunningJobs           int64
	SucceededJobs         int64
	FailedJobs            int64
	CancelledJobs         int64
	FailedSourceJobs      int64
	FailedInstanceJobs    int64
	FailedOtherJobs       int64
	ClaimedJobs           int64
	FinishedJobs          int64
	QueueWaitP50Seconds   float64
	QueueWaitP90Seconds   float64
	RunDurationP50Seconds float64
	RunDurationP90Seconds float64
	SpriteActiveMinutes   float64
}
