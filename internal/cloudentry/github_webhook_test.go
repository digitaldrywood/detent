package cloudentry

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/cloudentry/webhooks"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestSharedEntryProxyGitHubRouteRefreshIsolation(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRefresh) }) })

	var alphaRefreshCalls atomic.Int64
	var refreshCanceled atomic.Bool
	var failAlphaRefresh atomic.Bool
	var alphaDeliveries, betaDeliveries atomic.Int64

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					w.Header().Set("Content-Type", "application/json")
					if organization.ID == "org_beta" {
						_, _ = w.Write([]byte(`["example-org/beta","example-org/shared"]`))
						return
					}
					if failAlphaRefresh.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					switch alphaRefreshCalls.Add(1) {
					case 1:
						_, _ = w.Write([]byte(`["example-org/alpha"]`))
					case 2:
						close(refreshStarted)
						select {
						case <-releaseRefresh:
							_, _ = w.Write([]byte(`["example-org/alpha-updated"]`))
						case <-r.Context().Done():
							refreshCanceled.Store(true)
							w.WriteHeader(http.StatusServiceUnavailable)
						}
					default:
						_, _ = w.Write([]byte(`["example-org/alpha-updated","example-org/shared"]`))
					}
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"duplicate":false}`))
				case "/api/v2/organizations/org_alpha/test-mutation",
					"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
					w.WriteHeader(http.StatusOK)
				default:
					response, err := next.RoundTrip(r)
					if err != nil {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					defer func() { _ = response.Body.Close() }()
					for key, values := range response.Header {
						for _, value := range values {
							w.Header().Add(key, value)
						}
					}
					w.WriteHeader(response.StatusCode)
					_, _ = io.Copy(w, response.Body)
				}
			})}, nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "example-delivery")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()
	mutationDone := make(chan struct{})
	mutationRec := httptest.NewRecorder()
	go func() {
		defer close(mutationDone)
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/test-mutation", strings.NewReader(`{}`)).WithContext(reqCtx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		f.service.Handler().ServeHTTP(mutationRec, req)
	}()

	select {
	case <-refreshStarted:
	case <-mutationDone:
		t.Fatalf("mutation finished without triggering GitHub route refresh: status=%d body=%s", mutationRec.Code, mutationRec.Body.String())
	case <-t.Context().Done():
		t.Fatal("mutation did not trigger GitHub route refresh")
	}

	cancelReq()

	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
		t.Fatalf("beta webhook during canceled alpha mutation = %d deliveries=%d body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}

	releaseOnce.Do(func() { close(releaseRefresh) })
	<-mutationDone

	if refreshCanceled.Load() {
		t.Fatal("caller context cancellation canceled GitHub route refresh")
	}
	if rec := sendWebhook("example-org/alpha-updated"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 1 {
		t.Fatalf("alpha webhook after caller-canceled mutation = %d deliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), rec.Body.String())
	}

	failAlphaRefresh.Store(true)
	req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"example-org/shared"}`)).WithContext(t.Context())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", testPublicURL)
	req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	failRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(failRec, req)
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("failed refresh mutation status = %d, want 502", failRec.Code)
	}

	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 2 {
		t.Fatalf("beta webhook after alpha refresh failure = %d deliveries=%d body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}
	for _, repo := range []string{"example-org/alpha-updated", "example-org/shared", "example-org/unmapped"} {
		if rec := sendWebhook(repo); rec.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
			t.Fatalf("%s webhook after alpha refresh failure = %d alphaDeliveries=%d betaDeliveries=%d body=%s", repo, rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
		}
	}

	failAlphaRefresh.Store(false)
	alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
		t.Fatal(err)
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 2 || betaDeliveries.Load() != 3 {
		t.Fatalf("shared webhook after alpha recovery = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
}

func TestSharedEntryProxyGitHubMCPBindReadFailureReconcilesRoutes(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	var failAlphaRefresh atomic.Bool
	var alphaBound atomic.Bool
	var alphaDeliveries, betaDeliveries atomic.Int64

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`["example-org/beta","example-org/shared"]`)),
							Request:    r,
						}, nil
					}
					if failAlphaRefresh.Load() {
						return &http.Response{
							StatusCode: http.StatusServiceUnavailable,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    r,
						}, nil
					}
					body := `["example-org/alpha"]`
					if alphaBound.Load() {
						body = `["example-org/alpha","example-org/shared"]`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    r,
					}, nil
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
						Request:    r,
					}, nil
				case "/organizations/org_alpha/mcp":
					alphaBound.Store(true)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       errReadCloser{err: io.ErrUnexpectedEOF},
						Request:    r,
					}, nil
				default:
					return next.RoundTrip(r)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "example-delivery")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	bindMCP := func() *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/mcp", strings.NewReader(`{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/shared"}}}}`)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	failAlphaRefresh.Store(true)
	if rec := bindMCP(); rec.Code != http.StatusBadGateway {
		t.Fatalf("mcp bind with failing body read and refresh status = %d, want 502", rec.Code)
	}
	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
		t.Fatalf("beta exclusive webhook after mcp read+refresh failure = %d betaDeliveries=%d body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 1 {
		t.Fatalf("shared webhook after mcp read+refresh failure = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}

	failAlphaRefresh.Store(false)
	if rec := bindMCP(); rec.Code != http.StatusBadGateway {
		t.Fatalf("mcp bind with failing body read and healthy refresh status = %d, want 502", rec.Code)
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
		t.Fatalf("shared webhook after mcp read failure with detached reconciliation = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
}

func TestSharedEntryProxyGitHubPreHeaderErrorReconcilesRoutes(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	mutationEntered := make(chan struct{})
	blockFirstAsyncRefresh := make(chan struct{})
	firstAsyncRefreshStarted := make(chan struct{})
	var releaseFirstAsyncRefreshOnce sync.Once
	releaseFirstAsyncRefresh := func() {
		releaseFirstAsyncRefreshOnce.Do(func() { close(blockFirstAsyncRefresh) })
	}
	t.Cleanup(releaseFirstAsyncRefresh)

	var alphaRefreshCalls atomic.Int64
	var gateFirstAsyncRefresh atomic.Bool
	var failAlphaRefresh atomic.Bool
	var alphaSharedBound atomic.Bool
	var alphaMCPSlotBound atomic.Bool
	var refreshCanceled atomic.Bool
	var alphaDeliveries, betaDeliveries atomic.Int64

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`["example-org/beta","example-org/shared","example-org/shared-mcp"]`)),
							Request:    r,
						}, nil
					}
					if gateFirstAsyncRefresh.CompareAndSwap(true, false) {
						close(firstAsyncRefreshStarted)
						select {
						case <-blockFirstAsyncRefresh:
						case <-r.Context().Done():
							refreshCanceled.Store(true)
							return nil, r.Context().Err()
						}
					}
					alphaRefreshCalls.Add(1)
					if r.Context().Err() != nil {
						refreshCanceled.Store(true)
						return nil, r.Context().Err()
					}
					if failAlphaRefresh.Load() {
						return &http.Response{
							StatusCode: http.StatusServiceUnavailable,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    r,
						}, nil
					}
					repos := []string{"example-org/alpha"}
					if alphaSharedBound.Load() {
						repos = append(repos, "example-org/shared")
					}
					if alphaMCPSlotBound.Load() {
						repos = append(repos, "example-org/shared-mcp")
					}
					raw, err := json.Marshal(repos)
					if err != nil {
						return nil, err
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(string(raw))),
						Request:    r,
					}, nil
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
						Request:    r,
					}, nil
				case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
					alphaSharedBound.Store(true)
					close(mutationEntered)
					<-r.Context().Done()
					return nil, r.Context().Err()
				case "/organizations/org_alpha/mcp":
					alphaMCPSlotBound.Store(true)
					return nil, io.ErrUnexpectedEOF
				default:
					return next.RoundTrip(r)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "example-delivery")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()
	mutationDone := make(chan struct{})
	mutationRec := httptest.NewRecorder()
	go func() {
		defer close(mutationDone)
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"example-org/shared"}`)).WithContext(reqCtx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		f.service.Handler().ServeHTTP(mutationRec, req)
	}()

	select {
	case <-mutationEntered:
	case <-mutationDone:
		t.Fatalf("mutation finished before entering transport: status=%d body=%s", mutationRec.Code, mutationRec.Body.String())
	case <-t.Context().Done():
		t.Fatal("mutation did not enter transport")
	}

	gateFirstAsyncRefresh.Store(true)
	cancelReq()
	<-mutationDone

	select {
	case <-firstAsyncRefreshStarted:
	case <-t.Context().Done():
		t.Fatal("async route refresh did not start after caller-canceled pre-header error")
	}
	releaseFirstAsyncRefresh()
	testenv.WaitUntil(t, t.Context(), func() error {
		f.service.routeRefreshMu.Lock()
		workers := f.service.routeRefreshWorkers
		queued := len(f.service.routeRefreshOrder)
		f.service.routeRefreshMu.Unlock()
		if workers != 0 || queued != 0 {
			return errors.New("waiting for async route refresh worker to finish")
		}
		return nil
	})

	if refreshCanceled.Load() {
		t.Fatal("caller context cancellation canceled GitHub route reconciliation after pre-header transport error")
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 1 {
		t.Fatalf("shared webhook after caller-canceled committed mutation = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 2 {
		t.Fatalf("beta exclusive webhook after caller-canceled committed mutation = %d betaDeliveries=%d body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}

	failAlphaRefresh.Store(true)
	beforeMCPRefreshCalls := alphaRefreshCalls.Load()
	mcpReq := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/mcp", strings.NewReader(`{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/shared-mcp"}}}}`)).WithContext(t.Context())
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Origin", testPublicURL)
	mcpReq.Header.Set("X-CSRF-Token", bootstrap.CSRF)
	for _, cookie := range cookies {
		mcpReq.AddCookie(cookie)
	}
	mcpRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusBadGateway {
		t.Fatalf("mcp bind pre-header transport failure status = %d, want 502", mcpRec.Code)
	}
	testenv.WaitUntil(t, t.Context(), func() error {
		if alphaRefreshCalls.Load() <= beforeMCPRefreshCalls {
			return errors.New("waiting for failed async refresh attempt")
		}
		f.service.routeRefreshMu.Lock()
		workers := f.service.routeRefreshWorkers
		queued := len(f.service.routeRefreshOrder)
		f.service.routeRefreshMu.Unlock()
		if workers != 0 || queued != 0 {
			return errors.New("waiting for failed async refresh worker to exit")
		}
		return nil
	})

	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 3 {
		t.Fatalf("beta exclusive webhook after alpha pre-header failure and failed refresh = %d betaDeliveries=%d body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/shared-mcp"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 4 {
		t.Fatalf("shared-mcp webhook after alpha pre-header failure and failed refresh = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/alpha-unmapped"); rec.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 4 {
		t.Fatalf("unmapped webhook after alpha pre-header failure and failed refresh = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}

	failAlphaRefresh.Store(false)
	alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
		t.Fatal(err)
	}
	if alphaDeliveries.Load() != 2 || betaDeliveries.Load() != 4 {
		t.Fatalf("deferred shared-mcp replay after alpha recovery: alphaDeliveries=%d betaDeliveries=%d, want 2 and 4", alphaDeliveries.Load(), betaDeliveries.Load())
	}
	if rec := sendWebhook("example-org/shared-mcp"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 3 || betaDeliveries.Load() != 5 {
		t.Fatalf("shared-mcp webhook after alpha recovery = %d alphaDeliveries=%d betaDeliveries=%d body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
}

func TestSharedEntryProxyGitHubSaturatedQueuePreservesPendingSharedBinding(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	var alphaDeliveries, betaDeliveries atomic.Int64
	var alphaBoundShared atomic.Bool

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`["example-org/beta","example-org/shared"]`)),
							Request:    r,
						}, nil
					}
					repos := `["example-org/alpha"]`
					if alphaBoundShared.Load() {
						repos = `["example-org/alpha","example-org/shared"]`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(repos)),
						Request:    r,
					}, nil
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
						Request:    r,
					}, nil
				case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
					alphaBoundShared.Store(true)
					return nil, io.ErrUnexpectedEOF
				default:
					return next.RoundTrip(r)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	f.service.routeRefreshMu.Lock()
	f.service.routeRefreshQueued = make(map[string]Organization, maxQueuedGitHubRouteRefreshes)
	f.service.routeRefreshOrder = make([]string, 0, maxQueuedGitHubRouteRefreshes)
	for i := range maxQueuedGitHubRouteRefreshes {
		id := fmt.Sprintf("org_queued_%04d", i)
		f.service.routeRefreshQueued[id] = Organization{ID: id, State: "ready", Generation: 1}
		f.service.routeRefreshOrder = append(f.service.routeRefreshOrder, id)
	}
	f.service.routeRefreshMu.Unlock()
	t.Cleanup(func() {
		f.service.routeRefreshMu.Lock()
		f.service.routeRefreshQueued = nil
		f.service.routeRefreshOrder = nil
		f.service.routeRefreshMu.Unlock()
	})

	bindReq := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"example-org/shared"}`)).WithContext(t.Context())
	bindReq.Header.Set("Content-Type", "application/json")
	bindReq.Header.Set("Origin", testPublicURL)
	bindReq.Header.Set("X-CSRF-Token", bootstrap.CSRF)
	for _, cookie := range cookies {
		bindReq.AddCookie(cookie)
	}
	bindRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(bindRec, bindReq)
	if bindRec.Code != http.StatusBadGateway {
		t.Fatalf("bind pre-header error status = %d, want 502", bindRec.Code)
	}

	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "saturated-queue-delivery")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
		t.Fatalf("healthy beta exclusive webhook under saturated queue = %d betaDeliveries=%d, want 202 and 1 body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 2 {
		t.Fatalf("newly shared repo webhook under saturated queue = %d alphaDeliveries=%d betaDeliveries=%d, want 202 and 0/2 body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
	if rec := sendWebhook("example-org/alpha"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable alpha repo webhook under saturated queue = %d, want 503 body=%s", rec.Code, rec.Body.String())
	}

	alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
		t.Fatal(err)
	}
	if alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
		t.Fatalf("deferred shared replay after alpha recovery under saturated queue: alphaDeliveries=%d betaDeliveries=%d, want 1 and 2", alphaDeliveries.Load(), betaDeliveries.Load())
	}
	if rec := sendWebhook("example-org/shared"); rec.Code != http.StatusAccepted || alphaDeliveries.Load() != 2 || betaDeliveries.Load() != 3 {
		t.Fatalf("shared webhook after alpha recovery = %d alphaDeliveries=%d betaDeliveries=%d, want 202 and 2/3 body=%s", rec.Code, alphaDeliveries.Load(), betaDeliveries.Load(), rec.Body.String())
	}
}

