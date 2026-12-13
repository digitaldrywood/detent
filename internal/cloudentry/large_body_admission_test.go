package cloudentry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type entrySpyReadCloser struct {
	io.ReadCloser
	readBytes         *atomic.Int64
	started           chan struct{}
	startOnce         sync.Once
	blockAfter        int64
	release           <-chan struct{}
	completeOnRelease bool
	unblocked         bool
}

func (r *entrySpyReadCloser) Read(p []byte) (int, error) {
	if r.blockAfter >= 0 && r.readBytes.Load() >= r.blockAfter && r.release != nil && !r.unblocked {
		<-r.release
		r.unblocked = true
		if !r.completeOnRelease {
			return 0, io.ErrUnexpectedEOF
		}
	}
	if r.blockAfter > 0 && !r.unblocked && int64(len(p)) > r.blockAfter {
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

func enrollEntryRunner(t *testing.T, f entryFixture, owner *browser, csrf, projectID, hostname string) string {
	t.Helper()
	binding := runnerauth.NewBinding()
	enrollReq := runnerauth.EnrollmentRequest{
		Binding:    binding,
		ProjectIDs: []tracker.ProjectID{tracker.ProjectID(projectID)},
		Operations: []string{runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events},
		TTLSeconds: 900,
	}
	enrollBody, err := json.Marshal(enrollReq)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/api/v2/organizations/org_alpha/runner-enrollments", bytes.NewReader(enrollBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", testPublicURL)
	req.Header.Set("X-CSRF-Token", csrf)
	for _, cookie := range owner.Jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("runner enrollment status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issued runnerauth.Enrollment
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	redemption := runnerauth.Redemption{
		BackendIsolation: isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}},
		Binding:          binding,
		Credential:       credential,
		Hostname:         hostname,
		DisplayName:      hostname,
		Capacity:         1,
		Version:          "test",
		OS:               "linux",
		Architecture:     "amd64",
	}
	redeemBody, err := json.Marshal(redemption)
	if err != nil {
		t.Fatal(err)
	}
	redeemReq := httptest.NewRequest(http.MethodPost, testPublicURL+"/organizations/org_alpha/api/v2/organizations/org_alpha/runner-enrollments/redeem", bytes.NewReader(redeemBody))
	redeemReq.Header.Set("Authorization", "Bearer "+issued.Token)
	redeemReq.Header.Set("Content-Type", "application/json")
	redeemRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(redeemRec, redeemReq)
	if redeemRec.Code != http.StatusCreated {
		t.Fatalf("runner redemption status=%d body=%s", redeemRec.Code, redeemRec.Body.String())
	}
	return credential
}

