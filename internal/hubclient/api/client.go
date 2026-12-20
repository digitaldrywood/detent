package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/hostmetrics"
	isolationpolicy "github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/runnersession"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

const maxResponseBytes = 1 << 20

var (
	ErrNoClaimableWork = errors.New("no Hub work is claimable")
	ErrUnavailable     = runner.ErrHubUnavailable
)

type responseSizeError struct {
	status int
}

func (e *responseSizeError) Error() string {
	return fmt.Sprintf("%s: response exceeds %d bytes", ErrUnavailable, maxResponseBytes)
}

func (e *responseSizeError) Unwrap() error {
	return ErrUnavailable
}

type SessionTimings struct {
	FlushInterval  time.Duration
	ReportBackoff  time.Duration
	PollWait       time.Duration
	MaxQueuedBytes int
}

type Config struct {
	Enrollment        *RunnerState
	ArtifactSettings  func() (string, int64)
	Now               func() time.Time
	SessionTimings    SessionTimings
	ArtifactServiceID string
	ArtifactBytes     int64
	URL               string
	IdentityFile      string
	TokenSource       func() string
	HTTPClient        *http.Client
	LeaseHTTPClient   *http.Client
	ConnectivityProbe ConnectivityProbeConfig
}

type Client struct {
	runnerRoutingMu       sync.RWMutex
	runnerRoutingObserver func(context.Context, string) error
	artifactSettings      func() (string, int64)
	now                   func() time.Time
	sessionTimings        SessionTimings
	requestBudgetMu       sync.Mutex
	requestBudgetUntil    time.Time
	receiptBudgetUntil    time.Time
	heartbeatProjects     map[string]*heartbeatProject
	heartbeatMu           sync.Mutex
	capabilitiesDigest    string
	reads                 *nativeReadCache
	capabilitiesAt        time.Time
	capabilities          nativeCapabilities
	capabilitiesMu        sync.Mutex
	artifactServiceID     string
	artifactBytes         int64
	nativeLeases          sync.Map
	runner                *RunnerState
	baseURL               *url.URL
	tokenSource           func() string
	httpClientMu          sync.RWMutex
	httpClient            *http.Client
	leaseHTTPClient       *http.Client
	connectivity          *connectivityTracker
}

type Machine struct {
	HostMetricsAcknowledged *[]hostmetrics.Acknowledgment       `json:"-"`
	HostMetrics             []hostmetrics.Summary               `json:"-"`
	IsolationTier           string                              `json:"-"`
	Skills                  *[]skills.ProviderSkill             `json:"-"`
	ProjectConfiguration    *runnerauth.ProjectConfiguration    `json:"-"`
	Admission               *tracker.NativeAdmissionObservation `json:"-"`
	Update                  *runnerauth.UpdateObservation       `json:"-"`
	CapacityConfig          *runnerauth.CapacityConfig          `json:"-"`
	LocalChecks             *runnerauth.LocalChecks             `json:"local_checks,omitempty"`
	SigningKey              *runnerauth.SigningKeyOwnership     `json:"signing_key,omitempty"`
	Problems                []runnerauth.Problem                `json:"-"`
	BackendIsolation        isolationpolicy.Report              `json:"-"`
	ProviderReports         []providercapacity.Report           `json:"provider_reports,omitempty"`
	ID                      tracker.MachineID                   `json:"id"`
	Hostname                string                              `json:"hostname"`
	DisplayName             string                              `json:"display_name,omitempty"`
	Capabilities            map[string]any                      `json:"capabilities,omitempty"`
	Capacity                int                                 `json:"capacity"`
	Version                 string                              `json:"version"`
	LastHeartbeatAt         time.Time                           `json:"last_heartbeat_at,omitempty"`
	// WorkspaceCapabilities and WorkspaceIsolation are what this runner can
	// serve for a workspace session. The hub reads the report from the same
	// row it stamps the heartbeat on, so the two travel together.
	//
	// They are not serialised with the rest of the struct: only the native
	// machine endpoints accept them, and the v1 register/heartbeat pair
	// rejects unknown fields. The native requests pick them up explicitly
	// through workspaceReport instead.
	CurrentWorkspaceCapabilities func() workspacesession.Capabilities `json:"-"`
	WorkspaceCapabilities        workspacesession.Capabilities        `json:"-"`
	WorkspaceIsolation           string                               `json:"-"`
	CurrentAntigravityHome       func() string                        `json:"-"`
	AntigravityHome              string                               `json:"-"`
	CheckoutRepository           *string                              `json:"-"`
}

