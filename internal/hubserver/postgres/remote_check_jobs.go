package postgres

import (
	"context"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/runnerfleet"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *session) SubmitRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobSubmitRequest, now time.Time) (tracker.RemoteCheckJob, error) {
	return runnerfleet.SubmitRemoteCheckJob(ctx, s.transactionHandle(), project, jobID, input, now)
}

func (s *session) GetRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string) (tracker.RemoteCheckJob, error) {
	return runnerfleet.GetRemoteCheckJob(ctx, s.transactionHandle(), project, jobID)
}

func (s *session) CountClaimableRemoteCheckJobs(ctx context.Context, project tracker.ProjectID, runnerOS string, now time.Time, maxCount int) (int64, error) {
	return runnerfleet.CountClaimableRemoteCheckJobs(ctx, s.transactionHandle(), project, runnerOS, now, maxCount)
}

func (s *session) CountOrgRunningRemoteCheckJobs(ctx context.Context, now time.Time) (int64, error) {
	return runnerfleet.CountOrgRunningRemoteCheckJobs(ctx, s.transactionHandle(), now)
}

func (s *session) ListRemoteCheckRunners(ctx context.Context, runnerIDs []string) (map[string]bool, error) {
	return runnerfleet.ListRemoteCheckRunners(ctx, s.transactionHandle(), runnerIDs)
}

func (s *session) QueuedRemoteCheckJobSummary(ctx context.Context, project tracker.ProjectID, now time.Time, maxCount int) (leasestore.RemoteCheckQueueSummary, error) {
	return runnerfleet.QueuedRemoteCheckJobSummary(ctx, s.transactionHandle(), project, now, maxCount)
}

func (s *session) SummarizeRemoteCheckJobs(ctx context.Context, project tracker.ProjectID, since, until time.Time, maxRows int) (tracker.RemoteCheckJobSummary, error) {
	return runnerfleet.SummarizeRemoteCheckJobs(ctx, s.transactionHandle(), project, since, until, maxRows)
}

func (s *session) ClaimNextRemoteCheckJob(ctx context.Context, project tracker.ProjectID, leaseToken string, input tracker.RemoteCheckJobClaimRequest, now time.Time) (tracker.RemoteCheckJob, bool, error) {
	return runnerfleet.ClaimNextRemoteCheckJob(ctx, s.transactionHandle(), project, leaseToken, input, now)
}

func (s *session) RenewRemoteCheckJobLease(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobRenewRequest, now time.Time) (tracker.RemoteCheckJobRenewResponse, error) {
	return runnerfleet.RenewRemoteCheckJobLease(ctx, s.transactionHandle(), project, jobID, input, now)
}

func (s *session) CompleteRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, input tracker.RemoteCheckJobCompleteRequest, now time.Time) (tracker.RemoteCheckJob, error) {
	return runnerfleet.CompleteRemoteCheckJob(ctx, s.transactionHandle(), project, jobID, input, now)
}

func (s *session) CancelRemoteCheckJob(ctx context.Context, project tracker.ProjectID, jobID string, now time.Time) (tracker.RemoteCheckJob, error) {
	return runnerfleet.CancelRemoteCheckJob(ctx, s.transactionHandle(), project, jobID, now)
}