func TestSharedEntryProxyGitHubPreHeaderErrorIsolatesUnownedRepositoryFromCrossTenantDoS(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	var failAlphaRefresh atomic.Bool
	var alphaRefreshCalls atomic.Int64
	var alphaDeliveries, betaDeliveries atomic.Int64

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`["example-org/beta"]`)),
							Request:    r,
						}, nil
					}
					alphaRefreshCalls.Add(1)
					if failAlphaRefresh.Load() {
						return &http.Response{
							StatusCode: http.StatusServiceUnavailable,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    r,
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`["example-org/alpha"]`)),
						Request:    r,
					}, nil
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
						Request:    r,
					}, nil
				case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository",
					"/api/v2/organizations/org_alpha/projects/prj_alpha/onboarding/repository",
					"/organizations/org_alpha/mcp":
					return nil, io.ErrUnexpectedEOF
				default:
					return next.RoundTrip(r)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	sendWebhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	failAlphaRefresh.Store(true)
	for _, attack := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "integration repository",
			path: "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository",
			body: `{"repository":"example-org/beta"}`,
		},
		{
			name: "onboarding repository",
			path: "/api/v2/organizations/org_alpha/projects/prj_alpha/onboarding/repository",
			body: `{"repository":"example-org/beta"}`,
		},
		{
			name: "mcp bind_native_repository",
			path: "/organizations/org_alpha/mcp",
			body: `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/beta"}}}}`,
		},
	} {
		req := httptest.NewRequest(http.MethodPost, testPublicURL+attack.path, strings.NewReader(attack.body)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s pre-header error status = %d, want 502", attack.name, rec.Code)
		}
		before := betaDeliveries.Load()
		if wh := sendWebhook("example-org/beta", "delivery-"+attack.name); wh.Code != http.StatusAccepted || betaDeliveries.Load() != before+1 {
			t.Fatalf("beta webhook after %s pre-header error = %d betaDeliveries=%d (want 202 and %d) body=%s", attack.name, wh.Code, betaDeliveries.Load(), before+1, wh.Body.String())
		}
	}

	for i := range 70 {
		body := fmt.Sprintf(`{"repository":"example-org/arbitrary-%03d"}`, i)
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(body)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("arbitrary repo %d status = %d, want 502", i, rec.Code)
		}
	}

	testenv.WaitUntil(t, t.Context(), func() error {
		f.service.routeRefreshMu.Lock()
		workers := f.service.routeRefreshWorkers
		queued := len(f.service.routeRefreshOrder)
		f.service.routeRefreshMu.Unlock()
		if workers != 0 || queued != 0 {
			return errors.New("waiting for async route refresh workers to drain")
		}
		return nil
	})

	beforeBurstCheck := betaDeliveries.Load()
	if wh := sendWebhook("example-org/beta", "delivery-after-burst"); wh.Code != http.StatusAccepted || betaDeliveries.Load() != beforeBurstCheck+1 {
		t.Fatalf("beta webhook after arbitrary repo burst = %d betaDeliveries=%d (want 202 and %d) body=%s", wh.Code, betaDeliveries.Load(), beforeBurstCheck+1, wh.Body.String())
	}

	failAlphaRefresh.Store(false)
	alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
		t.Fatal(err)
	}
	if alphaDeliveries.Load() != 0 {
		t.Fatalf("alpha received %d deliveries for unowned beta repository, want 0", alphaDeliveries.Load())
	}
}

func TestSharedEntryProxyGitHubPreHeaderErrorIgnoresUnauthenticatedMachineDisconnect(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	mutationEntered := make(chan struct{})
	var alphaRefreshCalls atomic.Int64
	var betaDeliveries atomic.Int64

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`["example-org/beta"]`)),
							Request:    r,
						}, nil
					}
					alphaRefreshCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`["example-org/alpha"]`)),
						Request:    r,
					}, nil
				case "/internal/v1/github/webhook":
					if organization.ID == "org_beta" {
						betaDeliveries.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusAccepted,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
						Request:    r,
					}, nil
				case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
					close(mutationEntered)
					<-r.Context().Done()
					return nil, r.Context().Err()
				case "/organizations/org_alpha/mcp":
					return nil, io.ErrUnexpectedEOF
				default:
					return next.RoundTrip(r)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}
	initialAlphaRefreshCalls := alphaRefreshCalls.Load()

	sendWebhook := func(repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "example-delivery")
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()
	mutationDone := make(chan struct{})
	mutationRec := httptest.NewRecorder()
	go func() {
		defer close(mutationDone)
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"example-org/shared"}`)).WithContext(reqCtx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer unknown-unauthenticated-machine-token")
		f.service.Handler().ServeHTTP(mutationRec, req)
	}()

	select {
	case <-mutationEntered:
	case <-mutationDone:
		t.Fatalf("unauthenticated request finished before entering transport: status=%d body=%s", mutationRec.Code, mutationRec.Body.String())
	case <-t.Context().Done():
		t.Fatal("unauthenticated request did not enter transport")
	}

	cancelReq()
	<-mutationDone

	mcpReq := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/mcp", strings.NewReader(`{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/shared-mcp"}}}}`)).WithContext(t.Context())
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Authorization", "Bearer unknown-unauthenticated-machine-token")
	mcpRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusBadGateway {
		t.Fatalf("unauthenticated mcp pre-header transport failure status = %d, want 502", mcpRec.Code)
	}

	if alphaRefreshCalls.Load() != initialAlphaRefreshCalls {
		t.Fatalf("unauthenticated machine-token pre-header failures triggered %d GitHub route refreshes, want 0", alphaRefreshCalls.Load()-initialAlphaRefreshCalls)
	}
	if rec := sendWebhook("example-org/unmapped"); rec.Code != http.StatusAccepted {
		t.Fatalf("unmapped webhook status after unauthenticated machine-token disconnect = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec := sendWebhook("example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
		t.Fatalf("healthy beta webhook status = %d betaDeliveries=%d, want 202 and 1", rec.Code, betaDeliveries.Load())
	}
}

type errReadCloser struct{ err error }

func (e errReadCloser) Read([]byte) (int, error) { return 0, e.err }
func (e errReadCloser) Close() error             { return nil }

func TestPendingGitHubRepositories(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		method   string
		path     string
		reqBody  string
		status   int
		respBody string
		want     []string
	}{
		{
			name:    "integration repository bind",
			method:  http.MethodPost,
			path:    "/api/v2/organizations/org_alpha/projects/prj_1/integration/repository",
			reqBody: `{"repository":"Example-Org/Shared"}`,
			status:  http.StatusOK,
			want:    []string{"example-org/shared"},
		},
		{
			name:    "onboarding repository bind",
			method:  http.MethodPost,
			path:    "/api/v2/organizations/org_alpha/projects/prj_1/onboarding/repository",
			reqBody: `{"repository":"example-org/shared"}`,
			status:  http.StatusOK,
			want:    []string{"example-org/shared"},
		},
		{
			name:     "mcp bind_native_repository success",
			method:   http.MethodPost,
			path:     "/organizations/org_alpha/mcp",
			reqBody:  `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"Example-Org/Shared"}}}}`,
			status:   http.StatusOK,
			respBody: `{"jsonrpc":"2.0","id":1,"result":{"isError":false}}`,
			want:     []string{"example-org/shared"},
		},
		{
			name:     "mcp bind_native_repository tool error ignored",
			method:   http.MethodPost,
			path:     "/organizations/org_alpha/mcp",
			reqBody:  `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/beta"}}}}`,
			status:   http.StatusOK,
			respBody: `{"jsonrpc":"2.0","id":1,"result":{"isError":true}}`,
		},
		{
			name:     "mcp bind_native_repository rpc error ignored",
			method:   http.MethodPost,
			path:     "/organizations/org_alpha/mcp",
			reqBody:  `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"example-org/beta"}}}}`,
			status:   http.StatusOK,
			respBody: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid"}}`,
		},
		{
			name:     "mcp bind_native_repository non-json response stays conservative",
			method:   http.MethodPost,
			path:     "/organizations/org_alpha/mcp",
			reqBody:  `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"Example-Org/Shared"}}}}`,
			status:   http.StatusOK,
			respBody: `event: message`,
			want:     []string{"example-org/shared"},
		},
		{
			name:    "integration repository bind without response headers ignored",
			method:  http.MethodPost,
			path:    "/api/v2/organizations/org_alpha/projects/prj_1/integration/repository",
			reqBody: `{"repository":"Example-Org/Shared"}`,
		},
		{
			name:    "mcp bind_native_repository without response headers ignored",
			method:  http.MethodPost,
			path:    "/organizations/org_alpha/mcp",
			reqBody: `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"Example-Org/Shared"}}}}`,
		},
		{
			name:    "unrelated mutation ignored",
			method:  http.MethodPost,
			path:    "/api/v2/organizations/org_alpha/test-mutation",
			reqBody: `{"repository":"example-org/beta"}`,
			status:  http.StatusOK,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(test.method, testPublicURL+test.path, strings.NewReader(test.reqBody))
			var resp *http.Response
			if test.status != 0 {
				resp = &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.respBody))}
			}
			got, err := pendingGitHubRepositories(req, []byte(test.reqBody), resp)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("got %v, want %v", got, test.want)
				}
			}
			if resp != nil {
				preserved, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if string(preserved) != test.respBody {
					t.Fatalf("response body = %q, want %q", preserved, test.respBody)
				}
			}
		})
	}

	t.Run("mcp bind_native_repository body read error returns pending repo and error", func(t *testing.T) {
		body := `{"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"Example-Org/Shared"}}}}`
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/mcp", strings.NewReader(body))
		resp := &http.Response{StatusCode: http.StatusOK, Body: errReadCloser{err: io.ErrUnexpectedEOF}}
		got, err := pendingGitHubRepositories(req, []byte(body), resp)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
		if len(got) != 1 || got[0] != "example-org/shared" {
			t.Fatalf("got %v, want [example-org/shared]", got)
		}
	})
}