func (m Machine) antigravityHome() *string {
	if m.CurrentAntigravityHome != nil {
		home := strings.TrimSpace(m.CurrentAntigravityHome())
		return &home
	}
	if home := strings.TrimSpace(m.AntigravityHome); home != "" {
		return &home
	}
	return nil
}

func (m Machine) workspaceReport() (*workspacesession.Capabilities, string) {
	if m.CurrentWorkspaceCapabilities != nil {
		capabilities := m.CurrentWorkspaceCapabilities()
		return &capabilities, m.WorkspaceIsolation
	}
	if m.WorkspaceCapabilities == (workspacesession.Capabilities{}) {
		return nil, ""
	}
	capabilities := m.WorkspaceCapabilities
	return &capabilities, m.WorkspaceIsolation
}

type APIError struct {
	Status          int
	Code            string
	Message         string
	CurrentRevision tracker.Revision
	Rejection       *runnerauth.PublicationRejection
	retryAfter      time.Time
}

func (e *APIError) Error() string {
	if e == nil {
		return "Hub request failed"
	}
	if e.Code == "invalid_request" && e.Rejection != nil && e.Rejection.Valid() {
		return e.Rejection.DiagnosticError()
	}
	if e.Code == "" {
		return fmt.Sprintf("Hub request failed with status %d", e.Status)
	}
	return fmt.Sprintf("Hub request failed with status %d (%s): %s", e.Status, e.Code, e.Message)
}

func (e *APIError) HTTPStatusCode() int {
	if e == nil {
		return 0
	}
	return e.Status
}

func (e *APIError) StaleFencingToken() bool {
	return e != nil && e.Status == http.StatusConflict && e.Code == "stale_fencing_token"
}

func (e *APIError) NativeTerminalFailure() tracker.NativeTerminalFailure {
	if e.PermanentInvalidRequest() && e.Rejection.TerminalStage() != "" {
		return tracker.NativeTerminalFailure{Rejection: e.Rejection}
	}
	return tracker.NativeTerminalFailure{}
}

func (e *APIError) PermanentInvalidRequest() bool {
	if e == nil || e.Code != "invalid_request" || e.Status < http.StatusBadRequest || e.Status >= http.StatusInternalServerError {
		return false
	}
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return false
	}
	return true
}

func New(config Config) (*Client, error) {
	baseURL, err := url.Parse(strings.TrimSpace(config.URL))
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" || (baseURL.Scheme != "http" && baseURL.Scheme != "https") {
		return nil, errors.New("hub URL must be an absolute HTTP or HTTPS URL")
	}
	if config.TokenSource == nil && config.IdentityFile == "" {
		return nil, errors.New("hub token source is required")
	}
	httpClient := configureTransportHTTP2(config.HTTPClient)
	baseURL.Path = strings.TrimRight(baseURL.Path, "/")
	leaseHTTPClient := *httpClient
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if transport, ok := transport.(*http.Transport); ok {
		leaseHTTPClient.Transport = transport.Clone()
	}
	if config.LeaseHTTPClient != nil {
		leaseHTTPClient = *configureTransportHTTP2(config.LeaseHTTPClient)
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	client := &Client{runner: config.Enrollment, artifactSettings: config.ArtifactSettings, now: config.Now, sessionTimings: config.SessionTimings, reads: newNativeReadCache(), baseURL: baseURL, tokenSource: config.TokenSource, httpClient: httpClient, leaseHTTPClient: &leaseHTTPClient, artifactServiceID: config.ArtifactServiceID, artifactBytes: config.ArtifactBytes, connectivity: newConnectivityTracker(config.Now, baseURL, config.ConnectivityProbe, httpClient)}
	if config.IdentityFile != "" {
		file, err := runnerauth.Load(config.IdentityFile)
		if err != nil {
			return nil, err
		}
		if file.HubURL != baseURL.String() {
			return nil, errors.New("runner identity belongs to a different Hub")
		}
		client.runner = NewRunnerState(config.IdentityFile)
		transport := *httpClient
		transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client.httpClient = &transport
	}
	return client, nil
}

