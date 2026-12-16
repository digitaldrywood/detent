package webhooks

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
		store := newMemoryDeferredStore()
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), DeferredStore: store, OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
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
		for _, limitCase := range []struct {
			name        string
			padBytes    int
			sharedCount int
			betaCount   int
		}{
			{name: "count limit", sharedCount: 80, betaCount: 20},
			{name: "byte limit", padBytes: 1500 << 10, sharedCount: 2, betaCount: 0},
		} {
			t.Run(limitCase.name, func(t *testing.T) {
				secret := []byte("example-webhook-secret")
				var alphaCalls atomic.Int64
				var deliveredMu sync.Mutex
				alphaDelivered := make([]string, 0)
				betaDelivered := make([]string, 0)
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
							deliveryID := request.URL.Query().Get("delivery_id")
							deliveredMu.Lock()
							switch organization.ID {
							case "org_alpha":
								alphaDelivered = append(alphaDelivered, deliveryID)
							case "org_beta":
								betaDelivered = append(betaDelivered, deliveryID)
							default:
								t.Errorf("unexpected webhook target=%s", organization.ID)
							}
							deliveredMu.Unlock()
							status, raw = http.StatusAccepted, `{"duplicate":false}`
						default:
							return nil, errors.New("unexpected tenant request")
						}
						return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
					}), nil
				}
				store := newMemoryDeferredStore()
				caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
				service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), DeferredStore: store, OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
					ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
						return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
					},
				})
				entry := echo.New()
				entry.POST("/api/v1/webhooks/github", service.Webhook)

				alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
				beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
				pad := strings.Repeat("x", limitCase.padBytes)
				webhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
					t.Helper()
					payload := `{"repository":{"full_name":"` + repo + `"},"pad":"` + pad + `"}`
					mac := hmac.New(sha256.New, secret)
					_, _ = mac.Write([]byte(payload))
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
					request.Header.Set("X-GitHub-Delivery", deliveryID)
					request.Header.Set("X-GitHub-Event", "issues")
					response := httptest.NewRecorder()
					entry.ServeHTTP(response, request)
					return response
				}

				service.BeginDiscovery()
				service.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
				service.FinishDiscovery()

				wantAlpha := make([]string, 0, limitCase.sharedCount)
				wantBeta := make([]string, 0, limitCase.sharedCount+limitCase.betaCount)
				for i := range limitCase.sharedCount {
					id := fmt.Sprintf("shared-%02d", i)
					wantAlpha = append(wantAlpha, id)
					wantBeta = append(wantBeta, id)
					if response := webhook("example-org/shared", id); response.Code != http.StatusAccepted {
						t.Fatalf("shared delivery %s status=%d body=%s", id, response.Code, response.Body.String())
					}
				}
				for i := range limitCase.betaCount {
					id := fmt.Sprintf("beta-%02d", i)
					wantBeta = append(wantBeta, id)
					if response := webhook("example-org/beta", id); response.Code != http.StatusAccepted {
						t.Fatalf("beta delivery %s status=%d body=%s", id, response.Code, response.Body.String())
					}
				}

				if response := webhook("example-org/alpha", "alpha-unmapped"); response.Code != http.StatusServiceUnavailable {
					t.Fatalf("unmapped alpha repo status=%d, want 503 body=%s", response.Code, response.Body.String())
				}

				deliveredMu.Lock()
				preAlpha := slices.Clone(alphaDelivered)
				preBeta := slices.Clone(betaDelivered)
				deliveredMu.Unlock()
				if len(preAlpha) != 0 {
					t.Fatalf("alpha received deliveries before recovery: %v", preAlpha)
				}
				if !slices.Equal(preBeta, wantBeta) {
					t.Fatalf("beta deliveries before recovery = %v, want %v", preBeta, wantBeta)
				}

				if err := service.Refresh(t.Context(), alpha); err != nil {
					t.Fatal(err)
				}

				deliveredMu.Lock()
				reconciledAlpha := slices.Clone(alphaDelivered)
				reconciledBeta := slices.Clone(betaDelivered)
				deliveredMu.Unlock()
				if !slices.Equal(reconciledAlpha, wantAlpha) {
					t.Fatalf("alpha reconciled deliveries = %v, want %v", reconciledAlpha, wantAlpha)
				}
				if !slices.Equal(reconciledBeta, wantBeta) {
					t.Fatalf("beta deliveries changed during alpha recovery = %v, want %v", reconciledBeta, wantBeta)
				}

				service.githubRoutes.mu.Lock()
				remainingUnresolved := len(service.githubRoutes.unresolved)
				service.githubRoutes.mu.Unlock()
				storeUnresolved, storeDeferred := store.counts()
				if remainingUnresolved != 0 || storeUnresolved != 0 || storeDeferred != 0 {
					t.Fatalf("unresolved/deferred state not cleared after recovery: memUnresolved=%d storeUnresolved=%d storeDeferred=%d", remainingUnresolved, storeUnresolved, storeDeferred)
				}

				if response := webhook("example-org/alpha", "alpha-unmapped"); response.Code != http.StatusAccepted {
					t.Fatalf("retried alpha repo after recovery status=%d body=%s", response.Code, response.Body.String())
				}
				if response := webhook("example-org/beta", "beta-after"); response.Code != http.StatusAccepted {
					t.Fatalf("beta after recovery status=%d body=%s", response.Code, response.Body.String())
				}
				if response := webhook("example-org/shared", "shared-after"); response.Code != http.StatusAccepted {
					t.Fatalf("shared after recovery status=%d body=%s", response.Code, response.Body.String())
				}

				wantAlpha = append(wantAlpha, "alpha-unmapped", "shared-after")
				wantBeta = append(wantBeta, "beta-after", "shared-after")
				deliveredMu.Lock()
				finalAlpha := slices.Clone(alphaDelivered)
				finalBeta := slices.Clone(betaDelivered)
				deliveredMu.Unlock()
				if !slices.Equal(finalAlpha, wantAlpha) {
					t.Fatalf("final alpha deliveries = %v, want %v", finalAlpha, wantAlpha)
				}
				if !slices.Equal(finalBeta, wantBeta) {
					t.Fatalf("final beta deliveries = %v, want %v", finalBeta, wantBeta)
				}
			})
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
		store := newMemoryDeferredStore()
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), DeferredStore: store, OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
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
		service.githubRoutes.mu.Unlock()
		storeUnresolved, storeDeferred := store.counts()
		if remainingOrg != 0 || remainingRepo != 0 || remainingUnresolved != 0 || storeUnresolved != 0 || storeDeferred != 0 {
			t.Fatalf("pending/unresolved/deferred state not cleared after recovery: org=%d repo=%d unresolved=%d storeUnresolved=%d storeDeferred=%d", remainingOrg, remainingRepo, remainingUnresolved, storeUnresolved, storeDeferred)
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

	t.Run("older in-flight refresh does not advance cursor past newer uncertain mutation", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			withReplay  bool
			firstRepos  string
			secondRepos string
		}{
			{
				name:        "without replay in older refresh",
				withReplay:  false,
				firstRepos:  `["example-org/alpha"]`,
				secondRepos: `["example-org/alpha","example-org/shared-v2"]`,
			},
			{
				name:        "with replay in older refresh",
				withReplay:  true,
				firstRepos:  `["example-org/alpha","example-org/shared-v1"]`,
				secondRepos: `["example-org/alpha","example-org/shared-v1","example-org/shared-v2"]`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				secret := []byte("example-webhook-secret")
				refresh1Blocked := make(chan struct{})
				releaseRefresh1 := make(chan struct{})
				refresh2Blocked := make(chan struct{})
				releaseRefresh2 := make(chan struct{})
				var release1Once, release2Once sync.Once
				var workers sync.WaitGroup
				defer func() {
					release1Once.Do(func() { close(releaseRefresh1) })
					release2Once.Do(func() { close(releaseRefresh2) })
					workers.Wait()
				}()

				var alphaRepoCalls atomic.Int64
				var deliveredMu sync.Mutex
				alphaDelivered := make([]string, 0)
				betaDelivered := make([]string, 0)
				transport := func(organization tenant.Organization) (http.RoundTripper, error) {
					return roundTripper(func(request *http.Request) (*http.Response, error) {
						status, raw := http.StatusOK, `["example-org/beta","example-org/shared-v1","example-org/shared-v2"]`
						switch request.URL.Path {
						case "/internal/v1/github/repositories":
							if organization.ID == "org_alpha" {
								call := alphaRepoCalls.Add(1)
								switch {
								case call == 1:
									raw = `["example-org/alpha"]`
								case tc.withReplay && call == 2:
									status = http.StatusServiceUnavailable
								case (!tc.withReplay && call == 2) || (tc.withReplay && call == 3):
									close(refresh1Blocked)
									select {
									case <-releaseRefresh1:
									case <-request.Context().Done():
										return nil, request.Context().Err()
									}
									raw = tc.firstRepos
								default:
									close(refresh2Blocked)
									select {
									case <-releaseRefresh2:
									case <-request.Context().Done():
										return nil, request.Context().Err()
									}
									raw = tc.secondRepos
								}
							}
						case "/internal/v1/github/webhook":
							deliveryID := request.URL.Query().Get("delivery_id")
							deliveredMu.Lock()
							switch organization.ID {
							case "org_alpha":
								alphaDelivered = append(alphaDelivered, deliveryID)
							case "org_beta":
								betaDelivered = append(betaDelivered, deliveryID)
							default:
								t.Errorf("unexpected webhook target=%s", organization.ID)
							}
							deliveredMu.Unlock()
							status, raw = http.StatusAccepted, `{"duplicate":false}`
						default:
							return nil, errors.New("unexpected tenant request")
						}
						return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
					}), nil
				}
				store := newMemoryDeferredStore()
				caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
				service := New(Deps{Secret: secret, Logger: slog.New(slog.DiscardHandler), DeferredStore: store, OrganizationNotFound: errors.New("organization is not registered"), ServiceCall: caller.ServiceCall, Claims: caller.Claims, SignedCall: caller.SignedCall,
					ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
						return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
					},
				})
				entry := echo.New()
				entry.POST("/api/v1/webhooks/github", service.Webhook)

				alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
				beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
				webhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
					t.Helper()
					payload := `{"repository":{"full_name":"` + repo + `"}}`
					mac := hmac.New(sha256.New, secret)
					_, _ = mac.Write([]byte(payload))
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
					request.Header.Set("X-GitHub-Delivery", deliveryID)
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
				if tc.withReplay {
					if err := service.RefreshUncertain(t.Context(), alpha); err == nil {
						t.Fatal("expected initial uncertain refresh to fail")
					}
					if response := webhook("example-org/shared-v1", "shared-v1-before-refresh1"); response.Code != http.StatusAccepted {
						t.Fatalf("shared-v1 webhook status=%d body=%s", response.Code, response.Body.String())
					}
				}

				refresh1Err := make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					refresh1Err <- service.Refresh(t.Context(), alpha)
				}()
				<-refresh1Blocked

				uncertainErr := make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					uncertainErr <- service.RefreshUncertain(t.Context(), alpha)
				}()
				testenv.WaitUntil(t, t.Context(), func() error {
					service.githubRoutes.mu.Lock()
					defer service.githubRoutes.mu.Unlock()
					state := service.githubRoutes.orgRefreshes[alpha.ID]
					if state == nil || state.next == nil || !service.githubRoutes.unresolved[alpha.ID] {
						return errors.New("waiting for RefreshUncertain to queue follow-up")
					}
					return nil
				})

				if response := webhook("example-org/shared-v2", "shared-v2-during-refresh1"); response.Code != http.StatusAccepted {
					t.Fatalf("shared-v2 webhook status=%d body=%s", response.Code, response.Body.String())
				}
				if response := webhook("example-org/alpha-brand-new", "alpha-unmapped-during-uncertain"); response.Code != http.StatusServiceUnavailable {
					t.Fatalf("unmapped webhook during unresolved state status=%d, want 503", response.Code)
				}

				release1Once.Do(func() { close(releaseRefresh1) })
				if err := <-refresh1Err; err != nil {
					t.Fatalf("refresh1 err = %v", err)
				}
				<-refresh2Blocked

				service.githubRoutes.mu.Lock()
				stillUnresolved := service.githubRoutes.unresolved[alpha.ID]
				service.githubRoutes.mu.Unlock()
				storeUnresolved, storeDeferred := store.counts()
				if !stillUnresolved || storeUnresolved == 0 || storeDeferred == 0 {
					t.Fatalf("older refresh cleared unresolved/deferred state prematurely: unresolved=%v storeUnresolved=%d storeDeferred=%d", stillUnresolved, storeUnresolved, storeDeferred)
				}

				release2Once.Do(func() { close(releaseRefresh2) })
				if err := <-uncertainErr; err != nil {
					t.Fatalf("refresh2 err = %v", err)
				}

				wantAlpha := []string{"shared-v2-during-refresh1"}
				wantBeta := []string{"shared-v2-during-refresh1"}
				if tc.withReplay {
					wantAlpha = []string{"shared-v1-before-refresh1", "shared-v2-during-refresh1"}
					wantBeta = []string{"shared-v1-before-refresh1", "shared-v2-during-refresh1"}
				}
				deliveredMu.Lock()
				gotAlpha := slices.Clone(alphaDelivered)
				gotBeta := slices.Clone(betaDelivered)
				deliveredMu.Unlock()
				if !slices.Equal(gotAlpha, wantAlpha) {
					t.Fatalf("alpha deliveries = %v, want %v", gotAlpha, wantAlpha)
				}
				if !slices.Equal(gotBeta, wantBeta) {
					t.Fatalf("beta deliveries = %v, want %v", gotBeta, wantBeta)
				}

				service.githubRoutes.mu.Lock()
				remainingUnresolved := len(service.githubRoutes.unresolved)
				service.githubRoutes.mu.Unlock()
				storeUnresolved, storeDeferred = store.counts()
				if remainingUnresolved != 0 || storeUnresolved != 0 || storeDeferred != 0 {
					t.Fatalf("unresolved/deferred state not cleared: unresolved=%d storeUnresolved=%d storeDeferred=%d", remainingUnresolved, storeUnresolved, storeDeferred)
				}
			})
		}
	})

	t.Run("durable deferred store preserves unresolved deliveries across service restart and fails closed when unavailable", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var alphaHealthy atomic.Bool
		var deliveredMu sync.Mutex
		alphaDelivered := make([]string, 0)
		betaDelivered := make([]string, 0)

		newService := func() (*Service, *echo.Echo) {
			transport := func(organization tenant.Organization) (http.RoundTripper, error) {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
					switch request.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_alpha" {
							if !alphaHealthy.Load() {
								status = http.StatusServiceUnavailable
							} else {
								raw = `["example-org/alpha","example-org/shared"]`
							}
						}
					case "/internal/v1/github/webhook":
						deliveryID := request.URL.Query().Get("delivery_id")
						deliveredMu.Lock()
						switch organization.ID {
						case "org_alpha":
							alphaDelivered = append(alphaDelivered, deliveryID)
						case "org_beta":
							betaDelivered = append(betaDelivered, deliveryID)
						}
						deliveredMu.Unlock()
						status, raw = http.StatusAccepted, `{"duplicate":false}`
					default:
						return nil, errors.New("unexpected tenant request")
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
				}), nil
			}
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			svc := New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				DeferredStore:        store,
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
			})
			e := echo.New()
			e.POST("/api/v1/webhooks/github", svc.Webhook)
			return svc, e
		}

		send := func(e *echo.Echo, repo, deliveryID string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", deliveryID)
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			e.ServeHTTP(response, request)
			return response
		}

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}

		svc1, entry1 := newService()
		svc1.BeginDiscovery()
		svc1.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
		svc1.FinishDiscovery()

		if resp := send(entry1, "example-org/shared", "shared-before-restart"); resp.Code != http.StatusAccepted {
			t.Fatalf("shared webhook before restart status=%d body=%s", resp.Code, resp.Body.String())
		}
		store.setRecordErr(errors.New("postgres write failed"))
		if resp := send(entry1, "example-org/shared", "shared-store-down"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("shared webhook with failing deferred store status=%d, want 503", resp.Code)
		}
		store.setRecordErr(nil)

		// Recreate service to simulate process restart before Alpha recovers.
		alphaHealthy.Store(true)
		svc2, _ := newService()
		if err := svc2.LoadUnresolved(t.Context()); err != nil {
			t.Fatalf("LoadUnresolved() error = %v", err)
		}
		svc2.BeginDiscovery()
		pendingReplay := svc2.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
		svc2.FinishDiscovery()
		svc2.RecoverDeferred(t.Context(), pendingReplay)

		deliveredMu.Lock()
		gotAlpha := slices.Clone(alphaDelivered)
		gotBeta := slices.Clone(betaDelivered)
		deliveredMu.Unlock()
		if !slices.Equal(gotAlpha, []string{"shared-before-restart"}) {
			t.Fatalf("alpha deliveries after restart recovery = %v, want [shared-before-restart]", gotAlpha)
		}
		if !slices.Equal(gotBeta, []string{"shared-before-restart"}) {
			t.Fatalf("beta deliveries = %v, want [shared-before-restart]", gotBeta)
		}
		storeUnresolved, storeDeferred := store.counts()
		if storeUnresolved != 0 || storeDeferred != 0 {
			t.Fatalf("store not pruned after restart recovery: unresolved=%d deferred=%d", storeUnresolved, storeDeferred)
		}
	})

	t.Run("paused MarkUnresolved boundary rejects shared delivery until persisted and preserves retryability on marker failure", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var deliveredMu sync.Mutex
		alphaDelivered := make([]string, 0)
		betaDelivered := make([]string, 0)
		var alphaFail atomic.Bool

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						if alphaFail.Load() {
							status = http.StatusServiceUnavailable
						} else {
							raw = `["example-org/alpha","example-org/shared"]`
						}
					}
				case "/internal/v1/github/webhook":
					deliveryID := request.URL.Query().Get("delivery_id")
					deliveredMu.Lock()
					switch organization.ID {
					case "org_alpha":
						alphaDelivered = append(alphaDelivered, deliveryID)
					case "org_beta":
						betaDelivered = append(betaDelivered, deliveryID)
					}
					deliveredMu.Unlock()
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}

		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		svc := New(Deps{
			Secret:               secret,
			Logger:               slog.New(slog.DiscardHandler),
			DeferredStore:        store,
			OrganizationNotFound: errors.New("organization is not registered"),
			ServiceCall:          caller.ServiceCall,
			Claims:               caller.Claims,
			SignedCall:           caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", svc.Webhook)

		send := func(repo, deliveryID string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", deliveryID)
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			return response
		}

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		if err := svc.Refresh(t.Context(), beta); err != nil {
			t.Fatalf("Refresh(beta) error = %v", err)
		}

		markEntered := make(chan struct{})
		releaseMark := make(chan struct{})
		var releaseOnce sync.Once
		var markEnteredOnce sync.Once
		var markCalls atomic.Int32
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseMark) }) })

		store.mu.Lock()
		store.onMarkUnresolved = func(ctx context.Context, orgID string) error {
			if orgID == "org_alpha" {
				markCalls.Add(1)
				markEnteredOnce.Do(func() { close(markEntered) })
				select {
				case <-releaseMark:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		store.mu.Unlock()

		markDone := make(chan struct{})
		go func() {
			defer close(markDone)
			svc.MarkUnresolved(t.Context(), "org_alpha")
		}()

		<-markEntered
		var extraMarks sync.WaitGroup
		for range 8 {
			extraMarks.Add(1)
			go func() {
				defer extraMarks.Done()
				svc.MarkUnresolved(t.Context(), "org_alpha")
			}()
		}

		if resp := send("example-org/beta", "beta-during-mark"); resp.Code != http.StatusAccepted {
			t.Fatalf("healthy beta exclusive webhook while alpha MarkUnresolved paused status=%d body=%s, want 202", resp.Code, resp.Body.String())
		}
		if resp := send("example-org/shared", "shared-during-mark"); resp.Code != http.StatusAccepted {
			t.Fatalf("shared webhook while alpha MarkUnresolved paused status=%d body=%s, want 202", resp.Code, resp.Body.String())
		}
		svc.PruneDeferred(t.Context())

		testenv.WaitUntil(t, t.Context(), func() error {
			svc.githubRoutes.mu.Lock()
			pending := svc.githubRoutes.unresolvedPending["org_alpha"]
			waiters := 0
			if pending != nil {
				waiters = pending.waiters
			}
			svc.githubRoutes.mu.Unlock()
			if waiters < 8 {
				return fmt.Errorf("waiting for 8 coalesced MarkUnresolved callers, have %d", waiters)
			}
			return nil
		})

		releaseOnce.Do(func() { close(releaseMark) })
		<-markDone
		extraMarks.Wait()
		if calls := markCalls.Load(); calls > 2 {
			t.Fatalf("concurrent MarkUnresolved calls = %d, want coalesced <= 2", calls)
		}

		store.mu.Lock()
		store.onMarkUnresolved = nil
		store.mu.Unlock()

		if resp := send("example-org/shared", "shared-after-mark"); resp.Code != http.StatusAccepted {
			t.Fatalf("shared webhook after MarkUnresolved committed status=%d body=%s", resp.Code, resp.Body.String())
		}
		if err := svc.Refresh(t.Context(), alpha); err != nil {
			t.Fatalf("Refresh(alpha) error = %v", err)
		}
		deliveredMu.Lock()
		gotAlpha := slices.Clone(alphaDelivered)
		gotBeta := slices.Clone(betaDelivered)
		deliveredMu.Unlock()
		if !slices.Equal(gotAlpha, []string{"shared-during-mark", "shared-after-mark"}) {
			t.Fatalf("alpha deliveries = %v, want [shared-during-mark shared-after-mark]", gotAlpha)
		}
		if !slices.Equal(gotBeta, []string{"beta-during-mark", "shared-during-mark", "shared-after-mark"}) {
			t.Fatalf("beta deliveries = %v, want [beta-during-mark shared-during-mark shared-after-mark]", gotBeta)
		}

		// Marker persistence failure must keep affected/unmapped deliveries retryable (503)
		// without blocking exclusive deliveries for healthy tenants.
		store.setMarkErr(errors.New("postgres unavailable"))
		svc.MarkUnresolved(t.Context(), "org_alpha")
		if resp := send("example-org/shared", "shared-after-mark-failure"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("shared webhook after failed MarkUnresolved status=%d, want 503", resp.Code)
		}
		if resp := send("example-org/unknown", "unknown-after-mark-failure"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("unknown webhook after failed MarkUnresolved status=%d, want 503", resp.Code)
		}
		if resp := send("example-org/beta", "beta-during-mark-failure"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("webhook while marker persistence fails status=%d body=%s, want 503", resp.Code, resp.Body.String())
		}

		// Once DB recovers, healthy beta deliveries persist alpha's unresolved marker without waiting for alpha to refresh.
		store.setMarkErr(nil)
		if resp := send("example-org/beta", "beta-after-mark-recovered-no-alpha-refresh"); resp.Code != http.StatusAccepted {
			t.Fatalf("healthy beta exclusive webhook after storage recovered status=%d body=%s, want 202", resp.Code, resp.Body.String())
		}
		if _, found, err := store.GetUnresolved(t.Context(), "org_alpha"); err != nil || !found {
			t.Fatalf("GetUnresolved(alpha) after healthy beta retry = found=%v err=%v, want true", found, err)
		}
		alphaFail.Store(true)
		if err := svc.Refresh(t.Context(), alpha); err == nil {
			t.Fatal("expected alpha refresh failure while tenant hub is down")
		}
		if resp := send("example-org/beta", "beta-after-marker-recovered"); resp.Code != http.StatusAccepted {
			t.Fatalf("beta exclusive webhook after marker recovered status=%d body=%s", resp.Code, resp.Body.String())
		}
		alphaFail.Store(false)
		if err := svc.Refresh(t.Context(), alpha); err != nil {
			t.Fatalf("Refresh(alpha recovery) error = %v", err)
		}
	})

	t.Run("restart before paused MarkUnresolved commits still replays accepted shared delivery", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var deliveredMu sync.Mutex
		deliveredByOrg := map[string][]string{}

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						raw = `["example-org/alpha","example-org/shared"]`
					}
				case "/internal/v1/github/webhook":
					deliveryID := request.URL.Query().Get("delivery_id")
					deliveredMu.Lock()
					deliveredByOrg[organization.ID] = append(deliveredByOrg[organization.ID], deliveryID)
					deliveredMu.Unlock()
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}

		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		newSvc := func() *Service {
			return New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				DeferredStore:        store,
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
			})
		}

		svc := newSvc()
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", svc.Webhook)

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		if err := svc.Refresh(t.Context(), beta); err != nil {
			t.Fatalf("Refresh(beta) error = %v", err)
		}

		markEntered := make(chan struct{})
		abortMark := make(chan struct{})
		var enteredOnce sync.Once
		var abortOnce sync.Once
		t.Cleanup(func() { abortOnce.Do(func() { close(abortMark) }) })

		store.mu.Lock()
		store.onMarkUnresolved = func(ctx context.Context, orgID string) error {
			if orgID == "org_alpha" {
				enteredOnce.Do(func() { close(markEntered) })
				select {
				case <-abortMark:
					return errors.New("process exited before MarkUnresolved committed")
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}
		store.mu.Unlock()

		markDone := make(chan struct{})
		go func() {
			defer close(markDone)
			svc.MarkUnresolved(t.Context(), "org_alpha")
		}()

		<-markEntered

		payload := `{"repository":{"full_name":"example-org/shared"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		request.Header.Set("X-GitHub-Delivery", "shared-before-mark-commit-restart")
		request.Header.Set("X-GitHub-Event", "issues")
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("shared webhook while MarkUnresolved paused status=%d body=%s, want 202", response.Code, response.Body.String())
		}

		abortOnce.Do(func() { close(abortMark) })
		<-markDone
		store.mu.Lock()
		store.onMarkUnresolved = nil
		store.mu.Unlock()

		restarted := newSvc()
		if err := restarted.LoadUnresolved(t.Context()); err != nil {
			t.Fatalf("restarted.LoadUnresolved() error = %v", err)
		}
		restarted.PruneDeferred(t.Context())
		if err := restarted.Refresh(t.Context(), alpha); err != nil {
			t.Fatalf("restarted.Refresh(alpha) error = %v", err)
		}

		deliveredMu.Lock()
		gotAlpha := slices.Clone(deliveredByOrg["org_alpha"])
		gotBeta := slices.Clone(deliveredByOrg["org_beta"])
		deliveredMu.Unlock()
		if !slices.Equal(gotAlpha, []string{"shared-before-mark-commit-restart"}) {
			t.Fatalf("alpha deliveries after restart = %v, want [shared-before-mark-commit-restart]", gotAlpha)
		}
		if !slices.Equal(gotBeta, []string{"shared-before-mark-commit-restart"}) {
			t.Fatalf("beta deliveries = %v, want [shared-before-mark-commit-restart]", gotBeta)
		}
	})

	t.Run("paused MaxDeferredSeq during MarkUnresolved still records and replays shared delivery", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var deliveredMu sync.Mutex
		deliveredByOrg := map[string][]string{}

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
				case "/internal/v1/github/webhook":
					deliveryID := request.URL.Query().Get("delivery_id")
					deliveredMu.Lock()
					deliveredByOrg[organization.ID] = append(deliveredByOrg[organization.ID], deliveryID)
					deliveredMu.Unlock()
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}

		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		svc := New(Deps{
			Secret:               secret,
			Logger:               slog.New(slog.DiscardHandler),
			DeferredStore:        store,
			OrganizationNotFound: errors.New("organization is not registered"),
			ServiceCall:          caller.ServiceCall,
			Claims:               caller.Claims,
			SignedCall:           caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", svc.Webhook)

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		if err := svc.Refresh(t.Context(), beta); err != nil {
			t.Fatalf("Refresh(beta) error = %v", err)
		}

		maxEntered := make(chan struct{})
		releaseMax := make(chan struct{})
		var releaseOnce sync.Once
		var enteredOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseMax) }) })

		store.mu.Lock()
		store.onMaxDeferredSeq = func(ctx context.Context) error {
			enteredOnce.Do(func() { close(maxEntered) })
			select {
			case <-releaseMax:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		store.mu.Unlock()

		markDone := make(chan struct{})
		go func() {
			defer close(markDone)
			svc.MarkUnresolved(t.Context(), "org_alpha")
		}()

		<-maxEntered

		payload := `{"repository":{"full_name":"example-org/shared"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
		request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		request.Header.Set("X-GitHub-Delivery", "shared-during-max-seq")
		request.Header.Set("X-GitHub-Event", "issues")
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("shared webhook during paused MaxDeferredSeq status=%d body=%s, want 202", response.Code, response.Body.String())
		}

		releaseOnce.Do(func() { close(releaseMax) })
		<-markDone

		store.mu.Lock()
		store.onMaxDeferredSeq = nil
		store.mu.Unlock()

		if err := svc.Refresh(t.Context(), alpha); err != nil {
			t.Fatalf("Refresh(alpha) error = %v", err)
		}

		deliveredMu.Lock()
		gotAlpha := slices.Clone(deliveredByOrg["org_alpha"])
		gotBeta := slices.Clone(deliveredByOrg["org_beta"])
		deliveredMu.Unlock()
		if !slices.Equal(gotAlpha, []string{"shared-during-max-seq"}) {
			t.Fatalf("alpha deliveries = %v, want [shared-during-max-seq]", gotAlpha)
		}
		if !slices.Equal(gotBeta, []string{"shared-during-max-seq"}) {
			t.Fatalf("beta deliveries = %v, want [shared-during-max-seq]", gotBeta)
		}
	})

	t.Run("sustained dirty MarkUnresolved writes exit within initiating refresh budget and preserve unresolved state", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			refreshBudget time.Duration
			writeDelay    time.Duration
			maxElapsed    time.Duration
			wantErr       error
		}{
			{
				name:          "refresh budget shorter than deferred store timeout",
				refreshBudget: 3 * time.Second,
				writeDelay:    2 * time.Second,
				maxElapsed:    3 * time.Second,
				wantErr:       context.DeadlineExceeded,
			},
			{
				name:          "refresh budget expires on exact dirty write boundary",
				refreshBudget: 4 * time.Second,
				writeDelay:    2 * time.Second,
				maxElapsed:    4 * time.Second,
				wantErr:       context.DeadlineExceeded,
			},
			{
				name:          "refresh budget longer than deferred store timeout caps marker loop",
				refreshBudget: 15 * time.Second,
				writeDelay:    2 * time.Second,
				maxElapsed:    15 * time.Second,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					secret := []byte("example-webhook-secret")
					store := newMemoryDeferredStore()
					var deliveredMu sync.Mutex
					deliveredByOrg := map[string][]string{}
					var alphaRepoFail atomic.Bool
					alphaRepoFail.Store(tc.wantErr == nil)

					transport := func(organization tenant.Organization) (http.RoundTripper, error) {
						return roundTripper(func(request *http.Request) (*http.Response, error) {
							status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
							switch request.URL.Path {
							case "/internal/v1/github/repositories":
								if organization.ID == "org_alpha" {
									if alphaRepoFail.Load() {
										status = http.StatusServiceUnavailable
									} else {
										raw = `["example-org/alpha","example-org/shared"]`
									}
								}
							case "/internal/v1/github/webhook":
								deliveryID := request.URL.Query().Get("delivery_id")
								deliveredMu.Lock()
								deliveredByOrg[organization.ID] = append(deliveredByOrg[organization.ID], deliveryID)
								deliveredMu.Unlock()
								status, raw = http.StatusAccepted, `{"duplicate":false}`
							default:
								return nil, errors.New("unexpected tenant request")
							}
							return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
						}), nil
					}

					caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
					svc := New(Deps{
						Secret:               secret,
						Logger:               slog.New(slog.DiscardHandler),
						DeferredStore:        store,
						OrganizationNotFound: errors.New("organization is not registered"),
						ServiceCall:          caller.ServiceCall,
						Claims:               caller.Claims,
						SignedCall:           caller.SignedCall,
						ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
							return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
						},
					})
					entry := echo.New()
					entry.POST("/api/v1/webhooks/github", svc.Webhook)

					send := func(repo, deliveryID string) *httptest.ResponseRecorder {
						t.Helper()
						payload := `{"repository":{"full_name":"` + repo + `"}}`
						mac := hmac.New(sha256.New, secret)
						_, _ = mac.Write([]byte(payload))
						request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
						request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
						request.Header.Set("X-GitHub-Delivery", deliveryID)
						request.Header.Set("X-GitHub-Event", "issues")
						response := httptest.NewRecorder()
						entry.ServeHTTP(response, request)
						return response
					}

					alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
					beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
					if err := svc.Refresh(t.Context(), beta); err != nil {
						t.Fatalf("Refresh(beta) error = %v", err)
					}

					var dirtyWG sync.WaitGroup
					var markCalls atomic.Int32
					const maxGuardCalls = 12
					store.mu.Lock()
					store.onMarkUnresolved = func(ctx context.Context, orgID string) error {
						if orgID != "org_alpha" {
							return nil
						}
						callNum := markCalls.Add(1)
						if callNum <= maxGuardCalls {
							dirtyReady := make(chan struct{})
							dirtyWG.Add(1)
							go func() {
								defer dirtyWG.Done()
								close(dirtyReady)
								svc.MarkUnresolved(t.Context(), "org_alpha")
							}()
							<-dirtyReady
							synctest.Wait()
						}
						timer := time.NewTimer(tc.writeDelay)
						defer timer.Stop()
						select {
						case <-timer.C:
							if callNum > maxGuardCalls {
								return errors.New("guard cap reached")
							}
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					store.mu.Unlock()

					start := time.Now()
					refreshCtx, cancelRefresh := context.WithTimeout(t.Context(), tc.refreshBudget)
					defer cancelRefresh()
					err := svc.RefreshUncertain(refreshCtx, alpha)
					elapsed := time.Since(start)

					store.mu.Lock()
					store.onMarkUnresolved = nil
					store.mu.Unlock()
					dirtyWG.Wait()

					if tc.wantErr != nil {
						if !errors.Is(err, tc.wantErr) {
							t.Fatalf("RefreshUncertain(alpha) error = %v, want %v", err, tc.wantErr)
						}
					} else if err == nil {
						t.Fatalf("RefreshUncertain(alpha) error = nil, want non-nil failure")
					}
					if elapsed > tc.maxElapsed {
						t.Fatalf("elapsed = %v, want <= %v (mark calls = %d)", elapsed, tc.maxElapsed, markCalls.Load())
					}

					svc.githubRoutes.mu.Lock()
					unresolved := svc.githubRoutes.unresolved[alpha.ID]
					unavailable := svc.githubRoutes.unavailable[alpha.ID]
					_, failed := svc.githubRoutes.unresolvedFailed[alpha.ID]
					pending := svc.githubRoutes.unresolvedPending[alpha.ID]
					dirty := svc.githubRoutes.unresolvedDirty[alpha.ID]
					svc.githubRoutes.mu.Unlock()
					if !unresolved || !unavailable || !failed {
						t.Fatalf("alpha unresolved state = (unresolved=%v, unavailable=%v, failed=%v), want all true", unresolved, unavailable, failed)
					}
					if pending != nil || dirty {
						t.Fatalf("alpha pending/dirty = (%v, %v), want (nil, false)", pending, dirty)
					}

					if resp := send("example-org/beta", "beta-after-budget"); resp.Code != http.StatusAccepted {
						t.Fatalf("healthy beta exclusive webhook status = %d body = %s, want 202", resp.Code, resp.Body.String())
					}
					if resp := send("example-org/shared", "shared-after-budget"); resp.Code != http.StatusAccepted {
						t.Fatalf("shared webhook status = %d body = %s, want 202", resp.Code, resp.Body.String())
					}

					alphaRepoFail.Store(false)
					if err := svc.Refresh(t.Context(), alpha); err != nil {
						t.Fatalf("recovery Refresh(alpha) error = %v", err)
					}

					deliveredMu.Lock()
					gotAlpha := slices.Clone(deliveredByOrg["org_alpha"])
					gotBeta := slices.Clone(deliveredByOrg["org_beta"])
					deliveredMu.Unlock()
					if !slices.Equal(gotAlpha, []string{"shared-after-budget"}) {
						t.Fatalf("alpha deliveries = %v, want [shared-after-budget]", gotAlpha)
					}
					if !slices.Equal(gotBeta, []string{"beta-after-budget", "shared-after-budget"}) {
						t.Fatalf("beta deliveries = %v, want [beta-after-budget shared-after-budget]", gotBeta)
					}
				})
			})
		}
	})

	t.Run("overlapping recoveries both wait for blocked RecordDeferred before completing", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var deliveredMu sync.Mutex
		deliveredByOrg := map[string][]string{}
		alphaFetched := make(chan struct{})
		gammaFetched := make(chan struct{})

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					switch organization.ID {
					case "org_alpha":
						select {
						case <-alphaFetched:
						default:
							close(alphaFetched)
						}
					case "org_gamma":
						select {
						case <-gammaFetched:
						default:
							close(gammaFetched)
						}
					}
				case "/internal/v1/github/webhook":
					deliveryID := request.URL.Query().Get("delivery_id")
					deliveredMu.Lock()
					deliveredByOrg[organization.ID] = append(deliveredByOrg[organization.ID], deliveryID)
					deliveredMu.Unlock()
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				default:
					return nil, errors.New("unexpected tenant request")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}

		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		svc := New(Deps{
			Secret:               secret,
			Logger:               slog.New(slog.DiscardHandler),
			DeferredStore:        store,
			OrganizationNotFound: errors.New("organization is not registered"),
			ServiceCall:          caller.ServiceCall,
			Claims:               caller.Claims,
			SignedCall:           caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", svc.Webhook)

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		gamma := tenant.Organization{ID: "org_gamma", State: "ready", Generation: 1}
		if err := svc.Refresh(t.Context(), beta); err != nil {
			t.Fatalf("Refresh(beta) error = %v", err)
		}
		svc.MarkUnresolved(t.Context(), "org_alpha")
		svc.MarkUnresolved(t.Context(), "org_gamma")

		recordEntered := make(chan struct{})
		releaseRecord := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRecord) }) })

		store.mu.Lock()
		store.onRecordDeferred = func(ctx context.Context, _ DeferredDelivery) error {
			close(recordEntered)
			select {
			case <-releaseRecord:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		store.mu.Unlock()

		webhookCode := make(chan int, 1)
		go func() {
			payload := `{"repository":{"full_name":"example-org/shared"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", "shared-overlap-1")
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			webhookCode <- response.Code
		}()

		<-recordEntered

		alphaDone := make(chan error, 1)
		gammaDone := make(chan error, 1)
		go func() { alphaDone <- svc.Refresh(t.Context(), alpha) }()
		<-alphaFetched
		go func() { gammaDone <- svc.Refresh(t.Context(), gamma) }()
		<-gammaFetched

		select {
		case err := <-alphaDone:
			t.Fatalf("alpha finished before blocked RecordDeferred committed: err=%v", err)
		case err := <-gammaDone:
			t.Fatalf("gamma finished before blocked RecordDeferred committed: err=%v", err)
		default:
		}

		releaseOnce.Do(func() { close(releaseRecord) })
		if code := <-webhookCode; code != http.StatusAccepted {
			t.Fatalf("shared webhook status=%d, want 202", code)
		}
		if err := <-alphaDone; err != nil {
			t.Fatalf("Refresh(alpha) error = %v", err)
		}
		if err := <-gammaDone; err != nil {
			t.Fatalf("Refresh(gamma) error = %v", err)
		}

		deliveredMu.Lock()
		gotAlpha := slices.Clone(deliveredByOrg["org_alpha"])
		gotBeta := slices.Clone(deliveredByOrg["org_beta"])
		gotGamma := slices.Clone(deliveredByOrg["org_gamma"])
		deliveredMu.Unlock()
		for orgID, got := range map[string][]string{"org_alpha": gotAlpha, "org_beta": gotBeta, "org_gamma": gotGamma} {
			if !slices.Equal(got, []string{"shared-overlap-1"}) {
				t.Fatalf("%s deliveries = %v, want [shared-overlap-1]", orgID, got)
			}
		}
	})

	t.Run("ForgetOrganization and deferred pruning preserve unresolved replay past retention period", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		var deliveredMu sync.Mutex
		deliveredByOrg := map[string][]string{}

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta"]`
				if request.URL.Path == "/internal/v1/github/webhook" {
					deliveryID := request.URL.Query().Get("delivery_id")
					deliveredMu.Lock()
					deliveredByOrg[organization.ID] = append(deliveredByOrg[organization.ID], deliveryID)
					deliveredMu.Unlock()
					status, raw = http.StatusAccepted, `{"duplicate":false}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
			}), nil
		}
		caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
		svc := New(Deps{
			Secret:               secret,
			Logger:               slog.New(slog.DiscardHandler),
			Now:                  func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now },
			DeferredStore:        store,
			OrganizationNotFound: errors.New("organization is not registered"),
			ServiceCall:          caller.ServiceCall,
			Claims:               caller.Claims,
			SignedCall:           caller.SignedCall,
			ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
				return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
			},
		})
		entry := echo.New()
		entry.POST("/api/v1/webhooks/github", svc.Webhook)

		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		if err := svc.Refresh(t.Context(), beta); err != nil {
			t.Fatalf("Refresh(beta) error = %v", err)
		}
		svc.MarkUnresolved(t.Context(), alpha.ID)
		svc.MarkUnresolved(t.Context(), "org_deleted")

		send := func(deliveryID string) int {
			payload := `{"repository":{"full_name":"example-org/beta"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", deliveryID)
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, request)
			return response.Code
		}

		if code := send("beta-old"); code != http.StatusAccepted {
			t.Fatalf("send(beta-old) status=%d, want 202", code)
		}
		clockMu.Lock()
		now = now.Add(25 * time.Hour)
		clockMu.Unlock()
		if code := send("beta-recent"); code != http.StatusAccepted {
			t.Fatalf("send(beta-recent) status=%d, want 202", code)
		}

		svc.PruneDeferred(t.Context())
		if unresolvedCount, deferredCount := store.counts(); unresolvedCount != 2 || deferredCount != 2 {
			t.Fatalf("after prune while unresolved: unresolved=%d deferred=%d, want 2, 2", unresolvedCount, deferredCount)
		}

		if err := svc.Refresh(t.Context(), alpha); err != nil {
			t.Fatalf("Refresh(alpha after 2h) error = %v", err)
		}
		deliveredMu.Lock()
		gotAlpha := slices.Clone(deliveredByOrg[alpha.ID])
		deliveredMu.Unlock()
		if !slices.Equal(gotAlpha, []string{"beta-old", "beta-recent"}) {
			t.Fatalf("alpha deliveries after 2h outage = %v, want [beta-old beta-recent]", gotAlpha)
		}

		svc.ForgetOrganization(t.Context(), "org_deleted")
		if unresolvedCount, deferredCount := store.counts(); unresolvedCount != 0 || deferredCount != 0 {
			t.Fatalf("after recovery and ForgetOrganization: unresolved=%d deferred=%d, want 0, 0", unresolvedCount, deferredCount)
		}
	})

	t.Run("startup discovery unblocks healthy tenant while unresolved replay is paused", func(t *testing.T) {
		secret := []byte("example-webhook-secret")
		store := newMemoryDeferredStore()
		var deliveredMu sync.Mutex
		alphaDelivered := make([]string, 0)
		betaDelivered := make([]string, 0)
		var alphaHealthy atomic.Bool
		var pauseAlphaReplay atomic.Bool
		alphaReplayStarted := make(chan struct{}, 1)
		releaseAlphaReplay := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseAlphaReplay) }) }
		t.Cleanup(release)

		transport := func(organization tenant.Organization) (http.RoundTripper, error) {
			return roundTripper(func(request *http.Request) (*http.Response, error) {
				status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
				switch request.URL.Path {
				case "/internal/v1/github/repositories":
					if organization.ID == "org_alpha" {
						if !alphaHealthy.Load() {
							status = http.StatusServiceUnavailable
						} else {
							raw = `["example-org/alpha","example-org/shared"]`
						}
					}
				case "/internal/v1/github/webhook":
					deliveryID := request.URL.Query().Get("delivery_id")
					if organization.ID == "org_alpha" && pauseAlphaReplay.Load() {
						select {
						case alphaReplayStarted <- struct{}{}:
						default:
						}
						select {
						case <-releaseAlphaReplay:
						case <-request.Context().Done():
							return nil, request.Context().Err()
						}
					}
					status, raw = http.StatusAccepted, `{"duplicate":false}`
					deliveredMu.Lock()
					if organization.ID == "org_alpha" {
						alphaDelivered = append(alphaDelivered, deliveryID)
					} else {
						betaDelivered = append(betaDelivered, deliveryID)
					}
					deliveredMu.Unlock()
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(raw)),
				}, nil
			}), nil
		}

		newService := func() (*Service, *echo.Echo) {
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			svc := New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				DeferredStore:        store,
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
			})
			e := echo.New()
			e.POST("/api/v1/webhooks/github", svc.Webhook)
			return svc, e
		}

		send := func(e *echo.Echo, repo, deliveryID string) *httptest.ResponseRecorder {
			t.Helper()
			payload := `{"repository":{"full_name":"` + repo + `"}}`
			mac := hmac.New(sha256.New, secret)
			_, _ = mac.Write([]byte(payload))
			request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", strings.NewReader(payload)).WithContext(t.Context())
			request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			request.Header.Set("X-GitHub-Delivery", deliveryID)
			request.Header.Set("X-GitHub-Event", "issues")
			response := httptest.NewRecorder()
			e.ServeHTTP(response, request)
			return response
		}

		alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
		beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}

		svc1, entry1 := newService()
		svc1.BeginDiscovery()
		_ = svc1.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
		svc1.FinishDiscovery()
		if resp := send(entry1, "example-org/shared", "shared-backlog-1"); resp.Code != http.StatusAccepted {
			t.Fatalf("shared webhook before restart status=%d body=%s", resp.Code, resp.Body.String())
		}

		alphaHealthy.Store(true)
		pauseAlphaReplay.Store(true)
		svc2, entry2 := newService()
		if err := svc2.LoadUnresolved(t.Context()); err != nil {
			t.Fatalf("LoadUnresolved() error = %v", err)
		}
		svc2.BeginDiscovery()
		pendingReplay := svc2.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
		svc2.FinishDiscovery()
		if len(pendingReplay) != 1 || pendingReplay[0].ID != alpha.ID {
			t.Fatalf("pendingReplay = %v, want [%s]", pendingReplay, alpha.ID)
		}

		recoverDone := make(chan struct{})
		go func() {
			defer close(recoverDone)
			svc2.RecoverDeferred(t.Context(), pendingReplay)
		}()
		<-alphaReplayStarted

		// While Alpha's replay is paused, Beta's exclusive webhook must be accepted and delivered.
		if resp := send(entry2, "example-org/beta", "beta-during-alpha-replay"); resp.Code != http.StatusAccepted {
			t.Fatalf("beta exclusive webhook during alpha replay status=%d, want 202 body=%s", resp.Code, resp.Body.String())
		}
		deliveredMu.Lock()
		gotBetaDuring := slices.Clone(betaDelivered)
		gotAlphaDuring := slices.Clone(alphaDelivered)
		deliveredMu.Unlock()
		if !slices.Equal(gotBetaDuring, []string{"shared-backlog-1", "beta-during-alpha-replay"}) {
			t.Fatalf("beta deliveries while alpha replay paused = %v, want [shared-backlog-1 beta-during-alpha-replay]", gotBetaDuring)
		}
		if len(gotAlphaDuring) != 0 {
			t.Fatalf("alpha deliveries while replay paused = %v, want none", gotAlphaDuring)
		}

		// Alpha's affected and shared repositories must remain retryable (503) while Alpha's replay is incomplete.
		if resp := send(entry2, "example-org/alpha", "alpha-during-replay"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("alpha webhook during replay status=%d, want 503", resp.Code)
		}
		if resp := send(entry2, "example-org/shared", "shared-during-replay"); resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("shared webhook during replay status=%d, want 503", resp.Code)
		}

		pauseAlphaReplay.Store(false)
		release()
		<-recoverDone

		deliveredMu.Lock()
		gotAlphaAfter := slices.Clone(alphaDelivered)
		deliveredMu.Unlock()
		if !slices.Equal(gotAlphaAfter, []string{"shared-backlog-1"}) {
			t.Fatalf("alpha deliveries after replay = %v, want [shared-backlog-1]", gotAlphaAfter)
		}
		if resp := send(entry2, "example-org/alpha", "alpha-after-replay"); resp.Code != http.StatusAccepted {
			t.Fatalf("alpha webhook after replay status=%d, want 202 body=%s", resp.Code, resp.Body.String())
		}
	})

}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestGitHubWebhookBodyReadDeadline(t *testing.T) {
	t.Parallel()
	secret := []byte("example-webhook-secret")
	service := New(Deps{
		Secret:          secret,
		Logger:          slog.New(slog.DiscardHandler),
		BodyReadTimeout: 50 * time.Millisecond,
	})
	entry := echo.New()
	entry.POST("/api/v1/webhooks/github", service.Webhook)
	server := httptest.NewServer(entry)
	defer server.Close()

	for _, test := range []struct {
		name       string
		rawRequest string
	}{
		{
			name: "stalled content-length body",
			rawRequest: "POST /api/v1/webhooks/github HTTP/1.1\r\n" +
				"Host: example.test\r\n" +
				"Content-Type: application/json\r\n" +
				"Content-Length: 1024\r\n" +
				"\r\n" +
				`{"partial":`,
		},
		{
			name: "stalled chunked body",
			rawRequest: "POST /api/v1/webhooks/github HTTP/1.1\r\n" +
				"Host: example.test\r\n" +
				"Content-Type: application/json\r\n" +
				"Transfer-Encoding: chunked\r\n" +
				"\r\n" +
				"2\r\n{\"\r\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 2*time.Second)
			if err != nil {
				t.Fatalf("dial test server: %v", err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("set client deadline: %v", err)
			}
			if _, err := io.WriteString(conn, test.rawRequest); err != nil {
				t.Fatalf("write partial request: %v", err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
			if err != nil {
				t.Fatalf("read timeout response: %v", err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if response.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status = %d, want %d: %s", response.StatusCode, http.StatusRequestTimeout, body)
			}
			if !strings.Contains(string(body), `"code":"request_timeout"`) {
				t.Fatalf("body = %s, want request_timeout code", body)
			}
		})
	}

	t.Run("normal signed webhook delivery succeeds", func(t *testing.T) {
		payload := `{"repository":{"full_name":"example-org/example-project"}}`
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(payload))
		signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

		client := &http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()

		for range 2 {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/webhooks/github", strings.NewReader(payload))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Hub-Signature-256", signature)
			req.Header.Set("X-GitHub-Delivery", "del-normal-1")
			req.Header.Set("X-GitHub-Event", "issues")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("send normal webhook: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read webhook response: %v", err)
			}
			if resp.StatusCode != http.StatusAccepted {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, http.StatusAccepted, body)
			}
		}
	})
}