func TestAsyncGitHubRouteRefreshIsolatesSlowTenantWorkers(t *testing.T) {
	alphaBlocked := make(chan struct{})
	releaseAlpha := make(chan struct{})
	var releaseAlphaOnce sync.Once
	var alphaRefreshCalls atomic.Int64
	var betaRefreshCalls atomic.Int64

	transport := func(organization Organization) (http.RoundTripper, error) {
		return roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/internal/v1/github/repositories" {
				return nil, fmt.Errorf("unexpected tenant path %s", request.URL.Path)
			}
			switch organization.ID {
			case "org_alpha":
				if alphaRefreshCalls.Add(1) == 1 {
					close(alphaBlocked)
					select {
					case <-releaseAlpha:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/alpha"]`)), Request: request}, nil
			case "org_beta":
				betaRefreshCalls.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/beta"]`)), Request: request}, nil
			default:
				return nil, fmt.Errorf("unexpected organization %s", organization.ID)
			}
		}), nil
	}

	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	service := &Service{
		config: Config{
			Issuer:              "entry",
			SigningKey:          key,
			GitHubWebhookSecret: []byte("example-webhook-secret"),
			Logger:              slog.New(slog.DiscardHandler),
			Now:                 time.Now,
			Transport:           transport,
		},
	}
	service.githubWebhooks = webhooks.New(webhooks.Deps{
		Secret:               service.config.GitHubWebhookSecret,
		Logger:               service.config.Logger,
		ServiceCall:          service.serviceCall,
		Claims:               service.claims,
		SignedCall:           service.signedCall,
		DeferredStore:        stubDeferredWebhookStore{},
		OrganizationNotFound: ErrOrganizationNotFound,
	})
	t.Cleanup(func() {
		releaseAlphaOnce.Do(func() { close(releaseAlpha) })
		service.closeGitHubRouteRefreshes()
	})

	alpha := Organization{ID: "org_alpha", State: "ready", Generation: 1}
	beta := Organization{ID: "org_beta", State: "ready", Generation: 1}

	service.enqueueGitHubRouteRefresh(alpha)
	select {
	case <-alphaBlocked:
	case <-t.Context().Done():
		t.Fatal("alpha async refresh did not start")
	}

	for range maxAsyncGitHubRouteRefreshes + 4 {
		service.enqueueGitHubRouteRefresh(alpha)
	}

	service.routeRefreshMu.Lock()
	workers := service.routeRefreshWorkers
	queuedLen := len(service.routeRefreshOrder)
	_, alphaDirty := service.routeRefreshDirty[alpha.ID]
	service.routeRefreshMu.Unlock()
	if workers != 1 {
		t.Fatalf("routeRefreshWorkers = %d after repeated enqueue for in-flight org, want 1", workers)
	}
	if queuedLen != 0 {
		t.Fatalf("routeRefreshOrder len = %d while org is in-flight, want 0", queuedLen)
	}
	if !alphaDirty {
		t.Fatal("expected in-flight org to be marked dirty for follow-up refresh")
	}

	service.enqueueGitHubRouteRefresh(beta)
	testenv.WaitUntil(t, t.Context(), func() error {
		if betaRefreshCalls.Load() != 1 {
			return errors.New("waiting for healthy beta async refresh while alpha is blocked")
		}
		return nil
	})

	releaseAlphaOnce.Do(func() { close(releaseAlpha) })
	testenv.WaitUntil(t, t.Context(), func() error {
		if alphaRefreshCalls.Load() != 2 {
			return errors.New("waiting for dirty alpha follow-up refresh")
		}
		service.routeRefreshMu.Lock()
		defer service.routeRefreshMu.Unlock()
		if service.routeRefreshWorkers != 0 || len(service.routeRefreshInFlight) != 0 || len(service.routeRefreshDirty) != 0 {
			return errors.New("waiting for async refresh workers to drain")
		}
		return nil
	})
}

type stubDeferredWebhookStore struct{}

func (stubDeferredWebhookStore) ListUnresolved(context.Context) ([]webhooks.UnresolvedOrg, error) {
	return nil, nil
}
func (stubDeferredWebhookStore) GetUnresolved(context.Context, string) (webhooks.UnresolvedOrg, bool, error) {
	return webhooks.UnresolvedOrg{}, false, nil
}
func (stubDeferredWebhookStore) MarkUnresolved(_ context.Context, orgID string, sinceSeq int64) (webhooks.UnresolvedOrg, error) {
	return webhooks.UnresolvedOrg{OrganizationID: orgID, SinceSeq: sinceSeq}, nil
}
func (stubDeferredWebhookStore) DeleteUnresolved(context.Context, string) error { return nil }
func (stubDeferredWebhookStore) MaxDeferredSeq(context.Context) (int64, error)  { return 0, nil }
func (stubDeferredWebhookStore) RecordDeferred(context.Context, webhooks.DeferredDelivery, []string, []webhooks.UnresolvedEnsure) (int64, error) {
	return 0, nil
}
func (stubDeferredWebhookStore) ListDeferredForOrg(context.Context, string, int64, int64, []string, int) ([]webhooks.DeferredDelivery, error) {
	return nil, nil
}
func (stubDeferredWebhookStore) MarkDeferredDelivered(context.Context, int64, string) error {
	return nil
}
func (stubDeferredWebhookStore) CompleteUnresolved(context.Context, string, int64, int64) (bool, error) {
	return true, nil
}
func (stubDeferredWebhookStore) PruneDeferred(context.Context, webhooks.PruneCursor, int) (webhooks.PruneResult, error) {
	return webhooks.PruneResult{}, nil
}

type trackingBody struct {
	*strings.Reader
	closed bool
}

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

