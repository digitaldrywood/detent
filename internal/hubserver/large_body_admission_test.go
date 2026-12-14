package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/requestmetrics"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type spyReadCloser struct {
	io.ReadCloser
	readBytes         *atomic.Int64
	started           chan struct{}
	startOnce         sync.Once
	blockAfter        int64
	release           <-chan struct{}
	completeOnRelease bool
	unblocked         bool
}

func (r *spyReadCloser) Read(p []byte) (int, error) {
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

func newTestHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func TestLargeBodyWorkerAdmissionBoundsConcurrentRequests(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	for _, route := range []string{"versions", "landing"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			f := newChangeFixture(t, newClockedPostgresNativeService(t, Config{Clock: func() time.Time { return now }}))
			worker1 := f.worker(t, "worker-1")
			worker2 := f.worker(t, "worker-2")

			var requestPath string
			var validBody []byte
			if route == "versions" {
				requestPath = f.path + "/versions"
				lease := claimNativeAttempt(t, f.nativeFixture, worker2, "worker2-machine", "worker2-session", f.issue.WorkItemID, hubTestPolicy().ID)
				start := nativeStartedEvent(lease)
				start.Data.Identity.Role, start.Data.MachineID = "code", lease.MachineID
				itemPath := f.base + "/work-items/" + string(f.issue.WorkItemID)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, itemPath+"/events", worker2, start), http.StatusOK)
				input := changeTestInput()
				input.PolicyID, input.RunID, input.AttemptID = hubTestPolicy().ID, start.Data.RunID, start.Data.AttemptID
				bundle := changeTestSource(t, &input)
				diff := tracker.AttemptDiffRequest{
					Producer:   tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: start.Data.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken},
					Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1},
					BaseSHA:    input.BaseSHA,
					HeadSHA:    input.HeadSHA,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/attempts/"+start.Data.AttemptID+"/diff", worker2, diff), http.StatusAccepted)
				raw, err := json.Marshal(tracker.PublishChangeVersion{
					Mutation:           tracker.Mutation{IdempotencyKey: "worker2-publish", LeaseID: lease.ID, FencingToken: lease.FencingToken},
					ChangeVersionInput: input,
					SourceBundle:       bundle,
				})
				if err != nil {
					t.Fatal(err)
				}
				validBody = raw
			} else {
				lease := claimNativeAttempt(t, f.nativeFixture, worker2, "worker2-landing-machine", "worker2-landing-session", f.issue.WorkItemID, hubTestPolicy().ID)
				start := nativeStartedEvent(lease)
				start.Data.Identity.Role, start.Data.MachineID = "code", lease.MachineID
				itemPath := f.base + "/work-items/" + string(f.issue.WorkItemID)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, itemPath+"/events", worker2, start), http.StatusOK)
				input := changeTestInput()
				input.PolicyID, input.RunID, input.AttemptID = hubTestPolicy().ID, start.Data.RunID, start.Data.AttemptID
				bundle := changeTestSource(t, &input)
				diff := tracker.AttemptDiffRequest{
					Producer:   tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: start.Data.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken},
					Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1},
					BaseSHA:    input.BaseSHA,
					HeadSHA:    input.HeadSHA,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/attempts/"+start.Data.AttemptID+"/diff", worker2, diff), http.StatusAccepted)
				pubResp := performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions", worker2, tracker.PublishChangeVersion{
					Mutation:           tracker.Mutation{IdempotencyKey: "v1-for-landing", LeaseID: lease.ID, FencingToken: lease.FencingToken},
					ChangeVersionInput: input,
					SourceBundle:       bundle,
				})
				requireNativeStatus(t, pubResp, http.StatusOK)
				var version tracker.ChangeVersion
				decodeHubResponse(t, pubResp, &version)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions/"+version.ID+"/reviews", f.token, tracker.ReviewChange{
					Mutation: tracker.Mutation{IdempotencyKey: "approve-for-landing"},
					Decision: "approved",
				}), http.StatusOK)
				requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.path+"/versions/"+version.ID+"/checks", f.token, changeTestResult(version)), http.StatusOK)
				requestPath = f.path + "/versions/" + version.ID + "/landing"
				raw, err := json.Marshal(tracker.LandChangeVersion{
					Mutation: tracker.Mutation{IdempotencyKey: "worker2-landing", LeaseID: lease.ID, FencingToken: lease.FencingToken},
					MergeSHA: strings.Repeat("e", 40),
					BaseRef:  "main",
					Method:   "squash",
				})
				if err != nil {
					t.Fatal(err)
				}
				validBody = raw
			}

			perCaller := requestmetrics.MaxInFlightLargeBodiesPerCaller
			var secondBytes atomic.Int64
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
					idx, err := strconv.Atoi(r.Header.Get("X-Test-Slot"))
					if err == nil && idx >= 0 && idx < perCaller {
						defer close(firstServed[idx])
						var counter atomic.Int64
						r.Body = &spyReadCloser{
							ReadCloser: r.Body,
							readBytes:  &counter,
							started:    firstStarted[idx],
							blockAfter: 20,
							release:    releaseFirst,
						}
					}
				case "second":
					r.Body = &spyReadCloser{
						ReadCloser: r.Body,
						readBytes:  &secondBytes,
						blockAfter: -1,
					}
				}
				f.service.Handler().ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)

			client := newTestHTTPClient(t)
			firstCtx, cancelFirst := context.WithCancel(t.Context())
			t.Cleanup(cancelFirst)

			firstDone := make([]chan struct{}, perCaller)
			stalledPayload := append([]byte(`{"idempotency_key":"`), bytes.Repeat([]byte("a"), 1<<16)...)
			for i := range perCaller {
				firstDone[i] = make(chan struct{})
				go func(idx int) {
					defer close(firstDone[idx])
					req, err := http.NewRequestWithContext(firstCtx, http.MethodPost, server.URL+requestPath, bytes.NewReader(stalledPayload))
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

			secondReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+requestPath, bytes.NewReader(bytes.Repeat([]byte("b"), 1<<16)))
			if err != nil {
				t.Fatal(err)
			}
			secondReq.Header.Set("Authorization", "Bearer "+worker1)
			secondReq.Header.Set("Content-Type", "application/json")
			secondReq.Header.Set("X-Test-Request", "second")
			secondResp, err := client.Do(secondReq)
			if err != nil {
				t.Fatalf("second request from worker1 failed: %v", err)
			}
			secondPayload, _ := io.ReadAll(secondResp.Body)
			_ = secondResp.Body.Close()
			if secondResp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("second request from worker1 status=%d want=%d body=%s", secondResp.StatusCode, http.StatusServiceUnavailable, secondPayload)
			}
			var apiErr hubapi.APIErrorResponse
			if err := json.Unmarshal(secondPayload, &apiErr); err != nil || apiErr.Code != "large_body_busy" {
				t.Fatalf("second request error=%q err=%v want code large_body_busy", secondPayload, err)
			}
			if got := secondBytes.Load(); got != 0 {
				t.Fatalf("refused request buffered %d bytes on server, want 0", got)
			}

			worker2Req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+requestPath, bytes.NewReader(validBody))
			if err != nil {
				t.Fatal(err)
			}
			worker2Req.Header.Set("Authorization", "Bearer "+worker2)
			worker2Req.Header.Set("Content-Type", "application/json")
			worker2Resp, err := client.Do(worker2Req)
			if err != nil {
				t.Fatalf("worker2 request failed: %v", err)
			}
			worker2Payload, _ := io.ReadAll(worker2Resp.Body)
			_ = worker2Resp.Body.Close()
			if worker2Resp.StatusCode != http.StatusOK {
				t.Fatalf("worker2 request status=%d want=%d body=%s", worker2Resp.StatusCode, http.StatusOK, worker2Payload)
			}

			cancelFirst()
			unblockFirst()
			for i := range perCaller {
				<-firstDone[i]
				<-firstServed[i]
			}

			afterReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+requestPath, strings.NewReader(`{}`))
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
				t.Fatalf("worker1 slot was not released after stalled request ended")
			}
		})
	}
}

