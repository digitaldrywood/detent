package validationclient

import (
	"context"
	"net/http"
	"net/url"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func (c *Client) SubmitRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobSubmitRequest) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/check-jobs", req, &result)
	return result, err
}

func (c *Client) GetRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.native.Transport().Request(ctx, http.MethodGet, c.native.Scope()+"/check-jobs/"+url.PathEscape(jobID), nil, &result)
	return result, err
}

func (c *Client) ClaimNextRemoteCheckJob(ctx context.Context, req tracker.RemoteCheckJobClaimRequest) (tracker.RemoteCheckJob, bool, error) {
	var result tracker.RemoteCheckJob
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/check-jobs/claim", req, &result)
	if err != nil {
		return tracker.RemoteCheckJob{}, false, err
	}
	if result.JobID == "" {
		return tracker.RemoteCheckJob{}, false, nil
	}
	return result, true, nil
}

func (c *Client) RenewRemoteCheckJobLease(ctx context.Context, jobID string, req tracker.RemoteCheckJobRenewRequest) (tracker.RemoteCheckJobRenewResponse, error) {
	var result tracker.RemoteCheckJobRenewResponse
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/check-jobs/"+url.PathEscape(jobID)+"/renew", req, &result)
	return result, err
}

func (c *Client) CompleteRemoteCheckJob(ctx context.Context, jobID string, req tracker.RemoteCheckJobCompleteRequest) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/check-jobs/"+url.PathEscape(jobID)+"/complete", req, &result)
	return result, err
}

func (c *Client) CancelRemoteCheckJob(ctx context.Context, jobID string) (tracker.RemoteCheckJob, error) {
	var result tracker.RemoteCheckJob
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/check-jobs/"+url.PathEscape(jobID)+"/cancel", nil, &result)
	return result, err
}
