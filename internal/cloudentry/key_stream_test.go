package cloudentry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
)

func TestConversationKeyStreamStopsOnPlatformChange(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		method      string
		route       string
		body        string
		serviceKey  bool
		wantForward bool
	}{
		{name: "revoked", method: http.MethodDelete, route: "/api/cloud/account/api-keys/%s"},
		{name: "service_revoked", method: http.MethodDelete, route: "/api/cloud/organizations/org_alpha/service-keys/%s", serviceKey: true},
		{name: "blocked", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/external-keys/%s/block", body: `{}`},
		{name: "project_blocked", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/external-keys/%s/block", body: `{"project_id":"project_example"}`},
		{name: "unrelated_project", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/external-keys/%s/block", body: `{"project_id":"project_other"}`, wantForward: true},
		{name: "unrelated_organization", method: http.MethodPut, route: "/api/cloud/organizations/org_beta/external-keys/%s/block", body: `{}`, wantForward: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const path = "/api/v2/organizations/org_alpha/projects/project_example/conversations/conversation_example/events"
			const first = "id: 1\nevent: conversation.updated\ndata: {}\n\n"
			const next = "id: 2\nevent: conversation.updated\ndata: {}\n\n"
			resume := make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, first)
				w.(http.Flusher).Flush()
				select {
				case <-resume:
					_, _ = fmt.Fprint(w, next)
				case <-r.Context().Done():
				}
			}))
			t.Cleanup(origin.Close)
			t.Cleanup(release)
			now := time.Now()
			f := newEntryFixture(t, func(cfg *Config) {
				cfg.Now = func() time.Time { return now }
				previous := cfg.Transport
				cfg.Transport = func(org Organization) (http.RoundTripper, error) {
					transport, err := previous(org)
					if err != nil {
						return nil, err
					}
					return runtimeTransport(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path != path {
							return transport.RoundTrip(r)
						}
						out := r.Clone(r.Context())
						out.URL.Scheme, out.URL.Host = "http", origin.Listener.Addr().String()
						return origin.Client().Transport.RoundTrip(out)
					}), nil
				}
			})
			owner := newBrowser(t, f.service.Handler())
			owner.Login("/organizations", "user_alice:")
			var key accessKey
			if test.serviceKey {
				key = createTestAccessKey(t, owner, "selected", []keyOrganization{{OrganizationID: "org_alpha", ProjectContext: apikey.ProjectContext{Access: "all"}}}, "org_alpha")
			} else {
				key = createTestAccessKey(t, owner, "global", nil, "")
			}
			entry := httptest.NewServer(f.service.Handler())
			t.Cleanup(entry.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, entry.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+key.Token)
			response, err := entry.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = response.Body.Close() })
			prefix := make([]byte, len(first))
			if _, err := io.ReadFull(response.Body, prefix); err != nil || string(prefix) != first || response.StatusCode != http.StatusOK {
				t.Fatalf("initial stream status=%d frame=%q error=%v", response.StatusCode, prefix, err)
			}
			change := attachmentRequest(t, owner, test.method, fmt.Sprintf(test.route, key.ID), strings.NewReader(test.body), map[string]string{"Content-Type": "application/json", "Origin": testPublicURL})
			if change.Code != http.StatusNoContent {
				t.Fatalf("platform change status=%d body=%s", change.Code, change.Body)
			}
			release()
			trailing, err := io.ReadAll(response.Body)
			if test.wantForward {
				if err != nil || string(trailing) != next {
					t.Fatalf("unrelated change interrupted the stream: bytes=%q error=%v", trailing, err)
				}
			} else if len(trailing) != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("stream after platform change: bytes=%q error=%v", trailing, err)
			}
		})
	}
}

func TestKeyStreamWriterChecksBetweenBufferedFrames(t *testing.T) {
	t.Parallel()
	const first = "data: {}\n\n"
	const second = "data: []\n\n"
	for _, test := range []struct {
		name  string
		split int
	}{
		{name: "same chunk"},
		{name: "split delimiter", split: len(first) - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writer := &keyStreamWriter{ResponseWriter: response, changed: func() bool {
				return response.Body.Len() >= len(first)
			}}
			input := first + second
			if test.split != 0 {
				if n, err := writer.Write([]byte(input[:test.split])); n != test.split || err != nil {
					t.Fatalf("first chunk: wrote=%d error=%v", n, err)
				}
			}
			n, err := writer.Write([]byte(input[test.split:]))
			if n != len(first)-test.split || !errors.Is(err, context.Canceled) || response.Body.String() != first {
				t.Fatalf("second chunk: wrote=%d body=%q error=%v", n, response.Body, err)
			}
		})
	}
}