func (c *Client) IsolationTier() string {
	if c == nil || c.runner == nil {
		return ""
	}
	return c.runner.IsolationTier()
}

func (c *Client) request(ctx context.Context, method string, path string, input any, output any) error {
	return c.requestWithHeaders(ctx, method, path, nil, input, output)
}

// requestWithHeaders performs one Hub request, adding the caller's headers for
// endpoints that carry the owner tuple outside the body. The client's own
// Authorization, Accept and Content-Type always win.
func (c *Client) requestWithHeaders(ctx context.Context, method string, path string, headers http.Header, input any, output any) error {
	return c.requestWithDeadline(ctx, 0, method, path, headers, input, output)
}

// requestWithDeadline performs one Hub request that carries its own deadline
// instead of the client's default request timeout. A long poll is the caller
// that needs it: the server is expected to hold the request open for the wait
// it was asked for, which is longer than any ordinary Hub call. Passing zero
// keeps the client's own timeout.
func (c *Client) requestWithDeadline(ctx context.Context, timeout time.Duration, method string, path string, headers http.Header, input any, output any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	target, _, _ := strings.Cut(path, "?")
	var replayMutation bool
	var publication, fenced tracker.Mutation
	switch request := input.(type) {
	case runnersession.Mutation:
		replayMutation = strings.HasSuffix(target, "/runner-sessions")
		fenced = tracker.Mutation{IdempotencyKey: request.Key, LeaseID: request.LeaseID, FencingToken: request.FencingToken}
	case tracker.NativeRunEvent:
		replayMutation = request.IdempotencyKey != "" && strings.Contains(target, "/work-items/") && strings.HasSuffix(target, "/events")
		if replayMutation {
			fenced = tracker.Mutation{IdempotencyKey: request.IdempotencyKey, LeaseID: request.Data.LeaseID, FencingToken: request.Data.FencingToken}
		}
	case tracker.NativePhaseReceipt:
		if strings.HasSuffix(target, "/phases") {
			publication = request.Mutation
		}
	case tracker.CreateChange:
		if strings.HasSuffix(target, "/changes") {
			publication = request.Mutation
		}
	case tracker.PublishChangeVersion:
		if strings.HasSuffix(target, "/versions") {
			publication = request.Mutation
		}
	case tracker.LandChangeVersion:
		if strings.HasSuffix(target, "/landing") {
			publication = request.Mutation
		}
	case tracker.ReviewChange:
		if strings.HasSuffix(target, "/reviews") {
			publication = request.Mutation
		}
	case changerequest.ReviewSubmission:
		if strings.HasSuffix(target, "/reviews") {
			publication = request.Mutation
		}
	case progresscheck.Publication:
		if strings.HasSuffix(target, "/progress") {
			publication = request.Mutation
		}
	}
	replayPublication := method == http.MethodPost && publication.IdempotencyKey != "" && publication.LeaseID != "" &&
		publication.FencingToken > 0 && strings.Contains(target, "/work-items/")
	authority, hasAuthority := ctx.Value(nativeMutationAuthorityKey{}).(nativeMutationAuthority)
	if replayPublication {
		fenced = publication
	}
	sessionPath := authority.scope + "/runner-sessions"
	matchingFence := hasAuthority && fenced.LeaseID != "" && fenced.LeaseID == authority.lease.ID &&
		fenced.FencingToken > 0 && fenced.FencingToken == authority.lease.FencingToken
	fencedSession := method == http.MethodPost && replayMutation && target == sessionPath && matchingFence
	guard := requestFence(ctx)
	sendCtx := ctx
	if replayPublication || fencedSession {
		explicit := guard
		sendCtx = WithRequestFence(ctx, authority.guard.done, func() error {
			if err := nativeEffectError(ctx); err != nil {
				return err
			}
			return explicit.err()
		})
		if fencedSession {
			guard = requestFence(sendCtx)
		} else {
			guard = authority.guard
		}
	}
	send := func() error {
		return c.withinRequestBudget(ctx, guard, method, path, replayPublication || replayMutation && method == http.MethodPost, func() error {
			if replayPublication {
				if err := nativeEffectError(ctx); err != nil {
					return err
				}
			}
			return c.requestOnce(sendCtx, timeout, method, path, headers, input, output)
		})
	}
	sessionRequest := target == sessionPath || strings.HasPrefix(target, sessionPath+"/")
	itemPath := authority.scope + "/work-items/" + url.PathEscape(string(authority.lease.WorkItemID)) + "/"
	publicationRequest := authority.publications && strings.HasPrefix(target, itemPath)
	if hasAuthority && authority.retry != nil && authority.lease.ID != "" && (sessionRequest || publicationRequest) {
		if method == http.MethodGet || method == http.MethodHead ||
			method == http.MethodPost && fenced.IdempotencyKey != "" && matchingFence {
			return authority.retry(ctx, send)
		}
	}
	return send()
}

