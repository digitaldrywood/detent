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
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent"
)

type entryPreviewInstance struct {
	closeOnce sync.Once
	closeFn   func()
}

func (i *entryPreviewInstance) close() {
	i.closeOnce.Do(func() {
		if i.closeFn != nil {
			i.closeFn()
		}
	})
}

func TestSharedOriginClientPreview(t *testing.T) {
	if os.Getenv("DETENT_ENTRY_PREVIEW_CONTROL") != "" {
		runEntryPreviewController(t)
		return
	}
	directory := os.Getenv("DETENT_SHARED_ORIGIN_CLIENT_PREVIEW")
	if directory == "" {
		t.Fatal("set DETENT_SHARED_ORIGIN_CLIENT_PREVIEW to a private directory to serve the shared-origin client preview")
	}
	if os.Getenv("DETENT_ENTRY_FALLBACK_PREVIEW") == "1" {
		serveEntryFallbackPreview(t, directory)
		return
	}
	inst, payload, stop := startSharedOriginPreviewInstance(t, "")
	defer inst.close()
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "shared-origin-client-preview.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("shared-origin client preview: %s", payload["origin"])
	timer := time.NewTimer(30 * time.Minute)
	defer timer.Stop()
	select {
	case <-stop:
	case <-timer.C:
	case <-t.Context().Done():
	}
}

func runEntryPreviewController(t *testing.T) {
	t.Helper()
	var (
		mu        sync.Mutex
		instances = make(map[string]*entryPreviewInstance)
		seq       atomic.Uint64
		stop      = make(chan struct{})
		stopOnce  sync.Once
	)
	var controlServer *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("POST /instances", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Fallback bool `json:"fallback"`
		}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		id := fmt.Sprintf("entry_%d", seq.Add(1))
		stopURL := controlServer.URL + "/instances/" + id + "/stop"
		var inst *entryPreviewInstance
		var payload map[string]string
		if req.Fallback {
			inst, payload, _ = startEntryFallbackInstance(t, stopURL)
		} else {
			inst, payload, _ = startSharedOriginPreviewInstance(t, stopURL)
		}
		mu.Lock()
		instances[id] = inst
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST /instances/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mu.Lock()
		inst := instances[id]
		delete(instances, id)
		mu.Unlock()
		if inst != nil {
			inst.close()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, _ *http.Request) {
		stopOnce.Do(func() { close(stop) })
		w.WriteHeader(http.StatusNoContent)
	})
	controlServer = httptest.NewServer(mux)
	defer func() {
		mu.Lock()
		remaining := make([]*entryPreviewInstance, 0, len(instances))
		for id, inst := range instances {
			remaining = append(remaining, inst)
			delete(instances, id)
		}
		mu.Unlock()
		for _, inst := range remaining {
			inst.close()
		}
		controlServer.CloseClientConnections()
		controlServer.Close()
	}()
	payload := map[string]string{
		"url":  controlServer.URL,
		"stop": controlServer.URL + "/stop",
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "entry-preview-controller.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("Entry preview controller: %s", path)
	timer := time.NewTimer(30 * time.Minute)
	defer timer.Stop()
	select {
	case <-stop:
	case <-timer.C:
	case <-t.Context().Done():
	}
}

func startSharedOriginPreviewInstance(t *testing.T, stopURL string) (*entryPreviewInstance, map[string]string, chan struct{}) {
	t.Helper()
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
	if stopURL == "" {
		stopURL = p.base + "/__preview/stop"
	}
	return &entryPreviewInstance{}, map[string]string{
		"origin":      p.base,
		"stop":        stopURL,
		"tenant_root": p.roots[0],
	}, stop
}

func startEntryFallbackInstance(t *testing.T, stopURL string) (*entryPreviewInstance, map[string]string, chan struct{}) {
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
	if stopURL == "" {
		stopURL = server.URL + "/__preview/stop"
	}
	inst := &entryPreviewInstance{
		closeFn: func() {
			server.CloseClientConnections()
			server.Close()
		},
	}
	return inst, map[string]string{
		"origin": server.URL,
		"stop":   stopURL,
	}, stop
}

func serveEntryFallbackPreview(t *testing.T, directory string) {
	t.Helper()
	inst, payload, stop := startEntryFallbackInstance(t, "")
	defer inst.close()
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "shared-origin-client-preview.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("shared-origin client preview: %s", payload["origin"])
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
