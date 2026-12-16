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
		for _, limitCase := range []struct {
			name        string
			padBytes    int
			sharedCount int
			betaCount   int
		}{
			{name: "count limit", sharedCount: 32, betaCount: maxDeferredDeliveries - 32},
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
				remainingHeap := len(service.githubRoutes.unresolvedHeap)
				remainingDeferred := len(service.githubRoutes.deferred)
				remainingBytes := service.githubRoutes.deferredBytes
				service.githubRoutes.mu.Unlock()
				if remainingUnresolved != 0 || remainingHeap != 0 || remainingDeferred != 0 || remainingBytes != 0 {
					t.Fatalf("unresolved/deferred state not cleared after recovery: unresolved=%d heap=%d deferred=%d bytes=%d", remainingUnresolved, remainingHeap, remainingDeferred, remainingBytes)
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

	t.Run("deferred buffer overflow isolates healthy tenant and recovers shared repository deliveries on recovery", func(t *testing.T) {
		for _, limitCase := range []struct {
			name      string
			padBytes  int
			fillCount int
		}{
			{name: "count limit", fillCount: maxDeferredDeliveries},
			{name: "byte limit", padBytes: 1500 << 10, fillCount: 2},
		} {
			t.Run(limitCase.name, func(t *testing.T) {
				secret := []byte("example-webhook-secret")
				var alphaRecover atomic.Bool
				var failOverflowReplay atomic.Bool
				var clockMu sync.Mutex
				currentTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
				nextTime := func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					currentTime = currentTime.Add(time.Second)
					return currentTime
				}

				var deliveredMu sync.Mutex
				alphaDelivered := make(map[string]int)
				betaDelivered := make(map[string]int)
				transport := func(organization tenant.Organization) (http.RoundTripper, error) {
					return roundTripper(func(request *http.Request) (*http.Response, error) {
						status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
						switch request.URL.Path {
						case "/internal/v1/github/repositories":
							if organization.ID == "org_alpha" {
								if !alphaRecover.Load() {
									status, raw = http.StatusServiceUnavailable, ""
								} else {
									raw = `["example-org/alpha","example-org/shared"]`
								}
							}
						case "/internal/v1/github/webhook":
							deliveryID := request.URL.Query().Get("delivery_id")
							deliveredMu.Lock()
							var dup bool
							switch organization.ID {
							case "org_alpha":
								dup = alphaDelivered[deliveryID] > 0
								alphaDelivered[deliveryID]++
							case "org_beta":
								dup = betaDelivered[deliveryID] > 0
								betaDelivered[deliveryID]++
							default:
								t.Errorf("unexpected webhook target=%s", organization.ID)
							}
							deliveredMu.Unlock()
							status = http.StatusAccepted
							if dup {
								raw = `{"duplicate":true}`
							} else {
								raw = `{"duplicate":false}`
							}
						default:
							return nil, errors.New("unexpected tenant request")
						}
						return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
					}), nil
				}
				type recordedDelivery struct {
					repo       string
					deliveryID string
					payload    string
					receivedAt time.Time
				}
				var logMu sync.Mutex
				var deliveryLog []recordedDelivery
				var overflowCalls atomic.Int64
				var entry *echo.Echo
				sendRaw := func(deliveryID, payload string) *httptest.ResponseRecorder {
					t.Helper()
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

				caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
				service := New(Deps{
					Secret:               secret,
					Logger:               slog.New(slog.DiscardHandler),
					Now:                  nextTime,
					OrganizationNotFound: errors.New("organization is not registered"),
					ServiceCall:          caller.ServiceCall,
					Claims:               caller.Claims,
					SignedCall:           caller.SignedCall,
					ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
						return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
					},
					ReplayOverflow: func(_ context.Context, _ tenant.Organization, req OverflowReplayRequest) error {
						overflowCalls.Add(1)
						if failOverflowReplay.Load() {
							return errors.New("simulated GitHub redelivery outage")
						}
						guidSet := make(map[string]struct{}, len(req.DeliveryGUIDs))
						for _, guid := range req.DeliveryGUIDs {
							if !strings.HasPrefix(guid, "shared-") {
								return fmt.Errorf("unexpected non-shared overflow GUID %q", guid)
							}
							guidSet[guid] = struct{}{}
						}
						logMu.Lock()
						snapshot := slices.Clone(deliveryLog)
						logMu.Unlock()
						for _, item := range snapshot {
							if !req.FullWindow {
								if _, ok := guidSet[item.deliveryID]; !ok {
									continue
								}
							}
							if item.receivedAt.Before(req.Since) || !item.receivedAt.Before(req.Before) {
								continue
							}
							if response := sendRaw(item.deliveryID, item.payload); response.Code != http.StatusAccepted {
								return fmt.Errorf("redelivery %s returned %d", item.deliveryID, response.Code)
							}
						}
						return nil
					},
				})
				entry = echo.New()
				entry.POST("/api/v1/webhooks/github", service.Webhook)

				alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
				beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
				pad := strings.Repeat("x", limitCase.padBytes)
				webhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
					t.Helper()
					payload := `{"repository":{"full_name":"` + repo + `"},"pad":"` + pad + `"}`
					clockMu.Lock()
					ts := currentTime.Add(time.Second)
					clockMu.Unlock()
					response := sendRaw(deliveryID, payload)
					if response.Code == http.StatusAccepted {
						logMu.Lock()
						deliveryLog = append(deliveryLog, recordedDelivery{repo: repo, deliveryID: deliveryID, payload: payload, receivedAt: ts})
						logMu.Unlock()
					}
					return response
				}

				service.BeginDiscovery()
				service.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
				service.FinishDiscovery()

				wantShared := []string{"shared-early-00"}
				if response := webhook("example-org/shared", "shared-early-00"); response.Code != http.StatusAccepted {
					t.Fatalf("early shared delivery status=%d body=%s", response.Code, response.Body.String())
				}
				for i := range limitCase.fillCount {
					if response := webhook("example-org/beta", fmt.Sprintf("beta-fill-%02d", i)); response.Code != http.StatusAccepted {
						t.Fatalf("fill beta delivery %d status=%d body=%s", i, response.Code, response.Body.String())
					}
				}
				for i := range 3 {
					if response := webhook("example-org/beta", fmt.Sprintf("beta-beyond-%02d", i)); response.Code != http.StatusAccepted {
						t.Fatalf("healthy beta delivery beyond buffer limit %d status=%d, want 202 body=%s", i, response.Code, response.Body.String())
					}
				}
				wantShared = append(wantShared, "shared-late-00")
				if response := webhook("example-org/shared", "shared-late-00"); response.Code != http.StatusAccepted {
					t.Fatalf("late shared delivery status=%d body=%s", response.Code, response.Body.String())
				}

				service.githubRoutes.mu.Lock()
				_, alphaStillUnresolved := service.githubRoutes.unresolved[alpha.ID]
				alphaStillUnavailable := service.githubRoutes.unavailable[alpha.ID]
				deferredLen := len(service.githubRoutes.deferred)
				deferredBytes := service.githubRoutes.deferredBytes
				evictedSeq := service.githubRoutes.evictedThroughSeq
				service.githubRoutes.mu.Unlock()
				if !alphaStillUnresolved || !alphaStillUnavailable || deferredLen > maxDeferredDeliveries || deferredBytes > maxDeferredBytes || evictedSeq == 0 {
					t.Fatalf("unexpected overflow state: unresolved=%t unavailable=%t deferred=%d bytes=%d evictedSeq=%d", alphaStillUnresolved, alphaStillUnavailable, deferredLen, deferredBytes, evictedSeq)
				}

				if response := webhook("example-org/alpha", "alpha-unmapped"); response.Code != http.StatusServiceUnavailable {
					t.Fatalf("unmapped alpha repo during overflow status=%d, want 503 body=%s", response.Code, response.Body.String())
				}

				alphaRecover.Store(true)
				failOverflowReplay.Store(true)
				if err := service.Refresh(t.Context(), alpha); err == nil {
					t.Fatal("expected Refresh to fail when ReplayOverflow fails")
				}
				service.githubRoutes.mu.Lock()
				_, alphaRemainsUnresolved := service.githubRoutes.unresolved[alpha.ID]
				alphaRemainsUnavailable := service.githubRoutes.unavailable[alpha.ID]
				service.githubRoutes.mu.Unlock()
				if !alphaRemainsUnresolved || !alphaRemainsUnavailable {
					t.Fatalf("alpha should remain unresolved/unavailable after failed overflow replay: unresolved=%t unavailable=%t", alphaRemainsUnresolved, alphaRemainsUnavailable)
				}

				failOverflowReplay.Store(false)
				if err := service.Refresh(t.Context(), alpha); err != nil {
					t.Fatalf("alpha recovery refresh failed: %v", err)
				}
				if overflowCalls.Load() != 2 {
					t.Fatalf("ReplayOverflow calls = %d, want 2", overflowCalls.Load())
				}

				deliveredMu.Lock()
				for _, id := range wantShared {
					if alphaDelivered[id] == 0 {
						deliveredMu.Unlock()
						t.Fatalf("alpha missed shared delivery %s after overflow recovery (got %v)", id, alphaDelivered)
					}
				}
				if betaDelivered["beta-beyond-00"] != 1 || betaDelivered["beta-beyond-01"] != 1 || betaDelivered["beta-beyond-02"] != 1 || betaDelivered["beta-fill-00"] != 1 {
					deliveredMu.Unlock()
					t.Fatalf("beta exclusive deliveries should be delivered once without overflow redelivery: %v", betaDelivered)
				}
				deliveredMu.Unlock()

				service.githubRoutes.mu.Lock()
				remainingUnresolved := len(service.githubRoutes.unresolved)
				remainingDeferred := len(service.githubRoutes.deferred)
				remainingBytes := service.githubRoutes.deferredBytes
				service.githubRoutes.mu.Unlock()
				if remainingUnresolved != 0 || remainingDeferred != 0 || remainingBytes != 0 {
					t.Fatalf("expected unresolved/deferred cleared after recovery: unresolved=%d deferred=%d bytes=%d", remainingUnresolved, remainingDeferred, remainingBytes)
				}

				if response := webhook("example-org/alpha", "alpha-recovered"); response.Code != http.StatusAccepted {
					t.Fatalf("alpha delivery after recovery status=%d body=%s", response.Code, response.Body.String())
				}
			})
		}

		t.Run("overflow eviction is O(1) and preserves all unresolved tenants without heap scan", func(t *testing.T) {
			var routes githubRoutes
			base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			const unresolvedCount = 1000
			for i := range unresolvedCount {
				routes.markUnresolvedLocked(fmt.Sprintf("org_%04d", i))
			}
			for i := range maxDeferredDeliveries + 5 {
				routes.recordDeferredLocked(fmt.Sprintf("beta-%03d", i), "example-org/beta", "/p", []byte("payload"), []string{"org_beta"}, base.Add(time.Duration(i+1)*time.Second))
			}
			if len(routes.unresolved) != unresolvedCount || len(routes.unresolvedHeap) != unresolvedCount {
				t.Fatalf("overflow evicted unresolved tenants: unresolved=%d heap=%d want=%d", len(routes.unresolved), len(routes.unresolvedHeap), unresolvedCount)
			}
			if len(routes.deferred) != maxDeferredDeliveries {
				t.Fatalf("deferred len = %d, want %d", len(routes.deferred), maxDeferredDeliveries)
			}
			if routes.evictedThroughSeq != 5 {
				t.Fatalf("evictedThroughSeq = %d, want 5", routes.evictedThroughSeq)
			}
			routes.markUnresolvedLocked("org_newer")
			if routes.unresolved["org_newer"].sinceDeliverySeq < routes.evictedThroughSeq {
				t.Fatalf("newer unresolved org should not be marked overflowed by prior evictions: since=%d evicted=%d", routes.unresolved["org_newer"].sinceDeliverySeq, routes.evictedThroughSeq)
			}
		})

		t.Run("overflow replay scopes to missed tenant repos and does not repeat across concurrent MarkUnresolved", func(t *testing.T) {
			secret := []byte("example-webhook-secret")
			var clockMu sync.Mutex
			currentTime := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
			nextTime := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				currentTime = currentTime.Add(time.Second)
				return currentTime
			}

			var alphaRepos atomic.Value
			alphaRepos.Store(`["example-org/alpha"]`)
			transport := func(organization tenant.Organization) (http.RoundTripper, error) {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
					switch request.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_alpha" {
							raw = alphaRepos.Load().(string)
						}
					case "/internal/v1/github/webhook":
						status, raw = http.StatusAccepted, `{"duplicate":false}`
					default:
						return nil, errors.New("unexpected tenant request")
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
				}), nil
			}

			var overflowMu sync.Mutex
			var overflowBatches [][]string
			var markDuringReplay atomic.Bool
			var service *Service
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			service = New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				Now:                  nextTime,
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
				ReplayOverflow: func(_ context.Context, _ tenant.Organization, req OverflowReplayRequest) error {
					overflowMu.Lock()
					overflowBatches = append(overflowBatches, slices.Clone(req.DeliveryGUIDs))
					overflowMu.Unlock()
					if markDuringReplay.Swap(false) {
						service.MarkUnresolved("org_alpha")
					}
					return nil
				},
			})
			entry := echo.New()
			entry.POST("/api/v1/webhooks/github", service.Webhook)

			alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
			beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatal(err)
			}
			if err := service.Refresh(t.Context(), beta); err != nil {
				t.Fatal(err)
			}

			webhook := func(repo, deliveryID string) {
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
				if response.Code != http.StatusAccepted {
					t.Fatalf("webhook %s (%s) status=%d body=%s", deliveryID, repo, response.Code, response.Body.String())
				}
			}

			service.MarkUnresolved(alpha.ID)
			webhook("example-org/alpha", "alpha-already-delivered")
			for i := range maxDeferredDeliveries + 4 {
				webhook("example-org/beta", fmt.Sprintf("beta-only-%02d", i))
			}
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatalf("refresh with no missed shared deliveries failed: %v", err)
			}
			overflowMu.Lock()
			gotZero := len(overflowBatches)
			overflowMu.Unlock()
			if gotZero != 0 {
				t.Fatalf("ReplayOverflow called %d times when only other-tenant or already-delivered webhooks were evicted, want 0", gotZero)
			}

			service.MarkUnresolved(alpha.ID)
			webhook("example-org/shared", "shared-missed-01")
			for i := range maxDeferredDeliveries + 4 {
				webhook("example-org/beta", fmt.Sprintf("beta-evict-%02d", i))
			}
			alphaRepos.Store(`["example-org/alpha","example-org/shared"]`)
			markDuringReplay.Store(true)
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatalf("first refresh failed: %v", err)
			}
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatalf("second refresh failed: %v", err)
			}
			overflowMu.Lock()
			batches := slices.Clone(overflowBatches)
			overflowMu.Unlock()
			if len(batches) != 1 || !slices.Equal(batches[0], []string{"shared-missed-01"}) {
				t.Fatalf("ReplayOverflow batches = %v, want [[shared-missed-01]]", batches)
			}
		})

		t.Run("exceeding deferred and evicted buffers recovers dropped window while preserving healthy exclusive delivery", func(t *testing.T) {
			secret := []byte("example-webhook-secret")
			var alphaRecover atomic.Bool
			var clockMu sync.Mutex
			currentTime := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
			nextTime := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				currentTime = currentTime.Add(time.Second)
				return currentTime
			}
			var deliveredMu sync.Mutex
			alphaDelivered := make(map[string]int)
			betaDelivered := make(map[string]int)
			type recordedDelivery struct {
				deliveryID string
				payload    string
				receivedAt time.Time
			}
			var logMu sync.Mutex
			var deliveryLog []recordedDelivery

			transport := func(organization tenant.Organization) (http.RoundTripper, error) {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
					switch request.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_alpha" {
							if !alphaRecover.Load() {
								status, raw = http.StatusBadGateway, `{"code":"unavailable"}`
							} else {
								raw = `["example-org/alpha","example-org/shared"]`
							}
						}
					case "/internal/v1/github/webhook":
						deliveryID := request.URL.Query().Get("delivery_id")
						deliveredMu.Lock()
						switch organization.ID {
						case "org_alpha":
							alphaDelivered[deliveryID]++
						case "org_beta":
							betaDelivered[deliveryID]++
						}
						deliveredMu.Unlock()
						status, raw = http.StatusAccepted, `{"duplicate":false}`
					default:
						return nil, errors.New("unexpected tenant request")
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
				}), nil
			}

			var entry *echo.Echo
			sendRaw := func(deliveryID, payload string) *httptest.ResponseRecorder {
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

			var replayMu sync.Mutex
			var replayRequests []OverflowReplayRequest
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			service := New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				Now:                  nextTime,
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
				ReplayOverflow: func(_ context.Context, _ tenant.Organization, req OverflowReplayRequest) error {
					replayMu.Lock()
					replayRequests = append(replayRequests, OverflowReplayRequest{
						Since:         req.Since,
						Before:        req.Before,
						DeliveryGUIDs: slices.Clone(req.DeliveryGUIDs),
						FullWindow:    req.FullWindow,
					})
					replayMu.Unlock()
					guidSet := make(map[string]struct{}, len(req.DeliveryGUIDs))
					for _, guid := range req.DeliveryGUIDs {
						guidSet[guid] = struct{}{}
					}
					logMu.Lock()
					snapshot := slices.Clone(deliveryLog)
					logMu.Unlock()
					for _, item := range snapshot {
						if !req.FullWindow {
							if _, ok := guidSet[item.deliveryID]; !ok {
								continue
							}
						}
						if item.receivedAt.Before(req.Since) || !item.receivedAt.Before(req.Before) {
							continue
						}
						if response := sendRaw(item.deliveryID, item.payload); response.Code != http.StatusAccepted {
							return fmt.Errorf("redelivery %s returned %d", item.deliveryID, response.Code)
						}
					}
					return nil
				},
			})
			entry = echo.New()
			entry.POST("/api/v1/webhooks/github", service.Webhook)

			alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
			beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
			service.BeginDiscovery()
			service.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
			service.FinishDiscovery()

			webhook := func(repo, deliveryID string) *httptest.ResponseRecorder {
				t.Helper()
				payload := `{"repository":{"full_name":"` + repo + `"}}`
				clockMu.Lock()
				ts := currentTime.Add(time.Second)
				clockMu.Unlock()
				response := sendRaw(deliveryID, payload)
				if response.Code == http.StatusAccepted {
					logMu.Lock()
					deliveryLog = append(deliveryLog, recordedDelivery{deliveryID: deliveryID, payload: payload, receivedAt: ts})
					logMu.Unlock()
				}
				return response
			}

			const totalShared = maxDeferredDeliveries + maxEvictedDeliveries + 1
			for i := range totalShared {
				id := fmt.Sprintf("shared-%04d", i)
				if response := webhook("example-org/shared", id); response.Code != http.StatusAccepted {
					t.Fatalf("shared delivery %d status=%d, want 202 body=%s", i, response.Code, response.Body.String())
				}
			}
			if response := webhook("example-org/beta", "beta-exclusive-after-overflow"); response.Code != http.StatusAccepted {
				t.Fatalf("healthy beta exclusive delivery status=%d, want 202 body=%s", response.Code, response.Body.String())
			}

			service.githubRoutes.mu.Lock()
			droppedThrough := service.githubRoutes.droppedThroughSeq
			evictedLen := len(service.githubRoutes.evicted)
			deferredLen := len(service.githubRoutes.deferred)
			service.githubRoutes.mu.Unlock()
			if droppedThrough == 0 || evictedLen != maxEvictedDeliveries || deferredLen != maxDeferredDeliveries {
				t.Fatalf("unexpected overflow bounds: droppedThrough=%d evicted=%d deferred=%d", droppedThrough, evictedLen, deferredLen)
			}

			alphaRecover.Store(true)
			if err := service.Refresh(t.Context(), alpha); err != nil {
				t.Fatalf("alpha recovery refresh failed: %v", err)
			}

			replayMu.Lock()
			reqs := slices.Clone(replayRequests)
			replayMu.Unlock()
			if len(reqs) != 2 || !reqs[0].FullWindow || reqs[1].FullWindow || len(reqs[1].DeliveryGUIDs) == 0 {
				t.Fatalf("expected full-window replay followed by targeted GUID replay, got %+v", reqs)
			}

			deliveredMu.Lock()
			for i := range totalShared {
				id := fmt.Sprintf("shared-%04d", i)
				if alphaDelivered[id] == 0 {
					deliveredMu.Unlock()
					t.Fatalf("alpha missed shared delivery %s after combined-buffer overflow recovery", id)
				}
			}
			if betaDelivered["beta-exclusive-after-overflow"] == 0 {
				deliveredMu.Unlock()
				t.Fatal("beta missed exclusive delivery during combined-buffer overflow")
			}
			deliveredMu.Unlock()

			service.githubRoutes.mu.Lock()
			remainingUnresolved := len(service.githubRoutes.unresolved)
			remainingDropped := service.githubRoutes.droppedThroughSeq
			remainingEvicted := len(service.githubRoutes.evicted)
			remainingDeferred := len(service.githubRoutes.deferred)
			service.githubRoutes.mu.Unlock()
			if remainingUnresolved != 0 || remainingDropped != 0 || remainingEvicted != 0 || remainingDeferred != 0 {
				t.Fatalf("expected all overflow state cleared after recovery: unresolved=%d dropped=%d evicted=%d deferred=%d", remainingUnresolved, remainingDropped, remainingEvicted, remainingDeferred)
			}
		})

		t.Run("missing ReplayOverflow callback keeps overflowed organization retryable while healthy tenant delivers", func(t *testing.T) {
			secret := []byte("example-webhook-secret")
			var alphaRecover atomic.Bool
			var betaExclusiveDelivered atomic.Int64
			transport := func(organization tenant.Organization) (http.RoundTripper, error) {
				return roundTripper(func(request *http.Request) (*http.Response, error) {
					status, raw := http.StatusOK, `["example-org/beta","example-org/shared"]`
					switch request.URL.Path {
					case "/internal/v1/github/repositories":
						if organization.ID == "org_alpha" {
							if !alphaRecover.Load() {
								status, raw = http.StatusBadGateway, `{"code":"unavailable"}`
							} else {
								raw = `["example-org/alpha","example-org/shared"]`
							}
						}
					case "/internal/v1/github/webhook":
						if organization.ID == "org_beta" && strings.HasPrefix(request.URL.Query().Get("delivery_id"), "beta-excl-") {
							betaExclusiveDelivered.Add(1)
						}
						status, raw = http.StatusAccepted, `{"duplicate":false}`
					default:
						return nil, errors.New("unexpected tenant request")
					}
					return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw)), Request: request}, nil
				}), nil
			}
			caller := tenantcall.New(tenantcall.Deps{Issuer: "entry", SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Now: time.Now, Transport: transport})
			service := New(Deps{
				Secret:               secret,
				Logger:               slog.New(slog.DiscardHandler),
				OrganizationNotFound: errors.New("organization is not registered"),
				ServiceCall:          caller.ServiceCall,
				Claims:               caller.Claims,
				SignedCall:           caller.SignedCall,
				ReadyOrganization: func(_ context.Context, id string) (tenant.Organization, error) {
					return tenant.Organization{ID: id, State: "ready", Generation: 1}, nil
				},
			})
			entry := echo.New()
			entry.POST("/api/v1/webhooks/github", service.Webhook)

			alpha := tenant.Organization{ID: "org_alpha", State: "ready", Generation: 1}
			beta := tenant.Organization{ID: "org_beta", State: "ready", Generation: 1}
			service.BeginDiscovery()
			service.DiscoverOrganizations(t.Context(), []tenant.Organization{alpha, beta})
			service.FinishDiscovery()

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

			if response := send("example-org/shared", "shared-evicted-00"); response.Code != http.StatusAccepted {
				t.Fatalf("shared delivery status=%d, want 202", response.Code)
			}
			for i := range maxDeferredDeliveries + 2 {
				if response := send("example-org/beta", fmt.Sprintf("beta-fill-%02d", i)); response.Code != http.StatusAccepted {
					t.Fatalf("beta fill %d status=%d, want 202", i, response.Code)
				}
			}

			alphaRecover.Store(true)
			if err := service.Refresh(t.Context(), alpha); err == nil {
				t.Fatal("expected Refresh to fail when ReplayOverflow callback is unavailable")
			}

			service.githubRoutes.mu.Lock()
			_, stillUnresolved := service.githubRoutes.unresolved[alpha.ID]
			stillUnavailable := service.githubRoutes.unavailable[alpha.ID]
			service.githubRoutes.mu.Unlock()
			if !stillUnresolved || !stillUnavailable {
				t.Fatalf("alpha must stay unresolved and unavailable without ReplayOverflow: unresolved=%t unavailable=%t", stillUnresolved, stillUnavailable)
			}

			if response := send("example-org/shared", "shared-after-failed-replay"); response.Code != http.StatusServiceUnavailable {
				t.Fatalf("shared repo targeting unavailable alpha status=%d, want 503", response.Code)
			}
			if response := send("example-org/beta", "beta-excl-01"); response.Code != http.StatusAccepted {
				t.Fatalf("healthy beta exclusive repo status=%d, want 202", response.Code)
			}
			if betaExclusiveDelivered.Load() != 1 {
				t.Fatalf("beta exclusive deliveries = %d, want 1", betaExclusiveDelivered.Load())
			}
		})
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
					if state == nil || state.next == nil || service.githubRoutes.unresolved[alpha.ID] == nil {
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
				stillUnresolved := service.githubRoutes.unresolved[alpha.ID] != nil
				deferredCount := len(service.githubRoutes.deferred)
				service.githubRoutes.mu.Unlock()
				if !stillUnresolved || deferredCount == 0 {
					t.Fatalf("older refresh cleared unresolved/deferred state prematurely: unresolved=%v deferred=%d", stillUnresolved, deferredCount)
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
				remainingHeap := len(service.githubRoutes.unresolvedHeap)
				remainingDeferred := len(service.githubRoutes.deferred)
				service.githubRoutes.mu.Unlock()
				if remainingUnresolved != 0 || remainingHeap != 0 || remainingDeferred != 0 {
					t.Fatalf("unresolved/deferred state not cleared: unresolved=%d heap=%d deferred=%d", remainingUnresolved, remainingHeap, remainingDeferred)
				}
			})
		}
	})

	t.Run("unresolved heap tracks minimum cursor across out-of-order recovery and partial advancement", func(t *testing.T) {
		var routes githubRoutes
		base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		routes.markUnresolvedLocked("org_a")
		if evicted := routes.recordDeferredLocked("d1", "example-org/r1", "/p1", []byte("111"), []string{"org_healthy"}, base.Add(time.Second)); evicted != 0 {
			t.Fatalf("unexpected eviction recording d1: %d", evicted)
		}
		routes.markUnresolvedLocked("org_b")
		if evicted := routes.recordDeferredLocked("d2", "example-org/r2", "/p2", []byte("2222"), []string{"org_healthy"}, base.Add(3*time.Second)); evicted != 0 {
			t.Fatalf("unexpected eviction recording d2: %d", evicted)
		}
		routes.markUnresolvedLocked("org_c")
		if evicted := routes.recordDeferredLocked("d3", "example-org/r3", "/p3", []byte("33333"), []string{"org_healthy"}, base.Add(5*time.Second)); evicted != 0 {
			t.Fatalf("unexpected eviction recording d3: %d", evicted)
		}

		routes.deleteUnresolvedLocked("org_c")
		routes.pruneDeferredLocked()
		if len(routes.deferred) != 3 {
			t.Fatalf("deferred len after resolving newest org = %d, want 3", len(routes.deferred))
		}

		routes.advanceUnresolvedLocked(routes.unresolved["org_a"], 1)
		routes.pruneDeferredLocked()
		if len(routes.deferred) != 2 || routes.deferred[0].seq != 2 || routes.deferredBytes != 9 {
			t.Fatalf("after advancing org_a to seq 1: deferred=%v bytes=%d", routes.deferred, routes.deferredBytes)
		}

		routes.deleteUnresolvedLocked("org_a")
		routes.pruneDeferredLocked()
		if len(routes.deferred) != 2 || routes.deferred[0].seq != 2 {
			t.Fatalf("after resolving org_a (org_b still at seq 1): deferred=%v", routes.deferred)
		}

		routes.advanceUnresolvedLocked(routes.unresolved["org_b"], 2)
		routes.pruneDeferredLocked()
		if len(routes.deferred) != 1 || routes.deferred[0].seq != 3 || routes.deferredBytes != 5 {
			t.Fatalf("after advancing org_b to seq 2: deferred=%v bytes=%d", routes.deferred, routes.deferredBytes)
		}

		routes.deleteUnresolvedLocked("org_b")
		routes.pruneDeferredLocked()
		if len(routes.deferred) != 0 || routes.deferredBytes != 0 || len(routes.unresolved) != 0 || len(routes.unresolvedHeap) != 0 {
			t.Fatalf("state not cleared: deferred=%d bytes=%d unresolved=%d heap=%d", len(routes.deferred), routes.deferredBytes, len(routes.unresolved), len(routes.unresolvedHeap))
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
