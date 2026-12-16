package cloudentry

import (
	"errors"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/labstack/echo/v4"
)

const defaultBodyReadTimeout = 10 * time.Second

func (s *Service) bodyReadTimeout() time.Duration {
	if s.config.bodyReadTimeout > 0 {
		return s.config.bodyReadTimeout
	}
	return defaultBodyReadTimeout
}

func (s *Service) setBodyReadDeadline(c echo.Context) func() {
	body := c.Request().Body
	if body == nil || body == http.NoBody {
		return func() {}
	}
	timeout := s.bodyReadTimeout()
	if timeout <= 0 {
		return func() {}
	}
	controller := http.NewResponseController(c.Response().Writer)
	if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return func() {}
	}
	return func() {
		if err := controller.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			s.config.Logger.WarnContext(c.Request().Context(), "clear request body read deadline", "error", err)
		}
	}
}

func isBodyReadTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
