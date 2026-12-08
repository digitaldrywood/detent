package sshexec

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	RemoteCheckSubmit = "remote_check.submit"
	RemoteCheckGet    = "remote_check.get"
	RemoteCheckCancel = "remote_check.cancel"
)

var errRemoteCheckWorkerMethodUnsupported = errors.New("SSH remote check client does not support worker operations")

type RemoteCheckClient struct{ Peer Caller }

func (c RemoteCheckClient) SubmitRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	var job tracker.RemoteCheckJob
	err := c.Peer.Call(ctx, RemoteCheckSubmit, &job, req)
	return job, err
}

func (c RemoteCheckClient) GetRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var job tracker.RemoteCheckJob
	err := c.Peer.Call(ctx, RemoteCheckGet, &job, jobID)
	return job, err
}

func (c RemoteCheckClient) CancelRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var job tracker.RemoteCheckJob
	err := c.Peer.Call(ctx, RemoteCheckCancel, &job, jobID)
	return job, err
}

func (c RemoteCheckClient) ClaimNextRemoteCheckJob(context.Context, tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	return tracker.RemoteCheckJob{}, false, errRemoteCheckWorkerMethodUnsupported
}

func (c RemoteCheckClient) RenewRemoteCheckJobLease(context.Context, string, tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	return tracker.RemoteCheckJobRenewResponse{}, errRemoteCheckWorkerMethodUnsupported
}

func (c RemoteCheckClient) CompleteRemoteCheckJob(context.Context, string, tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	return tracker.RemoteCheckJob{}, errRemoteCheckWorkerMethodUnsupported
}
