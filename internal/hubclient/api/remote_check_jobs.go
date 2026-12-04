package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (c *NativeClient) SubmitRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.client.request(ctx, http.MethodPost, c.base()+"/check-jobs", req, &result)
	return result, err
}

func (c *NativeClient) GetRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.client.request(ctx, http.MethodGet, c.base()+"/check-jobs/"+url.PathEscape(jobID), nil, &result)
	return result, err
}

func (c *NativeClient) ClaimNextRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	var result tracker.RemoteCheckJob
	err := c.client.request(ctx, http.MethodPost, c.base()+"/check-jobs/claim", req, &result)
	if err != nil {
		return tracker.RemoteCheckJob{}, false, err
	}
	if result.JobID == "" {
		return tracker.RemoteCheckJob{}, false, nil
	}
	return result, true, nil
}

func (c *NativeClient) RenewRemoteCheckJobLease(ctx context.Context, jobID string, req tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	var result tracker.RemoteCheckJobRenewResponse
	err := c.client.request(ctx, http.MethodPost, c.base()+"/check-jobs/"+url.PathEscape(jobID)+"/renew", req, &result)
	return result, err
}

func (c *NativeClient) CompleteRemoteCheckJob(ctx context.Context, jobID string, req tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.client.request(ctx, http.MethodPost, c.base()+"/check-jobs/"+url.PathEscape(jobID)+"/complete", req, &result)
	return result, err
}

func (c *NativeClient) CancelRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.client.request(ctx, http.MethodPost, c.base()+"/check-jobs/"+url.PathEscape(jobID)+"/cancel", nil, &result)
	return result, err
}
