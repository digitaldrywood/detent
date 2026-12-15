package dispatch

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/hubclient/api/validationclient"
	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type schedulerRemoteCheckClient struct {
	scheduler *Scheduler
	project   string
}

func (s *Scheduler) RemoteCheckClient(project string) remotecheck.Client {
	return schedulerRemoteCheckClient{scheduler: s, project: project}
}

func (s *Scheduler) IsolationTier() string {
	if s == nil || s.client == nil {
		return ""
	}
	return s.client.IsolationTier()
}

func (s schedulerRemoteCheckClient) native() (*NativeClient, error) {
	connector := s.scheduler.nativeProject(s.project)
	if connector == nil || connector.NativeClient() == nil {
		return nil, errors.New("project is not a native Hub project")
	}
	return connector.NativeClient(), nil
}

func (s schedulerRemoteCheckClient) SubmitRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJob{}, err
	}
	return validationclient.New(native).SubmitRemoteCheckJob(ctx, req)
}

func (s schedulerRemoteCheckClient) GetRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJob{}, err
	}
	return validationclient.New(native).GetRemoteCheckJob(ctx, jobID)
}

func (s schedulerRemoteCheckClient) ClaimNextRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	if s.scheduler.projectRequirementsBlocked != nil && s.scheduler.projectRequirementsBlocked(s.project) {
		return tracker.RemoteCheckJob{}, false, nil
	}
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJob{}, false, err
	}
	return validationclient.New(native).ClaimNextRemoteCheckJob(ctx, req)
}

func (s schedulerRemoteCheckClient) RenewRemoteCheckJobLease(ctx context.Context, jobID string, req tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJobRenewResponse{}, err
	}
	return validationclient.New(native).RenewRemoteCheckJobLease(ctx, jobID, req)
}

func (s schedulerRemoteCheckClient) CompleteRemoteCheckJob(ctx context.Context, jobID string, req tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJob{}, err
	}
	return validationclient.New(native).CompleteRemoteCheckJob(ctx, jobID, req)
}

func (s schedulerRemoteCheckClient) CancelRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	native, err := s.native()
	if err != nil {
		return tracker.RemoteCheckJob{}, err
	}
	return validationclient.New(native).CancelRemoteCheckJob(ctx, jobID)
}
