package validationclient

import (
	"context"
	"net/http"
	"net/url"

	"github.com/digitaldrywood/detent/internal/gotestreceipt"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
)

type Client struct {
	native *api.NativeClient
}

func New(native *api.NativeClient) *Client {
	return &Client{native: native}
}

func (c *Client) AttestGoTestReceipts(ctx context.Context) (gotestreceipt.Attestation, error) {
	var attestation gotestreceipt.Attestation
	err := c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/go-test-receipts/attestations", nil, &attestation)
	return attestation, err
}

func (c *Client) LookupGoTestReceipts(ctx context.Context, key string) ([]gotestreceipt.Candidate, error) {
	var response goTestReceiptCandidates
	if err := c.native.Transport().Request(ctx, http.MethodGet, c.native.Scope()+"/go-test-receipts?key="+url.QueryEscape(key), nil, &response); err != nil {
		return nil, err
	}
	return response.Candidates, nil
}

func (c *Client) RecordGoTestReceipt(ctx context.Context, receipt gotestreceipt.Receipt) error {
	return c.native.Transport().Request(ctx, http.MethodPost, c.native.Scope()+"/go-test-receipts", receipt, nil)
}

func (c *Client) GoTestReceipts() gotestreceipt.Store {
	return nativeGoTestReceipts{client: c}
}

type goTestReceiptCandidates struct {
	Candidates []gotestreceipt.Candidate `json:"candidates"`
}

type nativeGoTestReceipts struct {
	client *Client
}

func (s nativeGoTestReceipts) Attest(ctx context.Context) (gotestreceipt.Attestation, error) {
	return s.client.AttestGoTestReceipts(ctx)
}

func (s nativeGoTestReceipts) Lookup(ctx context.Context, key string) ([]gotestreceipt.Candidate, error) {
	return s.client.LookupGoTestReceipts(ctx, key)
}

func (s nativeGoTestReceipts) Record(ctx context.Context, receipt gotestreceipt.Receipt) error {
	return s.client.RecordGoTestReceipt(ctx, receipt)
}
