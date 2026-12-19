package api

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestClientRequestIDAndWaitFirstByteTimeoutMessage(t *testing.T) {
	t.Parallel()

	var seenRequestIDs []string
	var mu sync.Mutex
	releaseSecond := make(chan struct{})
	defer close(releaseSecond)

	var callCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenRequestIDs = append(seenRequestIDs, r.Header.Get(auth.RequestIDHeader))
		mu.Unlock()
		if callCount.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	var now atomic.Int64
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	now.Store(base.UnixNano())
	clock := func() time.Time {
		return time.Unix(0, now.Add(int64(500*time.Millisecond)))
	}

	httpClient := server.Client()
	httpClient.Timeout = 120 * time.Millisecond
	client, err := New(Config{
		URL:         server.URL,
		TokenSource: func() string { return "test-token" },
		HTTPClient:  httpClient,
		Now:         clock,
		ConnectivityProbe: ConnectivityProbeConfig{
			DisableHubProbe: true,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var out map[string]any
	if err := client.request(context.Background(), http.MethodGet, "/api/v2/ping", nil, &out); err != nil {
		t.Fatalf("first request failed: %v", err)
	}

	err = client.request(context.Background(), http.MethodGet, "/api/v2/ping", nil, &out)
	if err == nil {
		t.Fatal("expected second request to time out")
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable, got %v", err)
	}
	var connErr *ConnectivityError
	if !errors.As(err, &connErr) {
		t.Fatalf("expected ConnectivityError, got %T: %v", err, err)
	}
	if !connErr.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", connErr)
	}
	if !connErr.Reused {
		t.Fatalf("expected Reused=true on second keep-alive request, got %+v", connErr)
	}
	if connErr.Phase != runnerauth.ConnectivityPhaseWaitFirstByte {
		t.Fatalf("Phase = %q, want %q", connErr.Phase, runnerauth.ConnectivityPhaseWaitFirstByte)
	}
	if !strings.HasPrefix(connErr.RequestID, "req_") {
		t.Fatalf("RequestID = %q, want req_ prefix", connErr.RequestID)
	}
	msg := err.Error()
	for _, want := range []string{
		"Hub request timed out after ",
		"waiting for the first response byte",
		"on a reused connection",
		"(request_id=" + connErr.RequestID + ")",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error message %q missing %q", msg, want)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenRequestIDs) != 2 || seenRequestIDs[0] == "" || seenRequestIDs[1] != connErr.RequestID {
		t.Fatalf("server saw request IDs %v, want 2nd=%q", seenRequestIDs, connErr.RequestID)
	}
}

func TestClassifyProbeOutcomes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		original       RequestTimings
		hub            probeOutcome
		controlEnabled bool
		control        probeOutcome
		want           string
	}{
		{
			name:           "fresh hub ok after reused wait_first_byte stall is route_to_hub",
			original:       RequestTimings{Reused: true, Phase: runnerauth.ConnectivityPhaseWaitFirstByte},
			hub:            probeOutcome{ok: true, status: http.StatusOK},
			controlEnabled: true,
			control:        probeOutcome{ok: true, status: http.StatusNoContent},
			want:           runnerauth.ConnectivityClassificationRouteToHub,
		},
		{
			name:           "fresh hub 503 is hub",
			original:       RequestTimings{Reused: false, Phase: runnerauth.ConnectivityPhaseWaitFirstByte},
			hub:            probeOutcome{ok: false, status: http.StatusServiceUnavailable, phase: runnerauth.ConnectivityPhaseWaitFirstByte},
			controlEnabled: true,
			control:        probeOutcome{ok: true, status: http.StatusNoContent},
			want:           runnerauth.ConnectivityClassificationHub,
		},
		{
			name:           "fresh hub wait_first_byte timeout is hub",
			original:       RequestTimings{Reused: false, Phase: runnerauth.ConnectivityPhaseWaitFirstByte},
			hub:            probeOutcome{ok: false, phase: runnerauth.ConnectivityPhaseWaitFirstByte},
			controlEnabled: true,
			control:        probeOutcome{ok: true, status: http.StatusNoContent},
			want:           runnerauth.ConnectivityClassificationHub,
		},
		{
			name:           "fresh hub connect failure with control ok is route_to_hub",
			original:       RequestTimings{Reused: false, Phase: runnerauth.ConnectivityPhaseConnect},
			hub:            probeOutcome{ok: false, phase: runnerauth.ConnectivityPhaseConnect},
			controlEnabled: true,
			control:        probeOutcome{ok: true, status: http.StatusNoContent},
			want:           runnerauth.ConnectivityClassificationRouteToHub,
		},
		{
			name:           "fresh hub connect failure with control failure is local_network",
			original:       RequestTimings{Reused: false, Phase: runnerauth.ConnectivityPhaseConnect},
			hub:            probeOutcome{ok: false, phase: runnerauth.ConnectivityPhaseConnect},
			controlEnabled: true,
			control:        probeOutcome{ok: false, phase: runnerauth.ConnectivityPhaseConnect},
			want:           runnerauth.ConnectivityClassificationLocalNetwork,
		},
		{
			name:           "fresh hub connect failure with control disabled is unknown",
			original:       RequestTimings{Reused: false, Phase: runnerauth.ConnectivityPhaseConnect},
			hub:            probeOutcome{ok: false, phase: runnerauth.ConnectivityPhaseConnect},
			controlEnabled: false,
			want:           runnerauth.ConnectivityClassificationUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifyProbeOutcomes(tc.original, tc.hub, tc.controlEnabled, tc.control)
			if got != tc.want {
				t.Fatalf("classifyProbeOutcomes() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTimeoutProbeRateLimitedAndSendsNoIdentifyingDataToControlHost(t *testing.T) {
	t.Parallel()

	var controlCalls atomic.Int32
	var controlHeaders http.Header
	var mu sync.Mutex
	controlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controlCalls.Add(1)
		mu.Lock()
		controlHeaders = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controlServer.Close()

	var hubProbeCalls atomic.Int32
	hubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			hubProbeCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		<-r.Context().Done()
	}))
	defer hubServer.Close()

	current := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}

	httpClient := hubServer.Client()
	httpClient.Timeout = 80 * time.Millisecond
	client, err := New(Config{
		URL:         hubServer.URL,
		TokenSource: func() string { return "secret-runner-token" },
		HTTPClient:  httpClient,
		Now:         now,
		ConnectivityProbe: ConnectivityProbeConfig{
			ControlURL:    controlServer.URL,
			Cooldown:      30 * time.Second,
			Timeout:       time.Second,
			ControlClient: controlServer.Client(),
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var out map[string]any
	_ = client.request(context.Background(), http.MethodGet, "/api/v2/slow", nil, &out)
	_ = client.request(context.Background(), http.MethodGet, "/api/v2/slow", nil, &out)

	if got := hubProbeCalls.Load(); got != 1 {
		t.Fatalf("hubProbeCalls = %d, want 1 (rate limited)", got)
	}
	if got := controlCalls.Load(); got != 1 {
		t.Fatalf("controlCalls = %d, want 1 (rate limited)", got)
	}

	mu.Lock()
	headers := controlHeaders
	mu.Unlock()
	for _, forbidden := range []string{"Authorization", auth.RequestIDHeader, "Cookie"} {
		if value := headers.Get(forbidden); value != "" {
			t.Fatalf("control host received forbidden header %s=%q", forbidden, value)
		}
	}
	if ua := headers.Get("User-Agent"); ua != "" {
		t.Fatalf("control host received non-empty User-Agent %q", ua)
	}

	summary := client.ConnectivitySummary()
	if summary == nil {
		t.Fatal("expected non-nil connectivity summary")
	}
	if summary.RecentFailureCount != 2 {
		t.Fatalf("RecentFailureCount = %d, want 2", summary.RecentFailureCount)
	}
	if summary.LastClassification != runnerauth.ConnectivityClassificationHub {
		t.Fatalf("LastClassification = %q, want %q", summary.LastClassification, runnerauth.ConnectivityClassificationHub)
	}
	if summary.PhaseCounts.WaitFirstByte != 2 {
		t.Fatalf("PhaseCounts.WaitFirstByte = %d, want 2", summary.PhaseCounts.WaitFirstByte)
	}
}

func TestConnectivityHistoryIsBounded(t *testing.T) {
	t.Parallel()

	current := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	tracker := newConnectivityTracker(func() time.Time {
		current = current.Add(time.Second)
		return current
	}, nil, ConnectivityProbeConfig{DisableHubProbe: true}, nil)

	for i := 0; i < connectivityHistoryCapacity+15; i++ {
		dur := time.Duration(i+1) * 10 * time.Millisecond
		tracker.recordFailure(context.Background(), RequestTimings{
			RequestID: "req_test",
			Phase:     runnerauth.ConnectivityPhaseConnect,
			Total:     dur,
		}, false, true, errors.New("connection refused"))
	}

	summary := tracker.Summary()
	if summary == nil {
		t.Fatal("expected summary")
	}
	if summary.RecentFailureCount != connectivityHistoryCapacity {
		t.Fatalf("RecentFailureCount = %d, want %d", summary.RecentFailureCount, connectivityHistoryCapacity)
	}
	if summary.PhaseCounts.Connect != connectivityHistoryCapacity {
		t.Fatalf("PhaseCounts.Connect = %d, want %d", summary.PhaseCounts.Connect, connectivityHistoryCapacity)
	}
	wantLongest := int64((connectivityHistoryCapacity + 15) * 10)
	if summary.LongestStallMS != wantLongest {
		t.Fatalf("LongestStallMS = %d, want %d", summary.LongestStallMS, wantLongest)
	}
	if err := summary.Validate(); err != nil {
		t.Fatalf("summary.Validate(): %v", err)
	}
}

type blackholeConn struct {
	net.Conn
	blackholed atomic.Bool
	closed     chan struct{}
	closeOnce  sync.Once
}

func (c *blackholeConn) Read(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.closed
		return 0, io.EOF
	}
	return c.Conn.Read(b)
}

func (c *blackholeConn) Write(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(b)
}

func (c *blackholeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type blackholeListener struct {
	net.Listener
	mu    sync.Mutex
	conns []*blackholeConn
}

func (l *blackholeListener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	wrapped := &blackholeConn{Conn: raw, closed: make(chan struct{})}
	l.mu.Lock()
	l.conns = append(l.conns, wrapped)
	l.mu.Unlock()
	return wrapped, nil
}

func (l *blackholeListener) blackholeExisting() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.conns {
		conn.blackholed.Store(true)
	}
}

func (l *blackholeListener) closeAll() {
	l.mu.Lock()
	conns := append([]*blackholeConn(nil), l.conns...)
	l.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func TestDeadReusedHTTP2ConnectionRecoversOnNextRequest(t *testing.T) {
	t.Parallel()

	rawListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	listener := &blackholeListener{Listener: rawListener}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2, got %s", r.Proto)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	server.Listener = listener
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer listener.closeAll()

	baseClient := server.Client()
	baseClient.Timeout = 150 * time.Millisecond
	client, err := New(Config{
		URL:         server.URL,
		TokenSource: func() string { return "test-token" },
		HTTPClient:  baseClient,
		ConnectivityProbe: ConnectivityProbeConfig{
			DisableHubProbe: true,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	transport, ok := client.httpClient.Transport.(*http.Transport)
	if !ok || transport.HTTP2 == nil || transport.HTTP2.SendPingTimeout <= 0 || transport.HTTP2.PingTimeout <= 0 {
		t.Fatalf("expected HTTP/2 SendPingTimeout and PingTimeout configured on transport, got %+v", transport)
	}

	var out map[string]any
	if err := client.request(context.Background(), http.MethodGet, "/api/v2/health", nil, &out); err != nil {
		t.Fatalf("initial HTTP/2 request failed: %v", err)
	}

	// Silently blackhole the established HTTP/2 connection so the pooled connection is dead.
	listener.blackholeExisting()

	err = client.request(context.Background(), http.MethodGet, "/api/v2/health", nil, &out)
	if err == nil {
		t.Fatal("expected request on silently dead HTTP/2 connection to time out")
	}
	var connErr *ConnectivityError
	if !errors.As(err, &connErr) || !connErr.TimedOut || !connErr.Reused {
		t.Fatalf("expected reused timeout ConnectivityError, got %+v (%v)", connErr, err)
	}

	// The client must drop/evict the dead connection so the very next request recovers on a fresh HTTP/2 connection.
	if err := client.request(context.Background(), http.MethodGet, "/api/v2/health", nil, &out); err != nil {
		t.Fatalf("expected recovery on fresh HTTP/2 connection after timeout, got: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestServerErrorOnCanceledContextPreservesCancellation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		cancelInFlight bool
		wantCanceled   bool
	}{
		{name: "500 after caller context cancels preserves context.Canceled", cancelInFlight: true, wantCanceled: true},
		{name: "500 on active context does not report context.Canceled", cancelInFlight: false, wantCanceled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reqCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client, err := New(Config{
				URL:         "https://example.invalid",
				TokenSource: func() string { return "token" },
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						if tc.cancelInFlight {
							cancel()
						}
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"code":"native_operation_failed","message":"Native operation could not be completed"}`)),
						}, nil
					}),
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var out map[string]any
			err = client.request(reqCtx, http.MethodPost, "/api/v2/example", nil, &out)
			if err == nil {
				t.Fatal("request() error = nil, want 500 error")
			}
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("request() error = %v, want ErrUnavailable", err)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
				t.Fatalf("request() error = %v, want *APIError status 500", err)
			}
			if got := errors.Is(err, context.Canceled); got != tc.wantCanceled {
				t.Fatalf("errors.Is(err, context.Canceled) = %v, want %v (err=%v)", got, tc.wantCanceled, err)
			}
		})
	}
}
