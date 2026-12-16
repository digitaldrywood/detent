package cloudentry

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/platformstore"
	"github.com/digitaldrywood/detent/internal/httpratelimit"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/testenv"
)

type shutdownRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn shutdownRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestSharedHubGracefulShutdownDrainsStreamsAndReturnsRetryable503(t *testing.T) {
	admin := requiredSharedPostgresDatabase(t)
	platformConn := createPostgresRoleConnection(t, admin, postgres.PlatformRoleName)
	runtimeConn := createPostgresRoleConnection(t, admin, postgres.RuntimeRoleName)
	platformPoolCfg, err := platformConn.PoolConfig()
	if err != nil {
		t.Fatal(err)
	}
	objects := newSpacesFixture(t, false)
	keys := sharedHubTestKeyring(t)
	provider := newFakeProvider()
	var logs lockedBuffer
	cfg := secretEntryConfig(t, &logs)
	cfg.Transport = nil
	cfg.Provider = provider
	cfg.Now = time.Now
	cfg.shutdownTimeout = 2 * time.Second
	cfg.Storage = StorageConfig{
		Backend:     "postgres",
		PostgresDSN: platformPoolCfg.ConnString(),
		Pool:        platformstore.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
	}
	attachments := objects.Config()
	attachments.Endpoint = "https://storage.example.test"
	cfg.Attachments, cfg.AttachmentTransport = &attachments, objects.Transport
	cfg.Allocation = &AllocationConfig{MaxConcurrent: 2, RetryLimit: 3}
	pubKey := cfg.SigningKey.Public().(ed25519.PublicKey)
	cfg.SharedHub = &SharedHubConfig{
		runMaintenance: func(_ *hubmaintenance.Scheduler, ctx context.Context, _ func(error)) error {
			<-ctx.Done()
			return ctx.Err()
		},
		Postgres: postgres.Config{
			Connection: runtimeConn,
			Pool:       postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1},
		},
		Configure: func(spec TenantSpec) ([]byte, error) {
			return []byte(spec.Organization.ID), nil
		},
		TenantConfig: func(_ []byte, spec TenantSpec) (hubserver.Config, error) {
			return hubserver.Config{
				Hosted: &hostedplans.HostedConfig{
					OrganizationID:       spec.Organization.ID,
					WorkOSOrganizationID: spec.Organization.ProviderID,
					PublicURL:            spec.PublicURL,
					Provider:             provider,
					Plans:                sharedHubTestPlans(),
					SharedEntry: &hostedplans.HostedSharedEntry{
						Issuer:     spec.Issuer,
						PublicKeys: []ed25519.PublicKey{pubKey},
						Generation: spec.Organization.Generation,
						ResolveKey: spec.ResolveKey,
					},
				},
				SecretKeys:    keys,
				Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				Content:       spec.Content,
				RunDetails:    spec.RunDetails,
				Icons:         spec.Icons,
				ArchiveReader: spec.ReadArchive,
			}, nil
		},
	}

	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Open shared Hub entry: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := service.Close(); err != nil {
				t.Errorf("close shared Hub entry: %v", err)
			}
		}
	})
	service.loginStartLimiter = httpratelimit.New(loginStartRatePerMinute, 64)

	alphaClient := seedSharedOrganization(t, service, provider, service.sharedHub.runtime, keys, "org_alpha", "alpha", "Alpha", "user_alpha", "alpha@example.test", "alpha-project")

	projectsResp := alphaClient.Do(http.MethodGet, "/api/v2/organizations/org_alpha/projects", nil, map[string]string{"Accept": "application/json"})
	if projectsResp.StatusCode != http.StatusOK {
		t.Fatalf("list projects status = %d: %s", projectsResp.StatusCode, projectsResp.Body)
	}
	var projects []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(projectsResp.Body), &projects); err != nil || len(projects) == 0 {
		t.Fatalf("decode projects = %v, payload = %s", err, projectsResp.Body)
	}
	projectID := projects[0].ID

	_, alphaBootstrap := alphaClient.Get("/organizations/org_alpha/app/bootstrap")
	createdWorkItem := attachmentRequest(t, alphaClient, http.MethodPost, "/api/v2/organizations/org_alpha/projects/"+projectID+"/work-items", harness.JSONBody(t, map[string]any{
		"title":           "Shutdown wait item",
		"body":            "Body",
		"state":           "Backlog",
		"idempotency_key": "shutdown-wait-1",
	}), map[string]string{
		"Content-Type": "application/json",
		"X-CSRF-Token": csrfFrom(t, alphaBootstrap),
	})
	if createdWorkItem.Code != http.StatusOK && createdWorkItem.Code != http.StatusCreated {
		t.Fatalf("create work item = %d: %s", createdWorkItem.Code, createdWorkItem.Body.String())
	}
	var createdPayload struct {
		ID string `json:"work_item_id"`
	}
	if err := json.Unmarshal(createdWorkItem.Body.Bytes(), &createdPayload); err != nil || createdPayload.ID == "" {
		t.Fatalf("decode work item = %v (%s)", err, createdWorkItem.Body.String())
	}
	workItemID := createdPayload.ID

	key := createTestAccessKey(t, alphaClient, "global", nil, "")

	mcpWaitEntered := make(chan struct{})
	var mcpWaitEnteredOnce sync.Once
	baseTransport := service.config.Transport
	service.config.Transport = func(org Organization) (http.RoundTripper, error) {
		rt, err := baseTransport(org)
		if err != nil {
			return nil, err
		}
		return shutdownRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/internal/v1/keys/call" {
				mcpWaitEnteredOnce.Do(func() { close(mcpWaitEntered) })
			}
			return rt.RoundTrip(r)
		}), nil
	}

	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseInFlight:
		default:
			close(releaseInFlight)
		}
	})
	service.echo.GET("/test/inflight", func(c echo.Context) error {
		close(inFlightEntered)
		select {
		case <-releaseInFlight:
			return c.String(http.StatusOK, "drained")
		case <-c.Request().Context().Done():
			return c.Request().Context().Err()
		}
	})

	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + listener.Addr().String()

	serveCtx, cancelServe := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- service.serve(serveCtx, listener)
	}()
	t.Cleanup(func() {
		cancelServe()
	})

	newClient := func() *http.Client {
		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr}
	}
	sseClient := newClient()
	mcpClient := newClient()
	inFlightClient := newClient()

	// Open an active SSE stream through the live listener.
	sseReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/organizations/org_alpha/projects/"+projectID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Host = strings.TrimPrefix(testPublicURL, "https://")
	sseReq.Header.Set("Accept", "text/event-stream")
	originURL, err := url.Parse(alphaClient.Origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range alphaClient.Jar.Cookies(originURL) {
		sseReq.AddCookie(cookie)
	}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	t.Cleanup(func() { _ = sseResp.Body.Close() })
	if sseResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(sseResp.Body)
		t.Fatalf("SSE status = %d: %s", sseResp.StatusCode, string(body))
	}
	sseReader := bufio.NewReader(sseResp.Body)
	sseInitial := make(chan error, 1)
	go func() {
		for {
			line, err := sseReader.ReadString('\n')
			if err != nil {
				sseInitial <- err
				return
			}
			if strings.HasPrefix(line, "data:") {
				sseInitial <- nil
				return
			}
		}
	}()
	select {
	case err := <-sseInitial:
		if err != nil {
			t.Fatalf("read initial SSE frame: %v", err)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("timed out waiting for initial SSE frame")
	}
	sseClosed := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, sseReader)
		sseClosed <- err
	}()

	// Open an active 30s MCP wait_for_changes long-poll over /mcp.
	type mcpResult struct {
		status     int
		retryAfter string
		body       string
		err        error
	}
	mcpWaitResult := make(chan mcpResult, 1)
	mcpBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    mcp.ProtocolVersion,
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
			"name": operatortool.WaitForChanges,
			"arguments": map[string]any{
				"organization_id": "org_alpha",
				"project_id":      projectID,
				"work_item_ids":   []string{workItemID},
				"timeout_seconds": 30,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mcpReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/mcp", bytes.NewReader(mcpBody))
	if err != nil {
		t.Fatal(err)
	}
	mcpReq.Host = strings.TrimPrefix(testPublicURL, "https://")
	mcpReq.Header.Set("Authorization", "Bearer "+key.Token)
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpReq.Header.Set("MCP-Protocol-Version", mcp.ProtocolVersion)
	mcpReq.Header.Set("Mcp-Method", "tools/call")
	mcpReq.Header.Set("Mcp-Name", operatortool.WaitForChanges)
	go func() {
		resp, err := mcpClient.Do(mcpReq)
		if err != nil {
			mcpWaitResult <- mcpResult{err: err}
			return
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		mcpWaitResult <- mcpResult{
			status:     resp.StatusCode,
			retryAfter: resp.Header.Get("Retry-After"),
			body:       string(raw),
		}
	}()
	select {
	case <-mcpWaitEntered:
	case res := <-mcpWaitResult:
		t.Fatalf("MCP wait_for_changes exited before shutdown: status=%d err=%v body=%s", res.status, res.err, res.body)
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("MCP wait_for_changes never reached tenant call")
	}

	// Start an ordinary in-flight request that should drain cleanly.
	inFlightStatus := make(chan int, 1)
	inFlightErr := make(chan error, 1)
	inFlightReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/test/inflight", nil)
	if err != nil {
		t.Fatal(err)
	}
	inFlightReq.Host = strings.TrimPrefix(testPublicURL, "https://")
	go func() {
		resp, err := inFlightClient.Do(inFlightReq)
		if err != nil {
			inFlightErr <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		inFlightStatus <- resp.StatusCode
	}()
	select {
	case <-inFlightEntered:
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("ordinary in-flight request never reached handler")
	}

	// Trigger SIGTERM-equivalent cancellation.
	cancelServe()

	// Wait until the service has entered draining state, then verify new requests
	// fail fast with retryable 503 + Retry-After.
	testenv.WaitUntil(t, t.Context(), func() error {
		if !service.draining.Load() {
			return errors.New("not draining yet")
		}
		return nil
	})
	for _, path := range []string{"/health", "/api/cloud/session"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, testPublicURL+path, nil)
		rec := httptest.NewRecorder()
		service.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s while draining status = %d, want 503", path, rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatalf("GET %s while draining missing Retry-After header", path)
		}
	}

	// Active SSE stream and MCP wait_for_changes must terminate promptly without
	// waiting for the 30s long-poll timeout.
	select {
	case err := <-sseClosed:
		if err != nil {
			t.Fatalf("SSE stream closed with error = %v", err)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("SSE stream did not close promptly on shutdown")
	}

	select {
	case res := <-mcpWaitResult:
		if res.err != nil {
			t.Fatalf("MCP wait_for_changes transport error = %v", res.err)
		}
		switch res.status {
		case http.StatusServiceUnavailable:
			if res.retryAfter == "" {
				t.Fatalf("MCP wait_for_changes 503 missing Retry-After header (body=%s)", res.body)
			}
		case http.StatusOK:
			if !strings.Contains(res.body, `"isError":true`) {
				t.Fatalf("MCP wait_for_changes returned 200 without cancellation error: %s", res.body)
			}
		default:
			t.Fatalf("MCP wait_for_changes status = %d, body = %s, want 503 or 200 error", res.status, res.body)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("MCP wait_for_changes did not terminate promptly on shutdown")
	}

	// Release the ordinary in-flight request and confirm it completes with 200 OK.
	close(releaseInFlight)
	select {
	case err := <-inFlightErr:
		t.Fatalf("ordinary in-flight request error = %v", err)
	case status := <-inFlightStatus:
		if status != http.StatusOK {
			t.Fatalf("ordinary in-flight request status = %d, want 200", status)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("ordinary in-flight request did not finish")
	}

	// serve() must return nil (exit 0), not context.DeadlineExceeded (exit 1).
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serve() error = %v, want nil", err)
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("serve() did not return after shutdown")
	}

	// CloseContext must also succeed cleanly with no 25P04 or timeout errors.
	closed = true
	if err := service.CloseContext(serveCtx); err != nil {
		t.Fatalf("CloseContext() error = %v, want nil", err)
	}
	if strings.Contains(logs.String(), "25P04") {
		t.Fatalf("shutdown logs contained SQLSTATE 25P04:\n%s", logs.String())
	}
}
