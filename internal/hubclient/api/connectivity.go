package api

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const (
	DefaultConnectivityControlURL = "https://connectivitycheck.gstatic.com/generate_204"
	connectivityHistoryCapacity   = 64
	defaultProbeCooldown          = 30 * time.Second
	defaultProbeTimeout           = 3 * time.Second
	defaultHTTP2ReadIdleTimeout   = 30 * time.Second
	defaultHTTP2PingTimeout       = 15 * time.Second
)

type RequestTimings struct {
	RequestID    string
	Phase        string
	DNS          time.Duration
	Connect      time.Duration
	TLS          time.Duration
	WriteRequest time.Duration
	FirstByte    time.Duration
	Total        time.Duration
	Reused       bool
	WasIdle      bool
	IdleTime     time.Duration
}

type ConnectivityError struct {
	RequestID      string
	Phase          string
	Duration       time.Duration
	Reused         bool
	TimedOut       bool
	Classification string
	Timings        RequestTimings
	Err            error
}

func (e *ConnectivityError) Error() string {
	if e == nil {
		return ErrUnavailable.Error()
	}
	connKind := "on a new connection"
	if e.Reused {
		connKind = "on a reused connection"
	}
	dur := formatDiagnosticDuration(e.Duration)
	phaseDesc := connectivityPhaseDescription(e.Phase)
	if e.TimedOut {
		return fmt.Sprintf("Hub request timed out after %s %s %s (request_id=%s)", dur, phaseDesc, connKind, e.RequestID)
	}
	return fmt.Sprintf("Hub request failed after %s %s %s (request_id=%s): %s", dur, phaseDesc, connKind, e.RequestID, sanitizedConnectivityErr(e.Err))
}

func sanitizedConnectivityErr(err error) string {
	if err == nil {
		return "transport error"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err.Error()
	}
	return err.Error()
}

func (e *ConnectivityError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{ErrUnavailable, e.Err}
}

func connectivityPhaseDescription(phase string) string {
	switch phase {
	case runnerauth.ConnectivityPhaseDNS:
		return "resolving DNS"
	case runnerauth.ConnectivityPhaseConnect:
		return "connecting to the Hub"
	case runnerauth.ConnectivityPhaseTLS:
		return "completing the TLS handshake"
	case runnerauth.ConnectivityPhaseWriteRequest:
		return "writing the request"
	case runnerauth.ConnectivityPhaseWaitFirstByte:
		return "waiting for the first response byte"
	case runnerauth.ConnectivityPhaseReadBody:
		return "reading the response body"
	default:
		return "communicating with the Hub"
	}
}

func formatDiagnosticDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d >= time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	if d >= time.Millisecond {
		return d.Round(time.Millisecond).String()
	}
	return d.String()
}

func newRequestID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Sprintf("req_%d", time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(raw)
}

func ensureRequestID(request *http.Request) string {
	if existing := strings.TrimSpace(request.Header.Get(auth.RequestIDHeader)); existing != "" {
		return existing
	}
	id := newRequestID()
	request.Header.Set(auth.RequestIDHeader, id)
	return id
}

type requestTrace struct {
	mu           sync.Mutex
	now          func() time.Time
	requestID    string
	start        time.Time
	dnsStart     time.Time
	connectStart time.Time
	tlsStart     time.Time
	gotConnAt    time.Time
	wroteReqAt   time.Time
	timings      RequestTimings
}

func newRequestTrace(now func() time.Time, requestID string) *requestTrace {
	if now == nil {
		now = time.Now
	}
	started := now()
	return &requestTrace{
		now:       now,
		requestID: requestID,
		start:     started,
		timings: RequestTimings{
			RequestID: requestID,
			Phase:     runnerauth.ConnectivityPhaseConnect,
		},
	}
}