func TestPendingGitHubRepositoriesPreservesOversizedMCPResponse(t *testing.T) {
	reqBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"bind_native_repository","arguments":{"input":{"repository":"Example-Org/Oversized"}}}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(string(reqBody)))
	oversized := `{"jsonrpc":"2.0","id":1,"result":{"data":"` + strings.Repeat("a", (1<<20)+4096) + `"}}`
	orig := &trackingBody{Reader: strings.NewReader(oversized)}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       orig,
	}

	pending, err := pendingGitHubRepositories(req, reqBody, resp)
	if err != nil {
		t.Fatalf("pendingGitHubRepositories error = %v", err)
	}
	if len(pending) != 1 || pending[0] != "example-org/oversized" {
		t.Fatalf("pending = %v, want [example-org/oversized]", pending)
	}
	if orig.closed {
		t.Fatal("oversized response body was closed prematurely before caller read it")
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read restored response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close restored response body: %v", err)
	}
	if !orig.closed {
		t.Fatal("closing restored response body did not close original body")
	}
	if string(got) != oversized {
		t.Fatalf("restored response length = %d, want %d (truncated)", len(got), len(oversized))
	}
}

func TestSharedEntryGitHubWebhookDeferredDeliverySurvivesRestart(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	var alphaHealthy atomic.Bool
	var pauseAlphaReplay atomic.Bool
	alphaReplayStarted := make(chan struct{}, 1)
	releaseAlphaReplay := make(chan struct{})
	var releaseReplayOnce sync.Once
	releaseReplay := func() { releaseReplayOnce.Do(func() { close(releaseAlphaReplay) }) }
	t.Cleanup(releaseReplay)
	var clockMu sync.Mutex
	now := time.Now().UTC()
	currentTime := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	var deliveredMu sync.Mutex
	alphaDelivered := make([]string, 0)
	betaDelivered := make([]string, 0)

	var capturedCfg Config
	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		cfg.Now = currentTime
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/internal/v1/github/repositories":
					w.Header().Set("Content-Type", "application/json")
					if organization.ID == "org_beta" {
						_, _ = w.Write([]byte(`["example-org/beta","example-org/shared"]`))
						return
					}
					if !alphaHealthy.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(`["example-org/alpha","example-org/shared"]`))
				case "/internal/v1/github/webhook":
					deliveryID := r.URL.Query().Get("delivery_id")
					if organization.ID == "org_alpha" && pauseAlphaReplay.Load() {
						select {
						case alphaReplayStarted <- struct{}{}:
						default:
						}
						select {
						case <-releaseAlphaReplay:
						case <-r.Context().Done():
							w.WriteHeader(http.StatusRequestTimeout)
							return
						}
					}
					deliveredMu.Lock()
					switch organization.ID {
					case "org_alpha":
						alphaDelivered = append(alphaDelivered, deliveryID)
					case "org_beta":
						betaDelivered = append(betaDelivered, deliveryID)
					}
					deliveredMu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"duplicate":false}`))
				default:
					response, err := next.RoundTrip(r)
					if err != nil {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					defer func() { _ = response.Body.Close() }()
					for key, values := range response.Header {
						for _, value := range values {
							w.Header().Add(key, value)
						}
					}
					w.WriteHeader(response.StatusCode)
					_, _ = io.Copy(w, response.Body)
				}
			})}, nil
		}
		capturedCfg = *cfg
	})

	// Close the bootstrap service (which started before organizations were registered)
	// and start fresh services against the same PostgreSQL database.
	if err := f.service.Close(); err != nil {
		t.Fatalf("close bootstrap service: %v", err)
	}

	sharedAttachmentsCfg := Config{}
	entryPostgresConfig(t, f.database)(&sharedAttachmentsCfg)

	openService := func(waitDiscovery bool) *Service {
		t.Helper()
		cfg := capturedCfg
		cfg.Storage = StorageConfig{}
		entryPostgresConfig(t, f.database)(&cfg)
		cfg.Attachments = sharedAttachmentsCfg.Attachments
		cfg.AttachmentTransport = sharedAttachmentsCfg.AttachmentTransport
		svc, err := Open(t.Context(), cfg)
		if err != nil {
			t.Fatalf("open entry service: %v", err)
		}
		t.Cleanup(func() { _ = svc.Close() })
		if svc.authResealDone != nil {
			<-svc.authResealDone
		}
		if err := svc.closeAllocator(); err != nil {
			t.Fatalf("close allocator: %v", err)
		}
		if waitDiscovery && svc.webhookDiscoveryDone != nil {
			<-svc.webhookDiscoveryDone
		}
		return svc
	}

	sendWebhook := func(handler http.Handler, repo, deliveryID string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Instance 1: Alpha's initial discovery fails; Beta is healthy.
	svc1 := openService(true)
	if resp := sendWebhook(svc1.Handler(), "example-org/shared", "shared-before-restart"); resp.Code != http.StatusAccepted {
		t.Fatalf("shared webhook before restart status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := sendWebhook(svc1.Handler(), "example-org/beta", "beta-before-restart"); resp.Code != http.StatusAccepted {
		t.Fatalf("beta exclusive webhook before restart status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := sendWebhook(svc1.Handler(), "example-org/alpha", "alpha-unmapped-before-restart"); resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("unmapped alpha webhook before restart status=%d, want 503", resp.Code)
	}

	deliveredMu.Lock()
	preAlpha := slices.Clone(alphaDelivered)
	preBeta := slices.Clone(betaDelivered)
	deliveredMu.Unlock()
	if len(preAlpha) != 0 {
		t.Fatalf("alpha received deliveries before recovery: %v", preAlpha)
	}
	if !slices.Equal(preBeta, []string{"shared-before-restart", "beta-before-restart"}) {
		t.Fatalf("beta deliveries before restart = %v", preBeta)
	}

	// Advance past 24 hours and prune while Alpha is still unresolved; the
	// acknowledged shared delivery must remain intact for Alpha's recovery.
	clockMu.Lock()
	now = now.Add(25 * time.Hour)
	clockMu.Unlock()
	svc1.githubWebhooks.PruneDeferred(t.Context())

	// Simulate full service restart between acceptance and Alpha's recovery.
	if err := svc1.Close(); err != nil {
		t.Fatalf("close svc1: %v", err)
	}
	alphaHealthy.Store(true)
	pauseAlphaReplay.Store(true)

	// Instance 2: Loads unresolved orgs from PostgreSQL, clears discoveryPending before replaying Alpha.
	svc2 := openService(false)
	select {
	case <-alphaReplayStarted:
	case <-svc2.webhookDiscoveryDone:
		t.Fatal("alpha startup discovery completed without replaying deferred delivery")
	}

	// While Alpha's startup replay is paused, Beta's exclusive webhook must be accepted and delivered.
	if resp := sendWebhook(svc2.Handler(), "example-org/beta", "beta-during-alpha-replay"); resp.Code != http.StatusAccepted {
		t.Fatalf("beta exclusive webhook during alpha startup replay status=%d, want 202 body=%s", resp.Code, resp.Body.String())
	}
	deliveredMu.Lock()
	duringAlpha := slices.Clone(alphaDelivered)
	duringBeta := slices.Clone(betaDelivered)
	deliveredMu.Unlock()
	if len(duringAlpha) != 0 {
		t.Fatalf("alpha received deliveries while startup replay paused: %v", duringAlpha)
	}
	if !slices.Equal(duringBeta, []string{"shared-before-restart", "beta-before-restart", "beta-during-alpha-replay"}) {
		t.Fatalf("beta deliveries while alpha startup replay paused = %v", duringBeta)
	}
	if resp := sendWebhook(svc2.Handler(), "example-org/alpha", "alpha-during-startup-replay"); resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("alpha webhook during startup replay status=%d, want 503", resp.Code)
	}
	if resp := sendWebhook(svc2.Handler(), "example-org/shared", "shared-during-startup-replay"); resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("shared webhook during startup replay status=%d, want 503", resp.Code)
	}

	pauseAlphaReplay.Store(false)
	releaseReplay()
	if svc2.webhookDiscoveryDone != nil {
		<-svc2.webhookDiscoveryDone
	}

	deliveredMu.Lock()
	postAlpha := slices.Clone(alphaDelivered)
	postBeta := slices.Clone(betaDelivered)
	deliveredMu.Unlock()
	if !slices.Equal(postAlpha, []string{"shared-before-restart"}) {
		t.Fatalf("alpha deliveries after restart recovery = %v, want [shared-before-restart]", postAlpha)
	}
	if !slices.Equal(postBeta, []string{"shared-before-restart", "beta-before-restart", "beta-during-alpha-replay"}) {
		t.Fatalf("beta deliveries changed during restart recovery = %v", postBeta)
	}

	if resp := sendWebhook(svc2.Handler(), "example-org/shared", "shared-after-restart"); resp.Code != http.StatusAccepted {
		t.Fatalf("shared webhook after restart recovery status=%d body=%s", resp.Code, resp.Body.String())
	}
	deliveredMu.Lock()
	finalAlpha := slices.Clone(alphaDelivered)
	finalBeta := slices.Clone(betaDelivered)
	deliveredMu.Unlock()
	if !slices.Equal(finalAlpha, []string{"shared-before-restart", "shared-after-restart"}) {
		t.Fatalf("final alpha deliveries = %v", finalAlpha)
	}
	if !slices.Equal(finalBeta, []string{"shared-before-restart", "beta-before-restart", "beta-during-alpha-replay", "shared-after-restart"}) {
		t.Fatalf("final beta deliveries = %v", finalBeta)
	}
}

func TestSharedEntryProxyAbortedMutationsIsolateHealthyTenantWebhooks(t *testing.T) {
	secret := []byte("example-webhook-secret")
	var alphaRefreshCalls atomic.Int32
	var betaDeliveries atomic.Int32
	bindRefreshEntered := make(chan struct{})
	releaseBindRefresh := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseBindRefresh) }) })

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.GitHubWebhookSecret = secret
		baseTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			next, err := baseTransport(organization)
			if err != nil {
				return nil, err
			}
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						call := alphaRefreshCalls.Add(1)
						if call > 1 {
							enteredOnce.Do(func() { close(bindRefreshEntered) })
							select {
							case <-releaseBindRefresh:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						}
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`["example-org/alpha"]`)), Request: req}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`["example-org/beta"]`)), Request: req}, nil
				case "/internal/v1/github/webhook":
					if organization.ID == "org_beta" {
						betaDeliveries.Add(1)
					}
					return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"duplicate":false}`)), Request: req}, nil
				case "/api/v2/organizations/org_alpha/projects/prj_alpha/work-items",
					"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository",
					"/organizations/org_alpha/mcp":
					return nil, context.Canceled
				default:
					return next.RoundTrip(req)
				}
			}), nil
		}
	})

	for _, id := range []string{"org_alpha", "org_beta"} {
		organization, err := f.service.readyOrganization(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), organization); err != nil {
			t.Fatal(err)
		}
	}

	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
	if bootstrapResp.StatusCode != http.StatusOK {
		t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
	}
	if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
		t.Fatal(err)
	}
	base, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := alice.Jar.Cookies(base)

	sendWebhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Aborted non-repository mutations must not trigger GitHub route refreshes.
	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/api/v2/organizations/org_alpha/projects/prj_alpha/work-items", body: `{"title":"x"}`},
		{path: "/organizations/org_alpha/mcp", body: `{"method":"tools/call","params":{"name":"work_list"}}`},
	} {
		req := httptest.NewRequest(http.MethodPost, testPublicURL+tc.path, strings.NewReader(tc.body)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("aborted %s status = %d, want 502", tc.path, rec.Code)
		}
	}
	if calls := alphaRefreshCalls.Load(); calls != 1 {
		t.Fatalf("alpha refresh calls after non-repository aborts = %d, want 1", calls)
	}

	// Concurrent aborted repository-binding mutations from tenant A must not cause 503 for healthy tenant B.
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"example-org/alpha-new"}`)).WithContext(t.Context())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", testPublicURL)
			req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
			for _, cookie := range cookies {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			f.service.Handler().ServeHTTP(rec, req)
		}()
	}
	<-bindRefreshEntered
	for i := range 5 {
		if resp := sendWebhook("example-org/beta", fmt.Sprintf("beta-during-abort-%d", i)); resp.Code != http.StatusAccepted {
			t.Fatalf("healthy beta webhook %d during tenant A abort burst status=%d body=%s, want 202", i, resp.Code, resp.Body.String())
		}
	}
	releaseOnce.Do(func() { close(releaseBindRefresh) })
	wg.Wait()
	if got := betaDeliveries.Load(); got != 5 {
		t.Fatalf("beta deliveries during tenant A abort burst = %d, want 5", got)
	}
}

type uncertainCommitRepoWrapper struct {
	*platformstore.Repository
	recordErr        error
	commitBeforeFail bool
	lookupErr        error
	lastObjectKey    string
}

func (w *uncertainCommitRepoWrapper) RecordGitHubWebhookDeferredDelivery(ctx context.Context, delivery platformstore.GitHubWebhookDeferredDelivery, deliveredOrgIDs []string, ensureUnresolved []platformstore.GitHubWebhookUnresolvedEnsure) (int64, error) {
	w.lastObjectKey = delivery.PayloadObjectKey
	if w.commitBeforeFail {
		if _, err := w.Repository.RecordGitHubWebhookDeferredDelivery(ctx, delivery, deliveredOrgIDs, ensureUnresolved); err != nil {
			return 0, err
		}
	}
	if w.recordErr != nil {
		return 0, w.recordErr
	}
	return w.Repository.RecordGitHubWebhookDeferredDelivery(ctx, delivery, deliveredOrgIDs, ensureUnresolved)
}

func (w *uncertainCommitRepoWrapper) GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx context.Context, objectKey string) (int64, bool, error) {
	if w.lookupErr != nil {
		return 0, false, w.lookupErr
	}
	return w.Repository.GetGitHubWebhookDeferredDeliverySeqByObjectKey(ctx, objectKey)
}

func TestPlatformDeferredWebhookStoreCommitOutcomeUncertainty(t *testing.T) {
	f := newEntryFixture(t)
	ctx := t.Context()
	repo := f.service.registry.store.db.postgres
	blobs := f.service.attachments

	if _, err := repo.MarkGitHubWebhookOrgUnresolved(ctx, "org_alpha", 0); err != nil {
		t.Fatalf("MarkGitHubWebhookOrgUnresolved(alpha) error = %v", err)
	}

	t.Run("committed insert with lost commit acknowledgement reconciles and replays", func(t *testing.T) {
		wrapper := &uncertainCommitRepoWrapper{
			Repository:       repo,
			commitBeforeFail: true,
			recordErr:        fmt.Errorf("connection lost during commit: %w", platformstore.ErrCommitOutcomeUncertain),
		}
		store := platformDeferredWebhookStore{
			repo:   wrapper,
			blobs:  blobs,
			logger: f.service.config.Logger,
		}
		payload := []byte(`{"repository":{"full_name":"example-org/shared"},"delivery":"lost-ack-reconciled"}`)
		seq, err := store.RecordDeferred(ctx, webhooks.DeferredDelivery{
			DeliveryID: "lost-ack-reconciled",
			Repository: "example-org/shared",
			Path:       "/internal/v1/github/webhook?delivery_id=lost-ack-reconciled",
			Payload:    payload,
			ReceivedAt: time.Now().UTC(),
		}, []string{"org_beta"}, nil)
		if err != nil {
			t.Fatalf("RecordDeferred() error = %v, want reconciled nil error", err)
		}
		if seq <= 0 {
			t.Fatalf("RecordDeferred() seq = %d, want > 0", seq)
		}
		items, err := store.ListDeferredForOrg(ctx, "org_alpha", 0, seq, []string{"example-org/shared"}, 10)
		if err != nil {
			t.Fatalf("ListDeferredForOrg() error = %v", err)
		}
		if len(items) != 1 || string(items[0].Payload) != string(payload) {
			t.Fatalf("replayed items = %+v, want 1 item with original payload", items)
		}
		if err := store.MarkDeferredDelivered(ctx, seq, "org_alpha"); err != nil {
			t.Fatalf("MarkDeferredDelivered() error = %v", err)
		}
	})

	t.Run("committed insert with lost acknowledgement and failed reconciliation preserves object for replay", func(t *testing.T) {
		wrapper := &uncertainCommitRepoWrapper{
			Repository:       repo,
			commitBeforeFail: true,
			recordErr:        fmt.Errorf("connection lost during commit: %w", platformstore.ErrCommitOutcomeUncertain),
			lookupErr:        errors.New("temporary lookup outage"),
		}
		store := platformDeferredWebhookStore{
			repo:   wrapper,
			blobs:  blobs,
			logger: f.service.config.Logger,
		}
		payload := []byte(`{"repository":{"full_name":"example-org/shared"},"delivery":"lost-ack-preserved"}`)
		if _, err := store.RecordDeferred(ctx, webhooks.DeferredDelivery{
			DeliveryID: "lost-ack-preserved",
			Repository: "example-org/shared",
			Path:       "/internal/v1/github/webhook?delivery_id=lost-ack-preserved",
			Payload:    payload,
			ReceivedAt: time.Now().UTC(),
		}, []string{"org_beta"}, nil); !errors.Is(err, platformstore.ErrCommitOutcomeUncertain) {
			t.Fatalf("RecordDeferred() error = %v, want ErrCommitOutcomeUncertain", err)
		}

		// Recovery replay via healthy store must still find and open the preserved payload object.
		healthyStore := platformDeferredWebhookStore{
			repo:   repo,
			blobs:  blobs,
			logger: f.service.config.Logger,
		}
		maxSeq, err := healthyStore.MaxDeferredSeq(ctx)
		if err != nil {
			t.Fatalf("MaxDeferredSeq() error = %v", err)
		}
		items, err := healthyStore.ListDeferredForOrg(ctx, "org_alpha", 0, maxSeq, []string{"example-org/shared"}, 10)
		if err != nil {
			t.Fatalf("ListDeferredForOrg() after lost commit ack error = %v", err)
		}
		if len(items) != 1 || items[0].DeliveryID != "lost-ack-preserved" || string(items[0].Payload) != string(payload) {
			t.Fatalf("replayed items = %+v, want preserved delivery payload", items)
		}
	})

	t.Run("definite rejection deletes orphaned payload object", func(t *testing.T) {
		wrapper := &uncertainCommitRepoWrapper{
			Repository:       repo,
			commitBeforeFail: false,
			recordErr:        platformstore.ErrInvalid,
		}
		store := platformDeferredWebhookStore{
			repo:   wrapper,
			blobs:  blobs,
			logger: f.service.config.Logger,
		}
		if _, err := store.RecordDeferred(ctx, webhooks.DeferredDelivery{
			DeliveryID: "definite-reject",
			Repository: "example-org/shared",
			Path:       "/internal/v1/github/webhook?delivery_id=definite-reject",
			Payload:    []byte(`{"repository":{"full_name":"example-org/shared"}}`),
			ReceivedAt: time.Now().UTC(),
		}, []string{"org_beta"}, nil); !errors.Is(err, platformstore.ErrInvalid) {
			t.Fatalf("RecordDeferred() error = %v, want ErrInvalid", err)
		}
		if rc, err := blobs.Open(ctx, wrapper.lastObjectKey); err == nil {
			_ = rc.Close()
			t.Fatalf("expected orphaned blob %s to be deleted after definite rejection", wrapper.lastObjectKey)
		}
	})
}

func TestSharedEntryProxyGitHubCoalescedUncertainMutationPreservesUnresolved(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")

	newAuthenticatedAlice := func(t *testing.T, handler http.Handler) (string, []*http.Cookie) {
		t.Helper()
		alice := newBrowser(t, handler)
		if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
			t.Fatalf("post-login location = %q", location)
		}
		var bootstrap struct {
			CSRF string `json:"csrf_token"`
		}
		bootstrapResp := alice.Do(http.MethodGet, "/organizations/org_alpha/app/bootstrap", nil, map[string]string{"Accept": "application/json"})
		if bootstrapResp.StatusCode != http.StatusOK {
			t.Fatalf("bootstrap status = %d", bootstrapResp.StatusCode)
		}
		if err := json.Unmarshal([]byte(bootstrapResp.Body), &bootstrap); err != nil {
			t.Fatal(err)
		}
		base, err := url.Parse(testPublicURL)
		if err != nil {
			t.Fatal(err)
		}
		return bootstrap.CSRF, alice.Jar.Cookies(base)
	}

	postUncertainBind := func(t *testing.T, handler http.Handler, csrf string, cookies []*http.Cookie, repo string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository", strings.NewReader(`{"repository":"`+repo+`"}`)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", testPublicURL)
		req.Header.Set("X-CSRF-Token", csrf)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("uncertain bind %s status = %d, want 502 body=%s", repo, rec.Code, rec.Body.String())
		}
	}

	sendWebhook := func(t *testing.T, handler http.Handler, deliveryID, repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"repository":{"full_name":"` + repo + `"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		req := httptest.NewRequest(http.MethodPost, testPublicURL+"/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", deliveryID)
		req.Header.Set("X-GitHub-Event", "issues")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("already_queued", func(t *testing.T) {
		t.Parallel()
		var alphaDeliveries, betaDeliveries atomic.Int64
		var alphaBoundShared atomic.Bool
		var alphaFailNextRefresh atomic.Bool
		var alphaFailedRefresh atomic.Bool
		var bindCalls atomic.Int64

		workerStarted := make(chan struct{}, maxAsyncGitHubRouteRefreshes)
		releaseWorkers := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseWorkers) }) }
		t.Cleanup(release)

		f := newEntryFixture(t, func(cfg *Config) {
			cfg.GitHubWebhookSecret = secret
			baseTransport := cfg.Transport
			cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
				next, err := baseTransport(organization)
				if err != nil {
					return nil, err
				}
				return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/internal/v1/github/repositories":
						if strings.HasPrefix(organization.ID, "org_busy_") {
							workerStarted <- struct{}{}
							select {
							case <-releaseWorkers:
							case <-r.Context().Done():
								return nil, r.Context().Err()
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`[]`)),
								Request:    r,
							}, nil
						}
						if organization.ID == "org_beta" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`["example-org/beta","example-org/shared"]`)),
								Request:    r,
							}, nil
						}
						if alphaFailNextRefresh.Swap(false) {
							alphaFailedRefresh.Store(true)
							return nil, errors.New("tenant alpha refresh failed")
						}
						repos := `["example-org/alpha"]`
						if alphaBoundShared.Load() {
							repos = `["example-org/alpha","example-org/shared"]`
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(repos)),
							Request:    r,
						}, nil
					case "/internal/v1/github/webhook":
						switch organization.ID {
						case "org_alpha":
							alphaDeliveries.Add(1)
						case "org_beta":
							betaDeliveries.Add(1)
						}
						return &http.Response{
							StatusCode: http.StatusAccepted,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
							Request:    r,
						}, nil
					case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
						if bindCalls.Add(1) == 2 {
							alphaBoundShared.Store(true)
						}
						return nil, io.ErrUnexpectedEOF
					default:
						return next.RoundTrip(r)
					}
				}), nil
			}
		})

		alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
		if err != nil {
			t.Fatal(err)
		}
		betaOrg, err := f.service.readyOrganization(t.Context(), "org_beta")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), betaOrg); err != nil {
			t.Fatal(err)
		}

		csrf, cookies := newAuthenticatedAlice(t, f.service.Handler())

		for i := range maxAsyncGitHubRouteRefreshes {
			f.service.enqueueGitHubRouteRefresh(Organization{
				ID:         fmt.Sprintf("org_busy_%d", i),
				State:      "ready",
				Generation: 1,
			})
		}
		for range maxAsyncGitHubRouteRefreshes {
			select {
			case <-workerStarted:
			case <-t.Context().Done():
				t.Fatal("timed out waiting for async refresh workers to occupy all slots")
			}
		}

		postUncertainBind(t, f.service.Handler(), csrf, cookies, "example-org/alpha-first")
		if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
			t.Fatal(err)
		}
		if _, found, err := f.service.registry.store.db.postgres.GetGitHubWebhookUnresolvedOrg(t.Context(), "org_alpha"); err != nil || found {
			t.Fatalf("after synchronous refresh: found=%v err=%v, want false, nil", found, err)
		}

		postUncertainBind(t, f.service.Handler(), csrf, cookies, "example-org/shared")

		if rec := sendWebhook(t, f.service.Handler(), "queued-beta-1", "example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 || alphaDeliveries.Load() != 0 {
			t.Fatalf("beta exclusive webhook = %d beta=%d alpha=%d, want 202 1/0 body=%s", rec.Code, betaDeliveries.Load(), alphaDeliveries.Load(), rec.Body.String())
		}
		if rec := sendWebhook(t, f.service.Handler(), "queued-shared-1", "example-org/shared"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 2 || alphaDeliveries.Load() != 0 {
			t.Fatalf("shared webhook = %d beta=%d alpha=%d, want 202 2/0 body=%s", rec.Code, betaDeliveries.Load(), alphaDeliveries.Load(), rec.Body.String())
		}

		alphaFailNextRefresh.Store(true)
		release()
		testenv.WaitUntil(t, t.Context(), func() error {
			if !alphaFailedRefresh.Load() {
				return errors.New("waiting for queued alpha refresh failure")
			}
			f.service.routeRefreshMu.Lock()
			defer f.service.routeRefreshMu.Unlock()
			if f.service.routeRefreshWorkers != 0 || len(f.service.routeRefreshOrder) != 0 || len(f.service.routeRefreshInFlight) != 0 {
				return errors.New("waiting for async refresh workers to drain")
			}
			return nil
		})

		if rec := sendWebhook(t, f.service.Handler(), "queued-beta-2", "example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 3 {
			t.Fatalf("beta exclusive webhook after alpha queued failure = %d beta=%d, want 202 3 body=%s", rec.Code, betaDeliveries.Load(), rec.Body.String())
		}

		if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
			t.Fatal(err)
		}
		if alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 3 {
			t.Fatalf("after alpha recovery: alphaDeliveries=%d betaDeliveries=%d, want 1 and 3", alphaDeliveries.Load(), betaDeliveries.Load())
		}
	})

	t.Run("repeated_dirty_while_in_flight", func(t *testing.T) {
		t.Parallel()
		var alphaDeliveries, betaDeliveries atomic.Int64
		var alphaBoundShared atomic.Bool

		f := newEntryFixture(t, func(cfg *Config) {
			cfg.GitHubWebhookSecret = secret
			baseTransport := cfg.Transport
			cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
				next, err := baseTransport(organization)
				if err != nil {
					return nil, err
				}
				return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_beta" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": {"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`["example-org/beta","example-org/shared"]`)),
								Request:    r,
							}, nil
						}
						repos := `["example-org/alpha"]`
						if alphaBoundShared.Load() {
							repos = `["example-org/alpha","example-org/shared"]`
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(repos)),
							Request:    r,
						}, nil
					case "/internal/v1/github/webhook":
						switch organization.ID {
						case "org_alpha":
							alphaDeliveries.Add(1)
						case "org_beta":
							betaDeliveries.Add(1)
						}
						return &http.Response{
							StatusCode: http.StatusAccepted,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"duplicate":false}`)),
							Request:    r,
						}, nil
					case "/api/v2/organizations/org_alpha/projects/prj_alpha/integration/repository":
						alphaBoundShared.Store(true)
						return nil, io.ErrUnexpectedEOF
					default:
						return next.RoundTrip(r)
					}
				}), nil
			}
		})

		alphaOrg, err := f.service.readyOrganization(t.Context(), "org_alpha")
		if err != nil {
			t.Fatal(err)
		}
		betaOrg, err := f.service.readyOrganization(t.Context(), "org_beta")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
			t.Fatal(err)
		}
		if err := f.service.refreshGitHubRoutes(t.Context(), betaOrg); err != nil {
			t.Fatal(err)
		}

		csrf, cookies := newAuthenticatedAlice(t, f.service.Handler())

		f.service.routeRefreshMu.Lock()
		f.service.routeRefreshInFlight = map[string]struct{}{alphaOrg.ID: {}}
		f.service.routeRefreshDirty = map[string]Organization{alphaOrg.ID: alphaOrg}
		f.service.routeRefreshMu.Unlock()
		t.Cleanup(func() {
			f.service.routeRefreshMu.Lock()
			delete(f.service.routeRefreshInFlight, alphaOrg.ID)
			delete(f.service.routeRefreshDirty, alphaOrg.ID)
			f.service.routeRefreshMu.Unlock()
		})

		postUncertainBind(t, f.service.Handler(), csrf, cookies, "example-org/shared")

		if _, found, err := f.service.registry.store.db.postgres.GetGitHubWebhookUnresolvedOrg(t.Context(), "org_alpha"); err != nil || !found {
			t.Fatalf("after repeated dirty uncertain bind: found=%v err=%v, want true, nil", found, err)
		}

		if rec := sendWebhook(t, f.service.Handler(), "dirty-beta-1", "example-org/beta"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 1 || alphaDeliveries.Load() != 0 {
			t.Fatalf("beta exclusive webhook = %d beta=%d alpha=%d, want 202 1/0 body=%s", rec.Code, betaDeliveries.Load(), alphaDeliveries.Load(), rec.Body.String())
		}
		if rec := sendWebhook(t, f.service.Handler(), "dirty-shared-1", "example-org/shared"); rec.Code != http.StatusAccepted || betaDeliveries.Load() != 2 || alphaDeliveries.Load() != 0 {
			t.Fatalf("shared webhook = %d beta=%d alpha=%d, want 202 2/0 body=%s", rec.Code, betaDeliveries.Load(), alphaDeliveries.Load(), rec.Body.String())
		}

		f.service.routeRefreshMu.Lock()
		delete(f.service.routeRefreshInFlight, alphaOrg.ID)
		delete(f.service.routeRefreshDirty, alphaOrg.ID)
		f.service.routeRefreshMu.Unlock()

		if err := f.service.refreshGitHubRoutes(t.Context(), alphaOrg); err != nil {
			t.Fatal(err)
		}
		if alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
			t.Fatalf("after dirty follow-up refresh: alphaDeliveries=%d betaDeliveries=%d, want 1 and 2", alphaDeliveries.Load(), betaDeliveries.Load())
		}
	})
}