func (c *Client) currentHTTPClient() *http.Client {
	c.httpClientMu.RLock()
	client := c.httpClient
	c.httpClientMu.RUnlock()
	return client
}

func (c *Client) currentLeaseHTTPClient() *http.Client {
	c.httpClientMu.RLock()
	client := c.leaseHTTPClient
	c.httpClientMu.RUnlock()
	return client
}

func (c *Client) resetTransportAfterReusedTimeout(failed *http.Client) {
	if c == nil || failed == nil {
		return
	}
	closeIdleConnections(failed)
	failedTransport, ok := failed.Transport.(*http.Transport)
	if !ok || failedTransport == nil {
		return
	}
	c.httpClientMu.Lock()
	defer c.httpClientMu.Unlock()
	replace := func(target **http.Client) {
		if target == nil || *target == nil {
			return
		}
		transport, ok := (*target).Transport.(*http.Transport)
		if !ok || transport == nil || transport != failedTransport {
			return
		}
		copied := **target
		cloned := transport.Clone()
		applyHTTP2Keepalive(cloned)
		copied.Transport = cloned
		*target = &copied
		transport.CloseIdleConnections()
	}
	replace(&c.httpClient)
	replace(&c.leaseHTTPClient)
}

func (c *Client) requestOnce(ctx context.Context, timeout time.Duration, method string, path string, headers http.Header, input any, output any) error {
	return c.requestOnceWithClient(ctx, c.currentHTTPClient(), timeout, method, path, headers, input, output)
}

func (c *Client) requestOnceWithClient(ctx context.Context, httpClient *http.Client, timeout time.Duration, method string, path string, headers http.Header, input any, output any) error {
	if method != http.MethodGet {
		c.reads.forget(path)
		defer c.reads.forget(path)
		c.forgetHeartbeatItems(path)
		defer c.forgetHeartbeatItems(path)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		httpClient = clientWithTimeout(httpClient, timeout)
	}
	if c.runner != nil && c.runner.readOnly {
		if method != http.MethodGet {
			return errors.New("runner reader only permits GET requests")
		}
		return c.runnerRead(ctx, func(token string) error {
			return c.requestWithToken(ctx, httpClient, method, path, headers, input, output, "Bearer "+token)
		})
	}
	token, err := c.bearerToken(ctx)
	if err != nil {
		return err
	}
	return c.requestWithToken(ctx, httpClient, method, path, headers, input, output, token)
}

type responseWithHeaders struct {
	value  any
	header http.Header
}

