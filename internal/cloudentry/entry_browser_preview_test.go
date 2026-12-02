//go:build detent_hostedpreview && !windows

package cloudentry

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent"
)

func TestSharedOriginClientPreview(t *testing.T) {
	directory := os.Getenv("DETENT_SHARED_ORIGIN_CLIENT_PREVIEW")
	if directory == "" {
		t.Fatal("set DETENT_SHARED_ORIGIN_CLIENT_PREVIEW to a private directory to serve the shared-origin client preview")
	}
	if os.Getenv("DETENT_ENTRY_FALLBACK_PREVIEW") == "1" {
		serveEntryFallbackPreview(t, directory)
		return
	}
	p := newSharedOriginPilotWith(t, 3, 3, detent.StaticFS(), previewBillingProvider{})
	stop := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__preview/authorize", p.previewAuthorize)
	mux.HandleFunc("POST /__preview/stop", func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(stop) })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", p.service.Handler())
	var handler http.Handler = mux
	p.handler.Handler.Store(&handler)
	p.provider.Mu.Lock()
	p.provider.AuthorizeBase = p.base
	p.provider.Mu.Unlock()
	raw, err := json.MarshalIndent(map[string]string{"origin": p.base, "stop": p.base + "/__preview/stop", "tenant_root": p.roots[0]}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "shared-origin-client-preview.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("shared-origin client preview: %s", p.base)
	timer := time.NewTimer(30 * time.Minute)
	defer timer.Stop()
	select {
	case <-stop:
	case <-timer.C:
	case <-t.Context().Done():
	}
}

func serveEntryFallbackPreview(t *testing.T, directory string) {
	t.Helper()
	f := newEntryFixture(t)
	transport, stopTenant := entryTenantTransport(t, f.tenants[testSocketEndpoint("alpha.sock")])
	f.service.config.Transport = func(Organization) (http.RoundTripper, error) { return transport, nil }
	stop := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("POST /__preview/stop-tenant", func(w http.ResponseWriter, _ *http.Request) {
		stopTenant()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /__preview/outage", func(w http.ResponseWriter, _ *http.Request) {
		f.provider.Mu.Lock()
		f.provider.KeysDown = true
		f.provider.Mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /__preview/stop", func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(stop) })
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", f.service.Handler())
	server := httptest.NewUnstartedServer(mux)
	f.service.config.PublicURL = "http://" + server.Listener.Addr().String()
	server.Start()
	defer server.Close()
	raw, err := json.Marshal(map[string]string{"origin": server.URL, "stop": server.URL + "/__preview/stop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "shared-origin-client-preview.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("shared-origin client preview: %s", server.URL)
	select {
	case <-stop:
	case <-t.Context().Done():
	}
}

func (p *sharedOriginPilot) previewAuthorize(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	p.provider.Mu.Lock()
	type choice struct{ label, code string }
	var choices []choice
	for _, user := range []string{"member", "eve", "fay", "gus", "hal"} {
		subject := "user_" + user
		if _, ok := p.provider.Users[subject]; !ok {
			continue
		}
		choices = append(choices, choice{user + "@example.test (account)", subject + ":"})
		for _, membership := range p.provider.MembershipRecords {
			if membership.UserID == subject {
				choices = append(choices, choice{user + "@example.test into " + membership.OrganizationID, subject + ":" + membership.OrganizationID})
			}
		}
	}
	p.provider.Mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	var page strings.Builder
	page.WriteString(`<!doctype html><html><head><meta name="viewport" content="width=device-width"><title>Fixture identity provider</title></head><body style="font-family:sans-serif;padding:16px"><h1>Fixture identity provider</h1><p>Synthetic accounts only. No WorkOS request is made.</p><ul>`)
	for _, item := range choices {
		fmt.Fprintf(&page, `<li><a href="/auth/oidc/callback?%s">%s</a></li>`, url.Values{"code": {item.code}, "state": {state}}.Encode(), item.label)
	}
	page.WriteString(`</ul></body></html>`)
	_, _ = io.WriteString(w, page.String())
}
