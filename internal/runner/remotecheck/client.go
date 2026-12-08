package remotecheck

import (
	"context"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type Client interface {
	SubmitRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error)
	GetRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error)
	ClaimNextRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error)
	RenewRemoteCheckJobLease(ctx context.Context, jobID string, req tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error)
	CompleteRemoteCheckJob(ctx context.Context, jobID string, req tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error)
	CancelRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error)
}
