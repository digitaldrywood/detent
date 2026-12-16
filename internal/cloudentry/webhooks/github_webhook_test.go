package webhooks

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudentry/tenant"
	"github.com/digitaldrywood/detent/internal/cloudentry/tenantcall"
	"github.com/digitaldrywood/detent/internal/testenv"
)

func TestSharedEntryGitHubWebhookUnavailable(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, secret, signature string
		status                  int
	}{
		{name: "unconfigured", status: http.StatusServiceUnavailable},
		{name: "unsigned", secret: "example-webhook-secret", status: http.StatusUnauthorized},
		{name: "wrong signature", secret: "example-webhook-secret", signature: "sha256=" + strings.Repeat("0", 64), status: http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := New(Deps{Secret: []byte(test.secret)})
			entry := echo.New()
			entry.POST("/api/v1/webhooks/github", service.Webhook)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(`{}`))
			request.Header.Set("X-Hub-Signature-256", test.signature)
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.status, response.Body)
			}
		})
	}

	for _, test := range []struct {
		name          string
		loaded        bool
		pendingStatus int
	}{
		{name: "blocked first load serves healthy mapped tenant while refusing unmapped webhook", pendingStatus: http.StatusServiceUnavailable},
		{name: "blocked refresh serves previous routes for both tenants", loaded: true, pendingStatus: http.StatusAccepted},
	} {
		t.Run(test.name, func(t *testing.T) {
			secret := []byte("example-webhook-secret")
			blockedCall := int64(1)
			if test.loaded {
				blockedCall++
			}
			blocked := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			var workers sync.WaitGroup
			defer func() {
				releaseOnce.Do(func() { close(release) })
				workers.Wait()
			}()
			var alphaCalls, betaCalls, alphaDeliveries, betaDeliveries atomic.Int64
			transport := func(organization tenant.Organization) (http.RoundTripper, error) {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
					switch request.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_alpha" {
							raw = `["example-org/alpha-new","example-org/shared"]`
							count := alphaCalls.Add(1)
							switch count {
							case blockedCall:
								close(blocked)
								select {
								case <-release:
								case <-request.Context().Done():
									return nil, request.Context().Err()
								}
								raw = `["example-org/alpha-old","example-org/shared"]`
							case 1:
								raw = `["example-org/alpha-old","example-org/shared"]`
							case blockedCall + 2:
								status = http.StatusServiceUnavailable
							case blockedCall + 3:
								raw = `[`
							case blockedCall + 4:
								return nil, errors.New("example tenant transport failure")
							}
						} else {
							betaCalls.Add(1)
						}
					case "/internal/v1/github/webhook":
						if request.URL.Query().Get("delivery_id") != "example-delivery" {
							t.Errorf("webhook target=%s query=%s", organization.ID, request.URL.RawQuery)
						}
						switch organization.ID {
						case "org_alpha":
							alphaDeliveries.Add(1)
						case "org_beta":
							betaDeliveries.Add(1)
						default:
							t.Errorf("unexpected webhook target=%s", organization.ID)
						}
						status, raw = http.StatusAccepted, `{"duplicate":false}`
					default:
						return nil, errors.New("unexpected tenant request")
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
				}), nil
			}
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, Generation: 1}, nil
				},
			})
			entry := echo.New()
			entry.POST("/api/v1/webhooks/github", service.Webhook)

			alpha, err := service.deps.ReadyOrganization(t.Context(), "org_alpha")
			if err != nil {
				t.Fatal(err)
			}
			beta, err := service.deps.ReadyOrganization(t.Context(), "org_beta")
			if err != nil {
				t.Fatal(err)
			}
			webhook := func(repo string) *httptest.ResponseRecorder {
				t.Helper()
				payload := `{"repository":{"full_name":"` + repo + `"}}`
				mac := hmac.New(sha256.New, secret)
				_, _ = mac.Write([]byte(payload))
				request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
				request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
				request.Header.Set("X-GitHub-Delivery", "example-delivery")
				request.Header.Set("X-GitHub-Event", "issues")
				response := httptest.NewRecorder()
				entry.ServeHTTP(response, request)
				return response
			}
			refresh := func(organization tenant.Organization) <-chan error {
				result := make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					result <- service.Refresh(t.Context(), organization)
				}()
				return result
			}
			if err := service.Refresh(t.Context(), beta); err != nil {
				t.Fatal(err)
			}
			if test.loaded {
				if err := service.Refresh(t.Context(), alpha); err != nil {
					t.Fatal(err)
				}
			}
			first := refresh(alpha)
			<-blocked
			if !service.githubRoutes.mu.TryLock() {
				t.Fatal("blocked tenant service request holds shared routing lock")
			}
			service.githubRoutes.mu.Unlock()
			if err := service.Refresh(t.Context(), beta); err != nil {
				t.Fatal(err)
			}
			if betaCalls.Load() != 2 {
				t.Fatalf("other tenant refresh calls=%d", betaCalls.Load())
			}
			expectedBetaDeliveries := int64(1)
			expectedAlphaDeliveries := int64(0)
			if test.loaded {
				expectedAlphaDeliveries = 1
			}
			if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != expectedBetaDeliveries {
				t.Fatalf("healthy tenant pending routing status=%d betaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), response.Body.String())
			}
			if response := webhook("example-org/alpha-old"); response.Code != test.pendingStatus || alphaDeliveries.Load() != expectedAlphaDeliveries || !test.loaded && !strings.Contains(response.Body.String(), `"code":"tenant_unavailable"`) {
				t.Fatalf("alpha pending routing status=%d alphaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), response.Body.String())
			}
			if test.loaded {
				service.githubRoutes.mu.Lock()
				priorAvailable := slices.Equal(service.githubRoutes.byOrganization[alpha.ID], []string{"example-org/alpha-old", "example-org/shared"}) && !service.githubRoutes.unavailable[alpha.ID]
				service.githubRoutes.mu.Unlock()
				if !priorAvailable {
					t.Fatal("in-flight refresh changed previously available routing")
				}
			}
			second := refresh(alpha)
			releaseOnce.Do(func() { close(release) })
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			if err := <-second; err != nil {
				t.Fatal(err)
			}
			assertRoutes := func(unavailable bool) {
				t.Helper()
				routes := &service.githubRoutes
				routes.mu.Lock()
				defer routes.mu.Unlock()
				if !slices.Equal(routes.byOrganization[alpha.ID], []string{"example-org/alpha-new", "example-org/shared"}) || !slices.Equal(routes.byOrganization[beta.ID], []string{"example-org/beta", "example-org/shared"}) || len(routes.byRepository["example-org/alpha-old"]) != 0 || routes.unavailable[alpha.ID] != unavailable || routes.unavailable[beta.ID] {
					t.Fatalf("routes=%v repositories=%v unavailable=%v", routes.byOrganization, routes.byRepository, routes.unavailable)
				}
			}
			assertRoutes(false)
			expectedBetaDeliveries++
			if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != expectedBetaDeliveries {
				t.Fatalf("available routing status=%d betaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), response.Body.String())
			}
			for _, failure := range []string{"HTTP refusal", "malformed repositories", "transport failure"} {
				if err := service.Refresh(t.Context(), alpha); err == nil {
					t.Fatalf("%s refresh succeeded", failure)
				}
				assertRoutes(true)
				expectedBetaDeliveries++
				if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != expectedBetaDeliveries {
					t.Fatalf("%s healthy tenant status=%d betaDeliveries=%d body=%s", failure, response.Code, betaDeliveries.Load(), response.Body.String())
				}
				for _, unavailableRepo := range []string{"example-org/alpha-new", "example-org/alpha-unmapped", "example-org/shared"} {
					if response := webhook(unavailableRepo); response.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != expectedAlphaDeliveries || betaDeliveries.Load() != expectedBetaDeliveries {
						t.Fatalf("%s %s status=%d alphaDeliveries=%d betaDeliveries=%d", failure, unavailableRepo, response.Code, alphaDeliveries.Load(), betaDeliveries.Load())
					}
				}
			}
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatal(err)
			}
			assertRoutes(false)
			expectedBetaDeliveries++
			expectedAlphaDeliveries++
			if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != expectedBetaDeliveries {
				t.Fatalf("recovered beta routing status=%d betaDeliveries=%d", response.Code, betaDeliveries.Load())
			}
			if response := webhook("example-org/alpha-new"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != expectedAlphaDeliveries || alphaCalls.Load() != blockedCall+5 {
				t.Fatalf("recovered alpha routing status=%d alphaDeliveries=%d refreshes=%d", response.Code, alphaDeliveries.Load(), alphaCalls.Load())
			}
		})
	}

	t.Run("failed refresh preserves retryability for newly added shared binding while keeping healthy exclusive delivery", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		var alphaCalls, alphaDeliveries, betaDeliveries atomic.Int64
		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						switch alphaCalls.Add(1) {
						case 1:
							raw = `["example-org/alpha-old"]`
						case 2, 3:
							status = http.StatusServiceUnavailable
						default:
							raw = `["example-org/alpha-old","example-org/shared"]`
						}
					}
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					default:
						t.Errorf("unexpected webhook target=%s", organization.ID)
					}
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", service.Webhook)

		alpha, err := service.deps.ReadyOrganization(t.Context(), "org_alpha")
		if err != nil {
			t.Fatal(err)
		}
		beta, err := service.deps.ReadyOrganization(t.Context(), "org_beta")
		if err != nil {
			t.Fatal(err)
		}
		webhook := func(repo string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", "example-delivery")
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			return response
		}
		if err := service.Refresh(t.Context(), beta); err != nil {
			t.Fatal(err)
		}
		if err := service.Refresh(t.Context(), alpha); err != nil {
			t.Fatal(err)
		}
		if err := service.Refresh(t.Context(), alpha, "Example-Org/Shared"); err == nil {
			t.Fatal("expected alpha refresh failure after adding shared binding")
		}
		if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
			t.Fatalf("healthy exclusive repo status=%d betaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), response.Body.String())
		}
		if response := webhook("example-org/shared"); response.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 1 {
			t.Fatalf("newly added shared repo status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
		if err := service.Refresh(t.Context(), alpha); err == nil {
			t.Fatal("expected second alpha refresh failure")
		}
		if response := webhook("example-org/shared"); response.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 1 {
			t.Fatalf("newly added shared repo after follow-up failure status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
		if err := service.Refresh(t.Context(), alpha); err != nil {
			t.Fatal(err)
		}
		if response := webhook("example-org/shared"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
			t.Fatalf("recovered shared repo status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
	})

	t.Run("failed initial discovery isolates healthy tenant while keeping unmapped repo retryable", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		var alphaCalls, alphaDeliveries, betaDeliveries atomic.Int64
		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						if alphaCalls.Add(1) == 1 {
							status = http.StatusServiceUnavailable
						} else {
							raw = `["example-org/alpha","example-org/shared"]`
						}
					}
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					default:
						t.Errorf("unexpected webhook target=%s", organization.ID)
					}
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", service.Webhook)

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		webhook := func(repo string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", "example-delivery")
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			return response
		}

		service.BeginDiscovery()
		service.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
		service.FinishDiscovery()

		if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != 1 {
			t.Fatalf("healthy exclusive repo after failed initial alpha discovery status=%d betaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), response.Body.String())
		}
		if response := webhook("example-org/shared"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 2 {
			t.Fatalf("mapped healthy repo after failed initial alpha discovery status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
		if response := webhook("example-org/alpha"); response.Code != http.StatusServiceUnavailable || alphaDeliveries.Load() != 0 || betaDeliveries.Load() != 2 {
			t.Fatalf("unmapped alpha repo after failed initial alpha discovery status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
		if err := service.Refresh(t.Context(), alpha); err != nil {
			t.Fatal(err)
		}
		if alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
			t.Fatalf("deferred shared delivery not reconciled to alpha on recovery: alphaDeliveries=%d betaDeliveries=%d", alphaDeliveries.Load(), betaDeliveries.Load())
		}
		service.githubRoutes.mu.Lock()
		remainingUnresolved := len(service.githubRoutes.unresolved)
		remainingDeferred := len(service.githubRoutes.deferred)
		service.githubRoutes.mu.Unlock()
		if remainingUnresolved != 0 || remainingDeferred != 0 {
			t.Fatalf("unresolved/deferred state not cleared after recovery: unresolved=%d deferred=%d", remainingUnresolved, remainingDeferred)
		}
		if response := webhook("example-org/alpha"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != 2 {
			t.Fatalf("alpha repo after recovery status=%d alphaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), response.Body.String())
		}
		if response := webhook("example-org/shared"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != 3 || betaDeliveries.Load() != 3 {
			t.Fatalf("shared repo after alpha recovery status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
	})

	t.Run("pending repositories are bounded per organization with oldest eviction and deferred reconciliation", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		var failRefresh atomic.Bool
		var alphaDeliveries, betaDeliveries atomic.Int64
		var alphaRecovered atomic.Bool
		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_beta" {
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/beta","example-org/repo-000"]`)), Request: request}, nil
					}
					if failRefresh.Load() {
						return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
					}
					if alphaRecovered.Load() {
						return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/alpha","example-org/repo-000"]`)), Request: request}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/alpha"]`)), Request: request}, nil
				case "/internal/v1/github/webhook":
					switch organization.ID {
					case "org_alpha":
						alphaDeliveries.Add(1)
					case "org_beta":
						betaDeliveries.Add(1)
					default:
						t.Errorf("unexpected webhook target=%s", organization.ID)
					}
					return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"duplicate":false}`)), Request: request}, nil
				default:
					return nil, errors.New("unexpected tenant request")
				}
			}), nil
		}
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", service.Webhook)
		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		webhook := func(repo string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", "example-delivery")
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			return response
		}

		if err := service.Refresh(t.Context(), beta); err != nil {
			t.Fatal(err)
		}
		if err := service.Refresh(t.Context(), alpha); err != nil {
			t.Fatal(err)
		}
		failRefresh.Store(true)

		total := maxPendingRepositoriesPerOrg + 10
		for i := range total {
			if err := service.Refresh(t.Context(), alpha, fmt.Sprintf("example-org/repo-%03d", i)); err == nil {
				t.Fatalf("refresh %d unexpectedly succeeded", i)
			}
		}

		service.githubRoutes.mu.Lock()
		orgPendingCount := len(service.githubRoutes.pendingByOrganization[alpha.ID])
		pendingRepoCount := len(service.githubRoutes.pendingByRepository)
		_, oldestPresent := service.githubRoutes.pendingByRepository["example-org/repo-000"]
		_, newestPresent := service.githubRoutes.pendingByRepository[fmt.Sprintf("example-org/repo-%03d", total-1)]
		_, alphaUnresolved := service.githubRoutes.unresolved[alpha.ID]
		service.githubRoutes.mu.Unlock()

		if orgPendingCount != maxPendingRepositoriesPerOrg || pendingRepoCount != maxPendingRepositoriesPerOrg {
			t.Fatalf("pending counts org=%d repo=%d, want %d", orgPendingCount, pendingRepoCount, maxPendingRepositoriesPerOrg)
		}
		if oldestPresent {
			t.Fatal("oldest pending repository was not evicted")
		}
		if !newestPresent {
			t.Fatal("newest pending repository missing")
		}
		if !alphaUnresolved {
			t.Fatal("pending repository eviction did not mark organization unresolved")
		}

		if response := webhook("example-org/beta"); response.Code != http.StatusAccepted || betaDeliveries.Load() != 1 || alphaDeliveries.Load() != 0 {
			t.Fatalf("healthy exclusive repo after pending eviction status=%d betaDeliveries=%d alphaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), alphaDeliveries.Load(), response.Body.String())
		}
		if response := webhook("example-org/repo-000"); response.Code != http.StatusAccepted || betaDeliveries.Load() != 2 || alphaDeliveries.Load() != 0 {
			t.Fatalf("evicted shared repo before recovery status=%d betaDeliveries=%d alphaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), alphaDeliveries.Load(), response.Body.String())
		}
		if response := webhook(fmt.Sprintf("example-org/repo-%03d", total-1)); response.Code != http.StatusServiceUnavailable || betaDeliveries.Load() != 2 || alphaDeliveries.Load() != 0 {
			t.Fatalf("non-evicted pending repo status=%d betaDeliveries=%d alphaDeliveries=%d body=%s", response.Code, betaDeliveries.Load(), alphaDeliveries.Load(), response.Body.String())
		}

		alphaRecovered.Store(true)
		failRefresh.Store(false)
		if err := service.Refresh(t.Context(), alpha); err != nil {
			t.Fatal(err)
		}
		if alphaDeliveries.Load() != 1 || betaDeliveries.Load() != 2 {
			t.Fatalf("evicted shared repo not reconciled to alpha on recovery: alphaDeliveries=%d betaDeliveries=%d", alphaDeliveries.Load(), betaDeliveries.Load())
		}
		service.githubRoutes.mu.Lock()
		remainingOrg := len(service.githubRoutes.pendingByOrganization)
		remainingRepo := len(service.githubRoutes.pendingByRepository)
		remainingUnresolved := len(service.githubRoutes.unresolved)
		remainingDeferred := len(service.githubRoutes.deferred)
		service.githubRoutes.mu.Unlock()
		if remainingOrg != 0 || remainingRepo != 0 || remainingUnresolved != 0 || remainingDeferred != 0 {
			t.Fatalf("pending/unresolved/deferred maps not cleared after recovery: org=%d repo=%d unresolved=%d deferred=%d", remainingOrg, remainingRepo, remainingUnresolved, remainingDeferred)
		}
		if response := webhook("example-org/repo-000"); response.Code != http.StatusAccepted || alphaDeliveries.Load() != 2 || betaDeliveries.Load() != 3 {
			t.Fatalf("evicted shared repo after recovery status=%d alphaDeliveries=%d betaDeliveries=%d body=%s", response.Code, alphaDeliveries.Load(), betaDeliveries.Load(), response.Body.String())
		}
	})

	t.Run("concurrent refreshes coalesce into one follow-up call and respect waiter cancellation", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		blocked := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		var workers sync.WaitGroup
		defer func() {
			releaseOnce.Do(func() { close(release) })
			workers.Wait()
		}()
		var alphaCalls atomic.Int64
		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				call := alphaCalls.Add(1)
				if call == 1 {
					close(blocked)
					select {
					case <-release:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/alpha-v1"]`)), Request: request}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`["example-org/alpha-v2"]`)), Request: request}, nil
			}), nil
		}
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall})
		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}

		firstErr := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			firstErr <- service.Refresh(t.Context(), alpha)
		}()
		<-blocked

		const coalescedCount = 10
		waiterErrs := make(chan error, coalescedCount)
		for range coalescedCount {
			workers.Add(1)
			go func() {
				defer workers.Done()
				waiterErrs <- service.Refresh(t.Context(), alpha)
			}()
		}

		cancelCtx, cancelWaiter := context.WithCancel(t.Context())
		canceledErr := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			canceledErr <- service.Refresh(cancelCtx, alpha)
		}()

		testenv.WaitUntil(t, t.Context(), func() error {
			service.githubRoutes.mu.Lock()
			defer service.githubRoutes.mu.Unlock()
			state := service.githubRoutes.orgRefreshes[alpha.ID]
			if state == nil || state.next == nil || state.next.waiters != coalescedCount+1 {
				return errors.New("waiting for coalesced callers to join")
			}
			return nil
		})

		cancelWaiter()
		if err := <-canceledErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
		}

		releaseOnce.Do(func() { close(release) })
		if err := <-firstErr; err != nil {
			t.Fatalf("first refresh err = %v", err)
		}
		for range coalescedCount {
			if err := <-waiterErrs; err != nil {
				t.Fatalf("coalesced refresh err = %v", err)
			}
		}

		if got := alphaCalls.Load(); got != 2 {
			t.Fatalf("alpha refresh calls = %d, want 2 (1 active + 1 coalesced follow-up)", got)
		}
		service.githubRoutes.mu.Lock()
		activeStates := len(service.githubRoutes.orgRefreshes)
		repos := slices.Clone(service.githubRoutes.byOrganization[alpha.ID])
		service.githubRoutes.mu.Unlock()
		if activeStates != 0 {
			t.Fatalf("orgRefreshes len = %d, want 0", activeStates)
		}
		if !slices.Equal(repos, []string{"example-org/alpha-v2"}) {
			t.Fatalf("alpha routes = %v, want [example-org/alpha-v2]", repos)
		}
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }
