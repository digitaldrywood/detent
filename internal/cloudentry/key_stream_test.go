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
	"sync/atomic"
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
		{name: "policy_blocked", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/key-policy", body: `{"personal_keys":"blocked"}`},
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
			route := test.route
			if strings.Contains(route, "%s") {
				route = fmt.Sprintf(route, key.ID)
			}
			change := attachmentRequest(t, owner, test.method, route, strings.NewReader(test.body), map[string]string{"Content-Type": "application/json", "Origin": testPublicURL})
			if change.Code != http.StatusNoContent && change.Code != http.StatusOK {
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

type blockingStreamResponseWriter struct {
	*httptest.ResponseRecorder
	started     chan struct{}
	interrupted chan struct{}
	unblock     chan struct{}
	exited      atomic.Bool
	onceStart   sync.Once
	onceAbort   sync.Once
}

func (w *blockingStreamResponseWriter) Write(p []byte) (int, error) {
	defer w.exited.Store(true)
	w.onceStart.Do(func() { close(w.started) })
	select {
	case <-w.interrupted:
		return 0, context.DeadlineExceeded
	case <-w.unblock:
		return w.ResponseRecorder.Write(p)
	}
}

func (w *blockingStreamResponseWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		w.onceAbort.Do(func() { close(w.interrupted) })
	}
	return nil
}

func TestKeyStreamWriterInterruptsBlockedWriteOnRevocation(t *testing.T) {
	t.Parallel()
	downstream := &blockingStreamResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		started:          make(chan struct{}),
		interrupted:      make(chan struct{}),
		unblock:          make(chan struct{}),
	}
	t.Cleanup(func() { close(downstream.unblock) })

	streamCtx, cancelStream := context.WithCancel(t.Context())
	defer cancelStream()
	writer := newKeyStreamWriter(downstream, cancelStream, nil)

	writeDone := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("id: 1\nevent: conversation.updated\ndata: {\"secret\":true}\n\n"))
		writeDone <- err
	}()

	<-downstream.started

	revoked := make(chan struct{})
	go func() {
		writer.invalidate(t.Context())
		close(revoked)
	}()

	select {
	case <-downstream.interrupted:
	case <-t.Context().Done():
		t.Fatalf("blocked write was not interrupted by write deadline: %v", t.Context().Err())
	}

	select {
	case err := <-writeDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("blocked write error = %v, want %v", err, context.DeadlineExceeded)
		}
	case <-t.Context().Done():
		t.Fatalf("blocked write did not exit: %v", t.Context().Err())
	}

	select {
	case <-revoked:
	case <-t.Context().Done():
		t.Fatalf("invalidate did not finish after interrupted write exited: %v", t.Context().Err())
	}

	if !downstream.exited.Load() {
		t.Fatal("invalidate returned before the blocked downstream write exited")
	}

	if streamCtx.Err() == nil {
		t.Fatal("upstream stream context was not cancelled on revocation")
	}
	if downstream.Body.Len() != 0 {
		t.Fatalf("blocked frame delivered %q after revocation, want empty", downstream.Body.String())
	}
	if n, err := writer.Write([]byte("id: 2\ndata: {}\n\n")); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("post-revocation write = (%d, %v), want (0, %v)", n, err, context.Canceled)
	}
}

func TestConversationKeyStreamStopsAcrossEntryInstances(t *testing.T) {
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
		{name: "policy_blocked", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/key-policy", body: `{"personal_keys":"blocked"}`},
		{name: "unrelated_project", method: http.MethodPut, route: "/api/cloud/organizations/org_alpha/external-keys/%s/block", body: `{"project_id":"project_other"}`, wantForward: true},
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
			var peerCfg Config
			streamTransport := func(cfg *Config) {
				cfg.Now = func() time.Time { return now }
				peerCfg = *cfg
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
			}

			// Instance A holds the open conversation stream; Instance B is a separate entry
			// process sharing the same PostgreSQL platform database and handles key revocation.
			instanceA := newEntryFixture(t, streamTransport)
			peerCfg.StateDir = t.TempDir()
			entryPostgresConfig(t, instanceA.database)(&peerCfg)
			instanceB, err := Open(t.Context(), peerCfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = instanceB.Close() })

			ownerB := newBrowser(t, instanceB.Handler())
			ownerB.Login("/organizations", "user_alice:")
			var key accessKey
			if test.serviceKey {
				key = createTestAccessKey(t, ownerB, "selected", []keyOrganization{{OrganizationID: "org_alpha", ProjectContext: apikey.ProjectContext{Access: "all"}}}, "org_alpha")
			} else {
				key = createTestAccessKey(t, ownerB, "global", nil, "")
			}

			entryA := httptest.NewServer(instanceA.service.Handler())
			t.Cleanup(entryA.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, entryA.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+key.Token)
			response, err := entryA.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = response.Body.Close() })
			prefix := make([]byte, len(first))
			if _, err := io.ReadFull(response.Body, prefix); err != nil || string(prefix) != first || response.StatusCode != http.StatusOK {
				t.Fatalf("initial stream status=%d frame=%q error=%v", response.StatusCode, prefix, err)
			}

			route := test.route
			if strings.Contains(route, "%s") {
				route = fmt.Sprintf(route, key.ID)
			}
			change := attachmentRequest(t, ownerB, test.method, route, strings.NewReader(test.body), map[string]string{"Content-Type": "application/json", "Origin": testPublicURL})
			if change.Code != http.StatusNoContent && change.Code != http.StatusOK {
				t.Fatalf("platform change on peer instance status=%d body=%s", change.Code, change.Body)
			}

			if test.wantForward {
				release()
				trailing, err := io.ReadAll(response.Body)
				if err != nil || string(trailing) != next {
					t.Fatalf("unrelated peer change interrupted the stream: bytes=%q error=%v", trailing, err)
				}
				return
			}

			// Do not release origin yet: Instance A must observe the revocation in shared
			// PostgreSQL state and close the stream without forwarding any later frame.
			trailing, err := io.ReadAll(response.Body)
			if len(trailing) != 0 || (err != nil && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Fatalf("stream after cross-instance platform change: bytes=%q error=%v", trailing, err)
			}
		})
	}
}
