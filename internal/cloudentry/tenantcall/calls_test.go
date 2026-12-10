package tenantcall

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

type sizedTransport struct{ size int }

func (t sizedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), t.size)))}, nil
}

func TestMachineCallRefusesOversizedTenantAnswers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		path        string
		requestBody string
		size        int
		wantErr     bool
	}{
		{name: "at the limit", size: tenantCallResponseLimit},
		{name: "one byte over", size: tenantCallResponseLimit + 1, wantErr: true},
		{name: "export above ordinary transport limit", path: "/internal/v1/keys/call", requestBody: `{"name":"work_bulk_export"}`, size: mcp.MaxHTTPResponseBytes + 1},
		{name: "export at limit", path: "/internal/v1/keys/call", requestBody: `{"name":"work_bulk_export"}`, size: operatortool.WorkBulkExportMaxBytes},
		{name: "export over limit", path: "/internal/v1/keys/call", requestBody: `{"name":"work_bulk_export"}`, size: operatortool.WorkBulkExportMaxBytes + 1, wantErr: true},
		{name: "ordinary tool retains limit", path: "/internal/v1/keys/call", requestBody: `{"name":"work_list"}`, size: mcp.MaxHTTPResponseBytes + 1, wantErr: true},
		{name: "catalog retains limit", path: "/internal/v1/keys/catalog", size: mcp.MaxHTTPResponseBytes + 1, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			seed := make([]byte, ed25519.SeedSize)
			service := New(Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(seed), Now: time.Now,
				Transport: func(tenant.Organization) (http.RoundTripper, error) { return sizedTransport{size: test.size}, nil }})
			organization := tenant.Organization{ID: "org_limit", ProviderID: "porg_limit", Name: "Limit", Generation: 1}
			path := test.path
			if path == "" {
				path = "/api/v2/organizations/org_limit/entitlements"
			}
			status, body, err := service.MachineCall(t.Context(), organization, http.MethodPost, path, []byte(test.requestBody), "token")
			if test.wantErr {
				if err == nil || !strings.Contains(err.Error(), "exceeds") {
					t.Fatalf("machineCall() = %d, %d bytes, %v; want a size error", status, len(body), err)
				}
				return
			}
			if err != nil || status != http.StatusOK || len(body) != test.size {
				t.Fatalf("machineCall() = %d, %d bytes, %v", status, len(body), err)
			}
		})
	}
}

type delayedTransport struct {
	delay time.Duration
	body  string
}

func (d delayedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	timer := time.NewTimer(d.delay)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-timer.C:
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(d.body)),
		}, nil
	}
}

func TestSignedCallWaitForChangesTimeout(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		requestBody string
		delay       time.Duration
		wantErr     bool
	}{
		{
			name:        "default 25s wait succeeds past 15s",
			requestBody: `{"name":"wait_for_changes","arguments":{"project_id":"prj_1","work_item_ids":["wi_1"]}}`,
			delay:       time.Duration(operatortool.DefaultWaitSeconds) * time.Second,
		},
		{
			name:        "max 30s wait succeeds past 15s",
			requestBody: `{"name":"wait_for_changes","arguments":{"project_id":"prj_1","work_item_ids":["wi_1"],"timeout_seconds":30}}`,
			delay:       time.Duration(operatortool.MaxWaitSeconds) * time.Second,
		},
		{
			name:        "runner 25s wait succeeds past 15s",
			requestBody: `{"name":"wait_for_changes","arguments":{"runner_ids":["runner_1"]}}`,
			delay:       time.Duration(operatortool.DefaultWaitSeconds) * time.Second,
		},
		{
			name:        "zero wait keeps 15s timeout",
			requestBody: `{"name":"wait_for_changes","arguments":{"project_id":"prj_1","work_item_ids":["wi_1"],"timeout_seconds":0}}`,
			delay:       16 * time.Second,
			wantErr:     true,
		},
		{
			name:        "ordinary tool keeps 15s timeout",
			requestBody: `{"name":"work_list","arguments":{"project_id":"prj_1"}}`,
			delay:       16 * time.Second,
			wantErr:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				seed := make([]byte, ed25519.SeedSize)
				service := New(Deps{
					Issuer:     "entry",
					SigningKey: ed25519.NewKeyFromSeed(seed),
					Now:        time.Now,
					Transport: func(tenant.Organization) (http.RoundTripper, error) {
						return delayedTransport{delay: test.delay, body: `{"project_id":"prj_1","cursor":"cur_1","sequence":1,"changes":[],"timed_out":true}`}, nil
					},
				})
				organization := tenant.Organization{ID: "org_wait", ProviderID: "porg_wait", Name: "Wait", Generation: 1}
				status, body, err := service.MachineCall(t.Context(), organization, http.MethodPost, "/internal/v1/keys/call", []byte(test.requestBody), "token")
				if test.wantErr {
					if err == nil {
						t.Fatalf("MachineCall() = %d %s, want timeout error", status, string(body))
					}
					return
				}
				if err != nil || status != http.StatusOK {
					t.Fatalf("MachineCall() = %d %s, err = %v", status, string(body), err)
				}
			})
		})
	}
}

func TestValidateWaitAccessClaimsRunners(t *testing.T) {
	t.Parallel()
	runnerArgs := map[string]json.RawMessage{"runner_ids": json.RawMessage(`["runner_1"]`)}
	adminAll := cloudassert.Claims{
		Role: "admin",
		Key:  &apikey.KeyAuthority{Permission: apikey.ScopeAdmin, ProjectContext: apikey.ProjectContext{Access: "all"}},
	}
	for _, tc := range []struct {
		name      string
		delivered cloudassert.Claims
		refreshed cloudassert.Claims
		wantErr   bool
	}{
		{
			name:      "admin all projects allowed",
			delivered: adminAll,
			refreshed: adminAll,
		},
		{
			name:      "downgraded to read key denied",
			delivered: adminAll,
			refreshed: cloudassert.Claims{Role: "admin", Key: &apikey.KeyAuthority{Permission: apikey.ScopeRead, ProjectContext: apikey.ProjectContext{Access: "all"}}},
			wantErr:   true,
		},
		{
			name:      "restricted project access denied",
			delivered: adminAll,
			refreshed: cloudassert.Claims{Role: "admin", Key: &apikey.KeyAuthority{Permission: apikey.ScopeAdmin, ProjectContext: apikey.ProjectContext{Access: "selected"}}},
			wantErr:   true,
		},
		{
			name:      "blocked project denied",
			delivered: adminAll,
			refreshed: cloudassert.Claims{Role: "admin", Key: &apikey.KeyAuthority{Permission: apikey.ScopeAdmin, ProjectContext: apikey.ProjectContext{Access: "all"}, BlockedProjects: []string{"prj_1"}}},
			wantErr:   true,
		},
		{
			name:      "downgraded to viewer denied",
			delivered: adminAll,
			refreshed: cloudassert.Claims{Role: "viewer", Key: &apikey.KeyAuthority{Permission: apikey.ScopeAdmin, ProjectContext: apikey.ProjectContext{Access: "all"}}},
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateWaitAccessClaims(tc.delivered, tc.refreshed, runnerArgs)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateWaitAccessClaims() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateWaitAccessClaims() error = %v", err)
			}
		})
	}
}