func TestLargeBodyAdmissionServiceCapAndHostedSharedEntry(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	f := newHostedSharedFixture(t, func(cfg *Config) { cfg.Clock = func() time.Time { return now } })
	path := f.base + "/work-items/wi_example/changes/chg_example/versions"

	signMachine := func(t *testing.T, body []byte) string {
		t.Helper()
		id, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		assertion, err := cloudassert.Sign(f.key, cloudassert.Claims{
			Issuer:     "entry",
			Audience:   "org_security",
			Generation: 1,
			Kind:       cloudassert.KindMachine,
			Method:     http.MethodPost,
			Path:       path,
			BodyDigest: cloudassert.BodyDigest(body),
			IssuedAt:   now,
			ExpiresAt:  now.Add(15 * time.Second),
			ID:         id,
		})
		if err != nil {
			t.Fatal(err)
		}
		return assertion
	}

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	perService := requestmetrics.MaxInFlightLargeBodiesPerService
	started := make([]chan struct{}, perService)
	for i := range started {
		started[i] = make(chan struct{})
	}
	var overflowBytes atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch slot := r.Header.Get("X-Test-Slot"); slot {
		case "overflow":
			r.Body = &spyReadCloser{
				ReadCloser: r.Body,
				readBytes:  &overflowBytes,
				blockAfter: -1,
			}
		default:
			if idx, err := strconv.Atoi(slot); err == nil && idx >= 0 && idx < perService {
				var counter atomic.Int64
				r.Body = &spyReadCloser{
					ReadCloser: r.Body,
					readBytes:  &counter,
					started:    started[idx],
					blockAfter: 1,
					release:    release,
				}
			}
		}
		f.service.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	client := newTestHTTPClient(t)
	stallCtx, cancelStalls := context.WithCancel(t.Context())
	t.Cleanup(cancelStalls)
	done := make([]chan struct{}, perService)
	for i := range done {
		done[i] = make(chan struct{})
	}
	payload := bytes.Repeat([]byte("z"), 1<<16)

	for i := range perService {
		go func(idx int) {
			defer close(done[idx])
			req, err := http.NewRequestWithContext(stallCtx, http.MethodPost, server.URL+path, bytes.NewReader(payload))
			if err != nil {
				return
			}
			req.Header.Set("Authorization", "Bearer worker-token-"+strconv.Itoa(idx))
			req.Header.Set(cloudassert.Header, signMachine(t, payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-Slot", strconv.Itoa(idx))
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}(i)
	}
	t.Cleanup(func() {
		cancelStalls()
		unblock()
		for _, ch := range done {
			<-ch
		}
	})

	for i := range perService {
		select {
		case <-started[i]:
		case <-done[i]:
			t.Fatalf("slot %d request exited before reading body", i)
		}
	}

	overflowReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	overflowReq.Header.Set("Authorization", "Bearer worker-token-overflow")
	overflowReq.Header.Set(cloudassert.Header, signMachine(t, payload))
	overflowReq.Header.Set("Content-Type", "application/json")
	overflowReq.Header.Set("X-Test-Slot", "overflow")
	overflowResp, err := client.Do(overflowReq)
	if err != nil {
		t.Fatalf("overflow request failed: %v", err)
	}
	overflowBody, _ := io.ReadAll(overflowResp.Body)
	_ = overflowResp.Body.Close()
	if overflowResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("overflow concurrent request status=%d want=%d body=%s", overflowResp.StatusCode, http.StatusServiceUnavailable, overflowBody)
	}
	if got := overflowBytes.Load(); got != 0 {
		t.Fatalf("shared-entry overflow request buffered %d bytes on server, want 0", got)
	}
}

func TestLargeBodyHostedSharedAuthenticatesBeforeAdmissionAndSeparatesEntryKeys(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	f := newHostedSharedFixture(t, func(cfg *Config) { cfg.Clock = func() time.Time { return now } })
	path := f.base + "/work-items/wi_example/changes/chg_example/versions"

	signKey := func(t *testing.T, keyID string, body []byte) string {
		t.Helper()
		id, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		assertion, err := cloudassert.Sign(f.key, cloudassert.Claims{
			Issuer:               "entry",
			Audience:             "org_security",
			Generation:           1,
			Kind:                 cloudassert.KindKey,
			Subject:              "user_" + keyID,
			ProviderOrganization: "porg_security",
			Role:                 "member",
			Key:                  &apikey.KeyAuthority{ID: keyID, Kind: "personal", Permission: apikey.ScopeWrite, ProjectContext: apikey.ProjectContext{Access: "all"}},
			Method:               http.MethodPost,
			Path:                 path,
			BodyDigest:           cloudassert.BodyDigest(body),
			IssuedAt:             now,
			ExpiresAt:            now.Add(15 * time.Second),
			ID:                   id,
		})
		if err != nil {
			t.Fatal(err)
		}
		return assertion
	}

	perCaller := requestmetrics.MaxInFlightLargeBodiesPerCaller
	var invalidBytes, dupKeyBytes, secondKeyBytes atomic.Int64
	firstKeyStarted := make([]chan struct{}, perCaller)
	firstKeyServed := make([]chan struct{}, perCaller)
	for i := range perCaller {
		firstKeyStarted[i] = make(chan struct{})
		firstKeyServed[i] = make(chan struct{})
	}
	releaseFirstKey := make(chan struct{})
	var releaseOnce sync.Once
	unblockFirstKey := func() { releaseOnce.Do(func() { close(releaseFirstKey) }) }
	t.Cleanup(unblockFirstKey)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test-Case") {
		case "invalid":
			r.Body = &spyReadCloser{ReadCloser: r.Body, readBytes: &invalidBytes, blockAfter: -1}
		case "key1-first":
			if idx, err := strconv.Atoi(r.Header.Get("X-Test-Slot")); err == nil && idx >= 0 && idx < perCaller {
				defer close(firstKeyServed[idx])
				var counter atomic.Int64
				r.Body = &spyReadCloser{ReadCloser: r.Body, readBytes: &counter, started: firstKeyStarted[idx], blockAfter: 1, release: releaseFirstKey}
			}
		case "key1-second":
			r.Body = &spyReadCloser{ReadCloser: r.Body, readBytes: &dupKeyBytes, blockAfter: -1}
		case "key2":
			r.Body = &spyReadCloser{ReadCloser: r.Body, readBytes: &secondKeyBytes, blockAfter: -1}
		}
		f.service.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	client := newTestHTTPClient(t)
	payload := bytes.Repeat([]byte("k"), 1<<16)

	for i := range 5 {
		badReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		badReq.Header.Set("Authorization", "Bearer forged-"+string(rune('a'+i)))
		badReq.Header.Set(cloudassert.Header, "invalid.signature")
		badReq.Header.Set("Content-Type", "application/json")
		badReq.Header.Set("X-Test-Case", "invalid")
		badResp, err := client.Do(badReq)
		if err != nil {
			t.Fatalf("invalid assertion request %d failed: %v", i, err)
		}
		badBody, _ := io.ReadAll(badResp.Body)
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("invalid assertion request %d status=%d want=%d body=%s", i, badResp.StatusCode, http.StatusUnauthorized, badBody)
		}
	}
	if got := invalidBytes.Load(); got != 0 {
		t.Fatalf("invalid assertion requests buffered %d bytes on hosted Hub, want 0", got)
	}

	mismatchReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader([]byte(`{"tampered":true}`)))
	if err != nil {
		t.Fatal(err)
	}
	mismatchReq.Header.Set(cloudassert.Header, signKey(t, "key_mismatch", []byte(`{"original":true}`)))
	mismatchReq.Header.Set("Content-Type", "application/json")
	mismatchResp, err := client.Do(mismatchReq)
	if err != nil {
		t.Fatalf("body-digest mismatch request failed: %v", err)
	}
	mismatchBody, _ := io.ReadAll(mismatchResp.Body)
	_ = mismatchResp.Body.Close()
	if mismatchResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("body-digest mismatch status=%d want=%d body=%s", mismatchResp.StatusCode, http.StatusUnauthorized, mismatchBody)
	}

	firstCtx, cancelFirst := context.WithCancel(t.Context())
	t.Cleanup(cancelFirst)
	firstDone := make([]chan struct{}, perCaller)
	for i := range perCaller {
		firstDone[i] = make(chan struct{})
		go func(idx int) {
			defer close(firstDone[idx])
			req, err := http.NewRequestWithContext(firstCtx, http.MethodPost, server.URL+path, bytes.NewReader(payload))
			if err != nil {
				return
			}
			req.Header.Set(cloudassert.Header, signKey(t, "key_first", payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Test-Case", "key1-first")
			req.Header.Set("X-Test-Slot", strconv.Itoa(idx))
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}(i)
	}
	t.Cleanup(func() {
		cancelFirst()
		unblockFirstKey()
		for _, ch := range firstDone {
			<-ch
		}
	})

	for i := range perCaller {
		select {
		case <-firstKeyStarted[i]:
		case <-firstDone[i]:
			t.Fatalf("first key request %d exited before reading body", i)
		}
	}

	dupReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	dupReq.Header.Set(cloudassert.Header, signKey(t, "key_first", payload))
	dupReq.Header.Set("Content-Type", "application/json")
	dupReq.Header.Set("X-Test-Case", "key1-second")
	dupResp, err := client.Do(dupReq)
	if err != nil {
		t.Fatalf("duplicate key request failed: %v", err)
	}
	dupBody, _ := io.ReadAll(dupResp.Body)
	_ = dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("duplicate key request status=%d want=%d body=%s", dupResp.StatusCode, http.StatusServiceUnavailable, dupBody)
	}
	if got := dupKeyBytes.Load(); got != 0 {
		t.Fatalf("refused duplicate key request buffered %d bytes, want 0", got)
	}

	key2Payload := []byte(`{}`)
	key2Req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(key2Payload))
	if err != nil {
		t.Fatal(err)
	}
	key2Req.Header.Set(cloudassert.Header, signKey(t, "key_second", key2Payload))
	key2Req.Header.Set("Content-Type", "application/json")
	key2Req.Header.Set("X-Test-Case", "key2")
	key2Resp, err := client.Do(key2Req)
	if err != nil {
		t.Fatalf("second distinct key request failed: %v", err)
	}
	key2Body, _ := io.ReadAll(key2Resp.Body)
	_ = key2Resp.Body.Close()
	if key2Resp.StatusCode == http.StatusServiceUnavailable || key2Resp.StatusCode == http.StatusUnauthorized {
		t.Fatalf("second distinct entry key was refused with status=%d body=%s while first key held its slot", key2Resp.StatusCode, key2Body)
	}
	if secondKeyBytes.Load() == 0 {
		t.Fatal("second distinct entry key request body was not read by hosted Hub")
	}

	cancelFirst()
	unblockFirstKey()
	for i := range perCaller {
		<-firstDone[i]
		<-firstKeyServed[i]
	}
}