func TestSharedEntryProxyBoundsConcurrentLargeBodies(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	_, orgPage := alice.Get("/organizations/org_alpha/organization")
	csrf := csrfFrom(t, orgPage)
	projectID := createEntryTestProject(t, alice, "Large Body Project", csrf)
	worker1 := enrollEntryRunner(t, f, alice, csrf, projectID, "runner-1.example.test")
	worker2 := enrollEntryRunner(t, f, alice, csrf, projectID, "runner-2.example.test")
	path := "/api/v2/organizations/org_alpha/projects/" + projectID + "/work-items/wi_1/changes/chg_1/versions"

	perCaller := requestmetrics.MaxInFlightLargeBodiesPerCaller
	var secondBytes, invalidBytes atomic.Int64
	firstStarted := make([]chan struct{}, perCaller)
	firstServed := make([]chan struct{}, perCaller)
	for i := range perCaller {
		firstStarted[i] = make(chan struct{})
		firstServed[i] = make(chan struct{})
	}
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	unblockFirst := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(unblockFirst)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test-Request") {
		case "first":
			if idx, err := strconv.Atoi(r.Header.Get("X-Test-Slot")); err == nil && idx >= 0 && idx < perCaller {
				defer close(firstServed[idx])
				var counter atomic.Int64
				r.Body = &entrySpyReadCloser{
					ReadCloser: r.Body,
					readBytes:  &counter,
					started:    firstStarted[idx],
					blockAfter: 16,
					release:    releaseFirst,
				}
			}
		case "second":
			r.Body = &entrySpyReadCloser{
				ReadCloser: r.Body,
				readBytes:  &secondBytes,
				blockAfter: -1,
			}
		case "invalid":
			r.Body = &entrySpyReadCloser{
				ReadCloser: r.Body,
				readBytes:  &invalidBytes,
				blockAfter: -1,
			}
		}
		f.service.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	for i := range 6 {
		badReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("x"), 1<<16)))
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			badReq.Header.Set("Authorization", fmt.Sprintf("Bearer invalid-token-%d", i))
		}
		badReq.Header.Set("Content-Type", "application/json")
		badReq.Header.Set("X-Test-Request", "invalid")
		badResp, err := client.Do(badReq)
		if err != nil {
			t.Fatalf("invalid request %d failed: %v", i, err)
		}
		badBody, _ := io.ReadAll(badResp.Body)
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("invalid request %d status=%d want=%d body=%s", i, badResp.StatusCode, http.StatusUnauthorized, badBody)
		}
	}
	if got := invalidBytes.Load(); got != 0 {
		t.Fatalf("unauthenticated requests buffered %d bytes on proxy, want 0", got)
	}

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	t.Cleanup(cancelFirst)
	firstDone := make([]chan struct{}, perCaller)
	for i := range perCaller {
		firstDone[i] = make(chan struct{})
		go func(idx int) {
			defer close(firstDone[idx])
			req, err := http.NewRequestWithContext(firstCtx, http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("a"), 1<<16)))
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer "+worker1)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-Request", "first")
			req.Header.Set("X-Test-Slot", strconv.Itoa(idx))
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}(i)
	}
	t.Cleanup(func() {
		cancelFirst()
		unblockFirst()
		for _, ch := range firstDone {
			<-ch
		}
	})

	for i := range perCaller {
		select {
		case <-firstStarted[i]:
		case <-firstDone[i]:
			t.Fatalf("worker1 stalled request %d exited before reading body", i)
		}
	}

	secondReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("b"), 1<<16)))
	if err != nil {
		t.Fatal(err)
	}
	secondReq.Header.Set("Authorization", "Bearer "+worker1)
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
	otherReq.Header.Set("Authorization", "Bearer "+worker2)
	otherReq.Header.Set("Content-Type", "application/json")
	otherResp, err := client.Do(otherReq)
	if err != nil {
		t.Fatalf("second runner request failed: %v", err)
	}
	otherBody, _ := io.ReadAll(otherResp.Body)
	_ = otherResp.Body.Close()
	if otherResp.StatusCode == http.StatusServiceUnavailable || otherResp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("second runner was unexpectedly refused with status=%d body=%s while first runner held 1 slot", otherResp.StatusCode, otherBody)
	}

	cancelFirst()
	unblockFirst()
	for i := range perCaller {
		<-firstDone[i]
		<-firstServed[i]
	}

	afterReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	afterReq.Header.Set("Authorization", "Bearer "+worker1)
	afterReq.Header.Set("Content-Type", "application/json")
	afterResp, err := client.Do(afterReq)
	if err != nil {
		t.Fatalf("worker1 follow-up failed: %v", err)
	}
	_ = afterResp.Body.Close()
	if afterResp.StatusCode == http.StatusServiceUnavailable {
		t.Fatalf("worker1 proxy slot was not released after stalled request ended")
	}
}

func TestSharedEntryPreflightPreservesSingleRunnerBudgetCharge(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	f := newEntryFixtureWithConfig(
		t,
		slog.New(slog.DiscardHandler),
		[]func(*Config){func(cfg *Config) { cfg.Now = func() time.Time { return now } }},
		func(cfg *hubserver.Config) { cfg.Clock = func() time.Time { return now } },
	)
	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	_, orgPage := alice.Get("/organizations/org_alpha/organization")
	csrf := csrfFrom(t, orgPage)
	projectID := createEntryTestProject(t, alice, "Budget Boundary Project", csrf)
	worker := enrollEntryRunner(t, f, alice, csrf, projectID, "runner-budget.example.test")

	capabilitiesPath := "/organizations/org_alpha/api/v2/capabilities"
	for i := range 419 {
		req := httptest.NewRequest(http.MethodGet, testPublicURL+capabilitiesPath, nil)
		req.Header.Set("Authorization", "Bearer "+worker)
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("capabilities call %d status=%d want=%d body=%s", i, rec.Code, http.StatusOK, rec.Body.String())
		}
	}

	versionsPath := fmt.Sprintf("/organizations/org_alpha/api/v2/organizations/org_alpha/projects/%s/work-items/wi_example/changes/chg_example/versions", projectID)
	publishReq := httptest.NewRequest(http.MethodPost, testPublicURL+versionsPath, bytes.NewReader([]byte(`{}`)))
	publishReq.Header.Set("Authorization", "Bearer "+worker)
	publishReq.Header.Set("Content-Type", "application/json")
	publishRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(publishRec, publishReq)
	if publishRec.Code == http.StatusTooManyRequests {
		t.Fatalf("large-body request with 1 budget unit remaining was rejected with 429 (preflight double-charged budget): body=%s", publishRec.Body.String())
	}
	if publishRec.Code == http.StatusUnauthorized || publishRec.Code == http.StatusServiceUnavailable {
		t.Fatalf("large-body request unexpectedly failed with status=%d body=%s", publishRec.Code, publishRec.Body.String())
	}

	exhaustedReq := httptest.NewRequest(http.MethodGet, testPublicURL+capabilitiesPath, nil)
	exhaustedReq.Header.Set("Authorization", "Bearer "+worker)
	exhaustedRec := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(exhaustedRec, exhaustedReq)
	if exhaustedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("request after consuming final budget unit status=%d want=%d body=%s", exhaustedRec.Code, http.StatusTooManyRequests, exhaustedRec.Body.String())
	}
}

type entryRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn entryRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestSharedEntryProxyRejectsKeyRevokedDuringLargeBodyRead(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	alice := newBrowser(t, f.service.Handler())
	if location := alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha"); location != "/organizations/org_alpha/organization" {
		t.Fatalf("post-login location = %q", location)
	}
	_, orgPage := alice.Get("/organizations/org_alpha/organization")
	csrf := csrfFrom(t, orgPage)
	projectID := createEntryTestProject(t, alice, "Revoked Key Body Project", csrf)
	key := createTestAccessKey(t, alice, "global", nil, "")
	path := "/api/v2/organizations/org_alpha/projects/" + projectID + "/work-items/wi_1/changes/chg_1/versions"

	var forwarded atomic.Bool
	baseTransport := f.service.config.Transport
	f.service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		inner, err := baseTransport(org)
		if err != nil {
			return nil, err
		}
		return entryRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && req.URL.Path == path {
				forwarded.Store(true)
			}
			return inner.RoundTrip(req)
		}), nil
	}

	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	var releaseOnce sync.Once
	unblockRead := func() { releaseOnce.Do(func() { close(releaseRead) }) }
	t.Cleanup(unblockRead)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Case") == "revoke-mid-body" {
			var counter atomic.Int64
			r.Body = &entrySpyReadCloser{
				ReadCloser:        r.Body,
				readBytes:         &counter,
				started:           readStarted,
				blockAfter:        16,
				release:           releaseRead,
				completeOnRelease: true,
			}
		}
		f.service.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	type result struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan struct{})
	var res result
	go func() {
		defer close(done)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(bytes.Repeat([]byte("r"), 1<<16)))
		if err != nil {
			res.err = err
			return
		}
		req.Header.Set("Authorization", "Bearer "+key.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Case", "revoke-mid-body")
		resp, err := client.Do(req)
		if err != nil {
			res.err = err
			return
		}
		defer func() { _ = resp.Body.Close() }()
		res.status = resp.StatusCode
		res.body, _ = io.ReadAll(resp.Body)
	}()
	t.Cleanup(func() {
		unblockRead()
		<-done
	})

	select {
	case <-readStarted:
	case <-done:
		t.Fatalf("key request exited before reading body: status=%d err=%v body=%s", res.status, res.err, res.body)
	}

	revoked := attachmentRequest(t, alice, http.MethodDelete, "/api/cloud/account/api-keys/"+key.ID, nil, nil)
	if revoked.Code != http.StatusNoContent {
		t.Fatalf("revoke key status=%d body=%s", revoked.Code, revoked.Body.String())
	}

	unblockRead()
	<-done

	if res.err != nil {
		t.Fatalf("key request failed: %v", res.err)
	}
	if res.status != http.StatusForbidden {
		t.Fatalf("revoked-during-read status=%d want=%d body=%s", res.status, http.StatusForbidden, res.body)
	}
	var errResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(res.body, &errResp); err != nil || errResp.Code != "key_inactive" {
		t.Fatalf("revoked-during-read body=%q err=%v want code key_inactive", res.body, err)
	}
	if forwarded.Load() {
		t.Fatal("proxy forwarded a large-body request whose key was revoked before body completion")
	}
}