func (t *requestTrace) withContext(ctx context.Context) context.Context {
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			t.mu.Lock()
			t.dnsStart = t.now()
			t.timings.Phase = runnerauth.ConnectivityPhaseDNS
			t.mu.Unlock()
		},
		DNSDone: func(info httptrace.DNSDoneInfo) {
			t.mu.Lock()
			if !t.dnsStart.IsZero() {
				t.timings.DNS += max(0, t.now().Sub(t.dnsStart))
			}
			if info.Err == nil {
				t.timings.Phase = runnerauth.ConnectivityPhaseConnect
			}
			t.mu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			t.mu.Lock()
			t.connectStart = t.now()
			t.timings.Phase = runnerauth.ConnectivityPhaseConnect
			t.mu.Unlock()
		},
		ConnectDone: func(_, _ string, err error) {
			t.mu.Lock()
			if !t.connectStart.IsZero() {
				t.timings.Connect += max(0, t.now().Sub(t.connectStart))
			}
			if err == nil {
				t.timings.Phase = runnerauth.ConnectivityPhaseWriteRequest
			}
			t.mu.Unlock()
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			t.tlsStart = t.now()
			t.timings.Phase = runnerauth.ConnectivityPhaseTLS
			t.mu.Unlock()
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			t.mu.Lock()
			if !t.tlsStart.IsZero() {
				t.timings.TLS += max(0, t.now().Sub(t.tlsStart))
			}
			if err == nil {
				t.timings.Phase = runnerauth.ConnectivityPhaseWriteRequest
			}
			t.mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			t.gotConnAt = t.now()
			t.timings.Reused = info.Reused
			t.timings.WasIdle = info.WasIdle
			t.timings.IdleTime = info.IdleTime
			t.timings.Phase = runnerauth.ConnectivityPhaseWriteRequest
			t.mu.Unlock()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			now := t.now()
			t.wroteReqAt = now
			if !t.gotConnAt.IsZero() {
				t.timings.WriteRequest = max(0, now.Sub(t.gotConnAt))
			}
			if info.Err == nil {
				t.timings.Phase = runnerauth.ConnectivityPhaseWaitFirstByte
			}
			t.mu.Unlock()
		},
		GotFirstResponseByte: func() {
			t.mu.Lock()
			now := t.now()
			ref := t.wroteReqAt
			if ref.IsZero() {
				ref = t.start
			}
			t.timings.FirstByte = max(0, now.Sub(ref))
			t.timings.Phase = runnerauth.ConnectivityPhaseReadBody
			t.mu.Unlock()
		},
	}
	return httptrace.WithClientTrace(ctx, trace)
}

func (t *requestTrace) snapshot() RequestTimings {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.timings
	out.Total = max(0, t.now().Sub(t.start))
	if out.Phase == "" {
		out.Phase = runnerauth.ConnectivityPhaseUnknown
	}
	return out
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func cloneDefaultTransport() (*http.Transport, bool) {
	dt, ok := http.DefaultTransport.(*http.Transport)
	if !ok || dt == nil {
		return nil, false
	}
	return dt.Clone(), true
}

func configureTransportHTTP2(base *http.Client) *http.Client {
	if base == nil {
		cloned, ok := cloneDefaultTransport()
		if !ok {
			return &http.Client{}
		}
		applyHTTP2Keepalive(cloned)
		return &http.Client{Transport: cloned}
	}
	transport, ok := base.Transport.(*http.Transport)
	if !ok {
		if base.Transport == nil {
			cloned, ok := cloneDefaultTransport()
			if !ok {
				return base
			}
			copied := *base
			applyHTTP2Keepalive(cloned)
			copied.Transport = cloned
			return &copied
		}
		return base
	}
	if transport.HTTP2 != nil && transport.HTTP2.SendPingTimeout > 0 {
		return base
	}
	copied := *base
	cloned := transport.Clone()
	applyHTTP2Keepalive(cloned)
	copied.Transport = cloned
	return &copied
}

func applyHTTP2Keepalive(transport *http.Transport) {
	if transport == nil {
		return
	}
	cfg := &http.HTTP2Config{}
	if transport.HTTP2 != nil {
		*cfg = *transport.HTTP2
	}
	if cfg.SendPingTimeout <= 0 {
		cfg.SendPingTimeout = defaultHTTP2ReadIdleTimeout
	}
	if cfg.PingTimeout <= 0 {
		cfg.PingTimeout = defaultHTTP2PingTimeout
	}
	transport.HTTP2 = cfg
}

func closeIdleConnections(client *http.Client) {
	if client == nil {
		return
	}
	client.CloseIdleConnections()
}

type ConnectivityProbeConfig struct {
	ControlURL      string
	Cooldown        time.Duration
	Timeout         time.Duration
	HubProbeClient  *http.Client
	ControlClient   *http.Client
	DisableHubProbe bool
}

type connectivityRecord struct {
	at             time.Time
	phase          string
	duration       time.Duration
	reused         bool
	timedOut       bool
	requestID      string
	classification string
}

type connectivityTracker struct {
	mu             sync.Mutex
	now            func() time.Time
	baseURL        *url.URL
	probeConfig    ConnectivityProbeConfig
	lastProbeAt    time.Time
	probing        bool
	records        []connectivityRecord
	lastClass      string
	lastProbeError string
}

func newConnectivityTracker(now func() time.Time, baseURL *url.URL, probe ConnectivityProbeConfig, baseHTTP *http.Client) *connectivityTracker {
	if now == nil {
		now = time.Now
	}
	if probe.Cooldown <= 0 {
		probe.Cooldown = defaultProbeCooldown
	}
	if probe.Timeout <= 0 {
		probe.Timeout = defaultProbeTimeout
	}
	if probe.HubProbeClient == nil {
		if baseHTTP != nil && baseHTTP.Transport != nil {
			if _, ok := baseHTTP.Transport.(*http.Transport); !ok {
				probe.DisableHubProbe = true
			}
		} else if _, ok := http.DefaultTransport.(*http.Transport); !ok {
			probe.DisableHubProbe = true
		}
		probe.HubProbeClient = freshProbeHTTPClient(baseHTTP, probe.Timeout)
	}
	if probe.ControlClient == nil {
		probe.ControlClient = freshProbeHTTPClient(nil, probe.Timeout)
	}
	return &connectivityTracker{
		now:         now,
		baseURL:     baseURL,
		probeConfig: probe,
	}
}

func freshProbeHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	var rt http.RoundTripper
	if base != nil {
		if t, ok := base.Transport.(*http.Transport); ok && t != nil {
			cloned := t.Clone()
			cloned.DisableKeepAlives = true
			rt = cloned
		}
	}
	if rt == nil {
		if cloned, ok := cloneDefaultTransport(); ok {
			cloned.DisableKeepAlives = true
			rt = cloned
		} else {
			rt = http.DefaultTransport
		}
	}
	return &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func controlProbeEnabled(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "false") || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "disabled") {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", false
	}
	return trimmed, true
}

