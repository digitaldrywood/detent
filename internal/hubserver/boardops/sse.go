package boardops

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
)

func DeliveryJitter(d time.Duration) time.Duration {
	return d - d/10 + time.Duration(float64(d/5)*hubdeps.RandomJitter())
}

func DeliveryConfig(override *hubdeps.DashboardDelivery) hubdeps.DashboardDelivery {
	cfg := hubdeps.DashboardDelivery{NewTimer: hubdeps.NewTimer, PageSize: 64, QueueSize: 128, TenantLimit: 128, Budget: 32}
	if override == nil {
		return cfg
	}
	if override.NewTimer != nil {
		cfg.NewTimer = override.NewTimer
	}
	if override.PageSize > 0 {
		cfg.PageSize = override.PageSize
	}
	if override.QueueSize > 0 {
		cfg.QueueSize = override.QueueSize
	}
	if override.TenantLimit > 0 {
		cfg.TenantLimit = override.TenantLimit
	}
	if override.Budget > 0 {
		cfg.Budget = override.Budget
	}
	return cfg
}

type SSEStream[F any] struct {
	Frames       <-chan F
	Decode       func(F) (sequence int64, event, data string, terminal bool)
	Done         <-chan struct{}
	Closed       func() bool
	Remove       func()
	SetDeadline  func(time.Time) bool
	NewTimer     func(time.Duration) (<-chan time.Time, func(time.Duration), func())
	HeartbeatDur func() time.Duration
}

func NewSSEDeadline(c echo.Context, logger *slog.Logger) func(time.Time) bool {
	controller := http.NewResponseController(c.Response().Writer)
	return func(at time.Time) bool {
		if err := controller.SetWriteDeadline(at); err != nil && !errors.Is(err, http.ErrNotSupported) {
			logger.ErrorContext(c.Request().Context(), "set dashboard write deadline", "error", err)
			return false
		}
		return true
	}
}

func ServeSSE[F any](c echo.Context, stream SSEStream[F]) error {
	setDeadline := stream.SetDeadline
	defer func() { stream.Remove(); setDeadline(time.Time{}) }()

	c.Response().Header().Set(echo.HeaderContentType, "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("X-Accel-Buffering", "no")
	timerC, resetTimer, stopTimer := stream.NewTimer(stream.HeartbeatDur())
	defer stopTimer()
	c.Response().WriteHeader(http.StatusOK)
	c.Response().Flush()

	for {
		select {
		case <-hubapi.ConnectionContext(c.Request().Context()).Done():
			return nil
		case <-stream.Done:
			return nil
		case frame := <-stream.Frames:
			if stream.Closed() {
				return nil
			}
			if !setDeadline(time.Now().Add(5 * time.Second)) {
				return nil
			}
			sequence, event, data, terminal := stream.Decode(frame)
			if _, err := fmt.Fprintf(c.Response(), "id: %d\nevent: %s\ndata: %s\n\n", sequence, event, data); err != nil {
				return nil
			}
			c.Response().Flush()
			if terminal {
				return nil
			}
		case <-timerC:
			if !setDeadline(time.Now().Add(5 * time.Second)) {
				return nil
			}
			if _, err := fmt.Fprint(c.Response(), ": heartbeat\n\n"); err != nil {
				return nil
			}
			c.Response().Flush()
			resetTimer(stream.HeartbeatDur())
		}
	}
}