func TestLargeBodyHostedSharedRejectsAssertionExpiredDuringBodyRead(t *testing.T) {
	t.Parallel()
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	f := newHostedSharedFixture(t, func(cfg *Config) { cfg.Clock = clock })
	f.service.config.Hosted.SharedEntry.Verifier().Now = clock
	path := f.base + "/work-items/wi_example/changes/chg_example/versions"

	var handlerCalled atomic.Bool
	e := echo.New()
	e.Use(f.service.hostedSharedEntry)
	e.POST(path, func(c echo.Context) error {
		handlerCalled.Store(true)
		return c.NoContent(http.StatusOK)
	})

	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	var releaseOnce sync.Once
	unblockRead := func() { releaseOnce.Do(func() { close(releaseRead) }) }
	t.Cleanup(unblockRead)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Case") == "expire-mid-body" {
			var counter atomic.Int64
			r.Body = &spyReadCloser{
				ReadCloser:        r.Body,
				readBytes:         &counter,
				started:           readStarted,
				blockAfter:        16,
				release:           releaseRead,
				completeOnRelease: true,
			}
		}
		e.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	payload := bytes.Repeat([]byte("e"), 1<<16)
	id, err := cloudassert.NewID()
	if err != nil {
		t.Fatal(err)
	}
	issuedAt := clock()
	assertion, err := cloudassert.Sign(f.key, cloudassert.Claims{
		Issuer:     "entry",
		Audience:   "org_security",
		Generation: 1,
		Kind:       cloudassert.KindMachine,
		Method:     http.MethodPost,
		Path:       path,
		BodyDigest: cloudassert.BodyDigest(payload),
		IssuedAt:   issuedAt,
		ExpiresAt:  issuedAt.Add(15 * time.Second),
		ID:         id,
	})
	if err != nil {
		t.Fatal(err)
	}

	client := newTestHTTPClient(t)
	type result struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan struct{})
	var res result
	go func() {
		defer close(done)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, bytes.NewReader(payload))
		if err != nil {
			res.err = err
			return
		}
		req.Header.Set("Authorization", "Bearer worker-expiring")
		req.Header.Set(cloudassert.Header, assertion)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Test-Case", "expire-mid-body")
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
		t.Fatalf("request exited before reading body: status=%d err=%v body=%s", res.status, res.err, res.body)
	}

	clockMu.Lock()
	now = issuedAt.Add(20 * time.Second)
	clockMu.Unlock()
	unblockRead()
	<-done

	if res.err != nil {
		t.Fatalf("request failed: %v", res.err)
	}
	if res.status != http.StatusUnauthorized {
		t.Fatalf("expired-during-read status=%d want=%d body=%s", res.status, http.StatusUnauthorized, res.body)
	}
	if handlerCalled.Load() {
		t.Fatal("downstream handler ran for an assertion that expired before body completion")
	}
}
