package operatorclient

import "github.com/digitaldrywood/detent/internal/hubclient/api"

type ProjectClient struct {
	native *api.NativeClient
}

func NewProject(native *api.NativeClient) *ProjectClient {
	return &ProjectClient{native: native}
}
