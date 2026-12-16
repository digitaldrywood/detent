package cloudentry

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/billing"
)

type stubBillingProvider struct{}

func (stubBillingProvider) EnsureCustomer(context.Context, billing.CustomerRequest) (string, error) {
	return "", nil
}

func (stubBillingProvider) CustomerOrganization(context.Context, string) (string, error) {
	return "", nil
}

func (stubBillingProvider) ChargeCustomer(context.Context, string) (string, error) {
	return "", nil
}

func TestPreAuthBodyReadDeadline(t *testing.T) {
	f := newEntryFixture(t, func(cfg *Config) {
		cfg.bodyReadTimeout = 50 * time.Millisecond
		cfg.GitHubWebhookSecret = []byte("example-webhook-secret")
		cfg.Billing = &BillingConfig{
			Mode:          billing.ModeTest,
			AccountID:     "acct_example123",
			WebhookSecret: []byte("whsec_example_secret_value"),
			Provider:      stubBillingProvider{},
		}
	})
	if f.service.echo.Server.ReadTimeout != 0 {
		t.Fatalf("Server.ReadTimeout = %v, want 0 so long-lived authenticated streams remain supported", f.service.echo.Server.ReadTimeout)
	}

	server := httptest.NewServer(f.service.Handler())
	defer server.Close()

	for _, test := range []struct {
		name        string
		path        string
		contentType string
		partialBody string
	}{
		{
			name:        "github webhook",
			path:        "/api/v1/webhooks/github",
			contentType: "application/json",
			partialBody: `{"repository":`,
		},
		{
			name:        "stripe webhook",
			path:        "/webhooks/stripe/test",
			contentType: "application/json",
			partialBody: `{"id":"evt_`,
		},
		{
			name:        "oauth register",
			path:        "/oauth/register",
			contentType: "application/json",
			partialBody: `{"client_name":`,
		},
		{
			name:        "oauth token",
			path:        "/oauth/token",
			contentType: "application/x-www-form-urlencoded",
			partialBody: "grant_type=authorization_code&code=",
		},
		{
			name:        "oauth device authorization",
			path:        "/oauth/device_authorization",
			contentType: "application/x-www-form-urlencoded",
			partialBody: "client_id=oauth_client_",
		},
		{
			name:        "unauthenticated proxy post",
			path:        "/organizations/org_alpha/api/v2/items",
			contentType: "application/json",
			partialBody: `{"title":`,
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
			raw := "POST " + test.path + " HTTP/1.1\r\n" +
				"Host: example.test\r\n" +
				"Content-Type: " + test.contentType + "\r\n" +
				"Content-Length: 1024\r\n" +
				"\r\n" +
				test.partialBody
			if _, err := io.WriteString(conn, raw); err != nil {
				t.Fatalf("write partial request: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
			if err != nil {
				t.Fatalf("read timeout response: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, http.StatusRequestTimeout, body)
			}
		})
	}
}

func TestAuthenticatedStreamPreservedWithBodyReadDeadline(t *testing.T) {
	firstSent := make(chan struct{})
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	t.Cleanup(release)

	streamBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush()
		close(firstSent)
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: second\n\n")
		flusher.Flush()
	}))
	defer streamBackend.Close()

	backendTransport := &http.Transport{}
	defer backendTransport.CloseIdleConnections()

	f := newEntryFixture(t, func(cfg *Config) {
		cfg.bodyReadTimeout = 50 * time.Millisecond
		origTransport := cfg.Transport
		cfg.Transport = func(organization Organization) (http.RoundTripper, error) {
			if organization.ID == "org_alpha" {
				return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					clone := r.Clone(r.Context())
					clone.URL.Scheme = "http"
					clone.URL.Host = streamBackend.Listener.Addr().String()
					return backendTransport.RoundTrip(clone)
				}), nil
			}
			return origTransport(organization)
		}
	})

	server := httptest.NewServer(f.service.Handler())
	defer server.Close()

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/organizations/org_alpha/api/v2/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testAdminKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status = %d, want 200: %s", resp.StatusCode, body)
	}

	reader := bufio.NewReader(resp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read first event: %v", err)
	}
	if strings.TrimSpace(line1) != "data: first" {
		t.Fatalf("first event = %q, want %q", line1, "data: first")
	}
	<-firstSent
	release()

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remaining stream: %v", err)
	}
	if !strings.Contains(string(rest), "data: second") {
		t.Fatalf("stream remainder = %q, want second event", rest)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