func (t *connectivityTracker) recordFailure(ctx context.Context, timings RequestTimings, timedOut bool, skipProbe bool, err error) string {
	if t == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) && !timedOut {
		return ""
	}
	var classification string
	if timedOut && !skipProbe && !t.probeConfig.DisableHubProbe {
		classification = t.maybeRunTimeoutProbe(ctx, timings)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if classification != "" {
		t.lastClass = classification
	}
	record := connectivityRecord{
		at:             t.now(),
		phase:          timings.Phase,
		duration:       timings.Total,
		reused:         timings.Reused,
		timedOut:       timedOut,
		requestID:      timings.RequestID,
		classification: classification,
	}
	if len(t.records) >= connectivityHistoryCapacity {
		copy(t.records, t.records[1:])
		t.records[len(t.records)-1] = record
	} else {
		t.records = append(t.records, record)
	}
	return classification
}

func (t *connectivityTracker) maybeRunTimeoutProbe(ctx context.Context, original RequestTimings) string {
	t.mu.Lock()
	now := t.now()
	if t.probing || (!t.lastProbeAt.IsZero() && now.Sub(t.lastProbeAt) < t.probeConfig.Cooldown) {
		last := t.lastClass
		t.mu.Unlock()
		return last
	}
	t.probing = true
	t.lastProbeAt = now
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		t.probing = false
		t.mu.Unlock()
	}()

	probeCtx := context.Background()
	if ctx != nil && ctx.Err() == nil {
		probeCtx = ctx
	} else if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		probeCtx = context.WithoutCancel(ctx)
	} else if ctx != nil {
		return ""
	}

	return t.classifyTimeout(probeCtx, original)
}

type probeOutcome struct {
	ok      bool
	status  int
	phase   string
	timings RequestTimings
	err     error
}

func (t *connectivityTracker) probeHubFresh(ctx context.Context) probeOutcome {
	if t.baseURL == nil {
		return probeOutcome{phase: runnerauth.ConnectivityPhaseUnknown, err: errors.New("hub url unavailable")}
	}
	endpoint := *t.baseURL
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/health"
	endpoint.RawQuery = ""
	trace := newRequestTrace(t.now, newRequestID())
	req, err := http.NewRequestWithContext(trace.withContext(ctx), http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return probeOutcome{phase: runnerauth.ConnectivityPhaseUnknown, err: err}
	}
	req.Header.Set(auth.RequestIDHeader, trace.requestID)
	resp, err := t.probeConfig.HubProbeClient.Do(req)
	snap := trace.snapshot()
	if err != nil {
		return probeOutcome{ok: false, phase: snap.Phase, timings: snap, err: err}
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		return probeOutcome{ok: false, status: resp.StatusCode, phase: runnerauth.ConnectivityPhaseWaitFirstByte, timings: snap}
	}
	return probeOutcome{ok: true, status: resp.StatusCode, phase: snap.Phase, timings: snap}
}

