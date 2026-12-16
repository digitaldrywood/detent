package cloudentry

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/digitaldrywood/detent/internal/cloudentry/webhooks"
	"github.com/digitaldrywood/detent/internal/connector/github"
)

type replayTestHandler struct {
	slog.Handler
	done chan slog.Record
}

func (h replayTestHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h replayTestHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "replay GitHub App deliveries" {
		h.done <- record
	}
	return nil
}

func TestSharedEntryGitHubStartupReplay(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	before := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	since := before.Add(-time.Hour)
	for _, test := range []struct {
		name           string
		noGap          bool
		noReceipt      bool
		receiptError   bool
		delayedReceipt bool
		listError      bool
		postError      bool
		duplicate      bool
		recovered      bool
		wantIDs        []string
		wantPages      int
		wantRequested  int64
		wantWarning    bool
	}{
		{name: "no gap", noGap: true},
		{name: "no accepted receipt", noReceipt: true},
		{name: "outage failures", wantIDs: []string{"101", "102"}, wantPages: 2, wantRequested: 2},
		{name: "delayed tenant receipt does not block serving", delayedReceipt: true, wantIDs: []string{"101", "102"}, wantPages: 2, wantRequested: 2},
		{name: "duplicate delivery IDs", duplicate: true, wantIDs: []string{"102", "103"}, wantPages: 2, wantRequested: 2},
		{name: "successful redelivery", recovered: true, wantIDs: []string{"102"}, wantPages: 2, wantRequested: 1},
		{name: "GitHub API unavailable", listError: true, wantPages: 1, wantWarning: true},
		{name: "GitHub redelivery unavailable", postError: true, wantIDs: []string{"101"}, wantPages: 2, wantWarning: true},
		{name: "tenant receipt unavailable", receiptError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			done := make(chan slog.Record, 1)
			receiptBlocked := make(chan struct{})
			releaseReceipt := make(chan struct{})
			var releaseReceiptOnce sync.Once
			t.Cleanup(func() { releaseReceiptOnce.Do(func() { close(releaseReceipt) }) })
			var receiptIDs []string
			var postStartupMu sync.Mutex
			var postStartupDelivered *time.Time
			cfg := Config{
				Platform:  PlatformConfig{BootstrapAdminEmail: "bootstrap@example.test"},
				PublicURL: testPublicURL, ListenAddress: "127.0.0.1:0", Issuer: "entry",
				SigningKey: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), Provider: newFakeProvider(),
				StateDir: t.TempDir(), ClientFS: fstest.MapFS{},
				Logger:                       slog.New(replayTestHandler{Handler: slog.DiscardHandler, done: done}),
				GitHubWebhookSecret:          []byte("secret"),
				Now:                          func() time.Time { return before },
				githubRouteDiscoveryPageSize: 1,
				Transport: func(organization Organization) (http.RoundTripper, error) {
					return handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.HasPrefix(r.URL.Path, "/internal/v1/attachments/") || r.URL.Path == "/internal/v1/diff-bodies/prune" {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if r.URL.Path != "/internal/v1/github/receipt" {
							t.Errorf("unexpected tenant request %s", r.URL.Path)
							w.WriteHeader(http.StatusNotFound)
							return
						}
						var reqBody struct {
							Before *time.Time `json:"before"`
						}
						if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
							t.Errorf("decode tenant receipt request: %v", err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						if test.delayedReceipt && organization.ID == "org_alpha" {
							close(receiptBlocked)
							select {
							case <-releaseReceipt:
							case <-r.Context().Done():
								w.WriteHeader(http.StatusServiceUnavailable)
								return
							}
						}
						receiptIDs = append(receiptIDs, organization.ID)
						if test.receiptError {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						var received *time.Time
						if !test.noReceipt {
							value := since
							if test.noGap {
								value = before
							}
							if organization.ID == "org_beta" {
								value = value.Add(-time.Hour)
							}
							candidates := []time.Time{value}
							postStartupMu.Lock()
							if postStartupDelivered != nil {
								candidates = append(candidates, *postStartupDelivered)
							}
							postStartupMu.Unlock()
							for _, candidate := range candidates {
								if reqBody.Before != nil && candidate.After(*reqBody.Before) {
									continue
								}
								if received == nil || candidate.After(*received) {
									ts := candidate
									received = &ts
								}
							}
						}
						if err := json.NewEncoder(w).Encode(map[string]any{"received_at": received}); err != nil {
							t.Error(err)
						}
					})}, nil
				},
			}
			entryPostgresConfig(t)(&cfg)
			service, err := Open(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := service.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, organization := range []Organization{
				{ID: "org_alpha", ProviderID: "porg_alpha", Name: "Alpha", Endpoint: testSocketEndpoint("alpha.sock"), Generation: 1},
				{ID: "org_beta", ProviderID: "porg_beta", Name: "Beta", Endpoint: testSocketEndpoint("beta.sock"), Generation: 1},
			} {
				if _, err := service.Registry().Register(t.Context(), organization); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var ids []string
			pages := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				segments := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
				if len(segments) != 3 {
					t.Error("App JWT is missing")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				claims, err := base64.RawURLEncoding.DecodeString(segments[1])
				if err != nil || !strings.Contains(string(claims), `"iss":"123"`) {
					t.Errorf("App JWT issuer: %s, %v", claims, err)
				}
				if r.Method == http.MethodPost {
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/hook/deliveries/"), "/attempts")
					ids = append(ids, id)
					if test.postError {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.WriteHeader(http.StatusAccepted)
					return
				}
				pages++
				if test.listError {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.URL.Path != "/app/hook/deliveries" || r.URL.Query().Get("per_page") != "100" {
					t.Errorf("unexpected API request %s", r.URL)
				}
				var deliveries []githubDelivery
				switch r.URL.Query().Get("cursor") {
				case "":
					w.Header().Set("Link", `</app/hook/deliveries?per_page=100&cursor=next>; rel="next"`)
					deliveries = []githubDelivery{
						{ID: 900, GUID: "after-startup", DeliveredAt: before.Add(time.Second), StatusCode: 503, Event: "issues"},
						{ID: 110, GUID: "success", DeliveredAt: since.Add(5 * time.Minute), StatusCode: 202, Event: "issues"},
						{ID: 120, GUID: "unrelated", DeliveredAt: since.Add(4 * time.Minute), StatusCode: 503, Event: "push"},
						{ID: 101, GUID: "issue", DeliveredAt: since.Add(time.Minute), StatusCode: 503, Event: "issues"},
					}
					if test.duplicate || test.recovered {
						status := 0
						if test.recovered {
							status = 200
						}
						deliveries = append(deliveries, githubDelivery{ID: 103, GUID: "issue", DeliveredAt: since.Add(2 * time.Minute), StatusCode: status, Event: "issues"})
					}
				case "next":
					w.Header().Set("Link", `</app/hook/deliveries?per_page=100&cursor=old>; rel="next"`)
					deliveries = []githubDelivery{
						{ID: 101, GUID: "issue", DeliveredAt: since.Add(time.Minute), StatusCode: 503, Event: "issues"},
						{ID: 102, GUID: "comment", DeliveredAt: since.Add(30 * time.Second), StatusCode: 302, Event: "issue_comment"},
						{ID: 200, GUID: "before-gap", DeliveredAt: since.Add(-time.Second), StatusCode: 503, Event: "issues"},
					}
				default:
					t.Error("replay paginated before the last accepted receipt")
				}
				if err := json.NewEncoder(w).Encode(deliveries); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(api.Close)
			service.config.GitHubApp = &github.InstallationTokenConfig{AppID: "123", PrivateKey: privateKey, Endpoint: api.URL + "/graphql", HTTPClient: api.Client()}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- service.serve(ctx, listener) }()
			t.Cleanup(func() {
				releaseReceiptOnce.Do(func() { close(releaseReceipt) })
				cancel()
				if err := <-served; err != nil {
					t.Error(err)
				}
			})
			client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
			t.Cleanup(client.CloseIdleConnections)
			if test.delayedReceipt {
				select {
				case <-receiptBlocked:
				case <-t.Context().Done():
					t.Fatal("replay did not reach delayed tenant receipt")
				}
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
				if err != nil {
					t.Fatal(err)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatalf("unrelated request while tenant receipt delayed: %v", err)
				}
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusOK {
					t.Fatalf("entry status while tenant receipt delayed = %d, want 200", response.StatusCode)
				}
				// Simulate a successful post-startup webhook delivery arriving before the
				// delayed watermark read completes; the startup cutoff must exclude it so
				// pre-startup failed deliveries are still replayed.
				postStartup := before.Add(time.Minute)
				postStartupMu.Lock()
				postStartupDelivered = &postStartup
				postStartupMu.Unlock()
				releaseReceiptOnce.Do(func() { close(releaseReceipt) })
			}
			record := <-done
			var requested int64
			record.Attrs(func(attr slog.Attr) bool {
				if attr.Key == "requested" {
					requested = attr.Value.Int64()
				}
				return true
			})
			if requested != test.wantRequested || (record.Level == slog.LevelWarn) != test.wantWarning {
				t.Fatalf("replay requested = %d, level = %s", requested, record.Level)
			}
			if !test.receiptError {
				slices.Sort(receiptIDs)
				if !slices.Equal(receiptIDs, []string{"org_alpha", "org_beta"}) {
					t.Fatalf("tenant receipt requests = %v", receiptIDs)
				}
			}
			for range 3 {
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
				if err != nil {
					t.Fatal(err)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != http.StatusOK {
					t.Fatalf("entry unavailable after replay: %d", response.StatusCode)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(ids, test.wantIDs) || pages != test.wantPages {
				t.Fatalf("redelivery requests = %v, pages = %d; want %v, %d", ids, pages, test.wantIDs, test.wantPages)
			}
		})
	}
}

func TestReplayGitHubOverflowDeliveriesScopesToTargetGUIDs(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	since := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	before := since.Add(5 * time.Minute)

	var mu sync.Mutex
	var requestedIDs []string
	var listCalls int
	var listedDeliveries []githubDelivery
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/hook/deliveries/"), "/attempts")
			requestedIDs = append(requestedIDs, id)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		listCalls++
		if err := json.NewEncoder(w).Encode(listedDeliveries); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)

	service := &Service{
		config: Config{
			GitHubWebhookSecret: []byte("example-webhook-secret"),
			GitHubApp: &github.InstallationTokenConfig{
				AppID:      "123",
				PrivateKey: string(privateKey),
				Endpoint:   api.URL + "/graphql",
				HTTPClient: api.Client(),
			},
			Logger: slog.New(slog.DiscardHandler),
		},
	}

	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before}); err != nil {
		t.Fatalf("empty GUID replay failed: %v", err)
	}
	mu.Lock()
	if listCalls != 0 || len(requestedIDs) != 0 {
		mu.Unlock()
		t.Fatalf("empty GUID replay called GitHub API: listCalls=%d requested=%v", listCalls, requestedIDs)
	}
	listedDeliveries = []githubDelivery{}
	mu.Unlock()

	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, DeliveryGUIDs: []string{"shared-missed-01"}}); err == nil {
		t.Fatal("expected error when GitHub delivery listing is empty for requested GUID")
	}
	mu.Lock()
	if len(requestedIDs) != 0 {
		mu.Unlock()
		t.Fatalf("empty listing requested redeliveries = %v, want none", requestedIDs)
	}
	listedDeliveries = []githubDelivery{
		{ID: 301, GUID: "beta-accepted-01", DeliveredAt: since.Add(3 * time.Minute), StatusCode: 202, Event: "issues"},
		{ID: 302, GUID: "beta-push-01", DeliveredAt: since.Add(2 * time.Minute), StatusCode: 202, Event: "push"},
		{ID: 303, GUID: "shared-missed-01", DeliveredAt: since.Add(time.Minute), StatusCode: 202, Event: "issues"},
		{ID: 304, GUID: "gamma-failed-01", DeliveredAt: since.Add(30 * time.Second), StatusCode: 503, Event: "issues"},
	}
	mu.Unlock()

	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, DeliveryGUIDs: []string{"shared-missed-01", "shared-missing-02"}}); err == nil {
		t.Fatal("expected error when GitHub delivery listing returns only a subset of requested GUIDs")
	}
	mu.Lock()
	if !slices.Equal(requestedIDs, []string{"303"}) {
		mu.Unlock()
		t.Fatalf("partial listing requested redeliveries = %v, want [303]", requestedIDs)
	}
	requestedIDs = nil
	mu.Unlock()

	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, DeliveryGUIDs: []string{"shared-missed-01"}}); err != nil {
		t.Fatalf("targeted GUID replay failed: %v", err)
	}
	mu.Lock()
	if !slices.Equal(requestedIDs, []string{"303"}) {
		mu.Unlock()
		t.Fatalf("requested redeliveries = %v, want [303] (must exclude unrelated tenants)", requestedIDs)
	}
	requestedIDs = nil
	listedDeliveries = []githubDelivery{}
	mu.Unlock()

	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, FullWindow: true}); err == nil {
		t.Fatal("expected error when full-window overflow replay finds zero deliveries")
	}

	mu.Lock()
	listedDeliveries = []githubDelivery{
		{ID: 401, GUID: "dropped-shared-01", DeliveredAt: since.Add(time.Minute), StatusCode: 202, Event: "issues"},
		{ID: 402, GUID: "dropped-other-02", DeliveredAt: since.Add(2 * time.Minute), StatusCode: 202, Event: "push"},
	}
	mu.Unlock()
	if err := service.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, FullWindow: true}); err != nil {
		t.Fatalf("full-window overflow replay failed: %v", err)
	}
	mu.Lock()
	if !slices.Equal(requestedIDs, []string{"401", "402"}) {
		mu.Unlock()
		t.Fatalf("full-window requested redeliveries = %v, want [401 402]", requestedIDs)
	}
	mu.Unlock()

	unconfigured := &Service{config: Config{GitHubWebhookSecret: []byte("example-webhook-secret"), Logger: slog.New(slog.DiscardHandler)}}
	if err := unconfigured.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, DeliveryGUIDs: []string{"shared-missed-01"}}); err == nil {
		t.Fatal("expected error when GitHubApp is not configured for targeted overflow replay")
	}
	if err := unconfigured.replayGitHubOverflowDeliveries(t.Context(), Organization{ID: "org_alpha"}, webhooks.OverflowReplayRequest{Since: since, Before: before, FullWindow: true}); err == nil {
		t.Fatal("expected error when GitHubApp is not configured for full-window overflow replay")
	}
}
