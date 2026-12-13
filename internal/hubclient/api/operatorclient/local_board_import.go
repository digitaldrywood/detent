package operatorclient

import (
	"context"
	"net/http"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/localboard"
)

type ProjectClient struct {
	native *api.NativeClient
}

func NewProject(native *api.NativeClient) *ProjectClient {
	return &ProjectClient{native: native}
}

func (c *ProjectClient) ImportLocalBoard(ctx context.Context, request localboard.Request) (localboard.Result, error) {
	var result localboard.Result
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/local-board-import", request, &result)
	return result, err
}
