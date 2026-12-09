package leasestore

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type RemoteCheckQueueSummary struct {
	Count           int
	OldestCreatedAt time.Time
}

type RemoteCheckJobQueueReader interface {
	QueuedRemoteCheckJobSummary(ctx context.Context, project tracker.ProjectID, now time.Time, maxCount int) (RemoteCheckQueueSummary, error)
}

type RemoteCheckJobStore interface {
	SubmitRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobSubmitRequest, now time.Time) (tracker.RemoteCheckJob, error)
	GetRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string) (tracker.RemoteCheckJob, error)
	ClaimNextRemoteCheckJob(ctx context.Context, project tracker.ProjectID, leaseToken string, input tracker.RemoteCheckJobClaimRequest, now time.Time) (tracker.RemoteCheckJob, bool, error)
	RenewRemoteCheckJobLease(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobRenewRequest, now time.Time) (tracker.RemoteCheckJobRenewResponse, error)
	CompleteRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobCompleteRequest, now time.Time) (tracker.RemoteCheckJob, error)
	CancelRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, now time.Time) (tracker.RemoteCheckJob, error)
	CountClaimableRemoteCheckJobs(ctx context.Context, project tracker.ProjectID, runnerOS string, now time.Time, maxCount int) (int64, error)
	CountOrgRunningRemoteCheckJobs(ctx context.Context, now time.Time) (int64, error)
	ListRemoteCheckRunners(ctx context.Context, runnerIDs []string) (map[string]bool, error)
	SummarizeRemoteCheckJobs(ctx context.Context, project tracker.ProjectID, since, until time.Time, maxRows int) (tracker.RemoteCheckJobSummary, error)
}
