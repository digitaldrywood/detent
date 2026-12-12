package cloudentry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

type entrySpyReadCloser struct {
	io.ReadCloser
	readBytes  *atomic.Int64
	started    chan struct{}
	startOnce  sync.Once
	blockAfter int64
	release    <-chan struct{}
}

func (r *entrySpyReadCloser) Read(p []byte) (int, error) {
	if r.blockAfter >= 0 && r.readBytes.Load() >= r.blockAfter && r.release != nil {
		<-r.release
		return 0, io.ErrUnexpectedEOF
	}
	if r.blockAfter > 0 && int64(len(p)) > r.blockAfter {
		p = p[:r.blockAfter]
	}
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.readBytes.Add(int64(n))
		r.startOnce.Do(func() {
			if r.started != nil {
				close(r.started)
			}
		})
	}
	return n, err
}

func TestSharedEntryProxyBoundsConcurrentLargeBodies(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	path := "/api/v2/organizations/org_alpha/projects/prj_alpha/work-items/wi_1/changes/chg_1/versions"

	var firstBytes, secondBytes atomic.Int64
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	unblockFirst := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(unblockFirst)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test-Request") {
		case "first":
			r.Body = &entrySpyReadCloser{
				ReadCloser: r.Body,
				readBytes:  &firstBytes,
				started:    firstStarted,
				blockAfter: 16,
				release:    releaseFirst,
			}
		case "second":
			r.Body = &entrySpyReadCloser{
				ReadCloser: r.Body,
				readBytes:  &secondBytes,
				blockAfter: -1,
			}
		}
		f.service.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	t.Cleanup(cancelFirst)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		req, err := http.NewRequestWithContext(firstCtx, http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("a"), 1<<16)))
		if err != nil {
			return
		}
		req.Header.Set("Authorization", "Bearer worker-key-1")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Request", "first")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	t.Cleanup(func() {
		cancelFirst()
		unblockFirst()
		<-firstDone
	})

	<-firstStarted

	secondReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("b"), 1<<16)))
	if err != nil {
		t.Fatal(err)
	}
	secondReq.Header.Set("Authorization", "Bearer worker-key-1")
	secondReq.Header.Set("Content-Type", "application/json")
	secondReq.Header.Set("X-Test-Request", "second")
	secondResp, err := client.Do(secondReq)
	if err != nil {
		t.Fatalf("second request failed: %v", err)
	}
	secondBody, _ := io.ReadAll(secondResp.Body)
	_ = secondResp.Body.Close()
	if secondResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("second request status=%d want=%d body=%s", secondResp.StatusCode, http.StatusServiceUnavailable, secondBody)
	}
	if got := secondBytes.Load(); got != 0 {
		t.Fatalf("refused proxy request buffered %d bytes, want 0", got)
	}

	otherReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	otherReq.Header.Set("Authorization", "Bearer worker-key-2")
	otherReq.Header.Set("Content-Type", "application/json")
	otherResp, err := client.Do(otherReq)
	if err != nil {
		t.Fatalf("second runner request failed: %v", err)
	}
	_ = otherResp.Body.Close()
	if otherResp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("second runner was unexpectedly refused with 503 while first runner held 1 slot")
	}
}