func (c *Client) requestWithToken(ctx context.Context, httpClient *http.Client, method, path string, headers http.Header, input, output any, token string) error {
	var body io.Reader
	stream, streaming := input.(io.Reader)
	if streaming {
		body = stream
	} else if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encode Hub request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	endpoint := *c.baseURL
	requestPath, requestQuery, _ := strings.Cut(path, "?")
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + requestPath
	endpoint.RawQuery = requestQuery
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return fmt.Errorf("build Hub request: %w", err)
	}
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	request.Header.Set("Authorization", token)
	request.Header.Set("Accept", "application/json")
	if input != nil && !streaming {
		request.Header.Set("Content-Type", "application/json")
	}
	if err := requestFence(ctx).err(); err != nil {
		return err
	}
	requestID := ensureRequestID(request)
	trace := newRequestTrace(c.now, requestID)
	request = request.WithContext(trace.withContext(request.Context()))
	response, err := httpClient.Do(request)
	if err != nil {
		timings := trace.snapshot()
		timedOut := isTimeoutError(err)
		if timedOut && timings.Reused {
			c.resetTransportAfterReusedTimeout(httpClient)
		}
		skipProbe := strings.HasSuffix(requestPath, "/renew")
		classification := c.connectivity.recordFailure(ctx, timings, timedOut, skipProbe, err)
		return &ConnectivityError{
			RequestID:      requestID,
			Phase:          timings.Phase,
			Duration:       timings.Total,
			Reused:         timings.Reused,
			TimedOut:       timedOut,
			Classification: classification,
			Timings:        timings,
			Err:            err,
		}
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		timings := trace.snapshot()
		timedOut := isTimeoutError(err)
		if timedOut && timings.Reused {
			c.resetTransportAfterReusedTimeout(httpClient)
		}
		skipProbe := strings.HasSuffix(requestPath, "/renew")
		classification := c.connectivity.recordFailure(ctx, timings, timedOut, skipProbe, err)
		err = &ConnectivityError{
			RequestID:      requestID,
			Phase:          runnerauth.ConnectivityPhaseReadBody,
			Duration:       timings.Total,
			Reused:         timings.Reused,
			TimedOut:       timedOut,
			Classification: classification,
			Timings:        timings,
			Err:            fmt.Errorf("read response: %w", err),
		}
	} else if len(payload) > maxResponseBytes {
		err = &responseSizeError{status: response.StatusCode}
	}
	if err != nil {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return errors.Join(&APIError{Status: response.StatusCode, retryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}, err)
		}
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		apiErr := &APIError{Status: response.StatusCode, retryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}
		if len(payload) > 0 {
			if err := json.Unmarshal(payload, apiErr); err != nil {
				return errors.Join(apiErr, fmt.Errorf("%w: decode error response: %w", ErrUnavailable, err))
			}
		}
		if response.StatusCode >= 500 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return errors.Join(ctxErr, ErrUnavailable, apiErr)
			}
			return errors.Join(ErrUnavailable, apiErr)
		}
		return apiErr
	}
	if result, ok := output.(*responseWithHeaders); ok {
		result.header = response.Header.Clone()
		output = result.value
	}
	if output == nil || response.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.Unmarshal(payload, output); err != nil {
		return fmt.Errorf("%w: decode response: %w", ErrUnavailable, err)
	}
	return nil
}

func (e *APIError) UnmarshalJSON(data []byte) error {
	var value struct {
		Code            string           `json:"code"`
		Message         string           `json:"message"`
		CurrentRevision tracker.Revision `json:"current_revision,string"`
		Details         struct {
			Rejection *runnerauth.PublicationRejection `json:"rejection"`
		} `json:"details"`
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	e.Code = value.Code
	e.Message = value.Message
	e.CurrentRevision = value.CurrentRevision
	e.Rejection = nil
	if value.Code == "invalid_request" && value.Details.Rejection != nil && value.Details.Rejection.Valid() {
		e.Rejection = value.Details.Rejection
	}
	return nil
}

// bearerToken resolves this client's Authorization header value, so a request
// that does not go through the JSON path presents the same credential and
// rotation behaviour as every other call.
func (c *Client) bearerToken(ctx context.Context) (string, error) {
	var token string
	if c.runner != nil {
		resolved, err := c.runnerToken(ctx)
		if err != nil {
			return "", err
		}
		token = resolved
	} else {
		token = strings.TrimSpace(c.tokenSource())
	}
	if token == "" {
		return "", errors.New("hub token is unavailable")
	}
	return "Bearer " + token, nil
}

// clientWithTimeout returns an HTTP client whose own Timeout cannot cut a
// request short of the deadline the caller asked for. http.Client.Timeout is a
// hard cap that a longer context deadline cannot lift, so a long poll needs a
// copy rather than the caller's client. The copy shares the transport, so it
// shares the connection pool.
func clientWithTimeout(client *http.Client, timeout time.Duration) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	if client.Timeout <= 0 || client.Timeout >= timeout {
		return client
	}
	copied := *client
	copied.Timeout = timeout
	return &copied
}