func (t *connectivityTracker) probeControlHost(ctx context.Context, controlURL string) probeOutcome {
	trace := newRequestTrace(t.now, "")
	req, err := http.NewRequestWithContext(trace.withContext(ctx), http.MethodHead, controlURL, nil)
	if err != nil {
		return probeOutcome{phase: runnerauth.ConnectivityPhaseUnknown, err: err}
	}
	req.Header.Set("User-Agent", "")
	resp, err := t.probeConfig.ControlClient.Do(req)
	snap := trace.snapshot()
	if err != nil {
		return probeOutcome{ok: false, phase: snap.Phase, timings: snap, err: err}
	}
	_ = resp.Body.Close()
	return probeOutcome{ok: resp.StatusCode > 0 && resp.StatusCode < 500, status: resp.StatusCode, phase: snap.Phase, timings: snap}
}

func (t *connectivityTracker) classifyTimeout(ctx context.Context, original RequestTimings) string {
	hubCtx, cancelHub := context.WithTimeout(ctx, t.probeConfig.Timeout)
	hubResult := t.probeHubFresh(hubCtx)
	cancelHub()

	controlURL, controlEnabled := controlProbeEnabled(t.probeConfig.ControlURL)
	var controlResult probeOutcome
	if controlEnabled {
		controlCtx, cancelControl := context.WithTimeout(ctx, t.probeConfig.Timeout)
		controlResult = t.probeControlHost(controlCtx, controlURL)
		cancelControl()
	}
	return classifyProbeOutcomes(original, hubResult, controlEnabled, controlResult)
}

func classifyProbeOutcomes(original RequestTimings, hub probeOutcome, controlEnabled bool, control probeOutcome) string {
	if hub.ok {
		if original.Reused && (original.Phase == runnerauth.ConnectivityPhaseWaitFirstByte || original.Phase == runnerauth.ConnectivityPhaseWriteRequest || original.Phase == runnerauth.ConnectivityPhaseReadBody) {
			return runnerauth.ConnectivityClassificationRouteToHub
		}
		if original.Phase == runnerauth.ConnectivityPhaseWaitFirstByte || original.Phase == runnerauth.ConnectivityPhaseReadBody {
			return runnerauth.ConnectivityClassificationHub
		}
		return runnerauth.ConnectivityClassificationRouteToHub
	}
	if hub.status >= 500 || hub.phase == runnerauth.ConnectivityPhaseWaitFirstByte || hub.phase == runnerauth.ConnectivityPhaseReadBody {
		return runnerauth.ConnectivityClassificationHub
	}
	if controlEnabled {
		if control.ok {
			return runnerauth.ConnectivityClassificationRouteToHub
		}
		return runnerauth.ConnectivityClassificationLocalNetwork
	}
	return runnerauth.ConnectivityClassificationUnknown
}

func (t *connectivityTracker) Summary() *runnerauth.ConnectivitySummary {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.records) == 0 {
		return nil
	}
	summary := &runnerauth.ConnectivitySummary{
		RecentFailureCount: len(t.records),
	}
	for _, rec := range t.records {
		ms := rec.duration.Milliseconds()
		if ms > summary.LongestStallMS {
			summary.LongestStallMS = ms
		}
		summary.PhaseCounts.Increment(rec.phase)
		if !rec.at.Before(summary.LastFailureAt) {
			summary.LastFailureAt = rec.at
			summary.LastFailurePhase = rec.phase
			summary.LastRequestID = rec.requestID
			if rec.classification != "" {
				summary.LastClassification = rec.classification
			}
		}
	}
	if summary.LastClassification == "" && t.lastClass != "" {
		summary.LastClassification = t.lastClass
	}
	return summary
}

type ConnectivityProbeResult struct {
	Reachable      bool
	StatusCode     int
	Timings        RequestTimings
	Classification string
	Err            error
}

func (c *Client) ProbeConnectivity(ctx context.Context) ConnectivityProbeResult {
	if c == nil || c.connectivity == nil {
		return ConnectivityProbeResult{Classification: runnerauth.ConnectivityClassificationUnknown, Err: errors.New("hub client is unavailable")}
	}
	outcome := c.connectivity.probeHubFresh(ctx)
	result := ConnectivityProbeResult{
		Reachable:  outcome.ok,
		StatusCode: outcome.status,
		Timings:    outcome.timings,
		Err:        outcome.err,
	}
	if !outcome.ok {
		controlURL, controlEnabled := controlProbeEnabled(c.connectivity.probeConfig.ControlURL)
		var controlOutcome probeOutcome
		if controlEnabled {
			controlOutcome = c.connectivity.probeControlHost(ctx, controlURL)
		}
		result.Classification = classifyProbeOutcomes(outcome.timings, outcome, controlEnabled, controlOutcome)
	}
	return result
}

func (c *Client) ConnectivitySummary() *runnerauth.ConnectivitySummary {
	if c == nil || c.connectivity == nil {
		return nil
	}
	return c.connectivity.Summary()
}
