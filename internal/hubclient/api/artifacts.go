package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (c *NativeClient) Artifacts(ctx context.Context, item tracker.NativeWorkItemID) ([]artifact.Reference, error) {
	var refs []artifact.Reference
	path, err := NativeItemPath(item)
	if err != nil {
		return nil, err
	}
	err = c.client.request(ctx, http.MethodGet, c.base()+path+"/artifacts", nil, &refs)
	return refs, err
}

func (c *NativeClient) AttemptArtifacts(ctx context.Context, item tracker.NativeWorkItemID, attemptID string) ([]artifact.Reference, error) {
	var refs []artifact.Reference
	path, err := NativeItemPath(item)
	if err != nil || !artifact.ValidID(attemptID, "attempt") {
		return nil, artifact.ErrInvalid
	}
	query := url.Values{}
	query.Set("attempt_id", attemptID)
	err = c.client.request(ctx, http.MethodGet, c.base()+path+"/artifacts?"+query.Encode(), nil, &refs)
	return refs, err
}

func (c *NativeClient) AttemptPendingArtifacts(ctx context.Context, item tracker.NativeWorkItemID, attemptID string) ([]artifact.PendingUpload, error) {
	var uploads []artifact.PendingUpload
	path, err := NativeItemPath(item)
	if err != nil || !artifact.ValidID(attemptID, "attempt") {
		return nil, artifact.ErrInvalid
	}
	query := url.Values{}
	query.Set("attempt_id", attemptID)
	query.Set("pending", "true")
	err = c.client.request(ctx, http.MethodGet, c.base()+path+"/artifacts?"+query.Encode(), nil, &uploads)
	return uploads, err
}

func (c *NativeClient) ArtifactGrant(ctx context.Context, item tracker.NativeWorkItemID, id string, revision int64) (artifact.Grant, error) {
	var grant artifact.Grant
	path, err := NativeItemPath(item)
	if err != nil || !artifact.ValidID(id, "artifact") {
		return grant, artifact.ErrInvalid
	}
	err = c.client.request(ctx, http.MethodPost, c.base()+path+"/artifacts/"+id+"/access", struct {
		Revision int64 `json:"revision"`
	}{revision}, &grant)
	return grant, err
}

func (c *NativeConnector) FetchArtifacts(ctx context.Context, item tracker.NativeWorkItemID) ([]artifact.Reference, error) {
	return c.client.Artifacts(ctx, item)
}

func (c *NativeClient) ArtifactReader(token string) *NativeClient {
	return &NativeClient{organization: c.organization, project: c.project, client: &Client{baseURL: c.client.baseURL, httpClient: c.client.currentHTTPClient(), tokenSource: func() string { return token }}}
}