// download fetches a blob from the Hub with the client's own credential. It
// is separate from request because a response body here is a file, not JSON:
// the JSON path caps a response at maxResponseBytes, which no attachment
// would fit under. target must be a Hub path, never an absolute URL: the
// client follows its own base and never a host the Hub names.
func (c *Client) download(ctx context.Context, target string, limit int64) ([]byte, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return nil, "", fmt.Errorf("hub download target %q is not a Hub path", target)
	}
	var payload []byte
	var contentType string
	err := c.withinRequestBudget(ctx, requestFence(ctx), http.MethodGet, target, false, func() error {
		var err error
		payload, contentType, err = c.downloadOnce(ctx, target, limit)
		return err
	})
	return payload, contentType, err
}

func (c *Client) downloadOnce(ctx context.Context, target string, limit int64) ([]byte, string, error) {
	endpoint := *c.baseURL
	requestPath, requestQuery, _ := strings.Cut(target, "?")
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + requestPath
	endpoint.RawQuery = requestQuery
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, "", fmt.Errorf("build Hub download: %w", err)
	}
	token, err := c.bearerToken(ctx)
	if err != nil {
		return nil, "", err
	}
	request.Header.Set("Authorization", token)
	if err := requestFence(ctx).err(); err != nil {
		return nil, "", err
	}
	requestID := ensureRequestID(request)
	trace := newRequestTrace(c.now, requestID)
	request = request.WithContext(trace.withContext(request.Context()))
	httpClient := c.currentHTTPClient()
	response, err := httpClient.Do(request)
	if err != nil {
		timings := trace.snapshot()
		timedOut := isTimeoutError(err)
		if timedOut && timings.Reused {
			c.resetTransportAfterReusedTimeout(httpClient)
		}
		skipProbe := strings.HasSuffix(requestPath, "/renew")
		classification := c.connectivity.recordFailure(ctx, timings, timedOut, skipProbe, err)
		return nil, "", &ConnectivityError{
			RequestID:      requestID,
			Phase:          timings.Phase,
			Duration:       timings.Total,
			Reused:         timings.Reused,
			TimedOut:       timedOut,
			Classification: classification,
			Timings:        timings,
			Err:            err,
		}
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		timings := trace.snapshot()
		timedOut := isTimeoutError(err)
		if timedOut && timings.Reused {
			c.resetTransportAfterReusedTimeout(httpClient)
		}
		skipProbe := strings.HasSuffix(requestPath, "/renew")
		classification := c.connectivity.recordFailure(ctx, timings, timedOut, skipProbe, err)
		err = &ConnectivityError{
			RequestID:      requestID,
			Phase:          runnerauth.ConnectivityPhaseReadBody,
			Duration:       timings.Total,
			Reused:         timings.Reused,
			TimedOut:       timedOut,
			Classification: classification,
			Timings:        timings,
			Err:            fmt.Errorf("read download: %w", err),
		}
	} else if int64(len(payload)) > limit {
		err = fmt.Errorf("%w: download exceeds %d bytes", ErrUnavailable, limit)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		apiErr := &APIError{Status: response.StatusCode, retryAfter: parseRetryAfter(response.Header.Get("Retry-After"))}
		if err != nil {
			return nil, "", errors.Join(apiErr, err)
		}
		if len(payload) > 0 && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
			if err := json.Unmarshal(payload, apiErr); err != nil {
				return nil, "", errors.Join(apiErr, fmt.Errorf("%w: decode error response: %w", ErrUnavailable, err))
			}
		}
		if response.StatusCode >= 500 {
			return nil, "", errors.Join(ErrUnavailable, apiErr)
		}
		return nil, "", apiErr
	}
	if err != nil {
		return nil, "", err
	}
	return payload, response.Header.Get("Content-Type"), nil
}
