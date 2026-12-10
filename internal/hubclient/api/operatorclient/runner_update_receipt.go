package operatorclient

import (
	"context"
	"net/http"
	"net/url"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func (c *Client) runnerReceiptPath() (string, error) {
	file, err := runnerauth.Load(c.client.IdentityFile())
	if err != nil {
		return "", err
	}
	base, err := api.RunnerOrganizationPath(file.Identity.OrganizationID)
	if err != nil {
		return "", err
	}
	return base + "/runners/" + url.PathEscape(file.Identity.RunnerID) + "/update/receipt", nil
}

func (c *Client) RunnerUpdateReceipt(ctx context.Context) (*runnerauth.UpdateReceipt, error) {
	path, err := c.runnerReceiptPath()
	if err != nil {
		return nil, err
	}
	var receipt *runnerauth.UpdateReceipt
	err = c.client.Request(ctx, http.MethodGet, path, nil, &receipt)
	return receipt, err
}

func (c *Client) StoreRunnerUpdateReceipt(ctx context.Context, receipt *runnerauth.UpdateReceipt, running runnerauth.BuildEvidence) error {
	path, err := c.runnerReceiptPath()
	if err != nil {
		return err
	}
	return c.client.Request(ctx, http.MethodPut, path, struct {
		Receipt *runnerauth.UpdateReceipt `json:"receipt"`
		Running runnerauth.BuildEvidence  `json:"running"`
	}{receipt, running}, nil)
}
