package operatorclient

import (
	"context"
	"net/http"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (c *ProjectClient) IntakeSource(ctx context.Context, id tracker.NativeWorkItemID, request tracker.GitHubIntake) (tracker.NativeIssue, error) {
	var issue tracker.NativeIssue
	path, err := api.NativeItemPath(id)
	if err != nil {
		return issue, err
	}
	err = c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+path+"/source-intake", request, &issue)
	return issue, err
}
