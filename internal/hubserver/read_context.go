package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func waitForChangesDeadlineProbeLimit(path string) int64 {
	if path == "/internal/v1/keys/call" {
		return hubapi.MaxAPIRequestBodyBytes
	}
	return mcp.MaxHTTPRequestBytes
}

type replayReadCloser struct {
	io.Reader
	io.Closer
}

func isWaitForChangesRequest(path string, request *http.Request) bool {
	if request == nil || request.Method != http.MethodPost || request.Body == nil {
		return false
	}
	limit := waitForChangesDeadlineProbeLimit(path)
	body := request.Body
	peek, err := io.ReadAll(io.LimitReader(body, limit+1))
	request.Body = replayReadCloser{
		Reader: io.MultiReader(bytes.NewReader(peek), body),
		Closer: body,
	}
	if err != nil || int64(len(peek)) > limit {
		return false
	}
	if path == "/internal/v1/keys/call" {
		var call struct {
			Name string `json:"name"`
		}
		return json.Unmarshal(peek, &call) == nil && call.Name == operatortool.WaitForChanges
	}
	var rpc struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	return json.Unmarshal(peek, &rpc) == nil && rpc.Method == "tools/call" && rpc.Params.Name == operatortool.WaitForChanges
}

func (s *Service) requestDeadline(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		budget := s.config.RequestBudget
		request := c.Request()
		switch c.Path() {
		case hubapi.NativeBase + "/claims/wait", hubapi.NativeBase + "/conversations/:conversation/controls":
			budget = max(budget, tracker.NativeLongPollRequestBudget)
		case "/api/v2/organizations/:organization/mcp", "/mcp", "/internal/v1/keys/call":
			if isWaitForChangesRequest(c.Path(), request) {
				budget = max(budget, tracker.NativeLongPollRequestBudget)
			}
		}
		ctx, cancel := s.requestContext(request.Context(), budget)
		defer cancel()
		c.SetRequest(request.WithContext(ctx))
		return next(c)
	}
}

func (s *Service) requestContext(parent context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := parent.Deadline(); ok {
		return parent, func() {}
	}
	ctx, cancel := s.requestTimeout(parent, budget)
	return hubapi.WithRequestParent(ctx, parent), cancel
}

func (d *database) readTimeoutAttributes(err error) []any {
	if d == nil || d.postgres == nil || !errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	stats := d.postgres.Stats()
	return []any{"read_timeout_cause", "read_deadline", "pool_full", stats.AcquiredConns() == stats.MaxConns(),
		"pool_in_use", stats.AcquiredConns(), "pool_max", stats.MaxConns(),
		"pool_wait_count", stats.EmptyAcquireCount(), "pool_wait_ms", stats.EmptyAcquireWaitTime().Milliseconds(),
		"pool_canceled_acquires", stats.CanceledAcquireCount()}
}
